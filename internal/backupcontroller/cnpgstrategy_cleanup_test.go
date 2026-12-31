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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

// fakeS3Folder serves keys by prefix and forgets the ones removed.
type fakeS3Folder struct {
	keys      []string
	removeErr error
	listErr   error
	conn      s3Connection
}

// ReadObject is not used by this driver; other drivers read objects through
// the same interface.
func (f *fakeS3Folder) ReadObject(context.Context, string, string, int64) ([]byte, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeS3Folder) ListObjects(_ context.Context, bucket, prefix string, recursive bool) ([]s3ObjectInfo, error) {
	if bucket != "bkt" {
		return nil, errors.New("unexpected listing")
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []s3ObjectInfo
	for _, k := range f.keys {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		if dir, _, found := strings.Cut(rest, "/"); found && !recursive {
			k = prefix + dir + "/"
			if len(out) > 0 && out[len(out)-1].Key == k {
				continue
			}
		}
		out = append(out, s3ObjectInfo{Key: k})
	}
	return out, nil
}

func (f *fakeS3Folder) StatObject(context.Context, string, string) (int64, error) { return 0, nil }

func (f *fakeS3Folder) RemoveObject(_ context.Context, _, key string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == key })
	return nil
}

const (
	pgServer    = "tenant-app-0b1c2d3e-0000-4000-8000-000000000001"
	pgFolder    = "tenant/app/" + pgServer + "/"
	pgOwnBase   = pgFolder + "base/20261227T010000/"
	pgOtherBase = pgFolder + "base/20261227T020000/"
	pgWAL       = pgFolder + "wals/0000000100000000/000000010000000000000004.gz"
	pgNeighbour = "tenant/app/" + pgServer + "0/base/20261227T010000/data.tar.gz"
)

func pgKeys() []string {
	return []string{pgOwnBase + "data.tar.gz", pgOwnBase + "backup.info", pgOtherBase + "data.tar.gz", pgWAL, pgNeighbour}
}

func pgCleanupBackup(name string) *backupsv1alpha1.Backup {
	apiGroup := strategyv1alpha1.GroupVersion.Group
	return &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: name, Finalizers: []string{backupFinalizer}},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "Postgres", Name: "app"},
			StrategyRef:    corev1.TypedLocalObjectReference{APIGroup: &apiGroup, Kind: strategyv1alpha1.CNPGStrategyKind, Name: "cozy-default-cnpg"},
			DriverMetadata: map[string]string{
				cnpgBackupNameKey:      "op-" + name,
				cnpgServerNameKey:      pgServer,
				cnpgDestinationPathKey: "s3://bkt/tenant/app/",
				cnpgEndpointURLKey:     "https://s3.old.example/",
				cnpgS3SecretRefKey:     platformCredsConfig("").TargetSecretName,
			},
		},
	}
}

func pgOperatorBackup(id string) *cnpgtypes.Backup {
	return &cnpgtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op-bk"},
		Status:     cnpgtypes.BackupStatus{Phase: cnpgBackupPhaseComplete, BackupID: id},
	}
}

func pgCluster(phase, serverName, restored string) *cnpgtypes.Cluster {
	c := &cnpgtypes.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "postgres-app"}}
	c.Status.Phase = phase
	if serverName != "" {
		c.Spec.Plugins = []cnpgtypes.PluginConfiguration{{
			Name: cnpgtypes.PluginName, Parameters: map[string]string{barmanServerNameParam: serverName},
		}}
	}
	if restored != "" {
		c.Annotations = map[string]string{cnpgRestoredServerNameAnnotation: restored}
	}
	return c
}

func pgRestore(phase backupsv1alpha1.RestoreJobPhase) *backupsv1alpha1.RestoreJob {
	return &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj"},
		Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bk"}},
		Status:     backupsv1alpha1.RestoreJobStatus{Phase: phase},
	}
}

