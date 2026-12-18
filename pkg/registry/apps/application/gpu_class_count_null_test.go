package application

import (
	"strings"
	"testing"
)

func TestGPUClassCountNullMatchesCurrentSchemaProducer(t *testing.T) {
	const raw = `{"gpus":[{"className":"h100","count":null}]}`
	if _, err := renderCurrentGPUEntries(t, raw); err == nil || !strings.Contains(err.Error(), "schema") {
		t.Fatalf("render err=%v, want the chart schema to refuse a null class count", err)
	}
	for _, kind := range []string{vmInstanceKind, kubernetesNodesKind} {
		if _, err := gpuDemand(kind, []byte(raw)); err == nil {
			t.Errorf("%s invented a reservation from schema-invalid null class count", kind)
		}
	}
}
