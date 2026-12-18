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
)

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
