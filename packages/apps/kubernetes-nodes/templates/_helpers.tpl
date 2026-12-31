{{/*
Expand the name of the chart.
*/}}
{{- define "kubernetes.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "kubernetes.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "kubernetes.labels" -}}
helm.sh/chart: {{ include "kubernetes.chart" . }}
{{ include "kubernetes.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "kubernetes.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kubernetes.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
DNS domain used INSIDE the tenant cluster (kubelet --cluster-domain,
apiserver --service-cluster-ip-range FQDNs, CoreDNS authoritative zone).
Pinned to Kamaji's default `networkProfile.clusterDomain`. Kept identical to
the parent kubernetes chart so the worker machineconfig this chart applies
matches the control plane it joins.

Distinct from .Values._cluster["cluster-domain"], which is the MANAGEMENT
cluster domain (e.g. cozy.local) where the Kamaji control plane lives.
*/}}
{{- define "kubernetes.tenantClusterDomain" -}}
cluster.local
{{- end }}

{{/*
Effective Talos `machine.kernel.modules` list for this worker pool.

Takes a context carrying .group and .groupName, returns a YAML list (empty
output when there is nothing to load, so the caller can gate the whole
`kernel:` block on it).

A Talos system extension ships a kernel module but does not load it — that is
`machine.kernel.modules`' job. The NVIDIA extensions are the case that made
this surface necessary: without the modules the driver never initialises, and
the failure is silent all the way down (the VM has the PCI device, the node
advertises no GPU, nothing logs an error).

Three-state contract on the pool's `kernelModules`:

  unset      the chart decides. A pool holding at least one `nvidia.com/*`
             GPU, or any className entry, gets the NVIDIA set below;
             anything else gets nothing.
  non-empty  taken verbatim, replacing whatever the chart would have picked.
  []         explicit opt-out — emit no `kernel` block even on a GPU pool.

The `[]` state is why the field has no entry in values.yaml at all: a default
of `[]` there would collapse "unset" into "opted out" on every pool and make
the automatic NVIDIA set unreachable. A null counts as unset.

`NVreg_NvLinkDisable=1` on the `nvidia` module mirrors what the platform already
does for tenant clusters through the gpu-operator driver container, which
writes exactly that one line into the `nvidia-kernel-module-params` ConfigMap
(packages/system/gpu-operator, kernelModuleConfig.content). Cozystack passes
individual GPUs into worker VMs WITHOUT the NVSwitches, so the driver would
otherwise wait forever for an NVLink fabric that can never come up, leaving
Fabric State "In Progress" and failing every CUDA call with "system not yet
initialized". On Talos the driver comes from a system extension instead, and the
operator's driver container has to be turned off or the two clash. Once it is
off, nothing mounts that ConfigMap and the machine config is the only place left
to carry the parameter. A no-op on a PCIe card with no NVLink.

Module order is the order Talos' own NVIDIA documentation prescribes and the
order validated against a production GB202 passthrough node: `nvidia` first
(the others depend on it), then `nvidia_uvm` (CUDA unified memory, needed by
any workload using the CUDA runtime), then `nvidia_drm` and `nvidia_modeset`.
Talos loads them in list order, so this is not cosmetic.

This only covers loading a module the OS already carries. Which extension
supplies it is the pool's schematic (kubernetes-nodes.resolveOsImage) and is
not derivable from the pool — on Blackwell (GB202) specifically it has to be
the open-kernel-modules extension, since the proprietary one loads, creates
`/dev/nvidia0`, and then finds no devices.
*/}}
{{- define "kubernetes-nodes.kernelModules" -}}
{{- $group := .group -}}
{{- $groupName := .groupName -}}
{{- $modules := list -}}
{{- if kindIs "slice" $group.kernelModules -}}
{{- /* The emitted list is REBUILT from validated fields rather than passed through
         from the user's dict. Validating `.name` and `.parameters` and then emitting
         the raw item would let any other key ride along: `- {name: dummy, evil: "$(...)"}`
         reached the heredoc verbatim, because `toYaml` copies whatever is there and
         nothing upstream prunes it: a WorkerClass carries the list in free form, its
         Talos policy may not be installed, and a pool without a class keeps the list
         it stored, which the pool schema does not declare. Allowlisting by
         construction closes that whole class instead of enumerating the fields it
         happens to know about.

         Why any of this is needed: the machine config is written through the reconcile
         Job's `cat <<EOF` heredoc with an UNQUOTED delimiter, which the script needs so
         ${RELEASE} and friends expand, and which therefore expands everything else in
         the block too. A module name of `nvidia$(id)` would run `id` inside the
         talos-reconcile pod, whose ServiceAccount can write TalosConfigTemplates and
         read Talos secrets. The values come from a tenant-facing CR, so this render is
         the last gate.

         Only the USER-SUPPLIED list is checked; the automatic NVIDIA set below is valid
         by construction. */}}
{{-   range $group.kernelModules -}}
{{-     $name := .name | default "" | toString -}}
{{-     if not (regexMatch `^[a-z0-9_-]+$` $name) -}}
{{-       fail (printf "%snodeGroup %q: invalid %s name %q — must be a kernel module name matching ^[a-z0-9_-]+$ (e.g. nvidia_uvm)" $.classPrefix $groupName $.field $name) -}}
{{-     end -}}
{{-     $params := list -}}
{{-     range .parameters | default list -}}
{{-       $param := . | toString -}}
{{- /* Two checks, because RE2's `\s` and `[:cntrl:]` are ASCII-only: a deny class
         built from them lets U+2028 and U+2029 through, `toYaml` writes either raw,
         and Helm's YAML parser reads it as a line break that ends the Job's
         `command` block scalar early. `[:graph:]` pins the parameter to printable
         ASCII, which closes every non-ASCII break at once; the second check then
         removes what the heredoc would expand. */ -}}
{{-       if not (and (regexMatch `^[[:graph:]]+$` $param) (regexMatch `^[^$\x60\\'\"]+$` $param)) -}}
{{-         fail (printf "%snodeGroup %q: invalid %s parameter %q on module %q — must be printable ASCII with no whitespace, and must not contain $, a backtick, a backslash or quotes (e.g. NVreg_EnableGpuFirmware=1, or the semicolon-separated NVreg_RegistryDwords=PowerMizerEnable=0x1;PerfLevelSrc=0x2222)" $.classPrefix $groupName $.field $param $name) -}}
{{-       end -}}
{{-       $params = append $params $param -}}
{{-     end -}}
{{-     $module := dict "name" $name -}}
{{-     if $params -}}
{{-       $_ := set $module "parameters" $params -}}
{{-     end -}}
{{-     $modules = append $modules $module -}}
{{-   end -}}
{{- else -}}
{{-   range $group.gpus | default list -}}
{{- /* A class entry loads them whatever its class: the chart reads no
               GPUClass. */ -}}
{{-     if or (hasPrefix "nvidia.com/" (.name | default "")) .className -}}
{{-       $modules = list (dict "name" "nvidia" "parameters" (list "NVreg_NvLinkDisable=1")) (dict "name" "nvidia_uvm") (dict "name" "nvidia_drm") (dict "name" "nvidia_modeset") -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- if $modules -}}
{{ toYaml $modules }}
{{- end -}}
{{- end }}

{{/*
Reconstruct the parent CAPI cluster name from the linkage value.

The pool attaches to the parent Kubernetes CR named .Values.cluster, whose
HelmRelease (and therefore CAPI Cluster / KamajiControlPlane / KubevirtCluster
and every worker object it owns) is `kubernetes-<cluster>`. This chart does
NOT use its own .Release.Name for CAPI wiring — the pool lives in a separate
HelmRelease from the control plane, so every reference to the cluster's objects
is built from kubernetes-<cluster>. Linkage is by name convention (mirrors
vm-instance -> vm-disk), not ownerReference or lookup-gated render.
*/}}
{{- define "kubernetes-nodes.clusterName" -}}
{{- if not .Values.cluster -}}
{{- fail "kubernetes-nodes: .Values.cluster is required — set it to the parent Kubernetes CR name so the pool attaches to cluster kubernetes-<cluster>" -}}
{{- end -}}
{{- /* clusterName is the parent cluster's HelmRelease/object name: the CAPI
       Cluster and KamajiControlPlane are named after it, and every worker
       object this chart renders (KMT/MD/MHC names, MachineDeployment
       spec.clusterName, the version-guard lookup) must reference it. The
       aggregated API names a Kubernetes cluster's release `kubernetes-<cluster>`,
       which is the default and keeps every existing pool byte-identical. A
       wrapper whose cluster release name does NOT follow that convention —
       the ComputePlane module fixes its cluster release to `computeplane-cluster`
       to satisfy the admin-kubeconfig Secret contract — sets clusterReleaseName
       so its pools attach to the right cluster. See kubernetes-nodes.groupName:
       .Values.cluster still drives the release-name prefix and error messages. */}}
{{- .Values.clusterReleaseName | default (printf "kubernetes-%s" .Values.cluster) -}}
{{- end -}}

{{/*
The node-group name for this pool, derived from the release name.

A KubernetesNodes CR is named <cluster>-<pool> and gets the release prefix
`kubernetes-nodes-`, so the release name is `kubernetes-nodes-<cluster>-<pool>`.
The group name is the <pool> suffix. Enforcing the `<cluster>-` segment keeps
every rendered object named `kubernetes-<cluster>-<pool>` — the names worker
objects adopted by migration 56 already carry — and prevents two clusters in
one namespace from colliding on a pool named e.g. `md0`.
*/}}
{{- define "kubernetes-nodes.groupName" -}}
{{- $prefix := printf "kubernetes-nodes-%s-" .Values.cluster -}}
{{- if not (hasPrefix $prefix .Release.Name) -}}
{{- fail (printf "kubernetes-nodes: release name %q must start with %q — name the KubernetesNodes CR <cluster>-<pool> (cluster=%q)" .Release.Name $prefix .Values.cluster) -}}
{{- end -}}
{{- trimPrefix $prefix .Release.Name -}}
{{- end -}}

