package application

import (
	"cmp"
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// createGPUVM creates a VM in namespace taking count GPUs of class and
// reports the refusal text, or "" when the VM was written.
func createGPUVM(t *testing.T, tenants []client.Object, namespace, class, count string) string {
	t.Helper()
	writes := 0
	r := gpuProducerREST(t, vmInstanceKind, &writes, append(tenants, gpuClass(class))...)
	app := gpuApplication(namespace, "example", `{"gpus":[{"className":"`+class+`","count":`+count+`}]}`)
	_, err := r.Create(request.WithNamespace(context.Background(), namespace), app, nil, &metav1.CreateOptions{})
	switch {
	case err == nil && writes == 1:
		return ""
	case apierrors.IsInvalid(err) && writes == 0:
		return err.Error()
	}
	t.Fatalf("err=%v writes=%d", err, writes)
	return ""
}

// A class budget and the total are ceilings of their own: a write is held to
// each key it raises, the class budgets together may exceed the total, and a
// class without a budget of its own is held to the total only.
func TestGPUClassBudgetAndTotalAreSeparateCeilings(t *testing.T) {
	for _, tc := range []struct {
		name, class, count string
		budgets            map[string]string
		refusal            string
	}{
		{name: "within both", class: "a", count: "2", budgets: map[string]string{classAKey: "2", totalGPU: "3"}},
		{name: "over the class budget", class: "a", count: "3", budgets: map[string]string{classAKey: "2", totalGPU: "5"}, refusal: `requested 3 exceeds the remaining 2 of GPU budget "a.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 2, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`},
		{name: "over the total", class: "a", count: "4", budgets: map[string]string{classAKey: "5", totalGPU: "3"}, refusal: `requested 4 exceeds the remaining 3 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 3, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`},
		{name: "class budgets above the total", class: "b", count: "3", budgets: map[string]string{classAKey: "3", classBKey: "3", totalGPU: "3"}},
		{name: "a class without a budget, within the total", class: "c", count: "3", budgets: map[string]string{classAKey: "1", totalGPU: "3"}},
		{name: "a class without a budget, over the total", class: "c", count: "4", budgets: map[string]string{classAKey: "1", totalGPU: "3"}, refusal: `requested 4 exceeds the remaining 3 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 3, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := createGPUVM(t, []client.Object{tenantHelmRelease(t, "root", rootTenantNamespace, tc.budgets)}, rootTenantNamespace, tc.class, tc.count)
			if tc.refusal == "" && got != "" || tc.refusal != "" && !strings.Contains(got, tc.refusal) {
				t.Fatalf("refusal %q, want %q", got, tc.refusal)
			}
		})
	}
}

// The class key and the total each have their own pool root, the nearest
// tenant up the chain that declares the key.
func TestGPUEachKeyIsHeldToItsOwnPoolRoot(t *testing.T) {
	tenants := func(used string) []client.Object {
		return []client.Object{
			tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
			tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{classAKey: "2"}),
			gpuRelease(rootTenantNamespace, "vm-instance-other", vmInstanceKind, `{"gpus":[{"className":"b","count":`+used+`}]}`),
		}
	}
	if got := createGPUVM(t, tenants("1"), "tenant-child", "a", "3"); !strings.Contains(got, `requested 3 exceeds the remaining 2 of GPU budget "a.gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-child (it allows 2, 0 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`) {
		t.Fatalf("over the child's class budget: %q", got)
	}
	if got := createGPUVM(t, tenants("2"), "tenant-child", "a", "2"); got != "" {
		t.Fatalf("within both pools: %q", got)
	}
	if got := createGPUVM(t, tenants("3"), "tenant-child", "a", "2"); !strings.Contains(got, `requested 2 exceeds the remaining 1 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 4, 0 allocated to other sub-tenants, 3 in use by its VMs and worker pools)`) {
		t.Fatalf("over the root's total, shared with the child: %q", got)
	}
}

// A VM or a worker pool write in a pool that already holds more than the
// limit of its root is refused only when it raises the key.
func TestGPULoweredPoolLimitRefusesOnlyRaisingVMAndPoolWrites(t *testing.T) {
	root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "1"})
	for _, tc := range []struct {
		name, kind, old, next string
		refused               bool
	}{
		{name: "a pool write that raises the key", kind: kubernetesNodesKind, old: `{"gpus":[{"className":"a"}],"maxReplicas":2}`, next: `{"gpus":[{"className":"a"}],"maxReplicas":3}`, refused: true},
		{name: "a pool write that leaves it", kind: kubernetesNodesKind, old: `{"gpus":[{"className":"a"}],"maxReplicas":2}`, next: `{"gpus":[{"className":"a"}],"maxReplicas":2,"memory":"2Gi"}`},
		{name: "a write that raises the key", old: `{"gpus":[{"className":"a","count":2}]}`, next: `{"gpus":[{"className":"a","count":3}]}`, refused: true},
		{name: "a write that lowers it", old: `{"gpus":[{"className":"a","count":2}]}`, next: `{"gpus":[{"className":"a","count":1}]}`},
		{name: "a write that leaves it", old: `{"gpus":[{"className":"a","count":2}],"memory":"1Gi"}`, next: `{"gpus":[{"className":"a","count":2}],"memory":"2Gi"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := cmp.Or(tc.kind, vmInstanceKind)
			r := gpuProducerREST(t, kind, new(int), root,
				gpuRelease(rootTenantNamespace, "vm-instance-other", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
				gpuClass("a"))
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(tc.old))
			if err != nil || (len(errs) > 0) != tc.refused {
				t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
			}
		})
	}
	// A Tenant with an owner lowers its budget below what its own pool holds;
	// that pool's usage is not charged to the owner a second time.
	r := gpuProducerREST(t, "Tenant", new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		gpuRelease("tenant-child", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":4}]}`))
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"1"}}`), []byte(`{"resourceQuotas":{"gpuclass.cozystack.io/devices":"4"}}`))
	if err != nil || len(errs) > 0 {
		t.Fatalf("lowering the budget below the pool's usage: errs=%v err=%v", errs, err)
	}
}

// An ancestor sees a child that declares a key as its declaration, which a
// write in the child's pool leaves as it is: an ancestor lowered below what
// its children declare refuses none of the writes in their pools.
func TestGPUAncestorLoweredBelowItsChildrenRefusesNoWriteInTheirPools(t *testing.T) {
	tenants := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "1"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "3"}),
	}
	if got := createGPUVM(t, tenants, "tenant-child", "a", "3"); got != "" {
		t.Fatalf("a write within the child's limit: %q", got)
	}
}

// A Tenant's GPU budget is carved out of its owner like any other quota key:
// it may not exceed what the owner has left after its other children and
// what its pool already holds.
func TestChildGPUBudgetIsCarvedOutOfItsOwner(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		denied     bool
	}{
		{name: "within what the owner has left", want: "2"},
		{name: "over what the owner has left", want: "3", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, "Tenant", new(int),
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "6"}),
				tenantHelmRelease(t, "sibling", rootTenantNamespace, map[string]string{totalGPU: "3"}),
				gpuRelease(rootTenantNamespace, "vm-instance-root", vmInstanceKind, `{"gpus":[{"className":"a"}]}`))
			errs, err := r.validateGPUBudget(context.Background(), childApplication(t, "child", rootTenantNamespace, map[string]string{totalGPU: tc.want}), nil)
			if err != nil || (len(errs) > 0) != tc.denied {
				t.Fatalf("errs=%v err=%v, want denied=%v", errs, err, tc.denied)
			}
		})
	}
}

// A Tenant whose GPU budgets cannot be read declares nothing, as for the
// other quota keys, so it neither blocks a write elsewhere nor takes from
// its owner.
func TestGPUTenantWithUnreadableBudgetsDeclaresNothing(t *testing.T) {
	tenants := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		gpuRelease(rootTenantNamespace, "tenant-broken", "Tenant", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"x"}}`),
	}
	if got := createGPUVM(t, tenants, rootTenantNamespace, "a", "2"); got != "" {
		t.Fatalf("a write beside the unreadable tenant: %q", got)
	}
	tenants[1] = gpuRelease(rootTenantNamespace, "tenant-broken", "Tenant", `{"resourceQuotas":"x"}`)
	if got := createGPUVM(t, tenants, rootTenantNamespace, "a", "2"); got != "" {
		t.Fatalf("a write beside the tenant whose values cannot be decoded: %q", got)
	}
}

