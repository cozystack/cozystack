// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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

// The steps of a restore of volumes, in order. Before rabbitmqStepStop there is
// no state, and nothing of the running cluster is touched. The step is recorded
// before its work starts, and every step can be run again.
const (
	rabbitmqStepStop     = "stop"
	rabbitmqStepSwap     = "swap"
	rabbitmqStepStart    = "start"
	rabbitmqStepFinish   = "finish"
	rabbitmqStepRollback = "rollback"
	rabbitmqStepDone     = "done"

	// rabbitmqPauseLabel stops the cluster operator from undoing the scale-down.
	rabbitmqPauseLabel = "rabbitmq.com/pauseReconciliation"
	// rabbitmqRestoringSelector is added to the selector of the client Service
	// and matches no Pod: clients must not reach a broker that still has the
	// passwords of the backup.
	rabbitmqRestoringSelector = "backups.cozystack.io/restoring"

	// rabbitmqSkipPreStopLabel is how the cluster operator stops a whole cluster.
	// Otherwise a broker does not stop while its queues would lose their
	// majority, and the last ones wait for days for those already gone.
	rabbitmqSkipPreStopLabel = "skipPreStopChecks"
	rabbitmqSkipPreStopFile  = "/etc/pod-info/skipPreStopChecks"

	rabbitmqStopTimeout  = 10 * time.Minute
	rabbitmqStartTimeout = 20 * time.Minute
	// rabbitmqRollbackTimeout covers one stop and one start.
	rabbitmqRollbackTimeout = rabbitmqStopTimeout + rabbitmqStartTimeout
)

// rabbitmqVolumeSwap is what exchanging the volume of a broker, and exchanging
// it back, needs to know once the claims are gone.
type rabbitmqVolumeSwap struct {
	Claim  string                           `json:"claim"`
	Labels map[string]string                `json:"labels,omitempty"`
	Owners []metav1.OwnerReference          `json:"owners,omitempty"`
	Spec   corev1.PersistentVolumeClaimSpec `json:"spec"`
	Old    rabbitmqVolumeRef                `json:"old"`
	New    rabbitmqVolumeRef                `json:"new"`
	// Filled is the claim the new volume was filled through.
	Filled string `json:"filled"`
}

type rabbitmqVolumeRef struct {
	Volume string                               `json:"volume"`
	Policy corev1.PersistentVolumeReclaimPolicy `json:"policy"`
}

func oldRabbitmqVolume(s rabbitmqVolumeSwap) string { return s.Old.Volume }
func newRabbitmqVolume(s rabbitmqVolumeSwap) string { return s.New.Volume }

func rabbitmqBackupHasVolumes(backup *backupsv1alpha1.Backup) bool {
	return backup.Spec.DriverMetadata[rabbitmqMetaMarker] != ""
}

func rabbitmqBackupHasDefinitions(backup *backupsv1alpha1.Backup) bool {
	return backup.Spec.DriverMetadata[rabbitmqMetaDefinitions] == "true"
}

