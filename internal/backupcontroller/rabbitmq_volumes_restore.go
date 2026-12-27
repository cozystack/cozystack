// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/rabbitmqtypes"
)

// The steps of a restore of volumes, in order. Until rabbitmqStepStop nothing
// of the running cluster is touched. The step is recorded before its work
// starts, and every step can be run again.
const (
	rabbitmqStepStop     = "stop"
	rabbitmqStepSwap     = "swap"
	rabbitmqStepStart    = "start"
	rabbitmqStepFinish   = "finish"
	rabbitmqStepRollback = "rollback"

	// rabbitmqVolumesPlanAnnotation holds a rabbitmqVolumesPlan.
	rabbitmqVolumesPlanAnnotation = rabbitmqMetaPrefix + "volumes-plan"

	// rabbitmqPauseLabel stops the cluster operator from undoing the scale-down.
	rabbitmqPauseLabel = "rabbitmq.com/pauseReconciliation"
	// rabbitmqRestoringSelector is added to the selector of the client Service
	// and matches no Pod: clients must not reach a broker that still has the
	// passwords of the backup.
	rabbitmqRestoringSelector = "backups.cozystack.io/restoring"

	rabbitmqUsersKey = "definitions.json"

	rabbitmqStopTimeout  = 10 * time.Minute
	rabbitmqStartTimeout = 20 * time.Minute
)

// rabbitmqVolumesPlan is what exchanging the volumes, and exchanging them back,
// needs to know once the claims are gone.
type rabbitmqVolumesPlan struct {
	Since   metav1.Time          `json:"since"`
	Failure string               `json:"failure,omitempty"`
	Volumes []rabbitmqVolumeSwap `json:"volumes"`
}

type rabbitmqVolumeSwap struct {
	Claim  string                           `json:"claim"`
	Labels map[string]string                `json:"labels,omitempty"`
	Owners []metav1.OwnerReference          `json:"owners,omitempty"`
	Spec   corev1.PersistentVolumeClaimSpec `json:"spec"`
	Old    rabbitmqVolumeRef                `json:"old"`
	New    rabbitmqVolumeRef                `json:"new"`
}

type rabbitmqVolumeRef struct {
	Volume string                               `json:"volume"`
	Policy corev1.PersistentVolumeReclaimPolicy `json:"policy"`
}

func rabbitmqBackupHasVolumes(backup *backupsv1alpha1.Backup) bool {
	return backup.Spec.DriverMetadata[rabbitmqMetaMarker] != ""
}

func (r *RestoreJobReconciler) reconcileRabbitmqVolumesRestore(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	strategy *strategyv1alpha1.Rabbitmq, app map[string]any, target string,
) (ctrl.Result, error) {
	cluster := rabbitmqClusterName(target)
	step := rj.Annotations[rabbitmqVolumesStepAnnotation]
	if step == "" {
		return r.fillRabbitmqVolumes(ctx, rj, backup, strategy, app, target)
	}

	plan := &rabbitmqVolumesPlan{}
	if err := json.Unmarshal([]byte(rj.Annotations[rabbitmqVolumesPlanAnnotation]), plan); err != nil {
		return ctrl.Result{}, fmt.Errorf("read the plan of RestoreJob %s/%s: %w", rj.Namespace, rj.Name, err)
	}
	switch step {
	case rabbitmqStepStop:
		return r.stopRabbitmqForSwap(ctx, rj, plan, cluster)
	case rabbitmqStepSwap:
		return r.swapRabbitmqVolumes(ctx, rj, plan)
	case rabbitmqStepStart:
		return r.startRestoredRabbitmq(ctx, rj, backup, plan, cluster)
	case rabbitmqStepFinish:
		return r.finishRabbitmqVolumesRestore(ctx, rj, plan, cluster)
	case rabbitmqStepRollback:
		return r.rollbackRabbitmqVolumes(ctx, rj, plan, cluster)
	default:
		return ctrl.Result{}, fmt.Errorf("RestoreJob %s/%s is at an unknown step %q", rj.Namespace, rj.Name, step)
	}
}

