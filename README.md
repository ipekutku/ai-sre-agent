# ai-sre-agent

[![CI](https://github.com/ipekutku/ai-sre-agent/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/ipekutku/ai-sre-agent/actions/workflows/ci.yml)

An AI SRE / incident investigation agent written in Go.

The agent investigates incidents by gathering evidence through explicit, constrained tools
(metrics, traces, logs, service metadata, and later infrastructure state), then produces a
structured, evidence-backed diagnosis. Diagnoses are scored against scenario ground truth that
the agent never sees.

## Status

**Milestone 1: Metrics-Based Incident Investigator** (complete, `v0.1.0`).

**Milestone 2: Multi-Signal Investigation** (complete, `v0.2.0`). The agent investigates with
metrics, traces, logs, and service metadata, each investigation is itself traced, and three
incident classes run through the same evaluation.

**Milestone 3: Evaluation Platform** (in progress: repeatable runs, a larger scenario catalog, evidence
evaluation, and reports).

Done:

- `checkout-api` and `inventory-api` run under Docker Compose, with Prometheus metrics,
  OpenTelemetry traces stored in Grafana Tempo ([Traces](#traces)), and structured,
  trace-correlated logs stored in Grafana Loki ([Logs](#logs))
- deterministic latency and HTTP-error fault injection in `inventory-api`
- the `inventory-latency`, `inventory-errors`, and `inventory-timeout` scenarios, their ground
  truth, the diagnosis schema, and the evaluator
- the `query_metrics`, `query_traces`, `query_logs`, and `inspect_service` investigation tools
- a provider-independent LLM client interface, implemented for Claude (default `claude-sonnet-5-5`)
- the investigation loop (`internal/agent`): tool dispatch, budgets, timeout, and a validated
  diagnosis chosen from a fixed list of root-cause codes ([ADR 0002](docs/adr/0002-closed-root-cause-taxonomy.md))
- OpenTelemetry traces of each investigation, viewable in Grafana ([Agent traces](#agent-traces))
- `make eval` runs one scenario end to end. `make eval-all` runs the catalog and writes
  aggregate JSON and Markdown reports.
- reusable scenario execution in `internal/runner`, with step timings and explicit cleanup outcomes

As of 2026-10-15 (`claude-sonnet-5-5`), `make eval-repeat` has passed 11 of 11 runs against the
real API. The agent identifies `INVENTORY_DOWNSTREAM_LATENCY` by combining metrics with traces: it
used `query_traces` in 10 of the 11 runs, at about $0.02–$0.035 per run. Since `query_logs` was
added, it has used logs in 1 of 3 runs, to confirm there were no errors. The `inventory-errors`
scenario passed 4 of 4 runs, at about $0.026–$0.034 per run. The agent queried error logs every
time and linked each checkout-api 502 to an inventory-api 500 through the trace ID. The
`inventory-timeout` scenario passed 4 of 4 runs, at about $0.042–$0.053 per run. The agent
used logs, metrics, and traces every time and told the timeouts apart from errors because
inventory-api answered `499` after about 2 s instead of answering `500`. These runs shared one
environment, so a diagnosis could cite an earlier run's fault: one `inventory-latency` run
picked the right code but quoted the 2 s timeouts from the `inventory-timeout` run before it.
The runner now resets the environment before every run.
See [docs/ROADMAP.md](docs/ROADMAP.md) for the full plan.

## Running the demo

Requires Docker with the Compose plugin, Go, and an Anthropic API key.

```bash
export ANTHROPIC_API_KEY=...   # from console.anthropic.com; each run costs a few cents
make eval
```

`make eval` starts the environment (`make up`) and runs
[`cmd/scenario-runner`](cmd/scenario-runner) on the `inventory-latency` scenario (choose another
with `SCENARIO=scenarios/<id>`). The runner:

1. resets the environment: recreates the two services and the Prometheus, Tempo, and Loki
   containers, discarding earlier runs' metrics, traces, logs, and fault state (Grafana keeps
   running). `-reset=false` skips this and keeps the history.
2. waits until the services, Prometheus, Tempo, and Loki are ready, and clears any leftover fault
3. sends steady `GET /checkout` traffic (20 rps) and records a 60 s baseline
4. injects the scenario's fault (for `inventory-latency`, inventory-api responds in 800 ms)
5. waits until the scenario's alert condition holds in Prometheus (for `inventory-latency`,
   checkout-api p95 > 500 ms), then until
   Tempo and Loki can return a trace and a log entry of the alerted service from after that point,
   so the agent never investigates before traces and logs are searchable
6. gives the agent the incident only; the agent investigates through its tools
7. stops and drains traffic, clears the fault, then compares the diagnosis with `ground-truth.yaml`
   and prints the report

Execution lives in [`internal/runner`](internal/runner). Its `RunRecord` contains the incident,
step timings, trigger value, traffic counts, agent result, and investigation and cleanup errors.
It contains no ground truth; the CLI loads ground truth and evaluates the result after execution.
Once the environment is ready, the runner drains traffic and attempts fault restoration with an
independent 10 s timeout on every exit, including failure and cancellation. Cleanup failures are
infrastructure errors even if the diagnosis passes.

The reset runs `docker compose -f deploy/docker-compose.yml up --detach --no-build
--force-recreate --renew-anon-volumes` for those five services, with fixed arguments and no
shell (`-compose-file` changes the file). It does not rebuild images, so a series of runs tests
the code `make up` built. It takes about 11 s, plus about 25 s until the stack is ready again
(measured 2026-10-26), and has a 2 min timeout. A reset failure is a
setup error (exit 2). Because Tempo is recreated, an investigation's trace stays viewable only
until the next run starts.
See [ADR 0007](docs/adr/0007-environment-reset-by-recreating-containers.md).

The investigation is recorded as a trace in Tempo, and the report prints its ID
(see [Agent traces](#agent-traces)).

Example output shape:

```text
Scenario: inventory-latency

Expected:
INVENTORY_DOWNSTREAM_LATENCY

Actual:
INVENTORY_DOWNSTREAM_LATENCY

Result:
PASS

Investigation:
  models:          [claude-sonnet-5-5]
  duration:        ...
  llm requests:    ...
  llm retries:     ...
  tool calls:      ... (0 failed): inspect_service=..., query_logs=..., query_metrics=..., query_traces=...
  duplicate calls: ...
  invalid calls:   ...
  rejected diagnoses: ...
  tokens:          ...
  estimated cost:  $...
  traffic:         ... ok, 0 failed
  trace id:        4bf92f3577b34da6a3ce929d0e0e4736
```

The exit code is 0 on PASS, 1 on FAIL, 2 on a setup/cleanup error or cancellation. A completed
investigation is still printed if cleanup fails; its PASS describes the diagnosis only.
Runner options go in `EVAL_ARGS`, e.g. `make eval EVAL_ARGS="-effort high -baseline 30s"` (see `go run ./cmd/scenario-runner -h`).
Without credentials the runner stops immediately. `make down` stops the environment.

Duplicate calls repeat a tool name and its arguments. They still execute and may retrieve
fresh observations. Invalid calls count `invalid_input` and `unknown_tool` failures. A
`not_found` trace lookup counts as a failed tool call. Rejected diagnoses have their own
counter. LLM retries include attempts in failed requests, while local validation failures
contribute zero retries. The evaluator checks each structured evidence claim against the
agent's in-memory tool-call record. See [metric definitions](docs/ARCHITECTURE.md#evaluation).

The model's choices vary from run to run. Use `make eval-repeat RUNS=5` to repeat the selected
`SCENARIO`, or `make eval-all RUNS=2` to run the whole catalog twice. `eval-all` defaults to one
run per scenario and `eval-repeat` defaults to three. To select a subset, pass
`EVAL_ARGS="-scenarios inventory-errors,inventory-timeout"` to `make eval-all`.

The runner executes scenarios alphabetically and completes each scenario's repetitions before
moving on. Each run resets the environment by default and takes about 2.5 minutes. With
`EVAL_ARGS=-reset=false`, runs share Prometheus, Tempo and Loki history. Set `COOLDOWN=300` to
separate faults in time. Shared history can still influence an investigation.

The suite writes `evaluation.json` and `evaluation.md` under `eval-results/<UTC timestamp>/`
and prints the directory. It continues after a failed diagnosis. Exit status is 0 for a complete
suite with all correct diagnoses, 1 for a complete suite with investigation failures, and 2 for
a lifecycle, preflight or report error. A setup error, cancellation or failed cleanup stops the
suite and produces an incomplete report. Accuracy and investigation success are calculated over
started investigations. The reports show unattempted runs and setup failures separately.

The JSON and Markdown reports show evidence provenance coverage, correctness, completeness,
missing required findings, and strict pass rates with Wilson 95% intervals. A strict pass
requires a correct root cause, full evidence correctness and completeness, and zero
contradictions with required findings. The root-cause verdict determines the command exit
status. See the [evidence scoring rules](docs/adr/0006-deterministic-evidence-evaluation.md).

## Demo services

```text
GET /checkout  ->  checkout-api  --HTTP-->  inventory-api  <-  GET /inventory
```

| Service | Endpoints | Default address |
|---|---|---|
| `checkout-api` | `GET /checkout?sku=...`, `GET /healthz` | `:8080` |
| `inventory-api` | `GET /inventory?sku=...`, `GET /healthz` | `:8081` |

`checkout-api` returns `502` if its call to `inventory-api` fails or times out.
`inventory-api` responds after a fixed baseline delay (`BASE_LATENCY`, 20 ms by default), or with
`500` when an error fault schedules the request to fail.

Run them locally in two terminals:

```bash
go run ./cmd/inventory-api
go run ./cmd/checkout-api
curl 'localhost:8080/checkout?sku=abc'
```

Configuration is via environment variables:

| Variable | Service | Default |
|---|---|---|
| `ADDR` | both | `:8080` / `:8081` |
| `INVENTORY_URL` | checkout-api | `http://localhost:8081` |
| `INVENTORY_TIMEOUT` | checkout-api | `2s` |
| `ADMIN_ADDR` | inventory-api | `127.0.0.1:9081` |
| `BASE_LATENCY` | inventory-api | `20ms` |
| `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` | both | unset (spans not exported) |
| `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` | both | unset (logs on stdout only) |

`OTEL_EXPORTER_OTLP_ENDPOINT` enables both signals at one base URL (e.g. a Collector).

## Local environment

Requires Docker with the Compose plugin.

```bash
make up     # build and start checkout-api, inventory-api, Prometheus, Tempo, Loki, and Grafana
make down   # stop and remove the containers
```

| Component | URL |
|---|---|
| checkout-api | http://localhost:8080/checkout |
| inventory-api | http://localhost:8081/inventory |
| Prometheus | http://localhost:9090 |
| Tempo (trace query API) | http://localhost:3200 |
| Tempo (OTLP/HTTP receiver, for the agent's spans) | http://localhost:4318 |
| Loki (log query API) | http://localhost:3100 |
| Grafana (traces, logs, and metrics; anonymous) | http://localhost:3000 |
| inventory-api fault admin | http://localhost:9081/fault |

Ports are bound to `127.0.0.1` only. Prometheus scrapes every 5s
([`deploy/prometheus/prometheus.yml`](deploy/prometheus/prometheus.yml)).

## Fault injection

`inventory-api` serves a fault-injection admin API on a separate port (`ADMIN_ADDR`). It is not
instrumented or traced, and its logs go to stdout only, so fault state never appears in metrics,
traces, or Loki. See [ADR 0001](docs/adr/0001-fault-injection-admin-api.md) for why.

```bash
make fault-inventory-latency                        # inventory-api now responds in 800 ms
make fault-inventory-latency FAULT_LATENCY_MS=1500  # custom latency (max 10000)
make fault-inventory-latency FAULT_LATENCY_MS=3000  # beyond checkout-api's 2 s timeout: 502s
make fault-inventory-errors                         # 50% of inventory requests return 500
make fault-inventory-errors FAULT_ERROR_PERCENT=20  # custom error percentage (1-100)
make fault-clear                                    # back to the 20 ms baseline, no errors
curl localhost:9081/fault                           # current state; all zeros = no fault
```

The API is `GET`, `PUT {"latency_ms": n, "error_percent": p}` (either field or both), and
`DELETE` on `/fault`. A `PUT` replaces the whole fault, so an omitted field is turned off.
Faults are deterministic: delays are fixed (no jitter), and errors follow a counter-based
schedule instead of a random one, so exactly `p` of every 100 consecutive requests fail, spread
evenly. A failed request waits for the configured delay, then returns `500` and logs an ordinary
`inventory request failed` error; checkout-api turns it into a `502`.

## Scenarios

Each incident scenario lives in [`scenarios/<id>/`](scenarios/):

| File | Contents | Read by |
|---|---|---|
| `scenario.yaml` | the incident to raise and the fault to inject | scenario runner (`internal/scenarios`) |
| `ground-truth.yaml` | the expected root-cause code and required evidence | evaluator only (`internal/evaluation`) |

| Scenario | Alert (what the agent is told) | Fault | Raised when |
|---|---|---|---|
| `inventory-latency` | `HighCheckoutLatency` on checkout-api | inventory-api responds in 800 ms | checkout-api p95 > 500 ms |
| `inventory-errors` | `HighCheckoutErrorRate` on checkout-api | 50% of inventory-api requests return 500 | checkout-api 5xx ratio > 20% |
| `inventory-timeout` | `HighCheckoutErrorRate` on checkout-api | inventory-api responds in 3 s, past checkout-api's 2 s timeout | checkout-api 5xx ratio > 20% |

`inventory-errors` and `inventory-timeout` raise the same alert with the same text, and in both
checkout-api answers with `502`. Only the evidence tells them apart: inventory-api answering
`500` quickly, or being healthy but answering too late for checkout-api to wait.

For `inventory-timeout`, strict pass requires elevated inventory server latency and elevated
checkout dependency latency. The inventory measurement helps distinguish a slow inventory
service from network delay. A cited timeout log can provide additional evidence.

The investigation agent receives only the scenario's `incident` (alert, service, severity,
description), which describes the symptom and never the cause. The evaluator passes a diagnosis
only if it is valid (including at least one piece of evidence), refers to the scenario's incident,
and reports the expected root-cause code.

## Investigation tools

The agent can only observe the system through these tools ([`internal/tools`](internal/tools)):

| Tool | Does | Limits |
|---|---|---|
| `query_metrics` | standard measurements or read-only PromQL (instant or range) from a fixed Prometheus URL | query ≤ 1000 chars, range ≤ 60 min, ≤ 20 series, ≤ 30 points/series, 2 MiB response cap |
| `query_traces` | structured trace search (by service, minimum span duration, error status) or one trace by ID, against a fixed Tempo URL; the tool builds the TraceQL | catalog services only; lookback ≤ 60 min, ≤ 20 traces, ≤ 3 matching spans per trace, ≤ 50 spans per trace, allowlisted span attributes, 2 MiB response cap |
| `query_logs` | structured log search (by service, minimum severity, message text, trace ID, request ID) against a fixed Loki URL; the tool builds the LogQL | catalog services only, fault-admin entries always dropped; text ≤ 200 chars, lookback ≤ 60 min, ≤ 50 entries, allowlisted attributes, 2 MiB response cap |
| `inspect_service` | name, health status, version (from `GET /healthz`), and dependencies (from a fixed catalog) | catalog services only; never sees admin/fault endpoints |

All calls go through a registry that enforces a per-call timeout and payload size limit, logs
each call with its latency, and returns structured errors (`unknown_tool`, `invalid_input`,
`not_found`, `timeout`, `output_too_large`, `execution_failed`). The model-facing
`tool_call_seq` envelope adds about 30 bytes beyond the registry payload limit. The runner
reports how many times each tool was called.

`query_traces` and `query_logs` do not accept raw TraceQL or LogQL. Tempo also stores the
agent's own spans ([Agent traces](#agent-traces)), so `query_traces` returns only spans from
services in the catalog and hides trace roots from any other service. `query_logs` likewise returns only entries from catalog
services, and drops fault-admin entries even though they are never exported
([ADR 0005](docs/adr/0005-structured-trace-and-log-queries.md)).

## Metrics

Each service exposes `GET /metrics`. Prometheus sets the `job` label to the service name.

| Metric | Labels | Measures |
|---|---|---|
| `http_server_request_duration_seconds` | `route`, `method`, `status` | inbound requests handled by the service |
| `http_client_request_duration_seconds` | `peer`, `method`, `status` | outbound calls to a dependency, as seen by the caller (`status="error"` if no response) |
| `process_cpu_seconds_total`, `go_*` | | process and Go runtime |

`route` is the matched route pattern (`unmatched` for unknown paths). Request count and status
come from the histograms' `_count` series.

These separate the three latencies an investigation needs to tell apart:

```promql
# checkout-api server latency (p95)
histogram_quantile(0.95, sum by (le) (rate(http_server_request_duration_seconds_bucket{job="checkout-api", route="/checkout"}[1m])))

# checkout-api -> inventory-api dependency latency (p95)
histogram_quantile(0.95, sum by (le) (rate(http_client_request_duration_seconds_bucket{job="checkout-api", peer="inventory-api"}[1m])))

# inventory-api server latency (p95)
histogram_quantile(0.95, sum by (le) (rate(http_server_request_duration_seconds_bucket{job="inventory-api", route="/inventory"}[1m])))
```

## Traces

Both services are traced with OpenTelemetry ([`internal/telemetry`](internal/telemetry)) when
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set, as it is in Compose. Spans are pushed over OTLP/HTTP to
[Tempo](https://grafana.com/oss/tempo/) ([`deploy/tempo/tempo.yaml`](deploy/tempo/tempo.yaml)),
and W3C trace context is propagated from checkout-api to inventory-api, so one checkout request is
one trace:

```text
GET /checkout          checkout-api   server span
└── GET inventory-api  checkout-api   client span (the call to inventory-api)
    └── GET /inventory inventory-api  server span
```

Server spans are named after the route pattern. `/metrics` scrapes and the fault admin API are
not traced. Spans become searchable in Tempo about 20-30 s after the request:

```bash
# slow checkout traces from the last 10 minutes
curl -G localhost:3200/api/search \
  --data-urlencode 'q={ resource.service.name = "checkout-api" && duration > 500ms }' \
  --data-urlencode "start=$(( $(date +%s) - 600 ))" --data-urlencode "end=$(date +%s)"

# one trace by ID
curl localhost:3200/api/v2/traces/<trace-id>
```

The agent reads traces through the [`query_traces`](#investigation-tools) tool.

## Logs

Both services log JSON lines to stdout ([`internal/telemetry`](internal/telemetry)). When
`OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` is set, as it is in Compose, every record is also pushed over
OTLP/HTTP to [Loki](https://grafana.com/oss/loki/) ([`deploy/loki/loki.yaml`](deploy/loki/loki.yaml)).

Each request gets a request ID: the caller's `X-Request-ID` if valid, otherwise a new one. It is
returned in the response and forwarded from checkout-api to inventory-api. Every request is
logged once, and every record logged during a request carries the request and trace IDs:

```json
{"time":"...","level":"WARN","msg":"inventory lookup failed","service":"checkout-api","sku":"abc","error":"call inventory-api: ... context deadline exceeded ...","request_id":"3f2a...","trace_id":"9288...","span_id":"aca5..."}
{"time":"...","level":"ERROR","msg":"request","service":"checkout-api","method":"GET","route":"/checkout","status":502,"duration_ms":2001.9,"request_id":"3f2a...","trace_id":"9288...","span_id":"aca5..."}
```

5xx responses are logged at error level. `/metrics` scrapes are not logged, and the fault admin
API's logs are never exported. In Loki, `service_name` is the stream label, and `request_id`,
`trace_id`, `severity_text`, and the other fields are structured metadata:

```bash
# checkout-api errors from the last 10 minutes
curl -G localhost:3100/loki/api/v1/query_range \
  --data-urlencode 'query={service_name="checkout-api"} | severity_text="ERROR"' \
  --data-urlencode "start=$(( $(date +%s) - 600 ))000000000"

# every log line of one request, across services
curl -G localhost:3100/loki/api/v1/query_range \
  --data-urlencode 'query={service_name=~".+"} | trace_id="<trace-id>"' \
  --data-urlencode "start=$(( $(date +%s) - 600 ))000000000"
```

Entries are usually searchable in Loki within a few seconds. The agent reads logs through the
[`query_logs`](#investigation-tools) tool.

## Agent traces

`make eval`, `make eval-repeat` and `make eval-all` trace each investigation with OpenTelemetry
under the service name `ai-sre-agent`. The scenario runner, which runs on the host, exports spans
to Tempo's OTLP receiver at `127.0.0.1:4318` (`AGENT_TRACES_ENDPOINT`; set it to empty to turn
tracing off):

```text
investigation                 incident, budgets, outcome, root-cause code, totals
├── llm.request               model, finish reason, tokens, cost
├── tool.query_metrics        tool, input/output size, error code
├── llm.request
├── tool.query_traces
├── tool.query_logs
└── llm.final_diagnosis       the request whose diagnosis was accepted
```

LLM spans use the OpenTelemetry GenAI attribute names (`gen_ai.usage.input_tokens`, ...) and last
only as long as the model request; the tool calls a response asks for are siblings, not
children. A rejected diagnosis is a `diagnosis.rejected` event on the investigation span. Spans
never carry prompts, model output, tool input or output, or the diagnosis text, only IDs,
counts, sizes, codes, and the accepted root-cause code. Only the investigation is traced: the
runner's traffic, fault injection, and waits create no spans, so nothing about the fault reaches
Tempo.

To view an investigation, open Grafana at http://localhost:3000, go to **Explore**, choose the
**Tempo** datasource, and paste the trace ID from the report. Or fetch it directly:

```bash
curl localhost:3200/api/v2/traces/<trace-id>
```

Grafana is for people: it has provisioned Tempo, Loki, and Prometheus datasources and no
dashboards. The agent has no tool that reaches it, and `query_traces` never returns
`ai-sre-agent` spans.

## Requirements

- Go (version pinned in [`go.mod`](go.mod))
- `make`

## Development

```bash
make fmt    # format Go code in place
make vet    # go vet ./...
make test   # go test ./...
make ci     # gofmt check + vet + test (what CI runs)
```

CI ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs `make ci` on every pull request and on pushes to `main`.

## Documentation

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md): how the system is built today
- [docs/PROJECT.md](docs/PROJECT.md): goals and design principles
- [docs/adr/](docs/adr/): architecture decision records
- [docs/ROADMAP.md](docs/ROADMAP.md): milestones and exit criteria

## License

[MIT](LICENSE)
