package veleroplugin

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"io"
	"testing"

	"github.com/sirupsen/logrus"
	velerov1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"github.com/vmware-tanzu/velero/pkg/plugin/velero"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// helmRecord encodes a release the way Helm's secrets driver stores it.
func helmRecord(t *testing.T, namespace string, compress bool) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"name": "vm-disk-a", "namespace": namespace, "version": 2})
	if err != nil {
		t.Fatal(err)
	}
	if compress {
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		payload = buf.Bytes()
	}
	return []byte(base64.StdEncoding.EncodeToString(payload))
}

func secret(namespace, secretType string, release []byte) *unstructured.Unstructured {
	obj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": "sh.helm.release.v1.vm-disk-a.v2", "namespace": namespace},
		"type":       secretType,
	}
	if release != nil {
		// The API serves Secret data base64 encoded, and so does the backup.
		obj["data"] = map[string]any{"release": base64.StdEncoding.EncodeToString(release)}
	}
	return &unstructured.Unstructured{Object: obj}
}

func restore(mapping map[string]string) *velerov1.Restore {
	return &velerov1.Restore{Spec: velerov1.RestoreSpec{NamespaceMapping: mapping}}
}

func TestForeignHelmReleaseAction(t *testing.T) {
	moved := restore(map[string]string{"tenant-a": "tenant-b"})
	tests := []struct {
		name     string
		item     *unstructured.Unstructured
		restore  *velerov1.Restore
		wantSkip bool
	}{
		{
			name:    "a record whose payload cannot be decoded is restored",
			item:    secret("tenant-a", helmReleaseSecretType, []byte("not base64 !")),
			restore: moved,
		},
		{
			name:    "a record with no payload is restored",
			item:    secret("tenant-a", helmReleaseSecretType, nil),
			restore: moved,
		},
		{
			name:    "a record whose payload is not JSON is restored",
			item:    secret("tenant-a", helmReleaseSecretType, []byte(base64.StdEncoding.EncodeToString([]byte("{")))),
			restore: moved,
		},
		{
			name:    "a record naming no namespace is restored",
			item:    secret("tenant-a", helmReleaseSecretType, helmRecord(t, "", true)),
			restore: moved,
		},
		{
			name: "an item without a restore is restored",
			item: secret("tenant-a", helmReleaseSecretType, helmRecord(t, "tenant-a", true)),
		},
		{
			name:    "a Secret of another type is restored even when it looks like a record",
			item:    secret("tenant-a", "Opaque", helmRecord(t, "tenant-a", true)),
			restore: moved,
		},
		{
			name:    "a record restored into its own namespace is restored",
			item:    secret("tenant-a", helmReleaseSecretType, helmRecord(t, "tenant-a", true)),
			restore: restore(nil),
		},
		{
			name:    "a namespace mapped onto itself keeps its record",
			item:    secret("tenant-a", helmReleaseSecretType, helmRecord(t, "tenant-a", true)),
			restore: restore(map[string]string{"tenant-a": "tenant-a"}),
		},
		{
			name:    "a mapping of another namespace does not skip the record",
			item:    secret("tenant-a", helmReleaseSecretType, helmRecord(t, "tenant-a", true)),
			restore: restore(map[string]string{"tenant-c": "tenant-b"}),
		},
		{
			name:    "a moved record of a release into some other namespace is restored",
			item:    secret("tenant-a", helmReleaseSecretType, helmRecord(t, "cozy-cert-manager", true)),
			restore: moved,
		},
		{
			name:     "a record moved out of the namespace it names is skipped",
			item:     secret("tenant-a", helmReleaseSecretType, helmRecord(t, "tenant-a", true)),
			restore:  moved,
			wantSkip: true,
		},
		{
			name:     "an uncompressed record moved out of the namespace it names is skipped",
			item:     secret("tenant-a", helmReleaseSecretType, helmRecord(t, "tenant-a", false)),
			restore:  moved,
			wantSkip: true,
		},
	}

	log := logrus.New()
	log.SetOutput(io.Discard)
	action := NewForeignHelmReleaseAction(log)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := action.Execute(&velero.RestoreItemActionExecuteInput{Item: tt.item, Restore: tt.restore})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if out.SkipRestore != tt.wantSkip {
				t.Errorf("SkipRestore = %v, want %v", out.SkipRestore, tt.wantSkip)
			}
			if out.UpdatedItem != tt.item {
				t.Errorf("the item was replaced; the action must hand back the one it was given")
			}
		})
	}
}

func TestForeignHelmReleaseActionWithoutItem(t *testing.T) {
	action := NewForeignHelmReleaseAction(logrus.New())
	if _, err := action.Execute(&velero.RestoreItemActionExecuteInput{}); err == nil {
		t.Fatal("Execute accepted an input without an item")
	}
}
