package evaluation

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
	"github.com/ipekutku/ai-sre-agent/internal/tools"
)

var faultTime = time.Date(2026, 12, 18, 19, 0, 0, 0, time.UTC)

func recordedCall(t *testing.T, seq int, tool string, output any) agent.ToolCall {
	t.Helper()
	payload, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	return agent.ToolCall{Seq: seq, Tool: tool, Output: payload, StartedAt: faultTime.Add(time.Minute)}
}

func metricEvidence(seq int, service, signal, finding string) diagnosis.Evidence {
	return diagnosis.Evidence{
		Source: "prometheus", Observation: "measured a value", Tool: "query_metrics",
		Claim:    diagnosis.Claim{Service: service, Signal: signal, Finding: finding},
		Citation: diagnosis.Citation{ToolCallSeq: seq, ItemIndex: new(0), SampleIndex: new(0)},
	}
}

func metricOutput(service, signal, value string, elapsed time.Duration) tools.MetricResult {
	return tools.MetricResult{
		Measurement: &tools.Measurement{Service: service, Signal: signal},
		Series: []tools.Series{{
			Labels: map[string]string{"job": service},
			Value:  &tools.Sample{Time: faultTime.Add(elapsed).Format(time.RFC3339), Value: value},
		}},
	}
}

func TestStrictPassRequiresDistinctCorrectEvidence(t *testing.T) {
	sc, gt := loadRepoScenario(t)
	d := correctDiagnosis()
	server := metricEvidence(1, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Elevated)
	dependency := metricEvidence(2, diagnosis.CheckoutService, diagnosis.DependencyLatency, diagnosis.Elevated)
	calls := []agent.ToolCall{
		recordedCall(t, 1, server.Tool, metricOutput(server.Service, server.Signal, "0.8", 45*time.Second)),
		recordedCall(t, 2, dependency.Tool, metricOutput(dependency.Service, dependency.Signal, "0.9", 45*time.Second)),
	}
	evaluate := func(items ...diagnosis.Evidence) Result {
		d.Evidence = items
		return Evaluate(sc, gt, runner.RunRecord{FaultAppliedAt: faultTime, Result: agent.Result{Diagnosis: d, ToolCalls: calls}})
	}
	if got := evaluate(server, dependency); !got.Pass || !got.StrictPass || got.Evidence.Correct != 2 || got.Evidence.Established != 2 {
		t.Fatalf("complete diagnosis: %+v, evidence: %+v", got, got.Evidence)
	}
	if got := evaluate(server, server); !got.Pass || got.StrictPass || *got.Evidence.Completeness != 0.5 ||
		*got.Evidence.Correctness != 1 || !slices.Equal(got.Evidence.Missing, []diagnosis.Claim{dependency.Claim}) {
		t.Fatalf("duplicate evidence: %+v, evidence: %+v", got, got.Evidence)
	}
	contrary := server
	contrary.Finding = diagnosis.Normal
	if got := evaluate(server, dependency, contrary); got.StrictPass || got.Evidence.Contradictions != 1 ||
		got.Evidence.Established != 2 || got.Evidence.Resolved != 3 || got.Evidence.Correct != 2 {
		t.Fatalf("contradictory evidence: %+v", got.Evidence)
	}
	if got := evaluate(); got.Pass || got.StrictPass {
		t.Fatalf("empty diagnosis passed: %+v", got)
	}
}

