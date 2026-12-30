package backupcontroller

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

func TestCNPGRecoveryTimeRefusal(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		recoveryTime string
		copy         bool
		reason       string
		message      string
	}{
		"not a timestamp":                           {recoveryTime: "yesterday", reason: "InvalidRecoveryTime", message: `"yesterday" is not a timestamp`},
		"a date without a time":                     {recoveryTime: "2026-12-30", reason: "InvalidRecoveryTime", message: "is not a timestamp"},
		"not a timestamp, into another application": {recoveryTime: "2026-12-30", copy: true, reason: "InvalidRecoveryTime"},

		"an hour in the future":         {recoveryTime: "2026-12-30T13:00:00Z", reason: "RecoveryTargetUnreachable", message: "is in the future"},
		"the future in another zone":    {recoveryTime: "2026-12-30T18:00:00+05:00", reason: "RecoveryTargetUnreachable", message: "is in the future"},
		"PostgreSQL layout with a zone": {recoveryTime: "2026-12-30 13:00:00.00000+00", reason: "RecoveryTargetUnreachable"},
		// The database's clock can run ahead of the controller's.
		"a minute in the future": {recoveryTime: "2026-12-30T12:01:00Z"},
		"now":                    {recoveryTime: "2026-12-30T12:00:00Z"},
		// Its source is still archiving, so the moment can come.
		"an hour in the future, into another application": {recoveryTime: "2026-12-30T13:00:00Z", copy: true},
		// Only the archive knows whether a base backup is old enough.
		"long before any backup": {recoveryTime: "2020-01-01T00:00:00Z"},
		// PostgreSQL reads these in its own time zone, so the bound is not known.
		"no zone, far in the future": {recoveryTime: "2999-01-01T00:00:00"},
		"no zone, PostgreSQL layout": {recoveryTime: "2999-01-01 00:00:00"},
		// Formats that are not understood here are left to CloudNativePG.
		"a date and a time in a layout of its own": {recoveryTime: "2999-01-01 00:00:00 +0300 MSK"},
		"a year of five digits":                    {recoveryTime: "12026-12-30 13:00:00+00"},
	} {
		t.Run(name, func(t *testing.T) {
			reason, message := cnpgRecoveryTimeRefusal(tc.recoveryTime, now, !tc.copy)
			if reason != tc.reason {
				t.Fatalf("reason = %q (%s), want %q", reason, message, tc.reason)
			}
			if !strings.Contains(message, tc.message) {
				t.Errorf("message = %q, want it to contain %q", message, tc.message)
			}
		})
	}
}

// The lines as CloudNativePG's instance manager wraps them.
const (
	cnpgTestRedoDone        = `{"level":"info","logger":"postgres","msg":"record","record":{"message":"redo done at 0/50000A0 system usage: CPU: user: 0.00 s"}}`
	cnpgTestLastTransaction = `{"level":"info","logger":"postgres","msg":"record","record":{"message":"last completed transaction was at log time 2026-12-30 10:07:41.123456+00"}}`
	cnpgTestFatal           = `{"level":"info","logger":"postgres","msg":"record","record":{"error_severity":"FATAL","message":"recovery ended before configured recovery target was reached"}}`
)

func TestParseCNPGRecoveryEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		log  string
		ok   bool
		want cnpgRecoveryEnd
	}{
		"ran out of WAL after a transaction": {
			log: cnpgTestRedoDone + "\n" + cnpgTestLastTransaction + "\n" + cnpgTestFatal, ok: true,
			want: cnpgRecoveryEnd{ranOutOfWAL: true, lsn: "0/50000A0", lastTransaction: "2026-12-30 10:07:41.123456+00"},
		},
		"ran out of WAL with no transaction replayed": {
			log: cnpgTestRedoDone + "\n" + cnpgTestFatal, ok: true,
			want: cnpgRecoveryEnd{ranOutOfWAL: true, lsn: "0/50000A0"},
		},
		"the last attempt in the log counts": {
			log: strings.ReplaceAll(cnpgTestRedoDone, "0/50000A0", "0/4000000") + "\n" + cnpgTestRedoDone + "\n" + cnpgTestFatal, ok: true,
			want: cnpgRecoveryEnd{ranOutOfWAL: true, lsn: "0/50000A0"},
		},
		"recovery reached its target":           {log: cnpgTestRedoDone + "\n" + cnpgTestLastTransaction},
		"the position scrolled out of the tail": {log: cnpgTestFatal},
		"another failure":                       {log: `FATAL:  could not locate required checkpoint record`},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := parseCNPGRecoveryEnd(tc.log)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("parseCNPGRecoveryEnd = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCNPGLogEndVerdict(t *testing.T) {
	end := func(lsn string) cnpgRecoveryEnd { return cnpgRecoveryEnd{ranOutOfWAL: true, lsn: lsn} }
	other := cnpgRecoveryEnd{}

	// Newest first.
	for name, tc := range map[string]struct {
		attempts []cnpgRecoveryEnd
		final    bool
	}{
		"no attempt ended":                              {},
		"one attempt ran out of WAL":                    {attempts: []cnpgRecoveryEnd{end("0/5")}},
		"two attempts ended at the same position":       {attempts: []cnpgRecoveryEnd{end("0/5"), end("0/5")}, final: true},
		"two attempts ended at different positions":     {attempts: []cnpgRecoveryEnd{end("0/5"), end("0/4")}},
		"an earlier attempt stopped short of the two":   {attempts: []cnpgRecoveryEnd{end("0/5"), end("0/5"), end("0/4")}},
		"the newest attempt failed another way":         {attempts: []cnpgRecoveryEnd{other, end("0/5"), end("0/5")}},
		"an attempt between the two failed another way": {attempts: []cnpgRecoveryEnd{end("0/5"), other, end("0/5")}},
		"an earlier attempt failed another way":         {attempts: []cnpgRecoveryEnd{end("0/5"), end("0/5"), other}, final: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, final := cnpgLogEndVerdict(tc.attempts); final != tc.final {
				t.Fatalf("final = %v, want %v", final, tc.final)
			}
		})
	}
}

func TestReconcileCNPGRestore_RefusesRecoveryTimeBeforeTouchingTheTarget(t *testing.T) {
	liveCluster := func() *cnpgtypes.Cluster {
		return &cnpgtypes.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: rtNS, Name: rtCluster}}
	}
	for name, tc := range map[string]struct {
		recoveryTime func(f time.Time) string
		reason       string
		message      string
	}{
		"not a timestamp": {
			recoveryTime: func(time.Time) string { return "yesterday" },
			reason:       "InvalidRecoveryTime", message: "is not a timestamp",
		},
		"in the future": {
			recoveryTime: func(time.Time) string { return time.Now().Add(time.Hour).UTC().Format(time.RFC3339) },
			reason:       "RecoveryTargetUnreachable", message: "is in the future",
		},
	} {
		t.Run(name, func(t *testing.T) {
			stoppedAt := time.Now().Add(-time.Hour).Truncate(time.Second)
			f := newRecoveryTimeFixture(t, rtRestoreJob(tc.recoveryTime(stoppedAt)), newPostgresApp(rtApp, rtNS), liveCluster(), rtPVC())

			got := f.reconcile()

			if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
				t.Fatalf("phase = %q (%s), want Failed", got.Status.Phase, got.Status.Message)
			}
			ready := apimeta.FindStatusCondition(got.Status.Conditions, "Ready")
			if ready == nil || ready.Reason != tc.reason {
				t.Fatalf("Ready = %+v, want reason %s", ready, tc.reason)
			}
			if !strings.Contains(got.Status.Message, tc.message) || !strings.Contains(got.Status.Message, "the target was left untouched") {
				t.Errorf("message = %q", got.Status.Message)
			}
			if !f.clusterExists() || !f.pvcExists() {
				t.Fatal("the Cluster and its PVC must survive a refused restore")
			}
			if app := f.app(); app.Spec.Bootstrap.Enabled || app.Spec.Bootstrap.NewServerName != "" {
				t.Fatalf("the app must not be patched, got bootstrap %+v", app.Spec.Bootstrap)
			}
		})
	}
}

