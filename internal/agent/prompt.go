package agent

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/incident"
	"github.com/ipekutku/ai-sre-agent/internal/llm"
)

// Fingerprint identifies the model-facing instructions, tool definitions and taxonomy.
func (a *Agent) Fingerprint() (string, error) {
	data, err := json.Marshal(struct {
		System           string
		IncidentTemplate string
		SubmissionNudge  string
		Tools            []llm.Tool
		ToolSuccess      string
		ToolError        string
	}{
		System: systemPrompt, IncidentTemplate: incidentPrompt(incident.Incident{}),
		SubmissionNudge: nudgeSubmit, Tools: a.toolDefinitions(),
		ToolSuccess: toolSuccessText(1, json.RawMessage(`{}`)),
		ToolError:   errorText(1, "example", "example"),
	})
	if err != nil {
		return "", fmt.Errorf("encode agent fingerprint: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// submitToolName is the tool the model calls to finish an investigation.
// It is handled by the loop itself, not the tool registry.
const submitToolName = "submit_diagnosis"

// systemPrompt is identical for every investigation. It must stay
// scenario-neutral: no hints about any particular incident's cause.
var systemPrompt = func() string {
	var codes strings.Builder
	for _, c := range diagnosis.Codes {
		fmt.Fprintf(&codes, "- %s: %s\n", c.Code, c.Description)
	}
	return `You are an SRE investigating a production incident in a system of HTTP services.

You can observe the system only through the tools provided. Base every conclusion on what the
tools return; do not assume facts you have not observed.

Investigate before concluding:
- Check the alerted service and the services it depends on.
- Compare current behaviour with earlier behaviour (range queries help).
- Metrics show aggregate behaviour; traces show how individual requests spent their time and
  where they failed across services; logs record what each service reported while handling a
  request, including error messages.
- Separate a service's own latency and errors from those of its dependencies, and confirm a
  suspected cause from more than one angle before accepting it.
- Rule out the plausible alternatives the evidence allows you to rule out.

When you have enough evidence, call ` + submitToolName + ` exactly once. Choose the root-cause code that
best matches the evidence:
` + codes.String() + `
Cite the returned observations that support each structured claim. Tool responses wrap the
original data in result and give its tool_call_seq. Use zero-based indices into the arrays as
returned. Prefer query_metrics measurements for aggregate latency and error claims, and
cite direct timeout or availability observations. Cite a full trace lookup for a span's role
and timing. For normal quantitative behavior, cite a sample from a 1 or 2 minute standard
measurement range showing consecutive normal readings at most five seconds apart. An empty
search does not establish a normal or unavailable finding.`
}()

func incidentPrompt(inc incident.Incident) string {
	b, _ := json.MarshalIndent(inc, "", "  ")
	return "A new incident was raised:\n\n" + string(b) + "\n\nInvestigate it and submit your diagnosis."
}

const nudgeSubmit = "Continue the investigation with the tools, or call " + submitToolName +
	" if you have enough evidence. Reply only through tool calls."

// submitTool describes submit_diagnosis to the model.
var submitTool = func() llm.Tool {
	codes := make([]string, 0, len(diagnosis.Codes))
	for _, c := range diagnosis.Codes {
		codes = append(codes, c.Code)
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"root_cause": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code":    map[string]any{"type": "string", "enum": codes},
					"summary": map[string]any{"type": "string", "description": "One or two sentences explaining the cause"},
				},
				"required":             []string{"code", "summary"},
				"additionalProperties": false,
			},
			"confidence": map[string]any{"type": "number", "minimum": 0, "maximum": 1},
			"evidence": map[string]any{
				"type":     "array",
				"minItems": 1,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"source":      map[string]any{"type": "string", "description": "Tool or system the observation came from, e.g. prometheus"},
						"observation": map[string]any{"type": "string", "description": "What was observed, with concrete values"},
						"tool":        map[string]any{"type": "string", "enum": diagnosis.EvidenceTools()},
						"service":     map[string]any{"type": "string", "enum": diagnosis.Services(), "description": "Service that emitted the observation, including the caller for dependency signals"},
						"signal":      map[string]any{"type": "string", "enum": diagnosis.Signals()},
						"finding":     map[string]any{"type": "string", "enum": diagnosis.Findings(), "description": "Structured claims describe the incident period. Put baseline comparisons in observation. Use available or unavailable for availability, elevated or normal for other signals."},
						"citation": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"tool_call_seq": map[string]any{"type": "integer", "minimum": 1, "description": "Sequence from the tool response"},
								"item_index":    map[string]any{"type": "integer", "minimum": 0, "description": "Index in series, spans, or entries; supply for metrics, traces and logs"},
								"sample_index":  map[string]any{"type": "integer", "minimum": 0, "description": "Metrics only: index in values, or 0 for an instant value"},
								"trace_index":   map[string]any{"type": "integer", "minimum": 0, "description": "Trace search only: index in traces containing the selected span"},
								"field":         map[string]any{"type": "string", "enum": []string{"status"}, "description": "Required for inspect_service only"},
							},
							"required":             []string{"tool_call_seq"},
							"additionalProperties": false,
						},
					},
					"required":             []string{"source", "observation", "tool", "service", "signal", "finding", "citation"},
					"additionalProperties": false,
				},
			},
			"recommended_actions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
		"required":             []string{"root_cause", "confidence", "evidence", "recommended_actions"},
		"additionalProperties": false,
	}
	b, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	return llm.Tool{
		Name:        submitToolName,
		Description: "Submit the final diagnosis. Ends the investigation.",
		InputSchema: b,
	}
}()

// submission is the input of submit_diagnosis. The incident ID is filled in
// by the loop, not the model.
type submission struct {
	RootCause          diagnosis.RootCause  `json:"root_cause"`
	Confidence         float64              `json:"confidence"`
	Evidence           []diagnosis.Evidence `json:"evidence"`
	RecommendedActions []string             `json:"recommended_actions"`
}

func parseSubmission(input json.RawMessage, incidentID string) (diagnosis.Diagnosis, error) {
	dec := json.NewDecoder(strings.NewReader(string(input)))
	dec.DisallowUnknownFields()
	var s submission
	if err := dec.Decode(&s); err != nil {
		return diagnosis.Diagnosis{}, fmt.Errorf("input does not match the schema: %w", err)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		return diagnosis.Diagnosis{}, fmt.Errorf("unexpected data after diagnosis submission")
	}
	d := diagnosis.Diagnosis{
		IncidentID:         incidentID,
		RootCause:          s.RootCause,
		Confidence:         s.Confidence,
		Evidence:           s.Evidence,
		RecommendedActions: s.RecommendedActions,
	}
	if d.RecommendedActions == nil {
		d.RecommendedActions = []string{}
	}
	return d, d.Validate()
}
