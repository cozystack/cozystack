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

// Package tenant serves tenants.core.cozystack.io. A Tenant is stored as a
// TenantClaim, and tenants.apps.cozystack.io already projects the claim; this
// storage serves the same projection under the core group by converting to
// and from the apps Tenant and delegating every verb to its storage. The two
// share one code path: validation, module defaults, the claim write, the
// status, so a write through either reads back the same through both.
package tenant

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/registry/rest"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
)

const (
	kind         = "Tenant"
	singularName = "tenant"
)

// Backend is the apps Tenant storage the core one delegates to.
type Backend interface {
	rest.Getter
	rest.Lister
	rest.Creater
	rest.Updater
	rest.GracefulDeleter
	rest.Watcher
	rest.TableConvertor
}

var (
	_ rest.Getter               = &REST{}
	_ rest.Lister               = &REST{}
	_ rest.Creater              = &REST{}
	_ rest.Updater              = &REST{}
	_ rest.GracefulDeleter      = &REST{}
	_ rest.Watcher              = &REST{}
	_ rest.TableConvertor       = &REST{}
	_ rest.Scoper               = &REST{}
	_ rest.SingularNameProvider = &REST{}
	_ rest.Patcher              = &REST{}
)

// REST serves tenants.core.cozystack.io over the apps Tenant storage.
type REST struct {
	apps Backend
}

// NewREST returns the core Tenant storage over the apps Tenant storage.
func NewREST(apps Backend) *REST {
	return &REST{apps: apps}
}

var (
	coreGVK = corev1alpha1.SchemeGroupVersion.WithKind(kind)
	appsGVK = appsv1alpha1.SchemeGroupVersion.WithKind(kind)
)

func (r *REST) New() runtime.Object     { return &corev1alpha1.Tenant{} }
func (r *REST) NewList() runtime.Object { return &corev1alpha1.TenantList{} }
func (r *REST) Destroy()                {}
func (r *REST) NamespaceScoped() bool   { return true }
func (r *REST) GetSingularName() string { return singularName }
func (r *REST) Kind() string            { return kind }

// GroupVersionKind is the kind served, whatever version the group is
// installed under.
func (r *REST) GroupVersionKind(schema.GroupVersion) schema.GroupVersionKind { return coreGVK }

func (r *REST) Get(ctx context.Context, name string, options *metav1.GetOptions) (runtime.Object, error) {
	obj, err := r.apps.Get(ctx, name, options)
	if err != nil {
		return nil, coreError(err)
	}
	return toCore(obj)
}

func (r *REST) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	obj, err := r.apps.List(ctx, options)
	if err != nil {
		return nil, coreError(err)
	}
	return toCore(obj)
}

func (r *REST) Create(ctx context.Context, obj runtime.Object, createValidation rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	app, err := toApps(obj)
	if err != nil {
		return nil, err
	}
	out, err := r.apps.Create(ctx, app, coreValidation(createValidation), options)
	if err != nil {
		return nil, coreError(err)
	}
	return toCore(out)
}

func (r *REST) Update(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, options *metav1.UpdateOptions) (runtime.Object, bool, error) {
	out, created, err := r.apps.Update(ctx, name, updatedInfo{objInfo}, coreValidation(createValidation), coreUpdateValidation(updateValidation), forceAllowCreate, options)
	if err != nil {
		return nil, false, coreError(err)
	}
	converted, err := toCore(out)
	return converted, created, err
}

func (r *REST) Delete(ctx context.Context, name string, deleteValidation rest.ValidateObjectFunc, options *metav1.DeleteOptions) (runtime.Object, bool, error) {
	out, immediate, err := r.apps.Delete(ctx, name, coreValidation(deleteValidation), options)
	if err != nil {
		return nil, false, coreError(err)
	}
	converted, err := toCore(out)
	return converted, immediate, err
}

func (r *REST) Watch(ctx context.Context, options *metainternalversion.ListOptions) (watch.Interface, error) {
	w, err := r.apps.Watch(ctx, options)
	if err != nil {
		return nil, coreError(err)
	}
	return watch.Filter(w, func(e watch.Event) (watch.Event, bool) {
		if converted, err := toCore(e.Object); err == nil {
			e.Object = converted
		}
		return e, true
	}), nil
}

// ConvertToTable renders the same columns as the apps Tenant, with the core
// objects in the rows.
func (r *REST) ConvertToTable(ctx context.Context, object runtime.Object, tableOptions runtime.Object) (*metav1.Table, error) {
	app, err := toApps(object)
	if err != nil {
		return nil, err
	}
	table, err := r.apps.ConvertToTable(ctx, app, tableOptions)
	if err != nil {
		return nil, err
	}
	for i := range table.Rows {
		if row := table.Rows[i].Object.Object; row != nil {
			if converted, err := toCore(row); err == nil {
				table.Rows[i].Object.Object = converted
			}
		}
	}
	return table, nil
}

