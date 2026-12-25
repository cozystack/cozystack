#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Ties the kubernetes-nodes chart's default Talos image to the kubernetes-worker-image
# catalog's default golden. The two live in independently edited files:
#
#   packages/apps/kubernetes-nodes/files/worker-defaults.json  talos.{schematicID,version}
#   packages/system/kubernetes-worker-image/values.yaml   images[], storageClass
#
# A worker pool without a class that stores `osImage.builtin` with a field left
# out, and no Talos setting of its own, resolves the golden it clones from the
# POOL chart's talos defaults, then requires the catalog to hold a matching
# (schematicID, version) — packages/apps/kubernetes-nodes/templates/nodegroup.yaml
# fails the pool's render when it does not. So a one-sided Talos bump breaks such
# pools, and nothing catches it until a ~95-minute e2e run does. A pool with a
# class clones the golden its class names instead.
#
# The StorageClass is the same trap from the other direction: the render also
# rejects a group whose storageClass differs from its golden's, because across
# classes CDI either falls back to a host-assisted copy over the pod network or
# leaves the clone to the CSI driver. Bumping one file's default alone brings
# that guard down on those pools.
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
APP_DEFAULTS="$REPO_ROOT/packages/apps/kubernetes-nodes/files/worker-defaults.json"
CATALOG_VALUES="$REPO_ROOT/packages/system/kubernetes-worker-image/values.yaml"
CLASS_DEFAULTS="$REPO_ROOT/packages/system/kubernetes-worker-classes/files/worker-defaults.json"

