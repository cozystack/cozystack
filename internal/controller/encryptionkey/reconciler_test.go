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

package encryptionkey

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	appsv1alpha1 "github.com/cozystack/cozystack/pkg/apis/apps/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const ns = "tenant-acme"

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// fakeDriver stands for a backend in tests of what the controller decides.
type fakeDriver struct {
	name      string
	usage     driver.Usage
	err       error
	projected int
}

func (d *fakeDriver) Name() string                { return d.name }
func (d *fakeDriver) Provisioners() []string      { return []string{"fake.csi"} }
func (d *fakeDriver) Setup(context.Context) error { return nil }
func (d *fakeDriver) Project(context.Context, driver.Key) error {
	d.projected++
	return nil
}
func (d *fakeDriver) Usage(context.Context, string) (driver.Usage, error) { return d.usage, d.err }
func (d *fakeDriver) ClaimsClass(sc *storagev1.StorageClass) (bool, string) {
	return sc.Provisioner == "fake.csi" && sc.Parameters["mode"] == "tenant-key", ""
}
func (d *fakeDriver) RawCiphertextClass(sc *storagev1.StorageClass) bool {
	return sc.Provisioner == "fake.csi" && sc.Parameters["mode"] == "raw-ciphertext"
}

// class is a StorageClass of the fake driver; a tenant-key one carries the
// mode label the class controller puts on it.
func class(name, mode string, ann ...string) *storagev1.StorageClass {
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "fake.csi", Parameters: map[string]string{}}
	if mode != "" {
		sc.Parameters["mode"] = mode
	}
	if mode == encryptionkey.ModeTenantKey {
		sc.Labels = map[string]string{encryptionkey.ModeLabel: encryptionkey.ModeTenantKey}
	}
	if len(ann) == 2 {
		sc.Annotations = map[string]string{ann[0]: ann[1]}
	}
	return sc
}

// tenant is the HelmRelease of the Tenant whose namespace is ns.
func tenant(values string) *helmv2.HelmRelease {
	hr := &helmv2.HelmRelease{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant-root", Name: "tenant-acme",
		Labels: map[string]string{appsv1alpha1.ApplicationKindLabel: "Tenant", appsv1alpha1.ApplicationNameLabel: "acme"},
	}}
	if values != "" {
		hr.Spec.Values = &apiextensionsv1.JSON{Raw: []byte(values)}
	}
	return hr
}

func state(s encryptionkey.State) string { return `{"encryption":{"state":"` + string(s) + `"}}` }

// keySecret is a key the controller wrote.
func keySecret(name string, ann map[string]string) *corev1.Secret {
	a := map[string]string{encryptionkey.KEKIDAnnotation: "kek1"}
	for k, v := range ann {
		a[k] = v
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, UID: types.UID("uid-" + name),
			Labels:      encryptionkey.Labels(),
			Annotations: a,
		},
		Type: encryptionkey.SecretType,
		Data: map[string][]byte{encryptionkey.KEKIDKey: []byte("kek1"), encryptionkey.KEKKey: []byte("a2VrLWJ5dGVz")},
	}
}

// foreignSecret is a Secret at name someone else wrote.
func foreignSecret(name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID("uid-foreign-" + name)},
		Data:       map[string][]byte{encryptionkey.WrappedKEKKey: []byte("d3JhcHBlZA==")},
	}
}

func claim(name, class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
}

func pv(name, namespace, class string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: class,
			ClaimRef:         &corev1.ObjectReference{Namespace: namespace, Name: "claim-" + name},
		},
	}
}

func attachment(name, pvName string, attached bool) *storagev1.VolumeAttachment {
	return &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       storagev1.VolumeAttachmentSpec{Attacher: "fake.csi", NodeName: name, Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pvName}},
		Status:     storagev1.VolumeAttachmentStatus{Attached: attached},
	}
}

func dataUpload(name, namespace, class, phase string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"spec":   map[string]any{"sourceNamespace": namespace, "csiSnapshot": map[string]any{"storageClass": class}},
		"status": map[string]any{"phase": phase},
	}}
	u.SetAPIVersion("velero.io/v2alpha1")
	u.SetKind("DataUpload")
	u.SetNamespace("cozy-velero")
	u.SetName(name)
	return u
}

