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
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

const (
	// CleanupFinalizer holds a TenantClaim until its tenant is torn down.
	CleanupFinalizer = "internal.cozystack.io/tenant-cleanup"

	// ConditionDeleting reports the progress of a tenant's teardown: which
	// step it is at and what it waits for.
	ConditionDeleting = "Deleting"

	// cleanupWait is how often a teardown waiting on something is looked at
	// again; the watches bring it back sooner.
	cleanupWait = 10 * time.Second

	// maxNamed is how many waited-for objects a condition message names.
	maxNamed = 5
)

// cleanupStep is one step of a tenant's teardown. Each step deletes its
// objects and waits until they are gone before the next one starts.
type cleanupStep struct {
	reason string
	what   string
	run    func(context.Context) ([]string, error)
}

// cleanup tears the tenant of a deleted claim down, strictly in order, the
// order the tenant chart's pre-delete Job and the uninstall after it kept:
//
//  1. the child tenants: their claims, each torn down the same way;
//  2. the applications in the tenant namespace, which run on the modules;
//  3. the module releases, which the applications ran on;
//  4. the tenant release, whose uninstall removes the quota, network
//     policies, Keycloak groups and RBAC the module cleanups still used;
//  5. the namespace, with what is left in it.
//
// Then the finalizer goes, and the allocation is released and deleted.
// Nothing is given a deadline: a step that cannot finish keeps the tenant
// as it is and says why in the Deleting condition, and a controller that
// is down resumes where it stopped.
func (r *Reconciler) cleanup(ctx context.Context, claim *internalv1alpha1.TenantClaim) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(claim, CleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	allocation, err := r.boundAllocation(ctx, claim)
	if err != nil {
		return ctrl.Result{}, err
	}
	if allocation != nil {
		namespace := allocation.Name
		steps := []cleanupStep{
			{"DeletingChildTenants", "child tenants", func(ctx context.Context) ([]string, error) { return r.deleteChildClaims(ctx, namespace) }},
			{"DeletingApplications", "applications", func(ctx context.Context) ([]string, error) {
				return r.deleteReleases(ctx, namespace, TenantModuleLabel, selection.NotEquals)
			}},
			{"DeletingModules", "tenant modules", func(ctx context.Context) ([]string, error) {
				return r.deleteReleases(ctx, namespace, TenantModuleLabel, selection.Equals)
			}},
			{"DeletingTenantRelease", "tenant release", func(ctx context.Context) ([]string, error) { return r.deleteTenantRelease(ctx, claim) }},
			{"DeletingNamespace", "namespace", func(ctx context.Context) ([]string, error) { return r.deleteNamespace(ctx, claim, namespace) }},
		}
		for _, step := range steps {
			waiting, err := step.run(ctx)
			if err != nil {
				// A refused delete is a blocker as much as a finalizer is:
				// it goes to the claim, not only to the controller log.
				if serr := r.setDeleting(ctx, claim, step.reason, fmt.Sprintf("cannot delete the %s: %v", step.what, err)); serr != nil {
					return ctrl.Result{}, errors.Join(err, serr)
				}
				return ctrl.Result{}, err
			}
			if len(waiting) > 0 {
				msg := fmt.Sprintf("waiting for the %s to be deleted: %s", step.what, nameSome(waiting))
				return ctrl.Result{RequeueAfter: cleanupWait}, r.setDeleting(ctx, claim, step.reason, msg)
			}
		}
	}
	log.FromContext(ctx).Info("tenant torn down", "claim", client.ObjectKeyFromObject(claim))
	patch := client.MergeFrom(claim.DeepCopy())
	controllerutil.RemoveFinalizer(claim, CleanupFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, claim, patch))
}

// boundAllocation is the allocation the claim is bound to, nil when it has
// none or the allocation it names belongs to another claim: then there is
// nothing of this claim's to tear down.
func (r *Reconciler) boundAllocation(ctx context.Context, claim *internalv1alpha1.TenantClaim) (*internalv1alpha1.TenantAllocation, error) {
	name := claim.Spec.AllocationName
	if name == "" {
		found, err := r.findAllocation(ctx, claim)
		if err != nil || found == nil {
			return nil, err
		}
		name = found.Name
	}
	allocation := &internalv1alpha1.TenantAllocation{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, allocation); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !claimedBy(allocation, claim) {
		return nil, nil
	}
	return allocation, nil
}

