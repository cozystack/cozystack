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

package tenantgateway

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayv1alpha1 "github.com/cozystack/cozystack/api/gateway/v1alpha1"
)

// naWorld is an install that publishes on node addresses with nothing in the
// way: every condition of the move holds, and the Gateway is still on the
// bundled class with the classless Service the operator generated for it.
// A test breaks what it is about before start.
type naWorld struct {
	tgw      *gatewayv1alpha1.TenantGateway
	gw       *gatewayv1.Gateway
	svc      *corev1.Service
	class    *gatewayv1.GatewayClass // nil leaves it out
	values   *corev1.Secret          // nil leaves it out
	services []*corev1.Service       // others in the cluster

	c             client.Client
	r             *Reconciler
	serviceWrites []string
}

const poolAddress = "198.51.100.7"

func platformValuesSecret(yaml string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: platformValuesKey.Name, Namespace: platformValuesKey.Namespace},
		Data:       map[string][]byte{"values.yaml": []byte(yaml)},
	}
}

func newNAWorld() *naWorld {
	labels := map[string]string{owningGatewayLabel: "cozystack"}
	return &naWorld{
		tgw: &gatewayv1alpha1.TenantGateway{
			ObjectMeta: metav1.ObjectMeta{Name: "cozystack", Namespace: "tenant-root", UID: "tgw-uid", Generation: 1},
			Spec: gatewayv1alpha1.TenantGatewaySpec{
				Apex:             "example.org",
				CertMode:         gatewayv1alpha1.CertModeHTTP01,
				GatewayClassName: "cilium",
			},
		},
		gw: &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cozystack", Namespace: "tenant-root", UID: "gw-uid", Generation: 1,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: gatewayv1alpha1.GroupVersion.String(), Kind: "TenantGateway", Name: "cozystack", UID: "tgw-uid", Controller: ptr.To(true),
				}},
			},
			Spec: gatewayv1.GatewaySpec{GatewayClassName: "cilium"},
			Status: gatewayv1.GatewayStatus{Conditions: []metav1.Condition{
				{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "Accepted"},
			}},
		},
		svc: &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cilium-gateway-cozystack", Namespace: "tenant-root", UID: "svc-uid", Labels: labels,
				OwnerReferences: []metav1.OwnerReference{gatewayOwner("cozystack", "gw-uid")},
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeLoadBalancer,
				// 5432 is what an attached ListenerSet adds.
				Ports: []corev1.ServicePort{{Port: 80}, {Port: 443}, {Port: 5432}},
			},
			Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: poolAddress}}}},
		},
		class: &gatewayv1.GatewayClass{
			ObjectMeta: metav1.ObjectMeta{Name: nodeAddressesClass},
			Status: gatewayv1.GatewayClassStatus{Conditions: []metav1.Condition{
				{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted"},
			}},
		},
		values: platformValuesSecret("_cluster:\n  gateway-enabled: \"true\"\n  expose-external-ips: \"10.0.0.1,10.0.0.2\"\n  expose-ingress: tenant-root\n"),
	}
}

// Cilium writes the v1beta1 apiVersion into the reference.
func gatewayOwner(name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{APIVersion: "gateway.networking.k8s.io/v1beta1", Kind: "Gateway", Name: name, UID: uid, Controller: ptr.To(true)}
}

func (w *naWorld) start(t *testing.T) *naWorld {
	t.Helper()
	s := newScheme(t)
	objs := []client.Object{w.tgw, w.gw, w.svc}
	if w.class != nil {
		objs = append(objs, w.class)
	}
	if w.values != nil {
		objs = append(objs, w.values)
	}
	for _, svc := range w.services {
		objs = append(objs, svc)
	}
	w.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&gatewayv1alpha1.TenantGateway{}, &gatewayv1.Gateway{}, &gatewayv1.GatewayClass{}, &corev1.Service{}).
		Build()
	record := func(verb string, obj client.Object) {
		if _, ok := obj.(*corev1.Service); ok {
			w.serviceWrites = append(w.serviceWrites, verb+" "+obj.GetName())
		}
	}
	w.r = &Reconciler{Scheme: s, Client: interceptor.NewClient(w.c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			record("create", obj)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			record("update", obj)
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			record("patch", obj)
			return c.Patch(ctx, obj, p, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			record("delete", obj)
			return c.Delete(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
			record("patch "+sub, obj)
			return c.SubResource(sub).Patch(ctx, obj, p, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			record("update "+sub, obj)
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})}
	return w
}

func (w *naWorld) reconcile(t *testing.T) {
	t.Helper()
	w.serviceWrites = nil
	if _, err := w.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.tgw)}); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

