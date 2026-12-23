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
	"fmt"
	"strconv"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/warning"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	"github.com/cozystack/cozystack/internal/controller/tenantclaim"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/apis/apps/validation"
	"github.com/cozystack/cozystack/pkg/registry"
	"github.com/cozystack/cozystack/pkg/registry/sorting"
)

// The Tenant kind is a projection of TenantClaim (internal.cozystack.io): a
// write stores the claim and returns, and cozystack-controller binds it to a
// namespace and reconciles the tenant from it. The API never waits for the
// namespace or for a release.

// claimBacked reports whether this kind is served from TenantClaims.
func (r *REST) claimBacked() bool {
	return r.kindName == validation.TenantKind
}

// claimToApplication projects a TenantClaim onto the Tenant it stores.
func (r *REST) claimToApplication(c *internalv1alpha1.TenantClaim) (appsv1alpha1.Application, error) {
	app := appsv1alpha1.Application{
		TypeMeta: metav1.TypeMeta{APIVersion: appsv1alpha1.SchemeGroupVersion.String(), Kind: r.kindName},
		ObjectMeta: metav1.ObjectMeta{
			Name:              c.Name,
			Namespace:         c.Namespace,
			UID:               c.UID,
			ResourceVersion:   c.ResourceVersion,
			CreationTimestamp: c.CreationTimestamp,
			DeletionTimestamp: c.DeletionTimestamp,
			Labels:            c.Labels,
			Annotations:       c.Annotations,
		},
		Spec: filterInternalKeys(c.Spec.Values),
		Status: appsv1alpha1.ApplicationStatus{
			Version:   c.Status.Version,
			Namespace: c.Status.Namespace,
		},
	}
	// Deleting and ModulesReady are what a user deleting or configuring the
	// tenant has to see: what holds the teardown, which module cannot run.
	for _, cond := range c.Status.Conditions {
		switch cond.Type {
		case "Ready", "Released", tenantclaim.ConditionBound, tenantclaim.ConditionModules, tenantclaim.ConditionDeleting:
			app.Status.Conditions = append(app.Status.Conditions, cond)
		}
	}
	if meta.FindStatusCondition(app.Status.Conditions, "Ready") == nil {
		// Until the tenant release reports, the tenant is not ready yet; a
		// claim waiting for its binding says why in Bound.
		app.Status.Conditions = append(app.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: metav1.ConditionUnknown, Reason: "Pending", Message: "the tenant has not been reconciled yet",
			LastTransitionTime: c.CreationTimestamp,
		})
	}
	if err := r.applySpecDefaults(&app); err != nil {
		return app, fmt.Errorf("defaulting error: %w", err)
	}
	return app, nil
}

// validateTenantClaimNamespace refuses a tenant whose parent is nested too
// deep to name a child namespace under: the controller would otherwise have
// to truncate the parent's name, losing the hierarchy encoded in it.
func validateTenantClaimNamespace(parent, name string) field.ErrorList {
	if _, err := tenantclaim.GenerateNamePrefix(parent); err != nil {
		return field.ErrorList{field.Invalid(field.NewPath("metadata", "namespace"), name, err.Error())}
	}
	return nil
}

func (r *REST) createTenantClaim(ctx context.Context, app *appsv1alpha1.Application, options *metav1.CreateOptions) (runtime.Object, error) {
	if err := r.applyModuleInstallationDefaults(ctx, app, nil); err != nil {
		return nil, err
	}
	if errs, err := r.defaultTenantModules(app); err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	} else if len(errs) > 0 {
		return nil, apierrors.NewInvalid(r.gvk.GroupKind(), app.Name, errs)
	}
	claim := &internalv1alpha1.TenantClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        app.Name,
			Namespace:   app.Namespace,
			Labels:      app.Labels,
			Annotations: app.Annotations,
		},
		Spec: internalv1alpha1.TenantClaimSpec{Values: app.Spec},
	}
	if err := r.c.Create(ctx, claim, registry.ClientCreateOptions(options)); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, apierrors.NewAlreadyExists(r.gvr.GroupResource(), app.Name)
		}
		return nil, registry.WrapPreservingStatus("failed to create TenantClaim", err, r.gvr.GroupResource(), app.Name)
	}
	converted, err := r.claimToApplication(claim)
	if err != nil {
		return nil, err
	}
	return &converted, nil
}

