// SPDX-License-Identifier: Apache-2.0

// Package encryptionkey serves core.cozystack.io/encryptionkeys, a view over
// the metadata of the Secret that holds a tenant's volume encryption key,
// with the write-only set subresource and the lock and unlock subresources.
// The view never reads the Secret's data, and nothing it serves carries a
// passphrase or the salt.
//
// Deleting the view schedules the key's destruction rather than destroying
// it: the key is disabled at once, and cozystack-controller destroys it once
// the grace period has passed.
package encryptionkey

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternal "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/duration"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
	fieldfilter "github.com/cozystack/cozystack/pkg/registry/fields"
)

var (
	_ rest.Getter               = &REST{}
	_ rest.Lister               = &REST{}
	_ rest.GracefulDeleter      = &REST{}
	_ rest.TableConvertor       = &REST{}
	_ rest.Scoper               = &REST{}
	_ rest.SingularNameProvider = &REST{}
)

const (
	singularName = "encryptionkey"
	kindKey      = "EncryptionKey"
	kindList     = "EncryptionKeyList"
)

// unavailableMessage answers a set on a cluster where no storage driver
// encrypts under a tenant key.
const unavailableMessage = "volume encryption keys need a storage driver that encrypts under them, and none is enabled on this cluster; blockstor-csi is enabled where blockstor serves the storage API"

// REST serves the encryption keys view.
type REST struct {
	// c reads and writes Secrets uncached: a cached read would answer with a
	// version a moment old, and the cozystack-api cache holds Secret data
	// this registry has no use for.
	c   client.Client
	gvr schema.GroupVersionResource
	// drivers are the storage drivers enabled on this cluster. Without one
	// a key would encrypt nothing, so it cannot be set.
	drivers []driver.Driver
	now     func() time.Time
	// verifier, newKeyID and newSalt are replaced by tests: the verifier
	// costs one Argon2id with 64 MiB per call, and the others are random.
	verifier func(salt string, passphrase []byte) (string, error)
	newKeyID func() (string, error)
	newSalt  func() ([]byte, error)
}

// NewREST creates the encryption keys storage.
func NewREST(c client.Client, drivers []driver.Driver) *REST {
	return &REST{
		c: c,
		gvr: schema.GroupVersionResource{
			Group:    corev1alpha1.GroupName,
			Version:  "v1alpha1",
			Resource: "encryptionkeys",
		},
		drivers:  drivers,
		now:      time.Now,
		verifier: encryptionkey.Verifier,
		newKeyID: encryptionkey.NewKeyID,
		newSalt:  encryptionkey.NewSalt,
	}
}

func (*REST) NamespaceScoped() bool   { return true }
func (*REST) GetSingularName() string { return singularName }
func (*REST) Destroy()                {}
func (*REST) New() runtime.Object     { return &corev1alpha1.EncryptionKey{} }
func (*REST) NewList() runtime.Object { return &corev1alpha1.EncryptionKeyList{} }
func (*REST) Kind() string            { return kindKey }
func (r *REST) GroupVersionKind(schema.GroupVersion) schema.GroupVersionKind {
	return r.gvr.GroupVersion().WithKind(kindKey)
}

func nsFrom(ctx context.Context) (string, error) {
	ns, ok := request.NamespaceFrom(ctx)
	if !ok || ns == "" {
		return "", apierrors.NewBadRequest("namespace required")
	}
	return ns, nil
}

func secretMeta() *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	return m
}

// located is what lies under a key's two Secret names.
type located struct {
	// record is the key's Secret, nil when the key is not set.
	record *metav1.PartialObjectMetadata
	// stale is the original a crashed move left behind.
	stale *metav1.PartialObjectMetadata
	// foreign is a Secret at the enabled name the API did not write.
	foreign bool
	// tangled: both names hold a key and neither was copied from the other.
	tangled bool
}

func (r *REST) readMeta(ctx context.Context, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	m := secretMeta()
	if err := r.c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, m); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return m, nil
}

// locate reads the metadata under both names of the key called name. A
// tenant has one key, so any other name locates nothing.
func (r *REST) locate(ctx context.Context, namespace, name string) (located, error) {
	var l located
	if name != encryptionkey.Name {
		return l, nil
	}
	enabled, err := r.readMeta(ctx, namespace, encryptionkey.SecretName)
	if err != nil {
		return l, err
	}
	disabled, err := r.readMeta(ctx, namespace, encryptionkey.DisabledSecretName)
	if err != nil {
		return l, err
	}
	if enabled != nil && !encryptionkey.IsKeySecret(enabled.Name, enabled.Labels) {
		l.foreign, enabled = true, nil
	}
	if disabled != nil && !encryptionkey.IsKeySecret(disabled.Name, disabled.Labels) {
		disabled = nil
	}
	var ok bool
	l.record, l.stale, ok = encryptionkey.Settle(enabled, disabled)
	l.tangled = !ok
	return l, nil
}

// settled locates the key for a write: it refuses what only a platform
// administrator can untangle and deletes what a crashed move left behind.
func (r *REST) settled(ctx context.Context, namespace, name string) (located, error) {
	l, err := r.locate(ctx, namespace, name)
	if err != nil {
		return l, err
	}
	if l.tangled {
		return l, apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
			"both %s and %s hold a key and neither was copied from the other; a platform administrator has to remove one",
			encryptionkey.SecretName, encryptionkey.DisabledSecretName))
	}
	if l.stale != nil {
		uid := l.stale.UID
		if err := r.c.Delete(ctx, l.stale, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return l, err
		}
		l.stale = nil
	}
	return l, nil
}

