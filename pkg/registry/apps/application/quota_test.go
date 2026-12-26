/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package application

import (
	"context"
	"encoding/json"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/config"
)

const testTenantPrefix = "tenant-"

// tenantValuesJSON renders a tenant values blob carrying the given declared
// resourceQuotas. A nil/empty map yields a blob with no quota (unbounded).
func tenantValuesJSON(t *testing.T, quotas map[string]string) *apiextv1.JSON {
	t.Helper()
	values := map[string]any{}
	if len(quotas) > 0 {
		values["resourceQuotas"] = quotas
	}
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatalf("marshal tenant values: %v", err)
	}
	return &apiextv1.JSON{Raw: raw}
}

// tenantHelmRelease builds a tenant HelmRelease (as stored by the aggregated
// apiserver) named "<prefix><name>" in namespace, with the given declared
// quotas.
func tenantHelmRelease(t *testing.T, name, namespace string, quotas map[string]string) *helmv2.HelmRelease {
	t.Helper()
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testTenantPrefix + name,
			Namespace: namespace,
			Labels: map[string]string{
				ApplicationKindLabel:  "Tenant",
				ApplicationGroupLabel: appsv1alpha1.GroupName,
				ApplicationNameLabel:  name,
			},
		},
		Spec: helmv2.HelmReleaseSpec{
			Values: tenantValuesJSON(t, quotas),
		},
	}
}

// newTenantREST wires a tenant REST handler over a fake client seeded with the
// given HelmReleases.
func newTenantREST(t *testing.T, objects ...client.Object) *REST {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatalf("register helmv2 scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("register corev1 scheme: %v", err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return &REST{
		c: fakeClient,
		w: fakeClient,
		gvk: schema.GroupVersionKind{
			Group:   appsv1alpha1.GroupName,
			Version: "v1alpha1",
			Kind:    "Tenant",
		},
		gvr: schema.GroupVersionResource{
			Group:    appsv1alpha1.GroupName,
			Version:  "v1alpha1",
			Resource: "tenants",
		},
		kindName: "Tenant",
		releaseConfig: config.ReleaseConfig{
			Prefix: testTenantPrefix,
		},
	}
}

// childApplication builds a Tenant Application named name in namespace with the
// given declared quotas.
func childApplication(t *testing.T, name, namespace string, quotas map[string]string) *appsv1alpha1.Application {
	t.Helper()
	return &appsv1alpha1.Application{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "apps.cozystack.io/v1alpha1",
			Kind:       "Tenant",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: tenantValuesJSON(t, quotas),
	}
}

// usageQuota builds a ResourceQuota reporting current usage (status.used) in a
// namespace, keyed in the rendered quota key space (e.g. "limits.cpu").
func usageQuota(t *testing.T, namespace, name string, used map[string]string) *corev1.ResourceQuota {
	t.Helper()
	rl := corev1.ResourceList{}
	for k, v := range used {
		rl[corev1.ResourceName(k)] = resource.MustParse(v)
	}
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Status:     corev1.ResourceQuotaStatus{Used: rl},
	}
}

