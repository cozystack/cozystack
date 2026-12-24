// SPDX-License-Identifier: Apache-2.0

package tenantmodule

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
)

const (
	ownNamespace   = "tenant-own"
	otherNamespace = "tenant-other"
)

// readsOnlyOwnNamespace mirrors a tenant ServiceAccount: the cluster-wide grant
// lets list and watch through everywhere, get is bound only in its own tenant.
func readsOnlyOwnNamespace(t *testing.T) authorizer.Authorizer {
	t.Helper()
	return authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
		if a.GetResource() != "tenantmodules" || a.GetAPIGroup() != corev1alpha1.GroupName {
			t.Errorf("authorized unexpected resource %s.%s", a.GetResource(), a.GetAPIGroup())
		}
		if a.GetVerb() == "get" && a.GetNamespace() == ownNamespace {
			return authorizer.DecisionAllow, "", nil
		}
		return authorizer.DecisionNoOpinion, "", nil
	})
}

func moduleRelease(namespace, name string) *helmv2.HelmRelease {
	return &helmv2.HelmRelease{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{TenantModuleLabelKey: TenantModuleLabelValue},
		},
	}
}

func newAccessREST(t *testing.T, objs ...client.Object) *REST {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatalf("add helmv2 to scheme: %v", err)
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return NewREST(fc, fc, readsOnlyOwnNamespace(t))
}

func tenantContext(namespace string) context.Context {
	ctx := request.WithUser(context.Background(), &user.DefaultInfo{Name: "system:serviceaccount:tenant-own:tenant-own"})
	return request.WithNamespace(ctx, namespace)
}

func TestList_ClusterScopeReturnsOnlyReadableNamespaces(t *testing.T) {
	r := newAccessREST(t, moduleRelease(ownNamespace, "etcd"), moduleRelease(otherNamespace, "monitoring"))

	obj, err := r.List(tenantContext(metav1.NamespaceAll), &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	items := obj.(*corev1alpha1.TenantModuleList).Items
	if len(items) != 1 || items[0].Namespace != ownNamespace || items[0].Name != "etcd" {
		t.Fatalf("expected only %s/etcd, got %+v", ownNamespace, items)
	}
}

func TestList_NamespaceScope(t *testing.T) {
	r := newAccessREST(t, moduleRelease(ownNamespace, "etcd"), moduleRelease(otherNamespace, "monitoring"))

	obj, err := r.List(tenantContext(ownNamespace), &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatalf("List in own namespace returned error: %v", err)
	}
	if items := obj.(*corev1alpha1.TenantModuleList).Items; len(items) != 1 {
		t.Fatalf("expected one module in own namespace, got %+v", items)
	}

	_, err = r.List(tenantContext(otherNamespace), &metainternalversion.ListOptions{})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("List in another tenant's namespace: expected Forbidden, got %v", err)
	}
}

func TestWatch_ClusterScopeDropsUnreadableNamespaces(t *testing.T) {
	r := newAccessREST(t)
	ctx, cancel := context.WithCancel(tenantContext(metav1.NamespaceAll))
	defer cancel()

	w, err := r.Watch(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatalf("Watch returned error: %v", err)
	}
	defer w.Stop()

	// The fake watch delivers events in creation order, so the module from the
	// readable namespace arriving after the other one proves the first was dropped.
	for _, hr := range []*helmv2.HelmRelease{moduleRelease(otherNamespace, "monitoring"), moduleRelease(ownNamespace, "etcd")} {
		if err := r.c.Create(ctx, hr); err != nil {
			t.Fatalf("create HelmRelease: %v", err)
		}
	}

	evs := collectEvents(t, w, 2, time.Second)
	if len(evs) != 1 {
		t.Fatalf("expected one event, got %d: %+v", len(evs), evs)
	}
	if m := evs[0].Object.(*corev1alpha1.TenantModule); m.Namespace != ownNamespace {
		t.Fatalf("expected the event from %s, got %s/%s", ownNamespace, m.Namespace, m.Name)
	}
}

func TestWatch_OtherNamespaceIsForbidden(t *testing.T) {
	r := newAccessREST(t)

	_, err := r.Watch(tenantContext(otherNamespace), &metainternalversion.ListOptions{})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("expected Forbidden, got %v", err)
	}
}

// failingForOtherNamespace allows every read except in otherNamespace, where
// the authorizer itself fails, as an unreachable authorization webhook would.
func failingForOtherNamespace(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
	if a.GetNamespace() == otherNamespace {
		return authorizer.DecisionNoOpinion, "", errors.New("webhook unavailable")
	}
	return authorizer.DecisionAllow, "", nil
}

func newFailingREST(t *testing.T, objs ...client.Object) *REST {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := helmv2.AddToScheme(scheme); err != nil {
		t.Fatalf("add helmv2 to scheme: %v", err)
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	return NewREST(fc, fc, authorizer.AuthorizerFunc(failingForOtherNamespace))
}

func assertGenericInternalError(t *testing.T, status metav1.Status) {
	t.Helper()
	if status.Code != 500 {
		t.Fatalf("expected an internal error status, got %#v", status)
	}
	if strings.Contains(status.Message, otherNamespace) {
		t.Fatalf("error names a namespace the caller cannot read: %q", status.Message)
	}
}

func TestList_AuthorizerErrorFailsTheList(t *testing.T) {
	r := newFailingREST(t, moduleRelease(ownNamespace, "etcd"), moduleRelease(otherNamespace, "monitoring"))

	obj, err := r.List(tenantContext(metav1.NamespaceAll), &metainternalversion.ListOptions{})
	var statusErr *apierrors.StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected a status error instead of a partial list, got %v (%+v)", err, obj)
	}
	assertGenericInternalError(t, statusErr.ErrStatus)
}

func TestWatch_AuthorizerErrorEndsWatchWithError(t *testing.T) {
	r := newFailingREST(t)
	ctx, cancel := context.WithCancel(tenantContext(metav1.NamespaceAll))
	defer cancel()

	w, err := r.Watch(ctx, &metainternalversion.ListOptions{})
	if err != nil {
		t.Fatalf("Watch returned error: %v", err)
	}
	defer w.Stop()

	if err := r.c.Create(ctx, moduleRelease(otherNamespace, "monitoring")); err != nil {
		t.Fatalf("create HelmRelease: %v", err)
	}

	select {
	case ev, ok := <-w.ResultChan():
		if !ok || ev.Type != watch.Error {
			t.Fatalf("expected an ERROR event, got %+v (open=%v)", ev, ok)
		}
		status, isStatus := ev.Object.(*metav1.Status)
		if !isStatus {
			t.Fatalf("expected a Status object, got %#v", ev.Object)
		}
		assertGenericInternalError(t, *status)
	case <-time.After(time.Second):
		t.Fatal("no event within 1s")
	}

	select {
	case ev, ok := <-w.ResultChan():
		if ok {
			t.Fatalf("expected the watch to close after the ERROR event, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("watch still open 1s after the ERROR event")
	}
}
