{{- define "cozystack.platform.package" -}}
{{- $name := index . 0 -}}
{{- $variant := default "default" (index . 1) -}}
{{- $root := default $ (index . 2) -}}
{{- $components := dict -}}
{{- if gt (len .) 3 -}}
{{- $components = index . 3 -}}
{{- end -}}
{{- $disabled := default (list) $root.Values.bundles.disabledPackages -}}
{{- if not (has $name $disabled) -}}
{{- if eq $name "cozystack.networking" -}}
{{- include "cozystack.platform.networking.variantGuard" (list $root $variant) -}}
{{- end }}
{{- if eq $name "cozystack.linstor" -}}
{{- include "cozystack.platform.storage.backendGuard" $root -}}
{{- end }}
---
apiVersion: cozystack.io/v1alpha1
kind: Package
metadata:
  name: {{ $name }}
  annotations:
    helm.sh/resource-policy: keep
spec:
  variant: {{ $variant }}
{{- if $components }}
  components:
{{ toYaml $components | indent 4 }}
{{- end }}
{{- end }}
{{ end }}

{{/*
Refuses to change the variant of a live cozystack.networking Package. The
operator deletes every HelmRelease of a Package that its new variant does not
install, so isp-full -> isp-hosted removes cilium and kubeovn and leaves the
cluster without a CNI. The acknowledgement names the target variant rather than
being a boolean, so a value left set after one switch does not cover the next.
Inert where lookup returns nothing: helm template, client-side dry-run, first
install.
Call as (list $ <variant about to be rendered>).
*/}}
{{- define "cozystack.platform.networking.variantGuard" -}}
{{- $root := index . 0 -}}
{{- $variant := index . 1 -}}
{{- $live := lookup "cozystack.io/v1alpha1" "Package" "" "cozystack.networking" -}}
{{- if $live -}}
{{- $liveVariant := default "default" (dig "spec" "variant" "" $live) -}}
{{- $ack := dig "acknowledgeVariantChange" "" ($root.Values.networking | default dict) | toString -}}
{{- if and (ne $liveVariant $variant) (ne $ack $variant) -}}
{{- fail (printf "the live cozystack.networking Package runs variant %q and this render would switch it to %q (bundles.system.variant: %s). The operator then deletes any HelmRelease of that Package the new variant does not install (none if it installs everything the current one does): isp-full to isp-hosted removes Cilium and Kube-OVN and leaves every pod without networking, isp-full to isp-slim removes Kube-OVN. Either restore the previous spec.variant of the cozystack.cozystack-platform Package, or, once the cluster has another CNI or no longer needs the removed one, set networking.acknowledgeVariantChange: %q in its spec.components.platform.values to confirm this exact switch. If the live variant was set by hand and has to stay, add cozystack.networking to bundles.disabledPackages: acknowledging lets this render replace it." $liveVariant $variant $root.Values.bundles.system.variant $variant) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Refuses to change the storage backend of a live cozystack.linstor Package.
The two backends keep their state in different places, so a switch leaves
linstor-csi talking to a control plane that knows none of the existing
volumes, and blockstor-satellite's startup cleanup downs the DRBD resources it
does not consider healthy, whoever owns them. A live Package without a backend
value runs linstor, the chart default. As with the networking guard, the
acknowledgement names the target, and the guard is inert where lookup returns
nothing: helm template, client-side dry-run, first install.
*/}}
{{- define "cozystack.platform.storage.backendGuard" -}}
{{- $live := lookup "cozystack.io/v1alpha1" "Package" "" "cozystack.linstor" -}}
{{- if $live -}}
{{- $liveBackend := dig "spec" "components" "linstor" "values" "backend" "linstor" $live | toString -}}
{{- $backend := include "cozystack.platform.storage.backend" . -}}
{{- $ack := "" -}}
{{- if kindIs "map" .Values.storage -}}
{{- $ack = dig "acknowledgeBackendChange" "" .Values.storage | toString -}}
{{- end -}}
{{- if and (ne $liveBackend $backend) (ne $ack $backend) -}}
{{- fail (printf "the live cozystack.linstor Package runs the %q storage backend and this render would switch it to %q. The volumes this cluster already has are known only to the current backend: after the switch the CSI driver cannot attach, resize, snapshot or delete them. Restore storage.backend: %q, or set storage.acknowledgeBackendChange: %q to confirm this exact switch. On a cluster that holds no volumes that is enough. A cluster with LINSTOR volumes moves to blockstor only together with storage.blockstorMigration: hold, in the order packages/system/linstor/README.md gives." $liveBackend $backend $liveBackend $backend) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "cozystack.platform.package.default" -}}
{{- $name := index . 0 -}}
{{- $root := index . 1 -}}
{{- include "cozystack.platform.package" (list $name "default" $root) }}
{{ end }}

{{- define "cozystack.platform.package.optional" -}}
{{- $name := index . 0 -}}
{{- $variant := default "default" (index . 1) -}}
{{- $root := default $ (index . 2) -}}
{{- /* Components are accepted here for the same reason the always-on helper
       above accepts them: an opt-in package can need platform configuration
       just as much as a default one. Omitting this silently dropped whatever
       the caller passed, which is worse than not supporting it at all. */ -}}
{{- $components := dict -}}
{{- if gt (len .) 3 -}}
{{- $components = index . 3 -}}
{{- end -}}
{{- $disabled := default (list) $root.Values.bundles.disabledPackages -}}
{{- $enabled := default (list) $root.Values.bundles.enabledPackages -}}
{{- if and (has $name $enabled) (not (has $name $disabled)) -}}
---
apiVersion: cozystack.io/v1alpha1
kind: Package
metadata:
  name: {{ $name }}
  annotations:
    helm.sh/resource-policy: keep
