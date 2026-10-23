package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/nexusriot/ollama-proxy-metrics/internal/gate"
)

// counterValue reads one series of a counter vector.
func counterValue(t *testing.T, vec *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	var m dto.Metric
	if err := vec.WithLabelValues(labels...).Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// stallingUpstream never answers until the proxy gives up on it. Like Ollama it
// reads the request body first: net/http only notices a client hanging up once
// the body is consumed, and without that srv.Close would wait forever.
func stallingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// chunkUpstream streams the given NDJSON lines, pausing gap before each one, and
// then stalls for hang (0 = finish normally).
func chunkUpstream(t *testing.T, gap, hang time.Duration, lines ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for _, l := range lines {
			select {
			case <-time.After(gap):
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprintln(w, l)
			w.(http.Flusher).Flush()
		}
		if hang > 0 {
			select {
			case <-time.After(hang):
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestTimeout_StreamHeadersStallReturns504AndFreesTheSlot(t *testing.T) {
	up := stallingUpstream(t)
	slots := gate.New(1, 0)
	h := newHandlerOpts(t, Options{
		Upstreams:   []*url.URL{mustURL(t, up.URL)},
		IdleTimeout: 100 * time.Millisecond,
		Gate:        slots,
	})

	start := time.Now()
	rr := post(t, h, "/api/generate", `{"model":"m"}`) // native default: stream
	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rr.Code)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %s, want roughly the 100ms idle timeout", d)
	}
	if slots.Inflight() != 0 {
		t.Errorf("concurrency slot still held after the timeout")
	}
	row := lastRow(t, h)
	if row.StatusCode != http.StatusGatewayTimeout || !strings.Contains(row.ErrorMessage, "idle timeout") {
		t.Errorf("row status=%d err=%q", row.StatusCode, row.ErrorMessage)
	}
	if got := counterValue(t, h.metrics.UpstreamTimeouts, up.URL, "headers"); got != 1 {
		t.Errorf("headers timeouts = %v, want 1", got)
	}
}

func TestTimeout_NonStreamHeaderWaitIsNotIdle(t *testing.T) {
	// A non-stream generation sends nothing until it is done; the idle limit
	// must not cut it off while it is still computing.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = fmt.Fprint(w, `{"response":"slow but fine","done":true,"eval_count":1,"prompt_eval_count":1}`)
	}))
	t.Cleanup(up.Close)
	h := newHandlerOpts(t, Options{
		Upstreams:   []*url.URL{mustURL(t, up.URL)},
		IdleTimeout: 100 * time.Millisecond,
	})

	rr := post(t, h, "/api/generate", `{"model":"m","stream":false}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "slow but fine") {
		t.Fatalf("status = %d body = %q", rr.Code, rr.Body.String())
	}
}

func TestTimeout_TotalCapsNonStream(t *testing.T) {
	up := stallingUpstream(t)
	h := newHandlerOpts(t, Options{
		Upstreams:       []*url.URL{mustURL(t, up.URL)},
		UpstreamTimeout: 100 * time.Millisecond,
	})
	rr := post(t, h, "/api/generate", `{"model":"m","stream":false}`)
	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rr.Code)
	}
	if row := lastRow(t, h); !strings.Contains(row.ErrorMessage, "total timeout") {
		t.Errorf("row error = %q", row.ErrorMessage)
	}
	if got := counterValue(t, h.metrics.UpstreamTimeouts, up.URL, "total"); got != 1 {
		t.Errorf("total timeouts = %v, want 1", got)
	}
}

func TestTimeout_StreamStallMidBodyEndsTheStream(t *testing.T) {
	up := chunkUpstream(t, 0, time.Minute, `{"response":"partial","done":false}`)
	h := newHandlerOpts(t, Options{
		Upstreams:   []*url.URL{mustURL(t, up.URL)},
		IdleTimeout: 150 * time.Millisecond,
	})

	rr := post(t, h, "/api/generate", `{"model":"m"}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "partial") {
		t.Fatalf("client should get the chunk sent before the stall: %d %q", rr.Code, rr.Body.String())
	}
	row := lastRow(t, h)
	if !strings.Contains(row.ErrorMessage, "idle timeout") || row.ResponseText != "partial" {
		t.Errorf("row err=%q text=%q", row.ErrorMessage, row.ResponseText)
	}
	if got := counterValue(t, h.metrics.UpstreamTimeouts, up.URL, "body"); got != 1 {
		t.Errorf("body timeouts = %v, want 1", got)
	}
}

