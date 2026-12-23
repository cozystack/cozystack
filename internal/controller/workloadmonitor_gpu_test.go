// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	cosiv1alpha1 "sigs.k8s.io/container-object-storage-interface-api/apis/objectstorage/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	"github.com/cozystack/cozystack/internal/gpu"
	"github.com/cozystack/cozystack/internal/gpu/model"
	gpuwebhook "github.com/cozystack/cozystack/internal/gpu/webhook"
)

func TestPodWorkloadAdmittedGPUUsage(t *testing.T) {
	usage := []cozyv1alpha1.GPUUsage{
		{ClassName: "licensed", ClassUID: "original-uid", Count: 2, ResourceName: "nvidia.com/old-name"},
		{ClassName: "byol", ClassUID: "byol-uid", Count: 1, ResourceName: "nvidia.com/old-name"},
	}
	snapshot, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"shared", "absent", "duplicate", "request mismatch", "empty UID", "generic only"} {
		t.Run(scenario, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := cozyv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			pod := corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "tenant-a", UID: "pod-uid", Annotations: map[string]string{
					gpu.AnnotationGPUUsage:            string(snapshot),
					"workload.cozystack.io/resources": `{"licensed.gpuclass.cozystack.io/devices":"99","forged.gpuclass.cozystack.io/devices":"10","gpuclass.cozystack.io/devices":"109","cpu":"2"}`,
				}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "compute", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1"), "nvidia.com/old-name": resource.MustParse("3"),
				}}}}},
			}
			switch scenario {
			case "absent", "generic only":
				delete(pod.Annotations, gpu.AnnotationGPUUsage)
			case "duplicate":
				duplicate := append([]cozyv1alpha1.GPUUsage{usage[0]}, usage[0])
				raw, _ := json.Marshal(duplicate)
				pod.Annotations[gpu.AnnotationGPUUsage] = string(raw)
			case "request mismatch":
				pod.Spec.Containers[0].Resources.Requests["nvidia.com/old-name"] = resource.MustParse("4")
			case "empty UID":
				broken := append([]cozyv1alpha1.GPUUsage(nil), usage...)
				broken[0].ClassUID = ""
				raw, _ := json.Marshal(broken)
				pod.Annotations[gpu.AnnotationGPUUsage] = string(raw)
			}
			monitor := &cozyv1alpha1.WorkloadMonitor{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: pod.Namespace}, Spec: cozyv1alpha1.WorkloadMonitorSpec{Kind: "virtual-machine"}}
			stored := &cozyv1alpha1.Workload{ObjectMeta: metav1.ObjectMeta{Name: "pod-launcher", Namespace: pod.Namespace}, Status: cozyv1alpha1.WorkloadStatus{
				Kind: "virtual-machine", GPUUsage: usage, Resources: map[string]resource.Quantity{string(model.ClassQuotaKey("stale")): resource.MustParse("8")},
			}}
			currentClass := &cozyv1alpha1.GPUClass{ObjectMeta: metav1.ObjectMeta{Name: "licensed", UID: "recreated-uid"}, Spec: cozyv1alpha1.GPUClassSpec{Source: cozyv1alpha1.GPUClassSource{DevicePlugin: &cozyv1alpha1.DevicePluginSource{ResourceName: "nvidia.com/new-name"}}}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored, currentClass).Build()
			r := &WorkloadMonitorReconciler{Client: c, Scheme: scheme}
			if err := r.reconcilePodForMonitor(context.Background(), monitor, pod); err != nil {
				t.Fatal(err)
			}
			var got cozyv1alpha1.Workload
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(stored), &got); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"stale", "forged"} {
				if _, present := got.Status.Resources[string(model.ClassQuotaKey(name))]; present {
					t.Fatalf("unverified class key %s retained: %v", name, got.Status.Resources)
				}
			}
			if _, present := got.Status.Resources[gpu.QuotaKeyTotal]; present {
				t.Fatal("generic annotation supplied the total GPU budget key")
			}
			if q := got.Status.Resources["cpu"]; q.Cmp(resource.MustParse("2")) != 0 {
				t.Fatalf("ordinary resource annotation was lost: cpu %s", q.String())
			}
			if scenario == "shared" {
				if !reflect.DeepEqual(got.Status.GPUUsage, usage) {
					t.Fatalf("usage = %+v, want admitted identities %+v", got.Status.GPUUsage, usage)
				}
				if _, present := got.Status.Resources["nvidia.com/old-name"]; present {
					t.Fatal("raw GPU backend was counted next to class keys")
				}
				for _, item := range usage {
					q := got.Status.Resources[string(model.ClassQuotaKey(item.ClassName))]
					if q.Cmp(*resource.NewQuantity(int64(item.Count), resource.DecimalSI)) != 0 {
						t.Fatalf("%s count = %s, want %d", item.ClassName, q.String(), item.Count)
					}
				}
			} else {
				if len(got.Status.GPUUsage) != 0 {
					t.Fatalf("fallback retained class UIDs: %+v", got.Status.GPUUsage)
				}
				for key := range got.Status.Resources {
					if model.IsGPUQuotaKey(corev1.ResourceName(key)) {
						t.Fatalf("fallback retained class key %s", key)
					}
				}
				want := pod.Spec.Containers[0].Resources.Requests["nvidia.com/old-name"]
				if raw := got.Status.Resources["nvidia.com/old-name"]; raw.Cmp(want) != 0 {
					t.Fatalf("raw fallback = %s, want %s", raw.String(), want.String())
				}
			}
		})
	}
}

