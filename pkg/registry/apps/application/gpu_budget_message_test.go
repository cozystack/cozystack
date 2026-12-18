package application

import (
	"context"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/quota"
)

// A refused write names the pool, the budget key it hit, the limit and what
// the pool already reserves, so a class refusal reads differently from a
// total one.
func TestGPUBudgetRefusalNamesTheKeyAndTheLimit(t *testing.T) {
	for _, tc := range []struct {
		name, kind, namespace, raw, want string
		objects                          []client.Object
	}{
		{
			name: "class budget", kind: vmInstanceKind, namespace: rootTenantNamespace,
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "2", totalGPU: "4"}),
				gpuReservation(rootTenantNamespace, "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
			},
			raw:  `{"gpus":[{"className":"a","count":1}]}`,
			want: `GPU budget "a.gpuclass.cozystack.io/devices" of tenant pool tenant-root is 2 and 2 is already reserved; this application needs 1`,
		},
		{
			name: "total budget", kind: vmInstanceKind, namespace: rootTenantNamespace,
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2"}),
				gpuReservation(rootTenantNamespace, "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
			},
			raw:  `{"gpus":[{"className":"a","count":1}]}`,
			want: `GPU budget "gpuclass.cozystack.io/devices" of tenant pool tenant-root is 2 and 2 is already reserved; this application needs 1`,
		},
		{
			name: "an ancestor's class budget", kind: vmInstanceKind, namespace: "tenant-child",
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "4", totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "6"}),
			},
			raw:  `{"gpus":[{"className":"a","count":5}]}`,
			want: `GPU budget "a.gpuclass.cozystack.io/devices" of tenant pool tenant-root is 4 and 0 is already reserved; this application needs 5`,
		},
		{
			name: "a worker pool", kind: kubernetesNodesKind, namespace: rootTenantNamespace,
			objects: []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "2"}),
			},
			raw:  `{"maxReplicas":3,"gpus":[{"className":"a","count":1}]}`,
			want: `GPU budget "a.gpuclass.cozystack.io/devices" of tenant pool tenant-root is 2 and 0 is already reserved; this application needs 3`,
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

// A refused Tenant declaration names the ancestor budget it does not fit.
func TestGPUBudgetDeclarationRefusalNamesTheKeyAndTheLimit(t *testing.T) {
	writes := 0
	r := gpuProducerREST(t, "Tenant", &writes, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
	app := childApplication(t, "child", rootTenantNamespace, map[string]string{classAKey: "100"})
	_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
	want := `GPU budget "gpuclass.cozystack.io/devices" of tenant pool tenant-root is 4 and 0 is already reserved; this tenant needs 100`
	if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), want) {
		t.Fatalf("err=%v writes=%d, want a refusal saying %q", err, writes, want)
	}
}

// The explanation runs after the decision: when it fails, the refused write
// stays refused, as an internal error, and nothing is written.
func TestGPUBudgetRefusalStaysRefusedWhenItCannotBeExplained(t *testing.T) {
	saved := explainGPUDenial
	explainGPUDenial = func(*quota.GPUProblem, quota.GPUProblem, int) (quota.GPUBudgetViolation, bool) {
		return quota.GPUBudgetViolation{}, false
	}
	t.Cleanup(func() { explainGPUDenial = saved })
	writes := 0
	r := gpuProducerREST(t, vmInstanceKind, &writes,
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		gpuReservation(rootTenantNamespace, "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
		gpuClass("a"),
	)
	app := gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":1}]}`)
	_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
	if !apierrors.IsInternalError(err) || writes != 0 {
		t.Fatalf("err=%v writes=%d, want a 500 and no write", err, writes)
	}
	stored := &helmv2.HelmRelease{}
	if err := r.w.Get(context.Background(), client.ObjectKey{Namespace: rootTenantNamespace, Name: "vm-instance-example"}, stored); !apierrors.IsNotFound(err) {
		t.Fatalf("stored release err=%v, want none created", err)
	}
}
