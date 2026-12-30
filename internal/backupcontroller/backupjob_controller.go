package backupcontroller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
)

// BackupJobReconciler reconciles BackupJob with a strategy from the
// strategy.backups.cozystack.io API group.
type BackupJobReconciler struct {
	client.Client
	dynamic.Interface
	meta.RESTMapper
	Scheme            *runtime.Scheme
	Recorder          record.EventRecorder
	CredentialsConfig BackupCredentialsConfig
	// APIReader is the manager's uncached reader, through which Reconcile
	// re-reads the BackupJob before dispatching to a driver. Wired in
	// SetupWithManager.
	APIReader client.Reader

	// SnapshotsPerApplication is the most in-storage snapshots kept of one
	// application; a BackupJob that would take another one fails. Zero sets no
	// limit.
	SnapshotsPerApplication int

	// newS3ObjectLister overrides the S3 client used to measure artifact
	// sizes; nil means a real minio client. Set by unit tests.
	newS3ObjectLister func(conn s3Connection) (s3ObjectLister, error)

	// now is a test seam for the clock that paces Velero deletion retries.
	now func() time.Time
}

func (r *BackupJobReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("reconciling BackupJob", "namespace", req.Namespace, "name", req.Name)

	j := &backupsv1alpha1.BackupJob{}
	err := r.Get(ctx, types.NamespacedName{Namespace: req.Namespace, Name: req.Name}, j)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("BackupJob not found, skipping")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get BackupJob")
		return ctrl.Result{}, err
	}

	// A terminal BackupJob never reaches credentials projection or strategy
	// dispatch: a finished run must not keep projecting Secrets or
	// re-running dispatch on every requeue, which would otherwise
	// materialise cozy-backups-creds in tenant namespaces long after the
	// BackupJob is done and pin needless work on the apiserver. A Failed
	// one only has what its run left behind deleted.
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		logger.V(1).Info("BackupJob already terminal, cleaning up what its run left behind", "phase", j.Status.Phase)
		return r.sweepFailedJob(ctx, j)
	}
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded {
		logger.V(1).Info("BackupJob already terminal, skipping", "phase", j.Status.Phase)
		return ctrl.Result{}, nil
	}

	// The cache can trail this reconciler's own writes. A pass that stamps
	// StartedAt and then fails the job has already requeued it through the
	// first write, so the next pass can start before the informer has seen
	// Failed, retry the step that failed, and create a driver object for a
	// job that is over and that nothing will track. Re-read the job past the
	// cache; the check above only spares finished jobs the extra request.
	if err := r.apiReader().Get(ctx, req.NamespacedName, j); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to re-read BackupJob")
		return ctrl.Result{}, err
	}
	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded || j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		logger.V(1).Info("BackupJob terminal on the apiserver ahead of the cache, skipping", "phase", j.Status.Phase)
		return ctrl.Result{}, nil
	}

	// Normalize ApplicationRef (default apiGroup if not specified)
	normalizedAppRef := NormalizeApplicationRef(j.Spec.ApplicationRef)

	// Resolve BackupClass first so we know whether this BackupJob even
	// targets a strategy this controller owns. Projecting credentials
	// before this point would (a) leak cozy-backups-creds into namespaces
	// that use third-party strategies and (b) terminally fail BackupJobs
	// with an unrelated pre-existing cozy-backups-creds (ownership guard
	// kicks in even though no platform strategy is involved).
	resolved, err := ResolveBackupClass(ctx, r.Client, j.Spec.BackupClassName, normalizedAppRef)
	if err != nil {
		// ErrNoMatchingStrategy is a documented configuration error
		// (e.g. tenant fires FoundationDB BackupJob against cozy-default,
		// which intentionally does not bind FDB). Mark Failed terminally
		// so the tenant sees the misbinding instead of an infinite
		// requeue loop with no status signal.
		if errors.Is(err, ErrNoMatchingStrategy) {
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf("BackupClass %q does not bind a strategy for Kind %q; see https://cozystack.io/docs/v1/operations/services/backup-classes/", j.Spec.BackupClassName, normalizedAppRef.Kind))
		}
		// BackupClass not found yet is transient on a fresh install:
		// during the bootstrap window the cozy-default BackupClass is
		// gated on a populated BucketClaim status. Surface a clear
		// Ready=False condition + requeue rather than spamming Error
		// logs on every backoff cycle, mirroring the projection
		// transient-vs-terminal split below.
		if apierrors.IsNotFound(err) {
			return r.waitBeforeStrategy(ctx, j, reasonBackupClassNotFound,
				fmt.Sprintf("BackupClass %q not found; the platform may still be bootstrapping", j.Spec.BackupClassName),
				fmt.Sprintf("BackupClass %q was not found within %s; check backupClassName or the platform backup-storage bootstrap", j.Spec.BackupClassName, StrategyNotReadyDeadline))
		}
		logger.Error(err, "failed to resolve BackupClass", "backupClassName", j.Spec.BackupClassName)
		return ctrl.Result{}, err
	}
	if err := r.endWaitBeforeStrategy(ctx, j, reasonBackupClassNotFound); err != nil {
		return ctrl.Result{}, err
	}

	strategyRef := resolved.StrategyRef

	// Without an apiGroup the reference means the core API group, which no
	// strategy controller serves, so nobody else will report on the job.
	if strategyRef.APIGroup == nil || *strategyRef.APIGroup == "" {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
			"BackupClass %q binds strategyRef %s/%s without an apiGroup; set strategyRef.apiGroup, %q for the platform strategies",
			j.Spec.BackupClassName, strategyRef.Kind, strategyRef.Name, strategyv1alpha1.GroupVersion.Group))
	}

	if *strategyRef.APIGroup != strategyv1alpha1.GroupVersion.Group {
		logger.V(1).Info("BackupJob resolved StrategyRef.APIGroup doesn't match, skipping",
			"backupjob", j.Name,
			"expected", strategyv1alpha1.GroupVersion.Group,
			"got", *strategyRef.APIGroup)
		return ctrl.Result{}, nil
	}

	// Reject unsupported Kinds inside the platform APIGroup BEFORE
	// credentials projection. Without this guard a BackupClass that
	// resolves to e.g. strategy.backups.cozystack.io/MadeUpKind would
	// leak cozy-backups-creds into the tenant namespace and then
	// silently no-op in the dispatch switch below — leaving the
	// BackupJob in a phaseless state forever.
	supported := slices.Contains(supportedBackupStrategyKinds(), strategyRef.Kind)
	if !supported {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("strategy Kind %q is not supported by this controller (supported: %s)", strategyRef.Kind, strings.Join(supportedBackupStrategyKinds(), ", ")))
	}

	// Hold a run that has not started while a restore writes into its
	// application. Only before StartedAt: every driver stamps it on its
	// first pass, and a run already moving data is not interrupted here.
	if j.Status.StartedAt == nil {
		restore, err := activeRestoreTargeting(ctx, r.Client, j.Namespace, normalizedAppRef)
		if err != nil {
			logger.Error(err, "failed to check for a restore in progress")
			return ctrl.Result{}, err
		}
		if restore != "" {
			return r.holdForRestore(ctx, j, restore)
		}
		if err := r.releaseRestoreHold(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Now project the platform-managed S3 credentials into the tenant
	// namespace so default Strategy CRs can reference a deterministic
	// Secret name. The projection is idempotent and silently skipped on
	// clusters where it is not configured (legacy chart-managed flow).
	//
	// Failure handling: SourceSecretMissing / APIError are transient — the
	// Bucket controller may not have produced the source Secret yet on a
	// fresh install. Mark Ready=False and requeue rather than terminally
	// failing the BackupJob (which would force tenants to recreate it and
	// would silently fail Plan-driven runs). TargetSecretNotOwned and
	// SourceSecretMalformed are operator-visible misconfigurations that
	// will not self-heal — fail terminally so the tenant gets a clear
	// message.
	//
	// A transient failure does not hold a run that has started: its Secret
	// was projected before the driver first ran, and only the driver can
	// finish or bound the work it has created.
	if strategyUsesBucket(strategyRef.Kind) {
		if err := ProjectBackupCredentials(ctx, r.Client, r.CredentialsConfig, j.Namespace); err != nil {
			if j.Status.StartedAt == nil || !IsTransient(err) {
				return r.handleProjectionError(ctx, j, err)
			}
			credentialsProjectionFailures.WithLabelValues(j.Namespace, classifyReason(err)).Inc()
			logger.Info("backup credentials projection transient failure, continuing the started run", "message", err.Error())
		}
	}
	if err := r.endWaitBeforeStrategy(ctx, j, reasonCredentialsProjectionPending); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("processing BackupJob", "backupjob", j.Name, "strategyKind", strategyRef.Kind, "backupClassName", j.Spec.BackupClassName)
	switch strategyRef.Kind {
	case strategyv1alpha1.JobStrategyKind:
		return r.reconcileJob(ctx, j, resolved)
	case strategyv1alpha1.VeleroStrategyKind:
		return r.reconcileVelero(ctx, j, resolved)
	case strategyv1alpha1.CNPGStrategyKind:
		return r.reconcileCNPG(ctx, j, resolved)
	case strategyv1alpha1.AltinityStrategyKind:
		return r.reconcileAltinity(ctx, j, resolved)
	case strategyv1alpha1.MariaDBStrategyKind:
		return r.reconcileMariaDB(ctx, j, resolved)
	case strategyv1alpha1.MongoDBStrategyKind:
		return r.reconcileMongoDB(ctx, j, resolved)
	case strategyv1alpha1.FoundationDBStrategyKind:
		return r.reconcileFoundationDB(ctx, j, resolved)
	case strategyv1alpha1.EtcdStrategyKind:
		return r.reconcileEtcd(ctx, j, resolved)
	case strategyv1alpha1.RabbitmqStrategyKind:
		return r.reconcileRabbitmq(ctx, j, resolved)
	case strategyv1alpha1.RedisStrategyKind:
		return r.reconcileRedis(ctx, j, resolved)
	case strategyv1alpha1.KafkaStrategyKind:
		return r.reconcileKafka(ctx, j, resolved)
	case strategyv1alpha1.KubernetesStrategyKind:
		return r.reconcileKubernetes(ctx, j, resolved)
	case strategyv1alpha1.SnapshotStrategyKind:
		return r.reconcileSnapshot(ctx, j, resolved)
	default:
		logger.V(1).Info("BackupJob resolved StrategyRef.Kind not supported, skipping",
			"backupjob", j.Name,
			"kind", strategyRef.Kind,
			"supported", supportedBackupStrategyKinds())
		return ctrl.Result{}, nil
	}
}

// supportedBackupStrategyKinds returns every strategy.Kind the dispatch
// switch above handles. Centralised so the unsupported-strategy diagnostic
// can't drift out of sync with the real dispatch table - the unit test
// TestSupportedBackupStrategyKindsMatchesDispatch locks in this invariant.
func supportedBackupStrategyKinds() []string {
	return []string{
		strategyv1alpha1.JobStrategyKind,
		strategyv1alpha1.VeleroStrategyKind,
		strategyv1alpha1.CNPGStrategyKind,
		strategyv1alpha1.AltinityStrategyKind,
		strategyv1alpha1.MariaDBStrategyKind,
		strategyv1alpha1.MongoDBStrategyKind,
		strategyv1alpha1.FoundationDBStrategyKind,
		strategyv1alpha1.EtcdStrategyKind,
		strategyv1alpha1.RabbitmqStrategyKind,
		strategyv1alpha1.RedisStrategyKind,
		strategyv1alpha1.KafkaStrategyKind,
		strategyv1alpha1.KubernetesStrategyKind,
		strategyv1alpha1.SnapshotStrategyKind,
	}
}

// strategyUsesBucket reports whether a strategy reads or writes S3 at all. A
// Snapshot stays in the storage it was taken from, so a missing or malformed
// bucket Secret must not stop it, and its namespace gets no credentials.
func strategyUsesBucket(kind string) bool {
	return kind != strategyv1alpha1.SnapshotStrategyKind
}

// sweepFailedJob removes what the run of a Failed job left behind. The class
// may have changed or gone since the job failed, so it does not say which
// driver ran; both cleanups are offered the job, and each removes only what
// carries this job's identity.
func (r *BackupJobReconciler) sweepFailedJob(ctx context.Context, j *backupsv1alpha1.BackupJob) (ctrl.Result, error) {
	snapshotErr := r.deleteFailedJobSnapshot(ctx, j)
	result, err := r.deleteFailedJobVeleroBackups(ctx, j)
	if err := errors.Join(snapshotErr, err); err != nil {
		return ctrl.Result{}, err
	}
	return result, nil
}

// SetupWithManager registers our controller with the Manager and sets up watches.
func (r *BackupJobReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// index BackupJob by backupClassName for efficient lookups when BackupClass changes
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &backupsv1alpha1.BackupJob{}, "spec.backupClassName", func(obj client.Object) []string {
		job := obj.(*backupsv1alpha1.BackupJob)
		if job.Spec.BackupClassName == "" {
			return []string{}
		}
		return []string{job.Spec.BackupClassName}
	}); err != nil {
		return err
	}

	r.APIReader = mgr.GetAPIReader()
	cfg := mgr.GetConfig()
	var err error
	if r.Interface, err = dynamic.NewForConfig(cfg); err != nil {
		return err
	}
	var h *http.Client
	if h, err = rest.HTTPClientFor(cfg); err != nil {
		return err
	}
	if r.RESTMapper, err = apiutil.NewDynamicRESTMapper(cfg, h); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&backupsv1alpha1.BackupJob{}).
		Complete(r)
}

