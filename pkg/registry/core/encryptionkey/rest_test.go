// SPDX-License-Identifier: Apache-2.0

package encryptionkey

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternal "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/cozystack/cozystack/pkg/apis/core/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const ns = "tenant-acme"

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fixture struct {
	c      client.Client
	r      *REST
	set    *SetREST
	lock   *StateREST
	unlock *StateREST
	ctx    context.Context
	writes []string
	// beforePatch runs ahead of every patch, to change the Secret in flight.
	beforePatch func(client.WithWatch)
	// beforeDelete runs ahead of every delete.
	beforeDelete func(client.WithWatch, client.Object)
}

// fakeKEK is the KEK the fixture generates; its wrapping is a readable
// stand-in, because the real one costs an Argon2id with 64 MiB per call.
// TestRealWrapping runs the real one.
const fakeKEK = "kek-0123456789abcdef0123456789ab"

func fakeWrap(kek []byte, kekID string, s encryptionkey.Secret) (string, string, error) {
	return "c2FsdA==", string(kek) + "|" + kekID + "|" + string(s.Value), nil
}

func fakeUnwrap(data map[string][]byte) ([]byte, error) {
	parts := strings.Split(string(data[encryptionkey.WrappedKEKKey]), "|")
	value := data[encryptionkey.PassphraseKey]
	if string(data[encryptionkey.WrapKey]) == encryptionkey.WrapRawKey {
		value = data[encryptionkey.RawKeyKey]
	}
	if len(parts) != 3 || parts[1] != string(data[encryptionkey.KEKIDKey]) || parts[2] != string(value) {
		return nil, encryptionkey.ErrUnwrap
	}
	return []byte(parts[0]), nil
}

