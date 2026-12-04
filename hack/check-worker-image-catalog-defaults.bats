#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Ties the kubernetes-nodes chart's default Talos image to the kubernetes-worker-image
# catalog's default golden. The two live in independently edited files:
#
#   packages/apps/kubernetes-nodes/values.yaml      talos.{schematicID,version}
#   packages/system/kubernetes-worker-image/values.yaml   images[], storageClass
#
# A worker pool that opts in with `osImage.builtin: {}` resolves the golden it
# clones from the POOL chart's talos defaults, then requires the catalog to hold a
# matching (schematicID, version) — packages/apps/kubernetes-nodes/templates/
# nodegroup.yaml fails the whole render when it does not. So a one-sided Talos bump
# silently breaks every fresh install using osImage.builtin, and nothing catches it
# until a ~95-minute e2e run does.
#
# The StorageClass is the same trap from the other direction: the render also
# rejects a group whose storageClass differs from its golden's, because across
# classes CDI either falls back to a host-assisted copy over the pod network or
# leaves the clone to the CSI driver. Bumping one file's default alone brings
# that guard down on the default path.
#
# Both checks are cheap and exact, which is the point — they turn a slow, remote
# e2e failure into a local one-second unit test.
#
# Compatible with both `bats` directly and the in-repo cozytest.sh runner, which
# runs each @test in a fresh subshell with `set -u` and does not honor bats
# setup()/teardown().

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
APP_VALUES="$REPO_ROOT/packages/apps/kubernetes-nodes/values.yaml"
CATALOG_VALUES="$REPO_ROOT/packages/system/kubernetes-worker-image/values.yaml"

@test "worker image catalog holds a golden for the pool chart's default Talos (schematicID, version)" {
  sid=$(yq '.talos.schematicID' "$APP_VALUES")
  ver=$(yq '.talos.version' "$APP_VALUES")
  [ -n "$sid" ] && [ "$sid" != "null" ]
  [ -n "$ver" ] && [ "$ver" != "null" ]

  # Any entry may match — the catalog is a list of flavors, not an ordered pair.
  if ! yq '.images[] | .schematicID + " " + .version' "$CATALOG_VALUES" \
       | grep -qxF "$sid $ver"; then
    echo "packages/apps/kubernetes-nodes/values.yaml defaults to Talos:" >&2
    echo "  schematicID: $sid" >&2
    echo "  version:     $ver" >&2
    echo "but the kubernetes-worker-image catalog has no matching images[] entry:" >&2
    yq '.images[] | "  - " + .schematicID + " " + .version' "$CATALOG_VALUES" >&2
    echo "Every worker pool using 'osImage.builtin: {}' would fail to render." >&2
    echo "Add the pair to the catalog, or bump both files together." >&2
    return 1
  fi
}

@test "worker image catalog golden shares the pool chart's default StorageClass" {
  sid=$(yq '.talos.schematicID' "$APP_VALUES")
  ver=$(yq '.talos.version' "$APP_VALUES")
  app_sc=$(yq '.storageClass' "$APP_VALUES")

  # The golden's effective class is its own override when set, else the catalog
  # default — mirroring how the pool chart resolves its class.
  entry_sc=$(SID="$sid" VER="$ver" yq \
    '.images[] | select(.schematicID == strenv(SID) and .version == strenv(VER)) | .storageClass' \
    "$CATALOG_VALUES")
  if [ -z "$entry_sc" ] || [ "$entry_sc" = "null" ]; then
    entry_sc=$(yq '.storageClass' "$CATALOG_VALUES")
  fi

  if [ "$app_sc" != "$entry_sc" ]; then
    echo "StorageClass mismatch on the default osImage.builtin path:" >&2
    echo "  packages/apps/kubernetes-nodes/values.yaml storageClass:  $app_sc" >&2
    echo "  kubernetes-worker-image golden effective storageClass:    $entry_sc" >&2
    echo "The tenant render refuses a pool whose storageClass differs from" >&2
    echo "its golden's. Keep the two defaults in step." >&2
    return 1
  fi
}

# -----------------------------------------------------------------------------
# Second family of default-drift guards: the Talos <-> Kubernetes support matrix.
# A pool reaches a Talos release through `talos.version` or through
# `osImage.builtin.version` / `osImage.factory.version`, and the table in
# templates/_helpers.tpl has to be consulted for whichever one the pool boots.
#
# A kubevirt pool is checked against the release osImage resolves to, and a
# proxmox pool, which refuses osImage, against talos.version.
# hack/kubernetes-nodes-talos-matrix.bats renders the refusals; the guards below
# cover what it does not: that both call sites stay wired, that every version the
# schema offers is one some known Talos row can accept, and that the kubernetes
# chart's default version is one the default Talos row accepts.

