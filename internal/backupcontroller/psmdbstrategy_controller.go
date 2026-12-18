// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/dynamic"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/mongodbapp"
	"github.com/cozystack/cozystack/internal/backupcontroller/psmdbtypes"
	"github.com/cozystack/cozystack/internal/template"
)

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

const (
	// mongodbAppKind / mongodbAppPrefix map a cozystack MongoDB application
	// instance to its operator-side psmdb.percona.com/PerconaServerMongoDB CR.
	// The mongodb-rd ApplicationDefinition renders the HelmRelease with
	// releaseName = "mongodb-" + appName (release.prefix in
	// packages/system/mongodb-rd/cozyrds/mongodb.yaml), and the chart's
	// templates/mongodb.yaml sets the PerconaServerMongoDB metadata.name to
	// .Release.Name — so the driver looks up by the prefixed name. Mirrors the
	// MariaDB driver's mariadbAppPrefix.
	mongodbAppKind   = "MongoDB"
	mongodbAppPrefix = "mongodb-"

	// psmdbDefaultStorageName is the storage the mongodb chart declares in the
	// PerconaServerMongoDB CR's spec.backup.storages when backup.enabled=true
	// (see packages/apps/mongodb/templates/mongodb.yaml). The strategy names a
	// storage; when it leaves StorageName empty the driver falls back to this.
	psmdbDefaultStorageName = "s3-storage"

	// psmdbDefaultCredentialsSecret is the Secret the useSystemBucket flow
	// authenticates against: the BackupJob reconciler projects it into the
	// namespace before dispatch. Both the storage injection and the snapshot
	// fallback default to it when the strategy names none.
	psmdbDefaultCredentialsSecret = "cozy-backups-creds"

	// psmdbFieldManager is the server-side-apply field owner for the driver's
	// storage injection on the useSystemBucket flow. A dedicated manager (with
	// ForceOwnership) keeps the injected spec.backup.storages entry from being
	// reverted by the app's Helm/Flux field manager on re-render.
	psmdbFieldManager = "cozystack-psmdb-backup-driver"

	// psmdbEndpointCAKey is the key of the strategy's endpointCASecretName
	// Secret the injected storage's caBundle selects, the same key every other
	// engine reads the platform's endpoint CA from.
	psmdbEndpointCAKey = "ca.crt"

	// Driver-metadata keys persisted on Cozystack Backup artifacts. The
	// restore path reads Destination (+ the storage snapshot) to drive the operator
	// Restore CR's backupSource, so a restore-to-differently-named instance
	// works without the source PerconaServerMongoDBBackup CR still existing.
	psmdbBackupNameKey      = "psmdb.percona.com/backup-name"
	psmdbBackupNamespaceKey = "psmdb.percona.com/backup-namespace"
	psmdbDestinationKey     = "psmdb.percona.com/destination"

	// psmdbDeleteBackupFinalizer is the psmdb-operator finalizer that removes the
	// pbm archive from object storage when its PerconaServerMongoDBBackup CR is
	// deleted. The driver stamps it onto the CRs it mints on the useSystemBucket
	// flow so that deleting a Cozystack Backup also frees the object it wrote
	// to the shared bucket. Without it deleting the Backup would leave the
	// object behind for every tenant at once, since the system-bucket flow
	// ships no psmdb task retention (the chart's tasks[].keep is gated out) to
	// prune it.
	psmdbDeleteBackupFinalizer = "percona.com/delete-backup"

	// psmdbSkipArtifactCleanupAnnotation, on a Cozystack Backup, releases it from
	// Terminating without waiting for the operator to prune the archive — an
	// escape hatch for a wedged delete (operator down, storage unreachable). The
	// object is then left in the bucket. Mirrors the Redis/Rabbitmq drivers.
	psmdbSkipArtifactCleanupAnnotation = "backups.cozystack.io/skip-artifact-cleanup"

	// Polling cadence for the operator Backup/Restore lifecycle.
	psmdbPollInterval = 5 * time.Second

	// Wall-clock cap on a BackupJob waiting for the operator Backup to start
	// (and, on the legacy flow, to finish). A permanently-stuck backup (e.g.
	// the cluster never brings up its pbm agents) must not pin the BackupJob
	// in Running: nothing else bounds it, and a Plan keeps stacking new jobs
	// beside it. Mirrors the MariaDB/CNPG deadline.
	psmdbDefaultBackupDeadline = 30 * time.Minute

	// psmdbRunningCeiling bounds a system-bucket dump that has begun streaming.
	// Such a dump is exempt from psmdbDefaultBackupDeadline (a real dataset
	// outruns 30m, and cancelling mid-stream strands a partial in the shared
	// bucket), but a pbm agent that wedges never moves the CR off `running`,
	// so past this the job fails with the operator CR left in place as the
	// handle to whatever pbm still writes.
	psmdbRunningCeiling = 24 * time.Hour

	// Default deadline on a RestoreJob waiting for the operator Restore to
	// terminate. Tenants override via spec.options.restoreTimeoutSeconds.
	psmdbDefaultRestoreDeadline = 30 * time.Minute

	// A replay that finishes at the deadline still gets time for its health check.
	psmdbRestoreTargetGrace = time.Minute

	// psmdbRestoreCondReplayed latches on the RestoreJob when the operator
	// restore is first seen ready, preventing a replay after its CR is deleted.
	psmdbRestoreCondReplayed = "OperatorRestoreCompleted"

	// psmdbRestoreCondTarget is latched with it. Its message is the name of the
	// PerconaServerMongoDB the backup was replayed into.
	psmdbRestoreCondTarget = "OperatorRestoreTarget"

	psmdbReasonFullReplayed        = "FullRestoreReplayed"
	psmdbReasonBackupAgentTooOld   = "PerconaServerMongoDBBackupAgentTooOld"
	psmdbReasonClusterNotReady     = "PerconaServerMongoDBNotReady"
	psmdbReasonEndpointUnsupported = "MongoDBStrategyEndpointUnsupported"
	psmdbReasonSelectiveReplayed   = "SelectiveRestoreReplayed"
	psmdbReasonWaitingForTarget    = "WaitingForTargetReady"
	psmdbReasonTargetNotReady      = "TargetNotReadyAfterRestore"

	// Annotation on the operator restore with the UID of the RestoreJob that
	// created it.
	psmdbRestoreJobUIDAnnotation = "backups.cozystack.io/restore-job-uid"

	// psmdbLiveReadGrace bounds how long past the backup deadline the driver keeps
	// deferring a cancel it cannot confirm: the live re-read of the operator CR
	// keeps failing (throttle, revoked verb, removed CRD). After it the job fails
	// and the CR is left in place rather than deleted blind.
	psmdbLiveReadGrace = 30 * time.Minute

	// psmdbStorageRaceRetryBudget caps how many times the storage-race retry may
	// delete an errored operator CR and mint a fresh one for one BackupJob. The
	// race clears after a poll or two on a healthy operator, so a job still
	// hitting it after this many retries has a standing problem the tenant must
	// see rather than a churn of CRs. The count lives on the BackupJob
	// (psmdbStorageRaceRetriesAnnotation), not on the CRs: an errored CR is
	// reaped as soon as it is deleted (the operator drops delete-backup without
	// pruning on a non-ready CR), so counting surviving CRs never reaches the
	// budget.
	psmdbStorageRaceRetryBudget = 3

	// psmdbStorageRaceRetriesAnnotation, on the BackupJob, carries the number of
	// storage-race retries spent so far.
	psmdbStorageRaceRetriesAnnotation = "backups.cozystack.io/mongodb-storage-race-retries"

	// psmdbBackupSnapshotKind is the Kind stamped onto the snapshot persisted
	// in Backup.status.underlyingResources. It carries the S3 storage
	// descriptor (by reference — bucket/endpoint/credentialsSecret NAME, never
	// a raw credential) and the backup destination read back from the operator
	// Backup status, so the restore path can rebuild backupSource even after
	// the operator-side Backup CR has been reaped.
	psmdbBackupSnapshotKind = "MongoDBBackupSnapshot"
)

// psmdbBackupSnapshotAPIVersion is the apiVersion stamped onto the snapshot.
// Borrows the Cozystack backups group so the field is self-typed within the
// existing API surface. Mirrors the MariaDB driver.
var psmdbBackupSnapshotAPIVersion = backupsv1alpha1.GroupVersion.String()

// psmdbBackupGVR addresses PerconaServerMongoDBBackup through the dynamic client
// for an uncached, live status read (see psmdbBackupLiveState).
var psmdbBackupGVR = schema.GroupVersionResource{
	Group:    psmdbtypes.GroupVersion.Group,
	Version:  psmdbtypes.GroupVersion.Version,
	Resource: "perconaservermongodbbackups",
}

// mongodbNameForApp returns the psmdb.percona.com/PerconaServerMongoDB CR name
// for a cozystack MongoDB application instance.
func mongodbNameForApp(appName string) string {
	return mongodbAppPrefix + appName
}

// validateMongoDBApplicationRef rejects ApplicationRefs that name a
// Kind/APIGroup the MongoDB driver does not own. Empty APIGroup is accepted and
// treated as the default (apps.cozystack.io), matching the BackupClass
// resolution helpers and the Plan/BackupJob CRD docs.
func validateMongoDBApplicationRef(ref corev1.TypedLocalObjectReference) error {
	if ref.Kind != mongodbAppKind {
		return fmt.Errorf("MongoDB strategy supports applicationRef.kind=%q, got %q", mongodbAppKind, ref.Kind)
	}
	apiGroup := ""
	if ref.APIGroup != nil {
		apiGroup = *ref.APIGroup
	}
	if apiGroup != "" && apiGroup != mongodbapp.GroupName {
		return fmt.Errorf("MongoDB strategy supports applicationRef.apiGroup=%q, got %q", mongodbapp.GroupName, apiGroup)
	}
	return nil
}

// psmdbBackupTypeOrDefault returns the rendered backup type, defaulting to
// logical. Only logical is supported (the CRD enum on MongoDBTemplate.Type
// enforces this at admission; this keeps a pre-admission strategy well-defined).
func psmdbBackupTypeOrDefault(t string) string {
	if t == "" {
		return psmdbtypes.BackupTypeLogical
	}
	return t
}

// psmdbStorageNameOrDefault resolves the storage name the operator Backup CR
// references, defaulting to the chart's storage.
func psmdbStorageNameOrDefault(name string) string {
	if name == "" {
		return psmdbDefaultStorageName
	}
	return name
}

// ---------------------------------------------------------------------------
// BackupJob path
// ---------------------------------------------------------------------------

