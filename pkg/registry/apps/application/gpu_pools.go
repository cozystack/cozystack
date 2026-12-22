// SPDX-License-Identifier: Apache-2.0

package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

// gpuUnavailable is a GPU budget check that could not read what it needs.
// Its cause reaches the log only: a refusal names no other release.
type gpuUnavailable struct{ cause error }

func (e *gpuUnavailable) Error() string { return e.cause.Error() }

// gpuPools is what the GPU budget check reads of the tenant tree: the GPU
// budgets each tenant declares, keyed by the namespace it owns, and what the
// VMs and worker pools of each namespace count, the written release left
// out. A release whose GPU entries cannot be read is kept by namespace, and
// counts only where the check needs its namespace.
type gpuPools struct {
	declared   map[string]map[string]int64
	units      map[string]map[string]int64
	unreadable map[string]*helmv2.HelmRelease
}

// gpuTenantKinds are the kinds the check reads: tenants declare budgets, VMs
// and worker pools count against them.
var gpuTenantKinds = []string{"Tenant", vmInstanceKind, kubernetesNodesKind}

// readGPUChain reads the budgets of the tenants from namespace up to the
// root, one Get each. A Tenant whose budgets cannot be read declares
// nothing, as for the other quota keys.
func readGPUChain(ctx context.Context, reader client.Reader, namespace string) (*gpuPools, error) {
	if reader == nil {
		return nil, &gpuUnavailable{errors.New("no direct client")}
	}
	p := &gpuPools{declared: map[string]map[string]int64{}, units: map[string]map[string]int64{}, unreadable: map[string]*helmv2.HelmRelease{}}
	for cur := namespace; cur != ""; cur = tenantParentNamespace(cur) {
		key, err := tenantReleaseKeyFor(ctx, reader, cur)
		if err != nil {
			return nil, &gpuUnavailable{fmt.Errorf("get tenant allocation %s: %w", cur, err)}
		}
		hr := &helmv2.HelmRelease{}
		err = reader.Get(ctx, key, hr)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return nil, &gpuUnavailable{fmt.Errorf("get tenant HelmRelease for %s: %w", cur, err)}
		default:
			p.setDeclared(cur, hr)
		}
	}
	return p, nil
}

func (p *gpuPools) setDeclared(namespace string, hr *helmv2.HelmRelease) {
	if hr.Labels[ApplicationKindLabel] != "Tenant" || hr.Labels[ApplicationGroupLabel] != appsv1alpha1.GroupName {
		return
	}
	declared, skipped, err := gpuDeclarations(gpuRaw(hr))
	if err != nil {
		klog.Warningf("skipping tenant %s/%s with unreadable GPU budgets: %v", hr.Namespace, hr.Name, err)
		declared = nil
	}
	if len(skipped) > 0 {
		klog.Warningf("tenant %s/%s declares nothing for GPU budget keys it holds in another form: %v", hr.Namespace, hr.Name, skipped)
	}
	p.declared[namespace] = declared
}

