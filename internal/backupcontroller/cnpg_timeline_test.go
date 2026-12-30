// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

func gzipped(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestCNPGRestoreTimeline(t *testing.T) {
	const (
		wals = "p/srv/wals/"
		// As PostgreSQL 18 writes it, blank lines included.
		history3 = "1\t0/3000158\treached consistency\n\n2\t0/C0000A0\tno recovery target specified\n"
	)
	for name, tc := range map[string]struct {
		beginWal, endLSN string
		archive          archive
		noCredentials    bool
		state            cnpgTimelineState
		tli, message     string
	}{
		"timeline 1 needs no history": {
			beginWal: "000000010000000000000003", archive: archive{err: errors.New("not asked")},
			state: cnpgTimelineSelected, tli: "1",
		},
		"timeline 1 next to a newer one": {
			beginWal: "000000010000000000000003", archive: archive{keys: []string{wals + "00000002.history.gz"}},
			state: cnpgTimelineSelected, tli: "1",
		},
		"history archived": {
			beginWal: "0000001A0000000000000003", archive: archive{keys: []string{wals + "0000001A.history", wals + "0000001B.history"}},
			state: cnpgTimelineSelected, tli: "26",
		},
		"history lost, newest timeline": {
			beginWal: "000000020000000000000007", archive: archive{keys: []string{wals + "00000001.history", wals + "00000003.history.tmp", "p/srv/wals2/00000003.history"}},
			state: cnpgTimelineSelected, message: "no next one",
		},
		"history lost, continued after the backup": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{contents: map[string]string{wals + "00000003.history.gz": gzipped(t, history3)}},
			state:   cnpgTimelineSelected, tli: "3", message: "timeline 3 continues it",
		},
		"history lost, left exactly at the end of the backup": {
			beginWal: "00000002000000000000000C", endLSN: "0/C0000A0",
			archive: archive{contents: map[string]string{wals + "00000003.history": history3}},
			state:   cnpgTimelineSelected, tli: "3",
		},
		"history lost, left before the backup ended": {
			beginWal: "00000002000000000000000C", endLSN: "0/C0000A1",
			archive: archive{contents: map[string]string{wals + "00000003.history": history3}},
			state:   cnpgTimelineLost, message: "none of the newer timelines",
		},
		"history lost, only a later timeline continues it": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{contents: map[string]string{
				wals + "00000003.history": "1\t0/3000158\tx\n",
				wals + "00000004.history": history3,
			}},
			state: cnpgTimelineSelected, tli: "4",
		},
		"history lost, end of the backup unknown": {
			beginWal: "000000020000000000000007",
			archive:  archive{contents: map[string]string{wals + "00000003.history": history3}},
			state:    cnpgTimelineLost, message: "does not record where it ends",
		},
		"history in a compression the controller cannot read": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{keys: []string{wals + "00000003.history.lz4"}},
			state:   cnpgTimelineLost, message: ".lz4",
		},
		"a later history the controller can read": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{keys: []string{wals + "00000003.history.lz4"}, contents: map[string]string{wals + "00000004.history": history3}},
			state:   cnpgTimelineSelected, tli: "4",
		},
		// PostgreSQL stops looking for newer timelines at the first gap.
		"history lost, next timeline missing": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{contents: map[string]string{wals + "00000004.history": "2\t0/6000000\tx\n"}},
			state:   cnpgTimelineSelected, message: "no next one",
		},
		"broken history": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{contents: map[string]string{wals + "00000003.history": "2\tgarbage\tx\n"}},
			state:   cnpgTimelineUnknown, message: "not a WAL position",
		},
		"listing fails": {
			beginWal: "000000020000000000000007", archive: archive{err: errors.New("connection refused")},
			state: cnpgTimelineUnknown, message: "connection refused",
		},
		"reading fails": {
			beginWal: "000000020000000000000007", endLSN: "0/7000158",
			archive: archive{keys: []string{wals + "00000003.history"}, readErr: errors.New("connection reset")},
			state:   cnpgTimelineUnknown, message: "connection reset",
		},
		"no credentials to read with": {
			beginWal: "000000020000000000000007", noCredentials: true,
			state: cnpgTimelineNotChecked, message: "no history file confirms",
		},
		"timeline not recorded": {
			state: cnpgTimelineNotChecked, message: "does not record its timeline",
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := archiveTemplate("s3://bucket/p/")
			if tc.noCredentials {
				store.S3Credentials = nil
			}
			s := objectStore{
				reader:    newCNPGStrategyTestClient(t, newPostgresApp("app", "tenant")),
				newLister: func(s3Connection) (s3ObjectLister, error) { return tc.archive, nil },
			}
			source := &cnpgtypes.Backup{Status: cnpgtypes.BackupStatus{BeginWal: tc.beginWal, EndLSN: tc.endLSN}}
			state, tli, message := s.cnpgRestoreTimeline(context.Background(), "tenant", &store, "srv", source)
			if state != tc.state || tli != tc.tli || !strings.Contains(message, tc.message) {
				t.Fatalf("got state %d, targetTLI %q, %q; want %d, %q, %q", state, tli, message, tc.state, tc.tli, tc.message)
			}
		})
	}
}

