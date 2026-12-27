package application

import (
	"context"
	"fmt"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// Each entry adds its count under its class key and under the total, and
// entries of one class add up.
func TestGPUDemandSumsTheEntries(t *testing.T) {
	for _, tc := range gpuDemandSumCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := gpuDemand(vmInstanceKind, []byte(tc.raw))
			if err != nil || len(got) != len(tc.want) {
				t.Fatalf("gpuDemand = %v, %v, want %v", got, err, tc.want)
			}
			for key, want := range tc.want {
				if q := got[key]; fmt.Sprint(q) != want {
					t.Errorf("%s = %d, want %s", key, q, want)
				}
			}
		})
	}
}

var gpuDemandSumCases = []struct {
	name, raw string
	want      map[string]string
}{
	{"two classes", `{"gpus":[{"className":"h100","count":2},{"className":"l40s-24c"}]}`,
		map[string]string{"h100.gpuclass.cozystack.io/devices": "2", "l40s-24c.gpuclass.cozystack.io/devices": "1", totalGPU: "3"}},
	{"two entries of one class", `{"gpus":[{"className":"h100","count":2},{"className":"h100","count":1}]}`,
		map[string]string{"h100.gpuclass.cozystack.io/devices": "3", totalGPU: "3"}},
}

// Only VMs and worker pools count GPUs, whatever another application's
// values carry.
func TestGPUDemandOfOtherKindsIsEmpty(t *testing.T) {
	if got, err := gpuDemand("Postgres", []byte(`{"gpus":[{"className":"h100","count":2}]}`)); err != nil || len(got) != 0 {
		t.Fatalf("gpuDemand = %v, %v, want nothing", got, err)
	}
}

func TestGPUBudgetIgnoresOtherKinds(t *testing.T) {
	writes := 0
	r := gpuProducerREST(t, "Postgres", &writes, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "1"}))
	_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), gpuApplication(rootTenantNamespace, "db", `{"gpus":[{"className":"h100","count":5}]}`), nil, &metav1.CreateOptions{})
	if err != nil || writes != 1 {
		t.Fatalf("err=%v writes=%d, want another kind left alone", err, writes)
	}
}

// A namespace that no tenant owns is not in any tenant's budget, so a write
// there is admitted even while the root tenant declares one.
func TestGPUBudgetDoesNotLimitANamespaceOutsideTheTenantTree(t *testing.T) {
	writes := 0
	r := gpuProducerREST(t, vmInstanceKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "1"}))
	if err := r.w.Create(context.Background(), &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "h100"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}); err != nil {
		t.Fatal(err)
	}
	writes = 0
	_, err := r.Create(request.WithNamespace(context.Background(), "default"), gpuApplication("default", "vm", `{"gpus":[{"className":"h100","count":9}]}`), nil, &metav1.CreateOptions{})
	if err != nil || writes != 1 {
		t.Fatalf("err=%v writes=%d, want the write admitted", err, writes)
	}
}

// A key in the GPU budget domain that names no budget, or a budget that is
// negative or null, would be kept out of the ResourceQuota and checked by
// nothing. Each refusal names its key and why.
func TestTenantWriteRefusesAMalformedGPUBudgetKey(t *testing.T) {
	for _, tc := range malformedBudgetCases {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, "Tenant", &writes)
			app := gpuApplication(rootTenantNamespace, "child", `{"resourceQuotas":{"`+tc.key+`":`+tc.value+`}}`)
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if want := "spec.resourceQuotas[" + tc.key + "]: Invalid value: " + tc.reason; !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) || writes != 0 {
				t.Fatalf("err=%v writes=%d, want a refusal saying %q", err, writes, want)
			}
		})
	}
}

var malformedBudgetCases = []struct{ key, value, reason string }{
	{"H100.gpuclass.cozystack.io/devices", `"1"`, "names no GPU budget"},
	{"gpuclass.cozystack.io/gpus", `"1"`, "names no GPU budget"},
	{"h100.gpuclass.cozystack.io/units", `"1"`, "names no GPU budget"},
	{"Bad_Class.gpuclass.cozystack.io/devices", `"2"`, "names no GPU budget"},
	{"gpuclass.cozystack.io/devices", `"-1"`, "a GPU budget counts devices and must be a whole number written in digits only"},
	{"gpuclass.cozystack.io/devices", `null`, "a GPU budget counts devices and must be a whole number written in digits only"},
}

// A child's class budget is carved out of what its parent has left after the
// class entries already counted there.
func TestChildGPUBudgetIsHeldToWhatTheParentHasLeft(t *testing.T) {
	for _, tc := range []struct {
		amount string
		denied bool
	}{{"2", true}, {"1", false}} {
		t.Run(tc.amount, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, "Tenant", &writes,
				tenantHelmRelease(t, "foo", rootTenantNamespace, map[string]string{classAKey: "4"}),
				gpuRelease("tenant-foo", "vm-instance-a", vmInstanceKind, `{"gpus":[{"className":"a","count":3}]}`))
			_, err := r.Create(request.WithNamespace(context.Background(), "tenant-foo"), childApplication(t, "bar", "tenant-foo", map[string]string{classAKey: tc.amount}), nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 {
					t.Fatalf("err=%v writes=%d, want the declaration refused", err, writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the declaration admitted", err, writes)
			}
		})
	}
}
