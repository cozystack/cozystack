package quota

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"
)

type gpuCharges struct {
	total []resource.Quantity
	class []map[string]resource.Quantity
}

func sumQuantities(values map[string]resource.Quantity) resource.Quantity {
	q := resource.Quantity{}
	for _, v := range values {
		q.Add(v)
	}
	return q
}

func forcedCharges(p GPUProblem) gpuCharges {
	charges, _ := forcedLoads(p)
	return charges
}

// forcedLoads returns each node's charge on its parent and, separately, the
// load held under each of its own boundaries. A class load leaves out the
// node's guarantee for that class; the total load leaves out the node's own
// total but keeps its class guarantees, which are reservations inside it.
func forcedLoads(p GPUProblem) (gpuCharges, gpuCharges) {
	parents := make([]int, len(p.Nodes))
	for i, n := range p.Nodes {
		parents[i] = n.Parent
	}
	root, children, _ := topology(parents)
	out := gpuCharges{total: make([]resource.Quantity, len(p.Nodes)), class: make([]map[string]resource.Quantity, len(p.Nodes))}
	loads := gpuCharges{total: make([]resource.Quantity, len(p.Nodes)), class: make([]map[string]resource.Quantity, len(p.Nodes))}
	var visit func(int)
	visit = func(i int) {
		n := p.Nodes[i]
		out.class[i] = make(map[string]resource.Quantity, len(p.Classes))
		loads.class[i] = make(map[string]resource.Quantity, len(p.Classes))
		needed := sumQuantities(n.Demand)
		for _, child := range children[i] {
			visit(child)
			needed.Add(out.total[child])
		}
		for _, c := range p.Classes {
			q := n.Demand[c].DeepCopy()
			for _, child := range children[i] {
				q.Add(out.class[child][c])
			}
			loads.class[i][c] = q.DeepCopy()
			out.class[i][c] = maximumQuantity(q, n.Earmarks[c])
		}
		out.total[i] = maximumQuantity(needed, sumQuantities(out.class[i]))
		loads.total[i] = out.total[i].DeepCopy()
		if n.Parent >= 0 && n.Total != nil {
			out.total[i] = maximumQuantity(out.total[i], *n.Total)
		}
	}
	visit(root)
	return out, loads
}

func sameValues(a, b map[string]resource.Quantity, classes []string, presence bool) bool {
	for _, c := range classes {
		av, ae := a[c]
		bv, be := b[c]
		if av.Cmp(bv) != 0 || presence && ae != be {
			return false
		}
	}
	return true
}

func debtShape(old, next GPUProblem) (string, error) {
	if !slices.Equal(old.Classes, next.Classes) || len(old.Nodes) != len(next.Nodes) {
		return "", &UnsupportedDebtTransition{Shape: "class universe or topology change"}
	}
	changedDeclarations := 0
	shrink, grow := true, true
	for i, n := range next.Nodes {
		prev := old.Nodes[i]
		if n.Parent != prev.Parent {
			return "", &UnsupportedDebtTransition{Shape: "topology change"}
		}
		if !sameQuantity(n.Total, prev.Total) || !sameValues(n.Earmarks, prev.Earmarks, next.Classes, true) {
			changedDeclarations++
		}
		for _, c := range next.Classes {
			v := n.Demand[c]
			cmp := v.Cmp(prev.Demand[c])
			shrink = shrink && cmp <= 0
			grow = grow && cmp >= 0
		}
	}
	if changedDeclarations == 0 && shrink {
		return "shrink", nil
	}
	if changedDeclarations == 0 && grow {
		return "growth", nil
	}
	if changedDeclarations == 1 && shrink && grow {
		return "declaration", nil
	}
	return "mixed", nil
}

// intrinsicAllowed lets a total fall below the node's own class guarantees,
// as it may fall below held demand, but no guarantee may grow while they
// exceed it, and a newly declared total gets no such allowance.
func intrinsicAllowed(old, next GPUProblem) bool {
	return intrinsicRefused(old, next) < 0
}

