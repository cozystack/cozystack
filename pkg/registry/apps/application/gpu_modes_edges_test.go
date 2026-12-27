package application

import (
	"context"
	"errors"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

func failClassReads(r *REST) {
	r.w = interceptor.NewClient(r.w.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cozyv1alpha1.GPUClass); ok {
				return errors.New("injected class read failure")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
}

func TestValidateGPUClassesChecksOnlyVMsAndWorkerPools(t *testing.T) {
	r := gpuProducerREST(t, "Postgres", new(int))
	errs, err := r.validateGPUClasses(context.Background(), map[string]int64{classKey("missing"): 1}, nil, poolClasses{})
	if err != nil || len(errs) != 0 {
		t.Errorf("errors=%v err=%v, want none for a kind that takes no GPUs", errs, err)
	}
}

func TestValidateGPUClassesSkipsKeysThatAreNotClasses(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int))
	errs, err := r.validateGPUClasses(context.Background(), map[string]int64{"requests.cpu": 4}, nil, poolClasses{})
	if err != nil || len(errs) != 0 {
		t.Errorf("errors=%v err=%v, want none for a key that names no class", errs, err)
	}
}

func TestValidateGPUClassesWithoutAReaderIsAnInternalError(t *testing.T) {
	r := gpuProducerREST(t, vmInstanceKind, new(int))
	r.w = nil
	_, err := r.validateGPUClasses(context.Background(), map[string]int64{classKey("a"): 1}, nil, poolClasses{})
	if !apierrors.IsInternalError(err) {
		t.Errorf("err = %v, want an internal error", err)
	}
}

// A class the write leaves as it was is not read, so a failing read cannot
// block stopping a VM or scaling a pool down to nothing.
func TestValidateGPUClassesDoesNotReadAClassTheWriteLeavesAlone(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		demand   int64
		previous int64
	}{
		{name: "VM", kind: vmInstanceKind, demand: 2, previous: 2},
		{name: "VM with fewer", kind: vmInstanceKind, demand: 1, previous: 2},
		{name: "pool with no demand left", kind: kubernetesNodesKind, demand: 0, previous: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gpuProducerREST(t, tc.kind, new(int))
			failClassReads(r)
			key := classKey("a")
			errs, err := r.validateGPUClasses(context.Background(), map[string]int64{key: tc.demand}, map[string]int64{key: tc.previous}, poolClasses{})
			if err != nil || len(errs) != 0 {
				t.Errorf("errors=%v err=%v, want the class left unread", errs, err)
			}
		})
	}
}
