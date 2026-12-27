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

package webhook

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

type registerManagerStub struct {
	ctrl.Manager
	server webhook.Server
	reader client.Reader
}

func (m *registerManagerStub) GetWebhookServer() webhook.Server { return m.server }
func (m *registerManagerStub) GetAPIReader() client.Reader      { return m.reader }

func review(kind, resource, object string) string {
	return `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"u","operation":"CREATE","namespace":"` + tenantNS + `",` +
		`"kind":` + kind + `,"resource":` + resource + `,"object":` + object + `}}`
}

func serve(t *testing.T, m *registerManagerStub, path, body string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	m.server.(interface{ WebhookMux() *http.ServeMux }).WebhookMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s answered %d: %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// Each path serves its own handler: a VMI is patched on the VMI path and
// left alone on the launcher path.
func TestRegisterServesEachHandlerOnItsOwnPath(t *testing.T) {
	h := newHandler(t, namespace(false), kubeVirt(h100RN), class("h100", passthrough, h100RN))
	m := &registerManagerStub{server: webhook.NewServer(webhook.Options{}), reader: h.Reader}
	Register(m, []string{"example.com/gpu"})

	vmiReview := review(`{"group":"kubevirt.io","version":"v1","kind":"VirtualMachineInstance"}`, `{"group":"kubevirt.io","version":"v1","resource":"virtualmachineinstances"}`,
		`{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachineInstance","metadata":{"name":"vm1","namespace":"`+tenantNS+`","labels":{"cozystack.io/gpu-reference":"true"},"annotations":{"cozystack.io/gpus":"[{\"className\":\"h100\"}]"}},"spec":{"domain":{"devices":{}}}}`)
	if body := serve(t, m, PathMutateVMI, vmiReview); !strings.Contains(body, `"allowed":true`) || !strings.Contains(body, `"patch"`) {
		t.Errorf("the VMI path did not patch a VMI: %s", body)
	}
	if body := serve(t, m, PathMutateLauncher, vmiReview); strings.Contains(body, `"patch"`) {
		t.Errorf("the launcher path patched a VMI: %s", body)
	}
}

// The hoster's resource names are GPU names for the VMI webhook: a host
// device of such a name next to class entries is refused.
func TestRegisterPassesTheResourceNamesToTheHandler(t *testing.T) {
	h := newHandler(t, namespace(false), kubeVirt(h100RN), class("h100", passthrough, h100RN))
	vmiReview := review(`{"group":"kubevirt.io","version":"v1","kind":"VirtualMachineInstance"}`, `{"group":"kubevirt.io","version":"v1","resource":"virtualmachineinstances"}`,
		`{"apiVersion":"kubevirt.io/v1","kind":"VirtualMachineInstance","metadata":{"name":"vm1","namespace":"`+tenantNS+`","labels":{"cozystack.io/gpu-reference":"true"},"annotations":{"cozystack.io/gpus":"[{\"className\":\"h100\"}]"}},"spec":{"domain":{"devices":{"hostDevices":[{"name":"x","deviceName":"example.com/gpu"}]}}}}`)
	for names, refused := range map[string]bool{"example.com/gpu": true, "example.com/other": false} {
		m := &registerManagerStub{server: webhook.NewServer(webhook.Options{}), reader: h.Reader}
		Register(m, []string{names})
		if body := serve(t, m, PathMutateVMI, vmiReview); strings.Contains(body, `"allowed":false`) != refused {
			t.Errorf("names %q: %s, want refused=%v", names, body, refused)
		}
	}
}
