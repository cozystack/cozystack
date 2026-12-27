package backupcontroller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

var k8sRunStart = time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)

// k8sBackupRun drives one BackupJob named "nightly", the second of that name.
type k8sBackupRun struct {
	t   *testing.T
	env *kubernetesTestEnv
	key client.ObjectKey
}

func newK8sBackupRun(t *testing.T, objs ...client.Object) *k8sBackupRun {
	t.Helper()
	bj := &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: k8sTestNS, Name: "nightly", UID: "second", CreationTimestamp: metav1.NewTime(k8sRunStart)},
		Spec: backupsv1alpha1.BackupJobSpec{ApplicationRef: corev1.TypedLocalObjectReference{
			APIGroup: new(backupsv1alpha1.DefaultApplicationAPIGroup), Kind: kubernetesAppKind, Name: k8sTestApp,
		}},
	}
	return &k8sBackupRun{t: t, env: newKubernetesTestEnv(t, append(objs, bj)...), key: client.ObjectKeyFromObject(bj)}
}

func (r *k8sBackupRun) get() *backupsv1alpha1.BackupJob {
	r.t.Helper()
	out := &backupsv1alpha1.BackupJob{}
	if err := r.env.client.Get(context.Background(), r.key, out); err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *k8sBackupRun) steps(n int) {
	r.t.Helper()
	for range n {
		if _, err := r.env.backup.reconcileKubernetes(context.Background(), r.get(), k8sResolved()); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *k8sBackupRun) job(name string) *batchv1.Job {
	r.t.Helper()
	job := &batchv1.Job{}
	err := r.env.client.Get(context.Background(), client.ObjectKey{Namespace: k8sTestNS, Name: name}, job)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return job
}

func (r *k8sBackupRun) completeDump() {
	r.t.Helper()
	job := r.job("nightly-backup")
	if job == nil {
		r.t.Fatal("no dump Job")
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := r.env.client.Status().Update(context.Background(), job); err != nil {
		r.t.Fatal(err)
	}
}

func (r *k8sBackupRun) veleroBackups() []velerov1.Backup {
	r.t.Helper()
	list := &velerov1.BackupList{}
	if err := r.env.client.List(context.Background(), list, client.MatchingLabels{backupsv1alpha1.OwningJobNameLabel: "nightly"}); err != nil {
		r.t.Fatal(err)
	}
	return list.Items
}

// earlierBackup is the Backup of the first "nightly", made before keys held a UID.
func earlierBackup() *backupsv1alpha1.Backup {
	b := k8sBackupForRestore()
	b.Name = "nightly"
	b.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(-time.Hour))
	b.Spec.DriverMetadata[kubernetesObjectMetaKey] = "tenant-a/c1/nightly.etcd.json"
	b.Spec.DriverMetadata[veleroBackupNameMetadataKey] = "tenant-a.nightly-old"
	return b
}

func earlierVeleroBackup() *velerov1.Backup {
	return &velerov1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: veleroNamespace, Name: "tenant-a.nightly-old",
			CreationTimestamp: metav1.NewTime(k8sRunStart.Add(-time.Hour)),
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel: "nightly", backupsv1alpha1.OwningJobNamespaceLabel: k8sTestNS,
			},
		},
		Status: velerov1.BackupStatus{Phase: velerov1.BackupPhaseCompleted},
	}
}

func jobOf(name, uid string) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: k8sTestNS, Name: name, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: backupsv1alpha1.GroupVersion.String(), Kind: "BackupJob", Name: "nightly", UID: types.UID(uid), Controller: new(true),
		}}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	}
}

func TestKubernetesBackupRefusesNameOfExistingBackup(t *testing.T) {
	run := newK8sBackupRun(t, earlierBackup(), earlierVeleroBackup())
	run.steps(2)
	if got := run.get(); got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || got.Status.BackupRef != nil {
		t.Fatalf("a run took over the Backup of an earlier one: %+v", got.Status)
	}
	if run.job("nightly-backup") != nil {
		t.Fatal("the dump was started although its Backup name is taken")
	}
}

