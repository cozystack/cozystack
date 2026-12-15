package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A write is held only to the keys it raises: moving a VM from one class to
// another raises the destination class key and leaves the total as it is, so
// a total that has no room left does not refuse it.
func TestGPUWriteIsHeldOnlyToTheKeysItRaises(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "3", classAKey: "5"}),
		gpuRelease(rootTenantNamespace, "vm-instance-other", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`), gpuClass("a"), gpuClass("b"))
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":2}]}`), []byte(`{"gpus":[{"className":"b","count":2}]}`))
	if err != nil || len(errs) > 0 {
		t.Fatalf("errs=%v err=%v, want the move admitted: only the class key rises", errs, err)
	}
	errs, err = r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":4}]}`), []byte(`{"gpus":[{"className":"b","count":2}]}`))
	if err != nil || len(errs) != 1 {
		t.Fatalf("errs=%v err=%v, want a refusal once both keys rise", errs, err)
	}
}

// The releases of one namespace add up in its pool.
func TestGPUReleasesOfOneNamespaceAddUp(t *testing.T) {
	objects := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		gpuRelease(rootTenantNamespace, "vm-instance-a", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
		gpuRelease(rootTenantNamespace, "vm-instance-b", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
	}
	if got := createGPUVM(t, objects, rootTenantNamespace, "a", "1"); !strings.Contains(got, "4 in use by its VMs and worker pools") {
		t.Fatalf("a write beside two VMs of one namespace: %q", got)
	}
}

// What a sub-tenant's own pool holds under a key is not charged to its owner
// under that key, also when the write raises another key as well.
func TestGPUPoolOfASubTenantIsNotChargedToItsOwnerAcrossKeys(t *testing.T) {
	objects := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10", classAKey: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{classAKey: "2"}),
		gpuRelease("tenant-child", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
	}
	if got := createGPUVM(t, objects, rootTenantNamespace, "a", "2"); got != "" {
		t.Fatalf("a write in the owner's namespace: %q", got)
	}
}

// A stored budget that is not read declares nothing, whatever its form, and
// is kept while a write leaves it as it is.
func TestGPUStoredBudgetsNotReadDeclareNothingAndAreKeptWhileUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, stored, changed string
	}{
		{"another form", "1500m", "1600m"},
		{"above the cap in digits", "2000000", "2000001"},
		{"too long to read", longLiteral(), longLiteral() + "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: tc.stored}),
			}
			expectQuick(t, "write", func() {
				if got := createGPUVM(t, objects, "tenant-child", "a", "11"); !strings.Contains(got, `requested 11 exceeds the remaining 10 of GPU budget "gpuclass.cozystack.io/devices" of the tenant owning namespace tenant-root`) {
					t.Fatalf("a VM over the owner's budget: %q", got)
				}
			})
			r := gpuProducerREST(t, "Tenant", new(int), objects...)
			stored := []byte(`{"resourceQuotas":{"` + totalGPU + `":"` + tc.stored + `"}}`)
			for name, tcc := range map[string]struct {
				next    string
				refused bool
			}{
				"unchanged": {next: `{"monitoring":true,"resourceQuotas":{"` + totalGPU + `":"` + tc.stored + `"}}`},
				"changed":   {next: `{"resourceQuotas":{"` + totalGPU + `":"` + tc.changed + `"}}`, refused: true},
			} {
				got, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", tcc.next), stored)
				if refused := err != nil || len(got) > 0; refused != tcc.refused {
					t.Errorf("%s: errs=%v err=%v, want refused=%v", name, got, err, tcc.refused)
				}
			}
		})
	}
}

// A write that raises no key reads no source.
func TestGPUWriteThatRaisesNoKeyReadsNoSource(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "0"}))
	r.w = interceptor.NewClient(r.w, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*helmv2.HelmRelease); ok {
			return errors.New("private backing source identifier")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":1}]}`), []byte(`{"gpus":[{"className":"a","count":2}]}`))
	if err != nil || len(errs) > 0 {
		t.Fatalf("errs=%v err=%v, want the lowering admitted with no read", errs, err)
	}
}

// Only a release that is a Tenant of this API group declares budgets.
func TestGPUChainIgnoresAReleaseOfAnotherKindOrGroup(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"no group label": {ApplicationKindLabel: "Tenant"},
		"no kind label":  {ApplicationGroupLabel: "apps.cozystack.io"},
		"another kind":   {ApplicationKindLabel: vmInstanceKind, ApplicationGroupLabel: "apps.cozystack.io"},
	} {
		t.Run(name, func(t *testing.T) {
			foreign := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "0"})
			foreign.Labels = labels
			r := gpuProducerREST(t, vmInstanceKind, new(int), foreign, gpuClass("a"))
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a"}]}`), nil)
			if err != nil || len(errs) > 0 {
				t.Fatalf("errs=%v err=%v, want the budget of a foreign release not to apply", errs, err)
			}
		})
	}
}

// A Tenant write that is over budget on two keys says so for both.
func TestGPUTenantWriteReportsEveryKeyOverBudget(t *testing.T) {
	r := gpuProducerREST(t, "Tenant", new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "2", classAKey: "2"}))
	errs, err := r.validateGPUBudget(context.Background(), childApplication(t, "child", rootTenantNamespace, map[string]string{totalGPU: "3", classAKey: "3"}), nil)
	if err != nil || len(errs) != 2 {
		t.Fatalf("errs=%v err=%v, want one refusal per key", errs, err)
	}
}

// A count whose exponent fits no integer is refused for its exponent, not as
// a number that is not whole. The API server's own check refuses such a value
// before it gets here, so this is the reader's reason.
func TestGPUCountWithAnExponentThatFitsNoIntIsRefusedForTheExponent(t *testing.T) {
	_, err := gpuDemand(vmInstanceKind, []byte(`{"gpus":[{"className":"a","count":1e99999999999999999999999}]}`))
	if err == nil || !strings.Contains(err.Error(), "a number is read with an exponent of at most 400") {
		t.Fatalf("err=%v, want the exponent named", err)
	}
}
