#!/usr/bin/env bash
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
work=$(mktemp -d)
mkdir -p "$work/_out/cozyreport/snapshots/worker-upgrade"
kubectl() {
  case " $* " in *' --context synthetic get deployments,statefulsets,daemonsets --all-namespaces '*) ;; *) return 1 ;; esac
  local items='{"kind":"Deployment","metadata":{"name":"cozystack-api","namespace":"cozy-system","uid":"old-root"}}'
  items+=',{"kind":"Deployment","metadata":{"name":"tenant","namespace":"tenant-test","uid":"tenant-root"}}'
  case "$(cat _out/phase)" in
    after) items+=',{"kind":"StatefulSet","metadata":{"name":"unrelated","namespace":"cozy-other","uid":"new-root"}}' ;;
    # The rollback removes what the candidate added and creates a baseline
    # workload again under another UID.
    rolled-back) items=${items/old-root/recreated-root} ;;
  esac
  printf '{"items":[%s]}\n' "$items"
}
cd "$work"
echo before > _out/phase
cozy_worker_upgrade_platform_before synthetic
echo after > _out/phase
rc=0
cozy_worker_upgrade_platform_roots synthetic || rc=$?
if [ "${1:-}" = rollback ] && [ "$rc" -eq 0 ]; then
  echo rolled-back > _out/phase
  cozy_worker_upgrade_platform_roots synthetic || rc=$?
fi
[ "$rc" -ne 0 ] || jq --raw-output 'map(.uid) | sort | join(" ")' _out/cozyreport/snapshots/worker-upgrade/platform-roots.json
cd /
rm -rf "$work"
exit "$rc"
