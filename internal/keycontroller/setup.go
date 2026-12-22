// SPDX-License-Identifier: Apache-2.0

package keycontroller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	encryptionv1alpha1 "github.com/cozystack/cozystack/api/encryption/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

// requestFor is the one request of a namespace.
func requestFor(ns string) []reconcile.Request {
	if ns == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: encryptionkey.Name}}}
}

func byNamespace(_ context.Context, o client.Object) []reconcile.Request {
	return requestFor(o.GetNamespace())
}

// SetupWithManager watches what a namespace's key depends on. The key
// Secrets and the backend's records are read on every pass and looked at
// again every resync, since the controller may not watch the one and does
// not know the other.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("volume-key").
		For(&encryptionv1alpha1.VolumeEncryptionKey{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetName() == encryptionkey.Name
		}))).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(byNamespace),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetName() == encryptionkey.ConfigMapName
			}))).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(byNamespace)).
		Watches(&storagev1.VolumeAttachment{}, handler.EnqueueRequestsFromMapFunc(r.attachmentNamespace)).
		Watches(&storagev1.StorageClass{}, handler.EnqueueRequestsFromMapFunc(r.everyNamespace),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetLabels()[encryptionkey.ModeLabel] == encryptionkey.ModeTenantKey
			}))).
		Complete(r)
}

// attachmentNamespace is the namespace of the claim an attachment's volume
// is bound to, so a destroy waiting for it goes on once it is detached.
func (r *Reconciler) attachmentNamespace(ctx context.Context, o client.Object) []reconcile.Request {
	va, ok := o.(*storagev1.VolumeAttachment)
	if !ok || va.Spec.Source.PersistentVolumeName == nil {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: *va.Spec.Source.PersistentVolumeName}, pv); err != nil || pv.Spec.ClaimRef == nil {
		return nil
	}
	return requestFor(pv.Spec.ClaimRef.Namespace)
}

// everyNamespace is every namespace with a volume-encryption ConfigMap, for
// a tenant-key class that appears after the claims that name it.
func (r *Reconciler) everyNamespace(ctx context.Context, _ client.Object) []reconcile.Request {
	cms := &corev1.ConfigMapList{}
	if err := r.Client.List(ctx, cms); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range cms.Items {
		if cms.Items[i].Name == encryptionkey.ConfigMapName {
			out = append(out, requestFor(cms.Items[i].Namespace)...)
		}
	}
	return out
}
