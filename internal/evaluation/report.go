package evaluation

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ipekutku/ai-sre-agent/internal/agent"
	"github.com/ipekutku/ai-sre-agent/internal/llm"
	"github.com/ipekutku/ai-sre-agent/internal/runner"
	"github.com/ipekutku/ai-sre-agent/internal/scenarios"
)

const SchemaVersion = 2

type Metadata struct {
	StartedAt           time.Time               `json:"started_at"`
	GitSHA              string                  `json:"git_sha,omitempty"`
	GitDirty            *bool                   `json:"git_dirty"`
	ConfiguredModel     string                  `json:"configured_model"`
	ServingModels       []string                `json:"serving_models"`
	Effort              string                  `json:"effort"`
	MaxLLMRequests      int                     `json:"max_llm_requests"`
	MaxToolCalls        int                     `json:"max_tool_calls"`
	MaxDuration         string                  `json:"max_duration"`
	Baseline            string                  `json:"baseline"`
	RPS                 int                     `json:"rps"`
	Reset               bool                    `json:"reset"`
	Cooldown            string                  `json:"cooldown"`
	LLMMaxTokens        int64                   `json:"llm_max_tokens"`
	LLMMaxRetries       int                     `json:"llm_max_retries"`
	LLMAttemptTimeout   string                  `json:"llm_attempt_timeout"`
	LLMPreflightTimeout string                  `json:"llm_preflight_timeout"`
	ToolCallTimeout     string                  `json:"tool_call_timeout"`
	ToolMaxOutputBytes  int                     `json:"tool_max_output_bytes"`
	HTTPTimeout         string                  `json:"http_timeout"`
	HealthTimeout       string                  `json:"health_probe_timeout"`
	AgentFingerprint    string                  `json:"agent_fingerprint,omitempty"`
	BackendImages       map[string]BackendImage `json:"backend_images"`
	Scenarios           []ScenarioMetadata      `json:"scenarios"`
	RunsPerScenario     int                     `json:"runs_per_scenario"`
}

type BackendImage struct {
	Reference string   `json:"reference"`
	Digests   []string `json:"repo_digests,omitempty"`
}

type ScenarioMetadata struct {
	ID                string `json:"id"`
	ScenarioSHA256    string `json:"scenario_sha256,omitempty"`
	GroundTruthSHA256 string `json:"ground_truth_sha256,omitempty"`
}

// Run is the persisted projection of one attempt. It omits arbitrary error
// text, diagnosis prose, and raw tool inputs and outputs.
type Run struct {
	ScenarioID           string         `json:"scenario_id"`
	Number               int            `json:"number"`
	InvestigationStarted bool           `json:"investigation_started"`
	SetupFailed          bool           `json:"setup_failed"`
	Cancelled            bool           `json:"cancelled"`
	CleanupFailed        bool           `json:"cleanup_failed"`
	Completed            bool           `json:"completed"`
	Timings              runner.Timings `json:"timings"`
	TrafficOK            int64          `json:"traffic_ok"`
	TrafficFailed        int64          `json:"traffic_failed"`
	Investigation        *Investigation `json:"investigation"`
}

type Outcome string

const (
	OutcomeCorrect          Outcome = "correct"
	OutcomeIncorrect        Outcome = "incorrect"
	OutcomeInvalidDiagnosis Outcome = "invalid_diagnosis"
	OutcomeBudget           Outcome = "budget_exhausted"
	OutcomeTimeout          Outcome = "timeout"
	OutcomeLLMError         Outcome = "llm_error"
	OutcomeModelStopped     Outcome = "model_stopped"
	OutcomeCancelled        Outcome = "cancelled"
	OutcomeOtherError       Outcome = "other_error"
)

type Investigation struct {
	Outcome           Outcome        `json:"outcome"`
	ExpectedRootCause string         `json:"expected_root_cause"`
	ActualRootCause   string         `json:"actual_root_cause,omitempty"`
	ValidDiagnosis    bool           `json:"valid_diagnosis"`
	StrictPass        bool           `json:"strict_pass"`
	Evidence          *EvidenceScore `json:"evidence"`
	DurationMS        float64        `json:"duration_ms"`
	Models            []string       `json:"serving_models"`
	TraceID           string         `json:"trace_id,omitempty"`
	CostUSD           *float64       `json:"cost_usd"`
	Counters
}

type Counters struct {
	ToolCalls          int   `json:"tool_calls"`
	FailedToolCalls    int   `json:"failed_tool_calls"`
	DuplicateToolCalls int   `json:"duplicate_tool_calls"`
	InvalidToolCalls   int   `json:"invalid_tool_calls"`
	RejectedDiagnoses  int   `json:"rejected_diagnoses"`
	LLMRequests        int   `json:"llm_requests"`
	LLMRetries         int   `json:"llm_retries"`
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	CacheReadTokens    int64 `json:"cache_read_tokens"`
	CacheWriteTokens   int64 `json:"cache_write_tokens"`
}

