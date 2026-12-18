// SPDX-License-Identifier: Apache-2.0

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
	"github.com/cozystack/cozystack/internal/quota"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

const gpuResidualClass = "*"

// The tenant chart's quota and the quota controller's own, which the quota
// controller identifies by these names.
const (
	tenantChartQuotaName      = "tenant-quota"
	tenantQuotaManagedByLabel = "quota.cozystack.io/managed-by"
	tenantQuotaManagedByValue = "tenant-quota-controller"
)

type gpuSnapshotChanged struct{}

func (*gpuSnapshotChanged) Error() string { return "application snapshot changed" }

type gpuQuotaSnapshot struct {
	problem     quota.GPUProblem
	nodes       map[string]int
	unowned     bool
	rootMissing bool
}

type gpuQuotaWrite struct {
	kind      string
	key       client.ObjectKey
	namespace string
	raw       []byte
	oldRaw    []byte
	saved     *helmv2.HelmRelease
}

func gpuUnavailable() error {
	return &quota.UnavailableState{Cause: fmt.Errorf("required GPU reservation state is unavailable")}
}

func gpuDeclarations(raw []byte) (map[string]resource.Quantity, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, err
	}
	var entries map[string]json.RawMessage
	if v, ok := values[resourceQuotasField]; ok {
		if err := json.Unmarshal(v, &entries); err != nil {
			return nil, err
		}
	}
	out := map[string]resource.Quantity{}
	for key, raw := range entries {
		if !model.IsGPUQuotaKey(corev1.ResourceName(key)) {
			continue
		}
		if _, ok := model.ParseQuotaKey(corev1.ResourceName(key)); !ok {
			return nil, fmt.Errorf("invalid GPU quota key")
		}
		if string(raw) == "null" {
			return nil, fmt.Errorf("invalid GPU quota quantity")
		}
		var q resource.Quantity
		if err := json.Unmarshal(raw, &q); err != nil || q.Sign() < 0 {
			return nil, fmt.Errorf("invalid GPU quota quantity")
		}
		out[key] = q
	}
	return out, nil
}

func gpuRaw(hr *helmv2.HelmRelease) []byte {
	if hr == nil || hr.Spec.Values == nil {
		return nil
	}
	return hr.Spec.Values.Raw
}

func (r *REST) gpuSnapshot(ctx context.Context, reader client.Reader, namespace string, classes []string, write *gpuQuotaWrite, prospective bool) (gpuQuotaSnapshot, error) {
	// HelmRelease is the only reservation source; one API List avoids per-kind views.
	list := &helmv2.HelmReleaseList{}
	if reader == nil {
		return gpuQuotaSnapshot{}, gpuUnavailable()
	}
	if err := reader.List(ctx, list, client.MatchingLabels{ApplicationGroupLabel: appsv1alpha1.GroupName}); err != nil {
		return gpuQuotaSnapshot{}, gpuUnavailable()
	}
	state, err := r.gpuSnapshotFromList(list, namespace, classes, write, prospective)
	if err == nil && state.unowned {
		err = checkGPUOwnerEvidence(ctx, reader, namespace, state.rootMissing)
	}
	return state, err
}

func checkGPUOwnerEvidence(ctx context.Context, reader client.Reader, namespace string, rootMissing bool) error {
	list := &corev1.ResourceQuotaList{}
	if err := reader.List(ctx, list); err != nil {
		return gpuUnavailable()
	}
	if list.Continue != "" || list.RemainingItemCount != nil && *list.RemainingItemCount > 0 {
		return gpuUnavailable()
	}
	for _, rq := range list.Items {
		if rq.Namespace != namespace && !rootMissing {
			continue
		}
		// Native enforcement establishes missing ownership, never GPU capacity.
		if len(rq.Spec.Hard) > 0 && (rq.Name == tenantChartQuotaName || rq.Labels[tenantQuotaManagedByLabel] == tenantQuotaManagedByValue) {
			return gpuUnavailable()
		}
	}
	return nil
}

