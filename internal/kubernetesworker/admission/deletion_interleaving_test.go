package admission

import (
	"context"
	"encoding/json"
	"testing"

	packages "github.com/cozystack/cozystack/api/v1alpha1"
	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/controller"
	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	watcherv1 "github.com/fluxcd/source-watcher/api/v2/v1beta1"
	av1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestDeletionBetweenAdmissionAndPoolPersistence(t *testing.T) {
	for _, op := range []av1.Operation{av1.Create, av1.Update} {
		t.Run(string(op), func(t *testing.T) {
			ctx := context.Background()
			s := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{workers.AddToScheme, packages.AddToScheme, helmv2.AddToScheme, sourcev1.AddToScheme, watcherv1.AddToScheme, corev1.AddToScheme} {
				if err := add(s); err != nil {
					t.Fatal(err)
				}
			}
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(class("chosen"), class("previous")).Build()
			hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes-nodes-k-md0", Namespace: "tenant-test", Labels: map[string]string{"apps.cozystack.io/application.kind": "KubernetesNodes"}}, Spec: helmv2.HelmReleaseSpec{ChartRef: &helmv2.CrossNamespaceSourceReference{Kind: "ExternalArtifact", Namespace: "cozy-system", Name: "cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes"}}}
			values := func(name string) *apiextensionsv1.JSON {
				raw, _ := json.Marshal(map[string]any{"cluster": "k", "version": "v1.35", "workerClassName": name})
				return &apiextensionsv1.JSON{Raw: raw}
			}
			var old map[string]any
			if op == av1.Update {
				old = map[string]any{"workerClassName": "previous", "version": "v1.35"}
				hr.Spec.Values = values("previous")
				if err := c.Create(ctx, hr); err != nil {
					t.Fatal(err)
				}
			}
			response := (&Validator{Reader: c}).Handle(ctx, req(op, map[string]any{"workerClassName": "chosen", "version": "v1.35"}, old))
			if !response.Allowed {
				t.Fatalf("admission refused: %v", response.Result)
			}
			chosen := &workers.WorkerClass{}
			key := types.NamespacedName{Name: "chosen"}
			if err := c.Get(ctx, key, chosen); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(ctx, chosen); err != nil {
				t.Fatal(err)
			}
			r := &controller.Reconciler{Client: c, Reader: c}
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, key, chosen); err != nil {
				t.Fatalf("class vanished before the admitted write: %v", err)
			}
			if chosen.DeletionTimestamp.IsZero() {
				t.Fatal("class is not terminating")
			}
			late := (&Validator{Reader: c}).Handle(ctx, req(op, map[string]any{"workerClassName": "chosen", "version": "v1.35"}, old))
			if late.Allowed {
				t.Fatal("a new selection of a deleting class was allowed")
			}
			hr.Spec.Values = values("chosen")
			var err error
			if op == av1.Create {
				err = c.Create(ctx, hr)
			} else {
				err = c.Update(ctx, hr)
			}
			if err != nil {
				t.Fatal(err)
			}
			saved := &helmv2.HelmRelease{}
			if err := c.Get(ctx, types.NamespacedName{Name: hr.Name, Namespace: hr.Namespace}, saved); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, key, chosen); err != nil {
				t.Fatalf("class unavailable to the chart lookup: %v", err)
			}
			t.Logf("admission allowed; controller retained terminating class; %s stored HR values=%s with available class", op, saved.Spec.Values.Raw)
		})
	}
}