func (w *naWorld) gatewayClass(t *testing.T) string {
	t.Helper()
	gw := &gatewayv1.Gateway{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.gw), gw); err != nil {
		t.Fatalf("get Gateway: %v", err)
	}
	return string(gw.Spec.GatewayClassName)
}

func (w *naWorld) condition(t *testing.T) *metav1.Condition {
	t.Helper()
	tgw := &gatewayv1alpha1.TenantGateway{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.tgw), tgw); err != nil {
		t.Fatalf("get TenantGateway: %v", err)
	}
	return apimeta.FindStatusCondition(tgw.Status.Conditions, conditionNodeAddresses)
}

func (w *naWorld) wantCondition(t *testing.T, reason, inMessage string) {
	t.Helper()
	cond := w.condition(t)
	switch {
	case reason == "" && cond != nil:
		t.Errorf("condition = %s/%s %q, want none", cond.Status, cond.Reason, cond.Message)
	case reason == "":
	case cond == nil:
		t.Errorf("no %s condition, want reason %s", conditionNodeAddresses, reason)
	case cond.Reason != reason || !strings.Contains(cond.Message, inMessage):
		t.Errorf("condition = %s %q, want %s mentioning %q", cond.Reason, cond.Message, reason, inMessage)
	case (cond.Status == metav1.ConditionTrue) != (reason == "Assigned"):
		t.Errorf("condition status = %s with reason %s", cond.Status, cond.Reason)
	}
}

func (w *naWorld) ingress(t *testing.T) []string {
	t.Helper()
	svc := &corev1.Service{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.svc), svc); err != nil {
		t.Fatalf("get Service: %v", err)
	}
	var out []string
	for _, in := range svc.Status.LoadBalancer.Ingress {
		out = append(out, in.IP)
	}
	return out
}

// regenerate plays the Cilium operator after the Service was deleted.
func (w *naWorld) regenerate(t *testing.T) {
	t.Helper()
	svc := newNAWorld().svc
	svc.UID = "svc-uid-2"
	svc.Spec.LoadBalancerClass = ptr.To(nodeAddressesLBClass)
	svc.Status = corev1.ServiceStatus{}
	if err := w.c.Create(t.Context(), svc); err != nil {
		t.Fatalf("recreate Service: %v", err)
	}
}

// assigned brings a world to the end of the move.
func (w *naWorld) assigned(t *testing.T) *naWorld {
	t.Helper()
	w.start(t)
	w.reconcile(t)
	w.regenerate(t)
	w.reconcile(t)
	w.wantCondition(t, "Assigned", "tenant-root/cilium-gateway-cozystack")
	return w
}

func ingressNginx() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "root-ingress-controller", Namespace: "tenant-root"},
		Spec: corev1.ServiceSpec{
			Type:        corev1.ServiceTypeClusterIP,
			ExternalIPs: []string{"10.0.0.1", "10.0.0.2"},
			Ports:       []corev1.ServicePort{{Port: 80}, {Port: 443}},
		},
	}
}

