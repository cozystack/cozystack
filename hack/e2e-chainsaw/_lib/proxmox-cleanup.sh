#!/bin/sh
# Sourced by the Chainsaw suite, whose scripts run under /bin/sh, and by the
# workflow teardown, so it must stay POSIX.

cozy_cleanup_proxmox_suite() {
  _cozy_namespace="${2:?namespace required}"
  _cozy_rc=0
  set -- --context "${1:?context required}" ${3:+--kubeconfig "$3"}
  kubectl "$@" delete kubernetesnodes.apps.cozystack.io --namespace "$_cozy_namespace" --all --ignore-not-found --wait=true --timeout=5m || _cozy_rc=1
  kubectl "$@" delete kubernetes.apps.cozystack.io --namespace "$_cozy_namespace" --all --ignore-not-found --wait=true --timeout=5m || _cozy_rc=1
  kubectl "$@" delete tenant.apps.cozystack.io e2eproxmox --namespace tenant-root --ignore-not-found --wait=true --timeout=5m || _cozy_rc=1
  [ "$_cozy_rc" -eq 0 ] || return "$_cozy_rc"
  _cozy_remaining=$(kubectl "$@" get helmreleases --namespace "$_cozy_namespace" --selector apps.cozystack.io/application.kind=KubernetesNodes --output name) || return 1
  if [ -n "$_cozy_remaining" ]; then
    echo 'pool HelmReleases remain; retaining the suite WorkerClass' >&2
    return 1
  fi
  _cozy_uid_file="${COZY_PROXMOX_WORKDIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}}/proxmox-e2e-workerclass.uid"
  if [ ! -s "$_cozy_uid_file" ]; then
    echo 'no suite-created WorkerClass UID recorded; leaving classes untouched' >&2
    return 0
  fi
  _cozy_uid=$(cat "$_cozy_uid_file")
  _cozy_complete="${_cozy_uid_file%workerclass.uid}writes-complete.uid"
  if [ ! -s "$_cozy_complete" ] || [ "$(cat "$_cozy_complete")" != "$_cozy_uid" ]; then
    echo 'suite writes did not complete; retaining the suite WorkerClass for operator cleanup' >&2
    return 1
  fi
  case "$_cozy_uid" in *[!a-zA-Z0-9-]*|'') echo 'invalid suite WorkerClass UID; retaining the class' >&2; return 1 ;; esac
  # The caller has finished all suite writes. Completed pool deletion alone
  # would not exclude a concurrent admission request that has not persisted yet.
  kubectl "$@" delete workerclass e2e-proxmox-worker --ignore-not-found --wait=false || return 1
  kubectl "$@" patch workerclass e2e-proxmox-worker --type=json --patch "[{\"op\":\"test\",\"path\":\"/metadata/uid\",\"value\":\"$_cozy_uid\"},{\"op\":\"test\",\"path\":\"/metadata/finalizers\",\"value\":[\"cozystack.io/workerclass-in-use\"]},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/0\"}]" || return 1
  : > "$_cozy_uid_file"
}
