// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

// archive is a bucket that holds the given keys, with contents where a test
// reads them. everyWAL makes it answer for any WAL file and base backup, for
// the tests that are not about the archive.
type archive struct {
	keys     []string
	contents map[string]string
	err      error
	readErr  error
	everyWAL bool
}

func (a archive) ListObjects(_ context.Context, _, prefix string, _ bool) ([]s3ObjectInfo, error) {
	var out []s3ObjectInfo
	for _, k := range slices.Concat(a.keys, slices.Sorted(maps.Keys(a.contents))) {
		if strings.HasPrefix(k, prefix) {
			out = append(out, s3ObjectInfo{Key: k, Size: 1})
		}
	}
	if a.everyWAL && path.Base(path.Dir(path.Dir(prefix))) == "wals" {
		out = append(out, s3ObjectInfo{Key: prefix + ".gz", Size: 1})
	}
	if a.everyWAL && path.Base(prefix) == "backup.info" {
		out = append(out, s3ObjectInfo{Key: prefix, Size: 1})
	}
	return out, a.err
}

func (a archive) ReadObject(_ context.Context, _, key string, _ int64) ([]byte, error) {
	return []byte(a.contents[key]), a.readErr
}

func (a archive) StatObject(context.Context, string, string) (int64, error) { return 0, a.err }

func archiveOf(err error, keys ...string) func(s3Connection) (s3ObjectLister, error) {
	return func(s3Connection) (s3ObjectLister, error) { return archive{keys: keys, err: err}, nil }
}

func fullArchive(s3Connection) (s3ObjectLister, error) { return archive{everyWAL: true}, nil }

const archiveSecret = "archive-creds"

// archiveTemplate is a store the driver can read: with credentials, whose
// Secret archiveSecrets puts next to the objects of a test.
func archiveTemplate(destinationPath string) strategyv1alpha1.BarmanObjectStoreTemplate {
	return strategyv1alpha1.BarmanObjectStoreTemplate{
		DestinationPath: destinationPath,
		S3Credentials:   &strategyv1alpha1.S3CredentialsTemplate{SecretRef: corev1.LocalObjectReference{Name: archiveSecret}},
	}
}

func archiveSecrets(objs []client.Object) []client.Object {
	var out []client.Object
	seen := map[string]bool{"": true}
	for _, o := range objs {
		if ns := o.GetNamespace(); !seen[ns] {
			seen[ns] = true
			out = append(out, s3CredsSecret(ns, archiveSecret))
		}
	}
	return out
}

const closingWAL = "000000010000000000000003"

// newFinishedBackupFixture is a job whose base backup CloudNativePG reports as
// completed.
func newFinishedBackupFixture(t *testing.T, lister func(s3Connection) (s3ObjectLister, error)) *cnpgRolloutFixture {
	t.Helper()
	f := newAttachedObjectStoreFixture(t, time.Now(), "s3://bucket/")
	f.pass()
	f.completeOwnBackup(nil)
	f.r.newS3ObjectLister = lister
	return f
}

// CloudNativePG reports a backup as completed before its last WAL file is
// archived. The job must not: deleting the database at that moment loses the
// file, and the backup cannot be restored without it.
func TestReconcileCNPG_WaitsForTheClosingWAL(t *testing.T) {
	key := rolloutCluster + "/wals/0000000100000000/" + closingWAL
	f := newFinishedBackupFixture(t, archiveOf(nil, key+".partial", rolloutCluster+"/wals/0000000100000000/000000010000000000000002.gz"))

	j, _, res := f.passResult()
	cond := apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived)
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded || cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, closingWAL) {
		t.Fatalf("phase = %q, condition = %+v; want a job waiting for %s", j.Status.Phase, cond, closingWAL)
	}
	if res.RequeueAfter == 0 || f.artifact() != nil {
		t.Fatalf("requeue = %v, artifact = %v; want a requeue and no artifact", res.RequeueAfter, f.artifact())
	}

	f.r.newS3ObjectLister = archiveOf(nil, key+".gz")
	j, _ = f.pass()
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded || f.artifact().Spec.DriverMetadata[cnpgEndWALKey] != closingWAL {
		t.Fatalf("phase = %q (%s), artifact = %+v; want Succeeded with the WAL file recorded", j.Status.Phase, j.Status.Message, f.artifact())
	}
}