// fillRabbitmqVolumes makes a new volume for each broker and fills it from the
// artifact while the brokers go on working.
func (r *RestoreJobReconciler) fillRabbitmqVolumes(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	strategy *strategyv1alpha1.Rabbitmq, app map[string]any, target string,
) (ctrl.Result, error) {
	ns := rj.Namespace
	if target != backup.Spec.ApplicationRef.Name {
		return r.markRestoreJobFailed(ctx, rj, "a RabbitMQ backup with messages can only be restored into the application it was taken from; nothing was changed")
	}
	sts, err := rabbitmqStatefulSet(ctx, r.apiReader(), ns, rabbitmqClusterName(target))
	if err != nil {
		return ctrl.Result{}, err
	}
	n := rabbitmqReplicas(sts)
	if want := backup.Spec.DriverMetadata[rabbitmqMetaReplicas]; strconv.Itoa(n) != want {
		return r.markRestoreJobFailed(ctx, rj, fmt.Sprintf("the backup holds %s brokers and the application has %d; set the same number of replicas and restore again. Nothing was changed", want, n))
	}
	if want, have := backup.Spec.DriverMetadata[rabbitmqMetaImage], rabbitmqImage(sts); have != want {
		return r.markRestoreJobFailed(ctx, rj, fmt.Sprintf("the backup was taken from %s and the application runs %s; set the same version and restore again. Nothing was changed", want, have))
	}

	plan := &rabbitmqVolumesPlan{}
	done := 0
	for i := range n {
		claim := &corev1.PersistentVolumeClaim{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: rabbitmqClaim(sts, i)}, claim); err != nil {
			return ctrl.Result{}, err
		}
		filled, err := r.ensureRabbitmqVolumeFillJob(ctx, rj, backup, strategy, app, sts, claim, target, i)
		if err != nil {
			return r.failRabbitmqFill(ctx, rj, n, fmt.Sprintf("cannot fill the new volume of broker %d: %v", i, err))
		}
		switch jobConditionState(filled) {
		case batchv1.JobFailed:
			return r.failRabbitmqFill(ctx, rj, n, fmt.Sprintf("cannot fill the new volume of broker %d: %s", i, jobFailureMessage(filled)))
		case batchv1.JobComplete:
			done++
			swap, err := r.planRabbitmqVolume(ctx, claim, rabbitmqVolumesName(rj.UID, i))
			if err != nil {
				return ctrl.Result{}, err
			}
			plan.Volumes = append(plan.Volumes, *swap)
		}
	}
	if done < n {
		if rj.Status.StartedAt != nil && time.Since(rj.Status.StartedAt.Time) > rabbitmqVolumesDeadline {
			return r.failRabbitmqFill(ctx, rj, n, fmt.Sprintf("only %d of %d new volumes were filled within %s", done, n, rabbitmqVolumesDeadline))
		}
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "FillingVolumes", fmt.Sprintf("the brokers are still running; %d of %d new volumes are filled", done, n))
	}
	return r.setRabbitmqRestoreStep(ctx, rj, rabbitmqStepStop, plan)
}

func (r *RestoreJobReconciler) failRabbitmqFill(ctx context.Context, rj *backupsv1alpha1.RestoreJob, n int, message string) (ctrl.Result, error) {
	if err := r.deleteRabbitmqFill(ctx, rj, n); err != nil {
		return ctrl.Result{}, err
	}
	return r.markRestoreJobFailed(ctx, rj, message+". The brokers were not touched")
}