{{/*
The kubelet eviction thresholds of a pool that sets none, as JSON. The Kubelet
field defaults in values.yaml, which the application API writes into a pool,
carry the same values; TestInstallationDefaultsLegacyKubernetesNodesRender
fails when the two differ.
*/}}
{{- define "kubernetes-nodes.kubeletEvictionDefaults" -}}
{"evictionHardMemory": "7%", "evictionSoftMemory": "10%"}
{{- end -}}

{{/*
SHA-256 of the values a bootstrap or machine template of the pool is rendered
from: .Values, which holds the chart defaults under what the pool sets, less
the fields files/no-template-fields.json lists as rendered elsewhere only. A
field it does not list counts as a template input. Left out as well: the
revision and the class, which the chart compares on their own, the four OS
keys, which a pool on a class does not carry, and the platform configuration
and the values of the library chart, which are not fields of the pool. A
kubelet eviction threshold equal to kubernetes-nodes.kubeletEvictionDefaults
counts as unset: the application API writes both into a pool's values on its
first update, and that changes no template. So does an empty sshKeys, a field
pools recorded their digest without and that no Talos pool can set, and so do
empty labels and taints, which pools recorded their digest without too. Labels
Cluster API syncs to the Nodes are left out: they go on the MachineDeployment
alone, so changing one is no reason for new templates. The VPC is hashed
as network and a top-level routeTable, the keys pools recorded their digest
under before the values named it vpc: hashed as it is written now, every
pool would get new templates, and roll its workers, at the upgrade.
*/}}
{{- define "kubernetes-nodes.inputDigest" -}}
{{- $values := omit .Values "templateRevision" "workerClassName" "talos" "kernelModules" "osImage" "_cluster" "_namespace" "cozy-lib" -}}
{{- range $field := .Files.Get "files/no-template-fields.json" | fromJsonArray -}}
{{- $_ := unset $values $field -}}
{{- end -}}
{{- $_ := set $values "proxmox" (omit (.Values.proxmox | default dict) "templateTags") -}}
{{- $vpc := .Values.vpc | default dict -}}
{{- $_ := unset $values "vpc" -}}
{{- $_ := set $values "network" (omit $vpc "routeTable") -}}
{{- $_ := set $values "routeTable" (get $vpc "routeTable" | default "") -}}
{{- $kubelet := deepCopy (.Values.kubelet | default dict) -}}
{{- range $field, $default := include "kubernetes-nodes.kubeletEvictionDefaults" . | fromJson -}}
{{- if eq (toString (get $kubelet $field)) $default -}}{{- $_ := unset $kubelet $field -}}{{- end -}}
{{- end -}}
{{- $_ := set $values "kubelet" $kubelet -}}
{{- if empty (get $values "sshKeys") -}}{{- $_ := unset $values "sshKeys" -}}{{- end -}}
{{- $labels := dict -}}
{{- range $key, $value := .Values.labels | default dict -}}
{{- if not (include "kubernetes-nodes.syncedLabel" $key) -}}{{- $_ := set $labels $key $value -}}{{- end -}}
{{- end -}}
{{- $_ := set $values "labels" $labels -}}
{{- range $field := list "labels" "taints" -}}
{{- if empty (get $values $field) -}}{{- $_ := unset $values $field -}}{{- end -}}
{{- end -}}
{{- toJson $values | sha256sum -}}
{{- end -}}

{{/*
For a pool whose MachineDeployment an earlier chart rendered: "true" when the
workers of its live templates are not what the values of .root ask for. That is
another CPU, memory, instance type or GPUs than in the machine template .ref,
other kubelet reservations or eviction thresholds than in the bootstrap template
.bootstrapRef, or taints and kubelet-registered labels, which no such chart
knew. A template that is gone or is of another kind or shape counts as the same,
since new templates roll the pool. Values are compared, not their spelling.
*/}}
{{- define "kubernetes-nodes.capacityDiffers" -}}
{{- $values := .root.Values -}}
{{- $isProxmox := eq ($values.substrate | default "kubevirt" | toString) "proxmox" -}}
{{- $kind := ternary "ProxmoxMachineTemplate" "KubevirtMachineTemplate" $isProxmox -}}
{{- $live := dig "spec" "template" "spec" dict (lookup "infrastructure.cluster.x-k8s.io/v1alpha1" $kind .root.Release.Namespace (get .ref "name") | default dict) -}}
{{- $resources := $values.resources | default dict -}}
{{- $want := dict -}}
{{- $have := dict -}}
{{- if and $isProxmox (hasKey $live "numCores") (hasKey $live "memoryMiB") $resources.cpu $resources.memory -}}
{{- $want = dict "cpu" (ceil (divf (include "kubernetes.cpuToMillicores" $resources.cpu | float64) 1000.0)) "memory" (ceil (divf (include "cozy-lib.resources.toFloat" $resources.memory | float64) 1048576.0)) -}}
{{- $have = dict "cpu" (float64 $live.numCores) "memory" (float64 $live.memoryMiB) -}}
{{- else if not $isProxmox -}}
{{- $vm := dig "virtualMachineTemplate" "spec" dict $live -}}
{{- $domain := dig "template" "spec" "domain" dict $vm -}}
{{- if $domain -}}
{{- $gpus := include "cozy-lib.gpu.entries" (list $values.gpus $values._cluster) | fromJson -}}
{{- $want = dict "cpu" 0.0 "memory" 0.0 "instanceType" "" "gpus" $gpus.names "classes" $gpus.classes -}}
{{- with $resources.cpu -}}{{- $_ := set $want "cpu" (float64 (printf "v: %v" . | fromYaml).v) -}}{{- end -}}
{{- /* The template emits the value unquoted, so digits alone are read as YAML. */ -}}
{{- with $resources.memory -}}{{- $_ := set $want "memory" (include "cozy-lib.resources.toFloat" (toString (printf "v: %v" . | fromYaml).v) | float64) -}}{{- end -}}
{{- if not (and $resources.cpu $resources.memory) -}}{{- $_ := set $want "instanceType" ($values.instanceType | default "" | toString) -}}{{- end -}}
{{- $names := list -}}
{{- range dig "devices" "gpus" list $domain -}}{{- $names = append $names (toString .deviceName) -}}{{- end -}}
{{- $have = dict "cpu" (float64 (dig "cpu" "cores" 0 $domain)) "memory" 0.0 "instanceType" (dig "instancetype" "name" "" $vm) "gpus" $names -}}
{{- with dig "memory" "guest" "" $domain -}}{{- $_ := set $have "memory" (include "cozy-lib.resources.toFloat" . | float64) -}}{{- end -}}
{{- $_ := set $have "classes" (dig "template" "metadata" "annotations" "cozystack.io/gpus" "[]" $vm | fromJsonArray) -}}
{{- end -}}
{{- end -}}
{{- $added := not (empty $values.taints) -}}
{{- range $key, $_ := $values.labels | default dict -}}
{{- if not (include "kubernetes-nodes.syncedLabel" $key) -}}{{- $added = true -}}{{- end -}}
{{- end -}}
{{- if or $added (ne (toJson $want) (toJson $have)) (include "kubernetes-nodes.reservationsDiffer" .) -}}true{{- end -}}
{{- end -}}

