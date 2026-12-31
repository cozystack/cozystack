// SPDX-License-Identifier: Apache-2.0

package keycontroller

import (
	"context"
	"flag"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	encryptionv1alpha1 "github.com/cozystack/cozystack/api/encryption/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const ns = "tenant-acme"

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// reached records every reason a test saw.
var reached = map[encryptionkey.Reason]bool{}

// TestMain fails a full run in which some condition reason is reached by no
// test, so a new reason comes with a test of its own.
func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 && flag.Lookup("test.run").Value.String() == "" {
		for _, r := range []encryptionkey.Reason{
			encryptionkey.ReasonKeyActive, encryptionkey.ReasonExternal, encryptionkey.ReasonKeyLocked,
			encryptionkey.ReasonDestroyPending, encryptionkey.ReasonVolumesOpen, encryptionkey.ReasonKeyDestroyed,
			encryptionkey.ReasonNewKeyBlocked, encryptionkey.ReasonModeChangeBlocked, encryptionkey.ReasonStateNotSupported,
			encryptionkey.ReasonKeyMissing, encryptionkey.ReasonKmsAccessDenied,
		} {
			if !reached[r] {
				fmt.Printf("no test reaches the reason %s\n", r)
				code = 1
			}
		}
	}
	os.Exit(code)
}

// fakeDriver reports fixed records and claims every class of its
// provisioner.
type fakeDriver struct {
	usage driver.Usage
	err   error
}

func (*fakeDriver) Name() string           { return "fake" }
func (*fakeDriver) Provisioners() []string { return []string{"fake.csi"} }
func (*fakeDriver) ClaimsClass(sc *storagev1.StorageClass) (bool, string) {
	return sc.Provisioner == "fake.csi", ""
}
func (*fakeDriver) RawCiphertextClass(*storagev1.StorageClass) bool       { return false }
func (d *fakeDriver) Usage(context.Context, string) (driver.Usage, error) { return d.usage, d.err }

// records is driver usage with n volumes recording each kek-id.
func records(ids ...string) driver.Usage {
	u := driver.Usage{KEKIDs: map[string]int{}}
	for _, id := range ids {
		u.Volumes++
		u.KEKIDs[id]++
	}
	return u
}

type fixture struct {
	t      *testing.T
	c      client.Client
	r      *Reconciler
	drv    *fakeDriver
	now    time.Time
	writes []string // "create <name>" and "delete <name>" of Secrets
	// failCreate, when set, answers every Secret create with this error.
	failCreate error
}

func newFixture(t *testing.T, objs ...client.Object) *fixture {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := encryptionv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, drv: &fakeDriver{usage: records()}, now: t0}
	f.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&encryptionv1alpha1.VolumeEncryptionKey{}).
		WithIndex(&corev1.Event{}, "reason", func(o client.Object) []string { return []string{o.(*corev1.Event).Reason} }).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
				if _, ok := o.(*corev1.Secret); ok {
					if f.failCreate != nil {
						return f.failCreate
					}
					f.writes = append(f.writes, "create "+o.GetName())
				}
				return c.Create(ctx, o, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.DeleteOption) error {
				if _, ok := o.(*corev1.Secret); ok {
					f.writes = append(f.writes, "delete "+o.GetName())
				}
				return c.Delete(ctx, o, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
				if _, ok := o.(*corev1.Secret); ok {
					t.Errorf("updated Secret %s; the admission policy lets nobody update a managed key", o.GetName())
				}
				return c.Update(ctx, o, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, o client.Object, p client.Patch, opts ...client.PatchOption) error {
				if _, ok := o.(*corev1.Secret); ok {
					t.Errorf("patched Secret %s; the admission policy lets nobody update a managed key", o.GetName())
				}
				return c.Patch(ctx, o, p, opts...)
			},
		}).Build()
	f.r = &Reconciler{Client: f.c, APIReader: f.c, Drivers: []driver.Driver{f.drv}, Grace: 7 * 24 * time.Hour, Now: func() time.Time { return f.now }}
	return f
}

func (f *fixture) reconcile() (ctrl.Result, error) {
	f.t.Helper()
	return f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: "default"}})
}

