// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

const (
	rabbitmqMetaPrefix = "rabbitmq.strategy.backups.cozystack.io/"
	// rabbitmqVolumesCondition records on a BackupJob how far its driver got; its
	// reason is one of the steps below.
	rabbitmqVolumesCondition = "VolumesSnapshotted"
	// rabbitmqStepPause is set before clients are disconnected. A reconcile that
	// finds it follows a driver that died in the pause.
	rabbitmqStepPause = "ClientsPaused"
	// rabbitmqStepStore means the snapshots are cut and clients are back.
	rabbitmqStepStore = "SnapshotsCut"

	// Recorded on a Backup of volumes, and what a restore of it relies on.
	rabbitmqMetaReplicas = rabbitmqMetaPrefix + "volumes-replicas"
	rabbitmqMetaImage    = rabbitmqMetaPrefix + "volumes-image"
	rabbitmqMetaMarker   = rabbitmqMetaPrefix + "volumes-marker"
	// rabbitmqMetaDefinitions is set when the definitions are stored next to the
	// volumes: only then can another application be restored from the backup.
	rabbitmqMetaDefinitions = rabbitmqMetaPrefix + "volumes-definitions"

	rabbitmqDefinitionsObject = "/definitions.json"

	rabbitmqDefaultPause = 30 * time.Second
	// rabbitmqSnapshotPoll is short because clients wait for it.
	rabbitmqSnapshotPoll = 200 * time.Millisecond
	// rabbitmqVolumesDeadline bounds storing or fetching the volumes.
	rabbitmqVolumesDeadline = 24 * time.Hour

	// rabbitmqMaxReplicas is past any size a cluster can have.
	rabbitmqMaxReplicas = 16

	rabbitmqDataVolume = "data"
	rabbitmqDataMount  = "/data"

	selectedNodeAnnotation = "volume.kubernetes.io/selected-node"
)

var (
	volumeSnapshotGVK        = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}
	volumeSnapshotContentGVK = volumeSnapshotGVK.GroupVersion().WithKind("VolumeSnapshotContent")
)

// rabbitmqVolumesName names the object a run makes for the broker with this
// ordinal. It comes from the UID: the name of a job may take all 63 characters.
func rabbitmqVolumesName(uid types.UID, node int) string {
	return fmt.Sprintf("rabbitmq-volume-%s-%d", uid, node)
}

func rabbitmqNodeMarker(marker string, node int) string { return marker + "/" + strconv.Itoa(node) }

func rabbitmqStatefulSet(ctx context.Context, c client.Reader, namespace, cluster string) (*appsv1.StatefulSet, error) {
	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cluster + "-server"}, sts); err != nil {
		return nil, fmt.Errorf("get the StatefulSet of RabbitmqCluster %s/%s: %w", namespace, cluster, err)
	}
	return sts, nil
}

func rabbitmqReplicas(sts *appsv1.StatefulSet) int {
	if sts.Spec.Replicas == nil {
		return 1
	}
	return int(*sts.Spec.Replicas)
}

func rabbitmqImage(sts *appsv1.StatefulSet) string {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name == rabbitmqContainer {
			return c.Image
		}
	}
	return ""
}

func rabbitmqPod(sts *appsv1.StatefulSet, node int) string {
	return sts.Name + "-" + strconv.Itoa(node)
}

func rabbitmqClaim(sts *appsv1.StatefulSet, node int) string {
	return "persistence-" + rabbitmqPod(sts, node)
}

