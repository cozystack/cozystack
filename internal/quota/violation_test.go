package quota

import (
	"math/rand"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Every rule that refuses a transition is explained by one budget, with the
// least limit under which the transition would fit.
func TestExplainGPUDenialNamesOneBudgetForEveryRefusal(t *testing.T) {
	ab := []string{"a", "b"}
	for _, tc := range []struct {
		name      string
		old, next []GPUNode
		node      int
		want      GPUBudgetViolation
	}{
		{
			name: "strict, class",
			next: []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"a": "2"}), Total: pointer("4"), Demand: amounts(map[string]string{"a": "3"})}},
			want: GPUBudgetViolation{Node: 0, Class: "a", Limit: quantity("2"), Load: quantity("3")},
		},
		{
			name: "strict, total",
			next: []GPUNode{{Parent: -1, Total: pointer("2"), Demand: amounts(map[string]string{"a": "3"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("2"), Load: quantity("3")},
		},
		{
			name: "strict, class and total, the class first",
			next: []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"a": "2"}), Total: pointer("2"), Demand: amounts(map[string]string{"a": "3"})}},
			want: GPUBudgetViolation{Node: 0, Class: "a", Limit: quantity("2"), Load: quantity("3")},
		},
		{
			name: "strict, a child's total that cannot use the parent's class guarantee",
			next: []GPUNode{
				{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"b": "2"})},
				{Parent: 0, Total: pointer("2"), Earmarks: amounts(map[string]string{"b": "0"})},
			},
			node: 1,
			want: GPUBudgetViolation{Node: 0, Limit: quantity("3"), Load: quantity("4")},
		},
		{
			name: "debt, a guarantee grown past its total",
			old:  []GPUNode{{Parent: -1, Total: pointer("4"), Earmarks: amounts(map[string]string{"a": "2", "b": "2"})}},
			next: []GPUNode{{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"a": "3", "b": "1"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("3"), Load: quantity("4")},
		},
		{
			name: "debt, growth from a valid state",
			old:  []GPUNode{{Parent: -1, Total: pointer("2"), Demand: amounts(map[string]string{"a": "2"})}},
			next: []GPUNode{{Parent: -1, Total: pointer("2"), Demand: amounts(map[string]string{"a": "3"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("2"), Load: quantity("3")},
		},
		{
			name: "debt, growth past the held load",
			old:  []GPUNode{{Parent: -1, Total: pointer("2")}, {Parent: 0, Demand: amounts(map[string]string{"a": "3"})}},
			next: []GPUNode{{Parent: -1, Total: pointer("2")}, {Parent: 0, Demand: amounts(map[string]string{"a": "4"})}},
			node: 1,
			want: GPUBudgetViolation{Node: 0, Limit: quantity("2"), Load: quantity("4")},
		},
		{
			name: "debt, a grown guarantee beside an ancestor's allowed debt",
			old: []GPUNode{
				{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"a": "2", "b": "2"})},
				{Parent: 0, Total: pointer("1")},
			},
			next: []GPUNode{
				{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"a": "2", "b": "2"})},
				{Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{"a": "2"})},
			},
			node: 1,
			want: GPUBudgetViolation{Node: 1, Limit: quantity("1"), Load: quantity("2")},
		},
		{
			name: "strict, a fractional total",
			next: []GPUNode{{Parent: -1, Total: pointer("1500m"), Demand: amounts(map[string]string{"a": "2"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("1500m"), Load: quantity("2")},
		},
		{
			name: "strict, a need one milli-unit above the limit",
			next: []GPUNode{{Parent: -1, Total: pointer("1999m"), Demand: amounts(map[string]string{"a": "2"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("1999m"), Load: quantity("2")},
		},
		{
			name: "strict, a total past the int64 milli range",
			next: []GPUNode{{Parent: -1, Total: pointer("5e15"), Demand: amounts(map[string]string{"a": "6e15"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("5e15"), Load: quantity("6e15")},
		},
		{
			name: "strict, a total past the int64 range",
			next: []GPUNode{{Parent: -1, Total: pointer("1e19"), Demand: amounts(map[string]string{"a": "2e19"})}},
			want: GPUBudgetViolation{Node: 0, Limit: quantity("1e19"), Load: quantity("2e19")},
		},
		{
			name: "strict, a fractional carve-out below",
			next: []GPUNode{
				{Parent: -1, Total: pointer("2")},
				{Parent: 0, Total: pointer("500m")},
				{Parent: 0, Demand: amounts(map[string]string{"a": "2"})},
			},
			node: 2,
			want: GPUBudgetViolation{Node: 0, Limit: quantity("2"), Load: quantity("2500m")},
		},
		{
			name: "debt, a declaration the bounded network refuses",
			old: []GPUNode{
				{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"b": "2"})},
				{Parent: 0, Total: pointer("2"), Earmarks: amounts(map[string]string{"b": "2"})},
			},
			next: []GPUNode{
				{Parent: -1, Total: pointer("3"), Earmarks: amounts(map[string]string{"b": "2"})},
				{Parent: 0, Total: pointer("2"), Earmarks: amounts(map[string]string{"b": "0"})},
			},
			node: 1,
			want: GPUBudgetViolation{Node: 0, Limit: quantity("3"), Load: quantity("4")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := GPUProblem{Classes: ab, Nodes: tc.next}
			var old *GPUProblem
			if tc.old != nil {
				old = &GPUProblem{Classes: ab, Nodes: tc.old}
				if decision, err := CheckGPUTransition(*old, next); err != nil || decision != QuotaDenied {
					t.Fatalf("transition decision=%v err=%v, want QuotaDenied", decision, err)
				}
			} else if fits, err := CheckGPU(next); err != nil || fits {
				t.Fatalf("CheckGPU fits=%v err=%v, want a refusal", fits, err)
			}
			got, found := ExplainGPUDenial(old, next, tc.node)
			if !found || got.Node != tc.want.Node || got.Class != tc.want.Class || got.Limit.Cmp(tc.want.Limit) != 0 || got.Load.Cmp(tc.want.Load) != 0 {
				t.Fatalf("got %+v found=%v, want %+v", got, found, tc.want)
			}
		})
	}
}

func TestExplainGPUDenialNamesNothingForAnAdmittedWrite(t *testing.T) {
	next := GPUProblem{Classes: []string{"a"}, Nodes: []GPUNode{{Parent: -1, Total: pointer("2"), Demand: amounts(map[string]string{"a": "2"})}}}
	if got, found := ExplainGPUDenial(nil, next, 0); found {
		t.Fatalf("got %+v, want nothing for a write within every budget", got)
	}
}

// The explanation costs one flow per restored budget and one reduction, not a
// search over the magnitude of a budget.
func TestExplainGPUDenialCostDoesNotGrowWithMagnitude(t *testing.T) {
	next := GPUProblem{Classes: []string{"a"}, Nodes: []GPUNode{
		{Parent: -1, Total: pointer("10")},
		{Parent: 0, Earmarks: amounts(map[string]string{"a": "1e100000"})},
	}}
	start := time.Now()
	got, found := ExplainGPUDenial(nil, next, 1)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("explanation took %s", elapsed)
	}
	if !found || got.Node != 0 || got.Class != "" || got.Load.Cmp(quantity("1e100000")) != 0 {
		t.Fatalf("got %+v found=%v, want the root total with load 1e100000", got, found)
	}
}

// On random small trees the load equals the least limit found by searching
// every whole limit, the definition the reduction computes in one step.
func TestExplainGPUDenialLoadIsTheLeastFittingLimit(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	classes := []string{"a", "b"}
	q := func(n int) resource.Quantity { return *resource.NewQuantity(int64(n), resource.DecimalSI) }
	checked := 0
	for round := 0; round < 3000 && checked < 300; round++ {
		nodes := make([]GPUNode, 1+rng.Intn(4))
		for i := range nodes {
			nodes[i] = GPUNode{Parent: -1, Earmarks: map[string]resource.Quantity{}, Demand: map[string]resource.Quantity{}}
			if i > 0 {
				nodes[i].Parent = rng.Intn(i)
			}
			if rng.Intn(2) == 0 {
				total := q(rng.Intn(5))
				nodes[i].Total = &total
			}
			for _, c := range classes {
				if rng.Intn(3) == 0 {
					nodes[i].Earmarks[c] = q(rng.Intn(4))
				}
				if rng.Intn(2) == 0 {
					nodes[i].Demand[c] = q(rng.Intn(4))
				}
			}
		}
		p := GPUProblem{Classes: classes, Nodes: nodes}
		if fits, err := CheckGPU(p); err != nil || fits {
			continue
		}
		node := rng.Intn(len(nodes))
		got, found := ExplainGPUDenial(nil, p, node)
		if !found {
			t.Fatalf("round %d: no explanation for %+v", round, nodes)
		}
		bound := gpuBound(p, nil)
		restored := map[gpuKey]bool{}
		for _, k := range gpuKeysFrom(p, node) {
			if k.node == got.Node && k.class == got.Class {
				break
			}
			restored[k] = true
		}
		target := gpuKey{node: got.Node, class: got.Class}
		least := -1
		for limit := 0; limit <= int(bound.Value()); limit++ {
			f, _ := buildGPUNetwork(p, nil, bound, func(k gpuKey, declared resource.Quantity) resource.Quantity {
				switch {
				case k == target:
					return q(limit)
				case restored[k]:
					return declared
				}
				return bound
			})
			if f.feasible() {
				least = limit
				break
			}
		}
		if got.Load.Cmp(q(least)) != 0 {
			t.Fatalf("round %d: load %s, least fitting limit %d, tree %+v", round, got.Load.String(), least, nodes)
		}
		checked++
	}
	if checked < 100 {
		t.Fatalf("only %d refused trees checked", checked)
	}
}