func (r *BackupJobReconciler) reconcileMongoDB(ctx context.Context, j *backupsv1alpha1.BackupJob, resolved *ResolvedBackupConfig) (ctrl.Result, error) {
	logger := getLogger(ctx)
	logger.Debug("reconciling MongoDB strategy", "backupjob", j.Name, "phase", j.Status.Phase)

	if j.Status.Phase == backupsv1alpha1.BackupJobPhaseSucceeded ||
		j.Status.Phase == backupsv1alpha1.BackupJobPhaseFailed {
		return ctrl.Result{}, nil
	}

	if err := validateMongoDBApplicationRef(j.Spec.ApplicationRef); err != nil {
		return r.markBackupJobFailed(ctx, j, err.Error())
	}

	if j.Status.StartedAt == nil {
		// Refetch the latest persisted state before writing StartedAt: a stale
		// informer cache that returns StartedAt==nil after we already persisted
		// it would otherwise let the deadline gate slide forward on every poll.
		// Same idempotency pattern as the MariaDB/CNPG drivers.
		fresh := &backupsv1alpha1.BackupJob{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: j.Name}, fresh); err != nil {
			return ctrl.Result{}, err
		}
		if fresh.Status.StartedAt != nil {
			j.Status.StartedAt = fresh.Status.StartedAt
		} else {
			base := fresh.DeepCopy()
			now := metav1.Now()
			fresh.Status.StartedAt = &now
			if err := r.Status().Patch(ctx, fresh, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
		}
	}

	// The job's operator CR, if a previous reconcile minted one, resolved before
	// anything else is read. Everything up to the mint (the strategy, app and
	// cluster reads, the legacy-render and no-coordinates holds, the storage
	// injection, the precondition, the ownership decision) is bounded by the
	// backup deadline and runs in full only while there is no CR: once one
	// exists the dump is under way against the storage it names, and the state
	// switch below handles it off its own finalizer, so a flag flipped, a
	// strategy edited or removed, or backups disabled mid-dump cannot fail or
	// redirect it here. The reads the state switch still needs (the strategy
	// and app, for the artifact) are then bounded by the running ceiling
	// instead, and past it the job fails naming the CR left in place, the same
	// way a dump that never finishes does.
	existing, err := r.findMongoDBBackupForJob(ctx, j)
	if err != nil {
		return ctrl.Result{}, err
	}

	strategy := &strategyv1alpha1.MongoDB{}
	if err := r.Get(ctx, client.ObjectKey{Name: resolved.StrategyRef.Name}, strategy); err != nil {
		if apierrors.IsNotFound(err) {
			if existing == nil {
				return r.requeueStrategyNotReady(ctx, j, resolved.StrategyRef.Name)
			}
			return r.requeueMongoDBBackupBehindCR(ctx, j, existing, "MongoDBStrategyNotReady",
				fmt.Sprintf("waiting for MongoDB strategy %s to exist", resolved.StrategyRef.Name))
		}
		return ctrl.Result{}, err
	}

	app, err := r.getMongoDBApp(ctx, j.Namespace, j.Spec.ApplicationRef.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// A GitOps apply that lands the MongoDB app and the BackupJob in one
			// commit can reconcile the BackupJob before the app CR is visible in
			// the cache. Tolerate a not-yet-present app with the same bounded
			// grace the psmdb-CR existence gate below uses, instead of failing
			// terminally on a transient ordering race. StartedAt was persisted
			// above, so the deadline clock is already running.
			if existing != nil {
				return r.requeueMongoDBBackupBehindCR(ctx, j, existing, "MongoDBApplicationNotReady",
					fmt.Sprintf("waiting for MongoDB application %s/%s to exist", j.Namespace, j.Spec.ApplicationRef.Name))
			}
			if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
				return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
					"MongoDB application %s/%s not found within %s",
					j.Namespace, j.Spec.ApplicationRef.Name, psmdbDefaultBackupDeadline))
			}
			return r.requeueMongoDBBackupWaiting(ctx, j, "MongoDBApplicationNotReady",
				fmt.Sprintf("waiting for MongoDB application %s/%s to exist", j.Namespace, j.Spec.ApplicationRef.Name))
		}
		return ctrl.Result{}, err
	}

	useSystemBucket := app.Spec.Backup.UseSystemBucket

	rendered, err := renderMongoDBTemplate(strategy.Spec.Template, app, resolved.Parameters)
	if err != nil {
		if existing != nil {
			return r.requeueMongoDBBackupBehindCR(ctx, j, existing, "MongoDBStrategyNotReady",
				fmt.Sprintf("failed to template MongoDB strategy: %v", err))
		}
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to template MongoDB strategy: %v", err))
	}
	storageName := psmdbStorageNameOrDefault(rendered.StorageName)
	psmdbName := mongodbNameForApp(j.Spec.ApplicationRef.Name)

	var (
		mdbBackup       *psmdbtypes.PerconaServerMongoDBBackup
		platformStorage bool
	)
	if existing == nil {
		// The operator-side PerconaServerMongoDB CR carries the prefixed release
		// name. Verify it exists and has backups wired up before we ask the
		// operator to snapshot it. psmdb only services PerconaServerMongoDBBackup
		// CRs when spec.backup.enabled=true and the named storage is declared;
		// without that the Backup would sit in waiting/error forever, so surface
		// a precise precondition instead. Bounded by psmdbDefaultBackupDeadline —
		// StartedAt was persisted above, so the clock is already running.
		//
		// The mint-time decisions below read the cluster's render (tasks, pitr,
		// the storage entry) and the operator's view of it, and a cached read
		// can lag a re-render by one reconcile: a flag already true with the
		// tasks not yet visible is a consistent pre-flip view that would let the
		// apply force-own an entry the tenant's restored tasks name. Read from
		// the apiserver when a dynamic client is present, the way the deadline
		// cancel reads the operator CR live; without one (tests) the cached
		// object stands.
		cluster, err := r.psmdbClusterForMint(ctx, j.Namespace, psmdbName)
		if err != nil {
			if apierrors.IsNotFound(err) {
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"psmdb.percona.com/PerconaServerMongoDB %s/%s never reached existence within %s",
						j.Namespace, psmdbName, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBNotReady",
					fmt.Sprintf("waiting for psmdb.percona.com/PerconaServerMongoDB %s/%s to exist", j.Namespace, psmdbName))
			}
			return ctrl.Result{}, err
		}

		// The app flag is the tenant's desired value: the app CR is projected
		// from the HelmRelease's spec.values, so it reads true the moment the
		// tenant writes it, whether or not helm-controller has rendered that
		// revision. The chart renders spec.backup.tasks and pitr only without
		// useSystemBucket, so a cluster still carrying them was last rendered on
		// the legacy flow, and its tenant-bucket storage is what those tasks and
		// the oplog stream write to. Injecting over it would redirect the
		// tenant's own nightly dump and PITR into the shared bucket under
		// platform credentials, as objects no Backup represents. Hold the job
		// until the release re-renders instead.
		legacyRender := useSystemBucket && psmdbClusterHasLegacyRender(cluster)
		if useSystemBucket {
			if rendered.S3 == nil {
				// Nothing to inject and nothing to own: the storage the CR would name
				// is whatever the cluster already declares, which may be the tenant's
				// own bucket. Refuse to mint rather than stamp the prune finalizer on
				// a dump the platform does not own.
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"the MongoDB strategy %s still carries no s3 coordinates to inject (%s after the job started); set spec.template.s3 on it",
						resolved.StrategyRef.Name, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "MongoDBStrategyHasNoS3",
					"the MongoDB strategy carries no s3 coordinates to inject; set spec.template.s3 on it")
			}
			if legacyRender {
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"psmdb.percona.com/PerconaServerMongoDB %s/%s still carries the chart's scheduled tasks/pitr from a render without backup.useSystemBucket (%s after the job started); the release has not rendered the flag (check the HelmRelease), and the driver does not inject over a legacy storage",
						j.Namespace, psmdbName, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBLegacyRender",
					"the cluster still carries the chart's scheduled tasks/pitr from a render without backup.useSystemBucket; waiting for the release to render the flag before injecting the system-bucket storage")
			}
		}

		// System-bucket flow: the app chart leaves spec.backup.storages unset (it
		// cannot know the platform bucket/endpoint at render time), so SSA-inject
		// the storage from the strategy's coordinates before the precondition looks
		// for it. Owned by a dedicated field manager with ForceOwnership so a Flux
		// re-render of the app never reverts it (mirrors the CNPG driver's
		// spec.plugins patch). Keyed off the app's useSystemBucket flag, not off
		// whatever storage is on the live cluster: when the flag is set the apply
		// runs before each mint (once per BackupJob, plus once per storage-race
		// re-mint), so a later change to the strategy coordinates (endpoint,
		// region, bucket re-provision) catches up on the next job rather than
		// being frozen at the first backup; when it is unset the driver never
		// touches the cluster, so a legacy app that ships its own static storage
		// is left alone. Once the job has a CR the storage it names is fixed for
		// that dump, so nothing is applied on the polls that follow: not the
		// coordinates (rewriting them under a streaming dump would split it), and
		// not over a cluster that re-acquired the chart's tasks and pitr since the
		// mint. The path prefix is deterministic (<namespace>/<application>), so
		// re-applying the whole entry on the next job never splits the archive the
		// way CNPG's serverName would. Gated additionally on backups being enabled:
		// a cluster that can never service a backup should not be mutated just to
		// fail the precondition below on the enabled check anyway.
		if cluster.Spec.Backup.Enabled && shouldInjectMongoDBSystemStorage(useSystemBucket, rendered) {
			if _, _, err := psmdbMinioEndpoint(rendered.S3.EndpointURL); err != nil {
				return r.markBackupJobFailedReason(ctx, j, psmdbReasonEndpointUnsupported, psmdbEndpointUnsupportedMessage(resolved.StrategyRef.Name, err))
			}
			injectS3, msg, err := psmdbResolveEndpointCA(ctx, r.Client, j.Namespace, rendered.S3)
			if err != nil {
				return ctrl.Result{}, err
			}
			if msg != "" {
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf("%s (%s after the job started)", msg, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "EndpointCASecretMissing", msg)
			}
			if msg := psmdbBackupAgentTooOldForMinio(cluster); msg != "" {
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf("%s (%s after the job started)", msg, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, psmdbReasonBackupAgentTooOld, msg)
			}
			storageSettled := psmdbStorageEntrySettled(cluster.Spec.Backup.Storages[storageName], injectS3)
			injected, err := applyMongoDBSystemStorage(ctx, r.Client, j.Namespace, psmdbName, storageName, injectS3)
			if err != nil {
				// A server-side apply can fail transiently — an apiserver hiccup, or a
				// conflict while the psmdb operator writes the same cluster — so requeue
				// with backoff rather than failing the BackupJob outright. The deadline
				// still turns a permanently-failing apply terminal, matching how the
				// cluster/app read errors above are handled.
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"failed to inject system-bucket storage onto psmdb.percona.com/PerconaServerMongoDB %s/%s within %s: %v",
						j.Namespace, psmdbName, psmdbDefaultBackupDeadline, err))
				}
				return ctrl.Result{}, err
			}
			cluster = injected
			if !storageSettled {
				// The apply changed what the entry says (first injection for this
				// app, or the strategy coordinates moved since the last one). The
				// psmdb operator resolves spec.backup.storages from a CACHED cluster
				// read when it services the PerconaServerMongoDBBackup, and its cache
				// may not have observed the apply yet. A miss there latches the CR at
				// State=error with nothing to re-drive it (the operator returns for a
				// terminal-state CR and watches only the Backup CR and Pods), and the
				// driver reads that as a terminal failure; a stale hit would resolve
				// the previous coordinates and write the dump there. So requeue
				// instead of minting the CR in the same pass: on the next reconcile
				// this driver's own read reflects the entry as applied, which is a
				// good proxy that the operator's does too, and only then do we mint.
				// Later BackupJobs find the entry already as applied and skip through.
				//
				// Bounded and observable like the other waits: consult the deadline so
				// a cluster whose cache never reflects the storage cannot poll forever,
				// and write Ready=False so the wait is named in kubectl describe.
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"psmdb.percona.com/PerconaServerMongoDB %s/%s did not reflect the injected storage %q within %s",
						j.Namespace, psmdbName, storageName, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBStorageInjected",
					fmt.Sprintf("injected storage %q; waiting for the cluster to reflect it before starting the backup", storageName))
			}
			// The entry is on the spec; whether pbm holds it is the operator's to
			// say. At the pinned version the backup reconciler hands pbm only a
			// storage name and records status.minio from the spec entry it read,
			// while the storage pbm writes to is what the cluster reconciler last
			// pushed into pbm's own config (reconcilePBM: PBMReady goes False, the
			// config is set, then True; observedGeneration is stamped when that
			// reconcile ends). A CR minted between the apply and that push dumps
			// to the previous coordinates while its Backup records the new ones,
			// so the mint waits for both signals. Bounded by the deadline like the
			// other waits.
			if !psmdbPBMConfigApplied(cluster) {
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"psmdb.percona.com/PerconaServerMongoDB %s/%s did not report the backup configuration applied (observedGeneration %d of %d, %s %s) within %s",
						j.Namespace, psmdbName, cluster.Status.ObservedGeneration, cluster.Generation, psmdbtypes.ConditionPBMReady, psmdbConditionStatus(cluster, psmdbtypes.ConditionPBMReady), psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBPBMConfigPending",
					fmt.Sprintf("waiting for the operator to push spec.backup into pbm (observedGeneration %d of %d, %s %s) before starting the backup",
						cluster.Status.ObservedGeneration, cluster.Generation, psmdbtypes.ConditionPBMReady, psmdbConditionStatus(cluster, psmdbtypes.ConditionPBMReady)))
			}
			// A caBundle, and a chart upgrade that brings the agents minio, roll
			// the replica set, and the operator lets a backup CR wait only
			// startingDeadlineSeconds for agents to pick it up; minted mid-roll it
			// fails as "starting deadline seconds exceeded".
			if cluster.Status.State != psmdbtypes.StateReady {
				if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
					return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
						"psmdb.percona.com/PerconaServerMongoDB %s/%s did not become ready (state %q) within %s",
						j.Namespace, psmdbName, cluster.Status.State, psmdbDefaultBackupDeadline))
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, psmdbReasonClusterNotReady,
					fmt.Sprintf("waiting for psmdb.percona.com/PerconaServerMongoDB %s/%s to become ready (state %q) before starting the backup", j.Namespace, psmdbName, cluster.Status.State))
			}
		}
		if msg := psmdbBackupPrecondition(cluster, storageName); msg != "" {
			const hint = "set backup.enabled=true on the MongoDB application"
			if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
				return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
					"psmdb.percona.com/PerconaServerMongoDB %s/%s not ready for backups within %s: %s (%s)",
					j.Namespace, psmdbName, psmdbDefaultBackupDeadline, msg, hint))
			}
			return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBBackupsDisabled", msg)
		}

		// Whether the storage the CR will name points at the platform bucket with
		// the platform credential. The prune finalizer stamped at mint means "the
		// platform owns this archive", and cleanup deletes the archive on that
		// marker, so it must follow where the dump actually lands, never the flag.
		// The useSystemBucket term is shadowed by the opt-out case below, which
		// refuses first whenever the flag is off and the entry carries the injected
		// credential; it stays as the statement of intent should that case narrow.
		bucket, cred := psmdbStorageBucket(cluster.Spec.Backup.Storages[storageName])
		platformStorage = useSystemBucket && rendered.S3 != nil && bucket == rendered.S3.Bucket && cred == psmdbInjectedCredentialsSecret(rendered.S3)

		switch {
		case !useSystemBucket && cred != "" && psmdbCredentialsSecretIsInjected(cred, rendered):
			// Opting out (useSystemBucket true→false) stops the injection but
			// leaves the driver's storage entry on the live cluster: the chart never
			// owned it and does not prune it, so it stays until removed by hand
			// (https://cozystack.io/docs/v1/operations/services/backup-classes/). A CR minted against it would carry no finalizer
			// and land the dump in the platform bucket as an object nothing owns or
			// prunes. The injected entry is identified by its credentialsSecret, the
			// one field on it the driver chose: bucket names collide with an admin's
			// external bucket and drift when the platform bucket is re-provisioned.
			if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
				return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
					"psmdb.percona.com/PerconaServerMongoDB %s/%s storage %q is still the entry injected for the system bucket (credentialsSecret %q) while backup.useSystemBucket=false (%s after the job started); delete that storage entry from the PerconaServerMongoDB by hand or set backup.useSystemBucket=true again (see https://cozystack.io/docs/v1/operations/services/backup-classes/)",
					j.Namespace, psmdbName, storageName, cred, psmdbDefaultBackupDeadline))
			}
			return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBStorageStale",
				fmt.Sprintf("storage %q is still the entry injected for the system bucket (credentialsSecret %q) while backup.useSystemBucket=false; delete it from the PerconaServerMongoDB by hand or set backup.useSystemBucket=true again", storageName, cred))
		case useSystemBucket && !platformStorage:
			// The apply above should have left the platform coordinates on the
			// entry; whatever put something else there (a mutating webhook, a
			// concurrent writer), a CR minted now would carry the prune finalizer
			// against a bucket the platform does not own.
			if psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
				return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
					"psmdb.percona.com/PerconaServerMongoDB %s/%s storage %q did not carry the system-bucket coordinates (bucket %q, credentialsSecret %q) even %s after the job started; refusing to mint a platform-owned backup against bucket %q",
					j.Namespace, psmdbName, storageName, rendered.S3.Bucket, psmdbInjectedCredentialsSecret(rendered.S3), psmdbDefaultBackupDeadline, bucket))
			}
			return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBStorageForeign",
				fmt.Sprintf("storage %q points at bucket %q with credentialsSecret %q, not the system-bucket coordinates the strategy carries; not minting a platform-owned backup against it", storageName, bucket, cred))
		}

		mdbBackup, err = r.ensureMongoDBBackup(ctx, j, psmdbName, storageName, rendered, platformStorage)
		if err != nil {
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to ensure psmdb.percona.com/PerconaServerMongoDBBackup: %v", err))
		}
	} else {
		mdbBackup = existing
	}
	// The flow a CR belongs to is fixed at mint time by its finalizer, not by the
	// app flag a tenant can flip while the dump streams: a CR carrying
	// delete-backup writes into the platform bucket whatever the flag reads now,
	// and is handled as system-bucket for the rest of its life.
	flowSystemBucket := controllerutil.ContainsFinalizer(mdbBackup, psmdbDeleteBackupFinalizer)

	if j.Status.Phase != backupsv1alpha1.BackupJobPhaseRunning {
		j.Status.Phase = backupsv1alpha1.BackupJobPhaseRunning
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
	}

	switch state := mdbBackup.Status.State; state {
	case psmdbtypes.StateReady:
		// Backup completed successfully. Materialise the Cozystack artifact and
		// finalise the BackupJob. Idempotent: reuse the existing artifact if a
		// previous reconcile created it and then raced on the status update.
		if j.Status.BackupRef != nil {
			return ctrl.Result{}, nil
		}
		artifact, err := r.createMongoDBBackupArtifact(ctx, j, resolved, mdbBackup, rendered, storageName, flowSystemBucket)
		if err != nil {
			// The archive is already written; the Backup object is the only thing
			// that can ever reach it again. A transient Create failure (etcd
			// timeout, quota, webhook hiccup) must not turn that into a terminal
			// Failed with no artifact, so retry with backoff for a window after
			// the dump completed — the SSA-apply error above gets the same
			// treatment — and only then give up, naming the CR that still holds
			// the archive so it can be reclaimed by hand.
			window, exceeded := psmdbArtifactWindow(mdbBackup, j.Status.StartedAt)
			if !exceeded {
				return ctrl.Result{}, err
			}
			if r.Recorder != nil && flowSystemBucket {
				r.Recorder.Eventf(j, corev1.EventTypeWarning, "BackupArtifactNotCreated",
					"the dump completed but no Backup object could be created (%v); the archive is reachable only through PerconaServerMongoDBBackup %s, which is left in place", err, mdbBackup.Name)
			}
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf("failed to create Backup artifact for %s after retrying for %s: %v", mdbBackup.Name, window, err))
		}
		now := metav1.Now()
		j.Status.BackupRef = &corev1.LocalObjectReference{Name: artifact.Name}
		j.Status.CompletedAt = &now
		j.Status.Phase = backupsv1alpha1.BackupJobPhaseSucceeded
		apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "BackupCompleted",
			Message: "psmdb.percona.com PerconaServerMongoDBBackup completed",
		})
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil

	case psmdbtypes.StateError, psmdbtypes.StateRejected:
		message := mdbBackup.Status.Error
		// The residual half of the injection race: on the useSystemBucket flow the
		// operator can latch state=error because it resolved the injected storage
		// from a cluster cache that had not yet observed the apply. That is the
		// driver's own race, not the tenant's failure, so retry it (bounded by the
		// deadline) — delete the errored CR so a fresh one resolves against a
		// caught-up cache — rather than failing the BackupJob terminally.
		if flowSystemBucket && psmdbErrorIsUnresolvedStorage(message, storageName) && !psmdbBackupDeadlineExceeded(j.Status.StartedAt) {
			// The budget is kept on the BackupJob: the errored CR is reaped as soon
			// as it is deleted, so nothing about the CRs themselves records how many
			// times this has already happened. The count is written before the
			// delete, so a crash between the two over-counts rather than restarts.
			retries := psmdbStorageRaceRetries(j)
			if retries < psmdbStorageRaceRetryBudget {
				if err := r.recordMongoDBStorageRaceRetry(ctx, j, retries+1); err != nil {
					return ctrl.Result{}, err
				}
				if mdbBackup.DeletionTimestamp.IsZero() {
					if derr := r.Delete(ctx, mdbBackup); derr != nil && !apierrors.IsNotFound(derr) {
						return ctrl.Result{}, derr
					}
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBStorageRace",
					fmt.Sprintf("operator has not observed the injected storage %q yet; retrying the backup (retry %d of %d)", storageName, retries+1, psmdbStorageRaceRetryBudget))
			}
			message = fmt.Sprintf("%s (the operator still could not resolve the injected storage after %d retries)", message, psmdbStorageRaceRetryBudget)
		}
		// Terminal failure. The operator sets state=error/rejected once the pbm
		// backup fails or is refused, so fail the BackupJob immediately rather
		// than waiting for the driver-side deadline.
		if message == "" {
			message = fmt.Sprintf("psmdb.percona.com PerconaServerMongoDBBackup reported state=%s", state)
		}
		return r.markBackupJobFailed(ctx, j, message)

	default:
		// Still in progress ("", requested, running, waiting).
		if state == psmdbtypes.StateRunning {
			if !psmdbBackupTimedOut(state, j.Status.StartedAt, flowSystemBucket) {
				// The wait is long by nature (a real dataset routinely outruns any
				// wall-clock window) and the CR carries nothing to tell a slow dump
				// from a wedged one: the pinned operator persists status only when the
				// state string or error changes, so status.lastTransition freezes at
				// the instant the dump entered `running`. Name the wait on the
				// BackupJob instead of judging it by a timer — Ready=False with the
				// start time, so `kubectl describe backupjob` shows what it is waiting
				// on — and let the operator move the CR to ready/error.
				since := "an unknown start time"
				if j.Status.StartedAt != nil {
					since = j.Status.StartedAt.UTC().Format(time.RFC3339)
				}
				return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBBackupRunning",
					fmt.Sprintf("psmdb.percona.com PerconaServerMongoDBBackup %s has been streaming since %s; a running dump is left to finish", mdbBackup.Name, since))
			}
			if flowSystemBucket {
				// Past the running ceiling: a wedged pbm agent never moves the CR off
				// running, and a job that never terminates is one a nightly Plan
				// stacks another beside. The CR is not cancelled (deleting it with
				// its prune finalizer would take a partial or a late-completing
				// archive with it); it stays as the only handle to whatever pbm still
				// writes, so the failure names it.
				if r.Recorder != nil {
					r.Recorder.Eventf(j, corev1.EventTypeWarning, "BackupAbandoned",
						"PerconaServerMongoDBBackup %s has been running for over %s; the BackupJob is failed and the operator backup is left in place, so an archive it still completes is reachable only through that CR (delete the CR to prune it)", mdbBackup.Name, psmdbRunningCeiling)
				}
				return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
					"psmdb.percona.com PerconaServerMongoDBBackup %s did not complete within %s (state=running); the operator backup is left in place, not cancelled", mdbBackup.Name, psmdbRunningCeiling))
			}
			// Legacy flow past the deadline: the archive is in the tenant's own bucket
			// and is theirs to reclaim — no platform retention covers it (the
			// operator prunes only its own scheduled backups, selected by ancestor
			// label, which a driver-minted CR does not carry), so failing the job
			// strands nothing the platform owns. The operator CR is left alone, as
			// it was before this driver existed.
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
				"psmdb.percona.com PerconaServerMongoDBBackup did not complete within %s (state=running)", psmdbDefaultBackupDeadline))
		}
		// Not-yet-started states ("", requested, waiting). A wall-clock deadline
		// fails a backup the operator never starts, so it cannot pin the BackupJob
		// Running forever.
		if !psmdbBackupTimedOut(state, j.Status.StartedAt, flowSystemBucket) {
			return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
		}
		detail := "no state observed"
		if state != "" {
			detail = fmt.Sprintf("state=%s", state)
		}
		if !flowSystemBucket {
			// Legacy flow: the CR and whatever it may still write are the tenant's,
			// in the tenant's bucket. Fail the job and leave the CR, as before this
			// driver existed; only a system-bucket CR is ever cancelled below.
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
				"psmdb.percona.com PerconaServerMongoDBBackup did not start within %s (%s)", psmdbDefaultBackupDeadline, detail))
		}
		// The deadline hit for a system-bucket backup that has not started. A late
		// run would land in the shared bucket with no Backup object to represent
		// it, so the CR is cancelled — but only on a positive answer that nothing
		// has been handed to pbm yet. mdbBackup came from the cache, so re-read it
		// live first: the CR carries delete-backup and the operator prunes storage
		// on that finalizer once the CR is ready, so deleting anything that has
		// moved on risks taking a running dump's partial or a completed archive
		// with it. A read error ("" is indistinguishable, so the helper returns an
		// error) defers rather than deletes blind.
		liveState, liveRV, lerr := r.psmdbBackupLiveState(ctx, mdbBackup.Namespace, mdbBackup.Name)
		if lerr != nil {
			// Deferring is the safe default, but not forever: past the grace the
			// job fails with the CR left in place (never deleted blind), so an
			// unreadable CR cannot pin the job Running with nothing to act on.
			if j.Status.StartedAt != nil && time.Since(j.Status.StartedAt.Time) > psmdbDefaultBackupDeadline+psmdbLiveReadGrace {
				return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
					"psmdb.percona.com PerconaServerMongoDBBackup %s did not start within %s and its live state could not be confirmed for a further %s (%v); the operator backup is left in place",
					mdbBackup.Name, psmdbDefaultBackupDeadline, psmdbLiveReadGrace, lerr))
			}
			return r.requeueMongoDBBackupWaiting(ctx, j, "PerconaServerMongoDBLiveStateUnknown",
				fmt.Sprintf("backup %s passed the start deadline but its live state could not be read (%v); not cancelling blind", mdbBackup.Name, lerr))
		}
		switch liveState {
		case "", psmdbtypes.StateWaiting:
			// Not handed to pbm: "" means the operator has not observed the CR,
			// waiting means it is queued behind another backup. At v1.23.0 the
			// operator returns for a CR with a deletion timestamp before it
			// dispatches, so the delete below prevents the late run.
		case psmdbtypes.StateRequested:
			// Dispatched: at v1.23.0 `requested` is set right after the command is
			// sent to pbm, so pbm already holds it and deleting the CR cannot recall
			// it — a late dump would then land with no CR to own it. Leave the CR
			// (its finalizer stays the handle to whatever pbm writes) and fail.
			return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
				"psmdb.percona.com PerconaServerMongoDBBackup did not start within %s (state=requested: already dispatched to pbm, so the operator backup is left in place)", psmdbDefaultBackupDeadline))
		default:
			// running/ready/error/rejected — the CR moved on; let the state switch
			// handle it on the next reconcile instead of deleting it here.
			return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
		}
		// The delete is pinned to the resourceVersion the live read answered for:
		// a CR the operator moved on between that read and this delete is the
		// case the live read exists to rule out, so a conflict means "moved on",
		// and the next poll re-reads it. Any other delete failure is best-effort:
		// it must not stop the job from failing (a leftover CR is the pre-existing
		// behaviour, not a regression), and the terminal Phase=Failed makes
		// reconcileMongoDB return early next time, so nothing re-creates it.
		if mdbBackup.DeletionTimestamp.IsZero() {
			derr := r.Delete(ctx, mdbBackup, client.Preconditions{ResourceVersion: &liveRV})
			if apierrors.IsConflict(derr) {
				return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
			}
			if derr != nil && !apierrors.IsNotFound(derr) {
				getLogger(ctx).Debug("could not cancel the timed-out operator backup before failing",
					"backupjob", j.Name, "sourceBackup", mdbBackup.Name, "error", derr)
			}
		}
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
			"psmdb.percona.com PerconaServerMongoDBBackup did not start within %s (%s)", psmdbDefaultBackupDeadline, detail))
	}
}

