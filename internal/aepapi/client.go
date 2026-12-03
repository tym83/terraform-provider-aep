// Package aepapi is a client for the AEP Change API and read API. Both take
// the caller's own OIDC access token; the provider never uses a shared or
// automation identity for them.
package aepapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Error is a non-2xx response.
type Error struct {
	StatusCode int
	Message    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Message)
}

// IsNotFound reports a 404.
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.StatusCode == http.StatusNotFound
}

// StatusCode returns the HTTP status of err, or 0.
func StatusCode(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.StatusCode
	}
	return 0
}

// Client calls one AEP HTTP service.
type Client struct {
	BaseURL    string
	Tokens     *TokenSource
	HTTP       *http.Client
	MaxRetries int
	Backoff    time.Duration
	// HumanOnly rejects service account tokens before sending.
	HumanOnly bool
}

// HTTPClient builds an HTTP client trusting caPEM in addition to the system
// roots when given.
func HTTPClient(caPEM string, insecure bool, timeout time.Duration) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if caPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, errors.New("ca_certificate holds no PEM certificate")
		}
		tr.TLSClientConfig.RootCAs = pool
	}
	if insecure {
		tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // explicit opt-in for test stands
	}
	return &http.Client{Transport: tr, Timeout: timeout}, nil
}

// Do sends a request and decodes a JSON response into out. Requests are
// retried on network errors, 429 and 5xx when safe: GET always, POST only
// with an Idempotency-Key header.
func (c *Client) Do(ctx context.Context, method, path string, headers map[string]string, in, out any) error {
	if c.BaseURL == "" {
		return errors.New("the API URL is not configured")
	}
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	token, err := c.Tokens.Get(ctx)
	if err != nil {
		return err
	}
	if c.HumanOnly {
		if err := RequireHuman(token); err != nil {
			return err
		}
	}
	retryable := method == http.MethodGet || headers["Idempotency-Key"] != ""
	backoff := c.Backoff
	if backoff == 0 {
		backoff = time.Second
	}
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.BaseURL, "/")+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", "terraform-provider-aep")
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := hc.Do(req)
		var wait time.Duration
		if err == nil {
			raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			resp.Body.Close()
			if rerr != nil {
				err = rerr
			} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				if out != nil && len(raw) > 0 {
					return json.Unmarshal(raw, out)
				}
				return nil
			} else {
				apiErr := &Error{StatusCode: resp.StatusCode, Message: errorMessage(raw)}
				if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
					return apiErr
				}
				err = apiErr
				if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
					wait = time.Duration(s) * time.Second
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryable || attempt >= c.MaxRetries {
			return err
		}
		if wait == 0 {
			wait = backoff
			backoff *= 2
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

func errorMessage(raw []byte) string {
	var m struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &m) == nil {
		if m.Error != "" {
			return m.Error
		}
		if m.Message != "" {
			return m.Message
		}
	}
	s := strings.TrimSpace(string(raw))
	if len(s) > 512 {
		s = s[:512] + "…"
	}
	return s
}

// PathEscape escapes one path segment.
func PathEscape(s string) string { return url.PathEscape(s) }
