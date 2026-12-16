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

// Package tenantquota implements hierarchical (recursive) resource quotas for
// the Cozystack tenant tree. A tenant's declared quota is the budget for its
// whole sub-tree: a child tenant that declares its own quota carves a fixed
// slice out of its parent's budget, while a child without a quota shares the
// parent's remaining pool. This holds per resource: declaring one resource does
// not take a tenant out of its ancestors' pools of the others.
//
// The model and the "a label-selector spans many namespaces whose usage is
// aggregated for a shared budget" mechanism are adapted from OpenShift's
// ClusterResourceQuota controllers:
//   - github.com/openshift/api (quota/v1)
//   - github.com/openshift/library-go (pkg/quota/clusterquotamapping)
//   - github.com/openshift/cluster-policy-controller (pkg/quota/clusterquotareconciliation)
//   - github.com/openshift/apiserver-library-go (pkg/admission/quota/clusterresourcequota)
//
// Copyright Red Hat, Inc. and the OpenShift Authors; licensed under the Apache
// License, Version 2.0. Like those controllers, the per-namespace quota
// arithmetic is delegated to the upstream Kubernetes quota helpers
// (k8s.io/apiserver/pkg/quota/v1) rather than reimplemented.
package tenantquota

import (
	"slices"
	"sort"
	"strings"

	"gopkg.in/inf.v0"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	quota "k8s.io/apiserver/pkg/quota/v1"
)

// rootTenantNamespace is the namespace of the cluster's root tenant, which is
// its own parent in the hierarchy.
const rootTenantNamespace = "tenant-root"

// tenantNamespacePrefix is the common prefix of every tenant namespace.
const tenantNamespacePrefix = "tenant-"

// Tenant is a snapshot of one tenant in the hierarchy: the namespace it owns
// and its declared resourceQuotas. It draws each resource it does not declare
// from the pool of its nearest ancestor that declares that resource.
type Tenant struct {
	Namespace string
	Declared  corev1.ResourceList
}

// parentNamespace returns the namespace owned by the parent of the tenant that
// owns ns, or "" for the root tenant and non-tenant namespaces.
//
// The hierarchy is encoded in the namespace name by the tenant chart: a tenant
// "x" created in namespace P owns namespace computeTenantNamespace(P, x) — i.e.
// P + "-" + x, or "tenant-x" directly under root — so the parent namespace is
// recovered by stripping the trailing "-x" segment.
func parentNamespace(ns string) string {
	if ns == rootTenantNamespace || !strings.HasPrefix(ns, tenantNamespacePrefix) {
		return ""
	}
	segments := strings.Split(ns, "-")
	if len(segments) == 2 {
		return rootTenantNamespace
	}
	return strings.Join(segments[:len(segments)-1], "-")
}

// poolRootOf returns the namespace of the nearest ancestor tenant (inclusive of
// ns itself) that declares resource name — the "pool root" whose budget of it
// governs ns. It returns "" when no ancestor declares name.
func poolRootOf(ns string, name corev1.ResourceName, declaredByNS map[string]corev1.ResourceList) string {
	for cur := ns; cur != ""; cur = parentNamespace(cur) {
		if _, ok := declaredByNS[cur][name]; ok {
			return cur
		}
	}
	return ""
}

// Pool is a budget shared by a set of namespaces: for each resource, the pool
// root's own namespace plus every descendant whose nearest ancestor declaring
// that resource is the root. A sub-tenant declaring the resource is not a member
// for it, but its declared amount is carved out of this pool's budget.
type Pool struct {
	Root      string
	Budget    corev1.ResourceList // the root tenant's declared quota
	CarvedOut corev1.ResourceList // sum of bounded sub-tenant reservations charged here
	Available corev1.ResourceList // max(Budget-CarvedOut, 0), shared by Members
	Members   []string            // namespaces that draw from Available

	members map[corev1.ResourceName][]string // Members per resource
}