// startRabbitmqVolumes cuts the snapshots. It holds the reconcile for as long
// as clients are kept out, and at most for the strategy's limit on top of the
// preparation.
func (r *BackupJobReconciler) startRabbitmqVolumes(ctx context.Context, j *backupsv1alpha1.BackupJob, volumes *strategyv1alpha1.RabbitmqVolumes) (ctrl.Result, error) {
	sts, err := rabbitmqStatefulSet(ctx, r.apiReader(), j.Namespace, rabbitmqClusterName(j.Spec.ApplicationRef.Name))
	if err != nil {
		return ctrl.Result{}, err
	}
	n := rabbitmqReplicas(sts)
	gap, err := r.mayAccess.rabbitmqAccessMissing(ctx, j.Namespace, rabbitmqClusterName(j.Spec.ApplicationRef.Name), n, false)
	if err != nil {
		return ctrl.Result{}, err
	}
	if gap != nil {
		if gap.passing && !rabbitmqBackupDeadlineExceeded(j.Status.StartedAt) {
			return r.requeueRabbitmqBackupWaiting(ctx, j, "AccessNotGranted", gap.message)
		}
		return r.markBackupJobFailed(ctx, j, gap.message+". The brokers were not touched")
	}
	quiet := rabbitmqQuiet{
		exec: r.execPod, namespace: j.Namespace, token: string(j.UID), limit: rabbitmqDefaultPause,
	}
	if volumes.MaxPauseSeconds > 0 {
		quiet.limit = time.Duration(volumes.MaxPauseSeconds) * time.Second
	}
	snapshots := make([]*unstructured.Unstructured, n)
	markers := make([]string, n)
	for i := range n {
		quiet.pods = append(quiet.pods, rabbitmqPod(sts, i))
		markers[i] = rabbitmqNodeMarker(string(j.UID), i)
		if snapshots[i], err = r.rabbitmqSnapshot(j, volumes, rabbitmqClaim(sts, i), i); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.setRabbitmqVolumesStep(ctx, j, rabbitmqStepPause); err != nil {
		return ctrl.Result{}, err
	}
	err = quiet.snapshot(ctx, markers, func(ctx context.Context) error { return r.cutSnapshots(ctx, snapshots) })
	if err != nil {
		return r.failRabbitmqVolumes(ctx, j, "", nil, fmt.Sprintf("cannot take a consistent snapshot of the brokers' volumes: %v", err))
	}
	if err := r.setRabbitmqVolumesStep(ctx, j, rabbitmqStepStore); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

func (r *BackupJobReconciler) rabbitmqSnapshot(j *backupsv1alpha1.BackupJob, volumes *strategyv1alpha1.RabbitmqVolumes, claim string, node int) (*unstructured.Unstructured, error) {
	spec := map[string]any{"source": map[string]any{"persistentVolumeClaimName": claim}}
	if volumes.VolumeSnapshotClassName != "" {
		spec["volumeSnapshotClassName"] = volumes.VolumeSnapshotClassName
	}
	s := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	s.SetGroupVersionKind(volumeSnapshotGVK)
	s.SetNamespace(j.Namespace)
	s.SetName(rabbitmqVolumesName(j.UID, node))
	if err := controllerutil.SetControllerReference(j, s, r.Scheme); err != nil {
		return nil, err
	}
	return s, nil
}

// cutSnapshots creates the snapshots at once and returns when the storage has
// cut all of them. They may not be ready for use yet. The storage driver
// reports that on the VolumeSnapshotContent, from where it takes another second
// or two to reach the VolumeSnapshot, and clients are waiting.
func (r *BackupJobReconciler) cutSnapshots(ctx context.Context, snapshots []*unstructured.Unstructured) error {
	return inParallel(ctx, len(snapshots), func(ctx context.Context, i int) error {
		s := snapshots[i]
		if err := r.Create(ctx, s); err != nil {
			return fmt.Errorf("create VolumeSnapshot %s: %w", s.GetName(), err)
		}
		content := &unstructured.Unstructured{}
		content.SetGroupVersionKind(volumeSnapshotContentGVK)
		// The name the snapshot controller gives to the content it creates.
		name := types.NamespacedName{Name: "snapcontent-" + string(s.GetUID())}
		var last error
		for {
			// A failed read is tried again: the pause ends the loop.
			if err := r.apiReader().Get(ctx, name, content); err == nil {
				if at, _, _ := unstructured.NestedInt64(content.Object, "status", "creationTime"); at > 0 {
					return nil
				}
				if reason, _, _ := unstructured.NestedString(content.Object, "status", "error", "message"); reason != "" {
					last = errors.New(reason)
				}
			} else if ctx.Err() == nil && !apierrors.IsNotFound(err) {
				last = err
			}
			select {
			case <-ctx.Done():
				return errors.Join(fmt.Errorf("VolumeSnapshot %s was not cut within the pause", s.GetName()), last)
			case <-time.After(rabbitmqSnapshotPoll):
			}
		}
	})
}

// storeRabbitmqVolumes copies the snapshots into the artifact, one Job per
// broker, and records the Backup.
func (r *BackupJobReconciler) storeRabbitmqVolumes(
	ctx context.Context, j *backupsv1alpha1.BackupJob, resolved *ResolvedBackupConfig,
	strategy *strategyv1alpha1.Rabbitmq, app map[string]any, artifactURI string,
) (ctrl.Result, error) {
	if rabbitmqVolumesStep(j) == rabbitmqStepPause {
		return r.failRabbitmqVolumes(ctx, j, "", nil, "the backup controller was restarted while the snapshots were being cut; clients were let in, run the backup again")
	}

	sts, err := rabbitmqStatefulSet(ctx, r.apiReader(), j.Namespace, rabbitmqClusterName(j.Spec.ApplicationRef.Name))
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.failRabbitmqVolumes(ctx, j, artifactURI, nil, err.Error())
		}
		return ctrl.Result{}, err
	}

	var podSpec *corev1.PodSpec
	var takenAt metav1.Time
	n, done := 0, 0
	// The snapshots, not the StatefulSet, say how many brokers there were.
	for ; ; n++ {
		snapshot := &unstructured.Unstructured{}
		snapshot.SetGroupVersionKind(volumeSnapshotGVK)
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: rabbitmqVolumesName(j.UID, n)}, snapshot); err != nil {
			if apierrors.IsNotFound(err) {
				break
			}
			return ctrl.Result{}, err
		}
		cutAt, _, _ := unstructured.NestedString(snapshot.Object, "status", "creationTime")
		if at, err := time.Parse(time.RFC3339, cutAt); err == nil && at.After(takenAt.Time) {
			takenAt = metav1.NewTime(at)
		}
		if ready, _, _ := unstructured.NestedBool(snapshot.Object, "status", "readyToUse"); !ready {
			continue
		}

		renderCtx := rabbitmqRenderContext(app, j.Spec.ApplicationRef.Name, j.Namespace, rabbitmqModeBackup, j.Name, artifactURI, resolved.Parameters, nil)
		job, err := r.ensureRabbitmqVolumeStoreJob(ctx, j, strategy, sts, renderCtx, n)
		if isTransientAPIError(err) {
			return ctrl.Result{}, err
		}
		if err != nil {
			return r.failRabbitmqVolumes(ctx, j, artifactURI, podSpec, fmt.Sprintf("cannot store the volume of broker %d: %v", n, err))
		}
		podSpec = &job.Spec.Template.Spec
		switch jobConditionState(job) {
		case batchv1.JobComplete:
			done++
		case batchv1.JobFailed:
			return r.failRabbitmqVolumes(ctx, j, artifactURI, podSpec, fmt.Sprintf("cannot store the volume of broker %d: %s", n, jobFailureMessage(job)))
		}
	}
	if n == 0 {
		return r.failRabbitmqVolumes(ctx, j, artifactURI, nil, "the snapshots of the brokers' volumes are gone")
	}
	if done < n {
		if j.Status.StartedAt != nil && time.Since(j.Status.StartedAt.Time) > rabbitmqVolumesDeadline {
			return r.failRabbitmqVolumes(ctx, j, artifactURI, podSpec, fmt.Sprintf("only %d of %d volumes were stored within %s", done, n, rabbitmqVolumesDeadline))
		}
		return r.requeueRabbitmqBackupWaiting(ctx, j, "StoringVolumes", fmt.Sprintf("clients are connected again; %d of %d volumes are stored", done, n))
	}

	artifact, err := r.createRabbitmqVolumesBackup(ctx, j, resolved, sts, artifactURI, podSpec, n, takenAt)
	if errors.Is(err, errBackupNameTaken) {
		return r.failRabbitmqVolumes(ctx, j, artifactURI, podSpec, err.Error())
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deleteRabbitmqVolumesObjects(ctx, j); err != nil {
		return ctrl.Result{}, err
	}
	message := "RabbitMQ volumes are stored"
	if !rabbitmqBackupHasDefinitions(artifact) {
		message += "; the definitions are not, so this backup can only be restored into the application it was taken from"
	}
	now := metav1.Now()
	j.Status.BackupRef = &corev1.LocalObjectReference{Name: artifact.Name}
	j.Status.CompletedAt = &now
	j.Status.Phase = backupsv1alpha1.BackupJobPhaseSucceeded
	apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionTrue, Reason: "BackupCompleted",
		Message: message,
	})
	return ctrl.Result{}, r.Status().Update(ctx, j)
}

