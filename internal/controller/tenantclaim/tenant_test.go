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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
)

func moduleByKey(t *testing.T, key string) Module {
	t.Helper()
	for _, m := range Modules {
		if m.Key == key {
			return m
		}
	}
	t.Fatalf("no module %s", key)
	return Module{}
}

// Each module release is rendered as the tenant chart rendered it before the
// modules moved here.
func TestModuleReleasesKeepTheirChartShape(t *testing.T) {
	cases := []struct {
		key, chart   string
		vmo, retry   bool
		timeout      time.Duration
		poller       bool
		valuesAbsent bool
	}{
		{key: "etcd", chart: "cozystack-etcd-application-default-etcd", vmo: true, retry: true, timeout: 30 * time.Minute},
		{key: "ingress", chart: "cozystack-ingress-application-default-ingress", vmo: true, timeout: 10 * time.Minute},
		{key: "info", chart: "cozystack-info-application-default-info", timeout: 10 * time.Minute},
		{key: "monitoring", chart: "cozystack-monitoring-application-default-monitoring", vmo: true, retry: true, timeout: 10 * time.Minute},
		{key: "seaweedfs", chart: "cozystack-seaweedfs-application-default-seaweedfs", retry: true, timeout: 10 * time.Minute},
		{key: "gateway", chart: "cozystack-gateway-application-default-gateway", retry: true, timeout: 10 * time.Minute, poller: true},
		{key: "computeplane", chart: "cozystack-computeplane-application-kubevirt-computeplane", timeout: 10 * time.Minute},
	}
	if len(cases) != len(Modules) {
		t.Fatalf("%d modules, %d cases", len(Modules), len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			hr := &helmv2.HelmRelease{}
			applyModuleRelease(hr, moduleByKey(t, tc.key), "tenant-x", nil)
			if hr.Spec.ChartRef.Name != tc.chart || hr.Spec.ChartRef.Namespace != "cozy-system" || hr.Spec.ChartRef.Kind != "ExternalArtifact" {
				t.Fatalf("chartRef %+v", hr.Spec.ChartRef)
			}
			if got := len(hr.Spec.DependsOn) == 1 && hr.Spec.DependsOn[0].Name == "victoria-metrics-operator" && hr.Spec.DependsOn[0].Namespace == "cozy-victoria-metrics-operator"; got != tc.vmo {
				t.Fatalf("dependsOn %+v", hr.Spec.DependsOn)
			}
			if !tc.vmo && len(hr.Spec.DependsOn) != 0 {
				t.Fatalf("dependsOn %+v", hr.Spec.DependsOn)
			}
			if hr.Spec.Timeout.Duration != tc.timeout || hr.Spec.Interval.Duration != 5*time.Minute {
				t.Fatalf("timeout %v interval %v", hr.Spec.Timeout, hr.Spec.Interval)
			}
			if hr.Spec.Install.Remediation.Retries != -1 || hr.Spec.Upgrade.Remediation.Retries != -1 {
				t.Fatal("remediation retries are not -1")
			}
			retry := hr.Spec.Install.Strategy != nil && hr.Spec.Install.Strategy.Name == "RetryOnFailure" &&
				hr.Spec.Upgrade.Strategy != nil && hr.Spec.Upgrade.Strategy.Name == "RetryOnFailure"
			if retry != tc.retry {
				t.Fatalf("RetryOnFailure %v, want %v", retry, tc.retry)
			}
			// No release forces an upgrade: a forced upgrade recreates what
			// a three-way merge would patch.
			if hr.Spec.Upgrade.Force {
				t.Fatal("upgrade.force set")
			}
			poller := hr.Spec.WaitStrategy != nil && hr.Spec.WaitStrategy.Name == helmv2.WaitStrategyPoller &&
				len(hr.Spec.HealthCheckExprs) == 1 && hr.Spec.HealthCheckExprs[0].Kind == "TenantGateway" && hr.Spec.HealthCheckExprs[0].Current == "true"
			if poller != tc.poller {
				t.Fatalf("wait strategy %+v exprs %+v", hr.Spec.WaitStrategy, hr.Spec.HealthCheckExprs)
			}
			if len(hr.Spec.ValuesFrom) != 1 || hr.Spec.ValuesFrom[0].Name != valuesSecret || hr.Spec.Values != nil {
				t.Fatalf("values %+v from %+v", hr.Spec.Values, hr.Spec.ValuesFrom)
			}
			if hr.Labels[shardLabel] != "tenants" || hr.Labels[TenantModuleLabel] != "true" || hr.Labels[appNameLabel] != tc.key {
				t.Fatalf("labels %v", hr.Labels)
			}
		})
	}
}

