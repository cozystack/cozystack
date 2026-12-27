//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package apitest

import (
	"context"
	"os"
	"reflect"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

func readWorkloadCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile("../../../packages/system/cozystack-controller/definitions/cozystack.io_workloads.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	return &crd
}

func TestEnvtestWorkloadUsageSchemaUpgrade(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API server validation")
	}
	current := readWorkloadCRD(t)
	old := current.DeepCopy()
	oldVersion := v1alpha1(t, old)
	status := oldVersion.Schema.OpenAPIV3Schema.Properties["status"]
	if _, present := status.Properties["gpuUsage"]; !present {
		t.Fatal("shipped Workload schema has no GPU usage field")
	}
	delete(status.Properties, "gpuUsage")
	oldVersion.Schema.OpenAPIV3Schema.Properties["status"] = status
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{old}}, ControlPlaneStartTimeout: time.Minute}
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
	workloads := dyn.Resource(schema.GroupVersionResource{Group: "cozystack.io", Version: "v1alpha1", Resource: "workloads"}).Namespace("default")
	usage := []any{map[string]any{"className": "a", "classUID": "admitted-uid", "count": int64(2), "resourceName": "example.com/gpu"}}
	object := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cozystack.io/v1alpha1", "kind": "Workload",
		"metadata": map[string]any{"name": "legacy"},
		"status":   map[string]any{"kind": "virtual-machine", "resources": map[string]any{"a.gpuclass.cozystack.io/devices": "2"}, "gpuUsage": usage},
	}}
	legacy, err := workloads.Create(ctx, object, metav1.CreateOptions{FieldValidation: metav1.FieldValidationIgnore})
	if err != nil {
		t.Fatal(err)
	}
	if _, present, err := unstructured.NestedSlice(legacy.Object, "status", "gpuUsage"); err != nil || present {
		t.Fatalf("old schema must demonstrate UID loss before the CRD upgrade: present=%v error=%v", present, err)
	}
	extensions, err := apiextensionsclient.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	installed, err := extensions.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, current.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	installed.Spec = current.Spec
	if _, err := extensions.ApiextensionsV1().CustomResourceDefinitions().Update(ctx, installed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	probe := object.DeepCopy()
	probe.SetName("")
	probe.SetGenerateName("upgrade-")
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		stored, err := workloads.Create(ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationIgnore})
		if err != nil {
			return false, err
		}
		got, present, err := unstructured.NestedSlice(stored.Object, "status", "gpuUsage")
		return present && reflect.DeepEqual(got, usage), err
	}); err != nil {
		t.Fatalf("upgraded schema did not retain admitted identity: %v", err)
	}
	legacy, err = workloads.Get(ctx, legacy.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, present, _ := unstructured.NestedSlice(legacy.Object, "status", "gpuUsage"); present {
		t.Fatal("schema upgrade invented an identity for an old record")
	}
	if err := unstructured.SetNestedSlice(legacy.Object, usage, "status", "gpuUsage"); err != nil {
		t.Fatal(err)
	}
	stored, err := workloads.Update(ctx, legacy, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, present, err := unstructured.NestedSlice(stored.Object, "status", "gpuUsage")
	if err != nil || !present || !reflect.DeepEqual(got, usage) {
		t.Fatalf("controller write after CRD upgrade = %v, present=%v error=%v", got, present, err)
	}
	for _, scenario := range []string{"duplicate class", "zero count", "missing UID"} {
		t.Run(scenario, func(t *testing.T) {
			candidate := object.DeepCopy()
			candidate.SetName("")
			candidate.SetGenerateName("invalid-")
			item := map[string]any{"className": "a", "classUID": "admitted-uid", "count": int64(2), "resourceName": "example.com/gpu"}
			entries := []any{item}
			switch scenario {
			case "duplicate class":
				entries = append(entries, map[string]any{"className": "a", "classUID": "recreated-uid", "count": int64(1), "resourceName": "example.com/gpu"})
			case "zero count":
				item["count"] = int64(0)
			case "missing UID":
				delete(item, "classUID")
			}
			if err := unstructured.SetNestedSlice(candidate.Object, entries, "status", "gpuUsage"); err != nil {
				t.Fatal(err)
			}
			if _, err := workloads.Create(ctx, candidate, metav1.CreateOptions{}); !apierrors.IsInvalid(err) {
				t.Fatalf("invalid GPU usage schema accepted %s: %v", scenario, err)
			}
		})
	}
}
