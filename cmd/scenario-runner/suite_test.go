package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/evaluation"
	"github.com/ipekutku/ai-sre-agent/internal/incident"
	"github.com/ipekutku/ai-sre-agent/internal/llm/anthropic"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
)

type fakeExecutor func(context.Context, scenarios.Scenario) (runner.RunRecord, error)

func (f fakeExecutor) Run(ctx context.Context, sc scenarios.Scenario) (runner.RunRecord, error) {
	return f(ctx, sc)
}

func TestSuiteOrderAndContinuesAfterDiagnosisFailure(t *testing.T) {
	var order []string
	scenariosToRun := []suiteScenario{{definition: scenarios.Scenario{ID: "a"}}, {definition: scenarios.Scenario{ID: "b"}}}
	execution := fakeExecutor(func(_ context.Context, sc scenarios.Scenario) (runner.RunRecord, error) {
		order = append(order, "run "+sc.ID)
		return runner.RunRecord{InvestigationStarted: true, InvestigationError: agent.ErrBudgetExhausted}, nil
	})
	flush := func(context.Context) { order = append(order, "flush") }
	data, stop, err := runScenarios(context.Background(), io.Discard, execution, flush, scenariosToRun, 2, 0)
	if want := []string{"run a", "flush", "run a", "flush", "run b", "flush", "run b", "flush"}; err != nil || stop != "" || !reflect.DeepEqual(order, want) {
		t.Fatalf("order = %v, stop = %q, err = %v", order, stop, err)
	}
	for i, run := range data {
		if run.Number != i%2+1 || !run.Completed || run.Investigation.Outcome != evaluation.OutcomeBudget {
			t.Errorf("run %d: %+v", i, run)
		}
	}
	report := evaluation.BuildReport(suiteMetadata(options{runs: 2}, []string{"a", "b"}), data, stop)
	if !report.Complete || suitePassed(report) || report.Overall.Completed != 4 || report.Overall.Correct != 0 {
		t.Errorf("completed investigations with failures still complete a suite: %+v", report.Overall)
	}
}

func TestSuitePassed(t *testing.T) {
	metadata := evaluation.Metadata{RunsPerScenario: 1, Scenarios: []evaluation.ScenarioMetadata{{ID: "a"}}}
	correct := evaluation.Run{
		ScenarioID: "a", InvestigationStarted: true, Completed: true,
		Investigation: &evaluation.Investigation{Outcome: evaluation.OutcomeCorrect, ValidDiagnosis: true},
	}
	if report := evaluation.BuildReport(metadata, []evaluation.Run{correct}, ""); !suitePassed(report) {
		t.Fatal("complete suite with every diagnosis correct should pass")
	}
	correct.Completed = false
	correct.Cancelled = true
	if report := evaluation.BuildReport(metadata, []evaluation.Run{correct}, evaluation.StopCancelled); suitePassed(report) {
		t.Fatal("cancelled suite passed despite an incomplete run")
	}
}

func TestRunScenariosCancelsDuringCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		calls := 0
		execution := fakeExecutor(func(context.Context, scenarios.Scenario) (runner.RunRecord, error) {
			calls++
			if elapsed := time.Since(start); elapsed != 0 {
				t.Errorf("first attempt waited %s before starting", elapsed)
			}
			return runner.RunRecord{InvestigationStarted: true, InvestigationError: agent.ErrBudgetExhausted}, nil
		})
		selected := []suiteScenario{{definition: scenarios.Scenario{ID: "a"}}}
		runs, stop, err := runScenarios(ctx, io.Discard, execution, nil, selected, 2, time.Hour)
		if !errors.Is(err, context.DeadlineExceeded) || stop != evaluation.StopCancelled ||
			calls != 1 || len(runs) != 1 || !runs[0].Completed || time.Since(start) != time.Minute {
			t.Fatalf("stop %q, err %v, calls %d, runs %+v, elapsed %s", stop, err, calls, runs, time.Since(start))
		}
	})
}

