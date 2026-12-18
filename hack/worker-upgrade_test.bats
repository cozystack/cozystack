#!/usr/bin/env bats

load test_helper

@test "worker upgrade selection fails closed without changed paths" {
  tmp=$(mktemp -d)
  rc=0; output=$(bash hack/worker-upgrade-needed.sh "$tmp/missing" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  rm -rf "$tmp"
}

@test "worker class changes require the real upgrade scenario" {
  tmp=$(mktemp -d)
  printf '%s\n' internal/kubernetesworker/config/resolve.go > "$tmp/paths"
  rc=0; output=$(bash hack/worker-upgrade-needed.sh "$tmp/paths" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = required ]
  rm -rf "$tmp"
}

@test "a change to the upgrade lane's own inputs selects it" {
  tmp=$(mktemp -d)
  for path in \
    hack/testdata/worker-upgrade-baseline.json \
    hack/testdata/worker-upgrade/upgrade-order.sh \
    hack/e2e-chainsaw-run.sh \
    hack/e2e-chainsaw/_lib/talos-image-cache.sh \
    hack/e2e-talos-image-cache.yaml \
    hack/e2e-chainsaw/.chainsaw.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  for path in hack/e2e-chainsaw/_lib/leak-guard.sh hack/e2e-chainsaw/_lib/leak-allowlist.txt hack/e2e-chainsaw/_lib/remediation-guard.sh hack/e2e-chainsaw/_lib/kube-context.sh hack/cozytest.sh hack/e2e-test-openapi.bats hack/e2e-install-cozystack.bats hack/e2e-chainsaw/kubernetes-previous/chainsaw-test.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ]
  done
  rm -rf "$tmp"
}

# The lane takes only what renders or runs the pools: the installer, the Go
# module and the worker image catalog the pools here do not boot from leave
# it off.
@test "the installer, the Go module and the worker image package do not select the upgrade" {
  tmp=$(mktemp -d)
  for path in packages/core/installer/Chart.yaml packages/core/installer/values.yaml packages/core/installer/templates/cozystack-operator.yaml go.mod go.sum packages/system/kubernetes-worker-image/values.yaml packages/core/platform/sources/kubernetes-worker-image.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ] || { echo "$path selects the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

# The parent chart owns the worker join path (the tenant DNS Service IP, the
# Cluster), so any change to it can break workers the upgrade must keep.
@test "a change to the parent kubernetes application selects the upgrade" {
  tmp=$(mktemp -d)
  for path in packages/apps/kubernetes/templates/cluster.yaml packages/apps/kubernetes/values.yaml packages/apps/kubernetes/files/versions.yaml packages/core/platform/sources/kubernetes-application.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  printf '%s\n' packages/apps/kubernetes-rd/Makefile > "$tmp/paths"
  [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ]
  rm -rf "$tmp"
}

# The KubeVirt provider owns the worker VMs, so it can change what the
# preserved workers run.
@test "the worker VM provider selects the upgrade" {
  tmp=$(mktemp -d)
  for path in packages/system/capi-providers-infraprovider/Chart.yaml packages/system/capi-providers-infraprovider/templates/providers.yaml packages/core/platform/sources/capi-provider-infra-kubevirt.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  for path in api/apps/v1alpha1/go.mod packages/system/capi-providers-core/Chart.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ] || { echo "$path selects the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

# A promotion installs the release candidate it stamps, and its tag
# rewrites touch the worker paths; the upgrade job does not run for it.
@test "a release promotion does not run the worker upgrade job" {
  condition=$(yq '.jobs["e2e-worker-upgrade"].if' .github/workflows/pull-requests.yaml)
  printf '%s\n' "$condition" | grep --quiet --fixed-strings "!contains(github.event.pull_request.labels.*.name, 'release')"
  printf '%s\n' "$condition" | grep --quiet --fixed-strings '!github.event.pull_request.head.repo.fork'
}

# The in-tree job keeps the fresh candidate install and its suites; only the
# worker upgrade job reads the mode.
@test "the in-tree E2E job never selects the worker upgrade" {
  job=$(yq '.jobs.e2e' .github/workflows/pull-requests.yaml)
  case "$job" in *COZY_WORKER_UPGRADE*|*worker-upgrade*) echo "the in-tree job refers to the worker upgrade" >&2; false ;; esac
  [ "$(yq '.jobs.e2e["timeout-minutes"]' .github/workflows/pull-requests.yaml)" = 265 ]
}

@test "unrelated changes retain the ordinary fresh install" {
  tmp=$(mktemp -d)
  printf '%s\n' packages/apps/postgres/values.yaml > "$tmp/paths"
  rc=0; output=$(bash hack/worker-upgrade-needed.sh "$tmp/paths" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = off ]
  rm -rf "$tmp"
}

@test "each kind of worker change selects the upgrade" {
  tmp=$(mktemp -d)
  for path in \
    packages/system/capi-providers-bootstrap/templates/providers.yaml \
    packages/system/capi-providers-bootstrap/templates/configmaps.yaml \
    packages/system/capi-providers-bootstrap/files/bootstrap-components-talos.yaml \
    packages/system/capi-providers-bootstrap/files/components.gz \
    packages/system/capi-providers-bootstrap/patches/0001-rename-default-sa-to-cabpt-manager.diff \
    packages/system/capi-providers-bootstrap/Makefile \
    packages/system/capi-providers-bootstrap/Chart.yaml \
    packages/core/platform/sources/capi-provider-bootstrap-kubeadm.yaml \
    packages/system/kubernetes-nodes-rd/cozyrds/kubernetes-nodes.yaml \
    packages/system/kubernetes-rd/cozyrds/kubernetes.yaml \
    packages/core/platform/sources/kubernetes-nodes-application.yaml \
    packages/core/platform/sources/kubernetes-worker-classes.yaml \
    packages/core/platform/sources/kubernetes-application.yaml \
    hack/e2e-chainsaw/_lib/run-kubernetes.sh \
    hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh \
    hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml \
    hack/e2e-chainsaw-run.sh \
    packages/apps/kubernetes-nodes/templates/nodegroup.yaml \
    packages/apps/kubernetes-nodes/templates/_workerclass.tpl \
    packages/apps/kubernetes-nodes/templates/_talosconfigtemplate.tpl \
    packages/apps/kubernetes-nodes/files/worker-defaults.json \
    packages/apps/kubernetes-nodes/values.yaml \
    packages/apps/kubernetes-nodes/tests/workerclass_test.yaml \
    packages/apps/kubernetes/tests/admin_kubeconfig_wait_test.yaml \
    internal/kubernetesworker/config/resolve.go \
    packages/library/cozy-lib/templates/_resources.tpl \
    pkg/registry/apps/application/rest.go \
    pkg/apis/apps/v1alpha1/types.go \
    internal/kubernetesworker/controller/migrate.go \
    internal/kubernetesworker/admission/webhook.go \
    api/workers/v1alpha1/workerclass_types.go \
    cmd/kubernetes-worker-controller/main.go \
    cmd/workerclass-restore/main.go \
    packages/system/kubernetes-worker-classes/templates/deployment.yaml \
    packages/system/kubernetes-worker-classes-crds/definitions/cozystack.io_workerclasses.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

@test "a worker file moved elsewhere still selects the upgrade" {
  step=$(yq '.jobs[].steps[] | select(.name == "Prepare immutable worker upgrade baseline") | .run' .github/workflows/pull-requests.yaml)
  printf '%s\n' "$step" | grep --quiet --fixed-strings 'git diff --name-only --no-renames "origin/${BASE_REF}...HEAD" > /tmp/worker-upgrade-changed.txt'
}

@test "the upgrade library addresses pools by the resource the API serves" {
  resource=$(jq --raw-output '.resource + "." + .group' internal/kubernetesworker/config/resource.json)
  uses=$(grep --only-matching --extended-regexp 'kubernetesnodes[a-z]*\.apps\.cozystack\.io' hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh | sort -u)
  [ -n "$uses" ]
  [ "$uses" = "$resource" ]
  grep --quiet --fixed-strings "== \"$(jq --raw-output .resource internal/kubernetesworker/config/resource.json)\"" hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
}

# cozytest runs the e2e files under /bin/sh, which is dash in the sandbox, so
# the install step is executed here under dash rather than read as text.
@test "a fresh install passes the installer no values file, so its defaults stay defaults" {
  tmp=$(mktemp -d)
  { echo 'install() {'; sed -n '/^@test "Install Cozystack" {/,/--timeout 2m$/p' hack/e2e-install-cozystack.bats | sed '1d'; echo '}'; } > "$tmp/install.sh"
  mkdir -p "$tmp/_out/worker-upgrade-baseline/packages/core/installer"
  : > "$tmp/_out/worker-upgrade-baseline/packages/core/installer/Chart.yaml"
  for mode in off required; do
    (cd "$tmp" && COZY_WORKER_UPGRADE_MODE=$mode dash -c '. ./install.sh; helm() { printf "%s\n" "$@" > "helm-$COZY_WORKER_UPGRADE_MODE"; }; bash() { :; }; install')
  done
  if grep --quiet -- '--values' "$tmp/helm-off"; then echo "FAIL: a fresh install passed the installer a values file" >&2; false; fi
  grep --quiet --line-regexp packages/core/installer "$tmp/helm-off"
  [ "$(grep --after-context=1 --line-regexp -- '--values' "$tmp/helm-required" | tail -n 1)" = _out/worker-upgrade-baseline/install-values.json ]
  grep --quiet --line-regexp _out/worker-upgrade-baseline/packages/core/installer "$tmp/helm-required"
  rm -rf "$tmp"
}

@test "worker documentation alone does not launch a lifecycle upgrade" {
  tmp=$(mktemp -d)
  printf '%s\n' packages/system/kubernetes-worker-classes/README.md > "$tmp/paths"
  rc=0; output=$(bash hack/worker-upgrade-needed.sh "$tmp/paths" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = off ]
  rm -rf "$tmp"
}

@test "required upgrade refuses an absent pinned baseline bundle" {
  tmp=$(mktemp -d)
  rc=0; output=$(bash hack/worker-upgrade-inputs.sh values "$tmp/missing" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  rm -rf "$tmp"
}

@test "baseline values carry both immutable digests of the release" {
  rc=0; output=$(bash hack/worker-upgrade-inputs.sh values hack/testdata/worker-upgrade-baseline.json 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$(printf '%s' "$output" | jq --raw-output '.cozystackOperator.image')" = "ghcr.io/cozystack/cozystack/cozystack-operator:v1.8.0@sha256:9cd065d158b8c12f43b3ae63f2c235c4304da115edcc2ab215603952b22e0f27" ]
  [ "$(printf '%s' "$output" | jq --raw-output '.cozystackOperator.platformSourceRef')" = "digest=sha256:1b02bdfac46f7ef993aacd1df7a05a6059a32b3998b5695a25c41739b740818d" ]
}

@test "the pinned baseline carries only the inputs the lane consumes and its guard reads" {
  [ "$(jq --compact-output 'keys' hack/testdata/worker-upgrade-baseline.json)" = '["counterparts","operatorImage","packagesRef","packagesURL","releasePreparation","source","tag"]' ]
}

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
  printf '{"talos":{"schematicID":"candidate","version":"v1.14.0"}}\n' > "$repo/packages/apps/kubernetes-nodes/files/worker-defaults.json"
  rc=0; output=$(cd "$repo" && COZY_WORKER_UPGRADE_MODE=required sh -c '. "$1"; talos_image_cache_seeds' _ "$root/hack/e2e-chainsaw/_lib/talos-image-cache.sh") || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "candidate/v1.14.0 parent/v1.13.5 nodes/v1.13.6" ]
  rm -rf "$tmp"
}

@test "lifecycle suite precedes candidate OpenAPI and every remaining selected suite" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
}

# The worker upgrade job runs the lane's copy of kubernetes-latest. Its cap
# has to hold that copy at its ceilings after the measured time before the
# suite, the leak check's budget and the 35-minute report reserve, or the
# preflight refuses every run. The measured parts are read from the comment
# beside the cap, the leak budget from the leak guard, and the comment's
# suite total must be what the preflight computes. The copy's operations are
# pinned, so a step the job is meant to skip shows here before it moves the
# reserve.
@test "the worker upgrade job's cap holds the lane suite it runs" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  bash -c '. "$1"; cozy_worker_upgrade_lane_suite hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml "$2"' _ "$lib" "$tmp/lane.yaml"
  ops=$(yq --output-format=json --indent=0 '[.spec.steps[] | (.try[], .finally[]) | (keys - ["description"])[0] as $k | $k + ":" + (.[$k].timeout // "-")]' "$tmp/lane.yaml")
  [ "$ops" = '["script:67m","script:76m","script:35m","script:25m"]' ] || { echo "lane operations: $ops" >&2; false; }
  [ "$(yq 'select(.kind == "Test") | .metadata.name' "$tmp/lane.yaml")" = kubernetes-latest ]
  reserve=$(COZY_WORKER_UPGRADE_SUITE="$tmp/lane.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight' _ "$lib")
  rm -rf "$tmp"
  cap=$(yq '.jobs["e2e-worker-upgrade"]["timeout-minutes"]' .github/workflows/pull-requests.yaml)
  comment=$(awk '/^  e2e-worker-upgrade:$/ { on = 1 } on && /^    timeout-minutes:/ { exit } on && /^    #/' .github/workflows/pull-requests.yaml | sed 's/^ *# *//' | tr '\n' ' ')
  prep=$(printf '%s\n' "$comment" | grep -oE 'preparation [0-9]+' | grep -oE '[0-9]+')
  install=$(printf '%s\n' "$comment" | grep -oE 'the install [0-9]+' | grep -oE '[0-9]+')
  openapi=$(printf '%s\n' "$comment" | grep -oE 'OpenAPI checks [0-9]+' | grep -oE '[0-9]+')
  suite=$(printf '%s\n' "$comment" | grep -oE '[0-9]+ in all' | grep -oE '[0-9]+')
  leak=$(printf '%s\n' "$comment" | grep -oE 'leak check after it [0-9]+' | grep -oE '[0-9]+')
  budget=$(sed -n 's/^LG_BUDGET=\${COZY_LEAK_BUDGET:-\([0-9]*\)}$/\1/p' hack/e2e-chainsaw/_lib/leak-guard.sh)
  [ -n "$prep" ] && [ -n "$install" ] && [ -n "$openapi" ] && [ -n "$suite" ] && [ -n "$leak" ] && [ -n "$budget" ] || { echo "the cap comment no longer names its parts: $comment" >&2; false; }
  [ "$suite" = "$reserve" ] || { echo "the cap comment counts the suite as ${suite}s, the preflight as ${reserve}s" >&2; false; }
  [ "$leak" = "$budget" ] || { echo "the cap comment counts the leak check as ${leak}s, the leak guard as ${budget}s" >&2; false; }
  left=$(( (cap - 35) * 60 - budget - prep - install - openapi ))
  [ "$left" -ge "$reserve" ] || { echo "cap ${cap}m leaves ${left}s for a ${reserve}s suite" >&2; false; }
}

# E2E (in-tree) runs the whole suite: the operations the worker upgrade job
# leaves out stay in it with their ceilings, and the in-tree job's runner
# never switches to the lane's copy.
@test "the in-tree job keeps every operation of kubernetes-latest" {
  ops=$(yq 'select(document_index == 0)' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml | yq --output-format=json --indent=0 '[.spec.steps[] | (.try[], .finally[]) | select((.script.content // "") | test("cozy_worker_upgrade_run_bounded|cozy_worker_upgrade_default_test") | not) | (keys - ["description"])[0] as $k | $k + ":" + (.[$k].timeout // "-")]')
  [ "$ops" = '["script:67m","script:1m","assert:3m","apply:-","assert:3m","assert:3m","assert:3m","script:1m","script:25m"]' ] || { echo "in-tree operations: $ops" >&2; false; }
  [ "$(yq 'select(document_index == 1) | .metadata.name' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml)" = kubernetes-sc-fallback-default ]
  rc=0; output=$(RUNNER_MODE=off bash hack/testdata/worker-upgrade/runner-order.sh test-file 2>&1) || rc=$?
  case "$output" in *--test-file*|*lane-suite-written*) printf '%s\n' "$output"; false ;; esac
  case "$output" in *' kubernetes-latest'*) ;; *) printf 'kubernetes-latest did not run: %s\n' "$output"; false ;; esac
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh test-file 2>&1) || rc=$?
  case "$output" in *'--test-file chainsaw-upgrade-test'*' kubernetes-latest'*) ;; *) printf '%s\n' "$output"; false ;; esac
  case "$output" in *lane-suite-written*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "the lane's baseline cluster skips the monitoring toggle, which the in-tree job keeps" {
  prelude=$(sed -n '/^    local toggle_monitoring_agents="${6:-}"$/,/^    fi$/p' hack/e2e-chainsaw/_lib/run-kubernetes.sh)
  [ -n "$prelude" ] || { echo "run_kubernetes_test no longer reads the toggle argument" >&2; false; }
  toggle() { COZY_WORKER_UPGRADE_MODE=$1 bash -c 'f() { local test_name=$1; set -- v "$1" p o i true; '"$prelude"'; printf "[%s]\n" "$toggle_monitoring_agents"; }; f "$0"' "$2"; }
  [ "$(toggle required test-latest-version)" = "[]" ]
  [ "$(toggle off test-latest-version)" = "[true]" ]
  [ "$(toggle required test-previous-version)" = "[true]" ]
}

