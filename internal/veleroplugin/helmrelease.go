// Package veleroplugin holds the Velero plugin actions Cozystack adds to the
// Velero server it ships.
package veleroplugin

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/sirupsen/logrus"
	"github.com/vmware-tanzu/velero/pkg/plugin/velero"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	helmReleaseSecretType = "helm.sh/release.v1"
	helmReleaseSecretKey  = "release"
)

// ForeignHelmReleaseAction leaves a Helm release record behind when a restore
// moves it out of the namespace it was written for. Helm stores the release
// namespace inside the record, and Velero's namespace mapping moves the Secret
// without rewriting it. helm-controller upgrades a release it finds in storage
// and keeps the stored namespace, then takes the mismatch with the HelmRelease
// for a changed release target and uninstalls the release, which deletes the
// restored volumes and whatever the stored manifest names in the original
// namespace. Without the record it installs the release and takes over what
// was restored.
//
// A record that names some other namespace is restored: a HelmRelease may keep
// its records apart from the namespace it releases into, and that namespace
// does not move with the Secret.
type ForeignHelmReleaseAction struct {
	log logrus.FieldLogger
}

func NewForeignHelmReleaseAction(log logrus.FieldLogger) *ForeignHelmReleaseAction {
	return &ForeignHelmReleaseAction{log: log}
}

func (a *ForeignHelmReleaseAction) AppliesTo() (velero.ResourceSelector, error) {
	return velero.ResourceSelector{IncludedResources: []string{"secrets"}}, nil
}

func (a *ForeignHelmReleaseAction) Execute(input *velero.RestoreItemActionExecuteInput) (*velero.RestoreItemActionExecuteOutput, error) {
	if input == nil || input.Item == nil {
		return nil, errors.New("restore item action called without an item")
	}
	out := velero.NewRestoreItemActionExecuteOutput(input.Item)
	if input.Restore == nil {
		return out, nil
	}

	// Velero applies the namespace mapping after the item actions, so the item
	// still carries the namespace it was backed up from.
	secret := unstructured.Unstructured{Object: input.Item.UnstructuredContent()}
	source := secret.GetNamespace()
	target, mapped := input.Restore.Spec.NamespaceMapping[source]
	if !mapped || target == source {
		return out, nil
	}
	if secretType, _, _ := unstructured.NestedString(secret.Object, "type"); secretType != helmReleaseSecretType {
		return out, nil
	}

	payload, _, _ := unstructured.NestedString(secret.Object, "data", helmReleaseSecretKey)
	recorded, err := recordedNamespace(payload)
	if err != nil {
		// Helm cannot read this record either, so it adopts nothing from it.
		a.log.Warnf("Restoring Helm release record %s/%s as it is: %v", source, secret.GetName(), err)
		return out, nil
	}
	if recorded != source {
		return out, nil
	}
	a.log.Infof("Skipping Helm release record %s: it was written for namespace %q and the restore maps it to %q", secret.GetName(), source, target)
	return out.WithoutRestore(), nil
}

// recordedNamespace reads the release namespace out of the "release" key of a
// Helm storage Secret as the API serves it: base64 for the Secret, base64
// again by Helm, then gzip unless a Helm older than 3.0.0-beta wrote it, then
// JSON.
func recordedNamespace(data string) (string, error) {
	if data == "" {
		return "", errors.New("no release payload")
	}
	encoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", fmt.Errorf("release payload is not base64: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(string(encoded))
	if err != nil {
		return "", fmt.Errorf("release payload is not base64: %w", err)
	}
	if len(raw) > 3 && bytes.Equal(raw[:3], []byte{0x1f, 0x8b, 0x08}) {
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return "", fmt.Errorf("release payload is not gzip: %w", err)
		}
		defer reader.Close()
		if raw, err = io.ReadAll(reader); err != nil {
			return "", fmt.Errorf("release payload is not gzip: %w", err)
		}
	}
	var release struct {
		Namespace string `json:"namespace"`
	}
	if err := json.Unmarshal(raw, &release); err != nil {
		return "", fmt.Errorf("release payload is not JSON: %w", err)
	}
	if release.Namespace == "" {
		return "", errors.New("release payload names no namespace")
	}
	return release.Namespace, nil
}