func TestSuiteStopsAndPersistsPartialResults(t *testing.T) {
	sc := scenarios.Scenario{ID: "latency", Incident: incident.Incident{IncidentID: "inc-001"}}
	gt := evaluation.GroundTruth{ExpectedRootCause: evaluation.ExpectedRootCause{Code: "INVENTORY_DOWNSTREAM_LATENCY"}}
	valid := diagnosis.Diagnosis{
		IncidentID: sc.Incident.IncidentID,
		RootCause:  diagnosis.RootCause{Code: gt.ExpectedRootCause.Code, Summary: "slow"},
		Evidence:   []diagnosis.Evidence{{Source: "prometheus", Observation: "elevated", Tool: "query_metrics", Claim: diagnosis.Claim{Service: diagnosis.InventoryService, Signal: diagnosis.ServerLatency, Finding: diagnosis.Elevated}, Citation: diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0), SampleIndex: new(0)}}},
	}
	lifecycleErr := errors.New("infrastructure error")
	for _, tc := range []struct {
		name   string
		stop   evaluation.StopReason
		record runner.RunRecord
	}{
		{name: "setup", stop: evaluation.StopSetup, record: runner.RunRecord{SetupFailed: true, Error: lifecycleErr}},
		{name: "cleanup", stop: evaluation.StopCleanup, record: runner.RunRecord{
			InvestigationStarted: true, Result: agent.Result{Diagnosis: valid}, CleanupError: lifecycleErr, Error: lifecycleErr,
		}},
		{name: "cancelled", stop: evaluation.StopCancelled, record: runner.RunRecord{
			InvestigationStarted: true, Cancelled: true, InvestigationError: context.Canceled, Error: context.Canceled,
		}},
		{name: "cleanup takes priority over cancellation", stop: evaluation.StopCleanup, record: runner.RunRecord{
			InvestigationStarted: true, Result: agent.Result{Diagnosis: valid}, CleanupError: lifecycleErr,
			Cancelled: true, Error: errors.Join(lifecycleErr, context.Canceled),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			execution := fakeExecutor(func(context.Context, scenarios.Scenario) (runner.RunRecord, error) {
				calls++
				if calls == 1 {
					return runner.RunRecord{InvestigationStarted: true, Result: agent.Result{Diagnosis: valid}}, nil
				}
				if tc.record.Cancelled {
					cancel()
				}
				return tc.record, tc.record.Error
			})
			var flushes int
			flush := func(context.Context) { flushes++ }
			runs, stop, err := runScenarios(ctx, io.Discard, execution, flush, []suiteScenario{{definition: sc, truth: gt}}, 3, 0)
			if !errors.Is(err, tc.record.Error) || stop != tc.stop || calls != 2 {
				t.Fatalf("stop %q, error %v, calls %d", stop, err, calls)
			}
			if flushes != calls {
				t.Errorf("got %d flushes for %d attempts", flushes, calls)
			}
			metadata := evaluation.Metadata{RunsPerScenario: 3, Scenarios: []evaluation.ScenarioMetadata{{ID: sc.ID}}}
			dir := t.TempDir()
			if err := saveSuiteReport(dir, evaluation.BuildReport(metadata, runs, stop)); err != nil {
				t.Fatal(err)
			}
			report := readSuiteReport(t, dir)
			a := report.Overall
			if report.SchemaVersion != evaluation.SchemaVersion || report.Complete || report.StopReason != tc.stop ||
				a.Completed != 1 || a.Attempted != 2 || a.Unattempted != 1 {
				t.Fatalf("incorrect partial report: %+v", report)
			}
			switch tc.stop {
			case evaluation.StopSetup:
				if a.SetupFailed != 1 || a.InvestigationStarted != 1 {
					t.Errorf("setup added to investigation denominator: %+v", a)
				}
			case evaluation.StopCleanup:
				if a.CleanupFailed != 1 || a.Correct != 2 || a.ValidDiagnoses != 2 {
					t.Errorf("cleanup obscured diagnosis outcome: %+v", a)
				}
				if report.Runs[1].Cancelled != tc.record.Cancelled {
					t.Errorf("cancellation flag lost: %+v", report.Runs[1])
				}
			case evaluation.StopCancelled:
				if a.Cancelled != 1 || *a.Accuracy != 0.5 || *a.SuccessRate != 0.5 {
					t.Errorf("cancelled investigation excluded from rates: %+v", a)
				}
			}
		})
	}
}

