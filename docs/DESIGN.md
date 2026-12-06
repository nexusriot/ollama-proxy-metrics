# Design — Ollama Proxy + Metrics

This document explains *how* and *why* the system is built the way it is. For
usage see the [README](../README.md); for configuration see
[CONFIGURING.md](CONFIGURING.md).

---

## 1. Purpose & scope

Ollama exposes an HTTP API but keeps **no durable history** of who called it,
how many tokens were spent, or how long requests took. This project sits
**transparently in front of Ollama** as a reverse proxy and turns every request
into three things:

1. a **Prometheus** time series (for dashboards/alerting),
2. a **structured JSON log line** (for `grep`/`jq`/log shippers),
3. a **row in SQLite** (for ad-hoc queries and the bundled dashboard).

The proxy must be **invisible to clients**: a request to `:8080/api/generate`
behaves exactly like a request to Ollama's `:11434/api/generate`, including
streaming semantics, headers, and status codes.

### Goals

- Zero client changes beyond swapping the base URL (`:11434` → `:8080`).
- Faithful pass-through of streaming responses (forward each chunk immediately).
- Accurate token accounting sourced from Ollama's own `eval_count` /
  `prompt_eval_count`, not a re-tokenizer.
- Single static binary, no CGO, trivial to containerize.
- Useful out of the box: a dashboard with no extra wiring.

### Non-goals

- **Not** an auth gateway (see §12).
- **Not** a long-term metrics store — Prometheus/Grafana own retention.
- **Not** a tokenizer. Counts come from the model; the optional estimator (§3) is
  a labelled fallback, never presented as exact.

Two former non-goals have since been taken on deliberately: the proxy now
**routes across several upstreams** by model and health, and it **enforces
quotas** (per-minute rate limits and daily token/cost budgets). Both live in
front of the upstream because that is the only place that sees every client.

---

## 2. System architecture

```
                        ┌──────────────────────────── ollama-proxy (Go, :8080) ───────────────────────────┐
                        │                                                                                  │
  client ──/api/*────▶  │  proxy.Handler ──▶ http.Client ──▶ upstream Ollama (OLLAMA_UPSTREAM)             │
                        │       │                                                                          │
                        │       ├──▶ Prometheus registry  ──────────────▶  GET /metrics                   │
                        │       ├──▶ slog JSON handler     ──────────────▶  stdout + LOG_PATH              │
                        │       └──▶ db.Store (SQLite/WAL) ──────────────▶  GET/POST /admin/api/*          │
                        │                                                          ▲                       │
                        └──────────────────────────────────────────────────────── │ ──────────────────────┘
                                                                                   │
                                          frontend (nginx, :3000) ── proxies /admin/api ─┘
```

One binary, a handful of small single-responsibility packages:

| Package            | Responsibility                                                        |
|--------------------|-----------------------------------------------------------------------|
| `cmd/…/main.go`    | Flag/env parsing, logger, DB open, pricing load, subsystem construction, mux wiring, listener + graceful `serve`, `/healthz` + `/readyz`. |
| `internal/proxy`   | The reverse-proxy `http.Handler` for `/api/*` and `/v1/*`; Prometheus metrics; request/response parsing (native + OpenAI); token/TTFT extraction; routing + retry; cache/gate/budget integration; cost stamping; event publish. |
| `internal/db`      | SQLite schema, migrations, insert, and all read queries (summary/daily/sessions/requests/model-stats/export/cleanup). |
| `internal/api`     | Read/admin REST handlers over `db.Store`, CORS, JSON encoding, CSV/JSON export, SSE stream. |
| `internal/pricing` | Per-model `$/1K-token` table + `Cost()` calculation; loaded from JSON. |
| `internal/events`  | In-process fan-out broker backing the live (SSE) tail; non-blocking, drop-on-slow. |
| `internal/ratelimit` | Per-session fixed-window request limiter (dependency-free). |
| `internal/logging` | Size-based rotating log writer (dependency-free).                     |
| `internal/upstream` | Upstream pool: model-inventory polling, per-request candidate ordering, circuit breaker. |
| `internal/gate`    | Concurrency semaphore with a bounded wait queue.                      |
| `internal/cache`   | TTL + size-bounded LRU for non-streaming responses.                   |
| `internal/budget`  | Per-session daily token/cost accounting, seeded from SQLite.          |
| `internal/modelname` | Model-name normalization and alias folding.                         |
| `internal/tokens`  | Rough token estimate used when the upstream reports none.             |

The HTTP surface is a single `http.ServeMux`:

| Prefix              | Handler                | Purpose                          |
|---------------------|------------------------|----------------------------------|
| `/api/`             | `proxy.Handler`        | Transparent Ollama native proxy  |
| `/v1/`              | `proxy.Handler`        | Transparent OpenAI-compatible proxy |
| `/metrics`          | `promhttp`             | Prometheus scrape endpoint       |
| `/healthz` `/readyz`| `main`                 | Liveness / readiness (readiness pings upstream) |
| `/admin/api/`       | `api.Handler`          | Dashboard REST API (+ `/export`, `/stream` SSE) |
| `/`                 | `FileServer` or info   | Static frontend (if `STATIC_DIR`) or a plain info page |

### Deployment topology

The default `docker-compose.yml` runs **two** services — `proxy` and `frontend`
(nginx) — and treats Ollama as **external**. A commented-out `ollama` service and
an opt-in `prometheus` service (`--profile monitoring`) are also provided. The
frontend container serves the compiled React bundle and reverse-proxies
`/admin/api` and `/metrics` to the backend, so the browser only talks to `:3000`.

#### Ports at a glance

| Port  | Service    | Exposed by       | What it serves                                     |
|-------|------------|------------------|----------------------------------------------------|
| 8080  | proxy      | host ↔ container | Reverse proxy (`/api/*`, `/v1/*`), `/healthz`, `/readyz` |
| 9091  | proxy      | compose network only | Admin listener (`ADMIN_LISTEN_ADDR`): REST API (`/admin/api/*`), `/metrics` — reached through the dashboard's nginx and by Prometheus, not published to the host |
| 3000  | frontend   | host ↔ container | React metrics dashboard (nginx)                    |
| 11434 | ollama     | host ↔ container | Ollama HTTP API — **external by default**; bundled service is commented out in `docker-compose.yml` (opt-in) |
| 9090  | prometheus | host ↔ container | Prometheus UI — opt-in (`--profile monitoring`)    |
| 3001  | grafana    | host ↔ container | Grafana w/ pre-provisioned dashboard — opt-in (`--profile monitoring`) |

