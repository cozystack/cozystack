package backupcontroller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

func preflightJob(ready *metav1.Condition) *backupsv1alpha1.BackupJob {
	j := &backupsv1alpha1.BackupJob{
		// Older than every bound: age alone must not fail a job.
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: "bj", CreationTimestamp: metav1.NewTime(time.Now().Add(-48 * time.Hour))},
		Spec: backupsv1alpha1.BackupJobSpec{
			BackupClassName: "custom",
			ApplicationRef:  corev1.TypedLocalObjectReference{APIGroup: new("apps.cozystack.io"), Kind: "Postgres", Name: "pg"},
		},
	}
	if ready != nil {
		j.Status.Conditions = []metav1.Condition{*ready}
	}
	return j
}

func preflightClass(strategyGroup *string) *backupsv1alpha1.BackupClass {
	return &backupsv1alpha1.BackupClass{
		ObjectMeta: metav1.ObjectMeta{Name: "custom"},
		Spec: backupsv1alpha1.BackupClassSpec{Strategies: []backupsv1alpha1.BackupClassStrategy{{
			Application: backupsv1alpha1.ApplicationSelector{APIGroup: new("apps.cozystack.io"), Kind: "Postgres"},
			StrategyRef: corev1.TypedLocalObjectReference{APIGroup: strategyGroup, Kind: strategyv1alpha1.CNPGStrategyKind, Name: "s"},
		}}},
	}
}

func readyFalseSince(reason string, age time.Duration) *metav1.Condition {
	return &metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: "seeded",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
	}
}

func reconcilePreflight(t *testing.T, cfg BackupCredentialsConfig, objs ...client.Object) (*backupsv1alpha1.BackupJob, reconcile.Result) {
	t.Helper()
	c := newBackupJobTestClient(t, objs...)
	if err := strategyv1alpha1.AddToScheme(c.Scheme()); err != nil {
		t.Fatalf("register strategies: %v", err)
	}
	key := types.NamespacedName{Namespace: "tenant-acme", Name: "bj"}
	res, err := (&BackupJobReconciler{Client: c, CredentialsConfig: cfg}).Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	got := &backupsv1alpha1.BackupJob{}
	if err := c.Get(context.Background(), key, got); err != nil {
		t.Fatalf("get BackupJob: %v", err)
	}
	return got, res
}

// TestReconcile_PreflightWaitIsBounded: a job waiting for its BackupClass or
// for the storage credentials fails once that one wait has lasted the
// deadline, whatever the job's age and whatever it waited for before.
func TestReconcile_PreflightWaitIsBounded(t *testing.T) {
	const past, within = StrategyNotReadyDeadline + time.Minute, StrategyNotReadyDeadline - time.Minute
	platform := new(strategyv1alpha1.GroupVersion.Group)
	for _, wait := range []struct {
		reason string
		cause  string
		objs   []client.Object
	}{
		{reason: "BackupClassNotFound", cause: `BackupClass "custom"`},
		{reason: "CredentialsProjectionPending", cause: "backup credentials", objs: []client.Object{preflightClass(platform)}},
	} {
		for _, tc := range []struct {
			name       string
			ready      *metav1.Condition
			wantFailed bool
		}{
			{name: "first seen", ready: nil},
			{name: "within the deadline", ready: readyFalseSince(wait.reason, within)},
			{name: "past the deadline", ready: readyFalseSince(wait.reason, past), wantFailed: true},
			{name: "after a longer wait for a restore", ready: readyFalseSince(ConditionReasonRestoreInProgress, past)},
		} {
			t.Run(wait.reason+"/"+tc.name, func(t *testing.T) {
				got, res := reconcilePreflight(t, defaultCfg(), append([]client.Object{preflightJob(tc.ready)}, wait.objs...)...)
				ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
				if ready == nil {
					t.Fatal("no Ready condition")
				}
				if tc.wantFailed {
					if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || res.RequeueAfter != 0 {
						t.Fatalf("phase = %q, result = %+v, want Failed for good", got.Status.Phase, res)
					}
					for _, want := range []string{wait.cause, StrategyNotReadyDeadline.String()} {
						if !strings.Contains(ready.Message, want) {
							t.Errorf("Ready message %q does not mention %q", ready.Message, want)
						}
					}
					return
				}
				if got.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed || res.RequeueAfter == 0 {
					t.Fatalf("phase = %q (%s), result = %+v, want a requeue", got.Status.Phase, got.Status.Message, res)
				}
				if ready.Reason != wait.reason {
					t.Fatalf("Ready reason = %q, want %q", ready.Reason, wait.reason)
				}
				if tc.ready == nil || tc.ready.Reason != wait.reason {
					if time.Since(ready.LastTransitionTime.Time) > time.Minute {
						t.Errorf("the wait counts from %s, want now", ready.LastTransitionTime)
					}
				} else if time.Since(ready.LastTransitionTime.Time) < within-time.Minute {
					t.Errorf("the wait restarted at %s, want its first pass kept", ready.LastTransitionTime)
				}
			})
		}
	}
}