spec:
  variant: {{ $variant }}
{{- if $components }}
  components:
{{ toYaml $components | indent 4 }}
{{- end }}
{{- end }}
{{ end }}

{{- define "cozystack.platform.package.optional.default" -}}
{{- $name := index . 0 -}}
{{- $root := index . 1 -}}
{{- $components := dict -}}
{{- if gt (len .) 2 -}}
{{- $components = index . 2 -}}
{{- end -}}
{{- include "cozystack.platform.package.optional" (list $name "default" $root $components) }}
{{ end }}

{{/*
Emits "true" on the slim variants, empty otherwise.
*/}}
{{- define "cozystack.platform.slim" -}}
{{- if has .Values.bundles.system.variant (list "isp-slim" "isp-slim-generic" "isp-hosted-slim") }}true{{ end -}}
{{- end }}

{{/*
A package that is always on in the full variants and opt-in (bundles.enabledPackages)
on the slim ones. Takes the same arguments as cozystack.platform.package.
*/}}
{{- define "cozystack.platform.package.full" -}}
{{- if include "cozystack.platform.slim" (index . 2) -}}
{{- include "cozystack.platform.package.optional" . }}
{{- else -}}
{{- include "cozystack.platform.package" . }}
{{- end -}}
{{ end }}

{{- /* Disabled rather than not rendered: Packages carry resource-policy keep, so only a disabled component makes the operator remove the release a previous variant installed. Call as (list <package> <component> $). */ -}}
{{- define "cozystack.platform.package.disabled" -}}
{{- include "cozystack.platform.package" (list (index . 0) "default" (index . 2) (dict (index . 1) (dict "enabled" false))) }}
{{- end }}

{{/*
Emits the cozystack.networking Package. Call as
(list $ <components> <full variant> <slim variant>). The slim variants run Cilium
alone: no KubeOVN component, and Cilium L2 announcements stand in for MetalLB.
*/}}
{{- define "cozystack.platform.package.networking" -}}
{{- $root := index . 0 -}}
{{- $components := index . 1 -}}
{{- $variant := index . 2 -}}
{{- if include "cozystack.platform.slim" $root -}}
{{- if dig "encryption" "enabled" false ($root.Values.networking | default dict) -}}
{{- fail "networking.encryption.enabled is not supported on the slim variants: their Cilium-only datapath has no encryption wiring yet" -}}
{{- end -}}
{{- $variant = index . 3 -}}
{{- $_ := unset $components "kubeovn" -}}
{{- $cilium := dig "cilium" "values" "cilium" dict $components -}}
{{- $_ := set $cilium "l2announcements" (dict "enabled" true) -}}
{{- $_ := set $components "cilium" (dict "values" (dict "cilium" $cilium)) -}}
{{- end -}}
{{- include "cozystack.platform.package" (list "cozystack.networking" $variant $root $components) }}
{{- end }}

{{- define "cozystack.platform.package.full.default" -}}
{{- include "cozystack.platform.package.full" (list (index . 0) "default" (index . 1)) }}
{{ end }}

{{/*
Resolve networking.stageCniPlugins for a bundle, given that bundle's default.
Call as (list $ <default-bool>); emits the string "true" or "false".

Two things this exists for, both of which a bare `dig` gets wrong.

`dig` returns its default only when the key is ABSENT. A key present with a nil
value returns nil, and nil is how an operator clears an inherited override --
deleting `stageCniPlugins: true` from spec.components.platform.values by setting
it to null. A bare dig would hand that straight through as nil, the chart would
read it as off, and a generic-Linux cluster would silently go back to failing
bridge-type NADs while values.yaml documents the default as on. Nil is therefore
folded back onto the variant default, which is what "unset" means to a reader.

And the value can arrive as a string. Today a values file does not produce one
for a boolean spelling -- measured on Helm v4: yes/no/on/off and true/false all
resolve to booleans, YAML 1.1 style -- but --set-string does, and that "today"
is why the spellings are normalised rather than relied on: which of them the
parser folds is a property of whichever YAML library Helm links, not of this
chart. A parser that stopped folding yes/no would hand this template the string
instead, and normalising costs nothing either way. Since this key is how an
operator declines a behaviour change, a spelling the template does not
understand must not quietly mean the opposite of what was written: anything
unrecognised stops the render.
*/}}
{{- define "cozystack.platform.stageCniPlugins" -}}
{{- $root := index . 0 -}}
{{- $default := index . 1 -}}
{{- $value := dig "stageCniPlugins" nil ($root.Values.networking | default dict) -}}
{{- include "cozystack.platform.boolean" (list $value $default "networking.stageCniPlugins" "leaving it unset follows the bundle variant") -}}
{{- end }}

{{/*
Resolve networking.kubeovn.SET_GENEVE_TX_OFF; unset is false, the kube-ovn chart
default. Emits the string "true" or "false".
*/}}
{{- define "cozystack.platform.kubeovn.setGeneveTxOff" -}}
{{- $value := dig "kubeovn" "SET_GENEVE_TX_OFF" nil .Values.networking -}}
{{- include "cozystack.platform.boolean" (list $value false "networking.kubeovn.SET_GENEVE_TX_OFF" "leaving it unset keeps TX checksum on") -}}
{{- end }}

