package quota

import (
	"fmt"
	"testing"
)

func TestIntrinsicRepairMatrix(t *testing.T) {
	checked := 0
	for oldT := 0; oldT <= 2; oldT++ {
		for oldA := 0; oldA <= 3; oldA++ {
			for oldB := 0; oldB <= 3; oldB++ {
				old := gpu(GPUNode{Parent: -1, Total: pointer(fmt.Sprint(oldT)), Earmarks: amounts(map[string]string{"A": fmt.Sprint(oldA), "B": fmt.Sprint(oldB)})})
				for newT := 0; newT <= 2; newT++ {
					for newA := 0; newA <= 3; newA++ {
						for newB := 0; newB <= 3; newB++ {
							next := gpu(GPUNode{Parent: -1, Total: pointer(fmt.Sprint(newT)), Earmarks: amounts(map[string]string{"A": fmt.Sprint(newA), "B": fmt.Sprint(newB)})})
							want := QuotaDenied
							if newA+newB <= newT || newA <= oldA && newB <= oldB {
								want = Allowed
							}
							decision(t, old, next, want)
							checked++
						}
					}
				}
			}
		}
	}
	t.Logf("independent intrinsic formula: %d old/new pairs; T=0..2, A/B=0..3, no workloads", checked)
}
