// SPDX-License-Identifier: Apache-2.0
//go:build envtest

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/go-logr/logr"

	"github.com/cozystack/cozystack/internal/gpuhost/policytest"
)

const (
	statusPolicyTemplate = "../../../packages/system/gpu-host-layer/templates/agent-status-admission-policy.yaml"
	podNameExtra         = "authentication.kubernetes.io/pod-name"
	podUIDExtra          = "authentication.kubernetes.io/pod-uid"
)

func TestEnvtest_AgentPatchesOnlyTheLayoutConditionOfItsOwnPod(t *testing.T) {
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
		Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods/status"}, Verbs: []string{"patch"}}},
	}, metav1.CreateOptions{})
	must(err)
	_, err = admin.RbacV1().RoleBindings(policyNS).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-host-agent"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: "gpu-host-agent"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "gpu-host-agent", Namespace: policyNS}},
	}, metav1.CreateOptions{})
	must(err)
	policytest.Install(t, admin, statusPolicyTemplate, policyNS)

	newPod := func(name string) *corev1.Pod {
		t.Helper()
		p, err := admin.CoreV1().Pods(policyNS).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       corev1.PodSpec{NodeName: "node1", Containers: []corev1.Container{{Name: "c", Image: "example.invalid/c"}}},
		}, metav1.CreateOptions{})
		must(err)
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		p, err = admin.CoreV1().Pods(policyNS).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		must(err)
		return p
	}
	agentAs := func(extra map[string][]string) kubernetes.Interface {
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + policyNS + ":gpu-host-agent",
			Groups:   []string{"system:serviceaccounts", "system:authenticated"},
			Extra:    extra,
		}
		return kubernetes.NewForConfigOrDie(c)
	}
	agentOf := func(p *corev1.Pod) kubernetes.Interface {
		return agentAs(map[string][]string{podNameExtra: {p.Name}, podUIDExtra: {string(p.UID)}})
	}
	patch := func(c kubernetes.Interface, pod string, conditions ...corev1.PodCondition) error {
		data, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": conditions}})
		must(err)
		_, err = c.CoreV1().Pods(policyNS).Patch(ctx, pod, types.StrategicMergePatchType, data, metav1.PatchOptions{}, "status")
		return err
	}
	layout := corev1.PodCondition{Type: LayoutAppliedCondition, Status: corev1.ConditionFalse, Reason: "ProfileNotSupported", Message: "m"}

	own := newPod("agent-own")
	agent := agentOf(own)
	policytest.WaitEnforced(t, func(i int) error {
		other := newPod(fmt.Sprintf("probe-%d", i))
		return patch(agent, other.Name, layout)
	})

	if err := patch(agent, own.Name, layout); err != nil {
		t.Errorf("patching the layout condition of its own pod: %v", err)
	}
	if err := patch(agent, own.Name, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse}); !policytest.Refused(err) {
		t.Errorf("changing the Ready condition of its own pod: got %v, want a refusal", err)
	}
	other := newPod("someone-else")
	if err := patch(agent, other.Name, layout); !policytest.Refused(err) {
		t.Errorf("patching another pod: got %v, want a refusal", err)
	}
	stale := agentAs(map[string][]string{podNameExtra: {own.Name}, podUIDExtra: {"another-uid"}})
	if err := patch(stale, own.Name, layout); !policytest.Refused(err) {
		t.Errorf("patching with a token of an earlier pod of the same name: got %v, want a refusal", err)
	}
	if err := patch(agentAs(nil), own.Name, layout); !policytest.Refused(err) {
		t.Errorf("patching without a pod-bound token: got %v, want a refusal", err)
	}
	if err := patch(admin, other.Name, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionFalse}); err != nil {
		t.Errorf("the policy refused someone other than the agent: %v", err)
	}
}

