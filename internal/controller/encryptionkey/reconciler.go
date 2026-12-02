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

// Package encryptionkey looks after tenants' volume encryption keys.
//
// For every tenant namespace it reads the encryption section of the
// Tenant's values and, in the platform mode,
//
//   - writes the key Secret, a random KEK and its ID, when the first claim
//     in a StorageClass labelled tenant-key appears and the namespace has
//     no key, with a create, so two claims at once write it once;
//   - moves it aside for Locked, and back for Active;
//   - for Destroyed, moves it aside stamped with a deletion time
//     encryptionkey.DeletionGrace ahead, and deletes it after that, but
//     never while a volume under it is open, since an open volume still
//     reads its data; Active before the deletion cancels it;
//   - puts back the label that keeps it out of Velero backups.
//
// In the external mode, and for any key Secret it did not write, it never
// creates, moves, deletes or reads one. For every tenant it works out the
// EncryptionKey condition and counts what is under the key: volumes through
// every enabled storage driver, those of them attached to a node, their
// snapshots, and the copies still in ciphertext (raw-ciphertext volumes and
// completed Velero data uploads of tenant-key claims, best effort).
//
// For StorageClasses it labels each with what it does with tenant keys,
// reports a tenant-key option a driver refuses to claim, such as one that
// takes the Secret from a fixed namespace, and keeps Velero's node-agent
// mapping every tenant-key class to a raw-ciphertext class, so a backup copy
// of a tenant-key volume is read without opening it and stays ciphertext.
//
// The controller does not create StorageClasses. It watches key Secrets as
// metadata from a cache that holds no data, and reads the data of a Secret
// it wrote only to move it between its two names.
package encryptionkey

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const (
	// countRequeue refreshes the counts; attachments change as pods come
	// and go, so the open count is a few minutes old at most.
	countRequeue = 5 * time.Minute

	// RawCiphertextClassAnnotation on a tenant-key StorageClass names the
	// raw-ciphertext class its backup copies are made in, where the
	// driver has more than one.
	RawCiphertextClassAnnotation = "encryption.cozystack.io/raw-ciphertext-class"
)

var (
	veleroDataUploads = schema.GroupVersionKind{Group: "velero.io", Version: "v2alpha1", Kind: "DataUploadList"}
	volumeSnapshot    = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
)

// Status is what the controller found for one tenant's key: the
// EncryptionKey condition and the counts. A count is nil while it is unknown.
type Status struct {
	Namespace string
	Mode      encryptionkey.Mode
	// KEKID is the ID of a key the controller wrote; empty otherwise,
	// since it never reads another Secret.
	KEKID             string
	Reason            encryptionkey.Reason
	Message           string
	Volumes           *int
	OpenVolumes       *int
	Snapshots         *int
	CiphertextBackups *int
}

// Condition is the EncryptionKey condition of s.
func (s Status) Condition() metav1.Condition {
	status := metav1.ConditionFalse
	if s.Reason.Ready() {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{Type: encryptionkey.ConditionType, Status: status, Reason: string(s.Reason), Message: s.Message}
}

// Reconciler looks after the key of every tenant namespace.
type Reconciler struct {
	// Client writes, and reads StorageClasses, claims, PersistentVolumes,
	// VolumeAttachments and HelmReleases from the manager's cache.
	client.Client
	// Reader reads uncached: Secret metadata, which the manager's cache
	// must not hold, the data of a Secret the controller moves, and what
	// drivers and Velero count.
	Reader client.Reader
	// Drivers are the storage drivers enabled on this cluster.
	Drivers []driver.Driver
	// VeleroNamespace is where Velero keeps its data uploads and node-agent.
	// Empty leaves Velero alone.
	VeleroNamespace string
	// Recorder reports what the controller does to a key, on the tenant's
	// Namespace. Nil records nothing.
	Recorder record.EventRecorder
	// Report receives the status of every tenant's key. Nil drops it.
	Report func(context.Context, Status)
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	// keys reads key Secret metadata from the metadata-only cache.
	keys client.Reader
}

func (r *Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func secretMeta() *metav1.PartialObjectMetadata {
	m := &metav1.PartialObjectMetadata{}
	m.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	return m
}

func requestFor(namespace string) []reconcile.Request {
	if namespace == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: encryptionkey.SecretName}}}
}

