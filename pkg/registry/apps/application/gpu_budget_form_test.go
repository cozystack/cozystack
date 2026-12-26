package application

import (
	"context"
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// A GPU budget counts devices: it is written as plain decimal digits, as a
// JSON number or as a string, without a sign, a point, an exponent or a
// suffix, and without a leading zero.
func TestGPUBudgetFormsAccepted(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int64
		err   string
	}{
		{value: `"2"`, want: 2},
		{value: `2`, want: 2},
		{value: `"0"`, want: 0},
		{value: `0`, want: 0},
		{value: `"10"`, want: 10},
		{value: `"1000000"`, want: 1000000},
		{value: `1000000`, want: 1000000},
		{value: `"1000001"`, err: "at most 1000000"},
		{value: `"9999999"`, err: "at most 1000000"},
		{value: `"10000000"`, err: "at most 1000000"},
		{value: `9300000000000001`, err: "at most 1000000"},
		{value: `"1k"`, err: "digits"},
		{value: `"2.0"`, err: "digits"},
		{value: `2.0`, err: "digits"},
		{value: `"1e3"`, err: "digits"},
		{value: `1e3`, err: "digits"},
		{value: `"+2"`, err: "digits"},
		{value: `-2`, err: "digits"},
		{value: `"-2"`, err: "digits"},
		{value: `" 2"`, err: "digits"},
		{value: `"2 "`, err: "digits"},
		{value: `"02"`, err: "digits"},
		{value: `"00"`, err: "digits"},
		{value: `"1500m"`, err: "digits"},
		{value: `"0e-1000000"`, err: "digits"},
		{value: `"1e-100000000"`, err: "digits"},
		{value: `"0e+30000000"`, err: "digits"},
		{value: `""`, err: "digits"},
		{value: `null`, err: "digits"},
		{value: `true`, err: "digits"},
		{value: `[2]`, err: "digits"},
	} {
		raw := `{"resourceQuotas":{"` + totalGPU + `":` + tc.value + `}}`
		got, err := gpuDeclarationsWritten([]byte(raw), nil)
		if tc.err == "" {
			if err != nil || len(got) != 1 || int64(got[totalGPU]) != tc.want {
				t.Errorf("%s: got %v, %v, want %d", tc.value, got, err, tc.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: err=%v, want a refusal saying %q", tc.value, err, tc.err)
		}
	}
}

// A new budget that is not plain digits, or is above the cap, is refused at
// its key and nothing is written, however long the literal is.
func TestGPUBudgetOfAnotherFormIsRefusedBeforeAnyWrite(t *testing.T) {
	for _, value := range []string{"0e-1000000", "1e-100000000", "0e-30000000", "1." + strings.Repeat("0", 3_000_000), strings.Repeat("9", 3_000_000)} {
		writes := 0
		r := quotaWriteREST(t, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		}}, tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}))
		app := childApplication(t, "child", rootTenantNamespace, map[string]string{totalGPU: value})
		var err error
		expectQuick(t, "create", func() {
			_, err = r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), app, nil, &metav1.CreateOptions{})
		})
		reason := "digits only"
		if value == strings.Repeat("9", 3_000_000) {
			reason = "at most 1000000"
		}
		if !apierrors.IsInvalid(err) || writes != 0 || !strings.Contains(err.Error(), "spec.resourceQuotas["+totalGPU+"]") || !strings.Contains(err.Error(), reason) || len(err.Error()) > 1000 {
			t.Fatalf("%.20s: err=%v writes=%d, want a short 422 at the budget and no write", value, err, writes)
		}
	}
}

