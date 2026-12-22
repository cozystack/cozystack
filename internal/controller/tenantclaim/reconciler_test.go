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

package tenantclaim

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, internalv1alpha1.AddToScheme, helmv2.AddToScheme, cozyv1alpha1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func raw(t *testing.T, v any) *apiextensionsv1.JSON {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return &apiextensionsv1.JSON{Raw: b}
}

func claim(ns, name string, uid types.UID, values map[string]any) *internalv1alpha1.TenantClaim {
	c := &internalv1alpha1.TenantClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: uid}}
	if values != nil {
		b, _ := json.Marshal(values)
		c.Spec.Values = &apiextensionsv1.JSON{Raw: b}
	}
	return c
}

type env struct {
	t   *testing.T
	c   client.Client
	r   *Reconciler
	gc  *AllocationReconciler
	ctx context.Context
}

// parentContexts are the contexts the tenants above the ones under test
// already have: tenant-root's from its values Secret, tenant-acme's from
// tenant-root's.
var parentContexts = map[string]internalv1alpha1.TenantContext{
	"tenant-root": {Host: "example.org", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: "tenant-root", SeaweedFS: "tenant-root"},
	"tenant-acme": {Host: "acme.example.org", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: "tenant-acme", SeaweedFS: "tenant-root"},
}

// fixtureLabel marks the parent allocation withParents adds, which the
// tests counting allocations leave out.
const fixtureLabel = "test.cozystack.io/parent-fixture"

// withParents adds what a cluster above the tenants under test holds: the
// values Secret of tenant-root and the allocation of tenant-acme with its
// context, unless the test brings its own.
func withParents(objs []client.Object) []client.Object {
	given := map[string]bool{}
	for _, o := range objs {
		if a, ok := o.(*internalv1alpha1.TenantAllocation); ok {
			given[a.Name] = true
			if tc, isParent := parentContexts[a.Name]; isParent && a.Status.Context == nil {
				a.Status.Context = &tc
			}
		}
		if sec, ok := o.(*corev1.Secret); ok && sec.Name == valuesSecret {
			if sec.Namespace == rootNamespace {
				given["secret"] = true
			}
			given["secret/"+sec.Namespace] = true
		}
		if ns, ok := o.(*corev1.Namespace); ok {
			given["ns/"+ns.Name] = true
		}
	}
	if !given["secret"] {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: rootNamespace, Name: valuesSecret},
			Data:       map[string][]byte{"values.yaml": []byte("_cluster: {}\n_namespace:\n  host: example.org\n  etcd: tenant-root\n  ingress: tenant-root\n  monitoring: tenant-root\n  seaweedfs: tenant-root\n")},
		})
	}
	for _, ns := range []string{rootNamespace, "tenant-acme"} {
		if !given["ns/"+ns] {
			objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, UID: types.UID(ns + "-uid")}})
		}
	}
	if !given["secret/tenant-acme"] {
		objs = append(objs, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: valuesSecret},
			Data:       map[string][]byte{"values.yaml": []byte("_cluster:\n  root-host: example.org\n_namespace:\n  host: acme.example.org\n  etcd: tenant-root\n  ingress: tenant-root\n  monitoring: tenant-acme\n  seaweedfs: tenant-root\n")},
		})
	}
	if !given["tenant-acme"] {
		tc := parentContexts["tenant-acme"]
		objs = append(objs, &internalv1alpha1.TenantAllocation{
			ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme", Labels: map[string]string{fixtureLabel: "true"}},
			Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-root", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-root", Name: "acme", UID: "acme-uid"}},
			Status:     internalv1alpha1.TenantAllocationStatus{Phase: internalv1alpha1.TenantAllocationBound, Context: &tc},
		})
	}
	return objs
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(withParents(objs)...).
		WithStatusSubresource(&internalv1alpha1.TenantClaim{}, &internalv1alpha1.TenantAllocation{}, &helmv2.HelmRelease{}).
		Build()
	return &env{
		t:   t,
		c:   c,
		r:   &Reconciler{Client: c, APIReader: c, Scheme: s},
		gc:  &AllocationReconciler{Client: c, APIReader: c},
		ctx: context.Background(),
	}
}

func (e *env) reconcile(ns, name string) ctrl.Result {
	e.t.Helper()
	res, err := e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	if err != nil {
		e.t.Fatalf("reconcile %s/%s: %v", ns, name, err)
	}
	return res
}

func (e *env) collect(name string) {
	e.t.Helper()
	if _, err := e.gc.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		e.t.Fatalf("collect %s: %v", name, err)
	}
}

