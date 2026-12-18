package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type dependency struct {
	object  client.Object
	missing bool
}

// dependencyReader records the identities and versions Flux used to resolve
// valuesFrom, including absent optional objects. A later read checks the
// same snapshot before the pool patch. There is no transaction across these
// objects and the HelmRelease; changes after that check are still possible.
type dependencyReader struct {
	client.Reader
	seen    map[string]dependency
	changed bool
}

func (r *dependencyReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	switch obj.(type) {
	case *corev1.Secret, *corev1.ConfigMap:
	default:
		return err
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	snapshot := dependency{object: obj.DeepCopyObject().(client.Object), missing: apierrors.IsNotFound(err)}
	snapshot.object.SetNamespace(key.Namespace)
	snapshot.object.SetName(key.Name)
	id := fmt.Sprintf("%T/%s", obj, key)
	if old, found := r.seen[id]; found {
		if old.missing != snapshot.missing || old.object.GetUID() != snapshot.object.GetUID() || old.object.GetResourceVersion() != snapshot.object.GetResourceVersion() {
			r.changed = true
		}
	} else {
		r.seen[id] = snapshot
	}
	return err
}

func (r *dependencyReader) unchanged(ctx context.Context) (bool, error) {
	for _, dep := range r.seen {
		fresh := dep.object.DeepCopyObject().(client.Object)
		err := r.Get(ctx, client.ObjectKeyFromObject(dep.object), fresh)
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return !r.changed, nil
}
