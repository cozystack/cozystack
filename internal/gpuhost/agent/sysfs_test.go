// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/go-logr/logr"
)

const (
	l40s24C = "1000"
	l40s12C = "1001"
)

var l40sNames = map[string]string{l40s24C: "NVIDIA_L40S-24C", l40s12C: "NVIDIA_L40S-12C"}

type fakeNamer struct {
	names  map[string]map[string]string
	err    error
	errFor map[string]error
	asked  []string
}

func (f *fakeNamer) TypeNames(pf string) (map[string]string, error) {
	f.asked = append(f.asked, pf)
	if f.err != nil {
		return nil, f.err
	}
	if err := f.errFor[pf]; err != nil {
		return nil, err
	}
	return f.names[pf], nil
}

type vf struct {
	addr      string
	current   string
	creatable []string
}

// writeCard lays out a PF and its VFs the way sysfs shows them under
// /sys/bus/pci/devices: virtfnN links on the PF, and each VF's vendor-specific
// directory. A VF with an empty current has no vendor-specific directory.
func writeCard(t *testing.T, root, pf, vendor, device string, vfs ...vf) {
	t.Helper()
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, pf, "vendor"), "0x"+vendor+"\n")
	write(filepath.Join(root, pf, "device"), "0x"+device+"\n")
	for i, v := range vfs {
		if err := os.MkdirAll(filepath.Join(root, v.addr), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..", v.addr), filepath.Join(root, pf, fmt.Sprintf("virtfn%d", i))); err != nil {
			t.Fatal(err)
		}
		if v.current == "" {
			continue
		}
		write(filepath.Join(root, v.addr, "nvidia", "current_vgpu_type"), v.current+"\n")
		var b strings.Builder
		b.WriteString("ID    : vGPU Name\n")
		for _, id := range v.creatable {
			fmt.Fprintf(&b, "%s  : %s\n", id, strings.ReplaceAll(l40sNames[id], "_", " "))
		}
		write(filepath.Join(root, v.addr, "nvidia", "creatable_vgpu_types"), b.String())
	}
}

func current(t *testing.T, root, addr string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, addr, "nvidia", "current_vgpu_type"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func l40sNamer() *fakeNamer {
	return &fakeNamer{names: map[string]map[string]string{"0000:41:00.0": l40sNames}}
}

var want24C = map[string]string{"10de:26b9": "NVIDIA_L40S-24C"}

func TestApplyWritesProfileUntilTheCardIsFull(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C, l40s12C}},
		vf{addr: "0000:41:00.5", current: "0", creatable: []string{l40s24C, l40s12C}},
		vf{addr: "0000:41:00.6", current: "0"},
	)

	changed, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("changed = false after writing profiles")
	}
	for addr, wantID := range map[string]string{"0000:41:00.4": l40s24C, "0000:41:00.5": l40s24C, "0000:41:00.6": "0"} {
		if got := current(t, root, addr); got != wantID {
			t.Errorf("%s current_vgpu_type = %s, want %s", addr, got, wantID)
		}
	}
}

// NVIDIA's vGPU guide prints this catalog name first, with no header, while
// the drivers the device plugin was validated on print "<id> : <name>".
func TestApplyReadsANameFirstCatalog(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0"},
	)
	writeCatalog(t, root, "0000:41:00.4", "NVIDIA L40S-12C           "+l40s12C+"\nNVIDIA L40S-24C           "+l40s24C+"\n")

	if _, err := Apply(root, want24C, l40sNamer(), logr.Discard()); err != nil {
		t.Fatal(err)
	}
	if got := current(t, root, "0000:41:00.4"); got != l40s24C {
		t.Errorf("current_vgpu_type = %s, want %s from a name-first catalog", got, l40s24C)
	}
}

func TestApplyRefusesACatalogLineInNeitherForm(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0"},
	)
	writeCatalog(t, root, "0000:41:00.4", "vGPU types: NVIDIA L40S-24C\n")

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err == nil || !strings.Contains(err.Error(), "vGPU types: NVIDIA L40S-24C") {
		t.Fatalf("Apply returned %v, want an error naming the line it cannot read", err)
	}
	if got := current(t, root, "0000:41:00.4"); got != "0" {
		t.Errorf("current_vgpu_type = %s after an unreadable catalog", got)
	}
}