func (r *REST) getTenantClaim(ctx context.Context, name string, reader client.Reader) (*internalv1alpha1.TenantClaim, error) {
	namespace, err := r.getNamespace(ctx)
	if err != nil {
		return nil, err
	}
	claim := &internalv1alpha1.TenantClaim{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, claim); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, apierrors.NewNotFound(r.gvr.GroupResource(), name)
		}
		return nil, err
	}
	return claim, nil
}

func (r *REST) getTenant(ctx context.Context, name string) (runtime.Object, error) {
	claim, err := r.getTenantClaim(ctx, name, r.c)
	if err != nil {
		return nil, err
	}
	app, err := r.claimToApplication(claim)
	if err != nil {
		return nil, err
	}
	return &app, nil
}

func (r *REST) listTenants(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	namespace, err := r.getNamespace(ctx)
	if err != nil {
		return nil, err
	}
	opts := &client.ListOptions{Namespace: namespace}
	if options != nil && options.LabelSelector != nil {
		opts.LabelSelector = options.LabelSelector
	}
	list := &internalv1alpha1.TenantClaimList{}
	if err := r.c.List(ctx, list, opts); err != nil {
		return nil, err
	}
	var fs fields.Selector
	if options != nil && options.FieldSelector != nil {
		fs = options.FieldSelector
	}
	out := r.NewList().(*appsv1alpha1.ApplicationList)
	for i := range list.Items {
		c := &list.Items[i]
		if fs != nil && !fs.Matches(fields.Set{"metadata.name": c.Name, "metadata.namespace": c.Namespace}) {
			continue
		}
		app, err := r.claimToApplication(c)
		if err != nil {
			klog.Errorf("converting TenantClaim %s/%s: %v", c.Namespace, c.Name, err)
			continue
		}
		out.Items = append(out.Items, app)
	}
	rv := list.GetResourceVersion()
	if rv == "" {
		rv, _ = registry.MaxResourceVersion(list)
	}
	out.SetResourceVersion(rv)
	sorting.ByNamespacedName[appsv1alpha1.Application, *appsv1alpha1.Application](out.Items)
	return out, nil
}

// legacyTenantOnly reports a tenant stored only as its release, from before
// claims: the platform migration gives every tenant a claim, and until it has
// run such a tenant is still updated through its release.
func (r *REST) legacyTenantOnly(ctx context.Context, name string) bool {
	namespace, err := r.getNamespace(ctx)
	if err != nil {
		return false
	}
	if err := r.w.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &internalv1alpha1.TenantClaim{}); !apierrors.IsNotFound(err) {
		return false
	}
	return r.w.Get(ctx, client.ObjectKey{Namespace: namespace, Name: tenantclaim.ReleaseName(name)}, &helmv2.HelmRelease{}) == nil
}

