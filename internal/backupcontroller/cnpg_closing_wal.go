// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

const (
	// backupCondClosingWALArchived is False while a finished base backup waits
	// for the last WAL file it needs to appear in the archive.
	backupCondClosingWALArchived = "ClosingWALArchived"

	// restoreCondTargetBackupsFinished is False while a restore waits for a
	// backup of its target: replacing the Cluster would lose the WAL that
	// backup still has to archive.
	restoreCondTargetBackupsFinished = "TargetBackupsFinished"

	// cnpgClosingWALDeadline bounds both waits. A backup taken on the primary
	// ships its last WAL file in seconds. One taken on a standby leaves the
	// file open until the primary fills it or archive_timeout passes, 5
	// minutes by default.
	cnpgClosingWALDeadline = 15 * time.Minute

	// barmanWALNameLen is the length of a WAL file name: timeline, log and
	// segment, 8 hex digits each. barman-cloud keeps the files in directories
	// named after the first two.
	barmanWALNameLen = 24
	barmanWALDirLen  = 16
)

// barmanWALPrefix is the key of an uncompressed WAL file in a barman-cloud
// archive, and the prefix of a compressed one.
func barmanWALPrefix(path, serverName, wal string) string {
	key := strings.Join([]string{serverName, "wals", wal[:barmanWALDirLen], wal}, "/")
	if path == "" {
		return key
	}
	return path + "/" + key
}

// isBarmanWAL reports whether key is the WAL file at prefix, and not the
// .partial file or the .backup label that are archived next to it.
func isBarmanWAL(key, prefix string) bool {
	suffix, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return false
	}
	switch suffix {
	case "", ".gz", ".bz2", ".xz", ".zst", ".lz4", ".snappy":
		return true
	}
	return false
}

// cnpgWALStored reports whether the WAL file is in the archive of serverName.
// The status of a cnpg.io/Backup does not say it: CloudNativePG records endWal
// when the base backup ends, whether that file was archived or not.
func (s objectStore) cnpgWALStored(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName, wal string) (bool, error) {
	if len(wal) != barmanWALNameLen {
		return false, fmt.Errorf("%q is not a WAL file name", wal)
	}
	return s.cnpgArchived(ctx, namespace, store, func(path string) string { return barmanWALPrefix(path, serverName, wal) }, isBarmanWAL)
}

// cnpgBaseBackupStored reports whether the archive of serverName has the base
// backup. barman-cloud writes backup.info after everything else of it.
func (s objectStore) cnpgBaseBackupStored(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName, backupID string) (bool, error) {
	return s.cnpgArchived(ctx, namespace, store,
		func(path string) string { return barmanBaseBackupPrefix(path, serverName, backupID) + "backup.info" },
		func(key, prefix string) bool { return key == prefix })
}

// cnpgArchived reports whether the archive has an object that starts with the
// prefix of its path and matches.
func (s objectStore) cnpgArchived(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, prefixAt func(path string) string, match func(key, prefix string) bool) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, artifactSizeProbeTimeout)
	defer cancel()

	bucket, path, err := parseBarmanS3DestinationPath(store.DestinationPath)
	if err != nil {
		return false, err
	}
	conn, err := s.cnpgS3Connection(ctx, namespace, store)
	if err != nil {
		return false, err
	}
	lister, err := s.lister(conn)
	if err != nil {
		return false, err
	}
	prefix := prefixAt(path)
	objects, err := lister.ListObjects(ctx, bucket, prefix, true)
	if err != nil {
		return false, err
	}
	for _, obj := range objects {
		if match(obj.Key, prefix) {
			return true, nil
		}
	}
	return false, nil
}

type cnpgWALState int

const (
	// cnpgWALMissing: not in the archive, or the archive did not answer. Worth
	// another look, and never a reason for a restore to go on.
	cnpgWALMissing cnpgWALState = iota
	cnpgWALStored
	// cnpgWALNotChecked: the controller has no way to read this archive. The
	// backup may well be good, so nothing that worked before is refused; the
	// condition says that it was not checked.
	cnpgWALNotChecked
)

// cnpgClosingWAL looks for the last WAL file of a backup, wal, in its archive
// and says what it found. noAnswer tells a cnpgWALMissing that only means the
// archive could not be listed.
func (s objectStore) cnpgClosingWAL(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName, wal string) (state cnpgWALState, message string, noAnswer bool) {
	if wal == "" {
		return cnpgWALMissing, "CloudNativePG has not recorded the last WAL file of the backup yet", false
	}
	stored, err := s.cnpgWALStored(ctx, namespace, store, serverName, wal)
	switch {
	case errors.Is(err, errArchiveNotReadable):
		return cnpgWALNotChecked, fmt.Sprintf("the archive was not checked for WAL file %s, the last one the backup needs: %v", wal, err), false
	case err != nil:
		return cnpgWALMissing, fmt.Sprintf("cannot check that WAL file %s, the last one the backup needs, is in the archive: %v", wal, err), true
	case !stored:
		return cnpgWALMissing, fmt.Sprintf("WAL file %s, the last one the backup needs, is not in the archive yet", wal), false
	}
	return cnpgWALStored, fmt.Sprintf("WAL file %s, the last one the backup needs, is in the archive", wal), false
}

