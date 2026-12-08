// SPDX-License-Identifier: Apache-2.0

// Package agent writes the vGPU profiles a node's labels ask for into the
// SR-IOV virtual functions of its GPUs.
package agent

import "github.com/cozystack/cozystack/internal/gpuhost"

// DesiredProfiles returns the vGPU profile each GPU model on a node should
// carry, keyed by "<vendor>:<device>". It is empty unless the node's workload
// is vm-vgpu: a passthrough node keeps whatever its VFs carry.
func DesiredProfiles(labels map[string]string) map[string]string {
	profiles := map[string]string{}
	if labels[gpuhost.WorkloadLabel] != gpuhost.WorkloadVGPU {
		return profiles
	}
	for key, value := range labels {
		vendor, device, ok := gpuhost.ParseModelLabel(key)
		if !ok || value == gpuhost.Passthrough {
			continue
		}
		profiles[vendor+":"+device] = value
	}
	return profiles
}