func (f *fixture) mustReconcile() ctrl.Result {
	f.t.Helper()
	res, err := f.reconcile()
	if err != nil {
		f.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func (f *fixture) secret(name string) *corev1.Secret {
	f.t.Helper()
	s := &corev1.Secret{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, s); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) encryptionKey() *encryptionv1alpha1.VolumeEncryptionKey {
	f.t.Helper()
	vk := &encryptionv1alpha1.VolumeEncryptionKey{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "default"}, vk); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		f.t.Fatal(err)
	}
	return vk
}

func (f *fixture) condition() *metav1.Condition {
	f.t.Helper()
	vk := f.encryptionKey()
	if vk == nil {
		f.t.Fatal("no VolumeEncryptionKey")
	}
	return meta.FindStatusCondition(vk.Status.Conditions, encryptionkey.ConditionType)
}

func (f *fixture) wantReason(want encryptionkey.Reason) *metav1.Condition {
	f.t.Helper()
	c := f.condition()
	reached[want] = true
	if c == nil || c.Reason != string(want) {
		f.t.Fatalf("condition %+v, want reason %s", c, want)
	}
	if wantStatus := map[bool]metav1.ConditionStatus{true: metav1.ConditionTrue, false: metav1.ConditionFalse}[want.Ready()]; c.Status != wantStatus {
		f.t.Fatalf("condition %s is %s, want %s", c.Reason, c.Status, wantStatus)
	}
	return c
}

func (f *fixture) setConfig(mode, state, generation string) {
	f.t.Helper()
	cm := &corev1.ConfigMap{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: encryptionkey.ConfigMapName}, cm); err != nil {
		f.t.Fatal(err)
	}
	cm.Data = map[string]string{"mode": mode, "state": state, "keyGeneration": generation}
	if err := f.c.Update(context.Background(), cm); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) add(objs ...client.Object) {
	f.t.Helper()
	for _, o := range objs {
		if err := f.c.Create(context.Background(), o); err != nil {
			f.t.Fatal(err)
		}
	}
	f.writes = nil
}

func config(mode, state, generation string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: encryptionkey.ConfigMapName, Namespace: ns},
		Data:       map[string]string{"mode": mode, "state": state, "keyGeneration": generation},
	}
}

func tenantKeyClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "replicated-tenant-key", Labels: map[string]string{encryptionkey.ModeLabel: encryptionkey.ModeTenantKey}},
		Provisioner: "fake.csi",
	}
}

func plainClass() *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "replicated"}, Provisioner: "fake.csi"}
}

func claim(name, class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(class)},
	}
}

// bound is a PV bound to claim in class, attached to a node when attached.
func bound(claimName, class string, attached bool) []client.Object {
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-" + claimName},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName: class,
			ClaimRef:         &corev1.ObjectReference{Namespace: ns, Name: claimName},
		},
	}
	va := &storagev1.VolumeAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "va-" + claimName},
		Spec: storagev1.VolumeAttachmentSpec{
			Attacher: "fake.csi",
			NodeName: "node1",
			Source:   storagev1.VolumeAttachmentSource{PersistentVolumeName: ptr.To(pv.Name)},
		},
		Status: storagev1.VolumeAttachmentStatus{Attached: attached},
	}
	return []client.Object{pv, va}
}

// platformKey is a key Secret the controller wrote, under name.
func platformKey(t *testing.T, name string, generation int) *corev1.Secret {
	t.Helper()
	s, err := encryptionkey.NewSecret(ns, generation)
	if err != nil {
		t.Fatal(err)
	}
	s.Name = name
	return s
}

func externalKey() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: encryptionkey.SecretName, Namespace: ns},
		Data:       map[string][]byte{"kek-id": []byte("tenant-own-1"), "kek": []byte("AAAA")},
	}
}

func sameKey(t *testing.T, a, b *corev1.Secret) {
	t.Helper()
	if a == nil || b == nil || string(a.Data["kek"]) != string(b.Data["kek"]) || string(a.Data["kek-id"]) != string(b.Data["kek-id"]) {
		t.Fatal("the key changed while it was moved")
	}
}

func wantWrites(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("Secret writes %q, want %q", got, want)
	}
}

// Without the ConfigMap the controller neither creates a key nor reports
// one, even under a tenant-key claim.
func TestNothingWithoutTheConfigMap(t *testing.T) {
	f := newFixture(t, tenantKeyClass(), claim("disk", "replicated-tenant-key"))
	f.mustReconcile()
	wantWrites(t, f.writes)
	if f.encryptionKey() != nil {
		t.Fatal("VolumeEncryptionKey written without the ConfigMap")
	}
}

