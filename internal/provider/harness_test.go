package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/tym83/terraform-provider-aep/internal/aepapi"
	"github.com/tym83/terraform-provider-aep/internal/crdschema"
	"github.com/tym83/terraform-provider-aep/internal/kube"
)

// fakeKube is an in-memory API server with just enough server-side apply
// behavior for the provider: applied spec replaces the spec, labels set by
// others survive, defaults may be injected, generation follows spec changes.
type fakeKube struct {
	mu       sync.Mutex
	objs     map[string]*unstructured.Unstructured
	defaults func(kind string, spec map[string]any)
	uid      int
	applies  int
	deletes  int
	// keepOnDelete simulates finalizers that never finish.
	keepOnDelete bool
}

func newFakeKube() *fakeKube { return &fakeKube{objs: map[string]*unstructured.Unstructured{}} }

func key(g k8sschema.GroupVersionResource, ns, name string) string {
	return g.Resource + "/" + ns + "/" + name
}

func (f *fakeKube) put(g k8sschema.GroupVersionResource, u *unstructured.Unstructured) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if u.GetUID() == "" {
		f.uid++
		u.SetUID(types.UID(fmt.Sprintf("uid-%d", f.uid)))
	}
	if u.GetGeneration() == 0 {
		u.SetGeneration(1)
	}
	f.objs[key(g, u.GetNamespace(), u.GetName())] = u
}

func (f *fakeKube) Get(_ context.Context, g k8sschema.GroupVersionResource, ns, name string) (*unstructured.Unstructured, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objs[key(g, ns, name)]
	if !ok {
		return nil, nil
	}
	return o.DeepCopy(), nil
}

func (f *fakeKube) Apply(_ context.Context, g k8sschema.GroupVersionResource, obj *unstructured.Unstructured, _ bool) (*unstructured.Unstructured, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applies++
	raw, _ := json.Marshal(obj.Object)
	in := &unstructured.Unstructured{}
	_ = json.Unmarshal(raw, &in.Object)
	k := key(g, in.GetNamespace(), in.GetName())
	spec, _, _ := unstructured.NestedMap(in.Object, "spec")
	if f.defaults != nil {
		f.defaults(in.GetKind(), spec)
	}
	cur, ok := f.objs[k]
	if !ok {
		f.uid++
		in.SetUID(types.UID(fmt.Sprintf("uid-%d", f.uid)))
		in.SetGeneration(1)
		_ = unstructured.SetNestedMap(in.Object, spec, "spec")
		in.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "reason": "Ok", "message": "ready"}}}
		f.objs[k] = in
		return in.DeepCopy(), nil
	}
	oldSpec, _, _ := unstructured.NestedMap(cur.Object, "spec")
	if !reflect.DeepEqual(oldSpec, spec) {
		cur.SetGeneration(cur.GetGeneration() + 1)
	}
	_ = unstructured.SetNestedMap(cur.Object, spec, "spec")
	labels := cur.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for lk, lv := range in.GetLabels() {
		labels[lk] = lv
	}
	cur.SetLabels(labels)
	return cur.DeepCopy(), nil
}

func (f *fakeKube) Delete(_ context.Context, g k8sschema.GroupVersionResource, ns, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if !f.keepOnDelete {
		delete(f.objs, key(g, ns, name))
	}
	return nil
}

var _ kube.API = &fakeKube{}

// harness drives the provider over the plugin protocol as Terraform does.
type harness struct {
	t       *testing.T
	srv     tfprotov6.ProviderServer
	schemas map[string]*tfprotov6.Schema
	ds      map[string]*tfprotov6.Schema
}

func newHarness(t *testing.T, setup func(*Clients)) *harness {
	t.Helper()
	testClientsHook = setup
	t.Cleanup(func() { testClientsHook = nil })
	srv, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sr, err := srv.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	failDiags(t, "GetProviderSchema", sr.Diagnostics)
	h := &harness{t: t, srv: srv, schemas: sr.ResourceSchemas, ds: sr.DataSourceSchemas}
	ptype := sr.Provider.ValueType()
	cfg := nullObject(ptype)
	dv, _ := tfprotov6.NewDynamicValue(ptype, cfg)
	cr, err := srv.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &dv})
	if err != nil {
		t.Fatal(err)
	}
	failDiags(t, "ConfigureProvider", cr.Diagnostics)
	return h
}

