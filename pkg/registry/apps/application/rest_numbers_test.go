package application

import (
	"context"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

func TestApplySpecDefaultsInput(t *testing.T) {
	r := defaultsRESTWithSchema(t, `{"type":"object","properties":{"replicas":{"type":"integer","default":2}}}`)
	for _, raw := range []string{`{`, `[]`, `{} {}`, `{} trailing`} {
		app := defaultsApp(raw)
		if err := r.applySpecDefaults(app); err == nil {
			t.Errorf("accepted invalid spec %q", raw)
		}
		if string(app.Spec.Raw) != raw {
			t.Errorf("invalid spec %q changed to %s", raw, app.Spec.Raw)
		}
	}
	for _, spec := range []*apiextv1.JSON{nil, {}, {Raw: []byte("null")}} {
		app := &appsv1alpha1.Application{Spec: spec}
		if err := r.applySpecDefaults(app); err != nil {
			t.Fatalf("spec %v: %v", spec, err)
		}
		assertSpec(t, app.Spec, `{"replicas":2}`)
	}
}

func TestFilterInternalKeysPreservesNumbers(t *testing.T) {
	values := defaultsApp(`{"_cluster":{},"n":9007199254740993,"nested":{"_user":[18446744073709551615]}}`).Spec
	assertSpec(t, filterInternalKeys(values), `{"n":9007199254740993,"nested":{"_user":[18446744073709551615]}}`)
}

func TestApplySpecDefaultsPreservesNumbers(t *testing.T) {
	r := defaultsRESTWithSchema(t, `{"type":"object","properties":{
		"n":{"type":"integer","default":1},
		"items":{"type":"array","items":{"type":"object","properties":{
			"replicas":{"type":"integer","default":2}
		}}}
	}}`)
	const numbers = `[-9007199254740993,9223372036854775807,-9223372036854775808,18446744073709551615,1.5,true,"42",null]`
	app := defaultsApp(`{"n":9007199254740993,"items":[{"values":` + numbers + `}]}`)
	if err := r.applySpecDefaults(app); err != nil {
		t.Fatal(err)
	}
	assertSpec(t, app.Spec, `{"n":9007199254740993,"items":[{"replicas":2,"values":`+numbers+`}]}`)
}

func TestApplicationSpecNumbers(t *testing.T) {
	const raw = `{"n":9007199254740993}`
	r := defaultsREST(t)
	app := defaultsApp(raw)
	ctx := request.WithNamespace(t.Context(), app.Namespace)
	check := func(stage string, spec *apiextv1.JSON) {
		t.Run(stage, func(t *testing.T) { assertSpec(t, spec, raw) })
	}
	stored := func() *helmv2.HelmRelease {
		t.Helper()
		hr := &helmv2.HelmRelease{}
		if err := r.c.Get(ctx, client.ObjectKey{Namespace: app.Namespace, Name: "widget-example"}, hr); err != nil {
			t.Fatal(err)
		}
		return hr
	}
	w, err := r.Watch(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	created, err := r.Create(ctx, app, nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertSpec(t, stored().Spec.Values, raw)
	check("Create", created.(*appsv1alpha1.Application).Spec)
	check("Watch", nextApplication(t, w).Spec)
	got, err := r.Get(ctx, app.Name, &metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("Get", got.(*appsv1alpha1.Application).Spec)
	list, err := r.List(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items := list.(*appsv1alpha1.ApplicationList).Items
	if len(items) != 1 {
		t.Fatalf("got %d applications, want 1", len(items))
	}
	check("List", items[0].Spec)

	// PATCH starts from the read result, so even a metadata change can persist a rounded spec.
	patch := rest.DefaultUpdatedObjectInfo(nil, func(_ context.Context, _, old runtime.Object) (runtime.Object, error) {
		old.(*appsv1alpha1.Application).Annotations = map[string]string{"note": "patched"}
		return old, nil
	})
	updated, _, err := r.Update(ctx, app.Name, patch, nil, nil, false, &metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("Update", updated.(*appsv1alpha1.Application).Spec)
	hr := stored()
	if hr.Annotations[AnnotationPrefix+"note"] != "patched" {
		t.Fatalf("annotation patch missing from HelmRelease: %v", hr.Annotations)
	}
	check("StoredAfterPatch", hr.Spec.Values)
}
