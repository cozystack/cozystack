package application

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Lowering a class guarantee below demand already held is admitted whether or
// not another branch is in debt, and whether or not a declaring root puts both
// branches in one component.
func TestGPUTighteningRetainsHeldDemand(t *testing.T) {
	for _, tc := range []struct {
		name string
		root map[string]string
	}{
		{name: "undeclared root keeps the branches apart"},
		{name: "declaring root decides both branches together", root: map[string]string{"gpuclass.cozystack.io/devices": "10"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, tc.root),
				tenantHelmRelease(t, "a", rootTenantNamespace, map[string]string{"a.gpuclass.cozystack.io/devices": "1"}),
				gpuReservation("tenant-a", "vm-instance-debt", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
				tenantHelmRelease(t, "b", rootTenantNamespace, map[string]string{"a.gpuclass.cozystack.io/devices": "3"}),
				gpuReservation("tenant-b", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a"}]}`),
			}
			creates := 0
			r := gpuProducerREST(t, "Tenant", &creates, objects...)
			writes := 0
			wrapped := interceptor.NewClient(r.w, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}})
			r.c, r.w = wrapped, wrapped
			app := childApplication(t, "b", rootTenantNamespace, map[string]string{"a.gpuclass.cozystack.io/devices": "0"})
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "b", info, nil, nil, false, &metav1.UpdateOptions{})
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful budget update", err, writes)
			}
		})
	}
}

// A class switch shrinks one class and grows another inside an overcommitted
// pool, a redistribution the debt rules cannot decide.
func TestGPUUnsupportedDebtIsForbiddenWithoutWriteOrRetry(t *testing.T) {
	root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "0"})
	own := gpuReservation(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`)
	creates := 0
	r := gpuProducerREST(t, vmInstanceKind, &creates, root, own, gpuClass("b"))
	writes, callbacks := 0, 0
	wrapped := interceptor.NewClient(r.w, interceptor.Funcs{Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
		writes++
		return nil
	}})
	r.c, r.w = wrapped, wrapped
	app := gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"b"}]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) {
		callbacks++
		return app.DeepCopy(), nil
	}}
	_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
	if !apierrors.IsInvalid(err) || writes != 0 || callbacks != 1 {
		t.Fatalf("err=%v writes=%d callbacks=%d, want nonwriting nonretrying 422", err, writes, callbacks)
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		t.Fatalf("error has no status: %v", err)
	}
	causes := status.Status().Details.Causes
	if len(causes) != 1 {
		t.Fatalf("causes=%+v, want exactly one", causes)
	}
	if causes[0].Type != metav1.CauseTypeForbidden || causes[0].Field != "spec.gpus" {
		t.Fatalf("cause type=%s field=%s, want Forbidden at spec.gpus", causes[0].Type, causes[0].Field)
	}
	want := `Forbidden: tenant pool tenant-root is over GPU budget "gpuclass.cozystack.io/devices": 2 is reserved against a limit of 0; while it is, change one class or one budget at a time`
	if causes[0].Message != want {
		t.Fatalf("message=%q, want %q", causes[0].Message, want)
	}
}

// Trading a class guarantee for an equal total inside an overcommitted parent
// leaves the uncovered amount unchanged, so it is admitted like any other
// boundary change that does not grow the debt.
func TestGPUBoundarySwapInsideDebtIsAdmitted(t *testing.T) {
	root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"})
	own := tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{"h100.gpuclass.cozystack.io/devices": "2"})
	writes := 0
	r := quotaWriteREST(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		writes++
		return c.Update(ctx, obj, opts...)
	}}, root, own)
	for _, tc := range []struct {
		name    string
		quotas  map[string]string
		refused bool
	}{
		{name: "an equal total is admitted", quotas: map[string]string{"gpuclass.cozystack.io/devices": "2"}},
		{name: "a larger total is refused", quotas: map[string]string{"gpuclass.cozystack.io/devices": "3"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes = 0
			app := childApplication(t, "child", rootTenantNamespace, tc.quotas)
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "child", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				assertGPUBudgetDenied(t, err, "spec.resourceQuotas", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 1 and 0 is already reserved; this tenant needs 3")
				if writes != 0 {
					t.Fatalf("writes=%d, want the grown debt refused before write", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful budget update", err, writes)
			}
		})
	}
}

// A newly declared total inherits no allowance from demand that was unbounded
// before, so it must cover what its subtree already holds.
func TestGPUNewTotalMustCoverHeldDemand(t *testing.T) {
	for _, tc := range []struct {
		total   string
		refused bool
	}{
		{total: "1", refused: true},
		{total: "2"},
	} {
		t.Run(tc.total, func(t *testing.T) {
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}},
				tenantHelmRelease(t, "root", rootTenantNamespace, nil),
				tenantHelmRelease(t, "child", rootTenantNamespace, nil),
				gpuReservation("tenant-child", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
			)
			app := childApplication(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": tc.total})
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "child", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				assertGPUBudgetDenied(t, err, "spec.resourceQuotas", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-child is 1 and 2 is already reserved")
				if writes != 0 {
					t.Fatalf("writes=%d, want the new total below held demand refused before write", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful budget update", err, writes)
			}
		})
	}
}

// A new tenant under an overcommitted parent may declare a budget that adds no
// uncovered demand, while one that grows the parent's overcommit is refused.
func TestGPUCreateInsideDebtComponent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		quotas  map[string]string
		refused bool
	}{
		{name: "zero total", quotas: map[string]string{"gpuclass.cozystack.io/devices": "0"}},
		{name: "no GPU budget", quotas: map[string]string{"cpu": "1"}},
		{name: "positive total", quotas: map[string]string{"gpuclass.cozystack.io/devices": "1"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				writes++
				return c.Create(ctx, obj, opts...)
			}},
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"}),
				tenantHelmRelease(t, "a", rootTenantNamespace, nil),
				gpuReservation("tenant-a", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":2}]}`),
			)
			app := childApplication(t, "new", rootTenantNamespace, tc.quotas)
			_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
			if tc.refused {
				assertGPUBudgetDenied(t, err, "spec.resourceQuotas", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 1 and 2 is already reserved; this tenant needs 1")
				if writes != 0 {
					t.Fatalf("writes=%d, want the grown overcommit refused before write", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful create", err, writes)
			}
		})
	}
}