func TestUsageKey(t *testing.T) {
	cases := map[string]string{
		"cpu":                    "limits.cpu",
		"memory":                 "limits.memory",
		"ephemeral-storage":      "limits.ephemeral-storage",
		"devices.com/nvidia":     "requests.devices.com/nvidia",
		"hugepages-2Mi":          "requests.hugepages-2Mi",
		"storage":                "requests.storage",
		"pods":                   "pods",
		"services.loadbalancers": "services.loadbalancers",
	}
	for raw, want := range cases {
		if got := usageKey(raw); got != want {
			t.Errorf("usageKey(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestValidateTenantResourceQuotas(t *testing.T) {
	tests := []struct {
		name string
		// parent owns the namespace the child is created in; its HelmRelease
		// lives one level up.
		parent *helmv2.HelmRelease
		// siblings already exist in the child's namespace.
		siblings []*helmv2.HelmRelease
		// child being created/updated.
		childName   string
		childNS     string
		childQuotas map[string]string
		wantDenied  bool
	}{
		{
			name:        "child within parent budget is allowed",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "4"},
			wantDenied:  false,
		},
		{
			name:        "child exactly at remaining is allowed",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			siblings:    []*helmv2.HelmRelease{tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"cpu": "4"})},
			childName:   "baz",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "6"},
			wantDenied:  false,
		},
		{
			name:        "child exceeding remaining after sibling carve-out is denied",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			siblings:    []*helmv2.HelmRelease{tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"cpu": "4"})},
			childName:   "baz",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "7"},
			wantDenied:  true,
		},
		{
			name:        "child exceeding parent total is denied",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "11"},
			wantDenied:  true,
		},
		{
			name:        "child without quota shares parent pool (allowed)",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: nil,
			wantDenied:  false,
		},
		{
			name:        "unbounded parent does not constrain child",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", nil),
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "1000"},
			wantDenied:  false,
		},
		{
			name:        "missing parent HelmRelease does not constrain child",
			parent:      nil,
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "1000"},
			wantDenied:  false,
		},
		{
			name:        "per-resource enforcement denies only the over-budget resource",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10", "memory": "20Gi"}),
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"cpu": "5", "memory": "25Gi"},
			wantDenied:  true,
		},
		{
			name:        "child bounding a resource the parent does not bound is allowed",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			childName:   "bar",
			childNS:     "tenant-foo",
			childQuotas: map[string]string{"memory": "999Gi"},
			wantDenied:  false,
		},
		{
			name:        "deep nesting: grandchild within child budget allowed",
			parent:      tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"cpu": "6"}),
			childName:   "baz",
			childNS:     "tenant-foo-bar",
			childQuotas: map[string]string{"cpu": "5"},
			wantDenied:  false,
		},
		{
			name:        "deep nesting: grandchild exceeding child budget denied",
			parent:      tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"cpu": "6"}),
			childName:   "baz",
			childNS:     "tenant-foo-bar",
			childQuotas: map[string]string{"cpu": "7"},
			wantDenied:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objects []client.Object
			if tc.parent != nil {
				objects = append(objects, tc.parent)
			}
			for _, s := range tc.siblings {
				objects = append(objects, s)
			}
			r := newTenantREST(t, objects...)

			app := childApplication(t, tc.childName, tc.childNS, tc.childQuotas)
			errs := r.validateTenantResourceQuotas(context.Background(), app)
			gotDenied := len(errs) > 0
			if gotDenied != tc.wantDenied {
				t.Fatalf("validateTenantResourceQuotas denied=%v, want %v (errors: %v)", gotDenied, tc.wantDenied, errs)
			}
		})
	}
}

// TestValidateTenantResourceQuotas_PrefixedKeys: resourceQuotas takes
// shorthand keys only, so a declaration with a requests. or limits. key is
// refused, whatever its ancestors declare.
func TestValidateTenantResourceQuotas_PrefixedKeys(t *testing.T) {
	tests := []struct {
		name        string
		parent      *helmv2.HelmRelease
		childQuotas map[string]string
	}{
		{
			name:        "child declaring requests.cpu is rejected",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			childQuotas: map[string]string{"requests.cpu": "1"},
		},
		{
			name:        "child declaring limits.memory is rejected under an unbounded parent",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", nil),
			childQuotas: map[string]string{"limits.memory": "1Gi"},
		},
		{
			name:        "child declaring a prefixed extended resource is rejected",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", nil),
			childQuotas: map[string]string{"requests.example.com/device": "1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newTenantREST(t, tc.parent)
			errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "baz", "tenant-foo", tc.childQuotas))
			if len(errs) == 0 {
				t.Fatalf("validateTenantResourceQuotas admitted %v, want it refused", tc.childQuotas)
			}
		})
	}
}