// ensureRabbitmqVolumeStoreJob makes a volume from the snapshot of a broker and
// the Job that reads it.
func (r *BackupJobReconciler) ensureRabbitmqVolumeStoreJob(
	ctx context.Context, j *backupsv1alpha1.BackupJob, strategy *strategyv1alpha1.Rabbitmq,
	sts *appsv1.StatefulSet, renderCtx map[string]any, node int,
) (*batchv1.Job, error) {
	name := rabbitmqVolumesName(j.UID, node)
	job := &batchv1.Job{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: name}, job); err == nil || !apierrors.IsNotFound(err) {
		return job, err
	}

	source := &corev1.PersistentVolumeClaim{}
	if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: rabbitmqClaim(sts, node)}, source); err != nil {
		return nil, err
	}
	// The snapshot of a volume that lives on one node exists only there, and a
	// volume made from it elsewhere can come out empty.
	host, err := volumeNode(ctx, r.apiReader(), source)
	if err != nil {
		return nil, err
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: j.Namespace, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: source.Spec.AccessModes, Resources: source.Spec.Resources,
			StorageClassName: source.Spec.StorageClassName, VolumeMode: source.Spec.VolumeMode,
			DataSource: &corev1.TypedLocalObjectReference{APIGroup: &volumeSnapshotGVK.Group, Kind: volumeSnapshotGVK.Kind, Name: name},
		},
	}
	if host != "" {
		claim.Annotations = map[string]string{selectedNodeAnnotation: host}
	}
	if err := controllerutil.SetControllerReference(j, claim, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, claim); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("create the volume from the snapshot: %w", err)
	}

	job, err = rabbitmqVolumeJob(strategy, sts, renderCtx, j.Namespace, name, rabbitmqModeBackup, rabbitmqNodeMarker(string(j.UID), node), node)
	if err != nil {
		return nil, err
	}
	if host != "" {
		pinToNode(&job.Spec.Template.Spec, host)
	}
	if err := controllerutil.SetControllerReference(j, job, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	return job, nil
}

