// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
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
	prefix := barmanWALPrefix(path, serverName, wal)
	objects, err := lister.ListObjects(ctx, bucket, prefix, true)
	if err != nil {
		return false, err
	}
	for _, obj := range objects {
		if isBarmanWAL(obj.Key, prefix) {
			return true, nil
		}
	}
	return false, nil
}

// cnpgClosingWALMissing returns why the backup that ends in wal cannot be
// restored yet, or "" when it can. A bucket that cannot be read is a reason
// too: nothing else shows that the file is there.
func (s objectStore) cnpgClosingWALMissing(ctx context.Context, namespace string, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName, wal string) string {
	if wal == "" {
		return "CloudNativePG has not recorded the last WAL file of the backup yet"
	}
	stored, err := s.cnpgWALStored(ctx, namespace, store, serverName, wal)
	switch {
	case err != nil:
		return fmt.Sprintf("cannot check that WAL file %s, the last one the backup needs, is in the archive: %v", wal, err)
	case !stored:
		return fmt.Sprintf("WAL file %s, the last one the backup needs, is not in the archive yet", wal)
	}
	return ""
}

// waitForCNPGClosingWAL holds a finished base backup until its last WAL file
// is archived. Without that file the backup cannot be restored, and once the
// Cluster is gone the file never comes. It reports true when the job can go on.
func (r *BackupJobReconciler) waitForCNPGClosingWAL(ctx context.Context, j *backupsv1alpha1.BackupJob, b *cnpgtypes.Backup, store *strategyv1alpha1.BarmanObjectStoreTemplate, serverName string) (bool, ctrl.Result, error) {
	missing := r.objectStore().cnpgClosingWALMissing(ctx, j.Namespace, store, serverName, b.Status.EndWal)
	if missing == "" {
		apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:    backupCondClosingWALArchived,
			Status:  metav1.ConditionTrue,
			Reason:  "Archived",
			Message: fmt.Sprintf("WAL file %s, the last one the backup needs, is in the archive", b.Status.EndWal),
		})
		return true, ctrl.Result{}, nil
	}
	apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type:    backupCondClosingWALArchived,
		Status:  metav1.ConditionFalse,
		Reason:  "WaitingForWAL",
		Message: missing,
	})
	since := apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived).LastTransitionTime
	if time.Since(since.Time) > cnpgClosingWALDeadline {
		result, err := r.markBackupJobFailed(ctx, j, fmt.Sprintf(
			"the backup cannot be restored: %s, %s after the base backup ended", missing, cnpgClosingWALDeadline))
		return false, result, err
	}
	result, err := r.waitCNPGBackupJob(ctx, j, "WaitingForWAL", missing)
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
