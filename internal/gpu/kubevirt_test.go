/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gpu

import (
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
)

func TestPermittedResourceNames(t *testing.T) {
	kv := &unstructured.Unstructured{Object: map[string]any{}}
	if got, err := PermittedResourceNames(kv); err != nil || got != nil {
		t.Fatalf("an unset table permits everything, got %v, %v", got, err)
	}
	_ = unstructured.SetNestedField(kv.Object, map[string]any{}, "spec", "configuration", "permittedHostDevices")
	if got, err := PermittedResourceNames(kv); err != nil || got == nil || got.Len() != 0 {
		t.Fatalf("an empty table permits nothing, got %v, %v", got, err)
	}
	_ = unstructured.SetNestedField(kv.Object, map[string]any{
		"pciHostDevices": []any{
			map[string]any{"pciVendorSelector": "10de:26B9", "resourceName": "nvidia.com/L40S"},
			map[string]any{"pciVendorSelector": "15B3:101E", "resourceName": "nvidia.com/hostdev"},
		},
		"mediatedDevices": []any{
			map[string]any{"mdevNameSelector": "GRID A100-40C", "resourceName": "nvidia.com/GRID_A100-40C"},
			"not an object",
			nil,
		},
		"usb": []any{map[string]any{"resourceName": "kubevirt.io/usb"}},
	}, "spec", "configuration", "permittedHostDevices")

	want := sets.New("nvidia.com/L40S", "nvidia.com/hostdev", "nvidia.com/GRID_A100-40C")
	if got, err := PermittedResourceNames(kv); err != nil || !got.Equal(want) {
		t.Fatalf("permitted = %v, %v, want %v", sets.List(got), err, want)
	}
}

// A table the CR does not hold as an object cannot be read; treating it as
// unset would permit every resource name.
func TestPermittedResourceNamesRefusesATableThatIsNotAnObject(t *testing.T) {
	for name, table := range map[string]any{"string": "all", "list": []any{"a"}, "number": int64(1), "bool": true} {
		kv := &unstructured.Unstructured{Object: map[string]any{}}
		_ = unstructured.SetNestedField(kv.Object, table, "spec", "configuration", "permittedHostDevices")
		if got, err := PermittedResourceNames(kv); err == nil || got != nil {
			t.Fatalf("%s: got %v, %v, want an error and no set", name, got, err)
		}
	}
	kv := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"configuration": "off"}}}
	if got, err := PermittedResourceNames(kv); err == nil || got != nil {
		t.Fatalf("configuration is not an object: got %v, %v, want an error", got, err)
	}
}

// KubeVirt reads a null table as unset.
func TestPermittedResourceNamesReadsNullAsUnset(t *testing.T) {
	kv := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"configuration": map[string]any{"permittedHostDevices": nil}}}}
	if got, err := PermittedResourceNames(kv); err != nil || got != nil {
		t.Fatalf("a null table: got %v, %v, want unset", got, err)
	}
}

// No caller asks about an empty resource name, so an entry without one adds
// nothing to the set.
func TestPermittedResourceNamesSkipsAnEntryWithoutAName(t *testing.T) {
	kv := &unstructured.Unstructured{Object: map[string]any{}}
	_ = unstructured.SetNestedField(kv.Object, map[string]any{
		"pciHostDevices": []any{
			map[string]any{"pciVendorSelector": "10DE:26B9", "resourceName": ""},
			map[string]any{"pciVendorSelector": "10DE:2335"},
		},
	}, "spec", "configuration", "permittedHostDevices")
	if got, err := PermittedResourceNames(kv); err != nil || got == nil || got.Len() != 0 {
		t.Fatalf("permitted = %q, %v, want a set table with no names", sets.List(got), err)
	}
}

func TestPermittedGPUNames(t *testing.T) {
	kv := &unstructured.Unstructured{Object: map[string]any{}}
	if got := PermittedGPUNames(kv); got != nil {
		t.Fatalf("an unset table names no GPU, got %v", got)
	}
	_ = unstructured.SetNestedField(kv.Object, map[string]any{
		"pciHostDevices": []any{
			map[string]any{"pciVendorSelector": "10de:26B9", "resourceName": "nvidia.com/L40S"},
			map[string]any{"pciVendorSelector": "10DE:2335", "resourceName": "nvidia.com/H200"},
			map[string]any{"pciVendorSelector": "15B3:101E", "resourceName": "nvidia.com/hostdev"},
		},
		"mediatedDevices": []any{
			map[string]any{"mdevNameSelector": "GRID A100-40C", "resourceName": "nvidia.com/GRID_A100-40C"},
		},
	}, "spec", "configuration", "permittedHostDevices")
	got := PermittedGPUNames(kv)
	slices.Sort(got)
	if want := []string{"nvidia.com/GRID_A100-40C", "nvidia.com/H200", "nvidia.com/L40S"}; !slices.Equal(got, want) {
		t.Fatalf("GPU names = %v, want %v: the 10DE PCI and mdev entries, not the NIC", got, want)
	}
}