// Gateway values come from the tenant's own fields, render only when set,
// and refuse a key that is not a Gateway API annotation key.
func TestGatewayValues(t *testing.T) {
	gw := moduleByKey(t, "gateway")
	if v, err := (tenantValues{"gateway": true}).moduleValues(gw); err != nil || v != nil {
		t.Fatalf("values without a class or options: %v %v", v, err)
	}
	v, err := (tenantValues{
		"gatewayClass": "cilium-edge",
		"tlsOptions":   map[string]any{"gateway.cozystack.io/min-version": "1.3", "plain": true},
		"modules":      map[string]any{"gateway": map[string]any{"gatewayClassName": "stale", "extra": "kept"}},
	}).moduleValues(gw)
	if err != nil {
		t.Fatal(err)
	}
	got := decode(t, v)
	opts, _ := got["tlsOptions"].(map[string]any)
	if got["gatewayClassName"] != "cilium-edge" || got["extra"] != "kept" || opts["plain"] != "true" || opts["gateway.cozystack.io/min-version"] != "1.3" {
		t.Fatalf("gateway values %v", got)
	}
	if _, err := (tenantValues{"tlsOptions": map[string]any{"bad key": "x"}}).moduleValues(gw); err == nil {
		t.Fatal("a bad tlsOptions key was accepted")
	}
}

// SeaweedFS keeps the values on its release (migration 57 pins
// master.volumeSizeLimitMB there), and renders none when the tenant has none.
func TestModuleValuesArePassedVerbatim(t *testing.T) {
	sw := moduleByKey(t, "seaweedfs")
	if v, _ := (tenantValues{"seaweedfs": true}).moduleValues(sw); v != nil {
		t.Fatalf("values rendered with none set: %s", v.Raw)
	}
	v, _ := (tenantValues{"seaweedfs": true, "modules": map[string]any{"seaweedfs": map[string]any{"master": map[string]any{"volumeSizeLimitMB": 30000}}}}).moduleValues(sw)
	if got := decode(t, v)["master"].(map[string]any)["volumeSizeLimitMB"]; got != float64(30000) {
		t.Fatalf("volumeSizeLimitMB %v", got)
	}
}

// installTenant marks the tenant release installed, as helm-controller
// would, and reconciles the claim again.
func (e *env) installTenant(ns, name string) {
	e.t.Helper()
	e.reconcile(ns, name)
	hr := e.release(ns, ReleaseName(name))
	hr.Status.History = helmv2.Snapshots{{Status: "deployed"}}
	if err := e.c.Status().Update(e.ctx, hr); err != nil {
		e.t.Fatal(err)
	}
	e.reconcile(ns, name)
}

// setReady gives a release a Ready condition, as helm-controller would.
func (e *env) setReady(ns, name string, status metav1.ConditionStatus, reason string) *helmv2.HelmRelease {
	e.t.Helper()
	hr := e.release(ns, name)
	hr.Status.History = helmv2.Snapshots{{Status: "deployed"}}
	meta.SetStatusCondition(&hr.Status.Conditions, metav1.Condition{Type: "Ready", Status: status, Reason: reason, Message: "helm says something long", ObservedGeneration: hr.Generation})
	if err := e.c.Status().Update(e.ctx, hr); err != nil {
		e.t.Fatal(err)
	}
	return hr
}