// The agent reports through the rights the chart gives it: list on pods to
// read its pod's condition, patch on pods/status to write it, and create on
// events in the default namespace.
func TestEnvtest_AgentReportsWithTheChartsRights(t *testing.T) {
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
	grant := func(ns, name string, rules ...rbacv1.PolicyRule) {
		t.Helper()
		_, err := admin.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: rules}, metav1.CreateOptions{})
		must(err)
		_, err = admin.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "gpu-host-agent", Namespace: policyNS}},
		}, metav1.CreateOptions{})
		must(err)
	}
	// The rules of templates/agent.yaml, which tests/agent_test.yaml pins.
	grant(policyNS, "gpu-host-agent",
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list", "delete"}},
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"pods/status"}, Verbs: []string{"patch"}})
	grant(metav1.NamespaceDefault, "cozy-gpu-host-agent-events",
		rbacv1.PolicyRule{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"create"}})
	policytest.Install(t, admin, statusPolicyTemplate, policyNS)

	node, err := admin.CoreV1().Nodes().Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}, metav1.CreateOptions{})
	must(err)
	pod, err := admin.CoreV1().Pods(policyNS).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-own"},
		Spec:       corev1.PodSpec{NodeName: "node1", Containers: []corev1.Container{{Name: "c", Image: "example.invalid/c"}}},
	}, metav1.CreateOptions{})
	must(err)
	earlier := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	// The kubelet's own condition sits beside the agent's on every real pod,
	// and the agent's patch must leave it alone.
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodReady, Status: corev1.ConditionTrue,
	}, {
		Type: LayoutAppliedCondition, Status: corev1.ConditionFalse, Reason: "ProfileNotSupported",
		Message: "old", LastTransitionTime: earlier,
	}}
	_, err = admin.CoreV1().Pods(policyNS).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	must(err)

	c := rest.CopyConfig(cfg)
	c.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:" + policyNS + ":gpu-host-agent",
		Groups:   []string{"system:serviceaccounts", "system:authenticated"},
		Extra:    map[string][]string{podNameExtra: {pod.Name}, podUIDExtra: {string(pod.UID)}},
	}
	agentClient := kubernetes.NewForConfigOrDie(c)
	policytest.WaitEnforced(t, func(i int) error {
		probe, err := admin.CoreV1().Pods(policyNS).Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("probe-%d", i)},
			Spec:       corev1.PodSpec{NodeName: "node1", Containers: []corev1.Container{{Name: "c", Image: "example.invalid/c"}}},
		}, metav1.CreateOptions{})
		must(err)
		data, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": []corev1.PodCondition{
			{Type: LayoutAppliedCondition, Status: corev1.ConditionTrue},
		}}})
		must(err)
		_, err = agentClient.CoreV1().Pods(policyNS).Patch(ctx, probe.Name, types.StrategicMergePatchType, data, metav1.PatchOptions{}, "status")
		return err
	})
	a := &Agent{
		Client:    agentClient,
		NodeName:  "node1",
		Namespace: policyNS,
		PodName:   pod.Name,
		Log:       logr.Discard(),
	}
	// Other writers share default: kube-apiserver can put its own events
	// there while it starts, such as ClusterIPNotAllocated for the
	// kubernetes Service.
	_, err = admin.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: "kubernetes."},
		InvolvedObject: corev1.ObjectReference{APIVersion: "v1", Kind: "Service", Namespace: metav1.NamespaceDefault, Name: "kubernetes"},
		Reason:         "ClusterIPNotAllocated",
		Type:           corev1.EventTypeWarning,
	}, metav1.CreateOptions{})
	must(err)
	a.report(ctx, node, &UnsupportedProfileError{PF: "0000:41:00.0", Profile: "NVIDIA_L40S-48C"})

	got, err := admin.CoreV1().Pods(policyNS).Get(ctx, pod.Name, metav1.GetOptions{})
	must(err)
	var cond, ready *corev1.PodCondition
	for i := range got.Status.Conditions {
		switch got.Status.Conditions[i].Type {
		case LayoutAppliedCondition:
			cond = &got.Status.Conditions[i]
		case corev1.PodReady:
			ready = &got.Status.Conditions[i]
		}
	}
	if ready == nil || ready.Status != corev1.ConditionTrue {
		t.Errorf("Ready = %+v, want the kubelet's condition kept by the agent's patch", ready)
	}
	if cond == nil || !strings.Contains(cond.Message, "NVIDIA_L40S-48C") {
		t.Fatalf("condition = %+v, want the new refusal written with the chart's rights", cond)
	}
	if !cond.LastTransitionTime.Equal(&earlier) {
		t.Errorf("lastTransitionTime = %v, want %v read back from the pod", cond.LastTransitionTime, earlier)
	}
	events, err := admin.CoreV1().Events(metav1.NamespaceDefault).List(ctx, metav1.ListOptions{
		FieldSelector: fields.Set{"involvedObject.kind": "Node", "involvedObject.name": node.Name}.String(),
	})
	must(err)
	if len(events.Items) != 1 {
		t.Errorf("events about node1 = %+v, want one", events.Items)
	}
}
