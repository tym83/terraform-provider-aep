package provider

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tym83/terraform-provider-aep/internal/crdschema"
)

func orgSpec() map[string]any {
	return map[string]any{
		"displayName": "Acme",
		"profile":     "standard",
		"quotas":      map[string]any{"cpu": "64", "memory": "256Gi"},
		"environments": []any{
			map[string]any{"name": "dev", "tier": "nonprod", "changeModel": "none"},
			map[string]any{"name": "stage", "tier": "nonprod", "changeModel": "required"},
			map[string]any{"name": "prod", "tier": "prod", "changeModel": "required"},
		},
		"tiers": map[string]any{
			"nonprod": map[string]any{
				"cluster":  map[string]any{"version": "v1.35", "nodeGroups": map[string]any{"md0": map[string]any{"minReplicas": int64(1), "maxReplicas": int64(3), "instanceType": "u1.large"}}},
				"services": map[string]any{"allowedKinds": []any{"Postgres", "Redis"}},
			},
		},
	}
}

func TestProviderSchemas(t *testing.T) {
	h := newHarness(t, nil)
	for _, r := range []string{"organization", "control_plane", "rate_card", "external_cluster", "project", "component", "resource", "release_binding", "resource_release_binding", "change_request"} {
		if h.schemas["aep_"+r] == nil {
			t.Errorf("missing resource aep_%s", r)
		}
	}
	for _, d := range []string{"organization", "environments", "services", "compliance", "change_request", "me"} {
		if h.ds["aep_"+d] == nil {
			t.Errorf("missing data source aep_%s", d)
		}
	}
}

func TestOrganizationLifecycle(t *testing.T) {
	mgmt := newFakeKube()
	// A server default the configuration never sets must not show as drift.
	mgmt.defaults = func(kind string, spec map[string]any) {
		if kind == "Organization" {
			if _, ok := spec["policy"]; !ok {
				spec["policy"] = map[string]any{"mode": "audit"}
			}
		}
	}
	h := newHarness(t, func(c *Clients) { c.SetKube(Management, mgmt, false) })
	const typ = "aep_organization"
	cfg := h.config(typ, orgSpec(), map[string]any{"name": "acme", "labels": map[string]string{"team": "platform"}})
	st := h.create(typ, cfg)
	if strAttr(st, "id") != "acme" || strAttr(st, "uid") == "" {
		t.Fatalf("unexpected state id=%q uid=%q", strAttr(st, "id"), strAttr(st, "uid"))
	}
	var dp bool
	_ = attrOf(st, "deletion_protection").As(&dp)
	if !dp {
		t.Fatal("deletion_protection must default to true")
	}

	// Someone else labels the object; Terraform shows only its own labels.
	g := gvr(crdschema.Lookup(aepGroup, "Organization"))
	o, _ := mgmt.Get(t.Context(), g, "", "acme")
	l := o.GetLabels()
	l["other"] = "x"
	o.SetLabels(l)
	mgmt.put(g, o)

	read, _, diags := h.read(typ, st, nil)
	failDiags(t, "read", diags)
	if !attrOf(read, "policy").IsNull() {
		t.Fatal("server default leaked into state")
	}
	p := h.plan(typ, read, cfg)
	failDiags(t, "plan", p.diags)
	if !p.planned.Equal(read) {
		diff, _ := p.planned.Diff(read)
		t.Fatalf("expected no changes after refresh, got %v", diff)
	}

	// Immutable profile: replacement is planned and blocked by deletion protection.
	spec := orgSpec()
	spec["profile"] = "regulated"
	changed := h.config(typ, spec, map[string]any{"name": "acme", "labels": map[string]string{"team": "platform"}})
	p = h.plan(typ, read, changed)
	if !hasError(p.diags, "Change requires replacement, but deletion protection is enabled") {
		t.Fatalf("expected replacement to be refused, got %+v", p.diags)
	}

	// Destroy is refused at plan time.
	p = h.plan(typ, read, tftypes.NewValue(h.schemas[typ].ValueType(), nil))
	if !hasError(p.diags, "Deletion protection is enabled") {
		t.Fatalf("expected destroy to be refused, got %+v", p.diags)
	}

	// An in-place update (display name) applies.
	spec = orgSpec()
	spec["displayName"] = "Acme Corp"
	upd := h.config(typ, spec, map[string]any{"name": "acme", "labels": map[string]string{"team": "platform"}, "deletion_protection": false})
	p = h.plan(typ, read, upd)
	failDiags(t, "plan update", p.diags)
	if len(p.replace) != 0 {
		t.Fatalf("display name must update in place, replace=%v", p.replace)
	}
	st, diags = h.apply(typ, read, p.planned, upd, p.private)
	failDiags(t, "apply update", diags)
	o, _ = mgmt.Get(t.Context(), g, "", "acme")
	if v, _, _ := unstructured.NestedString(o.Object, "spec", "displayName"); v != "Acme Corp" {
		t.Fatalf("displayName = %q", v)
	}

	// With protection off, destroy deletes the object.
	p = h.plan(typ, st, tftypes.NewValue(h.schemas[typ].ValueType(), nil))
	failDiags(t, "plan destroy", p.diags)
	_, diags = h.apply(typ, st, p.planned, tftypes.NewValue(h.schemas[typ].ValueType(), nil), nil)
	failDiags(t, "destroy", diags)
	if o, _ := mgmt.Get(t.Context(), g, "", "acme"); o != nil {
		t.Fatal("object not deleted")
	}
}

