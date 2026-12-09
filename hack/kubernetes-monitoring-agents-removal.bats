#!/usr/bin/env bats

load test_helper

SCRIPT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)/packages/apps/kubernetes/files/remove-monitoring-agents.sh"

setup() {
  strict_setup
  state=$(mktemp --directory)
  mkdir "$state/bin"
  : > "$state/calls"
  cat > "$state/bin/kubectl" <<'STUB'
#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$STATE/calls"
case " $* " in
  *' config current-context '*) printf 'tenant-unit'; exit 0 ;;
  *' --kubeconfig /tenant/kubeconfig '*)
    case " $* " in
      *' --context tenant-unit '*" get vmagents.operator.victoriametrics.com vmagent "*) ;;
      *) echo 'unexpected guest operation' >&2; exit 99 ;;
    esac
    if [ -e "$STATE/guest-read-error" ]; then
      echo 'guest API unavailable' >&2
      exit 1
    fi
    if [ -e "$STATE/guest-present" ]; then
      if [ -e "$STATE/guest-stuck" ]; then
        printf 'vmagent-uid'
      else
        mv "$STATE/guest-present" "$STATE/guest-gone"
      fi
    fi
    printf 'guest-read\n' >> "$STATE/order"
    exit 0
    ;;
esac
while [ "$#" -gt 0 ]; do
  case "$1" in
    get|patch) verb=$1; name=$3; break ;;
    delete) verb=delete; name=${3##*/}; break ;;
  esac
  shift
done
if [ -e "$STATE/fail-$verb" ]; then
  echo "API $verb failed" >&2
  exit 1
fi
dir="$STATE/$name"
if [ -e "$STATE/conflict-$verb" ]; then
  mv "$STATE/conflict-$verb" "$STATE/conflicted-$verb"
  printf '2' > "$dir/rv"
  echo 'Error from server (Conflict): the object has been modified' >&2
  exit 1
fi
if [ "$verb" = delete ]; then
  cat >> "$STATE/delete-options"
  touch "$dir/deleting"
  printf 'delete %s\n' "$name" >> "$STATE/order"
  exit 0
fi
[ -e "$dir/present" ] || exit 0
if [ "$verb" = get ] && [ -e "$dir/deleting" ] && [ ! -e "$dir/stuck" ]; then
  mv "$dir/present" "$dir/gone"
  exit 0
fi
suspend=false
[ ! -e "$dir/suspended" ] || suspend=true
deleting=""
[ ! -e "$dir/deleting" ] || deleting=2026-01-01T00:00:00Z
rv=1
[ ! -e "$dir/rv" ] || rv=$(cat "$dir/rv")
printf '%s|%s|%s|%s|%s' "$name" "$name-uid" "$rv" "$suspend" "$deleting"
STUB
  chmod +x "$state/bin/kubectl"
  for name in agents operator; do
    mkdir "$state/$name"
  done
}

teardown() {
  rm -rf "$state"
}

run_script() {
  run env STATE="$state" PATH="$state/bin:$PATH" KUBECONFIG=/dev/null \
    NAMESPACE=tenant-test HELMRELEASE=agents OPERATOR_HELMRELEASE=operator TENANT_KUBECONFIG=/tenant/kubeconfig \
    DEADLINE_SECONDS="${DEADLINE_SECONDS:-3}" POLL_INTERVAL=0.01 \
    timeout 10 sh "$SCRIPT"
}

@test "an already completed migration changes nothing" {
  run_script
  [ "$status" -eq 0 ]
  assert_file_lacks_pattern ' (delete|patch) ' "$state/calls"
}

@test "agents are fully removed before the operator is deleted" {
  touch "$state/agents/present" "$state/operator/present"
  run_script
  [ "$status" -eq 0 ]
  [ "$(cat "$state/order")" = "$(printf 'delete agents\nguest-read\ndelete operator')" ]
  [ -e "$state/agents/gone" ]
  [ -e "$state/operator/gone" ]
}

@test "migration disables legacy cleanup hooks and keeps blocking uninstall" {
  touch "$state/agents/present" "$state/operator/present"
  run_script
  [ "$status" -eq 0 ]
  grep --quiet '"disableHooks":true' "$state/calls"
  grep --quiet '"disableWait":false' "$state/calls"
  grep --quiet '"keepHistory":false' "$state/calls"
  grep --quiet '"deletionPropagation":"background"' "$state/calls"
  grep --quiet '"uid":"agents-uid"' "$state/delete-options"
  grep --quiet '"resourceVersion":"1"' "$state/delete-options"
  assert_file_lacks_pattern 'finalizers' "$state/calls"
}

@test "a stuck agents deletion never removes the operator" {
  touch "$state/agents/present" "$state/agents/stuck" "$state/operator/present"
  DEADLINE_SECONDS=1 run_script
  [ "$status" -ne 0 ]
  [ ! -e "$state/operator/deleting" ]
  [[ "$output" == *"not confirmed gone"* ]]
}

