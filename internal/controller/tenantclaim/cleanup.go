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
	"fmt"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// CleanupFinalizer holds a module release until its module has cleaned up
// what the uninstall leaves behind. It replaces the post-delete hook Jobs of
// the module charts: the cleanup runs here, with the controller's identity,
// instead of a kubectl pod per release with a Role of its own.
const CleanupFinalizer = "internal.cozystack.io/tenantmodule-cleanup"

// monitoringCleanup deletes what an uninstalled Monitoring release leaves
// in the tenant namespace: the volumes of its VM and VL stores, which their
// StatefulSets do not delete, and the TLS secrets cert-manager issued for
// its Grafana and Alerta ingresses.
func monitoringCleanup(ctx context.Context, reader client.Reader, c client.Writer, namespace string) error {
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, pvcs, client.InNamespace(namespace), client.MatchingLabels{appNameLabel: "monitoring-system"}); err != nil {
		return err
	}
	for i := range pvcs.Items {
		if err := c.Delete(ctx, &pvcs.Items[i], client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	for _, name := range []string{"alerta-tls", "grafana-ingress-tls"} {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
		if err := c.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// CleanupReconciler runs a module's cleanup once its release is uninstalled
// and lets the release go.
type CleanupReconciler struct {
	client.Client
	// APIReader lists what a cleanup deletes without a cache: a cleanup
	// runs rarely, and caching every PVC in the cluster for it does not pay.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=delete

// Reconcile waits until the release carries no finalizer but this one, that
// is until helm-controller has uninstalled it, then cleans up and removes the
// finalizer.
func (r *CleanupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	hr := &helmv2.HelmRelease{}
	if err := r.Get(ctx, req.NamespacedName, hr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if hr.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(hr, CleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	if len(hr.Finalizers) > 1 {
		// helm-controller is still uninstalling; its finalizer going away
		// is an update of the release, which brings it back here.
		return ctrl.Result{}, nil
	}
	if waiting, err := r.childrenLeft(ctx, hr); err != nil || waiting {
		return ctrl.Result{RequeueAfter: childWait}, err
	}
	if err := r.cleanup(ctx, hr); err != nil {
		return ctrl.Result{}, err
	}
	patch := client.MergeFrom(hr.DeepCopy())
	controllerutil.RemoveFinalizer(hr, CleanupFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, hr, patch))
}

// childWait is how often a cleanup looks again for the module's child
// releases, which this reconciler does not watch.
const childWait = 10 * time.Second

// childrenLeft reports whether a child release of the module is still there.
func (r *CleanupReconciler) childrenLeft(ctx context.Context, hr *helmv2.HelmRelease) (bool, error) {
	m, ok := ModuleKinds()[hr.Labels[appKindLabel]]
	if !ok {
		return false, nil
	}
	for _, name := range m.Children {
		err := r.Get(ctx, client.ObjectKey{Namespace: hr.Namespace, Name: name}, &helmv2.HelmRelease{})
		if err == nil {
			return true, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

func (r *CleanupReconciler) cleanup(ctx context.Context, hr *helmv2.HelmRelease) error {
	m, ok := ModuleKinds()[hr.Labels[appKindLabel]]
	if !ok || m.Cleanup == nil {
		return nil
	}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: hr.Namespace}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !ns.DeletionTimestamp.IsZero() {
		// The namespace takes everything in it along.
		return nil
	}
	if err := m.Cleanup(ctx, r.APIReader, r.Client, hr.Namespace); err != nil {
		return fmt.Errorf("clean up module %s in %s: %w", m.Key, hr.Namespace, err)
	}
	log.FromContext(ctx).Info("cleaned up tenant module", "module", m.Key, "namespace", hr.Namespace)
	return nil
}

// SetupWithManager registers the cleanup reconciler for module releases.
func (r *CleanupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenantmodule-cleanup").
		For(&helmv2.HelmRelease{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetLabels()[ModuleOwnerLabel] != "" && controllerutil.ContainsFinalizer(o, CleanupFinalizer)
		}))).
		Complete(r)
}
