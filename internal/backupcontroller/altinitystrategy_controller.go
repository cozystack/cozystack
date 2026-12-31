// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/template"
)

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

const (
	altinityAppKind = "ClickHouse"

	// Mode label / values applied to the rendered batch/v1.Job so RBAC and
	// debugging tools can distinguish backup vs restore runs at a glance.
	altinityLabelMode   = "altinity.strategy.backups.cozystack.io/mode"
	altinityModeBackup  = "backup"
	altinityModeRestore = "restore"

	// Driver-metadata key prefix used to round-trip BackupClassStrategy
	// parameters through the Backup artifact. Lets a future RestoreJob
	// re-render the strategy template with the same parameter values that
	// were in effect at backup time.
	altinityParamPrefix = "altinity.strategy.backups.cozystack.io/parameter/"

	// altinityArchiveMetaKey records, on the Backup, the clickhouse-backup
	// archive its Job wrote, as named by altinityArchiveName. A restore reads
	// back exactly that archive: the newest one under the release's prefix
	// may belong to a later Backup.
	altinityArchiveMetaKey = "altinity.strategy.backups.cozystack.io/archive"

	// altinityUseSystemBucketKey records, on the backup Job and then on the
	// Backup, the application's spec.backup.useSystemBucket as it read when
	// the backup Job was created. It is not proof of where the archive went:
	// the sidecar uploads to the bucket it was last restarted with.
	altinityUseSystemBucketKey = "altinity.strategy.backups.cozystack.io/use-system-bucket"

	// altinityBucketKey records, on the backup Job and then on the Backup,
	// the system bucket the projected credentials named when the backup Job
	// was created: the bucket the sidecar of a system-bucket application
	// reads, so the one its archive went to unless the sidecar had not been
	// restarted onto it yet.
	altinityBucketKey = "altinity.strategy.backups.cozystack.io/bucket"

	altinityModeCleanup                   = "cleanup"
	altinitySkipArtifactCleanupAnnotation = "backups.cozystack.io/skip-artifact-cleanup"

	// The cleanup Job that failed is deleted to make room for the next one,
	// so the count of failed attempts and the time the next may start are
	// kept on the Backup, with the UID of the Job last counted, so that one
	// still served from the cache is not counted twice.
	altinityCleanupFailuresAnnotation   = "altinity.strategy.backups.cozystack.io/cleanup-failures"
	altinityCleanupRetryAfterAnnotation = "altinity.strategy.backups.cozystack.io/cleanup-retry-after"
	altinityCleanupFailedJobAnnotation  = "altinity.strategy.backups.cozystack.io/cleanup-failed-job"

	// altinityCleanupRetryBase is the wait after the first failed cleanup
	// Job; it doubles with each further failure up to altinityCleanupRetryMax.
	altinityCleanupRetryBase = 30 * time.Second
	altinityCleanupRetryMax  = 30 * time.Minute

	// altinityArchiveTimeLayout is the UTC timestamp that ends an archive
	// name. It is fixed-width, so names sharing a prefix sort chronologically
	// as plain strings, which is what a restore of a Backup that records no
	// archive relies on.
	altinityArchiveTimeLayout = "20060102T150405Z"

	// altinityArchiveRunTimeLayout and altinityArchiveUIDLength shape the
	// archive name of a run; see altinityArchiveName for why they are this
	// short.
	altinityArchiveRunTimeLayout = "20060102150405"
	altinityArchiveUIDLength     = 12

	// Polling cadence for the Altinity Job lifecycle. Mirrors the CNPG /
	// Velero strategy cadence so behaviour is uniform across drivers.
	altinityPollInterval = 5 * time.Second
)

// validateAltinityApplicationRef rejects ApplicationRefs that are not
// apps.cozystack.io/ClickHouse. Without this gate the dispatcher would route
// non-ClickHouse refs to the Altinity driver and the templated clickhouse-
// backup invocation would fail with confusing runtime errors.
//
// Empty APIGroup is accepted and treated as the default
// (apps.cozystack.io) - this matches the BackupClass-resolution helpers in
// backupclass_resolver.go and the Plan/BackupJob CRD docs which both default
// an unset apiGroup to apps.cozystack.io.
func validateAltinityApplicationRef(ref corev1.TypedLocalObjectReference) error {
	if ref.Kind != altinityAppKind {
		return fmt.Errorf("altinity strategy supports applicationRef.kind=%q, got %q", altinityAppKind, ref.Kind)
	}
	apiGroup := ""
	if ref.APIGroup != nil {
		apiGroup = *ref.APIGroup
	}
	if apiGroup != "" && apiGroup != backupsv1alpha1.DefaultApplicationAPIGroup {
		return fmt.Errorf("altinity strategy supports applicationRef.apiGroup=%q, got %q", backupsv1alpha1.DefaultApplicationAPIGroup, apiGroup)
	}
	return nil
}

// altinityCredentialsPropagation bounds how long kubelet takes to rewrite
// the mounted cozy-backups-creds in the ClickHouse Pod after it changes:
// its sync period (a minute by default) plus the Secret cache. About 75s was
// measured; the margin covers the rest.
const altinityCredentialsPropagation = 2 * time.Minute

// altinityEndpointCAMissing explains why the clickhouse-backup sidecar of a
// useSystemBucket application in namespace cannot verify the platform S3
// endpoint: backupStorage.endpointCASecretName names a Secret the namespace
// lacks, so the projection carries no bundle for it. It returns "" when the
// application does not use the system bucket or trusts its own
// backup.endpointCA, nothing is missing, the platform's
// insecureSkipTLSVerify turns verification off where the bundle is missing,
// or the Job jobName already exists: a run under way is left to finish.
// jobs must read past the cache, which may not show a Job created a moment
// ago.
//
// unprojected reports that the credentials Secret the sidecar mounts does
// not match the namespace yet: it lacks the bundle the namespace has, or
// still carries one the namespace dropped. The caller holds the Job until a
// projection has rewritten it and stamped the Secret, which starts
// credentialsPropagationWait.
func altinityEndpointCAMissing(ctx context.Context, c client.Client, jobs client.Reader, cfg BackupCredentialsConfig, app map[string]any, namespace, jobName string) (missing string, unprojected bool, err error) {
	if cfg.EndpointCASecretName == "" {
		return "", false, nil
	}
	if useSystemBucket, _, _ := unstructured.NestedBool(app, "spec", "backup", "useSystemBucket"); !useSystemBucket {
		return "", false, nil
	}
	// The application's own backup.endpointCA is on the sidecar's trust path
	// too, and backups that verify through it must keep running.
	if own, _, _ := unstructured.NestedString(app, "spec", "backup", "endpointCA", "name"); own != "" {
		return "", false, nil
	}
	if err := jobs.Get(ctx, types.NamespacedName{Namespace: namespace, Name: jobName}, &batchv1.Job{}); err == nil {
		return "", false, nil
	} else if !apierrors.IsNotFound(err) {
		return "", false, err
	}
	ca, err := clickHouseEndpointCA(ctx, c, cfg.EndpointCASecretName, namespace)
	if err != nil {
		return "", false, err
	}
	if len(ca) == 0 && !cfg.clickHouseSkipsVerification() {
		return fmt.Sprintf("the platform trusts the backup S3 endpoint through the ca.crt (or tls.crt) key of Secret %s, which namespace %s lacks; create it there so the clickhouse-backup sidecar can verify the endpoint",
			cfg.EndpointCASecretName, namespace), false, nil
	}
	if !cfg.IsEnabled() {
		return "", false, nil
	}
	projected := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cfg.TargetSecretName}, projected); err != nil {
		if apierrors.IsNotFound(err) {
			return "", true, nil
		}
		return "", false, err
	}
	return "", !bytes.Equal(projected.Data[clickHouseBackupCAKey], ca), nil
}

