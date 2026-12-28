// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

var (
	vmDiskGVR        = schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: "vmdisks"}
	vmInstanceAppGVR = schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: "vminstances"}
)

// newDiskRestoreDeadline bounds how long a restore into a new VMDisk waits for
// the disk to come up. Nothing is copied, so a disk that is not ready by then
// is stuck rather than slow.
const newDiskRestoreDeadline = 30 * time.Minute

// restoreDiskSnapshotToNewDisk restores a VMDisk snapshot into a VMDisk that
// does not exist yet, leaving the source disk, its release and every VM alone.
//
// It is the handoff the VM import controller uses: the claim is created first,
// under the name the new disk's DataVolume will have and marked as already
// populated for it, and then the VMDisk. The release renders a DataVolume with
// a blank source, and CDI takes the claim over instead of importing into it.
// The claim has to exist before the VMDisk: a DataVolume that finds no claim
// provisions an empty one of its own.
//
// Both objects carry the RestoreJob's UID, so a later pass resumes the work
// instead of refusing it, and a failure removes only what this job created.
func (r *RestoreJobReconciler) restoreDiskSnapshotToNewDisk(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	vsName, diskName string) (ctrl.Result, error) {
	ns := backup.Namespace
	claimName := vmDiskNamePrefix + diskName

	disk, err := r.Resource(vmDiskGVR).Namespace(ns).Get(ctx, diskName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	diskOurs := err == nil && createdByRestoreJob(disk, restoreJob)
	if err == nil && !diskOurs {
		msg := fmt.Sprintf("VMDisk %s/%s already exists; a snapshot is restored only into a new VMDisk, so choose another name or omit targetApplicationRef to revert %q in place",
			ns, diskName, backup.Spec.ApplicationRef.Name)
		// The VMDisk can appear after an earlier pass created the claim for
		// it; that claim is this job's to take back.
		if left := r.removeNewDisk(ctx, restoreJob, ns, diskName); left != "" {
			return r.markRestoreJobFailed(ctx, restoreJob, msg+"; could not remove "+left+" created by this RestoreJob, delete it by hand")
		}
		return r.markRestoreJobFailed(ctx, restoreJob, msg+"; nothing was changed")
	}

	if !diskOurs {
		pvc := &corev1.PersistentVolumeClaim{}
		err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, pvc)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// A claim under that name that this job did not create is someone
		// else's data: the new disk's DataVolume would take it over.
		if err == nil && !createdByRestoreJob(pvc, restoreJob) {
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
				"PersistentVolumeClaim %s/%s already exists and was not created by this RestoreJob; a new VMDisk %q would take it over, so choose another name; nothing was changed",
				ns, claimName, diskName))
		}
		if apierrors.IsNotFound(err) {
			if err := r.createNewDiskClaim(ctx, restoreJob, backup, vsName, claimName); err != nil {
				if refusal := newDiskRefusal(""); errors.As(err, &refusal) {
					return r.markRestoreJobFailed(ctx, restoreJob, string(refusal)+"; nothing was changed")
				}
				if apierrors.IsAlreadyExists(err) {
					// Taken between the read and now; the next pass tells
					// whose it is.
					return ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
				}
				return r.failNewDiskRestore(ctx, restoreJob, ns, diskName, fmt.Sprintf("failed to create PVC %s from VolumeSnapshot %s: %v", claimName, vsName, err))
			}
			r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "SnapshotRestored",
				fmt.Sprintf("Created PVC %s from VolumeSnapshot %s", claimName, vsName))
			if err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, pvc); err != nil {
				return ctrl.Result{}, err
			}
		}
		if err := r.createNewVMDisk(ctx, restoreJob, ns, diskName, pvc); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
			}
			return r.failNewDiskRestore(ctx, restoreJob, ns, diskName, fmt.Sprintf("failed to create VMDisk %s: %v", diskName, err))
		}
		r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "VMDiskCreated",
			fmt.Sprintf("Created VMDisk %s over PVC %s", diskName, claimName))
		return ctrl.Result{RequeueAfter: defaultActiveRestorePollingInterval}, nil
	}

	waiting, deferred, err := r.newDiskPending(ctx, ns, claimName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if waiting == "" && deferred {
		return r.markSnapshotRestoreSucceeded(ctx, restoreJob, fmt.Sprintf(
			"restored the snapshot into the new VMDisk %s; the data lands on the disk when a VM first uses it", diskName))
	}
	if waiting == "" {
		return r.markSnapshotRestoreSucceeded(ctx, restoreJob, fmt.Sprintf("restored the snapshot into the new VMDisk %s", diskName))
	}
	if started := restoreJob.Status.StartedAt; started != nil && time.Since(started.Time) > newDiskRestoreDeadline {
		return r.failNewDiskRestore(ctx, restoreJob, ns, diskName, fmt.Sprintf(
			"the new VMDisk %s did not become ready within %s: %s", diskName, newDiskRestoreDeadline, waiting))
	}
	return ctrl.Result{RequeueAfter: defaultActiveRestorePollingInterval}, nil
}

