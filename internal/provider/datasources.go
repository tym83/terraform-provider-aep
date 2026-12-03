package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-jsontypes/jsontypes"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tym83/terraform-provider-aep/internal/aepapi"
	"github.com/tym83/terraform-provider-aep/internal/crdschema"
)

type baseDataSource struct{ clients *Clients }

func (d *baseDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.clients = clientsFrom(req.ProviderData, &resp.Diagnostics)
}

func (d *baseDataSource) read(diags *diag.Diagnostics) *aepapi.Read {
	if d.clients == nil || d.clients.Read == nil {
		diags.AddError("The read API is not configured", "Set read_api_url (or AEP_READ_API_URL) and an OIDC token in the provider configuration.")
		return nil
	}
	return d.clients.Read
}

func conditionsSchema() schema.ListNestedAttribute {
	return schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
		"type": schema.StringAttribute{Computed: true}, "status": schema.StringAttribute{Computed: true},
		"reason": schema.StringAttribute{Computed: true}, "message": schema.StringAttribute{Computed: true},
	}}}
}

// ---- aep_organization ----

// NewOrganizationDataSource returns aep_organization.
func NewOrganizationDataSource() datasource.DataSource { return &organizationDataSource{} }

type organizationDataSource struct{ baseDataSource }

func (d *organizationDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_organization"
}

func (d *organizationDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	k := crdschema.Lookup(aepGroup, "Organization")
	attrs := crdschema.DataSourceAttributes(k.Spec)
	attrs["name"] = schema.StringAttribute{Required: true, MarkdownDescription: "Organization name."}
	attrs["id"] = schema.StringAttribute{Computed: true}
	attrs["uid"] = schema.StringAttribute{Computed: true}
	attrs["ready"] = schema.BoolAttribute{Computed: true}
	attrs["conditions"] = conditionsSchema()
	attrs["status_json"] = schema.StringAttribute{Computed: true, CustomType: jsontypes.NormalizedType{}}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads an AEP Organization from the management cluster, including objects Terraform does not manage (for example Organizations owned by the platform repository).",
		Attributes:          attrs,
	}
}

func (d *organizationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var name types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, pathRoot("name"), &name)...)
	if resp.Diagnostics.HasError() || d.clients == nil {
		return
	}
	api, _, diags := d.clients.Kube(Management)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	k := crdschema.Lookup(aepGroup, "Organization")
	o, err := api.Get(ctx, gvr(k), "", name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read Organization", err.Error())
		return
	}
	if o == nil {
		resp.Diagnostics.AddError("Organization not found", fmt.Sprintf("Organization %q does not exist or is not visible to the configured identity.", name.ValueString()))
		return
	}
	spec, _, _ := unstructured.NestedMap(o.Object, "spec")
	vals, err := crdschema.SpecFromJSON(k.Spec, spec, nil, true)
	if err != nil {
		resp.Diagnostics.AddError("Cannot convert Organization", err.Error())
		return
	}
	vals["name"] = tftypes.NewValue(tftypes.String, o.GetName())
	vals["id"] = tftypes.NewValue(tftypes.String, o.GetName())
	r := &kubeResource{def: &kindDef{Kind: k, StatusJSON: true}}
	tmp := values{}
	r.setComputed(tmp, "", o)
	for _, a := range []string{"uid", "ready", "conditions", "status_json"} {
		vals[a] = tmp[a]
	}
	resp.State.Raw = tftypes.NewValue(req.Config.Raw.Type(), map[string]tftypes.Value(vals))
}

// ---- aep_environments ----

// NewEnvironmentsDataSource returns aep_environments.
func NewEnvironmentsDataSource() datasource.DataSource { return &environmentsDataSource{} }

type environmentsDataSource struct{ baseDataSource }

type environmentModel struct {
	Name              types.String `tfsdk:"name"`
	Tier              types.String `tfsdk:"tier"`
	ChangeModel       types.String `tfsdk:"change_model"`
	DataPlaneExternal types.String `tfsdk:"data_plane_external"`
	Protected         types.Bool   `tfsdk:"protected"`
	Position          types.Int64  `tfsdk:"position"`
}