// The Backup was deleted, its Velero backup is still there.
func TestKubernetesBackupIgnoresVeleroBackupOfEarlierRun(t *testing.T) {
	synced := earlierVeleroBackup() // Velero created the object again from the store
	synced.Name = "tenant-a.nightly-synced"
	synced.Status.StartTimestamp = &metav1.Time{Time: synced.CreationTimestamp.Time}
	synced.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(time.Hour))
	run := newK8sBackupRun(t, earlierVeleroBackup(), synced)
	run.steps(3)
	run.completeDump()
	run.steps(1)
	vbs := run.veleroBackups()
	if len(vbs) != 3 {
		t.Fatalf("Velero Backups: %d, want the two earlier ones and one of this run", len(vbs))
	}
	for i := range vbs {
		if vbs[i].Annotations[cnpgOwningJobUIDAnnotation] == "second" {
			vbs[i].Status.Phase = velerov1.BackupPhaseCompleted
			if err := run.env.client.Update(context.Background(), &vbs[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	run.steps(1)
	b := &backupsv1alpha1.Backup{}
	if err := run.env.client.Get(context.Background(), run.key, b); err != nil {
		t.Fatal(err)
	}
	if name := b.Spec.DriverMetadata[veleroBackupNameMetadataKey]; strings.HasPrefix(name, "tenant-a.nightly-old") || strings.HasPrefix(name, "tenant-a.nightly-synced") {
		t.Fatalf("the new dump was paired with the volumes of %s", name)
	}
	if key := b.Spec.DriverMetadata[kubernetesObjectMetaKey]; key != "tenant-a/c1/nightly-second.etcd.json" {
		t.Fatalf("object key %q", key)
	}
	if b.Annotations[cnpgOwningJobUIDAnnotation] != "second" {
		t.Fatalf("Backup does not say which run made it: %v", b.Annotations)
	}
}

func TestKubernetesBackupWaitsForJobOfEarlierRun(t *testing.T) {
	run := newK8sBackupRun(t, jobOf("nightly-backup", "first"))
	run.steps(4)
	got := run.get()
	if got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning || len(run.veleroBackups()) != 0 {
		t.Fatalf("the Job of an earlier run was taken for this one: %+v", got.Status)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c == nil || c.Reason != altinityPredecessorJobReason {
		t.Fatalf("Ready: %+v", c)
	}
	if err := run.env.client.Delete(context.Background(), run.job("nightly-backup")); err != nil {
		t.Fatal(err)
	}
	run.steps(1)
	if job := run.job("nightly-backup"); job == nil || job.OwnerReferences[0].UID != "second" {
		t.Fatalf("no dump after the earlier Job was removed: %+v", job)
	}
	if c := meta.FindStatusCondition(run.get().Status.Conditions, "Ready"); c != nil {
		t.Fatalf("still reported as waiting: %+v", c)
	}
}

// The controller was upgraded while the dump Job of this very run was running.
func TestKubernetesBackupFinishesRunStartedBeforeUIDs(t *testing.T) {
	own := earlierVeleroBackup()
	own.Name = "tenant-a.nightly-own"
	own.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(time.Minute))
	run := newK8sBackupRun(t, jobOf("nightly-backup", "second"), own)
	run.steps(3)
	b := &backupsv1alpha1.Backup{}
	if err := run.env.client.Get(context.Background(), run.key, b); err != nil {
		t.Fatalf("%v; %+v", err, run.get().Status)
	}
	if b.Spec.DriverMetadata[kubernetesObjectMetaKey] != "tenant-a/c1/nightly.etcd.json" || b.Spec.DriverMetadata[veleroBackupNameMetadataKey] != own.Name {
		t.Fatalf("driver metadata does not match what the run wrote: %v", b.Spec.DriverMetadata)
	}
}

// A Backup that took the name while the run was going: the dump goes, unless the
// run started before the key had a UID and shares it with that Backup.
func TestKubernetesBackupRefusedAtTheEnd(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		own := earlierVeleroBackup()
		own.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(time.Minute))
		objs := []client.Object{own}
		if legacy {
			objs = append(objs, jobOf("nightly-backup", "second"))
		}
		run := newK8sBackupRun(t, objs...)
		run.steps(2)
		if !legacy {
			run.steps(1)
			run.completeDump()
		}
		if err := run.env.client.Create(context.Background(), earlierBackup()); err != nil {
			t.Fatal(err)
		}
		run.steps(1)
		if got := run.get(); got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			t.Fatalf("legacy=%v: %+v", legacy, got.Status)
		}
		if discard := run.job("nightly-discard"); (discard == nil) != legacy {
			t.Fatalf("legacy=%v: discard Job %+v", legacy, discard)
		}
	}
}

// Backups made before the change keep the key they were written under.
func TestKubernetesCleanupUsesRecordedKey(t *testing.T) {
	b := earlierBackup()
	run := newK8sBackupRun(t, b, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: k8sTestNS}})
	r := &BackupReconciler{Client: run.env.client, Scheme: run.env.backup.Scheme, Recorder: run.env.backup.Recorder}
	if _, err := r.cleanupKubernetesBackup(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	job := run.job("nightly-cleanup")
	if job == nil {
		t.Fatal("no cleanup Job")
	}
	if args := job.Spec.Template.Spec.Containers[0].Args[0]; !strings.HasPrefix(args, "cleanup tenant-a/c1/nightly.etcd.json ") {
		t.Fatalf("cleanup args %q", args)
	}
}

