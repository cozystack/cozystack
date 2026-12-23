// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbtypes"
)

// newOverdueMariaDBRestore is a RestoreJob past its deadline whose operator
// Restore rj-xxxxx still runs, with the Job and the pod of the import.
func newOverdueMariaDBRestore(t *testing.T) (*mariadbRestoreFixture, *batchv1.Job, *corev1.Pod) {
	t.Helper()
	return newOverdueMariaDBRestoreMarked(t, true)
}

// newOverdueMariaDBRestoreMarked leaves the UID of the RestoreJob out when
// marked is false, as an import started before it was recorded has it.
func newOverdueMariaDBRestoreMarked(t *testing.T, marked bool) (*mariadbRestoreFixture, *batchv1.Job, *corev1.Pod) {
	t.Helper()
	isController := true
	restore := &mariadbtypes.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-xxxxx", UID: "restore-uid",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      "rj",
				backupsv1alpha1.OwningJobNamespaceLabel: "tenant",
			},
		},
		Status: mariadbtypes.RestoreStatus{Conditions: []metav1.Condition{{
			Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse,
			Reason: mariadbtypes.ConditionReasonJobRunning, Message: "Running",
		}}},
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant", Name: "rj-xxxxx", Labels: map[string]string{},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: mariadbtypes.GroupVersion.String(), Kind: "Restore", Name: "rj-xxxxx", UID: "restore-uid", Controller: &isController}},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj-xxxxx-abc", Labels: map[string]string{"job-name": "rj-xxxxx"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if marked {
		for _, o := range []client.Object{restore, job, pod} {
			o.GetLabels()[mariadbRestoreJobUIDLabel] = "rj-uid"
		}
	}
	f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), &fakeS3Lister{objects: []s3ObjectInfo{
		{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)},
	}}, s3CredsSecret("tenant", "creds"), restore, job, pod)
	long := metav1.NewTime(time.Now().Add(-mariadbDefaultRestoreDeadline - time.Minute))
	f.rj.Status.StartedAt = &long
	if err := f.c.Status().Update(context.Background(), f.rj); err != nil {
		t.Fatalf("age the RestoreJob: %v", err)
	}
	return f, job, pod
}

// poll reconciles the RestoreJob as the API server has it, like Reconcile.
func (f *mariadbRestoreFixture) poll(t *testing.T) error {
	t.Helper()
	f.rj = &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "rj"}, f.rj); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	_, err := f.r.reconcileMariaDBRestore(context.Background(), f.rj, f.backup)
	return err
}

// wantStopping asserts the RestoreJob still holds its application, saying
// that the import is being stopped.
func (f *mariadbRestoreFixture) wantStopping(t *testing.T, when string) {
	t.Helper()
	cond := apimeta.FindStatusCondition(f.rj.Status.Conditions, "Ready")
	if f.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning || cond == nil || cond.Reason != "RestoreStopping" {
		t.Fatalf("%s: phase = %q, Ready = %+v; want Running, False/RestoreStopping", when, f.rj.Status.Phase, cond)
	}
	second := f.rj.DeepCopy()
	second.ObjectMeta = metav1.ObjectMeta{Namespace: "tenant", Name: "rj2"}
	second.Status = backupsv1alpha1.RestoreJobStatus{}
	if ahead, err := restoreAhead(context.Background(), f.c, f.c, second); err != nil || ahead != "rj" {
		t.Fatalf("%s: restoreAhead of a second RestoreJob = %q, %v; want rj", when, ahead, err)
	}
}

// An import left running under a failed RestoreJob would write into a
// database that the next restore or backup may already use.
func TestReconcileMariaDBRestore_DeadlineStopsTheImport(t *testing.T) {
	for _, marked := range []bool{true, false} {
		t.Run(map[bool]string{true: "marked with the UID", false: "started before the UID was recorded"}[marked], func(t *testing.T) {
			testDeadlineStopsTheImport(t, marked)
		})
	}
}

