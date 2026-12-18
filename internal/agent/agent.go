// Package agent runs incident investigations: it drives the LLM, dispatches
// the tools it requests, enforces budgets, and returns a validated diagnosis.
//
// The agent must never access scenario definitions or ground truth; it only
// receives an incident. A test enforces that this package does not import
// internal/scenarios or internal/evaluation.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/ipekutku/ai-sre-agent/internal/diagnosis"
	"github.com/ipekutku/ai-sre-agent/internal/incident"
	"github.com/ipekutku/ai-sre-agent/internal/llm"
	"github.com/ipekutku/ai-sre-agent/internal/tools"
)

var (
	// ErrBudgetExhausted means the LLM request budget ran out before a
	// diagnosis was submitted.
	ErrBudgetExhausted = errors.New("investigation budget exhausted without a diagnosis")
	// ErrTimeout means the investigation exceeded its maximum duration.
	ErrTimeout = errors.New("investigation timed out")
	// ErrModelStopped means the model stopped for a reason the loop cannot
	// continue from (e.g. refusal or output truncation).
	ErrModelStopped = errors.New("model stopped without a diagnosis")
)

// Config bounds an investigation and configures its tracing.
type Config struct {
	// MaxLLMRequests bounds model calls. Default 20.
	MaxLLMRequests int
	// MaxToolCalls bounds tool executions. Further tool requests are answered
	// with an error asking the model to submit. Default 15.
	MaxToolCalls int
	// MaxDuration bounds the whole investigation. Default 5m.
	MaxDuration time.Duration
	// TracerProvider records each investigation as a trace. Tool-call spans
	// come from the tools.Registry, which needs the same provider. Default: no
	// tracing.
	TracerProvider trace.TracerProvider
}

// Agent investigates incidents.
type Agent struct {
	llm    llm.Client
	tools  *tools.Registry
	cfg    Config
	logger *slog.Logger
	tracer trace.Tracer
}

// WithDefaults returns the effective investigation configuration.
func (cfg Config) WithDefaults() Config {
	if cfg.MaxLLMRequests <= 0 {
		cfg.MaxLLMRequests = 20
	}
	if cfg.MaxToolCalls <= 0 {
		cfg.MaxToolCalls = 15
	}
	if cfg.MaxDuration <= 0 {
		cfg.MaxDuration = 5 * time.Minute
	}
	return cfg
}

// New returns an Agent.
func New(client llm.Client, registry *tools.Registry, logger *slog.Logger, cfg Config) *Agent {
	cfg = cfg.WithDefaults()
	if cfg.TracerProvider == nil {
		cfg.TracerProvider = noop.NewTracerProvider()
	}
	return &Agent{llm: client, tools: registry, cfg: cfg, logger: logger, tracer: cfg.TracerProvider.Tracer(tracerScope)}
}

// Stats describes how an investigation ran. It is populated even when the
// investigation fails.
type Stats struct {
	LLMRequests     int
	ToolCalls       int
	FailedToolCalls int
	// RejectedDiagnoses counts invalid submit_diagnosis requests, which do not
	// consume the tool-call budget.
	RejectedDiagnoses int
	// DuplicateToolCalls counts dispatched calls with the same tool and
	// canonical input as an earlier call. Repetitions still execute and can be
	// useful for fresh data or recovery; this is not a wasted-work metric.
	DuplicateToolCalls int
	// InvalidToolCalls counts invalid_input and unknown_tool dispatch failures.
	InvalidToolCalls int
	// LLMRetries sums max(Attempts-1, 0), including failed generations.
	LLMRetries int
	// ToolCallsByName counts executed tool calls (including failed ones) per
	// requested tool name.
	ToolCallsByName map[string]int
	Duration        time.Duration
	Usage           llm.Usage
	// Models lists the models that served requests, in order of first use.
	Models []string
	// TraceID identifies the investigation's trace. It is empty if tracing
	// is disabled.
	TraceID string
}

