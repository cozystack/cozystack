// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

type sweepEnv struct {
	t      *testing.T
	c      client.Client
	s      *CNPGArchiveSweeper
	folder *fakeS3Folder
	now    time.Time
}

func newSweepEnv(t *testing.T, objs ...client.Object) *sweepEnv {
	t.Helper()
	objs = append(objs, tenantNamespace(), platformCredsSecret("bkt", "s3.new.example"))
	e := &sweepEnv{t: t, c: newCNPGStrategyTestClient(t, objs...), folder: &fakeS3Folder{keys: pgKeys()}, now: time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)}
	e.s = &CNPGArchiveSweeper{
		now: func() time.Time { return e.now },
		Backups: &BackupReconciler{
			Client: e.c, Scheme: e.c.Scheme(), Recorder: record.NewFakeRecorder(20),
			CredentialsConfig: platformCredsConfig("https://s3.new.example"), ArchiveRecordsNamespace: "cozy-backup-controller",
			newS3ObjectLister:  func(conn s3Connection) (s3ObjectLister, error) { e.folder.conn = conn; return e.folder, nil },
			newS3ObjectRemover: func(s3Connection) (s3ObjectRemover, error) { return e.folder, nil },
		},
	}
	return e
}

func (e *sweepEnv) sweep(after time.Duration) {
	e.t.Helper()
	e.now = e.now.Add(after)
	if err := e.s.sweep(context.Background()); err != nil {
		e.t.Fatalf("sweep: %v", err)
	}
}

func (e *sweepEnv) records() []corev1.ConfigMap {
	e.t.Helper()
	l := &corev1.ConfigMapList{}
	if err := e.c.List(context.Background(), l, client.InNamespace("cozy-backup-controller")); err != nil {
		e.t.Fatal(err)
	}
	return l.Items
}

func (e *sweepEnv) delete(o client.Object) {
	e.t.Helper()
	if err := e.c.Delete(context.Background(), o); err != nil {
		e.t.Fatal(err)
	}
}

func (e *sweepEnv) wantKeys(want []string) {
	e.t.Helper()
	if !slices.Equal(e.folder.keys, want) {
		e.t.Fatalf("objects left:\n%q\nwant:\n%q", e.folder.keys, want)
	}
}

// pgArchiving is a Cluster the driver attached the archiver to, as every
// version of it leaves one, and its ObjectStore.
func pgArchiving(serverName string) (*cnpgtypes.Cluster, *cnpgtypes.ObjectStore) {
	c := pgCluster(cnpgClusterHealthyPhase, serverName, "")
	c.UID = types.UID("cluster-uid")
	controller := true
	s := &cnpgtypes.ObjectStore{ObjectMeta: metav1.ObjectMeta{
		Namespace: c.Namespace, Name: c.Name,
		Annotations:     map[string]string{cnpgDestinationWrittenByAnnotation: "bj"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: cnpgtypes.GroupVersion.String(), Kind: "Cluster", Name: c.Name, UID: c.UID, Controller: &controller}},
	}}
	s.Spec.Configuration = cnpgtypes.BarmanObjectStoreConfiguration{
		DestinationPath: "s3://bkt/tenant/app/",
		EndpointCA:      &cnpgtypes.SecretKeySelector{Name: "ca", Key: "ca.crt"},
		S3Credentials:   &cnpgtypes.S3Credentials{AccessKeyID: &cnpgtypes.SecretKeySelector{Name: "creds", Key: "k"}},
	}
	return c, s
}

func pgCA() *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "ca"}, Data: map[string][]byte{"ca.crt": []byte("PEM")}}
}

func TestCNPGArchiveSweeper_FolderGoesAfterTheCluster(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	ca := pgCA()
	e := newSweepEnv(t, cluster, store, ca)

	e.sweep(0)
	if n := len(e.records()); n != 1 {
		t.Fatalf("%d records for an archiving Cluster, want 1", n)
	}
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())

	// The whole project goes, the CA Secret with it.
	e.delete(cluster)
	e.delete(store)
	e.delete(ca)
	e.sweep(0)
	e.sweep(cnpgArchiveUnusedGrace - time.Second)
	e.wantKeys(pgKeys())
	e.sweep(time.Second)
	e.wantKeys([]string{pgNeighbour})
	if n := len(e.records()); n != 0 {
		t.Fatalf("%d records left after the folder is gone", n)
	}
	if string(e.folder.conn.CAPEM) != "PEM" {
		t.Fatalf("CA = %q, want the recorded one", e.folder.conn.CAPEM)
	}
}