type fixture struct {
	c        client.Client
	r        *Reconciler
	events   *record.FakeRecorder
	status   *Status
	clock    time.Time
	dataRead bool
	creates  int
}

func newFixture(t *testing.T, drivers []driver.Driver, objs ...client.Object) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, storagev1.AddToScheme, helmv2.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{events: record.NewFakeRecorder(32), clock: now}
	f.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					f.dataRead = true
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*corev1.SecretList); ok {
					f.dataRead = true
				}
				return c.List(ctx, list, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.Secret); ok {
					f.creates++
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	f.r = &Reconciler{
		Client: f.c, Reader: f.c, Drivers: drivers, VeleroNamespace: "cozy-velero",
		Recorder: f.events, Now: func() time.Time { return f.clock },
		Report: func(_ context.Context, s Status) { f.status = &s },
	}
	return f
}

func (f *fixture) reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	f.status = nil
	res, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: encryptionkey.SecretName}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// settle reconciles until nothing asks for an immediate requeue, as the
// controller's queue would.
func (f *fixture) settle(t *testing.T) ctrl.Result {
	t.Helper()
	for range 5 {
		res := f.reconcile(t)
		if !res.Requeue { //nolint:staticcheck // the controller still asks for an immediate requeue
			return res
		}
	}
	t.Fatal("the key never settled")
	return ctrl.Result{}
}

func (f *fixture) secret(t *testing.T, name string) *corev1.Secret {
	t.Helper()
	sec := &corev1.Secret{}
	err := f.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, sec)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return sec
}

func (f *fixture) setState(t *testing.T, s encryptionkey.State) {
	t.Helper()
	hr := &helmv2.HelmRelease{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: "tenant-root", Name: "tenant-acme"}, hr); err != nil {
		t.Fatal(err)
	}
	hr.Spec.Values = &apiextensionsv1.JSON{Raw: []byte(state(s))}
	if err := f.c.Update(context.Background(), hr); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) wantReason(t *testing.T, want encryptionkey.Reason) {
	t.Helper()
	if f.status == nil {
		t.Fatalf("no status reported, want %s", want)
	}
	if f.status.Reason != want {
		t.Fatalf("reason %s (%s), want %s", f.status.Reason, f.status.Message, want)
	}
	c := f.status.Condition()
	if c.Type != "EncryptionKey" || (c.Status == metav1.ConditionTrue) != want.Ready() {
		t.Errorf("condition %+v", c)
	}
}

func (f *fixture) drainEvents() string {
	var all []string
	for {
		select {
		case e := <-f.events.Events:
			all = append(all, e)
		default:
			return strings.Join(all, "\n")
		}
	}
}

// The tenant's first claim in a tenant-key class gets it a key, written
// once: further reconciles keep the same key.
func TestTheFirstTenantKeyClaimWritesTheKeyOnce(t *testing.T) {
	f := newFixture(t, nil, tenant(""), class("tk", "tenant-key"), class("plain", ""), claim("plain-disk", "plain"))
	f.settle(t)
	if f.secret(t, encryptionkey.SecretName) != nil {
		t.Fatal("a key was written for a claim in a plain class")
	}
	f.wantReason(t, encryptionkey.ReasonKeyMissing)

	if err := f.c.Create(context.Background(), claim("disk", "tk")); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	sec := f.secret(t, encryptionkey.SecretName)
	if sec == nil {
		t.Fatal("no key written")
	}
	f.wantReason(t, encryptionkey.ReasonKeyActive)
	if len(sec.Data) != 2 || len(sec.Data[encryptionkey.KEKKey]) == 0 || len(sec.Data[encryptionkey.KEKIDKey]) == 0 {
		t.Errorf("data keys of %v", sec.Data)
	}
	if !encryptionkey.Ours(sec.Name, sec.Labels) || sec.Labels[encryptionkey.VeleroExcludeLabel] != "true" {
		t.Errorf("labels %v", sec.Labels)
	}
	if f.status.KEKID != string(sec.Data[encryptionkey.KEKIDKey]) {
		t.Errorf("reported KEK ID %q, key %q", f.status.KEKID, sec.Data[encryptionkey.KEKIDKey])
	}
	kek := string(sec.Data[encryptionkey.KEKKey])
	f.settle(t)
	f.settle(t)
	if got := f.secret(t, encryptionkey.SecretName); string(got.Data[encryptionkey.KEKKey]) != kek || f.creates != 1 {
		t.Errorf("the key changed or was written again: %d creates", f.creates)
	}
}