// A class labelled tenant-key that no driver claims is not one: no driver
// would open its volumes under the key, so its claim gets no key.
func TestNoKeyForAClassNoDriverClaims(t *testing.T) {
	unclaimed := tenantKeyClass()
	unclaimed.Provisioner = "other.csi"
	f := newFixture(t, config("platform", "Active", "1"), unclaimed, claim("disk", "replicated-tenant-key"))
	f.mustReconcile()
	wantWrites(t, f.writes)
	f.wantReason(encryptionkey.ReasonKeyMissing)
}

// The first claim in a tenant-key class gets the namespace a key of the
// requested generation, with the labels the admission policies and Velero
// read, and only once.
func TestCreatesTheKeyOnTheFirstClaimOnce(t *testing.T) {
	f := newFixture(t, config("platform", "Active", "1"), tenantKeyClass(), plainClass(), claim("plain", "replicated"))
	f.mustReconcile()
	wantWrites(t, f.writes)
	f.wantReason(encryptionkey.ReasonKeyMissing)

	f.add(claim("disk", "replicated-tenant-key"))
	f.mustReconcile()
	f.mustReconcile()
	wantWrites(t, f.writes, "create "+encryptionkey.SecretName)
	s := f.secret(encryptionkey.SecretName)
	if !encryptionkey.Ours(s.Labels) || s.Labels[encryptionkey.VeleroExcludeLabel] != "true" {
		t.Fatalf("labels %v", s.Labels)
	}
	f.wantReason(encryptionkey.ReasonKeyActive)
	vk := f.encryptionKey()
	if vk.Status.KEKID != string(s.Data["kek-id"]) || vk.Status.KeyGeneration != 1 || vk.Status.Mode != "platform" {
		t.Fatalf("status %+v", vk.Status)
	}
	if vk.Labels[encryptionkey.VeleroExcludeLabel] != "true" {
		t.Fatalf("VolumeEncryptionKey labels %v", vk.Labels)
	}
}

// Two claims at once: the create that loses gets AlreadyExists, and the
// pass fails so the next one reads the key the other wrote, rather than
// overwriting it.
func TestTheLosingCreateWritesNothing(t *testing.T) {
	f := newFixture(t, config("platform", "Active", "1"), tenantKeyClass(), claim("disk", "replicated-tenant-key"))
	f.failCreate = apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, encryptionkey.SecretName)
	if _, err := f.reconcile(); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("got %v", err)
	}
	wantWrites(t, f.writes)
}

// Lock moves the Secret aside with its key unchanged, target first, and
// Active moves it back.
func TestLockAndActiveMoveTheSecret(t *testing.T) {
	key := platformKey(t, encryptionkey.SecretName, 1)
	f := newFixture(t, config("platform", "Locked", "1"), tenantKeyClass(), key)
	f.mustReconcile()
	wantWrites(t, f.writes, "create "+encryptionkey.DisabledSecretName, "delete "+encryptionkey.SecretName)
	if f.secret(encryptionkey.SecretName) != nil {
		t.Fatal("the key is still where kubelet finds it")
	}
	sameKey(t, key, f.secret(encryptionkey.DisabledSecretName))
	f.wantReason(encryptionkey.ReasonKeyLocked)
	if got := f.encryptionKey().Status.KEKID; got != string(key.Data["kek-id"]) {
		t.Fatalf("kekId %q", got)
	}

	f.writes = nil
	f.setConfig("platform", "Active", "1")
	f.mustReconcile()
	wantWrites(t, f.writes, "create "+encryptionkey.SecretName, "delete "+encryptionkey.DisabledSecretName)
	sameKey(t, key, f.secret(encryptionkey.SecretName))
	if f.secret(encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the moved-aside copy is left")
	}
	f.wantReason(encryptionkey.ReasonKeyActive)
}

// A crash between the two steps of a move leaves the key under both names;
// the next pass finishes the move towards the state asked for, whichever
// way the move was going.
func TestACrashInTheMiddleOfAMoveIsFinished(t *testing.T) {
	for _, state := range []string{"Locked", "Active"} {
		t.Run(state, func(t *testing.T) {
			active := platformKey(t, encryptionkey.SecretName, 1)
			disabled := active.DeepCopy()
			disabled.Name = encryptionkey.DisabledSecretName
			f := newFixture(t, config("platform", state, "1"), active, disabled)
			f.mustReconcile()
			keep, gone := encryptionkey.DisabledSecretName, encryptionkey.SecretName
			if state == "Active" {
				keep, gone = gone, keep
			}
			if f.secret(gone) != nil {
				t.Fatalf("%s is left", gone)
			}
			sameKey(t, active, f.secret(keep))
		})
	}
}

