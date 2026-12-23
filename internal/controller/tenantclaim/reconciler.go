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
	"sort"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

const (
	// ConditionBound reports whether the claim is bound to an allocation.
	ConditionBound = "Bound"

	// ConditionModules reports whether every enabled module has a release.
	ConditionModules = "ModulesReady"

	tenantChart = "cozystack-tenant-application-default-tenant"
	tenantKind  = "Tenant"

	// namespaceWait is how often a bound claim waiting for its parent, or
	// with a module it cannot render, is looked at again.
	namespaceWait = 10 * time.Second
)

// Reconciler binds TenantClaims and reconciles the tenant of each bound one.
type Reconciler struct {
	client.Client
	// APIReader reads allocations past the cache when looking for one this
	// controller created before it could record the binding, so a cache that
	// has not caught up does not make it allocate a second namespace.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// SecretCache, when set, delivers cozystack-values Secret events, so a
	// change of a parent's _cluster reaches its children's Secrets. It is a
	// metadata cache: the Secrets themselves are read past it.
	SecretCache cache.Cache
}

// +kubebuilder:rbac:groups=internal.cozystack.io,resources=tenantclaims;tenantallocations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=internal.cozystack.io,resources=tenantclaims/status;tenantallocations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=cozystack.io,resources=packages,verbs=get;list;watch

// Reconcile binds the claim and brings its tenant release and module
// releases in line with it.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	claim := &internalv1alpha1.TenantClaim{}
	if err := r.Get(ctx, req.NamespacedName, claim); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !claim.DeletionTimestamp.IsZero() {
		return r.cleanup(ctx, claim)
	}
	if !controllerutil.ContainsFinalizer(claim, CleanupFinalizer) {
		patch := client.MergeFrom(claim.DeepCopy())
		controllerutil.AddFinalizer(claim, CleanupFinalizer)
		if err := r.Patch(ctx, claim, patch); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	values, err := decodeValues(claim.Spec.Values)
	if err != nil {
		return ctrl.Result{}, r.setStatus(ctx, claim, internalv1alpha1.TenantClaimPending, "", metav1.ConditionFalse, "InvalidValues", err.Error(), "",
			notReady(metav1.ConditionFalse, "InvalidValues", "the tenant's values are invalid: "+err.Error()))
	}

	allocation, lost, err := r.bind(ctx, claim)
	if err != nil {
		return ctrl.Result{}, err
	}
	if lost != "" {
		return ctrl.Result{}, r.setStatus(ctx, claim, internalv1alpha1.TenantClaimLost, claim.Spec.AllocationName, metav1.ConditionFalse, "AllocationLost", lost, "",
			notReady(metav1.ConditionFalse, "AllocationLost", lost))
	}
	namespace := allocation.Name

	tc, ready, err := r.tenantContext(ctx, claim, allocation, values)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		// The parent's context is not there yet; a context recorded on the
		// parent allocation brings the claim back, the requeue covers
		// tenant-root, whose context comes from a Secret.
		return r.waiting(ctx, claim, namespace, "waiting for the context of its parent")
	}

	// tenant-root's namespace and values Secret are cozystack-basics'.
	var ns *corev1.Namespace
	if namespace != RootNamespace {
		var ready bool
		if ns, ready, err = r.reconcileNamespace(ctx, claim, namespace, *tc); err != nil || !ready {
			if err != nil {
				return ctrl.Result{}, err
			}
			return r.waiting(ctx, claim, namespace, "waiting for the parent namespace "+claim.Namespace)
		}
		if ready, err := r.reconcileValuesSecret(ctx, claim.Namespace, namespace, *tc, values); err != nil || !ready {
			if err != nil {
				return ctrl.Result{}, err
			}
			return r.waiting(ctx, claim, namespace, "waiting for the values Secret of the parent namespace "+claim.Namespace)
		}
	}

	release, err := r.reconcileTenantRelease(ctx, claim, values, namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	requeue, states, err := r.reconcileModules(ctx, allocation, values, installed(release))
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.recordModules(ctx, allocation, states); err != nil {
		return ctrl.Result{}, err
	}
	modules := modulesCondition(states)
	if err := r.setStatus(ctx, claim, internalv1alpha1.TenantClaimBound, namespace, metav1.ConditionTrue, "Bound", fmt.Sprintf("bound to TenantAllocation %s", namespace), release.Status.LastAttemptedRevision,
		readyCondition(ns, namespace, release, modules), releasedCondition(release), modules); err != nil {
		return ctrl.Result{}, err
	}
	if requeue {
		return ctrl.Result{RequeueAfter: namespaceWait}, nil
	}
	return ctrl.Result{}, nil
}

