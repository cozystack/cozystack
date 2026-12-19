package config

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	workers "github.com/cozystack/cozystack/api/workers/v1alpha1"
)

//go:embed defaults.json
var defaultsJSON []byte

// The Kairos minimum lives apart from defaults.json, whose digest the
// migration compares: a Kairos change must not make Talos pools wait.
//
//go:embed kairos.json
var kairosJSON []byte

type kairosDefaults struct {
	MinimumKubernetesMinor string `json:"kairosMinimumKubernetesMinor"`
}

const ClassField = "workerClassName"

var (
	fullVersion   = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9a-z.]+)?$`)
	minorVersion  = regexp.MustCompile(`^v[0-9]+\.[0-9]+$`)
	schematic     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	factoryURL    = regexp.MustCompile(`^https?://[A-Za-z0-9._~:/?#\[\]@!&'()*+,;=%-]+$`)
	ociRepository = regexp.MustCompile(`^([A-Za-z0-9]|\[[0-9A-Fa-f:.]+\])[-A-Za-z0-9._:/@]*$`)
	talosMinor    = regexp.MustCompile(`^v[0-9]+\.[0-9]+`)
	moduleName    = regexp.MustCompile(`^[a-z0-9_-]+$`)
	moduleParam   = regexp.MustCompile("^[^$`\\\\'\"]+$")
	graphic       = regexp.MustCompile(`^[[:graph:]]+$`)
	talosTag      = regexp.MustCompile(`^talos-v[0-9]+\.[0-9]+\.[0-9]+`)
)

type Resolved struct {
	Bootstrap         workers.Bootstrap
	Talos             map[string]any
	OSImage           map[string]any
	KernelModules     []workers.KernelModule
	TemplateTags      []string
	Source            string
	TalosVersion      string
	SchematicID       string
	FactoryURL        string
	KubernetesVersion string
}

type policyDefaults struct {
	KubernetesVersion      string              `json:"kubernetesVersion"`
	Talos                  map[string]any      `json:"talos"`
	TalosKubernetesSupport map[string][]string `json:"talosKubernetesSupport"`
}

// OSFields are the pool keys that only a pool without a class may carry: on a
// pool with a class its WorkerClass is the whole OS profile.
var OSFields = []string{"talos", "kernelModules", "osImage", "proxmox.templateTags"}

// ResolvedFields are the only pool keys Resolve reads, since it sees the
// pool through them: two pools equal on all of them resolve the same way.
var ResolvedFields = []string{"version", "substrate", "talos", "kernelModules", "osImage", "gpus", "proxmox", "sshKeys"}

// LegacyClassPrefix starts the name of every class the platform migration
// generates for pools that stored their own OS settings.
const LegacyClassPrefix = "legacy-"

// Alias reports a family name a pool may request in place of a class; the
// mutating webhook replaces it with the platform's current class of that
// family, if the platform publishes one.
func Alias(name string) bool {
	return name == string(workers.BootstrapTalos)
}

// OSSettings lists the OS keys present in pool, in OSFields order. Presence is
// the test, not content: an empty value is a choice too.
func OSSettings(pool map[string]any) []string {
	var present []string
	for _, field := range OSFields {
		object, key, nested := strings.Cut(field, ".")
		if !nested {
			if _, ok := pool[field]; ok {
				present = append(present, field)
			}
			continue
		}
		if _, ok := asMap(pool[object])[key]; ok {
			present = append(present, field)
		}
	}
	return present
}

// DefaultSubstrate is the substrate of a pool that stores none, the
// kubernetes-nodes chart's default.
const DefaultSubstrate = "kubevirt"

// Substrate is the substrate a pool runs on.
func Substrate(pool map[string]any) string {
	if v, ok := pool["substrate"].(string); ok && v != "" {
		return v
	}
	return DefaultSubstrate
}

func ClassName(pool map[string]any) (string, error) {
	v, ok := pool[ClassField]
	if !ok {
		return "", nil
	}
	// A null cannot mean "keep the class": it is refused, not read as unset.
	if v == nil {
		return "", fmt.Errorf("%s: got null, want string", ClassField)
	}
	name, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", ClassField)
	}
	return name, nil
}