// credentialsPropagationWait returns how long to hold back creating the
// strategy Job named jobName in namespace, so that the clickhouse-backup
// sidecar, which reads the projected credentials from a mounted file, sees
// their latest content. A Job that already exists, or a namespace without
// projected credentials, does not wait.
func credentialsPropagationWait(ctx context.Context, c client.Client, secretName, namespace, jobName string) (time.Duration, error) {
	if secretName == "" {
		return 0, nil
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: jobName}, &batchv1.Job{}); err == nil {
		return 0, nil
	} else if !apierrors.IsNotFound(err) {
		return 0, err
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	raw := secret.Annotations[credentialsUpdatedAtAnnotation]
	if raw == "" {
		return 0, nil
	}
	// The projector rewrites the stamp only when the content changes, so a
	// stamp this hold cannot use stays as it is: holding on it would block
	// every Job in the namespace for good.
	updatedAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		getLogger(ctx).Error(err, "ignoring unreadable credentials stamp", "secret", namespace+"/"+secretName, "annotation", credentialsUpdatedAtAnnotation)
		return 0, nil
	}
	if updatedAt.After(time.Now().Add(altinityCredentialsPropagation)) {
		getLogger(ctx).Error(nil, "ignoring a credentials stamp further ahead than clock skew explains", "secret", namespace+"/"+secretName, "annotation", credentialsUpdatedAtAnnotation, "value", raw)
		return 0, nil
	}
	return time.Until(updatedAt.Add(altinityCredentialsPropagation)), nil
}

// clearCredentialsWait drops the Ready condition credentialsWaitCondition
// left behind, once the job no longer waits. It reports whether it did.
func clearCredentialsWait(conditions *[]metav1.Condition) bool {
	ready := apimeta.FindStatusCondition(*conditions, "Ready")
	if ready == nil || ready.Reason != credentialsWaitReason {
		return false
	}
	return apimeta.RemoveStatusCondition(conditions, "Ready")
}

// clearPredecessorWait drops the Ready condition a run set while it waited
// for the Job of an earlier owner of its name, once its own Job runs. It
// reports whether it did.
func clearPredecessorWait(conditions *[]metav1.Condition) bool {
	ready := apimeta.FindStatusCondition(*conditions, "Ready")
	if ready == nil || ready.Reason != altinityPredecessorJobReason {
		return false
	}
	return apimeta.RemoveStatusCondition(conditions, "Ready")
}

const credentialsWaitReason = "WaitingForCredentials"

// credentialsWaitCondition is the Ready condition of a job held back by
// credentialsPropagationWait.
func credentialsWaitCondition(secretName string, wait time.Duration) metav1.Condition {
	return metav1.Condition{
		Type:   "Ready",
		Status: metav1.ConditionFalse,
		Reason: credentialsWaitReason,
		Message: fmt.Sprintf("waiting %s for the updated Secret %s to reach the ClickHouse backup sidecar",
			wait.Round(time.Second), secretName),
	}
}

// jobNameForBackupJob returns the deterministic batch/v1.Job name used for
// the backup pod that drives a BackupJob. Idempotency relies on this being
// pure: a retried reconcile must hit the same Job name.
func jobNameForBackupJob(j *backupsv1alpha1.BackupJob) string {
	return j.Name + "-backup"
}

// jobNameForRestoreJob mirrors jobNameForBackupJob for the restore path.
func jobNameForRestoreJob(rj *backupsv1alpha1.RestoreJob) string {
	return rj.Name + "-restore"
}

// backupParameters extracts BackupClassStrategy parameters from a Backup's
// DriverMetadata. Round-trips the values written by reconcileAltinity at
// backup time so a later RestoreJob can render the strategy template with
// the parameter snapshot in effect when the backup was taken.
func backupParameters(b *backupsv1alpha1.Backup) map[string]string {
	out := map[string]string{}
	for k, v := range b.Spec.DriverMetadata {
		if !strings.HasPrefix(k, altinityParamPrefix) {
			continue
		}
		paramKey := strings.TrimPrefix(k, altinityParamPrefix)
		if paramKey == "" {
			continue
		}
		out[paramKey] = v
	}
	return out
}

// altinityArchiveName mints the archive name for one BackupJob from its
// persisted StartedAt and its UID, so every reconcile and every Pod retry of
// the Job writes the same archive and no other run writes it. StartedAt has
// one-second resolution, and two Plans on one schedule start their runs in
// the same second; the strategy takes a finished upload of its archive as an
// earlier attempt of its own run, so a shared name would let one run report
// the other's archive.
//
// The name is no longer than altinityArchiveNameBeforeUIDs, because it sits in
// every object key, a key is capped at 1024 bytes, and the legacy
// s3PathOverride prefix has no length limit of its own: the UID takes the room
// that dropping "clickhouse-", "T" and "Z" frees. It goes after the timestamp
// so names still sort chronologically, and the restore of a Backup that
// records no archive, which accepts only clickhouse-<release>-<timestamp>,
// never picks one of these.
func altinityArchiveName(j *backupsv1alpha1.BackupJob) string {
	uid := strings.ReplaceAll(string(j.UID), "-", "")
	uid = uid[:min(len(uid), altinityArchiveUIDLength)]
	return fmt.Sprintf("%s-%s-%s", j.Spec.ApplicationRef.Name, j.Status.StartedAt.UTC().Format(altinityArchiveRunTimeLayout), uid)
}

// altinityArchiveNameBeforeUIDs is the name a controller that did not append
// the UID gave the same BackupJob, which a Job it created before an upgrade
// still writes.
func altinityArchiveNameBeforeUIDs(j *backupsv1alpha1.BackupJob) string {
	return fmt.Sprintf("clickhouse-%s-%s", j.Spec.ApplicationRef.Name, j.Status.StartedAt.UTC().Format(altinityArchiveTimeLayout))
}

// altinityJobCarriesArchive reports whether the Job's Pod was rendered with
// the archive name. A Job created by a controller that predates archive
// names, or rendered from a strategy that names its own archives, wrote an
// archive under another name, and recording this one would point the Backup
// at an archive that does not exist. The name has to stand on its own: the
// name without the UID starts the name with it, and a strategy may append to
// either.
func altinityJobCarriesArchive(job *batchv1.Job, archive string) bool {
	spec, err := json.Marshal(job.Spec.Template.Spec)
	if err != nil {
		return false
	}
	whole := regexp.MustCompile(`(^|[^A-Za-z0-9._-])` + regexp.QuoteMeta(archive) + `($|[^A-Za-z0-9._-])`)
	return whole.Match(spec)
}

// renderAltinityTemplate runs the strategy's PodTemplateSpec through the
// repository's text/template engine with the same context shape as the CNPG
// driver: every string field is templated against the application object,
// the release shorthand, the run mode, the archive name, and the resolved
// parameters.
func renderAltinityTemplate(
	tmpl corev1.PodTemplateSpec,
	app map[string]any,
	releaseName, releaseNamespace, mode, archiveName string,
	parameters map[string]string,
	backup *backupsv1alpha1.Backup,
) (*corev1.PodTemplateSpec, error) {
	ctxMap := map[string]any{
		"Application": app,
		"Release": map[string]string{
			"Name":      releaseName,
			"Namespace": releaseNamespace,
		},
		"Mode":        mode,
		"ArchiveName": archiveName,
		"Parameters":  parameters,
	}
	if backup != nil {
		// Expose ApplicationRef so restore strategies can reference the
		// SOURCE release name even when restoring into a differently-
		// named target (to-copy). The destination release name is in
		// .Release.Name (set above to targetAppName); without
		// .Backup.ApplicationRef.Name there is no way for the strategy
		// template to filter "list/remote" results by source-release
		// prefix when the sidecar's S3_PATH points at the source's
		// prefix via backup.s3PathOverride.
		sourceAPIGroup := ""
		if backup.Spec.ApplicationRef.APIGroup != nil {
			sourceAPIGroup = *backup.Spec.ApplicationRef.APIGroup
		}
		ctxMap["Backup"] = map[string]any{
			"Name":      backup.Name,
			"Namespace": backup.Namespace,
			"ApplicationRef": map[string]string{
				"APIGroup": sourceAPIGroup,
				"Kind":     backup.Spec.ApplicationRef.Kind,
				"Name":     backup.Spec.ApplicationRef.Name,
			},
			// In the archive-name layout, so a strategy can compare it with
			// the timestamp an archive name ends in.
			"TakenAt": backup.Spec.TakenAt.UTC().Format(altinityArchiveTimeLayout),
		}
	}
	return template.Template(&tmpl, ctxMap)
}

