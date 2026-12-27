// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

const (
	cnpgArchiveRecordLabel = "backups.cozystack.io/cnpg-archive"

	// Keys of an archive record.
	cnpgArchiveRecordDestination = "destinationPath"
	cnpgArchiveRecordServerName  = "serverName"
	cnpgArchiveRecordCA          = "endpointCA"
	cnpgArchiveRecordNamespace   = "clusterNamespace"
	cnpgArchiveRecordCluster     = "clusterName"

	// cnpgArchiveUnusedSinceAnnotation carries when a sweep first found the
	// folder unused; any use seen later removes it.
	cnpgArchiveUnusedSinceAnnotation = "backups.cozystack.io/unused-since"

	defaultCNPGArchiveSweepPeriod = 5 * time.Minute
	// cnpgArchiveUnusedGrace is how long a folder must stay unused before it
	// is deleted. It covers what a single look can miss, such as a Cluster
	// being recreated or a BackupJob about to attach the archiver.
	cnpgArchiveUnusedGrace = 15 * time.Minute
)

// cnpgOneTimeServerName matches the serverNames only one Cluster ever writes
// under: the default one, which ends with the application's UID, and the one
// a restore gives. A folder under any other name can come back into use when
// an application of the same name is created again.
var cnpgOneTimeServerName = regexp.MustCompile(`-([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|restore-[0-9a-f]{16})$`)

// CNPGArchiveSweeper deletes the WAL folders no Backup and no Cluster needs
// any more.
//
// Deleting a Backup removes its folder unless a Cluster still archives into
// it. When that Cluster is deleted later there is no Backup left to do it.
// So every platform-bucket folder a Cluster archives into is recorded in a
// ConfigMap next to the controller, and removed from there. A finalizer on
// the ObjectStore would do the same, but it would hold the deletion of a
// namespace while the bucket or this controller is down; a record holds
// nothing, and what could not be deleted stays listed.
type CNPGArchiveSweeper struct {
	Backups *BackupReconciler
	Period  time.Duration

	now func() time.Time
}

var (
	_ manager.Runnable               = (*CNPGArchiveSweeper)(nil)
	_ manager.LeaderElectionRunnable = (*CNPGArchiveSweeper)(nil)
)

// NeedLeaderElection keeps the sweep to one replica.
func (s *CNPGArchiveSweeper) NeedLeaderElection() bool { return true }