// TestValidateTenantResourceQuotas_StoredPrefixedKeys: a tenant stored before
// prefixed keys were refused is read the way the tenant quota controller reads
// it. Its prefixed key declares no budget of the shorthand resource, so it
// reserves nothing, bounds nothing, and its usage stays in its parent's pool.
func TestValidateTenantResourceQuotas_StoredPrefixedKeys(t *testing.T) {
	tests := []struct {
		name        string
		parent      *helmv2.HelmRelease
		sibling     *helmv2.HelmRelease
		siblingUsed map[string]string
		childQuotas map[string]string
		wantDenied  bool
	}{
		{
			// 8 in use by the sibling + 8 requested exceed the parent's 10.
			name:        "sibling usage counts in the parent's pool",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"example.com/device": "10"}),
			sibling:     tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"requests.example.com/device": "2"}),
			siblingUsed: map[string]string{"requests.example.com/device": "8"},
			childQuotas: map[string]string{"example.com/device": "8"},
			wantDenied:  true,
		},
		{
			name:        "the rest of the parent's pool stays grantable",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"example.com/device": "10"}),
			sibling:     tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"requests.example.com/device": "2"}),
			siblingUsed: map[string]string{"requests.example.com/device": "8"},
			childQuotas: map[string]string{"example.com/device": "2"},
			wantDenied:  false,
		},
		{
			name:        "sibling cpu usage counts in the parent's pool",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"}),
			sibling:     tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"requests.cpu": "2"}),
			siblingUsed: map[string]string{"limits.cpu": "6"},
			childQuotas: map[string]string{"cpu": "6"},
			wantDenied:  true,
		},
		{
			// The parent's prefixed key bounds nothing at runtime, and no
			// other ancestor declares cpu.
			name:        "parent stored with requests.cpu does not bound a child's cpu",
			parent:      tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"requests.cpu": "10"}),
			childQuotas: map[string]string{"cpu": "11"},
			wantDenied:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			objects := []client.Object{tc.parent}
			if tc.sibling != nil {
				objects = append(objects, tc.sibling)
			}
			if tc.siblingUsed != nil {
				objects = append(objects, usageQuota(t, "tenant-foo-bar", "tenant-quota", tc.siblingUsed))
			}
			r := newTenantREST(t, objects...)

			errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "baz", "tenant-foo", tc.childQuotas))
			if gotDenied := len(errs) > 0; gotDenied != tc.wantDenied {
				t.Fatalf("validateTenantResourceQuotas denied=%v, want %v (errors: %v)", gotDenied, tc.wantDenied, errs)
			}
		})
	}
}

func TestPrefixedQuotaKey(t *testing.T) {
	cases := []struct {
		key          string
		wantShort    string
		wantPrefixed bool
	}{
		{"cpu", "cpu", false},
		{"requests.cpu", "cpu", true},
		{"limits.memory", "memory", true},
		{"requests.storage", "storage", true},
		{"requests.nvidia.com/gpu", "nvidia.com/gpu", true},
		{"services.loadbalancers", "services.loadbalancers", false},
		{"requests.", "requests.", false},
	}
	for _, tc := range cases {
		short, prefixed := prefixedQuotaKey(tc.key)
		if short != tc.wantShort || prefixed != tc.wantPrefixed {
			t.Errorf("prefixedQuotaKey(%q) = (%q, %v), want (%q, %v)", tc.key, short, prefixed, tc.wantShort, tc.wantPrefixed)
		}
	}
}

// TestValidateTenantResourceQuotas_UpdateExcludesSelf verifies that raising a
// tenant's own quota does not double-count its existing carve-out as a sibling.
func TestValidateTenantResourceQuotas_UpdateExcludesSelf(t *testing.T) {
	parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"})
	// "bar" already exists in tenant-foo with cpu=4. Raising it to cpu=9 must
	// be allowed (only sibling carve-outs other than bar count, and there are
	// none), not rejected as 4+9 > 10.
	self := tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"cpu": "4"})
	r := newTenantREST(t, parent, self)

	app := childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "9"})
	if errs := r.validateTenantResourceQuotas(context.Background(), app); len(errs) > 0 {
		t.Fatalf("update of own quota within parent budget should be allowed, got: %v", errs)
	}

	// Raising bar above the full parent budget is still rejected.
	appOver := childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "11"})
	if errs := r.validateTenantResourceQuotas(context.Background(), appOver); len(errs) == 0 {
		t.Fatalf("update of own quota above parent budget should be denied")
	}
}