func TestNodeAddresses_MovesThePublishingGateway(t *testing.T) {
	w := newNAWorld()
	// Neither is the Service generated for this Gateway, whatever it
	// looks like: one is another Gateway's, one only borrows the label.
	other := newNAWorld().svc
	other.Name, other.UID = "cilium-gateway-other", "other-uid"
	other.OwnerReferences = []metav1.OwnerReference{gatewayOwner("other", "other-gw-uid")}
	labelled := newNAWorld().svc
	labelled.Name, labelled.UID, labelled.OwnerReferences = "aaa-labelled", "labelled-uid", nil
	w.services = []*corev1.Service{other, labelled}
	w.start(t)

	w.reconcile(t)
	if got := w.gatewayClass(t); got != nodeAddressesClass {
		t.Errorf("Gateway class = %q, want %q", got, nodeAddressesClass)
	}
	if want := []string{"delete cilium-gateway-cozystack"}; !slices.Equal(w.serviceWrites, want) {
		t.Errorf("Service writes = %q, want %q", w.serviceWrites, want)
	}
	w.wantCondition(t, "Pending", "recreate")

	w.reconcile(t)
	if len(w.serviceWrites) != 0 {
		t.Errorf("Service writes with no Service to write to: %q", w.serviceWrites)
	}
	w.wantCondition(t, "Pending", "generate")

	w.regenerate(t)
	w.reconcile(t)
	if want := []string{"patch status cilium-gateway-cozystack"}; !slices.Equal(w.serviceWrites, want) {
		t.Errorf("Service writes = %q, want %q", w.serviceWrites, want)
	}
	if got, want := w.ingress(t), []string{"10.0.0.1", "10.0.0.2"}; !slices.Equal(got, want) {
		t.Errorf("ingress = %q, want %q", got, want)
	}
	w.wantCondition(t, "Assigned", "")

	tgw := &gatewayv1alpha1.TenantGateway{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.tgw), tgw); err != nil {
		t.Fatal(err)
	}
	if tgw.Spec.GatewayClassName != "cilium" {
		t.Errorf("TenantGateway class = %q, want it left at cilium", tgw.Spec.GatewayClassName)
	}
}

func TestNodeAddresses_DoesNotRewriteEqualStatus(t *testing.T) {
	w := newNAWorld().assigned(t)
	// The apiserver defaults ipMode on every LoadBalancer ingress.
	svc := &corev1.Service{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.svc), svc); err != nil {
		t.Fatal(err)
	}
	for i := range svc.Status.LoadBalancer.Ingress {
		svc.Status.LoadBalancer.Ingress[i].IPMode = ptr.To(corev1.LoadBalancerIPModeVIP)
	}
	if err := w.c.Status().Update(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	before := &gatewayv1alpha1.TenantGateway{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.tgw), before); err != nil {
		t.Fatal(err)
	}
	w.reconcile(t)
	if len(w.serviceWrites) != 0 {
		t.Errorf("Service writes = %q, want none", w.serviceWrites)
	}
	after := &gatewayv1alpha1.TenantGateway{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.tgw), after); err != nil {
		t.Fatal(err)
	}
	if before.ResourceVersion != after.ResourceVersion {
		t.Error("TenantGateway status rewritten with nothing to report")
	}
}

