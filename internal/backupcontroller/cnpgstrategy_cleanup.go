// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

const (
	// cnpgSkipArtifactCleanupAnnotation releases a Backup without touching
	// its archive, as for the other drivers.
	cnpgSkipArtifactCleanupAnnotation = "backups.cozystack.io/skip-artifact-cleanup"

	cnpgCleanupRetryInterval = 30 * time.Second
)

// cnpgArchiveCleanupTimeout bounds one cleanup attempt. The Backup
// controller has a single worker, so an attempt stalls every other Backup
// for this long; objects deleted before it ran out stay deleted, and the
// next attempt goes on from there. A variable so tests can shorten it.
var cnpgArchiveCleanupTimeout = 30 * time.Second

// cnpgArchive is the folder one Barman server writes to.
type cnpgArchive struct {
	endpoint   string
	bucket     string
	path       string
	serverName string
}

func (a cnpgArchive) prefix() string {
	if a.path == "" {
		return a.serverName + "/"
	}
	return a.path + "/" + a.serverName + "/"
}

func (a cnpgArchive) String() string {
	return fmt.Sprintf("s3://%s/%s", a.bucket, a.prefix())
}

// cnpgArchiveOf returns the folder a Backup recorded, or an error when the
// record does not name exactly one.
func cnpgArchiveOf(backup *backupsv1alpha1.Backup) (cnpgArchive, error) {
	md := backup.Spec.DriverMetadata
	bucket, path, err := parseBarmanS3DestinationPath(md[cnpgDestinationPathKey])
	if err != nil {
		return cnpgArchive{}, err
	}
	name := md[cnpgServerNameKey]
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return cnpgArchive{}, fmt.Errorf("driverMetadata %s=%q is not a server name", cnpgServerNameKey, name)
	}
	return cnpgArchive{
		endpoint:   stripScheme(strings.TrimSuffix(md[cnpgEndpointURLKey], "/")),
		bucket:     bucket,
		path:       path,
		serverName: name,
	}, nil
}

// cleanupCNPGBackup deletes what a Backup left in the platform bucket, then
// the postgresql.cnpg.io/Backup behind it.
//
// The base backup belongs to this Backup alone and always goes. The WAL
// next to it is one stream shared by every backup of the same serverName, so
// the folder goes only once no other Backup names it and no Cluster archives
// into it; anything unclear counts as in use. An archive in a bucket other
// than the platform's keeps its own lifecycle, as for MongoDB and ClickHouse.
func (r *BackupReconciler) cleanupCNPGBackup(ctx context.Context, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	logger := getLogger(ctx)
	name := backup.Spec.DriverMetadata[cnpgBackupNameKey]
	if name == "" {
		logger.Debug("no cnpg.io backup name in driverMetadata, nothing to clean up", "backup", backup.Name)
		return ctrl.Result{}, nil
	}
	if backup.Annotations[cnpgSkipArtifactCleanupAnnotation] == "true" {
		return ctrl.Result{}, r.deleteCNPGBackup(ctx, backup, name)
	}

	archive, err := cnpgArchiveOf(backup)
	if err != nil {
		return r.releaseCNPGArchive(ctx, backup, name, "the archive", err.Error())
	}
	conn, onPlatform, err := r.cnpgPlatformConnection(ctx, backup, archive)
	if err != nil {
		return r.retryCNPGArchive(ctx, backup, name, archive.String(), err)
	}
	if !onPlatform {
		return r.releaseCNPGArchive(ctx, backup, name, archive.String(), "it is not in the platform bucket, or the platform credentials cannot be read")
	}

	busy, err := r.cnpgArchiveReader(ctx, backup)
	if err != nil {
		return ctrl.Result{}, err
	}
	terminating := false
	if busy != "" {
		if terminating, err = r.namespaceTerminating(ctx, backup.Namespace); err != nil {
			return ctrl.Result{}, err
		}
	}
	// In a namespace that is going away nothing is left to restore, and
	// holding the Backup would hold the namespace.
	if busy != "" && !terminating {
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactCleanupWaiting",
				"%s may still need this Backup; its data is deleted after that. Annotate the Backup %s=true to release it now and leave the data",
				busy, cnpgSkipArtifactCleanupAnnotation)
		}
		return ctrl.Result{RequeueAfter: cnpgCleanupRetryInterval}, nil
	}

	user, err := r.cnpgArchiveUser(ctx, backup, archive)
	if err != nil {
		return ctrl.Result{}, err
	}
	if user == "" && terminating {
		user = busy
	}
	if user == "" && !cnpgOneTimeServerName.MatchString(archive.serverName) {
		user = "any later application of the same name"
	}
	prefix := archive.prefix()
	if user != "" {
		// The folder is removed once the Cluster is gone (CNPGArchiveSweeper).
		if err := r.createCNPGArchiveRecord(ctx, archive, backup.Namespace, cnpgClusterNameForApp(backup.Spec.ApplicationRef.Name),
			func() (string, error) { return string(conn.CAPEM), nil }); err != nil {
			return ctrl.Result{}, err
		}
		op := &cnpgtypes.Backup{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: name}, op); err != nil && !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
			return ctrl.Result{}, err
		}
		id := op.Status.BackupID
		if id == "" || strings.Contains(id, "/") {
			return r.releaseCNPGArchive(ctx, backup, name, archive.String(),
				fmt.Sprintf("cnpg.io/Backup %s names no base backup, and %s uses the folder", name, user))
		}
		prefix = barmanBaseBackupPrefix(archive.path, archive.serverName, id)
	}

	deleted, err := r.deleteCNPGObjects(ctx, conn, archive.bucket, prefix)
	if err != nil {
		return r.retryCNPGArchive(ctx, backup, name, fmt.Sprintf("s3://%s/%s", archive.bucket, prefix), err)
	}
	logger.Info("deleted the archive of a Postgres Backup", "backup", backup.Name,
		"location", fmt.Sprintf("s3://%s/%s", archive.bucket, prefix), "objects", deleted, "folderUsedBy", user)
	return ctrl.Result{}, r.deleteCNPGBackup(ctx, backup, name)
}