// TestValidateTenantResourceQuotas_PoolUsage verifies that the parent pool's
// current usage is carved out of the budget available to a new child, so the
// sub-tree invariant holds at declaration time.
func TestValidateTenantResourceQuotas_PoolUsage(t *testing.T) {
	// foo budget cpu=10, already using 8 in its own namespace. A child asking
	// for 10 must be denied (only 2 left); a child asking for 2 is allowed.
	t.Run("parent usage shrinks remaining", func(t *testing.T) {
		parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"})
		used := usageQuota(t, "tenant-foo", "tenant-quota", map[string]string{"limits.cpu": "8"})
		r := newTenantREST(t, parent, used)

		denied := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "10"}))
		if len(denied) == 0 {
			t.Fatalf("child cpu=10 should be denied when parent pool already uses 8 of 10")
		}
		allowed := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "2"}))
		if len(allowed) > 0 {
			t.Fatalf("child cpu=2 should be allowed (2 left), got: %v", allowed)
		}
	})

	// Usage in a bounded child's own namespace (its own pool) must not count
	// against the parent pool's remaining budget.
	t.Run("bounded child usage excluded from parent pool", func(t *testing.T) {
		parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"})
		child := tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"cpu": "4"})
		// bar uses its full 4 in its own namespace.
		childUsed := usageQuota(t, "tenant-foo-bar", "tenant-quota", map[string]string{"limits.cpu": "4"})
		r := newTenantREST(t, parent, child, childUsed)

		// Raising bar to 9 must still be allowed: bar's own usage is in its own
		// pool, and as the tenant being updated it is excluded anyway.
		if errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "9"})); len(errs) > 0 {
			t.Fatalf("raising own quota within budget must be allowed, got: %v", errs)
		}
	})

	t.Run("parent usage of an extended resource shrinks remaining", func(t *testing.T) {
		parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"example.com/device": "2"})
		used := usageQuota(t, "tenant-foo", "tenant-quota", map[string]string{"requests.example.com/device": "2"})
		r := newTenantREST(t, parent, used)

		if errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"example.com/device": "1"})); len(errs) == 0 {
			t.Fatalf("child example.com/device=1 should be denied when the parent pool already uses 2 of 2")
		}
	})

	t.Run("parent usage of an extended resource leaves the rest grantable", func(t *testing.T) {
		parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"example.com/device": "2"})
		used := usageQuota(t, "tenant-foo", "tenant-quota", map[string]string{"requests.example.com/device": "1"})
		r := newTenantREST(t, parent, used)

		if errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"example.com/device": "1"})); len(errs) > 0 {
			t.Fatalf("child example.com/device=1 should be allowed when the parent pool uses 1 of 2, got: %v", errs)
		}
	})

	// No rendered usage yet (freshly-created parent, Flux has not rendered the
	// quota): usage degrades to zero and behaviour matches the pre-usage gate.
	t.Run("absent usage degrades to budget-only check", func(t *testing.T) {
		parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"})
		r := newTenantREST(t, parent)
		if errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "10"})); len(errs) > 0 {
			t.Fatalf("with no recorded usage a full-budget child must be allowed, got: %v", errs)
		}
	})
}

// TestValidateTenantResourceQuotas_PerResourceOwner: each requested resource
// is checked against the nearest ancestor that declares it, and against the
// usage and reservations of every tenant drawing it from that ancestor, however
// many unrelated resources the tenants in between declare.
func TestValidateTenantResourceQuotas_PerResourceOwner(t *testing.T) {
	tests := []struct {
		name    string
		objects []client.Object
		child   *appsv1alpha1.Application
		denied  bool
	}{{
		name: "usage of a child declaring an unrelated key counts against its parent",
		objects: []client.Object{
			tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"}),
			tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"services.loadbalancers": "1"}),
			usageQuota(t, "tenant-foo-bar", "tenant-quota-allocated", map[string]string{"limits.cpu": "4"}),
		},
		child:  childApplication(t, "baz", "tenant-foo", map[string]string{"cpu": "1"}),
		denied: true,
	}, {
		name: "grandchild under a child declaring an unrelated key is bounded by the grandparent",
		objects: []client.Object{
			tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"}),
			tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"services.loadbalancers": "1"}),
		},
		child:  childApplication(t, "baz", "tenant-foo-bar", map[string]string{"cpu": "100"}),
		denied: true,
	}, {
		name: "grandchild under an unbounded child is bounded by the grandparent",
		objects: []client.Object{
			tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"}),
			tenantHelmRelease(t, "bar", "tenant-foo", nil),
		},
		child:  childApplication(t, "baz", "tenant-foo-bar", map[string]string{"cpu": "100"}),
		denied: true,
	}, {
		name: "reservations below an unbounded child count against the grandparent",
		objects: []client.Object{
			tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"}),
			tenantHelmRelease(t, "bar", "tenant-foo", nil),
			tenantHelmRelease(t, "qux", "tenant-foo-bar", map[string]string{"cpu": "3"}),
		},
		child:  childApplication(t, "baz", "tenant-foo", map[string]string{"cpu": "2"}),
		denied: true,
	}, {
		name: "grandchild within the grandparent's remaining budget is allowed",
		objects: []client.Object{
			tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"}),
			tenantHelmRelease(t, "bar", "tenant-foo", map[string]string{"services.loadbalancers": "1"}),
			usageQuota(t, "tenant-foo", "tenant-quota", map[string]string{"limits.cpu": "1"}),
		},
		child:  childApplication(t, "baz", "tenant-foo-bar", map[string]string{"cpu": "3"}),
		denied: false,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			errs := newTenantREST(t, tc.objects...).validateTenantResourceQuotas(context.Background(), tc.child)
			if denied := len(errs) > 0; denied != tc.denied {
				t.Fatalf("validateTenantResourceQuotas denied=%v, want %v (errors: %v)", denied, tc.denied, errs)
			}
		})
	}
}

