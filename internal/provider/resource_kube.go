package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-jsontypes/jsontypes"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/tym83/terraform-provider-aep/internal/crdschema"
	"github.com/tym83/terraform-provider-aep/internal/kube"
)

// Attributes every Kubernetes-backed resource has besides its spec.
const (
	attrID                 = "id"
	attrName               = "name"
	attrLabels             = "labels"
	attrAnnotations        = "annotations"
	attrUID                = "uid"
	attrGeneration         = "generation"
	attrReady              = "ready"
	attrConditions         = "conditions"
	attrStatusJSON         = "status_json"
	attrDeletionProtection = "deletion_protection"
	attrWaitForReady       = "wait_for_ready"
	attrTimeout            = "timeout"
)

var reservedAttrs = map[string]bool{
	attrID: true, attrName: true, attrLabels: true, attrAnnotations: true, attrUID: true, attrGeneration: true,
	attrReady: true, attrConditions: true, attrStatusJSON: true, attrDeletionProtection: true, attrWaitForReady: true,
	attrTimeout: true,
}

const privateImported = "imported"

var conditionAttrTypes = map[string]attr.Type{
	"type": types.StringType, "status": types.StringType, "reason": types.StringType, "message": types.StringType,
}

func gvr(k *crdschema.Kind) k8sschema.GroupVersionResource {
	return k8sschema.GroupVersionResource{Group: k.Group, Version: k.Version, Resource: k.Plural}
}

var (
	_ resource.ResourceWithConfigure   = &kubeResource{}
	_ resource.ResourceWithImportState = &kubeResource{}
	_ resource.ResourceWithModifyPlan  = &kubeResource{}
)

// kubeResource is a Terraform resource for one CRD kind, applied with
// server-side apply.
type kubeResource struct {
	def     *kindDef
	clients *Clients
}

func (r *kubeResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_" + r.def.TypeName
}

func (r *kubeResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.clients = clientsFrom(req.ProviderData, &resp.Diagnostics)
}

func (r *kubeResource) importFormat() string {
	if r.def.NamespaceAttr == "" {
		return "`<name>`"
	}
	return "`<" + r.def.NamespaceAttr + ">/<name>`"
}

func (r *kubeResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = r.schema()
}

