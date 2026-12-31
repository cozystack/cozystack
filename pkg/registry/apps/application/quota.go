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

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/internal/gpu/model"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/apis/apps/validation"
)

// rootTenantNamespace is the namespace of the cluster's root tenant. The root
// tenant is special-cased throughout the tenant hierarchy: it is its own parent
// and its HelmRelease lives in its own namespace.
const rootTenantNamespace = "tenant-root"

// resourceQuotasField is the tenant values key holding the declared quota, kept
// in sync with packages/apps/tenant/values.yaml (`resourceQuotas`).
const resourceQuotasField = "resourceQuotas"

// parseDeclaredQuotas extracts spec.resourceQuotas from a tenant values JSON
// blob. The quota keys are kept verbatim as the operator writes them (e.g.
// "cpu", "memory", "storage", "services.loadbalancers") — the shorthand
// vocabulary the parent and every child use — so they can be compared
// directly. The `cozy-lib.resources.flatten` expansion into
// limits.*/requests.* is a downstream rendering concern of the tenant chart and
// is intentionally not applied here. Keys that already carry a requests. or
// limits. prefix are not part of that vocabulary; see prefixedQuotaKey.
func parseDeclaredQuotas(raw []byte) (map[string]resource.Quantity, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	// Only the exact key counts, as in the chart: decoding into a struct field
	// would also match a key differing only in case and merge it in.
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode tenant values: %w", err)
	}
	var quotas map[string]resource.Quantity
	if declared, ok := values[resourceQuotasField]; ok {
		var entries map[string]json.RawMessage
		if err := json.Unmarshal(declared, &entries); err != nil {
			return nil, fmt.Errorf("decode tenant values: %w", err)
		}
		quotas = make(map[string]resource.Quantity, len(entries))
		for key, entry := range entries {
			// validateTenantGPUBudget carves these out of their owners, with
			// usage counted from release entries; no ResourceQuota reports
			// it, so they are not ordinary quotas.
			if model.IsGPUQuotaKey(corev1.ResourceName(key)) {
				continue
			}
			var amount resource.Quantity
			if err := json.Unmarshal(entry, &amount); err != nil {
				return nil, fmt.Errorf("decode tenant values: %w", err)
			}
			quotas[key] = amount
		}
	}
	// A negative amount would add to the budget its owner has left.
	for key, amount := range quotas {
		if amount.Sign() < 0 {
			return nil, fmt.Errorf("resourceQuotas[%s]: %s is negative", key, amount.String())
		}
	}
	return quotas, nil
}

// declaredQuotasFromHelmRelease reads resourceQuotas from a tenant HelmRelease's
// values. A tenant Application is stored as a HelmRelease whose Spec.Values is
// the verbatim Application spec (see ConvertApplicationToHelmRelease).
func declaredQuotasFromHelmRelease(hr *helmv2.HelmRelease) (map[string]resource.Quantity, error) {
	if hr.Spec.Values == nil {
		return nil, nil
	}
	return parseDeclaredQuotas(hr.Spec.Values.Raw)
}

// declaredQuotasByNamespace returns the declared quotas of every tenant, keyed by
// the namespace the tenant owns.
func (r *REST) declaredQuotasByNamespace(ctx context.Context) (map[string]map[string]resource.Quantity, error) {
	list := &helmv2.HelmReleaseList{}
	selector := labels.SelectorFromSet(labels.Set{
		ApplicationKindLabel:  r.kindName,
		ApplicationGroupLabel: r.gvk.Group,
	})
	if err := r.c.List(ctx, list, &client.ListOptions{LabelSelector: selector}); err != nil {
		return nil, err
	}

	declared := map[string]map[string]resource.Quantity{}
	for i := range list.Items {
		hr := &list.Items[i]
		name := strings.TrimPrefix(hr.Name, r.releaseConfig.Prefix)
		quotas, err := declaredQuotasFromHelmRelease(hr)
		if err != nil {
			// A malformed tenant must not block an unrelated tenant write; count
			// it as declaring nothing (the controller surfaces such tenants
			// separately).
			klog.Warningf("skipping tenant %s/%s with unparseable quotas: %v", hr.Namespace, hr.Name, err)
		}
		declared[r.computeTenantNamespace(hr.Namespace, name)] = quotas
	}
	return declared, nil
}