// continueRabbitmqRestore goes on with an exchange of volumes that has begun.
// Whatever happens to the Backup or the application then, the brokers are to be
// started again.
func (r *RestoreJobReconciler) continueRabbitmqRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob) (begun bool, _ ctrl.Result, _ error) {
	st, err := r.rabbitmqRestoreState(ctx, rj)
	if err != nil || st == nil {
		return false, ctrl.Result{}, err
	}
	if st.Step != rabbitmqStepDone {
		gone, err := r.rabbitmqClusterGone(ctx, rj.Namespace, st)
		if err != nil {
			return true, ctrl.Result{}, err
		}
		if gone {
			res, err := r.abandonRabbitmqVolumes(ctx, rj, st)
			return true, res, err
		}
	}
	var (
		res   ctrl.Result
		step  = st.Step
		limit time.Duration
	)
	switch step {
	case rabbitmqStepStop:
		limit = rabbitmqStopTimeout
		res, err = r.stopRabbitmqForSwap(ctx, rj, st)
	case rabbitmqStepSwap:
		limit = rabbitmqStopTimeout
		res, err = r.swapRabbitmqVolumes(ctx, rj, st)
	case rabbitmqStepStart:
		limit = rabbitmqStartTimeout
		res, err = r.startRestoredRabbitmq(ctx, rj, st)
	case rabbitmqStepFinish:
		res, err = r.finishRabbitmqVolumesRestore(ctx, rj, st)
	case rabbitmqStepRollback:
		limit = rabbitmqRollbackTimeout
		res, err = r.rollbackRabbitmqVolumes(ctx, rj, st)
	case rabbitmqStepDone:
		res, err = r.reportRabbitmqRestore(ctx, rj, st)
	default:
		err = fmt.Errorf("RestoreJob %s/%s is at an unknown step %q", rj.Namespace, rj.Name, step)
	}
	if apierrors.IsForbidden(err) {
		// Retrying does not help until somebody returns the rights. While the
		// brokers work the restore waits for that without a limit.
		_, statusErr := r.requeueRabbitmqRestoreWaiting(ctx, rj, "NoAccess", fmt.Sprintf(
			"the backup driver may not work with the brokers, check that the Role of the application is in place: %v", err))
		err = errors.Join(err, statusErr)
	}
	// As long as the brokers may be down a step has a limit, whether it waits or
	// fails. Finish has none: it does not depend on the brokers.
	if limit == 0 || st.Step != step || time.Since(st.Since.Time) <= limit {
		return true, res, err
	}
	reason := ""
	if err != nil {
		reason = err.Error()
	} else if waiting := apimeta.FindStatusCondition(rj.Status.Conditions, "Ready"); waiting != nil {
		reason = waiting.Message
	}
	reason = fmt.Sprintf("no progress within %s: %s", limit, reason)
	if step == rabbitmqStepRollback {
		res, err = r.giveUpRabbitmqRollback(ctx, rj, st, reason)
	} else {
		res, err = r.failRabbitmqSwap(ctx, rj, st, reason)
	}
	return true, res, err
}

// undoRabbitmqRestore is for a RestoreJob that is being deleted. It reports
// true once the brokers run on their own volumes, or on those of the backup if
// they were already accepted.
func (r *RestoreJobReconciler) undoRabbitmqRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob) (bool, error) {
	st, err := r.rabbitmqRestoreState(ctx, rj)
	if err != nil || st == nil {
		return err == nil, err
	}
	switch st.Step {
	case rabbitmqStepDone:
		return true, r.dropRabbitmqRestoreState(ctx, st)
	case rabbitmqStepStop, rabbitmqStepSwap, rabbitmqStepStart:
		_, err = r.failRabbitmqSwap(ctx, rj, st, "the RestoreJob was deleted before it finished")
	default:
		_, _, err = r.continueRabbitmqRestore(ctx, rj)
	}
	return false, err
}

// undoOrphanedRabbitmqRestore ends the restore of a RestoreJob that is gone
// without having been undone: its finalizer was removed by hand. It reports true
// once the cluster is in no such restore.
func (r *RestoreJobReconciler) undoOrphanedRabbitmqRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob, cluster string) (bool, error) {
	if r.StateNamespace == "" {
		return true, nil
	}
	st, err := r.storedRabbitmqRestore(ctx, rj.Namespace, cluster)
	if err != nil || st == nil || st.owner == rj.UID {
		return err == nil, err
	}
	owner := &backupsv1alpha1.RestoreJob{}
	err = r.apiReader().Get(ctx, types.NamespacedName{Namespace: rj.Namespace, Name: st.RestoreJob}, owner)
	if err == nil && owner.UID == st.owner {
		return true, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}
	now := metav1.Now()
	return r.undoRabbitmqRestore(ctx, &backupsv1alpha1.RestoreJob{ObjectMeta: metav1.ObjectMeta{
		Namespace: rj.Namespace, Name: st.RestoreJob, UID: st.owner, DeletionTimestamp: &now,
	}})
}