func writeCatalog(t *testing.T, root, vf, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, vf, "nvidia", "creatable_vgpu_types"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestApplyIsANoOpWhenProfilesMatch(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s24C},
		vf{addr: "0000:41:00.5", current: l40s24C},
		vf{addr: "0000:41:00.6", current: "0"},
	)

	changed, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Error("changed = true on a card that already carries the profile")
	}
}

func TestApplyClearsAnotherProfileBeforeWriting(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s12C, creatable: []string{l40s24C}},
		vf{addr: "0000:41:00.5", current: l40s12C, creatable: []string{l40s24C}},
	)

	changed, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("changed = false after replacing profiles")
	}
	for _, addr := range []string{"0000:41:00.4", "0000:41:00.5"} {
		if got := current(t, root, addr); got != l40s24C {
			t.Errorf("%s current_vgpu_type = %s, want %s", addr, got, l40s24C)
		}
	}
}

func TestApplyLeavesOtherCardsAlone(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "2330",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
	)
	writeCard(t, root, "0000:81:00.0", "1002", "26b9",
		vf{addr: "0000:81:00.4", current: "0", creatable: []string{l40s24C}},
	)
	// Both cards could take the profile, so only the vendor and device
	// match keeps them unwritten.
	namer := &fakeNamer{names: map[string]map[string]string{
		"0000:41:00.0": l40sNames,
		"0000:81:00.0": l40sNames,
	}}

	changed, err := Apply(root, want24C, namer, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if changed || current(t, root, "0000:41:00.4") != "0" || current(t, root, "0000:81:00.4") != "0" {
		t.Error("a card of another model was written")
	}
}

func TestApplySkipsVFsOutsideTheVendorFramework(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4"})
	namer := l40sNamer()

	changed, err := Apply(root, want24C, namer, logr.Discard())
	var none *NoVirtualFunctionsError
	if !errors.As(err, &none) {
		t.Fatalf("Apply returned %v, want only a NoVirtualFunctionsError", err)
	}
	if changed {
		t.Error("changed = true on a card without vendor-specific VFs")
	}
	if len(namer.asked) != 0 {
		t.Errorf("NVML was asked about %v for a card it has nothing to do with", namer.asked)
	}
}

func TestApplySkipsAProfileTheCardDoesNotSupport(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s12C, creatable: []string{l40s24C}},
	)

	changed, err := Apply(root, map[string]string{"10de:26b9": "NVIDIA_L40S-48C"}, l40sNamer(), logr.Discard())
	var unsupported *UnsupportedProfileError
	if !errors.As(err, &unsupported) || unsupported.Profile != "NVIDIA_L40S-48C" {
		t.Fatalf("Apply returned %v, want an UnsupportedProfileError for NVIDIA_L40S-48C", err)
	}
	if !strings.Contains(err.Error(), "0000:41:00.0") {
		t.Errorf("the error %q does not name the card", err)
	}
	if !slices.Equal(unsupported.Offered, []string{"NVIDIA_L40S-12C", "NVIDIA_L40S-24C"}) {
		t.Errorf("offered = %q, want what the card offers instead", unsupported.Offered)
	}
	if changed || current(t, root, "0000:41:00.4") != l40s12C {
		t.Error("a VF was written for a profile the card does not support")
	}
}

// The list goes into the condition and the node event, both compared to the
// last one written, so its order must not follow the map.
func TestApplyListsOfferedTypesInOneOrder(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: "0"})
	names := map[string]string{}
	for i, name := range []string{"F", "B", "D", "A", "E", "C"} {
		names[fmt.Sprint(2000+i)] = "NVIDIA_L40S-" + name
	}
	namer := &fakeNamer{names: map[string]map[string]string{"0000:41:00.0": names}}

	_, err := Apply(root, want24C, namer, logr.Discard())
	var unsupported *UnsupportedProfileError
	want := []string{"NVIDIA_L40S-A", "NVIDIA_L40S-B", "NVIDIA_L40S-C", "NVIDIA_L40S-D", "NVIDIA_L40S-E", "NVIDIA_L40S-F"}
	if !errors.As(err, &unsupported) || !slices.Equal(unsupported.Offered, want) {
		t.Errorf("Apply returned %v, want the offered types sorted", err)
	}
}

