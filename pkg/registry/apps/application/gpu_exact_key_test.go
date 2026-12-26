package application

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Helm reads the exact key gpus. A key that only case-folds to it, as "GPUs"
// or "gpuſ" (U+017F) does under encoding/json's struct matching, is not the
// list the chart renders and must not change what the GPU check decides.
var gpuDecoyKeys = []string{"GPUs", "gpuſ"}

func TestGPUDecoyKeyDoesNotHideAnInvalidPoolUpdate(t *testing.T) {
	for _, decoy := range gpuDecoyKeys {
		t.Run(decoy, func(t *testing.T) {
			r := gpuProducerREST(t, kubernetesNodesKind, new(int),
				tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{classAKey: "1"}), gpuClass("a"))
			old := `{"gpus":[{"className":"a"}],"` + decoy + `":[],"maxReplicas":1}`
			next := `{"gpus":[{"className":"a"}],"` + decoy + `":[],"maxReplicas":-1,"minReplicas":50}`
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "pool", next), []byte(old))
			if err != nil || len(errs) == 0 {
				t.Fatalf("errs=%v err=%v, want the update refused as invalid", errs, err)
			}
			if got := errs[0].Field; got != "spec.maxReplicas" {
				t.Fatalf("refused at %q, want spec.maxReplicas", got)
			}
		})
	}
}

func TestGPUDecoyKeyDoesNotMakeAnUnreadablePoolCountNothing(t *testing.T) {
	stored := map[string]string{
		"mixed entries":      `{"gpus":[{"className":"a"},{"name":"n"}],"DECOY":[]}`,
		"unreadable maximum": `{"gpus":[{"className":"a"}],"DECOY":[],"maxReplicas":"x"}`,
	}
	// A gpus value that is no list is unreadable.
	t.Run("gpus is no list", func(t *testing.T) {
		r := gpuProducerREST(t, vmInstanceKind, new(int),
			tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}),
			gpuRelease(rootTenantNamespace, "kubernetes-nodes-pool", kubernetesNodesKind, `{"gpus":"x"}`), gpuClass("b"))
		_, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "vm", `{"gpus":[{"className":"b","count":1}]}`), nil)
		if !apierrors.IsInternalError(err) {
			t.Fatalf("err=%v, want a 500 for the unreadable release in the pool", err)
		}
	})
	for _, decoy := range gpuDecoyKeys {
		for name, values := range stored {
			t.Run(decoy+"/"+name, func(t *testing.T) {
				raw := strings.ReplaceAll(values, "DECOY", decoy)
				r := gpuProducerREST(t, vmInstanceKind, new(int),
					tenantHelmRelease(t, "root", rootTenantNamespace, map[string]string{totalGPU: "8"}),
					gpuRelease(rootTenantNamespace, "kubernetes-nodes-pool", kubernetesNodesKind, raw), gpuClass("b"))
				_, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "vm", `{"gpus":[{"className":"b","count":1}]}`), nil)
				if !apierrors.IsInternalError(err) {
					t.Fatalf("err=%v, want a 500 for the unreadable release in the pool", err)
				}
			})
		}
	}
}
