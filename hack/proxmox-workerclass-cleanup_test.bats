#!/usr/bin/env bats

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"

prepare_cleanup() {
  cleanup_tmp=$(mktemp -d)
  export COZY_PROXMOX_WORKDIR="$cleanup_tmp/work"
  export CLEANUP_CALLS="$cleanup_tmp/calls"
  mkdir -p "$COZY_PROXMOX_WORKDIR" "$cleanup_tmp/bin"
  : > "$CLEANUP_CALLS"
  printf 'suite-class-uid\n' > "$COZY_PROXMOX_WORKDIR/proxmox-e2e-workerclass.uid"
  printf 'suite-class-uid\n' > "$COZY_PROXMOX_WORKDIR/proxmox-e2e-writes-complete.uid"
  cat > "$cleanup_tmp/bin/kubectl" <<'STUB'
#!/bin/sh
printf '%s\n' "$*" >> "$CLEANUP_CALLS"
case "$*" in
 *"delete kubernetesnodes.apps.cozystack.io"*) [ "${FAIL_POOL_DELETE:-false}" != true ] ;;
 *"patch workerclass"*)
   while [ "$1" != --patch ]; do shift; done
   shift
   printf '%s' "$1" | jq --exit-status --arg uid "${ACTUAL_CLASS_UID:-suite-class-uid}" --argjson finalizers "${ACTUAL_FINALIZERS:-[\"cozystack.io/workerclass-in-use\"]}" '.[0].op == "test" and .[0].path == "/metadata/uid" and .[0].value == $uid and .[1].op == "test" and .[1].path == "/metadata/finalizers" and .[1].value == $finalizers' >/dev/null ;;
 *"get helmreleases"*) printf '%s\n' "${REMAINING_POOLS:-}" ;;
esac
STUB
  chmod +x "$cleanup_tmp/bin/kubectl"
  PATH="$cleanup_tmp/bin:$PATH"
  . "$REPO_ROOT/hack/e2e-chainsaw/_lib/proxmox-cleanup.sh"
}

cleanup_rc() {
  rc=0
  cozy_cleanup_proxmox_suite test tenant-e2eproxmox 2>/dev/null || rc=$?
}

@test "suite class cleanup follows completed pool deletion and checks its UID" {
  prepare_cleanup
  cleanup_rc
  [ "$rc" -eq 0 ]
  [ "$(wc -l < "$CLEANUP_CALLS" | tr -d ' ')" = 6 ]
  sed -n '1p' "$CLEANUP_CALLS" | grep -q '^--context test delete kubernetesnodes.apps.cozystack.io '
  sed -n '4p' "$CLEANUP_CALLS" | grep -q '^--context test get helmreleases '
  sed -n '5p' "$CLEANUP_CALLS" | grep -q 'delete workerclass e2e-proxmox-worker .*--wait=false'
  sed -n '6p' "$CLEANUP_CALLS" | grep -q 'patch workerclass e2e-proxmox-worker .*test.*metadata/uid.*suite-class-uid.*test.*metadata/finalizers.*cozystack.io/workerclass-in-use.*remove'
  [ ! -s "$COZY_PROXMOX_WORKDIR/proxmox-e2e-workerclass.uid" ]
  rm -rf "$cleanup_tmp"
}

@test "the kubeconfig is passed to every call after the context" {
  prepare_cleanup
  rc=0
  cozy_cleanup_proxmox_suite test tenant-e2eproxmox /stand/kubeconfig 2>/dev/null || rc=$?
  [ "$rc" -eq 0 ]
  if grep -v '^--context test --kubeconfig /stand/kubeconfig ' "$CLEANUP_CALLS"; then
    echo 'FAIL: a call did not name the context and kubeconfig'
    false
  fi
  rm -rf "$cleanup_tmp"
}

@test "failed pool deletion cannot release a class" {
  prepare_cleanup
  FAIL_POOL_DELETE=true
  export FAIL_POOL_DELETE
  cleanup_rc
  unset FAIL_POOL_DELETE
  [ "$rc" -ne 0 ]
  grep -q 'delete kubernetesnodes.apps.cozystack.io' "$CLEANUP_CALLS"
  if grep -q 'patch workerclass\|delete workerclass' "$CLEANUP_CALLS"; then
    echo 'FAIL: the class was touched after a failed pool deletion'
    false
  fi
  rm -rf "$cleanup_tmp"
}

@test "remaining pool releases prevent class cleanup" {
  prepare_cleanup
  REMAINING_POOLS=pool-release
  export REMAINING_POOLS
  cleanup_rc
  unset REMAINING_POOLS
  [ "$rc" -ne 0 ]
  grep -q 'delete kubernetesnodes.apps.cozystack.io' "$CLEANUP_CALLS"
  if grep -q 'patch workerclass\|delete workerclass' "$CLEANUP_CALLS"; then
    echo 'FAIL: the class was touched while pool releases remained'
    false
  fi
  rm -rf "$cleanup_tmp"
}

@test "without a class UID created by this suite cleanup does not touch classes" {
  prepare_cleanup
  : > "$COZY_PROXMOX_WORKDIR/proxmox-e2e-workerclass.uid"
  cleanup_rc
  [ "$rc" -eq 0 ]
  if grep -q 'patch workerclass\|delete workerclass' "$CLEANUP_CALLS"; then
    echo 'FAIL: a class this suite did not record was touched'
    false
  fi
  rm -rf "$cleanup_tmp"
}

@test "foreign class UID prevents finalizer removal" {
  prepare_cleanup
  ACTUAL_CLASS_UID=foreign-class-uid
  export ACTUAL_CLASS_UID
  cleanup_rc
  unset ACTUAL_CLASS_UID
  [ "$rc" -ne 0 ]
  [ -s "$COZY_PROXMOX_WORKDIR/proxmox-e2e-workerclass.uid" ]
  grep -q 'patch workerclass' "$CLEANUP_CALLS"
  rm -rf "$cleanup_tmp"
}

@test "another finalizer prevents removal of the suite finalizer" {
  prepare_cleanup
  ACTUAL_FINALIZERS='["cozystack.io/workerclass-in-use","example.com/other"]'
  export ACTUAL_FINALIZERS
  cleanup_rc
  unset ACTUAL_FINALIZERS
  [ "$rc" -ne 0 ]
  [ -s "$COZY_PROXMOX_WORKDIR/proxmox-e2e-workerclass.uid" ]
  grep -q 'patch workerclass' "$CLEANUP_CALLS"
  rm -rf "$cleanup_tmp"
}

@test "interrupted suite retains its class despite completed pool deletion" {
  prepare_cleanup
  : > "$COZY_PROXMOX_WORKDIR/proxmox-e2e-writes-complete.uid"
  cleanup_rc
  [ "$rc" -ne 0 ]
  grep -q 'get helmreleases' "$CLEANUP_CALLS"
  if grep -q 'patch workerclass\|delete workerclass' "$CLEANUP_CALLS"; then
    echo 'FAIL: an interrupted suite released its class'
    false
  fi
  rm -rf "$cleanup_tmp"
}