func boundClaim(values map[string]any) *internalv1alpha1.TenantClaim {
	c := claim("tenant-acme", "dev", "uid-1", values)
	c.Spec.AllocationName = "tenant-acme-dev"
	return c
}

// The controller creates the tenant namespace with the labels its context
// decides and the cozystack-values Secret its releases read.
func TestNamespaceAndValuesSecretAreCreated(t *testing.T) {
	e := newEnv(t, boundClaim(map[string]any{
		"monitoring": true, "tracingCentral": true, "etcd": true,
		"gpu": map[string]any{"vgpu": true}, "allowedSchedulingClasses": []any{"a", "b"},
	}), &internalv1alpha1.TenantAllocation{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme", Labels: map[string]string{fixtureLabel: "true"}},
		Spec:   internalv1alpha1.TenantAllocationSpec{Parent: "tenant-root", ClaimRef: internalv1alpha1.TenantClaimReference{Namespace: "tenant-root", Name: "acme"}},
		Status: internalv1alpha1.TenantAllocationStatus{Context: &internalv1alpha1.TenantContext{Host: "acme.example.org", Etcd: "tenant-root", Ingress: "tenant-root", Monitoring: "tenant-acme", SeaweedFS: "tenant-root", VGPU: true}}})
	e.reconcile("tenant-acme", "dev")

	ns := &corev1.Namespace{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, ns); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"tenant.cozystack.io/tenant-root":            "",
		"tenant.cozystack.io/tenant-acme":            "",
		"tenant.cozystack.io/tenant-acme-dev":        "",
		"namespace.cozystack.io/etcd":                "tenant-acme-dev",
		"namespace.cozystack.io/ingress":             "tenant-root",
		"namespace.cozystack.io/gateway":             "",
		"namespace.cozystack.io/monitoring":          "tenant-acme-dev",
		"namespace.cozystack.io/seaweedfs":           "tenant-root",
		"namespace.cozystack.io/host":                "dev.acme.example.org",
		"namespace.cozystack.io/vgpu":                "true",
		"alpha.kubevirt.io/auto-memory-limits-ratio": "1.0",
		// The namespace-delete admission policy names the Tenant by these.
		internalv1alpha1.TenantClaimNamespaceLabel: "tenant-acme",
		internalv1alpha1.TenantClaimNameLabel:      "dev",
	}
	for k, v := range want {
		if got, ok := ns.Labels[k]; !ok || got != v {
			t.Errorf("label %s = %q, want %q", k, got, v)
		}
	}
	if ns.Annotations[allowedSchedulingClassAnno] != "a,b" {
		t.Errorf("allowed classes %q", ns.Annotations[allowedSchedulingClassAnno])
	}
	if len(ns.OwnerReferences) != 1 || ns.OwnerReferences[0].Name != "tenant-acme" || ns.OwnerReferences[0].UID != "tenant-acme-uid" || !*ns.OwnerReferences[0].Controller {
		t.Errorf("owners %+v", ns.OwnerReferences)
	}

	secret := &corev1.Secret{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: valuesSecret}, secret); err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(secret.Data[valuesKey], &values); err != nil {
		t.Fatal(err)
	}
	n := values["_namespace"].(map[string]any)
	if values["_cluster"].(map[string]any)["root-host"] != "example.org" || n["etcd"] != "tenant-acme-dev" || n["tracingCentral"] != true || n["vgpu"] != true || n["host"] != "dev.acme.example.org" {
		t.Fatalf("values %v", values)
	}
	if secret.Labels[fluxWatchLabel] != "Enabled" {
		t.Fatalf("labels %v", secret.Labels)
	}
}

