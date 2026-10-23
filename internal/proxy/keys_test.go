package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/nexusriot/ollama-proxy-metrics/internal/keys"
)

const (
	aliceKey = "alice-secret-key-0001"
	opsKey   = "ops-secret-key-000002"
)

// authEcho is an upstream that records the credentials it was sent.
type authEcho struct {
	mu   sync.Mutex
	auth string
	xkey string
}

func newAuthEcho(t *testing.T) (*httptest.Server, *authEcho) {
	t.Helper()
	seen := &authEcho{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.mu.Lock()
		seen.auth, seen.xkey = r.Header.Get("Authorization"), r.Header.Get("X-API-Key")
		seen.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"response":"ok","done":true,"eval_count":60,"prompt_eval_count":40}`)
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func keyedHandler(t *testing.T, doc string) (*Handler, *authEcho) {
	t.Helper()
	set, err := keys.Parse([]byte(doc))
	if err != nil {
		t.Fatalf("keys.Parse: %v", err)
	}
	up, seen := newAuthEcho(t)
	h := newHandlerOpts(t, Options{
		Upstreams:       []*url.URL{mustURL(t, up.URL)},
		Keys:            keys.NewStatic(set),
		NormalizeModels: true,
	})
	return h, seen
}

func callWithKey(h *Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

const genBody = `{"model":"llama3","prompt":"hi","stream":false}`

func TestKeys_RequiredKeyRefusesAnonymousAndUnknown(t *testing.T) {
	h, _ := keyedHandler(t, `{"require_key":true,"keys":[{"name":"alice","key":"`+aliceKey+`"}]}`)

	if rr := callWithKey(h, "POST", "/api/generate", "", genBody); rr.Code != http.StatusUnauthorized ||
		rr.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("anonymous: status %d, want 401 with a challenge", rr.Code)
	}
	if rr := callWithKey(h, "POST", "/api/generate", "wrong-key-wrong-key", genBody); rr.Code != http.StatusUnauthorized {
		t.Errorf("unknown key: status %d, want 401", rr.Code)
	}
	if row := lastRow(t, h); row.StatusCode != http.StatusUnauthorized {
		t.Errorf("refusal not recorded: %+v", row)
	}
}

func TestKeys_ValidKeyIsAttributedAndNotForwarded(t *testing.T) {
	h, seen := keyedHandler(t, `{"require_key":true,"keys":[{"name":"alice","key":"`+aliceKey+`"}]}`)

	if rr := callWithKey(h, "POST", "/api/generate", aliceKey, genBody); rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if seen.auth != "" {
		t.Errorf("upstream saw the proxy key: Authorization=%q", seen.auth)
	}
	row := lastRow(t, h)
	if row.APIKey != "alice" || row.SessionID != "key:alice" {
		t.Errorf("row api_key=%q session=%q, want alice / key:alice", row.APIKey, row.SessionID)
	}
}

func TestKeys_OptionalKeysPassUnknownCredentialsThrough(t *testing.T) {
	h, seen := keyedHandler(t, `{"keys":[{"name":"alice","key":"`+aliceKey+`"}]}`)

	// OpenAI clients commonly send a placeholder key; without require_key that
	// is an anonymous request whose header belongs to the upstream.
	if rr := callWithKey(h, "POST", "/api/generate", "ollama", genBody); rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	if seen.auth != "Bearer ollama" {
		t.Errorf("upstream Authorization = %q, want the client's own header", seen.auth)
	}
	if row := lastRow(t, h); row.APIKey != "" {
		t.Errorf("anonymous request attributed to %q", row.APIKey)
	}
}

func TestKeys_PerKeyRateLimit(t *testing.T) {
	h, _ := keyedHandler(t, `{"keys":[{"name":"alice","key":"`+aliceKey+`","rpm":2}]}`)
	for i := 0; i < 2; i++ {
		if rr := callWithKey(h, "POST", "/api/generate", aliceKey, genBody); rr.Code != http.StatusOK {
			t.Fatalf("request %d: status %d", i, rr.Code)
		}
	}
	if rr := callWithKey(h, "POST", "/api/generate", aliceKey, genBody); rr.Code != http.StatusTooManyRequests {
		t.Errorf("third request: status %d, want 429", rr.Code)
	}
	// Anonymous traffic is not charged to alice's window.
	if rr := callWithKey(h, "POST", "/api/generate", "", genBody); rr.Code != http.StatusOK {
		t.Errorf("anonymous request: status %d", rr.Code)
	}
}

func TestKeys_PerKeyTokenBudget(t *testing.T) {
	h, _ := keyedHandler(t, `{"keys":[{"name":"alice","key":"`+aliceKey+`","tokens_per_day":100}]}`)
	// The upstream reports 100 tokens per call, exhausting the budget at once.
	if rr := callWithKey(h, "POST", "/api/generate", aliceKey, genBody); rr.Code != http.StatusOK {
		t.Fatalf("first request: status %d", rr.Code)
	}
	rr := callWithKey(h, "POST", "/api/generate", aliceKey, genBody)
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Errorf("over budget: status %d, Retry-After %q", rr.Code, rr.Header().Get("Retry-After"))
	}
	if _, usage := h.keyUsage.Snapshot(); usage["alice"].Tokens != 100 {
		t.Errorf("key usage = %+v, want 100 tokens", usage["alice"])
	}
}

func TestKeys_ModelAllowlist(t *testing.T) {
	h, _ := keyedHandler(t, `{"keys":[{"name":"alice","key":"`+aliceKey+`","models":["llama3","qwen3*"]}]}`)
	for model, want := range map[string]int{
		"llama3":        http.StatusOK,
		"llama3:latest": http.StatusOK,
		"qwen3:8b":      http.StatusOK,
		"mistral":       http.StatusForbidden,
	} {
		body := `{"model":"` + model + `","stream":false}`
		if rr := callWithKey(h, "POST", "/api/generate", aliceKey, body); rr.Code != want {
			t.Errorf("model %s: status %d, want %d", model, rr.Code, want)
		}
	}
}

func TestKeys_ManagementNeedsManageKey(t *testing.T) {
	h, _ := keyedHandler(t, `{"keys":[
		{"name":"alice","key":"`+aliceKey+`"},
		{"name":"ops","key":"`+opsKey+`","manage":true}]}`)

	cases := []struct {
		method, path, key string
		want              int
	}{
		{"DELETE", "/api/delete", "", http.StatusForbidden},
		{"DELETE", "/api/delete", aliceKey, http.StatusForbidden},
		{"POST", "/api/pull", aliceKey, http.StatusForbidden},
		{"HEAD", "/api/blobs/sha256:abc", aliceKey, http.StatusForbidden},
		{"DELETE", "/api/delete", opsKey, http.StatusOK},
		{"GET", "/api/tags", "", http.StatusOK},
	}
	for _, c := range cases {
		if rr := callWithKey(h, c.method, c.path, c.key, `{"model":"llama3"}`); rr.Code != c.want {
			t.Errorf("%s %s with %q: status %d, want %d", c.method, c.path, c.key, rr.Code, c.want)
		}
	}
}

func TestKeys_DisabledKeyIsRefused(t *testing.T) {
	h, _ := keyedHandler(t, `{"keys":[{"name":"alice","key":"`+aliceKey+`","disabled":true}]}`)
	if rr := callWithKey(h, "POST", "/api/generate", aliceKey, genBody); rr.Code != http.StatusForbidden {
		t.Errorf("disabled key: status %d, want 403", rr.Code)
	}
	if row := lastRow(t, h); row.APIKey != "alice" {
		t.Errorf("refusal attributed to %q, want alice", row.APIKey)
	}
}

func TestKeys_NoKeysFileLeavesManagementOpen(t *testing.T) {
	up, _ := newAuthEcho(t)
	h := newHandlerOpts(t, Options{Upstreams: []*url.URL{mustURL(t, up.URL)}})
	if rr := callWithKey(h, "DELETE", "/api/delete", "", `{"model":"x"}`); rr.Code != http.StatusOK {
		t.Errorf("without keys the proxy must stay transparent, got %d", rr.Code)
	}
}
