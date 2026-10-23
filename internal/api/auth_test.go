package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ollama-proxy-metrics/internal/adminauth"
	"github.com/nexusriot/ollama-proxy-metrics/internal/budget"
	"github.com/nexusriot/ollama-proxy-metrics/internal/db"
	"github.com/nexusriot/ollama-proxy-metrics/internal/keys"
)

const adminToken = "admin-token-0123456789"

func authedMux(t *testing.T, store *db.Store, opts Options) *http.ServeMux {
	t.Helper()
	a, err := adminauth.New(adminToken, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	opts.Store = store
	opts.Auth = a
	mux := http.NewServeMux()
	New(opts).Register(mux, "/admin/api")
	return mux
}

func TestAuth_ProtectsDataRoutes(t *testing.T) {
	mux := authedMux(t, openTestDB(t), Options{})
	for _, path := range []string{"/summary", "/requests", "/export", "/stream", "/keys", "/budgets"} {
		rr := get(t, mux, "/admin/api"+path)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s without credentials: status %d, want 401", path, rr.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/api/cleanup", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("cleanup without credentials: status %d, want 401", rr.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/api/summary", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("summary with bearer token: status %d, want 200", rr.Code)
	}
}

func TestAuth_LoginCookieOpensTheAPI(t *testing.T) {
	mux := authedMux(t, openTestDB(t), Options{})

	if rr := get(t, mux, "/admin/api/session"); !strings.Contains(rr.Body.String(), `"auth_required":true`) {
		t.Fatalf("session must be readable without credentials: %d %s", rr.Code, rr.Body.String())
	}

	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"token":"`+adminToken+`"}`))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || len(rr.Result().Cookies()) != 1 {
		t.Fatalf("login: status %d cookies %v", rr.Code, rr.Result().Cookies())
	}

	req = httptest.NewRequest(http.MethodGet, "/admin/api/summary", nil)
	req.AddCookie(rr.Result().Cookies()[0])
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Errorf("summary with session cookie: status %d", rr.Code)
	}
}

func TestAuth_CrossSiteLoginIsRefused(t *testing.T) {
	mux := authedMux(t, openTestDB(t), Options{})
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"token":"`+adminToken+`"}`))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("cross-site login: status %d, want 403", rr.Code)
	}
}

func TestHandleKeys_ReportsLimitsAndUsageWithoutSecrets(t *testing.T) {
	set, err := keys.Parse([]byte(`{"require_key":true,"keys":[
		{"name":"alice","key":"alice-secret-key-0001","rpm":10,"models":["llama3"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	usage := budget.New(budget.Limits{})
	usage.Add("alice", 42, 0.5)

	mux := http.NewServeMux()
	New(Options{Store: openTestDB(t), Keys: keys.NewStatic(set), KeyUsage: usage}).Register(mux, "/admin/api")
	rr := get(t, mux, "/admin/api/keys")
	if strings.Contains(rr.Body.String(), "alice-secret") {
		t.Fatalf("keys report leaked a secret: %s", rr.Body.String())
	}

	var resp keysResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Enabled || !resp.RequireKey || len(resp.Keys) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	k := resp.Keys[0]
	if k.Name != "alice" || k.RPM != 10 || k.Usage.Tokens != 42 {
		t.Errorf("key report = %+v", k)
	}
}

func TestHandleKeys_DisabledWhenNoKeys(t *testing.T) {
	mux := newTestMux(t, openTestDB(t))
	rr := get(t, mux, "/admin/api/keys")
	if !strings.Contains(rr.Body.String(), `"enabled":false`) || !strings.Contains(rr.Body.String(), `"keys":[]`) {
		t.Errorf("body = %s", rr.Body.String())
	}
}

func TestHandleRequests_FiltersByKey(t *testing.T) {
	store := openTestDB(t)
	for i, k := range []string{"alice", "bob", "alice"} {
		rec := db.RequestRecord{RequestID: string(rune('a' + i)), Timestamp: time.Now(), Endpoint: "/api/generate", APIKey: k}
		if err := store.InsertRequest(rec); err != nil {
			t.Fatal(err)
		}
	}
	rr := get(t, newTestMux(t, store), "/admin/api/requests?key=alice")
	var resp requestsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Total != 2 {
		t.Errorf("total = %d, want 2 rows for alice", resp.Total)
	}
}