// Two claims at once: the controller that loses the create reads the key
// the other wrote instead of failing or writing another.
func TestARacingCreateReadsTheWinnersKey(t *testing.T) {
	f := newFixture(t, nil, tenant(""), class("tk", "tenant-key"), claim("disk", "tk"))
	winner := keySecret(encryptionkey.SecretName, nil)
	inner := f.c
	f.r.Client = interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetName() == encryptionkey.SecretName {
				if err := c.Create(ctx, winner.DeepCopy()); err != nil {
					t.Fatal(err)
				}
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, obj.GetName())
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	if res := f.reconcile(t); !res.Requeue { //nolint:staticcheck // asserting the immediate requeue
		t.Fatalf("result %+v", res)
	}
	f.r.Client = inner
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyActive)
	if got := f.secret(t, encryptionkey.SecretName); string(got.Data[encryptionkey.KEKIDKey]) != "kek1" {
		t.Errorf("key %s", got.Data[encryptionkey.KEKIDKey])
	}
}

// Locked moves the key aside, unchanged; Active moves it back.
func TestLockAndUnlockMoveTheKey(t *testing.T) {
	f := newFixture(t, nil, tenant(state(encryptionkey.Locked)), class("tk", "tenant-key"), claim("disk", "tk"),
		keySecret(encryptionkey.SecretName, nil))
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyLocked)
	if f.secret(t, encryptionkey.SecretName) != nil {
		t.Fatal("the key is still under the name kubelet reads")
	}
	aside := f.secret(t, encryptionkey.DisabledSecretName)
	if aside == nil || string(aside.Data[encryptionkey.KEKKey]) != "a2VrLWJ5dGVz" || aside.Labels[encryptionkey.VeleroExcludeLabel] != "true" {
		t.Fatalf("moved key %+v", aside)
	}
	if !strings.Contains(f.drainEvents(), "EncryptionKeyLocked") {
		t.Error("no event for the lock")
	}

	f.setState(t, encryptionkey.Active)
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyActive)
	back := f.secret(t, encryptionkey.SecretName)
	if back == nil || f.secret(t, encryptionkey.DisabledSecretName) != nil || string(back.Data[encryptionkey.KEKKey]) != "a2VrLWJ5dGVz" {
		t.Fatalf("key after unlock %+v", back)
	}
	if f.creates != 2 {
		t.Errorf("%d Secrets created, want one per move", f.creates)
	}
}

// No key is written while the tenant is locked or destroyed.
func TestNoKeyIsWrittenUnlessActive(t *testing.T) {
	for _, s := range []encryptionkey.State{encryptionkey.Locked, encryptionkey.Destroyed} {
		f := newFixture(t, nil, tenant(state(s)), class("tk", "tenant-key"), claim("disk", "tk"))
		f.settle(t)
		if f.secret(t, encryptionkey.SecretName) != nil || f.secret(t, encryptionkey.DisabledSecretName) != nil {
			t.Errorf("%s: a key was written", s)
		}
	}
}

