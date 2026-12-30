// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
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

// cnpgOneTimeServerName matches the serverNames only one Cluster ever writes
// under: the default one, which ends with the application's UID, and the one
// a restore gives. A folder under any other name can come back into use when
// an application of the same name is created again.
var cnpgOneTimeServerName = regexp.MustCompile(`-([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|restore-[0-9a-f]{16})$`)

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
// the folder goes only once no other Backup names it, no Cluster archives into
// it and no other base backup is left in it; anything unclear counts as in use. An archive in a bucket other
// than the platform's keeps its own lifecycle, as for MongoDB and ClickHouse.
func (r *BackupReconciler) cleanupCNPGBackup(ctx context.Context, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	logger := getLogger(ctx)
	name := backup.Spec.DriverMetadata[cnpgBackupNameKey]
	if name == "" {
		logger.Debug("no cnpg.io backup name in driverMetadata, nothing to clean up", "backup", backup.Name)
		return ctrl.Result{}, nil
	}
	archive, archiveErr := cnpgArchiveOf(backup)
	if backup.Annotations[cnpgSkipArtifactCleanupAnnotation] == "true" {
		return ctrl.Result{}, r.deleteCNPGBackup(ctx, backup, name)
	}
	if archiveErr != nil {
		return r.releaseCNPGArchive(ctx, backup, name, "the archive", archiveErr.Error())
	}
	conn, onPlatform, err := r.cnpgPlatformConnection(ctx, backup, archive)
	if err != nil {
		return r.retryCNPGArchive(ctx, backup, name, archive.String(), err)
	}
	if !onPlatform {
		return r.releaseCNPGArchive(ctx, backup, name, archive.String(), "it is not in the platform bucket, or the platform credentials cannot be read")
	}

	// Holding the Backup would hold a namespace that is going away. What reads
	// it may be in another namespace, so the data is left then.
	terminating, err := r.namespaceTerminating(ctx, backup.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	var user, busy string
	usage, err := r.readCNPGArchiveUsage(ctx)
	switch {
	case err != nil && !terminating:
		return ctrl.Result{}, err
	case err != nil:
		busy = "something that could not be read (" + err.Error() + ")"
	default:
		busy = usage.reader(archive, backup.Namespace)
		user = usage.user(archive, backup.Namespace, backup)
		// It needs the WAL, but not the base backup of another BackupJob, so
		// one that hangs does not hold the Backup.
		if user == "" {
			user = usage.backupJob(backup.Namespace, backup.Spec.ApplicationRef.Kind, backup.Spec.ApplicationRef.Name)
		}
	}
	if busy != "" && terminating {
		return r.releaseCNPGArchive(ctx, backup, name, archive.String(), "the namespace is terminating while "+busy+" may read it")
	}
	if busy != "" {
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactCleanupWaiting",
				"%s may still need this Backup; its data is deleted after that. Annotate the Backup %s=true to release it now and leave the data",
				busy, cnpgSkipArtifactCleanupAnnotation)
		}
		return ctrl.Result{RequeueAfter: cnpgCleanupRetryInterval}, nil
	}
	if user == "" && !cnpgOneTimeServerName.MatchString(archive.serverName) {
		user = "any later application of the same name"
	}

	id, err := r.cnpgBaseBackupID(ctx, backup, name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if user == "" {
		other, err := r.cnpgOtherBaseBackup(ctx, conn, archive, id)
		if err != nil {
			return r.retryCNPGArchive(ctx, backup, name, archive.String(), err)
		}
		if other != "" {
			user = "base backup " + other + ", which no Backup names,"
		}
	}

	prefix := archive.prefix()
	if user != "" {
		if id == "" {
			return r.releaseCNPGArchive(ctx, backup, name, archive.String(),
				fmt.Sprintf("nothing names its base backup any more, and %s uses the folder", user))
		}
		prefix = barmanBaseBackupPrefix(archive.path, archive.serverName, id)
	}

	location := fmt.Sprintf("s3://%s/%s", archive.bucket, prefix)
	deleted, err := r.deleteCNPGObjects(ctx, conn, archive.bucket, prefix)
	if err != nil {
		if deleted > 0 && errors.Is(err, context.DeadlineExceeded) {
			logger.Info("deleting a large Postgres archive in parts", "backup", backup.Name, "location", location, "objects", deleted)
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return r.retryCNPGArchive(ctx, backup, name, location, err)
	}
	if deleted == 0 && cnpgStorageMoved(archive, conn) {
		return r.releaseCNPGArchive(ctx, backup, name, location,
			fmt.Sprintf("it was written to %s, and the platform bucket at %s does not have it", archive.endpoint, conn.Endpoint))
	}
	logger.Info("deleted the archive of a Postgres Backup", "backup", backup.Name, "location", location, "objects", deleted, "folderUsedBy", user)
	return ctrl.Result{}, r.deleteCNPGBackup(ctx, backup, name)
}

// cnpgBaseBackupID returns the base backup of a Backup, or "" when nothing
// names it. A Backup from before the driver recorded it is looked up by its
// cnpg.io/Backup, which the retention policy or an administrator may have
// deleted.
func (r *BackupReconciler) cnpgBaseBackupID(ctx context.Context, backup *backupsv1alpha1.Backup, name string) (string, error) {
	id := backup.Spec.DriverMetadata[cnpgBackupIDKey]
	if id == "" {
		op := &cnpgtypes.Backup{}
		err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: name}, op)
		if err != nil && !apierrors.IsNotFound(err) && !apimeta.IsNoMatchError(err) {
			return "", err
		}
		id = op.Status.BackupID
	}
	if strings.Contains(id, "/") {
		return "", nil
	}
	return id, nil
}

// cnpgOtherBaseBackup returns a base backup in the folder other than id, or
// "". It needs the WAL as much as this one, and nobody asked to delete it: its
// Backup was deleted with the annotation that keeps the data, was not created
// again yet after the management cluster was rebuilt, or never existed, as for
// a BackupJob that failed.
func (r *BackupReconciler) cnpgOtherBaseBackup(ctx context.Context, conn s3Connection, archive cnpgArchive, id string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cnpgArchiveCleanupTimeout)
	defer cancel()
	lister, err := r.objectStore().lister(conn)
	if err != nil {
		return "", fmt.Errorf("build S3 client: %w", err)
	}
	base := archive.prefix() + "base/"
	entries, err := lister.ListObjects(ctx, archive.bucket, base, false)
	if err != nil {
		return "", fmt.Errorf("list: %w", err)
	}
	for _, e := range entries {
		if other, _, _ := strings.Cut(strings.TrimPrefix(e.Key, base), "/"); other != "" && other != id {
			return other, nil
		}
	}
	return "", nil
}

// cnpgStorageMoved reports whether the platform reaches its bucket at another
// address than the archive was written to.
func cnpgStorageMoved(archive cnpgArchive, conn s3Connection) bool {
	return archive.endpoint != "" && archive.endpoint != conn.Endpoint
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
