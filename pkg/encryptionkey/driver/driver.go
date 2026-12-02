// SPDX-License-Identifier: Apache-2.0

// Package driver is the only code that knows a storage backend's way of
// encrypting a volume under a tenant's key. The Cozystack API and
// cozystack-controller ask drivers for capabilities, for the StorageClasses
// they claim and for the volumes under a key, and never branch on backend
// names themselves.
//
// blockstor-csi is implemented. Ceph-CSI, Longhorn, NetApp Trident and
// Portworx are designed in the tenant-supplied volume encryption keys
// proposal and wait for a user of that backend.
package driver

import (
	"context"
	"fmt"
	"slices"
	"strings"

	storagev1 "k8s.io/api/storage/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cozystack/cozystack/pkg/encryptionkey"
)

// Key is what a driver is told about a tenant's key.
type Key struct {
	Namespace string
	// SecretName is the Secret the key is under while enabled.
	SecretName string
	// KEKID is the public ID of the key-encryption key.
	KEKID string
}

// Usage is what a backend holds under a key.
type Usage struct {
	// Volumes counts volumes under the key.
	Volumes int
	// Snapshots counts snapshots of them.
	Snapshots int
	// CiphertextCopies counts volumes and snapshots that hold a copy of a
	// volume under the key without opening it, such as the raw-ciphertext
	// copies Velero's data mover reads.
	CiphertextCopies int
}

// Driver is one backend.
type Driver interface {
	// Name is the driver's name, as platform values and the record use it.
	Name() string
	// Provisioners are the CSI provisioner names of its StorageClasses.
	Provisioners() []string
	// ClaimsClass reports whether a StorageClass carries this backend's
	// tenant-key option. A class that carries it only in part (a fixed
	// Secret namespace, a missing node-stage secret) is not claimed and the
	// reason says why; a class that carries none of it is not claimed and
	// the reason is empty.
	ClaimsClass(sc *storagev1.StorageClass) (bool, string)
	// RawCiphertextClass reports whether a StorageClass makes block copies
	// of this backend's tenant-key volumes without opening them, the class
	// a backup of a tenant-key volume is read through.
	RawCiphertextClass(sc *storagev1.StorageClass) bool
	// Project brings the tenant namespace in line with the key: Secrets
	// in the backend's own shape, owned by the key's Secret. A driver that
	// reads the key's Secret as it is does nothing.
	Project(ctx context.Context, key Key) error
	// Usage counts what the backend holds under the key of namespace.
	Usage(ctx context.Context, namespace string) (Usage, error)
	// Setup runs once per cluster for what is not per tenant.
	Setup(ctx context.Context) error
}

// Known lists the drivers this build implements.
func Known() []string {
	return []string{BlockstorCSIName}
}

// New returns the named drivers. reader reads what Usage counts; the API,
// which never counts, passes nil.
func New(names []string, reader client.Reader) ([]Driver, error) {
	var out []Driver
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || slices.ContainsFunc(out, func(d Driver) bool { return d.Name() == name }) {
			continue
		}
		switch name {
		case BlockstorCSIName:
			out = append(out, &BlockstorCSI{Reader: reader})
		default:
			return nil, fmt.Errorf("unknown encryption key driver %q; this build knows %s", name, strings.Join(Known(), ", "))
		}
	}
	return out, nil
}

// Lookup is the driver of that name among drivers, or nil.
func Lookup(drivers []Driver, name string) Driver {
	for _, d := range drivers {
		if d.Name() == name {
			return d
		}
	}
	return nil
}

// Mode is what sc does with tenant keys under drivers:
// encryptionkey.ModeTenantKey, encryptionkey.ModeRawCiphertext or "".
func Mode(drivers []Driver, sc *storagev1.StorageClass) string {
	for _, d := range drivers {
		if ok, _ := d.ClaimsClass(sc); ok {
			return encryptionkey.ModeTenantKey
		}
		if d.RawCiphertextClass(sc) {
			return encryptionkey.ModeRawCiphertext
		}
	}
	return ""
}

// Claiming is the driver among drivers that claims sc, or nil.
func Claiming(drivers []Driver, sc *storagev1.StorageClass) Driver {
	for _, d := range drivers {
		if ok, _ := d.ClaimsClass(sc); ok {
			return d
		}
	}
	return nil
}
