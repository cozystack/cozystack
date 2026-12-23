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
	"fmt"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/config"
)

func tenantApp(name, namespace, spec string) *appsv1alpha1.Application {
	return &appsv1alpha1.Application{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsv1alpha1.SchemeGroupVersion.String(), Kind: "Tenant"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       &apiextv1.JSON{Raw: []byte(spec)},
	}
}

func boundClaim(name, namespace, allocation string) *internalv1alpha1.TenantClaim {
	return &internalv1alpha1.TenantClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID("uid-" + name)},
		Spec: internalv1alpha1.TenantClaimSpec{
			AllocationName: allocation,
			Values:         &apiextv1.JSON{Raw: []byte(`{"monitoring":true,"modules":{"monitoring":{"metricsStorages":[]}}}`)},
		},
		Status: internalv1alpha1.TenantClaimStatus{
			Phase:     internalv1alpha1.TenantClaimBound,
			Namespace: allocation,
			Conditions: []metav1.Condition{
				{Type: "Ready", Status: metav1.ConditionTrue, Reason: "InstallSucceeded", LastTransitionTime: metav1.Now()},
			},
		},
	}
}

// A create stores the Tenant as a TenantClaim, dashed name included, and
// returns without a release: the namespace comes later from the controller.
func TestTenantCreateStoresOnlyAClaim(t *testing.T) {
	r := newTenantREST(t)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	obj, err := r.Create(ctx, tenantApp("dev-team-2", "tenant-acme", `{"monitoring":true,"modules":{"monitoring":{"logsStorages":[]}}}`), nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	app := obj.(*appsv1alpha1.Application)
	if app.Status.Namespace != "" {
		t.Errorf("a fresh tenant has no namespace yet, got %q", app.Status.Namespace)
	}
	claim := &internalv1alpha1.TenantClaim{}
	if err := r.c.Get(ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "dev-team-2"}, claim); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.Spec.AllocationName != "" {
		t.Errorf("the API must not pick the namespace, got %q", claim.Spec.AllocationName)
	}
	if !strings.Contains(string(claim.Spec.Values.Raw), `"logsStorages"`) {
		t.Errorf("modules settings must be stored on the claim in the same write, got %s", claim.Spec.Values.Raw)
	}
	hrs := &helmv2.HelmReleaseList{}
	if err := r.c.List(ctx, hrs); err != nil {
		t.Fatal(err)
	}
	if len(hrs.Items) != 0 {
		t.Errorf("the API rendered %d releases, want none", len(hrs.Items))
	}
}

