package provider

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/tym83/terraform-provider-aep/internal/aepapi"
	"github.com/tym83/terraform-provider-aep/internal/crdschema"
)

// Operations the CRD declares but the change controller does not execute
// (or only records) at the supported AEP version. Waiting for them to be
// applied would never finish, so it is refused at plan time.
var unexecutedOperations = map[string]string{
	"organization-change":  "is recorded for approval but not executed by the change controller",
	"resource-restore":     "is recorded for approval but not executed by the change controller",
	"machine-approve":      "is recorded for approval but not executed by the change controller",
	"machine-decommission": "is recorded for approval but not executed by the change controller",
	"breakglass":           "is recorded without granting access by default",
}

const (
	waitSubmitted = "submitted"
	waitDecided   = "decided"
	waitApplied   = "applied"
)

type changeTargetModel struct {
	Kind        types.String `tfsdk:"kind"`
	Name        types.String `tfsdk:"name"`
	Project     types.String `tfsdk:"project"`
	Environment types.String `tfsdk:"environment"`
}

type changeWindowModel struct {
	Start types.String `tfsdk:"start"`
	End   types.String `tfsdk:"end"`
}

type changeRequestModel struct {
	ID              types.String         `tfsdk:"id"`
	Organization    types.String         `tfsdk:"organization"`
	Operation       types.String         `tfsdk:"operation"`
	Model           types.String         `tfsdk:"model"`
	Target          *changeTargetModel   `tfsdk:"target"`
	Desired         jsontypes.Normalized `tfsdk:"desired"`
	Justification   types.String         `tfsdk:"justification"`
	Window          *changeWindowModel   `tfsdk:"window"`
	ExternalRef     types.String         `tfsdk:"external_ref"`
	IdempotencyKey  types.String         `tfsdk:"idempotency_key"`
	WaitFor         types.String         `tfsdk:"wait_for"`
	WaitTimeout     types.String         `tfsdk:"wait_timeout"`
	FailOnRejection types.Bool           `tfsdk:"fail_on_rejection"`
	Name            types.String         `tfsdk:"name"`
	Namespace       types.String         `tfsdk:"namespace"`
	UID             types.String         `tfsdk:"uid"`
	Requester       types.String         `tfsdk:"requester"`
	Phase           types.String         `tfsdk:"phase"`
	PendingApproval types.Bool           `tfsdk:"pending_approval"`
	TargetKey       types.String         `tfsdk:"target_key"`
	Attempts        types.Int64          `tfsdk:"attempts"`
	Approvals       types.List           `tfsdk:"approvals"`
	Conditions      types.List           `tfsdk:"conditions"`
}

var approvalAttrTypes = map[string]attr.Type{
	"user": types.StringType, "role": types.StringType, "decision": types.StringType, "time": types.StringType, "source": types.StringType,
}

func enumOf(k *crdschema.Kind, p string) []string {
	n := k.Spec.Child(p)
	out := make([]string, 0, len(n.Enum))
	for _, e := range n.Enum {
		out = append(out, fmt.Sprint(e))
	}
	return out
}

// NewChangeRequestResource returns aep_change_request.
func NewChangeRequestResource() resource.Resource { return &changeRequestResource{} }

type changeRequestResource struct{ clients *Clients }

var (
	_ resource.ResourceWithConfigure      = &changeRequestResource{}
	_ resource.ResourceWithImportState    = &changeRequestResource{}
	_ resource.ResourceWithModifyPlan     = &changeRequestResource{}
	_ resource.ResourceWithValidateConfig = &changeRequestResource{}
)

func (r *changeRequestResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_change_request"
}

func (r *changeRequestResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.clients = clientsFrom(req.ProviderData, &resp.Diagnostics)
}

