// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const (
	// cdiPopulatedForAnnotation tells CDI that a claim already holds the
	// data of the DataVolume it names, so the DataVolume the resumed release
	// recreates takes the claim over instead of importing into it.
	cdiPopulatedForAnnotation = "cdi.kubevirt.io/storage.populatedFor"

	// A claim the revert created from a snapshot carries the RestoreJob's
	// UID, so a later pass of the same job finds its work done instead of
	// preparing the disk again, which would delete that claim.
	restoredByRestoreJobUIDAnnotation = "strategy.backups.cozystack.io/restored-by"

	// The spec a VM had before a revert halted it, as JSON, kept on the
	// VirtualMachine; see stashVMSpec.
	preRevertVMSpecAnnotation = "strategy.backups.cozystack.io/pre-revert-spec"

	// How long KubeVirt may take to complete a VirtualMachineRestore. It
	// retries most errors for good and reports Failure only for a target that
	// does not become ready.
	vmRestoreDeadline = 30 * time.Minute

	// restoreCondAccepted records the generation of the spec the restore
	// started with.
	restoreCondAccepted = "Accepted"

	// restoreCondDataRestored records when the snapshot's data was back in
	// the application's claims; see dataRestoredAt.
	restoreCondDataRestored = "DataRestored"

	// How long the releases and disks of a reverted application may take to
	// come up on the restored claims before the RestoreJob fails.
	revertCompletionDeadline = 30 * time.Minute
)

// reconcileSnapshotRestore reverts a VMDisk or a VMInstance in place to a
// Snapshot Backup, or restores a VMDisk snapshot into a new VMDisk.
func (r *RestoreJobReconciler) reconcileSnapshotRestore(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	// The spec of a RestoreJob can be edited, and everything below is found
	// through it: with another Backup named halfway, the job would finish the
	// restore of one application on another and report it Succeeded.
	if accepted := meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondAccepted); accepted != nil && accepted.ObservedGeneration != restoreJob.Generation {
		if err := r.deleteVMRestore(ctx, restoreJob); err != nil {
			return ctrl.Result{}, err
		}
		return r.markPreparedRestoreFailed(ctx, restoreJob, fmt.Sprintf(
			"the spec was edited after the restore had started. %s; anything already changed is left: look for suspended HelmReleases, a halted VirtualMachine and PVCs named *-orig-%s",
			accepted.Message, shortHash(restoreJob.Name)))
	}

	opts, err := parseSnapshotRestoreOptions(restoreJob.Spec.Options)
	if err != nil {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("invalid restore options: %v", err))
	}
	// resolveRestoreTarget keeps the kind and the name only, so a target of
	// another API group would revert the application of the same name here.
	if ref := restoreJob.Spec.TargetApplicationRef; ref != nil && ref.APIGroup != nil && *ref.APIGroup != vmDiskGVR.Group {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"targetApplicationRef.apiGroup %q is not %q; nothing was changed", *ref.APIGroup, vmDiskGVR.Group))
	}
	target := resolveRestoreTarget(restoreJob, backup, opts)
	appKind := backup.Spec.ApplicationRef.Kind
	switch {
	case target.IsCopy:
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"a snapshot can only be restored in its own namespace %q; omit options.targetNamespace", backup.Namespace))
	case target.AppKind != appKind:
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"a %s snapshot cannot be restored into a %s", appKind, target.AppKind))
	case target.IsRenamed && appKind != vmDiskAppKind:
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"restoring a %s snapshot under another name (%q) is not supported; omit targetApplicationRef to revert %q in place",
			appKind, target.AppName, backup.Spec.ApplicationRef.Name))
	case appKind != vmDiskAppKind && appKind != vmInstanceKind:
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("the Snapshot strategy restores a VMDisk or a VMInstance, not a %s", appKind))
	}

	gvr, snapName, ok := snapshotRefOf(backup)
	if !ok || (appKind == vmDiskAppKind) != (gvr == volumeSnapshotGVR) {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"Backup %s names no %s snapshot in driverMetadata (keys %s, %s); nothing was changed",
			backup.Name, appKind, snapshotKindMetadataKey, snapshotNameMetadataKey))
	}

	if restoreJob.Status.StartedAt == nil {
		running, err := backupRunningFor(ctx, r.apiReader(), r.Client, restoreJob)
		if err != nil {
			return ctrl.Result{}, err
		}
		if running != "" {
			return r.waitForBackupJob(ctx, restoreJob, running)
		}
		now := metav1.Now()
		restoreJob.Status.StartedAt = &now
		restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
		// It would go on saying the job waits for a BackupJob.
		meta.RemoveStatusCondition(&restoreJob.Status.Conditions, "Ready")
		meta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
			Type: restoreCondAccepted, Status: metav1.ConditionTrue, Reason: "Started", ObservedGeneration: restoreJob.Generation,
			Message: fmt.Sprintf("Restoring Backup %s into %s %s", backup.Name, target.AppKind, target.AppName),
		})
		if err := r.Status().Update(ctx, restoreJob); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
	}

	if target.IsRenamed {
		return r.restoreDiskSnapshotToNewDisk(ctx, restoreJob, backup, snapName, target.AppName)
	}
	if appKind == vmDiskAppKind {
		return r.revertDiskSnapshot(ctx, restoreJob, backup, snapName, target, opts)
	}
	return r.revertVMSnapshot(ctx, restoreJob, backup, snapName, target, opts)
}