// SetupWithManager registers the controller. keys is a cache that holds
// Secret metadata only, so no key material is ever cached.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, keys cache.Cache) error {
	r.keys = keys
	atKeyName := predicate.NewTypedPredicateFuncs(func(o *metav1.PartialObjectMetadata) bool {
		return o.GetName() == encryptionkey.SecretName || o.GetName() == encryptionkey.DisabledSecretName
	})
	toKey := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, o *metav1.PartialObjectMetadata) []reconcile.Request {
		return requestFor(o.GetNamespace())
	})
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for _, d := range r.Drivers {
			if err := d.Setup(ctx); err != nil {
				return fmt.Errorf("setting up encryption key driver %s: %w", d.Name(), err)
			}
		}
		return nil
	})); err != nil {
		return err
	}
	// A key is written on a claim, held back while its volumes are
	// attached, and reported with counts that follow claims, attachments
	// and snapshots, so each of them requeues the key of its namespace; a
	// Tenant's values requeue the key of the Tenant's namespace. The
	// periodic requeue catches what is not watched, such as blockstor's
	// own resource definitions and Velero's uploads.
	b := ctrl.NewControllerManagedBy(mgr).
		Named("encryptionkey").
		WatchesRawSource(source.Kind(keys, secretMeta(), toKey, atKeyName)).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(keyOfObject)).
		Watches(&storagev1.VolumeAttachment{}, handler.EnqueueRequestsFromMapFunc(r.keyOfAttachment)).
		Watches(&helmv2.HelmRelease{}, handler.EnqueueRequestsFromMapFunc(keyOfRelease))
	if _, err := mgr.GetRESTMapper().RESTMapping(volumeSnapshot.GroupKind(), volumeSnapshot.Version); err == nil {
		snap := &metav1.PartialObjectMetadata{}
		snap.SetGroupVersionKind(volumeSnapshot)
		b = b.WatchesMetadata(snap, handler.EnqueueRequestsFromMapFunc(keyOfObject))
	} else if !meta.IsNoMatchError(err) {
		return err
	}
	if err := b.Complete(r); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("encryptionkey-storageclass").
		For(&storagev1.StorageClass{}).
		Complete(&ClassReconciler{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Drivers: r.Drivers, VeleroNamespace: r.VeleroNamespace, Recorder: r.Recorder})
}

func keyOfObject(_ context.Context, o client.Object) []reconcile.Request {
	return requestFor(o.GetNamespace())
}

// keyOfAttachment maps a VolumeAttachment to the key of the namespace of
// the claim its volume is bound to.
func (r *Reconciler) keyOfAttachment(ctx context.Context, o client.Object) []reconcile.Request {
	va, ok := o.(*storagev1.VolumeAttachment)
	if !ok || va.Spec.Source.PersistentVolumeName == nil {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	if err := r.Get(ctx, types.NamespacedName{Name: *va.Spec.Source.PersistentVolumeName}, pv); err != nil || pv.Spec.ClaimRef == nil {
		return nil
	}
	return requestFor(pv.Spec.ClaimRef.Namespace)
}

// readMeta reads the metadata of the Secret at name, whoever wrote it.
func (r *Reconciler) readMeta(ctx context.Context, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	m := secretMeta()
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, m); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !m.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return m, nil
}

func ours(m *metav1.PartialObjectMetadata) *metav1.PartialObjectMetadata {
	if m != nil && encryptionkey.Ours(m.Name, m.Labels) {
		return m
	}
	return nil
}

// Reconcile brings one tenant's key in line with its Tenant's values.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	namespace := req.Namespace
	hr, err := r.tenantOf(ctx, namespace)
	if err != nil || hr == nil {
		return ctrl.Result{}, err
	}
	settings, err := settingsOf(hr)
	if err != nil {
		r.event(namespace, corev1.EventTypeWarning, "EncryptionSettingsUnreadable", "%v; the key is left as it is", err)
		return ctrl.Result{}, nil
	}
	enabled, err := r.readMeta(ctx, namespace, encryptionkey.SecretName)
	if err != nil {
		return ctrl.Result{}, err
	}
	disabled, err := r.readMeta(ctx, namespace, encryptionkey.DisabledSecretName)
	if err != nil {
		return ctrl.Result{}, err
	}
	u := r.usage(ctx, namespace)
	st := Status{
		Namespace: namespace, Mode: settings.Mode,
		Volumes: u.volumes, OpenVolumes: u.open, Snapshots: u.snapshots, CiphertextBackups: u.backups,
	}

	res, err := r.apply(ctx, namespace, settings, enabled, disabled, u, &st)
	if err != nil {
		return ctrl.Result{}, err
	}
	if r.Report != nil && st.Reason != "" {
		r.Report(ctx, st)
	}
	if res.IsZero() {
		res.RequeueAfter = countRequeue
	}
	return res, nil
}

