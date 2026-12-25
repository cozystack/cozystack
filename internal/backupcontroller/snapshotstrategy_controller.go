// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

var (
	volumeSnapshotGVR      = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshots"}
	volumeSnapshotClassGVR = schema.GroupVersionResource{Group: "snapshot.storage.k8s.io", Version: "v1", Resource: "volumesnapshotclasses"}
	vmSnapshotGVR          = schema.GroupVersionResource{Group: "snapshot.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinesnapshots"}
	vmRestoreGVR           = schema.GroupVersionResource{Group: "snapshot.kubevirt.io", Version: "v1beta1", Resource: "virtualmachinerestores"}
)

const (
	volumeSnapshotKind = "VolumeSnapshot"
	vmSnapshotKind     = "VirtualMachineSnapshot"

	// The Backup names the snapshot object it stands for. The object lives in
	// the Backup's namespace.
	snapshotKindMetadataKey = "strategy.backups.cozystack.io/snapshot-kind"
	snapshotNameMetadataKey = "strategy.backups.cozystack.io/snapshot-name"
	// The object's UID: a name can be taken again once its object is gone,
	// and the object found under it is then not what the Backup recorded.
	snapshotUIDMetadataKey = "strategy.backups.cozystack.io/snapshot-uid"

	// The snapshot object is named after the BackupJob, and a job name can
	// be reused once the job is deleted. The UID tells this job's snapshot
	// from one a previous job of that name left behind.
	snapshotJobUIDAnnotation = "strategy.backups.cozystack.io/backup-job-uid"

	defaultVolumeSnapshotClassAnnotation = "snapshot.storage.kubernetes.io/is-default-class"

	// How long a VolumeSnapshot may report an error before the job fails.
	// snapshot-controller retries, and an early error such as a conflict on
	// its own status update clears by itself.
	volumeSnapshotErrorGrace = 5 * time.Minute

	// How long a snapshot may take to become ready when the strategy sets no
	// failureDeadline. The same as KubeVirt's own default.
	defaultSnapshotDeadline = 5 * time.Minute

	// Consistency a Backup records for the snapshot it stands for.
	snapshotConsistencyOffline    = "Offline"
	snapshotConsistencyFilesystem = "FilesystemFrozen"
	snapshotConsistencyCrash      = "CrashConsistent"
)

// snapshotVolume is what a restore needs to recreate a disk's PVC from its
// snapshot: by then the PVC it was taken from is kept aside or deleted.
type snapshotVolume struct {
	PVCName          string                              `json:"pvcName"`
	StorageClassName string                              `json:"storageClassName,omitempty"`
	AccessModes      []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty"`
	VolumeMode       *corev1.PersistentVolumeMode        `json:"volumeMode,omitempty"`
	Size             string                              `json:"size,omitempty"`
}

// snapshotResources is Backup.status.underlyingResources of a Snapshot
// Backup. The embedded VM resources keep the shape the in-place restore
// preparation reads.
type snapshotResources struct {
	vmInstanceResources `json:",inline"`
	Volumes             []snapshotVolume `json:"volumes,omitempty"`
	// Consistency is Offline, FilesystemFrozen or CrashConsistent.
	Consistency string `json:"consistency,omitempty"`
	// Indications are the ones KubeVirt reported for a VM snapshot.
	Indications []string `json:"indications,omitempty"`
}

func parseSnapshotResources(ur *runtime.RawExtension) snapshotResources {
	var res snapshotResources
	if ur != nil && len(ur.Raw) > 0 {
		_ = json.Unmarshal(ur.Raw, &res)
	}
	return res
}