@test "an API read failure is not an absent release" {
  touch "$state/fail-get"
  run_script
  [ "$status" -ne 0 ]
  assert_file_lacks_pattern ' (patch|delete) ' "$state/calls"
}

@test "a failed uninstall configuration patch prevents deletion" {
  touch "$state/agents/present" "$state/operator/present" "$state/fail-patch"
  run_script
  [ "$status" -ne 0 ]
  assert_file_lacks_pattern ' delete ' "$state/calls"
}

@test "suspended agents are not orphaned or resumed" {
  touch "$state/agents/present" "$state/agents/suspended" "$state/operator/present"
  run_script
  [ "$status" -ne 0 ]
  assert_file_lacks_pattern ' (patch|delete) ' "$state/calls"
}

@test "a suspended operator prevents agents removal" {
  touch "$state/agents/present" "$state/operator/present" "$state/operator/suspended"
  run_script
  [ "$status" -ne 0 ]
  assert_file_lacks_pattern ' (patch|delete) ' "$state/calls"
}

@test "an interrupted migration resumes after agents have disappeared" {
  touch "$state/operator/present"
  run_script
  [ "$status" -eq 0 ]
  [ "$(cat "$state/order")" = "$(printf 'guest-read\ndelete operator')" ]
}

@test "existing agents without an operator require recovery" {
  touch "$state/agents/present"
  run_script
  [ "$status" -ne 0 ]
  assert_file_lacks_pattern ' (patch|delete) ' "$state/calls"
}

@test "a vanished agents HelmRelease does not hide an unfinished guest finalizer" {
  touch "$state/operator/present" "$state/guest-present" "$state/guest-stuck"
  DEADLINE_SECONDS=1 run_script
  [ "$status" -ne 0 ]
  [ ! -e "$state/operator/deleting" ]
  [[ "$output" == *"VMAgent"*"not confirmed gone"* ]]
}

@test "a guest API error preserves the operator for recovery" {
  touch "$state/operator/present" "$state/guest-read-error"
  run_script
  [ "$status" -ne 0 ]
  [ ! -e "$state/operator/deleting" ]
  [[ "$output" == *"guest API unavailable"* ]]
}

@test "migration resumes once the guest finalizer completes" {
  touch "$state/operator/present" "$state/guest-present"
  run_script
  [ "$status" -eq 0 ]
  [ -e "$state/guest-gone" ]
  [ -e "$state/operator/gone" ]
}

@test "a conflicting patch re-reads the unchanged release identity" {
  touch "$state/agents/present" "$state/operator/present" "$state/conflict-patch"
  run_script
  [ "$status" -eq 0 ]
  grep --quiet '"uid":"agents-uid","resourceVersion":"2"' "$state/delete-options"
  [ -e "$state/operator/gone" ]
}

@test "a conflicting delete revalidates the release before retrying" {
  touch "$state/agents/present" "$state/operator/present" "$state/conflict-delete"
  run_script
  [ "$status" -eq 0 ]
  grep --quiet '"uid":"agents-uid","resourceVersion":"2"' "$state/delete-options"
  [ -e "$state/operator/gone" ]
}

@test "the shipped hook image retries a conflict and exits successfully" {
  command -v docker > /dev/null || { echo 'docker is required for the pinned hook runtime test' >&2; return 1; }
  image=$(cat "$(dirname "$SCRIPT")/../images/kubectl.tag")
  if ! docker image inspect "$image" > /dev/null 2>&1; then
    docker pull "$image"
  fi
  touch "$state/agents/present" "$state/operator/present" "$state/conflict-patch"
  mkdir "$state/tmp"
  run timeout 60 docker run --rm --network none --user "$(id -u):$(id -g)" \
    --volume "$state:/state" --volume "$SCRIPT:/script.sh:ro" \
    --env STATE=/state --env TMPDIR=/state/tmp --env KUBECONFIG=/dev/null --env KUBERNETES_SERVICE_HOST= \
    --env PATH=/state/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    --env NAMESPACE=tenant-test --env HELMRELEASE=agents --env OPERATOR_HELMRELEASE=operator \
    --env TENANT_KUBECONFIG=/tenant/kubeconfig --env DEADLINE_SECONDS=10 --env POLL_INTERVAL=0 \
    --entrypoint /bin/sh "$image" /script.sh
  printf '%s\n' "$output"
  [ "$status" -eq 0 ]
  # -A, dot files included: BSD ls, the one macOS ships, rejects --almost-all.
  remaining=$(ls -A "$state/tmp")
  [ -z "$remaining" ]
  [ -e "$state/agents/gone" ]
  [ -e "$state/operator/gone" ]
  grep --quiet '"uid":"agents-uid","resourceVersion":"2"' "$state/delete-options"
}

@test "a retry waits for an uninstall already in progress" {
  touch "$state/agents/present" "$state/agents/deleting" "$state/operator/present"
  run_script
  [ "$status" -eq 0 ]
  [ "$(cat "$state/order")" = "$(printf 'guest-read\ndelete operator')" ]
}