func (r *kubeResource) schema() schema.Schema {
	d := r.def
	attrs := crdschema.ResourceAttributes(d.Kind.Spec, crdschema.ResourceOptions{})
	for k := range attrs {
		if reservedAttrs[k] || k == d.NamespaceAttr {
			panic(fmt.Sprintf("aep_%s: spec field %q collides with a reserved attribute", d.TypeName, k))
		}
	}
	desc := d.Description + fmt.Sprintf("\n\nManaged as `%s` `%s` with server-side apply (field manager `%s`). "+
		"Objects managed by Flux or the AEP operator are refused. Import ID: %s.", d.Kind.APIVersion(), d.Kind.Kind, kube.FieldManager, r.importFormat())
	if len(d.Kind.Rules) > 0 {
		desc += "\n\nThe API server additionally enforces:\n"
		for _, rule := range d.Kind.Rules {
			desc += "\n- " + rule.Message
		}
	}
	attrs[attrID] = schema.StringAttribute{Computed: true, MarkdownDescription: "Identifier: " + r.importFormat() + ".",
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
	attrs[attrName] = schema.StringAttribute{Required: true, MarkdownDescription: "Object name (`metadata.name`). Changing it forces replacement.",
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		Validators:    []validator.String{stringvalidator.LengthBetween(1, 253)}}
	switch d.NamespaceAttr {
	case "namespace":
		a := schema.StringAttribute{Optional: true, Computed: d.DefaultNamespace != nil, MarkdownDescription: "Namespace on the management cluster.",
			PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
		if d.DefaultNamespace == nil {
			a.Optional, a.Required = false, true
		} else {
			a.MarkdownDescription += " Defaults to `tenant-<organization>`."
			a.PlanModifiers = append(a.PlanModifiers, stringplanmodifier.UseStateForUnknown())
		}
		attrs["namespace"] = a
	case "organization":
		attrs["organization"] = schema.StringAttribute{Required: true,
			MarkdownDescription: "Organization name; the object lives in this namespace on the OpenChoreo control plane.",
			PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			Validators:          []validator.String{stringvalidator.LengthBetween(1, 63)}}
	}
	attrs[attrLabels] = schema.MapAttribute{ElementType: types.StringType, Optional: true,
		MarkdownDescription: "Labels owned by Terraform. Labels set by others are left alone and not shown."}
	attrs[attrAnnotations] = schema.MapAttribute{ElementType: types.StringType, Optional: true,
		MarkdownDescription: "Annotations owned by Terraform. Annotations set by others are left alone and not shown."}
	attrs[attrUID] = schema.StringAttribute{Computed: true, MarkdownDescription: "Object UID; a different UID means the object was replaced outside Terraform.",
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}}
	attrs[attrGeneration] = schema.Int64Attribute{Computed: true, MarkdownDescription: "`metadata.generation` after the last apply or refresh."}
	attrs[attrReady] = schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether the object reports a `Ready` condition with status `True` for its current generation."}
	attrs[attrConditions] = schema.ListNestedAttribute{Computed: true, MarkdownDescription: "Status conditions.",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"type": schema.StringAttribute{Computed: true}, "status": schema.StringAttribute{Computed: true},
			"reason": schema.StringAttribute{Computed: true}, "message": schema.StringAttribute{Computed: true},
		}}}
	if d.StatusJSON {
		attrs[attrStatusJSON] = schema.StringAttribute{Computed: true, CustomType: jsontypes.NormalizedType{}, MarkdownDescription: "The object's status as JSON (`jsondecode` it to read fields)."}
	}
	dpDesc := "Refuse to delete (or replace) the object while `true`."
	if d.DeletionProtection {
		dpDesc += " Default `true`: deleting this object decommissions infrastructure."
	} else {
		dpDesc += " Default `false`."
	}
	attrs[attrDeletionProtection] = schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(d.DeletionProtection), MarkdownDescription: dpDesc}
	if d.WaitReady {
		attrs[attrWaitForReady] = schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
			MarkdownDescription: "Wait after create and update until the object is `Ready` for its new generation. Default `false`."}
	}
	attrs[attrTimeout] = schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("30m"),
		MarkdownDescription: "How long to wait for readiness and for deletion to finish, as a Go duration. Default `30m`.",
		Validators:          []validator.String{durationValidator{}}}
	return schema.Schema{MarkdownDescription: desc, Attributes: attrs}
}

type durationValidator struct{}

func (durationValidator) Description(context.Context) string {
	return "must be a positive Go duration such as 30m"
}
func (v durationValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (durationValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if d, err := time.ParseDuration(req.ConfigValue.ValueString()); err != nil || d <= 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid duration", "Expected a positive Go duration such as 30m or 1h.")
	}
}

// values is the top-level object of a plan or state.
type values map[string]tftypes.Value

func asValues(v tftypes.Value) (values, error) {
	out := values{}
	if v.IsNull() || !v.IsKnown() {
		return out, nil
	}
	err := v.As((*map[string]tftypes.Value)(&out))
	return out, err
}

func (v values) str(k string) string {
	var s string
	if x, ok := v[k]; ok && x.IsKnown() && !x.IsNull() {
		_ = x.As(&s)
	}
	return s
}

func (v values) boolean(k string) bool {
	var b bool
	if x, ok := v[k]; ok && x.IsKnown() && !x.IsNull() {
		_ = x.As(&b)
	}
	return b
}

func (v values) known(k string) bool {
	x, ok := v[k]
	return ok && x.IsFullyKnown()
}

func (v values) stringMap(k string) map[string]string {
	x, ok := v[k]
	if !ok || x.IsNull() || !x.IsKnown() {
		return nil
	}
	var m map[string]tftypes.Value
	_ = x.As(&m)
	out := map[string]string{}
	for key, val := range m {
		var s string
		_ = val.As(&s)
		out[key] = s
	}
	return out
}

