#!/usr/bin/env bats

# The baseline guard of hack/worker-upgrade-inputs.sh, against a release
# history its fixture commits in a scratch repository.

load test_helper

# release_fixture REPO: a repository checked out at the candidate, with the
# release v9.9.9 cut from the commit the candidate grew from. The release has
# fix-a, whose patch the candidate carries too; fix-b (release_b), which the
# candidate carries as a different patch (candidate_b); and a preparation
# commit (release_prep). release_base is the commit both grew from, stray a
# commit on neither. Its installer pins what the testdata bundle pins.
release_fixture() {
  local repo=$1
  mkdir -p "$repo/packages/core/installer" "$repo/packages/core/platform" "$repo/packages/apps/kubernetes/templates" "$repo/packages/apps/kubernetes-nodes/files"
  printf 'name: installer\n' > "$repo/packages/core/installer/Chart.yaml"
  jq '{cozystackOperator: {image: .operatorImage, platformSourceUrl: .packagesURL, platformSourceRef: .packagesRef}}' hack/testdata/worker-upgrade-baseline.json \
    | yq --input-format=json --output-format=yaml . > "$repo/packages/core/installer/values.yaml"
  printf 'migrations:\n  targetVersion: 2\n' > "$repo/packages/core/platform/values.yaml"
  printf '{}\n' > "$repo/packages/apps/kubernetes/values.yaml"
  : > "$repo/packages/apps/kubernetes/templates/etcd.yaml"
  printf '{}\n' > "$repo/packages/apps/kubernetes-nodes/values.yaml"
  printf '{}\n' > "$repo/packages/apps/kubernetes-nodes/files/versions.yaml"
  printf 'a\n' > "$repo/a"
  printf 'b\n' > "$repo/b"
  git -C "$repo" init -q
  git -C "$repo" config commit.gpgsign false
  git -C "$repo" config tag.gpgsign false
  git -C "$repo" config user.name Test
  git -C "$repo" config user.email test@example.org
  git -C "$repo" add .
  git -C "$repo" commit -qm base
  release_base=$(git -C "$repo" rev-parse HEAD)
  git -C "$repo" checkout -q -b candidate
  git -C "$repo" checkout -q --detach
  git -C "$repo" commit -q --allow-empty -m stray
  stray=$(git -C "$repo" rev-parse HEAD)
  git -C "$repo" checkout -q --detach "$release_base"
  printf 'fixed a\n' > "$repo/a"
  git -C "$repo" commit -qam fix-a
  printf 'fixed b on the release\n' > "$repo/b"
  git -C "$repo" commit -qam fix-b
  printf 'v9.9.9\n' > "$repo/CHANGELOG"
  git -C "$repo" add CHANGELOG
  git -C "$repo" commit -qm prepare-release
  git -C "$repo" tag v9.9.9
  release_b=$(git -C "$repo" rev-parse HEAD~1)
  release_prep=$(git -C "$repo" rev-parse HEAD)
  git -C "$repo" checkout -q candidate
  printf 'fixed a\n' > "$repo/a"
  git -C "$repo" commit -qam fix-a
  printf 'fixed b\n' > "$repo/b"
  git -C "$repo" commit -qam fix-b
  candidate_b=$(git -C "$repo" rev-parse HEAD)
}

# fixture_bundle SOURCE TAG: the testdata bundle for a fixture baseline, with
# no release commit recorded.
fixture_bundle() {
  jq --arg source "$1" --arg tag "$2" '.source = $source | .tag = $tag | .counterparts = {} | .releasePreparation = []' hack/testdata/worker-upgrade-baseline.json
}

# fixture_recorded TAG [FILTER]: the bundle for a release of release_fixture,
# its records set by FILTER over $b, $c, $p, $base and $stray.
fixture_recorded() {
  local filter='.counterparts = {($b): $c} | .releasePreparation = [$p]'
  fixture_bundle "$(git -C "$repo" rev-parse "$1^{commit}")" "$1" \
    | jq --arg b "$release_b" --arg c "$candidate_b" --arg p "$release_prep" --arg base "$release_base" --arg stray "$stray" "${2:-$filter}"
}

fixture_prepare() {
  (cd "$repo" && bash "$root/hack/worker-upgrade-inputs.sh" prepare "$tmp/bundle" _out/baseline 2>&1)
}

