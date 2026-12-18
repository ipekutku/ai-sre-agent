# Architecture

This document describes the system as implemented (Milestones 1 and 2, plus Milestone 3
investigation recording, counters, reusable scenario execution, and per-run environment reset).
For goals and long-term direction, see
[PROJECT.md](PROJECT.md) and [ROADMAP.md](ROADMAP.md).

## Overview

```text
                      scenario-runner (cmd/scenario-runner)
                 reads scenario.yaml + ground-truth.yaml
        +-----------------+------------------+-------------------------+
        |                 |                  |                         |
   traffic (20 rps)   fault admin API    incident only            ground truth
        |             (inventory :9081)       |                         |
        v                 |                   v                         v
  +--------------+        |         +-------------------+         +-----------+
  | checkout-api |--HTTP--+-------->|      agent        |-------->| evaluator |
  |    :8080     |   inventory-api  |  (internal/agent) |diagnosis| PASS/FAIL |
  +------+-------+      :8081       +----+---------+----+         +-----------+
         |                 |             |         |
         |  /metrics       | /metrics    | LLM     | tools (internal/tools)
         v                 v             v         v
      +---------------------+    Claude API    query_metrics ----> Prometheus :9090
      |  Prometheus :9090   |                  query_traces -----> Tempo :3200
      +---------------------+                  query_logs -------> Loki :3100
                                               inspect_service --> /healthz + catalog

  checkout-api, inventory-api --OTLP/HTTP spans--> Tempo :3200
  checkout-api, inventory-api --OTLP/HTTP logs---> Loki  :3100
  agent (investigation only) ---OTLP/HTTP spans--> Tempo :4318 (service "ai-sre-agent")
  Grafana :3000 (people only) ---reads--> Tempo, Loki, Prometheus
```

## Components

| Component | Location | Responsibility |
|---|---|---|
| checkout-api | `cmd/checkout-api`, `internal/services/checkout` | `GET /checkout`; calls inventory-api |
| inventory-api | `cmd/inventory-api`, `internal/services/inventory` | `GET /inventory` with a fixed baseline delay; fault admin API (latency, HTTP errors) on a separate port |
| Metrics | `internal/httpmetrics` | server and client (dependency) latency histograms, `/metrics` |
| Telemetry | `internal/telemetry` | OpenTelemetry setup (OTLP/HTTP export of spans and logs, each a no-op without an endpoint); server and client spans with W3C propagation; request IDs; access logs; the JSON logger with trace correlation |
| Environment | `deploy/` | Docker Compose: both services, Prometheus (5 s scrape), Tempo, Loki, and Grafana (provisioned datasources only); ports on 127.0.0.1 |
| Scenarios | `scenarios/<id>/`, `internal/scenarios` | incident, fault, alert trigger; environment control for the runner |
| Tools | `internal/tools` | `query_metrics`, `query_traces`, `query_logs`, `inspect_service`, and the registry (validation, timeouts, size limits, logging, a span per call) |
| LLM boundary | `internal/llm`, `internal/llm/anthropic` | provider-independent `Client`; Claude implementation |
| Agent | `internal/agent` | investigation loop, budgets, `submit_diagnosis` validation, stats, in-memory tool-call record, investigation and LLM spans |
| Diagnosis | `internal/diagnosis` | diagnosis schema and the closed root-cause code list |
| Evaluation | `internal/evaluation` | loads ground truth; compares diagnosis; report |
| Runner | `internal/runner` | reusable scenario lifecycle; optional environment reset; records timings, traffic, agent result and errors; drains traffic and restores faults |
| Runner CLI | `cmd/scenario-runner` | flags, dependency and tracer wiring, sequential suite execution, evaluator and report invocation |

## Scenario execution

`Runner.Run(ctx, scenarios.Scenario)` executes environment reset → readiness → clear leftover
fault → traffic → baseline → fault injection → trigger wait → backend catch-up → investigation → cleanup. It
returns a `RunRecord` containing scenario ID, incident, step durations (including failed steps),
trigger value, traffic counts, the full `agent.Result`, and separate investigation and cleanup
errors. `InvestigationStarted` distinguishes setup failures from investigation failures. The
record has no ground truth; `internal/runner` does not import the evaluator. Only the incident
is passed to its `Investigator` interface. `scenarios.Environment` implements the environment
interface with the existing uninstrumented HTTP operations.

