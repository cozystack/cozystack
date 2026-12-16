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

// Package encryptionkey keeps the record of a tenant's volume encryption key
// and carries out what the Cozystack API only schedules.
//
// The Cozystack API writes the key's Secret into the tenant's namespace. For
// each such Secret this controller
//
//   - counts what is encrypted under the key: volumes through every enabled
//     storage driver, those of them attached to a node, their snapshots, and
//     the copies still in ciphertext (raw-ciphertext volumes and completed
//     Velero data uploads of tenant-key claims, best effort);
//   - lets drivers that need the key in another shape project it, while the
//     key is enabled;
//   - destroys a key whose scheduled deletion is due by deleting its
//     Secret, after which the KEK exists nowhere and nothing under it opens
//     again, ciphertext backups included.
//
// For StorageClasses it labels each with what it does with tenant keys,
// reports a tenant-key option a driver refuses to claim, such as one that
// takes the Secret from a fixed namespace, and keeps Velero's node-agent
// mapping every tenant-key class to a raw-ciphertext class, so a backup copy
// of a tenant-key volume is read without opening it and stays ciphertext.
//
// The controller does not create StorageClasses, and never reads a key's
// data: it watches Secret metadata from a cache that holds no data.
package encryptionkey

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// Reconciler reconciles the Secrets of tenant encryption keys.
type Reconciler struct {
	// Client writes, and reads StorageClasses, PersistentVolumes and
	// VolumeAttachments from the manager's cache.
	client.Client
	// Reader reads uncached: Secret metadata, which the manager's cache
	// must not hold, and what drivers and Velero count.
	Reader client.Reader
	// Drivers are the storage drivers enabled on this cluster.
	Drivers []driver.Driver
	// VeleroNamespace is where Velero keeps its data uploads and node-agent.
	// Empty leaves Velero alone.
	VeleroNamespace string
	// Recorder reports destruction and what cannot be reconciled. Nil
	// records nothing.
	Recorder record.EventRecorder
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

// SetupWithManager registers the controller. keys is a cache that holds
// Secret metadata only, so no key material is ever cached.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, keys cache.Cache) error {
	r.keys = keys
	isKey := predicate.NewTypedPredicateFuncs(func(o *metav1.PartialObjectMetadata) bool {
		return encryptionkey.IsKeySecret(o.GetName(), o.GetLabels())
	})
	toKey := handler.TypedEnqueueRequestsFromMapFunc(func(_ context.Context, o *metav1.PartialObjectMetadata) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: encryptionkey.SecretName}}}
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
	// What the record counts changes with claims, attachments and
	// snapshots, so each of them requeues the key of its namespace; the
	// periodic requeue catches what is not watched, such as blockstor's own
	// resource definitions and Velero's uploads.
	b := ctrl.NewControllerManagedBy(mgr).
		Named("encryptionkey").
		WatchesRawSource(source.Kind(keys, secretMeta(), toKey, isKey)).
		WatchesMetadata(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(r.keyOfObject)).
		Watches(&storagev1.VolumeAttachment{}, handler.EnqueueRequestsFromMapFunc(r.keyOfAttachment))
	if _, err := mgr.GetRESTMapper().RESTMapping(volumeSnapshot.GroupKind(), volumeSnapshot.Version); err == nil {
		snap := &metav1.PartialObjectMetadata{}
		snap.SetGroupVersionKind(volumeSnapshot)
		b = b.WatchesMetadata(snap, handler.EnqueueRequestsFromMapFunc(r.keyOfObject))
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

// keyOf is the request for the key of namespace, if it has one.
func (r *Reconciler) keyOf(ctx context.Context, namespace string) []reconcile.Request {
	if namespace == "" || r.keys == nil {
		return nil
	}
	for _, name := range []string{encryptionkey.SecretName, encryptionkey.DisabledSecretName} {
		m := secretMeta()
		if err := r.keys.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, m); err == nil && encryptionkey.IsKeySecret(m.Name, m.Labels) {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: namespace, Name: encryptionkey.SecretName}}}
		}
	}
	return nil
}

func (r *Reconciler) keyOfObject(ctx context.Context, o client.Object) []reconcile.Request {
	return r.keyOf(ctx, o.GetNamespace())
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
	return r.keyOf(ctx, pv.Spec.ClaimRef.Namespace)
}

func (r *Reconciler) readMeta(ctx context.Context, namespace, name string) (*metav1.PartialObjectMetadata, error) {
	m := secretMeta()
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, m); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !encryptionkey.IsKeySecret(m.Name, m.Labels) || !m.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return m, nil
}

