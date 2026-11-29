# Migrating from TensorZero to Tower

This guide helps teams moving from TensorZero evaluate and execute a migration to Tower. The two systems overlap as self-hosted LLM gateways, but they optimize for different workflows: TensorZero centers inference functions/variants, feedback, and experimentation; Tower centers local-first routing, sovereignty, durable traces, and golden-set faithfulness evals.

> **Honest scope:** TensorZero has capabilities Tower does not currently replicate, especially around inference-level optimization and its feedback/experimentation model. Use this guide to map what translates cleanly, and plan explicitly for gaps.

## What maps cleanly

| TensorZero concept | Tower equivalent | Notes |
|---|---|---|
| Gateway endpoint for LLM calls | `POST /v1/chat/completions`, `POST /v1/messages` | Tower provides OpenAI-compatible chat and Anthropic Messages APIs. Clients can usually be repointed by base URL and auth header. |
| Model/provider configuration | Env vars: `OLLAMA_URL`, `FAST_MODEL`, `QUALITY_MODEL`, `OLLAMA_MODELS`, `CLOUD_*` / `CLOUD_LADDER` | Tower configuration is env/CLI driven, not a TensorZero-style TOML function/variant config. |
| Operational observability | Traces (`/v1/traces/{id}`), `/metrics`, console, OTLP export | Tower records redacted spans in Postgres; prompts are not stored in spans. OTLP export is opt-in via `OTLP_ENDPOINT`. |
| Model selection / routing | Tier routing (`fast`/`quality`/`auto`) + explicit model | Tower routes by explainable heuristics or configured policy; it does not implement TensorZero function variants. |
| Evals / quality checks | Golden-set faithfulness evals, drift reports, release gate | Tower's evals focus on retrieval-grounded faithfulness and drift over golden runs. |

## What changes

| Area | TensorZero | Tower | Migration impact |
|---|---|---|---|
| Configuration model | Structured config (functions, variants, metrics, tools) | Flat env vars + CLI flags | You will redesign config around models, tiers, keys, and eval suites rather than TensorZero functions/variants. |
| Core abstraction | Inference functions/variants with feedback loops | Gateway requests with routing reasons and eval runs | Application code that calls TensorZero-specific function APIs needs adaptation to chat/messages APIs. |
| Optimization loop | Inference/feedback oriented experimentation | Golden-set evals, drift, and model comparison runs | Tower can compare model runs (`--score-model`) and gate releases, but it is not a full feedback-driven optimization engine. |
| Data store / observability | TensorZero's observability stack | Postgres for spans/evals/workflows/keys | Expect simpler single-DB operations; validate schema/retention expectations. |
| Runtime | Rust-based stack | Single Go binary + Postgres | Operational footprint is small; GPU/model runtime (Ollama) remains separate. |

## What Tower doesn't do yet

- **TensorZero-style inference functions and variants.** Tower does not have a first-class function/variant abstraction with feedback-driven variant selection.
- **Inference-level optimization workflows.** Tower has evals and drift detection, but not TensorZero's full experimentation/optimization lifecycle.
- **Full tool/function parity on every ingress.** Unsupported tool fields are rejected with `400` rather than silently ignored.
- **ClickHouse-style analytics assumptions.** Tower uses Postgres and its own console/API; if you depend on TensorZero-specific observability schemas, plan a data migration or parallel run.

## Step-by-step

### 1. Inventory TensorZero usage

Capture:

- Which endpoints/SDK calls your apps use.
- Function/variant definitions and where selection logic lives.
- Models/backends (local and cloud).
- Feedback/metrics/experimentation workflows you actively rely on.
- Observability consumers (dashboards, alerts, exports).

Classify each item as: *maps to Tower*, *needs redesign*, or *keep external*.

### 2. Stand up Tower

```bash
docker compose up -d postgres
go run . --migrate
export OLLAMA_URL=http://localhost:11434
export FAST_MODEL=qwen2.5:3b-instruct
export QUALITY_MODEL=qwen2.5:7b-instruct-q4_K_M
go run .
```

If you expose Tower beyond localhost, set `ADDR` intentionally and review `CONSOLE_REMOTE`/`CONSOLE_TOKEN` per [docs/API.md](../API.md).

### 3. Map models and routing

Register local models:

```bash
export OLLAMA_URL=http://localhost:11434
export FAST_MODEL=qwen2.5:3b-instruct
export QUALITY_MODEL=qwen2.5:7b-instruct-q4_K_M
export OLLAMA_MODELS=qwen3:8b,qwen2.5:3b-instruct
```

Optional OpenAI-compatible cloud fallback:

```bash
export CLOUD_LADDER='groq|gsk_...|https://api.groq.com/openai/v1|openai/gpt-oss-20b'
```

Use explicit `model` names when you need deterministic selection, or `model:"auto"` / tier names (`fast`, `quality`) when you want Tower routing.

### 4. Replace TensorZero-specific request paths

For OpenAI-compatible clients, point to Tower:

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model":"auto",
    "messages":[{"role":"user","content":"Summarize what this gateway decided."}],
    "max_tokens":64
  }'
```

For Anthropic-compatible clients, use `/v1/messages` and `x-api-key` or Bearer auth as documented.

### 5. Recreate quality checks as Tower evals

Tower's eval workflow is golden-set based:

```bash
# draft, review, freeze a golden set
go run . --draft-golden --golden-version v3
# after reviewing evals/golden/v3.jsonl
go run . --freeze-golden --golden-version v3

# score it
go run . --score --golden-version v3

# drift report
go run . --drift --drift-golden v3
```

If you used TensorZero feedback loops for optimization, decide which signals become golden cases, which remain product analytics, and which need an external experimentation system.

### 6. Validate observability and operations

Check traces and metrics:

```bash
curl -s http://localhost:8080/v1/models
curl -s http://localhost:8080/metrics | head
```

For a chat response, capture `trace_id` and fetch:

```bash
curl -s http://localhost:8080/v1/traces/TRACE_ID
```

## Verification curl

```bash
# 1) Gateway health
curl -s http://localhost:8080/health

# 2) Chat through Tower router
curl -s http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Reply with the word ok."}],"max_tokens":8}'

# 3) Anthropic Messages compatibility
curl -s http://localhost:8080/v1/messages \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","max_tokens":32,"messages":[{"role":"user","content":"Reply with ok."}]}'

# 4) Inspect trace (replace TRACE_ID)
curl -s http://localhost:8080/v1/traces/TRACE_ID
```

A successful migration keeps client request/response compatibility where expected, makes routing decisions visible (`reason`, `tier`, `candidates`), and gives you a trace for every request.