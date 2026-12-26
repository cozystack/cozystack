// SPDX-License-Identifier: Apache-2.0

package migrationcontroller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/cozystack/cozystack/api/migration/v1alpha1"
)

const testVDDKImage = "registry.example.com/vddk:8.0.3"

func esxiSource(name, namespace string) *migrationv1alpha1.VMImportSource {
	src := vsphereSource(name, namespace)
	src.Spec.Endpoint = migrationv1alpha1.EndpointESXi
	src.Spec.URL = "https://esxi01.example.com/sdk"
	src.Spec.Credentials = migrationv1alpha1.ProviderCredentials{
		Username:           "root",
		Password:           "hunter2",
		InsecureSkipVerify: true,
	}
	return src
}

func reconcileSource(t *testing.T, r *VMImportSourceReconciler, src *migrationv1alpha1.VMImportSource) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: src.Namespace, Name: src.Name},
	}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func sourceProviderSettings(t *testing.T, r *VMImportSourceReconciler, src *migrationv1alpha1.VMImportSource) map[string]any {
	t.Helper()
	provider := newObject(providerGVK)
	if err := r.Get(context.Background(), types.NamespacedName{
		Namespace: src.Namespace, Name: sourceProviderName(src.Name),
	}, provider); err != nil {
		t.Fatalf("source Provider was not created: %v", err)
	}
	settings, _, _ := unstructured.NestedMap(provider.Object, "spec", "settings")
	return settings
}

// An ESXi source must name its endpoint to the engine. Without sdkEndpoint
// the engine's webhook assumes vcenter, and its collector then refuses the
// connection because the URL answers as a host rather than a vCenter.
func TestESXiSourceTellsTheEngineItIsAHost(t *testing.T) {
	s := testScheme(t)
	src := esxiSource("esxi01", "tenant-foo")
	c := clientfake.NewClientBuilder().WithScheme(s).
		WithObjects(src).WithStatusSubresource(src).Build()
	r := &VMImportSourceReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10), VDDKImage: testVDDKImage}

	reconcileSource(t, r, src)

	settings := sourceProviderSettings(t, r, src)
	want := map[string]any{
		"sdkEndpoint":   "esxi",
		"vddkInitImage": testVDDKImage,
	}
	if !specEqual(settings, want) {
		t.Errorf("settings = %v, want %v", settings, want)
	}

	provider := newObject(providerGVK)
	if err := c.Get(context.Background(), types.NamespacedName{
		Namespace: "tenant-foo", Name: sourceProviderName("esxi01"),
	}, provider); err != nil {
		t.Fatalf("get provider: %v", err)
	}
	if url, _, _ := unstructured.NestedString(provider.Object, "spec", "url"); url != "https://esxi01.example.com/sdk" {
		t.Errorf("url = %q, want the host's own SDK endpoint", url)
	}
	if typ, _, _ := unstructured.NestedString(provider.Object, "spec", "type"); typ != "vsphere" {
		t.Errorf("type = %q, want vsphere: an ESXi host is a vSphere provider to the engine", typ)
	}
}

// The engine derives the transfer's thumbprint itself, from the certificate
// the host presents when the Provider is validated. The projected Secret must
// therefore carry exactly what the vCenter path carries: an extra key would
// be dead data the engine never reads for a Provider.
func TestESXiSourceProjectsTheSameSecretShapeAsVCenter(t *testing.T) {
	s := testScheme(t)
	src := esxiSource("esxi01", "tenant-foo")
	c := clientfake.NewClientBuilder().WithScheme(s).
		WithObjects(src).WithStatusSubresource(src).Build()
	r := &VMImportSourceReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10), VDDKImage: testVDDKImage}

	reconcileSource(t, r, src)

	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{
		Namespace: "tenant-foo", Name: credentialsSecretName("esxi01"),
	}, secret); err != nil {
		t.Fatalf("credentials Secret was not projected: %v", err)
	}
	want := map[string][]byte{
		"user":               []byte("root"),
		"password":           []byte("hunter2"),
		"insecureSkipVerify": []byte("true"),
	}
	if !secretDataEqual(secret.Data, want) {
		keys := make([]string, 0, len(secret.Data))
		for k := range secret.Data {
			keys = append(keys, k)
		}
		t.Errorf("secret keys = %v, want user, password, insecureSkipVerify", keys)
	}
	if got := secret.Annotations["createdForProviderType"]; got != "vsphere" {
		t.Errorf("createdForProviderType = %q, want vsphere", got)
	}
}

