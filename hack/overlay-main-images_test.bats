#!/usr/bin/env bats
# Unit tests for hack/overlay-main-images.sh — the PR-finalize step that points
# packages a PR did NOT rebuild at the current-main images from the
# cozystack-packages:main artifact.
#
# Run from the repo root with `make bats-unit-tests`, or directly with
# `bats hack/overlay-main-images_test.bats`.
#
# Each fixture test builds a throwaway tree: a `packages/` tree on release
# (ghcr/v1.5.0) refs, and a `main/` dir standing in for the extracted
# cozystack-packages:main artifact (root = contents of packages/) on current-main
# (OCIR/:main) refs. $root is the real repo, captured before cd.
#
# Test-level EXIT traps replace Bats' own handler and hide failing TAP results.
# Cleanup follows aborting assertions; see docs/agents/e2e-testing.md.
# Leave the fixture directory before deleting it so the shell retains a cwd.

load test_helper

provider_overlay_fixture() {
  root=$PWD
  w=$BATS_TEST_TMPDIR
  pkg=system/capi-providers-bootstrap
  mkdir --parents "$w/packages/$pkg/files" "$w/packages/$pkg/images" "$w/main/$pkg/files" "$w/main/$pkg/images"
  old='ghcr.io/cozystack/cozystack/cluster-api-bootstrap-provider-kairos:v0.2.1@sha256:aaaa'
  new='registry.example.com/cluster-api-bootstrap-provider-kairos:main@sha256:bbbb'
  printf 'kind: Deployment\nmetadata:\n  name: kairos\nspec:\n  image: %s\n' "$old" > "$w/packages/$pkg/files/bootstrap-components-kairos.yaml"
  printf 'kind: Deployment\nmetadata:\n  name: kairos\nspec:\n  image: %s\n' "$new" > "$w/main/$pkg/files/bootstrap-components-kairos.yaml"
  printf '%s\n' "$old" > "$w/packages/$pkg/images/kairos.tag"
  printf '%s\n' "$new" > "$w/main/$pkg/images/kairos.tag"
  gzip --no-name --stdout "$w/packages/$pkg/files/bootstrap-components-kairos.yaml" > "$w/packages/$pkg/files/components-kairos.gz"
  gzip --no-name --stdout "$w/main/$pkg/files/bootstrap-components-kairos.yaml" > "$w/main/$pkg/files/components-kairos.gz"
  cd "$w"
}

@test "overlays the consumed provider plain gzip and tag as one unit" {
  provider_overlay_fixture
  "$root/hack/overlay-main-images.sh" main '[]'
  grep --fixed-strings --quiet "$new" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$new"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$new" ]
}