{{/*
The kubelet part of kubernetes-nodes.capacityDiffers: "true" when a reservation
or a memory eviction threshold differs from the one in the live
TalosConfigTemplate .bootstrapRef. One the pool does not set and the chart
derives from the instance type is left out: the instance type is a cluster
object that can be resized, which is no change of the pool.
*/}}
{{- define "kubernetes-nodes.reservationsDiffer" -}}
{{- $live := lookup "bootstrap.cluster.x-k8s.io/v1alpha3" "TalosConfigTemplate" .root.Release.Namespace (get .bootstrapRef "name") | default dict -}}
{{- $config := dig "machine" "kubelet" "extraConfig" dict (dig "spec" "template" "spec" "data" "" $live | fromYaml) -}}
{{- $want := include "kubernetes-nodes.kubeletReservations" (dict "root" .root "group" .root.Values) | fromYaml -}}
{{- $set := .root.Values.kubelet | default dict -}}
{{- $resources := .root.Values.resources | default dict -}}
{{- range $entry := list
      (list "systemReservedCpu" "systemReserved" "cpu")
      (list "kubeReservedCpu" "kubeReserved" "cpu")
      (list "systemReservedMemory" "systemReserved" "memory")
      (list "kubeReservedMemory" "kubeReserved" "memory")
      (list "evictionHardMemory" "evictionHard" "memory.available")
      (list "evictionSoftMemory" "evictionSoft" "memory.available") -}}
{{- $field := index $entry 0 -}}
{{- $asked := get $want $field | toString -}}
{{- $has := dig (index $entry 1) (index $entry 2) "" $config | toString -}}
{{- $derived := and (not (get $set $field)) (hasSuffix "Reserved" (index $entry 1)) (not (get $resources (index $entry 2))) -}}
{{- if and $has (not $derived) -}}
{{- $same := eq $asked $has -}}
{{- if not (or $same (hasSuffix "%" $asked) (hasSuffix "%" $has)) -}}
{{- $same = eq (include "cozy-lib.resources.toFloat" $asked | float64) (include "cozy-lib.resources.toFloat" $has | float64) -}}
{{- end -}}
{{- if not $same -}}true{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Whether the pool keeps the bootstrap and machine templates its live
MachineDeployment references, as JSON with the revision and input digest to
record. It gets new ones when it has no MachineDeployment, when its writer
asks with another templateRevision, when a template input changes, its own
value or the chart default of one it does not set, and when it moves from
one class to another. A MachineDeployment an earlier chart rendered records
nothing; the pool keeps its templates and records what it has now, unless it
runs another Kubernetes minor than its values ask for or
kubernetes-nodes.capacityDiffers: the digest recorded would then hide that change
from every later render. Kept, the state carries the live references and
Kubernetes release.
*/}}
{{- define "kubernetes-nodes.templateState" -}}
{{- $md := lookup "cluster.x-k8s.io/v1beta1" "MachineDeployment" .Release.Namespace (printf "%s-%s" (include "kubernetes-nodes.clusterName" .) (include "kubernetes-nodes.groupName" .)) | default dict -}}
{{- $annotations := dig "metadata" "annotations" dict $md -}}
{{- $revision := get .Values "templateRevision" | default "" | toString -}}
{{- $class := get .Values "workerClassName" | default "" | toString -}}
{{- $state := dict "keep" false "revision" $revision "digest" (include "kubernetes-nodes.inputDigest" .) -}}
{{- $refs := dig "spec" "template" "spec" dict $md -}}
{{- $bootstrap := dig "bootstrap" "configRef" "name" "" $refs -}}
{{- $infrastructure := dig "infrastructureRef" "name" "" $refs -}}
{{- if and $bootstrap $infrastructure -}}
{{- $recordedRevision := get $annotations "workerclasses.cozystack.io/template-revision" | toString -}}
{{- $recordedDigest := get $annotations "workerclasses.cozystack.io/input-digest" | toString -}}
{{- $recordedClass := get $annotations "workerclasses.cozystack.io/class" | toString -}}
{{- $recordsNothing := not (or (hasKey $annotations "workerclasses.cozystack.io/template-revision") (hasKey $annotations "workerclasses.cozystack.io/input-digest")) -}}
{{- $asks := or (ne $recordedRevision $revision) (ne $recordedDigest $state.digest) (and $recordedClass $class (ne $recordedClass $class)) -}}
{{- $keep := not $asks -}}
{{- if $recordsNothing -}}
{{- $minor := regexFind "^v[0-9]+\\.[0-9]+" (dig "version" "" $refs | toString) -}}
{{- $otherMinor := and $minor (ne $minor (toString .Values.version)) -}}
{{- $keep = not (or $otherMinor (include "kubernetes-nodes.capacityDiffers" (dict "root" . "ref" (dig "infrastructureRef" dict $refs) "bootstrapRef" (dig "bootstrap" "configRef" dict $refs)))) -}}
{{- end -}}
{{- if $keep -}}
{{- $_ := set $state "keep" true -}}
{{- $_ := set $state "bootstrapTemplate" $bootstrap -}}
{{- $_ := set $state "infrastructureTemplate" $infrastructure -}}
{{- $_ := set $state "version" (dig "version" "" $refs) -}}
{{- if not $recordsNothing -}}
{{- $_ := set $state "revision" $recordedRevision -}}
{{- $_ := set $state "digest" $recordedDigest -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $state -}}
{{- end -}}

{{/*
The WorkerClass spec that renders a pool without a class as it renders now,
as JSON: its Talos settings over the chart defaults, a module list only if
the pool sets one, and its image source or template tags. Values are recorded
the way the chart reads them, the builtin golden resolved against the Talos
settings and only the keys of a module or image source the chart uses, so the
provider policies see no key the chart ignores. A setting they refuse, such
as a mirror with a key they do not know, is recorded as stored. Optional keys
are left out when empty, the form the worker classes package renders its
talos class in.
Empty for a pool with a class. Call after kubernetes-nodes.workerContext.
*/}}
{{- define "kubernetes-nodes.classSpec" -}}
{{- if eq (get .Values "workerClassName" | default "" | toString) "" -}}
{{- $talos := .Values.talos -}}
{{- $config := dict "version" $talos.version "schematicID" $talos.schematicID "imageFactoryURL" $talos.imageFactoryURL "installerRepository" $talos.installerRepository -}}
{{- range $key := list "imageFactoryCA" "registryMirrors" "sysctls" -}}
{{- if not (empty (index $talos $key)) -}}{{- $_ := set $config $key (index $talos $key) -}}{{- end -}}
{{- end -}}
{{- if kindIs "slice" .Values.kernelModules -}}
{{- $modules := list -}}
{{- range .Values.kernelModules -}}{{- $modules = append $modules (pick (. | default dict) "name" "parameters") -}}{{- end -}}
{{- $_ := set $config "kernelModules" $modules -}}
{{- end -}}
{{- $substrate := .Values.substrate | default "kubevirt" | toString -}}
{{- $spec := dict "bootstrapProvider" "talos" "bootstrapConfig" $config "infrastructureProvider" $substrate -}}
{{- if and (eq $substrate "kubevirt") (not (empty .Values.osImage)) -}}
{{- $image := dict -}}
{{- if hasKey .Values.osImage "builtin" -}}
{{- $builtin := .Values.osImage.builtin | default dict -}}
{{- $_ := set $image "builtin" (dict "schematicID" ($builtin.schematicID | default $talos.schematicID) "version" ($builtin.version | default $talos.version)) -}}
{{- end -}}
{{- if hasKey .Values.osImage "factory" -}}
{{- $_ := set $image "factory" (pick (.Values.osImage.factory | default dict) "version" "schematicID" "imageFactoryURL") -}}
{{- end -}}
{{- with $image }}{{- $_ := set $spec "infrastructureConfig" (dict "osImage" .) -}}{{- end -}}
{{- else if and (eq $substrate "proxmox") (not (empty .Values.proxmox.templateTags)) -}}
{{- $_ := set $spec "infrastructureConfig" (dict "templateTags" .Values.proxmox.templateTags) -}}
{{- end -}}
{{- $spec = deepCopy $spec -}}
{{- include "kubernetes-nodes.dropNulls" $spec -}}
{{- toJson $spec -}}
{{- end -}}
{{- end -}}

{{/*
Removes, in place, every key of a map whose value is null, in that map and in
the maps and lists below it: null means unset, and a recorded class spec
carrying one is refused by the provider policies.
*/}}
{{- define "kubernetes-nodes.dropNulls" -}}
{{- if kindIs "map" . -}}
{{- $map := . -}}
{{- range $key, $value := $map -}}
{{- if kindIs "invalid" $value -}}{{- $_ := unset $map $key -}}{{- else -}}{{- include "kubernetes-nodes.dropNulls" $value -}}{{- end -}}
{{- end -}}
{{- else if kindIs "slice" . -}}
{{- range . -}}{{- include "kubernetes-nodes.dropNulls" . -}}{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The start of a render error about a value a WorkerClass supplies, naming the
class; empty for a pool without a class.
*/}}
{{- define "kubernetes-nodes.classPrefix" -}}
{{- with get .Values "workerClassName" | default "" | toString }}{{ printf "WorkerClass %q: " . }}{{ end -}}
{{- end -}}