// Result is the outcome of an investigation.
type Result struct {
	Diagnosis diagnosis.Diagnosis
	Stats     Stats
	// ToolCalls is an owned record of registry dispatches, including failures.
	// It excludes submissions and requests rejected by the tool-call budget.
	// It is retained on investigation errors and never added to model context.
	ToolCalls []ToolCall
}

// Investigate runs one investigation of inc.
func (a *Agent) Investigate(ctx context.Context, inc incident.Incident) (res Result, err error) {
	if err := inc.Validate(); err != nil {
		return Result{}, fmt.Errorf("invalid incident: %w", err)
	}

	start := time.Now()
	ctx, span := a.startInvestigation(ctx, inc)
	defer span.End()
	res.Stats.TraceID = traceID(span)
	ctx, cancel := context.WithTimeout(ctx, a.cfg.MaxDuration)
	defer cancel()
	log := a.logger.With("incident_id", inc.IncidentID)

	defer func() {
		res.Stats.Duration = time.Since(start)
		endInvestigation(span, res, err)
		attrs := []any{
			"trace_id", res.Stats.TraceID,
			"duration_ms", res.Stats.Duration.Milliseconds(),
			"llm_requests", res.Stats.LLMRequests,
			"tool_calls", res.Stats.ToolCalls,
			"failed_tool_calls", res.Stats.FailedToolCalls,
			"rejected_diagnoses", res.Stats.RejectedDiagnoses,
			"duplicate_tool_calls", res.Stats.DuplicateToolCalls,
			"invalid_tool_calls", res.Stats.InvalidToolCalls,
			"llm_retries", res.Stats.LLMRetries,
			"input_tokens", res.Stats.Usage.InputTokens,
			"output_tokens", res.Stats.Usage.OutputTokens,
			"cost_usd", res.Stats.Usage.CostUSD,
		}
		if err != nil {
			log.Error("investigation failed", append(attrs, "error", err)...)
		} else {
			log.Info("investigation completed", append(attrs, "root_cause", res.Diagnosis.RootCause.Code)...)
		}
	}()

	req := llm.Request{
		System:   systemPrompt,
		Messages: []llm.Message{llm.UserText(incidentPrompt(inc))},
		Tools:    a.toolDefinitions(),
	}
	res.Stats.Usage.CostKnown = true
	seen := make(map[toolCallKey]struct{})

	for {
		if res.Stats.LLMRequests >= a.cfg.MaxLLMRequests {
			return res, ErrBudgetExhausted
		}

		llmCtx, call := a.startLLMRequest(ctx, res.Stats.LLMRequests+1)
		resp, err := a.llm.Generate(llmCtx, req)
		res.Stats.LLMRequests++
		retries := max(resp.Attempts-1, 0)
		res.Stats.LLMRetries += retries
		call.attempted(resp.Attempts)
		if err != nil {
			call.failed(err)
			log.Warn("llm request failed", "request", res.Stats.LLMRequests,
				"attempts", resp.Attempts, "retries", retries,
				"latency_ms", resp.Latency.Milliseconds(), "error_kind", llm.KindOf(err))
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return res, fmt.Errorf("%w after %s: %w", ErrTimeout, a.cfg.MaxDuration, err)
			}
			return res, fmt.Errorf("llm request %d: %w", res.Stats.LLMRequests, err)
		}
		call.responded(resp)
		res.Stats.Usage = res.Stats.Usage.Add(resp.Usage)
		res.Stats.Models = appendUnique(res.Stats.Models, resp.Model)
		log.Info("llm request",
			"request", res.Stats.LLMRequests, "model", resp.Model, "stop_reason", resp.StopReason,
			"attempts", resp.Attempts, "retries", retries,
			"latency_ms", resp.Latency.Milliseconds(), "input_tokens", resp.Usage.InputTokens,
			"output_tokens", resp.Usage.OutputTokens, "tool_uses", len(resp.ToolUses()))

		// Append-only: the assistant turn goes into the history unchanged.
		req.Messages = append(req.Messages, resp.Message)

		switch resp.StopReason {
		case llm.StopToolUse:
		case llm.StopEndTurn:
			call.end(false)
			req.Messages = append(req.Messages, llm.UserText(nudgeSubmit))
			continue
		default:
			call.end(false)
			return res, fmt.Errorf("%w: stop reason %q", ErrModelStopped, resp.StopReason)
		}

		results, d, done := a.handleToolUses(ctx, log, inc, resp.ToolUses(), &res, seen)
		call.end(done)
		if done {
			res.Diagnosis = d
			return res, nil
		}
		req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Content: results})
	}
}

