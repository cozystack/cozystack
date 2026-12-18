package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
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
			errs, _, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), old)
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
	own := gpuReservation(rootTenantNamespace, "vm-instance-example", vmInstanceKind, stored)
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

func releaseGPUClasses(t *testing.T, r *REST, name string) string {
	t.Helper()
	hr := &helmv2.HelmRelease{}
	if err := r.w.Get(context.Background(), client.ObjectKey{Namespace: rootTenantNamespace, Name: "kubernetes-nodes-" + name}, hr); err != nil {
		t.Fatal(err)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(hr.Spec.Values.Raw, &values); err != nil {
		t.Fatal(err)
	}
	return string(values["_gpuClasses"])
}

// The kubernetes-nodes chart takes each class's vendor from the release, so a
// pool keeps rendering after its class is deleted; the API stores the vendor
// with every pool write and hides it from the Application.
func TestWorkerPoolStoresTheVendorOfItsClasses(t *testing.T) {
	r := gpuProducerREST(t, kubernetesNodesKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), vendorClass("h100", "nvidia"))
	ctx := request.WithNamespace(context.Background(), rootTenantNamespace)
	obj, err := r.Create(ctx, gpuApplication(rootTenantNamespace, "example", `{"maxReplicas":1,"gpus":[{"className":"h100"}]}`), nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := releaseGPUClasses(t, r, "example"); got != `{"h100":{"vendor":"nvidia"}}` {
		t.Fatalf("stored _gpuClasses = %s, want the vendor of h100", got)
	}
	if strings.Contains(string(obj.(*appsv1alpha1.Application).Spec.Raw), "_gpuClasses") {
		t.Fatalf("Application shows the stored vendors: %s", obj.(*appsv1alpha1.Application).Spec.Raw)
	}
	_, err = r.Create(ctx, gpuApplication(rootTenantNamespace, "forged", `{"maxReplicas":1,"gpus":[{"className":"h100"}],"_gpuClasses":{"h100":{"vendor":"amd"}}}`), nil, &metav1.CreateOptions{})
	if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "_gpuClasses") {
		t.Fatalf("forged vendor = %v, want a refusal of the reserved key", err)
	}
}