// apiReader returns the uncached reader. Reconcilers built by hand in unit
// tests have none and fall back to their fake Client, which has no cache to
// bypass.
func (r *BackupJobReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// handleProjectionError classifies a credentials-projection error as
// transient (requeue) or terminal (mark Failed). Transient errors record
// a Ready=False condition without setting Phase=Failed so the BackupJob
// resumes once the underlying issue (source Secret propagation, apiserver
// hiccup) clears, unless it lasts past StrategyNotReadyDeadline.
func (r *BackupJobReconciler) handleProjectionError(ctx context.Context, j *backupsv1alpha1.BackupJob, err error) (ctrl.Result, error) {
	logger := getLogger(ctx)
	// Tenant-side projection failures must be visible in the same
	// Prometheus counter as system-side failures so the
	// "rate(failures_total) > 0 or absent_over_time(successes_total[10m])"
	// alert in https://cozystack.io/docs/v1/operations/services/backup-classes/ catches them. The system
	// projector reports against system namespaces (cozy-velero etc.);
	// here we attribute against the BackupJob's tenant namespace.
	credentialsProjectionFailures.WithLabelValues(j.Namespace, classifyReason(err)).Inc()
	if IsTransient(err) {
		logger.Info("backup credentials projection transient failure", "message", err.Error())
		return r.waitBeforeStrategy(ctx, j, reasonCredentialsProjectionPending, err.Error(),
			fmt.Sprintf("failed to project backup credentials within %s: %v", StrategyNotReadyDeadline, err))
	}
	return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to project backup credentials: %v", err))
}

// Ready reasons of the waits waitBeforeStrategy bounds.
const (
	reasonBackupClassNotFound          = "BackupClassNotFound"
	reasonCredentialsProjectionPending = "CredentialsProjectionPending"
)

// waitBeforeStrategy requeues a BackupJob that cannot reach its strategy yet,
// and fails it with failure once the same wait has lasted
// StrategyNotReadyDeadline. The wait counts from its own Ready condition:
// StartedAt is stamped only by the drivers, and the job's age includes any
// time it was held for a restore.
func (r *BackupJobReconciler) waitBeforeStrategy(ctx context.Context, j *backupsv1alpha1.BackupJob, reason, message, failure string) (ctrl.Result, error) {
	if ready := meta.FindStatusCondition(j.Status.Conditions, "Ready"); ready != nil {
		if ready.Reason != reason {
			// SetStatusCondition keeps LastTransitionTime across a change of
			// reason, which would count another wait into this one.
			meta.RemoveStatusCondition(&j.Status.Conditions, "Ready")
		} else if time.Since(ready.LastTransitionTime.Time) > StrategyNotReadyDeadline {
			return r.failWithoutDriver(ctx, j, failure)
		}
	}
	if meta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	}) {
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, fmt.Errorf("record %s on BackupJob %s: %w", reason, j.Name, err)
		}
	}
	return ctrl.Result{RequeueAfter: CredentialsProjectionRequeue}, nil
}