// Destroyed withholds the key at once and deletes it seven days later.
func TestDestroyWaitsOutTheGracePeriod(t *testing.T) {
	f := newFixture(t, nil, tenant(state(encryptionkey.Destroyed)), class("tk", "tenant-key"), claim("disk", "tk"),
		keySecret(encryptionkey.SecretName, nil))
	res := f.settle(t)
	f.wantReason(t, encryptionkey.ReasonDestroyPending)
	aside := f.secret(t, encryptionkey.DisabledSecretName)
	if aside == nil || f.secret(t, encryptionkey.SecretName) != nil {
		t.Fatal("the key was not withheld")
	}
	due := now.Add(encryptionkey.DeletionGrace)
	if at, ok := encryptionkey.DeletionAt(aside.Annotations); !ok || !at.Equal(due) {
		t.Errorf("deletion at %q", aside.Annotations[encryptionkey.DeletionAtAnnotation])
	}
	if !strings.Contains(f.status.Message, due.Format(time.RFC3339)) {
		t.Errorf("message %q does not carry the deletion time", f.status.Message)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > countRequeue {
		t.Errorf("requeue %v", res.RequeueAfter)
	}

	f.clock = due.Add(-time.Minute)
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonDestroyPending)
	if got := f.secret(t, encryptionkey.DisabledSecretName); got == nil || got.Annotations[encryptionkey.DeletionAtAnnotation] != aside.Annotations[encryptionkey.DeletionAtAnnotation] {
		t.Fatal("the deletion time moved or the key went early")
	}

	f.clock = due
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyDestroyed)
	if f.secret(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the key outlived its deletion time")
	}
	if !strings.Contains(f.drainEvents(), "EncryptionKeyDestroyed") {
		t.Error("no event for the deletion")
	}
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyDestroyed)
	if f.creates != 1 {
		t.Errorf("%d Secrets created after the key was destroyed", f.creates-1)
	}
}

// Active within the grace period cancels the destruction and brings the
// key back without its deletion time; Locked keeps it aside without one.
func TestActiveOrLockedCancelsADestroy(t *testing.T) {
	for _, s := range []encryptionkey.State{encryptionkey.Active, encryptionkey.Locked} {
		f := newFixture(t, nil, tenant(state(encryptionkey.Destroyed)), class("tk", "tenant-key"), claim("disk", "tk"),
			keySecret(encryptionkey.SecretName, nil))
		f.settle(t)
		f.clock = now.Add(encryptionkey.DeletionGrace - time.Hour)
		f.setState(t, s)
		f.settle(t)
		name, reason := encryptionkey.SecretName, encryptionkey.ReasonKeyActive
		if s == encryptionkey.Locked {
			name, reason = encryptionkey.DisabledSecretName, encryptionkey.ReasonKeyLocked
		}
		f.wantReason(t, reason)
		got := f.secret(t, name)
		if got == nil {
			t.Fatalf("%s: no key under %s", s, name)
		}
		if v, ok := got.Annotations[encryptionkey.DeletionAtAnnotation]; ok {
			t.Errorf("%s: deletion still scheduled at %s", s, v)
		}
		f.clock = now.Add(2 * encryptionkey.DeletionGrace)
		f.settle(t)
		if f.secret(t, name) == nil {
			t.Errorf("%s: a cancelled destruction went ahead", s)
		}
		if !strings.Contains(f.drainEvents(), "EncryptionKeyDestroyCancelled") {
			t.Errorf("%s: no event for the cancellation", s)
		}
	}
}

// A key due for deletion is kept while a volume under it is attached, and
// deleted once it is not.
func TestADueKeyWaitsForItsVolumesToClose(t *testing.T) {
	due := now.Add(-time.Minute).Format(time.RFC3339)
	f := newFixture(t, []driver.Driver{&fakeDriver{name: "blockstor-csi"}}, tenant(state(encryptionkey.Destroyed)), class("tk", "tenant-key"),
		keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: due}),
		pv("pv-a", ns, "tk"), attachment("node1-a", "pv-a", true))
	res := f.settle(t)
	f.wantReason(t, encryptionkey.ReasonVolumesOpen)
	if f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("deleted the key under an open volume")
	}
	if res.RequeueAfter != countRequeue {
		t.Errorf("requeue %v", res.RequeueAfter)
	}

	va := &storagev1.VolumeAttachment{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Name: "node1-a"}, va); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(context.Background(), va); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyDestroyed)
	if f.secret(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the key outlived its volumes")
	}
}