// revertRefusal says why the application cannot be reverted in place, or "".
//
// It has to exist on every pass up to the restore itself: a Backup outlives
// its application, and without one the revert would create a claim or, since
// KubeVirt creates the target of a VirtualMachineRestore when it is missing, a
// running VM that no release and no application accounts for.
//
// The disks are compared only before anything is changed. KubeVirt restores
// the disks and the disk list the VM had at the snapshot, so a disk detached
// since would be rolled back or brought back from nothing, and one attached
// since would be dropped from the VM.
func (r *RestoreJobReconciler) revertRefusal(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup) (string, error) {
	ns, ref := backup.Namespace, backup.Spec.ApplicationRef
	gvr := vmDiskGVR
	if ref.Kind == vmInstanceKind {
		gvr = vmInstanceAppGVR
	}
	app, err := r.Resource(gvr).Namespace(ns).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if err != nil || app.GetDeletionTimestamp() != nil {
		msg := fmt.Sprintf("%s %s/%s does not exist any more", ref.Kind, ns, ref.Name)
		if ref.Kind == vmDiskAppKind {
			msg += "; restore the snapshot into a new VMDisk by naming one that does not exist in targetApplicationRef"
		}
		return msg, nil
	}
	started := meta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondPreparationStarted)
	if ref.Kind != vmInstanceKind {
		if started {
			return "", nil
		}
		return r.releaseHeldByOthers(ctx, ns, vmDiskNamePrefix+ref.Name)
	}
	vmName := vmNamePrefix + ref.Name
	if _, err := r.Resource(virtualMachineGVR).Namespace(ns).Get(ctx, vmName, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("VirtualMachine %s/%s of VMInstance %s does not exist", ns, vmName, ref.Name), nil
		}
		return "", err
	}
	if started {
		return "", nil
	}

	var recorded []string
	var disks []backupsv1alpha1.DataVolumeResource
	if res := restoreDisks(backup, backup.Status.UnderlyingResources); res != nil {
		disks = res.DataVolumes
	}
	for _, dv := range disks {
		recorded = append(recorded, dv.DataVolumeName)
	}
	current, err := vmInstanceDiskClaims(app)
	if err != nil {
		return "", err
	}
	if missing, added := diffNames(recorded, current), diffNames(current, recorded); len(missing)+len(added) > 0 {
		var parts []string
		if len(missing) > 0 {
			parts = append(parts, "attach "+strings.Join(missing, ", "))
		}
		if len(added) > 0 {
			parts = append(parts, "detach "+strings.Join(added, ", "))
		}
		return fmt.Sprintf("VMInstance %s does not have the disks it had when the snapshot was taken; %s and create a new RestoreJob",
			ref.Name, strings.Join(parts, " and ")), nil
	}
	if held, err := r.releaseHeldByOthers(ctx, ns, append([]string{vmName}, recorded...)...); err != nil || held != "" {
		return held, err
	}
	others, err := r.podsOfOthersMountingDisks(ctx, ns, vmName, disks)
	if err != nil {
		return "", err
	}
	if len(others) > 0 {
		return fmt.Sprintf("a disk of VMInstance %s is also in use by %s; stop what uses it and create a new RestoreJob", ref.Name, strings.Join(others, ", ")), nil
	}
	return "", nil
}

// releaseHeldByOthers names the first release that is suspended and not by a
// restore. A revert resumes and upgrades every release it touches, which would
// end a suspension an administrator put there for a reason of their own.
func (r *RestoreJobReconciler) releaseHeldByOthers(ctx context.Context, ns string, names ...string) (string, error) {
	for _, name := range names {
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended && hr.GetAnnotations()[suspendedByRestoreAnnotation] == "" {
			return fmt.Sprintf("HelmRelease %s/%s is suspended, and the revert would have to resume it; resume it and create a new RestoreJob", ns, name), nil
		}
	}
	return "", nil
}

// vmInstanceDiskClaims returns the claim of every disk in a VMInstance's
// spec.disks.
func vmInstanceDiskClaims(app *unstructured.Unstructured) ([]string, error) {
	disks, _, err := unstructured.NestedSlice(app.Object, "spec", "disks")
	if err != nil {
		return nil, fmt.Errorf("read spec.disks of VMInstance %s: %w", app.GetName(), err)
	}
	var claims []string
	for _, d := range disks {
		if disk, ok := d.(map[string]any); ok {
			if name, _ := disk["name"].(string); name != "" {
				claims = append(claims, vmDiskNamePrefix+name)
			}
		}
	}
	return claims, nil
}

// diffNames returns the names in a that are not in b, sorted.
func diffNames(a, b []string) []string {
	var out []string
	for _, name := range a {
		if !slices.Contains(b, name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// podsOfOthersMountingDisks returns the running Pods that mount one of the
// disks and are not the VM's own. The VM's are its launchers, owned by its
// VirtualMachineInstance, and the attachment Pods of hotplugged disks, owned
// by a launcher. Halting this VM frees nothing another Pod holds, so the
// revert would wait for it with the VM down until the preparation deadline.
func (r *RestoreJobReconciler) podsOfOthersMountingDisks(ctx context.Context, ns, vmName string, disks []backupsv1alpha1.DataVolumeResource) ([]string, error) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	ownedBy := func(pod *corev1.Pod, kind, name string) bool {
		return slices.ContainsFunc(pod.OwnerReferences, func(ref metav1.OwnerReference) bool { return ref.Kind == kind && ref.Name == name })
	}
	var launchers []string
	for i := range pods.Items {
		if ownedBy(&pods.Items[i], "VirtualMachineInstance", vmName) {
			launchers = append(launchers, pods.Items[i].Name)
		}
	}
	var others []string
	for i := range pods.Items {
		pod := &pods.Items[i]
		if slices.Contains(launchers, pod.Name) || slices.ContainsFunc(launchers, func(l string) bool { return ownedBy(pod, "Pod", l) }) ||
			!pod.DeletionTimestamp.IsZero() || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, v := range pod.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && slices.ContainsFunc(disks, func(dv backupsv1alpha1.DataVolumeResource) bool {
				return dv.DataVolumeName == v.PersistentVolumeClaim.ClaimName
			}) {
				others = append(others, fmt.Sprintf("pod/%s (PVC %s)", pod.Name, v.PersistentVolumeClaim.ClaimName))
			}
		}
	}
	sort.Strings(others)
	return others, nil
}

// parseSnapshotRestoreOptions is parseRestoreOptions that refuses an unknown
// key: a misspelt keepOriginalPVC would otherwise take its default, which
// deletes the copy the author asked to keep.
func parseSnapshotRestoreOptions(raw *runtime.RawExtension) (RestoreOptions, error) {
	var opts RestoreOptions
	if raw == nil || len(raw.Raw) == 0 {
		return opts, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw.Raw))
	dec.DisallowUnknownFields()
	return opts, dec.Decode(&opts)
}

