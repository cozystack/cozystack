#!/usr/bin/env bats

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"

prepare() {
  strict_setup
  STATE=$(mktemp --directory)
  export STATE
  export KUBECONFIG="$STATE/management-kubeconfig"
  : > "$STATE/calls"
  printf 'current-context: management-unit\n' > "$KUBECONFIG"
  printf 'current-context: tenant-unit\n' > "$STATE/tenantkubeconfig-toggle"
  cat > "$STATE/mocks.sh" <<'MOCKS'
timeout() { shift 3; "$@"; }
sleep() { echo 'unexpected wait retry' >&2; exit 1; }
kubectl() {
  printf '%s\n' "$*" >> "$STATE/calls"
  skip=
  for a in "$@"; do
    if [ -n "$skip" ]; then skip=; continue; fi
    case "$a" in
      --kubeconfig|--context|--namespace) skip=1 ;;
      -*) ;;
      get|describe|patch|wait|config) break ;;
      *) echo "kubectl mock: '$a' precedes the verb" >&2; return 1 ;;
    esac
  done
  case " $* " in
    *' -n '*|*' -o '*|*' --all '*|*' --all-namespaces '*|*' delete '*)
      echo 'unexpected unscoped operation or abbreviated flag' >&2; return 1 ;;
  esac
  case " $* " in
    *' --kubeconfig tenantkubeconfig-toggle --context tenant-unit '*) ;;
    *" --kubeconfig $KUBECONFIG --context management-unit "*) ;;
    *) echo 'missing explicit kubeconfig/context pair' >&2; return 1 ;;
  esac
  case "$*" in
    *cozy-victoria-metrics-operator*'helmrelease '*|*'helmrelease kubernetes-toggle-cozy-victoria-metrics-operator'*)
      echo 'the separate operator release no longer exists' >&2; return 1 ;;
    *'patch '*"\"enabled\":false"*) touch "$STATE/off" ;;
    *'get hr '*kubernetes-toggle-monitoring-agents*)
      [ ! -e "$STATE/off" ] || return 1
      case "$*" in
        *install.strategy.name*) printf 'RetryOnFailure@True' ;;
        *status.history*)
          case "$MODE" in
            history-read-error) echo 'history API read failed' >&2; return 1 ;;
            failed-action) printf 'deployed\nfailed\nsuperseded\n' ;;
            *) printf 'deployed\nsuperseded\n' ;;
          esac ;;
      esac ;;
    *'get helmrelease kubernetes-toggle '*)
      case "$*" in
        *observedGeneration*)
          if [ "$MODE" = stalled ]; then printf '8|8|False|True'; else printf '8|8|True|'; fi ;;
        *) printf '7' ;;
      esac ;;
    *'wait '*vmagent/vmagent*)
      [ "$MODE" != missing-vmagent ] || return 1 ;;
    *'wait '*clusterrole/*)
      [ "$MODE" != missing-rbac ] || return 1 ;;
    *'wait '*deployment/victoria-metrics-operator*)
      [ "$MODE" != missing-operator ] || return 1 ;;
    *'get customresourcedefinition vmagents.operator.victoriametrics.com '*)
      if [ "$MODE" = missing-crd ]; then echo 'retained CRD is missing' >&2; return 1; fi
      printf 'customresourcedefinition/vmagents.operator.victoriametrics.com\n' ;;
    *'get '*vmagent/vmagent*|*'get '*clusterrole/*|*'get '*deployment/victoria-metrics-operator*)
      [ -e "$STATE/off" ] || return 1
      if [ "$MODE" = read-error ]; then echo 'cleanup API read failed' >&2; return 1; fi
      case "$MODE:$*" in
        leftover-vmagent:*vmagent/vmagent*) printf 'vmagent/vmagent\n' ;;
        leftover-rbac:*clusterrole/*) printf 'clusterrole/monitoring:cozy-monitoring:vmagent-vmagent\n' ;;
        leftover-operator:*deployment/victoria-metrics-operator*) printf 'deployment/victoria-metrics-operator\n' ;;
      esac ;;
  esac
  return 0
}
MOCKS
}

run_toggle() {
  rm --force "$STATE/off"
  status=0
  bash -eu -c '
    cd "$1"
    export MODE="$2"
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    . "$STATE/mocks.sh"
    cd "$STATE"
    cozy_assert_monitoring_agents_removal toggle
  ' _ "$REPO_ROOT" "${1:-healthy}" > "$STATE/out" 2>&1 || status=$?
  cat "$STATE/out"
}

@test "combined monitoring toggle proves resources existed and checks named cleanup with retained CRDs" {
  prepare
  run_toggle
  [ "$status" -eq 0 ]
  grep --quiet 'patch .*"enabled":true,"valuesOverride":{"vmagent":{"extraRemoteWrite":\[{"url":' "$STATE/calls"
  grep --quiet 'wait .*vmagent/vmagent' "$STATE/calls"
  grep --quiet 'wait .*clusterrole/monitoring:cozy-monitoring:vmagent-vmagent' "$STATE/calls"
  grep --quiet 'wait .*deployment/victoria-metrics-operator' "$STATE/calls"
  grep --quiet 'get .*vmagent/vmagent' "$STATE/calls"
  grep --quiet 'get .*clusterrole/monitoring:cozy-monitoring:vmagent-vmagent' "$STATE/calls"
  grep --quiet 'get .*deployment/victoria-metrics-operator' "$STATE/calls"
  grep --quiet 'get customresourcedefinition vmagents.operator.victoriametrics.com' "$STATE/calls"
  [ "$(grep --count 'get helmrelease kubernetes-toggle .*observedGeneration' "$STATE/calls")" -eq 2 ]
  grep --quiet 'get hr .*kubernetes-toggle-monitoring-agents .*status.history' "$STATE/calls"
  rm --recursive --force "$STATE"
}

@test "a failed action or unreadable history prevents disabling monitoring" {
  prepare
  local scenario
  for scenario in failed-action history-read-error; do
    run_toggle "$scenario"
    [ "$status" -ne 0 ]
    [ ! -e "$STATE/off" ]
    case "$scenario" in
      failed-action) grep --quiet --fixed-strings 'carries a failed or uninstalled Snapshot' "$STATE/out" ;;
      history-read-error) grep --quiet --fixed-strings 'Reading .status.history' "$STATE/out" ;;
    esac
  done
  rm --recursive --force "$STATE"
}

@test "a stalled upgrade diagnoses the selected management target without disabling monitoring" {
  prepare
  run_toggle stalled
  [ "$status" -ne 0 ]
  [ ! -e "$STATE/off" ]
  grep --quiet --fixed-strings 'stalled while applying generation' "$STATE/out"
  grep --quiet 'describe helmrelease kubernetes-toggle' "$STATE/calls"
  rm --recursive --force "$STATE"
}

@test "a missing positive control prevents disabling monitoring" {
  prepare
  local scenario
  for scenario in missing-vmagent missing-rbac missing-operator; do
    run_toggle "$scenario"
    [ "$status" -ne 0 ]
    [ ! -e "$STATE/off" ]
  done
  rm --recursive --force "$STATE"
}

@test "leftover named VMAgent RBAC or operator workload fails the toggle" {
  prepare
  local scenario
  for scenario in leftover-vmagent leftover-rbac leftover-operator; do
    run_toggle "$scenario"
    [ "$status" -ne 0 ]
    grep --quiet --fixed-strings 'left objects in the tenant cluster' "$STATE/out"
  done
  rm --recursive --force "$STATE"
}

@test "an API read failure is not successful cleanup" {
  prepare
  run_toggle read-error
  [ "$status" -ne 0 ]
  grep --quiet --fixed-strings 'cleanup API read failed' "$STATE/out"
  rm --recursive --force "$STATE"
}

@test "missing retained CRDs fail the toggle" {
  prepare
  run_toggle missing-crd
  [ "$status" -ne 0 ]
  grep --quiet --fixed-strings 'retained CRD is missing' "$STATE/out"
  rm --recursive --force "$STATE"
}
