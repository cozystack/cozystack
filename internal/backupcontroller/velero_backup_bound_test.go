package backupcontroller

import (
	"context"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
)

// TestReconcile_FailedJobDropsUnstartedVeleroBackup: Velero would otherwise
// run the Backup once it is back, for a job that has failed. Velero counts a
// ReadyToStart one as running until it has processed it, so that one is left.
func TestReconcile_FailedJobDropsUnstartedVeleroBackup(t *testing.T) {
	for phase, wantGone := range map[velerov1.BackupPhase]bool{
		"":                               true,
		velerov1.BackupPhaseNew:          true,
		velerov1.BackupPhaseQueued:       true,
		velerov1.BackupPhaseReadyToStart: false,
		velerov1.BackupPhaseInProgress:   false,
	} {
		t.Run("phase "+string(phase), func(t *testing.T) {
			r, c := newVeleroCleanupReconciler(t, veleroCleanupJob(backupsv1alpha1.BackupJobPhaseFailed), ownedVeleroBackup(failedVeleroBackup, phase))
			res := reconcileCleanupJob(t, r)
			err := c.Get(context.Background(), client.ObjectKey{Namespace: veleroNamespace, Name: failedVeleroBackup}, &velerov1.Backup{})
			if gone := apierrors.IsNotFound(err); gone != wantGone {
				t.Fatalf("Velero Backup gone = %v (%v), want %v", gone, err, wantGone)
			}
			if (res.RequeueAfter == 0) != wantGone {
				t.Errorf("RequeueAfter = %v, want a requeue only while the Backup is there", res.RequeueAfter)
			}
			if n := len(listDeleteBackupRequests(t, c)); n != 0 {
				t.Errorf("got %d DeleteBackupRequests, want none", n)
			}
		})
	}
}

// TestReconcile_VeleroBackupThatStartsIsNotDropped: Velero may start the
// Backup between the read and the delete, and deleting the object under a
// running backup would leave its data in the bucket.
func TestReconcile_VeleroBackupThatStartsIsNotDropped(t *testing.T) {
	c := newVeleroCleanupClient(t, &interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			live := &velerov1.Backup{}
			if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
				return err
			}
			live.Status.Phase = velerov1.BackupPhaseInProgress
			if err := cl.Update(ctx, live); err != nil {
				return err
			}
			return cl.Delete(ctx, obj, opts...)
		},
	}, veleroCleanupJob(backupsv1alpha1.BackupJobPhaseFailed), ownedVeleroBackup(failedVeleroBackup, velerov1.BackupPhaseNew))
	r := &BackupJobReconciler{Client: c, Interface: snapshotDynamic(snapshotTestScheme()), Recorder: record.NewFakeRecorder(16)}
	res, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(veleroCleanupJob(""))})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: veleroNamespace, Name: failedVeleroBackup}, &velerov1.Backup{}); err != nil {
		t.Fatalf("the started Velero Backup was deleted: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Error("no requeue, want the started Backup checked again")
	}
}
