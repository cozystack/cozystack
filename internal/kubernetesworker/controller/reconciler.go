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

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

const Finalizer = "cozystack.io/workerclass-in-use"

type Reconciler struct {
	client.Client
	// Reader bypasses informer lag when checking platform class identity.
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
	ctrl.LoggerFrom(ctx).Info("WorkerClass deletion requires operator cleanup after pool writes have stopped and all in-flight writes have finished", "class", ngc.Name, "platformClass", ngc.Name == r.Platform)
	return ctrl.Result{}, nil
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Reader == nil {
		r.Reader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("workerclass-controller").
		For(&cozyv1alpha1.WorkerClass{}).
		Complete(r)
}