// Reconcile brings one tenant's key in line with its record.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	enabled, err := r.readMeta(ctx, req.Namespace, encryptionkey.SecretName)
	if err != nil {
		return ctrl.Result{}, err
	}
	disabled, err := r.readMeta(ctx, req.Namespace, encryptionkey.DisabledSecretName)
	if err != nil {
		return ctrl.Result{}, err
	}
	rec, stale, ok := encryptionkey.Settle(enabled, disabled)
	if !ok {
		r.event(enabled, corev1.EventTypeWarning, "EncryptionKeyTangled",
			"both %s and %s hold a key and neither was copied from the other; remove the one that does not hold the tenant's key",
			encryptionkey.SecretName, encryptionkey.DisabledSecretName)
		return ctrl.Result{}, nil
	}
	if stale != nil {
		uid := stale.UID
		if err := r.Delete(ctx, stale, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{Requeue: true}, nil
	}
	if rec == nil {
		return ctrl.Result{}, nil
	}

	if encryptionkey.StateOf(rec.Name, rec.Annotations) == encryptionkey.PendingDeletion {
		at, ok := encryptionkey.DeletionAt(rec.Annotations)
		if !ok {
			r.event(rec, corev1.EventTypeWarning, "EncryptionKeyDeletionUnreadable",
				"%s %q is not an RFC 3339 time, so the key is not destroyed", encryptionkey.DeletionAtAnnotation, rec.Annotations[encryptionkey.DeletionAtAnnotation])
			return ctrl.Result{}, nil
		}
		if wait := at.Sub(r.now()); wait > 0 {
			if _, err := r.syncRecord(ctx, rec); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: min(wait, countRequeue)}, nil
		}
		return ctrl.Result{}, r.destroy(ctx, rec)
	}

	u, err := r.syncRecord(ctx, rec)
	if err != nil {
		return ctrl.Result{}, err
	}
	if rec.Name == encryptionkey.SecretName {
		if err := r.project(ctx, rec, u.byDriver); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: countRequeue}, nil
}

func (r *Reconciler) event(obj *metav1.PartialObjectMetadata, kind, reason, format string, args ...any) {
	if r.Recorder == nil || obj == nil {
		return
	}
	r.Recorder.Eventf(obj, kind, reason, format, args...)
}

// usage is what is held under a key. A count is nil while it is unknown.
type usage struct {
	volumes, open, snapshots, backups *int
	byDriver                          map[string]int
}

func add(to **int, n int) {
	if *to != nil {
		**to += n
	}
}

func (r *Reconciler) usage(ctx context.Context, namespace string) usage {
	zero := func() *int { n := 0; return &n }
	u := usage{volumes: zero(), open: zero(), snapshots: zero(), backups: zero(), byDriver: map[string]int{}}
	logger := log.FromContext(ctx).WithValues("namespace", namespace)
	for _, d := range r.Drivers {
		got, err := d.Usage(ctx, namespace)
		if err != nil {
			logger.Error(err, "counting volumes under an encryption key", "driver", d.Name())
			u.volumes, u.snapshots, u.backups = nil, nil, nil
			continue
		}
		u.byDriver[d.Name()] = got.Volumes
		add(&u.volumes, got.Volumes)
		add(&u.snapshots, got.Snapshots)
		add(&u.backups, got.CiphertextCopies)
	}
	if n, err := r.openVolumes(ctx, namespace); err != nil {
		logger.Error(err, "counting attached volumes under an encryption key")
		u.open = nil
	} else {
		add(&u.open, n)
	}
	if n, err := r.dataUploads(ctx, namespace); err != nil {
		logger.Error(err, "counting Velero data uploads under an encryption key")
		u.backups = nil
	} else {
		add(&u.backups, n)
	}
	return u
}

// tenantKeyClasses names the StorageClasses some driver claims.
func (r *Reconciler) tenantKeyClasses(ctx context.Context) (map[string]bool, error) {
	classes := &storagev1.StorageClassList{}
	if err := r.List(ctx, classes); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for i := range classes.Items {
		if driver.Claiming(r.Drivers, &classes.Items[i]) != nil {
			out[classes.Items[i].Name] = true
		}
	}
	return out, nil
}

// openVolumes counts the tenant-key volumes of namespace attached to a node,
// where they are open and stay open after the key is disabled until their
// pod goes away. A volume attached to two nodes during a live migration
// counts once.
func (r *Reconciler) openVolumes(ctx context.Context, namespace string) (int, error) {
	classes, err := r.tenantKeyClasses(ctx)
	if err != nil {
		return 0, err
	}
	pvs := &corev1.PersistentVolumeList{}
	if err := r.List(ctx, pvs); err != nil {
		return 0, err
	}
	ours := map[string]bool{}
	for _, pv := range pvs.Items {
		if pv.Spec.ClaimRef != nil && pv.Spec.ClaimRef.Namespace == namespace && classes[pv.Spec.StorageClassName] {
			ours[pv.Name] = true
		}
	}
	if len(ours) == 0 {
		return 0, nil
	}
	vas := &storagev1.VolumeAttachmentList{}
	if err := r.List(ctx, vas); err != nil {
		return 0, err
	}
	open := map[string]bool{}
	for _, va := range vas.Items {
		if pv := va.Spec.Source.PersistentVolumeName; pv != nil && ours[*pv] && va.Status.Attached {
			open[*pv] = true
		}
	}
	return len(open), nil
}

