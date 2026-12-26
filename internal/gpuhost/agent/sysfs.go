// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/go-logr/logr"
)

// unconfigured is the current_vgpu_type of a VF that carries no profile.
const unconfigured = "0"

// TypeNamer lists the vGPU types a physical GPU supports, as type id to
// profile name with whitespace replaced by underscores, the form the device
// plugin advertises. Sysfs cannot answer this on its own: creatable_vgpu_types
// lists only what still fits, and is empty on a card whose capacity is used.
type TypeNamer interface {
	TypeNames(pf string) (map[string]string, error)
}

// creatable_vgpu_types comes in two shapes: "<id> : <name>" under an
// "ID : vGPU Name" header, as the device plugin reads it, and "<name>   <id>"
// with no header, as NVIDIA's vGPU guide prints it.
var (
	creatableHeader    = regexp.MustCompile(`^\s*ID\s*:\s*vGPU Name\s*$`)
	creatableIDFirst   = regexp.MustCompile(`^\s*([0-9]+)\s*:\s*\S`)
	creatableNameFirst = regexp.MustCompile(`^\s*\S.*\s([0-9]+)\s*$`)
)

// Apply writes the wanted profile, keyed by "<vendor>:<device>", into the VFs
// of every matching GPU under root (/sys/bus/pci/devices). It never creates or
// removes VFs and never resets a GPU. A VF carrying another profile is cleared
// first. A VF whose creatable_vgpu_types no longer lists the profile, or whose
// driver refuses the write, is left unconfigured: the card cannot take another
// instance. That is not an error once the card carries at least one instance;
// a card that ends with none is. A profile the card does not offer at all is
// an UnsupportedProfileError, and the card is left as it is. A wanted model
// none of whose cards here has VFs is a NoVirtualFunctionsError. Losing write
// access to sysfs, a catalog that cannot be read, or a catalog line in neither
// known format, is an error. Apply reports whether it wrote anything, also
// when it returns an error.
func Apply(root string, want map[string]string, namer TypeNamer, log logr.Logger) (bool, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, err
	}
	changed := false
	var errs []error
	// A card of a split model may be given whole, but a model none of whose
	// cards has VFs has nothing to carry its profile.
	seen := map[string]bool{}
	split := map[string]bool{}
	var models []string
	for _, entry := range entries {
		pf := entry.Name()
		model := pciID(root, pf)
		profile, ok := want[model]
		if !ok {
			continue
		}
		vfs := vendorVFs(root, pf)
		if !seen[model] {
			seen[model] = true
			models = append(models, model)
		}
		if len(vfs) == 0 {
			continue
		}
		split[model] = true
		wrote, err := applyCard(root, pf, vfs, profile, namer, log.WithValues("pf", pf, "profile", profile))
		changed = changed || wrote
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", pf, err))
		}
	}
	for _, model := range models {
		if !split[model] {
			errs = append(errs, &NoVirtualFunctionsError{Model: model})
		}
	}
	return changed, errors.Join(errs...)
}

// NoVirtualFunctionsError is a model the layout splits whose cards on this
// node have no VFs in the vendor framework: not created yet, or every card of
// the model given whole.
type NoVirtualFunctionsError struct {
	Model string
}

func (e *NoVirtualFunctionsError) Error() string {
	return fmt.Sprintf("no %s GPU on this node has VFs on the NVIDIA vGPU framework for its profile", e.Model)
}

// UnsupportedProfileError is a profile the card's driver does not offer. The
// card keeps the profiles it has.
type UnsupportedProfileError struct {
	PF      string
	Profile string
	// Offered is what the driver offers instead, sorted.
	Offered []string
}

func (e *UnsupportedProfileError) Error() string {
	return fmt.Sprintf("the card does not support %s and keeps its current profiles", e.Profile)
}

func (e *UnsupportedProfileError) offered() string {
	if len(e.Offered) == 0 {
		return "no vGPU type"
	}
	return strings.Join(e.Offered, ", ")
}

