package backupcontroller

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const (
	// restoreCondReleasesUpgraded records when every release a Velero restore
	// resumed was asked to upgrade; the wait for them to become Ready counts
	// from it.
	restoreCondReleasesUpgraded = "ReleasesUpgraded"
	// How long the releases forced after a Velero restore may take to become
	// Ready before the RestoreJob fails.
	restoreReleasesReadyDeadline = 10 * time.Minute
)

// restoredReleases names the HelmReleases resumeRestoredReleases resumes and
// forces: each disk's, then the VM's.
func restoredReleases(backup *backupsv1alpha1.Backup, ur *runtime.RawExtension, target restoreTarget) []string {
	var names []string
	if disks := restoreDisks(backup, ur); disks != nil {
		for _, dv := range disks.DataVolumes {
			names = append(names, dv.DataVolumeName)
		}
	}
	if backup.Spec.ApplicationRef.Kind == vmInstanceKind {
		names = append(names, vmNamePrefix+target.AppName)
	}
	return names
}

// helmReleaseOutcome reads what helm-controller made of the upgrade a restore
// forced with token. Until the release has taken that request
// (status.lastHandledForceAt) and reported Ready for its current generation,
// an earlier Ready says nothing about the restored objects. A release Ready
// after the forced upgrade is done; one Stalled has stopped retrying and is
// failed; anything else is still going, with its Ready message as the reason.
func helmReleaseOutcome(hr *unstructured.Unstructured, token string) (ready, failed bool, message string) {
	if handled, _, _ := unstructured.NestedString(hr.Object, "status", "lastHandledForceAt"); handled != token {
		return false, false, "has not taken the upgrade request yet"
	}
	conditions, _, _ := unstructured.NestedSlice(hr.Object, "status", "conditions")
	var readyCond, stalledCond map[string]any
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok {
			continue
		}
		switch cond["type"] {
		case "Ready":
			readyCond = cond
		case "Stalled":
			stalledCond = cond
		}
	}
	if readyCond == nil {
		return false, false, "has not reported Ready yet"
	}
	if observed, _, _ := unstructured.NestedInt64(readyCond, "observedGeneration"); observed < hr.GetGeneration() {
		return false, false, "has not reconciled its current generation yet"
	}
	msg, _ := readyCond["message"].(string)
	switch readyCond["status"] {
	case string(metav1.ConditionTrue):
		return true, false, ""
	case string(metav1.ConditionFalse):
		if stalledCond != nil && stalledCond["status"] == string(metav1.ConditionTrue) {
			return false, true, msg
		}
	}
	if msg == "" {
		msg = "upgrade in progress"
	}
	return false, false, msg
}

// awaitRestoredReleases reports whether every release in names that exists
// became Ready after the upgrade the restore forced. A failed release, or one not Ready
// within restoreReleasesReadyDeadline of the upgrade request, fails the
// RestoreJob with the release's Ready message: the data is back, but the
// application is not, and a Succeeded job would hide that. The wait is a
// requeue, never a sleep. done is false while the caller must return result.
func (r *RestoreJobReconciler) awaitRestoredReleases(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns string, names []string, leftovers func() string) (done bool, result ctrl.Result, err error) {
	if len(names) == 0 {
		return true, ctrl.Result{}, nil
	}
	if !meta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondReleasesUpgraded) {
		before := restoreJob.DeepCopy()
		meta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
			Type:    restoreCondReleasesUpgraded,
			Status:  metav1.ConditionTrue,
			Reason:  "WaitingForReleases",
			Message: fmt.Sprintf("waiting for HelmRelease %s to become Ready", strings.Join(names, ", ")),
		})
		if err := r.Status().Patch(ctx, restoreJob, client.MergeFrom(before)); err != nil {
			restoreJob.Status.Conditions = before.Status.Conditions
			return false, ctrl.Result{}, err
		}
	}

	var pending []string
	for _, name := range names {
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case errors.IsNotFound(err):
			// resumeAndUpgrade leaves a missing release alone too: the
			// restore brought back no such application.
			continue
		case err != nil:
			return false, ctrl.Result{}, fmt.Errorf("get HelmRelease %s: %w", name, err)
		}
		ready, failed, message := helmReleaseOutcome(hr, string(restoreJob.UID))
		if failed {
			res, err := r.markPreparedRestoreFailed(ctx, restoreJob, fmt.Sprintf(
				"Velero restored the data, but HelmRelease %s failed after the restore: %s", name, message)+leftovers())
			return false, res, err
		}
		if !ready {
			pending = append(pending, fmt.Sprintf("%s (%s)", name, message))
		}
	}
	if len(pending) == 0 {
		return true, ctrl.Result{}, nil
	}
	cond := meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondReleasesUpgraded)
	if time.Since(cond.LastTransitionTime.Time) > restoreReleasesReadyDeadline {
		res, err := r.markPreparedRestoreFailed(ctx, restoreJob, fmt.Sprintf(
			"Velero restored the data, but HelmRelease %s did not become Ready within %s of the restore",
			strings.Join(pending, ", "), restoreReleasesReadyDeadline)+leftovers())
		return false, res, err
	}
	r.Recorder.Event(restoreJob, corev1.EventTypeNormal, "ResumeRelease",
		fmt.Sprintf("Waiting for HelmRelease %s to become Ready", strings.Join(pending, ", ")))
	return false, ctrl.Result{RequeueAfter: defaultRestoreRequeueAfter}, nil
}