// dataUploads counts the completed Velero data uploads of tenant-key claims
// of namespace: backups whose data the raw-ciphertext mapping kept in
// ciphertext under the key. It is a best effort: Velero may have expired
// some, and it does not see a copy taken any other way.
func (r *Reconciler) dataUploads(ctx context.Context, namespace string) (int, error) {
	if r.VeleroNamespace == "" {
		return 0, nil
	}
	uploads := &unstructured.UnstructuredList{}
	uploads.SetGroupVersionKind(veleroDataUploads)
	if err := r.Reader.List(ctx, uploads, client.InNamespace(r.VeleroNamespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return 0, nil
		}
		return 0, err
	}
	classes, err := r.tenantKeyClasses(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, du := range uploads.Items {
		src, _, _ := unstructured.NestedString(du.Object, "spec", "sourceNamespace")
		class, _, _ := unstructured.NestedString(du.Object, "spec", "csiSnapshot", "storageClass")
		phase, _, _ := unstructured.NestedString(du.Object, "status", "phase")
		if src == namespace && classes[class] && phase == "Completed" {
			n++
		}
	}
	return n, nil
}

func shown(n *int) string {
	if n == nil {
		return ""
	}
	return strconv.Itoa(*n)
}

// syncRecord writes the counts on the key's Secret, and puts back a label
// that keeps it out of Velero backups if someone removed it, in one patch
// conditional on the version read.
func (r *Reconciler) syncRecord(ctx context.Context, rec *metav1.PartialObjectMetadata) (usage, error) {
	u := r.usage(ctx, rec.Namespace)
	want := map[string]string{
		encryptionkey.VolumesAnnotation:           shown(u.volumes),
		encryptionkey.OpenVolumesAnnotation:       shown(u.open),
		encryptionkey.SnapshotsAnnotation:         shown(u.snapshots),
		encryptionkey.CiphertextBackupsAnnotation: shown(u.backups),
	}
	ops := []map[string]any{{"op": "replace", "path": "/metadata/resourceVersion", "value": rec.ResourceVersion}}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if want[k] != rec.Annotations[k] {
			ops = append(ops, annotationOp(rec, k, want[k])...)
		}
	}
	labels := encryptionkey.Labels()
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		if rec.Labels[k] != labels[k] {
			ops = append(ops, map[string]any{"op": "add", "path": "/metadata/labels/" + escape(k), "value": labels[k]})
		}
	}
	if len(ops) == 1 {
		return u, nil
	}
	body, err := json.Marshal(ops)
	if err != nil {
		return u, err
	}
	target := secretMeta()
	target.Namespace, target.Name = rec.Namespace, rec.Name
	if err := r.Patch(ctx, target, client.RawPatch(types.JSONPatchType, body)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return u, fmt.Errorf("encryption key %s/%s changed while its record was updated: %w", rec.Namespace, rec.Name, err)
		}
		return u, err
	}
	return u, nil
}

// project lets each driver in use put the key into its own shape. A driver
// is in use while it claims a StorageClass or still counts volumes; one that
// is not keeps no copy of the key.
func (r *Reconciler) project(ctx context.Context, rec *metav1.PartialObjectMetadata, counts map[string]int) error {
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
		inUse := counts[d.Name()] > 0 || slices.ContainsFunc(classes.Items, func(sc storagev1.StorageClass) bool {
			ok, _ := d.ClaimsClass(&sc)
			return ok
		})
		if !inUse {
			continue
		}
		if err := d.Project(ctx, key); err != nil {
			return fmt.Errorf("projecting encryption key %s/%s for %s: %w", rec.Namespace, rec.Name, d.Name(), err)
		}
	}
	return nil
}

// destroy carries out a scheduled deletion that is due: it deletes the
// key's Secret, after which the KEK exists nowhere and nothing under it
// opens again. Velero backups of the key's volumes are left to their own
// retention; they hold ciphertext that no longer opens.
func (r *Reconciler) destroy(ctx context.Context, rec *metav1.PartialObjectMetadata) error {
	uid := rec.UID
	if err := r.Delete(ctx, rec, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	log.FromContext(ctx).Info("destroyed a tenant encryption key", "namespace", rec.Namespace)
	if r.Recorder != nil {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: rec.Namespace}}
		r.Recorder.Eventf(ns, corev1.EventTypeNormal, "EncryptionKeyDestroyed",
			"the volume encryption key was destroyed as scheduled; nothing under it opens again once etcd backups that still hold it have expired")
	}
	return nil
}

func escape(s string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(s)
}

// annotationOp sets an annotation, or removes it when value is empty.
func annotationOp(rec *metav1.PartialObjectMetadata, key, value string) []map[string]any {
	path := "/metadata/annotations/" + escape(key)
	_, present := rec.Annotations[key]
	switch {
	case value == "" && present:
		return []map[string]any{{"op": "remove", "path": path}}
	case value == "":
		return nil
	}
	return []map[string]any{{"op": "add", "path": path, "value": value}}
}