func failDiags(t *testing.T, what string, diags []*tfprotov6.Diagnostic) {
	t.Helper()
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			t.Fatalf("%s: %s: %s", what, d.Summary, d.Detail)
		}
	}
}

func hasError(diags []*tfprotov6.Diagnostic, summary string) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError && (summary == "" || d.Summary == summary) {
			return true
		}
	}
	return false
}

func hasWarning(diags []*tfprotov6.Diagnostic, summary string) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning && d.Summary == summary {
			return true
		}
	}
	return false
}

func nullObject(t tftypes.Type) tftypes.Value {
	ot := t.(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for k, at := range ot.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	return tftypes.NewValue(t, vals)
}

// config builds a resource configuration: spec from JSON plus top-level
// attributes; everything else null.
func (h *harness) config(typeName string, spec map[string]any, top map[string]any) tftypes.Value {
	h.t.Helper()
	s := h.schemas[typeName]
	if s == nil {
		h.t.Fatalf("no schema %s", typeName)
	}
	typ := s.ValueType().(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	if spec != nil {
		var kind *crdschema.Kind
		for _, d := range kubeKinds() {
			if "aep_"+d.TypeName == typeName {
				kind = d.Kind
			}
		}
		sv, err := crdschema.SpecFromJSON(kind.Spec, spec, nil, true)
		if err != nil {
			h.t.Fatal(err)
		}
		for k, v := range sv {
			vals[k] = v
		}
	}
	for k, v := range top {
		vals[k] = toValue(h.t, typ.AttributeTypes[k], v)
	}
	return tftypes.NewValue(typ, vals)
}

func toValue(t *testing.T, typ tftypes.Type, v any) tftypes.Value {
	switch x := v.(type) {
	case tftypes.Value:
		return x
	case map[string]string:
		m := map[string]tftypes.Value{}
		for k, s := range x {
			m[k] = tftypes.NewValue(tftypes.String, s)
		}
		return tftypes.NewValue(typ, m)
	case map[string]any:
		ot := typ.(tftypes.Object)
		m := map[string]tftypes.Value{}
		for k, at := range ot.AttributeTypes {
			if xv, ok := x[k]; ok {
				m[k] = toValue(t, at, xv)
			} else {
				m[k] = tftypes.NewValue(at, nil)
			}
		}
		return tftypes.NewValue(typ, m)
	default:
		return tftypes.NewValue(typ, v)
	}
}

// proposed merges config with prior like Terraform core: null config values of
// computed attributes take the prior value.
func (h *harness) proposed(typeName string, config, prior tftypes.Value) tftypes.Value {
	if prior.IsNull() {
		return config
	}
	s := h.schemas[typeName]
	computed := map[string]bool{}
	for _, a := range s.Block.Attributes {
		if a.Computed {
			computed[a.Name] = true
		}
	}
	var cm, pm map[string]tftypes.Value
	_ = config.As(&cm)
	_ = prior.As(&pm)
	out := map[string]tftypes.Value{}
	for k, v := range cm {
		if v.IsNull() && computed[k] {
			out[k] = pm[k]
		} else {
			out[k] = v
		}
	}
	return tftypes.NewValue(config.Type(), out)
}

type planResult struct {
	planned tftypes.Value
	replace []*tftypes.AttributePath
	diags   []*tfprotov6.Diagnostic
	private []byte
}

func (h *harness) plan(typeName string, prior, config tftypes.Value) planResult {
	h.t.Helper()
	typ := h.schemas[typeName].ValueType()
	if prior.Type() == nil {
		prior = tftypes.NewValue(typ, nil)
	}
	pr, _ := tfprotov6.NewDynamicValue(typ, prior)
	cf, _ := tfprotov6.NewDynamicValue(typ, config)
	var prop tfprotov6.DynamicValue
	if config.IsNull() {
		prop, _ = tfprotov6.NewDynamicValue(typ, config)
	} else {
		prop, _ = tfprotov6.NewDynamicValue(typ, h.proposed(typeName, config, prior))
	}
	resp, err := h.srv.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: typeName, PriorState: &pr, ProposedNewState: &prop, Config: &cf,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	out := planResult{replace: resp.RequiresReplace, diags: resp.Diagnostics, private: resp.PlannedPrivate}
	if resp.PlannedState != nil {
		out.planned, _ = resp.PlannedState.Unmarshal(typ)
	}
	return out
}

func (h *harness) apply(typeName string, prior, planned, config tftypes.Value, private []byte) (tftypes.Value, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	typ := h.schemas[typeName].ValueType()
	if prior.Type() == nil {
		prior = tftypes.NewValue(typ, nil)
	}
	pr, _ := tfprotov6.NewDynamicValue(typ, prior)
	pl, _ := tfprotov6.NewDynamicValue(typ, planned)
	cf, _ := tfprotov6.NewDynamicValue(typ, config)
	resp, err := h.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: typeName, PriorState: &pr, PlannedState: &pl, Config: &cf, PlannedPrivate: private,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	var st tftypes.Value
	if resp.NewState != nil {
		st, _ = resp.NewState.Unmarshal(typ)
	}
	return st, resp.Diagnostics
}

func (h *harness) read(typeName string, state tftypes.Value, private []byte) (tftypes.Value, []byte, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	typ := h.schemas[typeName].ValueType()
	cs, _ := tfprotov6.NewDynamicValue(typ, state)
	resp, err := h.srv.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{TypeName: typeName, CurrentState: &cs, Private: private})
	if err != nil {
		h.t.Fatal(err)
	}
	var st tftypes.Value
	if resp.NewState != nil {
		st, _ = resp.NewState.Unmarshal(typ)
	}
	return st, resp.Private, resp.Diagnostics
}

func (h *harness) importState(typeName, id string) (tftypes.Value, []byte, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	resp, err := h.srv.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: typeName, ID: id})
	if err != nil {
		h.t.Fatal(err)
	}
	if len(resp.ImportedResources) == 0 {
		return tftypes.Value{}, nil, resp.Diagnostics
	}
	r := resp.ImportedResources[0]
	st, _ := r.State.Unmarshal(h.schemas[typeName].ValueType())
	return st, r.Private, resp.Diagnostics
}

