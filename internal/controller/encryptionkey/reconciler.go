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
//   - counts, through every enabled storage driver, the volumes and snapshots
//     under the key, and drops an earlier passphrase once every driver
//     reports that nothing needs it;
//   - lets drivers that need the key in another shape project it, while the
//     key is enabled;
//   - destroys a key whose scheduled deletion is due: it asks Velero to
//     delete the backups of the tenant's namespace, then deletes the key's
//     Secret, salt included, after which the volumes under it never open
//     again.
//
// It also reports, on a StorageClass, a tenant-key option a driver refuses to
// claim, such as one that takes the Secret from a fixed namespace.
//
// The controller does not create StorageClasses, and never reads a key's
// data: it watches Secret metadata from a cache that holds no data, and
// removes an earlier passphrase with a JSON patch by key name.
package encryptionkey

import (
	"context"
	"encoding/json"
	"fmt"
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

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const (
	// The node plugin replaces a keyslot when a volume is staged again, so
	// a rotation is checked every few minutes; a settled key only needs its
	// volume count refreshed now and then.
	rotationRequeue = 5 * time.Minute
	settledRequeue  = 30 * time.Minute
)

var (
	veleroBackups         = schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "BackupList"}
	veleroDeleteRequests  = schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "DeleteBackupRequestList"}
	veleroDeleteRequestGK = schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "DeleteBackupRequest"}
)

// Reconciler reconciles the Secrets of tenant encryption keys.
type Reconciler struct {
	// Client writes, and reads StorageClasses from the manager's cache.
	client.Client
	// Reader reads uncached: Secret metadata, which the manager's cache
	// must not hold, and what drivers count.
	Reader client.Reader
	// Drivers are the storage drivers enabled on this cluster.
	Drivers []driver.Driver
	// VeleroNamespace is where Velero keeps the backups a destroyed key's
	// namespace loses. Empty leaves backups alone.
	VeleroNamespace string
	// Recorder reports destruction and what cannot be reconciled. Nil
	// records nothing.
	Recorder record.EventRecorder
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	keys cache.Cache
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
// Secret metadata only, so no passphrase is ever cached.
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
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("encryptionkey").
		WatchesRawSource(source.Kind(keys, secretMeta(), toKey, isKey)).
		Complete(r); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("encryptionkey-storageclass").
		For(&storagev1.StorageClass{}).
		Complete(&ClassReconciler{Client: mgr.GetClient(), Drivers: r.Drivers, Recorder: r.Recorder})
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
			if _, _, err := r.syncRecord(ctx, rec); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: min(wait, settledRequeue)}, nil
		}
		return ctrl.Result{}, r.destroy(ctx, rec)
	}

	retired, u, err := r.syncRecord(ctx, rec)
	if err != nil {
		return ctrl.Result{}, err
	}
	if rec.Name == encryptionkey.SecretName {
		if err := r.project(ctx, rec, u.counts); err != nil {
			return ctrl.Result{}, err
		}
	}
	if retired > 0 {
		return ctrl.Result{RequeueAfter: rotationRequeue}, nil
	}
	return ctrl.Result{RequeueAfter: settledRequeue}, nil
}

func (r *Reconciler) event(obj *metav1.PartialObjectMetadata, kind, reason, format string, args ...any) {
	if r.Recorder == nil || obj == nil {
		return
	}
	r.Recorder.Eventf(obj, kind, reason, format, args...)
}

// usage is what every enabled driver holds under a key.
type usage struct {
	counts   map[string]int
	total    int
	inUse    map[string]bool
	complete bool
	// failed: some driver could not count, so the count is unknown.
	failed bool
}

func (r *Reconciler) usage(ctx context.Context, namespace string) usage {
	u := usage{counts: map[string]int{}, inUse: map[string]bool{}, complete: true}
	for _, d := range r.Drivers {
		got, err := d.Usage(ctx, namespace)
		if err != nil {
			log.FromContext(ctx).Error(err, "counting volumes under an encryption key", "driver", d.Name(), "namespace", namespace)
			u.failed, u.complete = true, false
			continue
		}
		u.counts[d.Name()] = got.Volumes
		u.total += got.Volumes
		if !got.Complete || (!d.Capabilities().ReportsKeyVersions && got.Volumes > 0) {
			u.complete = false
		}
		for id := range got.InUse {
			u.inUse[id] = true
		}
	}
	return u
}

