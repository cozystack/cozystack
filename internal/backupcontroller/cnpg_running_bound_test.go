package backupcontroller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

func (f *cnpgRolloutFixture) startedCNPGBackup(name string, ago time.Duration) {
	f.t.Helper()
	b := &cnpgtypes.Backup{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: rolloutNS, Name: name}, b); err != nil {
		f.t.Fatalf("get cnpg.io/Backup %s: %v", name, err)
	}
	at := metav1.NewTime(time.Now().Add(-ago))
	b.Status.ReconciliationStartedAt = &at
	if err := f.c.Update(context.Background(), b); err != nil {
		f.t.Fatalf("update cnpg.io/Backup %s: %v", name, err)
	}
}

// TestReconcileCNPG_RunningBackupFailsAtCeiling: a Backup CloudNativePG has
// been running for longer than the ceiling fails the BackupJob and is
// deleted, or it would hold every later backup of the Cluster.
func TestReconcileCNPG_RunningBackupFailsAtCeiling(t *testing.T) {
	for _, phase := range []string{"started", "running"} {
		t.Run(phase, func(t *testing.T) {
			f, _ := newPendingBoundFixture(t, phase, nil)
			f.startedCNPGBackup("bj-cnpg", cnpgRunningCeiling+time.Minute)

			j, backups := f.pass()
			if j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
				t.Fatalf("BackupJob phase = %q, want Failed past the ceiling", j.Status.Phase)
			}
			if len(backups) != 0 {
				t.Fatalf("cnpg.io/Backups = %v, want the overrun one deleted", cnpgBackupNames(backups))
			}
			for _, want := range []string{"bj-cnpg", phase, cnpgRunningCeiling.String(), "deleted"} {
				if !strings.Contains(j.Status.Message, want) {
					t.Errorf("failure message %q does not mention %q", j.Status.Message, want)
				}
			}
			failure := j.Status.Message

			j.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
			j.Status.Message = ""
			if err := f.c.Status().Update(context.Background(), j); err != nil {
				t.Fatalf("roll the BackupJob back to Running, as after a lost status write: %v", err)
			}
			j, backups = f.pass()
			if len(backups) != 0 || j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
				t.Fatalf("phase = %q, cnpg.io/Backups = %v, want Failed and none recreated", j.Status.Phase, cnpgBackupNames(backups))
			}
			if j.Status.Message != failure {
				t.Errorf("message after a lost status write = %q, want %q", j.Status.Message, failure)
			}
		})
	}
}

// TestReconcileCNPG_RunningBackupCountsFromItsStart: the ceiling counts from
// when CloudNativePG started the Backup, not from its creation, which can lie
// a whole queue earlier. Only a Backup started by a CloudNativePG that did not
// record the start falls back to its creation.
func TestReconcileCNPG_RunningBackupCountsFromItsStart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		created    time.Duration
		started    time.Duration
		wantFailed bool
	}{
		{name: "created long ago, started recently", created: 3 * cnpgRunningCeiling, started: cnpgRunningCeiling - time.Minute},
		{name: "no recorded start, recent", created: cnpgRunningCeiling - time.Minute},
		{name: "no recorded start, old", created: cnpgRunningCeiling + time.Minute, wantFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttachedObjectStoreFixture(t, time.Now().Add(-time.Hour), "s3://bucket/")
			f.create(newPendingBoundCNPGBackup("bj-cnpg", time.Now().Add(-tc.created), "running", map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      "bj",
				backupsv1alpha1.OwningJobNamespaceLabel: rolloutNS,
			}))
			if tc.started != 0 {
				f.startedCNPGBackup("bj-cnpg", tc.started)
			}
			j, backups := f.pass()
			if failed := j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed; failed != tc.wantFailed || (len(backups) == 0) != tc.wantFailed {
				t.Fatalf("phase = %q (%s), cnpg.io/Backups = %v, want failed and deleted = %v", j.Status.Phase, j.Status.Message, cnpgBackupNames(backups), tc.wantFailed)
			}
		})
	}
}