func applyCard(root, pf string, vfs []string, profile string, namer TypeNamer, log logr.Logger) (bool, error) {
	names, err := namer.TypeNames(pf)
	if err != nil {
		return false, fmt.Errorf("listing supported vGPU types: %w", err)
	}
	wantID := ""
	for id, name := range names {
		if name == profile {
			wantID = id
			break
		}
	}
	if wantID == "" {
		offered := slices.Sorted(maps.Values(names))
		return false, &UnsupportedProfileError{PF: pf, Profile: profile, Offered: offered}
	}

	changed := false
	carried := 0
	for _, vf := range vfs {
		cur, err := readTrimmed(currentFile(root, vf))
		if err != nil {
			return changed, err
		}
		if cur == wantID {
			carried++
		}
		if cur == unconfigured || cur == wantID {
			continue
		}
		if err := writeSysfs(currentFile(root, vf), unconfigured); err != nil {
			return changed, fmt.Errorf("clearing vGPU type %s on %s: %w", cur, vf, err)
		}
		changed = true
		log.Info("cleared vGPU type", "vf", vf, "type", cur)
	}

	var errs []error
	var refused error
	for _, vf := range vfs {
		cur, err := readTrimmed(currentFile(root, vf))
		if err != nil {
			return changed, errors.Join(append(errs, err)...)
		}
		if cur != unconfigured {
			continue
		}
		ok, err := creatable(root, vf, wantID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		if err := writeSysfs(currentFile(root, vf), wantID); err != nil {
			// EPERM stays the card's refusal: which errno the driver picks for a
			// type that does not fit is not documented.
			if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EROFS) {
				return changed, errors.Join(append(errs, fmt.Errorf("setting vGPU type %s on %s: %w", wantID, vf, err))...)
			}
			refused = fmt.Errorf("setting vGPU type %s on %s: %w", wantID, vf, err)
			log.Info("the card refused an instance of the profile", "vf", vf, "error", err.Error())
			break
		}
		changed = true
		carried++
		log.Info("set vGPU type", "vf", vf, "type", wantID)
	}
	if carried == 0 && len(errs) == 0 {
		if refused != nil {
			errs = append(errs, fmt.Errorf("no VF carries %s: the card refused the first instance: %w", profile, refused))
		} else {
			errs = append(errs, fmt.Errorf("no VF carries %s: no free VF's creatable_vgpu_types listed it", profile))
		}
	}
	return changed, errors.Join(errs...)
}

// pciID returns "<vendor>:<device>" of a PCI function without the 0x prefix
// (sysfs prints them in lowercase hex), or "" when it cannot be read.
func pciID(root, addr string) string {
	vendor, err1 := readTrimmed(filepath.Join(root, addr, "vendor"))
	device, err2 := readTrimmed(filepath.Join(root, addr, "device"))
	if err1 != nil || err2 != nil {
		return ""
	}
	return strings.TrimPrefix(vendor, "0x") + ":" + strings.TrimPrefix(device, "0x")
}

// vendorVFs returns the VFs of a PF that are on the vendor-specific VFIO
// framework, in virtfn order.
func vendorVFs(root, pf string) []string {
	links, _ := filepath.Glob(filepath.Join(root, pf, "virtfn*"))
	type indexed struct {
		n    int
		addr string
	}
	var vfs []indexed
	for _, link := range links {
		n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(link), "virtfn"))
		if err != nil {
			continue
		}
		target, err := os.Readlink(link)
		if err != nil {
			continue
		}
		addr := filepath.Base(target)
		if _, err := os.Stat(currentFile(root, addr)); err != nil {
			continue
		}
		vfs = append(vfs, indexed{n, addr})
	}
	sort.Slice(vfs, func(i, j int) bool { return vfs[i].n < vfs[j].n })
	out := make([]string, len(vfs))
	for i, v := range vfs {
		out[i] = v.addr
	}
	return out
}

// creatable reports whether a VF's catalog lists the type id. A line in
// neither shape is an error rather than a skip, so a third format cannot
// leave every VF unconfigured without a trace.
func creatable(root, vf, id string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(root, vf, "nvidia", "creatable_vgpu_types"))
	if err != nil {
		return false, err
	}
	found := false
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.TrimSpace(line) == "" || creatableHeader.MatchString(line) {
			continue
		}
		m := creatableIDFirst.FindStringSubmatch(line)
		if m == nil {
			m = creatableNameFirst.FindStringSubmatch(line)
		}
		if m == nil {
			return false, fmt.Errorf("%s: creatable_vgpu_types line %q is in no known format", vf, line)
		}
		found = found || m[1] == id
	}
	return found, nil
}

func currentFile(root, vf string) string {
	return filepath.Join(root, vf, "nvidia", "current_vgpu_type")
}

func readTrimmed(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// writeSysfs writes one value the way `echo value > file` does. It is a
// variable so tests can make the driver refuse a write.
var writeSysfs = func(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(value + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