type environmentsModel struct {
	ID           types.String `tfsdk:"id"`
	Organization types.String `tfsdk:"organization"`
	Environments types.List   `tfsdk:"environments"`
}

var environmentAttrTypes = map[string]attr.Type{
	"name": types.StringType, "tier": types.StringType, "change_model": types.StringType,
	"data_plane_external": types.StringType, "protected": types.BoolType, "position": types.Int64Type,
}

func (d *environmentsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_environments"
}

func (d *environmentsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The environments of an organization in pipeline order, as declared on its Organization. " +
			"`protected` marks environments that Terraform does not write to directly (production tier or change model `required`): " +
			"changes there go through `aep_change_request`.",
		Attributes: map[string]schema.Attribute{
			"id":           schema.StringAttribute{Computed: true},
			"organization": schema.StringAttribute{Required: true},
			"environments": schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"name":                schema.StringAttribute{Computed: true},
				"tier":                schema.StringAttribute{Computed: true, MarkdownDescription: "`nonprod` or `prod`."},
				"change_model":        schema.StringAttribute{Computed: true, MarkdownDescription: "`none` or `required`."},
				"data_plane_external": schema.StringAttribute{Computed: true, MarkdownDescription: "External data plane name, if the environment runs on an external cluster."},
				"protected":           schema.BoolAttribute{Computed: true},
				"position":            schema.Int64Attribute{Computed: true, MarkdownDescription: "Zero-based position in the promotion pipeline."},
			}}},
		},
	}
}

func (d *environmentsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m environmentsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() || d.clients == nil {
		return
	}
	api, _, diags := d.clients.Kube(Management)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	o, err := api.Get(ctx, gvr(crdschema.Lookup(aepGroup, "Organization")), "", m.Organization.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read Organization", err.Error())
		return
	}
	if o == nil {
		resp.Diagnostics.AddError("Organization not found", fmt.Sprintf("Organization %q does not exist.", m.Organization.ValueString()))
		return
	}
	envs := environmentsOf(o)
	m.ID = m.Organization
	var dd diag.Diagnostics
	m.Environments, dd = types.ListValueFrom(ctx, types.ObjectType{AttrTypes: environmentAttrTypes}, envs)
	resp.Diagnostics.Append(dd...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func environmentsOf(o *unstructured.Unstructured) []environmentModel {
	list, _, _ := unstructured.NestedSlice(o.Object, "spec", "environments")
	out := make([]environmentModel, 0, len(list))
	for i, raw := range list {
		e, _ := raw.(map[string]any)
		s := func(k string) string { v, _ := e[k].(string); return v }
		ext := ""
		if dp, ok := e["dataPlane"].(map[string]any); ok {
			ext, _ = dp["external"].(string)
		}
		out = append(out, environmentModel{
			Name: types.StringValue(s("name")), Tier: types.StringValue(s("tier")), ChangeModel: types.StringValue(s("changeModel")),
			DataPlaneExternal: strOrNull(ext), Protected: types.BoolValue(s("tier") == "prod" || s("changeModel") == "required"),
			Position: types.Int64Value(int64(i)),
		})
	}
	return out
}

// ---- aep_services ----

// NewServicesDataSource returns aep_services.
func NewServicesDataSource() datasource.DataSource { return &servicesDataSource{} }

type servicesDataSource struct{ baseDataSource }

type serviceModel struct {
	Name                 types.String `tfsdk:"name"`
	Kind                 types.String `tfsdk:"kind"`
	Labels               types.Map    `tfsdk:"labels"`
	ApplicationName      types.String `tfsdk:"application_name"`
	ApplicationNamespace types.String `tfsdk:"application_namespace"`
	ConsoleURL           types.String `tfsdk:"console_url"`
	Ready                types.Bool   `tfsdk:"ready"`
}

var serviceAttrTypes = map[string]attr.Type{
	"name": types.StringType, "kind": types.StringType, "labels": types.MapType{ElemType: types.StringType},
	"application_name": types.StringType, "application_namespace": types.StringType, "console_url": types.StringType, "ready": types.BoolType,
}

type servicesModel struct {
	ID           types.String `tfsdk:"id"`
	Organization types.String `tfsdk:"organization"`
	Services     types.List   `tfsdk:"services"`
}

func (d *servicesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_services"
}

func (d *servicesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Managed services and clusters of an organization from the AEP read API (`GET /v1/organizations/{org}/services`). Requires organization membership.",
		Attributes: map[string]schema.Attribute{
			"id":           schema.StringAttribute{Computed: true},
			"organization": schema.StringAttribute{Required: true},
			"services": schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"name":                  schema.StringAttribute{Computed: true, MarkdownDescription: "`<namespace>/<kind>/<name>`."},
				"kind":                  schema.StringAttribute{Computed: true, MarkdownDescription: "`service` or `cluster`."},
				"labels":                schema.MapAttribute{Computed: true, ElementType: types.StringType},
				"application_name":      schema.StringAttribute{Computed: true},
				"application_namespace": schema.StringAttribute{Computed: true},
				"console_url":           schema.StringAttribute{Computed: true},
				"ready":                 schema.BoolAttribute{Computed: true, MarkdownDescription: "The claim reports Ready=True for its current generation."},
			}}},
		},
	}
}