func TestFluxOwnedObjectsAreRefused(t *testing.T) {
	mgmt := newFakeKube()
	g := gvr(crdschema.Lookup(aepGroup, "Organization"))
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "aep.aenix.io/v1alpha1", "kind": "Organization", "metadata": map[string]any{"name": "acme"}, "spec": orgSpec()}}
	u.SetLabels(map[string]string{"kustomize.toolkit.fluxcd.io/name": "aep-organizations", "kustomize.toolkit.fluxcd.io/namespace": "aep-gitops"})
	mgmt.put(g, u)
	h := newHarness(t, func(c *Clients) { c.SetKube(Management, mgmt, false) })

	st, priv, diags := h.importState("aep_organization", "acme")
	failDiags(t, "import", diags)
	_, _, diags = h.read("aep_organization", st, priv)
	if !hasError(diags, "Object is managed by GitOps or the AEP operator") {
		t.Fatalf("expected refusal on import, got %+v", diags)
	}

	cfg := h.config("aep_organization", orgSpec(), map[string]any{"name": "acme"})
	p := h.plan("aep_organization", tftypes.Value{}, cfg)
	failDiags(t, "plan", p.diags)
	_, diags = h.apply("aep_organization", tftypes.Value{}, p.planned, cfg, p.private)
	if !hasError(diags, "Object is managed by GitOps or the AEP operator") {
		t.Fatalf("expected refusal on create, got %+v", diags)
	}
	if mgmt.applies != 0 {
		t.Fatal("refused object was written")
	}
}

func TestImportAndOpaqueParameters(t *testing.T) {
	oc := newFakeKube()
	// The server adds defaults inside free-form parameters.
	oc.defaults = func(kind string, spec map[string]any) {
		if p, ok := spec["parameters"].(map[string]any); ok {
			p["defaultedByServer"] = true
		}
	}
	h := newHarness(t, func(c *Clients) { c.SetKube(OpenChoreo, oc, false) })
	const typ = "aep_resource"
	spec := map[string]any{
		"owner":      map[string]any{"projectName": "payments"},
		"type":       map[string]any{"kind": "ClusterResourceType", "name": "cozystack-postgres"},
		"parameters": map[string]any{"version": "v17", "database": "orders"},
	}
	cfg := h.config(typ, spec, map[string]any{"name": "orders-db", "organization": "acme"})
	// Use a differently formatted but equal JSON string in configuration.
	var m map[string]tftypes.Value
	_ = cfg.As(&m)
	m["parameters"] = tftypes.NewValue(tftypes.String, `{ "database": "orders",  "version": "v17" }`)
	cfg = tftypes.NewValue(cfg.Type(), m)

	st := h.create(typ, cfg)
	if strAttr(st, "id") != "acme/orders-db" {
		t.Fatalf("id = %q", strAttr(st, "id"))
	}
	read, _, diags := h.read(typ, st, nil)
	failDiags(t, "read", diags)
	if strAttr(read, "parameters") != `{ "database": "orders",  "version": "v17" }` {
		t.Fatalf("opaque parameters rewritten: %s", strAttr(read, "parameters"))
	}
	p := h.plan(typ, read, cfg)
	failDiags(t, "plan", p.diags)
	if !p.planned.Equal(read) {
		t.Fatal("perpetual diff on opaque parameters")
	}

	// Import the same object into fresh state: everything comes from the server.
	imp, priv, diags := h.importState(typ, "acme/orders-db")
	failDiags(t, "import", diags)
	imp, _, diags = h.read(typ, imp, priv)
	failDiags(t, "read import", diags)
	if strAttr(imp, "organization") != "acme" || strAttr(imp, "uid") != strAttr(st, "uid") {
		t.Fatal("import did not resolve the object")
	}
	var params map[string]any
	_ = json.Unmarshal([]byte(strAttr(imp, "parameters")), &params)
	if params["database"] != "orders" || params["defaultedByServer"] != true {
		t.Fatalf("imported parameters = %v", params)
	}
	if _, _, diags := h.importState(typ, "orders-db"); !hasError(diags, "Invalid import ID") {
		t.Fatal("expected namespace/name import ID to be required")
	}
}

