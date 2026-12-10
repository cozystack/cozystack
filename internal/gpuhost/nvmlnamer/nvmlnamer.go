// SPDX-License-Identifier: Apache-2.0

// Package nvmlnamer names vGPU types through NVML, which needs cgo.
package nvmlnamer

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Namer reads supported vGPU types through the host driver's
// libnvidia-ml.so.1, which go-nvml loads at Init. NVML's vGPU type ids are the
// ids current_vgpu_type takes; the device plugin's NVML fallback relies on the
// same correspondence. go-nvml hides the id behind an interface over an
// unexported uint32, hence the reflection.
type Namer struct {
	Lib nvml.Interface
}

func (n Namer) TypeNames(pf string) (map[string]string, error) {
	if ret := n.Lib.Init(); ret != nvml.SUCCESS && ret != nvml.ERROR_ALREADY_INITIALIZED {
		return nil, fmt.Errorf("initializing NVML: %v", ret)
	}
	defer func() { _ = n.Lib.Shutdown() }()

	dev, ret := n.Lib.DeviceGetHandleByPciBusId(pf)
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("getting the NVML handle of %s: %v", pf, ret)
	}
	types, ret := dev.GetSupportedVgpus()
	if ret != nvml.SUCCESS {
		return nil, fmt.Errorf("listing supported vGPU types of %s: %v", pf, ret)
	}
	names := make(map[string]string, len(types))
	for _, t := range types {
		name, ret := t.GetName()
		if ret != nvml.SUCCESS {
			return nil, fmt.Errorf("reading a vGPU type name of %s: %v", pf, ret)
		}
		v := reflect.ValueOf(t)
		if !v.CanUint() {
			return nil, fmt.Errorf("vGPU type %v of %s has no numeric id", t, pf)
		}
		names[fmt.Sprint(v.Uint())] = strings.Join(strings.Fields(name), "_")
	}
	return names, nil
}