func newFixture(t *testing.T, enabled bool, objs ...client.Object) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	f := &fixture{}
	uids := 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				f.writes = append(f.writes, "create "+obj.GetName())
				if obj.GetUID() == "" {
					uids++
					obj.SetUID(types.UID(fmt.Sprintf("uid-%d", uids)))
				}
				return c.Create(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				f.writes = append(f.writes, "patch "+obj.GetName())
				if f.beforePatch != nil {
					f.beforePatch(c)
				}
				return c.Patch(ctx, obj, p, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				f.writes = append(f.writes, "delete "+obj.GetName())
				if f.beforeDelete != nil {
					f.beforeDelete(c, obj)
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
	f.c = c
	var drivers []driver.Driver
	if enabled {
		drivers = []driver.Driver{&driver.BlockstorCSI{}}
	}
	f.r = NewREST(c, drivers)
	f.r.now = func() time.Time { return now }
	n := 0
	f.r.newKEKID = func() (string, error) { n++; return fmt.Sprintf("kek%d", n), nil }
	f.r.newKEK = func() ([]byte, error) { return []byte(fakeKEK), nil }
	f.r.wrapFn, f.r.unwrapFn = fakeWrap, fakeUnwrap
	f.set = NewSetREST(f.r)
	f.lock = NewLockREST(f.r)
	f.unlock = NewUnlockREST(f.r)
	f.ctx = request.WithUser(request.WithNamespace(context.Background(), ns), &user.DefaultInfo{Name: "jane@example.org"})
	return f
}

func setRequest(passphrase, resourceVersion string) *corev1alpha1.EncryptionKeyRequest {
	req := &corev1alpha1.EncryptionKeyRequest{Spec: corev1alpha1.EncryptionKeyRequestSpec{Passphrase: passphrase}}
	if resourceVersion != "" {
		req.Spec.Preconditions = &corev1alpha1.EncryptionKeyRequestPreconditions{ResourceVersion: resourceVersion}
	}
	return req
}

func (f *fixture) secretNamed(t *testing.T, name string) *corev1.Secret {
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

func (f *fixture) secret(t *testing.T) *corev1.Secret {
	t.Helper()
	sec := f.secretNamed(t, encryptionkey.SecretName)
	if sec == nil {
		t.Fatal("no enabled key Secret")
	}
	return sec
}

func (f *fixture) setSpec(t *testing.T, spec corev1alpha1.EncryptionKeyRequestSpec) *corev1alpha1.EncryptionKeyRequest {
	t.Helper()
	out, err := f.set.Create(f.ctx, encryptionkey.Name, &corev1alpha1.EncryptionKeyRequest{Spec: spec}, nil, &metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	return out.(*corev1alpha1.EncryptionKeyRequest)
}

func (f *fixture) mustSet(t *testing.T, passphrase string) *corev1alpha1.EncryptionKeyRequest {
	t.Helper()
	return f.setSpec(t, corev1alpha1.EncryptionKeyRequestSpec{Passphrase: passphrase})
}

func (f *fixture) key(t *testing.T) *corev1alpha1.EncryptionKey {
	t.Helper()
	out, err := f.r.Get(f.ctx, encryptionkey.Name, &metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return out.(*corev1alpha1.EncryptionKey)
}

func (f *fixture) annotate(t *testing.T, name string, kv ...string) {
	t.Helper()
	sec := f.secretNamed(t, name)
	for i := 0; i+1 < len(kv); i += 2 {
		sec.Annotations[kv[i]] = kv[i+1]
	}
	if err := f.c.Update(context.Background(), sec); err != nil {
		t.Fatal(err)
	}
}

// counted records the controller's counts, all zero unless given.
func (f *fixture) counted(t *testing.T, name string, kv ...string) {
	t.Helper()
	all := []string{
		encryptionkey.VolumesAnnotation, "0", encryptionkey.OpenVolumesAnnotation, "0",
		encryptionkey.SnapshotsAnnotation, "0", encryptionkey.CiphertextBackupsAnnotation, "0",
	}
	f.annotate(t, name, append(all, kv...)...)
}

// reason is the stable reason a refusal carries.
func reason(err error) corev1alpha1.EncryptionKeyReason {
	status, ok := err.(apierrors.APIStatus)
	if !ok || status.Status().Details == nil {
		return ""
	}
	for _, c := range status.Status().Details.Causes {
		switch r := corev1alpha1.EncryptionKeyReason(c.Type); r {
		case corev1alpha1.EncryptionKeyReasonKeyNotSet, corev1alpha1.EncryptionKeyReasonKeyLocked, corev1alpha1.EncryptionKeyReasonKeyPendingDeletion,
			corev1alpha1.EncryptionKeyReasonVolumesOpen, corev1alpha1.EncryptionKeyReasonKeyInUse, corev1alpha1.EncryptionKeyReasonPreconditionFailed,
			corev1alpha1.EncryptionKeyReasonKmsNotImplemented:
			return r
		}
	}
	return ""
}

func TestSetRefusedWithoutADriver(t *testing.T) {
	f := newFixture(t, false)
	_, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("first-passphrase", ""), nil, &metav1.CreateOptions{})
	status, ok := err.(apierrors.APIStatus)
	if !ok || status.Status().Code != http.StatusMethodNotAllowed || !strings.Contains(err.Error(), "blockstor-csi") {
		t.Fatalf("got %v, want 405 naming the driver", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

func TestSetValidatesTheRequest(t *testing.T) {
	f := newFixture(t, true)
	if _, err := f.set.Create(f.ctx, "other", setRequest("first-passphrase", ""), nil, &metav1.CreateOptions{}); !apierrors.IsBadRequest(err) {
		t.Fatalf("name other: got %v, want bad request", err)
	}
	for name, spec := range map[string]corev1alpha1.EncryptionKeyRequestSpec{
		"nothing":          {},
		"short passphrase": {Passphrase: "short"},
		"both":             {Passphrase: "first-passphrase", RawKey: rawKey(1)},
		"raw key of 31":    {RawKey: base64.StdEncoding.EncodeToString(make([]byte, 31))},
		"raw key not b64":  {RawKey: "not base64 at all!"},
	} {
		_, err := f.set.Create(f.ctx, encryptionkey.Name, &corev1alpha1.EncryptionKeyRequest{Spec: spec}, nil, &metav1.CreateOptions{})
		if !apierrors.IsInvalid(err) {
			t.Errorf("%s: got %v, want invalid", name, err)
		}
		if spec.RawKey != "" && strings.Contains(err.Error(), spec.RawKey) {
			t.Errorf("%s: the error repeats the raw key", name)
		}
	}
	_, err := f.set.Create(f.ctx, encryptionkey.Name, &corev1alpha1.EncryptionKeyRequest{Spec: corev1alpha1.EncryptionKeyRequestSpec{
		KMSRef: &corev1alpha1.EncryptionKeyKMSReference{Name: "vault"},
	}}, nil, &metav1.CreateOptions{})
	if !apierrors.IsInvalid(err) || reason(err) != corev1alpha1.EncryptionKeyReasonKmsNotImplemented {
		t.Fatalf("kmsRef: got %v (%s), want KmsNotImplemented", err, reason(err))
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

func rawKey(b byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, encryptionkey.RawKeySize))
}

func TestFirstSetGeneratesAWrappedKEKAndReturnsNoSecret(t *testing.T) {
	f := newFixture(t, true)
	ans := f.mustSet(t, "first-passphrase")
	if ans.Spec.Passphrase != "" || ans.Status.KEKID != "kek1" || !ans.Status.SetAt.Equal(&metav1.Time{Time: now}) {
		t.Fatalf("answer %+v", ans)
	}
	sec := f.secret(t)
	if sec.Type != encryptionkey.SecretType || sec.Labels[encryptionkey.KeyLabel] != "true" {
		t.Fatalf("secret type %q labels %v", sec.Type, sec.Labels)
	}
	want := map[string]string{
		encryptionkey.KEKIDKey:      "kek1",
		encryptionkey.WrapKey:       encryptionkey.WrapPassphrase,
		encryptionkey.PassphraseKey: "first-passphrase",
		encryptionkey.SaltKey:       "c2FsdA==",
		encryptionkey.WrappedKEKKey: fakeKEK + "|kek1|first-passphrase",
	}
	if len(sec.Data) != len(want) {
		t.Fatalf("data keys %v", sec.Data)
	}
	for k, v := range want {
		if string(sec.Data[k]) != v {
			t.Errorf("data %s = %q, want %q", k, sec.Data[k], v)
		}
	}
	if sec.Annotations[encryptionkey.SetByAnnotation] != "jane@example.org" || sec.Annotations[encryptionkey.KEKIDAnnotation] != "kek1" ||
		sec.Annotations[encryptionkey.WrapParamsAnnotation] != encryptionkey.WrapParams() {
		t.Fatalf("annotations %v", sec.Annotations)
	}
	if strings.Join(f.writes, ";") != "create "+encryptionkey.SecretName {
		t.Fatalf("writes %v", f.writes)
	}
	st := f.key(t).Status
	if st.State != corev1alpha1.EncryptionKeyEnabled || st.KEKID != "kek1" || st.Wrap != corev1alpha1.EncryptionKeyWrapPassphrase || st.SetBy != "jane@example.org" {
		t.Fatalf("status %+v", st)
	}
}

// A new passphrase, or a switch to a raw key and back, re-wraps the same KEK
// under the same ID, so nothing encrypted under it needs to change.
func TestSetRewrapsTheSameKEK(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.writes = nil
	if ans := f.setSpec(t, corev1alpha1.EncryptionKeyRequestSpec{RawKey: rawKey(3)}); ans.Status.KEKID != "kek1" {
		t.Fatalf("answer %+v", ans)
	}
	if strings.Join(f.writes, ";") != "patch "+encryptionkey.SecretName {
		t.Fatalf("writes %v", f.writes)
	}
	sec := f.secret(t)
	if string(sec.Data[encryptionkey.WrapKey]) != encryptionkey.WrapRawKey || string(sec.Data[encryptionkey.RawKeyKey]) != rawKey(3) {
		t.Fatalf("data %v", sec.Data)
	}
	if _, kept := sec.Data[encryptionkey.PassphraseKey]; kept {
		t.Fatal("the passphrase stayed beside the raw key")
	}
	if _, kept := sec.Annotations[encryptionkey.WrapParamsAnnotation]; kept {
		t.Fatal("Argon2id parameters recorded for a raw key")
	}
	if kek, err := fakeUnwrap(sec.Data); err != nil || string(kek) != fakeKEK {
		t.Fatalf("KEK after the switch: %q %v", kek, err)
	}
	if st := f.key(t).Status; st.KEKID != "kek1" || st.Wrap != corev1alpha1.EncryptionKeyWrapRawKey {
		t.Fatalf("status %+v", st)
	}

	f.mustSet(t, "second-passphrase")
	sec = f.secret(t)
	if _, kept := sec.Data[encryptionkey.RawKeyKey]; kept || string(sec.Data[encryptionkey.PassphraseKey]) != "second-passphrase" {
		t.Fatalf("data %v", sec.Data)
	}
	if kek, err := fakeUnwrap(sec.Data); err != nil || string(kek) != fakeKEK || string(sec.Data[encryptionkey.KEKIDKey]) != "kek1" {
		t.Fatalf("KEK after the second set: %q %v", kek, err)
	}
}

// The real wrapping, end to end: what the API writes is what the node
// plugin unwraps, across a change of passphrase and of method.
func TestRealWrapping(t *testing.T) {
	f := newFixture(t, true)
	f.r.newKEK, f.r.wrapFn, f.r.unwrapFn = encryptionkey.NewKEK, encryptionkey.Wrap, encryptionkey.Unwrap
	f.setSpec(t, corev1alpha1.EncryptionKeyRequestSpec{RawKey: rawKey(5)})
	first, err := encryptionkey.Unwrap(f.secret(t).Data)
	if err != nil {
		t.Fatal(err)
	}
	f.mustSet(t, "correct horse battery staple")
	sec := f.secret(t)
	again, err := encryptionkey.Unwrap(sec.Data)
	if err != nil || !bytes.Equal(first, again) {
		t.Fatalf("KEK changed across the set: %v", err)
	}
	for k, v := range sec.Data {
		if !utf8.Valid(v) {
			t.Errorf("data %s is not UTF-8, which kubelet refuses", k)
		}
	}
}

func TestSetOfAKeyThatDoesNotUnwrapIsLeftToAnAdministrator(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	sec := f.secret(t)
	sec.Data[encryptionkey.PassphraseKey] = []byte("edited-by-hand")
	if err := f.c.Update(context.Background(), sec); err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	_, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", ""), nil, &metav1.CreateOptions{})
	if !apierrors.IsInternalError(err) || !strings.Contains(err.Error(), "administrator") || strings.Contains(err.Error(), "edited-by-hand") {
		t.Fatalf("got %v", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

func TestSetConflictsOnAStalePrecondition(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.writes = nil
	_, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", "999999"), nil, &metav1.CreateOptions{})
	if !apierrors.IsConflict(err) || reason(err) != corev1alpha1.EncryptionKeyReasonPreconditionFailed {
		t.Fatalf("got %v, want PreconditionFailed", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

func TestSetRefusesASecretItDidNotWrite(t *testing.T) {
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: encryptionkey.SecretName, Namespace: ns}}
	f := newFixture(t, true, foreign)
	_, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("first-passphrase", ""), nil, &metav1.CreateOptions{})
	if !apierrors.IsConflict(err) {
		t.Fatalf("got %v, want conflict", err)
	}
	if _, err := f.r.Get(f.ctx, encryptionkey.Name, &metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("get: got %v, want not found", err)
	}
}

func TestDryRunSetWritesNothing(t *testing.T) {
	f := newFixture(t, true)
	opts := &metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	if _, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("first-passphrase", ""), nil, opts); err != nil {
		t.Fatal(err)
	}
	f.mustSet(t, "first-passphrase")
	f.writes = nil
	if _, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", ""), nil, opts); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

func TestSetConflictsWhenTheSecretChangesInFlight(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.beforePatch = func(c client.WithWatch) {
		sec := &corev1.Secret{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: encryptionkey.SecretName}, sec); err != nil {
			t.Fatal(err)
		}
		sec.Annotations[encryptionkey.VolumesAnnotation] = "1"
		if err := c.Update(context.Background(), sec); err != nil {
			t.Fatal(err)
		}
	}
	_, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", ""), nil, &metav1.CreateOptions{})
	if !apierrors.IsConflict(err) {
		t.Fatalf("got %v, want conflict", err)
	}
	if got := string(f.secret(t).Data[encryptionkey.PassphraseKey]); got != "first-passphrase" {
		t.Fatalf("current passphrase %q after a refused set", got)
	}
}

func TestListShowsTheKeyOnlyOnceSet(t *testing.T) {
	f := newFixture(t, true)
	out, err := f.r.List(f.ctx, &metainternal.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(out.(*corev1alpha1.EncryptionKeyList).Items); n != 0 {
		t.Fatalf("%d keys before any set", n)
	}
	f.mustSet(t, "first-passphrase")
	out, err = f.r.List(f.ctx, &metainternal.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items := out.(*corev1alpha1.EncryptionKeyList).Items
	if len(items) != 1 || items[0].Name != encryptionkey.Name || items[0].ResourceVersion == "" {
		t.Fatalf("items %+v", items)
	}
}

func (f *fixture) doLock(t *testing.T, s *StateREST, rv string) (*corev1alpha1.EncryptionKey, error) {
	t.Helper()
	body := &corev1alpha1.EncryptionKey{}
	body.ResourceVersion = rv
	out, err := s.Create(f.ctx, encryptionkey.Name, body, nil, &metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	return out.(*corev1alpha1.EncryptionKey), nil
}

// Locking withholds the key from kubelet by moving it off the one name a
// StorageClass gives kubelet, data and salt untouched; unlocking moves it
// back.
func TestLockMovesTheKeyOutOfKubeletsReachAndUnlockBringsItBack(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	before := f.secret(t)
	key, err := f.doLock(t, f.lock, "")
	if err != nil {
		t.Fatal(err)
	}
	if key.Status.State != corev1alpha1.EncryptionKeyDisabled || key.Status.KEKID != "kek1" {
		t.Fatalf("locked status %+v", key.Status)
	}
	if f.secretNamed(t, encryptionkey.SecretName) != nil {
		t.Fatal("the enabled Secret is still there")
	}
	held := f.secretNamed(t, encryptionkey.DisabledSecretName)
	if held == nil || string(held.Data[encryptionkey.SaltKey]) != string(before.Data[encryptionkey.SaltKey]) ||
		string(held.Data[encryptionkey.PassphraseKey]) != "first-passphrase" || held.Type != encryptionkey.SecretType {
		t.Fatalf("disabled Secret %+v", held)
	}
	if _, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", ""), nil, &metav1.CreateOptions{}); !apierrors.IsConflict(err) {
		t.Fatalf("set while locked: %v", err)
	}
	f.writes = nil
	if _, err := f.doLock(t, f.lock, ""); err != nil || len(f.writes) != 0 {
		t.Fatalf("second lock: %v, wrote %v", err, f.writes)
	}
	key, err = f.doLock(t, f.unlock, "")
	if err != nil {
		t.Fatal(err)
	}
	if key.Status.State != corev1alpha1.EncryptionKeyEnabled || f.secretNamed(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatalf("unlocked status %+v", key.Status)
	}
	if got := f.secret(t); string(got.Data[encryptionkey.SaltKey]) != string(before.Data[encryptionkey.SaltKey]) {
		t.Fatal("the salt changed across lock and unlock")
	}
}

func TestLockConflictsOnAStalePrecondition(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	if _, err := f.doLock(t, f.lock, "999999"); !apierrors.IsConflict(err) {
		t.Fatalf("got %v", err)
	}
	if _, err := f.doLock(t, f.lock, f.secret(t).ResourceVersion); err != nil {
		t.Fatal(err)
	}
}

// If the key changes between the copy and the delete of the original, the
// copy is withdrawn: it would hold a version that is no longer current.
func TestLockWithdrawsTheCopyWhenTheKeyChangesInFlight(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.beforeDelete = func(c client.WithWatch, obj client.Object) {
		if obj.GetName() != encryptionkey.SecretName {
			return
		}
		f.beforeDelete = nil
		sec := &corev1.Secret{}
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: encryptionkey.SecretName}, sec); err != nil {
			t.Fatal(err)
		}
		sec.Annotations[encryptionkey.VolumesAnnotation] = "1"
		if err := c.Update(context.Background(), sec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.doLock(t, f.lock, ""); !apierrors.IsConflict(err) {
		t.Fatalf("got %v, want conflict", err)
	}
	if f.secretNamed(t, encryptionkey.DisabledSecretName) != nil || f.secretNamed(t, encryptionkey.SecretName) == nil {
		t.Fatal("the key did not stay where it was")
	}
}

// A move that died after the copy leaves both Secrets; the next write keeps
// the copy and deletes the original.
func TestAWriteFinishesACrashedMove(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	orig := f.secret(t)
	cp := orig.DeepCopy()
	cp.ObjectMeta = metav1.ObjectMeta{
		Name: encryptionkey.DisabledSecretName, Namespace: ns, Labels: orig.Labels,
		Annotations: map[string]string{encryptionkey.KEKIDAnnotation: "kek1", encryptionkey.MovedFromAnnotation: string(orig.UID)},
	}
	cp.UID = "uid-copy"
	if err := f.c.Create(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if st := f.key(t).Status.State; st != corev1alpha1.EncryptionKeyDisabled {
		t.Fatalf("state %s, want the copy's", st)
	}
	key, err := f.doLock(t, f.unlock, "")
	if err != nil {
		t.Fatal(err)
	}
	if key.Status.State != corev1alpha1.EncryptionKeyEnabled || f.secretNamed(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatalf("status %+v", key.Status)
	}
}

func TestATangleIsLeftToAnAdministrator(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: encryptionkey.DisabledSecretName, Namespace: ns, UID: "uid-other", Labels: map[string]string{encryptionkey.KeyLabel: "true"},
	}}
	if err := f.c.Create(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	if _, err := f.doLock(t, f.lock, ""); !apierrors.IsConflict(err) || !strings.Contains(err.Error(), "administrator") {
		t.Fatalf("got %v", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

func TestDeleteOfAKeyInUseNeedsTheVersionAndSchedulesDestruction(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName, encryptionkey.VolumesAnnotation, "2", encryptionkey.SnapshotsAnnotation, "3", encryptionkey.CiphertextBackupsAnnotation, "4")
	f.writes = nil
	_, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{})
	if !apierrors.IsConflict(err) || reason(err) != corev1alpha1.EncryptionKeyReasonKeyInUse ||
		!strings.Contains(err.Error(), "2 volumes, 0 of them attached to a node now, 3 snapshots, 4 ciphertext backups") {
		t.Fatalf("got %v, want KeyInUse counting everything", err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
	rv := f.secret(t).ResourceVersion
	out, deleted, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}})
	if err != nil || deleted {
		t.Fatalf("confirmed delete: deleted %v, %v", deleted, err)
	}
	st := out.(*corev1alpha1.EncryptionKey).Status
	if st.State != corev1alpha1.EncryptionKeyPendingDeletion || st.DeletionAt == nil || !st.DeletionAt.Equal(&metav1.Time{Time: now.Add(encryptionkey.DeletionGrace)}) {
		t.Fatalf("status %+v", st)
	}
	if f.secretNamed(t, encryptionkey.SecretName) != nil || f.secretNamed(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("the key was not withheld")
	}
	f.writes = nil
	if _, deleted, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); err != nil || deleted || len(f.writes) != 0 {
		t.Fatalf("second delete: %v %v, wrote %v", deleted, err, f.writes)
	}
}

func TestDeleteOfAnUncountedKeyNeedsTheVersion(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); !apierrors.IsConflict(err) || !strings.Contains(err.Error(), "unknown number") ||
		reason(err) != corev1alpha1.EncryptionKeyReasonKeyInUse {
		t.Fatalf("got %v, want KeyInUse", err)
	}
}

func TestDeleteWhileVolumesAreOpenSaysSo(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName, encryptionkey.VolumesAnnotation, "2", encryptionkey.OpenVolumesAnnotation, "1")
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); reason(err) != corev1alpha1.EncryptionKeyReasonVolumesOpen {
		t.Fatalf("got %v, want VolumesOpen", err)
	}
}

func TestAKeyNeverSetSaysSo(t *testing.T) {
	f := newFixture(t, true)
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); !apierrors.IsNotFound(err) || reason(err) != corev1alpha1.EncryptionKeyReasonKeyNotSet {
		t.Fatalf("delete: %v", err)
	}
	if _, err := f.doLock(t, f.lock, ""); !apierrors.IsNotFound(err) || reason(err) != corev1alpha1.EncryptionKeyReasonKeyNotSet {
		t.Fatalf("lock: %v", err)
	}
}

func TestSetOfALockedOrDeletedKeyIsRefusedWithItsReason(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName)
	if _, err := f.doLock(t, f.lock, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", ""), nil, &metav1.CreateOptions{}); reason(err) != corev1alpha1.EncryptionKeyReasonKeyLocked {
		t.Fatalf("locked: %v", err)
	}
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.set.Create(f.ctx, encryptionkey.Name, setRequest("second-passphrase", ""), nil, &metav1.CreateOptions{}); reason(err) != corev1alpha1.EncryptionKeyReasonKeyPendingDeletion {
		t.Fatalf("pending deletion: %v", err)
	}
}

func TestDeleteTakesALongerGraceAndRefusesAShorterOne(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName)
	short := int64(60)
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{GracePeriodSeconds: &short}); !apierrors.IsBadRequest(err) {
		t.Fatalf("short grace: %v", err)
	}
	long := int64(14 * 24 * 3600)
	out, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{GracePeriodSeconds: &long})
	if err != nil {
		t.Fatal(err)
	}
	if at := out.(*corev1alpha1.EncryptionKey).Status.DeletionAt; at == nil || !at.Time.Equal(now.Add(14*24*time.Hour)) {
		t.Fatalf("deletion at %v", at)
	}
}

func TestLockOrUnlockCancelsAScheduledDeletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   func(*fixture) *StateREST
		want corev1alpha1.EncryptionKeyState
	}{
		{"lock", func(f *fixture) *StateREST { return f.lock }, corev1alpha1.EncryptionKeyDisabled},
		{"unlock", func(f *fixture) *StateREST { return f.unlock }, corev1alpha1.EncryptionKeyEnabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true)
			f.mustSet(t, "first-passphrase")
			f.counted(t, encryptionkey.SecretName)
			if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			key, err := f.doLock(t, tc.op(f), "")
			if err != nil {
				t.Fatal(err)
			}
			if key.Status.State != tc.want || key.Status.DeletionAt != nil {
				t.Fatalf("status %+v", key.Status)
			}
			if st := f.key(t).Status; st.State != tc.want || st.DeletionAt != nil {
				t.Fatalf("stored status %+v", st)
			}
		})
	}
}