// rabbitmqVolumeJob renders the strategy's template for one broker and gives it
// the volume of the same name and the brokers' Pod security context, which owns
// the files.
func rabbitmqVolumeJob(
	strategy *strategyv1alpha1.Rabbitmq, sts *appsv1.StatefulSet, renderCtx map[string]any,
	namespace, name, mode, marker string, node int,
) (*batchv1.Job, error) {
	renderCtx["Node"], renderCtx["Marker"] = strconv.Itoa(node), marker
	rendered, err := renderRabbitmqTemplate(strategy.Spec.Template, renderCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to template Rabbitmq strategy: %w", err)
	}
	if len(rendered.Spec.Containers) == 0 {
		return nil, errors.New("the Rabbitmq strategy's template has no containers")
	}
	rendered.Spec.SecurityContext = sts.Spec.Template.Spec.SecurityContext.DeepCopy()
	rendered.Spec.Volumes = append(rendered.Spec.Volumes, corev1.Volume{
		Name:         rabbitmqDataVolume,
		VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}},
	})
	first := &rendered.Spec.Containers[0]
	first.VolumeMounts = append(first.VolumeMounts, corev1.VolumeMount{
		Name: rabbitmqDataVolume, MountPath: rabbitmqDataMount, ReadOnly: mode == rabbitmqModeBackup,
	})
	return buildRabbitmqBatchJob(namespace, name, map[string]string{rabbitmqLabelMode: mode}, rendered), nil
}

// volumeNode returns the node the broker of this claim runs on, where the data
// of a volume without remote access is.
func volumeNode(ctx context.Context, c client.Reader, claim *corev1.PersistentVolumeClaim) (string, error) {
	pod := &corev1.Pod{}
	err := c.Get(ctx, types.NamespacedName{Namespace: claim.Namespace, Name: strings.TrimPrefix(claim.Name, "persistence-")}, pod)
	if err == nil && pod.Spec.NodeName != "" {
		return pod.Spec.NodeName, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	return claim.Annotations[selectedNodeAnnotation], nil
}

func pinToNode(spec *corev1.PodSpec, node string) {
	spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
			MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}},
		}}},
	}}
}

func (r *BackupJobReconciler) createRabbitmqVolumesBackup(
	ctx context.Context, j *backupsv1alpha1.BackupJob, resolved *ResolvedBackupConfig,
	sts *appsv1.StatefulSet, artifactURI string, podSpec *corev1.PodSpec, n int, takenAt metav1.Time,
) (*backupsv1alpha1.Backup, error) {
	metadata := map[string]string{
		rabbitmqMetaReplicas: strconv.Itoa(n),
		rabbitmqMetaImage:    rabbitmqImage(sts),
		rabbitmqMetaMarker:   string(j.UID),
	}
	// Without the list the size is unknown and the definitions count as missing,
	// for good: worth a second try.
	objects, _, err := r.rabbitmqVolumesObjects(ctx, j.Namespace, artifactURI, podSpec)
	if err != nil {
		objects, _, err = r.rabbitmqVolumesObjects(ctx, j.Namespace, artifactURI, podSpec)
	}
	if err != nil {
		getLogger(ctx).Info("cannot list what a RabbitMQ backup stored", "uri", artifactURI, "error", err)
	}
	var size int64
	for _, o := range objects {
		size += o.Size
		if strings.HasSuffix(o.Key, rabbitmqDefinitionsObject) {
			metadata[rabbitmqMetaDefinitions] = "true"
		}
	}
	return r.createRabbitmqBackup(ctx, j, resolved, &backupsv1alpha1.BackupArtifact{URI: artifactURI, SizeBytes: size}, takenAt, metadata)
}