func TestTimeout_SlowButSteadyStreamIsNotCut(t *testing.T) {
	// Each gap is under the idle limit, the whole stream is well over it.
	lines := make([]string, 6)
	for i := range lines {
		lines[i] = `{"response":"x","done":false}`
	}
	lines = append(lines, `{"response":"","done":true,"eval_count":6,"prompt_eval_count":1}`)
	up := chunkUpstream(t, 60*time.Millisecond, 0, lines...)
	h := newHandlerOpts(t, Options{
		Upstreams:   []*url.URL{mustURL(t, up.URL)},
		IdleTimeout: 200 * time.Millisecond,
	})

	rr := post(t, h, "/api/generate", `{"model":"m"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d", rr.Code)
	}
	row := lastRow(t, h)
	if row.ErrorMessage != "" || row.TotalTokens != 7 {
		t.Errorf("row err=%q tokens=%d, want a clean full stream", row.ErrorMessage, row.TotalTokens)
	}
}

func TestTimeout_StalledUpstreamFailsOverToTheNext(t *testing.T) {
	stalled := stallingUpstream(t)
	good := chunkUpstream(t, 0, 0, `{"response":"from the healthy node","done":true,"eval_count":1,"prompt_eval_count":1}`)
	h := newHandlerOpts(t, Options{
		Upstreams:   []*url.URL{mustURL(t, stalled.URL), mustURL(t, good.URL)},
		IdleTimeout: 100 * time.Millisecond,
	})

	// Round-robin may pick either first; whichever order, every request must
	// end up answered by the healthy node.
	for i := 0; i < 2; i++ {
		rr := post(t, h, "/api/generate", `{"model":"m"}`)
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "healthy node") {
			t.Fatalf("request %d: %d %q", i, rr.Code, rr.Body.String())
		}
	}
	if got := counterValue(t, h.metrics.Retries, "timeout"); got < 1 {
		t.Errorf("timeout retries = %v, want at least 1", got)
	}
}

func TestTimeout_ManagementEndpointsAreExempt(t *testing.T) {
	// /api/pull can sit silent for a long time between status lines.
	up := chunkUpstream(t, 300*time.Millisecond, 0, `{"status":"success"}`)
	h := newHandlerOpts(t, Options{
		Upstreams:       []*url.URL{mustURL(t, up.URL)},
		IdleTimeout:     100 * time.Millisecond,
		UpstreamTimeout: 100 * time.Millisecond,
	})
	rr := post(t, h, "/api/pull", `{"model":"m"}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "success") {
		t.Fatalf("pull: %d %q", rr.Code, rr.Body.String())
	}
}

func TestTimeout_ClientCancelIsNotATimeout(t *testing.T) {
	up := stallingUpstream(t)
	h := newHandlerOpts(t, Options{
		Upstreams:   []*url.URL{mustURL(t, up.URL)},
		IdleTimeout: time.Minute,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/generate",
		strings.NewReader(`{"model":"m"}`)).WithContext(ctx)
	h.ServeHTTP(httptest.NewRecorder(), req)

	if row := lastRow(t, h); row.StatusCode != StatusClientClosed {
		t.Errorf("status = %d, want %d", row.StatusCode, StatusClientClosed)
	}
	if got := counterValue(t, h.metrics.UpstreamTimeouts, up.URL, "headers"); got != 0 {
		t.Errorf("a client cancel was counted as an upstream timeout")
	}
}

func TestWatchedBody_ErrorNamesTheLimit(t *testing.T) {
	a := newAttempt(context.Background(), 20*time.Millisecond, 0, true)
	defer a.done()
	<-a.ctx.Done()
	b := &watchedBody{
		ReadCloser: readCloser{bufio.NewReader(errReader{a.ctx})},
		a:          a,
		onTimeout:  func(*upstreamTimeout) {},
	}
	_, err := b.Read(make([]byte, 8))
	if err == nil || !strings.Contains(err.Error(), "upstream idle timeout after 20ms") {
		t.Fatalf("err = %v", err)
	}
}

type errReader struct{ ctx context.Context }

func (e errReader) Read([]byte) (int, error) { return 0, e.ctx.Err() }

type readCloser struct{ *bufio.Reader }

func (readCloser) Close() error { return nil }