// apply does what settings ask of the key and fills in st.
func (r *Reconciler) apply(ctx context.Context, namespace string, settings encryptionkey.Settings,
	enabled, disabled *metav1.PartialObjectMetadata, u usage, st *Status) (ctrl.Result, error) {
	if enabled != nil && ours(enabled) == nil {
		st.Reason, st.Message = encryptionkey.ReasonExternal, fmt.Sprintf("%s was written by someone else and is left alone", encryptionkey.SecretName)
		return ctrl.Result{}, nil
	}
	if settings.Mode == encryptionkey.ModeExternal {
		if enabled != nil {
			st.Reason, st.Message = encryptionkey.ReasonExternal, fmt.Sprintf("encryption.mode is external; %s is left alone", encryptionkey.SecretName)
		} else {
			st.Reason, st.Message = encryptionkey.ReasonKeyMissing, fmt.Sprintf("encryption.mode is external and nobody has written %s", encryptionkey.SecretName)
		}
		return ctrl.Result{}, nil
	}

	foreignAside := disabled != nil && ours(disabled) == nil
	rec, stale, ok := encryptionkey.Settle(enabled, ours(disabled))
	if !ok {
		r.event(namespace, corev1.EventTypeWarning, "EncryptionKeyTangled",
			"both %s and %s hold a key and neither was copied from the other; remove the one that does not hold the tenant's key",
			encryptionkey.SecretName, encryptionkey.DisabledSecretName)
		st.Reason, st.Message = encryptionkey.ReasonKeyMissing, "two key Secrets and no way to tell which holds the key"
		return ctrl.Result{}, nil
	}
	if stale != nil {
		uid := stale.UID
		if err := r.Delete(ctx, stale, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}
	if rec != nil {
		st.KEKID = rec.Annotations[encryptionkey.KEKIDAnnotation]
		if err := r.keepLabels(ctx, rec); err != nil {
			return ctrl.Result{}, err
		}
	}
	moveAside := func() bool {
		if foreignAside {
			r.event(namespace, corev1.EventTypeWarning, "EncryptionKeyNotMoved",
				"%s exists and was not written by cozystack-controller, so the key cannot be moved aside; remove it", encryptionkey.DisabledSecretName)
		}
		return !foreignAside
	}

	switch settings.State {
	case encryptionkey.Active:
		return r.activate(ctx, namespace, rec, u, st)
	case encryptionkey.Locked:
		st.Reason, st.Message = encryptionkey.ReasonKeyLocked, "encryption.state is Locked; the key is withheld from kubelet"
		switch {
		case rec == nil:
			st.Reason, st.Message = encryptionkey.ReasonKeyMissing, "no key yet; none is written while encryption.state is Locked"
		case rec.Name == encryptionkey.SecretName:
			if !moveAside() {
				return ctrl.Result{}, nil
			}
			if _, err := r.move(ctx, rec, encryptionkey.DisabledSecretName, nil, []string{encryptionkey.DeletionAtAnnotation}); err != nil {
				return ctrl.Result{}, err
			}
			r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyLocked", "the key is withheld from kubelet; volumes open now stay open until their pod stops")
		case rec.Annotations[encryptionkey.DeletionAtAnnotation] != "":
			if err := r.annotate(ctx, rec, nil, []string{encryptionkey.DeletionAtAnnotation}); err != nil {
				return ctrl.Result{}, err
			}
			r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyDestroyCancelled", "the scheduled destruction is cancelled; the key stays locked")
		}
		return ctrl.Result{}, nil
	case encryptionkey.Destroyed:
		return r.destroy(ctx, namespace, rec, u, st, moveAside)
	}
	return ctrl.Result{}, nil
}

// activate puts the key under the name kubelet reads, writing it on the
// tenant's first tenant-key claim.
func (r *Reconciler) activate(ctx context.Context, namespace string, rec *metav1.PartialObjectMetadata, u usage, st *Status) (ctrl.Result, error) {
	st.Reason, st.Message = encryptionkey.ReasonKeyActive, "the platform key is in place"
	switch {
	case rec == nil:
		claimed, err := r.hasTenantKeyClaim(ctx, namespace)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !claimed {
			st.Reason, st.Message = encryptionkey.ReasonKeyMissing, "no volume in a tenant-key class yet"
			return ctrl.Result{}, nil
		}
		sec, err := encryptionkey.NewSecret(namespace)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Create(ctx, sec); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Someone else wrote it first; read it again.
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		st.KEKID = sec.Annotations[encryptionkey.KEKIDAnnotation]
		r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyCreated", "wrote a new key with ID %s for the first volume in a tenant-key class", st.KEKID)
	case rec.Name == encryptionkey.DisabledSecretName:
		cancelled := rec.Annotations[encryptionkey.DeletionAtAnnotation] != ""
		if _, err := r.move(ctx, rec, encryptionkey.SecretName, nil, []string{encryptionkey.DeletionAtAnnotation}); err != nil {
			return ctrl.Result{}, err
		}
		if cancelled {
			r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyDestroyCancelled", "the scheduled destruction is cancelled and the key is in use again")
		} else {
			r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyUnlocked", "the key is in use again")
		}
	default:
		if err := r.project(ctx, rec, u.byDriver); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// destroy withholds the key at once and deletes it once the grace period
// has passed and no volume under it is open.
func (r *Reconciler) destroy(ctx context.Context, namespace string, rec *metav1.PartialObjectMetadata, u usage, st *Status, moveAside func() bool) (ctrl.Result, error) {
	if rec == nil {
		st.Reason, st.Message = encryptionkey.ReasonKeyDestroyed, "encryption.state is Destroyed and there is no key"
		return ctrl.Result{}, nil
	}
	at, scheduled := encryptionkey.DeletionAt(rec.Annotations)
	if rec.Name == encryptionkey.SecretName || !scheduled {
		at = r.now().UTC().Truncate(time.Second).Add(encryptionkey.DeletionGrace)
		set := map[string]string{encryptionkey.DeletionAtAnnotation: at.Format(time.RFC3339)}
		if rec.Name == encryptionkey.SecretName {
			if !moveAside() {
				st.Reason, st.Message = encryptionkey.ReasonKeyActive, fmt.Sprintf("the key cannot be moved aside while %s is taken", encryptionkey.DisabledSecretName)
				return ctrl.Result{}, nil
			}
			if _, err := r.move(ctx, rec, encryptionkey.DisabledSecretName, set, nil); err != nil {
				return ctrl.Result{}, err
			}
		} else if err := r.annotate(ctx, rec, set, nil); err != nil {
			return ctrl.Result{}, err
		}
		r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyDestroyScheduled",
			"the key is withheld from kubelet and is deleted at %s; set encryption.state to Active before then to cancel", at.Format(time.RFC3339))
	}
	if wait := at.Sub(r.now()); wait > 0 {
		st.Reason, st.Message = encryptionkey.ReasonDestroyPending, "the key is deleted at "+at.UTC().Format(time.RFC3339)
		return ctrl.Result{RequeueAfter: min(wait, countRequeue)}, nil
	}
	if u.open == nil || *u.open > 0 {
		st.Reason = encryptionkey.ReasonVolumesOpen
		st.Message = "the key is due for deletion and is kept until the volumes under it are closed"
		if u.open == nil {
			st.Message = "the key is due for deletion and is kept until the volumes under it can be counted as closed"
		}
		return ctrl.Result{RequeueAfter: countRequeue}, nil
	}
	uid, rv := rec.UID, rec.ResourceVersion
	if err := r.Delete(ctx, rec, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}
	log.FromContext(ctx).Info("destroyed a tenant encryption key", "namespace", namespace)
	r.event(namespace, corev1.EventTypeNormal, "EncryptionKeyDestroyed",
		"the volume encryption key was deleted as scheduled; nothing under it opens again once etcd backups that still hold it have expired")
	st.Reason, st.Message, st.KEKID = encryptionkey.ReasonKeyDestroyed, "the key is deleted", ""
	return ctrl.Result{}, nil
}

// hasTenantKeyClaim tells whether namespace has a claim in a StorageClass
// labelled tenant-key.
func (r *Reconciler) hasTenantKeyClaim(ctx context.Context, namespace string) (bool, error) {
	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, claims, client.InNamespace(namespace)); err != nil {
		return false, err
	}
	if len(claims.Items) == 0 {
		return false, nil
	}
	classes := &storagev1.StorageClassList{}
	if err := r.List(ctx, classes, client.MatchingLabels{encryptionkey.ModeLabel: encryptionkey.ModeTenantKey}); err != nil {
		return false, err
	}
	tenantKey := map[string]bool{}
	for _, sc := range classes.Items {
		tenantKey[sc.Name] = true
	}
	for _, c := range claims.Items {
		if c.DeletionTimestamp.IsZero() && c.Spec.StorageClassName != nil && tenantKey[*c.Spec.StorageClassName] {
			return true, nil
		}
	}
	return false, nil
}

// keepLabels puts back the labels of a Secret the controller wrote, the
// one that keeps it out of Velero backups among them.
func (r *Reconciler) keepLabels(ctx context.Context, rec *metav1.PartialObjectMetadata) error {
	missing := map[string]any{}
	for k, v := range encryptionkey.Labels() {
		if rec.Labels[k] != v {
			missing[k] = v
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return r.mergePatch(ctx, rec, map[string]any{"labels": missing})
}

// annotate sets and drops annotations of the Secret the controller wrote,
// in one merge patch conditional on the version read.
func (r *Reconciler) annotate(ctx context.Context, rec *metav1.PartialObjectMetadata, set map[string]string, drop []string) error {
	ann := map[string]any{}
	for k, v := range set {
		ann[k] = v
	}
	for _, k := range drop {
		if _, ok := rec.Annotations[k]; ok {
			ann[k] = nil
		}
	}
	if len(ann) == 0 {
		return nil
	}
	return r.mergePatch(ctx, rec, map[string]any{"annotations": ann})
}

func (r *Reconciler) mergePatch(ctx context.Context, rec *metav1.PartialObjectMetadata, md map[string]any) error {
	md["resourceVersion"] = rec.ResourceVersion
	body, err := json.Marshal(map[string]any{"metadata": md})
	if err != nil {
		return err
	}
	target := secretMeta()
	target.Namespace, target.Name = rec.Namespace, rec.Name
	if err := r.Patch(ctx, target, client.RawPatch(types.MergePatchType, body)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return fmt.Errorf("encryption key %s/%s changed while it was updated: %w", rec.Namespace, rec.Name, err)
		}
		return err
	}
	rec.ResourceVersion = target.ResourceVersion
	if v, ok := md["labels"].(map[string]any); ok {
		if rec.Labels == nil {
			rec.Labels = map[string]string{}
		}
		for k, x := range v {
			rec.Labels[k], _ = x.(string)
		}
	}
	return nil
}

// move puts the Secret the controller wrote under the name to: it copies
// it there, naming the original, and deletes the original on the version
// it copied. If the original changed meanwhile, the copy is withdrawn and
// the move is retried. A move that dies in between leaves both, and the
// next reconcile deletes the original (encryptionkey.Settle).
func (r *Reconciler) move(ctx context.Context, rec *metav1.PartialObjectMetadata, to string, set map[string]string, drop []string) (*corev1.Secret, error) {
	src := &corev1.Secret{}
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: rec.Namespace, Name: rec.Name}, src); err != nil {
		return nil, err
	}
	if src.UID != rec.UID || src.ResourceVersion != rec.ResourceVersion || !encryptionkey.Ours(src.Name, src.Labels) {
		return nil, fmt.Errorf("encryption key %s/%s changed while it was moved", rec.Namespace, rec.Name)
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
	maps.Copy(labels, encryptionkey.Labels())
	dst := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: to, Namespace: src.Namespace, Labels: labels, Annotations: ann},
		Type:       src.Type,
		Data:       src.Data,
	}
	if err := r.Create(ctx, dst); err != nil {
		return nil, err
	}
	uid, rv := src.UID, src.ResourceVersion
	if err := r.Delete(ctx, src, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			copyUID := dst.UID
			if werr := r.Delete(ctx, dst, client.Preconditions{UID: &copyUID}); werr != nil && !apierrors.IsNotFound(werr) {
				return nil, werr
			}
			return nil, fmt.Errorf("encryption key %s/%s changed while it was moved: %w", rec.Namespace, rec.Name, err)
		}
		return nil, err
	}
	return dst, nil
}