The reset ([ADR 0007](adr/0007-environment-reset-by-recreating-containers.md)) is
`Config.Reset`; nil skips it (`-reset=false`). `scenarios.ComposeReset` recreates inventory-api,
checkout-api, Prometheus, Tempo and Loki with a fixed `docker compose up --detach --no-build
--force-recreate --renew-anon-volumes` argument list, run without a shell. This discards
earlier runs' metrics, traces, logs and fault state; Grafana keeps running. Compose output is
kept only in errors, capped at 2 KiB.

The reset and readiness each have a 2 min timeout; trace and log catch-up share a separate 2 min
timeout. After readiness succeeds, every return attempts fault restoration, even if the initial
clear or an injection failed. If the reset or readiness fails, nothing has been injected and
restoration is skipped.
Cleanup first cancels traffic and waits for all in-flight requests (each bounded by 5 s), then
clears the fault with an independent 10 s context. It runs after caller cancellation as well.
Cleanup failures are retained in the record and returned (not logged) as infrastructure
errors, joined with any prior lifecycle error. An earlier investigation failure and partial
agent result remain in their own fields. The record's `Error` is the final returned
lifecycle error; non-cancellation investigation errors alone remain diagnosis failures.

The CLI evaluates only after execution and cleanup, using the returned diagnosis. For a single
scenario, exit codes are 0 for PASS, 1 for FAIL and 2 for infrastructure errors or cancellation.
Once the investigation starts, the CLI prints its diagnosis report even when cleanup fails or
the run is cancelled afterwards. Suite reports preserve both outcomes.

## Investigation flow

1. The runner gives the agent an `incident.Incident` (alert name, service, severity, description).
2. The agent sends Claude a fixed system prompt, the incident, and five tools:
   `query_metrics`, `query_traces`, `query_logs`, `inspect_service`, `submit_diagnosis`.
3. Each `tool_use` is dispatched through the tool registry; every one gets a `tool_result`
   (failures are returned to the model as structured errors).
4. The loop repeats until Claude calls `submit_diagnosis` with a valid diagnosis, or a budget
   (LLM requests, tool calls, duration) is exhausted.
5. The conversation history is append-only and the system prompt and tool list never change
   within an investigation. This lets assistant turns, including reasoning blocks, be replayed
   exactly and keeps the prompt cache valid.

## Ground-truth isolation

The agent must infer the cause from observations only.

- The agent receives only the incident. The CLI loads `scenario.yaml` through
  `internal/scenarios` and passes it to `internal/runner`. Ground truth stays with the CLI
  and evaluator and is never passed to the execution package.
- `internal/evaluation` is the only package that reads `ground-truth.yaml`.
- `TestAgentCannotImportGroundTruth` fails if `internal/agent`, `internal/tools`, or
  `internal/llm` depend on `internal/scenarios` or `internal/evaluation`.
- `TestRunnerCannotImportEvaluation` (in `internal/runner`) fails if the runner's transitive
  dependencies include `internal/evaluation`. It is an import check only and cannot detect a
  direct read of `ground-truth.yaml`.
- The fault admin API is on a separate listener that is not instrumented or traced and is not in the
  agent's service catalog ([ADR 0001](adr/0001-fault-injection-admin-api.md)). Its logger writes
  to stdout only, so fault changes never reach Loki ([ADR 0004](adr/0004-log-backend-and-export.md)).
- `query_traces` builds TraceQL from validated, structured input and returns only spans from
  catalog services, so spans from any other source, including the agent's own (`ai-sre-agent`),
  never reach the model ([ADR 0005](adr/0005-structured-trace-and-log-queries.md)).
- Only the investigation is traced. The runner's traffic, fault injection, and waits use an
  uninstrumented HTTP client and create no spans, and neither the runner nor the tools propagate
  trace context to the services. Agent spans carry no prompts, model output, tool payloads, or
  diagnosis text, and nothing from the evaluation (expected code, PASS/FAIL).
- `query_logs` builds LogQL the same way, returns only entries from catalog services, and drops
  any entry marked `component=fault-admin`, both in the query and on the response, as a second
  line of defence behind the stdout-only admin logger.
- Grafana is for people. No tool can reach it.
- The system prompt and every scenario's incident text are tested to contain no scenario
  details: no faulty service, no fault wording, and not the scenario's expected code.

## Evaluation

A diagnosis passes if it is valid (known root-cause code, at least one piece of evidence),
refers to the scenario's incident, and its code matches the ground truth exactly. Codes come
from a fixed list ([ADR 0002](adr/0002-closed-root-cause-taxonomy.md)).

The runner also reports investigation duration, LLM requests and retries, tool calls (total,
failed, and per tool), duplicate and invalid calls, rejected diagnoses, token usage, estimated
cost, and the investigation's trace ID. Counter definitions:

