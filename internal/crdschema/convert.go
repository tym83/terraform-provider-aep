package crdschema

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"sort"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// SpecToJSON converts the Terraform values of a spec's properties (keyed by
// Terraform attribute name) into the Kubernetes JSON spec. Null values are
// omitted: under server-side apply an omitted field is a field this provider
// does not own.
func SpecToJSON(spec *Node, attrs map[string]tftypes.Value) (map[string]any, error) {
	out := map[string]any{}
	for _, k := range spec.SortedProperties() {
		p := spec.Properties[k]
		v, ok := attrs[p.TFName]
		if !ok {
			continue
		}
		j, present, err := ToJSON(p, v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.TFName, err)
		}
		if present {
			out[k] = j
		}
	}
	return out, nil
}

// ToJSON converts one Terraform value. present is false for null.
func ToJSON(n *Node, v tftypes.Value) (any, bool, error) {
	if v.IsNull() {
		return nil, false, nil
	}
	if !v.IsKnown() {
		return nil, false, fmt.Errorf("value is unknown")
	}
	if n.Opaque() {
		var s string
		if err := v.As(&s); err != nil {
			return nil, false, err
		}
		var out any
		if err := json.Unmarshal([]byte(s), &out); err != nil {
			return nil, false, fmt.Errorf("not valid JSON: %w", err)
		}
		return out, true, nil
	}
	switch n.Type {
	case "string":
		var s string
		err := v.As(&s)
		return s, err == nil, err
	case "boolean":
		var b bool
		err := v.As(&b)
		return b, err == nil, err
	case "integer":
		var f big.Float
		if err := v.As(&f); err != nil {
			return nil, false, err
		}
		i, _ := f.Int64()
		return i, true, nil
	case "number":
		var f big.Float
		if err := v.As(&f); err != nil {
			return nil, false, err
		}
		x, _ := f.Float64()
		return x, true, nil
	case "array":
		var elems []tftypes.Value
		if err := v.As(&elems); err != nil {
			return nil, false, err
		}
		out := make([]any, 0, len(elems))
		for i, e := range elems {
			j, present, err := ToJSON(n.Items, e)
			if err != nil {
				return nil, false, fmt.Errorf("[%d]: %w", i, err)
			}
			if present {
				out = append(out, j)
			}
		}
		if n.ListType == "set" && isPrimitive(n.Items) {
			sortAny(out)
		}
		return out, true, nil
	case "object":
		var attrs map[string]tftypes.Value
		if err := v.As(&attrs); err != nil {
			return nil, false, err
		}
		if len(n.Properties) > 0 {
			out := map[string]any{}
			for _, k := range n.SortedProperties() {
				p := n.Properties[k]
				j, present, err := ToJSON(p, attrs[p.TFName])
				if err != nil {
					return nil, false, fmt.Errorf("%s: %w", p.TFName, err)
				}
				if present {
					out[k] = j
				}
			}
			return out, true, nil
		}
		out := map[string]any{}
		for k, e := range attrs {
			j, present, err := ToJSON(n.AdditionalProperties, e)
			if err != nil {
				return nil, false, fmt.Errorf("[%q]: %w", k, err)
			}
			if present {
				out[k] = j
			}
		}
		return out, true, nil
	}
	return nil, false, fmt.Errorf("unsupported schema type %q", n.Type)
}

func sortAny(xs []any) {
	sort.SliceStable(xs, func(i, j int) bool { return fmt.Sprint(xs[i]) < fmt.Sprint(xs[j]) })
}

// SpecFromJSON converts a live spec into Terraform values keyed by attribute
// name. With full=false the result keeps the shape of prior: attributes that
// are null in prior stay null even when the server holds a value (a server
// default or another manager's field). full=true (import) takes everything.
func SpecFromJSON(spec *Node, live map[string]any, prior map[string]tftypes.Value, full bool) (map[string]tftypes.Value, error) {
	out := map[string]tftypes.Value{}
	for _, k := range spec.SortedProperties() {
		p := spec.Properties[k]
		pv, ok := prior[p.TFName]
		if !ok {
			pv = tftypes.NewValue(TFType(p), nil)
		}
		v, err := FromJSON(p, live[k], pv, full)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.TFName, err)
		}
		out[p.TFName] = v
	}
	return out, nil
}

