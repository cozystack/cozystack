package application

import (
	"context"
	"errors"
	"slices"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cozystack/cozystack/internal/gpu/model"
)

func classKey(name string) string { return string(model.ClassQuotaKey(name)) }

func TestGPURemainingBudgetLeavesOutWhatSubTenantsAreGranted(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "1"}))
	remaining, err := GPURemainingBudget(r.w)(context.Background(), rootTenantNamespace, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if left, limited, err := remaining("a"); err != nil || left != 3 || !limited {
		t.Errorf("left=%d limited=%v err=%v, want 3 true: 1 of 4 is granted to the child", left, limited, err)
	}
}

func TestGPURemainingBudgetReadsNoReleasesWhenNoBudgetIsDeclared(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil))
	lists := 0
	reader := interceptor.NewClient(r.w.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return c.List(ctx, list, opts...)
		},
	})
	if _, err := GPURemainingBudget(reader)(context.Background(), rootTenantNamespace, []string{"a"}); err != nil || lists != 0 {
		t.Errorf("err=%v lists=%d, want no listing", err, lists)
	}
}

func TestGPURemainingBudgetFailsWhenTheTenantChainCannotBeRead(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}))
	reader := interceptor.NewClient(r.w.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("injected read failure")
		},
	})
	if session, err := GPURemainingBudget(reader)(context.Background(), rootTenantNamespace, []string{"a"}); err == nil || session != nil {
		t.Errorf("session=%v err=%v, want the chain failure returned", session != nil, err)
	}
}

func TestDeclaredKeysAreDistinctAndSorted(t *testing.T) {
	p := &gpuPools{declared: map[string]map[string]int64{
		"tenant-root": {classKey("b"): 1, totalGPU: 2},
		"tenant-a":    {classKey("b"): 1, classKey("a"): 3},
	}}
	got := p.declaredKeys()
	want := []string{classKey("a"), classKey("b"), totalGPU}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("declaredKeys = %v, want %v", got, want)
	}
}
