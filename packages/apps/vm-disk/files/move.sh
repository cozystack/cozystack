#!/bin/sh
# Moves the VMDisk DataVolume $DISK to StorageClass $CLASS and leaves it under
# the same name. The data goes to the DataVolume $COPY in the new class and
# then back to a new $DISK in that class, so VMs, backups and restores keep
# finding the disk under its usual name.
#
# Each hop copies live through KubeVirt volume migration while a VM runs on
# the disk, and through a CDI clone otherwise. Every step is decided from what
# the cluster holds, so a restarted Job picks up where the last one stopped.
#
# Inputs (environment): NAMESPACE, DISK, COPY, CLASS, SIZE (the least request
# of a copy), MOVE_NAME (the ConfigMap this script comes from), OPTICAL,
# ACCESS_MODE (the access mode the chart decided a disk in $CLASS needs, empty
# to leave it to CDI), and $MOVE_DIR/disk.json (/move by default), the
# metadata the chart renders for $DISK.
set -eu
# POSIX sh has no local variables, so every helper keeps its own prefix.
: "${NAMESPACE:?}" "${DISK:?}" "${COPY:?}" "${CLASS:?}" "${SIZE:?}" "${MOVE_NAME:?}" "${OPTICAL:=false}" "${ACCESS_MODE:=}"

SC_ANN="vm-disk.cozystack.io/storage-class"
KIND_ANN="vm-disk.cozystack.io/move-copy"
LOCK_ANN="vm-disk.cozystack.io/moving"
POLL=${POLL:-10}
# MiB a copy gets on top of the claim it copies; see copy_size.
PAD_MIB=8

log() { echo "$(date -u +%H:%M:%S) $*"; }
die() { log "ERROR: $*"; exit 1; }

# The DataVolume $1 as JSON, empty when it is missing or being deleted.
dv() {
  kubectl get datavolume "$1" -o json 2>/dev/null |
    jq -c 'select(.metadata.deletionTimestamp == null)' || true
}