@test "upgrade deadline starts at the actual UTC job start and reserves report time" {
  rc=0; output=$(bash hack/worker-upgrade-inputs.sh deadline 1970-01-01T00:00:00Z 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = 15000 ]
  cap=$(yq '.jobs[] | select(.name == "E2E (worker upgrade)") | .["timeout-minutes"]' .github/workflows/pull-requests.yaml)
  [ "$output" = "$(( (cap - 35) * 60 ))" ]
  rc=0; output=$(bash hack/worker-upgrade-inputs.sh deadline unknown 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
}

@test "required lifecycle refuses a missing deadline before creating resources" {
  rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_budget 600' 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
}

@test "required lifecycle refuses insufficient job headroom" {
  rc=0; output=$(env COZY_WORKER_UPGRADE_DEADLINE=1 bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_budget 600' 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
}

@test "required lifecycle accepts an explicit bounded remaining budget" {
  deadline=$(( $(date +%s) + 720 ))
  rc=0; output=$(env COZY_WORKER_UPGRADE_DEADLINE="$deadline" bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_budget 600' 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
}

# The custom pool must carry the baseline's whole Talos block, so a bump of
# any chart default after the baseline reaches none of its settings.
@test "custom legacy fixture is created classless with the baseline's whole Talos block" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  values="$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
  mkdir -p "${values%/*}"
  baseline='{"version":"v1.13.6","schematicID":"abc123","imageFactoryURL":"https://factory.talos.dev","installerRepository":"registry.example.com/installer","registryMirrors":{"docker.io":{"endpoints":["https://mirror.example.com"]}},"sysctls":{"vm.max_map_count":"262144"},"imageFactoryCA":"CA"}'
  printf '%s\n' "$baseline" | jq '{talos: .}' | yq --input-format=json --output-format=yaml . > "$values"
  create() { (cd "$tmp" && FACTORY="$1" bash -c '
    . "$1"
    COZY_UPGRADE_CONTEXT=synthetic
    cozy_e2e_storage_class() { echo local; }
    cozy_worker_upgrade_minor() { echo v1.34; }
    resolve_talos_image_factory_url() { printf "%s" "$FACTORY"; }
    kubectl() { cat; }
    cozy_worker_upgrade_create_custom example
  ' _ "$lib" 2>&1); }
  rc=0; output=$(create "") || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  actual=$(printf '%s' "$output" | yq --output-format=json)
  [ "$(printf '%s\n' "$actual" | jq --compact-output --sort-keys '.spec.talos')" = "$(printf '%s\n' "$baseline" | jq --compact-output --sort-keys .)" ]
  [ "$(printf '%s\n' "$actual" | jq --raw-output '.spec.version')" = v1.34 ]
  [ "$(printf '%s\n' "$actual" | jq '.spec | has("workerClassName")')" = false ]
  [ "$(printf '%s\n' "$actual" | jq '.spec.kernelModules | length')" -eq 0 ]
  [ "$(printf '%s\n' "$actual" | jq '.spec.minReplicas')" -eq 1 ]
  rc=0; output=$(create https://mirror.example.com) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 0 ]
  actual=$(printf '%s' "$output" | yq --output-format=json)
  [ "$(printf '%s\n' "$actual" | jq --compact-output --sort-keys '.spec.talos')" = "$(printf '%s\n' "$baseline" | jq --compact-output --sort-keys '.imageFactoryURL = "https://mirror.example.com"')" ]
}

@test "custom legacy fixture refuses a baseline without a Talos version or schematic" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  values="$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
  mkdir -p "${values%/*}"
  for talos in 'talos: {schematicID: abc123}' 'talos: {version: v1.13.6}'; do
    printf '%s\n' "$talos" > "$values"
    rc=0; output=$(cd "$tmp" && bash -c '
      . "$1"
      COZY_UPGRADE_CONTEXT=synthetic
      cozy_e2e_storage_class() { echo local; }
      cozy_worker_upgrade_minor() { echo v1.34; }
      resolve_talos_image_factory_url() { :; }
      kubectl() { cat > applied.yaml; }
      cozy_worker_upgrade_create_custom example
    ' _ "$lib" 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
    [ ! -e "$tmp/applied.yaml" ]
    case "$output" in *"baseline kubernetes-nodes values have no talos."*) ;; *) false ;; esac
  done
  rm -rf "$tmp"
}

@test "required lane runs the newest Kubernetes minor both baseline and candidate support" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  mkdir -p "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/files" "$tmp/packages/apps/kubernetes-nodes/files"
  printf '"v1.33": "v1.33.1"\n"v1.35": "v1.35.1"\n"v1.34": "v1.34.1"\n' > "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/files/versions.yaml"
  printf '"v1.36": "v1.36.0"\n"v1.34": "v1.34.2"\n"v1.35": "v1.35.2"\n' > "$tmp/packages/apps/kubernetes-nodes/files/versions.yaml"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_minor' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = v1.35 ]
  printf '"v1.37": "v1.37.0"\n' > "$tmp/packages/apps/kubernetes-nodes/files/versions.yaml"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_minor' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  rm -rf "$tmp"
}

# The migration writes a class into the pools' values; the snapshot after it
# compares what a moved pool must keep and leaves their values out.
@test "no-rollout snapshots preserve identity across the migration without exporting bootstrap material" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
}

@test "application GET default removal is observed separately from unchanged stored values and workers" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh get-defaults 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
}

# snapshot_rejects MUTATION:FILE... runs the snapshot fixture once per
# mutation and requires the comparison itself to fail on FILE of the capture
# after the upgrade, so a failure before the comparison does not pass.
snapshot_rejects() {
  local case rc output
  for case in "$@"; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh "${case%%:*}" 2>&1) || rc=$?
    [ "$rc" -eq 1 ] || { printf '%s: rc %s: %s\n' "$case" "$rc" "$output"; return 1; }
    case "$output" in *"snapshots complete"*"worker-upgrade/after/${case#*:}"*) ;; *) printf '%s: %s\n' "$case" "$output"; return 1 ;; esac
  done
}

