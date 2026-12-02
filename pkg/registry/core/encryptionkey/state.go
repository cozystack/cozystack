// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/dryrun"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

// A key is enabled while its Secret is under encryptionkey.SecretName, the
// one name a tenant-key StorageClass gives kubelet, and disabled while it is
// under encryptionkey.DisabledSecretName, which nothing reads. Kubernetes
// cannot rename a Secret, so the key moves by copy: the copy is created
// naming the original, then the original is deleted on the version that was
// copied. A move that dies between the two leaves both, and the next write,
// here or in cozystack-controller, deletes the original (encryptionkey.Settle).
// A move reads the key's data to copy it, and never returns it.

// Delete schedules the key's destruction: it disables the key now and
// records when cozystack-controller destroys it, wrapped KEK included, after
// which nothing under it opens again, even with the same passphrase. The
// wait is encryptionkey.DeletionGrace unless the caller asks for a longer
// one in gracePeriodSeconds. While the key counts any volume, snapshot or
// ciphertext backup, or has not been counted, the caller has to name the
// version it read in the preconditions, so a bare delete cannot schedule
// data loss by mistake.
func (r *REST) Delete(ctx context.Context, name string, deleteValidation rest.ValidateObjectFunc, options *metav1.DeleteOptions) (runtime.Object, bool, error) {
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, false, err
	}
	l, err := r.settled(ctx, ns, name)
	if err != nil {
		return nil, false, err
	}
	if l.record == nil {
		return nil, false, r.notSet(name)
	}
	key := toKey(l.record)
	if deleteValidation != nil {
		if err := deleteValidation(ctx, &key); err != nil {
			return nil, false, err
		}
	}
	var precondition string
	if options != nil && options.Preconditions != nil && options.Preconditions.ResourceVersion != nil {
		precondition = *options.Preconditions.ResourceVersion
	}
	if err := r.checkPrecondition(name, precondition, l.record); err != nil {
		return nil, false, err
	}
	if key.Status.State == corev1alpha1.EncryptionKeyPendingDeletion {
		return &key, false, nil
	}
	grace := encryptionkey.DeletionGrace
	if options != nil && options.GracePeriodSeconds != nil {
		grace = time.Duration(*options.GracePeriodSeconds) * time.Second
		if grace < encryptionkey.DeletionGrace || grace > encryptionkey.MaxDeletionGrace {
			return nil, false, apierrors.NewBadRequest(fmt.Sprintf(
				"an encryption key is destroyed %s to %s after it is deleted; gracePeriodSeconds must be %d to %d",
				encryptionkey.DeletionGrace, encryptionkey.MaxDeletionGrace,
				int64(encryptionkey.DeletionGrace/time.Second), int64(encryptionkey.MaxDeletionGrace/time.Second)))
		}
	}
	if precondition == "" {
		if err := r.confirmDeletion(name, key.Status, grace, l.record.ResourceVersion); err != nil {
			return nil, false, err
		}
	}
	at := r.now().UTC().Truncate(time.Second).Add(grace)
	set := map[string]string{encryptionkey.DeletionAtAnnotation: at.Format(time.RFC3339)}
	if options != nil && dryrun.IsDryRun(options.DryRun) {
		return r.preview(l.record, encryptionkey.DisabledSecretName, set, nil), false, nil
	}
	next, err := r.transition(ctx, l.record, encryptionkey.DisabledSecretName, set, nil)
	if err != nil {
		return nil, false, err
	}
	out := toKey(next)
	return &out, false, nil
}

// confirmDeletion refuses a delete without preconditions while anything is
// under the key, or before it is counted, naming all of it, so the caller
// sees what it is about to lose before confirming.
func (r *REST) confirmDeletion(name string, st corev1alpha1.EncryptionKeyStatus, grace time.Duration, rv string) error {
	counts := []struct {
		n    *int32
		what string
	}{
		{st.Volumes, "volumes"}, {st.OpenVolumes, "of them attached to a node now"},
		{st.Snapshots, "snapshots"}, {st.CiphertextBackups, "ciphertext backups"},
	}
	var parts []string
	unknown, held := false, false
	for _, c := range counts {
		if c.n == nil {
			unknown = true
			parts = append(parts, "an unknown number of "+c.what)
			continue
		}
		held = held || *c.n > 0
		parts = append(parts, strconv.Itoa(int(*c.n))+" "+c.what)
	}
	if !unknown && !held {
		return nil
	}
	reason := corev1alpha1.EncryptionKeyReasonKeyInUse
	if st.OpenVolumes != nil && *st.OpenVolumes > 0 {
		reason = corev1alpha1.EncryptionKeyReasonVolumesOpen
	}
	return r.refuse(http.StatusConflict, metav1.StatusReasonConflict, reason, fmt.Sprintf(
		"encryption key %s encrypts %s; they stop opening at once and never open again once the key is destroyed %s later; repeat the delete with preconditions.resourceVersion %s to confirm",
		name, strings.Join(parts, ", "), grace, rv))
}

