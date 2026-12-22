// SPDX-License-Identifier: Apache-2.0

// Package driver is the only code that knows a storage backend's way of
// encrypting a volume under a tenant's key. The key controller and the
// DataVolume webhooks ask drivers for the StorageClasses they claim and for
// what is recorded under a key, and never branch on backend names
// themselves. The one exception is the data of the key Secret, which
// pkg/encryptionkey defines in the form blockstor-csi reads while
// blockstor-csi is the only driver.
//
// blockstor-csi is implemented. Other CSI drivers, such as Ceph-CSI and
// NetApp Trident, are future work, not a promise: each would supply its
// own Driver.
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

// Usage is what a backend records under the keys of a namespace.
type Usage struct {
	// Volumes counts tenant-key volumes.
	Volumes int
	// Snapshots counts snapshots of them.
	Snapshots int
	// KEKIDs counts the volumes and snapshots by the KEK ID each records.
	// They are the backend's own records, so they survive the loss of the
	// key Secret and of any status the platform keeps. A volume that holds
	// no data yet records none and is counted in Volumes only.
	KEKIDs map[string]int
	// Unrecorded counts the volumes and snapshots that may hold data under
	// a key they record no ID of, such as restored ciphertext whose header
	// no node has read yet. No key may be minted over them.
	Unrecorded int
}

// Driver is one backend.
type Driver interface {
	// Name is the driver's name, as platform values use it.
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
	// Usage counts what the backend records under the keys of namespace.
	Usage(ctx context.Context, namespace string) (Usage, error)
}

// Known lists the drivers this build implements.
func Known() []string {
	return []string{BlockstorCSIName}
}

// New returns the named drivers. reader reads what Usage counts; a caller
// that never counts passes nil.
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