// The run started before the upgrade, its Velero backup failed, and the dump it
// wrote sits under the key of an earlier Backup.
func TestKubernetesBackupKeepsSharedDumpWhenVeleroFails(t *testing.T) {
	own := earlierVeleroBackup()
	own.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(time.Minute))
	own.Status.Phase = velerov1.BackupPhaseFailed
	run := newK8sBackupRun(t, earlierBackup(), jobOf("nightly-backup", "second"), own)
	run.steps(3)
	if got := run.get(); got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Fatalf("%+v", got.Status)
	}
	if run.job("nightly-discard") != nil {
		t.Fatal("the dump of an earlier Backup is being deleted")
	}
}

func TestKubernetesBackupWaitsForDiscardOfEarlierRun(t *testing.T) {
	own := earlierVeleroBackup()
	own.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(time.Minute))
	own.Status.Phase = velerov1.BackupPhaseFailed
	run := newK8sBackupRun(t, own, jobOf("nightly-discard", "first"))
	run.steps(3)
	run.completeDump()
	run.steps(1)
	if got := run.get(); got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
		t.Fatalf("finished before its dump could be removed: %+v", got.Status)
	}
	if err := run.env.client.Delete(context.Background(), run.job("nightly-discard")); err != nil {
		t.Fatal(err)
	}
	run.steps(1)
	if job := run.job("nightly-discard"); job == nil || job.OwnerReferences[0].UID != "second" || run.get().Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
		t.Fatalf("discard Job %+v, status %+v", job, run.get().Status)
	}
}

func TestKubernetesBackupWaitsForBackupBeingDeleted(t *testing.T) {
	b := earlierBackup()
	b.Finalizers = []string{"test/hold"}
	b.DeletionTimestamp = &metav1.Time{Time: k8sRunStart}
	run := newK8sBackupRun(t, b)
	run.steps(2)
	got := run.get()
	if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning || c == nil || !strings.Contains(c.Message, "to be deleted") {
		t.Fatalf("%+v", got.Status)
	}
	if err := run.env.client.Get(context.Background(), run.key, b); err != nil {
		t.Fatal(err)
	}
	b.Finalizers = nil
	if err := run.env.client.Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	run.steps(3)
	if run.job("nightly-backup") == nil {
		t.Fatal("no dump after the earlier Backup was gone")
	}
}

func TestMadeByRunWithoutUID(t *testing.T) {
	run := &backupsv1alpha1.BackupJob{ObjectMeta: metav1.ObjectMeta{UID: "second", CreationTimestamp: metav1.NewTime(k8sRunStart)}}
	for age, want := range map[time.Duration]bool{-time.Second: false, 0: false, time.Second: true} {
		if got := madeByRun(&backupsv1alpha1.Backup{}, k8sRunStart.Add(age), cnpgOwningJobUIDAnnotation, run); got != want {
			t.Errorf("made %s after the run: %v, want %v", age, got, want)
		}
		rj := &backupsv1alpha1.RestoreJob{ObjectMeta: run.ObjectMeta}
		restore := &velerov1.Restore{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(k8sRunStart.Add(age))}}
		if got, want := startedAtOnceBy(restore, psmdbRestoreJobUIDAnnotation, rj), age >= 0; got != want {
			t.Errorf("restore made %s after the RestoreJob: %v, want %v", age, got, want)
		}
	}
}

// Whichever of its Job names is taken, a restore must not stop the cluster.
func TestKubernetesRestoreChecksJobNamesFirst(t *testing.T) {
	for _, name := range []string{"rj-verify", "rj-restore"} {
		for _, foreign := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s foreign=%v", name, foreign), func(t *testing.T) {
				run := newK8sRestoreRun(t, "", k8sBackupForRestore())
				job := jobOf(name, "first")
				job.OwnerReferences[0].Kind, job.OwnerReferences[0].Name = "RestoreJob", "rj"
				if foreign {
					job.OwnerReferences = nil
				}
				if err := run.env.client.Create(context.Background(), job); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					run.step()
				}
				got := run.get()
				if meta.IsStatusConditionTrue(got.Status.Conditions, kubernetesCondVerified) {
					t.Fatalf("went on with a taken Job name: %+v", got.Status)
				}
				if foreign {
					if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(got.Status.Message, name) {
						t.Fatalf("%+v", got.Status)
					}
					return
				}
				if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); got.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning || c == nil || c.Reason != altinityPredecessorJobReason {
					t.Fatalf("%+v", got.Status)
				}
				if err := run.env.client.Delete(context.Background(), job); err != nil {
					t.Fatal(err)
				}
				run.step()
				run.finishJob("rj-verify", batchv1.JobComplete)
				run.step()
				got = run.get()
				if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); c != nil || !meta.IsStatusConditionTrue(got.Status.Conditions, kubernetesCondVerified) {
					t.Fatalf("did not go on after the Job was removed: %+v", got.Status)
				}
			})
		}
	}
}

