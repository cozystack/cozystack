package controller

import (
	"context"
	"fmt"
	"time"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// EnsureClass creates the class this controller generates, or accepts it
// when it already exists with the same spec, as it does after a restart or
// from another replica. The same name with another spec means the name no
// longer identifies the content, and pools would get settings they were not
// promised, so that stops the controller.
func EnsureClass(ctx context.Context, c client.Client, name string, spec *cozyv1alpha1.WorkerClassSpec) error {
	var conflict error
	err := wait.PollUntilContextCancel(ctx, 2*time.Second, true, func(ctx context.Context) (bool, error) {
		err := c.Create(ctx, &cozyv1alpha1.WorkerClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: *spec})
		if err == nil {
			return true, nil
		}
		// The API server refuses a spec past the CRD limits on every retry.
		if apierrors.IsInvalid(err) {
			conflict = fmt.Errorf("the API server refuses the platform WorkerClass %q; correct platform.talos: %w", name, err)
			return false, conflict
		}
		if !apierrors.IsAlreadyExists(err) {
			logf.FromContext(ctx).Error(err, "creating the platform WorkerClass", "name", name)
			return false, nil
		}
		existing := &cozyv1alpha1.WorkerClass{}
		if err = c.Get(ctx, types.NamespacedName{Name: name}, existing); err != nil {
			logf.FromContext(ctx).Error(err, "reading the platform WorkerClass", "name", name)
			return false, nil
		}
		if !equality.Semantic.DeepEqual(existing.Spec, *spec) {
			conflict = foreignClass(name)
			return false, conflict
		}
		return true, nil
	})
	if conflict != nil {
		return conflict
	}
	return err
}

func foreignClass(name string) error {
	return fmt.Errorf("WorkerClass %q exists with another spec than the platform class of that name; delete or rename it so the controller can create the platform class", name)
}