func (r *BackupJobReconciler) reconcileSnapshot(ctx context.Context, j *backupsv1alpha1.BackupJob, resolved *ResolvedBackupConfig) (ctrl.Result, error) {
	logger := getLogger(ctx)
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded || j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		return ctrl.Result{}, nil
	}
	if j.Status.StartedAt == nil {
		now := metav1.Now()
		j.Status.StartedAt = &now
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
	}

	strategy := &strategyv1alpha1.Snapshot{}
	if err := r.Get(ctx, client.ObjectKey{Name: resolved.StrategyRef.Name}, strategy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.requeueStrategyNotReady(ctx, j, resolved.StrategyRef.Name)
		}
		return ctrl.Result{}, err
	}

	appKind := j.Spec.ApplicationRef.Kind
	gvr, objKind := volumeSnapshotGVR, volumeSnapshotKind
	switch appKind {
	case vmDiskAppKind:
	case vmInstanceKind:
		gvr, objKind = vmSnapshotGVR, vmSnapshotKind
	default:
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("the Snapshot strategy snapshots a VMDisk or a VMInstance, not a %s", appKind))
	}

	obj, err := r.Resource(gvr).Namespace(j.Namespace).Get(ctx, j.Name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		msg, err := r.snapshotLimitReached(ctx, j, gvr)
		if err == nil && msg == "" {
			if appKind == vmDiskAppKind {
				msg, err = r.createVolumeSnapshot(ctx, j)
			} else {
				msg, err = r.createVMSnapshot(ctx, j, strategy)
			}
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if msg != "" {
			return r.markBackupJobFailed(ctx, j, msg)
		}
		r.Recorder.Event(j, corev1.EventTypeNormal, "SnapshotCreated", fmt.Sprintf("Created %s %s/%s", objKind, j.Namespace, j.Name))
		if j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
			j.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
			if err := r.Status().Update(ctx, j); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: defaultActiveJobPollingInterval}, nil
	case err != nil:
		return ctrl.Result{}, err
	}
	if obj.GetAnnotations()[snapshotJobUIDAnnotation] != string(j.UID) {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("%s %s/%s already exists and was not created by this BackupJob; delete it or create the BackupJob under another name",
			objKind, j.Namespace, j.Name))
	}
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
		j.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
	}

	var ready bool
	var failure string
	deadline := defaultSnapshotDeadline
	if d := strategy.Spec.FailureDeadline; d != nil && d.Duration > 0 {
		deadline = d.Duration
	}
	if appKind == vmDiskAppKind {
		ready, failure = volumeSnapshotState(obj)
	} else {
		ready, failure = vmSnapshotState(obj)
		// KubeVirt enforces the deadline itself up to the moment the volumes
		// are snapshotted, and has none for them to become ready after that.
		deadline += volumeSnapshotErrorGrace
	}
	if !ready && failure == "" && time.Since(obj.GetCreationTimestamp().Time) > deadline {
		failure = fmt.Sprintf("not ready to use within %s", deadline)
		if msg, _, _ := unstructured.NestedString(obj.Object, "status", "error", "message"); msg != "" {
			failure += ": " + msg
		}
	}
	if failure != "" {
		// The snapshot is deleted by deleteFailedJobSnapshot once the Failed
		// phase written here triggers the next reconcile.
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("%s %s/%s failed: %s", objKind, j.Namespace, j.Name, failure))
	}
	if !ready {
		logger.Debug("snapshot not ready yet", "kind", objKind, "name", j.Name)
		return ctrl.Result{RequeueAfter: defaultActiveJobPollingInterval}, nil
	}

	backup, msg, err := r.ensureSnapshotBackup(ctx, j, obj, objKind, resolved)
	if err != nil {
		return ctrl.Result{}, err
	}
	if msg != "" {
		return r.markBackupJobFailed(ctx, j, msg)
	}
	if err := r.ownSnapshotByBackup(ctx, gvr, obj, backup); err != nil {
		return ctrl.Result{}, err
	}

	now := metav1.Now()
	j.Status.BackupRef = &corev1.LocalObjectReference{Name: backup.Name}
	j.Status.CompletedAt = &now
	j.Status.Phase = backupsv1alpha1.BackupJobPhaseSucceeded
	// A condition left by an earlier wait would otherwise outlive the success.
	meta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "SnapshotTaken", Message: fmt.Sprintf("%s %s is ready to use", obj.GetKind(), obj.GetName()),
	})
	if err := r.Status().Update(ctx, j); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// snapshotLimitReached says why another snapshot of the application is