{{/*
Fails the render unless .value has the shape .shape, a node of
files/workerclass-shapes.json, naming the WorkerClass .class and the field at
.path. A null field of an object passes, since which keys a class has to set
is checked where they are read; a null element of a list, or value of a map
with .element set, fails like any other value of the wrong type.
*/}}
{{- define "kubernetes-nodes.checkClassShape" -}}
{{- if or .element (not (kindIs "invalid" .value)) -}}
{{- $kinds := dict "string" "string" "bool" "bool" "object" "map" "list" "slice" -}}
{{- $names := dict "string" "a string" "bool" "a boolean" "object" "an object" "list" "a list" -}}
{{- if not (kindIs (index $kinds .shape.type) .value) -}}
{{- fail (printf "WorkerClass %q: %s is not %s" .class .path (index $names .shape.type)) -}}
{{- end -}}
{{- if eq .shape.type "object" -}}
{{- range $key, $item := .value -}}
{{- $field := ternary $key (printf "%s.%s" $.path $key) (eq $.path "") -}}
{{- if hasKey ($.shape.fields | default dict) $key -}}
{{- include "kubernetes-nodes.checkClassShape" (dict "value" $item "shape" (index $.shape.fields $key) "path" $field "class" $.class) -}}
{{- else if $.shape.values -}}
{{- include "kubernetes-nodes.checkClassShape" (dict "value" $item "shape" $.shape.values "path" (printf "%s[%q]" $.path $key) "class" $.class "element" true) -}}
{{- else if $.shape.closed -}}
{{- fail (printf "WorkerClass %q: %s is not a field of %s" $.class $field $.path) -}}
{{- end -}}
{{- end -}}
{{- else if eq .shape.type "list" -}}
{{- range $i, $item := .value -}}
{{- include "kubernetes-nodes.checkClassShape" (dict "value" $item "shape" $.shape.items "path" (printf "%s[%d]" $.path $i) "class" $.class "element" true) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Sets .Values.talos, .Values.kernelModules, .Values.osImage and
.Values.proxmox.templateTags to what the pool renders, so the templates read
one configuration whatever its source. A class value of the wrong type, which
only a class stored without its provider policy can carry, fails the render
with the class named.

A pool with a WorkerClass takes all four from the class and stores none of
them. A key the class leaves out means empty, never a chart default: a default
read here would change the pool's settings on a chart upgrade. Absent
kernelModules is the exception, it selects the automatic NVIDIA modules. A
pool without a class renders what it stores, over files/worker-defaults.json
where it stores no Talos setting. A stored null counts as unset.

Sets .workerBootstrap to the bootstrap provider the pool renders, talos or
kairos; a pool without a class is Talos. A Kairos class leaves the four empty
and sets .kairosDisk instead (kubernetes-nodes.kairosWorker). Fails, class or
no class, when the pool's MachineDeployment bootstraps its workers from
another kind than the one the pool renders.
*/}}
{{- define "kubernetes-nodes.workerContext" -}}
{{- if not (hasKey . "workerContextResolved") -}}
{{- $_ := set . "workerBootstrap" "talos" -}}
{{- $raw := .Values -}}
{{- $name := get .Values "workerClassName" | default "" | toString -}}
{{- $proxmox := deepCopy (.Values.proxmox | default dict) -}}
{{- if eq $name "" -}}
{{- $talos := deepCopy (.Files.Get "files/worker-defaults.json" | fromJson).talos -}}
{{- range $key, $value := ($raw.talos | default dict) -}}
{{- if not (kindIs "invalid" $value) -}}{{- $_ := set $talos $key $value -}}{{- end -}}
{{- end -}}
{{- $_ := set .Values "talos" $talos -}}
{{- $_ := set .Values "osImage" ($raw.osImage | default dict) -}}
{{- else -}}
{{- $own := list -}}
{{- range $field := list "talos" "kernelModules" "osImage" -}}
{{- if and (hasKey $raw $field) (not (kindIs "invalid" (index $raw $field))) -}}{{- $own = append $own $field -}}{{- end -}}
{{- end -}}
{{- if and (hasKey $proxmox "templateTags") (not (kindIs "invalid" $proxmox.templateTags)) -}}{{- $own = append $own "proxmox.templateTags" -}}{{- end -}}
{{- if $own -}}
{{- fail (printf "pool: %s is set by the WorkerClass %q and cannot be set on a pool" (join ", " $own) $name) -}}
{{- end -}}
{{- if not (.Capabilities.APIVersions.Has "cozystack.io/v1alpha1/WorkerClass") -}}
{{- fail (printf "workerClassName %q: the WorkerClass API is not served; the kubernetes-worker-classes package installs it" $name) -}}
{{- end -}}
{{- $class := lookup "cozystack.io/v1alpha1" "WorkerClass" "" $name -}}
{{- if not $class -}}
{{- fail (printf "workerClassName %q: no WorkerClass of that name exists. The pool keeps its workers until one does" $name) -}}
{{- end -}}
{{- $spec := $class.spec | default dict -}}
{{- $shapes := .Files.Get "files/workerclass-shapes.json" | fromJson -}}
{{- include "kubernetes-nodes.checkClassShape" (dict "value" $spec "shape" $shapes.spec "path" "" "class" $name) -}}
{{- $provider := $spec.bootstrapProvider | default "" | toString -}}
{{- if not (has $provider (list "talos" "kairos")) -}}
{{- fail (printf "WorkerClass %q has bootstrapProvider %q; this chart renders talos and kairos" $name $provider) -}}
{{- end -}}
{{- $_ := set . "workerBootstrap" $provider -}}
{{- $substrate := .Values.substrate | default "kubevirt" | toString -}}
{{- $infrastructure := $spec.infrastructureProvider | default "" | toString -}}
{{- if ne $infrastructure $substrate -}}
{{- fail (printf "WorkerClass %q serves infrastructureProvider %q, and the pool's substrate is %q: name a class that serves %s" $name $infrastructure $substrate $substrate) -}}
{{- end -}}
{{- $config := $spec.bootstrapConfig | default dict -}}
{{- include "kubernetes-nodes.checkClassShape" (dict "value" $config "shape" (index $shapes.bootstrapConfig $provider) "path" "bootstrapConfig" "class" $name) -}}
{{- if eq $provider "kairos" -}}
{{- include "kubernetes-nodes.kairosWorker" (dict "root" . "class" $name "imageRepository" $config.imageRepository "infrastructureConfig" ($spec.infrastructureConfig | default dict) "gpu" ($spec.gpu | default dict)) -}}
{{- $_ := set .Values "talos" dict -}}
{{- $_ := set .Values "osImage" dict -}}
{{- else -}}
{{- range $key := list "version" "schematicID" "imageFactoryURL" "installerRepository" -}}
{{- if not (kindIs "string" (index $config $key)) -}}
{{- fail (printf "WorkerClass %q: the talos bootstrapConfig needs %s as a string" $name $key) -}}
{{- end -}}
{{- end -}}
{{- $_ := set .Values "talos" (dict
      "version" $config.version
      "schematicID" $config.schematicID
      "imageFactoryURL" $config.imageFactoryURL
      "installerRepository" $config.installerRepository
      "imageFactoryCA" ($config.imageFactoryCA | default "")
      "registryMirrors" ($config.registryMirrors | default dict)
      "sysctls" ($config.sysctls | default dict)) -}}
{{- if hasKey $config "kernelModules" -}}{{- $_ := set .Values "kernelModules" $config.kernelModules -}}{{- end -}}
{{- $infrastructureConfig := $spec.infrastructureConfig | default dict -}}
{{- with index $shapes.infrastructureConfig $substrate -}}
{{- include "kubernetes-nodes.checkClassShape" (dict "value" $infrastructureConfig "shape" . "path" "infrastructureConfig" "class" $name) -}}
{{- end -}}
{{- $_ := set .Values "osImage" dict -}}
{{- if eq $substrate "kubevirt" -}}
{{- $_ := set .Values "osImage" ($infrastructureConfig.osImage | default dict) -}}
{{- end -}}
{{- if eq $substrate "proxmox" -}}
{{- if not $infrastructureConfig.templateTags -}}
{{- fail (printf "WorkerClass %q serves proxmox and names no templateTags" $name) -}}
{{- end -}}
{{- $_ := set $proxmox "templateTags" $infrastructureConfig.templateTags -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $md := lookup "cluster.x-k8s.io/v1beta1" "MachineDeployment" .Release.Namespace (printf "%s-%s" (include "kubernetes-nodes.clusterName" .) (include "kubernetes-nodes.groupName" .)) | default dict -}}
{{- $bootstrapKind := dig "spec" "template" "spec" "bootstrap" "configRef" "kind" "" $md -}}
{{- if and $bootstrapKind (ne $bootstrapKind (ternary "KairosConfigTemplate" "TalosConfigTemplate" (eq .workerBootstrap "kairos"))) -}}
{{- if eq $name "" -}}
{{- fail (printf "a pool without a WorkerClass bootstraps with talos and the pool's workers with %s: a pool cannot change its bootstrap provider, name the WorkerClass its workers run on or replace it with a new pool" $bootstrapKind) -}}
{{- end -}}
{{- fail (printf "WorkerClass %q bootstraps with %s and the pool's workers with %s: a pool cannot change its bootstrap provider, replace it with a new pool" $name .workerBootstrap $bootstrapKind) -}}
{{- end -}}
{{- $keys := get .Values "sshKeys" | default list -}}
{{- if not (kindIs "slice" $keys) -}}
{{- fail "sshKeys must be a list of keys" -}}
{{- end -}}
{{- range $i, $key := $keys -}}
{{- if or (not (kindIs "string" $key)) (eq $key "") (regexMatch "[\\r\\n\\x{85}\\x{2028}\\x{2029}]" $key) -}}
{{- fail (printf "sshKeys[%d] must be one non-empty line, as in authorized_keys" $i) -}}
{{- end -}}
{{- end -}}
{{- if and $keys (eq .workerBootstrap "talos") -}}
{{- fail (printf "%s: sshKeys is unsupported because Talos has no SSH server" (ternary "pool without a WorkerClass" (printf "WorkerClass %q" $name) (eq $name ""))) -}}
{{- end -}}
{{- if gt (len $keys) 1 -}}
{{- fail (printf "sshKeys has %d keys, and a pool on the Kairos WorkerClass %q takes one: the Kairos bootstrap provider authorizes a single key" (len $keys) $name) -}}
{{- end -}}
{{- $_ := set .Values "proxmox" $proxmox -}}
{{- $_ := set . "workerContextResolved" true -}}
{{- end -}}
{{- end -}}