func TestCNPGArchiveSweeper_UseRestartsTheGrace(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA())
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)

	// A Backup in another namespace that names the folder.
	other := pgCleanupBackup("other")
	other.Namespace = "elsewhere"
	other.Finalizers = nil
	if err := e.c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())

	e.delete(other)
	e.sweep(0)
	e.wantKeys(pgKeys())
	e.sweep(cnpgArchiveUnusedGrace)
	e.wantKeys([]string{pgNeighbour})
}

// An in-place restore keeps the Cluster away for longer than the grace, and
// the user deletes the Backup and the RestoreJob meanwhile.
func TestCNPGArchiveSweeper_LongRestoreKeepsTheFolder(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	app := pgRestoringApp(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA(), app)
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())
	e.delete(app)
	e.sweep(0)
	e.sweep(cnpgArchiveUnusedGrace)
	e.wantKeys([]string{pgNeighbour})
}

func TestCNPGArchiveSweeper_FailedLookRestartsTheGrace(t *testing.T) {
	for _, kind := range []string{"BackupList", "ClusterList", "PostgresList", "BackupJobList"} {
		t.Run(kind, func(t *testing.T) {
			cluster, store := pgArchiving(pgServer)
			e := newSweepEnv(t, cluster, store, pgCA())
			e.sweep(0)
			e.delete(cluster)
			e.sweep(0)
			good := e.s.Backups.Client
			e.s.Backups.Client = interceptor.NewClient(good.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
					if strings.HasSuffix(fmt.Sprintf("%T", l), "."+kind) {
						return errors.New("not now")
					}
					return c.List(ctx, l, opts...)
				},
			})
			e.now = e.now.Add(time.Hour)
			_ = e.s.sweep(context.Background())
			e.wantKeys(pgKeys())
			e.s.Backups.Client = good
			e.sweep(0)
			e.wantKeys(pgKeys())
			e.sweep(cnpgArchiveUnusedGrace)
			e.wantKeys([]string{pgNeighbour})
		})
	}
}

// A record lost, or brought back from an old copy, or a new leader: the
// grace starts again, and a lost record leaves the files where they are.
func TestCNPGArchiveSweeper_RestartAndLostRecords(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA())
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)
	e.s = &CNPGArchiveSweeper{now: e.s.now, Backups: e.s.Backups}
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())

	old := e.records()[0]
	e.delete(&old)
	e.sweep(24 * time.Hour)
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())

	old.ResourceVersion = ""
	if err := e.c.Create(context.Background(), &old); err != nil {
		t.Fatal(err)
	}
	// Taken into use again after the copy was made.
	live, liveStore := pgArchiving(pgServer)
	live.ResourceVersion, liveStore.ResourceVersion = "", ""
	if err := e.c.Create(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	e.sweep(24 * time.Hour)
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())
}

// A Backup deleted with skip-artifact-cleanup leaves its data, whoever would
// have deleted the folder: the sweeper, also after it recorded the Cluster
// again, or the cleanup of another Backup.
func TestCNPGArchiveSweeper_SkipKeepsTheFolder(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	skipped := pgCleanupBackup("bk")
	skipped.Finalizers = nil
	skipped.Annotations = map[string]string{cnpgSkipArtifactCleanupAnnotation: "true"}
	e := newSweepEnv(t, cluster, store, pgCA(), skipped)
	e.sweep(0)
	if _, err := e.s.Backups.cleanupCNPGBackup(context.Background(), skipped); err != nil {
		t.Fatal(err)
	}
	e.delete(skipped)
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())
}

func TestCNPGArchiveSweeper_WaitsForABackupJob(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA(), pgBackupJob(backupsv1alpha1.BackupJobPhaseRunning))
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())
}

func TestCNPGArchiveSweeper_StorageMovedKeepsTheRecord(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	store.Spec.Configuration.EndpointURL = "https://s3.old.example"
	e := newSweepEnv(t, cluster, store, pgCA())
	e.sweep(0)
	e.delete(cluster)
	e.folder.keys = nil
	e.sweep(0)
	e.sweep(cnpgArchiveUnusedGrace)
	if n := len(e.records()); n != 1 {
		t.Fatalf("%d records, want the folder still listed: its files are at the old endpoint", n)
	}
}