// TestReconcileCNPG_OverrunBackupThatCompletesIsKept: a Backup that completes
// between the driver's read and its delete is recorded, not thrown away.
func TestReconcileCNPG_OverrunBackupThatCompletesIsKept(t *testing.T) {
	f, _ := newPendingBoundFixture(t, "running", nil)
	f.startedCNPGBackup("bj-cnpg", cnpgRunningCeiling+time.Minute)
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*cnpgtypes.Backup); ok {
				f.setCNPGPhase(obj.GetName(), cnpgBackupPhaseComplete)
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	key := client.ObjectKey{Namespace: rolloutNS, Name: "bj"}
	j := &backupsv1alpha1.BackupJob{}
	if err := f.c.Get(ctx, key, j); err != nil {
		t.Fatalf("get BackupJob: %v", err)
	}
	if _, err := f.r.reconcileCNPG(ctx, j, f.resolved); !apierrors.IsConflict(err) {
		t.Fatalf("reconcileCNPG error = %v, want the Conflict from the conditional delete", err)
	}
	f.r.Client = f.c
	if j, _ = f.pass(); j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded {
		t.Fatalf("BackupJob phase = %q (%s), want Succeeded", j.Status.Phase, j.Status.Message)
	}
}

// TestReconcileCNPG_OverrunForeignBackupFailsTheWaitingJob: a job waiting for
// a Backup no running BackupJob tracks, before or after creating its own,
// ends when that Backup overruns. The other Backup is not the job's to delete.
func TestReconcileCNPG_OverrunForeignBackupFailsTheWaitingJob(t *testing.T) {
	const slack = cnpgDefaultBackupDeadline
	for _, tc := range []struct {
		name       string
		ownPending bool
		started    time.Duration
		wantFailed bool
	}{
		{name: "before its own Backup, within the bound", started: cnpgRunningCeiling + slack - time.Minute},
		{name: "before its own Backup, past the bound", started: cnpgRunningCeiling + slack + time.Minute, wantFailed: true},
		{name: "own Backup queued, within the bound", ownPending: true, started: cnpgRunningCeiling + slack - time.Minute},
		{name: "own Backup queued, past the bound", ownPending: true, started: cnpgRunningCeiling + slack + time.Minute, wantFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAttachedObjectStoreFixture(t, time.Now().Add(-time.Hour), "s3://bucket/")
			f.seedCNPGBackup("scheduled", "", rolloutCluster, "running")
			f.startedCNPGBackup("scheduled", tc.started)
			want := []string{"scheduled"}
			if tc.ownPending {
				f.create(newPendingBoundCNPGBackup("bj-cnpg", time.Now().Add(-time.Hour), "pending", map[string]string{
					backupsv1alpha1.OwningJobNameLabel:      "bj",
					backupsv1alpha1.OwningJobNamespaceLabel: rolloutNS,
				}))
				if !tc.wantFailed {
					want = []string{"bj-cnpg", "scheduled"}
				}
			}
			j, backups := f.pass()
			if failed := j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed; failed != tc.wantFailed {
				t.Fatalf("BackupJob phase = %q (%s), want failed = %v", j.Status.Phase, j.Status.Message, tc.wantFailed)
			}
			if got := cnpgBackupNames(backups); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("cnpg.io/Backups = %v, want %v", got, want)
			}
			if tc.wantFailed && !strings.Contains(j.Status.Message, "scheduled") {
				t.Errorf("failure message %q does not name the Backup it waited for", j.Status.Message)
			}
		})
	}
}