func (r *REST) gpuSnapshotFromList(list *helmv2.HelmReleaseList, namespace string, classes []string, write *gpuQuotaWrite, prospective bool) (gpuQuotaSnapshot, error) {
	out := gpuQuotaSnapshot{nodes: map[string]int{}}
	known := map[string]bool{gpuResidualClass: true}
	for _, c := range classes {
		if c != "" {
			known[c] = true
		}
	}
	if list.Continue != "" || list.RemainingItemCount != nil && *list.RemainingItemCount > 0 {
		return out, gpuUnavailable()
	}
	if write != nil && write.saved != nil && (client.ObjectKeyFromObject(write.saved) != write.key || write.saved.Labels[ApplicationKindLabel] != write.kind) {
		return out, gpuUnavailable()
	}

	tenants := map[string]*helmv2.HelmRelease{}
	releases := make([]*helmv2.HelmRelease, 0, len(list.Items)+1)
	found := false
	for i := range list.Items {
		hr := list.Items[i].DeepCopy()
		if write != nil && client.ObjectKeyFromObject(hr) == write.key {
			found = true
			if write.saved != nil && (hr.UID != write.saved.UID || hr.ResourceVersion != write.saved.ResourceVersion) {
				return out, &gpuSnapshotChanged{}
			}
			if prospective {
				continue
			}
			if write.saved != nil {
				hr = write.saved.DeepCopy()
			} else {
				hr.Spec.Values = &apiextv1.JSON{Raw: append([]byte(nil), write.oldRaw...)}
			}
		}
		releases = append(releases, hr)
	}
	if write != nil {
		if write.saved != nil && !found {
			return out, &gpuSnapshotChanged{}
		}
		if prospective || !found && (write.oldRaw != nil || write.kind == "Tenant") {
			raw := write.oldRaw
			if raw == nil {
				raw = []byte(`{}`)
			}
			if prospective {
				raw = write.raw
			}
			hr := &helmv2.HelmRelease{}
			hr.Name, hr.Namespace = write.key.Name, write.key.Namespace
			hr.Labels = map[string]string{ApplicationKindLabel: write.kind, ApplicationGroupLabel: appsv1alpha1.GroupName}
			hr.Spec.Values = &apiextv1.JSON{Raw: append([]byte(nil), raw...)}
			releases = append(releases, hr)
		}
	}
	for _, hr := range releases {
		// Outside the tenant- namespaces only a release in the namespace "tenant"
		// maps into the tree: computeTenantNamespace turns it into tenant-<name>.
		if strings.HasPrefix(namespace, tenantReleasePrefix) && !strings.HasPrefix(hr.Namespace, tenantReleasePrefix) && hr.Namespace != strings.TrimSuffix(tenantReleasePrefix, "-") {
			continue
		}
		if hr.Labels[ApplicationKindLabel] != "Tenant" {
			continue
		}
		if !strings.HasPrefix(hr.Name, tenantReleasePrefix) {
			return out, gpuUnavailable()
		}
		owned := r.computeTenantNamespace(hr.Namespace, strings.TrimPrefix(hr.Name, tenantReleasePrefix))
		if owned == rootTenantNamespace && hr.Namespace != rootTenantNamespace {
			return out, gpuUnavailable()
		}
		if _, exists := tenants[owned]; exists {
			return out, gpuUnavailable()
		}
		tenants[owned] = hr
	}
	if write != nil && write.kind == "Tenant" {
		namespace = write.namespace
	}
	if tenants[namespace] == nil && (namespace == rootTenantNamespace || !strings.HasPrefix(namespace, tenantReleasePrefix)) {
		if write != nil && write.kind == "Tenant" {
			return out, gpuUnavailable()
		}
		out.unowned, out.rootMissing = true, tenants[rootTenantNamespace] == nil
		for ns, hr := range tenants {
			if hr.Namespace == namespace || out.rootMissing && strings.HasPrefix(ns, tenantReleasePrefix) {
				return out, gpuUnavailable()
			}
		}
		out.problem = quota.GPUProblem{Nodes: []quota.GPUNode{{Parent: -1}}}
		for class := range known {
			out.problem.Classes = append(out.problem.Classes, class)
		}
		sort.Strings(out.problem.Classes)
		out.nodes[namespace] = 0
		return out, nil
	}
	orphans := rebuildGPUOrphans(tenants, releases)
	if tenants[namespace] == nil {
		return out, gpuUnavailable()
	}
	root, child := namespace, ""
	seen := map[string]bool{}
	for root != rootTenantNamespace {
		if seen[root] {
			return out, gpuUnavailable()
		}
		seen[root] = true
		if orphans[root] {
			return out, &orphanedTenant{namespace: root, release: orphanRelease(tenants[child], root, releases, write)}
		}
		parent := tenants[root].Namespace
		if tenants[parent] == nil {
			return out, gpuUnavailable()
		}
		root, child = parent, root
	}
	names := []string{}
	for ns := range tenants {
		cur := ns
		visited := map[string]bool{}
		for cur != root && tenants[cur] != nil && !visited[cur] {
			visited[cur] = true
			cur = tenants[cur].Namespace
		}
		if cur == root {
			names = append(names, ns)
		}
	}
	sort.Strings(names)
	for i, ns := range names {
		out.nodes[ns] = i
	}
	for _, ns := range names {
		hr := tenants[ns]
		node := quota.GPUNode{Parent: -1, Earmarks: map[string]resource.Quantity{}, Demand: map[string]resource.Quantity{}}
		if ns != root {
			var ok bool
			node.Parent, ok = out.nodes[hr.Namespace]
			if !ok {
				return out, gpuUnavailable()
			}
		}
		declared, err := gpuDeclarations(gpuRaw(hr))
		if err != nil {
			return out, gpuUnavailable()
		}
		for key, q := range declared {
			parsed, _ := model.ParseQuotaKey(corev1.ResourceName(key))
			if parsed.Total {
				copy := q.DeepCopy()
				node.Total = &copy
			} else {
				node.Earmarks[parsed.Class] = q
				known[parsed.Class] = true
			}
		}
		out.problem.Nodes = append(out.problem.Nodes, node)
	}
	for _, hr := range releases {
		kind := hr.Labels[ApplicationKindLabel]
		if kind != "Tenant" && kind != vmInstanceKind && kind != kubernetesNodesKind {
			continue
		}
		index, relevant := out.nodes[hr.Namespace]
		if !relevant {
			if tenants[hr.Namespace] == nil && (strings.HasPrefix(hr.Namespace, root+"-") || root == rootTenantNamespace && strings.HasPrefix(hr.Namespace, tenantReleasePrefix)) {
				return out, gpuUnavailable()
			}
			continue
		}

		if kind != vmInstanceKind && kind != kubernetesNodesKind {
			continue
		}
		demand, err := gpuDemand(kind, gpuRaw(hr))
		if err != nil && rawGPUEntriesOnly(gpuRaw(hr)) {
			// Raw names reserve nothing under a GPU budget.
			continue
		}
		if err != nil {
			return out, gpuUnavailable()
		}
		for key, n := range demand {
			parsed, ok := model.ParseQuotaKey(corev1.ResourceName(key))
			if !ok || parsed.Total {
				continue
			}
			known[parsed.Class] = true
			q := out.problem.Nodes[index].Demand[parsed.Class]
			q.Add(n)
			out.problem.Nodes[index].Demand[parsed.Class] = q
		}
	}
	for class := range known {
		out.problem.Classes = append(out.problem.Classes, class)
	}
	sort.Strings(out.problem.Classes)
	return out, nil
}

