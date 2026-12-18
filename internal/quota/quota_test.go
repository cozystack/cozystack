package quota

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func quantity(value string) resource.Quantity { return resource.MustParse(value) }
func pointer(value string) *resource.Quantity { q := quantity(value); return &q }

func amounts(values map[string]string) map[string]resource.Quantity {
	out := make(map[string]resource.Quantity, len(values))
	for key, value := range values {
		out[key] = quantity(value)
	}
	return out
}

func TestGPUConstraints(t *testing.T) {
	cases := []struct {
		name  string
		nodes []GPUNode
		want  bool
	}{
		{"class allocation charges total", []GPUNode{{Parent: -1, Total: pointer("4")}, {Parent: 0, Earmarks: amounts(map[string]string{"A": "5"})}}, false},
		{"empty total allocation charges total", []GPUNode{{Parent: -1, Total: pointer("4")}, {Parent: 0, Total: pointer("5")}}, false},
		{"empty total siblings compete", []GPUNode{{Parent: -1, Total: pointer("1")}, {Parent: 0, Total: pointer("1")}, {Parent: 0, Total: pointer("1")}}, false},
		{"nested envelope is not charged twice", []GPUNode{{Parent: -1, Total: pointer("6")}, {Parent: 0, Total: pointer("4")}, {Parent: 1, Earmarks: amounts(map[string]string{"A": "3"}), Demand: amounts(map[string]string{"A": "3"})}, {Parent: 0, Earmarks: amounts(map[string]string{"B": "2"}), Demand: amounts(map[string]string{"B": "2"})}}, true},
		{"nested total retains outer total", []GPUNode{{Parent: -1, Total: pointer("6")}, {Parent: 0, Earmarks: amounts(map[string]string{"A": "4"})}, {Parent: 1, Total: pointer("5")}, {Parent: 0, Earmarks: amounts(map[string]string{"B": "2"})}}, false},
		{"class sums charge total", []GPUNode{{Parent: -1, Total: pointer("4")}, {Parent: 0, Earmarks: amounts(map[string]string{"A": "3", "B": "2"})}}, false},
		{"total and class overlap", []GPUNode{{Parent: -1, Total: pointer("4")}, {Parent: 0, Total: pointer("3"), Earmarks: amounts(map[string]string{"A": "2"})}}, true},
		{"inherited class under total", []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"A": "4"})}, {Parent: 0, Total: pointer("5"), Demand: amounts(map[string]string{"A": "5"})}}, false},
		{"fungible total under class", []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"A": "4"})}, {Parent: 0, Total: pointer("5"), Demand: amounts(map[string]string{"A": "4", "B": "1"})}}, true},
		{"sibling cannot consume earmark", []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"A": "1"})}, {Parent: 0, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "1"})}, {Parent: 0, Earmarks: amounts(map[string]string{"A": "1"})}}, false},
		{"nested total retains class", []GPUNode{{Parent: -1, Total: pointer("1")}, {Parent: 0, Earmarks: amounts(map[string]string{"A": "1"})}, {Parent: 1, Total: pointer("1"), Demand: amounts(map[string]string{"B": "1"})}}, false},
		{"nested total covers class once", []GPUNode{{Parent: -1, Total: pointer("1")}, {Parent: 0, Earmarks: amounts(map[string]string{"A": "1"})}, {Parent: 1, Total: pointer("1"), Demand: amounts(map[string]string{"A": "1"})}}, true},
		{"inconsistent root", []GPUNode{{Parent: -1, Total: pointer("1"), Earmarks: amounts(map[string]string{"A": "1", "B": "1"})}}, false},
		{"zero differs from absent", []GPUNode{{Parent: -1, Earmarks: amounts(map[string]string{"A": "0"})}, {Parent: 0, Demand: amounts(map[string]string{"A": "1"})}}, false},
		{"absent is unbounded", []GPUNode{{Parent: -1}, {Parent: 0, Demand: amounts(map[string]string{"A": "1"})}}, true},
		{"fractional exact fit", []GPUNode{{Parent: -1, Total: pointer("1500m")}, {Parent: 0, Demand: amounts(map[string]string{"A": "1", "B": "500m"})}}, true},
		{"fractional excess", []GPUNode{{Parent: -1, Total: pointer("1500m")}, {Parent: 0, Demand: amounts(map[string]string{"A": "1", "B": "501m"})}}, false},
		{"beyond int64 fit", []GPUNode{{Parent: -1, Total: pointer("18446744073709551616")}, {Parent: 0, Demand: amounts(map[string]string{"A": "9223372036854775808", "B": "9223372036854775808"})}}, true},
		{"beyond int64 excess", []GPUNode{{Parent: -1, Total: pointer("18446744073709551615")}, {Parent: 0, Demand: amounts(map[string]string{"A": "9223372036854775808", "B": "9223372036854775808"})}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CheckGPU(GPUProblem{Classes: []string{"A", "B"}, Nodes: tc.nodes})
			if err != nil || got != tc.want {
				t.Fatalf("got=%v err=%v want=%v", got, err, tc.want)
			}
		})
	}
}
