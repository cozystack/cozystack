package quota

func declaresGPUBudget(n GPUNode) bool { return n.Total != nil || len(n.Earmarks) > 0 }

// GPUComponentTop returns node's highest ancestor-or-self that declares a GPU
// budget, or -1 when none does and node is unbounded. Branches joined only
// through undeclared ancestors share no bound, so the subtree of this node is
// everything that can constrain demand at node. p must be a valid tree.
func GPUComponentTop(p GPUProblem, node int) int {
	top := -1
	for i := node; i >= 0; i = p.Nodes[i].Parent {
		if declaresGPUBudget(p.Nodes[i]) {
			top = i
		}
	}
	return top
}

// GPUComponent returns the subtree of top, under an undeclared root standing
// in for the ancestors above it, and the index of every kept node.
func GPUComponent(p GPUProblem, top int) (GPUProblem, map[int]int) {
	children := make([][]int, len(p.Nodes))
	for i, n := range p.Nodes {
		if n.Parent >= 0 {
			children[n.Parent] = append(children[n.Parent], i)
		}
	}
	component := GPUProblem{Classes: p.Classes}
	rootParent := -1
	if p.Nodes[top].Parent >= 0 {
		// The top keeps a parent, so its total stays a reservation the
		// ancestors must provide, exactly as in the whole tree.
		component.Nodes = append(component.Nodes, GPUNode{Parent: -1})
		rootParent = 0
	}
	remap := map[int]int{}
	var visit func(old, parent int)
	visit = func(old, parent int) {
		n := p.Nodes[old]
		n.Parent = parent
		remap[old] = len(component.Nodes)
		component.Nodes = append(component.Nodes, n)
		for _, child := range children[old] {
			visit(child, remap[old])
		}
	}
	visit(top, rootParent)
	return component, remap
}
