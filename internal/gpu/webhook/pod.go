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
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
)

// MutateLauncher adds the tolerations recorded at a VMI's admission to its
// virt-launcher pods, migration targets and the temporary pod that binds
// WaitForFirstConsumer volumes included. It copies the VMI's usage snapshot
// onto a pod only from the KubeVirt controller, for the pod's own VMI, when
// the snapshot matches the pod's GPU requests; otherwise it strips the
// annotation. The tolerations go on the pod rather than on the VMI: under
// vmRolloutStrategy LiveUpdate KubeVirt v1.9.0 resets a VMI's tolerations
// to the VM template's on every sync
// (pkg/virt-controller/watch/vm/vm.go, handleTolerationsChangeRequest).
func (h *Handler) MutateLauncher(ctx context.Context, req admission.Request) admission.Response {
	if req.Operation != admissionv1.Create {
		return admission.Allowed("")
	}
	pod := &corev1.Pod{}
	if err := json.Unmarshal(req.Object.Raw, pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	u := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{}}}
	u.SetAnnotations(pod.Annotations)
	strip := func() admission.Response { return admission.Patched("", usageAnnotationPatch(u, "")...) }
	_, hasSnapshot := pod.Annotations[gpu.AnnotationGPUUsage]
	if pod.Labels[gpu.LabelGPUReference] != gpu.LabelValueTrue && !hasSnapshot {
		return admission.Allowed("")
	}
	trusted, err := h.kubeVirtController(ctx, req)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if !trusted {
		return strip()
	}
	owner := slices.IndexFunc(pod.OwnerReferences, func(r metav1.OwnerReference) bool {
		return r.Kind == vmiGVK.Kind && r.APIVersion == vmiGVK.GroupVersion().String()
	})
	if owner < 0 {
		return strip()
	}
	ref := pod.OwnerReferences[owner]
	vmi := &unstructured.Unstructured{}
	vmi.SetGroupVersionKind(vmiGVK)
	err = h.Reader.Get(ctx, client.ObjectKey{Namespace: req.Namespace, Name: ref.Name}, vmi)
	switch {
	case apierrors.IsNotFound(err):
		return strip()
	case err != nil:
		return admission.Errored(http.StatusInternalServerError, err)
	case ref.UID == "" || vmi.GetUID() != ref.UID:
		return strip()
	}
	snapshot := ""
	usage, usageErr := model.ParseUsageSnapshot(vmi.GetAnnotations()[gpu.AnnotationGPUUsage])
	if usageErr == nil && usageMatchesDevices(usage, vmi) && model.UsageMatchesPod(usage, pod) {
		classes, err := h.classes(ctx)
		if err != nil {
			return admission.Errored(http.StatusInternalServerError, err)
		}
		kv, err := h.kubeVirt(ctx)
		if err != nil {
			return admission.Errored(http.StatusInternalServerError, err)
		}
		projected := make([]model.Class, 0, len(classes))
		for _, class := range classes {
			projected = append(projected, model.ClassFrom(class))
		}
		var tableNames []string
		if kv != nil {
			tableNames = model.PermittedGPUNames(kv)
		}
		names := sets.New[corev1.ResourceName]()
		for _, name := range model.GPUResourceNames(h.ResourceNames, projected, tableNames).UnsortedList() {
			names.Insert(corev1.ResourceName(name))
		}
		for name := range model.UsageResourceCounts(usage) {
			names.Insert(name)
		}
		requests, _ := model.PodFrom(pod, names)
		expected := model.UsageResourceCounts(usage)
		matches := true
		for name, count := range requests.Units {
			if expected[name] != count {
				matches = false
			}
		}
		if matches {
			snapshot = vmi.GetAnnotations()[gpu.AnnotationGPUUsage]
		}
	}
	want, err := admittedLauncherTolerations(vmi)
	if err != nil {
		return admission.Denied(fmt.Sprintf("VirtualMachineInstance %s: annotation %s: %v", ref.Name, gpu.AnnotationGPUTolerations, err))
	}
	have := slices.Clone(pod.Spec.Tolerations)
	ops := usageAnnotationPatch(u, snapshot)
	for _, t := range want {
		if slices.ContainsFunc(have, func(o corev1.Toleration) bool { return apiequality.Semantic.DeepEqual(o, t) }) {
			continue
		}
		if len(have) == 0 {
			ops = append(ops, jsonpatch.NewOperation("add", "/spec/tolerations", []any{t}))
		} else {
			ops = append(ops, jsonpatch.NewOperation("add", "/spec/tolerations/-", t))
		}
		have = append(have, t)
	}
	if len(ops) == 0 {
		return admission.Allowed("")
	}
	return admission.Patched("", ops...)
}

// admittedLauncherTolerations returns the tolerations recorded at the
// VMI's admission. A VMI without that record gets none: the classes'
// current tolerations may belong to another resource, and a reference
// label added after admission must not lend them to its pods.
func admittedLauncherTolerations(vmi *unstructured.Unstructured) ([]corev1.Toleration, error) {
	raw, ok := vmi.GetAnnotations()[gpu.AnnotationGPUTolerations]
	if !ok {
		return nil, nil
	}
	return parseAdmittedTolerations(raw)
}
