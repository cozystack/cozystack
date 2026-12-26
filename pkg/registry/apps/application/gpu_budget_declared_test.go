package application

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
)

// FIXME(#5733): a GPU budget counts the class entries a release declares, not
// the GPUs that run, and lowering a release is never checked, so a VM
// updated to declare no GPUs frees its share of the budget for the next
// write while it keeps the GPUs it started with until it restarts. Once the
// budget counts what runs, the second create is refused while the first VM
// holds its GPUs.
func TestGPUBudgetCountsDeclaredEntriesNotRunningGPUs(t *testing.T) {
	writes := 0
	r := gpuProducerREST(t, vmInstanceKind, &writes, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}), gpuClass("a"))
	ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
	holder := gpuApplication(rootTenantNamespace, "first", `{"gpus":[{"className":"a","count":4}]}`)
	if _, err := r.Create(ctx, holder, nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("a VM that takes the whole budget: %v", err)
	}
	released := gpuApplication(rootTenantNamespace, "first", `{"gpus":[]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return released.DeepCopy(), nil }}
	if _, _, err := r.Update(ctx, "first", info, nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("lowering the declared GPUs: %v", err)
	}
	if _, err := r.Create(ctx, gpuApplication(rootTenantNamespace, "second", `{"gpus":[{"className":"a","count":4}]}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("a second VM that takes the whole budget: %v, want it admitted while the budget counts declared entries", err)
	}
}