func TestGPUUsageVMIToPodToWorkload(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := cozyv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vmiGVK := schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
	scheme.AddKnownTypeWithName(vmiGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "KubeVirt"}, &unstructured.Unstructured{})
	classes := []*cozyv1alpha1.GPUClass{
		{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "a-original"}, Spec: cozyv1alpha1.GPUClassSpec{Vendor: "nvidia", Model: "FAKE", Mode: cozyv1alpha1.GPUModePassthrough, Source: cozyv1alpha1.GPUClassSource{DevicePlugin: &cozyv1alpha1.DevicePluginSource{ResourceName: "nvidia.com/old-name"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "b-original"}, Spec: cozyv1alpha1.GPUClassSpec{Vendor: "nvidia", Model: "FAKE", Mode: cozyv1alpha1.GPUModePassthrough, Source: cozyv1alpha1.GPUClassSource{DevicePlugin: &cozyv1alpha1.DevicePluginSource{ResourceName: "nvidia.com/old-name"}}}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(classes[0], classes[1],
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "kubevirt-controller", Namespace: gpu.KubeVirtNamespace, UID: "controller-uid"}},
	).Build()
	h := &gpuwebhook.Handler{Reader: c}
	admit := func(handler func(context.Context, admission.Request) admission.Response, object map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		response := handler(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: admissionv1.Create, Namespace: "tenant-a", Object: runtime.RawExtension{Raw: raw},
			UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:" + gpu.KubeVirtNamespace + ":kubevirt-controller", UID: "controller-uid", Groups: []string{"system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + gpu.KubeVirtNamespace}},
		}})
		if !response.Allowed {
			t.Fatalf("admission refused: %+v", response.Result)
		}
		operations, err := json.Marshal(response.Patches)
		if err != nil {
			t.Fatal(err)
		}
		patch, err := jsonpatch.DecodePatch(operations)
		if err != nil {
			t.Fatal(err)
		}
		patched, err := patch.Apply(raw)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(patched, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	vmi := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"name": "vm", "namespace": "tenant-a", "uid": "vmi-original", "labels": map[string]any{gpu.LabelGPUReference: "true"}, "annotations": map[string]any{gpu.AnnotationGPUs: `[{"className":"a"},{"className":"b"}]`}},
		"spec":     map[string]any{"domain": map[string]any{"devices": map[string]any{}}},
	}}
	vmi.Object = admit(h.MutateVMI, vmi.Object)
	if err := c.Create(context.Background(), vmi); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(context.Background(), classes[0]); err != nil {
		t.Fatal(err)
	}
	recreated := classes[0].DeepCopy()
	recreated.UID, recreated.ResourceVersion = "a-recreated", ""
	recreated.Spec.Source.DevicePlugin.ResourceName = "nvidia.com/new-name"
	if err := c.Create(context.Background(), recreated); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "tenant-a", UID: "pod-original", Labels: map[string]string{gpu.LabelGPUReference: "true"}, Annotations: map[string]string{gpu.AnnotationGPUUsage: "forged", "workload.cozystack.io/resources": `{"a.gpuclass.cozystack.io/devices":"99"}`}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "kubevirt.io/v1", Kind: "VirtualMachineInstance", Name: vmi.GetName(), UID: vmi.GetUID()}}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "compute", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"nvidia.com/old-name": resource.MustParse("2")}}}}},
	}
	podObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(admit(h.MutateLauncher, podObject), pod); err != nil {
		t.Fatal(err)
	}
	monitor := &cozyv1alpha1.WorkloadMonitor{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "tenant-a"}, Spec: cozyv1alpha1.WorkloadMonitorSpec{Kind: "virtual-machine"}}
	r := &WorkloadMonitorReconciler{Client: c, Scheme: scheme}
	if err := r.reconcilePodForMonitor(context.Background(), monitor, *pod); err != nil {
		t.Fatal(err)
	}
	var got cozyv1alpha1.Workload
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "tenant-a", Name: "pod-launcher"}, &got); err != nil {
		t.Fatal(err)
	}
	want := []cozyv1alpha1.GPUUsage{{ClassName: "a", ClassUID: "a-original", Count: 1, ResourceName: "nvidia.com/old-name"}, {ClassName: "b", ClassUID: "b-original", Count: 1, ResourceName: "nvidia.com/old-name"}}
	if !reflect.DeepEqual(got.Status.GPUUsage, want) {
		t.Fatalf("end-to-end admitted usage = %+v, want %+v", got.Status.GPUUsage, want)
	}
	if _, present := got.Status.Resources["nvidia.com/old-name"]; present {
		t.Fatal("end-to-end usage double counts the raw backend")
	}
	for _, name := range []string{"a", "b"} {
		if count := got.Status.Resources[string(model.ClassQuotaKey(name))]; count.Cmp(resource.MustParse("1")) != 0 {
			t.Fatalf("%s class count = %s, want 1", name, count.String())
		}
	}
}