// intrinsicRefused is the first node intrinsicAllowed refuses, or -1.
func intrinsicRefused(old, next GPUProblem) int {
	for i, n := range next.Nodes {
		if n.Total == nil {
			continue
		}
		sum := sumQuantities(n.Earmarks)
		if sum.Cmp(*n.Total) <= 0 {
			continue
		}
		if i >= len(old.Nodes) || old.Nodes[i].Parent != n.Parent || old.Nodes[i].Total == nil {
			return i
		}
		for c, v := range n.Earmarks {
			if v.Cmp(old.Nodes[i].Earmarks[c]) > 0 {
				return i
			}
		}
	}
	return -1
}

// grandfathered returns the charges each boundary of next may keep: a
// surviving boundary keeps the load its subtree held, never its own old limit,
// and a newly declared one only its limit. Forced loads can undercount a load
// that class coupling makes larger, which only refuses more.
func grandfathered(old, next GPUProblem, prior gpuCharges) gpuCharges {
	out := gpuCharges{total: make([]resource.Quantity, len(next.Nodes)), class: make([]map[string]resource.Quantity, len(next.Nodes))}
	for i, n := range next.Nodes {
		out.class[i] = make(map[string]resource.Quantity, len(n.Earmarks))
		if n.Total != nil && old.Nodes[i].Total != nil {
			out.total[i] = prior.total[i].DeepCopy()
		}
		for c := range n.Earmarks {
			if _, kept := old.Nodes[i].Earmarks[c]; kept {
				out.class[i][c] = prior.class[i][c].DeepCopy()
			}
		}
	}
	return out
}

func chargesExceeded(next GPUProblem, ceilings, current gpuCharges) bool {
	for i, n := range next.Nodes {
		if n.Total != nil && current.total[i].Cmp(maximumQuantity(*n.Total, ceilings.total[i])) > 0 {
			return true
		}
		for c, b := range n.Earmarks {
			v := current.class[i][c]
			if v.Cmp(maximumQuantity(b, ceilings.class[i][c])) > 0 {
				return true
			}
		}
	}
	return false
}

// CheckGPUTransition implements strict admission and the declared limited debt
// shapes. Node indices and class order must be stable across a debt transition.
func CheckGPUTransition(old, next GPUProblem) (Decision, error) {
	if len(next.Classes) == 0 {
		return Undecided, &InvalidIncoming{Cause: fmt.Errorf("class universe is empty")}
	}
	strict, err := CheckGPU(next)
	if err != nil {
		return Undecided, &InvalidIncoming{Cause: err}
	}
	if strict {
		return Allowed, nil
	}
	validOld, err := CheckGPU(old)
	if err != nil {
		return Undecided, &UnavailableState{Cause: err}
	}
	if !intrinsicAllowed(old, next) {
		return QuotaDenied, nil
	}
	shape, err := debtShape(old, next)
	if err != nil {
		return Undecided, err
	}
	if shape == "shrink" {
		return Allowed, nil
	}
	// From a valid snapshot only a change to one node's declarations over
	// unchanged demand, such as lowering a budget below held demand, takes the
	// debt rules. A node's total and guarantees count as one declaration.
	if validOld && shape != "declaration" {
		return QuotaDenied, nil
	}
	prior, priorLoads := forcedLoads(old)
	current := forcedCharges(next)
	ceilings := grandfathered(old, next, priorLoads)
	if chargesExceeded(next, ceilings, current) {
		return QuotaDenied, nil
	}
	if shape == "mixed" {
		return Undecided, &UnsupportedDebtTransition{Shape: "mixed demand redistribution or multiple declaration changes"}
	}
	if !minimalDebtCertificate(old, prior) {
		return Undecided, &UnsupportedDebtTransition{Shape: "coupled debt without jointly minimal boundary loads"}
	}
	network := boundedGPU(next, &ceilings)
	if network.flow.feasible() {
		return Allowed, nil
	}
	return QuotaDenied, nil
}

func minimalDebtCertificate(p GPUProblem, charges gpuCharges) bool {
	network := boundedGPU(p, &charges)
	return network.flow.feasible()
}
