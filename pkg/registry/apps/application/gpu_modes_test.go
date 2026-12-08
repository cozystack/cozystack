package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestWorkerGPUClassModesBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name, kind, class, mode, message string
		readFailure                      bool
	}{
		{name: "worker vgpu", kind: kubernetesNodesKind, class: "l40s", mode: "vgpu", message: "is vGPU"},
		{name: "worker missing class", kind: kubernetesNodesKind, class: "missing", message: "GPUClass missing does not exist; a worker pool can name only an existing class, whose mode decides what the pool may take"},
		{name: "worker read failure", kind: kubernetesNodesKind, class: "l40s", mode: "passthrough", readFailure: true},
		{name: "worker passthrough", kind: kubernetesNodesKind, class: "h100", mode: "passthrough"},
		{name: "VM vgpu", kind: vmInstanceKind, class: "l40s", mode: "vgpu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := 0
			root := tenantHelmRelease(t, "root", "tenant-root", nil)
			r := gpuProducerREST(t, tc.kind, &writes, root)
			if tc.mode != "" {
				class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: tc.class}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUMode(tc.mode)}}
				if err := r.w.Create(context.Background(), class); err != nil {
					t.Fatal(err)
				}
			}
			if tc.readFailure {
				r.w = interceptor.NewClient(r.w, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*cozyv1alpha1.GPUClass); ok {
						return errors.New("catalog source unavailable")
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			raw, err := json.Marshal(map[string]any{"gpus": []map[string]any{{"className": tc.class}}, "maxReplicas": 1})
			if err != nil {
				t.Fatal(err)
			}
			app := &appsv1alpha1.Application{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "tenant-root"}, Spec: &apiextv1.JSON{Raw: raw}}
			writes = 0
			past := errors.New("past mode validation")
			_, err = r.Create(request.WithNamespace(context.Background(), "tenant-root"), app, func(context.Context, runtime.Object) error { return past }, &metav1.CreateOptions{})
			switch {
			case tc.readFailure:
				if !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "catalog source unavailable") {
					t.Fatalf("read failure = %v, want sanitized 500", err)
				}
			case tc.message != "":
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.message) {
					t.Fatalf("mode refusal = %v, want 422 containing %q", err, tc.message)
				}
			default:
				if !errors.Is(err, past) {
					t.Fatalf("eligible class = %v, want downstream validation", err)
				}
			}
			if writes != 0 {
				t.Fatalf("backend writes = %d, want zero before validation completes", writes)
			}
		})
	}
}
