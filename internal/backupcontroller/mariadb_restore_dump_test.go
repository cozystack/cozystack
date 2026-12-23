// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbapp"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbtypes"
)

// The source run of the restore fixture: operator Backup op-bk of
// application src, alive from mdbRestoreT0 to mdbRestoreT0+40s, writing
// under tenant/src/ with mdbRestoreDump as its dump.
var mdbRestoreT0 = time.Date(2026, 10, 21, 10, 0, 0, 0, time.UTC)

const (
	mdbRestorePrefix = "tenant/src/"
	mdbRestoreDump   = "backup.2026-10-21T10:00:05Z.gzip.sql"
	mdbRestoreTime   = "2026-10-21T10:00:05Z"
	mdbNewerDump     = "backup.2026-10-21T11:00:05Z.gzip.sql"
)

type mariadbRestoreFixture struct {
	c      client.Client
	r      *RestoreJobReconciler
	rj     *backupsv1alpha1.RestoreJob
	backup *backupsv1alpha1.Backup
	src    *mariadbtypes.Backup
	lister *fakeS3Lister
	events *record.FakeRecorder
}

// newMariaDBRestoreFixture seeds a RestoreJob of Backup src-bk, whose
// driverMetadata is driverMD plus the operator Backup's name, into the
// existing application target. extra objects are seeded too.
func newMariaDBRestoreFixture(t *testing.T, driverMD map[string]string, lister *fakeS3Lister, extra ...client.Object) *mariadbRestoreFixture {
	t.Helper()
	apps := mariadbapp.GroupName
	s3 := newRenderedMariaDBTemplate().Storage.S3
	s3.Prefix = "tenant/src"
	src := operatorBackupStoringTo(t, s3, mdbRestoreT0)
	src.Status.Conditions = []metav1.Condition{mariadbBackupSucceeded(metav1.NewTime(mdbRestoreT0.Add(40 * time.Second)))}

	md := map[string]string{mariadbBackupNameKey: src.Name}
	for k, v := range driverMD {
		md[k] = v
	}
	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "src-bk"},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "src", APIGroup: &apps},
			TakenAt:        metav1.NewTime(mdbRestoreT0.Add(40 * time.Second)),
			DriverMetadata: md,
		},
	}
	started := metav1.Now()
	rj := &backupsv1alpha1.RestoreJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj", UID: "rj-uid"},
		Spec: backupsv1alpha1.RestoreJobSpec{
			BackupRef:            corev1.LocalObjectReference{Name: backup.Name},
			TargetApplicationRef: &corev1.TypedLocalObjectReference{Kind: "MariaDB", Name: "target", APIGroup: &apps},
		},
		Status: backupsv1alpha1.RestoreJobStatus{StartedAt: &started, Phase: backupsv1alpha1.RestoreJobPhaseRunning},
	}
	target := &mariadbtypes.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp("target")}}
	objs := append([]client.Object{src, backup, rj, target}, extra...)
	c := newMariaDBStrategyTestClient(t, objs...)
	fetched := &backupsv1alpha1.RestoreJob{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(rj), fetched); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	events := record.NewFakeRecorder(10)
	return &mariadbRestoreFixture{
		c:      c,
		rj:     fetched,
		backup: backup,
		src:    src,
		lister: lister,
		events: events,
		r: &RestoreJobReconciler{
			Client:   c,
			Recorder: events,
			newS3ObjectLister: func(conn s3Connection) (s3ObjectLister, error) {
				lister.conn = conn
				return lister, nil
			},
		},
	}
}

func (f *mariadbRestoreFixture) reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	res, err := f.r.reconcileMariaDBRestore(context.Background(), f.rj, f.backup)
	if err != nil {
		t.Fatalf("reconcileMariaDBRestore: %v", err)
	}
	return res
}

func (f *mariadbRestoreFixture) restores(t *testing.T) []mariadbtypes.Restore {
	t.Helper()
	list := &mariadbtypes.RestoreList{}
	if err := f.c.List(context.Background(), list, client.InNamespace("tenant")); err != nil {
		t.Fatalf("list operator Restores: %v", err)
	}
	return list.Items
}

