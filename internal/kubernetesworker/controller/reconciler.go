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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

const Finalizer = "cozystack.io/workerclass-in-use"

type Reconciler struct {
	client.Client
	// Reader bypasses informer lag when deciding whether a class can disappear.
	Reader client.Reader
	// Platform is the class the mutator hands out for the Talos alias. It is
	// recreated when deleted, and Fatal is called when it is found with
	// another spec, so the alias never leads to a class nobody generated.
	Platform     string
	PlatformSpec *cozyv1alpha1.WorkerClassSpec
	Fatal        func(error)
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ngc := &cozyv1alpha1.WorkerClass{}
	if err := r.Reader.Get(ctx, req.NamespacedName, ngc); err != nil {
		if apierrors.IsNotFound(err) && req.Name == r.Platform && r.Platform != "" {
			return ctrl.Result{}, client.IgnoreAlreadyExists(r.Create(ctx, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: r.Platform}, Spec: *r.PlatformSpec}))
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if req.Name == r.Platform && r.Platform != "" && !equality.Semantic.DeepEqual(ngc.Spec, *r.PlatformSpec) {
		err := foreignClass(r.Platform)
		r.Fatal(err)
		return ctrl.Result{}, err
	}
	if ngc.DeletionTimestamp.IsZero() {
		if controllerutil.AddFinalizer(ngc, Finalizer) {
			return ctrl.Result{}, r.Update(ctx, ngc)
		}
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(ngc, Finalizer) {
		return ctrl.Result{}, nil
	}
	inUse, err := r.referenced(ctx, ngc.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if inUse {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	controllerutil.RemoveFinalizer(ngc, Finalizer)
	if err := r.Update(ctx, ngc); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) referenced(ctx context.Context, name string) (bool, error) {
	// Pools share a few package sources; read each once per scan rather than
	// once per pool on every requeue of a terminating class.
	memo := *r
	memo.Reader = &memoReader{Reader: r.Reader, got: map[string]memoEntry{}}
	r = &memo
	pools := &helmv2.HelmReleaseList{}
	if err := r.Reader.List(ctx, pools); err != nil {
		return false, fmt.Errorf("listing KubernetesNodes releases: %w", err)
	}
	for i := range pools.Items {
		consumer, err := r.poolConsumer(ctx, &pools.Items[i])
		if err != nil {
			return false, fmt.Errorf("checking pool consumer %s/%s: %w", pools.Items[i].Namespace, pools.Items[i].Name, err)
		}
		if !consumer {
			continue
		}
		class, err := r.effectiveClass(ctx, &pools.Items[i])
		if err != nil {
			return false, fmt.Errorf("reading pool %s/%s: %w", pools.Items[i].Namespace, pools.Items[i].Name, err)
		}
		if class == name {
			return true, nil
		}
	}
	return false, nil
}

func className(hr *helmv2.HelmRelease) (string, error) {
	if hr.Spec.Values == nil {
		return "", nil
	}
	var values struct {
		WorkerClassName string `json:"workerClassName"`
	}
	if err := json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
		return "", fmt.Errorf("invalid HelmRelease values: %w", err)
	}
	return values.WorkerClassName, nil
}

// EnqueueRequestsFromMapFunc maps both sides of an update, so a pool moving
// off a class wakes the class it left as well as the one it joined.
var poolEvents = handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
	hr, ok := o.(*helmv2.HelmRelease)
	if !ok {
		return nil
	}
	name, err := className(hr)
	if err == nil && name != "" {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: name}}}
	}
	return nil
})

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Reader == nil {
		r.Reader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("workerclass-controller").
		For(&cozyv1alpha1.WorkerClass{}).
		Watches(&helmv2.HelmRelease{}, poolEvents).
		Complete(r)
}

type memoEntry struct {
	obj client.Object
	err error
}

type memoReader struct {
	client.Reader
	got map[string]memoEntry
}

func (m *memoReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	id := fmt.Sprintf("%T/%s", obj, key)
	if e, ok := m.got[id]; ok {
		if e.err == nil {
			reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(e.obj.DeepCopyObject()).Elem())
		}
		return e.err
	}
	err := m.Reader.Get(ctx, key, obj, opts...)
	e := memoEntry{err: err}
	if err == nil {
		e.obj = obj.DeepCopyObject().(client.Object)
	}
	m.got[id] = e
	return err
}