{{/*
A boolean platform value, with nil and the spellings handled as described above
cozystack.platform.stageCniPlugins. Call as (list <value> <default-bool> <key>
<what leaving it unset does>); emits the string "true" or "false".
*/}}
{{- define "cozystack.platform.boolean" -}}
{{- $value := index . 0 -}}
{{- $default := index . 1 -}}
{{- if kindIs "invalid" $value -}}
{{- $default | toString -}}
{{- else -}}
{{- $spelling := $value | toString | lower -}}
{{- if or (eq $spelling "true") (eq $spelling "yes") (eq $spelling "on") (eq $spelling "1") -}}
true
{{- else if or (eq $spelling "false") (eq $spelling "no") (eq $spelling "off") (eq $spelling "0") -}}
false
{{- else -}}
{{- fail (printf "%s: expected a boolean, got %q -- %s" (index . 2) ($value | toString) (index . 3)) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Resolve networking.loadBalancer.forwardsToNodePorts, which describes the
balancer serving Services without a loadBalancerClass, cluster-wide. Call as
(list $ <default-bool>), the default being what an unset value means to the
caller; emits the string "true" or "false".
*/}}
{{- define "cozystack.platform.loadBalancer.forwardsToNodePorts" -}}
{{- $root := index . 0 -}}
{{- $loadBalancer := index ($root.Values.networking | default dict) "loadBalancer" -}}
{{- if kindIs "invalid" $loadBalancer -}}
{{- $loadBalancer = dict -}}
{{- end -}}
{{- if not (kindIs "map" $loadBalancer) -}}
{{- fail (printf "networking.loadBalancer: expected a map, got %s" (kindOf $loadBalancer)) -}}
{{- end -}}
{{- include "cozystack.platform.boolean" (list (index $loadBalancer "forwardsToNodePorts") (index . 1) "networking.loadBalancer.forwardsToNodePorts" "leaving it unset derives it from the load balancers the platform deploys") -}}
{{- end }}

{{/*
"true" when the system bundle deploys cozystack.hetzner-robotlb, the one
balancer this chart deploys that forwards to node ports.
*/}}
{{- define "cozystack.platform.robotLBDeployed" -}}
{{- if and .Values.bundles.system.enabled (trim (include "cozystack.platform.package.optional.default" (list "cozystack.hetzner-robotlb" .))) -}}
true
{{- end -}}
{{- end }}

{{/*
"true" when the system bundle emits the package from
cozystack.platform.system.common-packages, rendered with the include that
helper emits it with. The variant list has to match the bundle branches that
include common-packages. Call as (list $ <package>).
*/}}
{{- define "cozystack.platform.system.commonPackageDeployed" -}}
{{- $root := index . 0 -}}
{{- $variants := list "isp-full" "isp-slim" "isp-full-generic" "isp-slim-generic" -}}
{{- if and $root.Values.bundles.system.enabled (has $root.Values.bundles.system.variant $variants) (trim (include "cozystack.platform.package.full.default" (list (index . 1) $root))) -}}
true
{{- end -}}
{{- end }}

{{/*
Values of the cozystack.multus Package. Call as (list $ <stageCniPlugins default>);
emits YAML. networking.multus.resources is passed only when set, so an unset key
leaves the multus chart default in charge.
*/}}
{{- define "cozystack.platform.multus.values" -}}
{{- $root := index . 0 -}}
{{- $values := dict "stageCniPlugins" (eq (include "cozystack.platform.stageCniPlugins" .) "true") -}}
{{- $multus := index ($root.Values.networking | default dict) "multus" -}}
{{- if kindIs "invalid" $multus -}}
{{- $multus = dict -}}
{{- end -}}
{{- if not (kindIs "map" $multus) -}}
{{- fail (printf "networking.multus: expected a map, got %s" (kindOf $multus)) -}}
{{- end -}}
{{- $resources := index $multus "resources" -}}
{{- if not (kindIs "invalid" $resources) -}}
{{- if not (kindIs "map" $resources) -}}
{{- fail (printf "networking.multus.resources: expected a map, got %s" (kindOf $resources)) -}}
{{- end -}}
{{- $_ := set $values "resources" $resources -}}
{{- end -}}
{{- toYaml $values -}}
{{- end }}