// handleToolUses answers every tool_use block. If a valid diagnosis is
// submitted, it returns it with done=true.
func (a *Agent) handleToolUses(ctx context.Context, log *slog.Logger, inc incident.Incident, uses []llm.Block, res *Result, seen map[toolCallKey]struct{}) (results []llm.Block, d diagnosis.Diagnosis, done bool) {
	stats := &res.Stats
	for _, use := range uses {
		if use.ToolName == submitToolName {
			d, err := parseSubmission(use.ToolInput, inc.IncidentID)
			if err == nil {
				return nil, d, true
			}
			log.Warn("invalid diagnosis submitted", "error", err)
			stats.RejectedDiagnoses++
			trace.SpanFromContext(ctx).AddEvent(rejectedEvent)
			results = append(results, errorResult(use.ToolUseID, "invalid_input",
				"diagnosis rejected: "+err.Error()+". Fix it and call "+submitToolName+" again."))
			continue
		}

		if stats.ToolCalls >= a.cfg.MaxToolCalls {
			results = append(results, errorResult(use.ToolUseID, "budget_exhausted",
				fmt.Sprintf("tool-call budget of %d is used up; call %s now with the evidence you have", a.cfg.MaxToolCalls, submitToolName)))
			continue
		}

		// Snapshot before dispatch: even a tool that mutates its input must not
		// rewrite the record or its duplicate identity.
		input := append(json.RawMessage(nil), use.ToolInput...)
		started := time.Now().UTC()
		r := a.tools.Call(ctx, use.ToolName, use.ToolInput)
		seq := res.recordToolCall(use.ToolName, input, started, r, seen)
		stats.ToolCalls++
		if stats.ToolCallsByName == nil {
			stats.ToolCallsByName = map[string]int{}
		}
		stats.ToolCallsByName[use.ToolName]++
		if r.Err != nil {
			stats.FailedToolCalls++
			if r.Err.Code == tools.ErrInvalidInput || r.Err.Code == tools.ErrUnknownTool {
				stats.InvalidToolCalls++
			}
			results = append(results, llm.ToolResult(use.ToolUseID, errorText(seq, string(r.Err.Code), r.Err.Message), true))
			continue
		}
		results = append(results, llm.ToolResult(use.ToolUseID, toolSuccessText(seq, r.Output), false))
	}
	return results, diagnosis.Diagnosis{}, false
}

func (a *Agent) toolDefinitions() []llm.Tool {
	defs := a.tools.Definitions()
	out := make([]llm.Tool, 0, len(defs)+1)
	for _, d := range defs {
		out = append(out, llm.Tool{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema})
	}
	return append(out, submitTool)
}

func toolSuccessText(seq int, output json.RawMessage) string {
	// Registry output is already encoded JSON. Embed it unchanged.
	return fmt.Sprintf(`{"tool_call_seq":%d,"result":%s}`, seq, output)
}

func errorResult(toolUseID, code, message string) llm.Block {
	return llm.ToolResult(toolUseID, errorText(0, code, message), true)
}

func errorText(seq int, code, message string) string {
	b, _ := json.Marshal(struct {
		Seq   int               `json:"tool_call_seq,omitempty"`
		Error map[string]string `json:"error"`
	}{seq, map[string]string{"code": code, "message": message}})
	return string(b)
}

func appendUnique(s []string, v string) []string {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}
