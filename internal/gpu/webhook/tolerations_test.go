// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"encoding/json"
	"reflect"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/cozystack/cozystack/internal/gpu"
)

func tolerationsJSON(t *testing.T, ts ...corev1.Toleration) string {
	t.Helper()
	if ts == nil {
		ts = []corev1.Toleration{}
	}
	raw, err := json.Marshal(ts)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func storedVMIWithTolerations(entries, tolerations string) *unstructured.Unstructured {
	u := storedVMI(entries)
	annotations := u.GetAnnotations()
	annotations[gpu.AnnotationGPUTolerations] = tolerations
	u.SetAnnotations(annotations)
	return u
}

func TestMutateVMIRecordsTheAdmittedTolerations(t *testing.T) {
	h := newHandler(t, namespace(false), kubeVirt(h100RN, l40sRN),
		class("h100", passthrough, h100RN, tolerates(tolerateGPU, tolerateMain)),
		class("a100", passthrough, l40sRN, tolerates(tolerateGPU)),
		class("plain", passthrough, l40sRN),
	)
	for _, tc := range []struct {
		entries string
		want    string
	}{
		{entries: `[{"className":"h100","count":2},{"className":"a100"}]`, want: tolerationsJSON(t, tolerateGPU.Toleration(), tolerateMain.Toleration())},
		{entries: `[{"className":"plain"}]`, want: tolerationsJSON(t)},
	} {
		obj := vmi(tc.entries, nil)
		resp := h.MutateVMI(ctx, request(t, admissionv1.Create, obj))
		expectAllowed(t, resp)
		u := &unstructured.Unstructured{Object: patched(t, obj, resp)}
		if got := u.GetAnnotations()[gpu.AnnotationGPUTolerations]; got != tc.want {
			t.Errorf("%s: admitted tolerations = %s, want %s", tc.entries, got, tc.want)
		}
	}
}

func TestMutateLauncherTakesTheAdmittedTolerations(t *testing.T) {
	h := newHandler(t,
		storedVMIWithTolerations(`[{"className":"h100"}]`, tolerationsJSON(t, tolerateGPU.Toleration())),
		class("h100", passthrough, h100RN, tolerates(tolerateMain)),
	)
	pod := launcher()
	resp := h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))
	expectAllowed(t, resp)
	if got := tolerationsOf(t, patched(t, pod, resp)); !reflect.DeepEqual(got, []corev1.Toleration{tolerateGPU.Toleration()}) {
		t.Errorf("tolerations = %v, want the admitted ones", got)
	}
}

func TestMutateLauncherNeedsNoClassWithAdmittedTolerations(t *testing.T) {
	h := newHandler(t, storedVMIWithTolerations(`[{"className":"h100"}]`, tolerationsJSON(t, tolerateGPU.Toleration())))
	pod := launcher()
	resp := h.MutateLauncher(ctx, request(t, admissionv1.Create, pod))
	expectAllowed(t, resp)
	if got := tolerationsOf(t, patched(t, pod, resp)); !reflect.DeepEqual(got, []corev1.Toleration{tolerateGPU.Toleration()}) {
		t.Errorf("tolerations = %v, want the admitted ones", got)
	}
}

func TestMutateLauncherRefusesMalformedAdmittedTolerations(t *testing.T) {
	for _, raw := range []string{`{}`, `[{"key":"a","unknown":1}]`, `[] []`} {
		h := newHandler(t, storedVMIWithTolerations(`[{"className":"h100"}]`, raw), class("h100", passthrough, h100RN))
		expectDenied(t, h.MutateLauncher(ctx, request(t, admissionv1.Create, launcher())), gpu.AnnotationGPUTolerations)
	}
}
