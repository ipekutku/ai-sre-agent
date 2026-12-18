package evaluation

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
)

var repoScenarioDir = filepath.Join("..", "..", "scenarios", "inventory-latency")

func loadRepoScenario(t *testing.T) (scenarios.Scenario, GroundTruth) {
	t.Helper()
	s, err := scenarios.Load(repoScenarioDir)
	if err != nil {
		t.Fatalf("load scenario: %v", err)
	}
	gt, err := LoadGroundTruth(repoScenarioDir)
	if err != nil {
		t.Fatalf("load ground truth: %v", err)
	}
	return s, gt
}

func correctDiagnosis() diagnosis.Diagnosis {
	return diagnosis.Diagnosis{
		IncidentID: "inc-001",
		RootCause: diagnosis.RootCause{
			Code:    "INVENTORY_DOWNSTREAM_LATENCY",
			Summary: "checkout-api latency is caused by inventory-api latency",
		},
		Confidence: 0.9,
		Evidence: []diagnosis.Evidence{
			{Source: "prometheus", Observation: "inventory-api p95 latency rose from ~25ms to ~990ms", Tool: "query_metrics", Claim: diagnosis.Claim{Service: diagnosis.InventoryService, Signal: diagnosis.ServerLatency, Finding: diagnosis.Elevated}, Citation: diagnosis.Citation{ToolCallSeq: 1, ItemIndex: new(0), SampleIndex: new(0)}},
		},
	}
}

// Validate the full ground truth for every repository scenario, and ensure the
// incident does not reveal the expected code.
func TestLoadRepositoryGroundTruths(t *testing.T) {
	root := filepath.Join("..", "..", "scenarios")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		s, err := scenarios.Load(dir)
		if err != nil {
			t.Errorf("load scenario: %v", err)
			continue
		}
		gt, err := LoadGroundTruth(dir)
		if err != nil {
			t.Errorf("load ground truth: %v", err)
			continue
		}
		inc := strings.ToUpper(s.Incident.Alert + " " + s.Incident.Description)
		if code := gt.ExpectedRootCause.Code; strings.Contains(inc, code) || strings.Contains(inc, strings.ReplaceAll(code, "_", " ")) {
			t.Errorf("%s: incident reveals expected code %s: %+v", s.ID, code, s.Incident)
		}
		n++
	}
	if n == 0 {
		t.Fatal("no scenarios loaded")
	}

	_, gt := loadRepoScenario(t)
	if gt.ExpectedRootCause.Code != "INVENTORY_DOWNSTREAM_LATENCY" {
		t.Errorf("%s expected code = %q", repoScenarioDir, gt.ExpectedRootCause.Code)
	}
}

func TestEvaluate(t *testing.T) {
	s, gt := loadRepoScenario(t)

	tests := []struct {
		name       string
		mutate     func(*diagnosis.Diagnosis)
		wantPass   bool
		wantActual string
		wantReason string
	}{
		{
			name:       "correct",
			mutate:     func(*diagnosis.Diagnosis) {},
			wantPass:   true,
			wantActual: "INVENTORY_DOWNSTREAM_LATENCY",
		},
		{
			name:       "wrong root cause",
			mutate:     func(d *diagnosis.Diagnosis) { d.RootCause.Code = "CHECKOUT_RESOURCE_SATURATION" },
			wantActual: "CHECKOUT_RESOURCE_SATURATION",
			wantReason: "does not match ground truth",
		},
		{
			name:       "wrong incident",
			mutate:     func(d *diagnosis.Diagnosis) { d.IncidentID = "inc-999" },
			wantActual: "INVENTORY_DOWNSTREAM_LATENCY",
			wantReason: `incident "inc-999"`,
		},
		{
			name:       "correct code but no evidence",
			mutate:     func(d *diagnosis.Diagnosis) { d.Evidence = nil },
			wantReason: "invalid diagnosis",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := correctDiagnosis()
			tt.mutate(&d)
			r := Evaluate(s, gt, runner.RunRecord{Result: agent.Result{Diagnosis: d}})

			if r.Pass != tt.wantPass || r.Actual != tt.wantActual || !strings.Contains(r.Reason, tt.wantReason) {
				t.Errorf("result = %+v, want pass=%v actual=%q reason containing %q",
					r, tt.wantPass, tt.wantActual, tt.wantReason)
			}
			if r.ScenarioID != "inventory-latency" || r.Expected != "INVENTORY_DOWNSTREAM_LATENCY" {
				t.Errorf("result identity = %+v", r)
			}
			if tt.wantPass && r.Reason != "" {
				t.Errorf("passing result has reason %q", r.Reason)
			}
		})
	}
}

