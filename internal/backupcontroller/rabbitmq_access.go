// SPDX-License-Identifier: Apache-2.0
package backupcontroller

import (
	"context"
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/cozystack/cozystack/internal/backupcontroller/rabbitmqtypes"
)

// accessReviewer reports whether this controller may do what is asked.
type accessReviewer func(ctx context.Context, what authorizationv1.ResourceAttributes) (bool, error)

func newAccessReviewer(clientset kubernetes.Interface) accessReviewer {
	return func(ctx context.Context, what authorizationv1.ResourceAttributes) (bool, error) {
		review, err := clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &what},
		}, metav1.CreateOptions{})
		if err != nil {
			return false, fmt.Errorf("check the access to %s %s/%s: %w", what.Resource, what.Namespace, what.Name, err)
		}
		return review.Status.Allowed, nil
	}
}

// rabbitmqAccessGap says what the driver lacks to work with the brokers of a
// cluster. The rights come from a Role in the chart of the application, which
// names its n brokers one by one.
type rabbitmqAccessGap struct {
	message string
	// passing is set when the Role is there and does not name every broker, as
	// when their number has just been changed.
	passing bool
}

// rabbitmqAccessMissing returns nil if the driver may do all that a backup, or
// a restore, does to the cluster. Asked beforehand, so that a refusal does not
// come once the brokers are stopped.
func (may accessReviewer) rabbitmqAccessMissing(ctx context.Context, namespace, cluster string, n int, restore bool) (*rabbitmqAccessGap, error) {
	if may == nil {
		return nil, nil
	}
	pod := func(i int) string { return fmt.Sprintf("%s-server-%d", cluster, i) }
	exec := func(i int) authorizationv1.ResourceAttributes {
		return authorizationv1.ResourceAttributes{Verb: "create", Resource: "pods", Subresource: "exec", Name: pod(i)}
	}
	patch := func(group, resource, name string) authorizationv1.ResourceAttributes {
		return authorizationv1.ResourceAttributes{Verb: "patch", Group: group, Resource: resource, Name: name}
	}
	allowed := func(asked []authorizationv1.ResourceAttributes) (bool, error) {
		for _, what := range asked {
			what.Namespace = namespace
			if ok, err := may(ctx, what); err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}

	asked := []authorizationv1.ResourceAttributes{exec(0)}
	if restore {
		asked = append(asked, patch("", "pods", pod(0)), patch("", "services", cluster),
			patch("apps", "statefulsets", cluster+"-server"), patch(rabbitmqtypes.GroupVersion.Group, "rabbitmqclusters", cluster))
	}
	if ok, err := allowed(asked); err != nil {
		return nil, err
	} else if !ok {
		return &rabbitmqAccessGap{message: fmt.Sprintf(
			"HelmRelease %s/%s does not let the backup driver work with its brokers: it comes from an older version of the RabbitMQ chart. Wait until it is upgraded and try again",
			namespace, cluster)}, nil
	}
	for i := 1; i < n; i++ {
		asked := []authorizationv1.ResourceAttributes{exec(i)}
		if restore {
			asked = append(asked, patch("", "pods", pod(i)))
		}
		if ok, err := allowed(asked); err != nil {
			return nil, err
		} else if !ok {
			return &rabbitmqAccessGap{passing: true, message: fmt.Sprintf(
				"HelmRelease %s/%s does not let the backup driver work with broker %s yet: the number of brokers differs from the one in the application", namespace, cluster, pod(i))}, nil
		}
	}
	return nil, nil
}