// waiting records a bound claim that cannot go further yet and looks at it
// again shortly.
func (r *Reconciler) waiting(ctx context.Context, claim *internalv1alpha1.TenantClaim, namespace, why string) (ctrl.Result, error) {
	return ctrl.Result{RequeueAfter: namespaceWait}, r.setStatus(ctx, claim, internalv1alpha1.TenantClaimBound, namespace, metav1.ConditionTrue, "Bound", fmt.Sprintf("bound to TenantAllocation %s, %s", namespace, why), claim.Status.Version,
		notReady(metav1.ConditionUnknown, "Waiting", why))
}

// bind returns the allocation bound to the claim, creating and recording one
// when there is none. A non-empty lost explains why the claim cannot be bound.
func (r *Reconciler) bind(ctx context.Context, claim *internalv1alpha1.TenantClaim) (*internalv1alpha1.TenantAllocation, string, error) {
	logger := log.FromContext(ctx)

	if name := claim.Spec.AllocationName; name != "" {
		allocation := &internalv1alpha1.TenantAllocation{}
		err := r.Get(ctx, client.ObjectKey{Name: name}, allocation)
		switch {
		case apierrors.IsNotFound(err):
			// A statically bound claim (written by a migration or by
			// cozystack-basics for tenant-root) names its namespace up
			// front; record the allocation under that name.
			allocation = newAllocation(claim)
			allocation.Name = name
			allocation.Spec.Parent = ParentOf(claim.Namespace, name)
			if err := r.Create(ctx, allocation); err != nil && !apierrors.IsAlreadyExists(err) {
				return nil, "", fmt.Errorf("create allocation %s: %w", name, err)
			}
			logger.Info("recorded allocation for statically bound claim", "allocation", name)
		case err != nil:
			return nil, "", err
		}
		if !claimedBy(allocation, claim) {
			return nil, fmt.Sprintf("TenantAllocation %s is bound to %s/%s", name, allocation.Spec.ClaimRef.Namespace, allocation.Spec.ClaimRef.Name), nil
		}
		return allocation, "", r.markBound(ctx, allocation, claim)
	}

	allocation, err := r.findAllocation(ctx, claim)
	if err != nil {
		return nil, "", err
	}
	if allocation == nil {
		prefix, err := GenerateNamePrefix(claim.Namespace)
		if err != nil {
			return nil, err.Error(), nil
		}
		allocation = newAllocation(claim)
		allocation.GenerateName = prefix
		allocation.Spec.Parent = claim.Namespace
		if err := r.Create(ctx, allocation); err != nil {
			return nil, "", fmt.Errorf("create allocation: %w", err)
		}
		logger.Info("allocated tenant namespace", "allocation", allocation.Name)
	}

	// Record the binding on the claim. If this write fails, the next
	// reconcile finds the allocation through its labels and retries.
	patch := client.MergeFrom(claim.DeepCopy())
	claim.Spec.AllocationName = allocation.Name
	if err := r.Patch(ctx, claim, patch); err != nil {
		return nil, "", fmt.Errorf("record allocation %s on claim: %w", allocation.Name, err)
	}
	return allocation, "", r.markBound(ctx, allocation, claim)
}

