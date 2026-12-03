# CPU re-run — December 2026

Re-runs the [October bake-off](../cpu-bakeoff-20261016/README.md) phase-2 suite
([`v2-datalake`](../../../tests/ai-evals/cases/v2-datalake.json), 17 cases) for
the default planner only (`qwen3:8b` with few-shot examples). Two runs cover the
current code (main, and then this branch); a third confirms the final fixes.

Setup matches October: 4 vCPU / 15 GiB, CPU-only, Ollama 0.40.5, the same Q4
GGUF, temperature 0, seed 42, thinking off, `OLLAMA_NUM_CTX=8192`,
`AI_FEW_SHOT=true`, real `/api/ai/*` handlers through the October harness
(enterprise build). One difference: `OLLAMA_TIMEOUT_SECONDS=480`, the value
compose and Helm now ship (October used the 240s code default). All 17 golden
outputs pass on each build, so every miss is the model's.

| Run | Passed | Mean / P95 latency | Failing |
|---|---|---|---|
| October (`22ff515`) | 14/17 | 151s / 328s | fork zones, Kafka parse/dedupe, Spark SQL |
| main (`dfdd795`) | **13/17** | 200s / 572s | fork zones, Kafka dedupe scope, Spark SQL, nightly schedule |
| this branch, first cut | 15/17 | 207s / 582s | fork zones, Spark SQL |
| this branch, final | **16/17** | 193s / 572s | fork zones |

## What failed on main, and the fix

- **Nightly incremental (product bug).** The model returned trigger type
  `"schedule"` with `0 15 * * *` for "01:15". The planner schema allowed any
  trigger type, so this was returned as ready, and the saved pipeline would
  never have run: only `cron` creates a Temporal schedule. The schema now
  restricts `trigger.type` to `manual|cron|webhook|event|asset`, a cron trigger
  needs a 5-field schedule (otherwise the repair round fixes it), and the prompt
  shows a UTC example. The model also added a filter node to do "incremental"
  by hand; the prompt now says incremental loads are source cursor config.
  Final run: `cron`, `15 1 * * *`, no filter.
- **Spark SQL.** The model ignored "Using the Spark SQL engine" and added a
  contract node. With a Spark worked example and an explicit rule it dropped the
  extra node but still left `execution` out, so a check now sends a ready answer
  back for repair when the request names Spark/Flink SQL and the engine is
  missing. Final run: `spark-sql` with
  `SELECT DATE(event_time) AS event_day, COUNT(*) AS event_count FROM source GROUP BY event_day`.
- **Kafka dedupe.** Missed `scope: pipeline` for "across the whole pipeline";
  fixed by a phrasing rule.
- **Fork zones (still failing).** All seven nodes and configs are right, but the
  model wires `fork -> sink.iceberg`, `sink.s3 -> filter` and leaves dedupe as a
  dead end, identically with the new three-branch example. The proposal is
  returned with "Review the graph before saving", so the user fixes the edges on
  the canvas.

The v1 corpus also expected `"type": "schedule"` for a daily copy; it now
expects `cron`.

## Latency

Four of 17 cases now take one repair round (mean 0.29), so a request can make
two model calls. The fork case took 572-582s, above the web proxy's 540s
timeout; see the proxy-timeout PR. CPU latency is the main limit: a GPU brings
each call to seconds.