func TestInventoryTimeoutRequiresInventoryServerLatency(t *testing.T) {
	dir := filepath.Join("..", "..", "scenarios", "inventory-timeout")
	sc, err := scenarios.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	gt, err := LoadGroundTruth(dir)
	if err != nil {
		t.Fatal(err)
	}
	caller := metricEvidence(1, diagnosis.CheckoutService, diagnosis.DependencyLatency, diagnosis.Elevated)
	server := metricEvidence(2, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Elevated)
	record := runner.RunRecord{FaultAppliedAt: faultTime, Result: agent.Result{
		Diagnosis: diagnosis.Diagnosis{
			IncidentID: sc.Incident.IncidentID,
			RootCause:  diagnosis.RootCause{Code: "INVENTORY_DOWNSTREAM_LATENCY", Summary: "Inventory requests exceed the caller deadline"},
			Confidence: 0.9,
			Evidence:   []diagnosis.Evidence{caller},
		},
		ToolCalls: []agent.ToolCall{
			recordedCall(t, 1, caller.Tool, metricOutput(caller.Service, caller.Signal, "1.9", 45*time.Second)),
			recordedCall(t, 2, server.Tool, metricOutput(server.Service, server.Signal, "1.9", 45*time.Second)),
		},
	}}
	if got := Evaluate(sc, gt, record); !got.Pass || got.StrictPass ||
		!slices.Equal(got.Evidence.Missing, []diagnosis.Claim{server.Claim}) {
		t.Fatalf("caller-only diagnosis: result = %+v, evidence = %+v", got, got.Evidence)
	}
	record.Result.Diagnosis.Evidence = append(record.Result.Diagnosis.Evidence, server)
	if got := Evaluate(sc, gt, record); !got.StrictPass {
		t.Fatalf("both latency findings: result = %+v, evidence = %+v", got, got.Evidence)
	}
}

func TestCitationProvenance(t *testing.T) {
	latest := faultTime.Add(45 * time.Second).Format(time.RFC3339)
	claim := diagnosis.Claim{Service: diagnosis.InventoryService, Signal: diagnosis.ServerLatency, Finding: diagnosis.Elevated}
	metric := metricOutput(claim.Service, claim.Signal, "0.8", 45*time.Second)
	log := tools.LogResult{Entries: []tools.LogEntry{{
		Service: claim.Service, Time: latest, Message: "request",
		Attributes: map[string]string{"route": "/inventory", "duration_ms": "800"},
	}}}
	get := tools.Trace{Spans: []tools.TraceSpan{{
		Service: claim.Service, Start: latest, Kind: "server", DurationMS: 800, Attributes: map[string]string{"http.request.method": "GET"},
	}}}
	search := tools.TraceSearchResult{Traces: []tools.TraceSummary{{Spans: []tools.MatchedSpan{{Service: claim.Service}}}}}
	for _, tc := range []struct {
		name, tool  string
		output      any
		citation    diagnosis.Citation
		wantCorrect bool
	}{
		{"metric sample", "query_metrics", metric, diagnosis.Citation{ItemIndex: new(0), SampleIndex: new(0)}, true},
		{"trace get span", "query_traces", get, diagnosis.Citation{ItemIndex: new(0)}, true},
		{"trace search span", "query_traces", search, diagnosis.Citation{ItemIndex: new(0), TraceIndex: new(0)}, false},
		{"log entry", "query_logs", log, diagnosis.Citation{ItemIndex: new(0)}, true},
		{"health status", "inspect_service", tools.ServiceInfo{Name: claim.Service, Status: "healthy"}, diagnosis.Citation{Field: "status"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := diagnosis.Evidence{Tool: tc.tool, Claim: claim, Citation: tc.citation}
			item.Citation.ToolCallSeq = 1
			call := recordedCall(t, 1, tc.tool, tc.output)
			score := scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{call}}, faultTime)
			if score.Resolved != 1 || (score.Correct == 1) != tc.wantCorrect || score.Completeness != nil {
				t.Fatalf("score = %+v", score)
			}
			for _, bad := range []struct {
				change func(*diagnosis.Evidence, *agent.ToolCall)
				reason string
			}{
				{func(e *diagnosis.Evidence, _ *agent.ToolCall) { e.Citation.ToolCallSeq++ }, "successful recorded call"},
				{func(_ *diagnosis.Evidence, c *agent.ToolCall) { c.ErrorCode = tools.ErrInvalidInput }, "successful recorded call"},
				{func(_ *diagnosis.Evidence, c *agent.ToolCall) { c.Tool = "different" }, "does not match"},
				{func(e *diagnosis.Evidence, _ *agent.ToolCall) { e.Service = diagnosis.CheckoutService }, "different or unidentified service"},
				{func(_ *diagnosis.Evidence, c *agent.ToolCall) { c.Output = json.RawMessage(`{"truncated":true}`) }, "does not resolve"},
			} {
				badItem, badCall := item, call
				bad.change(&badItem, &badCall)
				s := scoreEvidence([]diagnosis.Evidence{badItem}, nil, agent.Result{ToolCalls: []agent.ToolCall{badCall}}, faultTime)
				if s.Resolved != 0 || s.Correct != 0 || len(s.Issues) != 1 || !strings.Contains(s.Issues[0].Reason, bad.reason) {
					t.Errorf("bad citation (%s): %+v", bad.reason, s)
				}
			}
		})
	}
}