// Each case takes away one condition of the move, and nothing may happen:
// the Gateway keeps its class, the Service its identity and address.
func TestNodeAddresses_LeavesTheGatewayAloneUnless(t *testing.T) {
	values := func(yaml string) func(*naWorld) {
		return func(w *naWorld) { w.values = platformValuesSecret(yaml) }
	}
	holder := func(change func(*corev1.Service)) func(*naWorld) {
		return func(w *naWorld) {
			svc := ingressNginx()
			change(svc)
			w.services = []*corev1.Service{svc}
		}
	}
	cases := []struct {
		name      string
		mutate    func(*naWorld)
		class     string // defaults to cilium
		reason    string // "" for no condition at all
		inMessage string
	}{
		{name: "it is the publishing Gateway", mutate: values("_cluster:\n  gateway-enabled: \"true\"\n  expose-external-ips: \"10.0.0.1\"\n  expose-ingress: tenant-other\n")},
		{name: "external IPs are set", mutate: values("_cluster:\n  gateway-enabled: \"true\"\n  expose-external-ips: \"\"\n  expose-ingress: tenant-root\n")},
		{name: "the platform publishes through Gateway API", mutate: values("_cluster:\n  gateway-enabled: \"false\"\n  expose-external-ips: \"10.0.0.1\"\n  expose-ingress: tenant-root\n")},
		{name: "the platform values are there", mutate: func(w *naWorld) { w.values = nil }},
		{name: "the platform values carry the key", mutate: values("_cluster:\n  gateway-enabled: \"true\"\n  expose-ingress: tenant-root\n")},
		{name: "the platform values parse", mutate: values("_cluster: [")},
		{name: "every external IP is an address", mutate: values("_cluster:\n  gateway-enabled: \"true\"\n  expose-external-ips: \"10.0.0.1,node-2\"\n"),
			reason: "InvalidAddress", inMessage: `"node-2"`},
		{name: "it is on the bundled class", mutate: func(w *naWorld) { w.tgw.Spec.GatewayClassName = "internal" }, class: "internal"},
		{name: "TLS ends at the Gateway", mutate: func(w *naWorld) { w.tgw.Spec.CertMode = gatewayv1alpha1.CertModeEdge }},
		{name: "the class exists", mutate: func(w *naWorld) { w.class = nil }, reason: "GatewayClassNotReady", inMessage: "does not exist"},
		{name: "the class is accepted", mutate: func(w *naWorld) { w.class.Status.Conditions[0].Status = metav1.ConditionFalse },
			reason: "GatewayClassNotReady", inMessage: "not been accepted"},
		{name: "no Service has the external IPs", mutate: holder(func(*corev1.Service) {}),
			reason: "AddressInUse", inMessage: "tenant-root/root-ingress-controller answers on 10.0.0.1 port 443"},
		{name: "no Service in another namespace has them", mutate: holder(func(s *corev1.Service) { s.Namespace = "kube-system" }),
			reason: "AddressInUse", inMessage: "kube-system/"},
		{name: "no Service has one of them from a load balancer", mutate: holder(func(s *corev1.Service) {
			s.Spec.Type, s.Spec.ExternalIPs = corev1.ServiceTypeLoadBalancer, nil
			s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "10.0.0.2"}}
		}), reason: "AddressInUse", inMessage: "10.0.0.2"},
		{name: "no Service has them on the port of an attached ListenerSet", mutate: holder(func(s *corev1.Service) {
			s.Spec.Ports = []corev1.ServicePort{{Port: 5432}}
		}), reason: "AddressInUse", inMessage: "port 5432"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newNAWorld()
			tc.mutate(w)
			w.start(t)
			w.reconcile(t)
			w.reconcile(t)
			want := tc.class
			if want == "" {
				want = "cilium"
			}
			if got := w.gatewayClass(t); got != want {
				t.Errorf("Gateway class = %q, want %q", got, want)
			}
			if len(w.serviceWrites) != 0 {
				t.Errorf("Service writes = %q, want none", w.serviceWrites)
			}
			if got := w.ingress(t); !slices.Equal(got, []string{poolAddress}) {
				t.Errorf("ingress = %q, want it left at %q", got, poolAddress)
			}
			w.wantCondition(t, tc.reason, tc.inMessage)
		})
	}
}

func TestNodeAddresses_IgnoresServicesThatDoNotCollide(t *testing.T) {
	otherPort := ingressNginx()
	otherPort.Name, otherPort.Spec.Ports = "smtp", []corev1.ServicePort{{Port: 25}}
	otherAddress := ingressNginx()
	otherAddress.Name, otherAddress.Spec.ExternalIPs = "elsewhere", []string{"10.0.0.3"}
	w := newNAWorld()
	w.services = []*corev1.Service{otherPort, otherAddress}
	w.assigned(t)
}

func TestNodeAddresses_WaitsForTheOperatorBeforeDeleting(t *testing.T) {
	w := newNAWorld()
	w.gw.Generation = 2
	w.start(t)
	w.reconcile(t)
	if len(w.serviceWrites) != 0 {
		t.Errorf("Service writes = %q before the Gateway was accepted on the new class", w.serviceWrites)
	}
	w.wantCondition(t, "Pending", "accepted on GatewayClass")

	gw := &gatewayv1.Gateway{}
	if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.gw), gw); err != nil {
		t.Fatal(err)
	}
	gw.Status.Conditions[0].ObservedGeneration = 2
	if err := w.c.Status().Update(t.Context(), gw); err != nil {
		t.Fatal(err)
	}
	w.reconcile(t)
	if want := []string{"delete cilium-gateway-cozystack"}; !slices.Equal(w.serviceWrites, want) {
		t.Errorf("Service writes = %q, want %q", w.serviceWrites, want)
	}
}

