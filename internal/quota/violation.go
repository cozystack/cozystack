package quota

import "k8s.io/apimachinery/pkg/api/resource"

// GPUBudgetViolation is one declared GPU budget a refused transition takes
// over its limit. Class is empty for the total. Load is the least the budget
// would have to allow, with every budget explained before it at its limit.
type GPUBudgetViolation struct {
	Node        int
	Class       string
	Limit, Load resource.Quantity
}

type gpuKey struct {
	node  int
	class string
}

// ExplainGPUDenial names the budget a refused transition takes over: with the
// budgets off node's chain as declared, the one on the chain nearest to node,
// a class before the total of the same pool. It follows the
// rule that refused the transition: strict admission when old is nil or was
// valid, or the grandfathered ceilings of the debt rules. It reports nothing
// for a transition the rules allow. A negative node has no chain.
func ExplainGPUDenial(old *GPUProblem, next GPUProblem, node int) (GPUBudgetViolation, bool) {
	if node >= len(next.Nodes) {
		return GPUBudgetViolation{}, false
	}
	if old == nil {
		return explainGPU(next, nil, node)
	}
	if v, ok := explainIntrinsic(*old, next); ok {
		return v, true
	}
	validOld, err := CheckGPU(*old)
	if err != nil {
		return GPUBudgetViolation{}, false
	}
	shape, err := debtShape(*old, next)
	if err != nil {
		return GPUBudgetViolation{}, false
	}
	if validOld && shape != "declaration" {
		return explainGPU(next, nil, node)
	}
	_, priorLoads := forcedLoads(*old)
	ceilings := grandfathered(*old, next, priorLoads)
	return explainGPU(next, &ceilings, node)
}

// explainIntrinsic names the total that intrinsicAllowed refuses: one below
// its own pool's class guarantees where those may not exceed it.
func explainIntrinsic(old, next GPUProblem) (GPUBudgetViolation, bool) {
	i := intrinsicRefused(old, next)
	if i < 0 {
		return GPUBudgetViolation{}, false
	}
	return GPUBudgetViolation{Node: i, Limit: next.Nodes[i].Total.DeepCopy(), Load: sumQuantities(next.Nodes[i].Earmarks)}, true
}

// explainGPU lifts every budget, then restores them in the order of
// gpuKeysFrom; the first one whose limit makes the network infeasible is
// named, with the least flow its edge must carry once lifted again. That is
// one flow and one reduction, so the cost does not grow with the magnitude of
// a budget.
func explainGPU(p GPUProblem, ceilings *gpuCharges, node int) (GPUBudgetViolation, bool) {
	keys := gpuKeysFrom(p, node)
	bound := gpuBound(p, ceilings)
	restored := map[gpuKey]bool{}
	network := func(k gpuKey, limit resource.Quantity) (*circulation, map[gpuKey]budgetEdge) {
		return buildGPUNetwork(p, ceilings, bound, func(key gpuKey, declared resource.Quantity) resource.Quantity {
			if key == k {
				return limit
			}
			if restored[key] {
				return declared
			}
			return bound
		})
	}
	for _, k := range keys {
		if f, _ := network(k, gpuLimit(p, ceilings, k)); f.feasible() {
			restored[k] = true
			continue
		}
		f, edges := network(k, bound)
		if !f.feasible() {
			return GPUBudgetViolation{}, false
		}
		e := edges[k]
		forward := &f.graph[e.from][e.index]
		reverse := &f.graph[forward.to][forward.reverse]
		above := reverse.capacity.DeepCopy()
		forward.capacity = resource.Quantity{}
		reverse.capacity = resource.Quantity{}
		load := e.lower.DeepCopy()
		load.Add(above)
		load.Sub(f.maximum(e.from, forward.to, above))
		declared := p.Nodes[k.node].Earmarks[k.class]
		if k.class == "" {
			declared = *p.Nodes[k.node].Total
		}
		return GPUBudgetViolation{Node: k.node, Class: k.class, Limit: declared.DeepCopy(), Load: load}, true
	}
	return GPUBudgetViolation{}, false
}

