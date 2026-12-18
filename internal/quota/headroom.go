package quota

import (
	"fmt"
	"math"
	"math/big"

	"k8s.io/apimachinery/pkg/api/resource"
)

// RemainingBudget converts to the existing whole-unit display domain only.
func (h Headroom) RemainingBudget() *int64 {
	if h.Unlimited {
		return nil
	}
	d := h.Exact.AsDec()
	n := new(big.Int).Set(d.UnscaledBig())
	scale := int64(d.Scale())
	if scale > 0 {
		n.Quo(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(scale), nil))
	} else if scale < 0 {
		n.Mul(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(-scale), nil))
	}
	value := int64(0)
	if n.Sign() > 0 {
		value = math.MaxInt64
		if n.IsInt64() {
			value = n.Int64()
		}
	}
	return &value
}

type atomEdge struct {
	from, index, to int
}
type gpuNetwork struct {
	flow  *circulation
	atoms [][]atomEdge
	free  [][]int
	bound resource.Quantity
}

func boundedGPU(p GPUProblem, ceilings *gpuCharges) gpuNetwork {
	n, c := len(p.Nodes), len(p.Classes)
	vertices := 2 + n*(c+1)
	out := gpuNetwork{flow: newCirculation(vertices), atoms: make([][]atomEdge, n), free: make([][]int, vertices), bound: resource.MustParse("1")}
	for i, node := range p.Nodes {
		for _, values := range []map[string]resource.Quantity{node.Demand, node.Earmarks} {
			for _, q := range values {
				out.bound.Add(q)
			}
		}
		if node.Total != nil {
			q := node.Total.DeepCopy()
			if ceilings != nil {
				q = maximumQuantity(q, ceilings.total[i])
			}
			out.bound.Add(q)
			out.bound.Add(*node.Total)
		}
		for class, q := range node.Earmarks {
			if ceilings != nil {
				q = maximumQuantity(q, ceilings.class[i][class])
			}
			out.bound.Add(q)
		}
	}
	zero := resource.Quantity{}
	add := func(from, to int, lower resource.Quantity, upper *resource.Quantity) {
		u := out.bound
		if upper != nil {
			u = *upper
		} else {
			out.free[from] = append(out.free[from], to)
		}
		out.flow.add(from, to, lower, u)
	}
	left := func(i int) int { return 2 + i }
	right := func(i, j int) int { return 2 + n + i*c + j }
	for i, node := range p.Nodes {
		parent := 0
		if node.Parent >= 0 {
			parent = left(node.Parent)
		}
		lower := zero
		var upper *resource.Quantity
		if node.Total != nil {
			u := node.Total.DeepCopy()
			if ceilings != nil {
				u = maximumQuantity(u, ceilings.total[i])
			}
			upper = &u
			if node.Parent >= 0 {
				lower = *node.Total
			}
		}
		add(parent, left(i), lower, upper)
		out.atoms[i] = make([]atomEdge, c)
		for j, class := range p.Classes {
			parentClass := 1
			if node.Parent >= 0 {
				parentClass = right(node.Parent, j)
			}
			lower = zero
			upper = nil
			if q, exists := node.Earmarks[class]; exists {
				lower = q
				u := q.DeepCopy()
				if ceilings != nil {
					u = maximumQuantity(u, ceilings.class[i][class])
				}
				upper = &u
			}
			add(right(i, j), parentClass, lower, upper)
			out.atoms[i][j] = atomEdge{from: left(i), index: len(out.flow.graph[left(i)]), to: right(i, j)}
			add(left(i), right(i, j), node.Demand[class], nil)
		}
	}
	add(1, 0, zero, nil)
	return out
}

func (n gpuNetwork) unboundedPath(start, end, skipFrom, skipTo int) bool {
	seen := make([]bool, len(n.free))
	seen[start] = true
	queue := []int{start}
	for head := 0; head < len(queue); head++ {
		v := queue[head]
		if v == end {
			return true
		}
		for _, to := range n.free[v] {
			if v == skipFrom && to == skipTo {
				continue
			}
			if !seen[to] {
				seen[to] = true
				queue = append(queue, to)
			}
		}
	}
	return false
}

func (n gpuNetwork) headroom(node, class int) Headroom {
	a := n.atoms[node][class]
	if n.unboundedPath(a.to, a.from, a.from, a.to) {
		return Headroom{Unlimited: true}
	}
	forward := &n.flow.graph[a.from][a.index]
	reverse := &n.flow.graph[a.to][forward.reverse]
	surplus := reverse.capacity.DeepCopy()
	forward.capacity = resource.Quantity{}
	reverse.capacity = resource.Quantity{}
	surplus.Add(n.flow.maximum(a.to, a.from, n.bound))
	return Headroom{Exact: surplus}
}

// GPUHeadroom maximizes one additional class coordinate under the same limited
// transition policy. It never treats an arbitrary old class split as authority.
func GPUHeadroom(p GPUProblem, node int, class string) (Headroom, error) {
	if _, err := CheckGPU(p); err != nil {
		return Headroom{}, &UnavailableState{Cause: err}
	}
	if node < 0 || node >= len(p.Nodes) {
		return Headroom{}, &InvalidIncoming{Cause: fmt.Errorf("headroom target is outside the tree")}
	}
	index := -1
	for i, c := range p.Classes {
		if c == class {
			index = i
		}
	}
	if index < 0 {
		return Headroom{}, &InvalidIncoming{Cause: fmt.Errorf("headroom class is outside the universe")}
	}
	top := GPUComponentTop(p, node)
	if top < 0 {
		return Headroom{Unlimited: true}, nil
	}
	p, remap := GPUComponent(p, top)
	node = remap[node]
	strict, err := CheckGPU(p)
	if err != nil {
		return Headroom{}, &UnavailableState{Cause: err}
	}
	var ceilings *gpuCharges
	if !strict {
		prior := forcedCharges(p)
		if !minimalDebtCertificate(p, prior) {
			return Headroom{}, &UnsupportedDebtTransition{Shape: "coupled debt without jointly minimal boundary loads"}
		}
		ceilings = &prior
	}
	network := boundedGPU(p, ceilings)
	if !network.flow.feasible() {
		return Headroom{}, fmt.Errorf("quota headroom certificate invariant failed")
	}
	return network.headroom(node, index), nil
}
