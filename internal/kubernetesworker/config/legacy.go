package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
	"github.com/cozystack/cozystack/internal/kubernetesworker/classname"
)

// RollbackHoldAnnotation prevents the classifier from moving a restored pool
// onto a class again before the operator finishes the rollback.
const RollbackHoldAnnotation = "workerclasses.cozystack.io/migration-hold"

// RestoredForRollback is the hold set by workerclass-restore. The operator
// removes it explicitly on a cancelled rollback or a later upgrade.
const RestoredForRollback = "restored-for-rollback"

// MigrationHeld reports a pool HelmRelease that carries RollbackHoldAnnotation,
// whatever its value.
func MigrationHeld(annotations map[string]string) bool {
	_, held := annotations[RollbackHoldAnnotation]
	return held
}

// RendererAnnotation marks a MachineDeployment the class-aware
// kubernetes-nodes chart rendered, and ClassAnnotation names the class it was
// rendered with.
const (
	RendererAnnotation = "workerclasses.cozystack.io/renderer"
	ClassAnnotation    = "workerclasses.cozystack.io/class"
	// DefaultsAnnotation on that MachineDeployment carries the sha256 of the
	// worker defaults its chart revision renders a pool without a class from.
	DefaultsAnnotation = "workerclasses.cozystack.io/defaults"
)

// LegacyClass is the class that renders a pool without a class exactly as
// its stored OS settings do, and the OS keys moving the pool onto it removes.
// It returns a nil spec for a pool that already has a class.
//
// Automatic NVIDIA modules are not written into the class: a class without
// kernelModules applies the same rule from the pool's gpus.
func LegacyClass(pool map[string]any) (name string, spec *workers.WorkerClassSpec, remove []string, err error) {
	if current, err := ClassName(pool); err != nil || current != "" {
		return "", nil, nil, err
	}
	resolved, err := Resolve(nil, pool)
	if err != nil {
		return "", nil, nil, err
	}
	spec = &workers.WorkerClassSpec{Bootstrap: workers.BootstrapTalos, Talos: &workers.TalosSettings{}}
	data, err := json.Marshal(resolved.Talos)
	if err != nil {
		return "", nil, nil, err
	}
	// The chart before WorkerClass rendered registry mirrors verbatim, so a
	// key the class cannot carry would change the pool's templates.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(spec.Talos); err != nil {
		return "", nil, nil, fmt.Errorf("talos: %w; a WorkerClass cannot carry it", err)
	}
	if err = withinCRDLimits(*spec.Talos); err != nil {
		return "", nil, nil, fmt.Errorf("talos.%w; a WorkerClass cannot carry it", err)
	}
	if _, set := pool["kernelModules"]; set {
		modules := resolved.KernelModules
		spec.KernelModules = &modules
	}
	if resolved.Source == "proxmox" {
		spec.Substrates = &workers.Substrates{Proxmox: &workers.ProxmoxSource{TemplateTags: resolved.TemplateTags}}
	} else if resolved.Source == "builtin" {
		image := &workers.TalosImageSource{Builtin: &workers.BuiltinSource{Version: resolved.TalosVersion, SchematicID: resolved.SchematicID}}
		spec.Substrates = &workers.Substrates{KubeVirt: &workers.KubeVirtSource{OSImage: image}}
	} else if factory, set := resolved.OSImage["factory"]; set {
		image := &workers.TalosImageSource{Factory: &workers.FactorySource{}}
		if data, err = json.Marshal(factory); err != nil {
			return "", nil, nil, err
		}
		if err = json.Unmarshal(data, image.Factory); err != nil {
			return "", nil, nil, err
		}
		spec.Substrates = &workers.Substrates{KubeVirt: &workers.KubeVirtSource{OSImage: image}}
	}
	// The class must resolve exactly as the stored settings did: every value
	// the templates read, not only the Talos block.
	classed, err := Resolve(spec, withoutOSSettings(pool))
	if err != nil {
		return "", nil, nil, fmt.Errorf("the class carrying the stored settings is refused: %w", err)
	}
	if path, err := changedResolvedPath(resolved, classed); err != nil {
		return "", nil, nil, err
	} else if path != "" {
		return "", nil, nil, fmt.Errorf("%s cannot be represented by a WorkerClass without changing the pool's templates", path)
	}
	hash, err := classname.Hash(*spec)
	if err != nil {
		return "", nil, nil, err
	}
	return LegacyClassPrefix + hash, spec, OSSettings(pool), nil
}

func withoutOSSettings(pool map[string]any) map[string]any {
	out := maps.Clone(pool)
	for _, field := range OSFields {
		object, member, nested := strings.Cut(field, ".")
		if !nested {
			delete(out, object)
			continue
		}
		if parent, ok := out[object].(map[string]any); ok {
			parent = maps.Clone(parent)
			delete(parent, member)
			out[object] = parent
		}
	}
	return out
}
