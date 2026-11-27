package config

import (
	"bytes"
	"os"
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
