package application

import (
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
)

// A write is decided over the pools that can constrain it, so a branch joined
// to it only through an undeclared ancestor stays out of the decision.
func TestGPUWriteComponentFollowsTheDeclaringChain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		root  map[string]string
		nodes int
	}{
		{name: "undeclared root keeps the other branch out", nodes: 2},
		{name: "declaring root brings every branch in", root: map[string]string{"gpuclass.cozystack.io/devices": "10"}, nodes: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := &helmv2.HelmReleaseList{}
			for _, hr := range []*helmv2.HelmRelease{
				tenantHelmRelease(t, "root", rootTenantNamespace, tc.root),
				tenantHelmRelease(t, "a", rootTenantNamespace, map[string]string{"gpuclass.cozystack.io/devices": "1"}),
				tenantHelmRelease(t, "deep", "tenant-a", map[string]string{"gpuclass.cozystack.io/devices": "2"}),
				tenantHelmRelease(t, "b", rootTenantNamespace, map[string]string{"a.gpuclass.cozystack.io/devices": "3"}),
			} {
				list.Items = append(list.Items, *hr)
			}
			r := gpuProducerREST(t, vmInstanceKind, new(int))
			state, err := r.gpuSnapshotFromList(list, "tenant-b", nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			oldPart, nextPart, hasOld, bounded, _ := gpuWriteComponents(state, state, "tenant-b")
			if !bounded || !hasOld || len(nextPart.Nodes) != tc.nodes || len(oldPart.Nodes) != tc.nodes {
				t.Fatalf("bounded=%v hasOld=%v nodes=%d/%d, want %d", bounded, hasOld, len(oldPart.Nodes), len(nextPart.Nodes), tc.nodes)
			}
		})
	}
}
