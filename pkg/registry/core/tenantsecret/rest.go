// SPDX-License-Identifier: Apache-2.0
// TenantSecret registry – namespaced view over Secrets labelled
// "internal.cozystack.io/tenantresource=true".  Internal tenant secret labels are hidden.

package tenantsecret

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternal "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/duration"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/registry"
	fieldfilter "github.com/cozystack/cozystack/pkg/registry/fields"
	"github.com/cozystack/cozystack/pkg/registry/sorting"
)

// -----------------------------------------------------------------------------
// Constants & helpers
// -----------------------------------------------------------------------------

const (
	tsLabelKey           = corev1alpha1.TenantResourceLabelKey
	tsLabelValue         = corev1alpha1.TenantResourceLabelValue
	singularName         = "tenantsecret"
	kindTenantSecret     = "TenantSecret"
	kindTenantSecretList = "TenantSecretList"

	// internalPrefix namespaces the labels and annotations the platform owns:
	// the lineage webhook's tenantresource verdict, the cacert controller's
	// tenant-ca selector and its ownership markers. They are the platform's
	// answer to "may this tenant see this Secret", and an ApplicationDefinition
	// selects on them, so a caller writing through this API must not be able to
	// plant or strip one on the backing Secret. The guard is on the prefix
	// rather than on a list of keys so a platform key added later is protected
	// without anyone remembering to come back here.
	internalPrefix = "internal.cozystack.io/"
)

// isInternalKey reports whether a metadata key belongs to the platform.
func isInternalKey(k string) bool { return strings.HasPrefix(k, internalPrefix) }

// stripTenantMarker hides the tenant-resource marker, and only that key. The
// read side is deliberately narrower than the write side: a tenant may see the
// platform's other verdicts, tenant-ca among them, it just cannot write them.
func stripTenantMarker(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k == tsLabelKey {
			continue
		}
		out[k] = v
	}
	return out
}

func encodeStringData(sd map[string]string) map[string][]byte {
	if len(sd) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(sd))
	for k, v := range sd {
		out[k] = []byte(v)
	}
	return out
}

func decodeStringData(d map[string][]byte) map[string]string {
	if len(d) == 0 {
		return nil
	}
	out := make(map[string]string, len(d))
	for k, v := range d {
		out[k] = base64.StdEncoding.EncodeToString(v)
	}
	return out
}

// uidSpace is the namespace of the name-based UUIDs tenantUID returns. Changing it
// gives every TenantSecret a new identity.
var uidSpace = uuid.MustParse("6f0c2c3e-6d4b-4a52-9a51-0d5a7f0b7c9e")

// tenantUID is the UID a TenantSecret reports for its Secret. The garbage collector
// watches both resources and keeps one record per UID. Under the Secret's own UID a
// TenantSecret, which shows no owners, erased the owners of the Secret from that
// record, or was the object the collector checked in place of the Secret; one that
// left the view erased the record itself. Either way the Secret outlived its owner.
// A UID of its own keeps the two apart. Showing the owners would name internal
// objects to the tenant and not help in the last case.
func tenantUID(uid types.UID) types.UID {
	if uid == "" {
		return ""
	}
	return types.UID(uuid.NewSHA1(uidSpace, []byte(uid)).String())
}

func secretToTenant(sec *corev1.Secret) *corev1alpha1.TenantSecret {
	return &corev1alpha1.TenantSecret{
		TypeMeta: metav1.TypeMeta{
			APIVersion: corev1alpha1.SchemeGroupVersion.String(),
			Kind:       kindTenantSecret,
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:              sec.Name,
			Namespace:         sec.Namespace,
			UID:               tenantUID(sec.UID),
			ResourceVersion:   sec.ResourceVersion,
			CreationTimestamp: sec.CreationTimestamp,
			Labels:            stripTenantMarker(sec.Labels),
			Annotations:       sec.Annotations,
		},
		Type:       string(sec.Type),
		Data:       sec.Data,
		StringData: decodeStringData(sec.Data),
	}
}