// The upgrade path: ingress-nginx goes, or lets go of the addresses, and that
// event alone has the Gateway take them.
func TestNodeAddresses_TakesOverWhenTheHolderGoes(t *testing.T) {
	for name, release := range map[string]func(*testing.T, client.Client, *corev1.Service){
		"deleted": func(t *testing.T, c client.Client, svc *corev1.Service) {
			if err := c.Delete(t.Context(), svc); err != nil {
				t.Fatal(err)
			}
		},
		"externalIPs dropped": func(t *testing.T, c client.Client, svc *corev1.Service) {
			svc.Spec.ExternalIPs = nil
			if err := c.Update(t.Context(), svc); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newNAWorld()
			w.services = []*corev1.Service{ingressNginx()}
			w.start(t)
			w.reconcile(t)
			w.wantCondition(t, "AddressInUse", "")

			held := &corev1.Service{}
			if err := w.c.Get(t.Context(), client.ObjectKeyFromObject(w.services[0]), held); err != nil {
				t.Fatal(err)
			}
			// controller-runtime maps the object as it was before a delete
			// and both versions of an update.
			reqs := w.r.mapServiceToTenantGateways(t.Context(), held.DeepCopy())
			if len(reqs) != 1 || reqs[0].NamespacedName != client.ObjectKeyFromObject(w.tgw) {
				t.Fatalf("requests = %v, want the publishing TenantGateway", reqs)
			}
			release(t, w.c, held)

			w.reconcile(t)
			if got := w.gatewayClass(t); got != nodeAddressesClass {
				t.Errorf("Gateway class = %q, want %q", got, nodeAddressesClass)
			}
			w.regenerate(t)
			w.reconcile(t)
			w.wantCondition(t, "Assigned", "")
		})
	}
}

func TestNodeAddresses_AfterTheMove(t *testing.T) {
	setValues := func(t *testing.T, w *naWorld, yaml string) {
		t.Helper()
		s := &corev1.Secret{}
		if err := w.c.Get(t.Context(), platformValuesKey, s); err != nil {
			t.Fatal(err)
		}
		s.Data["values.yaml"] = []byte(yaml)
		if err := w.c.Update(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	both := []string{"10.0.0.1", "10.0.0.2"}
	cases := []struct {
		name    string
		change  func(*testing.T, *naWorld)
		class   string
		ingress []string
		writes  int
		reason  string
	}{
		{name: "new addresses are written", change: func(t *testing.T, w *naWorld) {
			setValues(t, w, "_cluster:\n  gateway-enabled: \"true\"\n  expose-external-ips: \"10.0.0.2,10.0.0.3\"\n")
		}, class: nodeAddressesClass, ingress: []string{"10.0.0.2", "10.0.0.3"}, writes: 1, reason: "Assigned"},
		{name: "a returning ingress is reported, not fought", change: func(t *testing.T, w *naWorld) {
			if err := w.c.Create(t.Context(), ingressNginx()); err != nil {
				t.Fatal(err)
			}
		}, class: nodeAddressesClass, ingress: both, reason: "AddressInUse"},
		{name: "lost platform values change nothing", change: func(t *testing.T, w *naWorld) {
			if err := w.c.Delete(t.Context(), platformValuesSecret("")); err != nil {
				t.Fatal(err)
			}
		}, class: nodeAddressesClass, ingress: both, reason: "Assigned"},
		{name: "a class being re-accepted changes nothing", change: func(t *testing.T, w *naWorld) {
			class := &gatewayv1.GatewayClass{}
			if err := w.c.Get(t.Context(), types.NamespacedName{Name: nodeAddressesClass}, class); err != nil {
				t.Fatal(err)
			}
			class.Status.Conditions[0].Status = metav1.ConditionFalse
			if err := w.c.Status().Update(t.Context(), class); err != nil {
				t.Fatal(err)
			}
		}, class: nodeAddressesClass, ingress: both, reason: "GatewayClassNotReady"},
		{name: "a deleted class hands the Gateway back", change: func(t *testing.T, w *naWorld) {
			if err := w.c.Delete(t.Context(), &gatewayv1.GatewayClass{ObjectMeta: metav1.ObjectMeta{Name: nodeAddressesClass}}); err != nil {
				t.Fatal(err)
			}
		}, class: "cilium", ingress: both, reason: "ServiceKeepsClass"},
		{name: "withdrawn external IPs hand the Gateway back and leave the Service to the operator", change: func(t *testing.T, w *naWorld) {
			setValues(t, w, "_cluster:\n  gateway-enabled: \"true\"\n  expose-external-ips: \"\"\n")
		}, class: "cilium", ingress: both, reason: "ServiceKeepsClass"},
		{name: "gateway.enabled turned off hands the Gateway back", change: func(t *testing.T, w *naWorld) {
			setValues(t, w, "_cluster:\n  gateway-enabled: \"false\"\n  expose-external-ips: \"10.0.0.1,10.0.0.2\"\n")
		}, class: "cilium", ingress: both, reason: "ServiceKeepsClass"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newNAWorld().assigned(t)
			tc.change(t, w)
			w.reconcile(t)
			if got := w.gatewayClass(t); got != tc.class {
				t.Errorf("Gateway class = %q, want %q", got, tc.class)
			}
			if got := w.ingress(t); !slices.Equal(got, tc.ingress) {
				t.Errorf("ingress = %q, want %q", got, tc.ingress)
			}
			if len(w.serviceWrites) != tc.writes {
				t.Errorf("Service writes = %q, want %d", w.serviceWrites, tc.writes)
			}
			w.wantCondition(t, tc.reason, "")
		})
	}
}

// The delete is bound to the Service that was judged: one recreated under the
// same name in the meantime is not touched, and the pass does not fail.
func TestNodeAddresses_DeleteIsBoundToTheObservedService(t *testing.T) {
	w := newNAWorld().start(t)
	inner := w.r.Client
	w.r.Client = interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := (&client.DeleteOptions{}).ApplyOptions(opts)
			if o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != "svc-uid" || o.Preconditions.ResourceVersion == nil {
				t.Errorf("preconditions = %+v, want the UID and resourceVersion of the observed Service", o.Preconditions)
			}
			return apierrors.NewConflict(corev1.Resource("services"), obj.GetName(), nil)
		},
	})
	w.reconcile(t)
	w.wantCondition(t, "Pending", "")
}

