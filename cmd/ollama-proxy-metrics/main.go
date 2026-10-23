package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/nexusriot/ollama-proxy-metrics/internal/adminauth"
	"github.com/nexusriot/ollama-proxy-metrics/internal/api"
	"github.com/nexusriot/ollama-proxy-metrics/internal/budget"
	"github.com/nexusriot/ollama-proxy-metrics/internal/cache"
	"github.com/nexusriot/ollama-proxy-metrics/internal/db"
	"github.com/nexusriot/ollama-proxy-metrics/internal/events"
	"github.com/nexusriot/ollama-proxy-metrics/internal/gate"
	"github.com/nexusriot/ollama-proxy-metrics/internal/keys"
	"github.com/nexusriot/ollama-proxy-metrics/internal/logging"
	"github.com/nexusriot/ollama-proxy-metrics/internal/modelname"
	"github.com/nexusriot/ollama-proxy-metrics/internal/pricing"
	"github.com/nexusriot/ollama-proxy-metrics/internal/proxy"
	"github.com/nexusriot/ollama-proxy-metrics/internal/ratelimit"
	"github.com/nexusriot/ollama-proxy-metrics/internal/upstream"
)

func getEnv(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func getEnvInt64(key string, def int64) int64 {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func getEnvFloat(key string, def float64) float64 {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func getEnvBool(key string, def bool) bool {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func getEnvDuration(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// config holds every resolved setting, so main stays a wiring list.
type config struct {
	listenAddr  string
	upstreamRaw string
	dbPath      string
	logPath     string
	staticDir   string
	pricingPath string
	corsOrigins string
	trustedRaw  string

	adminListen string
	adminToken  string
	adminTTL    time.Duration
	metricsAuth bool
	keysPath    string
	rateLimit   int
	logMaxMB    int
	logBackups  int

	maxBodyMB     int64
	maxConcurrent int
	maxQueue      int

	cacheTTL   time.Duration
	cacheMaxMB int64

	budgetTokens int64
	budgetCost   float64

	normalizeModels   bool
	modelAliasesRaw   string
	normalizeBackfill bool
	injectUsage       bool
	estimateTokens    bool

	upstreamPoll    time.Duration
	circuitFailures int
	circuitCooldown time.Duration
	retryStatus     bool
	idleTimeout     time.Duration
	upstreamTimeout time.Duration

	shutdownGrace time.Duration
}

func parseFlags() config {
	var c config

	flag.StringVar(&c.listenAddr, "listen", getEnv("LISTEN_ADDR", ":8080"),
		"listen address (env: LISTEN_ADDR)")
	flag.StringVar(&c.upstreamRaw, "upstream", getEnv("OLLAMA_UPSTREAM", "http://127.0.0.1:11434"),
		"Ollama upstream base URL(s), comma-separated for round-robin (env: OLLAMA_UPSTREAM)")
	flag.StringVar(&c.dbPath, "db", getEnv("DB_PATH", "/data/db.sqlite"),
		"SQLite database path (env: DB_PATH)")
	flag.StringVar(&c.logPath, "log", getEnv("LOG_PATH", "/data/logs/proxy.log"),
		"structured JSON log file path (env: LOG_PATH)")
	flag.StringVar(&c.staticDir, "static", getEnv("STATIC_DIR", ""),
		"directory of frontend static files to serve at / (env: STATIC_DIR)")
	flag.StringVar(&c.pricingPath, "pricing", getEnv("PRICING_PATH", ""),
		"path to a JSON pricing table for cost estimation (env: PRICING_PATH)")
	flag.StringVar(&c.corsOrigins, "admin-cors-origins", getEnv("ADMIN_CORS_ORIGINS", ""),
		"comma-separated cross-origin dashboards allowed to call /admin/api; empty = same-origin only (env: ADMIN_CORS_ORIGINS)")
	flag.StringVar(&c.adminListen, "admin-listen", getEnv("ADMIN_LISTEN_ADDR", ""),
		"serve the admin API, /metrics and the dashboard on this separate address; empty = share -listen (env: ADMIN_LISTEN_ADDR)")
	flag.StringVar(&c.adminToken, "admin-token", getEnv("ADMIN_TOKEN", ""),
		"token required by the admin API (Bearer header or dashboard login); empty = no auth (env: ADMIN_TOKEN)")
	flag.DurationVar(&c.adminTTL, "admin-session-ttl", getEnvDuration("ADMIN_SESSION_TTL", adminauth.DefaultSessionTTL),
		"how long a dashboard login lasts (env: ADMIN_SESSION_TTL)")
	flag.BoolVar(&c.metricsAuth, "metrics-auth", getEnvBool("METRICS_AUTH", false),
		"require the admin token on /metrics too (env: METRICS_AUTH)")
	flag.StringVar(&c.keysPath, "keys", getEnv("KEYS_PATH", ""),
		"JSON file of proxy API keys and their limits; reloaded on SIGHUP; empty = no keys (env: KEYS_PATH)")
	flag.StringVar(&c.trustedRaw, "trusted-proxies", getEnv("TRUSTED_PROXIES", "127.0.0.0/8,::1/128"),
		"comma-separated IPs/CIDRs whose X-Forwarded-For / X-Real-IP headers are believed (env: TRUSTED_PROXIES)")
	flag.IntVar(&c.rateLimit, "rate-limit", getEnvInt("RATE_LIMIT_RPM", 0),
		"max requests per session per minute; 0 disables (env: RATE_LIMIT_RPM)")
	flag.IntVar(&c.logMaxMB, "log-max-mb", getEnvInt("LOG_MAX_MB", 50),
		"rotate the log file once it exceeds this many MB; 0 disables rotation (env: LOG_MAX_MB)")
	flag.IntVar(&c.logBackups, "log-backups", getEnvInt("LOG_MAX_BACKUPS", 5),
		"number of rotated log files to retain (env: LOG_MAX_BACKUPS)")

	flag.Int64Var(&c.maxBodyMB, "max-body-mb", getEnvInt64("MAX_BODY_MB", 32),
		"reject request bodies larger than this many MB; 0 disables the cap (env: MAX_BODY_MB)")
	flag.IntVar(&c.maxConcurrent, "max-concurrent", getEnvInt("MAX_CONCURRENT", 0),
		"max requests forwarded upstream at once; 0 disables queueing (env: MAX_CONCURRENT)")
	flag.IntVar(&c.maxQueue, "max-queue", getEnvInt("MAX_QUEUE", 0),
		"max requests waiting for a slot before returning 503; 0 is unbounded (env: MAX_QUEUE)")

	flag.DurationVar(&c.cacheTTL, "cache-ttl", getEnvDuration("CACHE_TTL", 0),
		"cache identical non-streaming responses for this long; 0 disables (env: CACHE_TTL)")
	flag.Int64Var(&c.cacheMaxMB, "cache-max-mb", getEnvInt64("CACHE_MAX_MB", 64),
		"memory budget for the response cache in MB (env: CACHE_MAX_MB)")

	flag.Int64Var(&c.budgetTokens, "budget-tokens", getEnvInt64("BUDGET_TOKENS_PER_DAY", 0),
		"per-session daily token ceiling; 0 disables (env: BUDGET_TOKENS_PER_DAY)")
	flag.Float64Var(&c.budgetCost, "budget-cost", getEnvFloat("BUDGET_COST_PER_DAY", 0),
		"per-session daily cost ceiling; 0 disables (env: BUDGET_COST_PER_DAY)")

	flag.BoolVar(&c.normalizeModels, "normalize-models", getEnvBool("NORMALIZE_MODELS", true),
		"record \"llama3\" as \"llama3:latest\" so one model is one series (env: NORMALIZE_MODELS)")
	flag.StringVar(&c.modelAliasesRaw, "model-aliases", getEnv("MODEL_ALIASES", ""),
		"comma-separated alias=target list folding model names together (env: MODEL_ALIASES)")
	flag.BoolVar(&c.normalizeBackfill, "normalize-backfill", getEnvBool("NORMALIZE_BACKFILL", false),
		"rewrite existing rows to normalized model names at startup (env: NORMALIZE_BACKFILL)")
	flag.BoolVar(&c.injectUsage, "inject-usage", getEnvBool("INJECT_USAGE", true),
		"ask OpenAI-compatible streams to report token usage (env: INJECT_USAGE)")
	flag.BoolVar(&c.estimateTokens, "estimate-tokens", getEnvBool("ESTIMATE_TOKENS", false),
		"estimate token counts from text when the upstream reports none (env: ESTIMATE_TOKENS)")

	flag.BoolVar(&c.retryStatus, "retry-5xx", getEnvBool("RETRY_5XX", true),
		"retry a 5xx response on the next upstream (env: RETRY_5XX)")
	flag.DurationVar(&c.idleTimeout, "upstream-idle-timeout", getEnvDuration("UPSTREAM_IDLE_TIMEOUT", 5*time.Minute),
		"abort an upstream exchange after this long without a byte (streams: including the wait for headers); 0 disables (env: UPSTREAM_IDLE_TIMEOUT)")
	flag.DurationVar(&c.upstreamTimeout, "upstream-timeout", getEnvDuration("UPSTREAM_TIMEOUT", 0),
		"hard cap on one upstream exchange end to end, the only bound on a non-stream generation; 0 disables (env: UPSTREAM_TIMEOUT)")
	flag.DurationVar(&c.upstreamPoll, "upstream-poll", getEnvDuration("UPSTREAM_POLL", 30*time.Second),
		"how often to poll each upstream's model list for routing; 0 disables (env: UPSTREAM_POLL)")
	flag.IntVar(&c.circuitFailures, "circuit-failures", getEnvInt("CIRCUIT_FAILURES", 3),
		"consecutive failures before an upstream is skipped (env: CIRCUIT_FAILURES)")
	flag.DurationVar(&c.circuitCooldown, "circuit-cooldown", getEnvDuration("CIRCUIT_COOLDOWN", 30*time.Second),
		"how long a failing upstream is skipped for (env: CIRCUIT_COOLDOWN)")

	flag.DurationVar(&c.shutdownGrace, "shutdown-grace", getEnvDuration("SHUTDOWN_GRACE", 30*time.Second),
		"how long in-flight requests may finish after a shutdown signal (env: SHUTDOWN_GRACE)")

	flag.Parse()
	return c
}

func main() {
	if err := run(parseFlags()); err != nil {
		log.Fatal(err)
	}
}

// run owns the whole process lifetime. Everything it opens is closed on the way
// out, which is why it returns an error instead of calling log.Fatal: a
// log.Fatal deeper in the wiring would skip every deferred close.
func run(c config) error {
	logger, logCloser := buildLogger(c.logPath, c.logMaxMB, c.logBackups)
	if logCloser != nil {
		defer func() { _ = logCloser.Close() }()
	}

	if err := os.MkdirAll(filepath.Dir(c.dbPath), 0o755); err != nil {
		return fmt.Errorf("create db dir: %w", err)
	}
	store, err := db.Open(c.dbPath)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = store.Close() }()

	upstreams, err := parseUpstreams(c.upstreamRaw)
	if err != nil {
		return fmt.Errorf("invalid upstream: %w", err)
	}

	prices, err := pricing.Load(c.pricingPath)
	if err != nil {
		return fmt.Errorf("load pricing: %w", err)
	}

	trusted, err := parseTrustedProxies(c.trustedRaw)
	if err != nil {
		return fmt.Errorf("trusted proxies: %w", err)
	}

	aliases, err := modelname.ParseAliases(c.modelAliasesRaw)
	if err != nil {
		return fmt.Errorf("model aliases: %w", err)
	}
	if c.normalizeBackfill {
		n, err := backfillModelNames(store, aliases)
		if err != nil {
			return fmt.Errorf("normalize backfill: %w", err)
		}
		log.Printf("normalized model names on %d existing rows", n)
	}

	adminAuth, err := adminauth.New(c.adminToken, c.adminTTL)
	if err != nil {
		return err
	}
	keyRegistry, err := keys.NewRegistry(c.keysPath)
	if err != nil {
		return fmt.Errorf("load keys: %w", err)
	}
	keyUsage := budget.New(budget.Limits{})
	if keyRegistry.Current().Enabled() {
		if err := seedKeyUsage(store, keyUsage); err != nil {
			return fmt.Errorf("seed key usage: %w", err)
		}
	}

	broker := events.NewBroker()
	limiter := ratelimit.New(c.rateLimit, time.Minute)
	budgets := budget.New(budget.Limits{
		TokensPerDay: c.budgetTokens,
		CostPerDay:   c.budgetCost,
	})
	if err := seedBudgets(store, budgets); err != nil {
		return fmt.Errorf("seed budgets: %w", err)
	}
	slots := gate.New(c.maxConcurrent, c.maxQueue)
	responses := cache.New(c.cacheTTL, c.cacheMaxMB*1024*1024)

	reg := prometheus.NewRegistry()
	metrics := proxy.NewMetrics(reg)
	registerCacheGauges(reg, responses)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool := upstream.New(upstream.Options{
		URLs:             upstreams,
		PollInterval:     c.upstreamPoll,
		FailureThreshold: c.circuitFailures,
		Cooldown:         c.circuitCooldown,
		Logger:           logger,
		OnRefresh:        metrics.ObserveUpstreams,
	})
	pool.Start(ctx)
	go reloadKeysOnHUP(ctx, keyRegistry, logger)

	proxyHandler := proxy.New(proxy.Options{
		Pool:            pool,
		Store:           store,
		Logger:          logger,
		Metrics:         metrics,
		Prices:          prices,
		Events:          broker,
		Limiter:         limiter,
		Budgets:         budgets,
		Gate:            slots,
		Cache:           responses,
		MaxBodyBytes:    c.maxBodyMB * 1024 * 1024,
		NormalizeModels: c.normalizeModels,
		ModelAliases:    aliases,
		InjectUsage:     c.injectUsage,
		EstimateTokens:  c.estimateTokens,
		RetryStatus:     c.retryStatus,
		TrustedProxies:  trusted,
		IdleTimeout:     c.idleTimeout,
		UpstreamTimeout: c.upstreamTimeout,
		Keys:            keyRegistry,
		KeyUsage:        keyUsage,
	})

	// The proxy surface (/api, /v1) is what clients need; the admin surface
	// (dashboard API, /metrics, static UI) exposes every captured prompt. With
	// ADMIN_LISTEN_ADDR they get separate listeners, so the admin side can stay
	// on localhost or an internal network while the proxy is exposed.
	proxyMux := http.NewServeMux()
	adminMux := proxyMux
	if c.adminListen != "" {
		adminMux = http.NewServeMux()
	}

	healthz := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprintln(w, "ok")
	}
	ready := readyHandler(upstreams)
	for _, m := range uniqueMuxes(proxyMux, adminMux) {
		m.HandleFunc("/healthz", healthz)
		m.HandleFunc("/readyz", ready)
	}

	// Ollama native API + OpenAI-compatible API
	proxyMux.Handle("/api/", proxyHandler)
	proxyMux.Handle("/v1/", proxyHandler)

	// Prometheus metrics
	metricsHandler := promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	if c.metricsAuth {
		adminMux.HandleFunc("/metrics", adminAuth.Require(metricsHandler.ServeHTTP))
	} else {
		adminMux.Handle("/metrics", metricsHandler)
	}

	// Admin REST API (feeds the React dashboard)
	apiHandler := api.New(api.Options{
		Store:   store,
		Prices:  prices,
		Events:  broker,
		Budgets: budgets,

		CORSOrigins: strings.Split(c.corsOrigins, ","),
		Auth:        adminAuth,
		Keys:        keyRegistry,
		KeyUsage:    keyUsage,
	})
	apiHandler.Register(adminMux, "/admin/api")

	// Optional: serve compiled React frontend from staticDir
	if c.staticDir != "" {
		adminMux.Handle("/", http.FileServer(http.Dir(c.staticDir)))
	} else {
		adminMux.HandleFunc("/", infoPage)
	}

	// No ReadTimeout/WriteTimeout: generations stream for minutes. Bounding the
	// header read alone stops idle half-open connections from piling up.
	servers := []server{{
		name: "proxy",
		addr: c.listenAddr,
		srv:  &http.Server{Handler: proxyMux, ReadHeaderTimeout: 30 * time.Second},
	}}
	if c.adminListen != "" {
		servers = append(servers, server{
			name: "admin",
			addr: c.adminListen,
			srv:  &http.Server{Handler: adminMux, ReadHeaderTimeout: 30 * time.Second},
		})
	}
	for i := range servers {
		ln, err := net.Listen("tcp", servers[i].addr)
		if err != nil {
			for _, s := range servers[:i] {
				_ = s.ln.Close()
			}
			return fmt.Errorf("listen on %s: %w", servers[i].addr, err)
		}
		servers[i].ln = ln
	}

	upstreamList := make([]string, len(upstreams))
	for i, u := range upstreams {
		upstreamList[i] = u.String()
	}
	adminAddr := c.adminListen
	if adminAddr == "" {
		adminAddr = c.listenAddr + " (shared)"
	}
	log.Printf("starting ollama-proxy on %s  admin=%s  admin-auth=%t  keys=%q  upstreams=%s  db=%s  log=%s  rate-limit-rpm=%d  pricing=%q",
		c.listenAddr, adminAddr, adminAuth.Enabled(), c.keysPath, strings.Join(upstreamList, ","),
		c.dbPath, c.logPath, c.rateLimit, c.pricingPath)

	if err := serveAll(ctx, servers, c.shutdownGrace); err != nil {
		return fmt.Errorf("server: %w", err)
	}
	log.Print("shutdown complete")
	return nil
}

// serve runs srv until ctx is cancelled, then stops accepting new connections
// and gives in-flight requests up to grace to finish. Without this a SIGTERM
// would kill open streams mid-generation and skip the final DB write and log
// flush that the deferred closes in run perform.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration) error {
	errCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Printf("shutdown signal received, finishing in-flight requests (grace %s)", grace)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	return <-errCh
}

// server is one listener and the http.Server bound to it.
type server struct {
	name string
	addr string
	srv  *http.Server
	ln   net.Listener
}

// serveAll runs every server until ctx is cancelled, shutting all of them down
// gracefully together. If one fails, the others are stopped too: a proxy whose
// admin listener died (or vice versa) should exit rather than limp on.
func serveAll(ctx context.Context, servers []server, grace time.Duration) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, len(servers))
	for _, s := range servers {
		go func(s server) {
			err := serve(ctx, s.srv, s.ln, grace)
			if err != nil {
				err = fmt.Errorf("%s listener: %w", s.name, err)
				cancel()
			}
			errCh <- err
		}(s)
	}
	var first error
	for range servers {
		if err := <-errCh; err != nil && first == nil {
			first = err
		}
	}
	return first
}