// pgRecovering is a Cluster a restore started from the folder.
func pgRecovering(phase string) *cnpgtypes.Cluster {
	c := pgCluster(phase, "", "x")
	c.Spec.Bootstrap = &cnpgtypes.BootstrapConfiguration{Recovery: &cnpgtypes.RecoverySource{Source: "old"}}
	c.Spec.ExternalClusters = []cnpgtypes.ExternalCluster{{Name: "old", Plugin: &cnpgtypes.PluginConfiguration{
		Name: cnpgtypes.PluginName, Parameters: map[string]string{barmanServerNameParam: pgServer},
	}}}
	return c
}

func pgRestoringApp(from string) *postgresapp.Postgres {
	app := &postgresapp.Postgres{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "app"}}
	app.Spec.Bootstrap.Enabled = true
	app.Spec.Bootstrap.OldName, app.Spec.Bootstrap.ServerName = from, from
	return app
}

func pgBackupJob(phase backupsv1alpha1.BackupJobPhase) *backupsv1alpha1.BackupJob {
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj"},
		Spec:       backupsv1alpha1.BackupJobSpec{ApplicationRef: corev1.TypedLocalObjectReference{Kind: "Postgres", Name: "app"}},
		Status:     backupsv1alpha1.BackupJobStatus{Phase: phase},
	}
}

