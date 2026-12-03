// Package provider implements the Terraform provider for Aenix Enterprise
// Platform (AEP).
package provider

import (
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/tym83/terraform-provider-aep/internal/aepapi"
	"github.com/tym83/terraform-provider-aep/internal/kube"
)

var _ provider.Provider = &AEPProvider{}

// AEPProvider is the provider implementation.
type AEPProvider struct {
	version string
}

// New returns a provider factory.
func New(version string) func() provider.Provider {
	return func() provider.Provider { return &AEPProvider{version: version} }
}

func (p *AEPProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "aep"
	resp.Version = p.version
}

type kubeConnModel struct {
	ConfigPath           types.String `tfsdk:"config_path"`
	ConfigContext        types.String `tfsdk:"config_context"`
	Host                 types.String `tfsdk:"host"`
	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`
	Token                types.String `tfsdk:"token"`
	TokenFile            types.String `tfsdk:"token_file"`
	Insecure             types.Bool   `tfsdk:"insecure"`
	ForceConflicts       types.Bool   `tfsdk:"force_conflicts"`
}

type oidcModel struct {
	Token        types.String `tfsdk:"token"`
	TokenFile    types.String `tfsdk:"token_file"`
	TokenCommand types.List   `tfsdk:"token_command"`
	TokenEnv     types.String `tfsdk:"token_env"`
}

type providerModel struct {
	Kubernetes     *kubeConnModel `tfsdk:"kubernetes"`
	OpenChoreo     *kubeConnModel `tfsdk:"openchoreo"`
	ChangeAPIURL   types.String   `tfsdk:"change_api_url"`
	ReadAPIURL     types.String   `tfsdk:"read_api_url"`
	OIDC           *oidcModel     `tfsdk:"oidc"`
	CACertificate  types.String   `tfsdk:"ca_certificate"`
	Insecure       types.Bool     `tfsdk:"insecure_skip_tls_verify"`
	RequestTimeout types.String   `tfsdk:"request_timeout"`
	MaxRetries     types.Int64    `tfsdk:"max_retries"`
}

func kubeConnSchema(what, envPrefix string) schema.SingleNestedAttribute {
	return schema.SingleNestedAttribute{
		Optional: true,
		MarkdownDescription: "Connection to the " + what + ". Either `config_path` (a kubeconfig; exec credential plugins such as kubelogin work as with kubectl) " +
			"or `host` with `cluster_ca_certificate` and a token. Environment: `" + envPrefix + "CONFIG_PATH`, `" + envPrefix + "CONTEXT`, `" + envPrefix + "HOST`.",
		Attributes: map[string]schema.Attribute{
			"config_path":            schema.StringAttribute{Optional: true, MarkdownDescription: "Path to a kubeconfig file."},
			"config_context":         schema.StringAttribute{Optional: true, MarkdownDescription: "Context in the kubeconfig; defaults to its current context."},
			"host":                   schema.StringAttribute{Optional: true, MarkdownDescription: "API server URL. Overrides the kubeconfig server when both are set."},
			"cluster_ca_certificate": schema.StringAttribute{Optional: true, MarkdownDescription: "PEM CA bundle of the API server (with `host`)."},
			"token":                  schema.StringAttribute{Optional: true, Sensitive: true, MarkdownDescription: "Bearer token. Prefer `token_file` or an exec plugin in the kubeconfig so the token stays out of configuration."},
			"token_file":             schema.StringAttribute{Optional: true, MarkdownDescription: "File holding a bearer token; re-read when it changes."},
			"insecure":               schema.BoolAttribute{Optional: true, MarkdownDescription: "Skip TLS verification. Only for disposable test clusters."},
			"force_conflicts": schema.BoolAttribute{Optional: true, MarkdownDescription: "Take ownership of fields other field managers own when server-side apply reports a conflict. " +
				"Default `false`: conflicts are reported instead. Objects managed by Flux or the AEP operator are refused regardless."},
		},
	}
}

func (p *AEPProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The AEP provider manages Aenix Enterprise Platform declarations. Platform administrators manage " +
			"`Organization`, `ControlPlane`, `RateCard` and `ExternalCluster` objects through the management Kubernetes API. " +
			"Organization members manage OpenChoreo projects, components, resources and non-production release bindings on the " +
			"OpenChoreo control plane. Production changes are only submitted as `aep_change_request` receipts with the caller's own " +
			"OIDC identity, so the existing approval rules apply unchanged.",
		Attributes: map[string]schema.Attribute{
			"kubernetes":     kubeConnSchema("management Kubernetes cluster that runs AEP (Organization, ControlPlane, RateCard, ExternalCluster)", "AEP_KUBE_"),
			"openchoreo":     kubeConnSchema("Kubernetes API of the OpenChoreo control plane cluster (projects, components, resources, bindings; namespace = organization)", "AEP_OPENCHOREO_KUBE_"),
			"change_api_url": schema.StringAttribute{Optional: true, MarkdownDescription: "Base URL of the AEP Change API (without `/v1`). Environment: `AEP_CHANGE_API_URL`."},
			"read_api_url":   schema.StringAttribute{Optional: true, MarkdownDescription: "Base URL of the AEP read API (without `/v1`). Environment: `AEP_READ_API_URL`."},
			"oidc": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "The caller's OIDC access token for the Change and read APIs. Only human identities are accepted for change requests; " +
					"service account tokens are refused before anything is sent. Sources are tried in order: `token`, `token_file` (or `AEP_OIDC_TOKEN_FILE`), `token_command` (or `AEP_OIDC_TOKEN_COMMAND`, run with `/bin/sh -c`), then the environment variable `token_env` (default `AEP_OIDC_TOKEN`).",
				Attributes: map[string]schema.Attribute{
					"token":      schema.StringAttribute{Optional: true, Sensitive: true, MarkdownDescription: "Access token. Prefer the environment variable."},
					"token_file": schema.StringAttribute{Optional: true, MarkdownDescription: "File holding the access token, read on every request."},
					"token_command": schema.ListAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "Command printing a token or JSON with `access_token`, `id_token` or `token`, " +
						"for example `[\"kubectl\", \"oidc-login\", \"get-token\", \"--oidc-issuer-url=...\", \"--oidc-client-id=openchoreo-cli\"]`. The token is cached until shortly before it expires."},
					"token_env": schema.StringAttribute{Optional: true, MarkdownDescription: "Environment variable holding the token. Default `AEP_OIDC_TOKEN`."},
				},
			},
			"ca_certificate":           schema.StringAttribute{Optional: true, MarkdownDescription: "PEM CA bundle trusted for the Change and read APIs in addition to the system roots. Environment: `AEP_CA_CERT_FILE` (path)."},
			"insecure_skip_tls_verify": schema.BoolAttribute{Optional: true, MarkdownDescription: "Skip TLS verification for the Change and read APIs. Only for disposable test stands."},
			"request_timeout":          schema.StringAttribute{Optional: true, MarkdownDescription: "Timeout of one API request, as a Go duration. Default `30s`."},
			"max_retries":              schema.Int64Attribute{Optional: true, MarkdownDescription: "Retries of transient failures (network errors, 429, 5xx) for idempotent requests. Default `3`."},
		},
	}
}