// rebuildGPUOrphans adds a parent-only node for every tenant namespace that
// has no tenant HelmRelease while a tenant or a GPU reservation still sits in
// it, deriving its parent from the namespace name. The node carries no
// budget, so the subtree's demand stays charged to the shared ancestors; the
// returned set holds the rebuilt namespaces.
func rebuildGPUOrphans(tenants map[string]*helmv2.HelmRelease, releases []*helmv2.HelmRelease) map[string]bool {
	orphans := map[string]bool{}
	missing := func(ns string) bool {
		return ns != rootTenantNamespace && strings.HasPrefix(ns, tenantReleasePrefix) && tenants[ns] == nil
	}
	rebuild := func(ns string) {
		for ; missing(ns); ns = tenantParentNamespace(ns) {
			parent := tenantParentNamespace(ns)
			stem := strings.TrimPrefix(ns, parent+"-")
			if parent == rootTenantNamespace {
				stem = strings.TrimPrefix(ns, tenantReleasePrefix)
			}
			hr := &helmv2.HelmRelease{}
			hr.Name, hr.Namespace = tenantReleasePrefix+stem, parent
			hr.Labels = map[string]string{ApplicationKindLabel: "Tenant", ApplicationGroupLabel: appsv1alpha1.GroupName}
			tenants[ns], orphans[ns] = hr, true
		}
	}
	names := make([]string, 0, len(tenants))
	for ns := range tenants {
		names = append(names, ns)
	}
	sort.Strings(names)
	for _, ns := range names {
		hr := tenants[ns]
		rebuild(hr.Namespace)
	}
	for _, hr := range releases {
		if k := hr.Labels[ApplicationKindLabel]; k == vmInstanceKind || k == kubernetesNodesKind {
			rebuild(hr.Namespace)
		}
	}
	return orphans
}

