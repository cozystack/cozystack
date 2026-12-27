package backupcontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// jobDriver is a driver whose run is one batch Job writing one object.
type jobDriver struct {
	kind, app, strategyKind string
	oldKey, newKey          string
	env                     func(t *testing.T, objs ...client.Object) (*BackupJobReconciler, *RestoreJobReconciler)
	backup                  func(r *BackupJobReconciler, j *backupsv1alpha1.BackupJob, c *ResolvedBackupConfig) (ctrl.Result, error)
	restore                 func(r *RestoreJobReconciler, rj *backupsv1alpha1.RestoreJob, b *backupsv1alpha1.Backup) (ctrl.Result, error)
	setKey                  func(b *backupsv1alpha1.Backup, key string)
	key                     func(b *backupsv1alpha1.Backup) string
}

var jobDrivers = map[string]jobDriver{
	"redis": {
		kind: "Redis", app: "src", strategyKind: strategyv1alpha1.RedisStrategyKind,
		oldKey: "tenant/src/bj.rdb", newKey: "tenant/src/bj-second.rdb",
		env: func(t *testing.T, objs ...client.Object) (*BackupJobReconciler, *RestoreJobReconciler) {
			return newRedisTestEnv(t, newRedisApp("src", "tenant"), clientfake.NewClientBuilder().WithObjects(append(objs, newRedisStrategy("strategy"))...))
		},
		backup: func(r *BackupJobReconciler, j *backupsv1alpha1.BackupJob, c *ResolvedBackupConfig) (ctrl.Result, error) {
			return r.reconcileRedis(context.Background(), j, c)
		},
		restore: func(r *RestoreJobReconciler, rj *backupsv1alpha1.RestoreJob, b *backupsv1alpha1.Backup) (ctrl.Result, error) {
			return r.reconcileRedisRestore(context.Background(), rj, b)
		},
		setKey: func(b *backupsv1alpha1.Backup, key string) {
			b.Spec.DriverMetadata = map[string]string{redisObjectMetaKey: key}
		},
		key: func(b *backupsv1alpha1.Backup) string { return b.Spec.DriverMetadata[redisObjectMetaKey] },
	},
	"kafka": {
		kind: "Kafka", app: "src", strategyKind: strategyv1alpha1.KafkaStrategyKind,
		oldKey: "s3://bkt/tenant/src/bj/kafka-metadata.txt", newKey: "s3://bkt/tenant/src/bj-second/kafka-metadata.txt",
		env: func(t *testing.T, objs ...client.Object) (*BackupJobReconciler, *RestoreJobReconciler) {
			return newKafkaTestEnv(t, newKafkaApp("src", "tenant"), clientfake.NewClientBuilder().WithObjects(append(objs, newKafkaStrategy("strategy"),
				readyKafkaCluster("kafka-src", "tenant"), kafkaBrokerPod("kafka-src", "tenant", "quay.io/strimzi/kafka:test"))...))
		},
		backup: func(r *BackupJobReconciler, j *backupsv1alpha1.BackupJob, c *ResolvedBackupConfig) (ctrl.Result, error) {
			return r.reconcileKafka(context.Background(), j, c)
		},
		restore: func(r *RestoreJobReconciler, rj *backupsv1alpha1.RestoreJob, b *backupsv1alpha1.Backup) (ctrl.Result, error) {
			return r.reconcileKafkaRestore(context.Background(), rj, b)
		},
		setKey: func(b *backupsv1alpha1.Backup, key string) {
			b.Status.Artifact = &backupsv1alpha1.BackupArtifact{URI: key}
		},
		key: func(b *backupsv1alpha1.Backup) string {
			if b.Status.Artifact == nil {
				return ""
			}
			return b.Status.Artifact.URI
		},
	},
}

func (d jobDriver) appRef() corev1.TypedLocalObjectReference {
	return corev1.TypedLocalObjectReference{APIGroup: new(backupsv1alpha1.DefaultApplicationAPIGroup), Kind: d.kind, Name: d.app}
}

// run is the second BackupJob named "bj".
func (d jobDriver) run() *backupsv1alpha1.BackupJob {
	now := metav1.Now()
	return &backupsv1alpha1.BackupJob{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj", UID: "second", CreationTimestamp: metav1.NewTime(k8sRunStart)},
		Spec:       backupsv1alpha1.BackupJobSpec{ApplicationRef: d.appRef()},
		Status:     backupsv1alpha1.BackupJobStatus{StartedAt: &now, Phase: backupsv1alpha1.BackupJobPhaseRunning},
	}
}

