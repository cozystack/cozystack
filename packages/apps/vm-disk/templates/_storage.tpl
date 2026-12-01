{{/*
StorageClass CDI resolves an empty storageClass to for a kubevirt DataVolume:
the default virt class, else the Kubernetes default class. CDI breaks a tie
between several defaults by creation time; that is not reproduced, so a tie
resolves to nothing, and so does a render without a cluster.
*/}}
{{- define "vm-disk.defaultStorageClass" -}}
{{- $classes := (lookup "storage.k8s.io/v1" "StorageClass" "" "").items | default list -}}
{{- $resolved := "" -}}
{{- $found := false -}}
{{- range $annotation := list "storageclass.kubevirt.io/is-default-virt-class" "storageclass.kubernetes.io/is-default-class" -}}
  {{- if not $found -}}
    {{- $defaults := list -}}
    {{- range $classes -}}
      {{- if eq (dig "metadata" "annotations" $annotation "" . | toString) "true" -}}
        {{- $defaults = append $defaults .metadata.name -}}
      {{- end -}}
    {{- end -}}
    {{- if $defaults -}}
      {{- $found = true -}}
      {{- if eq (len $defaults) 1 -}}{{- $resolved = first $defaults -}}{{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $resolved -}}
{{- end -}}

{{/*
How linstor-csi reads a StorageClass, as JSON:
{"linstor": bool, "layers": [...], "remoteFromAnywhere": bool}. Takes the
StorageClass object, or an empty dict when there is none.

linstor-csi takes a parameter with or without its prefix and the key in any
case. The layer list defaults to DRBD over storage. allowRemoteVolumeAccess is
parsed with strconv.ParseBool and, when absent, allows remote access when the
layer list has a DRBD or NVMe layer; any other value is a list of rules, and a
rule naming no fromSame label allows access from anywhere.
*/}}
{{- define "vm-disk.linstorClass" -}}
{{- $remoteAccess := "" -}}
{{- $layerList := "drbd storage" -}}
{{- range $key, $value := dig "parameters" dict . -}}
  {{- $parts := splitn "/" 2 $key -}}
  {{- $name := $parts._0 -}}
  {{- if $parts._1 -}}
    {{- $name = ternary $parts._1 "" (eq $parts._0 "linstor.csi.linbit.com") -}}
  {{- end -}}
  {{- if eq (lower $name) "allowremotevolumeaccess" -}}{{- $remoteAccess = $value | toString -}}{{- end -}}
  {{- if eq (lower $name) "layerlist" -}}{{- $layerList = $value | toString -}}{{- end -}}
{{- end -}}
{{- $layers := splitList " " (lower $layerList) -}}
{{- $remoteFromAnywhere := or (has "drbd" $layers) (has "nvme" $layers) -}}
{{- if $remoteAccess -}}
  {{- $remoteFromAnywhere = has $remoteAccess (list "1" "t" "T" "TRUE" "true" "True") -}}
  {{- range fromYamlArray $remoteAccess -}}
    {{- if and (kindIs "map" .) (not (get . "fromSame")) -}}{{- $remoteFromAnywhere = true -}}{{- end -}}
  {{- end -}}
{{- end -}}
{{- dict "linstor" (eq (dig "provisioner" "" . | toString) "linstor.csi.linbit.com") "layers" $layers "remoteFromAnywhere" $remoteFromAnywhere | toJson -}}
{{- end -}}

{{/*
Access mode a new disk in StorageClass . (a name) has to request, or nothing
to leave the choice to CDI.

A DataVolume that names no access mode gets the first claimPropertySet of the
class's StorageProfile, and for linstor.csi.linbit.com CDI's built-in
capabilities put ReadWriteMany Block first. linstor-csi refuses ReadWriteMany
on any layer list that does not start with DRBD unless every storage pool is
shared, so a disk in a class like `layerList: storage` never provisions. Such
a disk asks for ReadWriteOnce instead; CDI still picks the volume mode, from
the first claimPropertySet that offers ReadWriteOnce.

A StorageProfile whose spec sets claimPropertySets is the administrator's
answer for that class, shared storage included, and is left to CDI. Without a
cluster, or for a class that does not exist yet, nothing is requested.
*/}}
{{- define "vm-disk.accessMode" -}}
{{- $class := lookup "storage.k8s.io/v1" "StorageClass" "" . | default dict -}}
{{- if $class -}}
  {{- $linstor := include "vm-disk.linstorClass" $class | fromJson -}}
  {{- if and $linstor.linstor (ne (first $linstor.layers) "drbd") -}}
    {{- $profile := lookup "cdi.kubevirt.io/v1beta1" "StorageProfile" "" . | default dict -}}
    {{- if not (dig "spec" "claimPropertySets" list $profile) -}}
      {{- "ReadWriteOnce" -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Annotation on the DataVolume that records the storage the user asked for
last. The claim can be larger: a move pads every copy (copy_size in
move.sh). pvc-resize-hook.yaml refuses a storage below this record.
*/}}
{{- define "vm-disk.storageAnnotation" -}}
vm-disk.cozystack.io/storage
{{- end -}}

{{/*
Size . (a quantity) for a message. CDI and a move write sizes in bytes, which
read badly, so a whole number of Gi or of Mi is shown in that unit; any other
quantity is shown as given.
*/}}
{{- define "vm-disk.showSize" -}}
{{- $size := . | toString -}}
{{- if regexMatch "^[0-9]+$" $size -}}
  {{- $bytes := int64 $size -}}
  {{- if and (gt $bytes 0) (eq (mod $bytes 1073741824) 0) -}}
    {{- $size = printf "%dGi" (div $bytes 1073741824) -}}
  {{- else if and (gt $bytes 0) (eq (mod $bytes 1048576) 0) -}}
    {{- $size = printf "%dMi" (div $bytes 1048576) -}}
  {{- end -}}
{{- end -}}
{{- $size -}}
{{- end -}}
