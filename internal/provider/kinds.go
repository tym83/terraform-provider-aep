package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tym83/terraform-provider-aep/internal/crdschema"
)

const (
	aepGroup = "aep.aenix.io"
	ocGroup  = "openchoreo.dev"
)

// kindDef describes one Kubernetes-backed resource type.
type kindDef struct {
	// TypeName is the suffix after "aep_".
	TypeName    string
	Kind        *crdschema.Kind
	Cluster     Cluster
	Description string
	// NamespaceAttr names the namespace attribute of namespaced kinds:
	// "namespace" for AEP objects, "organization" for OpenChoreo objects
	// (their namespace on the control plane is the organization name).
	NamespaceAttr string
	// DefaultNamespace computes the namespace when it is not configured.
	DefaultNamespace func(spec map[string]any) string
	// DeletionProtection is the default of deletion_protection.
	DeletionProtection bool
	// WaitReady adds wait_for_ready.
	WaitReady bool
	// StatusJSON exposes the whole status; off where status may reference
	// sensitive outputs.
	StatusJSON bool
	// ValidatePlan checks a planned update against prior state.
	ValidatePlan func(prior, planned map[string]any, diags *diag.Diagnostics)
	// GuardWrite runs before create and update (and at plan time when all
	// values are known); bindings use it to refuse protected environments.
	GuardWrite func(ctx context.Context, c *Clients, namespace string, spec map[string]any) diag.Diagnostics
}

func (d *kindDef) title() string { return d.Kind.Kind }

var kindDefs []*kindDef

func kubeKinds() []*kindDef {
	kindsOnce.Do(buildKinds)
	return kindDefs
}

func buildKinds() {
	org := crdschema.Lookup(aepGroup, "Organization")
	org.Spec.MarkImmutable("controlPlaneRef", "controlPlaneRef is immutable once set")

	ec := crdschema.Lookup(aepGroup, "ExternalCluster")
	// "provider" is a reserved root name in Terraform.
	ec.Spec.Rename("provider", "cluster_provider")
	for _, f := range []string{"organization", "tier", "environment", "trustLevel", "provider", "distro", "changeRequestRef", "source", "gatewayHost", "clusterProfileRef.name", "clusterProfileRef.namespace"} {
		ec.Spec.MarkImmutable(f, "Assignment is immutable; use an approved change")
	}

	kindDefs = []*kindDef{
		{
			TypeName: "organization", Kind: org, Cluster: Management, DeletionProtection: true, WaitReady: true, StatusJSON: true,
			Description: "An AEP Organization: the declaration from which the operator derives tenants, clusters, environments and access. " +
				"Terraform owns the declaration only, never the generated tenants, HelmReleases or OpenChoreo environments. " +
				"Environments are an ordered list; their order is the default promotion pipeline. Deleting an Organization " +
				"decommissions its tenants and clusters, so `deletion_protection` defaults to `true`; also add `lifecycle { prevent_destroy = true }`.",
			ValidatePlan: validateOrganizationEnvironments,
		},
		{
			TypeName: "control_plane", Kind: crdschema.Lookup(aepGroup, "ControlPlane"), Cluster: Management, DeletionProtection: true, WaitReady: true, StatusJSON: true,
			Description: "An AEP ControlPlane: the OpenChoreo control plane tenant, cluster, portal and identity wiring. Creation is long-running; " +
				"deletion removes the control plane of every organization on it, so `deletion_protection` defaults to `true`.",
		},
		{
			TypeName: "rate_card", Kind: crdschema.Lookup(aepGroup, "RateCard"), Cluster: Management, DeletionProtection: true, StatusJSON: true,
			Description: "An AEP RateCard version. Rate versions are immutable and historical versions are kept for cost reports: " +
				"publish a new price as a new `aep_rate_card` with a later `effective_from` instead of editing one.",
		},
		{
			TypeName: "external_cluster", Kind: ec, Cluster: Management, NamespaceAttr: "namespace", WaitReady: true, StatusJSON: true,
			DefaultNamespace: func(spec map[string]any) string {
				if o, ok := spec["organization"].(string); ok && o != "" {
					return "tenant-" + o
				}
				return ""
			},
			Description: "Assignment of an external cluster to an organization environment. The assignment is immutable and must reference " +
				"an approved `cluster-attach` change request (`change_request_ref`, for example from `aep_change_request`). " +
				"`namespace` defaults to `tenant-<organization>`.",
		},
		{
			TypeName: "project", Kind: crdschema.Lookup(ocGroup, "Project"), Cluster: OpenChoreo, NamespaceAttr: "organization",
			Description: "An OpenChoreo Project of an organization, on the OpenChoreo control plane.",
		},
		{
			TypeName: "component", Kind: crdschema.Lookup(ocGroup, "Component"), Cluster: OpenChoreo, NamespaceAttr: "organization",
			Description: "An OpenChoreo Component of an organization project. `parameters` and trait parameters are kept as JSON strings and compared semantically.",
		},
		{
			TypeName: "resource", Kind: crdschema.Lookup(ocGroup, "Resource"), Cluster: OpenChoreo, NamespaceAttr: "organization",
			Description: "An OpenChoreo Resource: the managed-service declaration (Postgres, Redis, buckets and other resource types) of an organization project.",
		},
		{
			TypeName: "release_binding", Kind: crdschema.Lookup(ocGroup, "ReleaseBinding"), Cluster: OpenChoreo, NamespaceAttr: "organization",
			GuardWrite: guardNonprodEnvironment,
			Description: "Binds a component release to a **non-production** environment. Environments that are production or require a change model " +
				"are refused: promote to them with `aep_change_request` (operation `promote`) or the GitOps ProductionRelease flow.",
		},
		{
			TypeName: "resource_release_binding", Kind: crdschema.Lookup(ocGroup, "ResourceReleaseBinding"), Cluster: OpenChoreo, NamespaceAttr: "organization",
			GuardWrite: guardNonprodEnvironment,
			Description: "Binds a resource release to a **non-production** environment. Protected environments are refused: change them with " +
				"`aep_change_request` (operation `resource-update` or `promote`). Binding outputs are not copied into state.",
		},
	}
}