// A Ready pod is available whether or not its Workload could be written; the
// write error is still returned, so the pass is retried.
func TestReconcileCountsAReadyPodWhoseWorkloadWriteFails(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = cozyv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = batchv1.AddToScheme(scheme)
	_ = cosiv1alpha1.AddToScheme(scheme)
	monitor := &cozyv1alpha1.WorkloadMonitor{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: "tenant-a"}, Spec: cozyv1alpha1.WorkloadMonitorSpec{Selector: map[string]string{"app": "vm"}}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "launcher", Namespace: "tenant-a", Labels: map[string]string{"app": "vm"}},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	refused := errors.New("the Workload write was refused")
	refuseWorkload := func(obj client.Object) error {
		if _, ok := obj.(*cozyv1alpha1.Workload); ok {
			return refused
		}
		return nil
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, pod).WithStatusSubresource(monitor).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if err := refuseWorkload(obj); err != nil {
					return err
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if err := refuseWorkload(obj); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
		}).Build()
	r := &WorkloadMonitorReconciler{Client: c, Scheme: scheme}
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(monitor)}
	if _, err := r.Reconcile(context.Background(), req); !errors.Is(err, refused) {
		t.Fatalf("Reconcile = %v, want the Workload write error", err)
	}
	got := &cozyv1alpha1.WorkloadMonitor{}
	if err := c.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ObservedReplicas != 1 || got.Status.AvailableReplicas != 1 {
		t.Fatalf("observed %d, available %d, want the Ready pod counted in both", got.Status.ObservedReplicas, got.Status.AvailableReplicas)
	}
}