// deleteRabbitmqFill deletes the Jobs that filled the new volumes, whose Pods
// hold the claims, and the claims.
func (r *RestoreJobReconciler) deleteRabbitmqFill(ctx context.Context, rj *backupsv1alpha1.RestoreJob, n int) error {
	for i := range n {
		meta := metav1.ObjectMeta{Namespace: rj.Namespace, Name: rabbitmqVolumesName(rj.UID, i)}
		for _, obj := range []client.Object{&batchv1.Job{ObjectMeta: meta}, &corev1.PersistentVolumeClaim{ObjectMeta: meta}} {
			if err := r.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

func (r *RestoreJobReconciler) ensureRabbitmqVolumeFillJob(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, strategy *strategyv1alpha1.Rabbitmq,
	app map[string]any, sts *appsv1.StatefulSet, source *corev1.PersistentVolumeClaim, target string, node int,
) (*batchv1.Job, error) {
	name := rabbitmqVolumesName(rj.UID, node)
	job := &batchv1.Job{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: rj.Namespace, Name: name}, job); err == nil || !apierrors.IsNotFound(err) {
		return job, err
	}
	// On the node of the broker: a volume without remote access decides where
	// its Pod runs from now on, and there the broker is known to fit.
	host, err := volumeNode(ctx, r.apiReader(), source)
	if err != nil {
		return nil, err
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: rj.Namespace, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: source.Spec.AccessModes, Resources: source.Spec.Resources,
			StorageClassName: source.Spec.StorageClassName, VolumeMode: source.Spec.VolumeMode,
		},
	}
	if err := controllerutil.SetControllerReference(rj, claim, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("create the volume: %w", err)
	}

	renderCtx := rabbitmqRenderContext(app, target, rj.Namespace, rabbitmqModeRestore, backup.Name, backup.Status.Artifact.URI, rabbitmqBackupParameters(backup), backup)
	marker := rabbitmqNodeMarker(backup.Spec.DriverMetadata[rabbitmqMetaMarker], node)
	job, err = rabbitmqVolumeJob(strategy, sts, renderCtx, rj.Namespace, name, rabbitmqModeRestore, marker, node)
	if err != nil {
		return nil, err
	}
	if host != "" {
		pinToNode(&job.Spec.Template.Spec, host)
	}
	if err := controllerutil.SetControllerReference(rj, job, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	return job, nil
}

// planRabbitmqVolume records the claim of a broker, its volume and the filled
// one.
func (r *RestoreJobReconciler) planRabbitmqVolume(ctx context.Context, claim *corev1.PersistentVolumeClaim, filledClaim string) (*rabbitmqVolumeSwap, error) {
	filled := &corev1.PersistentVolumeClaim{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: claim.Namespace, Name: filledClaim}, filled); err != nil {
		return nil, err
	}
	swap := &rabbitmqVolumeSwap{Claim: claim.Name, Labels: claim.Labels, Owners: claim.OwnerReferences, Spec: *claim.Spec.DeepCopy()}
	swap.Spec.DataSource, swap.Spec.DataSourceRef = nil, nil
	for i, ref := range []*rabbitmqVolumeRef{&swap.Old, &swap.New} {
		name := []string{claim.Spec.VolumeName, filled.Spec.VolumeName}[i]
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Name: name}, pv); err != nil {
			return nil, fmt.Errorf("get PersistentVolume %q: %w", name, err)
		}
		*ref = rabbitmqVolumeRef{Volume: name, Policy: pv.Spec.PersistentVolumeReclaimPolicy}
	}
	return swap, nil
}

// stopRabbitmqForSwap takes the cluster from its controllers, records its
// users, and stops the brokers.
func (r *RestoreJobReconciler) stopRabbitmqForSwap(ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan, cluster string) (ctrl.Result, error) {
	ns := rj.Namespace
	if err := r.setCNPGRestoreHRSuspended(ctx, ns, cluster, true, rj.UID); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.pauseRabbitmqOperator(ctx, ns, cluster, true); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.detachRabbitmqService(ctx, ns, cluster, true); err != nil {
		return ctrl.Result{}, err
	}

	users := &corev1.Secret{}
	err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: rabbitmqUsersSecret(rj)}, users)
	if apierrors.IsNotFound(err) {
		definitions, eerr := r.execPod.output(ctx, ns, cluster+"-server-0", nil, "rabbitmqctl", "-q", "export_definitions", "-")
		if eerr != nil {
			if time.Since(plan.Since.Time) < rabbitmqStopTimeout {
				return r.requeueRabbitmqRestoreWaiting(ctx, rj, "ReadingUsers", fmt.Sprintf("cannot read the current users yet: %v", eerr))
			}
			return r.failRabbitmqSwap(ctx, rj, plan, fmt.Sprintf("cannot read the current users of the broker: %v", eerr))
		}
		err = r.saveRabbitmqUsers(ctx, rj, definitions)
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	stopped, err := r.scaleRabbitmq(ctx, ns, cluster, 0, len(plan.Volumes))
	if err != nil {
		return ctrl.Result{}, err
	}
	if !stopped {
		if time.Since(plan.Since.Time) > rabbitmqStopTimeout {
			return r.failRabbitmqSwap(ctx, rj, plan, fmt.Sprintf("the brokers did not stop within %s", rabbitmqStopTimeout))
		}
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "StoppingBrokers", "waiting for the brokers to stop")
	}
	return r.setRabbitmqRestoreStep(ctx, rj, rabbitmqStepSwap, plan)
}