// newDiskRefusal is a reason the restore cannot start, found before anything
// was created.
type newDiskRefusal string

func (e newDiskRefusal) Error() string { return string(e) }

// createNewDiskClaim creates the new disk's claim from the snapshot, shaped
// as the claim the snapshot was taken of and sized to what it restores to.
func (r *RestoreJobReconciler) createNewDiskClaim(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, vsName, claimName string) error {
	unrestorable, restoreSize, err := r.volumeSnapshotForRestore(ctx, backup, vsName)
	if err != nil {
		return err
	}
	if unrestorable != "" {
		return newDiskRefusal(unrestorable)
	}
	source := vmDiskNamePrefix + backup.Spec.ApplicationRef.Name
	vol, recorded := snapshotVolumeOf(backup, source)
	if !recorded {
		return newDiskRefusal(fmt.Sprintf("Backup %s does not record the claim of disk %s", backup.Name, source))
	}
	if restoreSize != "" {
		vol.Size = restoreSize
	}
	return r.createClaimFromSnapshot(ctx, restoreJob, backup.Namespace, claimName, vsName, vol)
}

// createNewVMDisk creates the VMDisk over the claim restored for it. Its size
// and class are the claim's, so the DataVolume the release renders matches
// the claim it adopts; it names no source, which renders a blank one and
// leaves the data to the claim.
func (r *RestoreJobReconciler) createNewVMDisk(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns, name string, pvc *corev1.PersistentVolumeClaim) error {
	size := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	spec := map[string]any{
		"storage": size.String(),
		"optical": false,
	}
	if pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != "" {
		spec["storageClass"] = *pvc.Spec.StorageClassName
	}
	disk := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": vmDiskGVR.GroupVersion().String(),
		"kind":       vmDiskAppKind,
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			// A label rather than an annotation: labels are what the
			// application API is known to carry through, and the VM import
			// controller marks its VMDisks the same way.
			"labels": map[string]any{restoredByRestoreJobUIDAnnotation: string(restoreJob.UID)},
		},
		"spec": spec,
	}}
	_, err := r.Resource(vmDiskGVR).Namespace(ns).Create(ctx, disk, metav1.CreateOptions{})
	return err
}

// newDiskPending says what the new disk is still waiting for, or "" once its
// release is Ready and CDI reports its DataVolume populated, which with the
// claim marked populated means the claim was adopted.
//
// A claim of a WaitForFirstConsumer class is not provisioned until a pod uses
// it, and nothing uses a fresh VMDisk, so its DataVolume stays in
// WaitForFirstConsumer or PendingPopulation until a VM is attached. Waiting
// for Succeeded there would run into the deadline and remove a disk that is
// fine, so those phases count as done and deferred is true: the volume is
// provisioned from the snapshot when the first VM schedules.
func (r *RestoreJobReconciler) newDiskPending(ctx context.Context, ns, release string) (waiting string, deferred bool, err error) {
	hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, release, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("HelmRelease %s does not exist", release), false, nil
	case err != nil:
		return "", false, err
	case !unstructuredConditionTrue(hr, "Ready"):
		return fmt.Sprintf("HelmRelease %s is not Ready", release), false, nil
	}
	return r.dataVolumePending(ctx, ns, release)
}

// dataVolumePending says what the DataVolume over a restored claim is still
// waiting for, or "" once CDI reports it populated. deferred is newDiskPending's.
func (r *RestoreJobReconciler) dataVolumePending(ctx context.Context, ns, release string) (waiting string, deferred bool, err error) {
	dv, err := r.Resource(dataVolumeGVR).Namespace(ns).Get(ctx, release, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Sprintf("DataVolume %s does not exist", release), false, nil
	case err != nil:
		return "", false, err
	}
	phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase")
	if phase == "Succeeded" {
		return "", false, nil
	}
	if phase == "WaitForFirstConsumer" || phase == "PendingPopulation" {
		wffc, err := r.claimBindsOnFirstConsumer(ctx, ns, release)
		if err != nil {
			return "", false, err
		}
		if wffc {
			return "", true, nil
		}
	}
	return fmt.Sprintf("DataVolume %s is in phase %q, not Succeeded", release, phase), false, nil
}

