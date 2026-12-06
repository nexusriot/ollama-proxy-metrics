# Configuring Ollama Proxy + Metrics

Detailed setup and configuration guide. For a quick start see the
[README](../README.md); for internals, the REST API, schema and metrics see
[DESIGN.md](DESIGN.md).

- [Connecting Ollama](#connecting-ollama)
- [Pointing your Ollama clients at the proxy](#pointing-your-ollama-clients-at-the-proxy)
- [All options](#all-options)
- [Cost estimation](#cost-estimation)
- [Multiple upstreams](#multiple-upstreams-model-aware-routing)
- [Concurrency limiting](#concurrency-limiting) · [Response cache](#response-cache) · [Daily budgets](#daily-budgets) · [Rate limiting](#rate-limiting)
- [Model name normalization](#model-name-normalization) · [Token estimation](#token-estimation)
- [Request size limit](#request-size-limit) · [Graceful shutdown](#graceful-shutdown)
- [API keys](#api-keys) · [Admin authentication](#admin-authentication)
- [Monitoring with Prometheus + Grafana](#monitoring-with-prometheus--grafana)
- [Usage examples (curl)](#usage-examples-curl) · [Session tracking](#session-tracking)

## Connecting Ollama

The proxy never starts Ollama for you unless you opt in (Scenario 3). Point it at
your Ollama via `OLLAMA_UPSTREAM` (in `.env` or directly in `docker-compose.yml`).

### Scenario 1 — Ollama already running on your host (most common)

If Ollama is running on your machine (`localhost:11434`), point the proxy at the
host from inside the container:

```bash
# .env
OLLAMA_UPSTREAM=http://host.docker.internal:11434   # Mac / Windows
# OLLAMA_UPSTREAM=http://172.17.0.1:11434           # Linux (docker bridge gateway)
```

```bash
curl http://localhost:8080/api/tags          # list available models, via the proxy
```

### Scenario 2 — Ollama on another machine

```bash
# .env
OLLAMA_UPSTREAM=http://192.168.1.50:11434
```

### Scenario 3 — let the compose stack run Ollama for you

`docker-compose.yml` ships a commented-out `ollama` service. Uncomment it (and the
`depends_on: ollama` block under `proxy`), keep the default
`OLLAMA_UPSTREAM=http://ollama:11434`, then:

```bash
docker compose up --build

# pull a model once into the bundled Ollama
docker compose exec ollama ollama pull llama3
```

For GPU acceleration, also uncomment the `deploy.resources` block in that service.

### Scenario 4 — running the proxy binary directly (no Docker)

```bash
go build -o ollama-proxy ./cmd/ollama-proxy-metrics/
./ollama-proxy \
  -listen   :8080 \
  -upstream http://127.0.0.1:11434 \
  -db       ./data/db.sqlite \
  -log      ./data/logs/proxy.log
```

## Pointing your Ollama clients at the proxy

Replace `:11434` with `:8080` everywhere:

| Client / tool          | Original                              | Through proxy                         |
|------------------------|---------------------------------------|---------------------------------------|
| curl                   | `http://localhost:11434/api/...`      | `http://localhost:8080/api/...`       |
| Open WebUI             | Server URL → `http://localhost:11434` | Server URL → `http://localhost:8080`  |
| LangChain / LlamaIndex | `base_url="http://localhost:11434"`   | `base_url="http://localhost:8080"`    |
| Ollama Python SDK      | `host="http://localhost:11434"`       | `host="http://localhost:8080"`        |
| Continue (VS Code ext) | `apiBase: http://localhost:11434`     | `apiBase: http://localhost:8080`      |
| OpenAI SDK (`/v1`)     | `base_url="http://localhost:11434/v1"`| `base_url="http://localhost:8080/v1"` |

## All options

Every option is a command-line flag with an environment-variable equivalent
(the flag wins when both are set). In Docker Compose, set the env vars in `.env`.

| Flag           | Env var           | Default                  | Description                                   |
|----------------|-------------------|--------------------------|-----------------------------------------------|
| `-listen`      | `LISTEN_ADDR`     | `:8080`                  | Listen address                                |
| `-upstream`    | `OLLAMA_UPSTREAM` | `http://127.0.0.1:11434` | Upstream URL(s); comma-separated for round-robin |
| `-db`          | `DB_PATH`         | `/data/db.sqlite`        | SQLite database path                          |
| `-log`         | `LOG_PATH`        | `/data/logs/proxy.log`   | JSON log file (empty = stdout only)           |
| `-static`      | `STATIC_DIR`      | `` (empty = info page)   | Serve a prebuilt frontend from Go             |
| `-pricing`     | `PRICING_PATH`    | `` (empty = no cost)     | JSON pricing table for cost estimation        |
| `-rate-limit`  | `RATE_LIMIT_RPM`  | `0`                      | Max requests per session per minute (0 = off) |
| `-admin-listen` | `ADMIN_LISTEN_ADDR` | `` (share `-listen`) | Separate address for `/admin/api`, `/metrics` and the static UI |
| `-admin-token` | `ADMIN_TOKEN`      | `` (no auth)           | Token for the admin API (Bearer header or dashboard sign-in); ≥16 chars |
| `-admin-session-ttl` | `ADMIN_SESSION_TTL` | `168h`         | How long a dashboard sign-in lasts |
| `-metrics-auth` | `METRICS_AUTH`    | `false`                  | Require the admin token on `/metrics` too |
| `-keys`        | `KEYS_PATH`       | `` (no keys)             | API keys file; reloaded on `SIGHUP` |
| `-trusted-proxies` | `TRUSTED_PROXIES` | `127.0.0.0/8,::1/128` | IPs/CIDRs whose `X-Forwarded-For`/`X-Real-IP` are believed |
| `-admin-cors-origins` | `ADMIN_CORS_ORIGINS` | `` (same-origin)  | Extra dashboard origins allowed to call `/admin/api` |
| `-log-max-mb`  | `LOG_MAX_MB`      | `50`                     | Rotate the log past this size (0 = no rotation) |
| `-log-backups` | `LOG_MAX_BACKUPS` | `5`                      | Rotated log files to retain                   |
| `-max-body-mb` | `MAX_BODY_MB`     | `32`                     | Reject request bodies larger than this (0 = no cap) |
| `-max-concurrent` | `MAX_CONCURRENT` | `0`                   | Requests forwarded at once (0 = no queueing)  |
| `-max-queue`   | `MAX_QUEUE`       | `0`                      | Requests allowed to wait for a slot (0 = unbounded) |
| `-cache-ttl`   | `CACHE_TTL`       | `0` (off)                | Cache identical non-streaming responses this long |
| `-cache-max-mb`| `CACHE_MAX_MB`    | `64`                     | Memory budget for the response cache          |
| `-budget-tokens` | `BUDGET_TOKENS_PER_DAY` | `0`            | Per-session daily token ceiling (0 = off)     |
| `-budget-cost` | `BUDGET_COST_PER_DAY` | `0`                  | Per-session daily cost ceiling (0 = off)      |
| `-normalize-models` | `NORMALIZE_MODELS` | `true`            | Record `llama3` as `llama3:latest`            |
| `-model-aliases` | `MODEL_ALIASES` | `` (empty)              | `alias=target,…` folding model names together |
| `-normalize-backfill` | `NORMALIZE_BACKFILL` | `false`     | Rewrite existing rows to normalized names at startup |
| `-inject-usage` | `INJECT_USAGE`   | `true`                   | Ask OpenAI-compatible streams to report usage |
| `-estimate-tokens` | `ESTIMATE_TOKENS` | `false`             | Estimate tokens from text when none are reported |
| `-retry-5xx`   | `RETRY_5XX`       | `true`                   | Retry a 5xx response on the next upstream     |
| `-upstream-idle-timeout` | `UPSTREAM_IDLE_TIMEOUT` | `5m`       | Abort after this long without a byte from the upstream (0 = off) |
| `-upstream-timeout` | `UPSTREAM_TIMEOUT` | `0` (off)            | Hard cap on one upstream exchange             |
| `-upstream-poll` | `UPSTREAM_POLL` | `30s`                    | Model-inventory poll interval (0 = no routing) |
| `-circuit-failures` | `CIRCUIT_FAILURES` | `3`               | Consecutive failures before an upstream is skipped |
| `-circuit-cooldown` | `CIRCUIT_COOLDOWN` | `30s`             | How long a failing upstream is skipped        |
| `-shutdown-grace` | `SHUTDOWN_GRACE` | `30s`                  | Time in-flight requests get after `SIGTERM`   |

## Cost estimation

Point `-pricing` / `PRICING_PATH` at a JSON file of per-1,000-token rates and the
proxy stamps an estimated `cost` on every request, surfaced in the dashboard
(cost cards/columns), the `/admin/api/*` aggregates, and the
`ollama_proxy_cost_total{model}` metric. Local Ollama is free, so this is mainly
for "what would this traffic have cost on a hosted API" comparisons and chargeback.

```jsonc
// pricing.json — see pricing.example.json
{
  "currency": "USD",
  "default": { "prompt_per_1k": 0, "completion_per_1k": 0 },
  "models": {
    "gpt-4o": { "prompt_per_1k": 2.5, "completion_per_1k": 10 }
  }
}
```

Cost is computed once, at request time, and stored on the row — so historical
rows keep the price that was in effect when they ran. Rows recorded before a
pricing table was configured have `cost = 0`.

## Multiple upstreams (model-aware routing)

Set `OLLAMA_UPSTREAM` to a comma-separated list to spread traffic across several
Ollama backends:

```bash
OLLAMA_UPSTREAM="http://gpu-1:11434,http://gpu-2:11434,http://gpu-3:11434"
```

The proxy polls each backend's `/api/tags` every `UPSTREAM_POLL` and routes each
request to a backend that **actually has the requested model** — plain
round-robin would send a share of `qwen3:8b` traffic to a node that never pulled
it and collect 404s. Ordering is a preference, not a restriction: every upstream
stays in the candidate list, so a stale inventory degrades to round-robin rather
than failing the request.

On top of that:

- **Transport errors** fail over to the next candidate (as before).
- **5xx responses** are retried on the next candidate (`RETRY_5XX=false` to opt out).
- **404s** are retried when the inventory says another node serves that model.
- **Stalled upstreams** time out. `UPSTREAM_IDLE_TIMEOUT` (default `5m`) aborts an
  exchange after that long without a single byte; it resets on every chunk, so slow
  but live streams are never cut. For streaming requests it also bounds the wait
  for the first byte (model load + prompt processing). A non-stream generation
  sends nothing until it finishes, so only `UPSTREAM_TIMEOUT` (a hard end-to-end
  cap, off by default) bounds that wait — set it if you use `stream:false` and
  want a ceiling. A timeout before any byte fails over to the next upstream, or
  answers `504`; one mid-stream ends the stream and records the error.
  `/api/pull`, `/api/create` and the other model-management endpoints are exempt.
  This also frees the request's `MAX_CONCURRENT` slot, which a stalled upstream
  used to hold forever.
- **Repeated failures** open a circuit: after `CIRCUIT_FAILURES` consecutive
  failures an upstream is skipped for `CIRCUIT_COOLDOWN`, then tried again.

Health and traffic per backend are exported as `ollama_proxy_upstream_up{upstream}`
and `ollama_proxy_upstream_requests_total{upstream,status}`.

## Concurrency limiting

Ollama serializes generation internally, so parallel clients do not go faster —
they thrash VRAM and inflate everyone's latency. `MAX_CONCURRENT` caps how many
requests are forwarded at once and queues the rest; `MAX_QUEUE` bounds that queue
so an overloaded proxy answers `503` with `Retry-After` instead of piling up
goroutines:

```bash
MAX_CONCURRENT=2 MAX_QUEUE=32
```

Queue behaviour is visible as `ollama_proxy_queue_wait_seconds`,
`ollama_proxy_queue_rejected_total`, and `ollama_proxy_inflight_requests`.

## Response cache

`CACHE_TTL` turns on an in-memory LRU cache for **non-streaming** requests, keyed
on the endpoint, method, query string, `Authorization`/`Cookie` headers and exact
request body (so callers with different credentials never share an entry):

```bash
CACHE_TTL=10m CACHE_MAX_MB=128
```

Only successful JSON responses are stored, never errors or streams. A hit is
answered without touching the upstream, carries `X-Proxy-Cache: hit` (misses get
`miss`), is flagged `cached` in the dashboard and the DB, and — because it burned
no GPU time — is charged to neither the cost counter nor the session's budget.
The tokens it saved land in `ollama_proxy_cache_saved_tokens_total`.

## Daily budgets

Rate limiting caps how *often* a session calls; a budget caps how *much* it
spends. Both ceilings are per session, over a UTC calendar day:

```bash
BUDGET_TOKENS_PER_DAY=200000 BUDGET_COST_PER_DAY=5.00
```

An exhausted session gets `429` with `Retry-After` set to the seconds remaining
until midnight UTC, and `ollama_proxy_budget_denied_total{reason}` increments.
Usage is held in memory but **seeded from SQLite at startup**, so a restart
resumes the day rather than handing out a fresh allowance — inspect it at
`/admin/api/budgets`.

Because a request's usage is only known once it finishes, the request that
crosses the line is allowed and the next one is refused.

## Model name normalization

Ollama treats `llama3` and `llama3:latest` as the same model, but clients send
both — splitting every aggregate and cost total in two. The proxy records the
normalized name (`NORMALIZE_MODELS=true`, the default), and `MODEL_ALIASES` folds
further names together:

```bash
MODEL_ALIASES="fast=qwen2.5:0.5b,big=llama3:70b"
```

Aliases affect **recording and routing only** — the request body is forwarded
untouched. Pricing tables keep working either way: a rate written for `llama3`
still prices rows recorded as `llama3:latest`, while an explicit `llama3:70b`
entry wins on exact match.

Existing rows keep their old names. Start once with `NORMALIZE_BACKFILL=true` to
rewrite them so history merges with new traffic.

## Token estimation

Token counts normally come from the model's own eval stats. Some responses carry
none — an OpenAI-compatible stream whose client did not ask for usage, an error
mid-generation — and recording those as "0 tokens, $0" makes them look free.

Two settings address that:

- `INJECT_USAGE` (default **on**) sets `stream_options.include_usage` on
  OpenAI-compatible streaming requests, so the upstream reports real counts. An
  explicit client choice is never overridden.
- `ESTIMATE_TOKENS` (default off) falls back to a ~4-characters-per-token
  estimate from the captured text. Estimated rows are flagged `tokens_estimated`,
  shown with a `≈` in the dashboard, and counted in
  `ollama_proxy_estimated_tokens_total` rather than the exact token counters.

## Request size limit

`MAX_BODY_MB` (default 32) caps the request body the proxy will buffer — bodies
must be buffered so they can be parsed and replayed on failover, so without a cap
one oversized POST can exhaust memory. Over-limit requests get `413` and are
recorded as errors. Set `0` to disable the cap.

## Graceful shutdown

On `SIGTERM`/`SIGINT` the proxy stops accepting connections and gives in-flight
requests up to `SHUTDOWN_GRACE` (default 30s) to finish — long generations and
open streams complete instead of being cut off — then closes the database and
flushes the log file.

## API keys

Point `KEYS_PATH` at a JSON file (see [`keys.example.json`](../keys.example.json)) to
issue keys. Clients send one as `Authorization: Bearer <key>` (what OpenAI SDKs
already do with `api_key=`) or `X-API-Key: <key>`.

```json
{
  "require_key": true,
  "keys": [
    {"name": "alice", "key_sha256": "<sha256 hex>", "rpm": 60,
     "tokens_per_day": 200000, "cost_per_day": 1.5, "models": ["llama3", "qwen3*"]},
    {"name": "ops", "key": "<at least 16 chars>", "manage": true}
  ]
}
```

| Field            | Meaning |
|------------------|---------|
| `name`           | Who the key belongs to; recorded as `api_key` on every request (never the secret) |
| `key` / `key_sha256` | The secret, in plaintext or as its SHA-256 hex (`printf %s "$KEY" \| sha256sum`) |
| `rpm`            | Requests per minute for this key (0 = unlimited) |
| `tokens_per_day`, `cost_per_day` | Daily (UTC) ceilings; seeded from SQLite on restart |
| `models`         | Allowlist; exact names (`llama3` also matches `llama3:latest`) or `prefix*` |
| `manage`         | May call `/api/pull`, `/api/push`, `/api/create`, `/api/copy`, `/api/delete`, `/api/blobs/*` |
| `disabled`       | Refuse the key (403) without deleting it |

- **`require_key: true`** refuses anonymous requests and unknown keys with `401`.
  With `false`, keys are optional: an unknown credential is treated as anonymous
  and forwarded untouched (many clients send a placeholder like `ollama`).
- A recognised key is **stripped** before the request goes upstream.
- Once a keys file is loaded, the **model-management endpoints need a `manage`
  key** — anonymous callers and ordinary keys get `403`.
- Requests without `X-Session-ID` are grouped under `key:<name>` instead of the IP.
- Key limits apply **on top of** the global per-session `RATE_LIMIT_RPM` and budgets.
- Edit the file and send `SIGHUP` (`docker compose kill -s HUP proxy`) to reload
  without dropping streams; an invalid file is rejected and the old keys stay.
- Refusals count in `ollama_proxy_key_denied_total{reason}`; the dashboard's
  **Keys** tab shows each key's limits and today's usage, and filters requests by key.

## Admin authentication

Set `ADMIN_TOKEN` (16+ characters) to protect `/admin/api/*`:

```bash
curl -H "Authorization: Bearer $ADMIN_TOKEN" http://localhost:9091/admin/api/summary
```

The dashboard shows a sign-in form and swaps the token for an HttpOnly,
`SameSite=Strict` session cookie (lifetime `ADMIN_SESSION_TTL`, default 7 days);
rotating the token signs every browser out. `/metrics` stays open for Prometheus
unless `METRICS_AUTH=true` (then configure the scrape job's `authorization`).

### Separate admin listener

`ADMIN_LISTEN_ADDR` moves `/admin/api/*`, `/metrics` and the static UI onto their own
listener, so the proxy port can be exposed while the admin side stays on localhost or
an internal network. The compose stack does this by default: the proxy publishes only
`:8080`, and nginx (dashboard, `:3000`) and Prometheus reach the admin side on the
internal `proxy:9091`. `/healthz` and `/readyz` answer on both.

## Rate limiting

Set `-rate-limit` / `RATE_LIMIT_RPM` to cap requests **per session** per minute
(session = `X-Session-ID` header, else client IP). Over-limit requests get
`429 Too Many Requests` with a `Retry-After` header and are still recorded (with
an error), and the `ollama_proxy_rate_limited_total` counter increments. `0`
(default) disables limiting. For a ceiling on *volume* rather than frequency, see
[Daily budgets](#daily-budgets).

## Monitoring with Prometheus + Grafana

Both are opt-in via the `monitoring` compose profile:

```bash
docker compose --profile monitoring up --build
```

- **Prometheus** → http://localhost:9090 (scrapes the proxy's `/metrics`)
- **Grafana** → http://localhost:3001 (anonymous admin; password `admin`)

Grafana is pre-provisioned: the Prometheus datasource and the **Ollama Proxy**
dashboard (`grafana/dashboards/ollama-proxy.json`) load automatically — request
rate, p95 latency, p95 TTFT, token throughput, cost rate, and totals.

## Usage examples (curl)

### Generate (non-streaming)

```bash
curl -s http://localhost:8080/api/generate \
  -H "Content-Type: application/json" \
  -d '{
    "model":  "llama3",
    "prompt": "Why is the sky blue?",
    "stream": false
  }' | jq '{response, eval_count, prompt_eval_count}'
```

### Generate (streaming)

```bash
curl -N http://localhost:8080/api/generate \
  -H "Content-Type: application/json" \
  -d '{
    "model":  "llama3",
    "prompt": "Count from 1 to 5.",
    "stream": true
  }'
```

Each line is a JSON object; the last one has `"done": true` and contains token counts.

### Chat (non-streaming)

```bash
curl -s http://localhost:8080/api/chat \
  -H "Content-Type: application/json" \
  -d '{
    "model": "llama3",
    "messages": [
      {"role": "system",    "content": "You are a helpful assistant."},
      {"role": "user",      "content": "What is 2 + 2?"}
    ],
    "stream": false
  }' | jq '.message.content'
```

### Chat (streaming)

```bash
curl -N http://localhost:8080/api/chat \
  -H "Content-Type: application/json" \
  -d '{
    "model": "llama3",
    "messages": [{"role": "user", "content": "Tell me a joke."}],
    "stream": true
  }'
```

### With a session ID (enables per-session analytics in the dashboard)

```bash
curl -s http://localhost:8080/api/chat \
  -H "Content-Type: application/json" \
  -H "X-Session-ID: alice" \
  -d '{
    "model":   "llama3",
    "messages": [{"role": "user", "content": "Hello!"}],
    "stream":  false
  }'
```

### Embeddings

```bash
curl -s http://localhost:8080/api/embed \
  -H "Content-Type: application/json" \
  -d '{
    "model": "nomic-embed-text",
    "input": "The quick brown fox"
  }' | jq '{model, .embeddings | length}'
```

### List available models

```bash
curl -s http://localhost:8080/api/tags | jq '[.models[].name]'
```

### OpenAI-compatible API (`/v1/*`)

The proxy also forwards and parses Ollama's OpenAI-compatible endpoints, so any
OpenAI client works by pointing its base URL at `http://localhost:8080/v1`.
Token counts are read from the response `usage` object.

```bash
# OpenAI chat completions (non-streaming)
curl -s http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "X-Session-ID: alice" \
  -d '{
    "model": "llama3",
    "messages": [{"role": "user", "content": "What is 2 + 2?"}]
  }' | jq '.choices[0].message.content'

# Streaming: add "stream": true (SSE). For token counts on streamed
# responses, ask the upstream to include usage:
#   "stream": true, "stream_options": {"include_usage": true}
```

### Check proxy is up

```bash
curl http://localhost:8080/healthz   # liveness (always 200 if running)
curl http://localhost:8080/readyz    # readiness (200 if an upstream answers)
```

## Session tracking

| Source              | How to set                              | Recommended for         |
|---------------------|-----------------------------------------|-------------------------|
| `X-Session-ID` header | Pass in every request, any string     | Apps with named users   |
| Fallback            | Client IP address                       | CLI / ad-hoc usage      |