{{/*
The Kairos rules of a pool on a class with the kairos bootstrap provider,
checked at render, the one place that sees the pool and its class together,
and the disk it boots: the class's imageRepository with the tag the
chart carries for the pool's Kubernetes minor, in images/kairos-worker-<minor>.tag,
whose repository and digest the chart does not read. A worker pulls the disk
by that tag, which a build never pushes again (docs/agents/image-refs.md). Sets
.kairosDisk on the root context to the image, the Kubernetes release on it and
how CDI pulls it.

A class that lists GPU modes in gpu.modes has a hoster disk with the NVIDIA
driver of those modes, which the node's container runtime pulls with the
hoster's registry credentials, so no Secret with them reaches the tenant
namespace. The application API checks the GPUClass modes of the pool's class
entries against the list, when and how validateGPUClasses in
pkg/registry/apps/application says; the chart reads no GPUClass. A class
that lists vgpu carries the vGPU guest driver, which only a namespace
entitled to vGPU may receive, pool GPUs or not. The entitlement is the
namespace label the VMI webhook checks, not the vgpu key of _namespace,
which a HelmRelease writer could set.
Arguments: root, class, imageRepository, infrastructureConfig and gpu.
*/}}
{{- define "kubernetes-nodes.kairosWorker" -}}
{{- $root := .root -}}
{{- $repository := .imageRepository -}}
{{- if not (kindIs "string" $repository) -}}
{{- fail (printf "WorkerClass %q: the kairos bootstrapConfig needs imageRepository as a string" .class) -}}
{{- end -}}
{{- if not (and (le (len $repository) 255) (regexMatch "^([A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?(\\.[A-Za-z0-9]([-A-Za-z0-9]*[A-Za-z0-9])?)*|\\[[0-9A-Fa-f:.]+\\])(:[0-9]+)?(/[a-z0-9]+((\\.|_|__|-+)[a-z0-9]+)*)+$" $repository)) -}}
{{- fail (printf "WorkerClass %q: imageRepository %q is not an image repository without a tag or digest, such as registry.example.org/kairos" .class $repository) -}}
{{- end -}}
{{- if .infrastructureConfig -}}
{{- fail (printf "WorkerClass %q bootstraps with kairos: the disk comes from bootstrapConfig.imageRepository, and infrastructureConfig takes nothing" .class) -}}
{{- end -}}
{{- if ne ($root.Values.substrate | default "kubevirt" | toString) "kubevirt" -}}
{{- fail (printf "WorkerClass %q bootstraps with kairos, and Kairos workers run on the kubevirt substrate only" .class) -}}
{{- end -}}
{{- $modes := .gpu.modes | default list -}}
{{- if and $root.Values.gpus (not $modes) -}}
{{- fail (printf "WorkerClass %q bootstraps with kairos and lists no GPU mode in gpu.modes, so its disk carries no NVIDIA driver: name a class whose disk serves the pool's GPUs" .class) -}}
{{- end -}}
{{- range $i, $gpu := $root.Values.gpus | default list -}}
{{- if and (kindIs "map" $gpu) (ne (dig "name" "" $gpu | toString) "") -}}
{{- fail (printf "WorkerClass %q bootstraps with kairos: gpus[%d] names a resource, and a Kairos pool takes GPUs through className entries only" $.class $i) -}}
{{- end -}}
{{- end -}}
{{- if has "vgpu" $modes -}}
{{- $namespace := lookup "v1" "Namespace" "" $root.Release.Namespace | default dict -}}
{{- if ne (dig "metadata" "labels" "namespace.cozystack.io/vgpu" "" $namespace | toString) "true" -}}
{{- fail (printf "WorkerClass %q lists vgpu in gpu.modes, so its disk carries the vGPU guest driver: namespace %q is not entitled to vGPU (label namespace.cozystack.io/vgpu=true)" .class $root.Release.Namespace) -}}
{{- end -}}
{{- end -}}
{{- $version := $root.Values.version | toString -}}
{{- $minimum := ($root.Files.Get "files/kairos-defaults.json" | fromJson).kairosMinimumKubernetesMinor -}}
{{- if not (and (regexMatch "^v[0-9]+\\.[0-9]+$" $version) (semverCompare (printf ">=%s.0-0" $minimum) (printf "%s.0" $version))) -}}
{{- fail (printf "pool version %s: Kairos workers need Kubernetes %s or later" $version $minimum) -}}
{{- end -}}
{{- $ref := regexReplaceAll "@.*$" ($root.Files.Get (printf "images/kairos-worker-%s.tag" $version) | trim) "" -}}
{{- if not $ref -}}
{{- fail (printf "pool version %s: no Kairos worker disk is built for this Kubernetes minor" $version) -}}
{{- end -}}
{{- $tag := regexFind ":[^/:]+$" $ref | trimPrefix ":" -}}
{{- $release := regexFind "^v[0-9]+\\.[0-9]+\\.[0-9]+" $tag -}}
{{- if not (hasPrefix (printf "%s." $version) $release) -}}
{{- fail (printf "images/kairos-worker-%s.tag names %q, which is not a disk of Kubernetes %s" $version $ref $version) -}}
{{- end -}}
{{- $_ := set $root "kairosDisk" (dict "image" (printf "%s:%s" $repository $tag) "release" $release "pullMethod" (ternary "node" "" (not (empty $modes)))) -}}
{{- end -}}

