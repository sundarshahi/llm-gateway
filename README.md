# llm-gateway

**Run Claude on your own server — authenticated by your Claude subscription, no API key required.**

`llm-gateway` turns the [Claude Code](https://claude.com/claude-code) CLI (and optionally the Gemini CLI or the OpenAI Codex CLI) into a small, fast HTTP service you self-host. Point any app — n8n, a Worker, a Python script, another Go service — at one endpoint and get cached, retried, schema-validated JSON back.

Because it drives the Claude Code CLI, it authenticates with a **Claude subscription OAuth token** (`CLAUDE_CODE_OAUTH_TOKEN`) — so you can run it on a server **without an Anthropic API key and without per-token API billing**. An API key works too if you prefer pay-as-you-go.

> ⚠️ Runtime dependency: the `claude` (and `gemini` / `codex`) CLI must be installed, on `PATH`, and authenticated on the host. This is a CLI-orchestration service, not a hosted API SDK.

---

## Two kinds of "key" — don't mix them up

| Key | Env var | What it's for |
|-----|---------|---------------|
| **Server AUTH token** | `LLM_AUTH_TOKEN` | A bearer token **you choose**. Clients must send it to use *your* gateway. This is what locks the endpoint down on a public server. |
| **Claude auth** | `CLAUDE_CODE_OAUTH_TOKEN` *(recommended)* **or** `ANTHROPIC_API_KEY` | How the `claude` CLI authenticates to Anthropic. The OAuth token uses your **Claude subscription** (no API key); the API key uses pay-as-you-go billing. |

So a locked-down, subscription-auth server sets **both**: `LLM_AUTH_TOKEN` (your gate) and `CLAUDE_CODE_OAUTH_TOKEN` (Claude's auth — no API key).

### Get a Claude OAuth token (no API key)

On a machine where you're logged into Claude Code:

```bash
claude setup-token        # prints a long-lived OAuth token
```

Put it on the server as `CLAUDE_CODE_OAUTH_TOKEN`. That's it — Claude now runs on your subscription, no API key involved.

### Use a ChatGPT subscription via Codex (optional)

The `codex` provider drives the [OpenAI Codex CLI](https://github.com/openai/codex) headless (`codex exec`). It uses whatever the CLI is logged in with, so a ChatGPT Plus/Pro subscription works without an OpenAI API key:

```bash
npm install -g @openai/codex
codex login                 # choose "Sign in with ChatGPT"
codex login status          # -> Logged in using ChatGPT
```

On a headless server use `codex login --device-auth`. Give each host its own login rather than copying `auth.json` between machines: ChatGPT sign-in tokens are refreshed in place, so two hosts sharing one copy can invalidate each other. An API key works too: `printenv OPENAI_API_KEY | codex login --with-api-key`.

Then call it with `"model":"codex"`:

```bash
curl -s localhost:8787/v1/llm -H "Authorization: Bearer $TOKEN" \
  -d '{"model":"codex","prompt":"Reply with exactly: PONG"}'
# {"model":"codex","ok":true,"text":"PONG"}
```

Notes: Codex has no native structured-output mode here, so `json` / `json_schema` requests are answered via JSON extraction from text (like Gemini), and `max_thinking_tokens` is not applied. Claude model names (`opus`, `sonnet`, `haiku`, `claude-*`), whether set on the job or by `LLM_DEFAULT_MODEL` / `LLM_MODEL_<STAGE>`, are ignored on codex jobs, which then use the CLI's default model. Any other `model_name` is passed to `--model`. Each call runs with `--sandbox read-only --ephemeral --ignore-user-config`, so the agent cannot modify the host and your `$CODEX_HOME/config.toml` (default `~/.codex/config.toml`: MCP servers, hooks) is not loaded. Codex's built-in tools (connectors, shell, browser) are always switched off; image generation is switched on only for image jobs (below). `tools` containing only `WebSearch` / `WebFetch` turns on Codex's live web search, so a research job written for Claude runs on codex unchanged. Any other tool would need the shell, so such a codex job is rejected. See `LLM_CODEX_SANDBOX` / `LLM_CODEX_USER_CONFIG` below. The Docker image does not bundle the Codex CLI.

### Generate images via Codex (optional)

Add `"image"` to a codex job and the prompt becomes an image description. Codex's built-in image tool draws it on the same ChatGPT login, so no OpenAI API key is needed. The image comes back inline as base64:

```bash
curl -s localhost:8787/v1/llm -H "Authorization: Bearer $LLM_AUTH_TOKEN" -d '{
  "model": "codex",
  "prompt": "Blog header for an article about cloud phone systems for small businesses. Warm, modern.",
  "image": {"aspect_ratio": "16:9"}
}'
# {"ok":true,"model":"codex","text":"<alt text>",
#  "images":[{"mime":"image/png","width":1672,"height":941,"bytes":2063969,
#             "base64":"iVBORw0...","alt":"<alt text>","revised_prompt":"Use case: ..."}]}
```

| `image` field | Default | Meaning |
|---------------|---------|---------|
| `aspect_ratio` | model picks | `W:H` (`16:9`, `1:1`, `2:3`, `1920x1080`...) or `square`, `landscape` (3:2), `portrait` (2:3), `wide` (16:9), `tall` (9:16). The long side may be at most 3x the short side. |
| `transparent` | `false` | Isolated subject on a transparent background (RGBA PNG). |
| `quality` | `high` | `high`: high reasoning effort, the model expands the prompt into a detailed art-direction spec, inspects the result and regenerates once if it finds a clear defect. `standard`: one pass, faster. |

`"image": true` uses all defaults. `system` / `prompt_name` text is passed along as art direction. The model keeps every detail of the prompt and adds no text, logos or watermarks unless asked. Output sizes come from the model (seen: 1672x941 for 16:9, 1536x1024 for 3:2, 1254x1254 for 1:1), and a call takes about 40-120 s. Image jobs are never cached or voted, cannot be combined with `json` / `json_schema` / `tools`, and are rejected with 400 on providers other than codex. A usage limit returns 429. The gateway reads the file from `$CODEX_HOME/generated_images/<thread id>/` and deletes that folder after each call.

---

## Features

- **Run Claude headless on a server** — subscription OAuth token *or* API key.
- **Structured output** — native JSON-schema mode (Claude), or schema-less JSON with tolerant extraction/repair (double-escaped envelopes, interior code fences, invalid string escapes).
- **Content-addressed cache** — identical requests return byte-identical replies and skip the subprocess entirely (see the 0.01s cache hits below). Pluggable: file, in-memory, or your own.
- **Self-consistency voting** — run N samples, return the JSON majority; the winner is cached.
- **Per-stage tuning** — model, vote count, and thinking budget resolved per named prompt (env by default, or a custom `Tuner`).
- **Retries + timeouts** — transient errors and invalid JSON retried; timeouts never are. Honors request-context cancellation (a disconnected client kills the spawn).
- **Concurrency limiting**, graceful drain, bearer auth, structured JSON logs, and a metrics hook.
- **Pluggable everything** — providers, cache, prompt store, post-processing, metrics.

---

## Quick start

### Docker (recommended for a server)

```bash
docker build -t llm-gateway .

docker run -p 8787:8787 \
  -e LLM_AUTH_TOKEN="$(openssl rand -hex 24)" \
  -e CLAUDE_CODE_OAUTH_TOKEN="<from: claude setup-token>" \
  llm-gateway
```

The image bakes the Claude Code binary; you supply auth at runtime.

### Binary

```bash
go build -o llm-gateway ./cmd/llm-gateway
LLM_AUTH_TOKEN=secret CLAUDE_CODE_OAUTH_TOKEN=... ./llm-gateway
```

### Call it

```bash
TOKEN=secret

# Plain text
curl -s localhost:8787/v1/llm -H "Authorization: Bearer $TOKEN" \
  -d '{"model":"claude","prompt":"Reply with exactly: PONG"}'
# {"model":"claude","ok":true,"text":"PONG"}

# Schema-validated JSON (native structured output)
curl -s localhost:8787/v1/llm -H "Authorization: Bearer $TOKEN" \
  -d '{"model":"claude","prompt":"Capital of Japan and its population in millions.",
       "json_schema":{"type":"object","properties":{"capital":{"type":"string"},
       "population_millions":{"type":"number"}},"required":["capital","population_millions"]}}'
# {"data":{"capital":"Tokyo","population_millions":37.4},"model":"claude","ok":true,...}
```

---

## HTTP API

| Method & path | Purpose |
|---------------|---------|
| `GET /health` | Liveness (no auth). |
| `POST /v1/llm` | Run one job. Body = a `Job`. |
| `POST /v1/llm/batch` | Run many concurrently. Body = `{"jobs":[Job, ...]}`. |

Auth: send `Authorization: Bearer <LLM_AUTH_TOKEN>` (or `X-LLM-Token`) on everything except `/health`. The route prefix is configurable (`LLM_BASE_PATH`, default `/v1`).

### The `Job` object

| Field | Type | Meaning |
|-------|------|---------|
| `model` | string | Provider: `"claude"`, `"gemini"` or `"codex"`. |
| `prompt` | string | User prompt. |
| `input` | any | Replaces `prompt`: a string is used as-is, anything else is JSON-encoded. |
| `system` | string | System prompt (ignored when `prompt_name` resolves one). |
| `prompt_name` | string | Loads a stored system prompt + optional schema; keys per-stage tuning. |
| `json` | bool | Expect a JSON reply (extracted from text). |
| `json_schema` | object | Native structured output (Claude). Implies `json`. |
| `samples` | int | `>1` → self-consistency voting. |
| `max_thinking_tokens` | int | Cap extended thinking for this call. |
| `model_name` | string | Specific model id (overrides defaults). |
| `tools` | string/array | Tool allow-list (default: none → pure, fast LLM call). `codex` accepts only `WebSearch` / `WebFetch` (→ its web search). |
| `image` | bool / object | Generate an image instead of text (codex only). See [Generate images via Codex](#generate-images-via-codex-optional). |
| `skip` / `echo` | bool / any | Short-circuit: return `echo` as data (pipeline plumbing). |

---

## Use as a Go library

```go
cfg := llmgateway.Config{
    MaxConcurrency: 4,
    Cache:          llmgateway.NewMemoryCache(),
    // Providers default to Claude + Gemini + Codex.
}
gw, _ := llmgateway.New(cfg)

res := gw.Run(ctx, llmgateway.Job{
    Model:  "claude",
    Prompt: "Summarize this in one sentence: ...",
    JSON:   true,
})
fmt.Println(res.OK, res.Data)
```

## Extension points

The core carries **no** application logic. Everything app-specific is injected on `Config`:

| Seam | Interface | Default |
|------|-----------|---------|
| Providers | `Provider` | Claude + Gemini + Codex |
| Where prompts/schemas live | `PromptStore` | `FilePromptStore` (optional learned-rules addendum) |
| Per-stage model/votes/thinking | `Tuner` | `EnvTuner` |
| Response cache | `Cache` | none (set `FileCache` / `MemoryCache`) |
| Reply rewriting | `PostProcess` hook | none |
| Metrics | `Metrics` | no-op |

See [`examples/seohooks`](examples/seohooks) for a real `PostProcess` hook and [`examples/customserver`](examples/customserver) for composing the generic routes with your own endpoints (here, a `/prompt/learn` tuning route).

---

## Configuration (env)

| Var | Default | Purpose |
|-----|---------|---------|
| `LLM_AUTH_TOKEN` | *(none)* | Bearer token clients must send. **Set this on any public server.** |
| `CLAUDE_CODE_OAUTH_TOKEN` | *(none)* | Claude subscription auth (no API key). |
| `ANTHROPIC_API_KEY` | *(none)* | Alternative Claude auth (pay-as-you-go). |
| `LLM_HOST` / `LLM_PORT` | `127.0.0.1` / `8787` | Bind address. |
| `LLM_BASE_PATH` | `/v1` | Route prefix for the LLM endpoints. |
| `LLM_MAX_CONCURRENCY` | `4` | Max simultaneous CLI spawns. |
| `LLM_TIMEOUT_MS` | `600000` | Per-call timeout. |
| `LLM_RETRIES` | `2` | Extra attempts on transient error / invalid JSON. |
| `LLM_CACHE_DIR` | *(off)* | Enable the on-disk response cache. |
| `LLM_DEFAULT_MODEL` | *(CLI default)* | Fallback model id. |
| `LLM_CODEX_SANDBOX` | `read-only` | Codex `--sandbox` policy (`read-only`, `workspace-write`, `danger-full-access`). |
| `LLM_CODEX_USER_CONFIG` | *(off)* | `1` loads `$CODEX_HOME/config.toml` instead of passing `--ignore-user-config`. |
| `LLM_MODEL_<STAGE>` · `LLM_VOTE_<STAGE>` · `LLM_THINK_<STAGE>` / `LLM_THINK_DEFAULT` | — | Per-stage tuning by `prompt_name`. |

---

## License

MIT