// The vCenter path must not change at all: neither a source that predates the
// field nor one that names vcenter explicitly may grow an sdkEndpoint setting,
// because an existing Provider would then be rewritten on upgrade.
func TestVCenterSourceProviderIsUnchanged(t *testing.T) {
	for _, endpoint := range []migrationv1alpha1.Endpoint{"", migrationv1alpha1.EndpointVCenter} {
		t.Run("endpoint="+string(endpoint), func(t *testing.T) {
			s := testScheme(t)
			src := vsphereSource("vcenter", "tenant-foo")
			src.Spec.Endpoint = endpoint
			c := clientfake.NewClientBuilder().WithScheme(s).
				WithObjects(src).WithStatusSubresource(src).Build()
			r := &VMImportSourceReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10), VDDKImage: testVDDKImage}

			reconcileSource(t, r, src)

			settings := sourceProviderSettings(t, r, src)
			want := map[string]any{"vddkInitImage": testVDDKImage}
			if !specEqual(settings, want) {
				t.Errorf("settings = %v, want exactly %v", settings, want)
			}
		})
	}
}

// Without a VDDK image an ESXi source is as unavailable as a vCenter one: the
// disk transfer goes through VDDK either way.
func TestESXiSourceWithoutVDDKIsUnavailable(t *testing.T) {
	s := testScheme(t)
	src := esxiSource("esxi01", "tenant-foo")
	c := clientfake.NewClientBuilder().WithScheme(s).
		WithObjects(src).WithStatusSubresource(src).Build()
	r := &VMImportSourceReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10)}

	reconcileSource(t, r, src)

	err := c.Get(context.Background(), types.NamespacedName{
		Namespace: "tenant-foo", Name: sourceProviderName("esxi01"),
	}, newObject(providerGVK))
	if !apierrors.IsNotFound(err) {
		t.Errorf("a Provider exists without a VDDK image (err %v)", err)
	}
}

// Admission rejects hosts on an ESXi source, but an object stored past that
// rule must still not have its transfer redirected, and overrides left from it
// must be removed rather than kept alive with their credentials.
func TestESXiSourceKeepsNoHostOverrides(t *testing.T) {
	s := testScheme(t)
	src := esxiSource("esxi01", "tenant-foo")
	src.Spec.Hosts = []migrationv1alpha1.HostOverride{{
		ID:      "ha-host",
		Address: "192.0.2.29",
		Credentials: migrationv1alpha1.ProviderCredentials{
			Username: "root", Password: "x", InsecureSkipVerify: true,
		},
	}}
	staleHost, staleSecret := hostOverride(src, "host-10")

	c := clientfake.NewClientBuilder().WithScheme(s).
		WithObjects(src, staleHost, staleSecret).WithStatusSubresource(src).Build()
	r := &VMImportSourceReconciler{Client: c, Scheme: s, Recorder: record.NewFakeRecorder(10), VDDKImage: testVDDKImage}

	reconcileSource(t, r, src)

	for _, id := range []string{"ha-host", "host-10"} {
		name := types.NamespacedName{Namespace: "tenant-foo", Name: hostOverrideName("esxi01", id)}
		if err := c.Get(context.Background(), name, newObject(hostGVK)); !apierrors.IsNotFound(err) {
			t.Errorf("Host %s exists on an ESXi source (err %v)", id, err)
		}
		if err := c.Get(context.Background(), name, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Errorf("credentials for Host %s exist on an ESXi source (err %v)", id, err)
		}
	}
}