{{/*
Fail early with a clear message if this pool's MachineDeployment already exists
under a different Helm release: a worker pool migration 56 left with the parent
cluster's release, or another pool whose <cluster>-<pool> split reconstructs
the same object name (cluster `a` with pool `b-c`, cluster `a-b` with pool `c`).
Without this guard the collision surfaces as a cryptic Helm "invalid ownership
metadata" error at install time. Inert under `helm template`/unittest (lookup
returns nil with no cluster) and a no-op for a pool migration 56 adopted, which
re-annotates the MachineDeployment onto this release before it reconciles.
*/}}
{{- define "kubernetes-nodes.assertNoForeignPool" -}}
{{- $clusterName := include "kubernetes-nodes.clusterName" . -}}
{{- $groupName := include "kubernetes-nodes.groupName" . -}}
{{- $mdName := printf "%s-%s" $clusterName $groupName -}}
{{- $existing := lookup "cluster.x-k8s.io/v1beta1" "MachineDeployment" .Release.Namespace $mdName -}}
{{- if $existing -}}
{{- $owner := dig "annotations" "meta.helm.sh/release-name" "" $existing.metadata -}}
{{- if and $owner (ne $owner .Release.Name) -}}
{{- fail (printf "kubernetes-nodes: MachineDeployment %q in namespace %q is already managed by release %q, not this pool release %q — two pools cannot share the object name kubernetes-<cluster>-<pool>: give this pool a name whose object name is free, or remove the existing pool from release %q first." $mdName .Release.Namespace $owner .Release.Name $owner) -}}
{{- end -}}
{{- /* clusterName-drift guard. The release name kubernetes-nodes-<cluster>-<pool>
       does not encode where <cluster> ends and <pool> begins: for one release
       name several (.Values.cluster, pool) splits reconstruct the SAME object
       name kubernetes-<cluster>-<pool>, so an operator who edits spec.cluster to
       another such value (its immutability is enforced only by the dashboard,
       not the aggregated apiserver, see https://cozystack.io/docs/v1/operations/storage-class-immutability/) does not
       prune or delete a single worker VM, but silently flips spec.clusterName
       and the pool WorkloadMonitor selector. CAPI rejects the immutable
       MachineDeployment.spec.clusterName Update loudly; the WorkloadMonitor
       drift is the silent half. Refuse the render when our reconstructed
       clusterName disagrees with the live object's, and name the value to
       restore. Inert offline (lookup nil). */}}
{{- $liveCluster := dig "spec" "clusterName" "" $existing -}}
{{- if and $liveCluster (ne $liveCluster $clusterName) -}}
{{- fail (printf "kubernetes-nodes: MachineDeployment %q in namespace %q has spec.clusterName %q but this pool release renders clusterName %q: .Values.cluster was changed after the pool was created, and it is immutable. Object names still collide so no worker VM is pruned, but the pool's WorkloadMonitor selector would silently drift off its machines. Restore spec.cluster to %q on this pool's HelmRelease." $mdName .Release.Namespace $liveCluster $clusterName (trimPrefix "kubernetes-" $liveCluster)) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
kubernetes-nodes.assertParentVersion fails the render only when the pool's
Kubernetes minor version is AHEAD of the parent cluster's. Workers must not run a
kubelet ahead of the apiserver (unsupported skew), but a worker minor lagging the
control plane is supported (up to n-3 upstream) and is the normal state during a
rolling upgrade — the parent Kubernetes CR is bumped first, then each pool. A
symmetric equality check would flip every pool of a cluster to render-failure the
moment the parent is bumped, blocking all pool operations until each pool is
hand-edited, so the check is directional. Looks up the parent
KamajiControlPlane (named like the reconstructed clusterName) and compares its
spec.version minor against .Values.version. Skipped when the lookup is empty
(helm template / unittest, or the parent not yet present) so it validates only
against a real cluster and never blocks offline rendering.
*/}}
{{- define "kubernetes-nodes.assertParentVersion" -}}
{{- $clusterName := include "kubernetes-nodes.clusterName" . -}}
{{- $kcp := lookup "controlplane.cluster.x-k8s.io/v1alpha1" "KamajiControlPlane" .Release.Namespace $clusterName -}}
{{- if $kcp -}}
{{- $parentVer := dig "spec" "version" "" $kcp -}}
{{- if $parentVer -}}
{{- $parentMinor := regexFind "v?[0-9]+\\.[0-9]+" $parentVer -}}
{{- $poolMinor := regexFind "v?[0-9]+\\.[0-9]+" (.Values.version | toString) -}}
{{- if and $parentMinor $poolMinor -}}
{{- $parentNorm := printf "%s.0" (trimPrefix "v" $parentMinor) -}}
{{- $poolNorm := printf "%s.0" (trimPrefix "v" $poolMinor) -}}
{{- if semverCompare (printf "> %s" $parentNorm) $poolNorm -}}
{{- fail (printf "kubernetes-nodes: pool version %q is ahead of parent cluster %q version %q — a worker kubelet may not run ahead of the apiserver. A worker minor may lag the control plane (rolling upgrade) but not lead it; set .version to at most the parent Kubernetes CR's minor." (.Values.version | toString) $clusterName $parentVer) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
kubernetes-nodes.assertTalosSupportsKubernetes fails the render when a Talos
release is paired with a Kubernetes minor outside that Talos minor's support
window. Each Talos minor supports a bounded window of Kubernetes minors; running
a kubelet outside it produces a silently broken Talos+kubelet combination that no
HelmRelease condition can detect, so the render is where it has to be caught.
Source: https://docs.siderolabs.com/talos/v1.13/getting-started/support-matrix
and https://docs.siderolabs.com/talos/v1.15/getting-started/support-matrix

A named template rather than an inline block because the pool resolves TWO Talos
versions and both reach a worker. `talos.version` is the pool default, and
`osImage.builtin.version` / `osImage.factory.version` override it for the boot disk
AND for the in-guest installer the reconcile Job writes; on a pool with a class
they come from bootstrapConfig.version and infrastructureConfig.osImage.*.version. Checking only the first
leaves an asymmetry a reader would not expect: a known-bad pairing set through
`talos.version` is rejected, while the same pairing reached through an
`osImage.*.version` override renders clean. Both call sites read the matrix from
files/worker-defaults.json.

A Talos minor the matrix does not list passes. That is deliberate and unchanged:
the matrix is a hand-maintained table, and failing closed on it would block every
operator who moves to a newer Talos before this file is updated. What the guard
promises is that a pairing it KNOWS to be bad is refused, not that every pairing
is known.

Arguments: root (the chart context), talosVersion, kubernetesVersion, remedy
(what the operator should change, appended to the message).
*/}}
{{- define "kubernetes-nodes.assertTalosSupportsKubernetes" -}}
{{- $talosK8sSupportMatrix := (.root.Files.Get "files/worker-defaults.json" | fromJson).talosKubernetesSupport | default dict -}}
{{- $talosMinor := regexFind "^v[0-9]+\\.[0-9]+" (.talosVersion | toString) -}}
{{- with index $talosK8sSupportMatrix $talosMinor -}}
{{-   if not (has ($.kubernetesVersion | toString) .) -}}
{{-     fail (printf "Kubernetes %s is not supported by Talos %s. Supported versions: %v. %s" ($.kubernetesVersion | toString) ($.talosVersion | toString) . $.remedy) -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{- /*
kubernetes-nodes.resolveOsImage resolves this pool's `osImage` selection down to
the three strings that reach a rendered manifest -- a schematic, a Talos release
and an Image Factory URL -- plus whether the boot disk is a clone of a golden or
an HTTP import.

Two templates need that answer: nodegroup.yaml builds the worker disk source from
it, and talos-reconcile-job.yaml builds the in-guest installer reference from it.
They must agree, because a disk booted from one Talos flavor and an installer
pinned to another is exactly the silently-broken pairing this chart's support
matrix was factored out to prevent, and it would surface only as a node that
upgrades itself onto the wrong OS. So the resolution lives here once rather than
being mirrored by hand in both files.

The result comes back through the caller's `out` dict rather than as text,
because four values have to return and a delimited string would need parsing at
both call sites.

The three format checks live here too, for the same reason. The values are
strings that land unquoted in a KubevirtMachineTemplate and in a DataVolume
name, and nothing before the render holds all three to a pattern: a WorkerClass
carries them in free form, its policies check only some of them and may not be
installed, and a pool without a class stores them outside the pool schema. So
the check is at render time, which is where this chart already validates the
kubelet reservation fields for the same class of hazard. The resolved values are checked, not just the
overridden ones -- an override and the pool default reach the same interpolation.
The patterns accept every form the chart ships and every form a Talos Image
Factory produces (a 64-character hex schematic, a vN.N.N release, an http(s) URL)
and reject the bytes that would break out of a YAML scalar.

Arguments: osImage (the pool's .Values.osImage), talos (.Values.talos), out (the
dict the result is written into), groupName and classPrefix (the start of every
error message, kubernetes-nodes.classPrefix).
*/ -}}
{{- define "kubernetes-nodes.resolveOsImage" -}}
{{- $img := .osImage | default dict -}}
{{- if and (hasKey $img "builtin") (hasKey $img "factory") -}}
{{-   $field := ternary "infrastructureConfig.osImage" "osImage" (ne .classPrefix "") -}}
{{-   fail (printf "%snodeGroup %q: set only one of %s.builtin or %s.factory%s" .classPrefix .groupName $field $field (ternary "" ". Name a WorkerClass that sets one of them." (ne .classPrefix ""))) -}}
{{- end -}}
{{- /* hasKey, not truthiness: builtin/factory may be present but empty ({} means
       "clone / import with the pool's talos.* defaults"), and Go templates treat
       an empty map as false. */ -}}
{{- $schematicID := .talos.schematicID -}}
{{- $version := .talos.version -}}
{{- $factoryURL := .talos.imageFactoryURL -}}
{{- $clone := false -}}
{{- if hasKey $img "builtin" -}}
{{-   $builtin := $img.builtin | default dict -}}
{{-   $clone = true -}}
{{-   $schematicID = $builtin.schematicID | default .talos.schematicID -}}
{{-   $version = $builtin.version | default .talos.version -}}
{{- else if hasKey $img "factory" -}}
{{-   $factory := $img.factory | default dict -}}
{{-   $schematicID = $factory.schematicID | default .talos.schematicID -}}
{{-   $version = $factory.version | default .talos.version -}}
{{-   $factoryURL = $factory.imageFactoryURL | default .talos.imageFactoryURL -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" ($schematicID | toString)) -}}
{{-   fail (printf "%snodeGroup %q: Talos schematicID %q is not a plain lowercase alphanumeric identifier. It is interpolated into the worker DataVolume name and the image URL, so it must carry no whitespace, path separators or YAML metacharacters." .classPrefix .groupName ($schematicID | toString)) -}}
{{- end -}}
{{- if not (regexMatch "^v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9a-z.]+)?$" ($version | toString)) -}}
{{-   fail (printf "%snodeGroup %q: Talos version %q is not a vMAJOR.MINOR.PATCH release. It is interpolated into the worker DataVolume name and the image URL, so it must carry no whitespace or YAML metacharacters." .classPrefix .groupName ($version | toString)) -}}
{{- end -}}
{{- /* Only the paths that build an HTTP source URL are held to this. A builtin
       pool clones a golden PVC: its DataVolume carries source.pvc and no
       source.http at all, so imageFactoryURL is never interpolated into
       anything it renders. Validating it there refused a value the pool does
       not consume, and the operator it refused is the one the feature is for --
       somebody moving to osImage.builtin to stop depending on the Factory is
       exactly the person likely to blank imageFactoryURL, and the message they
       got named a source URL this path never builds. The Talos policy lets a
       class leave the field empty and does not check its form, and a pool without
       a class stores it outside the pool schema, so an empty or malformed one
       reaches the render rather than being rejected at admission.
       The check itself stays exactly as strict for osImage.factory and for the
       no-osImage default, which are the two arms that do interpolate it. */ -}}
{{- if not $clone -}}
{{-   if not (regexMatch "^https?://[A-Za-z0-9._~:/?#\\[\\]@!&'()*+,;=%-]+$" ($factoryURL | toString)) -}}
{{-     fail (printf "%snodeGroup %q: imageFactoryURL %q is not a plain http(s) URL. It is interpolated into the worker DataVolume source URL, so it must carry no whitespace, backtick, dollar sign or YAML metacharacters." .classPrefix .groupName ($factoryURL | toString)) -}}
{{-   end -}}
{{- end -}}
{{- $_ := set .out "schematicID" $schematicID -}}
{{- $_ := set .out "version" $version -}}
{{- $_ := set .out "imageFactoryURL" $factoryURL -}}
{{- $_ := set .out "clone" $clone -}}
{{- end -}}

{{/*
Name of the ConfigMap carrying the CA bundle CDI verifies the Talos Image
Factory against. Shared by the ConfigMap itself (templates/image-factory-ca.yaml)
and the DataVolume that references it through source.http.certConfigMap
(templates/nodegroup.yaml), so the two cannot drift.

Deliberately free of a content hash: CDI resolves certConfigMap by name at
import time, so a stable name lets a CA rotation land by updating the object
in place. A hashed name would instead require the DataVolume — and therefore
the whole KubevirtMachineTemplate, which is immutable — to be rebuilt.
*/}}
{{- define "kubernetes-nodes.talosImageFactoryCAConfigMapName" -}}
{{- printf "%s-talos-factory-ca" .Release.Name | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Validated .Values.talos.imageFactoryCA: renders the trimmed PEM when the value
is set, and nothing at all when it is empty. Callers therefore gate on it with
`if`, and an unset value leaves the render byte-for-byte as before — required,
because the DataVolume source it joins is hashed into the
KubevirtMachineTemplate name.

The PEM guards live in cozy-lib.tls.validateCACert: the value is emitted
verbatim into a ConfigMap readable by anything that can read the namespace, so
it must be complete certificate blocks and nothing else, and must never carry
a private key.

Note what neither side does: a Helm template has no x509 parser, so a body
spelled in base64 characters passes however meaningless. CDI reports such a
bundle at import time — AppendCertsFromPEM simply adds nothing and verification
still fails.
*/}}
{{- define "kubernetes-nodes.talosImageFactoryCA" -}}
{{- $ca := printf "%v" (default "" .Values.talos.imageFactoryCA) -}}
{{- if ne (trim $ca) "" -}}
{{-   $prefix := include "kubernetes-nodes.classPrefix" . -}}
{{-   include "cozy-lib.tls.validateCACert" (dict "caCert" $ca "field" (printf "%s%s" $prefix (ternary "bootstrapConfig.imageFactoryCA" "talos.imageFactoryCA" (ne $prefix "")))) -}}
{{-   trim $ca -}}
{{- end -}}
{{- end }}

{{- /*
Name of the StorageClass CDI binds a kubevirt-content DataVolume on when it
names no class, or the empty string when there is none (and always under `helm
template`, which has no cluster to read). CDI takes a class annotated
storageclass.kubevirt.io/is-default-virt-class first and only then the
Kubernetes default (GetStorageClassByNameWithVirtFallback in CDI's
pkg/controller/common/util.go), and both the goldens and the worker disks are
kubevirt content.

An empty storageClass is a documented, schema-valid setting on both a worker pool
and a worker image catalog entry, and it means "the cluster default". Without
resolving it the golden-versus-pool StorageClass comparison simply skips whenever
either side is empty, and lets a cross-class clone through unchecked.

The beta predecessor of the Kubernetes annotation is read last, only when no
class carries the current one. CDI does not read it: with neither of the other
two defaults it creates no claim at all for a DataVolume that names no class
and no access modes (pvcFromStorage, ErrStorageClassNotFound). Read here, it
still gives a pool on such a cluster a class, written onto the worker disk
explicitly.

More than one class may carry the annotation at once. Kubernetes permits that --
it is the normal state midway through swapping a cluster's default -- and
resolves it by taking the most recently created, so this does the same. Emitting
every match instead concatenates their names into a class that does not exist,
and the comparison below then rejects a pool whose class matches the default
that is actually in force. Timestamps are RFC3339 in UTC, so comparing them as
strings is comparing them chronologically.
*/ -}}
{{- define "kubernetes-nodes.defaultStorageClassName" -}}
{{- $classes := dig "items" (list) ((lookup "storage.k8s.io/v1" "StorageClass" "" "") | default dict) -}}
{{- $name := "" -}}
{{- range list "storageclass.kubevirt.io/is-default-virt-class" "storageclass.kubernetes.io/is-default-class" "storageclass.beta.kubernetes.io/is-default-class" -}}
{{-   $key := . -}}
{{-   $createdAt := "" -}}
{{-   if not $name -}}
{{-     range $classes -}}
{{-       $annotations := dig "metadata" "annotations" (dict) . -}}
{{-       if eq (dig $key "" $annotations | toString) "true" -}}
{{-         $at := dig "metadata" "creationTimestamp" "" . | toString -}}
{{-         if or (not $name) (gt $at $createdAt) -}}
{{-           $name = dig "metadata" "name" "" . | toString -}}
{{-           $createdAt = $at -}}
{{-         end -}}
{{-       end -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- $name -}}
{{- end -}}

{{- /*
Validates and returns a duration destined for a consumer that does not reject
a bad value: the cluster-autoscaler parses its annotation with
time.ParseDuration and silently falls back to its built-in default on a value
it cannot parse, and the CAPI webhook does not validate unhealthyConditions
timeouts at all, so a zero or negative one applies and remediates a Machine the
moment its condition flips. The values schema types these fields as strings and
stops there, which lets "30" and "-5m" reach the template. The accepted shape
is narrower than Go's duration grammar on purpose, because that grammar also
admits a value large enough to overflow the parser -- the silent fallback again
-- and a fraction small enough to round to zero. The first segment must be
positive; later segments may be zero, so the canonical rendering of a duration
("20m0s", "1h0m0s" -- what metav1.Duration serializes to) round-trips. Every
string this admits parses to a positive duration.
*/ -}}
{{- define "kubernetes.positiveDuration" -}}
{{- $value := toString .value -}}
{{- if not (regexMatch "^[1-9][0-9]{0,4}[smh]([0-9]{1,5}[smh]){0,2}$" $value) -}}
{{-   fail (printf "%s must be a whole number of s, m or h (e.g. 30m, 1h30m), got %q" .field $value) -}}
{{- end -}}
{{- $value -}}
{{- end -}}

{{- /*
  The node.kubernetes.io/instance-type value the MachineDeployment template
  carries, empty when it carries none: a pool sized by its instancetype, whose
  name fits a label value. nodegroup.yaml writes it and labelsAndTaints refuses
  the key to a pool on the same condition.
*/ -}}
{{- define "kubernetes-nodes.instanceTypeLabel" -}}
{{- $type := .Values.instanceType | default "" | toString -}}
{{- $resources := .Values.resources | default dict -}}
{{- if and $type (not (and $resources.cpu $resources.memory)) (le (len $type) 63) -}}
{{- $type -}}
{{- end -}}
{{- end -}}

{{- /*
  "true" for a label key in the domains Cluster API syncs from a Machine to its
  Node that a pool may set.
*/ -}}
{{- define "kubernetes-nodes.syncedLabel" -}}
{{- if regexMatch `^([^/]*\.)?(node-restriction\.kubernetes\.io|node\.cluster\.x-k8s\.io)/` . -}}true{{- end -}}
{{- end -}}

{{- /*
  The pool's labels and taints, validated and split by who can put them on the
  Node. Cluster API syncs labels from a Machine to its Node by default only for
  node-role.kubernetes.io and the node-restriction.kubernetes.io and
  node.cluster.x-k8s.io domains, and capi-providers-core adds
  node.kubernetes.io/instance-type, which the chart sets on a pool sized by its
  instancetype. Node roles come from roles alone, so a node-role.kubernetes.io
  label is refused; the other two domains go on the MachineDeployment template.
  Every other label and every taint goes through the bootstrap config: kubelet
  --node-labels on Kairos, machine.nodeLabels on Talos (applied by machined
  with the kubelet's credentials). The kubelet admits no other kubernetes.io or
  k8s.io label than kubelet.kubernetes.io and node.kubernetes.io keys and a few
  well-known ones. Of those, hostname, os and arch are refused because they
  describe the node itself, and the deprecated beta forms of zone, region and
  instance type because the cloud-node controller copies them over the GA keys.
  The GA zone, region and instance-type keys are refused on Proxmox, whose
  cloud controller manager sets them. On KubeVirt a Talos pool may set them:
  its workers join without an external cloud provider, so no cloud controller
  manager initializes their Nodes. A Kairos pool may set only the instance type
  there. instance-type is still refused where the chart sets it. The Talos path
  writes these into a shell heredoc, so keys and values are held to the label
  character set rather than escaped.

  Returns YAML: {capi: map, kubelet: map, taints: list}.
*/ -}}
{{- define "kubernetes-nodes.labelsAndTaints" -}}
{{- include "kubernetes-nodes.workerContext" . -}}
{{- $keyRe := `^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?[A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?$` -}}
{{- $valueRe := `^([A-Za-z0-9]([-A-Za-z0-9_.]{0,61}[A-Za-z0-9])?)?$` -}}
{{- $capi := dict -}}
{{- $kubelet := dict -}}
{{- $gpus := .Values.gpus -}}
{{- $substrate := .Values.substrate | default "kubevirt" -}}
{{- $kairos := eq .workerBootstrap "kairos" -}}
{{- $instanceType := include "kubernetes-nodes.instanceTypeLabel" . -}}
{{- range $k, $v := (.Values.labels | default dict) -}}
{{-   if kindIs "invalid" $v -}}
{{-     fail (printf "label %q has no value; use \"\" for an empty one" $k) -}}
{{-   end -}}
{{-   $val := printf "%v" $v -}}
{{-   if or (not (regexMatch $keyRe $k)) (and (contains "/" $k) (gt (len (index (splitList "/" $k) 0)) 253)) -}}
{{-     fail (printf "label %q is not a valid label key" $k) -}}
{{-   end -}}
{{-   if not (regexMatch $valueRe $val) -}}
{{-     fail (printf "label %q has value %q, which is not a valid label value" $k $val) -}}
{{-   end -}}
{{-   $domain := "" -}}
{{-   if contains "/" $k -}}{{- $domain = index (splitList "/" $k) 0 -}}{{- end -}}
{{-   if eq $domain "node-role.kubernetes.io" -}}
{{-     fail (printf "label %q sets a node role; list the role in roles instead" $k) -}}
{{-   end -}}
{{-   if eq $k "node.cluster.x-k8s.io/node-group" -}}
{{-     fail (printf "label %q is set by the chart to the pool's name" $k) -}}
{{-   end -}}
{{-   if include "kubernetes-nodes.syncedLabel" $k -}}
{{-     $_ := set $capi $k $val -}}
{{-   else -}}
{{-     $kubeletAllowed := or (eq $domain "kubelet.kubernetes.io") (hasSuffix ".kubelet.kubernetes.io" $domain) (eq $domain "node.kubernetes.io") (hasSuffix ".node.kubernetes.io" $domain) -}}
{{-     $reserved := or (eq $domain "kubernetes.io") (hasSuffix ".kubernetes.io" $domain) (eq $domain "k8s.io") (hasSuffix ".k8s.io" $domain) -}}
{{-     if has $k (list "kubernetes.io/hostname" "kubernetes.io/os" "kubernetes.io/arch" "beta.kubernetes.io/os" "beta.kubernetes.io/arch") -}}
{{-       fail (printf "label %q describes the node itself and is set by the kubelet; a pool cannot override it" $k) -}}
{{-     end -}}
{{-     if has $k (list "failure-domain.beta.kubernetes.io/zone" "failure-domain.beta.kubernetes.io/region" "beta.kubernetes.io/instance-type") -}}
{{-       fail (printf "label %q is deprecated, and the cloud-node controller copies it over the current key; use topology.kubernetes.io or node.kubernetes.io/instance-type" $k) -}}
{{-     end -}}
{{-     $cloudOwned := has $k (list "topology.kubernetes.io/zone" "topology.kubernetes.io/region" "node.kubernetes.io/instance-type") -}}
{{-     if and $cloudOwned (eq $substrate "proxmox") -}}
{{-       fail (printf "label %q is set by the Proxmox cloud controller manager on this substrate; a pool cannot override it" $k) -}}
{{-     end -}}
{{- /* A Kairos kubelet runs with an external cloud provider, so the KubeVirt
           cloud controller manager copies the infrastructure node's zone and
           region over these when it initializes the Node. It sets no
           instance type: it reads an annotation the chart's VMs do not carry. */ -}}
{{-     if and $kairos (has $k (list "topology.kubernetes.io/zone" "topology.kubernetes.io/region")) -}}
{{-       fail (printf "label %q is set on a Kairos pool's Nodes by the KubeVirt cloud controller manager, from the infrastructure node; a pool cannot override it" $k) -}}
{{-     end -}}
{{-     if and (eq $k "node.kubernetes.io/instance-type") $instanceType -}}
{{-       fail (printf "label %q is set by the chart from instanceType %q; a pool cannot override it" $k $instanceType) -}}
{{-     end -}}
{{-     if and $reserved (not $kubeletAllowed) (not $cloudOwned) -}}
{{-       fail (printf "label %q is in a kubernetes.io namespace that neither the kubelet nor Cluster API may set on a Node" $k) -}}
{{-     end -}}
{{-     if eq $k "gpu" -}}
{{-       fail "label \"gpu\" is set by the chart on GPU pools, where HAMi's device plugin selects it; leave it out of labels and set gpus instead" -}}
{{-     end -}}
{{-     $_ := set $kubelet $k $val -}}
{{-   end -}}
{{- end -}}
{{- /* HAMi's device plugin runs only on gpu=on nodes. */ -}}
{{- if $gpus -}}
{{-   $_ := set $kubelet "gpu" "on" -}}
{{- end -}}
{{- $taints := list -}}
{{- $seen := dict -}}
{{- range $t := (.Values.taints | default list) -}}
{{-   $key := printf "%v" (default "" $t.key) -}}
{{-   $effect := printf "%v" (default "" $t.effect) -}}
{{-   $val := "" -}}
{{-   if not (kindIs "invalid" $t.value) -}}{{- $val = printf "%v" $t.value -}}{{- end -}}
{{-   if or (not (regexMatch $keyRe $key)) (and (contains "/" $key) (gt (len (index (splitList "/" $key) 0)) 253)) -}}
{{-     fail (printf "taint %q is not a valid taint key" $key) -}}
{{-   end -}}
{{-   $domain := "" -}}
{{-   if contains "/" $key -}}{{- $domain = index (splitList "/" $key) 0 -}}{{- end -}}
{{-   if or (eq $domain "kubernetes.io") (hasSuffix ".kubernetes.io" $domain) (eq $domain "k8s.io") (hasSuffix ".k8s.io" $domain) (eq $domain "x-k8s.io") (hasSuffix ".x-k8s.io" $domain) -}}
{{-     fail (printf "taint %q is in a namespace reserved for Kubernetes and Cluster API" $key) -}}
{{-   end -}}
{{-   if not (regexMatch $valueRe $val) -}}
{{-     fail (printf "taint %q has value %q, which is not a valid taint value" $key $val) -}}
{{-   end -}}
{{-   if not (has $effect (list "NoSchedule" "PreferNoSchedule" "NoExecute")) -}}
{{-     fail (printf "taint %q has effect %q; use NoSchedule, PreferNoSchedule or NoExecute" $key $effect) -}}
{{-   end -}}
{{-   $id := printf "%s:%s" $key $effect -}}
{{-   if hasKey $seen $id -}}
{{-     fail (printf "taint %q with effect %q is listed twice" $key $effect) -}}
{{-   end -}}
{{-   $_ := set $seen $id true -}}
{{-   $taints = append $taints (dict "key" $key "value" $val "effect" $effect) -}}
{{- end -}}
{{- if $kairos -}}
{{-   if gt (len $taints) 100 -}}
{{-     fail "taints: on a Kairos pool the bootstrap provider accepts at most 100 taints" -}}
{{-   end -}}
{{-   $pairs := list -}}
{{-   range $k, $v := $kubelet -}}{{- $pairs = append $pairs (printf "%s=%s" $k $v) -}}{{- end -}}
{{-   if gt (len (join "," $pairs)) 1024 -}}
{{-     fail "labels: on a Kairos pool the kubelet labels join into one node-labels argument of at most 1024 characters" -}}
{{-   end -}}
{{- end -}}
{{- dict "capi" $capi "kubelet" $kubelet "taints" $taints | toYaml -}}
{{- end -}}

{{- /*
  Nameservers are addresses, so each entry is checked to be one.

  The reason it is checked rather than escaped: this value is written into the
  reconcile Job's unquoted heredoc, where the shell expands what it finds, and
  `quote` there is YAML quoting that does nothing about $(...) or backticks. The
  other tenant-controlled values that reach the same heredoc — talos.version,
  talos.schematicID, talos.installerRepository, talos.registryMirrors — are
  shell-escaped instead, as the INVARIANT comment beside them says. An address
  admits neither approach's failure mode: it has no metacharacters to escape.
  Checking also catches the ordinary mistake of writing a hostname where Talos
  takes only an IP.

  IPv6 is matched on its character set rather than its full grammar. What this
  guard owes is a bound on which bytes may reach the shell, not a verdict on
  whether every zero-run is written correctly, and the apiserver rejects a
  malformed address anyway.
*/ -}}
{{- define "kubernetes-nodes.assertDnsServersAreAddresses" -}}
{{- $v4 := `^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])$` -}}
{{- range $i, $e := (default (list) .Values.proxmox.dnsServers) -}}
{{- $s := $e | toString -}}
{{- if not (or (regexMatch $v4 $s) (and (contains ":" $s) (regexMatch `^[0-9A-Fa-f:]+$` $s))) -}}
{{- fail (printf "proxmox.dnsServers[%d] is %q: entries must be IPv4 or IPv6 addresses. Talos takes addresses here, and this list is written into a shell heredoc, so anything else is both invalid for Talos and unsafe to interpolate." $i $s) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- /*
  Two ways a pool can end up on the wrong substrate, both silent, both guarded
  here against the live cluster rather than against the `## @immutable` marker,
  which is dashboard-only.

  Switching an existing pool rolls every worker to the other hypervisor and, on
  the way, drops the machine template the draining MachineSet still references:
  the retention loop in nodegroup.yaml looks up only the kind the new substrate
  uses, so the old kind stops being rendered and Helm deletes it — exactly the
  failure that loop exists to prevent.

  A pool that disagrees with its parent is the other one. The README says the
  two must match; nothing checked it. A proxmox pool under a KubeVirt cluster
  gets machines no ProxmoxCluster owns, and its workers never join.

  Inert offline, like assertNoForeignPool and assertParentVersion above.
*/ -}}
{{- define "kubernetes-nodes.assertSubstrateMatches" -}}
{{- $clusterName := include "kubernetes-nodes.clusterName" . -}}
{{- $groupName := include "kubernetes-nodes.groupName" . -}}
{{- $isProxmox := eq (.Values.substrate | default "kubevirt") "proxmox" -}}
{{- $wantTemplateKind := ternary "ProxmoxMachineTemplate" "KubevirtMachineTemplate" $isProxmox -}}
{{- $wantClusterKind := ternary "ProxmoxCluster" "KubevirtCluster" $isProxmox -}}
{{- $md := lookup "cluster.x-k8s.io/v1beta1" "MachineDeployment" .Release.Namespace (printf "%s-%s" $clusterName $groupName) -}}
{{- if $md -}}
{{- $liveKind := dig "spec" "template" "spec" "infrastructureRef" "kind" "" $md -}}
{{- if and $liveKind (ne $liveKind $wantTemplateKind) -}}
{{- fail (printf "kubernetes-nodes: pool %q already runs %s workers and substrate is now %q, which renders a %s. Switching rolls every worker to the other hypervisor and drops the template the draining MachineSet still references. Create a new pool on the other substrate and scale this one down instead." $groupName $liveKind (.Values.substrate | default "kubevirt") $wantTemplateKind) -}}
{{- end -}}
{{- end -}}
{{- $cluster := lookup "cluster.x-k8s.io/v1beta1" "Cluster" .Release.Namespace $clusterName -}}
{{- if $cluster -}}
{{- $parentKind := dig "spec" "infrastructureRef" "kind" "" $cluster -}}
{{- if and $parentKind (ne $parentKind $wantClusterKind) -}}
{{- fail (printf "kubernetes-nodes: pool %q is set to substrate %q but its parent cluster %q runs on %s. A pool's substrate must match its cluster's: its machines would be owned by no infrastructure cluster and its workers would never join." $groupName (.Values.substrate | default "kubevirt") $clusterName $parentKind) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
This pool's node group — the SINGLE assembly of the dict that feeds every
consumer in this chart:

  * nodegroup.yaml, which renders the KubevirtMachineTemplate and the
    MachineDeployment (and hashes the former into its name);
  * talos-reconcile-job.yaml, which renders the TalosConfigTemplate spec and
    hashes it into the name the Job applies it under.

Emitted as YAML and read back with `fromYaml` at each call site. A Helm
template cannot return a dict and a Helm variable cannot cross a file
boundary, so this round-trip is what lets one assembly serve two files.

Why it has to be one assembly. The TalosConfigTemplate name is a hash of the
spec this dict renders, and two templates have to agree on that name: the Job
creates the object, the MachineDeployment's bootstrap.configRef points at it.
Assembling the dict twice makes them agree only by coincidence of the keys the
spec helper happens to read — drop a key on one side (`gpus`, say) and the two
names diverge, CAPI blocks on "templates do not exist" forever and no worker is
ever created. Sharing the *rendering* is not enough; the input has to be shared
too. Every value the pool exposes belongs here, or the consumer that reads
it hashes a different group than the one that does not.

kernelModules carries no entry in values.yaml, so the key is absent unless the
pool's class or its stored values set it, and `dict` keeps it nil. It survives the round-trip as null,
which kubernetes-nodes.kernelModules reads as "unset", as opposed to an explicit
empty list that opts the pool out. Defaulting it to `list` here would collapse
the two.
*/}}
{{- define "kubernetes-nodes.group" -}}
{{- dict
      "minReplicas" .Values.minReplicas
      "maxReplicas" .Values.maxReplicas
      "instanceType" .Values.instanceType
      "diskSize" .Values.diskSize
      "storageClass" .Values.storageClass
      "osImage" .Values.osImage
      "roles" .Values.roles
      "resources" .Values.resources
      "gpus" .Values.gpus
      "kubelet" .Values.kubelet
      "logSerialConsole" .Values.logSerialConsole
      "podCpuLimit" .Values.podCpuLimit
      "podCpuRequest" .Values.podCpuRequest
      "kernelModules" .Values.kernelModules
      "proxmox" .Values.proxmox
    | toYaml -}}
{{- end -}}

{{- /* The policies are Cilium objects, so they render only when the cluster
       serves the cilium.io/v2 CiliumNetworkPolicy API. The platform variant
       does not say which CNI is installed, so the check is on the API. */ -}}
{{- define "kubernetes-nodes.ciliumPolicies" -}}
{{- if .Capabilities.APIVersions.Has "cilium.io/v2/CiliumNetworkPolicy" -}}
true
{{- end -}}
{{- end -}}