// deleteChildClaims deletes the claims of the tenants inside namespace and
// returns those not gone yet, each with what it is waiting for.
func (r *Reconciler) deleteChildClaims(ctx context.Context, namespace string) ([]string, error) {
	children := &internalv1alpha1.TenantClaimList{}
	if err := r.List(ctx, children, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var waiting []string
	for i := range children.Items {
		child := &children.Items[i]
		// The root claim lives in its own namespace; it is not a child.
		if child.Spec.AllocationName == namespace {
			continue
		}
		if child.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, child, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("delete TenantClaim %s/%s: %w", child.Namespace, child.Name, err)
			}
		}
		desc := "TenantClaim " + child.Namespace + "/" + child.Name
		if c := meta.FindStatusCondition(child.Status.Conditions, ConditionDeleting); c != nil && c.Status == metav1.ConditionTrue {
			desc += " (" + c.Message + ")"
		} else if blocked := foreignFinalizers(child.Finalizers, CleanupFinalizer); blocked != "" {
			desc += " (held by " + blocked + ")"
		}
		waiting = append(waiting, desc)
	}
	return waiting, nil
}

// deleteReleases deletes the application releases in namespace whose
// tenantmodule label matches op (Equals: the module releases; NotEquals:
// every other application) and returns those not gone yet.
func (r *Reconciler) deleteReleases(ctx context.Context, namespace, label string, op selection.Operator) ([]string, error) {
	isApp, err := labels.NewRequirement(appKindLabel, selection.Exists, nil)
	if err != nil {
		return nil, err
	}
	module, err := labels.NewRequirement(label, op, []string{"true"})
	if err != nil {
		return nil, err
	}
	list := &helmv2.HelmReleaseList{}
	if err := r.List(ctx, list, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*isApp, *module)}); err != nil {
		return nil, err
	}
	var waiting []string
	for i := range list.Items {
		hr := &list.Items[i]
		if hr.DeletionTimestamp.IsZero() {
			if err := r.Delete(ctx, hr, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("delete HelmRelease %s/%s: %w", hr.Namespace, hr.Name, err)
			}
		}
		waiting = append(waiting, describeHeld("HelmRelease", hr.Namespace+"/"+hr.Name, hr.Finalizers))
	}
	return waiting, nil
}

// deleteTenantRelease deletes the tenant release of the claim and waits for
// its uninstall.
func (r *Reconciler) deleteTenantRelease(ctx context.Context, claim *internalv1alpha1.TenantClaim) ([]string, error) {
	hr := &helmv2.HelmRelease{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: ReleaseName(claim.Name)}, hr); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if hr.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, hr, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("delete HelmRelease %s/%s: %w", hr.Namespace, hr.Name, err)
		}
	}
	return []string{describeHeld("HelmRelease", hr.Namespace+"/"+hr.Name, hr.Finalizers)}, nil
}

// deleteNamespace deletes the tenant namespace and waits until it is gone.
// tenant-root's namespace belongs to cozystack-basics and is left alone.
func (r *Reconciler) deleteNamespace(ctx context.Context, claim *internalv1alpha1.TenantClaim, namespace string) ([]string, error) {
	if namespace == RootNamespace || namespace == claim.Namespace {
		return nil, nil
	}
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: namespace}, ns); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if ns.DeletionTimestamp.IsZero() {
		if err := r.Delete(ctx, ns); client.IgnoreNotFound(err) != nil {
			return nil, fmt.Errorf("delete namespace %s: %w", namespace, err)
		}
	}
	desc := "Namespace " + namespace
	for _, c := range ns.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == corev1.NamespaceFinalizersRemaining || c.Type == corev1.NamespaceContentRemaining) {
			desc += " (" + c.Message + ")"
			break
		}
	}
	return []string{desc}, nil
}

func describeHeld(kind, name string, finalizers []string) string {
	desc := kind + " " + name
	if len(finalizers) > 0 {
		desc += " (held by finalizers " + strings.Join(finalizers, ", ") + ")"
	}
	return desc
}

func foreignFinalizers(finalizers []string, own string) string {
	var out []string
	for _, f := range finalizers {
		if f != own {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "finalizers " + strings.Join(out, ", ")
}

func nameSome(items []string) string {
	sort.Strings(items)
	if len(items) <= maxNamed {
		return strings.Join(items, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(items[:maxNamed], "; "), len(items)-maxNamed)
}

// setDeleting records the step of the teardown and what it waits for.
func (r *Reconciler) setDeleting(ctx context.Context, claim *internalv1alpha1.TenantClaim, reason, message string) error {
	patch := client.MergeFrom(claim.DeepCopy())
	changed := meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{
		Type:               ConditionDeleting,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: claim.Generation,
	})
	if !changed {
		return nil
	}
	err := r.Status().Patch(ctx, claim, patch)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