// Two different keys under the two names are not a move cut short, and
// neither is deleted.
func TestTwoDifferentKeysAreBothKept(t *testing.T) {
	f := newFixture(t, config("platform", "Active", "1"),
		platformKey(t, encryptionkey.SecretName, 1), platformKey(t, encryptionkey.DisabledSecretName, 1))
	if _, err := f.reconcile(); err == nil || !strings.Contains(err.Error(), "different keys") {
		t.Fatalf("got %v", err)
	}
	if f.secret(encryptionkey.SecretName) == nil || f.secret(encryptionkey.DisabledSecretName) == nil {
		t.Fatal("a key was deleted")
	}
}

// Destroy moves the key aside at once and records when it is due, the
// grace period from the setting ahead; it is deleted after that, not
// while a claim under it is attached, and the claims are listed.
func TestDestroyWaitsForTheGraceAndForOpenVolumes(t *testing.T) {
	key := platformKey(t, encryptionkey.SecretName, 1)
	objs := append([]client.Object{config("platform", "Destroyed", "1"), tenantKeyClass(), key},
		bound("vm-disk-system", "replicated-tenant-key", true)...)
	objs = append(objs, bound("vm-disk-plain", "replicated", true)...)
	objs = append(objs, bound("vm-disk-detached", "replicated-tenant-key", false)...)
	f := newFixture(t, objs...)
	f.r.Grace = 48 * time.Hour

	res := f.mustReconcile()
	wantWrites(t, f.writes, "create "+encryptionkey.DisabledSecretName, "delete "+encryptionkey.SecretName)
	f.wantReason(encryptionkey.ReasonDestroyPending)
	vk := f.encryptionKey()
	if vk.Status.DeletionAt == nil || !vk.Status.DeletionAt.Time.Equal(t0.Add(48*time.Hour)) {
		t.Fatalf("deletionAt %v", vk.Status.DeletionAt)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > resync {
		t.Fatalf("requeue %v", res.RequeueAfter)
	}

	f.writes = nil
	f.now = t0.Add(47 * time.Hour)
	f.mustReconcile()
	wantWrites(t, f.writes)
	f.wantReason(encryptionkey.ReasonDestroyPending)

	f.now = t0.Add(49 * time.Hour)
	f.mustReconcile()
	wantWrites(t, f.writes)
	c := f.wantReason(encryptionkey.ReasonVolumesOpen)
	if got := f.encryptionKey().Status.OpenVolumes; len(got) != 1 || got[0] != "vm-disk-system" {
		t.Fatalf("openVolumes %v", got)
	}
	if !strings.Contains(c.Message, "vm-disk-system") {
		t.Fatalf("message %q", c.Message)
	}

	va := &storagev1.VolumeAttachment{}
	if err := f.c.Get(context.Background(), types.NamespacedName{Name: "va-vm-disk-system"}, va); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Delete(context.Background(), va); err != nil {
		t.Fatal(err)
	}
	f.mustReconcile()
	wantWrites(t, f.writes, "delete "+encryptionkey.DisabledSecretName)
	f.wantReason(encryptionkey.ReasonKeyDestroyed)
	if f.secret(encryptionkey.SecretName) != nil || f.secret(encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the key survived its destroy")
	}
	if f.encryptionKey().Status.DeletionAt != nil {
		t.Fatal("deletionAt is left after the key is gone")
	}
}

// Active within the grace period drops the deletion time and moves the key
// back.
func TestActiveCancelsADestroy(t *testing.T) {
	key := platformKey(t, encryptionkey.SecretName, 1)
	f := newFixture(t, config("platform", "Destroyed", "1"), key)
	f.mustReconcile()
	f.setConfig("platform", "Active", "1")
	f.now = t0.Add(time.Hour)
	f.mustReconcile()
	sameKey(t, key, f.secret(encryptionkey.SecretName))
	f.wantReason(encryptionkey.ReasonKeyActive)
	if f.encryptionKey().Status.DeletionAt != nil {
		t.Fatal("deletionAt kept after the cancel")
	}
}

// A lost VolumeEncryptionKey during a destroy restarts the grace period rather
// than deleting the key early.
func TestALostVolumeEncryptionKeyRestartsTheGrace(t *testing.T) {
	f := newFixture(t, config("platform", "Destroyed", "1"), platformKey(t, encryptionkey.DisabledSecretName, 1))
	f.now = t0.Add(30 * 24 * time.Hour)
	f.mustReconcile()
	wantWrites(t, f.writes)
	f.wantReason(encryptionkey.ReasonDestroyPending)
}

// Every row of the key generation table, and a raised generation while a
// key exists.
func TestKeyGenerations(t *testing.T) {
	for _, tc := range []struct {
		name       string
		records    driver.Usage
		generation string
		key        bool
		want       encryptionkey.Reason
		wantGen    int
	}{
		{name: "no records", records: records(), generation: "3", want: encryptionkey.ReasonKeyActive, wantGen: 3},
		{name: "older records, higher generation", records: records("g1-aa", "g2-bb", "g2-bb"), generation: "3", want: encryptionkey.ReasonKeyActive, wantGen: 3},
		{name: "records of the same generation", records: records("g1-aa", "g2-bb"), generation: "2", want: encryptionkey.ReasonNewKeyBlocked},
		{name: "records of a higher generation", records: records("g3-aa"), generation: "2", want: encryptionkey.ReasonNewKeyBlocked},
		{name: "a kek-id not minted here", records: records("g1-aa", "tenant-own-1"), generation: "5", want: encryptionkey.ReasonModeChangeBlocked},
		{name: "raised while a key exists", records: records("g1-aa"), generation: "4", key: true, want: encryptionkey.ReasonKeyActive, wantGen: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{config("platform", "Active", tc.generation), tenantKeyClass(), claim("disk", "replicated-tenant-key")}
			if tc.key {
				objs = append(objs, platformKey(t, encryptionkey.SecretName, 1))
			}
			f := newFixture(t, objs...)
			f.drv.usage = tc.records
			f.mustReconcile()
			c := f.wantReason(tc.want)
			vk := f.encryptionKey()
			if tc.wantGen == 0 {
				wantWrites(t, f.writes)
				if tc.want == encryptionkey.ReasonNewKeyBlocked && !strings.Contains(c.Message, "volumes and snapshots") {
					t.Fatalf("message %q gives no count", c.Message)
				}
				return
			}
			if vk.Status.KeyGeneration != tc.wantGen {
				t.Fatalf("generation %d, want %d", vk.Status.KeyGeneration, tc.wantGen)
			}
			if !tc.key {
				wantWrites(t, f.writes, "create "+encryptionkey.SecretName)
			} else {
				wantWrites(t, f.writes)
			}
		})
	}
}