// TestValidateTenantResourceQuotas_NegativeAmount: a negative amount must not
// pass admission, and one already stored must not free budget for others.
func TestValidateTenantResourceQuotas_NegativeAmount(t *testing.T) {
	parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"})
	if errs := newTenantREST(t, parent).validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "-1000"})); len(errs) == 0 {
		t.Fatalf("a negative cpu amount must be refused")
	}
	stored := tenantHelmRelease(t, "qux", "tenant-foo", map[string]string{"cpu": "-1000"})
	if errs := newTenantREST(t, parent, stored).validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "5"})); len(errs) == 0 {
		t.Fatalf("a stored negative cpu amount must not raise the parent's remaining 4")
	}
}

// TestValidateTenantResourceQuotas_ExactKey: the chart reads only the exact
// resourceQuotas key, so admission must check the same object, whatever a key
// differing only in case carries next to it.
func TestValidateTenantResourceQuotas_ExactKey(t *testing.T) {
	parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "4"})
	child := childApplication(t, "bar", "tenant-foo", nil)
	child.Spec.Raw = []byte(`{"resourceQuotas":{"cpu":"100"},"resourcequotas":{"cpu":"1"}}`)
	if errs := newTenantREST(t, parent).validateTenantResourceQuotas(context.Background(), child); len(errs) == 0 {
		t.Fatalf("a child rendering cpu=100 under a parent with cpu=4 must be refused")
	}
	sibling := tenantHelmRelease(t, "qux", "tenant-foo", nil)
	sibling.Spec.Values.Raw = []byte(`{"resourceQuotas":{"cpu":"3"},"ResourceQuotas":{"cpu":"0"}}`)
	if errs := newTenantREST(t, parent, sibling).validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{"cpu": "2"})); len(errs) == 0 {
		t.Fatalf("a sibling rendering cpu=3 leaves 1 of the parent's 4; cpu=2 must be refused")
	}
}

// GPU budget keys are checked by the GPU budget check, so the ordinary
// carve-out rules neither count nor refuse them.
func TestValidateTenantResourceQuotas_IgnoresGPUBudgetKeys(t *testing.T) {
	const total, class = "gpuclass.cozystack.io/devices", "l40s.gpuclass.cozystack.io/devices"
	parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{total: "1", class: "1", "cpu": "4"})
	r := newTenantREST(t, parent)
	if errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{total: "3", class: "3", "cpu": "1"})); len(errs) != 0 {
		t.Fatalf("GPU budget keys were checked as ordinary quota: %v", errs)
	}
	if errs := r.validateTenantResourceQuotas(context.Background(), childApplication(t, "bar", "tenant-foo", map[string]string{total: "3", "cpu": "5"})); len(errs) == 0 {
		t.Fatalf("an ordinary key next to a GPU budget key must still be checked")
	}
}

