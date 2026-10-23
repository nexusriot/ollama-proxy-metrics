package proxy

import (
	"compress/gzip"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nexusriot/ollama-proxy-metrics/internal/cache"
)

func TestServeHTTP_CacheKeyedOnCredentials(t *testing.T) {
	up, calls := countingUpstream(t, `{"response":"x","done":true,"eval_count":1,"prompt_eval_count":1}`)
	h := newHandlerOpts(t, Options{
		Upstreams: []*url.URL{mustURL(t, up.URL)},
		Cache:     cache.New(time.Minute, 1<<20),
	})

	body := `{"model":"m","stream":false,"prompt":"same"}`
	for _, token := range []string{"Bearer alice", "Bearer bob", "Bearer alice"} {
		req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(body))
		req.Header.Set("Authorization", token)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream called %d times, want 2: one per caller, the repeat served from cache", got)
	}
}

func TestForward_StripsHopByHopAndAcceptEncoding(t *testing.T) {
	var seen atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Keep-Alive", "timeout=5")
		_, _ = fmt.Fprint(w, `{"response":"x","done":true}`)
	}))
	t.Cleanup(up.Close)
	h := newHandlerOpts(t, Options{Upstreams: []*url.URL{mustURL(t, up.URL)}})

	req := httptest.NewRequest(http.MethodPost, "/api/generate",
		strings.NewReader(`{"model":"m","stream":false}`))
	req.Header.Set("Connection", "X-Secret-Hop")
	req.Header.Set("X-Secret-Hop", "1")
	req.Header.Set("Proxy-Authorization", "Basic abc")
	req.Header.Set("Accept-Encoding", "br")
	req.Header.Set("X-Keep-Me", "yes")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	got := seen.Load().(http.Header)
	for _, name := range []string{"X-Secret-Hop", "Proxy-Authorization"} {
		if got.Get(name) != "" {
			t.Errorf("upstream saw hop-by-hop header %s=%q", name, got.Get(name))
		}
	}
	if ae := got.Get("Accept-Encoding"); ae == "br" {
		t.Errorf("client Accept-Encoding forwarded verbatim: %q", ae)
	}
	if got.Get("X-Keep-Me") != "yes" {
		t.Error("end-to-end header was dropped")
	}
	if rr.Header().Get("Keep-Alive") != "" {
		t.Error("upstream Keep-Alive leaked to the client")
	}
}

// TestServeHTTP_GzipUpstreamIsParsed pins that a compressing upstream no longer
// hides token counts: the transport negotiates and undoes gzip itself.
func TestServeHTTP_GzipUpstreamIsParsed(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			_, _ = fmt.Fprint(w, `{"response":"plain","done":true,"eval_count":7,"prompt_eval_count":3}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = fmt.Fprint(gz, `{"response":"zipped","done":true,"eval_count":7,"prompt_eval_count":3}`)
		_ = gz.Close()
	}))
	t.Cleanup(up.Close)
	h := newHandlerOpts(t, Options{Upstreams: []*url.URL{mustURL(t, up.URL)}})

	req := httptest.NewRequest(http.MethodPost, "/api/generate",
		strings.NewReader(`{"model":"m","stream":false}`))
	req.Header.Set("Accept-Encoding", "gzip")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if !strings.Contains(rr.Body.String(), "zipped") {
		t.Fatalf("client body = %q, want the decoded upstream response", rr.Body.String())
	}
	if row := lastRow(t, h); row.TotalTokens != 10 || row.ResponseText != "zipped" {
		t.Errorf("row tokens=%d text=%q, want 10 and the decoded text", row.TotalTokens, row.ResponseText)
	}
}

// TestServeStream_RelaysVerbatimIncludingLongLines pins that the stream reaches
// the client byte-for-byte: no newline added after an unterminated tail, and a
// line longer than the parse limit is relayed instead of aborting the stream.
func TestServeStream_RelaysVerbatimIncludingLongLines(t *testing.T) {
	long := `{"response":"` + strings.Repeat("a", maxParseLine+10) + `","done":false}` + "\n"
	stream := `{"response":"hi","done":false}` + "\n" + long +
		`{"response":"","done":true,"eval_count":5,"prompt_eval_count":2}` // no trailing newline
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = fmt.Fprint(w, stream)
	}))
	t.Cleanup(up.Close)
	h := newHandlerOpts(t, Options{Upstreams: []*url.URL{mustURL(t, up.URL)}})

	rr := post(t, h, "/api/generate", `{"model":"m"}`)
	if rr.Body.String() != stream {
		t.Fatalf("client got %d bytes, want the %d upstream bytes verbatim", rr.Body.Len(), len(stream))
	}
	row := lastRow(t, h)
	if row.TotalTokens != 7 || row.ErrorMessage != "" {
		t.Errorf("row tokens=%d err=%q, want 7 and no error", row.TotalTokens, row.ErrorMessage)
	}
	if row.ResponseBytes != int64(len(stream)) {
		t.Errorf("response_bytes = %d, want %d", row.ResponseBytes, len(stream))
	}
}

func TestServeNonStream_LargeResponseRelayedButNotCached(t *testing.T) {
	big := `{"response":"` + strings.Repeat("b", captureLimit) + `","done":true}`
	up, calls := countingUpstream(t, big)
	h := newHandlerOpts(t, Options{
		Upstreams: []*url.URL{mustURL(t, up.URL)},
		Cache:     cache.New(time.Minute, 1<<30),
	})

	for i := 0; i < 2; i++ {
		rr := post(t, h, "/api/generate", `{"model":"m","stream":false}`)
		if rr.Body.Len() != len(big) {
			t.Fatalf("client got %d bytes, want %d", rr.Body.Len(), len(big))
		}
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("upstream called %d times, want 2: an oversized response must not be cached", got)
	}
	if row := lastRow(t, h); row.ResponseBytes != int64(len(big)) {
		t.Errorf("response_bytes = %d, want %d", row.ResponseBytes, len(big))
	}
}
