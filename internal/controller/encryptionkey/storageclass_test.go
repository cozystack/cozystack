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
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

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
