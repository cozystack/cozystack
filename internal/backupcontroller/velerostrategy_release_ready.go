// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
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
	// upgradeBaselineAnnotation records on a HelmRelease the state it was in
	// when a restore forced its upgrade, as JSON upgradeBaseline, so the
	// outcome of that upgrade can be told from an older Ready.
	upgradeBaselineAnnotation = "backups.cozystack.io/upgrade-baseline"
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

// upgradeBaseline is the state of a HelmRelease when a restore forced its
// upgrade: the newest release revision in status.history and the failure
// counter. helm-controller counts a failed release action in status.failures
// and clears it on a successful install or upgrade, which adds a revision.
type upgradeBaseline struct {
	Token    string `json:"token"`
	Revision int64  `json:"revision"`
	Failures int64  `json:"failures"`
}

// helmReleaseRevision returns the newest revision in status.history and its
// status, or 0 when the release has none.
func helmReleaseRevision(hr *unstructured.Unstructured) (int64, string) {
	history, _, _ := unstructured.NestedSlice(hr.Object, "status", "history")
	if len(history) == 0 {
		return 0, ""
	}
	latest, ok := history[0].(map[string]any)
	if !ok {
		return 0, ""
	}
	version, _, _ := unstructured.NestedInt64(latest, "version")
	status, _, _ := unstructured.NestedString(latest, "status")
	return version, status
}

// upgradeBaselineOf returns the upgradeBaselineAnnotation value for a force
// request made with token on hr as it is now.
func upgradeBaselineOf(hr *unstructured.Unstructured, token string) string {
	revision, _ := helmReleaseRevision(hr)
	failures, _, _ := unstructured.NestedInt64(hr.Object, "status", "failures")
	raw, _ := json.Marshal(upgradeBaseline{Token: token, Revision: revision, Failures: failures})
	return string(raw)
}

// helmReleaseOutcome reads what helm-controller made of the upgrade a restore
// forced with token. Handling the request (status.lastHandledForceAt) is not
// enough, and neither is Ready: a forced upgrade that fails to render leaves
// the deployed revision in place, and the next ordinary reconcile finds that
// revision in sync with the values and reports Ready again. So the outcome is
// measured against the state recorded with the request: a newer deployed
// revision with Ready=True is success, a failure counted since the request is
// failure, with the release's message. A release forced by a controller that
// recorded no baseline falls back to Ready alone.
func helmReleaseOutcome(hr *unstructured.Unstructured, token string) (ready, failed bool, message string) {
	if handled, _, _ := unstructured.NestedString(hr.Object, "status", "lastHandledForceAt"); handled != token {
		return false, false, "has not taken the upgrade request yet"
	}
	var base *upgradeBaseline
	if raw, ok := hr.GetAnnotations()[upgradeBaselineAnnotation]; ok {
		var b upgradeBaseline
		if err := json.Unmarshal([]byte(raw), &b); err == nil && b.Token == token {
			base = &b
		}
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
	if base != nil {
		revision, status := helmReleaseRevision(hr)
		if revision > base.Revision && status == "deployed" && readyCond["status"] == string(metav1.ConditionTrue) {
			return true, false, ""
		}
		if failures, _, _ := unstructured.NestedInt64(hr.Object, "status", "failures"); failures > base.Failures {
			// Released carries the failed action's own message; Ready may
			// already be back to the old revision's.
			if released := conditionMessage(conditions, "Released", metav1.ConditionFalse); released != "" {
				msg = released
			}
			return false, true, msg
		}
		if revision > base.Revision && status == "failed" {
			return false, true, fmt.Sprintf("revision %d is %s: %s", revision, status, msg)
		}
	}
	switch readyCond["status"] {
	case string(metav1.ConditionTrue):
		if base == nil {
			return true, false, ""
		}
		msg = "no new revision since the upgrade request yet"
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

// conditionMessage returns the message of the condition of type t when its
// status is status, or "".
func conditionMessage(conditions []any, t string, status metav1.ConditionStatus) string {
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if ok && cond["type"] == t && cond["status"] == string(status) {
			msg, _ := cond["message"].(string)
			return msg
		}
	}
	return ""
}

// failedRestoredRelease returns the first release in names whose upgrade forced
// with token failed, with the release's message, or "" when none did.
func (r *RestoreJobReconciler) failedRestoredRelease(ctx context.Context, ns string, names []string, token string) (name, message string, err error) {
	for _, name := range names {
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return "", "", fmt.Errorf("get HelmRelease %s: %w", name, err)
		}
		if _, failed, message := helmReleaseOutcome(hr, token); failed {
			return name, message, nil
		}
	}
	return "", "", nil
}

// awaitRestoredReleases reports whether every release in names that exists
// became Ready after the upgrade the restore forced. A failed release, one
// deleted during the wait, or one not Ready within
// restoreReleasesReadyDeadline of the upgrade request, fails the
// RestoreJob with the release's Ready message: the data is back, but the
// application is not, and a Succeeded job would hide that. The wait is a
// requeue, never a sleep. done is false while the caller must return result.
func (r *RestoreJobReconciler) awaitRestoredReleases(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, ns string, names []string, leftovers func() string) (done bool, result ctrl.Result, err error) {
	if len(names) == 0 {
		return true, ctrl.Result{}, nil
	}
	releases := map[string]*unstructured.Unstructured{}
	var found []string
	for _, name := range names {
		hr, err := r.Resource(helmReleaseGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case errors.IsNotFound(err):
			continue
		case err != nil:
			return false, ctrl.Result{}, fmt.Errorf("get HelmRelease %s: %w", name, err)
		}
		releases[name] = hr
		found = append(found, strconv.Quote(name))
	}
	if !meta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondReleasesUpgraded) {
		before := restoreJob.DeepCopy()
		meta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
			Type:   restoreCondReleasesUpgraded,
			Status: metav1.ConditionTrue,
			Reason: "WaitingForReleases",
			// The quoted names are read back below to tell a release that
			// went missing during the wait.
			Message: fmt.Sprintf("waiting for HelmReleases to become Ready: [%s]", strings.Join(found, ", ")),
		})
		if err := r.Status().Patch(ctx, restoreJob, client.MergeFrom(before)); err != nil {
			restoreJob.Status.Conditions = before.Status.Conditions
			return false, ctrl.Result{}, err
		}
	}

	cond := meta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondReleasesUpgraded)
	var pending []string
	for _, name := range names {
		hr, ok := releases[name]
		if !ok {
			if strings.Contains(cond.Message, strconv.Quote(name)) {
				res, err := r.markPreparedRestoreFailed(ctx, restoreJob, fmt.Sprintf(
					"Velero restored the data, but HelmRelease %s was deleted before the restore finished", name)+leftovers())
				return false, res, err
			}
			// resumeAndUpgrade leaves a missing release alone too: the
			// restore brought back no such application.
			continue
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