func TestBindingsRefuseProtectedEnvironments(t *testing.T) {
	mgmt, oc := newFakeKube(), newFakeKube()
	mgmt.put(gvr(crdschema.Lookup(aepGroup, "Organization")), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "aep.aenix.io/v1alpha1", "kind": "Organization", "metadata": map[string]any{"name": "acme"}, "spec": orgSpec(),
	}})
	h := newHarness(t, func(c *Clients) {
		c.SetKube(Management, mgmt, false)
		c.SetKube(OpenChoreo, oc, false)
	})
	const typ = "aep_release_binding"
	for _, env := range []string{"stage", "prod"} {
		cfg := h.config(typ, map[string]any{
			"owner":       map[string]any{"projectName": "payments", "componentName": "checkout"},
			"environment": env, "releaseName": "checkout-1",
		}, map[string]any{"name": "checkout-" + env, "organization": "acme"})
		p := h.plan(typ, tftypes.Value{}, cfg)
		if !hasError(p.diags, "Protected environment") {
			t.Fatalf("%s: expected protected environment refusal, got %+v", env, p.diags)
		}
	}
	cfg := h.config(typ, map[string]any{
		"owner":       map[string]any{"projectName": "payments", "componentName": "checkout"},
		"environment": "dev", "releaseName": "checkout-1",
		"componentTypeEnvironmentConfigs": map[string]any{"replicas": int64(2)},
	}, map[string]any{"name": "checkout-dev", "organization": "acme"})
	st := h.create(typ, cfg)
	if strAttr(st, "environment") != "dev" {
		t.Fatal("binding not created")
	}
	// Without a management connection the OpenChoreo Environment decides.
	oc.put(gvr(crdschema.Lookup(ocGroup, "Environment")), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "openchoreo.dev/v1alpha1", "kind": "Environment",
		"metadata": map[string]any{"name": "prod", "namespace": "acme"}, "spec": map[string]any{"isProduction": true},
	}})
	h2 := newHarness(t, func(c *Clients) { c.SetKube(OpenChoreo, oc, false) })
	cfg = h2.config(typ, map[string]any{
		"owner":       map[string]any{"projectName": "payments", "componentName": "checkout"},
		"environment": "prod",
	}, map[string]any{"name": "checkout-prod", "organization": "acme"})
	if p := h2.plan(typ, tftypes.Value{}, cfg); !hasError(p.diags, "Protected environment") {
		t.Fatalf("expected refusal from Environment.isProduction, got %+v", p.diags)
	}
}

func TestExternalClusterDefaultNamespace(t *testing.T) {
	mgmt := newFakeKube()
	h := newHarness(t, func(c *Clients) { c.SetKube(Management, mgmt, false) })
	cfg := h.config("aep_external_cluster", map[string]any{
		"gatewayHost": "gw.example.org", "organization": "acme", "tier": "nonprod", "environment": "edge",
		"trustLevel": "standard", "provider": "aws", "distro": "eks", "changeRequestRef": "chg-1",
		"clusterProfileRef": map[string]any{"apiVersion": "multicluster.x-k8s.io/v1alpha1", "namespace": "fleet", "name": "edge-1"},
	}, map[string]any{"name": "edge-1"})
	st := h.create("aep_external_cluster", cfg)
	if strAttr(st, "namespace") != "tenant-acme" || strAttr(st, "id") != "tenant-acme/edge-1" {
		t.Fatalf("namespace=%q id=%q", strAttr(st, "namespace"), strAttr(st, "id"))
	}
	// Changing an assignment field forces replacement.
	read, _, _ := h.read("aep_external_cluster", st, nil)
	cfg2 := h.config("aep_external_cluster", map[string]any{
		"gatewayHost": "gw.example.org", "organization": "acme", "tier": "nonprod", "environment": "edge",
		"trustLevel": "regulated", "provider": "aws", "distro": "eks", "changeRequestRef": "chg-1",
		"clusterProfileRef": map[string]any{"apiVersion": "multicluster.x-k8s.io/v1alpha1", "namespace": "fleet", "name": "edge-1"},
	}, map[string]any{"name": "edge-1"})
	p := h.plan("aep_external_cluster", read, cfg2)
	failDiags(t, "plan", p.diags)
	if len(p.replace) == 0 {
		t.Fatal("trust level change must force replacement")
	}
}

