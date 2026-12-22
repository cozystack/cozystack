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

package tenant

import (
	"context"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/registry/rest"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
)

// fakeApps keeps apps Tenants in a map, standing in for the claim-backed
// apps storage the core one delegates to.
type fakeApps struct {
	items map[string]*appsv1alpha1.Application
}

func (f *fakeApps) New() runtime.Object { return &appsv1alpha1.Application{} }
func (f *fakeApps) Destroy()            {}
func (f *fakeApps) NewList() runtime.Object {
	return &appsv1alpha1.ApplicationList{}
}

func (f *fakeApps) Get(_ context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	app, ok := f.items[name]
	if !ok {
		return nil, apierrors.NewNotFound(appsv1alpha1.Resource("tenants"), name)
	}
	return app.DeepCopy(), nil
}

func (f *fakeApps) List(context.Context, *metainternalversion.ListOptions) (runtime.Object, error) {
	list := &appsv1alpha1.ApplicationList{}
	for _, app := range f.items {
		list.Items = append(list.Items, *app.DeepCopy())
	}
	return list, nil
}

func (f *fakeApps) Create(ctx context.Context, obj runtime.Object, validate rest.ValidateObjectFunc, _ *metav1.CreateOptions) (runtime.Object, error) {
	app, ok := obj.(*appsv1alpha1.Application)
	if !ok {
		return nil, apierrors.NewBadRequest("not an Application")
	}
	if app.Name == "bad" {
		return nil, apierrors.NewInvalid(appsv1alpha1.SchemeGroupVersion.WithKind("Tenant").GroupKind(), app.Name, field.ErrorList{field.Invalid(field.NewPath("metadata", "name"), app.Name, "no")})
	}
	if validate != nil {
		if err := validate(ctx, app); err != nil {
			return nil, err
		}
	}
	app.Status.Namespace = "tenant-" + app.Name
	f.items[app.Name] = app.DeepCopy()
	return app, nil
}

func (f *fakeApps) Update(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, _ rest.ValidateObjectFunc, validate rest.ValidateObjectUpdateFunc, _ bool, _ *metav1.UpdateOptions) (runtime.Object, bool, error) {
	old := f.items[name]
	obj, err := objInfo.UpdatedObject(ctx, old.DeepCopy())
	if err != nil {
		return nil, false, err
	}
	app, ok := obj.(*appsv1alpha1.Application)
	if !ok {
		return nil, false, apierrors.NewBadRequest("the update did not come back as an Application")
	}
	if validate != nil {
		if err := validate(ctx, app, old); err != nil {
			return nil, false, err
		}
	}
	f.items[name] = app.DeepCopy()
	return app, false, nil
}

func (f *fakeApps) Delete(_ context.Context, name string, _ rest.ValidateObjectFunc, _ *metav1.DeleteOptions) (runtime.Object, bool, error) {
	app := f.items[name]
	delete(f.items, name)
	return app, true, nil
}

func (f *fakeApps) Watch(context.Context, *metainternalversion.ListOptions) (watch.Interface, error) {
	w := watch.NewFake()
	go func() {
		w.Add(&appsv1alpha1.Application{ObjectMeta: metav1.ObjectMeta{Name: "dev"}})
		w.Stop()
	}()
	return w, nil
}

func (f *fakeApps) ConvertToTable(_ context.Context, obj runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	return &metav1.Table{Rows: []metav1.TableRow{{Object: runtime.RawExtension{Object: obj}}}}, nil
}

func spec(raw string) *apiextensionsv1.JSON { return &apiextensionsv1.JSON{Raw: []byte(raw)} }

func TestCoreTenantIsTheAppsTenant(t *testing.T) {
	ctx := context.Background()
	apps := &fakeApps{items: map[string]*appsv1alpha1.Application{}}
	core := NewREST(apps)

	var admitted runtime.Object
	created, err := core.Create(ctx, &corev1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "dev", Namespace: "tenant-root"},
		Spec:       spec(`{"modules":{"monitoring":{}}}`),
	}, func(_ context.Context, obj runtime.Object) error { admitted = obj; return nil }, &metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := admitted.(*corev1alpha1.Tenant); !ok {
		t.Errorf("admission saw %T, want the core Tenant the client sent", admitted)
	}
	tenant := created.(*corev1alpha1.Tenant)
	if tenant.Status.Namespace != "tenant-dev" || tenant.Kind != "Tenant" || tenant.APIVersion != "core.cozystack.io/v1alpha1" {
		t.Errorf("created = %+v", tenant)
	}
	if got := string(apps.items["dev"].Spec.Raw); got != `{"modules":{"monitoring":{}}}` {
		t.Errorf("the apps view holds spec %s", got)
	}

	// Written through apps, read through core.
	apps.items["qa"] = &appsv1alpha1.Application{ObjectMeta: metav1.ObjectMeta{Name: "qa"}, Spec: spec(`{"etcd":true}`)}
	got, err := core.Get(ctx, "qa", &metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.(*corev1alpha1.Tenant).Spec.Raw) != `{"etcd":true}` {
		t.Errorf("core reads %s", got.(*corev1alpha1.Tenant).Spec.Raw)
	}

	// An update through core: the caller's transform sees a core Tenant.
	_, _, err = core.Update(ctx, "qa", rest.DefaultUpdatedObjectInfo(nil, func(_ context.Context, newObj, oldObj runtime.Object) (runtime.Object, error) {
		t := oldObj.(*corev1alpha1.Tenant).DeepCopy()
		t.Spec = spec(`{"etcd":false}`)
		return t, nil
	}), nil, func(_ context.Context, obj, old runtime.Object) error {
		if _, ok := obj.(*corev1alpha1.Tenant); !ok {
			t.Errorf("update admission saw %T", obj)
		}
		return nil
	}, false, &metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(apps.items["qa"].Spec.Raw) != `{"etcd":false}` {
		t.Errorf("apps reads %s after a core update", apps.items["qa"].Spec.Raw)
	}

	list, err := core.List(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(list.(*corev1alpha1.TenantList).Items); n != 2 {
		t.Errorf("core lists %d tenants, want 2", n)
	}

	w, err := core.Watch(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ev := <-w.ResultChan()
	if _, ok := ev.Object.(*corev1alpha1.Tenant); !ok {
		t.Errorf("watch sent %T", ev.Object)
	}

	table, err := core.ConvertToTable(ctx, got, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := table.Rows[0].Object.Object.(*corev1alpha1.Tenant); !ok {
		t.Errorf("table row holds %T", table.Rows[0].Object.Object)
	}

	if _, _, err := core.Delete(ctx, "qa", nil, &metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := apps.items["qa"]; ok {
		t.Errorf("a core delete left the apps Tenant")
	}
}

func TestCoreTenantErrorsNameTheCoreGroup(t *testing.T) {
	core := NewREST(&fakeApps{items: map[string]*appsv1alpha1.Application{}})
	_, err := core.Create(context.Background(), &corev1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "bad"}}, nil, &metav1.CreateOptions{})
	status, ok := err.(apierrors.APIStatus)
	if !ok {
		t.Fatalf("err = %v", err)
	}
	if g := status.Status().Details.Group; g != "core.cozystack.io" {
		t.Errorf("group = %q", g)
	}
	if msg := status.Status().Message; msg != `Tenant.core.cozystack.io "bad" is invalid: metadata.name: Invalid value: "bad": no` {
		t.Errorf("message = %q", msg)
	}
	if _, err := core.Get(context.Background(), "nope", &metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("get of a missing tenant: %v", err)
	}
}