func envOr(v types.String, env ...string) string {
	if !v.IsNull() && !v.IsUnknown() && v.ValueString() != "" {
		return v.ValueString()
	}
	for _, e := range env {
		if s := os.Getenv(e); s != "" {
			return s
		}
	}
	return ""
}

func kubeConn(m *kubeConnModel, prefix string, fallbackEnv ...string) (kube.Conn, bool) {
	if m == nil {
		m = &kubeConnModel{}
	}
	c := kube.Conn{
		ConfigPath:    envOr(m.ConfigPath, append([]string{prefix + "CONFIG_PATH"}, fallbackEnv...)...),
		ConfigContext: envOr(m.ConfigContext, prefix+"CONTEXT"),
		Host:          envOr(m.Host, prefix+"HOST"),
		CACertificate: m.ClusterCACertificate.ValueString(),
		Token:         m.Token.ValueString(),
		TokenFile:     envOr(m.TokenFile, prefix+"TOKEN_FILE"),
		Insecure:      m.Insecure.ValueBool(),
	}
	if strings.HasPrefix(c.ConfigPath, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			c.ConfigPath = home + c.ConfigPath[1:]
		}
	}
	return c, m.ForceConflicts.ValueBool()
}

func (p *AEPProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var m providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout := 30 * time.Second
	if s := m.RequestTimeout.ValueString(); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			resp.Diagnostics.AddAttributeError(path.Root("request_timeout"), "Invalid request_timeout", "Expected a positive Go duration such as 30s.")
			return
		}
		timeout = d
	}
	retries := 3
	if !m.MaxRetries.IsNull() && !m.MaxRetries.IsUnknown() {
		if m.MaxRetries.ValueInt64() < 0 || m.MaxRetries.ValueInt64() > 20 {
			resp.Diagnostics.AddAttributeError(path.Root("max_retries"), "Invalid max_retries", "Expected 0 to 20.")
			return
		}
		retries = int(m.MaxRetries.ValueInt64())
	}

	c := &Clients{MaxRetries: retries}
	c.mgmtConn, c.mgmtForce = kubeConn(m.Kubernetes, "AEP_KUBE_", "KUBE_CONFIG_PATH")
	c.mgmtConn.Timeout = timeout
	c.ocConn, c.ocForce = kubeConn(m.OpenChoreo, "AEP_OPENCHOREO_KUBE_")
	c.ocConn.Timeout = timeout

	tokens := &aepapi.TokenSource{}
	if m.OIDC != nil {
		tokens.Token = m.OIDC.Token.ValueString()
		tokens.File = m.OIDC.TokenFile.ValueString()
		tokens.Env = m.OIDC.TokenEnv.ValueString()
		if !m.OIDC.TokenCommand.IsNull() && !m.OIDC.TokenCommand.IsUnknown() {
			resp.Diagnostics.Append(m.OIDC.TokenCommand.ElementsAs(ctx, &tokens.Command, false)...)
		}
	}
	if tokens.File == "" {
		tokens.File = os.Getenv("AEP_OIDC_TOKEN_FILE")
	}
	if len(tokens.Command) == 0 && tokens.Token == "" && tokens.File == "" {
		if cmd := os.Getenv("AEP_OIDC_TOKEN_COMMAND"); cmd != "" {
			tokens.Command = []string{"/bin/sh", "-c", cmd}
		}
	}
	ca := m.CACertificate.ValueString()
	if ca == "" {
		if f := os.Getenv("AEP_CA_CERT_FILE"); f != "" {
			raw, err := os.ReadFile(f)
			if err != nil {
				resp.Diagnostics.AddError("Cannot read AEP_CA_CERT_FILE", err.Error())
				return
			}
			ca = string(raw)
		}
	}
	hc, err := aepapi.HTTPClient(ca, m.Insecure.ValueBool(), timeout)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("ca_certificate"), "Invalid ca_certificate", err.Error())
		return
	}
	if u := envOr(m.ChangeAPIURL, "AEP_CHANGE_API_URL"); u != "" {
		c.Changes = &aepapi.Changes{Client: &aepapi.Client{BaseURL: u, Tokens: tokens, HTTP: hc, MaxRetries: retries, HumanOnly: true}}
	}
	if u := envOr(m.ReadAPIURL, "AEP_READ_API_URL"); u != "" {
		c.Read = &aepapi.Read{Client: &aepapi.Client{BaseURL: u, Tokens: tokens, HTTP: hc, MaxRetries: retries}}
	}
	if testClientsHook != nil {
		testClientsHook(c)
	}
	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *AEPProvider) Resources(context.Context) []func() resource.Resource {
	out := []func() resource.Resource{}
	for _, d := range kubeKinds() {
		d := d
		out = append(out, func() resource.Resource { return &kubeResource{def: d} })
	}
	return append(out, NewChangeRequestResource)
}

