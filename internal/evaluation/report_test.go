package evaluation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/incident"
	"github.com/ipekutku/ai-sre-agent/internal/llm"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
	"github.com/ipekutku/ai-sre-agent/internal/tools"
)

var updateReportGoldens = flag.Bool("update-report-goldens", false, "regenerate evaluation report fixtures")

func TestSuiteReport(t *testing.T) {
	dirty := true
	metadata := Metadata{
		StartedAt: time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC), RunsPerScenario: 2,
		GitSHA: "fixture-commit", GitDirty: &dirty, AgentFingerprint: "fixture-fingerprint",
		Scenarios: []ScenarioMetadata{
			{ID: "latency", ScenarioSHA256: "latency-scenario-hash", GroundTruthSHA256: "latency-truth-hash"},
			{ID: "timeout|<test>"},
		},
		ConfiguredModel: "configured-model", Effort: "medium", Baseline: "1m0s", RPS: 20, Reset: true,
		Cooldown: "0s", MaxLLMRequests: 20, MaxToolCalls: 15, MaxDuration: "5m0s",
		LLMMaxTokens: 16000, LLMMaxRetries: 2, LLMAttemptTimeout: "2m0s", LLMPreflightTimeout: "30s",
		ToolCallTimeout: "15s", HTTPTimeout: "10s", HealthTimeout: "2s", ToolMaxOutputBytes: 32 << 10,
		BackendImages: map[string]BackendImage{
			"tempo": {Reference: "grafana/tempo:3.1.0", Digests: []string{"grafana/tempo@sha256:fixture-digest"}},
			"loki":  {Reference: "grafana/loki:3.7.8"},
		},
	}
	sc := scenarios.Scenario{ID: "latency", Incident: incident.Incident{IncidentID: "inc-001"}}
	item := metricEvidence(1, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Elevated)
	item.Observation = "private evidence"
	unresolved := item
	unresolved.Citation.ToolCallSeq = 2
	missing := EvidenceRequirement{Claim: diagnosis.Claim{
		Service: diagnosis.CheckoutService, Signal: diagnosis.DependencyLatency, Finding: diagnosis.Elevated,
	}, Unit: "seconds", Threshold: new(0.5)}
	gt := GroundTruth{
		ExpectedRootCause: ExpectedRootCause{Code: "INVENTORY_DOWNSTREAM_LATENCY"},
		RequiredEvidence:  []EvidenceRequirement{{Claim: item.Claim, Unit: "seconds", Threshold: new(0.5)}, missing},
	}
	valid := diagnosis.Diagnosis{
		IncidentID: sc.Incident.IncidentID,
		RootCause:  diagnosis.RootCause{Code: gt.ExpectedRootCause.Code, Summary: "private diagnosis text"},
		Confidence: 0.9, Evidence: []diagnosis.Evidence{item, unresolved},
	}
	first := EvaluateRun(1, sc, gt, runner.RunRecord{
		InvestigationStarted: true, FaultAppliedAt: faultTime,
		Result: agent.Result{
			Diagnosis: valid,
			Stats: agent.Stats{
				Models: []string{"served-z"}, Duration: 2 * time.Second, LLMRequests: 2,
				ToolCalls: 2, Usage: llm.Usage{InputTokens: 200, OutputTokens: 40, CostKnown: true, CostUSD: 0.03},
			},
			ToolCalls: []agent.ToolCall{
				recordedCall(t, 1, item.Tool, metricOutput(item.Service, item.Signal, "0.8", 45*time.Second)),
				{Seq: 2, Tool: "query_logs", ErrorCode: tools.ErrExecutionFailed, Output: json.RawMessage(`{"private_tool_output":true}`)},
			},
		},
	})
	second := EvaluateRun(2, sc, gt, runner.RunRecord{
		InvestigationStarted: true, InvestigationError: agent.ErrBudgetExhausted,
		Result: agent.Result{Stats: agent.Stats{
			Models: []string{"served-a", "served-z"}, Duration: 6 * time.Second,
			LLMRequests: 4, LLMRetries: 1, ToolCalls: 6, FailedToolCalls: 2,
			DuplicateToolCalls: 2, InvalidToolCalls: 1, RejectedDiagnoses: 3,
			Usage: llm.Usage{InputTokens: 600, OutputTokens: 100, CacheReadTokens: 500, CacheWriteTokens: 50, CostUSD: 0.01},
		}},
	})
	setupFailed := EvaluateRun(1, scenarios.Scenario{ID: "timeout|<test>"}, gt, runner.RunRecord{
		SetupFailed: true, Error: errors.New("private setup error"),
	})
	report := BuildReport(metadata, []Run{first, second, setupFailed}, StopSetup)
	a := report.Overall
	if report.Complete || a.Planned != 4 || a.Attempted != 3 || a.InvestigationStarted != 2 || a.Completed != 2 || a.Unattempted != 1 || a.SetupFailed != 1 {
		t.Fatalf("incorrect coverage: %+v", a)
	}
	if *a.Accuracy != 0.5 || *a.SuccessRate != 0.5 || a.Outcomes[OutcomeBudget] != 1 ||
		*a.MeanToolCalls != 4 || *a.MedianToolCalls != 4 || *a.MaxToolCalls != 6 ||
		*a.MedianDurationMS != 4000 || *a.P90DurationMS != 5600 {
		t.Errorf("incorrect scores: %+v", a)
	}
	if a.StrictPasses != 0 || *a.StrictPassRate != 0 || *a.Evidence.ProvenanceCoverage != 0.5 ||
		*a.Evidence.Correctness != 0.5 || *a.Evidence.Completeness != 0.5 || len(first.Investigation.Evidence.Issues) != 1 {
		t.Errorf("incorrect aggregate evidence: %+v", a.Evidence)
	}

	if !a.Cost.Partial || a.Cost.KnownRuns != 1 || a.Cost.UnknownRuns != 1 ||
		a.Cost.TotalUSD != nil || a.Cost.MeanUSD != nil || *a.Cost.KnownSubtotalUSD != 0.03 || *a.Cost.MeanKnownOnlyUSD != 0.03 {
		t.Errorf("incorrect mixed costs: %+v", a.Cost)
	}

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var md bytes.Buffer
	if err := WriteMarkdown(&md, report); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("private")) || bytes.Contains(md.Bytes(), []byte("private")) {
		t.Fatal("report persisted private payload")
	}
	assertGolden(t, "evaluation.json", append(data, '\n'))
	assertGolden(t, "evaluation.md", md.Bytes())
}

