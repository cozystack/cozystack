// SPDX-License-Identifier: Apache-2.0

package option

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
)

func TestGPUCatalogFailuresAreComputationFailures(t *testing.T) {
	boom := errors.New("injected source failure")
	tests := []struct {
		name  string
		setup func() (provider providerFunc)
	}{
		{name: "class list", setup: func() providerFunc {
			dyn := gpuCatalogClient()
			dyn.PrependReactor("list", "gpuclasses", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, boom })
			return GPUClassProvider(dyn, nil)
		}},
		{name: "class conversion", setup: func() providerFunc {
			bad := gpuCatalogClass("a", "example.com/a", "passthrough")
			_ = unstructured.SetNestedField(bad.Object, "many", "spec", "maxCount")
			return GPUClassProvider(gpuCatalogClient(bad), nil)
		}},
		{name: "namespace read", setup: func() providerFunc {
			dyn := gpuCatalogClient()
			dyn.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, boom })
			return GPUClassProvider(dyn, nil)
		}},
		{name: "budget session", setup: func() providerFunc {
			return GPUClassProvider(gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "passthrough")), func(context.Context, string, []string) (GPUBudgetFunc, error) {
				return nil, boom
			})
		}},
		{name: "missing budget view", setup: func() providerFunc {
			return GPUClassProvider(gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "passthrough")), func(context.Context, string, []string) (GPUBudgetFunc, error) {
				return nil, nil
			})
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			items, err := tc.setup()(context.Background(), "tenant-example")
			if items != nil || !gpuClassFailure(err) {
				t.Fatalf("items=%v error=%v, want a sanitized computation failure", items, err)
			}
			if strings.Contains(err.Error(), boom.Error()) {
				t.Errorf("error %q leaks its cause", err)
			}
		})
	}
}

func TestGPUCatalogItemFields(t *testing.T) {
	plain := gpuCatalogClass("h100", "nvidia.com/GH100_H100", "passthrough")
	_ = unstructured.SetNestedMap(plain.Object, map[string]any{"free": int64(5), "maxFreePerNode": int64(4)}, "status")
	_ = unstructured.SetNestedField(plain.Object, int64(3), "spec", "maxCount")
	licensed := gpuCatalogClass("l40s", "nvidia.com/NVIDIA_L40S-24C", "vgpu")
	_ = unstructured.SetNestedField(licensed.Object, "NVIDIA_L40S-24C", "spec", "profile")
	_ = unstructured.SetNestedField(licensed.Object, "24Gi", "spec", "memory")
	noBackend := gpuCatalogClass("nobackend", "", "passthrough")
	ns := newObj(gvrNamespaces.GroupVersion().WithKind("Namespace"), "", "tenant-example", nil)
	ns.SetLabels(map[string]string{"namespace.cozystack.io/vgpu": "true"})
	dyn := gpuCatalogClient(plain, licensed, noBackend, ns)
	items, err := GPUClassProvider(dyn, nil)(context.Background(), "tenant-example")
	if err != nil {
		t.Fatal(err)
	}
	if got := values(items); !reflect.DeepEqual(got, []string{"h100", "l40s"}) {
		t.Fatalf("classes = %v, want the two with a backend", got)
	}
	h100, l40s := items[0], items[1]
	if h100.MaxFreePerNode == nil || *h100.MaxFreePerNode != 4 || h100.Free == nil || *h100.Free != 5 {
		t.Errorf("h100 free/maxFreePerNode = %v/%v, want 5/4", h100.Free, h100.MaxFreePerNode)
	}
	if h100.MaxCount == nil || *h100.MaxCount != 3 {
		t.Errorf("h100 maxCount = %v, want its explicit 3", h100.MaxCount)
	}
	if h100.Description != "nvidia h100, passthrough" {
		t.Errorf("h100 description = %q", h100.Description)
	}
	if l40s.Description != "nvidia l40s, vgpu, NVIDIA_L40S-24C, 24Gi" {
		t.Errorf("l40s description = %q", l40s.Description)
	}
	if l40s.MaxCount == nil || *l40s.MaxCount != 1 {
		t.Errorf("l40s maxCount = %v, want the vGPU default 1", l40s.MaxCount)
	}
}

func TestGPUCatalogSortsByName(t *testing.T) {
	dyn := gpuCatalogClient()
	dyn.PrependReactor("list", "gpuclasses", func(clienttesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvrGPUClasses.GroupVersion().WithKind("GPUClassList"))
		list.Items = []unstructured.Unstructured{*gpuCatalogClass("b", "example.com/b", "passthrough"), *gpuCatalogClass("a", "example.com/a", "passthrough")}
		return true, list, nil
	})
	items, err := GPUClassProvider(dyn, nil)(context.Background(), "tenant-example")
	if err != nil || !reflect.DeepEqual(values(items), []string{"a", "b"}) {
		t.Fatalf("items = %v, error %v, want a then b", values(items), err)
	}
}

func TestGPUCatalogWithoutANamespaceReadsNoNamespace(t *testing.T) {
	dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "vgpu"))
	reads := 0
	dyn.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
		reads++
		return true, nil, errors.New("a namespace name may not be empty")
	})
	items, err := GPUClassProvider(dyn, nil)(context.Background(), "")
	if err != nil || reads != 0 || len(items) != 1 || items[0].RemainingBudget == nil || *items[0].RemainingBudget != 0 {
		t.Fatalf("items=%v reads=%d error=%v, want one unentitled vGPU class and no namespace read", items, reads, err)
	}
}

func TestDefaultProvidersOfferGPUClasses(t *testing.T) {
	dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "passthrough"))
	provider, ok := DefaultProviders(dyn)["gpuclass"]
	if !ok {
		t.Fatal("the default providers have no gpuclass source")
	}
	items, err := provider(context.Background(), "tenant-example")
	if err != nil || !reflect.DeepEqual(values(items), []string{"a"}) {
		t.Fatalf("items = %v, error %v, want the class a", values(items), err)
	}
}
