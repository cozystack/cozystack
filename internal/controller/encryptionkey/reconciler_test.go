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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	backupsv1alpha1 "github.com/cozystack/cozystack/api/backups/v1alpha1"
	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

const ns = "tenant-acme"

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// fakeDriver stands for a backend in tests of what the controller decides.
type fakeDriver struct {
	name      string
	caps      driver.Capabilities
	usage     driver.Usage
	err       error
	projected int
}

func (d *fakeDriver) Name() string                      { return d.name }
func (d *fakeDriver) Provisioners() []string            { return []string{"fake.csi"} }
func (d *fakeDriver) Capabilities() driver.Capabilities { return d.caps }
func (d *fakeDriver) Setup(context.Context) error       { return nil }
func (d *fakeDriver) Project(context.Context, driver.Key) error {
	d.projected++
	return nil
}
func (d *fakeDriver) Usage(context.Context, string) (driver.Usage, error) { return d.usage, d.err }
func (d *fakeDriver) ClaimsClass(sc *storagev1.StorageClass) (bool, string) {
	return sc.Provisioner == "fake.csi", ""
}

func keySecret(name string, ann map[string]string, data map[string][]byte) *corev1.Secret {
	a := map[string]string{
		encryptionkey.KeyIDAnnotation:         "cur",
		encryptionkey.RetiredKeyIDsAnnotation: "old,older",
		encryptionkey.VerifiersAnnotation:     "cur=vc,old=vo,older=vx",
	}
	for k, v := range ann {
		a[k] = v
	}
	d := map[string][]byte{
		encryptionkey.PassphraseKey:              []byte("current-passphrase"),
		encryptionkey.RetiredKeyPrefix + "old":   []byte("old-passphrase"),
		encryptionkey.RetiredKeyPrefix + "older": []byte("older-passphrase"),
		encryptionkey.SaltKey:                    []byte("salt"),
	}
	for k, v := range data {
		d[k] = v
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, UID: types.UID("uid-" + name),
			Labels:      map[string]string{encryptionkey.KeyLabel: "true"},
			Annotations: a,
		},
		Type: encryptionkey.SecretType,
		Data: d,
	}
}

type fixture struct {
	c        client.Client
	r        *Reconciler
	events   *record.FakeRecorder
	dataRead bool
}

func newFixture(t *testing.T, drivers []driver.Driver, objs ...client.Object) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	f := &fixture{events: record.NewFakeRecorder(16)}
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
		}).Build()
	f.r = &Reconciler{
		Client: f.c, Reader: f.c, Drivers: drivers, VeleroNamespace: "cozy-velero",
		Recorder: f.events, Now: func() time.Time { return now },
	}
	return f
}

func (f *fixture) reconcile(t *testing.T) (ctrl.Result, error) {
	t.Helper()
	return f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: encryptionkey.SecretName}})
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

func TestRecordCountsAndDropsWhatNoVolumeNeeds(t *testing.T) {
	d := &fakeDriver{name: "blockstor-csi", caps: driver.Capabilities{Rotation: true, MaxRetired: 3, ReportsKeyVersions: true},
		usage: driver.Usage{Volumes: 4, InUse: map[string]bool{"cur": true, "old": true}, Complete: true}}
	f := newFixture(t, []driver.Driver{d}, keySecret(encryptionkey.SecretName, nil, nil))
	res, err := f.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if f.dataRead {
		t.Fatal("the controller read a key's data")
	}
	if res.RequeueAfter != rotationRequeue {
		t.Errorf("requeue %v, want the rotation pace while a version is retired", res.RequeueAfter)
	}
	sec := f.secret(t, encryptionkey.SecretName)
	if _, kept := sec.Data[encryptionkey.RetiredKeyPrefix+"older"]; kept {
		t.Error("kept a version no volume needs")
	}
	if string(sec.Data[encryptionkey.RetiredKeyPrefix+"old"]) != "old-passphrase" || string(sec.Data[encryptionkey.SaltKey]) != "salt" {
		t.Errorf("data %v", sec.Data)
	}
	ann := sec.Annotations
	if ann[encryptionkey.RetiredKeyIDsAnnotation] != "old" || ann[encryptionkey.VolumesAnnotation] != "4" ||
		ann[encryptionkey.VolumesByDriverAnnotation] != `{"blockstor-csi":4}` || ann[encryptionkey.VerifiersAnnotation] != "cur=vc,old=vo" {
		t.Errorf("annotations %v", ann)
	}
	if d.projected != 1 {
		t.Errorf("projected %d times", d.projected)
	}
}