func testDeadlineStopsTheImport(t *testing.T, marked bool) {
	ctx := context.Background()
	f, job, pod := newOverdueMariaDBRestoreMarked(t, marked)

	step := func(when string) {
		t.Helper()
		if err := f.poll(t); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		f.wantStopping(t, when)
		if got := f.restores(t); len(got) != 0 {
			t.Fatalf("%s: %d operator Restores; want the running one deleted and no other created", when, len(got))
		}
	}
	step("at the deadline")
	step("while the Job exists")
	if err := f.c.Delete(ctx, job); err != nil {
		t.Fatal(err)
	}
	step("while the pod runs")

	if err := f.c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	f.wantFailed(t, "rj-xxxxx", "did not complete within 30m0s", "JobRunning", "restoreTimeoutSeconds", "partly restored")
}

func TestReconcileMariaDBRestore_DeadlineIgnoresFinishedPods(t *testing.T) {
	ctx := context.Background()
	f, job, pod := newOverdueMariaDBRestore(t)
	pod.Status.Phase = corev1.PodFailed
	if err := f.c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.poll(t); err != nil {
			t.Fatal(err)
		}
	}
	// The Job can still start another pod.
	f.wantStopping(t, "with the Job left and its pod finished")

	if err := f.c.Delete(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	f.wantFailed(t, "partly restored")
}

// The pod that held the import up is deleted with it, so what it was stuck
// on has to be in the message.
func TestReconcileMariaDBRestore_DeadlineNamesTheStuckPod(t *testing.T) {
	ctx := context.Background()
	f, job, pod := newOverdueMariaDBRestore(t)
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available",
	}}}
	if err := f.c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	for _, o := range []client.Object{job, pod} {
		if err := f.c.Delete(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	f.wantFailed(t, "0/3 nodes are available")
}

// The target can go away under a running import. The RestoreJob then waits
// for its own Restore, not for the target, and still stops it.
func TestReconcileMariaDBRestore_DeadlineWithTheTargetGone(t *testing.T) {
	f, _, _ := newOverdueMariaDBRestore(t)
	target := &mariadbtypes.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp("target")}}
	if err := f.c.Delete(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	f.wantStopping(t, "with the target gone")
	if got := f.restores(t); len(got) != 0 {
		t.Errorf("%d operator Restores left; want none", len(got))
	}
}

func TestReconcileMariaDBRestore_CompletesAsItIsStopped(t *testing.T) {
	f, _, _ := newOverdueMariaDBRestore(t)
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			restore := &mariadbtypes.Restore{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), restore); err != nil {
				return err
			}
			o := (&client.DeleteOptions{}).ApplyOptions(opts)
			if o.PropagationPolicy == nil || *o.PropagationPolicy != metav1.DeletePropagationBackground {
				t.Errorf("propagation policy = %v, want Background", o.PropagationPolicy)
			}
			if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != restore.UID || o.Preconditions.ResourceVersion == nil || *o.Preconditions.ResourceVersion != restore.ResourceVersion {
				t.Errorf("delete preconditions = %+v, want the UID and the resourceVersion that were read", o.Preconditions)
			}
			restore.Status.Conditions = []metav1.Condition{mariadbBackupSucceeded(metav1.Now())}
			if err := c.Update(ctx, restore); err != nil {
				return err
			}
			return apierrors.NewConflict(schema.GroupResource{Resource: "restores"}, obj.GetName(), errors.New("changed"))
		},
	})
	for range 2 {
		if err := f.poll(t); err != nil {
			t.Fatal(err)
		}
	}
	if f.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded || f.rj.Status.Message != "" {
		t.Fatalf("phase = %q, message %q; want Succeeded with no failure message", f.rj.Status.Phase, f.rj.Status.Message)
	}
}

func TestReconcileMariaDBRestore_StopFails(t *testing.T) {
	f, _, _ := newOverdueMariaDBRestore(t)
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			return errors.New("restores is forbidden")
		},
	})
	if err := f.poll(t); err == nil {
		t.Fatal("a failed delete was not returned for a retry")
	}
	f.wantStopping(t, "after a failed delete")
	if cond := apimeta.FindStatusCondition(f.rj.Status.Conditions, "Ready"); !strings.Contains(cond.Message, "forbidden") {
		t.Errorf("Ready message %q does not say why the import is not stopped", cond.Message)
	}
}

