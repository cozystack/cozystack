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

// The budgets and refusals hack/e2e-chainsaw/gpuclass expects: the suite's
// tenant gpu sits under tenant test (namespace tenant-test-gpu), its budgets are
// admitted, and each over-budget write names the budget it hits.
func TestGPUBudgetsOfTheE2ESuite(t *testing.T) {
	budgets := map[string]string{
		"e2e-fake.gpuclass.cozystack.io/devices":   "2",
		"e2e-shared.gpuclass.cozystack.io/devices": "2",
		totalGPU: "4",
	}
	writes := 0
	const (
		parent    = "tenant-test"
		namespace = "tenant-test-gpu"
	)
	r := gpuProducerREST(t, "Tenant", &writes,
		tenantHelmRelease(t, "root", rootTenantNamespace, nil),
		tenantHelmRelease(t, "test", rootTenantNamespace, nil))
	tenant := childApplication(t, "gpu", parent, budgets)
	if _, err := r.Create(request.WithNamespace(context.Background(), parent), tenant, nil, &metav1.CreateOptions{}); err != nil || writes != 1 {
		t.Fatalf("tenant err=%v writes=%d, want the suite's budgets admitted", err, writes)
	}
	for _, tc := range []struct {
		name, kind, raw, want string
	}{
		{name: "class", kind: vmInstanceKind, raw: `{"runStrategy":"Halted","gpus":[{"className":"e2e-fake","count":1}]}`,
			want: `requested 1 exceeds the remaining 0 of GPU budget "e2e-fake.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-test-gpu (it allows 2, 0 allocated to other sub-tenants, 2 in use by its VMs and worker pools)`},
		{name: "total", kind: vmInstanceKind, raw: `{"runStrategy":"Halted","gpus":[{"className":"e2e-vgpu","count":3}]}`,
			want: `requested 3 exceeds the remaining 2 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-test-gpu (it allows 4, 0 allocated to other sub-tenants, 2 in use by its VMs and worker pools)`},
		{name: "workers", kind: kubernetesNodesKind, raw: `{"cluster":"unused","maxReplicas":3,"gpus":[{"className":"e2e-fake","count":1}]}`,
			want: `requested 3 exceeds the remaining 0 of GPU budget "e2e-fake.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-test-gpu (it allows 2, 0 allocated to other sub-tenants, 2 in use by its VMs and worker pools)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, tc.kind, &writes,
				tenantHelmRelease(t, "root", rootTenantNamespace, nil),
				tenantHelmRelease(t, "test", rootTenantNamespace, nil),
				tenantHelmRelease(t, "gpu", parent, budgets),
				gpuRelease(namespace, "vm-instance-gpu", vmInstanceKind, `{"runStrategy":"Halted","gpus":[{"className":"e2e-fake","count":2}]}`),
			)
			for _, name := range []string{"e2e-fake", "e2e-vgpu"} {
				mode := cozyv1alpha1.GPUModePassthrough
				if name == "e2e-vgpu" {
					mode = cozyv1alpha1.GPUModeVGPU
				}
				if err := r.w.Create(context.Background(), &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cozyv1alpha1.GPUClassSpec{Mode: mode}}); err != nil {
					t.Fatal(err)
				}
			}
			writes = 0
			app := gpuApplication(namespace, "unused-gpu", tc.raw)
			_, err := r.Create(request.WithNamespace(context.Background(), namespace), app, nil, &metav1.CreateOptions{})
			if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v writes=%d, want %q", err, writes, tc.want)
			}
		})
	}
}