func (r *RestoreJobReconciler) swapRabbitmqVolumes(ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan) (ctrl.Result, error) {
	bound, err := r.bindRabbitmqVolumes(ctx, rj, plan, func(s rabbitmqVolumeSwap) string { return s.New.Volume })
	if err != nil {
		return ctrl.Result{}, err
	}
	if !bound {
		if time.Since(plan.Since.Time) > rabbitmqStopTimeout {
			return r.failRabbitmqSwap(ctx, rj, plan, fmt.Sprintf("the new volumes were not attached within %s", rabbitmqStopTimeout))
		}
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "ExchangingVolumes", "waiting for the new volumes to be bound")
	}
	return r.setRabbitmqRestoreStep(ctx, rj, rabbitmqStepStart, plan)
}

// bindRabbitmqVolumes gives every broker's claim the volume pick returns, and
// reports whether all of them are bound to it. Volumes are set to Retain
// first, so none is deleted with its claim.
func (r *RestoreJobReconciler) bindRabbitmqVolumes(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan, pick func(rabbitmqVolumeSwap) string,
) (bool, error) {
	for _, swap := range plan.Volumes {
		for _, volume := range []string{swap.Old.Volume, swap.New.Volume} {
			if err := r.updateVolume(ctx, volume, func(pv *corev1.PersistentVolume) {
				pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			}); err != nil {
				return false, err
			}
		}
	}
	// The claims the volumes were filled through; their Jobs hold them.
	if err := r.deleteRabbitmqFill(ctx, rj, len(plan.Volumes)); err != nil {
		return false, err
	}

	all := true
	for _, swap := range plan.Volumes {
		bound, err := r.bindVolume(ctx, rj.Namespace, swap, pick(swap))
		if err != nil {
			return false, err
		}
		all = all && bound
	}
	return all, nil
}

func (r *RestoreJobReconciler) bindVolume(ctx context.Context, ns string, swap rabbitmqVolumeSwap, volume string) (bool, error) {
	claim := &corev1.PersistentVolumeClaim{}
	err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: swap.Claim}, claim)
	switch {
	case apierrors.IsNotFound(err):
		claim = &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: swap.Claim, Labels: swap.Labels, OwnerReferences: swap.Owners},
			Spec:       swap.Spec,
		}
		claim.Spec.VolumeName = volume
		if err := r.Create(ctx, claim); err != nil {
			return false, fmt.Errorf("create claim %s: %w", swap.Claim, err)
		}
	case err != nil:
		return false, err
	case claim.Spec.VolumeName != volume:
		return false, client.IgnoreNotFound(r.Delete(ctx, claim))
	case claim.DeletionTimestamp != nil:
		return false, nil
	}
	if claim.Status.Phase == corev1.ClaimBound {
		return true, nil
	}
	return false, r.updateVolume(ctx, volume, func(pv *corev1.PersistentVolume) {
		if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != claim.UID {
			pv.Spec.ClaimRef = &corev1.ObjectReference{
				APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: ns, Name: claim.Name, UID: claim.UID,
			}
		}
	})
}

func (r *RestoreJobReconciler) updateVolume(ctx context.Context, name string, change func(*corev1.PersistentVolume)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Name: name}, pv); err != nil {
			return fmt.Errorf("get PersistentVolume %s: %w", name, err)
		}
		before := pv.DeepCopy()
		change(pv)
		if equality.Semantic.DeepEqual(before.Spec, pv.Spec) {
			return nil
		}
		return r.Update(ctx, pv)
	})
}