// waitForBackupJob keeps a restore that has not started waiting for a backup
// of the same application, and gives up after restorePreparationDeadline.
func (r *RestoreJobReconciler) waitForBackupJob(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backupJob string) (ctrl.Result, error) {
	msg := fmt.Sprintf("BackupJob %s of the same application is running", backupJob)
	if time.Since(restoreJob.CreationTimestamp.Time) > restorePreparationDeadline {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("%s and did not finish within %s; nothing was changed", msg, restorePreparationDeadline))
	}
	restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhasePending
	meta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: "BackupInProgress", Message: "waiting: " + msg,
	})
	if err := r.Status().Update(ctx, restoreJob); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: RestoreInProgressRequeue}, nil
}

// prepareSnapshotRevert runs the in-place preparation the Velero strategy
// uses: suspend the releases, halt the VM, keep the disks aside and delete
// their DataVolumes. done is true once the disks are free to be replaced;
// otherwise the result is what the caller returns.
func (r *RestoreJobReconciler) prepareSnapshotRevert(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	unrestorable string, target restoreTarget, opts RestoreOptions) (done bool, result ctrl.Result, err error) {
	ur := backup.Status.UnderlyingResources
	failBefore := func(msg string) (bool, ctrl.Result, error) {
		if meta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondPreparationStarted) {
			res, err := r.markPreparedRestoreFailed(ctx, restoreJob, msg+r.revertLeftovers(ctx, restoreJob, backup, target, opts))
			return false, res, err
		}
		res, err := r.markRestoreJobFailed(ctx, restoreJob, msg+"; nothing was changed")
		return false, res, err
	}
	if unrestorable != "" {
		return failBefore(unrestorable)
	}
	ready, result, err := r.prepareForRestore(ctx, restoreJob, backup, ur, target, opts)
	if err != nil {
		return failBefore(fmt.Sprintf("pre-restore preparation failed: %v", err))
	}
	if !ready {
		if cond := meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondPreparationStarted); cond != nil &&
			cond.Status == metav1.ConditionTrue && time.Since(cond.LastTransitionTime.Time) > restorePreparationDeadline {
			return failBefore(fmt.Sprintf("pre-restore preparation did not finish within %s; see the RestoreJob events for what it was waiting on", restorePreparationDeadline))
		}
		return false, result, nil
	}
	return true, ctrl.Result{}, nil
}

// revertDiskSnapshot replaces a VMDisk's claim with one created from its
// VolumeSnapshot, then resumes the disk's release, whose DataVolume CDI
// lets take the new claim over.
func (r *RestoreJobReconciler) revertDiskSnapshot(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	vsName string, target restoreTarget, opts RestoreOptions) (ctrl.Result, error) {
	ns := backup.Namespace
	disks := restoreDisks(backup, backup.Status.UnderlyingResources)
	dv := disks.DataVolumes[0]
	vol, recorded := snapshotVolumeOf(backup, dv.DataVolumeName)

	pvc := &corev1.PersistentVolumeClaim{}
	err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: dv.DataVolumeName}, pvc)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	restored := err == nil && pvc.Annotations[restoredByRestoreJobUIDAnnotation] == string(restoreJob.UID)

	if !restored {
		unrestorable, restoreSize, err := r.volumeSnapshotForRestore(ctx, backup, vsName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if unrestorable == "" && !recorded {
			unrestorable = fmt.Sprintf("Backup %s does not record the claim of disk %s", backup.Name, dv.DataVolumeName)
		}
		if unrestorable == "" {
			if unrestorable, err = r.revertRefusal(ctx, restoreJob, backup); err != nil {
				return ctrl.Result{}, err
			}
		}
		done, result, err := r.prepareSnapshotRevert(ctx, restoreJob, backup, unrestorable, target, opts)
		if !done {
			return result, err
		}
		if restoreSize != "" {
			vol.Size = restoreSize
		}
		if err := r.createClaimFromSnapshot(ctx, restoreJob, ns, dv.DataVolumeName, vsName, vol); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// A claim took the name between preparation and now; the
				// next pass prepares the disk again and clears it.
				return ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
			}
			return r.markPreparedRestoreFailed(ctx, restoreJob, fmt.Sprintf("failed to create PVC %s from VolumeSnapshot %s: %v", dv.DataVolumeName, vsName, err)+
				r.revertLeftovers(ctx, restoreJob, backup, target, opts))
		}
		r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "SnapshotRestored",
			fmt.Sprintf("Created PVC %s from VolumeSnapshot %s", dv.DataVolumeName, vsName))
	}

	since, err := r.dataRestoredAt(ctx, restoreJob)
	if err != nil {
		return ctrl.Result{}, err
	}
	fail := func(msg string) (ctrl.Result, error) {
		return r.markPreparedRestoreFailed(ctx, restoreJob, msg+r.revertLeftovers(ctx, restoreJob, backup, target, opts))
	}
	release := []string{dv.DataVolumeName}
	if done, result, err := r.upgradeRevertedReleases(ctx, restoreJob, ns, release, since, fail); !done {
		return result, err
	}
	deferred, done, result, err := r.awaitRevertedDisks(ctx, ns, release, true, since, fail)
	if !done {
		return result, err
	}
	return r.finishRevert(ctx, restoreJob, backup, opts, deferred)
}

// dataRestoredAt returns when this job first found the snapshot's data back
// in the application's claims, which is when the wait for the releases and
// the disks to come up starts. A claim created from a snapshot holds nothing
// until the storage has provisioned it, so the copies kept during the revert
// stay until that wait is over.
func (r *RestoreJobReconciler) dataRestoredAt(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob) (time.Time, error) {
	if cond := meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondDataRestored); cond != nil {
		return cond.LastTransitionTime.Time, nil
	}
	before := restoreJob.DeepCopy()
	meta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
		Type: restoreCondDataRestored, Status: metav1.ConditionTrue, Reason: "WaitingForDisks",
		Message: "the claims are created from the snapshot; waiting for the releases and the disks to come up",
	})
	if err := r.Status().Patch(ctx, restoreJob, client.MergeFrom(before)); err != nil {
		restoreJob.Status.Conditions = before.Status.Conditions
		return time.Time{}, err
	}
	return meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondDataRestored).LastTransitionTime.Time, nil
}

