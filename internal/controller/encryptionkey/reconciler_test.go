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
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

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

func class(name, mode string, ann ...string) *storagev1.StorageClass {
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "fake.csi", Parameters: map[string]string{}}
	if mode != "" {
		sc.Parameters["mode"] = mode
	}
	if len(ann) == 2 {
		sc.Annotations = map[string]string{ann[0]: ann[1]}
	}
	return sc
}

func keySecret(name string, ann map[string]string, data map[string][]byte) *corev1.Secret {
	a := map[string]string{
		encryptionkey.KEKIDAnnotation: "kek1",
		encryptionkey.WrapAnnotation:  encryptionkey.WrapPassphrase,
	}
	for k, v := range ann {
		a[k] = v
	}
	d := map[string][]byte{
		encryptionkey.KEKIDKey:      []byte("kek1"),
		encryptionkey.WrapMethodKey: []byte(encryptionkey.WrapPassphrase),
		encryptionkey.WrapKeyKey:    []byte("d3JhcC1rZXk="),
		encryptionkey.SaltKey:       []byte("c2FsdA=="),
		encryptionkey.WrappedKEKKey: []byte("d3JhcHBlZA=="),
	}
	for k, v := range data {
		d[k] = v
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, UID: types.UID("uid-" + name),
			Labels:      encryptionkey.Labels(),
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

// The record counts volumes, snapshots and raw-ciphertext copies from the
// drivers, attached volumes from the cluster, and completed Velero uploads
// of tenant-key claims, without ever reading a key's data.
func TestRecordCountsEverythingUnderTheKey(t *testing.T) {
	d := &fakeDriver{name: "blockstor-csi", usage: driver.Usage{Volumes: 4, Snapshots: 2, CiphertextCopies: 1}}
	f := newFixture(t, []driver.Driver{d}, keySecret(encryptionkey.SecretName, nil, nil),
		class("tk", "tenant-key"), class("plain", ""),
		pv("pv-a", ns, "tk"), pv("pv-b", ns, "tk"), pv("pv-c", ns, "tk"), pv("pv-plain", ns, "plain"), pv("pv-other", "tenant-other", "tk"),
		attachment("node1-a", "pv-a", true), attachment("node2-a", "pv-a", true), attachment("node1-b", "pv-b", false),
		attachment("node1-plain", "pv-plain", true), attachment("node1-other", "pv-other", true),
		dataUpload("du1", ns, "tk", "Completed"), dataUpload("du2", ns, "tk", "InProgress"),
		dataUpload("du3", ns, "plain", "Completed"), dataUpload("du4", "tenant-other", "tk", "Completed"),
	)
	res, err := f.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if f.dataRead {
		t.Fatal("the controller read a key's data")
	}
	if res.RequeueAfter != countRequeue {
		t.Errorf("requeue %v", res.RequeueAfter)
	}
	ann := f.secret(t, encryptionkey.SecretName).Annotations
	for k, want := range map[string]string{
		encryptionkey.VolumesAnnotation:           "4",
		encryptionkey.OpenVolumesAnnotation:       "1",
		encryptionkey.SnapshotsAnnotation:         "2",
		encryptionkey.CiphertextBackupsAnnotation: "2",
	} {
		if ann[k] != want {
			t.Errorf("%s = %q, want %q", k, ann[k], want)
		}
	}
	if d.projected != 1 {
		t.Errorf("projected %d times", d.projected)
	}
}

// A count that fails leaves it unknown rather than zero, so a delete still
// asks for confirmation.
func TestACountThatFailsIsUnknown(t *testing.T) {
	d := &fakeDriver{name: "blockstor-csi", err: errors.New("no blockstor")}
	f := newFixture(t, []driver.Driver{d}, keySecret(encryptionkey.SecretName, map[string]string{
		encryptionkey.VolumesAnnotation: "7", encryptionkey.SnapshotsAnnotation: "1",
	}, nil))
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	ann := f.secret(t, encryptionkey.SecretName).Annotations
	for _, k := range []string{encryptionkey.VolumesAnnotation, encryptionkey.SnapshotsAnnotation, encryptionkey.CiphertextBackupsAnnotation} {
		if v, ok := ann[k]; ok {
			t.Errorf("%s = %q after a failed count", k, v)
		}
	}
	if ann[encryptionkey.OpenVolumesAnnotation] != "0" {
		t.Errorf("open volumes %q", ann[encryptionkey.OpenVolumesAnnotation])
	}
}

func TestAScheduledDeletionWaitsForItsTime(t *testing.T) {
	at := now.Add(48 * time.Hour)
	f := newFixture(t, nil, keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: at.Format(time.RFC3339)}, nil))
	res, err := f.reconcile(t)
	if err != nil {
		t.Fatal(err)
	}
	if f.secret(t, encryptionkey.DisabledSecretName) == nil {
		t.Fatal("destroyed before its time")
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > countRequeue {
		t.Errorf("requeue %v", res.RequeueAfter)
	}
}

// A due deletion deletes the key's Secret, wrapped KEK included, and
// nothing else: Velero backups follow their own retention.
func TestADueDeletionDestroysTheKey(t *testing.T) {
	f := newFixture(t, nil,
		keySecret(encryptionkey.DisabledSecretName, map[string]string{encryptionkey.DeletionAtAnnotation: now.Add(-time.Minute).Format(time.RFC3339)}, nil))
	writes := 0
	f.r.Client = interceptor.NewClient(f.c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			writes++
			return c.Create(ctx, obj, opts...)
		},
	})
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	if f.secret(t, encryptionkey.DisabledSecretName) != nil {
		t.Fatal("the key survived its deletion time")
	}
	if writes != 0 {
		t.Errorf("created %d objects", writes)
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

func classFixture(t *testing.T, drivers []driver.Driver, objs ...client.Object) (client.Client, *ClassReconciler, *record.FakeRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := storagev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	events := record.NewFakeRecorder(16)
	return c, &ClassReconciler{Client: c, Reader: c, Drivers: drivers, VeleroNamespace: "cozy-velero", Recorder: events}, events
}

func reconcileClasses(t *testing.T, cr *ClassReconciler, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := cr.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAClassWithAPartialOptionIsReported(t *testing.T) {
	partial := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "partial"},
		Provisioner: driver.BlockstorCSIProvisioner,
		Parameters: map[string]string{
			driver.BlockstorEncryptionParam:                  "tenant-key",
			"csi.storage.k8s.io/node-stage-secret-name":      encryptionkey.SecretName,
			"csi.storage.k8s.io/node-stage-secret-namespace": "tenant-acme",
		},
	}
	plain := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "replicated"}, Provisioner: driver.BlockstorCSIProvisioner}
	_, cr, events := classFixture(t, []driver.Driver{&driver.BlockstorCSI{}}, partial, plain)
	cr.VeleroNamespace = ""
	reconcileClasses(t, cr, "replicated", "partial", "gone")
	if len(events.Events) != 1 {
		t.Fatalf("%d events, want one for the partial class", len(events.Events))
	}
	if e := <-events.Events; !strings.Contains(e, "TenantKeyOptionRefused") || !strings.Contains(e, "${pvc.namespace}") {
		t.Errorf("event %q", e)
	}
}