// readGPUMembers lists the releases once, through the uncached client, and
// reads only those the pools of roots, the pool root by key, need: the
// tenants below a root, and the VMs and worker pools of the namespaces whose
// pool of a key is that root. Everything else is skipped before its values
// are parsed. The tenant of replaced, when set, declares replacedDeclared
// whatever its stored release says.
func readGPUMembers(ctx context.Context, reader client.Reader, p *gpuPools, written client.ObjectKey, roots map[string]string, replaced string, replacedDeclared map[string]int64) error {
	selector := labels.NewSelector()
	for _, req := range []struct {
		key string
		op  selection.Operator
		val []string
	}{{ApplicationGroupLabel, selection.Equals, []string{appsv1alpha1.GroupName}}, {ApplicationKindLabel, selection.In, gpuTenantKinds}} {
		requirement, err := labels.NewRequirement(req.key, req.op, req.val)
		if err != nil {
			return &gpuUnavailable{err}
		}
		selector = selector.Add(*requirement)
	}
	list := &helmv2.HelmReleaseList{}
	if err := reader.List(ctx, list, &client.ListOptions{LabelSelector: selector}); err != nil {
		return &gpuUnavailable{fmt.Errorf("list HelmReleases: %w", err)}
	}
	if list.Continue != "" || list.RemainingItemCount != nil && *list.RemainingItemCount > 0 {
		return &gpuUnavailable{errors.New("the HelmRelease list is partial")}
	}
	rootSet := map[string]struct{}{}
	for _, root := range roots {
		rootSet[root] = struct{}{}
	}
	var members []*helmv2.HelmRelease
	for i := range list.Items {
		hr := &list.Items[i]
		switch hr.Labels[ApplicationKindLabel] {
		case "Tenant":
			if namespace := tenantNamespaceOfRelease(hr); p.below(namespace, rootSet) {
				p.setDeclared(namespace, hr)
			}
		case vmInstanceKind, kubernetesNodesKind:
			if client.ObjectKeyFromObject(hr) != written {
				members = append(members, hr)
			}
		}
	}
	if replaced != "" {
		p.declared[replaced] = replacedDeclared
	}
	for _, hr := range members {
		if _, tenant := p.declared[hr.Namespace]; tenant && p.inPoolOf(hr.Namespace, roots) {
			p.addMember(hr)
		}
	}
	return nil
}

// below reports whether namespace is, or lies below, one of roots.
func (p *gpuPools) below(namespace string, roots map[string]struct{}) bool {
	for cur := namespace; cur != ""; cur = tenantParentNamespace(cur) {
		if _, ok := roots[cur]; ok {
			return true
		}
	}
	return false
}

// inPoolOf reports whether the pool of some key in roots, rooted at its
// root, holds namespace.
func (p *gpuPools) inPoolOf(namespace string, roots map[string]string) bool {
	for key, root := range roots {
		if p.root(namespace, key) == root {
			return true
		}
	}
	return false
}

func (p *gpuPools) addMember(hr *helmv2.HelmRelease) {
	units, err := gpuUnits(hr.Labels[ApplicationKindLabel], gpuRaw(hr), gpuReadStored)
	if err != nil {
		if p.unreadable[hr.Namespace] == nil {
			p.unreadable[hr.Namespace] = hr
		}
		return
	}
	sum := p.units[hr.Namespace]
	if sum == nil {
		sum = map[string]int64{}
		p.units[hr.Namespace] = sum
	}
	for key, q := range units {
		sum[key] = addGPU(sum[key], q)
	}
}

// rootsOf is the pool root of each of keys for namespace, for the keys some
// tenant on the chain declares.
func (p *gpuPools) rootsOf(namespace string, keys []string) map[string]string {
	roots := map[string]string{}
	for _, key := range keys {
		if root := p.root(namespace, key); root != "" {
			roots[key] = root
		}
	}
	return roots
}

// tenantReleaseKey is the HelmRelease of the Tenant that owns namespace:
// "tenant-<name>" in the parent namespace, the root's in its own.
func tenantReleaseKey(namespace string) client.ObjectKey {
	parent := tenantParentNamespace(namespace)
	if parent == "" {
		return client.ObjectKey{Namespace: namespace, Name: namespace}
	}
	prefix := parent + "-"
	if parent == rootTenantNamespace {
		prefix = tenantReleasePrefix
	}
	return client.ObjectKey{Namespace: parent, Name: tenantReleasePrefix + strings.TrimPrefix(namespace, prefix)}
}

// root is the pool root of key for namespace: the nearest tenant up the
// chain, namespace included, that declares key, or "" when none does.
func (p *gpuPools) root(namespace, key string) string {
	for cur := namespace; cur != ""; cur = tenantParentNamespace(cur) {
		if _, ok := p.declared[cur][key]; ok {
			return cur
		}
	}
	return ""
}

