package application

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	classAKey = "a.gpuclass.cozystack.io/devices"
	classBKey = "b.gpuclass.cozystack.io/devices"
	totalGPU  = "gpuclass.cozystack.io/devices"
)

// A GPU budget declared on a tenant bounds what its subtree counts, whatever
// other quota keys a sub-tenant declares, and a sub-tenant's budget counts
// against its owner, the nearest ancestor that declares the key.
func TestGPUBudgetOfAnAncestorBoundsEverySubTenant(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tenants   []client.Object
		namespace string
		count     string
		want      string
		denied    bool
	}{
		{
			name:      "a sub-tenant with other quota keys only, over the budget",
			tenants:   subTenantsWithOtherKeys(t),
			namespace: "tenant-child-grand", count: "50", denied: true,
			want: "requested 50 exceeds the remaining 2 of GPU budget \"a.gpuclass.cozystack.io/devices\" of the tenant owning namespace tenant-root (it allows 2, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)",
		},
		{
			name:      "a sub-tenant with other quota keys only, within the budget",
			tenants:   subTenantsWithOtherKeys(t),
			namespace: "tenant-child-grand", count: "2",
		},
		{
			name: "a sub-tenant bounded by the total only, over the class budget",
			tenants: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "4", totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "6"}),
			},
			namespace: "tenant-child", count: "5", denied: true,
			want: "requested 5 exceeds the remaining 4 of GPU budget \"a.gpuclass.cozystack.io/devices\" of the tenant owning namespace tenant-root (it allows 4, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)",
		},
		{
			name: "a sub-tenant bounded by the total only, within the class budget",
			tenants: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "4", totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "6"}),
			},
			namespace: "tenant-child", count: "4",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, vmInstanceKind, &writes, append(tc.tenants, gpuClass("a"))...)
			app := gpuApplication(tc.namespace, "example", `{"gpus":[{"className":"a","count":`+tc.count+`}]}`)
			_, err := r.Create(request.WithNamespace(context.Background(), tc.namespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err=%v writes=%d, want a GPU budget refusal", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the write admitted", err, writes)
			}
		})
	}
}

func subTenantsWithOtherKeys(t *testing.T) []client.Object {
	return []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "2"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, nil),
		tenantHelmRelease(t, "grand", "tenant-child", map[string]string{"pods": "100"}),
	}
}

// A tenant's total is held to the total of its owner. A class budget is a
// key of its own, so an owner that bounds the total only leaves it unbounded.
func TestGPUBudgetDeclarationIsHeldToItsOwnersKey(t *testing.T) {
	for _, tc := range []struct {
		name, key, amount string
		denied            bool
	}{
		{name: "a class within the total", key: classAKey, amount: "4"},
		{name: "a class above the total", key: classAKey, amount: "100"},
		{name: "a total within the total", key: totalGPU, amount: "4"},
		{name: "a total above the total", key: totalGPU, amount: "100", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, "Tenant", &writes, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
			app := childApplication(t, "child", rootTenantNamespace, map[string]string{tc.key: tc.amount})
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.denied {
				if !apierrors.IsInvalid(err) || writes != 0 {
					t.Fatalf("err=%v writes=%d, want a refusal", err, writes)
				}
			} else if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want the declaration admitted", err, writes)
			}
		})
	}
}