// orphanRelease names a real release the writer can act on: the child on the
// writer's own chain, or, when the writer sits in the rebuilt namespace itself,
// its own release, else a leftover release of its own subtree. It never names
// a release outside the writer's chain or subtree.
func orphanRelease(child *helmv2.HelmRelease, orphan string, releases []*helmv2.HelmRelease, write *gpuQuotaWrite) string {
	if child != nil {
		return child.Namespace + "/" + child.Name
	}
	if write != nil && (write.namespace == orphan || strings.HasPrefix(write.namespace, orphan+"-")) {
		return write.key.Namespace + "/" + write.key.Name
	}
	best := ""
	for _, hr := range releases {
		if hr.Namespace == orphan || strings.HasPrefix(hr.Namespace, orphan+"-") {
			if name := hr.Namespace + "/" + hr.Name; best == "" || name < best {
				best = name
			}
		}
	}
	return best
}

// GPURemainingBudget captures a direct server-side reservation view once per list.
func GPURemainingBudget(reader client.Reader) func(context.Context, string, []string) (func(string) (int64, bool, error), error) {
	return func(ctx context.Context, namespace string, classes []string) (func(string) (int64, bool, error), error) {
		r := &REST{}
		state, err := r.gpuSnapshot(ctx, reader, namespace, classes, nil, false)
		if err != nil {
			return nil, err
		}
		return func(class string) (int64, bool, error) {
			if !containsGPUClass(state.problem.Classes, class) {
				return 0, false, gpuUnavailable()
			}
			h, err := quota.GPUHeadroom(state.problem, state.nodes[namespace], class)
			if err != nil {
				return 0, false, err
			}
			remaining := h.RemainingBudget()
			if remaining == nil {
				return 0, false, nil
			}
			return *remaining, true, nil
		}, nil
	}
}

func containsGPUClass(classes []string, class string) bool {
	i := sort.SearchStrings(classes, class)
	return i < len(classes) && classes[i] == class
}

func (r *REST) gpuWriteError(write gpuQuotaWrite, cause error) error {
	var changed *gpuSnapshotChanged
	if errors.As(cause, &changed) {
		return apierrors.NewConflict(r.gvr.GroupResource(), strings.TrimPrefix(write.key.Name, r.releaseConfig.Prefix), fmt.Errorf("the application changed during GPU budget computation"))
	}
	return apierrors.NewInternalError(errors.New("GPU budget computation unavailable"))
}