// taken is what the pool of key rooted at root already holds: granted, the
// budgets of the sub-tenants it grants key to, but except, and used, what
// its own members count, the tenants drawing key from it. A member release
// that cannot be read makes it unknown when strict, and counts nothing
// otherwise.
func (p *gpuPools) taken(root, key, except string, strict bool) (granted, used int64, err error) {
	for ns, declared := range p.declared {
		if amount, ok := declared[key]; ok && ns != except && p.root(tenantParentNamespace(ns), key) == root {
			granted = addGPU(granted, amount)
		}
	}
	for ns := range p.declared {
		if p.root(ns, key) != root {
			continue
		}
		if hr := p.unreadable[ns]; hr != nil {
			if strict {
				return granted, used, &gpuUnavailable{fmt.Errorf("HelmRelease %s/%s: unreadable GPU entries in the pool of %s", hr.Namespace, hr.Name, key)}
			}
			klog.Warningf("counting nothing for HelmRelease %s/%s with unreadable GPU entries in the pool of %s", hr.Namespace, hr.Name, key)
		}
		used = addGPU(used, p.units[ns][key])
	}
	return granted, used, nil
}

// gpuFigure prints a counted figure; one that reached the point where
// counting stops is not printed as exact.
func gpuFigure(n int64) string {
	if n >= maxGPUCounted {
		return fmt.Sprintf("%d or more", maxGPUCounted)
	}
	return strconv.FormatInt(n, 10)
}

// gpuOverBudget is the refusal for a figure that does not fit what the pool
// root of key has left, worded as the ordinary quota keys are.
func gpuOverBudget(requested int64, key, root string, limit, granted, used int64) string {
	remaining := strconv.FormatInt(limit-granted-used, 10)
	if granted >= maxGPUCounted || used >= maxGPUCounted {
		remaining = "0 or less"
	}
	return fmt.Sprintf("requested %s exceeds the remaining %s of GPU budget %q of the tenant owning namespace %s (it allows %d, %s allocated to other sub-tenants, %s in use by its VMs and worker pools)",
		gpuFigure(requested), remaining, key, root, limit, gpuFigure(granted), gpuFigure(used))
}

// GPURemainingBudget reads the pools of the keys the tenants on the chain of
// a namespace declare once per listing, and returns what a VM in that
// namespace can still take of a class: the least of what the pool roots of
// the class key and of the total have left, never below zero.
func GPURemainingBudget(reader client.Reader) func(context.Context, string, []string) (func(string) (int64, bool, error), error) {
	return func(ctx context.Context, namespace string, _ []string) (func(string) (int64, bool, error), error) {
		p, err := readGPUChain(ctx, reader, namespace)
		if err != nil {
			return nil, err
		}
		roots := p.rootsOf(namespace, p.declaredKeys())
		if len(roots) > 0 {
			if err := readGPUMembers(ctx, reader, p, client.ObjectKey{}, roots, "", nil); err != nil {
				return nil, err
			}
		}
		return func(class string) (int64, bool, error) {
			var least int64
			limited := false
			for _, key := range []string{string(model.ClassQuotaKey(class)), gpu.QuotaKeyTotal} {
				root, bounded := roots[key]
				if !bounded {
					continue
				}
				granted, used, err := p.taken(root, key, "", true)
				if err != nil {
					return 0, false, err
				}
				if left := p.declared[root][key] - granted - used; !limited || left < least {
					least, limited = left, true
				}
			}
			if !limited {
				return 0, false, nil
			}
			return max(least, 0), true, nil
		}, nil
	}
}

