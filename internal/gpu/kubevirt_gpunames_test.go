// SPDX-License-Identifier: Apache-2.0

package gpu

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// An entry without a resource name names no GPU, whatever else it carries.
func TestPermittedGPUNamesSkipsAnEntryWithoutAName(t *testing.T) {
	kv := &unstructured.Unstructured{Object: map[string]any{}}
	_ = unstructured.SetNestedField(kv.Object, map[string]any{
		"pciHostDevices": []any{
			map[string]any{"pciVendorSelector": "10DE:26B9", "resourceName": ""},
			map[string]any{"pciVendorSelector": "10DE:2335"},
		},
		"mediatedDevices": []any{
			map[string]any{"mdevNameSelector": "GRID A100-40C"},
		},
	}, "spec", "configuration", "permittedHostDevices")
	if got := PermittedGPUNames(kv); len(got) != 0 {
		t.Fatalf("GPU names = %q, want none", got)
	}
}