// FromJSON converts one live JSON value projected onto prior.
func FromJSON(n *Node, live any, prior tftypes.Value, full bool) (tftypes.Value, error) {
	typ := TFType(n)
	null := tftypes.NewValue(typ, nil)
	priorSet := prior.IsKnown() && !prior.IsNull()
	if live == nil && priorSet && zeroScalar(prior) {
		// Kubernetes types drop zero values (omitempty): an absent false, 0 or
		// "" is the value Terraform wrote, not a change made by someone else.
		return prior, nil
	}
	if live == nil || (!full && !priorSet) {
		return null, nil
	}
	if n.Opaque() {
		if priorSet {
			var s string
			if err := prior.As(&s); err == nil {
				var p any
				if json.Unmarshal([]byte(s), &p) == nil && Subset(p, live) {
					return prior, nil
				}
			}
		}
		raw, err := json.Marshal(live)
		if err != nil {
			return null, err
		}
		return tftypes.NewValue(typ, string(raw)), nil
	}
	switch n.Type {
	case "string":
		s, ok := live.(string)
		if !ok {
			s = fmt.Sprint(live)
		}
		return tftypes.NewValue(typ, s), nil
	case "boolean":
		b, ok := live.(bool)
		if !ok {
			return null, fmt.Errorf("expected boolean, got %T", live)
		}
		return tftypes.NewValue(typ, b), nil
	case "integer", "number":
		f, err := toBigFloat(live)
		if err != nil {
			return null, err
		}
		return tftypes.NewValue(typ, f), nil
	case "array":
		items, ok := live.([]any)
		if !ok {
			return null, fmt.Errorf("expected array, got %T", live)
		}
		var priorElems []tftypes.Value
		if priorSet {
			_ = prior.As(&priorElems)
		}
		elemType := TFType(n.Items)
		vals := make([]tftypes.Value, 0, len(items))
		for i, it := range items {
			pe := tftypes.NewValue(elemType, nil)
			elemFull := true
			// Sets are matched as a whole; lists element by element.
			if n.ListType != "set" && i < len(priorElems) {
				pe, elemFull = priorElems[i], full
			}
			v, err := FromJSON(n.Items, it, pe, elemFull)
			if err != nil {
				return null, fmt.Errorf("[%d]: %w", i, err)
			}
			vals = append(vals, v)
		}
		return tftypes.NewValue(typ, vals), nil
	case "object":
		m, ok := live.(map[string]any)
		if !ok {
			return null, fmt.Errorf("expected object, got %T", live)
		}
		var priorAttrs map[string]tftypes.Value
		if priorSet {
			_ = prior.As(&priorAttrs)
		}
		if len(n.Properties) > 0 {
			vals := map[string]tftypes.Value{}
			for _, k := range n.SortedProperties() {
				p := n.Properties[k]
				pv, ok := priorAttrs[p.TFName]
				if !ok {
					pv = tftypes.NewValue(TFType(p), nil)
				}
				v, err := FromJSON(p, m[k], pv, full)
				if err != nil {
					return null, fmt.Errorf("%s: %w", p.TFName, err)
				}
				vals[p.TFName] = v
			}
			return tftypes.NewValue(typ, vals), nil
		}
		vals := map[string]tftypes.Value{}
		elemType := TFType(n.AdditionalProperties)
		for k, it := range m {
			pe, ok := priorAttrs[k]
			elemFull := full
			if !ok {
				pe, elemFull = tftypes.NewValue(elemType, nil), true
			}
			v, err := FromJSON(n.AdditionalProperties, it, pe, elemFull)
			if err != nil {
				return null, fmt.Errorf("[%q]: %w", k, err)
			}
			vals[k] = v
		}
		return tftypes.NewValue(typ, vals), nil
	}
	return null, fmt.Errorf("unsupported schema type %q", n.Type)
}

func toBigFloat(v any) (*big.Float, error) {
	switch x := v.(type) {
	case int64:
		return new(big.Float).SetInt64(x), nil
	case int:
		return new(big.Float).SetInt64(int64(x)), nil
	case int32:
		return new(big.Float).SetInt64(int64(x)), nil
	case float64:
		return big.NewFloat(x), nil
	case json.Number:
		f, _, err := big.ParseFloat(x.String(), 10, 64, big.ToNearestEven)
		return f, err
	}
	return nil, fmt.Errorf("expected number, got %T", v)
}

// Subset reports whether every value set in want is present and equal in
// have. Objects compare key by key (have may hold more keys, such as server
// defaults); arrays and scalars compare exactly after JSON normalization.
func Subset(want, have any) bool {
	switch w := want.(type) {
	case map[string]any:
		h, ok := have.(map[string]any)
		if !ok {
			return false
		}
		for k, wv := range w {
			hv, ok := h[k]
			if !ok || !Subset(wv, hv) {
				return false
			}
		}
		return true
	case []any:
		h, ok := have.([]any)
		if !ok || len(h) != len(w) {
			return false
		}
		for i := range w {
			if !Subset(w[i], h[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(normalize(want), normalize(have))
	}
}

func normalize(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// zeroScalar reports whether v is false, 0 or the empty string.
func zeroScalar(v tftypes.Value) bool {
	switch {
	case v.Type().Is(tftypes.Bool):
		var b bool
		return v.As(&b) == nil && !b
	case v.Type().Is(tftypes.String):
		var s string
		return v.As(&s) == nil && s == ""
	case v.Type().Is(tftypes.Number):
		f := new(big.Float)
		return v.As(&f) == nil && f != nil && f.Sign() == 0
	}
	return false
}
