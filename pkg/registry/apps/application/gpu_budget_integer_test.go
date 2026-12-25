package application

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	wholeGPUBudget  = "a GPU budget counts devices and must be a whole number"
	cappedGPUBudget = "a GPU budget counts devices and must be at most 1000000"
)

// A GPU budget counts devices. A new or changed key must be whole; a write
// that leaves a stored fractional value alone is admitted.
func TestGPUBudgetDeclarationMustBeWhole(t *testing.T) {
	root := func() client.Object {
		return tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"})
	}
	t.Run("a new fractional budget", func(t *testing.T) {
		writes := 0
		r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		}}, root())
		app := childApplication(t, "child", rootTenantNamespace, map[string]string{classAKey: "1500m"})
		_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
		assertGPUBudgetInvalid(t, err, classAKey, wholeGPUBudget)
		if writes != 0 {
			t.Fatalf("writes=%d, want none", writes)
		}
	})
	t.Run("a new whole budget past the int64 milli range", func(t *testing.T) {
		writes := 0
		r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		}}, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
		app := childApplication(t, "child", rootTenantNamespace, map[string]string{classAKey: "9300000000000001"})
		_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
		// Whole, so refused by the cap only.
		assertGPUBudgetInvalid(t, err, classAKey, cappedGPUBudget)
		if writes != 0 {
			t.Fatalf("writes=%d, want none", writes)
		}
	})
	t.Run("a new budget at the cap", func(t *testing.T) {
		writes := 0
		r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		}}, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
		app := childApplication(t, "child", rootTenantNamespace, map[string]string{classAKey: "1000000"})
		_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
		if err != nil || writes != 1 {
			t.Fatalf("err=%v writes=%d, want the budget admitted", err, writes)
		}
	})
	t.Run("a new budget above the cap", func(t *testing.T) {
		writes := 0
		r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		}}, tenantHelmRelease(t, "root", rootTenantNamespace, nil))
		app := childApplication(t, "child", rootTenantNamespace, map[string]string{classAKey: "1000001"})
		_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
		assertGPUBudgetInvalid(t, err, classAKey, cappedGPUBudget)
		if writes != 0 {
			t.Fatalf("writes=%d, want none", writes)
		}
	})
	for _, tc := range []struct {
		name, stored string
		next         map[string]string
		refused      bool
		want         string
	}{
		{name: "a stored fractional budget beside another edit", stored: "1500m", next: map[string]string{classAKey: "1500m", "cpu": "2"}},
		{name: "a fractional budget made whole", stored: "1500m", next: map[string]string{classAKey: "2"}},
		{name: "a whole budget made fractional", stored: "2", next: map[string]string{classAKey: "2500m"}, refused: true},
		{name: "a stored budget in exponent form beside another edit", stored: "1e100000", next: map[string]string{classAKey: "1e100000", "cpu": "2"}},
		{name: "a stored budget in exponent form changed to another", stored: "1e100000", next: map[string]string{classAKey: "2e100000"}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			r := quotaWriteREST(t, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				writes++
				return c.Update(ctx, obj, opts...)
			}}, root(), tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{classAKey: tc.stored, "cpu": "1"}))
			app := childApplication(t, "child", rootTenantNamespace, tc.next)
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "child", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				want := tc.want
				if want == "" {
					want = wholeGPUBudget
				}
				assertGPUBudgetInvalid(t, err, classAKey, want)
				if writes != 0 {
					t.Fatalf("writes=%d, want none", writes)
				}
				return
			}
			if err != nil || writes != 1 {
				t.Fatalf("err=%v writes=%d, want one successful update", err, writes)
			}
		})
	}
}

func assertGPUBudgetInvalid(t *testing.T, err error, key, want string) {
	t.Helper()
	var status apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &status) {
		t.Fatalf("err=%v, want 422 Invalid", err)
	}
	causes := status.Status().Details.Causes
	if len(causes) != 1 || causes[0].Type != metav1.CauseTypeFieldValueInvalid || causes[0].Field != "spec.resourceQuotas["+key+"]" {
		t.Fatalf("causes=%+v, want one invalid value at spec.resourceQuotas[%s]", causes, key)
	}
	if !strings.Contains(causes[0].Message, want) {
		t.Fatalf("message=%q, want it to say %q", causes[0].Message, want)
	}
}

// A budget written with an exponent, of any magnitude, is refused in bounded
// time, with nothing written.
func TestGPUBudgetDeclarationOfHugeMagnitudeIsRefusedQuickly(t *testing.T) {
	writes := 0
	r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		writes++
		return c.Create(ctx, obj, opts...)
	}}, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}))
	app := childApplication(t, "child", rootTenantNamespace, map[string]string{classAKey: "1e100000"})
	start := time.Now()
	_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("refusal took %s", elapsed)
	}
	assertGPUBudgetInvalid(t, err, classAKey, wholeGPUBudget)
	if writes != 0 {
		t.Fatalf("writes=%d, want none", writes)
	}
}