// findAllocation returns the oldest allocation created for this claim that
// the claim has not recorded yet, reading past the cache.
func (r *Reconciler) findAllocation(ctx context.Context, claim *internalv1alpha1.TenantClaim) (*internalv1alpha1.TenantAllocation, error) {
	list := &internalv1alpha1.TenantAllocationList{}
	if err := r.APIReader.List(ctx, list, client.MatchingLabels{
		internalv1alpha1.TenantClaimNamespaceLabel: claim.Namespace,
		internalv1alpha1.TenantClaimNameLabel:      claim.Name,
	}); err != nil {
		return nil, err
	}
	var found []internalv1alpha1.TenantAllocation
	for _, a := range list.Items {
		if a.Spec.ClaimRef.UID == claim.UID && a.DeletionTimestamp.IsZero() {
			found = append(found, a)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	sort.Slice(found, func(i, j int) bool {
		return found[i].CreationTimestamp.Before(&found[j].CreationTimestamp)
	})
	return &found[0], nil
}

func newAllocation(claim *internalv1alpha1.TenantClaim) *internalv1alpha1.TenantAllocation {
	return &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				internalv1alpha1.TenantClaimNamespaceLabel: claim.Namespace,
				internalv1alpha1.TenantClaimNameLabel:      claim.Name,
			},
		},
		Spec: internalv1alpha1.TenantAllocationSpec{
			ClaimRef: internalv1alpha1.TenantClaimReference{
				Namespace: claim.Namespace,
				Name:      claim.Name,
				UID:       claim.UID,
			},
		},
	}
}

// claimedBy reports whether the allocation is bound to this claim. An empty
// claimRef UID is what a migration writes before the claim exists; it binds
// the claim of that name and is filled in by markBound.
func claimedBy(a *internalv1alpha1.TenantAllocation, claim *internalv1alpha1.TenantClaim) bool {
	ref := a.Spec.ClaimRef
	return ref.Namespace == claim.Namespace && ref.Name == claim.Name && (ref.UID == "" || ref.UID == claim.UID)
}

// markBound records the claim's UID on the allocation and sets it Bound.
func (r *Reconciler) markBound(ctx context.Context, a *internalv1alpha1.TenantAllocation, claim *internalv1alpha1.TenantClaim) error {
	if a.Spec.ClaimRef.UID == "" || a.Labels[internalv1alpha1.TenantClaimNameLabel] != claim.Name {
		patch := client.MergeFrom(a.DeepCopy())
		a.Spec.ClaimRef.UID = claim.UID
		if a.Labels == nil {
			a.Labels = map[string]string{}
		}
		a.Labels[internalv1alpha1.TenantClaimNamespaceLabel] = claim.Namespace
		a.Labels[internalv1alpha1.TenantClaimNameLabel] = claim.Name
		if err := r.Patch(ctx, a, patch); err != nil {
			return fmt.Errorf("record claim on allocation %s: %w", a.Name, err)
		}
	}
	if a.Status.Phase == internalv1alpha1.TenantAllocationBound {
		return nil
	}
	patch := client.MergeFrom(a.DeepCopy())
	a.Status.Phase = internalv1alpha1.TenantAllocationBound
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{
		Type:    ConditionBound,
		Status:  metav1.ConditionTrue,
		Reason:  "Bound",
		Message: fmt.Sprintf("bound to TenantClaim %s/%s", claim.Namespace, claim.Name),
	})
	return r.Status().Patch(ctx, a, patch)
}

// reconcileTenantRelease creates or takes over the tenant release: the
// HelmRelease of the tenant chart in the claim's namespace, which renders
// what lives in the tenant namespace: quota, network policies, Keycloak
// groups and RBAC. A release that already exists (one
// the apps API created before claims did) is updated in place.
func (r *Reconciler) reconcileTenantRelease(ctx context.Context, claim *internalv1alpha1.TenantClaim, values tenantValues, namespace string) (*helmv2.HelmRelease, error) {
	releaseValues, err := values.releaseValues(namespace)
	if err != nil {
		return nil, err
	}
	hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: ReleaseName(claim.Name), Namespace: claim.Namespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, hr, func() error {
		if hr.ResourceVersion == "" {
			defaultTenantRelease(hr)
		}
		if hr.Labels == nil {
			hr.Labels = map[string]string{}
		}
		hr.Labels[shardLabel] = valueOr(hr.Labels[shardLabel], "tenants")
		hr.Labels[appKindLabel] = tenantKind
		hr.Labels[appGroupLabel] = appsGroup
		hr.Labels[appNameLabel] = claim.Name
		hr.Labels[internalv1alpha1.TenantNamespaceLabel] = namespace
		if len(hr.Spec.ValuesFrom) == 0 {
			hr.Spec.ValuesFrom = []helmv2.ValuesReference{{Kind: "Secret", Name: valuesSecret}}
		}
		hr.Spec.Values = releaseValues
		return controllerutil.SetControllerReference(claim, hr, r.Scheme)
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile tenant release %s/%s: %w", hr.Namespace, hr.Name, err)
	}
	return hr, nil
}