// wantFailed asserts the RestoreJob failed with a message holding every
// fragment, and that no operator Restore was created.
func (f *mariadbRestoreFixture) wantFailed(t *testing.T, fragments ...string) {
	t.Helper()
	if f.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("phase = %q, want Failed", f.rj.Status.Phase)
	}
	for _, s := range fragments {
		if !strings.Contains(f.rj.Status.Message, s) {
			t.Errorf("message %q does not contain %q", f.rj.Status.Message, s)
		}
	}
	if got := f.restores(t); len(got) != 0 {
		t.Errorf("created %d operator Restores; want none", len(got))
	}
}

// wantWaiting asserts the RestoreJob is kept waiting on the dump check
// with Ready=False saying why, and that no operator Restore was created.
func (f *mariadbRestoreFixture) wantWaiting(t *testing.T, res ctrl.Result, fragments ...string) {
	t.Helper()
	if f.rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		t.Fatalf("RestoreJob failed: %s", f.rj.Status.Message)
	}
	if res.RequeueAfter != mariadbDumpCheckRetryInterval {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, mariadbDumpCheckRetryInterval)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.rj), persisted); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "DumpCheckPending" {
		t.Fatalf("Ready = %+v, want False/DumpCheckPending", cond)
	}
	for _, s := range fragments {
		if !strings.Contains(cond.Message, s) {
			t.Errorf("Ready message %q does not contain %q", cond.Message, s)
		}
	}
	if got := f.restores(t); len(got) != 0 {
		t.Errorf("created %d operator Restores; want none", len(got))
	}
}

// wantRestore asserts exactly one operator Restore of op-bk into target,
// asking for targetTime.
func (f *mariadbRestoreFixture) wantRestore(t *testing.T, targetTime string) {
	t.Helper()
	got := f.restores(t)
	if len(got) != 1 {
		t.Fatalf("created %d operator Restores; want one", len(got))
	}
	spec := got[0].Spec
	if spec.BackupRef == nil || spec.BackupRef.Name != f.src.Name || spec.MariaDBRef.Name != mariadbNameForApp("target") {
		t.Errorf("Restore spec = %+v, want backupRef %s into %s", spec, f.src.Name, mariadbNameForApp("target"))
	}
	if spec.TargetRecoveryTime != targetTime {
		t.Errorf("targetRecoveryTime = %q, want %q", spec.TargetRecoveryTime, targetTime)
	}
}

func recordedDump(name string) map[string]string {
	return map[string]string{mariadbDumpFileKey: name, mariadbDumpTimeKey: mdbRestoreTime}
}