@test "rebuilt provider payloads remain authoritative" {
  provider_overlay_fixture
  "$root/hack/overlay-main-images.sh" main '["packages/system/capi-providers-bootstrap"]'
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "touched provider payloads remain authoritative" {
  provider_overlay_fixture
  "$root/hack/overlay-main-images.sh" main '[]' "packages/$pkg"
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "non-ref provider drift keeps plain gzip and tag together" {
  provider_overlay_fixture
  printf '\nreplicas: 2\n' >> "main/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --no-name --stdout "main/$pkg/files/bootstrap-components-kairos.yaml" > "main/$pkg/files/components-kairos.gz"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "a base artifact that predates the provider payload keeps the committed refs" {
  provider_overlay_fixture
  rm "main/$pkg/files/components-kairos.gz" "main/$pkg/files/bootstrap-components-kairos.yaml" "main/$pkg/images/kairos.tag"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

# A broken base artifact is main's defect: it keeps the package on its
# committed refs instead of failing every pull request that finalizes.
@test "a base artifact missing half of the provider payload keeps the committed refs" {
  provider_overlay_fixture
  mv "main/$pkg/files/components-kairos.gz" "$w/held.gz"
  run "$root/hack/overlay-main-images.sh" main '[]'
  [ "$status" -eq 0 ]
  [[ "$output" == *"::warning::"*"bootstrap-components-kairos.yaml"* ]]
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "mismatched main provider plain and gzip keep the committed refs" {
  provider_overlay_fixture
  cp "packages/$pkg/files/components-kairos.gz" "main/$pkg/files/components-kairos.gz"
  run "$root/hack/overlay-main-images.sh" main '[]'
  [ "$status" -eq 0 ]
  [[ "$output" == *"::warning::"*"bootstrap-components-kairos.yaml"* ]]
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "a main provider tag absent from its payload keeps the committed refs" {
  provider_overlay_fixture
  printf '%s\n' 'registry.example.com/cluster-api-bootstrap-provider-kairos:other@sha256:cccc' > "main/$pkg/images/kairos.tag"
  run "$root/hack/overlay-main-images.sh" main '[]'
  [ "$status" -eq 0 ]
  [[ "$output" == *"::warning::"*"kairos.tag"* ]]
  grep --fixed-strings --quiet "$old" "packages/$pkg/files/bootstrap-components-kairos.yaml"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "a pull request provider tag absent from its own payload refuses overlay" {
  provider_overlay_fixture
  printf '%s\n' 'ghcr.io/cozystack/cozystack/cluster-api-bootstrap-provider-kairos:v0.2.2@sha256:cccc' > "packages/$pkg/images/kairos.tag"
  run "$root/hack/overlay-main-images.sh" main '[]'
  [ "$status" -ne 0 ]
  [[ "$output" == *"image tag does not match consumed payload"* ]]
}

@test "mismatched pull request provider plain and gzip refuse overlay" {
  provider_overlay_fixture
  cp "main/$pkg/files/components-kairos.gz" "packages/$pkg/files/components-kairos.gz"
  run "$root/hack/overlay-main-images.sh" main '[]'
  [ "$status" -ne 0 ]
  [[ "$output" == *"incomplete or mismatched image payload"* ]]
}

@test "another image of the provider package does not have to be in the payload" {
  provider_overlay_fixture
  printf '%s\n' 'ghcr.io/cozystack/cozystack/other-provider:v1@sha256:dddd' > "packages/$pkg/images/other.tag"
  printf '%s\n' 'registry.example.com/other-provider:main@sha256:eeee' > "main/$pkg/images/other.tag"
  "$root/hack/overlay-main-images.sh" main '[]'
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$new" ]
}

@test "an invalid current provider gzip refuses overlay" {
  provider_overlay_fixture
  printf 'invalid gzip\n' > "packages/$pkg/files/components-kairos.gz"
  run "$root/hack/overlay-main-images.sh" main '[]'
  [ "$status" -ne 0 ]
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "provider tag drift prevents overlay of its consumed payload" {
  provider_overlay_fixture
  printf '# source contract changed\n%s\n' "$new" > "main/$pkg/images/kairos.tag"
  "$root/hack/overlay-main-images.sh" main '[]'
  gzip --decompress --stdout "packages/$pkg/files/components-kairos.gz" | grep --fixed-strings --quiet "$old"
  [ "$(cat "packages/$pkg/images/kairos.tag")" = "$old" ]
}

@test "finalize does not publish after an image payload integrity failure" {
  root=$PWD
  step=$(yq '.jobs.finalize.steps[] | select(.name == "Overlay base-branch refs for unbuilt packages").run' .github/workflows/pull-requests.yaml)
  [ -n "$step" ]
  mkdir "$BATS_TEST_TMPDIR/hack"
  printf '#!/bin/sh\nexit 1\n' > "$BATS_TEST_TMPDIR/hack/overlay-main-images.sh"
  chmod +x "$BATS_TEST_TMPDIR/hack/overlay-main-images.sh"
  cd "$BATS_TEST_TMPDIR"
  run env BUILD_MATRIX='[]' TALOS_RESULT=skipped KAIROS_WORKER_RESULT=skipped PR_TOUCHED='' bash -c "$step"
  [ "$status" -ne 0 ]
}

@test "overlays an unbuilt unit (.tag) to current-main and reports it" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/foo/images" "$w/main/apps/foo/images"
  echo 'ghcr.io/cozystack/cozystack/foo:v1.5.0@sha256:aaaa' > "$w/packages/apps/foo/images/foo.tag"
  echo 'iad.ocir.io/x/cozystack/foo:main@sha256:bbbb'       > "$w/main/apps/foo/images/foo.tag"
  cd "$w"
  out=$("$root/hack/overlay-main-images.sh" main '[]')
  grep -q 'foo:main@sha256:bbbb' packages/apps/foo/images/foo.tag
  echo "$out" | grep -q 'overlaid=1'
  cd "$root"
  rm -rf "$w"
}

@test "overlays an UNSTAMPED .tag placeholder (bare ref, no key and no digest)" {
  # The shape a newly onboarded first-party image is committed in, before any
  # build has stamped it. Its one line carries no YAML key and no @sha256, so the
  # generic classifier reads it as a non-ref change and the drift guard keeps it,
  # leaving in the tree a reference no registry serves, for every later PR that
  # does not rebuild that package. No EXIT trap here: see the cleanup note at the
  # top of this file; on failure the scratch dir survives for inspection.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/newpkg/images" "$w/main/apps/newpkg/images"
  echo 'ghcr.io/cozystack/cozystack/newpkg:v0.0.0'       > "$w/packages/apps/newpkg/images/newpkg.tag"
  echo 'iad.ocir.io/x/cozystack/newpkg:main@sha256:bbbb' > "$w/main/apps/newpkg/images/newpkg.tag"
  cd "$w"
  out=$("$root/hack/overlay-main-images.sh" main '[]')
  grep -q 'newpkg:main@sha256:bbbb' packages/apps/newpkg/images/newpkg.tag
  echo "$out" | grep -q 'drift=0'
  cd "$root"; rm -rf "$w"
}

@test "keeps a .tag whose NON-ref line differs (the bare-ref rule is scoped, not blanket)" {
  # The bare-ref rule says a whole line that is one ref counts as a ref line in a
  # .tag file. It must not become "every line in a .tag file is a ref": a line
  # the classifier cannot read is still drift, there as anywhere else.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/noted/images" "$w/main/apps/noted/images"
  printf '# pinned by hand, see #1234\nghcr.io/cozystack/cozystack/noted:v1.5.0@sha256:aaaa\n' > "$w/packages/apps/noted/images/noted.tag"
  printf '# pinned by hand, see #5678\niad.ocir.io/x/cozystack/noted:main@sha256:bbbb\n'       > "$w/main/apps/noted/images/noted.tag"
  cd "$w"
  out=$("$root/hack/overlay-main-images.sh" main '[]')
  grep -q 'noted:v1.5.0@sha256:aaaa' packages/apps/noted/images/noted.tag
  echo "$out" | grep -q 'drift=1'
  cd "$root"; rm -rf "$w"
}

@test "overlays a split-form ref (repository/tag/digest, no @sha256 on those lines)" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/split" "$w/main/system/split"
  printf 'image:\n  repository: ghcr.io/cozystack/cozystack/split\n  tag: v1.5.0\n  digest: "sha256:aaaa"\n' > "$w/packages/system/split/values.yaml"
  printf 'image:\n  repository: iad.ocir.io/x/cozystack/split\n  tag: main\n  digest: "sha256:bbbb"\n'      > "$w/main/system/split/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'repository: iad.ocir.io/x/cozystack/split' packages/system/split/values.yaml
  grep -q 'tag: main' packages/system/split/values.yaml
  grep -q 'sha256:bbbb' packages/system/split/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "overlays an image reference in a shared declared extra file" {
  root=$PWD
  w=$BATS_TEST_TMPDIR
  rel=system/multus/templates/multus-daemonset-thick.yml
  mkdir --parents "$w/packages/system/multus/templates" "$w/main/system/multus/templates"
  printf 'kind: DaemonSet\nimage: ghcr.io/cozystack/cozystack/multus:old@sha256:aaaa\n' > "$w/packages/$rel"
  printf 'kind: DaemonSet\nimage: registry.example.com/multus:main@sha256:bbbb\n' > "$w/main/$rel"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  cmp --silent "packages/$rel" "main/$rel"
}

@test "overlays an extra/* unit (outside the per-package build matrix)" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/extra/seaweedfs/images" "$w/main/extra/seaweedfs/images"
  echo 'ghcr.io/cozystack/cozystack/objectstorage-sidecar:v1.5.0@sha256:aaaa' > "$w/packages/extra/seaweedfs/images/objectstorage-sidecar.tag"
  echo 'iad.ocir.io/x/cozystack/objectstorage-sidecar:main@sha256:bbbb'       > "$w/main/extra/seaweedfs/images/objectstorage-sidecar.tag"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'objectstorage-sidecar:main@sha256:bbbb' packages/extra/seaweedfs/images/objectstorage-sidecar.tag
  cd "$root"
  rm -rf "$w"
}

@test "skips a unit the PR rebuilt (its pr-<N>-<sha> ref wins)" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/foo" "$w/main/apps/foo"
  echo 'image: ghcr.io/cozystack/cozystack/foo:v1.5.0@sha256:aaaa' > "$w/packages/apps/foo/values.yaml"
  echo 'image: iad.ocir.io/x/cozystack/foo:main@sha256:bbbb'       > "$w/main/apps/foo/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '["packages/apps/foo"]'
  grep -q 'foo:v1.5.0@sha256:aaaa' packages/apps/foo/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "never overlays core/talos or core/installer (owned by dedicated jobs)" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/core/installer" "$w/main/core/installer" "$w/packages/core/talos" "$w/main/core/talos"
  echo 'image: ghcr.io/cozystack/cozystack/cozystack-operator:v1.5.0@sha256:aaaa' > "$w/packages/core/installer/values.yaml"
  echo 'image: iad.ocir.io/x/cozystack/cozystack-operator:main@sha256:bbbb'       > "$w/main/core/installer/values.yaml"
  echo 'image: ghcr.io/cozystack/cozystack/talos:v1.5.0@sha256:cccc' > "$w/packages/core/talos/values.yaml"
  echo 'image: iad.ocir.io/x/cozystack/talos:main@sha256:dddd'       > "$w/main/core/talos/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'cozystack-operator:v1.5.0@sha256:aaaa' packages/core/installer/values.yaml
  grep -q 'talos:v1.5.0@sha256:cccc' packages/core/talos/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "does not descend into vendored charts/ subtrees" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/bar/charts/sub" "$w/main/system/bar/charts/sub"
  echo 'image: ghcr.io/cozystack/cozystack/sub:v1.5.0@sha256:aaaa' > "$w/packages/system/bar/charts/sub/values.yaml"
  echo 'image: iad.ocir.io/x/cozystack/sub:main@sha256:bbbb'       > "$w/main/system/bar/charts/sub/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'sub:v1.5.0@sha256:aaaa' packages/system/bar/charts/sub/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "keeps the committed ref when a non-ref line differs (drift)" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/drift" "$w/main/system/drift"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/drift:v1.5.0@sha256:aaaa\n' > "$w/packages/system/drift/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/drift:main@sha256:bbbb\n'        > "$w/main/system/drift/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'drift:v1.5.0@sha256:aaaa' packages/system/drift/values.yaml
  grep -q 'tuning: old' packages/system/drift/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "missing artifact directory is a no-op and exits 0" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/foo"
  echo 'image: ghcr.io/cozystack/cozystack/foo:v1.5.0@sha256:aaaa' > "$w/packages/apps/foo/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" does-not-exist '[]'
  grep -q 'foo:v1.5.0@sha256:aaaa' packages/apps/foo/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "preserves a PR-edited non-rebuilt package ref (passed via the touched arg)" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/keycloak" "$w/main/system/keycloak"
  # The PR bumps an upstream image in keycloak. keycloak is NOT a build unit, so
  # it is absent from BUILD_MATRIX; only its image line differs from the artifact.
  # Without the touched arg the overlay would silently revert the PR's bump.
  echo 'image: quay.io/keycloak/keycloak:26.7.0' > "$w/packages/system/keycloak/values.yaml"
  echo 'image: quay.io/keycloak/keycloak:26.6.3' > "$w/main/system/keycloak/values.yaml"
  cd "$w"
  out=$("$root/hack/overlay-main-images.sh" main '[]' 'packages/system/keycloak')
  # The PR's edit wins; the overlay must not touch it.
  grep -q 'keycloak:26.7.0' packages/system/keycloak/values.yaml
  echo "$out" | grep -q 'overlaid=0'
  cd "$root"
  rm -rf "$w"
}

@test "an edited or rebuilt package takes main's pin of a disk pulled by tag it holds bare" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/kn/images" "$w/main/apps/kn/images"
  # <file> <committed ref> <main's ref> <whose ref the overlay must leave>.
  # Only the first is a disk main has and the committed ref does not pin; the
  # others are another disk, a pinned one, one main has not stamped, and an
  # image pulled by digest.
  cat > "$w/cases" <<'EOF'
same ghcr.io/cozystack/cozystack/kairos-worker:v1.35.6-aa ci.example.org/kairos-worker:v1.35.6-aa@sha256:11 main
other-tag ghcr.io/cozystack/cozystack/kairos-worker:v1.35.6-bb ci.example.org/kairos-worker:v1.35.6-aa@sha256:22 committed
pinned ghcr.io/cozystack/cozystack/kairos-worker:v1.35.6-aa@sha256:33 ci.example.org/kairos-worker:v1.35.6-aa@sha256:44 committed
unstamped ghcr.io/cozystack/cozystack/kairos-worker:v1.35.6-aa ci.example.org/kairos-worker:v1.35.6-aa committed
by-digest ghcr.io/cozystack/cozystack/other:v1 ci.example.org/other:v1@sha256:55 committed
EOF
  cd "$w"
  # A fork's disk job succeeds without stamping the ref, so a rebuilt package can
  # hold a bare one too.
  for mode in edited rebuilt; do
    while read -r name committed main whose; do
      printf '%s\n' "$committed" > "packages/apps/kn/images/$name.tag"
      printf '%s\n' "$main" > "main/apps/kn/images/$name.tag"
    done < cases
    case $mode in
      edited) "$root/hack/overlay-main-images.sh" main '[]' 'packages/apps/kn' ;;
      rebuilt) "$root/hack/overlay-main-images.sh" main '["packages/apps/kn"]' ;;
    esac
    while read -r name committed main whose; do
      want=$committed
      if [ "$whose" = main ]; then want=$main; fi
      got=$(cat "packages/apps/kn/images/$name.tag")
      [ "$got" = "$want" ] || { echo "$mode $name: got $got, want $want" >&2; exit 1; }
    done < cases
  done
  cd "$root"
  rm -rf "$w"
}

@test "recognizes a --…-image= arg line (no @sha256, no image key) as an image ref" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/argimg" "$w/main/system/argimg"
  # The only differing line is a `--…-image=` arg with neither @sha256 nor an
  # image/tag/repository key — it must still count as image-reference-bearing.
  printf 'args:\n  - --provider-image=ghcr.io/cozystack/cozystack/x:v1.5.0\n' > "$w/packages/system/argimg/values.yaml"
  printf 'args:\n  - --provider-image=iad.ocir.io/x/cozystack/x:main\n'       > "$w/main/system/argimg/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'x:main' packages/system/argimg/values.yaml
  cd "$root"
  rm -rf "$w"
}

