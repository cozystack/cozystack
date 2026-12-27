// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
)

const usageAnnotation = "cozystack.io/gpu-usage"
const admittedUsage = `[{"className":"h100","classUID":"h100-uid","count":2,"resourceName":"nvidia.com/GH100_H100"}]`

func annotationOf(t *testing.T, obj map[string]any) string {
	t.Helper()
	value, _, err := unstructured.NestedString(obj, "metadata", "annotations", usageAnnotation)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestVMISnapshotRetainsSharedClassIdentity(t *testing.T) {
	h := newHandler(t, namespace(false), kubeVirt(), class("h100", passthrough, h100RN), class("byol", passthrough, h100RN))
	obj := vmi(`[{"className":"h100","count":2},{"className":"byol"},{"className":"h100"}]`, nil)
	resp := h.MutateVMI(ctx, request(t, admissionv1.Create, obj))
	expectAllowed(t, resp)
	out := patched(t, obj, resp)
	var usage []map[string]any
	if err := json.Unmarshal([]byte(annotationOf(t, out)), &usage); err != nil {
		t.Fatal(err)
	}
	want := []map[string]any{
		{"className": "h100", "classUID": "h100-uid", "count": float64(3), "resourceName": h100RN},
		{"className": "byol", "classUID": "byol-uid", "count": float64(1), "resourceName": h100RN},
	}
	if !reflect.DeepEqual(usage, want) {
		t.Fatalf("usage = %v, want %v", usage, want)
	}
	if len(gpusOf(t, out)) != 4 {
		t.Fatalf("GPU devices = %v, want 4 units", gpusOf(t, out))
	}
}

func TestRawVMICannotSupplyUsageSnapshot(t *testing.T) {
	h := newHandler(t)
	obj := vmi("", nil)
	delete(obj["metadata"].(map[string]any), "labels")
	_ = unstructured.SetNestedField(obj, admittedUsage, "metadata", "annotations", usageAnnotation)
	resp := h.MutateVMI(ctx, request(t, admissionv1.Create, obj))
	expectAllowed(t, resp)
	if got := annotationOf(t, patched(t, obj, resp)); got != "" {
		t.Fatalf("raw VMI kept a supplied snapshot: %s", got)
	}
}

func controllerAccount() *corev1.ServiceAccount {
	return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt-controller", Namespace: gpu.KubeVirtNamespace, UID: "controller-uid"}}
}

func controllerRequest(t *testing.T, obj map[string]any) admission.Request {
	t.Helper()
	req := request(t, admissionv1.Create, obj)
	req.UserInfo = authenticationv1.UserInfo{
		Username: "system:serviceaccount:" + gpu.KubeVirtNamespace + ":kubevirt-controller",
		UID:      "controller-uid",
		Groups:   []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + gpu.KubeVirtNamespace},
	}
	return req
}

func snapshotVMI() *unstructured.Unstructured {
	u := storedVMI(`[{"className":"h100","count":2}]`)
	a := u.GetAnnotations()
	a[usageAnnotation] = admittedUsage
	u.SetAnnotations(a)
	_ = unstructured.SetNestedSlice(u.Object, []any{entry("gpu-0-0", h100RN), entry("gpu-0-1", h100RN)}, "spec", "domain", "devices", "gpus")
	return u
}

func snapshotPod() map[string]any {
	obj := launcher()
	_ = unstructured.SetNestedField(obj, "forged", "metadata", "annotations", usageAnnotation)
	_ = unstructured.SetNestedSlice(obj, []any{map[string]any{
		"name": "compute", "image": "example.invalid/launcher", "resources": map[string]any{
			"requests": map[string]any{h100RN: "2"}, "limits": map[string]any{h100RN: "2"},
		},
	}}, "spec", "containers")
	return obj
}

