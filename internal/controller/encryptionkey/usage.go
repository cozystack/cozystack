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

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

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