@test "does not introduce a file present in the artifact but absent in the PR tree" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/present/images" "$w/main/apps/present/images" "$w/main/apps/ghost/images"
  echo 'ghcr.io/cozystack/cozystack/present:v1.5.0@sha256:aaaa' > "$w/packages/apps/present/images/present.tag"
  echo 'iad.ocir.io/x/cozystack/present:main@sha256:bbbb'       > "$w/main/apps/present/images/present.tag"
  # 'ghost' exists only in the artifact tree, never in the PR's packages/.
  echo 'iad.ocir.io/x/cozystack/ghost:main@sha256:cccc'         > "$w/main/apps/ghost/images/ghost.tag"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]'
  grep -q 'present:main@sha256:bbbb' packages/apps/present/images/present.tag
  [ ! -e packages/apps/ghost/images/ghost.tag ]
  cd "$root"
  rm -rf "$w"
}

# ── workflow wiring ─────────────────────────────────────────────────────────
# The script is only half the mechanism; WHICH artifact the workflow hands it
# decides which generation of images a PR gets. A release-line PR must read its
# own line's artifact — reading main's puts main's binaries against that line's
# charts, which failed install deterministically (#3437).

@test "the overlay reads the artifact for the PR's own base branch" {
  root=$(pwd)
  wf="$root/.github/workflows/pull-requests.yaml"
  [ -f "$wf" ]

  # Executable lines only: a comment mentioning the tag must not satisfy this.
  code="$(grep -v '^[[:space:]]*#' "$wf")"

  block="$(printf '%s\n' "$code" | awk '
    $0 == "      - name: Pull base-branch packages tree" { inside = 1; next }
    /^      - name: / { inside = 0 }
    inside')"
  [ -n "$block" ] || { echo "the base-branch packages pull step is missing from $wf" >&2; exit 1; }

  # The artifact tag must be derived from the base branch, passed via env.
  printf '%s\n' "$block" | grep -qF 'cozystack-packages:${ARTIFACT_REF}' || {
    echo "the packages artifact tag is not derived from the PR's base branch. Reading" >&2
    echo "a fixed tag (e.g. :main) hands a release-line PR another generation's images." >&2
    exit 1; }
  # A merge group has no github.base_ref and names its base as a full ref, so
  # the step reads either and strips the prefix before resolving the artifact.
  printf '%s\n' "$block" | grep -qF 'BASE_REF: ${{ github.base_ref || github.event.merge_group.base_ref }}' || {
    echo "BASE_REF is not wired to the base branch in the pull step's env." >&2; exit 1; }
  printf '%s\n' "$block" | grep -qF 'BASE_REF="${BASE_REF#refs/heads/}"' || {
    echo "the pull step does not strip refs/heads/ from a merge group's base ref." >&2; exit 1; }

  # A hardcoded :main anywhere in the two overlay steps defeats the point.
  overlay="$(printf '%s\n' "$code" | awk '
    $0 == "      - name: Overlay base-branch refs for unbuilt packages" { inside = 1; next }
    /^      - name: / { inside = 0 }
    inside')"
  [ -n "$overlay" ] || { echo "the overlay step is missing from $wf" >&2; exit 1; }
  printf '%s\n%s\n' "$block" "$overlay" | grep -qF 'cozystack-packages:main' && {
    echo "an overlay step still pins cozystack-packages:main" >&2; exit 1; }
  return 0
}