func (e *env) getClaim(ns, name string) *internalv1alpha1.TenantClaim {
	e.t.Helper()
	c := &internalv1alpha1.TenantClaim{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: ns, Name: name}, c); err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *env) allocations() []internalv1alpha1.TenantAllocation {
	e.t.Helper()
	list := &internalv1alpha1.TenantAllocationList{}
	if err := e.c.List(e.ctx, list); err != nil {
		e.t.Fatal(err)
	}
	out := list.Items[:0]
	for _, a := range list.Items {
		if a.Labels[fixtureLabel] == "" {
			out = append(out, a)
		}
	}
	return out
}

func (e *env) release(ns, name string) *helmv2.HelmRelease {
	e.t.Helper()
	hr := &helmv2.HelmRelease{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: ns, Name: name}, hr); err != nil {
		e.t.Fatalf("get release %s/%s: %v", ns, name, err)
	}
	return hr
}

func decode(t *testing.T, j *apiextensionsv1.JSON) map[string]any {
	t.Helper()
	out := map[string]any{}
	if j == nil {
		return out
	}
	if err := json.Unmarshal(j.Raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNewClaimGetsRandomNamespaceUnderParent(t *testing.T) {
	e := newEnv(t, claim("tenant-acme", "dev-team-2", "uid-1", map[string]any{"monitoring": true, "modules": map[string]any{"monitoring": map[string]any{"a": 1}}}))
	e.reconcile("tenant-acme", "dev-team-2")

	allocs := e.allocations()
	if len(allocs) != 1 {
		t.Fatalf("want 1 allocation, got %d", len(allocs))
	}
	a := allocs[0]
	suffix, ok := strings.CutPrefix(a.Name, "tenant-acme-")
	if !ok || len(suffix) != randomSuffixLength || strings.Contains(suffix, "-") {
		t.Fatalf("allocation name %q is not tenant-acme-<5 chars without dashes>", a.Name)
	}
	if a.Spec.Parent != "tenant-acme" || a.Spec.ClaimRef.UID != "uid-1" || a.Status.Phase != internalv1alpha1.TenantAllocationBound {
		t.Fatalf("unexpected allocation %+v", a)
	}

	c := e.getClaim("tenant-acme", "dev-team-2")
	if c.Spec.AllocationName != a.Name || c.Status.Namespace != a.Name || c.Status.Phase != internalv1alpha1.TenantClaimBound {
		t.Fatalf("claim not bound to %s: spec=%+v status=%+v", a.Name, c.Spec, c.Status)
	}

	hr := e.release("tenant-acme", "tenant-dev-team-2")
	v := decode(t, hr.Spec.Values)
	if v[NamespaceValue] != a.Name {
		t.Fatalf("tenant release carries %v, want %s", v[NamespaceValue], a.Name)
	}
	if _, has := v["modules"]; has {
		t.Fatal("modules must not reach the tenant release")
	}
	if hr.Labels[internalv1alpha1.TenantNamespaceLabel] != a.Name || hr.Labels[appNameLabel] != "dev-team-2" || hr.Labels[appKindLabel] != "Tenant" {
		t.Fatalf("labels %v", hr.Labels)
	}
	if len(hr.OwnerReferences) != 1 || hr.OwnerReferences[0].Kind != "TenantClaim" {
		t.Fatalf("owner refs %v", hr.OwnerReferences)
	}

	// A second reconcile must not allocate again.
	e.reconcile("tenant-acme", "dev-team-2")
	if n := len(e.allocations()); n != 1 {
		t.Fatalf("second reconcile left %d allocations", n)
	}
}

func TestChildOfRootIsNamedTenantPrefix(t *testing.T) {
	e := newEnv(t, claim("tenant-root", "acme", "uid-1", nil))
	e.reconcile("tenant-root", "acme")
	a := e.allocations()[0]
	if !strings.HasPrefix(a.Name, "tenant-") || strings.Count(a.Name, "-") != 1 {
		t.Fatalf("child of root named %q", a.Name)
	}
}

func TestAllocationCreatedBeforeTheCrashIsReused(t *testing.T) {
	c := claim("tenant-acme", "dev", "uid-1", nil)
	orphan := newAllocation(c)
	orphan.Name = "tenant-acme-x9p2m"
	e := newEnv(t, c, orphan)

	e.reconcile("tenant-acme", "dev")
	if allocs := e.allocations(); len(allocs) != 1 || allocs[0].Name != "tenant-acme-x9p2m" {
		t.Fatalf("want the pre-crash allocation reused, got %v", allocs)
	}
	if got := e.getClaim("tenant-acme", "dev").Spec.AllocationName; got != "tenant-acme-x9p2m" {
		t.Fatalf("claim bound to %q", got)
	}
}

func TestStaticBindingAdoptsExistingRelease(t *testing.T) {
	c := claim("tenant-acme", "dev", "uid-1", map[string]any{"etcd": true})
	c.Spec.AllocationName = "tenant-acme-dev"
	// What the migration writes: claimRef by name, no UID yet.
	a := &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-dev"},
		Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-acme", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-acme", Name: "dev"}},
	}
	maxHistory := 9
	legacy := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: "tenant-dev", UID: "hr-uid", Labels: map[string]string{"apps.cozystack.io/user-x": "y"}},
		Spec: helmv2.HelmReleaseSpec{
			ChartRef:   &helmv2.CrossNamespaceSourceReference{Kind: "ExternalArtifact", Name: "custom", Namespace: "cozy-system"},
			MaxHistory: &maxHistory,
			Values:     raw(t, map[string]any{"etcd": true}),
		},
	}
	e := newEnv(t, c, a, legacy)
	e.reconcile("tenant-acme", "dev")

	hr := e.release("tenant-acme", "tenant-dev")
	if hr.UID != "hr-uid" || hr.Spec.ChartRef.Name != "custom" || *hr.Spec.MaxHistory != 9 || hr.Labels["apps.cozystack.io/user-x"] != "y" {
		t.Fatalf("existing release not updated in place: %+v", hr)
	}
	v := decode(t, hr.Spec.Values)
	if v["etcd"] != true || v[NamespaceValue] != "tenant-acme-dev" {
		t.Fatalf("values %v", v)
	}
	got := &internalv1alpha1.TenantAllocation{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.ClaimRef.UID != "uid-1" || got.Status.Phase != internalv1alpha1.TenantAllocationBound {
		t.Fatalf("allocation not bound: %+v", got)
	}
}