// An empty list is a card the driver offers no vGPU type on at all, which
// takes a different fix than a typo in the layout.
func TestStatusOfSaysWhenTheCardOffersNoVGPUType(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: "0"})

	_, err := Apply(root, want24C, &fakeNamer{names: map[string]map[string]string{}}, logr.Discard())
	const want = "0000:41:00.0: the card does not support NVIDIA_L40S-24C and keeps its current profiles\n" +
		"instead of NVIDIA_L40S-24C the card offers no vGPU type"
	if st := statusOf(err); st.message != want {
		t.Errorf("condition message %q, want %q", st.message, want)
	}
}

func TestApplyReportsAnUnreadableCatalog(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s12C, creatable: []string{l40s24C}},
	)

	_, err := Apply(root, want24C, &fakeNamer{err: errors.New("nvml down")}, logr.Discard())
	if err == nil {
		t.Fatal("no error when the card's vGPU types cannot be read")
	}
	if got := current(t, root, "0000:41:00.4"); got != l40s12C {
		t.Errorf("VF changed to %s without a readable catalog", got)
	}
}

func TestApplyReportsACatalogItCannotRead(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s12C, creatable: []string{l40s24C}},
	)
	catalog := filepath.Join(root, "0000:41:00.4", "nvidia", "creatable_vgpu_types")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(catalog, 0o755); err != nil {
		t.Fatal(err)
	}

	changed, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err == nil || !strings.Contains(err.Error(), "0000:41:00.4") {
		t.Fatalf("Apply returned %v, want an error naming the VF whose catalog it cannot read", err)
	}
	if strings.Contains(err.Error(), "no VF carries") {
		t.Errorf("Apply returned %v: a card whose catalog was never read did not refuse anything", err)
	}
	if !changed {
		t.Error("changed = false after clearing a VF, so the plugin would keep advertising the old profile")
	}
}

func TestApplyWritesTheOtherVFsWhenOneCatalogCannotBeRead(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
		vf{addr: "0000:41:00.5", current: "0", creatable: []string{l40s24C}},
	)
	catalog := filepath.Join(root, "0000:41:00.4", "nvidia", "creatable_vgpu_types")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(catalog, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err == nil {
		t.Fatal("no error for the VF whose catalog cannot be read")
	}
	if got := current(t, root, "0000:41:00.5"); got != l40s24C {
		t.Errorf("the next VF has %s, want %s: one unreadable catalog stopped the card", got, l40s24C)
	}
}

func TestApplyKeepsEarlierFailuresWhenWriteAccessIsLost(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
		vf{addr: "0000:41:00.5", current: "0", creatable: []string{l40s24C}},
	)
	catalog := filepath.Join(root, "0000:41:00.4", "nvidia", "creatable_vgpu_types")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(catalog, 0o755); err != nil {
		t.Fatal(err)
	}
	refuseWrites(t, syscall.EACCES, "0000:41:00.5")

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err == nil || !strings.Contains(err.Error(), "0000:41:00.4") || !strings.Contains(err.Error(), "0000:41:00.5") {
		t.Errorf("Apply returned %v, want both the unreadable catalog and the refused write", err)
	}
}

