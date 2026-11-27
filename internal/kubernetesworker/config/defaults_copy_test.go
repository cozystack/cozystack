package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"regexp"
	"testing"
)

// The kubernetes-nodes chart renders classless pools from its copy of the
// defaults this package embeds; hack/update-codegen.sh writes the copy.
func TestTheChartCopyOfTheWorkerDefaultsIsCurrent(t *testing.T) {
	chart, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/files/worker-defaults.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(chart, defaultsJSON) {
		t.Fatal("packages/apps/kubernetes-nodes/files/worker-defaults.json differs from defaults.json; run hack/update-codegen.sh")
	}
}

// The chart writes sha256sum of its copy into the defaults annotation; the
// migration compares it with this digest of the embedded file.
func TestTheDefaultsDigestIsTheChartsDigest(t *testing.T) {
	chart, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/files/worker-defaults.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(chart)
	if DefaultsDigest() != hex.EncodeToString(sum[:]) {
		t.Fatal("the embedded defaults digest differs from the chart copy's")
	}
	template, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/templates/nodegroup.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(template, []byte(DefaultsAnnotation+`: {{ $.Files.Get "files/worker-defaults.json" | sha256sum | quote }}`)) {
		t.Fatal("the chart does not write the digest of its defaults copy")
	}
}

// The migration writes these into a pool that stored none; they must be what
// the chart renders such a pool with.
func TestTheMigrationDefaultsAreTheChartDefaults(t *testing.T) {
	raw, err := os.ReadFile("../../../packages/apps/kubernetes-nodes/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]string{"version": DefaultKubernetesVersion(), "substrate": DefaultSubstrate} {
		if !regexp.MustCompile(`(?m)^` + field + `: "?` + regexp.QuoteMeta(want) + `"?$`).Match(raw) {
			t.Errorf("values.yaml %s default is not %s", field, want)
		}
	}
}
