#!/usr/bin/env bash
# Runs cozy_worker_upgrade_restored against stand-in pools after the restore.
# MODE: one of the cases below.
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
export COZY_UPGRADE_CONTEXT=synthetic
work=$(mktemp -d)
# -p, not --parents: BSD mkdir, the one macOS ships, rejects the long option.
mkdir -p "$work/_out/cozyreport/snapshots/worker-upgrade"
printf '%s\n' '{"md0":{"cluster":"example","version":"v1.35"},"custom":{"cluster":"example","version":"v1.35","talos":{"version":"v1.13.12","schematicID":"abc"},"kernelModules":[],"proxmox":{"templateTags":[]}}}' > "$work/_out/worker-upgrade-values-before.json"
printf '%s\n' '{"md0":{"class":"talos","job":"migrated-md0"},"custom":{"class":"legacy-b","job":"migrated-custom"}}' > "$work/_out/cozyreport/snapshots/worker-upgrade/migration.json"
cd "$work"
_cozy_worker_rollback_restored_secs=${CEILING:-4}
cozy_guard_helmrelease() { echo "guard $2"; }
kubectl() {
  local args=" $* " pool reads generation=3 observed=3 values annotations
  case "$args" in
    *' get helmrelease kubernetes-nodes-example-'*)
      pool=${args##*kubernetes-nodes-example-}
      pool=${pool%% *}
      reads=$(( $(cat "reads-$pool" 2>/dev/null || echo 0) + 1 ))
      echo "$reads" > "reads-$pool"
      # The first read finds the restore's write not yet reconciled.
      [ "$reads" -gt 1 ] && [ "$MODE" != unreconciled ] || observed=2
      values=$(jq --compact-output --arg pool "$pool" '.[$pool] | .talos = {"version":"v1.13.12","schematicID":"abc"}' _out/worker-upgrade-values-before.json)
      [ "$MODE:$pool" != classed:md0 ] || values=$(jq --compact-output '.workerClassName = "talos"' <<< "$values")
      [ "$MODE:$pool" != rewritten:md0 ] || values=$(jq --compact-output '.version = "v1.34"' <<< "$values")
      annotations='{"workerclasses.cozystack.io/migration-hold":"restored-for-rollback"}'
      [ "$MODE:$pool" != unheld:custom ] || annotations='{}'
      jq --null-input --argjson g "$generation" --argjson o "$observed" --argjson values "$values" --argjson annotations "$annotations" --arg stalled "$([ "$MODE" = stalled ] && echo True || echo False)" '{kind:"HelmRelease",metadata:{namespace:"tenant-test",name:"pool",generation:$g,annotations:$annotations},spec:{values:$values},status:{observedGeneration:$o,conditions:[{type:"Ready",status:"True"},{type:"Stalled",status:$stalled,reason:"UpgradeFailed",message:"retries exhausted"}]}}' ;;
    *' get jobs.batch kubernetes-nodes-example-'*)
      pool=${args##*kubernetes-nodes-example-}
      pool=${pool%%-workerclass-migration *}
      # Until the release reconciles the restore, the migration's Job is the
      # one there.
      if [ "$MODE" = stale ] || [ "$(cat "reads-$pool")" -le 1 ]; then
        jq --null-input --arg uid "migrated-$pool" '{metadata:{uid:$uid},status:{succeeded:1,conditions:[{type:"Complete",status:"True"}]}}'
      elif [ "$MODE" = failed ]; then
        jq --null-input '{metadata:{uid:"restored"},status:{conditions:[{type:"Failed",status:"True",reason:"DeadlineExceeded",message:"Job was active longer than specified deadline"}]}}'
      else
        jq --null-input '{metadata:{uid:"restored"},status:{succeeded:1,conditions:[{type:"Complete",status:"True"}]}}'
      fi ;;
    *' logs job/kubernetes-nodes-example-'*)
      pool=${args##*job/kubernetes-nodes-example-}
      pool=${pool%%-workerclass-migration *}
      case "$MODE:$pool" in
        other-reason:custom) echo "pool tenant-test/kubernetes-nodes-example-custom stays without a WorkerClass: it has a class" ;;
        *) echo "pool tenant-test/kubernetes-nodes-example-$pool stays without a WorkerClass: it carries the migration hold" ;;
      esac ;;
    *) echo "unexpected synthetic request: $args" >&2; return 1 ;;
  esac
}
rc=0
cozy_worker_upgrade_restored example || rc=$?
[ "$rc" -ne 0 ] || echo restored
cd /
rm -rf "$work"
exit "$rc"