func TestMetricEvidenceChecksReturnedSamples(t *testing.T) {
	item := metricEvidence(1, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Elevated)
	for _, tc := range []struct {
		value     string
		elapsed   time.Duration
		supported bool
	}{
		{"0.499", 45 * time.Second, false},
		{"0.5", 45 * time.Second, true},
		{"NaN", 45 * time.Second, false},
		{"+Inf", 45 * time.Second, false},
		{"", 45 * time.Second, false},
		{"0.8", -time.Second, false},
		{"0.8", 61 * time.Second, false},
	} {
		call := recordedCall(t, 1, item.Tool, metricOutput(item.Service, item.Signal, tc.value, tc.elapsed))
		score := scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{call}}, faultTime)
		if score.Resolved != 1 || (score.Correct == 1) != tc.supported {
			t.Errorf("%+v produced %+v", tc, score)
		}
	}
	custom := metricOutput(item.Service, item.Signal, "0.8", 45*time.Second)
	custom.Measurement = nil
	res := agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, custom)}}
	assertDirectEvidence(t, scoreEvidence([]diagnosis.Evidence{item}, nil, res, faultTime),
		"signal and finding need a standard measurement")

	item.Finding = diagnosis.Normal
	item.Citation.SampleIndex = new(2)
	for _, tc := range []struct {
		offsets []int
		middle  string
		valid   bool
	}{
		{[]int{30, 35, 40}, "0.04", true},
		{[]int{35, 40, 45}, "0.04", true},
		{[]int{5, 10, 15}, "0.04", false},
		{[]int{25, 30, 35}, "0.04", false},
		{[]int{30, 35, 40}, "0.5", false},
		{[]int{30, 35, 40}, "NaN", false},
		{[]int{20, 35, 40}, "0.04", false},
		{[]int{30, 35, 35}, "0.04", false},
		{[]int{-5, 0, 5}, "0.04", false},
	} {
		result := metricOutput(item.Service, item.Signal, "0.04", 45*time.Second)
		result.Series[0].Value = nil
		for i, offset := range tc.offsets {
			value := "0.04"
			if i == 1 {
				value = tc.middle
			}
			result.Series[0].Values = append(result.Series[0].Values, tools.Sample{
				Time: faultTime.Add(time.Duration(offset) * time.Second).Format(time.RFC3339), Value: value,
			})
		}
		score := scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, result)}}, faultTime)
		if (score.Correct == 1) != tc.valid {
			t.Errorf("%+v produced %+v", tc, score)
		}
	}
}

func TestEvidenceTimestampWindow(t *testing.T) {
	item := metricEvidence(1, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Elevated)
	callAt := func(sampleTime string) agent.ToolCall {
		result := tools.MetricResult{
			Measurement: &tools.Measurement{Service: item.Service, Signal: item.Signal},
			Series: []tools.Series{{
				Labels: map[string]string{"job": item.Service},
				Value:  &tools.Sample{Time: sampleTime, Value: "0.8"},
			}},
		}
		return recordedCall(t, 1, item.Tool, result)
	}
	validAt := faultTime.Add(45 * time.Second).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name        string
		faultAt     time.Time
		call        agent.ToolCall
		reason      string
		wantCorrect bool
	}{
		{"valid", faultTime, callAt(validAt), "", true},
		{"no fault time", time.Time{}, callAt(validAt), "fault application time is unavailable", false},
		{"malformed timestamp", faultTime, callAt("not-a-time"), "missing or malformed", false},
		{"before incident", faultTime, callAt(faultTime.Add(-time.Second).Format(time.RFC3339Nano)), "before the incident", false},
		{"after cited call", faultTime, callAt(faultTime.Add(2 * time.Minute).Format(time.RFC3339Nano)), "after the cited call", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			score := scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{tc.call}}, tc.faultAt)
			if (score.Correct == 1) != tc.wantCorrect {
				t.Fatalf("correct = %d, want %v; score = %+v", score.Correct, tc.wantCorrect, score)
			}
			if tc.reason != "" && (len(score.Issues) != 1 || !strings.Contains(score.Issues[0].Reason, tc.reason)) {
				t.Fatalf("issues = %+v, want reason containing %q", score.Issues, tc.reason)
			}
		})
	}
}