func tenantToSecret(ts *corev1alpha1.TenantSecret, cur *corev1.Secret) *corev1.Secret {
	var out corev1.Secret
	if cur != nil {
		out = *cur.DeepCopy()
	}
	out.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}
	out.Name, out.Namespace = ts.Name, ts.Namespace

	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	out.Labels[tsLabelKey] = tsLabelValue
	for k, v := range ts.Labels {
		// Platform keys are dropped rather than rejected: a caller that GETs an
		// object, edits it and PUTs it back sends them straight back at us, and
		// failing that round-trip would break `kubectl edit` for no gain. On an
		// update out starts as a copy of the stored Secret, so ignoring the
		// caller here also means a platform key cannot be stripped.
		if isInternalKey(k) {
			continue
		}
		out.Labels[k] = v
	}

	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	for k, v := range ts.Annotations {
		if isInternalKey(k) {
			continue
		}
		out.Annotations[k] = v
	}

	if len(ts.Data) != 0 {
		out.Data = ts.Data
	} else if len(ts.StringData) != 0 {
		out.Data = encodeStringData(ts.StringData)
	}
	out.Type = corev1.SecretType(ts.Type)
	return &out
}

func nsFrom(ctx context.Context) (string, error) {
	ns, ok := request.NamespaceFrom(ctx)
	if !ok {
		return "", apierrors.NewBadRequest("namespace required")
	}
	return ns, nil
}

// -----------------------------------------------------------------------------
// REST storage
// -----------------------------------------------------------------------------

var (
	_ rest.Creater = &REST{}
	_ rest.Getter  = &REST{}
	_ rest.Lister  = &REST{}
	_ rest.Updater = &REST{}
	// rest.Patcher is Getter+Updater: a PATCH request is decoded against the
	// object Get returns and applied through Update, so there is no separate
	// patch entry point and the guard in tenantToSecret covers PATCH too.
	_ rest.Patcher              = &REST{}
	_ rest.GracefulDeleter      = &REST{}
	_ rest.Watcher              = &REST{}
	_ rest.TableConvertor       = &REST{}
	_ rest.Scoper               = &REST{}
	_ rest.SingularNameProvider = &REST{}
)

type REST struct {
	c   client.Client
	w   client.WithWatch
	gvr schema.GroupVersionResource
}

func NewREST(c client.Client, w client.WithWatch) *REST {
	return &REST{
		c: c,
		w: w,
		gvr: schema.GroupVersionResource{
			Group:    corev1alpha1.GroupName,
			Version:  "v1alpha1",
			Resource: "tenantsecrets",
		},
	}
}

// -----------------------------------------------------------------------------
// Basic meta
// -----------------------------------------------------------------------------

func (*REST) NamespaceScoped() bool { return true }
func (*REST) New() runtime.Object   { return &corev1alpha1.TenantSecret{} }
func (*REST) NewList() runtime.Object {
	return &corev1alpha1.TenantSecretList{}
}
func (*REST) Kind() string { return kindTenantSecret }
func (r *REST) GroupVersionKind(_ schema.GroupVersion) schema.GroupVersionKind {
	return r.gvr.GroupVersion().WithKind(kindTenantSecret)
}
func (*REST) GetSingularName() string { return singularName }

// buildTenantSelector merges the required tenant-resource label with any
// user-provided requirements from opts.LabelSelector.
// Returns (selector, true) on success; (nil, false) when the user selector is
// non-selectable (e.g. labels.Nothing()) — callers should return an empty result.
func buildTenantSelector(opts *metainternal.ListOptions) (labels.Selector, bool) {
	ls := labels.NewSelector()
	req, _ := labels.NewRequirement(tsLabelKey, selection.Equals, []string{tsLabelValue})
	ls = ls.Add(*req)
	if opts.LabelSelector != nil {
		reqs, selectable := opts.LabelSelector.Requirements()
		if !selectable {
			return nil, false
		}
		if len(reqs) > 0 {
			ls = ls.Add(reqs...)
		}
	}
	return ls, true
}

// -----------------------------------------------------------------------------
// CRUD
// -----------------------------------------------------------------------------

func (r *REST) Create(
	ctx context.Context,
	obj runtime.Object,
	createValidation rest.ValidateObjectFunc,
	opts *metav1.CreateOptions,
) (runtime.Object, error) {
	in, ok := obj.(*corev1alpha1.TenantSecret)
	if !ok {
		return nil, fmt.Errorf("expected TenantSecret, got %T", obj)
	}

	if createValidation != nil {
		if err := createValidation(ctx, obj); err != nil {
			return nil, err
		}
	}

	sec := tenantToSecret(in, nil)
	err := r.c.Create(ctx, sec, registry.ClientCreateOptions(opts))
	if err != nil {
		return nil, err
	}
	return secretToTenant(sec), nil
}

