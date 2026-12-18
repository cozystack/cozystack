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
	"errors"
	"testing"

	packages "github.com/cozystack/cozystack/api/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	watcherv1 "github.com/fluxcd/source-watcher/api/v2/v1beta1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

func newReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	return newReconcilerWith(t, interceptor.Funcs{}, objs...)
}

func newReconcilerWith(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{packages.AddToScheme, sourcev1.AddToScheme, watcherv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := cozyv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("cozystack scheme: %v", err)
	}
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatalf("helmv2 scheme: %v", err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &Reconciler{Client: c, Reader: c}, c
}

func class(name string, finalizers ...string) *cozyv1alpha1.WorkerClass {
	return &cozyv1alpha1.WorkerClass{
		ObjectMeta: metav1.ObjectMeta{Name: name, Finalizers: finalizers},
		Spec:       cozyv1alpha1.WorkerClassSpec{Bootstrap: cozyv1alpha1.BootstrapTalos},
	}
}

func terminating(c *cozyv1alpha1.WorkerClass) *cozyv1alpha1.WorkerClass {
	now := metav1.Now()
	c.DeletionTimestamp = &now
	return c
}

func pool(namespace, name, className string) *helmv2.HelmRelease {
	values := map[string]any{"cluster": "k"}
	if className != "" {
		values["workerClassName"] = className
	}
	raw, _ := json.Marshal(values)
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{appsv1alpha1.ApplicationKindLabel: "KubernetesNodes"},
		},
		Spec: helmv2.HelmReleaseSpec{Values: &apiextensionsv1.JSON{Raw: raw}, ChartRef: &helmv2.CrossNamespaceSourceReference{Kind: "ExternalArtifact", Namespace: "cozy-system", Name: "cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes"}},
	}
}

func reconcileClass(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
}

func finalizers(t *testing.T, c client.Client, name string) []string {
	t.Helper()
	got := &cozyv1alpha1.WorkerClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, got); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return got.Finalizers
}

func TestAddsTheFinalizerToAHosterClass(t *testing.T) {
	r, c := newReconciler(t, class("acme-kairos"))
	reconcileClass(t, r, "acme-kairos")
	if got := finalizers(t, c, "acme-kairos"); len(got) != 1 || got[0] != Finalizer {
		t.Fatalf("finalizers = %v, want [%s]", got, Finalizer)
	}
}

func TestHoldsAReferencedClassInDeletion(t *testing.T) {
	r, c := newReconciler(t,
		terminating(class("acme-kairos", Finalizer)),
		pool("tenant-a", "kubernetes-nodes-k-md0", "acme-kairos"),
	)
	reconcileClass(t, r, "acme-kairos")
	if got := finalizers(t, c, "acme-kairos"); len(got) != 1 {
		t.Fatalf("finalizers = %v, want the class held", got)
	}
}

func TestReferenceStoreGetErrorIsReturned(t *testing.T) {
	getErr := errors.New("class get failed")
	r, _ := newReconcilerWith(t, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return getErr
	}})
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Name: "acme"}})
	if !errors.Is(err, getErr) {
		t.Fatalf("get error=%v", err)
	}
}

func TestRecreatedClassIsReadByUIDNotFromStaleCache(t *testing.T) {
	fresh := class("acme-kairos")
	fresh.UID = "new-class-uid"
	r, c := newReconciler(t, fresh)
	stale := terminating(class("acme-kairos", Finalizer))
	stale.UID = "deleted-class-uid"
	r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
		*obj.(*cozyv1alpha1.WorkerClass) = *stale.DeepCopy()
		return nil
	}})
	reconcileClass(t, r, "acme-kairos")
	got := &cozyv1alpha1.WorkerClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "acme-kairos"}, got); err != nil {
		t.Fatal(err)
	}
	if got.UID != "new-class-uid" || len(got.Finalizers) != 1 {
		t.Fatalf("recreated class changed incorrectly: %#v", got.ObjectMeta)
	}
}

const applicationPoolArtifact = "cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes"
