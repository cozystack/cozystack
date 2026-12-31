package backupcontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
)

// boundVeleroBackup is a Velero Backup created and, when started is set,
// started that long before now.
func boundVeleroBackup(phase velerov1.BackupPhase, now time.Time, created, started, itemTimeout time.Duration) *velerov1.Backup {
	vb := ownedVeleroBackup(failedVeleroBackup, phase)
	vb.CreationTimestamp = metav1.NewTime(now.Add(-created))
	vb.Spec.ItemOperationTimeout = metav1.Duration{Duration: itemTimeout}
	if started != 0 {
		at := metav1.NewTime(now.Add(-started))
		vb.Status.StartTimestamp = &at
	}
	return vb
}

// TestReconcileVelero_UnfinishedBackupIsBounded: a Velero Backup that never
// starts, or never ends, fails the BackupJob, and one that is merely slow does
// not: Velero itself gives the item operations itemOperationTimeout.
func TestReconcileVelero_UnfinishedBackupIsBounded(t *testing.T) {
	const c, m = veleroBackupCeiling, time.Minute
	for _, tc := range []struct {
		name                          string
		phase                         velerov1.BackupPhase
		created, started, itemTimeout time.Duration
		want                          []string
	}{
		{name: "no phase, within", phase: "", created: c - m},
		{name: "no phase, past", phase: "", created: c + m, want: []string{"did not start", c.String(), "phase New"}},
		{name: "New, past", phase: velerov1.BackupPhaseNew, created: c + m, itemTimeout: c, want: []string{"did not start", c.String(), "New"}},
		{name: "Queued, past", phase: velerov1.BackupPhaseQueued, created: c + m, want: []string{"did not start", "Queued"}},
		{name: "InProgress after a long queue", phase: velerov1.BackupPhaseInProgress, created: 3 * c, started: c - m},
		{name: "item operations still allowed", phase: velerov1.BackupPhaseWaitingForPluginOperations, created: 2 * c, started: 2*c - m, itemTimeout: c},
		{name: "item operations overrun", phase: velerov1.BackupPhaseWaitingForPluginOperations, created: 2*c + m, started: 2*c + m, itemTimeout: c, want: []string{"did not finish", (2 * c).String(), "WaitingForPluginOperations"}},
		{name: "InProgress, past", phase: velerov1.BackupPhaseInProgress, created: 5*c + m, started: 5*c + m, itemTimeout: 4 * c, want: []string{"did not finish", (5 * c).String(), "InProgress"}},
		{name: "failed long ago keeps its own reason", phase: velerov1.BackupPhasePartiallyFailed, created: 5 * c, started: 5 * c, want: []string{"failed with phase PartiallyFailed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			job := veleroCleanupJob(backupsv1alpha1.BackupJobPhaseRunning)
			started := metav1.NewTime(now.Add(-10 * c))
			job.Status.StartedAt = &started
			cl := newVeleroCleanupClient(t, nil, job, boundVeleroBackup(tc.phase, now, tc.created, tc.started, tc.itemTimeout),
				&strategyv1alpha1.Velero{ObjectMeta: metav1.ObjectMeta{Name: "s"}})
			r := &BackupJobReconciler{Client: cl, Recorder: record.NewFakeRecorder(16), now: func() time.Time { return now }}
			ctx := context.Background()
			if err := cl.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
				t.Fatalf("get BackupJob: %v", err)
			}
			res, err := r.reconcileVelero(ctx, job, &ResolvedBackupConfig{StrategyRef: corev1.TypedLocalObjectReference{Kind: "Velero", Name: "s"}})
			if err != nil {
				t.Fatalf("reconcileVelero: %v", err)
			}
			if tc.want == nil {
				if job.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning || res.RequeueAfter == 0 {
					t.Fatalf("phase = %q (%s), result = %+v, want Running and a requeue", job.Status.Phase, job.Status.Message, res)
				}
				return
			}
			if job.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
				t.Fatalf("phase = %q, want Failed", job.Status.Phase)
			}
			for _, want := range tc.want {
				if !strings.Contains(job.Status.Message, want) {
					t.Errorf("message %q does not mention %q", job.Status.Message, want)
				}
			}
		})
	}
}

