// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbtypes"
)

const (
	mariadbSkipArtifactCleanupAnnotation = "backups.cozystack.io/skip-artifact-cleanup"

	// Retry cadence while a dump cannot be deleted or a restore from the
	// Backup is still running.
	mariadbCleanupRetryInterval = 30 * time.Second
)

// mariadbDumpCleanupTimeout bounds the object-store round trips of one
// cleanup attempt. The Backup controller has a single worker, so an
// unreachable endpoint stalls every other Backup for this long. A variable
// so tests can shorten it.
var mariadbDumpCleanupTimeout = 10 * time.Second

// cleanupMariaDBBackup deletes the dump a MariaDB Backup was taken as, then
// the operator Backup that wrote it. A run with a folder of its own has all
// dumps in it deleted: a backup pod that failed after its upload and was run
// again leaves more than one. Runs created before that, and those with
// maxRetention, share the prefix of the application, so there the only key
// deleted is one proven to be this Backup's: the dump it records, unless contestedMariaDBDump finds another
// run that could have written it, or, for a Backup taken before dumps were
// recorded, the one findMariaDBDump attributes to its operator Backup. When
// no dump is proven the Backup is released with a Warning and nothing is
// deleted, the operator Backup included, since it is what any later
// attribution would start from. A failed delete holds the Backup and
// retries, as the Redis and Rabbitmq cleanups do. When the operator Backup
// is gone, cleanupOrphanedMariaDBDump deletes the dump instead.
func (r *BackupReconciler) cleanupMariaDBBackup(ctx context.Context, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	logger := getLogger(ctx)
	if backup.Annotations[mariadbSkipArtifactCleanupAnnotation] == "true" {
		logger.Debug("skipping MariaDB artifact cleanup per annotation", "backup", backup.Name, "annotation", mariadbSkipArtifactCleanupAnnotation)
		return ctrl.Result{}, nil
	}

	opName := backup.Spec.DriverMetadata[mariadbBackupNameKey]
	if opName == "" {
		return r.releaseMariaDBCleanup(ctx, backup, "the dump", "the Backup records no k8s.mariadb.com/Backup"), nil
	}

	// The operator Restore reads the dump through the operator Backup, so
	// neither may go while a restore from this Backup runs.
	restore, stranded, err := r.activeRestoreOf(ctx, backup, opName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if restore != "" {
		logger.Debug("holding MariaDB Backup cleanup while a restore from it runs", "backup", backup.Name, "restore", restore)
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactCleanupWaiting",
				"%s is restoring from this Backup; its dump is deleted once the restore finishes. Annotate the Backup %s=true to release it now and leave the dump",
				restore, mariadbSkipArtifactCleanupAnnotation)
		}
		return ctrl.Result{RequeueAfter: mariadbCleanupRetryInterval}, nil
	}
	if len(stranded) > 0 {
		return r.deleteStrandedMariaDBRestores(ctx, backup, stranded)
	}

	op := &mariadbtypes.Backup{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: opName}, op); err != nil {
		if apierrors.IsNotFound(err) {
			return r.cleanupOrphanedMariaDBDump(ctx, backup, opName)
		}
		if apimeta.IsNoMatchError(err) {
			return r.releaseMariaDBCleanup(ctx, backup, "the dump",
				fmt.Sprintf("k8s.mariadb.com/Backup %s is gone, so the storage and credentials its dump was written with cannot be read", opName)), nil
		}
		return ctrl.Result{}, err
	}

	s3 := op.Spec.Storage.S3
	if s3 == nil {
		return r.releaseMariaDBCleanup(ctx, backup, fmt.Sprintf("the dump on the storage volume of k8s.mariadb.com/Backup %s", opName),
			"PVC and Volume storage is not reachable from the controller"), nil
	}
	prefix := mariadbOperatorS3Prefix(s3.Prefix)
	location := fmt.Sprintf("s3://%s/%s", s3.Bucket, prefix)

	ownFolder := isOwnMariaDBFolder(op.Annotations[mariadbOwnFolderAnnotation], s3.Prefix)

	// A failed run wrote no dump: whatever its window holds is another run's.
	// Nothing in its own folder is.
	if !ownFolder {
		outcome, _, err := mariadbRunOutcome(ctx, r.apiReader(), op)
		if err != nil {
			return ctrl.Result{}, err
		}
		if outcome != mariadbtypes.ConditionReasonJobComplete {
			return r.releaseMariaDBCleanup(ctx, backup, location,
				fmt.Sprintf("k8s.mariadb.com/Backup %s did not complete successfully, so no dump is its own", opName)), nil
		}
	}

	name := backup.Spec.DriverMetadata[mariadbDumpFileKey]
	if name != "" && !ownFolder {
		if _, ok := parseMariaDBLogicalBackupFile(name); !ok {
			return r.releaseMariaDBCleanup(ctx, backup, location,
				fmt.Sprintf("driverMetadata %s=%q is not the name of a mariadb-operator dump", mariadbDumpFileKey, name)), nil
		}
	}

	conn, err := r.mariadbCleanupConnection(ctx, op)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, fmt.Errorf("resolve S3 credentials: %w", err))
	}

	s3ctx, cancel := context.WithTimeout(ctx, mariadbDumpCleanupTimeout)
	defer cancel()
	store := r.objectStore()
	if ownFolder {
		removed, err := removeMariaDBFolder(s3ctx, store, conn, s3)
		if err != nil {
			return r.retryMariaDBCleanup(ctx, backup, location, err)
		}
		if err := r.deleteMariaDBOperatorBackup(ctx, op); err != nil {
			return ctrl.Result{}, err
		}
		r.reportEmptyMariaDBFolder(backup, removed, location, conn.Endpoint)
		logger.Info("deleted the folder of a MariaDB backup and its operator Backup", "backup", backup.Name, "folder", location, "dumps", removed, "operatorBackup", opName)
		return ctrl.Result{}, nil
	}
	lister, err := store.lister(conn)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, fmt.Errorf("build S3 client: %w", err))
	}
	absent := false
	if name != "" {
		other, found, err := contestedMariaDBDump(s3ctx, lister, r.apiReader(), op, name)
		absent = !found
		if err != nil {
			return r.retryMariaDBCleanup(ctx, backup, location+name, err)
		}
		if other != "" {
			return r.releaseMariaDBCleanup(ctx, backup, location+name,
				fmt.Sprintf("the recorded dump also falls in the lifetime of k8s.mariadb.com/Backup %s, which may have written it; the operator Backup is kept", other)), nil
		}
	} else {
		dump, err := findMariaDBDumpWith(s3ctx, lister, r.apiReader(), op, backup.Spec.TakenAt.Time, true)
		if errors.Is(err, errMariaDBDumpNotFound) || errors.Is(err, errMariaDBDumpAmbiguous) {
			return r.releaseMariaDBCleanup(ctx, backup, location,
				fmt.Sprintf("the Backup records no dump and none is proven to be the one k8s.mariadb.com/Backup %s wrote (%v); the operator Backup is kept", opName, err)), nil
		}
		if err != nil {
			return r.retryMariaDBCleanup(ctx, backup, location, err)
		}
		name = dump.Name
		// Recorded first: once the dump is gone a retry could not match it
		// again, and could match a neighbour's instead.
		base := backup.DeepCopy()
		backup.Spec.DriverMetadata[mariadbDumpFileKey] = name
		backup.Spec.DriverMetadata[mariadbDumpTimeKey] = dump.Timestamp.UTC().Format(time.RFC3339)
		if err := r.Patch(ctx, backup, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, fmt.Errorf("record dump %s on Backup %s: %w", name, backup.Name, err)
		}
	}

	remover, err := store.remover(conn)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, fmt.Errorf("build S3 client: %w", err))
	}
	if err := remover.RemoveObject(s3ctx, s3.Bucket, prefix+name); err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location+name, err)
	}
	if err := r.deleteMariaDBOperatorBackup(ctx, op); err != nil {
		return ctrl.Result{}, err
	}
	if absent {
		logger.Info("MariaDB dump already absent; deleted its operator Backup", "backup", backup.Name, "dump", location+name, "endpoint", conn.Endpoint, "operatorBackup", opName)
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactAlreadyAbsent",
				"%s was not found when listed through %s, so it was deleted earlier or never reached that storage; k8s.mariadb.com/Backup %s is deleted",
				location+name, conn.Endpoint, opName)
		}
		return ctrl.Result{}, nil
	}
	logger.Info("deleted MariaDB dump and its operator Backup", "backup", backup.Name, "dump", location+name, "operatorBackup", opName)
	return ctrl.Result{}, nil
}