// requeueMongoDBBackupWaiting records a transient Ready=False condition on the
// BackupJob and requeues. Factored out because the backup path has two
// waiting-for-precondition branches (cluster absent, backups disabled) that
// share the same shape.
func (r *BackupJobReconciler) requeueMongoDBBackupWaiting(ctx context.Context, j *backupsv1alpha1.BackupJob, reason, message string) (ctrl.Result, error) {
	// Write only when the condition actually changes: a running dump polls
	// through here every few seconds for as long as it streams, and rewriting an
	// identical condition each time would be a status write per poll for hours.
	changed := apimeta.SetStatusCondition(&j.Status.Conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	if changed {
		if err := r.Status().Update(ctx, j); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
}

// psmdbBackupPrecondition reports why a cluster is not ready to service an
// on-demand backup, or "" when it is. Two independent conditions must hold, for
// two different reasons: the operator runs the pbm agents only when
// spec.backup.enabled=true, and a PerconaServerMongoDBBackup that names a
// storage absent from spec.backup.storages fails resolution rather than
// running. (Agent startup itself is gated on Enabled alone; the storage is
// required by the backup CR, not by the agents.)
func psmdbBackupPrecondition(cluster *psmdbtypes.PerconaServerMongoDB, storageName string) string {
	if !cluster.Spec.Backup.Enabled {
		return "spec.backup.enabled is false; on-demand backups need the percona-backup-mongodb agents running"
	}
	if _, ok := cluster.Spec.Backup.Storages[storageName]; !ok {
		return fmt.Sprintf("spec.backup.storages does not declare storage %q", storageName)
	}
	return ""
}

// psmdbTargetCredentialsSecret returns the s3 credentialsSecret the target
// cluster declares for a storage on the SAME bucket (wantBucket) as the source
// archive, so a restore authenticates with the TARGET's own credentials rather
// than the (possibly deleted) source's — but only when the target actually has
// access to that bucket. Requiring the bucket to match keeps a legacy→legacy
// restore on a shared bucket working while refusing to hand a cross-flow restore
// a credential for the wrong bucket (a system-bucket target's cozy-backups-creds
// against a legacy tenant bucket, or vice versa). It prefers the storage the
// source backup named, then the chart default, then — only when the cluster
// declares exactly one storage — that sole storage. Returns "" when nothing on
// wantBucket is resolvable (including when wantBucket is empty), in which case
// the caller keeps the source reference. spec.backup.storages is decoded on
// demand from runtime.RawExtension, so no upstream storage shape is mirrored.
func psmdbTargetCredentialsSecret(cluster *psmdbtypes.PerconaServerMongoDB, preferredStorage, wantBucket string) string {
	storages := cluster.Spec.Backup.Storages
	if len(storages) == 0 || wantBucket == "" {
		return ""
	}
	credOnWantBucket := func(raw runtime.RawExtension) string {
		bucket, cred := psmdbStorageBucket(raw)
		if cred != "" && bucket == wantBucket {
			return cred
		}
		return ""
	}
	if preferredStorage != "" {
		if cred := credOnWantBucket(storages[preferredStorage]); cred != "" {
			return cred
		}
	}
	if cred := credOnWantBucket(storages[psmdbDefaultStorageName]); cred != "" {
		return cred
	}
	if len(storages) == 1 {
		for _, raw := range storages {
			return credOnWantBucket(raw)
		}
	}
	return ""
}

// mongodbRestoreCredentialsSecret picks the s3 credentialsSecret a restore into
// targetCluster should authenticate with. It returns the source's own reference
// unless a safe swap applies, so the caller can compare and re-point only when
// the value actually changes. Two guards make the swap correct across the legacy
// and useSystemBucket flows:
//   - When the source already names the platform-projected cozy-backups-creds
//     (useSystemBucket), keep it: that Secret is projected into the restore
//     namespace and outlives the source app, so there is nothing to repair, and
//     repointing it at a legacy target's own creds would send a platform-bucket
//     restore at the wrong credentials.
//   - Otherwise adopt a target credential only when its storage is on the SAME
//     bucket as the archive (source.S3.Bucket): the backupSource's bucket stays
//     the source's, so a credential for a different bucket (a system-bucket
//     target's cozy-backups-creds against a legacy tenant bucket) would fail the
//     restore with AccessDenied. When no same-bucket target credential is
//     discoverable the source reference is kept (in-place restore into the
//     still-present source resolves to the same Secret, so this is a no-op).
//
// Returns "" only when the source carries no storage block at all.
func mongodbRestoreCredentialsSecret(source *psmdbtypes.BackupSource, targetCluster *psmdbtypes.PerconaServerMongoDB) string {
	bucket, credRef := psmdbSourceStorage(source)
	if credRef == nil {
		return ""
	}
	current := *credRef
	if current == psmdbDefaultCredentialsSecret {
		return current
	}
	if cred := psmdbTargetCredentialsSecret(targetCluster, source.StorageName, bucket); cred != "" {
		return cred
	}
	return current
}

// psmdbSourceStorage returns the bucket of the storage block a backupSource
// carries and a pointer to its credentialsSecret, so the restore path can
// re-point either generation of backup: minio for one taken on the storage the
// driver injects now, s3 for one taken before. The pointer is nil when the
// source carries neither.
func psmdbSourceStorage(source *psmdbtypes.BackupSource) (bucket string, credentialsSecret *string) {
	switch {
	case source == nil:
		return "", nil
	case source.Minio != nil:
		return source.Minio.Bucket, &source.Minio.CredentialsSecret
	case source.S3 != nil:
		return source.S3.Bucket, &source.S3.CredentialsSecret
	}
	return "", nil
}

// psmdbStorageBucket extracts the bucket and credentialsSecret from one psmdb
// spec.backup.storages entry, out of the minio block for a minio storage (what
// the driver injects) and the s3 block otherwise (what the chart renders and
// what the driver injected before it switched). Returns ("","") for an
// empty/non-object entry or one of another type. The bucket lets the restore
// path refuse to hand a restore a credential for a storage on a different
// bucket than the archive.
func psmdbStorageBucket(raw runtime.RawExtension) (bucket, credentialsSecret string) {
	if len(raw.Raw) == 0 {
		return "", ""
	}
	type block struct {
		Bucket            string `json:"bucket"`
		CredentialsSecret string `json:"credentialsSecret"`
	}
	var st struct {
		Type  string `json:"type"`
		S3    block  `json:"s3"`
		Minio block  `json:"minio"`
	}
	if err := json.Unmarshal(raw.Raw, &st); err != nil {
		return "", ""
	}
	if st.Type == psmdbStorageTypeMinio {
		return st.Minio.Bucket, st.Minio.CredentialsSecret
	}
	return st.S3.Bucket, st.S3.CredentialsSecret
}

// psmdbInjectedCredentialsSecret is the Secret name the injected storage entry
// carries: the strategy's, or the platform-projected default when the strategy
// leaves it empty. It is the one field on the entry the driver chose (bucket and
// endpoint are whatever the platform bucket happens to be named or hosted at),
// so it is what identifies the driver's entry on a live cluster.
func psmdbInjectedCredentialsSecret(s3 *strategyv1alpha1.MongoDBStorageS3) string {
	if s3.CredentialsSecret != "" {
		return s3.CredentialsSecret
	}
	return psmdbDefaultCredentialsSecret
}

// psmdbCredentialsSecretIsInjected reports whether a live storage entry's
// credentialsSecret is one the driver would have written: the strategy's
// current name, or the platform default. Checking the default as well keeps a
// lingering injected entry recognisable after the strategy drops or renames
// its s3 block — otherwise the opt-out refusal would stop seeing the entry it
// exists to refuse, and a legacy CR would be minted onto the platform bucket.
func psmdbCredentialsSecretIsInjected(cred string, rendered *strategyv1alpha1.MongoDBTemplate) bool {
	if cred == psmdbDefaultCredentialsSecret {
		return true
	}
	return rendered.S3 != nil && cred == psmdbInjectedCredentialsSecret(rendered.S3)
}

// shouldInjectMongoDBSystemStorage reports whether the driver must SSA-inject
// the system-bucket storage onto the live cluster: only when the app opted in
// via backup.useSystemBucket AND the strategy actually carries S3 coordinates
// to inject. Keying off the app flag (not the live cluster's storage set) is
// the load-bearing guarantee: a legacy app leaves the flag false and is never
// touched, so injection never clobbers a manually configured bucket; a
// useSystemBucket app is injected on every BackupJob, so a later change to the
// strategy coordinates catches up instead of being frozen at the first backup.
func shouldInjectMongoDBSystemStorage(useSystemBucket bool, rendered *strategyv1alpha1.MongoDBTemplate) bool {
	return useSystemBucket && rendered.S3 != nil
}

// psmdbStorageTypeMinio is the psmdb storage type the driver injects. Unlike
// type s3 it takes a caBundle, which the operator mounts into the backup agents
// (crVersion >= 1.22.0) and which operator 1.23.0 honours when it reaches the
// storage itself to validate a restore source or prune an archive.
const psmdbStorageTypeMinio = "minio"

// psmdbOptionalStorageKeys are the keys the injected minio block carries only
// when the strategy sets them; everything else is written even at its zero
// value.
var psmdbOptionalStorageKeys = []string{"forcePathStyle", "caBundle"}

// psmdbSystemMinioStorage translates the strategy's S3 coordinates into the
// minio storage block the driver injects and the snapshot falls back to. A CA
// wins over insecureSkipTLSVerify, as it does for every other engine: with a
// caBundle the backup agents verify against it, and turning verification off
// as well would only hide a wrong CA.
func psmdbSystemMinioStorage(s3 *strategyv1alpha1.MongoDBStorageS3) (*psmdbtypes.BackupStorageMinio, error) {
	host, secure, err := psmdbMinioEndpoint(s3.EndpointURL)
	if err != nil {
		return nil, err
	}
	st := &psmdbtypes.BackupStorageMinio{
		Bucket:                s3.Bucket,
		CredentialsSecret:     psmdbInjectedCredentialsSecret(s3),
		EndpointURL:           host,
		Prefix:                s3.Prefix,
		Region:                s3.Region,
		Secure:                secure,
		InsecureSkipTLSVerify: s3.InsecureSkipTLSVerify && s3.EndpointCASecretName == "",
	}
	if s3.ForcePathStyle != nil {
		v := *s3.ForcePathStyle
		st.ForcePathStyle = &v
	}
	if s3.EndpointCASecretName != "" {
		st.CABundle = &psmdbtypes.SecretKeySelector{Name: s3.EndpointCASecretName, Key: psmdbEndpointCAKey}
	}
	return st, nil
}

// psmdbMinioEndpoint splits the strategy's endpoint URL into the bare
// host[:port] minio-go accepts (it rejects a scheme or a path) and whether to
// use TLS. An endpoint without a scheme is https, as the aws-sdk client of an
// s3 storage reads it.
func psmdbMinioEndpoint(endpointURL string) (host string, secure bool, err error) {
	raw := endpointURL
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, fmt.Errorf("parse S3 endpoint %q: %w", endpointURL, err)
	}
	switch u.Scheme {
	case "https":
		secure = true
	case "http":
	default:
		return "", false, fmt.Errorf("S3 endpoint %q: scheme %q is neither http nor https", endpointURL, u.Scheme)
	}
	if u.Host == "" {
		return "", false, fmt.Errorf("S3 endpoint %q has no host", endpointURL)
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
		return "", false, fmt.Errorf("S3 endpoint %q has a path or query, which a minio storage cannot address", endpointURL)
	}
	return u.Host, secure, nil
}

// buildMongoDBSystemStorageEntry constructs the psmdb spec.backup.storages
// entry the driver injects on the useSystemBucket flow, as the
// {"type":"minio","minio":{…}} map the server-side apply sends. Zero values
// are written rather than omitted so the apply owns them, and an operator that
// later drops one still reads as settled; the optional keys are omitted when
// unset so a nil forcePathStyle never surfaces as a false the app never chose.
func buildMongoDBSystemStorageEntry(s3 *strategyv1alpha1.MongoDBStorageS3) (map[string]interface{}, error) {
	st, err := psmdbSystemMinioStorage(s3)
	if err != nil {
		return nil, err
	}
	cfg := map[string]interface{}{
		"bucket":                st.Bucket,
		"endpointUrl":           st.EndpointURL,
		"secure":                st.Secure,
		"region":                st.Region,
		"prefix":                st.Prefix,
		"credentialsSecret":     st.CredentialsSecret,
		"insecureSkipTLSVerify": st.InsecureSkipTLSVerify,
	}
	if st.ForcePathStyle != nil {
		cfg["forcePathStyle"] = *st.ForcePathStyle
	}
	if st.CABundle != nil {
		cfg["caBundle"] = map[string]interface{}{"name": st.CABundle.Name, "key": st.CABundle.Key}
	}
	return map[string]interface{}{"type": psmdbStorageTypeMinio, psmdbStorageTypeMinio: cfg}, nil
}

// applyMongoDBSystemStorage SSA-injects the system-bucket S3 storage onto the
// live PerconaServerMongoDB's spec.backup.storages[storageName] and returns the
// server's post-apply view of the cluster. On the useSystemBucket flow the app
// chart omits the storage (it cannot know the platform bucket/endpoint at render
// time), so the driver owns this subtree via a dedicated field manager +
// ForceOwnership - the app's Helm/Flux manager never sets it, so re-renders
// leave the injected storage intact (mirrors the CNPG driver's spec.plugins
// patch). CredentialsSecret defaults to cozy-backups-creds, which the BackupJob
// reconciler projects into the namespace before dispatch. The typed Patch
// decodes the apiserver's response (the full merged object, storage included)
// back into the patch object, so the caller reads the injected storage straight
// from the return value instead of a follow-up Get, which would hit the
// informer cache and see the pre-patch cluster.
func applyMongoDBSystemStorage(ctx context.Context, c client.Client, namespace, psmdbName, storageName string, s3 *strategyv1alpha1.MongoDBStorageS3) (*psmdbtypes.PerconaServerMongoDB, error) {
	desired, err := buildMongoDBSystemStorageEntry(s3)
	if err != nil {
		return nil, err
	}
	entry, err := json.Marshal(desired)
	if err != nil {
		return nil, err
	}
	patch := &psmdbtypes.PerconaServerMongoDB{
		TypeMeta:   metav1.TypeMeta{APIVersion: psmdbtypes.GroupVersion.String(), Kind: "PerconaServerMongoDB"},
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: psmdbName},
	}
	patch.Spec.Backup.Storages = map[string]runtime.RawExtension{
		storageName: {Raw: entry},
	}
	if err := c.Patch(ctx, patch, client.Apply, client.FieldOwner(psmdbFieldManager), client.ForceOwnership); err != nil {
		return nil, err
	}
	return patch, nil
}