func defaultTenantRelease(hr *helmv2.HelmRelease) {
	retry := metav1.Duration{Duration: 30 * time.Second}
	timeout := metav1.Duration{Duration: 10 * time.Minute}
	maxHistory := 5
	hr.Spec.ChartRef = &helmv2.CrossNamespaceSourceReference{Kind: "ExternalArtifact", Name: tenantChart, Namespace: "cozy-system"}
	hr.Spec.Interval = metav1.Duration{Duration: 5 * time.Minute}
	hr.Spec.MaxHistory = &maxHistory
	hr.Spec.Install = &helmv2.Install{
		Timeout:  &timeout,
		Strategy: &helmv2.InstallStrategy{Name: string(helmv2.ActionStrategyRetryOnFailure), RetryInterval: &retry},
	}
	hr.Spec.Upgrade = &helmv2.Upgrade{
		Timeout:  &timeout,
		Strategy: &helmv2.UpgradeStrategy{Name: string(helmv2.ActionStrategyRetryOnFailure), RetryInterval: &retry},
	}
}

// installed reports whether the tenant release has been installed: what it
// renders into the tenant namespace (the ServiceAccount, RBAC, quota and
// network policies) exists.
func installed(release *helmv2.HelmRelease) bool {
	for _, s := range release.Status.History {
		if s.Status == "deployed" || s.Status == "superseded" {
			return true
		}
	}
	return false
}

// reconcileModules creates, updates or removes the module releases in the
// tenant namespace and returns the state of each enabled module. A module
// release is first created only once the tenant release has installed, as
// when both came from the tenant chart: modules use what it renders (the
// info module issues a token for the tenant's ServiceAccount, which the
// token controller deletes when the account does not exist yet). It
// reports requeue while it waits for that or for the namespace, or while a
// module cannot be rendered, which no watched object brings back.
func (r *Reconciler) reconcileModules(ctx context.Context, allocation *internalv1alpha1.TenantAllocation, values tenantValues, tenantInstalled bool) (bool, []internalv1alpha1.TenantModuleState, error) {
	ns := &corev1.Namespace{}
	if err := r.Get(ctx, client.ObjectKey{Name: allocation.Name}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return true, nil, nil
		}
		return false, nil, err
	}
	if !ns.DeletionTimestamp.IsZero() {
		return false, nil, nil
	}
	var states []internalv1alpha1.TenantModuleState
	requeue := false
	notRendered := func(m Module, why string) {
		requeue = true
		states = append(states, internalv1alpha1.TenantModuleState{Name: m.Key, Release: m.Release, Ready: metav1.ConditionFalse, Reason: "NotRendered", Message: m.Release + ": " + why})
	}
	for _, m := range Modules {
		key := client.ObjectKey{Namespace: allocation.Name, Name: m.Release}
		if !values.enabled(m) {
			if err := r.removeModule(ctx, allocation, key); err != nil {
				return false, nil, err
			}
			continue
		}
		if m.Package != "" {
			pkg := &cozyv1alpha1.Package{}
			if err := r.Get(ctx, client.ObjectKey{Name: m.Package}, pkg); err != nil {
				if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
					return false, nil, err
				}
				// The release is left as it is, as a chart that failed to
				// render left it.
				notRendered(m, fmt.Sprintf("enabled, but the %s package is not installed", m.Package))
				continue
			}
		}
		moduleValues, err := values.moduleValues(m)
		if err != nil {
			// Only a change of the claim helps, and that brings it back.
			states = append(states, internalv1alpha1.TenantModuleState{Name: m.Key, Release: m.Release, Ready: metav1.ConditionFalse, Reason: "InvalidSettings", Message: m.Release + ": " + err.Error()})
			continue
		}
		hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
		if !tenantInstalled {
			if err := r.Get(ctx, key, hr); apierrors.IsNotFound(err) {
				requeue = true
				states = append(states, internalv1alpha1.TenantModuleState{Name: m.Key, Release: m.Release, Ready: metav1.ConditionUnknown, Reason: "Pending", Message: m.Release + ": waiting for the tenant release to install"})
				continue
			} else if err != nil {
				return false, nil, err
			}
		}
		if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, hr, func() error {
			applyModuleRelease(hr, m, allocation.Name, moduleValues)
			return controllerutil.SetOwnerReference(allocation, hr, r.Scheme)
		}); err != nil {
			return false, nil, fmt.Errorf("reconcile module release %s/%s: %w", key.Namespace, key.Name, err)
		}
		state, err := r.moduleState(ctx, m, allocation.Name)
		if err != nil {
			return false, nil, err
		}
		states = append(states, state)
	}
	return requeue, states, nil
}