// closingWALCondition reports a state that lets the backup or the restore go on.
func closingWALCondition(conditionType string, state cnpgWALState, message string) metav1.Condition {
	cond := metav1.Condition{Type: conditionType, Status: metav1.ConditionTrue, Reason: "Archived", Message: message}
	if state == cnpgWALNotChecked {
		cond.Status, cond.Reason = metav1.ConditionUnknown, "NotChecked"
	}
	return cond
}

// waitForCNPGClosingWAL holds a finished base backup until its last WAL file
// is archived. Without that file the backup cannot be restored, and once the
// Cluster is gone the file never comes. It reports true when the job can go on.
//
// Only an archive that was listed without the file fails the job. The database
// pods can reach a bucket this controller cannot, so one that never answered
// says nothing about the backup: the job goes on and says it was not checked.
func (r *BackupJobReconciler) waitForCNPGClosingWAL(ctx context.Context, j *backupsv1alpha1.BackupJob, b *cnpgtypes.Backup, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName string) (bool, ctrl.Result, error) {
	state, message, noAnswer := r.objectStore().cnpgClosingWAL(ctx, j.Namespace, store, serverName, b.Status.EndWal)
	if state != cnpgWALMissing {
		apimeta.SetStatusCondition(&j.Status.Conditions, closingWALCondition(backupCondClosingWALArchived, state, message))
		return true, ctrl.Result{}, nil
	}
	reason := "WaitingForWAL"
	if noAnswer {
		reason = "ArchiveNotAnswering"
		if was := apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived); was != nil && was.Reason == "WaitingForWAL" {
			// It answered before, and the file was not there.
			noAnswer, reason, message = false, was.Reason, was.Message
		}
	}
	apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type:    backupCondClosingWALArchived,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	since := apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived).LastTransitionTime
	if time.Since(since.Time) > cnpgClosingWALDeadline {
		if noAnswer {
			apimeta.SetStatusCondition(&j.Status.Conditions, closingWALCondition(backupCondClosingWALArchived, cnpgWALNotChecked, fmt.Sprintf(
				"the archive did not answer for %s and was not checked, so the backup may be impossible to restore: %s", cnpgClosingWALDeadline, message)))
			return true, ctrl.Result{}, nil
		}
		result, err := r.markBackupJobFailed(ctx, j, fmt.Sprintf(
			"the backup cannot be restored: %s, %s after the base backup ended", message, cnpgClosingWALDeadline))
		return false, result, err
	}
	result, err := r.waitCNPGBackupJob(ctx, j, reason, message)
	return false, result, err
}

// cnpgUnfinishedBackup returns the name of a BackupJob whose cnpg.io/Backup of
// clusterName is not stored in full yet, or "". A job without a cnpg.io/Backup
// does not count: it waits for the restore and has nothing to lose. Both are
// read from the apiserver, the answer decides whether the Cluster is deleted.
func (r *RestoreJobReconciler) cnpgUnfinishedBackup(ctx context.Context, namespace, clusterName string) (string, error) {
	list := &cnpgtypes.BackupList{}
	if err := r.apiReader().List(ctx, list, client.InNamespace(namespace),
		client.MatchingLabels{cnpgClusterLabel: clusterName},
		client.HasLabels{backupsv1alpha1.OwningJobNameLabel}); err != nil {
		return "", fmt.Errorf("list cnpg.io/Backups of Cluster %s/%s: %w", namespace, clusterName, err)
	}
	for i := range list.Items {
		b := &list.Items[i]
		if b.Status.Phase == cnpgBackupPhaseFailed {
			continue
		}
		job := &backupsv1alpha1.BackupJob{}
		key := client.ObjectKey{Namespace: namespace, Name: b.Labels[backupsv1alpha1.OwningJobNameLabel]}
		if err := r.apiReader().Get(ctx, key, job); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", err
		}
		if backupOfJob(list.Items[i:i+1], job) == nil {
			continue
		}
		if job.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded && job.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			return job.Name, nil
		}
	}
	return "", nil
}

// waitForTargetCNPGBackups holds a restore before it replaces a Cluster that
// is being backed up. A backup that never ends does not block it forever: past
// the deadline the restore goes on and that backup fails. It reports true when
// the restore can go on.
func (r *RestoreJobReconciler) waitForTargetCNPGBackups(ctx context.Context, rj *backupsv1alpha1.RestoreJob, namespace, clusterName string) (bool, error) {
	unfinished, err := r.cnpgUnfinishedBackup(ctx, namespace, clusterName)
	if err != nil {
		return false, err
	}
	if unfinished == "" {
		if apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondTargetBackupsFinished) != nil {
			apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
				Type:    restoreCondTargetBackupsFinished,
				Status:  metav1.ConditionTrue,
				Reason:  "Finished",
				Message: "no backup of the target is running",
			})
		}
		return true, nil
	}
	changed := apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
		Type:   restoreCondTargetBackupsFinished,
		Status: metav1.ConditionFalse,
		Reason: "WaitingForBackup",
		Message: fmt.Sprintf("waiting up to %s for BackupJob %s of the target to finish: replacing the data now would lose that backup",
			cnpgClosingWALDeadline, unfinished),
	})
	since := apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondTargetBackupsFinished).LastTransitionTime
	if time.Since(since.Time) > cnpgClosingWALDeadline {
		return true, nil
	}
	if changed {
		return false, r.Status().Update(ctx, rj)
	}
	return false, nil
}
