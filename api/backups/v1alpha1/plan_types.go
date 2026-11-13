// SPDX-License-Identifier: Apache-2.0
// Package v1alpha1 defines backups.cozystack.io API types.
//
// Group: backups.cozystack.io
// Version: v1alpha1
package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion,
			&Plan{},
			&PlanList{},
		)
		return nil
	})
}

type PlanScheduleType string

const (
	PlanScheduleTypeEmpty PlanScheduleType = ""
	PlanScheduleTypeCron  PlanScheduleType = "cron"
)

// Condtions
const (
	PlanConditionError = "Error"

	// PlanConditionReady is False while RunHeld is True, while a run the Plan
	// started could not be created, with reason PlanReasonRunNotCreated, and
	// while the schedule does not parse or has no tick to come.
	PlanConditionReady = "Ready"

	// PlanConditionRunHeld is True while a BackupJob the Plan created and that
	// has not finished holds the Plan's runs: a due run waits for it, or one
	// was skipped behind it. It is removed once that BackupJob finishes, is
	// deleted or reaches the 24 hour hold ceiling, or a later run starts.
	PlanConditionRunHeld = "RunHeld"

	// PlanReasonPreviousRunActive is the RunHeld reason while a due run is
	// held within its starting deadline.
	PlanReasonPreviousRunActive = "PreviousRunActive"

	// PlanReasonRunSkipped is the RunHeld reason once a held run passed its
	// starting deadline unstarted, and the reason of the Warning event that
	// reports a series of skipped runs.
	PlanReasonRunSkipped = "RunSkipped"

	// PlanReasonRunNotCreated is the Ready reason while a run the Plan
	// started has failed to be created and is retried until its starting
	// deadline.
	PlanReasonRunNotCreated = "RunNotCreated"

	// PlanReasonNoScheduledRun is the Ready reason while the schedule parses
	// but has no tick to come.
	PlanReasonNoScheduledRun = "NoScheduledRun"
)

// The field indexing on applicationRef will be needed later to display per-app backup resources.

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=`.spec.applicationRef.apiGroup`
// +kubebuilder:selectablefield:JSONPath=`.spec.applicationRef.kind`
// +kubebuilder:selectablefield:JSONPath=`.spec.applicationRef.name`
// +kubebuilder:metadata:annotations={"options.cozystack.io/source.applicationRef.kind=appkind","options.cozystack.io/source.backupClassName=backupclass"}

// Plan describes the schedule, method and storage location for the
// backup of a given target application.
type Plan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PlanSpec   `json:"spec,omitempty"`
	Status PlanStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PlanList contains a list of backup Plans.
type PlanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Plan `json:"items"`
}

// PlanSpec references the storage, the strategy, the application to be
// backed up and specifies the timetable on which the backups will run.
type PlanSpec struct {
	// ApplicationRef holds a reference to the managed application,
	// whose state and configuration must be backed up.
	// If apiGroup is not specified, it defaults to "apps.cozystack.io".
	ApplicationRef corev1.TypedLocalObjectReference `json:"applicationRef"`

	// BackupClassName references a BackupClass that contains strategy and storage configuration.
	// The BackupClass will be resolved to determine the appropriate strategy and storage
	// based on the ApplicationRef.
	BackupClassName string `json:"backupClassName"`

	// Schedule specifies when backup copies are created.
	Schedule PlanSchedule `json:"schedule"`

	// ConcurrencyPolicy says what happens to a due run while a BackupJob
	// this Plan created has not finished. Allow starts it anyway. Forbid
	// holds it, starts it late if no run of the Plan is unfinished by its
	// starting deadline, 300 seconds after the tick, and skips it otherwise;
	// a BackupJob 24 hours old or older no longer holds the Plan. Defaults
	// to Allow.
	// +optional
	// +kubebuilder:default=Allow
	ConcurrencyPolicy PlanConcurrencyPolicy `json:"concurrencyPolicy,omitempty"`
}

// PlanConcurrencyPolicy is how a Plan treats a due run while one of its runs
// has not finished.
// +kubebuilder:validation:Enum=Allow;Forbid
type PlanConcurrencyPolicy string

const (
	// PlanConcurrencyAllow starts a due run beside unfinished ones.
	PlanConcurrencyAllow PlanConcurrencyPolicy = "Allow"
	// PlanConcurrencyForbid holds a due run behind an unfinished one.
	PlanConcurrencyForbid PlanConcurrencyPolicy = "Forbid"
)

// PlanSchedule specifies when backup copies are created.
type PlanSchedule struct {
	// Type is the type of schedule specification. Supported values are
	// [`cron`]. If omitted, defaults to `cron`.
	// +optional
	Type PlanScheduleType `json:"type,omitempty"`

	// Cron contains the cron spec for scheduling backups. Must be
	// specified if the schedule type is `cron`. Since only `cron` is
	// supported, omitting this field is not allowed.
	// +optional
	Cron string `json:"cron,omitempty"`
}

type PlanStatus struct {
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Schedule records which scheduled runs the controller has decided.
	// +optional
	Schedule *PlanScheduleStatus `json:"schedule,omitempty"`
}

// PlanScheduleStatus is the controller's durable record of the schedule. A
// tick is started, superseded by a later tick of the same starting window,
// or skipped; a tick started whose run could not be created by its starting
// deadline is skipped after all.
type PlanScheduleStatus struct {
	// Cron is the schedule LastScheduleTime refers to.
	Cron string `json:"cron"`

	// LastScheduleTime is the latest decided tick: every tick of Cron up to
	// it has been decided.
	LastScheduleTime metav1.Time `json:"lastScheduleTime"`

	// LastStartedTime is the tick of the latest run that exists, whoever
	// created it.
	// +optional
	LastStartedTime *metav1.Time `json:"lastStartedTime,omitempty"`

	// PendingRunTime is the tick of a run the Plan decided to start and has
	// not seen created yet. A run still pending at its starting deadline is
	// skipped.
	// +optional
	PendingRunTime *metav1.Time `json:"pendingRunTime,omitempty"`

	// LastSkip describes the latest series of runs skipped one after
	// another, with no run started in between.
	// +optional
	LastSkip *PlanSkip `json:"lastSkip,omitempty"`

	// PendingReports lists the series of skipped runs whose Warning event
	// has not been confirmed yet.
	// +optional
	PendingReports []PlanSkipReport `json:"pendingReports,omitempty"`
}

// PlanSkip describes a series of skipped runs.
type PlanSkip struct {
	// FirstTime is the tick of the first skipped run of the series.
	FirstTime metav1.Time `json:"firstTime"`

	// LastTime is the tick of the latest skipped run of the series.
	LastTime metav1.Time `json:"lastTime"`

	// Count is the number of runs skipped in the series.
	Count int32 `json:"count"`

	// BackupJob is the unfinished BackupJob the first run of the series
	// was held behind, unset when none was unfinished and the controller did
	// not start the run by its starting deadline.
	// +optional
	BackupJob *PlanRunRef `json:"backupJob,omitempty"`
}

// PlanSkipReport is a series of skipped runs to report as a Warning event.
type PlanSkipReport struct {
	// Time is the tick of the first skipped run of the series.
	Time metav1.Time `json:"time"`

	// BackupJob is the BackupJob the run was held behind, if any.
	// +optional
	BackupJob *PlanRunRef `json:"backupJob,omitempty"`
}

// PlanRunRef names a BackupJob of the Plan.
type PlanRunRef struct {
	// Name is the BackupJob's name.
	Name string `json:"name"`

	// UID tells the BackupJob from one re-created under the same name.
	UID types.UID `json:"uid"`
}
