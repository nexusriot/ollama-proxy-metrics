// Package adminauth protects the admin API with a single shared token.
//
// Scripts send the token as "Authorization: Bearer <token>". The dashboard
// cannot do that for everything — EventSource (the live tail) has no way to set
// headers — so it trades the token once for a session cookie instead. The cookie
// is HttpOnly and SameSite=Strict, carries an expiry, and is signed with a key
// derived from the token, so rotating the token logs every browser out.
package adminauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// CookieName is the session cookie set by Login.
const CookieName = "opm_admin"

// MinTokenLength is the shortest admin token accepted.
const MinTokenLength = 16

// DefaultSessionTTL is how long a dashboard login lasts.
const DefaultSessionTTL = 7 * 24 * time.Hour

// Auth checks admin credentials. A nil *Auth means authentication is disabled:
// every request is allowed, matching the proxy's behaviour before it existed.
type Auth struct {
	tokenHash [sha256.Size]byte
	signKey   []byte
	ttl       time.Duration
	now       func() time.Time
}

// New returns an Auth for token, or nil when token is empty.
func New(token string, ttl time.Duration) (*Auth, error) {
	if token == "" {
		return nil, nil
	}
	if len(token) < MinTokenLength {
		return nil, fmt.Errorf("admin token must be at least %d characters", MinTokenLength)
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	sign := sha256.Sum256([]byte("ollama-proxy-metrics admin session\x00" + token))
	return &Auth{
		tokenHash: sha256.Sum256([]byte(token)),
		signKey:   sign[:],
		ttl:       ttl,
		now:       time.Now,
	}, nil
}

// Enabled reports whether a token is configured.
func (a *Auth) Enabled() bool { return a != nil }

// tokenMatches compares in constant time (over the hashes, so length leaks nothing).
func (a *Auth) tokenMatches(candidate string) bool {
	h := sha256.Sum256([]byte(candidate))
	return subtle.ConstantTimeCompare(h[:], a.tokenHash[:]) == 1
}

// Authenticated reports whether r carries a valid bearer token or session cookie.
func (a *Auth) Authenticated(r *http.Request) bool {
	if a == nil {
		return true
	}
	auth := r.Header.Get("Authorization")
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") && a.tokenMatches(strings.TrimSpace(auth[7:])) {
		return true
	}
	if c, err := r.Cookie(CookieName); err == nil {
		return a.validSession(c.Value)
	}
	return false
}

// Require wraps next so that it only runs for authenticated requests.
func (a *Auth) Require(next http.HandlerFunc) http.HandlerFunc {
	if a == nil {
		return next
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.Authenticated(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ollama-proxy-admin"`)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		next(w, r)
	}
}

// session cookie value: "<unix expiry>.<hex hmac>".
func (a *Auth) newSession() (string, time.Time) {
	exp := a.now().Add(a.ttl)
	ts := strconv.FormatInt(exp.Unix(), 10)
	return ts + "." + a.sign(ts), exp
}

func (a *Auth) sign(ts string) string {
	m := hmac.New(sha256.New, a.signKey)
	_, _ = m.Write([]byte(ts))
	return hex.EncodeToString(m.Sum(nil))
}

func (a *Auth) validSession(v string) bool {
	ts, sig, ok := strings.Cut(v, ".")
	if !ok {
		return false
	}
	if !hmac.Equal([]byte(sig), []byte(a.sign(ts))) {
		return false
	}
	exp, err := strconv.ParseInt(ts, 10, 64)
	return err == nil && a.now().Unix() < exp
}

// HandleSession reports whether auth is required and whether this request has
// it, so the dashboard knows whether to show its login form. It is always open.
func (a *Auth) HandleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "GET only"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{
		"auth_required": a.Enabled(),
		"authenticated": a.Authenticated(r),
	})
}

// HandleLogin exchanges {"token": "..."} for a session cookie.
func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	if a == nil {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if !a.tokenMatches(body.Token) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
		return
	}
	value, exp := a.newSession()
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    value,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		Secure:   r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"),
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// HandleLogout clears the session cookie.
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