// refused, or "". The snapshots are counted rather than the Backups: they are
// what holds the space, and one whose Backup is being deleted still does. The
// newest run is the one refused, since deleting an older snapshot to make room
// would take away a recovery point nobody asked to lose.
func (r *BackupJobReconciler) snapshotLimitReached(ctx context.Context, j *backupsv1alpha1.BackupJob, gvr schema.GroupVersionResource) (string, error) {
	if r.SnapshotsPerApplication <= 0 {
		return "", nil
	}
	app := j.Spec.ApplicationRef
	list, err := r.Resource(gvr).Namespace(j.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{appKindLabel: app.Kind, appNameLabel: app.Name}.String(),
	})
	if err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("list %s: %w", gvr.Resource, err)
	}
	if len(list.Items) < r.SnapshotsPerApplication {
		return "", nil
	}
	return fmt.Sprintf("%s %s already has %d snapshots, the most this platform keeps per application; an administrator has to delete one of their Backups or raise the limit",
		app.Kind, app.Name, len(list.Items)), nil
}

// snapshotObjectMeta is the metadata every snapshot object this driver
// creates carries: named after the job, labelled and annotated with it, and
// carrying the underlying resources the Backup will record.
func snapshotObjectMeta(j *backupsv1alpha1.BackupJob, res snapshotResources) (map[string]any, error) {
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"name":      j.Name,
		"namespace": j.Namespace,
		"labels": map[string]any{
			backupsv1alpha1.OwningJobNameLabel:      j.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: j.Namespace,
			appKindLabel:                            j.Spec.ApplicationRef.Kind,
			appNameLabel:                            j.Spec.ApplicationRef.Name,
		},
		// Until a Backup stands for the snapshot, only the job accounts for
		// it: deleting the job has to delete the snapshot too.
		"ownerReferences": []any{map[string]any{
			"apiVersion": backupsv1alpha1.GroupVersion.String(),
			"kind":       "BackupJob",
			"name":       j.Name,
			"uid":        string(j.UID),
		}},
		"annotations": map[string]any{
			snapshotJobUIDAnnotation:      string(j.UID),
			underlyingResourcesAnnotation: string(raw),
		},
	}, nil
}

// createVolumeSnapshot snapshots the PVC of a VMDisk. A non-empty message is
// a reason the snapshot cannot be taken, which fails the job.
func (r *BackupJobReconciler) createVolumeSnapshot(ctx context.Context, j *backupsv1alpha1.BackupJob) (string, error) {
	appName := j.Spec.ApplicationRef.Name
	pvcName := vmDiskNamePrefix + appName
	vol, driver, msg, err := r.diskVolume(ctx, j.Namespace, pvcName)
	if err != nil || msg != "" {
		return msg, err
	}
	className, msg, err := r.volumeSnapshotClassFor(ctx, driver, pvcName)
	if err != nil || msg != "" {
		return msg, err
	}

	res := snapshotResources{
		vmInstanceResources: vmInstanceResources{DataVolumes: []backupsv1alpha1.DataVolumeResource{{
			DataVolumeName: pvcName, ApplicationName: appName,
		}}},
		Volumes: []snapshotVolume{vol},
		// The VM using the disk, if any, is not frozen.
		Consistency: snapshotConsistencyCrash,
	}
	md, err := snapshotObjectMeta(j, res)
	if err != nil {
		return "", err
	}
	vs := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": volumeSnapshotGVR.GroupVersion().String(),
		"kind":       volumeSnapshotKind,
		"metadata":   md,
		"spec": map[string]any{
			"volumeSnapshotClassName": className,
			"source":                  map[string]any{"persistentVolumeClaimName": pvcName},
		},
	}}
	if _, err := r.Resource(volumeSnapshotGVR).Namespace(j.Namespace).Create(ctx, vs, metav1.CreateOptions{}); err != nil {
		return "", fmt.Errorf("create VolumeSnapshot %s/%s: %w", j.Namespace, j.Name, err)
	}
	return "", nil
}