// psmdbMinMinioBackupVersion is the first percona-backup-mongodb release that
// knows the minio storage type.
var psmdbMinMinioBackupVersion = version.MustParseGeneric("2.12.0")

// psmdbBackupAgentTooOldForMinio names a cluster whose backup agents cannot
// read a minio storage. Injecting one there leaves the agents failing their
// storage check and the cluster initializing until its release renders a newer
// PBM, which happens during a platform upgrade when a BackupJob runs before
// the application's chart catches up. An unreported or unparsable version is
// held as well: the operator reads it from a running replica set Pod whatever
// the storage, so it arrives without the injection.
func psmdbBackupAgentTooOldForMinio(cluster *psmdbtypes.PerconaServerMongoDB) string {
	v, err := version.ParseGeneric(cluster.Status.BackupVersion)
	if err != nil {
		return fmt.Sprintf("the backup agents of psmdb.percona.com/PerconaServerMongoDB %s/%s have not reported a pbm version (status.backupVersion %q), and the minio storage this strategy injects needs pbm %s or later; waiting for the operator to report it",
			cluster.Namespace, cluster.Name, cluster.Status.BackupVersion, psmdbMinMinioBackupVersion)
	}
	if v.AtLeast(psmdbMinMinioBackupVersion) {
		return ""
	}
	return fmt.Sprintf("the backup agents of psmdb.percona.com/PerconaServerMongoDB %s/%s run pbm %s, which cannot use the minio storage this strategy injects (pbm %s or later); waiting for the application's release to render the newer backup image",
		cluster.Namespace, cluster.Name, cluster.Status.BackupVersion, psmdbMinMinioBackupVersion)
}

// psmdbEndpointUnsupportedMessage names a strategy endpoint the minio storage
// cannot address. No retry changes the strategy, so the job fails at once
// rather than at its deadline.
func psmdbEndpointUnsupportedMessage(strategyName string, err error) string {
	return fmt.Sprintf("MongoDB strategy %s: %v; set spec.template.s3.endpointUrl to a bare scheme://host[:port]", strategyName, err)
}

// psmdbResolveEndpointCA returns the storage coordinates to inject into
// namespace, or why the injection has to wait for the endpoint CA Secret. The
// operator mounts a caBundle into every replica set Pod through a projected
// volume that is not optional, and nothing projects the Secret into the
// namespace, so a reference to one that is missing would roll the first Pod
// into ContainerCreating. Where the Secret is missing and the strategy opts
// into insecureSkipTLSVerify, the storage goes without the caBundle and skips
// verification instead, as the strategy Pods of the other engines do when
// their optional CA mount comes up empty.
func psmdbResolveEndpointCA(ctx context.Context, c client.Reader, namespace string, s3 *strategyv1alpha1.MongoDBStorageS3) (*strategyv1alpha1.MongoDBStorageS3, string, error) {
	if s3.EndpointCASecretName == "" {
		return s3, "", nil
	}
	msg, err := psmdbEndpointCAMissing(ctx, c, namespace, s3.EndpointCASecretName)
	if err != nil || msg == "" {
		return s3, "", err
	}
	if !s3.InsecureSkipTLSVerify {
		return s3, msg, nil
	}
	skip := *s3
	skip.EndpointCASecretName = ""
	return &skip, "", nil
}

// psmdbEndpointCAMissing returns why the endpoint CA Secret cannot back the
// injected caBundle, or "" when it can.
func psmdbEndpointCAMissing(ctx context.Context, c client.Reader, namespace, name string) (string, error) {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("the S3 endpoint CA Secret %q (backupStorage.endpointCASecretName) does not exist in namespace %s; create it with the CA under %s before backing up", name, namespace, psmdbEndpointCAKey), nil
		}
		return "", err
	}
	if len(secret.Data[psmdbEndpointCAKey]) == 0 {
		return fmt.Sprintf("the S3 endpoint CA Secret %s/%s (backupStorage.endpointCASecretName) has no %s key", namespace, name, psmdbEndpointCAKey), nil
	}
	return "", nil
}

// psmdbBackupDeadlineExceeded reports whether enough wall-clock time elapsed
// since the BackupJob started that we should give up on a stuck operator
// backup. Returns false when StartedAt is nil so the first reconcile does not
// trip the gate.
func psmdbBackupDeadlineExceeded(startedAt *metav1.Time) bool {
	if startedAt == nil {
		return false
	}
	return time.Since(startedAt.Time) > psmdbDefaultBackupDeadline
}

// psmdbBackupTimedOut reports whether an in-progress operator backup should be
// failed on wall-clock. On the useSystemBucket flow a backup that has begun
// streaming (state=running) is exempt from the deadline: pbm keeps writing
// into the shared bucket after the driver gives up, and the BackupJob's
// terminal-phase guard means the artifact-creating branch never runs again, so
// failing it would strand an archive that no Backup object represents and no
// retention can reach (the operator CR carries no ownerRef either). A real
// dataset routinely outruns 30m, and a genuinely broken dump terminates
// through the operator's own error/rejected state, so it is left to finish up
// to psmdbRunningCeiling, past which the caller fails the job without
// cancelling the CR. On the legacy flow the deadline applies to `running` too:
// the archive is in the tenant's own bucket and is theirs to reclaim (no
// platform retention covers it), so nothing the platform owns is stranded, and
// the pre-existing contract failed the job on the deadline while leaving the
// operator CR alone. The deadline bounds the not-yet-`running` states ("",
// requested, waiting) on both flows: a backup the operator has not begun
// streaming can still be advanced later — a `waiting` backup runs when the slot
// frees, and `requested` is set as the operator dispatches — so the caller
// cancels the operator CR when this trips, rather than leaving it to run into
// the shared bucket after the BackupJob is already Failed.
func psmdbBackupTimedOut(state string, startedAt *metav1.Time, useSystemBucket bool) bool {
	if state == psmdbtypes.StateRunning && useSystemBucket {
		return startedAt != nil && time.Since(startedAt.Time) > psmdbRunningCeiling
	}
	return psmdbBackupDeadlineExceeded(startedAt)
}

// psmdbArtifactWindow bounds how long the driver keeps retrying to materialise
// the Backup object for a completed dump: psmdbLiveReadGrace after the operator
// marked the CR complete, or the backup deadline plus that grace after the job
// started when the operator recorded no completion time. It returns the window
// in force and whether it is spent.
func psmdbArtifactWindow(b *psmdbtypes.PerconaServerMongoDBBackup, startedAt *metav1.Time) (time.Duration, bool) {
	if b.Status.Completed != nil {
		return psmdbLiveReadGrace, time.Since(b.Status.Completed.Time) > psmdbLiveReadGrace
	}
	window := psmdbDefaultBackupDeadline + psmdbLiveReadGrace
	return window, startedAt != nil && time.Since(startedAt.Time) > window
}

// psmdbStorageEntrySettled reports whether the live storage entry already says
// what the driver is about to apply: present, and agreeing on every field the
// driver writes. A false answer means the apply that follows changes the
// entry, so the operator has something new to push into pbm before a CR may
// be minted against it. A field the entry lacks counts as its zero value, so
// an entry the operator rewrote without an empty region or a false flag is
// still settled, while a non-empty value the entry lacks is a change the apply
// adds. Fields the server adds on its own are ignored.
func psmdbStorageEntrySettled(raw runtime.RawExtension, s3 *strategyv1alpha1.MongoDBStorageS3) bool {
	if len(raw.Raw) == 0 {
		return false
	}
	var live map[string]interface{}
	if err := json.Unmarshal(raw.Raw, &live); err != nil {
		return false
	}
	desired, err := buildMongoDBSystemStorageEntry(s3)
	if err != nil {
		return false
	}
	typ, _ := desired["type"].(string)
	if live["type"] != typ {
		return false
	}
	liveCfg, _ := live[typ].(map[string]interface{})
	want := desired[typ].(map[string]interface{})
	for k, v := range want {
		got, ok := liveCfg[k]
		if !ok {
			if v != "" && v != false {
				return false
			}
			continue
		}
		if !reflect.DeepEqual(got, v) {
			return false
		}
	}
	// The apply omits these when the strategy leaves them unset; an entry
	// still carrying one is about to lose it.
	for _, k := range psmdbOptionalStorageKeys {
		if _, present := liveCfg[k]; present {
			if _, wanted := want[k]; !wanted {
				return false
			}
		}
	}
	return true
}

// psmdbPBMConfigApplied reports whether the operator has acted on the
// cluster's current spec.backup: its last reconcile saw this generation, and
// the PBMReady condition says pbm holds the config that reconcile pushed. An
// absent condition is not ready: at the pinned version the operator sets it
// the first time a backup config reaches pbm, so a cluster that never had one
// (the useSystemBucket render before its first injection) is exactly the case
// to wait on.
func psmdbPBMConfigApplied(cluster *psmdbtypes.PerconaServerMongoDB) bool {
	return cluster.Status.ObservedGeneration >= cluster.Generation &&
		psmdbConditionStatus(cluster, psmdbtypes.ConditionPBMReady) == "True"
}

// psmdbConditionStatus returns the status of the named cluster condition, or
// "Unknown" when the operator has not set it.
func psmdbConditionStatus(cluster *psmdbtypes.PerconaServerMongoDB, condType string) string {
	for _, c := range cluster.Status.Conditions {
		if c.Type == condType {
			return c.Status
		}
	}
	return "Unknown"
}

// psmdbClusterForMint reads the PerconaServerMongoDB the mint-time decisions
// are made on: from the apiserver when a dynamic client is configured, from
// the manager's cache otherwise.
func (r *BackupJobReconciler) psmdbClusterForMint(ctx context.Context, namespace, name string) (*psmdbtypes.PerconaServerMongoDB, error) {
	if r.Interface != nil {
		return psmdbClusterLive(ctx, r.Interface, namespace, name)
	}
	cluster := &psmdbtypes.PerconaServerMongoDB{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, cluster); err != nil {
		return nil, err
	}
	return cluster, nil
}

// requeueMongoDBBackupBehindCR names a wait on a job whose operator CR already
// exists (a read the artifact needs is failing), bounded by the running
// ceiling rather than the backup deadline: the dump is under way and nothing
// here may cancel it. Past the ceiling the job fails naming the CR, which is
// left in place as the handle to whatever pbm wrote.
func (r *BackupJobReconciler) requeueMongoDBBackupBehindCR(ctx context.Context, j *backupsv1alpha1.BackupJob, cr *psmdbtypes.PerconaServerMongoDBBackup, reason, message string) (ctrl.Result, error) {
	if j.Status.StartedAt != nil && time.Since(j.Status.StartedAt.Time) > psmdbRunningCeiling {
		return r.markBackupJobFailed(ctx, j, fmt.Sprintf(
			"%s for over %s after the job started; the operator backup %s is left in place, not cancelled", message, psmdbRunningCeiling, cr.Name))
	}
	return r.requeueMongoDBBackupWaiting(ctx, j, reason, fmt.Sprintf("%s (operator backup %s is under way and is left alone)", message, cr.Name))
}

// psmdbClusterGVR addresses PerconaServerMongoDB through the dynamic client for
// an uncached read of the cluster's current render (see reconcileMongoDB).
var psmdbClusterGVR = schema.GroupVersionResource{
	Group:    psmdbtypes.GroupVersion.Group,
	Version:  psmdbtypes.GroupVersion.Version,
	Resource: "perconaservermongodbs",
}

// psmdbClusterLive reads the PerconaServerMongoDB straight from the apiserver,
// bypassing the informer cache, and decodes the fields the driver reads.
func psmdbClusterLive(ctx context.Context, dyn dynamic.Interface, namespace, name string) (*psmdbtypes.PerconaServerMongoDB, error) {
	u, err := dyn.Resource(psmdbClusterGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	out := &psmdbtypes.PerconaServerMongoDB{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, err
	}
	return out, nil
}

// psmdbClusterHasLegacyRender reports whether the cluster still carries the
// scheduled tasks or the PITR stream the mongodb chart renders only without
// useSystemBucket: the mark of a release whose applied revision predates the
// flag, whatever the app CR's desired values say.
func psmdbClusterHasLegacyRender(cluster *psmdbtypes.PerconaServerMongoDB) bool {
	b := cluster.Spec.Backup
	return len(b.Tasks) > 0 || (b.PITR != nil && b.PITR.Enabled)
}

// psmdbStorageRaceRetries reads how many storage-race retries the BackupJob has
// spent; an absent or unparseable annotation counts as none.
func psmdbStorageRaceRetries(j *backupsv1alpha1.BackupJob) int {
	n, err := strconv.Atoi(j.Annotations[psmdbStorageRaceRetriesAnnotation])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// recordMongoDBStorageRaceRetry persists the retry count on the BackupJob's
// metadata. The patch response updates j in place, so the status write that
// follows in the same reconcile does not conflict on a stale resourceVersion.
func (r *BackupJobReconciler) recordMongoDBStorageRaceRetry(ctx context.Context, j *backupsv1alpha1.BackupJob, retries int) error {
	base := j.DeepCopy()
	if j.Annotations == nil {
		j.Annotations = map[string]string{}
	}
	j.Annotations[psmdbStorageRaceRetriesAnnotation] = strconv.Itoa(retries)
	return r.Patch(ctx, j, client.MergeFrom(base))
}

// psmdbErrorIsUnresolvedStorage reports whether a PerconaServerMongoDBBackup
// error is the operator failing to resolve the named storage — the message the
// v1.23.0 backup reconciler sets ("unable to get storage '<name>'") when it
// reads a cluster cache that has not yet observed the driver's storage
// injection. That is the residual half of the injection race, retryable rather
// than a tenant failure. The match is against upstream's wording at the
// operator version the chart pins (packages/apps/mongodb/templates/mongodb.yaml,
// spec.crVersion): a bump that rewords this error silently turns the retry
// off, so re-check pkg/controller/perconaservermongodbbackup/backup.go there.
func psmdbErrorIsUnresolvedStorage(errMsg, storageName string) bool {
	return strings.Contains(errMsg, "unable to get storage") && strings.Contains(errMsg, storageName)
}

// psmdbBackupLiveState reads the operator backup CR straight from the apiserver
// (bypassing the informer cache) and returns its status.state and the
// resourceVersion that state was read at, so a delete decided on the state can
// be pinned to it. It returns an error whenever the live state could not be
// established — the dynamic client is unset, the read failed (throttle, 403,
// removed CRD), or the object is gone — so the caller can tell "could not read"
// apart from a genuine empty state and never treat an unanswerable read as a
// not-started answer. A successful read of a CR that carries no status.state yet
// returns "" for the state.
func (r *BackupJobReconciler) psmdbBackupLiveState(ctx context.Context, namespace, name string) (state, resourceVersion string, err error) {
	if r.Interface == nil {
		return "", "", fmt.Errorf("dynamic client not configured")
	}
	u, err := r.Interface.Resource(psmdbBackupGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", err
	}
	state, _, _ = unstructured.NestedString(u.Object, "status", "state")
	return state, u.GetResourceVersion(), nil
}

// ensureMongoDBBackup creates a one-shot PerconaServerMongoDBBackup CR labelled
// with the BackupJob, or returns the existing one if a previous reconcile
// already created it. Idempotency relies on the OwningJob labels. ownArchive
// says the storage the CR names carries the platform bucket's coordinates, as
// the caller verified on the live cluster; only then does the CR get the prune
// finalizer that marks the archive as the platform's to delete.
func (r *BackupJobReconciler) ensureMongoDBBackup(ctx context.Context, j *backupsv1alpha1.BackupJob, clusterName, storageName string, rendered *strategyv1alpha1.MongoDBTemplate, ownArchive bool) (*psmdbtypes.PerconaServerMongoDBBackup, error) {
	existing, err := r.findMongoDBBackupForJob(ctx, j)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}

	obj := &psmdbtypes.PerconaServerMongoDBBackup{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:    j.Namespace,
			GenerateName: fmt.Sprintf("%s-", j.Name),
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      j.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: j.Namespace,
			},
		},
		Spec: psmdbtypes.PerconaServerMongoDBBackupSpec{
			ClusterName:     clusterName,
			StorageName:     storageName,
			Type:            psmdbBackupTypeOrDefault(rendered.Type),
			CompressionType: rendered.CompressionType,
		},
	}
	if rendered.CompressionLevel != nil {
		lvl := *rendered.CompressionLevel
		obj.Spec.CompressionLevel = &lvl
	}
	if ownArchive {
		// Own the archive's lifecycle on the shared bucket: the operator's
		// delete-backup finalizer prunes the pbm object from storage when this CR
		// is deleted, which is how the cleanup path reclaims cozy-backups when a
		// Backup is deleted. A legacy backup writes to the tenant's own bucket and is
		// left unfinalized, so cleanup reads it as unowned. That finalizer check
		// is only ever run against the one CR this function minted — cleanup
		// resolves it by the backup-name recorded in driverMetadata, never by
		// label or by scanning the namespace — so a task-minted CR that the
		// operator itself finalizes on the legacy flow (spec.backup.tasks with a
		// delete-from-storage retention) is never in scope and never mistaken for
		// ours.
		controllerutil.AddFinalizer(obj, psmdbDeleteBackupFinalizer)
	}

	if err := r.Create(ctx, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// findMongoDBBackupForJob returns the PerconaServerMongoDBBackup labelled with
// the BackupJob's OwningJob{Name,Namespace}, if any. Returns (nil, nil) when no
// match is found. See the MariaDB driver's findMariaDBBackupForJob for the
// duplicate-observation rationale (list race across replicas → pick [0]
// deterministically with a breadcrumb).
func (r *BackupJobReconciler) findMongoDBBackupForJob(ctx context.Context, j *backupsv1alpha1.BackupJob) (*psmdbtypes.PerconaServerMongoDBBackup, error) {
	list := &psmdbtypes.PerconaServerMongoDBBackupList{}
	if err := r.List(ctx, list,
		client.InNamespace(j.Namespace),
		client.MatchingLabels{
			backupsv1alpha1.OwningJobNameLabel:      j.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: j.Namespace,
		},
	); err != nil {
		return nil, err
	}
	// Skip CRs already being deleted. The storage-race retry deletes an errored
	// CR so a fresh one resolves against a caught-up cache, but the release-lock
	// finalizer keeps it briefly Terminating; treating that lingering CR as the
	// current one would re-observe the same error and requeue without ever
	// re-minting. The mint uses GenerateName, so a new CR never collides with the
	// Terminating one.
	live := make([]*psmdbtypes.PerconaServerMongoDBBackup, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			live = append(live, &list.Items[i])
		}
	}
	if len(live) == 0 {
		return nil, nil
	}
	if len(live) > 1 {
		names := make([]string, 0, len(live))
		for _, b := range live {
			names = append(names, b.Name)
		}
		getLogger(ctx).Debug("multiple PerconaServerMongoDBBackup CRs match BackupJob OwningJob labels; reusing first",
			"backupjob", j.Name, "namespace", j.Namespace, "matches", names, "picked", names[0])
	}
	return live[0], nil
}

