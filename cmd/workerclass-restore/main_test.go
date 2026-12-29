// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRequiresAnExplicitTargetAndChart(t *testing.T) {
	all := map[string]string{"kubeconfig": "/nonexistent/kubeconfig", "context": "c", "namespace": "tenant-a", "release": "pool", "old-chart": "/old"}
	for missing := range all {
		var args []string
		for name, value := range all {
			if name != missing {
				args = append(args, "--"+name+"="+value)
			}
		}
		if err := run(args); err == nil || !strings.Contains(err.Error(), "are required") {
			t.Fatalf("without --%s: %v", missing, err)
		}
	}
	if err := run([]string{"--all", "--namespace=tenant-a"}); err == nil || !strings.Contains(err.Error(), "--all takes no") {
		t.Fatalf("--all with --namespace: %v", err)
	}
}

func TestPrintsTheRollbackStepOnlyAfterAnApply(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "pool", Labels: map[string]string{"apps.cozystack.io/application.kind": "KubernetesNodes"}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(hr).Build()
	restored := func(context.Context, *helmv2.HelmRelease) (string, error) { return "restored", nil }
	failed := func(context.Context, *helmv2.HelmRelease) (string, error) { return "", errors.New("refused") }
	one := &types.NamespacedName{Namespace: "tenant-a", Name: "pool"}
	for _, tc := range []struct {
		name   string
		target *types.NamespacedName
		pool   func(context.Context, *helmv2.HelmRelease) (string, error)
		apply  bool
		fails  bool
		want   bool
	}{
		{"one pool written", one, restored, true, false, true},
		{"every pool written", nil, restored, true, false, true},
		{"one pool proven", one, restored, false, false, false},
		{"every pool proven", nil, restored, false, false, false},
		{"one pool failed", one, failed, true, true, false},
		{"every pool, one failed", nil, failed, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := execute(context.Background(), c, tc.pool, tc.target, rollbackStep(tc.apply, "/home/op/my kube'config", "prod"), &out)
			if (err != nil) != tc.fails {
				t.Fatalf("error %v", err)
			}
			printed := strings.Contains(out.String(), `kubectl delete helmrelease kubernetes-worker-classes kubernetes-worker-classes-crds --namespace cozy-system --kubeconfig '/home/op/my kube'\''config' --context 'prod'`) &&
				strings.Contains(out.String(), "Keep the Package cozystack.kubernetes-worker-classes")
			if printed != tc.want {
				t.Fatalf("printed the step: %v, want %v:\n%s", printed, tc.want, out.String())
			}
		})
	}
}
