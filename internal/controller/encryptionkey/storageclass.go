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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
	"github.com/cozystack/cozystack/pkg/encryptionkey/driver"
)

// nodeAgentConfigKey is the data key a node-agent configuration is seeded
// under. Velero takes the ConfigMap's only key, whatever its name.
const nodeAgentConfigKey = "node-agent-config.json"

// ClassReconciler looks after StorageClasses for tenant keys:
//
//   - it labels each with encryptionkey.ModeLabel, for discovery;
//   - it reports, with a Warning Event on the class, a tenant-key option a
//     driver will not claim, such as one that takes the Secret from a fixed
//     namespace: such a class is a plain class to every driver, and a
//     platform administrator would otherwise learn that only when a
//     tenant's volume comes up unencrypted or fails to stage;
//   - it keeps, in the configuration Velero's node-agent actually reads,
//     a backupPVC entry mapping every tenant-key class to a raw-ciphertext
//     class, mounted read-only, so Velero's data mover copies a tenant-key
//     volume as the ciphertext it is and cannot write to it.
type ClassReconciler struct {
	client.Client
	// Reader reads the node-agent ConfigMap uncached.
	Reader          client.Reader
	Drivers         []driver.Driver
	VeleroNamespace string
	Recorder        record.EventRecorder
}

func (c *ClassReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	sc := &storagev1.StorageClass{}
	err := c.Get(ctx, req.NamespacedName, sc)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return ctrl.Result{}, err
	default:
		if err := c.label(ctx, sc); err != nil {
			return ctrl.Result{}, err
		}
		c.reportRefused(ctx, sc)
	}
	if err := c.syncBackupPVC(ctx); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: countRequeue}, nil
}

func (c *ClassReconciler) event(sc *storagev1.StorageClass, reason, format string, args ...any) {
	if c.Recorder != nil {
		c.Recorder.Eventf(sc, corev1.EventTypeWarning, reason, format, args...)
	}
}

// label sets encryptionkey.ModeLabel to what the drivers make of the class,
// and removes it from a class no driver treats as either mode.
func (c *ClassReconciler) label(ctx context.Context, sc *storagev1.StorageClass) error {
	mode := driver.Mode(c.Drivers, sc)
	got, has := sc.Labels[encryptionkey.ModeLabel]
	if got == mode && (has || mode == "") {
		return nil
	}
	var value any = mode
	if mode == "" {
		value = nil
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"labels": map[string]any{encryptionkey.ModeLabel: value}}})
	if err != nil {
		return err
	}
	return client.IgnoreNotFound(c.Patch(ctx, sc, client.RawPatch(types.MergePatchType, body)))
}

func (c *ClassReconciler) reportRefused(ctx context.Context, sc *storagev1.StorageClass) {
	for _, d := range c.Drivers {
		ok, reason := d.ClaimsClass(sc)
		if ok || reason == "" {
			continue
		}
		log.FromContext(ctx).Info("not a tenant-key class", "storageClass", sc.Name, "driver", d.Name(), "reason", reason)
		c.event(sc, "TenantKeyOptionRefused", "%s does not treat this class as a tenant-key class: %s", d.Name(), reason)
	}
}

// backupPVC is one entry of the node-agent's backupPVC section.
type backupPVC struct {
	StorageClass string `json:"storageClass"`
	ReadOnly     bool   `json:"readOnly"`
}

// rawCiphertextClass picks the class backup copies of sc are made in: the
// one sc names in RawCiphertextClassAnnotation, else the driver's only
// raw-ciphertext class. The reason says why there is none.
func rawCiphertextClass(d driver.Driver, sc *storagev1.StorageClass, classes []storagev1.StorageClass) (string, string) {
	var raw []string
	for i := range classes {
		if d.RawCiphertextClass(&classes[i]) {
			raw = append(raw, classes[i].Name)
		}
	}
	slices.Sort(raw)
	if named := sc.Annotations[RawCiphertextClassAnnotation]; named != "" {
		if !slices.Contains(raw, named) {
			return "", fmt.Sprintf("%s names %q, which is not a raw-ciphertext class of %s", RawCiphertextClassAnnotation, named, d.Name())
		}
		return named, ""
	}
	switch len(raw) {
	case 1:
		return raw[0], ""
	case 0:
		return "", fmt.Sprintf("%s has no raw-ciphertext class, so Velero would back this class up through the tenant's key, in plaintext", d.Name())
	}
	return "", fmt.Sprintf("%s has several raw-ciphertext classes (%v); name one in %s", d.Name(), raw, RawCiphertextClassAnnotation)
}