@test "worker image catalog holds a golden for the pool chart's default Talos (schematicID, version)" {
  sid=$(yq --unwrapScalar '.talos.schematicID' "$APP_DEFAULTS")
  ver=$(yq --unwrapScalar '.talos.version' "$APP_DEFAULTS")
  [ -n "$sid" ] && [ "$sid" != "null" ]
  [ -n "$ver" ] && [ "$ver" != "null" ]

  # Any entry may match — the catalog is a list of flavors, not an ordered pair.
  if ! yq '.images[] | .schematicID + " " + .version' "$CATALOG_VALUES" \
       | grep -qxF "$sid $ver"; then
    echo "packages/apps/kubernetes-nodes/files/worker-defaults.json defaults to Talos:" >&2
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
  sid=$(yq --unwrapScalar '.talos.schematicID' "$APP_DEFAULTS")
  ver=$(yq --unwrapScalar '.talos.version' "$APP_DEFAULTS")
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
# Second family of default-drift guards on the same chart: the Talos <-> Kubernetes
# support matrix. A pool reaches a Talos release through `talos.version` or through
# `osImage.builtin.version` / `osImage.factory.version`, and the table in
# files/worker-defaults.json has to be consulted for whichever one the pool boots.
#
# hack/kubernetes-nodes-talos-matrix.bats and the chart's
# tests/talos_k8s_support_matrix_test.yaml render the refusals.

NODES_TEMPLATE="$REPO_ROOT/packages/apps/kubernetes-nodes/templates/nodegroup.yaml"
NODES_SCHEMA="$REPO_ROOT/packages/apps/kubernetes-nodes/values.schema.json"

@test "the support matrix is consulted for the image-resolved Talos version, not only talos.version" {
  calls=$(grep -c 'include "kubernetes-nodes.assertTalosSupportsKubernetes"' "$NODES_TEMPLATE" || true)
  if [ "$calls" -lt 2 ]; then
    echo "nodegroup.yaml calls the Talos support-matrix guard $calls time(s); it needs one for talos.version and one for the version osImage.builtin/osImage.factory resolves to" >&2
    echo "without the second call a pool keeps a supported talos.version and still boots an unsupported Talos minor through its image override, with no render failure" >&2
    return 1
  fi
  # And the second call must be fed the RESOLVED version. Passing talos.version
  # twice would satisfy the count above while checking nothing new.
  if ! grep -q '"talosVersion" \$reqVersion' "$NODES_TEMPLATE"; then
    echo "the second support-matrix call does not pass \$reqVersion, so it re-checks the value the first call already checked" >&2
    return 1
  fi
}

@test "every Kubernetes version the schema offers is supported by the platform class's Talos or the pool chart's default Talos" {
  ver=$(yq --unwrapScalar '.talos.version' "$APP_DEFAULTS")
  minor=$(printf '%s\n' "$ver" | grep -oE '^v[0-9]+\.[0-9]+')
  [ -n "$minor" ]

  row=$(MINOR="$minor" yq --output-format=json '.talosKubernetesSupport[strenv(MINOR)]' "$APP_DEFAULTS")
  if [ -z "$row" ] || [ "$row" = null ]; then
    echo "the Talos support matrix in $APP_DEFAULTS has no row for ${minor}, the default talos.version ($ver)" >&2
    echo "an unlisted Talos minor passes the guard unchecked, so the guard means nothing on the shipped defaults" >&2
    return 1
  fi
  class_ver=$(jq --raw-output '.talos.version' "$CLASS_DEFAULTS")
  class_minor=$(printf '%s\n' "$class_ver" | grep -oE '^v[0-9]+\.[0-9]+')
  [ -n "$class_minor" ]
  class_row=$(MINOR="$class_minor" yq --output-format=json '.talosKubernetesSupport[strenv(MINOR)]' "$APP_DEFAULTS")

  # A version neither release supports is refused for a pool on the platform
  # class and for a pool without a class, though the schema offers it. Capture
  # the enum first and refuse an empty read: iterating straight over the command
  # substitution cannot tell "no versions" from "that query found nothing", so a
  # renamed or relocated property would run the loop zero times and report
  # success -- the drift this test exists to catch would be the change that
  # disarms it.
  enum=$(yq -r '.properties.version.enum[]' "$NODES_SCHEMA" || true)
  if [ -z "$enum" ]; then
    echo "could not read .properties.version.enum from $NODES_SCHEMA" >&2
    echo "the enum was renamed, moved, or the file relocated; this guard cannot check the matrix without it" >&2
    return 1
  fi
  for k in $enum; do
    case "$row $class_row" in
      *"\"$k\""*) ;;
      *)
        echo "values.schema.json offers version $k, which neither the platform class's Talos $class_ver nor the pool chart's default Talos $ver supports" >&2
        return 1 ;;
    esac
  done
}

# The platform class talos renders from the worker classes package's copy of
# the Talos defaults, and pools without a class from the pool chart's. The
# matrix is only in the pool chart's copy, so it needs a row for the class's
# release as well.
@test "the support matrix has a row for the Talos release of the platform class" {
  ver=$(jq --raw-output '.talos.version' "$CLASS_DEFAULTS")
  minor=$(printf '%s\n' "$ver" | grep -oE '^v[0-9]+\.[0-9]+')
  [ -n "$minor" ]
  row=$(MINOR="$minor" yq --output-format=json '.talosKubernetesSupport[strenv(MINOR)]' "$APP_DEFAULTS")
  if [ -z "$row" ] || [ "$row" = null ]; then
    echo "the platform class talos runs Talos $ver, and the support matrix in $APP_DEFAULTS has no row for ${minor}" >&2
    echo "an unlisted Talos minor passes the guard unchecked, so no pool on the class is checked" >&2
    return 1
  fi
}

# The e2e install seeds an image-factory mirror for the worker image
# and falls back to the public factory, with only a warning, when the keys it
# reads come back null.
@test "the worker defaults name the Talos image the e2e image-factory mirror seeds" {
  for key in schematicID version; do
    value=$(yq --input-format=json --output-format=yaml --unwrapScalar ".talos.${key}" "$CLASS_DEFAULTS")
    [ -n "$value" ] && [ "$value" != null ] \
      || { echo "talos.${key} is missing from $CLASS_DEFAULTS" >&2; return 1; }
  done
}
