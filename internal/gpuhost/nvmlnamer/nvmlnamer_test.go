// SPDX-License-Identifier: Apache-2.0

package nvmlnamer

import (
	"reflect"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/NVIDIA/go-nvml/pkg/nvml/mock"
)

// typeID has the numeric kind of go-nvml's driver-backed vGPU type id, which
// the go-nvml mock, a struct, does not.
type typeID uint32

// The trimmed forms are what the plugin advertises for a type it reads from
// creatable_vgpu_types, whose parser drops the spaces around a name.
var typeNames = map[typeID]string{1000: "NVIDIA L40S-24C", 1001: "NVIDIA  L40S-12C ", 1002: " NVIDIA L40S-6C"}

func (id typeID) GetName() (string, nvml.Return) {
	name, ok := typeNames[id]
	if !ok {
		return "", nvml.ERROR_NOT_FOUND
	}
	return name, nvml.SUCCESS
}

func (typeID) GetBAR1Info() (nvml.VgpuTypeBar1Info, nvml.Return)       { panic("unused") }
func (typeID) GetCapabilities(nvml.VgpuCapability) (bool, nvml.Return) { panic("unused") }
func (typeID) GetClass() (string, nvml.Return)                         { panic("unused") }
func (typeID) GetCreatablePlacements(nvml.Device) (nvml.VgpuPlacementList, nvml.Return) {
	panic("unused")
}
func (typeID) GetDeviceID() (uint64, uint64, nvml.Return)      { panic("unused") }
func (typeID) GetFrameRateLimit() (uint32, nvml.Return)        { panic("unused") }
func (typeID) GetFramebufferSize() (uint64, nvml.Return)       { panic("unused") }
func (typeID) GetGpuInstanceProfileId() (uint32, nvml.Return)  { panic("unused") }
func (typeID) GetLicense() (string, nvml.Return)               { panic("unused") }
func (typeID) GetMaxInstances(nvml.Device) (int, nvml.Return)  { panic("unused") }
func (typeID) GetMaxInstancesPerVm() (int, nvml.Return)        { panic("unused") }
func (typeID) GetNumDisplayHeads() (int, nvml.Return)          { panic("unused") }
func (typeID) GetResolution(int) (uint32, uint32, nvml.Return) { panic("unused") }
func (typeID) GetSupportedPlacements(nvml.Device) (nvml.VgpuPlacementList, nvml.Return) {
	panic("unused")
}

func nvmlLib(ids ...nvml.VgpuTypeId) (*mock.Interface, *int) {
	shutdowns := 0
	dev := &mock.Device{
		GetSupportedVgpusFunc: func() ([]nvml.VgpuTypeId, nvml.Return) { return ids, nvml.SUCCESS },
	}
	return &mock.Interface{
		InitFunc:     func() nvml.Return { return nvml.SUCCESS },
		ShutdownFunc: func() nvml.Return { shutdowns++; return nvml.SUCCESS },
		DeviceGetHandleByPciBusIdFunc: func(addr string) (nvml.Device, nvml.Return) {
			if addr != "0000:41:00.0" {
				return nil, nvml.ERROR_NOT_FOUND
			}
			return dev, nvml.SUCCESS
		},
	}, &shutdowns
}

func TestNamerNamesTypesTheWayThePluginAdvertisesThem(t *testing.T) {
	lib, shutdowns := nvmlLib(typeID(1000), typeID(1001), typeID(1002))

	names, err := Namer{Lib: lib}.TypeNames("0000:41:00.0")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"1000": "NVIDIA_L40S-24C", "1001": "NVIDIA_L40S-12C", "1002": "NVIDIA_L40S-6C"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("TypeNames() = %v, want %v", names, want)
	}
	if *shutdowns != 1 {
		t.Errorf("NVML shut down %d times, want 1", *shutdowns)
	}
}

func TestNamerFailsWithoutTheCard(t *testing.T) {
	lib, shutdowns := nvmlLib(typeID(1000))

	if _, err := (Namer{Lib: lib}).TypeNames("0000:81:00.0"); err == nil {
		t.Error("no error for a card NVML does not know")
	}
	if *shutdowns != 1 {
		t.Errorf("NVML shut down %d times, want 1", *shutdowns)
	}
}

func TestNamerFailsOnAnUnnamedType(t *testing.T) {
	lib, _ := nvmlLib(typeID(1000), typeID(2000))

	if _, err := (Namer{Lib: lib}).TypeNames("0000:41:00.0"); err == nil {
		t.Error("no error when a type has no name")
	}
}

func TestNamerFailsOnANonNumericType(t *testing.T) {
	lib, _ := nvmlLib(&mock.VgpuTypeId{GetNameFunc: func() (string, nvml.Return) { return "x", nvml.SUCCESS }})

	if _, err := (Namer{Lib: lib}).TypeNames("0000:41:00.0"); err == nil {
		t.Error("no error for a type id without a numeric value")
	}
}

func TestNamerFailsWhenNVMLDoesNotStart(t *testing.T) {
	lib := &mock.Interface{InitFunc: func() nvml.Return { return nvml.ERROR_LIBRARY_NOT_FOUND }}

	if _, err := (Namer{Lib: lib}).TypeNames("0000:41:00.0"); err == nil {
		t.Error("no error when NVML cannot start")
	}
}
