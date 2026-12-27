// SPDX-License-Identifier: Apache-2.0

package labeler

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cozystack/cozystack/internal/gpuhost"
)

const (
	l40s     = "cozystack.io/gpu-10de-26b9"
	h100     = "cozystack.io/gpu-10de-2330"
	bootA    = "11111111-1111-1111-1111-111111111111"
	bootB    = "22222222-2222-2222-2222-222222222222"
	vgpu     = gpuhost.WorkloadVGPU
	pt       = gpuhost.WorkloadPassthrough
	pending  = gpuhost.LayoutPendingLabel
	workload = gpuhost.WorkloadLabel
)

func node(boot string, labels map[string]string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: labels},
		Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{BootID: boot}},
	}
}

func TestPlan(t *testing.T) {
	for _, tc := range []struct {
		name    string
		node    *corev1.Node
		desired map[string]string
		gpuVM   bool
		want    map[string]*string
	}{
		{
			name:    "a new profile applies at once on a node without GPU VMs",
			node:    node(bootA, map[string]string{}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"},
			want:    map[string]*string{workload: new(vgpu), l40s: new("NVIDIA_L40S-24C")},
		},
		{
			name:    "a profile change waits while the node runs GPU VMs",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-12C"},
			gpuVM:   true,
			want:    map[string]*string{pending: new("true")},
		},
		{
			name:    "a profile change applies once the node is free and clears the wait",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", pending: "true"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-12C"},
			want:    map[string]*string{l40s: new("NVIDIA_L40S-12C"), pending: nil},
		},
		{
			name:    "labels that change no profile apply although GPU VMs run",
			node:    node(bootA, map[string]string{}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			gpuVM:   true,
			want:    map[string]*string{workload: new(pt), l40s: new(gpuhost.Passthrough)},
		},
		{
			name:    "hand-written labels that match the layout are not a change",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: gpuhost.Passthrough},
			gpuVM:   true,
			want:    map[string]*string{h100: new(gpuhost.Passthrough)},
		},
		{
			name:    "removing a profile waits for a reboot",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: "NVIDIA_H100-40C"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: gpuhost.Passthrough},
			want:    map[string]*string{h100: new(gpuhost.Passthrough), pending: new(bootA)},
		},
		{
			name:    "removing the last profile waits for a reboot too",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			want:    map[string]*string{workload: new(pt), l40s: new(gpuhost.Passthrough), pending: new(bootA)},
		},
		{
			name:    "removing a profile waits while the node runs GPU VMs",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: "NVIDIA_H100-40C"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: gpuhost.Passthrough},
			gpuVM:   true,
			want:    map[string]*string{pending: new("true")},
		},
		{
			name:    "removing the last profile waits while the node runs GPU VMs",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			gpuVM:   true,
			want:    map[string]*string{pending: new("true")},
		},
		{
			name:    "the reboot wait holds while the node keeps its boot",
			node:    node(bootA, map[string]string{workload: pt, l40s: gpuhost.Passthrough, pending: bootA}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			want:    map[string]*string{},
		},
		{
			name:    "the reboot wait holds while the node keeps its boot and runs GPU VMs",
			node:    node(bootA, map[string]string{workload: pt, l40s: gpuhost.Passthrough, pending: bootA}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			gpuVM:   true,
			want:    map[string]*string{},
		},
		{
			name:    "the reboot wait ends with a new boot",
			node:    node(bootB, map[string]string{workload: pt, l40s: gpuhost.Passthrough, pending: bootA}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			want:    map[string]*string{pending: nil},
		},
		{
			name:    "the reboot wait ends with a new boot while GPU VMs run",
			node:    node(bootB, map[string]string{workload: pt, l40s: gpuhost.Passthrough, pending: bootA}),
			desired: map[string]string{workload: pt, l40s: gpuhost.Passthrough},
			gpuVM:   true,
			want:    map[string]*string{pending: nil},
		},
		{
			name:    "a drain wait ends when the layout comes back while GPU VMs run",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", pending: "true"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"},
			gpuVM:   true,
			want:    map[string]*string{pending: nil},
		},
		{
			name:    "a change during the reboot wait keeps the wait",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: gpuhost.Passthrough, pending: bootA}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-12C", h100: gpuhost.Passthrough},
			want:    map[string]*string{l40s: new("NVIDIA_L40S-12C")},
		},
		{
			name:    "a change that waits for a free node keeps a reboot wait",
			node:    node(bootA, map[string]string{workload: pt, l40s: gpuhost.Passthrough, pending: bootA}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"},
			gpuVM:   true,
			want:    map[string]*string{},
		},
		{
			name:    "a model the layout no longer names loses its profile and waits for a reboot",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: "NVIDIA_H100-40C"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"},
			want:    map[string]*string{h100: new(gpuhost.Passthrough), pending: new(bootA)},
		},
		{
			name:    "a passthrough label the layout no longer names stays",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", h100: gpuhost.Passthrough}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"},
			want:    map[string]*string{},
		},
		{
			name:    "a stale reboot wait turns into a drain wait",
			node:    node(bootB, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C", pending: bootA}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-12C"},
			gpuVM:   true,
			want:    map[string]*string{pending: new("true")},
		},
		{
			name:    "a node in step is left alone",
			node:    node(bootA, map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"}),
			desired: map[string]string{workload: vgpu, l40s: "NVIDIA_L40S-24C"},
			gpuVM:   true,
			want:    map[string]*string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := plan(tc.node, tc.desired, tc.gpuVM)
			if !reflect.DeepEqual(deref(got), deref(tc.want)) {
				t.Errorf("plan() = %v, want %v", deref(got), deref(tc.want))
			}
		})
	}
}

func deref(m map[string]*string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if v == nil {
			out[k] = "<delete>"
		} else {
			out[k] = *v
		}
	}
	return out
}

func launcher(phase corev1.PodPhase, requests corev1.ResourceList) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"kubevirt.io": "virt-launcher"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: requests, Limits: requests}}}},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func TestRunsGPUVM(t *testing.T) {
	gpu := corev1.ResourceList{"nvidia.com/NVIDIA_L40S-24C": resource.MustParse("1")}
	cpu := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
	for _, tc := range []struct {
		name string
		pods []corev1.Pod
		want bool
	}{
		{name: "a running launcher with a GPU", pods: []corev1.Pod{launcher(corev1.PodRunning, gpu)}, want: true},
		{name: "a pending launcher with a GPU", pods: []corev1.Pod{launcher(corev1.PodPending, gpu)}, want: true},
		{name: "a launcher without a GPU", pods: []corev1.Pod{launcher(corev1.PodRunning, cpu)}},
		{name: "a finished launcher", pods: []corev1.Pod{launcher(corev1.PodSucceeded, gpu), launcher(corev1.PodFailed, gpu)}},
		{name: "no pods"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runsGPUVM(tc.pods); got != tc.want {
				t.Errorf("runsGPUVM() = %v, want %v", got, tc.want)
			}
		})
	}
}
