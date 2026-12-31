package backupcontroller

import (
	"context"
	"fmt"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

const (
	// False with reason cnpgReasonRestoredToLogEnd on a RestoreJob whose
	// recoveryTime no archived transaction follows, and which therefore
	// restores to the end of the archived WAL instead.
	restoreCondRecoveryTargetReached = "RecoveryTargetReached"
	cnpgReasonRestoredToLogEnd       = "RestoredToEndOfLog"

	// Reason of TargetPurged=False while the Cluster rendered with the
	// abandoned recoveryTime is being replaced.
	cnpgReasonReplacingForLogEnd = "ReplacingForEndOfLog"

	// How far ahead of the controller's clock a recoveryTime may lie before an
	// in-place restore to it is refused. PostgreSQL compares the moment with
	// commit times taken from the database's clock, which can run ahead of
	// this one.
	cnpgRecoveryTimeClockTolerance = 5 * time.Minute
)

// cnpgRecoveryTimeShape is what every timestamp CloudNativePG accepts starts
// with: a date and a time of day with seconds (machinery pkg/types
// ParseTargetTime, which tries lib/pq's ParseTimestamp and three Go layouts).
var cnpgRecoveryTimeShape = regexp.MustCompile(`^[0-9]{4,}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}`)

// Layouts with a time zone among those CloudNativePG accepts in
// recoveryTarget.targetTime. A value without one is read by PostgreSQL in its
// own time zone, and one in another layout is not understood here, so neither
// is compared with the clock.
var cnpgRecoveryTimeZonedLayouts = []string{time.RFC3339, "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05Z07"}

// cnpgRecoveryTimeRefusal says why a restore to recoveryTime cannot succeed,
// with the Ready reason to report it under, or returns "" when nothing rules
// it out. It refuses only what is certain to fail, and leaves the rest to
// CloudNativePG and PostgreSQL as before:
//
//   - A value that is not a date and a time: CloudNativePG rejects the
//     Cluster at admission. Any other format is passed on unjudged.
//   - A moment in the future, for an in-place restore only: nothing writes to
//     its archive once the Cluster is purged, so no transaction can follow the
//     moment. The source of a restore into another application is still
//     archiving, and such a restore converges once the moment has passed.
//
// A moment before every base backup cannot succeed either, but only the
// archive knows which base backups it holds: a deleted Backup leaves its base
// backup there, and the plugin still starts from it.
func cnpgRecoveryTimeRefusal(recoveryTime string, now time.Time, inPlace bool) (reason, message string) {
	if !cnpgRecoveryTimeShape.MatchString(recoveryTime) {
		return "InvalidRecoveryTime", fmt.Sprintf(
			"spec.options.recoveryTime %q is not a timestamp (RFC3339, for example 2006-01-02T15:04:05Z)", recoveryTime)
	}
	if !inPlace {
		return "", ""
	}
	for _, layout := range cnpgRecoveryTimeZonedLayouts {
		moment, err := time.Parse(layout, recoveryTime)
		if err != nil {
			continue
		}
		if moment.After(now.Add(cnpgRecoveryTimeClockTolerance)) {
			return "RecoveryTargetUnreachable", fmt.Sprintf(
				"spec.options.recoveryTime %s is in the future (the controller's clock reads %s), so no archived transaction can follow it",
				recoveryTime, now.UTC().Format(time.RFC3339))
		}
		break
	}
	return "", ""
}

// cnpgRecoveryEnd is how far a recovery attempt got before PostgreSQL gave
// up on its recovery target.
type cnpgRecoveryEnd struct {
	pod string
	// ranOutOfWAL is false for an attempt that ended some other way, or whose
	// log could not be read.
	ranOutOfWAL bool
	// lsn is where redo ended.
	lsn string
	// lastTransaction is when the last replayed transaction ended, as
	// PostgreSQL prints it, or "" when the replayed WAL holds none.
	lastTransaction string
}

// PostgreSQL prints both right before the FATAL, on purpose (xlogrecovery.c,
// PerformWalRecovery: "This check is intentionally after the above log
// messages that indicate how far recovery went").
var (
	cnpgRedoDoneLog        = regexp.MustCompile(`redo done at ([0-9A-Fa-f]+/[0-9A-Fa-f]+)`)
	cnpgLastTransactionLog = regexp.MustCompile(`last completed transaction was at log time ([0-9]{4}-[0-9]{2}-[0-9]{2} [0-9:.]+(?:[+-][0-9:]+)?)`)
)

// parseCNPGRecoveryEnd reads where a recovery attempt ended from its log.
// ok is false unless the log carries the unreachable-target FATAL together
// with the position redo ended at: without the position two attempts cannot
// be compared.
func parseCNPGRecoveryEnd(recoveryLog string) (end cnpgRecoveryEnd, ok bool) {
	if !logIndicatesRecoveryTargetUnreachable(recoveryLog) {
		return end, false
	}
	redo := cnpgRedoDoneLog.FindAllStringSubmatch(recoveryLog, -1)
	if len(redo) == 0 {
		return end, false
	}
	end.ranOutOfWAL = true
	end.lsn = redo[len(redo)-1][1]
	if last := cnpgLastTransactionLog.FindAllStringSubmatch(recoveryLog, -1); len(last) > 0 {
		end.lastTransaction = last[len(last)-1][1]
	}
	return end, true
}

// cnpgRecoveryAttempts returns, newest first, the recovery attempts of the
// Cluster created at since that have ended. Pods older than the Cluster are
// left from an earlier restore of the same name.
func (r *RestoreJobReconciler) cnpgRecoveryAttempts(ctx context.Context, namespace, clusterName string, since metav1.Time) ([]cnpgRecoveryEnd, error) {
	if r.Clientset == nil && r.readPodLog == nil {
		return nil, nil
	}
	readLog := r.readPodLog
	if readLog == nil {
		readLog = r.readPodContainerLog
	}
	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, client.InNamespace(namespace), client.MatchingLabels{cnpgClusterLabel: clusterName}); err != nil {
		return nil, fmt.Errorf("list pods for cluster %s/%s: %w", namespace, clusterName, err)
	}
	var attempts []cnpgRecoveryEnd
	for _, p := range recoveryPodsToInspect(podList.Items) {
		if p.CreationTimestamp.Before(&since) {
			continue
		}
		recoveryLog, err := readLog(ctx, p.Namespace, p.Name, cnpgRecoveryContainerName)
		end, ok := cnpgRecoveryEnd{}, false
		if err == nil {
			end, ok = parseCNPGRecoveryEnd(recoveryLog)
		}
		// An attempt still running says nothing yet.
		if !ok && p.Status.Phase != corev1.PodFailed && p.Status.Phase != corev1.PodSucceeded {
			continue
		}
		end.pod = p.Name
		attempts = append(attempts, end)
	}
	return attempts, nil
}