// startRestoredRabbitmq starts the brokers on the new volumes and puts back the
// users the application had before the restore.
func (r *RestoreJobReconciler) startRestoredRabbitmq(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup, plan *rabbitmqVolumesPlan, cluster string,
) (ctrl.Result, error) {
	ns, n := rj.Namespace, len(plan.Volumes)
	ready, err := r.scaleRabbitmq(ctx, ns, cluster, n, n)
	if err != nil {
		return ctrl.Result{}, err
	}
	late := time.Since(plan.Since.Time) > rabbitmqStartTimeout
	if !ready {
		if late {
			return r.failRabbitmqSwap(ctx, rj, plan, fmt.Sprintf("the brokers did not start on the restored volumes within %s", rabbitmqStartTimeout))
		}
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "StartingBrokers", "waiting for the brokers to start on the restored volumes")
	}

	for i := range n {
		pod := fmt.Sprintf("%s-server-%d", cluster, i)
		marker, err := r.execPod.output(ctx, ns, pod, nil, "cat", rabbitmqDataDir+"/"+rabbitmqMarkerFile)
		if err == nil && strings.TrimSpace(marker) != rabbitmqNodeMarker(backup.Spec.DriverMetadata[rabbitmqMetaMarker], i) {
			return r.failRabbitmqSwap(ctx, rj, plan, fmt.Sprintf("%s started on a volume that does not hold the backup", pod))
		}
		if err == nil && i == 0 {
			err = r.restoreRabbitmqUsers(ctx, rj, pod)
		}
		if err != nil {
			if late {
				return r.failRabbitmqSwap(ctx, rj, plan, fmt.Sprintf("cannot check and set up the restored broker %s: %v", pod, err))
			}
			return r.requeueRabbitmqRestoreWaiting(ctx, rj, "SettingUsers", err.Error())
		}
	}
	return r.setRabbitmqRestoreStep(ctx, rj, rabbitmqStepFinish, plan)
}

func (r *RestoreJobReconciler) finishRabbitmqVolumesRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan, cluster string) (ctrl.Result, error) {
	if err := r.returnRabbitmq(ctx, rj, plan, cluster); err != nil {
		return ctrl.Result{}, err
	}
	now := metav1.Now()
	rj.Status.CompletedAt = &now
	rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseSucceeded
	apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "RestoreCompleted",
		Message: "RabbitMQ runs on the volumes of the backup, with its users from before the restore",
	})
	return ctrl.Result{}, r.Status().Update(ctx, rj)
}

// failRabbitmqSwap starts the rollback. The RestoreJob fails once the brokers
// are back on their own volumes.
func (r *RestoreJobReconciler) failRabbitmqSwap(ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan, reason string) (ctrl.Result, error) {
	plan.Failure = reason
	return r.setRabbitmqRestoreStep(ctx, rj, rabbitmqStepRollback, plan)
}

func (r *RestoreJobReconciler) rollbackRabbitmqVolumes(ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan, cluster string) (ctrl.Result, error) {
	ns, n := rj.Namespace, len(plan.Volumes)
	swapped := false
	for _, swap := range plan.Volumes {
		claim := &corev1.PersistentVolumeClaim{}
		err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: swap.Claim}, claim)
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		swapped = swapped || err != nil || claim.Spec.VolumeName != swap.Old.Volume || claim.Status.Phase != corev1.ClaimBound
	}
	if swapped {
		stopped, err := r.scaleRabbitmq(ctx, ns, cluster, 0, n)
		if err != nil {
			return ctrl.Result{}, err
		}
		bound := false
		if stopped {
			if bound, err = r.bindRabbitmqVolumes(ctx, rj, plan, func(s rabbitmqVolumeSwap) string { return s.Old.Volume }); err != nil {
				return ctrl.Result{}, err
			}
		}
		if !bound {
			return r.requeueRabbitmqRestoreWaiting(ctx, rj, "RollingBack", "putting back the volumes from before the restore: "+plan.Failure)
		}
	}
	if _, err := r.scaleRabbitmq(ctx, ns, cluster, n, n); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.returnRabbitmq(ctx, rj, plan, cluster); err != nil {
		return ctrl.Result{}, err
	}
	return r.markRestoreJobFailed(ctx, rj, plan.Failure+". The brokers were started again on the data from before the restore")
}

