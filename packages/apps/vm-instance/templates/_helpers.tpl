{{/*
Expand the name of the chart.
*/}}
{{- define "virtual-machine.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "virtual-machine.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "virtual-machine.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "virtual-machine.labels" -}}
helm.sh/chart: {{ include "virtual-machine.chart" . }}
{{ include "virtual-machine.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "virtual-machine.selectorLabels" -}}
app.kubernetes.io/name: {{ include "virtual-machine.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Generate a stable UUID for cloud-init re-initialization upon upgrade.
*/}}
{{- define "virtual-machine.stableUuid" -}}
{{- $source := printf "%s-%s-%s" .Release.Namespace (include "virtual-machine.fullname" .) .Values.cloudInitSeed }}
{{- $hash := sha256sum $source }}
{{- $uuid := printf "%s-%s-4%s-9%s-%s" (substr 0 8 $hash) (substr 8 12 $hash) (substr 13 16 $hash) (substr 17 20 $hash) (substr 20 32 $hash) }}
{{- if eq .Values.cloudInitSeed "" }}
  {{- /*  Try to save previous uuid to not trigger full cloud-init again if user decided to remove the seed. */}}
  {{- $vmResource := lookup "kubevirt.io/v1" "VirtualMachine" .Release.Namespace (include "virtual-machine.fullname" .) -}}
  {{- if $vmResource }}
    {{- $existingUuid := $vmResource | dig "spec" "template" "spec" "domain" "firmware" "uuid" "" }}
    {{- if $existingUuid }}
      {{- $uuid = $existingUuid }}
    {{- end }}
  {{- end }}
{{- end }}
{{- $uuid }}
{{- end }}

{{/*
Hostname of the guest: `hostname` from the values, or the name of the VMInstance.

A VM that exists without a hostname keeps none unless the values set one: a
hostname added to a running VM sets RestartRequired, and KubeVirt then applies no
change of CPU or memory until the restart.
*/}}
{{- define "virtual-machine.hostname" -}}
{{- $vm := lookup "kubevirt.io/v1" "VirtualMachine" .Release.Namespace (include "virtual-machine.fullname" .) -}}
{{- if .Values.hostname -}}
{{-   .Values.hostname -}}
{{- else if or (not $vm) (dig "spec" "template" "spec" "hostname" "" ($vm | default dict)) -}}
{{-   .Release.Name | trimPrefix "vm-instance-" -}}
{{- end -}}
{{- end }}

{{/*
Domain resources (cpu, memory) as a JSON object.
Used in vm.yaml for rendering and in the update hook for merge patches.

cpu and sockets are schema-typed as quantities but land in domain.cpu.cores
and domain.cpu.sockets, which KubeVirt declares as uint32. Casting 500m to an
integer yields 0, and KubeVirt boots a zero core count as one core, so only a
whole count within uint32 gets past this point. The raw spelling is decoded
as YAML, so +2, 2.0 or 1e1 pass as the integers they decode to; a leading
zero is refused outright, because YAML decodes 010 as octal 8. Presence
rather than truth, so that a 0 is refused instead of read as unset. Memory
stays a quantity, which KubeVirt accepts as such, but KubeVirt v1.9.0
admission refuses a non-zero amount below 1M
(validateMemoryRequestsNegativeOrNull in
pkg/virt-api/webhooks/validating-webhook/admitters/vmi-create-admitter.go),
and a zero or negative amount sizes nothing, so the render refuses both.

A number the operator left unquoted reaches the chart already decoded, and
its spelling is gone, so the error labels it as read rather than written. The
schema admits a number only as an integer, so it prints as whole digits,
never in the exponent form a large float64 takes under %v.
*/}}
{{- define "virtual-machine.resourceAsWritten" -}}
{{- if kindIs "string" . -}}
  {{- . -}}
{{- else -}}
  {{- printf "read as %.0f" (float64 .) -}}
{{- end -}}
{{- end -}}

{{- define "virtual-machine.domainResources" -}}
{{- $resources := .Values.resources | default dict -}}
{{- $counts := dict -}}
{{- range $field := list "cpu" "sockets" -}}
  {{- $value := index $resources $field -}}
  {{- if not (kindIs "invalid" $value) -}}
    {{- $raw := printf "%v" $value -}}
    {{- $count := (printf "v: %s" $raw | fromYaml).v -}}
    {{- $isNumber := or (kindIs "int" $count) (kindIs "int64" $count) (kindIs "float64" $count) -}}
    {{- $whole := and $isNumber (gt (float64 $count) 0.0) (le (float64 $count) 4294967295.0) (eq (floor $count) (float64 $count)) -}}
    {{- if or (not $whole) (regexMatch "^\\+?0[0-9]" $raw) -}}
      {{- fail (printf "resources.%s (%s) must be a positive whole number, such as 2. It becomes the VM's domain.cpu.%s, which KubeVirt declares as an unsigned integer, so a millicore or other unit-suffixed, fractional, zero, negative, out-of-range or leading-zero quantity cannot size the guest. Set a whole number, or remove the field." $field (include "virtual-machine.resourceAsWritten" $value) (ternary "cores" "sockets" (eq $field "cpu"))) -}}
    {{- end -}}
    {{- $_ := set $counts $field ($count | int64) -}}
  {{- end -}}
{{- end -}}
{{- $memory := index $resources "memory" -}}
{{- if not (kindIs "invalid" $memory) -}}
  {{- if lt (include "cozy-lib.resources.toFloat" $memory | float64) 1e6 -}}
    {{- fail (printf "resources.memory (%s) must be at least 1M, such as 8Gi. KubeVirt refuses a non-zero amount below 1M, and a zero or negative amount sizes nothing. Set a larger amount, or remove the field." (include "virtual-machine.resourceAsWritten" $memory)) -}}
  {{- end -}}
{{- end -}}
{{- $result := dict -}}
{{- if or .Values.cpuModel (and $counts.cpu $counts.sockets) -}}
  {{- $cpu := dict -}}
  {{- if and $counts.cpu $counts.sockets -}}
    {{- $_ := set $cpu "cores" $counts.cpu -}}
    {{- $_ := set $cpu "sockets" $counts.sockets -}}
  {{- end -}}
  {{- if .Values.cpuModel -}}
    {{- $_ := set $cpu "model" .Values.cpuModel -}}
  {{- end -}}
  {{- $_ := set $result "cpu" $cpu -}}
{{- end -}}
{{- with $memory -}}
  {{- $_ := set $result "resources" (dict "requests" (dict "memory" .)) -}}
{{- end -}}
{{- $result | toJson -}}
{{- end -}}

{{/*
Instance type actually rendered into the VM spec, empty when the VM is sized by
explicit resources instead.

KubeVirt v1.9.0 refuses a VirtualMachine that carries an instancetype matcher
together with explicit domain sizing, and the two halves of that rule are not
the same shape. validateCPU in pkg/instancetype/apply/cpu.go conflicts on
domain.cpu.cores and domain.cpu.sockets only when they are non-zero;
validateMemory in memory.go conflicts on domain.resources.requests.memory
whenever the key is present, zero included. A resources block that supplies
all three therefore replaces the matcher, the same way the kubernetes-nodes
chart already sizes its worker VMs.

Everything below is decided from what domainResources actually emitted, never
from which keys the user set. The two readings differ, and only the first one
is the question KubeVirt asks. domainResources needs cpu and sockets together
before it writes domain.cpu, so a whole resources.cpu on its own emits nothing
and conflicts with nothing; those releases render today and must keep
rendering. Reading the emitted values also survives a resources block the
user nulls outright, which Helm coalescing turns into a nil .Values.resources
that a raw field read would dereference. cpuModel writes domain.cpu.model,
which conflicts only when the instance type declares a model of its own, so
it is deliberately not among the three fields read back here.

A block that emits some sizing but not all of it has no safe reading next to an
instance type: dropping the matcher would size the VM from fields the user
never finished, and keeping it either loses to the webhook or silently discards
what was typed. Stop the render and name both sides instead.
*/}}
{{- define "virtual-machine.effectiveInstanceType" -}}
{{- $domain := include "virtual-machine.domainResources" . | fromJson -}}
{{- $sized := list -}}
{{- $unsized := list -}}
{{- if dig "cpu" "cores" nil $domain -}}
  {{- $sized = append $sized "resources.cpu" -}}
{{- else -}}
  {{- $unsized = append $unsized "resources.cpu" -}}
{{- end -}}
{{- if dig "cpu" "sockets" nil $domain -}}
  {{- $sized = append $sized "resources.sockets" -}}
{{- else -}}
  {{- $unsized = append $unsized "resources.sockets" -}}
{{- end -}}
{{- if dig "resources" "requests" "memory" nil $domain -}}
  {{- $sized = append $sized "resources.memory" -}}
{{- else -}}
  {{- $unsized = append $unsized "resources.memory" -}}
{{- end -}}
{{- if empty $unsized -}}
  {{- /* Sized by resources, so no matcher is rendered and nothing conflicts. */ -}}
{{- else if and $sized .Values.instanceType -}}
  {{- fail (printf "instanceType %q cannot be combined with a resources block that sizes the VM only in part. Sizing came from %s, but not from %s. resources.cpu and resources.sockets size the VM only when both are set to whole numbers. KubeVirt rejects a VirtualMachine that carries an instancetype matcher together with explicit domain cpu or memory, so either give resources.cpu, resources.sockets and resources.memory values that all size the VM, or clear %s and let the instance type size it." .Values.instanceType (join ", " $sized) (join ", " $unsized) (join ", " $sized)) -}}
{{- else -}}
  {{- /* An explicit instanceType: null survives the merge as a nil, which Go
         renders as the truthy literal <no value>: a name no lookup matches. */ -}}
  {{- .Values.instanceType | default "" -}}
{{- end -}}
{{- end -}}

{{/*
Node Affinity for Windows VMs
*/}}
{{- define "virtual-machine.nodeAffinity" -}}
{{- if .Values._cluster.scheduling -}}
{{- $dedicatedNodesForWindowsVMs := get .Values._cluster.scheduling "dedicatedNodesForWindowsVMs" -}}
{{- if eq $dedicatedNodesForWindowsVMs "true" -}}
{{- $isWindows := hasPrefix "windows" (toString .Values.instanceProfile) -}}
affinity:
  nodeAffinity:
    {{- if $isWindows }}
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
      - matchExpressions:
        - key: scheduling.cozystack.io/vm-windows
          operator: In
          values:
          - "true"
    {{- else }}
    preferredDuringSchedulingIgnoredDuringExecution:
    - weight: 100
      preference:
        matchExpressions:
        - key: scheduling.cozystack.io/vm-windows
          operator: NotIn
          values:
          - "true"
    {{- end }}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The identity a backup restore pinned on the PortClaim of the VM's pod
interface. Call as (list $ <primary interface>). A restore recreates the claim with the recorded
address and MAC in spec and marks it with the annotation
sdn.cozystack.io/address-origin: restored. The values never named that
address, so the chart renders the claim's spec back instead of reading it as
a pinned address being dropped; a claim without the mark is the user's pin
and stays guarded. Returns JSON: {} for a claim that is missing, unmarked or
in another VPC, otherwise {"ip": ..., "mac": ...} with what its spec holds.
*/}}
{{- define "virtual-machine.restoredPortClaim" -}}
{{- $root := index . 0 -}}
{{- $net := index . 1 -}}
{{- $claimName := include "virtual-machine.fullname" $root -}}
{{- $out := dict -}}
{{- if $root.Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/VPC" -}}
  {{- $claim := lookup "sdn.cozystack.io/v1alpha1" "PortClaim" $root.Release.Namespace $claimName | default dict -}}
  {{- if and (eq (dig "metadata" "annotations" "sdn.cozystack.io/address-origin" "" $claim) "restored") (eq (dig "spec" "vpcRef" "name" "" $claim) (printf "virtualprivatecloud-%s" $net.name)) -}}
    {{- with dig "spec" "ip" "" $claim }}{{ $_ := set $out "ip" . }}{{ end -}}
    {{- with dig "spec" "mac" "" $claim }}{{ $_ := set $out "mac" . }}{{ end -}}
  {{- end -}}
{{- end -}}
{{- toJson $out -}}
{{- end }}

{{/*
Parse an IP address the way cozyplane's API server does for PortClaim.spec.ip,
which accepts only what Go's net.ParseIP reads and net.IP.String writes back
unchanged. Returns JSON: {} when the string is no IP address, otherwise
{"family": 4|6, "canonical": "<the form cozyplane accepts>"}. IPv6 is
canonical per RFC 5952: lower-case, no leading zeros, the longest run of two
or more zero groups (the first on a tie) shortened to "::"; an IPv4-mapped
address is written as plain IPv4.
*/}}
{{- define "virtual-machine.parseIP" -}}
{{- $s := toString . -}}
{{- $octet := "(25[0-5]|2[0-4][0-9]|1[0-9][0-9]|[1-9]?[0-9])" -}}
{{- $v4 := printf "%s(\\.%s){3}" $octet $octet -}}
{{- if regexMatch (printf "^[0-9A-Fa-f:]*:%s$" $v4) $s -}}
  {{- /* An IPv6 address may end in dotted IPv4: rewrite it as two groups. */ -}}
  {{- $dotted := regexFind (printf "%s$" $v4) $s -}}
  {{- $b := splitList "." $dotted -}}
  {{- $s = printf "%s%x:%x" (trimSuffix $dotted $s) (add (mul (atoi (index $b 0)) 256) (atoi (index $b 1))) (add (mul (atoi (index $b 2)) 256) (atoi (index $b 3))) -}}
{{- end -}}
{{- $out := dict -}}
{{- if regexMatch (printf "^%s$" $v4) $s -}}
  {{- $out = dict "family" 4 "canonical" $s -}}
{{- else if and (contains ":" $s) (regexMatch "^[0-9A-Fa-f:]+$" $s) -}}
  {{- $valid := true -}}
  {{- $groups := list -}}
  {{- $halves := splitList "::" $s -}}
  {{- if eq (len $halves) 1 -}}
    {{- $groups = splitList ":" $s -}}
    {{- if ne (len $groups) 8 }}{{ $valid = false }}{{ end -}}
  {{- else if eq (len $halves) 2 -}}
    {{- $head := ternary (list) (splitList ":" (index $halves 0)) (eq (index $halves 0) "") -}}
    {{- $tail := ternary (list) (splitList ":" (index $halves 1)) (eq (index $halves 1) "") -}}
    {{- $fill := sub 8 (add (len $head) (len $tail)) -}}
    {{- if lt $fill 1 -}}
      {{- $valid = false -}}
    {{- else -}}
      {{- $groups = $head -}}
      {{- range until (int $fill) }}{{ $groups = append $groups "0" }}{{ end -}}
      {{- $groups = concat $groups $tail -}}
    {{- end -}}
  {{- else -}}
    {{- $valid = false -}}
  {{- end -}}
  {{- $norm := list -}}
  {{- range $groups -}}
    {{- if not (regexMatch "^[0-9A-Fa-f]{1,4}$" .) }}{{ $valid = false }}{{ end -}}
    {{- $norm = append $norm (regexReplaceAll "^0+" (lower .) "" | default "0") -}}
  {{- end -}}
  {{- if $valid -}}
    {{- if and (eq (join ":" (slice $norm 0 5)) "0:0:0:0:0") (eq (index $norm 5) "ffff") -}}
      {{- $hi := int64 (printf "0x%s" (index $norm 6)) -}}
      {{- $lo := int64 (printf "0x%s" (index $norm 7)) -}}
      {{- $out = dict "family" 4 "canonical" (printf "%d.%d.%d.%d" (div $hi 256) (mod $hi 256) (div $lo 256) (mod $lo 256)) -}}
    {{- else -}}
      {{- $bestStart := -1 -}}
      {{- $bestLen := 0 -}}
      {{- $runStart := -1 -}}
      {{- range $i, $g := $norm -}}
        {{- if eq $g "0" -}}
          {{- if lt $runStart 0 }}{{ $runStart = $i }}{{ end -}}
          {{- $runLen := int (add (sub $i $runStart) 1) -}}
          {{- if and (ge $runLen 2) (gt $runLen $bestLen) -}}
            {{- $bestStart = $runStart -}}
            {{- $bestLen = $runLen -}}
          {{- end -}}
        {{- else -}}
          {{- $runStart = -1 -}}
        {{- end -}}
      {{- end -}}
      {{- $canonical := join ":" $norm -}}
      {{- if ge $bestStart 0 -}}
        {{- $canonical = printf "%s::%s" (join ":" (slice $norm 0 $bestStart)) (join ":" (slice $norm (int (add $bestStart $bestLen)) 8)) -}}
      {{- end -}}
      {{- $out = dict "family" 6 "canonical" $canonical -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $out | toJson -}}
{{- end }}

{{/*
The PortClaims of the VM's secondary interfaces, as JSON keyed by VPC name:
{"virtualprivatecloud-<network>": {"name": ..., "spec": ...}}. cozyplane binds
a secondary claim by its spec.vpcRef, so the chart finds its claims by that
and by the release label, never by the name, so a claim keeps the name it was
created with whatever names this chart gives new ones; see
virtual-machine.claimName for those. "spec" is the live claim's spec, absent
for a new one, and "restored" says a backup restore recreated it.

Each additional interface in the values gets an entry. So does a VPC the
running VirtualMachineInstance still has an interface in after it left the
values: removing an interface changes the VM's template, which takes effect at the
VM's restart, and until then the launcher pod, and the target pod of a live
migration, still name that claim. Its entry carries "keep": true and the
instance's UID, and the claim is rendered back as it is, owned by that
instance, so it is collected when the instance is gone.
*/}}
{{- define "virtual-machine.secondaryClaims" -}}
{{- $vm := include "virtual-machine.fullname" . -}}
{{- $out := dict -}}
{{- $existing := dict -}}
{{- if .Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/VPC" -}}
{{-   $claims := lookup "sdn.cozystack.io/v1alpha1" "PortClaim" .Release.Namespace "" | default dict -}}
{{-   range $c := ($claims.items | default list) -}}
{{-     if and (eq (dig "metadata" "labels" "app.kubernetes.io/instance" "" $c) $.Release.Name) (ne $c.metadata.name $vm) (not (dig "spec" "parentRef" "" $c)) -}}
{{-       $vpc := dig "spec" "vpcRef" "name" "" $c -}}
{{-       if and $vpc (not (hasKey $existing $vpc)) -}}
{{-         $restored := eq (dig "metadata" "annotations" "sdn.cozystack.io/address-origin" "" $c) "restored" -}}
{{-         $_ := set $existing $vpc (dict "name" $c.metadata.name "spec" $c.spec "status" ($c.status | default dict) "restored" $restored) -}}
{{-       end -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- range $net := ((include "virtual-machine.interfaces" . | fromJson).additional | default list) -}}
{{-   $vpc := printf "virtualprivatecloud-%s" $net.name -}}
{{-   $_ := set $out $vpc (get $existing $vpc | default (dict "name" (include "virtual-machine.claimName" (list $vm $net.name)))) -}}
{{- end -}}
{{- $vmi := lookup "kubevirt.io/v1" "VirtualMachineInstance" .Release.Namespace $vm | default dict -}}
{{- range $n := (dig "spec" "networks" (list) $vmi) -}}
{{-   $ref := dig "multus" "networkName" "" $n -}}
{{-   $vpc := last (splitList "/" $ref) -}}
{{-   if and $ref (hasKey $existing $vpc) (not (hasKey $out $vpc)) -}}
{{-     $_ := set $out $vpc (merge (dict "keep" true "instanceUID" $vmi.metadata.uid) (get $existing $vpc)) -}}
{{-   end -}}
{{- end -}}
{{- $out | toJson -}}
{{- end }}

{{/*
Refuse an address requested for a VPC interface or a secondary address that
cozyplane's API server would refuse, or that is of the other family than the
range the VPC allocates from. Call as (list $ <field path> <ip> <network>);
renders nothing.
*/}}
{{- define "virtual-machine.checkAddress" -}}
{{- $root := index . 0 -}}
{{- $field := index . 1 -}}
{{- $ip := index . 2 -}}
{{- $network := index . 3 -}}
{{- $parsed := include "virtual-machine.parseIP" $ip | fromJson -}}
{{- if not $parsed.canonical -}}
  {{- fail (printf "%s (%s) must be an IPv4 or IPv6 address, such as 10.0.0.5 or fd00::5, with no prefix length" $field $ip) -}}
{{- end -}}
{{- if ne $parsed.canonical $ip -}}
  {{- fail (printf "%s (%s) must be written in canonical form, as %s" $field $ip $parsed.canonical) -}}
{{- end -}}
{{- $vpc := lookup "sdn.cozystack.io/v1alpha1" "VPC" $root.Release.Namespace (printf "virtualprivatecloud-%s" $network) | default dict -}}
{{- with (dig "spec" "cidrs" (list) $vpc) -}}
  {{- $cidr := toString (first .) -}}
  {{- $vpcFamily := ternary 6 4 (contains ":" $cidr) -}}
  {{- if ne (int $parsed.family) $vpcFamily -}}
    {{- fail (printf "%s (%s) is an IPv%d address, but VirtualPrivateCloud %q gives interfaces IPv%d addresses, from its first range %s" $field $ip (int $parsed.family) $network $vpcFamily $cidr) -}}
  {{- end -}}
{{- end -}}
{{- end }}

{{/*
"true" when the values name the address a PortClaim already holds without
having requested it: the claim was created with no spec.ip, cozyplane gave
its interface an address, and the values now ask for that same address. The
claim keeps the address for as long as it exists, so the request is already
met, and since its spec cannot change, spec.ip stays unset. Call as
(list <live PortClaim or nil> <requested ip>).
*/}}
{{- define "virtual-machine.pinsHeldAddress" -}}
{{- $claim := index . 0 | default dict -}}
{{- $ip := toString (index . 1 | default "") -}}
{{- if and $ip (eq (dig "spec" "ip" "" $claim) "") (eq (dig "status" "ip" "" $claim) $ip) -}}
true
{{- end -}}
{{- end }}

{{/*
The PortClaims of the further addresses on one of the VM's interfaces, as JSON
keyed by address name: {"<address>": {"name": ..., "spec": ..., "status": ...}}.
Call as (list $ <interface claim name> <network>). A further address is a
claim whose parentRef names the interface's claim, labelled with the address
name. The chart finds it by those and not by its name, so a claim created
under an earlier naming keeps its name, and with it its address. A new one is
named <vm>.<network>.<address>, see virtual-machine.claimName. Every address
of the network gets an entry; "spec" and "status" are the live claim's, absent
for a new one.
*/}}
{{- define "virtual-machine.addressClaims" -}}
{{- $root := index . 0 -}}
{{- $parent := index . 1 -}}
{{- $net := index . 2 -}}
{{- $vm := include "virtual-machine.fullname" $root -}}
{{- $existing := dict -}}
{{- $claims := lookup "sdn.cozystack.io/v1alpha1" "PortClaim" $root.Release.Namespace "" | default dict -}}
{{- range $c := ($claims.items | default list) -}}
{{-   $name := dig "metadata" "labels" "vm-instance.cozystack.io/address" "" $c -}}
{{-   if and $name (eq (dig "metadata" "labels" "app.kubernetes.io/instance" "" $c) $root.Release.Name) (eq (dig "spec" "parentRef" "name" "" $c) $parent) -}}
{{-     $_ := set $existing $name (dict "name" $c.metadata.name "spec" $c.spec "status" ($c.status | default dict)) -}}
{{-   end -}}
{{- end -}}
{{- $out := dict -}}
{{- range $addr := ($net.extraAddresses | default list) -}}
{{-   $_ := set $out $addr.name (get $existing $addr.name | default (dict "name" (include "virtual-machine.claimName" (list $vm $net.name $addr.name)))) -}}
{{- end -}}
{{- $out | toJson -}}
{{- end }}

{{/*
The name of a new PortClaim beside the VM's own, from the VM's full name and
the parts that tell it apart, joined by dots: <vm>.<network> for an additional
interface, <vm>.<network>.<address> for a further address on an interface. An
EndpointAttachment names a claim, so the name is one a person can write. A dot cannot occur in the name of a VM, so no VM's own claim, which is
named after the VM, can equal it. cozyplane copies a claim's name into a label
on its Port, which holds 63 characters; a longer name falls back to the VM's
name, cut to fit, and a hash of the parts. Call as (list <vm> <part>...).
*/}}
{{- define "virtual-machine.claimName" -}}
{{- $name := join "." . -}}
{{- if gt (len $name) 63 -}}
{{- $name = printf "%s-%s" (index . 0 | trunc 52 | trimSuffix "-") (sha256sum $name | trunc 10) -}}
{{- end -}}
{{- $name -}}
{{- end }}

{{/*
Refuses a render that would move the VM's pod interface to another network.
cozyplane refuses any change to a claim's spec, so a changed network would
otherwise fail the upgrade later, as an immutable-spec error.
*/}}
{{- define "virtual-machine.primaryInterfaceGuard" -}}
{{- if .Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/VPC" -}}
{{- $primary := (include "virtual-machine.interfaces" . | fromJson).primary -}}
{{- $vmName := include "virtual-machine.fullname" . -}}
{{- $vpc := "" -}}
{{- if $primary.name }}{{ $vpc = printf "virtualprivatecloud-%s" $primary.name }}{{ end -}}
{{- $existing := lookup "sdn.cozystack.io/v1alpha1" "PortClaim" .Release.Namespace $vmName -}}
{{- if $existing -}}
{{- $pinned := dig "spec" "vpcRef" "name" "" $existing -}}
{{- if ne $pinned $vpc -}}
{{- $describe := dict "" "the default network" -}}
{{- if $pinned }}{{ $_ := set $describe $pinned (printf "network %s" (trimPrefix "virtualprivatecloud-" $pinned)) }}{{ end -}}
{{- if $vpc }}{{ $_ := set $describe $vpc (printf "network %s" $primary.name) }}{{ end -}}
{{- $hint := "Delete the VM instance and create it again with the new network; its disks are separate vm-disk applications and are kept" -}}
{{- fail (printf "the VM's pod interface cannot change network on the cozyplane networking variant: its PortClaim %s pins it to %s, and primaryInterface now asks for %s. %s" $vmName (index $describe $pinned) (index $describe $vpc) $hint) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
The labels of every PortClaim of the VM. The lineage webhook does not label
this kind, and an EndpointAttachment binds a claim only to the application
these labels name.
*/}}
{{- define "virtual-machine.claimLabels" -}}
{{ include "virtual-machine.labels" . }}
apps.cozystack.io/application.group: apps.cozystack.io
apps.cozystack.io/application.kind: VMInstance
apps.cozystack.io/application.name: {{ trimPrefix "vm-instance-" .Release.Name | quote }}
{{- end }}

{{/*
The MAC of one of the VM's interfaces in a VPC, as JSON: {"spec": <what the
interface's PortClaim carries in spec.mac, "" for none>, "known": <the MAC the
interface has or will have, "" while only cozyplane can tell>}. Call as
(list $ <claim name> <network> <true for the pod interface>).

cozyplane picks a MAC for a claim without spec.mac when a pod first binds it,
after the chart has rendered, and nothing renders the release again once the
VM is up. The network-data that adds further addresses matches the interface
by MAC, so a new claim asks for one the chart can compute: fixed for the
namespace, VM and network, locally administered. A claim that exists keeps the
spec it has, which cannot change, and its MAC is read from its status.

The pod interface of a VM that exists without a claim is the one case left to
cozyplane: the VM predates PortClaims, cozyplane binds its Port to the new
claim, and a MAC requested there would replace the one the running guest has.
*/}}
{{- define "virtual-machine.interfaceMAC" -}}
{{- $root := index . 0 -}}
{{- $claimName := index . 1 -}}
{{- $network := index . 2 -}}
{{- $podInterface := index . 3 -}}
{{- $vm := include "virtual-machine.fullname" $root -}}
{{- $out := dict "spec" "" "known" "" -}}
{{- $claim := lookup "sdn.cozystack.io/v1alpha1" "PortClaim" $root.Release.Namespace $claimName -}}
{{- if $claim -}}
{{-   $_ := set $out "spec" (dig "spec" "mac" "" $claim) -}}
{{-   $_ := set $out "known" (dig "status" "mac" "" $claim | default (dig "spec" "mac" "" $claim)) -}}
{{- else if not (and $podInterface (lookup "kubevirt.io/v1" "VirtualMachine" $root.Release.Namespace $vm)) -}}
{{-   $h := sha256sum (printf "%s/%s/%s" $root.Release.Namespace $vm $network) -}}
{{-   $mac := printf "02:%s:%s:%s:%s:%s" (substr 0 2 $h) (substr 2 4 $h) (substr 4 6 $h) (substr 6 8 $h) (substr 8 10 $h) -}}
{{-   $_ := set $out "spec" $mac -}}
{{-   $_ := set $out "known" $mac -}}
{{- end -}}
{{- $out | toJson -}}
{{- end }}

{{/*
The VM's interfaces as the templates read them, as JSON: {"primary": {...},
"additional": [...]}. Every interface is {"name", "ip", "extraAddresses",
"securityGroups"}, and the primary carries "routeTable" too. "name" is what
the interface attaches to, vpc.name or networkAttachment: KubeVirt names the
interface after it, and on the cozyplane variant it is the VirtualPrivateCloud.

Included first by every template that reads the interfaces, so that a release
whose values still carry a key the chart no longer reads reports that refusal
and no other: the platform's migration 73 moves a release's values only once it
sees "values this chart no longer reads" on it, which an older chart, one that
would drop the VM's network given the moved values, cannot say.
*/}}
{{- define "virtual-machine.interfaces" -}}
{{- $legacy := list -}}
{{- range $key := list "primaryNetwork" "networks" "subnets" "routeTable" -}}
{{-   if index $.Values $key }}{{ $legacy = append $legacy $key }}{{ end -}}
{{- end -}}
{{- with $legacy -}}
{{-   fail (printf "the release sets %s: values this chart no longer reads. The VM's pod interface is primaryInterface, with its VirtualPrivateCloud in primaryInterface.vpc.name and its route table in primaryInterface.vpc.routeTable; every further interface is an entry of additionalInterfaces, which names a VirtualPrivateCloud in vpc.name or a NetworkAttachmentDefinition in networkAttachment. The platform upgrade and a restore from a backup move the values of an existing VM by themselves; move any others by hand. Until they are moved the chart changes nothing" (join ", " .)) -}}
{{- end -}}
{{- $cozyplaneSDN := .Capabilities.APIVersions.Has "sdn.cozystack.io/v1alpha1/VPC" -}}
{{- $p := .Values.primaryInterface | default dict -}}
{{- if $p.networkAttachment -}}
{{-   fail "primaryInterface.networkAttachment is set, but the VM's pod interface attaches to the default network or to a VirtualPrivateCloud in primaryInterface.vpc.name: a NetworkAttachmentDefinition is an entry of additionalInterfaces" -}}
{{- end -}}
{{- $pvpc := $p.vpc | default dict -}}
{{- $primary := dict "name" ($pvpc.name | default "") "ip" ($p.ip | default "") "extraAddresses" ($p.extraAddresses | default list) "securityGroups" ($pvpc.securityGroups | default list) "routeTable" ($pvpc.routeTable | default "") -}}
{{- $additional := list -}}
{{- range $i, $e := (.Values.additionalInterfaces | default list) -}}
{{-   $vpc := $e.vpc | default dict -}}
{{-   if and $vpc.name $e.networkAttachment -}}
{{-     fail (printf "additionalInterfaces[%d] sets both vpc.name (%s) and networkAttachment (%s): an interface attaches to one of them" $i $vpc.name $e.networkAttachment) -}}
{{-   end -}}
{{-   if $vpc.routeTable -}}
{{-     fail (printf "additionalInterfaces[%d].vpc.routeTable is set, but cozyplane routes an additional interface by its VPC's default table: a route table can be chosen for the pod interface only, in primaryInterface.vpc.routeTable" $i) -}}
{{-   end -}}
{{-   if and $e.networkAttachment $cozyplaneSDN -}}
{{-     fail (printf "additionalInterfaces[%d].networkAttachment names a NetworkAttachmentDefinition, which the cozyplane networking variant does not attach: name a VirtualPrivateCloud in vpc.name" $i) -}}
{{-   end -}}
{{-   if and $vpc.name (not $cozyplaneSDN) -}}
{{-     fail (printf "additionalInterfaces[%d].vpc.name attaches the interface to a cozyplane VPC, but the cluster does not serve sdn.cozystack.io: it needs the cozyplane networking variant. On this cluster an additional interface names a NetworkAttachmentDefinition in networkAttachment" $i) -}}
{{-   end -}}
{{-   $additional = append $additional (dict "name" ($vpc.name | default $e.networkAttachment | default "") "ip" ($e.ip | default "") "extraAddresses" ($e.extraAddresses | default list) "securityGroups" ($vpc.securityGroups | default list)) -}}
{{- end -}}
{{- dict "primary" $primary "additional" $additional | toJson -}}
{{- end }}