// createMongoDBBackupArtifact materialises a Cozystack Backup resource carrying
// the metadata callers need to drive a future restore: the operator backup
// name/namespace, the S3 destination, and a snapshot of the storage descriptor
// (persisted in status.underlyingResources) so a restore can rebuild
// backupSource even once the operator-side Backup CR is reaped.
func (r *BackupJobReconciler) createMongoDBBackupArtifact(
	ctx context.Context,
	j *backupsv1alpha1.BackupJob,
	resolved *ResolvedBackupConfig,
	mdbBackup *psmdbtypes.PerconaServerMongoDBBackup,
	rendered *strategyv1alpha1.MongoDBTemplate,
	storageName string,
	useSystemBucket bool,
) (*backupsv1alpha1.Backup, error) {
	takenAt := metav1.Now()
	if mdbBackup.Status.Completed != nil && !mdbBackup.Status.Completed.IsZero() {
		takenAt = *mdbBackup.Status.Completed
	}

	driverMD := map[string]string{
		psmdbBackupNameKey:      mdbBackup.Name,
		psmdbBackupNamespaceKey: mdbBackup.Namespace,
	}
	if mdbBackup.Status.Destination != "" {
		driverMD[psmdbDestinationKey] = mdbBackup.Status.Destination
	}

	// The snapshot falls back to the injected storage when the operator echoed
	// none, and in a namespace without the CA Secret that was the skip-verify
	// one, not what the strategy renders.
	if useSystemBucket && rendered.S3 != nil && mdbBackup.Status.S3 == nil && mdbBackup.Status.Minio == nil {
		injected, _, err := psmdbResolveEndpointCA(ctx, r.Client, j.Namespace, rendered.S3)
		if err != nil {
			return nil, err
		}
		asInjected := *rendered
		asInjected.S3 = injected
		rendered = &asInjected
	}
	underlyingResources, err := marshalMongoDBBackupSnapshot(mdbBackup, rendered, storageName, resolved.Parameters, useSystemBucket)
	if err != nil {
		return nil, fmt.Errorf("encode source snapshot for Backup.status.underlyingResources: %w", err)
	}

	status := backupsv1alpha1.BackupStatus{
		Phase:               backupsv1alpha1.BackupPhaseReady,
		UnderlyingResources: underlyingResources,
	}
	if mdbBackup.Status.Destination != "" {
		status.Artifact = &backupsv1alpha1.BackupArtifact{URI: mdbBackup.Status.Destination}
	}

	backup := &backupsv1alpha1.Backup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      j.Name,
			Namespace: j.Namespace,
		},
		Spec: backupsv1alpha1.BackupSpec{
			ApplicationRef: j.Spec.ApplicationRef,
			StrategyRef:    resolved.StrategyRef,
			TakenAt:        takenAt,
			DriverMetadata: driverMD,
		},
		Status: status,
	}
	if j.Spec.PlanRef != nil {
		backup.Spec.PlanRef = j.Spec.PlanRef
	}
	if err := r.Create(ctx, backup); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
		existing := &backupsv1alpha1.Backup{}
		if getErr := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: backup.Name}, existing); getErr != nil {
			return nil, getErr
		}
		return existing, nil
	}
	return backup, nil
}

// cleanupMongoDBBackup prunes the pbm archive a system-bucket Backup wrote to
// the shared cozy-backups bucket when that Backup is deleted (by hand, or by
// whatever retention lands on the platform). Ownership is read from the delete-backup finalizer on the ONE
// operator CR named in driverMetadata (the one ensureMongoDBBackup minted for
// this Backup) — resolved by name, never by label or scan, so a task-minted CR
// the operator finalizes on the legacy flow is out of scope. ensureMongoDBBackup
// stamps that finalizer only on the useSystemBucket flow, so its presence on the
// named CR is the "the driver owns this archive" marker (and there is no separate
// driverMetadata flag that could disagree if the app's useSystemBucket flag
// flipped mid-backup). When the driver owns it, this deletes the operator CR and
// waits for the finalizer to remove the object before releasing the Cozystack
// Backup, so nothing is orphaned — the "own the artifact, wait for the delete"
// contract the Redis/Rabbitmq branches use. A legacy backup (no such finalizer)
// is left untouched, the pre-existing no-op contract for the operator-backed
// drivers.
//
// The wait has give-up conditions so a wedged operator does not, on its own,
// keep this driver holding the Backup in Terminating: the escape-hatch
// annotation (honoured before any apiserver read, so it still frees a Backup
// whose operator CR has become unreadable) and a going-away namespace (the psmdb
// delete-backup exec cannot run there) each make the driver strip its own
// finalizer and release, leaving the object to manual cleanup, or to a
// lifecycle rule on the bucket where the object store applies one. This bounds
// only what the driver contributes: a Get that fails with something other than
// NotFound/NoMatchError still requeues (below), and the psmdb operator's own
// release-lock finalizer keeps the CR Terminating while the operator is down,
// whatever the driver strips. A down operator in a live namespace is likewise
// not auto-released: the Backup stays Terminating as a visible signal until an
// operator recovers or the annotation is set.
func (r *BackupReconciler) cleanupMongoDBBackup(ctx context.Context, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	sourceBackupName := backup.Spec.DriverMetadata[psmdbBackupNameKey]
	if sourceBackupName == "" {
		// Nothing recorded to delete (Backup written before the name was tracked).
		return ctrl.Result{}, nil
	}

	// Escape hatch first, before any apiserver read: the Backup must be releasable
	// even when the operator CR cannot be read at all — its CRD removed, or the
	// verb revoked — which is exactly the situation someone sets it in. Mirrors
	// the Redis cleanup, which reads its skip annotation before it touches the
	// apiserver.
	if backup.Annotations[psmdbSkipArtifactCleanupAnnotation] == "true" {
		// No object in hand (this runs before any read); releaseMongoDBCleanup
		// does the best-effort fetch.
		return r.releaseMongoDBCleanup(ctx, backup, sourceBackupName, nil, "skip-artifact-cleanup annotation set")
	}

	// A legacy Backup owns nothing on the shared bucket, and before this driver
	// its cleanup was an unconditional no-op that no apiserver error could hold
	// up. The snapshot records the flow, so decide from it first: when it is our
	// kind and says legacy, release without reading the operator CR at all, so a
	// throttle or a revoked verb on a CR the driver does not own cannot pin the
	// Backup (or a namespace being torn down) in Terminating. A missing or
	// undecodable snapshot falls through to the read below, never the other way.
	if snap, serr := unmarshalMongoDBBackupSnapshot(backup.Status.UnderlyingResources); serr == nil && snap != nil && snap.Kind == psmdbBackupSnapshotKind && !snap.UseSystemBucket {
		return ctrl.Result{}, nil
	}

	live := &psmdbtypes.PerconaServerMongoDBBackup{}
	err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: sourceBackupName}, live)
	if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		// The operator CR is gone (a driver-owned archive was pruned with it, and
		// a legacy CR that is gone was nothing of ours), or its CRD is no longer
		// served (nothing to strip when the kind itself is unmapped). Release.
		// Classifying NoMatchError alongside NotFound matches the Job/Redis
		// cleanups.
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if !controllerutil.ContainsFinalizer(live, psmdbDeleteBackupFinalizer) {
		// Legacy backup: the driver never stamped the prune finalizer, so the
		// archive is the tenant's (its own bucket) and its lifecycle is not ours.
		return ctrl.Result{}, nil
	}

	terminating, nsErr := r.namespaceTerminating(ctx, backup.Namespace)
	if nsErr != nil {
		return ctrl.Result{}, nsErr
	}
	if terminating {
		// Hand down the object already read and confirmed owned above, so the
		// release strips its finalizer without a second Get that a transient
		// throttle/Forbidden could fold into "nothing of ours" — leaving the CR
		// finalized in a namespace being torn down, the exact wedge this prevents.
		return r.releaseMongoDBCleanup(ctx, backup, sourceBackupName, live, "namespace is terminating")
	}

	if live.DeletionTimestamp.IsZero() {
		if derr := r.Delete(ctx, live); derr != nil && !apierrors.IsNotFound(derr) {
			return ctrl.Result{}, derr
		}
	}
	// After the delete, so a CR that stays is never left marked; the operator
	// retries a prune that failed before this lands.
	if err := r.letPSMDBOperatorPruneBehindCA(ctx, live); err != nil {
		return ctrl.Result{}, err
	}
	// Requeue until the operator finalizer has removed the CR (and the archive
	// with it).
	getLogger(ctx).Debug("waiting for psmdb operator to prune system-bucket archive",
		"backup", backup.Name, "sourceBackup", sourceBackupName)
	return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
}

// letPSMDBOperatorPruneBehindCA marks the recorded minio storage of an archive
// behind a private CA as skipping verification, so the operator can prune it.
// The operator prunes from its own Pod, which mounts no caBundle. While the
// cluster exists it skips verification on that client itself, but once the
// cluster is gone it builds the client from the CR's status.minio alone and
// fails on x509, holding the Backup in Terminating.
// The backup agents, which do verify against the CA, never read this status.
func (r *BackupReconciler) letPSMDBOperatorPruneBehindCA(ctx context.Context, live *psmdbtypes.PerconaServerMongoDBBackup) error {
	m := live.Status.Minio
	if m == nil || !m.Secure || m.CABundle == nil || m.InsecureSkipTLSVerify {
		return nil
	}
	base := live.DeepCopy()
	live.Status.Minio.InsecureSkipTLSVerify = true
	if err := r.Status().Patch(ctx, live, client.MergeFrom(base)); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// releaseMongoDBCleanup lets the Cozystack Backup (and any enclosing namespace)
// finish deleting when the archive cannot be pruned in place. It only ever
// touches an operator CR the driver OWNS — one carrying the delete-backup
// finalizer: it strips that finalizer so the CR no longer blocks teardown and
// deletes it. A legacy CR (no finalizer) or one that cannot be read at all is
// left entirely intact, so the never-deleted contract for legacy backups holds
// even though the annotation reaches this path before the ownership check, and
// an unreadable CR still releases. The finalizer strip is best-effort — the
// release must proceed even against an unreachable CR — but a failed strip is
// surfaced (log + Event), because the CR then keeps the finalizer and can hold
// its namespace in Terminating, and the operator needs to know which one.
//
// `live` is the object the caller already read and confirmed owned; the
// terminating path passes it so the strip is not gated on a second Get whose
// transient failure would silently drop it. The annotation path passes nil (it
// runs before any read), and this does the best-effort fetch itself — an
// unreadable or unowned CR is then left intact and the Backup still releases.
func (r *BackupReconciler) releaseMongoDBCleanup(ctx context.Context, backup *backupsv1alpha1.Backup, sourceBackupName string, live *psmdbtypes.PerconaServerMongoDBBackup, reason string) (ctrl.Result, error) {
	logger := getLogger(ctx)
	if live == nil {
		fetched := &psmdbtypes.PerconaServerMongoDBBackup{}
		err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: sourceBackupName}, fetched)
		switch {
		case err != nil:
			// The CR could not be read (its CRD removed, the verb revoked, a
			// throttle). It may still carry the driver's delete-backup finalizer, so
			// the annotation releases the Backup regardless — but this is the same
			// class of leftover as a failed strip below, so surface which object may
			// be left finalized rather than a Debug line nobody sees.
			logger.Info("releasing MongoDB Backup; could not read the operator CR to strip its finalizer",
				"backup", backup.Name, "sourceBackup", sourceBackupName, "reason", reason, "error", err)
			if r.Recorder != nil {
				r.Recorder.Eventf(backup, corev1.EventTypeWarning, "FinalizerNotStripped",
					"released Backup but could not read PerconaServerMongoDBBackup %s to strip its delete-backup finalizer (%v); if it carries the finalizer it may hold its namespace in Terminating", sourceBackupName, err)
			}
			return ctrl.Result{}, nil
		case !controllerutil.ContainsFinalizer(fetched, psmdbDeleteBackupFinalizer):
			// Legacy backup (no delete-backup finalizer): genuinely not the
			// driver's, so leave the operator CR untouched and release quietly.
			logger.Debug("releasing MongoDB Backup; no driver-owned archive to prune",
				"backup", backup.Name, "sourceBackup", sourceBackupName, "reason", reason)
			return ctrl.Result{}, nil
		}
		live = fetched
	}

	base := live.DeepCopy()
	controllerutil.RemoveFinalizer(live, psmdbDeleteBackupFinalizer)
	if perr := r.Patch(ctx, live, client.MergeFrom(base)); perr != nil {
		// The release still proceeds (an unreachable CR must not wedge the
		// Backup), but the CR keeps the finalizer and can pin its namespace in
		// Terminating — surface which object so an operator can find it.
		logger.Info("released MongoDB Backup but could not strip the delete-backup finalizer; the operator CR may hold its namespace in Terminating",
			"backup", backup.Name, "sourceBackup", sourceBackupName, "reason", reason, "error", perr)
		if r.Recorder != nil {
			r.Recorder.Eventf(backup, corev1.EventTypeWarning, "FinalizerNotStripped",
				"released Backup but could not strip the delete-backup finalizer from PerconaServerMongoDBBackup %s (%v); it may keep the namespace in Terminating", sourceBackupName, perr)
		}
		return ctrl.Result{}, nil
	}
	if live.DeletionTimestamp.IsZero() {
		_ = r.Delete(ctx, live)
	}
	logger.Info("releasing MongoDB Backup, leaving its shared-bucket object for a lifecycle policy",
		"backup", backup.Name, "sourceBackup", sourceBackupName, "reason", reason)
	if r.Recorder != nil {
		r.Recorder.Eventf(backup, corev1.EventTypeWarning, "ArtifactNotDeleted",
			"left MongoDB archive in the bucket: %s", reason)
	}
	return ctrl.Result{}, nil
}

// ---------------------------------------------------------------------------
// RestoreJob path
// ---------------------------------------------------------------------------