// gpuWriteNamespace is the pool a write changes: the tenant a Tenant write
// declares, or the namespace an application reserves in.
func (r *REST) gpuWriteNamespace(write gpuQuotaWrite) string {
	if write.kind == "Tenant" {
		return r.computeTenantNamespace(write.namespace, strings.TrimPrefix(write.key.Name, tenantReleasePrefix))
	}
	return write.namespace
}

// gpuWriteComponents narrows both views to the pools that can constrain the
// write, rooted where the old or the new view first declares a budget on the
// written pool's chain, so state elsewhere in the tree cannot decide it.
// bounded is false when neither view declares one on that chain. names maps
// the nodes of nextPart to their namespaces.
func gpuWriteComponents(old, next gpuQuotaSnapshot, namespace string) (oldPart, nextPart quota.GPUProblem, hasOld, bounded bool, partNames map[int]string) {
	names := make(map[int]string, len(next.nodes))
	for ns, i := range next.nodes {
		names[i] = ns
	}
	nextIndex, ok := next.nodes[namespace]
	if !ok {
		return old.problem, next.problem, len(old.problem.Nodes) > 0, true, names
	}
	depth := func(i int) int {
		d := 0
		for ; next.problem.Nodes[i].Parent >= 0; i = next.problem.Nodes[i].Parent {
			d++
		}
		return d
	}
	top := quota.GPUComponentTop(next.problem, nextIndex)
	if oldIndex, ok := old.nodes[namespace]; ok && len(old.problem.Nodes) > 0 {
		if oldTop := quota.GPUComponentTop(old.problem, oldIndex); oldTop >= 0 {
			for ns, i := range old.nodes {
				candidate, inNext := next.nodes[ns]
				if i == oldTop && inNext && (top < 0 || depth(candidate) < depth(top)) {
					top = candidate
				}
			}
		}
	}
	if top < 0 {
		return quota.GPUProblem{}, quota.GPUProblem{}, false, false, nil
	}
	nextPart, remap := quota.GPUComponent(next.problem, top)
	partNames = make(map[int]string, len(remap))
	for i, j := range remap {
		partNames[j] = names[i]
	}
	if oldTop, ok := old.nodes[names[top]]; ok && len(old.problem.Nodes) > 0 {
		oldPart, _ = quota.GPUComponent(old.problem, oldTop)
		hasOld = true
	}
	return oldPart, nextPart, hasOld, true, partNames
}

func (r *REST) checkGPUWrite(ctx context.Context, write gpuQuotaWrite, path *field.Path) (field.ErrorList, error) {
	list := &helmv2.HelmReleaseList{}
	if r.w == nil {
		return nil, r.gpuWriteError(write, gpuUnavailable())
	}
	if err := r.w.List(ctx, list, client.MatchingLabels{ApplicationGroupLabel: appsv1alpha1.GroupName}); err != nil {
		return nil, r.gpuWriteError(write, gpuUnavailable())
	}
	next, err := r.gpuSnapshotFromList(list, write.namespace, nil, &write, true)
	var orphan *orphanedTenant
	if errors.As(err, &orphan) {
		return nil, orphanRefusalIn(write.namespace, orphan)
	}
	if err != nil {
		return nil, r.gpuWriteError(write, err)
	}
	if next.unowned {
		if err := checkGPUOwnerEvidence(ctx, r.w, write.namespace, next.rootMissing); err != nil {
			return nil, r.gpuWriteError(write, err)
		}
	}
	if _, err := quota.CheckGPU(next.problem); err != nil {
		return nil, r.gpuWriteError(write, &quota.UnavailableState{Cause: err})
	}
	old, oldErr := r.gpuSnapshotFromList(list, write.namespace, nil, &write, false)
	if oldErr != nil {
		var changed *gpuSnapshotChanged
		if errors.As(oldErr, &changed) {
			return nil, r.gpuWriteError(write, oldErr)
		}
		old = gpuQuotaSnapshot{}
	}
	oldPart, nextPart, hasOld, bounded, names := gpuWriteComponents(old, next, r.gpuWriteNamespace(write))
	if !bounded {
		return nil, nil
	}
	if !hasOld {
		// Unreadable or absent saved values carry no debt to repair, so the
		// incoming values must fit on their own.
		fits, err := quota.CheckGPU(nextPart)
		if err != nil {
			return nil, r.gpuWriteError(write, &quota.UnavailableState{Cause: err})
		}
		if !fits {
			return r.gpuBudgetRefusal(nil, nextPart, names, write, path)
		}
		return nil, nil
	}
	known := map[string]bool{}
	for _, p := range []quota.GPUProblem{oldPart, nextPart} {
		for _, c := range p.Classes {
			known[c] = true
		}
	}
	classes := make([]string, 0, len(known))
	for c := range known {
		classes = append(classes, c)
	}
	sort.Strings(classes)
	oldPart.Classes = classes
	nextPart.Classes = classes
	decision, err := quota.CheckGPUTransition(oldPart, nextPart)
	var unsupported *quota.UnsupportedDebtTransition
	if errors.As(err, &unsupported) {
		return r.gpuDebtRefusal(oldPart, names, write, path)
	}
	if err != nil {
		return nil, r.gpuWriteError(write, err)
	}
	switch decision {
	case quota.Allowed:
		return nil, nil
	case quota.QuotaDenied:
		return r.gpuBudgetRefusal(&oldPart, nextPart, names, write, path)
	default:
		return nil, r.gpuWriteError(write, gpuUnavailable())
	}
}