func TestCleanupCNPGBackup(t *testing.T) {
	folderGone := []string{pgNeighbour}
	lastKeys := func() []string {
		return []string{pgOwnBase + "data.tar.gz", pgOwnBase + "backup.info", pgWAL, pgNeighbour}
	}
	baseGone := []string{pgOtherBase + "data.tar.gz", pgWAL, pgNeighbour}
	edit := func(f func(*backupsv1alpha1.Backup)) *backupsv1alpha1.Backup {
		b := pgCleanupBackup("bk")
		f(b)
		return b
	}
	recorded := edit(func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[cnpgBackupIDKey] = "20261227T010000" })
	cases := []struct {
		name     string
		backup   *backupsv1alpha1.Backup
		objs     []client.Object
		noOp     bool
		opID     string
		noCred   bool
		dying    bool
		missing  string
		keys     []string
		moved    bool
		fail     error
		listFail error
		want     []string
		held     bool
		event    string
	}{
		{name: "last backup of a deleted application: the whole folder goes", keys: lastKeys(), want: folderGone},
		{name: "last backup without its operator Backup", noOp: true, backup: recorded, keys: lastKeys(), want: folderGone},
		{name: "last backup, its operator Backup and its base backup pruned by retention", noOp: true, keys: []string{pgWAL, pgNeighbour}, want: folderGone},
		{name: "last backup that nothing names the base backup of", noOp: true, keys: lastKeys(), want: lastKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "a base backup of a Backup that is gone keeps the WAL", want: baseGone},
		{name: "a folder that cannot be listed holds it", listFail: errors.New("denied"), want: pgKeys(), held: true, event: "Warning ArtifactCleanupFailed"},
		{name: "another Backup in the folder keeps the WAL", objs: []client.Object{pgCleanupBackup("other")}, want: baseGone},
		{name: "a Backup in another folder does not", objs: []client.Object{func() client.Object {
			b := pgCleanupBackup("other")
			b.Spec.DriverMetadata[cnpgServerNameKey] = "srv-restore-1"
			return b
		}()}, keys: lastKeys(), want: folderGone},
		{name: "another Backup with an unreadable destination keeps it", objs: []client.Object{func() client.Object {
			b := pgCleanupBackup("other")
			b.Spec.DriverMetadata[cnpgDestinationPathKey] = ""
			return b
		}()}, want: baseGone},
		{name: "a Cluster archiving into the folder keeps the WAL", objs: []client.Object{pgCluster(cnpgClusterHealthyPhase, pgServer, "")}, want: baseGone},
		{name: "a restored Cluster that will archive there keeps the WAL", objs: []client.Object{pgCluster(cnpgClusterHealthyPhase, "", pgServer)}, want: baseGone},
		{name: "a restored Cluster archiving elsewhere does not", objs: []client.Object{pgCluster(cnpgClusterHealthyPhase, "srv-restore-1", "srv-restore-1")}, keys: lastKeys(), want: folderGone},
		{name: "folder in use, the base backup pruned by retention", noOp: true, objs: []client.Object{pgCleanupBackup("other")}, want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "folder in use, the operator Backup gone but its base backup recorded", noOp: true, backup: recorded, objs: []client.Object{pgCleanupBackup("other")}, want: baseGone},
		{name: "the recorded base backup wins over an operator Backup of the same name", opID: "20261227T020000", backup: recorded, objs: []client.Object{pgCleanupBackup("other")}, want: baseGone},
		{name: "a running restore holds the Backup", objs: []client.Object{pgRestore(backupsv1alpha1.RestoreJobPhaseRunning)}, want: pgKeys(), held: true, event: "Normal ArtifactCleanupWaiting"},
		{name: "a failed restore still recovering holds it", objs: []client.Object{pgRestore(backupsv1alpha1.RestoreJobPhaseFailed), pgRecovering("Setting up primary")}, want: pgKeys(), held: true},
		{name: "a failed restore of a deleted application does not", objs: []client.Object{pgRestore(backupsv1alpha1.RestoreJobPhaseFailed)}, keys: lastKeys(), want: folderGone},
		{name: "an unfinished restore without its RestoreJob and its Cluster holds it", objs: []client.Object{pgRestoringApp(pgServer)}, want: pgKeys(), held: true},
		{name: "a recovering Cluster with nothing else left holds it", objs: []client.Object{pgRecovering("Setting up primary")}, want: pgKeys(), held: true},
		{name: "a recovered Cluster does not", objs: []client.Object{pgRecovering(cnpgClusterHealthyPhase)}, keys: lastKeys(), want: folderGone},
		{name: "the healthy Cluster from before the restore is not its result", objs: []client.Object{func() client.Object {
			a := pgRestoringApp(pgServer)
			a.Spec.Bootstrap.NewServerName = "new"
			return a
		}(), pgCluster(cnpgClusterHealthyPhase, "elsewhere", "")}, want: pgKeys(), held: true},
		{name: "a restore from a neighbour in the folder holds it", objs: []client.Object{pgCleanupBackup("other"), func() client.Object {
			rj := pgRestore(backupsv1alpha1.RestoreJobPhaseRunning)
			rj.Spec.BackupRef.Name = "other"
			return rj
		}()}, want: pgKeys(), held: true},
		{name: "a restore from a Backup that is gone holds it", objs: []client.Object{func() client.Object {
			rj := pgRestore("")
			rj.Spec.BackupRef.Name = "gone"
			return rj
		}()}, want: pgKeys(), held: true},
		{name: "a Backup of the folder in another namespace keeps the WAL", objs: []client.Object{func() client.Object {
			b := pgCleanupBackup("other")
			b.Namespace = "elsewhere"
			return b
		}()}, want: baseGone},
		{name: "a Cluster of the folder in another namespace keeps the WAL", objs: []client.Object{func() client.Object {
			c := pgCluster(cnpgClusterHealthyPhase, pgServer, "")
			c.Namespace = "elsewhere"
			return c
		}()}, want: baseGone},
		{name: "storage moved without the data", moved: true, want: []string{}, event: "Warning ArtifactNotDeleted"},
		{name: "a restore from another folder does not", objs: []client.Object{pgRestoringApp("other")}, keys: lastKeys(), want: folderGone},
		{name: "a bootstrap left on by hand does not", objs: []client.Object{pgRestoringApp(pgServer), pgCluster(cnpgClusterHealthyPhase, "", "")}, keys: lastKeys(), want: folderGone},
		{name: "a running BackupJob keeps the WAL", objs: []client.Object{pgBackupJob(backupsv1alpha1.BackupJobPhaseRunning)}, want: baseGone},
		{name: "a finished BackupJob does not", objs: []client.Object{pgBackupJob(backupsv1alpha1.BackupJobPhaseSucceeded)}, keys: lastKeys(), want: folderGone},
		{name: "storage error holds it", fail: errors.New("denied"), want: pgKeys(), held: true, event: "Warning ArtifactCleanupFailed"},
		{name: "a tenant's own bucket is left alone", backup: edit(func(b *backupsv1alpha1.Backup) {
			b.Spec.DriverMetadata[cnpgDestinationPathKey] = "s3://own/tenant/app/"
		}), want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "a tenant's own credentials are left alone", backup: edit(func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[cnpgS3SecretRefKey] = "own" }), want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "no platform credentials", noCred: true, want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "no server name", backup: edit(func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[cnpgServerNameKey] = "" }), want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "a server name that is a path", backup: edit(func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[cnpgServerNameKey] = "../other" }), want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "a serverName a later application can reuse keeps the folder", backup: edit(func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[cnpgServerNameKey] = "plain" }), keys: []string{"tenant/app/plain/base/20261227T010000/data.tar.gz", "tenant/app/plain/wals/1.gz"}, want: []string{"tenant/app/plain/wals/1.gz"}},
		{name: "a restore in a namespace going away does not hold it", dying: true, objs: []client.Object{pgRestore(backupsv1alpha1.RestoreJobPhaseRunning)}, want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "a recovery in another namespace, in a namespace going away", dying: true, objs: []client.Object{func() client.Object {
			c := pgRecovering("Setting up primary")
			c.Namespace = "elsewhere"
			return c
		}()}, want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "a recovery whose source the chart dropped holds it", objs: []client.Object{func() client.Object {
			c := pgRecovering("Setting up primary")
			c.Spec.Bootstrap.Recovery.Source, c.Spec.ExternalClusters = "", nil
			return c
		}()}, want: pgKeys(), held: true},
		{name: "applications that are not served hold it", missing: "PostgresList", want: pgKeys(), held: true, event: "Normal ArtifactCleanupWaiting"},
		{name: "BackupJobs that are not served hold it", missing: "BackupJobList", want: pgKeys(), held: true},
		{name: "in a namespace going away they leave the data", missing: "PostgresList", dying: true, want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "no operator Backup under a serverName a later application can reuse", noOp: true, backup: edit(func(b *backupsv1alpha1.Backup) { b.Spec.DriverMetadata[cnpgServerNameKey] = "plain" }), want: pgKeys(), event: "Warning ArtifactNotDeleted"},
		{name: "skip annotation", backup: edit(func(b *backupsv1alpha1.Backup) {
			b.Annotations = map[string]string{cnpgSkipArtifactCleanupAnnotation: "true"}
		}), want: pgKeys()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backup := tc.backup
			if backup == nil {
				backup = pgCleanupBackup("bk")
			}
			ns := tenantNamespace()
			if tc.dying {
				now := metav1.Now()
				ns.DeletionTimestamp, ns.Finalizers = &now, []string{"kubernetes"}
			}
			objs := append([]client.Object{backup, ns}, tc.objs...)
			if !tc.noOp {
				id := tc.opID
				if id == "" {
					id = "20261227T010000"
				}
				objs = append(objs, pgOperatorBackup(id))
			}
			if !tc.noCred {
				objs = append(objs, platformCredsSecret("bkt", "s3.new.example"))
			}
			c := newCNPGStrategyTestClient(t, objs...)
			rec := record.NewFakeRecorder(5)
			folder := &fakeS3Folder{keys: pgKeys(), removeErr: tc.fail, listErr: tc.listFail}
			r := &BackupReconciler{
				Client: c, Scheme: c.Scheme(), Recorder: rec, CredentialsConfig: platformCredsConfig("https://s3.new.example"),
				newS3ObjectLister:  func(conn s3Connection) (s3ObjectLister, error) { folder.conn = conn; return folder, nil },
				newS3ObjectRemover: func(s3Connection) (s3ObjectRemover, error) { return folder, nil },
			}

			if tc.missing != "" {
				r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, l client.ObjectList, opts ...client.ListOption) error {
						if strings.HasSuffix(fmt.Sprintf("%T", l), "."+tc.missing) {
							return &apimeta.NoKindMatchError{}
						}
						return c.List(ctx, l, opts...)
					},
				})
			}
			if tc.keys != nil {
				folder.keys = tc.keys
			}
			if tc.moved {
				folder.keys = []string{}
			}

			res, err := r.cleanupCNPGBackup(context.Background(), backup)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if requeues(res) != tc.held {
				t.Fatalf("held = %v, want %v", requeues(res), tc.held)
			}
			if !slices.Equal(folder.keys, tc.want) {
				t.Fatalf("objects left:\n%q\nwant:\n%q", folder.keys, tc.want)
			}
			if folder.conn.Endpoint != "" && folder.conn.Endpoint != "s3.new.example" {
				t.Fatalf("deleted through %q, want the platform's current endpoint", folder.conn.Endpoint)
			}
			err = c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "op-bk"}, &cnpgtypes.Backup{})
			if err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("get operator Backup: %v", err)
			}
			if exists := err == nil; exists != (tc.held && !tc.noOp) {
				t.Fatalf("operator Backup exists = %v while held = %v", exists, tc.held)
			}
			events := drainEvents(rec)
			if tc.event != "" && !hasEvent(events, tc.event) {
				t.Fatalf("events = %q, want %q", events, tc.event)
			}
			if tc.event == "" && hasEvent(events, "Warning") {
				t.Fatalf("unexpected warning: %q", events)
			}
		})
	}
}

