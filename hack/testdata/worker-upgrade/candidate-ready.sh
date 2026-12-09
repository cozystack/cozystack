#!/usr/bin/env bash
set -euo pipefail
. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
work=$1
SOURCE_REVISION=sha256:abc bash hack/testdata/worker-upgrade/app-artifacts.sh "${2:-current}" emit > "$work/artifacts.json"
# -p, not --parents: BSD mkdir, the one macOS ships, rejects the long option.
mkdir -p "$work/_out/cozyreport/snapshots/worker-upgrade"
printf '0\n' > "$work/clock"
export EVENTS="$work/events" CLOCK="$work/clock"
: > "$EVENTS"
date() {
  local tick
  tick=$(cat "$CLOCK")
  printf '%s\n' "$((tick + 1000))" > "$CLOCK"
  printf '%s\n' "$tick"
}
sleep() { :; }
kubectl() {
  local arg
  local args=()
  while [ "$#" -gt 0 ]; do
    arg=$1; shift
    case "$arg" in
      --namespace|--context|--output) shift ;;
      --request-timeout=*) ;;
      *) args+=("$arg") ;;
    esac
  done
  case "${args[*]}" in
    'get ocirepository '*)
      printf '%s\n' '{"metadata":{"generation":1},"status":{"observedGeneration":1,"artifact":{"revision":"sha256:abc"},"conditions":[{"type":"Ready","status":"True"}]}}'
      ;;
    'get ocirepositories,artifactgenerators,externalartifacts --all-namespaces')
      echo app-artifacts >> "$EVENTS"
      cat "$work/artifacts.json"
      ;;
    *) echo "unexpected kubectl ${args[*]}" >&2; return 1 ;;
  esac
}
cd "$work"
cozy_worker_upgrade_candidate_ready synthetic sha256:abc
