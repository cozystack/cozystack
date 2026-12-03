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

package encryptionkey

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cozystack/cozystack/internal/tenantkeydv"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

// sourceRecheck is how often a DataVolume whose source does not exist yet
// is looked at again.
const sourceRecheck = time.Minute

// DataVolumeReconciler reports on a DataVolume whose source did not exist
// when it was admitted, so the tenant-key webhooks could not check it. While
// a VolumeSnapshot it restores is missing, a Warning Event says so instead
// of the DataVolume waiting without a word; once the source appears, a
// Warning Event says if it copies across tenant keys, which blockstor-csi
// refuses, or clones a tenant-key volume into a plain class, which the
// webhook would have refused, and how to do it instead.
type DataVolumeReconciler struct {
	// Client reads DataVolumes from the manager's cache.
	client.Client
	// Reader reads sources and classes uncached.
	Reader   client.Reader
	Drivers  []driver.Driver
	Recorder record.EventRecorder
}

// SetupWithManager registers the reconciler where CDI serves DataVolumes.
func (r *DataVolumeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if _, err := mgr.GetRESTMapper().RESTMapping(tenantkeydv.DataVolume.GroupKind(), tenantkeydv.DataVolume.Version); err != nil {
		if meta.IsNoMatchError(err) {
			mgr.GetLogger().Info("CDI DataVolumes are not served; DataVolumes are not watched for tenant keys")
			return nil
		}
		return err
	}
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(tenantkeydv.DataVolume)
	return ctrl.NewControllerManagedBy(mgr).Named("encryptionkey-datavolume").For(dv).Complete(r)
}

func (r *DataVolumeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	dv := &unstructured.Unstructured{}
	dv.SetGroupVersionKind(tenantkeydv.DataVolume)
	if err := r.Get(ctx, req.NamespacedName, dv); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase"); phase == "Succeeded" || !dv.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}
	in := tenantkeydv.Inspector{Reader: r.Reader, Drivers: r.Drivers}
	f, err := in.Inspect(ctx, dv.GetNamespace(), dv)
	if err != nil {
		return ctrl.Result{}, err
	}
	switch c := f.Crossing; {
	case f.MissingSnapshot != "":
		r.warn(dv, "SourceSnapshotNotFound", "VolumeSnapshot %s does not exist; the DataVolume waits until it does", f.MissingSnapshot)
		return ctrl.Result{RequeueAfter: sourceRecheck}, nil
	case f.Unchecked != "":
		log.FromContext(ctx).V(1).Info("tenant key of a DataVolume not checked yet", "reason", f.Unchecked)
		return ctrl.Result{RequeueAfter: sourceRecheck}, nil
	case c == nil:
	case c.ToPlainClass():
		r.warn(dv, tenantkeydv.ReasonTenantKeyToPlainClass,
			"%s. Its source did not exist when it was created, so it was not refused then; delete it", tenantkeydv.PlainClassMessage(dv.GetNamespace(), dv.GetName(), c))
	case c.Kind == tenantkeydv.SourceSnapshot:
		r.warn(dv, "RestoreAcrossTenantKeys", "%s; blockstor-csi refuses this restore", tenantkeydv.RestoreMessage(dv.GetNamespace(), dv.GetName(), c))
	case dv.GetAnnotations()["cdi.kubevirt.io/cloneType"] != "copy":
		r.warn(dv, "CloneAcrossTenantKeys",
			"DataVolume clones %s, which is under %s, into StorageClass %s under %s, but its source did not exist when it was created, so it was not made a copy and blockstor-csi refuses the clone; delete and create it again",
			c.Source, c.SourceKey, c.TargetClass, c.TargetKey)
	}
	return ctrl.Result{}, nil
}

func (r *DataVolumeReconciler) warn(obj *unstructured.Unstructured, reason, format string, args ...any) {
	if r.Recorder != nil {
		r.Recorder.Eventf(obj, corev1.EventTypeWarning, reason, format, args...)
	}
}