// A Backup being deleted is deleting its dump, so a restore that starts
// now can find it gone once the operator reads it, and the operator then
// restores the nearest other dump. The Backup is read from the API server,
// since the copy the reconcile was handed can predate the delete.
func TestReconcileMariaDBRestore_RefusesABackupBeingDeleted(t *testing.T) {
	creds := s3CredsSecret("tenant", "creds")
	present := func() *fakeS3Lister {
		return &fakeS3Lister{objects: []s3ObjectInfo{{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)}}}
	}
	cases := map[string]map[string]string{"recorded dump": recordedDump(mdbRestoreDump), "legacy Backup": nil}
	for name, md := range cases {
		t.Run(name+", being deleted", func(t *testing.T) {
			f := newMariaDBRestoreFixture(t, md, present(), creds)
			ctx := context.Background()
			live := &backupsv1alpha1.Backup{}
			if err := f.c.Get(ctx, client.ObjectKeyFromObject(f.backup), live); err != nil {
				t.Fatal(err)
			}
			live.Finalizers = []string{backupFinalizer}
			if err := f.c.Update(ctx, live); err != nil {
				t.Fatal(err)
			}
			if err := f.c.Delete(ctx, live); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			f.wantFailed(t, "src-bk", "being deleted")
		})
		t.Run(name+", already gone", func(t *testing.T) {
			f := newMariaDBRestoreFixture(t, md, present(), creds)
			if err := f.c.Delete(context.Background(), f.backup.DeepCopy()); err != nil {
				t.Fatal(err)
			}
			f.reconcile(t)
			f.wantFailed(t, "src-bk", "is gone")
		})
	}
	// The refusal applies only before the operator Restore exists. One
	// created by an earlier reconcile but not yet in the cache must be
	// found and followed, or the RestoreJob fails under a running restore
	// and the cleanup deletes the dump that restore reads.
	t.Run("an operator Restore the cache has not seen yet is followed", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), present(), creds)
		ctx := context.Background()
		live := &backupsv1alpha1.Backup{}
		if err := f.c.Get(ctx, client.ObjectKeyFromObject(f.backup), live); err != nil {
			t.Fatal(err)
		}
		live.Finalizers = []string{backupFinalizer}
		if err := f.c.Update(ctx, live); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Delete(ctx, live); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil || live.DeletionTimestamp.IsZero() {
			t.Fatalf("Backup not left being deleted: %v", err)
		}
		live.ResourceVersion = ""
		apiServer := newMariaDBStrategyTestClient(t, live, &mariadbtypes.Restore{ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-abcde",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      "rj",
				backupsv1alpha1.OwningJobNamespaceLabel: "tenant",
			},
		}})
		f.r.APIReader = apiServer
		f.reconcile(t)
		if f.rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("RestoreJob failed under a running restore: %s", f.rj.Status.Message)
		}
		if got := f.restores(t); len(got) != 0 {
			t.Errorf("created %d operator Restores; want the existing one followed", len(got))
		}
	})
	// A failed lookup says nothing about whether the operator Restore
	// exists, so the RestoreJob must not be failed under one that runs.
	t.Run("an operator Restore lookup that fails is retried", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), present(), creds)
		f.r.APIReader = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*mariadbtypes.RestoreList); ok {
					return errors.New("etcdserver: request timed out")
				}
				return c.List(ctx, list, opts...)
			},
		})
		if _, err := f.r.reconcileMariaDBRestore(context.Background(), f.rj, f.backup); err == nil {
			t.Error("err = nil, want the failed lookup returned for a retry")
		}
		if f.rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("RestoreJob failed on a lookup error: %s", f.rj.Status.Message)
		}
		if got := f.restores(t); len(got) != 0 {
			t.Errorf("created %d operator Restores without knowing whether one exists", len(got))
		}
	})
	t.Run("a Backup that cannot be read keeps the RestoreJob waiting", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), present(), creds)
		f.r.APIReader = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*backupsv1alpha1.Backup); ok {
					return errors.New("apiserver unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		f.wantWaiting(t, f.reconcile(t), "src-bk", "apiserver unavailable")
	})
}