func TestClassesAreLabelledWithTheirMode(t *testing.T) {
	stale := class("stale", "")
	stale.Labels = map[string]string{encryptionkey.ModeLabel: "tenant-key"}
	c, cr, _ := classFixture(t, []driver.Driver{&fakeDriver{name: "fake"}}, class("tk", "tenant-key"), class("raw", "raw-ciphertext"), class("plain", ""), stale)
	cr.VeleroNamespace = ""
	reconcileClasses(t, cr, "tk", "raw", "plain", "stale")
	for name, want := range map[string]string{"tk": "tenant-key", "raw": "raw-ciphertext", "plain": "", "stale": ""} {
		sc := &storagev1.StorageClass{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: name}, sc); err != nil {
			t.Fatal(err)
		}
		got, has := sc.Labels[encryptionkey.ModeLabel]
		if got != want || has != (want != "") {
			t.Errorf("%s: label %q (present %v), want %q", name, got, has, want)
		}
	}
}

const cozystackNodeAgentConfig = "cozystack-node-agent-config"

func nodeAgentConfig(name, data string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "cozy-velero"},
		Data:       map[string]string{"node-agent-config.json": data},
	}
}

// nodeAgent is Velero's node-agent DaemonSet reading configMap, "" for none,
// with reloader watching reloads.
func nodeAgent(configMap, reloads string) *appsv1.DaemonSet {
	args := []string{"node-agent", "server"}
	if configMap != "" {
		args = append(args, "--node-agent-configmap="+configMap)
	}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: NodeAgentDaemonSet, Namespace: "cozy-velero"},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "node-agent", Args: args}},
		}}},
	}
	if reloads != "" {
		ds.Annotations = map[string]string{"configmap.reloader.stakater.com/reload": reloads}
	}
	return ds
}

