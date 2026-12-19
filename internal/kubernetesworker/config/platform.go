package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/classname"
)

// PlatformClass is the class an alias for the Talos family resolves to: the
// platform's Talos settings over the pins and policy defaults this release
// ships, named after its content so that a release or a values change gives
// a new class and leaves the pools on the old one where they are.
func PlatformClass(platform map[string]any) (string, *workers.WorkerClassSpec, error) {
	var defaults policyDefaults
	if err := json.Unmarshal(defaultsJSON, &defaults); err != nil {
		return "", nil, err
	}
	talos := maps.Clone(defaults.Talos)
	// An empty string keeps the release default: the pre-class chart let an
	// unused Image Factory URL be empty, and such a value reaches here from
	// the platform's deprecated talos defaults.
	for key, value := range platform {
		if value != nil && value != "" {
			talos[key] = value
		}
	}
	raw, err := json.Marshal(talos)
	if err != nil {
		return "", nil, err
	}
	spec := &workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos, Talos: &workers.TalosSettings{}}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(spec.Talos); err != nil {
		return "", nil, fmt.Errorf("platform Talos settings: %w", err)
	}
	if err = withinCRDLimits(*spec.Talos); err != nil {
		return "", nil, fmt.Errorf("platform Talos settings: %w", err)
	}
	if _, err = Resolve(spec, map[string]any{ClassField: "platform"}); err != nil {
		return "", nil, fmt.Errorf("platform Talos settings: %w", err)
	}
	hash, err := classname.Hash(*spec)
	if err != nil {
		return "", nil, err
	}
	return string(workers.BootstrapTalos) + "-" + hash, spec, nil
}

// The WorkerClass CRD limits; the API server refuses a class past them.
const (
	maxRegistryMirrors = 64
	maxMirrorEndpoints = 32
	maxSysctls         = 128
)

func withinCRDLimits(talos workers.TalosSettings) error {
	if len(talos.RegistryMirrors) > maxRegistryMirrors {
		return fmt.Errorf("registryMirrors takes at most %d registries, got %d", maxRegistryMirrors, len(talos.RegistryMirrors))
	}
	for name, mirror := range talos.RegistryMirrors {
		if mirror.Endpoints != nil && len(*mirror.Endpoints) > maxMirrorEndpoints {
			return fmt.Errorf("registryMirrors.%s.endpoints takes at most %d URLs, got %d", name, maxMirrorEndpoints, len(*mirror.Endpoints))
		}
	}
	if len(talos.Sysctls) > maxSysctls {
		return fmt.Errorf("sysctls takes at most %d entries, got %d", maxSysctls, len(talos.Sysctls))
	}
	return nil
}