func TestReconcileMariaDBRestore_RecordedDump(t *testing.T) {
	creds := s3CredsSecret("tenant", "creds")

	t.Run("restores the recorded dump by its own timestamp", func(t *testing.T) {
		l := &fakeS3Lister{objects: []s3ObjectInfo{
			{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)},
			{Key: mdbRestorePrefix + mdbNewerDump, LastModified: mdbRestoreT0.Add(time.Hour)},
		}}
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), l, creds)
		f.reconcile(t)
		f.wantRestore(t, mdbRestoreTime)
		if l.bucket != "bkt" || l.prefix != mdbRestorePrefix+mdbRestoreDump || l.conn.AccessKey != "AKID" {
			t.Errorf("checked %s/%s as %q, want bkt/%s%s with the operator Backup's credentials", l.bucket, l.prefix, l.conn.AccessKey, mdbRestorePrefix, mdbRestoreDump)
		}
	})

	t.Run("a recorded dump gone from storage fails the RestoreJob", func(t *testing.T) {
		l := &fakeS3Lister{objects: []s3ObjectInfo{{Key: mdbRestorePrefix + mdbNewerDump, LastModified: mdbRestoreT0.Add(time.Hour)}}}
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), l, creds)
		f.reconcile(t)
		f.wantFailed(t, mdbRestoreDump, "no longer exists in storage", "s3://bkt/"+mdbRestorePrefix)
	})

	t.Run("a storage that cannot be read keeps the RestoreJob waiting", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), &fakeS3Lister{err: errors.New("Access Denied.")}, creds)
		f.wantWaiting(t, f.reconcile(t), mdbRestoreDump, "Access Denied.")
	})

	t.Run("missing credentials keep the RestoreJob waiting", func(t *testing.T) {
		l := &fakeS3Lister{}
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), l)
		f.wantWaiting(t, f.reconcile(t), mdbRestoreDump, "resolve S3 credentials")
		if l.calls != 0 {
			t.Errorf("S3 listed %d times without credentials", l.calls)
		}
	})

	t.Run("a hanging endpoint is given up at the check timeout", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), &fakeS3Lister{}, creds)
		f.r.newS3ObjectLister = func(s3Connection) (s3ObjectLister, error) { return blockingLister{}, nil }
		var res ctrl.Result
		var err error
		withShortDumpCheckTimeout(t, func() { res, err = f.r.reconcileMariaDBRestore(context.Background(), f.rj, f.backup) })
		if err != nil {
			t.Fatalf("reconcileMariaDBRestore: %v", err)
		}
		f.wantWaiting(t, res, mdbRestoreDump, context.DeadlineExceeded.Error())
	})

	t.Run("a storage still unreadable at the deadline fails the RestoreJob with the cause", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), &fakeS3Lister{err: errors.New("Access Denied.")}, creds)
		long := metav1.NewTime(time.Now().Add(-mariadbDefaultRestoreDeadline - time.Minute))
		f.rj.Status.StartedAt = &long
		f.reconcile(t)
		f.wantFailed(t, mdbRestoreDump, "Access Denied.", "gave up after")
	})

	t.Run("a recorded name that is not a dump fails the RestoreJob unchecked", func(t *testing.T) {
		l := &fakeS3Lister{}
		f := newMariaDBRestoreFixture(t, recordedDump("dump.sql"), l, creds)
		f.reconcile(t)
		f.wantFailed(t, `"dump.sql"`)
		if l.calls != 0 {
			t.Errorf("S3 listed %d times for a name that is not a dump", l.calls)
		}
	})

	t.Run("an operator Restore created earlier is followed without a check", func(t *testing.T) {
		l := &fakeS3Lister{err: errors.New("Access Denied.")}
		existing := &mariadbtypes.Restore{ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-abcde",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      "rj",
				backupsv1alpha1.OwningJobNamespaceLabel: "tenant",
			},
		}}
		f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), l, creds, existing)
		res := f.reconcile(t)
		if l.calls != 0 {
			t.Errorf("S3 listed %d times for a RestoreJob whose operator Restore exists", l.calls)
		}
		if f.rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed || res.RequeueAfter != mariadbPollInterval {
			t.Errorf("phase %q, requeue %s; want the existing Restore polled", f.rj.Status.Phase, res.RequeueAfter)
		}
		if got := f.restores(t); len(got) != 1 {
			t.Errorf("%d operator Restores; want only the existing one", len(got))
		}
	})
}

func TestReconcileMariaDBRestore_RunningReplacesTheWaitingReason(t *testing.T) {
	l := &fakeS3Lister{err: errors.New("Access Denied.")}
	f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), l, s3CredsSecret("tenant", "creds"))
	f.wantWaiting(t, f.reconcile(t), "Access Denied.")

	l.err = nil
	l.objects = []s3ObjectInfo{{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)}}
	res := f.reconcile(t)
	f.wantRestore(t, mdbRestoreTime)
	if res.RequeueAfter != mariadbPollInterval {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, mariadbPollInterval)
	}
	persisted := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.rj), persisted); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	cond := apimeta.FindStatusCondition(persisted.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "RestoreRunning" || !strings.Contains(cond.Message, f.restores(t)[0].Name) {
		t.Errorf("Ready = %+v, want False/RestoreRunning naming the operator Restore", cond)
	}

	f.reconcile(t)
	again := &backupsv1alpha1.RestoreJob{}
	if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(f.rj), again); err != nil {
		t.Fatalf("get RestoreJob: %v", err)
	}
	if again.ResourceVersion != persisted.ResourceVersion {
		t.Error("a poll with nothing new wrote the RestoreJob status")
	}
}

