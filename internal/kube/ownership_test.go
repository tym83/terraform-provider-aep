package kube

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestForeignOwner(t *testing.T) {
	obj := func() *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetName("acme")
		return u
	}
	if ForeignOwner(obj()) != "" {
		t.Fatal("plain object is not foreign")
	}
	u := obj()
	u.SetLabels(map[string]string{"kustomize.toolkit.fluxcd.io/name": "aep-organizations", "kustomize.toolkit.fluxcd.io/namespace": "aep-gitops"})
	if got := ForeignOwner(u); got == "" {
		t.Fatal("Flux label must be detected")
	}
	u = obj()
	u.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kustomize-controller", Operation: metav1.ManagedFieldsOperationApply, FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:displayName":{}}}`)}}})
	if ForeignOwner(u) == "" {
		t.Fatal("Flux field manager owning spec must be detected")
	}
	u = obj()
	u.SetManagedFields([]metav1.ManagedFieldsEntry{
		{Manager: "aep-operator", Subresource: "status", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:status":{}}`)}},
		{Manager: "aep-operator", FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:finalizers":{}}}`)}},
		{Manager: FieldManager, FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{}}`)}},
	})
	if got := ForeignOwner(u); got != "" {
		t.Fatalf("status and finalizer ownership is not foreign, got %q", got)
	}
	u = obj()
	u.SetLabels(map[string]string{ProjectBindingLabel: "first-environment"})
	if ForeignOwner(u) == "" {
		t.Fatal("operator project bindings must be refused")
	}
}