func configOf(t *testing.T, c client.Client, name string) (map[string]any, *corev1.ConfigMap) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "cozy-velero", Name: name}, cm); err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(cm.Data["node-agent-config.json"]), &out); err != nil {
		t.Fatal(err)
	}
	return out, cm
}

func restartHash(t *testing.T, c client.Client) string {
	t.Helper()
	ds := &appsv1.DaemonSet{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "cozy-velero", Name: NodeAgentDaemonSet}, ds); err != nil {
		t.Fatal(err)
	}
	return ds.Spec.Template.Annotations[backupPVCHashAnnotation]
}

// Every tenant-key class is backed up through a raw-ciphertext class,
// read-only, and the rest of the node-agent configuration stays. reloader
// restarts the node-agent for the package's own ConfigMap.
func TestVeleroBacksTenantKeyClassesUpAsCiphertext(t *testing.T) {
	c, cr, events := classFixture(t, []driver.Driver{&fakeDriver{name: "fake"}},
		class("tk-a", "tenant-key"), class("tk-b", "tenant-key", RawCiphertextClassAnnotation, "raw-2"),
		class("raw-1", "raw-ciphertext"), class("raw-2", "raw-ciphertext"), class("plain", ""),
		nodeAgent(cozystackNodeAgentConfig, cozystackNodeAgentConfig),
		nodeAgentConfig(cozystackNodeAgentConfig, `{"loadConcurrency":{"globalConfig":2}}`))
	reconcileClasses(t, cr, "tk-a")
	got, _ := configOf(t, c, cozystackNodeAgentConfig)
	want := map[string]any{
		"loadConcurrency": map[string]any{"globalConfig": float64(2)},
		"backupPVC": map[string]any{
			"tk-b": map[string]any{"storageClass": "raw-2", "readOnly": true},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("config %v, want %v", got, want)
	}
	if e := <-events.Events; !strings.Contains(e, "NoRawCiphertextClass") || !strings.Contains(e, "several") {
		t.Errorf("event %q", e)
	}
	if h := restartHash(t, c); h != "" {
		t.Errorf("restarted the node-agent reloader already restarts: %q", h)
	}

	// With one raw-ciphertext class left, every class maps to it.
	if err := c.Delete(context.Background(), class("raw-2", "")); err != nil {
		t.Fatal(err)
	}
	sc := &storagev1.StorageClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "tk-b"}, sc); err != nil {
		t.Fatal(err)
	}
	sc.Annotations = nil
	if err := c.Update(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	reconcileClasses(t, cr, "tk-b")
	cfg, _ := configOf(t, c, cozystackNodeAgentConfig)
	mapped := cfg["backupPVC"].(map[string]any)
	if len(mapped) != 2 || mapped["tk-a"].(map[string]any)["storageClass"] != "raw-1" || mapped["tk-b"].(map[string]any)["storageClass"] != "raw-1" {
		t.Fatalf("mapping %v", mapped)
	}
}