// An operator Restore outlives the RestoreJob that fails, so one created
// past the deadline would write into the database of a failed RestoreJob.
func TestReconcileMariaDBRestore_DumpFoundPastTheDeadline(t *testing.T) {
	creds := s3CredsSecret("tenant", "creds")
	for name, md := range map[string]map[string]string{"recorded dump": recordedDump(mdbRestoreDump), "no recorded dump": nil} {
		t.Run(name, func(t *testing.T) {
			l := &fakeS3Lister{objects: []s3ObjectInfo{{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)}}}
			f := newMariaDBRestoreFixture(t, md, l, creds)
			long := metav1.NewTime(time.Now().Add(-mariadbDefaultRestoreDeadline - time.Minute))
			f.rj.Status.StartedAt = &long
			f.reconcile(t)
			f.wantFailed(t, "not started within 30m0s", "spec.options.restoreTimeoutSeconds")
		})
	}

	t.Run("bestEffortDump does not announce a restore", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{}, creds)
		f.rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"bestEffortDump":true}`)}
		long := metav1.NewTime(time.Now().Add(-mariadbDefaultRestoreDeadline - time.Minute))
		f.rj.Status.StartedAt = &long
		f.reconcile(t)
		f.wantFailed(t, "not started within 30m0s")
		if ev := drainEvents(f.events); len(ev) != 0 {
			t.Errorf("events %q; want none for a restore that did not start", ev)
		}
	})
}

// TestReconcileMariaDBRestore_LegacyBackup drives Backups that record no
// dump. One proven to belong to the source run is restored by its
// timestamp. Any other on S3 fails the RestoreJob, since mariadb-operator
// would restore the newest dump under the prefix, which can be another
// run's, unless spec.options.bestEffortDump asks for exactly that.
func TestReconcileMariaDBRestore_LegacyBackup(t *testing.T) {
	creds := s3CredsSecret("tenant", "creds")
	own := s3ObjectInfo{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)}
	newer := s3ObjectInfo{Key: mdbRestorePrefix + mdbNewerDump, LastModified: mdbRestoreT0.Add(time.Hour)}
	second := s3ObjectInfo{Key: mdbRestorePrefix + "backup.2026-10-21T10:00:30Z.gzip.sql", LastModified: mdbRestoreT0.Add(35 * time.Second)}
	bestEffort := &runtime.RawExtension{Raw: []byte(`{"bestEffortDump":true}`)}

	// overlappingRun is a second finished run of the application on the
	// same bucket and prefix, started 20 seconds after the source run, so
	// the source run's dump falls in its lifetime too.
	overlappingRun := func() *mariadbtypes.Backup {
		other := operatorBackupStoringTo(t, newRenderedMariaDBTemplate().Storage.S3, mdbRestoreT0.Add(20*time.Second))
		other.Name = "op-other"
		other.Spec.Storage.S3.Prefix = "tenant/src"
		other.Status.Conditions = []metav1.Condition{mariadbBackupSucceeded(metav1.NewTime(mdbRestoreT0.Add(60 * time.Second)))}
		return other
	}

	t.Run("a dump proven to be the run's own is restored by its timestamp", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{objects: []s3ObjectInfo{own, newer}}, creds)
		f.reconcile(t)
		f.wantRestore(t, mdbRestoreTime)
		if ev := drainEvents(f.events); len(ev) != 0 {
			t.Errorf("events %q; want none for a proven dump", ev)
		}
	})

	wantBestEffort := func(t *testing.T, f *mariadbRestoreFixture, cause string) {
		t.Helper()
		f.wantRestore(t, "")
		ev := drainEvents(f.events)
		if len(ev) != 1 || !strings.HasPrefix(ev[0], "Warning BestEffortDump ") || !strings.Contains(ev[0], cause) || !strings.Contains(ev[0], "src-bk records no dump") {
			t.Errorf("events %q; want one BestEffortDump warning naming the Backup and %q", ev, cause)
		}
	}

	unproven := []struct {
		name   string
		lister func() *fakeS3Lister
		extra  []client.Object
		cause  string
	}{
		{name: "two dumps in the run's lifetime", lister: func() *fakeS3Lister { return &fakeS3Lister{objects: []s3ObjectInfo{own, second, newer}} }, cause: "cannot be told apart"},
		{name: "a dump in the lifetime of an overlapping run", lister: func() *fakeS3Lister { return &fakeS3Lister{objects: []s3ObjectInfo{own, newer}} }, extra: []client.Object{overlappingRun()}, cause: "op-other"},
		{name: "no dump in the run's lifetime", lister: func() *fakeS3Lister { return &fakeS3Lister{objects: []s3ObjectInfo{newer}} }, cause: "no dump in the bucket belongs"},
	}
	for _, tc := range unproven {
		t.Run(tc.name+" fails the RestoreJob", func(t *testing.T) {
			f := newMariaDBRestoreFixture(t, nil, tc.lister(), append([]client.Object{creds}, tc.extra...)...)
			f.reconcile(t)
			f.wantFailed(t, "src-bk records no dump", tc.cause, "s3://bkt/"+mdbRestorePrefix, "spec.options.bestEffortDump=true")
			if ev := drainEvents(f.events); len(ev) != 0 {
				t.Errorf("events %q; want none without bestEffortDump", ev)
			}
		})
		t.Run(tc.name+" with bestEffortDump restores the newest dump with a warning", func(t *testing.T) {
			f := newMariaDBRestoreFixture(t, nil, tc.lister(), append([]client.Object{creds}, tc.extra...)...)
			f.rj.Spec.Options = bestEffort
			f.reconcile(t)
			wantBestEffort(t, f, tc.cause)
		})
	}

	t.Run("a dump an unfinished run may have written fails the RestoreJob", func(t *testing.T) {
		running := overlappingRun()
		running.Status.Conditions = nil
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{objects: []s3ObjectInfo{own}}, creds, running)
		f.reconcile(t)
		f.wantFailed(t, "op-other", "spec.options.bestEffortDump=true")
	})

	t.Run("an unfinished run started after the dump does not contest it", func(t *testing.T) {
		running := overlappingRun()
		running.CreationTimestamp = metav1.NewTime(mdbRestoreT0.Add(10 * time.Minute))
		running.Status.Conditions = nil
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{objects: []s3ObjectInfo{own}}, creds, running)
		f.reconcile(t)
		f.wantRestore(t, mdbRestoreTime)
	})

	t.Run("a run the cache has not seen yet contests the dump", func(t *testing.T) {
		running := overlappingRun()
		running.Status.Conditions = nil
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{objects: []s3ObjectInfo{own}}, creds, running)
		f.r.APIReader = f.c
		f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*mariadbtypes.BackupList); ok {
					return nil
				}
				return c.List(ctx, list, opts...)
			},
		})
		f.reconcile(t)
		f.wantFailed(t, "op-other")
	})

	t.Run("a storage that cannot be read keeps the RestoreJob waiting", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{err: errors.New("Access Denied.")}, creds)
		f.wantWaiting(t, f.reconcile(t), "src-bk records no dump", "Access Denied.", "delete this RestoreJob and create a new one with spec.options.bestEffortDump=true")
		if ev := drainEvents(f.events); len(ev) != 0 {
			t.Errorf("events %q; want none without bestEffortDump", ev)
		}
	})

	t.Run("a storage still unreadable at the deadline fails the RestoreJob with the cause", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{err: errors.New("Access Denied.")}, creds)
		long := metav1.NewTime(time.Now().Add(-mariadbDefaultRestoreDeadline - time.Minute))
		f.rj.Status.StartedAt = &long
		f.reconcile(t)
		f.wantFailed(t, "Access Denied.", "gave up after", "spec.options.bestEffortDump=true")
	})

	t.Run("bestEffortDump is taken as the string the dashboard form submits", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{objects: []s3ObjectInfo{newer}}, creds)
		f.rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"bestEffortDump":"true"}`)}
		f.reconcile(t)
		wantBestEffort(t, f, "no dump in the bucket belongs")
	})

	t.Run("a storage that cannot be read with bestEffortDump restores the newest dump with a warning", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{err: errors.New("Access Denied.")}, creds)
		f.rj.Spec.Options = bestEffort
		f.reconcile(t)
		wantBestEffort(t, f, "Access Denied.")
	})

	t.Run("a hanging endpoint is given up at the check timeout", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{}, creds)
		f.r.newS3ObjectLister = func(s3Connection) (s3ObjectLister, error) { return blockingLister{}, nil }
		var res ctrl.Result
		var err error
		withShortDumpCheckTimeout(t, func() { res, err = f.r.reconcileMariaDBRestore(context.Background(), f.rj, f.backup) })
		if err != nil {
			t.Fatalf("reconcileMariaDBRestore: %v", err)
		}
		f.wantWaiting(t, res, context.DeadlineExceeded.Error())
	})

	t.Run("a hanging endpoint with bestEffortDump restores the newest dump with a warning", func(t *testing.T) {
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{}, creds)
		f.rj.Spec.Options = bestEffort
		f.r.newS3ObjectLister = func(s3Connection) (s3ObjectLister, error) { return blockingLister{}, nil }
		var err error
		withShortDumpCheckTimeout(t, func() { _, err = f.r.reconcileMariaDBRestore(context.Background(), f.rj, f.backup) })
		if err != nil {
			t.Fatalf("reconcileMariaDBRestore: %v", err)
		}
		wantBestEffort(t, f, context.DeadlineExceeded.Error())
	})

	// The controller cannot read a volume, so a Backup stored on one can
	// never prove its dump, and refusing it would refuse every such
	// restore; the newest dump is restored with the warning.
	t.Run("a run stored on a volume restores the newest dump with a warning", func(t *testing.T) {
		l := &fakeS3Lister{}
		f := newMariaDBRestoreFixture(t, nil, l, creds)
		f.src.Spec.Storage = mariadbtypes.BackupStorage{PersistentVolumeClaim: &corev1.PersistentVolumeClaimSpec{}}
		if err := f.c.Update(context.Background(), f.src); err != nil {
			t.Fatalf("update operator Backup: %v", err)
		}
		f.reconcile(t)
		wantBestEffort(t, f, "does not store to S3")
		if l.calls != 0 {
			t.Errorf("S3 listed %d times for a run stored on a volume", l.calls)
		}
	})
}