@test "a release baseline prepares only when every commit the candidate lacks is recorded" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  fixture_recorded v9.9.9 > "$tmp/bundle"
  fixture_prepare
  [ -f "$repo/_out/baseline/packages/core/installer/Chart.yaml" ]
  rm -rf "$repo/_out"
  for case in unrecorded-backport unrecorded-preparation counterpart-outside-candidate counterpart-the-release-has; do
    case "$case" in
      unrecorded-backport) filter='.releasePreparation = [$p]' want=$release_b ;;
      unrecorded-preparation) filter='.counterparts = {($b): $c}' want=$release_prep ;;
      counterpart-outside-candidate) filter='.counterparts = {($b): $stray} | .releasePreparation = [$p]' want=$release_b ;;
      counterpart-the-release-has) filter='.counterparts = {($b): $base} | .releasePreparation = [$p]' want=$release_b ;;
    esac
    fixture_recorded v9.9.9 "$filter" > "$tmp/bundle"
    rc=0; output=$(fixture_prepare) || rc=$?
    [ "$rc" -ne 0 ] || { echo "$case: prepared" >&2; false; }
    printf '%s\n' "$output" | grep -qF "$want" || { echo "$case: $output" >&2; false; }
    [ ! -e "$repo/_out/baseline" ]
  done
  rm -rf "$tmp"
}

@test "a baseline that is not the commit of the release tag it names fails before install" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  base=$(git -C "$repo" merge-base candidate v9.9.9)
  for pair in "$base v9.9.9" "$(git -C "$repo" rev-parse v9.9.9) v9.9.8"; do
    fixture_bundle "${pair% *}" "${pair#* }" > "$tmp/bundle"
    rc=0; output=$(fixture_prepare) || rc=$?
    [ "$rc" -ne 0 ]
    printf '%s\n' "$output" | grep -qF "release tag ${pair#* }" || { echo "$output" >&2; false; }
    [ ! -e "$repo/_out/baseline" ]
  done
  # A release the candidate grew from has nothing to record.
  git -C "$repo" tag v9.9.5 "$base"
  fixture_bundle "$base" v9.9.5 > "$tmp/bundle"
  fixture_prepare
  rm -rf "$tmp"
}

@test "a bundle that does not pin what its release's installer pins fails before install" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  for pin in \
    '.operatorImage = "ghcr.io/cozystack/cozystack/cozystack-operator:v9.9.9@sha256:0000000000000000000000000000000000000000000000000000000000000000"' \
    '.packagesURL = "oci://registry.example.com/cozystack-packages"' \
    '.packagesRef = "digest=sha256:1111111111111111111111111111111111111111111111111111111111111111"'; do
    fixture_recorded v9.9.9 | jq "$pin" > "$tmp/bundle"
    rc=0; output=$(fixture_prepare) || rc=$?
    [ "$rc" -ne 0 ] || { echo "prepared with $pin" >&2; false; }
    printf '%s\n' "$output" | grep -qF "installer of v9.9.9" || { echo "$output" >&2; false; }
    [ ! -e "$repo/_out/baseline" ]
  done
  fixture_recorded v9.9.9 > "$tmp/bundle"
  fixture_prepare
  rm -rf "$tmp"
}

@test "a baseline that migrates the platform past the candidate fails before install" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  fixture_recorded v9.9.9 > "$tmp/bundle"
  printf 'migrations:\n  targetVersion: 1\n' > "$repo/packages/core/platform/values.yaml"
  rc=0; output=$(fixture_prepare) || rc=$?
  [ "$rc" -ne 0 ]
  printf '%s\n' "$output" | grep -qF "migration target 2" || { echo "$output" >&2; false; }
  [ ! -e "$repo/_out/baseline" ]
  printf 'migrations:\n  targetVersion: 2\n' > "$repo/packages/core/platform/values.yaml"
  fixture_prepare
  rm -rf "$tmp"
}

# git cherry compares no merge commit, so what a release merge adds beyond
# merging its parents, a conflict resolution included, is refused outright.
@test "a release merge that changes more than its parents merge to fails before install" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  for side in c d; do
    git -C "$repo" checkout -q --detach "$release_base"
    printf '%s\n' "$side" > "$repo/$side"
    git -C "$repo" add "$side"
    git -C "$repo" commit -qm "fix-$side"
    git -C "$repo" branch "side-$side"
  done
  git -C "$repo" checkout -q --detach v9.9.9
  git -C "$repo" merge -q --no-ff -m clean side-c
  git -C "$repo" tag v9.9.3
  git -C "$repo" checkout -q --detach v9.9.9
  git -C "$repo" merge -q --no-ff --no-commit side-c
  printf 'only in the merge\n' > "$repo/a"
  git -C "$repo" commit -qam changed
  git -C "$repo" tag v9.9.2
  git -C "$repo" checkout -q --detach v9.9.9
  git -C "$repo" merge -q --no-ff -m octopus side-c side-d
  git -C "$repo" tag v9.9.1
  git -C "$repo" checkout -q candidate
  git -C "$repo" cherry-pick side-c side-d >/dev/null
  fixture_recorded v9.9.3 > "$tmp/bundle"
  fixture_prepare
  rm -rf "$repo/_out"
  for tag in v9.9.2 v9.9.1; do
    fixture_recorded "$tag" > "$tmp/bundle"
    rc=0; output=$(fixture_prepare) || rc=$?
    [ "$rc" -ne 0 ] || { echo "$tag: prepared" >&2; false; }
    printf '%s\n' "$output" | grep -qF "$(git -C "$repo" rev-parse "$tag^{commit}")" || { echo "$tag: $output" >&2; false; }
    [ ! -e "$repo/_out/baseline" ]
  done
  rm -rf "$tmp"
}

