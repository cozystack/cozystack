#!/usr/bin/env bats
# Behavioural tests for the Job that moves a VMDisk to another StorageClass,
# packages/apps/vm-disk/files/move.sh.
#
# The script is a small state machine over DataVolumes, claims, VMs and VMIs,
# and what matters is the state it leaves behind: the disk back under its own
# name in the new class, the copy gone, every VM naming the disk again and no
# move bookkeeping left on it. So it is RUN against a fake kubectl backed by
# JSON files, and the fake `sleep` it calls between polls plays CDI and
# KubeVirt: it populates DataVolumes, deletes released claims and carries out
# a volume migration over two polls, the way virt-controller first records the
# migrated volumes and the target virt-handler then clears them. The
# helm-unittest suite in packages/apps/vm-disk/tests/ covers the render.
#
# Run from the repo root through `make bats-unit-tests`. Each @test builds and
# removes its fixture inline, and there is no EXIT trap: see
# docs/agents/e2e-testing.md.

load test_helper

MOVE_SH=packages/apps/vm-disk/files/move.sh

# write_fakes <dir>
# State lives in $WORLD/<kind>/<name>.json. The fake kubectl serves the calls
# the script makes and logs them to $KLOG; the fake sleep advances the world
# one step and gives up after 200 steps, so a script that never converges
# fails instead of hanging.
write_fakes() {
  cat > "$1/kubectl" <<'KEOF'
#!/bin/sh
echo "$*" >> "$KLOG"
norm() {
  case "$1" in
    datavolume|datavolumes|dv) echo datavolume ;;
    pvc|persistentvolumeclaim|persistentvolumeclaims) echo persistentvolumeclaim ;;
    pod|pods) echo pod ;;
    virtualmachineinstance|virtualmachineinstances|vmi) echo virtualmachineinstance ;;
    virtualmachine|virtualmachines|vm) echo virtualmachine ;;
    configmap|configmaps) echo configmap ;;
    *) echo "fake kubectl: unknown kind $1" >&2; exit 64 ;;
  esac
}
notfound() { echo "Error from server (NotFound): $1 \"$2\" not found" >&2; exit 1; }
verb=$1; shift
case "$verb" in
  get)
    kind=$(norm "$1"); shift
    name=""
    case "${1:-}" in -*|"") ;; *) name=$1; shift ;; esac
    out=""
    [ "${1:-}" != -o ] || out=$2
    if [ -z "$name" ]; then
      set -- "$WORLD/$kind"/*.json
      if [ -e "$1" ]; then jq -s '{items: .}' "$@"; else echo '{"items":[]}'; fi
      exit 0
    fi
    f="$WORLD/$kind/$name.json"
    [ -f "$f" ] || notfound "$kind" "$name"
    case "$out" in
      json) cat "$f" ;;
      name) echo "$kind/$name" ;;
      *) echo "$name" ;;
    esac
    ;;
  create)
    obj=$(cat)
    # printf, as some sh echo backslash escapes inside the JSON strings.
    kind=$(printf '%s\n' "$obj" | jq -r '.kind | ascii_downcase')
    name=$(printf '%s\n' "$obj" | jq -r '.metadata.name')
    if [ -f "$WORLD/$kind/$name.json" ]; then
      echo "Error from server (AlreadyExists): $kind \"$name\" already exists" >&2
      exit 1
    fi
    mkdir -p "$WORLD/$kind"
    printf '%s\n' "$obj" > "$WORLD/$kind/$name.json"
    # Every object ever created, as the copies are gone once the move ends.
    printf '%s\n' "$obj" | jq -c . >> "$WORLD/created"
    ;;
  delete)
    kind=$(norm "$1") name=$2
    f="$WORLD/$kind/$name.json"
    [ -f "$f" ] || exit 0
    # CDI owns the claim it made for a DataVolume, so the claim goes with it,
    # once nothing has it open.
    rm "$f"
    if [ "$kind" = datavolume ] && [ -f "$WORLD/persistentvolumeclaim/$name.json" ]; then
      jq '.metadata.deletionTimestamp = "now"' "$WORLD/persistentvolumeclaim/$name.json" > "$f.tmp"
      mv "$f.tmp" "$WORLD/persistentvolumeclaim/$name.json"
    fi
    ;;
  patch)
    kind=$(norm "$1") name=$2 ops=$6
    f="$WORLD/$kind/$name.json"
    [ -f "$f" ] || notfound "$kind" "$name"
    # FAIL_PATCH makes every VM patch fail, as a lost API server would.
    if [ -n "${FAIL_PATCH:-}" ] && [ "$kind" = virtualmachine ]; then
      echo "fake kubectl: the server is unavailable" >&2
      exit 1
    fi
    jq --argjson ops "$ops" '
      reduce $ops[] as $op (.;
        ($op.path | ltrimstr("/") | split("/") | map(gsub("~1"; "/") | gsub("~0"; "~") | tonumber? // .)) as $p
        | if $op.op == "test" then
            (if getpath($p) != $op.value then error("test failed") else . end)
          elif $op.op == "remove" then
            (if getpath($p) == null then error("no such path") else delpaths([$p]) end)
          else setpath($p; $op.value) end)' "$f" > "$f.tmp" 2>/dev/null || {
      rm -f "$f.tmp"
      echo "The request is invalid: the server rejected our request due to an error in our request" >&2
      exit 1
    }
    mv "$f.tmp" "$f"
    ;;
  annotate)
    kind=$(norm "$1") name=$2 kv=$3
    f="$WORLD/$kind/$name.json"
    [ -f "$f" ] || notfound "$kind" "$name"
    case "$kv" in
      *-)
        jq --arg k "${kv%-}" 'del(.metadata.annotations[$k])' "$f" > "$f.tmp"
        ;;
      *)
        k=${kv%%=*} v=${kv#*=}
        if jq -e --arg k "$k" '.metadata.annotations[$k] != null' "$f" >/dev/null; then
          echo "error: --overwrite is false but found the following declared annotation(s): '$k' already has a value" >&2
          exit 1
        fi
        jq --arg k "$k" --arg v "$v" '.metadata.annotations[$k] = $v' "$f" > "$f.tmp"
        ;;
    esac
    mv "$f.tmp" "$f"
    ;;
  *)
    echo "fake kubectl: unexpected call $verb $*" >&2
    exit 64
    ;;
esac
KEOF
  cat > "$1/sleep" <<'SEOF'
#!/bin/sh
n=$(cat "$WORLD/steps" 2>/dev/null || echo 0)
n=$((n + 1))
echo "$n" > "$WORLD/steps"
if [ "$n" -gt 200 ]; then
  # Killed rather than failed: inside a function called as a condition the
  # script runs without errexit, and a failing sleep would not stop it.
  echo "fake sleep: the script did not converge in 200 polls" >&2
  kill "$PPID"
  exit 1
fi
save() { mv "$1.tmp" "$1"; }
pods_on() {
  for p in "$WORLD"/pod/*.json; do
    [ -e "$p" ] || continue
    jq -e --arg c "$1" 'any(.spec.volumes[]?; .persistentVolumeClaim.claimName == $c)' "$p" >/dev/null && echo "$p"
  done
}

# CDI: a DataVolume gets its claim and is populated, a clone only from a
# source that exists.
for f in "$WORLD"/datavolume/*.json; do
  [ -e "$f" ] || continue
  [ "$(jq -r '.status.phase // ""' "$f")" != Succeeded ] || continue
  name=$(jq -r .metadata.name "$f")
  src=$(jq -r '.spec.source.pvc.name // ""' "$f")
  [ -z "$src" ] || [ -f "$WORLD/persistentvolumeclaim/$src.json" ] || continue
  # The claim reports its request as its capacity, as linstor-csi does.
  jq --arg n "$name" '.spec.storage as $s
    | {kind: "PersistentVolumeClaim", metadata: {name: $n},
       spec: {storageClassName: $s.storageClassName, volumeMode: "Block", resources: $s.resources},
       status: {capacity: ($s.resources.requests // {})}}' "$f" \
    > "$WORLD/persistentvolumeclaim/$name.json"
  jq '.status.phase = "Succeeded"' "$f" > "$f.tmp"; save "$f"
done

# The copy pod: it runs once its target claim exists and records what it
# copied in $WORLD/copies, or fails when FAIL_COPY is set.
for f in "$WORLD"/pod/*-copy.json; do
  [ -e "$f" ] || continue
  [ "$(jq -r '.status.phase // ""' "$f")" = "" ] || continue
  if [ "${FAIL_COPY:-}" = oom ]; then
    jq '.status = {phase: "Failed", containerStatuses: [{state: {terminated: {exitCode: 137, reason: "OOMKilled"}}}]}' \
      "$f" > "$f.tmp"; save "$f"
    continue
  elif [ -n "${FAIL_COPY:-}" ]; then
    jq '.status = {phase: "Failed", containerStatuses: [{state: {terminated: {exitCode: 1, reason: "Error", message: "the target (1 bytes) is smaller than the source (2 bytes)\n"}}}]}' \
      "$f" > "$f.tmp"; save "$f"
    continue
  fi
  from=$(jq -r '.spec.volumes[] | select(.name == "source") | .persistentVolumeClaim.claimName' "$f")
  to=$(jq -r '.spec.volumes[] | select(.name == "target") | .persistentVolumeClaim.claimName' "$f")
  t="$WORLD/persistentvolumeclaim/$to.json"
  [ -f "$t" ] || continue
  echo "$from $to" >> "$WORLD/copies"
  jq '.status.phase = "Succeeded"' "$f" > "$f.tmp"; save "$f"
done

# Kubernetes: a deleted claim goes once no pod has it open.
for f in "$WORLD"/persistentvolumeclaim/*.json; do
  [ -e "$f" ] || continue
  jq -e '.metadata.deletionTimestamp != null' "$f" >/dev/null || continue
  [ -n "$(pods_on "$(jq -r .metadata.name "$f")")" ] || rm "$f"
done

# KubeVirt: a VM whose volumes differ from its running VMI's under the
# Migration strategy is migrated over two steps, or refused.
for f in "$WORLD"/virtualmachine/*.json; do
  [ -e "$f" ] || continue
  vm=$(jq -r .metadata.name "$f")
  vmi="$WORLD/virtualmachineinstance/$vm.json"
  [ -f "$vmi" ] || continue
  if jq -e '(.status.migratedVolumes // []) | length > 0' "$vmi" >/dev/null; then
    # Second step: the target launcher took over.
    pod="$WORLD/pod/virt-launcher-$vm.json"
    jq --slurpfile vmi "$vmi" '.spec.volumes = [$vmi[0].spec.volumes[] | {name, persistentVolumeClaim: {claimName: .dataVolume.name}}]' \
      "$pod" > "$pod.tmp"; save "$pod"
    jq '.status.migratedVolumes = [] | .status.conditions = []' "$vmi" > "$vmi.tmp"; save "$vmi"
    continue
  fi
  [ "$(jq -r '.spec.updateVolumesStrategy // ""' "$f")" = Migration ] || continue
  changed=$(jq -r --slurpfile vmi "$vmi" '
    [ .spec.template.spec.volumes[] as $v
      | $vmi[0].spec.volumes[] | select(.name == $v.name and .dataVolume.name != $v.dataVolume.name)
      | {volumeName: .name, sourcePVCInfo: {claimName: .dataVolume.name},
         destinationPVCInfo: {claimName: $v.dataVolume.name}} ]' "$f")
  [ "$changed" != "[]" ] || continue
  # A destination smaller than its source fails the migration, and KubeVirt
  # retries it for ever. The device size is REAL_SIZE when a claim has one,
  # as a DRBD device is larger than it reports, and its capacity otherwise.
  small=$(echo "$changed" | jq -r '.[] | "\(.sourcePVCInfo.claimName) \(.destinationPVCInfo.claimName)"' |
    while read -r from to; do
      jq -s 'def bytes: capture("^(?<n>[0-9.]+)(?<u>[a-zA-Z]*)$") as $q
               | ($q.n | tonumber) * {"": 1, "Mi": 1048576, "Gi": 1073741824}[$q.u];
             map(.metadata.annotations.REAL_SIZE // .status.capacity.storage // "0" | bytes)
             | if .[1] < .[0] then "small" else empty end' -r \
        "$WORLD/persistentvolumeclaim/$from.json" "$WORLD/persistentvolumeclaim/$to.json"
    done)
  [ -z "$small" ] || continue
  if [ -n "${REFUSE_MIGRATION:-}" ]; then
    jq '.status.conditions = [{type: "RestartRequired", status: "True",
          message: "cannot migrate the VMI: cannot migrate the volumes as the VMI isn'"'"'t migratable: HostDevice"}]' \
      "$f" > "$f.tmp"; save "$f"
    continue
  fi
  jq --argjson m "$changed" '.status.volumeUpdateState.volumeMigrationState.migratedVolumes = $m' "$f" > "$f.tmp"; save "$f"
  jq --argjson m "$changed" --slurpfile vm "$f" '.spec.volumes = $vm[0].spec.template.spec.volumes
    | .status.migratedVolumes = $m
    | .status.conditions = [{type: "VolumesChange", status: "True"}]' "$vmi" > "$vmi.tmp"; save "$vmi"
done
SEOF
  chmod 0755 "$1/kubectl" "$1/sleep"
}

# seed <dir>: a 5Gi disk vm-disk-data in class replicated, with the metadata
# the chart hands the Job.
seed() {
  export WORLD="$1/world" KLOG="$1/calls" MOVE_DIR="$1/move"
  mkdir -p "$WORLD/datavolume" "$WORLD/persistentvolumeclaim" "$WORLD/pod" \
    "$WORLD/virtualmachine" "$WORLD/virtualmachineinstance" "$WORLD/configmap" "$MOVE_DIR"
  cat > "$WORLD/datavolume/vm-disk-data.json" <<'EOF'
{"kind": "DataVolume", "metadata": {"name": "vm-disk-data",
  "labels": {"app.kubernetes.io/instance": "vm-disk-data", "app.kubernetes.io/managed-by": "Helm"},
  "annotations": {"vm-disk.cozystack.io/storage-class": "replicated"}},
 "spec": {"source": {"blank": {}}, "storage": {"storageClassName": "replicated"}},
 "status": {"phase": "Succeeded"}}
EOF
  echo '{"kind": "PersistentVolumeClaim", "metadata": {"name": "vm-disk-data"}, "spec": {"storageClassName": "replicated"}}' \
    > "$WORLD/persistentvolumeclaim/vm-disk-data.json"
  echo '{"kind": "ConfigMap", "metadata": {"name": "vm-disk-data-move", "uid": "cm-uid"}}' \
    > "$WORLD/configmap/vm-disk-data-move.json"
  cat > "$MOVE_DIR/disk.json" <<'EOF'
{"labels": {"app.kubernetes.io/instance": "vm-disk-data", "app.kubernetes.io/managed-by": "Helm"},
 "annotations": {"meta.helm.sh/release-name": "vm-disk-data", "meta.helm.sh/release-namespace": "tenant-test",
   "vm-disk.cozystack.io/storage-class": "local", "vm-disk.cozystack.io/source": "{}",
   "cdi.kubevirt.io/storage.bind.immediate.requested": "true"}}
EOF
}

# add_vm <name> <running>: a VM naming vm-disk-data, with a running VMI and
# its launcher pod when <running> is "yes".
add_vm() {
  cat > "$WORLD/virtualmachine/$1.json" <<EOF
{"kind": "VirtualMachine", "metadata": {"name": "$1", "annotations": {}},
 "spec": {"template": {"spec": {"volumes": [
   {"name": "disk-system", "dataVolume": {"name": "vm-disk-system"}},
   {"name": "disk-data", "dataVolume": {"name": "vm-disk-data"}}]}}}}
EOF
  [ "$2" = yes ] || return 0
  cat > "$WORLD/virtualmachineinstance/$1.json" <<EOF
{"kind": "VirtualMachineInstance", "metadata": {"name": "$1"},
 "spec": {"volumes": [
   {"name": "disk-system", "dataVolume": {"name": "vm-disk-system"}},
   {"name": "disk-data", "dataVolume": {"name": "vm-disk-data"}}]},
 "status": {"phase": "Running"}}
EOF
  cat > "$WORLD/pod/virt-launcher-$1.json" <<EOF
{"kind": "Pod", "metadata": {"name": "virt-launcher-$1"},
 "spec": {"volumes": [{"name": "disk-system", "persistentVolumeClaim": {"claimName": "vm-disk-system"}},
   {"name": "disk-data", "persistentVolumeClaim": {"claimName": "vm-disk-data"}}]},
 "status": {"phase": "Running"}}
EOF
}

# run_move <dir> [access mode]: the access mode is what the chart passes as
# ACCESS_MODE, empty when it leaves the choice to CDI.
run_move() {
  PATH="$1:$PATH" NAMESPACE=tenant-test DISK=vm-disk-data COPY=move-vm-disk-data \
    CLASS=local SIZE=5Gi MOVE_NAME=vm-disk-data-move POLL=0 ACCESS_MODE="${2:-}" COPY_IMAGE=example.org/copy:1 \
    sh "$MOVE_SH" > "$1/out" 2>&1
}

# created_access_modes: the access modes of every DataVolume the Job
# created, one line each, "none" for a DataVolume that names none.
created_access_modes() {
  jq -r 'select(.kind == "DataVolume") | "\(.metadata.name) \(.spec.storage.accessModes // ["none"] | join(","))"' \
    "$WORLD/created"
}

# assert_moved <dir>: the disk is back under its own name in class local, the
# copy is gone, and the release can adopt the disk again.
assert_moved() {
  dv="$WORLD/datavolume/vm-disk-data.json"
  if [ ! -f "$dv" ] || [ "$(jq -r '.spec.storage.storageClassName' "$dv")" != local ]; then
    echo "FAIL: vm-disk-data is not in class local"
    cat "$1/out"
    false
  fi
  if [ "$(jq -r '.metadata.annotations["vm-disk.cozystack.io/storage-class"]' "$dv")" != local ] ||
    [ "$(jq -r '.metadata.annotations["meta.helm.sh/release-name"]' "$dv")" != vm-disk-data ] ||
    [ "$(jq -r '.metadata.labels["app.kubernetes.io/managed-by"]' "$dv")" != Helm ]; then
    echo "FAIL: vm-disk-data lacks the class record or Helm's ownership marks"
    cat "$dv"
    false
  fi
  if [ -e "$WORLD/datavolume/move-vm-disk-data.json" ] || [ -e "$WORLD/persistentvolumeclaim/move-vm-disk-data.json" ]; then
    echo "FAIL: the copy was left behind"
    false
  fi
}

@test "a disk no VM uses is copied into the new class and cloned back under its own name" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ "$(jq -r '.spec.source.pvc.name' "$WORLD/datavolume/vm-disk-data.json")" != move-vm-disk-data ]; then
    echo "FAIL: the disk was not cloned back from the copy"
    cat "$WORLD/datavolume/vm-disk-data.json"
    false
  fi
  if grep -q '^patch' "$KLOG"; then
    echo "FAIL: a VM was patched although none uses the disk"
    false
  fi
  # Without ACCESS_MODE the copies leave the access mode to CDI, as before.
  if [ "$(created_access_modes)" != "$(printf 'move-vm-disk-data none\nvm-disk-data none')" ]; then
    echo "FAIL: a DataVolume named an access mode the chart did not pass"
    created_access_modes
    false
  fi
  rm -rf "$tmp"
}

# A live migration leaves the source virt-launcher pod behind in phase
# Succeeded, still naming the claim, and pvc-protection keeps the claim while
# that pod exists. The move removes such finished launcher pods, and only them.
@test "a finished launcher pod left by a migration does not hold the old claim" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  mkdir -p "$WORLD/pod"
  echo '{"kind": "Pod", "metadata": {"name": "virt-launcher-old", "labels": {"kubevirt.io": "virt-launcher"}}, "spec": {"volumes": [{"name": "d", "persistentVolumeClaim": {"claimName": "vm-disk-data"}}]}, "status": {"phase": "Succeeded"}}' \
    > "$WORLD/pod/virt-launcher-old.json"
  echo '{"kind": "Pod", "metadata": {"name": "unrelated-done", "labels": {"app": "x"}}, "spec": {"volumes": []}, "status": {"phase": "Succeeded"}}' \
    > "$WORLD/pod/unrelated-done.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ -f "$WORLD/pod/virt-launcher-old.json" ]; then
    echo "FAIL: the finished launcher pod naming the old claim was left in place"
    false
  fi
  if [ ! -f "$WORLD/pod/unrelated-done.json" ]; then
    echo "FAIL: a pod that does not name the claim was deleted"
    false
  fi
  rm -rf "$tmp"
}

# A LINSTOR class whose layer list does not start with DRBD refuses CDI's
# ReadWriteMany default, so the chart passes ReadWriteOnce and every
# DataVolume the Job creates in that class must carry it, the clone path and
# the live path alike.
@test "an offline move into a class the chart asks ReadWriteOnce for copies with that access mode" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  run_move "$tmp" ReadWriteOnce || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ "$(created_access_modes)" != "$(printf 'move-vm-disk-data ReadWriteOnce\nvm-disk-data ReadWriteOnce')" ]; then
    echo "FAIL: the copies did not ask for ReadWriteOnce"
    created_access_modes
    false
  fi
  if jq -e '.spec.storage.volumeMode != null' "$WORLD/datavolume/vm-disk-data.json" >/dev/null; then
    echo "FAIL: the Job chose a volume mode; that is CDI's to pick"
    false
  fi
  rm -rf "$tmp"
}

@test "a live move into a class the chart asks ReadWriteOnce for creates targets with that access mode" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes

  rc=0
  run_move "$tmp" ReadWriteOnce || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ "$(created_access_modes)" != "$(printf 'move-vm-disk-data ReadWriteOnce\nvm-disk-data ReadWriteOnce')" ]; then
    echo "FAIL: the migration targets did not ask for ReadWriteOnce"
    created_access_modes
    false
  fi
  rm -rf "$tmp"
}

@test "a stopped VM keeps naming the disk and is never repointed" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a no

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if grep -q '^patch' "$KLOG" ||
    [ "$(jq -r '.spec.template.spec.volumes[1].dataVolume.name' "$WORLD/virtualmachine/vm-a.json")" != vm-disk-data ]; then
    echo "FAIL: the stopped VM was repointed"
    cat "$KLOG"
    false
  fi
  rm -rf "$tmp"
}

@test "a running VM is migrated to the copy and back, and left without move bookkeeping" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  vm="$WORLD/virtualmachine/vm-a.json"
  if [ "$(jq -r '.spec.template.spec.volumes[1].dataVolume.name' "$vm")" != vm-disk-data ] ||
    [ "$(jq -r '.spec.template.spec.volumes[0].dataVolume.name' "$vm")" != vm-disk-system ]; then
    echo "FAIL: the VM does not name its disks as before"
    cat "$vm"
    false
  fi
  if jq -e '.spec.updateVolumesStrategy != null or .metadata.annotations["vm-disk.cozystack.io/moving"] != null' "$vm" >/dev/null; then
    echo "FAIL: the Migration strategy or the move lock was left on the VM"
    cat "$vm"
    false
  fi
  # Live copies go into blank DataVolumes, both hops through a migration.
  if [ "$(grep -c '^patch virtualmachine vm-a .*Migration' "$KLOG")" -ne 2 ]; then
    echo "FAIL: expected two volume migrations"
    cat "$KLOG"
    false
  fi
  if [ "$(jq -r '.spec.source | keys[0]' "$WORLD/datavolume/vm-disk-data.json")" != blank ]; then
    echo "FAIL: the disk was not recreated as a blank migration target"
    false
  fi
  if jq -e '.metadata.annotations["cdi.kubevirt.io/storage.bind.immediate.requested"] != null' \
    "$WORLD/datavolume/vm-disk-data.json" >/dev/null; then
    echo "FAIL: a migration target asked for immediate binding; the target launcher must be its first consumer"
    false
  fi
  rm -rf "$tmp"
}

@test "a VM KubeVirt cannot migrate goes back to its disk and the move fails" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes

  rc=0
  REFUSE_MIGRATION=1 run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: move succeeded although KubeVirt refused the migration"
    cat "$tmp/out"
    false
  fi
  grep -q "KubeVirt cannot copy VM vm-a live" "$tmp/out"
  vm="$WORLD/virtualmachine/vm-a.json"
  if [ "$(jq -r '.spec.template.spec.volumes[1].dataVolume.name' "$vm")" != vm-disk-data ] ||
    jq -e '.spec.updateVolumesStrategy != null' "$vm" >/dev/null; then
    echo "FAIL: the VM was left on the copy or with the Migration strategy"
    cat "$vm"
    false
  fi
  if [ "$(jq -r '.spec.storage.storageClassName' "$WORLD/datavolume/vm-disk-data.json")" != replicated ]; then
    echo "FAIL: the original disk was touched"
    false
  fi
  rm -rf "$tmp"
}

@test "a disk several VMs use is not copied while one of them runs" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes
  add_vm vm-b no

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: move succeeded with a second VM on the disk"
    cat "$tmp/out"
    false
  fi
  grep -q "attached to several VMs" "$tmp/out"
  if [ -e "$WORLD/datavolume/move-vm-disk-data.json" ] || grep -q '^patch' "$KLOG"; then
    echo "FAIL: the move started anyway"
    cat "$KLOG"
    false
  fi
  rm -rf "$tmp"
}

@test "a Job restarted after the first copy picks up at the second" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  # The first copy finished and the original is gone: only the copy, in the
  # new class, holds the data.
  rm "$WORLD/datavolume/vm-disk-data.json" "$WORLD/persistentvolumeclaim/vm-disk-data.json"
  cat > "$WORLD/datavolume/move-vm-disk-data.json" <<'EOF'
{"kind": "DataVolume", "metadata": {"name": "move-vm-disk-data",
  "annotations": {"vm-disk.cozystack.io/storage-class": "local", "vm-disk.cozystack.io/move-copy": "clone"}},
 "spec": {"source": {"pvc": {"name": "vm-disk-data"}}, "storage": {"storageClassName": "local"}},
 "status": {"phase": "Succeeded"}}
EOF
  echo '{"kind": "PersistentVolumeClaim", "metadata": {"name": "move-vm-disk-data"}}' \
    > "$WORLD/persistentvolumeclaim/move-vm-disk-data.json"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  rm -rf "$tmp"
}

# A Job restarted after it deleted the original DataVolume finds the old
# claim still terminating, held by the finished launcher pod a live migration
# left behind. It removes that pod as delete_dv does and says what it waits
# for, instead of waiting for ever in silence.
@test "a Job restarted while the old claim is held by a finished launcher pod frees it and goes on" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  rm "$WORLD/datavolume/vm-disk-data.json"
  echo '{"kind": "PersistentVolumeClaim", "metadata": {"name": "vm-disk-data", "deletionTimestamp": "now"}, "spec": {"storageClassName": "replicated"}}' \
    > "$WORLD/persistentvolumeclaim/vm-disk-data.json"
  echo '{"kind": "Pod", "metadata": {"name": "virt-launcher-old", "labels": {"kubevirt.io": "virt-launcher"}}, "spec": {"volumes": [{"name": "d", "persistentVolumeClaim": {"claimName": "vm-disk-data"}}]}, "status": {"phase": "Succeeded"}}' \
    > "$WORLD/pod/virt-launcher-old.json"
  cat > "$WORLD/datavolume/move-vm-disk-data.json" <<'EOF'
{"kind": "DataVolume", "metadata": {"name": "move-vm-disk-data",
  "annotations": {"vm-disk.cozystack.io/storage-class": "local", "vm-disk.cozystack.io/move-copy": "blank"}},
 "spec": {"source": {"blank": {}}, "storage": {"storageClassName": "local"}},
 "status": {"phase": "Succeeded"}}
EOF
  echo '{"kind": "PersistentVolumeClaim", "metadata": {"name": "move-vm-disk-data"}, "spec": {"storageClassName": "local"}}' \
    > "$WORLD/persistentvolumeclaim/move-vm-disk-data.json"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ -f "$WORLD/pod/virt-launcher-old.json" ]; then
    echo "FAIL: the finished launcher pod holding the old claim was left in place"
    false
  fi
  if ! grep -q "removed finished launcher pod virt-launcher-old, which still named vm-disk-data" "$tmp/out"; then
    echo "FAIL: the Job did not say what held the old claim"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

# created_sizes: the request of every DataVolume the Job created, one line
# each.
created_sizes() {
  jq -r 'select(.kind == "DataVolume") | "\(.metadata.name) \(.spec.storage.resources.requests.storage)"' \
    "$WORLD/created"
}

# A DRBD volume exposes a little more than its request and reports the
# request as its capacity; a volume without DRBD exposes exactly its request.
# A copy of the same request is then smaller than its source, and KubeVirt
# retries that migration for ever. Each copy gets a pad over its source.
@test "a live move out of a DRBD volume larger than its request gives each copy room for it" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes
  jq '.metadata.annotations.REAL_SIZE = "5368717312" | .spec.resources.requests.storage = "5Gi"
    | .status.capacity.storage = "5Gi"' "$WORLD/persistentvolumeclaim/vm-disk-data.json" > "$tmp/pvc"
  mv "$tmp/pvc" "$WORLD/persistentvolumeclaim/vm-disk-data.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ "$(created_sizes)" != "$(printf 'move-vm-disk-data 5128Mi\nvm-disk-data 5136Mi')" ]; then
    echo "FAIL: the copies are not padded over their sources"
    created_sizes
    false
  fi
  rm -rf "$tmp"
}

@test "a copy is sized from the claim's capacity when it is larger than storage" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"
  jq '.spec.resources.requests.storage = "5Gi" | .status.capacity.storage = "6Gi"' \
    "$WORLD/persistentvolumeclaim/vm-disk-data.json" > "$tmp/pvc"
  mv "$tmp/pvc" "$WORLD/persistentvolumeclaim/vm-disk-data.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ "$(created_sizes | head -1)" != "move-vm-disk-data 6152Mi" ]; then
    echo "FAIL: the copy was not sized from the claim's capacity"
    created_sizes
    false
  fi
  rm -rf "$tmp"
}

# The Job puts vm-disk.cozystack.io/moving on a VM as a lock while it copies
# one of its disks live. A lock left behind holds every later move on that
# VM, so the Job drops it on its way out unless a live copy is pending.
@test "a move that fails before its live copy starts leaves no lock on the VM" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes

  rc=0
  FAIL_PATCH=1 run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: move succeeded although the VM could not be patched"
    cat "$tmp/out"
    false
  fi
  if jq -e '.metadata.annotations["vm-disk.cozystack.io/moving"] != null' "$WORLD/virtualmachine/vm-a.json" >/dev/null; then
    echo "FAIL: the failed move left its lock on the VM"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "a move stopped during a live copy keeps the lock the next Job needs" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes
  # The copy is too small for KubeVirt, so the migration never completes and
  # the fake sleep stops the Job.
  jq '.metadata.annotations.REAL_SIZE = "999Gi"' "$WORLD/persistentvolumeclaim/vm-disk-data.json" > "$tmp/pvc"
  mv "$tmp/pvc" "$WORLD/persistentvolumeclaim/vm-disk-data.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ]; then
    echo "FAIL: move finished although the migration could not"
    false
  fi
  vm="$WORLD/virtualmachine/vm-a.json"
  if [ "$(jq -r '.metadata.annotations["vm-disk.cozystack.io/moving"] // ""' "$vm")" != vm-disk-data ] ||
    [ "$(jq -r '.spec.template.spec.volumes[1].dataVolume.name' "$vm")" != move-vm-disk-data ]; then
    echo "FAIL: the VM lost the lock while it still names the copy"
    cat "$vm"
    false
  fi
  rm -rf "$tmp"
}

@test "a lock left by a move nobody runs any more is taken over" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes
  jq '.metadata.annotations["vm-disk.cozystack.io/moving"] = "vm-disk-other"' \
    "$WORLD/virtualmachine/vm-a.json" > "$tmp/vm"
  mv "$tmp/vm" "$WORLD/virtualmachine/vm-a.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if jq -e '.metadata.annotations["vm-disk.cozystack.io/moving"] != null' "$WORLD/virtualmachine/vm-a.json" >/dev/null; then
    echo "FAIL: a lock was left on the VM"
    false
  fi
  rm -rf "$tmp"
}

@test "a lock held by another disk's move under way is waited for" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  add_vm vm-a yes
  jq '.metadata.annotations["vm-disk.cozystack.io/moving"] = "vm-disk-other"' \
    "$WORLD/virtualmachine/vm-a.json" > "$tmp/vm"
  mv "$tmp/vm" "$WORLD/virtualmachine/vm-a.json"
  echo '{"kind": "DataVolume", "metadata": {"name": "move-vm-disk-other"}, "spec": {"source": {"blank": {}}, "storage": {}}, "status": {"phase": "Succeeded"}}' \
    > "$WORLD/datavolume/move-vm-disk-other.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ] || ! grep -q "is moving another disk" "$tmp/out"; then
    echo "FAIL: the move did not wait for the other disk's move"
    cat "$tmp/out"
    false
  fi
  if [ "$(jq -r '.metadata.annotations["vm-disk.cozystack.io/moving"]' "$WORLD/virtualmachine/vm-a.json")" != vm-disk-other ]; then
    echo "FAIL: the lock of a move under way was taken"
    false
  fi
  rm -rf "$tmp"
}

# CDI clones between two classes of one provisioner through the provisioner,
# and LINSTOR never completes such a clone between layer lists (DRBD over
# storage into storage alone). So a copy into another class goes into a blank
# DataVolume through a pod of the Job, and only the copy back within the new
# class is left to CDI.
@test "an offline copy into another class is made by a pod, not by a CDI clone" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  run_move "$tmp" || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "FAIL: move exited $rc"
    cat "$tmp/out"
    false
  fi
  assert_moved "$tmp"
  if [ "$(jq -r 'select(.metadata.name == "move-vm-disk-data") | .spec.source | keys[0]' "$WORLD/created")" != blank ]; then
    echo "FAIL: the copy into the new class was not a blank DataVolume"
    cat "$WORLD/created"
    false
  fi
  if [ "$(cat "$WORLD/copies")" != "vm-disk-data move-vm-disk-data" ]; then
    echo "FAIL: the pod did not copy the disk into the copy"
    cat "$WORLD/copies"
    false
  fi
  pod=$(jq -c 'select(.kind == "Pod")' "$WORLD/created")
  # The seed's claim names no volume mode (Filesystem); the fake CDI makes
  # Block claims.
  if [ "$(echo "$pod" | jq -c '[.metadata.name, .metadata.ownerReferences[0].uid, .spec.containers[0].image,
        .spec.securityContext.runAsUser, .spec.automountServiceAccountToken,
        (.spec.volumes[] | [.name, .persistentVolumeClaim.claimName, (.persistentVolumeClaim.readOnly // false)]),
        .spec.containers[0].volumeMounts, .spec.containers[0].volumeDevices]')" != \
     '["vm-disk-data-move-copy","cm-uid","example.org/copy:1",107,false,["source","vm-disk-data",true],["target","move-vm-disk-data",false],[{"name":"source","mountPath":"/source"}],[{"name":"target","devicePath":"/dev/target"}]]' ]; then
    echo "FAIL: unexpected copy pod"
    echo "$pod"
    false
  fi
  if [ -e "$WORLD/pod/vm-disk-data-move-copy.json" ]; then
    echo "FAIL: the copy pod was left behind"
    false
  fi
  rm -rf "$tmp"
}

# An OOM kill sets only the reason of the terminated container, with no
# message and no log to fall back on.
@test "a copy killed without a message fails the move with the reason it was killed" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  FAIL_COPY=oom run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ] || ! grep -q "copying vm-disk-data into move-vm-disk-data failed: OOMKilled (exit code 137)$" "$tmp/out"; then
    echo "FAIL: the move did not fail with the reason the copy was killed"
    cat "$tmp/out"
    false
  fi
  rm -rf "$tmp"
}

@test "a failed copy fails the move with the pod's message and removes the pod" {
  tmp=$(mktemp -d)
  write_fakes "$tmp"
  seed "$tmp"
  echo '{"kind": "VirtualMachine", "metadata": {"name": "other"}, "spec": {"template": {"spec": {"volumes": []}}}}' \
    > "$WORLD/virtualmachine/other.json"

  rc=0
  FAIL_COPY=1 run_move "$tmp" || rc=$?
  if [ "$rc" -eq 0 ] || ! grep -q "copying vm-disk-data into move-vm-disk-data failed: the target (1 bytes) is smaller than the source (2 bytes)$" "$tmp/out"; then
    echo "FAIL: the move did not fail with the copy's message"
    cat "$tmp/out"
    false
  fi
  if [ -e "$WORLD/pod/vm-disk-data-move-copy.json" ]; then
    echo "FAIL: the failed copy pod was left behind, so a retry would read its failure again"
    false
  fi
  if [ "$(jq -r '.spec.storage.storageClassName' "$WORLD/datavolume/vm-disk-data.json")" != replicated ]; then
    echo "FAIL: the original disk was touched"
    false
  fi
  rm -rf "$tmp"
}
