// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"gomodules.xyz/jsonpatch/v2"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
)

func usageAnnotationPatch(obj *unstructured.Unstructured, snapshot string) []jsonpatch.Operation {
	return annotationsPatch(obj, map[string]string{gpu.AnnotationGPUUsage: snapshot})
}

// annotationsPatch sets each key to its value in one patch, and removes a
// key whose value is empty.
func annotationsPatch(obj *unstructured.Unstructured, values map[string]string) []jsonpatch.Operation {
	annotations := obj.GetAnnotations()
	changed := false
	for key, value := range values {
		old, present := annotations[key]
		if value == old && (value != "" || !present) {
			continue
		}
		changed = true
		if value == "" {
			delete(annotations, key)
			continue
		}
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[key] = value
	}
	if !changed {
		return nil
	}
	return []jsonpatch.Operation{setOp(obj, annotations, "metadata", "annotations")}
}

// admittedTolerations is the deduplicated union of the classes'
// tolerations, in entry order.
func admittedTolerations(entries []model.ClassEntry, classes map[string]*cozyv1alpha1.GPUClass) []corev1.Toleration {
	out := []corev1.Toleration{}
	for _, e := range entries {
		for _, t := range model.ClassFrom(classes[e.ClassName]).Tolerations {
			if !slices.ContainsFunc(out, func(o corev1.Toleration) bool { return apiequality.Semantic.DeepEqual(o, t) }) {
				out = append(out, t)
			}
		}
	}
	return out
}

// parseAdmittedTolerations accepts exactly one JSON list of tolerations.
func parseAdmittedTolerations(raw string) ([]corev1.Toleration, error) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var out []corev1.Toleration
	if err := decoder.Decode(&out); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("must contain one JSON list")
	}
	return out, nil
}

func (h *Handler) kubeVirtController(ctx context.Context, req admission.Request) (bool, error) {
	const accountName = "kubevirt-controller"
	info := req.UserInfo
	if info.Username != "system:serviceaccount:"+model.KubeVirtNamespace+":"+accountName || info.UID == "" {
		return false, nil
	}
	for _, group := range []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + model.KubeVirtNamespace} {
		if !slices.Contains(info.Groups, group) {
			return false, nil
		}
	}
	var account corev1.ServiceAccount
	if err := h.Reader.Get(ctx, client.ObjectKey{Namespace: model.KubeVirtNamespace, Name: accountName}, &account); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return string(account.UID) == info.UID, nil
}

func usageMatchesDevices(usage []cozyv1alpha1.GPUUsage, vmi *unstructured.Unstructured) bool {
	expected := model.UsageResourceCounts(usage)
	devices, _, err := unstructured.NestedSlice(vmi.Object, "spec", "domain", "devices", "gpus")
	if err != nil {
		return false
	}
	actual := map[corev1.ResourceName]int64{}
	for _, device := range devices {
		fields, ok := device.(map[string]any)
		if !ok {
			return false
		}
		name, ok := fields["deviceName"].(string)
		if !ok || expected[corev1.ResourceName(name)] == 0 {
			return false
		}
		actual[corev1.ResourceName(name)]++
	}
	for name, count := range expected {
		if actual[name] != count {
			return false
		}
	}
	return len(expected) != 0
}
