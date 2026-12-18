#!/usr/bin/env bash
# MODE: migrated, refused, collision, values-transient, values-stuck,
# unmigrated, unreconciled or swapped.
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
export COZY_UPGRADE_CONTEXT=synthetic
work=$(mktemp -d)
mkdir --parents "$work/_out/cozyreport/snapshots/worker-upgrade" "$work/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/files" "$work/packages/apps/kubernetes-nodes/files"
printf 'talos:\n  version: v1.13.12\n  schematicID: abc\n' > "$work/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
printf '"v1.35": "v1.35.0"\n' > "$work/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/files/versions.yaml"
printf '"v1.35": "v1.35.0"\n' > "$work/packages/apps/kubernetes-nodes/files/versions.yaml"
cd "$work"
_cozy_worker_upgrade_migration_secs=${CEILING:-4}
platform="talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
legacy="legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
cozy_guard_helmrelease() { echo "guard $2"; }
kubectl() {
  local args=" $* " pool class generation=2 annotations='{}'
  case "$args" in
    *' get helmrelease kubernetes-nodes-example-'*)
      pool=${args##*kubernetes-nodes-example-}
      pool=${pool%% *}
      reads=$(( $(cat "reads-$pool" 2>/dev/null || echo 0) + 1 ))
      echo "$reads" > "reads-$pool"
      class=$platform
      [ "$pool" = md0 ] || class=$legacy
      if [ "$MODE" = swapped ]; then
        if [ "$pool" = md0 ]; then class=$legacy; else class=$platform; fi
      fi
      # The first read is the classless pool the candidate chart rendered.
      if [ "$reads" -eq 1 ] || [ "$MODE" = unmigrated ]; then
        jq --null-input '{metadata:{generation:1,annotations:{}},spec:{values:{version:"v1.35"}},status:{observedGeneration:1,conditions:[{type:"Ready",status:"True"}]}}'
        return
      fi
      [ "$MODE" != refused ] || annotations='{"workerclasses.cozystack.io/migration":"Unresolvable: talos: unknown field"}'
      [ "$MODE" != collision ] || annotations='{"workerclasses.cozystack.io/migration":"ClassCollision: legacy-x holds another spec"}'
      # The controller records a transient valuesFrom read error as a
      # ValuesReferences refusal and retries; this one clears on the next read.
      if [ "$MODE" = values-transient ] && [ "$pool" = md0 ] && [ "$reads" -eq 2 ]; then
        jq --null-input '{metadata:{generation:1,annotations:{"workerclasses.cozystack.io/migration":"ValuesReferences: the server was unable to return a response in the time allotted"}},spec:{values:{version:"v1.35"}},status:{observedGeneration:1,conditions:[{type:"Ready",status:"True"}]}}'
        return
      fi
      if [ "$MODE" = values-stuck ]; then
        jq --null-input '{metadata:{generation:1,annotations:{"workerclasses.cozystack.io/migration":"ValuesReferences: secrets \"pool-values\" is forbidden"}},spec:{values:{version:"v1.35"}},status:{observedGeneration:1,conditions:[{type:"Ready",status:"True"}]}}'
        return
      fi
      local observed=$generation
      [ "$MODE" != unreconciled ] || observed=1
      jq --null-input --arg class "$class" --argjson g "$generation" --argjson o "$observed" --argjson a "$annotations" '{metadata:{generation:$g,annotations:$a},spec:{values:{workerClassName:$class,version:"v1.35",substrate:"kubevirt"}},status:{observedGeneration:$o,conditions:[{type:"Ready",status:"True"}]}}' ;;
    *' get workerclasses.cozystack.io '*)
      jq --null-input --arg p "$platform" --arg l "$legacy" '{items:[{metadata:{name:$p},spec:{bootstrap:"talos",talos:{version:"v1.13.12"}}},{metadata:{name:$l},spec:{bootstrap:"talos",talos:{version:"v1.13.12",schematicID:"abc"},kernelModules:[]}}]}' ;;
    *) echo "unexpected synthetic request: $args" >&2; return 1 ;;
  esac
}
rc=0
cozy_worker_upgrade_migrated example || rc=$?
[ "$rc" -ne 0 ] || echo migrated
cd /
rm -rf "$work"
exit "$rc"