// syncRecord counts the volumes under the key and drops each earlier
// passphrase that no driver reports a need for, in one patch conditional on
// the Secret version read. It returns how many earlier passphrases remain,
// and the count.
func (r *Reconciler) syncRecord(ctx context.Context, rec *metav1.PartialObjectMetadata) (int, usage, error) {
	retired := encryptionkey.ParseKeyIDs(rec.Annotations[encryptionkey.RetiredKeyIDsAnnotation])
	u := r.usage(ctx, rec.Namespace)
	keep := retired
	if u.complete {
		keep = slices.DeleteFunc(slices.Clone(retired), func(id string) bool { return !u.inUse[id] })
	}
	volumes, byDriver := "", ""
	if !u.failed {
		volumes = strconv.Itoa(u.total)
		raw, err := json.Marshal(u.counts)
		if err != nil {
			return len(retired), u, err
		}
		byDriver = string(raw)
	}
	if len(keep) == len(retired) && volumes == rec.Annotations[encryptionkey.VolumesAnnotation] &&
		byDriver == rec.Annotations[encryptionkey.VolumesByDriverAnnotation] {
		return len(retired), u, nil
	}

	ops := []map[string]any{{"op": "replace", "path": "/metadata/resourceVersion", "value": rec.ResourceVersion}}
	for _, id := range retired {
		if !slices.Contains(keep, id) {
			ops = append(ops, map[string]any{"op": "remove", "path": "/data/" + escape(encryptionkey.RetiredKeyPrefix+id)})
		}
	}
	ops = append(ops, annotationOp(rec, encryptionkey.RetiredKeyIDsAnnotation, encryptionkey.FormatKeyIDs(keep))...)
	ops = append(ops, annotationOp(rec, encryptionkey.VolumesAnnotation, volumes)...)
	ops = append(ops, annotationOp(rec, encryptionkey.VolumesByDriverAnnotation, byDriver)...)
	if v, ok := rec.Annotations[encryptionkey.VerifiersAnnotation]; ok {
		ids := append([]string{rec.Annotations[encryptionkey.KeyIDAnnotation]}, keep...)
		ops = append(ops, annotationOp(rec, encryptionkey.VerifiersAnnotation, encryptionkey.FormatVerifiers(encryptionkey.ParseVerifiers(v), ids))...)
	}
	body, err := json.Marshal(ops)
	if err != nil {
		return len(retired), u, err
	}
	target := secretMeta()
	target.Namespace, target.Name = rec.Namespace, rec.Name
	if err := r.Patch(ctx, target, client.RawPatch(types.JSONPatchType, body)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return len(retired), u, fmt.Errorf("encryption key %s/%s changed while its record was updated: %w", rec.Namespace, rec.Name, err)
		}
		return len(retired), u, err
	}
	if dropped := len(retired) - len(keep); dropped > 0 {
		log.FromContext(ctx).Info("dropped earlier passphrases no volume uses", "namespace", rec.Namespace, "dropped", dropped)
	}
	return len(keep), u, nil
}

