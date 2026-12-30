// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// artifactSizeProbeTimeout bounds the object-store round trips a driver
// makes to measure Backup.status.artifact.sizeBytes. The probe runs inside
// the reconcile that creates the Backup, and the BackupJob controller has a
// single worker, so an unreachable endpoint stalls every other BackupJob for
// this long. A variable so tests can shorten it.
var artifactSizeProbeTimeout = 10 * time.Second

type s3ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
}

type s3ObjectLister interface {
	ListObjects(ctx context.Context, bucket, prefix string, recursive bool) ([]s3ObjectInfo, error)
	StatObject(ctx context.Context, bucket, key string) (int64, error)
	// ReadObject returns the contents of key, and an error if there are more
	// than limit bytes.
	ReadObject(ctx context.Context, bucket, key string, limit int64) ([]byte, error)
}

type s3ObjectRemover interface {
	// RemoveObject deletes key. S3 answers 204 for a key that does not
	// exist and minio-go takes 204 as success; a backend answering a
	// missing key with any other status makes it an error.
	RemoveObject(ctx context.Context, bucket, key string) error
}

// s3Connection is what a driver resolves from its rendered strategy to
// read the bucket with the same identity the backup was written with.
type s3Connection struct {
	// Endpoint is host[:port], without a scheme.
	Endpoint     string
	Secure       bool
	Region       string
	AccessKey    string
	SecretKey    string
	SessionToken string
	// CAPEM is an endpoint CA bundle. It is trusted on top of the system
	// roots, or instead of them when CAOnly is set: the probe must trust
	// what the writer of the backup trusted, no more.
	CAPEM  []byte
	CAOnly bool
	// InsecureSkipVerify mirrors an explicit admin opt-in a strategy
	// already applies to its own uploads; it is never a fallback.
	InsecureSkipVerify bool
}

// objectStore reads back what a backup wrote: the Secrets it was written
// with and the bucket itself. It is a value rather than reconciler methods
// so that the restore path, which has a reconciler of its own, can read
// the same objects.
type objectStore struct {
	// reader reads Secrets, which the manager's client fetches uncached,
	// and lists operator Backups, which it serves from the cache.
	reader client.Reader
	// newLister and newRemover override the S3 client; nil means a real
	// minio client.
	newLister  func(conn s3Connection) (s3ObjectLister, error)
	newRemover func(conn s3Connection) (s3ObjectRemover, error)
}

func (s objectStore) lister(conn s3Connection) (s3ObjectLister, error) {
	if s.newLister != nil {
		return s.newLister(conn)
	}
	return newMinioObjectLister(conn)
}

func (s objectStore) remover(conn s3Connection) (s3ObjectRemover, error) {
	if s.newRemover != nil {
		return s.newRemover(conn)
	}
	c, err := newMinioObjectClient(conn)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (s objectStore) secretValue(ctx context.Context, namespace, name, key string) (string, error) {
	secret := &corev1.Secret{}
	if err := s.reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret); err != nil {
		return "", err
	}
	v, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("secret %s/%s has no key %q", namespace, name, key)
	}
	return string(v), nil
}

func (r *BackupJobReconciler) objectStore() objectStore {
	return objectStore{reader: r.Client, newLister: r.newS3ObjectLister}
}

func (r *RestoreJobReconciler) objectStore() objectStore {
	return objectStore{reader: r.Client, newLister: r.newS3ObjectLister}
}

func (r *BackupReconciler) objectStore() objectStore {
	return objectStore{reader: r.Client, newLister: r.newS3ObjectLister, newRemover: r.newS3ObjectRemover}
}

func (r *BackupJobReconciler) s3Lister(conn s3Connection) (s3ObjectLister, error) {
	return r.objectStore().lister(conn)
}

type minioObjectLister struct {
	client *minio.Client
}