@test "no-rollout snapshots reject replacement, restart, template, provider and parent value changes" {
  snapshot_rejects uid:parent/application.json version:custom/machinedeployments-spec.sha256 provider:custom/node.json template:custom/bootstrap.sha256 template-spec:custom/bootstrap.sha256 parent-values:parent/release.json vmi-uid:custom/virtualmachineinstances.json vm-spec:custom/virtualmachines-spec.sha256
}

# Cluster API copies a MachineDeployment's template labels and annotations to
# its MachineSets and Machines in place, without replacing a worker, and the
# copy bumps the generations; the run reports the keys instead of failing.
@test "a template label or annotation Cluster API propagates in place passes and is reported" {
  for case in 'md-label:md0 machinedeployments labels node.cluster.x-k8s.io/node-group: absent -> "pool"' 'md-label:md0 machinesets labels node.cluster.x-k8s.io/node-group: absent -> "pool"' 'md-annotation:custom machinedeployments annotations example.com/note: absent -> "x"' 'ms-label:custom machinesets labels example.com/set-only: absent -> "x"'; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh "${case%%:*}" 2>&1) || rc=$?
    [ "$rc" -eq 0 ] || { printf '%s: %s\n' "${case%%:*}" "$output"; false; }
    printf '%s\n' "$output" | grep --quiet --line-regexp --fixed-strings -- "${case#*:}" || { printf '%s: %s\n' "${case%%:*}" "$output"; false; }
  done
}

@test "a MachineDeployment spec change outside its template labels and annotations fails" {
  snapshot_rejects md-template-metadata:custom/machinedeployments-spec.sha256 md-version:custom/machinedeployments-spec.sha256 md-bootstrap:custom/machinedeployments-spec.sha256 md-infrastructure:custom/machinedeployments-spec.sha256 md-replicas:custom/machinedeployments-spec.sha256 md-strategy:custom/machinedeployments-spec.sha256
}

# A rollout creates a MachineSet of the next revision.
@test "a replaced or re-revisioned MachineSet fails" {
  snapshot_rejects ms-uid:custom/machinesets.json ms-name:custom/machinesets.json ms-revision:custom/machinesets.json
}

@test "a MachineSet spec change outside its template labels and annotations fails" {
  snapshot_rejects ms-template-metadata:custom/machinesets-spec.sha256 ms-version:custom/machinesets-spec.sha256 ms-replicas:custom/machinesets-spec.sha256
}

@test "a MachineDeployment or MachineSet that is not ready fails the capture" {
  for case in md-not-ready:machinedeployments ms-not-ready:machinesets; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh "${case%%:*}" 2>&1) || rc=$?
    [ "$rc" -ne 0 ] || { printf '%s: captured\n' "${case%%:*}"; false; }
    case "$output" in *"snapshots complete"*) printf '%s: %s\n' "${case%%:*}" "$output"; false ;; esac
    case "$output" in *"${case#*:} are not ready"*) ;; *) printf '%s: %s\n' "${case%%:*}" "$output"; false ;; esac
  done
}

@test "a pool that already has a class before the upgrade fails the capture, since nothing would migrate" {
  rc=0; output=$(BEFORE=classed bash hack/testdata/worker-upgrade/snapshot.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"example-md0 already has a WorkerClass before the upgrade"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "the migration moves md0 onto the platform class and the custom pool onto its legacy class" {
  rc=0; output=$(MODE=migrated bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = migrated ]
}

@test "a pool the controller refused to migrate fails at once with the reason" {
  rc=0; output=$(MODE=refused bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the migration left pool md0 without a class: Unresolvable: talos: unknown field"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "a refusal for any reason but ValuesReferences fails the migration at once" {
  rc=0; output=$(MODE=collision bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the migration left pool md0 without a class: ClassCollision: legacy-x holds another spec"*) ;; *) printf '%s\n' "$output"; false ;; esac
  case "$output" in *"within 4s"*) printf '%s\n' "$output"; false ;; esac
}

@test "a ValuesReferences refusal that clears before the ceiling lets the pool migrate" {
  rc=0; output=$(MODE=values-transient CEILING=8 bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = migrated ]
}

@test "a ValuesReferences refusal still present at the ceiling fails with its message" {
  rc=0; output=$(MODE=values-stuck bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *'the migration left pool md0 without a class: ValuesReferences: secrets "pool-values" is forbidden'*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "a pool the controller never migrated, or whose release never reconciled the class, fails at the migration ceiling" {
  for mode in unmigrated unreconciled; do
    rc=0; output=$(MODE=$mode bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
    case "$output" in *"pool md0 was not moved onto a class and reconciled within 4s"*) ;; *) printf '%s: %s\n' "$mode" "$output"; false ;; esac
  done
}

@test "pools on swapped classes fail the class check" {
  rc=0; output=$(MODE=swapped bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"md0 is on legacy-"*", not the platform class talos-"*) ;; *) printf '%s\n' "$output"; false ;; esac
  case "$output" in *"the custom pool is on talos-"*", not a legacy class"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "the class check names each way a pool can land on the wrong class" {
  platform=talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa legacy=legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  good=$(jq --null-input --compact-output --arg p "$platform" --arg l "$legacy" '{md0:{workerClassName:$p,version:"v1.35",substrate:"kubevirt"},custom:{workerClassName:$l,version:"v1.35",substrate:"kubevirt"},classes:[{metadata:{name:$p},spec:{bootstrap:"talos",talos:{version:"v1.13.12"}}},{metadata:{name:$l},spec:{bootstrap:"talos",talos:{version:"v1.13.12",schematicID:"abc"},kernelModules:[]}},{metadata:{name:"hoster-class"},spec:{}}]}')
  check() { printf '%s\n' "$1" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_classes_valid v1.35 v1.13.12 abc' 2>&1; }
  rc=0; output=$(check "$good") || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  rc=0; output=$(printf '' | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_classes_valid v1.35 v1.13.12 abc' 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"no migration report to judge"*) ;; *) printf '%s\n' "$output"; false ;; esac
  while IFS='@' read -r mutation message; do
    rc=0; output=$(check "$(printf '%s\n' "$good" | jq --compact-output "$mutation")") || rc=$?
    [ "$rc" -ne 0 ] || { echo "accepted: $mutation" >&2; false; }
    case "$output" in *"$message"*) ;; *) printf '%s: %s\n' "$mutation" "$output"; false ;; esac
  done <<'CASES'
del(.md0.workerClassName)@md0 is on no class
.classes += [{metadata:{name:("talos-" + ("c" * 40))}}]@want one platform class, found 2
.custom.workerClassName = "hoster-class"@the custom pool is on hoster-class, not a legacy class
.classes |= map(select(.metadata.name | startswith("legacy-") | not))@does not exist
.classes[1].spec.talos.version = "v1.13.6"@does not carry the custom pool settings
.classes[1].spec.talos.schematicID = "other"@does not carry the custom pool settings
del(.classes[1].spec.kernelModules)@does not carry the custom pool settings
.md0.version = "v1.34"@pool md0 has version v1.34
del(.custom.substrate)@pool custom has version v1.35 and substrate unset
CASES
}

@test "the moved chart default keys are empty when the baseline and the candidate agree" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  mkdir -p "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes" "$tmp/packages/apps/kubernetes-nodes/files"
  jq '.talos | {talos: .}' packages/apps/kubernetes-nodes/files/worker-defaults.json | yq --input-format=json --output-format=yaml . > "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
  cp packages/apps/kubernetes-nodes/files/worker-defaults.json "$tmp/packages/apps/kubernetes-nodes/files/"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_talos_defaults_moved' _ "$lib" 2>&1) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 0 ]
  [ -z "$output" ] || { printf '%s\n' "$output"; false; }
}

@test "the moved chart default keys name each key that differs" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  mkdir -p "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes" "$tmp/packages/apps/kubernetes-nodes/files"
  jq '.talos | {talos: .}' packages/apps/kubernetes-nodes/files/worker-defaults.json | yq --input-format=json --output-format=yaml . > "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
  jq '.talos.version = "v1.13.99" | .talos.schematicID = "other"' packages/apps/kubernetes-nodes/files/worker-defaults.json > "$tmp/packages/apps/kubernetes-nodes/files/worker-defaults.json"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_talos_defaults_moved' _ "$lib" 2>&1) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'schematicID\nversion')" ]
}

# md0 must have replaced its worker on the candidate's defaults before its
# first capture after the move becomes its reference.
@test "md0 counts as moved only on templates that render the candidate defaults" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  mkdir -p "$tmp/packages/apps/kubernetes-nodes/files"
  printf '%s\n' '{"talos":{"version":"v1.13.20","schematicID":"newschematic"}}' > "$tmp/packages/apps/kubernetes-nodes/files/worker-defaults.json"
  settled() { (cd "$tmp" && TEMPLATE="$1" UPDATED="${2:-1}" VMS="${3:-1}" VMIS="${4:-1}" bash -c '. "$1"
    _cozy_worker_upgrade_md0_roll_secs=3
    kubectl() {
      case " $* " in
        *" get machinedeployments."*) echo "{\"metadata\":{\"generation\":2},\"spec\":{\"template\":{\"spec\":{\"bootstrap\":{\"configRef\":{\"name\":\"b\"}},\"infrastructureRef\":{\"name\":\"i\"}}}},\"status\":{\"observedGeneration\":2,\"replicas\":1,\"updatedReplicas\":$UPDATED,\"v1beta2\":{\"readyReplicas\":1}}}" ;;
        *" get machines."*) echo "{\"items\":[{\"status\":{\"phase\":\"Running\",\"nodeRef\":{\"name\":\"n\"}}}]}" ;;
        *" get virtualmachines "*) jq --null-input --argjson n "$VMS" "{items:([range(\$n) | {spec:{template:{metadata:{labels:{\"cluster.x-k8s.io/deployment-name\":\"kubernetes-example-md0\"}}}}}] + [{spec:{template:{metadata:{labels:{\"cluster.x-k8s.io/deployment-name\":\"kubernetes-example-custom\"}}}}}])}" ;;
        *" get virtualmachineinstances "*) jq --null-input --argjson n "$VMIS" "{items:[range(\$n) | {}]}" ;;
        *" get talosconfigtemplates."*|*" get kubevirtmachinetemplates."*) echo "{\"spec\":{\"image\":\"$TEMPLATE\"}}" ;;
        *" delete pod "*) echo deleted ;;
        *) echo "unexpected: $*" >&2; return 1 ;;
      esac
    }
    cozy_worker_upgrade_workloads() { echo "placed $2"; }
    cozy_worker_upgrade_md0_settled example' _ "$lib" 2>&1); }
  rc=0; output=$(settled factory/newschematic/v1.13.20) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = "placed md0" ]
  rc=0; output=$(settled factory/oldschematic/v1.13.12) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"does not render the candidate defaults newschematic/v1.13.20"*) ;; *) printf '%s\n' "$output"; false ;; esac
  # The only replica still on the old generation is not the move.
  rc=0; output=$(settled factory/newschematic/v1.13.20 0) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"md0 did not move onto the candidate defaults within 3s"*) ;; *) printf '%s\n' "$output"; false ;; esac
  # The old worker's VM or VMI outliving its Machine is not the move yet.
  for guests in "2 1" "1 2"; do
    rc=0; output=$(settled factory/newschematic/v1.13.20 1 $guests) || rc=$?
    [ "$rc" -ne 0 ] || { echo "settled with VMs and VMIs $guests" >&2; false; }
    case "$output" in *"md0 did not move onto the candidate defaults within 3s"*) ;; *) printf '%s\n' "$output"; false ;; esac
  done
  rm -rf "$tmp"
}