// returnRabbitmq gives the cluster back to its controllers and deletes the
// volumes it does not run on.
func (r *RestoreJobReconciler) returnRabbitmq(ctx context.Context, rj *backupsv1alpha1.RestoreJob, plan *rabbitmqVolumesPlan, cluster string) error {
	ns := rj.Namespace
	if err := r.detachRabbitmqService(ctx, ns, cluster, false); err != nil {
		return err
	}
	if err := r.pauseRabbitmqOperator(ctx, ns, cluster, false); err != nil {
		return err
	}
	if err := r.resumeCNPGRestoreOwnSuspend(ctx, ns, cluster, rj.UID); err != nil {
		return err
	}
	if err := r.deleteRabbitmqFill(ctx, rj, len(plan.Volumes)); err != nil {
		return err
	}
	for _, swap := range plan.Volumes {
		for _, ref := range []rabbitmqVolumeRef{swap.Old, swap.New} {
			// A released volume goes as soon as its policy is Delete again, and
			// one whose claim is alive keeps its data.
			if err := r.updateVolume(ctx, ref.Volume, func(pv *corev1.PersistentVolume) {
				pv.Spec.PersistentVolumeReclaimPolicy = ref.Policy
			}); err != nil && !apierrors.IsNotFound(err) {
				return err
			}
		}
	}
	return nil
}

// scaleRabbitmq sets the number of brokers and reports whether that many are
// ready, or, for none, whether every Pod of the n brokers is gone.
func (r *RestoreJobReconciler) scaleRabbitmq(ctx context.Context, ns, cluster string, replicas, n int) (bool, error) {
	sts, err := rabbitmqStatefulSet(ctx, r.apiReader(), ns, cluster)
	if err != nil {
		return false, err
	}
	if rabbitmqReplicas(sts) != replicas {
		return false, r.Patch(ctx, sts, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"replicas":%d}}`, replicas)))
	}
	if replicas > 0 {
		return sts.Status.ObservedGeneration >= sts.Generation && int(sts.Status.ReadyReplicas) == replicas, nil
	}
	for i := range n {
		err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: rabbitmqPod(sts, i)}, &corev1.Pod{})
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return true, nil
}

func (r *RestoreJobReconciler) pauseRabbitmqOperator(ctx context.Context, ns, cluster string, pause bool) error {
	value := "null"
	if pause {
		value = `"true"`
	}
	c := &rabbitmqtypes.RabbitmqCluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: cluster}}
	return r.Patch(ctx, c, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"metadata":{"labels":{%q:%s}}}`, rabbitmqPauseLabel, value)))
}

func (r *RestoreJobReconciler) detachRabbitmqService(ctx context.Context, ns, cluster string, detach bool) error {
	value := "null"
	if detach {
		value = `"true"`
	}
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: cluster}}
	return r.Patch(ctx, s, client.RawPatch(types.MergePatchType, fmt.Appendf(nil, `{"spec":{"selector":{%q:%s}}}`, rabbitmqRestoringSelector, value)))
}

