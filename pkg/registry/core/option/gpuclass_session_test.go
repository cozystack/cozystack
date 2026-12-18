// SPDX-License-Identifier: Apache-2.0

package option

import (
	"context"
	"errors"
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

func TestGPUCatalogFailureHasNoPartialTransport(t *testing.T) {
	dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/a", "passthrough"), gpuCatalogClass("b", "example.com/b", "passthrough"))
	provider := GPUClassProvider(dyn, func(context.Context, string, []string) (GPUBudgetFunc, error) {
		return func(class string) (int64, bool, error) {
			if class == "b" {
				return 0, false, errors.New("private sibling reservation source")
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
	for _, method := range []string{"get", "list", "watch"} {
		t.Run(method, func(t *testing.T) {
			var obj runtime.Object
			var err error
			switch method {
			case "get":
				obj, err = r.Get(ctx, "gpuclass", &metav1.GetOptions{})
			case "list":
				obj, err = r.List(ctx, nil)
			case "watch":
				stream, watchErr := r.Watch(ctx, nil)
				if watchErr != nil {
					err = watchErr
					break
				}
				defer stream.Stop()
				select {
				case event := <-stream.ResultChan():
					status, ok := event.Object.(*metav1.Status)
					if event.Type != watch.Error || !ok || status.Code != 500 || strings.Contains(status.Message, "private sibling") {
						t.Fatalf("initial watch event=%+v", event)
					}
					return
				case <-ctx.Done():
					t.Fatal("watch did not report computation failure")
				}
			}
			if obj != nil || !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "private sibling") {
				t.Fatalf("%s object=%v error=%v", method, obj, err)
			}
		})
	}
}

func TestGPUCatalogSharedBackendWithoutOwnership(t *testing.T) {
	dyn := gpuCatalogClient(gpuCatalogClass("a", "example.com/shared", "passthrough"), gpuCatalogClass("b", "example.com/shared", "passthrough"))
	items, err := GPUClassProvider(dyn, nil)(context.Background(), "tenant-example")
	if err != nil || !reflect.DeepEqual(values(items), []string{"a", "b"}) {
		t.Fatalf("shared backend catalog = %v, error %v, want both classes", items, err)
	}
}
