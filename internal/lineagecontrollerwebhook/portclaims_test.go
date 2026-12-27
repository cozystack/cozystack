package lineagecontrollerwebhook

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var (
	vmGVK  = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
	vmiGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
)

func controlledBy(obj *unstructured.Unstructured, gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	controller := true
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind, Name: name, Controller: &controller,
	}})
	return obj
}

// newPortClaimsEnv returns a webhook that serves a VirtualMachine "box" in
// tenant-demo with vmAnnotations and its VirtualMachineInstance, and a
// launcher pod of that instance with podAnnotations.
func newPortClaimsEnv(vmAnnotations, podAnnotations map[string]string) (*LineageControllerWebhook, *unstructured.Unstructured, *dynamicfake.FakeDynamicClient) {
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(vmGVK, meta.RESTScopeNamespace)
	mapper.Add(vmiGVK, meta.RESTScopeNamespace)

	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(vmGVK)
	vm.SetNamespace("tenant-demo")
	vm.SetName("box")
	vm.SetAnnotations(vmAnnotations)

	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(vmiGVK)
	vmi.SetNamespace("tenant-demo")
	vmi.SetName("box")
	controlledBy(vmi, vmGVK, "box")

	pod := controlledBy(newPod("tenant-demo", "virt-launcher-box-abcde"), vmiGVK, "box")
	pod.SetAnnotations(podAnnotations)

	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), vm, vmi)
	return &LineageControllerWebhook{dynClient: dyn, mapper: mapper}, pod, dyn
}

const kubevirtNetworks = `[{"name":"virtualprivatecloud-back","namespace":"tenant-demo","interface":"pod16477688c0e"},` +
	`{"name":"virtualprivatecloud-storage","namespace":"tenant-demo","interface":"pod9c1a0f3b7d2"}]`

// A network added to a running VM is hot-plugged through a migration whose
// target pod is built from the instance, so it lists the interface but not
// the claim the VirtualMachine's template names for it.
func TestApplyPortClaims_NamesTheClaimOfAHotPluggedNetwork(t *testing.T) {
	h, pod, _ := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `{"tenant-demo/virtualprivatecloud-back":"box.back","tenant-demo/virtualprivatecloud-storage":"box.storage"}`},
		map[string]string{podNetworksAnnotation: kubevirtNetworks, podPortClaimsAnnotation: "box.back"},
	)
	if err := h.applyPortClaims(context.Background(), pod); err != nil {
		t.Fatalf("applyPortClaims: %v", err)
	}
	if got, want := pod.GetAnnotations()[podPortClaimsAnnotation], "box.back,box.storage"; got != want {
		t.Errorf("%s = %q, want %q", podPortClaimsAnnotation, got, want)
	}
}

// cozyplane refuses a pod that lists a claim for a network it has no
// interface in. A network waiting for the VM's restart is in the map and not
// on the pod.
func TestApplyPortClaims_SkipsANetworkThePodDoesNotHave(t *testing.T) {
	h, pod, _ := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `{"tenant-demo/virtualprivatecloud-back":"box.back","tenant-demo/virtualprivatecloud-later":"box.later"}`},
		map[string]string{podNetworksAnnotation: `[{"name":"virtualprivatecloud-back","namespace":"tenant-demo"}]`},
	)
	if err := h.applyPortClaims(context.Background(), pod); err != nil {
		t.Fatalf("applyPortClaims: %v", err)
	}
	if got, want := pod.GetAnnotations()[podPortClaimsAnnotation], "box.back"; got != want {
		t.Errorf("%s = %q, want %q", podPortClaimsAnnotation, got, want)
	}
}

// A claim the pod names and the map no longer lists is the claim of an
// interface the running instance still has.
func TestApplyPortClaims_KeepsAClaimThePodAlreadyNames(t *testing.T) {
	h, pod, _ := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `{"tenant-demo/virtualprivatecloud-storage":"box.storage"}`},
		map[string]string{podNetworksAnnotation: kubevirtNetworks, podPortClaimsAnnotation: "box-old"},
	)
	if err := h.applyPortClaims(context.Background(), pod); err != nil {
		t.Fatalf("applyPortClaims: %v", err)
	}
	if got, want := pod.GetAnnotations()[podPortClaimsAnnotation], "box-old,box.storage"; got != want {
		t.Errorf("%s = %q, want %q", podPortClaimsAnnotation, got, want)
	}
}

func TestApplyPortClaims_ReadsTheShortNetworksForm(t *testing.T) {
	h, pod, _ := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `{"tenant-demo/virtualprivatecloud-back":"box.back","shared/backup":"box.backup"}`},
		map[string]string{podNetworksAnnotation: "virtualprivatecloud-back, shared/backup@bk0"},
	)
	if err := h.applyPortClaims(context.Background(), pod); err != nil {
		t.Fatalf("applyPortClaims: %v", err)
	}
	if got, want := pod.GetAnnotations()[podPortClaimsAnnotation], "box.back,box.backup"; got != want {
		t.Errorf("%s = %q, want %q", podPortClaimsAnnotation, got, want)
	}
}

// Every other pod is admitted without a read: only a pod with secondary
// interfaces has claims to name.
func TestApplyPortClaims_ReadsNoOwnerForAPodWithoutNetworks(t *testing.T) {
	h, pod, dyn := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `{"tenant-demo/virtualprivatecloud-back":"box.back"}`},
		map[string]string{"example.com/other": "x"},
	)
	if err := h.applyPortClaims(context.Background(), pod); err != nil {
		t.Fatalf("applyPortClaims: %v", err)
	}
	if got := len(dyn.Actions()); got != 0 {
		t.Errorf("read %d objects for a pod without %s, want 0", got, podNetworksAnnotation)
	}
	if _, ok := pod.GetAnnotations()[podPortClaimsAnnotation]; ok {
		t.Errorf("%s set on a pod without networks", podPortClaimsAnnotation)
	}
}

func TestApplyPortClaims_LeavesAPodWhoseOwnersCarryNoMap(t *testing.T) {
	h, pod, _ := newPortClaimsEnv(nil, map[string]string{podNetworksAnnotation: kubevirtNetworks})
	if err := h.applyPortClaims(context.Background(), pod); err != nil {
		t.Fatalf("applyPortClaims: %v", err)
	}
	if _, ok := pod.GetAnnotations()[podPortClaimsAnnotation]; ok {
		t.Errorf("%s set although no owner carries %s", podPortClaimsAnnotation, PortClaimsByNetworkAnnotation)
	}
}

// Admitting the pod without its claims gives its interfaces addresses from
// the pool; failing the admission has the pod's controller create it again.
func TestApplyPortClaims_FailsWhenAnOwnerCannotBeRead(t *testing.T) {
	h, pod, dyn := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `{"tenant-demo/virtualprivatecloud-back":"box.back"}`},
		map[string]string{podNetworksAnnotation: kubevirtNetworks},
	)
	dyn.PrependReactor("get", "virtualmachines", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("etcdserver: request timed out")
	})
	err := h.applyPortClaims(context.Background(), pod)
	if err == nil || !strings.Contains(err.Error(), "request timed out") {
		t.Fatalf("applyPortClaims = %v, want the read error", err)
	}
}

func TestApplyPortClaims_FailsOnAMalformedMap(t *testing.T) {
	h, pod, _ := newPortClaimsEnv(
		map[string]string{PortClaimsByNetworkAnnotation: `box.back`},
		map[string]string{podNetworksAnnotation: kubevirtNetworks},
	)
	if err := h.applyPortClaims(context.Background(), pod); err == nil {
		t.Fatal("applyPortClaims accepted a map that is not JSON")
	}
}