// syncBackupPVC writes the backupPVC entries of every tenant-key class into
// the ConfigMap Velero's node-agent actually reads, which it finds in the
// node-agent DaemonSet's --node-agent-configmap flag: an operator may point
// the node-agent at a ConfigMap of their own, and a mapping written anywhere
// else would leave a data-mover backup reading the volume through the
// tenant's key, in plaintext. Entries for other classes and the rest of the
// configuration stay as they are; the classes it wrote are recorded on the
// ConfigMap, so an entry is removed once its class is no longer tenant-key.
// The node-agent reads the ConfigMap only at start, so when reloader is not
// told to watch it, the DaemonSet's pod template is annotated with the
// mapping's hash to restart it. Whatever stands in the way is reported on
// each tenant-key class with a Warning Event.
func (c *ClassReconciler) syncBackupPVC(ctx context.Context) error {
	if c.VeleroNamespace == "" {
		return nil
	}
	classes := &storagev1.StorageClassList{}
	if err := c.List(ctx, classes); err != nil {
		return err
	}
	mapping := map[string]backupPVC{}
	var tenantKey []*storagev1.StorageClass
	for i := range classes.Items {
		sc := &classes.Items[i]
		d := driver.Claiming(c.Drivers, sc)
		if d == nil {
			continue
		}
		tenantKey = append(tenantKey, sc)
		raw, reason := rawCiphertextClass(d, sc, classes.Items)
		if raw == "" {
			c.event(sc, "NoRawCiphertextClass", "Velero backups of this class are not kept in ciphertext: %s", reason)
			continue
		}
		mapping[sc.Name] = backupPVC{StorageClass: raw, ReadOnly: true}
	}
	unmapped := func(format string, args ...any) error {
		for _, sc := range tenantKey {
			c.event(sc, "BackupMappingNotApplied", "Velero backups of this class would be read through the tenant's key, in plaintext: "+format, args...)
		}
		return nil
	}

	ds := &appsv1.DaemonSet{}
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: c.VeleroNamespace, Name: NodeAgentDaemonSet}, ds); err != nil {
		if apierrors.IsNotFound(err) {
			// No node-agent, no data mover: nothing reads a volume.
			return nil
		}
		return err
	}
	name := nodeAgentConfigMapOf(ds)
	if name == "" {
		if len(tenantKey) == 0 {
			return nil
		}
		return unmapped("the node-agent DaemonSet %s/%s reads no configuration (no --node-agent-configmap)", c.VeleroNamespace, NodeAgentDaemonSet)
	}
	cm := &corev1.ConfigMap{}
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: c.VeleroNamespace, Name: name}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return unmapped("the node-agent reads ConfigMap %s/%s, which does not exist", c.VeleroNamespace, name)
		}
		return err
	}
	changed, err := mergeBackupPVC(cm, mapping)
	if err != nil {
		return unmapped("%v", err)
	}
	if changed {
		if err := c.Update(ctx, cm); err != nil {
			if apierrors.IsForbidden(err) {
				return unmapped("cozystack-controller may not update ConfigMap %s/%s: %v", c.VeleroNamespace, name, err)
			}
			return err
		}
		log.FromContext(ctx).Info("mapped tenant-key classes to raw-ciphertext classes for Velero backups", "configMap", c.VeleroNamespace+"/"+name, "classes", len(mapping))
	}
	if slices.Contains(strings.Split(ds.Annotations[reloaderConfigMapAnnotation], ","), name) {
		return nil
	}
	return c.restartNodeAgent(ctx, ds, cm, unmapped)
}

const (
	// NodeAgentDaemonSet is Velero's node-agent.
	NodeAgentDaemonSet = "node-agent"
	// backupPVCClassesAnnotation lists, on the node-agent ConfigMap, the
	// classes whose backupPVC entries cozystack-controller wrote.
	backupPVCClassesAnnotation = "encryption.cozystack.io/backup-pvc-classes"
	// backupPVCHashAnnotation on the node-agent pod template restarts it
	// when the entries change and reloader does not watch the ConfigMap.
	backupPVCHashAnnotation     = "encryption.cozystack.io/backup-pvc-hash"
	reloaderConfigMapAnnotation = "configmap.reloader.stakater.com/reload"
	nodeAgentConfigMapFlag      = "--node-agent-configmap"
)