// Resolve returns the effective worker OS configuration. A pool with a class
// takes all of it from the class; a pool without one, which predates
// WorkerClass, keeps the values it stores over the chart's policy defaults.
func Resolve(class *workers.WorkerClassSpec, pool map[string]any) (*Resolved, error) {
	view := make(map[string]any, len(ResolvedFields))
	for _, key := range ResolvedFields {
		if value, present := pool[key]; present {
			view[key] = value
		}
	}
	pool = view
	if err := validatePoolScalarTypes(pool); err != nil {
		return nil, err
	}
	// Decoded per call: out.Talos starts as this map and is then written to.
	var defaults policyDefaults
	if err := json.Unmarshal(defaultsJSON, &defaults); err != nil {
		return nil, err
	}
	out := &Resolved{Bootstrap: workers.BootstrapTalos, Talos: defaults.Talos, OSImage: map[string]any{}, KernelModules: []workers.KernelModule{}}
	version, ok := pool["version"].(string)
	if !ok {
		version = defaults.KubernetesVersion
	}
	if !minorVersion.MatchString(version) {
		return nil, fmt.Errorf("version %q must be a Kubernetes minor", version)
	}
	out.KubernetesVersion = version
	keys, err := stringList(pool["sshKeys"])
	if err != nil {
		return nil, PoolError{fmt.Errorf("sshKeys: %w", err)}
	}
	for _, key := range keys {
		// The key lands in cloud-config, where a line break starts a new directive.
		if key == "" || strings.ContainsAny(key, "\r\n") {
			return nil, PoolError{fmt.Errorf("sshKeys: a key must be a single non-empty line")}
		}
	}
	if class != nil {
		if class.Bootstrap != workers.BootstrapTalos && class.Bootstrap != workers.BootstrapKairos {
			return nil, fmt.Errorf("unsupported bootstrap %q", class.Bootstrap)
		}
		if present := OSSettings(pool); len(present) > 0 {
			return nil, PoolError{fmt.Errorf("pool: %s is set by the WorkerClass and cannot be set on a pool; choose a class with the settings you need", strings.Join(present, ", "))}
		}
		if class.Bootstrap == workers.BootstrapKairos {
			return kairos(class, pool, out, keys)
		}
		if class.Talos == nil {
			return nil, fmt.Errorf("bootstrap talos needs talos settings")
		}
	}
	if len(keys) > 0 {
		return nil, PoolError{fmt.Errorf("sshKeys: Talos has no SSH server")}
	}
	if class != nil {
		out.Talos = classTalos(*class.Talos)
	} else {
		for key, value := range asMap(pool["talos"]) {
			// A null member is not set: the typed Go client sends
			// registryMirrors as null, and Helm drops it against the chart
			// default instead of applying it.
			if value != nil {
				out.Talos[key] = value
			}
		}
	}
	if err := resolveModules(class, pool, out); err != nil {
		return nil, err
	}
	substrate := Substrate(pool)
	if substrate == "proxmox" {
		return proxmox(class, pool, out, defaults)
	}
	if substrate != "kubevirt" {
		return nil, fmt.Errorf("unsupported substrate %q", substrate)
	}
	var image any
	if class != nil {
		if class.Substrates != nil && class.Substrates.KubeVirt != nil {
			image = class.Substrates.KubeVirt.OSImage
		}
	} else if v := pool["osImage"]; v != nil {
		// A null osImage is not set: a pool stored with one before WorkerClass
		// rendered, since Helm drops it against the chart default.
		image = v
	}
	if image != nil {
		data, err := json.Marshal(image)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(data, &out.OSImage); err != nil {
			return nil, err
		}
		if out.OSImage == nil {
			out.OSImage = map[string]any{}
		}
	}
	_, builtin := out.OSImage["builtin"]
	_, factory := out.OSImage["factory"]
	if builtin && factory {
		return nil, fmt.Errorf("osImage: set only one of osImage.builtin or osImage.factory")
	}
	out.Source = "factory"
	selection := map[string]any{}
	if builtin {
		out.Source = "builtin"
		selection = asMap(out.OSImage["builtin"])
	} else if factory {
		selection = asMap(out.OSImage["factory"])
	}
	out.TalosVersion = fallback(selection["version"], out.Talos["version"])
	out.SchematicID = fallback(selection["schematicID"], out.Talos["schematicID"])
	out.FactoryURL = fallback(selection["imageFactoryURL"], out.Talos["imageFactoryURL"])
	if err := validateTalos(out, defaults, origin(class, "osImage."+out.Source, selection)); err != nil {
		return nil, err
	}
	return out, nil
}

