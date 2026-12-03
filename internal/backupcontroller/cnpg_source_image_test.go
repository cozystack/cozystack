package backupcontroller

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	strategyv1alpha1 "github.com/cozystack/cozystack/api/backups/strategy/v1alpha1"
	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	cnpgtypes "github.com/cozystack/cozystack/internal/backupcontroller/cnpgtypes"
)

func TestApplyClusterPluginBackup_RecordsImageName(t *testing.T) {
	for _, image := range []string{"ghcr.io/cloudnative-pg/postgresql:17.7", "ghcr.io/cloudnative-pg/postgresql:17.12-standard-trixie"} {
		t.Run(image, func(t *testing.T) {
			cluster := &cnpgtypes.Cluster{
				ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "postgres-app", UID: "cluster-uid-123"},
			}
			cluster.Spec.ImageName = image
			c := newCNPGStrategyTestClient(t, cluster)
			r := &BackupJobReconciler{Client: c, Interface: cnpgDynamicFor(t, cluster)}
			tmpl := &strategyv1alpha1.CNPGTemplate{
				BarmanObjectStore: strategyv1alpha1.BarmanObjectStoreTemplate{DestinationPath: "s3://bucket/x/"},
			}

			_, got, err := r.applyClusterPluginBackup(context.Background(), "tenant", "postgres-app", tmpl, "strategy-name")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != image {
				t.Fatalf("imageName = %q, want %q", got, image)
			}
		})
	}
}

func TestCNPGBackupSnapshot_CarriesImageName(t *testing.T) {
	raw, err := marshalCNPGBackupSnapshot(newPostgresApp("pg", "tenant"), nil, "ghcr.io/cloudnative-pg/postgresql:17.7")
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	snap, err := unmarshalCNPGBackupSnapshot(&backupsv1alpha1.Backup{Status: backupsv1alpha1.BackupStatus{UnderlyingResources: raw}})
	if err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.ImageName != "ghcr.io/cloudnative-pg/postgresql:17.7" {
		t.Fatalf("ImageName = %q", snap.ImageName)
	}
}

func TestBuildPostgresAppRestorePatch_SetsAndClearsSourceImage(t *testing.T) {
	app := newPostgresApp("pg", "tenant")
	app.Spec.Bootstrap.SourceImageName = "ghcr.io/cloudnative-pg/postgresql:16.11"

	if got := buildPostgresAppRestorePatch(app, "src", "pg-new", "s3://b/", "", "", nil, nil, nil, nil, "ghcr.io/cloudnative-pg/postgresql:17.7").Spec.Bootstrap.SourceImageName; got != "ghcr.io/cloudnative-pg/postgresql:17.7" {
		t.Errorf("bootstrap.sourceImageName: got %q", got)
	}
	if got := buildPostgresAppRestorePatch(app, "src", "pg-new", "s3://b/", "", "", nil, nil, nil, nil, "").Spec.Bootstrap.SourceImageName; got != "" {
		t.Errorf("bootstrap.sourceImageName from a previous restore must be cleared; got %q", got)
	}
}
