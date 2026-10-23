// Package keys maps proxy API keys to named callers and their limits.
//
// Without keys, every limit the proxy enforces is keyed on X-Session-ID or the
// client IP — values the caller picks. A key turns that into an identity the
// operator issued: requests are attributed to the key's name, and each key can
// carry its own request rate, daily token/cost budget, model allowlist, and the
// right to call Ollama's model-management endpoints.
//
// Keys live in a JSON file:
//
//	{
//	  "require_key": true,
//	  "keys": [
//	    {"name": "alice", "key_sha256": "<hex sha256 of the key>", "rpm": 60,
//	     "tokens_per_day": 200000, "models": ["llama3*", "qwen3:8b"]},
//	    {"name": "ops", "key": "<plaintext key>", "manage": true}
//	  ]
//	}
//
// The file is re-read on demand (SIGHUP in main), so keys can be rotated
// without dropping in-flight generations.
package keys

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/nexusriot/ollama-proxy-metrics/internal/modelname"
)

// MinKeyLength is the shortest plaintext key accepted. Short keys are guessable,
// and the proxy does not throttle failed attempts.
const MinKeyLength = 16

// Key is one issued API key and its limits. Zero limits mean unlimited.
type Key struct {
	Name      string `json:"name"`
	Key       string `json:"key,omitempty"`
	KeySHA256 string `json:"key_sha256,omitempty"`

	RPM          int      `json:"rpm,omitempty"`
	TokensPerDay int64    `json:"tokens_per_day,omitempty"`
	CostPerDay   float64  `json:"cost_per_day,omitempty"`
	Models       []string `json:"models,omitempty"`
	Manage       bool     `json:"manage,omitempty"`
	Disabled     bool     `json:"disabled,omitempty"`

	// patterns is Models compiled for matching: exact names (as written and
	// normalized) and "prefix*" globs.
	exact    map[string]struct{}
	prefixes []string
}

// Info is the non-secret view of a key, safe to show on the dashboard.
type Info struct {
	Name         string   `json:"name"`
	RPM          int      `json:"rpm"`
	TokensPerDay int64    `json:"tokens_per_day"`
	CostPerDay   float64  `json:"cost_per_day"`
	Models       []string `json:"models"`
	Manage       bool     `json:"manage"`
	Disabled     bool     `json:"disabled"`
}

// AllowsModel reports whether the key may use any of the given names for one
// model (typically the name as sent and its normalized form). A key with no
// model list may use every model.
func (k *Key) AllowsModel(names ...string) bool {
	if len(k.Models) == 0 {
		return true
	}
	for _, n := range names {
		if n == "" {
			continue
		}
		if _, ok := k.exact[n]; ok {
			return true
		}
		for _, p := range k.prefixes {
			if strings.HasPrefix(n, p) {
				return true
			}
		}
	}
	return false
}

func (k *Key) compile() {
	k.exact = map[string]struct{}{}
	k.prefixes = nil
	for _, m := range k.Models {
		m = strings.TrimSpace(m)
		switch {
		case m == "":
		case strings.HasSuffix(m, "*"):
			k.prefixes = append(k.prefixes, strings.TrimSuffix(m, "*"))
		default:
			k.exact[m] = struct{}{}
			k.exact[modelname.Normalize(m, nil)] = struct{}{}
		}
	}
}

// Set is an immutable, validated set of keys. A nil *Set means keys are not
// configured: every method is safe on it and reports "disabled".
type Set struct {
	requireKey bool
	byHash     map[[sha256.Size]byte]*Key
	ordered    []*Key
}

// file is the on-disk shape.
type file struct {
	RequireKey bool  `json:"require_key"`
	Keys       []Key `json:"keys"`
}

