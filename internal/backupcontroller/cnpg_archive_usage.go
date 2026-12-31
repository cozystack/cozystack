// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"fmt"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
	"github.com/cozystack/cozystack/internal/backupcontroller/postgresapp"
)

// cnpgArchiveUsage is everything that can need a WAL folder, read in one go
// and past the cache. Its answers lean towards "in use": leaving a folder is
// cheaper than deleting one that is needed.
type cnpgArchiveUsage struct {
	backups  []backupsv1alpha1.Backup
	restores []backupsv1alpha1.RestoreJob
	jobs     []backupsv1alpha1.BackupJob
	clusters map[types.NamespacedName]*cnpgtypes.Cluster
	apps     []postgresapp.Postgres
	// unknown says what could not be read because its kind is not served.
	unknown string
}

func (r *BackupReconciler) readCNPGArchiveUsage(ctx context.Context) (*cnpgArchiveUsage, error) {
	u := &cnpgArchiveUsage{clusters: map[types.NamespacedName]*cnpgtypes.Cluster{}}
	backups := &backupsv1alpha1.BackupList{}
	restores := &backupsv1alpha1.RestoreJobList{}
	jobs := &backupsv1alpha1.BackupJobList{}
	clusters := &cnpgtypes.ClusterList{}
	apps := &postgresapp.PostgresList{}
	for _, l := range []struct {
		what string
		list client.ObjectList
	}{
		{"Backups", backups}, {"RestoreJobs", restores}, {"BackupJobs", jobs},
		{"CNPG Clusters", clusters}, {"Postgres applications", apps},
	} {
		err := r.apiReader().List(ctx, l.list)
		if apimeta.IsNoMatchError(err) {
			u.unknown = l.what + ", whose kind is not served,"
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", l.what, err)
		}
	}
	u.backups, u.restores, u.jobs, u.apps = backups.Items, restores.Items, jobs.Items, apps.Items
	for i := range clusters.Items {
		u.clusters[client.ObjectKeyFromObject(&clusters.Items[i])] = &clusters.Items[i]
	}
	return u, nil
}

// user names what keeps the whole folder, or "" when nothing does: a Backup
// in it other than except, a Cluster that archives into it, or anything that
// reads it. Clusters are matched by serverName alone, in every namespace.
func (u *cnpgArchiveUsage) user(archive cnpgArchive, namespace string, except *backupsv1alpha1.Backup) string {
	for i := range u.backups {
		b := &u.backups[i]
		if except != nil && b.Namespace == except.Namespace && b.Name == except.Name {
			continue
		}
		if cnpgBackupInFolder(b, archive) {
			return fmt.Sprintf("Backup %s/%s", b.Namespace, b.Name)
		}
	}
	for _, c := range u.clusters {
		if cnpgClusterArchivesAs(c, archive.serverName) {
			return fmt.Sprintf("cnpg.io/Cluster %s/%s", c.Namespace, c.Name)
		}
	}
	return u.reader(archive, namespace)
}