NODES_TEMPLATE="$REPO_ROOT/packages/apps/kubernetes-nodes/templates/nodegroup.yaml"
NODES_SCHEMA="$REPO_ROOT/packages/apps/kubernetes-nodes/values.schema.json"

@test "the support matrix is consulted for the image-resolved Talos version, not only talos.version" {
  calls=$(grep -c 'include "kubernetes-nodes.assertTalosSupportsKubernetes"' "$NODES_TEMPLATE" || true)
  if [ "$calls" -lt 2 ]; then
    echo "nodegroup.yaml calls the Talos support-matrix guard $calls time(s); it needs one for talos.version on proxmox and one for the release a kubevirt pool's osImage resolves to" >&2
    echo "without the second call a kubevirt pool boots an unsupported Talos minor with no render failure" >&2
    return 1
  fi
  # And the kubevirt call must be fed the RESOLVED version: passing talos.version
  # there would satisfy the count above while ignoring the pool's osImage override.
  if ! grep -q '"talosVersion" \$reqVersion' "$NODES_TEMPLATE"; then
    echo "the kubevirt call does not pass \$reqVersion, so a pool's osImage override is never checked against the matrix" >&2
    return 1
  fi
}

# A version the schema offers but no matrix row lists would be refused with every
# Talos release the chart knows, so the schema would offer a version no pool on a
# known Talos can render. A version outside the default row is legitimate when
# another row lists it.
@test "the default Talos minor has a matrix row and every Kubernetes version the schema offers is listed by a known Talos row" {
  ver=$(yq '.talos.version' "$APP_VALUES")
  minor=$(printf '%s\n' "$ver" | grep -oE '^v[0-9]+\.[0-9]+')
  [ -n "$minor" ]

  helpers="$REPO_ROOT/packages/apps/kubernetes-nodes/templates/_helpers.tpl"
  # Each row is a Helm dict literal: `"v1.13" (list "v1.31" "v1.32" ...)`.
  rows=$(grep -oE '"v[0-9]+\.[0-9]+" \(list [^)]*\)' "$helpers" || true)
  row=$(printf '%s\n' "$rows" | grep -E "^\"${minor}\" " || true)
  if [ -z "$row" ]; then
    echo "the Talos support matrix in $helpers has no row for ${minor}, the default talos.version ($ver)" >&2
    echo "an unlisted Talos minor passes the guard unchecked, so the guard means nothing on the shipped defaults" >&2
    return 1
  fi

  # Capture the enum first and refuse an empty read: iterating straight over the
  # command substitution cannot tell "no versions" from "that query found nothing",
  # so a renamed or relocated property would run the loop zero times and report
  # success.
  enum=$(yq -r '.properties.version.enum[]' "$NODES_SCHEMA" || true)
  if [ -z "$enum" ]; then
    echo "could not read .properties.version.enum from $NODES_SCHEMA" >&2
    echo "the enum was renamed, moved, or the file relocated; this guard cannot check the matrix without it" >&2
    return 1
  fi
  for k in $enum; do
    case "$rows" in
      *"\"$k\""*) ;;
      *)
        echo "values.schema.json offers version $k, but no Talos row in the support matrix lists it:" >&2
        printf '%s\n' "$rows" | sed 's/^/  /' >&2
        echo "either a row is stale or the enum gained a version no known Talos release supports" >&2
        return 1 ;;
    esac
  done
}

# `make update` in packages/apps/kubernetes rewrites the cluster default to the
# newest minor it writes; outside this row, a pool that follows the default
# cluster's version is refused until it sets a Talos release of its own.
@test "the kubernetes chart's default version is in the default Talos release's matrix row" {
  k8s=$(yq '.version' "$REPO_ROOT/packages/apps/kubernetes/values.yaml")
  [ -n "$k8s" ]
  [ "$k8s" != null ]
  minor=$(yq '.talos.version' "$APP_VALUES" | grep -oE '^v[0-9]+\.[0-9]+')
  [ -n "$minor" ]
  row=$(grep -oE "\"${minor}\" \\(list [^)]*\\)" "$REPO_ROOT/packages/apps/kubernetes-nodes/templates/_helpers.tpl" || true)
  case "$row" in
    *"\"$k8s\""*) ;;
    *)
      echo "packages/apps/kubernetes defaults to $k8s, which the Talos $minor row does not list: [$row]" >&2
      return 1 ;;
  esac
}
