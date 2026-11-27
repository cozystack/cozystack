# Cozystack Backups – Core API & Contracts (Draft)

## 1. Overview

Cozystack’s backup subsystem provides a generic, composable way to back up and restore managed applications:

* Every **application instance** can have one or more **backup plans**.
* Backups are stored in configurable **storage locations**.
* The mechanics of *how* a backup/restore is performed are delegated to **strategy drivers**, each implementing driver-specific **BackupStrategy** CRDs.

The core API:

* Orchestrates **when** backups happen and **where** they’re stored.
* Tracks **what** backups exist and their status.
* Defines contracts with drivers via shared resources (`BackupJob`, `Backup`, `RestoreJob`).

It does **not** implement the backup logic itself.

This document covers only the **core** API and its contracts with drivers, not driver implementations.

### Where the drivers live

This repository holds the core API and its controller only. The strategy drivers, their CRDs (API group `strategy.backups.cozystack.io`), the platform-managed defaults (the `cozy-backups` bucket, the `cozy-default` class, the default Strategy objects and the `cozy-backups-creds` projection) and the tests of each driver are in [cozystack/backup-strategies](https://github.com/cozystack/backup-strategies), one chart per strategy kind. Its [design document](https://github.com/cozystack/backup-strategies/blob/main/docs/design.md) covers packaging and the upgrade from the single strategy controller this repository used to ship.

The core controller imports no driver and names no strategy or application kind. Everything it shares with a driver is in this API group and in the `pkg/backups` Go package, which a driver in another module imports.

---

## 2. Goals and non-goals

### Goals

* Provide a **stable core API** for:

  * Declaring **backup plans** per application.
  * Configuring **storage targets** (S3, in-cluster bucket, etc.).
  * Tracking **backup artifacts**.
  * Initiating and tracking **restores**.
* Allow multiple **strategy drivers** to plug in, each supporting specific kinds of applications and strategies.
* Let application/product authors implement backup for their kinds by:

  * Creating **Plan** objects referencing a **driver-specific strategy**.
  * Not having to write a backup engine themselves.

### Non-goals

* Implement backup logic for any specific application or storage backend.
* Define the internal structure of driver-specific strategy CRDs.
* Handle tenant-facing UI/UX (that’s built on top of these APIs).

---

## 3. Architecture

High-level components:

* **Core backups controller(s)** (Cozystack-owned):

  * Group: `backups.cozystack.io`
  * Own:

    * `Plan`
    * `BackupJob`
    * `Backup`
    * `RestoreJob`
  * Responsibilities:

    * Schedule backups based on `Plan`.
    * Create `BackupJob` objects when due.
    * Provide stable contracts for drivers to:

      * Perform backups and create `Backup`s.
      * Perform restores based on `Backup`s.

* **Strategy drivers** (pluggable, possibly third-party):

  * Their own API groups, e.g. `jobdriver.backups.cozystack.io`.
  * Own **strategy CRDs** (e.g. `JobBackupStrategy`).
  * Implement controllers that:

    * Watch `BackupJob` / `RestoreJob`.
    * Match runs whose `strategyRef` GVK they support.
    * Execute backup/restore logic.
    * Create and update `Backup` and run statuses.

Strategy drivers and core communicate entirely via Kubernetes objects; there are no webhook/HTTP calls between them.

* **Storage drivers** (pluggable, possibly third-party):

  * **TBD**

---

## 4. Core API resources

### 4.1 Plan

**Group/Kind**
`backups.cozystack.io/v1alpha1, Kind=Plan`

**Purpose**
Describe **when**, **how**, and **where** to back up a specific managed application.

**Key fields (spec)**

```go
type PlanSpec struct {
    // Application to back up.
    // If apiGroup is not specified, it defaults to "apps.cozystack.io".
    ApplicationRef corev1.TypedLocalObjectReference `json:"applicationRef"`

    // BackupClassName references a BackupClass that contains strategy and other parameters (e.g. storage reference).
    // The BackupClass will be resolved to determine the appropriate strategy and parameters
    // based on the ApplicationRef.
    BackupClassName string `json:"backupClassName"`

    // When backups should run.
    Schedule PlanSchedule `json:"schedule"`

    // What happens to a due run while a run of this Plan is unfinished:
    // Allow (the default) or Forbid, as for a CronJob.
    ConcurrencyPolicy PlanConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`
}
```

`PlanSchedule` (initially) supports only cron:

```go
type PlanScheduleType string