// TestReconcileCNPG_ForeignBackupMissedByCacheIsNotOverrun: the cache can still
// show running a foreign Backup that has finished or been deleted, so giving up
// on it is decided on a live read.
func TestReconcileCNPG_ForeignBackupMissedByCacheIsNotOverrun(t *testing.T) {
	for _, ownPending := range []bool{false, true} {
		for _, live := range []string{"completed", "started again", "deleted"} {
			t.Run(fmt.Sprintf("own Backup queued %v, %s", ownPending, live), func(t *testing.T) {
				f := newAttachedObjectStoreFixture(t, time.Now().Add(-time.Hour), "s3://bucket/")
				f.seedCNPGBackup("scheduled", "", rolloutCluster, "running")
				f.startedCNPGBackup("scheduled", cnpgRunningCeiling+2*cnpgDefaultBackupDeadline)
				if ownPending {
					f.create(newPendingBoundCNPGBackup("bj-cnpg", time.Now().Add(-time.Hour), "pending", map[string]string{
						backupsv1alpha1.OwningJobNameLabel:      "bj",
						backupsv1alpha1.OwningJobNamespaceLabel: rolloutNS,
					}))
				}
				f.r.APIReader = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						b, ok := obj.(*cnpgtypes.Backup)
						if !ok || key.Name != "scheduled" {
							return cl.Get(ctx, key, obj, opts...)
						}
						if live == "deleted" {
							return apierrors.NewNotFound(schema.GroupResource{Resource: "backups"}, key.Name)
						}
						if err := cl.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if live == "completed" {
							b.Status.Phase = cnpgBackupPhaseComplete
						} else {
							now := metav1.Now()
							b.Status.ReconciliationStartedAt = &now
						}
						return nil
					},
				})
				j, backups, res := f.passResult()
				if j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed || res.RequeueAfter == 0 {
					t.Fatalf("phase = %q (%s), result = %+v, want a requeue", j.Status.Phase, j.Status.Message, res)
				}
				if want := map[bool]int{false: 1, true: 2}[ownPending]; len(backups) != want {
					t.Fatalf("cnpg.io/Backups = %v, want %d left alone", cnpgBackupNames(backups), want)
				}
			})
		}
	}
}

// TestReconcileCNPG_RunTimeoutOfTheStrategy: runTimeout of the strategy
// replaces the default bound, for the job's own Backup and for one it waits
// for.
func TestReconcileCNPG_RunTimeoutOfTheStrategy(t *testing.T) {
	const c, m, slack = cnpgRunningCeiling, time.Minute, cnpgDefaultBackupDeadline
	for _, tc := range []struct {
		name       string
		timeout    time.Duration
		foreign    bool
		ran        time.Duration
		wantFailed string
	}{
		{name: "longer, within", timeout: 3 * c, ran: 3*c - m},
		{name: "longer, past", timeout: 3 * c, ran: 3*c + m, wantFailed: (3 * c).String()},
		{name: "shorter, past", timeout: time.Hour, ran: time.Hour + m, wantFailed: "1h0m0s"},
		{name: "zero keeps the default", timeout: 0, ran: c - m},
		{name: "foreign, longer, within", timeout: 3 * c, foreign: true, ran: 3*c + slack - m},
		{name: "foreign, longer, past", timeout: 3 * c, foreign: true, ran: 3*c + slack + m, wantFailed: (3*c + slack).String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var f *cnpgRolloutFixture
			if tc.foreign {
				f = newAttachedObjectStoreFixture(t, time.Now().Add(-time.Hour), "s3://bucket/")
				f.seedCNPGBackup("scheduled", "", rolloutCluster, "running")
				f.startedCNPGBackup("scheduled", tc.ran)
			} else {
				f, _ = newPendingBoundFixture(t, "running", nil)
				f.startedCNPGBackup("bj-cnpg", tc.ran)
			}
			strategy := &strategyv1alpha1.CNPG{}
			if err := f.c.Get(ctx, client.ObjectKey{Name: f.resolved.StrategyRef.Name}, strategy); err != nil {
				t.Fatalf("get strategy: %v", err)
			}
			strategy.Spec.RunTimeout = &metav1.Duration{Duration: tc.timeout}
			if err := f.c.Update(ctx, strategy); err != nil {
				t.Fatalf("update strategy: %v", err)
			}
			j, _ := f.pass()
			if failed := j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed; failed != (tc.wantFailed != "") {
				t.Fatalf("phase = %q (%s), want failed = %v", j.Status.Phase, j.Status.Message, tc.wantFailed != "")
			}
			if !strings.Contains(j.Status.Message, tc.wantFailed) {
				t.Errorf("message %q does not mention %q", j.Status.Message, tc.wantFailed)
			}
		})
	}
}