func TestSuiteRejectsInvalidOptionsBeforeCreatingReport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options options
		wantErr string
	}{
		{"scenario and suite", options{scenarioDir: "scenarios/sample", suiteDir: "scenarios"}, "mutually exclusive"},
		{"selected without suite", options{selected: "sample"}, "require -suite"},
		{"runs without suite", options{runs: 2}, "require -suite"},
		{"cooldown without suite", options{cooldown: time.Second}, "require -suite"},
		{"zero runs", options{suiteDir: "scenarios", runs: 0}, "positive integer"},
		{"negative cooldown", options{suiteDir: "scenarios", runs: 1, cooldown: -time.Second}, "non-negative"},
		{"empty suite", options{suiteDir: "empty", runs: 1}, "no scenario directories"},
		{"unknown scenario", options{suiteDir: "scenarios", runs: 1, selected: "unknown"}, "unknown scenario"},
		{"duplicate scenario", options{suiteDir: "scenarios", runs: 1, selected: "sample,sample"}, "duplicate scenario"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			for _, name := range []string{"scenarios/sample", "scenarios/other", "empty"} {
				if err := os.MkdirAll(name, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			pass, err := run(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), &out, tc.options)
			if pass || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got pass=%t, err=%v, want error containing %q", pass, err, tc.wantErr)
			}
			if _, statErr := os.Stat("eval-results"); !os.IsNotExist(statErr) {
				t.Errorf("validation created a report directory: %v", statErr)
			}
		})
	}
}

const suiteScenarioYAML = `id: invalid
description: preflight test
incident:
  incident_id: inc-1
  alert: HighLatency
  service: checkout-api
  severity: warning
  description: p95 latency high
fault:
  service: inventory-api
  type: latency
  latency_ms: 800
trigger:
  query: up
  above: 0.5
  timeout_seconds: 60
`

func TestSuiteWritesPreflightFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		scenarioYAML string
		wantErr      string
	}{
		{"missing scenario", "", "read scenario"},
		{"missing ground truth", suiteScenarioYAML, "read ground truth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.MkdirAll("scenarios/invalid", 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.scenarioYAML != "" {
				if err := os.WriteFile(filepath.Join("scenarios/invalid", scenarios.FileName),
					[]byte(tc.scenarioYAML), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			pass, err := run(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), &out,
				options{suiteDir: "scenarios", runs: 2})
			if pass || err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got pass=%t, err=%v", pass, err)
			}
			dirs, err := os.ReadDir("eval-results")
			if err != nil || len(dirs) != 1 {
				t.Fatalf("expected one report directory, got %v, %v", dirs, err)
			}
			report := readSuiteReport(t, filepath.Join("eval-results", dirs[0].Name()))
			if report.Complete || report.StopReason != evaluation.StopPreflight ||
				report.Overall.Attempted != 0 || report.Overall.Unattempted != 2 {
				t.Errorf("wrong preflight coverage: %+v", report)
			}
		})
	}
}

