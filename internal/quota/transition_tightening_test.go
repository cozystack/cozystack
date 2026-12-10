package quota

import (
	"errors"
	"testing"
)

// Lowering a budget below demand already held creates no new consumption, so
// the outcome must not depend on whether the node, a sibling or an ancestor
// was already overcommitted.
func TestGPUTighteningIndependentOfDebt(t *testing.T) {
	for _, tc := range []struct {
		name string
		rest []GPUNode
	}{
		{name: "standalone"},
		{name: "unlimited ancestor without sibling", rest: []GPUNode{{Parent: -1}}},
		{name: "unlimited ancestor with debt sibling", rest: []GPUNode{{Parent: -1}, {Parent: 0, Total: pointer("1"), Demand: amounts(map[string]string{"A": "2"})}}},
		{name: "finite ancestor with valid sibling", rest: []GPUNode{{Parent: -1, Total: pointer("20")}, {Parent: 0, Total: pointer("5"), Demand: amounts(map[string]string{"A": "5"})}}},
		{name: "finite ancestor with debt sibling", rest: []GPUNode{{Parent: -1, Total: pointer("20")}, {Parent: 0, Total: pointer("5"), Demand: amounts(map[string]string{"A": "7"})}}},
		{name: "finite ancestor in debt", rest: []GPUNode{{Parent: -1, Total: pointer("12")}, {Parent: 0, Total: pointer("5"), Demand: amounts(map[string]string{"A": "7"})}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := func(target GPUNode) (GPUProblem, int) {
				if len(tc.rest) == 0 {
					target.Parent = -1
					return gpu(target), 0
				}
				target.Parent = 0
				return gpu(append(append([]GPUNode(nil), tc.rest...), target)...), len(tc.rest)
			}
			healthy, i := tree(GPUNode{Total: pointer("10"), Demand: amounts(map[string]string{"A": "8"})})
			tightened := total(healthy, i, "4")
			decision(t, healthy, tightened, Allowed)
			decision(t, tightened, demand(tightened, i, "A", "9"), QuotaDenied)
			indebted, _ := tree(GPUNode{Total: pointer("5"), Demand: amounts(map[string]string{"A": "8"})})
			decision(t, indebted, total(indebted, i, "1"), Allowed)
			guaranteed, _ := tree(GPUNode{Total: pointer("10"), Earmarks: amounts(map[string]string{"A": "6"}), Demand: amounts(map[string]string{"A": "4"})})
			decision(t, guaranteed, earmark(guaranteed, i, "A", "2"), Allowed)
		})
	}
}

// A newly declared boundary must cover the demand under it on its own, while
// adding or removing a boundary that fits must not be refused just because the
// shared component is already overcommitted.
func TestGPUBoundaryPresenceTransitions(t *testing.T) {
	debt := gpu(GPUNode{Parent: -1, Total: pointer("1")}, GPUNode{Parent: 0, Demand: amounts(map[string]string{"A": "2"})}, GPUNode{Parent: 0, Demand: amounts(map[string]string{"A": "1"})})
	decision(t, debt, total(debt, 2, "1"), Allowed)
	decision(t, debt, total(debt, 2, "0"), QuotaDenied)
	decision(t, debt, earmark(debt, 2, "A", "1"), Allowed)
	decision(t, debt, earmark(debt, 2, "A", "0"), QuotaDenied)
	decision(t, debt, total(debt, 1, "1"), QuotaDenied)
	idle := demand(debt, 2, "A", "0")
	decision(t, idle, total(idle, 2, "0"), Allowed)
	bounded := total(debt, 2, "2")
	removed := copyGPU(bounded)
	removed.Nodes[2].Total = nil
	decision(t, bounded, removed, Allowed)

	healthy := gpu(GPUNode{Parent: -1, Total: pointer("10")}, GPUNode{Parent: 0, Demand: amounts(map[string]string{"A": "3"})}, GPUNode{Parent: 0, Total: pointer("5")})
	decision(t, healthy, total(healthy, 1, "2"), QuotaDenied)
	decision(t, healthy, total(healthy, 1, "3"), Allowed)
	decision(t, healthy, earmark(healthy, 1, "A", "2"), QuotaDenied)
	decision(t, healthy, earmark(healthy, 1, "A", "3"), Allowed)
	decision(t, healthy, total(healthy, 1, "6"), QuotaDenied)
}

// Own class guarantees above the node's own total follow the same rule as held
// demand: the total may be lowered under them, but no guarantee may grow while
// they exceed it, and a newly declared total must cover them.
func TestGPUOwnGuaranteesTighteningIsSymmetric(t *testing.T) {
	for _, oldTotal := range []string{"4", "3"} {
		p := gpu(GPUNode{Parent: -1, Total: pointer(oldTotal), Earmarks: amounts(map[string]string{"A": "2", "B": "2"})})
		lowered := total(p, 0, "2")
		decision(t, p, lowered, Allowed)
		decision(t, lowered, earmark(lowered, 0, "A", "3"), QuotaDenied)
	}
	open := gpu(GPUNode{Parent: -1, Earmarks: amounts(map[string]string{"A": "2"})})
	decision(t, open, total(open, 0, "1"), QuotaDenied)
	decision(t, open, total(open, 0, "2"), Allowed)
}

