// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/rabbitmqtypes"
)

// rmqRole plays the Role in the chart of the application.
type rmqRole struct {
	// brokers is how many of them it names; without any there is no Role.
	brokers int
	asked   []string
}

func (f *rmqRole) may(_ context.Context, what authorizationv1.ResourceAttributes) (bool, error) {
	resource := strings.Trim(what.Group+"/"+what.Resource+"/"+what.Subresource, "/")
	f.asked = append(f.asked, fmt.Sprintf("%s %s %s/%s", what.Verb, resource, what.Namespace, what.Name))
	switch resource {
	case "pods", "pods/exec":
		for i := range f.brokers {
			if what.Name == fmt.Sprintf("%s-server-%d", rmqCluster, i) {
				return true, nil
			}
		}
		return false, nil
	}
	return f.brokers > 0, nil
}

// The chart grants these and nothing else, see its tests/backup_rbac_test.yaml.
func TestRabbitmqAccessMissing_Asks(t *testing.T) {
	for restore, want := range map[bool][]string{
		false: {
			"create pods/exec ns/mq-server-0",
			"create pods/exec ns/mq-server-1",
		},
		true: {
			"create pods/exec ns/mq-server-0",
			"patch pods ns/mq-server-0",
			"patch services ns/mq",
			"patch apps/statefulsets ns/mq-server",
			"patch rabbitmq.com/rabbitmqclusters ns/mq",
			"create pods/exec ns/mq-server-1",
			"patch pods ns/mq-server-1",
		},
	} {
		var asked []string
		may := accessReviewer(func(_ context.Context, what authorizationv1.ResourceAttributes) (bool, error) {
			resource := strings.Trim(what.Group+"/"+what.Resource+"/"+what.Subresource, "/")
			asked = append(asked, fmt.Sprintf("%s %s %s/%s", what.Verb, resource, what.Namespace, what.Name))
			return true, nil
		})
		gap, err := may.rabbitmqAccessMissing(context.Background(), "ns", "mq", 2, restore)
		if err != nil || gap != nil {
			t.Errorf("restore=%v: gap = %v (%v)", restore, gap, err)
		}
		if !slices.Equal(asked, want) {
			t.Errorf("restore=%v: asked\n%s\nwant\n%s", restore, strings.Join(asked, "\n"), strings.Join(want, "\n"))
		}
	}
}

func TestReconcileRabbitmq_VolumesAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		brokers int
		late    bool
		phase   backupsv1alpha1.BackupJobPhase
		message string
	}{
		"an older chart":                      {0, false, backupsv1alpha1.BackupJobPhaseFailed, "older version of the RabbitMQ chart"},
		"brokers added a moment ago":          {1, false, backupsv1alpha1.BackupJobPhaseRunning, rmqCluster + "-server-1 yet"},
		"brokers the Role never came to know": {1, true, backupsv1alpha1.BackupJobPhaseFailed, rmqCluster + "-server-1 yet"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			j := rmqBackupJob()
			if tc.late {
				j.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-2 * rabbitmqBackupDeadline)}
			}
			r, _ := newRabbitmqTestEnv(t, newRabbitmqApp(rmqApp, rmqNS), clientfake.NewClientBuilder().
				WithInterceptorFuncs(cutOnCreate(true)).WithObjects(append(rmqObjects(3), j, rmqMessagesStrategy())...))
			brokers, role := &fakeBrokers{}, &rmqRole{brokers: tc.brokers}
			r.execPod, r.mayAccess = brokers.exec, role.may
			reconcile := func() {
				t.Helper()
				if err := r.Get(ctx, client.ObjectKeyFromObject(j), j); err != nil {
					t.Fatal(err)
				}
				if _, err := r.reconcileRabbitmq(ctx, j, newRabbitmqResolved("messages", nil)); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			message := j.Status.Message
			for _, c := range j.Status.Conditions {
				message += c.Message
			}
			if j.Status.Phase != tc.phase || !strings.Contains(message, tc.message) {
				t.Errorf("phase = %s, %q", j.Status.Phase, message)
			}
			if got := brokers.order(); got != "" || len(rmqSnapshots(t, r.Client)) != 0 {
				t.Errorf("the brokers were touched: %q", got)
			}
			if tc.phase != backupsv1alpha1.BackupJobPhaseRunning {
				return
			}
			role.brokers = 3
			reconcile()
			if got := len(rmqSnapshots(t, r.Client)); got != 3 {
				t.Errorf("%d snapshots once the Role names every broker, want 3", got)
			}
		})
	}
}