// cnpgPlatformConnection returns the platform's connection to its bucket,
// and false when the archive is not in it. Only a failed read is an error.
func (r *BackupReconciler) cnpgPlatformConnection(ctx context.Context, backup *backupsv1alpha1.Backup, archive cnpgArchive) (s3Connection, bool, error) {
	md := backup.Spec.DriverMetadata
	if !r.CredentialsConfig.IsEnabled() || md[cnpgS3SecretRefKey] != r.CredentialsConfig.TargetSecretName {
		return s3Connection{}, false, nil
	}
	conn, bucket, err := r.platformS3Connection(ctx)
	var projErr *ProjectionError
	if err != nil {
		if errors.As(err, &projErr) && projErr.Reason == ReasonAPIError {
			return s3Connection{}, false, err
		}
		getLogger(ctx).Info("cannot read the platform backup credentials", "backup", backup.Name, "error", err)
		return s3Connection{}, false, nil
	}
	if bucket != archive.bucket {
		return s3Connection{}, false, nil
	}
	access := cnpgArchiveAccess{}
	if raw := md[cnpgArchiveAccessKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &access); err != nil {
			return s3Connection{}, false, fmt.Errorf("read driverMetadata[%s]: %w", cnpgArchiveAccessKey, err)
		}
	}
	if ca := access.EndpointCA; conn.Secure && ca != nil && ca.SecretRef.Name != "" {
		key := ca.Key
		if key == "" {
			key = defaultEndpointCAKey
		}
		pem, err := r.objectStore().secretValue(ctx, backup.Namespace, ca.SecretRef.Name, key)
		if err != nil {
			return s3Connection{}, false, err
		}
		conn.CAPEM, conn.CAOnly = []byte(pem), true
	}
	return conn, true, nil
}