# A stacked PR's base is a feature branch: `fix/x` is not a valid OCI tag, and
# no artifact is published for it anyway. Such a PR must read the artifact of
# the line its stack grew from, not fall through to the committed release refs
# (#4391), and not main's when the stack sits on a release line (#3437).
@test "the pull step maps the base branch to a published artifact tag" {
  root=$(pwd)
  w="${BATS_TEST_TMPDIR:-$(mktemp -d)}"
  git init --quiet --initial-branch=main "$w/repo"
  cd "$w/repo"
  git config user.email ci@example.invalid
  git config user.name ci
  git config commit.gpgsign false
  c() { git commit --quiet --allow-empty --message "$1"; }
  c m1
  git checkout --quiet -b release-1.5; c q1
  git checkout --quiet main; git checkout --quiet -b release-1.6; c r1
  git checkout --quiet -b stack/x; c s1
  git checkout --quiet release-1.6; git checkout --quiet -b release-1.6.1; c p1
  git checkout --quiet main; c m2; c m3
  # release-1.7 and fix/some-branch both grow from m3, so they tie: main must win.
  git checkout --quiet -b release-1.7; c x1
  git checkout --quiet main; git checkout --quiet -b fix/some-branch; c f1
  for b in main release-1.5 release-1.6 release-1.7 stack/x release-1.6.1 fix/some-branch; do
    git update-ref "refs/remotes/origin/$b" "$b"
  done

  script="$(awk '
    $0 == "      - name: Pull base-branch packages tree" { step = 1; next }
    step && /^      - name: / { exit }
    step && $0 == "        run: |" { body = 1; next }
    body && /^        [^ ]/ { exit }
    body { sub(/^          /, ""); print }' "$root/.github/workflows/pull-requests.yaml")"
  [ -n "$script" ] || { echo "cannot extract the pull step's script" >&2; exit 1; }

  mkdir -p hack
  cp "$root/hack/pr-artifact-ref.sh" hack/
  mkdir -p "$w/bin"
  printf '#!/bin/sh\nprintf "%%s\\n" "$3" > "%s/pulled"\nexit 1\n' "$w" > "$w/bin/flux"
  chmod +x "$w/bin/flux"
  for pair in main=main release-1.6=release-1.6 fix/some-branch=main \
              stack/x=release-1.6 release-1.6.1=release-1.6 gone/branch=main; do
    rm -f "$w/pulled"
    BASE_REF="${pair%%=*}" REGISTRY=r PATH="$w/bin:$PATH" bash -eo pipefail -c "$script" >/dev/null
    [ "$(cat "$w/pulled")" = "oci://r/cozystack-packages:${pair#*=}" ] || {
      echo "base ${pair%%=*}: pulled '$(cat "$w/pulled")', want tag ${pair#*=}" >&2; exit 1; }
  done
}