@test "a baseline that predates per-tenant etcd fails before install" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  git -C "$repo" rm -q packages/apps/kubernetes/templates/etcd.yaml
  git -C "$repo" commit -qm shared-etcd
  git -C "$repo" tag v9.9.8
  fixture_bundle "$(git -C "$repo" rev-parse HEAD)" v9.9.8 > "$tmp/bundle"
  rc=0; output=$(fixture_prepare) || rc=$?
  [ "$rc" -ne 0 ]
  printf '%s\n' "$output" | grep -qF 'predates per-tenant etcd'
  [ ! -e "$repo/_out/baseline" ]
  mkdir -p "$repo/packages/apps/kubernetes/templates"
  : > "$repo/packages/apps/kubernetes/templates/etcd.yaml"
  git -C "$repo" add .
  git -C "$repo" commit -qm own-etcd
  git -C "$repo" tag v9.9.7
  fixture_bundle "$(git -C "$repo" rev-parse HEAD)" v9.9.7 > "$tmp/bundle"
  fixture_prepare
  rm -rf "$tmp"
}

@test "a floating baseline image fails before install" {
  tmp=$(mktemp -d)
  jq '.operatorImage = "registry.example.com/operator:latest"' hack/testdata/worker-upgrade-baseline.json > "$tmp/bundle"
  rc=0; output=$(bash hack/worker-upgrade-inputs.sh values "$tmp/bundle" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  rm -rf "$tmp"
}

@test "a malformed baseline bundle fails before install" {
  tmp=$(mktemp -d)
  for filter in \
    '.tag = "v1.8.0-rc.3"' \
    'del(.tag)' \
    '.source = "HEAD"' \
    '.packagesURL = "https://ghcr.io/cozystack/cozystack/cozystack-packages"' \
    '.packagesRef = (.packagesRef | ltrimstr("digest="))' \
    '.counterparts = []' \
    '.counterparts = {"98a6bbdf8e20f15c21b465d2057c2db43964dbef": "HEAD"}' \
    '.counterparts = {"HEAD": "4b8eaffa530da5e88b2c57fc650b10b9d741104c"}' \
    '.releasePreparation = {"ebc7f54c2aa5": "ebc7f54c2aa5d73b1d31d1f3ad3b92bb2c331010"}' \
    '.releasePreparation = ["release"]'; do
    jq "$filter" hack/testdata/worker-upgrade-baseline.json > "$tmp/bundle"
    rc=0; bash hack/worker-upgrade-inputs.sh values "$tmp/bundle" >/dev/null 2>&1 || rc=$?
    [ "$rc" -ne 0 ] || { echo "accepted: $filter" >&2; false; }
  done
  rm -rf "$tmp"
}

@test "the prepared baseline seeds the mirror with the Talos images of both baseline charts" {
  tmp=$(mktemp -d) root=$PWD
  repo="$tmp/repo"
  release_fixture "$repo"
  printf 'talos:\n  schematicID: parent\n  version: v1.13.5\n' > "$repo/packages/apps/kubernetes/values.yaml"
  printf 'talos:\n  schematicID: nodes\n  version: v1.13.6\n' > "$repo/packages/apps/kubernetes-nodes/values.yaml"
  git -C "$repo" commit -qam fixture
  git -C "$repo" tag v9.9.6
  fixture_bundle "$(git -C "$repo" rev-parse HEAD)" v9.9.6 > "$tmp/bundle"
  (cd "$repo" && bash "$root/hack/worker-upgrade-inputs.sh" prepare "$tmp/bundle" _out/worker-upgrade-baseline)
  mkdir -p "$repo/packages/system/kubernetes-worker-classes/files"
  printf '{"talos":{"schematicID":"candidate","version":"v1.14.0"}}\n' > "$repo/packages/system/kubernetes-worker-classes/files/worker-defaults.json"
  rc=0; output=$(cd "$repo" && COZY_WORKER_UPGRADE_MODE=required sh -c '. "$1"; talos_image_cache_seeds' _ "$root/hack/e2e-chainsaw/_lib/talos-image-cache.sh") || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "candidate/v1.14.0 parent/v1.13.5 nodes/v1.13.6" ]
  rm -rf "$tmp"
}
