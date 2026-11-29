# Migrating from LiteLLM to Tower

This guide maps a common LiteLLM proxy setup to Tower. It is written for teams running LiteLLM as an OpenAI-compatible gateway in front of local or cloud models and evaluating Tower for local-first routing, evals, sovereignty controls, or a smaller operational footprint.

> **Honest scope:** LiteLLM is a mature, broad provider gateway. Tower is a single Go binary focused on a narrower job: route model traffic, keep sensitive requests local, record traces, and run faithfulness evals against a Postgres-backed store. If you rely on LiteLLM's long tail of provider integrations or admin features, read [What Tower doesn't do yet](#what-tower-doesnt-do-yet) before migrating.

## What maps cleanly

| LiteLLM concept | Tower equivalent | Notes |
|---|---|---|
| OpenAI-style chat endpoint | `POST /v1/chat/completions` | Tower accepts OpenAI chat shape, including `stream: true` SSE. Tower also adds `reason`, `backend`, `tier`, `trace_id`, `candidates`. |
| Anthropic-style clients | `POST /v1/messages` | Tower translates Anthropic Messages requests into the same internal router. Text content is supported; `tools`/`tool_choice` are rejected with `400` until tool passthrough lands. |
| Model list / model alias | `FAST_MODEL`, `QUALITY_MODEL`, `OLLAMA_MODELS`, `CLOUD_MODEL` / `CLOUD_LADDER` | Tower has explicit fast/quality tiers plus optional extra local models and OpenAI-compatible cloud rungs. |
| Virtual keys / RPM / budgets | `tower --create-key ...`, `REQUIRE_API_KEY=true` | Keys are SHA-256 hashed at rest. Per-key RPM and lifetime token budgets are enforced; monthly USD budget is available via console/API. |
| Proxy health / model visibility | `GET /health`, `GET /v1/models`, `/metrics` | `/v1/models` includes `tier`, `local`, and `up`. `/metrics` exposes Prometheus-style counters/gauges. |
| Request tracing | `GET /v1/traces/{id}`, `X-Trace-ID`, console | Every response carries a trace id; spans are stored in Postgres. Prompts are not stored in spans. |
| Fallbacks | Built-in fallback chain | On backend failure, Tower tries other eligible candidates. Sensitive requests never gain a cloud candidate. |

## What changes

| Area | LiteLLM | Tower | Migration impact |
|---|---|---|---|
| Configuration | Typically YAML (`model_list`, `router_settings`, `litellm_settings`) + env vars | Environment variables + CLI flags | Move model/routing config into env vars or deployment manifests. There is no Tower YAML config file. |
| Runtime | Python service + dependencies | Single Go binary | Simpler deploy; no Python runtime for the gateway itself. |
| Local models | Provider adapters / Ollama config | First-class Ollama backend (`OLLAMA_URL`) | Point Tower at Ollama and register models with `FAST_MODEL`, `QUALITY_MODEL`, `OLLAMA_MODELS`. |
| Provider breadth | Very broad provider catalog | Ollama + any OpenAI-compatible cloud backend | If you use many non-OpenAI-compatible providers, keep LiteLLM for those routes or front them with an OpenAI-compatible adapter. |
| Routing | Router settings, model groups, policies | Heuristic/learned tier routing + fail-closed sensitive planning | Review routing reasons (`reason`, `tier`, `candidates`) and adjust model placement. Tower's default rule is explainable, not a weighted cost optimizer across dozens of providers. |
| Evals | External eval tooling / integrations | Built-in golden-set faithfulness evals, drift report, release gate | You can move RAG/gateway faithfulness checks into Tower; other eval types may remain external. |
| Observability | Callbacks, logs, integrations | Postgres spans, `/metrics`, OTLP export, console, MCP | Expect a different observability shape. Tower can export OTLP when `OTLP_ENDPOINT` is set. |
| Data handling | Depends on deployment/config | Prompts not stored in spans; sensitive requests fail closed for cloud | Good fit for local-first/sensitive workloads; verify capture/retention settings if you enable opt-in capture. |

## What Tower doesn't do yet

- **LiteLLM-level provider breadth.** Tower speaks OpenAI chat/completions, Anthropic messages, and can call OpenAI-compatible cloud endpoints. It does not aim to mirror LiteLLM's full provider catalog.
- **Drop-in parity for every LiteLLM feature.** Admin UI workflows, callback ecosystem breadth, model-group semantics, and some advanced routing policies are not 1:1 replacements.
- **General tool/function-calling passthrough on all ingresses.** `/v1/chat/completions` and `/v1/messages` reject unsupported tool fields with `400` rather than silently dropping them.
- **Hosted SaaS control plane.** Tower is self-hosted. You run the binary, Postgres, and your model backends.

## Step-by-step

### 1. Inventory your LiteLLM config

From your LiteLLM config, collect:

- Models exposed to clients (names/aliases).
- Which model is "cheap/fast" vs "strong/quality".
- Local backends (Ollama/vLLM/etc.) and cloud backends.
- API key, RPM, and budget policies.
- Any client dependencies on unsupported fields (`tools`, `tool_choice`, `n>1`, `logprobs`).

### 2. Deploy Tower with Postgres

```bash
docker compose up -d postgres
go run . --migrate
go run .
```

Or use the app profile / release binary as described in [README.md](../../README.md). Tower listens on `127.0.0.1:8080` by default; set `ADDR=0.0.0.0:8080` only when you intentionally expose it.

### 3. Map LiteLLM model config to Tower env vars

Example LiteLLM-style intent:

```yaml
model_list:
  - model_name: fast
    litellm_params:
      model: ollama/qwen2.5:3b-instruct
      api_base: http://localhost:11434
  - model_name: quality
    litellm_params:
      model: ollama/qwen2.5:7b-instruct-q4_K_M
      api_base: http://localhost:11434
```

Tower equivalent:

```bash
export OLLAMA_URL=http://localhost:11434
export FAST_MODEL=qwen2.5:3b-instruct
export QUALITY_MODEL=qwen2.5:7b-instruct-q4_K_M
# Optional: expose additional local models by exact name
export OLLAMA_MODELS=qwen3:8b,qwen2.5:3b-instruct
```

For a cloud fallback (OpenAI-compatible):

```bash
export CLOUD_LADDER='groq|gsk_...|https://api.groq.com/openai/v1|openai/gpt-oss-20b'
# or single-backend cloud config:
# export CLOUD_BACKEND_NAME=groq
# export CLOUD_BASE_URL=https://api.groq.com/openai/v1
# export CLOUD_MODEL=openai/gpt-oss-20b
# export GROQ_API_KEY=gsk_...
```

Keep cloud credentials in env/secret management. Do not commit them into docs, compose files, or scripts.

### 4. Map keys and limits

Create a Tower virtual key:

```bash
go run . --create-key app-prod --key-rpm 60 --key-budget 200000
```

Run the gateway with key enforcement:

```bash
export REQUIRE_API_KEY=true
go run .
```

Use the key as a Bearer token:

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $TOWER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Say hello in one word."}]}'
```

### 5. Point clients at Tower

For OpenAI-compatible clients, change the base URL to Tower:

```bash
export OPENAI_BASE_URL=http://localhost:8080/v1
export OPENAI_API_KEY=$TOWER_KEY
```

Then test with the same chat-completions shape most LiteLLM clients already use.

### 6. Validate routing, sovereignty, and observability

Check the response fields Tower adds:

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $TOWER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Explain why routing matters in one sentence."}]}' 
```

Look for `reason`, `tier`, `backend`, `candidates`, and `trace_id`.

## Verification curl

```bash
# 1) Health
curl -s http://localhost:8080/health

# 2) Models (check tier/local/up)
curl -s http://localhost:8080/v1/models

# 3) Chat completion through Tower
curl -s http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $TOWER_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"auto","messages":[{"role":"user","content":"Give me a one-word sanity check."}],"max_tokens":8}'

# 4) Fetch the trace returned by the chat response
# Replace TRACE_ID with the trace_id field from step 3.
curl -s http://localhost:8080/v1/traces/TRACE_ID
```

If step 3 returns `401`/`403`, confirm `REQUIRE_API_KEY`, key validity, RPM, and budgets. If it returns `503 model_not_pulled`, pull the configured Ollama model.