// uniqueMuxes drops the duplicate when both listeners share one mux.
func uniqueMuxes(a, b *http.ServeMux) []*http.ServeMux {
	if a == b {
		return []*http.ServeMux{a}
	}
	return []*http.ServeMux{a, b}
}

// reloadKeysOnHUP re-reads the keys file on SIGHUP, keeping the old keys if the
// new file is invalid, so a typo cannot lock every client out.
func reloadKeysOnHUP(ctx context.Context, reg *keys.Registry, logger *slog.Logger) {
	if reg.Path() == "" {
		return
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			if err := reg.Reload(); err != nil {
				logger.Error("keys reload failed; keeping previous keys", "path", reg.Path(), "error", err)
				continue
			}
			logger.Info("keys reloaded", "path", reg.Path(), "keys", len(reg.Current().Infos()))
		}
	}
}

// seedKeyUsage primes the per-key budget tracker with today's usage in SQLite.
func seedKeyUsage(store *db.Store, tracker *budget.Tracker) error {
	day := tracker.Day()
	rows, err := store.KeyUsageSince(day + "T00:00:00Z")
	if err != nil {
		return err
	}
	usage := make(map[string]budget.Usage, len(rows))
	for _, r := range rows {
		usage[r.SessionID] = budget.Usage{Tokens: r.Tokens, Cost: r.Cost}
	}
	tracker.Seed(day, usage)
	return nil
}