// createVMSnapshot snapshots the VirtualMachine of a VMInstance with every
// disk it has. A non-empty message is a reason the snapshot cannot be taken,
// which fails the job.
func (r *BackupJobReconciler) createVMSnapshot(ctx context.Context, j *backupsv1alpha1.BackupJob, strategy *strategyv1alpha1.Snapshot) (string, error) {
	appName := j.Spec.ApplicationRef.Name
	vmName := vmNamePrefix + appName
	vm, err := r.Resource(virtualMachineGVR).Namespace(j.Namespace).Get(ctx, vmName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("VirtualMachine %s/%s of VMInstance %s not found", j.Namespace, vmName, appName), nil
		}
		return "", err
	}

	mapping, err := r.RESTMapping(schema.GroupKind{Group: *NormalizeApplicationRef(j.Spec.ApplicationRef).APIGroup, Kind: vmInstanceKind})
	if err != nil {
		return "", err
	}
	app, err := r.Resource(mapping.Resource).Namespace(j.Namespace).Get(ctx, appName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("VMInstance %s/%s not found", j.Namespace, appName), nil
		}
		return "", err
	}
	ur, err := r.collectUnderlyingResources(ctx, app, vmInstanceKind, j.Namespace)
	if err != nil {
		return "", err
	}
	res := snapshotResources{}
	if vmRes := getVMInstanceResources(ur); vmRes != nil {
		res.vmInstanceResources = *vmRes
	}

	// KubeVirt snapshots the disks the VirtualMachine has, and the Backup
	// records the ones the VMInstance asks for. While the release has not
	// caught up with an edit they differ, and the restore would work from a
	// list the snapshot does not hold.
	var recorded []string
	for _, dv := range res.DataVolumes {
		recorded = append(recorded, dv.DataVolumeName)
	}
	live := vmDiskClaims(vm)
	if diff := append(diffNames(recorded, live), diffNames(live, recorded)...); len(diff) > 0 {
		return fmt.Sprintf("VirtualMachine %s does not have the disks of VMInstance %s yet (%s); check its HelmRelease and create a new BackupJob",
			vmName, appName, strings.Join(diff, ", ")), nil
	}

	// KubeVirt chooses the class of each volume itself, and a volume whose
	// driver has none leaves the snapshot waiting until failureDeadline with
	// no word on why. Check before anything is created.
	for _, dv := range res.DataVolumes {
		vol, driver, msg, err := r.diskVolume(ctx, j.Namespace, dv.DataVolumeName)
		if err != nil || msg != "" {
			return msg, err
		}
		if _, msg, err := r.volumeSnapshotClassFor(ctx, driver, dv.DataVolumeName); err != nil || msg != "" {
			return msg, err
		}
		res.Volumes = append(res.Volumes, vol)
	}

	md, err := snapshotObjectMeta(j, res)
	if err != nil {
		return "", err
	}
	spec := map[string]any{
		"source": map[string]any{"apiGroup": "kubevirt.io", "kind": "VirtualMachine", "name": vmName},
	}
	if d := strategy.Spec.FailureDeadline; d != nil && d.Duration > 0 {
		spec["failureDeadline"] = d.Duration.String()
	}
	vmSnap := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": vmSnapshotGVR.GroupVersion().String(),
		"kind":       vmSnapshotKind,
		"metadata":   md,
		"spec":       spec,
	}}
	if _, err := r.Resource(vmSnapshotGVR).Namespace(j.Namespace).Create(ctx, vmSnap, metav1.CreateOptions{}); err != nil {
		return "", fmt.Errorf("create VirtualMachineSnapshot %s/%s: %w", j.Namespace, j.Name, err)
	}
	return "", nil
}

// vmDiskClaims returns the claim of every disk volume of a VirtualMachine. A
// volume names a DataVolume or, once KubeVirt has restored the VM, the claim.
func vmDiskClaims(vm *unstructured.Unstructured) []string {
	volumes, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "volumes")
	var claims []string
	for _, v := range volumes {
		volume, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if name, _, _ := unstructured.NestedString(volume, "dataVolume", "name"); name != "" {
			claims = append(claims, name)
		} else if name, _, _ := unstructured.NestedString(volume, "persistentVolumeClaim", "claimName"); name != "" {
			claims = append(claims, name)
		}
	}
	return claims
}