// toKey builds the view of a key from its Secret's metadata.
func toKey(m *metav1.PartialObjectMetadata) corev1alpha1.EncryptionKey {
	ann := m.Annotations
	st := corev1alpha1.EncryptionKeyStatus{
		KeyID:         ann[encryptionkey.KeyIDAnnotation],
		State:         corev1alpha1.EncryptionKeyState(encryptionkey.StateOf(m.Name, ann)),
		SetBy:         ann[encryptionkey.SetByAnnotation],
		RetiredKeyIDs: encryptionkey.ParseKeyIDs(ann[encryptionkey.RetiredKeyIDsAnnotation]),
	}
	if at, err := time.Parse(time.RFC3339, ann[encryptionkey.SetAtAnnotation]); err == nil {
		st.SetAt = metav1.NewTime(at)
	}
	if v, err := strconv.ParseInt(ann[encryptionkey.VolumesAnnotation], 10, 32); err == nil {
		n := int32(v)
		st.Volumes = &n
	}
	if st.State == corev1alpha1.EncryptionKeyPendingDeletion {
		if at, ok := encryptionkey.DeletionAt(ann); ok {
			t := metav1.NewTime(at)
			st.DeletionAt = &t
		}
	}
	return corev1alpha1.EncryptionKey{
		TypeMeta: metav1.TypeMeta{APIVersion: corev1alpha1.SchemeGroupVersion.String(), Kind: kindKey},
		ObjectMeta: metav1.ObjectMeta{
			Name:              encryptionkey.Name,
			Namespace:         m.Namespace,
			UID:               m.UID,
			ResourceVersion:   m.ResourceVersion,
			CreationTimestamp: m.CreationTimestamp,
		},
		Status: st,
	}
}

// volumesByDriver reads the per-driver count the controller keeps. known is
// false while it has not counted.
func volumesByDriver(m *metav1.PartialObjectMetadata) (map[string]int, bool) {
	raw, ok := m.Annotations[encryptionkey.VolumesByDriverAnnotation]
	if !ok {
		return nil, false
	}
	counts := map[string]int{}
	if err := json.Unmarshal([]byte(raw), &counts); err != nil {
		return nil, false
	}
	return counts, true
}

func (r *REST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}
	l, err := r.locate(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	if l.record == nil {
		return nil, apierrors.NewNotFound(r.gvr.GroupResource(), name)
	}
	key := toKey(l.record)
	return &key, nil
}

func (r *REST) List(ctx context.Context, opts *metainternal.ListOptions) (runtime.Object, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}
	out := &corev1alpha1.EncryptionKeyList{
		TypeMeta: metav1.TypeMeta{APIVersion: corev1alpha1.SchemeGroupVersion.String(), Kind: kindList},
	}
	fieldFilter, err := fieldfilter.ParseFieldSelector(opts.FieldSelector)
	if err != nil {
		return nil, err
	}
	if (fieldFilter.Namespace != "" && fieldFilter.Namespace != ns) || !fieldFilter.MatchesName(encryptionkey.Name) {
		return out, nil
	}
	l, err := r.locate(ctx, ns, encryptionkey.Name)
	if err != nil {
		return nil, err
	}
	if l.record != nil {
		key := toKey(l.record)
		if opts.LabelSelector == nil || opts.LabelSelector.Empty() {
			out.Items = append(out.Items, key)
		}
		out.ResourceVersion = l.record.ResourceVersion
	}
	return out, nil
}

func (r *REST) ConvertToTable(_ context.Context, object runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	table := &metav1.Table{
		ColumnDefinitions: []metav1.TableColumnDefinition{
			{Name: "Name", Type: "string", Format: "name"},
			{Name: "State", Type: "string"},
			{Name: "Key ID", Type: "string"},
			{Name: "Volumes", Type: "string"},
			{Name: "Retired", Type: "integer"},
			{Name: "Set By", Type: "string"},
			{Name: "Set", Type: "string"},
			{Name: "Deletion", Type: "string", Priority: 1},
		},
	}
	now := r.now()
	row := func(k *corev1alpha1.EncryptionKey) metav1.TableRow {
		set, volumes, deletion := "<unknown>", "<unknown>", ""
		if !k.Status.SetAt.IsZero() {
			set = duration.HumanDuration(now.Sub(k.Status.SetAt.Time))
		}
		if k.Status.Volumes != nil {
			volumes = strconv.Itoa(int(*k.Status.Volumes))
		}
		if k.Status.DeletionAt != nil {
			deletion = "in " + duration.HumanDuration(k.Status.DeletionAt.Sub(now))
		}
		return metav1.TableRow{
			Cells:  []any{k.Name, string(k.Status.State), k.Status.KeyID, volumes, int64(len(k.Status.RetiredKeyIDs)), k.Status.SetBy, set, deletion},
			Object: runtime.RawExtension{Object: k},
		}
	}
	switch v := object.(type) {
	case *corev1alpha1.EncryptionKey:
		table.Rows = append(table.Rows, row(v))
	case *corev1alpha1.EncryptionKeyList:
		table.ResourceVersion = v.ResourceVersion
		for i := range v.Items {
			table.Rows = append(table.Rows, row(&v.Items[i]))
		}
	default:
		return nil, apierrors.NewGenericServerResponse(http.StatusInternalServerError, "", r.gvr.GroupResource(), "", fmt.Sprintf("unexpected object type %T", object), 0, false)
	}
	return table, nil
}
