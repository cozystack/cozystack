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

package webhook

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
)

// readKind names what a read targets, so a test fails one source at a time.
func readKind(obj client.Object) string {
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		return o.GetKind()
	case *corev1.Namespace:
		return "Namespace"
	case *corev1.ServiceAccount:
		return "ServiceAccount"
	}
	return ""
}

func failReads(h *Handler, kind string, err error) {
	h.Reader = interceptor.NewClient(h.Reader.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if readKind(obj) == kind {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*cozyv1alpha1.GPUClassList); ok && kind == "GPUClassList" {
				return err
			}
			return c.List(ctx, list, opts...)
		},
	})
}

func expectCode(t *testing.T, resp admission.Response, code int32) {
	t.Helper()
	if resp.Allowed || resp.Result == nil || resp.Result.Code != code {
		t.Fatalf("response = allowed %v, result %+v, want a refusal with code %d", resp.Allowed, resp.Result, code)
	}
}

func TestMutateVMIFailedReadsAreServerErrors(t *testing.T) {
	boom := errors.New("injected read failure")
	for _, kind := range []string{"GPUClassList", "Namespace", "KubeVirt"} {
		t.Run(kind, func(t *testing.T) {
			h := newHandler(t, namespace(false), kubeVirt(h100RN), class("h100", passthrough, h100RN))
			failReads(h, kind, boom)
			expectCode(t, h.MutateVMI(ctx, request(t, admissionv1.Create, vmi(`[{"className":"h100"}]`, nil))), http.StatusInternalServerError)
		})
	}
}

func TestMutateVMIAdmitsWhenTheKubeVirtKindIsNotServed(t *testing.T) {
	h := newHandler(t, namespace(false), class("h100", passthrough, h100RN))
	failReads(h, "KubeVirt", &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "kubevirt.io", Kind: "KubeVirt"}, SearchedVersions: []string{"v1"}})
	obj := vmi(`[{"className":"h100"}]`, nil)
	resp := h.MutateVMI(ctx, request(t, admissionv1.Create, obj))
	expectAllowed(t, resp)
	if got := gpusOf(t, patched(t, obj, resp)); len(got) != 1 {
		t.Errorf("gpus = %v, want one entry", got)
	}
}

func TestMutateVMIRefusesAnObjectThatIsNotJSON(t *testing.T) {
	req := request(t, admissionv1.Create, vmi("", nil))
	req.Object.Raw = []byte("{")
	expectCode(t, newHandler(t).MutateVMI(ctx, req), http.StatusBadRequest)
}

func TestMutateVMIGPUResourcesAreRefusedInRequests(t *testing.T) {
	h := newHandler(t, namespace(false), kubeVirt(h100RN), class("h100", passthrough, h100RN))
	spec := func(requests map[string]any) map[string]any {
		return map[string]any{"domain": map[string]any{"devices": map[string]any{}, "resources": map[string]any{"requests": requests}}}
	}
	expectDenied(t, h.MutateVMI(ctx, request(t, admissionv1.Create, vmi(`[{"className":"h100"}]`, spec(map[string]any{h100RN: "1"})))), "resources "+h100RN)
	expectAllowed(t, h.MutateVMI(ctx, request(t, admissionv1.Create, vmi(`[{"className":"h100"}]`, spec(map[string]any{"memory": "1Gi"})))))
}

func TestMutateLauncherRefusesAnObjectThatIsNotJSON(t *testing.T) {
	req := request(t, admissionv1.Create, launcher())
	req.Object.Raw = []byte("{")
	expectCode(t, newHandler(t).MutateLauncher(ctx, req), http.StatusBadRequest)
}

func TestMutateLauncherOnlyMutatesCreate(t *testing.T) {
	pod := snapshotPod()
	resp := newHandler(t, snapshotVMI()).MutateLauncher(ctx, request(t, admissionv1.Update, pod))
	expectAllowed(t, resp)
	if len(resp.Patches) != 0 {
		t.Errorf("an update was patched: %v", resp.Patches)
	}
}

func TestMutateLauncherLeavesAnUnmarkedPodAlone(t *testing.T) {
	h := newHandler(t, storedVMIWithTolerations(`[{"className":"h100"}]`, tolerationsJSON(t, tolerateGPU.Toleration())))
	pod := launcher()
	pod["metadata"].(map[string]any)["labels"] = map[string]any{"kubevirt.io": "virt-launcher"}
	resp := h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))
	expectAllowed(t, resp)
	if len(resp.Patches) != 0 {
		t.Errorf("an unmarked pod was patched: %v", resp.Patches)
	}
}

func TestMutateLauncherWritesTheSnapshotOntoAPodWithoutAnnotations(t *testing.T) {
	pod := snapshotPod()
	delete(pod["metadata"].(map[string]any), "annotations")
	resp := newHandler(t, snapshotVMI()).MutateLauncher(ctx, request(t, admissionv1.Create, pod))
	if got := annotationOf(t, patched(t, pod, resp)); got != admittedUsage {
		t.Errorf("snapshot = %q, want %s", got, admittedUsage)
	}
}

func TestMutateLauncherAddsEachAdmittedTolerationToABarePod(t *testing.T) {
	h := newHandler(t, storedVMIWithTolerations(`[{"className":"h100"}]`, tolerationsJSON(t, tolerateGPU.Toleration(), tolerateMain.Toleration())))
	pod := launcher()
	got := tolerationsOf(t, patched(t, pod, h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))))
	want := []corev1.Toleration{tolerateGPU.Toleration(), tolerateMain.Toleration()}
	if !slices.Equal(got, want) {
		t.Errorf("tolerations = %v, want %v", got, want)
	}
}