func (r *RestoreJobReconciler) reconcileMongoDBRestore(ctx context.Context, restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup) (ctrl.Result, error) {
	logger := getLogger(ctx)
	logger.Debug("reconciling MongoDB restore", "restorejob", restoreJob.Name, "backup", backup.Name)

	if restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded ||
		restoreJob.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
		return ctrl.Result{}, nil
	}

	if err := validateMongoDBApplicationRef(backup.Spec.ApplicationRef); err != nil {
		return r.markRestoreJobFailed(ctx, restoreJob, err.Error())
	}

	// Validate the resolved target shape before any apiserver call.
	target := r.resolveMongoDBRestoreTarget(restoreJob, backup)
	if target.Kind != mongodbAppKind {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"target applicationRef.kind=%q is not supported by the MongoDB driver", target.Kind))
	}
	if target.APIGroup != "" && target.APIGroup != mongodbapp.GroupName {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
			"target applicationRef.apiGroup=%q is not supported by the MongoDB driver", target.APIGroup))
	}

	if restoreJob.Status.StartedAt == nil {
		fresh := &backupsv1alpha1.RestoreJob{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: restoreJob.Namespace, Name: restoreJob.Name}, fresh); err != nil {
			return ctrl.Result{}, err
		}
		if fresh.Status.StartedAt != nil {
			restoreJob.Status.StartedAt = fresh.Status.StartedAt
			if fresh.Status.Phase != "" {
				restoreJob.Status.Phase = fresh.Status.Phase
			}
		} else {
			base := fresh.DeepCopy()
			now := metav1.Now()
			fresh.Status.StartedAt = &now
			fresh.Status.Phase = backupsv1alpha1.RestoreJobPhaseRunning
			if err := r.Status().Patch(ctx, fresh, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
			restoreJob.Status.StartedAt = fresh.Status.StartedAt
			restoreJob.Status.Phase = fresh.Status.Phase
			return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
		}
	}

	// The operator runs whatever its CR said when it was created, so the checks
	// below that shape the restore apply only until then.
	existingRestore, err := r.findMongoDBRestoreForJob(ctx, restoreJob)
	if err != nil {
		return ctrl.Result{}, err
	}
	replayed := apimeta.IsStatusConditionTrue(restoreJob.Status.Conditions, psmdbRestoreCondReplayed)
	handedOver := existingRestore != nil || replayed

	// parseMongoDBRestoreOptions is intentionally permissive (event + log,
	// proceed with defaults) for a malformed blob, but a malformed recoveryTime
	// is load-bearing — restoring to the wrong point silently would be worse
	// than failing — so a bad recoveryTime fails terminally below.
	options, unknownKeys, err := parseMongoDBRestoreOptions(restoreJob.Spec.Options)
	if err != nil {
		// Falling back to defaults is safe for most malformed options, but not
		// when the blob carries a recoveryTime key: silently degrading a PITR
		// request to a plain snapshot restore is exactly the wrong-point restore
		// pitrSpec fails terminally to prevent. spec.options is free-form
		// runtime.RawExtension, so a non-string recoveryTime (e.g. {"recoveryTime":
		// 20260805}) passes admission yet fails the typed decode here — fail
		// terminally rather than restore to the snapshot and report Succeeded.
		// Once the operator has the restore, failing would only stop tracking it.
		if !handedOver && restoreOptionsCarryRecoveryTimeKey(restoreJob.Spec.Options) {
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
				"restoreJob.spec.options carries a recoveryTime but is malformed (%v); refusing to fall back to a plain snapshot restore, which would silently ignore the requested point-in-time", err))
		}
		logger.Info("malformed restoreJob.spec.options; falling back to defaults", "error", err)
		r.Recorder.Eventf(restoreJob, corev1.EventTypeWarning, "MalformedOptions",
			"spec.options is not valid JSON; falling back to defaults: %v", err)
	}
	// Warn (don't fail) on keys the MongoDB driver doesn't recognise: a typo
	// like "recoverytime" would otherwise be silently ignored and the restore
	// would run to the snapshot instead of the intended point. A Warning event
	// gives the tenant a breadcrumb without rejecting an otherwise-valid restore.
	for _, k := range unknownKeys {
		logger.Info("ignoring unknown restoreJob.spec.options key", "key", k, "known", mongodbKnownRestoreOptionKeys)
		r.Recorder.Eventf(restoreJob, corev1.EventTypeWarning, "UnknownRestoreOption",
			"spec.options.%s is not a recognised MongoDB restore option and was ignored (known: %s)",
			k, strings.Join(mongodbKnownRestoreOptionKeys, ", "))
	}
	pitr, perr := options.pitrSpec()
	if perr != nil && !handedOver {
		return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("invalid restoreJob.spec.options.recoveryTime: %v", perr))
	}

	// Resolve the backup source (destination + S3 config). Prefer the live
	// operator Backup CR's status (freshest), fall back to the snapshot
	// persisted on the Cozystack Backup so a reaped operator CR still restores.
	source, err := r.resolveMongoDBBackupSource(ctx, backup)
	if err != nil {
		// A read error on the live operator Backup CR is retryable (cache not
		// yet synced, apiserver hiccup); requeue rather than fail the
		// RestoreJob, matching the backup path's handling of the symmetric
		// read error. Only a genuinely unresolvable source (no destination)
		// is terminal.
		if errors.Is(err, errTransientRestoreSource) {
			return ctrl.Result{}, err
		}
		return r.markRestoreJobFailed(ctx, restoreJob, err.Error())
	}

	// Point-in-time recovery needs an oplog stream, which the useSystemBucket flow
	// never captures — the chart leaves spec.backup.pitr unset there (see
	// https://cozystack.io/docs/v1/operations/services/backup-classes/). Refuse a recoveryTime restore of a system-bucket backup
	// with a named error rather than hand the operator a PITR target it cannot
	// serve. Identify the flow from the flag recorded on the snapshot at backup
	// time, not from the resolved credentialsSecret: a BackupClass may name any
	// Secret, so the Secret name is only a proxy, while the snapshot flag is what
	// the backup actually ran on.
	if pitr != nil && !handedOver {
		snap, serr := unmarshalMongoDBBackupSnapshot(backup.Status.UnderlyingResources)
		if serr != nil {
			// Flow unknown: refuse rather than fall open. resolveMongoDBBackupSource
			// treats the same decode failure as fatal only on its snapshot-fallback
			// path and returns from the live-CR path first, so this is the one check
			// that still sees it while the operator CR is alive.
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
				"restoreJob.spec.options.recoveryTime is set, but the Backup snapshot cannot be decoded (%v), so the flow the backup was taken on is unknown; refusing point-in-time recovery rather than handing the operator a target it may not serve", serr))
		}
		if snap != nil && snap.UseSystemBucket {
			return r.markRestoreJobFailed(ctx, restoreJob,
				"restoreJob.spec.options.recoveryTime is set, but point-in-time recovery is not available for a backup taken on the useSystemBucket flow (no oplog is captured there); omit recoveryTime to restore the backup as taken. See https://cozystack.io/docs/v1/operations/services/backup-classes/.")
		}
	}

	// The operator Restore replays into a live cluster, so the target
	// PerconaServerMongoDB must exist (and, for the pbm agents to run the
	// restore, have backups enabled). Mirror the backup path's transient
	// handling and let the deadline guard a target that never shows up.
	targetPSMDBName := mongodbNameForApp(target.AppName)
	// Once handed over, the restore is judged by the cluster it went into, even
	// if the target was edited since.
	if existingRestore != nil {
		targetPSMDBName = existingRestore.Spec.ClusterName
	} else if cond := apimeta.FindStatusCondition(restoreJob.Status.Conditions, psmdbRestoreCondTarget); cond != nil {
		targetPSMDBName = cond.Message
	}
	targetCluster := &psmdbtypes.PerconaServerMongoDB{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: targetPSMDBName}, targetCluster); err != nil {
		if apierrors.IsNotFound(err) {
			deadline := options.effectiveRestoreDeadline()
			if restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline {
				return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
					"target psmdb.percona.com/PerconaServerMongoDB %s/%s not found within %s (deploy the target MongoDB application with backup.enabled=true before requesting the restore; override via spec.options.restoreTimeoutSeconds)",
					target.Namespace, targetPSMDBName, deadline))
			}
			return r.requeueMongoDBRestoreWaiting(ctx, restoreJob, "TargetPerconaServerMongoDBNotReady",
				fmt.Sprintf("waiting for target psmdb.percona.com/PerconaServerMongoDB %s/%s to exist", target.Namespace, targetPSMDBName))
		}
		return ctrl.Result{}, err
	}
	if !targetCluster.Spec.Backup.Enabled {
		deadline := options.effectiveRestoreDeadline()
		if restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline {
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
				"target psmdb.percona.com/PerconaServerMongoDB %s/%s has spec.backup.enabled=false within %s; the percona-backup-mongodb agents must run to restore (set backup.enabled=true on the target MongoDB application)",
				target.Namespace, targetPSMDBName, deadline))
		}
		return r.requeueMongoDBRestoreWaiting(ctx, restoreJob, "TargetPerconaServerMongoDBBackupsDisabled",
			fmt.Sprintf("waiting for target psmdb.percona.com/PerconaServerMongoDB %s/%s to enable backups", target.Namespace, targetPSMDBName))
	}

	// A latched replay has done its work. If its CR is deleted while the job
	// waits for the target, creating it again would replay the backup over what
	// the target took in since, so the wait goes on without it.
	if existingRestore == nil && replayed {
		return r.awaitMongoDBTargetReady(ctx, restoreJob, nil, targetCluster, options)
	}
	// Percona can fail the restore permanently if PBM has not reported its version yet.
	toCopy := target.AppName != backup.Spec.ApplicationRef.Name
	recoverInPlace := !toCopy && targetCluster.Status.State == psmdbtypes.StateError
	if existingRestore == nil && (targetCluster.Status.BackupVersion == "" || (targetCluster.Status.State != psmdbtypes.StateReady && !recoverInPlace)) {
		msg := fmt.Sprintf("target psmdb.percona.com/PerconaServerMongoDB %s/%s is not ready for restore (state=%q, backupVersion=%q); waiting for the database and its backup agents",
			target.Namespace, targetPSMDBName, targetCluster.Status.State, targetCluster.Status.BackupVersion)
		deadline := options.effectiveRestoreDeadline()
		if restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline {
			return r.markRestoreJobFailedReason(ctx, restoreJob, "TargetPerconaServerMongoDBNotReady", fmt.Sprintf("%s; not resolved within %s", msg, deadline))
		}
		return r.requeueMongoDBRestoreWaiting(ctx, restoreJob, "TargetPerconaServerMongoDBNotReady", msg)
	}

	// An in-place restore puts the cluster back as the backup has it, users
	// included. A to-copy restore must not, see mongodbToCopySelective. A
	// refusal comes before the target's storage is touched, so the target is
	// left as it was.
	var selective *psmdbtypes.SelectiveRestoreOpts
	if existingRestore == nil && toCopy {
		app := &mongodbapp.MongoDB{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: target.AppName}, app); err != nil {
			if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, err
			}
			return r.markRestoreJobFailedReason(ctx, restoreJob, mongodbReasonToCopyRefused, fmt.Sprintf(
				"target MongoDB application %s/%s not found. A to-copy restore copies the databases the target application declares under spec.databases, so it needs the application and not only its PerconaServerMongoDB",
				target.Namespace, target.AppName))
		}
		sharded := targetCluster.Spec.Sharding != nil && targetCluster.Spec.Sharding.Enabled
		if selective, err = mongodbToCopySelective(app, sharded, pitr != nil); err != nil {
			return r.markRestoreJobFailedReason(ctx, restoreJob, mongodbReasonToCopyRefused, err.Error())
		}
	}

	// A minio source reaches the agents whether or not the target's storage is
	// prepared below, so its version check cannot wait for that.
	if existingRestore == nil && source.Minio != nil {
		if msg := psmdbBackupAgentTooOldForMinio(targetCluster); msg != "" {
			deadline := options.effectiveRestoreDeadline()
			if restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline {
				return r.markRestoreJobFailedReason(ctx, restoreJob, psmdbReasonBackupAgentTooOld, fmt.Sprintf("%s; not resolved within %s", msg, deadline))
			}
			return r.requeueMongoDBRestoreWaiting(ctx, restoreJob, psmdbReasonBackupAgentTooOld, msg)
		}
	}

	if existingRestore == nil {
		reason, msg, err := r.ensureMongoDBRestoreTargetStorage(ctx, backup, source, targetCluster, target.AppName)
		deadline := options.effectiveRestoreDeadline()
		pastDeadline := restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline
		if err != nil {
			// Retried with backoff like any transient read or apply, but
			// one that recurs on every attempt must not keep the job
			// Running past its deadline.
			if pastDeadline {
				return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
					"failed to prepare the backup storage of psmdb.percona.com/PerconaServerMongoDB %s/%s within %s: %v",
					target.Namespace, targetPSMDBName, deadline, err))
			}
			return ctrl.Result{}, err
		}
		if reason == psmdbReasonEndpointUnsupported {
			return r.markRestoreJobFailedReason(ctx, restoreJob, reason, msg)
		}
		if reason != "" {
			if pastDeadline {
				return r.markRestoreJobFailedReason(ctx, restoreJob, reason, fmt.Sprintf("%s; not resolved within %s", msg, deadline))
			}
			return r.requeueMongoDBRestoreWaiting(ctx, restoreJob, reason, msg)
		}
	}

	// Re-point the restore at the TARGET cluster's own S3 credentials when a safe
	// swap applies. On the legacy flow the backupSource carries the SOURCE
	// release's -s3-creds Secret, which is deleted together with the source app —
	// exactly the disaster-recovery case backups exist for — so a restore into a
	// fresh, differently-named target must not depend on it. mongodbRestoreCreden-
	// tialsSecret encodes the cross-flow guards (skip when the source already
	// names the projected cozy-backups-creds; adopt a target credential only on
	// the same bucket as the archive); it is unit-tested across the four flow
	// combinations.
	if sourceBucket, sourceCred := psmdbSourceStorage(source); sourceCred != nil {
		if cred := mongodbRestoreCredentialsSecret(source, targetCluster); cred != "" && cred != *sourceCred {
			logger.Debug("re-pointing MongoDB restore credentials at target cluster storage",
				"restorejob", restoreJob.Name, "from", *sourceCred, "to", cred)
			*sourceCred = cred
		}
		// The reference must resolve before the operator sees it. After an app opts
		// into useSystemBucket the chart prunes the legacy <release>-s3-creds while
		// older Backups still name it, and with no same-bucket target credential to
		// adopt the restore would reach the operator naming a Secret that is gone
		// and die on a pbm-level message. Like the other preconditions here (target
		// absent, backups disabled) this waits until the restore deadline and only
		// then fails — the Secret can be re-created. It is a hand-over check: once
		// the operator restore exists the reference is the operator's, and a Secret
		// pruned mid-replay is its error to report, not grounds to mark a restore
		// still in progress Failed.
		if *sourceCred != "" {
			if existingRestore == nil {
				if err := r.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: *sourceCred}, &corev1.Secret{}); err != nil {
					if !apierrors.IsNotFound(err) {
						return ctrl.Result{}, err
					}
					msg := fmt.Sprintf(
						"credentialsSecret %q for bucket %q does not exist in namespace %s (a release's <release>-s3-creds goes away with the release, or when it opts into useSystemBucket); re-create a Secret by that name holding credentials for that bucket, or restore into a target whose storage declares that bucket",
						*sourceCred, sourceBucket, target.Namespace)
					deadline := options.effectiveRestoreDeadline()
					if restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline {
						return r.markRestoreJobFailedReason(ctx, restoreJob, "RestoreCredentialsMissing", fmt.Sprintf("%s; not resolved within %s", msg, deadline))
					}
					return r.requeueMongoDBRestoreWaiting(ctx, restoreJob, "RestoreCredentialsMissing", msg)
				}
			}
		}
	}

	// The restore found above is the one followed. Looking it up again could
	// miss it if it was deleted since, and then create a restore without the
	// selective options, which were checked only for a new one.
	mdbRestore := existingRestore
	if mdbRestore == nil {
		if mdbRestore, err = r.ensureMongoDBRestore(ctx, restoreJob, targetPSMDBName, source, pitr, selective); err != nil {
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf("failed to ensure psmdb.percona.com/PerconaServerMongoDBRestore: %v", err))
		}
	}

	switch state := mdbRestore.Status.State; state {
	case psmdbtypes.StateReady:
		return r.awaitMongoDBTargetReady(ctx, restoreJob, mdbRestore, targetCluster, options)

	case psmdbtypes.StateError, psmdbtypes.StateRejected:
		message := mdbRestore.Status.Error
		if message == "" {
			message = fmt.Sprintf("psmdb.percona.com/PerconaServerMongoDBRestore %s/%s reported state=%s", mdbRestore.Namespace, mdbRestore.Name, state)
		}
		return r.markRestoreJobFailed(ctx, restoreJob, message)

	default:
		deadline := options.effectiveRestoreDeadline()
		if restoreJob.Status.StartedAt != nil && time.Since(restoreJob.Status.StartedAt.Time) > deadline {
			detail := "no state observed"
			if state != "" {
				detail = fmt.Sprintf("state=%s", state)
			}
			return r.markRestoreJobFailed(ctx, restoreJob, fmt.Sprintf(
				"psmdb.percona.com/PerconaServerMongoDBRestore did not complete within %s (%s; override via spec.options.restoreTimeoutSeconds)",
				deadline, detail))
		}
		return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
	}
}