func (r *REST) checkPrecondition(name, precondition string, record *metav1.PartialObjectMetadata) error {
	if precondition != "" && precondition != record.ResourceVersion {
		return r.refuse(http.StatusConflict, metav1.StatusReasonConflict, corev1alpha1.EncryptionKeyReasonPreconditionFailed,
			fmt.Sprintf("encryption key %s changed since resourceVersion %s", name, precondition))
	}
	return nil
}

// preview is the record a transition would leave, for a dry run.
func (r *REST) preview(record *metav1.PartialObjectMetadata, to string, set map[string]string, drop []string) *corev1alpha1.EncryptionKey {
	m := record.DeepCopy()
	m.Name = to
	m.Annotations = maps.Clone(m.Annotations)
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	maps.Copy(m.Annotations, set)
	for _, k := range drop {
		delete(m.Annotations, k)
	}
	key := toKey(m)
	return &key
}

// transition brings the key's Secret to the name to with the annotations set
// and drop applied: in place when it is already there, by a move otherwise.
func (r *REST) transition(ctx context.Context, record *metav1.PartialObjectMetadata, to string, set map[string]string, drop []string) (*metav1.PartialObjectMetadata, error) {
	if record.Name == to {
		return r.annotate(ctx, record, set, drop)
	}
	return r.move(ctx, record, to, set, drop)
}

// annotate changes the annotations of the key's Secret in one merge patch
// conditional on the version read, and puts back any of its labels that
// went missing.
func (r *REST) annotate(ctx context.Context, record *metav1.PartialObjectMetadata, set map[string]string, drop []string) (*metav1.PartialObjectMetadata, error) {
	ann := map[string]any{}
	for k, v := range set {
		ann[k] = v
	}
	for _, k := range drop {
		if _, ok := record.Annotations[k]; ok {
			ann[k] = nil
		}
	}
	labels := map[string]any{}
	for k, v := range encryptionkey.Labels() {
		if record.Labels[k] != v {
			labels[k] = v
		}
	}
	if len(ann) == 0 && len(labels) == 0 {
		return record, nil
	}
	md := map[string]any{"resourceVersion": record.ResourceVersion}
	if len(ann) > 0 {
		md["annotations"] = ann
	}
	if len(labels) > 0 {
		md["labels"] = labels
	}
	body, err := json.Marshal(map[string]any{"metadata": md})
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	target := secretMeta()
	target.Namespace, target.Name = record.Namespace, record.Name
	if err := r.c.Patch(ctx, target, client.RawPatch(types.MergePatchType, body)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil, r.inFlight()
		}
		return nil, err
	}
	return target, nil
}

// move copies the key's Secret to the name to and deletes the original on
// the version it copied. If the original changed meanwhile, the copy is
// withdrawn and the caller retries.
func (r *REST) move(ctx context.Context, record *metav1.PartialObjectMetadata, to string, set map[string]string, drop []string) (*metav1.PartialObjectMetadata, error) {
	src := &corev1.Secret{}
	if err := r.c.Get(ctx, types.NamespacedName{Namespace: record.Namespace, Name: record.Name}, src); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, r.inFlight()
		}
		return nil, err
	}
	if src.UID != record.UID || src.ResourceVersion != record.ResourceVersion {
		return nil, r.inFlight()
	}
	ann := maps.Clone(src.Annotations)
	if ann == nil {
		ann = map[string]string{}
	}
	maps.Copy(ann, set)
	for _, k := range drop {
		delete(ann, k)
	}
	ann[encryptionkey.MovedFromAnnotation] = string(src.UID)
	labels := maps.Clone(src.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	maps.Copy(labels, encryptionkey.Labels())
	dst := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        to,
			Namespace:   src.Namespace,
			Labels:      labels,
			Annotations: ann,
		},
		Type: src.Type,
		Data: src.Data,
	}
	if err := r.c.Create(ctx, dst); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil, r.inFlight()
		}
		return nil, err
	}
	uid, rv := src.UID, src.ResourceVersion
	if err := r.c.Delete(ctx, src, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			copyUID := dst.UID
			if werr := r.c.Delete(ctx, dst, client.Preconditions{UID: &copyUID}); werr != nil && !apierrors.IsNotFound(werr) {
				return nil, werr
			}
			return nil, r.inFlight()
		}
		return nil, err
	}
	out := secretMeta()
	dst.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	return out, nil
}