func newMinioObjectLister(conn s3Connection) (s3ObjectLister, error) {
	c, err := newMinioObjectClient(conn)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func newMinioObjectClient(conn s3Connection) (*minioObjectLister, error) {
	opts := &minio.Options{
		Creds:  credentials.NewStaticV4(conn.AccessKey, conn.SecretKey, conn.SessionToken),
		Region: conn.Region,
		Secure: conn.Secure,
	}
	if conn.Secure && (len(conn.CAPEM) > 0 || conn.InsecureSkipVerify) {
		// Start from minio's transport to keep its proxy and timeout settings.
		tr, err := minio.DefaultTransport(true)
		if err != nil {
			return nil, err
		}
		if len(conn.CAPEM) > 0 {
			if tr.TLSClientConfig.RootCAs, err = endpointTrustPool(conn, tr.TLSClientConfig.RootCAs); err != nil {
				return nil, err
			}
		} else {
			tr.TLSClientConfig.InsecureSkipVerify = true
		}
		opts.Transport = tr
	}
	// minio.New refuses an endpoint with a path prefix, which it cannot
	// address, and accepts a bare trailing slash.
	client, err := minio.New(conn.Endpoint, opts)
	if err != nil {
		return nil, err
	}
	return &minioObjectLister{client: client}, nil
}

// endpointTrustPool returns the roots to verify the endpoint against: the
// CA bundle on top of system, or the CA bundle alone with CAOnly. A nil
// system means the platform's roots.
func endpointTrustPool(conn s3Connection, system *x509.CertPool) (*x509.CertPool, error) {
	pool := system
	switch {
	case conn.CAOnly:
		pool = x509.NewCertPool()
	case pool == nil:
		var err error
		if pool, err = x509.SystemCertPool(); err != nil {
			pool = x509.NewCertPool()
		}
	}
	if !pool.AppendCertsFromPEM(conn.CAPEM) {
		return nil, errors.New("no PEM certificates in the endpoint CA bundle")
	}
	return pool, nil
}

func (l *minioObjectLister) ListObjects(ctx context.Context, bucket, prefix string, recursive bool) ([]s3ObjectInfo, error) {
	return collectObjects(ctx, l.client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: recursive}))
}

func (l *minioObjectLister) StatObject(ctx context.Context, bucket, key string) (int64, error) {
	info, err := l.client.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return 0, err
	}
	// minio-go reports -1 when the response carries no Content-Length.
	if info.Size < 0 {
		return 0, fmt.Errorf("object %s/%s: the endpoint reported no size", bucket, key)
	}
	return info.Size, nil
}

func (l *minioObjectLister) ReadObject(ctx context.Context, bucket, key string, limit int64) ([]byte, error) {
	obj, err := l.client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = obj.Close() }()
	data, err := io.ReadAll(io.LimitReader(obj, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("object %s/%s is larger than %d bytes", bucket, key, limit)
	}
	return data, nil
}

func (l *minioObjectLister) RemoveObject(ctx context.Context, bucket, key string) error {
	return l.client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{})
}

// collectObjects drains a minio listing. minio-go ends a listing whose
// context is cancelled between pages by closing the channel without an
// error item, so a cancelled context is checked once the channel closes:
// otherwise a timeout would pass a partial listing off as complete.
func collectObjects(ctx context.Context, objects <-chan minio.ObjectInfo) ([]s3ObjectInfo, error) {
	var out []s3ObjectInfo
	for obj := range objects {
		if obj.Err != nil {
			return nil, obj.Err
		}
		out = append(out, s3ObjectInfo{Key: obj.Key, Size: obj.Size, LastModified: obj.LastModified})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// errBackupNotReadBack reports that Create collided with an existing Backup
// that could then not be read. The backup itself succeeded, so callers
// retry the reconcile instead of failing the BackupJob.
var errBackupNotReadBack = errors.New("the Backup already exists but could not be read back")

// failBackupArtifact handles an error from creating the Backup of a
// completed backup: errBackupNotReadBack is retried through the controller's
// backoff, with Ready=False telling why the BackupJob is still Running;
// anything else fails the BackupJob.
func (r *BackupJobReconciler) failBackupArtifact(ctx context.Context, j *backupsv1alpha1.BackupJob, err error) (ctrl.Result, error) {
	if errors.Is(err, errBackupNotReadBack) {
		apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  "BackupNotReadBack",
			Message: err.Error(),
		})
		if uerr := r.Status().Update(ctx, j); uerr != nil {
			getLogger(ctx).Info("cannot record that the Backup could not be read back", "backupjob", j.Name, "error", uerr)
		}
		return ctrl.Result{}, err
	}
	return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to create Backup artifact: %v", err))
}

// existingBackup returns the Backup a previous reconcile already created
// for the job, so a retry skips the size probe whose result it would
// discard. It reads past the cache: a retry typically follows a Create made
// moments earlier, which the cache may not show yet. A failed read is not
// fatal, because the Create that follows handles an existing Backup on its
// own; probe is false then, since the Backup may well exist and a probe
// would only be discarded, while a read that keeps failing would rerun it on
// every retry.
func (r *BackupJobReconciler) existingBackup(ctx context.Context, namespace, name string) (existing *backupsv1alpha1.Backup, probe bool) {
	existing = &backupsv1alpha1.Backup{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, true
		}
		getLogger(ctx).Info("cannot check for an existing Backup; creating it without measuring its size", "backup", name, "error", err)
		return nil, false
	}
	return existing, false
}

func (r *BackupJobReconciler) secretValue(ctx context.Context, namespace, name, key string) (string, error) {
	return r.objectStore().secretValue(ctx, namespace, name, key)
}
