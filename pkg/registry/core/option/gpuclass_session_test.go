// SPDX-License-Identifier: Apache-2.0

package option

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/endpoints/request"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/klog/v2"
)

func gpuCatalogClass(name, resourceName, mode string) *unstructured.Unstructured {
	obj := newObj(gvrGPUClasses.GroupVersion().WithKind("GPUClass"), "", name, map[string]any{
		"vendor": "nvidia", "model": name, "mode": mode,
		"source": map[string]any{"devicePlugin": map[string]any{"resourceName": resourceName}},
	})
	obj.SetUID(types.UID(name + "-uid"))
	return obj
}

func gpuCatalogClient(objects ...runtime.Object) *dynamicfake.FakeDynamicClient {
	kinds := listKinds()
	kinds[gvrGPUClasses] = "GPUClassList"
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, objects...)
}

func TestGPUCatalogSharedSessionAndCurrentClasses(t *testing.T) {
	a := gpuCatalogClass("a", "example.com/a", "passthrough")
	b := gpuCatalogClass("b", "example.com/b", "passthrough")
	_ = unstructured.SetNestedField(a.Object, int64(3), "status", "free")
	_ = unstructured.SetNestedField(a.Object, int64(2), "status", "maxFreePerNode")
	pending := gpuCatalogClass("pending", "example.com/pending", "passthrough")
	renamed := gpuCatalogClass("renamed", "example.com/new", "passthrough")
	blocked := gpuCatalogClass("blocked", "example.com/blocked", "passthrough")
	_ = unstructured.SetNestedSlice(blocked.Object, []any{map[string]any{"type": "ResourceNameNotPermitted", "status": "True"}}, "status", "conditions")
	dyn := gpuCatalogClient(a, b, pending, renamed, blocked)
	sessions, queries := 0, []string{}
	provider := GPUClassProvider(dyn, func(_ context.Context, namespace string, classes []string) (GPUBudgetFunc, error) {
		sessions++
		if namespace != "tenant-example" || !reflect.DeepEqual(classes, []string{"a", "b", "pending", "renamed"}) {
			t.Fatalf("session namespace=%q classes=%v", namespace, classes)
		}
		return func(class string) (int64, bool, error) {
			queries = append(queries, class)
			return 0, class == "a", nil
		}, nil
	})
	items, err := provider(context.Background(), "tenant-example")
	if err != nil || sessions != 1 || !reflect.DeepEqual(values(items), []string{"a", "b", "pending", "renamed"}) || !reflect.DeepEqual(queries, []string{"a", "b", "pending", "renamed"}) {
		t.Fatalf("items=%v sessions=%d queries=%v err=%v", items, sessions, queries, err)
	}
	if items[0].RemainingBudget == nil || *items[0].RemainingBudget != 0 || items[1].RemainingBudget != nil || items[0].Free == nil || *items[0].Free != 3 {
		t.Fatalf("finite-zero/unbounded/free fields=%+v", items)
	}
}

func TestGPUCatalogIneligibleDoesNotReadBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		objs []runtime.Object
		want int
	}{
		{name: "empty"},
		{name: "unentitled vgpu", objs: []runtime.Object{gpuCatalogClass("a", "example.com/a", "vgpu")}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			items, err := GPUClassProvider(gpuCatalogClient(tc.objs...), func(context.Context, string, []string) (GPUBudgetFunc, error) {
				reads++
				return nil, errors.New("irrelevant quota source")
			})(context.Background(), "tenant-example")
			if err != nil || reads != 0 || len(items) != tc.want {
				t.Fatalf("items=%v reads=%d err=%v", items, reads, err)
			}
			if tc.want > 0 && (items[0].RemainingBudget == nil || *items[0].RemainingBudget != 0) {
				t.Fatalf("unentitled remaining=%v", items[0].RemainingBudget)
			}
		})
	}
}