func (r *kubeResource) namespaceOf(v values, spec map[string]any) string {
	switch r.def.NamespaceAttr {
	case "":
		return ""
	default:
		ns := v.str(r.def.NamespaceAttr)
		if ns == "" && r.def.DefaultNamespace != nil {
			ns = r.def.DefaultNamespace(spec)
		}
		return ns
	}
}

func (r *kubeResource) id(ns, name string) string {
	if r.def.NamespaceAttr == "" {
		return name
	}
	return ns + "/" + name
}

func (r *kubeResource) specOf(v values) (map[string]any, error) {
	return crdschema.SpecToJSON(r.def.Kind.Spec, v)
}

// desired renders the object to apply from planned values.
func (r *kubeResource) desired(v values) (*unstructured.Unstructured, map[string]any, error) {
	spec, err := r.specOf(v)
	if err != nil {
		return nil, nil, err
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": r.def.Kind.APIVersion(),
		"kind":       r.def.Kind.Kind,
		"metadata":   map[string]any{"name": v.str(attrName)},
		"spec":       spec,
	}}
	if ns := r.namespaceOf(v, spec); ns != "" {
		u.SetNamespace(ns)
	}
	if l := v.stringMap(attrLabels); len(l) > 0 {
		u.SetLabels(l)
	}
	if a := v.stringMap(attrAnnotations); len(a) > 0 {
		u.SetAnnotations(a)
	}
	return u, spec, nil
}

func (r *kubeResource) api(diags *diag.Diagnostics) (kube.API, bool) {
	if r.clients == nil {
		diags.AddError("Provider not configured", "The provider was not configured before the resource was used.")
		return nil, false
	}
	api, force, d := r.clients.Kube(r.def.Cluster)
	diags.Append(d...)
	return api, force
}

func timeoutOf(v values) time.Duration {
	d, err := time.ParseDuration(v.str(attrTimeout))
	if err != nil || d <= 0 {
		return 30 * time.Minute
	}
	return d
}

func (r *kubeResource) refuseForeign(obj *unstructured.Unstructured, diags *diag.Diagnostics) bool {
	if owner := kube.ForeignOwner(obj); owner != "" {
		id := obj.GetName()
		if obj.GetNamespace() != "" {
			id = obj.GetNamespace() + "/" + id
		}
		diags.AddError("Object is managed by GitOps or the AEP operator", kube.RefusalDetail(r.def.title(), id, owner))
		return true
	}
	return false
}