// TestReconcileKubernetes_UnfinishedVeleroBackupIsBounded: the Kubernetes
// driver ends the run too, and discards the etcd dump nothing will restore.
func TestReconcileKubernetes_UnfinishedVeleroBackupIsBounded(t *testing.T) {
	ctx := context.Background()
	bj := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: k8sTestNS, Name: "bj3"},
		Spec: backupsv1alpha1.BackupJobSpec{ApplicationRef: corev1.TypedLocalObjectReference{
			APIGroup: new(backupsv1alpha1.DefaultApplicationAPIGroup), Kind: kubernetesAppKind, Name: k8sTestApp,
		}},
	}
	env := newKubernetesTestEnv(t, bj)
	got := &backupsv1alpha1.BackupJob{}
	step := func() {
		t.Helper()
		if err := env.client.Get(ctx, client.ObjectKeyFromObject(bj), got); err != nil {
			t.Fatal(err)
		}
		if _, err := env.backup.reconcileKubernetes(ctx, got, k8sResolved()); err != nil {
			t.Fatal(err)
		}
		if err := env.client.Get(ctx, client.ObjectKeyFromObject(bj), got); err != nil {
			t.Fatal(err)
		}
	}
	step()
	step()
	step()
	dump := &batchv1.Job{}
	if err := env.client.Get(ctx, client.ObjectKey{Namespace: k8sTestNS, Name: "bj3-backup"}, dump); err != nil {
		t.Fatal(err)
	}
	dump.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := env.client.Status().Update(ctx, dump); err != nil {
		t.Fatal(err)
	}
	step()
	vbs := &velerov1.BackupList{}
	if err := env.client.List(ctx, vbs, client.MatchingLabels{backupsv1alpha1.OwningJobNameLabel: "bj3"}); err != nil || len(vbs.Items) != 1 {
		t.Fatalf("Velero Backups: %d %v", len(vbs.Items), err)
	}
	vb := &vbs.Items[0]
	limit := veleroBackupCeiling + vb.Spec.ItemOperationTimeout.Duration
	start := func(ago time.Duration) {
		t.Helper()
		at := metav1.NewTime(time.Now().Add(-ago))
		vb.Status.Phase, vb.Status.StartTimestamp = velerov1.BackupPhaseInProgress, &at
		if err := env.client.Update(ctx, vb); err != nil {
			t.Fatal(err)
		}
	}
	start(limit - time.Minute)
	step()
	if got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
		t.Fatalf("phase = %q (%s), want Running within the bound", got.Status.Phase, got.Status.Message)
	}
	start(limit + time.Minute)
	step()
	if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(got.Status.Message, "did not finish") {
		t.Fatalf("phase = %q (%s), want Failed past the bound", got.Status.Phase, got.Status.Message)
	}
	if err := env.client.Get(ctx, client.ObjectKey{Namespace: k8sTestNS, Name: "bj3-discard"}, &batchv1.Job{}); err != nil {
		t.Fatalf("the etcd dump is not scheduled for deletion: %v", err)
	}
}

