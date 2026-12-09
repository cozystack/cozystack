#!/usr/bin/env bash
# MODE: one of the cases below. MOVED defaults to the moved chart default keys
# of the moved modes.
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
export COZY_UPGRADE_CONTEXT=synthetic
work=$(mktemp -d)
# -p, not --parents: BSD mkdir, the one macOS ships, rejects the long option.
mkdir -p "$work/_out/cozyreport/snapshots/worker-upgrade" "$work/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes"
printf 'talos:\n  version: v1.13.12\n  schematicID: abc\n' > "$work/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
printf '%s\n' '{"md0":{"cluster":"example","version":"v1.35"},"custom":{"cluster":"example","version":"v1.35","talos":{"version":"v1.13.12","schematicID":"abc"},"kernelModules":[],"proxmox":{"templateTags":[]}}}' > "$work/_out/worker-upgrade-values-before.json"
cd "$work"
_cozy_worker_upgrade_migration_secs=${CEILING:-4}
case "$MODE" in moved*) moved=${MOVED-version} ;; *) moved=${MOVED-} ;; esac
legacy="legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
cozy_guard_helmrelease() { echo "guard $2"; }
# The class each pool's hook writes, or none for a pool it leaves.
class_of() {
  case "$MODE:$1" in
    swapped:md0) echo "$legacy" ;;
    swapped:custom|*:md0) echo talos ;;
    *:custom) echo "$legacy" ;;
  esac
}
kubectl() {
  local args=" $* " pool reads class generation=2 observed=2 values
  case "$args" in
    *' get helmrelease kubernetes-nodes-example-'*)
      pool=${args##*kubernetes-nodes-example-}
      pool=${pool%% *}
      reads=$(( $(cat "reads-$pool" 2>/dev/null || echo 0) + 1 ))
      echo "$reads" > "reads-$pool"
      class=$(class_of "$pool")
      case "$MODE:$pool" in skipped:custom|moved:md0|moved-unheld:md0|moved-other-reason:md0) class= ;; esac
      # The first read finds the hook's write not yet reconciled.
      [ "$reads" -gt 1 ] && [ "$MODE" != unreconciled ] || observed=1
      [ -n "$class" ] || generation=1 observed=1
      values=$(jq --compact-output --arg pool "$pool" --arg class "$class" '.[$pool] | if $class == "" then . else del(.talos, .kernelModules) | .proxmox |= del(.templateTags) | .workerClassName = $class end' _out/worker-upgrade-values-before.json)
      [ "$MODE:$pool" != rewritten:md0 ] || values=$(jq --compact-output '.version = "v1.34"' <<< "$values")
      jq --null-input --argjson g "$generation" --argjson o "$observed" --argjson values "$values" --arg stalled "$([ "$MODE" = stalled ] && echo True || echo False)" '{kind:"HelmRelease",metadata:{namespace:"tenant-test",name:"pool",generation:$g},spec:{values:$values},status:{observedGeneration:$o,conditions:[{type:"Ready",status:"True"},{type:"Stalled",status:$stalled,reason:"UpgradeFailed",message:"retries exhausted"}]}}' ;;
    *' get jobs.batch kubernetes-nodes-example-'*)
      pool=${args##*kubernetes-nodes-example-}
      pool=${pool%%-workerclass-migration *}
      case "$MODE" in
        unfinished) ;;
        failed) jq --null-input '{status:{conditions:[{type:"Failed",status:"True",reason:"DeadlineExceeded",message:"Job was active longer than specified deadline"}]}}' ;;
        *) if [ "$(cat "reads-$pool")" -gt 1 ]; then jq --null-input '{status:{succeeded:1,conditions:[{type:"Complete",status:"True"}]}}'; fi ;;
      esac ;;
    *' get machinedeployments.v1beta1.cluster.x-k8s.io kubernetes-example-'*)
      pool=${args##*kubernetes-example-}
      pool=${pool%% *}
      class=$(class_of "$pool")
      case "$MODE:$pool" in skipped:custom|moved:md0|moved-unheld:md0|moved-other-reason:md0|unrecorded:md0) class= ;; esac
      jq --null-input --arg class "$class" --arg held "$(case "$MODE:$pool" in moved:md0|moved-other-reason:md0|held:md0) echo 'bootstrap template other than referenced' ;; esac)" \
        '{metadata:{annotations:({"workerclasses.cozystack.io/class":$class,"workerclasses.cozystack.io/held":$held} | with_entries(select(.value != "")))}}' ;;
    *' logs job/kubernetes-nodes-example-'*)
      pool=${args##*job/kubernetes-nodes-example-}
      pool=${pool%%-workerclass-migration *}
      class=$(class_of "$pool")
      case "$MODE:$pool" in
        skipped:custom) echo "pool tenant-test/kubernetes-nodes-example-custom stays without a WorkerClass: its MachineDeployment records no class spec" ;;
        moved:md0|moved-unheld:md0) echo "pool tenant-test/kubernetes-nodes-example-md0 stays without a WorkerClass: its MachineDeployment references other templates than the chart renders now" ;;
        moved-other-reason:md0) echo "pool tenant-test/kubernetes-nodes-example-md0 stays without a WorkerClass: its OS settings changed after the render" ;;
        *) echo "pool tenant-test/kubernetes-nodes-example-$pool moved onto the WorkerClass $class" ;;
      esac ;;
    *' get workerclasses.cozystack.io '*)
      jq --null-input --arg l "$legacy" '{items:[{metadata:{name:"talos",uid:"t"},spec:{bootstrapProvider:"talos",bootstrapConfig:{version:"v1.13.12"},infrastructureProvider:"kubevirt"}},{metadata:{name:$l,uid:"l"},spec:{bootstrapProvider:"talos",bootstrapConfig:{version:"v1.13.12",schematicID:"abc",kernelModules:[]},infrastructureProvider:"kubevirt"}}]}' ;;
    *) echo "unexpected synthetic request: $args" >&2; return 1 ;;
  esac
}
rc=0
cozy_worker_upgrade_migrated example "$moved" || rc=$?
[ "$rc" -ne 0 ] || echo migrated
[ -z "${REPORT:-}" ] || cp _out/cozyreport/snapshots/worker-upgrade/migration.json "$REPORT"
cd /
rm -rf "$work"
exit "$rc"