// deleteRestoreJob deletes the RestoreJob, which its finalizer keeps until
// Reconcile lets it go.
func (f *mariadbRestoreFixture) deleteRestoreJob(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	kind := strategyv1alpha1.GroupVersion.Group
	f.backup = &backupsv1alpha1.Backup{}
	if err := f.c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "src-bk"}, f.backup); err != nil {
		t.Fatal(err)
	}
	f.backup.Spec.StrategyRef = corev1.TypedLocalObjectReference{APIGroup: &kind, Kind: strategyv1alpha1.MariaDBStrategyKind, Name: "s"}
	if err := f.c.Update(ctx, f.backup); err != nil {
		t.Fatal(err)
	}
	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "rj"}, rj); err != nil {
		t.Fatal(err)
	}
	rj.Finalizers = []string{restoreJobFinalizer}
	if err := f.c.Update(ctx, rj); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(ctx, rj); err != nil {
		t.Fatal(err)
	}
}

// reconcileDeleted runs Reconcile on the deleted RestoreJob and reports
// whether it is gone.
func (f *mariadbRestoreFixture) reconcileDeleted(t *testing.T) bool {
	t.Helper()
	ctx := context.Background()
	key := client.ObjectKey{Namespace: "tenant", Name: "rj"}
	res, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	err = f.c.Get(ctx, key, &backupsv1alpha1.RestoreJob{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	if err == nil && res.RequeueAfter == 0 {
		t.Fatal("a held RestoreJob is not requeued")
	}
	return err != nil
}

// A deleted RestoreJob no longer tells anyone that its import still writes,
// so it is kept until the import is gone, whether or not it had begun to
// stop it.
func TestReconcile_DeletedMariaDBRestoreJobStopsTheImport(t *testing.T) {
	ctx := context.Background()
	for _, stopping := range []bool{false, true} {
		t.Run(map[bool]string{false: "while it runs", true: "while it is being stopped"}[stopping], func(t *testing.T) {
			f, job, pod := newOverdueMariaDBRestore(t)
			if stopping {
				if err := f.poll(t); err != nil {
					t.Fatal(err)
				}
			}
			f.deleteRestoreJob(t)
			second := f.rj.DeepCopy()
			second.ObjectMeta = metav1.ObjectMeta{Namespace: "tenant", Name: "rj2"}
			second.Status = backupsv1alpha1.RestoreJobStatus{}
			held := func(when string) {
				t.Helper()
				if ahead, err := restoreAhead(ctx, f.c, f.c, second); err != nil || ahead != "rj" {
					t.Fatalf("%s: restoreAhead of a second RestoreJob = %q, %v; want rj", when, ahead, err)
				}
				if f.reconcileDeleted(t) {
					t.Fatalf("%s: the RestoreJob is gone", when)
				}
				if got := f.restores(t); len(got) != 0 {
					t.Fatalf("%s: %d operator Restores left; want none", when, len(got))
				}
			}
			held("with the import running")
			held("with the Job left")
			if err := f.c.Delete(ctx, job); err != nil {
				t.Fatal(err)
			}
			held("with the pod left")
			if err := f.c.Delete(ctx, pod); err != nil {
				t.Fatal(err)
			}
			if !f.reconcileDeleted(t) {
				t.Fatal("the RestoreJob is kept after its import is gone")
			}
		})
	}
}

func TestReconcile_DeletedMariaDBRestoreJobWithNoImport(t *testing.T) {
	ctx := context.Background()
	t.Run("completed", func(t *testing.T) {
		f, _, _ := newOverdueMariaDBRestore(t)
		restore := &f.restores(t)[0]
		restore.Status.Conditions = []metav1.Condition{mariadbBackupSucceeded(metav1.Now())}
		if err := f.c.Update(ctx, restore); err != nil {
			t.Fatal(err)
		}
		f.deleteRestoreJob(t)
		if !f.reconcileDeleted(t) || len(f.restores(t)) != 1 {
			t.Fatal("want the RestoreJob gone and its completed Restore kept")
		}
	})
	t.Run("never started", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{})
		f.rj.Status = backupsv1alpha1.RestoreJobStatus{}
		if err := f.c.Status().Update(ctx, f.rj); err != nil {
			t.Fatal(err)
		}
		f.deleteRestoreJob(t)
		second := f.rj.DeepCopy()
		second.ObjectMeta = metav1.ObjectMeta{Namespace: "tenant", Name: "rj2"}
		if ahead, err := restoreAhead(ctx, f.c, f.c, second); err != nil || ahead != "" {
			t.Fatalf("restoreAhead of a second RestoreJob = %q, %v; want none", ahead, err)
		}
		if !f.reconcileDeleted(t) {
			t.Fatal("the RestoreJob is kept with no import to stop")
		}
	})
}