// upgradeRevertedReleases resumes the releases a revert suspended, forces an
// upgrade of each and waits for its outcome. done is false while the caller
// must return the result; fail ends the job with a message.
func (r *RestoreJobReconciler) upgradeRevertedReleases(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns string, names []string,
	since time.Time, fail func(string) (ctrl.Result, error)) (done bool, result ctrl.Result, err error) {
	token := string(restoreJob.UID)
	var pending []string
	for _, name := range names {
		if err := r.setHelmReleaseSuspended(ctx, ns, name, false); err != nil {
			r.Recorder.Event(restoreJob, corev1.EventTypeWarning, "ResumeRelease", fmt.Sprintf("Failed to resume HelmRelease %s: %v", name, err))
			pending = append(pending, fmt.Sprintf("HelmRelease %s could not be resumed: %v", name, err))
			continue
		}
		if err := r.forceHelmReleaseUpgrade(ctx, ns, name, token); err != nil {
			r.Recorder.Event(restoreJob, corev1.EventTypeWarning, "ResumeRelease", fmt.Sprintf("Failed to request an upgrade of HelmRelease %s: %v", name, err))
			pending = append(pending, fmt.Sprintf("an upgrade of HelmRelease %s could not be requested: %v", name, err))
			continue
		}
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			pending = append(pending, fmt.Sprintf("HelmRelease %s does not exist", name))
			continue
		}
		if err != nil {
			return false, ctrl.Result{}, fmt.Errorf("get HelmRelease %s: %w", name, err)
		}
		ready, failed, message := helmReleaseOutcome(hr, token)
		// helm-controller retries a failed upgrade of an application release,
		// so one failed attempt is not the outcome: ending the job on it
		// would leave a VM halted over a release that upgrades a minute
		// later. Only a release it gave up on ends the job at once.
		if failed && unstructuredConditionTrue(hr, "Stalled") {
			result, err := fail(fmt.Sprintf("the snapshot's data is back, but HelmRelease %s failed to upgrade: %s", name, message))
			return false, result, err
		}
		if failed {
			pending = append(pending, fmt.Sprintf("HelmRelease %s failed to upgrade: %s", name, message))
			continue
		}
		if !ready {
			pending = append(pending, fmt.Sprintf("HelmRelease %s: %s", name, message))
		}
	}
	return revertPending(pending, since, fail)
}

// awaitRevertedDisks waits for CDI to report the DataVolume of every reverted
// disk populated from the claim restored for it. With deferrable, a disk
// whose claim binds only when a VM uses it counts as done and is returned in
// deferred: its data is not on the storage yet.
func (r *RestoreJobReconciler) awaitRevertedDisks(ctx context.Context, ns string, names []string, deferrable bool, since time.Time,
	fail func(string) (ctrl.Result, error)) (deferred []string, done bool, result ctrl.Result, err error) {
	var pending []string
	for _, name := range names {
		waiting, onFirstUse, err := r.dataVolumePending(ctx, ns, name)
		switch {
		case err != nil:
			return nil, false, ctrl.Result{}, err
		case onFirstUse && deferrable:
			deferred = append(deferred, name)
		case onFirstUse:
			pending = append(pending, fmt.Sprintf("PVC %s waits for the VM to use it", name))
		case waiting != "":
			pending = append(pending, waiting)
		}
	}
	done, result, err = revertPending(pending, since, fail)
	return deferred, done, result, err
}

// revertPending turns what a revert still waits for into the caller's next
// step, and into a failure once revertCompletionDeadline has passed.
func revertPending(pending []string, since time.Time, fail func(string) (ctrl.Result, error)) (done bool, result ctrl.Result, err error) {
	if len(pending) == 0 {
		return true, ctrl.Result{}, nil
	}
	if time.Since(since) > revertCompletionDeadline {
		result, err := fail(fmt.Sprintf("the application did not come up on the snapshot's data within %s: %s", revertCompletionDeadline, strings.Join(pending, "; ")))
		return false, result, err
	}
	return false, ctrl.Result{RequeueAfter: defaultActiveRestorePollingInterval}, nil
}

// finishRevert drops the copies the preparation kept and ends the job. While
// a disk is deferred its data has not been read from the snapshot once, so
// the copies stay, and the message says so.
func (r *RestoreJobReconciler) finishRevert(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, opts RestoreOptions, deferred []string) (ctrl.Result, error) {
	if len(deferred) == 0 {
		if res, err := r.dropPreRevertCopies(ctx, restoreJob, backup, backup.Status.UnderlyingResources, opts); err != nil || !res.IsZero() {
			return res, err
		}
		return r.markSnapshotRestoreSucceeded(ctx, restoreJob, "reverted to the snapshot")
	}
	msg := fmt.Sprintf("reverted to the snapshot; the data of %s lands on the disk when a VM first uses it", strings.Join(deferred, ", "))
	if opts.GetKeepOriginalPVC() {
		msg += fmt.Sprintf(", so the disks from before the revert are kept as <disk>-orig-%s until someone deletes them", shortHash(restoreJob.Name))
	}
	return r.markSnapshotRestoreSucceeded(ctx, restoreJob, msg)
}

