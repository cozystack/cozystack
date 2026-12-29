#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for platform migration 73 --> 74 (freeze ComputePlane).
#
# The migration branches on whether a ComputePlane module release exists: it
# freezes the module on a pinned source and keeps every module release from the
# tenant chart's prune, or removes the platform side. See
# packages/core/platform/images/migrations/migrations/73 for the mechanism.
#
# The requirement behind it is docs/deprecating-applications.md: removing an
# application must not take the instances people created with it. Here the
# stake is higher than a release going not ready, because a pruned module
# release uninstalls the cluster it deployed.
#
# FAIL CLOSED is pinned for each path: a failed fleet scan, a failed read of the
# source OCIRepository, a source with no digest to freeze on, a failed patch, a
# failed annotate or a failed delete must stop the migration before it stamps
# the version, because migrations never re-run.
#
# The harness (docker, jq baked onto the migrations base image, the explicit
# `return` in run_migration) is the one hack/migration-55-fluxcd-orphan.bats
# describes; see there for why each piece is load-bearing.
#
# Run with: hack/cozytest.sh hack/migration-73-computeplane-freeze.bats
# -----------------------------------------------------------------------------

load test_helper

FAKEBIN="$PWD/hack/testdata/migration-73-computeplane"
MIG_DIR="$PWD/packages/core/platform/images/migrations/migrations"
ALPINE=$(sed -n 's/^FROM \(alpine:[^ ]*\).*$/\1/p' \
  "$PWD/packages/core/platform/images/migrations/Dockerfile" | head -1)
TESTIMG="cozystack-migration73-test:$(printf '%s' "$ALPINE" | sed 's/[^a-zA-Z0-9]/-/g')"
CHART=cozystack-computeplane-application-kubevirt-computeplane
WORKROOT="${TMPDIR:-/tmp}/cozy-migration-73-$$"

cozy_cleanup() {
  rm -rf "$WORKROOT"
  return 0
}
# What the fake's live source carries: a spec.ref.digest pin, and the manifest
# digest its status.artifact.revision resolves a tag ref to.
SPEC_DIGEST=sha256:1111111111111111111111111111111111111111111111111111111111111111
RESOLVED_DIGEST=sha256:2222222222222222222222222222222222222222222222222222222222222222

run_migration() {
  _run_migration_rc=0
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
    -e FAKE_OCIREPO_REF="${FAKE_OCIREPO_REF-}" \
    -e FAKE_OCIREPO_READ_FAIL="${FAKE_OCIREPO_READ_FAIL-}" \
    -e FAKE_PATCH_FAIL="${FAKE_PATCH_FAIL-}" \
    -e FAKE_DELETE_FAIL="${FAKE_DELETE_FAIL-}" \
    -e FAKE_ANNOTATE_FAIL="${FAKE_ANNOTATE_FAIL-}" \
    "$TESTIMG" "/migrations/$1" || _run_migration_rc=$?
  return "$_run_migration_rc"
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
    echo "docker is required: these tests run migration 73 inside a jq-enabled" >&2
    echo "build of $ALPINE, the migrations image's base." >&2
    return 1
  }
  # setup_file built it already; this only builds when the file runs without
  # bats' setup_file, one test at a time.
  docker image inspect "$TESTIMG" >/dev/null 2>&1 || build_test_image
  chmod +x "$FAKEBIN/kubectl"
  mkdir -p "$WORKROOT"
  WORK=$(mktemp -d "$WORKROOT/XXXXXX")
  export FAKE_CMDLOG="$WORK/cmdlog"
  : > "$FAKE_CMDLOG"
  export NAMESPACE=cozy-system
  export FAKE_HRS=""
  unset FAKE_LIST_FAIL FAKE_OCIREPO_REF FAKE_OCIREPO_READ_FAIL FAKE_PATCH_FAIL FAKE_DELETE_FAIL FAKE_ANNOTATE_FAIL || true
  return 0
}

cmdlog_line() {
  grep -nE -- "$1" "$FAKE_CMDLOG" | head -1 | cut -d: -f1
}