type serviceView struct {
	Name        string            `json:"name"`
	Kind        string            `json:"kind"`
	Labels      map[string]string `json:"labels"`
	Application struct {
		Name       string `json:"name"`
		Namespace  string `json:"namespace"`
		ConsoleURL string `json:"consoleUrl"`
	} `json:"application"`
	Claim struct {
		Generation int64             `json:"generation"`
		Conditions []aepapiCondition `json:"conditions"`
	} `json:"claim"`
}

type aepapiCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

func (d *servicesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m servicesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	api := d.read(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	raw, err := api.Organization(ctx, m.Organization.ValueString(), "services")
	if err != nil {
		resp.Diagnostics.AddError("Cannot read services", err.Error())
		return
	}
	var body struct {
		Items []serviceView `json:"items"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		resp.Diagnostics.AddError("Unexpected read API response", err.Error())
		return
	}
	items := make([]serviceModel, 0, len(body.Items))
	for _, s := range body.Items {
		labels, dd := types.MapValueFrom(ctx, types.StringType, s.Labels)
		resp.Diagnostics.Append(dd...)
		ready := false
		for _, c := range s.Claim.Conditions {
			if c.Type == "Ready" && c.Status == "True" && (c.ObservedGeneration == 0 || c.ObservedGeneration >= s.Claim.Generation) {
				ready = true
			}
		}
		items = append(items, serviceModel{types.StringValue(s.Name), types.StringValue(s.Kind), labels,
			types.StringValue(s.Application.Name), types.StringValue(s.Application.Namespace), strOrNull(s.Application.ConsoleURL), types.BoolValue(ready)})
	}
	m.ID = m.Organization
	var dd diag.Diagnostics
	m.Services, dd = types.ListValueFrom(ctx, types.ObjectType{AttrTypes: serviceAttrTypes}, items)
	resp.Diagnostics.Append(dd...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// ---- aep_compliance ----

// NewComplianceDataSource returns aep_compliance.
func NewComplianceDataSource() datasource.DataSource { return &complianceDataSource{} }

type complianceDataSource struct{ baseDataSource }

type complianceTierModel struct {
	Tier         types.String         `tfsdk:"tier"`
	Stale        types.Bool           `tfsdk:"stale"`
	CollectedAt  types.String         `tfsdk:"collected_at"`
	SnapshotJSON jsontypes.Normalized `tfsdk:"snapshot_json"`
}

var complianceAttrTypes = map[string]attr.Type{
	"tier": types.StringType, "stale": types.BoolType, "collected_at": types.StringType, "snapshot_json": jsontypes.NormalizedType{},
}

type complianceModel struct {
	ID           types.String `tfsdk:"id"`
	Organization types.String `tfsdk:"organization"`
	Tiers        types.List   `tfsdk:"tiers"`
}

func (d *complianceDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_compliance"
}

func (d *complianceDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Compliance snapshots per tier from the AEP read API (`GET /v1/organizations/{org}/compliance`). " +
			"A tier without a recent snapshot is reported with `stale = true` and no snapshot; it is never reported as compliant.",
		Attributes: map[string]schema.Attribute{
			"id":           schema.StringAttribute{Computed: true},
			"organization": schema.StringAttribute{Required: true},
			"tiers": schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"tier":          schema.StringAttribute{Computed: true},
				"stale":         schema.BoolAttribute{Computed: true},
				"collected_at":  schema.StringAttribute{Computed: true},
				"snapshot_json": schema.StringAttribute{Computed: true, CustomType: jsontypes.NormalizedType{}, MarkdownDescription: "The snapshot as JSON; its schema is versioned by AEP."},
			}}},
		},
	}
}

func (d *complianceDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m complianceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	api := d.read(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	raw, err := api.Organization(ctx, m.Organization.ValueString(), "compliance")
	if err != nil {
		resp.Diagnostics.AddError("Cannot read compliance", err.Error())
		return
	}
	var body struct {
		Items []struct {
			Tier     string          `json:"tier"`
			Stale    bool            `json:"stale"`
			Snapshot json.RawMessage `json:"snapshot"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		resp.Diagnostics.AddError("Unexpected read API response", err.Error())
		return
	}
	tiers := make([]complianceTierModel, 0, len(body.Items))
	for _, t := range body.Items {
		tm := complianceTierModel{Tier: types.StringValue(t.Tier), Stale: types.BoolValue(t.Stale), CollectedAt: types.StringNull(), SnapshotJSON: jsontypes.NewNormalizedNull()}
		if len(t.Snapshot) > 0 && string(t.Snapshot) != "null" {
			tm.SnapshotJSON = jsontypes.NewNormalizedValue(string(t.Snapshot))
			var s struct {
				CollectedAt string `json:"collectedAt"`
			}
			if json.Unmarshal(t.Snapshot, &s) == nil {
				tm.CollectedAt = strOrNull(s.CollectedAt)
			}
		}
		tiers = append(tiers, tm)
	}
	m.ID = m.Organization
	var dd diag.Diagnostics
	m.Tiers, dd = types.ListValueFrom(ctx, types.ObjectType{AttrTypes: complianceAttrTypes}, tiers)
	resp.Diagnostics.Append(dd...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// ---- aep_me ----

// NewMeDataSource returns aep_me.
func NewMeDataSource() datasource.DataSource { return &meDataSource{} }

type meDataSource struct{ baseDataSource }

type membershipModel struct {
	Name          types.String `tfsdk:"name"`
	Roles         types.List   `tfsdk:"roles"`
	ArgoCDURL     types.String `tfsdk:"argocd_url"`
	RepositoryURL types.String `tfsdk:"repository_url"`
}

var membershipAttrTypes = map[string]attr.Type{
	"name": types.StringType, "roles": types.ListType{ElemType: types.StringType}, "argocd_url": types.StringType, "repository_url": types.StringType,
}

type meModel struct {
	ID            types.String `tfsdk:"id"`
	Username      types.String `tfsdk:"username"`
	Organizations types.List   `tfsdk:"organizations"`
}

func (d *meDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_me"
}

func (d *meDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The caller's identity and organization memberships as AEP sees them (`GET /v1/me`). Useful to check which OIDC identity Terraform runs with.",
		Attributes: map[string]schema.Attribute{
			"id":       schema.StringAttribute{Computed: true},
			"username": schema.StringAttribute{Computed: true},
			"organizations": schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"name":           schema.StringAttribute{Computed: true},
				"roles":          schema.ListAttribute{Computed: true, ElementType: types.StringType},
				"argocd_url":     schema.StringAttribute{Computed: true},
				"repository_url": schema.StringAttribute{Computed: true},
			}}},
		},
	}
}