// fillRabbitmqVolumes makes a new volume for each broker and fills it from the
// artifact while the brokers go on working.
func (r *RestoreJobReconciler) fillRabbitmqVolumes(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup,
	strategy *strategyv1alpha1.Rabbitmq, app map[string]any, target string,
) (ctrl.Result, error) {
	ns := rj.Namespace
	sts, err := rabbitmqStatefulSet(ctx, r.apiReader(), ns, rabbitmqClusterName(target))
	if err != nil {
		return ctrl.Result{}, err
	}
	cluster := &rabbitmqtypes.RabbitmqCluster{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: rabbitmqClusterName(target)}, cluster); err != nil {
		return ctrl.Result{}, err
	}
	n := rabbitmqReplicas(sts)
	if r.StateNamespace == "" {
		return r.markRestoreJobFailed(ctx, rj, "the backup controller does not know its own namespace and has nowhere to keep the progress of the restore. Nothing was changed")
	}
	if other, err := r.storedRabbitmqRestore(ctx, ns, cluster.Name); err != nil {
		return ctrl.Result{}, err
	} else if other != nil && other.Step == rabbitmqStepDone {
		if err := r.dropRabbitmqRestoreState(ctx, other); err != nil {
			return ctrl.Result{}, err
		}
	} else if other != nil {
		return r.failRabbitmqFill(ctx, rj, n, fmt.Sprintf("RestoreJob %s did not finish with this application; delete it and restore again", other.RestoreJob))
	}
	if want := backup.Spec.DriverMetadata[rabbitmqMetaReplicas]; strconv.Itoa(n) != want {
		return r.markRestoreJobFailed(ctx, rj, fmt.Sprintf("the backup holds %s brokers and the application has %d; set the same number of replicas and restore again. Nothing was changed", want, n))
	}
	if err := rabbitmqCanOpen(rabbitmqImage(sts), backup.Spec.DriverMetadata[rabbitmqMetaImage]); err != nil {
		return r.markRestoreJobFailed(ctx, rj, err.Error()+". Nothing was changed")
	}
	// Asked on every pass: the brokers are stopped at the end of the last one.
	gap, err := r.mayAccess.rabbitmqAccessMissing(ctx, ns, cluster.Name, n, true)
	if err != nil {
		return ctrl.Result{}, err
	}
	if gap != nil {
		if gap.passing && !rabbitmqBackupDeadlineExceeded(rj.Status.StartedAt) {
			return r.requeueRabbitmqRestoreWaiting(ctx, rj, "AccessNotGranted", gap.message)
		}
		return r.failRabbitmqFill(ctx, rj, n, gap.message)
	}

	st := &rabbitmqRestoreState{
		RestoreJob: rj.Name, Namespace: ns, Cluster: cluster.Name, ClusterUID: cluster.UID, Marker: backup.Spec.DriverMetadata[rabbitmqMetaMarker],
	}
	done := 0
	for i := range n {
		claim := &corev1.PersistentVolumeClaim{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: rabbitmqClaim(sts, i)}, claim); err != nil {
			return ctrl.Result{}, err
		}
		filled, err := r.ensureRabbitmqVolumeFillJob(ctx, rj, backup, strategy, app, sts, claim, target, i)
		if isTransientAPIError(err) {
			return ctrl.Result{}, err
		}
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
			st.Volumes = append(st.Volumes, *swap)
		}
	}
	if done < n {
		if rj.Status.StartedAt != nil && time.Since(rj.Status.StartedAt.Time) > rabbitmqVolumesDeadline {
			return r.failRabbitmqFill(ctx, rj, n, fmt.Sprintf("only %d of %d new volumes were filled within %s", done, n, rabbitmqVolumesDeadline))
		}
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "FillingVolumes", fmt.Sprintf("the brokers are still running; %d of %d new volumes are filled", done, n))
	}
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepStop)
}

// rabbitmqVersion finds the version in the tag of an image, as in
// "registry/rabbitmq:4.2.4-management".
var rabbitmqVersion = regexp.MustCompile(`:v?(\d+)\.(\d+)\.(\d+)[^/:]*$`)

// rabbitmqCanOpen returns an error if brokers of image have cannot open a data
// directory written by brokers of image wrote. Within a series a later patch
// release can. RabbitMQ does not support going back, and moving between series
// needs feature flags to be enabled first.
func rabbitmqCanOpen(have, wrote string) error {
	parse := func(image string) []int {
		image, _, _ = strings.Cut(image, "@")
		var v []int
		for _, part := range rabbitmqVersion.FindStringSubmatch(image) {
			if n, err := strconv.Atoi(part); err == nil {
				v = append(v, n)
			}
		}
		return v
	}
	h, w := parse(have), parse(wrote)
	switch {
	case have == wrote && have != "":
		return nil
	case len(h) != 3 || len(w) != 3:
		return fmt.Errorf("the backup was taken from %q and the application runs %q; they have to be the same", wrote, have)
	case h[0] != w[0] || h[1] != w[1]:
		return fmt.Errorf("the backup was taken from RabbitMQ %d.%d and the application runs %d.%d; set the version of the backup and restore again", w[0], w[1], h[0], h[1])
	case h[2] < w[2]:
		return fmt.Errorf("the backup was taken from RabbitMQ %d.%d.%d and the application runs the earlier %d.%d.%d, which cannot open its data", w[0], w[1], w[2], h[0], h[1], h[2])
	}
	return nil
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
	swap := &rabbitmqVolumeSwap{Claim: claim.Name, Filled: filledClaim, Labels: claim.Labels, Owners: claim.OwnerReferences, Spec: *claim.Spec.DeepCopy()}
	swap.Spec.DataSource, swap.Spec.DataSourceRef = nil, nil
	for i, ref := range []*rabbitmqVolumeRef{&swap.Old, &swap.New} {
		owner := []*corev1.PersistentVolumeClaim{claim, filled}[i]
		name := owner.Spec.VolumeName
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Name: name}, pv); err != nil {
			return nil, fmt.Errorf("get PersistentVolume %q: %w", name, err)
		}
		if err := ownRabbitmqVolume(pv, claim.Namespace, *swap); err != nil {
			return nil, err
		}
		if pv.Spec.ClaimRef.UID != owner.UID {
			return nil, fmt.Errorf("PersistentVolume %s is not bound to claim %s/%s", name, owner.Namespace, owner.Name)
		}
		*ref = rabbitmqVolumeRef{Volume: name, Policy: pv.Spec.PersistentVolumeReclaimPolicy}
	}
	return swap, nil
}