func (r *BackupReconciler) reportEmptyMariaDBFolder(backup *backupsv1alpha1.Backup, removed int, location, endpoint string) {
	if removed == 0 && r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactAlreadyAbsent",
			"no dump was found in %s when listed through %s, so it was deleted earlier or never reached that storage", location, endpoint)
	}
}

func (r *BackupReconciler) deleteMariaDBOperatorBackup(ctx context.Context, op *mariadbtypes.Backup) error {
	policy := metav1.DeletePropagationBackground
	if err := r.Delete(ctx, op, &client.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete k8s.mariadb.com/Backup %s/%s: %w", op.Namespace, op.Name, err)
	}
	return nil
}

// cleanupOrphanedMariaDBDump deletes the recorded dump of a Backup whose
// operator Backup is gone, as it can be by the time a namespace being torn
// down reaches the Backup's finalizer: mariadb-operator puts none on its
// Backup. The storage comes from the snapshot the Backup was made with.
// Only a dump on the platform bucket is deleted, since the platform
// credentials are the only ones that do not go with the namespace, and only
// a recorded one: attributing a dump needs the operator Backup's lifetime. A
// folder of its own is deleted without a record.
func (r *BackupReconciler) cleanupOrphanedMariaDBDump(ctx context.Context, backup *backupsv1alpha1.Backup, opName string) (ctrl.Result, error) {
	gone := fmt.Sprintf("k8s.mariadb.com/Backup %s is gone", opName)
	name := backup.Spec.DriverMetadata[mariadbDumpFileKey]
	storage, err := mariadbSnapshotStorage(backup)
	ownFolder := err == nil && storage.S3 != nil && isOwnMariaDBFolder(backup.Spec.DriverMetadata[mariadbOwnFolderAnnotation], storage.S3.Prefix)
	if name == "" && !ownFolder {
		return r.releaseMariaDBCleanup(ctx, backup, "the dump", gone+" and the Backup records no dump, so none can be attributed to it"), nil
	}
	if _, ok := parseMariaDBLogicalBackupFile(name); !ok && !ownFolder {
		return r.releaseMariaDBCleanup(ctx, backup, "the dump",
			fmt.Sprintf("driverMetadata %s=%q is not the name of a mariadb-operator dump", mariadbDumpFileKey, name)), nil
	}
	if err != nil {
		return r.releaseMariaDBCleanup(ctx, backup, "the dump", fmt.Sprintf("%s and its storage cannot be read from the Backup: %v", gone, err)), nil
	}
	if storage.S3 == nil {
		return r.releaseMariaDBCleanup(ctx, backup, "the dump on a storage volume", "PVC and Volume storage is not reachable from the controller"), nil
	}
	op := &mariadbtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: backup.Namespace, Name: opName},
		Spec:       mariadbtypes.BackupSpec{Storage: storage},
	}
	location := fmt.Sprintf("s3://%s/%s%s", storage.S3.Bucket, mariadbOperatorS3Prefix(storage.S3.Prefix), name)

	conn, onPlatform, err := r.mariadbPlatformConnection(ctx, op)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, fmt.Errorf("resolve S3 credentials: %w", err))
	}
	if !onPlatform {
		return r.releaseMariaDBCleanup(ctx, backup, location,
			gone+", and the dump is not on the platform bucket or the platform credentials cannot be read, so no credentials to reach it are left"), nil
	}

	s3ctx, cancel := context.WithTimeout(ctx, mariadbDumpCleanupTimeout)
	defer cancel()
	store := r.objectStore()
	if ownFolder {
		removed, err := removeMariaDBFolder(s3ctx, store, conn, storage.S3)
		if err != nil {
			return r.retryMariaDBCleanup(ctx, backup, location, err)
		}
		r.reportEmptyMariaDBFolder(backup, removed, location, conn.Endpoint)
		getLogger(ctx).Info("deleted the folder of a gone MariaDB operator Backup", "backup", backup.Name, "folder", location, "dumps", removed, "operatorBackup", opName)
		return ctrl.Result{}, nil
	}
	lister, err := store.lister(conn)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, fmt.Errorf("build S3 client: %w", err))
	}
	other, found, err := contestedMariaDBDump(s3ctx, lister, r.apiReader(), op, name)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, err)
	}
	if other != "" {
		return r.releaseMariaDBCleanup(ctx, backup, location,
			fmt.Sprintf("the recorded dump also falls in the lifetime of k8s.mariadb.com/Backup %s, which may have written it", other)), nil
	}
	if !found {
		getLogger(ctx).Info("MariaDB dump already absent", "backup", backup.Name, "dump", location, "endpoint", conn.Endpoint, "operatorBackup", opName)
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactAlreadyAbsent",
				"%s was not found when listed through %s, so it was deleted earlier or never reached that storage", location, conn.Endpoint)
		}
		return ctrl.Result{}, nil
	}
	remover, err := store.remover(conn)
	if err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, fmt.Errorf("build S3 client: %w", err))
	}
	if err := remover.RemoveObject(s3ctx, storage.S3.Bucket, mariadbOperatorS3Prefix(storage.S3.Prefix)+name); err != nil {
		return r.retryMariaDBCleanup(ctx, backup, location, err)
	}
	getLogger(ctx).Info("deleted MariaDB dump of a gone operator Backup", "backup", backup.Name, "dump", location, "operatorBackup", opName)
	return ctrl.Result{}, nil
}