// The job fails only when the archive was listed and the file was not there. An
// archive that never answered does not fail it: the database pods can reach a
// bucket the controller cannot, and such a backup may well be good.
func TestReconcileCNPG_ClosingWALAtTheDeadline(t *testing.T) {
	refused := errors.New("connection refused")
	for name, tc := range map[string]struct {
		first, last error
		phase       backupsv1alpha1.BackupJobPhase
		status      metav1.ConditionStatus
		want        string
	}{
		"not archived":                            {phase: backupsv1alpha1.BackupJobPhaseFailed, status: metav1.ConditionFalse, want: "is not in the archive"},
		"not archived, then the bucket is gone":   {last: refused, phase: backupsv1alpha1.BackupJobPhaseFailed, status: metav1.ConditionFalse, want: "is not in the archive"},
		"the bucket answers at last without it":   {first: refused, phase: backupsv1alpha1.BackupJobPhaseFailed, status: metav1.ConditionFalse, want: "is not in the archive"},
		"the bucket never answers the controller": {first: refused, last: refused, phase: backupsv1alpha1.BackupJobPhaseSucceeded, status: metav1.ConditionUnknown, want: "connection refused"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishedBackupFixture(t, archiveOf(tc.first))
			if j, _ := f.pass(); j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
				t.Fatalf("phase = %q before the deadline, want Running", j.Status.Phase)
			}
			j := &backupsv1alpha1.BackupJob{}
			if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: rolloutNS, Name: "bj"}, j); err != nil {
				t.Fatal(err)
			}
			cond := apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived)
			cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-cnpgClosingWALDeadline - time.Minute))
			if err := f.c.Status().Update(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			f.r.newS3ObjectLister = archiveOf(tc.last)
			j, _ = f.pass()
			cond = apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived)
			if j.Status.Phase != tc.phase || cond.Status != tc.status || !strings.Contains(cond.Message, tc.want) {
				t.Fatalf("phase = %q (%s), condition = %+v; want %s naming %q", j.Status.Phase, j.Status.Message, cond, tc.phase, tc.want)
			}
			if stored := f.artifact() != nil; stored != (tc.phase == backupsv1alpha1.BackupJobPhaseSucceeded) {
				t.Fatalf("artifact exists = %v for a job that is %s", stored, tc.phase)
			}
		})
	}
}

// A database deleted while its backup waits takes the WAL file with it.
func TestReconcileCNPG_ClusterDeletedBeforeTheClosingWALFailsTheJob(t *testing.T) {
	f := newFinishedBackupFixture(t, archiveOf(nil))
	f.pass()
	cluster := &cnpgtypes.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: rolloutNS, Name: rolloutCluster}}
	if err := f.c.Delete(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	f.r.Interface = cnpgDynamicFor(t)
	j, _ := f.pass()
	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, "deleted") {
		t.Fatalf("phase = %q (%s), want Failed because the Cluster was deleted", j.Status.Phase, j.Status.Message)
	}
}

func TestEnsureCNPGBackup_RunsOnThePrimary(t *testing.T) {
	f := newAttachedObjectStoreFixture(t, time.Now(), "s3://bucket/")
	_, backups := f.pass()
	if len(backups) != 1 || backups[0].Spec.Target != cnpgtypes.BackupTargetPrimary {
		t.Fatalf("cnpg.io/Backups = %+v, want one on the primary", backups)
	}
}