// claimBindsOnFirstConsumer reports whether a claim's StorageClass binds on
// first consumer.
func (r *RestoreJobReconciler) claimBindsOnFirstConsumer(ctx context.Context, ns, name string) (bool, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, pvc); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if pvc.Spec.StorageClassName == nil || *pvc.Spec.StorageClassName == "" {
		return false, nil
	}
	sc := &storagev1.StorageClass{}
	// Uncached: the driver may only get StorageClasses, not watch them.
	if err := r.apiReader().Get(ctx, client.ObjectKey{Name: *pvc.Spec.StorageClassName}, sc); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return sc.VolumeBindingMode != nil && *sc.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer, nil
}

// failNewDiskRestore fails the job and removes what it created, so a failed
// restore leaves no half-made disk behind. The snapshot is untouched and the
// restore can be run again.
func (r *RestoreJobReconciler) failNewDiskRestore(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns, diskName, msg string) (ctrl.Result, error) {
	if left := r.removeNewDisk(ctx, restoreJob, ns, diskName); left != "" {
		msg += "; could not remove " + left + " created by this RestoreJob, delete it by hand"
	} else {
		msg += "; removed what this RestoreJob created"
	}
	return r.markRestoreJobFailed(ctx, restoreJob, msg)
}

// removeNewDisk deletes the VMDisk and the claim this job created for a new
// disk, and nothing else: each is checked for the job's UID first, and
// deleted with that object's UID as a precondition. It returns what it could
// not remove, or could not read to tell.
func (r *RestoreJobReconciler) removeNewDisk(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns, diskName string) string {
	var left []string
	disk, err := r.Resource(vmDiskGVR).Namespace(ns).Get(ctx, diskName, metav1.GetOptions{})
	if err == nil && createdByRestoreJob(disk, restoreJob) {
		uid := disk.GetUID()
		err = r.Resource(vmDiskGVR).Namespace(ns).Delete(ctx, diskName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	}
	if err != nil && !apierrors.IsNotFound(err) {
		left = append(left, "VMDisk "+diskName)
	}
	// The claim goes with the VMDisk once CDI adopted it; one never adopted
	// has no owner and would stay.
	pvc := &corev1.PersistentVolumeClaim{}
	claimName := vmDiskNamePrefix + diskName
	err = r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: claimName}, pvc)
	if err == nil && createdByRestoreJob(pvc, restoreJob) {
		err = r.Delete(ctx, pvc, client.Preconditions{UID: &pvc.UID})
	}
	if err != nil && !apierrors.IsNotFound(err) {
		left = append(left, "PVC "+claimName)
	}
	return strings.Join(left, " and ")
}

// cleanupUnfinishedNewDisk removes a new disk a deleted RestoreJob left
// unfinished. A disk the job finished restoring is the tenant's and stays.
func (r *RestoreJobReconciler) cleanupUnfinishedNewDisk(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob) error {
	ref := restoreJob.Spec.TargetApplicationRef
	// An empty kind takes the Backup's, as resolveRestoreTarget reads it.
	if ref == nil || (ref.Kind != "" && ref.Kind != vmDiskAppKind) || ref.Name == "" || restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded {
		return nil
	}
	// A target that names the Backup's own disk is a revert in place, and
	// the claim carrying this job's UID is then that disk's restored data.
	// Only a revert goes through the preparation.
	if meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondPreparationStarted) != nil {
		return nil
	}
	if left := r.removeNewDisk(ctx, restoreJob, restoreJob.Namespace, ref.Name); left != "" {
		return fmt.Errorf("could not remove %s", left)
	}
	return nil
}

// createdByRestoreJob reports whether an object carries this RestoreJob's UID,
// as a label or an annotation.
func createdByRestoreJob(obj metav1.Object, restoreJob *backupsv1alpha1.RestoreJob) bool {
	uid := string(restoreJob.UID)
	return uid != "" && (obj.GetLabels()[restoredByRestoreJobUIDAnnotation] == uid || obj.GetAnnotations()[restoredByRestoreJobUIDAnnotation] == uid)
}

// unstructuredConditionTrue reports whether an object's status condition of
// the given type is True.
func unstructuredConditionTrue(obj *unstructured.Unstructured, condType string) bool {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		if cond, ok := c.(map[string]any); ok && cond["type"] == condType {
			return cond["status"] == string(metav1.ConditionTrue)
		}
	}
	return false
}