// quotaSectionPrefixes are the ResourceQuota sections that
// cozy-lib.resources.flatten prepends to every shorthand resourceQuotas key.
var quotaSectionPrefixes = []string{"requests.", "limits."}

// prefixedQuotaKey reports whether a resourceQuotas key already carries a
// requests. or limits. section prefix, and returns the shorthand key it names.
//
// resourceQuotas takes shorthand keys only, one budget per resource: the tenant
// chart adds the section itself, cozy-lib.resources.flatten rendering "cpu" as
// both limits.cpu and requests.cpu (the request scaled by the allocation
// ratio). A key that already carries a section is outside that contract. The
// chart prefixes it a second time, so it never sets the quota the operator
// meant, yet admission would read it as a budget of its own and compare it
// apart from the shorthand key it aliases.
func prefixedQuotaKey(key string) (string, bool) {
	for _, prefix := range quotaSectionPrefixes {
		if short, ok := strings.CutPrefix(key, prefix); ok && short != "" {
			return short, true
		}
	}
	return key, false
}

// validateTenantResourceQuotas enforces hierarchical quota allocation for Tenant
// Applications at declaration time. Each resource a child tenant declares is
// "carved out" of the remaining quota of its owner, the nearest ancestor that
// declares that resource, and may not exceed it:
//
//	child[r] <= owner[r] - sum(other reservations charged to owner)[r]
//
// A resource the child does not declare is not checked here — the child shares
// the owner's pool of it rather than reserving a fixed slice (runtime
// enforcement of that shared pool is the tenant quota controller's job). A
// resource no ancestor declares is not constrained at this layer.
//
// This is the deterministic, declaration-time gate against quota escalation
// ("a tenant must not, via quota, claim more space than it was allocated"). It
// runs inside the aggregated apiserver where Tenant writes are served, with full
// client access to the parent and sibling HelmReleases.
func (r *REST) validateTenantResourceQuotas(ctx context.Context, app *appsv1alpha1.Application) field.ErrorList {
	allErrs := field.ErrorList{}
	if r.kindName != validation.TenantKind {
		return allErrs
	}
	fldPath := field.NewPath("spec").Child(resourceQuotasField)

	var raw []byte
	if app.Spec != nil {
		raw = app.Spec.Raw
	}
	childQuota, err := parseDeclaredQuotas(raw)
	if err != nil {
		return append(allErrs, field.Invalid(fldPath, "", err.Error()))
	}
	if len(childQuota) == 0 {
		// Unbounded child: shares the parent pool, allowed at declaration time.
		return allErrs
	}

	// resourceQuotas takes shorthand keys only. A prefixed key aliases the
	// shorthand one, so comparing it verbatim would let it slip past its
	// ancestors' bound. A tenant stored before this refusal keeps its key and is
	// read verbatim below, as the tenant quota controller reads it: the key
	// declares no budget of the shorthand resource, so the tenant stays in its
	// parent's pool and its usage is counted there.
	for _, res := range sortedQuotaKeys(childQuota) {
		if short, prefixed := prefixedQuotaKey(res); prefixed {
			allErrs = append(allErrs, field.Invalid(fldPath.Key(res), res,
				fmt.Sprintf("use the key %q instead: the tenant quota sets one budget per resource and applies it to both requests and limits", short)))
		}
	}
	if len(allErrs) > 0 {
		return allErrs
	}

	declared, err := r.declaredQuotasByNamespace(ctx)
	if err != nil {
		return append(allErrs, field.InternalError(fldPath, err))
	}
	// The incoming declaration replaces the stored one, so that the child's
	// sub-tree draws what the child declares from the child.
	childNamespace := r.computeTenantNamespace(app.Namespace, app.Name)
	declared[childNamespace] = childQuota

	for _, res := range sortedQuotaKeys(childQuota) {
		owner := r.poolRootOf(r.parentNamespaceOf(childNamespace), res, declared)
		if owner == "" {
			continue
		}
		want := childQuota[res]
		parentLimit := declared[owner][res]
		var allocated resource.Quantity
		for ns, quotas := range declared {
			if amount, ok := quotas[res]; ok && ns != childNamespace && r.poolRootOf(r.parentNamespaceOf(ns), res, declared) == owner {
				allocated.Add(amount)
			}
		}

		// Current usage of the owner's pool (its own namespace plus the
		// descendants drawing res from it). Counting it keeps the invariant — a
		// sub-tree may never, via quota, be promised more than its root owns —
		// holding at declaration time: without it an owner already using most
		// of its budget could still carve a full-budget child and the two would
		// collectively exceed the root. This is best-effort (a snapshot;
		// concurrent writes can briefly overshoot and already-running pods are
		// never evicted) — the tenant-quota controller is the runtime backstop.
		poolUsed, err := r.parentPoolUsage(ctx, owner, res, declared)
		if err != nil {
			return append(allErrs, field.InternalError(fldPath, err))
		}
		used := poolUsed[usageKey(res)]
		remaining := parentLimit.DeepCopy()
		remaining.Sub(allocated)
		remaining.Sub(used)
		if want.Cmp(remaining) > 0 {
			allErrs = append(allErrs, field.Forbidden(fldPath.Key(res),
				fmt.Sprintf("requested %s exceeds the remaining %q quota of %s of the tenant owning namespace %s (it allows %s, %s already allocated to other sub-tenants, %s currently in use by its pool); a tenant may not be granted more quota than its nearest ancestor bounding a resource has left",
					want.String(), res, remaining.String(), owner, parentLimit.String(), allocated.String(), used.String())))
		}
	}
	return allErrs
}

