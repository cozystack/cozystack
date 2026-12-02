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
	"fmt"
	"maps"
	"slices"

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

// nodeAgentConfigKey is the data key the velero package writes the
// node-agent configuration under. Velero takes the ConfigMap's only key,
// whatever its name.
const nodeAgentConfigKey = "node-agent-config.json"

// ClassReconciler looks after StorageClasses for tenant keys:
//
//   - it labels each with encryptionkey.ModeLabel, for discovery;
//   - it reports, with a Warning Event on the class, a tenant-key option a
//     driver will not claim, such as one that takes the Secret from a fixed
//     namespace: such a class is a plain class to every driver, and a
//     platform administrator would otherwise learn that only when a
//     tenant's volume comes up unencrypted or fails to stage;
//   - it keeps the backupPVC section of Velero's node-agent configuration
//     mapping every tenant-key class to a raw-ciphertext class, mounted
//     read-only, so Velero's data mover copies a tenant-key volume as the
//     ciphertext it is and cannot write to it.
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

// syncBackupPVC rewrites the backupPVC section of the node-agent
// ConfigMap to map every tenant-key class, leaving the rest of the
// configuration as it is. The velero package restarts the node-agent when
// the ConfigMap changes.
func (c *ClassReconciler) syncBackupPVC(ctx context.Context) error {
	if c.VeleroNamespace == "" {
		return nil
	}
	classes := &storagev1.StorageClassList{}
	if err := c.List(ctx, classes); err != nil {
		return err
	}
	mapping := map[string]backupPVC{}
	for i := range classes.Items {
		sc := &classes.Items[i]
		d := driver.Claiming(c.Drivers, sc)
		if d == nil {
			continue
		}
		raw, reason := rawCiphertextClass(d, sc, classes.Items)
		if raw == "" {
			c.event(sc, "NoRawCiphertextClass", "Velero backups of this class are not kept in ciphertext: %s", reason)
			continue
		}
		mapping[sc.Name] = backupPVC{StorageClass: raw, ReadOnly: true}
	}

	cm := &corev1.ConfigMap{}
	if err := c.Reader.Get(ctx, types.NamespacedName{Namespace: c.VeleroNamespace, Name: NodeAgentConfigMap}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("Velero's node-agent configuration is not there yet; backups of tenant-key classes are not mapped",
				"configMap", c.VeleroNamespace+"/"+NodeAgentConfigMap)
			return nil
		}
		return err
	}
	key := nodeAgentConfigKey
	if keys := slices.Sorted(maps.Keys(cm.Data)); len(keys) > 0 {
		key = keys[0]
	}
	config := map[string]json.RawMessage{}
	if raw := cm.Data[key]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			return fmt.Errorf("Velero node-agent configuration %s/%s is not JSON: %w", c.VeleroNamespace, NodeAgentConfigMap, err)
		}
	}
	section, err := json.Marshal(mapping)
	if err != nil {
		return err
	}
	if len(mapping) == 0 {
		if _, ok := config["backupPVC"]; !ok {
			return nil
		}
		delete(config, "backupPVC")
	} else {
		if string(config["backupPVC"]) == string(section) {
			return nil
		}
		config["backupPVC"] = section
	}
	out, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = string(out)
	if err := c.Update(ctx, cm); err != nil {
		return err
	}
	log.FromContext(ctx).Info("mapped tenant-key classes to raw-ciphertext classes for Velero backups", "classes", len(mapping))
	return nil
}