func TestMissingConnection(t *testing.T) {
	h := newHarness(t, nil)
	cfg := h.config("aep_project", map[string]any{
		"deploymentPipelineRef": map[string]any{"name": "default"},
		"type":                  map[string]any{"kind": "ClusterProjectType", "name": "default"},
	}, map[string]any{"name": "payments", "organization": "acme"})
	p := h.plan("aep_project", tftypes.Value{}, cfg)
	failDiags(t, "plan", p.diags)
	_, diags := h.apply("aep_project", tftypes.Value{}, p.planned, cfg, p.private)
	if !hasError(diags, "The OpenChoreo control plane connection is not configured") {
		t.Fatalf("got %+v", diags)
	}
}

func TestValidateOrganizationEnvironments(t *testing.T) {
	prior := map[string]any{"environments": []any{
		map[string]any{"name": "dev", "tier": "nonprod", "changeModel": "none"},
		map[string]any{"name": "edge", "tier": "nonprod", "changeModel": "none", "dataPlane": map[string]any{"external": "edge-1"}},
	}}
	cases := map[string]struct {
		envs []any
		want string
	}{
		"remove external": {[]any{map[string]any{"name": "dev", "tier": "nonprod", "changeModel": "none"}}, "External environment cannot be removed"},
		"retier external": {[]any{map[string]any{"name": "edge", "tier": "prod", "changeModel": "required", "dataPlane": map[string]any{"external": "edge-1"}}}, "External environment assignment is immutable"},
		"switch plane":    {[]any{map[string]any{"name": "dev", "tier": "nonprod", "changeModel": "none", "dataPlane": map[string]any{"external": "x"}}, prior["environments"].([]any)[1]}, "Environment data plane selection is immutable"},
		"add env":         {append(append([]any{}, prior["environments"].([]any)...), map[string]any{"name": "qa", "tier": "nonprod", "changeModel": "none"}), ""},
	}
	for name, c := range cases {
		var d diag.Diagnostics
		validateOrganizationEnvironments(prior, map[string]any{"environments": c.envs}, &d)
		got := ""
		if d.HasError() {
			got = d.Errors()[0].Summary()
		}
		if got != c.want {
			t.Errorf("%s: got %q, want %q", name, got, c.want)
		}
	}
}

// fakeChangeAPI records requests and serves one change.
type fakeChangeAPI struct {
	mu    sync.Mutex
	keys  []string
	phase string
	posts int
}