// A surviving boundary keeps only the load its subtree held, never its own old
// limit: a guarantee that is lowered stops counting as capacity, so a reserved
// total it used to absorb moves onto the ancestors.
func TestGPUSurvivingBoundaryKeepsOnlyPriorLoad(t *testing.T) {
	g := func(nodes ...GPUNode) GPUProblem { return copyGPU(gpu(nodes...)) }
	exact := g(GPUNode{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"B": "2"})}, GPUNode{Parent: 0, Total: pointer("2"), Earmarks: amounts(map[string]string{"B": "2"})})
	decision(t, exact, earmark(exact, 1, "B", "0"), QuotaDenied)
	spare := total(exact, 0, "4")
	decision(t, spare, earmark(spare, 1, "B", "0"), Allowed)
	indebted := g(GPUNode{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"B": "2"})}, GPUNode{Parent: 0, Total: pointer("2"), Earmarks: amounts(map[string]string{"B": "3"})})
	decision(t, indebted, earmark(indebted, 1, "B", "0"), QuotaDenied)
	decision(t, indebted, earmark(indebted, 1, "B", "1"), Allowed)
	decision(t, indebted, earmark(indebted, 1, "B", "2"), Allowed)

	for _, parent := range []string{"10", "5"} {
		over := g(GPUNode{Parent: -1, Total: pointer(parent)}, GPUNode{Parent: 0, Total: pointer("2"), Demand: amounts(map[string]string{"A": "5"})})
		decision(t, over, total(over, 1, "4"), Allowed)
		decision(t, over, total(over, 1, "1"), Allowed)
	}
	over := g(GPUNode{Parent: -1, Total: pointer("5")}, GPUNode{Parent: 0, Total: pointer("2"), Demand: amounts(map[string]string{"A": "5"})})
	decision(t, over, total(over, 1, "6"), QuotaDenied)
	classOver := g(GPUNode{Parent: -1, Total: pointer("10")}, GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "2"}), Demand: amounts(map[string]string{"A": "5"})})
	decision(t, classOver, earmark(classOver, 1, "A", "4"), Allowed)

	reserved := g(GPUNode{Parent: -1, Total: pointer("5")}, GPUNode{Parent: 0, Total: pointer("4"), Demand: amounts(map[string]string{"A": "1"})}, GPUNode{Parent: 0})
	decision(t, reserved, total(reserved, 1, "2"), Allowed)
	decision(t, reserved, total(reserved, 1, "6"), QuotaDenied)
	decision(t, reserved, total(reserved, 2, "1"), Allowed)
	decision(t, reserved, total(reserved, 2, "2"), QuotaDenied)
}

// Lowering a total while adding a guarantee in the same declaration keeps only
// the load held under that total, not the old total itself.
func TestGPULoweredTotalKeepsOnlyHeldLoad(t *testing.T) {
	for _, parent := range []*GPUNode{nil, {Parent: -1}, {Parent: -1, Total: pointer("20")}} {
		var p GPUProblem
		i := 0
		if parent == nil {
			p = copyGPU(gpu(GPUNode{Parent: -1, Total: pointer("10"), Demand: amounts(map[string]string{"B": "3"})}))
		} else {
			p = copyGPU(gpu(*parent, GPUNode{Parent: 0, Total: pointer("10"), Demand: amounts(map[string]string{"B": "3"})}))
			i = 1
		}
		decision(t, p, earmark(total(p, i, "4"), i, "A", "4"), QuotaDenied)
		decision(t, p, earmark(total(p, i, "4"), i, "A", "1"), Allowed)
	}
}

// From a valid snapshot a class switch that no longer fits is a budget
// refusal, not an unsupported shape: the hoster sees why it was refused.
func TestGPUValidOldClassSwitchIsDenied(t *testing.T) {
	old := copyGPU(gpu(GPUNode{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"B": "1"}), Demand: amounts(map[string]string{"B": "1"})}, GPUNode{Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{"B": "0"})}))
	decision(t, old, demand(demand(old, 0, "B", "0"), 0, "A", "2"), QuotaDenied)
}

// Two pools changing their declarations in one transition stay unsupported
// while the component is overcommitted, even when each change alone fits.
func TestGPUTwoDeclarationChangesInDebtAreUnsupported(t *testing.T) {
	old := copyGPU(gpu(GPUNode{Parent: -1, Total: pointer("1")}, GPUNode{Parent: 0, Demand: amounts(map[string]string{"A": "2"})}, GPUNode{Parent: 0}, GPUNode{Parent: 0}))
	decision(t, old, total(old, 2, "0"), Allowed)
	decision(t, old, total(old, 3, "0"), Allowed)
	_, err := CheckGPUTransition(old, total(total(old, 2, "0"), 3, "0"))
	var unsupported *UnsupportedDebtTransition
	if !errors.As(err, &unsupported) {
		t.Fatalf("err=%v, want an unsupported transition", err)
	}
}
