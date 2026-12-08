package quota

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

func TestInvalidInputs(t *testing.T) {
	cases := []GPUProblem{
		{},
		{Classes: []string{"A", "A"}, Nodes: []GPUNode{{Parent: -1}}},
		{Classes: []string{""}, Nodes: []GPUNode{{Parent: -1}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: 2}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: -1}, {Parent: 1}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: -1}, {Parent: -1}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: 1}, {Parent: 0}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: -1, Total: pointer("-1m")}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"A": "-1m"})}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: -1, Demand: amounts(map[string]string{"A": "-1m"})}}},
		{Classes: []string{"A"}, Nodes: []GPUNode{{Parent: -1, Demand: amounts(map[string]string{"B": "0"})}}},
	}
	for i, input := range cases {
		if _, err := CheckGPU(input); err == nil {
			t.Fatalf("case %d accepted invalid input", i)
		}
	}
}

func TestQuantityInputsRemainUnchanged(t *testing.T) {
	problem := GPUProblem{Classes: []string{"A", "B"}, Nodes: []GPUNode{
		{Parent: -1, Total: pointer("1000000000000000000000000000000000000000000000000000000000000")},
		{Parent: 0, Total: pointer("1500m"), Earmarks: amounts(map[string]string{"A": "500m"}), Demand: amounts(map[string]string{"A": "500m", "B": "1"})},
	}}
	before, _ := json.Marshal(problem)
	for range 3 {
		if ok, err := CheckGPU(problem); !ok || err != nil {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	}
	after, _ := json.Marshal(problem)
	if string(before) != string(after) {
		t.Fatal("input quantities were mutated through shared decimal storage")
	}
}

func TestClosedUniverseAndResidualClass(t *testing.T) {
	nodes := []GPUNode{{Parent: -1, Total: pointer("1")}, {Parent: 0, Total: pointer("1")}}
	if ok, err := CheckGPU(GPUProblem{Nodes: nodes}); ok || err != nil {
		t.Fatalf("empty closed universe ok=%v err=%v", ok, err)
	}
	if ok, err := CheckGPU(GPUProblem{Classes: []string{"residual"}, Nodes: nodes}); !ok || err != nil {
		t.Fatalf("open-universe representative ok=%v err=%v", ok, err)
	}
}

func TestParentOrderDoesNotMatter(t *testing.T) {
	problem := GPUProblem{Classes: []string{"A", "B"}, Nodes: []GPUNode{
		{Parent: 2, Demand: amounts(map[string]string{"A": "1"})},
		{Parent: -1, Total: pointer("1")},
		{Parent: 1, Earmarks: amounts(map[string]string{"A": "1"})},
	}}
	if ok, err := CheckGPU(problem); !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestScaleIndependentOfBudgetUnits(t *testing.T) {
	for _, size := range []struct{ nodes, classes int }{{32, 3}, {128, 32}, {64, 128}, {2048, 3}} {
		for _, magnitude := range []string{"1", "1000000000000000000", "1000000000000000000000000000000000000000000000000000000000000"} {
			name := fmt.Sprintf("nodes=%d/classes=%d/digits=%d", size.nodes, size.classes, len(magnitude))
			t.Run(name, func(t *testing.T) {
				problem := GPUProblem{Classes: make([]string, size.classes), Nodes: make([]GPUNode, size.nodes)}
				for c := range problem.Classes {
					problem.Classes[c] = fmt.Sprintf("C%d", c)
				}
				for i := range problem.Nodes {
					problem.Nodes[i] = GPUNode{Parent: i - 1}
				}
				problem.Nodes[0].Total = pointer(magnitude)
				problem.Nodes[len(problem.Nodes)-1].Demand = amounts(map[string]string{"C0": magnitude})
				start := time.Now()
				if ok, err := CheckGPU(problem); !ok || err != nil {
					t.Fatalf("exact fit ok=%v err=%v", ok, err)
				}
				elapsed := time.Since(start)
				excess := quantity(magnitude)
				excess.Add(quantity("1m"))
				problem.Nodes[len(problem.Nodes)-1].Demand["C0"] = excess
				if ok, err := CheckGPU(problem); ok || err != nil {
					t.Fatalf("excess ok=%v err=%v", ok, err)
				}
				t.Logf("exact fit duration=%s; graph vertices=%d", elapsed, 4+size.nodes*(size.classes+1))
			})
		}
	}
}

func TestManyClassSiblingReservations(t *testing.T) {
	const classes = 128
	problem := GPUProblem{Classes: make([]string, classes), Nodes: make([]GPUNode, classes+1)}
	problem.Nodes[0] = GPUNode{Parent: -1, Total: pointer("128")}
	for c := range problem.Classes {
		class := fmt.Sprintf("C%d", c)
		problem.Classes[c] = class
		problem.Nodes[c+1] = GPUNode{Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{class: "1"}), Demand: amounts(map[string]string{class: "1"})}
	}
	if ok, err := CheckGPU(problem); !ok || err != nil {
		t.Fatalf("exact fit ok=%v err=%v", ok, err)
	}
	problem.Nodes[0].Total = pointer("127")
	if ok, err := CheckGPU(problem); ok || err != nil {
		t.Fatalf("excess ok=%v err=%v", ok, err)
	}
}

func TestBlockingFlowCanReroute(t *testing.T) {
	f := newCirculation(6)
	unit := quantity("1m")
	for _, arc := range [][2]int{{0, 1}, {0, 2}, {1, 3}, {1, 4}, {2, 3}, {3, 5}, {4, 5}} {
		f.connect(arc[0], arc[1], unit)
	}
	got := f.maximum(0, 5, quantity("2m"))
	if got.Cmp(quantity("2m")) != 0 {
		t.Fatalf("flow=%s", got.String())
	}
}

func TestLowerBoundsRequireCirculation(t *testing.T) {
	for _, closeCycle := range []bool{false, true} {
		f := newCirculation(2)
		unit := quantity("1m")
		f.add(0, 1, unit, unit)
		if closeCycle {
			f.add(1, 0, resource.Quantity{}, unit)
		}
		if f.feasible() != closeCycle {
			t.Fatalf("closeCycle=%v", closeCycle)
		}
	}
}