// A VF can go away between the clearing pass and the writing pass, when the
// host removes the VFs; the failures already collected must not go with it.
func TestApplyKeepsEarlierFailuresWhenAVFDisappears(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
		vf{addr: "0000:41:00.5", current: l40s12C, creatable: []string{l40s24C}},
	)
	catalog := filepath.Join(root, "0000:41:00.4", "nvidia", "creatable_vgpu_types")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(catalog, 0o755); err != nil {
		t.Fatal(err)
	}
	orig := writeSysfs
	t.Cleanup(func() { writeSysfs = orig })
	writeSysfs = func(path, value string) error {
		if err := orig(path, value); err != nil {
			return err
		}
		if strings.Contains(path, "0000:41:00.5") && value == unconfigured {
			return os.Remove(path)
		}
		return nil
	}

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err == nil || !strings.Contains(err.Error(), "0000:41:00.4") || !strings.Contains(err.Error(), "0000:41:00.5") {
		t.Errorf("Apply returned %v, want both the unreadable catalog and the VF that went away", err)
	}
}

// The fixture is creatable_vgpu_types read from an L40S whose two VFs carry
// 24C, which takes the whole frame buffer: the header line and nothing else.
func TestApplyLeavesAFullCardAlone(t *testing.T) {
	full, err := os.ReadFile(filepath.Join("testdata", "creatable-l40s-full-card"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s24C},
		vf{addr: "0000:41:00.5", current: l40s24C},
		vf{addr: "0000:41:00.6", current: "0"},
	)
	for _, addr := range []string{"0000:41:00.4", "0000:41:00.5", "0000:41:00.6"} {
		writeCatalog(t, root, addr, string(full))
	}

	changed, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if changed || current(t, root, "0000:41:00.6") != "0" {
		t.Error("a full card was written to")
	}
}

func TestApplyStopsACardWhenAClearFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the file mode that makes the write fail")
	}
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9",
		vf{addr: "0000:41:00.4", current: l40s12C, creatable: []string{l40s24C}},
		vf{addr: "0000:41:00.5", current: l40s12C, creatable: []string{l40s24C}},
	)
	if err := os.Chmod(filepath.Join(root, "0000:41:00.4", "nvidia", "current_vgpu_type"), 0o444); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	if err == nil {
		t.Fatal("no error when a VF in use refuses to be cleared")
	}
	if got := current(t, root, "0000:41:00.5"); got != l40s12C {
		t.Errorf("the next VF was changed to %s after its card refused a clear", got)
	}
}

// refuseWrites makes the driver refuse writes to the given VFs with err, the
// way it refuses a type that no longer fits.
func refuseWrites(t *testing.T, err error, vfs ...string) {
	t.Helper()
	orig := writeSysfs
	t.Cleanup(func() { writeSysfs = orig })
	writeSysfs = func(path, value string) error {
		for _, vf := range vfs {
			if strings.Contains(path, vf) && value != unconfigured {
				return err
			}
		}
		return orig(path, value)
	}
}

func TestApplyTreatsARefusedWriteAsTheCardsLimit(t *testing.T) {
	for name, cause := range map[string]error{"invalid": syscall.EINVAL, "not permitted": syscall.EPERM} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeCard(t, root, "0000:41:00.0", "10de", "26b9",
				vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
				vf{addr: "0000:41:00.5", current: "0", creatable: []string{l40s24C}},
				vf{addr: "0000:41:00.6", current: "0", creatable: []string{l40s24C}},
			)
			refuseWrites(t, cause, "0000:41:00.5")

			changed, err := Apply(root, want24C, l40sNamer(), logr.Discard())
			if err != nil {
				t.Errorf("a refused write is the card's instance limit, not an error: %v", err)
			}
			if !changed {
				t.Error("changed = false although the first VF was written")
			}
			if got := current(t, root, "0000:41:00.6"); got != "0" {
				t.Errorf("the VF after the refused one was written (%s); the card has no room left", got)
			}
		})
	}
}

func TestApplyReportsLostWriteAccess(t *testing.T) {
	for name, cause := range map[string]error{"permission": syscall.EACCES, "read-only sysfs": syscall.EROFS} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeCard(t, root, "0000:41:00.0", "10de", "26b9",
				vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
			)
			refuseWrites(t, cause, "0000:41:00.4")

			if _, err := Apply(root, want24C, l40sNamer(), logr.Discard()); err == nil {
				t.Error("no error when sysfs cannot be written at all")
			}
		})
	}
}