// A cache that trails the API server must not make a pod look gone.
func TestReconcileMariaDBRestore_StopReadsPastTheCache(t *testing.T) {
	for _, left := range []string{"Job", "pod"} {
		t.Run(left, func(t *testing.T) {
			f, job, pod := newOverdueMariaDBRestore(t)
			if err := f.poll(t); err != nil {
				t.Fatal(err)
			}
			gone := client.Object(job)
			if left == "Job" {
				gone = pod
			}
			if err := f.c.Delete(context.Background(), gone); err != nil {
				t.Fatal(err)
			}
			f.r.APIReader = f.c
			f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					switch list.(type) {
					case *corev1.PodList, *batchv1.JobList:
						return nil
					}
					return c.List(ctx, list, opts...)
				},
			})
			if err := f.poll(t); err != nil {
				t.Fatal(err)
			}
			f.wantStopping(t, "with the "+left+" missing from the cache")
		})
	}
}

func (f *mariadbRestoreFixture) stored(t *testing.T) *backupsv1alpha1.RestoreJob {
	t.Helper()
	rj := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "rj"}, rj); err != nil {
		t.Fatal(err)
	}
	return rj
}

// Every write of the RestoreJob queues it again at once, so a delete that
// keeps failing must not write the same status twice: the retry would lose
// its backoff.
func TestMariaDBRestoreStop_RepeatedFailureWritesNothing(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		t.Run(map[bool]string{false: "at the deadline", true: "on deletion"}[deleted], func(t *testing.T) {
			f, _, _ := newOverdueMariaDBRestore(t)
			if deleted {
				f.deleteRestoreJob(t)
			}
			f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					return errors.New("restores is forbidden")
				},
			})
			pass := func() string {
				t.Helper()
				var err error
				if deleted {
					_, err = f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "tenant", Name: "rj"}})
				} else {
					err = f.poll(t)
				}
				if err == nil {
					t.Fatal("a failed delete was not returned for a retry")
				}
				rj := f.stored(t)
				cond := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready")
				if cond == nil || cond.Reason != "RestoreStopping" || !strings.Contains(cond.Message, "forbidden") {
					t.Fatalf("Ready = %+v, want RestoreStopping with the cause", cond)
				}
				return rj.ResourceVersion
			}
			if first, second := pass(), pass(); first != second {
				t.Errorf("the second failure wrote the RestoreJob: resourceVersion %s, then %s", first, second)
			}
		})
	}
}

func TestReconcile_DeletedMariaDBRestoreJobSaysWhatItWaitsFor(t *testing.T) {
	f, job, _ := newOverdueMariaDBRestore(t)
	f.deleteRestoreJob(t)
	if err := f.c.Delete(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if f.reconcileDeleted(t) {
			t.Fatal("the RestoreJob is gone with its pod left")
		}
	}
	cond := apimeta.FindStatusCondition(f.stored(t).Status.Conditions, "Ready")
	if cond == nil || cond.Reason != "RestoreStopping" || !strings.Contains(cond.Message, "rj-xxxxx-abc") {
		t.Fatalf("Ready = %+v, want RestoreStopping naming the pod", cond)
	}
}