// A pool whose class was deleted is checked the way a VM is: only a class the
// write adds or raises must exist, and an entry that stays needs the vendor
// the release already carries.
func TestWorkerPoolOfADeletedClass(t *testing.T) {
	const snapshot = `,"_gpuClasses":{"gone":{"vendor":"nvidia"}}`
	for _, tc := range []struct {
		name, stored, next, refused, want string
	}{
		{name: "scale down", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]` + snapshot + `}`, next: `{"maxReplicas":1,"gpus":[{"className":"gone"}]}`, want: `{"gone":{"vendor":"nvidia"}}`},
		{name: "another field", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]` + snapshot + `}`, next: `{"maxReplicas":2,"minReplicas":1,"gpus":[{"className":"gone"}]}`, want: `{"gone":{"vendor":"nvidia"}}`},
		{name: "scale up", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]` + snapshot + `}`, next: `{"maxReplicas":3,"gpus":[{"className":"gone"}]}`, refused: "gone"},
		{name: "switch to a missing class", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]` + snapshot + `}`, next: `{"maxReplicas":2,"gpus":[{"className":"missing"}]}`, refused: "missing"},
		{name: "switch to an existing class", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]` + snapshot + `}`, next: `{"maxReplicas":2,"gpus":[{"className":"a"}]}`, want: `{"a":{"vendor":"amd"}}`},
		{name: "no stored vendor", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}]}`, next: `{"maxReplicas":1,"gpus":[{"className":"gone"}]}`, refused: "gone"},
		{name: "a stored vendor of another class", stored: `{"maxReplicas":2,"gpus":[{"className":"gone"}],"_gpuClasses":{"other":{"vendor":"nvidia"}}}`, next: `{"maxReplicas":1,"gpus":[{"className":"gone"}]}`, refused: "gone"},
		{name: "an existing class refreshes the stored vendor", stored: `{"maxReplicas":2,"gpus":[{"className":"a"}],"_gpuClasses":{"a":{"vendor":"nvidia"}}}`, next: `{"maxReplicas":2,"gpus":[{"className":"a"}]}`, want: `{"a":{"vendor":"amd"}}`},
		{name: "a release written before the stored vendor", stored: `{"maxReplicas":2,"gpus":[{"className":"a"}]}`, next: `{"maxReplicas":2,"gpus":[{"className":"a"}]}`, want: `{"a":{"vendor":"amd"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := gpuReservation(rootTenantNamespace, "kubernetes-nodes-example", kubernetesNodesKind, tc.stored)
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
			if got := releaseGPUClasses(t, r, "example"); got != tc.want {
				t.Fatalf("stored _gpuClasses = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestWorkerPoolRefusesAForgedVendorOnUpdate(t *testing.T) {
	own := gpuReservation(rootTenantNamespace, "kubernetes-nodes-example", kubernetesNodesKind, `{"maxReplicas":1,"gpus":[{"className":"a"}]}`)
	own.UID, own.ResourceVersion = "original", "7"
	r := gpuProducerREST(t, kubernetesNodesKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), own, vendorClass("a", "amd"))
	app := gpuApplication(rootTenantNamespace, "example", `{"maxReplicas":1,"gpus":[{"className":"a"}],"_gpuClasses":{"a":{"vendor":"nvidia"}}}`)
	info := concurrencyObjectInfo{transform: func(context.Context, runtime.Object) (runtime.Object, error) { return app.DeepCopy(), nil }}
	_, _, err := r.Update(request.WithNamespace(context.Background(), rootTenantNamespace), "example", info, nil, nil, false, &metav1.UpdateOptions{})
	if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "_gpuClasses") {
		t.Fatalf("forged vendor = %v, want a refusal of the reserved key", err)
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
		name, kind, old, next, refused, want string
	}{
		{name: "VM adds it", kind: vmInstanceKind, next: `{"gpus":[{"className":"leaving"}]}`, refused: "GPUClass leaving is being deleted; a VM can name only an existing class"},
		{name: "VM raises it", kind: vmInstanceKind, old: `{"gpus":[{"className":"leaving"}]}`, next: `{"gpus":[{"className":"leaving","count":2}]}`, refused: "GPUClass leaving is being deleted; a VM can name only an existing class"},
		{name: "VM keeps it", kind: vmInstanceKind, old: `{"runStrategy":"Always","gpus":[{"className":"leaving"}]}`, next: `{"runStrategy":"Halted","gpus":[{"className":"leaving"}]}`},
		{name: "pool adds it", kind: kubernetesNodesKind, next: `{"maxReplicas":1,"gpus":[{"className":"leaving"}]}`, refused: "GPUClass leaving is being deleted; a worker pool can name only an existing class"},
		{name: "pool raises it", kind: kubernetesNodesKind, old: `{"maxReplicas":1,"gpus":[{"className":"leaving"}],"_gpuClasses":{"leaving":{"vendor":"nvidia"}}}`, next: `{"maxReplicas":2,"gpus":[{"className":"leaving"}]}`, refused: "GPUClass leaving is being deleted; a worker pool can name only an existing class"},
		{name: "pool keeps it", kind: kubernetesNodesKind, old: `{"maxReplicas":2,"gpus":[{"className":"leaving"}],"_gpuClasses":{"leaving":{"vendor":"nvidia"}}}`, next: `{"maxReplicas":1,"gpus":[{"className":"leaving"}]}`},
		{name: "pool keeps it without a stored vendor", kind: kubernetesNodesKind, old: `{"maxReplicas":2,"gpus":[{"className":"leaving"}]}`, next: `{"maxReplicas":1,"gpus":[{"className":"leaving"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, nil), vendorClass("leaving", "amd"))
			markDeleting(t, r, "leaving")
			var old []byte
			if tc.old != "" {
				old = []byte(tc.old)
			}
			errs, vendors, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), old)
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
			if tc.kind == kubernetesNodesKind && vendors["leaving"].Vendor != "amd" {
				t.Fatalf("stored vendor = %q, want the live class's", vendors["leaving"].Vendor)
			}
		})
	}
}