func (r *REST) inFlight() error {
	return apierrors.NewConflict(r.gvr.GroupResource(), encryptionkey.Name, fmt.Errorf("encryption key %s changed while the request was in flight; retry", encryptionkey.Name))
}

var (
	_ rest.NamedCreater             = &StateREST{}
	_ rest.Scoper                   = &StateREST{}
	_ rest.GroupVersionKindProvider = &StateREST{}
)

// StateREST is the lock or unlock subresource of an EncryptionKey. Lock
// disables the key: it is withheld from kubelet, so no volume under it opens
// until it is unlocked, while volumes already open stay open until their pod
// goes away. Unlock enables it again. Either cancels a scheduled deletion,
// leaving the key disabled or enabled. The body is an EncryptionKey whose
// metadata.resourceVersion, when set, must be the current one.
type StateREST struct {
	parent *REST
	// enable is true for unlock.
	enable bool
}

// NewLockREST returns the lock subresource storage.
func NewLockREST(parent *REST) *StateREST { return &StateREST{parent: parent} }

// NewUnlockREST returns the unlock subresource storage.
func NewUnlockREST(parent *REST) *StateREST { return &StateREST{parent: parent, enable: true} }

func (*StateREST) New() runtime.Object   { return &corev1alpha1.EncryptionKey{} }
func (*StateREST) Destroy()              {}
func (*StateREST) NamespaceScoped() bool { return true }
func (s *StateREST) GroupVersionKind(schema.GroupVersion) schema.GroupVersionKind {
	return s.parent.gvr.GroupVersion().WithKind(kindKey)
}

// Create locks or unlocks the named key.
func (s *StateREST) Create(ctx context.Context, name string, obj runtime.Object, createValidation rest.ValidateObjectFunc, options *metav1.CreateOptions) (runtime.Object, error) {
	r := s.parent
	body, ok := obj.(*corev1alpha1.EncryptionKey)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected EncryptionKey, got %T", obj))
	}
	ns, err := nsFrom(ctx)
	if err != nil {
		return nil, err
	}
	if createValidation != nil {
		if err := createValidation(ctx, body); err != nil {
			return nil, err
		}
	}
	l, err := r.settled(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	if l.record == nil {
		return nil, r.notSet(name)
	}
	if err := r.checkPrecondition(name, body.ResourceVersion, l.record); err != nil {
		return nil, err
	}
	key := toKey(l.record)
	if key.Status.DeletionAt != nil && !r.now().Before(key.Status.DeletionAt.Time) {
		return nil, r.refuse(http.StatusConflict, metav1.StatusReasonConflict, corev1alpha1.EncryptionKeyReasonKeyPendingDeletion, fmt.Sprintf(
			"encryption key %s was scheduled for destruction at %s and is being destroyed", name, key.Status.DeletionAt.UTC().Format(time.RFC3339)))
	}
	to := encryptionkey.DisabledSecretName
	if s.enable {
		to = encryptionkey.SecretName
	}
	drop := []string{encryptionkey.DeletionAtAnnotation}
	if l.record.Name == to && key.Status.DeletionAt == nil {
		return &key, nil
	}
	if options != nil && dryrun.IsDryRun(options.DryRun) {
		return r.preview(l.record, to, nil, drop), nil
	}
	next, err := r.transition(ctx, l.record, to, nil, drop)
	if err != nil {
		return nil, err
	}
	out := toKey(next)
	return &out, nil
}
