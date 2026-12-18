// Package evaluation scores a diagnosis against a scenario's ground truth.
//
// This is the only package that reads ground-truth.yaml. The investigation
// agent and its tools must never import it.
package evaluation

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"go.yaml.in/yaml/v3"

	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
)

// GroundTruthFileName is the ground-truth file within a scenario directory.
const GroundTruthFileName = "ground-truth.yaml"

var codePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// GroundTruth is the known answer for a scenario.
type GroundTruth struct {
	ExpectedRootCause ExpectedRootCause     `yaml:"expected_root_cause"`
	RequiredEvidence  []EvidenceRequirement `yaml:"required_evidence"`
}

// ExpectedRootCause is the root-cause code a correct diagnosis must report.
type ExpectedRootCause struct {
	Code string `yaml:"code"`
}

// LoadGroundTruth reads and validates dir/ground-truth.yaml.
func LoadGroundTruth(dir string) (GroundTruth, error) {
	value, _, err := LoadGroundTruthWithHash(dir)
	return value, err
}

// LoadGroundTruthWithHash also returns the SHA-256 of the bytes used to load the definition.
func LoadGroundTruthWithHash(dir string) (GroundTruth, string, error) {
	path := filepath.Join(dir, GroundTruthFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		return GroundTruth{}, "", fmt.Errorf("read ground truth: %w", err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var gt GroundTruth
	if err := dec.Decode(&gt); err != nil {
		return GroundTruth{}, "", fmt.Errorf("parse %s: %w", path, err)
	}
	if !codePattern.MatchString(gt.ExpectedRootCause.Code) {
		return GroundTruth{}, "", fmt.Errorf("invalid ground truth %s: expected_root_cause.code must be UPPER_SNAKE_CASE, got %q",
			path, gt.ExpectedRootCause.Code)
	}
	// An expected code the agent cannot choose would make the scenario unpassable.
	if !diagnosis.IsKnownCode(gt.ExpectedRootCause.Code) {
		return GroundTruth{}, "", fmt.Errorf("invalid ground truth %s: expected_root_cause.code %q is not in diagnosis.Codes",
			path, gt.ExpectedRootCause.Code)
	}
	if err := validateRequirements(gt.RequiredEvidence); err != nil {
		return GroundTruth{}, "", fmt.Errorf("invalid ground truth %s: %w", path, err)
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		return GroundTruth{}, "", fmt.Errorf("parse %s: expected exactly one YAML document", path)
	}
	return gt, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// Result is the outcome of evaluating one diagnosis.
type Result struct {
	ScenarioID string
	Expected   string
	// Actual is the diagnosed root-cause code, or empty if the diagnosis was
	// invalid.
	Actual string
	// Valid means the diagnosis is valid and refers to the scenario's incident.
	Valid      bool
	Pass       bool
	StrictPass bool
	Evidence   *EvidenceScore
	// Reason explains a failure. Empty on pass.
	Reason string
}

// Evaluate compares d against gt for scenario s. A diagnosis passes only if
// it is valid, refers to the scenario's incident, and reports the expected
// root-cause code.
func Evaluate(s scenarios.Scenario, gt GroundTruth, record runner.RunRecord) Result {
	d := record.Result.Diagnosis
	r := Result{ScenarioID: s.ID, Expected: gt.ExpectedRootCause.Code}

	if err := d.Validate(); err != nil {
		r.Reason = "invalid diagnosis: " + err.Error()
		return r
	}
	r.Actual = d.RootCause.Code

	if d.IncidentID != s.Incident.IncidentID {
		r.Reason = fmt.Sprintf("diagnosis is for incident %q, want %q", d.IncidentID, s.Incident.IncidentID)
		return r
	}
	r.Valid = true
	score := scoreEvidence(d.Evidence, gt.RequiredEvidence, record.Result, record.FaultAppliedAt)
	r.Evidence = &score
	if d.RootCause.Code != gt.ExpectedRootCause.Code {
		r.Reason = "root cause does not match ground truth"
	} else {
		r.Pass = true
		r.StrictPass = score.Items > 0 && score.Correct == score.Items &&
			score.Required > 0 && score.Established == score.Required && score.Contradictions == 0
	}
	return r
}

// WriteReport writes a human-readable summary of r.
func WriteReport(w io.Writer, r Result) error {
	actual := r.Actual
	if actual == "" {
		actual = "(none)"
	}
	verdict := "PASS"
	if !r.Pass {
		verdict = "FAIL"
	}

	_, err := fmt.Fprintf(w, "Scenario: %s\n\nExpected:\n%s\n\nActual:\n%s\n\nResult:\n%s\n",
		r.ScenarioID, r.Expected, actual, verdict)
	if err == nil && r.Reason != "" {
		_, err = fmt.Fprintf(w, "\nReason:\n%s\n", r.Reason)
	}
	if err == nil && r.Evidence != nil {
		s := r.Evidence
		_, err = fmt.Fprintf(w, "\nStrict pass: %t\nEvidence: provenance %s, correctness %s, completeness %s\n",
			r.StrictPass, percentage(s.ProvenanceCoverage), percentage(s.Correctness), percentage(s.Completeness))
		for _, issue := range s.Issues {
			if err != nil {
				break
			}
			_, err = fmt.Fprintf(w, "  evidence[%d], call %d, %s/%s/%s: %s\n", issue.ItemIndex,
				issue.ToolCallSeq, issue.Claim.Service, issue.Claim.Signal, issue.Claim.Finding, issue.Reason)
		}
		for _, claim := range s.Missing {
			if err != nil {
				break
			}
			_, err = fmt.Fprintf(w, "  evidence[—], call —, %s/%s/%s: %s\n",
				claim.Service, claim.Signal, claim.Finding, missingFindingReason)
		}
	}
	return err
}