- **Tool calls** count every dispatch through `Registry.Call`, including invalid arguments,
  unknown names and execution failures. Diagnosis submissions and requests rejected before
  dispatch by the tool-call budget are excluded.
- **Invalid calls** count dispatches returning `invalid_input` or `unknown_tool`. They are a
  narrow proxy for unnecessary calls. An unavailable trace ID returns `not_found` and counts
  under failed tool calls.
- **Duplicate calls** count each repetition of a dispatched tool name and canonical input
  within one investigation. JSON object keys are sorted recursively, whitespace and string
  escapes normalized, and array order retained. Numbers retain exact literals (no float
  conversion); `1` and `1.0` count as different inputs. Malformed JSON uses exact bytes.
  Repeated calls still execute: polling, fresh observations and recovery can be useful.
- **Rejected diagnoses** count invalid `submit_diagnosis` requests, separately from tool calls.
- **LLM requests** count `Generate` invocations. **LLM retries** sum `max(Attempts - 1, 0)` per
  generation, including failed requests and cancellation during backoff. `Attempts` counts
  Messages request middleware dispatches, excludes the model/credential preflight, and is zero
  for local validation failures before dispatch. The SDK retry policy remains unchanged.

`agent.Result.ToolCalls` holds an in-memory record of each registry dispatch: an increasing
sequence number starting at 1, originating LLM request number, tool name, UTC start time, raw JSON input, capped
registry output, error code and registry duration. Payloads are copied so later mutation cannot
rewrite the record; failed calls have no output. Records and counters survive budget exhaustion,
cancellation and investigation errors. The agent sends the sequence and result payload with each
successful tool response. The envelope adds about 30 bytes beyond the registry payload cap.
The full record stays in memory for evaluation after execution and lets the evaluator check
that a cited response was available before submission.

Each structured evidence item cites one returned metric sample, span, log entry, or health field.
The evaluator scores citation provenance, correctness, and completeness using evaluator-only
requirements. A strict pass requires a root-cause pass, correct support for every evidence
item, full coverage of required claims, and zero contradictions. The evidence scores measure
structured claims and leave the diagnosis prose to the reader. See [ADR 0006](adr/0006-deterministic-evidence-evaluation.md).

The CLI's suite mode runs the same execution package sequentially in scenario-major order.
`make eval-all` runs the catalog and `make eval-repeat` selects one scenario. Reset applies to
each attempt by default. With `-reset=false`, an optional `COOLDOWN` separates faults in time
while retaining shared telemetry. The CLI warns if a cooldown is requested with reset enabled.
The CLI continues after completed investigation failures,
including invalid diagnoses, exhausted budgets, LLM errors and investigation timeouts. It stops
on setup errors, parent-context cancellation or failed cleanup. Exit status is 0 for a complete
suite with all correct diagnoses, 1 for a complete suite with investigation failures and 2 for
a lifecycle, preflight or report error.

After each attempt the CLI gives the agent's tracer up to five seconds to flush before the
next attempt can reset Tempo. A flush failure is logged and the suite continues according to the
attempt's outcome. With reset enabled, a trace ID can be looked up only until the next reset.
With `-reset=false`, trace IDs remain available across attempts, subject to backend retention.

The suite writes a versioned `evaluation.json` and a table-based `evaluation.md` in a gitignored
directory for each invocation with a valid execution plan. The JSON contains one record per
attempt and aggregates for the entire suite and each selected scenario. Each attempt keeps its
investigation outcome and lifecycle flags separate, so a correct diagnosis can still appear in
an incomplete suite with failed restoration. Coverage counters can overlap. An attempt is a
runner invocation. Completion requires an investigation outcome and successful cleanup without
cancellation. Runs skipped after a stop are unattempted. A preflight failure can prevent all
planned invocations.

- **Root-cause accuracy** uses correct diagnoses divided by started investigations.
  **Investigation success** uses valid diagnoses for the scenario's incident divided by the same
  denominator. Started investigations with errors remain in the denominator. Empty denominators
  are unavailable. The accuracy table includes a two-sided 95% Wilson score interval.
- **Tool calls and duration** summarize started investigations, including failed ones. Median and
  p90 use linear interpolation at `p × (n − 1)` in sorted samples. Request, tool, retry and token
  counters are summed across the same runs.
- **Estimated cost** uses the provider usage observed during the investigation. Unknown costs
  are unavailable. With mixed coverage, the report shows the subtotal and mean for the known
  runs and gives their count. Cache read and write counts help explain cost differences between
  repeated and isolated runs.