// declaredKeys are the GPU budget keys the tenants read so far declare.
func (p *gpuPools) declaredKeys() []string {
	seen := map[string]struct{}{}
	for _, declared := range p.declared {
		for key := range declared {
			seen[key] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

func gpuRaw(hr *helmv2.HelmRelease) []byte {
	if hr == nil || hr.Spec.Values == nil {
		return nil
	}
	return hr.Spec.Values.Raw
}

const (
	wholeGPUBudgetMsg  = "a GPU budget counts devices and must be a whole number written in digits only, without a sign, a point, an exponent, a suffix or a leading zero"
	cappedGPUBudgetMsg = "a GPU budget counts devices and must be at most 1000000"
)

// maxGPUBudget bounds a GPU budget: no pool holds that many devices.
const maxGPUBudget = 1000000

// gpuBudget reads one GPU budget, a JSON number or a string of plain decimal
// digits, and says why it is not one in its second result.
func gpuBudget(raw json.RawMessage) (int64, string) {
	text := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &text) != nil {
			return 0, wholeGPUBudgetMsg
		}
	}
	if text == "" || len(text) > 1 && text[0] == '0' {
		return 0, wholeGPUBudgetMsg
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, wholeGPUBudgetMsg
		}
	}
	if len(text) > len("1000000") {
		return 0, cappedGPUBudgetMsg
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, wholeGPUBudgetMsg
	}
	if n > maxGPUBudget {
		return 0, cappedGPUBudgetMsg
	}
	return n, ""
}

// gpuDeclarations reads the GPU budgets a stored Tenant declares, key by key:
// a key that names no budget, or a budget above 1000000 or in another form,
// declares nothing, and the budgets beside it act as written. Values that are
// no object, or a resourceQuotas that is no map, declare nothing at all.
func gpuDeclarations(raw []byte) (declared map[string]int64, skipped []string, err error) {
	return readGPUDeclarations(raw, nil, true)
}

// gpuDeclarationsWritten reads the GPU budgets of tenant values being
// written over stored. It reads as gpuDeclarations does, except that a key
// that names no budget, or a budget above 1000000 or in another form, is
// refused unless it is stored byte for byte the same.
func gpuDeclarationsWritten(raw, stored []byte) (map[string]int64, error) {
	declared, _, err := readGPUDeclarations(raw, stored, false)
	return declared, err
}

// readGPUDeclarations is the one reading of the GPU budgets of tenant
// values. A key of another form is skipped and returned in skipped when stray
// is set, or when it is stored byte for byte the same; otherwise it is
// refused.
func readGPUDeclarations(raw, stored []byte, stray bool) (map[string]int64, []string, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, nil, &gpuFieldError{path: field.NewPath("spec"), msg: "must be an object"}
	}
	path := field.NewPath("spec", resourceQuotasField)
	var entries map[string]json.RawMessage
	if v, ok := values[resourceQuotasField]; ok {
		if err := json.Unmarshal(v, &entries); err != nil {
			return nil, nil, &gpuFieldError{path: path, msg: "must be a map of quotas"}
		}
	}
	var before map[string]json.RawMessage
	if len(stored) > 0 {
		var old map[string]json.RawMessage
		if json.Unmarshal(stored, &old) == nil {
			_ = json.Unmarshal(old[resourceQuotasField], &before)
		}
	}
	out := map[string]int64{}
	var skipped []string
	for _, key := range slices.Sorted(maps.Keys(entries)) {
		if !model.IsGPUQuotaKey(corev1.ResourceName(key)) {
			continue
		}
		var amount int64
		msg := ""
		if _, ok := model.ParseQuotaKey(corev1.ResourceName(key)); !ok {
			msg = "names no GPU budget; the keys are " + gpu.QuotaKeyTotal + " and <class>." + gpu.QuotaKeyTotal + ", where <class> is a DNS label, as the name of a GPUClass is"
		} else {
			amount, msg = gpuBudget(entries[key])
		}
		if msg == "" {
			out[key] = amount
			continue
		}
		if prior, kept := before[key]; stray || kept && bytes.Equal(prior, entries[key]) {
			skipped = append(skipped, key)
			continue
		}
		return nil, nil, &gpuFieldError{path: path.Key(key), msg: msg}
	}
	return out, skipped, nil
}