func TestReconcileRabbitmqRestore_VolumesAccess(t *testing.T) {
	untouched := func(x *rmqRestore) {
		x.Helper()
		x.works("old")
		jobs := &batchv1.JobList{}
		if err := x.r.List(context.Background(), jobs); err != nil || len(jobs.Items) != 0 {
			x.Errorf("%d Jobs are left (%v)", len(jobs.Items), err)
		}
	}
	t.Run("an older chart", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		x.r.mayAccess = (&rmqRole{}).may
		x.run()
		if x.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(x.rj.Status.Message, "older version of the RabbitMQ chart") {
			t.Errorf("phase = %s: %s", x.rj.Status.Phase, x.rj.Status.Message)
		}
		untouched(x)
	})
	t.Run("brokers added a moment ago", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		role := &rmqRole{brokers: 1}
		x.r.mayAccess = role.may
		for range 5 {
			if !x.tick() {
				t.Fatalf("the restore did not wait: %s", x.rj.Status.Message)
			}
		}
		untouched(x)
		role.brokers = 3
		x.run()
		x.works("new")
	})
	t.Run("taken away while the volumes are filled", func(t *testing.T) {
		x := newRmqRestore(t, 3, nil)
		role := &rmqRole{brokers: 3}
		x.r.mayAccess = role.may
		jobs := &batchv1.JobList{}
		for len(jobs.Items) == 0 {
			if !x.tick() {
				t.Fatalf("the restore ended early: %s", x.rj.Status.Message)
			}
			if err := x.r.List(context.Background(), jobs); err != nil {
				t.Fatal(err)
			}
		}
		role.brokers = 0
		x.run()
		if x.rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
			t.Errorf("phase = %s: %s", x.rj.Status.Phase, x.rj.Status.Message)
		}
		untouched(x)
	})
}

// The brokers work while the driver finishes, and while it calls off a restore
// that has not stopped them, so it waits for the rights without a limit. The
// RestoreJob says so and goes on once they are back.
func TestReconcileRabbitmqRestore_VolumesAccessLostReported(t *testing.T) {
	for step, volumes := range map[string]string{rabbitmqStepStop: "old", rabbitmqStepFinish: "new"} {
		t.Run(step, func(t *testing.T) {
			x := newRmqRestore(t, 3, nil)
			x.until(step)
			allowed := x.r.Client
			x.r.Client = interceptor.NewClient(allowed.(client.WithWatch), interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, rmqCluster, nil)
				},
			})
			for range 5 {
				x.age()
				_ = x.reconcile()
			}
			rj := &backupsv1alpha1.RestoreJob{}
			if err := x.r.Get(context.Background(), client.ObjectKeyFromObject(x.rj), rj); err != nil {
				t.Fatal(err)
			}
			ready := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready")
			if ready == nil || ready.Reason != "NoAccess" || !strings.Contains(ready.Message, "forbidden") {
				t.Errorf("Ready = %+v, want the refusal", ready)
			}
			if rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
				t.Errorf("phase = %s: %s, want Running", rj.Status.Phase, rj.Status.Message)
			}

			x.r.Client = allowed
			x.run()
			x.works(volumes)
		})
	}
}

// Helm deletes the Role of an application before its cluster. The driver must
// not need it to let the volumes go.
func TestReconcileRabbitmqRestore_VolumesApplicationDeletedRoleFirst(t *testing.T) {
	for _, step := range []string{rabbitmqStepStop, rabbitmqStepSwap, rabbitmqStepStart, rabbitmqStepRollback, rabbitmqStepFinish} {
		for _, jobDeleted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, RestoreJob deleted %v", step, jobDeleted), func(t *testing.T) {
				ctx := context.Background()
				x := newRmqRestore(t, 3, nil)
				if step == rabbitmqStepRollback {
					x.brokers.markers = nil
				}
				x.until(step)
				if jobDeleted {
					if err := x.r.Delete(ctx, x.rj); err != nil {
						t.Fatal(err)
					}
				}

				forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "x", nil)
				x.r.execPod = func(context.Context, string, string, io.Reader, io.Writer, ...string) error { return forbidden }
				x.r.Client = interceptor.NewClient(x.r.Client.(client.WithWatch), interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						return forbidden
					},
				})
				// The cluster is still there for a while.
				for range 3 {
					_ = x.reconcile()
				}
				if err := x.r.Delete(ctx, &rabbitmqtypes.RabbitmqCluster{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: rmqCluster}}); err != nil {
					t.Fatal(err)
				}
				for i := range 3 {
					claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: rmqNS, Name: fmt.Sprintf("persistence-%s-server-%d", rmqCluster, i)}}
					if err := x.r.Delete(ctx, claim); client.IgnoreNotFound(err) != nil {
						t.Fatal(err)
					}
				}
				x.run()

				volumes, claims := &corev1.PersistentVolumeList{}, &corev1.PersistentVolumeClaimList{}
				if err := x.r.List(ctx, volumes); err != nil || len(volumes.Items) != 0 {
					t.Errorf("%d volumes are left (%v)", len(volumes.Items), err)
				}
				if err := x.r.List(ctx, claims); err != nil || len(claims.Items) != 0 {
					t.Errorf("%d claims are left (%v)", len(claims.Items), err)
				}
				if st := x.state(); st.Step != "" {
					t.Errorf("the state is left at step %q", st.Step)
				}
			})
		}
	}
}