func (r *kubeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	plan, err := asValues(req.Plan.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read plan", err.Error())
		return
	}
	api, force := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, spec, err := r.desired(plan)
	if err != nil {
		resp.Diagnostics.AddError("Invalid configuration", err.Error())
		return
	}
	g := gvr(r.def.Kind)
	existing, err := api.Get(ctx, g, obj.GetNamespace(), obj.GetName())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read "+r.def.title(), err.Error())
		return
	}
	if existing != nil {
		if r.refuseForeign(existing, &resp.Diagnostics) {
			return
		}
		resp.Diagnostics.AddError(r.def.title()+" already exists",
			fmt.Sprintf("%s %q already exists. Import it instead of creating it: terraform import aep_%s.<name> %s",
				r.def.title(), r.id(obj.GetNamespace(), obj.GetName()), r.def.TypeName, r.id(obj.GetNamespace(), obj.GetName())))
		return
	}
	if r.def.GuardWrite != nil {
		resp.Diagnostics.Append(r.def.GuardWrite(ctx, r.clients, obj.GetNamespace(), spec)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	live, err := api.Apply(ctx, g, obj, force)
	if err != nil {
		r.applyError(err, &resp.Diagnostics)
		return
	}
	live = r.maybeWait(ctx, api, plan, live, &resp.Diagnostics)
	resp.Diagnostics.Append(r.setApplied(ctx, &resp.State.Raw, req.Plan.Raw, plan, live)...)
}

func (r *kubeResource) applyError(err error, diags *diag.Diagnostics) {
	if msg := kube.ConflictMessage(err); msg != "" {
		diags.AddError("Field ownership conflict", msg)
		return
	}
	diags.AddError("Cannot apply "+r.def.title(), err.Error())
}

func (r *kubeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	plan, err := asValues(req.Plan.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read plan", err.Error())
		return
	}
	api, force := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	obj, spec, err := r.desired(plan)
	if err != nil {
		resp.Diagnostics.AddError("Invalid configuration", err.Error())
		return
	}
	g := gvr(r.def.Kind)
	existing, err := api.Get(ctx, g, obj.GetNamespace(), obj.GetName())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read "+r.def.title(), err.Error())
		return
	}
	if existing == nil {
		resp.Diagnostics.AddError(r.def.title()+" disappeared", "The object was deleted outside Terraform during the run; run terraform apply again to recreate it.")
		return
	}
	if r.refuseForeign(existing, &resp.Diagnostics) {
		return
	}
	state, _ := asValues(req.State.Raw)
	if uid := state.str(attrUID); uid != "" && string(existing.GetUID()) != uid {
		resp.Diagnostics.AddError(r.def.title()+" was replaced outside Terraform",
			fmt.Sprintf("The object now has UID %s, the state recorded %s. Remove it from state and import the new object if Terraform should manage it.", existing.GetUID(), uid))
		return
	}
	if r.def.GuardWrite != nil {
		resp.Diagnostics.Append(r.def.GuardWrite(ctx, r.clients, obj.GetNamespace(), spec)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	live, err := api.Apply(ctx, g, obj, force)
	if err != nil {
		r.applyError(err, &resp.Diagnostics)
		return
	}
	live = r.maybeWait(ctx, api, plan, live, &resp.Diagnostics)
	resp.Diagnostics.Append(r.setApplied(ctx, &resp.State.Raw, req.Plan.Raw, plan, live)...)
}

func (r *kubeResource) maybeWait(ctx context.Context, api kube.API, plan values, live *unstructured.Unstructured, diags *diag.Diagnostics) *unstructured.Unstructured {
	if !r.def.WaitReady || !plan.boolean(attrWaitForReady) {
		return live
	}
	out, err := waitReady(ctx, api, gvr(r.def.Kind), live, timeoutOf(plan), 5*time.Second)
	if err != nil {
		diags.AddError(r.def.title()+" did not become ready",
			err.Error()+"\n\nThe object was applied and is recorded in state, but Terraform marks it tainted. If it becomes ready later, run `terraform untaint` instead of letting Terraform replace it.")
	}
	if out != nil {
		return out
	}
	return live
}

// ready evaluates readiness for the object's current generation.
func ready(u *unstructured.Unstructured) (bool, string) {
	gen := u.GetGeneration()
	if og, ok, _ := unstructured.NestedInt64(u.Object, "status", "observedGeneration"); ok && og < gen {
		return false, "the controller has not observed generation " + fmt.Sprint(gen) + " yet"
	}
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		if c["type"] != "Ready" {
			continue
		}
		if og, ok := c["observedGeneration"].(int64); ok && og < gen {
			return false, "the Ready condition is for an older generation"
		}
		if c["status"] == "True" {
			return true, ""
		}
		return false, fmt.Sprintf("Ready=%v (%v): %v", c["status"], c["reason"], c["message"])
	}
	if phase, _, _ := unstructured.NestedString(u.Object, "status", "phase"); phase == "Ready" {
		return true, ""
	} else if phase != "" {
		return false, "phase " + phase
	}
	return false, "no Ready condition reported yet"
}

func waitReady(ctx context.Context, api kube.API, g k8sschema.GroupVersionResource, obj *unstructured.Unstructured, timeout, interval time.Duration) (*unstructured.Unstructured, error) {
	deadline := time.Now().Add(timeout)
	cur := obj
	for {
		ok, why := ready(cur)
		if ok {
			return cur, nil
		}
		if phase, _, _ := unstructured.NestedString(cur.Object, "status", "phase"); phase == "Rejected" || phase == "Failed" {
			return cur, fmt.Errorf("%s reports phase %s: %s", cur.GetName(), phase, why)
		}
		if time.Now().After(deadline) {
			return cur, fmt.Errorf("timed out after %s: %s", timeout, why)
		}
		select {
		case <-ctx.Done():
			return cur, ctx.Err()
		case <-time.After(interval):
		}
		next, err := api.Get(ctx, g, obj.GetNamespace(), obj.GetName())
		if err != nil {
			return cur, err
		}
		if next == nil {
			return cur, fmt.Errorf("%s was deleted while waiting", obj.GetName())
		}
		cur = next
	}
}

// setApplied stores the planned configuration plus computed values. Planned
// spec values are kept verbatim: the next refresh reports real drift.
func (r *kubeResource) setApplied(ctx context.Context, dst *tftypes.Value, planRaw tftypes.Value, plan values, live *unstructured.Unstructured) diag.Diagnostics {
	var diags diag.Diagnostics
	out := values{}
	for k, v := range plan {
		out[k] = v
	}
	spec, _ := r.specOf(plan)
	ns := r.namespaceOf(plan, spec)
	if r.def.NamespaceAttr == "namespace" {
		out["namespace"] = tftypes.NewValue(tftypes.String, ns)
	}
	r.setComputed(out, ns, live)
	*dst = tftypes.NewValue(planRaw.Type(), map[string]tftypes.Value(out))
	_ = ctx
	return diags
}

func (r *kubeResource) setComputed(out values, ns string, live *unstructured.Unstructured) {
	out[attrID] = tftypes.NewValue(tftypes.String, r.id(ns, live.GetName()))
	out[attrUID] = tftypes.NewValue(tftypes.String, string(live.GetUID()))
	out[attrGeneration] = tftypes.NewValue(tftypes.Number, new(big.Float).SetInt64(live.GetGeneration()))
	ok, _ := ready(live)
	out[attrReady] = tftypes.NewValue(tftypes.Bool, ok)
	condType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"type": tftypes.String, "status": tftypes.String, "reason": tftypes.String, "message": tftypes.String}}
	conds, _, _ := unstructured.NestedSlice(live.Object, "status", "conditions")
	cv := make([]tftypes.Value, 0, len(conds))
	for _, raw := range conds {
		c, _ := raw.(map[string]any)
		s := func(k string) tftypes.Value {
			if v, ok := c[k].(string); ok {
				return tftypes.NewValue(tftypes.String, v)
			}
			return tftypes.NewValue(tftypes.String, nil)
		}
		cv = append(cv, tftypes.NewValue(condType, map[string]tftypes.Value{"type": s("type"), "status": s("status"), "reason": s("reason"), "message": s("message")}))
	}
	out[attrConditions] = tftypes.NewValue(tftypes.List{ElementType: condType}, cv)
	if r.def.StatusJSON {
		status, ok, _ := unstructured.NestedMap(live.Object, "status")
		if !ok {
			out[attrStatusJSON] = tftypes.NewValue(tftypes.String, "{}")
		} else {
			raw, _ := jsonMarshalSorted(status)
			out[attrStatusJSON] = tftypes.NewValue(tftypes.String, raw)
		}
	}
}

