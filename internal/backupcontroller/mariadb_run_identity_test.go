package backupcontroller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mariadbtypes"
)

// A BackupJob created again under a used name meets the operator Backup and the
// Backup of the earlier one.
func TestMariaDBBackupOfEarlierRun(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// The operator Backup: its UID annotation, its age and state.
		uid  string
		age  time.Duration
		done bool
		// A Backup of the earlier BackupJob exists.
		taken     bool
		wantPhase backupsv1alpha1.BackupJobPhase
		wantNew   bool
	}{
		{name: "finished, stamped", uid: "first", age: time.Hour, done: true, wantPhase: backupsv1alpha1.BackupJobPhaseRunning, wantNew: true},
		{name: "finished, not stamped", age: time.Hour, done: true, wantPhase: backupsv1alpha1.BackupJobPhaseRunning, wantNew: true},
		{name: "finished, its Backup is there", age: time.Hour, done: true, taken: true, wantPhase: backupsv1alpha1.BackupJobPhaseFailed},
		// Started by an older controller, usually within the second of the BackupJob.
		{name: "own, not stamped, finished", done: true, wantPhase: backupsv1alpha1.BackupJobPhaseSucceeded},
		{name: "own, not stamped, running", wantPhase: backupsv1alpha1.BackupJobPhaseRunning},
		{name: "own, finished, name taken meanwhile", uid: "second", done: true, taken: true, wantPhase: backupsv1alpha1.BackupJobPhaseFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
			now := metav1.Now()
			bj := newMariaDBBackupJob("bj", "tenant")
			bj.Status.StartedAt = &now
			strategy := &strategyv1alpha1.MariaDB{
				ObjectMeta: metav1.ObjectMeta{Name: "mdb-strategy"},
				Spec:       strategyv1alpha1.MariaDBSpec{Template: *newRenderedMariaDBTemplate()},
			}
			resolved := &ResolvedBackupConfig{}
			resolved.StrategyRef.Name = strategy.Name
			op := &mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "op"}}
			if tc.done {
				op.Status.Conditions = []metav1.Condition{mariadbBackupSucceeded(now)}
			}
			objs := []client.Object{strategy, newMariaDBApp("mariadb-src", "tenant"),
				&mariadbtypes.MariaDB{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: mariadbNameForApp("mariadb-src")}}}
			bj.UID, bj.CreationTimestamp = "second", created
			op.CreationTimestamp = metav1.NewTime(created.Add(-tc.age))
			op.Labels = map[string]string{backupsv1alpha1.OwningJobNameLabel: bj.Name, backupsv1alpha1.OwningJobNamespaceLabel: "tenant"}
			if tc.uid != "" {
				op.Annotations = map[string]string{cnpgOwningJobUIDAnnotation: tc.uid}
			}
			objs = append(objs, bj, op)
			if tc.taken {
				objs = append(objs, &backupsv1alpha1.Backup{ObjectMeta: metav1.ObjectMeta{
					Namespace: "tenant", Name: bj.Name, CreationTimestamp: metav1.NewTime(created.Add(-time.Hour)),
				}})
			}
			c := newMariaDBStrategyTestClient(t, objs...)
			r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
			if _, err := r.reconcileMariaDB(ctx, bj.DeepCopy(), resolved); err != nil {
				t.Fatal(err)
			}
			got := &backupsv1alpha1.BackupJob{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(bj), got); err != nil {
				t.Fatal(err)
			}
			if got.Status.Phase != tc.wantPhase || (got.Status.BackupRef != nil) != (tc.wantPhase == backupsv1alpha1.BackupJobPhaseSucceeded) {
				t.Errorf("%+v, want phase %s", got.Status, tc.wantPhase)
			}
			list := &mariadbtypes.BackupList{}
			if err := c.List(ctx, list); err != nil {
				t.Fatal(err)
			}
			fresh, kept := 0, false
			for i := range list.Items {
				if list.Items[i].Name == op.Name {
					kept = true
				} else if list.Items[i].Annotations[cnpgOwningJobUIDAnnotation] == "second" {
					fresh++
				}
			}
			if (fresh == 1) != tc.wantNew || !kept {
				t.Errorf("%d new operator Backups, want one: %v; the earlier one is kept: %v", fresh, tc.wantNew, kept)
			}
			if tc.wantPhase == backupsv1alpha1.BackupJobPhaseSucceeded {
				b := &backupsv1alpha1.Backup{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(bj), b); err != nil {
					t.Fatal(err)
				}
				if b.Annotations[cnpgOwningJobUIDAnnotation] != "second" {
					t.Errorf("the Backup does not say which run made it: %v", b.Annotations)
				}
			}
		})
	}
}

// Failing a BackupJob deletes its unfinished operator Backups, not those of an
// earlier one.
func TestMariaDBFailureKeepsRunOfEarlierJob(t *testing.T) {
	ctx := context.Background()
	bj := newMariaDBBackupJob("bj", "tenant")
	bj.UID = "second"
	run := func(name, uid string) *mariadbtypes.Backup {
		return &mariadbtypes.Backup{ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant", Name: name,
			Labels:      map[string]string{backupsv1alpha1.OwningJobNameLabel: "bj", backupsv1alpha1.OwningJobNamespaceLabel: "tenant"},
			Annotations: map[string]string{cnpgOwningJobUIDAnnotation: uid},
		}}
	}
	c := newMariaDBStrategyTestClient(t, bj, run("old", "first"), run("own", "second"))
	r := &BackupJobReconciler{Client: c, Scheme: c.Scheme(), Recorder: record.NewFakeRecorder(10)}
	if _, err := r.failMariaDBBackupJob(ctx, bj, "boom"); err != nil {
		t.Fatal(err)
	}
	list := &mariadbtypes.BackupList{}
	if err := c.List(ctx, list); err != nil || len(list.Items) != 1 || list.Items[0].Name != "old" {
		t.Fatalf("left: %+v %v, want only the operator Backup of the earlier BackupJob", list.Items, err)
	}
}
