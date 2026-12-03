// Package kube talks to a Kubernetes API server with server-side apply under
// a dedicated field manager, and decides whether an object may be owned by
// Terraform at all.
package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// FieldManager is the server-side apply field manager of every write.
const FieldManager = "terraform-provider-aep"

// Conn describes how to reach one Kubernetes API server.
type Conn struct {
	ConfigPath    string
	ConfigContext string
	Host          string
	CACertificate string
	Token         string
	TokenFile     string
	Insecure      bool
	Timeout       time.Duration
}

// Configured reports whether any connection setting was given.
func (c Conn) Configured() bool {
	return c.ConfigPath != "" || c.Host != ""
}

// RESTConfig builds a client configuration. A kubeconfig path wins; its
// context may be overridden. Exec credential plugins (for example kubelogin
// for OIDC) work as with kubectl.
func (c Conn) RESTConfig() (*rest.Config, error) {
	var cfg *rest.Config
	var err error
	switch {
	case c.ConfigPath != "":
		rules := &clientcmd.ClientConfigLoadingRules{ExplicitPath: c.ConfigPath}
		overrides := &clientcmd.ConfigOverrides{CurrentContext: c.ConfigContext}
		if c.Host != "" {
			overrides.ClusterInfo.Server = c.Host
		}
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
		if err != nil {
			return nil, err
		}
	case c.Host != "":
		cfg = &rest.Config{Host: c.Host}
		cfg.TLSClientConfig.CAData = []byte(c.CACertificate)
	default:
		return nil, errors.New("neither config_path nor host is set")
	}
	if c.Token != "" {
		cfg.BearerToken = c.Token
	}
	if c.TokenFile != "" {
		if _, err := os.Stat(c.TokenFile); err != nil {
			return nil, fmt.Errorf("token_file: %w", err)
		}
		cfg.BearerTokenFile = c.TokenFile
	}
	if c.Insecure {
		cfg.TLSClientConfig.Insecure = true
		cfg.TLSClientConfig.CAData = nil
		cfg.TLSClientConfig.CAFile = ""
	}
	if c.Timeout > 0 {
		cfg.Timeout = c.Timeout
	}
	cfg.UserAgent = "terraform-provider-aep"
	return cfg, nil
}

// API is what resources need from a cluster.
type API interface {
	// Get returns the object or nil when it does not exist.
	Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	// Apply server-side applies obj under FieldManager.
	Apply(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured, force bool) (*unstructured.Unstructured, error)
	// Delete deletes the object; a missing object is not an error.
	Delete(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) error
}

// Client implements API over a dynamic client with bounded retries of
// transient failures.
type Client struct {
	Dynamic    dynamic.Interface
	MaxRetries int
	Backoff    time.Duration
}

// New returns a client for conn.
func New(conn Conn, maxRetries int) (*Client, error) {
	cfg, err := conn.RESTConfig()
	if err != nil {
		return nil, err
	}
	d, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{Dynamic: d, MaxRetries: maxRetries, Backoff: time.Second}, nil
}

func (c *Client) ri(gvr schema.GroupVersionResource, namespace string) dynamic.ResourceInterface {
	if namespace == "" {
		return c.Dynamic.Resource(gvr)
	}
	return c.Dynamic.Resource(gvr).Namespace(namespace)
}

// Transient reports whether retrying may succeed.
func Transient(err error) bool {
	return apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) || apierrors.IsUnexpectedServerError(err)
}

func (c *Client) retry(ctx context.Context, f func() error) error {
	backoff := c.Backoff
	if backoff == 0 {
		backoff = time.Second
	}
	var err error
	for attempt := 0; ; attempt++ {
		err = f()
		if err == nil || !Transient(err) || attempt >= c.MaxRetries {
			return err
		}
		if d, ok := apierrors.SuggestsClientDelay(err); ok && d > 0 {
			backoff = time.Duration(d) * time.Second
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

func (c *Client) Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	var out *unstructured.Unstructured
	err := c.retry(ctx, func() error {
		o, err := c.ri(gvr, namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			out = nil
			return nil
		}
		out = o
		return err
	})
	return out, err
}

func (c *Client) Apply(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured, force bool) (*unstructured.Unstructured, error) {
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return nil, err
	}
	var out *unstructured.Unstructured
	err = c.retry(ctx, func() error {
		f := force
		o, err := c.ri(gvr, obj.GetNamespace()).Patch(ctx, obj.GetName(), types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: FieldManager, Force: &f})
		out = o
		return err
	})
	return out, err
}

func (c *Client) Delete(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) error {
	return c.retry(ctx, func() error {
		policy := metav1.DeletePropagationBackground
		err := c.ri(gvr, namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &policy})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
}

// ConflictMessage explains a server-side apply conflict.
func ConflictMessage(err error) string {
	if !apierrors.IsConflict(err) {
		return ""
	}
	return "Another field manager owns fields this configuration sets: " + err.Error() +
		"\n\nThe provider does not take fields from other managers silently. Remove the fields from the configuration, " +
		"stop the other writer, or set force_conflicts = true in the provider's connection block if Terraform is meant to become the owner."
}