// ---------------------------------------------------------------------------
// BackupJob path
// ---------------------------------------------------------------------------

func (r *BackupJobReconciler) reconcileAltinity(ctx context.Context, j *backupsv1alpha1.BackupJob, resolved *ResolvedBackupConfig) (ctrl.Result, error) {
	logger := getLogger(ctx)
	logger.Debug("reconciling Altinity strategy", "backupjob", j.Name, "phase", j.Status.Phase)

	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded ||
		j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		return ctrl.Result{}, nil
	}

	if err := validateAltinityApplicationRef(j.Spec.ApplicationRef); err != nil {
		return r.markBackupJobFailed(ctx, j, err.Error())
	}

	// First-reconcile bookkeeping. Refetch before writing StartedAt so a
	// stale informer cache cannot silently slide the timestamp forward
	// across reconciles, mirroring reconcileCNPG's pattern.
	if j.Status.StartedAt == nil {
		fresh := &backupsv1alpha1.BackupJob{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: j.Name}, fresh); err != nil {
			return ctrl.Result{}, err
		}
		if fresh.Status.StartedAt != nil {
			j.Status.StartedAt = fresh.Status.StartedAt
			j.Status.Phase = fresh.Status.Phase
		} else {
			base := fresh.DeepCopy()
			now := metav1.Now()
			fresh.Status.StartedAt = &now
			fresh.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
			if err := r.Status().Patch(ctx, fresh, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
			// Requeue so the next reconcile re-Gets j with the post-patch
			// ResourceVersion. Copying StartedAt/Phase back into the local
			// j here would leave any subsequent r.Status().Update calls in
			// the same reconcile carrying the pre-patch ResourceVersion
			// and failing with Conflict. Mirrors reconcileCNPG.
			return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
		}
	}

	strategy := &strategyv1alpha1.Altinity{}
	if err := r.Get(ctx, client.ObjectKey{Name: resolved.StrategyRef.Name}, strategy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.requeueStrategyNotReady(ctx, j, resolved.StrategyRef.Name)
		}
		return ctrl.Result{}, err
	}

	app, err := r.getApplicationUnstructured(ctx, j.Namespace, j.Spec.ApplicationRef)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf("ClickHouse application not found: %s/%s", j.Namespace, j.Spec.ApplicationRef.Name))
		}
		return ctrl.Result{}, err
	}

	archive := altinityArchiveName(j)
	rendered, err := renderAltinityTemplate(
		strategy.Spec.Template,
		app,
		j.Spec.ApplicationRef.Name,
		j.Namespace,
		altinityModeBackup,
		archive,
		resolved.Parameters,
		nil,
	)
	if err != nil {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to template Altinity strategy: %v", err))
	}

	if missing, unprojected, err := altinityEndpointCAMissing(ctx, r.Client, r.apiReader(), r.CredentialsConfig, app, j.Namespace, jobNameForBackupJob(j)); err != nil {
		return ctrl.Result{}, err
	} else if missing != "" {
		return r.markBackupJobFailed(ctx, j, missing)
	} else if unprojected {
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}

	wait, err := credentialsPropagationWait(ctx, r.Client, r.CredentialsConfig.TargetSecretName, j.Namespace, jobNameForBackupJob(j))
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait > 0 {
		apimeta.SetStatusCondition(&j.Status.Conditions, credentialsWaitCondition(r.CredentialsConfig.TargetSecretName, wait))
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	useSystemBucket, _, err := unstructured.NestedBool(app, "spec", "backup", "useSystemBucket")
	if err != nil {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to read spec.backup.useSystemBucket: %v", err))
	}
	jobAnnotations := map[string]string{altinityUseSystemBucketKey: fmt.Sprint(useSystemBucket)}
	if useSystemBucket {
		bucket, berr := altinitySystemBucket(ctx, r.Client, r.CredentialsConfig, j.Namespace)
		if berr != nil {
			return ctrl.Result{}, berr
		}
		if bucket != "" {
			jobAnnotations[altinityBucketKey] = bucket
		}
	}

	batchJob, err := r.ensureAltinityJob(ctx, j, j.Namespace, jobNameForBackupJob(j),
		altinityModeBackup,
		map[string]string{
			backupsv1alpha1.OwningJobNameLabel:      j.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: j.Namespace,
		},
		jobAnnotations,
		rendered,
	)
	if errors.Is(err, errAltinityPredecessorJob) {
		apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  altinityPredecessorJobReason,
			Message: err.Error(),
		})
		if uerr := r.Status().Update(ctx, j); uerr != nil {
			return ctrl.Result{}, uerr
		}
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
	if err != nil {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to ensure batch/v1.Job: %v", err))
	}

	switch jobConditionState(batchJob) {
	case batchv1.JobComplete:
		if j.Status.BackupRef != nil {
			return ctrl.Result{}, nil
		}
		if !altinityJobCarriesArchive(batchJob, archive) {
			archive = altinityArchiveNameBeforeUIDs(j)
			if !altinityJobCarriesArchive(batchJob, archive) {
				archive = ""
			}
		}
		// The flow stamped on the Job when it was created is the closest the
		// controller sees to the bucket the sidecar uploads to, since the
		// application may switch before the Job is seen complete; a Job
		// created before that stamp existed falls back to the application.
		flow, ok := batchJob.Annotations[altinityUseSystemBucketKey]
		if !ok {
			flow = fmt.Sprint(useSystemBucket)
		}
		artifact, err := r.createAltinityBackupArtifact(ctx, j, resolved, archive, flow, batchJob.Annotations[altinityBucketKey])
		if err != nil {
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to create Backup artifact: %v", err))
		}
		now := metav1.Now()
		j.Status.BackupRef = &corev1.LocalObjectReference{Name: artifact.Name}
		j.Status.CompletedAt = &now
		j.Status.Phase = backupsv1alpha1.BackupJobPhaseSucceeded
		apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "BackupCompleted",
			Message: "clickhouse-backup Job completed",
		})
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil

	case batchv1.JobFailed:
		message := jobFailureMessage(batchJob)
		if message == "" {
			message = "clickhouse-backup Job reported Failed"
		}
		return r.markBackupJobFailed(ctx, j, message)

	default:
		if clearCredentialsWait(&j.Status.Conditions) || clearPredecessorWait(&j.Status.Conditions) {
			if err := r.Status().Update(ctx, j); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
}

// ensureAltinityJob materialises a batch/v1.Job from the rendered
// PodTemplateSpec, idempotently. The Job is named deterministically per
// owning BackupJob/RestoreJob, so a retried reconcile observes the existing
// Job rather than creating a duplicate. The Job is rendered in the owning
// BackupJob's namespace (the only supported case - BackupJob.Spec.
// ApplicationRef is corev1.TypedLocalObjectReference) and carries a
// controllerRef so kube-gc collects it (and the running Pod) when the
// BackupJob is deleted.
func (r *BackupJobReconciler) ensureAltinityJob(
	ctx context.Context,
	owner client.Object,
	namespace, name, mode string,
	ownerLabels, annotations map[string]string,
	rendered *corev1.PodTemplateSpec,
) (*batchv1.Job, error) {
	existing := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, existing)
	if err == nil {
		return existing, checkAltinityJobController(r.Scheme, existing, owner)
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}

	labels := map[string]string{altinityLabelMode: mode}
	maps.Copy(labels, ownerLabels)

	desired := buildAltinityBatchJob(namespace, name, labels, rendered)
	desired.Annotations = annotations
	if err := controllerutil.SetControllerReference(owner, desired, r.Scheme); err != nil {
		return nil, fmt.Errorf("set controller reference on backup Job: %w", err)
	}
	if err := r.Create(ctx, desired); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, existing); err != nil {
				return nil, err
			}
			return existing, checkAltinityJobController(r.Scheme, existing, owner)
		}
		return nil, err
	}
	return desired, nil
}