// TestReconcileMariaDBRestore_FailedBackupRun drives a Backup made of an
// operator Backup whose Job failed: there is no dump of its own to
// restore, whatever the Backup records.
func TestReconcileMariaDBRestore_FailedBackupRun(t *testing.T) {
	creds := s3CredsSecret("tenant", "creds")
	failed := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{
			Type: mariadbtypes.ConditionTypeComplete, Status: status, Reason: mariadbtypes.ConditionReasonJobFailed,
			Message: "Failed", LastTransitionTime: metav1.NewTime(mdbRestoreT0.Add(3 * time.Minute)),
		}}
	}
	listing := []s3ObjectInfo{{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)}}

	cases := []struct {
		name     string
		driverMD map[string]string
		status   metav1.ConditionStatus
	}{
		{name: "Complete=True/JobFailed with no recorded dump", status: metav1.ConditionTrue},
		{name: "Complete=True/JobFailed with a recorded dump", driverMD: recordedDump(mdbRestoreDump), status: metav1.ConditionTrue},
		{name: "Complete=False/JobFailed", status: metav1.ConditionFalse},
	}
	for _, tc := range cases {
		t.Run(tc.name+" fails the RestoreJob", func(t *testing.T) {
			l := &fakeS3Lister{objects: listing}
			f := newMariaDBRestoreFixture(t, tc.driverMD, l, creds)
			f.src.Status.Conditions = failed(tc.status)
			if err := f.c.Update(context.Background(), f.src); err != nil {
				t.Fatalf("update operator Backup: %v", err)
			}
			f.reconcile(t)
			f.wantFailed(t, "k8s.mariadb.com/Backup tenant/op-bk failed", "left no dump to restore")
			if l.calls != 0 {
				t.Errorf("S3 listed %d times for a failed backup run", l.calls)
			}
		})
	}

	t.Run("an operator Restore created earlier is followed", func(t *testing.T) {
		existing := &mariadbtypes.Restore{ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: "rj-abcde",
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      "rj",
				backupsv1alpha1.OwningJobNamespaceLabel: "tenant",
			},
		}}
		f := newMariaDBRestoreFixture(t, nil, &fakeS3Lister{objects: listing}, creds, existing)
		f.src.Status.Conditions = failed(metav1.ConditionTrue)
		if err := f.c.Update(context.Background(), f.src); err != nil {
			t.Fatalf("update operator Backup: %v", err)
		}
		f.reconcile(t)
		if f.rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			t.Errorf("RestoreJob failed although its operator Restore was already created: %s", f.rj.Status.Message)
		}
	})
}