// mariadbSnapshotStorage returns the storage the Backup's operator Backup
// was made with, from the snapshot in status.underlyingResources.
func mariadbSnapshotStorage(backup *backupsv1alpha1.Backup) (mariadbtypes.BackupStorage, error) {
	raw := backup.Status.UnderlyingResources
	if raw == nil || len(raw.Raw) == 0 {
		return mariadbtypes.BackupStorage{}, errors.New("status.underlyingResources is empty")
	}
	var snap mariadbBackupSnapshot
	if err := json.Unmarshal(raw.Raw, &snap); err != nil {
		return mariadbtypes.BackupStorage{}, fmt.Errorf("decode status.underlyingResources: %w", err)
	}
	if snap.Kind != mariadbBackupSnapshotKind || snap.Storage == nil {
		return mariadbtypes.BackupStorage{}, fmt.Errorf("status.underlyingResources is not a %s with storage", mariadbBackupSnapshotKind)
	}
	return buildMariaDBBackupStorage(*snap.Storage)
}

// contestedMariaDBDump returns the name of another operator Backup on op's
// bucket and prefix whose run, finished or not, could have written the dump
// name, or "" when none could, and whether the listing found the dump. The
// size probe that recorded name let only runs finished by then contest it,
// and a run can upload its dump and prune op's through maxRetention before
// it completes. A dump no longer in the bucket is contested by nobody:
// deleting it again removes nothing.
func contestedMariaDBDump(ctx context.Context, lister s3ObjectLister, reader client.Reader, op *mariadbtypes.Backup, name string) (string, bool, error) {
	ts, ok := parseMariaDBLogicalBackupFile(name)
	if !ok {
		return "", false, fmt.Errorf("%q is not the name of a mariadb-operator dump", name)
	}
	s3 := op.Spec.Storage.S3
	key := mariadbOperatorS3Prefix(s3.Prefix) + name
	objects, err := lister.ListObjects(ctx, s3.Bucket, key, false)
	if err != nil {
		return "", false, fmt.Errorf("list s3://%s/%s: %w", s3.Bucket, key, err)
	}
	i := slices.IndexFunc(objects, func(obj s3ObjectInfo) bool { return obj.Key == key })
	if i < 0 {
		return "", false, nil
	}
	others, err := neighbourMariaDBRuns(ctx, reader, op, true)
	if err != nil {
		return "", true, fmt.Errorf("list operator Backups: %w", err)
	}
	d := mariadbDump{Key: key, Name: name, Timestamp: ts, LastModified: objects[i].LastModified}
	for _, other := range others {
		if other.placesOnEitherClock(d) {
			return other.name, true, nil
		}
	}
	return "", true, nil
}