// seedBudgets primes the in-memory budget tracker with today's usage already in
// SQLite, so a restart resumes the day's accounting instead of handing every
// session a fresh allowance.
func seedBudgets(store *db.Store, tracker *budget.Tracker) error {
	if !tracker.Enabled() {
		return nil
	}
	day := tracker.Day()
	rows, err := store.UsageSince(day + "T00:00:00Z")
	if err != nil {
		return err
	}
	usage := make(map[string]budget.Usage, len(rows))
	for _, r := range rows {
		usage[r.SessionID] = budget.Usage{Tokens: r.Tokens, Cost: r.Cost}
	}
	tracker.Seed(day, usage)
	return nil
}

// backfillModelNames rewrites historical rows to normalized model names so that
// statistics recorded before normalization was enabled merge with the new ones.
func backfillModelNames(store *db.Store, aliases map[string]string) (int64, error) {
	models, err := store.Models()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, m := range models {
		normalized := modelname.Normalize(m, aliases)
		if normalized == m {
			continue
		}
		n, err := store.RenameModel(m, normalized)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// registerCacheGauges exports the response cache's occupancy, when it is enabled.
func registerCacheGauges(reg prometheus.Registerer, c *cache.Cache) {
	if !c.Enabled() {
		return
	}
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ollama_proxy_cache_entries",
		Help: "Responses currently held in the proxy response cache.",
	}, func() float64 { return float64(c.Len()) }))
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ollama_proxy_cache_bytes",
		Help: "Bytes currently held in the proxy response cache.",
	}, func() float64 { return float64(c.Bytes()) }))
}