// create plans and applies config, returning the state.
func (h *harness) create(typeName string, config tftypes.Value) tftypes.Value {
	h.t.Helper()
	p := h.plan(typeName, tftypes.Value{}, config)
	failDiags(h.t, "plan", p.diags)
	st, diags := h.apply(typeName, tftypes.Value{}, p.planned, config, p.private)
	failDiags(h.t, "apply", diags)
	return st
}

func attrOf(v tftypes.Value, name string) tftypes.Value {
	var m map[string]tftypes.Value
	_ = v.As(&m)
	return m[name]
}

func strAttr(v tftypes.Value, name string) string {
	var s string
	_ = attrOf(v, name).As(&s)
	return s
}

func changeAPI(token string, url string) *aepapi.Changes {
	return &aepapi.Changes{Client: &aepapi.Client{BaseURL: url, Tokens: &aepapi.TokenSource{Token: token}, HumanOnly: true}}
}

func mustDynamic(t *testing.T, typ tftypes.Type, v tftypes.Value) tfprotov6.DynamicValue {
	t.Helper()
	dv, err := tfprotov6.NewDynamicValue(typ, v)
	if err != nil {
		t.Fatal(err)
	}
	return dv
}

func validateReq(typeName string, dv tfprotov6.DynamicValue) *tfprotov6.ValidateResourceConfigRequest {
	return &tfprotov6.ValidateResourceConfigRequest{TypeName: typeName, Config: &dv}
}