@test "with a ComputePlane it freezes the module on the live digest, keeps every module release and deletes nothing" {
  prep
  # tenant-b's release lost its label and tenant-c's renders from an unknown
  # chart: either mark alone has to be enough to keep a cluster. The cluster
  # and pool releases the module renders carry neither mark and are left to it.
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane
tenant-b computeplane $CHART -
tenant-c computeplane some-old-chart ComputePlane
tenant-a computeplane-cluster cozystack-computeplane-application-kubevirt-kubernetes -
tenant-a kubernetes-nodes-computeplane-cluster-md0 cozystack-computeplane-application-kubevirt-kubernetes-nodes KubernetesNodes
tenant-a kubernetes-dev cozystack-kubernetes-application-kubevirt-kubernetes Kubernetes"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  # The frozen source is a copy: the url, the pull secret and the interval come
  # from the live OCIRepository, the digest is the one it is pinned to, nothing
  # owns it, and it carries the deletion guardrail the original has.
  grep -qE "^APPLY-OCIREPO cozystack-packages-computeplane $SPEC_DIGEST oci://registry.example.org/cozystack/cozystack-packages registry-creds 5m verify=cosign owners=0 nodelete=1$" "$FAKE_CMDLOG"

  # The application is repointed at it, kept from the prune and disowned.
  grep -qE "^PATCH-PACKAGESOURCE keep=1 source=1 disown=1 managed=1$" "$FAKE_CMDLOG"
  grep -qE "^PATCH-PACKAGE$" "$FAKE_CMDLOG"

  # Without the keep annotation the tenant chart, which no longer renders the
  # module release, prunes it and Flux uninstalls the cluster behind it.
  grep -qE "^ANNOTATE-HR tenant-a computeplane keep=1$" "$FAKE_CMDLOG"
  grep -qE "^ANNOTATE-HR tenant-b computeplane keep=1$" "$FAKE_CMDLOG"
  grep -qE "^ANNOTATE-HR tenant-c computeplane keep=1$" "$FAKE_CMDLOG"
  [ "$(grep -cE '^ANNOTATE-HR ' "$FAKE_CMDLOG")" -eq 3 ] || { echo "a release other than a module release was annotated" >&2; return 1; }

  # A kept release must already have a chart to render from.
  _src=$(cmdlog_line "^PATCH-PACKAGESOURCE ")
  _ann=$(cmdlog_line "^ANNOTATE-HR ")
  [ "$_src" -lt "$_ann" ] || { echo "a module release was kept before its source was frozen" >&2; return 1; }

  # Freezing must not remove anything: the clusters keep running off it.
  if grep -qE "^DELETE-" "$FAKE_CMDLOG"; then echo "unexpected delete while freezing" >&2; return 1; fi
  grep -qF "STAMP 74" "$FAKE_CMDLOG"
  rm -rf "$WORK"
}

@test "with a tag ref it freezes on the digest the tag resolved to" {
  prep
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane"
  export FAKE_OCIREPO_REF=tag
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  # A tag can move under the frozen copy, so the pin is the manifest digest the
  # tag resolved to, not the tag itself and not the tarball checksum.
  grep -qE "^APPLY-OCIREPO cozystack-packages-computeplane $RESOLVED_DIGEST oci://registry.example.org/cozystack/cozystack-packages registry-creds 5m verify=cosign owners=0 nodelete=1$" "$FAKE_CMDLOG"
  grep -qE "^ANNOTATE-HR tenant-a computeplane keep=1$" "$FAKE_CMDLOG"
  grep -qF "STAMP 74" "$FAKE_CMDLOG"
  rm -rf "$WORK"
}

@test "a source with no digest to freeze on aborts before repointing, keeping and stamping" {
  prep
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane"
  export FAKE_OCIREPO_REF=unresolved
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  if grep -qE "^(APPLY-|PATCH-|ANNOTATE-)" "$FAKE_CMDLOG"; then echo "unexpected action with nothing to freeze on" >&2; return 1; fi
  if grep -qF "STAMP" "$FAKE_CMDLOG"; then echo "unexpected STAMP with nothing to freeze on" >&2; return 1; fi
  rm -rf "$WORK"
}

