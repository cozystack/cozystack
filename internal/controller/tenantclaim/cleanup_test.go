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
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func deletingModuleRelease(finalizers ...string) *helmv2.HelmRelease {
	now := metav1.Now()
	return &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant-acme-x2", Name: "monitoring", DeletionTimestamp: &now, Finalizers: finalizers,
		Labels: map[string]string{ModuleOwnerLabel: "tenant-acme-x2", appKindLabel: "Monitoring"},
	}}
}

func cleanupObjects(hr *helmv2.HelmRelease) []client.Object {
	pvc := func(name, app string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-x2", Name: name, Labels: map[string]string{appNameLabel: app}}}
	}
	secret := func(name string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-x2", Name: name}}
	}
	return []client.Object{
		hr,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-x2"}},
		pvc("vmstorage-db-vmstorage-shortterm-0", "monitoring-system"),
		pvc("data-postgres-1", "postgres"),
		secret("alerta-tls"), secret("grafana-ingress-tls"), secret("cozystack-values"),
	}
}

func runCleanup(t *testing.T, hr *helmv2.HelmRelease) client.Client {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(cleanupObjects(hr)...).Build()
	r := &CleanupReconciler{Client: c, APIReader: c}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hr)}); err != nil {
		t.Fatal(err)
	}
	return c
}

func exists(t *testing.T, c client.Client, obj client.Object, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "tenant-acme-x2", Name: name}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// Until helm-controller has uninstalled the release, nothing is cleaned up.
func TestCleanupWaitsForTheUninstall(t *testing.T) {
	c := runCleanup(t, deletingModuleRelease(CleanupFinalizer, "finalizers.fluxcd.io"))
	if !exists(t, c, &corev1.PersistentVolumeClaim{}, "vmstorage-db-vmstorage-shortterm-0") {
		t.Fatal("storage deleted while the release is still being uninstalled")
	}
	if !exists(t, c, &helmv2.HelmRelease{}, "monitoring") {
		t.Fatal("release let go before the uninstall")
	}
}

// While a child release of the module is still being uninstalled, what it
// owns would recreate the TLS secrets, so the cleanup waits for it.
func TestCleanupWaitsForTheChildReleases(t *testing.T) {
	hr := deletingModuleRelease(CleanupFinalizer)
	child := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-x2", Name: "monitoring-system"}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(append(cleanupObjects(hr), child)...).Build()
	r := &CleanupReconciler{Client: c, APIReader: c}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(hr)})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter == 0 || !exists(t, c, &corev1.Secret{}, "grafana-ingress-tls") || !exists(t, c, &helmv2.HelmRelease{}, "monitoring") {
		t.Fatal("cleaned up while the system release was still there")
	}
}

// After the uninstall the module's storage and TLS secrets go, nothing else
// does, and the release is let go.
func TestCleanupDeletesWhatTheModuleLeft(t *testing.T) {
	c := runCleanup(t, deletingModuleRelease(CleanupFinalizer))
	if exists(t, c, &corev1.PersistentVolumeClaim{}, "vmstorage-db-vmstorage-shortterm-0") {
		t.Error("the module storage is left")
	}
	for _, name := range []string{"alerta-tls", "grafana-ingress-tls"} {
		if exists(t, c, &corev1.Secret{}, name) {
			t.Errorf("secret %s is left", name)
		}
	}
	if !exists(t, c, &corev1.PersistentVolumeClaim{}, "data-postgres-1") || !exists(t, c, &corev1.Secret{}, "cozystack-values") {
		t.Error("cleanup deleted what is not the module's")
	}
	if exists(t, c, &helmv2.HelmRelease{}, "monitoring") {
		t.Error("the release is still held")
	}
}

// A module release gets the finalizer, so the cleanup cannot be skipped.
func TestModuleReleaseCarriesTheCleanupFinalizer(t *testing.T) {
	hr := &helmv2.HelmRelease{}
	applyModuleRelease(hr, ModuleKinds()["Monitoring"], "tenant-acme-x2", nil)
	if len(hr.Finalizers) != 1 || hr.Finalizers[0] != CleanupFinalizer {
		t.Fatalf("finalizers %v", hr.Finalizers)
	}
}
