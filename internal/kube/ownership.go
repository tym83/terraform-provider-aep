package kube

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Labels set by Flux controllers on every object they apply.
var fluxLabels = []string{
	"kustomize.toolkit.fluxcd.io/name",
	"helm.toolkit.fluxcd.io/name",
}

// Field managers that own an object's spec on behalf of GitOps or the AEP
// operator. Terraform must not compete with them.
var foreignManagers = map[string]string{
	"kustomize-controller": "Flux (kustomize-controller)",
	"helm-controller":      "Flux (helm-controller)",
	"aep-operator":         "the AEP operator",
}

// ProjectBindingLabel marks ProjectReleaseBindings the AEP operator keeps for
// the first pipeline environment.
const ProjectBindingLabel = "aep.aenix.io/project-binding"

// ForeignOwner returns a human-readable owner when obj is managed by Flux or
// the AEP operator, or "" when Terraform may own it.
func ForeignOwner(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	labels := obj.GetLabels()
	for _, l := range fluxLabels {
		if v, ok := labels[l]; ok {
			ns := labels[strings.Replace(l, "/name", "/namespace", 1)]
			if ns != "" {
				v = ns + "/" + v
			}
			kind := "Kustomization"
			if strings.HasPrefix(l, "helm.") {
				kind = "HelmRelease"
			}
			return fmt.Sprintf("Flux %s %s (label %s)", kind, v, l)
		}
	}
	if _, ok := labels[ProjectBindingLabel]; ok {
		return "the AEP operator (label " + ProjectBindingLabel + ")"
	}
	for _, mf := range obj.GetManagedFields() {
		who, ok := foreignManagers[mf.Manager]
		if !ok || mf.Subresource != "" || mf.FieldsV1 == nil {
			continue
		}
		// Owning only metadata (finalizers, annotations) or status does not
		// make an object GitOps-managed; owning spec does.
		if strings.Contains(string(mf.FieldsV1.Raw), `"f:spec"`) {
			return who + " (field manager " + mf.Manager + ")"
		}
	}
	return ""
}

// RefusalDetail is the diagnostic body for a refused object.
func RefusalDetail(kind, id, owner string) string {
	return fmt.Sprintf("%s %q is managed by %s. Terraform refuses to manage objects that GitOps or the AEP operator already reconcile, "+
		"because two writers would keep overwriting each other.\n\n"+
		"Either change it through its Git repository (the platform or organization repository), or remove it from GitOps first "+
		"(delete the file and let Flux stop managing it without pruning) and then import it into Terraform.", kind, id, owner)
}