// checkGPUPools holds each key the write raises to the pool root of that
// key for the write's namespace, the class key and the total apart: what the
// write counts under the key must fit in what the root's budget has left.
// A write that raises no key is never refused for a GPU budget, so the tree
// is not read for it, and one whose keys no tenant bounds reads only the
// tenants on its chain.
func (r *REST) checkGPUPools(ctx context.Context, written client.ObjectKey, namespace string, demand, previous map[string]int64, path *field.Path) (field.ErrorList, error) {
	var raised []string
	for key, q := range demand {
		if q > previous[key] {
			raised = append(raised, key)
		}
	}
	if len(raised) == 0 {
		return nil, nil
	}
	slices.Sort(raised)
	p, err := readGPUChain(ctx, r.w, namespace)
	if err != nil {
		return nil, gpuWriteError(written, err)
	}
	roots := p.rootsOf(namespace, raised)
	if len(roots) == 0 {
		return nil, nil
	}
	if err := readGPUMembers(ctx, r.w, p, written, roots, "", nil); err != nil {
		return nil, gpuWriteError(written, err)
	}
	for _, key := range raised {
		root, bounded := roots[key]
		if !bounded {
			continue
		}
		granted, used, err := p.taken(root, key, "", true)
		if err != nil {
			return nil, gpuWriteError(written, err)
		}
		limit := p.declared[root][key]
		if need := demand[key]; need > limit-granted-used {
			return field.ErrorList{field.Forbidden(path, gpuOverBudget(need, key, root, limit, granted, used))}, nil
		}
	}
	return nil, nil
}

// gpuWriteError logs why the check could not decide and refuses the write
// without naming any other release.
func gpuWriteError(written client.ObjectKey, cause error) error {
	klog.ErrorS(cause, "GPU budget computation unavailable", "release", written.String())
	return apierrors.NewInternalError(errors.New("GPU budget computation unavailable"))
}

// validateTenantGPUBudget carves each GPU budget a Tenant declares out of its
// owner, the nearest ancestor declaring the key, as the other quota keys are:
// it may not exceed the owner's budget less what the owner grants its other
// sub-tenants and what its pool counts. Every budget is checked, raised or
// not; a release in the owner's pool that cannot be read refuses only a
// budget the write raises, since one it does not raise cannot add GPUs. A
// new or changed budget must also be a whole number of at most maxGPUBudget.
func (r *REST) validateTenantGPUBudget(ctx context.Context, app *appsv1alpha1.Application, oldRaw []byte) (field.ErrorList, error) {
	declared, err := gpuDeclarationsWritten(specRaw(app), oldRaw)
	path := field.NewPath("spec", resourceQuotasField)
	if err != nil {
		return gpuRefusal(err, path), nil
	}
	if len(declared) == 0 {
		return nil, nil
	}
	old, _, _ := gpuDeclarations(oldRaw)
	var errs field.ErrorList
	written := client.ObjectKey{Namespace: app.Namespace, Name: tenantReleasePrefix + app.Name}
	child := r.childTenantNamespace(ctx, app.Namespace, app.Name)
	keys := slices.Sorted(maps.Keys(declared))
	p, err := readGPUChain(ctx, r.w, tenantParentNamespace(child))
	if err != nil {
		return nil, gpuWriteError(written, err)
	}
	roots := p.rootsOf(tenantParentNamespace(child), keys)
	if len(roots) == 0 {
		return nil, nil
	}
	if err := readGPUMembers(ctx, r.w, p, written, roots, child, declared); err != nil {
		return nil, gpuWriteError(written, err)
	}
	for _, key := range keys {
		owner, bounded := roots[key]
		if !bounded {
			continue
		}
		want := declared[key]
		prior, kept := old[key]
		granted, used, err := p.taken(owner, key, child, !kept || want > prior)
		if err != nil {
			return nil, gpuWriteError(written, err)
		}
		limit := p.declared[owner][key]
		if want > limit-granted-used {
			errs = append(errs, field.Forbidden(path.Key(key), gpuOverBudget(want, key, owner, limit, granted, used)))
		}
	}
	return errs, nil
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
	if ns == rootTenantNamespace || !strings.HasPrefix(ns, tenantReleasePrefix) {
		return ""
	}
	if i := strings.LastIndex(ns, "-"); i > len("tenant") {
		return ns[:i]
	}
	return rootTenantNamespace
}