// gpuKeysFrom lists every declared budget: the budgets off node's chain to
// the root first, which the write leaves as they are, then the chain, nearest
// first; classes before the total of the same pool.
func gpuKeysFrom(p GPUProblem, node int) []gpuKey {
	var chain []int
	onChain := make([]bool, len(p.Nodes))
	for i := node; i >= 0; i = p.Nodes[i].Parent {
		chain = append(chain, i)
		onChain[i] = true
	}
	var order []int
	for i := range p.Nodes {
		if !onChain[i] {
			order = append(order, i)
		}
	}
	order = append(order, chain...)
	var keys []gpuKey
	for _, i := range order {
		for _, c := range p.Classes {
			if _, ok := p.Nodes[i].Earmarks[c]; ok {
				keys = append(keys, gpuKey{node: i, class: c})
			}
		}
		if p.Nodes[i].Total != nil {
			keys = append(keys, gpuKey{node: i})
		}
	}
	return keys
}

func gpuLimit(p GPUProblem, ceilings *gpuCharges, k gpuKey) resource.Quantity {
	if k.class == "" {
		q := p.Nodes[k.node].Total.DeepCopy()
		if ceilings != nil {
			q = maximumQuantity(q, ceilings.total[k.node])
		}
		return q
	}
	q := p.Nodes[k.node].Earmarks[k.class].DeepCopy()
	if ceilings != nil {
		q = maximumQuantity(q, ceilings.class[k.node][k.class])
	}
	return q
}

func gpuBound(p GPUProblem, ceilings *gpuCharges) resource.Quantity {
	bound := resource.MustParse("1")
	for i, n := range p.Nodes {
		for _, values := range []map[string]resource.Quantity{n.Demand, n.Earmarks} {
			for _, q := range values {
				bound.Add(q)
			}
		}
		if n.Total != nil {
			bound.Add(*n.Total)
		}
		if ceilings != nil {
			bound.Add(ceilings.total[i])
			for _, q := range ceilings.class[i] {
				bound.Add(q)
			}
		}
	}
	return bound
}

// budgetEdge is where a budget's edge sits in a network: the adjacency list
// of from and the index in it, and the edge's lower bound.
type budgetEdge struct {
	from, index int
	lower       resource.Quantity
}

// buildGPUNetwork builds the network of boundedGPU with the upper bound of each
// budget taken from upper, which gets the budget's effective limit.
func buildGPUNetwork(p GPUProblem, ceilings *gpuCharges, bound resource.Quantity, upper func(gpuKey, resource.Quantity) resource.Quantity) (*circulation, map[gpuKey]budgetEdge) {
	n, c := len(p.Nodes), len(p.Classes)
	f := newCirculation(2 + n*(c+1))
	edges := map[gpuKey]budgetEdge{}
	left := func(i int) int { return 2 + i }
	right := func(i, j int) int { return 2 + n + i*c + j }
	zero := resource.Quantity{}
	for i, node := range p.Nodes {
		parent := 0
		if node.Parent >= 0 {
			parent = left(node.Parent)
		}
		lower, u := zero, bound
		if node.Total != nil {
			k := gpuKey{node: i}
			u = upper(k, gpuLimit(p, ceilings, k))
			if node.Parent >= 0 {
				lower = *node.Total
			}
			edges[k] = budgetEdge{from: parent, index: len(f.graph[parent]), lower: lower}
		}
		f.add(parent, left(i), lower, u)
		for j, class := range p.Classes {
			parentClass := 1
			if node.Parent >= 0 {
				parentClass = right(node.Parent, j)
			}
			lower, u = zero, bound
			if q, ok := node.Earmarks[class]; ok {
				k := gpuKey{node: i, class: class}
				lower = q
				u = upper(k, gpuLimit(p, ceilings, k))
				edges[k] = budgetEdge{from: right(i, j), index: len(f.graph[right(i, j)]), lower: lower}
			}
			f.add(right(i, j), parentClass, lower, u)
			f.add(left(i), right(i, j), node.Demand[class], bound)
		}
	}
	f.add(1, 0, zero, bound)
	return f, edges
}

// GPUCharge is what node reserves under its parent for class, or for the
// total when class is empty.
func GPUCharge(p GPUProblem, node int, class string) resource.Quantity {
	charges := forcedCharges(p)
	if class == "" {
		return charges.total[node].DeepCopy()
	}
	return charges.class[node][class].DeepCopy()
}