func TestAggregateEvidencePoolsValidDiagnoses(t *testing.T) {
	sc, gt := loadRepoScenario(t)
	d := correctDiagnosis()
	item := d.Evidence[0]
	record := runner.RunRecord{InvestigationStarted: true, FaultAppliedAt: faultTime, Result: agent.Result{
		Diagnosis: d,
		ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, metricOutput(item.Service, item.Signal, "0.8", 45*time.Second))},
	}}
	correct := EvaluateRun(1, sc, gt, record)
	record.Result.Diagnosis.RootCause.Code = "INVENTORY_ERRORS"
	wrong := EvaluateRun(2, sc, gt, record)
	record.Result.Diagnosis.Confidence = -1
	invalid := EvaluateRun(3, sc, gt, record)

	a := aggregate(3, []Run{correct, wrong, invalid})
	if a.Correct != 1 || a.ValidDiagnoses != 2 || a.Outcomes[OutcomeIncorrect] != 1 || a.Outcomes[OutcomeInvalidDiagnosis] != 1 {
		t.Fatalf("outcomes = %+v", a)
	}
	if e := a.Evidence; e.Items != 2 || e.Resolved != 2 || e.Correct != 2 || e.Required != 4 || e.Established != 2 {
		t.Errorf("pooled evidence = %+v", e)
	}
}

func assertGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateReportGoldens {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s differs from fixture", name)
	}
}

