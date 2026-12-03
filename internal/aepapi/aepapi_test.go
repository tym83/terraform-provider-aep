package aepapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func jwt(claims map[string]any) string {
	raw, _ := json.Marshal(claims)
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func TestRequireHuman(t *testing.T) {
	for name, c := range map[string]struct {
		claims map[string]any
		human  bool
	}{
		"user":       {map[string]any{"sub": "abc", "preferred_username": "alice"}, true},
		"keycloak":   {map[string]any{"sub": "abc", "preferred_username": "service-account-ci"}, false},
		"kubernetes": {map[string]any{"sub": "system:serviceaccount:ci:deployer"}, false},
		"k8s claim":  {map[string]any{"sub": "x", "kubernetes.io": map[string]any{"namespace": "ci"}}, false},
	} {
		err := RequireHuman(jwt(c.claims))
		if (err == nil) != c.human {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if RequireHuman("opaque-token") != nil {
		t.Error("opaque tokens are left to the server")
	}
}

func TestTokenSources(t *testing.T) {
	t.Setenv("AEP_TEST_TOKEN", " env-token ")
	ts := &TokenSource{Env: "AEP_TEST_TOKEN"}
	if tok, err := ts.Get(context.Background()); err != nil || tok != "env-token" {
		t.Fatalf("env: %q %v", tok, err)
	}
	f := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(f, []byte("file-token\n"), 0o600)
	ts = &TokenSource{File: f, Env: "AEP_TEST_TOKEN"}
	if tok, _ := ts.Get(context.Background()); tok != "file-token" {
		t.Fatalf("file: %q", tok)
	}
	exp := time.Now().Add(time.Hour).Unix()
	tok := jwt(map[string]any{"sub": "alice", "exp": exp})
	ts = &TokenSource{Command: []string{"/bin/sh", "-c", `printf '{"access_token":"` + tok + `"}'`}}
	if got, err := ts.Get(context.Background()); err != nil || got != tok {
		t.Fatalf("command: %v", err)
	}
	if ts.exp.Unix() != exp-60 {
		t.Fatal("command token must be cached until shortly before expiry")
	}
	ts = &TokenSource{Env: "AEP_TEST_UNSET_TOKEN"}
	if _, err := ts.Get(context.Background()); err == nil {
		t.Fatal("missing token must fail")
	}
}

func TestRetries(t *testing.T) {
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.Method]++
		if calls[r.Method] == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"username":"alice","organizations":[]}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: &TokenSource{Token: "t"}, MaxRetries: 2, Backoff: time.Millisecond}
	if me, err := (Read{c}).Me(context.Background()); err != nil || me.Username != "alice" || calls["GET"] != 2 {
		t.Fatalf("GET retry: %v %d", err, calls["GET"])
	}
	// POST without an idempotency key is never retried.
	if err := c.Do(context.Background(), http.MethodPost, "/x", nil, map[string]any{}, nil); StatusCode(err) != 503 || calls["POST"] != 1 {
		t.Fatalf("POST without key: %v %d", err, calls["POST"])
	}
	calls = map[string]int{}
	if _, err := (Changes{c}).Submit(context.Background(), "k", CreateChange{Organization: "acme"}); err != nil || calls["POST"] != 2 {
		t.Fatalf("POST with key: %v %d", err, calls["POST"])
	}
}

func TestIdempotencyKeyStable(t *testing.T) {
	a := CreateChange{Organization: "acme", Operation: "promote", Desired: json.RawMessage(`{ "releaseName": "r1" }`)}
	b := CreateChange{Organization: "acme", Operation: "promote", Desired: json.RawMessage(`{"releaseName":"r1"}`)}
	if a.IdempotencyKey() != b.IdempotencyKey() {
		t.Fatal("formatting must not change the key")
	}
	b.Justification = "other"
	if a.IdempotencyKey() == b.IdempotencyKey() {
		t.Fatal("different requests need different keys")
	}
}
