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

package bucketcredentials

import (
	"context"
	"encoding/json"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const ns = "tenant-foo"

var releaseKey = types.NamespacedName{Namespace: ns, Name: "photos-system"}

type releaseOpt func(*helmv2.HelmRelease)

func ready(status metav1.ConditionStatus) releaseOpt {
	return func(hr *helmv2.HelmRelease) {
		hr.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: status, Reason: "Test"}}
	}
}

func release(t *testing.T, users map[string]any, opts ...releaseOpt) *helmv2.HelmRelease {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"bucketName": "photos", "users": users})
	if err != nil {
		t.Fatal(err)
	}
	hr := &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{Name: releaseKey.Name, Namespace: ns},
		Spec:       helmv2.HelmReleaseSpec{Values: &apiextensionsv1.JSON{Raw: raw}},
	}
	ready(metav1.ConditionTrue)(hr)
	for _, opt := range opts {
		opt(hr)
	}
	return hr
}

func cosiSecret(name, uid string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID(uid)},
		Data:       map[string][]byte{bucketInfoKey: []byte("{}")},
	}
}

func renderedSecret(name string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + credentialsSuffix, Namespace: ns}}
}

func newReconciler(t *testing.T, objs ...client.Object) *Reconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&helmv2.HelmRelease{}).Build()
	return &Reconciler{Client: c, Reader: c}
}

func reconcileOnce(t *testing.T, r *Reconciler) *helmv2.HelmRelease {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: releaseKey}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	hr := &helmv2.HelmRelease{}
	if err := r.Get(context.Background(), releaseKey, hr); err != nil {
		t.Fatalf("get release: %v", err)
	}
	return hr
}

func assertForced(t *testing.T, hr *helmv2.HelmRelease, token string) {
	t.Helper()
	for _, key := range []string{fluxmeta.ReconcileRequestAnnotation, fluxmeta.ForceRequestAnnotation} {
		if got := hr.Annotations[key]; got != token {
			t.Errorf("annotation %s = %q, want %q", key, got, token)
		}
	}
}

func assertNotForced(t *testing.T, hr *helmv2.HelmRelease) {
	t.Helper()
	if got, ok := hr.Annotations[fluxmeta.ForceRequestAnnotation]; ok {
		t.Errorf("release forced with %q, want no force request", got)
	}
}

// The install-time race: the release settled before COSI wrote the user's
// Secret, so the lookup rendered nothing and only a forced upgrade renders it.
func TestForcesWhenCOSISecretExistsAndCredentialsSecretDoesNot(t *testing.T) {
	r := newReconciler(t,
		release(t, map[string]any{"web": map[string]any{}}),
		cosiSecret("photos-web", "uid-web"),
	)
	assertForced(t, reconcileOnce(t, r), Token([]string{"web=uid-web"}))
}

func TestLeavesReleaseAloneWhenEveryCredentialsSecretExists(t *testing.T) {
	r := newReconciler(t,
		release(t, map[string]any{"web": map[string]any{}}),
		cosiSecret("photos-web", "uid-web"),
		renderedSecret("photos-web"),
	)
	assertNotForced(t, reconcileOnce(t, r))
}

// Until COSI has granted access a re-render would find nothing either; the
// BucketAccess grant is what brings the reconciler back.
func TestWaitsForTheCOSISecret(t *testing.T) {
	r := newReconciler(t, release(t, map[string]any{"web": map[string]any{}}))
	assertNotForced(t, reconcileOnce(t, r))
}

func TestIgnoresACOSISecretWithoutBucketInfo(t *testing.T) {
	partial := cosiSecret("photos-web", "uid-web")
	partial.Data = nil
	r := newReconciler(t, release(t, map[string]any{"web": map[string]any{}}), partial)
	assertNotForced(t, reconcileOnce(t, r))
}

// A force issued mid-install would only add an upgrade after the install, and
// helm-controller ignores one on a suspended release; the Ready transition
// that ends either state triggers the next reconcile.
func TestWaitsForTheReleaseToSettle(t *testing.T) {
	for name, opt := range map[string]releaseOpt{
		"in progress": ready(metav1.ConditionUnknown),
		"never tried": func(hr *helmv2.HelmRelease) { hr.Status.Conditions = nil },
		"suspended":   func(hr *helmv2.HelmRelease) { hr.Spec.Suspend = true },
	} {
		t.Run(name, func(t *testing.T) {
			r := newReconciler(t,
				release(t, map[string]any{"web": map[string]any{}}, opt),
				cosiSecret("photos-web", "uid-web"),
			)
			assertNotForced(t, reconcileOnce(t, r))
		})
	}
}