// activeRestoreOf names a restore from backup that has not finished: a
// RestoreJob of it, or an operator Restore reading the dump of opName, the
// operator Backup it was made of; "" when there is none. The operator
// Restore is checked on its own because a RestoreJob can fail, on its
// deadline, while the Restore it created keeps reading the dump.
// mariadb-operator marks a Restore Complete=True once its Job has
// completed or failed.
//
// Once its MariaDB is gone a Restore never gets there, and one that had
// finished falls back to Complete=False when reconciled again: the operator
// stops at resolving the MariaDB. Those a RestoreJob created are returned as
// stranded, for the caller to delete; one somebody else created is not the
// driver's to delete and counts as unfinished.
func (r *BackupReconciler) activeRestoreOf(ctx context.Context, backup *backupsv1alpha1.Backup, opName string) (active string, stranded []*mariadbtypes.Restore, err error) {
	list := &backupsv1alpha1.RestoreJobList{}
	if err := r.apiReader().List(ctx, list, client.InNamespace(backup.Namespace)); err != nil {
		return "", nil, fmt.Errorf("list RestoreJobs: %w", err)
	}
	for i := range list.Items {
		rj := &list.Items[i]
		if rj.Spec.BackupRef.Name != backup.Name {
			continue
		}
		if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded && rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
			return "RestoreJob " + rj.Name, nil, nil
		}
	}
	restores := &mariadbtypes.RestoreList{}
	if err := r.apiReader().List(ctx, restores, client.InNamespace(backup.Namespace)); err != nil {
		// Without the operator's CRDs no Restore can run; the operator
		// Backup read that follows releases the Backup.
		if apimeta.IsNoMatchError(err) {
			return "", nil, nil
		}
		return "", nil, fmt.Errorf("list k8s.mariadb.com/Restores: %w", err)
	}
	for i := range restores.Items {
		restore := &restores.Items[i]
		if restore.Spec.BackupRef == nil || restore.Spec.BackupRef.Name != opName {
			continue
		}
		if apimeta.IsStatusConditionTrue(restore.Status.Conditions, mariadbtypes.ConditionTypeComplete) {
			continue
		}
		target := types.NamespacedName{Namespace: restore.Namespace, Name: restore.Spec.MariaDBRef.Name}
		if restore.Spec.MariaDBRef.Namespace != "" {
			target.Namespace = restore.Spec.MariaDBRef.Namespace
		}
		err := r.apiReader().Get(ctx, target, &mariadbtypes.MariaDB{})
		if err != nil && !apierrors.IsNotFound(err) {
			return "", nil, fmt.Errorf("get k8s.mariadb.com/MariaDB %s of Restore %s: %w", target, restore.Name, err)
		}
		if err != nil && restore.Labels[backupsv1alpha1.OwningJobNameLabel] != "" {
			stranded = append(stranded, restore)
			continue
		}
		return "k8s.mariadb.com/Restore " + restore.Name, nil, nil
	}
	return "", stranded, nil
}

