package quota

import "fmt"

// topology returns the root of a parent-indexed tree and each node's children,
// refusing a forest, a dangling parent or a cycle.
func topology(parents []int) (int, [][]int, error) {
	if len(parents) == 0 {
		return 0, nil, fmt.Errorf("quota tree is empty")
	}
	root := -1
	children := make([][]int, len(parents))
	for i, parent := range parents {
		if parent == -1 {
			if root >= 0 {
				return 0, nil, fmt.Errorf("quota input must contain one tree")
			}
			root = i
		} else {
			if parent < 0 || parent >= len(parents) {
				return 0, nil, fmt.Errorf("node %d has an invalid parent", i)
			}
			children[parent] = append(children[parent], i)
		}
	}
	colors := make([]uint8, len(parents))
	var visit func(int) bool
	visit = func(i int) bool {
		if colors[i] == 1 {
			return false
		}
		if colors[i] == 2 {
			return true
		}
		colors[i] = 1
		if parents[i] >= 0 && !visit(parents[i]) {
			return false
		}
		colors[i] = 2
		return true
	}
	for i := range parents {
		if !visit(i) {
			return 0, nil, fmt.Errorf("quota topology contains a cycle")
		}
	}
	if root < 0 {
		return 0, nil, fmt.Errorf("quota topology has no root")
	}
	return root, children, nil
}