// altinityPredecessorJobReason is the Ready reason of a run that waits for
// the Job of an earlier owner of its name to be removed.
const altinityPredecessorJobReason = "PredecessorJobPending"

// errAltinityPredecessorJob marks a Job left under the Job name by an earlier
// BackupJob or RestoreJob of the same name. Its owner is gone, so the garbage
// collector removes it, and the new owner waits for that instead of failing.
var errAltinityPredecessorJob = errors.New("waiting for the garbage collector to remove a Job of an earlier owner of the same name")

// checkAltinityJobController refuses a Job under owner's Job name that owner
// does not control. A BackupJob or RestoreJob re-created under a used name
// meets the Job of the earlier one, and that Job's completion says nothing
// about this run.
func checkAltinityJobController(scheme *runtime.Scheme, job *batchv1.Job, owner client.Object) error {
	if metav1.IsControlledBy(job, owner) {
		return nil
	}
	gvk, err := apiutil.GVKForObject(owner, scheme)
	if err != nil {
		return err
	}
	if ref := metav1.GetControllerOf(job); ref != nil && ref.Kind == gvk.Kind && ref.Name == owner.GetName() {
		if gv, perr := schema.ParseGroupVersion(ref.APIVersion); perr == nil && gv.Group == gvk.Group {
			return fmt.Errorf("%w: Job %s", errAltinityPredecessorJob, job.Name)
		}
	}
	return fmt.Errorf("Job %s, which this %s did not create, holds its Job name", job.Name, gvk.Kind)
}

// ensureAltinityRestoreJob mirrors ensureAltinityJob from the RestoreJob
// reconciler. The Job lives in the RestoreJob's namespace - both
// BackupRef and TargetApplicationRef on RestoreJob are
// corev1.TypedLocalObjectReference (no Namespace field), so cross-namespace
// restore is not representable in the current API and the Job always gets
// a controllerRef on the RestoreJob.
func (r *RestoreJobReconciler) ensureAltinityRestoreJob(
	ctx context.Context,
	owner client.Object,
	namespace, name, mode string,
	ownerLabels map[string]string,
	rendered *corev1.PodTemplateSpec,
) (*batchv1.Job, error) {
	existing := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, existing)
	if err == nil {
		return existing, checkAltinityJobController(r.Scheme, existing, owner)
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}

	labels := map[string]string{altinityLabelMode: mode}
	maps.Copy(labels, ownerLabels)

	desired := buildAltinityBatchJob(namespace, name, labels, rendered)
	if err := controllerutil.SetControllerReference(owner, desired, r.Scheme); err != nil {
		return nil, fmt.Errorf("set controller reference on restore Job: %w", err)
	}
	if err := r.Create(ctx, desired); err != nil {
		if apierrors.IsAlreadyExists(err) {
			if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, existing); err != nil {
				return nil, err
			}
			return existing, checkAltinityJobController(r.Scheme, existing, owner)
		}
		return nil, err
	}
	return desired, nil
}

// buildAltinityBatchJob assembles the typed batch/v1.Job that wraps the
// rendered PodTemplateSpec. RestartPolicyNever and a small backoff cap match
// what a one-shot dump-style backup needs - the tool either succeeds or
// fails, retries inside the same Pod don't add value.
func buildAltinityBatchJob(namespace, name string, labels map[string]string, rendered *corev1.PodTemplateSpec) *batchv1.Job {
	pod := *rendered.DeepCopy()
	if pod.Spec.RestartPolicy == "" {
		pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	}
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	maps.Copy(pod.Labels, labels)
	backoffLimit := int32(2)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template:     pod,
		},
	}
}

// jobConditionState reports the terminal condition (Complete/Failed) for a
// batch/v1.Job, or the empty string while the Job is still running.
// apimeta-style helpers don't ship a batch-specific finder, so we walk the
// typed slice directly - no string matching, no re-implementation of
// generic condition logic.
func jobConditionState(j *batchv1.Job) batchv1.JobConditionType {
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		if c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed {
			return c.Type
		}
	}
	return ""
}

// jobFailureMessage returns the message of the JobFailed condition, if any.
// Used to surface the underlying clickhouse-backup error on the BackupJob
// status without re-templating it.
func jobFailureMessage(j *batchv1.Job) string {
	if c := jobFailedCondition(j); c != nil {
		return c.Message
	}
	return ""
}

func jobFailedCondition(j *batchv1.Job) *batchv1.JobCondition {
	for i := range j.Status.Conditions {
		if c := &j.Status.Conditions[i]; c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return c
		}
	}
	return nil
}

// createAltinityBackupArtifact materialises a Cozystack Backup carrying the
// strategy reference, the archive the Job wrote (when known) and the
// BackupClassStrategy parameters in effect at backup time. Parameters
// round-trip via DriverMetadata under altinityParamPrefix so a later
// RestoreJob can re-render the strategy template against the same values.
func (r *BackupJobReconciler) createAltinityBackupArtifact(
	ctx context.Context,
	j *backupsv1alpha1.BackupJob,
	resolved *ResolvedBackupConfig,
	archive, useSystemBucket, bucket string,
) (*backupsv1alpha1.Backup, error) {
	driverMD := map[string]string{altinityUseSystemBucketKey: useSystemBucket}
	if archive != "" {
		driverMD[altinityArchiveMetaKey] = archive
	}
	if bucket != "" {
		driverMD[altinityBucketKey] = bucket
	}
	for k, v := range resolved.Parameters {
		driverMD[altinityParamPrefix+k] = v
	}

	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      j.Name,
			Namespace: j.Namespace,
			// The archive is deleted from the finalizer; without it at creation,
			// a Backup deleted before the Backup reconciler first sees it goes
			// at once and leaves its archive in the bucket.
			Finalizers: []string{backupFinalizer},
		},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: j.Spec.ApplicationRef,
			StrategyRef:    resolved.StrategyRef,
			TakenAt:        metav1.Now(),
			DriverMetadata: driverMD,
		},
		Status: backupsv1alpha1.BackupStatus{
			Phase: backupsv1alpha1.BackupPhaseReady,
		},
	}
	if j.Spec.PlanRef != nil {
		backup.Spec.PlanRef = j.Spec.PlanRef
	}
	// Status fields set on the struct above are dropped server-side, because
	// Backup has the status subresource.
	if err := r.Create(ctx, backup); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		existing := &backupsv1alpha1.Backup{}
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: backup.Name}, existing); getErr != nil {
			return nil, getErr
		}
		// A Backup outlives its BackupJob, so a BackupJob re-created under a
		// used name meets the earlier run's Backup here. Only one recording
		// this run's archive was created by an earlier reconcile of this run.
		if got := existing.Spec.DriverMetadata[altinityArchiveMetaKey]; got != archive {
			return nil, fmt.Errorf("existing Backup %s/%s records archive %q, not %q that this run wrote",
				backup.Namespace, backup.Name, got, archive)
		}
		return existing, nil
	}
	return backup, nil
}

// getApplicationUnstructured fetches the application object via the dynamic
// client. The strategy template needs the live object to allow expressions
// like {{ .Application.spec.shards }} - a typed client would force the
// driver to import every supported app's Go types.
//
// validateAltinityApplicationRef accepts an empty APIGroup as the documented
// default ("apps.cozystack.io"); RESTMapping must apply the same default so
// a BackupJob/RestoreJob with apiGroup omitted does not blow up at lookup
// time with a misleading "no matches for /ClickHouse" error.
func (r *BackupJobReconciler) getApplicationUnstructured(ctx context.Context, namespace string, ref corev1.TypedLocalObjectReference) (map[string]any, error) {
	group := backupsv1alpha1.DefaultApplicationAPIGroup
	if ref.APIGroup != nil && *ref.APIGroup != "" {
		group = *ref.APIGroup
	}
	mapping, err := r.RESTMapping(schema.GroupKind{Group: group, Kind: ref.Kind})
	if err != nil {
		return nil, err
	}
	ns := namespace
	if mapping.Scope.Name() != apimeta.RESTScopeNameNamespace {
		ns = ""
	}
	obj, err := r.Resource(mapping.Resource).Namespace(ns).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return obj.Object, nil
}

