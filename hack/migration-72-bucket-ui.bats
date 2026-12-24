#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for platform migration 72 --> 73 (drop the ui value from every
# Bucket that has it switched on, now that the bucket chart deploys no UI).
#
# Four properties are pinned here:
#
#  1. THE RIGHT RELEASES. The fleet list uses the selector cozystack-api finds
#     Bucket applications with, across all namespaces. The fake kubectl refuses
#     any other list instead of answering it with nothing, because an empty
#     fleet is a legitimate answer: a mistyped selector would otherwise stay
#     green and leave every bucket as it was.
#
#  2. ONLY ui=true, AND EXACTLY THIS PATCH. A release holding ui=true is
#     patched, in its own namespace, with exactly
#     {"spec":{"values":{"ui":null}}}. A release holding ui=false is not: this
#     hook runs before the chart changes, and the previous chart would deploy
#     the UI the tenant switched off. It is named in the Job log instead. A
#     release without the key, without spec.values, or with a spec.values that
#     is not an object is left alone.
#
#  3. FAIL CLOSED ON THE LIST. A failed list aborts before the version stamp.
#
#  4. FAIL CLOSED ON THE PATCH. Migrations never re-run, so a swallowed patch
#     error would stamp past a bucket that keeps its stale value.
#
# These drive the real migration script end-to-end against a fake kubectl
# (hack/testdata/migration-72-bucket-ui/), mocking only the cluster boundary.
#
# SHELL. Production runs the migration under /bin/sh = busybox ash, by path, so
# run_migration() runs it by path inside the migrations image's own pinned base
# with jq added, --network none. See hack/migration-54-redis-adopt.bats for the
# full reasoning; it applies unchanged.
#
# cozytest.sh's awk parser recognizes only @test blocks and a bare `}` on its own
# line, rewriting the latter into `return 0` + `}`. A helper whose exit status
# matters must capture it and `return` it by hand before its closing brace.
#
# Run with: hack/cozytest.sh hack/migration-72-bucket-ui.bats
# -----------------------------------------------------------------------------

load test_helper

FAKEBIN="$PWD/hack/testdata/migration-72-bucket-ui"
MIG_DIR="$PWD/packages/core/platform/images/migrations/migrations"
SELECTOR='apps.cozystack.io/application.kind=Bucket,apps.cozystack.io/application.group=apps.cozystack.io'
DROP='{"spec":{"values":{"ui":null}}}'

ALPINE=$(sed -n 's/^FROM \(alpine:[^ ]*\).*$/\1/p' \
  "$PWD/packages/core/platform/images/migrations/Dockerfile" | head -1)

TESTIMG="cozystack-migration72-test:$(printf '%s' "$ALPINE" | sed 's/[^a-zA-Z0-9]/-/g')"

# run_in_image <command...> -- run a command in the test image against the fake
# kubectl, with $WORK mounted at /work.
run_in_image() {
  _run_in_image_rc=0
  docker run --rm --network none \
    --user "$(id -u):$(id -g)" \
    -v "$MIG_DIR:/migrations:ro" \
    -v "$FAKEBIN:/fakebin:ro" \
    -v "$WORK:/work" \
    -e PATH=/fakebin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    -e FAKE_CMDLOG=/work/cmdlog \
    -e NAMESPACE="${NAMESPACE-}" \
    -e FAKE_HRS="${FAKE_HRS-}" \
    -e FAKE_LIST_FAIL="${FAKE_LIST_FAIL-}" \
    -e FAKE_PATCH_FAIL="${FAKE_PATCH_FAIL-}" \
    "$TESTIMG" "$@" || _run_in_image_rc=$?
  return "$_run_in_image_rc"
}

run_migration() {
  run_in_image "/migrations/$1"
  return $?
}

# build_test_image bakes the test's packages onto the pinned base. Its status
# is docker build's, so a failed build fails whoever called it.
build_test_image() {
  docker build -q -t "$TESTIMG" - >/dev/null <<DOCKERFILE
FROM $ALPINE
RUN apk add --no-cache jq
DOCKERFILE
}

# Build the image once per file, before any test runs. Tests in a file run in
# parallel under `bats -j`, and concurrent uncached builds of one tag replace
# each other's image, so a sibling's `docker run` could find the tag missing
# and fall back to a pull. Without docker, prep() reports why.
setup_file() {
  docker info >/dev/null 2>&1 || return 0
  build_test_image
  return 0
}