func (r *REST) Get(
	ctx context.Context,
	name string,
	opts *metav1.GetOptions,
) (runtime.Object, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}
	sec := &corev1.Secret{}
	err = r.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, sec, &client.GetOptions{Raw: opts})
	if err != nil {
		return nil, err
	}
	if sec.Labels == nil || sec.Labels[tsLabelKey] != tsLabelValue {
		return nil, apierrors.NewNotFound(r.gvr.GroupResource(), name)
	}
	return secretToTenant(sec), nil
}

func (r *REST) List(ctx context.Context, opts *metainternal.ListOptions) (runtime.Object, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}

	ls, selectable := buildTenantSelector(opts)

	emptyList := func() *corev1alpha1.TenantSecretList {
		return &corev1alpha1.TenantSecretList{
			TypeMeta: metav1.TypeMeta{
				APIVersion: corev1alpha1.SchemeGroupVersion.String(),
				Kind:       kindTenantSecretList,
			},
		}
	}

	if !selectable {
		// labels.Nothing() and other non-selectable selectors match no objects.
		return emptyList(), nil
	}

	// Parse field selector for manual filtering
	// controller-runtime cache doesn't support field selectors
	// See: https://github.com/kubernetes-sigs/controller-runtime/issues/612
	fieldFilter, err := fieldfilter.ParseFieldSelector(opts.FieldSelector)
	if err != nil {
		return nil, err
	}

	// If field selector specifies namespace different from context, return empty list
	if fieldFilter.Namespace != "" && ns != "" && ns != fieldFilter.Namespace {
		return emptyList(), nil
	}

	list := &corev1.SecretList{}
	err = r.c.List(ctx, list,
		&client.ListOptions{
			Namespace:     ns,
			LabelSelector: ls,
		})
	if err != nil {
		return nil, err
	}

	// Get ResourceVersion from list or compute from items
	// controller-runtime cached client may not set ResourceVersion on the list itself
	listRV := list.ResourceVersion
	if listRV == "" {
		listRV, _ = registry.MaxResourceVersion(list)
	}

	out := &corev1alpha1.TenantSecretList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: corev1alpha1.SchemeGroupVersion.String(),
			Kind:       kindTenantSecretList,
		},
		ListMeta: metav1.ListMeta{ResourceVersion: listRV},
	}

	for i := range list.Items {
		// Apply manual field selector filtering (metadata.name and metadata.namespace)
		// controller-runtime cache doesn't support field selectors
		// See: https://github.com/kubernetes-sigs/controller-runtime/issues/612
		if !fieldFilter.MatchesName(list.Items[i].Name) {
			continue
		}
		if !fieldFilter.MatchesNamespace(list.Items[i].Namespace) {
			continue
		}
		out.Items = append(out.Items, *secretToTenant(&list.Items[i]))
	}
	sorting.ByNamespacedName[corev1alpha1.TenantSecret, *corev1alpha1.TenantSecret](out.Items)
	return out, nil
}

func (r *REST) Update(
	ctx context.Context,
	name string,
	objInfo rest.UpdatedObjectInfo,
	createValidation rest.ValidateObjectFunc,
	updateValidation rest.ValidateObjectUpdateFunc,
	forceCreate bool,
	opts *metav1.UpdateOptions,
) (runtime.Object, bool, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, false, err
	}

	var cur *corev1.Secret
	previous := &corev1.Secret{}
	if err := r.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, previous, &client.GetOptions{Raw: &metav1.GetOptions{}}); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, false, err
		}
	} else {
		if previous.Labels == nil || previous.Labels[tsLabelKey] != tsLabelValue {
			return nil, false, apierrors.NewNotFound(r.gvr.GroupResource(), name)
		}
		cur = previous
	}

	// The apiserver's patch handler builds the patched object from the old
	// object alone; a nil old object makes it answer 404 (and admit as CREATE).
	var oldObj runtime.Object
	if cur != nil {
		oldObj = secretToTenant(cur)
	}
	newObj, err := objInfo.UpdatedObject(ctx, oldObj)
	if err != nil {
		return nil, false, err
	}
	in := newObj.(*corev1alpha1.TenantSecret)

	newSec := tenantToSecret(in, cur)
	newSec.Namespace = ns
	if cur == nil {
		if !forceCreate {
			return nil, false, apierrors.NewNotFound(r.gvr.GroupResource(), name)
		}
		if createValidation != nil {
			if err := createValidation(ctx, newObj); err != nil {
				return nil, false, err
			}
		}
		err := r.c.Create(ctx, newSec, registry.ClientCreateOptionsFromUpdate(opts))
		return secretToTenant(newSec), true, err
	}

	if updateValidation != nil {
		if err := updateValidation(ctx, newObj, secretToTenant(cur)); err != nil {
			return nil, false, err
		}
	}

	newSec.ResourceVersion = cur.ResourceVersion
	err = r.c.Update(ctx, newSec, registry.ClientUpdateOptions(opts))
	return secretToTenant(newSec), false, err
}