// Parse validates a keys document.
func Parse(data []byte) (*Set, error) {
	var f file
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields() // a typo in a limit must not silently mean "unlimited"
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("decode keys: %w", err)
	}

	s := &Set{requireKey: f.RequireKey, byHash: map[[sha256.Size]byte]*Key{}}
	names := map[string]bool{}
	for i := range f.Keys {
		k := f.Keys[i]
		k.Name = strings.TrimSpace(k.Name)
		if k.Name == "" {
			return nil, fmt.Errorf("key #%d: name is required", i+1)
		}
		if names[k.Name] {
			return nil, fmt.Errorf("key %q: duplicate name", k.Name)
		}
		names[k.Name] = true

		hash, err := keyHash(k)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", k.Name, err)
		}
		if _, dup := s.byHash[hash]; dup {
			return nil, fmt.Errorf("key %q: same secret as another key", k.Name)
		}
		if k.RPM < 0 || k.TokensPerDay < 0 || k.CostPerDay < 0 {
			return nil, fmt.Errorf("key %q: limits must not be negative", k.Name)
		}
		k.Key = "" // keep only the hash in memory
		k.compile()
		kp := &k
		s.byHash[hash] = kp
		s.ordered = append(s.ordered, kp)
	}
	if s.requireKey && len(s.ordered) == 0 {
		return nil, errors.New("require_key is set but no keys are defined")
	}
	return s, nil
}

func keyHash(k Key) ([sha256.Size]byte, error) {
	var out [sha256.Size]byte
	switch {
	case k.Key != "" && k.KeySHA256 != "":
		return out, errors.New("set either key or key_sha256, not both")
	case k.Key != "":
		if len(k.Key) < MinKeyLength {
			return out, fmt.Errorf("key must be at least %d characters", MinKeyLength)
		}
		return sha256.Sum256([]byte(k.Key)), nil
	case k.KeySHA256 != "":
		b, err := hex.DecodeString(strings.TrimSpace(k.KeySHA256))
		if err != nil || len(b) != sha256.Size {
			return out, errors.New("key_sha256 must be 64 hex characters")
		}
		copy(out[:], b)
		return out, nil
	default:
		return out, errors.New("key or key_sha256 is required")
	}
}

// Enabled reports whether any key configuration is loaded.
func (s *Set) Enabled() bool { return s != nil }

// RequireKey reports whether anonymous requests are refused.
func (s *Set) RequireKey() bool { return s != nil && s.requireKey }

// Lookup returns the key matching the presented secret, or nil. Lookup is by
// SHA-256, so the comparison does not leak the stored secret through timing.
func (s *Set) Lookup(secret string) *Key {
	if s == nil || secret == "" {
		return nil
	}
	return s.byHash[sha256.Sum256([]byte(secret))]
}

// Infos returns the non-secret view of every key, sorted by name.
func (s *Set) Infos() []Info {
	if s == nil {
		return []Info{}
	}
	out := make([]Info, 0, len(s.ordered))
	for _, k := range s.ordered {
		models := k.Models
		if models == nil {
			models = []string{}
		}
		out = append(out, Info{
			Name: k.Name, RPM: k.RPM, TokensPerDay: k.TokensPerDay, CostPerDay: k.CostPerDay,
			Models: models, Manage: k.Manage, Disabled: k.Disabled,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Credential returns the API key a request presents, and the header it came
// in: "Authorization: Bearer <key>" (what OpenAI SDKs send) or "X-API-Key".
func Credential(r *http.Request) (secret, header string) {
	if v := strings.TrimSpace(r.Header.Get("X-API-Key")); v != "" {
		return v, "X-API-Key"
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:]), "Authorization"
	}
	return "", ""
}

// Registry holds the current Set and swaps in a new one on Reload. A nil
// *Registry, or one built from an empty path, has keys disabled.
type Registry struct {
	path string
	cur  atomic.Pointer[Set]
}

// NewRegistry loads path. An empty path disables keys.
func NewRegistry(path string) (*Registry, error) {
	r := &Registry{path: path}
	if err := r.Reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// NewStatic wraps an already-parsed Set, for tests and embedding.
func NewStatic(s *Set) *Registry {
	r := &Registry{}
	r.cur.Store(s)
	return r
}

// Reload re-reads the keys file. On error the previous Set stays in force.
func (r *Registry) Reload() error {
	if r.path == "" {
		return nil
	}
	data, err := os.ReadFile(r.path)
	if err != nil {
		return fmt.Errorf("read keys file: %w", err)
	}
	s, err := Parse(data)
	if err != nil {
		return err
	}
	r.cur.Store(s)
	return nil
}

// Current returns the Set in force, or nil when keys are disabled.
func (r *Registry) Current() *Set {
	if r == nil {
		return nil
	}
	return r.cur.Load()
}

// Path returns the configured keys file path.
func (r *Registry) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}