@test "a tenant Node that is not Ready or not a KubeVirt guest fails the capture itself" {
  for mutation in node-not-ready node-foreign-provider; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh "$mutation" 2>&1) || rc=$?
    [ "$rc" -ne 0 ] || { echo "accepted: $mutation" >&2; false; }
    case "$output" in *"snapshots complete"*) printf '%s: %s\n' "$mutation" "$output"; false ;; esac
  done
}

@test "a non-running worker fails even when the snapshot is called in an OR list" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/snapshot.sh not-ready 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"snapshots complete"*) false ;; esac
}

@test "upgrade preserves installer overrides and captures only after candidate convergence" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/upgrade-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\ncontrollers\nplatform-roots\nrelease-actions\nmigration\ntenant\nsnapshot\ninterval\nsnapshot\nverified')" ]
}

# order_rejected_on MODE PART runs the upgrade-order fixture in MODE, leaving
# its events in $output, and requires it to fail with the comparison itself
# failing on PART (sample/pool), so a failure before the comparison does not
# pass.
order_rejected_on() {
  local tmp rc=0
  tmp=$(mktemp -d)
  output=$(APPLY_OUTPUT="$tmp/apply" bash hack/testdata/worker-upgrade/upgrade-order.sh "$1" 2>&1) || rc=$?
  grep --quiet --fixed-strings "worker-upgrade/$2/identity" "$tmp/apply" || { cat "$tmp/apply" >&2; rm -rf "$tmp"; return 1; }
  rm -rf "$tmp"
  [ "$rc" -ne 0 ]
}

@test "a moved worker on unchanged chart defaults fails the run and is not verified" {
  order_rejected_on md0-rolled after/md0
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\ncontrollers\nplatform-roots\nrelease-actions\nmigration\ntenant\nsnapshot')" ]
}

# md0 stores no OS setting, so when the chart defaults move it follows them
# as it did before WorkerClass; the custom pool still must not roll.
@test "moved chart defaults let md0 move once, record the keys and still hold the custom pool" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/upgrade-order.sh moved 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\ncontrollers\nplatform-roots\nrelease-actions\nmigration\ntenant\nmd0-settled\nsnapshot\ninterval\nsnapshot\nchart defaults changed between baseline and candidate: version\nverified')" ]
}

@test "moved chart defaults do not excuse a custom worker that rolled" {
  order_rejected_on moved-custom-rolled after/custom
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\ncontrollers\nplatform-roots\nrelease-actions\nmigration\ntenant\nmd0-settled\nsnapshot\nchart defaults changed between baseline and candidate: version')" ] || { printf '%s\n' "$output"; false; }
}

@test "moved chart defaults do not excuse md0 rolling a second time" {
  order_rejected_on moved-md0-again stable/md0
  case "$output" in *verified*) printf '%s\n' "$output"; false ;; esac
}

@test "a worker that differs right after the upgrade fails the run before the stable sample and is not verified" {
  order_rejected_on after-rolled after/custom
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\ncontrollers\nplatform-roots\nrelease-actions\nmigration\ntenant\nsnapshot')" ]
}

@test "a worker that differs at the stable sample fails the run and is not verified" {
  order_rejected_on stable-rolled stable/custom
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\ncontrollers\nplatform-roots\nrelease-actions\nmigration\ntenant\nsnapshot\ninterval\nsnapshot')" ]
}

@test "the upgrade's controller identity follows its PackageSource namespace" {
  rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_controllers' 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  actual=$(yq --unwrapScalar '.spec.variants[].components[] | select(.name == "kubernetes-worker-classes") | .install.namespace' packages/core/platform/sources/kubernetes-worker-classes.yaml | sort --unique)
  [ "$output" = "$actual kubernetes-worker-classes" ]
}

@test "upgrade root validation rejects misplaced or duplicate controller identities" {
  for roots in \
    '[{"name":"kubernetes-worker-classes","namespace":"cozy-other","uid":"a"}]' \
    '[{"name":"kubernetes-worker-classes","namespace":"cozy-system","uid":"a"},{"name":"other","namespace":"cozy-system","uid":"a"}]'; do
    rc=0; output=$(env ROOTS="$roots" bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_roots_valid <(echo "[]") <<< "$ROOTS"' 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
  done
}

@test "candidate readiness uses the controller namespace" {
  tmp=$(mktemp -d)
  rc=0; output=$(bash hack/testdata/worker-upgrade/candidate-ready.sh "$tmp" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  rm -rf "$tmp"
}

# A controller Deployment can appear after the release that renders it is
# Ready, so the check waits for it.
@test "a controller Deployment that appears after convergence is waited for" {
  tmp=$(mktemp -d)
  rc=0; output=$(bash hack/testdata/worker-upgrade/candidate-ready.sh "$tmp" late 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  grep --quiet '^cozy-system deployment/kubernetes-worker-classes$' "$tmp/events"
  [ "$(cat "$tmp/late-reads")" = 1 ]
  rm -rf "$tmp"
}

# The upgrade baseline is pinned, so every platform workload main gained since
# then is created by the upgrade, not only the ones this lane installs.
@test "upgrade platform roots are every platform workload the upgrade created" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-roots.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "new-root worker-root" ]
}

@test "upgrade platform roots refuse a candidate without an intended controller" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-roots.sh missing-controller 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"kubernetes-worker-classes"*) ;; *) false ;; esac
}

@test "candidate readiness refuses an absent or wrong-namespace controller explicitly" {
  tmp=$(mktemp -d)
  for mode in absent wrong-namespace; do
    mkdir "$tmp/$mode"
    rc=0; output=$(bash hack/testdata/worker-upgrade/candidate-ready.sh "$tmp/$mode" "$mode" 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
    case "$output" in *"candidate deployment cozy-system/kubernetes-worker-classes is missing"*) ;; *) false ;; esac
  done
  rm -rf "$tmp"
}

@test "candidate readiness waits for app generators to consume the candidate bundle" {
  tmp=$(mktemp -d)
  for mode in current old-source; do
    mkdir "$tmp/$mode"
    rc=0; output=$(bash hack/testdata/worker-upgrade/candidate-ready.sh "$tmp/$mode" ready "$mode" 2>&1) || rc=$?
    if [ "$mode" = current ]; then
      [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
      grep --quiet '^app-artifacts$' "$tmp/$mode/events"
    else
      [ "$rc" -eq 1 ]
      case "$output" in *"candidate app artifacts did not converge"*) ;; *) false ;; esac
    fi
  done
  rm -rf "$tmp"
}

@test "candidate readiness refuses a controller that exists but is not ready" {
  tmp=$(mktemp -d)
  rc=0; output=$(bash hack/testdata/worker-upgrade/candidate-ready.sh "$tmp" not-ready 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"candidate deployment cozy-system/kubernetes-worker-classes is not ready"*) ;; *) false ;; esac
  rm -rf "$tmp"
}

@test "unchanged app digests count only after their generators consumed the candidate bundle" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/app-artifacts.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  for mutation in old-source stale-generation stale-output stale-generator-uid wrong-source-name wrong-source-kind wrong-source-version wrong-source-namespace owner-only missing-generator; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/app-artifacts.sh "$mutation" 2>&1) || rc=$?
    [ "$rc" -eq 1 ] || { printf '%s: %s\n' "$mutation" "$output"; false; }
  done
}

@test "an unchanged deployed release is valid once its candidate artifact has converged" {
  state='{"metadata":{"generation":7},"status":{"observedGeneration":7,"conditions":[{"type":"Ready","status":"True"}],"history":[{"status":"deployed","version":2}]}}'
  rc=0; output=$(printf '%s\n' "$state" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_release_current 2' 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
}

@test "release convergence rejects a revision older than the baseline" {
  for version in 1 3; do
    state=$(jq --null-input --argjson version "$version" '{metadata:{generation:7},status:{observedGeneration:7,conditions:[{type:"Ready",status:"True"}],history:[{status:"deployed",version:$version}]}}')
    rc=0; output=$(printf '%s\n' "$state" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_release_current 2' 2>&1) || rc=$?
    if [ "$version" -eq 1 ]; then
      [ "$rc" -ne 0 ]
    else
      [ "$rc" -eq 0 ]
    fi
  done
}

@test "a platform release counts as converged only once it reconciled its source's current artifact" {
  rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_unconverged' < hack/testdata/worker-upgrade/platform-releases.json 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$(printf '%s\n' "$output" | tr '\n' ' ')" = "cozy-x/lagging cozy-x/notready cozy-x/orphan cozy-x/stale " ]
}

@test "a platform producer with matching baseline artifact and release is still pending" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-producers.sh old-producer 2>&1) || rc=$?
  [ "$rc" -eq 1 ] || { printf '%s\n' "$output"; false; }
  case "$output" in *"platform artifact producers have not consumed the candidate bundle"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "current platform producers permit unchanged deployed artifacts but reject stale inventory" {
  for mode in current platform-source; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/platform-producers.sh "$mode" 2>&1) || rc=$?
    [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  done
  for mode in stale-inventory wrong-source-name wrong-source-namespace stale-generator-uid; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/platform-producers.sh "$mode" 2>&1) || rc=$?
    [ "$rc" -eq 1 ] || { printf '%s\n' "$output"; false; }
    case "$output" in *"platform artifact producers have not consumed the candidate bundle"*) ;; *) printf '%s\n' "$output"; false ;; esac
  done
}