func TestCancelledSuitePreflightStillCapturesBackendImages(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("scenarios/invalid", 0o755); err != nil {
		t.Fatal(err)
	}
	composeFile := "compose.yaml"
	if err := os.WriteFile(composeFile, []byte("services:\n  tempo:\n    image: grafana/tempo:3.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const docker = `#!/bin/sh
case "$1" in
    compose) [ "$6" = tempo ] && printf '%s\n' fake-image-id ;;
    image) [ "$6" = fake-image-id ] && printf '%s\n' '["grafana/tempo@sha256:fixture-digest"]' ;;
esac
`
	if err := os.WriteFile("docker", []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pass, err := run(ctx, logger, io.Discard, options{suiteDir: "scenarios", runs: 1, composeFile: composeFile})
	if pass || !errors.Is(err, context.Canceled) {
		t.Fatalf("got pass=%t, err=%v, want cancellation", pass, err)
	}
	dirs, err := os.ReadDir("eval-results")
	if err != nil || len(dirs) != 1 {
		t.Fatalf("expected one report directory, got %v, %v", dirs, err)
	}
	report := readSuiteReport(t, filepath.Join("eval-results", dirs[0].Name()))
	if report.StopReason != evaluation.StopCancelled || report.Overall.Attempted != 0 {
		t.Errorf("unexpected cancelled report: %+v", report)
	}
	want := evaluation.BackendImage{Reference: "grafana/tempo:3.1.0", Digests: []string{"grafana/tempo@sha256:fixture-digest"}}
	if got := report.Metadata.BackendImages["tempo"]; !reflect.DeepEqual(got, want) {
		t.Errorf("backend image = %+v, want %+v", got, want)
	}
}

func TestCreateReportDirDoesNotOverwrite(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	dir, err := createReportDir(root, now)
	if err != nil {
		t.Fatal(err)
	}
	first, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createReportDir(root, now); err == nil {
		t.Fatal("reused timestamp did not fail")
	}
	after, err := os.Stat(dir)
	if err != nil || !os.SameFile(first, after) {
		t.Fatalf("existing report directory changed: %v", err)
	}

	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := createReportDir(file, now); err == nil {
		t.Fatal("report root that is a file did not fail")
	}
}

func TestSaveSuiteReportReportsWriteFailures(t *testing.T) {
	for _, artifact := range []string{"evaluation.json", "evaluation.md"} {
		t.Run(artifact, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, artifact), 0o755); err != nil {
				t.Fatal(err)
			}
			err := saveSuiteReport(dir, evaluation.Report{})
			if err == nil || !strings.Contains(err.Error(), "write suite report") {
				t.Fatalf("got err=%v, want write failure", err)
			}
			other := "evaluation.md"
			if artifact == other {
				other = "evaluation.json"
			}
			if _, statErr := os.Stat(filepath.Join(dir, other)); statErr != nil {
				t.Errorf("other artifact was not written: %v", statErr)
			}
		})
	}
}

func TestScenarioSelection(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b", ".hidden"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, filter := range []string{"", "b, a"} {
		ids, err := scenarioIDs(root, filter)
		if err != nil || !reflect.DeepEqual(ids, []string{"a", "b"}) {
			t.Errorf("filter %q: got %v, %v", filter, ids, err)
		}
	}
	for _, filter := range []string{"../a", ".hidden", "a,a", "a,", "unknown"} {
		if _, err := scenarioIDs(root, filter); err == nil {
			t.Errorf("accepted filter %q", filter)
		}
	}
}

func TestSuiteEffectiveMetadata(t *testing.T) {
	o := options{
		baseline: 35 * time.Second, rps: 12, reset: true, cooldown: time.Minute,
		maxToolCalls: 9, maxLLMRequests: -1, maxDuration: 0, runs: 2,
	}
	m := suiteMetadata(o, []string{"test"})
	if m.MaxToolCalls != 9 || m.MaxLLMRequests != 20 || m.MaxDuration != "5m0s" ||
		m.ConfiguredModel != anthropic.DefaultModel || m.Effort != anthropic.DefaultEffort ||
		m.LLMMaxRetries != 2 || m.LLMAttemptTimeout != "2m0s" ||
		m.HTTPTimeout != "10s" || m.ToolCallTimeout != "15s" || m.HealthTimeout != "2s" ||
		m.ToolMaxOutputBytes != 32<<10 ||
		m.Baseline != "35s" || m.RPS != 12 || !m.Reset || m.Cooldown != "0s" {
		t.Errorf("wrong effective settings: %+v", m)
	}
	o.reset = false
	m = suiteMetadata(o, []string{"test"})
	if m.Reset || m.Cooldown != "1m0s" {
		t.Errorf("wrong cooldown setting: %+v", m)
	}
}

func TestComposeBackendImages(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"missing file", ""},
		{"malformed file", "services: ["},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "compose.yaml")
			if tc.content != "" {
				if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if images := composeBackendImages(context.Background(), path); len(images) != 0 {
				t.Errorf("got images %v, want none", images)
			}
		})
	}

	t.Run("keeps references when digests are unavailable", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "compose.yaml")
		content := `services:
  prometheus:
    image: prom/prometheus:v2.53.0
  tempo:
    image: grafana/tempo:2.5.0
  loki:
    image: grafana/loki:3.0.0
  checkout-api:
    image: example/checkout:local
`
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := composeBackendImages(ctx, path)
		want := map[string]evaluation.BackendImage{
			"prometheus": {Reference: "prom/prometheus:v2.53.0"},
			"tempo":      {Reference: "grafana/tempo:2.5.0"},
			"loki":       {Reference: "grafana/loki:3.0.0"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
}

func readSuiteReport(t *testing.T, dir string) evaluation.Report {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "evaluation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var report evaluation.Report
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "evaluation.md"))
	if err != nil || !bytes.Contains(md, []byte("**Incomplete**")) {
		t.Fatalf("incomplete Markdown report missing: %s (%v)", md, err)
	}
	return report
}