// A VolumeEncryptionKey deleted while the key is gone, or a namespace restored
// without its Secret, is rebuilt from the backend's records, and no key is
// minted while they hold a kek-id.
func TestRebuildsVolumeEncryptionKeyFromTheRecords(t *testing.T) {
	f := newFixture(t, config("platform", "Active", "1"), tenantKeyClass(), claim("disk", "replicated-tenant-key"))
	u := records("g1-aa", "g1-aa")
	u.Snapshots = 1
	f.drv.usage = u
	f.mustReconcile()
	wantWrites(t, f.writes)
	f.wantReason(encryptionkey.ReasonNewKeyBlocked)
	vk := f.encryptionKey()
	if vk.Status.Volumes != 2 || vk.Status.Snapshots != 1 || vk.Labels[encryptionkey.VeleroExcludeLabel] != "true" {
		t.Fatalf("VolumeEncryptionKey %+v", vk)
	}
}

// A mode change while a key exists is refused in both directions, and
// nothing is touched.
func TestModeChangesAreBlocked(t *testing.T) {
	t.Run("platform to external", func(t *testing.T) {
		key := platformKey(t, encryptionkey.SecretName, 1)
		f := newFixture(t, config("external", "Active", "1"), key)
		f.mustReconcile()
		wantWrites(t, f.writes)
		f.wantReason(encryptionkey.ReasonModeChangeBlocked)
		sameKey(t, key, f.secret(encryptionkey.SecretName))
	})
	t.Run("external to platform", func(t *testing.T) {
		f := newFixture(t, config("platform", "Destroyed", "1"), tenantKeyClass(), claim("disk", "replicated-tenant-key"), externalKey())
		f.mustReconcile()
		wantWrites(t, f.writes)
		f.wantReason(encryptionkey.ReasonModeChangeBlocked)
		if f.secret(encryptionkey.SecretName) == nil {
			t.Fatal("the external key was removed")
		}
	})
}

