package backupcontroller

import (
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
