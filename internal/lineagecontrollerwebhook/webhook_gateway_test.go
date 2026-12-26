package lineagecontrollerwebhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var gatewayKinds = []string{"HTTPRoute", "TLSRoute", "TCPRoute", "ListenerSet"}

// admitGatewayObject creates obj through the webhook and returns the labels the
// response adds.
func admitGatewayObject(t *testing.T, w *LineageControllerWebhook, obj *unstructured.Unstructured) map[string]string {
	t.Helper()
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal object: %v", err)
	}
	gvk := obj.GroupVersionKind()
	resp := w.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Group: gvk.Group, Version: gvk.Version, Kind: gvk.Kind},
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}})
	if !resp.Allowed {
		t.Fatalf("expected allowed response, got %+v", resp.Result)
	}

	labels := map[string]string{}
	for _, p := range resp.Patches {
		key, ok := strings.CutPrefix(p.Path, "/metadata/labels/")
		if !ok {
			t.Errorf("unexpected patch outside labels: %s %s", p.Operation, p.Path)
			continue
		}
		value, ok := p.Value.(string)
		if !ok {
			t.Fatalf("patch %s carries %T, want string", p.Path, p.Value)
		}
		labels[strings.ReplaceAll(key, "~1", "/")] = value
	}
	return labels
}

func gatewayObject(kind string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("gateway.networking.k8s.io/v1")
	obj.SetKind(kind)
	obj.SetNamespace("tenant-demo")
	obj.SetName("harbor-demo")
	return obj
}

func assertDemoLineage(t *testing.T, got map[string]string) {
	t.Helper()
	for key, want := range map[string]string{
		ManagedObjectKey: "true",
		ManagerGroupKey:  "apps.cozystack.io",
		ManagerKindKey:   "Harbor",
		ManagerNameKey:   "demo",
	} {
		if got[key] != want {
			t.Errorf("label %s = %q, want %q", key, got[key], want)
		}
	}
}

func TestHandle_GatewayObjectOfAChartGetsLineage(t *testing.T) {
	for _, kind := range gatewayKinds {
		t.Run(kind, func(t *testing.T) {
			obj := gatewayObject(kind)
			obj.SetLabels(map[string]string{"helm.toolkit.fluxcd.io/name": "harbor-demo"})
			assertDemoLineage(t, admitGatewayObject(t, newHandleTestWebhook(t), obj))
		})
	}
}

// The EndpointAttachment controller sets no application labels on what it
// renders. The walk reaches the application through the attachment, which the
// controller binds to the application's HelmRelease before rendering anything.
func TestHandle_GatewayObjectOfAnEndpointAttachmentGetsLineage(t *testing.T) {
	attachmentGVK := schema.GroupVersionKind{Group: "local.sdn.cozystack.io", Version: "v1alpha1", Kind: "EndpointAttachment"}
	controller := true

	for _, kind := range gatewayKinds {
		t.Run(kind, func(t *testing.T) {
			w := newHandleTestWebhook(t)
			w.mapper.(*meta.DefaultRESTMapper).Add(attachmentGVK, meta.RESTScopeNamespace)

			attachment := &unstructured.Unstructured{}
			attachment.SetGroupVersionKind(attachmentGVK)
			attachment.SetNamespace("tenant-demo")
			attachment.SetName("public")
			attachment.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: "helm.toolkit.fluxcd.io/v2", Kind: "HelmRelease", Name: "harbor-demo", UID: "hr",
			}})
			if _, err := w.dynClient.Resource(attachmentGVK.GroupVersion().WithResource("endpointattachments")).
				Namespace("tenant-demo").Create(context.Background(), attachment, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create attachment: %v", err)
			}

			obj := gatewayObject(kind)
			obj.SetLabels(map[string]string{"cozystack.io/endpoint-attachment": "public"})
			obj.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: attachmentGVK.GroupVersion().String(), Kind: attachmentGVK.Kind, Name: "public", UID: "ea", Controller: &controller,
			}})
			assertDemoLineage(t, admitGatewayObject(t, w, obj))
		})
	}
}