// deleteStrandedMariaDBRestores deletes the operator Restores activeRestoreOf
// found stranded and holds the Backup until they are gone. Their dump may not
// go first: a Restore resumes once a MariaDB of that name exists again, as
// does its Job, which outlives the MariaDB, and mariadb-operator restores the
// nearest dump left under the prefix in place of a missing one. The delete is
// in the foreground so that a Restore stays listed until its Job and pods are
// gone.
func (r *BackupReconciler) deleteStrandedMariaDBRestores(ctx context.Context, backup *backupsv1alpha1.Backup, stranded []*mariadbtypes.Restore) (ctrl.Result, error) {
	names := make([]string, 0, len(stranded))
	for _, restore := range stranded {
		names = append(names, "k8s.mariadb.com/Restore "+restore.Name)
		if !restore.DeletionTimestamp.IsZero() {
			continue
		}
		policy := metav1.DeletePropagationForeground
		if err := r.Delete(ctx, restore, &client.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete k8s.mariadb.com/Restore %s/%s: %w", restore.Namespace, restore.Name, err)
		}
		getLogger(ctx).Info("deleting a MariaDB Restore whose MariaDB is gone", "backup", backup.Name, "restore", restore.Name, "mariadb", restore.Spec.MariaDBRef.Name)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactCleanupWaiting",
			"deleting %s, whose MariaDB is gone; the dump is deleted after that. Annotate the Backup %s=true to release it now and leave the dump",
			strings.Join(names, ", "), mariadbSkipArtifactCleanupAnnotation)
	}
	return ctrl.Result{RequeueAfter: mariadbCleanupRetryInterval}, nil
}

