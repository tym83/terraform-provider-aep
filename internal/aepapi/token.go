package aepapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// DefaultTokenEnv is the environment variable read when no other token source
// is configured.
const DefaultTokenEnv = "AEP_OIDC_TOKEN"

// TokenSource yields the caller's OIDC access token. Sources are tried in
// order: inline token, token file, token command, environment variable. A
// command's token is cached until shortly before its expiry.
type TokenSource struct {
	Token   string
	File    string
	Command []string
	Env     string

	mu     sync.Mutex
	cached string
	exp    time.Time
	now    func() time.Time
}

// Configured reports whether any source could produce a token.
func (t *TokenSource) Configured() bool {
	return t.Token != "" || t.File != "" || len(t.Command) > 0 || os.Getenv(t.env()) != ""
}

func (t *TokenSource) env() string {
	if t.Env != "" {
		return t.Env
	}
	return DefaultTokenEnv
}

func (t *TokenSource) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Get returns a token.
func (t *TokenSource) Get(ctx context.Context) (string, error) {
	switch {
	case t.Token != "":
		return t.Token, nil
	case t.File != "":
		raw, err := os.ReadFile(t.File)
		if err != nil {
			return "", fmt.Errorf("oidc token_file: %w", err)
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", errors.New("oidc token_file is empty")
		}
		return tok, nil
	case len(t.Command) > 0:
		return t.fromCommand(ctx)
	}
	if v := strings.TrimSpace(os.Getenv(t.env())); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("no OIDC token: set %s, or oidc.token_file or oidc.token_command in the provider configuration", t.env())
}

func (t *TokenSource) fromCommand(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.cached != "" && t.clock().Before(t.exp) {
		return t.cached, nil
	}
	cmd := exec.CommandContext(ctx, t.Command[0], t.Command[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// stderr of token helpers can echo tokens; report only its size.
		return "", fmt.Errorf("oidc token_command %q failed: %v (stderr: %d bytes)", t.Command[0], err, stderr.Len())
	}
	tok, err := parseCommandOutput(stdout.Bytes())
	if err != nil {
		return "", err
	}
	exp := t.clock().Add(5 * time.Minute)
	if c, err := Claims(tok); err == nil && c.Exp > 0 {
		exp = time.Unix(c.Exp, 0).Add(-time.Minute)
	}
	t.cached, t.exp = tok, exp
	return tok, nil
}

// parseCommandOutput accepts a bare token or JSON carrying access_token,
// id_token or token (kubelogin's ExecCredential status.token is accepted too).
func parseCommandOutput(out []byte) (string, error) {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return "", errors.New("oidc token_command printed nothing")
	}
	if strings.HasPrefix(s, "{") {
		var m struct {
			AccessToken string `json:"access_token"`
			IDToken     string `json:"id_token"`
			Token       string `json:"token"`
			Status      struct {
				Token string `json:"token"`
			} `json:"status"`
		}
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			return "", errors.New("oidc token_command printed JSON that cannot be parsed")
		}
		for _, v := range []string{m.AccessToken, m.IDToken, m.Token, m.Status.Token} {
			if v != "" {
				return v, nil
			}
		}
		return "", errors.New("oidc token_command JSON has no access_token, id_token or token")
	}
	return s, nil
}

// TokenClaims is the subset of JWT claims the provider inspects. Signatures
// are verified by the AEP services, never here.
type TokenClaims struct {
	Subject           string `json:"sub"`
	Issuer            string `json:"iss"`
	PreferredUsername string `json:"preferred_username"`
	Exp               int64  `json:"exp"`
	Kubernetes        any    `json:"kubernetes.io"`
}

// Claims decodes the unverified payload of a JWT.
func Claims(token string) (*TokenClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("JWT payload is not base64url")
	}
	c := &TokenClaims{}
	if err := json.Unmarshal(raw, c); err != nil {
		return nil, errors.New("JWT payload is not JSON")
	}
	return c, nil
}

// ErrServiceAccount is returned for automation identities.
var ErrServiceAccount = errors.New("the OIDC token belongs to a service account; AEP change requests must be submitted with a human identity " +
	"(log in with your own account, for example through kubelogin or the OpenChoreo CLI client). Automation can propose production changes through the GitOps ProductionRelease flow instead")

// RequireHuman rejects tokens that are recognisably service accounts:
// Kubernetes service account tokens and Keycloak client-credentials tokens.
// The Change API enforces the same rule; checking early gives a clear error
// before anything is sent.
func RequireHuman(token string) error {
	c, err := Claims(token)
	if err != nil {
		// Opaque tokens are left to the server.
		return nil
	}
	for _, u := range []string{c.Subject, c.PreferredUsername} {
		if strings.HasPrefix(u, "system:serviceaccount:") || strings.HasPrefix(u, "service-account-") {
			return ErrServiceAccount
		}
	}
	if c.Issuer == "kubernetes/serviceaccount" || c.Kubernetes != nil {
		return ErrServiceAccount
	}
	return nil
}
