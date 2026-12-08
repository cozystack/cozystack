package quota

import (
	"errors"
	"testing"
)

// Uncertified debt couples only the pools under its nearest GPU-declaring
// ancestors. A branch that shares no such ancestor keeps its own headroom,
// while a branch under a declaring common ancestor fails with the debt.
func TestGPUHeadroomUncertifiedDebtStaysInItsComponent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		root     GPUNode
		isolated bool
	}{
		{name: "undeclared root isolates the branches", root: GPUNode{Parent: -1}, isolated: true},
		{name: "declaring root couples the branches", root: GPUNode{Parent: -1, Total: pointer("10")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := gpu(
				tc.root,
				GPUNode{Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "0", "B": "0", "other": "0"})},
				GPUNode{Parent: 1, Total: pointer("2")},
				GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "3"})},
			)
			var unsupported *UnsupportedDebtTransition
			if _, err := GPUHeadroom(p, 2, "A"); !errors.As(err, &unsupported) {
				t.Fatalf("debtor err=%v, the fixture must hold uncertified coupled debt", err)
			}
			h, err := GPUHeadroom(p, 3, "A")
			if !tc.isolated {
				if !errors.As(err, &unsupported) {
					t.Fatalf("coupled branch err=%v, want the shared ancestor's uncertified debt", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("isolated branch err=%v, another branch's debt must not reach it", err)
			}
			if left := h.RemainingBudget(); left == nil || *left != 3 {
				t.Fatalf("isolated branch remaining=%v, want its own earmark 3", left)
			}
		})
	}
}

// Admission of a write in one branch is decided by that branch's component
// alone, so an uncertified debt elsewhere neither refuses nor blocks it.
func TestGPUTransitionUncertifiedDebtStaysInItsComponent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		root     GPUNode
		isolated bool
	}{
		{name: "undeclared root isolates the branches", root: GPUNode{Parent: -1}, isolated: true},
		{name: "declaring root couples the branches", root: GPUNode{Parent: -1, Total: pointer("10")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := gpu(
				tc.root,
				GPUNode{Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "0", "B": "0", "other": "0"})},
				GPUNode{Parent: 1, Total: pointer("2")},
				GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "3"}), Demand: amounts(map[string]string{})},
			)
			next := demand(old, 3, "A", "1")
			top := GPUComponentTop(next, 3)
			oldPart, _ := GPUComponent(old, top)
			nextPart, _ := GPUComponent(next, top)
			got, err := CheckGPUTransition(oldPart, nextPart)
			if !tc.isolated {
				var unsupported *UnsupportedDebtTransition
				if !errors.As(err, &unsupported) {
					t.Fatalf("coupled branch got=%v err=%v, want the shared ancestor's uncertified debt", got, err)
				}
				return
			}
			if err != nil || got != Allowed {
				t.Fatalf("isolated branch got=%v err=%v, want its own fitting growth admitted", got, err)
			}
		})
	}
}

// Lowering a guarantee below demand it already holds is decided the same way
// over the whole tree, where another branch is in debt, and over the write's
// own component, where nothing is.
func TestGPUTransitionTighteningIgnoresUnrelatedDebt(t *testing.T) {
	old := gpu(
		GPUNode{Parent: -1},
		GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "1"}), Demand: amounts(map[string]string{"A": "2"})},
		GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "3"}), Demand: amounts(map[string]string{"A": "1"})},
	)
	next := copyGPU(old)
	next.Nodes[2].Earmarks = amounts(map[string]string{"A": "0"})
	if strict, err := CheckGPU(old); err != nil || strict {
		t.Fatalf("old strict=%v err=%v, the fixture must hold debt in the other branch", strict, err)
	}
	if got, err := CheckGPUTransition(old, next); err != nil || got != Allowed {
		t.Fatalf("whole-tree decision got=%v err=%v, want the tightening admitted", got, err)
	}
	top := GPUComponentTop(next, 2)
	oldPart, _ := GPUComponent(old, top)
	nextPart, _ := GPUComponent(next, top)
	if got, err := CheckGPUTransition(oldPart, nextPart); err != nil || got != Allowed {
		t.Fatalf("component decision got=%v err=%v, want the tightening admitted", got, err)
	}
}