// updatedInfo hands the apps storage the update a core client sent: it sees
// the current object as a core Tenant, and its result goes back as an apps
// one.
type updatedInfo struct {
	rest.UpdatedObjectInfo
}

func (u updatedInfo) UpdatedObject(ctx context.Context, oldObj runtime.Object) (runtime.Object, error) {
	old, err := toCore(oldObj)
	if err != nil {
		return nil, err
	}
	updated, err := u.UpdatedObjectInfo.UpdatedObject(ctx, old)
	if err != nil {
		return nil, err
	}
	return toApps(updated)
}

// coreValidation runs admission on the core object the request carried, not
// on the apps object the storage works with: policies and webhooks matching
// tenants.core.cozystack.io see their own kind.
func coreValidation(validate rest.ValidateObjectFunc) rest.ValidateObjectFunc {
	if validate == nil {
		return nil
	}
	return func(ctx context.Context, obj runtime.Object) error {
		converted, err := toCore(obj)
		if err != nil {
			return err
		}
		return validate(ctx, converted)
	}
}

func coreUpdateValidation(validate rest.ValidateObjectUpdateFunc) rest.ValidateObjectUpdateFunc {
	if validate == nil {
		return nil
	}
	return func(ctx context.Context, obj, old runtime.Object) error {
		converted, err := toCore(obj)
		if err != nil {
			return err
		}
		convertedOld, err := toCore(old)
		if err != nil {
			return err
		}
		return validate(ctx, converted, convertedOld)
	}
}

// coreError names the core group in an error the apps storage built for its
// own: "Tenant.core.cozystack.io "dev" is invalid", not the apps one.
func coreError(err error) error {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return err
	}
	s := status.Status()
	if s.Details == nil || s.Details.Group != appsGVK.Group {
		return err
	}
	s.Details.Group = coreGVK.Group
	s.Message = replaceGroup(s.Message)
	return &apierrors.StatusError{ErrStatus: s}
}

func replaceGroup(message string) string {
	return strings.ReplaceAll(message, kind+"."+appsGVK.Group, kind+"."+coreGVK.Group)
}

// toCore converts what the apps storage returns: a Tenant, a list of them,
// or anything else (a Status from a delete), which passes through.
func toCore(obj runtime.Object) (runtime.Object, error) {
	switch o := obj.(type) {
	case *appsv1alpha1.Application:
		return applicationToTenant(o), nil
	case *appsv1alpha1.ApplicationList:
		list := &corev1alpha1.TenantList{
			TypeMeta: metav1.TypeMeta{APIVersion: coreGVK.GroupVersion().String(), Kind: kind + "List"},
			ListMeta: o.ListMeta,
			Items:    make([]corev1alpha1.Tenant, 0, len(o.Items)),
		}
		for i := range o.Items {
			list.Items = append(list.Items, *applicationToTenant(&o.Items[i]))
		}
		return list, nil
	default:
		return obj, nil
	}
}

// toApps converts what a core client sent for the apps storage.
func toApps(obj runtime.Object) (runtime.Object, error) {
	switch o := obj.(type) {
	case *corev1alpha1.Tenant:
		return tenantToApplication(o), nil
	case *corev1alpha1.TenantList:
		list := &appsv1alpha1.ApplicationList{
			TypeMeta: metav1.TypeMeta{APIVersion: appsGVK.GroupVersion().String(), Kind: kind + "List"},
			ListMeta: o.ListMeta,
			Items:    make([]appsv1alpha1.Application, 0, len(o.Items)),
		}
		for i := range o.Items {
			list.Items = append(list.Items, *tenantToApplication(&o.Items[i]))
		}
		return list, nil
	case *appsv1alpha1.Application, *appsv1alpha1.ApplicationList:
		return obj, nil
	default:
		return nil, fmt.Errorf("expected a core.cozystack.io Tenant, got %T", obj)
	}
}

func applicationToTenant(app *appsv1alpha1.Application) *corev1alpha1.Tenant {
	app = app.DeepCopy()
	return &corev1alpha1.Tenant{
		TypeMeta:   metav1.TypeMeta{APIVersion: coreGVK.GroupVersion().String(), Kind: kind},
		ObjectMeta: app.ObjectMeta,
		Spec:       app.Spec,
		Status: corev1alpha1.TenantStatus{
			Namespace:  app.Status.Namespace,
			Version:    app.Status.Version,
			Conditions: app.Status.Conditions,
		},
	}
}

func tenantToApplication(t *corev1alpha1.Tenant) *appsv1alpha1.Application {
	t = t.DeepCopy()
	return &appsv1alpha1.Application{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsGVK.GroupVersion().String(), Kind: kind},
		ObjectMeta: t.ObjectMeta,
		Spec:       t.Spec,
		Status: appsv1alpha1.ApplicationStatus{
			Namespace:  t.Status.Namespace,
			Version:    t.Status.Version,
			Conditions: t.Status.Conditions,
		},
	}
}