// The VM of a Tenant whose budgets cannot be read stays in its owner's pool.
func TestGPUUnreadableTenantNamespaceCountsInItsOwnersPool(t *testing.T) {
	tenants := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		gpuRelease(rootTenantNamespace, "tenant-broken", "Tenant", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"x"}}`),
		gpuRelease("tenant-broken", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
	}
	if got := createGPUVM(t, tenants, rootTenantNamespace, "a", "1"); !strings.Contains(got, "2 in use by its VMs and worker pools") {
		t.Fatalf("a write beside the VMs of the unreadable tenant: %q", got)
	}
	// Values that cannot be decoded at all leave the namespace in the pool too.
	for _, values := range []string{`{"resourceQuotas":"x"}`, `{"resourceQuotas":["x"]}`, `["x"]`} {
		tenants[1] = gpuRelease(rootTenantNamespace, "tenant-broken", "Tenant", values)
		if got := createGPUVM(t, tenants, rootTenantNamespace, "a", "1"); !strings.Contains(got, "2 in use by its VMs and worker pools") {
			t.Fatalf("values %s: a write beside the VMs of the unreadable tenant: %q", values, got)
		}
	}
}

// A Tenant that raises its own budget is held to what its owner has left
// besides that budget, not besides it as well.
func TestGPUTenantRaisingItsBudgetLeavesItsOwnOut(t *testing.T) {
	r := gpuProducerREST(t, "Tenant", new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "3"}))
	app := childApplication(t, "child", rootTenantNamespace, map[string]string{totalGPU: "4"})
	if errs, err := r.validateGPUBudget(context.Background(), app, []byte(`{"resourceQuotas":{"gpuclass.cozystack.io/devices":"3"}}`)); err != nil || len(errs) > 0 {
		t.Fatalf("errs=%v err=%v, want the raise admitted", errs, err)
	}
}

// A sub-tenant that declares a key counts against its owner as its budget,
// whatever its own pool uses of it.
func TestGPUSubTenantWithABudgetCountsAsItsBudget(t *testing.T) {
	tenants := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		gpuRelease("tenant-child", "vm-instance-used", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
	}
	if got := createGPUVM(t, tenants, rootTenantNamespace, "a", "2"); got != "" {
		t.Fatalf("a write within what the root has left: %q", got)
	}
	if got := createGPUVM(t, tenants, rootTenantNamespace, "a", "3"); !strings.Contains(got, `requested 3 exceeds the remaining 2 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 4, 2 allocated to other sub-tenants, 0 in use by its VMs and worker pools)`) {
		t.Fatalf("a write over what the root has left: %q", got)
	}
}

// A Tenant write is held to its owner on every GPU budget it declares, as the
// other quota keys are. A budget the write does not raise cannot add GPUs,
// so a release in the owner's pool that cannot be read counts nothing for
// it; a budget the write raises is refused while that release is unreadable.
func TestGPUTenantBudgetNextToAnUnreadableReleaseInItsOwnersPool(t *testing.T) {
	stored := `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"}}`
	for _, tc := range []struct {
		name, next  string
		unavailable bool
	}{
		{name: "an unchanged budget", next: `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"},"monitoring":true}`},
		{name: "a lowered budget", next: `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"1"}}`},
		{name: "a raised budget", next: `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"3"}}`, unavailable: true},
		{name: "a new budget", next: `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2","a.gpuclass.cozystack.io/devices":"1"}}`, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, "Tenant", new(int),
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10", classAKey: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "2"}),
				gpuRelease(rootTenantNamespace, "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`))
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", tc.next), []byte(stored))
			if len(errs) > 0 || tc.unavailable != apierrors.IsInternalError(err) || !tc.unavailable && err != nil {
				t.Fatalf("errs=%v err=%v, want unavailable=%v", errs, err, tc.unavailable)
			}
		})
	}
}

// An unchanged budget whose owner has less left than it declares is refused,
// as validateTenantResourceQuotas refuses an unchanged quota key on a Tenant write.
func TestGPUUnchangedTenantBudgetOverItsOwnerIsRefused(t *testing.T) {
	r := gpuProducerREST(t, "Tenant", new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "2"}),
		gpuRelease(rootTenantNamespace, "vm-instance-root", vmInstanceKind, `{"gpus":[{"className":"a"}]}`))
	stored := `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"}}`
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", `{"resourceQuotas":{"gpuclass.cozystack.io/devices":"2"},"monitoring":true}`), []byte(stored))
	if err != nil || len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), `requested 2 exceeds the remaining 1 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root (it allows 2, 0 allocated to other sub-tenants, 1 in use by its VMs and worker pools)`) {
		t.Fatalf("errs=%v err=%v, want the unchanged budget refused", errs, err)
	}
}