// A driver that cannot tell which versions its volumes need keeps every
// earlier one while it holds any volume; a count that fails keeps
// everything and leaves the count unknown.
func TestRecordKeepsEverythingWhileAnyDriverCannotTell(t *testing.T) {
	for name, d := range map[string]*fakeDriver{
		"incomplete":         {name: "blockstor-csi", caps: driver.Capabilities{ReportsKeyVersions: true}, usage: driver.Usage{Volumes: 1, InUse: map[string]bool{}, Complete: false}},
		"no version reports": {name: "longhorn", usage: driver.Usage{Volumes: 1, Complete: true}},
		"count failed":       {name: "blockstor-csi", caps: driver.Capabilities{ReportsKeyVersions: true}, err: errors.New("no blockstor")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, []driver.Driver{d}, keySecret(encryptionkey.SecretName, map[string]string{encryptionkey.VolumesAnnotation: "7"}, nil))
			if _, err := f.reconcile(t); err != nil {
				t.Fatal(err)
			}
			sec := f.secret(t, encryptionkey.SecretName)
			if sec.Annotations[encryptionkey.RetiredKeyIDsAnnotation] != "old,older" || len(sec.Data) != 4 {
				t.Errorf("pruned: %v %v", sec.Annotations, sec.Data)
			}
			_, counted := sec.Annotations[encryptionkey.VolumesAnnotation]
			if counted == (d.err != nil) {
				t.Errorf("volumes annotation present %v with count error %v", counted, d.err)
			}
		})
	}
}

func veleroBackup(name string, labels map[string]string, included ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{}}}
	u.SetAPIVersion("velero.io/v1")
	u.SetKind("Backup")
	u.SetNamespace("cozy-velero")
	u.SetName(name)
	u.SetLabels(labels)
	if len(included) > 0 {
		var in []any
		for _, n := range included {
			in = append(in, n)
		}
		_ = unstructured.SetNestedSlice(u.Object, in, "spec", "includedNamespaces")
	}
	return u
}

func deleteRequests(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(veleroDeleteRequests)
	if err := c.List(context.Background(), l, client.InNamespace("cozy-velero")); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range l.Items {
		b, _, _ := unstructured.NestedString(d.Object, "spec", "backupName")
		out[d.GetName()] = b
	}
	return out
}

func TestAScheduledDeletionWaitsForItsTime(t *testing.T) {
	at := now.Add(48 * time.Hour)
	f := newFixture(t, nil, keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: at.Format(time.RFC3339)}, nil),
		veleroBackup("b1", map[string]string{backupsv1alpha1.OwningJobNamespaceLabel: ns}))
	res, err := f.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if f.secret(t, encryptionkey.DisabledSecretName) == nil || len(deleteRequests(t, f.c)) != 0 {
		t.Fatal("destroyed before its time")
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > settledRequeue {
		t.Errorf("requeue %v", res.RequeueAfter)
	}
}

// A due deletion deletes the namespace's Velero backups through Velero,
// with their data, and then the key, salt included.
func TestADueDeletionDestroysTheKeyAndTheNamespaceBackups(t *testing.T) {
	pendingDBR := &unstructured.Unstructured{}
	pendingDBR.SetGroupVersionKind(veleroDeleteRequestGK)
	pendingDBR.SetNamespace("cozy-velero")
	pendingDBR.SetName("someone-elses-request")
	_ = unstructured.SetNestedField(pendingDBR.Object, "b2", "spec", "backupName")

	f := newFixture(t, nil,
		keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: now.Add(-time.Minute).Format(time.RFC3339)}, nil),
		veleroBackup("b1", map[string]string{backupsv1alpha1.OwningJobNamespaceLabel: ns}),
		veleroBackup("b2", map[string]string{backupsv1alpha1.OwningJobNamespaceLabel: ns}),
		veleroBackup("b3", nil, "other", ns),
		veleroBackup("b-other", map[string]string{backupsv1alpha1.OwningJobNamespaceLabel: "tenant-other"}, "tenant-other"),
		pendingDBR,
	)
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if f.secret(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the key survived its deletion time")
	}
	got := deleteRequests(t, f.c)
	if len(got) != 3 || got["b1"] != "b1" || got["b3"] != "b3" || got["someone-elses-request"] != "b2" {
		t.Fatalf("delete requests %v", got)
	}
	select {
	case e := <-f.events.Events:
		if !strings.Contains(e, "EncryptionKeyDestroyed") {
			t.Errorf("event %q", e)
		}
	default:
		t.Error("no event for the destruction")
	}
}