// validateOrganizationEnvironments enforces the Organization CRD's
// environment transition rules at plan time, so the error names the
// environment instead of surfacing as a rejected apply.
func validateOrganizationEnvironments(prior, planned map[string]any, diags *diag.Diagnostics) {
	envs := func(m map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		list, _ := m["environments"].([]any)
		for _, e := range list {
			if em, ok := e.(map[string]any); ok {
				if n, ok := em["name"].(string); ok {
					out[n] = em
				}
			}
		}
		return out
	}
	if _, ok := planned["environments"]; !ok {
		return
	}
	before, after := envs(prior), envs(planned)
	for name, o := range before {
		odp, hadDP := o["dataPlane"]
		e, exists := after[name]
		if hadDP {
			if !exists {
				diags.AddAttributeError(path.Root("environments"), "External environment cannot be removed",
					fmt.Sprintf("Environment %q runs on an external data plane. External environments cannot be removed or change tier or assignment; create a new environment instead.", name))
				continue
			}
			if e["tier"] != o["tier"] || fmt.Sprint(e["dataPlane"]) != fmt.Sprint(odp) {
				diags.AddAttributeError(path.Root("environments"), "External environment assignment is immutable",
					fmt.Sprintf("Environment %q runs on an external data plane; its tier and data_plane cannot change. Create a new environment instead.", name))
			}
		}
		if exists {
			if _, hasDP := e["dataPlane"]; hasDP != hadDP {
				diags.AddAttributeError(path.Root("environments"), "Environment data plane selection is immutable",
					fmt.Sprintf("Environment %q cannot switch between the organization's own and an external data plane. Create a new environment instead.", name))
			}
		}
	}
}

// environmentProtection says whether direct writes to an environment are
// forbidden and why. The Organization on the management cluster is
// authoritative; without a management connection the OpenChoreo Environment
// (isProduction and the aep.aenix.io/change-model annotation) decides.
func environmentProtection(ctx context.Context, c *Clients, org, env string) (bool, string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if c.HasKube(Management) {
		api, _, d := c.Kube(Management)
		diags.Append(d...)
		if diags.HasError() {
			return false, "", diags
		}
		o, err := api.Get(ctx, gvr(crdschema.Lookup(aepGroup, "Organization")), "", org)
		if err != nil {
			diags.AddError("Cannot read Organization "+org, err.Error())
			return false, "", diags
		}
		if o != nil {
			list, _, _ := unstructured.NestedSlice(o.Object, "spec", "environments")
			for _, raw := range list {
				e, _ := raw.(map[string]any)
				if e["name"] != env {
					continue
				}
				if e["tier"] == "prod" {
					return true, "it is a production environment", diags
				}
				if e["changeModel"] == "required" {
					return true, "its change model is `required`", diags
				}
				return false, "", diags
			}
			diags.AddError("Unknown environment", fmt.Sprintf("Organization %q declares no environment %q.", org, env))
			return false, "", diags
		}
	}
	api, _, d := c.Kube(OpenChoreo)
	diags.Append(d...)
	if diags.HasError() {
		return false, "", diags
	}
	e, err := api.Get(ctx, gvr(crdschema.Lookup(ocGroup, "Environment")), org, env)
	if err != nil {
		diags.AddError("Cannot read Environment "+org+"/"+env, err.Error())
		return false, "", diags
	}
	if e == nil {
		diags.AddError("Unknown environment", fmt.Sprintf("Environment %q does not exist in organization %q on the OpenChoreo control plane.", env, org))
		return false, "", diags
	}
	if p, _, _ := unstructured.NestedBool(e.Object, "spec", "isProduction"); p {
		return true, "it is a production environment", diags
	}
	if e.GetAnnotations()["aep.aenix.io/change-model"] == "required" {
		return true, "its change model is `required`", diags
	}
	return false, "", diags
}

func guardNonprodEnvironment(ctx context.Context, c *Clients, namespace string, spec map[string]any) diag.Diagnostics {
	env, _ := spec["environment"].(string)
	if env == "" || namespace == "" {
		return nil
	}
	protected, why, diags := environmentProtection(ctx, c, namespace, env)
	if diags.HasError() || !protected {
		return diags
	}
	owner, _ := spec["owner"].(map[string]any)
	target := ""
	for _, k := range []string{"componentName", "resourceName"} {
		if v, ok := owner[k].(string); ok {
			target = v
		}
	}
	diags.AddAttributeError(path.Root("environment"), "Protected environment",
		fmt.Sprintf("Environment %q of organization %q is protected because %s. Terraform does not write bindings there directly.\n\n"+
			"Submit the change for approval instead:\n\n"+
			"  resource \"aep_change_request\" \"promote\" {\n"+
			"    organization  = %q\n"+
			"    operation     = \"promote\"\n"+
			"    model         = \"normal\"\n"+
			"    target        = { kind = \"Component\", project = \"<project>\", name = %q, environment = %q }\n"+
			"    desired       = jsonencode({ releaseName = \"<release>\" })\n"+
			"    justification = \"...\"\n"+
			"  }\n\n"+
			"or merge a ProductionRelease document in the organization repository.",
			env, namespace, why, namespace, strings.TrimSpace(target), env))
	return diags
}
