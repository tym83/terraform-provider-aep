package crdschema

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestTFName(t *testing.T) {
	for in, want := range map[string]string{
		"displayName":                     "display_name",
		"apiVersion":                      "api_version",
		"publisherClientIDTemplate":       "publisher_client_id_template",
		"memoryGiBHour":                   "memory_gib_hour",
		"readAPIURL":                      "read_api_url",
		"md0":                             "md0",
		"aep-cp":                          "aep_cp",
		"componentTypeEnvironmentConfigs": "component_type_environment_configs",
	} {
		if got := TFName(in); got != want {
			t.Errorf("TFName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every vendored kind must map to unique, valid Terraform names.
func TestKindsNamesUnique(t *testing.T) {
	var walk func(k string, n *Node)
	walk = func(k string, n *Node) {
		seen := map[string]string{}
		for name, p := range n.Properties {
			if other, ok := seen[p.TFName]; ok {
				t.Errorf("%s: %q and %q both map to %q", k, name, other, p.TFName)
			}
			seen[p.TFName] = name
			walk(k+"."+name, p)
		}
		if n.Items != nil {
			walk(k+"[]", n.Items)
		}
		if n.AdditionalProperties != nil {
			walk(k+"{}", n.AdditionalProperties)
		}
	}
	if len(Kinds()) != 11 {
		t.Fatalf("expected 11 vendored kinds, got %d", len(Kinds()))
	}
	for _, k := range Kinds() {
		walk(k.Kind, k.Spec)
	}
}

func TestOpaqueAndImmutable(t *testing.T) {
	org := Lookup("aep.aenix.io", "Organization").Spec
	if !org.Child("itsm.config").Opaque() || org.Child("quotas").Opaque() {
		t.Fatal("opaque detection")
	}
	if !org.Child("profile").Immutable || org.Child("displayName").Immutable {
		t.Fatal("profile must be immutable, displayName not")
	}
	rc := Lookup("aep.aenix.io", "RateCard").Spec
	if !rc.Child("vcpuHour").Immutable {
		t.Fatal("RateCard spec is immutable as a whole")
	}
	rb := Lookup("openchoreo.dev", "ReleaseBinding").Spec
	if !rb.Child("traitEnvironmentConfigs").Opaque() || rb.Child("workloadOverrides").Opaque() {
		t.Fatal("trait configs are opaque, workload overrides typed")
	}
	if !rb.Child("owner.componentName").Immutable || !rb.Child("environment").Immutable {
		t.Fatal("binding owner and environment are immutable")
	}
}

func TestRoundTripAndProjection(t *testing.T) {
	spec := Lookup("aep.aenix.io", "ControlPlane").Spec
	in := map[string]any{
		"domain":  "aep.example.org",
		"ingress": map[string]any{"clusterIssuer": "letsencrypt"},
		"oidc":    map[string]any{"issuer": "https://id.example.org/realms/aep", "portalClient": map[string]any{"secretRef": map[string]any{"name": "portal"}}},
		"tenant":  map[string]any{"quotas": map[string]any{"cpu": "32"}},
	}
	vals, err := SpecFromJSON(spec, in, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	out, err := SpecToJSON(spec, vals)
	if err != nil {
		t.Fatal(err)
	}
	if !Subset(in, out) || !Subset(out, in) {
		t.Fatalf("round trip changed the spec: %v", out)
	}
	// Server defaults (cluster.*) are not adopted into configured state.
	live := map[string]any{}
	for k, v := range in {
		live[k] = v
	}
	live["cluster"] = map[string]any{"name": "aepcp", "version": "v1.35"}
	live["oidc"] = map[string]any{"issuer": "https://id.example.org/realms/aep", "usernameClaim": "preferred_username",
		"portalClient": map[string]any{"clientID": "openchoreo-backstage-client", "secretRef": map[string]any{"name": "portal"}}}
	proj, err := SpecFromJSON(spec, live, vals, false)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range vals {
		if !proj[k].Equal(v) {
			t.Errorf("%s changed by projection: %v -> %v", k, v, proj[k])
		}
	}
	// Real drift on a configured field is visible.
	live["domain"] = "other.example.org"
	proj, _ = SpecFromJSON(spec, live, vals, false)
	if proj["domain"].Equal(vals["domain"]) {
		t.Fatal("drift hidden")
	}
}

func TestOpaqueSubset(t *testing.T) {
	n := Lookup("openchoreo.dev", "Resource").Spec.Child("parameters")
	prior := tftypes.NewValue(tftypes.String, `{"size": "2Gi"}`)
	v, err := FromJSON(n, map[string]any{"size": "2Gi", "replicas": int64(1)}, prior, false)
	if err != nil || !v.Equal(prior) {
		t.Fatalf("server additions must not cause drift: %v %v", v, err)
	}
	v, _ = FromJSON(n, map[string]any{"size": "5Gi"}, prior, false)
	if v.Equal(prior) {
		t.Fatal("changed value must show as drift")
	}
}

func TestFromJSONKeepsZeroValueDroppedByServer(t *testing.T) {
	n := &Node{Type: "boolean"}
	prior := tftypes.NewValue(tftypes.Bool, false)
	got, err := FromJSON(n, nil, prior, false)
	if err != nil || !got.Equal(prior) {
		t.Fatalf("absent false must stay false, got %v (%v)", got, err)
	}
	set := tftypes.NewValue(tftypes.Bool, true)
	if got, _ = FromJSON(n, nil, set, false); !got.IsNull() {
		t.Fatalf("absent true must read as removed, got %v", got)
	}
}