func (r *REST) Delete(
	ctx context.Context,
	name string,
	deleteValidation rest.ValidateObjectFunc,
	opts *metav1.DeleteOptions,
) (runtime.Object, bool, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, false, err
	}
	current := &corev1.Secret{}
	if err := r.c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, current, &client.GetOptions{Raw: &metav1.GetOptions{}}); err != nil {
		return nil, false, err
	}
	if current.Labels == nil || current.Labels[tsLabelKey] != tsLabelValue {
		return nil, false, apierrors.NewNotFound(r.gvr.GroupResource(), name)
	}
	if deleteValidation != nil {
		if err := deleteValidation(ctx, secretToTenant(current)); err != nil {
			return nil, false, err
		}
	}

	deleteOpts := registry.ClientDeleteOptions(opts)
	// The caller names the UID it was shown. The Secret's own one, which this API
	// reported before, still passes through as it is.
	if p := deleteOpts.Preconditions; p != nil && p.UID != nil && *p.UID == tenantUID(current.UID) {
		p.UID = &current.UID
	}
	err = r.c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}, deleteOpts)
	return nil, err == nil, err
}

// -----------------------------------------------------------------------------
// Watcher
// -----------------------------------------------------------------------------

func (r *REST) Watch(ctx context.Context, opts *metainternal.ListOptions) (watch.Interface, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}

	ls, selectable := buildTenantSelector(opts)
	if !selectable {
		// labels.Nothing(): match no objects, return a watcher that closes immediately.
		ch := make(chan watch.Event)
		close(ch)
		return watch.NewProxyWatcher(ch), nil
	}

	initialEventsEnd := registry.InitialEventsEndBookmarkRequested(opts)
	sendInitialEvents := opts.SendInitialEvents != nil && *opts.SendInitialEvents

	rawOpts := &metav1.ListOptions{
		Watch:           true,
		ResourceVersion: opts.ResourceVersion,
		// Backing bookmarks are forwarded to the client, so ask for them only
		// when the client did; a WatchList client always does, which keeps
		// the terminating bookmark's trigger.
		AllowWatchBookmarks: opts.AllowWatchBookmarks,
	}
	// A watch-list resumed from a resourceVersion must replay what the client
	// already had: without SendInitialEvents the backing API server streams
	// only the changes after that version, and the initial-events-end bookmark
	// would then mark an incomplete state as complete. Forwarded only for a
	// watch-list request, which carries the ResourceVersionMatch the backing
	// server requires with it; a plain watch the apiserver defaulted has none.
	if initialEventsEnd {
		rawOpts.SendInitialEvents = opts.SendInitialEvents
		rawOpts.ResourceVersionMatch = opts.ResourceVersionMatch
	}

	secList := &corev1.SecretList{}
	base, err := r.w.Watch(ctx, secList, &client.ListOptions{
		Namespace:     ns,
		LabelSelector: ls,
		Raw:           rawOpts,
	})
	if err != nil {
		return nil, err
	}

	// Get starting resourceVersion from options
	var startingRV uint64
	if opts.ResourceVersion != "" {
		if rv, err := strconv.ParseUint(opts.ResourceVersion, 10, 64); err == nil {
			startingRV = rv
		}
	}

	// Emit the initial-events-end bookmark after the initial ADDED events so
	// client-go reflectors reach HasSynced.
	bookmarker := registry.NewInitialEventsBookmarker(initialEventsEnd, opts.ResourceVersion, func() runtime.Object {
		return &corev1alpha1.TenantSecret{
			TypeMeta: metav1.TypeMeta{
				APIVersion: corev1alpha1.SchemeGroupVersion.String(),
				Kind:       kindTenantSecret,
			},
		}
	})

	ch := make(chan watch.Event)
	proxy := watch.NewProxyWatcher(ch)

	go func() {
		defer proxy.Stop()
		defer base.Stop()

		// send forwards an event, returning false if the watch or context ended.
		send := func(ev watch.Event) bool {
			select {
			case ch <- ev:
				return true
			case <-proxy.StopChan():
				return false
			case <-ctx.Done():
				return false
			}
		}

		for ev := range base.ResultChan() {
			// Handle bookmark events
			if ev.Type == watch.Bookmark {
				if sec, ok := ev.Object.(*corev1.Secret); ok {
					bookmark, _ := bookmarker.OnBackingBookmark(sec.ResourceVersion)
					if !send(bookmark) {
						return
					}
				}
				continue
			}

			sec, ok := ev.Object.(*corev1.Secret)
			if !ok || sec == nil {
				continue
			}
			bookmarker.Observe(sec.ResourceVersion)

			// Defensive: post-filter against the merged selector. The underlying
			// watch already filters by label, but this guards against any client
			// implementation that doesn't honor LabelSelector on Watch.
			// DELETED events must always pass through: when a Secret's labels mutate
			// out of the selector, the apiserver synthesizes a DELETED with the new
			// (non-matching) labels — dropping it would leave cached clients with
			// stale entries.
			if ev.Type != watch.Deleted && !ls.Matches(labels.Set(sec.Labels)) {
				continue
			}

			tenant := secretToTenant(sec)

			// Skip ADDED events a client resuming a plain watch from a
			// resourceVersion already has. Never during a sendInitialEvents
			// replay: the initial-events-end bookmark tells a watch-list client
			// the state it holds is complete, so an object left out reads as
			// deleted and the garbage collector removes its dependents.
			if !sendInitialEvents && ev.Type == watch.Added && startingRV > 0 {
				objRV, parseErr := strconv.ParseUint(tenant.ResourceVersion, 10, 64)
				// Skip objects client already has (objRV <= startingRV)
				if parseErr == nil && objRV <= startingRV {
					continue
				}
			}
			// When startingRV == 0, always send ADDED events (client wants full state)

			// Emit the initial-events-end bookmark before the first live event.
			if bookmark, ok := bookmarker.BeforeLiveEvent(ev.Type); ok {
				if !send(bookmark) {
					return
				}
			}

			if !send(watch.Event{Type: ev.Type, Object: tenant}) {
				return
			}
		}

		// Backing watcher closed: flush the terminating bookmark if still pending.
		if bookmark, ok := bookmarker.OnClose(); ok {
			send(bookmark)
		}
	}()

	return proxy, nil
}