> **Rule of thumb:** point all your Ollama clients at **`:8080`** instead of `:11434`.
> The proxy is 100% transparent — every request is forwarded unchanged.

---

## 3. Request lifecycle (the core of `proxy.go`)

Every `/api/*` and `/v1/*` request flows through `Handler.ServeHTTP`:

1. **Identity & timing.** Generate a random 128-bit hex `request_id`, capture
   `start`, derive `session_id` (§7) and `client_ip`.
2. **Rate limit (optional).** If enabled, `ratelimit.Limiter.Allow(session_id)`
   gates the request; over-limit requests get `429` + `Retry-After`, are recorded
   as errors, and bump `ollama_proxy_rate_limited_total`.
2a. **Budget (optional).** `budget.Tracker.Check(session_id)` compares the
   session's day-to-date tokens and cost against the configured ceilings. This
   runs *before* the body is read: an exhausted session should not get to spend
   memory either. Refusals are `429` with `Retry-After` set to the seconds left
   until midnight UTC.
3. **Buffer the request body**, wrapped in `http.MaxBytesReader` when
   `MAX_BODY_MB` is set, so it can be (a) JSON-parsed for `model`/`prompt`/`stream`
   and (b) replayed to the upstream (and to a second upstream on failover). The
   cap is what actually bounds per-request memory — buffering is unavoidable, so
   the size limit is the only defence against one oversized POST. Over-limit
   bodies get `413`.
3a. **Resolve the model name.** `modelname.Normalize` applies the alias map and
   the implicit `:latest` tag, so one model is one series. The *forwarded* body is
   never rewritten — aliases group statistics, they do not redirect requests.
4. **Best-effort parse** into a minimal `requestPayload` (`model`, `stream`,
   `prompt`, `messages`, `input`) — shapes that overlap between native and OpenAI.
   Parse failure is ignored; the request is still proxied.
5. **Determine `stream`** (`determineStream`): native generate/chat **default to
   `true`**; OpenAI (`/v1/*`) **defaults to `false`** (matching the OpenAI API);
   embeddings never stream; any non-`POST` (e.g. `GET /api/tags`, `GET /v1/models`)
   is non-stream.
5a. **Cache lookup** (non-streaming POSTs only, when `CACHE_TTL` is set), keyed
   on endpoint + method + query + `Authorization`/`Cookie` + exact body, so one
   caller's answer is never replayed to another. A hit is replayed straight to the client
   with `X-Proxy-Cache: hit` and recorded with `cached=1`. The lookup happens
   *before* the concurrency gate on purpose: a hit costs no upstream work, so it
   has no business queueing behind requests that do.
5b. **Concurrency gate** (POSTs only, when `MAX_CONCURRENT` is set). Waiting time
   is observed into `ollama_proxy_queue_wait_seconds`; a full queue answers `503`
   + `Retry-After`; a client that disconnects while queued is recorded as `499`
   with nothing written.
5c. **Usage injection.** For OpenAI-compatible *streaming* requests,
   `stream_options.include_usage` is set unless the client chose explicitly —
   without it the upstream omits `usage` and the whole `/v1` streaming surface
   records zero tokens.
6. **Forward with routing and retry** (`forward`): `upstream.Pool.Pick(model)`
   returns *every* upstream, ordered — those known to serve the model first, then
   unknown inventories, then the rest, with an open circuit sinking one to the
   bottom. Candidates are tried in order on a transport error, on a 5xx (when
   `RETRY_5XX`), and on a 404 when the inventory says another node serves that
   model. Because the response headers are not written until `forward` returns, a
   retry is invisible to the client. The shared `http.Client` has **`Timeout: 0`**
   (a fixed timeout would kill long generations / open streams); instead each
   attempt runs under the proxy's own limits (`timeout.go`):
   - **Idle** (`UPSTREAM_IDLE_TIMEOUT`, default 5m) — the longest silence between
     bytes. It resets on every read, so a slow but live stream is never cut. For
     streaming requests it also covers the wait for headers; a non-stream
     generation legitimately sends nothing until it is done, so there it starts
     once headers arrive.
   - **Total** (`UPSTREAM_TIMEOUT`, default off) — a hard cap on the exchange; the
     only bound on a non-stream generation.

   A timeout before headers is an upstream failure (circuit breaker, failover to
   the next candidate, `504` if none is left). One mid-body ends the relay; the
   client already has a `200`, so the row keeps that status and records the
   timeout as its error. Model-management endpoints are exempt from both.
   Without these limits a stalled upstream held its concurrency slot forever.
7. **Relay the response**, in one of two modes, format-aware (native vs OpenAI):

   - **Non-streaming** — read the whole body; for native, parse the single JSON
     object (with an NDJSON fallback for Ollama versions that stream even when
     `stream:false`); for OpenAI, read `choices[].message` + the `usage` object.
   - **Streaming** — scan line-by-line with a **1 MB max line buffer**, write each
     line (+`\n`) and `Flush()` immediately. The same loop preserves both NDJSON
     and SSE framing (blank lines between `data:` events round-trip intact). It
     accumulates response text, records **time-to-first-token** on the first
     non-empty chunk, and reads token counts from the final chunk (`done:true`
     for native; the `usage` object for OpenAI, when present).

8. **Record once.** Fill in estimated token counts if the upstream reported none
   and `ESTIMATE_TOKENS` is on, compute `cost` from the pricing table, increment
   Prometheus counters, build a `db.RequestRecord`, and call `persistAndLog` —
   one SQLite insert, one JSON log line, one budget charge, and one publish to
   live (SSE) subscribers.