func EvaluateRun(number int, sc scenarios.Scenario, gt GroundTruth, record runner.RunRecord) Run {
	run := Run{
		ScenarioID: sc.ID, Number: number, Timings: record.Timings,
		TrafficOK: record.Traffic.OK, TrafficFailed: record.Traffic.Failed,
		InvestigationStarted: record.InvestigationStarted, SetupFailed: record.SetupFailed,
		Cancelled: record.Cancelled, CleanupFailed: record.CleanupError != nil,
		Completed: record.InvestigationStarted && record.Error == nil && !record.Cancelled && record.CleanupError == nil,
	}
	if !record.InvestigationStarted {
		return run
	}

	stats := record.Result.Stats
	inv := Investigation{
		ExpectedRootCause: gt.ExpectedRootCause.Code,
		DurationMS:        float64(stats.Duration) / float64(time.Millisecond),
		TraceID:           stats.TraceID, Models: slices.Clone(stats.Models),
		Counters: Counters{
			ToolCalls: stats.ToolCalls, FailedToolCalls: stats.FailedToolCalls,
			DuplicateToolCalls: stats.DuplicateToolCalls, InvalidToolCalls: stats.InvalidToolCalls,
			RejectedDiagnoses: stats.RejectedDiagnoses, LLMRequests: stats.LLMRequests, LLMRetries: stats.LLMRetries,
			InputTokens: stats.Usage.InputTokens, OutputTokens: stats.Usage.OutputTokens,
			CacheReadTokens: stats.Usage.CacheReadTokens, CacheWriteTokens: stats.Usage.CacheWriteTokens,
		},
	}
	if stats.Usage.CostKnown {
		inv.CostUSD = &stats.Usage.CostUSD
	}
	if record.InvestigationError == nil {
		result := Evaluate(sc, gt, record)
		inv.ActualRootCause = result.Actual
		inv.ValidDiagnosis = result.Valid
		inv.StrictPass = result.StrictPass
		inv.Evidence = result.Evidence
		switch {
		case result.Pass:
			inv.Outcome = OutcomeCorrect
		case result.Valid:
			inv.Outcome = OutcomeIncorrect
		default:
			inv.Outcome = OutcomeInvalidDiagnosis
		}
	} else {
		err := record.InvestigationError
		switch {
		case errors.Is(err, agent.ErrTimeout):
			inv.Outcome = OutcomeTimeout
		case errors.Is(err, context.Canceled):
			inv.Outcome = OutcomeCancelled
		case errors.Is(err, agent.ErrBudgetExhausted):
			inv.Outcome = OutcomeBudget
		case errors.Is(err, agent.ErrModelStopped):
			inv.Outcome = OutcomeModelStopped
		case llm.KindOf(err) != "":
			inv.Outcome = OutcomeLLMError
		default:
			inv.Outcome = OutcomeOtherError
		}
	}
	run.Investigation = &inv
	return run
}

type StopReason string

const (
	StopPreflight StopReason = "preflight_error"
	StopSetup     StopReason = "setup_error"
	StopCleanup   StopReason = "cleanup_error"
	StopCancelled StopReason = "cancelled"
)

type Report struct {
	SchemaVersion int                 `json:"schema_version"`
	Metadata      Metadata            `json:"metadata"`
	Complete      bool                `json:"complete"`
	StopReason    StopReason          `json:"stop_reason,omitempty"`
	Runs          []Run               `json:"runs"`
	Overall       Aggregate           `json:"overall"`
	PerScenario   []ScenarioAggregate `json:"per_scenario"`
}

type ScenarioAggregate struct {
	ScenarioID string `json:"scenario_id"`
	Aggregate
}

func BuildReport(metadata Metadata, runs []Run, stop StopReason) Report {
	byScenario := make(map[string][]Run)
	models := make(map[string]bool)
	for _, run := range runs {
		byScenario[run.ScenarioID] = append(byScenario[run.ScenarioID], run)
		if run.Investigation != nil {
			for _, model := range run.Investigation.Models {
				if model != "" {
					models[model] = true
				}
			}
		}
	}
	metadata.ServingModels = []string{}
	for model := range models {
		metadata.ServingModels = append(metadata.ServingModels, model)
	}
	slices.Sort(metadata.ServingModels)

	overall := aggregate(len(metadata.Scenarios)*metadata.RunsPerScenario, runs)
	report := Report{
		SchemaVersion: SchemaVersion, Metadata: metadata,
		Complete:   stop == "" && overall.Planned > 0 && overall.Completed == overall.Planned,
		StopReason: stop, Runs: append([]Run{}, runs...), Overall: overall,
	}
	for _, sc := range metadata.Scenarios {
		report.PerScenario = append(report.PerScenario, ScenarioAggregate{
			ScenarioID: sc.ID, Aggregate: aggregate(metadata.RunsPerScenario, byScenario[sc.ID]),
		})
	}
	return report
}
