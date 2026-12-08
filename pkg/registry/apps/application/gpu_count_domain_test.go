package application

import (
	"math/big"
	"testing"

	"github.com/cozystack/cozystack/internal/gpu"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestGPUWorkerDemandBeyondMachineIntegerProducts(t *testing.T) {
	for _, replicas := range []string{"9223372036854775808", "100000000000000000000000000000000000000000000000000000000000000000000000000000000", "1e80"} {
		t.Run(replicas, func(t *testing.T) {
			raw := []byte(`{"gpus":[{"className":"h100","count":1024}],"maxReplicas":` + replicas + `}`)
			got, err := gpuDemand(kubernetesNodesKind, raw)
			if err != nil {
				t.Fatalf("whole nonnegative replica count rejected: %v", err)
			}
			r, ok := new(big.Rat).SetString(replicas)
			if !ok || !r.IsInt() {
				t.Fatal("invalid test replica value")
			}
			want := new(big.Int).Mul(r.Num(), big.NewInt(1024)).String()
			for _, key := range []string{gpu.QuotaKeyTotal, "h100.gpuclass.cozystack.io/devices"} {
				q := got[key]
				if q.Cmp(resource.MustParse(want)) != 0 {
					t.Fatalf("%s demand=%s want=%s", key, q.String(), want)
				}
			}
		})
	}
}