// explainGPUDenial is quota.ExplainGPUDenial, replaceable in tests. It runs
// only after the decision refused the write, so it cannot admit one.
var explainGPUDenial = quota.ExplainGPUDenial

// gpuDebtRefusal refuses a change the debt rules cannot decide inside a pool
// already over a budget. It names that budget rather than the change, which
// may well lower what the pool holds.
func (r *REST) gpuDebtRefusal(old quota.GPUProblem, names map[int]string, write gpuQuotaWrite, path *field.Path) (field.ErrorList, error) {
	node := gpuNodeOf(names, r.gpuWriteNamespace(write))
	v, ok := explainGPUDenial(nil, old, node)
	if !ok {
		return nil, apierrors.NewInternalError(fmt.Errorf("GPU debt refusal of %s/%s names no budget", write.namespace, write.key.Name))
	}
	return field.ErrorList{field.Forbidden(path, fmt.Sprintf("tenant pool %s is over GPU budget %q: %s is reserved against a limit of %s; while it is, change one class or one budget at a time", names[v.Node], gpuBudgetKey(v), v.Load.String(), v.Limit.String()))}, nil
}

func gpuNodeOf(names map[int]string, namespace string) int {
	for i, ns := range names {
		if ns == namespace {
			return i
		}
	}
	return -1
}

func gpuBudgetKey(v quota.GPUBudgetViolation) string {
	if v.Class == "" {
		return gpu.QuotaKeyTotal
	}
	return string(model.ClassQuotaKey(v.Class))
}

// gpuBudgetRefusal names the pool, the budget key and the limit a refused
// write takes over, and what the pool reserves besides the write. Every
// refusal comes from one budget; one quota.ExplainGPUDenial cannot name is a
// fault of the decision, not an answer to give the client.
func (r *REST) gpuBudgetRefusal(old *quota.GPUProblem, next quota.GPUProblem, names map[int]string, write gpuQuotaWrite, path *field.Path) (field.ErrorList, error) {
	node := gpuNodeOf(names, r.gpuWriteNamespace(write))
	v, ok := explainGPUDenial(old, next, node)
	if !ok {
		return nil, apierrors.NewInternalError(fmt.Errorf("GPU budget refusal of %s/%s names no budget", write.namespace, write.key.Name))
	}
	key := gpuBudgetKey(v)
	reason := fmt.Sprintf("GPU budget %q of tenant pool %s is %s", key, names[v.Node], v.Limit.String())
	var need resource.Quantity
	who := "application"
	if write.kind == "Tenant" {
		if v.Node == node {
			return field.ErrorList{field.Forbidden(path, fmt.Sprintf("%s and %s is already reserved", reason, v.Load.String()))}, nil
		}
		who = "tenant"
		need = quota.GPUCharge(next, node, v.Class)
	} else {
		demand, err := gpuDemand(write.kind, write.raw)
		if err != nil {
			return nil, apierrors.NewInternalError(err)
		}
		need = demand[key]
	}
	held := v.Load.DeepCopy()
	held.Sub(need)
	if held.Sign() < 0 {
		held = resource.Quantity{}
	}
	return field.ErrorList{field.Forbidden(path, fmt.Sprintf("%s and %s is already reserved; this %s needs %s", reason, held.String(), who, need.String()))}, nil
}