// project lets each driver in use put the key into its own shape. A driver
// is in use while it claims a StorageClass or still counts volumes; one that
// is not keeps no copy of any passphrase.
func (r *Reconciler) project(ctx context.Context, rec *metav1.PartialObjectMetadata, counts map[string]int) error {
	classes := &storagev1.StorageClassList{}
	if err := r.List(ctx, classes); err != nil {
		return err
	}
	key := driver.Key{
		Namespace:  rec.Namespace,
		SecretName: rec.Name,
		KeyID:      rec.Annotations[encryptionkey.KeyIDAnnotation],
		RetiredIDs: encryptionkey.ParseKeyIDs(rec.Annotations[encryptionkey.RetiredKeyIDsAnnotation]),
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

// destroy carries out a scheduled deletion that is due. Backups go first:
// the key stays withheld meanwhile, so a failure here only delays the
// destruction, and once the Secret is gone nothing would come back to them.
func (r *Reconciler) destroy(ctx context.Context, rec *metav1.PartialObjectMetadata) error {
	requested, err := r.deleteBackups(ctx, rec.Namespace)
	if err != nil {
		r.event(rec, corev1.EventTypeWarning, "EncryptionKeyBackupDeletionFailed",
			"the key is due for destruction, but deleting the namespace's backups failed, so it is kept withheld and retried: %v", err)
		return err
	}
	uid := rec.UID
	if err := r.Delete(ctx, rec, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	log.FromContext(ctx).Info("destroyed a tenant encryption key", "namespace", rec.Namespace, "backupDeletionsRequested", requested)
	if r.Recorder != nil {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: rec.Namespace}}
		r.Recorder.Eventf(ns, corev1.EventTypeNormal, "EncryptionKeyDestroyed",
			"the volume encryption key was destroyed as scheduled; the volumes under it never open again; deletion requested for %d Velero backups of the namespace", requested)
	}
	return nil
}

// deleteBackups asks Velero to delete, with their data, the backups of
// namespace: those a cozystack BackupJob there made, and any other that
// includes the namespace by name. Each request is named after its backup,
// so a retry converges on the requests already made. It returns how many it
// requested.
func (r *Reconciler) deleteBackups(ctx context.Context, namespace string) (int, error) {
	if r.VeleroNamespace == "" {
		return 0, nil
	}
	backups := &unstructured.UnstructuredList{}
	backups.SetGroupVersionKind(veleroBackups)
	if err := r.Reader.List(ctx, backups, client.InNamespace(r.VeleroNamespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return 0, nil
		}
		return 0, err
	}
	requests := &unstructured.UnstructuredList{}
	requests.SetGroupVersionKind(veleroDeleteRequests)
	if err := r.Reader.List(ctx, requests, client.InNamespace(r.VeleroNamespace)); err != nil {
		return 0, err
	}
	pending := map[string]bool{}
	for _, dbr := range requests.Items {
		name, _, _ := unstructured.NestedString(dbr.Object, "spec", "backupName")
		phase, _, _ := unstructured.NestedString(dbr.Object, "status", "phase")
		if phase != "Processed" {
			pending[name] = true
		}
	}
	n := 0
	for _, b := range backups.Items {
		if !ofNamespace(&b, namespace) {
			continue
		}
		n++
		if pending[b.GetName()] {
			continue
		}
		dbr := &unstructured.Unstructured{}
		dbr.SetGroupVersionKind(veleroDeleteRequestGK)
		dbr.SetNamespace(r.VeleroNamespace)
		dbr.SetName(b.GetName())
		if err := unstructured.SetNestedField(dbr.Object, b.GetName(), "spec", "backupName"); err != nil {
			return n, err
		}
		if err := r.Create(ctx, dbr); err != nil && !apierrors.IsAlreadyExists(err) {
			return n, fmt.Errorf("requesting deletion of Velero backup %s/%s: %w", r.VeleroNamespace, b.GetName(), err)
		}
	}
	return n, nil
}

func ofNamespace(b *unstructured.Unstructured, namespace string) bool {
	if b.GetLabels()[backupsv1alpha1.OwningJobNamespaceLabel] == namespace {
		return true
	}
	included, _, _ := unstructured.NestedStringSlice(b.Object, "spec", "includedNamespaces")
	return slices.Contains(included, namespace)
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

// ClassReconciler reports, with a Warning Event on the StorageClass, a
// tenant-key option a driver will not claim, such as one that takes the
// Secret from a fixed namespace. Such a class is a plain class to every
// driver, and a platform administrator would otherwise learn that only when
// a tenant's volume comes up unencrypted or fails to stage.
type ClassReconciler struct {
	client.Client
	Drivers  []driver.Driver
	Recorder record.EventRecorder
}

func (c *ClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	sc := &storagev1.StorageClass{}
	if err := c.Get(ctx, req.NamespacedName, sc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	for _, d := range c.Drivers {
		ok, reason := d.ClaimsClass(sc)
		if ok || reason == "" {
			continue
		}
		log.FromContext(ctx).Info("not a tenant-key class", "storageClass", sc.Name, "driver", d.Name(), "reason", reason)
		if c.Recorder != nil {
			c.Recorder.Eventf(sc, corev1.EventTypeWarning, "TenantKeyOptionRefused",
				"%s does not treat this class as a tenant-key class: %s", d.Name(), reason)
		}
	}
	return ctrl.Result{}, nil
}