func TestStaticBindingRecreatesMissingAllocation(t *testing.T) {
	c := claim("tenant-root", "root", "uid-root", nil)
	c.Spec.AllocationName = "tenant-root"
	e := newEnv(t, c)
	e.reconcile("tenant-root", "root")
	got := &internalv1alpha1.TenantAllocation{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-root"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Parent != "" || got.Spec.ClaimRef.Name != "root" {
		t.Fatalf("root allocation %+v", got.Spec)
	}
	hr := e.release("tenant-root", "tenant-root")
	if decode(t, hr.Spec.Values)[NamespaceValue] != "tenant-root" {
		t.Fatalf("root release values %s", hr.Spec.Values.Raw)
	}
}

func TestAllocationOfAnotherClaimIsLost(t *testing.T) {
	c := claim("tenant-acme", "dev", "uid-1", nil)
	c.Spec.AllocationName = "tenant-acme-dev"
	a := &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-dev"},
		Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-acme", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-acme", Name: "other"}},
	}
	e := newEnv(t, c, a)
	e.reconcile("tenant-acme", "dev")
	if got := e.getClaim("tenant-acme", "dev"); got.Status.Phase != internalv1alpha1.TenantClaimLost {
		t.Fatalf("phase %s", got.Status.Phase)
	}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "tenant-dev"}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a lost claim must not render a release, got %v", err)
	}
}

func TestParentTooLongIsRefused(t *testing.T) {
	parent := "tenant-" + strings.Repeat("a", 52)
	e := newEnv(t, claim(parent, "x", "uid-1", nil))
	e.reconcile(parent, "x")
	if n := len(e.allocations()); n != 0 {
		t.Fatalf("allocated %d namespaces under a parent too long to name them", n)
	}
	if got := e.getClaim(parent, "x"); got.Status.Phase != internalv1alpha1.TenantClaimLost {
		t.Fatalf("phase %s", got.Status.Phase)
	}
}

