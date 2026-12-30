package backupcontroller

import (
	"context"
	"fmt"
	"regexp"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

// How far ahead of the controller's clock a recoveryTime may lie before an
// in-place restore to it is refused. PostgreSQL compares the moment with
// commit times taken from the database's clock, which can run ahead of this
// one.
const cnpgRecoveryTimeClockTolerance = 5 * time.Minute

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

// reconcileCNPGRecoveryTime refuses, before the target is touched, a
// recoveryTime no recovery can reach. The driver would otherwise delete the
// target Cluster and find out from a recovery that never ends.
//
// done is true when the caller must return res and err.
func (r *RestoreJobReconciler) reconcileCNPGRecoveryTime(
	ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	target cnpgRestoreTarget, targetApp *postgresapp.Postgres, clusterName string, options *CNPGRestoreOptions,
) (res ctrl.Result, done bool, err error) {
	mark := restoredServerName(clusterName, restoreJob.UID)
	inPlace := target.AppName == backup.Spec.ApplicationRef.Name
	if options.RecoveryTime == "" ||
		apimeta.FindStatusCondition(restoreJob.Status.Conditions, restoreCondTargetPurged) != nil ||
		targetApp.Spec.Bootstrap.NewServerName == mark {
		return ctrl.Result{}, false, nil
	}
	reason, message := cnpgRecoveryTimeRefusal(options.RecoveryTime, time.Now(), inPlace)
	if reason == "" {
		return ctrl.Result{}, false, nil
	}
	// The cached app can predate this restore's own patch, and a restore
	// that began to replace the target must finish.
	live := &postgresapp.Postgres{}
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(targetApp), live); err != nil {
		return ctrl.Result{}, true, err
	}
	if live.Spec.Bootstrap.NewServerName == mark {
		return ctrl.Result{}, false, nil
	}
	res, err = r.markRestoreJobFailedReason(ctx, restoreJob, reason, message+"; the target was left untouched")
	return res, true, err
}
