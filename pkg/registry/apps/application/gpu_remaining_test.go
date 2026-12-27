package application

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What a namespace can still take of a class is the least of what the pool
// roots of the class key and of the total have left; a class bounded by
// neither is unlimited.
func TestGPURemainingBudgetIsTheLeastOfItsPoolRoots(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{classAKey: "2"}),
		tenantHelmRelease(t, "free", rootTenantNamespace, nil),
		gpuRelease(rootTenantNamespace, "vm-instance-root", vmInstanceKind, `{"gpus":[{"className":"b"}]}`),
		gpuRelease("tenant-child", "vm-instance-child", vmInstanceKind, `{"gpus":[{"className":"a"}]}`))
	for _, tc := range []struct {
		namespace, class string
		left             int64
		limited          bool
	}{
		{namespace: "tenant-child", class: "a", left: 1, limited: true},
		{namespace: "tenant-child", class: "b", left: 2, limited: true},
		{namespace: "tenant-free", class: "a", left: 2, limited: true},
	} {
		remaining, err := GPURemainingBudget(r.w)(context.Background(), tc.namespace, []string{tc.class})
		if err != nil {
			t.Fatal(err)
		}
		left, limited, err := remaining(tc.class)
		if err != nil || left != tc.left || limited != tc.limited {
			t.Errorf("%s %s: left=%d limited=%v err=%v, want %d %v", tc.namespace, tc.class, left, limited, err, tc.left, tc.limited)
		}
	}
	unbounded := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil))
	remaining, err := GPURemainingBudget(unbounded.w)(context.Background(), rootTenantNamespace, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, limited, err := remaining("a"); err != nil || limited {
		t.Errorf("a class no budget bounds: limited=%v err=%v", limited, err)
	}
}

// A pool already over its budget has nothing left, not a negative amount.
func TestGPURemainingBudgetOfAnOverfullPoolIsZero(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "1"}),
		gpuRelease(rootTenantNamespace, "vm-instance-root", vmInstanceKind, `{"gpus":[{"className":"a","count":3}]}`))
	remaining, err := GPURemainingBudget(client.Reader(r.w))(context.Background(), rootTenantNamespace, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if left, limited, err := remaining("a"); err != nil || left != 0 || !limited {
		t.Errorf("left=%d limited=%v err=%v, want 0 true", left, limited, err)
	}
}

// A release in the pool that cannot be read leaves what the pool has left
// unknown, so the remaining budget is an error rather than an offer that
// leaves the release out.
func TestGPURemainingBudgetNextToAnUnreadableReleaseIsUnknown(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		gpuRelease(rootTenantNamespace, "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`))
	remaining, err := GPURemainingBudget(r.w)(context.Background(), rootTenantNamespace, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := remaining("a"); err == nil {
		t.Fatal("remaining budget computed over an unreadable release")
	}
}
