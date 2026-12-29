package application

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

func workerClass(name, provider string, modes ...cozyv1alpha1.GPUMode) *cozyv1alpha1.WorkerClass {
	class := &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: cozyv1alpha1.WorkerClassSpec{BootstrapProvider: provider, InfrastructureProvider: "kubevirt"}}
	if modes != nil {
		class.Spec.GPU = &cozyv1alpha1.WorkerClassGPU{Modes: modes}
	}
	return class
}

// poolModesREST serves KubernetesNodes writes with a vGPU and a passthrough
// GPUClass and WorkerClasses of both bootstrap providers.
func poolModesREST(t *testing.T, objects ...client.Object) *REST {
	t.Helper()
	vgpu := gpuClass("l40s-24c")
	vgpu.Spec.Mode = cozyv1alpha1.GPUModeVGPU
	objects = append([]client.Object{tenantHelmRelease(t, "root", rootTenantNamespace, nil), vgpu, gpuClass("l40s")}, objects...)
	r := gpuProducerREST(t, kubernetesNodesKind, new(int), objects...)
	for _, class := range []*cozyv1alpha1.WorkerClass{
		workerClass("kairos-vgpu", "kairos", cozyv1alpha1.GPUModeVGPU),
		workerClass("kairos-passthrough", "kairos", cozyv1alpha1.GPUModePassthrough),
		workerClass("kairos", "kairos"),
		workerClass("talos-vgpu", "talos", cozyv1alpha1.GPUModeVGPU),
	} {
		if err := r.w.Create(context.Background(), class); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func poolSpec(class, gpuClass string, replicas int) string {
	spec := `{"maxReplicas":` + strconv.Itoa(replicas) + `,"gpus":[{"className":"` + gpuClass + `"}]`
	if class != "" {
		spec += `,"workerClassName":"` + class + `"`
	}
	return spec + "}"
}

// A Kairos pool takes the GPU classes whose mode its WorkerClass lists in
// gpu.modes, vGPU included; a Talos pool, a pool without a class and a pool
// whose class is missing keep the rule that a worker pool takes no vGPU.
func TestKairosPoolGPUModesFollowItsWorkerClass(t *testing.T) {
	for _, tc := range []struct {
		name, class, gpuClass, refused string
	}{
		{name: "kairos lists vgpu", class: "kairos-vgpu", gpuClass: "l40s-24c"},
		{name: "kairos lists passthrough", class: "kairos-passthrough", gpuClass: "l40s"},
		{name: "kairos lists only vgpu", class: "kairos-vgpu", gpuClass: "l40s", refused: "GPUClass l40s is passthrough, and the WorkerClass kairos-vgpu lists no passthrough in gpu.modes"},
		{name: "kairos lists only passthrough", class: "kairos-passthrough", gpuClass: "l40s-24c", refused: "GPUClass l40s-24c is vgpu, and the WorkerClass kairos-passthrough lists no vgpu in gpu.modes"},
		{name: "kairos lists no mode", class: "kairos", gpuClass: "l40s", refused: "the WorkerClass kairos lists no passthrough in gpu.modes"},
		{name: "talos with vgpu in gpu.modes", class: "talos-vgpu", gpuClass: "l40s-24c", refused: "GPUClass l40s-24c is vGPU, and Talos workers carry no vGPU guest driver"},
		{name: "talos with passthrough", class: "talos-vgpu", gpuClass: "l40s"},
		{name: "no class with vgpu", gpuClass: "l40s-24c", refused: "is vGPU, and Talos workers carry no vGPU guest driver"},
		{name: "no class with passthrough", gpuClass: "l40s"},
		{name: "missing class with vgpu", class: "missing", gpuClass: "l40s-24c", refused: "is vGPU, and Talos workers carry no vGPU guest driver"},
		{name: "missing class with passthrough", class: "missing", gpuClass: "l40s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := poolModesREST(t)
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", poolSpec(tc.class, tc.gpuClass, 1)), nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.refused == "" {
				if len(errs) != 0 {
					t.Fatalf("errors = %v, want the pool admitted", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.refused) {
				t.Fatalf("errors = %v, want one containing %q", errs, tc.refused)
			}
		})
	}
}

// The modes are checked where an entry grows, in its GPUs for one worker or in
// the worker count, or where the pool moves to another WorkerClass, so a pool
// whose class dropped one of its modes and kept another can still be scaled
// down or edited. A paused pool is checked when it resumes. A class that drops
// every mode is left to the pool chart, which refuses gpus on it.
func TestKairosPoolGPUModesWhereAnEntryGrowsOrThePoolMoves(t *testing.T) {
	for _, tc := range []struct {
		name, stored, next, refusal string
	}{
		{name: "scale down after the class dropped the mode", stored: poolSpec("kairos-passthrough", "l40s-24c", 2), next: poolSpec("kairos-passthrough", "l40s-24c", 1)},
		{name: "another field after the class dropped the mode", stored: poolSpec("kairos-passthrough", "l40s-24c", 2), next: `{"maxReplicas":2,"minReplicas":1,"gpus":[{"className":"l40s-24c"}],"workerClassName":"kairos-passthrough"}`},
		{name: "scale up after the class dropped the mode", stored: poolSpec("kairos-passthrough", "l40s-24c", 2), next: poolSpec("kairos-passthrough", "l40s-24c", 3), refusal: "the WorkerClass kairos-passthrough lists no vgpu in gpu.modes"},
		{name: "move to a class without the mode", stored: poolSpec("kairos-passthrough", "l40s", 2), next: poolSpec("kairos-vgpu", "l40s", 2), refusal: "the WorkerClass kairos-vgpu lists no passthrough in gpu.modes"},
		{name: "move to a class with the mode", stored: poolSpec("kairos-vgpu", "l40s", 2), next: poolSpec("kairos-passthrough", "l40s", 2)},
		{name: "vgpu kept on a class that lists it", stored: poolSpec("kairos-vgpu", "l40s-24c", 2), next: poolSpec("kairos-vgpu", "l40s-24c", 2)},
		{name: "count raised under fewer replicas after the class dropped the mode", stored: `{"maxReplicas":2,"gpus":[{"className":"l40s-24c","count":1}],"workerClassName":"kairos-passthrough"}`, next: `{"maxReplicas":1,"gpus":[{"className":"l40s-24c","count":2}],"workerClassName":"kairos-passthrough"}`, refusal: "the WorkerClass kairos-passthrough lists no vgpu in gpu.modes"},
		{name: "passthrough count raised under fewer replicas after the class dropped passthrough", stored: `{"maxReplicas":2,"gpus":[{"className":"l40s","count":1}],"workerClassName":"kairos-vgpu"}`, next: `{"maxReplicas":1,"gpus":[{"className":"l40s","count":2}],"workerClassName":"kairos-vgpu"}`, refusal: "the WorkerClass kairos-vgpu lists no passthrough in gpu.modes"},
		{name: "workers raised under a lower count after the class dropped the mode", stored: `{"maxReplicas":1,"gpus":[{"className":"l40s-24c","count":2}],"workerClassName":"kairos-passthrough"}`, next: `{"maxReplicas":2,"gpus":[{"className":"l40s-24c","count":1}],"workerClassName":"kairos-passthrough"}`, refusal: "the WorkerClass kairos-passthrough lists no vgpu in gpu.modes"},
		{name: "workers doubled under half the count after the class dropped the mode", stored: `{"maxReplicas":2,"gpus":[{"className":"l40s-24c","count":2}],"workerClassName":"kairos-passthrough"}`, next: `{"maxReplicas":4,"gpus":[{"className":"l40s-24c","count":1}],"workerClassName":"kairos-passthrough"}`, refusal: "the WorkerClass kairos-passthrough lists no vgpu in gpu.modes"},
		{name: "count lowered for the same workers after the class dropped the mode", stored: `{"maxReplicas":2,"gpus":[{"className":"l40s-24c","count":2}],"workerClassName":"kairos-passthrough"}`, next: `{"maxReplicas":2,"gpus":[{"className":"l40s-24c","count":1}],"workerClassName":"kairos-passthrough"}`},
		{name: "count lowered under more replicas after the class dropped the mode", stored: `{"maxReplicas":1,"gpus":[{"className":"l40s-24c","count":2}],"workerClassName":"kairos-passthrough"}`, next: `{"maxReplicas":3,"gpus":[{"className":"l40s-24c","count":1}],"workerClassName":"kairos-passthrough"}`, refusal: "the WorkerClass kairos-passthrough lists no vgpu in gpu.modes"},
		{name: "passthrough scaled up after the class dropped passthrough", stored: poolSpec("kairos-vgpu", "l40s", 2), next: poolSpec("kairos-vgpu", "l40s", 3), refusal: "the WorkerClass kairos-vgpu lists no passthrough in gpu.modes"},
		{name: "passthrough workers raised under a lower count after the class dropped passthrough", stored: `{"maxReplicas":1,"gpus":[{"className":"l40s","count":2}],"workerClassName":"kairos-vgpu"}`, next: `{"maxReplicas":2,"gpus":[{"className":"l40s","count":1}],"workerClassName":"kairos-vgpu"}`, refusal: "the WorkerClass kairos-vgpu lists no passthrough in gpu.modes"},
		{name: "vgpu raised on a class that lists it", stored: poolSpec("kairos-vgpu", "l40s-24c", 2), next: poolSpec("kairos-vgpu", "l40s-24c", 3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := poolModesREST(t)
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", tc.next), []byte(tc.stored))
			if err != nil {
				t.Fatal(err)
			}
			if tc.refusal == "" {
				if len(errs) != 0 {
					t.Fatalf("errors = %v, want the write admitted", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tc.refusal) {
				t.Fatalf("errors = %v, want one containing %q", errs, tc.refusal)
			}
		})
	}
}

func TestKairosPoolWorkerClassReads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		internal bool
	}{
		// Without the WorkerClass API no pool names a Kairos class: the
		// chart refuses a class it cannot read, so the pool is Talos here.
		{name: "API not served", err: &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "cozystack.io", Kind: "WorkerClass"}}},
		{name: "read failure", err: errors.New("injected WorkerClass read failure"), internal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := poolModesREST(t)
			r.w = interceptor.NewClient(r.w.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*cozyv1alpha1.WorkerClass); ok {
					return tc.err
				}
				return c.Get(ctx, key, obj, opts...)
			}})
			errs, err := r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", poolSpec("kairos-vgpu", "l40s-24c", 1)), nil)
			if tc.internal {
				if !apierrors.IsInternalError(err) || strings.Contains(err.Error(), "injected") {
					t.Fatalf("err = %v, want a sanitized internal error", err)
				}
				// A kept passthrough entry needs no answer from the class,
				// so the same failure cannot block scaling a pool down.
				errs, err = r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", poolSpec("talos-vgpu", "l40s", 1)), []byte(poolSpec("talos-vgpu", "l40s", 2)))
				if err != nil || len(errs) != 0 {
					t.Fatalf("errors=%v err=%v, want the scale-down admitted without reading the class", errs, err)
				}
				// A pool without a class names none to read: a client asked
				// for an empty name refuses the request instead of answering
				// NotFound.
				errs, err = r.validateGPUBudget(context.Background(), gpuApplication(rootTenantNamespace, "example", poolSpec("", "l40s-24c", 1)), nil)
				if err != nil || len(errs) != 1 || !strings.Contains(errs[0].Error(), "Talos workers carry no vGPU guest driver") {
					t.Fatalf("errors=%v err=%v, want the Talos refusal without reading a class", errs, err)
				}
				return
			}
			if err != nil || len(errs) != 1 || !strings.Contains(errs[0].Error(), "Talos workers carry no vGPU guest driver") {
				t.Fatalf("errors=%v err=%v, want the Talos refusal", errs, err)
			}
		})
	}
}

// The application API stores keys its schema does not declare, so a spec can
// carry a key that differs from workerClassName only in case; it is not the
// pool's class.
func TestWorkerClassNameReadsTheExactKey(t *testing.T) {
	for raw, want := range map[string]string{
		`{"workerClassName":"talos","WorkerClassName":"kairos-vgpu"}`: "talos",
		`{"WorkerClassName":"kairos-vgpu"}`:                           "",
		`{"workerClassName":7}`:                                       "",
		`not json`:                                                    "",
	} {
		if got := workerClassName([]byte(raw)); got != want {
			t.Errorf("workerClassName(%s) = %q, want %q", raw, got, want)
		}
	}
}

func TestPoolSizeOfASpecItCannotRead(t *testing.T) {
	for _, raw := range []string{`null`, `not json`, `{"maxReplicas":"x"}`, `{"maxReplicas":2,"gpus":"x"}`} {
		if units, replicas := poolSize(kubernetesNodesKind, []byte(raw), gpuReadStored); units != nil || replicas != 0 {
			t.Errorf("poolSize(%s) = %v, %d, want nil and 0", raw, units, replicas)
		}
	}
}
