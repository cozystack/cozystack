#!/usr/bin/env bats

load test_helper

CHART="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)/packages/system/monitoring-agents"

setup() {
  strict_setup
  state=$(mktemp --directory)
  mkdir "$state/bin"
  : > "$state/calls"
  cat > "$state/bin/kubectl" <<'STUB'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$STATE/calls"
case "$*" in
  *" get "*)
    if [ -e "$STATE/forbidden" ]; then
      echo 'Forbidden: cannot get vmagents' >&2
      exit 1
    fi
    [ -e "$STATE/present" ] || exit 0
    if [ -e "$STATE/deleted" ]; then
      if [ -e "$STATE/replaced" ]; then
        printf replacement-uid
        exit 0
      fi
      if [ ! -e "$STATE/stuck" ]; then
        mv "$STATE/present" "$STATE/gone"
        exit 0
      fi
    fi
    printf original-uid
    ;;
  *" delete "*)
    cat > "$STATE/delete-options"
    if [ -e "$STATE/delete-fails" ]; then
      echo 'Forbidden: cannot delete vmagents' >&2
      exit 1
    fi
    touch "$STATE/deleted"
    ;;
  *) exit 99 ;;
esac
STUB
  chmod +x "$state/bin/kubectl"
  helm template cozy-monitoring-agents "$CHART" --namespace cozy-monitoring \
    --set victoria-metrics-operator.enabled=true --show-only templates/vm-cleanup-hook.yaml > "$state/rendered.yaml"
  yq --exit-status --unwrapScalar 'select(.kind == "Job") | .spec.template.spec.containers[0].command[2]' \
    "$state/rendered.yaml" > "$state/hook.sh"
}

teardown() {
  rm -rf "$state"
}

run_script() {
  run env STATE="$state" PATH="$state/bin:$PATH" KUBECONFIG=/dev/null \
    NAMESPACE=cozy-monitoring VMAGENT=vmagent DEADLINE_SECONDS=2 POLL_INTERVAL=0.01 \
    timeout 10 sh "$state/hook.sh"
}

@test "an absent VMAgent needs no delete" {
  run_script
  [ "$status" -eq 0 ]
  assert_file_lacks_pattern ' delete ' "$state/calls"
}

@test "the hook waits for the named VMAgent to disappear" {
  touch "$state/present"
  run_script
  [ "$status" -eq 0 ]
  [ -e "$state/gone" ]
  grep --quiet '"uid":"original-uid"' "$state/delete-options"
  grep --quiet '/namespaces/cozy-monitoring/vmagents/vmagent' "$state/calls"
  assert_file_lacks_pattern 'patch|finalizers|--all| list ' "$state/calls"
}

@test "a held finalizer fails without forcing cleanup" {
  touch "$state/present" "$state/stuck"
  run_script
  [ "$status" -ne 0 ]
  [[ "$output" == *"not finalized"* ]]
  [ -e "$state/present" ]
  grep --quiet '"uid":"original-uid"' "$state/delete-options"
  assert_file_lacks_pattern 'patch|finalizers' "$state/calls"
}

@test "Forbidden is not interpreted as successful finalization" {
  touch "$state/forbidden"
  run_script
  [ "$status" -ne 0 ]
  [[ "$output" == *"Forbidden"* ]]
  assert_file_lacks_pattern ' delete ' "$state/calls"
}

@test "a rejected delete blocks uninstall" {
  touch "$state/present" "$state/delete-fails"
  run_script
  [ "$status" -ne 0 ]
  [[ "$output" == *"Forbidden"* ]]
  [ -e "$state/present" ]
}

@test "the hook does not remove a same-name replacement" {
  touch "$state/present" "$state/replaced"
  run_script
  [ "$status" -ne 0 ]
  [[ "$output" == *"replaced"* ]]
  [ "$(grep --count ' delete ' "$state/calls")" -eq 1 ]
}
