package crdschema

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-jsontypes/jsontypes"
	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/float64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// AttrType returns the framework type of a node.
func AttrType(n *Node) attr.Type {
	if n.Opaque() {
		return jsontypes.NormalizedType{}
	}
	switch n.Type {
	case "string":
		return types.StringType
	case "integer":
		return types.Int64Type
	case "number":
		return types.Float64Type
	case "boolean":
		return types.BoolType
	case "array":
		elem := AttrType(n.Items)
		if n.ListType == "set" && isPrimitive(n.Items) {
			return types.SetType{ElemType: elem}
		}
		return types.ListType{ElemType: elem}
	case "object":
		if len(n.Properties) > 0 {
			attrs := map[string]attr.Type{}
			for _, k := range n.SortedProperties() {
				p := n.Properties[k]
				attrs[p.TFName] = AttrType(p)
			}
			return types.ObjectType{AttrTypes: attrs}
		}
		return types.MapType{ElemType: AttrType(n.AdditionalProperties)}
	}
	return types.StringType
}

// TFType returns the wire type of a node.
func TFType(n *Node) tftypes.Type {
	return AttrType(n).TerraformType(context.Background())
}

func isPrimitive(n *Node) bool {
	if n == nil || n.Opaque() {
		return false
	}
	switch n.Type {
	case "string", "integer", "number", "boolean":
		return true
	}
	return false
}

func description(n *Node) string {
	// CRD descriptions are wrapped Go comments; join them into one paragraph.
	d := strings.Join(strings.Fields(n.Description), " ")
	var extra []string
	if len(n.Enum) > 0 {
		vals := make([]string, 0, len(n.Enum))
		for _, e := range n.Enum {
			vals = append(vals, fmt.Sprintf("`%v`", e))
		}
		extra = append(extra, "One of "+strings.Join(vals, ", ")+".")
	}
	if n.Default != nil {
		if s, ok := n.Default.(string); ok {
			extra = append(extra, fmt.Sprintf("Server default: `%s`.", s))
		} else if !isEmptyObject(n.Default) {
			extra = append(extra, fmt.Sprintf("Server default: `%v`.", n.Default))
		}
	}
	if n.Opaque() {
		extra = append(extra, "Free-form JSON object encoded as a string (use `jsonencode`); compared semantically.")
	}
	if n.Immutable {
		msg := n.ImmutableMessage
		if msg == "" {
			msg = "immutable"
		}
		extra = append(extra, "Immutable once set ("+strings.TrimSuffix(msg, ".")+"); a change forces replacement.")
	}
	if len(extra) > 0 {
		if d != "" && !strings.HasSuffix(d, ".") {
			d += "."
		}
		d = strings.TrimSpace(d + " " + strings.Join(extra, " "))
	}
	return d
}

func isEmptyObject(v any) bool {
	m, ok := v.(map[string]any)
	return ok && len(m) == 0
}

// ResourceOptions tune generated resource attributes.
type ResourceOptions struct {
	// AllComputed makes every attribute read-only (used for nested outputs).
	AllComputed bool
}

// ResourceAttributes returns resource attributes for every property of node.
func ResourceAttributes(n *Node, opts ResourceOptions) map[string]schema.Attribute {
	out := map[string]schema.Attribute{}
	for _, k := range n.SortedProperties() {
		p := n.Properties[k]
		out[p.TFName] = resourceAttribute(p, n.IsRequired(k) && p.Default == nil, opts)
	}
	return out
}

func rrDesc(n *Node) string {
	d := "Replace the object when this immutable field changes after it was set."
	if n.ImmutableMessage != "" {
		d = n.ImmutableMessage
	}
	return d
}