// A key is not deleted while the open volumes cannot be counted.
func TestADueKeyIsKeptWhileOpenVolumesAreUnknown(t *testing.T) {
	due := now.Add(-time.Minute).Format(time.RFC3339)
	f := newFixture(t, nil, tenant(state(encryptionkey.Destroyed)),
		keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: due}))
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*storagev1.StorageClassList); ok {
				return errors.New("no classes")
			}
			return c.List(ctx, list, opts...)
		},
	})
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonVolumesOpen)
	if f.status.OpenVolumes != nil {
		t.Errorf("open volumes %d", *f.status.OpenVolumes)
	}
	if f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("deleted the key without knowing its volumes were closed")
	}
}

// In the external mode the controller writes nothing: with no Secret it
// reports the key missing, with one it leaves it alone.
func TestTheExternalModeWritesNothing(t *testing.T) {
	f := newFixture(t, nil, tenant(`{"encryption":{"mode":"external","state":"Destroyed"}}`), class("tk", "tenant-key"), claim("disk", "tk"))
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonKeyMissing)
	if f.creates != 0 {
		t.Fatal("the controller wrote a key in the external mode")
	}

	if err := f.c.Create(context.Background(), foreignSecret(encryptionkey.SecretName)); err != nil {
		t.Fatal(err)
	}
	f.creates, f.dataRead = 0, false
	f.clock = now.Add(30 * 24 * time.Hour)
	f.settle(t)
	f.wantReason(t, encryptionkey.ReasonExternal)
	got := f.secret(t, encryptionkey.SecretName)
	if got == nil || f.secret(t, encryptionkey.DisabledSecretName) != nil || len(got.Labels) != 0 || len(got.Annotations) != 0 {
		t.Fatalf("the external key was touched: %+v", got)
	}
	if f.creates != 0 {
		t.Error("the controller wrote a key next to an external one")
	}
}

// A Secret at the key's name the controller did not write is left alone in
// the platform mode too, whatever the state, and its data is never read.
func TestAForeignKeyIsNeverTouched(t *testing.T) {
	for _, s := range []encryptionkey.State{encryptionkey.Active, encryptionkey.Locked, encryptionkey.Destroyed} {
		f := newFixture(t, nil, tenant(state(s)), class("tk", "tenant-key"), claim("disk", "tk"), foreignSecret(encryptionkey.SecretName))
		f.clock = now.Add(30 * 24 * time.Hour)
		f.settle(t)
		f.settle(t)
		if f.dataRead {
			t.Errorf("%s: the controller read a foreign Secret", s)
		}
		f.wantReason(t, encryptionkey.ReasonExternal)
		got := f.secret(t, encryptionkey.SecretName)
		if got == nil || len(got.Labels) != 0 || len(got.Annotations) != 0 || f.secret(t, encryptionkey.DisabledSecretName) != nil {
			t.Errorf("%s: the foreign key was touched: %+v", s, got)
		}
	}
}

// A foreign Secret under the disabled name stops a lock rather than being
// overwritten.
func TestAForeignSecretAsideStopsALock(t *testing.T) {
	f := newFixture(t, nil, tenant(state(encryptionkey.Locked)), keySecret(encryptionkey.SecretName, nil),
		foreignSecret(encryptionkey.DisabledSecretName))
	f.settle(t)
	if f.secret(t, encryptionkey.SecretName) == nil {
		t.Fatal("the key was moved over a foreign Secret")
	}
	if got := f.secret(t, encryptionkey.DisabledSecretName); got == nil || got.UID != "uid-foreign-"+encryptionkey.DisabledSecretName {
		t.Fatalf("the foreign Secret was replaced: %+v", got)
	}
	if !strings.Contains(f.drainEvents(), "EncryptionKeyNotMoved") {
		t.Error("no event for the blocked lock")
	}
}

