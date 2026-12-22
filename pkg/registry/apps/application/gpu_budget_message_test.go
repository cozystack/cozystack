package application

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

// A refused write names the pool, the budget key it hit, the limit and what
// the pool already holds, so a class refusal reads differently from a total
// one.
func TestGPUBudgetRefusalNamesTheKeyAndTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name, kind, namespace, raw, want string
		objects                          []client.Object
	}{
		{
			name: "class budget", kind: vmInstanceKind, namespace: rootTenantNamespace,
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "2", totalGPU: "4"}),
				gpuRelease(rootTenantNamespace, "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
			},
			raw:  `{"gpus":[{"className":"a","count":1}]}`,
			want: `requested 1 exceeds the remaining 0 of GPU budget "a.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 2, 0 allocated to other sub-tenants, 2 in use by its VMs and worker pools)`,
		},
		{
			name: "total budget", kind: vmInstanceKind, namespace: rootTenantNamespace,
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2"}),
				gpuRelease(rootTenantNamespace, "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
			},
			raw:  `{"gpus":[{"className":"a","count":1}]}`,
			want: `requested 1 exceeds the remaining 0 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 2, 0 allocated to other sub-tenants, 2 in use by its VMs and worker pools)`,
		},
		{
			name: "an ancestor's class budget", kind: vmInstanceKind, namespace: "tenant-child",
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "4", totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "6"}),
			},
			raw:  `{"gpus":[{"className":"a","count":5}]}`,
			want: `requested 5 exceeds the remaining 4 of GPU budget "a.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 4, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`,
		},
		{
			name: "a worker pool", kind: kubernetesNodesKind, namespace: rootTenantNamespace,
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "2"}),
			},
			raw:  `{"maxReplicas":3,"gpus":[{"className":"a","count":1}]}`,
			want: `requested 3 exceeds the remaining 2 of GPU budget "a.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 2, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := gpuProducerREST(t, tc.kind, &writes, tc.objects...)
			class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
			if err := r.w.Create(context.Background(), class); err != nil {
				t.Fatal(err)
			}
			writes = 0
			app := gpuApplication(tc.namespace, "example", tc.raw)
			_, err := r.Create(request.WithNamespace(context.Background(), tc.namespace), app, nil, &metav1.CreateOptions{})
			if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v writes=%d, want a refusal saying %q", err, writes, tc.want)
			}
		})
	}
}

// A refused Tenant declaration names the owner budget it does not fit.
func TestGPUBudgetDeclarationRefusalNamesTheKeyAndTheLimit(t *testing.T) {
	writes := 0
	r := gpuProducerREST(t, "Tenant", &writes, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
	app := childApplication(t, "child", rootTenantNamespace, map[string]string{totalGPU: "100"})
	_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
	want := `requested 100 exceeds the remaining 4 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 4, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`
	if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), want) {
		t.Fatalf("err=%v writes=%d, want a refusal saying %q", err, writes, want)
	}
}
