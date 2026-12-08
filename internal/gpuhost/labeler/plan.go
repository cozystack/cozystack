// SPDX-License-Identifier: Apache-2.0

// Package labeler sets the workload and model labels of GPU nodes from the
// layout, holding back a change that would alter the profiles of a node
// while it runs GPU VMs.
package labeler

import (
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/cozystack/cozystack/internal/gpuhost"
	"github.com/cozystack/cozystack/internal/gpuhost/agent"
)

// plan returns the label changes for a node, a nil value deleting the label.
// A change that alters the profiles the agent writes waits while the node runs
// GPU VMs. Once a change removes a profile, the node stays pending until it
// boots again, since the agent clears a profile only to write another one.
func plan(node *corev1.Node, layoutLabels map[string]string, gpuVM bool) map[string]*string {
	cur := node.Labels
	// The layout owns every model label: a model it no longer names is
	// passthrough, so its profile goes through the same removal as any other.
	desired := maps.Clone(layoutLabels)
	for k, v := range cur {
		if _, _, ok := gpuhost.ParseModelLabel(k); ok && v != gpuhost.Passthrough {
			if _, named := desired[k]; !named {
				desired[k] = gpuhost.Passthrough
			}
		}
	}
	next := maps.Clone(cur)
	if next == nil {
		next = map[string]string{}
	}
	maps.Copy(next, desired)
	curProfiles := agent.DesiredProfiles(cur)
	nextProfiles := agent.DesiredProfiles(next)

	changes := map[string]*string{}
	pendingValue, isPending := cur[gpuhost.LayoutPendingLabel]

	if !maps.Equal(curProfiles, nextProfiles) && gpuVM {
		// A boot ID left from an earlier removal that the node has since booted
		// past would tell the hoster to reboot again; the node now waits for a
		// drain.
		if !isPending || (pendingValue != "true" && pendingValue != node.Status.NodeInfo.BootID) {
			changes[gpuhost.LayoutPendingLabel] = new("true")
		}
		return changes
	}
	for k, v := range desired {
		if cur[k] != v {
			changes[k] = new(v)
		}
	}

	removed := false
	for model := range curProfiles {
		if _, ok := nextProfiles[model]; !ok {
			removed = true
		}
	}
	// A pending "true" never equals a boot ID, so it ends here as well.
	switch {
	case removed:
		changes[gpuhost.LayoutPendingLabel] = new(node.Status.NodeInfo.BootID)
	case isPending && node.Status.NodeInfo.BootID != pendingValue:
		changes[gpuhost.LayoutPendingLabel] = nil
	}
	return changes
}

// runsGPUVM reports whether any virt-launcher pod that has not finished
// requests an NVIDIA device.
func runsGPUVM(pods []corev1.Pod) bool {
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, c := range p.Spec.Containers {
			for name := range c.Resources.Requests {
				if strings.HasPrefix(string(name), "nvidia.com/") {
					return true
				}
			}
		}
	}
	return false
}
