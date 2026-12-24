package lineagecontrollerwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	cozyv1alpha1 "github.com/cozystack/cozystack/api/v1alpha1"
	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Until Reconcile has seen a definition, its kind is missing from the map the
// webhook decides from. An object of such an application must get the verdict
// of the definition, or be refused: a default verdict would stay on it, since
// an object that carries the lineage labels is not evaluated again.
func TestHandle_KindMissingFromMap(t *testing.T) {
	selecting := cozyv1alpha1.ApplicationDefinitionResources{
		Include: []*cozyv1alpha1.ApplicationDefinitionResourceSelector{
			{ResourceNames: []string{"{{ .kind }}-{{ .name }}-public"}},
		},
	}
	harbor := &cozyv1alpha1.ApplicationDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "harbor"},
		Spec: cozyv1alpha1.ApplicationDefinitionSpec{
			Application: cozyv1alpha1.ApplicationDefinitionApplication{Kind: "Harbor"},
			Secrets:     selecting,
			Services:    selecting,
			Ingresses:   selecting,
		},
	}
	bucket := &cozyv1alpha1.ApplicationDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "bucket"},
		Spec: cozyv1alpha1.ApplicationDefinitionSpec{
			Application: cozyv1alpha1.ApplicationDefinitionApplication{Kind: "Bucket"},
			Secrets:     selecting,
		},
	}
	secret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	service := schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	ingress := schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}
	pvc := schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}

	tests := []struct {
		name    string
		gvk     schema.GroupVersionKind
		object  string
		defs    []client.Object
		listErr error
		// wantVerdict is the tenantresource label of an admitted object.
		wantVerdict string
		// wantRefusal is part of the message of a refused one.
		wantRefusal string
	}{
		{name: "selected secret", gvk: secret, object: "harbor-demo-public", defs: []client.Object{bucket, harbor}, wantVerdict: "true"},
		{name: "secret not selected", gvk: secret, object: "harbor-demo-private", defs: []client.Object{bucket, harbor}, wantVerdict: "false"},
		{name: "selected service", gvk: service, object: "harbor-demo-public", defs: []client.Object{harbor}, wantVerdict: "true"},
		{name: "selected ingress", gvk: ingress, object: "harbor-demo-public", defs: []client.Object{harbor}, wantVerdict: "true"},
		{name: "secret without a definition", gvk: secret, object: "harbor-demo-public", defs: []client.Object{bucket}, wantRefusal: "no ApplicationDefinition found for Harbor.apps.cozystack.io"},
		{name: "secret while definitions cannot be read", gvk: secret, object: "harbor-demo-public", listErr: errors.New("cache is down"), wantRefusal: "cache is down"},
		{name: "claim, which no definition selects", gvk: pvc, object: "harbor-demo-public", listErr: errors.New("cache is down"), wantVerdict: "false"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newHandleTestWebhook(t)
			w.Client = fake.NewClientBuilder().WithScheme(w.Scheme).WithObjects(tt.defs...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tt.listErr != nil {
							return tt.listErr
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()

			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(tt.gvk)
			obj.SetNamespace("tenant-demo")
			obj.SetName(tt.object)
			obj.SetLabels(map[string]string{"helm.toolkit.fluxcd.io/name": "harbor-demo"})
			raw, err := json.Marshal(obj)
			if err != nil {
				t.Fatalf("marshal object: %v", err)
			}

			// Through admission.Webhook, as in production, so that a panic comes
			// back as the 500 the apiserver would see.
			resp := (&admission.Webhook{Handler: w}).Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: tt.gvk.Group, Version: tt.gvk.Version, Kind: tt.gvk.Kind},
				Namespace: "tenant-demo",
				Name:      tt.object,
				Operation: admissionv1.Create,
				Object:    runtime.RawExtension{Raw: raw},
			}})

			if tt.wantRefusal != "" {
				if resp.Allowed || !strings.Contains(resp.Result.Message, tt.wantRefusal) {
					t.Fatalf("expected a refusal mentioning %q, got allowed=%v %+v", tt.wantRefusal, resp.Allowed, resp.Result)
				}
				return
			}
			if !resp.Allowed {
				t.Fatalf("expected allowed response, got %+v", resp.Result)
			}
			verdictPath := "/metadata/labels/" + strings.ReplaceAll(corev1alpha1.TenantResourceLabelKey, "/", "~1")
			var verdict any
			for _, p := range resp.Patches {
				if p.Path == verdictPath {
					verdict = p.Value
				}
			}
			if verdict != tt.wantVerdict {
				t.Errorf("tenantresource = %v, want %q", verdict, tt.wantVerdict)
			}
		})
	}
}
