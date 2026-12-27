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
	cnpgArchiveRecordEndpoint    = "endpoint"
	cnpgArchiveRecordCA          = "endpointCA"
	cnpgArchiveRecordNamespace   = "clusterNamespace"
	cnpgArchiveRecordCluster     = "clusterName"
	// cnpgArchiveRecordKeep, set to "true", leaves the folder for good.
	cnpgArchiveRecordKeep = "keep"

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

	// unusedSince is when each record's folder was first found unused, with no
	// use and no failed look since. It is kept in memory on purpose: after a
	// restart, or with a record brought back from an old copy, the grace starts
	// again.
	unusedSince map[string]time.Time
	// reported holds the records whose folder is out of reach, to log each
	// once rather than on every pass.
	reported map[string]bool
	now      func() time.Time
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

func (s *CNPGArchiveSweeper) sweep(ctx context.Context) (err error) {
	// A pass that could not look at everything proves nothing about any folder.
	defer func() {
		if err != nil {
			s.unusedSince = nil
		}
	}()
	r := s.Backups
	conn, bucket, err := r.platformS3Connection(ctx)
	if err != nil {
		return fmt.Errorf("read the platform backup credentials: %w", err)
	}
	usage, err := r.readCNPGArchiveUsage(ctx)
	if err != nil {
		return err
	}
	for _, cluster := range usage.clusters {
		if err := r.recordCNPGArchive(ctx, cluster, bucket); err != nil {
			getLogger(ctx).Info("cannot record a Postgres archive; retrying on the next tick", "error", err)
		}
	}
	records := &corev1.ConfigMapList{}
	if err := r.apiReader().List(ctx, records, client.InNamespace(r.ArchiveRecordsNamespace), client.HasLabels{cnpgArchiveRecordLabel}); err != nil {
		return fmt.Errorf("list archive records: %w", err)
	}
	for i := range records.Items {
		record := &records.Items[i]
		if err := s.sweepRecord(ctx, usage, conn, bucket, record); err != nil {
			getLogger(ctx).Info("cannot delete an unused Postgres archive; retrying on the next tick",
				"record", record.Name, "destination", record.Data[cnpgArchiveRecordDestination],
				"serverName", record.Data[cnpgArchiveRecordServerName], "error", err)
		}
	}
	return nil
}

func (s *CNPGArchiveSweeper) sweepRecord(ctx context.Context, usage *cnpgArchiveUsage, conn s3Connection, bucket string, record *corev1.ConfigMap) error {
	r := s.Backups
	if record.Data[cnpgArchiveRecordKeep] == "true" {
		return nil
	}
	archive, err := cnpgArchiveOf(&backupsv1alpha1.Backup{Spec: backupsv1alpha1.BackupSpec{DriverMetadata: map[string]string{
		cnpgDestinationPathKey: record.Data[cnpgArchiveRecordDestination],
		cnpgServerNameKey:      record.Data[cnpgArchiveRecordServerName],
		cnpgEndpointURLKey:     record.Data[cnpgArchiveRecordEndpoint],
	}}})
	if err != nil {
		return err
	}
	if record.Name != cnpgArchiveRecordName(archive) || !cnpgOneTimeServerName.MatchString(archive.serverName) {
		return fmt.Errorf("%s is not a folder this controller may delete", archive)
	}
	namespace := record.Data[cnpgArchiveRecordNamespace]
	inUse := func(u *cnpgArchiveUsage) bool {
		return u.user(archive, namespace, nil) != "" || u.backupJob(namespace, "", "") != ""
	}
	if inUse(usage) {
		delete(s.unusedSince, record.Name)
		return nil
	}
	if archive.bucket != bucket {
		s.reportOnce(ctx, record, "the platform bucket is another one now")
		return nil
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	since, ok := s.unusedSince[record.Name]
	if !ok {
		if s.unusedSince == nil {
			s.unusedSince = map[string]time.Time{}
		}
		s.unusedSince[record.Name] = now
		return nil
	}
	if now.Sub(since) < cnpgArchiveUnusedGrace {
		return nil
	}

	// The deletes of this pass can take minutes, so look again right before.
	if usage, err = r.readCNPGArchiveUsage(ctx); err != nil || inUse(usage) {
		delete(s.unusedSince, record.Name)
		return err
	}
	if ca := record.Data[cnpgArchiveRecordCA]; ca != "" && conn.Secure {
		conn.CAPEM, conn.CAOnly = []byte(ca), true
	}
	deleted, err := r.deleteCNPGObjects(ctx, conn, archive.bucket, archive.prefix())
	if err != nil {
		return fmt.Errorf("after %d objects: %w", deleted, err)
	}
	if deleted == 0 && cnpgStorageMoved(archive, conn) {
		s.reportOnce(ctx, record, "it was written to another endpoint, and the platform bucket does not have it")
		return nil
	}
	getLogger(ctx).Info("deleted an unused Postgres archive", "location", archive.String(), "objects", deleted,
		"clusterNamespace", record.Data[cnpgArchiveRecordNamespace], "clusterName", record.Data[cnpgArchiveRecordCluster])
	delete(s.unusedSince, record.Name)
	return client.IgnoreNotFound(r.Delete(ctx, record))
}

func (s *CNPGArchiveSweeper) reportOnce(ctx context.Context, record *corev1.ConfigMap, reason string) {
	if s.reported[record.Name] {
		return
	}
	if s.reported == nil {
		s.reported = map[string]bool{}
	}
	s.reported[record.Name] = true
	getLogger(ctx).Info("an unused Postgres archive is left where it is", "record", record.Name, "reason", reason,
		"destination", record.Data[cnpgArchiveRecordDestination], "serverName", record.Data[cnpgArchiveRecordServerName],
		"endpoint", record.Data[cnpgArchiveRecordEndpoint])
}

// recordCNPGArchive records the folder a Cluster archives into, when this
// driver attached the archiver to it, in this version or an earlier one, and
// the folder is in the platform bucket.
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
		cnpgDestinationPathKey: cfg.DestinationPath, cnpgServerNameKey: serverName, cnpgEndpointURLKey: cfg.EndpointURL,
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
	existing, err := r.cnpgArchiveRecord(ctx, archive)
	if err != nil || existing != nil || r.ArchiveRecordsNamespace == "" || !cnpgOneTimeServerName.MatchString(archive.serverName) {
		return err
	}
	ca, err := endpointCA()
	if err != nil {
		return fmt.Errorf("read the endpoint CA of %s/%s: %w", namespace, cluster, err)
	}
	record := r.newCNPGArchiveRecord(archive, namespace, cluster)
	if ca != "" {
		record.Data[cnpgArchiveRecordCA] = ca
	}
	if err := r.Create(ctx, record); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("record the archive of %s/%s: %w", namespace, cluster, err)
	}
	return nil
}