{{/*
Common system packages shared between the isp-full, isp-full-generic, isp-slim and
isp-slim-generic bundles.
Does NOT include the packages each variant emits itself: networking (variant
differs), linstor (talos.enabled differs), multus (stageCniPlugins differs) and
cozystack-scheduler (emitted with its own variant in both branches)
*/}}
{{- define "cozystack.platform.system.common-packages" -}}
{{- $root := . -}}
{{- $networkingVariant := $root.Values.bundles.system.networkingVariant | default "kubeovn-cilium" -}}
{{- /* The cozyplane variant runs no kube-ovn, so its control plane is orphaned
       there (and the fail-closed kube-ovn admission webhook would block pod
       creation in every namespace but kube-system and those labelled
       cozystack.io/system). Multus is coupled the same way; it is emitted
       per-bundle in system.yaml and gated there. */ -}}
{{- if not (include "cozystack.platform.slim" $root) -}}
{{- if eq $networkingVariant "cozyplane" -}}
{{include "cozystack.platform.package.disabled" (list "cozystack.kubeovn-webhook" "kubeovn-webhook" $root) }}
{{include "cozystack.platform.package.disabled" (list "cozystack.kubeovn-plunger" "kubeovn-plunger" $root) }}
{{- else -}}
{{include "cozystack.platform.package.default" (list "cozystack.kubeovn-webhook" $root) }}
{{include "cozystack.platform.package.default" (list "cozystack.kubeovn-plunger" $root) }}
{{- end }}
{{- end }}
{{include "cozystack.platform.package.full.default" (list "cozystack.cozy-proxy" $root) }}
{{- $metallb := include "cozystack.platform.package.full.default" (list "cozystack.metallb" $root) }}
{{ $metallb }}
{{- /* Gated on its dependencies' own includes rendering a Package, so it
       follows their emission rules rather than restating them. The core is
       rendered here only for that test; bundles/system.yaml emits it. */ -}}
{{- $addressController := include "cozystack.platform.package.optional.default" (list "cozystack.address-controller" $root) }}
{{- if and (trim $metallb) (trim $addressController) }}
{{include "cozystack.platform.package.optional.default" (list "cozystack.metallb-iad" $root) }}
{{- end }}
{{include "cozystack.platform.package.default" (list "cozystack.reloader" $root) }}
{{- /* linstor-scheduler and linstor-gui, the LINSTOR API consumers outside
       the linstor package, are told only the backend. Under blockstor each
       reads where the API is, and with which client certificate, from the
       LinstorCluster the linstor package renders, the object that points
       linstor-csi there too, so the names of blockstor's Service and Secret
       stay in that package alone. Under linstor they get nothing and keep
       their own defaults, linstor-controller and linstor-client-tls, and so
       they do while a blockstorMigration is in progress (see
       blockstorServesApi). The backend is passed rather than left to the
       lookup alone so that a switch changes their values and Helm renders
       them again. */ -}}
{{- if include "cozystack.platform.storage.blockstorServesApi" $root }}
{{- $schedulerComponents := dict "linstor-scheduler" (dict "values" (dict "linstor-scheduler" (dict "linstor" (dict "backend" "blockstor")))) -}}
{{include "cozystack.platform.package" (list "cozystack.linstor-scheduler" "default" $root $schedulerComponents) }}
{{- else }}
{{include "cozystack.platform.package.default" (list "cozystack.linstor-scheduler" $root) }}
{{- end }}
{{include "cozystack.platform.package.default" (list "cozystack.snapshot-controller" $root) }}
{{- /* securitygroup-controller maintains membership labels for CiliumNetworkPolicy-backed
       SecurityGroups, so it only makes sense where Cilium runs. Keeping it here with the
       other data-plane packages (rather than in the variant-agnostic body of system.yaml)
       keeps it out of the isp-hosted (networking=noop) variant, which never calls
       common-packages and has no cilium.io CRD for the controller to watch.
       On cozyplane the sdn.cozystack.io group is cozyplane's: its SecurityGroup is a
       different, first-class kind, and the CiliumNetworkPolicy projection would be a
       second implementation of the group writing unenforced policy. */ -}}
{{- if ne $networkingVariant "cozyplane" }}
{{include "cozystack.platform.package.default" (list "cozystack.securitygroup-controller" $root) }}
{{- end }}
{{- end }}

{{- /*
The migration step for the linstor package, empty when none is in progress.
Checked here as well as in the linstor chart, so a typo fails the platform
render instead of leaving the cozystack.linstor HelmRelease failing.
*/ -}}
{{- define "cozystack.platform.storage.blockstorMigration" -}}
{{- $migration := "" -}}
{{- if and (kindIs "map" .Values.storage) (hasKey .Values.storage "blockstorMigration") -}}
{{- $migration = .Values.storage.blockstorMigration -}}
{{- end -}}
{{- if not (and (kindIs "string" $migration) (has $migration (list "" "hold" "adopt"))) -}}
{{- fail (printf "storage.blockstorMigration must be \"\", \"hold\" or \"adopt\", got %#v" $migration) -}}
{{- end -}}
{{- if and $migration (ne (include "cozystack.platform.storage.backend" .) "blockstor") -}}
{{- fail (printf "storage.blockstorMigration %q is only valid with storage.backend: blockstor; remove it together with switching the backend back" $migration) -}}
{{- end -}}
{{- $migration -}}
{{- end -}}

{{- /*
Resolve the storage backend for the linstor package.

Defaults to `linstor`, which is what every existing cluster runs, and only
when the key is absent. `blockstor` is experimental and must be asked for
explicitly. Any value present but not one of the two strings fails the render,
empty ones included: `default` would map "", false or 0 to linstor, and on a
blockstor cluster that switches the control plane back. A null is the one
spelling the template cannot see, because Helm removes a key set to null
before rendering, so it reads as absent.
*/ -}}
{{- define "cozystack.platform.storage.backend" -}}
{{- $backend := "linstor" -}}
{{- if hasKey .Values "storage" -}}
{{- if not (kindIs "map" .Values.storage) -}}
{{- fail (printf "storage must be a map with a backend key, got %v" .Values.storage) -}}
{{- end -}}
{{- if hasKey .Values.storage "backend" -}}
{{- $backend = .Values.storage.backend -}}
{{- end -}}
{{- end -}}
{{- if not (and (kindIs "string" $backend) (has $backend (list "linstor" "blockstor"))) -}}
{{- fail (printf "storage.backend must be \"linstor\" or \"blockstor\", got %#v" $backend) -}}
{{- end -}}
{{- $backend -}}
{{- end -}}