@test "platform convergence uses native semver and non-semver revision tokens" {
  for entry in 'latest full' 'nightly full' '1.2.3-01 full' '18446744073709551616 full' '1 digest' 'v1.2 digest' '01.02.03 digest' 'v1.2.3_build.1 digest'; do
    tag=${entry% *}
    token_kind=${entry#* }
    revision="$tag@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
    token=$revision
    [ "$token_kind" != digest ] || token=${revision#*@}
    for mode in current stale alternate; do
      observed=$token
      [ "$mode" != stale ] || observed=sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
      if [ "$mode" = alternate ]; then
        if [ "$token_kind" = full ]; then observed=${revision#*@}; else observed=$revision; fi
      fi
      state=$(jq --null-input --arg revision "$revision" --arg observed "$observed" '{items:[
        {kind:"ExternalArtifact",metadata:{namespace:"cozy-x",name:"chart"},status:{artifact:{revision:$revision}}},
        {kind:"HelmRelease",metadata:{namespace:"cozy-x",name:"release",generation:2},spec:{chartRef:{kind:"ExternalArtifact",name:"chart"}},status:{observedGeneration:2,conditions:[{type:"Ready",status:"True"}],lastAttemptedRevisionDigest:$observed}}]}')
      rc=0; output=$(printf '%s\n' "$state" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_unconverged' 2>&1) || rc=$?
      [ "$rc" -eq 0 ]
      if [ "$mode" = current ]; then
        [ -z "$output" ] || { printf '%s: %s\n' "$tag" "$output"; false; }
      else
        [ "$output" = cozy-x/release ] || { printf '%s %s: %s\n' "$tag" "$mode" "$output"; false; }
      fi
    done
  done
}

@test "a stalled platform release fails convergence at once instead of waiting out the deadline" {
  list='{"items":[
    {"kind":"HelmRelease","metadata":{"namespace":"cozy-x","name":"broken","generation":4},"spec":{},"status":{"conditions":[{"type":"Ready","status":"False"},{"type":"Stalled","status":"True","reason":"InvalidChartReference","message":"chart not found"}]}},
    {"kind":"HelmRelease","metadata":{"namespace":"cozy-x","name":"paused"},"spec":{"suspend":true},"status":{"conditions":[{"type":"Stalled","status":"True"}]}},
    {"kind":"HelmRelease","metadata":{"namespace":"cozy-x","name":"retrying"},"spec":{},"status":{"conditions":[{"type":"Ready","status":"False"},{"type":"Stalled","status":"False"}]}}]}'
  rc=0; output=$(LIST="$list" bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; kubectl() { printf "%s\n" "$LIST"; }; sleep() { echo slept; exit 3; }; cozy_worker_upgrade_platform_converged ctx' 2>&1) || rc=$?
  [ "$rc" -eq 1 ]
  [ "$output" = "HelmRelease cozy-x/broken stalled while applying generation 4: InvalidChartReference: chart not found" ]
}

# A failed action with a later one above it stays in the history, so the
# history guard would fail the run anyway; one still at the head may be a
# first install that a retry rewrites to superseded, so the wait goes on.
@test "only a settled failed action on a platform release that retries in place fails convergence at once" {
  tmp=$(mktemp -d)
  mkdir -p "$tmp/_out"
  printf '%s\n' '{}' > "$tmp/_out/worker-upgrade-platform-history-before.json"
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  pending='{"kind":"HelmRelease","metadata":{"namespace":"cozy-x","name":"pending"},"spec":{},"status":{"conditions":[{"type":"Ready","status":"False"}]}}'
  settled='{"items":[{"kind":"HelmRelease","metadata":{"namespace":"cozy-x","name":"upgraded"},"spec":{"install":{"strategy":{"name":"RetryOnFailure"}}},"status":{"conditions":[{"type":"Ready","status":"False"}],"history":[{"version":3,"status":"deployed","digest":"sha256:c"},{"version":2,"status":"failed","digest":"sha256:b"}]}},'"$pending"']}'
  head='{"items":[{"kind":"HelmRelease","metadata":{"namespace":"cozy-x","name":"installing"},"spec":{"install":{"strategy":{"name":"RetryOnFailure"}}},"status":{"conditions":[{"type":"Ready","status":"False"}],"history":[{"version":1,"status":"failed","digest":"sha256:a"}]}},'"$pending"']}'
  rc=0; output=$(cd "$tmp" && LIB="$lib" LIST="$settled" bash -c '. "$LIB"; kubectl() { printf "%s\n" "$LIST"; }; sleep() { echo slept; exit 3; }; cozy_worker_upgrade_platform_converged ctx' 2>&1) || rc=$?
  [ "$rc" -eq 1 ] || { printf 'settled: %s\n' "$output"; false; }
  [ "$output" = "FAIL HelmRelease cozy-x/upgraded (install strategy RetryOnFailure) recorded v2 failed after the upgrade began" ]
  rc=0; output=$(cd "$tmp" && LIB="$lib" LIST="$head" bash -c '. "$LIB"; kubectl() { printf "%s\n" "$LIST"; }; sleep() { echo slept; exit 3; }; cozy_worker_upgrade_platform_converged ctx' 2>&1) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 3 ] || { printf 'head: %s\n' "$output"; false; }
  [ "$output" = slept ]
}

@test "a stalled tenant release fails the Helm action wait at once instead of waiting out the deadline" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  mkdir -p "$tmp/_out/cozyreport/snapshots/worker-upgrade"
  printf '%s\n' '{"name":"kubernetes-p","version":1}' > "$tmp/_out/worker-upgrade-release-revisions.jsonl"
  rc=0; output=$(cd "$tmp" && LIB="$lib" COZY_UPGRADE_CONTEXT=ctx bash -c '. "$LIB"; kubectl() { printf "%s\n" "{\"kind\":\"HelmRelease\",\"metadata\":{\"namespace\":\"tenant-test\",\"name\":\"kubernetes-p\",\"generation\":2},\"spec\":{},\"status\":{\"conditions\":[{\"type\":\"Stalled\",\"status\":\"True\",\"reason\":\"UpgradeFailed\",\"message\":\"retries exhausted\"}]}}"; }; cozy_guard_helmrelease() { :; }; sleep() { echo slept; exit 3; }; cozy_worker_upgrade_releases_ready p' 2>&1) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 1 ]
  [ "$output" = "HelmRelease tenant-test/kubernetes-p stalled while applying generation 2: UpgradeFailed: retries exhausted" ]
}

@test "candidate convergence failure prevents after evidence and new creates" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/upgrade-order.sh fail 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source')" ]
}

@test "upgrade platform roots do not hide unrelated tenant leaks" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-leaks.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = tenant-test/tenant ]
}

@test "new default-class Node identity requires provider, tenant annotation and Ready" {
  node='{"metadata":{"annotations":{"cluster.x-k8s.io/cluster-namespace":"tenant-test"}},"spec":{"providerID":"kubevirt://worker"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}'
  rc=0; output=$(printf '%s\n' "$node" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_node_identity' 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  for mutation in '.spec.providerID=""' '.metadata.annotations["cluster.x-k8s.io/cluster-namespace"]="other"' '.status.conditions[0].status="False"'; do
    invalid=$(printf '%s\n' "$node" | jq "$mutation")
    rc=0; output=$(printf '%s\n' "$invalid" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_node_identity' 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
  done
}

@test "default Talos proof drains its new guest" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/default-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'connect\ncreate-one\nnode-identity\nscheduled-pod\nscale-zero-and-drain\nlate-snapshot')" ]
}

@test "a worker that differs at the late sample after the default-class step fails it" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  for part in parent md0 custom; do
    mkdir -p "$tmp/_out/cozyreport/snapshots/worker-upgrade/before/$part"
    printf '%s\n' identity > "$tmp/_out/cozyreport/snapshots/worker-upgrade/before/$part/identity"
  done
  mkdir -p "$tmp/_out/cozyreport/snapshots/worker-upgrade/before-observations"
  for part in md0-machinedeployments md0-machinesets custom-machinedeployments custom-machinesets; do printf '%s\n' '{"labels":{},"annotations":{}}' > "$tmp/_out/cozyreport/snapshots/worker-upgrade/before-observations/$part-template-metadata.json"; done
  late() { (cd "$tmp" && LATE="$1" bash -c '. "$1"; cozy_worker_upgrade_snapshot() { local p; for p in parent md0 custom; do mkdir -p "$2/$p"; printf "%s\n" identity > "$2/$p/identity"; done; printf "%s\n" "$LATE" > "$2/custom/identity"; mkdir -p "$2-observations"; cp _out/cozyreport/snapshots/worker-upgrade/before-observations/*-template-metadata.json "$2-observations/"; }; cozy_worker_upgrade_default_late example' _ "$lib" 2>&1); }
  rc=0; output=$(late identity) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  rc=0; output=$(late restarted) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -ne 0 ]
  case "$output" in *"worker-upgrade/late/custom/identity"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

# A release that failed an action and recovered under RetryOnFailure is current
# and Ready again; only the history guard sees that it failed.
@test "platform convergence judges actions the upgrade caused, and the default pool's scale-down runs the history guard" {
  tmp=$(mktemp -d)
  for history in failed:v4 uninstalled:v4 reset:v1 new-release:v4; do
    rc=0; output=$(HISTORY=${history%%:*} bash hack/testdata/worker-upgrade/platform-producers.sh current 2>&1) || rc=$?
    [ "$rc" -ne 0 ] || { printf '%s: %s\n' "$history" "$output"; false; }
    case "$output" in *"FAIL HelmRelease cozy-cluster-api/capi-providers-infraprovider (install strategy RetryOnFailure) recorded ${history#*:} "*" after the upgrade began"*) ;; *) printf '%s: %s\n' "$history" "$output"; false ;; esac
  done
  rc=0; output=$(HISTORY=missing-baseline bash hack/testdata/worker-upgrade/platform-producers.sh current 2>&1) || rc=$?
  [ "$rc" -ne 0 ] || { printf 'missing-baseline: %s\n' "$output"; false; }
  rc=0; output=$(HISTORY=note bash hack/testdata/worker-upgrade/platform-producers.sh current 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  case "$output" in *"NOTE HelmRelease cozy-cluster-api/capi-providers-infraprovider (install strategy <unset>) recorded v4 failed"*) ;; *) printf '%s\n' "$output"; false ;; esac
  for history in baseline-failed suspended-failed; do
    rc=0; output=$(HISTORY=$history bash hack/testdata/worker-upgrade/platform-producers.sh current 2>&1) || rc=$?
    [ "$rc" -eq 0 ] || { printf '%s: %s\n' "$history" "$output"; false; }
  done
  rc=0; output=$(GUARD_LOG="$tmp/drain" bash hack/testdata/worker-upgrade/default-drain.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  # The pool is scaled down only once its release passed the history guard.
  [ "$(cat "$tmp/drain")" = "$(printf 'tenant-test/kubernetes-nodes-example-default-create required\nscale')" ]
  rc=0; output=$(GUARD_FAIL=1 GUARD_LOG="$tmp/failed" bash hack/testdata/worker-upgrade/default-drain.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  if grep -qx scale "$tmp/failed"; then false; fi
  rm -rf "$tmp"
}

@test "the platform history baseline records the digest of each release's actions" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  rc=0; output=$(cd "$tmp" && mkdir _out && bash -c '
    . "$1"
    kubectl() { echo "{\"items\":[{\"metadata\":{\"namespace\":\"cozy-a\",\"name\":\"one\"},\"status\":{\"history\":[{\"version\":4,\"digest\":\"sha256:b\"},{\"version\":3,\"digest\":\"sha256:a\"}]}},{\"metadata\":{\"namespace\":\"cozy-b\",\"name\":\"new\"},\"status\":{}}]}"; }
    cozy_worker_upgrade_platform_history_before synthetic && cat _out/worker-upgrade-platform-history-before.json
  ' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s' "$output" | jq --compact-output --sort-keys .)" = '{"cozy-a/one":["sha256:b","sha256:a"],"cozy-b/new":[]}' ]
  rm -rf "$tmp"
}

