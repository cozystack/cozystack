// SPDX-License-Identifier: Apache-2.0
//go:build envtest

package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/cozystack/cozystack/internal/gpuhost/policytest"
)

const (
	policyTemplate = "../../../packages/system/gpu-host-layer/templates/agent-admission-policy.yaml"
	policyNS       = "cozy-gpu-host-layer"
	nodeNameExtra  = "authentication.kubernetes.io/node-name"
)

func TestEnvtest_AgentDeletesOnlyTheVGPUPluginOfItsOwnNode(t *testing.T) {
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
	_, err = admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: policyNS}}, metav1.CreateOptions{})
	must(err)
	_, err = admin.RbacV1().Roles(policyNS).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-host-agent"},
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list", "delete"}}},
	}, metav1.CreateOptions{})
	must(err)
	_, err = admin.RbacV1().RoleBindings(policyNS).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-host-agent"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "gpu-host-agent"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "gpu-host-agent", Namespace: policyNS}},
	}, metav1.CreateOptions{})
	must(err)
	policytest.Install(t, admin, policyTemplate, policyNS)

	podWith := func(name, node string, labels map[string]string) {
		t.Helper()
		_, err := admin.CoreV1().Pods(policyNS).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: "example.invalid/c"}}},
		}, metav1.CreateOptions{})
		must(err)
	}
	pod := func(name, node, component string) {
		t.Helper()
		podWith(name, node, map[string]string{"app.kubernetes.io/name": "kubevirt-gpu-device-plugin", "app.kubernetes.io/component": component})
	}
	agentOn := func(extra map[string][]string) kubernetes.Interface {
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + policyNS + ":gpu-host-agent",
			Groups:   []string{"system:serviceaccounts", "system:authenticated"},
			Extra:    extra,
		}
		return kubernetes.NewForConfigOrDie(c)
	}
	node1 := agentOn(map[string][]string{nodeNameExtra: {"node1"}})
	zero := int64(0)
	del := func(c kubernetes.Interface, name string) error {
		return c.CoreV1().Pods(policyNS).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &zero})
	}

	policytest.WaitEnforced(t, func(i int) error {
		name := fmt.Sprintf("probe-%d", i)
		pod(name, "node2", "vgpu")
		return del(node1, name)
	})

	pod("own-vgpu", "node1", "vgpu")
	pod("other-node-vgpu", "node2", "vgpu")
	pod("own-passthrough", "node1", "passthrough")
	podWith("own-unrelated", "node1", map[string]string{"app.kubernetes.io/name": "something-else"})
	podWith("own-impostor", "node1", map[string]string{"app.kubernetes.io/name": "something-else", "app.kubernetes.io/component": "vgpu"})

	if err := del(node1, "own-vgpu"); err != nil {
		t.Errorf("deleting the vGPU plugin pod of its own node: %v", err)
	}
	for _, name := range []string{"other-node-vgpu", "own-passthrough", "own-unrelated", "own-impostor"} {
		if err := del(node1, name); !policytest.Refused(err) {
			t.Errorf("deleting %s: got %v, want a refusal", name, err)
		}
	}
	pod("own-vgpu-again", "node1", "vgpu")
	if err := del(agentOn(nil), "own-vgpu-again"); !policytest.Refused(err) {
		t.Errorf("deleting without a node-bound token: got %v, want a refusal", err)
	}
	if err := del(admin, "other-node-vgpu"); err != nil {
		t.Errorf("the policy refused someone other than the agent: %v", err)
	}
}