// mariadbCleanupConnection returns how to reach the bucket op wrote to. A
// dump on the platform bucket, which op names by its bucket and by the
// Secret the platform credentials are projected to, is reached as the
// platform reaches it now, so a Backup taken before the endpoint moved is
// still deleted. Any other bucket, or the platform bucket while the
// platform credentials are missing or malformed, is reached as op recorded
// it; a delete that fails there is handled by retryMariaDBCleanup like any
// other. A failed read of the platform credentials is retried instead: the
// recorded endpoint may be the one the platform moved off, where the dump
// would be found missing and reported deleted.
func (r *BackupReconciler) mariadbCleanupConnection(ctx context.Context, op *mariadbtypes.Backup) (s3Connection, error) {
	conn, onPlatform, err := r.mariadbPlatformConnection(ctx, op)
	if err != nil || onPlatform {
		return conn, err
	}
	return mariadbS3Connection(ctx, r.objectStore(), op.Namespace, op.Spec.Storage.S3)
}

// mariadbPlatformConnection returns the platform's connection to the bucket
// op wrote to, and false when op did not write to the platform bucket or the
// platform credentials are missing or malformed. Only a failed read of the
// platform credentials is an error.
func (r *BackupReconciler) mariadbPlatformConnection(ctx context.Context, op *mariadbtypes.Backup) (s3Connection, bool, error) {
	if !r.CredentialsConfig.IsEnabled() {
		return s3Connection{}, false, nil
	}
	conn, bucket, err := r.platformS3Connection(ctx)
	var projErr *ProjectionError
	switch {
	case errors.As(err, &projErr) && projErr.Reason == ReasonAPIError:
		return s3Connection{}, false, err
	case err != nil:
		getLogger(ctx).Info("cannot read the platform backup credentials; using the operator Backup's own", "operatorBackup", op.Name, "error", err)
		return s3Connection{}, false, nil
	case bucket != op.Spec.Storage.S3.Bucket || op.Spec.Storage.S3.AccessKeyIdSecretKeyRef.Name != r.CredentialsConfig.TargetSecretName:
		return s3Connection{}, false, nil
	}
	// A strategy can pin a private CA for the platform bucket; the platform
	// credentials carry none.
	if tls := op.Spec.Storage.S3.TLS; conn.Secure && tls != nil && tls.CASecretKeyRef != nil {
		ca, err := r.objectStore().secretValue(ctx, op.Namespace, tls.CASecretKeyRef.Name, tls.CASecretKeyRef.Key)
		if err != nil {
			return s3Connection{}, false, err
		}
		conn.CAPEM = []byte(ca)
	}
	return conn, true, nil
}