// A stored budget of another form declares nothing, so what it would have
// cost the pool around it is not paid, and a VM over the budget of that pool
// is refused promptly.
func TestGPUStoredBudgetOfAnotherFormDoesNotSlowItsPool(t *testing.T) {
	for _, value := range []string{"0e-1000000", "1e-100000000", "0e-30000000"} {
		t.Run(value, func(t *testing.T) {
			objects := []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}),
				tenantHelmRelease(t, "x", rootTenantNamespace, nil),
				tenantHelmRelease(t, "victim", rootTenantNamespace, nil),
				tenantHelmRelease(t, "evil", "tenant-x", map[string]string{totalGPU: value}),
			}
			var got string
			expectQuick(t, "refusal", func() { got = createGPUVM(t, objects, "tenant-victim", "a", "9") })
			if !strings.Contains(got, "requested 9 exceeds the remaining 8") {
				t.Fatalf("refusal %q", got)
			}
			expectQuick(t, "admission", func() {
				if got := createGPUVM(t, objects, "tenant-victim", "a", "8"); got != "" {
					t.Fatalf("a write that fits was refused: %q", got)
				}
			})
		})
	}
}

// A write that leaves a stored budget of another form as it is is admitted.
func TestGPUStoredBudgetOfAnotherFormIsKeptWhileUnchanged(t *testing.T) {
	r := gpuProducerREST(t, "Tenant", new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "1500m"}))
	stored := []byte(`{"resourceQuotas":{"` + totalGPU + `":"1500m"}}`)
	for _, tc := range []struct {
		name, next string
		refused    bool
	}{
		{name: "left as it is", next: `{"resourceQuotas":{"` + totalGPU + `":"1500m","cpu":"2"}}`},
		{name: "made whole", next: `{"resourceQuotas":{"` + totalGPU + `":"2"}}`},
		{name: "changed to another unread form", next: `{"resourceQuotas":{"` + totalGPU + `":"2500m"}}`, refused: true},
	} {
		errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", tc.next), stored)
		if refused := err != nil || len(errs) > 0; refused != tc.refused {
			t.Errorf("%s: errs=%v err=%v, want refused=%v", tc.name, errs, err, tc.refused)
		}
	}
}