func drainEvents(r *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-r.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// withShortDumpCheckTimeout shortens the restore's dump check timeout and
// fails the test if fn is not back well before the default would expire.
func withShortDumpCheckTimeout(t *testing.T, fn func()) {
	t.Helper()
	saved := mariadbRestoreDumpCheckTimeout
	mariadbRestoreDumpCheckTimeout = 50 * time.Millisecond
	defer func() { mariadbRestoreDumpCheckTimeout = saved }()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the dump check did not give up at its timeout")
	}
}

// A RestoreJob created under the name of a deleted one must not take the
// operator Restore of that one for its own, nor start beside it.
func TestReconcileMariaDBRestore_ReusedRestoreJobName(t *testing.T) {
	created := metav1.NewTime(mdbRestoreT0.Add(time.Hour))
	before := metav1.NewTime(created.Add(-time.Minute))
	completed := []metav1.Condition{mariadbBackupSucceeded(created)}
	failed := []metav1.Condition{{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionTrue, Reason: mariadbtypes.ConditionReasonJobFailed}}
	failedNotComplete := []metav1.Condition{{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse, Reason: mariadbtypes.ConditionReasonJobFailed}}
	running := []metav1.Condition{{Type: mariadbtypes.ConditionTypeComplete, Status: metav1.ConditionFalse, Reason: mariadbtypes.ConditionReasonJobRunning}}

	cases := []struct {
		name    string
		uid     string
		created metav1.Time
		conds   []metav1.Condition
		want    string
	}{
		{"completed restore of another job", "old", before, completed, "new"},
		{"completed in the second the new job was created", "old", created, completed, "new"},
		{"failed restore of another job", "old", before, failed, "new"},
		{"failed restore of another job at Complete=False", "old", before, failedNotComplete, "new"},
		{"running restore of another job", "old", before, running, "refused"},
		{"restore of another job not reported on yet", "old", before, nil, "refused"},
		{"own completed restore", "rj-uid", created, completed, "adopted"},
		{"no UID recorded, older than the job", "", before, completed, "new"},
		{"no UID recorded, older than the job, running", "", before, running, "refused"},
		{"no UID recorded, created by the job", "", created, completed, "adopted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := &mariadbtypes.Restore{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: "rj-00000", CreationTimestamp: tc.created,
					Labels: map[string]string{
						backupsv1alpha1.OwningJobNameLabel:      "rj",
						backupsv1alpha1.OwningJobNamespaceLabel: "tenant",
					},
				},
				Status: mariadbtypes.RestoreStatus{Conditions: tc.conds},
			}
			if tc.uid != "" {
				restore.Labels[mariadbRestoreJobUIDLabel] = tc.uid
			}
			f := newMariaDBRestoreFixture(t, recordedDump(mdbRestoreDump), &fakeS3Lister{objects: []s3ObjectInfo{
				{Key: mdbRestorePrefix + mdbRestoreDump, LastModified: mdbRestoreT0.Add(20 * time.Second)},
			}}, s3CredsSecret("tenant", "creds"), restore)
			poll := func() {
				// A status write takes both back from the seeded object.
				f.rj.UID, f.rj.CreationTimestamp = "rj-uid", created
				f.reconcile(t)
			}
			poll()
			// Later polls find the job's own Restore beside the old one,
			// which is listed first.
			if tc.want == "new" {
				poll()
				poll()
			}

			names := map[string]bool{}
			for _, r := range f.restores(t) {
				names[r.Name] = true
				if r.Name != "rj-00000" && r.Labels[mariadbRestoreJobUIDLabel] != "rj-uid" {
					t.Errorf("Restore %s records RestoreJob UID %q, want rj-uid", r.Name, r.Labels[mariadbRestoreJobUIDLabel])
				}
			}
			phase := f.rj.Status.Phase
			switch tc.want {
			case "new":
				if len(names) != 2 || phase != backupsv1alpha1.RestoreJobPhaseRunning {
					t.Fatalf("phase = %q with Restores %v; want Running with a Restore of its own", phase, names)
				}
			case "adopted":
				if len(names) != 1 || phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
					t.Fatalf("phase = %q with Restores %v; want Succeeded on the existing Restore", phase, names)
				}
			case "refused":
				cond := apimeta.FindStatusCondition(f.rj.Status.Conditions, "Ready")
				if len(names) != 1 || phase != backupsv1alpha1.RestoreJobPhaseFailed || cond == nil || cond.Reason != ConditionReasonConcurrentRestore {
					t.Fatalf("phase = %q, Ready = %+v with Restores %v; want Failed/ConcurrentRestore and no new Restore", phase, cond, names)
				}
				if !strings.Contains(cond.Message, "rj-00000") {
					t.Errorf("message %q does not name the running Restore", cond.Message)
				}
			}
		})
	}
}