// getApplicationUnstructured is the RestoreJob-side mirror. Same APIGroup
// default applies (see the BackupJob variant for the rationale).
func (r *RestoreJobReconciler) getApplicationUnstructured(ctx context.Context, namespace string, ref corev1.TypedLocalObjectReference) (map[string]any, error) {
	group := backupsv1alpha1.DefaultApplicationAPIGroup
	if ref.APIGroup != nil && *ref.APIGroup != "" {
		group = *ref.APIGroup
	}
	mapping, err := r.RESTMapping(schema.GroupKind{Group: group, Kind: ref.Kind})
	if err != nil {
		return nil, err
	}
	ns := namespace
	if mapping.Scope.Name() != apimeta.RESTScopeNameNamespace {
		ns = ""
	}
	obj, err := r.Resource(mapping.Resource).Namespace(ns).Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return obj.Object, nil
}

// ---------------------------------------------------------------------------
// RestoreJob path
// ---------------------------------------------------------------------------

func (r *RestoreJobReconciler) reconcileAltinityRestore(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	logger := getLogger(ctx)
	logger.Debug("reconciling Altinity restore", "restorejob", restoreJob.Name, "backup", backup.Name)

	if restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded ||
		restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		return ctrl.Result{}, nil
	}

	if err := validateAltinityApplicationRef(backup.Spec.ApplicationRef); err != nil {
		return r.markRestoreJobFailed(ctx, restoreJob, err.Error())
	}

	// Resolve the effective restore target.
	//
	// RestoreJob.spec.targetApplicationRef is corev1.TypedLocalObjectReference
	// by design - "Local" means the referenced object lives in the same
	// namespace as the RestoreJob (and, since backupRef is also a
	// LocalObjectReference, the same namespace as the source Backup). The
	// driver therefore restores into restoreJob.Namespace; cross-namespace
	// restore is intentionally unsupported until the Cozystack RestoreJob
	// API gains an explicit cross-namespace target type. For documentation
	// see examples/backups/clickhouse/92-scenario-user-restore.md.
	targetNamespace := restoreJob.Namespace
	targetAppName := backup.Spec.ApplicationRef.Name
	targetAppKind := backup.Spec.ApplicationRef.Kind
	targetAPIGroup := ""
	if backup.Spec.ApplicationRef.APIGroup != nil {
		targetAPIGroup = *backup.Spec.ApplicationRef.APIGroup
	}
	if restoreJob.Spec.TargetApplicationRef != nil {
		if restoreJob.Spec.TargetApplicationRef.Name != "" {
			targetAppName = restoreJob.Spec.TargetApplicationRef.Name
		}
		if restoreJob.Spec.TargetApplicationRef.Kind != "" {
			targetAppKind = restoreJob.Spec.TargetApplicationRef.Kind
		}
		if restoreJob.Spec.TargetApplicationRef.APIGroup != nil {
			targetAPIGroup = *restoreJob.Spec.TargetApplicationRef.APIGroup
		}
	}
	targetRef := corev1.TypedLocalObjectReference{
		APIGroup: new(targetAPIGroup),
		Kind:     targetAppKind,
		Name:     targetAppName,
	}
	if err := validateAltinityApplicationRef(targetRef); err != nil {
		return r.markRestoreJobFailed(ctx, restoreJob, err.Error())
	}

	if restoreJob.Status.StartedAt == nil {
		fresh := &backupsv1alpha1.RestoreJob{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: restoreJob.Namespace, Name: restoreJob.Name}, fresh); err != nil {
			return ctrl.Result{}, err
		}
		if fresh.Status.StartedAt != nil {
			restoreJob.Status.StartedAt = fresh.Status.StartedAt
			restoreJob.Status.Phase = fresh.Status.Phase
		} else {
			base := fresh.DeepCopy()
			now := metav1.Now()
			fresh.Status.StartedAt = &now
			fresh.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
			if err := r.Status().Patch(ctx, fresh, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
			// Requeue so the next reconcile re-Gets restoreJob with the
			// post-patch ResourceVersion. Mirrors the BackupJob path above
			// and reconcileCNPG. See the comment there for the rationale.
			return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
		}
	}

	strategy := &strategyv1alpha1.Altinity{}
	if err := r.Get(ctx, client.ObjectKey{Name: backup.Spec.StrategyRef.Name}, strategy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.requeueRestoreStrategyNotReady(ctx, restoreJob, backup.Spec.StrategyRef.Name)
		}
		return ctrl.Result{}, err
	}

	app, err := r.getApplicationUnstructured(ctx, targetNamespace, targetRef)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
				"target ClickHouse application not found: %s/%s (deploy it before requesting a copy restore)",
				targetNamespace, targetAppName))
		}
		return ctrl.Result{}, err
	}

	rendered, err := renderAltinityTemplate(
		strategy.Spec.Template,
		app,
		targetAppName,
		targetNamespace,
		altinityModeRestore,
		backup.Spec.DriverMetadata[altinityArchiveMetaKey],
		backupParameters(backup),
		backup,
	)
	if err != nil {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("failed to template Altinity strategy: %v", err))
	}

	if missing, unprojected, err := altinityEndpointCAMissing(ctx, r.Client, r.apiReader(), r.CredentialsConfig, app, targetNamespace, jobNameForRestoreJob(restoreJob)); err != nil {
		return ctrl.Result{}, err
	} else if missing != "" {
		return r.markRestoreJobFailed(ctx, restoreJob, missing)
	} else if unprojected {
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}

	wait, err := credentialsPropagationWait(ctx, r.Client, r.CredentialsConfig.TargetSecretName, targetNamespace, jobNameForRestoreJob(restoreJob))
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait > 0 {
		apimeta.SetStatusCondition(&restoreJob.Status.Conditions, credentialsWaitCondition(r.CredentialsConfig.TargetSecretName, wait))
		if err := r.Status().Update(ctx, restoreJob); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	batchJob, err := r.ensureAltinityRestoreJob(ctx, restoreJob, targetNamespace, jobNameForRestoreJob(restoreJob),
		altinityModeRestore,
		map[string]string{
			backupsv1alpha1.OwningJobNameLabel:      restoreJob.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: restoreJob.Namespace,
		},
		rendered,
	)
	if errors.Is(err, errAltinityPredecessorJob) {
		apimeta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionFalse,
			Reason:  altinityPredecessorJobReason,
			Message: err.Error(),
		})
		if uerr := r.Status().Update(ctx, restoreJob); uerr != nil {
			return ctrl.Result{}, uerr
		}
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
	if err != nil {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("failed to ensure batch/v1.Job: %v", err))
	}

	switch jobConditionState(batchJob) {
	case batchv1.JobComplete:
		now := metav1.Now()
		restoreJob.Status.CompletedAt = &now
		restoreJob.Status.Phase = backupsv1alpha1.RestoreJobPhaseSucceeded
		apimeta.SetStatusCondition(&restoreJob.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "RestoreCompleted",
			Message: "clickhouse-backup Job completed",
		})
		if err := r.Status().Update(ctx, restoreJob); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil

	case batchv1.JobFailed:
		message := jobFailureMessage(batchJob)
		if message == "" {
			message = "clickhouse-backup restore Job reported Failed"
		}
		return r.markRestoreJobFailed(ctx, restoreJob, message)

	default:
		if clearCredentialsWait(&restoreJob.Status.Conditions) || clearPredecessorWait(&restoreJob.Status.Conditions) {
			if err := r.Status().Update(ctx, restoreJob); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
}

// altinityArchiveNamePattern keeps the recorded archive name a single URL
// path segment; the name is interpolated into the sidecar's delete route.
var altinityArchiveNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// altinityArchiveNamedBeforeUIDs matches a name ending in its start time, as a
// controller that did not append the BackupJob's UID gave it. Two runs of one
// application started in the same second got that name, and a run still in
// flight across the upgrade may yet record it, so no Backup can tell that the
// archive is its alone.
var altinityArchiveNamedBeforeUIDs = regexp.MustCompile(`-[0-9]{8}T[0-9]{6}Z$`)