const (
    PlanScheduleTypeEmpty PlanScheduleType = ""
    PlanScheduleTypeCron  PlanScheduleType = "cron"
)
```

```go
type PlanSchedule struct {
    // Type is the schedule type. Currently only "cron" is supported.
    // Defaults to "cron".
    Type PlanScheduleType `json:"type,omitempty"`

    // Cron expression (required for cron type).
    Cron string `json:"cron,omitempty"`
}
```

**Plan reconciliation contract**

Core Plan controller:

1. **Read schedule** from `spec.schedule` and `status.lastScheduleTime`, which the controller keeps as a `CronJob` keeps its own: every tick up to it is settled. A `Plan` without it, new or from before it existed, starts from the beginning of the current starting window, and a `Plan` whose spec changed since its conditions were set, judged by their `observedGeneration`, starts no earlier than that: ticks of an edited schedule before the window, and ticks that fell while the schedule did not parse, were never due. A tick of the new schedule still inside the window may start late, as with a `CronJob`, and a held tick it no longer yields is dropped without a report.
2. **Decide every tick** after that up to now, in order:

   * A tick under whose run name a `BackupJob` exists, whoever created it, is started, and supersedes earlier held ticks. A tick with no run counts as superseded when a run of the `Plan` was created inside its starting window, so a start whose record was lost is not taken for a skip.
   * A tick with no run that reached its starting deadline, 300 seconds after it, is skipped: a run held behind a `BackupJob` that never finished, one that could not be created, and one no pass reached in time. Before deciding a skip the controller lists the `BackupJob`s from the API server, so a run its cache has not seen is not reported as skipped.
   * Of the ticks still inside their starting window, the newest starts unless a run holds them, and the older ones are superseded by it, as with a `CronJob`. Under `concurrencyPolicy: Forbid` a run holds them when it is a `BackupJob` the `Plan` controls that has not reached `Succeeded` or `Failed` and was created less than 24 hours ago, so a run its driver never ends costs at most a day of backups; before starting a run the controller lists the `BackupJob`s from the API server, so a run its cache has not seen yet still holds the tick. Under `Allow`, the default, nothing holds them. A held tick starts late if the controller observes nothing holding it before its deadline. A pass decides at most 10000 ticks; one that stops there, after a long outage or behind a report that keeps failing, still takes the ticks of the current starting window on their own, so neither holds back the due run.

3. **Act**, before recording anything: create the started run, a `BackupJob` in the same namespace with a controller `ownerReference` to the `Plan` (only `BackupJob`s the `Plan` controls hold its schedule), and a Warning `RunSkipped` event about the `Plan` for the skips:

   * `spec.planRef.name = plan.Name`
   * `spec.applicationRef = plan.spec.applicationRef` (normalized with default apiGroup if not specified)
   * `spec.backupClassName = plan.spec.backupClassName`

   Skips behind one `BackupJob` share one event, named after the `Plan` and that `BackupJob`'s UID, so while the API server keeps it later skips and retries add no other; skips behind none that follow one another in a pass share one event named after the first of them. The skip names the `BackupJob` only if it was created before the tick's deadline. A run or an event that exists already counts as created, so a retry repeats nothing. One that cannot be created is retried within 30 seconds rather than under the controller's error backoff, which would outgrow the starting deadline; the reports after a failed one wait for it, since a retry may attribute their ticks differently. A report the API server refuses for good, as invalid or forbidden, is dropped.
4. **Record** in one status update `lastScheduleTime`, moved past the ticks the pass settled: up to the first skip whose event could not be created, then the started tick if its run was created. The conditions go in the same update, each with the `observedGeneration` it was set for:

   * `RunHeld`, under `Forbid`, is True with reason `PreviousRunActive`, naming the run that holds the due tick, while a tick is held, and with reason `RunSkipped` from a skip behind a `BackupJob` until that `BackupJob` finishes, is deleted, reaches 24 hours or a later run starts; it is removed otherwise.
   * `Ready` is False with the reason of `RunHeld` while it is True, with `RunNotCreated` in a pass that fails to create the due run, with `InvalidSchedule` when the schedule does not parse, and with `NoScheduledRun` when it parses but has no tick to come; True with `Scheduled` otherwise.

**Note:** The `BackupJob` controller resolves the `BackupClass` to determine the appropriate strategy and parameters, based on the `ApplicationRef`. The strategy template is processed with a context containing the `Application` object and `Parameters` from the `BackupClass`.

The Plan controller does **not**:

* Execute backups itself.
* Modify driver resources or `Backup` objects.
* Touch `BackupJob.spec` after creation.

---

### 4.2 BackupClass

**Group/Kind**
`backups.cozystack.io/v1alpha1, Kind=BackupClass`

**Purpose**
Define a class of backup configurations that encapsulate strategy and parameters per application type. `BackupClass` is a cluster-scoped resource that allows admins to configure backup strategies and parameters in a reusable way.

**Key fields (spec)**

```go
type BackupClassSpec struct {
    // Strategies is a list of backup strategies, each matching a specific application type.
    Strategies []BackupClassStrategy `json:"strategies"`
}