func (r *changeRequestResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	k := crdschema.Lookup(aepGroup, "ChangeRequest")
	rr := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "A governed change submitted to the AEP Change API: an immutable receipt.\n\n" +
			"Create submits the request with the caller's own OIDC identity (service accounts are refused) and a stable `Idempotency-Key`, " +
			"so re-running an apply after a timeout returns the same change instead of a duplicate. Refresh reads its current phase and approvals. " +
			"Approval happens in AEP (portal, ITSM or the Change API) by a different person; Terraform never approves. " +
			"There is no update: changing any request field submits a new change. Destroy only removes the receipt from state: " +
			"the change stays in AEP, because the Change API has no cancel or delete, and destroying a receipt is never a rollback.\n\n" +
			"Import ID: `<organization>/<name>`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{Computed: true, MarkdownDescription: "`<organization>/<name>`.", PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"organization": schema.StringAttribute{Required: true, PlanModifiers: rr, Validators: []validator.String{stringvalidator.LengthBetween(1, 63)},
				MarkdownDescription: "Organization the change belongs to."},
			"operation": schema.StringAttribute{Required: true, PlanModifiers: rr, Validators: []validator.String{stringvalidator.OneOf(enumOf(k, "operation")...)},
				MarkdownDescription: "Operation, for example `promote`, `rollback`, `resource-update`, `decommission` or `cluster-attach`."},
			"model": schema.StringAttribute{Required: true, PlanModifiers: rr, Validators: []validator.String{stringvalidator.OneOf(enumOf(k, "model")...)},
				MarkdownDescription: "Change model: `standard`, `normal` or `emergency`."},
			"target": schema.SingleNestedAttribute{Required: true, PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
				MarkdownDescription: "What the change applies to. Component, Resource and Project targets map to the ReleaseBinding, ResourceReleaseBinding and ProjectReleaseBinding of `environment`.",
				Attributes: map[string]schema.Attribute{
					"kind":        schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.OneOf(enumOf(k, "target.kind")...)}},
					"name":        schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.LengthBetween(1, 63)}},
					"project":     schema.StringAttribute{Optional: true, Validators: []validator.String{stringvalidator.LengthAtMost(63)}},
					"environment": schema.StringAttribute{Optional: true, Validators: []validator.String{stringvalidator.LengthAtMost(63)}},
				}},
			"desired": schema.StringAttribute{Optional: true, CustomType: jsontypes.NormalizedType{}, PlanModifiers: rr,
				MarkdownDescription: "Operation payload as JSON (`jsonencode`). promote/rollback: `{releaseName}`; resource-update: `resourceRelease`, `resourceTypeEnvironmentConfigs`, `retainPolicy`; decommission: `{deleteData}`; breakglass: `{duration}`."},
			"justification": schema.StringAttribute{Required: true, PlanModifiers: rr, Validators: []validator.String{stringvalidator.LengthAtLeast(1)}},
			"window": schema.SingleNestedAttribute{Optional: true, PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
				MarkdownDescription: "Maintenance window (RFC 3339 timestamps).",
				Attributes: map[string]schema.Attribute{
					"start": schema.StringAttribute{Required: true},
					"end":   schema.StringAttribute{Required: true},
				}},
			"external_ref": schema.StringAttribute{Optional: true, PlanModifiers: rr, MarkdownDescription: "Reference in an external system, such as an ITSM ticket."},
			"idempotency_key": schema.StringAttribute{Optional: true, Computed: true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace(), stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "Idempotency key. Defaults to a hash of the request, so an identical request resolves to the same change; set it explicitly to submit an identical request again as a new change."},
			"wait_for": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(waitSubmitted),
				Validators: []validator.String{stringvalidator.OneOf(waitSubmitted, waitDecided, waitApplied)},
				MarkdownDescription: "`submitted` (default) returns once AEP accepted the request; `decided` waits for an approval decision; `applied` waits until the change was executed. " +
					"A change still pending approval when the wait ends is reported as a warning, never as success."},
			"wait_timeout":      schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("30m"), Validators: []validator.String{durationValidator{}}, MarkdownDescription: "Upper bound of the wait. Default `30m`."},
			"fail_on_rejection": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true), MarkdownDescription: "Report Rejected, Failed and Expired changes as errors. Default `true`."},
			"name":              schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}, MarkdownDescription: "ChangeRequest object name; use it as `change_request_ref`."},
			"namespace":         schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}, MarkdownDescription: "Management namespace of the ChangeRequest."},
			"uid":               schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"requester":         schema.StringAttribute{Computed: true, PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}, MarkdownDescription: "Requester taken from the verified token."},
			"phase":             schema.StringAttribute{Computed: true, MarkdownDescription: "Current phase: Pending, Approved, Scheduled, Applying, Applied, Rejected, Failed, Expired or Superseded."},
			"pending_approval":  schema.BoolAttribute{Computed: true, MarkdownDescription: "True while the change waits for a human decision."},
			"target_key":        schema.StringAttribute{Computed: true},
			"attempts":          schema.Int64Attribute{Computed: true},
			"approvals": schema.ListNestedAttribute{Computed: true, MarkdownDescription: "Recorded decisions.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"user": schema.StringAttribute{Computed: true}, "role": schema.StringAttribute{Computed: true},
					"decision": schema.StringAttribute{Computed: true}, "time": schema.StringAttribute{Computed: true},
					"source": schema.StringAttribute{Computed: true},
				}}},
			"conditions": schema.ListNestedAttribute{Computed: true,
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"type": schema.StringAttribute{Computed: true}, "status": schema.StringAttribute{Computed: true},
					"reason": schema.StringAttribute{Computed: true}, "message": schema.StringAttribute{Computed: true},
				}}},
		},
	}
}

