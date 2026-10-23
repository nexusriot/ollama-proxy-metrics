package adminauth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const token = "admin-token-0123456789"

func newAuth(t *testing.T) *Auth {
	t.Helper()
	a, err := New(token, time.Hour)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func protected(a *Auth) http.HandlerFunc {
	return a.Require(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
}

func TestNew(t *testing.T) {
	if a, err := New("", 0); a != nil || err != nil {
		t.Errorf("empty token must disable auth, got %v %v", a, err)
	}
	if _, err := New("short", 0); err == nil {
		t.Error("a short token must be rejected")
	}
}

func TestRequire_NilAllowsEverything(t *testing.T) {
	var a *Auth
	rr := httptest.NewRecorder()
	protected(a)(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != http.StatusTeapot {
		t.Errorf("status = %d, want the handler to run", rr.Code)
	}
}

func TestRequire_Bearer(t *testing.T) {
	a := newAuth(t)
	for tok, want := range map[string]int{
		"":                        http.StatusUnauthorized,
		"Bearer wrong-token-0000": http.StatusUnauthorized,
		"Bearer " + token:         http.StatusTeapot,
	} {
		req := httptest.NewRequest("GET", "/", nil)
		if tok != "" {
			req.Header.Set("Authorization", tok)
		}
		rr := httptest.NewRecorder()
		protected(a)(rr, req)
		if rr.Code != want {
			t.Errorf("Authorization %q: status %d, want %d", tok, rr.Code, want)
		}
	}
}

func login(t *testing.T, a *Auth, tok string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	a.HandleLogin(rr, httptest.NewRequest("POST", "/login", strings.NewReader(`{"token":"`+tok+`"}`)))
	return rr
}

func TestLogin_CookieGrantsAccessUntilExpiry(t *testing.T) {
	a := newAuth(t)
	if rr := login(t, a, "wrong-token-0000"); rr.Code != http.StatusUnauthorized || len(rr.Result().Cookies()) != 0 {
		t.Fatalf("bad login: status %d, cookies %v", rr.Code, rr.Result().Cookies())
	}

	rr := login(t, a, token)
	cookies := rr.Result().Cookies()
	if rr.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("login: status %d, cookies %v", rr.Code, cookies)
	}
	c := cookies[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || strings.Contains(c.Value, token) {
		t.Fatalf("cookie is not locked down: %+v", c)
	}

	call := func() int {
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(c)
		rr := httptest.NewRecorder()
		protected(a)(rr, req)
		return rr.Code
	}
	if got := call(); got != http.StatusTeapot {
		t.Fatalf("with session cookie: status %d", got)
	}

	a.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if got := call(); got != http.StatusUnauthorized {
		t.Errorf("expired session: status %d, want 401", got)
	}
}

func TestSession_RejectsForgedOrForeignCookie(t *testing.T) {
	a := newAuth(t)
	other, _ := New("a-different-token-999", time.Hour)
	foreign := login(t, other, "a-different-token-999").Result().Cookies()[0]

	for _, v := range []string{"", "garbage", "99999999999.deadbeef", foreign.Value} {
		req := httptest.NewRequest("GET", "/", nil)
		req.AddCookie(&http.Cookie{Name: CookieName, Value: v})
		if a.Authenticated(req) {
			t.Errorf("cookie %q must not authenticate", v)
		}
	}
}

func TestHandleSession(t *testing.T) {
	a := newAuth(t)
	rr := httptest.NewRecorder()
	a.HandleSession(rr, httptest.NewRequest("GET", "/", nil))
	if body := rr.Body.String(); !strings.Contains(body, `"auth_required":true`) || !strings.Contains(body, `"authenticated":false`) {
		t.Errorf("session body = %s", body)
	}
}
