// SPDX-License-Identifier: Apache-2.0
//go:build envtest

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

const (
	policyTemplate = "../../../packages/system/gpu-host-layer/templates/agent-admission-policy.yaml"
	policyNS       = "cozy-gpu-host-layer"
	nodeNameExtra  = "authentication.kubernetes.io/node-name"
)

var templateComment = regexp.MustCompile(`(?s)\{\{-? */\*.*?\*/ *-?\}\}`)

// loadRestartPolicy renders the chart's policy template for policyNS. It uses
// no Helm function besides the release namespace, so a substitution is enough.
func loadRestartPolicy(t *testing.T) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	raw, err := os.ReadFile(policyTemplate)
	if err != nil {
		t.Fatal(err)
	}
	text := templateComment.ReplaceAllString(string(raw), "")
	text = strings.ReplaceAll(text, "{{ .Release.Namespace }}", policyNS)
	if strings.Contains(text, "{{") {
		t.Fatalf("the policy template uses Helm beyond the release namespace:\n%s", text)
	}
	policy := &admissionv1.ValidatingAdmissionPolicy{}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
	decoder := utilyaml.NewDocumentDecoder(io.NopCloser(bytes.NewReader([]byte(text))))
	for _, into := range []any{policy, binding} {
		buf := make([]byte, len(text))
		n, err := decoder.Read(buf)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(buf[:n], into); err != nil {
			t.Fatal(err)
		}
	}
	return policy, binding
}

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
	policy, binding := loadRestartPolicy(t)
	_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{})
	must(err)
	_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{})
	must(err)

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

	// The policy is enforced once the apiserver has loaded it; until then a
	// refused delete still succeeds, so wait on a pod the policy must refuse.
	deadline := time.Now().Add(time.Minute)
	for i := 0; ; i++ {
		name := fmt.Sprintf("probe-%d", i)
		pod(name, "node2", "vgpu")
		err := del(node1, name)
		if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
			break
		}
		must(err)
		if time.Now().After(deadline) {
			t.Fatal("the restart policy was never enforced")
		}
		time.Sleep(time.Second)
	}

	pod("own-vgpu", "node1", "vgpu")
	pod("other-node-vgpu", "node2", "vgpu")
	pod("own-passthrough", "node1", "passthrough")
	podWith("own-unrelated", "node1", map[string]string{"app.kubernetes.io/name": "something-else"})
	podWith("own-impostor", "node1", map[string]string{"app.kubernetes.io/name": "something-else", "app.kubernetes.io/component": "vgpu"})

	if err := del(node1, "own-vgpu"); err != nil {
		t.Errorf("deleting the vGPU plugin pod of its own node: %v", err)
	}
	for _, name := range []string{"other-node-vgpu", "own-passthrough", "own-unrelated", "own-impostor"} {
		if err := del(node1, name); !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
			t.Errorf("deleting %s: got %v, want a refusal", name, err)
		}
	}
	pod("own-vgpu-again", "node1", "vgpu")
	if err := del(agentOn(nil), "own-vgpu-again"); !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
		t.Errorf("deleting without a node-bound token: got %v, want a refusal", err)
	}
	if err := del(admin, "other-node-vgpu"); err != nil {
		t.Errorf("the policy refused someone other than the agent: %v", err)
	}
}