// The status counts volumes, snapshots and raw-ciphertext copies from the
// drivers, attached volumes from the cluster, and completed Velero uploads
// of tenant-key claims, without reading the key's data.
func TestTheStatusCountsEverythingUnderTheKey(t *testing.T) {
	d := &fakeDriver{name: "blockstor-csi", usage: driver.Usage{Volumes: 4, Snapshots: 2, CiphertextCopies: 1}}
	f := newFixture(t, []driver.Driver{d}, tenant(""), keySecret(encryptionkey.SecretName, nil),
		class("tk", "tenant-key"), class("plain", ""),
		pv("pv-a", ns, "tk"), pv("pv-b", ns, "tk"), pv("pv-c", ns, "tk"), pv("pv-plain", ns, "plain"), pv("pv-other", "tenant-other", "tk"),
		attachment("node1-a", "pv-a", true), attachment("node2-a", "pv-a", true), attachment("node1-b", "pv-b", false),
		attachment("node1-plain", "pv-plain", true), attachment("node1-other", "pv-other", true),
		dataUpload("du1", ns, "tk", "Completed"), dataUpload("du2", ns, "tk", "InProgress"),
		dataUpload("du3", ns, "plain", "Completed"), dataUpload("du4", "tenant-other", "tk", "Completed"),
	)
	res := f.settle(t)
	if f.dataRead {
		t.Fatal("the controller read the key's data")
	}
	if res.RequeueAfter != countRequeue {
		t.Errorf("requeue %v", res.RequeueAfter)
	}
	f.wantReason(t, encryptionkey.ReasonKeyActive)
	got := map[string]*int{"volumes": f.status.Volumes, "open": f.status.OpenVolumes, "snapshots": f.status.Snapshots, "backups": f.status.CiphertextBackups}
	for k, want := range map[string]int{"volumes": 4, "open": 1, "snapshots": 2, "backups": 2} {
		if got[k] == nil || *got[k] != want {
			t.Errorf("%s = %v, want %d", k, got[k], want)
		}
	}
	if f.status.KEKID != "kek1" || f.status.Mode != encryptionkey.ModePlatform {
		t.Errorf("status %+v", f.status)
	}
	if d.projected != 1 {
		t.Errorf("projected %d times", d.projected)
	}
}

// A count that fails is unknown rather than zero.
func TestACountThatFailsIsUnknown(t *testing.T) {
	d := &fakeDriver{name: "blockstor-csi", err: errors.New("no blockstor")}
	f := newFixture(t, []driver.Driver{d}, tenant(""), keySecret(encryptionkey.SecretName, nil))
	f.settle(t)
	if f.status.Volumes != nil || f.status.Snapshots != nil || f.status.CiphertextBackups != nil {
		t.Errorf("counts after a failed count: %+v", f.status)
	}
	if f.status.OpenVolumes == nil || *f.status.OpenVolumes != 0 {
		t.Errorf("open volumes %v", f.status.OpenVolumes)
	}
}

// With the real blockstor-csi driver, the namespace's volumes are counted
// from what the driver records on blockstor's resource definitions.
func TestBlockstorCSIVolumesReachTheStatus(t *testing.T) {
	rd := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"extraProps": map[string]any{
			driver.BlockstorOwnerProp: ns,
			driver.BlockstorModeProp:  "tenant-key",
			driver.BlockstorKEKIDProp: "kek1",
		},
	}}}
	rd.SetAPIVersion("blockstor.org/v1alpha1")
	rd.SetKind("ResourceDefinition")
	rd.SetName("pvc-1")
	f := newFixture(t, nil, tenant(""), keySecret(encryptionkey.SecretName, nil), rd)
	f.r.Drivers = []driver.Driver{&driver.BlockstorCSI{Reader: f.c}}
	f.settle(t)
	if f.status.Volumes == nil || *f.status.Volumes != 1 || f.status.Snapshots == nil || *f.status.Snapshots != 0 {
		t.Fatalf("status %+v", f.status)
	}
}

// A namespace no Tenant owns is not looked after.
func TestANamespaceWithoutATenantIsLeftAlone(t *testing.T) {
	f := newFixture(t, nil, class("tk", "tenant-key"), claim("disk", "tk"))
	if res := f.reconcile(t); !res.IsZero() {
		t.Errorf("result %+v", res)
	}
	if f.status != nil || f.creates != 0 {
		t.Errorf("status %+v, %d creates", f.status, f.creates)
	}
}

// A Tenant's values that name an unknown state leave the key as it is.
func TestUnknownSettingsLeaveTheKeyAlone(t *testing.T) {
	f := newFixture(t, nil, tenant(`{"encryption":{"state":"Shredded"}}`), keySecret(encryptionkey.SecretName, nil))
	f.settle(t)
	if f.secret(t, encryptionkey.SecretName) == nil || f.secret(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the key moved on an unknown state")
	}
	if !strings.Contains(f.drainEvents(), "EncryptionSettingsUnreadable") {
		t.Error("no event for unreadable settings")
	}
}