// A namespace and Secret the tenant chart rendered are taken over in place:
// same object, foreign labels kept, and a Secret whose content already says
// the same is not rewritten.
func TestNamespaceAndValuesSecretAreAdopted(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-acme-dev", UID: "ns-uid",
		Labels:      map[string]string{"app.kubernetes.io/managed-by": "Helm", schedulingClassLabel: "old", "kubernetes.io/metadata.name": "tenant-acme-dev"},
		Annotations: map[string]string{"helm.sh/resource-policy": "keep", allowedSchedulingClassAnno: "old"}}}
	// What the chart wrote, in its own formatting.
	chartYAML := "_cluster:\n  root-host: example.org\n_namespace:\n  etcd: \"tenant-root\"\n  ingress: \"tenant-root\"\n  gateway: \"\"\n  monitoring: \"tenant-acme\"\n  seaweedfs: \"tenant-root\"\n  host: \"dev.acme.example.org\"\n"
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-dev", Name: valuesSecret, UID: "secret-uid", ResourceVersion: "",
		Labels: map[string]string{fluxWatchLabel: "Enabled"}, Annotations: map[string]string{"meta.helm.sh/release-name": "tenant-dev"}},
		Data: map[string][]byte{valuesKey: []byte(chartYAML)}}
	e := newEnv(t, boundClaim(nil), ns, secret)
	e.reconcile("tenant-acme", "dev")

	got := &corev1.Namespace{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: "tenant-acme-dev"}, got); err != nil {
		t.Fatal(err)
	}
	if got.UID != "ns-uid" || got.Labels["app.kubernetes.io/managed-by"] != "Helm" || got.Annotations["helm.sh/resource-policy"] != "keep" {
		t.Fatalf("namespace not taken over in place: %+v", got.ObjectMeta)
	}
	if _, set := got.Labels[schedulingClassLabel]; set {
		t.Fatal("a scheduling class the context no longer has was left on the namespace")
	}
	if _, set := got.Annotations[allowedSchedulingClassAnno]; set {
		t.Fatal("allowed classes the context no longer has were left on the namespace")
	}
	gotSecret := &corev1.Secret{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: valuesSecret}, gotSecret); err != nil {
		t.Fatal(err)
	}
	if string(gotSecret.Data[valuesKey]) != chartYAML {
		t.Fatalf("a Secret that already said the same was rewritten:\n%s", gotSecret.Data[valuesKey])
	}

	// A parent whose _cluster changes passes it on.
	parent := &corev1.Secret{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme", Name: valuesSecret}, parent); err != nil {
		t.Fatal(err)
	}
	parent.Data[valuesKey] = []byte("_cluster:\n  root-host: example.net\n")
	if err := e.c.Update(e.ctx, parent); err != nil {
		t.Fatal(err)
	}
	e.reconcile("tenant-acme", "dev")
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: valuesSecret}, gotSecret); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gotSecret.Data[valuesKey]), "example.net") || gotSecret.Annotations["meta.helm.sh/release-name"] != "tenant-dev" {
		t.Fatalf("parent _cluster not passed on: %s", gotSecret.Data[valuesKey])
	}
	if reqs := e.r.valuesSecretToClaims(e.ctx, parent); len(reqs) == 0 {
		t.Fatal("a parent values Secret change does not bring its children back")
	}
}

// All modules are rendered from one write, info always, and a module turned
// off loses its release.
func TestAllModulesFromOneWrite(t *testing.T) {
	e := newEnv(t, boundClaim(map[string]any{"etcd": true, "ingress": true, "monitoring": true, "seaweedfs": true, "gateway": true}))
	// Nothing is created before the tenant release has installed: modules
	// use what it renders.
	if res := e.reconcile("tenant-acme", "dev"); res.RequeueAfter == 0 {
		t.Fatal("modules waiting for the tenant release are not looked at again")
	}
	if exists(e, &helmv2.HelmRelease{}, "tenant-acme-dev", "info") {
		t.Fatal("a module release was created before the tenant release installed")
	}
	e.installTenant("tenant-acme", "dev")
	for _, name := range []string{"etcd", "ingress", "info", "monitoring", "seaweedfs", "gateway"} {
		hr := e.release("tenant-acme-dev", name)
		if hr.Labels[ModuleOwnerLabel] != "tenant-acme-dev" {
			t.Fatalf("%s labels %v", name, hr.Labels)
		}
	}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: "computeplane"}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("computeplane rendered while off: %v", err)
	}
	cur := e.getClaim("tenant-acme", "dev")
	cur.Spec.Values = raw(t, map[string]any{"ingress": true})
	if err := e.c.Update(e.ctx, cur); err != nil {
		t.Fatal(err)
	}
	e.reconcile("tenant-acme", "dev")
	for _, name := range []string{"etcd", "monitoring", "seaweedfs", "gateway"} {
		if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: name}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s not removed: %v", name, err)
		}
	}
	e.release("tenant-acme-dev", "ingress")
	e.release("tenant-acme-dev", "info")
}