// Lowering a class guarantee stops it counting as capacity: a total the tenant
// still reserves must then fit the parent outside that class.
func TestGPULoweredGuaranteeMovesReservationToParent(t *testing.T) {
	for _, tc := range []struct {
		root    string
		refused bool
	}{
		{root: "3", refused: true},
		{root: "4"},
	} {
		t.Run(tc.root, func(t *testing.T) {
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}},
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": tc.root, "b.gpuclass.cozystack.io/devices": "2"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2", "b.gpuclass.cozystack.io/devices": "2"}),
			)
			app := childApplication(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2", "b.gpuclass.cozystack.io/devices": "0"})
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "child", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				assertGPUBudgetDenied(t, err, "spec.resourceQuotas", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 3 and 2 is already reserved; this tenant needs 2")
				if writes != 0 {
					t.Fatalf("writes=%d, want none", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful budget update", err, writes)
			}
		})
	}
}

// A tenant whose own total is below the demand it holds may move that total
// anywhere up to the held demand; only what exceeds it must fit the parent.
func TestGPUTotalChangeInsideOwnDebt(t *testing.T) {
	for _, tc := range []struct {
		root, total string
		refused     bool
	}{
		{root: "10", total: "4"},
		{root: "5", total: "4"},
		{root: "5", total: "1"},
		{root: "5", total: "6", refused: true},
	} {
		t.Run(tc.root+"/"+tc.total, func(t *testing.T) {
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}},
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": tc.root}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "2"}),
				gpuReservation("tenant-child", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"a","count":5}]}`),
			)
			app := childApplication(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": tc.total})
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "child", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				assertGPUBudgetDenied(t, err, "spec.resourceQuotas", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 5 and 0 is already reserved; this tenant needs 6")
				if writes != 0 {
					t.Fatalf("writes=%d, want none", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful budget update", err, writes)
			}
		})
	}
}

func assertGPUBudgetDenied(t *testing.T, err error, path, want string) {
	t.Helper()
	if !apierrors.IsInvalid(err) {
		t.Fatalf("err=%v, want 422 Invalid", err)
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		t.Fatalf("error has no status: %v", err)
	}
	causes := status.Status().Details.Causes
	if len(causes) != 1 || causes[0].Type != metav1.CauseTypeForbidden || causes[0].Field != path {
		t.Fatalf("causes=%+v, want one Forbidden cause at %s", causes, path)
	}
	if causes[0].Message != "Forbidden: "+want {
		t.Fatalf("message=%q, want %q", causes[0].Message, want)
	}
}

// A tenant that lowers its total and adds a class guarantee in one write gets
// no allowance from the total it gave up.
func TestGPULoweredTotalWithNewGuaranteeKeepsOnlyHeldLoad(t *testing.T) {
	for _, tc := range []struct {
		guarantee string
		refused   bool
	}{
		{guarantee: "4", refused: true},
		{guarantee: "1"},
	} {
		t.Run(tc.guarantee, func(t *testing.T) {
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}},
				tenantHelmRelease(t, "root", rootTenantNamespace, nil),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "10"}),
				gpuReservation("tenant-child", "vm-instance-held", vmInstanceKind, `{"gpus":[{"className":"b","count":3}]}`),
			)
			app := childApplication(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "4", "a.gpuclass.cozystack.io/devices": tc.guarantee})
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "child", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				assertGPUBudgetDenied(t, err, "spec.resourceQuotas", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-child is 4 and 7 is already reserved")
				if writes != 0 {
					t.Fatalf("writes=%d, want none", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful budget update", err, writes)
			}
		})
	}
}

// A VM switching class from a valid snapshot into a state that no longer fits
// is refused as a budget excess, the reason the hoster can act on.
func TestGPUValidOldClassSwitchIsBudgetDenied(t *testing.T) {
	root := tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "3", "b.gpuclass.cozystack.io/devices": "1"})
	child := tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1", "b.gpuclass.cozystack.io/devices": "0"})
	own := gpuReservation(rootTenantNamespace, "vm-instance-example", vmInstanceKind, `{"gpus":[{"className":"b"}]}`)
	creates := 0
	r := gpuProducerREST(t, vmInstanceKind, &creates, root, child, own, gpuClass("a"))
	writes := 0
	wrapped := interceptor.NewClient(r.w, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		writes++
		return c.Update(ctx, obj, opts...)
	}})
	r.c, r.w = wrapped, wrapped
	app := gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"a","count":2}]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
	_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
	assertGPUBudgetDenied(t, err, "spec.gpus", "GPU budget \"gpuclass.cozystack.io/devices\" of tenant pool tenant-root is 3 and 2 is already reserved; this application needs 2")
	if writes != 0 {
		t.Fatalf("writes=%d, want none", writes)
	}
}