// diskVolume reads the PVC of a disk and the CSI driver that provisioned it.
// Reads are uncached: the driver reads a handful of claims per job and needs
// no informer over every claim in the cluster.
func (r *BackupJobReconciler) diskVolume(ctx context.Context, ns, pvcName string) (snapshotVolume, string, string, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: pvcName}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return snapshotVolume{}, "", fmt.Sprintf("PVC %s/%s of the disk not found", ns, pvcName), nil
		}
		return snapshotVolume{}, "", "", err
	}
	vol := snapshotVolume{
		PVCName:     pvcName,
		AccessModes: pvc.Spec.AccessModes,
		VolumeMode:  pvc.Spec.VolumeMode,
	}
	if pvc.Spec.StorageClassName != nil {
		vol.StorageClassName = *pvc.Spec.StorageClassName
	}
	if size, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
		vol.Size = size.String()
	} else if size, ok := pvc.Spec.Resources.Requests[corev1.ResourceStorage]; ok {
		vol.Size = size.String()
	}

	// The bound volume names its CSI driver; the class is the fallback for
	// a claim that is not bound yet.
	if pvc.Spec.VolumeName != "" {
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, client.ObjectKey{Name: pvc.Spec.VolumeName}, pv); err == nil && pv.Spec.CSI != nil {
			return vol, pv.Spec.CSI.Driver, "", nil
		} else if err != nil && !apierrors.IsNotFound(err) {
			return snapshotVolume{}, "", "", err
		}
	}
	if vol.StorageClassName != "" {
		sc := &storagev1.StorageClass{}
		if err := r.apiReader().Get(ctx, client.ObjectKey{Name: vol.StorageClassName}, sc); err == nil {
			return vol, sc.Provisioner, "", nil
		} else if !apierrors.IsNotFound(err) {
			return snapshotVolume{}, "", "", err
		}
	}
	return snapshotVolume{}, "", fmt.Sprintf("cannot tell the CSI driver of PVC %s/%s: it is not bound to a CSI volume and its StorageClass %q is not found",
		ns, pvcName, vol.StorageClassName), nil
}

// volumeSnapshotClassFor returns the VolumeSnapshotClass a snapshot of a
// volume of the given CSI driver uses: the driver's default, else its only
// class. KubeVirt picks the class of a VM's volumes itself and takes no hint,
// so there is no way to name one here either. A non-empty message says why
// there is none.
func (r *BackupJobReconciler) volumeSnapshotClassFor(ctx context.Context, driver, pvcName string) (string, string, error) {
	list, err := r.Resource(volumeSnapshotClassGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", "the VolumeSnapshot API is not installed in the cluster", nil
		}
		return "", "", fmt.Errorf("list VolumeSnapshotClasses: %w", err)
	}
	var candidates, defaults []string
	policies := map[string]string{}
	for _, c := range list.Items {
		d, _, _ := unstructured.NestedString(c.Object, "driver")
		if d != driver {
			continue
		}
		candidates = append(candidates, c.GetName())
		policies[c.GetName()], _, _ = unstructured.NestedString(c.Object, "deletionPolicy")
		if c.GetAnnotations()[defaultVolumeSnapshotClassAnnotation] == "true" {
			defaults = append(defaults, c.GetName())
		}
	}
	sort.Strings(candidates)
	sort.Strings(defaults)
	var chosen string
	switch {
	case len(candidates) == 0:
		return "", fmt.Sprintf("no VolumeSnapshotClass exists for CSI driver %q, which provisions PVC %s, so its storage cannot be snapshotted; nothing was created", driver, pvcName), nil
	case len(defaults) == 1:
		chosen = defaults[0]
	case len(candidates) == 1:
		chosen = candidates[0]
	default:
		return "", fmt.Sprintf("CSI driver %q has several VolumeSnapshotClasses (%s) and not exactly one marked default; mark exactly one with %s=true",
			driver, strings.Join(candidates, ", "), defaultVolumeSnapshotClassAnnotation), nil
	}
	// With Retain, deleting the snapshot leaves its data in the pool, with no
	// object in the tenant's namespace that still accounts for it.
	if policy := policies[chosen]; policy != "Delete" {
		return "", fmt.Sprintf("VolumeSnapshotClass %q of CSI driver %q has deletionPolicy %q; snapshots need Delete, so that deleting a Backup frees the space",
			chosen, driver, policy), nil
	}
	return chosen, "", nil
}

// volumeSnapshotState reports whether a VolumeSnapshot is ready to use, or
// why it failed.
func volumeSnapshotState(vs *unstructured.Unstructured) (bool, string) {
	if ready, _, _ := unstructured.NestedBool(vs.Object, "status", "readyToUse"); ready {
		return true, ""
	}
	msg, found, _ := unstructured.NestedString(vs.Object, "status", "error", "message")
	if !found {
		return false, ""
	}
	// The grace is for the error to clear, so it runs from the error: a
	// snapshot that was slow to begin with gets it in full.
	since := vs.GetCreationTimestamp().Time
	if s, _, _ := unstructured.NestedString(vs.Object, "status", "error", "time"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			since = t
		}
	}
	if time.Since(since) < volumeSnapshotErrorGrace {
		return false, ""
	}
	if msg == "" {
		msg = "snapshot-controller reported an error without a message"
	}
	return false, msg
}