// stopRabbitmqForSwap takes the cluster from its controllers, records its
// users, and stops the brokers.
func (r *RestoreJobReconciler) stopRabbitmqForSwap(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	ns, n := rj.Namespace, len(st.Volumes)
	if err := r.setCNPGRestoreHRSuspended(ctx, ns, st.Cluster, true, rj.UID); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.pauseRabbitmqOperator(ctx, ns, st.Cluster, true); err != nil {
		return ctrl.Result{}, err
	}

	if st.Users == nil {
		// The label takes up to a minute to reach the brokers, so clients are
		// still served meanwhile.
		if err := r.skipRabbitmqPreStop(ctx, ns, st.Cluster, n); err != nil {
			return r.requeueRabbitmqRestoreWaiting(ctx, rj, "PreparingStop", fmt.Sprintf("the brokers are still running and are being prepared to stop: %v", err))
		}
		if err := r.detachRabbitmqService(ctx, ns, st.Cluster, true); err != nil {
			return ctrl.Result{}, err
		}
		access, err := r.readRabbitmqAccess(ctx, ns, st.Cluster+"-server-0")
		if err == nil && len(access.Users) == 0 {
			err = errors.New("the broker reports none")
		}
		if err != nil {
			return r.requeueRabbitmqRestoreWaiting(ctx, rj, "ReadingUsers", fmt.Sprintf("cannot read the current users yet: %v", err))
		}
		st.Users = access
		if err := r.saveRabbitmqRestoreState(ctx, rj, st); err != nil {
			return ctrl.Result{}, err
		}
	}

	stopped, err := r.scaleRabbitmq(ctx, ns, st.Cluster, 0, n)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !stopped {
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "StoppingBrokers", "waiting for the brokers to stop")
	}
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepSwap)
}

// skipRabbitmqPreStop returns nil once every broker knows that it may stop
// without the others.
func (r *RestoreJobReconciler) skipRabbitmqPreStop(ctx context.Context, ns, cluster string, n int) error {
	if err := r.labelRabbitmqPods(ctx, ns, cluster, n, `"true"`); err != nil {
		return err
	}
	return inParallel(ctx, n, func(ctx context.Context, i int) error {
		pod := fmt.Sprintf("%s-server-%d", cluster, i)
		value, err := r.execPod.output(ctx, ns, pod, nil, "cat", rabbitmqSkipPreStopFile)
		if err == nil && strings.TrimSpace(value) != "true" {
			err = errors.New("it does not see its label yet")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", pod, err)
		}
		return nil
	})
}

func (r *RestoreJobReconciler) labelRabbitmqPods(ctx context.Context, ns, cluster string, n int, value string) error {
	for i := range n {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: fmt.Sprintf("%s-server-%d", cluster, i)}}
		patch := fmt.Appendf(nil, `{"metadata":{"labels":{%q:%s}}}`, rabbitmqSkipPreStopLabel, value)
		if err := r.Patch(ctx, pod, client.RawPatch(types.MergePatchType, patch)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *RestoreJobReconciler) swapRabbitmqVolumes(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	bound, err := r.bindRabbitmqVolumes(ctx, rj, st, newRabbitmqVolume)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !bound {
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "ExchangingVolumes", "waiting for the new volumes to be bound")
	}
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepStart)
}