// addQuotas adds src into dst in place, per resource key.
func addQuotas(dst, src map[string]resource.Quantity) {
	for k, v := range src {
		if cur, ok := dst[k]; ok {
			cur.Add(v)
			dst[k] = cur
		} else {
			dst[k] = v.DeepCopy()
		}
	}
}

// sortedQuotaKeys returns the resource keys of a quota map in a deterministic
// order so that admission error messages are stable.
func sortedQuotaKeys(q map[string]resource.Quantity) []string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// rawQuotaKeys are the shorthand resourceQuotas keys that the tenant chart emits
// verbatim as ResourceQuota hard keys (no limits./requests. prefix). Kept in
// sync with cozy-lib.resources.flattenResource ($rawQuotaKeys).
var rawQuotaKeys = map[string]struct{}{
	"pods":                   {},
	"services":               {},
	"services.loadbalancers": {},
	"services.nodeports":     {},
	"services.clusterip":     {},
	"configmaps":             {},
	"secrets":                {},
	"persistentvolumeclaims": {},
	"replicationcontrollers": {},
	"resourcequotas":         {},
}

// limitCountedKeys are the shorthand keys whose usage the ResourceQuota pod
// evaluator reports under limits.*. For every other resource it counts only
// requests.*, so limits.<extended resource> or limits.hugepages-* never carries
// usage even though the chart renders it.
var limitCountedKeys = map[string]struct{}{
	"cpu":               {},
	"memory":            {},
	"ephemeral-storage": {},
}

// usageKey maps a shorthand resourceQuotas key (the vocabulary admission works
// in) to the rendered ResourceQuota key whose status.used carries its usage.
// cozy-lib.resources.flatten renders a shorthand key both as limits.<key> and as
// requests.<key>; usage is read from whichever of the two the quota controller
// counts. For cpu, memory and ephemeral-storage that is the limit side, which
// holds the operator's declared amount whatever allocation ratio scales the
// request side. Every other resource is counted only on the request side, where
// flatten applies no ratio, so requests.<key> holds the declared amount too.
// This lets admission read a tenant's current usage from its rendered
// ResourceQuota.status.used without replicating the chart's ratio math.
//
//	cpu, memory, ephemeral-storage                   -> "limits.<key>"
//	storage                                          -> "requests.storage" (no hard limits.storage)
//	pods, services, services.loadbalancers, ...      -> "<key>" (verbatim)
//	extended resources, hugepages-<size>, ...        -> "requests.<key>"
func usageKey(raw string) string {
	if _, ok := rawQuotaKeys[raw]; ok {
		return raw
	}
	if _, ok := limitCountedKeys[raw]; ok {
		return "limits." + raw
	}
	return "requests." + raw
}