// keepCNPGArchive marks a folder so that nothing here deletes it whole.
func (r *BackupReconciler) keepCNPGArchive(ctx context.Context, archive cnpgArchive, namespace, cluster string) error {
	if r.ArchiveRecordsNamespace == "" {
		return nil
	}
	record, err := r.cnpgArchiveRecord(ctx, archive)
	if err != nil {
		return err
	}
	if record == nil {
		record = r.newCNPGArchiveRecord(archive, namespace, cluster)
		record.Data[cnpgArchiveRecordKeep] = "true"
		err = r.Create(ctx, record)
	} else {
		if record.Data == nil {
			record.Data = map[string]string{}
		}
		record.Data[cnpgArchiveRecordKeep] = "true"
		err = r.Update(ctx, record)
	}
	if err != nil {
		return fmt.Errorf("mark the archive of %s/%s as kept: %w", namespace, cluster, err)
	}
	return nil
}

func (r *BackupReconciler) cnpgArchiveKept(ctx context.Context, archive cnpgArchive) (bool, error) {
	record, err := r.cnpgArchiveRecord(ctx, archive)
	return record != nil && record.Data[cnpgArchiveRecordKeep] == "true", err
}

func (r *BackupReconciler) cnpgArchiveRecord(ctx context.Context, archive cnpgArchive) (*corev1.ConfigMap, error) {
	if r.ArchiveRecordsNamespace == "" {
		return nil, nil
	}
	record := &corev1.ConfigMap{}
	err := r.apiReader().Get(ctx, client.ObjectKey{Namespace: r.ArchiveRecordsNamespace, Name: cnpgArchiveRecordName(archive)}, record)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get the record of %s: %w", archive, err)
	}
	return record, nil
}

func (r *BackupReconciler) newCNPGArchiveRecord(archive cnpgArchive, namespace, cluster string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: r.ArchiveRecordsNamespace,
			Name:      cnpgArchiveRecordName(archive),
			Labels:    map[string]string{cnpgArchiveRecordLabel: "true"},
		},
		Data: map[string]string{
			cnpgArchiveRecordDestination: "s3://" + archive.bucket + "/" + archive.path,
			cnpgArchiveRecordServerName:  archive.serverName,
			cnpgArchiveRecordEndpoint:    archive.endpoint,
			cnpgArchiveRecordNamespace:   namespace,
			cnpgArchiveRecordCluster:     cluster,
		},
	}
}

func cnpgArchiveRecordName(archive cnpgArchive) string {
	sum := sha256.Sum256([]byte(archive.String()))
	return "cnpg-archive-" + hex.EncodeToString(sum[:])[:32]
}