// kairos resolves a pool on a Kairos class, whose workers boot the class's
// disk and join with its exact Kubernetes release.
func kairos(class *workers.WorkerClassSpec, pool map[string]any, out *Resolved, keys []string) (*Resolved, error) {
	var defaults kairosDefaults
	if err := json.Unmarshal(kairosJSON, &defaults); err != nil {
		return nil, err
	}
	if class.Image == nil {
		return nil, fmt.Errorf("bootstrap kairos needs an image")
	}
	if nonempty(pool["gpus"]) {
		return nil, PoolError{fmt.Errorf("gpus: Kairos workers have no NVIDIA driver path; use a Talos class for a GPU pool")}
	}
	switch substrate := Substrate(pool); substrate {
	case "kubevirt":
	case "proxmox":
		// The worker disk is the Proxmox template the class selects; image
		// still names the release its kubelet and kubeadm carry.
		if class.Substrates == nil || class.Substrates.Proxmox == nil || len(class.Substrates.Proxmox.TemplateTags) == 0 {
			return nil, fmt.Errorf("substrate proxmox needs a WorkerClass with substrates.proxmox.templateTags")
		}
		out.TemplateTags = slices.Clone(class.Substrates.Proxmox.TemplateTags)
	default:
		return nil, PoolError{fmt.Errorf("bootstrap kairos requires substrate kubevirt or proxmox, not %q", substrate)}
	}
	// The bootstrap provider holds a single sshPublicKey.
	if len(keys) > 1 {
		return nil, PoolError{fmt.Errorf("sshKeys: a Kairos worker authorizes a single key, got %d", len(keys))}
	}
	// Below the minimum no class of the pool's minor exists, so choosing one
	// is no remedy.
	if !minorAtLeast(out.KubernetesVersion, defaults.MinimumKubernetesMinor) {
		return nil, PoolError{fmt.Errorf("version %s: Kairos workers need Kubernetes %s or later; raise the pool's version and choose a Kairos WorkerClass for that minor", out.KubernetesVersion, defaults.MinimumKubernetesMinor)}
	}
	release := class.Image.KubernetesVersion
	if !strings.HasPrefix(release, out.KubernetesVersion+".") {
		return nil, fmt.Errorf("image.kubernetesVersion %s is not a release of the pool's version %s", release, out.KubernetesVersion)
	}
	out.Bootstrap = workers.BootstrapKairos
	out.Talos = nil
	out.Source = "kairos"
	out.KubernetesVersion = release
	return out, nil
}

// minorAtLeast compares two vMAJOR.MINOR versions numerically.
func minorAtLeast(version, minimum string) bool {
	parse := func(v string) (int, int, bool) {
		major, minor, ok := strings.Cut(strings.TrimPrefix(v, "v"), ".")
		a, errA := strconv.Atoi(major)
		b, errB := strconv.Atoi(minor)
		return a, b, ok && errA == nil && errB == nil
	}
	vMajor, vMinor, okV := parse(version)
	mMajor, mMinor, okM := parse(minimum)
	return okV && okM && (vMajor > mMajor || vMajor == mMajor && vMinor >= mMinor)
}

// classTalos is the class's Talos configuration as the chart reads it. An
// optional setting the class omits is empty, never a chart default.
func classTalos(t workers.TalosSettings) map[string]any {
	talos := map[string]any{
		"version":             t.Version,
		"schematicID":         t.SchematicID,
		"imageFactoryURL":     t.ImageFactoryURL,
		"imageFactoryCA":      t.ImageFactoryCA,
		"installerRepository": t.InstallerRepository,
		"registryMirrors":     map[string]any{},
		"sysctls":             map[string]any{},
	}
	for name, mirror := range t.RegistryMirrors {
		data, _ := json.Marshal(mirror)
		var value map[string]any
		_ = json.Unmarshal(data, &value)
		talos["registryMirrors"].(map[string]any)[name] = value
	}
	for name, value := range t.Sysctls {
		talos["sysctls"].(map[string]any)[name] = value
	}
	return talos
}

