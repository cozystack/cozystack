// SPDX-License-Identifier: Apache-2.0

// Package gpuhost holds the node labels the GPU host layer writes and reads.
package gpuhost

import "regexp"

const (
	// WorkloadLabel is the GPU Operator's per-node workload label. Its default
	// workload applies to unlabelled nodes without writing the label, so the
	// host layer writes it on every node it covers.
	WorkloadLabel = "nvidia.com/gpu.workload.config"

	WorkloadVGPU        = "vm-vgpu"
	WorkloadPassthrough = "vm-passthrough"

	// Passthrough is the model label value for a model none of whose GPUs on
	// the node is split into VFs.
	Passthrough = "passthrough"

	// LayoutPendingLabel marks a node whose layout change waits. "true" waits
	// for the node to have no GPU VMs; a boot ID waits for the node to boot
	// with another one, because a removed profile stays on the VFs until then.
	LayoutPendingLabel = "cozystack.io/gpu-layout-pending"

	// GPUNodeLabel is the node feature discovery label of a node with an
	// NVIDIA PCI device, as the GPU Operator configures discovery.
	GPUNodeLabel = "feature.node.kubernetes.io/pci-10de.present"
)

// IsLabelerOwned reports whether the layout writes the label key itself.
func IsLabelerOwned(key string) bool {
	_, _, model := ParseModelLabel(key)
	return model || key == WorkloadLabel || key == LayoutPendingLabel
}

// ModelLabel returns the label key for a GPU model given as PCI vendor and
// device IDs in lowercase hex, such as "10de" and "26b9". Its value is the
// profile the layout asks for, or the previous one while a profile change
// waits for GPU VMs, not what the GPUs carry: the agent reports that in the
// cozystack.io/GPULayoutApplied condition of its pod.
func ModelLabel(vendor, device string) string {
	return "cozystack.io/gpu-" + vendor + "-" + device
}

// modelLabel matches cozystack.io/gpu-<vendor>-<device> with PCI IDs in
// lowercase hex, and nothing else under that prefix.
var modelLabel = regexp.MustCompile(`^cozystack\.io/gpu-([0-9a-f]{4})-([0-9a-f]{4})$`)

// ParseModelLabel returns the PCI vendor and device IDs of a model label key.
func ParseModelLabel(key string) (vendor, device string, ok bool) {
	m := modelLabel.FindStringSubmatch(key)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}