// A Cluster is deleted only for a recovery that can reach the backup.
func TestReconcileCNPGRestore_ChecksTheTimelineBeforeThePurge(t *testing.T) {
	const (
		wal  = "00000002000000000000000C"
		wals = "srv/wals/"
	)
	base := []string{"srv/base/id/backup.info", wals + wal[:16] + "/" + wal + ".gz"}
	restore := func(t *testing.T, a archive) *closingWALRestore {
		f := newClosingWALRestore(t, time.Now(), nil, &cnpgtypes.Backup{
			ObjectMeta: metav1.ObjectMeta{Namespace: rolloutNS, Name: "gone"},
			Status:     cnpgtypes.BackupStatus{Phase: cnpgBackupPhaseComplete, BackupID: "id", BeginWal: wal, EndWal: wal, EndLSN: "0/C000158"},
		})
		f.r.newS3ObjectLister = func(s3Connection) (s3ObjectLister, error) { return a, nil }
		rj := &backupsv1alpha1.RestoreJob{}
		key := client.ObjectKey{Namespace: rolloutNS, Name: "rj"}
		if err := f.c.Get(context.Background(), key, rj); err != nil {
			t.Fatal(err)
		}
		rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"targetImmediate":true}`)}
		if err := f.c.Update(context.Background(), rj); err != nil {
			t.Fatal(err)
		}
		return f
	}
	// A pass that stopped between suspending the HelmRelease and patching the
	// app leaves it suspended.
	suspend := func(t *testing.T, f *closingWALRestore) {
		if err := f.r.setCNPGRestoreHRSuspended(context.Background(), rolloutNS, postgresAppPrefix+rolloutApp, true, "rj-uid"); err != nil {
			t.Fatal(err)
		}
	}
	suspended := func(t *testing.T, f *closingWALRestore) bool {
		hr, err := f.r.Resource(helmReleaseGVR).Namespace(rolloutNS).Get(context.Background(), postgresAppPrefix+rolloutApp, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		s, _, _ := unstructured.NestedBool(hr.Object, "spec", "suspend")
		return s
	}
	targetTLI := func(t *testing.T, f *closingWALRestore) string {
		app := &postgresapp.Postgres{}
		if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: rolloutNS, Name: rolloutApp}, app); err != nil {
			t.Fatal(err)
		}
		return app.Spec.Bootstrap.TargetTLI
	}

	t.Run("a timeline that leads to the backup", func(t *testing.T) {
		f := restore(t, archive{keys: base, contents: map[string]string{wals + "00000003.history": "2\t0/D000000\tx\n"}})
		if rj, kept := f.pass(nil); kept || targetTLI(t, f) != "3" || !apimeta.IsStatusConditionTrue(rj.Status.Conditions, restoreCondRecoveryTimeline) {
			t.Fatalf("Cluster kept = %v, targetTLI = %q, conditions = %+v", kept, targetTLI(t, f), rj.Status.Conditions)
		}
	})

	t.Run("none leads to the backup", func(t *testing.T) {
		f := restore(t, archive{keys: base, contents: map[string]string{wals + "00000003.history": "2\t0/C000000\tx\n"}})
		suspend(t, f)
		rj, kept := f.pass(nil)
		if !kept || suspended(t, f) || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "left untouched") {
			t.Fatalf("Cluster kept = %v, phase = %q (%s)", kept, rj.Status.Phase, rj.Status.Message)
		}
	})

	t.Run("the archive stops answering", func(t *testing.T) {
		f := restore(t, archive{keys: append([]string{wals + "00000003.history"}, base...), readErr: errors.New("connection reset")})
		suspend(t, f)
		if rj, kept := f.pass(nil); !kept || suspended(t, f) || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseRunning {
			t.Fatalf("Cluster kept = %v, phase = %q (%s)", kept, rj.Status.Phase, rj.Status.Message)
		}
		rj, kept := f.pass(func(rj *backupsv1alpha1.RestoreJob) {
			apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondRecoveryTimeline).LastTransitionTime = metav1.NewTime(time.Now().Add(-cnpgWALArchiveDeadline - time.Minute))
		})
		if !kept || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed || !strings.Contains(rj.Status.Message, "connection reset") {
			t.Fatalf("Cluster kept = %v, phase = %q (%s)", kept, rj.Status.Phase, rj.Status.Message)
		}
	})

	t.Run("the base backup is not in the archive", func(t *testing.T) {
		f := restore(t, archive{keys: base[1:]})
		suspend(t, f)
		rj, kept := f.pass(nil)
		cond := apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondWALArchiveReady)
		if !kept || cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Message, "base backup id") {
			t.Fatalf("Cluster kept = %v, condition = %+v", kept, cond)
		}
		rj, kept = f.pass(func(rj *backupsv1alpha1.RestoreJob) {
			apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondWALArchiveReady).LastTransitionTime = metav1.NewTime(time.Now().Add(-cnpgWALArchiveDeadline - time.Minute))
		})
		if !kept || suspended(t, f) || rj.Status.Phase != backupsv1alpha1.RestoreJobPhaseFailed {
			t.Fatalf("Cluster kept = %v, HelmRelease suspended = %v, phase = %q", kept, suspended(t, f), rj.Status.Phase)
		}
	})

	t.Run("a recoveryTime the backup cannot serve does not need its base backup", func(t *testing.T) {
		f := restore(t, archive{keys: base[1:]})
		rj := &backupsv1alpha1.RestoreJob{}
		if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: rolloutNS, Name: "rj"}, rj); err != nil {
			t.Fatal(err)
		}
		rj.Spec.Options = &runtime.RawExtension{Raw: []byte(`{"recoveryTime":"2020-01-01T00:00:00Z"}`)}
		if err := f.c.Update(context.Background(), rj); err != nil {
			t.Fatal(err)
		}
		if rj, kept := f.pass(nil); kept {
			t.Fatalf("the Cluster was kept, conditions = %+v", rj.Status.Conditions)
		}
	})

	t.Run("an archive the controller cannot address", func(t *testing.T) {
		f := restore(t, archive{})
		f.backup.Spec.DriverMetadata[cnpgEndpointURLKey] = "https://s3.example/storage/v1"
		rj, kept := f.pass(nil)
		cond := apimeta.FindStatusCondition(rj.Status.Conditions, restoreCondRecoveryTimeline)
		if kept || targetTLI(t, f) != "" || cond == nil || cond.Status != metav1.ConditionUnknown || !strings.Contains(cond.Message, "no history file confirms") {
			t.Fatalf("Cluster kept = %v, targetTLI = %q, condition = %+v", kept, targetTLI(t, f), cond)
		}
	})
}