func TestADueDeletionWaitsWhileBackupsCannotBeDeleted(t *testing.T) {
	f := newFixture(t, nil,
		keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: now.Add(-time.Minute).Format(time.RFC3339)}, nil),
		veleroBackup("b1", map[string]string{backupsv1alpha1.OwningJobNamespaceLabel: ns}))
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			return errors.New("velero webhook down")
		},
	})
	if _, err := f.reconcile(t); err == nil {
		t.Fatal("no error")
	}
	if f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("the key was destroyed while its backups stayed")
	}
}

func TestACrashedMoveIsFinished(t *testing.T) {
	orig := keySecret(encryptionkey.SecretName, nil, nil)
	cp := keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.MovedFromAnnotation: string(orig.UID)}, nil)
	f := newFixture(t, nil, orig, cp)
	res, err := f.reconcile(t)
	if err != nil || !res.Requeue {
		t.Fatalf("result %+v, %v", res, err)
	}
	if f.secret(t, encryptionkey.SecretName) != nil || f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("the original was not the one deleted")
	}
}

func TestATangleIsReportedAndLeftAlone(t *testing.T) {
	f := newFixture(t, nil, keySecret(encryptionkey.SecretName, nil, nil), keySecret(encryptionkey.DisabledSecretName, nil, nil))
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if f.secret(t, encryptionkey.SecretName) == nil || f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("deleted one of two unrelated keys")
	}
	if e := <-f.events.Events; !strings.Contains(e, "EncryptionKeyTangled") {
		t.Errorf("event %q", e)
	}
}

func TestAClassWithAPartialOptionIsReported(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	partial := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "partial"},
		Provisioner: driver.BlockstorCSIProvisioner,
		Parameters: map[string]string{
			"linstor.csi.linbit.com/encryption":              "tenant-key",
			"csi.storage.k8s.io/node-stage-secret-name":      encryptionkey.SecretName,
			"csi.storage.k8s.io/node-stage-secret-namespace": "tenant-acme",
		},
	}
	plain := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "replicated"}, Provisioner: driver.BlockstorCSIProvisioner}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(partial, plain).Build()
	events := record.NewFakeRecorder(4)
	cr := &ClassReconciler{Client: c, Drivers: []driver.Driver{&driver.BlockstorCSI{}}, Recorder: events}
	for _, name := range []string{"replicated", "partial", "gone"} {
		if _, err := cr.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(events.Events) != 1 {
		t.Fatalf("%d events, want one for the partial class", len(events.Events))
	}
	if e := <-events.Events; !strings.Contains(e, "TenantKeyOptionRefused") || !strings.Contains(e, "${pvc.namespace}") {
		t.Errorf("event %q", e)
	}
}

// With the real blockstor-csi driver: the namespace's volumes are counted
// from what the driver records on blockstor's resource definitions.
func TestBlockstorCSIVolumesReachTheRecord(t *testing.T) {
	rd := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"extraProps": map[string]any{
			driver.BlockstorOwnerProp:       ns,
			driver.BlockstorPhaseProp:       "ready",
			driver.BlockstorKeyVersionsProp: "cur",
		},
	}}}
	rd.SetAPIVersion("blockstor.org/v1alpha1")
	rd.SetKind("ResourceDefinition")
	rd.SetName("pvc-1")
	f := newFixture(t, nil, keySecret(encryptionkey.SecretName, nil, nil), rd)
	f.r.Drivers = []driver.Driver{&driver.BlockstorCSI{Reader: f.c}}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	sec := f.secret(t, encryptionkey.SecretName)
	if sec.Annotations[encryptionkey.VolumesAnnotation] != "1" || sec.Annotations[encryptionkey.RetiredKeyIDsAnnotation] != "" {
		t.Fatalf("annotations %v", sec.Annotations)
	}
}