func TestMonitoringModuleIsRenderedWithValuesAndRemoved(t *testing.T) {
	c := claim("tenant-acme", "dev", "uid-1", map[string]any{
		"monitoring": true,
		"modules":    map[string]any{"monitoring": map[string]any{"metricsStorages": []any{map[string]any{"name": "shortterm", "storage": "12Gi"}}}},
	})
	c.Spec.AllocationName = "tenant-acme-dev"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-dev"}}
	// The release the tenant chart rendered before modules moved here.
	// The shard operator has placed it on a shard.
	legacy := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-dev", Name: "monitoring", UID: "mon-uid",
		Labels:      map[string]string{shardLabel: "shard0"},
		Annotations: map[string]string{"meta.helm.sh/release-name": "tenant-dev"}}}
	e := newEnv(t, c, ns, legacy)
	e.reconcile("tenant-acme", "dev")

	hr := e.release("tenant-acme-dev", "monitoring")
	if hr.UID != "mon-uid" {
		t.Fatal("module release was recreated instead of taken over")
	}
	if hr.Labels[shardLabel] != "shard0" {
		t.Fatalf("the shard the shard operator assigned was overwritten: %q", hr.Labels[shardLabel])
	}
	if hr.Labels[ModuleOwnerLabel] != "tenant-acme-dev" || hr.Labels[TenantModuleLabel] != "true" || hr.Labels[appKindLabel] != "Monitoring" {
		t.Fatalf("labels %v", hr.Labels)
	}
	v := decode(t, hr.Spec.Values)
	if got := v["metricsStorages"].([]any)[0].(map[string]any)["storage"]; got != "12Gi" {
		t.Fatalf("module values %v", v)
	}
	if hr.Spec.ChartRef.Name != "cozystack-monitoring-application-default-monitoring" || len(hr.Spec.DependsOn) != 1 {
		t.Fatalf("spec %+v", hr.Spec)
	}
	if len(hr.OwnerReferences) != 1 || hr.OwnerReferences[0].Kind != "TenantAllocation" {
		t.Fatalf("owners %v", hr.OwnerReferences)
	}

	// Turning the module off removes the release.
	cur := e.getClaim("tenant-acme", "dev")
	cur.Spec.Values = raw(t, map[string]any{"monitoring": false})
	if err := e.c.Update(e.ctx, cur); err != nil {
		t.Fatal(err)
	}
	e.reconcile("tenant-acme", "dev")
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: "monitoring"}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("module release not removed: %v", err)
	}
}

func TestForeignModuleReleaseIsLeftAlone(t *testing.T) {
	c := claim("tenant-acme", "dev", "uid-1", map[string]any{"monitoring": false})
	c.Spec.AllocationName = "tenant-acme-dev"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-dev"}}
	foreign := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-dev", Name: "monitoring"}}
	e := newEnv(t, c, ns, foreign)
	e.reconcile("tenant-acme", "dev")
	e.release("tenant-acme-dev", "monitoring")
}

func TestTenantWaitsForParentNamespace(t *testing.T) {
	c := claim("tenant-acme", "dev", "uid-1", map[string]any{"monitoring": true})
	c.Spec.AllocationName = "tenant-acme-dev"
	e := newEnv(t, c, &internalv1alpha1.TenantAllocation{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme", Labels: map[string]string{fixtureLabel: "true"}},
		Spec:   internalv1alpha1.TenantAllocationSpec{Parent: "tenant-root", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-root", Name: "acme"}},
		Status: internalv1alpha1.TenantAllocationStatus{Context: &internalv1alpha1.TenantContext{Host: "acme.example.org"}}})
	if err := e.c.Delete(e.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme"}}); err != nil {
		t.Fatal(err)
	}
	if res := e.reconcile("tenant-acme", "dev"); res.RequeueAfter == 0 {
		t.Fatal("want a requeue while the parent namespace does not exist")
	}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace created under a missing parent: %v", err)
	}
}

func TestAllocationCollection(t *testing.T) {
	bound := claim("tenant-acme", "dev", "uid-1", nil)
	bound.Spec.AllocationName = "tenant-acme-dev"
	pending := claim("tenant-acme", "new", "uid-2", nil)
	alloc := func(name, claimName string, uid types.UID) *internalv1alpha1.TenantAllocation {
		return &internalv1alpha1.TenantAllocation{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("a-" + name)},
			Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-acme", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-acme", Name: claimName, UID: uid}},
		}
	}
	e := newEnv(t, bound, pending,
		alloc("tenant-acme-dev", "dev", "uid-1"),     // bound: kept
		alloc("tenant-acme-aaaaa", "dev", "uid-1"),   // claim bound elsewhere: collected
		alloc("tenant-acme-bbbbb", "new", "uid-2"),   // claim not bound yet: kept
		alloc("tenant-acme-ccccc", "gone", "uid-3"),  // claim missing: collected
		alloc("tenant-acme-ddddd", "new", "uid-old"), // claim recreated: collected
	)
	for _, n := range []string{"tenant-acme-dev", "tenant-acme-aaaaa", "tenant-acme-bbbbb", "tenant-acme-ccccc", "tenant-acme-ddddd"} {
		e.collect(n)
	}
	left := map[string]bool{}
	for _, a := range e.allocations() {
		left[a.Name] = true
	}
	if len(left) != 2 || !left["tenant-acme-dev"] || !left["tenant-acme-bbbbb"] {
		t.Fatalf("left %v", left)
	}
}
