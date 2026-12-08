package quota

import (
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func copyGPU(p GPUProblem) GPUProblem {
	out := GPUProblem{Classes: append([]string(nil), p.Classes...), Nodes: make([]GPUNode, len(p.Nodes))}
	for i, n := range p.Nodes {
		out.Nodes[i] = GPUNode{Parent: n.Parent, Earmarks: map[string]resource.Quantity{}, Demand: map[string]resource.Quantity{}}
		if n.Total != nil {
			q := n.Total.DeepCopy()
			out.Nodes[i].Total = &q
		}
		for c, q := range n.Earmarks {
			out.Nodes[i].Earmarks[c] = q.DeepCopy()
		}
		for c, q := range n.Demand {
			out.Nodes[i].Demand[c] = q.DeepCopy()
		}
	}
	return out
}

func gpu(nodes ...GPUNode) GPUProblem {
	return GPUProblem{Classes: []string{"A", "B", "other"}, Nodes: nodes}
}
func demand(p GPUProblem, node int, class, value string) GPUProblem {
	p = copyGPU(p)
	p.Nodes[node].Demand[class] = quantity(value)
	return p
}
func total(p GPUProblem, node int, value string) GPUProblem {
	p = copyGPU(p)
	p.Nodes[node].Total = pointer(value)
	return p
}
func earmark(p GPUProblem, node int, class, value string) GPUProblem {
	p = copyGPU(p)
	p.Nodes[node].Earmarks[class] = quantity(value)
	return p
}
func decision(t *testing.T, old, next GPUProblem, want Decision) {
	t.Helper()
	got, err := CheckGPUTransition(old, next)
	if err != nil || got != want {
		t.Fatalf("decision=%v error=%v want=%v", got, err, want)
	}
}

func TestLimitedRepairContract(t *testing.T) {
	t.Run("valid exact envelope", func(t *testing.T) {
		p := gpu(GPUNode{Parent: -1, Total: pointer("4")}, GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "2"}), Demand: amounts(map[string]string{"A": "2"})}, GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"B": "2"}), Demand: amounts(map[string]string{"B": "2"})})
		decision(t, p, p, Allowed)
		decision(t, p, demand(p, 0, "B", "1"), QuotaDenied)
	})
	p := gpu(GPUNode{Parent: -1, Total: pointer("1"), Demand: amounts(map[string]string{"A": "2"})})
	t.Run("no-op in debt", func(t *testing.T) { decision(t, p, p, Allowed) })
	t.Run("shrink and growth", func(t *testing.T) {
		decision(t, p, demand(p, 0, "A", "1"), Allowed)
		decision(t, p, demand(p, 0, "A", "3"), QuotaDenied)
	})
	t.Run("typed partial repair not fresh grant", func(t *testing.T) {
		p := gpu(GPUNode{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "3"})})
		q := earmark(p, 0, "A", "2")
		decision(t, p, q, Allowed)
		decision(t, q, earmark(q, 0, "A", "1"), Allowed)
		empty := gpu(GPUNode{Parent: -1, Total: pointer("1")})
		decision(t, empty, earmark(empty, 0, "A", "2"), QuotaDenied)
	})
	siblings := gpu(GPUNode{Parent: -1, Total: pointer("1")}, GPUNode{Parent: 0, Total: pointer("1")}, GPUNode{Parent: 0, Total: pointer("1")})
	t.Run("covered growth retains sibling", func(t *testing.T) {
		decision(t, siblings, demand(siblings, 1, "A", "1"), Allowed)
		checkHeadroom(t, siblings, 1, "A", "1", false)
		decision(t, siblings, demand(siblings, 1, "A", "2"), QuotaDenied)
	})
	t.Run("envelope growth not covered", func(t *testing.T) { decision(t, siblings, total(siblings, 1, "2"), QuotaDenied) })
	t.Run("unused fungible does not create class debt", func(t *testing.T) {
		p := gpu(GPUNode{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "0", "B": "0"})}, GPUNode{Parent: 0, Total: pointer("2"), Demand: amounts(map[string]string{"B": "1"})})
		decision(t, p, demand(demand(p, 1, "B", "0"), 1, "A", "1"), QuotaDenied)
		decision(t, p, p, Allowed)
		decision(t, p, demand(p, 1, "B", "0"), Allowed)
	})
	t.Run("earmarked sibling cannot be converted", func(t *testing.T) {
		p := copyGPU(siblings)
		p.Nodes[0].Earmarks["A"] = quantity("1")
		p.Nodes[1].Earmarks["A"] = quantity("1")
		q := demand(demand(p, 1, "A", "1"), 2, "B", "1")
		decision(t, p, q, Allowed)
		decision(t, q, demand(demand(q, 2, "B", "0"), 2, "A", "1"), QuotaDenied)
		checkHeadroom(t, p, 1, "A", "1", false)
		checkHeadroom(t, p, 1, "B", "0", false)
		checkHeadroom(t, p, 2, "A", "0", false)
		checkHeadroom(t, p, 2, "B", "1", false)
	})
}

