// SPDX-License-Identifier: Apache-2.0

package model

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
)

// ParseUsageSnapshot accepts one identity per class name and bounded integer counts.
func ParseUsageSnapshot(raw string) ([]cozyv1alpha1.GPUUsage, error) {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var usage []cozyv1alpha1.GPUUsage
	if err := decoder.Decode(&usage); err != nil {
		return nil, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("snapshot must contain one JSON list")
	}
	if len(usage) == 0 {
		return nil, fmt.Errorf("snapshot has no classes")
	}
	seen := map[string]bool{}
	var total int32
	for _, u := range usage {
		if len(validation.IsDNS1123Label(u.ClassName)) != 0 || u.ClassUID == "" || seen[u.ClassName] {
			return nil, fmt.Errorf("invalid or duplicate class identity %q", u.ClassName)
		}
		if u.Count < 1 || int64(u.Count) > gpu.MaxVMIUnits-int64(total) {
			return nil, fmt.Errorf("snapshot count exceeds the VMI unit limit")
		}
		if !strings.Contains(u.ResourceName, "/") || len(validation.IsQualifiedName(u.ResourceName)) != 0 || IsGPUQuotaKey(corev1.ResourceName(u.ResourceName)) || strings.HasPrefix(u.ResourceName, "requests.") || strings.Contains(u.ResourceName, "kubernetes.io/") {
			return nil, fmt.Errorf("invalid GPU backend %q", u.ResourceName)
		}
		seen[u.ClassName] = true
		total += u.Count
	}
	return usage, nil
}

// UsageMatchesPod compares summed backend counts with the pod's effective requests.
func UsageMatchesPod(usage []cozyv1alpha1.GPUUsage, pod *corev1.Pod) bool {
	counts := UsageResourceCounts(usage)
	for name, count := range counts {
		for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
			for _, container := range containers {
				q := container.Resources.Requests[name]
				n, exact := q.AsInt64()
				if !exact || n < 0 || n > gpu.MaxVMIUnits {
					return false
				}
				if limit, set := container.Resources.Limits[name]; set && q.Cmp(limit) != 0 {
					return false
				}
			}
		}
		if overhead := pod.Spec.Overhead[name]; overhead.Sign() != 0 || podUnits(pod, name) != count {
			return false
		}
	}
	return len(counts) != 0
}

// UsageResourceCounts sums classes that share a device-plugin resource name.
func UsageResourceCounts(usage []cozyv1alpha1.GPUUsage) map[corev1.ResourceName]int64 {
	counts := map[corev1.ResourceName]int64{}
	for _, u := range usage {
		counts[corev1.ResourceName(u.ResourceName)] += int64(u.Count)
	}
	return counts
}

// PodGPUUsage returns only a request-matched admission snapshot.
func PodGPUUsage(pod *corev1.Pod) []cozyv1alpha1.GPUUsage {
	usage, err := ParseUsageSnapshot(pod.Annotations[gpu.AnnotationGPUUsage])
	if err != nil || !UsageMatchesPod(usage, pod) {
		return nil
	}
	return usage
}