// A tenant that declares only GPU budgets claims no ordinary resource of its
// own, so it stays in its parent's pool of that resource: its usage counts
// against the parent, and a sibling may take only what is left.
func TestGPUOnlyTenantSharesOrdinaryResourcePool(t *testing.T) {
	const total, class = "gpuclass.cozystack.io/devices", "h100.gpuclass.cozystack.io/devices"
	for _, tc := range []struct {
		key, usedKey, budget, used, remaining string
	}{
		{"cpu", "limits.cpu", "10", "8", "2"},
		{"memory", "limits.memory", "10Gi", "8Gi", "2Gi"},
		{"ephemeral-storage", "limits.ephemeral-storage", "10Gi", "8Gi", "2Gi"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			for _, gpuQuotas := range []map[string]string{nil, {total: "2"}, {class: "2"}} {
				parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{tc.key: tc.budget})
				child := tenantHelmRelease(t, "c", "tenant-foo", gpuQuotas)
				used := usageQuota(t, "tenant-foo-c", "tenant-quota-allocated", map[string]string{tc.usedKey: tc.used})
				r := newTenantREST(t, parent, child, used)
				for _, request := range []struct {
					amount string
					denied bool
				}{{tc.budget, true}, {tc.remaining, false}} {
					app := childApplication(t, "sibling", "tenant-foo", map[string]string{tc.key: request.amount})
					errs := r.validateTenantResourceQuotas(context.Background(), app)
					if (len(errs) > 0) != request.denied {
						t.Errorf("GPU quotas %v, sibling %s=%s: errors %v, want denied=%v", gpuQuotas, tc.key, request.amount, errs, request.denied)
					}
				}
			}
		})
	}
}

// The usage of a GPU-only tenant and of its sub-tree counts in its parent's
// pool of every ordinary resource.
func TestGPUOnlyTenantPoolUsage(t *testing.T) {
	const total = "gpuclass.cozystack.io/devices"
	for _, res := range []string{"cpu", "memory", "ephemeral-storage", "example.com/device", "hugepages-2Mi", "storage", "pods"} {
		t.Run(res, func(t *testing.T) {
			parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{res: "10"})
			child := tenantHelmRelease(t, "c", "tenant-foo", map[string]string{total: "2"})
			grandchild := tenantHelmRelease(t, "d", "tenant-foo-c", nil)
			childUsed := usageQuota(t, "tenant-foo-c", "tenant-quota-allocated", map[string]string{usageKey(res): "5"})
			grandchildUsed := usageQuota(t, "tenant-foo-c-d", "tenant-quota-allocated", map[string]string{usageKey(res): "3"})
			r := newTenantREST(t, parent, child, grandchild, childUsed, grandchildUsed)
			declared, err := r.declaredQuotasByNamespace(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			used, err := r.parentPoolUsage(context.Background(), "tenant-foo", res, declared)
			if err != nil {
				t.Fatal(err)
			}
			if got := used[usageKey(res)]; got.Cmp(resource.MustParse("8")) != 0 {
				t.Errorf("parent pool %s usage = %s, want 8", usageKey(res), got.String())
			}
		})
	}
}

// A tenant that declares an ordinary resource, alone or next to a GPU budget,
// holds its own pool of it: its usage is charged as its declared quota, not
// again on top of it.
func TestOrdinaryResourceDeclarationKeepsSeparatePool(t *testing.T) {
	const total = "gpuclass.cozystack.io/devices"
	for name, quotas := range map[string]map[string]string{
		"ordinary": {"cpu": "4"},
		"mixed":    {"cpu": "4", total: "2"},
	} {
		t.Run(name, func(t *testing.T) {
			parent := tenantHelmRelease(t, "foo", "tenant-root", map[string]string{"cpu": "10"})
			child := tenantHelmRelease(t, "c", "tenant-foo", quotas)
			used := usageQuota(t, "tenant-foo-c", "tenant-quota", map[string]string{"limits.cpu": "4"})
			r := newTenantREST(t, parent, child, used)
			app := childApplication(t, "sibling", "tenant-foo", map[string]string{"cpu": "6"})
			if errs := r.validateTenantResourceQuotas(context.Background(), app); len(errs) > 0 {
				t.Errorf("child usage counted in addition to its declared quota: %v", errs)
			}
		})
	}
}

// The namespace a tenant release owns depends only on where the release is
// and what it is called, never on the release prefix of the REST that reads
// it: the GPU checks of every application kind map tenants alike.
func TestTenantNamespace(t *testing.T) {
	for _, tc := range []struct {
		parent, name, want string
	}{
		{"tenant-root", "root", "tenant-root"},
		{"tenant-root", "foo", "tenant-foo"},
		{"tenant-foo", "root", "tenant-foo-root"},
		{"tenant-foo", "bar", "tenant-foo-bar"},
		{"tenant-foo-bar", "baz", "tenant-foo-bar-baz"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			if got := tenantNamespace(tc.parent, tc.name); got != tc.want {
				t.Errorf("tenantNamespace(%q, %q) = %q, want %q", tc.parent, tc.name, got, tc.want)
			}
		})
	}
}
