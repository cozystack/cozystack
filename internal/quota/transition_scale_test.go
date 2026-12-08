package quota

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestLimitedTransitionScale(t *testing.T) {
	for _, size := range [][2]int{{32, 3}, {128, 16}, {512, 3}} {
		for _, magnitude := range []string{"1", "1e18", "1e60"} {
			t.Run(fmt.Sprintf("N%d_C%d_%s", size[0], size[1], magnitude), func(t *testing.T) {
				start := time.Now()
				n, c := size[0], size[1]
				q := quantity(magnitude)
				p := GPUProblem{Nodes: make([]GPUNode, n)}
				for j := 0; j < c; j++ {
					p.Classes = append(p.Classes, fmt.Sprintf("class%d", j))
				}
				cap := resource.Quantity{}
				for i := 1; i < n-1; i++ {
					cap.Add(q)
				}
				p.Nodes[0] = GPUNode{Parent: -1, Total: &cap}
				for i := 1; i < n; i++ {
					v := q.DeepCopy()
					p.Nodes[i] = GPUNode{Parent: 0, Total: &v}
				}
				checkHeadroom(t, p, n-1, p.Classes[c-1], magnitude, false)
				decision(t, p, p, Allowed)
				t.Logf("elapsed=%s; polynomial graph, no iteration over units", time.Since(start))
			})
		}
	}
}

func TestHeadroomReverseRerouting(t *testing.T) {
	p := gpu(GPUNode{Parent: -1, Total: pointer("4"), Earmarks: amounts(map[string]string{"A": "2", "B": "2"})}, GPUNode{Parent: 0, Total: pointer("2")}, GPUNode{Parent: 0, Total: pointer("2")})
	checkHeadroom(t, p, 1, "B", "2", false)
	checkHeadroom(t, demand(p, 2, "B", "1"), 1, "B", "1", false)
}
