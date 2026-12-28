// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const (
	orphanArchive = "ch-test-20261227100000-0f3c9a1e5b7d"
	orphanFolder  = "tenant-test/clickhouse-ch-test/"
)

// fakeS3Tree lists by prefix as S3 does and forgets what is removed.
type fakeS3Tree struct {
	bucket     string
	keys       []string
	stray      string
	listErr    error
	removeErr  error
	blockAfter int

	conns   []s3Connection
	removed []string
}

// ReadObject is not used by this driver; other drivers read objects through
// the same interface.
func (f *fakeS3Tree) ReadObject(context.Context, string, string, int64) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeS3Tree) ListObjects(_ context.Context, bucket, prefix string, _ bool) ([]s3ObjectInfo, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []s3ObjectInfo
	if bucket == f.bucket {
		for _, k := range f.keys {
			if strings.HasPrefix(k, prefix) {
				out = append(out, s3ObjectInfo{Key: k})
			}
		}
	}
	if f.stray != "" {
		out = append(out, s3ObjectInfo{Key: f.stray})
	}
	return out, nil
}

func (f *fakeS3Tree) StatObject(context.Context, string, string) (int64, error) {
	return 0, errors.New("not implemented")
}

func (f *fakeS3Tree) RemoveObject(ctx context.Context, _, key string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	if f.blockAfter > 0 && len(f.removed) == f.blockAfter {
		<-ctx.Done()
		return ctx.Err()
	}
	f.removed = append(f.removed, key)
	f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == key })
	return nil
}

func orphanSourceSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "platform", Name: "source"},
		Data: map[string][]byte{
			"accessKey": []byte("ak"), "secretKey": []byte("sk"),
			"endpoint": []byte("s3.example.org"), "bucketName": []byte("system"),
		},
	}
}

func orphanBackup() *backupsv1alpha1.Backup {
	b := altinityCleanupBackup("ch-bk")
	b.Spec.DriverMetadata[altinityArchiveMetaKey] = orphanArchive
	b.Spec.DriverMetadata[altinityBucketKey] = "system"
	return b
}

// orphanObjects is what is left when the ClickHouse application was deleted
// before its Backup: no application and no API Secret.
func orphanObjects(b *backupsv1alpha1.Backup, extra ...client.Object) []client.Object {
	objs := dropObject(altinityCleanupFixtures(b), &unstructured.Unstructured{})
	objs = dropObject(objs, &corev1.Secret{})
	return append(append(objs, orphanSourceSecret()), extra...)
}

func orphanReconciler(tree *fakeS3Tree, funcs interceptor.Funcs, objs ...client.Object) (*BackupReconciler, client.Client, *record.FakeRecorder) {
	c, s := newAltinityCleanupClientWith(funcs, objs...)
	rec := record.NewFakeRecorder(10)
	return &BackupReconciler{
		Client: c, Scheme: s, Recorder: rec,
		CredentialsConfig: BackupCredentialsConfig{
			SourceNamespace: "platform", SourceSecretName: "source", TargetSecretName: "cozy-backups-creds",
		},
		newS3ObjectLister: func(conn s3Connection) (s3ObjectLister, error) {
			tree.conns = append(tree.conns, conn)
			return tree, nil
		},
		newS3ObjectRemover: func(s3Connection) (s3ObjectRemover, error) { return tree, nil },
	}, c, rec
}

func released(res ctrl.Result) bool { return res.IsZero() }

func orphanEvent(rec *record.FakeRecorder) string {
	select {
	case ev := <-rec.Events:
		return ev
	default:
		return ""
	}
}

