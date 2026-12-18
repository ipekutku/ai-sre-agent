package scenarios

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadRepositoryScenarios loads every directory under the repository's
// scenarios/, failing the test if any of them does not load.
func loadRepositoryScenarios(t *testing.T) []Scenario {
	t.Helper()
	root := filepath.Join("..", "..", "scenarios")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var all []Scenario
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		s, err := Load(filepath.Join(root, e.Name()))
		if err != nil {
			t.Errorf("Load: %v", err)
			continue
		}
		all = append(all, s)
	}
	if len(all) == 0 {
		t.Fatal("no scenarios loaded")
	}
	return all
}

// The repository's own scenarios must always load, and each needs its own
// incident ID because the evaluator checks the diagnosis against it.
func TestLoadRepositoryScenarios(t *testing.T) {
	seen := map[string]string{}
	for _, s := range loadRepositoryScenarios(t) {
		if other, ok := seen[s.Incident.IncidentID]; ok {
			t.Errorf("scenarios %s and %s share incident ID %q", other, s.ID, s.Incident.IncidentID)
		}
		seen[s.Incident.IncidentID] = s.ID
	}
}

// Each incident must describe the symptom only; it must not name the faulty
// service or the root-cause code.
func TestRepositoryIncidentsDoNotRevealCause(t *testing.T) {
	for _, s := range loadRepositoryScenarios(t) {
		inc := strings.ToLower(s.Incident.Alert + " " + s.Incident.Service + " " + s.Incident.Description)
		for _, leak := range []string{"inventory", "downstream", "fault", "injected"} {
			if strings.Contains(inc, leak) {
				t.Errorf("%s: incident mentions %q: %+v", s.ID, leak, s.Incident)
			}
		}
	}
}

const validYAML = `id: demo
description: test scenario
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

var errorsYAML = strings.Replace(validYAML, "type: latency\n  latency_ms: 800", "type: errors\n  error_percent: 50", 1)

func TestLoadWithHashUsesSourceBytes(t *testing.T) {
	dir := writeScenario(t, "demo", validYAML)
	s, hash, err := LoadWithHash(dir)
	if err != nil {
		t.Fatalf("LoadWithHash: %v", err)
	}
	if s.ID != "demo" {
		t.Errorf("scenario ID = %q", s.ID)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(validYAML))); hash != want {
		t.Errorf("hash = %s, want %s", hash, want)
	}
}

func TestLoadErrorsFault(t *testing.T) {
	s, err := Load(writeScenario(t, "demo", errorsYAML))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.Fault != (Fault{Service: "inventory-api", Type: "errors", ErrorPercent: 50}) {
		t.Errorf("fault = %+v", s.Fault)
	}
}

func writeScenario(t *testing.T, name, content string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLoadRejects(t *testing.T) {
	tests := []struct {
		name    string
		dir     string
		content string
		wantErr string
	}{
		{"id mismatch", "other", validYAML, `does not match directory "other"`},
		{"unknown field", "demo", validYAML + "ground_truth: X\n", "field ground_truth not found"},
		{"bad id", "Demo_1", strings.Replace(validYAML, "id: demo", "id: Demo_1", 1), "kebab-case"},
		{"invalid incident", "demo", strings.Replace(validYAML, "severity: warning", "severity: sev1", 1), "incident: severity"},
		{"unsupported fault type", "demo", strings.Replace(validYAML, "type: latency", "type: crash", 1), "unsupported type"},
		{"unsupported fault service", "demo", strings.Replace(validYAML, "service: inventory-api", "service: checkout-api", 1), "does not support fault injection"},
		{"zero latency", "demo", strings.Replace(validYAML, "latency_ms: 800", "latency_ms: 0", 1), "latency_ms must be"},
		{"latency above cap", "demo", strings.Replace(validYAML, "latency_ms: 800", "latency_ms: 60000", 1), "latency_ms must be"},
		{"latency with error_percent", "demo", strings.Replace(validYAML, "latency_ms: 800", "latency_ms: 800\n  error_percent: 50", 1), "error_percent applies only"},
		{"errors without error_percent", "demo", strings.Replace(errorsYAML, "  error_percent: 50\n", "", 1), "error_percent must be"},
		{"errors above 100 percent", "demo", strings.Replace(errorsYAML, "error_percent: 50", "error_percent: 101", 1), "error_percent must be"},
		{"errors with latency_ms", "demo", strings.Replace(errorsYAML, "error_percent: 50", "error_percent: 50\n  latency_ms: 800", 1), "latency_ms applies only"},
		{"not yaml", "demo", "id: [", "parse"},
		{"missing trigger query", "demo", strings.Replace(validYAML, "query: up", "query: ''", 1), "trigger: query is required"},
		{"bad trigger timeout", "demo", strings.Replace(validYAML, "timeout_seconds: 60", "timeout_seconds: 0", 1), "timeout_seconds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeScenario(t, tt.dir, tt.content))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(t.TempDir()); err == nil {
		t.Fatal("expected error for missing scenario.yaml")
	}
}
