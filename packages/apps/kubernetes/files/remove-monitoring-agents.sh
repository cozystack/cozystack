#!/bin/sh
set -eu

: "${NAMESPACE:?}" "${HELMRELEASE:?}" "${OPERATOR_HELMRELEASE:?}" "${DEADLINE_SECONDS:?}" "${TENANT_KUBECONFIG:?}"
POLL_INTERVAL="${POLL_INTERVAL:-5}"
deadline=$(( $(date +%s) + DEADLINE_SECONDS ))
error_file=$(mktemp)
trap 'rm -f "$error_file"' EXIT
state_path='jsonpath={.metadata.name}{"|"}{.metadata.uid}{"|"}{.metadata.resourceVersion}{"|"}{.spec.suspend}{"|"}{.metadata.deletionTimestamp}'

kube() {
  timeout 10s kubectl --context "${KUBE_CONTEXT:-}" --namespace "$NAMESPACE" "$@"
}

read_release() {
  kube get helmreleases.helm.toolkit.fluxcd.io "$1" --ignore-not-found --output "$state_path"
}

parse_state() {
  IFS='|' read -r resource_name uid resource_version suspended deleting <<EOF
$1
EOF
  if [ -z "$uid" ] || [ -z "$resource_version" ]; then
    echo "Incomplete identity for HelmRelease $NAMESPACE/$resource_name" >&2
    return 1
  fi
  if [ "$suspended" = true ]; then
    echo "HelmRelease $NAMESPACE/$resource_name is suspended; resume it before migrating" >&2
    return 1
  fi
}

retry_conflict() {
  cat "$error_file" >&2
  grep -q -F '(Conflict)' "$error_file" || return 1
  sleep "$POLL_INTERVAL"
}

wait_for_vmagent() {
  tenant_context=$(kubectl --kubeconfig "$TENANT_KUBECONFIG" --context "" config current-context) || return 1
  if [ -z "$tenant_context" ]; then
    echo "Tenant kubeconfig has no context" >&2
    return 1
  fi
  # Helm can purge release history after a deletion timeout, before finalization.
  while :; do
    agent=$(timeout 10s kubectl --kubeconfig "$TENANT_KUBECONFIG" --context "$tenant_context" \
      --namespace cozy-monitoring get vmagents.operator.victoriametrics.com vmagent --ignore-not-found --output name) || return 1
    [ -n "$agent" ] || return 0
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "VMAgent cozy-monitoring/vmagent not confirmed gone after ${DEADLINE_SECONDS}s; keeping the operator" >&2
      return 1
    fi
    sleep "$POLL_INTERVAL"
  done
}

remove_release() {
  target=$1
  expected_uid=$2
  requested=false
  while :; do
    state=$(read_release "$target") || return 1
    if [ -z "$state" ]; then
      echo "HelmRelease $NAMESPACE/$target is gone"
      return 0
    fi
    parse_state "$state" || return 1
    if [ "$uid" != "$expected_uid" ]; then
      echo "HelmRelease $NAMESPACE/$target was replaced; refusing to remove its replacement" >&2
      return 1
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      echo "HelmRelease $NAMESPACE/$target not confirmed gone after ${DEADLINE_SECONDS}s" >&2
      return 1
    fi
    if [ -z "$deleting" ] && [ "$requested" = false ]; then
      # The legacy hook strips finalizers; the live operator must finalize instead.
      patch="{\"metadata\":{\"uid\":\"$uid\",\"resourceVersion\":\"$resource_version\"},\"spec\":{\"uninstall\":{\"disableHooks\":true,\"disableWait\":false,\"keepHistory\":false,\"deletionPropagation\":\"background\"}}}"
      if ! state=$(kube patch helmreleases.helm.toolkit.fluxcd.io "$target" --type=merge --patch "$patch" --output "$state_path" 2> "$error_file"); then
        retry_conflict || return 1
        continue
      fi
      parse_state "$state" || return 1
      if [ "$uid" != "$expected_uid" ] || [ -n "$deleting" ]; then
        echo "HelmRelease $NAMESPACE/$target changed during migration" >&2
        return 1
      fi
      if ! printf '{"apiVersion":"v1","kind":"DeleteOptions","preconditions":{"uid":"%s","resourceVersion":"%s"}}\n' "$uid" "$resource_version" |
        kube delete --raw "/apis/helm.toolkit.fluxcd.io/v2/namespaces/$NAMESPACE/helmreleases/$target" --filename - 2> "$error_file"; then
        retry_conflict || return 1
        continue
      fi
      requested=true
    fi
    sleep "$POLL_INTERVAL"
  done
}

operator_state=$(read_release "$OPERATOR_HELMRELEASE")
agents_state=$(read_release "$HELMRELEASE")
if [ -n "$operator_state" ]; then
  parse_state "$operator_state"
  operator_uid=$uid
  if [ -n "$agents_state" ] && [ -n "$deleting" ]; then
    echo "Operator HelmRelease is already deleting; recover it before migrating agents" >&2
    exit 1
  fi
elif [ -n "$agents_state" ]; then
  echo "Agents still exist without their operator; recover the operator before migrating" >&2
  exit 1
fi
if [ -n "$agents_state" ]; then
  parse_state "$agents_state"
  remove_release "$HELMRELEASE" "$uid"
fi
if [ -n "$operator_state" ]; then
  wait_for_vmagent
  remove_release "$OPERATOR_HELMRELEASE" "$operator_uid"
fi