// nodeAgentConfigMapOf is the ConfigMap the node-agent container is told to
// read, "" for none.
func nodeAgentConfigMapOf(ds *appsv1.DaemonSet) string {
	for _, ctr := range ds.Spec.Template.Spec.Containers {
		if ctr.Name != NodeAgentDaemonSet {
			continue
		}
		args := append(slices.Clone(ctr.Command), ctr.Args...)
		name := ""
		for i, a := range args {
			if v, ok := strings.CutPrefix(a, nodeAgentConfigMapFlag+"="); ok {
				name = v
			} else if a == nodeAgentConfigMapFlag && i+1 < len(args) {
				name = args[i+1]
			}
		}
		return name
	}
	return ""
}

// mergeBackupPVC puts the entries of mapping into the backupPVC section of
// cm's configuration, removes those it wrote before for classes no longer
// mapped, and leaves everything else alone. It reports whether cm changed.
func mergeBackupPVC(cm *corev1.ConfigMap, mapping map[string]backupPVC) (bool, error) {
	key := nodeAgentConfigKey
	if keys := slices.Sorted(maps.Keys(cm.Data)); len(keys) > 0 {
		key = keys[0]
	}
	config := map[string]json.RawMessage{}
	if raw := cm.Data[key]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			return false, fmt.Errorf("the node-agent configuration in ConfigMap %s/%s is not JSON: %w", cm.Namespace, cm.Name, err)
		}
	}
	entries := map[string]json.RawMessage{}
	if raw, ok := config["backupPVC"]; ok {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return false, fmt.Errorf("backupPVC in ConfigMap %s/%s is not a JSON object: %w", cm.Namespace, cm.Name, err)
		}
	}
	for _, class := range strings.Split(cm.Annotations[backupPVCClassesAnnotation], ",") {
		if _, keep := mapping[class]; !keep {
			delete(entries, class)
		}
	}
	for class, e := range mapping {
		raw, err := json.Marshal(e)
		if err != nil {
			return false, err
		}
		entries[class] = raw
	}
	if len(entries) == 0 {
		delete(config, "backupPVC")
	} else {
		section, err := json.Marshal(entries)
		if err != nil {
			return false, err
		}
		config["backupPVC"] = section
	}
	out, err := json.Marshal(config)
	if err != nil {
		return false, err
	}
	owned := strings.Join(slices.Sorted(maps.Keys(mapping)), ",")
	if canonical(cm.Data[key]) == string(out) && cm.Annotations[backupPVCClassesAnnotation] == owned {
		return false, nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = string(out)
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	if owned == "" {
		delete(cm.Annotations, backupPVCClassesAnnotation)
	} else {
		cm.Annotations[backupPVCClassesAnnotation] = owned
	}
	return true, nil
}

// canonical is raw re-marshalled, so formatting alone is no change.
func canonical(raw string) string {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return raw
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// restartNodeAgent annotates the node-agent pod template with a hash of its
// backupPVC section, so the node-agent restarts and reads it.
func (c *ClassReconciler) restartNodeAgent(ctx context.Context, ds *appsv1.DaemonSet, cm *corev1.ConfigMap, unmapped func(string, ...any) error) error {
	h := sha256.New()
	for _, k := range slices.Sorted(maps.Keys(cm.Data)) {
		h.Write([]byte(k + "\x00" + cm.Data[k] + "\x00"))
	}
	sum := hex.EncodeToString(h.Sum(nil))[:16]
	if ds.Spec.Template.Annotations[backupPVCHashAnnotation] == sum {
		return nil
	}
	body, err := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{backupPVCHashAnnotation: sum},
	}}}})
	if err != nil {
		return err
	}
	if err := c.Patch(ctx, ds, client.RawPatch(types.StrategicMergePatchType, body)); err != nil {
		if apierrors.IsForbidden(err) {
			return unmapped("cozystack-controller may not restart DaemonSet %s/%s to make it read ConfigMap %s: %v", ds.Namespace, ds.Name, cm.Name, err)
		}
		return err
	}
	return nil
}
