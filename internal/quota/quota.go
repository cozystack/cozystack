package quota

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"
)

// GPUNode describes a budget envelope, not physical device availability.
// Earmarks are fixed class reservations and local class ceilings, inside Total.
// Nil Total is unbounded; Parent -1 identifies the root.
type GPUNode struct {
	Parent   int
	Earmarks map[string]resource.Quantity
	Total    *resource.Quantity
	Demand   map[string]resource.Quantity
}

// GPUProblem uses a closed class universe. An open-universe caller must include
// an unconstrained residual class, independently of installed device capacity.
type GPUProblem struct {
	Classes []string
	Nodes   []GPUNode
}

// CheckGPU checks a complete, valid-state reservation snapshot. It does not
// authorize updates from an overcommitted snapshot or promise future class mixes.
func CheckGPU(problem GPUProblem) (bool, error) {
	nodes, classes := problem.Nodes, problem.Classes
	parents := make([]int, len(nodes))
	for i, n := range nodes {
		parents[i] = n.Parent
	}
	if _, _, err := topology(parents); err != nil {
		return false, err
	}
	known := make(map[string]bool, len(classes))
	for _, class := range classes {
		if class == "" || known[class] {
			return false, fmt.Errorf("class identifiers must be nonempty and unique")
		}
		known[class] = true
	}
	bound := resource.Quantity{}
	for i, n := range nodes {
		if n.Total != nil {
			if n.Total.Sign() < 0 {
				return false, fmt.Errorf("node %d has a negative total", i)
			}
			bound.Add(*n.Total)
		}
		for _, values := range []map[string]resource.Quantity{n.Earmarks, n.Demand} {
			for class, q := range values {
				if !known[class] {
					return false, fmt.Errorf("node %d references a class outside the universe", i)
				}
				if q.Sign() < 0 {
					return false, fmt.Errorf("node %d has a negative class quantity", i)
				}
				bound.Add(q)
			}
		}
	}
	// The two laminar trees share only per-node, per-class atoms. Once flow
	// enters a class tree it cannot change class on its path to the root.
	totalVertex := func(i int) int { return 2 + i }
	classVertex := func(i, j int) int { return 2 + len(nodes) + i*len(classes) + j }
	baseVertices := 2 + len(nodes)*(len(classes)+1)
	flow := newCirculation(baseVertices)
	zero := resource.Quantity{}
	for i, n := range nodes {
		parent := 0
		if n.Parent >= 0 {
			parent = totalVertex(n.Parent)
		}
		lower, upper := zero, bound
		if n.Total != nil {
			upper = *n.Total
			if n.Parent >= 0 {
				lower = *n.Total
			}
		}
		flow.add(parent, totalVertex(i), lower, upper)
		for j, class := range classes {
			parentClass := 1
			if n.Parent >= 0 {
				parentClass = classVertex(n.Parent, j)
			}
			lower, upper = zero, bound
			if earmark, exists := n.Earmarks[class]; exists {
				lower, upper = earmark, earmark
			}
			flow.add(classVertex(i, j), parentClass, lower, upper)
			flow.add(totalVertex(i), classVertex(i, j), n.Demand[class], bound)
		}
	}
	flow.add(1, 0, zero, bound)
	return flow.feasible(), nil
}