func (r *changeRequestResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m changeRequestModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	op := m.Operation.ValueString()
	if why, ok := unexecutedOperations[op]; ok && m.WaitFor.ValueString() == waitApplied {
		resp.Diagnostics.AddAttributeError(path.Root("wait_for"), "Operation is not executed automatically",
			fmt.Sprintf("Operation %q %s at the supported AEP version, so waiting for it to be applied would never finish. Use wait_for = \"decided\" or \"submitted\".", op, why))
	}
	if !m.Desired.IsNull() && !m.Desired.IsUnknown() {
		var v any
		if json.Unmarshal([]byte(m.Desired.ValueString()), &v) == nil {
			if _, ok := v.(map[string]any); !ok {
				resp.Diagnostics.AddAttributeError(path.Root("desired"), "desired must be a JSON object", "Use jsonencode({ ... }).")
			}
		}
	}
	if m.Window != nil {
		for name, v := range map[string]types.String{"start": m.Window.Start, "end": m.Window.End} {
			if v.IsUnknown() || v.IsNull() {
				continue
			}
			if _, err := time.Parse(time.RFC3339, v.ValueString()); err != nil {
				resp.Diagnostics.AddAttributeError(path.Root("window").AtName(name), "Invalid timestamp", "Expected RFC 3339, for example 2026-12-05T22:00:00Z.")
			}
		}
	}
}

func (m *changeRequestModel) request() (aepapi.CreateChange, bool) {
	if m.Target == nil {
		return aepapi.CreateChange{}, false
	}
	vals := []attr.Value{m.Organization, m.Operation, m.Model, m.Justification, m.ExternalRef, m.Desired,
		m.Target.Kind, m.Target.Name, m.Target.Project, m.Target.Environment}
	if m.Window != nil {
		vals = append(vals, m.Window.Start, m.Window.End)
	}
	for _, v := range vals {
		if v.IsUnknown() {
			return aepapi.CreateChange{}, false
		}
	}
	req := aepapi.CreateChange{
		Organization:  m.Organization.ValueString(),
		Operation:     m.Operation.ValueString(),
		Model:         m.Model.ValueString(),
		Justification: m.Justification.ValueString(),
		ExternalRef:   m.ExternalRef.ValueString(),
		Target: aepapi.ChangeTarget{
			Kind: m.Target.Kind.ValueString(), Name: m.Target.Name.ValueString(),
			Project: m.Target.Project.ValueString(), Environment: m.Target.Environment.ValueString(),
		},
	}
	if !m.Desired.IsNull() {
		req.Desired = json.RawMessage(m.Desired.ValueString())
	}
	if m.Window != nil {
		req.Window = &aepapi.ChangeWindow{Start: m.Window.Start.ValueString(), End: m.Window.End.ValueString()}
	}
	return req, true
}

func (r *changeRequestResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		if !req.State.Raw.IsNull() {
			resp.Diagnostics.AddWarning("The change request stays in AEP",
				"Destroying aep_change_request only removes the receipt from Terraform state. AEP has no cancel or delete for change requests, and removing a receipt does not roll anything back.")
		}
		return
	}
	var m changeRequestModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if m.IdempotencyKey.IsUnknown() {
		if body, ok := m.request(); ok {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("idempotency_key"), body.IdempotencyKey())...)
		}
	}
}

func (r *changeRequestResource) changes(diags *diag.Diagnostics) *aepapi.Changes {
	if r.clients == nil || r.clients.Changes == nil {
		diags.AddError("The Change API is not configured", "Set change_api_url (or AEP_CHANGE_API_URL) and an OIDC token in the provider configuration.")
		return nil
	}
	return r.clients.Changes
}