func (d *meDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	api := d.read(&resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	me, err := api.Me(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Cannot read /v1/me", err.Error())
		return
	}
	orgs := make([]membershipModel, 0, len(me.Organizations))
	for _, o := range me.Organizations {
		roles, dd := types.ListValueFrom(ctx, types.StringType, o.Roles)
		resp.Diagnostics.Append(dd...)
		orgs = append(orgs, membershipModel{types.StringValue(o.Name), roles, strOrNull(o.ArgoCDURL), strOrNull(o.RepositoryURL)})
	}
	m := meModel{ID: types.StringValue(me.Username), Username: types.StringValue(me.Username)}
	var dd diag.Diagnostics
	m.Organizations, dd = types.ListValueFrom(ctx, types.ObjectType{AttrTypes: membershipAttrTypes}, orgs)
	resp.Diagnostics.Append(dd...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// ---- aep_change_request ----

// NewChangeRequestDataSource returns the aep_change_request data source.
func NewChangeRequestDataSource() datasource.DataSource { return &changeRequestDataSource{} }

type changeRequestDataSource struct{ baseDataSource }

type changeRequestDSModel struct {
	ID              types.String         `tfsdk:"id"`
	Organization    types.String         `tfsdk:"organization"`
	Name            types.String         `tfsdk:"name"`
	Operation       types.String         `tfsdk:"operation"`
	Model           types.String         `tfsdk:"model"`
	TargetKind      types.String         `tfsdk:"target_kind"`
	TargetName      types.String         `tfsdk:"target_name"`
	TargetProject   types.String         `tfsdk:"target_project"`
	TargetEnv       types.String         `tfsdk:"target_environment"`
	Desired         jsontypes.Normalized `tfsdk:"desired"`
	Justification   types.String         `tfsdk:"justification"`
	Requester       types.String         `tfsdk:"requester"`
	Phase           types.String         `tfsdk:"phase"`
	PendingApproval types.Bool           `tfsdk:"pending_approval"`
	Approvals       types.List           `tfsdk:"approvals"`
	Conditions      types.List           `tfsdk:"conditions"`
}

func (d *changeRequestDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_change_request"
}

func (d *changeRequestDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	c := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, MarkdownDescription: desc}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads a change request through the Change API (`GET /v1/changes/{org}/{name}`), for example one created in the portal or from a ProductionRelease.",
		Attributes: map[string]schema.Attribute{
			"id":                 c("`<organization>/<name>`."),
			"organization":       schema.StringAttribute{Required: true},
			"name":               schema.StringAttribute{Required: true},
			"operation":          c(""),
			"model":              c(""),
			"target_kind":        c(""),
			"target_name":        c(""),
			"target_project":     c(""),
			"target_environment": c(""),
			"desired":            schema.StringAttribute{Computed: true, CustomType: jsontypes.NormalizedType{}},
			"justification":      c(""),
			"requester":          c(""),
			"phase":              c(""),
			"pending_approval":   schema.BoolAttribute{Computed: true},
			"approvals": schema.ListNestedAttribute{Computed: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"user": schema.StringAttribute{Computed: true}, "role": schema.StringAttribute{Computed: true},
				"decision": schema.StringAttribute{Computed: true}, "time": schema.StringAttribute{Computed: true},
				"source": schema.StringAttribute{Computed: true},
			}}},
			"conditions": conditionsSchema(),
		},
	}
}

func (d *changeRequestDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m changeRequestDSModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if d.clients == nil || d.clients.Changes == nil {
		resp.Diagnostics.AddError("The Change API is not configured", "Set change_api_url (or AEP_CHANGE_API_URL) and an OIDC token.")
		return
	}
	view, err := d.clients.Changes.Get(ctx, m.Organization.ValueString(), m.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read change request", err.Error())
		return
	}
	var full changeRequestModel
	resp.Diagnostics.Append(full.fill(ctx, view, true)...)
	m.ID, m.Operation, m.Model, m.Justification, m.Requester = full.ID, full.Operation, full.Model, full.Justification, full.Requester
	m.TargetKind, m.TargetName, m.TargetProject, m.TargetEnv = full.Target.Kind, full.Target.Name, full.Target.Project, full.Target.Environment
	m.Desired, m.Phase, m.PendingApproval, m.Approvals, m.Conditions = full.Desired, full.Phase, full.PendingApproval, full.Approvals, full.Conditions
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}
