#!/usr/bin/env bash
set -euo pipefail
root=$PWD
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
work=$(mktemp -d)
mkdir -p "$work/packages/core/installer" "$work/_out/cozyreport/snapshots/worker-upgrade/before"
cat > "$work/packages/core/installer/values.yaml" <<'JSON'
{"cozystackOperator":{"image":"registry.example.com/operator@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","platformSourceUrl":"oci://registry.example.com/packages","platformSourceRef":"digest=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","helmReleaseInterval":"","variant":"talos"}}
JSON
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
date +%s > "$work/_out/worker-upgrade-before-epoch"
export EVENTS="$work/events" KUBECONFIG="$work/kubeconfig" FAIL_CANDIDATE="${1:-}"
: > "$EVENTS"
helm() {
  case " $* " in
    *' --reset-then-reuse-values '*) ;;
    *) return 1 ;;
  esac
  jq --exit-status '.cozystackOperator | keys == ["image","platformSourceRef","platformSourceUrl"]' _out/worker-upgrade-candidate-values.json >/dev/null || return 1
  echo upgrade >> "$EVENTS"
}
kubectl() {
  case " $* " in *' --context synthetic '*) ;; *) return 1 ;; esac
  case " $* " in *' wait helmreleases '*) return 1 ;; esac
  echo readiness >> "$EVENTS"
}
cozy_worker_upgrade_platform_converged() { echo readiness >> "$EVENTS"; }
cozy_worker_upgrade_candidate_ready() {
  echo candidate-source >> "$EVENTS"
  [ "$FAIL_CANDIDATE" != fail ]
}
cozy_worker_upgrade_controllers_ready() { echo controllers >> "$EVENTS"; }
cozy_worker_upgrade_platform_roots() { echo platform-roots >> "$EVENTS"; }
cozy_worker_upgrade_releases_ready() { echo release-actions >> "$EVENTS"; }
cozy_worker_upgrade_migrated() { echo migration >> "$EVENTS"; }
cozy_worker_upgrade_tenant() { echo tenant >> "$EVENTS"; }
# Modes: after-rolled and stable-rolled replace the custom worker at that
# sample; md0-rolled replaces md0 although the chart defaults did not move;
# moved moves them, so md0 is replaced once and must then hold;
# moved-custom-rolled and moved-md0-again replace a worker on top of that.
cozy_worker_upgrade_talos_defaults_moved() {
  case "$FAIL_CANDIDATE" in moved*) echo version ;; esac
}
cozy_worker_upgrade_md0_settled() { echo md0-settled >> "$EVENTS"; }
cozy_worker_upgrade_snapshot() {
  echo snapshot >> "$EVENTS"
  local sample=${2##*/} part content
  for part in parent md0 custom; do
    mkdir -p "$2/$part"
    content=identity
    case "$FAIL_CANDIDATE:$sample:$part" in
      after-rolled:after:custom|stable-rolled:stable:custom|md0-rolled:after:md0|md0-rolled:stable:md0) content=replaced ;;
      moved*:*:md0) content=moved ;;
      moved-custom-rolled:*:custom) content=replaced ;;
    esac
    [ "$FAIL_CANDIDATE:$sample:$part" != moved-md0-again:stable:md0 ] || content='moved again'
    printf '%s\n' "$content" > "$2/$part/identity"
  done
  template_metadata "$2"
}
sleep() { echo interval >> "$EVENTS"; }
cozy_worker_upgrade_default_create() { echo default-create >> "$EVENTS"; }
rc=0
cd "$work"
cozy_worker_upgrade_apply example > "$work/output" 2>&1 || rc=$?
[ -z "${APPLY_OUTPUT:-}" ] || cp "$work/output" "$APPLY_OUTPUT"
if [ "$FAIL_CANDIDATE" = stages ]; then
  cat "$work/_out/cozyreport/snapshots/worker-upgrade/apply-stage"
else
  cat "$EVENTS"
  [ ! -e "$work/_out/cozyreport/snapshots/worker-upgrade/talos-defaults-moved.txt" ] || cat "$work/_out/cozyreport/snapshots/worker-upgrade/talos-defaults-moved.txt"
  [ ! -e "$work/_out/cozyreport/snapshots/worker-upgrade/verified" ] || echo verified
fi
cd "$root"
rm -rf "$work"
exit "$rc"