func TestNormalFindingRequiresDenseSamples(t *testing.T) {
	item := metricEvidence(1, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Normal)
	item.Citation.SampleIndex = new(4)
	result := metricOutput(item.Service, item.Signal, "0.04", 45*time.Second)
	result.Series[0].Value = nil
	for _, offset := range []int{30, 37, 44, 51, 58} {
		result.Series[0].Values = append(result.Series[0].Values, tools.Sample{
			Time: faultTime.Add(time.Duration(offset) * time.Second).Format(time.RFC3339), Value: "0.04",
		})
	}
	score := scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, result)}}, faultTime)
	if score.Resolved != 1 || score.Correct != 0 || len(score.Issues) != 1 ||
		!strings.Contains(score.Issues[0].Reason, "continuous below-threshold samples") {
		t.Fatalf("score = %+v", score)
	}
}

func TestAvailabilityAndTimeoutNeedDirectObservations(t *testing.T) {
	item := diagnosis.Evidence{
		Tool: "inspect_service", Claim: diagnosis.Claim{Service: diagnosis.CheckoutService, Signal: diagnosis.Availability, Finding: diagnosis.Unavailable},
		Citation: diagnosis.Citation{ToolCallSeq: 1, Field: "status"},
	}
	health := func(status string) agent.ToolCall {
		return recordedCall(t, 1, item.Tool, tools.ServiceInfo{Name: item.Service, Status: status})
	}
	for _, tc := range []struct {
		call agent.ToolCall
		want int
	}{{health("unreachable"), 1}, {health("healthy"), 0}, {health(""), 0}} {
		if score := scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{tc.call}}, faultTime); score.Correct != tc.want {
			t.Errorf("availability: %+v", score)
		}
	}
	item.Tool, item.Signal, item.Finding = "query_logs", diagnosis.Timeouts, diagnosis.Elevated
	item.Citation = diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0)}
	log := tools.LogResult{Entries: []tools.LogEntry{{
		Service: item.Service, Message: "inventory lookup failed", Time: faultTime.Add(time.Second).Format(time.RFC3339),
		Attributes: map[string]string{"error_kind": "timeout"},
	}}}
	score := func(result tools.LogResult) EvidenceScore {
		return scoreEvidence([]diagnosis.Evidence{item}, nil, agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, result)}}, faultTime)
	}
	if got := score(log); got.Correct != 1 {
		t.Errorf("direct timeout: %+v", got)
	}
	if got := score(tools.LogResult{}); got.Resolved != 0 || got.Correct != 0 {
		t.Errorf("empty logs: %+v", got)
	}
	item.Signal, item.Finding = diagnosis.Availability, diagnosis.Unavailable
	if got := score(log); got.Correct != 0 {
		t.Errorf("timeout log scored as unavailable: %+v", got)
	}
}

func TestTraceCitationRequiresCorrectSelector(t *testing.T) {
	item := diagnosis.Evidence{
		Tool: "query_traces", Claim: diagnosis.Claim{Service: diagnosis.InventoryService, Signal: diagnosis.ServerErrors, Finding: diagnosis.Elevated},
		Citation: diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0)},
	}
	lookup := tools.Trace{Spans: []tools.TraceSpan{{Service: item.Service}}}
	search := tools.TraceSearchResult{Traces: []tools.TraceSummary{{Spans: []tools.MatchedSpan{{Service: item.Service}}}}}
	for _, tc := range []struct {
		name       string
		output     any
		traceIndex *int
		resolved   int
		reason     string
	}{
		{"lookup selector for search", search, nil, 0, missingObservation},
		{"search selector for lookup", lookup, new(0), 0, missingObservation},
		{"search span is provenance only", search, new(0), 1, "trace search span lacks the fields needed to verify the finding"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item.Citation.TraceIndex = tc.traceIndex
			res := agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, tc.output)}}
			got := scoreEvidence([]diagnosis.Evidence{item}, nil, res, faultTime)
			if got.Resolved != tc.resolved || got.Correct != 0 || len(got.Issues) != 1 || got.Issues[0].Reason != tc.reason {
				t.Fatalf("score = %+v, want reason %q", got, tc.reason)
			}
		})
	}
}