func TestMapServiceToTenantGateways(t *testing.T) {
	w := newNAWorld()
	child := newNAWorld().tgw
	child.Namespace, child.UID = "tenant-child", "child-uid"
	w.start(t)
	if err := w.c.Create(t.Context(), child); err != nil {
		t.Fatal(err)
	}
	childSvc := newNAWorld().svc
	childSvc.Namespace = "tenant-child"
	unrelated := ingressNginx()
	unrelated.Spec.ExternalIPs = []string{"10.9.9.9"}

	for name, tc := range map[string]struct {
		svc  *corev1.Service
		want int
	}{
		"the generated Service":                {newNAWorld().svc, 1},
		"a holder of the addresses":            {ingressNginx(), 1},
		"another tenant's generated Service":   {childSvc, 0},
		"a Service on another address":         {unrelated, 0},
		"a Service with no address of its own": {&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "tenant-root"}}, 0},
	} {
		reqs := w.r.mapServiceToTenantGateways(t.Context(), tc.svc)
		if len(reqs) != tc.want {
			t.Errorf("%s: requests = %v, want %d", name, reqs, tc.want)
		}
		if tc.want == 1 && len(reqs) == 1 && reqs[0].Namespace != "tenant-root" {
			t.Errorf("%s: request = %v, want the publishing TenantGateway", name, reqs[0])
		}
	}
}

func TestNodeAddressesMappers(t *testing.T) {
	w := newNAWorld().start(t)
	if reqs := w.r.mapPlatformValuesToTenantGateways(t.Context(), w.values); len(reqs) != 1 {
		t.Errorf("platform values: requests = %v, want 1", reqs)
	}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: platformValuesKey.Name, Namespace: "tenant-root"}}
	if reqs := w.r.mapPlatformValuesToTenantGateways(t.Context(), other); len(reqs) != 0 {
		t.Errorf("another Secret: requests = %v, want none", reqs)
	}
	if reqs := w.r.mapGatewayClassToTenantGateways(t.Context(), w.class); len(reqs) != 1 {
		t.Errorf("node-addresses class: requests = %v, want the TenantGateway on the bundled class", reqs)
	}
}