// -----------------------------------------------------------------------------
// TableConvertor
// -----------------------------------------------------------------------------

func (r *REST) ConvertToTable(_ context.Context, obj runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	now := time.Now()
	row := func(o *corev1alpha1.TenantSecret) metav1.TableRow {
		return metav1.TableRow{
			Cells:  []any{o.Name, o.Type, duration.HumanDuration(now.Sub(o.CreationTimestamp.Time))},
			Object: runtime.RawExtension{Object: o},
		}
	}

	tbl := &metav1.Table{
		TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "Table"},
		ColumnDefinitions: []metav1.TableColumnDefinition{
			{Name: "NAME", Type: "string"},
			{Name: "TYPE", Type: "string"},
			{Name: "AGE", Type: "string"},
		},
	}

	switch v := obj.(type) {
	case *corev1alpha1.TenantSecretList:
		for i := range v.Items {
			tbl.Rows = append(tbl.Rows, row(&v.Items[i]))
		}
		tbl.ResourceVersion = v.ResourceVersion
	case *corev1alpha1.TenantSecret:
		tbl.Rows = append(tbl.Rows, row(v))
		tbl.ResourceVersion = v.ResourceVersion
	default:
		return nil, notAcceptable{r.gvr.GroupResource(), fmt.Sprintf("unexpected %T", obj)}
	}
	return tbl, nil
}

// -----------------------------------------------------------------------------
// Boiler-plate
// -----------------------------------------------------------------------------

func (*REST) Destroy() {}

type notAcceptable struct {
	resource schema.GroupResource
	message  string
}

func (e notAcceptable) Error() string { return e.message }
func (e notAcceptable) Status() metav1.Status {
	return metav1.Status{
		Status:  metav1.StatusFailure,
		Code:    http.StatusNotAcceptable,
		Reason:  metav1.StatusReason("NotAcceptable"),
		Message: e.message,
	}
}