func (r *REST) updateTenant(ctx context.Context, name string, objInfo rest.UpdatedObjectInfo, createValidation rest.ValidateObjectFunc, updateValidation rest.ValidateObjectUpdateFunc, forceAllowCreate bool, options *metav1.UpdateOptions) (runtime.Object, bool, error) {
	claim, err := r.getTenantClaim(ctx, name, r.w)
	if err != nil {
		if apierrors.IsNotFound(err) && forceAllowCreate {
			obj, uerr := objInfo.UpdatedObject(ctx, nil)
			if uerr != nil {
				return nil, false, uerr
			}
			created, cerr := r.Create(ctx, obj, createValidation, registry.CreateOptionsFromUpdate(options))
			return created, cerr == nil, cerr
		}
		return nil, false, err
	}
	oldApp, err := r.claimToApplication(claim)
	if err != nil {
		return nil, false, err
	}
	if err := r.checkUpdatePreconditions(name, objInfo.Preconditions(), &oldApp); err != nil {
		return nil, false, err
	}
	newObj, err := objInfo.UpdatedObject(ctx, oldApp.DeepCopy())
	if err != nil {
		return nil, false, err
	}
	app, ok := newObj.(*appsv1alpha1.Application)
	if !ok {
		return nil, false, fmt.Errorf("expected *appsv1alpha1.Application object, got %T", newObj)
	}
	app = app.DeepCopy()
	if rv, perr := strconv.ParseUint(app.ResourceVersion, 10, 64); app.ResourceVersion != "" && (perr != nil || rv != 0) && app.ResourceVersion != claim.ResourceVersion {
		return nil, false, apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf("the object has been modified; please apply your changes to the latest version and try again"))
	}
	if app.UID != "" && app.UID != claim.UID {
		return nil, false, apierrors.NewInvalid(r.gvk.GroupKind(), name, field.ErrorList{field.Invalid(field.NewPath("metadata", "uid"), app.UID, "field is immutable")})
	}
	if err := r.validateNoReservedKeys(app.Spec); err != nil {
		return nil, false, apierrors.NewBadRequest(err.Error())
	}
	emptied, err := r.normalizeSpecNulls(app)
	if err != nil {
		return nil, false, apierrors.NewBadRequest(fmt.Sprintf("failed to normalize spec: %v", err))
	}
	if len(emptied) > 0 {
		warning.AddWarning(ctx, "", emptyFieldsWarning(emptied))
	}
	var storedValues []byte
	if claim.Spec.Values != nil {
		storedValues = claim.Spec.Values.Raw
	}
	if err := r.applyModuleInstallationDefaults(ctx, app, storedValues); err != nil {
		return nil, false, err
	}
	if errs, err := r.defaultTenantModules(app); err != nil {
		return nil, false, apierrors.NewBadRequest(err.Error())
	} else if len(errs) > 0 {
		return nil, false, apierrors.NewInvalid(r.gvk.GroupKind(), app.Name, errs)
	}
	if updateValidation != nil {
		if err := updateValidation(ctx, app.DeepCopy(), oldApp.DeepCopy()); err != nil {
			return nil, false, err
		}
	}
	if qErrs := r.validateTenantResourceQuotas(ctx, app); len(qErrs) > 0 {
		return nil, false, apierrors.NewInvalid(r.gvk.GroupKind(), app.Name, qErrs)
	}
	var oldValues []byte
	if claim.Spec.Values != nil {
		oldValues = claim.Spec.Values.Raw
	}
	gErrs, gErr := r.validateGPUBudget(ctx, app, oldValues)
	if gErr != nil {
		return nil, false, gErr
	}
	if len(gErrs) > 0 {
		return nil, false, apierrors.NewInvalid(r.gvk.GroupKind(), app.Name, gErrs)
	}

	claim.Labels = app.Labels
	claim.Annotations = app.Annotations
	claim.Spec.Values = app.Spec
	if err := r.c.Update(ctx, claim, registry.ClientUpdateOptions(options)); err != nil {
		return nil, false, registry.WrapPreservingStatus("failed to update TenantClaim", err, r.gvr.GroupResource(), name)
	}
	converted, err := r.claimToApplication(claim)
	if err != nil {
		return nil, false, err
	}
	return &converted, false, nil
}

