// SPDX-License-Identifier: Apache-2.0

package model

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
)

const usageBackend = "example.com/gpu"

func usageOf(class string, count int32) cozyv1alpha1.GPUUsage {
	return cozyv1alpha1.GPUUsage{ClassName: class, ClassUID: types.UID(class + "-uid"), Count: count, ResourceName: usageBackend}
}

func usageContainer(requests, limits string) corev1.Container {
	c := corev1.Container{Name: "c"}
	if requests != "" {
		c.Resources.Requests = corev1.ResourceList{usageBackend: resource.MustParse(requests)}
	}
	if limits != "" {
		c.Resources.Limits = corev1.ResourceList{usageBackend: resource.MustParse(limits)}
	}
	return c
}

func TestUsageSnapshotUnitLimitIsInclusive(t *testing.T) {
	item := func(class string, count string) string {
		return `{"className":"` + class + `","classUID":"` + class + `-uid","count":` + count + `,"resourceName":"` + usageBackend + `"}`
	}
	for name, raw := range map[string]string{
		"one class at the limit":   "[" + item("a", "1024") + "]",
		"two classes at the limit": "[" + item("a", "1000") + "," + item("b", "24") + "]",
	} {
		if _, err := ParseUsageSnapshot(raw); err != nil {
			t.Errorf("%s: %v, want exactly gpu.MaxVMIUnits units admitted", name, err)
		}
	}
}

func TestUsageSnapshotBackendMustBeAQualifiedName(t *testing.T) {
	raw := `[{"className":"a","classUID":"a-uid","count":1,"resourceName":"example.com/-gpu"}]`
	if _, err := ParseUsageSnapshot(raw); err == nil {
		t.Error("a backend whose name starts with a dash was admitted")
	}
}

func TestUsageMatchesPod(t *testing.T) {
	restartAlways := corev1.ContainerRestartPolicyAlways
	tests := []struct {
		name  string
		usage []cozyv1alpha1.GPUUsage
		pod   corev1.PodSpec
		want  bool
	}{
		{name: "equal units", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("2", "2")}}, want: true},
		{name: "classes on one backend add up", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 1), usageOf("b", 1)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("2", "")}}, want: true},
		{name: "no usage", usage: nil, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("", "")}}, want: false},
		{name: "fewer units than the snapshot", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("1", "")}}, want: false},
		{name: "request that is not a whole number", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("1500m", "")}}, want: false},
		{name: "init container request that is not a whole number", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{
			Containers:     []corev1.Container{usageContainer("1", "")},
			InitContainers: []corev1.Container{usageContainer("1500m", "")},
		}, want: false},
		{name: "negative request next to a larger one", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("-1", ""), usageContainer("3", "")}}, want: false},
		{name: "request above the unit limit", usage: []cozyv1alpha1.GPUUsage{usageOf("a", gpu.MaxVMIUnits+1)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("1025", "")}}, want: false},
		{name: "limit differing from the request", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{Containers: []corev1.Container{usageContainer("1", "2")}}, want: false},
		{name: "overhead of the resource", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{
			Containers: []corev1.Container{usageContainer("1", "")},
			Overhead:   corev1.ResourceList{usageBackend: resource.MustParse("1")},
		}, want: false},
		{name: "init container peak", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{
			Containers:     []corev1.Container{usageContainer("1", "")},
			InitContainers: []corev1.Container{usageContainer("2", "")},
		}, want: true},
		{name: "sidecar adds to the containers", usage: []cozyv1alpha1.GPUUsage{usageOf("a", 2)}, pod: corev1.PodSpec{
			Containers: []corev1.Container{usageContainer("1", "")},
			InitContainers: []corev1.Container{func() corev1.Container {
				c := usageContainer("1", "")
				c.RestartPolicy = &restartAlways
				return c
			}()},
		}, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := UsageMatchesPod(tc.usage, &corev1.Pod{Spec: tc.pod}); got != tc.want {
				t.Errorf("UsageMatchesPod = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPodGPUUsageReturnsOnlyAMatchingSnapshot(t *testing.T) {
	snapshot := `[{"className":"a","classUID":"a-uid","count":2,"resourceName":"` + usageBackend + `"}]`
	pod := func(units string) *corev1.Pod {
		return &corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{usageContainer(units, "")}},
		}
	}
	matching, mismatching := pod("2"), pod("1")
	matching.Annotations = map[string]string{gpu.AnnotationGPUUsage: snapshot}
	mismatching.Annotations = map[string]string{gpu.AnnotationGPUUsage: snapshot}
	if got := PodGPUUsage(matching); len(got) != 1 || got[0].Count != 2 {
		t.Errorf("matching pod usage = %v", got)
	}
	if got := PodGPUUsage(mismatching); got != nil {
		t.Errorf("mismatching pod usage = %v, want none", got)
	}
	invalid := pod("2")
	invalid.Annotations = map[string]string{gpu.AnnotationGPUUsage: strings.Replace(snapshot, `"a-uid"`, `""`, 1)}
	if got := PodGPUUsage(invalid); got != nil {
		t.Errorf("invalid snapshot usage = %v, want none", got)
	}
}