// earlier is the Backup of the first one, made before keys held a UID.
func (d jobDriver) earlier() *backupsv1alpha1.Backup {
	b := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bj", CreationTimestamp: metav1.NewTime(k8sRunStart.Add(-time.Hour))},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: d.appRef(), StrategyRef: corev1.TypedLocalObjectReference{Kind: d.strategyKind, Name: "strategy"},
		},
	}
	d.setKey(b, d.oldKey)
	return b
}

func completeJob(name string, owners []metav1.OwnerReference) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: name, OwnerReferences: owners},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
	}
}

func forEachJobDriver(t *testing.T, f func(t *testing.T, d jobDriver)) {
	for name, d := range jobDrivers {
		t.Run(name, func(t *testing.T) { f(t, d) })
	}
}

func (d jobDriver) step(t *testing.T, r *BackupJobReconciler) *backupsv1alpha1.BackupJob {
	t.Helper()
	bj := &backupsv1alpha1.BackupJob{}
	key := client.ObjectKey{Namespace: "tenant", Name: "bj"}
	if err := r.Get(context.Background(), key, bj); err != nil {
		t.Fatal(err)
	}
	if _, err := d.backup(r, bj, &ResolvedBackupConfig{StrategyRef: corev1.TypedLocalObjectReference{Kind: d.strategyKind, Name: "strategy"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(context.Background(), key, bj); err != nil {
		t.Fatal(err)
	}
	return bj
}

func TestJobDriverRefusesNameOfExistingBackup(t *testing.T) {
	forEachJobDriver(t, func(t *testing.T, d jobDriver) {
		r, _ := d.env(t, d.run(), d.earlier())
		if got := d.step(t, r); got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || got.Status.BackupRef != nil {
			t.Fatalf("%+v", got.Status)
		}
		if err := r.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "bj-backup"}, &batchv1.Job{}); err == nil {
			t.Fatal("the Job was started although the Backup name is taken")
		}
	})
}

// The Job exists already, so only the check at the end of the run can catch the
// Backup of the earlier one.
func TestJobDriverDoesNotTakeOverBackup(t *testing.T) {
	forEachJobDriver(t, func(t *testing.T, d jobDriver) {
		r, _ := d.env(t, d.run(), d.earlier(), completeJob("bj-backup", testOwner("BackupJob", d.run())))
		got := d.step(t, r)
		if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || got.Status.BackupRef != nil {
			t.Fatalf("%+v", got.Status)
		}
		if !strings.Contains(got.Status.Message, d.oldKey) {
			t.Errorf("%q does not name the archive that is left", got.Status.Message)
		}
	})
}

func TestJobDriverWaitsForJobOfEarlierRun(t *testing.T) {
	forEachJobDriver(t, func(t *testing.T, d jobDriver) {
		first := d.run()
		first.UID = "first"
		job := completeJob("bj-backup", testOwner("BackupJob", first))
		r, _ := d.env(t, d.run(), job)
		got := d.step(t, r)
		if c := meta.FindStatusCondition(got.Status.Conditions, "Ready"); got.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning || c == nil || c.Reason != altinityPredecessorJobReason {
			t.Fatalf("%+v", got.Status)
		}
		if err := r.Delete(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		if got = d.step(t, r); meta.FindStatusCondition(got.Status.Conditions, "Ready") != nil {
			t.Fatalf("still reported as waiting: %+v", got.Status)
		}
		if err := r.Get(context.Background(), client.ObjectKeyFromObject(job), job); err != nil {
			t.Fatal(err)
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		if err := r.Status().Update(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		d.wantBackup(t, r, d.newKey)
	})
}

// The controller was upgraded while the Job of this very run was running.
func TestJobDriverFinishesRunStartedBeforeUIDs(t *testing.T) {
	forEachJobDriver(t, func(t *testing.T, d jobDriver) {
		r, _ := d.env(t, d.run(), completeJob("bj-backup", testOwner("BackupJob", d.run())))
		d.wantBackup(t, r, d.oldKey)
	})
}

func (d jobDriver) wantBackup(t *testing.T, r *BackupJobReconciler, key string) {
	t.Helper()
	if got := d.step(t, r); got.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded {
		t.Fatalf("%+v", got.Status)
	}
	b := &backupsv1alpha1.Backup{}
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: "tenant", Name: "bj"}, b); err != nil {
		t.Fatal(err)
	}
	if d.key(b) != key || b.Annotations[cnpgOwningJobUIDAnnotation] != "second" {
		t.Fatalf("Backup of %q with key %q, want %q", b.Annotations[cnpgOwningJobUIDAnnotation], d.key(b), key)
	}
}

func TestJobDriverRestoreJobNames(t *testing.T) {
	forEachJobDriver(t, func(t *testing.T, d jobDriver) {
		for owner, want := range map[string]backupsv1alpha1.RestoreJobPhase{
			"first":  backupsv1alpha1.RestoreJobPhaseRunning,
			"second": backupsv1alpha1.RestoreJobPhaseSucceeded,
			"":       backupsv1alpha1.RestoreJobPhaseFailed,
		} {
			now := metav1.Now()
			rj := &backupsv1alpha1.RestoreJob{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj", UID: "second"},
				Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bj"}},
				Status:     backupsv1alpha1.RestoreJobStatus{StartedAt: &now, Phase: backupsv1alpha1.RestoreJobPhaseRunning},
			}
			job := completeJob("rj-restore", nil)
			if owner != "" {
				job.OwnerReferences = testOwner("RestoreJob", rj)
				job.OwnerReferences[0].UID = types.UID(owner)
			}
			_, r := d.env(t, rj, job)
			if _, err := d.restore(r, rj, d.earlier()); err != nil {
				t.Fatal(err)
			}
			got := &backupsv1alpha1.RestoreJob{}
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(rj), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != want {
				t.Errorf("Job of %q: %+v, want %s", owner, got.Status, want)
			}
			if owner != "first" {
				continue
			}
			if err := r.Delete(context.Background(), job); err != nil {
				t.Fatal(err)
			}
			if _, err := d.restore(r, got, d.earlier()); err != nil {
				t.Fatal(err)
			}
			if err := r.Get(context.Background(), client.ObjectKeyFromObject(rj), got); err != nil {
				t.Fatal(err)
			}
			if meta.FindStatusCondition(got.Status.Conditions, "Ready") != nil {
				t.Errorf("still reported as waiting: %+v", got.Status)
			}
		}
	})
}

// A strategy may build the path in the Pod itself, from .BackupName: every mode
// has to give it the name the backup ran with.
func TestKafkaBackupNameIsTheSameInEveryMode(t *testing.T) {
	d := jobDrivers["kafka"]
	ctx := context.Background()
	for name, tc := range map[string]struct {
		job  *batchv1.Job
		want string
	}{
		"new run":                    {want: "bj-second"},
		"run started before the UID": {job: completeJob("bj-backup", testOwner("BackupJob", d.run())), want: "bj"},
	} {
		t.Run(name, func(t *testing.T) {
			rj := &backupsv1alpha1.RestoreJob{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "rj", UID: "restore"},
				Spec:       backupsv1alpha1.RestoreJobSpec{BackupRef: corev1.LocalObjectReference{Name: "bj"}},
				Status:     backupsv1alpha1.RestoreJobStatus{StartedAt: new(metav1.Now()), Phase: backupsv1alpha1.RestoreJobPhaseRunning},
			}
			objs := []client.Object{d.run(), rj}
			if tc.job != nil {
				objs = append(objs, tc.job)
			}
			r, restore := d.env(t, objs...)
			strategy := &strategyv1alpha1.Kafka{}
			if err := r.Get(ctx, client.ObjectKey{Name: "strategy"}, strategy); err != nil {
				t.Fatal(err)
			}
			strategy.Spec.Template.Spec.Containers[0].Env = append(strategy.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "RUN", Value: "{{ .BackupName }}"})
			if err := r.Update(ctx, strategy); err != nil {
				t.Fatal(err)
			}
			runOf := func(c client.Client, name string) string {
				job := &batchv1.Job{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: name}, job); err != nil {
					t.Fatal(err)
				}
				for _, env := range job.Spec.Template.Spec.Containers[0].Env {
					if env.Name == "RUN" {
						return env.Value
					}
				}
				return ""
			}
			if tc.job == nil {
				d.step(t, r)
				if got := runOf(r.Client, "bj-backup"); got != tc.want {
					t.Errorf("backup ran as %q, want %q", got, tc.want)
				}
				job := &batchv1.Job{}
				if err := r.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "bj-backup"}, job); err != nil {
					t.Fatal(err)
				}
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
				if err := r.Status().Update(ctx, job); err != nil {
					t.Fatal(err)
				}
			}
			d.step(t, r)
			b := &backupsv1alpha1.Backup{}
			if err := r.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "bj"}, b); err != nil {
				t.Fatal(err)
			}
			if _, err := d.restore(restore, rj, b); err != nil {
				t.Fatal(err)
			}
			if got := runOf(restore.Client, "rj-restore"); got != tc.want {
				t.Errorf("restore ran as %q, want %q", got, tc.want)
			}
			if got := kafkaRunName(b); got != tc.want {
				t.Errorf("cleanup would run as %q, want %q", got, tc.want)
			}
		})
	}
}