func TestTenantCreateRefusesAParentTooDeepToNest(t *testing.T) {
	parent := "tenant-" + strings.Repeat("a", 52)
	r := newTenantREST(t)
	ctx := request.WithNamespace(context.Background(), parent)
	_, err := r.Create(ctx, tenantApp("x", parent, `{}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("want Invalid, got %v", err)
	}
}

// Get and List project claims onto Tenants with the bound namespace.
func TestTenantReadsProjectClaims(t *testing.T) {
	r := newTenantREST(t, boundClaim("dev-team-2", "tenant-acme", "tenant-acme-x9p2m"), boundClaim("dev", "tenant-acme", "tenant-acme-dev"))
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	obj, err := r.Get(ctx, "dev-team-2", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	app := obj.(*appsv1alpha1.Application)
	if app.Status.Namespace != "tenant-acme-x9p2m" {
		t.Errorf("namespace = %q", app.Status.Namespace)
	}
	if app.UID != "uid-dev-team-2" {
		t.Errorf("the Tenant must carry the claim's identity, got UID %q", app.UID)
	}
	list, err := r.List(ctx, &metainternalversion.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", "dev")})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	items := list.(*appsv1alpha1.ApplicationList).Items
	if len(items) != 1 || items[0].Name != "dev" || items[0].Status.Namespace != "tenant-acme-dev" {
		t.Errorf("list = %+v", items)
	}
	if _, err := r.Get(ctx, "missing", &metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("missing tenant: want NotFound, got %v", err)
	}
}

// What holds a teardown, and a module that cannot run, are visible on the
// Tenant, not only on the internal claim.
func TestTenantShowsTeardownAndModuleConditions(t *testing.T) {
	c := boundClaim("dev", "tenant-acme", "tenant-acme-dev")
	c.Status.Conditions = append(c.Status.Conditions,
		metav1.Condition{Type: "Deleting", Status: metav1.ConditionTrue, Reason: "DeletingModules", Message: "held", LastTransitionTime: metav1.Now()},
		metav1.Condition{Type: "ModulesReady", Status: metav1.ConditionFalse, Reason: "ModulesUnavailable", LastTransitionTime: metav1.Now()},
		metav1.Condition{Type: "Internal", Status: metav1.ConditionTrue, Reason: "X", LastTransitionTime: metav1.Now()},
	)
	r := newTenantREST(t, c)
	obj, err := r.Get(request.WithNamespace(context.Background(), "tenant-acme"), "dev", &metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	conds := obj.(*appsv1alpha1.Application).Status.Conditions
	if meta.FindStatusCondition(conds, "Deleting") == nil || meta.FindStatusCondition(conds, "ModulesReady") == nil {
		t.Errorf("conditions %+v", conds)
	}
	if meta.FindStatusCondition(conds, "Internal") != nil {
		t.Errorf("an unlisted condition leaked: %+v", conds)
	}
}

// An update rewrites the values and keeps the binding.
func TestTenantUpdateKeepsTheBinding(t *testing.T) {
	r := newTenantREST(t, boundClaim("dev-team-2", "tenant-acme", "tenant-acme-x9p2m"))
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	updated := tenantApp("dev-team-2", "tenant-acme", `{"monitoring":true,"modules":{"monitoring":{"metricsStorages":[{"name":"shortterm"}]}}}`)
	if _, _, err := r.Update(ctx, "dev-team-2", rest.DefaultUpdatedObjectInfo(updated), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update: %v", err)
	}
	claim := &internalv1alpha1.TenantClaim{}
	if err := r.c.Get(ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "dev-team-2"}, claim); err != nil {
		t.Fatal(err)
	}
	if claim.Spec.AllocationName != "tenant-acme-x9p2m" {
		t.Errorf("binding lost: %q", claim.Spec.AllocationName)
	}
	if !strings.Contains(string(claim.Spec.Values.Raw), "shortterm") {
		t.Errorf("values not written: %s", claim.Spec.Values.Raw)
	}
}

func TestTenantDeleteRemovesTheClaim(t *testing.T) {
	r := newTenantREST(t, boundClaim("dev-team-2", "tenant-acme", "tenant-acme-x9p2m"))
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	if _, _, err := r.Delete(ctx, "dev-team-2", nil, &metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	err := r.c.Get(ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "dev-team-2"}, &internalv1alpha1.TenantClaim{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("claim still there: %v", err)
	}
}

func TestTenantWatchStreamsClaims(t *testing.T) {
	r := newTenantREST(t)
	ctx, cancel := context.WithTimeout(request.WithNamespace(context.Background(), "tenant-acme"), 5*time.Second)
	defer cancel()
	w, err := r.Watch(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	defer w.Stop()
	if err := r.c.Create(ctx, boundClaim("dev-team-2", "tenant-acme", "tenant-acme-x9p2m")); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-w.ResultChan():
		app, ok := ev.Object.(*appsv1alpha1.Application)
		if ev.Type != watch.Added || !ok || app.Name != "dev-team-2" || app.Status.Namespace != "tenant-acme-x9p2m" {
			t.Errorf("event = %s %#v", ev.Type, ev.Object)
		}
	case <-ctx.Done():
		t.Fatal("no event")
	}
}

func monitoringREST(t *testing.T, objects ...client.Object) *REST {
	t.Helper()
	base := newTenantREST(t, objects...)
	r := NewREST(base.c, base.w, nil, &config.Resource{Application: config.ApplicationConfig{Kind: "Monitoring", Plural: "monitorings", Singular: "monitoring"}, Release: config.ReleaseConfig{Prefix: ""}})
	r.gvk = schema.GroupVersionKind{Group: appsv1alpha1.GroupName, Version: "v1alpha1", Kind: "Monitoring"}
	return r
}

// A Monitoring is a tenant module: writing it directly is refused with a
// pointer to the Tenant that holds its settings.
func TestModuleWritesAreRefused(t *testing.T) {
	allocation := &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme"},
		Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-root", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-root", Name: "acme"}},
	}
	r := monitoringREST(t, allocation)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	app := &appsv1alpha1.Application{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsv1alpha1.SchemeGroupVersion.String(), Kind: "Monitoring"},
		ObjectMeta: metav1.ObjectMeta{Name: "monitoring", Namespace: "tenant-acme"},
		Spec:       &apiextv1.JSON{Raw: []byte(`{}`)},
	}
	checks := map[string]error{}
	_, checks["create"] = r.Create(ctx, app, nil, &metav1.CreateOptions{})
	_, _, checks["update"] = r.Update(ctx, "monitoring", rest.DefaultUpdatedObjectInfo(app), nil, nil, false, &metav1.UpdateOptions{})
	_, _, checks["delete"] = r.Delete(ctx, "monitoring", nil, &metav1.DeleteOptions{})
	for verb, err := range checks {
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: want Forbidden, got %v", verb, err)
			continue
		}
		for _, want := range []string{`Tenant "acme" in namespace "tenant-root"`, "spec.modules.monitoring"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: message %q lacks %q", verb, err.Error(), want)
			}
		}
	}
}

func TestTenantNamespaceResolution(t *testing.T) {
	legacy := tenantHelmRelease(t, "old", "tenant-acme", nil)
	labelled := tenantHelmRelease(t, "dev-team-2", "tenant-acme", nil)
	labelled.Labels[internalv1alpha1.TenantNamespaceLabel] = "tenant-acme-x9p2m"
	allocation := &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-x9p2m"},
		Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-acme", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-acme", Name: "dev-team-2"}},
	}
	r := newTenantREST(t, legacy, labelled, allocation, boundClaim("dev-team-2", "tenant-acme", "tenant-acme-x9p2m"))
	ctx := context.Background()

	if got := tenantNamespaceOfRelease(labelled); got != "tenant-acme-x9p2m" {
		t.Errorf("labelled release: %q", got)
	}
	if got := tenantNamespaceOfRelease(legacy); got != "tenant-acme-old" {
		t.Errorf("legacy release: %q", got)
	}
	for name, want := range map[string]string{
		"dev-team-2": "tenant-acme-x9p2m",
		"old":        "tenant-acme-old",
		"new":        "tenant-acme-" + pendingNamespaceSuffix,
	} {
		if got := r.childTenantNamespace(ctx, "tenant-acme", name); got != want {
			t.Errorf("child %s: %q, want %q", name, got, want)
		}
	}
	if got := r.childTenantNamespace(ctx, "tenant-root", "fresh"); got != "tenant-"+pendingNamespaceSuffix {
		t.Errorf("child of root: %q", got)
	}
	key, err := tenantReleaseKeyFor(ctx, r.c, "tenant-acme-x9p2m")
	if err != nil || key != (client.ObjectKey{Namespace: "tenant-acme", Name: "tenant-dev-team-2"}) {
		t.Errorf("allocated namespace: %v %v", key, err)
	}
	key, err = tenantReleaseKeyFor(ctx, r.c, "tenant-acme-old")
	if err != nil || key != (client.ObjectKey{Namespace: "tenant-acme", Name: "tenant-old"}) {
		t.Errorf("legacy namespace: %v %v", key, err)
	}
}

const testMonitoringSchema = `{"type":"object","properties":{
  "metricsStorages":{"type":"array","items":{"type":"object","required":["name","deduplicationInterval"],"properties":{
    "name":{"type":"string"},
    "storage":{"type":"string","default":"10Gi"},
    "deduplicationInterval":{"type":"string","default":"15s"}}}},
  "host":{"type":"string","default":""}}}`

// A Tenant's module settings are defaulted and validated with the module's
// own schema at the write, as a write to the module application was: the
// release is rendered from them verbatim.
func TestTenantModuleSettingsAreDefaultedAndValidated(t *testing.T) {
	r := newTenantREST(t)
	r.SetTenantModules(map[string]TenantModuleSource{"Monitoring": {Plural: "monitorings", OpenAPISchema: testMonitoringSchema}})
	ctx := request.WithNamespace(context.Background(), "tenant-acme")

	if _, err := r.Create(ctx, tenantApp("ok", "tenant-acme", `{"monitoring":true,"modules":{"monitoring":{"metricsStorages":[{"name":"shortterm","storage":"13Gi"}]}}}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	claim := &internalv1alpha1.TenantClaim{}
	if err := r.c.Get(ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "ok"}, claim); err != nil {
		t.Fatal(err)
	}
	got := string(claim.Spec.Values.Raw)
	for _, want := range []string{`"deduplicationInterval":"15s"`, `"storage":"13Gi"`, `"host":""`} {
		if !strings.Contains(got, want) {
			t.Errorf("stored values %s lack %s", got, want)
		}
	}

	_, err := r.Create(ctx, tenantApp("bad", "tenant-acme", `{"modules":{"monitoring":{"metricsStorages":[{"name":1}]}}}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.modules.monitoring.metricsStorages[0].name") {
		t.Fatalf("want Invalid naming the field, got %v", err)
	}
	_, err = r.Create(ctx, tenantApp("notobj", "tenant-acme", `{"modules":{"monitoring":true}}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsInvalid(err) {
		t.Fatalf("want Invalid for a non-object module, got %v", err)
	}
}

// Module settings cannot set platform keys: they are refused on create and on
// update as an application refuses them, also for a module no schema is known
// for. Such a key deeper down is a plain setting.
func TestTenantModuleSettingsRefuseReservedKeys(t *testing.T) {
	r := newTenantREST(t)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	if _, err := r.Create(ctx, tenantApp("dev", "tenant-acme", `{"ingress":true}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, schemas := range []map[string]TenantModuleSource{nil, {"Monitoring": {Plural: "monitorings", OpenAPISchema: testMonitoringSchema}}} {
		r.SetTenantModules(schemas)
		for _, path := range []string{"monitoring._namespace", "monitoring._cluster", "ingress._cluster"} {
			module, key, _ := strings.Cut(path, ".")
			spec := fmt.Sprintf(`{"modules":{%q:{%q:{"host":"other.example.org"}}}}`, module, key)
			_, err := r.Create(ctx, tenantApp("bad", "tenant-acme", spec), nil, &metav1.CreateOptions{})
			if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "modules."+path) {
				t.Errorf("create with %s: want BadRequest naming the key, got %v", path, err)
			}
			_, _, err = r.Update(ctx, "dev", rest.DefaultUpdatedObjectInfo(tenantApp("dev", "tenant-acme", spec)), nil, nil, false, &metav1.UpdateOptions{})
			if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "modules."+path) {
				t.Errorf("update with %s: want BadRequest naming the key, got %v", path, err)
			}
		}
	}
	if _, err := r.Create(ctx, tenantApp("nested", "tenant-acme", `{"modules":{"ingress":{"labels":{"_team":"a"}}}}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Errorf("a nested key: %v", err)
	}
}

// Every module kind is refused the same way, Info with a pointer that fits a
// module every tenant has.
func TestEveryModuleKindIsRefused(t *testing.T) {
	for _, kind := range []string{"Etcd", "Ingress", "Info", "SeaweedFS", "Gateway", "ComputePlane"} {
		base := newTenantREST(t)
		r := NewREST(base.c, base.w, nil, &config.Resource{Application: config.ApplicationConfig{Kind: kind, Plural: strings.ToLower(kind) + "s", Singular: strings.ToLower(kind)}})
		r.gvk = schema.GroupVersionKind{Group: appsv1alpha1.GroupName, Version: "v1alpha1", Kind: kind}
		ctx := request.WithNamespace(context.Background(), "tenant-acme")
		_, _, err := r.Delete(ctx, strings.ToLower(kind), nil, &metav1.DeleteOptions{})
		if !apierrors.IsForbidden(err) {
			t.Errorf("%s: want Forbidden, got %v", kind, err)
			continue
		}
		want := "turns it on"
		if kind == "Info" {
			want = "every tenant has one"
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: message %q lacks %q", kind, err.Error(), want)
		}
	}
}

// A tlsOptions key the gateway listeners cannot carry is refused at the
// write; the tenant chart refused it at render before.
func TestTenantTLSOptionKeysAreValidated(t *testing.T) {
	r := newTenantREST(t)
	ctx := request.WithNamespace(context.Background(), "tenant-acme")
	_, err := r.Create(ctx, tenantApp("bad", "tenant-acme", `{"gateway":true,"tlsOptions":{"not a key":"x"}}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.tlsOptions[not a key]") {
		t.Fatalf("want Invalid naming the key, got %v", err)
	}
	if _, err := r.Create(ctx, tenantApp("ok", "tenant-acme", `{"gateway":true,"tlsOptions":{"gateway.cozystack.io/min-version":"1.3"}}`), nil, &metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
}
