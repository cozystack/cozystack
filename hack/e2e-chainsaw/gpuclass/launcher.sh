#!/bin/bash
# Usage: launcher.sh record|check|diagnose
#
# Observes the first virt-launcher pod of vm-instance-gpu and reports what it
# saw: the recorded UID, the current pods, and the state of their compute
# container. It states no cause.
#
# record   stores the launcher's UID in a ConfigMap of the tenant namespace.
# check    prints the recorded launcher pod as JSON, or fails with the
#          observation when that pod is gone: absent, deleted, or in phase
#          Succeeded or Failed (KubeVirt's PodIsDown).
# diagnose reports the observation and exits 0, for a step's catch.
set -uo pipefail

mode=${1:?record, check or diagnose}
case "$mode" in record|check|diagnose) ;; *) echo "unknown mode: $mode" >&2; exit 2 ;; esac
namespace=tenant-test-gpu
budget=${LAUNCHER_READ_BUDGET:-4}

# kubectl's own deadline stays below the kill ceiling so that kubectl reports
# its error before timeout cuts it off.
kube() {
  timeout -k 1 "$budget" kubectl --namespace "$namespace" --request-timeout="$((budget > 1 ? budget - 1 : 1))s" "$@"
}

read_failure() {
  printf 'failed with exit status %s' "$1"
}

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  if [ "$mode" = diagnose ]; then
    exit 0
  fi
  exit 1
}

program='
  def launchers: [.items[] | select(.metadata.annotations["kubevirt.io/ephemeral-provisioning"] == null)];
  def gone: .metadata.deletionTimestamp != null or (.status.phase | IN("Succeeded", "Failed"));
  def compute: (.status.containerStatuses // [] | map(select(.name == "compute")) | .[0].state // {}) as $s |
    if $s.terminated != null then "terminated reason=\($s.terminated.reason // "") exitCode=\($s.terminated.exitCode) message=\($s.terminated.message // "")"
    elif $s.running != null then "running"
    elif $s.waiting != null then "waiting"
    else "unreported" end;
'
selector=kubevirt.io=virt-launcher,app.kubernetes.io/instance=vm-instance-gpu

if [ "$mode" = record ]; then
  pods=$(kube get pods --selector="$selector" --output=json) || {
    rc=$?
    fail "cannot read the virt-launcher pods of $namespace: $(read_failure "$rc")"
  }
  count=$(printf '%s\n' "$pods" | jq --raw-output "$program"'launchers | length') || fail "cannot parse the virt-launcher pods"
  [ "${count:-0}" = 1 ] || fail "expected exactly one virt-launcher pod to record, found ${count:-0}"
  uid=$(printf '%s\n' "$pods" | jq --raw-output "$program"'launchers[0].metadata.uid') || fail "cannot parse the virt-launcher pods"
  kube create configmap first-launcher --from-literal=uid="$uid" || fail "cannot record the launcher"
  exit 0
fi

problem=""
recorded=""
pods=""
recorded_view=""
pods_unreadable=""
recorded=$(kube get configmap first-launcher --ignore-not-found --output=jsonpath='{.data.uid}') || {
  rc=$?
  recorded=""
  recorded_view=unreadable
  problem="cannot read the recorded launcher: kubectl get configmap first-launcher $(read_failure "$rc")"
}
pods=$(kube get pods --selector="$selector" --output=json) || {
  rc=$?
  pods=""
  pods_unreadable=1
  problem="${problem:+$problem; }cannot read the virt-launcher pods of $namespace: $(read_failure "$rc")"
}
if [ -z "$problem" ] && [ -z "$recorded" ]; then
  problem="no launcher was recorded yet in configmap first-launcher"
fi

mine=""
if [ -z "$problem" ]; then
  if ! mine=$(printf '%s\n' "$pods" | jq --compact-output --arg uid "$recorded" "$program"'launchers | map(select(.metadata.uid == $uid)) | .[0] // empty'); then
    problem="cannot parse the virt-launcher pods"
  elif [ -z "$mine" ]; then
    problem="the recorded launcher $recorded is gone: it is not among the current pods"
  elif printf '%s\n' "$mine" | jq --exit-status "$program"'gone' > /dev/null; then
    problem="the recorded launcher $recorded is gone: it is deleted or in phase Succeeded or Failed"
  fi
fi

if [ -n "$problem" ] || [ "$mode" = diagnose ]; then
  printf 'recorded launcher: %s\n' "${recorded_view:-${recorded:-none}}" >&2
  if [ -n "$pods_unreadable" ]; then
    printf 'current virt-launcher pods: unreadable\n' >&2
  elif [ -n "$pods" ]; then
    printf '%s\n' "$pods" | jq --raw-output "$program"'
      if (launchers | length) == 0 then "current virt-launcher pods: none"
      else launchers[] | "current virt-launcher pod: uid=\(.metadata.uid) phase=\(.status.phase) deletionTimestamp=\(.metadata.deletionTimestamp // "none") compute=\(compute)" end' >&2
  fi
fi
if [ -n "$problem" ]; then
  fail "$problem"
fi
if [ "$mode" = diagnose ]; then
  printf 'the recorded launcher %s is not gone\n' "$recorded" >&2
  exit 0
fi
printf '%s\n' "$mine"
