package quota

import (
	"errors"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

type tinyAssignment [2][2]int

func tinyAssignments(p GPUProblem) []tinyAssignment {
	result := []tinyAssignment{}
	for a := 0; a <= 4; a++ {
		for b := 0; b <= 4; b++ {
			for x := 0; x <= 4; x++ {
				for y := 0; y <= 4; y++ {
					atoms := tinyAssignment{{a, b}, {x, y}}
					loads := tinyAssignment{{a + x, b + y}, {x, y}}
					ok := true
					for i, n := range p.Nodes {
						for c, name := range p.Classes {
							q := quantity(fmt.Sprint(atoms[i][c]))
							if q.Cmp(n.Demand[name]) < 0 {
								ok = false
							}
							q = quantity(fmt.Sprint(loads[i][c]))
							if q.Cmp(n.Earmarks[name]) < 0 {
								ok = false
							}
						}
						if i > 0 && n.Total != nil {
							q := quantity(fmt.Sprint(loads[i][0] + loads[i][1]))
							if q.Cmp(*n.Total) < 0 {
								ok = false
							}
						}
					}
					if ok {
						result = append(result, atoms)
					}
				}
			}
		}
	}
	return result
}

func tinyWithin(p GPUProblem, atoms tinyAssignment, upper [2][3]int) bool {
	loads := tinyAssignment{{atoms[0][0] + atoms[1][0], atoms[0][1] + atoms[1][1]}, {atoms[1][0], atoms[1][1]}}
	for i, n := range p.Nodes {
		if n.Total != nil && loads[i][0]+loads[i][1] > upper[i][2] {
			return false
		}
		for c, name := range p.Classes {
			if _, ok := n.Earmarks[name]; ok && loads[i][c] > upper[i][c] {
				return false
			}
		}
	}
	return true
}

func TestLimitedHeadroomIndependentAtoms(t *testing.T) {
	states, queries, pairs, unsupported := 0, 0, 0, 0
	for rootB := -1; rootB <= 1; rootB++ {
		for rootT := 0; rootT <= 2; rootT++ {
			for rootA := -1; rootA <= 1; rootA++ {
				for childT := 0; childT <= 1; childT++ {
					for childA := -1; childA <= 1; childA++ {
						for usageA := 0; usageA <= 1; usageA++ {
							for usageB := 0; usageB <= 1; usageB++ {
								p := GPUProblem{Classes: []string{"A", "B"}, Nodes: []GPUNode{{Parent: -1, Total: pointer(fmt.Sprint(rootT)), Earmarks: map[string]resource.Quantity{}}, {Parent: 0, Total: pointer(fmt.Sprint(childT)), Earmarks: map[string]resource.Quantity{}, Demand: amounts(map[string]string{"A": fmt.Sprint(usageA), "B": fmt.Sprint(usageB)})}}}
								if rootA >= 0 {
									p.Nodes[0].Earmarks["A"] = quantity(fmt.Sprint(rootA))
								}
								if childA >= 0 {
									p.Nodes[1].Earmarks["A"] = quantity(fmt.Sprint(childA))
								}
								if rootB >= 0 {
									p.Nodes[0].Earmarks["B"] = quantity(fmt.Sprint(rootB))
								}
								assignments := tinyAssignments(p)
								if len(assignments) == 0 {
									t.Fatal("oracle range inadequate")
								}
								minima := [2][3]int{{100, 100, 100}, {100, 100, 100}}
								for _, a := range assignments {
									loads := tinyAssignment{{a[0][0] + a[1][0], a[0][1] + a[1][1]}, {a[1][0], a[1][1]}}
									for i := 0; i < 2; i++ {
										minima[i][0] = min(minima[i][0], loads[i][0])
										minima[i][1] = min(minima[i][1], loads[i][1])
										minima[i][2] = min(minima[i][2], loads[i][0]+loads[i][1])
									}
								}
								upper := minima
								for i, n := range p.Nodes {
									if n.Total != nil {
										upper[i][2] = max(upper[i][2], int(n.Total.Value()))
									}
									for c, name := range p.Classes {
										if q, ok := n.Earmarks[name]; ok {
											upper[i][c] = max(upper[i][c], int(q.Value()))
										}
									}
								}
								certified := false
								for _, a := range assignments {
									certified = certified || tinyWithin(p, a, upper)
								}
								states++
								for target := 0; target < 2; target++ {
									for c, class := range p.Classes {
										queries++
										got, err := GPUHeadroom(p, target, class)
										if !certified {
											var e *UnsupportedDebtTransition
											if !errors.As(err, &e) {
												t.Fatalf("expected unsupported: %+v %v", p, err)
											}
											unsupported++
											continue
										}
										if err != nil {
											t.Fatalf("%+v: %v", p, err)
										}
										best := -1
										for _, a := range assignments {
											if tinyWithin(p, a, upper) {
												used := p.Nodes[target].Demand[class]
												best = max(best, a[target][c]-int(used.Value()))
											}
										}
										if got.Unlimited || got.Exact.Cmp(quantity(fmt.Sprint(best))) != 0 {
											t.Fatalf("state=%+v target=%d/%s headroom=%v oracle=%d", p, target, class, got, best)
										}
										for h := 0; h <= best+1; h++ {
											next := copyGPU(p)
											q := next.Nodes[target].Demand[class]
											q.Add(quantity(fmt.Sprint(h)))
											next.Nodes[target].Demand[class] = q
											want := QuotaDenied
											if h <= best {
												want = Allowed
											}
											decision(t, p, next, want)
											pairs++
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
	t.Logf("independent finite atoms: states=%d headroomQueries=%d admissionPairs=%d unsupportedQueries=%d; N=2 C=2 atoms=0..4, not a universal-old oracle", states, queries, pairs, unsupported)
}