// TestReconcile_PreflightWaitEndsWhenResolved: a wait that is over leaves no
// condition behind, or the next one would inherit its start and fail at once.
func TestReconcile_PreflightWaitEndsWhenResolved(t *testing.T) {
	const long = 2 * StrategyNotReadyDeadline
	platform := new(strategyv1alpha1.GroupVersion.Group)
	for _, reason := range []string{"BackupClassNotFound", "CredentialsProjectionPending"} {
		t.Run(reason, func(t *testing.T) {
			job := preflightJob(readyFalseSince(reason, long))
			// Started, so the driver goes on to its missing Strategy, whose
			// condition shows whether the start of the old wait was inherited.
			now := metav1.Now()
			job.Status.StartedAt = &now
			got, _ := reconcilePreflight(t, defaultCfg(), job, preflightClass(platform), flatSourceSecret())
			if got.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
				t.Fatalf("BackupJob failed: %s", got.Status.Message)
			}
			ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
			if ready != nil && (ready.Reason == reason || time.Since(ready.LastTransitionTime.Time) > time.Minute) {
				t.Fatalf("Ready = %+v, want the finished wait gone", ready)
			}
		})
	}
}

// TestReconcile_StartedJobKeepsItsDriverWithoutCredentials: credentials were
// projected before the run started, so losing their source later does not take
// the run away from the driver, which alone can end the work it created.
func TestReconcile_StartedJobKeepsItsDriverWithoutCredentials(t *testing.T) {
	job := preflightJob(readyFalseSince(reasonCredentialsProjectionPending, 2*StrategyNotReadyDeadline))
	now := metav1.Now()
	job.Status.StartedAt = &now
	got, res := reconcilePreflight(t, defaultCfg(), job, preflightClass(new(strategyv1alpha1.GroupVersion.Group)))
	if got.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed || res.RequeueAfter == 0 {
		t.Fatalf("phase = %q (%s), result = %+v, want a requeue", got.Status.Phase, got.Status.Message, res)
	}
	// The class names a Strategy that does not exist, which only the driver sees.
	if ready := meta.FindStatusCondition(got.Status.Conditions, "Ready"); ready == nil || ready.Reason != "StrategyNotReady" {
		t.Fatalf("Ready = %+v, want the one the driver writes", ready)
	}
}

// TestReconcile_StartedJobFailsOnMalformedCredentials: that never heals, so a
// started run ends on it like any other.
func TestReconcile_StartedJobFailsOnMalformedCredentials(t *testing.T) {
	job := preflightJob(nil)
	now := metav1.Now()
	job.Status.StartedAt = &now
	source := flatSourceSecret()
	source.Data = map[string][]byte{"unexpected": []byte("x")}
	got, _ := reconcilePreflight(t, defaultCfg(), job, preflightClass(new(strategyv1alpha1.GroupVersion.Group)), source)
	if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || !strings.Contains(got.Status.Message, "backup credentials") {
		t.Fatalf("phase = %q (%s), want Failed on the credentials", got.Status.Phase, got.Status.Message)
	}
}