func resolveModules(class *workers.WorkerClassSpec, pool map[string]any, out *Resolved) error {
	if class != nil && class.KernelModules != nil {
		out.KernelModules = slices.Clone(*class.KernelModules)
		return validateModules(out.KernelModules)
	}
	if raw, present := pool["kernelModules"]; class == nil && present {
		// The chart reads name and parameters by their exact key, while JSON
		// decoding matches either case-insensitively.
		items, _ := raw.([]any)
		for i, item := range items {
			for key := range asMap(item) {
				for _, field := range []string{"name", "parameters"} {
					if key != field && strings.EqualFold(key, field) {
						return fmt.Errorf("kernelModules[%d].%s: the chart reads %s", i, key, field)
					}
				}
			}
		}
		data, err := json.Marshal(raw)
		if err != nil {
			return err
		}
		var modules []workers.KernelModule
		if err = json.Unmarshal(data, &modules); err != nil {
			return fmt.Errorf("kernelModules: %w", err)
		}
		out.KernelModules = modules
		return validateModules(out.KernelModules)
	}
	gpus, _ := pool["gpus"].([]any)
	for _, raw := range gpus {
		if name, _ := asMap(raw)["name"].(string); strings.HasPrefix(name, "nvidia.com/") {
			for _, m := range []string{"nvidia", "nvidia_uvm", "nvidia_drm", "nvidia_modeset"} {
				module := workers.KernelModule{Name: m}
				if m == "nvidia" {
					module.Parameters = []string{"NVreg_NvLinkDisable=1"}
				}
				out.KernelModules = append(out.KernelModules, module)
			}
			break
		}
	}
	return nil
}

func proxmox(class *workers.WorkerClassSpec, pool map[string]any, out *Resolved, defaults policyDefaults) (*Resolved, error) {
	out.Source = "proxmox"
	out.TalosVersion, _ = out.Talos["version"].(string)
	out.SchematicID, _ = out.Talos["schematicID"].(string)
	if class != nil {
		if class.Substrates == nil || class.Substrates.Proxmox == nil {
			return nil, fmt.Errorf("substrate proxmox needs a WorkerClass with substrates.proxmox.templateTags")
		}
		out.TemplateTags = slices.Clone(class.Substrates.Proxmox.TemplateTags)
	} else {
		if nonempty(pool["osImage"]) {
			return nil, fmt.Errorf("osImage is not a Proxmox source")
		}
		// A null is not set: a pool stored with one before WorkerClass rendered,
		// since Helm drops it against the chart default.
		if raw := asMap(pool["proxmox"])["templateTags"]; raw != nil {
			tags, err := stringList(raw)
			if err != nil {
				return nil, fmt.Errorf("proxmox.templateTags: %w", err)
			}
			out.TemplateTags = tags
		}
	}
	if len(out.TemplateTags) == 0 {
		return nil, fmt.Errorf("proxmox.templateTags must not be empty")
	}
	// The template is the boot disk and the Talos release reaches only the
	// installer, so a tag naming another release would boot the old kernel.
	for _, tag := range out.TemplateTags {
		if talosTag.MatchString(tag) && tag != "talos-"+out.TalosVersion {
			return nil, fmt.Errorf("proxmox.templateTags selects a template tagged %q, but talos.version is %q", tag, out.TalosVersion)
		}
	}
	if err := validateTalos(out, defaults, origin(class, "", nil)); err != nil {
		return nil, err
	}
	return out, nil
}

// PoolError refuses a value the pool sets itself, so admission names the
// pool rather than the class the value overrides.
type PoolError struct{ error }

// originFunc names the field a refused value came from.
type originFunc func(key string) string

// origin names the selected image member when it supplies the value, since it
// wins over talos.<key>.
func origin(class *workers.WorkerClassSpec, selectionPath string, selection map[string]any) originFunc {
	source := strings.TrimPrefix(selectionPath, "osImage.")
	return func(key string) string {
		if own, _ := selection[key].(string); own != "" && selectionPath != "" {
			if class != nil {
				return "substrates.kubevirt.osImage." + source + "." + key
			}
			return selectionPath + "." + key
		}
		return "talos." + key
	}
}

// refuse names the field the refused value came from.
func refuse(from originFunc, key, format string, args ...any) error {
	return fmt.Errorf(format, append([]any{from(key)}, args...)...)
}

func validateTalos(out *Resolved, defaults policyDefaults, from originFunc) error {
	if !fullVersion.MatchString(out.TalosVersion) {
		return refuse(from, "version", "%s %q must be a full release", out.TalosVersion)
	}
	if !schematic.MatchString(out.SchematicID) {
		return refuse(from, "schematicID", "%s %q is invalid", out.SchematicID)
	}
	if installer, _ := out.Talos["installerRepository"].(string); !ociRepository.MatchString(installer) {
		return refuse(from, "installerRepository", "%s %q is not an OCI repository such as factory.talos.dev/installer", installer)
	}
	minor := talosMinor.FindString(out.TalosVersion)
	if supported, known := defaults.TalosKubernetesSupport[minor]; known && !slices.Contains(supported, out.KubernetesVersion) {
		return refuse(from, "version", "%s %s does not support Kubernetes %s", out.TalosVersion, out.KubernetesVersion)
	}
	if out.Source == "factory" {
		u, err := url.Parse(out.FactoryURL)
		if err != nil || u.Hostname() == "" || !factoryURL.MatchString(out.FactoryURL) {
			return refuse(from, "imageFactoryURL", "%s %q must be an HTTP(S) URL", out.FactoryURL)
		}
	}
	return nil
}