// cnpgLogEndVerdict decides whether the recovery attempts of an in-place
// restore, whose archive nothing writes to once the Cluster is purged, have
// read that archive to its end.
//
// restore_command reports a failed download the way it reports the end of
// the archive, so one attempt can stop short of WAL that is there, and a
// replay without the target would then pass the requested moment. The two
// newest attempts must therefore both have run out of WAL at the same
// position, and no attempt may have run out of it anywhere else. Anything
// less leaves the restore to its deadline.
func cnpgLogEndVerdict(attempts []cnpgRecoveryEnd) (end cnpgRecoveryEnd, final bool) {
	if len(attempts) < 2 || !attempts[0].ranOutOfWAL || !attempts[1].ranOutOfWAL {
		return end, false
	}
	end = attempts[0]
	for _, other := range attempts[1:] {
		if other.ranOutOfWAL && other.lsn != end.lsn {
			return end, false
		}
	}
	return end, true
}

func cnpgRestoredToLogEnd(restoreJob *backupsv1alpha1.RestoreJob) bool {
	c := apimeta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondRecoveryTargetReached)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == cnpgReasonRestoredToLogEnd
}

func cnpgRestoredToLogEndMessage(recoveryTime string, end cnpgRecoveryEnd) string {
	last := "no transaction after the base backup was read"
	if end.lastTransaction != "" {
		last = "the last transaction read ended at " + end.lastTransaction
	}
	// Two attempts that stop at one position show where the archive stops
	// being readable, not why: it ends there, or a later file is missing.
	return fmt.Sprintf(
		"the archived WAL could not be read past %s, and no transaction later than spec.options.recoveryTime %s was found up to there; "+
			"PostgreSQL stops at a moment only before a later transaction, so the restore goes to the end of the readable archived WAL instead (%s). "+
			"Transactions that had not been archived when the previous Cluster was deleted are not restored, including any made before the requested time",
		end.lsn, recoveryTime, last)
}

