// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/cozystack/cozystack/internal/gpu"
)

func TestMutateVMIRemovesForgedTolerationsWithoutAReference(t *testing.T) {
	forged := tolerationsJSON(t, corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpExists})
	for _, label := range []string{"", "yes"} {
		obj := vmi(`[{"className":"h100"}]`, nil)
		u := &unstructured.Unstructured{Object: obj}
		labels := u.GetLabels()
		if label == "" {
			delete(labels, gpu.LabelGPUReference)
		} else {
			labels[gpu.LabelGPUReference] = label
		}
		u.SetLabels(labels)
		annotations := u.GetAnnotations()
		annotations[gpu.AnnotationGPUUsage] = "forged"
		annotations[gpu.AnnotationGPUTolerations] = forged
		u.SetAnnotations(annotations)
		h := newHandler(t, namespace(false), kubeVirt(h100RN), class("h100", passthrough, h100RN))
		resp := h.MutateVMI(ctx, request(t, admissionv1.Create, u.Object))
		expectAllowed(t, resp)
		out := &unstructured.Unstructured{Object: patched(t, u.Object, resp)}
		if got, kept := out.GetAnnotations()[gpu.AnnotationGPUTolerations]; kept {
			t.Errorf("label %q: forged tolerations kept: %s", label, got)
		}
	}
}

func TestMutateVMIReplacesForgedTolerations(t *testing.T) {
	obj := vmi(`[{"className":"plain"}]`, nil)
	u := &unstructured.Unstructured{Object: obj}
	annotations := u.GetAnnotations()
	annotations[gpu.AnnotationGPUTolerations] = tolerationsJSON(t, corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpExists})
	u.SetAnnotations(annotations)
	h := newHandler(t, namespace(false), kubeVirt(l40sRN), class("plain", passthrough, l40sRN))
	resp := h.MutateVMI(ctx, request(t, admissionv1.Create, u.Object))
	expectAllowed(t, resp)
	out := &unstructured.Unstructured{Object: patched(t, u.Object, resp)}
	if got := out.GetAnnotations()[gpu.AnnotationGPUTolerations]; got != tolerationsJSON(t) {
		t.Errorf("admitted tolerations = %s, want []", got)
	}
}

func TestMutateLauncherTrustsTolerationsOnlyFromTheOwningVMI(t *testing.T) {
	admitted := tolerationsJSON(t, tolerateGPU.Toleration())
	for _, scenario := range []string{"tenant request", "stale VMI UID", "no VMI owner", "annotation on the pod", "tenant pod with its own annotation"} {
		t.Run(scenario, func(t *testing.T) {
			v := storedVMIWithTolerations(`[{"className":"plain"}]`, admitted)
			pod := launcher()
			switch scenario {
			case "stale VMI UID":
				v.SetUID(types.UID("previous-vmi"))
			case "no VMI owner":
				delete(pod["metadata"].(map[string]any), "ownerReferences")
			case "annotation on the pod":
				v = storedVMI(`[{"className":"plain"}]`)
				pod["metadata"].(map[string]any)["annotations"] = map[string]any{gpu.AnnotationGPUTolerations: admitted}
			case "tenant pod with its own annotation":
				delete(pod["metadata"].(map[string]any), "ownerReferences")
				pod["metadata"].(map[string]any)["annotations"] = map[string]any{gpu.AnnotationGPUTolerations: admitted}
			}
			req := request(t, admissionv1.Create, pod)
			if scenario == "tenant request" || scenario == "tenant pod with its own annotation" {
				req.UserInfo.Username = "system:serviceaccount:" + tenantNS + ":tenant"
			}
			h := newHandler(t, v, class("plain", passthrough, l40sRN))
			resp := h.MutateLauncher(ctx, req)
			if !resp.Allowed {
				return
			}
			if got := tolerationsOf(t, patched(t, pod, resp)); len(got) != 0 {
				t.Errorf("tolerations = %v, want none", got)
			}
		})
	}
}

// A VMI labelled after its admission carries entries but no admitted
// tolerations; its launcher must not borrow the classes' current ones.
func TestMutateLauncherGivesNoClassTolerationsWithoutARecord(t *testing.T) {
	h := newHandler(t, storedVMI(`[{"className":"h100"}]`), class("h100", passthrough, h100RN, tolerates(tolerateGPU, tolerateMain)))
	pod := launcher()
	resp := h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))
	expectAllowed(t, resp)
	if got := tolerationsOf(t, patched(t, pod, resp)); len(got) != 0 {
		t.Errorf("tolerations = %v, want none without an admission record", got)
	}
}