func validatePoolScalarTypes(pool map[string]any) error {
	if err := validateStringMembers(pool, "", "version", "substrate"); err != nil {
		return err
	}
	for _, name := range []string{"talos", "osImage", "proxmox"} {
		if value, present := pool[name]; present && value != nil {
			if _, ok := value.(map[string]any); !ok {
				return fmt.Errorf("%s must be an object", name)
			}
		}
	}
	// Checked here rather than where a path reads the field, so a null is
	// refused on the paths that ignore the field too.
	if value, present := pool["kernelModules"]; present && value == nil {
		return fmt.Errorf("kernelModules: got null, want array")
	}
	if value, present := pool["kernelModules"]; present && value != nil {
		kind := reflect.TypeOf(value).Kind()
		if kind != reflect.Slice && kind != reflect.Array {
			return fmt.Errorf("kernelModules must be an array")
		}
	}
	talos := asMap(pool["talos"])
	for _, name := range []string{"version", "schematicID", "imageFactoryURL", "installerRepository"} {
		if value, present := talos[name]; present && value == nil {
			return fmt.Errorf("talos.%s: got null, want string", name)
		}
	}
	if err := validateStringMembers(talos, "talos.", "version", "schematicID", "imageFactoryURL", "imageFactoryCA", "installerRepository"); err != nil {
		return err
	}
	if mirrors, present := talos["registryMirrors"]; present && mirrors != nil {
		if _, ok := mirrors.(map[string]any); !ok {
			return fmt.Errorf("talos.registryMirrors must be an object")
		}
	}
	image := asMap(pool["osImage"])
	for _, name := range []string{"factory", "builtin"} {
		if value, present := image[name]; present && value == nil {
			return fmt.Errorf("osImage.%s: got null, want object", name)
		}
		if value, present := image[name]; present {
			members, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("osImage.%s must be an object", name)
			}
			names := []string{"version", "schematicID"}
			if name == "factory" {
				names = append(names, "imageFactoryURL")
			}
			for _, member := range names {
				if value, present := members[member]; present && value == nil {
					return fmt.Errorf("osImage.%s.%s: got null, want string", name, member)
				}
			}
			if err := validateStringMembers(members, "osImage."+name+".", names...); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateStringMembers(values map[string]any, prefix string, names ...string) error {
	for _, name := range names {
		if value, present := values[name]; present && value != nil {
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s%s must be a string", prefix, name)
			}
		}
	}
	return nil
}

func fallback(v, baseline any) string {
	if text, ok := v.(string); ok && text != "" {
		return text
	}
	text, _ := baseline.(string)
	return text
}
func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

func nonempty(v any) bool {
	switch value := v.(type) {
	case nil:
		return false
	case string:
		return value != ""
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}
func stringList(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var list []string
	if err = json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("must be a string list: %w", err)
	}
	return list, nil
}

func validateModules(modules []workers.KernelModule) error {
	for _, m := range modules {
		if !moduleName.MatchString(m.Name) {
			return fmt.Errorf("invalid kernelModules name %q", m.Name)
		}
		for _, p := range m.Parameters {
			if !graphic.MatchString(p) || !moduleParam.MatchString(p) {
				return fmt.Errorf("invalid kernelModules parameter %q", p)
			}
		}
	}
	return nil
}

// DefaultsDigest is the sha256 of the worker defaults this package embeds,
// which the kubernetes-nodes chart writes from its byte copy of the file.
func DefaultsDigest() string {
	sum := sha256.Sum256(defaultsJSON)
	return hex.EncodeToString(sum[:])
}

// DefaultKubernetesVersion is the Kubernetes minor a pool that stores none
// resolves to, the kubernetes-nodes chart's default.
func DefaultKubernetesVersion() string {
	var defaults policyDefaults
	if err := json.Unmarshal(defaultsJSON, &defaults); err != nil {
		panic(err)
	}
	return defaults.KubernetesVersion
}