func (p *AEPProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewOrganizationDataSource,
		NewEnvironmentsDataSource,
		NewServicesDataSource,
		NewComplianceDataSource,
		NewChangeRequestDataSource,
		NewMeDataSource,
	}
}

// testClientsHook lets tests inject fake API clients.
var testClientsHook func(*Clients)

// Cluster selects which Kubernetes API a kind lives on.
type Cluster int

const (
	// Management is the Cozystack management cluster running AEP.
	Management Cluster = iota
	// OpenChoreo is the OpenChoreo control plane cluster.
	OpenChoreo
)

// Clients holds lazily created API clients.
type Clients struct {
	MaxRetries int

	mgmtConn, ocConn   kube.Conn
	mgmtForce, ocForce bool

	once    [2]sync.Once
	kube    [2]kube.API
	kubeErr [2]error

	Changes *aepapi.Changes
	Read    *aepapi.Read
}

// SetKube injects a cluster client (tests).
func (c *Clients) SetKube(cl Cluster, api kube.API, force bool) {
	c.once[cl].Do(func() {})
	c.kube[cl] = api
	if cl == Management {
		c.mgmtForce = force
	} else {
		c.ocForce = force
	}
}

// Kube returns the client of a cluster and whether conflicts are forced.
func (c *Clients) Kube(cl Cluster) (kube.API, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	c.once[cl].Do(func() {
		conn := c.mgmtConn
		if cl == OpenChoreo {
			conn = c.ocConn
		}
		if !conn.Configured() {
			return
		}
		c.kube[cl], c.kubeErr[cl] = kube.New(conn, c.MaxRetries)
	})
	name, block := "management Kubernetes", "kubernetes"
	force := c.mgmtForce
	if cl == OpenChoreo {
		name, block, force = "OpenChoreo control plane", "openchoreo", c.ocForce
	}
	if c.kubeErr[cl] != nil {
		diags.AddError("Cannot configure the "+name+" connection", c.kubeErr[cl].Error())
		return nil, false, diags
	}
	if c.kube[cl] == nil {
		diags.AddError("The "+name+" connection is not configured",
			"Set the provider's `"+block+"` attribute (config_path or host), or the matching environment variables.")
		return nil, false, diags
	}
	return c.kube[cl], force, diags
}

func clientsFrom(data any, diags *diag.Diagnostics) *Clients {
	if data == nil {
		return nil
	}
	c, ok := data.(*Clients)
	if !ok {
		diags.AddError("Unexpected provider data", "This is a provider bug.")
		return nil
	}
	return c
}