// parseUpstreams splits a comma-separated upstream list and validates each URL.
func parseUpstreams(raw string) ([]*url.URL, error) {
	parts := strings.Split(raw, ",")
	var out []*url.URL
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		u, err := url.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("parse upstream %q: %w", p, err)
		}
		out = append(out, u)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no upstream URLs configured")
	}
	return out, nil
}

// parseTrustedProxies parses a comma-separated list of IPs and CIDR prefixes.
func parseTrustedProxies(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, p := range strings.Split(raw, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(p, "/") {
			prefix, err := netip.ParsePrefix(p)
			if err != nil {
				return nil, fmt.Errorf("parse %q: %w", p, err)
			}
			out = append(out, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(p)
		if err != nil {
			return nil, fmt.Errorf("parse %q: %w", p, err)
		}
		addr = addr.Unmap()
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// readyHandler returns 200 if at least one upstream answers /api/version quickly,
// otherwise 503. Useful as a container/orchestrator readiness probe.
func readyHandler(upstreams []*url.URL) http.HandlerFunc {
	client := &http.Client{Timeout: 2 * time.Second}
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		for _, u := range upstreams {
			target := *u
			target.Path = strings.TrimRight(target.Path, "/") + "/api/version"
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			_ = resp.Body.Close()
			if resp.StatusCode < 500 {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, "ready")
				return
			}
		}
		http.Error(w, "no upstream ready", http.StatusServiceUnavailable)
	}
}

func infoPage(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintln(w, "Ollama metrics proxy")
	fmt.Fprintln(w, "  /api/*       — Ollama native proxy")
	fmt.Fprintln(w, "  /v1/*        — OpenAI-compatible proxy")
	fmt.Fprintln(w, "  /metrics     — Prometheus metrics")
	fmt.Fprintln(w, "  /healthz     — liveness")
	fmt.Fprintln(w, "  /readyz      — readiness (pings upstream)")
	fmt.Fprintln(w, "  /admin/api/* — metrics REST API")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  (with ADMIN_LISTEN_ADDR, /metrics and /admin/api/* move to that address)")
}

// buildLogger creates a slog.Logger that writes JSON to both stdout and a
// (rotating) log file. The returned io.Closer, when non-nil, must be closed on
// shutdown.
func buildLogger(logPath string, maxMB, backups int) (*slog.Logger, io.Closer) {
	writers := []io.Writer{os.Stdout}
	var closer io.Closer

	if logPath != "" {
		rw, err := logging.NewRotatingWriter(logPath, int64(maxMB)*1024*1024, backups)
		if err != nil {
			log.Printf("warn: cannot open log file %s: %v", logPath, err)
		} else {
			writers = append(writers, rw)
			closer = rw
		}
	}

	w := io.MultiWriter(writers...)
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	return logger, closer
}
