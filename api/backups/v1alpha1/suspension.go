// SPDX-License-Identifier: Apache-2.0
package v1alpha1

// A driver that restores in place suspends the target's HelmRelease and marks
// it, so that the suspension can be told from one an operator made. The value
// is the UID of the RestoreJob, or "true" where a driver does not record it.
const (
	SuspendedByRestoreAnnotation           = "backups.cozystack.io/suspended-by-restore"
	CNPGSuspendedByRestoreAnnotation       = "cnpg.strategy.backups.cozystack.io/suspended-by-restore"
	KubernetesSuspendedByRestoreAnnotation = "kubernetes.strategy.backups.cozystack.io/suspended-by-restore"
)

// SuspendedByRestoreAnnotations lists every mark a restore can leave.
var SuspendedByRestoreAnnotations = []string{
	SuspendedByRestoreAnnotation,
	CNPGSuspendedByRestoreAnnotation,
	KubernetesSuspendedByRestoreAnnotation,
}