// bindRabbitmqVolumes gives every broker's claim the volume pick returns, and
// reports whether all of them are bound to it. Volumes are set to Retain
// first, so none is deleted with its claim.
func (r *RestoreJobReconciler) bindRabbitmqVolumes(
	ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState, pick func(rabbitmqVolumeSwap) string,
) (bool, error) {
	for _, swap := range st.Volumes {
		for _, volume := range []string{swap.Old.Volume, swap.New.Volume} {
			if err := r.updateVolume(ctx, rj.Namespace, swap, volume, func(pv *corev1.PersistentVolume) {
				pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
			}); err != nil && (volume == pick(swap) || !apierrors.IsNotFound(err)) {
				return false, err
			}
		}
	}
	// The claims the volumes were filled through; their Jobs hold them.
	if err := r.deleteRabbitmqFill(ctx, rj, len(st.Volumes)); err != nil {
		return false, err
	}

	all := true
	for _, swap := range st.Volumes {
		err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: rj.Namespace, Name: swap.Filled}, &corev1.PersistentVolumeClaim{})
		if client.IgnoreNotFound(err) != nil {
			return false, err
		}
		if err == nil {
			all = false
			continue
		}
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
		// Before the claim exists: a volume that still names the claim deleted
		// here makes Kubernetes put the binding off.
		if err := r.updateVolume(ctx, ns, swap, volume, func(pv *corev1.PersistentVolume) {
			pv.Spec.ClaimRef = &corev1.ObjectReference{APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: ns, Name: swap.Claim}
		}); err != nil {
			return false, err
		}
		claim = &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: swap.Claim, Labels: swap.Labels, OwnerReferences: swap.Owners},
			Spec:       *swap.Spec.DeepCopy(),
		}
		claim.Spec.VolumeName = volume
		if err := r.Create(ctx, claim); err != nil {
			return false, fmt.Errorf("create claim %s: %w", swap.Claim, err)
		}
	case err != nil:
		return false, err
	case claim.DeletionTimestamp != nil:
		return false, nil
	case claim.Spec.VolumeName != volume:
		return false, client.IgnoreNotFound(r.Delete(ctx, claim))
	}
	if claim.Status.Phase == corev1.ClaimBound {
		return true, nil
	}
	return false, r.updateVolume(ctx, ns, swap, volume, func(pv *corev1.PersistentVolume) {
		if pv.Spec.ClaimRef.UID != claim.UID {
			pv.Spec.ClaimRef = &corev1.ObjectReference{
				APIVersion: "v1", Kind: "PersistentVolumeClaim", Namespace: ns, Name: claim.Name, UID: claim.UID,
			}
		}
	})
}

// updateVolume changes a volume of swap, and no other.
func (r *RestoreJobReconciler) updateVolume(ctx context.Context, ns string, swap rabbitmqVolumeSwap, name string, change func(*corev1.PersistentVolume)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Name: name}, pv); err != nil {
			return fmt.Errorf("get PersistentVolume %s: %w", name, err)
		}
		if err := ownRabbitmqVolume(pv, ns, swap); err != nil {
			return err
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
func (r *RestoreJobReconciler) startRestoredRabbitmq(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	ns, n := rj.Namespace, len(st.Volumes)
	ready, err := r.scaleRabbitmq(ctx, ns, st.Cluster, n, n)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "StartingBrokers", "waiting for the brokers to start on the restored volumes")
	}

	pod := func(i int) string { return fmt.Sprintf("%s-server-%d", st.Cluster, i) }
	for i := range n {
		marker, err := r.execPod.output(ctx, ns, pod(i), nil, "cat", rabbitmqDataDir+"/"+rabbitmqMarkerFile)
		if err != nil {
			return r.requeueRabbitmqRestoreWaiting(ctx, rj, "CheckingBrokers", fmt.Sprintf("cannot check the restored volume of %s yet: %v", pod(i), err))
		}
		if strings.TrimSpace(marker) != rabbitmqNodeMarker(st.Marker, i) {
			return r.failRabbitmqSwap(ctx, rj, st, pod(i)+" started on a volume that does not hold the backup")
		}
	}
	// A broker is ready even if it could not start a virtual host, and its queues
	// with it.
	err = inParallel(ctx, n, func(ctx context.Context, i int) error {
		if out, err := r.execPod.output(ctx, ns, pod(i), nil, "rabbitmq-diagnostics", "-q", "check_virtual_hosts"); err != nil {
			return fmt.Errorf("%s: %w %s", pod(i), err, strings.TrimSpace(out))
		}
		return nil
	})
	if err != nil {
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "CheckingBrokers", fmt.Sprintf("a virtual host does not run on the restored volumes: %v", err))
	}
	if err := r.restoreRabbitmqUsers(ctx, ns, pod(0), st.Users); err != nil {
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "SettingUsers", fmt.Sprintf("cannot put back the users yet: %v", err))
	}
	inUse, err := r.rabbitmqVolumesInUse(ctx, ns, st, newRabbitmqVolume)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !inUse {
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "CheckingVolumes", "a broker does not have its restored volume")
	}
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepFinish)
}