func TestReconcile_DeletedMariaDBRestoreJobRelease(t *testing.T) {
	ctx := context.Background()
	key := client.ObjectKey{Namespace: "tenant", Name: "rj"}

	// A client that has mapped the kind before the CRDs were removed gets the
	// API server's 404 instead.
	for name, missing := range map[string]error{
		"no operator CRDs":      &apimeta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "k8s.mariadb.com", Kind: "Restore"}},
		"operator CRDs removed": apierrors.NewNotFound(schema.GroupResource{Group: "k8s.mariadb.com", Resource: "restores"}, ""),
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _ := newOverdueMariaDBRestore(t)
			f.deleteRestoreJob(t)
			f.r.APIReader = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*mariadbtypes.RestoreList); ok {
						return missing
					}
					return c.List(ctx, list, opts...)
				},
			})
			if !f.reconcileDeleted(t) {
				t.Fatal("the RestoreJob is kept on a cluster that cannot run an import")
			}
		})
	}

	t.Run("Backup gone", func(t *testing.T) {
		f, _, _ := newOverdueMariaDBRestore(t)
		f.deleteRestoreJob(t)
		if err := f.c.Delete(ctx, f.backup); err != nil {
			t.Fatal(err)
		}
		if !f.reconcileDeleted(t) {
			t.Fatal("a Backup that is gone holds the RestoreJob")
		}
	})

	t.Run("Backup unreadable", func(t *testing.T) {
		f, _, _ := newOverdueMariaDBRestore(t)
		f.deleteRestoreJob(t)
		f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*backupsv1alpha1.Backup); ok {
					return errors.New("timeout")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		if _, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err == nil {
			t.Fatal("a failed read of the Backup was not returned for a retry")
		}
		f.stored(t)
	})
}

// The name of a failed RestoreJob that never had an import must not tie it to
// the pod of a BackupJob with that name.
func TestReconcile_DeletedFailedMariaDBRestoreJobIgnoresForeignPods(t *testing.T) {
	f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{}, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj-aaaaa-p", Labels: map[string]string{"job-name": "rj-aaaaa"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	})
	if _, err := f.r.markRestoreJobFailed(context.Background(), f.rj, "refused"); err != nil {
		t.Fatal(err)
	}
	f.deleteRestoreJob(t)
	if !f.reconcileDeleted(t) {
		t.Fatal("the RestoreJob waits for the pod of another run")
	}
}

// Releasing the application on a failed read would let the next restore run
// beside an import nobody could see.
func TestReconcileMariaDBRestore_StopRetriesFailedReads(t *testing.T) {
	for _, kind := range []string{"Jobs", "pods"} {
		t.Run(kind, func(t *testing.T) {
			f, job, pod := newOverdueMariaDBRestore(t)
			if err := f.poll(t); err != nil {
				t.Fatal(err)
			}
			for _, o := range []client.Object{job, pod} {
				if err := f.c.Delete(context.Background(), o); err != nil {
					t.Fatal(err)
				}
			}
			f.r.APIReader = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					_, isJobs := list.(*batchv1.JobList)
					_, isPods := list.(*corev1.PodList)
					if isJobs && kind == "Jobs" || isPods && kind == "pods" {
						return errors.New("timeout")
					}
					return c.List(ctx, list, opts...)
				},
			})
			if err := f.poll(t); err == nil {
				t.Fatal("the failed read was not returned for a retry")
			}
			f.wantStopping(t, "after the failed read")
		})
	}
}

