//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package workerclass

import (
	"context"
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/cozystack/cozystack/internal/gpuhost/policytest"
)

func TestEnvtestPoolClassRetention(t *testing.T) {
	cfg := startAPIServer(t, poolCRD())
	nodes := dynamic.NewForConfigOrDie(cfg).Resource(pools).Namespace("default")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stored := map[string]string{}
	for _, name := range []string{"keeps", "drops", "empties", "unmigrated"} {
		spec := "\n  workerClassName: talos"
		if name == "unmigrated" {
			spec = ""
		}
		created, err := nodes.Create(ctx, object(t, pool(name, spec)), metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stored[name] = created.GetResourceVersion()
	}
	policytest.Install(t, kubernetes.NewForConfigOrDie(cfg), templates+"pool-class-retention-policy.yaml", "cozy-system")
	update := func(name, spec string) error {
		obj := object(t, pool(name, spec))
		obj.SetResourceVersion(stored[name])
		updated, err := nodes.Update(ctx, obj, metav1.UpdateOptions{})
		if err == nil {
			stored[name] = updated.GetResourceVersion()
		}
		return err
	}
	policytest.WaitEnforced(t, func(i int) error {
		name := fmt.Sprintf("probe-%d", i)
		created, err := nodes.Create(ctx, object(t, pool(name, "\n  workerClassName: talos")), metav1.CreateOptions{})
		if err != nil {
			return err
		}
		stored[name] = created.GetResourceVersion()
		return update(name, "")
	})

	for _, tc := range []struct {
		name, spec string
		refused    bool
	}{
		{"keeps", "\n  workerClassName: talos\n  minReplicas: 1", false},
		{"drops", "\n  minReplicas: 1", true},
		{"empties", "\n  workerClassName: \"\"", true},
		{"unmigrated", "\n  minReplicas: 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := update(tc.name, tc.spec)
			if tc.refused != policytest.Refused(err) || (!tc.refused && err != nil) {
				t.Fatalf("refused=%v, want %v: %v", policytest.Refused(err), tc.refused, err)
			}
		})
	}
}