type BackupClassStrategy struct {
    // StrategyRef references the driver-specific BackupStrategy (e.g., Velero).
    StrategyRef corev1.TypedLocalObjectReference `json:"strategyRef"`

    // Application specifies which application types this strategy applies to.
    // If apiGroup is not specified, it defaults to "apps.cozystack.io".
    Application ApplicationSelector `json:"application"`

    // Parameters holds strategy-specific parameters, like storage reference.
    // Common parameters include:
    // - backupStorageLocationName: Name of Velero BackupStorageLocation
    // +optional
    Parameters map[string]string `json:"parameters,omitempty"`
}

type ApplicationSelector struct {
    // APIGroup is the API group of the application.
    // If not specified, defaults to "apps.cozystack.io".
    // +optional
    APIGroup *string `json:"apiGroup,omitempty"`

    // Kind is the kind of the application (e.g., VirtualMachine, MariaDB).
    Kind string `json:"kind"`
}
```

**BackupClass resolution**

`backups.ResolveBackupClass` (`pkg/backups`) is the one implementation, used by the core controller and by every driver:

1. It collects the parts of the class: the `BackupClass` named by `backupClassName`, if it exists, then every `BackupClass` labelled `backups.cozystack.io/class=<backupClassName>`, in name order. The labelled objects are the class's fragments. A class may consist of fragments alone; when there is no part at all the class is not found.
2. It normalizes `ApplicationRef.apiGroup` (defaults to `"apps.cozystack.io"` if not specified) and returns the `StrategyRef` and `Parameters` of the first binding, across the parts in that order, whose `ApplicationSelector` matches the application's group and kind.
3. When no part binds the kind it returns `ErrNoMatchingStrategy`.

Fragments let each package ship the binding for its own application kind: a class that lists every application in one object can only be owned by a package that names them all. A fragment is an ordinary `BackupClass` and can also be named directly; lists of classes offered to users leave fragments out.

Strategy templates (e.g., Velero's `backupTemplate.spec`) are processed with a context containing:

* `Application`: The application object being backed up.
* `Parameters`: The parameters from the matched `BackupClassStrategy`.

**Parameters**

* Parameters are passed via `Parameters` in the `BackupClass` (e.g., `backupStorageLocationName` for Velero).
* The driver uses these parameters to resolve the actual resources (e.g., Velero's `BackupStorageLocation` CRD).

---

### 4.3 BackupJob

**Group/Kind**
`backups.cozystack.io/v1alpha1, Kind=BackupJob`

**Purpose**
Represent a single **execution** of a backup operation, typically created when a `Plan` fires or when a user triggers an ad-hoc backup.

**Key fields (spec)**

```go
type BackupJobSpec struct {
    // Plan that triggered this run, if any.
    PlanRef *corev1.LocalObjectReference `json:"planRef,omitempty"`

    // Application to back up.
    // If apiGroup is not specified, it defaults to "apps.cozystack.io".
    ApplicationRef corev1.TypedLocalObjectReference `json:"applicationRef"`

    // BackupClassName references a BackupClass that contains strategy and related parameters
    // The BackupClass will be resolved to determine the appropriate strategy and parameters
    // based on the ApplicationRef.
    BackupClassName string `json:"backupClassName"`
}
```

**Key fields (status)**

```go
type BackupJobStatus struct {
    Phase       BackupJobPhase         `json:"phase,omitempty"`
    BackupRef   *corev1.LocalObjectReference `json:"backupRef,omitempty"`
    StartedAt   *metav1.Time           `json:"startedAt,omitempty"`
    CompletedAt *metav1.Time           `json:"completedAt,omitempty"`
    Message     string                 `json:"message,omitempty"`
    Conditions  []metav1.Condition     `json:"conditions,omitempty"`
}
```

`BackupJobPhase` is one of: `Pending`, `Running`, `Succeeded`, `Failed`.

**BackupJob contract with drivers**

* Core **creates** `BackupJob` and must treat `spec` as immutable afterwards.
* Each driver controller:

  * Watches `BackupJob`.
  * Resolves the `BackupClass` referenced by `spec.backupClassName`.
  * Matches the `ApplicationRef` against strategies in the `BackupClass` to find the appropriate strategy.
  * Reconciles runs where the resolved strategy's `apiGroup/kind` matches its **strategy type(s)**.
* Driver responsibilities:

  1. On first reconcile:

     * Set `status.startedAt` if unset.
     * Set `status.phase = Running`.
  2. Resolve inputs:

     * Resolve `BackupClass` from `spec.backupClassName`.
     * Match `ApplicationRef` against `BackupClass` strategies to get `StrategyRef` and `Parameters`.
     * Read `Strategy` (driver-owned CRD) from `StrategyRef`.
     * Read `Application` from `ApplicationRef`.
     * Extract parameters from `Parameters` (e.g., `backupStorageLocationName` for Velero).
     * Process strategy template with context: `Application` object and `Parameters` from `BackupClass`.
  3. Execute backup logic (implementation-specific).
  4. On success:

     * Create a `Backup` resource (see below).
     * Set `status.backupRef` to the created `Backup`.
     * Set `status.completedAt`.
     * Set `status.phase = Succeeded`.
  5. On failure:

     * Set `status.completedAt`.
     * Set `status.phase = Failed`.
     * Set `status.message` and conditions.

Drivers must **not** modify `BackupJob.spec` or delete `BackupJob` themselves.

**Jobs without a driver**

Several drivers watch the same `BackupJob` objects, so a driver acts only on a job whose resolved strategy has its group and kind and writes nothing to any other. The jobs no driver can attribute to itself are settled by the core controller's dispatcher, which never touches a job whose `status.startedAt` is set:

| Situation | Outcome |
| --- | --- |
| The class and its fragments do not exist | `Ready=False`, reason `BackupClassNotFound`; retried |
| The class binds no strategy to the application kind | the job is failed |
| The API server does not serve the strategy kind | `Ready=False`, reason `DriverNotInstalled`; the job is failed 30 minutes after its creation |

A driver ships the CRD of its strategy kind, so an unserved kind means the driver is not installed. A served kind whose driver is not running leaves the job waiting. The dispatcher treats a `RestoreJob` the same way, through the strategy reference of its `Backup`, and fails a `RestoreJob` whose `Backup` does not exist.

---

### 4.4 Backup

**Group/Kind**
`backups.cozystack.io/v1alpha1, Kind=Backup`

**Purpose**
Represent a single **backup artifact** for a given application, decoupled from a particular run. usable as a stable, listable “thing you can restore from”.

**Key fields (spec)**

```go
type BackupSpec struct {
    ApplicationRef corev1.TypedLocalObjectReference `json:"applicationRef"`
    PlanRef        *corev1.LocalObjectReference     `json:"planRef,omitempty"`
    StrategyRef    corev1.TypedLocalObjectReference `json:"strategyRef"`
    TakenAt        metav1.Time                      `json:"takenAt"`
    DriverMetadata map[string]string                `json:"driverMetadata,omitempty"`
}
```

**Note:** Parameters are not stored directly in `Backup`. Instead, they are resolved from `BackupClass` parameters when the backup was created. The storage location is managed by the driver (e.g., Velero's `BackupStorageLocation`) and referenced via parameters in the `BackupClass`.

**Key fields (status)**

```go
type BackupStatus struct {
    Phase      BackupPhase       `json:"phase,omitempty"` // Pending, Ready, Failed, etc.
    Artifact   *BackupArtifact   `json:"artifact,omitempty"`
    Conditions []metav1.Condition `json:"conditions,omitempty"`
}
```

`BackupArtifact` describes the artifact (URI, size, checksum).

**Backup contract with drivers**

* On successful completion of a `BackupJob`, the **driver**:

  * Creates a `Backup` in the same namespace (typically owned by the `BackupJob`).
  * Populates `spec` fields with:

    * The application reference.
    * The strategy reference (resolved from `BackupClass` during `BackupJob` execution).
    * `takenAt`.
    * Optional `driverMetadata`.
  * Sets `status` with:

    * `phase = Ready` (or equivalent when fully usable).
    * `artifact` describing the stored object.
* Core:

  * Treats `Backup` spec as mostly immutable and opaque.
  * Uses it to:

    * List backups for a given application/plan.
    * Anchor `RestoreJob` operations.
    * Implement higher-level policies (retention) if needed.

**Note:** Parameters are resolved from `BackupClass` when the `BackupJob` is created. The driver uses these parameters to determine where to store backups. The storage location itself is managed by the driver (e.g., Velero's `BackupStorageLocation` CRD) and is not directly referenced in the `Backup` resource. When restoring, the driver resolves the storage location from the original `BackupClass` parameters or from the driver's own metadata.

---

### 4.5 RestoreJob

**Group/Kind**
`backups.cozystack.io/v1alpha1, Kind=RestoreJob`

**Purpose**
Represent a single **restore operation** from a `Backup`, either back into the same application or into a new target application.

**Key fields (spec)**

```go
type RestoreJobSpec struct {
    // Backup to restore from.
    BackupRef corev1.LocalObjectReference `json:"backupRef"`

    // Target application; if omitted, drivers SHOULD restore into
    // backup.spec.applicationRef.
    TargetApplicationRef *corev1.TypedLocalObjectReference `json:"targetApplicationRef,omitempty"`
}
```

**Key fields (status)**

```go
type RestoreJobStatus struct {
    Phase       RestoreJobPhase   `json:"phase,omitempty"` // Pending, Running, Succeeded, Failed
    StartedAt   *metav1.Time      `json:"startedAt,omitempty"`
    CompletedAt *metav1.Time      `json:"completedAt,omitempty"`
    Message     string            `json:"message,omitempty"`
    Conditions  []metav1.Condition `json:"conditions,omitempty"`
}
```

**RestoreJob contract with drivers**

* RestoreJob is created either manually or by core.
* Driver controller:

  1. Watches `RestoreJob`.
  2. On reconcile:

     * Fetches the referenced `Backup`.
     * Determines effective:

       * **Strategy**: `backup.spec.strategyRef`.
       * **Storage**: Resolved from driver metadata or `BackupClass` parameters (e.g., `backupStorageLocationName` stored in `driverMetadata` or resolved from the original `BackupClass`).
       * **Target application**: `spec.targetApplicationRef` or `backup.spec.applicationRef`.
     * If effective strategy’s GVK is one of its supported strategy types → driver is responsible.
  3. Behaviour:

     * On first reconcile, set `status.startedAt` and `phase = Running`.
     * Resolve `Backup`, storage location (from driver metadata or `BackupClass`), `Strategy`, target application.
     * Execute restore logic (implementation-specific).
     * On success:

       * Set `status.completedAt`.
       * Set `status.phase = Succeeded`.
     * On failure:

       * Set `status.completedAt`.
       * Set `status.phase = Failed`.
       * Set `status.message` and conditions.

Drivers must not modify `RestoreJob.spec` or delete `RestoreJob`.

---

## 5. Strategy drivers (high-level)

Strategy drivers are separate controllers that:

* Define their own **strategy CRDs** (e.g. `JobBackupStrategy`) in their own API groups:

  * e.g. `jobdriver.backups.cozystack.io/v1alpha1, Kind=JobBackupStrategy`
* Implement the **BackupJob contract**:

  * Watch `BackupJob`.
  * Filter by `spec.strategyRef.apiGroup/kind`.
  * Execute backup logic.
  * Create/update `Backup`.
* Implement the **RestoreJob contract**:

  * Watch `RestoreJob`.
  * Resolve `Backup`, then effective `strategyRef`.
  * Filter by effective strategy GVK.
  * Execute restore logic.

The core backups API **does not** dictate:

* The fields and structure of driver strategy specs.
* How drivers implement backup/restore internally (Jobs, snapshots, native operator CRDs, etc.).

Drivers are interchangeable as long as they respect:

* The `BackupJob` and `RestoreJob` contracts.
* The shapes and semantics of `Backup` objects.

---

## 6. Summary

The Cozystack backups core API:

* Uses a single group, `backups.cozystack.io`, for all core CRDs.
* Cleanly separates:

  * **When** (Plan schedule) – core-owned.
  * **How & where** (BackupClass) – central configuration unit that encapsulates strategy and parameters (e.g., storage reference) per application type, resolved per BackupJob/Plan.
  * **Execution** (BackupJob) – created by Plan when schedule fires, resolves BackupClass to get strategy and parameters, then delegates to driver.
  * **What backup artifacts exist** (Backup) – driver-created but cluster-visible.
  * **Restore lifecycle** (RestoreJob) – shared contract boundary.
* Allows multiple strategy drivers to implement backup/restore logic without entangling their implementation with the core API.