// The external mode never writes a Secret: it reports the key, a missing
// key, a state it cannot carry out and a KMS refusal the node plugin
// reported.
func TestTheExternalMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		objs  []client.Object
		want  encryptionkey.Reason
	}{
		{"key in place", "Active", []client.Object{externalKey()}, encryptionkey.ReasonExternal},
		{"no key", "Active", nil, encryptionkey.ReasonKeyMissing},
		{"locked", "Locked", []client.Object{externalKey()}, encryptionkey.ReasonStateNotSupported},
		{"destroyed", "Destroyed", []client.Object{externalKey()}, encryptionkey.ReasonStateNotSupported},
		{"KMS refused", "Active", []client.Object{externalKey(), &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "virt-launcher.1", Namespace: ns},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: ns, Name: "virt-launcher"},
			Reason:         "KmsAccessDenied",
			Message:        "the KMS answered 403",
			LastTimestamp:  metav1.NewTime(t0),
		}}, encryptionkey.ReasonKmsAccessDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := append([]client.Object{config("external", tc.state, "1"), tenantKeyClass(), claim("disk", "replicated-tenant-key")}, tc.objs...)
			f := newFixture(t, objs...)
			f.mustReconcile()
			wantWrites(t, f.writes)
			f.wantReason(tc.want)
			if vk := f.encryptionKey(); vk.Status.KEKID != "" {
				t.Fatalf("kekId %q read from an external key", vk.Status.KEKID)
			}
		})
	}
}

// Without every driver's records the generation guard cannot hold, so no
// key is created.
func TestNoKeyWithoutTheRecords(t *testing.T) {
	f := newFixture(t, config("platform", "Active", "1"), tenantKeyClass(), claim("disk", "replicated-tenant-key"))
	f.drv.err = apierrors.NewServiceUnavailable("blockstor")
	if _, err := f.reconcile(); err == nil {
		t.Fatal("reconciled without the records")
	}
	wantWrites(t, f.writes)
}

// Locked and Destroyed with no key create none.
func TestNoKeyIsCreatedOutsideActive(t *testing.T) {
	for state, want := range map[string]encryptionkey.Reason{"Locked": encryptionkey.ReasonKeyLocked, "Destroyed": encryptionkey.ReasonKeyDestroyed} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t, config("platform", state, "1"), tenantKeyClass(), claim("disk", "replicated-tenant-key"))
			f.mustReconcile()
			wantWrites(t, f.writes)
			f.wantReason(want)
		})
	}
}

// A value the controller does not know does nothing.
func TestAnUnknownValueDoesNothing(t *testing.T) {
	f := newFixture(t, config("platform", "Frozen", "1"), platformKey(t, encryptionkey.SecretName, 1))
	f.mustReconcile()
	wantWrites(t, f.writes)
	if f.encryptionKey() != nil {
		t.Fatal("VolumeEncryptionKey written for an unknown state")
	}
}

// blockstorFixture runs the controller with blockstor-csi over the
// resource definitions given, each a KEK ID and phase as blockstor-csi
// records them, and one claim in a tenant-key class blockstor-csi claims.
func blockstorFixture(t *testing.T, state, generation string, records map[string][2]string) *fixture {
	t.Helper()
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "blockstor-tenant-key", Labels: map[string]string{encryptionkey.ModeLabel: encryptionkey.ModeTenantKey}},
		Provisioner: driver.BlockstorCSIProvisioner,
		Parameters: map[string]string{
			driver.BlockstorEncryptionParam:                  encryptionkey.ModeTenantKey,
			"csi.storage.k8s.io/node-stage-secret-name":      encryptionkey.SecretName,
			"csi.storage.k8s.io/node-stage-secret-namespace": "${pvc.namespace}",
		},
	}
	f := newFixture(t, config("platform", state, generation), sc, claim("disk", sc.Name))
	var rds []client.Object
	for name, r := range records {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"extraProps": map[string]any{
			driver.BlockstorOwnerProp: ns,
			driver.BlockstorModeProp:  driver.BlockstorTenantKey,
			driver.BlockstorKEKIDProp: r[0],
			driver.BlockstorPhaseProp: r[1],
		}}}}
		u.SetAPIVersion("blockstor.org/v1alpha1")
		u.SetKind("ResourceDefinition")
		u.SetName(name)
		rds = append(rds, u)
	}
	reader := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(rds...).Build()
	f.r.Drivers = []driver.Driver{&driver.BlockstorCSI{Reader: reader}}
	return f
}