@test "the default-class pool is judged by the history guard once its release is ready" {
  for guard in pass fail; do
    rc=0; output=$(GUARD=$guard bash -c '
      . hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
      COZY_UPGRADE_CONTEXT=synthetic
      cozy_e2e_storage_class() { echo local; }
      cozy_worker_upgrade_minor() { echo v1.34; }
      kubectl() { case " $* " in *" apply "*) cat >/dev/null ;; *" get kubernetesnodeses"*) echo "{\"spec\":{\"workerClassName\":\"talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\"}}" ;; esac; }
      cozy_worker_upgrade_platform_class() { echo talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; }
      cozy_worker_upgrade_pool_release() { echo "ready $1"; }
      cozy_guard_helmrelease() { echo "guard $1/$2 ${3:-}"; [ "$GUARD" = pass ]; }
      cozy_worker_upgrade_default_create example
    ' 2>&1) || rc=$?
    case "$output" in *"ready kubernetes-nodes-example-default-create"*"guard tenant-test/kubernetes-nodes-example-default-create required"*) ;; *) printf '%s\n' "$output"; false ;; esac
    if [ "$guard" = pass ]; then [ "$rc" -eq 0 ]; else [ "$rc" -ne 0 ]; fi
  done
}

# Admission stores the class an alias resolves to, so a pool created without
# one must hold the platform class's own name, not the alias or another class.
@test "a pool created after the upgrade without a class must get the platform class" {
  for stored in talos legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb; do
    rc=0; output=$(STORED=$stored bash -c '
      . hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
      COZY_UPGRADE_CONTEXT=synthetic
      cozy_e2e_storage_class() { echo local; }
      cozy_worker_upgrade_minor() { echo v1.34; }
      kubectl() { case " $* " in *" apply "*) cat >/dev/null ;; *" get kubernetesnodeses"*) echo "{\"spec\":{\"workerClassName\":\"$STORED\"}}" ;; esac; }
      cozy_worker_upgrade_platform_class() { echo talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; }
      cozy_worker_upgrade_pool_release() { echo "ready $1"; }
      cozy_guard_helmrelease() { echo "guard $2"; }
      cozy_worker_upgrade_default_create example
    ' 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
    case "$output" in *"a pool created without a class got \"$stored\", not the platform class talos-"*) ;; *) printf '%s\n' "$output"; false ;; esac
    case "$output" in *"ready "*) printf 'waited on a pool on the wrong class: %s\n' "$output"; false ;; esac
  done
}

@test "the platform class is the one talos-<hash> class, and none or two fail" {
  platform=talos-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
  for items in \
    "[{\"metadata\":{\"name\":\"$platform\"}},{\"metadata\":{\"name\":\"legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\"}},{\"metadata\":{\"name\":\"talos\"}}]@0@$platform" \
    "[{\"metadata\":{\"name\":\"legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\"}}]@1@" \
    "[{\"metadata\":{\"name\":\"$platform\"}},{\"metadata\":{\"name\":\"talos-cccccccccccccccccccccccccccccccccccccccc\"}}]@1@"; do
    want_rc=${items#*@}; want_out=${want_rc#*@}; want_rc=${want_rc%%@*}; items=${items%%@*}
    rc=0; output=$(ITEMS=$items bash -c '
      . hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
      COZY_UPGRADE_CONTEXT=synthetic
      kubectl() { printf "{\"items\":%s}\n" "$ITEMS"; }
      cozy_worker_upgrade_platform_class
    ' 2>/dev/null) || rc=$?
    if [ "$want_rc" -eq 0 ]; then [ "$rc" -eq 0 ] && [ "$output" = "$want_out" ]; else [ "$rc" -ne 0 ]; fi
  done
}

@test "the default guest gets its whole drain budget after the scale-down settles" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/default-drain.sh late 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
}

@test "default guest slot is not released while a launcher is still running" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/default-drain.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  rc=0; output=$(bash hack/testdata/worker-upgrade/default-drain.sh busy 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"did not drain: machines=0 vmis=0 vms=0 launchers=1 claims=0"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "required pre-suite read failures prevent every candidate check" {
  for failure in clock-fail baseline-fail; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh "$failure" 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
    [ -z "$output" ]
  done
}

@test "required pre-suite reads cannot outlive the remaining suite budget" {
  for mode in clock-hang baseline-hang; do
    started=$(date +%s)
    rc=0; output=$(FIXTURE_SLEEP=18 RUNNER_HEADROOM=302 bash hack/testdata/worker-upgrade/runner-order.sh "$mode" 2>&1) || rc=$?
    elapsed=$(( $(date +%s) - started ))
    printf '%s exit=%s elapsed=%ss output=%s\n' "$mode" "$rc" "$elapsed" "$output"
    [ "$elapsed" -lt 12 ]
    [ "$rc" -eq 1 ]
    case "$output" in *kubernetes-latest*|*openapi*) false ;; esac
    case "$output" in read-started*) ;; *) false ;; esac
    case "$output" in *"synthetic: required upgrade job budget"*) ;; *) false ;; esac
  done
}

@test "a successful pre-suite read past the deadline admits no suite" {
  for mode in clock-late baseline-late; do
    rc=0; output=$(RUNNER_HEADROOM=302 bash hack/testdata/worker-upgrade/runner-order.sh "$mode" 2>&1) || rc=$?
    [ "$rc" -eq 1 ]
    case "$output" in *kubernetes-latest*|*openapi*) printf '%s: %s\n' "$mode" "$output"; false ;; esac
    case "$output" in read-past-deadline*) ;; *) printf '%s: the pre-suite read was not admitted: %s\n' "$mode" "$output"; false ;; esac
    case "$output" in *"synthetic: required upgrade job budget"*) ;; *) false ;; esac
  done
}

@test "required post-suite leak reads are bounded and reported unchecked" {
  started=$(date +%s)
  rc=0; output=$(FIXTURE_SLEEP=18 RUNNER_HEADROOM=60 RUNNER_LEAK_BUDGET=2 RUNNER_POST_REMAINING=2 bash hack/testdata/worker-upgrade/runner-order.sh post-hang 2>&1) || rc=$?
  elapsed=$(( $(date +%s) - started ))
  printf 'exit=%s elapsed=%ss output=%s\n' "$rc" "$elapsed" "$output"
  [ "$elapsed" -lt 12 ]
  [ "$rc" -eq 1 ]
  case "$output" in *"unchecked:"*"leak check budget exhausted"*) ;; *) false ;; esac
  case "$output" in *openapi*|*postgres*|*bucket*|*"leaked:"*) false ;; esac
}

@test "an exhausted post-suite budget does not start a disabled timeout" {
  rc=0; output=$(RUNNER_LEAK_BUDGET=2 RUNNER_HEADROOM=60 bash hack/testdata/worker-upgrade/runner-order.sh post-budget-gone 2>&1) || rc=$?
  [ "$rc" -eq 1 ]
  case "$output" in *"unchecked:"*"leak check budget exhausted"*) ;; *) printf '%s\n' "$output"; false ;; esac
  case "$output" in *post-check-was-invoked*|*openapi*|*postgres*|*bucket*|*"leaked:"*) false ;; esac
}

@test "bounded post-suite checks preserve clock baseline and platform root state" {
  for budget in 0 300; do
    rc=0; output=$(RUNNER_LEAK_BUDGET=$budget bash hack/testdata/worker-upgrade/runner-order.sh post-state 2>&1) || rc=$?
    [ "$rc" -eq 0 ] || { printf 'budget=%s: %s\n' "$budget" "$output"; false; }
    [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
  done
}

@test "required post-suite checks preserve inconclusive and proven-leak outcomes" {
  for mode in post-read-error post-proven-leak; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh "$mode" 2>&1) || rc=$?
    [ "$rc" -eq 1 ]
    if [ "$mode" = post-read-error ]; then
      case "$output" in *"unchecked:"*) ;; *) false ;; esac
      case "$output" in *"leaked:"*) false ;; esac
    else
      case "$output" in *"leaked:"*) ;; *) false ;; esac
      case "$output" in *"unchecked:"*) false ;; esac
    fi
    case "$output" in *openapi*|*postgres*|*bucket*) false ;; esac
  done
}

@test "required phase deadline stops nested suite timeout groups" {
  for mode in suite-nested suite-cozy-nested; do
    started=$(date +%s)
    rc=0; output=$(FIXTURE_SLEEP=30 RUNNER_HEADROOM=310 bash hack/testdata/worker-upgrade/runner-order.sh "$mode" 2>&1) || rc=$?
    elapsed=$(( $(date +%s) - started ))
    printf '%s exit=%s elapsed=%s output=%s\n' "$mode" "$rc" "$elapsed" "$output"
    [ "$elapsed" -lt 22 ]
    [ "$rc" -eq 1 ]
    case "$output" in *nested-complete*|*openapi*|*postgres*|*bucket*) false ;; esac
    case "$output" in kubernetes-latest*"ran out while"*) ;; *) false ;; esac
  done
}

@test "required phase deadline stops nested OpenAPI timeout groups" {
  started=$(date +%s)
  rc=0; output=$(FIXTURE_SLEEP=30 RUNNER_HEADROOM=310 bash hack/testdata/worker-upgrade/runner-order.sh openapi-nested 2>&1) || rc=$?
  elapsed=$(( $(date +%s) - started ))
  printf 'exit=%s elapsed=%s output=%s\n' "$rc" "$elapsed" "$output"
  [ "$elapsed" -lt 22 ]
  case "$output" in *openapi*"ran out during the candidate OpenAPI checks"*) ;; *) false ;; esac
  [ "$rc" -eq 1 ]
  case "$output" in *nested-complete*|*postgres*|*bucket*) false ;; esac
  case "$output" in *"synthetic: required upgrade"*"budget"*) ;; *) false ;; esac
}

@test "successful phase stops background timeout work before admitting later phases" {
  for mode in suite-background suite-raw-background; do
    started=$(date +%s)
    rc=0; output=$(FIXTURE_SLEEP=18 RUNNER_HEADROOM=340 bash hack/testdata/worker-upgrade/runner-order.sh "$mode" 2>&1) || rc=$?
    elapsed=$(( $(date +%s) - started ))
    printf '%s exit=%s elapsed=%s output=%s\n' "$mode" "$rc" "$elapsed" "$output"
    [ "$elapsed" -lt 12 ]
    [ "$rc" -eq 0 ]
    case "$output" in *nested-complete*) false ;; esac
    [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
  done
}

@test "nested phase work within budget still admits later suites" {
  for mode in suite-nested suite-cozy-nested openapi-nested; do
    rc=0; output=$(RUNNER_HEADROOM=340 bash hack/testdata/worker-upgrade/runner-order.sh "$mode" 2>&1) || rc=$?
    [ "$rc" -eq 0 ] || { printf '%s: %s\n' "$mode" "$output"; false; }
    case "$output" in *nested-complete*) ;; *) false ;; esac
    case "$output" in *"kubernetes-latest"*"openapi"*"postgres"*"bucket"*) ;; *) false ;; esac
  done
}

@test "candidate OpenAPI checks that outlast the job deadline end as a failure, not a cancelled job" {
  started=$(date +%s)
  rc=0; output=$(RUNNER_HEADROOM=305 bash hack/testdata/worker-upgrade/runner-order.sh openapi-hang 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$(( $(date +%s) - started ))" -lt 40 ]
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\nsynthetic: required upgrade job budget ran out during the candidate OpenAPI checks\nsynthetic: suite not run: required upgrade job budget ran out during the candidate OpenAPI checks\nsynthetic: suite not run: required upgrade job budget ran out during the candidate OpenAPI checks')" ]
}

@test "candidate OpenAPI checks that ignore the deadline signal are killed and reported as out of budget" {
  rc=0; output=$(RUNNER_HEADROOM=303 bash hack/testdata/worker-upgrade/runner-order.sh openapi-stubborn 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\nsynthetic: required upgrade job budget ran out during the candidate OpenAPI checks\nsynthetic: suite not run: required upgrade job budget ran out during the candidate OpenAPI checks\nsynthetic: suite not run: required upgrade job budget ran out during the candidate OpenAPI checks')" ]
}

@test "a passing upgrade suite that recorded no platform roots fails as a platform baseline" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh pass-noroots 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nsynthetic: the upgrade did not record its platform roots\nsynthetic: suite not run: the required worker upgrade failed\nsynthetic: suite not run: the required worker upgrade failed')" ]
}

# Once the pinned baseline already runs the worker controllers, the upgrade
# creates neither, and an empty list of new roots is a valid record.
@test "a passing upgrade suite whose baseline already ran the controllers records valid empty roots" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh pass-emptyroots 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
}