func (s *CNPGArchiveSweeper) Start(ctx context.Context) error {
	if s.Backups.ArchiveRecordsNamespace == "" || !s.Backups.CredentialsConfig.IsEnabled() {
		getLogger(ctx).Info("CNPG archive sweeper disabled: no platform bucket or no namespace for its records")
		return nil
	}
	period := s.Period
	if period == 0 {
		period = defaultCNPGArchiveSweepPeriod
	}
	tick := time.NewTicker(period)
	defer tick.Stop()
	for {
		if err := s.sweep(ctx); err != nil {
			getLogger(ctx).Info("CNPG archive sweep failed; retrying on the next tick", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func (s *CNPGArchiveSweeper) sweep(ctx context.Context) error {
	r := s.Backups
	conn, bucket, err := r.platformS3Connection(ctx)
	if err != nil {
		return fmt.Errorf("read the platform backup credentials: %w", err)
	}
	if err := r.recordCNPGArchives(ctx, bucket); err != nil {
		return err
	}
	records := &corev1.ConfigMapList{}
	if err := r.apiReader().List(ctx, records, client.InNamespace(r.ArchiveRecordsNamespace), client.HasLabels{cnpgArchiveRecordLabel}); err != nil {
		return fmt.Errorf("list archive records: %w", err)
	}
	for i := range records.Items {
		record := &records.Items[i]
		if err := s.sweepRecord(ctx, conn, bucket, record); err != nil {
			getLogger(ctx).Info("cannot delete an unused Postgres archive; retrying on the next tick",
				"record", record.Name, "destination", record.Data[cnpgArchiveRecordDestination],
				"serverName", record.Data[cnpgArchiveRecordServerName], "error", err)
		}
	}
	return nil
}

func (s *CNPGArchiveSweeper) sweepRecord(ctx context.Context, conn s3Connection, bucket string, record *corev1.ConfigMap) error {
	r := s.Backups
	archive, err := cnpgArchiveOf(&backupsv1alpha1.Backup{Spec: backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{
		cnpgDestinationPathKey: record.Data[cnpgArchiveRecordDestination],
		cnpgServerNameKey:      record.Data[cnpgArchiveRecordServerName],
	}}})
	if err != nil {
		return err
	}
	if record.Name != cnpgArchiveRecordName(archive) || archive.bucket != bucket || !cnpgOneTimeServerName.MatchString(archive.serverName) {
		return fmt.Errorf("%s is not a folder this controller may delete", archive)
	}

	user, err := r.cnpgArchiveUser(ctx, &backupsv1alpha1.Backup{}, archive)
	if err != nil {
		return err
	}
	if user == "" {
		// A running BackupJob may be about to attach the archiver.
		if user, err = r.unfinishedBackupJob(ctx, record.Data[cnpgArchiveRecordNamespace]); err != nil {
			return err
		}
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	since, parseErr := time.Parse(time.RFC3339, record.Annotations[cnpgArchiveUnusedSinceAnnotation])
	switch {
	case user != "":
		if _, ok := record.Annotations[cnpgArchiveUnusedSinceAnnotation]; !ok {
			return nil
		}
		base := record.DeepCopy()
		delete(record.Annotations, cnpgArchiveUnusedSinceAnnotation)
		return r.Patch(ctx, record, client.MergeFrom(base))
	case parseErr != nil:
		base := record.DeepCopy()
		if record.Annotations == nil {
			record.Annotations = map[string]string{}
		}
		record.Annotations[cnpgArchiveUnusedSinceAnnotation] = now.UTC().Format(time.RFC3339)
		return r.Patch(ctx, record, client.MergeFrom(base))
	case now.Sub(since) < cnpgArchiveUnusedGrace:
		return nil
	}

	if ca := record.Data[cnpgArchiveRecordCA]; ca != "" && conn.Secure {
		conn.CAPEM, conn.CAOnly = []byte(ca), true
	}
	deleted, err := r.deleteCNPGObjects(ctx, conn, archive.bucket, archive.prefix())
	if err != nil {
		return err
	}
	getLogger(ctx).Info("deleted an unused Postgres archive", "location", archive.String(), "objects", deleted,
		"clusterNamespace", record.Data[cnpgArchiveRecordNamespace], "clusterName", record.Data[cnpgArchiveRecordCluster])
	return client.IgnoreNotFound(r.Delete(ctx, record))
}

// recordCNPGArchives records the platform-bucket folder of every Cluster this
// driver attached the archiver to, including those attached by an earlier
// version.
func (r *BackupReconciler) recordCNPGArchives(ctx context.Context, bucket string) error {
	clusters := &cnpgtypes.ClusterList{}
	if err := r.apiReader().List(ctx, clusters); err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("list cnpg.io/Clusters: %w", err)
	}
	for i := range clusters.Items {
		if err := r.recordCNPGArchive(ctx, &clusters.Items[i], bucket); err != nil {
			getLogger(ctx).Info("cannot record a Postgres archive; retrying on the next tick", "error", err)
		}
	}
	return nil
}

func (r *BackupReconciler) recordCNPGArchive(ctx context.Context, cluster *cnpgtypes.Cluster, bucket string) error {
	serverName := currentBarmanServerName(cluster)
	if !cnpgOneTimeServerName.MatchString(serverName) {
		return nil
	}
	store := &cnpgtypes.ObjectStore{}
	if err := r.apiReader().Get(ctx, client.ObjectKeyFromObject(cluster), store); err != nil {
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("get ObjectStore %s/%s: %w", cluster.Namespace, cluster.Name, err)
	}
	// Written by this driver for this very Cluster, not by a chart or a user.
	owner := metav1.GetControllerOf(store)
	if owner == nil || owner.Kind != "Cluster" || owner.UID != cluster.UID || store.Annotations[cnpgDestinationWrittenByAnnotation] == "" {
		return nil
	}
	cfg := store.Spec.Configuration
	if cfg.S3Credentials == nil || cfg.S3Credentials.AccessKeyID == nil || cfg.S3Credentials.AccessKeyID.Name != r.CredentialsConfig.TargetSecretName {
		return nil
	}
	archive, err := cnpgArchiveOf(&backupsv1alpha1.Backup{Spec: backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{
		cnpgDestinationPathKey: cfg.DestinationPath, cnpgServerNameKey: serverName,
	}}})
	if err != nil || archive.bucket != bucket {
		return nil
	}
	return r.createCNPGArchiveRecord(ctx, archive, cluster.Namespace, cluster.Name, func() (string, error) {
		// The CA is kept by value: its Secret goes with the namespace.
		if ca := cfg.EndpointCA; ca != nil && ca.Name != "" {
			return r.objectStore().secretValue(ctx, cluster.Namespace, ca.Name, ca.Key)
		}
		return "", nil
	})
}

// createCNPGArchiveRecord lists a folder for the sweeper, once. It does
// nothing when the sweeper is off or may not delete the folder.
func (r *BackupReconciler) createCNPGArchiveRecord(ctx context.Context, archive cnpgArchive, namespace, cluster string, endpointCA func() (string, error)) error {
	if r.ArchiveRecordsNamespace == "" || !cnpgOneTimeServerName.MatchString(archive.serverName) {
		return nil
	}
	name := cnpgArchiveRecordName(archive)
	err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: r.ArchiveRecordsNamespace, Name: name}, &corev1.ConfigMap{})
	if !apierrors.IsNotFound(err) {
		return err
	}
	ca, err := endpointCA()
	if err != nil {
		return fmt.Errorf("read the endpoint CA of %s/%s: %w", namespace, cluster, err)
	}
	record := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.ArchiveRecordsNamespace,
			Name:      name,
			Labels:    map[string]string{cnpgArchiveRecordLabel: "true"},
		},
		Data: map[string]string{
			cnpgArchiveRecordDestination: "s3://" + archive.bucket + "/" + archive.path,
			cnpgArchiveRecordServerName:  archive.serverName,
			cnpgArchiveRecordNamespace:   namespace,
			cnpgArchiveRecordCluster:     cluster,
		},
	}
	if ca != "" {
		record.Data[cnpgArchiveRecordCA] = ca
	}
	if err := r.Create(ctx, record); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("record the archive of %s/%s: %w", namespace, cluster, err)
	}
	return nil
}

func (r *BackupReconciler) unfinishedBackupJob(ctx context.Context, namespace string) (string, error) {
	jobs := &backupsv1alpha1.BackupJobList{}
	if err := r.apiReader().List(ctx, jobs, client.InNamespace(namespace)); err != nil {
		return "", fmt.Errorf("list BackupJobs: %w", err)
	}
	for i := range jobs.Items {
		if p := jobs.Items[i].Status.Phase; p != backupsv1alpha1.BackupJobPhaseSucceeded && p != backupsv1alpha1.BackupJobPhaseFailed {
			return "BackupJob " + jobs.Items[i].Name, nil
		}
	}
	return "", nil
}

func cnpgArchiveRecordName(archive cnpgArchive) string {
	sum := sha256.Sum256([]byte(archive.String()))
	return "cnpg-archive-" + hex.EncodeToString(sum[:])[:32]
}