// vmSnapshotState reports whether a VirtualMachineSnapshot is ready to use,
// or why it failed.
func vmSnapshotState(s *unstructured.Unstructured) (bool, string) {
	phase, _, _ := unstructured.NestedString(s.Object, "status", "phase")
	ready, _, _ := unstructured.NestedBool(s.Object, "status", "readyToUse")
	switch {
	case phase == "Succeeded" && ready:
		return true, ""
	case phase == "Failed":
		msg, _, _ := unstructured.NestedString(s.Object, "status", "error", "message")
		if msg == "" {
			msg = "KubeVirt reported the snapshot Failed"
		}
		return false, msg
	}
	return false, ""
}

// vmSnapshotConsistency tells from KubeVirt's indications what a VM snapshot
// captured: a VM that was not running, a running guest whose filesystems the
// guest agent froze, or a running guest caught as it was.
func vmSnapshotConsistency(indications []string) string {
	if !slices.Contains(indications, "Online") {
		return snapshotConsistencyOffline
	}
	if slices.Contains(indications, "GuestAgent") && !slices.Contains(indications, "QuiesceTimeout") {
		return snapshotConsistencyFilesystem
	}
	return snapshotConsistencyCrash
}

// ensureSnapshotBackup creates the Backup that stands for a ready snapshot,
// or returns the one a previous pass created before it could record it on
// the job.
func (r *BackupJobReconciler) ensureSnapshotBackup(ctx context.Context, j *backupsv1alpha1.BackupJob, obj *unstructured.Unstructured, objKind string, resolved *ResolvedBackupConfig) (*backupsv1alpha1.Backup, string, error) {
	res := parseSnapshotResources(&runtime.RawExtension{Raw: []byte(obj.GetAnnotations()[underlyingResourcesAnnotation])})
	if objKind == vmSnapshotKind {
		res.Indications, _, _ = unstructured.NestedStringSlice(obj.Object, "status", "indications")
		res.Consistency = vmSnapshotConsistency(res.Indications)
	}
	ur, err := marshalUnderlyingResources(res)
	if err != nil {
		return nil, "", err
	}

	takenAt := obj.GetCreationTimestamp()
	if s, ok, _ := unstructured.NestedString(obj.Object, "status", "creationTime"); ok {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			takenAt = metav1.NewTime(t)
		}
	}
	if takenAt.IsZero() {
		takenAt = metav1.Now()
	}

	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Name: j.Name, Namespace: j.Namespace},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: j.Spec.ApplicationRef,
			PlanRef:        j.Spec.PlanRef,
			StrategyRef:    resolved.StrategyRef,
			TakenAt:        takenAt,
			DriverMetadata: map[string]string{
				snapshotKindMetadataKey: objKind,
				snapshotNameMetadataKey: obj.GetName(),
				snapshotUIDMetadataKey:  string(obj.GetUID()),
			},
		},
		Status: backupsv1alpha1.BackupStatus{
			// No artifact: nothing left the storage the snapshot lives in.
			Phase:               backupsv1alpha1.BackupPhaseReady,
			UnderlyingResources: ur,
		},
	}
	err = r.Create(ctx, backup)
	if err == nil {
		return backup, "", nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return nil, "", fmt.Errorf("create Backup %s/%s: %w", j.Namespace, j.Name, err)
	}
	existing := &backupsv1alpha1.Backup{}
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(backup), existing); err != nil {
		return nil, "", err
	}
	if existing.Spec.DriverMetadata[snapshotKindMetadataKey] != objKind || existing.Spec.DriverMetadata[snapshotNameMetadataKey] != obj.GetName() ||
		existing.Spec.DriverMetadata[snapshotUIDMetadataKey] != string(obj.GetUID()) ||
		existing.Spec.StrategyRef.Kind != strategyv1alpha1.SnapshotStrategyKind {
		return nil, fmt.Sprintf("Backup %s/%s already exists and does not stand for %s %s", j.Namespace, j.Name, objKind, obj.GetName()), nil
	}
	return existing, "", nil
}