// ComputePlane without its package is reported on the claim, not rendered
// into a release that would wait for an artifact forever.
func TestComputePlaneNeedsItsPackage(t *testing.T) {
	e := newEnv(t, boundClaim(map[string]any{"computeplane": true}))
	e.installTenant("tenant-acme", "dev")
	if res := e.reconcile("tenant-acme", "dev"); res.RequeueAfter == 0 {
		t.Fatal("a module that cannot render is not looked at again")
	}
	if err := e.c.Get(e.ctx, client.ObjectKey{Namespace: "tenant-acme-dev", Name: "computeplane"}, &helmv2.HelmRelease{}); !apierrors.IsNotFound(err) {
		t.Fatalf("computeplane rendered without its package: %v", err)
	}
	c := meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, ConditionModules)
	if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "cozystack.computeplane-application") {
		t.Fatalf("condition %+v", c)
	}

	if err := e.c.Create(e.ctx, &cozyv1alpha1.Package{ObjectMeta: metav1.ObjectMeta{Name: "cozystack.computeplane-application"}}); err != nil {
		t.Fatal(err)
	}
	e.reconcile("tenant-acme", "dev")
	e.setReady("tenant-acme-dev", "computeplane", metav1.ConditionTrue, "UpgradeSucceeded")
	e.setReady("tenant-acme-dev", "info", metav1.ConditionTrue, "InstallSucceeded")
	e.reconcile("tenant-acme", "dev")
	c = meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, ConditionModules)
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v", c)
	}
}

// Module settings cannot set platform keys, also in a claim that did not come
// through the API: the module is not rendered and not retried, and the claim
// names the key.
func TestModuleSettingsCannotSetPlatformKeys(t *testing.T) {
	settings := map[string]map[string]any{
		"ingress": {"_cluster": map[string]any{"expose-ingress": "tenant-acme-dev", "expose-external-ips": "203.0.113.10"}},
		"gateway": {"_cluster": map[string]any{"gateway-attached-namespaces": "tenant-other"}},
	}
	for _, m := range Modules {
		own := settings[m.Key]
		if own == nil {
			own = map[string]any{"_namespace": map[string]any{"host": "other.example.org"}}
		}
		key := sortedKeys(own)[0]
		t.Run(m.Key, func(t *testing.T) {
			e := newEnv(t, boundClaim(map[string]any{m.Key: true, "modules": map[string]any{m.Key: own}}), &cozyv1alpha1.Package{ObjectMeta: metav1.ObjectMeta{Name: "cozystack.computeplane-application"}})
			e.installTenant("tenant-acme", "dev")
			res := e.reconcile("tenant-acme", "dev")
			if exists(e, &helmv2.HelmRelease{}, "tenant-acme-dev", m.Release) {
				t.Fatalf("release rendered with %s", decode(t, e.release("tenant-acme-dev", m.Release).Spec.Values))
			}
			if res.RequeueAfter != 0 {
				t.Errorf("retried in %s though only a change of the claim helps", res.RequeueAfter)
			}
			c := meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, ConditionModules)
			if c == nil || c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, "modules."+m.Key+"."+key) {
				t.Fatalf("condition %+v", c)
			}

			// Corrected settings are rendered.
			cur := e.getClaim("tenant-acme", "dev")
			cur.Spec.Values = raw(t, map[string]any{m.Key: true, "modules": map[string]any{m.Key: map[string]any{"replicas": 2}}})
			if err := e.c.Update(e.ctx, cur); err != nil {
				t.Fatal(err)
			}
			e.reconcile("tenant-acme", "dev")
			if got := decode(t, e.release("tenant-acme-dev", m.Release).Spec.Values); len(got) != 1 || got["replicas"] != float64(2) {
				t.Fatalf("release values %v", got)
			}
		})
	}
}