Early failures (body read error, all upstreams unreachable, rate limit) short-circuit
through `recordError`, which still persists a row, logs, and publishes — so failed
requests are counted, not silently dropped.

### Token extraction

Tokens are **authoritative from Ollama**, taken from the final chunk's
`prompt_eval_count` (→ prompt/input tokens) and `eval_count` (→ completion
tokens). `total = prompt + completion`. If a `done` response carries neither
count, a warning is logged and the row stores `0` — unless `ESTIMATE_TOKENS` is
on, in which case `tokens.Estimate` fills in a ~4-chars-per-token guess from the
captured text and the row is flagged `tokens_estimated`. The flag is the whole
point: an estimate that cannot be told apart from a measurement is worse than no
estimate, so estimated counts are also kept out of `prompt_tokens_total` /
`completion_tokens_total` and reported under
`ollama_proxy_estimated_tokens_total` instead. This is why embeddings needed
a dedicated fix (they report `prompt_eval_count` only) and why the NDJSON
fallback exists.

### Text extraction

- **Prompt** — `prompt` for generate; the **last `user` message** for chat; the
  `input` (string or `[]string`, joined) for embeddings.
- **Response** — `response` for generate, `message.content` for chat,
  concatenated across all streamed chunks.

---

## 4. Data model

A single denormalized `requests` table (see [§14 → SQLite schema](#sqlite-schema)).
Design choices:

- **One row per request**, written *after* the response finishes. There is no
  separate sessions/models table — sessions and model lists are derived at read
  time via `GROUP BY` / `DISTINCT`. For the expected scale (one host, human-driven
  traffic) this is simpler and fast enough with the right indexes.
- **`timestamp` stored as RFC3339Nano UTC text.** Lexical order == chronological
  order, so `ORDER BY timestamp` and `substr(timestamp,1,10)` day-bucketing work
  without date functions. Day grouping is indexed via an expression index.
- **Token/byte columns are `BIGINT`** to never overflow on cumulative reporting.
- **Migrations are additive & idempotent**: `CREATE TABLE IF NOT EXISTS` plus
  best-effort `ALTER TABLE … ADD COLUMN` (duplicate-column errors ignored). This
  is how `ttft_ms`, `cost`, `prompt_text`, and `response_text` were added without
  a migration tool.
- **`tokens_estimated` and `cached` are stored per row**, so every aggregate can
  be read two ways: as what clients consumed, or as what the GPU actually did.
  A cache hit records the tokens and cost the client would have paid (its row
  reads like any other) but is charged to neither `cost_total` nor the session
  budget, because nothing was generated.
- **Cost is stored on the row, computed once at write time** (a `cost REAL`
  column) rather than derived at read time. This keeps every aggregate a trivial
  `SUM(cost)` — no need to join a pricing table or group by model inside each
  query — and makes historical rows reflect the price in effect when they ran.
  The trade-off (accepted): re-pricing is not retroactive, and rows recorded
  before pricing was configured stay at 0. Similarly `ttft_ms` is precomputed so
  throughput aggregates need no per-row arithmetic in SQL.

### Read queries (`internal/db`)

| Method           | Backs endpoint      | Shape                                             |
|------------------|---------------------|---------------------------------------------------|
| `GetSummary`     | `/summary`          | All-time totals incl. `SUM(cost)`, avg duration, distinct sessions/models, error count. |
| `DailyStats`     | `/daily?days=N`     | Per-day sums (incl. cost) via `substr(timestamp,1,10)`, windowed by `datetime('now', -N days)`. |
| `SessionStats`   | `/sessions?limit`   | Per-`session_id` aggregates (incl. cost) ordered by last activity. |
| `ModelStats`     | `/model-stats`      | Per-`model` aggregates: tokens, avg duration, avg TTFT (non-zero), throughput, cost, errors. Excludes `''`/`unknown`. |
| `ListRequests`   | `/requests`         | Paginated rows + total count; optional `model`/`session` filters (parameterized). |
| `ExportRequests` | `/export`           | Same filters, no pagination, capped at 100k rows. |
| `Models`         | `/models`           | `DISTINCT model`.                                 |
| `StatusCounts`   | `/status-counts`    | Status-code distribution for the current filters, commonest first. |
| `UsageSince`     | — (startup)         | Per-session tokens/cost since a timestamp; seeds the budget tracker. |
| `RenameModel`    | — (startup)         | Rewrites one model name; backs the normalization backfill. |
| `DeleteAll`      | `/cleanup` (POST)   | `DELETE FROM requests` + `VACUUM`.                |

All user-supplied filters are passed as **bound parameters**, never string-concatenated.
Read/insert share a `selectColumns` constant + `scanRow`/`filterClause` helpers so
the column list lives in one place.

---

## 5. Observability: three sinks, one write

`persistAndLog` is the single fan-out point. Each sink answers a different question:

| Sink           | Best for                          | Retention owner       | Granularity        |
|----------------|-----------------------------------|-----------------------|--------------------|
| **Prometheus** | "rate / p95 / error% over time"   | Prometheus TSDB       | Aggregated series  |
| **JSON log**   | "stream/ship/grep individual events" | Your log pipeline  | Per request        |
| **SQLite**     | "browse & filter exact requests, incl. prompt/response text" | The DB file | Per request (full) |

### Metric cardinality

Labels are deliberately bounded:

```
ollama_proxy_requests_total{endpoint,model,status,stream}
ollama_proxy_request_duration_seconds{endpoint,model,stream}        # DefBuckets histogram
ollama_proxy_time_to_first_token_seconds{endpoint,model}            # histogram, streaming only
ollama_proxy_request_bytes_in_total / _out_total{endpoint,model,stream}
ollama_proxy_prompt_tokens_total / completion_tokens_total{endpoint,model}
ollama_proxy_cost_total{model}                                      # only when priced > 0
ollama_proxy_rate_limited_total                                     # no labels
ollama_proxy_estimated_tokens_total{endpoint,model,kind}
ollama_proxy_budget_denied_total{reason}
ollama_proxy_inflight_requests
ollama_proxy_queue_wait_seconds / ollama_proxy_queue_rejected_total
ollama_proxy_cache_hits_total / _misses_total / _saved_tokens_total{endpoint,model}
ollama_proxy_cache_entries / ollama_proxy_cache_bytes                # gauge funcs
ollama_proxy_upstream_up{upstream}
ollama_proxy_upstream_requests_total{upstream,status}
ollama_proxy_upstream_retries_total{reason}
```

The `upstream` label is bounded by the configured backend list, and `reason` /
`kind` by small enums, so cardinality stays flat.

`endpoint`, `model`, `status`, and `stream` are all low-cardinality. Crucially,
**`session_id` and `client_ip` are never used as labels** — they are unbounded
and would explode Prometheus. Per-session analysis lives in SQLite instead.
`cost_total` is incremented only when a pricing table yields a positive cost, so
a no-pricing deployment exports no `model`-labelled cost series.

The registry is a **fresh `prometheus.NewRegistry()`** (not the global default),
so the only series exported are the proxy's own — no Go runtime/process collectors
unless explicitly added. This keeps `/metrics` clean and makes tests hermetic.

---

## 6. Session identification

`extractSessionID` resolves, in order:

1. `X-Session-ID` request header (caller-supplied; any string), else
   `key:<name>` when the request carries a recognised API key, else
2. the **client IP**: `RemoteAddr` (port stripped), unless that peer is in
   `TRUSTED_PROXIES` — then the right-most `X-Forwarded-For` hop that is not
   itself trusted, else `X-Real-IP`.

This gives named-app users stable grouping while still bucketing anonymous CLI
traffic by origin. Forwarded headers are only believed from trusted proxies
because the IP doubles as the rate-limit/budget key: from anyone else a client
could pick its own address. Behind a reverse proxy, add its address to
`TRUSTED_PROXIES` (the default trusts loopback only).

---

## 7. Frontend architecture

Vite + React + TypeScript + Recharts, no router and no state library:

- `api.ts` — a tiny typed `fetch` client; types mirror the Go JSON structs 1:1,
  plus `exportUrl()`/`streamUrl()` helpers and a `pricing()`/`modelStats()` call.
- `format.ts` — shared `fmtCost` (Intl currency), `fmtMs`, `fmtNum`.
- `App.tsx` — owns all state and data-loading; four tabs (`overview`, `requests`,
  `models`, `sessions`) plus header **Refresh** / **Clear stats**. It also fetches
  the pricing table once (for the currency symbol) and owns the live-tail state.
- `components/` — presentational: `SummaryCards`, `DailyChart` (toggle
  tokens/requests/duration/**cost** × 7/14/30/90-day window), `RequestsTable`
  (paginated; filter by model/session/**free-text search**/**date range**/**errors
  only**/**status chip**;
  expandable rows with prompt/response + **copy** buttons + TTFT/throughput/cost;
  **Live** and **CSV** controls), `ModelsTable` (per-model table + throughput bar
  chart), `SessionsTable` (click-through pre-filters the Requests tab).

Data flow is **pull, on demand**: load on mount, re-fetch when
filters/search/dates/status/page/window change (each filter change resets to page 1),
and a manual refresh button — *except* the live tail, which is **push**: toggling
**Live** opens an `EventSource` to `/admin/api/stream` and prepends rows as they
arrive (capped at 200, pagination suspended, still honoring the model/session/search
filters client-side). The stream is gated on the Requests tab, so switching tabs
pauses it and returning re-opens it. Search maps to the `q` param (case-insensitive
substring over endpoint/model/session/prompt/response, LIKE-wildcards escaped) and
the date pickers convert local time to UTC RFC3339 `since`/`until` bounds; both the
requests list and CSV/JSON export share the same filter set. A 25s SSE heartbeat
(`: ping`) keeps idle live connections alive through intermediaries.

**Two ways to serve it:** in production the nginx image serves the static build
and proxies `/admin/api`; in dev, `vite` proxies `/admin/api` → `:8080`. The Go
binary can also serve a prebuilt bundle directly via `-static`/`STATIC_DIR`.

### Dashboard features

Open **http://localhost:3000** after `docker compose up`.

The header has a **↻ Refresh** button (re-fetches all tabs) and a **🗑 Clear stats**
button that wipes every recorded request (calls `POST /admin/api/cleanup` after a
confirmation prompt).

#### Overview tab

- Summary cards: total requests, prompt/completion/total tokens, **estimated cost**,
  avg latency, unique sessions, error count
- Daily bar chart: toggle between token usage, request counts, avg duration, **cost**;
  configurable time window (7/14/30/90 days)
- Top sessions quick-view

#### Requests tab

- Paginated table of every request, newest first, with a **cost** column
- Filter by model, session ID, **free-text search** (prompt/response/endpoint),
  and a **date range**; **✕ clear** resets all filters
- **⚠ Errors only** narrows the table to failures — anything with an error
  message or a 4xx/5xx status — and the **status chips** under the filters show
  the full status-code distribution, each one clickable to isolate that code.
  The chips keep counting the codes you filtered out, so you can always see what
  you excluded
- Rows served from the response cache carry a **cache** pill; token counts the
  proxy estimated rather than read from the model are prefixed with **≈**
- **⤓ CSV** button exports the current (filtered) view; **● Live** streams new
  requests in real time via SSE (auto-pauses when you leave the tab). The live
  tail honors the error and status filters too
- Click a row to expand: the captured **prompt** and **response** text (each with
  a **copy** button), plus request ID, client IP, method, **TTFT**,
  **throughput (tok/s)**, cost, session, user-agent, token provenance, cache
  status, and any error details

#### Models tab

- Per-model comparison: requests, prompt/completion/total tokens, avg duration,
  **avg TTFT**, **tokens/sec**, cost, and error count
- A horizontal bar chart ranks models by completion throughput

#### Sessions tab

- Per-session breakdown: request count, prompt/completion/total tokens, avg
  duration, **cost**, first/last seen
- Click a session row to jump to the Requests tab pre-filtered to that session

---

## 8. Key dependencies & why

| Dependency                  | Why this one                                                       |
|-----------------------------|-------------------------------------------------------------------|
| `modernc.org/sqlite`        | **Pure-Go, CGO-free** SQLite → `CGO_ENABLED=0` static binary, tiny Alpine image, trivial cross-compile. Trades some raw speed vs `mattn/go-sqlite3`, irrelevant at this scale. |
| `prometheus/client_golang`  | De-facto standard metrics library; first-class histogram/counter vecs. |
| `log/slog` (stdlib)         | Structured JSON logging without a third-party logger.             |
| Recharts                    | Declarative charts that fit React; no D3 hand-rolling.            |

SQLite runs in **WAL mode** (`PRAGMA journal_mode=WAL`) for better read/write
concurrency — readers (the dashboard API) don't block the writer (the proxy).

**No new external dependencies** were added for the Tier 2/3 work. Rate limiting,
log rotation, the SSE broker, and pricing are all small standard-library
implementations (`internal/ratelimit`, `internal/logging`, `internal/events`,
`internal/pricing`) rather than pulling in `x/time/rate`, `lumberjack`, etc. — it
keeps the offline `CGO_ENABLED=0` build trivial and the dependency surface tiny,
at the cost of fewer features (fixed-window not token-bucket; size-only rotation).

---

## 9. Concurrency & performance

- The proxy is naturally concurrent: Go's HTTP server runs each request in its
  own goroutine; a **single shared `http.Client`** pools upstream connections.
- **No request timeout** on the upstream client — required for long generations
  and open streams. The trade-off is that a hung upstream holds a goroutine until
  the client disconnects (request context cancellation does propagate).
- **Request bodies are fully buffered** in memory (needed for parse + replay);
  **response bodies are buffered only for non-streaming** requests. Streaming
  responses are relayed chunk-by-chunk and never fully held.
- The streaming scanner caps lines at **1 MB**; a single larger-than-1 MB NDJSON
  line would error the scan (recorded in `error_message`). Normal Ollama chunks
  are far smaller.
- SQLite writes are one INSERT per request on the request's own goroutine; WAL
  keeps this from blocking dashboard reads.

---

## 10. Configuration

Everything is a flag with an env fallback (flag wins if set), resolved in
`main.go`. Unset flags fall back to the env var, then to a compiled-in default;
a few values are validated at startup (e.g. `ADMIN_TOKEN` must be ≥16 chars, and
a non-empty `PRICING_PATH` that fails to load is fatal). Note the binary's
default upstream (`http://127.0.0.1:11434`) differs from the image/compose
default (`http://ollama:11434`).

The full option table and per-feature guides live in
**[CONFIGURING.md](CONFIGURING.md)**.

---

## 11. Security & Privacy

> The proxy is designed for a **trusted local/LAN deployment**. It is **not**
> hardened for hostile networks.

Current posture and the reasoning behind it:

- **Authentication is opt-in.** `ADMIN_TOKEN` protects `/admin/api/*` (Bearer
  header, or a signed HttpOnly session cookie for the dashboard); `KEYS_PATH`
  issues proxy API keys, and `require_key` makes them mandatory. Without either,
  both surfaces are open as before, and `/admin/api/cleanup` can wipe all data
  with one `POST`.
- **Admin listener separation.** `ADMIN_LISTEN_ADDR` serves the admin API and
  `/metrics` on their own listener (the compose default keeps it on the internal
  network), so exposing `/api` no longer exposes captured prompts.
- **Model management is gated** once keys are configured: pull/push/create/copy/
  delete/blobs need a key with `manage`.
- **CORS is same-origin by default** (`ADMIN_CORS_ORIGINS` allow-lists others), and
  cross-site state-changing requests are refused via `http.CrossOriginProtection`,
  so a web page the operator visits can neither read captured prompts nor forge
  a `cleanup`. This is browser protection only — it is not authentication.
- **Full prompt & response text is stored in plaintext** in SQLite
  (`prompt_text` / `response_text`) and is returned by `/admin/api/requests`.
  Prompts/responses are **not** written to the JSON log, only to the DB.
- The DB file under `./data/` is git-ignored and (now) docker-ignored, so it is
  not committed or shipped into the image — but it is unencrypted on disk.

**If deploying beyond a trusted host**: set `ADMIN_TOKEN`, keep `ADMIN_LISTEN_ADDR`
off the public network, issue keys with `require_key: true`, terminate TLS in front
(the session cookie is marked `Secure` when the request arrives over TLS or with
`X-Forwarded-Proto: https`), and consider making prompt/response capture opt-out
or length-capped (see §12, Tier 1). Failed key and login attempts are not
throttled — the 16-character minimum is what makes guessing impractical.

---

## 12. Roadmap status & future directions

### Implemented — Tier 2 (observability depth)

- **TTFT & tokens/sec** — `ttft_ms` per row + `ollama_proxy_time_to_first_token_seconds`
  histogram; throughput derived as completion tokens / generation time.
- **Cost estimation** — `internal/pricing` table; cost stamped per row, aggregated
  in summary/daily/sessions/model-stats, and exported as `ollama_proxy_cost_total`.
- **Per-model dashboard tab** — `/admin/api/model-stats` + the Models view.
- **Grafana dashboard** — provisioned datasource + dashboard JSON under `grafana/`.
- **Live tail** — `internal/events` broker → `/admin/api/stream` (SSE) → dashboard toggle.
- **Export** — `/admin/api/export` (CSV/JSON, honoring filters).

### Implemented — Tier 3 (proxy capabilities)

- **OpenAI-compatible routes** — `/v1/*` proxied and parsed (chat/completions/
  embeddings), reading the `usage` object and handling SSE framing.
- **Multiple upstreams** — comma-separated `OLLAMA_UPSTREAM`, round-robin + failover.
- **Per-session rate limiting** — `internal/ratelimit`, `RATE_LIMIT_RPM`.
- **Log rotation** — `internal/logging` size-based rotation (`LOG_MAX_MB`/`LOG_MAX_BACKUPS`).
- **`/healthz` + `/readyz`** — readiness pings an upstream's `/api/version`.

### Implemented — Tier 4 (capacity, correctness & spend control)

- **Graceful shutdown** — `signal.NotifyContext` + `http.Server.Shutdown` behind a
  `run() error` so every deferred close actually runs. Previously a `SIGTERM` cut
  open streams mid-generation and skipped the DB close and log flush entirely.
- **Request body cap** — `http.MaxBytesReader` + `MAX_BODY_MB`, answering `413`.
  §9 claimed memory was bounded by request size; until this there was no bound.
- **Model-aware routing, retry and circuit breaking** — `internal/upstream`.
- **Concurrency gate** — `internal/gate`, bounded queue, `503` when full.
- **Response cache** — `internal/cache`, non-streaming only, `X-Proxy-Cache`.
- **Daily token/cost budgets** — `internal/budget`, seeded from SQLite at startup.
- **Model normalization + aliases** — `internal/modelname`, with an opt-in backfill.
- **Usage injection & token estimation** — `stream_options.include_usage` for `/v1`
  streams; a flagged estimate when the upstream still reports nothing.
- **Error-focused dashboard view** — errors-only filter plus a status-code facet
  (`/admin/api/status-counts`), shared by the list, the live tail and the export.

### Implemented — Tier 5 (identity & access)

- **API keys** — `internal/keys`: a JSON keys file (plaintext or SHA-256 secrets),
  reloaded on `SIGHUP`; per-key rpm, daily token/cost budgets (seeded from SQLite),
  model allowlists, a `manage` permission for model-management endpoints, and
  `api_key` recorded on every row. Refusals are counted in
  `ollama_proxy_key_denied_total{reason}`.
- **Admin authentication** — `internal/adminauth`: `ADMIN_TOKEN` as Bearer header,
  or exchanged for a signed, expiring, HttpOnly session cookie (EventSource cannot
  send headers). Same-origin CORS and `http.CrossOriginProtection` guard login and
  `cleanup` against cross-site use.
- **Separate admin listener** — `ADMIN_LISTEN_ADDR`; both servers shut down
  together, and a failing listener stops the process.

### Still open — Tier 1 (safety & correctness gaps)

These remain the highest-value next steps and are deliberately **not** implemented:

- **Privacy controls for capture** — env flag to disable prompt/response storage,
  a max-length cap, and/or redaction patterns.
- **Data retention / auto-pruning** — delete rows older than N days (today
  `cleanup` is all-or-nothing); a `DELETE … WHERE timestamp <` job.

### Known limitations of the new features

- **OpenAI streaming token counts** require the client to send
  `stream_options.include_usage=true`; without it the upstream omits `usage` and
  tokens are recorded as 0 (text and latency are still captured).
- **Rate limiting is per-instance and in-memory** — counts reset on restart and
  are not shared across replicas. Fixed-window, so it allows brief bursts at
  window edges.
- **Cost is frozen at request time**; changing the pricing table does not reprice
  historical rows (a deliberate trade for trivial SQL aggregation — see §4).
- **Retries** cover transport errors, pre-header timeouts, 5xx, and
  model-not-found 404s, all before any response byte reaches the client. A failure *after* the stream has started
  is still terminal — the client already has half an answer.
- **Routing is only as fresh as the last inventory poll.** A model pulled or
  deleted mid-interval is routed on stale information; the 404 retry is the
  safety net, and ordering never excludes an upstream outright.
- **The concurrency gate and the rate limiter are per-instance.** Like the
  limiter, budgets live in memory — seeded from SQLite at startup, but not shared
  across replicas.
- **Budgets allow one overshooting request.** Usage is only known once a request
  finishes, so the request that crosses the line completes and the next is refused.
- **The response cache keys on the exact request body.** A semantically identical
  request with reordered JSON keys is a miss, by design — parsing and canonicalizing
  every body would cost more than the cache saves.

---

## 13. Testing

Go tests per package, all CGO-free and hermetic (every store opens `:memory:`):

- `internal/db` — schema/insert (incl. duplicate-ID, int64 tokens), pagination +
  model/session filtering, **free-text `q` search (with LIKE-escaping) and
  `since`/`until` date-range filtering**, `ModelStats` (ordering + `unknown`
  exclusion), export (filter + limit), and cost aggregation in the summary.
- `internal/proxy` — an `httptest` fake upstream exercises native non-stream and
  stream proxying, **OpenAI non-stream + SSE** parsing (usage + framing), token
  extraction, status recording, `502`, **multi-upstream failover**, **rate-limit
  `429`**, **cost recording**, `determineStream` defaults, session/IP resolution,
  the `model:"unknown"` default, and byte accounting.
- `internal/api` — every handler via `httptest`: CORS/preflight, method guards,
  cleanup, model-stats, CSV + JSON export, pricing, **free-text search (`q`)**, and
  the SSE stream (both the 503-without-broker path and live delivery against a real
  `httptest.Server`).
- `internal/pricing`, `internal/ratelimit`, `internal/events`, `internal/logging`
  — unit tests for cost math/loading (including the untagged-rate fallback that
  keeps existing pricing files working under normalization), window/limit/nil-safety,
  non-blocking fan-out, and size-triggered rotation.
- `internal/upstream`, `internal/gate`, `internal/cache`, `internal/budget`,
  `internal/modelname`, `internal/tokens` — the new subsystems in isolation:
  candidate ordering and inventory polling against `httptest` upstreams, circuit
  trip/expiry on a fake clock, queue-full and double-release safety, LRU eviction
  and TTL expiry on a fake clock, day rollover and seeding, tag/alias handling.
- `internal/proxy` (`features_test.go`) — each new behaviour end-to-end through
  `ServeHTTP`: the `413` cap, normalization and aliases, usage injection,
  estimation on and off, cache hit/miss/never-for-streams, gate serialization and
  `503`, budget refusal and accrual, and 5xx / model-not-found retries.
- `cmd/ollama-proxy-metrics` — `serve` finishes an in-flight request after the
  context is cancelled, stops accepting afterwards, and surfaces an expired grace
  period; plus budget seeding, the normalization backfill and the env helpers.

The whole suite passes under the race detector (`go test -race ./...`).

Remaining gap: the NDJSON-when-`stream:false` native fallback and the OpenAI
embeddings path still lack dedicated cases, and the frontend has no tests at all.

```bash
go test -race ./...    # all green; see §15 for per-package invocations
go vet ./...           # clean
```

---

## 14. Reference

### REST API

All endpoints return JSON. The API is same-origin by default (the bundled dashboard
reaches it through nginx or the Vite dev proxy); set `ADMIN_CORS_ORIGINS` to allow
another dashboard origin. Cross-site `POST`s (e.g. a forged `cleanup`) are refused.

| Method | Path                  | Description                          |
|--------|-----------------------|--------------------------------------|
| GET    | `/admin/api/summary`  | Overall aggregate statistics         |
| GET    | `/admin/api/requests` | Paginated request list               |
| GET    | `/admin/api/daily`    | Per-day aggregates                   |
| GET    | `/admin/api/sessions` | Per-session aggregates               |
| GET    | `/admin/api/models`   | Distinct model names seen            |
| GET    | `/admin/api/model-stats` | Per-model aggregates (tokens, TTFT, tok/s, cost) |
| GET    | `/admin/api/status-counts` | Status-code distribution for the current filters (the dashboard's error facet) |
| GET    | `/admin/api/budgets`  | Configured daily ceilings and today's per-session usage |
| GET    | `/admin/api/pricing`  | The configured pricing table         |
| GET    | `/admin/api/export`   | Download requests as CSV (default) or JSON (`?format=json`) |
| GET    | `/admin/api/stream`   | Server-Sent Events stream of new requests (live tail) |
| POST   | `/admin/api/cleanup`  | **Delete all** recorded requests (`DELETE` + `VACUUM`) |

Also: `GET /admin/api/keys` (API keys, their limits and today's usage — never the
secrets), and `GET /admin/api/session`, `POST /admin/api/login`, `POST /admin/api/logout`
for the dashboard sign-in (see [CONFIGURING → Admin authentication](CONFIGURING.md#admin-authentication)).

> ⚠️ Unless `ADMIN_TOKEN` is set the admin API is unauthenticated, and `cleanup`
> deletes everything. Set a token, or keep the admin listener off untrusted
> networks. See [§11](#11-security--privacy).

#### Query parameters

**`/admin/api/requests`**

| Param     | Default | Description                      |
|-----------|---------|----------------------------------|
| `limit`   | 50      | Rows per page (max 500)          |
| `offset`  | 0       | Pagination offset                |
| `model`   | —       | Filter by exact model name       |
| `session` | —       | Filter by session ID             |
| `q`       | —       | Case-insensitive substring across endpoint/model/session/prompt/response |
| `since`   | —       | Inclusive lower bound on timestamp (RFC3339) |
| `until`   | —       | Inclusive upper bound on timestamp (RFC3339) |
| `status`  | —       | Exact HTTP status code                       |
| `errors`  | `false` | `true` keeps only failures: an error message **or** a 4xx/5xx status |

**`/admin/api/daily`**

| Param  | Default | Description          |
|--------|---------|----------------------|
| `days` | 30      | Look-back window     |

**`/admin/api/sessions`**

| Param   | Default | Description          |
|---------|---------|----------------------|
| `limit` | 50      | Max sessions to return|

**`/admin/api/export`** — accepts `format` (`csv` | `json`), plus the same
`model` / `session` / `q` / `since` / `until` / `status` / `errors` filters as
`/requests`.

**`/admin/api/status-counts`** — accepts the same filters, but ignores `status`
and `errors`: a facet has to keep showing the codes you filtered out.

### SQLite schema

```sql
CREATE TABLE requests (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id        TEXT    NOT NULL UNIQUE,   -- random hex UUID
    session_id        TEXT    NOT NULL DEFAULT '',
    timestamp         TEXT    NOT NULL,          -- RFC3339Nano UTC
    endpoint          TEXT    NOT NULL,          -- e.g. /api/generate
    method            TEXT    NOT NULL DEFAULT 'POST',
    model             TEXT    NOT NULL DEFAULT '',
    stream            INTEGER NOT NULL DEFAULT 0,
    status_code       INTEGER NOT NULL DEFAULT 0,
    duration_ms       BIGINT  NOT NULL DEFAULT 0,
    ttft_ms           BIGINT  NOT NULL DEFAULT 0,   -- time to first token (streaming)
    request_bytes     BIGINT  NOT NULL DEFAULT 0,
    response_bytes    BIGINT  NOT NULL DEFAULT 0,
    prompt_tokens     BIGINT  NOT NULL DEFAULT 0,
    completion_tokens BIGINT  NOT NULL DEFAULT 0,
    total_tokens      BIGINT  NOT NULL DEFAULT 0,
    cost              REAL    NOT NULL DEFAULT 0,   -- estimated cost from pricing table
    error_message     TEXT    NOT NULL DEFAULT '',
    client_ip         TEXT    NOT NULL DEFAULT '',
    user_agent        TEXT    NOT NULL DEFAULT '',
    prompt_text       TEXT    NOT NULL DEFAULT '',   -- captured prompt / last user message / embed input
    response_text     TEXT    NOT NULL DEFAULT '',   -- captured assistant response (concatenated across stream chunks)
    tokens_estimated  INTEGER NOT NULL DEFAULT 0,    -- 1 when the counts were estimated, not reported
    cached            INTEGER NOT NULL DEFAULT 0     -- 1 when served from the response cache
);

-- Indexes
CREATE INDEX idx_requests_timestamp  ON requests(timestamp);
CREATE INDEX idx_requests_session_id ON requests(session_id);
CREATE INDEX idx_requests_model      ON requests(model);
CREATE INDEX idx_requests_date       ON requests(substr(timestamp,1,10));
CREATE INDEX idx_requests_status     ON requests(status_code);
```

All token columns are `BIGINT` to support arbitrarily large cumulative counts.
The `ttft_ms`, `cost`, `prompt_text`, `response_text`, `tokens_estimated`, and
`cached` columns are added idempotently via `ALTER TABLE` on startup, so older
databases migrate forward automatically.

> **Privacy:** full prompt and response text is stored in plaintext in the
> SQLite DB. If that is undesirable, see [§11](#11-security--privacy).

### Prometheus metrics

```
ollama_proxy_requests_total{endpoint,model,status,stream}
ollama_proxy_request_duration_seconds{endpoint,model,stream}
ollama_proxy_time_to_first_token_seconds{endpoint,model}     # streaming only
ollama_proxy_request_bytes_in_total{endpoint,model,stream}
ollama_proxy_response_bytes_out_total{endpoint,model,stream}
ollama_proxy_prompt_tokens_total{endpoint,model}
ollama_proxy_completion_tokens_total{endpoint,model}
ollama_proxy_cost_total{model}                               # needs a pricing table
ollama_proxy_rate_limited_total                              # 429s from rate limiting
ollama_proxy_estimated_tokens_total{endpoint,model,kind}     # kind=prompt|completion
ollama_proxy_budget_denied_total{reason}                     # reason=tokens_per_day|cost_per_day
ollama_proxy_inflight_requests                               # requests being proxied right now
ollama_proxy_queue_wait_seconds                              # wait for a concurrency slot
ollama_proxy_queue_rejected_total                            # 503s from a full queue
ollama_proxy_cache_hits_total{endpoint,model}
ollama_proxy_cache_misses_total{endpoint,model}
ollama_proxy_cache_saved_tokens_total{endpoint,model}        # tokens not regenerated
ollama_proxy_cache_entries / ollama_proxy_cache_bytes        # only when the cache is on
ollama_proxy_upstream_up{upstream}                           # 1 = answered its last poll
ollama_proxy_upstream_requests_total{upstream,status}
ollama_proxy_upstream_retries_total{reason}                  # transport|timeout|status_5xx|model_not_found
ollama_proxy_upstream_timeouts_total{upstream,phase}         # headers|body|total
```

Estimated tokens are deliberately **kept out of** `prompt_tokens_total` and
`completion_tokens_total`, which stay sourced from the model's own eval stats.
Cache hits likewise do not add to the token or cost counters — they add to
`cache_saved_tokens_total` instead, so `cost_total` keeps meaning "spent".

A pre-built Grafana dashboard wired to these metrics ships in
[`grafana/dashboards/ollama-proxy.json`](../grafana/dashboards/ollama-proxy.json) —
see [CONFIGURING → Monitoring](CONFIGURING.md#monitoring-with-prometheus--grafana).

### JSON log format

Each request emits one JSON line to stdout **and** to `LOG_PATH`:

```json
{
  "time":              "2026-04-15T10:23:45.123Z",
  "level":             "INFO",
  "msg":               "request",
  "request_id":        "a3f1b2c4...",
  "session_id":        "127.0.0.1",
  "endpoint":          "/api/generate",
  "method":            "POST",
  "model":             "llama3",
  "stream":            false,
  "status_code":       200,
  "duration_ms":       1240,
  "ttft_ms":           180,
  "request_bytes":     312,
  "response_bytes":    4096,
  "prompt_tokens":     25,
  "completion_tokens": 180,
  "total_tokens":      205,
  "cost":              0.0,
  "tokens_estimated":  false,
  "cached":            false,
  "client_ip":         "127.0.0.1",
  "user_agent":        "curl/8.7.1",
  "error":             ""
}
```

Prompt and response *text* are persisted to SQLite only — never written to the log.

Parse with `jq`:

```bash
tail -f ./data/logs/proxy.log | jq '{model, total_tokens, duration_ms}'
```

---

## 15. Development

### Running tests

```bash
go test ./...                    # all packages
go test ./internal/db/...  -v    # DB layer
go test ./internal/proxy/... -v  # proxy handler
go test ./internal/api/... -v    # REST API
```

### Frontend development

```bash
cd frontend
npm install
npm run dev      # http://localhost:5173 (proxies /admin/api → :8080)
```

Start the backend separately:

```bash
go run ./cmd/ollama-proxy-metrics/ \
  -db /tmp/dev.sqlite -log /tmp/proxy.log \
  -upstream http://127.0.0.1:11434
```

### Project layout

```
.
├── cmd/ollama-proxy-metrics/
│   └── main.go               # entry point: flags, logger, mux wiring
├── internal/
│   ├── db/                   # SQLite store: schema, migrations, queries
│   ├── proxy/                # reverse-proxy handler (native + OpenAI), metrics
│   ├── api/                  # REST API handlers (incl. export + SSE stream)
│   ├── pricing/             # per-model cost table + cost calculation
│   ├── events/              # in-process broker for the live (SSE) tail
│   ├── ratelimit/           # per-session fixed-window limiter
│   ├── keys/                # API keys file: identities, per-key limits, reload
│   ├── adminauth/           # admin token + signed session cookie
│   └── logging/             # size-based rotating log writer
├── frontend/                 # Vite + React + TypeScript + Recharts
│   ├── src/
│   │   ├── App.tsx
│   │   ├── api.ts            # typed API client
│   │   ├── format.ts        # shared cost/number/duration formatters
│   │   └── components/
│   │       ├── SummaryCards.tsx
│   │       ├── DailyChart.tsx
│   │       ├── RequestsTable.tsx
│   │       ├── ModelsTable.tsx
│   │       ├── SessionsTable.tsx
│   │       ├── KeysTable.tsx
│   │       └── AuthGate.tsx     # sign-in form when ADMIN_TOKEN is set
│   ├── package.json
│   └── vite.config.ts
├── grafana/                  # provisioned datasource + dashboard JSON
├── pricing.example.json      # sample cost table (copy + set PRICING_PATH)
├── keys.example.json         # sample API keys file (copy + set KEYS_PATH)
├── Dockerfile                # backend (CGO-free static binary)
├── Dockerfile.frontend       # node build → nginx
├── nginx.conf                # proxies /admin/api (+ SSE) → backend
├── docker-compose.yml
├── prometheus.yml
├── docs/
│   ├── DESIGN.md             # architecture, design rationale, reference
│   └── CONFIGURING.md        # detailed configuration guide
└── README.md
```