func (f *fakeChangeAPI) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(401)
			return
		}
		view := func(spec map[string]any) map[string]any {
			return map[string]any{"id": "acme/chg-1", "request": map[string]any{
				"metadata": map[string]any{"name": "chg-1", "namespace": "tenant-acme", "uid": "u1", "annotations": map[string]any{"aep.aenix.io/idempotency-key": "k"}},
				"spec":     spec,
				"status":   map[string]any{"phase": f.phase, "approvals": []any{}},
			}}
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/changes":
			f.posts++
			f.keys = append(f.keys, r.Header.Get("Idempotency-Key"))
			raw, _ := io.ReadAll(r.Body)
			var spec map[string]any
			_ = json.Unmarshal(raw, &spec)
			spec["requester"] = "alice"
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(view(spec))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/changes/acme/chg-1":
			_ = json.NewEncoder(w).Encode(view(map[string]any{
				"organization": "acme", "operation": "promote", "model": "normal", "requester": "alice",
				"target":  map[string]any{"kind": "Component", "name": "checkout", "project": "payments", "environment": "prod"},
				"desired": map[string]any{"releaseName": "checkout-7f9c2d1"}, "justification": "release 1.2",
			}))
		default:
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"change not found"}`))
		}
	})
}

func jwt(claims map[string]any) string {
	raw, _ := json.Marshal(claims)
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

func changeConfig(h *harness, wait string, op string) tftypes.Value {
	top := map[string]any{
		"organization":  "acme",
		"operation":     op,
		"model":         "normal",
		"target":        map[string]any{"kind": "Component", "name": "checkout", "project": "payments", "environment": "prod"},
		"desired":       tftypes.NewValue(tftypes.String, `{"releaseName":"checkout-7f9c2d1"}`),
		"justification": "release 1.2",
	}
	if wait != "" {
		top["wait_for"] = wait
	}
	return h.config("aep_change_request", nil, top)
}

func TestChangeRequestReceipt(t *testing.T) {
	api := &fakeChangeAPI{phase: "Pending"}
	srv := httptest.NewServer(api.handler(t))
	defer srv.Close()
	h := newHarness(t, func(c *Clients) {
		c.Changes = changeAPI(jwt(map[string]any{"sub": "alice", "preferred_username": "alice"}), srv.URL)
	})
	const typ = "aep_change_request"
	cfg := changeConfig(h, "", "promote")

	p := h.plan(typ, tftypes.Value{}, cfg)
	failDiags(t, "plan", p.diags)
	key := strAttr(p.planned, "idempotency_key")
	if !strings.HasPrefix(key, "tf-") {
		t.Fatalf("idempotency key not planned: %q", key)
	}
	// Same request, same key: a retried apply resolves to the same change.
	if p2 := h.plan(typ, tftypes.Value{}, cfg); strAttr(p2.planned, "idempotency_key") != key {
		t.Fatal("idempotency key is not stable")
	}
	st, diags := h.apply(typ, tftypes.Value{}, p.planned, cfg, p.private)
	failDiags(t, "apply", diags)
	if !hasWarning(diags, "Change request is pending approval") {
		t.Fatalf("pending approval must be reported, got %+v", diags)
	}
	if api.keys[0] != key || strAttr(st, "id") != "acme/chg-1" || strAttr(st, "phase") != "Pending" {
		t.Fatalf("key=%q id=%q phase=%q", api.keys[0], strAttr(st, "id"), strAttr(st, "phase"))
	}
	var pending bool
	_ = attrOf(st, "pending_approval").As(&pending)
	if !pending {
		t.Fatal("pending_approval must be true")
	}

	// Refresh picks up the decision.
	api.phase = "Applied"
	read, _, diags := h.read(typ, st, nil)
	failDiags(t, "read", diags)
	if strAttr(read, "phase") != "Applied" {
		t.Fatal("phase not refreshed")
	}
	p = h.plan(typ, read, cfg)
	failDiags(t, "plan after refresh", p.diags)
	if !p.planned.Equal(read) {
		t.Fatal("refresh of a receipt must not plan changes")
	}

	// Destroy only forgets.
	p = h.plan(typ, read, tftypes.NewValue(h.schemas[typ].ValueType(), nil))
	if !hasWarning(p.diags, "The change request stays in AEP") {
		t.Fatal("destroy must warn that the change stays")
	}
	posts := api.posts
	_, diags = h.apply(typ, read, p.planned, tftypes.NewValue(h.schemas[typ].ValueType(), nil), nil)
	failDiags(t, "destroy", diags)
	if api.posts != posts {
		t.Fatal("destroy must not call the Change API")
	}

	// Import by org/name.
	imp, priv, diags := h.importState(typ, "acme/chg-1")
	failDiags(t, "import", diags)
	imp, _, diags = h.read(typ, imp, priv)
	failDiags(t, "read import", diags)
	if strAttr(imp, "operation") != "promote" || strAttr(imp, "justification") != "release 1.2" {
		t.Fatal("import did not fill the request")
	}
}

func TestChangeRequestRefusesServiceAccounts(t *testing.T) {
	api := &fakeChangeAPI{phase: "Pending"}
	srv := httptest.NewServer(api.handler(t))
	defer srv.Close()
	h := newHarness(t, func(c *Clients) {
		c.Changes = changeAPI(jwt(map[string]any{"sub": "x", "preferred_username": "service-account-ci"}), srv.URL)
	})
	cfg := changeConfig(h, "", "promote")
	p := h.plan("aep_change_request", tftypes.Value{}, cfg)
	failDiags(t, "plan", p.diags)
	_, diags := h.apply("aep_change_request", tftypes.Value{}, p.planned, cfg, p.private)
	if !hasError(diags, "Change request was not accepted") || api.posts != 0 {
		t.Fatalf("service account token must be refused before sending, posts=%d diags=%+v", api.posts, diags)
	}
}

func TestChangeRequestCapabilityGate(t *testing.T) {
	h := newHarness(t, nil)
	cfg := changeConfig(h, "applied", "organization-change")
	typ := h.schemas["aep_change_request"].ValueType()
	dv := mustDynamic(t, typ, cfg)
	resp, err := h.srv.ValidateResourceConfig(t.Context(), validateReq("aep_change_request", dv))
	if err != nil {
		t.Fatal(err)
	}
	if !hasError(resp.Diagnostics, "Operation is not executed automatically") {
		t.Fatalf("got %+v", resp.Diagnostics)
	}
}