func (r *kubeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	state, err := asValues(req.State.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read state", err.Error())
		return
	}
	imported := false
	if b, d := req.Private.GetKey(ctx, privateImported); !d.HasError() && len(b) > 0 {
		imported = true
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateImported, nil)...)
	}
	api, _ := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ns := ""
	if r.def.NamespaceAttr != "" {
		ns = state.str(r.def.NamespaceAttr)
	}
	live, err := api.Get(ctx, gvr(r.def.Kind), ns, state.str(attrName))
	if err != nil {
		resp.Diagnostics.AddError("Cannot read "+r.def.title(), err.Error())
		return
	}
	if live == nil {
		if imported {
			resp.Diagnostics.AddError("Cannot import "+r.def.title(), fmt.Sprintf("%s %q does not exist.", r.def.title(), r.id(ns, state.str(attrName))))
			return
		}
		resp.State.RemoveResource(ctx)
		return
	}
	if uid := state.str(attrUID); !imported && uid != "" && uid != string(live.GetUID()) {
		resp.Diagnostics.AddWarning(r.def.title()+" was replaced outside Terraform",
			fmt.Sprintf("%s %q now has UID %s instead of %s. Terraform forgets the old object; import the new one if Terraform should manage it.",
				r.def.title(), r.id(ns, live.GetName()), live.GetUID(), uid))
		resp.State.RemoveResource(ctx)
		return
	}
	// Refuse to adopt, or keep managing, an object that GitOps took over.
	if r.refuseForeign(live, &resp.Diagnostics) {
		return
	}
	liveSpec, _, _ := unstructured.NestedMap(live.Object, "spec")
	specVals, err := crdschema.SpecFromJSON(r.def.Kind.Spec, liveSpec, state, imported)
	if err != nil {
		resp.Diagnostics.AddError("Cannot convert "+r.def.title(), err.Error())
		return
	}
	out := values{}
	for k, v := range state {
		out[k] = v
	}
	for k, v := range specVals {
		out[k] = v
	}
	out[attrName] = tftypes.NewValue(tftypes.String, live.GetName())
	if r.def.NamespaceAttr != "" {
		out[r.def.NamespaceAttr] = tftypes.NewValue(tftypes.String, live.GetNamespace())
	}
	out[attrLabels] = projectStringMap(live.GetLabels(), state[attrLabels])
	out[attrAnnotations] = projectStringMap(live.GetAnnotations(), state[attrAnnotations])
	if v := out[attrDeletionProtection]; v.IsNull() {
		out[attrDeletionProtection] = tftypes.NewValue(tftypes.Bool, r.def.DeletionProtection)
	}
	if r.def.WaitReady {
		if v := out[attrWaitForReady]; v.IsNull() {
			out[attrWaitForReady] = tftypes.NewValue(tftypes.Bool, false)
		}
	}
	if v := out[attrTimeout]; v.IsNull() {
		out[attrTimeout] = tftypes.NewValue(tftypes.String, "30m")
	}
	r.setComputed(out, live.GetNamespace(), live)
	resp.State.Raw = tftypes.NewValue(req.State.Raw.Type(), map[string]tftypes.Value(out))
}