// A claim made while no key exists gets a volume no node can stage, which
// blockstor-csi records with an unset KEK ID. It holds no data, so it does
// not stand in the way of the key it waits for: neither after a lock, nor
// after a destroy once keyGeneration is raised above the old volumes'.
func TestAVolumeNeverStagedDoesNotBlockItsKey(t *testing.T) {
	t.Run("locked, a claim, then active", func(t *testing.T) {
		f := blockstorFixture(t, "Locked", "1", map[string][2]string{"pvc-disk": {driver.BlockstorUnset, "new"}})
		f.mustReconcile()
		wantWrites(t, f.writes)
		f.wantReason(encryptionkey.ReasonKeyLocked)

		f.setConfig("platform", "Active", "1")
		f.mustReconcile()
		wantWrites(t, f.writes, "create "+encryptionkey.SecretName)
		f.wantReason(encryptionkey.ReasonKeyActive)
		if vk := f.encryptionKey(); vk.Status.Volumes != 1 {
			t.Fatalf("volumes %d, want 1", vk.Status.Volumes)
		}
	})
	t.Run("destroyed, a claim, then a higher generation", func(t *testing.T) {
		old := map[string][2]string{"pvc-old": {"g1-aa", "ready"}, "pvc-disk": {driver.BlockstorUnset, "new"}}
		f := blockstorFixture(t, "Active", "1", old)
		f.mustReconcile()
		wantWrites(t, f.writes)
		f.wantReason(encryptionkey.ReasonNewKeyBlocked)

		f.setConfig("platform", "Active", "2")
		f.mustReconcile()
		wantWrites(t, f.writes, "create "+encryptionkey.SecretName)
		f.wantReason(encryptionkey.ReasonKeyActive)
		if vk := f.encryptionKey(); vk.Status.KeyGeneration != 2 || vk.Status.Volumes != 2 {
			t.Fatalf("status %+v", vk.Status)
		}
	})
}

// Next to a volume never staged, a volume under a key still blocks the
// new one as before, and so does one that may hold data under a key it
// records no ID of.
func TestAVolumeNeverStagedLeavesTheOtherGuardsInPlace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record [2]string
		want   encryptionkey.Reason
	}{
		{name: "a key of the same generation", record: [2]string{"g1-aa", "ready"}, want: encryptionkey.ReasonNewKeyBlocked},
		{name: "an external key", record: [2]string{"tenant-own-1", "ready"}, want: encryptionkey.ReasonModeChangeBlocked},
		{name: "restored ciphertext", record: [2]string{driver.BlockstorUnset, "raw-restore"}, want: encryptionkey.ReasonNewKeyBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := blockstorFixture(t, "Active", "1", map[string][2]string{"pvc-disk": {driver.BlockstorUnset, "new"}, "pvc-other": tc.record})
			f.mustReconcile()
			wantWrites(t, f.writes)
			f.wantReason(tc.want)
		})
	}
}

type recordingQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added, later []reconcile.Request
}

func (q *recordingQueue) Add(r reconcile.Request) { q.added = append(q.added, r) }
func (q *recordingQueue) AddAfter(r reconcile.Request, _ time.Duration) {
	q.later = append(q.later, r)
}

// A deleted PersistentVolume has its claim's namespace looked at at once and
// again later, when the backend's record of it is gone too.
func TestADeletedVolumeRequeuesItsNamespace(t *testing.T) {
	pv := &corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Namespace: ns, Name: "disk"}}}
	q := &recordingQueue{}
	volumeDeleted(context.Background(), event.DeleteEvent{Object: pv}, q)
	want := requestFor(ns)
	if !reflect.DeepEqual(q.added, want) || !reflect.DeepEqual(q.later, want) {
		t.Fatalf("added %v, later %v, want %v both", q.added, q.later, want)
	}
	q = &recordingQueue{}
	volumeDeleted(context.Background(), event.DeleteEvent{Object: &corev1.PersistentVolume{}}, q)
	if len(q.added)+len(q.later) != 0 {
		t.Fatalf("an unbound PV queued %v %v", q.added, q.later)
	}
}