// Without the etcd half the restore runs no Job, so the names do not matter.
func TestKubernetesRestoreOfVolumesIgnoresJobNames(t *testing.T) {
	run := newK8sRestoreRun(t, `{"etcd":false}`, k8sBackupForRestore())
	job := jobOf("rj-restore", "first")
	job.OwnerReferences = nil
	if err := run.env.client.Create(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		run.step()
	}
	if got := run.get(); !meta.IsStatusConditionTrue(got.Status.Conditions, kubernetesCondVerified) {
		t.Fatalf("%+v", got.Status)
	}
}

// Started by an older controller, within the second of the RestoreJob.
func TestKubernetesRestoreFollowsOwnRestoreWithoutUID(t *testing.T) {
	run := newK8sRestoreRun(t, `{"etcd":false}`, k8sBackupForRestore())
	rj := run.get()
	rj.CreationTimestamp = metav1.NewTime(k8sRunStart)
	own := &velerov1.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: veleroNamespace, Name: "own", CreationTimestamp: metav1.NewTime(k8sRunStart),
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel: rj.Name, backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
				kubernetesRestorePhaseLabel: kubernetesPhaseVolumes,
			},
		},
		Status: velerov1.RestoreStatus{Phase: velerov1.RestorePhaseCompleted},
	}
	if err := run.env.client.Create(context.Background(), own); err != nil {
		t.Fatal(err)
	}
	strategy := &strategyv1alpha1.Kubernetes{}
	if err := run.env.client.Get(context.Background(), client.ObjectKey{Name: "cozy-default-kubernetes"}, strategy); err != nil {
		t.Fatal(err)
	}
	if done, msg, err := run.env.restore.runKubernetesVeleroRestore(context.Background(), rj, run.backup, strategy, kubernetesPhaseVolumes, k8sTestRelease); !done || msg != "" || err != nil {
		t.Fatalf("done=%v %q %v", done, msg, err)
	}
}

func TestKubernetesRestoreIgnoresRestoreOfEarlierRun(t *testing.T) {
	run := newK8sRestoreRun(t, `{"etcd":false}`, k8sBackupForRestore())
	rj := run.get()
	rj.UID = "second"
	stale := &velerov1.Restore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: veleroNamespace, Name: "stale", CreationTimestamp: metav1.NewTime(k8sRunStart),
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel: rj.Name, backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
				kubernetesRestorePhaseLabel: kubernetesPhaseVolumes,
			},
		},
		Status: velerov1.RestoreStatus{Phase: velerov1.RestorePhaseCompleted},
	}
	rj.CreationTimestamp = metav1.NewTime(k8sRunStart.Add(time.Hour))
	if err := run.env.client.Create(context.Background(), stale); err != nil {
		t.Fatal(err)
	}
	strategy := &strategyv1alpha1.Kubernetes{}
	if err := run.env.client.Get(context.Background(), client.ObjectKey{Name: "cozy-default-kubernetes"}, strategy); err != nil {
		t.Fatal(err)
	}
	restore := func() bool {
		t.Helper()
		done, msg, err := run.env.restore.runKubernetesVeleroRestore(context.Background(), rj, run.backup, strategy, kubernetesPhaseVolumes, k8sTestRelease)
		if err != nil || msg != "" {
			t.Fatalf("%q %v", msg, err)
		}
		return done
	}
	if restore() {
		t.Fatal("the Restore of an earlier RestoreJob was reported as this one")
	}
	list := &velerov1.RestoreList{}
	if err := run.env.client.List(context.Background(), list); err != nil || len(list.Items) != 2 {
		t.Fatalf("Restores: %d %v", len(list.Items), err)
	}
	for i := range list.Items {
		if list.Items[i].Name != "stale" {
			list.Items[i].Status.Phase = velerov1.RestorePhaseCompleted
			if err := run.env.client.Update(context.Background(), &list.Items[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !restore() {
		t.Fatal("this run's own completed Restore was not recognised")
	}
}

// testOwner makes a driver object one of the given BackupJob or RestoreJob.
func testOwner(kind string, owner client.Object) []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: backupsv1alpha1.GroupVersion.String(), Kind: kind, Name: owner.GetName(), UID: owner.GetUID(), Controller: new(true),
	}}
}