// The archive of a deleted application goes with its Backup, and nothing next
// to it does: not a longer name it is a prefix of, not the archive of a later
// application of the same name, not another application or namespace.
func TestCleanupAltinityBackup_ApplicationGoneDeletesOnlyItsArchive(t *testing.T) {
	own := []string{
		orphanFolder + orphanArchive + "/metadata.json",
		orphanFolder + orphanArchive + "/shadow/db/t/default_all_1_1_0.tar",
	}
	others := []string{
		orphanFolder + orphanArchive + "-2/metadata.json",
		orphanFolder + "ch-test-20261228100000-aaaaaaaaaaaa/metadata.json",
		"tenant-test/clickhouse-ch-test2/" + orphanArchive + "/metadata.json",
		"tenant-other/clickhouse-ch-test/" + orphanArchive + "/metadata.json",
		orphanArchive + "/metadata.json",
	}
	tree := &fakeS3Tree{bucket: "system", keys: append(slices.Clone(own), others...)}
	backup := orphanBackup()
	r, c, rec := orphanReconciler(tree, interceptor.Funcs{}, orphanObjects(backup)...)

	res, err := r.cleanupOnDelete(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if !released(res) {
		t.Errorf("expected the Backup released, got %+v", res)
	}
	if !slices.Equal(tree.removed, own) {
		t.Errorf("removed %q, want %q", tree.removed, own)
	}
	if !slices.Equal(tree.keys, others) {
		t.Errorf("left %q, want %q", tree.keys, others)
	}
	if jobs := listJobs(t, c); len(jobs) != 0 {
		t.Errorf("expected no cleanup Job without a sidecar to call, got %d", len(jobs))
	}
	if ev := orphanEvent(rec); ev != "" {
		t.Errorf("unexpected event %q", ev)
	}
	if len(tree.conns) == 0 || tree.conns[0].AccessKey != "ak" || !tree.conns[0].Secure {
		t.Errorf("expected the platform credentials over https, got %d connections", len(tree.conns))
	}
}

// Neither the strategy nor the projected credentials are needed, and a Backup
// that predates recorded buckets is deleted from the current one.
func TestCleanupAltinityBackup_ApplicationGoneNeedsNoStrategyOrRecordedBucket(t *testing.T) {
	tree := &fakeS3Tree{bucket: "system", keys: []string{orphanFolder + orphanArchive + "/metadata.json"}}
	backup := orphanBackup()
	delete(backup.Spec.DriverMetadata, altinityBucketKey)
	r, _, _ := orphanReconciler(tree, interceptor.Funcs{}, dropObject(orphanObjects(backup), &strategyv1alpha1.Altinity{})...)
	res, err := r.cleanupOnDelete(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if !released(res) || len(tree.keys) != 0 {
		t.Errorf("expected the archive deleted and the Backup released, got %+v, left %q", res, tree.keys)
	}
}

// While an application of that name exists, its sidecar deletes the archive,
// so that a delete never runs beside the sidecar's own operations.
func TestCleanupAltinityBackup_LiveApplicationStillUsesItsSidecar(t *testing.T) {
	tree := &fakeS3Tree{bucket: "system", keys: []string{orphanFolder + orphanArchive + "/metadata.json"}}
	backup := orphanBackup()
	delete(backup.Spec.DriverMetadata, altinityBucketKey)
	r, c, _ := orphanReconciler(tree, interceptor.Funcs{}, append(altinityCleanupFixtures(backup), orphanSourceSecret())...)
	res, err := r.cleanupOnDelete(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if released(res) || len(listJobs(t, c)) != 1 || len(tree.removed) != 0 {
		t.Errorf("expected one cleanup Job and no direct delete, got %+v, removed %q", res, tree.removed)
	}
}

// An application still being deleted may have lost its API Secret already.
// Releasing the Backup over that would leave the archive for good, so it
// waits until the application is gone.
func TestCleanupAltinityBackup_WaitsForAnApplicationBeingDeleted(t *testing.T) {
	tree := &fakeS3Tree{bucket: "system", keys: []string{orphanFolder + orphanArchive + "/metadata.json"}}
	backup := orphanBackup()
	app := withUseSystemBucket(newAltinityClickHouseApp("ch-test", "tenant-test"), true)
	app.SetFinalizers([]string{"example.org/hooks"})
	r, c, rec := orphanReconciler(tree, interceptor.Funcs{}, orphanObjects(backup, app)...)
	ctx := context.Background()
	if err := c.Delete(ctx, app); err != nil {
		t.Fatalf("delete application: %v", err)
	}
	res, err := r.cleanupOnDelete(ctx, backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if released(res) || len(tree.removed) != 0 || len(listJobs(t, c)) != 0 {
		t.Errorf("expected the Backup held and nothing started, got %+v, removed %q", res, tree.removed)
	}
	if ev := orphanEvent(rec); !strings.Contains(ev, "ArtifactCleanupWaiting") || !strings.Contains(ev, altinitySkipArtifactCleanupAnnotation) {
		t.Errorf("event %q must say what it waits for and the way out", ev)
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(app), app); err != nil {
		t.Fatalf("get application: %v", err)
	}
	app.SetFinalizers(nil)
	if err := c.Update(ctx, app); err != nil {
		t.Fatalf("finish the deletion: %v", err)
	}
	if res, err = r.cleanupOnDelete(ctx, backup); err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if !released(res) || len(tree.keys) != 0 {
		t.Errorf("expected the archive deleted once the application is gone, got %+v, left %q", res, tree.keys)
	}
}

func TestCleanupAltinityBackup_ApplicationGoneReleasesWhatItCannotDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(b *backupsv1alpha1.Backup, r *BackupReconciler)
		drop   client.Object
		want   string
	}{
		"system bucket changed": {want: "bucket earlier", mutate: func(b *backupsv1alpha1.Backup, _ *BackupReconciler) {
			b.Spec.DriverMetadata[altinityBucketKey] = "earlier"
		}},
		"own bucket": {mutate: func(b *backupsv1alpha1.Backup, _ *BackupReconciler) {
			b.Spec.DriverMetadata[altinityUseSystemBucketKey] = "false"
		}},
		"named before per-run names": {want: "without its BackupJob's UID", mutate: func(b *backupsv1alpha1.Backup, _ *BackupReconciler) {
			b.Spec.DriverMetadata[altinityArchiveMetaKey] = "clickhouse-ch-test-20260304T050607Z"
		}},
		"no platform credentials configured": {want: "no backup credentials", mutate: func(_ *backupsv1alpha1.Backup, r *BackupReconciler) {
			r.CredentialsConfig = BackupCredentialsConfig{}
		}},
		"platform credentials gone": {want: "cannot be used", drop: &corev1.Secret{}},
		"namespace terminating":     {want: "terminating", drop: &corev1.Namespace{}},
	} {
		t.Run(name, func(t *testing.T) {
			tree := &fakeS3Tree{bucket: "system", keys: []string{orphanFolder + orphanArchive + "/metadata.json"}}
			backup := orphanBackup()
			objs := orphanObjects(backup)
			if tc.drop != nil {
				objs = dropObject(objs, tc.drop)
			}
			r, _, rec := orphanReconciler(tree, interceptor.Funcs{}, objs...)
			if tc.mutate != nil {
				tc.mutate(backup, r)
			}
			res, err := r.cleanupOnDelete(context.Background(), backup)
			if err != nil {
				t.Fatalf("cleanupOnDelete: %v", err)
			}
			if !released(res) || len(tree.removed) != 0 {
				t.Errorf("expected release without a delete, got %+v, removed %q", res, tree.removed)
			}
			ev := orphanEvent(rec)
			if (ev != "") != (tc.want != "") || !strings.Contains(ev, tc.want) {
				t.Errorf("event %q, want one with %q", ev, tc.want)
			}
			if ev != "" && !strings.Contains(ev, "ArtifactNotDeleted") {
				t.Errorf("event %q must say the archive was left", ev)
			}
		})
	}
}

// A failed delete keeps the Backup, says how to release it, and is retried.
func TestCleanupAltinityBackup_ApplicationGoneRetriesAFailedDelete(t *testing.T) {
	for name, tree := range map[string]*fakeS3Tree{
		"listing fails": {listErr: errors.New("boom")},
		"delete fails":  {removeErr: errors.New("boom")},
		"listing returns a key outside the archive": {stray: orphanFolder + "another/metadata.json"},
	} {
		t.Run(name, func(t *testing.T) {
			tree.bucket = "system"
			if tree.stray == "" {
				tree.keys = []string{orphanFolder + orphanArchive + "/metadata.json"}
			}
			backup := orphanBackup()
			r, _, rec := orphanReconciler(tree, interceptor.Funcs{}, orphanObjects(backup)...)
			res, err := r.cleanupOnDelete(context.Background(), backup)
			if err != nil {
				t.Fatalf("cleanupOnDelete: %v", err)
			}
			if released(res) || len(tree.removed) != 0 {
				t.Errorf("expected the Backup held, got %+v, removed %q", res, tree.removed)
			}
			if ev := orphanEvent(rec); !strings.Contains(ev, "ArtifactCleanupFailed") || !strings.Contains(ev, altinitySkipArtifactCleanupAnnotation) {
				t.Errorf("event %q must report the failure and the way out", ev)
			}
		})
	}
}

// An apiserver error says nothing about the credentials, so it must not
// release the Backup.
func TestCleanupAltinityBackup_ApplicationGoneRetriesAnUnreadableSecret(t *testing.T) {
	tree := &fakeS3Tree{bucket: "system"}
	backup := orphanBackup()
	r, _, _ := orphanReconciler(tree, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == "source" {
				return errors.New("apiserver is away")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}, orphanObjects(backup)...)
	if _, err := r.cleanupOnDelete(context.Background(), backup); err == nil {
		t.Error("expected an error, so that the reconcile is retried")
	}
}

// An archive too large for one attempt is deleted over several.
func TestCleanupAltinityBackup_ApplicationGoneDeletesALargeArchiveInParts(t *testing.T) {
	defer func(d time.Duration) { altinityOrphanCleanupTimeout = d }(altinityOrphanCleanupTimeout)
	altinityOrphanCleanupTimeout = 50 * time.Millisecond
	prefix := orphanFolder + orphanArchive + "/"
	tree := &fakeS3Tree{bucket: "system", keys: []string{prefix + "a", prefix + "b", prefix + "c"}, blockAfter: 2}
	backup := orphanBackup()
	r, _, rec := orphanReconciler(tree, interceptor.Funcs{}, orphanObjects(backup)...)
	res, err := r.cleanupOnDelete(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if released(res) || len(tree.removed) != 2 {
		t.Fatalf("expected the Backup held after a partial delete, got %+v, removed %q", res, tree.removed)
	}
	if ev := orphanEvent(rec); ev != "" {
		t.Errorf("progress is not a failure, got event %q", ev)
	}
	tree.blockAfter = 0
	res, err = r.cleanupOnDelete(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if !released(res) || len(tree.keys) != 0 {
		t.Errorf("expected the rest deleted, got %+v, left %q", res, tree.keys)
	}
}

func TestCleanupAltinityBackup_ApplicationGoneArchiveAlreadyAbsent(t *testing.T) {
	backup := orphanBackup()
	r, _, rec := orphanReconciler(&fakeS3Tree{bucket: "system"}, interceptor.Funcs{}, orphanObjects(backup)...)
	res, err := r.cleanupOnDelete(context.Background(), backup)
	if err != nil {
		t.Fatalf("cleanupOnDelete: %v", err)
	}
	if ev := orphanEvent(rec); !released(res) || !strings.Contains(ev, "ArtifactAlreadyAbsent") {
		t.Errorf("expected release with ArtifactAlreadyAbsent, got %+v, event %q", res, ev)
	}
}

// The endpoint is verified as the sidecar verified it: with the namespace's
// platform CA, and unverified only where there is none and that is allowed.
func TestAltinityPlatformConnection_TLS(t *testing.T) {
	ca := unrelatedCAPEM(t)
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-test", Name: "platform-ca"},
		Data:       map[string][]byte{"ca.crt": ca},
	}
	for name, tc := range map[string]struct {
		extra        []client.Object
		insecure     string
		wantCA       bool
		wantInsecure bool
	}{
		"platform CA wins over skip-verify": {extra: []client.Object{caSecret}, insecure: "true", wantCA: true},
		"skip-verify without a CA":          {insecure: "true", wantInsecure: true},
		"unparsable skip-verify verifies":   {insecure: "maybe"},
		"public endpoint":                   {},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := orphanReconciler(&fakeS3Tree{}, interceptor.Funcs{}, orphanObjects(orphanBackup(), tc.extra...)...)
			r.CredentialsConfig.EndpointCASecretName = "platform-ca"
			r.CredentialsConfig.InsecureSkipTLSVerify = tc.insecure
			conn, bucket, err := r.altinityPlatformConnection(context.Background(), "tenant-test")
			if err != nil {
				t.Fatalf("altinityPlatformConnection: %v", err)
			}
			if bucket != "system" || !conn.Secure || bytes.Equal(conn.CAPEM, ca) != tc.wantCA || conn.InsecureSkipVerify != tc.wantInsecure {
				t.Errorf("bucket %q, secure %v, CA %v, insecure %v", bucket, conn.Secure, len(conn.CAPEM) > 0, conn.InsecureSkipVerify)
			}
		})
	}
}
