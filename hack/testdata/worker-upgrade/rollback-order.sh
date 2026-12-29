#!/usr/bin/env bash
# Runs cozy_worker_upgrade_rollback with stand-ins for the stages that read or
# write the cluster, and prints the stages it ran in order. MODE: empty;
# restored-rolled, rolled-back-rolled or final-rolled, which replace the custom
# worker at that sample; or stages, which prints the last stage recorded.
set -euo pipefail
root=$PWD
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
work=$(mktemp -d)
mkdir -p "$work/hack" "$work/_out/worker-upgrade-baseline/packages/core/installer" "$work/_out/cozyreport/snapshots/worker-upgrade/before"
cp hack/worker-upgrade-inputs.sh "$work/hack/"
cp hack/testdata/worker-upgrade-baseline.json "$work/_out/worker-upgrade-baseline/bundle.json"
printf '%s\n' '{"current-context":"synthetic"}' > "$work/kubeconfig"
for part in parent md0 custom; do
  mkdir -p "$work/_out/cozyreport/snapshots/worker-upgrade/before/$part"
  printf '%s\n' identity > "$work/_out/cozyreport/snapshots/worker-upgrade/before/$part/identity"
done
template_metadata() {
  mkdir -p "$1-observations"
  local pool kind
  for pool in md0 custom; do
    for kind in machinedeployments machinesets; do
      printf '%s\n' '{"labels":{},"annotations":{}}' > "$1-observations/$pool-$kind-template-metadata.json"
    done
  done
}
template_metadata "$work/_out/cozyreport/snapshots/worker-upgrade/before"
export EVENTS="$work/events" KUBECONFIG="$work/kubeconfig" MODE="${1:-}"
: > "$EVENTS"
helm() {
  local all=" $* " values
  case "$all" in *' upgrade installer _out/worker-upgrade-baseline/packages/core/installer '*' --reset-then-reuse-values '*) ;; *) return 1 ;; esac
  values=${all##*--values }
  values=${values%% *}
  [ "$(jq --compact-output . "$values")" = "$(bash hack/worker-upgrade-inputs.sh values _out/worker-upgrade-baseline/bundle.json | jq --compact-output .)" ] || return 1
  echo "installer rollback" >> "$EVENTS"
}
kubectl() {
  case " $* " in *' --context synthetic '*' rollout status deployment/cozystack-operator '*) echo "operator rollout" >> "$EVENTS" ;; *) return 1 ;; esac
}
cozy_worker_upgrade_restore() { echo restore >> "$EVENTS"; }
cozy_worker_upgrade_restored() { echo restored >> "$EVENTS"; }
cozy_worker_upgrade_tenant() { echo tenant >> "$EVENTS"; }
cozy_worker_upgrade_candidate_ready() { echo "sources $2" >> "$EVENTS"; }
cozy_worker_upgrade_platform_converged() { echo "converged $2 $3" >> "$EVENTS"; }
cozy_worker_upgrade_platform_roots() { echo platform-roots >> "$EVENTS"; }
cozy_worker_upgrade_pool_refused() { echo refused >> "$EVENTS"; }
cozy_worker_upgrade_package_released() { echo package >> "$EVENTS"; }
cozy_worker_upgrade_baseline_pool() { echo baseline-pool >> "$EVENTS"; }
cozy_worker_upgrade_snapshot() {
  local sample=${2##*/} part content
  echo "snapshot $sample" >> "$EVENTS"
  for part in parent md0 custom; do
    mkdir -p "$2/$part"
    content=identity
    [ "$MODE:$part" != "$sample-rolled:custom" ] || content=replaced
    printf '%s\n' "$content" > "$2/$part/identity"
  done
  template_metadata "$2"
}
rc=0
cd "$work"
cozy_worker_upgrade_rollback example > "$work/output" 2>&1 || rc=$?
if [ "$MODE" = stages ]; then
  cat "$work/_out/cozyreport/snapshots/worker-upgrade/apply-stage"
else
  cat "$EVENTS"
  [ ! -e "$work/_out/cozyreport/snapshots/worker-upgrade/verified" ] || echo verified
fi
[ "$rc" -eq 0 ] || cat "$work/output" >&2
cd "$root"
rm -rf "$work"
exit "$rc"