// An operator who points the node-agent at a ConfigMap of their own gets the
// entries there, next to theirs; an entry for a class that stops being
// tenant-key goes, theirs stay; and the node-agent is restarted, since
// reloader does not watch that ConfigMap.
func TestVeleroMappingFollowsTheConfigMapTheNodeAgentReads(t *testing.T) {
	c, cr, _ := classFixture(t, []driver.Driver{&fakeDriver{name: "fake"}},
		class("tk", "tenant-key"), class("raw", "raw-ciphertext"),
		nodeAgent("operators-own", cozystackNodeAgentConfig),
		nodeAgentConfig(cozystackNodeAgentConfig, "{}"),
		nodeAgentConfig("operators-own", `{"backupPVC":{"fast":{"storageClass":"fast-backup"}},"podResources":{"cpuRequest":"1"}}`))
	reconcileClasses(t, cr, "tk")
	got, cm := configOf(t, c, "operators-own")
	want := map[string]any{
		"podResources": map[string]any{"cpuRequest": "1"},
		"backupPVC": map[string]any{
			"fast": map[string]any{"storageClass": "fast-backup"},
			"tk":   map[string]any{"storageClass": "raw", "readOnly": true},
		},
	}
	if !reflect.DeepEqual(got, want) || cm.Annotations[backupPVCClassesAnnotation] != "tk" {
		t.Fatalf("config %v, annotations %v", got, cm.Annotations)
	}
	if unused, _ := configOf(t, c, cozystackNodeAgentConfig); len(unused) != 0 {
		t.Errorf("wrote the ConfigMap the node-agent does not read: %v", unused)
	}
	first := restartHash(t, c)
	if first == "" {
		t.Fatal("the node-agent was not restarted to read the mapping")
	}

	sc := &storagev1.StorageClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "tk"}, sc); err != nil {
		t.Fatal(err)
	}
	sc.Parameters = nil
	if err := c.Update(context.Background(), sc); err != nil {
		t.Fatal(err)
	}
	reconcileClasses(t, cr, "tk")
	got, cm = configOf(t, c, "operators-own")
	if entries := got["backupPVC"].(map[string]any); len(entries) != 1 || entries["fast"] == nil {
		t.Fatalf("entries %v", entries)
	}
	if _, ok := cm.Annotations[backupPVCClassesAnnotation]; ok {
		t.Errorf("annotations %v", cm.Annotations)
	}
	if restartHash(t, c) == first {
		t.Error("the node-agent was not restarted for the removal")
	}
}

// Where the mapping cannot be applied, each tenant-key class says so: a
// data-mover backup would read it through the tenant's key.
func TestVeleroMappingThatCannotBeAppliedIsReported(t *testing.T) {
	for name, objs := range map[string][]client.Object{
		"node-agent reads no configuration": {nodeAgent("", "")},
		"configuration that does not exist": {nodeAgent("missing", "")},
		"configuration that is not JSON":    {nodeAgent("broken", ""), nodeAgentConfig("broken", "{not json")},
	} {
		t.Run(name, func(t *testing.T) {
			_, cr, events := classFixture(t, []driver.Driver{&fakeDriver{name: "fake"}},
				append(objs, class("tk", "tenant-key"), class("raw", "raw-ciphertext"))...)
			reconcileClasses(t, cr, "tk")
			if len(events.Events) != 1 {
				t.Fatalf("%d events", len(events.Events))
			}
			if e := <-events.Events; !strings.Contains(e, "BackupMappingNotApplied") || !strings.Contains(e, "plaintext") {
				t.Errorf("event %q", e)
			}
		})
	}
}

func TestVeleroMappingWithoutANodeAgentIsNothingToDo(t *testing.T) {
	_, cr, events := classFixture(t, []driver.Driver{&fakeDriver{name: "fake"}}, class("tk", "tenant-key"), class("raw", "raw-ciphertext"))
	reconcileClasses(t, cr, "tk")
	if len(events.Events) != 0 {
		t.Fatalf("event %q", <-events.Events)
	}
}