// ComputePools derives the pool structure for a snapshot of tenants. Each
// bounded tenant becomes a pool root; every namespace is assigned, per resource,
// to the pool of its nearest ancestor declaring it; each sub-tenant's declared
// amount is charged as a carve-out against the pool its parent draws it from.
func ComputePools(tenants []Tenant) map[string]*Pool {
	declaredByNS := make(map[string]corev1.ResourceList, len(tenants))
	allNS := make([]string, 0, len(tenants))
	for _, t := range tenants {
		allNS = append(allNS, t.Namespace)
		if len(t.Declared) > 0 {
			declaredByNS[t.Namespace] = t.Declared
		}
	}
	sort.Strings(allNS)

	pools := make(map[string]*Pool, len(declaredByNS))
	for ns, declared := range declaredByNS {
		pools[ns] = &Pool{
			Root:      ns,
			Budget:    declared.DeepCopy(),
			CarvedOut: corev1.ResourceList{},
			members:   map[corev1.ResourceName][]string{},
		}
	}

	// Membership: every namespace draws each resource from its nearest ancestor
	// declaring it (a bounded tenant's own namespace from its own pool).
	for _, ns := range allNS {
		drawn := map[corev1.ResourceName]bool{}
		for cur := ns; cur != ""; cur = parentNamespace(cur) {
			member := false
			for name := range declaredByNS[cur] {
				if !drawn[name] {
					drawn[name], member = true, true
					pools[cur].members[name] = append(pools[cur].members[name], ns)
				}
			}
			if member {
				pools[cur].Members = append(pools[cur].Members, ns)
			}
		}
	}

	// Carve-outs: a bounded sub-tenant reserves each declared amount out of the
	// pool its parent draws that resource from.
	for ns, declared := range declaredByNS {
		for name, amount := range declared {
			if parentPool := poolRootOf(parentNamespace(ns), name, declaredByNS); parentPool != "" {
				pools[parentPool].CarvedOut = quota.Add(pools[parentPool].CarvedOut, corev1.ResourceList{name: amount})
			}
		}
	}

	for _, p := range pools {
		// Restrict Available to the resources the budget actually bounds. A child
		// may carve out a resource its parent leaves unbounded (allowed at
		// admission); without this mask SubtractWithNonNegativeResult would
		// surface that resource as 0 — clamping the parent pool to zero of a
		// resource the parent never limited and blocking its workloads.
		p.Available = quota.Mask(quota.SubtractWithNonNegativeResult(p.Budget, p.CarvedOut), quota.ResourceNames(p.Budget))
		sort.Strings(p.Members)
	}
	return pools
}

// Overcommitted reports the resources whose carve-outs exceed the pool budget,
// i.e. where sub-tenants have collectively been promised more than the root
// tenant owns. This should be prevented at admission, but a parent quota that
// is lowered after children exist can still produce it, so the controller
// surfaces it.
//
// Only resources the budget actually constrains are considered: a child that
// bounds a resource its parent leaves unbounded is allowed at admission, and an
// unbounded budget can never be overcommitted, so such resources must not be
// reported here.
func (p *Pool) Overcommitted() corev1.ResourceList {
	over := quota.Subtract(p.CarvedOut, p.Budget)
	result := corev1.ResourceList{}
	for name, qty := range over {
		if _, bounded := p.Budget[name]; !bounded {
			continue
		}
		if qty.Sign() > 0 {
			result[name] = qty
		}
	}
	return result
}

// EnforcedHard computes the per-namespace ResourceQuota hard limit that keeps
// member namespace ns within its pool: the pool's available budget minus what
// every other member is currently using. Restricted to the resources the pool
// budget actually constrains.
//
// This realises the shared pool at runtime with plain per-namespace
// ResourceQuotas. It is eventually consistent: concurrent admission across
// members can briefly overshoot before the controller re-clamps — the trade-off
// OpenShift's reconciler has and closes with its admission plugin.
func (p *Pool) EnforcedHard(ns string, usedByNS map[string]corev1.ResourceList) corev1.ResourceList {
	othersUsed := corev1.ResourceList{}
	var drawn []corev1.ResourceName
	for name, members := range p.members {
		if !slices.Contains(members, ns) {
			continue
		}
		drawn = append(drawn, name)
		for _, member := range members {
			if used, ok := usedByNS[member][name]; ok && member != ns {
				othersUsed = quota.Add(othersUsed, corev1.ResourceList{name: used})
			}
		}
	}
	hard := quota.SubtractWithNonNegativeResult(p.Available, othersUsed)
	return quota.Mask(hard, drawn)
}

// ScaleResourceList returns rl scaled by percent (e.g. percent=120 grows every
// quantity by 20%). It is used to apply the temporary upgrade buffer that keeps
// pre-existing workloads admissible while operators right-size their quotas
// after this feature is rolled out.
func ScaleResourceList(rl corev1.ResourceList, percent int64) corev1.ResourceList {
	if percent == 100 || len(rl) == 0 {
		return rl.DeepCopy()
	}
	// percent/100 as a decimal: the product overflows the int64 milli-value
	// arithmetic byte budgets reach at about 70Ti, where it wrapped around to a
	// negative pool.
	ratio := inf.NewDec(percent, 2)
	out := make(corev1.ResourceList, len(rl))
	for name, qty := range rl {
		// Multiply into a fresh decimal: AsDec returns the input's own decimal
		// pointer for decimal-backed quantities, so an in-place Mul would rewrite
		// the caller's ResourceList.
		dec := new(inf.Dec).Mul(qty.AsDec(), ratio)
		// Keep the milli precision the previous milli-value arithmetic had: a
		// Quantity drops the exponent and serializes the bare mantissa, so a
		// sub-milli remainder (e.g. a 1000000001n cpu request leaving a 10-cpu
		// pool at 8.999999999) would otherwise scale to 10799999998800 instead
		// of 10799m.
		dec.Round(dec, 3, inf.RoundDown)
		out[name] = *resource.NewDecimalQuantity(*dec, qty.Format)
	}
	return out
}
