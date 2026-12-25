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

package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	internalv1alpha1 "github.com/cozystack/cozystack/api/internalapi/v1alpha1"
	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	gpuwebhook "github.com/cozystack/cozystack/internal/gpu/webhook"
)

// TestSchemeRegistersReconciledKinds pins that the manager scheme init() builds
// resolves the kinds the CA-extraction controller reconciles For(). A kind
// missing here is not a build error — it fails at runtime: SetupWithManager
// cannot resolve the GVK for its field index or its For() source, returns an
// error, and main() calls os.Exit(1), taking the whole binary (and every other
// controller) down with it. The scheme is the package-level var init() populates.
func TestSchemeRegistersReconciledKinds(t *testing.T) {
	for name, obj := range map[string]runtime.Object{
		"TenantProjection":     &internalv1alpha1.TenantProjection{},
		"TenantProjectionList": &internalv1alpha1.TenantProjectionList{},
	} {
		if _, err := apiutil.GVKForObject(obj, scheme); err != nil {
			t.Errorf("manager scheme does not register %s, so the CA-extraction controller cannot start: %v", name, err)
		}
	}
}

func TestSplitNames(t *testing.T) {
	if got := splitNames(" nvidia.com/gpu, ,amd.com/gpu,"); !slices.Equal(got, []string{"nvidia.com/gpu", "amd.com/gpu"}) {
		t.Errorf("splitNames = %v", got)
	}
	if got := splitNames(""); got != nil {
		t.Errorf("splitNames of an empty flag = %v", got)
	}
}

type recordingServer struct {
	webhook.Server
	paths []string
}

func (s *recordingServer) Register(path string, hook http.Handler) {
	s.paths = append(s.paths, path)
	s.Server.Register(path, hook)
}

// gpuManagerStub is the part of a manager setupGPUWebhooks touches.
type gpuManagerStub struct {
	ctrl.Manager
	server *recordingServer
	reader client.Reader
	ready  map[string]healthz.Checker
	// serverCalls counts GetWebhookServer, which controller-runtime turns into
	// adding the webhook server to the manager on first use.
	serverCalls int
}

func (m *gpuManagerStub) GetWebhookServer() webhook.Server {
	m.serverCalls++
	return m.server
}
func (m *gpuManagerStub) GetAPIReader() client.Reader { return m.reader }
func (m *gpuManagerStub) AddReadyzCheck(name string, check healthz.Checker) error {
	m.ready[name] = check
	return nil
}

func newGPUManagerStub(t *testing.T, objs ...client.Object) *gpuManagerStub {
	t.Helper()
	s := runtime.NewScheme()
	if err := cozyv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	kubevirt := schema.GroupVersion{Group: "kubevirt.io", Version: "v1"}
	s.AddKnownTypeWithName(kubevirt.WithKind("KubeVirt"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(kubevirt.WithKind("KubeVirtList"), &unstructured.UnstructuredList{})
	return &gpuManagerStub{
		server: &recordingServer{Server: webhook.NewServer(webhook.Options{})},
		reader: fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build(),
		ready:  map[string]healthz.Checker{},
	}
}

func admissionStatus(t *testing.T, m *gpuManagerStub, path string, review string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(review))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	m.server.WebhookMux().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestSetupGPUWebhooksServesNothingWithGPUDisabled(t *testing.T) {
	m := newGPUManagerStub(t)
	if err := setupGPUWebhooks(m, false, "example.com/gpu"); err != nil {
		t.Fatal(err)
	}
	if len(m.ready) != 0 {
		t.Errorf("readiness checks = %v, want none", m.ready)
	}
	if len(m.server.paths) != 0 {
		t.Errorf("webhooks registered with GPU disabled: %v", m.server.paths)
	}
	if m.serverCalls != 0 {
		t.Errorf("GetWebhookServer called %d times with GPU disabled, want 0: the manager would start a webhook server that has no certificates", m.serverCalls)
	}
}

func TestSetupGPUWebhooksGatesReadinessOnTheWebhookServer(t *testing.T) {
	m := newGPUManagerStub(t)
	if err := setupGPUWebhooks(m, true, ""); err != nil {
		t.Fatal(err)
	}
	if want := []string{gpuwebhook.PathMutateVMI, gpuwebhook.PathMutateLauncher}; !slices.Equal(m.server.paths, want) {
		t.Errorf("registered webhooks = %v, want %v", m.server.paths, want)
	}
	check, ok := m.ready["webhook"]
	if !ok {
		t.Fatalf("readiness checks = %v, want webhook", m.ready)
	}
	if err := check(nil); err == nil {
		t.Error("the webhook check passed before the webhook server started")
	}
	if m.serverCalls == 0 {
		t.Error("GPU enabled but the webhook server was never requested")
	}
}

// The hoster's resource names reach the VMI webhook: a VMI that names one
// as a host device next to class entries is refused only when it is listed.
func TestSetupGPUWebhooksPassesTheResourceNamesOn(t *testing.T) {
	class := &cozyv1alpha1.GPUClass{
		ObjectMeta: metav1.ObjectMeta{Name: "h100", UID: "h100-uid"},
		Spec: cozyv1alpha1.GPUClassSpec{Vendor: "nvidia", Model: "h100", Mode: cozyv1alpha1.GPUModePassthrough,
			Source: cozyv1alpha1.GPUClassSource{DevicePlugin: &cozyv1alpha1.DevicePluginSource{ResourceName: "nvidia.com/GH100_H100"}}},
	}
	review := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u","operation":"CREATE","namespace":"tenant-a",` +
		`"kind":{"group":"kubevirt.io","version":"v1","kind":"VirtualMachineInstance"},"resource":{"group":"kubevirt.io","version":"v1","resource":"virtualmachineinstances"},` +
		`"object":{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachineInstance","metadata":{"name":"vm","namespace":"tenant-a",` +
		`"labels":{"cozystack.io/gpu-reference":"true"},"annotations":{"cozystack.io/gpus":"[{\"className\":\"h100\"}]"}},` +
		`"spec":{"domain":{"devices":{"hostDevices":[{"name":"x","deviceName":"example.com/gpu"}]}}}}}}`
	for _, tc := range []struct {
		names   string
		refused bool
	}{{names: "example.com/gpu", refused: true}, {names: "example.com/other", refused: false}} {
		m := newGPUManagerStub(t, class)
		if err := setupGPUWebhooks(m, true, tc.names); err != nil {
			t.Fatal(err)
		}
		code, body := admissionStatus(t, m, gpuwebhook.PathMutateVMI, review)
		if code != http.StatusOK || strings.Contains(body, `"allowed":false`) != tc.refused {
			t.Errorf("names %q: status %d, body %s, want refused=%v", tc.names, code, body, tc.refused)
		}
	}
}
