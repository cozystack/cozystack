// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const altinityOrphanCleanupRetryInterval = 30 * time.Second

// altinityOrphanCleanupTimeout bounds the object-store round trips of one
// attempt. The Backup controller has a single worker, so an attempt stalls
// every other Backup for this long; what it deleted stays deleted, and the
// next attempt goes on from there. A variable so tests can shorten it.
var altinityOrphanCleanupTimeout = 30 * time.Second

// altinitySystemArchivePrefix is the folder the sidecar of a system-bucket
// application keeps one archive in: the S3_PATH the ClickHouse chart renders,
// <namespace>/<Helm release>, then the archive name. The closing slash keeps
// an archive whose name starts with this one out of it.
func altinitySystemArchivePrefix(namespace, app, archive string) string {
	return fmt.Sprintf("%s/clickhouse-%s/%s/", namespace, app, archive)
}

// cleanupOrphanedAltinityArchive deletes the archive of a Backup whose
// ClickHouse application is gone, and its sidecar with it. clickhouse-backup
// cannot do that from a Pod of its own: delete remote connects to ClickHouse
// first and retries that connection forever. Every archive is a full backup,
// so no other one needs its objects.
//
// A later application of the same name shares the parent folder. Its archives
// carry the UIDs of other BackupJobs, so they are in other folders.
func (r *BackupReconciler) cleanupOrphanedAltinityArchive(ctx context.Context, backup *backupsv1alpha1.Backup, archive string) (ctrl.Result, error) {
	const gone = "the ClickHouse application is gone"
	if backup.Spec.ApplicationRef.Name == "" {
		return r.releaseAltinityCleanup(ctx, backup, archive, gone+" and the Backup does not name it"), nil
	}
	if !r.CredentialsConfig.IsEnabled() {
		return r.releaseAltinityCleanup(ctx, backup, archive, gone+" and the platform has no backup credentials configured"), nil
	}
	conn, bucket, err := r.altinityPlatformConnection(ctx, backup.Namespace)
	if err != nil {
		var projErr *ProjectionError
		if errors.As(err, &projErr) && projErr.Reason != ReasonAPIError {
			return r.releaseAltinityCleanup(ctx, backup, archive, fmt.Sprintf("%s and the platform backup credentials cannot be used: %v", gone, err)), nil
		}
		return ctrl.Result{}, err
	}
	recorded := backup.Spec.DriverMetadata[altinityBucketKey]
	if bucket == "" || (recorded != "" && recorded != bucket) {
		return r.releaseAltinityCleanup(ctx, backup, archive,
			fmt.Sprintf("%s, and the archive was written to bucket %s while the system bucket is now %s", gone, altinityBucketName(recorded), altinityBucketName(bucket))), nil
	}

	prefix := altinitySystemArchivePrefix(backup.Namespace, backup.Spec.ApplicationRef.Name, archive)
	location := fmt.Sprintf("s3://%s/%s", bucket, prefix)
	deleted, err := r.deleteAltinityArchiveObjects(ctx, conn, bucket, prefix)
	switch {
	case err != nil && deleted > 0 && errors.Is(err, context.DeadlineExceeded):
		getLogger(ctx).Info("deleting a large ClickHouse archive in parts", "backup", backup.Name, "location", location, "objects", deleted)
		return ctrl.Result{RequeueAfter: time.Second}, nil
	case err != nil:
		getLogger(ctx).Info("cannot delete the archive of a gone ClickHouse application; retrying", "backup", backup.Name, "location", location, "error", err)
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactCleanupFailed",
				"cannot delete the archive under %s: %v; retrying. Annotate the Backup %s=true to release it and leave the archive",
				location, err, altinitySkipArtifactCleanupAnnotation)
		}
		return ctrl.Result{RequeueAfter: altinityOrphanCleanupRetryInterval}, nil
	case deleted == 0:
		getLogger(ctx).Info("ClickHouse archive already absent", "backup", backup.Name, "location", location, "endpoint", conn.Endpoint)
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactAlreadyAbsent",
				"nothing was found under %s through %s, so the archive was deleted earlier or never reached that storage", location, conn.Endpoint)
		}
		return ctrl.Result{}, nil
	}
	getLogger(ctx).Info("deleted the archive of a gone ClickHouse application", "backup", backup.Name, "location", location, "objects", deleted)
	return ctrl.Result{}, nil
}

// altinityPlatformConnection returns the system bucket and a connection to it
// with the TLS settings buildClickHouseBackupConfig gives the sidecar: always
// https, the namespace's copy of the platform CA when it has one, and no
// verification only where it has none and the platform allows that.
func (r *BackupReconciler) altinityPlatformConnection(ctx context.Context, namespace string) (s3Connection, string, error) {
	conn, bucket, err := r.platformS3Connection(ctx)
	if err != nil {
		return s3Connection{}, "", err
	}
	conn.Secure = true
	if conn.CAPEM, err = clickHouseEndpointCA(ctx, r.Client, r.CredentialsConfig.EndpointCASecretName, namespace); err != nil {
		return s3Connection{}, "", err
	}
	if len(conn.CAPEM) == 0 {
		// A value that is not a boolean leaves verification on, as it does in
		// the sidecar's config.
		insecure, perr := strconv.ParseBool(r.CredentialsConfig.InsecureSkipTLSVerify)
		conn.InsecureSkipVerify = perr == nil && insecure
	}
	return conn, bucket, nil
}

// deleteAltinityArchiveObjects deletes every object under prefix and returns
// how many it deleted, also when it fails partway.
func (r *BackupReconciler) deleteAltinityArchiveObjects(ctx context.Context, conn s3Connection, bucket, prefix string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, altinityOrphanCleanupTimeout)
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
			return i, fmt.Errorf("the listing returned %q, which is outside the archive", obj.Key)
		}
		if err := remover.RemoveObject(ctx, bucket, obj.Key); err != nil {
			return i, fmt.Errorf("delete %s: %w", obj.Key, err)
		}
	}
	return len(objects), nil
}
