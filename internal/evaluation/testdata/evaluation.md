# Evaluation

**Incomplete** (setup_error)

## Configuration

| Key | Value |
| --- | --- |
| Started (UTC) | 2026-10-26T12:00:00Z |
| Git SHA | fixture-commit |
| Git dirty | true |
| Agent fingerprint | fixture-fingerprint |
| Configured model | configured-model |
| Serving models | served-a, served-z |
| Effort | medium |
| Runs per scenario | 2 |
| Baseline | 1m0s |
| Traffic (requests/s) | 20 |
| Reset | true |
| Cooldown | 0s |
| Investigation budgets (LLM requests / tool calls / duration) | 20 / 15 / 5m0s |
| LLM limits (tokens / retries) | 16000 / 2 |
| LLM timeouts (attempt / preflight) | 2m0s / 30s |
| Timeouts (tool call / HTTP / health probe) | 15s / 10s / 2s |
| Tool output limit (bytes) | 32768 |

| Backend | Image reference | Repository digests |
| --- | --- | --- |
| loki | grafana/loki:3.7.8 | n/a |
| tempo | grafana/tempo:3.1.0 | grafana/tempo@sha256:fixture-digest |

| Scenario | Scenario SHA-256 | Ground truth SHA-256 |
| --- | --- | --- |
| latency | latency-scenario-hash | latency-truth-hash |
| timeout\|&lt;test&gt; | n/a | n/a |

## Coverage

| Scope | Planned | Attempted | Investigation started | Completed | Setup failed | Cancelled | Cleanup failed | Unattempted |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Overall | 4 | 3 | 2 | 2 | 1 | 0 | 0 | 1 |
| latency | 2 | 2 | 2 | 2 | 0 | 0 | 0 | 0 |
| timeout\|&lt;test&gt; | 2 | 1 | 0 | 0 | 1 | 0 | 0 | 1 |

Coverage columns can overlap. Cancelled runs are excluded from completed runs.

## Outcomes

| Scope | Correct | Valid | Accuracy | Wilson 95% | Investigation success | Outcomes |
| --- | --- | --- | --- | --- | --- | --- |
| Overall | 1 | 1 | 50.0% | 9.5%–90.5% | 50.0% | budget_exhausted 1, correct 1 |
| latency | 1 | 1 | 50.0% | 9.5%–90.5% | 50.0% | budget_exhausted 1, correct 1 |
| timeout\|&lt;test&gt; | 0 | 0 | n/a | n/a | n/a | n/a |

Accuracy and investigation success use started investigations as the denominator.

## Evidence

| Scope | Provenance coverage | Correctness | Completeness | Contradictions | Strict passes | Strict pass rate | Wilson 95% |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Overall | 50.0% | 50.0% | 50.0% | 0 | 0 | 0.0% | 0.0%–65.8% |
| latency | 50.0% | 50.0% | 50.0% | 0 | 0 | 0.0% | 0.0%–65.8% |
| timeout\|&lt;test&gt; | n/a | n/a | n/a | 0 | 0 | n/a | n/a |

Evidence percentages pool counts from valid diagnoses. Strict pass rate uses all started investigations.

## Work and latency

| Scope | Tool calls (mean / median / max) | Failed tools | Duplicate calls | Invalid calls | Rejected diagnoses | LLM requests | LLM retries | Duration (median / p90 ms) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Overall | 4.0 / 4.0 / 6 | 2 | 2 | 1 | 3 | 6 | 1 | 4000.0 / 5600.0 |
| latency | 4.0 / 4.0 / 6 | 2 | 2 | 1 | 3 | 6 | 1 | 4000.0 / 5600.0 |
| timeout\|&lt;test&gt; | n/a / n/a / n/a | 0 | 0 | 0 | 0 | 0 | 0 | n/a / n/a |

## Tokens and estimated cost

| Scope | Input | Output | Cache read | Cache write | Known cost runs | Total | Mean |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Overall | 800 | 140 | 500 | 50 | 1/2 | $0.0300 (partial subtotal) | $0.0300 (known runs only) |
| latency | 800 | 140 | 500 | 50 | 1/2 | $0.0300 (partial subtotal) | $0.0300 (known runs only) |
| timeout\|&lt;test&gt; | 0 | 0 | 0 | 0 | 0/0 | n/a | n/a |

## Attempts

With reset enabled, each trace ID is available only until the next reset.

| Scenario | Run | Investigation | Actual | Expected | Provenance | Correctness | Completeness | Strict pass | Lifecycle | Trace ID |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| latency | 1 | correct | INVENTORY_DOWNSTREAM_LATENCY | INVENTORY_DOWNSTREAM_LATENCY | 50.0% | 50.0% | 50.0% | false | completed | n/a |
| latency | 2 | budget_exhausted | n/a | INVENTORY_DOWNSTREAM_LATENCY | n/a | n/a | n/a | false | completed | n/a |
| timeout\|&lt;test&gt; | 1 | n/a | n/a | n/a | n/a | n/a | n/a | n/a | setup failed | n/a |

## Evidence issues

| Scenario | Run | Evidence index | Call sequence | Claim | Reason |
| --- | --- | --- | --- | --- | --- |
| latency | 1 | 1 | 2 | inventory-api/server_latency/elevated | citation does not reference a successful recorded call |
| latency | 1 | — | — | checkout-api/dependency_latency/elevated | required finding not established |