// A Backup that began to be deleted before the RestoreJob was created has
// lost its data already, or is about to; one deleted later waits for the job.
func TestReconcileCNPGRestore_BackupBeingDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		created time.Duration
		purged  bool
	}{
		"RestoreJob created after the deletion began":  {created: time.Minute},
		"RestoreJob created in the same second":        {},
		"RestoreJob created before the deletion began": {created: -time.Minute, purged: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			apiGroup := backupsv1alpha1.DefaultApplicationAPIGroup
			snap, err := marshalCNPGBackupSnapshot(newPostgresApp("app", "tenant"), nil, "", "")
			if err != nil {
				t.Fatal(err)
			}
			bk := pgCleanupBackup("bk")
			bk.Spec.ApplicationRef = corev1.TypedLocalObjectReference{APIGroup: &apiGroup, Kind: postgresAppKind, Name: "app"}
			bk.Status.UnderlyingResources = snap
			op := pgOperatorBackup("20261227T010000")
			op.Status.EndWal = "000000010000000000000004"
			live := pgCluster(cnpgClusterHealthyPhase, "srv-restore-1", "srv-restore-1")
			live.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			strategy := &strategyv1alpha1.CNPG{ObjectMeta: metav1.ObjectMeta{Name: "cozy-default-cnpg"}}
			strategy.Spec.Template.BarmanObjectStore.DestinationPath = "s3://bkt/tenant/app/"
			c := newCNPGStrategyTestClient(t, bk, op, live, strategy, newPostgresApp("app", "tenant"))
			if err := c.Delete(ctx, bk); err != nil {
				t.Fatal(err)
			}
			rj := pgRestore("")
			if err := c.Get(ctx, client.ObjectKeyFromObject(bk), bk); err != nil {
				t.Fatal(err)
			}
			rj.CreationTimestamp = metav1.NewTime(bk.DeletionTimestamp.Add(tc.created))
			if err := c.Create(ctx, rj); err != nil {
				t.Fatal(err)
			}
			r := &RestoreJobReconciler{Client: c, Scheme: c.Scheme(), Interface: dynamicfake.NewSimpleDynamicClient(testCNPGScheme(t)), Recorder: record.NewFakeRecorder(50)}
			for range 6 {
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(rj)}); err != nil {
					t.Fatal(err)
				}
			}
			err = c.Get(ctx, client.ObjectKeyFromObject(live), &cnpgtypes.Cluster{})
			if purged := apierrors.IsNotFound(err); purged != tc.purged {
				t.Fatalf("Cluster purged = %v, want %v (get: %v)", purged, tc.purged, err)
			}
			if err := c.Get(ctx, client.ObjectKeyFromObject(rj), rj); err != nil {
				t.Fatal(err)
			}
			if failed := rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed; failed == tc.purged {
				t.Fatalf("RestoreJob phase %q, message %q", rj.Status.Phase, rj.Status.Message)
			}
		})
	}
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
