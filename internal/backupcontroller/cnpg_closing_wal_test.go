// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

// archive is a bucket that holds the given keys. everyWAL makes it answer for
// any WAL file, for the tests that are not about the archive.
type archive struct {
	keys     []string
	err      error
	everyWAL bool
}

func (a archive) ListObjects(_ context.Context, _, prefix string, _ bool) ([]s3ObjectInfo, error) {
	var out []s3ObjectInfo
	for _, k := range a.keys {
		if strings.HasPrefix(k, prefix) {
			out = append(out, s3ObjectInfo{Key: k, Size: 1})
		}
	}
	if a.everyWAL && path.Base(path.Dir(path.Dir(prefix))) == "wals" {
		out = append(out, s3ObjectInfo{Key: prefix + ".gz", Size: 1})
	}
	return out, a.err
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

func TestReconcileCNPG_ClosingWALThatNeverComesFailsTheJob(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"not archived":      {want: "is not in the archive"},
		"bucket unreadable": {err: errors.New("connection refused"), want: "connection refused"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFinishedBackupFixture(t, archiveOf(tc.err))
			f.pass()
			j := &backupsv1alpha1.BackupJob{}
			if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: rolloutNS, Name: "bj"}, j); err != nil {
				t.Fatal(err)
			}
			cond := apimeta.FindStatusCondition(j.Status.Conditions, backupCondClosingWALArchived)
			cond.LastTransitionTime = metav1.NewTime(time.Now().Add(-cnpgClosingWALDeadline - time.Minute))
			if err := f.c.Status().Update(context.Background(), j); err != nil {
				t.Fatal(err)
			}
			j, _ = f.pass()
			if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(j.Status.Message, tc.want) || f.artifact() != nil {
				t.Fatalf("phase = %q (%s), want Failed naming %q and no artifact", j.Status.Phase, j.Status.Message, tc.want)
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