// ensureMongoDBRestoreTargetStorage gives a restore of a platform-bucket backup
// the same storage entry the target's own BackupJob would inject, and reports a
// wait reason and message until the operator has acted on it; "" means the
// restore may be created. pbm-agent reads the archive with the trust store of
// its own Pod, and the operator mounts an endpoint CA there only for a storage
// on the cluster's spec carrying it, so a target that has never run a BackupJob
// cannot verify a private-CA endpoint otherwise. The gates mirror the backup
// path: only a target whose app opted into useSystemBucket and whose cluster
// no longer carries the chart's own tasks or pitr is touched, so an
// application's own bucket storage is never written over, and a restore of a
// backup from such a bucket is left exactly as before.
func (r *RestoreJobReconciler) ensureMongoDBRestoreTargetStorage(ctx context.Context, backup *backupsv1alpha1.Backup, source *psmdbtypes.BackupSource, cluster *psmdbtypes.PerconaServerMongoDB, targetAppName string) (reason, message string, err error) {
	snap, _ := unmarshalMongoDBBackupSnapshot(backup.Status.UnderlyingResources)
	if !(snap != nil && snap.UseSystemBucket) && source.Minio == nil {
		return "", "", nil
	}
	app := &mongodbapp.MongoDB{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: targetAppName}, app); err != nil {
		if apierrors.IsNotFound(err) {
			// Nothing says the target opted into the system bucket; the to-copy
			// checks name a missing application on their own.
			return "", "", nil
		}
		return "", "", err
	}
	if !app.Spec.Backup.UseSystemBucket {
		return "", "", r.psmdbRestoreSourceWithoutTargetCA(ctx, backup, source, app)
	}
	// The cached cluster can lag a re-render that brought the chart's tasks
	// back, and the apply below would then force-own the storage they name.
	if r.Interface != nil {
		if cluster, err = psmdbClusterLive(ctx, r.Interface, cluster.Namespace, cluster.Name); err != nil {
			return "", "", err
		}
	}
	if psmdbClusterHasLegacyRender(cluster) {
		return "", "", r.psmdbRestoreSourceWithoutTargetCA(ctx, backup, source, app)
	}
	strategy := &strategyv1alpha1.MongoDB{}
	if err := r.Get(ctx, client.ObjectKey{Name: backup.Spec.StrategyRef.Name}, strategy); err != nil {
		if apierrors.IsNotFound(err) {
			// A strategy removed or renamed since the backup cannot say what
			// to inject, and waiting for it would fail a restore the recorded
			// backupSource can still serve. Restore without injection: a
			// target that has backed up already carries the storage, and one
			// behind a private CA that has not fails in pbm, as before
			// injection existed.
			return "", "", nil
		}
		return "", "", err
	}
	var parameters map[string]string
	if snap != nil {
		parameters = snap.Parameters
	}
	rendered, err := renderMongoDBTemplate(strategy.Spec.Template, app, parameters)
	if err != nil {
		return "MongoDBStrategyNotReady", fmt.Sprintf("failed to template MongoDB strategy: %v", err), nil
	}
	if rendered.S3 == nil {
		return "", "", nil
	}
	if _, _, err := psmdbMinioEndpoint(rendered.S3.EndpointURL); err != nil {
		return psmdbReasonEndpointUnsupported, psmdbEndpointUnsupportedMessage(strategy.Name, err), nil
	}
	injectS3, msg, err := psmdbResolveEndpointCA(ctx, r.Client, cluster.Namespace, rendered.S3)
	if err != nil {
		return "", "", err
	}
	if msg != "" {
		return "EndpointCASecretMissing", msg, nil
	}
	if msg := psmdbBackupAgentTooOldForMinio(cluster); msg != "" {
		return psmdbReasonBackupAgentTooOld, msg, nil
	}
	if err := psmdbRestoreSourceTrust(source, injectS3); err != nil {
		return "", "", err
	}
	storageName := psmdbStorageNameOrDefault(rendered.StorageName)
	settled := psmdbStorageEntrySettled(cluster.Spec.Backup.Storages[storageName], injectS3)
	injected, err := applyMongoDBSystemStorage(ctx, r.Client, cluster.Namespace, cluster.Name, storageName, injectS3)
	if err != nil {
		return "", "", err
	}
	if !settled {
		return "PerconaServerMongoDBStorageInjected",
			fmt.Sprintf("injected storage %q into the target so its backup agents trust the S3 endpoint; waiting for the cluster to reflect it before starting the restore", storageName), nil
	}
	if !psmdbPBMConfigApplied(injected) {
		return "PerconaServerMongoDBPBMConfigPending",
			fmt.Sprintf("waiting for the operator to push spec.backup into pbm (observedGeneration %d of %d, %s %s) before starting the restore",
				injected.Status.ObservedGeneration, injected.Generation, psmdbtypes.ConditionPBMReady, psmdbConditionStatus(injected, psmdbtypes.ConditionPBMReady)), nil
	}
	return "", "", nil
}

// psmdbRestoreSourceWithoutTargetCA lets a minio source recorded with a CA be
// read by a target that gets no injected storage, and so mounts no endpoint
// CA, where the strategy opts into insecureSkipTLSVerify. Without the opt-in
// the source keeps what the backup recorded.
func (r *RestoreJobReconciler) psmdbRestoreSourceWithoutTargetCA(ctx context.Context, backup *backupsv1alpha1.Backup, source *psmdbtypes.BackupSource, app *mongodbapp.MongoDB) error {
	if source.Minio == nil || source.Minio.CABundle == nil {
		return nil
	}
	strategy := &strategyv1alpha1.MongoDB{}
	if err := r.Get(ctx, client.ObjectKey{Name: backup.Spec.StrategyRef.Name}, strategy); err != nil {
		return client.IgnoreNotFound(err)
	}
	var parameters map[string]string
	if snap, _ := unmarshalMongoDBBackupSnapshot(backup.Status.UnderlyingResources); snap != nil {
		parameters = snap.Parameters
	}
	rendered, err := renderMongoDBTemplate(strategy.Spec.Template, app, parameters)
	if err != nil || rendered.S3 == nil || !rendered.S3.InsecureSkipTLSVerify {
		return nil
	}
	if _, _, err := psmdbMinioEndpoint(rendered.S3.EndpointURL); err != nil {
		return nil
	}
	skip := *rendered.S3
	skip.EndpointCASecretName = ""
	return psmdbRestoreSourceTrust(source, &skip)
}

// psmdbRestoreSourceTrust gives a minio restore source on the strategy's
// endpoint the trust the target namespace resolves to now rather than the one
// the backup recorded: the agents reading it trust only the CA mounted from
// the target's storage, so a CA recorded at backup time whose Secret is gone
// since would fail verification even with insecureSkipTLSVerify set.
func psmdbRestoreSourceTrust(source *psmdbtypes.BackupSource, s3 *strategyv1alpha1.MongoDBStorageS3) error {
	if source.Minio == nil {
		return nil
	}
	st, err := psmdbSystemMinioStorage(s3)
	if err != nil {
		return err
	}
	if source.Minio.EndpointURL != st.EndpointURL {
		return nil
	}
	source.Minio.CABundle = st.CABundle
	source.Minio.InsecureSkipTLSVerify = st.InsecureSkipTLSVerify
	return nil
}

// requeueMongoDBRestoreWaiting records a transient Ready=False condition on the
// RestoreJob and requeues.
func (r *RestoreJobReconciler) requeueMongoDBRestoreWaiting(ctx context.Context, rj *backupsv1alpha1.RestoreJob, reason, message string) (ctrl.Result, error) {
	apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
		Type:    "Ready",
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
	if err := r.Status().Update(ctx, rj); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: psmdbPollInterval}, nil
}

// awaitMongoDBTargetReady finishes a restore the operator reports ready. That
// verdict covers pbm's replay alone. A logical restore that replaced the
// target's system users reaches it too, while the operator, which logs in with
// the target's users Secret, has lost the cluster it just restored. So the
// RestoreJob also requires an authenticated health check started after replay.
//
// The first call latches the replay on the RestoreJob, with what the operator
// restore did, and every later call reads that latch alone. mdbRestore is nil
// once the operator CR is gone after the latch.
func (r *RestoreJobReconciler) awaitMongoDBTargetReady(ctx context.Context, rj *backupsv1alpha1.RestoreJob, mdbRestore *psmdbtypes.PerconaServerMongoDBRestore, cluster *psmdbtypes.PerconaServerMongoDB, options MongoDBRestoreOptions) (ctrl.Result, error) {
	clusterRef := fmt.Sprintf("psmdb.percona.com/PerconaServerMongoDB %s/%s", cluster.Namespace, cluster.Name)
	state := cluster.Status.State
	if state == "" {
		state = "unset"
	}

	if !apimeta.IsStatusConditionTrue(rj.Status.Conditions, psmdbRestoreCondReplayed) {
		reason, note := psmdbReasonFullReplayed, ""
		if mdbRestore.Spec.Selective != nil {
			reason, note = psmdbReasonSelectiveReplayed, mongodbRestoredDatabasesNote(mdbRestore.Spec.Selective)
		}
		apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
			Type:    psmdbRestoreCondReplayed,
			Status:  metav1.ConditionTrue,
			Reason:  reason,
			Message: fmt.Sprintf("psmdb.percona.com/PerconaServerMongoDBRestore %s/%s completed%s", mdbRestore.Namespace, mdbRestore.Name, note),
		})
		apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
			Type:    psmdbRestoreCondTarget,
			Status:  metav1.ConditionTrue,
			Reason:  reason,
			Message: mdbRestore.Spec.ClusterName,
		})
		// Saved before anything below can fail. Unsaved, a retry would set a
		// new transition time and move the grace window, and a deleted operator
		// restore would no longer read as replayed.
		if err := r.Status().Update(ctx, rj); err != nil {
			return ctrl.Result{}, err
		}
	}
	replayed := apimeta.FindStatusCondition(rj.Status.Conditions, psmdbRestoreCondReplayed)

	deadline := options.effectiveRestoreDeadline()
	expires := replayed.LastTransitionTime.Add(psmdbRestoreTargetGrace)
	if rj.Status.StartedAt != nil && rj.Status.StartedAt.Add(deadline).After(expires) {
		expires = rj.Status.StartedAt.Add(deadline)
	}
	if time.Now().After(expires) {
		return r.markRestoreJobFailedReason(ctx, rj, psmdbReasonTargetNotReady,
			mongodbTargetNotReadyMessage(replayed.Message, clusterRef, cluster, replayed.Reason == psmdbReasonSelectiveReplayed, deadline))
	}
	check, err := r.ensureMongoDBHealthCheck(ctx, rj, cluster, time.Until(expires))
	if err != nil {
		return ctrl.Result{}, err
	}
	if jobConditionState(check) == batchv1.JobFailed {
		return r.markRestoreJobFailedReason(ctx, rj, psmdbReasonTargetNotReady, "MongoDB post-restore health check failed: "+jobFailureMessage(check))
	}
	if jobConditionState(check) == batchv1.JobComplete && cluster.Status.State == psmdbtypes.StateReady {
		now := metav1.Now()
		rj.Status.CompletedAt = &now
		rj.Status.Phase = backupsv1alpha1.RestoreJobPhaseSucceeded
		apimeta.SetStatusCondition(&rj.Status.Conditions, metav1.Condition{
			Type:    "Ready",
			Status:  metav1.ConditionTrue,
			Reason:  "RestoreCompleted",
			Message: fmt.Sprintf("%s, and %s reports ready with a successful authenticated health check", replayed.Message, clusterRef),
		})
		if err := r.Status().Update(ctx, rj); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	return r.requeueMongoDBRestoreWaiting(ctx, rj, psmdbReasonWaitingForTarget, fmt.Sprintf(
		"%s, waiting for %s and its authenticated health check (state now %s)", replayed.Message, clusterRef, state))
}

// mongodbRestoredDatabasesNote names what a selective restore copied.
func mongodbRestoredDatabasesNote(selective *psmdbtypes.SelectiveRestoreOpts) string {
	dbs := make([]string, 0, len(selective.Namespaces))
	for _, ns := range selective.Namespaces {
		dbs = append(dbs, strings.TrimSuffix(ns, ".*"))
	}
	return fmt.Sprintf(", it copied the databases %s and kept the target's own users", strings.Join(dbs, ", "))
}

// mongodbTargetNotReadyMessage names what most likely keeps a target down after
// a restore the operator called done. A full restore replays the backup's
// system users, which match the target's users Secret only while the target is
// the cluster the backup was taken from and that Secret has not changed since.
func mongodbTargetNotReadyMessage(replayed, clusterRef string, cluster *psmdbtypes.PerconaServerMongoDB, selective bool, deadline time.Duration) string {
	state := cluster.Status.State
	if state == "" {
		state = "unset"
	}
	detail := "state " + state
	if cluster.Status.Message != "" {
		detail += ", operator message " + strconv.Quote(cluster.Status.Message)
	}
	cause := "The restore replayed the backup's system users, so the likely cause is that they no longer match the target's users Secret and the operator cannot authenticate to the cluster. That happens when the backup predates a change of that Secret, for example when the application was deleted and created again under the same name"
	if selective {
		cause = "The restore left the target's users as they were, so look at the operator message and at the target's mongod pods"
	}
	return fmt.Sprintf("%s, but %s did not pass the post-restore readiness check before the restore deadline of %s, which spec.options.restoreTimeoutSeconds overrides (%s). %s",
		replayed, clusterRef, deadline, detail, cause)
}

// errTransientRestoreSource marks a backup-source resolution failure that a
// retry can clear — an API read error (cache not yet synced, apiserver hiccup)
// on the live operator Backup CR — as opposed to a terminal one (no restorable
// destination). The RestoreJob reconciler requeues on it rather than failing
// the job, mirroring the backup path, which requeues the symmetric live-CR read
// error (return ctrl.Result{}, err) instead of failing the BackupJob.
var errTransientRestoreSource = errors.New("transient backup-source resolution error")

// resolveMongoDBBackupSource builds the restore backupSource from the freshest
// available source: the live operator Backup CR's status when it still exists,
// otherwise the snapshot persisted on the Cozystack Backup at backup time.
// Fails terminally when neither yields a destination — without one there is
// nothing to restore from. A transient read error on the live Backup CR is
// wrapped in errTransientRestoreSource so the caller can requeue instead.
func (r *RestoreJobReconciler) resolveMongoDBBackupSource(ctx context.Context, backup *backupsv1alpha1.Backup) (*psmdbtypes.BackupSource, error) {
	// Snapshot persisted at backup time. Decoded up front so the live path can
	// backfill a storage block the operator status omits. The pinned psmdb
	// operator (v1.23.0) always echoes the storage, as status.s3 or status.minio
	// after its type, once a backup reaches a destination, so on that operator
	// the live path already carries coordinates and this backfill is a defensive
	// guard —
	// an operator that reported a bare destination would otherwise strand a
	// system-bucket restore, whose target has no chart-declared storage to
	// resolve from (injection runs only on the BackupJob path). It keeps the
	// snapshot the single fallback source, matching the reaped-CR path below.
	snap, snapErr := unmarshalMongoDBBackupSnapshot(backup.Status.UnderlyingResources)

	// Live operator Backup CR (same namespace as the Cozystack Backup).
	sourceBackupName := backup.Spec.DriverMetadata[psmdbBackupNameKey]
	if sourceBackupName != "" {
		live := &psmdbtypes.PerconaServerMongoDBBackup{}
		err := r.Get(ctx, types.NamespacedName{Namespace: backup.Namespace, Name: sourceBackupName}, live)
		if err == nil {
			if live.Status.Destination != "" {
				src := &psmdbtypes.BackupSource{
					Type:        psmdbBackupTypeOrDefault(live.Status.Type),
					Destination: live.Status.Destination,
					StorageName: live.Status.StorageName,
				}
				setMongoDBSourceStorage(src, live.Status.S3, live.Status.Minio)
				if src.S3 == nil && src.Minio == nil && snap != nil {
					setMongoDBSourceStorage(src, snap.S3, snap.Minio)
					if src.StorageName == "" {
						src.StorageName = snap.StorageName
					}
				}
				return src, nil
			}
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: get source PerconaServerMongoDBBackup %s/%s: %v", errTransientRestoreSource, backup.Namespace, sourceBackupName, err)
		}
	}

	// Snapshot fallback (operator CR reaped or never reported a destination).
	if snapErr != nil {
		return nil, fmt.Errorf("decode Backup snapshot: %v", snapErr)
	}
	destination := backup.Spec.DriverMetadata[psmdbDestinationKey]
	if snap != nil && snap.Destination != "" {
		destination = snap.Destination
	}
	if destination == "" {
		return nil, fmt.Errorf(
			"no restorable destination for the Backup (the operator PerconaServerMongoDBBackup was reaped and no snapshot destination is persisted); re-run the BackupJob")
	}
	src := &psmdbtypes.BackupSource{
		Type:        psmdbtypes.BackupTypeLogical,
		Destination: destination,
	}
	if snap != nil {
		if snap.Type != "" {
			src.Type = snap.Type
		}
		src.StorageName = snap.StorageName
		setMongoDBSourceStorage(src, snap.S3, snap.Minio)
	}
	return src, nil
}

// setMongoDBSourceStorage copies the storage block a backup was taken on into
// a restore backupSource. A backup carries one of the two, after the storage
// type it ran on: s3 before the driver injected minio, minio since. Minio is
// preferred should both appear, and the other is dropped, because the operator
// reads an s3 block first and would otherwise ignore the minio caBundle.
func setMongoDBSourceStorage(src *psmdbtypes.BackupSource, s3 *psmdbtypes.BackupStorageS3, minio *psmdbtypes.BackupStorageMinio) {
	if minio != nil {
		src.Minio, src.S3 = minio.DeepCopy(), nil
		return
	}
	src.S3, src.Minio = s3.DeepCopy(), nil
}

// findMongoDBRestoreForJob returns the PerconaServerMongoDBRestore this
// RestoreJob created, or (nil, nil) when none exists. The labels carry only the
// name, and an earlier RestoreJob of that name leaves its operator restore
// behind, so the UID decides. One created before the UID was recorded counts if
// it is not older than the RestoreJob.
// Read live: missed in the cache, the restore would be created a second time.
func (r *RestoreJobReconciler) findMongoDBRestoreForJob(ctx context.Context, rj *backupsv1alpha1.RestoreJob) (*psmdbtypes.PerconaServerMongoDBRestore, error) {
	list := &psmdbtypes.PerconaServerMongoDBRestoreList{}
	if err := r.apiReader().List(ctx, list,
		client.InNamespace(rj.Namespace),
		client.MatchingLabels{
			backupsv1alpha1.OwningJobNameLabel:      rj.Name,
			backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
		},
	); err != nil {
		return nil, err
	}
	for i := range list.Items {
		item := &list.Items[i]
		uid, recorded := item.Annotations[psmdbRestoreJobUIDAnnotation]
		if recorded && uid == string(rj.UID) || !recorded && !item.CreationTimestamp.Before(&rj.CreationTimestamp) {
			return item, nil
		}
	}
	return nil, nil
}