{{- /*
Whether the LINSTOR API consumers outside the linstor package are told the
blockstor backend, and so follow the LinstorCluster to blockstor-apiserver:
backend blockstor once blockstorMigration is cleared, the same step in which
piraeus-operator repoints linstor-csi there. Until then LINSTOR's state is the
one CSI acts on, while blockstor-apiserver serves nothing (hold, before the
converted manifests are in) or Resources it has not adopted yet, with no
volume state. linstor-scheduler reads a replica's disk state from the first
volume of every Resource of a pod's volume, and on a Resource without volumes
it panics rather than answering. Left on the stopped linstor-controller, it
fails a scheduling attempt instead, the pod stays Pending and is retried, and
nothing is placed on what blockstor half knows.
*/ -}}
{{- define "cozystack.platform.storage.blockstorServesApi" -}}
{{- if and (eq (include "cozystack.platform.storage.backend" .) "blockstor") (not (include "cozystack.platform.storage.blockstorMigration" .)) }}true{{ end -}}
{{- end -}}

{{/*
The block Cilium takes its own addresses from on the kube-ovn variants, the
last /21 of the pod CIDR, which kube-ovn is told to exclude. Called with the
pod CIDR, "cozystack.platform.ciliumPool" emits the block as a CIDR for the
Cilium operator and "cozystack.platform.ciliumPoolRange" as a first..last range
for kube-ovn excludeIps.

The block has to sit inside the pod CIDR rather than next to it. Envoy reaches
Gateway API backends from the node's Ingress IP, and kube-ovn masquerades
host-originated traffic only when its source lies in one of its subnets.
Outside them the backend's reply is routed to the backend's own node and lost.
The end of the range is the part kube-ovn reaches last, since it hands out
free addresses in ascending order and reuses released ones only once the rest
are gone. A /21 cut into /29s serves 256 nodes, the most a /16 cluster CIDR
sliced into /24s ever allowed.
*/}}
{{- define "cozystack.platform.ciliumPoolBounds" -}}
{{- $cidr := toString . -}}
{{- if not (regexMatch "^[0-9]{1,3}(\\.[0-9]{1,3}){3}/[0-9]{1,2}$" $cidr) -}}
{{- fail (printf "networking.podCIDR %q is not an IPv4 CIDR" $cidr) -}}
{{- end -}}
{{- $parts := splitList "/" $cidr -}}
{{- $prefix := atoi (last $parts) -}}
{{- if gt $prefix 20 -}}
{{- fail (printf "networking.podCIDR %s is too small. The kube-ovn variants reserve its last /21 for Cilium, so it needs a prefix of /20 or shorter" $cidr) -}}
{{- end -}}
{{- $address := 0 -}}
{{- range splitList "." (first $parts) -}}
{{- $address = add (mul $address 256) (atoi .) -}}
{{- end -}}
{{- $size := 1 -}}
{{- range until (sub 32 $prefix | int) -}}
{{- $size = mul $size 2 -}}
{{- end -}}
{{- $first := add (sub $address (mod $address $size)) (sub $size 2048) -}}
{{- printf "%s %s" (include "cozystack.platform.ipv4" $first) (include "cozystack.platform.ipv4" (add $first 2047)) -}}
{{- end }}

{{- define "cozystack.platform.ipv4" -}}
{{- printf "%d.%d.%d.%d" (div . 16777216) (mod (div . 65536) 256) (mod (div . 256) 256) (mod . 256) -}}
{{- end }}

{{- define "cozystack.platform.isIPv4" -}}
{{- $octet := "(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])" -}}
{{- if regexMatch (printf "^(%s\\.){3}%s$" $octet $octet) . }}true{{ end -}}
{{- end }}

{{/*
"true" for an IPv6 address in RFC 4291 text form, without a zone or brackets:
at most one "::", groups of one to four hex digits, and an IPv4 address
allowed only at the very end, in place of the last two groups. Sprig has no
IP parser.
*/}}
{{- define "cozystack.platform.isIPv6" -}}
{{- $halves := splitList "::" . -}}
{{- $groups := list -}}
{{- range $halves -}}
{{- if . }}{{ $groups = concat $groups (splitList ":" .) }}{{ end -}}
{{- end -}}
{{- $ok := le (len $halves) 2 -}}
{{- $width := 0 -}}
{{- range $i, $group := $groups -}}
{{- if regexMatch "^[0-9A-Fa-f]{1,4}$" $group -}}
{{- $width = add $width 1 -}}
{{- else if and (eq $i (sub (len $groups) 1)) (not (hasSuffix "::" $)) (include "cozystack.platform.isIPv4" $group) -}}
{{- $width = add $width 2 -}}
{{- else -}}
{{- $ok = false -}}
{{- end -}}
{{- end -}}
{{- if eq (len $halves) 1 -}}
{{- $ok = and $ok (eq $width 8) -}}
{{- else -}}
{{- $ok = and $ok (le $width 7) -}}
{{- end -}}
{{- if $ok }}true{{ end -}}
{{- end }}