// reconcileCNPGRecoveryTime handles a restore's recoveryTime where the plain
// flow cannot: it refuses, before the target is touched, a moment no recovery
// can reach, and it finishes an in-place restore at the end of the archived
// WAL when no archived transaction follows the moment.
//
// PostgreSQL stops at recovery_target_time only before a commit or abort
// record with a later timestamp. When the WAL ends first it fails with
// cnpgRecoveryTargetUnreachableLog, which leaves an in-place restore with its
// old data deleted and nothing in its place. The state at the requested
// moment is then the end of the archived WAL, as far as the archive knows,
// and that is also all a second restore could bring back.
//
// A restore into another application keeps failing at its deadline: its
// source is alive and still archiving, so a replay to the end of the WAL
// could pass the requested moment.
//
// done is true when the caller must return res and err. options.RecoveryTime
// is cleared once the restore has moved to the end of the WAL, so the rest of
// the flow treats it as a restore without a recovery target.
func (r *RestoreJobReconciler) reconcileCNPGRecoveryTime(
	ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	target cnpgRestoreTarget, targetApp *postgresapp.Postgres, clusterName string, options *CNPGRestoreOptions,
) (res ctrl.Result, done bool, err error) {
	mark := restoredServerName(clusterName, restoreJob.UID)
	hrName := postgresAppPrefix + target.AppName
	inPlace := target.AppName == backup.Spec.ApplicationRef.Name

	if cnpgRestoredToLogEnd(restoreJob) {
		options.RecoveryTime = ""
		// Suspended first: helm-controller would otherwise apply the
		// cleared target to the Cluster that is about to be deleted.
		if targetApp.Spec.Bootstrap.RecoveryTime != "" {
			if err := r.setCNPGRestoreHRSuspended(ctx, target.Namespace, hrName, true, restoreJob.UID); err != nil {
				return ctrl.Result{}, true, err
			}
			patched := targetApp.DeepCopy()
			patched.Spec.Bootstrap.RecoveryTime = ""
			if err := r.Patch(ctx, patched, client.MergeFrom(targetApp), client.FieldOwner(cnpgFieldManager)); err != nil {
				return ctrl.Result{}, true, err
			}
		}
		cluster, err := r.cnpgCluster(ctx, target.Namespace, clusterName)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		if cluster != nil && cnpgClusterTargetTime(cluster) != "" {
			if err := r.setCNPGRestoreHRSuspended(ctx, target.Namespace, hrName, true, restoreJob.UID); err != nil {
				return ctrl.Result{}, true, err
			}
			if err := r.purgeExistingCluster(ctx, target.Namespace, clusterName); err != nil {
				return ctrl.Result{}, true, err
			}
			return ctrl.Result{RequeueAfter: cnpgPollInterval}, true, nil
		}
		return ctrl.Result{}, false, nil
	}

	if options.RecoveryTime == "" {
		return ctrl.Result{}, false, nil
	}

	begun := apimeta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondTargetPurged) != nil ||
		targetApp.Spec.Bootstrap.NewServerName == mark
	if !begun {
		reason, message := cnpgRecoveryTimeRefusal(options.RecoveryTime, time.Now(), inPlace)
		if reason == "" {
			return ctrl.Result{}, false, nil
		}
		// The cached app can predate this restore's own patch, and a
		// restore that began to replace the target must finish.
		live := &postgresapp.Postgres{}
		if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(targetApp), live); err != nil {
			return ctrl.Result{}, true, err
		}
		if live.Spec.Bootstrap.NewServerName == mark {
			return ctrl.Result{}, false, nil
		}
		// An earlier pass can have suspended the HelmRelease and stopped
		// before it patched the app.
		if err := r.resumeCNPGRestoreOwnSuspend(ctx, target.Namespace, hrName, restoreJob.UID); err != nil {
			return ctrl.Result{}, true, err
		}
		res, err := r.markRestoreJobFailedReason(ctx, restoreJob, reason, message+"; the target was left untouched")
		return res, true, err
	}

	if !inPlace ||
		!apimeta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondTargetPurged) ||
		apimeta.IsStatusConditionTrue(restoreJob.Status.Conditions, restoreCondRecoveryConverged) {
		return ctrl.Result{}, false, nil
	}
	cluster, err := r.cnpgCluster(ctx, target.Namespace, clusterName)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	if cluster == nil || cluster.Annotations[cnpgRestoredServerNameAnnotation] != mark ||
		cnpgClusterTargetTime(cluster) == "" || cluster.Status.Phase == cnpgClusterHealthyPhase {
		return ctrl.Result{}, false, nil
	}
	attempts, err := r.cnpgRecoveryAttempts(ctx, target.Namespace, clusterName, cluster.CreationTimestamp)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	end, final := cnpgLogEndVerdict(attempts)
	if !final {
		return ctrl.Result{}, false, nil
	}

	message := cnpgRestoredToLogEndMessage(options.RecoveryTime, end)
	apimeta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
		Type: restoreCondRecoveryTargetReached, Status: metav1.ConditionFalse, Reason: cnpgReasonRestoredToLogEnd, Message: message,
	})
	// Cleared so the purge runs again for the Cluster rendered without the
	// target, and the restore deadline restarts with it.
	apimeta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
		Type: restoreCondTargetPurged, Status: metav1.ConditionFalse, Reason: cnpgReasonReplacingForLogEnd,
		Message: fmt.Sprintf("Cluster %s/%s is being replaced by one that recovers to the end of the archived WAL", target.Namespace, clusterName),
	})
	restoreJob.Status.Message = message
	if err := r.Status().Update(ctx, restoreJob); err != nil {
		return ctrl.Result{}, true, err
	}
	r.Recorder.Event(restoreJob, corev1.EventTypeWarning, cnpgReasonRestoredToLogEnd, message)
	return ctrl.Result{RequeueAfter: cnpgPollInterval}, true, nil
}

// cnpgCluster returns the live cnpg.io Cluster, or nil when it is absent or
// being deleted.
func (r *RestoreJobReconciler) cnpgCluster(ctx context.Context, namespace, name string) (*cnpgtypes.Cluster, error) {
	cluster := &cnpgtypes.Cluster{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !cluster.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return cluster, nil
}

func cnpgClusterTargetTime(cluster *cnpgtypes.Cluster) string {
	if cluster.Spec.Bootstrap == nil || cluster.Spec.Bootstrap.Recovery == nil || cluster.Spec.Bootstrap.Recovery.RecoveryTarget == nil {
		return ""
	}
	return cluster.Spec.Bootstrap.Recovery.RecoveryTarget.TargetTime
}