// failWithoutDriver fails a BackupJob whose driver cannot be reached. A started
// run may have left an unfinished cnpg.io/Backup, which CloudNativePG runs
// ahead of every later backup of the Cluster, so that one is deleted. What
// other drivers create holds nothing back.
func (r *BackupJobReconciler) failWithoutDriver(ctx context.Context, j *backupsv1alpha1.BackupJob, failure string) (ctrl.Result, error) {
	if j.Status.StartedAt == nil {
		return r.markBackupJobFailed(ctx, j, failure)
	}
	b, err := r.findCNPGBackupForJob(ctx, j)
	if err != nil && !meta.IsNoMatchError(err) {
		return ctrl.Result{}, fmt.Errorf("find the cnpg.io/Backup of BackupJob %s/%s: %w", j.Namespace, j.Name, err)
	}
	if b == nil || b.Status.Phase == cnpgBackupPhaseComplete || b.Status.Phase == cnpgBackupPhaseFailed {
		return r.markBackupJobFailed(ctx, j, failure)
	}
	return r.abandonCNPGBackup(ctx, j, b, fmt.Sprintf("%s; deleted cnpg.io/Backup %s/%s so it does not hold the next backup of the Cluster",
		failure, b.Namespace, b.Name))
}

// endWaitBeforeStrategy removes the condition waitBeforeStrategy left under
// reason. Some drivers write Ready only when the run ends, so a condition left
// in place would lend its start to a later wait of the same kind and fail a
// running job on the first pass of it.
func (r *BackupJobReconciler) endWaitBeforeStrategy(ctx context.Context, j *backupsv1alpha1.BackupJob, reason string) error {
	ready := meta.FindStatusCondition(j.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != reason {
		return nil
	}
	meta.RemoveStatusCondition(&j.Status.Conditions, "Ready")
	if err := r.Status().Update(ctx, j); err != nil {
		return fmt.Errorf("clear %s on BackupJob %s: %w", reason, j.Name, err)
	}
	return nil
}

// markBackupJobFailed records a terminal Failed phase on the BackupJob.
func (r *BackupJobReconciler) markBackupJobFailed(ctx context.Context, backupJob *backupsv1alpha1.BackupJob, message string) (ctrl.Result, error) {
	logger := getLogger(ctx)
	now := metav1.Now()
	backupJob.Status.CompletedAt = &now
	backupJob.Status.Phase = backupsv1alpha1.BackupJobPhaseFailed
	backupJob.Status.Message = message

	// SetStatusCondition keeps Conditions matching the +listType=map +listMapKey=type
	// CRD contract: a previously-set Ready condition (e.g. from a transient
	// retry path that flipped through ConditionFalse with a different
	// Reason) is updated in-place rather than appended, and LastTransitionTime
	// is preserved unless Status changes.
	meta.SetStatusCondition(&backupJob.Status.Conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  "BackupFailed",
		Message: message,
	})

	if err := r.Status().Update(ctx, backupJob); err != nil {
		logger.Error(err, "failed to update BackupJob status to Failed")
		return ctrl.Result{}, err
	}
	logger.Debug("BackupJob failed", "message", message)
	return ctrl.Result{}, nil
}