// cnpgArchiveReader names what may still read this Backup or write next to
// it, or "" when nothing does: a RestoreJob that has not finished, the
// Cluster of one that failed while its recovery goes on, and a BackupJob of
// the same application, which attaches the archiver before it leaves a
// Backup to be found by.
func (r *BackupReconciler) cnpgArchiveReader(ctx context.Context, backup *backupsv1alpha1.Backup) (string, error) {
	restores := &backupsv1alpha1.RestoreJobList{}
	if err := r.apiReader().List(ctx, restores, client.InNamespace(backup.Namespace)); err != nil {
		return "", fmt.Errorf("list RestoreJobs: %w", err)
	}
	for i := range restores.Items {
		rj := &restores.Items[i]
		if rj.Spec.BackupRef.Name != backup.Name {
			continue
		}
		switch rj.Status.Phase {
		case backupsv1alpha1.RestoreJobPhaseSucceeded:
			continue
		case backupsv1alpha1.RestoreJobPhaseFailed:
		default:
			return "RestoreJob " + rj.Name, nil
		}
		app := backup.Spec.ApplicationRef.Name
		if rj.Spec.TargetApplicationRef != nil && rj.Spec.TargetApplicationRef.Name != "" {
			app = rj.Spec.TargetApplicationRef.Name
		}
		cluster := &cnpgtypes.Cluster{}
		key := types.NamespacedName{Namespace: backup.Namespace, Name: cnpgClusterNameForApp(app)}
		if err := r.apiReader().Get(ctx, key, cluster); err != nil {
			if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
				continue
			}
			return "", fmt.Errorf("get cnpg.io/Cluster %s: %w", key, err)
		}
		if cluster.Status.Phase != cnpgClusterHealthyPhase {
			return "cnpg.io/Cluster " + cluster.Name + ", which RestoreJob " + rj.Name + " left unfinished,", nil
		}
	}

	if app, err := r.postgresRestoringFrom(ctx, backup.Spec.DriverMetadata[cnpgServerNameKey]); err != nil || app != "" {
		return app, err
	}

	jobs := &backupsv1alpha1.BackupJobList{}
	if err := r.apiReader().List(ctx, jobs, client.InNamespace(backup.Namespace)); err != nil {
		return "", fmt.Errorf("list BackupJobs: %w", err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if job.Spec.ApplicationRef.Name != backup.Spec.ApplicationRef.Name || job.Spec.ApplicationRef.Kind != backup.Spec.ApplicationRef.Kind {
			continue
		}
		if job.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded && job.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			return "BackupJob " + job.Name, nil
		}
	}
	return "", nil
}

// postgresRestoringFrom names a Postgres whose recovery from serverName has
// not finished, or "" when there is none. It is read from the application, so
// it holds while the old Cluster is deleted and the new one is not there yet,
// however long that takes, and after the RestoreJob failed or was deleted.
// The driver clears bootstrap.enabled once the restore is done; a bootstrap
// set by hand stays on, so a healthy Cluster counts as done too.
func (r *BackupReconciler) postgresRestoringFrom(ctx context.Context, serverName string) (string, error) {
	apps := &postgresapp.PostgresList{}
	if err := r.apiReader().List(ctx, apps); err != nil {
		return "", fmt.Errorf("list Postgres applications: %w", err)
	}
	for i := range apps.Items {
		app := &apps.Items[i]
		b := app.Spec.Bootstrap
		if !b.Enabled || (b.ServerName != serverName && b.OldName != serverName) {
			continue
		}
		cluster := &cnpgtypes.Cluster{}
		key := types.NamespacedName{Namespace: app.Namespace, Name: cnpgClusterNameForApp(app.Name)}
		if err := r.apiReader().Get(ctx, key, cluster); err != nil && !apierrors.IsNotFound(err) {
			return "", fmt.Errorf("get cnpg.io/Cluster %s: %w", key, err)
		}
		if cluster.Status.Phase != cnpgClusterHealthyPhase {
			return fmt.Sprintf("Postgres %s/%s, which is being restored,", app.Namespace, app.Name), nil
		}
	}
	return "", nil
}

// cnpgArchiveUser names another Backup in the archive's folder or a Cluster
// that archives into it, or "" when there is neither. Clusters are matched by
// serverName alone, in every namespace: where a Cluster writes to is in its
// ObjectStore, and leaving a folder is cheaper than deleting a live one.
func (r *BackupReconciler) cnpgArchiveUser(ctx context.Context, backup *backupsv1alpha1.Backup, archive cnpgArchive) (string, error) {
	backups := &backupsv1alpha1.BackupList{}
	if err := r.apiReader().List(ctx, backups); err != nil {
		return "", fmt.Errorf("list Backups: %w", err)
	}
	for i := range backups.Items {
		other := &backups.Items[i]
		if other.Namespace == backup.Namespace && other.Name == backup.Name {
			continue
		}
		md := other.Spec.DriverMetadata
		if md[cnpgServerNameKey] != archive.serverName {
			continue
		}
		// The endpoint is left out: the platform may have moved it since.
		if a, err := cnpgArchiveOf(other); err == nil && (a.bucket != archive.bucket || a.path != archive.path) {
			continue
		}
		return fmt.Sprintf("Backup %s/%s", other.Namespace, other.Name), nil
	}

	clusters := &cnpgtypes.ClusterList{}
	if err := r.apiReader().List(ctx, clusters); err != nil {
		if apimeta.IsNoMatchError(err) {
			return "an unknown Cluster, since the CNPG CRDs are missing", nil
		}
		return "", fmt.Errorf("list cnpg.io/Clusters: %w", err)
	}
	for i := range clusters.Items {
		if cnpgClusterArchivesAs(&clusters.Items[i], archive.serverName) {
			return fmt.Sprintf("cnpg.io/Cluster %s/%s", clusters.Items[i].Namespace, clusters.Items[i].Name), nil
		}
	}
	return r.postgresRestoringFrom(ctx, archive.serverName)
}