@test "every maintained release line publishes its own packages artifact" {
  root=$(pwd)
  wf="$root/.github/workflows/build-release.yaml"
  [ -f "$wf" ] || {
    echo "build-release.yaml is missing: without a per-line artifact the overlay" >&2
    echo "above degrades to a no-op on release branches, so their PRs test the" >&2
    echo "line's last release rather than its tip." >&2
    exit 1; }

  code="$(grep -v '^[[:space:]]*#' "$wf")"

  # Line branches only. The per-release and rc staging branches promote-rc.yaml
  # and tags.yaml create (release-1.6.1, release-1.6.0-rc.4) must NOT trigger a
  # full rebuild — their images come from the tag build.
  printf '%s\n' "$code" | grep -qF "branches: ['release-[0-9]+.[0-9]+']" || {
    echo "build-release.yaml does not restrict its trigger to release-<major>.<minor>" >&2; exit 1; }

  # The artifact and image tag must be the branch, or the overlay cannot find it.
  printf '%s\n' "$code" | grep -qF 'IMAGE_TAG: ${{ github.ref_name }}' || {
    echo "build-release.yaml does not tag images/artifact with the branch name" >&2; exit 1; }

  # It must not write the shared mode=max cache: that ref has exactly one
  # serialized writer (build-main.yaml) so concurrent builds cannot race on the
  # cache manifest. A line build can overlap a main build, so it writes only
  # the line's own ref.
  printf '%s\n' "$code" | grep -qF 'CACHE_TAG: buildcache-${{ github.ref_name }}' || {
    echo "build-release.yaml must write only its line's cache ref — writing the" >&2
    echo "shared :buildcache ref races build-main.yaml on the cache manifest." >&2
    exit 1; }
}

# A drifted file keeps its committed release ref, which is the safe choice, but
# it also means that component runs a release image in a lane meant to exercise
# the tree under review. That used to be one line among hundreds, so three
# separate PRs each spent a round establishing that a red backup suite was not
# theirs (#4257).
# A ref whose key merely ENDS in Image, and which carries no digest to fall back
# on, used to read as a config change and cost its whole file the overlay. That
# is how backupstrategy-controller ran a release image two months older than the
# tree in every lane that did not rebuild it (#4257): one such line sat beside
# digest-pinned siblings the classifier did recognise.
@test "a suffixed image key is a ref, not a config change" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/gamma" "$w/main/system/gamma"
  printf 'gamma:\n  image: "ghcr.io/cozystack/cozystack/gamma:v1.6.0@sha256:aaaa"\n  clientImage: "ghcr.io/cozystack/cozystack/client:v1.6.0"\n' > "$w/packages/system/gamma/values.yaml"
  printf 'gamma:\n  image: "iad.ocir.io/x/cozystack/gamma:main@sha256:cccc"\n  clientImage: "iad.ocir.io/x/cozystack/client:main"\n' > "$w/main/system/gamma/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'overlay: packages/system/gamma/values.yaml' "$w/out.txt"
  grep -q 'iad.ocir.io/x/cozystack/client:main' "$w/packages/system/gamma/values.yaml"
  rm -rf "$w"
}

# A file differing on imagePullPolicy differs on CONFIG, so it must keep its
# committed ref rather than be overlaid. What keeps both pull-policy keys out is
# the letter the key branch demands BEFORE `image`, which a key beginning with
# `image` has nothing to supply: neither matches with the trailing colon or
# without it, even when the value carries a slash. The colon belongs to the
# other side of the branch and is held by "a suffixed image key is a ref".
@test "a key merely STARTING with image is config, not a ref" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/delta" "$w/main/system/delta"
  printf 'delta:\n  image: "ghcr.io/cozystack/cozystack/delta:v1.6.0@sha256:aaaa"\n  imagePullPolicy: IfNotPresent\n' > "$w/packages/system/delta/values.yaml"
  printf 'delta:\n  image: "ghcr.io/cozystack/cozystack/delta:v1.6.0@sha256:aaaa"\n  imagePullPolicy: Always\n' > "$w/main/system/delta/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/delta/values.yaml' "$w/out.txt"
  if grep -q 'overlay: packages/system/delta/values.yaml' "$w/out.txt"; then
    echo "FAIL: a changed imagePullPolicy was read as a ref and the file overlaid" >&2
    cat "$w/out.txt" >&2
    exit 1
  fi
  grep -q 'imagePullPolicy: IfNotPresent' "$w/packages/system/delta/values.yaml"
  rm -rf "$w"
}

# `yq -i` re-emits the document when the build stamps a digest, and a blank
# line separating two top-level keys does not survive that. So the artifact copy
# of a file the PR never touched differs from the committed one by a line
# carrying no configuration, and treating that as a config change costs the file
# its overlay. Five packages drifted on nothing else (#4265).
@test "a blank line lost to yq is not a config change" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/epsilon" "$w/main/system/epsilon"
  printf '_cluster: {}\n\nepsilon:\n  image: "ghcr.io/cozystack/cozystack/epsilon:v1.6.0@sha256:aaaa"\n' > "$w/packages/system/epsilon/values.yaml"
  printf '_cluster: {}\nepsilon:\n  image: "iad.ocir.io/x/cozystack/epsilon:main@sha256:bbbb"\n' > "$w/main/system/epsilon/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'overlay: packages/system/epsilon/values.yaml' "$w/out.txt"
  if grep -q 'drift (non-ref change)' "$w/out.txt"; then
    echo "FAIL: a blank line lost to yq was counted as a config change" >&2
    cat "$w/out.txt" >&2
    exit 1
  fi
  grep -q 'iad.ocir.io/x/cozystack/epsilon:main' "$w/packages/system/epsilon/values.yaml"
  rm -rf "$w"
}

