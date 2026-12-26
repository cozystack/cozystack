//go:build envtest

// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	cosiv1alpha1 "sigs.k8s.io/container-object-storage-interface-api/apis/objectstorage/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
)

func TestEnvtestGPUWorkloadStrictSchemaTransition(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run writer schema transition")
	}
	load := func(name string) *apiextensionsv1.CustomResourceDefinition {
		t.Helper()
		data, err := os.ReadFile("../../packages/system/cozystack-controller/definitions/" + name)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(data, &crd); err != nil {
			t.Fatal(err)
		}
		return &crd
	}
	current := load("cozystack.io_workloads.yaml")
	old := current.DeepCopy()
	status := old.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
	if _, present := status.Properties["gpuUsage"]; !present {
		t.Fatal("new schema has no GPU usage field")
	}
	delete(status.Properties, "gpuUsage")
	old.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"] = status
	data, err := os.ReadFile("../../packages/system/objectstorage-controller/templates/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var bucketCRD *apiextensionsv1.CustomResourceDefinition
	for {
		var candidate apiextensionsv1.CustomResourceDefinition
		if err := decoder.Decode(&candidate); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if candidate.Kind == "CustomResourceDefinition" && candidate.Name == "bucketclaims.objectstorage.k8s.io" {
			bucketCRD = &candidate
			break
		}
	}
	if bucketCRD == nil {
		t.Fatal("shipping COSI BucketClaim CRD not found")
	}
	env := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{old, load("cozystack.io_workloadmonitors.yaml"), bucketCRD}}, ControlPlaneStartTimeout: time.Minute}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ctx = log.IntoContext(ctx, funcr.New(func(prefix, args string) { t.Logf("%s%s", prefix, args) }, funcr.Options{}))
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, batchv1.AddToScheme, cozyv1alpha1.AddToScheme, apiextensionsv1.AddToScheme, cosiv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	type scenario struct {
		r       *WorkloadMonitorReconciler
		monitor *cozyv1alpha1.WorkloadMonitor
		pod     *corev1.Pod
		rv      string
	}
	var scenarios []scenario
	for _, mode := range []string{"create", "update", "partial"} {
		t.Run("old schema "+mode, func(t *testing.T) {
			namespace := "guard-" + mode
			if err := base.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
				t.Fatal(err)
			}
			if err := base.Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: namespace}}); err != nil {
				t.Fatal(err)
			}
			monitor := &cozyv1alpha1.WorkloadMonitor{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: namespace}, Spec: cozyv1alpha1.WorkloadMonitorSpec{Kind: "virtual-machine", Selector: map[string]string{"app": "guard"}, MinReplicas: ptr.To[int32](1)}}
			if err := base.Create(ctx, monitor); err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a-class", Namespace: namespace, Labels: map[string]string{"app": "guard"}, Annotations: map[string]string{gpu.AnnotationGPUUsage: `[{"className":"a","classUID":"admitted-uid","count":2,"resourceName":"example.com/gpu"}]`}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "compute", Image: "example.invalid/launcher", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), "example.com/gpu": resource.MustParse("2")}, Limits: corev1.ResourceList{"example.com/gpu": resource.MustParse("2")}}}}}}
			if err := base.Create(ctx, pod); err != nil {
				t.Fatal(err)
			}
			healthy := pod.DeepCopy()
			healthy.Name = "z-healthy"
			healthy.ResourceVersion = ""
			healthy.UID = ""
			healthy.Annotations = nil
			healthy.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}
			healthy.Spec.Containers[0].Resources.Limits = nil
			if err := base.Create(ctx, healthy); err != nil {
				t.Fatal(err)
			}
			key := client.ObjectKey{Name: "pod-a-class", Namespace: namespace}
			var originalRecord []byte
			if mode != "create" {
				legacy := &cozyv1alpha1.Workload{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}, Status: cozyv1alpha1.WorkloadStatus{Kind: "virtual-machine", Resources: map[string]resource.Quantity{"example.com/gpu": resource.MustParse("2")}}}
				if mode == "partial" {
					legacy.Labels = map[string]string{"app": "guard", workloadMonitorLabel: "vm"}
					legacy.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID, Controller: ptr.To(false), BlockOwnerDeletion: ptr.To(true)}}
					legacy.Status.Resources = map[string]resource.Quantity{string(model.ClassQuotaKey("a")): resource.MustParse("2"), "cpu": resource.MustParse("1")}
				}
				if err := base.Create(ctx, legacy); err != nil {
					t.Fatal(err)
				}
				if err := base.Get(ctx, key, legacy); err != nil {
					t.Fatal(err)
				}
				originalRecord, err = json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
			}
			var observedMonitor cozyv1alpha1.WorkloadMonitor
			if err := base.Get(ctx, client.ObjectKeyFromObject(monitor), &observedMonitor); err != nil {
				t.Fatal(err)
			}
			var observedPods corev1.PodList
			if err := base.List(ctx, &observedPods, client.InNamespace(monitor.Namespace), client.MatchingLabels(monitor.Spec.Selector)); err != nil {
				t.Fatal(err)
			}
			t.Logf("native monitor key=%v selector=%v observed selector=%v pods=%d", client.ObjectKeyFromObject(monitor), monitor.Spec.Selector, observedMonitor.Spec.Selector, len(observedPods.Items))
			var validations []string
			wrapped := interceptor.NewClient(base, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
					if err := c.List(ctx, list, options...); err != nil {
						return err
					}
					if pods, ok := list.(*corev1.PodList); ok {
						// CacheReader sets item GVK; direct API list items omit it.
						for i := range pods.Items {
							pods.Items[i].SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
						}
						sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
					}
					return nil
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
					if _, ok := object.(*apiextensionsv1.CustomResourceDefinition); ok {
						t.Error("writer attempted an extra CRD capability read")
					}
					return c.Get(ctx, key, object, options...)
				},
				Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
					if _, ok := object.(*cozyv1alpha1.Workload); ok && object.GetName() == key.Name {
						opts := &client.CreateOptions{}
						opts.ApplyOptions(options)
						validations = append(validations, opts.FieldValidation)
					}
					return c.Create(ctx, object, options...)
				},
				Update: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.UpdateOption) error {
					if _, ok := object.(*cozyv1alpha1.Workload); ok && object.GetName() == key.Name {
						opts := &client.UpdateOptions{}
						opts.ApplyOptions(options)
						validations = append(validations, opts.FieldValidation)
					}
					return c.Update(ctx, object, options...)
				},
			})
			r := &WorkloadMonitorReconciler{Client: wrapped, Scheme: scheme}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(monitor)})
			if err == nil || !strings.Contains(err.Error(), "gpuUsage") {
				t.Errorf("old-schema %s did not surface the GPU metadata write error: %v", mode, err)
			}
			var got cozyv1alpha1.Workload
			storedErr := base.Get(ctx, key, &got)
			if mode == "create" {
				if !apierrors.IsNotFound(storedErr) {
					t.Errorf("old schema saved a partial class-key record: status=%+v error=%v", got.Status, storedErr)
				}
			} else {
				if storedErr != nil {
					t.Fatal(storedErr)
				}
				if _, present := got.Status.Resources[string(model.ClassQuotaKey("a"))]; present && mode != "partial" {
					t.Error("old schema persisted class attribution without its UID")
				}
				if raw := got.Status.Resources["example.com/gpu"]; mode != "partial" && (raw.Cmp(resource.MustParse("2")) != 0 || len(got.Status.GPUUsage) != 0) {
					t.Errorf("old-schema UPDATE changed the legacy record: %+v", got.Status)
				}
				persisted, err := json.Marshal(&got)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(originalRecord, persisted) {
					t.Errorf("rejected UPDATE changed persisted record/UID/resourceVersion: before=%s after=%s", originalRecord, persisted)
				}
			}
			if len(validations) != 1 || validations[0] != metav1.FieldValidationStrict {
				t.Errorf("%s fieldValidation reaching actual client = %v, want Strict", mode, validations)
			}
			var healthyRecord cozyv1alpha1.Workload
			if err := base.Get(ctx, client.ObjectKey{Name: "pod-z-healthy", Namespace: namespace}, &healthyRecord); err != nil {
				t.Errorf("healthy pod was skipped after class write failure: %v", err)
			}
			scenarios = append(scenarios, scenario{r, monitor, pod, pod.ResourceVersion})
		})
	}
	var installed apiextensionsv1.CustomResourceDefinition
	if err := base.Get(ctx, client.ObjectKey{Name: current.Name}, &installed); err != nil {
		t.Fatal(err)
	}
	installed.Spec = current.Spec
	if err := base.Update(ctx, &installed); err != nil {
		t.Fatal(err)
	}
	for _, s := range scenarios {
		t.Run("retry "+s.monitor.Namespace, func(t *testing.T) {
			if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
				_, err := s.r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s.monitor)})
				if err != nil {
					if apierrors.IsBadRequest(err) && strings.Contains(err.Error(), "gpuUsage") {
						return false, nil
					}
					return false, err
				}
				var record cozyv1alpha1.Workload
				if err := base.Get(ctx, client.ObjectKey{Name: "pod-a-class", Namespace: s.monitor.Namespace}, &record); err != nil {
					return false, err
				}
				return len(record.Status.GPUUsage) == 1 && record.Status.GPUUsage[0].ClassUID == "admitted-uid", nil
			}); err != nil {
				t.Fatal(err)
			}
			var unchanged corev1.Pod
			if err := base.Get(ctx, client.ObjectKeyFromObject(s.pod), &unchanged); err != nil {
				t.Fatal(err)
			}
			if unchanged.ResourceVersion != s.rv {
				t.Fatal("schema retry required a new Pod event")
			}
			var record cozyv1alpha1.Workload
			if err := base.Get(ctx, client.ObjectKey{Name: "pod-a-class", Namespace: s.monitor.Namespace}, &record); err != nil {
				t.Fatal(err)
			}
			if _, raw := record.Status.Resources["example.com/gpu"]; raw {
				t.Error("retry double-counts raw and class usage")
			}
			if count := record.Status.Resources[string(model.ClassQuotaKey("a"))]; count.Cmp(resource.MustParse("2")) != 0 {
				t.Errorf("class count after retry = %s", count.String())
			}
			record.Status.Resources = map[string]resource.Quantity{"example.com/gpu": resource.MustParse("2")}
			record.Status.GPUUsage = nil
			if err := base.Update(ctx, &record); err != nil {
				t.Fatalf("old raw writer failed against new optional schema: %v", err)
			}
			if _, err := s.r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(s.monitor)}); err != nil {
				t.Fatal(err)
			}
			if err := base.Get(ctx, client.ObjectKeyFromObject(&record), &record); err != nil {
				t.Fatal(err)
			}
			if len(record.Status.GPUUsage) != 1 {
				t.Error("new writer did not recover after old raw writer transition")
			}
		})
	}
}