func TestLauncherSnapshotRequiresTrustedMatchingOwner(t *testing.T) {
	for _, scenario := range []string{"valid", "no reference label", "wrong controller", "missing controller UID", "stale controller UID", "missing serviceaccount groups", "missing authenticated group", "missing namespace serviceaccount group", "stale VMI UID", "request mismatch", "device mismatch", "duplicate class", "no GPU requests", "extra GPU request", "NIC request"} {
		t.Run(scenario, func(t *testing.T) {
			v := snapshotVMI()
			pod := snapshotPod()
			req := controllerRequest(t, pod)
			var account client.Object = controllerAccount()
			switch scenario {
			case "no reference label":
				delete(pod["metadata"].(map[string]any), "labels")
			case "wrong controller":
				req.UserInfo.Username = "system:serviceaccount:" + tenantNS + ":tenant"
			case "missing controller UID":
				req.UserInfo.UID = ""
			case "stale controller UID":
				req.UserInfo.UID = "previous-controller"
			case "missing serviceaccount groups":
				req.UserInfo.Groups = []string{"system:authenticated"}
			case "missing authenticated group":
				req.UserInfo.Groups = []string{"system:serviceaccounts", "system:serviceaccounts:" + gpu.KubeVirtNamespace}
			case "missing namespace serviceaccount group":
				req.UserInfo.Groups = []string{"system:authenticated", "system:serviceaccounts"}
			case "stale VMI UID":
				v.SetUID(types.UID("previous-vmi"))
			case "request mismatch":
				_ = unstructured.SetNestedSlice(pod, []any{map[string]any{"name": "compute", "resources": map[string]any{"requests": map[string]any{h100RN: "1"}}}}, "spec", "containers")
			case "device mismatch":
				_ = unstructured.SetNestedSlice(v.Object, []any{entry("gpu-0-0", h100RN)}, "spec", "domain", "devices", "gpus")
			case "duplicate class":
				a := v.GetAnnotations()
				a[usageAnnotation] = `[{"className":"h100","classUID":"h100-uid","count":1,"resourceName":"nvidia.com/GH100_H100"},{"className":"h100","classUID":"other-uid","count":1,"resourceName":"nvidia.com/GH100_H100"}]`
				v.SetAnnotations(a)
			case "extra GPU request", "NIC request":
				name := a40RN
				if scenario == "NIC request" {
					name = "nvidia.com/hostdev"
				}
				_ = unstructured.SetNestedSlice(pod, []any{map[string]any{"name": "compute", "resources": map[string]any{"requests": map[string]any{h100RN: "2", name: "1"}}}}, "spec", "containers")
			case "no GPU requests":
				_ = unstructured.SetNestedSlice(pod, []any{map[string]any{"name": "compute", "resources": map[string]any{"requests": map[string]any{"cpu": "1"}}}}, "spec", "containers")
			}
			updated := controllerRequest(t, pod)
			updated.UserInfo = req.UserInfo
			h := newHandler(t, v, account, class("h100", passthrough, h100RN), class("a40", passthrough, a40RN))
			resp := h.MutateLauncher(ctx, updated)
			expectAllowed(t, resp)
			got := annotationOf(t, patched(t, pod, resp))
			if scenario == "valid" || scenario == "no reference label" || scenario == "NIC request" {
				if got != admittedUsage {
					t.Fatalf("snapshot = %q, want %s", got, admittedUsage)
				}
			} else if got != "" {
				t.Fatalf("unverified snapshot retained for %s: %s", scenario, got)
			}
		})
	}
}

func TestRawPodCannotSupplyUsageSnapshot(t *testing.T) {
	pod := snapshotPod()
	delete(pod["metadata"].(map[string]any), "labels")
	delete(pod["metadata"].(map[string]any), "ownerReferences")
	h := newHandler(t)
	resp := h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))
	expectAllowed(t, resp)
	if got := annotationOf(t, patched(t, pod, resp)); got != "" {
		t.Fatalf("raw pod kept snapshot: %s", got)
	}
}

func TestVMISnapshotUsesOneCatalogIdentity(t *testing.T) {
	original := class("h100", passthrough, h100RN)
	h := newHandler(t, namespace(false), kubeVirt(), original)
	reads, classGets := 0, 0
	h.Reader = interceptor.NewClient(h.Reader.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if err := c.List(ctx, list, options...); err != nil {
				return err
			}
			if _, ok := list.(*cozyv1alpha1.GPUClassList); ok {
				reads++
				if err := c.Delete(ctx, original); err != nil {
					return err
				}
				recreated := class("h100", passthrough, l40sRN)
				recreated.UID = "recreated-uid"
				return c.Create(ctx, recreated)
			}
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, ok := object.(*cozyv1alpha1.GPUClass); ok {
				classGets++
			}
			return c.Get(ctx, key, object, options...)
		},
	})
	object := vmi(`[{"className":"h100"},{"className":"h100","count":2}]`, nil)
	response := h.MutateVMI(ctx, request(t, admissionv1.Create, object))
	expectAllowed(t, response)
	usage, err := model.ParseUsageSnapshot(annotationOf(t, patched(t, object, response)))
	if err != nil || len(usage) != 1 || usage[0].ClassUID != original.UID || usage[0].ResourceName != h100RN || usage[0].Count != 3 || reads != 1 || classGets != 0 {
		t.Fatalf("usage=%+v error=%v catalog lists=%d class gets=%d, want one admitted identity", usage, err, reads, classGets)
	}
}
