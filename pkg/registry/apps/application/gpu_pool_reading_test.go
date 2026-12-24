package application

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Of the releases in the cluster, only those of the pool the written key is
// held to are read: the VMs and worker pools of another pool, readable or
// not, take no part.
func TestGPUPoolReadsOnlyTheReleasesOfThePoolsItDecides(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}),
		tenantHelmRelease(t, "other", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		tenantHelmRelease(t, "mine", rootTenantNamespace, nil),
		gpuRelease("tenant-mine", "vm-instance-in", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
		gpuRelease("tenant-other", "vm-instance-out", vmInstanceKind, `{"gpus":[{"className":"a","count":1}]}`),
		gpuRelease("tenant-other", "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`))
	ctx := context.Background()
	written := client.ObjectKey{Namespace: "tenant-mine", Name: "vm-instance-new"}
	p, err := readGPUChain(ctx, r.w, "tenant-mine")
	if err != nil {
		t.Fatal(err)
	}
	roots := p.rootsOf("tenant-mine", []string{totalGPU})
	if roots[totalGPU] != rootTenantNamespace {
		t.Fatalf("roots=%v, want the root tenant", roots)
	}
	if err := readGPUMembers(ctx, r.w, p, written, roots, "", nil); err != nil {
		t.Fatal(err)
	}
	if len(p.unreadable) != 0 || len(p.units) != 1 || p.units["tenant-mine"] == nil {
		t.Fatalf("units=%v unreadable=%v, want only the release of tenant-mine", p.units, p.unreadable)
	}
}

// A Tenant that starts to declare a key takes its own pool out of its owner's:
// what its VMs hold is not charged to the owner, whose figure it is carved
// out of.
func TestGPUTenantNewlyDeclaringAKeyTakesItsPoolOutOfItsOwner(t *testing.T) {
	r := gpuProducerREST(t, "Tenant", new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, nil),
		gpuRelease("tenant-child", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":3}]}`))
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", `{"resourceQuotas":{"`+totalGPU+`":"2"}}`), []byte(`{}`))
	if err != nil || len(errs) > 0 {
		t.Fatalf("errs=%v err=%v, want the budget carved out of the 4 the root has left", errs, err)
	}
}