func TestCitationRequiresToolResultFromEarlierRequest(t *testing.T) {
	sc, gt := loadRepoScenario(t)
	d := correctDiagnosis()
	item := metricEvidence(1, diagnosis.InventoryService, diagnosis.ServerLatency, diagnosis.Elevated)
	d.Evidence = []diagnosis.Evidence{item}
	call := recordedCall(t, 1, item.Tool, metricOutput(item.Service, item.Signal, "0.8", 45*time.Second))
	call.LLMRequest = 2
	record := runner.RunRecord{FaultAppliedAt: faultTime, Result: agent.Result{
		Diagnosis: d, Stats: agent.Stats{LLMRequests: 2}, ToolCalls: []agent.ToolCall{call},
	}}
	got := Evaluate(sc, gt, record)
	if !got.Valid || got.Evidence.Resolved != 0 || len(got.Evidence.Issues) != 1 ||
		got.Evidence.Issues[0].Reason != "cited tool result was unavailable at submission" {
		t.Fatalf("same request: result = %+v, evidence = %+v", got, got.Evidence)
	}

	record.Result.Stats.LLMRequests++
	got = Evaluate(sc, gt, record)
	if !got.Valid || got.Evidence.Resolved != 1 || got.Evidence.Correct != 1 {
		t.Fatalf("previous request: result = %+v, evidence = %+v", got, got.Evidence)
	}
}

func TestDirectSpanEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, signal, kind, method, code, status string
		durationMS                               float64
		elapsed                                  time.Duration
		reason                                   string
	}{
		{name: "server 5xx", signal: diagnosis.ServerErrors, kind: "server", code: "503"},
		{name: "dependency 5xx", signal: diagnosis.DependencyErrors, kind: "client", code: "500"},
		{name: "dependency transport failure", signal: diagnosis.DependencyErrors, kind: "client", method: "GET", status: "error"},
		{name: "server 4xx", signal: diagnosis.ServerErrors, kind: "server", code: "404", status: "error", reason: "status code is not an error"},
		{name: "dependency 2xx", signal: diagnosis.DependencyErrors, kind: "client", code: "200", reason: "status code is not an error"},
		{name: "dependency 4xx marked as span error", signal: diagnosis.DependencyErrors, kind: "client", code: "404", status: "error", reason: "status code is not an error"},
		{name: "server error wrong kind", signal: diagnosis.ServerErrors, kind: "client", code: "500", reason: "span kind does not match the signal"},
		{name: "dependency error wrong kind", signal: diagnosis.DependencyErrors, kind: "server", code: "500", reason: "span kind does not match the signal"},
		{name: "non-HTTP client error", signal: diagnosis.DependencyErrors, kind: "client", status: "error", reason: "span lacks HTTP attributes"},
		{name: "latency wrong kind", signal: diagnosis.ServerLatency, kind: "client", method: "GET", durationMS: 800, reason: "span kind does not match the signal"},
		{name: "latency missing method", signal: diagnosis.DependencyLatency, kind: "client", code: "200", durationMS: 800, reason: "span lacks HTTP attributes"},
		{name: "below latency threshold", signal: diagnosis.ServerLatency, kind: "server", method: "GET", durationMS: 499, reason: "duration is below the threshold"},
		{name: "pre-incident error", signal: diagnosis.ServerErrors, kind: "server", code: "500", elapsed: -time.Second, reason: "observation timestamp is before the incident"},
		{name: "error after call", signal: diagnosis.DependencyErrors, kind: "client", code: "500", elapsed: 61 * time.Second, reason: "observation timestamp is after the cited call"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := diagnosis.Evidence{
				Tool: "query_traces", Claim: diagnosis.Claim{Service: diagnosis.InventoryService, Signal: tc.signal, Finding: diagnosis.Elevated},
				Citation: diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0)},
			}
			trace := tools.Trace{Spans: []tools.TraceSpan{{
				Service: item.Service, Start: faultTime.Add(tc.elapsed).Format(time.RFC3339),
				Kind: tc.kind, DurationMS: tc.durationMS, Status: tc.status,
				Attributes: map[string]string{"http.request.method": tc.method, "http.response.status_code": tc.code},
			}}}
			res := agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, trace)}}
			assertDirectEvidence(t, scoreEvidence([]diagnosis.Evidence{item}, nil, res, faultTime), tc.reason)
		})
	}
}

func TestDirectLogEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, signal, finding, message, route, status, duration string
		elapsed                                                 time.Duration
		reason                                                  string
	}{
		{name: "server 5xx", signal: diagnosis.ServerErrors, finding: diagnosis.Elevated, message: "request", route: "/inventory", status: "500"},
		{name: "server 4xx", signal: diagnosis.ServerErrors, finding: diagnosis.Elevated, message: "request", route: "/inventory", status: "429", reason: "status code is not an error"},
		{name: "server 2xx", signal: diagnosis.ServerErrors, finding: diagnosis.Elevated, message: "request", route: "/inventory", status: "200", reason: "status code is not an error"},
		{name: "non-request error log", signal: diagnosis.ServerErrors, finding: diagnosis.Elevated, message: "other", route: "/inventory", status: "500", reason: "log is not a request or timeout event"},
		{name: "single normal error observation", signal: diagnosis.ServerErrors, finding: diagnosis.Normal, message: "request", route: "/inventory", status: "200", reason: "signal and finding need a standard measurement"},
		{name: "non-request latency log", signal: diagnosis.ServerLatency, finding: diagnosis.Elevated, message: "other", route: "/inventory", duration: "800", reason: "log is not a request or timeout event"},
		{name: "request missing route", signal: diagnosis.ServerLatency, finding: diagnosis.Elevated, message: "request", duration: "800", reason: "log is not a request or timeout event"},
		{name: "below latency threshold", signal: diagnosis.ServerLatency, finding: diagnosis.Elevated, message: "request", route: "/inventory", duration: "400", reason: "duration is below the threshold"},
		{name: "pre-incident request", signal: diagnosis.ServerErrors, finding: diagnosis.Elevated, message: "request", route: "/inventory", status: "500", elapsed: -time.Second, reason: "observation timestamp is before the incident"},
		{name: "request after call", signal: diagnosis.ServerLatency, finding: diagnosis.Elevated, message: "request", route: "/inventory", duration: "800", elapsed: 61 * time.Second, reason: "observation timestamp is after the cited call"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := diagnosis.Evidence{
				Tool: "query_logs", Claim: diagnosis.Claim{Service: diagnosis.InventoryService, Signal: tc.signal, Finding: tc.finding},
				Citation: diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0)},
			}
			log := tools.LogResult{Entries: []tools.LogEntry{{
				Service: item.Service, Time: faultTime.Add(tc.elapsed).Format(time.RFC3339), Message: tc.message,
				Attributes: map[string]string{"route": tc.route, "status": tc.status, "duration_ms": tc.duration},
			}}}
			res := agent.Result{ToolCalls: []agent.ToolCall{recordedCall(t, 1, item.Tool, log)}}
			assertDirectEvidence(t, scoreEvidence([]diagnosis.Evidence{item}, nil, res, faultTime), tc.reason)
		})
	}
}

func assertDirectEvidence(t *testing.T, got EvidenceScore, reason string) {
	t.Helper()
	if got.Resolved != 1 || (got.Correct == 1) != (reason == "") {
		t.Fatalf("score = %+v, want reason %q", got, reason)
	}
	if reason != "" && (len(got.Issues) != 1 || got.Issues[0].Reason != reason) {
		t.Fatalf("issues = %+v, want reason %q", got.Issues, reason)
	}
}
