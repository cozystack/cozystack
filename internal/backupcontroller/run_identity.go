package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// A BackupJob or RestoreJob can be deleted and created again under the same
// name, while what the earlier one made stays: the Backup by design, driver
// objects because nothing owns them across namespaces. The helpers here tell the
// runs apart by UID; a name or a label holding it does not.

// predecessorPollInterval paces a run that waits for the Job of an earlier one.
const predecessorPollInterval = 5 * time.Second

// madeByRun reports whether obj, created at createdAt, was made for run. The
// annotation holds the UID of the run. An object without it was made by a
// controller that did not stamp it: it belongs to run only if it is strictly
// younger, since an equal timestamp may be the predecessor's.
func madeByRun(obj client.Object, createdAt time.Time, annotation string, run client.Object) bool {
	if uid := obj.GetAnnotations()[annotation]; uid != "" {
		return uid == string(run.GetUID())
	}
	return createdAt.After(run.GetCreationTimestamp().Time)
}

// startedAtOnceBy is madeByRun for an object that a run creates as soon as it
// starts, such as an operator restore. One without a UID may well have the
// timestamp of its run; an earlier run would have had to start, go and come back
// within that second.
func startedAtOnceBy(obj client.Object, annotation string, run client.Object) bool {
	if uid := obj.GetAnnotations()[annotation]; uid != "" {
		return uid == string(run.GetUID())
	}
	return !obj.GetCreationTimestamp().Time.Before(run.GetCreationTimestamp().Time)
}

// backupNameTakenError refuses a Backup that belongs to another run.
type backupNameTakenError struct {
	backup *backupsv1alpha1.Backup
}

func (e *backupNameTakenError) Error() string {
	return fmt.Sprintf("Backup %s/%s already exists and belongs to an earlier BackupJob of the same name; use another name or delete that Backup first", e.backup.Namespace, e.backup.Name)
}

// backupOfAnotherRun returns a *backupNameTakenError when the Backup, which takes its name from
// the BackupJob, was made by an earlier BackupJob of that name.
func backupOfAnotherRun(backup *backupsv1alpha1.Backup, j *backupsv1alpha1.BackupJob) error {
	if madeByRun(backup, backup.CreationTimestamp.Time, cnpgOwningJobUIDAnnotation, j) {
		return nil
	}
	return &backupNameTakenError{backup: backup}
}

// checkBackupNameFree is backupOfAnotherRun for a run that has written nothing
// yet: refusing now leaves no data behind that no Backup records. The returned
// refusal is final, err is worth a retry.
func (r *BackupJobReconciler) checkBackupNameFree(ctx context.Context, j *backupsv1alpha1.BackupJob) (refusal, err error) {
	existing := &backupsv1alpha1.Backup{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: j.Name}, existing); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return backupOfAnotherRun(existing, j), nil
}

// nameLeftObject adds to the refusal of a finished run the object it wrote: no
// Backup names it, so nothing else would delete it.
func nameLeftObject(err error, key string) error {
	var taken *backupNameTakenError
	if !errors.As(err, &taken) {
		return err
	}
	return fmt.Errorf("%w; the archive of this run is left at %s", err, key)
}

// refuseUsedName is checkBackupNameFree for a driver whose run starts with its
// batch Job: once the Job exists the run has passed the check.
func (r *BackupJobReconciler) refuseUsedName(ctx context.Context, j *backupsv1alpha1.BackupJob) (refusal, err error) {
	err = r.Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: jobNameForBackupJob(j)}, &batchv1.Job{})
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	return r.checkBackupNameFree(ctx, j)
}

// recordObjectKey notes on the Pod template which object the Job writes, so the
// Backup names that object even if the controller computes another key by the
// time the Job completes.
func recordObjectKey(rendered *corev1.PodTemplateSpec, key string) {
	if rendered.Annotations == nil {
		rendered.Annotations = map[string]string{}
	}
	rendered.Annotations[kubernetesObjectKeyAnnotation] = key
}

// recordedObjectKey returns what recordObjectKey noted, or "" for a Job made by
// a controller that did not.
func recordedObjectKey(job *batchv1.Job) string {
	return job.Spec.Template.Annotations[kubernetesObjectKeyAnnotation]
}

// ensureRunBatchJob is ensureBackupBatchJob that refuses a Job of another owner.
// errAltinityPredecessorJob means the owner was an earlier run of the same name:
// wait until the garbage collector removes its Job.
func ensureRunBatchJob(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	owner client.Object,
	namespace, name string,
	labels map[string]string,
	rendered *corev1.PodTemplateSpec,
) (*batchv1.Job, error) {
	job, err := ensureBackupBatchJob(ctx, c, scheme, owner, namespace, name, labels, rendered)
	if err != nil {
		return nil, err
	}
	if err := checkAltinityJobController(scheme, job, owner); err != nil {
		return nil, err
	}
	return job, nil
}

// refuseTakenName ends a run whose Backup name is taken. A Backup that is being
// deleted frees the name soon, so the run waits for that.
func (r *BackupJobReconciler) refuseTakenName(ctx context.Context, j *backupsv1alpha1.BackupJob, refusal error) (ctrl.Result, error) {
	var taken *backupNameTakenError
	if errors.As(refusal, &taken) && !taken.backup.DeletionTimestamp.IsZero() {
		return r.waitForPredecessorJob(ctx, j, fmt.Errorf("waiting for Backup %s/%s of an earlier BackupJob of the same name to be deleted", taken.backup.Namespace, taken.backup.Name))
	}
	return r.markBackupJobFailed(ctx, j, refusal.Error())
}

func setPredecessorWait(conditions *[]metav1.Condition, err error) {
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  altinityPredecessorJobReason,
		Message: err.Error(),
	})
}

// waitForPredecessorJob mirrors the BackupJob one for a restore.
func (r *RestoreJobReconciler) waitForPredecessorJob(ctx context.Context, rj *backupsv1alpha1.RestoreJob, err error) (ctrl.Result, error) {
	setPredecessorWait(&rj.Status.Conditions, err)
	if uerr := r.Status().Update(ctx, rj); uerr != nil {
		return ctrl.Result{}, uerr
	}
	return ctrl.Result{RequeueAfter: predecessorPollInterval}, nil
}

// waitForPredecessorJob requeues a run that met what an earlier run of the same
// name left and somebody else is about to remove, and says so in its Ready
// condition.
func (r *BackupJobReconciler) waitForPredecessorJob(ctx context.Context, j *backupsv1alpha1.BackupJob, err error) (ctrl.Result, error) {
	setPredecessorWait(&j.Status.Conditions, err)
	if uerr := r.Status().Update(ctx, j); uerr != nil {
		return ctrl.Result{}, uerr
	}
	return ctrl.Result{RequeueAfter: predecessorPollInterval}, nil
}