// finishRabbitmqVolumesRestore ends a restore whose brokers were all seen ready
// on the restored volumes, with their messages and users. The volumes from
// before it go, and clients are let in.
func (r *RestoreJobReconciler) finishRabbitmqVolumesRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	if err := r.freeRabbitmqVolumes(ctx, rj, st); err != nil {
		return ctrl.Result{}, err
	}
	// Last: from here on the number of brokers is not the driver's concern.
	if err := r.returnRabbitmq(ctx, rj, st); err != nil {
		return ctrl.Result{}, err
	}
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepDone)
}

// failRabbitmqSwap starts the rollback, the one way back from any step that
// comes before finish. The RestoreJob fails once the brokers have their own
// volumes again.
func (r *RestoreJobReconciler) failRabbitmqSwap(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState, reason string) (ctrl.Result, error) {
	st.Failure = reason
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepRollback)
}

func (r *RestoreJobReconciler) rollbackRabbitmqVolumes(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	ns, n := rj.Namespace, len(st.Volumes)
	own, err := r.rabbitmqVolumesInUse(ctx, ns, st, oldRabbitmqVolume)
	if err != nil {
		return ctrl.Result{}, err
	}
	sts, err := rabbitmqStatefulSet(ctx, r.apiReader(), ns, st.Cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !own {
		stopped, err := r.scaleRabbitmq(ctx, ns, st.Cluster, 0, n)
		if err != nil {
			return ctrl.Result{}, err
		}
		if stopped {
			if _, err = r.bindRabbitmqVolumes(ctx, rj, st, oldRabbitmqVolume); err != nil {
				return ctrl.Result{}, err
			}
		} else if err := r.quitRabbitmqBrokers(ctx, ns, sts, n); err != nil {
			return ctrl.Result{}, err
		}
		return r.requeueRabbitmqRestoreWaiting(ctx, rj, "RollingBack", "putting back the volumes from before the restore: "+st.Failure)
	}

	// They worked on these volumes before, so their start is not waited for: it
	// is up to the operator again. If they were not stopped, the number is not
	// touched, it may be a new one.
	if rabbitmqReplicas(sts) == 0 {
		if _, err := r.scaleRabbitmq(ctx, ns, st.Cluster, n, n); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.freeRabbitmqVolumes(ctx, rj, st); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.returnRabbitmq(ctx, rj, st); err != nil {
		return ctrl.Result{}, err
	}
	st.Failure += ". The brokers have their data from before the restore again"
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepDone)
}

// quitRabbitmqBrokers makes brokers that are being stopped exit at once. One
// that waits for the others, in its preStop hook or while it starts, would keep
// its Pod for a week. Only for brokers whose data is thrown away.
func (r *RestoreJobReconciler) quitRabbitmqBrokers(ctx context.Context, ns string, sts *appsv1.StatefulSet, n int) error {
	return inParallel(ctx, n, func(ctx context.Context, i int) error {
		pod := &corev1.Pod{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: rabbitmqPod(sts, i)}, pod); err != nil {
			return client.IgnoreNotFound(err)
		}
		// Otherwise its container would be started again.
		if pod.DeletionTimestamp == nil {
			return nil
		}
		// Older builds of the image run the broker under a shell, as process 1.
		if _, err := r.execPod.output(ctx, ns, pod.Name, nil, "sh", "-c", "kill -QUIT 1; kill -QUIT -1"); err != nil {
			getLogger(ctx).Debug("the broker does not take the signal", "pod", pod.Name, "error", err)
		}
		return nil
	})
}