// A restore replaces the Cluster, so it waits for a backup that still needs
// it. It does not wait for one that is over, or for a job that has no
// cnpg.io/Backup: that one is itself waiting for the restore.
func TestWaitForTargetCNPGBackups(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		job     backupsv1alpha1.BackupJobPhase
		backup  string
		cluster string
		waited  time.Duration
		want    bool
	}{
		"base backup running":              {job: backupsv1alpha1.BackupJobPhaseRunning, backup: "running", cluster: rolloutCluster},
		"waiting for its last WAL":         {job: backupsv1alpha1.BackupJobPhaseRunning, backup: cnpgBackupPhaseComplete, cluster: rolloutCluster},
		"stuck past the deadline":          {job: backupsv1alpha1.BackupJobPhaseRunning, backup: cnpgBackupPhaseComplete, cluster: rolloutCluster, waited: cnpgClosingWALDeadline + time.Minute, want: true},
		"stored":                           {job: backupsv1alpha1.BackupJobPhaseSucceeded, backup: cnpgBackupPhaseComplete, cluster: rolloutCluster, want: true},
		"failed job":                       {job: backupsv1alpha1.BackupJobPhaseFailed, backup: cnpgBackupPhaseComplete, cluster: rolloutCluster, want: true},
		"failed base backup":               {job: backupsv1alpha1.BackupJobPhaseRunning, backup: cnpgBackupPhaseFailed, cluster: rolloutCluster, want: true},
		"backup of another service":        {job: backupsv1alpha1.BackupJobPhaseRunning, backup: "running", cluster: "postgres-other", want: true},
		"job without a cnpg.io/Backup yet": {job: backupsv1alpha1.BackupJobPhaseRunning, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCNPGRolloutFixture(t, newRolloutBackupJob(time.Now()), newRolloutCluster(cnpgClusterHealthyPhase))
			f.seedOtherBackupJob("bj2", tc.job)
			if tc.backup != "" {
				f.seedCNPGBackup("bj2-cnpg", "bj2", tc.cluster, tc.backup)
			}
			rj := &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Namespace: rolloutNS, Name: "rj"}}
			f.create(rj)
			if tc.waited > 0 {
				rj.Status.Conditions = []metav1.Condition{{Type: restoreCondTargetBackupsFinished, Status: metav1.ConditionFalse, LastTransitionTime: metav1.NewTime(time.Now().Add(-tc.waited))}}
			}
			r := &RestoreJobReconciler{Client: f.c}
			got, err := r.waitForTargetCNPGBackups(ctx, rj, rolloutNS, rolloutCluster)
			if err != nil || got != tc.want {
				t.Fatalf("got %v, %v; want %v", got, err, tc.want)
			}
			if !tc.want {
				stored := &backupsv1alpha1.RestoreJob{}
				if err := f.c.Get(ctx, client.ObjectKeyFromObject(rj), stored); err != nil {
					t.Fatal(err)
				}
				cond := apimeta.FindStatusCondition(stored.Status.Conditions, restoreCondTargetBackupsFinished)
				if cond == nil || !strings.Contains(cond.Message, "bj2") {
					t.Fatalf("condition = %+v, want one naming the BackupJob", cond)
				}
			}
		})
	}
}

// closingWALRestore is an in-place restore of rolloutApp, ready to run.
type closingWALRestore struct {
	t      *testing.T
	c      client.Client
	r      *RestoreJobReconciler
	backup *backupsv1alpha1.Backup
}