// removeModule deletes a module release this controller reconciles. A
// release of that name it does not own is left alone.
func (r *Reconciler) removeModule(ctx context.Context, allocation *internalv1alpha1.TenantAllocation, key client.ObjectKey) error {
	hr := &helmv2.HelmRelease{}
	if err := r.Get(ctx, key, hr); err != nil {
		return client.IgnoreNotFound(err)
	}
	if hr.Labels[ModuleOwnerLabel] != allocation.Name {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, hr))
}

// setStatus records the binding phase and the tenant's conditions. Every
// condition is computed in tenant terms; none is copied from a release.
func (r *Reconciler) setStatus(ctx context.Context, claim *internalv1alpha1.TenantClaim, phase internalv1alpha1.TenantClaimPhase, namespace string, bound metav1.ConditionStatus, reason, message, version string, conditions ...metav1.Condition) error {
	patch := client.MergeFrom(claim.DeepCopy())
	claim.Status.Phase = phase
	claim.Status.Namespace = namespace
	claim.Status.ObservedGeneration = claim.Generation
	claim.Status.Version = version
	meta.SetStatusCondition(&claim.Status.Conditions, metav1.Condition{Type: ConditionBound, Status: bound, Reason: reason, Message: message, ObservedGeneration: claim.Generation})
	meta.RemoveStatusCondition(&claim.Status.Conditions, ConditionDeleting)
	for _, c := range conditions {
		c.ObservedGeneration = claim.Generation
		meta.SetStatusCondition(&claim.Status.Conditions, c)
	}
	return client.IgnoreNotFound(r.Status().Patch(ctx, claim, patch))
}

// notReady is the tenant's Ready while it cannot go as far as its modules.
func notReady(status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: message}
}

func valueOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// SetupWithManager registers the claim reconciler. It watches the tenant
// releases it owns for their status, the module releases through their
// allocation, allocations so a claim is looked at again when its allocation
// changes, and, for a teardown, the objects it waits for: child claims and
// releases going away in the tenant namespace, and the namespace itself.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	going := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(e event.UpdateEvent) bool { return !e.ObjectNew.GetDeletionTimestamp().IsZero() },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	b := ctrl.NewControllerManagedBy(mgr).
		Named("tenantclaim").
		For(&internalv1alpha1.TenantClaim{}).
		Owns(&helmv2.HelmRelease{}, builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
			return o.GetLabels()[appKindLabel] == tenantKind
		}))).
		Watches(&internalv1alpha1.TenantAllocation{}, handler.EnqueueRequestsFromMapFunc(r.allocationToClaims)).
		Watches(&helmv2.HelmRelease{}, handler.EnqueueRequestsFromMapFunc(r.moduleToClaim),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return o.GetLabels()[ModuleOwnerLabel] != ""
			}))).
		// A module's own children, such as monitoring-system, count to its
		// state, so they bring the claim back too.
		Watches(&helmv2.HelmRelease{}, handler.EnqueueRequestsFromMapFunc(r.moduleChildToClaim),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(o client.Object) bool {
				return isModuleRelease(o.GetLabels()[fluxReleaseNameLabel])
			}))).
		Watches(&helmv2.HelmRelease{}, handler.EnqueueRequestsFromMapFunc(r.namespaceOwner), builder.WithPredicates(going)).
		Watches(&internalv1alpha1.TenantClaim{}, handler.EnqueueRequestsFromMapFunc(r.namespaceOwner), builder.WithPredicates(going)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.namespaceToClaim))
	if r.SecretCache != nil {
		secret := &metav1.PartialObjectMetadata{}
		secret.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
		b = b.WatchesRawSource(source.Kind(r.SecretCache, client.Object(secret),
			handler.EnqueueRequestsFromMapFunc(r.valuesSecretToClaims),
			predicate.NewPredicateFuncs(func(o client.Object) bool { return o.GetName() == valuesSecret })))
	}
	return b.Complete(r)
}

// namespaceOwner maps an object to the claim of the tenant whose namespace
// holds it, which may be tearing down and waiting for it.
func (r *Reconciler) namespaceOwner(ctx context.Context, o client.Object) []reconcile.Request {
	return r.allocationClaim(ctx, o.GetNamespace())
}

// valuesSecretToClaims maps a cozystack-values Secret to the claim of its
// namespace, which writes it, and to the claims of the children there,
// whose Secrets copy its _cluster.
func (r *Reconciler) valuesSecretToClaims(ctx context.Context, o client.Object) []reconcile.Request {
	requests := r.allocationClaim(ctx, o.GetNamespace())
	children := &internalv1alpha1.TenantClaimList{}
	if err := r.List(ctx, children, client.InNamespace(o.GetNamespace())); err != nil {
		return requests
	}
	for _, c := range children.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: c.Namespace, Name: c.Name}})
	}
	return requests
}

func allocationToClaim(_ context.Context, o client.Object) []reconcile.Request {
	a, ok := o.(*internalv1alpha1.TenantAllocation)
	if !ok || a.Spec.ClaimRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: a.Spec.ClaimRef.Namespace, Name: a.Spec.ClaimRef.Name}}}
}

// allocationToClaims maps an allocation to its own claim and to the claims
// of its children, which live in its namespace and inherit its context.
func (r *Reconciler) allocationToClaims(ctx context.Context, o client.Object) []reconcile.Request {
	requests := allocationToClaim(ctx, o)
	children := &internalv1alpha1.TenantClaimList{}
	if err := r.List(ctx, children, client.InNamespace(o.GetName())); err != nil {
		return requests
	}
	for _, c := range children.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: c.Namespace, Name: c.Name}})
	}
	return requests
}

func (r *Reconciler) allocationClaim(ctx context.Context, name string) []reconcile.Request {
	a := &internalv1alpha1.TenantAllocation{}
	if err := r.Get(ctx, client.ObjectKey{Name: name}, a); err != nil {
		return nil
	}
	return allocationToClaim(ctx, a)
}

func (r *Reconciler) moduleToClaim(ctx context.Context, o client.Object) []reconcile.Request {
	return r.allocationClaim(ctx, o.GetLabels()[ModuleOwnerLabel])
}

// moduleChildToClaim maps a release a module release created to the claim
// of the tenant whose namespace holds the module.
func (r *Reconciler) moduleChildToClaim(ctx context.Context, o client.Object) []reconcile.Request {
	return r.allocationClaim(ctx, o.GetLabels()[fluxReleaseNamespaceLabel])
}

// isModuleRelease reports a release name of a tenant module.
func isModuleRelease(name string) bool {
	for _, m := range Modules {
		if m.Release == name {
			return true
		}
	}
	return false
}

func (r *Reconciler) namespaceToClaim(ctx context.Context, o client.Object) []reconcile.Request {
	return r.allocationClaim(ctx, o.GetName())
}