@test "upgrade platform roots do not require controllers the baseline already ran" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-roots.sh already-installed 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "new-root" ]
}

@test "upgrade root validation fails closed without the snapshot taken before the upgrade" {
  rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_roots_valid /nonexistent/before.json <<< "[]"' 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
}

# Without the roots the leak guard cannot tell the upgrade's own workloads from
# leaks; it is not run, and the suite is marked unchecked, which fails the run
# just as a leak would.
@test "a failed upgrade suite without roots is marked unchecked instead of leak-checked" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh fail-noroots 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nsynthetic: suite not run: the required worker upgrade failed\nsynthetic: suite not run: the required worker upgrade failed\nunchecked: the required upgrade failed before it recorded its platform roots, so the leak guard cannot tell its workloads from leaks')" ]
}

# A suite that failed before the snapshot the upgrade takes first created no
# platform workloads, so it is leak-checked like any other suite.
@test "a suite that fails before the upgrade starts is leak-checked, not marked unchecked" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh fail-nobefore 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nsynthetic: suite not run: the required worker upgrade failed\nsynthetic: suite not run: the required worker upgrade failed\nleak guard ran on kubernetes-latest')" ]
}

# The suites a failed upgrade keeps from running carry that reason, not the
# merge's "no report", which would say chainsaw ran them and wrote nothing.
@test "suites a failed upgrade stops are reported as not run, with the reason" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh fail-notrun 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\npostgres: suite not run: the required worker upgrade failed\nbucket: suite not run: the required worker upgrade failed\nno report: kubernetes-latest')" ]
}

@test "a failed upgrade suite prevents candidate checks on the baseline" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh fail 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = kubernetes-latest ]
}

@test "required reserves sum the required operations, the teardown, the cleanup and every other Test of the file" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  printf '%s\n' 'apiVersion: chainsaw.kyverno.io/v1alpha1' 'kind: Test' 'spec:' '  steps:' '  - try:' \
    '    - script: {timeout: 10m, content: "cozy_worker_upgrade_preflight"}' \
    '    - script: {timeout: 20m, content: "apply"}' \
    '    - script: {timeout: 5m, content: "cozy_worker_upgrade_default_test x"}' \
    '    finally:' '    - script: {timeout: 3m, content: "cozy_cleanup x"}' \
    '---' 'apiVersion: chainsaw.kyverno.io/v1alpha1' 'kind: Test' 'spec:' '  steps:' '  - try:' \
    '    - script: {timeout: 99m, content: "other"}' > "$tmp/suite.yaml"
  printf '%s\n' 'apiVersion: chainsaw.kyverno.io/v1alpha2' 'kind: Configuration' 'spec:' '  timeouts:' '    cleanup: 2m' > "$tmp/config.yaml"
  rc=0; output=$(COZY_WORKER_UPGRADE_SUITE="$tmp/suite.yaml" COZY_CHAINSAW_CONFIG="$tmp/config.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_default_test' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf '8460\n6660')" ]
  rc=0; output=$(COZY_WORKER_UPGRADE_SUITE="$tmp/suite.yaml" COZY_CHAINSAW_CONFIG="$tmp/config.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_missing' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  sed 's/{timeout: 99m, content: "other"}/{content: "other"}/' "$tmp/suite.yaml" > "$tmp/untimed.yaml"
  rc=0; output=$(COZY_WORKER_UPGRADE_SUITE="$tmp/untimed.yaml" COZY_CHAINSAW_CONFIG="$tmp/config.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  sed 's/timeout: 20m/timeout: 1h20m/' "$tmp/suite.yaml" > "$tmp/odd.yaml"
  rc=0; output=$(COZY_WORKER_UPGRADE_SUITE="$tmp/odd.yaml" COZY_CHAINSAW_CONFIG="$tmp/config.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  rm -rf "$tmp"
}

@test "native inner timeout flags retain individual child group termination" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  for mode in term kill; do
    option=--signal=TERM
    child='sleep 6; echo inner-complete'
    if [ "$mode" = kill ]; then option=--kill-after=1s; child='trap "" TERM; sleep 6; echo inner-complete'; fi
    started=$(date +%s)
    rc=0; output=$(bash -c '. "$1"; shift; cozy_worker_upgrade_timeout 5s "$@"' _ "$lib" timeout "$option" 1s sh -c "$child" 2>&1) || rc=$?
    elapsed=$(( $(date +%s) - started ))
    printf '%s exit=%s elapsed=%s output=%s\n' "$mode" "$rc" "$elapsed" "$output"
    [ "$elapsed" -lt 4 ]
    # The inner timeout fired before the bound: a failure, not the budget.
    # When it had to kill, its 137 is kept.
    want=1
    [ "$mode" = term ] || want=137
    [ "$rc" -eq "$want" ]
    case "$output" in *inner-complete*) false ;; esac
  done
}

# A child killed before the bound, by the OOM killer for one, is a failure of
# its own; reporting it as the bound running out would blame the budget.
@test "a child killed before its bound keeps its own status" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  rc=0; output=$(bash -c '. "$1"; cozy_worker_upgrade_timeout 5s sh -c "kill -KILL \$\$"' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 137 ]
  rc=0; output=$(bash -c '. "$1"; mkdir --parents _out/cozyreport/snapshots/worker-upgrade; cozy_worker_upgrade_run_bounded 5 sh -c "kill -KILL \$\$"' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 137 ]
  case "$output" in *"ran out"*) false ;; esac
  rc=0; output=$(bash -c '. "$1"; cozy_worker_upgrade_timeout 1s sleep 5' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 124 ]
  # A command's own timeout before the bound is not the budget either.
  rc=0; output=$(bash -c '. "$1"; cozy_worker_upgrade_timeout 30s bash -c "timeout 1 sleep 5"' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 1 ]
  case "$output" in *"timed out on its own"*) ;; *) false ;; esac
}

@test "phase bounds refuse zero negative and malformed durations without starting work" {
  for duration in 0s -1s invalid; do
    rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_timeout "$1" bash -c "echo payload-started"' _ "$duration" 2>&1) || rc=$?
    [ "$rc" -eq 2 ]
    case "$output" in *payload-started*) false ;; esac
  done
}

@test "a stopped inherited phase scope refuses payload admission" {
  tmp=$(mktemp --directory)
  mkdir --parents "$tmp/groups" "$tmp/bin"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$tmp/bin/timeout"
  chmod +x "$tmp/bin/timeout"
  printf '%s\n' stopped > "$tmp/state"
  rc=0; output=$(_COZY_TIMEOUT_BIN="$(command -v timeout)" _COZY_TIMEOUT_SCOPE="$tmp" bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_timeout 1s bash -c "echo payload-started"' 2>&1) || rc=$?
  [ "$rc" -eq 125 ]
  [ -f "$tmp/state" ]
  case "$output" in *payload-started*) false ;; esac
  rm --recursive --force "$tmp"
}

@test "an inherited phase scope refuses missing or recursive native timeout bindings" {
  tmp=$(mktemp --directory)
  mkdir --parents "$tmp/groups" "$tmp/bin"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$tmp/bin/timeout"
  chmod +x "$tmp/bin/timeout"
  printf '%s\n' running > "$tmp/state"
  for native in '' "$tmp/bin/timeout"; do
    rc=0; output=$(_COZY_TIMEOUT_BIN="$native" _COZY_TIMEOUT_SCOPE="$tmp" bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_timeout 1s bash -c "echo payload-started"' 2>&1) || rc=$?
    [ "$rc" -eq 125 ]
    case "$output" in *payload-started*) false ;; esac
  done
  rm --recursive --force "$tmp"
}

@test "phase helper preserves piped stdin and explicit EOF" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  expected=$(printf 'first payload line\nsecond payload line')
  rc=0; output=$(printf '%s\n' "$expected" | bash -c '. "$1"; cozy_worker_upgrade_timeout 5s cat' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$expected" ] || { printf 'received: %s\n' "$output"; false; }
  rc=0; output=$(bash -c '. "$1"; cozy_worker_upgrade_timeout 5s cat' _ "$lib" </dev/null 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ -z "$output" ]
}

@test "native PATH timeout executes the default-class heredoc payload" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  script=$(cat <<'SCRIPT'
timeout --kill-after=1s 2s bash <<'PAYLOAD'
printf '%s\n' heredoc-payload-executed
PAYLOAD
SCRIPT
)
  rc=0; output=$(bash -c '. "$1"; cozy_worker_upgrade_timeout 5s sh -c "$2"' _ "$lib" "$script" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = heredoc-payload-executed ] || { printf 'received: %s\n' "$output"; false; }
}

@test "operation bounds preserve ordinary exit codes and leave the caller timeout unchanged" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  rc=0; output=$(bash -c '
    . "$1"
    before=$(command -V timeout)
    for code in 0 7; do
      actual=0
      cozy_worker_upgrade_run_bounded 5 bash -c "exit $code" || actual=$?
      [ "$actual" -eq "$code" ] || exit 1
    done
    [ "$(command -V timeout)" = "$before" ]
  ' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ -z "$output" ]
}

@test "the upgrade bound closes stdout held by a nested timeout and a TERM-ignoring child" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  started=$(date +%s)
  rc=0; output=$(bash -c '
    . "$1"
    cozy_worker_upgrade_run_bounded 1 bash -c '\''timeout 18 bash -c "$1"'\'' _ '\''trap "" TERM; echo ready; sleep 18; echo escaped'\''
  ' _ "$lib" 2>&1) || rc=$?
  elapsed=$(( $(date +%s) - started ))
  printf 'exit=%s elapsed=%ss output=%s\n' "$rc" "$elapsed" "$output"
  case "$output" in *ready*) ;; *) false ;; esac
  [ "$elapsed" -lt 12 ]
  case "$output" in *escaped*) false ;; esac
  [ "$rc" -eq 124 ]
}

# In required mode the runner's own bound encloses the suite, so the
# operation's bound is nested and must still stop what started inside it.
@test "a nested bound closes stdout held by a timeout started inside it" {
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  tmp=$(mktemp --directory)
  cat > "$tmp/step.sh" <<'STEP'
. "$1"
s=$SECONDS
# A Chainsaw step: it waits on its stdout pipe.
{ cozy_worker_upgrade_run_bounded 1 bash -c 'timeout 12 bash -c "trap \"\" TERM; echo ready; sleep 12; echo escaped"'; } 2>/dev/null | cat
echo "pipe closed after $((SECONDS - s))s"
STEP
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_timeout 60s bash "$2" "$1"' _ "$lib" "$tmp/step.sh" 2>&1) || rc=$?
  printf 'exit=%s output=%s\n' "$rc" "$output"
  rm -rf "$tmp"
  case "$output" in *ready*) ;; *) false ;; esac
  case "$output" in *escaped*) false ;; esac
  case "$output" in *"pipe closed after "[0-5]"s"*) ;; *) false ;; esac
}