func TestNoCancelOnceTheDeletionIsDue(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName)
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.r.now = func() time.Time { return now.Add(encryptionkey.DeletionGrace) }
	if _, err := f.doLock(t, f.unlock, ""); !apierrors.IsConflict(err) || !strings.Contains(err.Error(), "being destroyed") ||
		reason(err) != corev1alpha1.EncryptionKeyReasonKeyPendingDeletion {
		t.Fatalf("got %v", err)
	}
}

func TestDeleteOfADisabledKeyKeepsItWithheld(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName)
	if _, err := f.doLock(t, f.lock, ""); err != nil {
		t.Fatal(err)
	}
	f.writes = nil
	out, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out.(*corev1alpha1.EncryptionKey).Status.State != corev1alpha1.EncryptionKeyPendingDeletion {
		t.Fatalf("status %+v", out)
	}
	if strings.Join(f.writes, ";") != "patch "+encryptionkey.DisabledSecretName {
		t.Fatalf("writes %v", f.writes)
	}
}

func TestDeleteConflictsOnAStalePrecondition(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	stale := "999999"
	if _, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &stale}}); !apierrors.IsConflict(err) {
		t.Fatalf("got %v, want conflict", err)
	}
	f.secret(t)
}

func TestDryRunDeleteWritesNothing(t *testing.T) {
	f := newFixture(t, true)
	f.mustSet(t, "first-passphrase")
	f.counted(t, encryptionkey.SecretName)
	f.writes = nil
	out, _, err := f.r.Delete(f.ctx, encryptionkey.Name, nil, &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}})
	if err != nil || out.(*corev1alpha1.EncryptionKey).Status.State != corev1alpha1.EncryptionKeyPendingDeletion {
		t.Fatalf("dry run: %v %v", out, err)
	}
	if len(f.writes) != 0 {
		t.Fatalf("wrote %v", f.writes)
	}
}

// Nothing the API answers carries the passphrase, the KEK, the salt or the
// wrapped KEK.
func TestNoAnswerCarriesKeyMaterial(t *testing.T) {
	f := newFixture(t, true)
	ans := f.mustSet(t, "first-passphrase")
	key := f.key(t)
	locked, err := f.doLock(t, f.lock, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range []any{ans, key, locked} {
		s := fmt.Sprintf("%+v", obj)
		for _, secret := range []string{"first-passphrase", fakeKEK, "c2FsdA=="} {
			if strings.Contains(s, secret) {
				t.Errorf("%T carries %q", obj, secret)
			}
		}
	}
}