// giveUpRabbitmqRollback fails a RestoreJob that cannot put the old volumes
// back. The brokers stay stopped, since they would come up empty, and the state
// is kept, so deleting the RestoreJob goes on with the rollback.
func (r *RestoreJobReconciler) giveUpRabbitmqRollback(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState, reason string) (ctrl.Result, error) {
	getLogger(ctx).Info("RabbitMQ rollback is late", "restoreJob", rj.Name, "reason", reason)
	own, err := r.rabbitmqVolumesInUse(ctx, rj.Namespace, st, oldRabbitmqVolume)
	if err != nil || own || !rj.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: rabbitmqPollInterval}, err
	}
	if !strings.Contains(reason, st.Failure) {
		reason += ": " + st.Failure
	}
	return r.markRestoreJobFailed(ctx, rj, "the brokers are stopped and their volumes from before the restore could not be put back: "+reason+
		". The data on them is kept; delete this RestoreJob to have them put back")
}

// abandonRabbitmqVolumes is for an application deleted during its restore. Its
// volumes go the way they would have gone without it.
func (r *RestoreJobReconciler) abandonRabbitmqVolumes(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	if err := r.resumeCNPGRestoreOwnSuspend(ctx, rj.Namespace, st.Cluster, rj.UID); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.freeRabbitmqVolumes(ctx, rj, st); err != nil {
		return ctrl.Result{}, err
	}
	st.Failure = "the application was deleted during the restore"
	return r.setRabbitmqRestoreStep(ctx, rj, st, rabbitmqStepDone)
}

// reportRabbitmqRestore records the outcome, and only then forgets the state:
// without it an unfinished RestoreJob would start over.
func (r *RestoreJobReconciler) reportRabbitmqRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) (ctrl.Result, error) {
	if st.Failure != "" {
		if res, err := r.markRestoreJobFailed(ctx, rj, st.Failure); err != nil {
			return res, err
		}
		return ctrl.Result{}, r.dropRabbitmqRestoreState(ctx, st)
	}
	now := metav1.Now()
	rj.Status.CompletedAt = &now
	rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseSucceeded
	apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "RestoreCompleted",
		Message: "RabbitMQ runs on the volumes of the backup, with its users from before the restore",
	})
	if err := r.Status().Update(ctx, rj); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.dropRabbitmqRestoreState(ctx, st)
}

// returnRabbitmq gives the cluster back to its controllers and its clients.
func (r *RestoreJobReconciler) returnRabbitmq(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) error {
	ns := rj.Namespace
	if err := r.labelRabbitmqPods(ctx, ns, st.Cluster, len(st.Volumes), "null"); err != nil {
		return err
	}
	if err := r.detachRabbitmqService(ctx, ns, st.Cluster, false); client.IgnoreNotFound(err) != nil {
		return err
	}
	if err := r.pauseRabbitmqOperator(ctx, ns, st.Cluster, false); err != nil {
		return err
	}
	return r.resumeCNPGRestoreOwnSuspend(ctx, ns, st.Cluster, rj.UID)
}

// rabbitmqVolumesInUse reports whether every broker's claim is bound to the
// volume pick returns, and stays so.
func (r *RestoreJobReconciler) rabbitmqVolumesInUse(ctx context.Context, ns string, st *rabbitmqRestoreState, pick func(rabbitmqVolumeSwap) string) (bool, error) {
	for _, swap := range st.Volumes {
		claim := &corev1.PersistentVolumeClaim{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: swap.Claim}, claim); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if claim.DeletionTimestamp != nil || claim.Spec.VolumeName != pick(swap) || claim.Status.Phase != corev1.ClaimBound {
			return false, nil
		}
		pv := &corev1.PersistentVolume{}
		if err := r.apiReader().Get(ctx, types.NamespacedName{Name: pick(swap)}, pv); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if pv.Spec.ClaimRef == nil || pv.Spec.ClaimRef.UID != claim.UID {
			return false, nil
		}
	}
	return true, nil
}