Both reports record the configured and serving models, effort, effective run configuration,
timeouts, tool output cap, and agent fingerprint. The fingerprint covers model-facing
instructions, tool definitions, the tool-result envelope, and the taxonomy included in the
instructions. The Git SHA identifies the committed standard-measurement PromQL templates,
and the Git dirty flag indicates local changes. Separate SHA-256 digests identify the scenario
and ground-truth files used by the CLI. Git provenance comes from build information
when available, with a working-checkout fallback for `go run`. Backend image references come
from the Compose file. Resolved repository digests are best-effort snapshots of the local
Compose containers at report time. Report records contain root-cause codes, timings, traffic
counts, investigation counters and trace IDs. Raw tool payloads, prompt text, free-text
diagnoses and raw errors stay out of both artifacts.

The runner's fixed lifecycle timeouts are covered by the Git SHA. Reset, readiness, and shared
backend catch-up each have a two-minute timeout. Fault restoration has a ten-second timeout.
In schema v2, lifecycle timings use integer nanoseconds (`*_ns`), investigation durations and
their percentiles use milliseconds (`*_ms`), and configuration durations use Go duration
strings such as `1m0s`. Aggregate tool-call statistics use `tool_calls_mean`,
`tool_calls_median` and `tool_calls_max`. The configured budget is `metadata.max_tool_calls`.

## Security boundaries

- Tools are read-only: PromQL query endpoints only, Tempo search and trace-by-ID endpoints only,
  the Loki `query_range` endpoint only, and health endpoints from a fixed catalog.
- All model-generated tool input is decoded strictly and validated; unknown tools are rejected.
- Tool output, Prometheus, Tempo, and Loki responses, and health responses are size-limited; every call has a timeout.
- The API key is read by the SDK from the environment and is never sent to the model or logged.
- Fault injection has no authentication and relies on binding to 127.0.0.1; it is a local demo
  mechanism only.
- Tempo's OTLP receiver is published on 127.0.0.1:4318 so the host-side runner can export spans;
  anything local can write spans to it.
- The runner, not the agent, runs `docker compose` for the reset: fixed arguments, no shell, and
  only the operator's `-compose-file` as input. It needs the same Docker access as `make up`.
- Grafana allows anonymous access as a Viewer that may use Explore (`viewers_can_edit`,
  deprecated in Grafana but the narrowest setting that allows Explore), with the login form
  disabled and read-only provisioned datasources. It relies on binding to 127.0.0.1.

## Observability

- Services: request and dependency latency histograms, Go runtime and process metrics, and
  traces of every request (one trace per checkout request, exported to Tempo; see
  [ADR 0003](adr/0003-tracing-backend-and-export.md)). Spans carry standard HTTP attributes
  only, never fault state.
- Service logs: JSON on stdout and exported to Loki
  ([ADR 0004](adr/0004-log-backend-and-export.md)). Each request gets a request ID (the
  caller's valid `X-Request-ID`, or a new one) that checkout-api forwards to inventory-api, and
  one access-log line (`method`, `route`, `status`, `duration_ms`). Records logged during a
  request carry `request_id`, `trace_id`, and `span_id`. Telemetry export failures are logged
  to stdout only.
- Agent logs: structured logs per successful LLM request (model, stop reason, latency, tokens),
  per failed request (latency and error kind), and per tool call (tool, input, duration, outcome).
  Both successful and failed LLM request logs include attempts and retries. An investigation
  summary carries the trace ID and counter totals. Logs go to stderr only.
- Agent traces: when an OTLP traces endpoint is configured (`make eval` sets Tempo's), each
  investigation is one trace under the service name `ai-sre-agent`. The root `investigation`
  span records the incident, budgets, outcome (`diagnosed`, `budget_exhausted`, `timeout`,
  `model_stopped`, `cancelled`, `llm_error`), the accepted root-cause code, and totals. Its
  children are one `llm.request` span per model request (attempts, retries, model, finish reason,
  tokens, cost, and error kind on failure, using GenAI semantic-convention names where they
  exist) and one
  `tool.<name>` span per tool call from the registry (tool, input and output sizes, error code;
  `tool.unknown` for names that are not registered, which keeps model-chosen names out of span
  names). The request whose diagnosis was accepted is named `llm.final_diagnosis`. LLM spans end
  when the response arrives, so tool calls are their siblings, and rejected diagnoses are
  `diagnosis.rejected` events on the root span.
  Request spans record `llm.attempts` and `llm.retries` on success and failure; the root records
  `investigation.llm_retries`, `investigation.rejected_diagnoses`,
  `investigation.duplicate_tool_calls` and `investigation.invalid_tool_calls` alongside the
  existing totals. Failed generations contribute attempt metadata only; partial message,
  model and token data are not treated as a successful response.