func (r *changeRequestResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m changeRequestModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	api := r.changes(&resp.Diagnostics)
	if api == nil {
		return
	}
	body, _ := m.request()
	key := m.IdempotencyKey.ValueString()
	if key == "" {
		key = body.IdempotencyKey()
	}
	m.IdempotencyKey = types.StringValue(key)
	view, err := api.Submit(ctx, key, body)
	if err != nil {
		resp.Diagnostics.AddError("Change request was not accepted", submitErrorDetail(err))
		return
	}
	if view.Request == nil {
		resp.Diagnostics.AddError("Unexpected Change API response", "The response carries no request.")
		return
	}
	resp.Diagnostics.Append(m.fill(ctx, view, false)...)
	// Save the receipt before waiting so an interrupted wait never loses it.
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.wait(ctx, api, &m, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func submitErrorDetail(err error) string {
	switch aepapi.StatusCode(err) {
	case 409:
		return err.Error() + "\n\nThe idempotency key was already used for a different request by you. Set a new idempotency_key to submit this request."
	case 403:
		return err.Error() + "\n\nThe Change API refused the caller. Changes must be requested by a human member of the organization with the developer, platform or admin role."
	case 401:
		return err.Error() + "\n\nThe OIDC token was not accepted; log in again."
	}
	return err.Error()
}

func (r *changeRequestResource) wait(ctx context.Context, api *aepapi.Changes, m *changeRequestModel, diags *diag.Diagnostics) {
	target := m.WaitFor.ValueString()
	timeout, _ := time.ParseDuration(m.WaitTimeout.ValueString())
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	org, name := m.Organization.ValueString(), m.Name.ValueString()
	for {
		phase := m.Phase.ValueString()
		if aepapi.Terminal(phase) && phase != "Applied" {
			if m.FailOnRejection.ValueBool() {
				diags.AddError("Change request "+phase, fmt.Sprintf("Change %s/%s ended in phase %s.%s", org, name, phase, conditionSummary(ctx, m)))
			} else {
				diags.AddWarning("Change request "+phase, fmt.Sprintf("Change %s/%s ended in phase %s.", org, name, phase))
			}
			return
		}
		switch target {
		case waitSubmitted:
			if !aepapi.Decided(phase) {
				diags.AddWarning("Change request is pending approval",
					fmt.Sprintf("Change %s/%s was submitted and waits for approval (phase %q). Nothing has been applied yet; refresh to see its progress.", org, name, phase))
			}
			return
		case waitDecided:
			if aepapi.Decided(phase) {
				return
			}
		case waitApplied:
			if phase == "Applied" {
				return
			}
		}
		if time.Now().After(deadline) {
			diags.AddWarning("Change request is not finished",
				fmt.Sprintf("Change %s/%s is in phase %q after waiting %s for %q. It was not applied by Terraform; refresh later to see its progress.", org, name, phase, timeout, target))
			return
		}
		select {
		case <-ctx.Done():
			diags.AddWarning("Wait interrupted", fmt.Sprintf("Change %s/%s is in phase %q.", org, name, phase))
			return
		case <-time.After(10 * time.Second):
		}
		view, err := api.Get(ctx, org, name)
		if err != nil {
			diags.AddWarning("Cannot poll the change request", err.Error())
			return
		}
		diags.Append(m.fill(ctx, view, false)...)
	}
}

func conditionSummary(ctx context.Context, m *changeRequestModel) string {
	var conds []conditionModel
	if m.Conditions.IsNull() || m.Conditions.IsUnknown() {
		return ""
	}
	_ = m.Conditions.ElementsAs(ctx, &conds, false)
	var parts []string
	for _, c := range conds {
		if c.Message.ValueString() != "" {
			parts = append(parts, c.Type.ValueString()+": "+c.Message.ValueString())
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, "; ")
}

type conditionModel struct {
	Type    types.String `tfsdk:"type"`
	Status  types.String `tfsdk:"status"`
	Reason  types.String `tfsdk:"reason"`
	Message types.String `tfsdk:"message"`
}

type approvalModel struct {
	User     types.String `tfsdk:"user"`
	Role     types.String `tfsdk:"role"`
	Decision types.String `tfsdk:"decision"`
	Time     types.String `tfsdk:"time"`
	Source   types.String `tfsdk:"source"`
}

func strOrNull(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

// fill copies the server view into m. With full=true (import) the request
// fields are taken from the server too.
func (m *changeRequestModel) fill(ctx context.Context, view *aepapi.ChangeView, full bool) diag.Diagnostics {
	var diags diag.Diagnostics
	cr := view.Request
	m.ID = types.StringValue(cr.Spec.Organization + "/" + cr.Metadata.Name)
	m.Name = types.StringValue(cr.Metadata.Name)
	m.Namespace = types.StringValue(cr.Metadata.Namespace)
	m.UID = types.StringValue(cr.Metadata.UID)
	m.Requester = types.StringValue(cr.Spec.Requester)
	m.Phase = types.StringValue(cr.Status.Phase)
	m.PendingApproval = types.BoolValue(!aepapi.Decided(cr.Status.Phase))
	m.TargetKey = types.StringValue(cr.Status.TargetKey)
	m.Attempts = types.Int64Value(cr.Status.Attempts)
	approvals := make([]approvalModel, 0, len(cr.Status.Approvals))
	for _, a := range cr.Status.Approvals {
		approvals = append(approvals, approvalModel{types.StringValue(a.User), types.StringValue(a.Role), types.StringValue(a.Decision), types.StringValue(a.Time), types.StringValue(a.Source)})
	}
	var d diag.Diagnostics
	m.Approvals, d = types.ListValueFrom(ctx, types.ObjectType{AttrTypes: approvalAttrTypes}, approvals)
	diags.Append(d...)
	conds := make([]conditionModel, 0, len(cr.Status.Conditions))
	for _, c := range cr.Status.Conditions {
		conds = append(conds, conditionModel{types.StringValue(c.Type), types.StringValue(c.Status), types.StringValue(c.Reason), types.StringValue(c.Message)})
	}
	m.Conditions, d = types.ListValueFrom(ctx, types.ObjectType{AttrTypes: conditionAttrTypes}, conds)
	diags.Append(d...)
	if full {
		s := cr.Spec
		m.Organization = types.StringValue(s.Organization)
		m.Operation = types.StringValue(s.Operation)
		m.Model = types.StringValue(s.Model)
		m.Justification = types.StringValue(s.Justification)
		m.ExternalRef = strOrNull(s.ExternalRef)
		m.Target = &changeTargetModel{types.StringValue(s.Target.Kind), types.StringValue(s.Target.Name), strOrNull(s.Target.Project), strOrNull(s.Target.Environment)}
		if len(s.Desired) > 0 && string(s.Desired) != "null" {
			m.Desired = jsontypes.NewNormalizedValue(string(s.Desired))
		} else {
			m.Desired = jsontypes.NewNormalizedNull()
		}
		if s.Window != nil {
			m.Window = &changeWindowModel{types.StringValue(s.Window.Start), types.StringValue(s.Window.End)}
		}
		m.IdempotencyKey = strOrNull(cr.Metadata.Annot["aep.aenix.io/idempotency-key"])
	}
	return diags
}

func (r *changeRequestResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m changeRequestModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	api := r.changes(&resp.Diagnostics)
	if api == nil {
		return
	}
	org, name, ok := strings.Cut(m.ID.ValueString(), "/")
	if !ok {
		resp.Diagnostics.AddError("Invalid id", "Expected <organization>/<name>.")
		return
	}
	view, err := api.Get(ctx, org, name)
	if aepapi.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Cannot read change request", err.Error())
		return
	}
	imported := m.Operation.IsNull()
	resp.Diagnostics.Append(m.fill(ctx, view, imported)...)
	if imported {
		m.WaitFor = types.StringValue(waitSubmitted)
		m.WaitTimeout = types.StringValue("30m")
		m.FailOnRejection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// Update changes only the wait settings; every request field forces a new
// change.
func (r *changeRequestResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state changeRequestModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.WaitFor, state.WaitTimeout, state.FailOnRejection = plan.WaitFor, plan.WaitTimeout, plan.FailOnRejection
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *changeRequestResource) Delete(ctx context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	// Forget only: the Change API has no cancel or delete.
	_ = ctx
}

func (r *changeRequestResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	org, name, ok := strings.Cut(req.ID, "/")
	if !ok || org == "" || name == "" || strings.Contains(name, "/") {
		resp.Diagnostics.AddError("Invalid import ID", "Expected <organization>/<name>, got "+req.ID)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), org+"/"+name)...)
}