func (r *RestoreJobReconciler) setRabbitmqRestoreStep(ctx context.Context, rj *backupsv1alpha1.RestoreJob, step string, plan *rabbitmqVolumesPlan) (ctrl.Result, error) {
	plan.Since = metav1.Now()
	raw, err := json.Marshal(plan)
	if err != nil {
		return ctrl.Result{}, err
	}
	base := rj.DeepCopy()
	metav1.SetMetaDataAnnotation(&rj.ObjectMeta, rabbitmqVolumesStepAnnotation, step)
	metav1.SetMetaDataAnnotation(&rj.ObjectMeta, rabbitmqVolumesPlanAnnotation, string(raw))
	if err := r.Patch(ctx, rj, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

// rabbitmqAccess is the part of the broker's definitions that says who may do
// what. Entries keep the fields this driver does not know.
type rabbitmqAccess struct {
	Users            []map[string]any `json:"users"`
	Permissions      []map[string]any `json:"permissions"`
	TopicPermissions []map[string]any `json:"topic_permissions"`
}

func rabbitmqUsersSecret(rj *backupsv1alpha1.RestoreJob) string {
	return "rabbitmq-users-" + string(rj.UID)
}

func (r *RestoreJobReconciler) saveRabbitmqUsers(ctx context.Context, rj *backupsv1alpha1.RestoreJob, definitions string) error {
	access := &rabbitmqAccess{}
	if err := json.Unmarshal([]byte(definitions), access); err != nil {
		return fmt.Errorf("read the broker's definitions: %w", err)
	}
	if len(access.Users) == 0 {
		return errors.New("the broker reports no users")
	}
	raw, err := json.Marshal(access)
	if err != nil {
		return err
	}
	// Goes with the RestoreJob. It holds password hashes, as the broker's own
	// volume does.
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: rj.Namespace, Name: rabbitmqUsersSecret(rj)},
		Data:       map[string][]byte{rabbitmqUsersKey: raw},
	}
	if err := controllerutil.SetControllerReference(rj, secret, r.Scheme); err != nil {
		return err
	}
	return r.Create(ctx, secret)
}

// restoreRabbitmqUsers makes the users of the restored broker those the
// application had before the restore: a password changed or a user deleted
// since the backup stays so. Permissions come from the backup, except those of
// users it does not know.
func (r *RestoreJobReconciler) restoreRabbitmqUsers(ctx context.Context, rj *backupsv1alpha1.RestoreJob, pod string) error {
	secret := &corev1.Secret{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: rj.Namespace, Name: rabbitmqUsersSecret(rj)}, secret); err != nil {
		return err
	}
	current := &rabbitmqAccess{}
	if err := json.Unmarshal(secret.Data[rabbitmqUsersKey], current); err != nil {
		return err
	}
	exported, err := r.execPod.output(ctx, rj.Namespace, pod, nil, "rabbitmqctl", "-q", "export_definitions", "-")
	if err != nil {
		return fmt.Errorf("read the restored definitions: %w", err)
	}
	restored := &struct {
		rabbitmqAccess
		Vhosts []map[string]any `json:"vhosts"`
	}{}
	if err := json.Unmarshal([]byte(exported), restored); err != nil {
		return fmt.Errorf("read the restored definitions: %w", err)
	}

	keep, known, vhosts := fieldValues(current.Users, "name"), fieldValues(restored.Users, "name"), fieldValues(restored.Vhosts, "name")
	for _, user := range known {
		if slices.Contains(keep, user) {
			continue
		}
		if _, err := r.execPod.output(ctx, rj.Namespace, pod, nil, "rabbitmqctl", "-q", "delete_user", "--", user); err != nil {
			return fmt.Errorf("delete user %q, which the application no longer has: %w", user, err)
		}
	}
	missing := func(entries []map[string]any) []map[string]any {
		out := []map[string]any{}
		for _, e := range entries {
			user, _ := e["user"].(string)
			vhost, _ := e["vhost"].(string)
			if !slices.Contains(known, user) && slices.Contains(vhosts, vhost) {
				out = append(out, e)
			}
		}
		return out
	}
	raw, err := json.Marshal(rabbitmqAccess{
		Users: current.Users, Permissions: missing(current.Permissions), TopicPermissions: missing(current.TopicPermissions),
	})
	if err != nil {
		return err
	}
	// Without a file name it waits for more input after the end of stdin.
	if _, err := r.execPod.output(ctx, rj.Namespace, pod, strings.NewReader(string(raw)), "rabbitmqctl", "-q", "import_definitions", "/dev/stdin"); err != nil {
		return fmt.Errorf("set the current users: %w", err)
	}
	return nil
}

func fieldValues(entries []map[string]any, field string) []string {
	var out []string
	for _, e := range entries {
		if v, ok := e[field].(string); ok {
			out = append(out, v)
		}
	}
	return out
}