// revertVMSnapshot halts the VM and has KubeVirt restore every volume of its
// VirtualMachineSnapshot in place, then gives the VM its spec back, brings
// the releases up again and waits for the disks.
func (r *RestoreJobReconciler) revertVMSnapshot(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	snapName string, target restoreTarget, opts RestoreOptions) (ctrl.Result, error) {
	ns := backup.Namespace
	vmName := vmNamePrefix + backup.Spec.ApplicationRef.Name
	ur := backup.Status.UnderlyingResources

	vmr, err := r.Resource(vmRestoreGVR).Namespace(ns).Get(ctx, restoreJob.Name, metav1.GetOptions{})
	switch {
	case err == nil && vmr.GetAnnotations()[restoredByRestoreJobUIDAnnotation] != string(restoreJob.UID):
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"VirtualMachineRestore %s/%s already exists and was not created by this RestoreJob; nothing was changed", ns, restoreJob.Name))
	case err == nil:
		// Created by an earlier pass: follow it below.
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, err
	default:
		unrestorable, err := r.vmSnapshotForRestore(ctx, backup, snapName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if unrestorable == "" {
			if unrestorable, err = r.revertRefusal(ctx, restoreJob, backup); err != nil {
				return ctrl.Result{}, err
			}
		}
		if unrestorable == "" {
			if err := r.stashVMSpec(ctx, restoreJob, ns, vmName); err != nil {
				return ctrl.Result{}, fmt.Errorf("keep the spec of VirtualMachine %s: %w", vmName, err)
			}
		}
		done, result, err := r.prepareSnapshotRevert(ctx, restoreJob, backup, unrestorable, target, opts)
		if !done {
			return result, err
		}
		vmr = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": vmRestoreGVR.GroupVersion().String(),
			"kind":       "VirtualMachineRestore",
			"metadata": map[string]any{
				"name":      restoreJob.Name,
				"namespace": ns,
				"labels": map[string]any{
					backupsv1alpha1.OwningJobNameLabel:      restoreJob.Name,
					backupsv1alpha1.OwningJobNamespaceLabel: restoreJob.Namespace,
				},
				"annotations": map[string]any{restoredByRestoreJobUIDAnnotation: string(restoreJob.UID)},
			},
			"spec": map[string]any{
				"target":                     map[string]any{"apiGroup": "kubevirt.io", "kind": "VirtualMachine", "name": vmName},
				"virtualMachineSnapshotName": snapName,
				// Keep the claim names the VM and the disk releases refer to,
				// and leave the claims unowned for the recreated DataVolumes
				// to take over.
				"volumeRestorePolicy":   "InPlace",
				"volumeOwnershipPolicy": "None",
			},
		}}
		if _, err := r.Resource(vmRestoreGVR).Namespace(ns).Create(ctx, vmr, metav1.CreateOptions{}); err != nil {
			return r.markPreparedRestoreFailed(ctx, restoreJob, fmt.Sprintf("failed to create VirtualMachineRestore: %v", err)+
				r.revertLeftovers(ctx, restoreJob, backup, target, opts))
		}
		r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "SnapshotRestoreStarted",
			fmt.Sprintf("Created VirtualMachineRestore %s/%s from %s", ns, restoreJob.Name, snapName))
		return ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
	}

	fail := func(msg string) (ctrl.Result, error) {
		return r.markPreparedRestoreFailed(ctx, restoreJob, msg+r.revertLeftovers(ctx, restoreJob, backup, target, opts))
	}
	complete, failure := vmRestoreState(vmr)
	if !complete && failure == "" && time.Since(vmr.GetCreationTimestamp().Time) > vmRestoreDeadline {
		failure = fmt.Sprintf("not complete within %s", vmRestoreDeadline)
		if waiting := vmRestoreWaiting(vmr); waiting != "" {
			failure += ": " + waiting
		}
	}
	if failure != "" {
		// Left behind, it keeps rewriting the claims under whoever recovers
		// the VM, and KubeVirt refuses another restore of the VM meanwhile.
		if err := r.deleteVMRestore(ctx, restoreJob); err != nil {
			return ctrl.Result{}, err
		}
		return fail(fmt.Sprintf("VirtualMachineRestore %s/%s failed: %s", ns, vmr.GetName(), failure))
	}
	if !complete {
		return ctrl.Result{RequeueAfter: defaultActiveRestorePollingInterval}, nil
	}

	since, err := r.dataRestoredAt(ctx, restoreJob)
	if err != nil {
		return ctrl.Result{}, err
	}
	// KubeVirt writes the claims; the DataVolumes the resumed releases
	// recreate adopt them only when each says it already holds their data.
	var diskReleases []string
	if disks := restoreDisks(backup, ur); disks != nil {
		for _, dv := range disks.DataVolumes {
			if err := r.markClaimPopulated(ctx, ns, dv.DataVolumeName); err != nil {
				_, result, err := revertPending([]string{fmt.Sprintf("PVC %s: %v", dv.DataVolumeName, err)}, since, fail)
				return result, err
			}
			diskReleases = append(diskReleases, dv.DataVolumeName)
		}
	}
	// The disks first: the VM's chart fails to render while a disk of it has
	// no DataVolume.
	if done, result, err := r.upgradeRevertedReleases(ctx, restoreJob, ns, diskReleases, since, fail); !done {
		return result, err
	}
	runStrategy, err := r.restoreVMSpec(ctx, ns, vmName)
	if err != nil {
		_, result, err := revertPending([]string{fmt.Sprintf("VirtualMachine %s: %v", vmName, err)}, since, fail)
		return result, err
	}
	if done, result, err := r.upgradeRevertedReleases(ctx, restoreJob, ns, []string{vmName}, since, fail); !done {
		return result, err
	}
	// A VM that starts by itself binds its claims; one that stays off does not.
	starts := runStrategy == "Always" || runStrategy == "RerunOnFailure"
	deferred, done, result, err := r.awaitRevertedDisks(ctx, ns, diskReleases, !starts, since, fail)
	if !done {
		return result, err
	}
	return r.finishRevert(ctx, restoreJob, backup, opts, deferred)
}

// deleteVMRestore deletes the VirtualMachineRestore this job created.
func (r *RestoreJobReconciler) deleteVMRestore(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob) error {
	ri := r.Resource(vmRestoreGVR).Namespace(restoreJob.Namespace)
	vmr, err := ri.Get(ctx, restoreJob.Name, metav1.GetOptions{})
	if err == nil && vmr.GetAnnotations()[restoredByRestoreJobUIDAnnotation] == string(restoreJob.UID) {
		uid := vmr.GetUID()
		err = ri.Delete(ctx, restoreJob.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	}
	if err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("delete VirtualMachineRestore %s/%s: %w", restoreJob.Namespace, restoreJob.Name, err)
	}
	return nil
}

