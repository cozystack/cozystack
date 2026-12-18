//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/cozystack/cozystack/internal/gpu/model"
)

func TestEnvtestKubeVirtControllerAuthenticatedIdentity(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run service account authentication")
	}
	env := &envtest.Environment{ControlPlaneStartTimeout: time.Minute}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: model.KubeVirtNamespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	account, err := admin.CoreV1().ServiceAccounts(model.KubeVirtNamespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt-controller"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RbacV1().ClusterRoles().Create(ctx, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "identity-review"}, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"selfsubjectreviews"}, Verbs: []string{"create"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "identity-review"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "identity-review"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: account.Name, Namespace: account.Namespace}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	authenticate := func() authenticationv1.UserInfo {
		t.Helper()
		token, err := admin.CoreV1().ServiceAccounts(account.Namespace).CreateToken(ctx, account.Name, &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		client, err := kubernetes.NewForConfig(&rest.Config{
			Host: cfg.Host, BearerToken: token.Status.Token,
			TLSClientConfig: rest.TLSClientConfig{CAData: cfg.CAData, CAFile: cfg.CAFile, ServerName: cfg.ServerName},
		})
		if err != nil {
			t.Fatal(err)
		}
		review, err := client.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		info := review.Status.UserInfo
		if info.Username != "system:serviceaccount:"+account.Namespace+":"+account.Name || info.UID != string(account.UID) {
			t.Fatalf("authenticated identity = %+v, want the actual service account UID %s", info, account.UID)
		}
		for _, group := range []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + account.Namespace} {
			if !slices.Contains(info.Groups, group) {
				t.Fatalf("authenticated identity lacks group %s: %v", group, info.Groups)
			}
		}
		return info
	}
	originalIdentity := authenticate()
	pod := snapshotPod()
	req := controllerRequest(t, pod)
	req.UserInfo = originalIdentity
	h := newHandler(t, snapshotVMI(), account.DeepCopy(), class("h100", passthrough, h100RN))
	response := h.MutateLauncher(ctx, req)
	expectAllowed(t, response)
	if snapshot := annotationOf(t, patched(t, pod, response)); snapshot != admittedUsage {
		t.Fatalf("authenticated controller did not derive snapshot: %s", snapshot)
	}
	originalUID := account.UID
	if err := admin.CoreV1().ServiceAccounts(account.Namespace).Delete(ctx, account.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	account, err = admin.CoreV1().ServiceAccounts(model.KubeVirtNamespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt-controller"}}, metav1.CreateOptions{})
	if err != nil || account.UID == originalUID {
		t.Fatalf("recreated service account did not get a fresh UID: account=%v error=%v", account, err)
	}
	h = newHandler(t, snapshotVMI(), account.DeepCopy(), class("h100", passthrough, h100RN))
	response = h.MutateLauncher(ctx, req)
	expectAllowed(t, response)
	if snapshot := annotationOf(t, patched(t, pod, response)); snapshot != "" {
		t.Fatalf("stale authenticated service account UID retained a snapshot: %s", snapshot)
	}
	req.UserInfo = authenticate()
	response = h.MutateLauncher(ctx, req)
	expectAllowed(t, response)
	if snapshot := annotationOf(t, patched(t, pod, response)); snapshot != admittedUsage {
		t.Fatalf("recreated authenticated controller did not derive snapshot: %s", snapshot)
	}
}