func TestTransitionProvenanceAndRepairAncestors(t *testing.T) {
	p := gpu(GPUNode{Parent: -1, Total: pointer("1")}, GPUNode{Parent: 0, Earmarks: amounts(map[string]string{"A": "1"})}, GPUNode{Parent: 1, Total: pointer("1")}, GPUNode{Parent: 2, Total: pointer("1")})
	decision(t, p, demand(p, 3, "A", "1"), Allowed)
	decision(t, p, demand(p, 3, "B", "1"), QuotaDenied)
	p.Nodes = append(p.Nodes, GPUNode{Parent: 0, Total: pointer("1")})
	decision(t, p, demand(p, 3, "A", "1"), Allowed)
	decision(t, p, demand(p, 3, "B", "1"), QuotaDenied)
	checkHeadroom(t, p, 3, "A", "1", false)
	checkHeadroom(t, p, 3, "B", "0", false)
	repair := gpu(GPUNode{Parent: -1, Total: pointer("3")}, GPUNode{Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "3"})})
	decision(t, repair, total(repair, 1, "2"), Allowed)
	decision(t, repair, total(repair, 1, "4"), QuotaDenied)
	repair.Nodes[0].Total = pointer("4")
	decision(t, repair, total(repair, 1, "4"), Allowed)
}

func checkHeadroom(t *testing.T, p GPUProblem, node int, class, value string, unlimited bool) {
	t.Helper()
	before := copyGPU(p)
	got, err := GPUHeadroom(p, node, class)
	if err != nil {
		t.Fatal(err)
	}
	if got.Unlimited != unlimited || !unlimited && got.Exact.Cmp(quantity(value)) != 0 {
		t.Fatalf("headroom=%+v want=%s unlimited=%v", got, value, unlimited)
	}
	if !reflect.DeepEqual(before, copyGPU(p)) {
		t.Fatal("mutated input")
	}
	if !unlimited {
		q := p.Nodes[node].Demand[class].DeepCopy()
		q.Add(got.Exact)
		next := copyGPU(p)
		next.Nodes[node].Demand[class] = q
		decision(t, p, next, Allowed)
		q.Add(quantity("0.001"))
		next.Nodes[node].Demand[class] = q
		decision(t, p, next, QuotaDenied)
	}
}