// freeRabbitmqVolumes returns the volumes their reclaim policies, which deletes
// those no claim is bound to.
func (r *RestoreJobReconciler) freeRabbitmqVolumes(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState) error {
	if err := r.deleteRabbitmqFill(ctx, rj, len(st.Volumes)); err != nil {
		return err
	}
	for _, swap := range st.Volumes {
		for _, ref := range []rabbitmqVolumeRef{swap.Old, swap.New} {
			if err := r.updateVolume(ctx, rj.Namespace, swap, ref.Volume, func(pv *corev1.PersistentVolume) {
				pv.Spec.PersistentVolumeReclaimPolicy = ref.Policy
				// bindVolume clears the UID. Without one the volume would wait for
				// the next claim of that name, and give it this data.
				if pv.Spec.ClaimRef.UID == "" {
					pv.Spec.ClaimRef.UID = rj.UID
				}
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

func (r *RestoreJobReconciler) setRabbitmqRestoreStep(ctx context.Context, rj *backupsv1alpha1.RestoreJob, st *rabbitmqRestoreState, step string) (ctrl.Result, error) {
	getLogger(ctx).Info("RabbitMQ restore goes on", "restoreJob", rj.Name, "step", step, "failure", st.Failure)
	st.Step, st.Since = step, metav1.Now()
	return ctrl.Result{RequeueAfter: time.Second}, r.saveRabbitmqRestoreState(ctx, rj, st)
}

// ---------------------------------------------------------------------------
// Users
// ---------------------------------------------------------------------------

// rabbitmqAccess is the part of the broker's definitions that says who may do
// what. Entries keep the fields this driver does not know.
type rabbitmqAccess struct {
	Users            []map[string]any `json:"users"`
	Vhosts           []map[string]any `json:"vhosts,omitempty"`
	Permissions      []map[string]any `json:"permissions"`
	TopicPermissions []map[string]any `json:"topic_permissions"`
}

func (r *RestoreJobReconciler) readRabbitmqAccess(ctx context.Context, ns, pod string) (*rabbitmqAccess, error) {
	definitions, err := r.execPod.output(ctx, ns, pod, nil, "rabbitmqctl", "-q", "export_definitions", "-")
	if err != nil {
		return nil, err
	}
	access := &rabbitmqAccess{}
	if err := json.Unmarshal([]byte(definitions), access); err != nil {
		return nil, fmt.Errorf("read the broker's definitions: %w", err)
	}
	return access, nil
}

// restoreRabbitmqUsers makes the users of the restored broker those the
// application had before the restore: a password changed, a user deleted or a
// permission revoked since the backup stays so. In a vhost that only the backup
// has, permissions are those of the backup.
func (r *RestoreJobReconciler) restoreRabbitmqUsers(ctx context.Context, ns, pod string, current *rabbitmqAccess) error {
	restored, err := r.readRabbitmqAccess(ctx, ns, pod)
	if err != nil {
		return err
	}
	ctl := func(args ...string) error {
		_, err := r.execPod.output(ctx, ns, pod, nil, append([]string{"rabbitmqctl", "-q"}, args...)...)
		return err
	}
	users, vhosts := fieldValues(current.Users, "name"), fieldValues(current.Vhosts, "name")
	for _, user := range fieldValues(restored.Users, "name") {
		if slices.Contains(users, user) {
			continue
		}
		if err := ctl("delete_user", "--", user); err != nil {
			return fmt.Errorf("delete user %q, which the application no longer has: %w", user, err)
		}
	}
	for _, kind := range []struct {
		clear         string
		had, restored []map[string]any
	}{
		{"clear_permissions", current.Permissions, restored.Permissions},
		{"clear_topic_permissions", current.TopicPermissions, restored.TopicPermissions},
	} {
		for _, p := range kind.restored {
			user, _ := p["user"].(string)
			vhost, _ := p["vhost"].(string)
			same := func(h map[string]any) bool {
				return h["user"] == p["user"] && h["vhost"] == p["vhost"] && h["exchange"] == p["exchange"]
			}
			if !slices.Contains(users, user) || !slices.Contains(vhosts, vhost) || slices.ContainsFunc(kind.had, same) {
				continue
			}
			args := []string{kind.clear, "-p", vhost, "--", user}
			if exchange, ok := p["exchange"].(string); ok {
				args = append(args, exchange)
			}
			if err := ctl(args...); err != nil {
				return fmt.Errorf("take from user %q a permission in vhost %q it no longer has: %w", user, vhost, err)
			}
		}
	}

	known := fieldValues(restored.Vhosts, "name")
	inKnownVhosts := func(entries []map[string]any) []map[string]any {
		out := []map[string]any{}
		for _, e := range entries {
			if vhost, _ := e["vhost"].(string); slices.Contains(known, vhost) {
				out = append(out, e)
			}
		}
		return out
	}
	raw, err := json.Marshal(rabbitmqAccess{
		Users: current.Users, Permissions: inKnownVhosts(current.Permissions), TopicPermissions: inKnownVhosts(current.TopicPermissions),
	})
	if err != nil {
		return err
	}
	// Without a file name it waits for more input after the end of stdin.
	if _, err := r.execPod.output(ctx, ns, pod, strings.NewReader(string(raw)), "rabbitmqctl", "-q", "import_definitions", "/dev/stdin"); err != nil {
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