func cnpgClusterArchivesAs(cluster *cnpgtypes.Cluster, serverName string) bool {
	if cluster.Annotations[cnpgRestoredServerNameAnnotation] == serverName {
		return true
	}
	named := func(s string) bool {
		if s == "" {
			s = cluster.Name
		}
		return s == serverName
	}
	for _, p := range cluster.Spec.Plugins {
		if p.Name == cnpgtypes.PluginName && named(p.Parameters[barmanServerNameParam]) {
			return true
		}
	}
	b := cluster.Spec.Backup
	return b != nil && b.BarmanObjectStore != nil && named(b.BarmanObjectStore.ServerName)
}

func (r *BackupReconciler) deleteCNPGObjects(ctx context.Context, conn s3Connection, bucket, prefix string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, cnpgArchiveCleanupTimeout)
	defer cancel()
	store := r.objectStore()
	lister, err := store.lister(conn)
	if err != nil {
		return 0, fmt.Errorf("build S3 client: %w", err)
	}
	remover, err := store.remover(conn)
	if err != nil {
		return 0, fmt.Errorf("build S3 client: %w", err)
	}
	objects, err := lister.ListObjects(ctx, bucket, prefix, true)
	if err != nil {
		return 0, fmt.Errorf("list: %w", err)
	}
	for i, obj := range objects {
		if !strings.HasPrefix(obj.Key, prefix) {
			return i, fmt.Errorf("the listing returned %q, which is outside the folder", obj.Key)
		}
		if err := remover.RemoveObject(ctx, bucket, obj.Key); err != nil {
			return i, fmt.Errorf("delete %s: %w", obj.Key, err)
		}
	}
	return len(objects), nil
}

func (r *BackupReconciler) deleteCNPGBackup(ctx context.Context, backup *backupsv1alpha1.Backup, name string) error {
	op := &cnpgtypes.Backup{}
	op.Namespace, op.Name = backup.Namespace, name
	if err := r.Delete(ctx, op); err != nil && !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
		return fmt.Errorf("failed to delete cnpg.io/Backup %s/%s: %w", backup.Namespace, name, err)
	}
	getLogger(ctx).Info("deleted cnpg.io/Backup (or already absent)", "name", name, "namespace", backup.Namespace)
	return nil
}

// retryCNPGArchive holds the Backup after a failed attempt and says so,
// unless its namespace is going away: holding it would hold the namespace.
func (r *BackupReconciler) retryCNPGArchive(ctx context.Context, backup *backupsv1alpha1.Backup, name, location string, cause error) (ctrl.Result, error) {
	terminating, err := r.namespaceTerminating(ctx, backup.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if terminating {
		return r.releaseCNPGArchive(ctx, backup, name, location, fmt.Sprintf("the namespace is terminating and the data cannot be deleted: %v", cause))
	}
	getLogger(ctx).Info("cannot delete the archive of a Postgres Backup; retrying", "backup", backup.Name, "location", location, "error", cause)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactCleanupFailed",
			"cannot delete the data under %s: %v; retrying. Annotate the Backup %s=true to release it and leave the data",
			location, cause, cnpgSkipArtifactCleanupAnnotation)
	}
	return ctrl.Result{RequeueAfter: cnpgCleanupRetryInterval}, nil
}

// releaseCNPGArchive deletes the operator Backup, as before archives were
// cleaned up, and records a Warning naming what was left.
func (r *BackupReconciler) releaseCNPGArchive(ctx context.Context, backup *backupsv1alpha1.Backup, name, location, reason string) (ctrl.Result, error) {
	if err := r.deleteCNPGBackup(ctx, backup, name); err != nil {
		return ctrl.Result{}, err
	}
	getLogger(ctx).Info("releasing a Postgres Backup without deleting its archive", "backup", backup.Name, "location", location, "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactNotDeleted", "left %s behind: %s", location, reason)
	}
	return ctrl.Result{}, nil
}