# A blank line is discounted, a line with CONTENT is not: the guard that keeps
# a real config difference from riding along with the ref lines is the same one,
# so it needs its own case rather than trusting the blank-line test above.
@test "a real config line still counts as drift alongside a blank line" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/zeta" "$w/main/system/zeta"
  printf '_cluster: {}\n\nzeta:\n  image: "ghcr.io/cozystack/cozystack/zeta:v1.6.0@sha256:aaaa"\n  replicas: 2\n' > "$w/packages/system/zeta/values.yaml"
  printf '_cluster: {}\nzeta:\n  image: "iad.ocir.io/x/cozystack/zeta:main@sha256:bbbb"\n  replicas: 3\n' > "$w/main/system/zeta/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/zeta/values.yaml' "$w/out.txt"
  grep -q 'replicas: 2' "$w/packages/system/zeta/values.yaml"
  rm -rf "$w"
}

@test "drift is summarised as a GitHub annotation naming the packages" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/alpha" "$w/main/system/alpha"
  mkdir -p "$w/packages/system/beta" "$w/main/system/beta"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/alpha:v1.5.0@sha256:aaaa\n' > "$w/packages/system/alpha/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/alpha:main@sha256:bbbb\n'        > "$w/main/system/alpha/values.yaml"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/beta:v1.5.0@sha256:cccc\n'  > "$w/packages/system/beta/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/beta:main@sha256:dddd\n'         > "$w/main/system/beta/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]' > out.txt
  # Read the names out of the ANNOTATION line, not the whole log: every drifted
  # file already prints its own path above, so grepping the log would pass even
  # if the summary named nothing.
  grep '::warning title=Image overlay drift' out.txt > ann.txt
  grep -q 'system/alpha' ann.txt
  grep -q 'system/beta' ann.txt
  grep -q '2 package(s)' ann.txt
  cd "$root"
  rm -rf "$w"
}

@test "no annotation when nothing drifted" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/clean" "$w/main/system/clean"
  printf 'image: ghcr.io/cozystack/cozystack/clean:v1.5.0@sha256:aaaa\n' > "$w/packages/system/clean/values.yaml"
  printf 'image: iad.ocir.io/x/cozystack/clean:main@sha256:bbbb\n'       > "$w/main/system/clean/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]' > out.txt
  if grep -q '::warning title=Image overlay drift' out.txt; then
    echo "FAIL: the annotation was emitted on a clean run" >&2
    cat out.txt >&2
    exit 1
  fi
  cd "$root"
  rm -rf "$w"
}

@test "two drifted files in one package are one package, named without /images" {
  # The counter counts ref-bearing FILES; the annotation speaks of packages. A
  # package whose values.yaml and images/*.tag both drift is still one package,
  # and `<pkg>/images` is not something anyone can go and look at.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/apps/omega/images" "$w/main/apps/omega/images"
  printf 'image: ghcr.io/cozystack/cozystack/omega:v1.5.0@sha256:aaaa\nreplicas: 1\n' \
    > "$w/packages/apps/omega/values.yaml"
  printf 'image: iad.ocir.io/x/cozystack/omega:main@sha256:bbbb\nreplicas: 2\n' \
    > "$w/main/apps/omega/values.yaml"
  printf 'ghcr.io/cozystack/cozystack/t:v1.5.0@sha256:cccc\n' \
    > "$w/packages/apps/omega/images/t.tag"
  printf 'iad.ocir.io/x/cozystack/t:main@sha256:dddd\ntrailing\n' \
    > "$w/main/apps/omega/images/t.tag"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]' > out.txt
  ann=$(grep '::warning title=Image overlay drift' out.txt)
  if ! printf '%s\n' "$ann" | grep -q '1 package(s)'; then
    echo "FAIL: two files in one package were not counted as one package" >&2
    printf '%s\n' "$ann" >&2
    exit 1
  fi
  if printf '%s\n' "$ann" | grep -q 'omega/images'; then
    echo "FAIL: the annotation named a directory instead of the package" >&2
    printf '%s\n' "$ann" >&2
    exit 1
  fi
  cd "$root"
  rm -rf "$w"
}

@test "a declared templates/ file drifting with values.yaml is one package, named as the package" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/multus/templates" "$w/main/system/multus/templates"
  printf 'image: ghcr.io/cozystack/cozystack/multus:v1.5.0@sha256:aaaa\nreplicas: 1\n' \
    > "$w/packages/system/multus/values.yaml"
  printf 'image: iad.ocir.io/x/cozystack/multus:main@sha256:bbbb\nreplicas: 2\n' \
    > "$w/main/system/multus/values.yaml"
  printf 'image: ghcr.io/cozystack/cozystack/multus:v1.5.0@sha256:aaaa\nhostNetwork: false\n' \
    > "$w/packages/system/multus/templates/multus-daemonset-thick.yml"
  printf 'image: iad.ocir.io/x/cozystack/multus:main@sha256:bbbb\nhostNetwork: true\n' \
    > "$w/main/system/multus/templates/multus-daemonset-thick.yml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]' > out.txt
  grep -q 'drift (non-ref change) in packages/system/multus/templates/multus-daemonset-thick.yml' out.txt
  ann=$(grep '::warning title=Image overlay drift' out.txt)
  if ! printf '%s\n' "$ann" | grep -q '1 package(s).*system/multus$'; then
    echo "FAIL: the two drifted files were not named as the one package system/multus" >&2
    printf '%s\n' "$ann" >&2
    exit 1
  fi
  cd "$root"
  rm -rf "$w"
}