// parentNamespaceOf returns the namespace owned by the parent of the tenant that
// owns ns, or "" for the root tenant and non-tenant namespaces. It mirrors
// tenantquota.parentNamespace / the inverse of computeTenantNamespace: the
// hierarchy is encoded in the namespace name, so the parent is recovered by
// stripping the trailing "-<name>" segment.
func (r *REST) parentNamespaceOf(ns string) string {
	if ns == rootTenantNamespace || !strings.HasPrefix(ns, r.releaseConfig.Prefix) {
		return ""
	}
	segments := strings.Split(ns, "-")
	if len(segments) == 2 {
		return rootTenantNamespace
	}
	return strings.Join(segments[:len(segments)-1], "-")
}

// poolRootOf returns the nearest ancestor namespace (inclusive of ns) that
// declares resource res, or "" when none does. That ancestor is the pool root
// governing res in ns.
func (r *REST) poolRootOf(ns, res string, declared map[string]map[string]resource.Quantity) string {
	for cur := ns; cur != ""; cur = r.parentNamespaceOf(cur) {
		if _, ok := declared[cur][res]; ok {
			return cur
		}
	}
	return ""
}

// parentPoolUsage sums the current usage of the pool of res rooted at parentNS:
// the parent's own namespace plus every descendant whose nearest ancestor
// declaring res is parentNS. Sub-tenants declaring res are excluded — their
// reservations are already charged as carve-outs. Usage is read from each
// member's ResourceQuota.status.used, taking a per-resource max within a
// namespace to avoid double-counting the chart-rendered and controller-allocated
// quotas, and is keyed in the rendered quota key space (see usageKey).
func (r *REST) parentPoolUsage(ctx context.Context, parentNS, res string, declared map[string]map[string]resource.Quantity) (map[string]resource.Quantity, error) {
	members := map[string]bool{parentNS: true}
	for ns := range declared {
		if r.poolRootOf(ns, res, declared) == parentNS {
			members[ns] = true
		}
	}

	perNamespace := map[string]map[string]resource.Quantity{}
	for ns := range members {
		quotas := &corev1.ResourceQuotaList{}
		// Direct (uncached), namespace-scoped read: the aggregated apiserver
		// must not spin up a cluster-wide ResourceQuota informer just for
		// admission, so this goes through the watch client (r.w) rather than the
		// cached r.c, and is scoped to the handful of pool-member namespaces.
		if err := r.w.List(ctx, quotas, client.InNamespace(ns)); err != nil {
			return nil, err
		}
		for i := range quotas.Items {
			rq := &quotas.Items[i]
			perNamespace[ns] = maxQuotas(perNamespace[ns], resourceListToQuotas(rq.Status.Used))
		}
	}

	total := map[string]resource.Quantity{}
	for _, used := range perNamespace {
		addQuotas(total, used)
	}
	return total, nil
}

// resourceListToQuotas converts a corev1.ResourceList to the string-keyed quota
// map the admission arithmetic uses.
func resourceListToQuotas(rl corev1.ResourceList) map[string]resource.Quantity {
	out := make(map[string]resource.Quantity, len(rl))
	for k, v := range rl {
		out[string(k)] = v
	}
	return out
}

// maxQuotas returns the per-resource maximum of dst and src as a new map.
// Multiple ResourceQuotas in one namespace each report the same usage, so usage
// is merged with a max (not a sum) to avoid double counting.
func maxQuotas(dst, src map[string]resource.Quantity) map[string]resource.Quantity {
	out := map[string]resource.Quantity{}
	for k, v := range dst {
		out[k] = v.DeepCopy()
	}
	for k, v := range src {
		if cur, ok := out[k]; !ok || v.Cmp(cur) > 0 {
			out[k] = v.DeepCopy()
		}
	}
	return out
}
