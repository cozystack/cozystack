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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// AllocationReconciler releases and deletes allocations whose claim is gone:
// the claim was deleted and its teardown finished, or the controller
// allocated a namespace and lost the claim before it recorded the binding.
// Deleting an allocation removes only the record; the claim's teardown has
// removed the namespace and the releases by then.
type AllocationReconciler struct {
	client.Client
	// APIReader looks the claim up past the cache: a claim the cache has not
	// seen yet must not have its fresh allocation collected.
	APIReader client.Reader
}

// Reconcile releases and deletes the allocation once its claim is gone.
func (r *AllocationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	a := &internalv1alpha1.TenantAllocation{}
	if err := r.Get(ctx, req.NamespacedName, a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !a.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	reason, err := r.orphaned(ctx, a)
	if err != nil || reason == "" {
		return ctrl.Result{}, err
	}

	log.FromContext(ctx).Info("releasing tenant allocation", "allocation", a.Name, "reason", reason)
	if a.Status.Phase != internalv1alpha1.TenantAllocationReleased {
		patch := client.MergeFrom(a.DeepCopy())
		a.Status.Phase = internalv1alpha1.TenantAllocationReleased
		meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{Type: ConditionBound, Status: metav1.ConditionFalse, Reason: "ClaimGone", Message: reason})
		if err := r.Status().Patch(ctx, a, patch); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, a, client.Preconditions{UID: &a.UID}))
}

// orphaned explains why the allocation has no claim, or returns "" when its
// claim exists and is (or is about to be) bound to it.
func (r *AllocationReconciler) orphaned(ctx context.Context, a *internalv1alpha1.TenantAllocation) (string, error) {
	ref := a.Spec.ClaimRef
	claim := &internalv1alpha1.TenantClaim{}
	err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, claim)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("TenantClaim %s/%s does not exist", ref.Namespace, ref.Name), nil
	case err != nil:
		return "", err
	}
	if ref.UID != "" && claim.UID != ref.UID {
		return fmt.Sprintf("TenantClaim %s/%s was recreated (uid %s, allocation was for %s)", ref.Namespace, ref.Name, claim.UID, ref.UID), nil
	}
	if claim.Spec.AllocationName != "" && claim.Spec.AllocationName != a.Name {
		return fmt.Sprintf("TenantClaim %s/%s is bound to %s", ref.Namespace, ref.Name, claim.Spec.AllocationName), nil
	}
	// A claim being torn down keeps its allocation until the teardown is
	// done: the module releases are owned by the allocation, and collecting
	// it now would let the garbage collector take them out of order.
	if !claim.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(claim, CleanupFinalizer) {
		return fmt.Sprintf("TenantClaim %s/%s is being deleted", ref.Namespace, ref.Name), nil
	}
	return "", nil
}

// SetupWithManager registers the allocation reconciler. Claim events requeue
// the allocations bound to them, so deleting a claim releases its allocation
// without waiting for a resync.
func (r *AllocationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenantallocation").
		For(&internalv1alpha1.TenantAllocation{}).
		Watches(&internalv1alpha1.TenantClaim{}, handler.EnqueueRequestsFromMapFunc(r.claimToAllocations)).
		Complete(r)
}

func (r *AllocationReconciler) claimToAllocations(ctx context.Context, o client.Object) []reconcile.Request {
	list := &internalv1alpha1.TenantAllocationList{}
	if err := r.List(ctx, list, client.MatchingLabels{
		internalv1alpha1.TenantClaimNamespaceLabel: o.GetNamespace(),
		internalv1alpha1.TenantClaimNameLabel:      o.GetName(),
	}); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, a := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&a)})
	}
	return reqs
}