func resourceAttribute(n *Node, required bool, opts ResourceOptions) schema.Attribute {
	desc := description(n)
	optional := !required && !opts.AllComputed
	computed := opts.AllComputed
	if opts.AllComputed {
		required = false
	}
	if n.Opaque() {
		a := schema.StringAttribute{CustomType: jsontypes.NormalizedType{}, Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
		if n.Immutable && !computed {
			a.PlanModifiers = []planmodifier.String{stringplanmodifier.RequiresReplaceIf(ifSetString, rrDesc(n), rrDesc(n))}
		}
		return a
	}
	switch n.Type {
	case "string":
		a := schema.StringAttribute{Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
		if !computed {
			a.Validators = stringValidators(n)
			if n.Immutable {
				a.PlanModifiers = []planmodifier.String{stringplanmodifier.RequiresReplaceIf(ifSetString, rrDesc(n), rrDesc(n))}
			}
		}
		return a
	case "integer":
		a := schema.Int64Attribute{Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
		if !computed {
			if n.Minimum != nil {
				a.Validators = append(a.Validators, int64validator.AtLeast(int64(*n.Minimum)))
			}
			if n.Maximum != nil {
				a.Validators = append(a.Validators, int64validator.AtMost(int64(*n.Maximum)))
			}
			if n.Immutable {
				a.PlanModifiers = []planmodifier.Int64{int64planmodifier.RequiresReplaceIf(ifSetInt64, rrDesc(n), rrDesc(n))}
			}
		}
		return a
	case "number":
		a := schema.Float64Attribute{Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
		if !computed {
			if n.Minimum != nil {
				a.Validators = append(a.Validators, float64validator.AtLeast(*n.Minimum))
			}
			if n.Immutable {
				a.PlanModifiers = []planmodifier.Float64{float64planmodifier.RequiresReplaceIf(ifSetFloat64, rrDesc(n), rrDesc(n))}
			}
		}
		return a
	case "boolean":
		a := schema.BoolAttribute{Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
		if !computed && n.Immutable {
			a.PlanModifiers = []planmodifier.Bool{boolplanmodifier.RequiresReplaceIf(ifSetBool, rrDesc(n), rrDesc(n))}
		}
		return a
	case "array":
		if isPrimitive(n.Items) || n.Items.Opaque() {
			elem := AttrType(n.Items)
			if n.ListType == "set" && isPrimitive(n.Items) {
				a := schema.SetAttribute{ElementType: elem, Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
				if !computed {
					a.Validators = setValidators(n)
					if n.Immutable {
						a.PlanModifiers = []planmodifier.Set{setplanmodifier.RequiresReplaceIf(ifSetSet, rrDesc(n), rrDesc(n))}
					}
				}
				return a
			}
			a := schema.ListAttribute{ElementType: elem, Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
			if !computed {
				a.Validators = listValidators(n)
				if n.Immutable {
					a.PlanModifiers = []planmodifier.List{listplanmodifier.RequiresReplaceIf(ifSetList, rrDesc(n), rrDesc(n))}
				}
			}
			return a
		}
		a := schema.ListNestedAttribute{
			NestedObject:        schema.NestedAttributeObject{Attributes: ResourceAttributes(n.Items, opts)},
			Required:            required,
			Optional:            optional,
			Computed:            computed,
			MarkdownDescription: desc,
		}
		if !computed {
			a.Validators = listValidators(n)
			if n.Immutable {
				a.PlanModifiers = []planmodifier.List{listplanmodifier.RequiresReplaceIf(ifSetList, rrDesc(n), rrDesc(n))}
			}
		}
		return a
	case "object":
		if len(n.Properties) > 0 {
			a := schema.SingleNestedAttribute{
				Attributes:          ResourceAttributes(n, opts),
				Required:            required,
				Optional:            optional,
				Computed:            computed,
				MarkdownDescription: desc,
			}
			if !computed && n.Immutable {
				a.PlanModifiers = []planmodifier.Object{objectplanmodifier.RequiresReplaceIf(ifSetObject, rrDesc(n), rrDesc(n))}
			}
			return a
		}
		ap := n.AdditionalProperties
		if ap != nil && ap.Type == "object" && len(ap.Properties) > 0 {
			return schema.MapNestedAttribute{
				NestedObject:        schema.NestedAttributeObject{Attributes: ResourceAttributes(ap, opts)},
				Required:            required,
				Optional:            optional,
				Computed:            computed,
				MarkdownDescription: desc,
			}
		}
		a := schema.MapAttribute{ElementType: AttrType(ap), Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
		if !computed && n.Immutable {
			a.PlanModifiers = []planmodifier.Map{mapplanmodifier.RequiresReplaceIf(ifSetMap, rrDesc(n), rrDesc(n))}
		}
		return a
	}
	return schema.StringAttribute{Required: required, Optional: optional, Computed: computed, MarkdownDescription: desc}
}

// The CRD transition rules (`self == oldSelf`) apply only when the old value
// exists, so replacement is planned only for a change of a value that was set.

func ifSetString(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetInt64(_ context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetFloat64(_ context.Context, req planmodifier.Float64Request, resp *float64planmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetBool(_ context.Context, req planmodifier.BoolRequest, resp *boolplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetList(_ context.Context, req planmodifier.ListRequest, resp *listplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetSet(_ context.Context, req planmodifier.SetRequest, resp *setplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetMap(_ context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}
func ifSetObject(_ context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
}

func stringValidators(n *Node) []validator.String {
	var v []validator.String
	if len(n.Enum) > 0 {
		vals := make([]string, 0, len(n.Enum))
		for _, e := range n.Enum {
			vals = append(vals, fmt.Sprint(e))
		}
		v = append(v, stringvalidator.OneOf(vals...))
	}
	switch {
	case n.MinLength != nil && n.MaxLength != nil:
		v = append(v, stringvalidator.LengthBetween(int(*n.MinLength), int(*n.MaxLength)))
	case n.MinLength != nil:
		v = append(v, stringvalidator.LengthAtLeast(int(*n.MinLength)))
	case n.MaxLength != nil:
		v = append(v, stringvalidator.LengthAtMost(int(*n.MaxLength)))
	}
	if n.Pattern != "" {
		// CRD patterns are ECMA-262; only those RE2 accepts are checked here,
		// the API server validates the rest.
		if re, err := regexp.Compile(n.Pattern); err == nil {
			v = append(v, stringvalidator.RegexMatches(re, "must match the CRD pattern "+n.Pattern))
		}
	}
	if n.Format == "date-time" {
		v = append(v, rfc3339Validator{})
	}
	return v
}

func listValidators(n *Node) []validator.List {
	var v []validator.List
	if n.MinItems != nil {
		v = append(v, listvalidator.SizeAtLeast(int(*n.MinItems)))
	}
	if n.MaxItems != nil {
		v = append(v, listvalidator.SizeAtMost(int(*n.MaxItems)))
	}
	if n.Items != nil && isPrimitive(n.Items) && n.Items.Type == "string" {
		if sv := stringValidators(n.Items); len(sv) > 0 {
			v = append(v, listvalidator.ValueStringsAre(sv...))
		}
	}
	return v
}

func setValidators(n *Node) []validator.Set {
	var v []validator.Set
	if n.MinItems != nil {
		v = append(v, setvalidator.SizeAtLeast(int(*n.MinItems)))
	}
	if n.MaxItems != nil {
		v = append(v, setvalidator.SizeAtMost(int(*n.MaxItems)))
	}
	if n.Items != nil && n.Items.Type == "string" {
		if sv := stringValidators(n.Items); len(sv) > 0 {
			v = append(v, setvalidator.ValueStringsAre(sv...))
		}
	}
	return v
}

type rfc3339Validator struct{}

func (rfc3339Validator) Description(context.Context) string {
	return "must be an RFC 3339 date-time"
}
func (r rfc3339Validator) MarkdownDescription(ctx context.Context) string { return r.Description(ctx) }
func (rfc3339Validator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := time.Parse(time.RFC3339, req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid date-time", "Expected an RFC 3339 timestamp such as 2026-12-01T00:00:00Z: "+err.Error())
	}
}

// DataSourceAttributes returns read-only data source attributes for node.
func DataSourceAttributes(n *Node) map[string]dschema.Attribute {
	out := map[string]dschema.Attribute{}
	for _, k := range n.SortedProperties() {
		p := n.Properties[k]
		out[p.TFName] = dataSourceAttribute(p)
	}
	return out
}

func dataSourceAttribute(n *Node) dschema.Attribute {
	desc := description(n)
	if n.Opaque() {
		return dschema.StringAttribute{CustomType: jsontypes.NormalizedType{}, Computed: true, MarkdownDescription: desc}
	}
	switch n.Type {
	case "string":
		return dschema.StringAttribute{Computed: true, MarkdownDescription: desc}
	case "integer":
		return dschema.Int64Attribute{Computed: true, MarkdownDescription: desc}
	case "number":
		return dschema.Float64Attribute{Computed: true, MarkdownDescription: desc}
	case "boolean":
		return dschema.BoolAttribute{Computed: true, MarkdownDescription: desc}
	case "array":
		if isPrimitive(n.Items) || n.Items.Opaque() {
			elem := AttrType(n.Items)
			if n.ListType == "set" && isPrimitive(n.Items) {
				return dschema.SetAttribute{ElementType: elem, Computed: true, MarkdownDescription: desc}
			}
			return dschema.ListAttribute{ElementType: elem, Computed: true, MarkdownDescription: desc}
		}
		return dschema.ListNestedAttribute{NestedObject: dschema.NestedAttributeObject{Attributes: DataSourceAttributes(n.Items)}, Computed: true, MarkdownDescription: desc}
	case "object":
		if len(n.Properties) > 0 {
			return dschema.SingleNestedAttribute{Attributes: DataSourceAttributes(n), Computed: true, MarkdownDescription: desc}
		}
		ap := n.AdditionalProperties
		if ap != nil && ap.Type == "object" && len(ap.Properties) > 0 {
			return dschema.MapNestedAttribute{NestedObject: dschema.NestedAttributeObject{Attributes: DataSourceAttributes(ap)}, Computed: true, MarkdownDescription: desc}
		}
		return dschema.MapAttribute{ElementType: AttrType(ap), Computed: true, MarkdownDescription: desc}
	}
	return dschema.StringAttribute{Computed: true, MarkdownDescription: desc}
}