// deleteClaim deletes a claim the way the API does and returns it.
func (e *env) deleteClaim(ns, name string) {
	e.t.Helper()
	if err := e.c.Delete(e.ctx, e.getClaim(ns, name)); err != nil {
		e.t.Fatal(err)
	}
}

func exists(e *env, obj client.Object, ns, name string) bool {
	e.t.Helper()
	err := e.c.Get(e.ctx, client.ObjectKey{Namespace: ns, Name: name}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
	return err == nil
}

// A deleted tenant is torn down in order — child tenants, applications,
// modules, the tenant release, the namespace — each step waiting for the one
// before, and what holds it is on the claim.
func TestTeardownIsOrderedAndReportsWhatHoldsIt(t *testing.T) {
	e := newEnv(t, boundClaim(map[string]any{"etcd": true}))
	e.installTenant("tenant-acme", "dev")
	if !slices.Contains(e.getClaim("tenant-acme", "dev").Finalizers, CleanupFinalizer) {
		t.Fatal("claim has no cleanup finalizer")
	}
	// A child tenant, held by a finalizer someone else put there, and an
	// application.
	child := claim("tenant-acme-dev", "qa", "uid-qa", nil)
	child.Finalizers = []string{"example.com/hold"}
	app := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-acme-dev", Name: "postgres-db", Labels: map[string]string{appKindLabel: "Postgres"}}}
	for _, o := range []client.Object{child, app} {
		if err := e.c.Create(e.ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	e.deleteClaim("tenant-acme", "dev")
	res := e.reconcile("tenant-acme", "dev")
	if res.RequeueAfter == 0 {
		t.Fatal("teardown did not wait")
	}
	c := meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, ConditionDeleting)
	if c == nil || c.Reason != "DeletingChildTenants" || !strings.Contains(c.Message, "tenant-acme-dev/qa") || !strings.Contains(c.Message, "example.com/hold") {
		t.Fatalf("condition %+v", c)
	}
	// Nothing below the children has been touched.
	if !exists(e, &helmv2.HelmRelease{}, "tenant-acme-dev", "postgres-db") || !exists(e, &helmv2.HelmRelease{}, "tenant-acme-dev", "etcd") || !exists(e, &corev1.Namespace{}, "", "tenant-acme-dev") {
		t.Fatal("teardown went past a child tenant that is still there")
	}

	// The child goes; the rest follows in order.
	held := e.getClaim("tenant-acme-dev", "qa")
	held.Finalizers = nil
	if err := e.c.Update(e.ctx, held); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6 && exists(e, &internalv1alpha1.TenantClaim{}, "tenant-acme", "dev"); i++ {
		e.reconcile("tenant-acme", "dev")
	}
	if exists(e, &internalv1alpha1.TenantClaim{}, "tenant-acme", "dev") {
		t.Fatalf("claim still there: %+v", e.getClaim("tenant-acme", "dev").Status.Conditions)
	}
	for _, name := range []string{"postgres-db", "etcd", "info"} {
		if exists(e, &helmv2.HelmRelease{}, "tenant-acme-dev", name) {
			t.Fatalf("%s left behind", name)
		}
	}
	if exists(e, &helmv2.HelmRelease{}, "tenant-acme", "tenant-dev") || exists(e, &corev1.Namespace{}, "", "tenant-acme-dev") {
		t.Fatal("tenant release or namespace left behind")
	}
	// Only now is the allocation collected.
	e.collect("tenant-acme-dev")
	if exists(e, &internalv1alpha1.TenantAllocation{}, "", "tenant-acme-dev") {
		t.Fatal("allocation left behind")
	}
}

// A module release that cannot go holds the teardown at the modules step:
// the tenant release and the namespace stay.
func TestTeardownWaitsForAStuckModule(t *testing.T) {
	e := newEnv(t, boundClaim(map[string]any{"etcd": true}))
	e.installTenant("tenant-acme", "dev")
	etcd := e.release("tenant-acme-dev", "etcd")
	etcd.Finalizers = []string{"example.com/hold"}
	if err := e.c.Update(e.ctx, etcd); err != nil {
		t.Fatal(err)
	}
	e.deleteClaim("tenant-acme", "dev")
	for i := 0; i < 4; i++ {
		e.reconcile("tenant-acme", "dev")
	}
	c := meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, ConditionDeleting)
	if c == nil || c.Reason != "DeletingModules" || !strings.Contains(c.Message, "HelmRelease tenant-acme-dev/etcd (held by finalizers example.com/hold)") {
		t.Fatalf("condition %+v", c)
	}
	if !exists(e, &helmv2.HelmRelease{}, "tenant-acme", "tenant-dev") || !exists(e, &corev1.Namespace{}, "", "tenant-acme-dev") {
		t.Fatal("teardown went past a module release that is still there")
	}
	// The allocation outlives the teardown.
	e.collect("tenant-acme-dev")
	if !exists(e, &internalv1alpha1.TenantAllocation{}, "", "tenant-acme-dev") {
		t.Fatal("allocation collected while its claim is being torn down")
	}
}

// A delete the API server refuses (an admission policy, say) is a blocker
// too: the claim says so instead of keeping the last step it waited on.
func TestTeardownReportsARefusedDelete(t *testing.T) {
	e := newEnv(t, boundClaim(nil))
	e.installTenant("tenant-acme", "dev")
	e.r.Client = interceptor.NewClient(e.c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
			if _, ok := o.(*corev1.Namespace); ok {
				return apierrors.NewForbidden(corev1.Resource("namespaces"), o.GetName(), errors.New("denied by policy"))
			}
			return c.Delete(ctx, o, opts...)
		},
	})
	e.deleteClaim("tenant-acme", "dev")
	for i := 0; i < 6; i++ {
		_, _ = e.r.Reconcile(e.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "tenant-acme", Name: "dev"}})
	}
	c := meta.FindStatusCondition(e.getClaim("tenant-acme", "dev").Status.Conditions, ConditionDeleting)
	if c == nil || c.Reason != "DeletingNamespace" || !strings.Contains(c.Message, "cannot delete the namespace") || !strings.Contains(c.Message, "denied by policy") {
		t.Fatalf("condition %+v", c)
	}
}

// tenant-root's namespace is cozystack-basics': the controller neither
// creates its namespace nor deletes it.
func TestRootNamespaceIsLeftToBasics(t *testing.T) {
	root := claim(rootNamespace, "root", "root-uid", map[string]any{"etcd": true})
	root.Spec.AllocationName = rootNamespace
	e := newEnv(t, root)
	e.installTenant(rootNamespace, "root")
	e.release(rootNamespace, "etcd")
	ns := &corev1.Namespace{}
	if err := e.c.Get(e.ctx, client.ObjectKey{Name: rootNamespace}, ns); err != nil {
		t.Fatal(err)
	}
	if len(ns.Labels) != 0 || len(ns.OwnerReferences) != 0 {
		t.Fatalf("tenant-root namespace written: %+v", ns.ObjectMeta)
	}
	e.deleteClaim(rootNamespace, "root")
	for i := 0; i < 6 && exists(e, &internalv1alpha1.TenantClaim{}, rootNamespace, "root"); i++ {
		e.reconcile(rootNamespace, "root")
	}
	if !exists(e, &corev1.Namespace{}, "", rootNamespace) {
		t.Fatal("tenant-root namespace deleted")
	}
}