// A crashed move is finished: the original is deleted and the copy stays.
func TestACrashedMoveIsFinished(t *testing.T) {
	disabled := keySecret(encryptionkey.DisabledSecretName, map[string]string{
		encryptionkey.MovedFromAnnotation: "uid-" + encryptionkey.SecretName,
	})
	f := newFixture(t, nil, tenant(state(encryptionkey.Locked)), keySecret(encryptionkey.SecretName, nil), disabled)
	f.settle(t)
	if f.secret(t, encryptionkey.SecretName) != nil || f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("the crashed move was not finished")
	}
	f.wantReason(t, encryptionkey.ReasonKeyLocked)
}

// Two keys neither copied from the other are left for an administrator.
func TestATangleIsReportedAndLeftAlone(t *testing.T) {
	f := newFixture(t, nil, tenant(""), keySecret(encryptionkey.SecretName, nil), keySecret(encryptionkey.DisabledSecretName, nil))
	f.settle(t)
	if f.secret(t, encryptionkey.SecretName) == nil || f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("deleted one of two unrelated keys")
	}
	if !strings.Contains(f.drainEvents(), "EncryptionKeyTangled") {
		t.Error("no event for the tangle")
	}
}

// A key Secret whose labels were removed gets them back, enabled or
// disabled, so a namespace backup never carries the key.
func TestTheKeyIsKeptOutOfVeleroBackups(t *testing.T) {
	for _, s := range []encryptionkey.State{encryptionkey.Active, encryptionkey.Locked} {
		name := encryptionkey.SecretName
		if s == encryptionkey.Locked {
			name = encryptionkey.DisabledSecretName
		}
		sec := keySecret(name, nil)
		delete(sec.Labels, encryptionkey.VeleroExcludeLabel)
		f := newFixture(t, nil, tenant(state(s)), sec)
		f.settle(t)
		if f.dataRead {
			t.Errorf("%s: the controller read the key's data", name)
		}
		if got := f.secret(t, name); got.Labels[encryptionkey.VeleroExcludeLabel] != "true" {
			t.Errorf("%s: labels %v", name, got.Labels)
		}
	}
}

// The namespace of a Tenant follows cozystack-api's rule.
func TestTenantNamespace(t *testing.T) {
	for _, tc := range [][3]string{
		{"tenant-root", "tenant-root", "tenant-root"},
		{"tenant-root", "tenant-acme", "tenant-acme"},
		{"tenant-acme", "tenant-dev", "tenant-acme-dev"},
	} {
		if got := tenantNamespace(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s/%s: %s, want %s", tc[0], tc[1], got, tc[2])
		}
	}
}

// Claims, attachments and Tenants requeue the key of their namespace.
func TestChangesRequeueTheirTenantsKey(t *testing.T) {
	f := newFixture(t, nil, pv("pv-a", ns, "tk"), pv("pv-unbound", "", "tk"))
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: encryptionkey.SecretName}}}
	if got := keyOfObject(context.Background(), claim("disk", "tk")); !reflect.DeepEqual(got, want) {
		t.Errorf("claim: %v", got)
	}
	if got := f.r.keyOfAttachment(context.Background(), attachment("node1-a", "pv-a", true)); !reflect.DeepEqual(got, want) {
		t.Errorf("attachment: %v", got)
	}
	if got := f.r.keyOfAttachment(context.Background(), attachment("node1", "pv-gone", true)); got != nil {
		t.Errorf("attachment of a missing volume: %v", got)
	}
	if got := keyOfRelease(context.Background(), tenant("")); !reflect.DeepEqual(got, want) {
		t.Errorf("tenant: %v", got)
	}
	other := tenant("")
	other.Labels[appsv1alpha1.ApplicationKindLabel] = "Postgres"
	if got := keyOfRelease(context.Background(), other); got != nil {
		t.Errorf("another application: %v", got)
	}
}
