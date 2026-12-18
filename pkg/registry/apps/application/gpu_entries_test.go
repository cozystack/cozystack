package application

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

// A gpus entry names a device or a class, never both and never neither, and a
// count goes with a class only.
func TestGPUEntryNamesExactlyOneSelector(t *testing.T) {
	for _, tc := range []struct {
		name, gpus string
		denied     bool
	}{
		{name: "a class with a count", gpus: `[{"className":"a","count":2}]`},
		{name: "a device name alone", gpus: `[{"name":"nvidia.com/GH100_H100"}]`},
		{name: "a name and a class", gpus: `[{"name":"nvidia.com/GH100_H100","className":"a"}]`, denied: true},
		{name: "neither a name nor a class", gpus: `[{"count":2}]`, denied: true},
		{name: "an empty name beside a class", gpus: `[{"name":"","className":"a"}]`},
		{name: "a count beside a name", gpus: `[{"name":"nvidia.com/GH100_H100","count":2}]`, denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, vmInstanceKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil), gpuClass("a"))
			app := gpuApplication(rootTenantNamespace, "example", `{"gpus":`+tc.gpus+`}`)
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), "spec.gpus") {
					t.Fatalf("err=%v writes=%d, want a refusal at spec.gpus", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the write admitted", err, writes)
			}
		})
	}
}

// An unusable worker maxReplicas is reported at its own field, not at gpus.
func TestGPUWorkerMaxReplicasErrorNamesItsField(t *testing.T) {
	for _, tc := range []struct {
		name, values string
		denied       bool
	}{
		{name: "a whole number", values: `{"maxReplicas":3,"gpus":[{"className":"a"}]}`},
		{name: "a negative number", values: `{"maxReplicas":-1,"gpus":[{"className":"a"}]}`, denied: true},
		{name: "not a number", values: `{"maxReplicas":"many","gpus":[{"className":"a"}]}`, denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
			r := gpuProducerREST(t, kubernetesNodesKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
			if err := r.w.Create(context.Background(), class); err != nil {
				t.Fatal(err)
			}
			writes = 0
			app := gpuApplication(rootTenantNamespace, "example", tc.values)
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), "spec.maxReplicas") || strings.Contains(err.Error(), "spec.gpus") {
					t.Fatalf("err=%v writes=%d, want a refusal at spec.maxReplicas", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the write admitted", err, writes)
			}
		})
	}
}