// project lets each driver in use put the key into its own shape. A driver
// is in use while it claims a StorageClass or still counts volumes; one that
// is not keeps no copy of the key.
func (r *Reconciler) project(ctx context.Context, rec *metav1.PartialObjectMetadata, counts map[string]int) error {
	if len(r.Drivers) == 0 {
		return nil
	}
	classes := &storagev1.StorageClassList{}
	if err := r.List(ctx, classes); err != nil {
		return err
	}
	key := driver.Key{
		Namespace:  rec.Namespace,
		SecretName: rec.Name,
		KEKID:      rec.Annotations[encryptionkey.KEKIDAnnotation],
	}
	for _, d := range r.Drivers {
		inUse := counts[d.Name()] > 0
		for i := range classes.Items {
			if ok, _ := d.ClaimsClass(&classes.Items[i]); ok {
				inUse = true
				break
			}
		}
		if !inUse {
			continue
		}
		if err := d.Project(ctx, key); err != nil {
			return fmt.Errorf("projecting encryption key %s/%s for %s: %w", rec.Namespace, rec.Name, d.Name(), err)
		}
	}
	return nil
}

func (r *Reconciler) event(namespace, kind, reason, format string, args ...any) {
	if r.Recorder == nil {
		return
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	r.Recorder.Eventf(ns, kind, reason, format, args...)
}
