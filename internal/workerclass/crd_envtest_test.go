//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package workerclass

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

const crdDir = "../../packages/system/kubernetes-worker-classes-crds/definitions"

var workerClasses = schema.GroupVersionResource{Group: "cozystack.io", Version: "v1alpha1", Resource: "workerclasses"}

// startAPIServer runs an API server with the WorkerClass CRD and crds.
func startAPIServer(t *testing.T, crds ...*apiextensionsv1.CustomResourceDefinition) *rest.Config {
	t.Helper()
	_, cfg := startEnvironment(t, []string{crdDir}, crds...)
	return cfg
}

// startEnvironment runs an API server with the CRDs in the files under paths
// and crds.
func startEnvironment(t *testing.T, paths []string, crds ...*apiextensionsv1.CustomResourceDefinition) (*envtest.Environment, *rest.Config) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run the API server")
	}
	env := &envtest.Environment{
		CRDInstallOptions:        envtest.CRDInstallOptions{Paths: paths, CRDs: crds, ErrorIfPathMissing: true},
		ControlPlaneStartTimeout: 2 * time.Minute,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	return env, cfg
}

func object(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(doc), &obj.Object); err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestEnvtestWorkerClassCRD(t *testing.T) {
	cfg := startAPIServer(t)
	classes := dynamic.NewForConfigOrDie(cfg).Resource(workerClasses)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	for name, spec := range map[string]string{
		"no-bootstrap-provider":      "infrastructureProvider: kubevirt",
		"no-infrastructure-provider": "bootstrapProvider: talos",
		"empty-bootstrap-provider":   "bootstrapProvider: \"\"\ninfrastructureProvider: kubevirt",
		"unknown-gpu-mode":           "bootstrapProvider: kairos\ninfrastructureProvider: kubevirt\ngpu:\n  modes: [passthrough, mig]",
		"repeated-gpu-mode":          "bootstrapProvider: kairos\ninfrastructureProvider: kubevirt\ngpu:\n  modes: [vgpu, vgpu]",
		"no-gpu-mode":                "bootstrapProvider: kairos\ninfrastructureProvider: kubevirt\ngpu:\n  modes: []",
		"gpu-without-modes":          "bootstrapProvider: kairos\ninfrastructureProvider: kubevirt\ngpu: {}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := classes.Create(ctx, object(t, "apiVersion: cozystack.io/v1alpha1\nkind: WorkerClass\nmetadata:\n  name: "+name+"\nspec:\n  "+strings.ReplaceAll(spec, "\n", "\n  ")), metav1.CreateOptions{})
			if !apierrors.IsInvalid(err) {
				t.Fatalf("want the CRD schema to refuse the class, got %v", err)
			}
		})
	}

	// A provider's configuration is its own format: the CRD keeps every key,
	// at every level, for the provider's admission policy to judge.
	in := object(t, `
apiVersion: cozystack.io/v1alpha1
kind: WorkerClass
metadata:
  name: free-form
spec:
  bootstrapProvider: example
  bootstrapConfig:
    anything: ["one", {nested: {deeper: true}}]
  infrastructureProvider: elsewhere
  infrastructureConfig:
    site: {name: one}
`)
	created, err := classes.Create(ctx, in, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if created.GetNamespace() != "" {
		t.Fatalf("WorkerClass is namespaced: %q", created.GetNamespace())
	}
	if !equality.Semantic.DeepEqual(created.Object["spec"], in.Object["spec"]) {
		t.Fatalf("the CRD changed the spec:\n got %v\nwant %v", created.Object["spec"], in.Object["spec"])
	}

	// The free-form class above shows that the CRD adds no gpu.
	gpu := object(t, `
apiVersion: cozystack.io/v1alpha1
kind: WorkerClass
metadata:
  name: gpu
spec:
  bootstrapProvider: kairos
  bootstrapConfig:
    imageRepository: registry.example.org/kairos-gpu
  infrastructureProvider: kubevirt
  gpu:
    modes: [vgpu, passthrough]
`)
	created, err = classes.Create(ctx, gpu, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(created.Object["spec"], gpu.Object["spec"]) {
		t.Fatalf("the CRD changed the spec:\n got %v\nwant %v", created.Object["spec"], gpu.Object["spec"])
	}
}
