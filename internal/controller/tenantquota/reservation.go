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

package tenantquota

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/reservation"
)

// compiledDefinition is an ApplicationDefinition's evaluator, kept for as
// long as the definition is the same object at the same generation. The UID
// matters: a definition deleted and recreated under its name starts again at
// generation 1.
type compiledDefinition struct {
	uid        types.UID
	generation int64
	ev         *reservation.Evaluator
	err        error
}

// evaluators caches the evaluator of every kind across sweeps: compiling a
// declaration is far more expensive than evaluating one.
type evaluators struct {
	mu     sync.Mutex
	byName map[string]compiledDefinition
}

// lookup returns the evaluator of every kind that declares its consumption,
// keyed by kind. A declaration that does not compile is kept as an error, so
// that its applications are reported as not evaluated rather than counted as
// free.
func (e *evaluators) lookup(defs []cozyv1alpha1.ApplicationDefinition) map[string]compiledDefinition {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.byName == nil {
		e.byName = map[string]compiledDefinition{}
	}
	byKind := map[string]compiledDefinition{}
	seen := map[string]bool{}
	for i := range defs {
		def := &defs[i]
		if def.Spec.Consumption == nil {
			continue
		}
		seen[def.Name] = true
		c, ok := e.byName[def.Name]
		if !ok || c.uid != def.UID || c.generation != def.Generation {
			ev, err := reservation.CompileDefinition(def.Spec.Application.Kind, def.Spec.Consumption, def.Spec.Application.OpenAPISchema)
			c = compiledDefinition{uid: def.UID, generation: def.Generation, ev: ev, err: err}
			e.byName[def.Name] = c
		}
		byKind[def.Spec.Application.Kind] = c
	}
	for name := range e.byName {
		if !seen[name] {
			delete(e.byName, name)
		}
	}
	return byKind
}

// reservationSnapshot is what one sweep reads with the reservation oracle on.
type reservationSnapshot struct {
	tenants []Tenant
	// tenantReleases maps the namespace a tenant owns to its HelmRelease.
	tenantReleases map[string]*helmv2.HelmRelease
	// usedByNS is what the applications in each namespace reserve.
	usedByNS map[string]corev1.ResourceList
	// incompleteByNS lists, per namespace, the applications whose figure is
	// stale or missing.
	incompleteByNS map[string][]string
}

