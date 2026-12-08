//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package apitest

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

func TestEnvtestGPUClassDurationFieldValidation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API server validation")
	}
	env := &envtest.Environment{
		CRDInstallOptions:        envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{readCRD(t)}},
		ControlPlaneStartTimeout: time.Minute,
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
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	classes := dyn.Resource(cozyv1alpha1.GroupVersion.WithResource("gpuclasses"))
	for _, mode := range []string{metav1.FieldValidationStrict, metav1.FieldValidationWarn, metav1.FieldValidationIgnore} {
		t.Run(mode, func(t *testing.T) {
			doc := gpuClass("duration-"+strings.ToLower(mode), passthroughSpec+"  tolerations:\n  - key: dedicated\n    operator: Exists\n    effect: NoExecute\n    tolerationSeconds: 300\n")
			obj := &unstructured.Unstructured{Object: decode(t, doc)}
			stored, err := classes.Create(ctx, obj, metav1.CreateOptions{FieldValidation: mode})
			if mode == metav1.FieldValidationStrict {
				if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "tolerationSeconds") {
					t.Fatalf("Strict error = %v, want unknown tolerationSeconds", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			stored, err = classes.Get(ctx, stored.GetName(), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			tolerations, found, err := unstructured.NestedSlice(stored.Object, "spec", "tolerations")
			if err != nil || !found || len(tolerations) != 1 {
				t.Fatalf("stored tolerations = %v, found %v, error %v", tolerations, found, err)
			}
			if _, present := tolerations[0].(map[string]any)["tolerationSeconds"]; present {
				t.Fatal("saved class retains duration")
			}
			var class cozyv1alpha1.GPUClass
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(stored.Object, &class); err != nil {
				t.Fatal(err)
			}
			if toleration := class.Spec.Tolerations[0].Toleration(); toleration.TolerationSeconds != nil {
				t.Fatalf("launcher toleration carries duration: %+v", toleration)
			}
		})
	}
}