# VirtualMachines whose template names claim $1.
vms_naming() {
  kubectl get virtualmachines -o json | jq -r --arg c "$1" '.items[]
    | select(any(.spec.template.spec.volumes[]?;
        (.dataVolume.name // .persistentVolumeClaim.claimName // "") == $c))
    | .metadata.name'
}

# Pods that still have claim $1 open.
pods_on() {
  kubectl get pods -o json | jq -r --arg c "$1" '.items[]
    | select(.status.phase != "Succeeded" and .status.phase != "Failed")
    | select(any(.spec.volumes[]?; .persistentVolumeClaim.claimName == $c))
    | .metadata.name'
}

# Finished (Succeeded or Failed) virt-launcher pods that still name claim $1.
finished_launchers_on() {
  kubectl get pods -l kubevirt.io=virt-launcher -o json | jq -r --arg c "$1" '.items[]
    | select(.status.phase == "Succeeded" or .status.phase == "Failed")
    | select(any(.spec.volumes[]?; .persistentVolumeClaim.claimName == $c))
    | .metadata.name'
}

# Phase of the VMI of VM $1, empty when it has none or it has stopped.
vmi_phase() {
  kubectl get virtualmachineinstance "$1" -o json 2>/dev/null |
    jq -r 'select(.status.phase != "Succeeded" and .status.phase != "Failed")
      | .status.phase // "Pending"' || true
}

# Name of the volume in VM $1 that names claim $2.
volume_of() {
  kubectl get virtualmachine "$1" -o json | jq -r --arg c "$2" '
    first(.spec.template.spec.volumes[]
      | select((.dataVolume.name // .persistentVolumeClaim.claimName // "") == $c)
      | .name) // ""'
}

# Points the volume of VM $1 that names $2 at $3; with $4 set, through a
# volume migration.
repoint() {
  r_vm=$1 r_from=$2 r_to=$3 r_migrate=${4:-}
  r_ops=$(kubectl get virtualmachine "$r_vm" -o json | jq -c --arg f "$r_from" --arg t "$r_to" --arg m "$r_migrate" '
    [ .spec.template.spec.volumes | to_entries[]
      | select(.value.dataVolume.name == $f)
      | {op: "replace", path: "/spec/template/spec/volumes/\(.key)/dataVolume/name", value: $t} ]
    + (if $m != "" then [{op: "add", path: "/spec/updateVolumesStrategy", value: "Migration"}] else [] end)')
  [ "$r_ops" = "[]" ] && return 0
  log "VM $r_vm: $r_from -> $r_to${r_migrate:+ (volume migration)}"
  kubectl patch virtualmachine "$r_vm" --type json -p "$r_ops"
}

# The disk whose move holds VM $1, empty when none does.
lock_of() {
  kubectl get virtualmachine "$1" -o json | jq -r --arg k "$LOCK_ANN" '.metadata.annotations[$k] // ""'
}

# Drops the move bookkeeping from VM $1 once no copy of this disk runs on it.
release_vm() {
  rel_vm=$1
  [ "$(lock_of "$rel_vm")" = "$DISK" ] || return 0
  kubectl patch virtualmachine "$rel_vm" --type json -p '[{"op":"remove","path":"/spec/updateVolumesStrategy"}]' 2>/dev/null || true
  kubectl annotate virtualmachine "$rel_vm" "$LOCK_ANN-" >/dev/null
}

# Run on every exit. On a failure or a stop it drops this move's lock from
# each VM that has no live copy of the disk pending, that is no
# updateVolumesStrategy, so the lock does not hold other disks' moves on that
# VM. A VM with a live copy pending keeps it: it names a claim of this move,
# and the next Job reads the lock to point it back if it stopped mid-copy.
unlock() {
  u_rc=$?
  trap - EXIT
  if [ "$u_rc" -ne 0 ]; then
    set +e
    for u_vm in $( { vms_naming "$DISK"; vms_naming "$COPY"; } 2>/dev/null | sort -u); do
      u_state=$(kubectl get virtualmachine "$u_vm" -o json 2>/dev/null |
        jq -r --arg k "$LOCK_ANN" '"\(.metadata.annotations[$k] // "") \(.spec.updateVolumesStrategy // "")"')
      [ "$u_state" = "$DISK " ] || continue
      kubectl annotate virtualmachine "$u_vm" "$LOCK_ANN-" >/dev/null &&
        log "released the move lock on VM $u_vm"
    done
  fi
  exit "$u_rc"
}

# The request of a copy of claim $1: the claim's size, its capacity or else
# its request, never less than $SIZE, rounded up to a whole MiB, plus PAD_MIB.
#
# A copy may not be smaller than what it copies: KubeVirt refuses to migrate
# into a smaller volume, and CDI to clone into one. The size the guest sees
# is not in the API, though. A LINSTOR volume with DRBD exposes a little more
# than it was asked for and reports the request as its capacity (2Gi showed
# up as 2147491840 bytes), while one without DRBD exposes exactly the
# request, so a copy of the same request from DRBD to no DRBD is too small.
# The excess comes from rounding the backing volume up to the storage pool's
# allocation unit: a few KiB on ZFS, less than the default 4 MiB extent on
# LVM. PAD_MIB covers both. Rounding to a whole MiB keeps the request one any
# class accepts. The price is that the disk grows by about two pads per move.
copy_size() {
  { kubectl get pvc "$1" -o json 2>/dev/null || echo '{}'; } |
    jq -r --arg floor "$SIZE" --argjson pad "$PAD_MIB" '
      def bytes:
        capture("^(?<n>[0-9.]+)(?<u>[a-zA-Z]*)$") as $q
        | ($q.n | tonumber) * ({"": 1, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15,
            "Ki": 1024, "Mi": 1048576, "Gi": 1073741824, "Ti": 1099511627776, "Pi": 1125899906842624}[$q.u]
            // error("unknown quantity \(.)"));
      [ ($floor | bytes), ((.status.capacity.storage // .spec.resources.requests.storage // "0") | tostring | bytes) ]
      | max / 1048576 | ceil + $pad | "\(.)Mi"'
}

# Creates DataVolume $1 in $CLASS that receives a copy of claim $3: blank, to
# be filled by a live copy or by the copy pod, or a CDI clone of $3 when $2 is
# "clone". It asks for $ACCESS_MODE when set and otherwise leaves the access
# mode to CDI, as the chart does for a new disk.
create_dv() {
  c_name=$1 c_kind=$2 c_from=$3
  c_size=$(copy_size "$c_from")
  [ -n "$c_size" ] || die "cannot size a copy of claim $c_from"
  jq -n --arg name "$c_name" --arg kind "$c_kind" --arg from "$c_from" \
    --arg class "$CLASS" --arg size "$c_size" --arg ns "$NAMESPACE" --arg mode "$ACCESS_MODE" \
    --arg disk "$DISK" --arg sc "$SC_ANN" --arg ka "$KIND_ANN" \
    --argjson meta "$(cat "${MOVE_DIR:-/move}/disk.json")" --argjson owner "$(owner)" '
    ($meta.annotations + {($sc): $class, ($ka): $kind}
      + (if $kind == "clone" then {"cdi.kubevirt.io/storage.bind.immediate.requested": "true"}
         else {} end)
      | if $kind == "blank" then del(.["cdi.kubevirt.io/storage.bind.immediate.requested"]) else . end
    ) as $annotations
    | {apiVersion: "cdi.kubevirt.io/v1beta1", kind: "DataVolume",
       metadata: {name: $name, labels: $meta.labels, annotations: $annotations},
       spec: {contentType: "kubevirt",
              source: (if $kind == "clone" then {pvc: {name: $from, namespace: $ns}} else {blank: {}} end),
              storage: ({resources: {requests: {storage: $size}}, storageClassName: $class}
                + (if $mode != "" then {accessModes: [$mode]} else {} end))}}
    # The copy is not part of the release: Helm must not adopt it, and it is
    # garbage-collected with the move ConfigMap if the disk is deleted mid-move.
    | if $name != $disk then
        .metadata.annotations |= with_entries(select(.key | startswith("meta.helm.sh/") | not))
        | .metadata.labels |= del(.["app.kubernetes.io/managed-by"])
        | .metadata.ownerReferences = $owner
      else . end' | kubectl create -f -
  log "created DataVolume $c_name ($c_kind, for $c_from) of $c_size in $CLASS"
}

owner() {
  kubectl get configmap "$MOVE_NAME" -o json 2>/dev/null |
    jq -c '[{apiVersion: "v1", kind: "ConfigMap", name: .metadata.name, uid: .metadata.uid}]' || echo '[]'
}

delete_dv() {
  d_name=$1
  kubectl delete datavolume "$d_name" --ignore-not-found --wait=false
  while kubectl get pvc "$d_name" >/dev/null 2>&1; do
    # A live migration leaves the source virt-launcher pod behind in phase
    # Succeeded, and KubeVirt keeps it until the VMI ends. It still names the
    # claim, so pvc-protection never lets the claim go. Remove those finished
    # launcher pods; nothing else is touched.
    for d_done in $(finished_launchers_on "$d_name"); do
      kubectl delete pod "$d_done" --ignore-not-found --wait=false >/dev/null &&
        log "removed finished launcher pod $d_done, which still named $d_name"
    done
    d_users=$(pods_on "$d_name")
    [ -z "$d_users" ] || log "claim $d_name is still open in $d_users, waiting for it to close"
    sleep "$POLL"
  done
  while kubectl get datavolume "$d_name" >/dev/null 2>&1; do sleep "$POLL"; done
  log "deleted DataVolume $d_name"
}

# Waits for a live copy of VM $1 from $2 to $3. Sets copied=1 once KubeVirt
# has switched the VM to $3 and closed $2, and leaves it 0 when the VMI went
# away first.
live_copy() {
  l_vm=$1 l_from=$2 l_to=$3
  until kubectl annotate virtualmachine "$l_vm" "$LOCK_ANN=$DISK" >/dev/null 2>&1 ||
    [ "$(lock_of "$l_vm")" = "$DISK" ]; do
    # A lock whose disk has no move DataVolume (vm-disk.moveName) is left
    # over from a move that was stopped by hand; take it over, but only if
    # it still names that disk.
    l_holder=$(lock_of "$l_vm")
    if [ -n "$l_holder" ] && [ -z "$(dv "move-$l_holder")" ]; then
      log "VM $l_vm holds a lock of $l_holder, which is not moving; taking it over"
      kubectl patch virtualmachine "$l_vm" --type json -p "$(jq -nc --arg p "/metadata/annotations/$(echo "$LOCK_ANN" | sed 's,/,~1,')" \
        --arg old "$l_holder" --arg new "$DISK" '[{op: "test", path: $p, value: $old}, {op: "replace", path: $p, value: $new}]')" \
        >/dev/null 2>&1 || true
      continue
    fi
    log "VM $l_vm is moving another disk, waiting for it to finish"
    sleep "$POLL"
  done
  repoint "$l_vm" "$l_from" "$l_to" migrate
  l_volume=$(volume_of "$l_vm" "$l_to")
  while :; do
    l_vmi=$(kubectl get virtualmachineinstance "$l_vm" -o json 2>/dev/null || true)
    [ -n "$l_vmi" ] || return 0
    l_refused=$(kubectl get virtualmachine "$l_vm" -o json | jq -r '.status.conditions[]?
      | select(.type == "RestartRequired" and .status == "True" and ((.message // "") | test("migrat")))
      | .message')
    if [ -n "$l_refused" ]; then
      repoint "$l_vm" "$l_to" "$l_from"
      release_vm "$l_vm"
      die "KubeVirt cannot copy VM $l_vm live: $l_refused. The VM stays on $l_from; stop the VM to move the disk offline."
    fi
    l_done=$(echo "$l_vmi" | jq -r --arg v "$l_volume" --arg t "$l_to" '
      (any(.spec.volumes[]?; .name == $v and (.dataVolume.name // .persistentVolumeClaim.claimName) == $t))
      and ((.status.migratedVolumes // []) | length == 0)
      and (any(.status.conditions[]?; .type == "VolumesChange" and .status == "True") | not)')
    if [ "$l_done" = true ] && [ -z "$(pods_on "$l_from")" ]; then
      log "VM $l_vm runs on $l_to"
      copied=1
      return 0
    fi
    sleep "$POLL"
  done
}

# Copies the disk from claim $1 into DataVolume $2.
hop() {
  from=$1 to=$2
  while :; do
    vms=$( { vms_naming "$from"; vms_naming "$to"; } | sort -u)
    running=""
    for vm in $vms; do
      [ -z "$(vmi_phase "$vm")" ] || running="$running $vm"
    done
    running=${running# }

    if [ -n "$running" ]; then
      [ "$(echo "$vms" | wc -w)" -eq 1 ] ||
        die "the disk is attached to several VMs ($(echo "$vms" | tr "\n" " ")) and $running runs; stop them all, or detach the disk from all but one"
      [ "$OPTICAL" != true ] || die "the disk is optical and VM $running runs on it; stop the VM"
      if [ "$(vmi_phase "$running")" != Running ]; then
        log "VM $running is starting, waiting for it to run"
        sleep "$POLL"
        continue
      fi
      # A clone made while the VM was stopped is a valid target too: the
      # migration mirrors the whole disk over it.
      [ -n "$(dv "$to")" ] || create_dv "$to" blank "$from"
      # Not called as a condition: errexit stays on inside it.
      copied=0
      live_copy "$running" "$from" "$to"
      [ "$copied" -eq 1 ] && return 0
      log "VM $running stopped during the copy"
      continue
    fi

    # No VM runs on the disk. A VM this move pointed at $to for a live copy
    # and that stopped since: if KubeVirt finished the copy the data is on
    # $to, otherwise it is still on $from and the VM goes back there. A
    # finished copy is one KubeVirt recorded with $to as its destination and
    # did not flag for manual recovery, which it does when the VMI goes away
    # mid-copy.
    for vm in $(vms_naming "$to"); do
      [ "$(lock_of "$vm")" = "$DISK" ] || continue
      state=$(kubectl get virtualmachine "$vm" -o json | jq -r --arg t "$to" '
        if any(.status.conditions[]?; .type == "ManualRecoveryRequired" and .status == "True") then "failed"
        elif any(.status.volumeUpdateState.volumeMigrationState.migratedVolumes[]?;
                 .destinationPVCInfo.claimName == $t) then "done"
        else "failed" end')
      if [ "$state" = "done" ]; then
        log "VM $vm stopped after its live copy to $to finished"
        return 0
      fi
      log "VM $vm stopped before its live copy to $to finished, pointing it back at $from"
      repoint "$vm" "$to" "$from"
    done

    target=$(dv "$to")
    if [ -n "$target" ] && [ "$(echo "$target" | jq -r --arg k "$KIND_ANN" '.metadata.annotations[$k] // ""')" != clone ]; then
      log "DataVolume $to was made for a live copy that did not happen, replacing it with a clone"
      delete_dv "$to"
      target=""
    fi
    [ -n "$target" ] || create_dv "$to" clone "$from"

    until [ "$(dv "$to" | jq -r '.status.phase // ""')" = Succeeded ]; do
      for vm in $vms; do
        [ -z "$(vmi_phase "$vm")" ] || continue 3
      done
      sleep "$POLL"
    done
    for vm in $vms; do
      [ -z "$(vmi_phase "$vm")" ] || continue 2
    done
    [ -z "$(pods_on "$from")" ] || { sleep "$POLL"; continue; }
    # VMs name the disk by its own name; only a VM left on the copy by a live
    # hop is pointed back.
    if [ "$from" != "$DISK" ]; then
      for vm in $vms; do repoint "$vm" "$from" "$to"; done
    fi
    log "cloned $from into $to"
    return 0
  done
}

finish() {
  for vm in $(vms_naming "$DISK"); do release_vm "$vm"; done
  log "VMDisk $DISK is in StorageClass $CLASS"
}

trap unlock EXIT
# A stopped Job (its deletion, an eviction) exits through unlock as well.
trap 'exit 143' TERM INT HUP

disk=$(dv "$DISK")
if [ -n "$disk" ] && [ "$(echo "$disk" | jq -r --arg k "$SC_ANN" '.metadata.annotations[$k] // ""')" != "$CLASS" ]; then
  log "moving $DISK to $CLASS through $COPY"
  hop "$DISK" "$COPY"
  delete_dv "$DISK"
  disk=""
fi
if [ -n "$(dv "$COPY")" ]; then
  if [ -z "$disk" ]; then
    # The original claim may still be on its way out after a restart.
    while claim=$(kubectl get pvc "$DISK" -o json 2>/dev/null) &&
      echo "$claim" | jq -e '.metadata.deletionTimestamp != null' >/dev/null; do
      sleep "$POLL"
    done
    [ -z "$(kubectl get pvc "$DISK" -o name 2>/dev/null)" ] ||
      die "claim $DISK exists without its DataVolume; a new DataVolume would adopt it instead of receiving the copy"
  fi
  hop "$COPY" "$DISK"
  delete_dv "$COPY"
fi
finish