func TestMutateLauncherFailedReadsAreServerErrors(t *testing.T) {
	boom := errors.New("injected read failure")
	for _, kind := range []string{"ServiceAccount", "VirtualMachineInstance", "GPUClassList", "KubeVirt"} {
		t.Run(kind, func(t *testing.T) {
			h := newHandler(t, snapshotVMI(), kubeVirt(h100RN), class("h100", passthrough, h100RN))
			failReads(h, kind, boom)
			expectCode(t, h.MutateLauncher(ctx, request(t, admissionv1.Create, snapshotPod())), http.StatusInternalServerError)
		})
	}
}

// Each case is a pod whose snapshot request reaches the webhook with the
// right identity, but whose owner or VMI does not vouch for it.
func TestMutateLauncherStripsASnapshotNobodyVouchesFor(t *testing.T) {
	owner := func(apiVersion, kind string, uid types.UID) []any {
		return []any{map[string]any{"apiVersion": apiVersion, "kind": kind, "name": "vm1", "uid": string(uid)}}
	}
	tests := []struct {
		name  string
		setup func(v *unstructured.Unstructured, pod map[string]any) []client.Object
	}{
		{name: "owner of another API group", setup: func(_ *unstructured.Unstructured, pod map[string]any) []client.Object {
			pod["metadata"].(map[string]any)["ownerReferences"] = owner("example.com/v1", "VirtualMachineInstance", vmiUID)
			return nil
		}},
		{name: "owner of another kind", setup: func(_ *unstructured.Unstructured, pod map[string]any) []client.Object {
			pod["metadata"].(map[string]any)["ownerReferences"] = owner("kubevirt.io/v1", "VirtualMachine", vmiUID)
			return nil
		}},
		{name: "owner without a UID", setup: func(v *unstructured.Unstructured, pod map[string]any) []client.Object {
			v.SetUID("")
			pod["metadata"].(map[string]any)["ownerReferences"] = owner("kubevirt.io/v1", "VirtualMachineInstance", "")
			return nil
		}},
		{name: "VMI gone", setup: func(*unstructured.Unstructured, map[string]any) []client.Object { return nil }},
		{name: "devices of a backend the snapshot does not name", setup: func(v *unstructured.Unstructured, _ map[string]any) []client.Object {
			_ = unstructured.SetNestedSlice(v.Object, []any{entry("gpu-0-0", h100RN), entry("gpu-0-1", h100RN), entry("other", "example.com/other")}, "spec", "domain", "devices", "gpus")
			return nil
		}},
		{name: "devices that are not a list", setup: func(v *unstructured.Unstructured, _ map[string]any) []client.Object {
			_ = unstructured.SetNestedField(v.Object, "gpu", "spec", "domain", "devices", "gpus")
			return nil
		}},
		{name: "a device that is not an object", setup: func(v *unstructured.Unstructured, _ map[string]any) []client.Object {
			_ = unstructured.SetNestedSlice(v.Object, []any{entry("gpu-0-0", h100RN), "gpu"}, "spec", "domain", "devices", "gpus")
			return nil
		}},
		{name: "a request for a GPU only the KubeVirt table names", setup: func(_ *unstructured.Unstructured, pod map[string]any) []client.Object {
			_ = unstructured.SetNestedSlice(pod, []any{map[string]any{"name": "compute", "resources": map[string]any{"requests": map[string]any{h100RN: "2", "example.com/tabled": "1"}}}}, "spec", "containers")
			return []client.Object{kubeVirt(h100RN, "example.com/tabled")}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := snapshotVMI()
			pod := snapshotPod()
			extra := tc.setup(v, pod)
			objs := append([]client.Object{class("h100", passthrough, h100RN)}, extra...)
			if tc.name != "VMI gone" {
				objs = append(objs, v)
			}
			h := newHandler(t, objs...)
			resp := h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))
			if got := annotationOf(t, patched(t, pod, resp)); got != "" {
				t.Errorf("snapshot kept: %s", got)
			}
		})
	}
}

// The account is the KubeVirt controller's only when its name, groups, UID
// and existence all agree with the request.
func TestMutateLauncherTrustsAccountsOnlyAsAWhole(t *testing.T) {
	groups := func(drop string) []string {
		var out []string
		for _, g := range []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + gpu.KubeVirtNamespace} {
			if g != drop {
				out = append(out, g)
			}
		}
		return out
	}
	tests := []struct {
		name    string
		account client.Object
		mutate  func(*admission.Request)
	}{
		{name: "no serviceaccounts group", account: controllerAccount(), mutate: func(r *admission.Request) { r.UserInfo.Groups = groups("system:serviceaccounts") }},
		{name: "account missing", account: nil, mutate: func(*admission.Request) {}},
		{name: "empty UID on both sides", account: func() client.Object { a := controllerAccount(); a.UID = ""; return a }(), mutate: func(r *admission.Request) { r.UserInfo.UID = "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pod := snapshotPod()
			req := request(t, admissionv1.Create, pod)
			tc.mutate(&req)
			builder := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(snapshotVMI(), class("h100", passthrough, h100RN))
			if tc.account != nil {
				builder = builder.WithObjects(tc.account)
			}
			h := &Handler{Reader: builder.Build()}
			if got := annotationOf(t, patched(t, pod, h.MutateLauncher(ctx, req))); got != "" {
				t.Errorf("snapshot kept for an untrusted caller: %s", got)
			}
		})
	}
}

func TestUsageMatchesDevicesRefusesAnEmptyUsage(t *testing.T) {
	if usageMatchesDevices(nil, &unstructured.Unstructured{Object: map[string]any{}}) {
		t.Error("an empty usage matched a VMI without devices")
	}
}