// With the real blockstor-csi driver: the namespace's volumes are counted
// from what the driver records on blockstor's resource definitions.
func TestBlockstorCSIVolumesReachTheRecord(t *testing.T) {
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
	f := newFixture(t, nil, keySecret(encryptionkey.SecretName, nil, nil), rd)
	f.r.Drivers = []driver.Driver{&driver.BlockstorCSI{Reader: f.c}}
	if _, err := f.reconcile(t); err != nil {
		t.Fatal(err)
	}
	sec := f.secret(t, encryptionkey.SecretName)
	if sec.Annotations[encryptionkey.VolumesAnnotation] != "1" || sec.Annotations[encryptionkey.SnapshotsAnnotation] != "0" {
		t.Fatalf("annotations %v", sec.Annotations)
	}
}

// Claims, snapshots and attachments requeue the key of their namespace, and
// only where there is a key.
func TestChangesUnderAKeyRequeueIt(t *testing.T) {
	f := newFixture(t, nil, keySecret(encryptionkey.DisabledSecretName, nil, nil),
		pv("pv-a", ns, "tk"), pv("pv-other", "tenant-other", "tk"), pv("pv-unbound", "", "tk"))
	f.r.keys = f.c
	want := []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: encryptionkey.SecretName}}}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "disk"}}
	if got := f.r.keyOfObject(context.Background(), claim); !reflect.DeepEqual(got, want) {
		t.Errorf("claim: %v", got)
	}
	other := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-other", Name: "disk"}}
	if got := f.r.keyOfObject(context.Background(), other); got != nil {
		t.Errorf("claim without a key: %v", got)
	}
	if got := f.r.keyOfAttachment(context.Background(), attachment("node1-a", "pv-a", true)); !reflect.DeepEqual(got, want) {
		t.Errorf("attachment: %v", got)
	}
	for _, name := range []string{"pv-other", "pv-gone"} {
		if got := f.r.keyOfAttachment(context.Background(), attachment("node1", name, true)); got != nil {
			t.Errorf("attachment of %s: %v", name, got)
		}
	}
}

// A class blockstor-csi refuses gets no mode label and a Warning, whatever
// mode it asks for.
func TestAClassBlockstorCSIRefusesIsNotLabelled(t *testing.T) {
	refused := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "odd", Labels: map[string]string{encryptionkey.ModeLabel: "tenant-key"}},
		Provisioner: driver.BlockstorCSIProvisioner,
		Parameters: map[string]string{
			driver.BlockstorEncryptionParam:                  "tenant-key",
			"blockstor.cozystack.io/unknown":                 "x",
			"csi.storage.k8s.io/node-stage-secret-name":      encryptionkey.SecretName,
			"csi.storage.k8s.io/node-stage-secret-namespace": "${pvc.namespace}",
		},
	}
	c, cr, events := classFixture(t, []driver.Driver{&driver.BlockstorCSI{}}, refused)
	cr.VeleroNamespace = ""
	reconcileClasses(t, cr, "odd")
	sc := &storagev1.StorageClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "odd"}, sc); err != nil {
		t.Fatal(err)
	}
	if v, ok := sc.Labels[encryptionkey.ModeLabel]; ok {
		t.Errorf("label %q", v)
	}
	if e := <-events.Events; !strings.Contains(e, "TenantKeyOptionRefused") || !strings.Contains(e, "blockstor.cozystack.io/unknown") {
		t.Errorf("event %q", e)
	}
}

// A key Secret whose Velero exclusion label was removed gets it back, enabled
// or disabled, so a namespace backup never carries the key.
func TestTheKeyIsKeptOutOfVeleroBackups(t *testing.T) {
	for _, name := range []string{encryptionkey.SecretName, encryptionkey.DisabledSecretName} {
		sec := keySecret(name, nil, nil)
		delete(sec.Labels, encryptionkey.VeleroExcludeLabel)
		f := newFixture(t, []driver.Driver{&fakeDriver{name: "blockstor-csi"}}, sec)
		if _, err := f.reconcile(t); err != nil {
			t.Fatal(err)
		}
		if f.dataRead {
			t.Errorf("%s: the controller read a key's data", name)
		}
		got := f.secret(t, name)
		if got.Labels[encryptionkey.VeleroExcludeLabel] != "true" || got.Labels[encryptionkey.KeyLabel] != "true" {
			t.Errorf("%s: labels %v", name, got.Labels)
		}
	}
}