// StrategyNotReadyDeadline bounds how long a BackupJob/RestoreJob may sit in
// the transient StrategyNotReady state before it is failed terminally. It must
// be comfortably longer than a Flux HelmRelease reconcile cycle (default 10m)
// so a legitimate bootstrap self-heal — backupstrategy-controller ships the
// cozy-default BackupClass before its Strategy CRs, which are gated on the
// BucketClaim status — is never killed mid-flight. 30m gives ~3 Flux cycles,
// matching mariadbDefaultBackupDeadline.
const StrategyNotReadyDeadline = 30 * time.Minute

// strategyNotReadyDeadlineExceeded reports whether a job that has been waiting
// on a missing Strategy CR has exhausted the bootstrap-window grace period.
// Returns false when StartedAt is nil so the first reconcile (which sets it)
// never trips the gate.
func strategyNotReadyDeadlineExceeded(startedAt *metav1.Time) bool {
	if startedAt == nil {
		return false
	}
	return time.Since(startedAt.Time) > StrategyNotReadyDeadline
}

// requeueStrategyNotReady surfaces a transient Ready=False/StrategyNotReady
// condition on the BackupJob and requeues. Drivers call this when the
// strategyRef.name referenced by a (resolved) BackupClass points at a
// Strategy CR that does not exist yet — which happens during the
// platform bootstrap window where backupstrategy-controller's chart
// has rendered cozy-default BackupClass (always present) but its
// strategy templates are still gated on the BucketClaim status
// reconciling. Flux re-renders the chart once the BucketClaim status
// populates, the Strategy CR appears, and the next reconcile picks it
// up. Terminal failure here would force tenants to recreate BackupJobs
// every time they raced the bootstrap.
//
// The wait is bounded by StrategyNotReadyDeadline: a strategyRef.name that
// never resolves (e.g. a typo in a custom BackupClass) would otherwise requeue
// forever with no operator-visible "this will never succeed" signal. Mirrors
// the MariaDB CR-existence deadline. Every driver sets StartedAt before this is
// called, so the clock has already started.
func (r *BackupJobReconciler) requeueStrategyNotReady(ctx context.Context, j *backupsv1alpha1.BackupJob, strategyName string) (ctrl.Result, error) {
	logger := getLogger(ctx)
	if strategyNotReadyDeadlineExceeded(j.Status.StartedAt) {
		return r.markBackupJobFailed(ctx, j, strategyNotProvisionedMessage(j, strategyName))
	}
	meta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  "StrategyNotReady",
		Message: fmt.Sprintf("Strategy %q referenced by BackupClass %q is not yet provisioned; the platform may still be initialising backup storage", strategyName, j.Spec.BackupClassName),
	})
	if updateErr := r.Status().Update(ctx, j); updateErr != nil {
		logger.Error(updateErr, "failed to update BackupJob status to StrategyNotReady")
	}
	return ctrl.Result{RequeueAfter: CredentialsProjectionRequeue}, nil
}

func strategyNotProvisionedMessage(j *backupsv1alpha1.BackupJob, strategyName string) string {
	return fmt.Sprintf(
		"Strategy %q referenced by BackupClass %q was not provisioned within %s; check the strategyRef name or the platform backup-storage bootstrap",
		strategyName, j.Spec.BackupClassName, StrategyNotReadyDeadline)
}