// platformS3Connection reads the platform's backup bucket from the Secret
// cozy-backups-creds is projected from, and its TLS from the scheme of
// BACKUP_STORAGE_ENDPOINT, which is how the default strategy sets
// tls.enabled. It reads the source rather than projecting it: projecting
// writes a Secret, which a terminating namespace refuses.
func (r *BackupReconciler) platformS3Connection(ctx context.Context) (s3Connection, string, error) {
	cfg := r.CredentialsConfig
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: cfg.SourceNamespace, Name: cfg.SourceSecretName}, src); err != nil {
		if apierrors.IsNotFound(err) {
			return s3Connection{}, "", &ProjectionError{Reason: ReasonSourceMissing,
				Message: fmt.Sprintf("source credentials Secret %s/%s not found", cfg.SourceNamespace, cfg.SourceSecretName)}
		}
		return s3Connection{}, "", &ProjectionError{Reason: ReasonAPIError, Message: fmt.Sprintf("read source credentials Secret: %v", err)}
	}
	creds, err := parseSourceSecret(src)
	if err != nil {
		return s3Connection{}, "", err
	}
	if creds.endpoint == "" {
		creds.endpoint = stripScheme(cfg.Endpoint)
	}
	if creds.endpoint == "" {
		return s3Connection{}, "", &ProjectionError{Reason: ReasonSourceMalformed,
			Message: fmt.Sprintf("endpoint is empty in both source Secret %s/%s and BACKUP_STORAGE_ENDPOINT", cfg.SourceNamespace, cfg.SourceSecretName)}
	}
	if creds.region == "" {
		creds.region = cfg.Region
	}
	return s3Connection{
		Endpoint:  creds.endpoint,
		Secure:    strings.HasPrefix(cfg.Endpoint, "https://"),
		Region:    creds.region,
		AccessKey: creds.accessKey,
		SecretKey: creds.secretKey,
	}, creds.bucket, nil
}

// retryMariaDBCleanup holds the Backup after a failed attempt and says so,
// unless its namespace is going away, where nothing it needs can be read
// any longer and holding it would hold the namespace.
func (r *BackupReconciler) retryMariaDBCleanup(ctx context.Context, backup *backupsv1alpha1.Backup, location string, cause error) (ctrl.Result, error) {
	terminating, err := r.namespaceTerminating(ctx, backup.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if terminating {
		return r.releaseMariaDBCleanup(ctx, backup, location, fmt.Sprintf("namespace is terminating and the dump cannot be deleted: %v", cause)), nil
	}
	getLogger(ctx).Info("cannot delete MariaDB dump; retrying", "backup", backup.Name, "location", location, "error", cause)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactCleanupFailed",
			"cannot delete the dump under %s: %v; retrying. Annotate the Backup %s=true to release it and leave the dump",
			location, cause, mariadbSkipArtifactCleanupAnnotation)
	}
	return ctrl.Result{RequeueAfter: mariadbCleanupRetryInterval}, nil
}

// releaseMariaDBCleanup lets the Backup go without deleting anything further
// and records a Warning naming what was left, so the give-up is visible.
func (r *BackupReconciler) releaseMariaDBCleanup(ctx context.Context, backup *backupsv1alpha1.Backup, location, reason string) ctrl.Result {
	getLogger(ctx).Info("releasing Backup without deleting its dump", "backup", backup.Name, "location", location, "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactNotDeleted", "left %s behind: %s", location, reason)
	}
	return ctrl.Result{}
}