// TestReconcileKubernetes_DiscardedDumpIsNeverPublished: once the deletion of
// the etcd dump may have been scheduled, a run whose Failed status was lost
// still fails, even if Velero has completed its Backup or could now create it.
// Nothing is deleted until that decision is stored.
func TestReconcileKubernetes_DiscardedDumpIsNeverPublished(t *testing.T) {
	for _, tc := range []struct {
		name string
		// cause makes the first pass give up, and recover undoes it.
		cause, recover func(t *testing.T, env *kubernetesTestEnv, refuseCreate *bool)
		want           string
	}{
		{
			name: "Velero completes the overdue Backup",
			cause: func(t *testing.T, env *kubernetesTestEnv, _ *bool) {
				setKubernetesVeleroPhase(t, env, "bj4", velerov1.BackupPhaseInProgress, 1000*time.Hour)
			},
			recover: func(t *testing.T, env *kubernetesTestEnv, _ *bool) {
				setKubernetesVeleroPhase(t, env, "bj4", velerov1.BackupPhaseCompleted, 1000*time.Hour)
			},
			want: "did not finish",
		},
		{
			name:    "the Velero Backup can be created again",
			cause:   func(_ *testing.T, _ *kubernetesTestEnv, refuse *bool) { *refuse = true },
			recover: func(_ *testing.T, _ *kubernetesTestEnv, refuse *bool) { *refuse = false },
			want:    "failed to create Velero Backup",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			bj := &backupsv1alpha1.BackupJob{
				ObjectMeta: metav1.ObjectMeta{Namespace: k8sTestNS, Name: "bj4"},
				Spec: backupsv1alpha1.BackupJobSpec{ApplicationRef: corev1.TypedLocalObjectReference{
					APIGroup: new(backupsv1alpha1.DefaultApplicationAPIGroup), Kind: kubernetesAppKind, Name: k8sTestApp,
				}},
			}
			env := newKubernetesTestEnv(t, bj)
			var refuseCreate, loseAll, loseFailed bool
			env.backup.Client = interceptor.NewClient(env.client.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*velerov1.Backup); ok && refuseCreate {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "backups"}, obj.GetName(), nil)
					}
					return cl.Create(ctx, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if j, ok := obj.(*backupsv1alpha1.BackupJob); ok && (loseAll || loseFailed && j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed) {
						return apierrors.NewConflict(schema.GroupResource{Resource: "backupjobs"}, obj.GetName(), nil)
					}
					return cl.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			got := &backupsv1alpha1.BackupJob{}
			step := func() error {
				t.Helper()
				if err := env.client.Get(ctx, client.ObjectKeyFromObject(bj), got); err != nil {
					t.Fatal(err)
				}
				_, err := env.backup.reconcileKubernetes(ctx, got, k8sResolved())
				if gerr := env.client.Get(ctx, client.ObjectKeyFromObject(bj), got); gerr != nil {
					t.Fatal(gerr)
				}
				return err
			}
			for range 3 {
				if err := step(); err != nil {
					t.Fatal(err)
				}
			}
			dump := &batchv1.Job{}
			if err := env.client.Get(ctx, client.ObjectKey{Namespace: k8sTestNS, Name: "bj4-backup"}, dump); err != nil {
				t.Fatal(err)
			}
			dump.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if err := env.client.Status().Update(ctx, dump); err != nil {
				t.Fatal(err)
			}
			refuseCreate = tc.want == "failed to create Velero Backup"
			if !refuseCreate {
				if err := step(); err != nil {
					t.Fatal(err)
				}
			}
			tc.cause(t, env, &refuseCreate)
			discard := client.ObjectKey{Namespace: k8sTestNS, Name: "bj4-discard"}
			loseAll = true
			if err := step(); !apierrors.IsConflict(err) {
				t.Fatalf("error = %v, want the decision not stored", err)
			}
			if err := env.client.Get(ctx, discard, &batchv1.Job{}); !apierrors.IsNotFound(err) {
				t.Fatalf("discard Job lookup = %v, want none before the decision is stored", err)
			}
			loseAll, loseFailed = false, true
			if err := step(); !apierrors.IsConflict(err) || got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
				t.Fatalf("phase = %q, error = %v, want the Failed write lost", got.Status.Phase, err)
			}
			if err := env.client.Get(ctx, discard, &batchv1.Job{}); err != nil {
				t.Fatalf("the etcd dump is not scheduled for deletion: %v", err)
			}

			loseFailed = false
			tc.recover(t, env, &refuseCreate)
			if err := step(); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(got.Status.Message, tc.want) {
				t.Fatalf("phase = %q (%s), want Failed with %q", got.Status.Phase, got.Status.Message, tc.want)
			}
			artifacts := &backupsv1alpha1.BackupList{}
			if err := env.client.List(ctx, artifacts, client.InNamespace(k8sTestNS)); err != nil {
				t.Fatal(err)
			}
			if len(artifacts.Items) != 0 || got.Status.BackupRef != nil {
				t.Fatalf("published %d Backup(s) of a dump that is being deleted", len(artifacts.Items))
			}
		})
	}
}

func setKubernetesVeleroPhase(t *testing.T, env *kubernetesTestEnv, job string, phase velerov1.BackupPhase, startedAgo time.Duration) {
	t.Helper()
	ctx := context.Background()
	vbs := &velerov1.BackupList{}
	if err := env.client.List(ctx, vbs, client.MatchingLabels{backupsv1alpha1.OwningJobNameLabel: job}); err != nil || len(vbs.Items) != 1 {
		t.Fatalf("Velero Backups: %d %v", len(vbs.Items), err)
	}
	at := metav1.NewTime(time.Now().Add(-startedAgo))
	vbs.Items[0].Status.Phase, vbs.Items[0].Status.StartTimestamp = phase, &at
	if err := env.client.Update(ctx, &vbs.Items[0]); err != nil {
		t.Fatal(err)
	}
}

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