// altinityCleanupScript deletes one remote archive through the
// clickhouse-backup sidecar (POST /backup/delete/{where}/{name} in 2.7.x).
// The sidecar answers 423 while any other operation runs, a backup of the
// same application included, and cannot be reached at all while its Pod
// restarts, so the delete is retried until it is answered and accepted within
// a budget kept shorter than the Job's activeDeadlineSeconds. It
// answers 500 with "is not found on remote storage" for an archive that is
// already gone, which is the outcome cleanup wants; every other non-200
// answer (a ClickHouse or S3 error) fails the Pod so the controller retries.
const altinityCleanupScript = `set -eu
deadline=$(( $(date +%s) + 540 ))
while :; do
  left=$(( deadline - $(date +%s) ))
  if [ "${left}" -le 0 ]; then
    echo "delete ${ARCHIVE_NAME} not run: the sidecar stayed busy with another operation or unreachable" >&2
    exit 1
  fi
  if resp=$(curl -sS --max-time "${left}" -u "${API_USERNAME}:${API_PASSWORD}" -w '\n%{http_code}' -X POST "http://${API_HOST}:7171/backup/delete/remote/${ARCHIVE_NAME}"); then
    code=$(printf '%s' "${resp}" | tail -n 1)
    [ "${code}" = "423" ] || break
  fi
  sleep 5
done
body=$(printf '%s' "${resp}" | sed '$d')
if [ "${code}" = "200" ]; then
  echo "deleted ${ARCHIVE_NAME}"
  exit 0
fi
case "${body}" in
  *"is not found on remote storage"*)
    echo "${ARCHIVE_NAME} is already absent"
    exit 0
    ;;
esac
echo "delete ${ARCHIVE_NAME} failed: HTTP ${code}: ${body}" >&2
exit 1
`

