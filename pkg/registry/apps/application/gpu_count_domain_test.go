package application

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/cozystack/cozystack/internal/gpu"
)

// A pool whose replicas times its counts passes what a machine integer holds
// counts as more than any budget, not as a wrapped small figure, whether the
// replicas fit an int64 or not.
func TestGPUWorkerDemandBeyondMachineIntegerProducts(t *testing.T) {
	for _, replicas := range machineIntegerReplicas {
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
			for _, key := range []string{gpu.QuotaKeyTotal, "h100.gpuclass.cozystack.io/devices"} {
				if got[key] != maxGPUCounted {
					t.Fatalf("%s demand=%d want=%d", key, got[key], maxGPUCounted)
				}
			}
		})
	}
}

// What a pool counts is the product of its counts and replicas exactly while
// it is below the point where counting stops.
func TestGPUWorkerDemandIsExactBelowTheCap(t *testing.T) {
	got, err := gpuDemand(kubernetesNodesKind, []byte(`{"gpus":[{"className":"h100","count":1024}],"maxReplicas":1e6}`))
	if err != nil || got[gpu.QuotaKeyTotal] != 1024*1000000 {
		t.Fatalf("demand=%v err=%v, want 1024000000", got, err)
	}
}

var machineIntegerReplicas = []string{"4611686018427387904", "9007199254740992", "9223372036854775808", "100000000000000000000000000000000000000000000000000000000000000000000000000000000", "1e80"}

// Sums of counted figures stop at a point no budget reaches instead of
// wrapping.
func TestAddGPUStopsAtTheSumCap(t *testing.T) {
	if got := addGPU(maxGPUSum-1, 5); got != maxGPUSum {
		t.Fatalf("addGPU = %d, want %d", got, maxGPUSum)
	}
	if got := addGPU(2, 3); got != 5 {
		t.Fatalf("addGPU = %d, want 5", got)
	}
}

// A figure that reached the point where counting stops is not printed as an
// exact number.
func TestGPURefusalDoesNotPrintACappedFigureAsExact(t *testing.T) {
	r := gpuProducerREST(t, kubernetesNodesKind, new(int),
		tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}), gpuClass("a"))
	errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "pool", `{"gpus":[{"className":"a","count":2}],"maxReplicas":1e12}`), nil)
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0].Detail, "requested 1099511627776 or more exceeds the remaining 8") {
		t.Fatalf("errs=%v err=%v, want the request named as the cap or more", errs, err)
	}
	errs, err = r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "pool", `{"gpus":[{"className":"a"}],"maxReplicas":1099511627776}`), nil)
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0].Detail, "requested 1099511627776 or more exceeds the remaining 8") {
		t.Fatalf("errs=%v err=%v, want a request of exactly the cap named as the cap or more", errs, err)
	}
	held := gpuRelease(rootTenantNamespace, "kubernetes-nodes-held", kubernetesNodesKind, `{"gpus":[{"className":"a","count":2}],"maxReplicas":1e12}`)
	r = gpuProducerREST(t, vmInstanceKind, new(int), tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}), held, gpuClass("a"))
	errs, err = r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "vm", `{"gpus":[{"className":"a"}]}`), nil)
	if err != nil || len(errs) != 1 || !strings.Contains(errs[0].Detail, "exceeds the remaining 0 or less") || !strings.Contains(errs[0].Detail, "1099511627776 or more in use") {
		t.Fatalf("errs=%v err=%v, want the held figure named as the cap or more", errs, err)
	}
}

func TestGPUMinReplicasRefusalDoesNotEchoTheNumber(t *testing.T) {
	list := workerReplicaBounds([]byte(`{"minReplicas":99999999999,"maxReplicas":2,"gpus":[{"className":"a"}]}`))
	if len(list) != 1 || strings.Contains(list[0].ErrorBody(), "99999999999") {
		t.Fatalf("errs=%v, want no echo of the literal", list)
	}
}

// A key in the GPU domain that is no budget says what a class key is.
func TestGPUKeyThatNamesNoBudgetSaysWhatAClassKeyIs(t *testing.T) {
	_, err := gpuDeclarationsWritten([]byte(`{"resourceQuotas":{"a.b.gpuclass.cozystack.io/devices":"1"}}`), nil)
	want := "names no GPU budget; the keys are gpuclass.cozystack.io/devices and <class>.gpuclass.cozystack.io/devices, where <class> is a DNS label, as the name of a GPUClass is"
	if err == nil || err.Error() != want {
		t.Fatalf("err=%v, want %q", err, want)
	}
}