@test "with no ComputePlane it removes the platform side, Package first, and freezes nothing" {
  prep
  export FAKE_HRS="tenant-a kubernetes-dev cozystack-kubernetes-application-kubevirt-kubernetes Kubernetes
tenant-a kubernetes-nodes-dev-md0 cozystack-kubernetes-nodes-application-kubevirt-kubernetes-nodes KubernetesNodes"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -eq 0 ]

  # wait=1, not merely first in the log: the client has to block until the
  # Package is gone, or an in-flight reconcile re-creates what follows it here.
  _pkg=$(cmdlog_line "^DELETE-PACKAGE cozystack.computeplane-application wait=1$")
  _rd=$(cmdlog_line "^DELETE-HR cozy-system computeplane-rd$")
  _ad=$(cmdlog_line "^DELETE-APPDEF computeplane$")
  _sec=$(cmdlog_line "^DELETE-SECRETS cozy-system owner=helm,name=computeplane-rd$")
  [ -n "$_pkg" ] && [ -n "$_rd" ] && [ -n "$_ad" ] && [ -n "$_sec" ] || { echo "missing cleanup step: pkg=$_pkg rd=$_rd appdef=$_ad secrets=$_sec" >&2; return 1; }
  [ "$_pkg" -lt "$_rd" ] || { echo "computeplane-rd deleted before its Package" >&2; return 1; }

  # Nothing is pinned or kept on a cluster that never ran the module.
  if grep -qE "^(APPLY-OCIREPO|PATCH-|ANNOTATE-)" "$FAKE_CMDLOG"; then echo "unexpected freeze with no ComputePlane" >&2; return 1; fi
  grep -qF "STAMP 74" "$FAKE_CMDLOG"
  rm -rf "$WORK"
}

@test "a failing fleet scan aborts before touching anything and before stamping" {
  prep
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane"
  export FAKE_LIST_FAIL="Error from server (Timeout): the server was unable to return a response in the time allotted"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  # A scan read as empty would take the removal branch on a cluster that runs
  # a ComputePlane.
  [ "$rc" -ne 0 ]
  if grep -qE "^(APPLY-|PATCH-|ANNOTATE-|DELETE-)" "$FAKE_CMDLOG"; then echo "unexpected action after failed fleet scan" >&2; return 1; fi
  if grep -qF "STAMP" "$FAKE_CMDLOG"; then echo "unexpected STAMP after failed fleet scan" >&2; return 1; fi
  rm -rf "$WORK"
}

@test "a failing read of the source OCIRepository aborts before repointing and before stamping" {
  prep
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane"
  export FAKE_OCIREPO_READ_FAIL="Error from server (Forbidden): ocirepositories.source.toolkit.fluxcd.io \"cozystack-packages\" is forbidden"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  if grep -qE "^(APPLY-|PATCH-|ANNOTATE-)" "$FAKE_CMDLOG"; then echo "unexpected action after failed OCIRepository read" >&2; return 1; fi
  if grep -qF "STAMP" "$FAKE_CMDLOG"; then echo "unexpected STAMP after failed OCIRepository read" >&2; return 1; fi
  rm -rf "$WORK"
}

@test "a failing patch aborts before keeping and before stamping" {
  prep
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane"
  export FAKE_PATCH_FAIL="Error from server (Conflict): the object has been modified"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  if grep -qE "^ANNOTATE-" "$FAKE_CMDLOG"; then echo "a module release was kept with no frozen source behind it" >&2; return 1; fi
  if grep -qF "STAMP" "$FAKE_CMDLOG"; then echo "unexpected STAMP after failed patch" >&2; return 1; fi
  rm -rf "$WORK"
}

@test "one module release that cannot be kept aborts before stamping" {
  prep
  # The loop runs in a pipeline's subshell, where a failure is easy to lose:
  # stamping here would let the upgrade prune tenant-b's release and uninstall
  # its cluster, with the migration recorded as done.
  export FAKE_HRS="tenant-a computeplane $CHART ComputePlane
tenant-b computeplane $CHART ComputePlane
tenant-c computeplane $CHART ComputePlane"
  export FAKE_ANNOTATE_FAIL="tenant-b/computeplane"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  if grep -qF "STAMP" "$FAKE_CMDLOG"; then echo "unexpected STAMP with a module release left unkept" >&2; return 1; fi
  rm -rf "$WORK"
}

@test "a failing cleanup delete aborts before stamping" {
  prep
  export FAKE_HRS=""
  export FAKE_DELETE_FAIL="Error from server (InternalError): etcdserver: request timed out"
  rc=0
  run_migration 73 >"$WORK/out" 2>&1 || rc=$?
  cat "$WORK/out"; cat "$FAKE_CMDLOG"
  [ "$rc" -ne 0 ]
  if grep -qF "STAMP" "$FAKE_CMDLOG"; then echo "unexpected STAMP after failed delete" >&2; return 1; fi
  rm -rf "$WORK"
}