// An earlier pass suspends the HelmRelease before it patches the app. A
// refusal that follows must not leave the application unreconciled.
func TestReconcileCNPGRestore_RefusalResumesItsOwnSuspend(t *testing.T) {
	for name, tc := range map[string]struct {
		suspendedBy string
		suspended   bool
	}{
		"suspended by this restore":  {suspendedBy: string(rtUID)},
		"suspended by somebody else": {suspended: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRecoveryTimeFixture(t, rtRestoreJob("yesterday"), newPostgresApp(rtApp, rtNS))
			hr := rtHelmRelease(metav1.ConditionTrue)
			_ = unstructured.SetNestedField(hr.Object, true, "spec", "suspend")
			if tc.suspendedBy != "" {
				hr.SetAnnotations(map[string]string{cnpgSuspendedByAnnotation: tc.suspendedBy})
			}
			if _, err := f.r.Resource(helmReleaseGVR).Namespace(rtNS).Create(f.ctx, hr, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create HelmRelease: %v", err)
			}

			if got := f.reconcile(); got.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
				t.Fatalf("phase = %q (%s), want Failed", got.Status.Phase, got.Status.Message)
			}
			hr, err := f.r.Resource(helmReleaseGVR).Namespace(rtNS).Get(f.ctx, postgresAppPrefix+rtApp, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get HelmRelease: %v", err)
			}
			if suspended, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend"); suspended != tc.suspended {
				t.Fatalf("spec.suspend = %v after the refusal, want %v", suspended, tc.suspended)
			}
		})
	}
}

// A restore that has replaced the target must finish even when its
// recoveryTime would be refused now: failing would leave the Cluster gone.
func TestReconcileCNPGRestore_DoesNotRefuseRecoveryTimeOnceBegun(t *testing.T) {
	mark := restoredServerName(rtCluster, rtUID)
	f := newRecoveryTimeFixture(t, rtRestoreJob("yesterday", rtPurged(time.Minute)),
		rtRestoredApp(mark, "yesterday"), rtRecoveryCluster(mark, "yesterday", ""))

	if got := f.reconcile(); got.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase = %q (%s), want Running", got.Status.Phase, got.Status.Message)
	}
}

func TestReconcileCNPGRestore_InPlaceFinishesAtTheEndOfTheLog(t *testing.T) {
	const recoveryTime = "2026-12-30T10:30:00Z"
	mark := restoredServerName(rtCluster, rtUID)
	fatal := cnpgTestRedoDone + "\n" + cnpgTestLastTransaction + "\n" + cnpgTestFatal

	// As the first purge left it: pinned to the backup the RestoreJob names.
	restored := rtRestoredApp(mark, recoveryTime)
	restored.Spec.Bootstrap.BackupID = "20261230T100000"
	f := newRecoveryTimeFixture(t, rtRestoreJob(recoveryTime, rtPurged(5*time.Minute)),
		restored, rtRecoveryCluster(mark, recoveryTime, ""), rtPVC(),
		rtRecoveryPod("postgres-app-1-full-recovery-aaaaa", 4*time.Minute))
	f.logs["postgres-app-1-full-recovery-aaaaa"] = fatal

	// One attempt is not taken at its word.
	got := f.reconcile()
	if cnpgRestoredToLogEnd(got) || !f.clusterExists() || f.app().Spec.Bootstrap.RecoveryTime != recoveryTime {
		t.Fatal("a single attempt must change nothing")
	}

	// A second attempt ends at the same position.
	second := rtRecoveryPod("postgres-app-1-full-recovery-bbbbb", time.Minute)
	if err := f.c.Create(f.ctx, second); err != nil {
		t.Fatalf("create second pod: %v", err)
	}
	f.logs[second.Name] = fatal

	got = f.reconcile()
	reached := apimeta.FindStatusCondition(got.Status.Conditions, restoreCondRecoveryTargetReached)
	if reached == nil || reached.Status != metav1.ConditionFalse || reached.Reason != cnpgReasonRestoredToLogEnd {
		t.Fatalf("RecoveryTargetReached = %+v, want False/%s", reached, cnpgReasonRestoredToLogEnd)
	}
	for _, want := range []string{recoveryTime, "2026-12-30 10:07:41.123456+00", "could not be read past 0/50000A0", "not restored"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("status.message = %q, want it to contain %q", got.Status.Message, want)
		}
	}
	if apimeta.IsStatusConditionTrue(got.Status.Conditions, restoreCondTargetPurged) {
		t.Fatal("TargetPurged must be cleared so the purge and the deadline start over")
	}

	// The Cluster rendered with the abandoned target goes, with its volumes.
	got = f.reconcile()
	if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase = %q (%s), want Running", got.Status.Phase, got.Status.Message)
	}
	if f.clusterExists() || f.pvcExists() {
		t.Fatal("the Cluster rendered with the abandoned recoveryTime must be purged")
	}
	app := f.app()
	if app.Spec.Bootstrap.RecoveryTime != "" || !app.Spec.Bootstrap.Enabled || app.Spec.Bootstrap.NewServerName != mark {
		t.Fatalf("the app must keep the restore and lose only its recoveryTime, got %+v", app.Spec.Bootstrap)
	}

	// The plain flow takes over: it records the purge again.
	for i := 0; i < 3 && !apimeta.IsStatusConditionTrue(got.Status.Conditions, restoreCondTargetPurged); i++ {
		got = f.reconcile()
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, restoreCondTargetPurged) {
		t.Fatalf("TargetPurged was not recorded again: %+v", got.Status.Conditions)
	}
	if app := f.app(); app.Spec.Bootstrap.RecoveryTime != "" || app.Spec.Bootstrap.BackupID != "20261230T100000" {
		t.Fatalf("the second purge must keep the recoveryTime cleared and the backup pinned, got %+v", app.Spec.Bootstrap)
	}

	// The second recovery gets a restore deadline of its own.
	if got = f.reconcile(); got.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
		t.Fatalf("phase = %q (%s), want Running while the second recovery runs", got.Status.Phase, got.Status.Message)
	}

	// The chart renders a Cluster without the target; it becomes healthy.
	if err := f.c.Create(f.ctx, rtRecoveryCluster(mark, "", cnpgClusterHealthyPhase)); err != nil {
		t.Fatalf("create recovered Cluster: %v", err)
	}
	for i := 0; i < 3 && got.Status.Phase == backupsv1alpha1.RestoreJobPhaseRunning; i++ {
		got = f.reconcile()
	}
	if got.Status.Phase != backupsv1alpha1.RestoreJobPhaseSucceeded {
		t.Fatalf("phase = %q (%s), want Succeeded", got.Status.Phase, got.Status.Message)
	}
	if !strings.Contains(got.Status.Message, "the end of the readable archived WAL instead") || !cnpgRestoredToLogEnd(got) {
		t.Fatalf("a Succeeded restore must still say it did not stop at the recoveryTime, got message %q", got.Status.Message)
	}
	if !f.clusterExists() {
		t.Fatal("the recovered Cluster must not be purged")
	}
}