// dropPreRevertCopies deletes the <disk>-orig-<hash> claims the preparation
// of a successful revert or Velero restore kept aside, after giving each
// one's PV back the reclaim policy it had before the rename moved it to
// Retain. That copy only matters while the restore can still fail: the
// VolumeSnapshot or the Velero backup is the recovery point, and a kept copy
// is a full-size disk nothing ever reclaims. Only an explicit
// keepOriginalPVC=true keeps it, and a claim another RestoreJob kept under
// the same name is never touched. ur names the disks the preparation renamed.
//
// It runs before the job is marked Succeeded, and the caller requeues until
// it returns a zero result: a finished RestoreJob is not reconciled again, so
// work left for a later pass would never happen. Every step is safe to
// repeat, so a crash between restoring the policy and deleting the claim is
// finished by the next pass, which reaches here again because the revert
// recognises its own earlier work.
func (r *RestoreJobReconciler) dropPreRevertCopies(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, ur *runtime.RawExtension, opts RestoreOptions) (ctrl.Result, error) {
	if opts.KeepOriginalPVC != nil && *opts.KeepOriginalPVC {
		return ctrl.Result{}, nil
	}
	disks := restoreDisks(backup, ur)
	if disks == nil {
		return ctrl.Result{}, nil
	}
	ns := backup.Namespace
	origSuffix := "-orig-" + shortHash(restoreJob.Name)
	requeue := func(name string, err error) (ctrl.Result, error) {
		r.Recorder.Event(restoreJob, corev1.EventTypeWarning, "DropPreRevertCopy", fmt.Sprintf("PVC %s: %v", name, err))
		return ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
	}
	for _, dv := range disks.DataVolumes {
		name := dv.DataVolumeName + origSuffix
		orig, err := r.getOrigPVC(ctx, ns, name)
		if err != nil {
			return requeue(name, err)
		}
		if orig == nil || foreignOrigPVC(orig, restoreJob) != nil {
			continue
		}
		policy := orig.Annotations[originalReclaimPolicyAnnotation]
		if policy == "" {
			// Deleting it would strand its PV on Retain with nothing
			// saying what it was; leave both for someone to look at.
			r.Recorder.Event(restoreJob, corev1.EventTypeWarning, "DropPreRevertCopy",
				fmt.Sprintf("PVC %s records no original reclaim policy for its PV; it is kept", name))
			continue
		}
		if err := r.restoreReclaimPolicy(ctx, orig, corev1.PersistentVolumeReclaimPolicy(policy)); err != nil {
			return requeue(name, err)
		}
		if orig.DeletionTimestamp == nil {
			if err := r.Delete(ctx, orig); client.IgnoreNotFound(err) != nil {
				return requeue(name, err)
			}
			r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "DropPreRevertCopy",
				fmt.Sprintf("Deleted PVC %s, kept aside during the revert; PV %s is back on %s", name, orig.Spec.VolumeName, policy))
		}
	}
	return ctrl.Result{}, nil
}

// restoreReclaimPolicy sets the PV a kept -orig claim is bound to back to
// policy and drops the record of it. A PV bound to some other claim is not
// the one the rename moved to Retain, so it is left alone.
func (r *RestoreJobReconciler) restoreReclaimPolicy(ctx context.Context, orig *corev1.PersistentVolumeClaim, policy corev1.PersistentVolumeReclaimPolicy) error {
	if orig.Spec.VolumeName == "" {
		return nil
	}
	// The PV controller writes the PV too, so read past the cache and retry
	// a conflict.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, client.ObjectKey{Name: orig.Spec.VolumeName}, pv); err != nil {
			return client.IgnoreNotFound(err)
		}
		ref := pv.Spec.ClaimRef
		if ref == nil || ref.Namespace != orig.Namespace || ref.Name != orig.Name ||
			(ref.UID != "" && orig.UID != "" && ref.UID != orig.UID) {
			return nil
		}
		_, recorded := pv.Annotations[originalReclaimPolicyAnnotation]
		if pv.Spec.PersistentVolumeReclaimPolicy == policy && !recorded {
			return nil
		}
		pv.Spec.PersistentVolumeReclaimPolicy = policy
		delete(pv.Annotations, originalReclaimPolicyAnnotation)
		return r.Update(ctx, pv)
	})
}

func (r *RestoreJobReconciler) markSnapshotRestoreSucceeded(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, message string) (ctrl.Result, error) {
	now := metav1.Now()
	restoreJob.Status.CompletedAt = &now
	restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhaseSucceeded
	meta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "SnapshotRestored", Message: message,
	})
	if err := r.Status().Update(ctx, restoreJob); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// snapshotVolumeOf returns the claim a Backup recorded for a disk.
func snapshotVolumeOf(backup *backupsv1alpha1.Backup, pvcName string) (snapshotVolume, bool) {
	for _, v := range parseSnapshotResources(backup.Status.UnderlyingResources).Volumes {
		if v.PVCName == pvcName {
			return v, true
		}
	}
	return snapshotVolume{}, false
}

// volumeSnapshotForRestore says why a VolumeSnapshot cannot be restored, or
// "" with the size it restores to. Checked before preparation takes the disk
// apart.
func (r *RestoreJobReconciler) volumeSnapshotForRestore(ctx context.Context, backup *backupsv1alpha1.Backup, name string) (string, string, error) {
	ns := backup.Namespace
	vs, err := r.Resource(volumeSnapshotGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("VolumeSnapshot %s/%s not found", ns, name), "", nil
		}
		return "", "", err
	}
	if !isSnapshotOf(vs, backup) {
		return fmt.Sprintf("VolumeSnapshot %s/%s is not the one Backup %s recorded: it was replaced under the same name", ns, name, backup.Name), "", nil
	}
	if ready, _ := volumeSnapshotState(vs); !ready {
		return fmt.Sprintf("VolumeSnapshot %s/%s is not ready to use", ns, name), "", nil
	}
	size, _, _ := unstructured.NestedString(vs.Object, "status", "restoreSize")
	return "", size, nil
}

// vmSnapshotForRestore says why a VirtualMachineSnapshot cannot be restored,
// or "".
func (r *RestoreJobReconciler) vmSnapshotForRestore(ctx context.Context, backup *backupsv1alpha1.Backup, name string) (string, error) {
	ns := backup.Namespace
	s, err := r.Resource(vmSnapshotGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("VirtualMachineSnapshot %s/%s not found", ns, name), nil
		}
		return "", err
	}
	if !isSnapshotOf(s, backup) {
		return fmt.Sprintf("VirtualMachineSnapshot %s/%s is not the one Backup %s recorded: it was replaced under the same name", ns, name, backup.Name), nil
	}
	if ready, _ := vmSnapshotState(s); !ready {
		return fmt.Sprintf("VirtualMachineSnapshot %s/%s is not ready to use", ns, name), nil
	}
	return "", nil
}