func (r *REST) deleteTenant(ctx context.Context, name string, deleteValidation rest.ValidateObjectFunc, options *metav1.DeleteOptions) (runtime.Object, bool, error) {
	claim, err := r.getTenantClaim(ctx, name, r.w)
	if err != nil {
		return nil, false, err
	}
	if deleteValidation != nil {
		app, cerr := r.claimToApplication(claim)
		if cerr != nil {
			return nil, false, cerr
		}
		if err := deleteValidation(ctx, &app); err != nil {
			return nil, false, err
		}
	}
	// Background, whatever the caller asked: cozystack-controller tears the
	// tenant down in order behind the claim's finalizer, and a foreground
	// deletion would have the garbage collector remove the tenant release,
	// which the claim owns, ahead of the modules still running on it.
	opts := registry.ClientDeleteOptions(options)
	background := metav1.DeletePropagationBackground
	opts.PropagationPolicy = &background
	if err := r.c.Delete(ctx, claim, opts); err != nil {
		return nil, false, registry.WrapPreservingStatus("failed to delete TenantClaim", err, r.gvr.GroupResource(), name)
	}
	return nil, true, nil
}

// watchTenants streams TenantClaim events as Tenants.
func (r *REST) watchTenants(ctx context.Context, options *metainternalversion.ListOptions) (watch.Interface, error) {
	namespace, err := r.getNamespace(ctx)
	if err != nil {
		return nil, err
	}
	var ls labels.Selector
	var fs fields.Selector
	allowBookmarks := false
	if options != nil {
		ls = options.LabelSelector
		fs = options.FieldSelector
		allowBookmarks = options.AllowWatchBookmarks
	}
	underlying, err := r.w.Watch(ctx, &internalv1alpha1.TenantClaimList{}, &client.ListOptions{
		Namespace:     namespace,
		LabelSelector: ls,
		Raw:           &metav1.ListOptions{AllowWatchBookmarks: allowBookmarks},
	})
	if err != nil {
		return nil, err
	}
	var startingRV uint64
	if options != nil && options.ResourceVersion != "" {
		startingRV, _ = strconv.ParseUint(options.ResourceVersion, 10, 64)
	}
	initialEventsEnd := options != nil && registry.InitialEventsEndBookmarkRequested(options)
	startRV := ""
	if options != nil {
		startRV = options.ResourceVersion
	}
	bookmarker := registry.NewInitialEventsBookmarker(initialEventsEnd, startRV, func() runtime.Object {
		return &appsv1alpha1.Application{TypeMeta: metav1.TypeMeta{APIVersion: appsv1alpha1.SchemeGroupVersion.String(), Kind: r.kindName}}
	})

	w := &customWatcher{resultChan: make(chan watch.Event), stopChan: make(chan struct{}), underlying: underlying}
	go func() {
		defer close(w.resultChan)
		defer underlying.Stop()
		send := func(ev watch.Event) bool {
			select {
			case w.resultChan <- ev:
				return true
			case <-w.stopChan:
				return false
			case <-ctx.Done():
				return false
			}
		}
		for {
			select {
			case ev, ok := <-underlying.ResultChan():
				if !ok {
					if bm, needed := bookmarker.OnClose(); needed {
						send(bm)
					}
					return
				}
				claim, isClaim := ev.Object.(*internalv1alpha1.TenantClaim)
				if ev.Type == watch.Bookmark {
					if isClaim {
						bm, _ := bookmarker.OnBackingBookmark(claim.ResourceVersion)
						if !send(bm) {
							return
						}
					}
					continue
				}
				if !isClaim {
					continue
				}
				if fs != nil && !fs.Matches(fields.Set{"metadata.name": claim.Name, "metadata.namespace": claim.Namespace}) {
					continue
				}
				if ev.Type == watch.Added && startingRV > 0 {
					if rv, perr := strconv.ParseUint(claim.ResourceVersion, 10, 64); perr == nil && rv <= startingRV {
						continue
					}
				}
				app, cerr := r.claimToApplication(claim)
				if cerr != nil {
					klog.Errorf("converting TenantClaim %s/%s: %v", claim.Namespace, claim.Name, cerr)
					continue
				}
				if bm, needed := bookmarker.BeforeLiveEvent(ev.Type); needed {
					if !send(bm) {
						return
					}
				}
				bookmarker.Observe(app.ResourceVersion)
				if !send(watch.Event{Type: ev.Type, Object: &app}) {
					return
				}
			case <-w.stopChan:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return w, nil
}

// refuseModuleWrite rejects a write to an application that is a tenant
// module reconciled from its Tenant: the Tenant's modules.<key> is the one
// place its settings live, and a second writer here would be overwritten.
func (r *REST) refuseModuleWrite(ctx context.Context, verb, name string) error {
	m, ok := tenantclaim.ModuleKinds()[r.kindName]
	if !ok {
		return nil
	}
	namespace, err := r.getNamespace(ctx)
	if err != nil {
		return err
	}
	owner := "the Tenant that owns namespace " + namespace
	allocation := &internalv1alpha1.TenantAllocation{}
	if err := r.c.Get(ctx, client.ObjectKey{Name: namespace}, allocation); err == nil && allocation.Spec.ClaimRef.Name != "" {
		owner = fmt.Sprintf("Tenant %q in namespace %q", allocation.Spec.ClaimRef.Name, allocation.Spec.ClaimRef.Namespace)
	}
	how := fmt.Sprintf("spec.%s turns it on and spec.modules.%s holds its settings", m.Key, m.Key)
	if m.AlwaysOn {
		how = fmt.Sprintf("every tenant has one, and spec.modules.%s holds its settings", m.Key)
	}
	return apierrors.NewForbidden(r.gvr.GroupResource(), name, fmt.Errorf(
		"%s is a tenant module and cannot be %s directly; configure it on %s: %s",
		r.kindName, verb, owner, how))
}

// tenantNamespaceOfRelease is the namespace a tenant release renders, which
// cozystack-controller records on it. A release the controller has not
// reconciled yet carries no record and renders the namespace named after it,
// as every tenant did before namespaces were allocated.
func tenantNamespaceOfRelease(hr *helmv2.HelmRelease) string {
	if ns := hr.Labels[internalv1alpha1.TenantNamespaceLabel]; ns != "" {
		return ns
	}
	return tenantNamespace(hr.Namespace, strings.TrimPrefix(hr.Name, tenantReleasePrefix))
}

// pendingNamespaceSuffix stands in for the random part of the namespace of a
// tenant not bound yet. It never matches a real one: the API server draws
// generated suffixes from consonants and the digits 2 to 9.
const pendingNamespaceSuffix = "0pending"

// childTenantNamespace is the namespace of the Tenant name in parent: the
// one its claim is bound to, or, for a tenant not bound yet (a create), a
// placeholder that sits below parent in the hierarchy.
func (r *REST) childTenantNamespace(ctx context.Context, parent, name string) string {
	claim := &internalv1alpha1.TenantClaim{}
	if err := r.c.Get(ctx, client.ObjectKey{Namespace: parent, Name: name}, claim); err == nil && claim.Spec.AllocationName != "" {
		return claim.Spec.AllocationName
	}
	// A tenant from before claims keeps the namespace its release renders.
	hr := &helmv2.HelmRelease{}
	if err := r.c.Get(ctx, client.ObjectKey{Namespace: parent, Name: tenantclaim.ReleaseName(name)}, hr); err == nil {
		return tenantNamespaceOfRelease(hr)
	}
	prefix, err := tenantclaim.GenerateNamePrefix(parent)
	if err != nil {
		prefix = parent + "-"
	}
	return prefix + pendingNamespaceSuffix
}

// tenantReleaseKeyFor is the tenant release of the tenant owning namespace,
// found through that namespace's allocation; a namespace without one is a
// tenant namespace from before allocations, named after its release.
func tenantReleaseKeyFor(ctx context.Context, reader client.Reader, namespace string) (client.ObjectKey, error) {
	allocation := &internalv1alpha1.TenantAllocation{}
	if err := reader.Get(ctx, client.ObjectKey{Name: namespace}, allocation); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || runtime.IsNotRegisteredError(err) {
			return tenantReleaseKey(namespace), nil
		}
		return client.ObjectKey{}, err
	}
	ref := allocation.Spec.ClaimRef
	return client.ObjectKey{Namespace: ref.Namespace, Name: tenantclaim.ReleaseName(ref.Name)}, nil
}
