# Open WebUI + Tower

[Open WebUI](https://github.com/open-webui/open-webui) is a self-hosted web UI for chatting with OpenAI-compatible APIs and local models. Tower exposes an OpenAI-compatible API (`/v1/chat/completions`, `/v1/models`) and can be used as Open WebUI's model backend, so Open WebUI users get Tower routing, traces, spend controls, and (when enabled) capture/audit.

## What you get

- **One OpenAI connection**: Open WebUI talks to Tower; Tower routes to local Ollama models or configured cloud backends.
- **Tower controls**: API keys, per-minute limits, token/monthly spend budgets, sensitive-data fail-closed routing, traces, and optional prompt/answer capture.
- **Tower console**: keep `http://127.0.0.1:8080/` available for traces, workflows, evals, GPU, and spend.

## Prerequisites

- Docker and Docker Compose.
- [Ollama](https://ollama.com) running on the host, with the models Tower is configured to use. Defaults: `qwen2.5:3b-instruct` (fast) and `qwen2.5:7b-instruct-q4_K_M` (quality).
- This repo checked out (the compose file builds the local Tower image).

## Quick start (Docker Compose)

The recipe lives at `docs/examples/open-webui.compose.yml`. It runs Postgres, Tower, and Open WebUI on one Compose network.

From the repo root:

```bash
docker compose -f docs/examples/open-webui.compose.yml up -d --build
docker compose -f docs/examples/open-webui.compose.yml run --rm tower --migrate
```

Then open:

- Open WebUI: <http://127.0.0.1:3000>
- Tower console/API: <http://127.0.0.1:8080>

Create the first Open WebUI admin account on first visit.

## Compose details

The example compose wires these services:

| Service | Purpose | Host port |
|---|---|---|
| `postgres` | Tower state (spans, keys, evals, workflows, etc.) | none |
| `tower` | OpenAI-compatible gateway + Tower console | `127.0.0.1:8080` |
| `open-webui` | Chat UI | `127.0.0.1:3000` |

Key environment variables:

```yaml
# Tower
OLLAMA_URL: http://host.docker.internal:11434
ADDR: 0.0.0.0:8080
CONSOLE_REMOTE: "true"          # safe because port is bound to 127.0.0.1
REQUIRE_API_KEY: "false"        # local demo default

# Open WebUI
OPENAI_API_BASE_URLS: http://tower:8080/v1
OPENAI_API_KEYS: ${TOWER_API_KEY:-}
ENABLE_OLLAMA_API: "false"
```

### Docker Desktop

`host.docker.internal` resolves to the host on Docker Desktop. The compose already includes:

```yaml
extra_hosts:
  - "host.docker.internal:host-gateway"
```

This lets the Tower container reach Ollama running on your machine at `http://host.docker.internal:11434`.

### Linux Docker Engine

On Linux, `host.docker.internal` is not always available by default. The example compose includes `extra_hosts: host.docker.internal:host-gateway`, which works on recent Docker Engine versions. If Ollama is still unreachable, either:

- run Ollama on a host address reachable from containers and set `OLLAMA_URL`; or
- add Ollama as another Compose service on the same network and set `OLLAMA_URL=http://ollama:11434`.

Check connectivity from the Tower container:

```bash
docker compose -f docs/examples/open-webui.compose.yml exec tower wget -qO- http://host.docker.internal:11434/api/tags
```

## Configure the OpenAI connection in Open WebUI

The compose example preconfigures the connection through environment variables. You can also configure it in the Open WebUI admin UI.

### Admin UI

1. Open Open WebUI and sign in as an admin.
2. Go to **Admin Panel** > **Settings** > **Connections**.
3. Under OpenAI API connections, add or edit a connection.
4. Set:
   - **API Base URL**: `http://tower:8080/v1` when Open WebUI runs in the same Compose network as Tower. Use `http://host.docker.internal:8080/v1` or `http://127.0.0.1:8080/v1` only when appropriate for your runtime/network layout.
   - **API Key**: a Tower key (`ak_...`) if `REQUIRE_API_KEY=true`; leave empty only when `REQUIRE_API_KEY=false` and Open WebUI can send no bearer token.
5. Save and verify the model list. Tower should report models from `GET /v1/models`.

### Environment variables

Open WebUI supports OpenAI-compatible provider configuration via:

- `OPENAI_API_BASE_URLS` - semicolon-separated base URLs.
- `OPENAI_API_KEYS` - semicolon-separated keys, same order as base URLs.

For a single Tower connection:

```bash
OPENAI_API_BASE_URLS=http://tower:8080/v1
OPENAI_API_KEYS=ak_your_tower_key
```

If `REQUIRE_API_KEY=false`, you can omit the key. Be careful: when a request includes an API key, Tower validates it even if `REQUIRE_API_KEY=false`. An invalid placeholder key will return `401 invalid_api_key`.

## Create a Tower API key

When `REQUIRE_API_KEY=true`, create a key before configuring Open WebUI:

```bash
docker compose -f docs/examples/open-webui.compose.yml run --rm tower --create-key openwebui --key-rpm 120 --key-budget 2000000
```

The command prints the `ak_...` secret once. Store it in your secret manager and put it in `TOWER_API_KEY` / Open WebUI connection settings.

Useful key options:

- `--key-rpm N` - requests per minute limit.
- `--key-budget T` - lifetime token budget.

## Per-key spend budgets and sovereignty

Tower keys are the control point when multiple users or apps share one gateway.

### Spend budgets

Tower tracks token usage and spend per key. The API exposes:

- `GET /v1/spend` - per-key spend, monthly spend, monthly budget, capture settings.
- `POST /v1/spend/budget` - set a key's monthly USD cap (`0` = unlimited).

Example:

```bash
curl -s http://127.0.0.1:8080/v1/spend/budget \
  -H 'Content-Type: application/json' \
  -d '{"key_id":1,"monthly_budget_usd":25}'
```

The Tower console also has spend/budget controls. When a monthly or lifetime budget is exhausted, Tower returns `403 budget_exceeded`.

### Sovereignty / sensitive routing

Tower is fail-closed for sensitive requests:

- Requests marked with `X-Tower-Sensitive: true`, body `"sensitive": true`, or detected by Tower's sensitive-keyword rules are not sent to non-local cloud models.
- Explicitly naming a non-local/cloud model for a sensitive request returns `403 sensitive_cloud_blocked`.
- If no local model remains eligible, Tower refuses the request rather than sending it off-box.

Keys also carry a `data_policy` (`cloud_ok` by default, `local_only` blocks cloud backends). This is useful for giving an Open WebUI connection a local-only policy.

### Mapping Open WebUI users to Tower keys

Open WebUI has its own user accounts, while Tower enforces limits on Tower API keys. Practical patterns:

- **Single shared key**: simplest; set one Tower key in Open WebUI. Spend/rate limits apply to the whole Open WebUI instance.
- **Separate Tower deployments/connections**: run separate Tower keys/endpoints for teams or environments that need different budgets/policies.
- **Per-user Tower keys**: possible only if your Open WebUI deployment/proxy can inject different upstream keys per user. Plain Open WebUI connection config is usually one shared connection.

## Optional: enable capture for audit

Capture stores prompt/answer pairs for keys that opt in. It is off by default.

1. Generate a capture key:

   ```bash
   docker compose -f docs/examples/open-webui.compose.yml run --rm tower --generate-capture-key
   ```

2. Set `CAPTURE_KEY=<base64...>` in the Tower service environment and restart Tower.
3. Enable capture for a specific Tower key:

   ```bash
   curl -s http://127.0.0.1:8080/v1/captures/config \
     -H 'Content-Type: application/json' \
     -d '{"key_id":1,"enabled":true,"retention_days":30}'
   ```

4. Read captures from the local console/API:

   ```bash
   curl -s "http://127.0.0.1:8080/v1/captures?key_id=1&limit=20"
   ```

Notes:

- Captures contain plaintext prompts/answers; treat them as sensitive.
- The captures endpoint is served by the console and is local-only unless `CONSOLE_REMOTE=true`.
- Retention is clamped to 1-3650 days; default 30.
- See `docs/PRIVACY.md` and `docs/API.md` before enabling capture outside a trusted local environment.

## Verify with curl

Check Tower models:

```bash
curl -s http://127.0.0.1:8080/v1/models
```

Send a chat request through Tower's OpenAI-compatible endpoint:

```bash
curl -s http://127.0.0.1:8080/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "auto",
    "messages": [{"role":"user","content":"Reply with the word ok."}],
    "max_tokens": 8
  }'
```

If `REQUIRE_API_KEY=true`, add `-H "Authorization: Bearer $TOWER_API_KEY"`.

Confirm Open WebUI can reach Tower from inside its container:

```bash
docker compose -f docs/examples/open-webui.compose.yml exec open-webui curl -s http://tower:8080/v1/models
```

## Troubleshooting

### Open WebUI shows no models

- Check Tower is up: `docker compose -f docs/examples/open-webui.compose.yml ps`.
- Check Tower logs: `docker compose -f docs/examples/open-webui.compose.yml logs --tail=200 tower`.
- Verify `OPENAI_API_BASE_URLS` points to `http://tower:8080/v1` (same Compose network) and includes `/v1`.
- Verify `GET /v1/models` returns data.

### 401 `missing_api_key` or `invalid_api_key`

- If `REQUIRE_API_KEY=true`, create a Tower key and configure it in Open WebUI.
- If `REQUIRE_API_KEY=false`, do not send a random placeholder key; Tower validates any key that is present.
- Make sure the key is a real `ak_...` value minted by Tower.

### 403 `sensitive_cloud_blocked` or `budget_exceeded`

- `sensitive_cloud_blocked`: the request was treated as sensitive and no local model was eligible. Use a local model, remove sensitive markers/content, or review Tower sovereignty settings.
- `budget_exceeded`: the key hit its lifetime token budget or monthly spend cap. Raise the budget or rotate keys.

### 502/503 from Tower, or models unavailable

- Ensure Ollama is running and reachable from the Tower container.
- Pull required models on the host:

  ```bash
  ollama pull qwen2.5:3b-instruct
  ollama pull qwen2.5:7b-instruct-q4_K_M
  ```

- Check `OLLAMA_URL` and Docker host networking (`host.docker.internal`).

### Open WebUI starts but cannot reach Tower

- From Open WebUI container: `curl http://tower:8080/health`.
- Confirm both services are in the same Compose project/network.
- If you run Open WebUI outside this Compose file, use a host-reachable Tower URL instead of `http://tower:8080/v1`.

### Capture endpoint returns `not_configured` or `capture_unavailable`

- `not_configured`: capture store was not wired.
- `capture_unavailable`: `CAPTURE_KEY` is not set or capture is not readable for the stored rows. Set `CAPTURE_KEY` and enable capture for the key.

## Limitations / caveats

- **One Open WebUI connection usually means one Tower key.** Tower per-key budgets/rate limits are enforced per Tower API key, not per Open WebUI user account.
- **Prompt privacy depends on configuration.** Tower's normal gateway path does not store prompts in spans; conversations/capture features can store prompt content when used. Review `PRIVACY.md` before enabling capture or exposing the console.
- **Console exposure.** The example binds Tower to `127.0.0.1:8080` and sets `CONSOLE_REMOTE=true` for container access. Do not widen exposure without a reverse proxy/auth boundary.
- **Local model capacity.** On small GPUs, large models and concurrent eval/chat traffic contend for VRAM. See `docs/VRAM.md`.
- **Open WebUI image tag.** The example uses `ghcr.io/open-webui/open-webui:main` for simplicity; pin a specific version for reproducible deployments.
- **Sovereignty controls are evolving.** The codebase includes per-key `data_policy` and fail-closed sensitive routing; verify the current management surface in `docs/API.md` and the console before relying on a specific UI workflow.