// Somebody else can delete the operator Restore. The RestoreJob then starts
// over, but not beside the pod of the first import.
func TestReconcileMariaDBRestore_RestoreDeletedByHand(t *testing.T) {
	ctx := context.Background()
	f, job, pod := newOverdueMariaDBRestore(t)
	now := metav1.Now()
	f.rj.Status.StartedAt = &now
	if err := f.c.Status().Update(ctx, f.rj); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(ctx, &f.restores(t)[0]); err != nil {
		t.Fatal(err)
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	f.wantStopping(t, "with the first import left")
	for _, o := range []client.Object{job, pod} {
		if err := f.c.Delete(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.poll(t); err != nil {
		t.Fatal(err)
	}
	f.wantRestore(t, mdbRestoreTime)
	if got := f.restores(t)[0].Spec.InheritMetadata; got == nil || got.Labels[mariadbRestoreJobUIDLabel] != "rj-uid" {
		t.Errorf("inheritMetadata = %+v, want the UID of the RestoreJob for the Job and the pods", got)
	}
}

func TestMariaDBImportLeft(t *testing.T) {
	isController := true
	job := func(name, kind, uid string, done batchv1.JobConditionType) client.Object {
		j := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: name, Labels: map[string]string{},
			OwnerReferences: []metav1.OwnerReference{{Kind: kind, Name: name, Controller: &isController}}}}
		if uid != "" {
			j.Labels[mariadbRestoreJobUIDLabel] = uid
		}
		if done != "" {
			j.Status.Conditions = []batchv1.JobCondition{{Type: done, Status: corev1.ConditionTrue}}
		}
		return j
	}
	pod := func(jobName, uid string, phase corev1.PodPhase) client.Object {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: jobName + "-p", Labels: map[string]string{"job-name": jobName}}, Status: corev1.PodStatus{Phase: phase}}
		if uid != "" {
			p.Labels[mariadbRestoreJobUIDLabel] = uid
		}
		return p
	}
	long := strings.Repeat("r", 60)
	for _, tc := range []struct {
		name    string
		rj      string
		stopped bool
		obj     client.Object
		want    string
	}{
		{"own Job", "rj", false, job("rj-aaaaa", "Restore", "uid", ""), "Job rj-aaaaa"},
		{"own Job completed", "rj", false, job("rj-aaaaa", "Restore", "uid", batchv1.JobComplete), ""},
		{"own Job failed", "rj", false, job("rj-aaaaa", "Restore", "uid", batchv1.JobFailed), ""},
		{"own pod pending", "rj", false, pod("rj-aaaaa", "uid", corev1.PodPending), "pod rj-aaaaa-p"},
		{"own pod succeeded", "rj", false, pod("rj-aaaaa", "uid", corev1.PodSucceeded), ""},
		{"own pod failed", "rj", false, pod("rj-aaaaa", "uid", corev1.PodFailed), ""},
		{"Job of an earlier RestoreJob with the name", "rj", true, job("rj-aaaaa", "Restore", "old", ""), ""},
		{"unmarked Job after a stop", "rj", true, job("rj-aaaaa", "Restore", "", ""), "Job rj-aaaaa"},
		{"unmarked Job of a Backup", "rj", true, job("rj-aaaaa", "Backup", "", ""), ""},
		{"unmarked pod after a stop", "rj", true, pod("rj-aaaaa", "", corev1.PodRunning), "pod rj-aaaaa-p"},
		{"unmarked pod with nothing stopped", "rj", false, pod("rj-aaaaa", "", corev1.PodRunning), ""},
		{"unmarked pod of another RestoreJob", "rj", true, pod("rj-2-aaaaa", "", corev1.PodRunning), ""},
		{"unmarked pod of a RestoreJob with a name as long", "rj", true, pod("db-aaaaa", "", corev1.PodRunning), ""},
		{"unmarked pod of a long name", long, true, pod(long[:58]+"aaaaa", "", corev1.PodRunning), "pod " + long[:58] + "aaaaa-p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newMariaDBStrategyTestClient(t, tc.obj)
			rj := &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: tc.rj, UID: "uid"}}
			if tc.stopped {
				rj.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: mariadbReasonRestoreStopping}}
			}
			got, err := (&RestoreJobReconciler{Client: c}).mariadbImportLeft(context.Background(), rj)
			if err != nil || got != tc.want {
				t.Fatalf("mariadbImportLeft = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