// projectStringMap keeps only the keys Terraform manages: those in prior.
func projectStringMap(live map[string]string, prior tftypes.Value) tftypes.Value {
	typ := tftypes.Map{ElementType: tftypes.String}
	if prior.IsNull() || !prior.IsKnown() {
		return tftypes.NewValue(typ, nil)
	}
	var pm map[string]tftypes.Value
	_ = prior.As(&pm)
	out := map[string]tftypes.Value{}
	keys := make([]string, 0, len(pm))
	for k := range pm {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v, ok := live[k]; ok {
			out[k] = tftypes.NewValue(tftypes.String, v)
		}
	}
	return tftypes.NewValue(typ, out)
}

func (r *kubeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	state, err := asValues(req.State.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read state", err.Error())
		return
	}
	if state.boolean(attrDeletionProtection) {
		resp.Diagnostics.AddError("Deletion protection is enabled", r.protectionDetail(state, "delete"))
		return
	}
	api, _ := r.api(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ns := ""
	if r.def.NamespaceAttr != "" {
		ns = state.str(r.def.NamespaceAttr)
	}
	g := gvr(r.def.Kind)
	live, err := api.Get(ctx, g, ns, state.str(attrName))
	if err != nil {
		resp.Diagnostics.AddError("Cannot read "+r.def.title(), err.Error())
		return
	}
	if live == nil {
		return
	}
	if r.refuseForeign(live, &resp.Diagnostics) {
		return
	}
	if uid := state.str(attrUID); uid != "" && string(live.GetUID()) != uid {
		resp.Diagnostics.AddWarning(r.def.title()+" was replaced outside Terraform",
			"The object has a different UID than the one Terraform created; it is not deleted. The resource is removed from state.")
		return
	}
	if err := api.Delete(ctx, g, ns, state.str(attrName)); err != nil {
		resp.Diagnostics.AddError("Cannot delete "+r.def.title(), err.Error())
		return
	}
	deadline := time.Now().Add(timeoutOf(state))
	for {
		cur, err := api.Get(ctx, g, ns, state.str(attrName))
		if err != nil {
			resp.Diagnostics.AddError("Cannot read "+r.def.title()+" while deleting", err.Error())
			return
		}
		if cur == nil || string(cur.GetUID()) != string(live.GetUID()) {
			return
		}
		if time.Now().After(deadline) {
			resp.Diagnostics.AddError(r.def.title()+" is still being deleted",
				fmt.Sprintf("Deletion was requested but the object still exists after %s (finalizers: %s). Run terraform destroy again to keep waiting.",
					timeoutOf(state), strings.Join(cur.GetFinalizers(), ", ")))
			return
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Interrupted while deleting "+r.def.title(), ctx.Err().Error())
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (r *kubeResource) protectionDetail(state values, action string) string {
	id := state.str(attrID)
	return fmt.Sprintf("Terraform would %s %s %q, but deletion_protection is true. Deleting it decommissions what it describes.\n\n"+
		"If this is intended, set deletion_protection = false, apply, and run the operation again in a maintenance window.",
		action, r.def.title(), id)
}

func (r *kubeResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	state, _ := asValues(req.State.Raw)
	if req.Plan.Raw.IsNull() {
		// Destroy.
		if !req.State.Raw.IsNull() && state.boolean(attrDeletionProtection) {
			resp.Diagnostics.AddError("Deletion protection is enabled", r.protectionDetail(state, "delete"))
		}
		return
	}
	plan, err := asValues(req.Plan.Raw)
	if err != nil {
		return
	}
	changed := false
	// Default namespace from the spec.
	if r.def.NamespaceAttr == "namespace" && r.def.DefaultNamespace != nil {
		if v := plan["namespace"]; !v.IsKnown() || v.IsNull() {
			if r.def.Kind.Spec.Properties["organization"] != nil && plan.known(crdschema.TFName("organization")) {
				spec := map[string]any{"organization": plan.str("organization")}
				if !req.State.Raw.IsNull() && state.str("namespace") != "" {
					plan["namespace"] = state["namespace"]
				} else {
					plan["namespace"] = tftypes.NewValue(tftypes.String, r.def.DefaultNamespace(spec))
				}
				changed = true
			}
		}
	}
	if !req.State.Raw.IsNull() {
		// Attribute plan modifiers' replacements are not visible here, so
		// the immutable fields are compared directly.
		if paths := r.replacedFields(state, plan); len(paths) > 0 && state.boolean(attrDeletionProtection) {
			resp.Diagnostics.AddError("Change requires replacement, but deletion protection is enabled",
				fmt.Sprintf("These fields are immutable on the server: %s. Changing them means deleting and recreating %s %q, which deletion_protection forbids.\n\n"+
					"Revert the change, or create a new object under a new name (for a RateCard: a new version with a later effective_from).",
					strings.Join(paths, ", "), r.def.title(), state.str(attrID)))
		}
		if r.def.ValidatePlan != nil {
			prior, err1 := crdschema.SpecToJSON(r.def.Kind.Spec, state)
			planned, err2 := specKnown(r.def.Kind.Spec, plan)
			if err1 == nil && err2 == nil {
				r.def.ValidatePlan(prior, planned, &resp.Diagnostics)
			}
		}
	}
	if !req.State.Raw.IsNull() && collapseEquivalentPlan(r.def.Kind.Spec, state, plan) {
		// Only JSON formatting of opaque parameters differs: plan no change.
		resp.Plan.Raw = req.State.Raw
		return
	}
	if r.def.GuardWrite != nil && r.clients != nil {
		spec, err := specKnown(r.def.Kind.Spec, plan)
		ns := r.namespaceOf(plan, spec)
		if err == nil && ns != "" {
			resp.Diagnostics.Append(r.def.GuardWrite(ctx, r.clients, ns, spec)...)
		}
	}
	if changed {
		resp.Plan.Raw = tftypes.NewValue(req.Plan.Raw.Type(), map[string]tftypes.Value(plan))
	}
}

// specKnown converts the planned spec, failing when values are unknown.
func specKnown(spec *crdschema.Node, plan values) (map[string]any, error) {
	for _, p := range spec.Properties {
		if v, ok := plan[p.TFName]; ok && !v.IsFullyKnown() {
			return nil, fmt.Errorf("unknown")
		}
	}
	return crdschema.SpecToJSON(spec, plan)
}

func (r *kubeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := strings.TrimSpace(req.ID)
	ns, name := "", id
	if r.def.NamespaceAttr != "" {
		parts := strings.Split(id, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			resp.Diagnostics.AddError("Invalid import ID", "Expected "+r.importFormat()+", got "+req.ID)
			return
		}
		ns, name = parts[0], parts[1]
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(r.def.NamespaceAttr), ns)...)
	} else if name == "" || strings.Contains(name, "/") {
		resp.Diagnostics.AddError("Invalid import ID", "Expected "+r.importFormat()+", got "+req.ID)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attrName), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(attrID), r.id(ns, name))...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateImported, []byte(`{"v":1}`))...)
}