{{/*
cozyplane's egress values, as YAML, from a networking dict: the chart takes
the cluster's CIDRs and DNS address as values rather than discovering them.
clusterDNS follows the kubeadm convention, the service network's address plus
10, unless networking.clusterDNS says otherwise.
*/}}
{{- define "cozystack.platform.cozyplane.egress" -}}
{{- $net := . -}}
{{- if dig "encryption" "enabled" false $net -}}
{{- fail "networking.encryption.enabled is not supported on the cozyplane networking variant: it does not encrypt cross-node traffic" -}}
{{- end -}}
{{- /* Validated loudly: an empty podCIDR would silently drop the agent's
       masquerade and the controller's internal denies. */ -}}
{{- if not (and (dig "podCIDR" "" $net) (dig "serviceCIDR" "" $net)) -}}
{{- fail "networkingVariant cozyplane requires networking.podCIDR and networking.serviceCIDR" -}}
{{- end -}}
{{- $clusterDNS := dig "clusterDNS" "" $net -}}
{{- if not $clusterDNS -}}
{{- if not (regexMatch "^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])/(3[0-2]|[12]?[0-9])$" $net.serviceCIDR) -}}
{{- fail (printf "cannot derive networking.clusterDNS from serviceCIDR %q (not an IPv4 CIDR); set networking.clusterDNS explicitly" $net.serviceCIDR) -}}
{{- end -}}
{{- $parts := splitList "/" $net.serviceCIDR -}}
{{- $address := 0 -}}
{{- range splitList "." (first $parts) -}}
{{- $address = add (mul $address 256) (atoi .) -}}
{{- end -}}
{{- $size := 1 -}}
{{- range until (sub 32 (atoi (last $parts)) | int) -}}
{{- $size = mul $size 2 -}}
{{- end -}}
{{- if le $size 10 -}}
{{- fail (printf "serviceCIDR %s has no address 10 to derive networking.clusterDNS from; set networking.clusterDNS explicitly" $net.serviceCIDR) -}}
{{- end -}}
{{- $clusterDNS = include "cozystack.platform.ipv4" (add (sub $address (mod $address $size)) 10) -}}
{{- end -}}
{{- dict "clusterCIDR" $net.podCIDR "serviceCIDR" $net.serviceCIDR "clusterDNS" $clusterDNS | toYaml -}}
{{- end }}

{{- define "cozystack.platform.ciliumPool" -}}
{{- printf "%s/21" (first (splitList " " (include "cozystack.platform.ciliumPoolBounds" .))) -}}
{{- end }}

{{- define "cozystack.platform.ciliumPoolRange" -}}
{{- join ".." (splitList " " (include "cozystack.platform.ciliumPoolBounds" .)) -}}
{{- end }}