// createClaimFromSnapshot creates the claim of a disk from its snapshot,
// shaped as the claim the snapshot was taken of.
func (r *RestoreJobReconciler) createClaimFromSnapshot(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns, name, vsName string, vol snapshotVolume) error {
	size, err := resource.ParseQuantity(vol.Size)
	if err != nil {
		return fmt.Errorf("size %q of the disk: %w", vol.Size, err)
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Annotations: map[string]string{
				cdiPopulatedForAnnotation:         name,
				restoredByRestoreJobUIDAnnotation: string(restoreJob.UID),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: vol.AccessModes,
			VolumeMode:  vol.VolumeMode,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
			DataSource: &corev1.TypedLocalObjectReference{
				APIGroup: new(volumeSnapshotGVR.Group),
				Kind:     volumeSnapshotKind,
				Name:     vsName,
			},
		},
	}
	if vol.StorageClassName != "" {
		pvc.Spec.StorageClassName = new(vol.StorageClassName)
	}
	return r.Create(ctx, pvc)
}

// markClaimPopulated stamps a claim KubeVirt restored with the DataVolume it
// belongs to, which CDI reads as "already holds the data".
func (r *RestoreJobReconciler) markClaimPopulated(ctx context.Context, ns, name string) error {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, pvc); err != nil {
		return err
	}
	if pvc.Annotations[cdiPopulatedForAnnotation] == name {
		return nil
	}
	before := pvc.DeepCopy()
	metav1.SetMetaDataAnnotation(&pvc.ObjectMeta, cdiPopulatedForAnnotation, name)
	return r.Patch(ctx, pvc, client.MergeFrom(before))
}

// vmRestoreState reports whether a VirtualMachineRestore completed, or why
// it failed.
func vmRestoreState(vmr *unstructured.Unstructured) (bool, string) {
	if complete, _, _ := unstructured.NestedBool(vmr.Object, "status", "complete"); complete {
		return true, ""
	}
	conds, _, _ := unstructured.NestedSlice(vmr.Object, "status", "conditions")
	for _, c := range conds {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != "Failure" || cond["status"] != "True" {
			continue
		}
		msg, _ := cond["message"].(string)
		if msg == "" {
			msg, _ = cond["reason"].(string)
		}
		if msg == "" {
			msg = "KubeVirt reported the restore failed"
		}
		return false, msg
	}
	return false, ""
}

// vmRestoreWaiting returns what KubeVirt last said about an unfinished
// restore.
func vmRestoreWaiting(vmr *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(vmr.Object, "status", "conditions")
	for _, condType := range []string{"Progressing", "Ready"} {
		for _, c := range conds {
			cond, ok := c.(map[string]any)
			if !ok || cond["type"] != condType {
				continue
			}
			for _, key := range []string{"message", "reason"} {
				if s, _ := cond[key].(string); s != "" {
					return s
				}
			}
		}
	}
	return ""
}

// stashVMSpec keeps the VM's whole spec in an annotation on the VM before
// preparation halts it. The VM rather than the RestoreJob carries it because
// tenants can edit a RestoreJob and not a VirtualMachine, and because it has
// to outlive the job: a revert that failed leaves the VM halted, and the next
// one must not take that for how the VM runs.
func (r *RestoreJobReconciler) stashVMSpec(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns, vmName string) error {
	if meta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondPreparationStarted) {
		return nil
	}
	vm, err := r.Resource(virtualMachineGVR).Namespace(ns).Get(ctx, vmName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	ann := vm.GetAnnotations()
	if _, ok := ann[preRevertVMSpecAnnotation]; ok {
		// Left by a revert that failed. It is still the VM's own spec while
		// the release that failure left suspended has not been resumed;
		// revertRefusal turned away one suspended by anybody else.
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, vmName, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil {
			if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended {
				return nil
			}
		}
	}
	raw, err := json.Marshal(vm.Object["spec"])
	if err != nil {
		return err
	}
	if ann == nil {
		ann = map[string]string{}
	}
	ann[preRevertVMSpecAnnotation] = string(raw)
	vm.SetAnnotations(ann)
	_, err = r.Resource(virtualMachineGVR).Namespace(ns).Update(ctx, vm, metav1.UpdateOptions{})
	return err
}

// restoreVMSpec writes the stashed spec back, which starts the VM again if it
// ran before, and drops the stash in the same update. KubeVirt's restore
// replaces the spec with the snapshot's, so without this the VM would come
// back with the CPU, memory, networks and annotations of that time. The forced
// upgrade that follows does not undo it on every release: under client-side
// apply helm-controller patches what changed between two manifests, and
// nothing did.
func (r *RestoreJobReconciler) restoreVMSpec(ctx context.Context, ns, vmName string) (runStrategy string, err error) {
	vm, err := r.Resource(virtualMachineGVR).Namespace(ns).Get(ctx, vmName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if raw, ok := vm.GetAnnotations()[preRevertVMSpecAnnotation]; ok {
		spec := map[string]any{}
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			return "", fmt.Errorf("read the spec kept in %s: %w", preRevertVMSpecAnnotation, err)
		}
		vm.Object["spec"] = spec
		ann := vm.GetAnnotations()
		delete(ann, preRevertVMSpecAnnotation)
		vm.SetAnnotations(ann)
		if vm, err = r.Resource(virtualMachineGVR).Namespace(ns).Update(ctx, vm, metav1.UpdateOptions{}); err != nil {
			return "", err
		}
	}
	runStrategy, _, _ = unstructured.NestedString(vm.Object, "spec", "runStrategy")
	return runStrategy, nil
}