func TestApplyReportsAModelWhoseCardsHaveNoVFs(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9")

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	var none *NoVirtualFunctionsError
	if !errors.As(err, &none) || none.Model != "10de:26b9" {
		t.Errorf("Apply returned %v, want a NoVirtualFunctionsError for 10de:26b9", err)
	}
}

// A model split on one card and given whole on another, as the per-card
// layout allows, is not a missing-VF case.
func TestApplyAcceptsAWholeCardNextToASplitOneOfTheSameModel(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9", vf{addr: "0000:41:00.4", current: l40s24C})
	writeCard(t, root, "0000:82:00.0", "10de", "26b9")

	if _, err := Apply(root, want24C, l40sNamer(), logr.Discard()); err != nil {
		t.Errorf("Apply returned %v for a whole card next to a split one", err)
	}
}

// An empty card that cannot take a single instance does not carry the
// profile, whatever the reason: a catalog that does not list it, or a driver
// that refuses the first write.
func TestApplyReportsACardLeftWithoutAnInstance(t *testing.T) {
	full, err := os.ReadFile(filepath.Join("testdata", "creatable-l40s-full-card"))
	if err != nil {
		t.Fatal(err)
	}
	t.Run("catalog without the profile", func(t *testing.T) {
		root := t.TempDir()
		writeCard(t, root, "0000:41:00.0", "10de", "26b9",
			vf{addr: "0000:41:00.4", current: "0"},
			vf{addr: "0000:41:00.5", current: "0"},
		)
		for _, addr := range []string{"0000:41:00.4", "0000:41:00.5"} {
			writeCatalog(t, root, addr, string(full))
		}
		_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
		assertOnlyNoInstance(t, err)
	})
	t.Run("first write refused", func(t *testing.T) {
		root := t.TempDir()
		writeCard(t, root, "0000:41:00.0", "10de", "26b9",
			vf{addr: "0000:41:00.4", current: "0", creatable: []string{l40s24C}},
			vf{addr: "0000:41:00.5", current: "0", creatable: []string{l40s24C}},
		)
		refuseWrites(t, syscall.EPERM, "0000:41:00.4")
		_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
		const want = "0000:41:00.0: no VF carries NVIDIA_L40S-24C: the card refused the first instance: " +
			"setting vGPU type " + l40s24C + " on 0000:41:00.4: operation not permitted"
		if err == nil || err.Error() != want {
			t.Errorf("Apply returned %v, want the driver's refusal %q", err, want)
		}
	})
}

func assertOnlyNoInstance(t *testing.T, err error) {
	t.Helper()
	const want = "0000:41:00.0: no VF carries NVIDIA_L40S-24C: no free VF's creatable_vgpu_types listed it"
	if err == nil || err.Error() != want {
		t.Errorf("Apply returned %v, want only %q", err, want)
	}
}

func TestApplyNamesAModelWithoutVFsOnce(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9")
	writeCard(t, root, "0000:81:00.0", "10de", "26b9")

	_, err := Apply(root, want24C, l40sNamer(), logr.Discard())
	count := 0
	forEachLeaf(err, func(e error) {
		var none *NoVirtualFunctionsError
		if errors.As(e, &none) {
			count++
		}
	})
	if count != 1 {
		t.Errorf("Apply returned %v, want one NoVirtualFunctionsError for the model", err)
	}
}

func TestApplyNamesModelsWithoutVFsInAStableOrder(t *testing.T) {
	root := t.TempDir()
	writeCard(t, root, "0000:41:00.0", "10de", "26b9")
	writeCard(t, root, "0000:81:00.0", "10de", "2330")
	want := map[string]string{"10de:26b9": "NVIDIA_L40S-24C", "10de:2330": "NVIDIA_H100-80C"}

	_, first := Apply(root, want, l40sNamer(), logr.Discard())
	if first == nil {
		t.Fatal("no error for two models without VFs")
	}
	for range 50 {
		if _, err := Apply(root, want, l40sNamer(), logr.Discard()); err == nil || err.Error() != first.Error() {
			t.Fatalf("Apply returned %q after %q: the condition message would flap", err, first)
		}
	}
}