func newClosingWALRestore(t *testing.T, startedAt time.Time, edit func(app *postgresapp.Postgres), objs ...client.Object) *closingWALRestore {
	t.Helper()
	snap, err := marshalCNPGBackupSnapshot(newPostgresApp(rolloutApp, rolloutNS), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	appGroup, strategyGroup := backupsv1alpha1.DefaultApplicationAPIGroup, strategyv1alpha1.GroupVersion.Group
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: rolloutNS, Name: "bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{APIGroup: &appGroup, Kind: postgresAppKind, Name: rolloutApp},
			StrategyRef:    corev1.TypedLocalObjectReference{APIGroup: &strategyGroup, Kind: strategyv1alpha1.CNPGStrategyKind, Name: "cnpg-strategy"},
			DriverMetadata: map[string]string{cnpgServerNameKey: "srv", cnpgDestinationPathKey: "s3://bucket/", cnpgBackupNameKey: "gone", cnpgEndWALKey: closingWAL},
		},
		Status: backupsv1alpha1.BackupStatus{UnderlyingResources: snap},
	}
	started := metav1.NewTime(startedAt)
	rj := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: rolloutNS, Name: "rj", UID: "rj-uid"},
		Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bk"}},
		Status:     backupsv1alpha1.RestoreJobStatus{StartedAt: &started, Phase: backupsv1alpha1.RestoreJobPhaseRunning},
	}
	app := newPostgresApp(rolloutApp, rolloutNS)
	if edit != nil {
		edit(app)
	}
	strategy := &strategyv1alpha1.CNPG{
		ObjectMeta: metav1.ObjectMeta{Name: "cnpg-strategy"},
		Spec:       strategyv1alpha1.CNPGSpec{Template: strategyv1alpha1.CNPGTemplate{BarmanObjectStore: archiveTemplate("s3://bucket/")}},
	}
	cluster := newRolloutCluster(cnpgClusterHealthyPhase)
	c := newCNPGStrategyTestClient(t, append([]client.Object{backup, rj, app, strategy, cluster}, objs...)...)
	hr := newTestHelmRelease(rolloutNS, postgresAppPrefix+rolloutApp)
	markHelmReleaseInstalled(hr)
	return &closingWALRestore{t: t, c: c, backup: backup, r: &RestoreJobReconciler{
		Client: c, newS3ObjectLister: fullArchive,
		Interface: dynamicfake.NewSimpleDynamicClient(testCNPGScheme(t), hr), Recorder: record.NewFakeRecorder(20),
	}}
}

// pass runs one reconcile, after edit when given, and returns the RestoreJob
// and whether the Cluster is still there.
func (f *closingWALRestore) pass(edit func(rj *backupsv1alpha1.RestoreJob)) (*backupsv1alpha1.RestoreJob, bool) {
	f.t.Helper()
	ctx, key := context.Background(), client.ObjectKey{Namespace: rolloutNS, Name: "rj"}
	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(ctx, key, rj); err != nil {
		f.t.Fatal(err)
	}
	if edit != nil {
		edit(rj)
		if err := f.c.Status().Update(ctx, rj); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := f.r.reconcileCNPGRestore(ctx, rj, f.backup); err != nil {
		f.t.Fatalf("reconcileCNPGRestore: %v", err)
	}
	if err := f.c.Get(ctx, key, rj); err != nil {
		f.t.Fatal(err)
	}
	err := f.c.Get(ctx, client.ObjectKey{Namespace: rolloutNS, Name: rolloutCluster}, &cnpgtypes.Cluster{})
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatal(err)
	}
	return rj, err == nil
}

// The Cluster is not deleted under a backup that still needs it.
func TestReconcileCNPGRestore_WaitsForABackupOfItsTarget(t *testing.T) {
	job := newRolloutBackupJob(time.Now())
	job.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
	running := &cnpgtypes.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: rolloutNS, Name: "bj-cnpg",
			Labels:      map[string]string{backupsv1alpha1.OwningJobNameLabel: "bj", backupsv1alpha1.OwningJobNamespaceLabel: rolloutNS, cnpgClusterLabel: rolloutCluster},
			Annotations: map[string]string{cnpgOwningJobUIDAnnotation: "job-uid"}},
		Status: cnpgtypes.BackupStatus{Phase: "running"},
	}
	f := newClosingWALRestore(t, time.Now(), nil, job, running)
	if rj, kept := f.pass(nil); !kept || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("Cluster kept = %v, phase = %q; want the restore to wait for the backup", kept, rj.Status.Phase)
	}
	_, kept := f.pass(func(rj *backupsv1alpha1.RestoreJob) {
		apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondTargetBackupsFinished).LastTransitionTime = metav1.NewTime(time.Now().Add(-cnpgClosingWALDeadline - time.Minute))
	})
	if kept {
		t.Fatal("a backup that never ends still blocks the restore")
	}
}