@test "every Chainsaw operation that sources the bash-only upgrade library runs under bash" {
  bad=$(for f in hack/e2e-chainsaw/*/chainsaw-test.yaml; do
    yq --output-format=json '.. | select(type == "!!map" and has("script")) | .script' "$f" |
      jq --raw-output --arg f "$f" 'select((.content // "") | test("(^|\n)[[:space:]]*\\. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade\\.sh"))
        | select(.shell != "bash" and ((.content | split("\n") | map(select(test("[^[:space:]]"))) | .[0]) | test("bash <<") | not))
        | "\($f): \(.timeout // "no timeout")"'
  done)
  [ -z "$bad" ] || { printf 'operation sourcing run-kubernetes-upgrade.sh without bash: %s\n' "$bad" >&2; false; }
}

@test "a required upgrade declines the passing-path console capture that would crowd out its own work in the operation" {
  rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes.sh; . hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; _COZY_RUN_STARTED_AT=$(date +%s); cozy_green_capture_has_room before || exit 9; cozy_worker_upgrade_decline_green_capture; cozy_green_capture_has_room after' 2>&1) || rc=$?
  [ "$rc" -eq 1 ]
  case "$output" in *"after: not collected"*) ;; *) false ;; esac
  [ "$(yq 'select(document_index == 0) | .spec.steps[0].try[0].script.content' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml | grep -c cozy_worker_upgrade_decline_green_capture)" -eq 1 ]
}

@test "a bounded upgrade operation that runs out of time names the stage it was in" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_run_bounded 2 bash -c ". \"$1\"; cozy_worker_upgrade_stage \"candidate sources\"; sleep 30"' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 124 ]
  case "$output" in *"::error title=worker-upgrade::"*"candidate sources"*) ;; *) false ;; esac
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_run_bounded 5 bash -c "exit 7"' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 7 ]
  case "$output" in *"::error"*) false ;; esac
  rm -rf "$tmp"
}

# The operation's bound is the sum of the stage ceilings, and the Chainsaw
# step around it has to outlast that sum, so a stage that grows without the
# step growing fails here instead of at the step timeout.
@test "the upgrade step outlasts the sum of the stage ceilings" {
  bound=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_apply_bound')
  [ "$bound" -gt 0 ]
  step=$(yq 'select(document_index == 0) | .spec.steps[0].try[1].script.timeout' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml)
  case "$step" in *m) step=$(( ${step%m} * 60 )) ;; *) false ;; esac
  [ "$step" -ge $(( bound + 60 )) ] || { echo "step ${step}s does not outlast the ${bound}s stage sum" >&2; false; }
  [ "$(yq 'select(document_index == 0) | .spec.steps[0].try[1].script.content' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml | grep -c 'cozy_worker_upgrade_run_bounded "$(cozy_worker_upgrade_apply_bound)"')" -eq 1 ]
}

# The sum only bounds the stages if they wait no longer than their ceilings:
# every ceiling is in the sum, and no stage sets a deadline or a timeout of
# its own.
@test "the upgrade stages wait only on the ceilings the bound sums" {
  lib=hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  body() { awk -v f="$1() {" '$0 == f { on = 1 } on { print } on && $0 == "}" { exit }' "$lib"; }
  bound=$(body cozy_worker_upgrade_apply_bound)
  for name in $(grep -oE '^_cozy_worker_upgrade_[a-z_]+_secs=' "$lib" | tr -d =); do
    case "$bound" in *"$name"*) ;; *) echo "$name is not in the bound" >&2; false ;; esac
  done
  for fn in cozy_worker_upgrade_apply cozy_worker_upgrade_candidate_ready cozy_worker_upgrade_platform_converged cozy_worker_upgrade_controllers_ready cozy_worker_upgrade_releases_ready cozy_worker_upgrade_migrated cozy_worker_upgrade_md0_settled; do
    text=$(body "$fn")
    [ -n "$text" ] || { echo "no body for $fn" >&2; false; }
    if printf '%s\n' "$text" | grep -nE -- '--timeout[= ]"?[0-9]|date \+%s\) \+ [0-9]|sleep [0-9]{2,}'; then
      echo "$fn waits on a literal instead of a stage ceiling" >&2
      false
    fi
  done
}

# Both snapshots after the candidate is applied run inside the operation, so
# each one's ceiling is in the bound.
@test "the bound counts the snapshot ceiling once per snapshot" {
  lib=hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  one=$(bash -c '. "$1"; cozy_worker_upgrade_apply_bound' _ "$lib")
  two=$(bash -c '. "$1"; _cozy_worker_upgrade_snapshot_secs=$(( _cozy_worker_upgrade_snapshot_secs + 1 )); cozy_worker_upgrade_apply_bound' _ "$lib")
  snapshots=$(awk '$0 == "cozy_worker_upgrade_apply() {" { on = 1 } on { print } on && $0 == "}" { exit }' "$lib" | grep -c 'cozy_worker_upgrade_snapshot "')
  [ "$snapshots" -ge 1 ]
  [ $(( two - one )) -eq "$snapshots" ]
}

# A snapshot never reads past its own ceiling: each read gets what is left,
# at most 20s, and none starts once the ceiling has passed.
@test "a snapshot read waits only for what is left of the snapshot ceiling" {
  tmp=$(mktemp --directory)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"
    echo 1000 > clock
    date() { local now; now=$(( $(cat clock) + 50 )); echo "$now" > clock; echo "$now"; }
    kubectl() { printf "%s\n" "$*" >> reads; printf "%s\n" "{\"items\":[{\"metadata\":{\"name\":\"kubernetes-p-md0\"},\"status\":{\"v1beta2\":{\"readyReplicas\":1}}},{\"metadata\":{\"name\":\"kubernetes-p-custom\"},\"status\":{\"v1beta2\":{\"readyReplicas\":1}}}]}"; }
    _cozy_worker_upgrade_snapshot_secs=60
    COZY_UPGRADE_CONTEXT=ctx cozy_worker_upgrade_snapshot p out' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$(wc -l < "$tmp/reads")" -eq 1 ]
  grep -qF -- '--request-timeout=10s' "$tmp/reads"
  case "$output" in *"ran out of its 60s ceiling"*) ;; *) echo "$output" >&2; false ;; esac
  rm -rf "$tmp"
}

# The custom pool may still be converging when the workloads start, so its
# Machine is read only after both pools report ready.
@test "the upgrade workloads read the Machines after the pools are ready" {
  tmp=$(mktemp --directory)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"
    kubectl() {
      case "$*" in
        *" wait machinedeployments"*) echo "$*" >> waited ;;
        *" get machines"*)
          if [ "$(wc -l < waited 2>/dev/null || echo 0)" -ge 2 ]; then
            printf "%s\n" "{\"items\":[{\"metadata\":{\"labels\":{\"cluster.x-k8s.io/deployment-name\":\"kubernetes-p-md0\"}},\"status\":{\"nodeRef\":{\"name\":\"n0\"}}},{\"metadata\":{\"labels\":{\"cluster.x-k8s.io/deployment-name\":\"kubernetes-p-custom\"}},\"status\":{\"nodeRef\":{\"name\":\"n1\"}}}]}"
          else
            printf "%s\n" "{\"items\":[{\"metadata\":{\"labels\":{\"cluster.x-k8s.io/deployment-name\":\"kubernetes-p-md0\"}},\"status\":{\"nodeRef\":{\"name\":\"n0\"}}}]}"
          fi ;;
        *" apply "*) cat > /dev/null; echo "$*" >> applied ;;
        *"get pod worker-upgrade-md0"*) echo n0 ;;
        *"get pod worker-upgrade-custom"*) echo n1 ;;
      esac
    }
    COZY_UPGRADE_CONTEXT=ctx COZY_UPGRADE_TENANT_CONTEXT=t COZY_UPGRADE_KC=kc cozy_worker_upgrade_workloads p' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { echo "$output" >&2; false; }
  [ "$(wc -l < "$tmp/applied")" -eq 2 ]
  rm -rf "$tmp"
}

# The default-class pool test runs under a literal inner timeout, so a
# ceiling that grows without it would kill a healthy but slow run unnamed.
@test "the default-class pool step outlasts the sum of its ceilings" {
  bound=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes.sh; . hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_default_bound')
  [ "$bound" -gt 0 ]
  op=$(yq 'select(document_index == 0) | .spec.steps[0].try[] | select(.script.content // "" | contains("cozy_worker_upgrade_default_test")) | .script' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml)
  step=$(printf '%s\n' "$op" | yq '.timeout')
  inner=$(printf '%s\n' "$op" | yq '.content' | grep -oE '^timeout --kill-after=[0-9]+s [0-9]+m ' | grep -oE '[0-9]+m $' | tr -d 'm ')
  case "$step" in *m) step=$(( ${step%m} * 60 )) ;; *) false ;; esac
  [ -n "$inner" ]
  inner=$(( inner * 60 ))
  [ "$inner" -ge $(( bound + 60 )) ] || { echo "inner ${inner}s does not outlast the ${bound}s ceiling sum" >&2; false; }
  [ "$step" -ge $(( inner + 60 )) ] || { echo "step ${step}s does not outlast the ${inner}s inner timeout" >&2; false; }
}

# The default-class pool test waits only on the ceilings that bound sums.
@test "the default-class pool stages wait only on the ceilings its bound sums" {
  lib=hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  body() { awk -v f="$1() {" '$0 == f { on = 1 } on { print } on && $0 == "}" { exit }' "$lib"; }
  bound=$(body cozy_worker_upgrade_default_bound)
  for name in $(grep -oE '^_cozy_default_pool_[a-z_]+_secs=' "$lib" | tr -d =); do
    case "$bound" in *"$name"*) ;; *) echo "$name is not in the bound" >&2; false ;; esac
  done
  for fn in cozy_worker_upgrade_default_test cozy_worker_upgrade_default_create cozy_worker_upgrade_pool_release cozy_worker_upgrade_default_node cozy_worker_upgrade_default_probe cozy_worker_upgrade_default_drain; do
    text=$(body "$fn")
    [ -n "$text" ] || { echo "no body for $fn" >&2; false; }
    if printf '%s\n' "$text" | grep -nE -- '--timeout[= ]"?[0-9]|date \+%s\) \+ [0-9]|sleep [0-9]{2,}| [0-9]{2,} \|\|'; then
      echo "$fn waits on a literal instead of a ceiling" >&2
      false
    fi
  done
}

# The tenant connection's ceiling is priced by hand from these waits.
@test "the tenant connection waits the bound prices" {
  text=$(awk '$0 == "cozy_worker_upgrade_tenant() {" { on = 1 } on { print } on && $0 == "}" { exit }' hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh)
  [ "$(printf '%s\n' "$text" | grep -oE -- '--timeout=[0-9]+s|timeout [0-9]+' | paste -s -d '|' -)" = "--timeout=60s|timeout 90|timeout 60" ]
}

@test "the upgrade apply records each stage before it starts" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/upgrade-order.sh stages 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$(printf '%s\n' "$output" | tail -n 1)" = "stable snapshot" ]
  [ "$(yq 'select(document_index == 0) | .spec.steps[0].try[1].script.content' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml | grep -c 'cozy_worker_upgrade_run_bounded')" -eq 1 ]
}
