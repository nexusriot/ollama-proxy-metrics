# Ollama Proxy + Metrics

A lightweight Go reverse proxy for [Ollama](https://ollama.com) that records every
request — tokens, latency, TTFT, cost, prompt and response — and shows it in a
dashboard. Supports both the native `/api/*` and the OpenAI-compatible `/v1/*` API,
exports Prometheus metrics, and can route across several Ollama backends.

## Quick start

```bash
git clone https://github.com/nexusriot/ollama-proxy-metrics
cd ollama-proxy-metrics
cp .env.example .env        # then set OLLAMA_UPSTREAM (see below)
docker compose up --build
```

Then point your clients at **`http://localhost:8080`** instead of `:11434`, and open
the dashboard at **http://localhost:3000**.

```bash
curl -s http://localhost:8080/api/chat \
  -H "X-Session-ID: alice" \
  -d '{"model":"llama3","messages":[{"role":"user","content":"Hello!"}],"stream":false}'
```

## Minimal configuration

The only required setting is where your Ollama lives, in `.env`:

```bash
# Ollama on the Docker host
OLLAMA_UPSTREAM=http://host.docker.internal:11434   # Mac / Windows
# OLLAMA_UPSTREAM=http://172.17.0.1:11434           # Linux

# Ollama on another machine
# OLLAMA_UPSTREAM=http://192.168.1.50:11434
```

Recommended if the proxy is reachable by anyone but you:

```bash
ADMIN_TOKEN=change-me-to-16-plus-chars   # protects the dashboard and admin API
```

Data (SQLite DB and JSON log) is written to `./data/`. Prometheus + Grafana are
opt-in: `docker compose --profile monitoring up --build`.

Without Docker:

```bash
go build -o ollama-proxy ./cmd/ollama-proxy-metrics/
./ollama-proxy -upstream http://127.0.0.1:11434 -db ./data/db.sqlite -log ./data/logs/proxy.log
```

## Documentation

- **[docs/CONFIGURING.md](docs/CONFIGURING.md)** — all options, connecting Ollama,
  multiple upstreams, pricing, cache, budgets, rate limits, API keys, admin auth,
  monitoring, usage examples.
- **[docs/DESIGN.md](docs/DESIGN.md)** — architecture, request lifecycle, data model,
  REST API, SQLite schema, Prometheus metrics, log format, development.

## License

MIT