// cleanupSnapshotRestore ends what a deleted RestoreJob had under way. It also
// runs for a job whose Backup is gone, which may be any strategy's.
//
// An error keeps the finalizer, so the cleanup is retried: a
// VirtualMachineRestore left behind would go on rewriting a VM nobody follows
// any more and block every later restore of it.
func (r *RestoreJobReconciler) cleanupSnapshotRestore(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob) error {
	if err := r.cleanupUnfinishedNewDisk(ctx, restoreJob); err != nil {
		return err
	}
	vmr, err := r.Resource(vmRestoreGVR).Namespace(restoreJob.Namespace).Get(ctx, restoreJob.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("get VirtualMachineRestore %s/%s: %w", restoreJob.Namespace, restoreJob.Name, err)
	}
	restoreCreated := err == nil && vmr.GetAnnotations()[restoredByRestoreJobUIDAnnotation] == string(restoreJob.UID)
	if err := r.deleteVMRestore(ctx, restoreJob); err != nil {
		return err
	}

	if !meta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondPreparationStarted) ||
		restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded || restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		return nil
	}
	backup := &backupsv1alpha1.Backup{}
	err = r.Get(ctx, client.ObjectKey{Namespace: restoreJob.Namespace, Name: restoreJob.Spec.BackupRef.Name}, backup)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	if err != nil {
		r.Recorder.Event(restoreJob, corev1.EventTypeWarning, "RestoreInterrupted", fmt.Sprintf(
			"deleted before it finished, and Backup %s is gone; look for suspended HelmReleases and for PVCs named *-orig-%s in this namespace",
			restoreJob.Spec.BackupRef.Name, shortHash(restoreJob.Name)))
		return nil
	}
	undone := false
	if !restoreCreated {
		if undone, err = r.undoRevertPreparation(ctx, restoreJob, backup); err != nil {
			return fmt.Errorf("undo the preparation of RestoreJob %s/%s: %w", restoreJob.Namespace, restoreJob.Name, err)
		}
	}
	if undone {
		r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "RestoreInterrupted", "deleted before any disk was touched; the application is back as it was")
		return nil
	}
	opts, _ := parseSnapshotRestoreOptions(restoreJob.Spec.Options)
	r.Recorder.Event(restoreJob, corev1.EventTypeWarning, "RestoreInterrupted", "deleted before it finished, after it had started replacing disks"+
		r.revertLeftovers(ctx, restoreJob, backup, resolveRestoreTarget(restoreJob, backup, opts), opts))
	return nil
}

// undoRevertPreparation gives the VM its spec back and resumes the releases,
// and reports false, changing nothing, once a disk was replaced or moved
// aside: a release resumed then has CDI provision an empty disk under the
// name of the one that is kept.
func (r *RestoreJobReconciler) undoRevertPreparation(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup) (bool, error) {
	ns, ref := backup.Namespace, backup.Spec.ApplicationRef
	var releases []string
	if disks := restoreDisks(backup, backup.Status.UnderlyingResources); disks != nil {
		for _, dv := range disks.DataVolumes {
			releases = append(releases, dv.DataVolumeName)
		}
	}
	for _, name := range releases {
		orig, err := r.getOrigPVC(ctx, ns, name+"-orig-"+shortHash(restoreJob.Name))
		if err != nil {
			return false, err
		}
		if orig != nil && foreignOrigPVC(orig, restoreJob) == nil {
			return false, nil
		}
		pvc := &corev1.PersistentVolumeClaim{}
		if err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, pvc); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		dv, err := r.Resource(dataVolumeGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if pvc.DeletionTimestamp != nil || dv.GetDeletionTimestamp() != nil || pvc.Annotations[restoredByRestoreJobUIDAnnotation] == string(restoreJob.UID) {
			return false, nil
		}
	}
	if ref.Kind == vmInstanceKind {
		vmName := vmNamePrefix + ref.Name
		if _, err := r.restoreVMSpec(ctx, ns, vmName); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		releases = append(releases, vmName)
	}
	for _, name := range releases {
		if err := r.setHelmReleaseSuspended(ctx, ns, name, false); err != nil {
			return false, err
		}
	}
	return true, nil
}

// revertLeftovers is preparationLeftovers with the state of the VM added.
func (r *RestoreJobReconciler) revertLeftovers(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, target restoreTarget, opts RestoreOptions) string {
	left := r.preparationLeftovers(ctx, restoreJob, backup, backup.Status.UnderlyingResources, target, opts)
	if backup.Spec.ApplicationRef.Kind != vmInstanceKind {
		return left
	}
	vmName := vmNamePrefix + backup.Spec.ApplicationRef.Name
	vm, err := r.Resource(virtualMachineGVR).Namespace(backup.Namespace).Get(ctx, vmName, metav1.GetOptions{})
	if err == nil && vm.GetAnnotations()[preRevertVMSpecAnnotation] != "" {
		left += fmt.Sprintf("; VirtualMachine %s is halted, its spec from before the revert is in its annotation %s", vmName, preRevertVMSpecAnnotation)
	}
	return left
}

// forceHelmReleaseUpgrade has helm-controller run a one-off upgrade of a
// resumed release. Preparation deleted the disk's DataVolume, and a resumed
// release whose chart and values did not change is not upgraded again, so
// without it the DataVolume stays deleted: the claim is left with no owner
// and outlives the VMDisk. The token is the RestoreJob's UID, so later passes
// of the same job do not ask again. The release's state at the request is
// recorded next to it, see upgradeBaselineAnnotation; the update is refused on
// a conflict, so that state is exactly the one the request follows.
func (r *RestoreJobReconciler) forceHelmReleaseUpgrade(ctx context.Context, ns, name, token string) error {
	// helm-controller writes the release right after it is resumed, so a single read-update loses the race often enough to warn for nothing.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		ann := hr.GetAnnotations()
		if ann["reconcile.fluxcd.io/forceAt"] == token {
			return nil
		}
		if ann == nil {
			ann = map[string]string{}
		}
		ann["reconcile.fluxcd.io/requestedAt"] = token
		ann["reconcile.fluxcd.io/forceAt"] = token
		ann[upgradeBaselineAnnotation] = upgradeBaselineOf(hr, token)
		hr.SetAnnotations(ann)
		_, err = r.Resource(helmReleaseGVR).Namespace(ns).Update(ctx, hr, metav1.UpdateOptions{})
		return err
	})
}