// Ready=False is a finished attempt too. A release that failed for an
// unrelated reason still skipped the user, and the forced upgrade is one more
// render, not a second remediation strategy.
func TestForcesAFailedRelease(t *testing.T) {
	r := newReconciler(t,
		release(t, map[string]any{"web": map[string]any{}}, ready(metav1.ConditionFalse)),
		cosiSecret("photos-web", "uid-web"),
	)
	assertForced(t, reconcileOnce(t, r), Token([]string{"web=uid-web"}))
}

// Once helm-controller has handled the force for this exact state, a second
// one would run the same lookup against the same Secret: the cause is
// elsewhere, and repeating the upgrade would only hide it.
func TestDoesNotRepeatAHandledForce(t *testing.T) {
	token := Token([]string{"web=uid-web"})
	hr := release(t, map[string]any{"web": map[string]any{}}, func(hr *helmv2.HelmRelease) {
		hr.Status.LastHandledForceAt = token
	})
	r := newReconciler(t, hr, cosiSecret("photos-web", "uid-web"))
	assertNotForced(t, reconcileOnce(t, r))
}

// A `flux reconcile` or another controller can overwrite requestedAt before
// helm-controller handles the force; the request is issued again.
func TestReissuesAForceThatWasOverwritten(t *testing.T) {
	hr := release(t, map[string]any{"web": map[string]any{}})
	hr.Annotations = map[string]string{
		fluxmeta.ReconcileRequestAnnotation: "manual",
		fluxmeta.ForceRequestAnnotation:     Token([]string{"web=uid-web"}),
	}
	r := newReconciler(t, hr, cosiSecret("photos-web", "uid-web"))
	assertForced(t, reconcileOnce(t, r), Token([]string{"web=uid-web"}))
}

// A BucketAccess granted again writes a new COSI Secret, which earns a forced
// upgrade of its own even though the user is the same.
func TestRegrantedAccessGetsANewForce(t *testing.T) {
	hr := release(t, map[string]any{"web": map[string]any{}}, func(hr *helmv2.HelmRelease) {
		hr.Status.LastHandledForceAt = Token([]string{"web=uid-old"})
	})
	r := newReconciler(t, hr, cosiSecret("photos-web", "uid-new"))
	assertForced(t, reconcileOnce(t, r), Token([]string{"web=uid-new"}))
}

// Only declared users count. The public-read BucketAccess writes a COSI
// Secret too, but the chart renders no credentials Secret for it.
func TestOnlyDeclaredUsersCount(t *testing.T) {
	r := newReconciler(t,
		release(t, map[string]any{"web": map[string]any{}, "ci": map[string]any{}}),
		cosiSecret("photos-web", "uid-web"),
		renderedSecret("photos-web"),
		cosiSecret("photos-ci", "uid-ci"),
		cosiSecret("photos-public-read", "uid-public"),
	)
	assertForced(t, reconcileOnce(t, r), Token([]string{"ci=uid-ci"}))
}

func TestIgnoresReleasesThatAreNotABucketSystemRelease(t *testing.T) {
	hr := release(t, map[string]any{"web": map[string]any{}})
	hr.Spec.Values = &apiextensionsv1.JSON{Raw: []byte(`{"bucketName":"other","users":{"web":{}}}`)}
	r := newReconciler(t, hr, cosiSecret("photos-web", "uid-web"), cosiSecret("other-web", "uid-other"))
	assertNotForced(t, reconcileOnce(t, r))
}

func TestMissingReleaseIsNotAnError(t *testing.T) {
	r := newReconciler(t)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: releaseKey}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
}

func TestTokenIgnoresOrder(t *testing.T) {
	if Token([]string{"a=1", "b=2"}) != Token([]string{"b=2", "a=1"}) {
		t.Fatal("token depends on the order of the pending users")
	}
	if Token([]string{"a=1"}) == Token([]string{"a=2"}) {
		t.Fatal("token does not change with the COSI Secret UID")
	}
}
