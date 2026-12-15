package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestWorkerGPUClassModesBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		name, kind, class, mode, message string
		readFailure, paused              bool
	}{
		{name: "worker vgpu", kind: kubernetesNodesKind, class: "l40s", mode: "vgpu", message: "is vGPU"},
		{name: "worker vgpu, created paused", kind: kubernetesNodesKind, class: "l40s", mode: "vgpu", paused: true},
		{name: "worker missing class", kind: kubernetesNodesKind, class: "missing", message: "GPUClass missing does not exist; a worker pool can name only an existing class, whose mode decides what the pool may take"},
		{name: "worker read failure", kind: kubernetesNodesKind, class: "l40s", mode: "passthrough", readFailure: true},
		{name: "worker passthrough", kind: kubernetesNodesKind, class: "h100", mode: "passthrough"},
		{name: "VM vgpu", kind: vmInstanceKind, class: "l40s", mode: "vgpu"},
		{name: "VM missing class", kind: vmInstanceKind, class: "missing", message: "GPUClass missing does not exist; a VM can name only an existing class"},
		{name: "VM read failure", kind: vmInstanceKind, class: "l40s", mode: "passthrough", readFailure: true},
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
			replicas := 1
			if tc.paused {
				replicas = 0
			}
			raw, err := json.Marshal(map[string]any{"gpus": []map[string]any{{"className": tc.class}}, "maxReplicas": replicas})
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

// A VM whose class was deleted keeps the entries it was stored with, so it can
// still be stopped or edited; only a class the write adds or raises must exist.
func TestVMGPUClassMustExistOnlyWhereTheWriteAddsIt(t *testing.T) {
	for _, tc := range []struct {
		name, old, next string
		refused         string
	}{
		{name: "create naming an existing class", next: `{"gpus":[{"className":"a"}]}`},
		{name: "create naming a missing class", next: `{"gpus":[{"className":"gone"}]}`, refused: "gone"},
		{name: "unchanged entries of a deleted class", old: `{"runStrategy":"Always","gpus":[{"className":"gone","count":2}]}`, next: `{"runStrategy":"Halted","gpus":[{"className":"gone","count":2}]}`},
		{name: "fewer units of a deleted class", old: `{"gpus":[{"className":"gone","count":2}]}`, next: `{"gpus":[{"className":"gone"}]}`},
		{name: "more units of a deleted class", old: `{"gpus":[{"className":"gone"}]}`, next: `{"gpus":[{"className":"gone","count":2}]}`, refused: "gone"},
		{name: "switch to a missing class", old: `{"gpus":[{"className":"a"}]}`, next: `{"gpus":[{"className":"missing"}]}`, refused: "missing"},
		{name: "a missing class next to a stored one", old: `{"gpus":[{"className":"a"}]}`, next: `{"gpus":[{"className":"a"},{"className":"missing"}]}`, refused: "missing"},
		{name: "a deleted class kept next to a switch to an existing one", old: `{"gpus":[{"className":"gone"},{"className":"b"}]}`, next: `{"gpus":[{"className":"gone"},{"className":"a"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil))
			for _, name := range []string{"a", "b"} {
				class := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cozyv1alpha1.GPUClassSpec{Mode: cozyv1alpha1.GPUModePassthrough}}
				if err := r.w.Create(context.Background(), class); err != nil {
					t.Fatal(err)
				}
			}
			var old []byte
			if tc.old != "" {
				old = []byte(tc.old)
			}
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), old)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused == "" {
				if len(errs) > 0 {
					t.Fatalf("errs = %v, want the write to pass", errs)
				}
				return
			}
			want := "GPUClass " + tc.refused + " does not exist; a VM can name only an existing class"
			if len(errs) != 1 || errs[0].Field != "spec.gpus" || !strings.Contains(errs[0].Error(), want) {
				t.Fatalf("errs = %v, want one error on spec.gpus containing %q", errs, want)
			}
		})
	}
}

func TestVMWithADeletedClassCanBeStopped(t *testing.T) {
	stored := `{"runStrategy":"Always","gpus":[{"className":"gone"}]}`
	own := gpuRelease(rootTenantNamespace, "vm-instance-example", vmInstanceKind, stored)
	own.UID, own.ResourceVersion = "original", "7"
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), own)
	writes := 0
	wrapped := interceptor.NewClient(r.w, interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		writes++
		return c.Update(ctx, obj, opts...)
	}})
	r.c, r.w = wrapped, wrapped
	app := gpuApplication(rootTenantNamespace, "example", `{"runStrategy":"Halted","gpus":[{"className":"gone"}]}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
	if _, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{}); err != nil || writes != 1 {
		t.Fatalf("stopping a VM of a deleted class: err=%v writes=%d, want stored", err, writes)
	}
}

func vendorClass(name, vendor string) *cozyv1alpha1.GPUClass {
	class := gpuClass(name)
	class.Spec.Vendor = vendor
	return class
}

// A pool whose class was deleted is checked the way a VM is: only a class the
// write adds or raises must exist.
func TestWorkerPoolOfADeletedClass(t *testing.T) {
	for _, tc := range []struct {
		name, stored, next, refused string
	}{
		{name: "scale down", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]}`, next: `{"maxReplicas":1,"gpus":[{"className":"gone"}]}`},
		{name: "another field", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]}`, next: `{"maxReplicas":2,"minReplicas":1,"gpus":[{"className":"gone"}]}`},
		{name: "scale up", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]}`, next: `{"maxReplicas":3,"gpus":[{"className":"gone"}]}`, refused: "gone"},
		{name: "switch to a missing class", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]}`, next: `{"maxReplicas":2,"gpus":[{"className":"missing"}]}`, refused: "missing"},
		{name: "switch to an existing class", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]}`, next: `{"maxReplicas":2,"gpus":[{"className":"a"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := gpuRelease(rootTenantNamespace, "kubernetes-nodes-example", kubernetesNodesKind, tc.stored)
			own.UID, own.ResourceVersion = "original", "7"
			r := gpuProducerREST(t, kubernetesNodesKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), own, vendorClass("a", "amd"))
			app := gpuApplication(rootTenantNamespace, "example", tc.next)
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused != "" {
				want := "GPUClass " + tc.refused + " does not exist; a worker pool can name only an existing class"
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want 422 containing %q", err, want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// markDeleting deletes a class a finalizer holds, so it stays with a
// deletionTimestamp.
func markDeleting(t *testing.T, r *REST, name string) {
	t.Helper()
	class := &cozyv1alpha1.GPUClass{}
	if err := r.w.Get(context.Background(), client.ObjectKey{Name: name}, class); err != nil {
		t.Fatal(err)
	}
	class.Finalizers = []string{"example.com/hold"}
	if err := r.w.Update(context.Background(), class); err != nil {
		t.Fatal(err)
	}
	if err := r.w.Delete(context.Background(), class); err != nil {
		t.Fatal(err)
	}
}

// A class being deleted refuses new workers at VMI admission, so the API
// treats it as gone for an entry the write adds or raises.
func TestGPUClassBeingDeletedIsRefusedWhereTheWriteAddsIt(t *testing.T) {
	for _, tc := range []struct {
		name, kind, old, next, refused string
	}{
		{name: "VM adds it", kind: vmInstanceKind, next: `{"gpus":[{"className":"leaving"}]}`, refused: "GPUClass leaving is being deleted; a VM can name only an existing class"},
		{name: "VM raises it", kind: vmInstanceKind, old: `{"gpus":[{"className":"leaving"}]}`, next: `{"gpus":[{"className":"leaving","count":2}]}`, refused: "GPUClass leaving is being deleted; a VM can name only an existing class"},
		{name: "VM keeps it", kind: vmInstanceKind, old: `{"runStrategy":"Always","gpus":[{"className":"leaving"}]}`, next: `{"runStrategy":"Halted","gpus":[{"className":"leaving"}]}`},
		{name: "pool adds it", kind: kubernetesNodesKind, next: `{"maxReplicas":1,"gpus":[{"className":"leaving"}]}`, refused: "GPUClass leaving is being deleted; a worker pool can name only an existing class"},
		{name: "pool raises it", kind: kubernetesNodesKind, old: `{"maxReplicas":1,"gpus":[{"className":"leaving"}]}`, next: `{"maxReplicas":2,"gpus":[{"className":"leaving"}]}`, refused: "GPUClass leaving is being deleted; a worker pool can name only an existing class"},
		{name: "pool keeps it", kind: kubernetesNodesKind, old: `{"maxReplicas":2,"gpus":[{"className":"leaving"}]}`, next: `{"maxReplicas":1,"gpus":[{"className":"leaving"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), vendorClass("leaving", "amd"))
			markDeleting(t, r, "leaving")
			var old []byte
			if tc.old != "" {
				old = []byte(tc.old)
			}
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), old)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused != "" {
				if len(errs) != 1 || errs[0].Field != "spec.gpus" || !strings.Contains(errs[0].Error(), tc.refused) {
					t.Fatalf("errs = %v, want one error on spec.gpus containing %q", errs, tc.refused)
				}
				return
			}
			if len(errs) > 0 {
				t.Fatalf("errs = %v, want the write to pass", errs)
			}
		})
	}
}

// The refusal of an unreadable class names no cause, so the cause goes to
// the log.
func TestGPUClassReadFailureIsLogged(t *testing.T) {
	var buf bytes.Buffer
	fs := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(fs)
	_ = fs.Set("logtostderr", "false")
	klog.SetOutput(&buf)
	defer func() {
		klog.SetOutput(io.Discard)
		_ = fs.Set("logtostderr", "true")
	}()
	r := gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil))
	r.w = interceptor.NewClient(r.w, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*cozyv1alpha1.GPUClass); ok {
			return errors.New("catalog source unavailable")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	_, err := r.Create(request.WithNamespace(context.Background(), rootTenantNamespace), gpuApplication(rootTenantNamespace, "example", `{"gpus":[{"className":"l40s"}]}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsInternalError(err) {
		t.Fatalf("err = %v, want a 500", err)
	}
	klog.Flush()
	if got := buf.String(); !strings.Contains(got, "catalog source unavailable") || !strings.Contains(got, `class="l40s"`) {
		t.Fatalf("log = %q, want the read error and the class name", got)
	}
}

// A pool on a class name the hoster reused for a vGPU class can still be
// paused: demand that drops to zero under the class passes the vGPU check.
// Kept non-zero demand is still refused, since a rollout would start
// workers on the vGPU class.
func TestWorkerPoolOnAReusedVGPUClassName(t *testing.T) {
	for _, tc := range []struct {
		name, next string
		refused    bool
	}{
		{name: "paused", next: `{"maxReplicas":0,"gpus":[{"className":"a"}]}`},
		{name: "scaled down but running", next: `{"maxReplicas":1,"gpus":[{"className":"a"}]}`, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := gpuRelease(rootTenantNamespace, "kubernetes-nodes-example", kubernetesNodesKind, `{"maxReplicas":2,"gpus":[{"className":"a"}]}`)
			own.UID, own.ResourceVersion = "original", "7"
			reused := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: cozyv1alpha1.GPUClassSpec{Vendor: "nvidia", Mode: cozyv1alpha1.GPUModeVGPU}}
			r := gpuProducerREST(t, kubernetesNodesKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), own, reused)
			app := gpuApplication(rootTenantNamespace, "example", tc.next)
			info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
			_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
			if tc.refused {
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "GPUClass a is vGPU") {
					t.Fatalf("err = %v, want 422 naming the vGPU class", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