func TestReconcileCNPGRestore_InPlaceLogEndCases(t *testing.T) {
	const recoveryTime = "2026-12-30T10:30:00Z"
	mark := restoredServerName(rtCluster, rtUID)
	fatal := cnpgTestRedoDone + "\n" + cnpgTestFatal
	fixture := func(t *testing.T, pods ...client.Object) *recoveryTimeFixture {
		return newRecoveryTimeFixture(t, rtRestoreJob(recoveryTime, rtPurged(10*time.Minute)),
			append([]client.Object{rtRestoredApp(mark, recoveryTime), rtRecoveryCluster(mark, recoveryTime, "")}, pods...)...)
	}
	untouched := func(t *testing.T, f *recoveryTimeFixture, why string) {
		t.Helper()
		if got := f.reconcile(); cnpgRestoredToLogEnd(got) || !f.clusterExists() {
			t.Fatal(why)
		}
	}

	t.Run("two attempts that agree move the restore to the end of the log", func(t *testing.T) {
		f := fixture(t, rtRecoveryPod("p1", 4*time.Minute), rtRecoveryPod("p2", time.Minute))
		f.logs["p1"], f.logs["p2"] = fatal, fatal
		got := f.reconcile()
		if !cnpgRestoredToLogEnd(got) {
			t.Fatalf("want the restore moved to the end of the log, conditions %+v", got.Status.Conditions)
		}
		if !strings.Contains(got.Status.Message, "no transaction after the base backup was read") {
			t.Errorf("message = %q", got.Status.Message)
		}
	})

	t.Run("a single attempt is left to the deadline, however old", func(t *testing.T) {
		f := fixture(t, rtRecoveryPod("p1", 4*time.Minute))
		f.logs["p1"] = fatal
		untouched(t, f, "one attempt can have stopped short of WAL that is in the archive")
	})

	t.Run("a newer attempt that failed another way leaves it unconfirmed", func(t *testing.T) {
		f := fixture(t, rtRecoveryPod("p1", 4*time.Minute), rtRecoveryPod("p2", 3*time.Minute), rtRecoveryPod("p3", time.Minute))
		f.logs["p1"], f.logs["p2"] = fatal, fatal
		f.logs["p3"] = "FATAL: could not connect to the object store"
		untouched(t, f, "the archive may not be what the two earlier attempts saw")
	})

	t.Run("an attempt still running is not counted", func(t *testing.T) {
		running := rtRecoveryPod("p3", time.Minute)
		running.Status.Phase = corev1.PodRunning
		f := fixture(t, rtRecoveryPod("p1", 4*time.Minute), rtRecoveryPod("p2", 3*time.Minute), running)
		f.logs["p1"], f.logs["p2"] = fatal, fatal
		f.logs["p3"] = "LOG: starting point-in-time recovery"
		if got := f.reconcile(); !cnpgRestoredToLogEnd(got) {
			t.Fatalf("two attempts that agree are enough while a third runs, conditions %+v", got.Status.Conditions)
		}
	})

	t.Run("pods older than the Cluster belong to an earlier restore", func(t *testing.T) {
		f := fixture(t, rtRecoveryPod("p1", rtClusterAge+time.Hour), rtRecoveryPod("p2", time.Minute))
		f.logs["p1"], f.logs["p2"] = fatal, fatal
		untouched(t, f, "an attempt of an earlier restore must not confirm this one")
	})

	t.Run("attempts that ended at different positions are not trusted", func(t *testing.T) {
		f := fixture(t, rtRecoveryPod("p1", 4*time.Minute), rtRecoveryPod("p2", time.Minute))
		f.logs["p1"] = strings.ReplaceAll(fatal, "0/50000A0", "0/4000000")
		f.logs["p2"] = fatal
		untouched(t, f, "a recovery that stopped short once must be left to the deadline")
	})

	t.Run("a healthy Cluster is left alone", func(t *testing.T) {
		f := newRecoveryTimeFixture(t, rtRestoreJob(recoveryTime, rtPurged(10*time.Minute)),
			rtRestoredApp(mark, recoveryTime), rtRecoveryCluster(mark, recoveryTime, cnpgClusterHealthyPhase),
			rtRecoveryPod("p1", 4*time.Minute), rtRecoveryPod("p2", time.Minute))
		f.logs["p1"], f.logs["p2"] = fatal, fatal
		got := f.reconcile()
		if cnpgRestoredToLogEnd(got) || !f.clusterExists() {
			t.Fatal("a recovery that converged must not be replaced")
		}
	})

	t.Run("a restore into another application keeps its target", func(t *testing.T) {
		const copyApp, copyCluster = "copy", "postgres-copy"
		copyMark := restoredServerName(copyCluster, rtUID)
		rj := rtRestoreJob(recoveryTime, rtPurged(10*time.Minute))
		apiGroup := backupsv1alpha1.DefaultApplicationAPIGroup
		rj.Spec.TargetApplicationRef = &corev1.TypedLocalObjectReference{APIGroup: &apiGroup, Kind: postgresAppKind, Name: copyApp}
		app := newPostgresApp(copyApp, rtNS)
		app.Spec.Bootstrap.Enabled, app.Spec.Bootstrap.NewServerName, app.Spec.Bootstrap.RecoveryTime = true, copyMark, recoveryTime
		cluster := rtRecoveryCluster(copyMark, recoveryTime, "")
		cluster.Name = copyCluster
		p1, p2 := rtRecoveryPod("p1", 4*time.Minute), rtRecoveryPod("p2", time.Minute)
		p1.Labels[cnpgClusterLabel], p2.Labels[cnpgClusterLabel] = copyCluster, copyCluster
		f := newRecoveryTimeFixture(t, rj, app, cluster, p1, p2)
		f.logs["p1"], f.logs["p2"] = fatal, fatal
		got := f.reconcile()
		if cnpgRestoredToLogEnd(got) {
			t.Fatal("the source of a copy restore still archives, so the end of its log is not the requested moment")
		}
		if err := f.c.Get(f.ctx, client.ObjectKey{Namespace: rtNS, Name: copyCluster}, &cnpgtypes.Cluster{}); err != nil {
			t.Fatalf("the copy's Cluster must stay: %v", err)
		}
	})
}