// maxGPUBudget bounds a new or changed GPU budget: no pool holds that many
// devices, and the budget arithmetic stays small.
var maxGPUBudget = resource.MustParse("1000000")

func (r *REST) validateTenantGPUBudget(ctx context.Context, app *appsv1alpha1.Application, oldRaw []byte, saved *helmv2.HelmRelease) (field.ErrorList, error) {
	declared, err := gpuDeclarations(specRaw(app))
	path := field.NewPath("spec", resourceQuotasField)
	if err != nil {
		return field.ErrorList{field.Invalid(path, "", "invalid GPU budget declaration")}, nil
	}
	old, oldErr := gpuDeclarations(oldRaw)
	if len(declared) == 0 && len(old) == 0 && oldErr == nil {
		return nil, nil
	}
	var errs field.ErrorList
	for _, key := range slices.Sorted(maps.Keys(declared)) {
		q := declared[key]
		if prior, kept := old[key]; kept && prior.Cmp(q) == 0 {
			continue
		}
		if whole := q.DeepCopy(); !whole.RoundUp(0) {
			errs = append(errs, field.Invalid(path.Key(key), q.String(), "a GPU budget counts devices and must be a whole number"))
		} else if q.Cmp(maxGPUBudget) > 0 {
			errs = append(errs, field.Invalid(path.Key(key), q.String(), "a GPU budget counts devices and must be at most 1000000"))
		}
	}
	if len(errs) > 0 {
		return errs, nil
	}
	return r.checkGPUWrite(ctx, gpuQuotaWrite{kind: "Tenant", key: client.ObjectKey{Namespace: app.Namespace, Name: r.releaseConfig.Prefix + app.Name}, namespace: app.Namespace, raw: specRaw(app), oldRaw: oldRaw, saved: saved}, path)
}

// orphanedTenant refuses a GPU budget write whose decision depends on a
// subtree whose parent tenant has no HelmRelease.
type orphanedTenant struct {
	namespace, release string
}

func (e *orphanedTenant) Error() string {
	return fmt.Sprintf("tenant namespace %s has no tenant HelmRelease while HelmRelease %s still depends on it; quota changes that depend on this subtree are refused until that HelmRelease is removed", e.namespace, e.release)
}

// orphanRefusalIn names the orphan only to a writer inside its line of
// ancestors and descendants.
func orphanRefusalIn(namespace string, orphan *orphanedTenant) error {
	if namespace == rootTenantNamespace || orphan.namespace == namespace || strings.HasPrefix(orphan.namespace, namespace+"-") || strings.HasPrefix(namespace, orphan.namespace+"-") {
		return apierrors.NewInternalError(orphan)
	}
	return apierrors.NewInternalError(fmt.Errorf("the quota usage of another tenant is unknown; quota changes that depend on it are refused until it is repaired"))
}

func specRaw(app *appsv1alpha1.Application) []byte {
	if app == nil || app.Spec == nil {
		return nil
	}
	return app.Spec.Raw
}

// tenantParentNamespace recovers a tenant's parent namespace from its name:
// the chart names a child of P "P-<name>", or "tenant-<name>" under the root.
func tenantParentNamespace(ns string) string {
	if ns == rootTenantNamespace || !strings.HasPrefix(ns, "tenant-") {
		return ""
	}
	if i := strings.LastIndex(ns, "-"); i > len("tenant") {
		return ns[:i]
	}
	return rootTenantNamespace
}