func TestGPUCatalogFailureDropsOnlyTheGPUClassOption(t *testing.T) {
	dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "passthrough"), gpuCatalogClass("b", "example.com/b", "passthrough"))
	provider := GPUClassProvider(dyn, func(context.Context, string, []string) (GPUBudgetFunc, error) {
		return func(class string) (int64, bool, error) {
			if class == "b" {
				return 0, false, errors.New("private sibling release source")
			}
			return 2, true, nil
		}, nil
	})
	r := NewREST(map[string]providerFunc{
		"a-good": func(context.Context, string) ([]corev1alpha1.OptionItem, error) {
			return []corev1alpha1.OptionItem{{Value: "good"}}, nil
		},
		"gpuclass": provider,
	})
	ctx, cancel := context.WithTimeout(request.WithNamespace(context.Background(), "tenant-example"), 5*time.Second)
	defer cancel()

	t.Run("get fails", func(t *testing.T) {
		obj, err := r.Get(ctx, "gpuclass", &metav1.GetOptions{})
		if obj != nil || !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "private sibling") {
			t.Fatalf("object=%v error=%v", obj, err)
		}
	})
	t.Run("list keeps the other sources and logs the cause", func(t *testing.T) {
		var buf bytes.Buffer
		fs := flag.NewFlagSet("klog", flag.ContinueOnError)
		klog.InitFlags(fs)
		_ = fs.Set("logtostderr", "false")
		klog.SetOutput(&buf)
		defer func() {
			klog.SetOutput(io.Discard)
			_ = fs.Set("logtostderr", "true")
		}()
		obj, err := r.List(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		klog.Flush()
		if got := buf.String(); !strings.Contains(got, "option provider failed") || !strings.Contains(got, "private sibling release source") {
			t.Fatalf("log = %q, want the failing source and its cause at the default verbosity", got)
		}
		if got := optionNames(obj.(*corev1alpha1.OptionList)); !reflect.DeepEqual(got, []string{"a-good"}) {
			t.Fatalf("listed %v, want only a-good", got)
		}
	})
	t.Run("watch keeps the other sources", func(t *testing.T) {
		stream, err := r.Watch(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Stop()
		select {
		case event := <-stream.ResultChan():
			if option, ok := event.Object.(*corev1alpha1.Option); event.Type != watch.Added || !ok || option.Name != "a-good" {
				t.Fatalf("initial watch event=%+v", event)
			}
		case <-ctx.Done():
			t.Fatal("watch sent no event")
		}
	})
}

func optionNames(list *corev1alpha1.OptionList) []string {
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	return names
}

func TestGPUCatalogSharedBackendWithoutOwnership(t *testing.T) {
	dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/shared", "passthrough"), gpuCatalogClass("b", "example.com/shared", "passthrough"))
	items, err := GPUClassProvider(dyn, nil)(context.Background(), "tenant-example")
	if err != nil || !reflect.DeepEqual(values(items), []string{"a", "b"}) {
		t.Fatalf("shared backend catalog = %v, error %v, want both classes", items, err)
	}
}

// Every authenticated user reads the catalog, so an item says nothing about
// a node: not its name, its address or its own count.
func TestGPUCatalogNamesNoNode(t *testing.T) {
	node := newObj(gvrNodes.GroupVersion().WithKind("Node"), "", "gpu-node-7", nil)
	_ = unstructured.SetNestedSlice(node.Object, []any{map[string]any{"type": "InternalIP", "address": "192.0.2.17"}}, "status", "addresses")
	_ = unstructured.SetNestedMap(node.Object, map[string]any{"nvidia.com/GH100_H100": "8"}, "status", "allocatable")
	class := gpuCatalogClass("h100", "nvidia.com/GH100_H100", "passthrough")
	_ = unstructured.SetNestedMap(class.Object, map[string]any{"free": int64(8), "maxFreePerNode": int64(8)}, "status")
	items, err := GPUClassProvider(gpuCatalogClient(node, class), nil)(context.Background(), "tenant-acme")
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %v, %v, want the one class", items, err)
	}
	raw, _ := json.Marshal(items)
	for _, leak := range []string{"gpu-node-7", "192.0.2.17", "nodeName", "nodes"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("items %s carry %q", raw, leak)
		}
	}
}

// A class being deleted refuses every new VM, so the catalog leaves it out.
func TestGPUCatalogLeavesOutADeletingClass(t *testing.T) {
	deleting := gpuCatalogClass("h100", "nvidia.com/GH100_H100", "passthrough")
	now := metav1.Now()
	deleting.SetDeletionTimestamp(&now)
	deleting.SetFinalizers([]string{"example.com/keep"})
	items, err := GPUClassProvider(gpuCatalogClient(deleting, gpuCatalogClass("a", "example.com/a", "passthrough")), nil)(context.Background(), "tenant-acme")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Value != "a" {
		t.Errorf("items = %v, want only class a", items)
	}
}
