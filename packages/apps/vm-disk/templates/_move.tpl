{{/*
Name of the DataVolume that holds the disk while it moves to another
StorageClass. It must not start with "vm-disk-": every VMDisk release is
vm-disk-<name>, so any such name could be another disk's. The vm-instance
chart derives the same name to tell that a disk is moving.
*/}}
{{- define "vm-disk.moveName" -}}
{{- printf "move-%s" .Release.Name -}}
{{- end -}}

{{/*
Job and ConfigMap name of a move. A release name may take 53 characters and a
Job name stops at 63, since the API server copies it into a label.
*/}}
{{- define "vm-disk.moveJobName" -}}
{{- printf "%s-move" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Whether the disk is moving to another StorageClass, as JSON:
{"moving": bool, "size": "<least request of a copy>"}. The Job sizes each
copy from the claim it copies and never below this (copy_size in move.sh).

storageClass names where the disk's data lives, and CDI cannot change it on an
existing DataVolume, so a change moves the data: the disk is copied into a
DataVolume named by vm-disk.moveName in the new class, the original is
deleted, and the disk is copied back under its own name, which is what VMs,
backups and restores know it by. The move Job in move.yaml does the copying,
live through KubeVirt volume migration while a VM runs on the disk, and
otherwise with a pod of its own into the new class and a CDI clone back
within it. This helper only decides, from what the cluster holds,
whether a move is under way and refuses a request a move cannot honour.

A move is under way while the move DataVolume exists, and starts when the
disk's DataVolume records a class other than the requested one. A disk
created before the class was recorded is not moved: its class is unknown, and
comparing the request against a resolved default could start a move nobody
asked for. Without a cluster nothing is found and nothing moves.
*/}}
{{- define "vm-disk.move" -}}
{{- $scAnnotation := "vm-disk.cozystack.io/storage-class" -}}
{{- $requested := (.Values.storageClass | default "") | toString -}}
{{- $disk := lookup "cdi.kubevirt.io/v1beta1" "DataVolume" .Release.Namespace .Release.Name -}}
{{- $copy := lookup "cdi.kubevirt.io/v1beta1" "DataVolume" .Release.Namespace (include "vm-disk.moveName" .) -}}
{{- $moving := false -}}
{{- $size := "" -}}
{{- if $copy -}}
  {{- $moving = true -}}
  {{- $target := dig "metadata" "annotations" $scAnnotation "" $copy | toString -}}
  {{- if ne $target $requested -}}
    {{- fail (printf "VMDisk %s is moving to storageClass %q, so storageClass cannot change to %q until the move finishes. Set it back to %q and wait for DataVolume %s to disappear." .Release.Name $target $requested $target (include "vm-disk.moveName" .)) -}}
  {{- end -}}
  {{- $size = dig "spec" "storage" "resources" "requests" "storage" "" $copy | toString -}}
  {{- if and $size .Values.storage -}}
    {{- if gt (include "cozy-lib.resources.toFloat" (.Values.storage | toString) | float64) (include "cozy-lib.resources.toFloat" $size | float64) -}}
      {{- fail (printf "VMDisk %s is moving to storageClass %q, so its storage cannot grow from %s to %s until the move finishes." .Release.Name $target $size (.Values.storage | toString)) -}}
    {{- end -}}
  {{- end -}}
{{- else if and $disk (hasKey ($disk.metadata.annotations | default dict) $scAnnotation) -}}
  {{- $recorded := index $disk.metadata.annotations $scAnnotation | toString -}}
  {{- if ne $recorded $requested -}}
    {{- if not $requested -}}
      {{- fail (printf "VMDisk storageClass cannot be cleared on an existing disk (current: %q). Name the StorageClass to move the disk to." $recorded) -}}
    {{- end -}}
    {{- /* A copy runs through one VM at a time: KubeVirt mirrors the disk
           from the VM that writes it, so a disk that another VM also has
           open would be copied behind that VM's back. An optical disk is
           left to the offline path, as a CD-ROM is not something a running
           guest should see swapped. */}}
    {{- $users := list -}}
    {{- $running := list -}}
    {{- range (lookup "kubevirt.io/v1" "VirtualMachine" .Release.Namespace "").items | default list -}}
      {{- $vm := . -}}
      {{- range dig "spec" "template" "spec" "volumes" list $vm -}}
        {{- if eq (dig "dataVolume" "name" (dig "persistentVolumeClaim" "claimName" "" .) . | toString) $.Release.Name -}}
          {{- $users = append $users $vm.metadata.name -}}
          {{- $vmi := lookup "kubevirt.io/v1" "VirtualMachineInstance" $.Release.Namespace $vm.metadata.name -}}
          {{- if and $vmi (not (has (dig "status" "phase" "" $vmi | toString) (list "Succeeded" "Failed"))) -}}
            {{- $running = append $running $vm.metadata.name -}}
          {{- end -}}
        {{- end -}}
      {{- end -}}
    {{- end -}}
    {{- if and $running (gt (len $users) 1) -}}
      {{- fail (printf "VMDisk %s is attached to several VMs (%s) and %s running, so it cannot move to storageClass %q: a running VM is copied live, and the others would keep the old copy open. Stop all of them, or detach the disk from all but one." .Release.Name (join ", " $users) (join ", " $running) $requested) -}}
    {{- end -}}
    {{- if and $running .Values.optical -}}
      {{- fail (printf "VMDisk %s is an optical disk in use by running VM %s, so it cannot move to storageClass %q while that VM runs. Stop the VM first." .Release.Name (join ", " $running) $requested) -}}
    {{- end -}}
    {{- $moving = true -}}
    {{- /* The copies must hold the whole disk: a live copy mirrors every
           block, so it is never smaller than the claim it copies. The Job
           pads each copy further from the real size of its source. */}}
    {{- $size = .Values.storage | toString -}}
    {{- with lookup "v1" "PersistentVolumeClaim" .Release.Namespace .Release.Name -}}
      {{- $current := dig "spec" "resources" "requests" "storage" "" . | toString -}}
      {{- if and $current (gt (include "cozy-lib.resources.toFloat" $current | float64) (include "cozy-lib.resources.toFloat" $size | float64)) -}}
        {{- $size = $current -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- dict "moving" $moving "size" $size | toJson -}}
{{- end -}}
