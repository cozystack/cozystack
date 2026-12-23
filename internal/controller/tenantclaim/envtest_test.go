//go:build envtest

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

package tenantclaim

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
)

// TestEnvtest_TenantClaim runs both reconcilers against a real apiserver:
// generateName is resolved by the server, the CRDs' CEL rules apply, and the
// watches have to carry a claim from Pending to Bound and an allocation from
// Bound to deleted without a resync.
func TestEnvtest_TenantClaim(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS, as make test-controllers-envtest does")
	}
	crdDir := os.Getenv("HELMRELEASE_CRD_DIR")
	if crdDir == "" {
		t.Skip("set HELMRELEASE_CRD_DIR to the dir with the HelmRelease CRD")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:        []string{"../../../packages/system/cozystack-controller/definitions", crdDir},
		ErrorIfCRDPathMissing:    true,
		ControlPlaneStartTimeout: 2 * time.Minute,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	s := testScheme(t)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Reconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Scheme: s, SecretCache: mgr.GetCache()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	if err := (&AllocationReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"tenant-root", "tenant-acme"} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}

	poll := func(what string, cond func() (bool, error)) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(context.Context) (bool, error) { return cond() }); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	// The chain above the tenant under test: tenant-root's context comes from
	// the Secret cozystack-basics writes, acme is bound statically like a
	// migrated tenant, and each passes its context down through its allocation.
	if err := c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-root", Name: valuesSecret},
		StringData: map[string]string{"values.yaml": "_cluster:\n  root-host: example.org\n_namespace:\n  host: example.org\n  etcd: tenant-root\n  ingress: tenant-root\n"}}); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []*internalv1alpha1.TenantClaim{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-root", Name: "root"}, Spec: internalv1alpha1.TenantClaimSpec{AllocationName: "tenant-root"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-root", Name: "acme"}, Spec: internalv1alpha1.TenantClaimSpec{AllocationName: "tenant-acme", Values: raw(t, map[string]any{"monitoring": true})}},
	} {
		if err := c.Create(ctx, parent); err != nil {
			t.Fatal(err)
		}
	}

	claimObj := &internalv1alpha1.TenantClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme", Name: "dev-team-2"}}
	claimObj.Spec.Values = raw(t, map[string]any{"monitoring": true, "modules": map[string]any{"monitoring": map[string]any{"x": 1}}})
	if err := c.Create(ctx, claimObj); err != nil {
		t.Fatal(err)
	}

	var allocation string
	poll("claim bound", func() (bool, error) {
		got := &internalv1alpha1.TenantClaim{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(claimObj), got); err != nil {
			return false, err
		}
		allocation = got.Status.Namespace
		return got.Status.Phase == internalv1alpha1.TenantClaimBound, nil
	})
	if suffix, ok := strings.CutPrefix(allocation, "tenant-acme-"); !ok || strings.Contains(suffix, "-") {
		t.Fatalf("allocated %q", allocation)
	}

	hr := &helmv2.HelmRelease{}
	poll("tenant release", func() (bool, error) {
		err := c.Get(ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "tenant-dev-team-2"}, hr)
		return err == nil, client.IgnoreNotFound(err)
	})
	if hr.Labels[internalv1alpha1.TenantNamespaceLabel] != allocation {
		t.Fatalf("tenant release labels %v", hr.Labels)
	}
	// envtest runs no helm-controller: the tenant release is marked
	// installed here, which is what the module releases wait for.
	hr.Status.History = helmv2.Snapshots{{Name: hr.Name, Namespace: hr.Namespace, Version: 1, Status: "deployed", ChartName: "tenant", ChartVersion: "0.0.0", ConfigDigest: "sha256:0", FirstDeployed: metav1.Now(), LastDeployed: metav1.Now()}}
	if err := c.Status().Update(ctx, hr); err != nil {
		t.Fatal(err)
	}

	contextOf := func(name string) *internalv1alpha1.TenantContext {
		a := &internalv1alpha1.TenantAllocation{}
		if err := c.Get(ctx, client.ObjectKey{Name: name}, a); err != nil {
			return nil
		}
		return a.Status.Context
	}
	poll("context inherited down the chain", func() (bool, error) {
		tc := contextOf(allocation)
		return tc != nil && tc.Host == "dev-team-2.acme.example.org" && tc.Monitoring == allocation && tc.Etcd == "tenant-root" && tc.Ingress == "tenant-root", nil
	})

	// A change up the chain reaches the child without a resync.
	acme := &internalv1alpha1.TenantClaim{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "tenant-root", Name: "acme"}, acme); err != nil {
		t.Fatal(err)
	}
	acme.Spec.Values = raw(t, map[string]any{"monitoring": true, "host": "acme.example.net"})
	if err := c.Update(ctx, acme); err != nil {
		t.Fatal(err)
	}
	poll("a parent's new host handed down", func() (bool, error) {
		tc := contextOf(allocation)
		return tc != nil && tc.Host == "dev-team-2.acme.example.net", nil
	})

	// The controller creates the namespace and its values Secret, with
	// _cluster from the parent's; the module release appears with its
	// values from the first render.
	poll("namespace with its context", func() (bool, error) {
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, client.ObjectKey{Name: allocation}, ns); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return ns.Labels["namespace.cozystack.io/host"] == "dev-team-2.acme.example.net" && ns.Labels["tenant.cozystack.io/tenant-acme"] == "", nil
	})
	poll("values Secret", func() (bool, error) {
		sec := &corev1.Secret{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: allocation, Name: valuesSecret}, sec); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		v := string(sec.Data[valuesKey])
		return strings.Contains(v, "root-host: example.org") && strings.Contains(v, "monitoring: "+allocation), nil
	})
	// A change of the parent's _cluster reaches the child's Secret.
	rootSecret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "tenant-root", Name: valuesSecret}, rootSecret); err != nil {
		t.Fatal(err)
	}
	rootSecret.Data[valuesKey] = []byte("_cluster:\n  root-host: example.com\n_namespace:\n  host: example.org\n  etcd: tenant-root\n  ingress: tenant-root\n")
	if err := c.Update(ctx, rootSecret); err != nil {
		t.Fatal(err)
	}
	poll("parent _cluster handed down two levels", func() (bool, error) {
		sec := &corev1.Secret{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: allocation, Name: valuesSecret}, sec); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return strings.Contains(string(sec.Data[valuesKey]), "root-host: example.com"), nil
	})
	poll("monitoring release", func() (bool, error) {
		mon := &helmv2.HelmRelease{}
		err := c.Get(ctx, client.ObjectKey{Namespace: allocation, Name: "monitoring"}, mon)
		if err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return mon.Spec.Values != nil && strings.Contains(string(mon.Spec.Values.Raw), `"x":1`), nil
	})

	// allocationName cannot be moved once set.
	got := &internalv1alpha1.TenantClaim{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(claimObj), got); err != nil {
		t.Fatal(err)
	}
	got.Spec.AllocationName = "tenant-acme-other"
	if err := c.Update(ctx, got); !apierrors.IsInvalid(err) {
		t.Fatalf("moving allocationName: want Invalid, got %v", err)
	}

	// Deleting the claim tears the tenant down: the module and tenant
	// releases go, then the namespace. envtest runs no namespace controller,
	// so the namespace stays Terminating until it is finalized here, and the
	// claim says that is what it waits for.
	if err := c.Delete(ctx, claimObj); err != nil {
		t.Fatal(err)
	}
	poll("teardown reaches the namespace", func() (bool, error) {
		got := &internalv1alpha1.TenantClaim{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(claimObj), got); err != nil {
			return false, err
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, ConditionDeleting)
		return cond != nil && cond.Reason == "DeletingNamespace", nil
	})
	for _, name := range []string{"monitoring", "info"} {
		if err := c.Get(ctx, client.ObjectKey{Namespace: allocation, Name: name}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
			t.Fatalf("module release %s outlived its step: %v", name, err)
		}
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "tenant-acme", Name: "tenant-dev-team-2"}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("tenant release outlived its step: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: allocation}, &internalv1alpha1.TenantAllocation{}); err != nil {
		t.Fatalf("allocation collected before the teardown finished: %v", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	terminating, err := cs.CoreV1().Namespaces().Get(ctx, allocation, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	terminating.Spec.Finalizers = nil
	if _, err := cs.CoreV1().Namespaces().Finalize(ctx, terminating, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	poll("allocation collected", func() (bool, error) {
		err := c.Get(ctx, client.ObjectKey{Name: allocation}, &internalv1alpha1.TenantAllocation{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})

	// An allocation left behind by a crash (its claim never existed) is
	// collected as well.
	stray := &internalv1alpha1.TenantAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-zzzzz"},
		Spec:       internalv1alpha1.TenantAllocationSpec{Parent: "tenant-acme", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-acme", Name: "never", UID: "nope"}},
	}
	if err := c.Create(ctx, stray); err != nil {
		t.Fatal(err)
	}
	poll("stray allocation collected", func() (bool, error) {
		err := c.Get(ctx, client.ObjectKey{Name: stray.Name}, &internalv1alpha1.TenantAllocation{})
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
}