func TestWriteReport(t *testing.T) {
	tests := []struct {
		name string
		r    Result
		want string
	}{
		{
			name: "pass",
			r:    Result{ScenarioID: "inventory-latency", Expected: "A", Actual: "A", Pass: true},
			want: "Scenario: inventory-latency\n\nExpected:\nA\n\nActual:\nA\n\nResult:\nPASS\n",
		},
		{
			name: "fail without diagnosis",
			r:    Result{ScenarioID: "inventory-latency", Expected: "A", Reason: "invalid diagnosis: x"},
			want: "Scenario: inventory-latency\n\nExpected:\nA\n\nActual:\n(none)\n\nResult:\nFAIL\n\nReason:\ninvalid diagnosis: x\n",
		},
		{
			name: "missing requirement",
			r: Result{ScenarioID: "inventory-latency", Expected: "A", Actual: "A", Pass: true, Evidence: &EvidenceScore{
				Missing: []diagnosis.Claim{{Service: diagnosis.InventoryService, Signal: diagnosis.ServerLatency, Finding: diagnosis.Elevated}},
			}},
			want: "Scenario: inventory-latency\n\nExpected:\nA\n\nActual:\nA\n\nResult:\nPASS\n\nStrict pass: false\n" +
				"Evidence: provenance n/a, correctness n/a, completeness n/a\n" +
				"  evidence[—], call —, inventory-api/server_latency/elevated: required finding not established\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			if err := WriteReport(&b, tt.r); err != nil {
				t.Fatal(err)
			}
			if b.String() != tt.want {
				t.Errorf("report =\n%s\nwant\n%s", b.String(), tt.want)
			}
		})
	}
}

func TestLoadGroundTruthWithHashUsesSourceBytes(t *testing.T) {
	const source = `expected_root_cause:
  code: INVENTORY_DOWNSTREAM_LATENCY
required_evidence:
  - {service: inventory-api, signal: server_latency, finding: elevated, unit: seconds, threshold: 0.5}
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, GroundTruthFileName), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	gt, hash, err := LoadGroundTruthWithHash(dir)
	if err != nil {
		t.Fatalf("LoadGroundTruthWithHash: %v", err)
	}
	if gt.ExpectedRootCause.Code != "INVENTORY_DOWNSTREAM_LATENCY" {
		t.Errorf("code = %q", gt.ExpectedRootCause.Code)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(source))); hash != want {
		t.Errorf("hash = %s, want %s", hash, want)
	}
}

func TestLoadGroundTruthRejects(t *testing.T) {
	tests := []struct {
		name, content, wantErr string
	}{
		{"missing code", "expected_root_cause: {}\n", "UPPER_SNAKE_CASE"},
		{"lowercase code", "expected_root_cause:\n  code: inventory latency\n", "UPPER_SNAKE_CASE"},
		{"unknown field", "expected_root_cause:\n  code: X\nnotes: y\n", "field notes not found"},
		{"code not in the list", "expected_root_cause:\n  code: DISK_FULL\n", "not in diagnosis.Codes"},
		{"missing requirements", "expected_root_cause: {code: INVENTORY_ERRORS}\n", "required_evidence"},
		{"unknown service", "expected_root_cause: {code: INVENTORY_ERRORS}\nrequired_evidence: [{service: other, signal: server_errors, finding: elevated, unit: ratio, threshold: 0.2}]\n", "unknown service"},
		{"unknown signal", "expected_root_cause: {code: INVENTORY_ERRORS}\nrequired_evidence: [{service: inventory-api, signal: other, finding: elevated, unit: ratio, threshold: 0.2}]\n", "unknown signal"},
		{"incompatible finding", "expected_root_cause: {code: INVENTORY_ERRORS}\nrequired_evidence: [{service: inventory-api, signal: server_errors, finding: unavailable, unit: ratio, threshold: 0.2}]\n", "incompatible"},
		{"bad units", "expected_root_cause: {code: INVENTORY_ERRORS}\nrequired_evidence: [{service: inventory-api, signal: server_errors, finding: elevated, unit: seconds, threshold: 0.2}]\n", "unit must be"},
		{"bad threshold", "expected_root_cause: {code: INVENTORY_ERRORS}\nrequired_evidence: [{service: inventory-api, signal: server_errors, finding: elevated, unit: ratio, threshold: 2}]\n", "threshold"},
		{"no window for normal", "expected_root_cause: {code: INVENTORY_ERRORS}\nrequired_evidence: [{service: inventory-api, signal: server_errors, finding: normal, unit: ratio, threshold: 0.2}]\n", "normal_window_seconds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, GroundTruthFileName), []byte(tt.content), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadGroundTruth(dir)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}
