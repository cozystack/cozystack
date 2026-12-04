/*
Copyright 2026 The Cozystack Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package bucketcredentials makes sure every Bucket user gets its
// <bucket>-<user>-credentials Secret.
//
// The <bucket>-system chart renders that Secret from a Helm lookup of the
// Secret the COSI sidecar writes for the user's BucketAccess (see
// packages/system/bucket/templates/user-credentials.yaml). The sidecar writes
// it only after the driver has granted access, which is usually after the
// release has been installed, so the install render finds nothing and skips
// the user. helm-controller only upgrades a release when its chart or values
// digest changes, and lookup results are part of neither, so nothing renders
// the Secret afterwards.
//
// This reconciler closes that gap the way tenantlogrouting does for the node
// agents: once the COSI Secret of a declared user exists and the rendered
// Secret does not, it requests one forced upgrade of the release, which re-runs
// the lookup. It does not write the Secret itself, so the chart stays its only
// owner and the shape of the Secret lives in one place.
package bucketcredentials

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cosiv1alpha1 "sigs.k8s.io/container-object-storage-interface-api/apis/objectstorage/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// releaseSuffix is appended to the Bucket application name to get the
	// <bucket>-system release (packages/apps/bucket/templates/helmrelease.yaml).
	releaseSuffix = "-system"

	// bucketInfoKey is the key the COSI sidecar stores the grant under; the
	// chart reads it, so a Secret without it cannot be rendered from.
	bucketInfoKey = "BucketInfo"

	// credentialsSuffix is appended to the COSI Secret name to get the
	// Secret the chart renders.
	credentialsSuffix = "-credentials"
)

// Reconciler requests a forced upgrade of a <bucket>-system release whose
// lookup has a COSI Secret to read but whose credentials Secret is missing.
type Reconciler struct {
	client.Client
	// Reader reads Secrets uncached. The manager's Secret cache is scoped to
	// wildcard replicas, and caching every Secret in the cluster for this
	// check would hold all tenant key material in memory.
	Reader client.Reader
}

// +kubebuilder:rbac:groups=helm.toolkit.fluxcd.io,resources=helmreleases,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=objectstorage.k8s.io,resources=bucketaccesses,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	hr := &helmv2.HelmRelease{}
	if err := r.Get(ctx, req.NamespacedName, hr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	bucket, users, ok := bucketRelease(hr)
	if !ok || len(users) == 0 {
		return ctrl.Result{}, nil
	}
	// helm-controller ignores a force request on a suspended release, and
	// one issued mid-install would only add an upgrade after the install. The
	// Ready transition that ends either state is watched and brings us back.
	if hr.Spec.Suspend || !settled(hr) {
		return ctrl.Result{}, nil
	}

	var pending []string
	for _, user := range users {
		key, err := r.pendingUser(ctx, hr.Namespace, bucket, user)
		if err != nil {
			return ctrl.Result{}, err
		}
		if key != "" {
			pending = append(pending, key)
		}
	}
	if len(pending) == 0 {
		return ctrl.Result{}, nil
	}

	token := Token(pending)
	// One forced upgrade per state is all a re-render can do: it runs the
	// lookup against a COSI Secret that already exists. If the Secret is still
	// missing after it was handled, the cause is not the install-time race and
	// forcing again would only repeat the upgrade.
	if hr.Status.LastHandledForceAt == token {
		logger.Info("credentials Secrets still missing after a forced upgrade", "release", req.String(), "users", pending)
		return ctrl.Result{}, nil
	}
	annotations := hr.GetAnnotations()
	if annotations[fluxmeta.ForceRequestAnnotation] == token && annotations[fluxmeta.ReconcileRequestAnnotation] == token {
		return ctrl.Result{}, nil
	}

	patch := client.MergeFrom(hr.DeepCopy())
	if annotations == nil {
		annotations = map[string]string{}
	}
	// helm-controller runs a forced upgrade when forceAt equals requestedAt and
	// differs from the last one it handled; the token serves as both.
	annotations[fluxmeta.ReconcileRequestAnnotation] = token
	annotations[fluxmeta.ForceRequestAnnotation] = token
	hr.SetAnnotations(annotations)
	if err := r.Patch(ctx, hr, patch); err != nil {
		return ctrl.Result{}, err
	}
	logger.Info("bucket users have COSI credentials but no credentials Secret, forcing an upgrade", "release", req.String(), "users", pending, "token", token)
	return ctrl.Result{}, nil
}

// pendingUser returns a key identifying the user's COSI Secret when that
// Secret can be rendered from but the credentials Secret has not been, and ""
// otherwise. The names are the ones the chart's lookup uses.
func (r *Reconciler) pendingUser(ctx context.Context, namespace, bucket, user string) (string, error) {
	name := bucket + "-" + user
	cosi := &corev1.Secret{}
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, cosi); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if _, ok := cosi.Data[bucketInfoKey]; !ok {
		return "", nil
	}
	rendered := &metav1.PartialObjectMetadata{}
	rendered.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name + credentialsSuffix}, rendered)
	switch {
	case err == nil:
		return "", nil
	case apierrors.IsNotFound(err):
		// The COSI Secret's UID is part of the key, so a BucketAccess that is
		// granted again gets a forced upgrade of its own.
		return user + "=" + string(cosi.UID), nil
	default:
		return "", err
	}
}

// Token hashes the pending users into the value of the force request, so it
// changes exactly when a different set of users is waiting.
func Token(pending []string) string {
	sorted := append([]string(nil), pending...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return "bucket-credentials-" + hex.EncodeToString(sum[:8])
}

// bucketRelease reports whether hr is the <bucket>-system release of a Bucket
// application and returns the bucket name and the declared users, sorted.
func bucketRelease(hr *helmv2.HelmRelease) (string, []string, bool) {
	values := hr.GetValues()
	bucket, _ := values["bucketName"].(string)
	if bucket == "" || hr.Name != bucket+releaseSuffix {
		return "", nil, false
	}
	declared, _ := values["users"].(map[string]any)
	users := make([]string, 0, len(declared))
	for user := range declared {
		users = append(users, user)
	}
	sort.Strings(users)
	return bucket, users, true
}

// settled reports whether helm-controller has finished its current attempt.
func settled(hr *helmv2.HelmRelease) bool {
	ready := apimeta.FindStatusCondition(hr.Status.Conditions, fluxmeta.ReadyCondition)
	return ready != nil && ready.Status != metav1.ConditionUnknown
}

func readyStatus(o client.Object) metav1.ConditionStatus {
	hr, ok := o.(*helmv2.HelmRelease)
	if !ok {
		return ""
	}
	if ready := apimeta.FindStatusCondition(hr.Status.Conditions, fluxmeta.ReadyCondition); ready != nil {
		return ready.Status
	}
	return ""
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	isBucketRelease := func(o client.Object) bool {
		hr, ok := o.(*helmv2.HelmRelease)
		if !ok {
			return false
		}
		_, _, ok = bucketRelease(hr)
		return ok
	}
	// Create covers the releases that are already broken when the controller
	// starts. Updates matter only when an attempt ends, and when the values
	// change, which is where a new user comes from.
	releaseEvents := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return isBucketRelease(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !isBucketRelease(e.ObjectNew) {
				return false
			}
			return readyStatus(e.ObjectOld) != readyStatus(e.ObjectNew) ||
				e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration()
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	// The sidecar sets status.accessGranted after it has written the Secret,
	// so the update that grants access is the moment the lookup can succeed.
	toRelease := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		ba, ok := o.(*cosiv1alpha1.BucketAccess)
		if !ok || ba.Spec.BucketClaimName == "" || !ba.Status.AccessGranted {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{
			Namespace: ba.Namespace,
			Name:      ba.Spec.BucketClaimName + releaseSuffix,
		}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("bucketcredentials-controller").
		For(&helmv2.HelmRelease{}, builder.WithPredicates(releaseEvents)).
		Watches(&cosiv1alpha1.BucketAccess{}, toRelease).
		Complete(r)
}