// A key in the GPU budget domain that names no budget, kept as stored, is
// not a budget and declares nothing; added or changed, it is refused.
func TestGPUStoredKeyThatNamesNoBudgetIsKeptWhileUnchanged(t *testing.T) {
	const bad = "gpuclass.cozystack.io/gpus"
	stored := `{"monitoring":false,"resourceQuotas":{"` + bad + `":"1","` + totalGPU + `":"2"}}`
	for _, tc := range []struct {
		name, next string
		refused    bool
	}{
		{name: "another field changes", next: `{"monitoring":true,"resourceQuotas":{"` + bad + `":"1","` + totalGPU + `":"2"}}`},
		{name: "the budget beside it changes", next: `{"monitoring":false,"resourceQuotas":{"` + bad + `":"1","` + totalGPU + `":"3"}}`},
		{name: "the value of the key changes", next: `{"monitoring":false,"resourceQuotas":{"` + bad + `":"2","` + totalGPU + `":"2"}}`, refused: true},
		{name: "the key is added beside another", next: `{"monitoring":false,"resourceQuotas":{"` + bad + `":"1","H100.gpuclass.cozystack.io/devices":"1","` + totalGPU + `":"2"}}`, refused: true},
		{name: "the key is dropped", next: `{"monitoring":false,"resourceQuotas":{"` + totalGPU + `":"2"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, "Tenant", new(int),
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "2", bad: "1"}))
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", tc.next), []byte(stored))
			if refused := err != nil || len(errs) > 0; refused != tc.refused {
				t.Fatalf("errs=%v err=%v, want refused=%v", errs, err, tc.refused)
			}
		})
	}
	t.Run("created", func(t *testing.T) {
		r := gpuProducerREST(t, "Tenant", new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil))
		errs, _ := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", `{"resourceQuotas":{"`+bad+`":"1"}}`), nil)
		if len(errs) == 0 {
			t.Fatal("a new key that names no budget was admitted")
		}
	})
}

// A stored key that names no budget declares nothing, so it takes nothing
// from the pool around it and does not stop a write there.
func TestGPUStoredKeyThatNamesNoBudgetDoesNotAffectItsPool(t *testing.T) {
	objects := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "4"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/gpus": "9"}),
	}
	if got := createGPUVM(t, objects, "tenant-child", "a", "4"); got != "" {
		t.Fatalf("a write that fits the root's budget: %q", got)
	}
	if got := createGPUVM(t, objects, "tenant-child", "a", "5"); !strings.Contains(got, "requested 5 exceeds the remaining 4") {
		t.Fatalf("a write over the root's budget: %q", got)
	}
}

// A stored key or value of another form declares nothing for that key; the
// budgets of the same Tenant beside it act as written, wherever the Tenant
// is read.
func TestGPUBudgetBesideAStoredKeyOfAnotherFormIsEnforced(t *testing.T) {
	const noBudget = "gpuclass.cozystack.io/gpus"
	for name, kept := range map[string]map[string]string{
		"a value of another form":    {classAKey: "1500m"},
		"a key that names no budget": {noBudget: "1"},
	} {
		t.Run(name, func(t *testing.T) {
			stored := map[string]string{totalGPU: "2"}
			for k, v := range kept {
				stored[k] = v
			}
			objects := []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}),
				tenantHelmRelease(t, "p", rootTenantNamespace, stored),
			}
			if got := createGPUVM(t, objects, "tenant-p", "a", "5"); !strings.Contains(got, `requested 5 exceeds the remaining 2 of GPU budget "gpuclass.cozystack.io/devices"`) {
				t.Fatalf("a VM over the budget written beside the kept one: %q", got)
			}
			r := gpuProducerREST(t, "Tenant", new(int), objects...)
			sub := childApplication(t, "sub", "tenant-p", map[string]string{totalGPU: "5"})
			errs, err := r.validateGPUBudget(context.Background(), sub, nil)
			if err != nil || len(errs) == 0 || !strings.Contains(errs[0].Detail, "of the tenant owning namespace tenant-p") {
				t.Fatalf("errs=%v err=%v, want the sub-tenant carved out of p", errs, err)
			}
		})
	}
}

// Writes of a Tenant that keeps a stored key of another form read its stored
// budgets as the pools do, so an unreadable release in the owner's pool
// blocks only a budget the write raises.
func TestGPUTenantWriteBesideAStoredKeyOfAnotherFormAndAnUnreadableRelease(t *testing.T) {
	const noBudget = "gpuclass.cozystack.io/gpus"
	stored := `{"monitoring":false,"resourceQuotas":{"` + noBudget + `":"1","` + totalGPU + `":"2"}}`
	next := func(monitoring bool, budget string) string {
		return fmt.Sprintf(`{"monitoring":%v,"resourceQuotas":{"%s":"1","%s":"%s"}}`, monitoring, noBudget, totalGPU, budget)
	}
	for _, tc := range []struct {
		name, next  string
		broken      bool
		unavailable bool
	}{
		{name: "monitoring flips", next: next(true, "2"), broken: true},
		{name: "the budget is lowered", next: next(false, "1"), broken: true},
		{name: "the budget is raised", next: next(false, "3"), broken: true, unavailable: true},
		{name: "the budget is raised with nothing unreadable", next: next(false, "3")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}),
				tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "2", noBudget: "1"}),
			}
			if tc.broken {
				objects = append(objects, gpuRelease(rootTenantNamespace, "vm-instance-broken", vmInstanceKind, `{"gpus":[{"className":"a","count":"x"}]}`))
			}
			r := gpuProducerREST(t, "Tenant", new(int), objects...)
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "child", tc.next), []byte(stored))
			if len(errs) > 0 || tc.unavailable != apierrors.IsInternalError(err) || !tc.unavailable && err != nil {
				t.Fatalf("errs=%v err=%v, want unavailable=%v", errs, err, tc.unavailable)
			}
		})
	}
	// The raised budget, once stored, holds in the Tenant's own pool.
	objects := []client.Object{
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "10"}),
		tenantHelmRelease(t, "child", rootTenantNamespace, map[string]string{totalGPU: "3", noBudget: "1"}),
	}
	if got := createGPUVM(t, objects, "tenant-child", "a", "7"); !strings.Contains(got, "requested 7 exceeds the remaining 3") {
		t.Fatalf("a VM over the raised budget: %q", got)
	}
}
