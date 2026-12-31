// SPDX-License-Identifier: Apache-2.0

package tenantsecret

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metainternal "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
)

const (
	uidOfSecret = types.UID("0b0e6bb0-0000-4000-8000-000000000001")
	uidOfOwner  = types.UID("0b0e6bb0-0000-4000-8000-000000000002")
)

func ownedSecret() *corev1.Secret {
	sec := makeTenantSecret("owned", nil)
	sec.UID = uidOfSecret
	sec.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "example.org/v1", Kind: "Database", Name: "internal-name", UID: uidOfOwner,
	}}
	return sec
}

// gcNode is the garbage collector's record of a UID. The kind comes from the first
// event about it and stays; the owners come from the last one (processGraphChanges).
type gcNode struct {
	tenant bool
	owners []metav1.OwnerReference
}

type gcGraph map[types.UID]*gcNode

func (g gcGraph) observe(ev watch.Event) {
	o := ev.Object.(metav1.Object)
	if ev.Type == watch.Deleted {
		delete(g, o.GetUID())
		return
	}
	if g[o.GetUID()] == nil {
		_, tenant := ev.Object.(*corev1alpha1.TenantSecret)
		g[o.GetUID()] = &gcNode{tenant: tenant}
	}
	g[o.GetUID()].owners = o.GetOwnerReferences()
}

// collects reports whether deleting owner deletes the Secret behind uid. Before it
// deletes anything the collector reads the object by the recorded kind, and a
// TenantSecret shows it no owners.
func (g gcGraph) collects(owner, uid types.UID) bool {
	n := g[uid]
	if n == nil || n.tenant {
		return false
	}
	for _, ref := range n.owners {
		if ref.UID == owner {
			return true
		}
	}
	return false
}

// The collector sees a Secret twice, as itself and as a TenantSecret, in any order.
func TestSecretIsCollectedWithItsOwner(t *testing.T) {
	sec := ownedSecret()
	asSecret := watch.Event{Type: watch.Added, Object: sec}
	r := newWriteOptionsREST(t, interceptor.Funcs{}, sec)
	ctx := request.WithNamespace(context.Background(), testNamespace)
	listed, err := r.List(ctx, &metainternal.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	asTenant := watch.Event{Type: watch.Added, Object: &listed.(*corev1alpha1.TenantSecretList).Items[0]}
	hidden := watch.Event{Type: watch.Deleted, Object: asTenant.Object}
	for name, events := range map[string][]watch.Event{
		"Secret first":                    {asSecret, asTenant},
		"TenantSecret first":              {asTenant, asSecret},
		"the Secret loses the marker":     {asTenant, asSecret, hidden},
		"TenantSecret again, on a resync": {asTenant, asSecret, asTenant},
	} {
		g := gcGraph{}
		for _, ev := range events {
			g.observe(ev)
		}
		if !g.collects(uidOfOwner, uidOfSecret) {
			t.Errorf("%s: the Secret outlives its owner", name)
		}
	}
}

func TestTenantSecretIdentity(t *testing.T) {
	sec := ownedSecret()
	r := newWriteOptionsREST(t, interceptor.Funcs{}, sec)
	ctx := request.WithNamespace(context.Background(), testNamespace)
	obj, err := r.Get(ctx, sec.Name, &metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := obj.(*corev1alpha1.TenantSecret)
	if got.UID == "" || got.UID == sec.UID {
		t.Errorf("UID %q, want one of its own", got.UID)
	}
	if len(got.OwnerReferences) != 0 {
		t.Errorf("internal owners shown: %v", got.OwnerReferences)
	}
	// The value is an identity clients keep: it must not depend on the process.
	if want := types.UID("d4c7be04-ed3a-5739-9b78-268162ab41c7"); got.UID != want {
		t.Errorf("UID %q, want %q", got.UID, want)
	}
	if uid := secretToTenant(makeTenantSecret("dry-run", nil)).UID; uid != "" {
		t.Errorf("UID %q for a Secret without one", uid)
	}
}

// An object read before the UID changed is still good for an update.
func TestUpdateAcceptsTheFormerUID(t *testing.T) {
	sec := ownedSecret()
	r := newWriteOptionsREST(t, interceptor.Funcs{}, sec)
	ctx := request.WithNamespace(context.Background(), testNamespace)
	for _, uid := range []types.UID{sec.UID, tenantUID(sec.UID)} {
		in := secretToTenant(sec)
		in.UID = uid
		in.ResourceVersion = ""
		in.Data = map[string][]byte{"key": []byte(uid)}
		if _, _, err := r.Update(ctx, sec.Name, rest.DefaultUpdatedObjectInfo(in), nil, nil, false, &metav1.UpdateOptions{}); err != nil {
			t.Fatalf("UID %q: %v", uid, err)
		}
		live := &corev1.Secret{}
		if err := r.c.Get(ctx, client.ObjectKeyFromObject(sec), live); err != nil {
			t.Fatal(err)
		}
		if live.UID != sec.UID || len(live.OwnerReferences) != 1 || string(live.Data["key"]) != string(uid) {
			t.Errorf("UID %q: stored %v %v", uid, live.ObjectMeta, live.Data)
		}
	}
}

func TestDeletePreconditionNamesTheSecret(t *testing.T) {
	other := types.UID("0b0e6bb0-0000-4000-8000-000000000003")
	for given, want := range map[types.UID]types.UID{
		tenantUID(uidOfSecret): uidOfSecret,
		uidOfSecret:            uidOfSecret, // read before the UID changed
		other:                  other,       // left for the API server to refuse
	} {
		var got *metav1.DeleteOptions
		r := newWriteOptionsREST(t, interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, opts ...client.DeleteOption) error {
				got = captureTenantDeleteOptions(opts...)
				return nil
			},
		}, ownedSecret())
		ctx := request.WithNamespace(context.Background(), testNamespace)
		opts := &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &given}}
		if _, _, err := r.Delete(ctx, "owned", nil, opts); err != nil {
			t.Fatal(err)
		}
		if got == nil || got.Preconditions == nil || got.Preconditions.UID == nil || *got.Preconditions.UID != want {
			t.Errorf("precondition %q reached the Secret as %+v, want %q", given, got, want)
		}
		if *opts.Preconditions.UID != given {
			t.Errorf("the caller's options changed to %q", *opts.Preconditions.UID)
		}
	}
}