@test "an *Image key holding operator config, not a path, is still a config change" {
  # `vddkImage: ""` (core/platform, migration-controller) is named after an
  # image but is an operator-supplied knob the build never stamps. The prefixed
  # -key branch must not absorb it: taking it from the artifact in silence is
  # the failure this script exists to make loud.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/vm" "$w/main/system/vm"
  printf 'image: ghcr.io/cozystack/cozystack/vm:v1.5.0@sha256:aaaa\nvddkImage: ""\n' \
    > "$w/packages/system/vm/values.yaml"
  printf 'image: iad.ocir.io/x/cozystack/vm:main@sha256:bbbb\nvddkImage: "someone/else"\n' \
    > "$w/main/system/vm/values.yaml"
  cd "$w"
  "$root/hack/overlay-main-images.sh" main '[]' > out.txt
  if ! grep -q 'drift (non-ref change) in packages/system/vm/values.yaml' out.txt; then
    echo "FAIL: a changed vddkImage was taken from the artifact instead of drifting" >&2
    cat out.txt >&2
    exit 1
  fi
  cd "$root"
  rm -rf "$w"
}

# kube-ovn keeps its registry host in global.registry.address, beside a bare
# repository, and its `make image` stamps that key along with the tag. Read as
# config, the address line costs the file its overlay, and the PR then runs the
# committed digest, which a chart bump does not restamp, so its binary can lag
# behind the flags the chart passes. The artifact copy goes through yq because
# the re-emission is part of what the overlay compares.
@test "a registry host kept in its own address key is a reference" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/hostkey" "$w/main/system/hostkey"
  printf 'global:\n  registry:\n    address: ghcr.io/cozystack/cozystack\n  images:\n    kubeovn:\n      repository: kubeovn\n      tag: v1.5.0@sha256:aaaa\n' \
    > "$w/packages/system/hostkey/values.yaml"
  cp "$w/packages/system/hostkey/values.yaml" "$w/main/system/hostkey/values.yaml"
  yq -i '.global.registry.address = "iad.ocir.io/x/cozystack" | .global.images.kubeovn.tag = "main@sha256:bbbb"' \
    "$w/main/system/hostkey/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'overlay: packages/system/hostkey/values.yaml' "$w/out.txt"
  grep -q 'drift=0' "$w/out.txt"
  grep -q '^    address: iad.ocir.io/x/cozystack$' "$w/packages/system/hostkey/values.yaml"
  grep -q '^      tag: main@sha256:bbbb$' "$w/packages/system/hostkey/values.yaml"
  rm -rf "$w"
}

# A top-level key, two spaces before the value and a host with a hyphen and a
# digit are all legal, and the kube-ovn line above has none of them.
@test "an address on another registry host is a ref" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/reg" "$w/main/system/reg"
  printf 'address: ghcr.io/cozystack/cozystack\n'         > "$w/packages/system/reg/values.yaml"
  printf 'address:  registry-2.example.com/cozystack\n'   > "$w/main/system/reg/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'overlay: packages/system/reg/values.yaml' "$w/out.txt"
  rm -rf "$w"
}

# Only an `address:` key holding a registry path is a ref. A host, a URL
# (keycloak's Vault address takes one) and an interface address in CIDR
# notation are configuration, and the last two contain a `/` too; so is a key
# that merely ends in `address`. The host line carries a comment with a `/` in
# it, which a pattern scanning past the host would match. One file per shape,
# each differing only on that line, so each is classified on its own.
@test "an address that is not a registry path is still a config change" {
  root=$(pwd)
  w=$(mktemp -d)
  for p in host url cidr suffix; do
    mkdir -p "$w/packages/system/$p" "$w/main/system/$p"
  done
  printf 'server:\n  address: db.example.com  # see docs/db.md\n'  > "$w/packages/system/host/values.yaml"
  printf 'server:\n  address: db2.example.com  # see docs/db.md\n' > "$w/main/system/host/values.yaml"
  printf 'vault:\n  address: https://vault.example.com:8200\n'   > "$w/packages/system/url/values.yaml"
  printf 'vault:\n  address: https://vault2.example.com:8200\n'  > "$w/main/system/url/values.yaml"
  printf 'peer:\n  address: 192.0.2.1/24\n'                      > "$w/packages/system/cidr/values.yaml"
  printf 'peer:\n  address: 192.0.2.2/24\n'                      > "$w/main/system/cidr/values.yaml"
  printf 'mirror_address: mirror.example.com/library\n'          > "$w/packages/system/suffix/values.yaml"
  printf 'mirror_address: mirror2.example.com/library\n'         > "$w/main/system/suffix/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/host/values.yaml' "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/url/values.yaml' "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/cidr/values.yaml' "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/suffix/values.yaml' "$w/out.txt"
  rm -rf "$w"
}

# A drifted file keeps its committed refs, and for a digest-pinned ref that is
# a pullable older image. A bare <repo>:<tag> is the first commit of a new image
# (docs/agents/image-refs.md) and names a tag no registry serves, so keeping it
# turns drift into ImagePullBackOff. That hit every fork PR whose merge commit
# predated a config change to observability-proxy's values.yaml (#5328). Only
# such a bare line takes the artifact's ref; the rest of the file stays as the
# PR has it.
@test "a drifted file still takes the artifact ref for a bare (digest-less) ref line" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/proxy" "$w/main/system/proxy"
  printf 'proxy:\n  image: "ghcr.io/cozystack/cozystack/proxy:v0.0.0"\n  lookback: 1h\n' \
    > "$w/packages/system/proxy/values.yaml"
  printf 'proxy:\n  image: "iad.ocir.io/x/cozystack/proxy:main@sha256:bbbb"\n  lookback: 1h\n  prefix: cozy-\n' \
    > "$w/main/system/proxy/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q 'drift (non-ref change) in packages/system/proxy/values.yaml' "$w/out.txt"
  grep -q '  image: "iad.ocir.io/x/cozystack/proxy:main@sha256:bbbb"' "$w/packages/system/proxy/values.yaml"
  # The config stays the PR's: the new key is not introduced.
  if grep -q 'prefix:' "$w/packages/system/proxy/values.yaml"; then
    echo "FAIL: a config line was taken from the artifact" >&2; exit 1
  fi
  grep -q 'bare first-party ref in packages/system/proxy/values.yaml -> current-main' "$w/out.txt"
  grep -q '::warning title=Image overlay bare refs::1 drifted package(s) .*: system/proxy$' "$w/out.txt"
  grep -q '::warning title=Image overlay drift::1 package(s) kept committed release refs (bare first-party refs excepted, see Image overlay bare refs), .*: system/proxy$' "$w/out.txt"
  grep -q 'bare-refs=1' "$w/out.txt"
  rm -rf "$w"
}