// snapshotReservations reads every tenant's budget from its own
// resourceQuotas values, and what each namespace reserves from the
// applications in it.
//
// An application is a HelmRelease labelled with an application kind of the
// apps group, whether the apiserver admitted it or a platform chart rendered
// it, so ComputePlane pools and tenant modules are counted too. Its figure is
// the one stored on it while that still matches its values; otherwise it is
// evaluated, and the fresh figure is stored, which is how a release the gate
// never admitted gets one.
func (r *Reconciler) snapshotReservations(ctx context.Context) (*reservationSnapshot, error) {
	logger := log.FromContext(ctx)

	tenantList := &helmv2.HelmReleaseList{}
	if err := r.List(ctx, tenantList, client.MatchingLabels{appsv1alpha1.ApplicationKindLabel: tenantKind}); err != nil {
		return nil, err
	}
	snap := &reservationSnapshot{
		tenantReleases: make(map[string]*helmv2.HelmRelease, len(tenantList.Items)),
		usedByNS:       map[string]corev1.ResourceList{},
		incompleteByNS: map[string][]string{},
	}
	for i := range tenantList.Items {
		hr := &tenantList.Items[i]
		ns := ownedNamespace(hr.Namespace, strings.TrimPrefix(hr.Name, tenantNamespacePrefix))
		budget, err := reservation.TenantBudget(helmReleaseValues(hr))
		if err != nil {
			// The same reading as the gate's: a tenant whose quotas do not
			// parse is unbounded rather than blocking the whole sweep.
			logger.Error(err, "treating a tenant with unparseable resourceQuotas as unbounded", "helmRelease", client.ObjectKeyFromObject(hr))
			budget = nil
		}
		snap.tenants = append(snap.tenants, Tenant{Namespace: ns, Declared: toCore(budget)})
		snap.tenantReleases[ns] = hr
	}

	defs := &cozyv1alpha1.ApplicationDefinitionList{}
	if err := r.List(ctx, defs); err != nil {
		return nil, err
	}
	byKind := r.evaluators.lookup(defs.Items)

	kindReq, err := labels.NewRequirement(appsv1alpha1.ApplicationKindLabel, selection.Exists, nil)
	if err != nil {
		return nil, err
	}
	groupReq, err := labels.NewRequirement(appsv1alpha1.ApplicationGroupLabel, selection.Equals, []string{appsv1alpha1.GroupName})
	if err != nil {
		return nil, err
	}
	apps := &helmv2.HelmReleaseList{}
	if err := r.List(ctx, apps, client.MatchingLabelsSelector{Selector: labels.NewSelector().Add(*kindReq, *groupReq)}); err != nil {
		return nil, err
	}
	for i := range apps.Items {
		hr := &apps.Items[i]
		kind := hr.Labels[appsv1alpha1.ApplicationKindLabel]
		c, declared := byKind[kind]
		if !declared {
			// Neither gated nor counted until every kind declares its
			// consumption, as in the gate.
			continue
		}
		name := fmt.Sprintf("%s %s/%s", kind, hr.Namespace, hr.Name)
		prev, err := reservation.ReadStored(hr.Annotations)
		if err != nil {
			logger.Error(err, "ignoring an unreadable stored reservation", "helmRelease", client.ObjectKeyFromObject(hr))
			prev = nil
		}
		if c.err != nil {
			// The kind's declaration no longer compiles: count the last
			// figure stored, as for values that no longer evaluate, rather
			// than letting the whole kind drop out of the pool.
			snap.incompleteByNS[hr.Namespace] = append(snap.incompleteByNS[hr.Namespace], fmt.Sprintf("%s: %v", name, c.err))
			if prev != nil {
				snap.usedByNS[hr.Namespace] = addResourceList(snap.usedByNS[hr.Namespace], toCore(prev.Resources))
			}
			continue
		}
		values := helmReleaseValues(hr)
		rl, src, err := reservation.Resolve(c.ev, values, prev, r.Env)
		if errors.Is(err, reservation.ErrUnavailable) {
			// Summing without this release would publish a pool lighter
			// than it is; keep the last published figures and retry.
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		switch {
		case err != nil:
			snap.incompleteByNS[hr.Namespace] = append(snap.incompleteByNS[hr.Namespace], fmt.Sprintf("%s: %v", name, err))
			continue
		case src == reservation.StaleStored:
			snap.incompleteByNS[hr.Namespace] = append(snap.incompleteByNS[hr.Namespace], name+": no longer evaluates, counted at its last stored reservation")
		case src == reservation.Evaluated:
			if err := r.storeReservation(ctx, hr, values, rl); err != nil {
				// The figure still counts this sweep; storing it is retried
				// on the next one.
				logPatchError(logger, err, "failed to store an application's reservation", "helmRelease", client.ObjectKeyFromObject(hr))
				if !apierrors.IsConflict(err) {
					snap.incompleteByNS[hr.Namespace] = append(snap.incompleteByNS[hr.Namespace], fmt.Sprintf("%s: %v", name, err))
				}
			}
		}
		snap.usedByNS[hr.Namespace] = addResourceList(snap.usedByNS[hr.Namespace], toCore(rl))
	}
	return snap, nil
}

// storeReservation writes rl, evaluated from values, onto hr. The write is
// conditional on hr's resourceVersion, so that it can never pin a figure
// onto values written since it was read.
func (r *Reconciler) storeReservation(ctx context.Context, hr *helmv2.HelmRelease, values []byte, rl reservation.ResourceList) error {
	hash, err := reservation.ValuesHash(values)
	if err != nil {
		return err
	}
	raw, err := (&reservation.Stored{ValuesHash: hash, Resources: rl}).Encode()
	if err != nil {
		return err
	}
	if len(raw) > reservation.MaxAnnotationSize {
		return fmt.Errorf("the reservation takes %d bytes, more than the %d an annotation is allowed here", len(raw), reservation.MaxAnnotationSize)
	}
	return r.patchAnnotation(ctx, hr, reservation.ReservedAnnotation, &raw)
}

// patchAnnotation sets key on hr to *value, or removes it when value is nil.
func (r *Reconciler) patchAnnotation(ctx context.Context, hr *helmv2.HelmRelease, key string, value *string) error {
	base := hr.DeepCopy()
	if value == nil {
		if _, ok := hr.Annotations[key]; !ok {
			return nil
		}
		delete(hr.Annotations, key)
	} else {
		if cur, ok := hr.Annotations[key]; ok && cur == *value {
			return nil
		}
		if hr.Annotations == nil {
			hr.Annotations = map[string]string{}
		}
		hr.Annotations[key] = *value
	}
	return r.Patch(ctx, hr, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// reconcileReservations is the sweep with the reservation oracle on. The
// controller only observes: it publishes each pool's figures on its root
// tenant's HelmRelease, and enforces nothing, since the apiserver gate
// already checks every write into a pool against its budget. Any
// tenant-quota-allocated ResourceQuota and LimitRange copy the legacy path
// wrote are garbage-collected: clamping pods to a figure counted in
// reservations would compare two vocabularies.
func (r *Reconciler) reconcileReservations(ctx context.Context) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Retiring the legacy clamp does not depend on what the pools reserve,
	// so a sweep that cannot read them still finishes the switch.
	r.collectLegacyEnforcement(ctx)

	snap, err := r.snapshotReservations(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	pools := ComputePools(snap.tenants)

	for ns, hr := range snap.tenantReleases {
		p, isRoot := pools[ns]
		if !isRoot {
			if err := r.patchAnnotation(ctx, hr, reservation.PoolAnnotation, nil); err != nil {
				logPatchError(logger, err, "failed to clear a pool status", "helmRelease", client.ObjectKeyFromObject(hr))
			}
			continue
		}
		var prev *metav1.Condition
		if s, err := reservation.ReadPoolStatus(hr.Annotations); err == nil && s != nil {
			prev = meta.FindStatusCondition(s.Conditions, reservation.ConditionOvercommitted)
		}
		status := r.poolStatus(hr, p, snap)
		cur := meta.FindStatusCondition(status.Conditions, reservation.ConditionOvercommitted)
		// Every sweep re-derives the condition, and a sweep runs on any
		// application change, so the event goes out only when the pool
		// becomes overcommitted or by a different amount.
		if cur.Status == metav1.ConditionTrue && (prev == nil || prev.Status != cur.Status || prev.Message != cur.Message) {
			over := overcommitted(status)
			logger.Info("tenant quota pool is overcommitted", "pool", p.Root, "overcommit", over)
			r.recordOvercommit(ctx, p.Root, fmt.Sprintf(
				"what this tenant's pool reserves and its sub-tenants carved out exceed its budget by %s; nothing is evicted, but no write that grows the pool is admitted until it fits",
				resourceListString(toCore(over))))
		}
		raw, err := status.Encode()
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(raw) > reservation.MaxAnnotationSize {
			logger.Error(nil, "not publishing a pool status larger than an annotation is allowed here", "pool", p.Root, "bytes", len(raw))
			continue
		}
		if err := r.patchAnnotation(ctx, hr, reservation.PoolAnnotation, &raw); err != nil {
			logPatchError(logger, err, "failed to publish a pool status", "pool", p.Root)
		}
	}

	return ctrl.Result{RequeueAfter: resyncInterval}, nil
}

// collectLegacyEnforcement deletes every tenant-quota-allocated ResourceQuota
// and LimitRange copy the legacy path wrote.
func (r *Reconciler) collectLegacyEnforcement(ctx context.Context) {
	logger := log.FromContext(ctx)
	if err := r.gcAllocatedQuotas(ctx, nil); err != nil {
		logger.Error(err, "failed to garbage-collect allocated quotas")
	}
	if err := r.gcAllocatedLimitRanges(ctx, nil); err != nil {
		logger.Error(err, "failed to garbage-collect allocated limit ranges")
	}
}

// poolStatus computes the figures and conditions of pool p, whose root
// tenant's release is hr. A condition keeps its transition time while its
// status does not change.
func (r *Reconciler) poolStatus(hr *helmv2.HelmRelease, p *Pool, snap *reservationSnapshot) *reservation.PoolStatus {
	// Pools are kept per resource: a member counts here only for the
	// resources it draws from this pool, not for those a nearer tenant
	// declares.
	reserved := corev1.ResourceList{}
	for name, members := range p.members {
		for _, m := range members {
			if q, ok := snap.usedByNS[m][name]; ok {
				reserved = addResourceList(reserved, corev1.ResourceList{name: q})
			}
		}
	}
	var incomplete []string
	for _, m := range p.Members {
		incomplete = append(incomplete, snap.incompleteByNS[m]...)
	}
	status := &reservation.PoolStatus{
		Reserved:  fromCore(reserved),
		CarvedOut: fromCore(p.CarvedOut),
		Budget:    fromCore(p.Budget),
	}
	if prev, err := reservation.ReadPoolStatus(hr.Annotations); err == nil && prev != nil {
		status.Conditions = prev.Conditions
	}

	over := overcommitted(status)
	cond := metav1.Condition{Type: reservation.ConditionOvercommitted, Status: metav1.ConditionFalse, Reason: "WithinBudget", Message: "the pool fits its budget"}
	if len(over) > 0 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = "BudgetExceeded"
		cond.Message = "reserved and carved out exceed the budget by " + summarize(over)
	}
	meta.SetStatusCondition(&status.Conditions, cond)

	cond = metav1.Condition{Type: reservation.ConditionReservationIncomplete, Status: metav1.ConditionFalse, Reason: "AllEvaluated", Message: "every application in the pool evaluates"}
	if len(incomplete) > 0 {
		sort.Strings(incomplete)
		cond.Status = metav1.ConditionTrue
		cond.Reason = "NotEvaluated"
		cond.Message = incompleteMessage(incomplete)
	}
	meta.SetStatusCondition(&status.Conditions, cond)
	return status
}

// maxIncompleteListed caps how many applications the ReservationIncomplete
// message names, so that a whole kind failing in a large pool cannot push
// the pool status past reservation.MaxAnnotationSize.
const maxIncompleteListed = 10

func incompleteMessage(incomplete []string) string {
	if len(incomplete) <= maxIncompleteListed {
		return strings.Join(incomplete, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(incomplete[:maxIncompleteListed], "; "), len(incomplete)-maxIncompleteListed)
}

// overcommitted returns, for every key the budget bounds, how far what the
// pool reserves plus what its sub-tenants carved out exceeds it. A pool can
// get there although the gate checks every write: a parent lowers its quota
// below its sub-tenants' slices, or a re-evaluation raises what applications
// reserve.
func overcommitted(s *reservation.PoolStatus) reservation.ResourceList {
	over := reservation.ResourceList{}
	for k, budget := range s.Budget {
		total := s.Reserved[k].DeepCopy()
		total.Add(s.CarvedOut[k])
		total.Sub(budget)
		if total.Sign() > 0 {
			over[k] = total
		}
	}
	return over
}

// clearPoolStatuses removes the pool status from every tenant release that
// carries one, so that turning the oracle off does not leave a figure
// frozen in Tenant.status. It writes nothing on a cluster that never had the
// oracle on.
func (r *Reconciler) clearPoolStatuses(ctx context.Context) error {
	list := &helmv2.HelmReleaseList{}
	if err := r.List(ctx, list, client.MatchingLabels{appsv1alpha1.ApplicationKindLabel: tenantKind}); err != nil {
		return err
	}
	for i := range list.Items {
		if err := r.patchAnnotation(ctx, &list.Items[i], reservation.PoolAnnotation, nil); err != nil {
			return err
		}
	}
	return nil
}

// logPatchError logs a failed annotation write. A conflict means the release
// moved since it was read, which is routine on releases helm-controller
// keeps writing: the next sweep reads it again and retries.
func logPatchError(logger logr.Logger, err error, msg string, kv ...any) {
	if apierrors.IsConflict(err) {
		logger.V(1).Info(msg+"; retrying on the next sweep", append(kv, "error", err.Error())...)
		return
	}
	logger.Error(err, msg, kv...)
}

func helmReleaseValues(hr *helmv2.HelmRelease) []byte {
	if hr.Spec.Values == nil {
		return nil
	}
	return hr.Spec.Values.Raw
}

func toCore(rl reservation.ResourceList) corev1.ResourceList {
	if len(rl) == 0 {
		return nil
	}
	out := make(corev1.ResourceList, len(rl))
	for k, v := range rl {
		out[corev1.ResourceName(k)] = v.DeepCopy()
	}
	return out
}

func fromCore(rl corev1.ResourceList) reservation.ResourceList {
	out := make(reservation.ResourceList, len(rl))
	for k, v := range rl {
		out[string(k)] = v.DeepCopy()
	}
	return out
}

// addResourceList returns the per-resource sum of a and b.
func addResourceList(a, b corev1.ResourceList) corev1.ResourceList {
	out := make(corev1.ResourceList, max(len(a), len(b)))
	for k, v := range a {
		out[k] = v.DeepCopy()
	}
	for k, v := range b {
		cur, ok := out[k]
		if !ok {
			cur = resource.Quantity{Format: v.Format}
		}
		cur.Add(v)
		out[k] = cur
	}
	return out
}

func summarize(rl reservation.ResourceList) string {
	parts := make([]string, 0, len(rl))
	for _, k := range rl.Keys() {
		q := rl[k]
		parts = append(parts, q.String()+" "+k)
	}
	return strings.Join(parts, ", ")
}