// The folder comes into use between the look at the start of a pass and the
// delete.
func TestCNPGArchiveSweeper_LooksAgainBeforeTheDelete(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA())
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)
	good, looks := e.s.Backups.Client, 0
	e.s.Backups.Client = interceptor.NewClient(good.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
			if _, ok := l.(*cnpgtypes.ClusterList); ok {
				if looks++; looks == 2 {
					back := pgCluster("Setting up primary", pgServer, "")
					if err := good.Create(ctx, back); err != nil {
						return err
					}
				}
			}
			return c.List(ctx, l, opts...)
		},
	})
	e.sweep(time.Hour)
	if looks != 2 {
		t.Fatalf("%d looks, want 2", looks)
	}
	e.wantKeys(pgKeys())
}

func TestCNPGArchiveSweeper_StorageDownKeepsTheRecord(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA())
	e.sweep(0)
	e.delete(cluster)
	e.sweep(0)
	e.folder.removeErr = errors.New("down")
	e.sweep(time.Hour)
	e.wantKeys(pgKeys())
	if n := len(e.records()); n != 1 {
		t.Fatalf("%d records, want the folder still listed", n)
	}
	e.folder.removeErr = nil
	e.sweep(time.Minute)
	e.wantKeys([]string{pgNeighbour})
}

func TestCNPGArchiveSweeper_RecordsOnlyItsOwn(t *testing.T) {
	cases := map[string]func(*cnpgtypes.Cluster, *cnpgtypes.ObjectStore){
		"written by a chart or a user": func(_ *cnpgtypes.Cluster, s *cnpgtypes.ObjectStore) { s.Annotations = nil },
		"no owner":                     func(_ *cnpgtypes.Cluster, s *cnpgtypes.ObjectStore) { s.OwnerReferences = nil },
		"owned by an earlier Cluster":  func(c *cnpgtypes.Cluster, _ *cnpgtypes.ObjectStore) { c.UID = "newer" },
		"another bucket": func(_ *cnpgtypes.Cluster, s *cnpgtypes.ObjectStore) {
			s.Spec.Configuration.DestinationPath = "s3://own/x/"
		},
		"other credentials": func(_ *cnpgtypes.Cluster, s *cnpgtypes.ObjectStore) {
			s.Spec.Configuration.S3Credentials.AccessKeyID.Name = "own"
		},
		"serverName without a UID": func(c *cnpgtypes.Cluster, _ *cnpgtypes.ObjectStore) {
			c.Spec.Plugins[0].Parameters[barmanServerNameParam] = "postgres-app"
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			cluster, store := pgArchiving(pgServer)
			change(cluster, store)
			e := newSweepEnv(t, cluster, store, pgCA())
			e.sweep(0)
			if n := len(e.records()); n != 0 {
				t.Fatalf("%d records, want none", n)
			}
		})
	}
}

func TestCNPGArchiveSweeper_RefusesAnEditedRecord(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	e := newSweepEnv(t, cluster, store, pgCA())
	e.sweep(0)
	e.delete(cluster)
	rec := e.records()[0]
	rec.Data[cnpgArchiveRecordDestination] = "s3://bkt/another"
	if err := e.c.Update(context.Background(), &rec); err != nil {
		t.Fatal(err)
	}
	e.sweep(0)
	e.sweep(24 * time.Hour)
	e.wantKeys(pgKeys())
}

// The last Backup goes first and the Cluster right after it, before any
// sweep has seen the Cluster.
func TestCleanupCNPGBackup_LeavesTheFolderToTheSweeper(t *testing.T) {
	cluster, store := pgArchiving(pgServer)
	backup := pgCleanupBackup("bk")
	backup.Finalizers = nil
	e := newSweepEnv(t, cluster, store, pgCA(), backup, pgOperatorBackup("20261227T010000"))
	if _, err := e.s.Backups.cleanupCNPGBackup(context.Background(), backup); err != nil {
		t.Fatal(err)
	}
	e.wantKeys([]string{pgOtherBase + "data.tar.gz", pgWAL, pgNeighbour})
	e.delete(backup)
	e.delete(cluster)
	e.sweep(0)
	e.sweep(cnpgArchiveUnusedGrace)
	e.wantKeys([]string{pgNeighbour})
}

func TestCNPGOneTimeServerName(t *testing.T) {
	for name, want := range map[string]bool{
		pgServer: true,
		restoredServerName("postgres-app", "rj-uid"): true,
		"postgres-app":                 false,
		"tenant-app-":                  false,
		"tenant-postgres-restore-test": false,
		"":                             false,
	} {
		if got := cnpgOneTimeServerName.MatchString(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
}