@test "a drifted file replaces only its bare ref, not a digest-pinned sibling" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/pair" "$w/main/system/pair"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/pair:v1.5.0@sha256:aaaa\nclientImage: ghcr.io/cozystack/cozystack/pair-client:latest\n' \
    > "$w/packages/system/pair/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/pair:main@sha256:bbbb\nclientImage: iad.ocir.io/x/cozystack/pair-client:main@sha256:cccc\n' \
    > "$w/main/system/pair/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q '^image: ghcr.io/cozystack/cozystack/pair:v1.5.0@sha256:aaaa$' "$w/packages/system/pair/values.yaml"
  grep -q '^clientImage: iad.ocir.io/x/cozystack/pair-client:main@sha256:cccc$' "$w/packages/system/pair/values.yaml"
  grep -q '^tuning: old$' "$w/packages/system/pair/values.yaml"
  rm -rf "$w"
}

@test "a bare ref is not replaced by an artifact line for a different image" {
  # The same key can hold another image in the artifact, e.g. after a rename.
  # Matching on the key alone would swap in an image the chart never asked for.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/ren" "$w/main/system/ren"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/old-name:v0.0.0\n' > "$w/packages/system/ren/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/new-name:main@sha256:bbbb\n' > "$w/main/system/ren/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q '^image: ghcr.io/cozystack/cozystack/old-name:v0.0.0$' "$w/packages/system/ren/values.yaml"
  grep -q 'bare-refs=0' "$w/out.txt"
  rm -rf "$w"
}

@test "a bare ref is kept when the artifact carries no digest for it either" {
  # A ref build-main does not stamp has no digest in the artifact, so there is
  # nothing more pullable to take.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/nd" "$w/main/system/nd"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/nd:v0.0.0\n' > "$w/packages/system/nd/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/nd:main\n' > "$w/main/system/nd/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q '^image: ghcr.io/cozystack/cozystack/nd:v0.0.0$' "$w/packages/system/nd/values.yaml"
  grep -q 'bare-refs=0' "$w/out.txt"
  rm -rf "$w"
}

@test "a bare third-party ref in a drifted file is kept even when main pins one" {
  # Main can bump a third-party image together with its config in one file. A
  # PR behind it has the older pair, which is the one known to work together;
  # taking main's image alone would run it with the config it replaced.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/kc" "$w/main/system/kc"
  printf 'features: old\nimage: quay.io/keycloak/keycloak:26.6.3\n' > "$w/packages/system/kc/values.yaml"
  printf 'features: new\nimage: quay.io/keycloak/keycloak:27.0.0@sha256:abcd\n' > "$w/main/system/kc/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q '^image: quay.io/keycloak/keycloak:26.6.3$' "$w/packages/system/kc/values.yaml"
  grep -q 'bare-refs=0' "$w/out.txt"
  if grep -q 'Image overlay bare refs' "$w/out.txt"; then
    echo "FAIL: a bare-refs annotation with nothing replaced" >&2; exit 1
  fi
  rm -rf "$w"
}

@test "a bare first-party ref is not replaced by a third-party image of the same name" {
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/same" "$w/main/system/same"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/redis:v0.0.0\n' > "$w/packages/system/same/values.yaml"
  printf 'tuning: new\nimage: docker.io/library/redis:8.0@sha256:abcd\n' > "$w/main/system/same/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q '^image: ghcr.io/cozystack/cozystack/redis:v0.0.0$' "$w/packages/system/same/values.yaml"
  grep -q 'bare-refs=0' "$w/out.txt"
  rm -rf "$w"
}

@test "a bare ref is kept when the artifact has two candidate lines for it" {
  # Two lines with the same key and image name (e.g. one per component in a
  # list) cannot be told apart, so neither is taken.
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/dup" "$w/main/system/dup"
  printf 'tuning: old\na:\n  image: ghcr.io/cozystack/cozystack/dup:v0.0.0\n' > "$w/packages/system/dup/values.yaml"
  printf 'tuning: new\na:\n  image: iad.ocir.io/x/cozystack/dup:main@sha256:bbbb\nb:\n  image: iad.ocir.io/x/cozystack/dup:main@sha256:cccc\n' \
    > "$w/main/system/dup/values.yaml"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt"
  grep -q '^  image: ghcr.io/cozystack/cozystack/dup:v0.0.0$' "$w/packages/system/dup/values.yaml"
  grep -q 'bare-refs=0' "$w/out.txt"
  rm -rf "$w"
}

@test "a bare-ref rewrite that cannot write the file is counted as failed, not replaced" {
  # Mode bits do not stop root from writing, and the POSIX runner has no
  # `skip`, so there is nothing to observe as root.
  if [ "$(id -u)" -eq 0 ]; then return 0; fi
  root=$(pwd)
  w=$(mktemp -d)
  mkdir -p "$w/packages/system/ro" "$w/main/system/ro"
  printf 'tuning: old\nimage: ghcr.io/cozystack/cozystack/ro:v0.0.0\n' > "$w/packages/system/ro/values.yaml"
  printf 'tuning: new\nimage: iad.ocir.io/x/cozystack/ro:main@sha256:bbbb\n' > "$w/main/system/ro/values.yaml"
  chmod a-w "$w/packages/system/ro"
  ( cd "$w" && "$root/hack/overlay-main-images.sh" main '[]' ) > "$w/out.txt" 2>&1
  chmod u+w "$w/packages/system/ro"
  grep -q '^image: ghcr.io/cozystack/cozystack/ro:v0.0.0$' "$w/packages/system/ro/values.yaml"
  grep -q 'bare-refs=0 failed=1' "$w/out.txt"
  if ls "$w/packages/system/ro" | grep -q 'overlay-bare'; then
    echo "FAIL: temp file left behind" >&2; exit 1
  fi
  rm -rf "$w"
}