func (r *BackupJobReconciler) rabbitmqVolumesObjects(ctx context.Context, namespace, uri string, podSpec *corev1.PodSpec) ([]s3ObjectInfo, s3Connection, error) {
	ctx, cancel := context.WithTimeout(ctx, artifactSizeProbeTimeout)
	defer cancel()
	_, conn, err := r.projectedS3Connection(ctx, namespace)
	if err != nil {
		return nil, conn, err
	}
	if conn.CAPEM, conn.InsecureSkipVerify, err = r.redisS3Trust(ctx, namespace, podSpec); err != nil {
		return nil, conn, err
	}
	lister, err := r.s3Lister(conn)
	if err != nil {
		return nil, conn, err
	}
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(uri, "s3://"), "/")
	objects, err := lister.ListObjects(ctx, bucket, strings.TrimSuffix(prefix, "/")+"/", true)
	return objects, conn, err
}

// failRabbitmqVolumes fails the BackupJob and deletes what it made: the
// snapshots and volumes, and, given an artifact URI, what is already stored.
func (r *BackupJobReconciler) failRabbitmqVolumes(ctx context.Context, j *backupsv1alpha1.BackupJob, uri string, podSpec *corev1.PodSpec, message string) (ctrl.Result, error) {
	if err := r.deleteRabbitmqVolumesObjects(ctx, j); err != nil {
		return ctrl.Result{}, err
	}
	if uri != "" && podSpec != nil {
		if err := r.deleteStoredRabbitmqVolumes(ctx, j.Namespace, uri, podSpec); err != nil {
			getLogger(ctx).Info("cannot delete what a failed RabbitMQ backup stored", "uri", uri, "error", err)
		}
	}
	return r.markBackupJobFailed(ctx, j, message)
}

func (r *BackupJobReconciler) deleteStoredRabbitmqVolumes(ctx context.Context, namespace, uri string, podSpec *corev1.PodSpec) error {
	objects, conn, err := r.rabbitmqVolumesObjects(ctx, namespace, uri, podSpec)
	if err != nil || len(objects) == 0 {
		return err
	}
	remover, err := r.objectStore().remover(conn)
	if err != nil {
		return err
	}
	bucket, _, _ := strings.Cut(strings.TrimPrefix(uri, "s3://"), "/")
	for _, o := range objects {
		if err := remover.RemoveObject(ctx, bucket, o.Key); err != nil {
			return err
		}
	}
	return nil
}

// deleteRabbitmqVolumesObjects deletes the Jobs, volumes and snapshots of a run.
// They hold as much of the tenant's storage as the brokers do.
func (r *BackupJobReconciler) deleteRabbitmqVolumesObjects(ctx context.Context, j *backupsv1alpha1.BackupJob) error {
	// Snapshots are created in parallel, so a missing one does not end the list.
	for n := range rabbitmqMaxReplicas {
		meta := metav1.ObjectMeta{Namespace: j.Namespace, Name: rabbitmqVolumesName(j.UID, n)}
		snapshot := &unstructured.Unstructured{}
		snapshot.SetGroupVersionKind(volumeSnapshotGVK)
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: meta.Namespace, Name: meta.Name}, snapshot); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		for _, obj := range []client.Object{&batchv1.Job{ObjectMeta: meta}, &corev1.PersistentVolumeClaim{ObjectMeta: meta}, snapshot} {
			if err := r.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
	}
	return nil
}

func rabbitmqVolumesStep(j *backupsv1alpha1.BackupJob) string {
	if c := apimeta.FindStatusCondition(j.Status.Conditions, rabbitmqVolumesCondition); c != nil {
		return c.Reason
	}
	return ""
}

func (r *BackupJobReconciler) setRabbitmqVolumesStep(ctx context.Context, j *backupsv1alpha1.BackupJob, step string) error {
	c := metav1.Condition{
		Type: rabbitmqVolumesCondition, Status: metav1.ConditionFalse, Reason: step,
		Message: "clients are disconnected while the volumes are snapshotted",
	}
	if step == rabbitmqStepStore {
		c.Status, c.Message = metav1.ConditionTrue, "the volumes are snapshotted and clients are let in"
	}
	apimeta.SetStatusCondition(&j.Status.Conditions, c)
	return r.Status().Update(ctx, j)
}

// isTransientAPIError tells an error of the API server that may pass from one
// that will not.
func isTransientAPIError(err error) bool {
	var network net.Error
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsInternalError(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsConflict(err) || errors.As(err, &network)
}
