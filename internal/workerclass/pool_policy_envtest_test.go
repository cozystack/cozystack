//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package workerclass

import (
	"context"
	"fmt"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/cozystack/cozystack/internal/gpuhost/policytest"
)

var pools = schema.GroupVersionResource{Group: "apps.cozystack.io", Version: "v1alpha1", Resource: "kubernetesnodeses"}

// poolCRD stands in for the application API, which serves kubernetesnodeses
// with a spec that keeps every key a client sends. The policy sees the pool as
// that API hands it to admission, after installation defaults.
func poolCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetesnodeses.apps.cozystack.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "apps.cozystack.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "kubernetesnodeses", Singular: "kubernetesnodes", Kind: "KubernetesNodes", ListKind: "KubernetesNodesList"},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1alpha1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"spec": {Type: "object", XPreserveUnknownFields: ptr.To(true)},
					},
				}},
			}},
		},
	}
}

func pool(name, spec string) string {
	return "apiVersion: apps.cozystack.io/v1alpha1\nkind: KubernetesNodes\nmetadata:\n  name: " + name + "\n  namespace: default\nspec:\n  cluster: c\n  maxReplicas: 3" + spec + "\n"
}

func TestEnvtestPoolPolicy(t *testing.T) {
	cfg := startAPIServer(t, poolCRD())
	nodes := dynamic.NewForConfigOrDie(cfg).Resource(pools).Namespace("default")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	updates := []struct {
		name, stored, update string
		refused              bool
	}{
		{"classed-resize", "\n  workerClassName: talos", "\n  workerClassName: talos\n  minReplicas: 1", false},
		{"classed-other-class", "\n  workerClassName: talos", "\n  workerClassName: gvisor", false},
		{"classed-adds-talos", "\n  workerClassName: talos", "\n  workerClassName: talos\n  talos: {version: v1.13.12}", true},
		{"classed-to-legacy", "\n  workerClassName: talos", "\n  workerClassName: legacy-0123456789abcdef0123456789abcdef01234567", true},
		{"legacy-resize", "\n  workerClassName: legacy-0123456789abcdef0123456789abcdef01234567", "\n  workerClassName: legacy-0123456789abcdef0123456789abcdef01234567\n  minReplicas: 1", false},
		{"unmigrated-resize", "\n  talos: {version: v1.13.6}\n  proxmox: {templateTags: [a]}", "\n  talos: {version: v1.13.6}\n  proxmox: {templateTags: [a]}\n  minReplicas: 1", false},
		{"unmigrated-changes-talos", "\n  talos: {version: v1.13.6}", "\n  talos: {version: v1.13.12}", true},
		{"unmigrated-drops-talos", "\n  talos: {version: v1.13.6}", "", true},
		{"unmigrated-adds-modules", "\n  talos: {version: v1.13.6}", "\n  talos: {version: v1.13.6}\n  kernelModules: []", true},
		{"unmigrated-changes-tags", "\n  proxmox: {templateTags: [a]}", "\n  proxmox: {templateTags: [b]}", true},
		{"unmigrated-moves", "\n  talos: {version: v1.13.6}\n  osImage: {}\n  proxmox: {templateTags: [a]}", "\n  workerClassName: talos\n  proxmox: {}", false},
		{"unmigrated-moves-keeping-talos", "\n  talos: {version: v1.13.6}\n  osImage: {}", "\n  workerClassName: talos\n  talos: {version: v1.13.6}", true},
		{"unmigrated-moves-to-legacy", "\n  talos: {version: v1.13.6}", "\n  workerClassName: legacy-0123456789abcdef0123456789abcdef01234567", true},
	}
	// The pools an update starts from are written before the policy exists,
	// as the pools that predate it were.
	stored := map[string]string{}
	for _, tc := range updates {
		created, err := nodes.Create(ctx, object(t, pool("u-"+tc.name, tc.stored)), metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		stored[created.GetName()] = created.GetResourceVersion()
	}
	policytest.Install(t, kubernetes.NewForConfigOrDie(cfg), templates+"pool-policy.yaml", "cozy-system")
	policytest.WaitEnforced(t, func(i int) error {
		obj := object(t, pool(fmt.Sprintf("probe-%d", i), "\n  workerClassName: talos\n  talos: {}"))
		_, err := nodes.Create(ctx, obj, metav1.CreateOptions{})
		return err
	})

	creates := []struct {
		name    string
		spec    string
		refused bool
	}{
		{"named-class", "\n  workerClassName: talos", false},
		{"no-class", "", true},
		{"empty-class", "\n  workerClassName: \"\"", true},
		{"legacy-class", "\n  workerClassName: legacy-0123456789abcdef0123456789abcdef01234567", true},
		{"class-and-talos", "\n  workerClassName: talos\n  talos: {version: v1.13.12}", true},
		{"class-and-empty-modules", "\n  workerClassName: talos\n  kernelModules: []", true},
		{"class-and-os-image", "\n  workerClassName: talos\n  osImage: {}", true},
		{"class-and-template-tags", "\n  workerClassName: talos\n  proxmox: {templateTags: [a]}", true},
		{"class-and-proxmox", "\n  workerClassName: talos\n  proxmox: {network: {bridge: vmbr0}}", false},
		{"class-and-null-talos", "\n  workerClassName: talos\n  talos: null", false},
	}
	for _, tc := range creates {
		t.Run("create/"+tc.name, func(t *testing.T) {
			_, err := nodes.Create(ctx, object(t, pool(tc.name, tc.spec)), metav1.CreateOptions{})
			if tc.refused != policytest.Refused(err) || (!tc.refused && err != nil) {
				t.Fatalf("refused=%v, want %v: %v", policytest.Refused(err), tc.refused, err)
			}
		})
	}

	for _, tc := range updates {
		t.Run("update/"+tc.name, func(t *testing.T) {
			updated := object(t, pool("u-"+tc.name, tc.update))
			updated.SetResourceVersion(stored["u-"+tc.name])
			_, err := nodes.Update(ctx, updated, metav1.UpdateOptions{})
			if tc.refused != policytest.Refused(err) || (!tc.refused && err != nil) {
				t.Fatalf("refused=%v, want %v: %v", policytest.Refused(err), tc.refused, err)
			}
		})
	}
}
