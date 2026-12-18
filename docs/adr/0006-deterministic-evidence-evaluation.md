# ADR 0006 — Deterministic evidence evaluation

- Status: Accepted
- Date: 2026-12-18

## Context

Exact root-cause matching gives a stable accuracy metric. A matching code can still come with
unsupported evidence. The evaluator needs to establish which observations the investigation
received and which structured claims those observations support.

## Decision

Keep the closed root-cause taxonomy from ADR 0002. Add a catalog service, registered tool,
signal, finding, and citation to each evidence item alongside its source and written observation.
The service is the emitter or measurement subject. For outbound calls it is the caller.
The signals are `server_latency`, `dependency_latency`, `server_errors`, `dependency_errors`,
`timeouts`, and `availability`. Quantitative signals use `elevated` or `normal`.
Availability uses `available` or `unavailable`. Future resource and pool signals enter the
schema and claim validation when their deterministic rules are available.

Each dispatched result includes `tool_call_seq` and either `result` containing the registry
payload or `error` containing the failure. Successful dispatches retain exactly the capped
payload supplied to the model. The registry output cap applies to the payload. The model-facing
envelope adds about 30 bytes. The output envelope and submission schema are part of the agent
fingerprint. A citation requires the sequence and the following selectors.

| Tool response | Selector |
| --- | --- |
| Prometheus vector or matrix | `item_index` in `series`, plus `sample_index` in `values` or 0 for an instant `value` |
| Trace lookup | `item_index` in `spans` |
| Trace search | `trace_index` in `traces`, plus `item_index` in that trace's `spans` |
| Log search | `item_index` in `entries` |
| Service inspection | `field: status` |

Array indices are zero-based and refer to the order in the response. A citation needs a
successful result from an earlier assistant turn, so results generated in the same turn as a
valid submission cannot establish provenance. Scalar results and unreturned items also
cannot establish provenance.

### Correctness rules

The evaluator resolves against successful calls with the matching tool and exact returned
service identity. It takes the identity from a metric's `job` label, the selected span's or
log entry's service, or the inspection's name. Arbitrary PromQL can transform or synthesize
series. Its labels can resolve a citation, while numeric correctness requires a typed
`query_metrics` measurement. Measurements use fixed PromQL and include their service and
signal in the result. The tool still supports custom queries for exploration.

Each benchmark scenario supplies evaluator-only `required_evidence` entries with service,
signal, finding, and unit. Latency and error entries also specify a threshold. A required
quantitative normal claim specifies `normal_window_seconds`. Each service and signal may
appear once among the requirements. Structured claims describe the incident period. Baseline
comparisons belong in the written observation.

For `inventory-timeout`, strict pass requires elevated inventory server latency (at least
0.5 seconds) and elevated checkout dependency latency (at least 1.8 seconds). Inventory's own
latency is the distinguishing signal between a slow dependency and network delay (ADR 0002).
The evaluator can credit a structured timeout log as supporting evidence when submitted.

| Signal | Accepted observations |
| --- | --- |
| Server or dependency latency | A standard p95 measurement in seconds. A full HTTP span of the corresponding role can establish one elevated request, as can an HTTP access log for server latency. |
| Server errors | A standard 5xx ratio, a request log with a route and a 5xx status, or a full server span with an HTTP 5xx status. |
| Dependency errors | A standard failed-request ratio, or a full HTTP client span with a 5xx response or an error status without an HTTP response code (transport failure). |
| Timeouts | A structured timeout event emitted by the caller when a dependency request exceeds its deadline. |
| Availability | A health probe status or a standard Prometheus `up` measurement. `healthy` and 1 support availability. `unhealthy`, `unreachable`, and 0 support unavailability of the probe or scrape target. |

Latency and error measurements aggregate the previous 30 seconds. Finite values at or above
the threshold establish elevated measurements from fault application onward. Including
pre-fault traffic can dilute the elevated signal when the baseline is healthy. A single
request log or span establishes occurrence of an elevated event. Estimating a rate or
percentile requires a standard measurement.

Quantitative normal claims require consecutive below-threshold measurements from the same
series ending at the cited sample, with gaps of at most five seconds over the whole required
window. Every qualifying sample must fall at least 30 seconds after fault application so its
entire lookback is post-fault. Empty results, missing values, NaN and
infinity cannot establish a finding. `query_metrics` range steps are 5 seconds for 1 and 2
minutes, and longer ranges use coarser steps, so a normal claim needs a range of at most two
minutes to satisfy the five-second gap rule. Trace search matches lack the role and
timing fields needed for correctness. An empty trace or log search provides no finding.
For claims outside the required set, the evaluator applies a 0.5-second latency threshold,
a 0.2 error ratio threshold, and a 10-second normal window.

### Scoring

- **Provenance coverage** is the number of resolved items divided by submitted items.
- **Correctness** is the number of items supported by the returned observation and rule
  divided by submitted items. A claim contrary to a required finding receives no credit
  even if its citation resolves.
- **Completeness** is the number of distinct required findings established by correct
  evidence divided by the number of requirements. Repeating a correct claim adds no coverage.
- **Root-cause pass** retains the valid diagnosis and exact root-cause match requirement.
  **Strict pass** also requires nonempty evidence, full correctness and completeness, and
  zero claims contradicting a required finding.

An observation timestamp must be well formed, at or after fault application, and no later than
the cited call's completion. The evaluator assumes the runner's host clock and the telemetry
containers' clocks (including the Docker Desktop VM) are synchronized. A missing
fault-application time makes evidence ineligible. Scenarios without a fault will need an
explicit incident or baseline start time. Zero denominators are unavailable. A benchmark
ground-truth file without requirements fails validation. The suite pools counts from valid
diagnoses for evidence percentages and uses all started investigations for strict pass rate
and its Wilson 95% interval. It keeps root-cause accuracy as the existing baseline metric.
Single-run and suite exit codes continue to use root-cause pass.

## Consequences

The evaluator can score each claim deterministically without making new telemetry queries or
using another model. The reports list citation problems, contradictions, and unestablished
requirements with fixed reason text. Suite JSON schema v2 adds evidence and strict-pass fields
without persisting diagnosis prose or tool payloads. The same scoring works across models.
Its scope is the structured claim and the observation it cites. Assessing the written explanation
would require a separate evaluation design.
