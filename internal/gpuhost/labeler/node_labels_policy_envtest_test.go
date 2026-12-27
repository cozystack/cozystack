// SPDX-License-Identifier: Apache-2.0
//go:build envtest

package labeler

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/cozystack/cozystack/internal/gpuhost/policytest"
)

const (
	policyTemplate = "../../../packages/system/gpu-host-layer/templates/labeler-admission-policy.yaml"
	policyNS       = "cozy-gpu-host-layer"
)

func TestEnvtest_LabelerChangesOnlyGPULabelsOfANode(t *testing.T) {
	env := &envtest.Environment{ControlPlaneStartTimeout: 2 * time.Minute}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	defer func() { _ = env.Stop() }()
	ctx := context.Background()
	admin := kubernetes.NewForConfigOrDie(cfg)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	_, err = admin.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-host-labeler"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "patch"}}},
	}, metav1.CreateOptions{})
	must(err)
	_, err = admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-host-labeler"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "gpu-host-labeler"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "gpu-host-labeler", Namespace: policyNS}},
	}, metav1.CreateOptions{})
	must(err)
	policytest.Install(t, admin, policyTemplate, policyNS)

	_, err = admin.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "node1",
		Labels:      map[string]string{"pool": "vgpu", "cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-12C"},
		Annotations: map[string]string{"example.com/note": "a"},
	}}, metav1.CreateOptions{})
	must(err)

	lc := rest.CopyConfig(cfg)
	lc.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + policyNS + ":gpu-host-labeler",
		Groups:   []string{"system:serviceaccounts", "system:authenticated"},
	}
	labeler := kubernetes.NewForConfigOrDie(lc)
	patch := func(c kubernetes.Interface, body map[string]any) error {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.CoreV1().Nodes().Patch(ctx, "node1", types.MergePatchType, data, metav1.PatchOptions{})
		return err
	}
	labels := func(l map[string]any) map[string]any { return map[string]any{"metadata": map[string]any{"labels": l}} }

	policytest.WaitEnforced(t, func(i int) error {
		return patch(labeler, labels(map[string]any{"pool": fmt.Sprintf("probe-%d", i)}))
	})

	// In order: removing the pending label proves something only once it is there.
	for _, c := range []struct {
		name string
		body map[string]any
	}{
		{"set the workload label", labels(map[string]any{"nvidia.com/gpu.workload.config": "vm-vgpu"})},
		{"change a model label", labels(map[string]any{"cozystack.io/gpu-10de-26b9": "NVIDIA_L40S-24C"})},
		{"add the pending label", labels(map[string]any{"cozystack.io/gpu-layout-pending": "true"})},
		{"remove the pending label", labels(map[string]any{"cozystack.io/gpu-layout-pending": nil})},
	} {
		if err := patch(labeler, c.body); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// The reconciler sends its labels with the resourceVersion it planned on.
	current, err := admin.CoreV1().Nodes().Get(ctx, "node1", metav1.GetOptions{})
	must(err)
	pinned := func(rv string) map[string]any {
		return map[string]any{"metadata": map[string]any{
			"labels":          map[string]any{"nvidia.com/gpu.workload.config": "vm-passthrough"},
			"resourceVersion": rv,
		}}
	}
	if err := patch(labeler, pinned(current.ResourceVersion)); err != nil {
		t.Errorf("a label patch pinned to the current resourceVersion: %v", err)
	}
	if err := patch(labeler, pinned(current.ResourceVersion)); !apierrors.IsConflict(err) {
		t.Errorf("a label patch pinned to an old resourceVersion: got %v, want a conflict", err)
	}
	for name, body := range map[string]map[string]any{
		"change a foreign label":         labels(map[string]any{"pool": "other"}),
		"remove a foreign label":         labels(map[string]any{"pool": nil}),
		"add a foreign label":            labels(map[string]any{"node-role.kubernetes.io/control-plane": ""}),
		"label under a lookalike prefix": labels(map[string]any{"cozystack.io/gpux": "x"}),
		"add a finalizer":                {"metadata": map[string]any{"finalizers": []string{"example.com/block"}}},
		"add an owner reference":         {"metadata": map[string]any{"ownerReferences": []map[string]any{{"apiVersion": "v1", "kind": "Namespace", "name": "x", "uid": "00000000-0000-0000-0000-000000000001"}}}},
		"change an annotation":           {"metadata": map[string]any{"annotations": map[string]any{"example.com/note": "b"}}},
		"cordon the node":                {"spec": map[string]any{"unschedulable": true}},
		"add a taint":                    {"spec": map[string]any{"taints": []map[string]any{{"key": "k", "effect": "NoSchedule"}}}},
	} {
		if err := patch(labeler, body); !policytest.Refused(err) {
			t.Errorf("%s: got %v, want a refusal", name, err)
		}
	}
	if err := patch(admin, labels(map[string]any{"pool": "admin"})); err != nil {
		t.Errorf("the policy refused someone other than the labeler: %v", err)
	}
}
