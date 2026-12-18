package evaluation

import (
	"fmt"
	"math"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
)

// EvidenceRequirement defines one expected finding and its acceptance rule.
// A threshold is required for quantitative claims measured in seconds or ratios.
type EvidenceRequirement struct {
	diagnosis.Claim     `yaml:",inline"`
	Unit                string   `yaml:"unit"`
	Threshold           *float64 `yaml:"threshold"`
	NormalWindowSeconds int      `yaml:"normal_window_seconds"`
}

type evidenceKey struct {
	service string
	signal  string
}

func (r EvidenceRequirement) key() evidenceKey {
	return evidenceKey{r.Service, r.Signal}
}

func validateRequirements(requirements []EvidenceRequirement) error {
	if len(requirements) == 0 {
		return fmt.Errorf("required_evidence must contain at least one entry")
	}
	seen := make(map[evidenceKey]bool, len(requirements))
	for i, r := range requirements {
		if err := r.validate(); err != nil {
			return fmt.Errorf("required_evidence[%d]: %w", i, err)
		}
		if seen[r.key()] {
			return fmt.Errorf("required_evidence[%d]: duplicate service and signal", i)
		}
		seen[r.key()] = true
	}
	return nil
}

func (r EvidenceRequirement) validate() error {
	if err := r.Claim.Validate(); err != nil {
		return err
	}
	unit, _ := signalRule(r.Signal)
	if unit == "" || (r.Signal == diagnosis.Timeouts && r.Finding == diagnosis.Normal) {
		return fmt.Errorf("no deterministic rule for %s/%s", r.Signal, r.Finding)
	}
	if r.Unit != unit {
		return fmt.Errorf("unit must be %q for %s", unit, r.Signal)
	}
	switch unit {
	case "seconds", "ratio":
		if r.Threshold == nil || math.IsNaN(*r.Threshold) || math.IsInf(*r.Threshold, 0) ||
			*r.Threshold <= 0 || (unit == "ratio" && *r.Threshold > 1) {
			return fmt.Errorf("threshold must be positive, finite, and at most 1 for ratios")
		}
	case "status", "event":
		if r.Threshold != nil {
			return fmt.Errorf("threshold is unsupported for %s", unit)
		}
	}
	if r.Finding == diagnosis.Normal {
		if r.NormalWindowSeconds < 10 || r.NormalWindowSeconds > 60 {
			return fmt.Errorf("normal_window_seconds must be between 10 and 60 for normal findings")
		}
	} else if r.NormalWindowSeconds != 0 {
		return fmt.Errorf("normal_window_seconds applies only to normal findings")
	}
	return nil
}

func signalRule(signal string) (unit string, threshold float64) {
	switch signal {
	case diagnosis.ServerLatency, diagnosis.DependencyLatency:
		return "seconds", 0.5
	case diagnosis.ServerErrors, diagnosis.DependencyErrors:
		return "ratio", 0.2
	case diagnosis.Timeouts:
		return "event", 0
	case diagnosis.Availability:
		return "status", 0
	}
	return "", 0
}

// EvidenceScore counts only structured claims. Reports contain no prose or raw tool payloads.
type EvidenceScore struct {
	Items              int               `json:"items"`
	Resolved           int               `json:"resolved"`
	Correct            int               `json:"correct"`
	Required           int               `json:"required"`
	Established        int               `json:"established"`
	Contradictions     int               `json:"contradictions"`
	ProvenanceCoverage *float64          `json:"provenance_coverage"`
	Correctness        *float64          `json:"correctness"`
	Completeness       *float64          `json:"completeness"`
	Issues             []EvidenceIssue   `json:"issues,omitempty"`
	Missing            []diagnosis.Claim `json:"missing,omitempty"`
}

const missingFindingReason = "required finding not established"

type EvidenceIssue struct {
	ItemIndex   int             `json:"item_index"`
	ToolCallSeq int             `json:"tool_call_seq"`
	Claim       diagnosis.Claim `json:"claim"`
	Reason      string          `json:"reason"`
}

func scoreEvidence(items []diagnosis.Evidence, requirements []EvidenceRequirement, result agent.Result, faultAppliedAt time.Time) EvidenceScore {
	score := EvidenceScore{Items: len(items), Required: len(requirements)}
	required := make(map[evidenceKey]EvidenceRequirement, len(requirements))
	for _, r := range requirements {
		required[r.key()] = r
	}
	bySeq := make(map[int]agent.ToolCall, len(result.ToolCalls))
	for _, call := range result.ToolCalls {
		bySeq[call.Seq] = call
	}
	established := make(map[evidenceKey]bool)
	for i, item := range items {
		key := evidenceKey{item.Service, item.Signal}
		rule, isRequired := required[key]
		contradicts := isRequired && rule.Finding != item.Finding
		if contradicts {
			score.Contradictions++
			score.addIssue(i, item, "finding contradicts a required finding")
		}
		observation, reason := resolveCitation(item, bySeq[item.Citation.ToolCallSeq], result.Stats.LLMRequests)
		if reason != "" {
			score.addIssue(i, item, reason)
			continue
		}
		score.Resolved++
		// Still resolve contrary citations, but never credit a contradictory claim.
		if contradicts {
			continue
		}
		_, threshold := signalRule(item.Signal)
		window := 10 * time.Second
		if rule.Threshold != nil {
			threshold = *rule.Threshold
		}
		if rule.NormalWindowSeconds != 0 {
			window = time.Duration(rule.NormalWindowSeconds) * time.Second
		}
		if reason := observation.supports(item.Claim, threshold, window, faultAppliedAt); reason != "" {
			score.addIssue(i, item, reason)
			continue
		}
		score.Correct++
		if isRequired {
			established[key] = true
		}
	}
	score.Established = len(established)
	for _, r := range requirements {
		if !established[r.key()] {
			score.Missing = append(score.Missing, r.Claim)
		}
	}
	score.ProvenanceCoverage = ratio(float64(score.Resolved), score.Items)
	score.Correctness = ratio(float64(score.Correct), score.Items)
	score.Completeness = ratio(float64(score.Established), score.Required)
	return score
}

func (s *EvidenceScore) addIssue(index int, item diagnosis.Evidence, reason string) {
	s.Issues = append(s.Issues, EvidenceIssue{
		ItemIndex: index, ToolCallSeq: item.Citation.ToolCallSeq, Claim: item.Claim, Reason: reason,
	})
}
