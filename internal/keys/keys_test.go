package keys

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const aliceKey = "alice-secret-key-0001"

func mustParse(t *testing.T, doc string) *Set {
	t.Helper()
	s, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return s
}

func TestParse_LookupByPlaintextAndHash(t *testing.T) {
	sum := sha256.Sum256([]byte("bob-secret-key-00002"))
	s := mustParse(t, `{"keys":[
		{"name":"alice","key":"`+aliceKey+`","rpm":5},
		{"name":"bob","key_sha256":"`+hex.EncodeToString(sum[:])+`"}]}`)

	if k := s.Lookup(aliceKey); k == nil || k.Name != "alice" || k.RPM != 5 {
		t.Fatalf("Lookup(alice) = %+v", k)
	}
	if k := s.Lookup("bob-secret-key-00002"); k == nil || k.Name != "bob" {
		t.Fatalf("Lookup(bob) = %+v", k)
	}
	if s.Lookup("nope-nope-nope-nope") != nil || s.Lookup("") != nil {
		t.Error("unknown or empty secret must not match")
	}
	for _, info := range s.Infos() {
		if strings.Contains(info.Name, "secret") {
			t.Errorf("Infos leaked a secret: %+v", info)
		}
	}
}

func TestParse_Rejects(t *testing.T) {
	cases := map[string]string{
		"short key":      `{"keys":[{"name":"a","key":"short"}]}`,
		"both secrets":   `{"keys":[{"name":"a","key":"` + aliceKey + `","key_sha256":"00"}]}`,
		"no secret":      `{"keys":[{"name":"a"}]}`,
		"bad hash":       `{"keys":[{"name":"a","key_sha256":"xyz"}]}`,
		"no name":        `{"keys":[{"key":"` + aliceKey + `"}]}`,
		"duplicate name": `{"keys":[{"name":"a","key":"` + aliceKey + `"},{"name":"a","key":"another-secret-key-1"}]}`,
		"same secret":    `{"keys":[{"name":"a","key":"` + aliceKey + `"},{"name":"b","key":"` + aliceKey + `"}]}`,
		"unknown field":  `{"keys":[{"name":"a","key":"` + aliceKey + `","rpn":5}]}`,
		"negative limit": `{"keys":[{"name":"a","key":"` + aliceKey + `","rpm":-1}]}`,
		"require, none":  `{"require_key":true,"keys":[]}`,
	}
	for name, doc := range cases {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestAllowsModel(t *testing.T) {
	s := mustParse(t, `{"keys":[
		{"name":"a","key":"`+aliceKey+`","models":["llama3","qwen3*"]},
		{"name":"b","key":"another-secret-key-1"}]}`)
	a := s.Lookup(aliceKey)
	for _, m := range []string{"llama3", "llama3:latest", "qwen3:8b", "qwen3"} {
		if !a.AllowsModel(m) {
			t.Errorf("model %q should be allowed", m)
		}
	}
	for _, m := range []string{"mistral", "llama3:70b", ""} {
		if a.AllowsModel(m) {
			t.Errorf("model %q should be refused", m)
		}
	}
	if !s.Lookup("another-secret-key-1").AllowsModel("anything") {
		t.Error("a key without a model list may use every model")
	}
}

func TestCredential(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer  tok-1 ")
	if s, h := Credential(r); s != "tok-1" || h != "Authorization" {
		t.Errorf("bearer: got %q from %q", s, h)
	}
	r.Header.Set("X-API-Key", "tok-2")
	if s, h := Credential(r); s != "tok-2" || h != "X-API-Key" {
		t.Errorf("x-api-key should win: got %q from %q", s, h)
	}
	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Basic abc")
	if s, _ := Credential(r); s != "" {
		t.Errorf("basic auth is not a key, got %q", s)
	}
}

func TestRegistry_ReloadKeepsOldOnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	write := func(doc string) {
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"keys":[{"name":"a","key":"` + aliceKey + `"}]}`)
	reg, err := NewRegistry(path)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	write(`{"keys":[{"name":"b","key":"another-secret-key-1"}]}`)
	if err := reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if reg.Current().Lookup("another-secret-key-1") == nil || reg.Current().Lookup(aliceKey) != nil {
		t.Fatal("reload did not swap in the new keys")
	}

	write(`{not json`)
	if err := reg.Reload(); err == nil {
		t.Fatal("expected a reload error")
	}
	if reg.Current().Lookup("another-secret-key-1") == nil {
		t.Error("a failed reload must keep the previous keys")
	}
}

func TestNilSetIsDisabled(t *testing.T) {
	var reg *Registry
	s := reg.Current()
	if s.Enabled() || s.RequireKey() || s.Lookup("x") != nil || len(s.Infos()) != 0 {
		t.Error("nil set must report keys disabled")
	}
	if r, err := NewRegistry(""); err != nil || r.Current().Enabled() {
		t.Errorf("empty path must disable keys, got %v", err)
	}
}