// reader names a restore that has not finished and reads the folder, or "". A
// kind that was not served may hide one, so it counts as a restore.
// namespace is where the folder's Backups live: a RestoreJob there whose
// Backup is not found may have named one in the folder.
func (u *cnpgArchiveUsage) reader(archive cnpgArchive, namespace string) string {
	if u.unknown != "" {
		return u.unknown
	}
	for i := range u.restores {
		rj := &u.restores[i]
		if rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseSucceeded || rj.Status.Phase == backupsv1alpha1.RestoreJobPhaseFailed {
			continue
		}
		b := u.backup(rj.Namespace, rj.Spec.BackupRef.Name)
		if (b == nil && rj.Namespace == namespace) || (b != nil && cnpgBackupInFolder(b, archive)) {
			return fmt.Sprintf("RestoreJob %s/%s", rj.Namespace, rj.Name)
		}
	}
	// The application says so while the old Cluster is deleted and the new one
	// is not there yet, however long that takes, and after the RestoreJob
	// failed or was deleted. The driver clears bootstrap.enabled at the end.
	for i := range u.apps {
		b := u.apps[i].Spec.Bootstrap
		if !b.Enabled || (b.ServerName != archive.serverName && b.OldName != archive.serverName) {
			continue
		}
		key := types.NamespacedName{Namespace: u.apps[i].Namespace, Name: cnpgClusterNameForApp(u.apps[i].Name)}
		if !cnpgRestoreDone(u.clusters[key], b.NewServerName) {
			return fmt.Sprintf("Postgres %s/%s, which is being restored,", key.Namespace, u.apps[i].Name)
		}
	}
	// The Cluster itself says so when both are gone or were changed.
	for _, c := range u.clusters {
		if c.Status.Phase == cnpgClusterHealthyPhase || c.Spec.Bootstrap == nil || c.Spec.Bootstrap.Recovery == nil {
			continue
		}
		recovering := fmt.Sprintf("cnpg.io/Cluster %s/%s, which is recovering,", c.Namespace, c.Name)
		// The chart drops the source once bootstrap.enabled is off, while the
		// recovery goes on. Then it can be any folder of the namespace.
		if c.Spec.Bootstrap.Recovery.Source == "" && c.Namespace == namespace {
			return recovering
		}
		// The chart names the source after its serverName.
		if c.Spec.Bootstrap.Recovery.Source == archive.serverName {
			return recovering
		}
		for _, e := range c.Spec.ExternalClusters {
			if (e.Plugin != nil && cnpgServerNameOr(e.Plugin.Parameters[barmanServerNameParam], e.Name) == archive.serverName) ||
				(e.BarmanObjectStore != nil && cnpgServerNameOr(e.BarmanObjectStore.ServerName, e.Name) == archive.serverName) {
				return recovering
			}
		}
	}
	return ""
}

// backupJob names a BackupJob of the application that has not finished: it
// attaches the archiver before there is a Backup to find it by.
func (u *cnpgArchiveUsage) backupJob(namespace, kind, app string) string {
	for i := range u.jobs {
		j := &u.jobs[i]
		if j.Namespace != namespace || j.Spec.ApplicationRef.Name != app || j.Spec.ApplicationRef.Kind != kind {
			continue
		}
		if j.Status.Phase != backupsv1alpha1.BackupJobPhaseSucceeded && j.Status.Phase != backupsv1alpha1.BackupJobPhaseFailed {
			return fmt.Sprintf("BackupJob %s/%s", j.Namespace, j.Name)
		}
	}
	return ""
}

func (u *cnpgArchiveUsage) backup(namespace, name string) *backupsv1alpha1.Backup {
	for i := range u.backups {
		if u.backups[i].Namespace == namespace && u.backups[i].Name == name {
			return &u.backups[i]
		}
	}
	return nil
}

// cnpgBackupInFolder reports whether b records archive as its folder. A
// Backup with the same serverName and an unreadable destination counts. The
// endpoint is left out: the platform may have moved it since.
func cnpgBackupInFolder(b *backupsv1alpha1.Backup, archive cnpgArchive) bool {
	if b.Spec.DriverMetadata[cnpgServerNameKey] != archive.serverName {
		return false
	}
	a, err := cnpgArchiveOf(b)
	return err != nil || (a.bucket == archive.bucket && a.path == archive.path)
}

// cnpgRestoreDone reports whether cluster is the healthy result of the
// restore that gave it newServerName, and not the Cluster from before it. A
// bootstrap set by hand may give no name; then a healthy Cluster is enough.
func cnpgRestoreDone(cluster *cnpgtypes.Cluster, newServerName string) bool {
	return cluster != nil && cluster.Status.Phase == cnpgClusterHealthyPhase &&
		(newServerName == "" || cluster.Annotations[cnpgRestoredServerNameAnnotation] == newServerName)
}

func cnpgServerNameOr(name, fallback string) string {
	if name == "" {
		return fallback
	}
	return name
}

func cnpgClusterArchivesAs(cluster *cnpgtypes.Cluster, serverName string) bool {
	if cluster.Annotations[cnpgRestoredServerNameAnnotation] == serverName {
		return true
	}
	for _, p := range cluster.Spec.Plugins {
		if p.Name == cnpgtypes.PluginName && cnpgServerNameOr(p.Parameters[barmanServerNameParam], cluster.Name) == serverName {
			return true
		}
	}
	b := cluster.Spec.Backup
	return b != nil && b.BarmanObjectStore != nil && cnpgServerNameOr(b.BarmanObjectStore.ServerName, cluster.Name) == serverName
}