// replacedFields lists set fields whose change forces replacement.
func (r *kubeResource) replacedFields(state, plan values) []string {
	var out []string
	for _, k := range []string{attrName, r.def.NamespaceAttr} {
		if k == "" {
			continue
		}
		if s, p := state[k], plan[k]; !s.IsNull() && p.IsKnown() && !p.IsNull() && !s.Equal(p) {
			out = append(out, k)
		}
	}
	for _, name := range r.def.Kind.Spec.SortedProperties() {
		out = append(out, immutableChanges(r.def.Kind.Spec.Properties[name], state[r.def.Kind.Spec.Properties[name].TFName], plan[r.def.Kind.Spec.Properties[name].TFName], r.def.Kind.Spec.Properties[name].TFName)...)
	}
	return out
}

func immutableChanges(n *crdschema.Node, s, p tftypes.Value, at string) []string {
	if s.IsNull() || !s.IsKnown() || !p.IsFullyKnown() {
		return nil
	}
	if n.Immutable {
		if !s.Equal(p) && !p.IsNull() {
			return []string{at}
		}
		return nil
	}
	if n.Type == "object" && len(n.Properties) > 0 && !p.IsNull() {
		var sm, pm map[string]tftypes.Value
		if s.As(&sm) != nil || p.As(&pm) != nil {
			return nil
		}
		var out []string
		for _, k := range n.SortedProperties() {
			c := n.Properties[k]
			out = append(out, immutableChanges(c, sm[c.TFName], pm[c.TFName], at+"."+c.TFName)...)
		}
		return out
	}
	return nil
}

// computedOnly are attributes the provider alone sets; the framework marks
// them unknown whenever the configuration differs from state.
var computedOnly = map[string]bool{attrID: true, attrUID: true, attrGeneration: true, attrReady: true, attrConditions: true, attrStatusJSON: true}

// collapseEquivalentPlan reports whether plan differs from state only in the
// formatting of opaque JSON parameters and in provider-computed attributes.
func collapseEquivalentPlan(spec *crdschema.Node, state, plan values) bool {
	opaque := map[string]bool{}
	for _, p := range spec.Properties {
		if p.Opaque() {
			opaque[p.TFName] = true
		}
	}
	for k, pv := range plan {
		sv := state[k]
		if pv.Equal(sv) || (computedOnly[k] && !pv.IsKnown()) {
			continue
		}
		if opaque[k] && pv.IsKnown() && !pv.IsNull() && sv.IsKnown() && !sv.IsNull() {
			var a, b string
			var ja, jb any
			if pv.As(&a) == nil && sv.As(&b) == nil && json.Unmarshal([]byte(a), &ja) == nil && json.Unmarshal([]byte(b), &jb) == nil && reflect.DeepEqual(ja, jb) {
				continue
			}
		}
		return false
	}
	return true
}