prep() {
  docker info >/dev/null 2>&1 || {
    echo "docker is required: these tests run migration 72 inside a jq-enabled" >&2
    echo "build of $ALPINE, the migrations image's base." >&2
    return 1
  }
  # setup_file built it already; this only builds when the file runs without
  # bats' setup_file, one test at a time.
  docker image inspect "$TESTIMG" >/dev/null 2>&1 || build_test_image
  chmod +x "$FAKEBIN/kubectl"
  WORK=$(mktemp -d)
  export FAKE_CMDLOG="$WORK/cmdlog"
  : > "$FAKE_CMDLOG"
  export NAMESPACE=cozy-system
  export FAKE_HRS=""
  unset FAKE_LIST_FAIL FAKE_PATCH_FAIL || true
  return 0
}

# patch_for <ns> <name> -- the merge-patch body sent for that release, from its
# `PATCH <ns> <name> <json>` cmdlog line. Used only for its stdout.
patch_for() {
  grep -E "^PATCH $1 $2 " "$FAKE_CMDLOG" | head -1 | cut -d' ' -f4-
}

# listed_with_selector -- the fleet list was made once, with the exact selector.
listed_with_selector() {
  _n=$(grep -cxF -- "KUBECTL get helmreleases.helm.toolkit.fluxcd.io --all-namespaces -l $SELECTOR -o json" "$FAKE_CMDLOG")
  [ "$_n" -eq 1 ]
  return $?
}

# --- 1 and 2. the right releases, only ui=true, exactly this patch -----------

@test "removes ui where it is on and leaves every other release alone" {
  prep
  export FAKE_HRS='tenant-root bucket-on {"ui":true,"users":{}}
tenant-a bucket-on {"ui":true}
tenant-a bucket-off {"ui":false,"users":{"app":{}}}
tenant-b bucket-plain {"locking":true}
tenant-b bucket-novalues -
tenant-c bucket-str {"ui":"true"}
tenant-c bucket-null {"ui":null}
tenant-d bucket-bad "oops"'
  rc=0
  run_migration 72 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]
  listed_with_selector

  [ "$(grep -cE '^PATCH ' "$FAKE_CMDLOG")" -eq 2 ]
  [ "$(patch_for tenant-root bucket-on)" = "$DROP" ]
  [ "$(patch_for tenant-a bucket-on)" = "$DROP" ]
  # A patch sent without its namespace would land in the Job's own namespace.
  [ "$(grep -cE '^PATCH <none> ' "$FAKE_CMDLOG")" -eq 0 ]

  # Whatever is not exactly true stays, and is named with what it holds.
  grep -qF -- 'Keeping ui=false on Bucket tenant-a/bucket-off:' "$WORK/out"
  grep -qF -- 'Keeping ui="true" on Bucket tenant-c/bucket-str:' "$WORK/out"
  grep -qF -- 'Keeping ui=null on Bucket tenant-c/bucket-null:' "$WORK/out"
  [ "$(grep -c '^Keeping ui=' "$WORK/out")" -eq 3 ]

  grep -qxF -- "STAMP 73" "$FAKE_CMDLOG"
  rm -rf "$WORK"
}

@test "an empty fleet stamps 73 without patching anything" {
  prep
  export FAKE_HRS=""
  rc=0
  run_migration 72 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]
  # The list was really made, with the right selector: an empty answer to a
  # list that never happened would look the same from here.
  listed_with_selector
  [ "$(grep -cE '^PATCH ' "$FAKE_CMDLOG")" -eq 0 ]
  grep -qxF -- "STAMP 73" "$FAKE_CMDLOG"
  rm -rf "$WORK"
}

# --- 3. fail closed on the list ----------------------------------------------

@test "a failing fleet list aborts before stamping" {
  prep
  export FAKE_HRS='tenant-root bucket-on {"ui":true}'
  export FAKE_LIST_FAIL=1
  rc=0
  run_migration 72 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  [ "$(grep -cE '^PATCH ' "$FAKE_CMDLOG")" -eq 0 ]
  [ "$(grep -cE '^STAMP ' "$FAKE_CMDLOG")" -eq 0 ]
  rm -rf "$WORK"
}

# --- 4. fail closed on the patch ---------------------------------------------

@test "a failed patch aborts before stamping" {
  prep
  export FAKE_HRS='tenant-root bucket-on {"ui":true}
tenant-a bucket-on {"ui":true}'
  export FAKE_PATCH_FAIL=1
  rc=0
  run_migration 72 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  # The abort is the patch's: it was attempted, and nothing after it was.
  [ "$(grep -c ' patch helmreleases' "$FAKE_CMDLOG")" -eq 1 ]
  grep -qF -- "KUBECTL -n tenant-root patch helmreleases.helm.toolkit.fluxcd.io bucket-on " "$FAKE_CMDLOG"
  [ "$(grep -cE '^STAMP ' "$FAKE_CMDLOG")" -eq 0 ]
  rm -rf "$WORK"
}
