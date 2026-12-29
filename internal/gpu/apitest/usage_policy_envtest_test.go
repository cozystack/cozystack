//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package apitest

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/cozystack/cozystack/internal/gpu"
)

func TestEnvtestUsageSnapshotImmutableWithoutWebhook(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API server validation")
	}
	vmiCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "virtualmachineinstances.kubevirt.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "kubevirt.io", Scope: apiextensionsv1.NamespaceScoped,
			Names:    apiextensionsv1.CustomResourceDefinitionNames{Kind: "VirtualMachineInstance", Plural: "virtualmachineinstances", Singular: "virtualmachineinstance"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{Name: "v1", Served: true, Storage: true, Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{Type: "object"}}}},
		},
	}
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{vmiCRD}}, ControlPlaneStartTimeout: time.Minute}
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
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = clientset.CoreV1().ServiceAccounts("default").Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, "helm", "template", "cozystack-controller", "../../../packages/system/cozystack-controller", "--namespace", "cozy-system", "--set", "cozystackController.gpu.enabled=true")
	manifests, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
	installed := false
	for {
		var object unstructured.Unstructured
		if err := decoder.Decode(&object); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		var plural string
		switch object.GetKind() {
		case "ValidatingAdmissionPolicy":
			plural = "validatingadmissionpolicies"
			installed = true
		case "ValidatingAdmissionPolicyBinding":
			plural = "validatingadmissionpolicybindings"
		default:
			continue
		}
		if _, err := dyn.Resource(schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: plural}).Create(ctx, &object, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, snapshot := range []struct{ key, message string }{
		{key: gpu.AnnotationGPUUsage, message: "GPU usage snapshot is immutable"},
		{key: gpu.AnnotationGPUTolerations, message: "GPU tolerations snapshot is immutable"},
	} {
		for _, gvr := range []schema.GroupVersionResource{{Version: "v1", Resource: "pods"}, {Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}} {
			t.Run(snapshot.key+"/"+gvr.Resource, func(t *testing.T) {
				objects := dyn.Resource(gvr).Namespace("default")
				kind := "Pod"
				if gvr.Group != "" {
					kind = "VirtualMachineInstance"
				}
				for _, scenario := range []string{"change", "remove", "add", "add empty", "unchanged"} {
					t.Run(scenario, func(t *testing.T) {
						object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvr.GroupVersion().String(), "kind": kind}}
						object.SetGenerateName("snapshot-")
						if kind == "Pod" {
							object.Object["spec"] = map[string]any{"containers": []any{map[string]any{"name": "compute", "image": "example.invalid/launcher"}}}
						}
						if scenario != "add" && scenario != "add empty" {
							object.SetAnnotations(map[string]string{snapshot.key: "original"})
						}
						stored, err := objects.Create(ctx, object, metav1.CreateOptions{})
						if err != nil {
							t.Fatal(err)
						}
						annotations := stored.GetAnnotations()
						if annotations == nil {
							annotations = map[string]string{}
						}
						switch scenario {
						case "change", "add":
							annotations[snapshot.key] = "changed"
						case "remove":
							delete(annotations, snapshot.key)
						case "add empty":
							annotations[snapshot.key] = ""
						case "unchanged":
							annotations["example.com/other"] = "allowed"
						}
						stored.SetAnnotations(annotations)
						if installed && scenario == "change" {
							if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
								_, err := objects.Update(ctx, stored, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
								return apierrors.IsInvalid(err) && strings.Contains(err.Error(), snapshot.message), nil
							}); err != nil {
								t.Fatalf("snapshot policy did not become active: %v", err)
							}
						}
						_, err = objects.Update(ctx, stored, metav1.UpdateOptions{})
						if scenario == "unchanged" {
							if err != nil {
								t.Fatalf("ordinary update refused: %v", err)
							}
						} else if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), snapshot.message) {
							t.Fatalf("snapshot %s update = %v, want policy refusal without a webhook", scenario, err)
						}
					})
				}
			})
		}
	}
	t.Run("create selection", func(t *testing.T) {
		selectionDecoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifests), 4096)
		registered := 0
		for {
			var object unstructured.Unstructured
			if err := selectionDecoder.Decode(&object); err == io.EOF {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if object.GetKind() != "MutatingWebhookConfiguration" {
				continue
			}
			if _, err := dyn.Resource(schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "mutatingwebhookconfigurations"}).Create(ctx, &object, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			registered++
		}
		if registered == 0 {
			t.Fatal("no create webhook configuration rendered")
		}
		_, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-selection"}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = clientset.CoreV1().ServiceAccounts("tenant-selection").Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, gvr := range []schema.GroupVersionResource{{Version: "v1", Resource: "pods"}, {Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}} {
			for _, scenario := range []string{"label", "annotation", "tolerations", "both", "neither"} {
				t.Run(gvr.Resource+"/"+scenario, func(t *testing.T) {
					object := &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvr.GroupVersion().String(), "kind": "VirtualMachineInstance"}}
					object.SetGenerateName("selection-")
					if gvr.Resource == "pods" {
						object.SetKind("Pod")
						object.Object["spec"] = map[string]any{"containers": []any{map[string]any{"name": "compute", "image": "example.invalid/launcher"}}}
					}
					if scenario == "label" || scenario == "both" {
						object.SetLabels(map[string]string{gpu.LabelGPUReference: "true", "kubevirt.io": "virt-launcher"})
					}
					if scenario == "annotation" || scenario == "both" {
						object.SetAnnotations(map[string]string{gpu.AnnotationGPUUsage: "forged"})
					}
					if scenario == "tolerations" {
						if gvr.Resource == "pods" {
							t.Skip("a pod's own tolerations annotation is never read")
						}
						object.SetAnnotations(map[string]string{gpu.AnnotationGPUTolerations: "[]"})
					}
					create := func() error {
						_, err := dyn.Resource(gvr).Namespace("tenant-selection").Create(ctx, object, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
						return err
					}
					if scenario == "label" {
						if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
							err := create()
							return err != nil && strings.Contains(err.Error(), "failed calling webhook"), nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					err := create()
					if scenario == "neither" {
						if err != nil {
							t.Fatalf("ordinary object unexpectedly called webhook: %v", err)
						}
					} else if err == nil || !strings.Contains(err.Error(), "failed calling webhook") {
						t.Fatalf("%s did not select the unavailable fail-closed create webhook: %v", scenario, err)
					}
				})
			}
		}
	})

}