// ownSnapshotByBackup moves a snapshot from its BackupJob to the Backup that
// now stands for it: the snapshot outlives the job, and deleting the Backup
// deletes it even without this driver.
func (r *BackupJobReconciler) ownSnapshotByBackup(ctx context.Context, gvr schema.GroupVersionResource, obj *unstructured.Unstructured, backup *backupsv1alpha1.Backup) error {
	if ownedBy(obj, "Backup") && !ownedBy(obj, "BackupJob") {
		return nil
	}
	refs := slices.DeleteFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.Kind == "BackupJob" || ref.UID == backup.UID
	})
	refs = append(refs, metav1.OwnerReference{
		APIVersion: backupsv1alpha1.GroupVersion.String(),
		Kind:       "Backup",
		Name:       backup.Name,
		UID:        backup.UID,
	})
	obj.SetOwnerReferences(refs)
	if _, err := r.Resource(gvr).Namespace(obj.GetNamespace()).Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("set Backup %s as owner of %s %s: %w", backup.Name, obj.GetKind(), obj.GetName(), err)
	}
	return nil
}

// ownedBy reports whether an object has an owner of the given backup API kind.
func ownedBy(obj metav1.Object, kind string) bool {
	return slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool { return ref.Kind == kind })
}

// deleteFailedJobSnapshot deletes the snapshot a failed job created, so a
// failed run does not keep consuming pool space.
func (r *BackupJobReconciler) deleteFailedJobSnapshot(ctx context.Context, j *backupsv1alpha1.BackupJob) error {
	for _, gvr := range []schema.GroupVersionResource{volumeSnapshotGVR, vmSnapshotGVR} {
		obj, err := r.Resource(gvr).Namespace(j.Namespace).Get(ctx, j.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			return err
		}
		if obj.GetAnnotations()[snapshotJobUIDAnnotation] != string(j.UID) || ownedBy(obj, "Backup") {
			continue
		}
		if err := r.Resource(gvr).Namespace(j.Namespace).Delete(ctx, j.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// snapshotRefOf returns the snapshot object a Snapshot Backup stands for.
func snapshotRefOf(backup *backupsv1alpha1.Backup) (schema.GroupVersionResource, string, bool) {
	name := backup.Spec.DriverMetadata[snapshotNameMetadataKey]
	switch backup.Spec.DriverMetadata[snapshotKindMetadataKey] {
	case volumeSnapshotKind:
		return volumeSnapshotGVR, name, name != ""
	case vmSnapshotKind:
		return vmSnapshotGVR, name, name != ""
	}
	return schema.GroupVersionResource{}, "", false
}

// isSnapshotOf reports whether obj is the snapshot backup recorded, rather
// than a later one that took the same name.
func isSnapshotOf(obj metav1.Object, backup *backupsv1alpha1.Backup) bool {
	uid := backup.Spec.DriverMetadata[snapshotUIDMetadataKey]
	return uid != "" && string(obj.GetUID()) == uid
}

// cleanupSnapshotBackup deletes the snapshot of a Backup being deleted. The
// owner reference would have the garbage collector do the same; deleting it
// here also covers a Backup whose owner reference was never written.
func (r *BackupReconciler) cleanupSnapshotBackup(ctx context.Context, backup *backupsv1alpha1.Backup) error {
	gvr, name, ok := snapshotRefOf(backup)
	if !ok {
		log.FromContext(ctx).V(1).Info("no snapshot in driverMetadata, nothing to clean up", "backup", backup.Name)
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvr.GroupVersion().WithKind(backup.Spec.DriverMetadata[snapshotKindMetadataKey]))
	obj.SetNamespace(backup.Namespace)
	obj.SetName(name)
	current := obj.DeepCopy()
	if err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: name}, current); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get %s %s/%s: %w", obj.GetKind(), backup.Namespace, name, err)
	}
	if !isSnapshotOf(current, backup) {
		return nil
	}
	uid := current.GetUID()
	if err := r.Delete(ctx, current, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s %s/%s: %w", obj.GetKind(), backup.Namespace, name, err)
	}
	return nil
}
