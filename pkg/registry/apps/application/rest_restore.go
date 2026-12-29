// SPDX-License-Identifier: Apache-2.0

package application

import (
	"context"
	"fmt"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
)

// restoreHoldLimit bounds how long a RestoreJob can keep its application from
// being deleted: a day for the data, which is the longest any driver waits for
// it, and time for the steps around. A job whose driver is gone never reaches
// a final phase.
const restoreHoldLimit = 26 * time.Hour

// suspendedByRestore reports whether a restore suspended the release.
func suspendedByRestore(hr *helmv2.HelmRelease) bool {
	if !hr.Spec.Suspend {
		return false
	}
	for _, key := range backupsv1alpha1.SuspendedByRestoreAnnotations {
		if hr.Annotations[key] != "" {
			return true
		}
	}
	return false
}

// refuseDeleteDuringRestore refuses to delete an application while a RestoreJob
// keeps its release suspended: Flux skips the uninstall of a suspended release,
// and the restore could bring back what a forced uninstall removed.
func (r *REST) refuseDeleteDuringRestore(ctx context.Context, name string, hr *helmv2.HelmRelease) error {
	if !hr.Spec.Suspend {
		return nil
	}
	// Uncached: a job that has just started must be seen.
	jobs := &backupsv1alpha1.RestoreJobList{}
	if err := r.w.List(ctx, jobs, client.InNamespace(hr.Namespace)); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil // backups are not installed
		}
		return fmt.Errorf("list RestoreJobs: %w", err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if !restoreRunning(job, time.Now()) {
			continue
		}
		holds, err := r.restoreHolds(ctx, job, name, hr)
		if err != nil {
			return err
		}
		if holds {
			return apierrors.NewConflict(r.gvr.GroupResource(), name, fmt.Errorf(
				"RestoreJob %s is restoring it, and deleting it now would leave its resources behind; wait until the RestoreJob finishes or delete the RestoreJob, then try again", job.Name))
		}
	}
	return nil
}

// restoreRunning reports whether the job may still act on its target. One
// that is being deleted may be putting the target back.
func restoreRunning(job *backupsv1alpha1.RestoreJob, now time.Time) bool {
	if job.Status.StartedAt == nil {
		return false // has not touched anything yet
	}
	since := job.Status.StartedAt.Time
	switch {
	case !job.DeletionTimestamp.IsZero():
		since = job.DeletionTimestamp.Time
	case job.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded, job.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed:
		return false
	}
	return now.Sub(since) < restoreHoldLimit
}

// restoreHolds reports whether the job suspended the release. A mark with the
// job's UID is enough, and the only sign on a disk that is restored with its
// VMInstance. Otherwise the job must restore into this very application.
func (r *REST) restoreHolds(ctx context.Context, job *backupsv1alpha1.RestoreJob, name string, hr *helmv2.HelmRelease) (bool, error) {
	for _, key := range backupsv1alpha1.SuspendedByRestoreAnnotations {
		if job.UID != "" && hr.Annotations[key] == string(job.UID) {
			return true, nil
		}
	}
	var target corev1.TypedLocalObjectReference
	if job.Spec.TargetApplicationRef != nil {
		target = *job.Spec.TargetApplicationRef
	} else {
		backup := &backupsv1alpha1.Backup{}
		if err := r.w.Get(ctx, client.ObjectKey{Namespace: job.Namespace, Name: job.Spec.BackupRef.Name}, backup); err != nil {
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("get Backup %s of RestoreJob %s: %w", job.Spec.BackupRef.Name, job.Name, err)
		}
		target = backup.Spec.ApplicationRef
	}
	group := appsv1alpha1.GroupName
	if target.APIGroup != nil && *target.APIGroup != "" {
		group = *target.APIGroup
	}
	return group == r.gvk.Group && target.Kind == r.gvk.Kind && target.Name == name, nil
}

// resumeAfterRestore resumes a release that a finished, failed or deleted
// RestoreJob left suspended, so that Flux uninstalls it once it is deleted.
func (r *REST) resumeAfterRestore(ctx context.Context, hr *helmv2.HelmRelease, dryRun []string) error {
	before := hr.DeepCopy()
	hr.Spec.Suspend = false
	for _, key := range backupsv1alpha1.SuspendedByRestoreAnnotations {
		delete(hr.Annotations, key)
	}
	return r.w.Patch(ctx, hr, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), &client.PatchOptions{DryRun: dryRun})
}