func TestExactHeadroom(t *testing.T) {
	for _, v := range []string{"0", "1500m", "1000000000000000000000000000000000000000000000000000000000000"} {
		p := gpu(GPUNode{Parent: -1, Total: pointer(v)})
		checkHeadroom(t, p, 0, "A", v, false)
	}
	p := gpu(GPUNode{Parent: -1, Total: pointer("1500m")}, GPUNode{Parent: 0, Total: pointer("1250m")}, GPUNode{Parent: 0, Total: pointer("750m")})
	checkHeadroom(t, p, 1, "A", "1250m", false)
	p = gpu(GPUNode{Parent: -1})
	checkHeadroom(t, p, 0, "A", "", true)
	p.Nodes[0].Earmarks = amounts(map[string]string{"A": "0"})
	checkHeadroom(t, p, 0, "A", "0", false)
	checkHeadroom(t, p, 0, "B", "", true)
	h := Headroom{Exact: quantity("1500m")}
	if h.RemainingBudget() == nil || *h.RemainingBudget() != 1 {
		t.Fatal("fractional whole-unit display")
	}
	h.Exact = quantity("1e60")
	if *h.RemainingBudget() != int64(9223372036854775807) {
		t.Fatal("display saturation")
	}
	if (Headroom{Unlimited: true}).RemainingBudget() != nil {
		t.Fatal("unlimited display")
	}
	// A particular feasible split must not hide reassignable slack.
	p = gpu(GPUNode{Parent: -1, Total: pointer("3")}, GPUNode{Parent: 0, Total: pointer("2")})
	checkHeadroom(t, p, 1, "B", "2", false)
	p = gpu(GPUNode{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "3"})})
	checkHeadroom(t, p, 0, "A", "3", false)
	checkHeadroom(t, p, 0, "B", "0", false)
}

func TestTypedTransitionOutcomes(t *testing.T) {
	emptyClasses := GPUProblem{Nodes: []GPUNode{{Parent: -1}}}
	_, emptyErr := CheckGPUTransition(emptyClasses, emptyClasses)
	var emptyInvalid *InvalidIncoming
	if !errors.As(emptyErr, &emptyInvalid) {
		t.Fatalf("empty universe: %v", emptyErr)
	}
	valid := gpu(GPUNode{Parent: -1, Total: pointer("1")})
	broken := demand(valid, 0, "A", "-1")
	decision(t, broken, valid, Allowed)
	p := gpu(GPUNode{Parent: -1, Total: pointer("1"), Demand: amounts(map[string]string{"A": "2"})}, GPUNode{Parent: 0, Total: pointer("2")})
	next := copyGPU(p)
	next.Nodes[1].Total = nil
	decision(t, p, next, Allowed)
	var unsupported *UnsupportedDebtTransition
	next = copyGPU(p)
	next.Nodes[1].Demand["A"] = quantity("-1")
	_, err := CheckGPUTransition(p, next)
	var invalid *InvalidIncoming
	if !errors.As(err, &invalid) {
		t.Fatalf("invalid error=%v", err)
	}
	// Joint class minima are not necessarily a realizable envelope.
	joint := gpu(GPUNode{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "0", "B": "0", "other": "0"})}, GPUNode{Parent: 0, Total: pointer("2")})
	_, err = GPUHeadroom(joint, 1, "A")
	if !errors.As(err, &unsupported) {
		t.Fatalf("coupled certificate=%v", err)
	}
	decision(t, joint, joint, Allowed)
	joint = GPUProblem{Classes: []string{"A", "B"}, Nodes: []GPUNode{{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "1", "B": "0"})}, {Parent: 0, Total: pointer("2")}}}
	_, err = CheckGPUTransition(joint, demand(joint, 1, "A", "1"))
	if !errors.As(err, &unsupported) {
		t.Fatalf("declared coupled growth limitation=%v", err)
	}
	_, err = GPUHeadroom(joint, 1, "A")
	if !errors.As(err, &unsupported) {
		t.Fatalf("declared coupled options limitation=%v", err)
	}
	p = gpu(GPUNode{Parent: -1, Total: pointer("0")}, GPUNode{Parent: 0, Total: pointer("1"), Demand: amounts(map[string]string{"A": "1"})})
	next = demand(demand(p, 1, "A", "0"), 1, "B", "1")
	_, err = CheckGPUTransition(p, next)
	if !errors.As(err, &unsupported) {
		t.Fatalf("mixed redistribution=%v", err)
	}
}