func TestOutcomeClassification(t *testing.T) {
	sc := scenarios.Scenario{ID: "example", Incident: incident.Incident{IncidentID: "inc-001"}}
	gt := GroundTruth{ExpectedRootCause: ExpectedRootCause{Code: "INVENTORY_DOWNSTREAM_LATENCY"}}
	wrong := diagnosis.Diagnosis{
		IncidentID: sc.Incident.IncidentID,
		RootCause:  diagnosis.RootCause{Code: "INVENTORY_UNAVAILABLE", Summary: "unavailable"},
		Evidence:   []diagnosis.Evidence{{Source: "logs", Observation: "request failed", Tool: "query_logs", Claim: diagnosis.Claim{Service: diagnosis.CheckoutService, Signal: diagnosis.ServerErrors, Finding: diagnosis.Elevated}, Citation: diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0)}}},
	}
	wrongIncident := wrong
	wrongIncident.IncidentID = "another-incident"
	for _, tc := range []struct {
		want      Outcome
		err       error
		d         diagnosis.Diagnosis
		cancelled bool
		valid     bool
	}{
		{want: OutcomeIncorrect, d: wrong, valid: true},
		{want: OutcomeInvalidDiagnosis, d: wrongIncident},
		{want: OutcomeTimeout, err: agent.ErrTimeout},
		{want: OutcomeTimeout, err: fmt.Errorf("%w: %w", agent.ErrTimeout, context.DeadlineExceeded), cancelled: true},
		{want: OutcomeLLMError, err: &llm.Error{Kind: llm.ErrUnavailable}},
		{want: OutcomeLLMError, err: &llm.Error{Kind: llm.ErrTransport, Err: context.DeadlineExceeded}},
		{want: OutcomeBudget, err: agent.ErrBudgetExhausted},
		{want: OutcomeModelStopped, err: agent.ErrModelStopped},
		{want: OutcomeCancelled, err: context.Canceled, cancelled: true},
		{want: OutcomeOtherError, err: context.DeadlineExceeded, cancelled: true},
		{want: OutcomeOtherError, err: errors.New("unexpected investigation error")},
	} {
		run := EvaluateRun(1, sc, gt, runner.RunRecord{
			InvestigationStarted: true, InvestigationError: tc.err, Cancelled: tc.cancelled,
			Result: agent.Result{Diagnosis: tc.d},
		})
		if run.Investigation.Outcome != tc.want || run.Investigation.ValidDiagnosis != tc.valid || run.Completed == tc.cancelled {
			t.Errorf("want %s, valid=%t, cancelled=%t, got %+v (%+v)", tc.want, tc.valid, tc.cancelled, run, run.Investigation)
		}
	}
}

func TestMarkdownCellEscapesTableContent(t *testing.T) {
	if got, want := markdownCell("a|<b>\nc\rd"), "a\\|&lt;b&gt; c d"; got != want {
		t.Errorf("markdownCell = %q, want %q", got, want)
	}
}

func TestCoverageAndCostEdges(t *testing.T) {
	empty := aggregate(2, []Run{{SetupFailed: true}})
	if empty.Accuracy != nil || empty.AccuracyWilson95 != nil || empty.SuccessRate != nil ||
		empty.StrictPassRate != nil || empty.StrictPassWilson95 != nil ||
		empty.MeanToolCalls != nil || empty.P90DurationMS != nil || empty.Cost.TotalUSD != nil {
		t.Errorf("empty sample produced a metric: %+v", empty)
	}

	unknown := aggregate(2, []Run{{
		InvestigationStarted: true, Cancelled: true, CleanupFailed: true,
		Investigation: &Investigation{Outcome: OutcomeCancelled},
	}})
	if unknown.Cancelled != 1 || unknown.CleanupFailed != 1 || unknown.Completed != 0 ||
		unknown.InvestigationStarted != 1 || *unknown.Accuracy != 0 || *unknown.SuccessRate != 0 ||
		unknown.Cost.UnknownRuns != 1 || unknown.Cost.TotalUSD != nil || unknown.Cost.KnownSubtotalUSD != nil {
		t.Errorf("wrong cancelled outcome or cost: %+v", unknown)
	}

	zero := 0.0
	known := aggregate(1, []Run{{InvestigationStarted: true, Completed: true,
		Investigation: &Investigation{Outcome: OutcomeCorrect, ValidDiagnosis: true, CostUSD: &zero},
	}})
	if known.Cost.KnownRuns != 1 || known.Cost.TotalUSD == nil || *known.Cost.TotalUSD != 0 || *known.Cost.MeanUSD != 0 {
		t.Errorf("lost a known zero cost: %+v", known)
	}
}

func TestWilsonAndPercentile(t *testing.T) {
	if wilson95(0, 0) != nil || percentile(nil, 0.9) != nil {
		t.Fatal("expected unavailable metrics with no samples")
	}
	for correct, want := range []Interval{{0, 0.7934506856}, {0.2065493144, 1}} {
		got := wilson95(correct, 1)
		if math.Abs(got.Lower-want.Lower) > 1e-9 || math.Abs(got.Upper-want.Upper) > 1e-9 {
			t.Errorf("Wilson(%d, 1) = %v, want %v", correct, got, want)
		}
	}
	if got := percentile([]float64{25}, 0.9); *got != 25 {
		t.Errorf("p90 of singleton = %v", *got)
	}
}