// cleanupAltinityBackup deletes the remote archive of a system-bucket Backup
// and holds the Backup until the delete finished. Nothing else prunes that
// bucket, so a Backup removed without this leaks its archive for good. An
// application on its own bucket keeps the archive's lifecycle, the same split
// as the MongoDB driver. The delete runs through the application's sidecar,
// so it needs the application; once that is gone,
// cleanupOrphanedAltinityArchive deletes the archive from the bucket itself.
// When the namespace is going away, the Backup is released with a Warning
// Event naming the archive left.
//
// The cleanup Pod is built here, not rendered from the strategy template: the
// shipped and the example templates run restore_remote for every mode other
// than backup, so a template rendered in a delete mode would overwrite live
// data. Only the strategy container's image, how to pull it, and where the
// strategy's Pods may be scheduled are taken from the template, rendered as
// for the strategy's own Pods.
func (r *BackupReconciler) cleanupAltinityBackup(ctx context.Context, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	logger := getLogger(ctx)
	jobKey := types.NamespacedName{Namespace: backup.Namespace, Name: backup.Name + "-cleanup"}

	if backup.Annotations[altinitySkipArtifactCleanupAnnotation] == "true" {
		existing := &batchv1.Job{}
		err := r.Get(ctx, jobKey, existing)
		switch {
		case err == nil:
			if !isAltinityCleanupJob(existing) {
				break
			}
			if derr := r.deleteAltinityCleanupJob(ctx, existing); derr != nil {
				return ctrl.Result{}, derr
			}
		case !apierrors.IsNotFound(err):
			return ctrl.Result{}, err
		}
		logger.Debug("skipping Altinity archive cleanup per annotation", "backup", backup.Name)
		return ctrl.Result{}, nil
	}

	archive := backup.Spec.DriverMetadata[altinityArchiveMetaKey]
	if archive == "" || backup.Spec.DriverMetadata[altinityUseSystemBucketKey] != "true" {
		return ctrl.Result{}, nil
	}
	if !altinityArchiveNamePattern.MatchString(archive) {
		return r.releaseAltinityCleanup(ctx, backup, archive, "the recorded archive name is not a valid archive name"), nil
	}

	job := &batchv1.Job{}
	err := r.Get(ctx, jobKey, job)
	switch {
	case apierrors.IsNotFound(err):
		terminating, nsErr := r.namespaceTerminating(ctx, backup.Namespace)
		if nsErr != nil {
			return ctrl.Result{}, nsErr
		}
		if terminating {
			return r.releaseAltinityCleanup(ctx, backup, archive, "namespace is terminating"), nil
		}
		if altinityArchiveNamedBeforeUIDs.MatchString(archive) {
			return r.releaseAltinityCleanup(ctx, backup, archive,
				"the archive is named without its BackupJob's UID, so another run started in the same second may have written or still be writing it"), nil
		}
		// The delete goes through the application's current sidecar. One that
		// has since moved to its own bucket reports the archive as not found
		// there, which the script would take for a completed delete.
		app, onSystemBucket, found, aerr := r.altinityAppOnSystemBucket(ctx, backup)
		if aerr != nil {
			return ctrl.Result{}, aerr
		}
		if !found {
			return r.cleanupOrphanedAltinityArchive(ctx, backup, archive)
		}
		if app.GetDeletionTimestamp() != nil {
			// Its Secrets and sidecar go before it does, while its release
			// waits for its hooks. Once it is gone, the archive is deleted
			// from the bucket itself.
			getLogger(ctx).Debug("holding the Altinity archive delete until the application is gone", "backup", backup.Name)
			if r.Recorder != nil {
				r.Recorder.Eventf(backup, corev1.EventTypeNormal, "ArtifactCleanupWaiting",
					"the ClickHouse application is being deleted; archive %s is deleted once it is gone. Annotate the Backup %s=true to release it now and leave the archive",
					archive, altinitySkipArtifactCleanupAnnotation)
			}
			return ctrl.Result{RequeueAfter: altinityOrphanCleanupRetryInterval}, nil
		}
		strategy := &strategyv1alpha1.Altinity{}
		if err := r.Get(ctx, client.ObjectKey{Name: backup.Spec.StrategyRef.Name}, strategy); err != nil {
			if apierrors.IsNotFound(err) {
				return r.releaseAltinityCleanup(ctx, backup, archive, "strategy CR is gone"), nil
			}
			return ctrl.Result{}, err
		}
		containers := strategy.Spec.Template.Spec.Containers
		if len(containers) == 0 || containers[0].Image == "" {
			return r.releaseAltinityCleanup(ctx, backup, archive, "strategy template has no container image"), nil
		}
		if !onSystemBucket {
			return r.releaseAltinityCleanup(ctx, backup, archive, "the ClickHouse application no longer uses the system bucket"), nil
		}
		if recorded, current, changed, berr := r.altinityBucketChange(ctx, backup); berr != nil {
			return ctrl.Result{}, berr
		} else if changed {
			return r.releaseAltinityCleanup(ctx, backup, archive,
				fmt.Sprintf("the archive was written to bucket %s, but the system bucket is now %s", recorded, altinityBucketName(current))), nil
		}
		release := backup.Spec.ApplicationRef.Name
		authSecret := "clickhouse-" + release + "-backup-api-auth"
		if serr := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: authSecret}, &corev1.Secret{}); serr != nil {
			if apierrors.IsNotFound(serr) {
				return r.releaseAltinityCleanup(ctx, backup, archive,
					fmt.Sprintf("Secret %s is gone, so the application's backup sidecar cannot be called", authSecret)), nil
			}
			return ctrl.Result{}, serr
		}
		if wait := altinityCleanupRetryWait(ctx, backup, time.Now()); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		// The delete may be the sidecar's first S3 call since its Pod started,
		// and that call fixes its trust pool for good: a platform CA must be
		// projected, and reach the sidecar, before it.
		var refreshErr error
		if r.CredentialsConfig.EndpointCASecretName != "" {
			if perr := ProjectBackupCredentials(ctx, r.Client, r.CredentialsConfig, backup.Namespace); perr != nil {
				// Only an apiserver error is worth a retry here. A source that
				// is gone or malformed may never come back, while the sidecar
				// can delete with the credentials already in place; the check
				// below still holds the delete if the CA in place is not the
				// namespace's.
				var projErr *ProjectionError
				if !errors.As(perr, &projErr) || projErr.Reason == ReasonAPIError {
					return ctrl.Result{}, perr
				}
				refreshErr = perr
				logger.Info("could not refresh the projected credentials before the Altinity archive delete", "backup", backup.Name, "reason", perr.Error())
			}
		}
		if missing, unprojected, merr := altinityEndpointCAMissing(ctx, r.Client, r.apiReader(), r.CredentialsConfig, app.Object, backup.Namespace, jobKey.Name); merr != nil {
			return ctrl.Result{}, merr
		} else if missing != "" {
			r.holdAltinityCleanup(ctx, backup, archive, missing)
			return ctrl.Result{RequeueAfter: altinityCredentialsPropagation}, nil
		} else if unprojected {
			if refreshErr != nil {
				r.holdAltinityCleanup(ctx, backup, archive, fmt.Sprintf("Secret %s does not carry the backup S3 endpoint CA of Secret %s yet, and projecting it failed: %v",
					r.CredentialsConfig.TargetSecretName, r.CredentialsConfig.EndpointCASecretName, refreshErr))
				return ctrl.Result{RequeueAfter: altinityCredentialsPropagation}, nil
			}
			logger.Debug("holding the Altinity archive delete until the platform CA is projected", "backup", backup.Name)
			return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
		}
		// A sidecar that has not taken up the projected credentials yet still
		// serves the bucket before them and answers "not found" there.
		wait, werr := credentialsPropagationWait(ctx, r.Client, r.CredentialsConfig.TargetSecretName, backup.Namespace, jobKey.Name)
		if werr != nil {
			return ctrl.Result{}, werr
		}
		if wait > 0 {
			logger.Debug("holding the Altinity archive delete until the projected credentials reach the sidecar", "backup", backup.Name, "wait", wait)
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		// Rendered as for the strategy's own Pods, so the settings taken from
		// it reach the cleanup Pod resolved.
		rendered, rerr := renderAltinityTemplate(strategy.Spec.Template, app.Object, release, backup.Namespace,
			altinityModeCleanup, archive, backupParameters(backup), backup)
		if rerr != nil {
			return r.releaseAltinityCleanup(ctx, backup, archive, fmt.Sprintf("cannot render the strategy template: %v", rerr)), nil
		}
		desired := buildAltinityCleanupJob(jobKey.Namespace, jobKey.Name, rendered.Spec.Containers[0],
			rendered.Spec,
			fmt.Sprintf("chi-clickhouse-%s-clickhouse-0-0.%s.svc", release, backup.Namespace), authSecret, archive)
		if cerr := r.Create(ctx, desired); cerr != nil && !apierrors.IsAlreadyExists(cerr) {
			if altinityQuotaRefusal(cerr) {
				if r.Recorder != nil {
					r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactCleanupFailed",
						"cleanup Job %s for archive %s was refused by a ResourceQuota (%v); retrying", jobKey.Name, archive, cerr)
				}
				return ctrl.Result{}, cerr
			}
			if apierrors.IsForbidden(cerr) || apierrors.IsInvalid(cerr) {
				return r.releaseAltinityCleanup(ctx, backup, archive, fmt.Sprintf("cannot create cleanup Job: %v", cerr)), nil
			}
			return ctrl.Result{}, cerr
		}
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	case err != nil:
		return ctrl.Result{}, err
	}

	if !isAltinityCleanupJob(job) {
		return r.releaseAltinityCleanup(ctx, backup, archive,
			fmt.Sprintf("Job %s, which this controller did not create, holds the cleanup Job name", job.Name)), nil
	}
	if !job.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
	if altinityCleanupJobArchive(job) != archive {
		// Left by an earlier Backup of the same name that was released while
		// its Job ran; its outcome is about another archive.
		if derr := r.deleteAltinityCleanupJob(ctx, job); derr != nil {
			return ctrl.Result{}, derr
		}
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
	switch jobConditionState(job) {
	case batchv1.JobComplete:
		_, onSystemBucket, found, aerr := r.altinityAppOnSystemBucket(ctx, backup)
		if aerr != nil {
			return ctrl.Result{}, aerr
		}
		recorded, current, bucketChanged, berr := r.altinityBucketChange(ctx, backup)
		if berr != nil {
			return ctrl.Result{}, berr
		}
		if derr := r.deleteAltinityCleanupJob(ctx, job); derr != nil {
			return ctrl.Result{}, derr
		}
		if found && !onSystemBucket {
			return r.releaseAltinityCleanup(ctx, backup, archive,
				"the ClickHouse application moved to its own bucket while the delete ran, so the archive may remain"), nil
		}
		if bucketChanged {
			return r.releaseAltinityCleanup(ctx, backup, archive,
				fmt.Sprintf("the system bucket changed from %s to %s while the delete ran, so the archive may remain", recorded, altinityBucketName(current))), nil
		}
		logger.Debug("Altinity archive deleted", "backup", backup.Name, "archive", archive)
		return ctrl.Result{}, nil
	case batchv1.JobFailed:
		// Recording a failure updates the Backup, which starts the next
		// reconcile while the Job cache may still hold the Job just deleted;
		// a failure already counted is not counted or reported again.
		if job.UID != "" && backup.Annotations[altinityCleanupFailedJobAnnotation] == string(job.UID) {
			if derr := r.deleteAltinityCleanupJob(ctx, job); derr != nil {
				return ctrl.Result{}, derr
			}
			wait := altinityCleanupRetryWait(ctx, backup, time.Now())
			if wait <= 0 {
				wait = altinityPollInterval
			}
			return ctrl.Result{RequeueAfter: wait}, nil
		}
		failures := altinityCleanupFailures(ctx, backup) + 1
		delay := altinityCleanupRetryDelay(failures)
		logger.Debug("Altinity cleanup Job failed; retrying", "backup", backup.Name, "job", job.Name, "failures", failures, "delay", delay)
		// The Job and its Pod log go with the delete below, so the Event
		// keeps the only account of why the attempt failed.
		if c := jobFailedCondition(job); r.Recorder != nil && c != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactCleanupFailed",
				"cleanup Job %s did not delete archive %s (%s: %s); retrying in %s", job.Name, archive, c.Reason, c.Message, delay)
		}
		// Recorded before the Job goes: should the delete below fail, the next
		// reconcile finds this Job counted and keeps waiting, rather than
		// starting the next Job at once.
		base := backup.DeepCopy()
		if backup.Annotations == nil {
			backup.Annotations = map[string]string{}
		}
		backup.Annotations[altinityCleanupFailuresAnnotation] = strconv.Itoa(failures)
		backup.Annotations[altinityCleanupRetryAfterAnnotation] = time.Now().Add(delay).UTC().Format(time.RFC3339)
		backup.Annotations[altinityCleanupFailedJobAnnotation] = string(job.UID)
		if perr := r.Patch(ctx, backup, client.MergeFrom(base)); perr != nil {
			return ctrl.Result{}, perr
		}
		if derr := r.deleteAltinityCleanupJob(ctx, job); derr != nil {
			return ctrl.Result{}, derr
		}
		return ctrl.Result{RequeueAfter: delay}, nil
	default:
		return ctrl.Result{RequeueAfter: altinityPollInterval}, nil
	}
}