// TestReconcile_StartedJobWithoutItsClassEndsItsCNPGBackup: a run whose
// BackupClass is gone cannot reach its driver, so failing it also ends its
// cnpg.io/Backup, which would hold every later backup of the Cluster.
func TestReconcile_StartedJobWithoutItsClassEndsItsCNPGBackup(t *testing.T) {
	const past, within = StrategyNotReadyDeadline + time.Minute, StrategyNotReadyDeadline - time.Minute
	for _, tc := range []struct {
		name       string
		phase      string
		waited     time.Duration
		noCRD      bool
		wantFailed bool
		wantKept   bool
	}{
		{name: "running, within the deadline", phase: "running", waited: within, wantKept: true},
		{name: "running", phase: "running", waited: past, wantFailed: true},
		{name: "not picked up yet", phase: "", waited: past, wantFailed: true},
		{name: "completed", phase: "completed", waited: past, wantFailed: true, wantKept: true},
		{name: "failed", phase: "failed", waited: past, wantFailed: true, wantKept: true},
		{name: "no CloudNativePG", phase: "running", waited: past, noCRD: true, wantFailed: true, wantKept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, _ := newPendingBoundFixture(t, tc.phase, nil)
			key := client.ObjectKey{Namespace: rolloutNS, Name: "bj"}
			j := &backupsv1alpha1.BackupJob{}
			if err := f.c.Get(ctx, key, j); err != nil {
				t.Fatalf("get BackupJob: %v", err)
			}
			j.Status.Conditions = []metav1.Condition{*readyFalseSince(reasonBackupClassNotFound, tc.waited)}
			if err := f.c.Status().Update(ctx, j); err != nil {
				t.Fatalf("seed the wait: %v", err)
			}
			if tc.noCRD {
				f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
					List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*cnpgtypes.BackupList); ok {
							return &meta.NoKindMatchError{}
						}
						return cl.List(ctx, list, opts...)
					},
				})
			}
			if _, err := f.r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			if err := f.c.Get(ctx, key, j); err != nil {
				t.Fatalf("get BackupJob: %v", err)
			}
			if failed := j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed; failed != tc.wantFailed {
				t.Fatalf("phase = %q (%s), want failed = %v", j.Status.Phase, j.Status.Message, tc.wantFailed)
			}
			backups := &cnpgtypes.BackupList{}
			if err := f.c.List(ctx, backups, client.InNamespace(rolloutNS)); err != nil {
				t.Fatalf("list cnpg.io/Backups: %v", err)
			}
			if kept := len(backups.Items) == 1; kept != tc.wantKept {
				t.Fatalf("cnpg.io/Backup kept = %v, want %v", kept, tc.wantKept)
			}
			if tc.wantFailed && !strings.Contains(j.Status.Message, "BackupClass") {
				t.Errorf("message %q does not name the cause", j.Status.Message)
			}
		})
	}
}

// TestReconcile_StrategyRefWithoutAPIGroupIsTerminal: a strategyRef with no
// apiGroup names no strategy controller, this one or a third party's, so the
// job says so instead of staying without a phase.
func TestReconcile_StrategyRefWithoutAPIGroupIsTerminal(t *testing.T) {
	for name, group := range map[string]*string{"unset": nil, "empty": new("")} {
		t.Run(name, func(t *testing.T) {
			got, res := reconcilePreflight(t, BackupCredentialsConfig{}, preflightJob(nil), preflightClass(group))
			if got.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed || res.RequeueAfter != 0 {
				t.Fatalf("phase = %q, result = %+v, want Failed for good", got.Status.Phase, res)
			}
			for _, want := range []string{"apiGroup", `BackupClass "custom"`, strategyv1alpha1.GroupVersion.Group} {
				if !strings.Contains(got.Status.Message, want) {
					t.Errorf("message %q does not mention %q", got.Status.Message, want)
				}
			}
		})
	}
}