// ensureMongoDBRestore creates a PerconaServerMongoDBRestore CR labelled with
// the RestoreJob, or returns the existing one if a previous reconcile already
// created it.
func (r *RestoreJobReconciler) ensureMongoDBRestore(ctx context.Context, rj *backupsv1alpha1.RestoreJob, targetClusterName string, source *psmdbtypes.BackupSource, pitr *psmdbtypes.PITRSpec, selective *psmdbtypes.SelectiveRestoreOpts) (*psmdbtypes.PerconaServerMongoDBRestore, error) {
	if existing, err := r.findMongoDBRestoreForJob(ctx, rj); err != nil || existing != nil {
		return existing, err
	}

	obj := &psmdbtypes.PerconaServerMongoDBRestore{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:    rj.Namespace,
			GenerateName: fmt.Sprintf("%s-", rj.Name),
			Labels: map[string]string{
				backupsv1alpha1.OwningJobNameLabel:      rj.Name,
				backupsv1alpha1.OwningJobNamespaceLabel: rj.Namespace,
			},
			Annotations: map[string]string{psmdbRestoreJobUIDAnnotation: string(rj.UID)},
		},
		Spec: psmdbtypes.PerconaServerMongoDBRestoreSpec{
			ClusterName:  targetClusterName,
			BackupSource: source,
			PITR:         pitr,
			Selective:    selective,
		},
	}
	if err := r.Create(ctx, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// mongodbRestoreTarget captures the resolved target for a MongoDB restore.
// In-place and to-copy both create a PerconaServerMongoDBRestore CR pointing
// (via clusterName) at the named target cluster, and differ only in what it
// takes from the backup (see mongodbToCopySelective). Callers infer the mode
// from AppName != backup.Spec.ApplicationRef.Name.
type mongodbRestoreTarget struct {
	Namespace string
	AppName   string
	Kind      string
	APIGroup  string
}

func (r *RestoreJobReconciler) resolveMongoDBRestoreTarget(restoreJob *backupsv1alpha1.RestoreJob, backup *backupsv1alpha1.Backup) mongodbRestoreTarget {
	t := mongodbRestoreTarget{
		Namespace: backup.Namespace,
		AppName:   backup.Spec.ApplicationRef.Name,
		Kind:      backup.Spec.ApplicationRef.Kind,
	}
	if backup.Spec.ApplicationRef.APIGroup != nil {
		t.APIGroup = *backup.Spec.ApplicationRef.APIGroup
	}
	if restoreJob.Spec.TargetApplicationRef != nil {
		if restoreJob.Spec.TargetApplicationRef.Name != "" {
			t.AppName = restoreJob.Spec.TargetApplicationRef.Name
		}
		if restoreJob.Spec.TargetApplicationRef.Kind != "" {
			t.Kind = restoreJob.Spec.TargetApplicationRef.Kind
		}
		if restoreJob.Spec.TargetApplicationRef.APIGroup != nil {
			t.APIGroup = *restoreJob.Spec.TargetApplicationRef.APIGroup
		}
	}
	return t
}

// mongodbReasonToCopyRefused is the Ready reason of a to-copy restore refused
// before anything reached the operator, so the target is left as it was.
const mongodbReasonToCopyRefused = "ToCopyRestoreRefused"

// mongodbReservedDatabases belong to the cluster itself. The pbm CLI refuses
// them in --ns, but the operator passes spec.selective to the agents without
// that check, so the driver makes it.
var mongodbReservedDatabases = []string{"admin", "config", "local"}

// mongodbToCopySelective returns the selective restore a to-copy restore runs.
// A full logical restore replays the source cluster's admin.system.users into
// the target, after which neither the operator nor the target's own users
// Secrets authenticate to it. Copying the source's users Secret over instead
// would hand one application's credentials to another. So the target keeps
// its users, withUsersAndRoles stays false, and only the databases the target
// application declares are restored, the ones its users hold roles on. A
// target that declares none is refused, since restoring nothing and restoring
// the source's users are both wrong.
func mongodbToCopySelective(app *mongodbapp.MongoDB, sharded, pitr bool) (*psmdbtypes.SelectiveRestoreOpts, error) {
	ref := app.Namespace + "/" + app.Name
	var declared map[string]json.RawMessage
	if app.Spec.Databases != nil && len(app.Spec.Databases.Raw) > 0 {
		if err := json.Unmarshal(app.Spec.Databases.Raw, &declared); err != nil {
			return nil, fmt.Errorf("spec.databases of MongoDB application %s is not a map keyed by database name (%v)", ref, err)
		}
	}
	if len(declared) == 0 {
		return nil, fmt.Errorf("a to-copy restore keeps the users of MongoDB application %s and copies only the databases it declares under spec.databases, and it declares none. Declare every database to copy there, with an empty roles map if no user needs it yet (spec.databases.<name>.roles: {}), and create the RestoreJob again", ref)
	}
	names := make([]string, 0, len(declared))
	for name := range declared {
		names = append(names, name)
	}
	sort.Strings(names)
	namespaces := make([]string, 0, len(names))
	for _, name := range names {
		// "*" would make the selection "*.*", which percona-backup-mongodb reads as
		// a full restore, users included. MongoDB itself limits a database name to
		// 63 bytes. The chart makes the same check on bootstrap.databases.
		if name == "" || len(name) > 63 || strings.ContainsAny(name, `/\. "$*`) || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			return nil, fmt.Errorf("spec.databases of MongoDB application %s has %q, which is not a database name. A name cannot be empty, longer than 63 bytes, or contain whitespace, control characters or any of / \\ . \" $ *", ref, name)
		}
		if slices.Contains(mongodbReservedDatabases, name) {
			return nil, fmt.Errorf("spec.databases of MongoDB application %s lists %q. The admin, config and local databases belong to the cluster and are not restored selectively, remove it from the target to copy the rest", ref, name)
		}
		namespaces = append(namespaces, name+".*")
	}
	if pitr && sharded {
		return nil, fmt.Errorf("MongoDB application %s is sharded, and percona-backup-mongodb restores selected databases to a point in time on replica sets only. Omit recoveryTime to copy the backup as taken", ref)
	}
	return &psmdbtypes.SelectiveRestoreOpts{WithUsersAndRoles: false, Namespaces: namespaces}, nil
}

// ---------------------------------------------------------------------------
// Snapshot persisted on Cozystack Backup.status.underlyingResources
// ---------------------------------------------------------------------------

// mongodbBackupSnapshot is the MongoDB-specific payload persisted in
// Backup.status.underlyingResources at backup time. It carries the S3
// destination and storage descriptor read back from the operator Backup status
// so the restore path can rebuild backupSource even after the operator-side
// PerconaServerMongoDBBackup CR is reaped.
//
// SECRET-HANDLING CONTRACT (plaintext-readable to anyone with read access to
// backups.cozystack.io/Backups):
//
//   - S3/Minio carry only Secret NAMES (CredentialsSecret, and the caBundle
//     Secret key reference) plus non-secret coordinates (bucket, endpoint,
//     prefix, region) — the psmdb storage shape has no field for a raw
//     credential, so the snapshot can never contain an access key. The operator dereferences CredentialsSecret at restore time
//     against the apiserver's Secret cache in the restore namespace.
//   - Parameters lands here verbatim from BackupClassStrategy.parameters.
//     Callers MUST NOT put credentials in Parameters.
type mongodbBackupSnapshot struct {
	Kind        string                      `json:"kind"`
	APIVersion  string                      `json:"apiVersion"`
	Destination string                      `json:"destination,omitempty"`
	Type        string                      `json:"type,omitempty"`
	StorageName string                      `json:"storageName,omitempty"`
	S3          *psmdbtypes.BackupStorageS3 `json:"s3,omitempty"`
	// Minio replaces S3 for a backup taken on the minio storage the driver
	// injects; a snapshot carries at most one of the two.
	Minio      *psmdbtypes.BackupStorageMinio `json:"minio,omitempty"`
	Parameters map[string]string              `json:"parameters,omitempty"`
	// UseSystemBucket records the flow the backup was taken on, so the restore
	// path can identify a system-bucket backup directly rather than inferring it
	// from the resolved credentialsSecret name (which a BackupClass may set to
	// anything). Point-in-time recovery is refused on this flow.
	UseSystemBucket bool `json:"useSystemBucket,omitempty"`
}

func marshalMongoDBBackupSnapshot(mdbBackup *psmdbtypes.PerconaServerMongoDBBackup, rendered *strategyv1alpha1.MongoDBTemplate, storageName string, parameters map[string]string, useSystemBucket bool) (*runtime.RawExtension, error) {
	snap := mongodbBackupSnapshot{
		Kind:            psmdbBackupSnapshotKind,
		APIVersion:      psmdbBackupSnapshotAPIVersion,
		Destination:     mdbBackup.Status.Destination,
		Type:            psmdbBackupTypeOrDefault(rendered.Type),
		StorageName:     storageName,
		S3:              mdbBackup.Status.S3.DeepCopy(),
		Minio:           mdbBackup.Status.Minio.DeepCopy(),
		Parameters:      parameters,
		UseSystemBucket: useSystemBucket,
	}
	if snap.Minio != nil {
		snap.S3 = nil
	}
	// On the useSystemBucket flow the driver injected the storage, so fall back
	// to those coordinates when the operator's status echo is empty - the
	// restore path rebuilds backupSource from this snapshot and needs the
	// endpoint + credentialsSecret (cozy-backups-creds) to be present. Gated on
	// the flow the CR was minted on (the caller reads it off the CR's own
	// finalizer, so a flag flipped mid-dump does not change it), not on
	// rendered.S3 alone: the coordinates now live on the shared cozy-default
	// strategy, so rendered.S3 is non-nil for a legacy app too, and recording
	// the platform bucket for an archive written to the tenant's own bucket
	// would send restore to the wrong place.
	if useSystemBucket && snap.S3 == nil && snap.Minio == nil && rendered.S3 != nil {
		st, err := psmdbSystemMinioStorage(rendered.S3)
		if err != nil {
			return nil, err
		}
		snap.Minio = st
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	return &runtime.RawExtension{Raw: raw}, nil
}

func unmarshalMongoDBBackupSnapshot(raw *runtime.RawExtension) (*mongodbBackupSnapshot, error) {
	if raw == nil || len(raw.Raw) == 0 {
		return nil, nil
	}
	var snap mongodbBackupSnapshot
	if err := json.Unmarshal(raw.Raw, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// renderMongoDBTemplate templates the strategy template against a context
// containing the live application object and the BackupClass parameters.
func renderMongoDBTemplate(t strategyv1alpha1.MongoDBTemplate, app *mongodbapp.MongoDB, parameters map[string]string) (*strategyv1alpha1.MongoDBTemplate, error) {
	appAsMap, err := toJSONMapMongoDB(app)
	if err != nil {
		return nil, fmt.Errorf("encode application for templating: %w", err)
	}
	templateContext := map[string]any{
		"Application": appAsMap,
		"Parameters":  parameters,
	}
	return template.Template(&t, templateContext)
}

// toJSONMapMongoDB converts a typed object to a generic map via JSON tags so
// user-authored go-templates address fields by their JSON names (e.g.
// .Application.metadata.name). Mirrors the MariaDB controller's helper; scoped
// here to avoid cross-strategy import.
func toJSONMapMongoDB(obj any) (map[string]any, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// getMongoDBApp fetches the apps.cozystack.io MongoDB instance via the shared
// typed client. The MongoDB scheme is registered in main.go so the
// controller-runtime cache serves it directly.
func (r *BackupJobReconciler) getMongoDBApp(ctx context.Context, namespace, name string) (*mongodbapp.MongoDB, error) {
	app := &mongodbapp.MongoDB{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, app); err != nil {
		return nil, err
	}
	return app, nil
}

// MongoDBRestoreOptions is the typed shape of RestoreJob.Spec.Options for the
// MongoDB driver. The option surface is kept uniform with the CNPG strategy
// (CNPGRestoreOptions): point-in-time recovery is expressed as a single
// RFC3339 recoveryTime string, and restoreTimeoutSeconds caps the wait.
type MongoDBRestoreOptions struct {
	// RecoveryTime is an optional RFC3339 timestamp for point-in-time recovery,
	// mirroring the CNPG strategy's spec.options.recoveryTime. When set, the
	// driver maps it onto the psmdb Restore's pitr {type: date, date} (converted
	// to the operator's "YYYY-MM-DD HH:MM:SS" UTC format). Empty restores the
	// backup snapshot as taken (no oplog replay) — note this differs from CNPG,
	// whose empty recoveryTime replays WAL to the latest archived point; a psmdb
	// logical backup is already a consistent snapshot, so "restore this backup"
	// is the safe, always-available default here.
	// +optional
	RecoveryTime string `json:"recoveryTime,omitempty"`

	// RestoreTimeoutSeconds caps the time the driver waits for the
	// PerconaServerMongoDBRestore to terminate before it marks the RestoreJob
	// Failed. Zero or unset falls back to psmdbDefaultRestoreDeadline. Same knob
	// and semantics as the CNPG strategy.
	// +optional
	RestoreTimeoutSeconds int64 `json:"restoreTimeoutSeconds,omitempty"`
}

// mongodbKnownRestoreOptionKeys enumerates the JSON keys parseMongoDBRestoreOptions
// recognises. Any other key in spec.options is surfaced as a Warning event
// (see reconcileMongoDBRestore) so a typo like "recoverytime" is not silently
// dropped. Keep in sync with the MongoDBRestoreOptions json tags.
var mongodbKnownRestoreOptionKeys = []string{"recoveryTime", "restoreTimeoutSeconds"}

// parseMongoDBRestoreOptions decodes RestoreJob.Spec.Options into the typed
// shape and additionally reports any keys the driver does not recognise. The
// typed decode stays permissive (unknown keys are ignored, not rejected), so
// the returned options are always usable; the unknownKeys slice lets the caller
// warn without failing. A malformed blob returns the zero options + a decode
// error the caller surfaces as an event. Mirrors parseCNPGRestoreOptions, plus
// the unknown-key detection.
func parseMongoDBRestoreOptions(opts *runtime.RawExtension) (MongoDBRestoreOptions, []string, error) {
	var out MongoDBRestoreOptions
	if opts == nil || len(opts.Raw) == 0 {
		return out, nil, nil
	}
	if err := json.Unmarshal(opts.Raw, &out); err != nil {
		return MongoDBRestoreOptions{}, nil, fmt.Errorf("decode restoreJob.spec.options: %w", err)
	}
	// Second pass into a generic map to diff keys against the known set. Done
	// separately from the typed decode so the options stay usable even when an
	// unknown key is present.
	unknown := unknownJSONKeys(opts.Raw, mongodbKnownRestoreOptionKeys)
	return out, unknown, nil
}

// restoreOptionsCarryRecoveryTimeKey reports whether spec.options parses as a
// JSON object with a "recoveryTime" key present, regardless of that value's
// type. The caller uses it to decide whether a typed-decode failure is
// load-bearing (a malformed recoveryTime must fail terminally) or benign (a
// malformed unrelated field can fall back to defaults). A blob that is not a
// JSON object at all returns false — there is no recoveryTime to honour, so the
// permissive fall-back applies.
func restoreOptionsCarryRecoveryTimeKey(opts *runtime.RawExtension) bool {
	if opts == nil || len(opts.Raw) == 0 {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(opts.Raw, &obj); err != nil {
		return false
	}
	for key := range obj {
		// encoding/json matches field names in any letter case.
		if strings.EqualFold(key, "recoveryTime") {
			return true
		}
	}
	return false
}

// unknownJSONKeys returns the top-level object keys in raw that are not in
// known. Returns nil when raw is not a JSON object (a malformed blob is handled
// by the typed decode's error path, not here).
func unknownJSONKeys(raw []byte, known []string) []string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	knownSet := make(map[string]struct{}, len(known))
	for _, k := range known {
		knownSet[k] = struct{}{}
	}
	var out []string
	for k := range obj {
		if _, ok := knownSet[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (o MongoDBRestoreOptions) effectiveRestoreDeadline() time.Duration {
	if o.RestoreTimeoutSeconds > 0 {
		return time.Duration(o.RestoreTimeoutSeconds) * time.Second
	}
	return psmdbDefaultRestoreDeadline
}

// pitrSpec translates the RFC3339 recoveryTime into the operator restore's
// pitr {type: date, date} shape, converting to psmdb's "YYYY-MM-DD HH:MM:SS"
// UTC format (the operator CRD's XValidation regex). Returns (nil, nil) when no
// recoveryTime is requested (plain snapshot restore). A recoveryTime that does
// not parse as RFC3339 is a terminal error — a silent wrong-point restore is
// worse than failing.
func (o MongoDBRestoreOptions) pitrSpec() (*psmdbtypes.PITRSpec, error) {
	if o.RecoveryTime == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, o.RecoveryTime)
	if err != nil {
		return nil, fmt.Errorf("recoveryTime %q is not a valid RFC3339 timestamp: %w", o.RecoveryTime, err)
	}
	return &psmdbtypes.PITRSpec{Type: "date", Date: t.UTC().Format("2006-01-02 15:04:05")}, nil
}