// altinityAppOnSystemBucket reads the flag live rather than from the Backup:
// the delete goes through the sidecar the application runs now, and that
// sidecar answers for the bucket it was started on. The application is
// returned too, for rendering the strategy template against it.
func (r *BackupReconciler) altinityAppOnSystemBucket(ctx context.Context, backup *backupsv1alpha1.Backup) (app *unstructured.Unstructured, onSystemBucket, found bool, err error) {
	group := backupsv1alpha1.DefaultApplicationAPIGroup
	if ref := backup.Spec.ApplicationRef; ref.APIGroup != nil && *ref.APIGroup != "" {
		group = *ref.APIGroup
	}
	mapping, err := r.RESTMapper().RESTMapping(schema.GroupKind{Group: group, Kind: backup.Spec.ApplicationRef.Kind})
	if err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	app = &unstructured.Unstructured{}
	app.SetGroupVersionKind(mapping.GroupVersionKind)
	if err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: backup.Spec.ApplicationRef.Name}, app); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, false, nil
		}
		return nil, false, false, err
	}
	v, _, err := unstructured.NestedBool(app.Object, "spec", "backup", "useSystemBucket")
	if err != nil {
		return app, false, true, fmt.Errorf("read spec.backup.useSystemBucket: %w", err)
	}
	return app, v, true, nil
}

// altinityQuotaRefusal tells the Forbidden a namespace ResourceQuota returns
// while it is used up or its usage is not yet known, by the messages of the
// ResourceQuota admission plugin in k8s.io/apiserver. It clears once other
// Jobs go or the quota controller has computed the usage, so the create is
// retried instead of the Backup being released.
func altinityQuotaRefusal(err error) bool {
	if !apierrors.IsForbidden(err) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "exceeded quota:") || strings.Contains(msg, "status unknown for quota:")
}

// altinitySystemBucket reads the bucket the projected credentials name in the
// namespace, the one the sidecar of a system-bucket application reads. It is
// empty when no credentials are projected there or they name no bucket.
func altinitySystemBucket(ctx context.Context, c client.Client, cfg BackupCredentialsConfig, namespace string) (string, error) {
	if !cfg.IsEnabled() {
		return "", nil
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cfg.TargetSecretName}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", err
	}
	return string(secret.Data["bucketName"]), nil
}

// altinityBucketChange compares the bucket a Backup records with the one the
// projected credentials name now. A Backup that records none, taken before
// buckets were recorded, reports no change.
func (r *BackupReconciler) altinityBucketChange(ctx context.Context, backup *backupsv1alpha1.Backup) (recorded, current string, changed bool, err error) {
	recorded = backup.Spec.DriverMetadata[altinityBucketKey]
	if recorded == "" {
		return "", "", false, nil
	}
	current, err = altinitySystemBucket(ctx, r.Client, r.CredentialsConfig, backup.Namespace)
	if err != nil {
		return "", "", false, err
	}
	return recorded, current, current != recorded, nil
}

func altinityBucketName(bucket string) string {
	if bucket == "" {
		return "unknown, as the projected credentials name none"
	}
	return bucket
}

// altinityCleanupFailures reads how many cleanup Jobs of the Backup have
// failed. An unreadable count is logged and read as none, so the wait starts
// over rather than the cleanup stopping.
func altinityCleanupFailures(ctx context.Context, backup *backupsv1alpha1.Backup) int {
	v, ok := backup.Annotations[altinityCleanupFailuresAnnotation]
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		getLogger(ctx).Info("ignoring an unreadable cleanup failure count", "backup", backup.Name, "value", v)
		return 0
	}
	return n
}

// altinityCleanupRetryDelay is the wait after the given number of failed
// cleanup Jobs: altinityCleanupRetryBase, doubled with each further failure,
// at most altinityCleanupRetryMax.
func altinityCleanupRetryDelay(failures int) time.Duration {
	d := altinityCleanupRetryBase
	for i := 1; i < failures && d < altinityCleanupRetryMax; i++ {
		d *= 2
	}
	return min(d, altinityCleanupRetryMax)
}

// altinityCleanupRetryWait is how long the next cleanup Job still has to wait
// after the last failure. An unreadable time is logged and waits for nothing,
// so the cleanup goes on.
func altinityCleanupRetryWait(ctx context.Context, backup *backupsv1alpha1.Backup, now time.Time) time.Duration {
	v, ok := backup.Annotations[altinityCleanupRetryAfterAnnotation]
	if !ok {
		return 0
	}
	at, err := time.Parse(time.RFC3339, v)
	if err != nil {
		getLogger(ctx).Info("ignoring an unreadable cleanup retry time", "backup", backup.Name, "value", v)
		return 0
	}
	if at.After(now.Add(altinityCleanupRetryMax)) {
		getLogger(ctx).Info("ignoring a cleanup retry time further ahead than any failure sets", "backup", backup.Name, "value", v)
		return 0
	}
	return at.Sub(now)
}

// holdAltinityCleanup reports on the Backup why the delete of its archive
// waits: the Backup stays in deletion meanwhile, with nothing else to say why.
func (r *BackupReconciler) holdAltinityCleanup(ctx context.Context, backup *backupsv1alpha1.Backup, archive, reason string) {
	getLogger(ctx).Info("holding the Altinity archive delete", "backup", backup.Name, "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactCleanupHeld", "deleting archive %s waits: %s", archive, reason)
	}
}

// isAltinityCleanupJob tells a cleanup Job this controller created from
// another Job of the same name, such as the ClickHouse chart's own
// <release>-cleanup hook.
func isAltinityCleanupJob(job *batchv1.Job) bool {
	return job.Labels[altinityLabelMode] == altinityModeCleanup
}

func altinityCleanupJobArchive(job *batchv1.Job) string {
	for _, c := range job.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == "ARCHIVE_NAME" {
				return e.Value
			}
		}
	}
	return ""
}

func (r *BackupReconciler) deleteAltinityCleanupJob(ctx context.Context, job *batchv1.Job) error {
	policy := metav1.DeletePropagationBackground
	return client.IgnoreNotFound(r.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &policy}))
}

// releaseAltinityCleanup gives up deleting the archive and lets the Backup be
// removed, with a Warning Event naming the archive left in the bucket.
func (r *BackupReconciler) releaseAltinityCleanup(ctx context.Context, backup *backupsv1alpha1.Backup, archive, reason string) ctrl.Result {
	getLogger(ctx).Info("releasing Backup without deleting its archive", "backup", backup.Name, "archive", archive, "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactNotDeleted", "left archive %s in the bucket: %s", archive, reason)
	}
	return ctrl.Result{}
}

// buildAltinityCleanupJob is ownerless because cleanupAltinityBackup manages
// its lifecycle and it must outlive the Backup being deleted;
// activeDeadlineSeconds and the TTL are backstops if the controller stops
// mid-wait. It runs the strategy container's image with that image's pull
// settings, since only those are known to fetch it, and is placed as the
// strategy's own Pods are. The strategy's service account is left out: the
// cleanup Pod only calls the sidecar's HTTP API.
func buildAltinityCleanupJob(namespace, name string, strategyContainer corev1.Container, strategyPod corev1.PodSpec, apiHost, authSecret, archive string) *batchv1.Job {
	labels := map[string]string{altinityLabelMode: altinityModeCleanup}
	backoffLimit := int32(1)
	activeDeadline := int64(600)
	ttl := int32(300)
	authEnv := func(envName, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: envName, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: authSecret},
			Key:                  key,
		}}}
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &backoffLimit,
			ActiveDeadlineSeconds:   &activeDeadline,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:     corev1.RestartPolicyNever,
					ImagePullSecrets:  strategyPod.ImagePullSecrets,
					NodeSelector:      strategyPod.NodeSelector,
					Tolerations:       strategyPod.Tolerations,
					Affinity:          strategyPod.Affinity,
					PriorityClassName: strategyPod.PriorityClassName,
					Containers: []corev1.Container{{
						Name:            "ch-backup-cleanup",
						Image:           strategyContainer.Image,
						ImagePullPolicy: strategyContainer.ImagePullPolicy,
						Command:         []string{"/bin/sh", "-c", altinityCleanupScript},
						Env: []corev1.EnvVar{
							{Name: "API_HOST", Value: apiHost},
							{Name: "ARCHIVE_NAME", Value: archive},
							authEnv("API_USERNAME", "username"),
							authEnv("API_PASSWORD", "password"),
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("32Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("200m"),
								corev1.ResourceMemory: resource.MustParse("128Mi"),
							},
						},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: new(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
					}},
				},
			},
		},
	}
}