// Once the application carries the server name of this restore, the Cluster is
// already being replaced. An archive that stops answering then must not leave
// it half-deleted.
func TestReconcileCNPGRestore_DoesNotStopOnceTheClusterIsBeingReplaced(t *testing.T) {
	f := newClosingWALRestore(t, time.Now(), func(app *postgresapp.Postgres) {
		app.Spec.Bootstrap.NewServerName = restoredServerName(rolloutCluster, "rj-uid")
	})
	f.r.newS3ObjectLister = archiveOf(errors.New("connection refused"))
	if rj, kept := f.pass(nil); kept {
		t.Fatalf("the Cluster was kept, conditions = %+v", rj.Status.Conditions)
	}
}

// An archive the controller cannot address does not stop a restore that worked
// before the check existed. One that does not answer does, before anything of
// the target is deleted.
func TestReconcileCNPGRestore_ArchiveThatCannotBeChecked(t *testing.T) {
	f := newClosingWALRestore(t, time.Now(), nil)
	f.backup.Spec.DriverMetadata[cnpgEndpointURLKey] = "https://s3.example/storage/v1"
	rj, kept := f.pass(nil)
	cond := apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondWALArchiveReady)
	if kept || cond == nil || cond.Status != metav1.ConditionUnknown || !strings.Contains(cond.Message, "has a path") {
		t.Fatalf("Cluster kept = %v, condition = %+v; want the restore to go on and say the archive was not checked", kept, cond)
	}

	f = newClosingWALRestore(t, time.Now(), nil)
	f.r.newS3ObjectLister = archiveOf(errors.New("connection refused"))
	if rj, kept := f.pass(nil); !kept || !apimeta.IsStatusConditionFalse(rj.Status.Conditions, restoreCondWALArchiveReady) {
		t.Fatalf("Cluster kept = %v, conditions = %+v; want the restore to wait", kept, rj.Status.Conditions)
	}
}

// A pass that stopped between suspending the HelmRelease and patching the
// application leaves it suspended. A restore that gives up waiting for the
// archive resumes it, or the untouched target would stay out of Helm's hands.
func TestReconcileCNPGRestore_ResumesTheHelmReleaseWhenTheArchiveNeverAnswers(t *testing.T) {
	ctx, name := context.Background(), postgresAppPrefix+rolloutApp
	f := newClosingWALRestore(t, time.Now(), nil)
	f.r.newS3ObjectLister = archiveOf(errors.New("connection refused"))
	if err := f.r.setCNPGRestoreHRSuspended(ctx, rolloutNS, name, true, "rj-uid"); err != nil {
		t.Fatal(err)
	}
	f.pass(nil)
	rj, kept := f.pass(func(rj *backupsv1alpha1.RestoreJob) {
		apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondWALArchiveReady).LastTransitionTime = metav1.NewTime(time.Now().Add(-cnpgWALArchiveDeadline - time.Minute))
	})
	hr, err := f.r.Resource(helmReleaseGVR).Namespace(rolloutNS).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend")
	if !kept || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || suspended {
		t.Fatalf("Cluster kept = %v, phase = %q, HelmRelease suspended = %v; want a failed restore of an untouched target", kept, rj.Status.Phase, suspended)
	}
}

// The waits before the purge do not take the time the recovery needs.
func TestReconcileCNPGRestore_DeadlineCountsFromThePurge(t *testing.T) {
	purged := func(ago time.Duration) func(rj *backupsv1alpha1.RestoreJob) {
		return func(rj *backupsv1alpha1.RestoreJob) {
			rj.Status.Conditions = []metav1.Condition{{Type: restoreCondTargetPurged, Status: metav1.ConditionTrue, Reason: "ClusterPurged", LastTransitionTime: metav1.NewTime(time.Now().Add(-ago))}}
		}
	}
	deadline := CNPGRestoreOptions{}.effectiveRestoreDeadline()
	f := newClosingWALRestore(t, time.Now().Add(-deadline-time.Minute), nil)
	if rj, _ := f.pass(purged(time.Minute)); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase = %q (%s) a minute after the purge, want Running", rj.Status.Phase, rj.Status.Message)
	}
	if rj, _ := f.pass(purged(deadline + time.Minute)); rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("phase = %q past the deadline, want Failed", rj.Status.Phase)
	}
}
