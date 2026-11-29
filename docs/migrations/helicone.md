# Migrating from Helicone to Tower

This guide covers moving from Helicone to Tower, or running Tower as the gateway while rethinking observability. The key distinction: Helicone is commonly used as a proxy/observability layer in front of model providers; Tower is a self-hosted gateway with routing, traces, evals, sovereignty controls, and a console.

> **Honest scope:** Helicone and Tower solve overlapping but different problems. If your primary need is hosted observability dashboards, prompt logging workflows, or Helicone-specific analytics, Tower may replace part of the stack, not every capability. Plan the migration around which Helicone role you use today: proxy, observability, or both.

## What maps cleanly

| Helicone concept | Tower equivalent | Notes |
|---|---|---|
| Proxying model requests | `POST /v1/chat/completions`, `POST /v1/messages` | Point your app's OpenAI-compatible base URL at Tower. Tower routes to Ollama/OpenAI-compatible backends. |
| Request logging / tracing | `GET /v1/traces/{id}`, console, Postgres spans | Tower stores redacted span attributes. Prompts are not stored in spans by default. |
| Cost / usage visibility | `/metrics`, `/v1/overview`, `/v1/spend` | Tower tracks tokens and can report spend with configured cost/budgets. It is not a drop-in replacement for Helicone's full analytics product. |
| API key controls | `--create-key`, `REQUIRE_API_KEY`, RPM/token budgets | Tower keys are virtual gateway keys; provider keys remain backend config. |
| Operational dashboards | Tower console (`http://localhost:8080`) | Console includes overview, traces, evals/drift, workflows, metrics, models. |

## What changes

| Area | Helicone | Tower | Migration impact |
|---|---|---|---|
| Primary role | Observability/proxy layer | Self-hosted gateway + evals + sovereignty | You may replace Helicone proxying with Tower, but you should consciously choose where observability lives after migration. |
| Deployment model | Hosted or self-hosted Helicone deployment | Single Go binary + Postgres | Tower is simple to run, but you own operations, backups, and retention. |
| Data captured | Depends on Helicone config/features | Spans redact prompts; opt-in capture is separate and encrypted at rest | If you relied on prompt/response logging by default, decide whether to enable Tower capture (`CAPTURE_KEY`, per-key capture config) with explicit retention. |
| Routing behavior | Often forwards to selected provider/model | Can route by `auto`/tier/model with fail-closed sensitive handling | You gain routing and sovereignty controls; you must configure model roster and cloud policy. |
| Evals | External or separate workflows | Built-in golden-set faithfulness evals and drift | Tower can own RAG/gateway faithfulness checks; product analytics or other eval types may stay elsewhere. |

## What Tower doesn't do yet

- **Helicone-parity analytics and collaboration UI.** Tower's console is useful for gateway operations, but it is not a full replacement for every Helicone dashboard/reporting workflow.
- **Drop-in hosted observability SaaS.** Tower is self-hosted; there is no managed Tower cloud in this repo.
- **Universal provider proxy features.** Tower supports OpenAI-compatible chat, Anthropic messages, and OpenAI-compatible cloud backends; unsupported tool fields are rejected explicitly.
- **Automatic import of Helicone historical data.** Plan to keep Helicone data read-only for historical reference or export it separately before cutover.

## Step-by-step

### 1. Identify how you use Helicone

Split your current usage into:

- **Proxy/gateway:** apps send traffic through Helicone.
- **Observability:** teams use logs, traces, cost dashboards, alerts.
- **Security/governance:** key management, rate limits, data controls.

For each, decide: move to Tower, keep external, or run in parallel during migration.

### 2. Deploy Tower

```bash
docker compose up -d postgres
go run . --migrate
go run .
```

Set model backends:

```bash
export OLLAMA_URL=http://localhost:11434
export FAST_MODEL=qwen2.5:3b-instruct
export QUALITY_MODEL=qwen2.5:7b-instruct-q4_K_M
# Optional cloud fallback
export CLOUD_LADDER='groq|gsk_...|https://api.groq.com/openai/v1|openai/gpt-oss-20b'
```

### 3. Point application traffic at Tower

If your app currently uses an OpenAI-compatible SDK through Helicone, change base URL to Tower:

```bash
export OPENAI_BASE_URL=http://localhost:8080/v1
export OPENAI_API_KEY=$TOWER_KEY   # if REQUIRE_API_KEY=true
```

Create a Tower key if needed:

```bash
go run . --create-key my-app --key-rpm 60 --key-budget 200000
```

### 4. Decide your observability path

Tower gives you:

- **Traces:** `GET /v1/traces/{id}` and console trace inspector.
- **Metrics:** `GET /metrics` (Prometheus exposition).
- **OTLP export:** set `OTLP_ENDPOINT` to send spans to an external collector.
- **Console overview:** request, latency, token, model, and eval/drift views.

If you need long-term prompt/response bodies, enable opt-in capture deliberately:

```bash
go run . --generate-capture-key
export CAPTURE_KEY=<printed-key>
```

Then configure per-key capture through `POST /v1/captures/config`. Treat captured prompts/answers as sensitive data and set retention appropriately.

### 5. Run parallel for a short window

During cutover, send a subset of traffic to Tower and compare:

- Response compatibility and error handling.
- Latency and token usage.
- Trace completeness (`trace_id` on every response).
- Sensitive-request handling (`403 sensitive_cloud_blocked` when appropriate).

### 6. Decommission Helicone proxy path

After verification, remove Helicone-specific base URLs/headers from client config, keep any needed historical exports, and update runbooks to use Tower endpoints and console.

## Verification curl

```bash
# 1) Health and models
curl -s http://localhost:8080/health
curl -s http://localhost:8080/v1/models

# 2) Send a request through Tower
curl -s http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $TOWER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Give a one-word health check."}],"max_tokens":8}'

# 3) Inspect trace (replace TRACE_ID)
curl -s http://localhost:8080/v1/traces/TRACE_ID

# 4) Check metrics endpoint
curl -s http://localhost:8080/metrics | head
```

For observability-only migrations, you can also keep your existing model provider path and use Tower selectively where gateway routing, sovereignty, or evals add value. The right end state depends on whether Helicone was your proxy, your observability plane, or both.