{{- /*
  Refuse to move cozystack-packages while Strimzi still serves v1beta2 and any
  Kafka lacks KRaft evidence. Strimzi 1.2 runs no ZooKeeper, and helm-controller
  replaces the kafka-operator CRDs before Helm runs that chart's pre-upgrade
  hooks, so this render is the last point before the new operator arrives on a
  variant without the migration hook. Once only v1 is served the guard is off:
  a NotReady tenant Kafka must not block every platform reconcile.
  Without the migration hook, also refuse while any Strimzi CRD still stores a
  version other than v1: the API server rejects the v1-only CRDs then, and
  the new kafka chart rejects the Kafka 3.x values migration 61 rewrites.
  With the hook, migration 61 narrows the stored versions inside this same
  upgrade, after this render, so the check would block its own fix.

  The evidence matches migration 61: no ZooKeeper section, a metadata version,
  and either the KRaft state, which Strimzi never leaves, or, once the v1
  conversion has deleted that state, Ready=True or the annotation migration 61
  records on every Kafka it accepts. Without the state Ready is required
  because Strimzi keeps the previous metadata version on a failed reconcile.
*/ -}}
{{- define "cozystack.platform.kafkaKRaftGuard" -}}
{{- if not .Values.migrations.enabled -}}
{{- /* STRIMZI_CRDS of migration 61. */ -}}
{{- range $name := list "kafkas.kafka.strimzi.io" "kafkanodepools.kafka.strimzi.io" "kafkaconnects.kafka.strimzi.io" "kafkaconnectors.kafka.strimzi.io" "kafkabridges.kafka.strimzi.io" "kafkamirrormaker2s.kafka.strimzi.io" "kafkarebalances.kafka.strimzi.io" "kafkatopics.kafka.strimzi.io" "kafkausers.kafka.strimzi.io" "strimzipodsets.core.strimzi.io" -}}
{{- range (dig "status" "storedVersions" list (lookup "apiextensions.k8s.io/v1" "CustomResourceDefinition" "" $name)) -}}
{{- if ne (printf "%v" .) "v1" -}}
{{- fail (printf "Strimzi still stores %v for %s, and the Strimzi 1.2 CRDs drop it. This platform variant runs no migration hook: run /migrations/61 from this release's platform-migrations image with cluster-admin credentials before upgrading." . $name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $crd := lookup "apiextensions.k8s.io/v1" "CustomResourceDefinition" "" "kafkas.kafka.strimzi.io" -}}
{{- if $crd -}}
{{- $served := list -}}
{{- range (dig "spec" "versions" list $crd) -}}
{{- if and (kindIs "map" .) .served -}}
{{- $served = append $served .name -}}
{{- end -}}
{{- end -}}
{{- if has "v1beta2" $served -}}
{{- $kafkas := lookup "kafka.strimzi.io/v1beta2" "Kafka" "" "" -}}
{{- if not (and (kindIs "map" $kafkas) (kindIs "slice" (get $kafkas "items"))) -}}
{{- fail "Cannot read the Strimzi Kafka list; refusing to upgrade the platform without checking every Kafka for KRaft" -}}
{{- end -}}
{{- $unproven := list -}}
{{- range (get $kafkas "items") -}}
{{- $meta := dig "metadata" dict . -}}
{{- $id := printf "%v/%v" (get $meta "namespace") (get $meta "name") -}}
{{- $release := dig "annotations" "meta.helm.sh/release-name" "" $meta -}}
{{- if $release -}}
{{- $id = printf "%s (Helm release: %v/%v)" $id (get $meta "namespace") $release -}}
{{- end -}}
{{- $status := get . "status" -}}
{{- $reason := "" -}}
{{- if dig "spec" "zookeeper" nil . -}}
{{- $reason = "ZooKeeper section in spec" -}}
{{- else if not (kindIs "map" $status) -}}
{{- $reason = "no status" -}}
{{- else -}}
{{- $state := get $status "kafkaMetadataState" -}}
{{- $hasState := and (hasKey $status "kafkaMetadataState") (not (kindIs "invalid" $state)) -}}
{{- $version := get $status "kafkaMetadataVersion" -}}
{{- if and $hasState (not (and (kindIs "string" $state) (eq $state "KRaft"))) -}}
{{- $reason = printf "metadata state %v" $state -}}
{{- else if not (and (kindIs "string" $version) (ne $version "")) -}}
{{- $reason = "no kafkaMetadataVersion" -}}
{{- else if not $hasState -}}
{{- $ready := false -}}
{{- $conditions := get $status "conditions" -}}
{{- range (kindIs "slice" $conditions | ternary $conditions list) -}}
{{- if and (kindIs "map" .) (eq (printf "%v" .type) "Ready") (eq (printf "%v" .status) "True") -}}
{{- $ready = true -}}
{{- end -}}
{{- end -}}
{{- $verified := dig "annotations" "cozystack.io/kraft-verified" "" $meta -}}
{{- if not (or $ready (and (kindIs "string" $verified) (ne $verified ""))) -}}
{{- $reason = "not Ready" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $reason -}}
{{- $unproven = append $unproven (printf "%s: %s" $id $reason) -}}
{{- end -}}
{{- end -}}
{{- if $unproven -}}
{{- fail (printf "KRaft is not confirmed for these Kafka clusters: %s. Strimzi 1.x cannot run ZooKeeper or an unfinished migration. Upgrade through Cozystack v1.7 and let each Kafka finish its KRaft migration and report Ready. A Kafka created after migration 61 stopped the Strimzi operators has no status until the upgrade finishes: delete that application and create it again afterwards. On platform variants without the migration hook, run /migrations/61 from this release's platform-migrations image before upgrading." (join "; " $unproven)) -}}
{{- end -}}
{{- /*
  Kafka 4.2/4.3 reject these topic configs that Kafka 3.x accepted, and the
  new kafka chart refuses to render them, which would leave that application
  on its pre-upgrade spec; a broker whose log holds a segment.bytes below the
  floor does not start. The same limits are in
  packages/apps/kafka/templates/topics.yaml,
  packages/core/platform/images/migrations/migrations/61 and
  packages/system/backupstrategy-controller/files/kafka-backup.sh.
  Application values live in the HelmRelease, so this does not depend on the
  aggregated apps API being available.
*/ -}}
{{- $segmentBytesMin := 1048576 -}}
{{- $releases := lookup "helm.toolkit.fluxcd.io/v2" "HelmRelease" "" "" -}}
{{- $removed := list -}}
{{- range (and (kindIs "map" $releases) (kindIs "slice" (get $releases "items")) | ternary (get $releases "items") list) -}}
{{- $meta := dig "metadata" dict . -}}
{{- if eq (dig "labels" "apps.cozystack.io/application.kind" "" $meta) "Kafka" -}}
{{- $app := printf "%v/%v" (get $meta "namespace") (dig "labels" "apps.cozystack.io/application.name" (get $meta "name") $meta) -}}
{{- $topics := dig "spec" "values" "topics" list . -}}
{{- range (kindIs "slice" $topics | ternary $topics list) -}}
{{- if kindIs "map" . -}}
{{- $config := get . "config" -}}
{{- $topic := get . "name" -}}
{{- range $key := list "message.downconversion.enable" "message.format.version" "message.timestamp.difference.max.ms" -}}
{{- if and (kindIs "map" $config) (hasKey $config $key) -}}
{{- $removed = append $removed (printf "%s: topic %v sets %s" $app $topic $key) -}}
{{- end -}}
{{- end -}}
{{- $segmentBytes := and (kindIs "map" $config) (get $config "segment.bytes") -}}
{{- if or (kindIs "float64" $segmentBytes) (kindIs "int64" $segmentBytes) (kindIs "int" $segmentBytes) -}}
{{- $segmentBytes = printf "%d" (int64 $segmentBytes) -}}
{{- end -}}
{{- /*
  Kafka trims characters up to U+0020 and reads the rest with
  Integer.parseInt: a sign is allowed and leading zeros are decimal, where
  int64 would read them as octal. The digits are compared as text, so a
  string too long for int64 is not misread either.
*/ -}}
{{- $integer := `^[\x00-\x20]*(?:\+|(-))?0*([0-9]+)[\x00-\x20]*$` -}}
{{- if and (kindIs "string" $segmentBytes) (regexMatch $integer $segmentBytes) -}}
{{- $value := regexReplaceAll $integer $segmentBytes "${1}${2}" -}}
{{- $min := toString $segmentBytesMin -}}
{{- if or (hasPrefix "-" $value) (lt (len $value) (len $min)) (and (eq (len $value) (len $min)) (lt $value $min)) -}}
{{- $removed = append $removed (printf "%s: topic %v sets segment.bytes=%s, below the Kafka 4 minimum of %d" $app $topic $value $segmentBytesMin) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $removed -}}
{{- fail (printf "Kafka 4 rejects topic configs these Kafka applications still set: %s. Remove the configs Kafka 4 removed and raise segment.bytes to the minimum in the topics' config before upgrading the platform." (join "; " $removed)) -}}
{{- end -}}
{{- else if not (has "v1" $served) -}}
{{- fail (printf "kafkas.kafka.strimzi.io serves neither v1beta2 nor v1 (served: %v); refusing to upgrade the platform without checking Kafka for KRaft" $served) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- /*
  Without the migration hook nothing moves a tenant cluster or pool off v1.31,
  which the charts of this release refuse. Releases are matched the way the
  migration that moves them matches them.
*/ -}}
{{- define "cozystack.platform.kubernetesV131Guard" -}}
{{- if not .Values.migrations.enabled -}}
{{- $releases := lookup "helm.toolkit.fluxcd.io/v2" "HelmRelease" "" "" -}}
{{- $stale := list -}}
{{- range (and (kindIs "map" $releases) (kindIs "slice" (get $releases "items")) | ternary (get $releases "items") list) -}}
{{- $meta := dig "metadata" dict . -}}
{{- $kind := has (dig "labels" "apps.cozystack.io/application.kind" "" $meta) (list "Kubernetes" "KubernetesNodes") -}}
{{- $chartRef := has (dig "spec" "chartRef" "name" "" .) (list "cozystack-kubernetes-application-kubevirt-kubernetes" "cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes") -}}
{{- $chart := has (dig "spec" "chart" "spec" "chart" "" .) (list "kubernetes" "kubernetes-nodes") -}}
{{- $values := dig "spec" "values" dict . -}}
{{- if and (or $kind $chartRef $chart) (kindIs "map" $values) (eq (printf "%v" (get $values "version")) "v1.31") -}}
{{- $stale = append $stale (printf "%v/%v" (get $meta "namespace") (get $meta "name")) -}}
{{- end -}}
{{- end -}}
{{- if $stale -}}
{{- fail (printf "Tenant Kubernetes v1.31 is no longer offered, and these HelmReleases are still on it: %s. This platform variant runs no migration hook to move them, so the platform does not upgrade until each is raised to v1.32, every cluster before its pools." (join ", " $stale)) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Prints "true" when the cozystack.gpu-operator package is enabled: listed in
bundles.enabledPackages and not in bundles.disabledPackages, which wins.
*/}}
{{- define "cozystack.platform.gpu.operatorEnabled" -}}
{{- $name := "cozystack.gpu-operator" -}}
{{- if and (has $name (default (list) .Values.bundles.enabledPackages)) (not (has $name (default (list) .Values.bundles.disabledPackages))) -}}
true
{{- end -}}
{{- end }}

{{/*
Prints "true" when gpu-operator serves GPUs to VirtualMachines: the iaas
bundle emits it and its variant is default or vgpu. The container variant
serves GPUs to pods only, which no GPUClass describes.
*/}}
{{- define "cozystack.platform.gpu.vmEnabled" -}}
{{- $bundles := .Values.bundles -}}
{{- $iaas := and $bundles.system.enabled $bundles.iaas.enabled (has $bundles.system.variant (list "isp-full" "isp-full-generic")) -}}
{{- $enabled := and $iaas (eq (include "cozystack.platform.gpu.operatorEnabled" .) "true") -}}
{{- if and $enabled (has ($bundles.iaas.gpuOperatorVariant | default "default") (list "default" "vgpu")) -}}
true
{{- end -}}
{{- end }}

{{/*
Validated gpu.resourceNames, as YAML. The controller takes the list as one
comma-separated flag, so a name carrying a comma would arrive as two names.
*/}}
{{- define "cozystack.platform.gpu.resourceNames" -}}
{{- /* default would also turn false, 0, "" and {} into an empty list. */ -}}
{{- $names := (.Values.gpu | default dict).resourceNames -}}
{{- if kindIs "invalid" $names -}}
{{- $names = list -}}
{{- end -}}
{{- if not (kindIs "slice" $names) -}}
{{- fail (printf "gpu.resourceNames must be a list of resource names, got %v" $names) -}}
{{- end -}}
{{- range $names -}}
{{- if not (kindIs "string" .) -}}
{{- fail (printf "gpu.resourceNames must be a list of resource names, got %v" .) -}}
{{- end -}}
{{- if contains "," . -}}
{{- fail (printf "gpu.resourceNames entry %q contains a comma; the list travels comma-joined and the name would be split" .) -}}
{{- end -}}
{{- /* Kubernetes treats a name without a domain, or one containing
       kubernetes.io/, as a native resource such as memory. */ -}}
{{- if or (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?/[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$" .)) (contains "kubernetes.io/" .) -}}
{{- fail (printf "gpu.resourceNames entry %q is not an extended resource name, such as nvidia.com/gpu" .) -}}
{{- end -}}
{{- end -}}
{{- toYaml $names -}}
{{- end }}
