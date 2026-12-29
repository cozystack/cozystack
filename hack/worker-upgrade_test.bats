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
  printf '%s\n' packages/apps/kubernetes-nodes/files/workerclass-migrate.sh > "$tmp/paths"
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
  for path in hack/e2e-chainsaw/_lib/leak-guard.sh hack/e2e-chainsaw/_lib/leak-allowlist.txt hack/e2e-chainsaw/_lib/remediation-guard.sh hack/cozytest.sh hack/e2e-test-openapi.bats hack/e2e-install-cozystack.bats hack/e2e-chainsaw/kubernetes-previous/chainsaw-test.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ]
  done
  rm -rf "$tmp"
}

# The in-tree job's fresh install exercises the installer and the Go module,
# and the pools here boot from no catalog image.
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

# The providers that create and replace workers, and KubeVirt, whose upgrade
# evicts them, can each change what the preserved workers run.
@test "the worker VM providers, KubeVirt and the Cluster API core provider select the upgrade" {
  tmp=$(mktemp -d)
  for path in packages/system/capi-providers-infraprovider/Chart.yaml packages/system/capi-providers-infraprovider/templates/providers.yaml packages/core/platform/sources/capi-provider-infra-kubevirt.yaml packages/system/capi-providers-core/Chart.yaml packages/core/platform/sources/capi-provider-core.yaml packages/system/kubevirt/templates/kubevirt-cr.yaml packages/system/kubevirt-operator/values.yaml packages/core/platform/sources/kubevirt.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  for path in api/apps/v1alpha1/go.mod packages/core/platform/sources/capi-provider-cp-kamaji.yaml packages/system/kubevirt-cdi/values.yaml packages/core/platform/sources/kubevirt-cdi.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ] || { echo "$path selects the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

# Only a pool on a Kairos class boots these disks, and the lane's pools stay on
# Talos before and after the migration.
@test "the Kairos worker images alone do not select the upgrade" {
  tmp=$(mktemp -d)
  images=packages/apps/kubernetes-nodes/images
  for path in $images/kairos-worker/Dockerfile $images/kairos-worker-disk/Dockerfile $images/kairos-worker-nvidia/Containerfile $images/kairos-worker-v1.35.tag $images/kairos-worker-base-v1.35.tag; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ] || { echo "$path selects the upgrade" >&2; false; }
  done
  printf '%s\n' $images/kairos-worker/Dockerfile packages/apps/kubernetes-nodes/values.yaml > "$tmp/paths"
  [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ]
  for path in $images/kubectl.tag packages/apps/kubernetes-nodes/files/kairos-defaults.json packages/apps/kubernetes-nodes/templates/_kairosconfigtemplate.tpl; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

# A promotion installs the release candidate it stamps, and its tag rewrites
# touch the worker paths.
@test "a release promotion does not run the worker upgrade job" {
  condition=$(yq '.jobs["e2e-worker-upgrade"].if' .github/workflows/pull-requests.yaml)
  printf '%s\n' "$condition" | grep --quiet --fixed-strings "!contains(github.event.pull_request.labels.*.name, 'release')"
  printf '%s\n' "$condition" | grep --quiet --fixed-strings '!github.event.pull_request.head.repo.fork'
}

@test "the in-tree E2E job never selects the worker upgrade" {
  job=$(yq '.jobs.e2e' .github/workflows/pull-requests.yaml)
  case "$job" in *COZY_WORKER_UPGRADE*|*worker-upgrade*) echo "the in-tree job refers to the worker upgrade" >&2; false ;; esac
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
    packages/apps/kubernetes-nodes/templates/workerclass-migration.yaml \
    packages/apps/kubernetes-nodes/files/workerclass-migrate.sh \
    packages/library/cozy-lib/templates/_resources.tpl \
    pkg/registry/apps/application/rest.go \
    pkg/apis/apps/v1alpha1/types.go \
    packages/system/kubernetes-worker-classes/templates/talos-class.yaml \
    packages/system/kubernetes-worker-classes/templates/pool-policy.yaml \
    packages/system/kubernetes-worker-classes-crds/templates/crds.yaml \
    packages/system/kubernetes-worker-classes-crds/templates/migration-clusterrole.yaml; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

# The rollback runs the restore tool. The lane runs none of the class tests,
# and the CRD it installs comes from the worker classes package, which selects
# it.
@test "the restore tool selects the upgrade, the class tests and the WorkerClass Go type do not" {
  tmp=$(mktemp -d)
  for path in cmd/workerclass-restore/main.go internal/workerclass/restore/restore.go; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = required ] || { echo "$path does not select the upgrade" >&2; false; }
  done
  for path in internal/workerclass/migration_envtest_test.go api/v1alpha1/workerclass_types.go; do
    printf '%s\n' "$path" > "$tmp/paths"
    [ "$(bash hack/worker-upgrade-needed.sh "$tmp/paths")" = off ] || { echo "$path selects the upgrade" >&2; false; }
  done
  rm -rf "$tmp"
}

# replay_plan RENAMED NORENAMES runs plan's step "p" in a sandbox whose
# hack/pr-changed-paths.sh lists RENAMED with renames detected and NORENAMES
# without, or fails when RENAMED is "fail", and prints the step's outputs.
replay_plan() {
  local sandbox f rc=0
  sandbox=$(mktemp -d)
  mkdir "$sandbox/hack"
  for f in "$PWD"/hack/*; do ln -s "$f" "$sandbox/hack/"; done
  rm "${sandbox:?}/hack/pr-changed-paths.sh"
  printf '%s\n' '#!/bin/sh' '[ "$RENAMED" != fail ] || exit 1' 'if [ "$1" = --renames ]; then printf "%s\n" "$RENAMED" > "$3"; else printf "%s\n" "$NORENAMES" > "$2"; fi' > "$sandbox/hack/pr-changed-paths.sh"
  chmod +x "$sandbox/hack/pr-changed-paths.sh"
  ln -s "$PWD/Makefile" "$sandbox/Makefile"
  find packages -mindepth 1 -maxdepth 2 -type d | (cd "$sandbox" && xargs mkdir -p)
  yq '.jobs.plan.steps[] | select(.id == "p") | .run' .github/workflows/pull-requests.yaml | sed "s#/tmp/#$sandbox/#g" > "$sandbox/step.sh"
  (cd "$sandbox" && RENAMED=$1 NORENAMES=$2 GITHUB_OUTPUT="$sandbox/out" BASE_REF=parent bash -eo pipefail step.sh > "$sandbox/log" 2>&1) || rc=$?
  if [ "$rc" -eq 0 ]; then cat "$sandbox/out"; else cat "$sandbox/log" >&2; fi
  rm -rf "$sandbox"
  return "$rc"
}

# plan decides, so a PR the lane does not select takes no runner.
@test "plan selects the job from the changed paths, a moved file under both names" {
  out=$(replay_plan docs/moved.md "$(printf '%s\n' packages/apps/kubernetes-nodes/templates/moved.yaml docs/moved.md)")
  printf '%s\n' "$out" | grep --quiet --line-regexp worker_upgrade=required || { printf '%s\n' "$out"; false; }
  out=$(replay_plan docs/other.md docs/other.md)
  printf '%s\n' "$out" | grep --quiet --line-regexp worker_upgrade=off || { printf '%s\n' "$out"; false; }
  out=$(replay_plan fail '')
  printf '%s\n' "$out" | grep --quiet --line-regexp worker_upgrade=required || { printf '%s\n' "$out"; false; }
  [ "$(yq '.jobs.plan.outputs.worker_upgrade' .github/workflows/pull-requests.yaml)" = '${{ steps.p.outputs.worker_upgrade }}' ]
  yq '.jobs["e2e-worker-upgrade"].if' .github/workflows/pull-requests.yaml | grep --quiet --fixed-strings "needs.plan.outputs.worker_upgrade == 'required'"
}

@test "the job fails when the suite passes without the upgrade's verification" {
  step=$(yq '.jobs["e2e-worker-upgrade"].steps[] | select(.name == "Run the worker upgrade") | .run' .github/workflows/pull-requests.yaml)
  [ -n "$step" ]
  run_step() { VERIFIED=$1 bash -c 'make() { return 0; }; docker() { case "$*" in *worker-upgrade/verified) [ "$VERIFIED" = yes ] ;; esac; }; SANDBOX_NAME=sandbox; '"$step" 2>&1; }
  rc=0; output=$(run_step yes) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  rc=0; output=$(run_step no) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the run recorded no verification"*) ;; *) printf '%s\n' "$output"; false ;; esac
  grep --quiet --fixed-strings "> _out/cozyreport/snapshots/worker-upgrade/verified" hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
}

@test "the upgrade library addresses pools by the resource the API serves" {
  resource=$(yq --unwrapScalar '.spec.application.plural + ".apps.cozystack.io"' packages/system/kubernetes-nodes-rd/cozyrds/kubernetes-nodes.yaml)
  uses=$(grep --only-matching --extended-regexp 'kubernetesnodes[a-z]*\.apps\.cozystack\.io' hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh | sort -u)
  [ -n "$uses" ]
  [ "$uses" = "$resource" ]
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

@test "lifecycle suite precedes candidate OpenAPI and every remaining selected suite" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
}

# Without room for the suite at its ceilings, the preflight refuses the run.
@test "the worker upgrade job's cap holds the lane suite it runs" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  bash -c '. "$1"; cozy_worker_upgrade_lane_suite hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml "$2"' _ "$lib" "$tmp/lane.yaml"
  [ "$(yq 'select(.kind == "Test") | .metadata.name' "$tmp/lane.yaml")" = kubernetes-latest ]
  reserve=$(COZY_WORKER_UPGRADE_SUITE="$tmp/lane.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight' _ "$lib")
  rm -rf "$tmp"
  cap=$(yq '.jobs["e2e-worker-upgrade"]["timeout-minutes"]' .github/workflows/pull-requests.yaml)
  comment=$(awk '/^  e2e-worker-upgrade:$/ { on = 1 } on && /^    timeout-minutes:/ { exit } on && /^    #/' .github/workflows/pull-requests.yaml | sed 's/^ *# *//' | tr '\n' ' ')
  prep=$(printf '%s\n' "$comment" | grep -oE 'preparation [0-9]+' | grep -oE '[0-9]+')
  install=$(printf '%s\n' "$comment" | grep -oE 'the install [0-9]+' | grep -oE '[0-9]+')
  openapi=$(printf '%s\n' "$comment" | grep -oE 'OpenAPI checks [0-9]+' | grep -oE '[0-9]+')
  build=$(printf '%s\n' "$comment" | grep -oE "tool's build [0-9]+" | grep -oE '[0-9]+')
  suite=$(printf '%s\n' "$comment" | grep -oE '[0-9]+ in all' | grep -oE '[0-9]+')
  leak=$(printf '%s\n' "$comment" | grep -oE 'leak check after it [0-9]+' | grep -oE '[0-9]+')
  budget=$(sed -n 's/^LG_BUDGET=\${COZY_LEAK_BUDGET:-\([0-9]*\)}$/\1/p' hack/e2e-chainsaw/_lib/leak-guard.sh)
  [ -n "$prep" ] && [ -n "$install" ] && [ -n "$openapi" ] && [ -n "$build" ] && [ -n "$suite" ] && [ -n "$leak" ] && [ -n "$budget" ] || { echo "the cap comment no longer names its parts: $comment" >&2; false; }
  [ "$suite" = "$reserve" ] || { echo "the cap comment counts the suite as ${suite}s, the preflight as ${reserve}s" >&2; false; }
  [ "$leak" = "$budget" ] || { echo "the cap comment counts the leak check as ${leak}s, the leak guard as ${budget}s" >&2; false; }
  left=$(( (cap - 35) * 60 - budget - prep - install - openapi - build ))
  [ "$left" -ge "$reserve" ] || { echo "cap ${cap}m leaves ${left}s for a ${reserve}s suite" >&2; false; }
}

@test "only the worker upgrade mode switches the runner to the lane's copy of the suite" {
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

@test "the lane's baseline md0 names no class, which every other run names" {
  block=$(sed -n '/^  local worker_class=""$/,/^  fi$/p' hack/e2e-chainsaw/_lib/run-kubernetes.sh)
  [ -n "$block" ] || { echo "run_kubernetes_test no longer chooses the pool's class line" >&2; false; }
  line() { COZY_WORKER_UPGRADE_MODE=$1 bash -c 'worker_class_block() { printf "  workerClassName: talos"; }; f() { local test_name=$1; '"$block"'; printf "[%s]\n" "$worker_class"; }; f "$0"' "$2"; }
  [ "$(line required test-latest-version)" = "[]" ]
  [ "$(line off test-latest-version)" = "[  workerClassName: talos]" ]
  [ "$(line required test-previous-version)" = "[  workerClassName: talos]" ]
}

@test "upgrade deadline starts at the actual UTC job start and reserves report time" {
  rc=0; output=$(bash hack/worker-upgrade-inputs.sh deadline 1970-01-01T00:00:00Z 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = 15000 ]
  cap=$(yq '.jobs["e2e-worker-upgrade"]["timeout-minutes"]' .github/workflows/pull-requests.yaml)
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
  [ "$(printf '%s\n' "$actual" | jq '.spec.roles // [] | length')" -eq 0 ]
  rc=0; output=$(create https://mirror.example.com) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 0 ]
  actual=$(printf '%s' "$output" | yq --output-format=json)
  [ "$(printf '%s\n' "$actual" | jq --compact-output --sort-keys '.spec.talos')" = "$(printf '%s\n' "$baseline" | jq --compact-output --sort-keys '.imageFactoryURL = "https://mirror.example.com"')" ]
}

# The tenant's other Pods request 630m on the worker that is Ready first, and
# the ingress-nginx Pod 200m.
@test "the custom pool's reservations leave room for ingress-nginx and differ from the chart's defaults" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  mkdir -p "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes"
  printf 'talos: {version: v1.13.6, schematicID: abc123}\n' > "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
  rc=0; output=$(cd "$tmp" && bash -c '
    . "$1"
    COZY_UPGRADE_CONTEXT=synthetic
    cozy_e2e_storage_class() { echo local; }
    cozy_worker_upgrade_minor() { echo v1.34; }
    resolve_talos_image_factory_url() { :; }
    kubectl() { cat; }
    cozy_worker_upgrade_create_custom example
  ' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  spec=$(printf '%s' "$output" | yq --output-format=json | jq '.spec | {cluster, resources, kubelet}')
  offered=$(printf '%s' "$spec" | jq '.resources.cpu * 1000 - ([.kubelet.systemReservedCpu, .kubelet.kubeReservedCpu] | map(rtrimstr("m") | tonumber) | add)')
  [ "$offered" -ge 830 ] || { echo "the custom pool offers ${offered}m"; false; }
  bootstrap() { printf '%s' "$spec" | jq "$1" > "$tmp/values.json" && helm template kubernetes-nodes-example-custom packages/apps/kubernetes-nodes --namespace tenant-test --values "$tmp/values.json" --set _cluster.cluster-domain=cozy.local | yq --unwrapScalar 'select(.kind == "MachineDeployment") | .spec.template.spec.bootstrap.configRef.name'; }
  whole=$(bootstrap .)
  case "$whole" in kubernetes-*) ;; *) false ;; esac
  for key in systemReservedCpu kubeReservedCpu; do
    without=$(bootstrap "del(.kubelet.$key)")
    case "$without" in kubernetes-*) ;; *) false ;; esac
    [ "$whole" != "$without" ] || { echo "$key equals the chart's default"; false; }
  done
  rm -rf "$tmp"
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

@test "an empty bootstrap hostname the provider conversion adds passes and a set one fails" {
  bash hack/testdata/worker-upgrade/snapshot.sh template-empty-hostname
  snapshot_rejects template-hostname:custom/bootstrap.sha256
}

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

migration_fails() {
  local rc=0 output
  output=$(MODE=$1 bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -ne 0 ] || { printf '%s: migrated\n' "$1"; return 1; }
  case "$output" in *"$2"*) ;; *) printf '%s: %s\n' "$1" "$output"; return 1 ;; esac
}

@test "the hook moves md0 onto talos and the custom pool onto its legacy class, writing nothing else" {
  report=$(mktemp)
  rc=0; output=$(MODE=migrated REPORT="$report" bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = migrated ]
  [ "$(jq --compact-output '[.md0.class, .custom.class]' "$report")" = '["talos","legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"]' ]
  rm -f "$report"
}

@test "a pool the hook left without a class fails with the reason the hook gave" {
  migration_fails skipped 'the custom pool is on no class, not a legacy class; its hook said: pool tenant-test/kubernetes-nodes-example-custom stays without a WorkerClass: its MachineDeployment records no class spec'
}

@test "a migration hook Job that failed fails the migration at once" {
  migration_fails failed 'the migration hook Job kubernetes-nodes-example-md0-workerclass-migration of pool md0 failed: Job was active longer than specified deadline'
  rc=0; output=$(MODE=failed bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  case "$output" in *"within 4s"*) printf '%s\n' "$output"; false ;; esac
}

@test "a hook Job that never completes, or a release that never reconciles what it wrote, fails at the migration ceiling" {
  for mode in unfinished unreconciled; do
    migration_fails "$mode" 'pool md0: its migration hook Job kubernetes-nodes-example-md0-workerclass-migration did not complete, or its release did not reconcile after it, within 4s'
  done
}

@test "a stalled pool release fails the migration at once" {
  migration_fails stalled 'HelmRelease tenant-test/pool stalled while applying generation 2: UpgradeFailed: retries exhausted'
}

@test "pools on swapped classes fail the class check" {
  migration_fails swapped 'md0 is on legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb, not the platform class talos'
  migration_fails swapped 'the custom pool is on talos, not a legacy class'
}

@test "a pool whose MachineDeployment does not record its class, or holds its templates, fails" {
  migration_fails unrecorded 'pool md0 is on talos, its MachineDeployment records none'
  migration_fails held 'pool md0 is on talos with held templates: bootstrap template other than referenced'
}

@test "a hook that changes a pool's values besides its class and OS keys fails" {
  migration_fails rewritten 'pool md0 changed values besides its class and OS keys: version'
}

# md0 would render other templates than it runs.
@test "moved chart defaults leave md0 without a class and with held templates, and nothing else" {
  rc=0; output=$(MODE=moved bash hack/testdata/worker-upgrade/migration.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = migrated ]
  migration_fails moved-unheld 'md0 records no held templates although the chart defaults moved'
  migration_fails moved-classed 'md0 is on talos, want no class while the moved chart defaults hold its templates'
  migration_fails moved-other-reason 'md0 was not left for its held templates; its hook said: pool tenant-test/kubernetes-nodes-example-md0 stays without a WorkerClass: its OS settings changed after the render'
}

@test "the lane names the hook Job as the pool chart renders it" {
  for hr in kubernetes-nodes-test-latest-version-md0 kubernetes-nodes-test-latest-version-custom kubernetes-nodes-test-latest-version-abcdefghijklm; do
    rendered=$(helm template "$hr" packages/apps/kubernetes-nodes --namespace tenant-test --set cluster=test-latest-version --set resources.cpu=1 --set resources.memory=4Gi --set _cluster.cluster-domain=cozy.local --show-only templates/workerclass-migration.yaml 2>/dev/null | yq 'select(.kind == "Job") | .metadata.name')
    [ -n "$rendered" ] || { echo "the pool chart renders no hook Job for $hr" >&2; false; }
    named=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_hook_job "$1"' _ "$hr")
    [ "$named" = "$rendered" ] || { echo "$hr: the lane reads $named, the chart renders $rendered" >&2; false; }
  done
}

# The migration check compares each pool's values with these.
@test "the capture before the upgrade records each pool's release values, and not the parent's" {
  tmp=$(mktemp -d) lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  mkdir -p "$tmp/_out/cozyreport/snapshots/worker-upgrade"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"
    COZY_UPGRADE_CONTEXT=synthetic
    cozy_worker_upgrade_tenant() { :; }
    cozy_worker_upgrade_workloads() { :; }
    cozy_worker_upgrade_snapshot() { :; }
    cozy_worker_upgrade_platform_before() { :; }
    cozy_worker_upgrade_platform_history_before() { :; }
    kubectl() { local hr=${*: -3:1}; jq --null-input --compact-output --arg hr "$hr" "{status:{history:[{version:3}]},spec:{values:{release:\$hr}}}"; }
    cozy_worker_upgrade_before example && cat _out/worker-upgrade-values-before.json' _ "$lib" 2>&1) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | jq --compact-output --sort-keys .)" = '{"custom":{"release":"kubernetes-nodes-example-custom"},"md0":{"release":"kubernetes-nodes-example-md0"}}' ]
}

@test "the class check names each way a pool can land on the wrong class" {
  legacy=legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  good=$(jq --null-input --compact-output --arg l "$legacy" '{md0:{class:"talos",recorded:"talos",held:null,hook:"moved",changed:[]},custom:{class:$l,recorded:$l,held:null,hook:"moved",changed:[]},classes:[{metadata:{name:"talos"},spec:{bootstrapProvider:"talos",bootstrapConfig:{version:"v1.13.12"},infrastructureProvider:"kubevirt"}},{metadata:{name:$l},spec:{bootstrapProvider:"talos",bootstrapConfig:{version:"v1.13.12",schematicID:"abc",kernelModules:[]},infrastructureProvider:"kubevirt"}},{metadata:{name:"hoster-class"},spec:{}}]}')
  check() { printf '%s\n' "$1" | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_classes_valid "" v1.13.12 abc' 2>&1; }
  rc=0; output=$(check "$good") || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  rc=0; output=$(printf '' | bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_classes_valid "" v1.13.12 abc' 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"no migration report to judge"*) ;; *) printf '%s\n' "$output"; false ;; esac
  while IFS='@' read -r mutation message; do
    rc=0; output=$(check "$(printf '%s\n' "$good" | jq --compact-output "$mutation")") || rc=$?
    [ "$rc" -ne 0 ] || { echo "accepted: $mutation" >&2; false; }
    case "$output" in *"$message"*) ;; *) printf '%s: %s\n' "$mutation" "$output"; false ;; esac
  done <<'CASES'
.md0.class = null | .md0.recorded = null@md0 is on no class, not the platform class talos; its hook said: moved
.custom.class = "hoster-class" | .custom.recorded = "hoster-class"@the custom pool is on hoster-class, not a legacy class
.classes |= map(select(.metadata.name | startswith("legacy-") | not))@does not exist
.classes[1].spec.bootstrapConfig.version = "v1.13.6"@does not carry the custom pool settings
.classes[1].spec.bootstrapConfig.schematicID = "other"@does not carry the custom pool settings
del(.classes[1].spec.bootstrapConfig.kernelModules)@does not carry the custom pool settings
.classes[1].spec.bootstrapProvider = "kairos"@does not carry the custom pool settings
.classes[1].spec.infrastructureProvider = "proxmox"@does not carry the custom pool settings
.custom.recorded = null@pool custom is on legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb, its MachineDeployment records none
.custom.held = "x"@pool custom is on legacy-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb with held templates: x
.md0.changed = ["version"]@pool md0 changed values besides its class and OS keys: version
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
  jq '.talos.version = "v1.13.99" | .talos.schematicID = "other" | .talos.candidateOnly = "x"' packages/apps/kubernetes-nodes/files/worker-defaults.json > "$tmp/packages/apps/kubernetes-nodes/files/worker-defaults.json"
  rc=0; output=$(cd "$tmp" && bash -c '. "$1"; cozy_worker_upgrade_talos_defaults_moved' _ "$lib" 2>&1) || rc=$?
  rm -rf "$tmp"
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'candidateOnly\nschematicID\nversion')" ]
}

# candidate_tree DIR: the two Talos defaults files of this tree under DIR, and
# a baseline pool chart whose Talos defaults are this tree's with another
# release, so that neither run's candidate is this tree's.
candidate_tree() {
  local file
  for file in packages/apps/kubernetes-nodes/files/worker-defaults.json packages/system/kubernetes-worker-classes/files/worker-defaults.json; do
    mkdir -p "$1/${file%/*}"
    command cp "$file" "$1/$file"
  done
  mkdir -p "$1/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes"
  jq '.talos | .version = "v1.13.6" | {talos: .}' packages/apps/kubernetes-nodes/files/worker-defaults.json | yq --input-format=json --output-format=yaml . > "$1/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml"
}

# scenario_check DIR SCENARIO runs the lane's check of the run's candidate in
# DIR.
scenario_check() {
  (cd "$1" && COZY_WORKER_UPGRADE_SCENARIO=$2 bash -c '. "$1"; cozy_worker_upgrade_scenario_valid' _ "$OLDPWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh" 2>&1)
}

# Finalize writes each run's candidate with the same script the lane checks
# it against, so the two cannot drift apart.
@test "each run's candidate moves exactly the Talos defaults its run checks" {
  tmp=$(mktemp -d) root=$PWD
  candidate_tree "$tmp"
  baseline=$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml
  for scenario in equal moved; do
    (cd "$tmp" && bash "$root/hack/worker-upgrade-inputs.sh" defaults "$scenario" "$baseline")
    [ "$(jq --compact-output .talos "$tmp/packages/apps/kubernetes-nodes/files/worker-defaults.json")" = "$(jq --compact-output .talos "$tmp/packages/system/kubernetes-worker-classes/files/worker-defaults.json")" ]
    [ "$(jq --compact-output 'del(.talos)' "$tmp/packages/apps/kubernetes-nodes/files/worker-defaults.json")" = "$(jq --compact-output 'del(.talos)' packages/apps/kubernetes-nodes/files/worker-defaults.json)" ]
    rc=0; output=$(scenario_check "$tmp" "$scenario") || rc=$?
    [ "$rc" -eq 0 ] || { printf '%s: %s\n' "$scenario" "$output"; false; }
  done
  rc=0; output=$(scenario_check "$tmp" equal) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the equal run wants its candidate to move the Talos chart defaults [] from the baseline's, and it moves [sysctls]"*) ;; *) printf '%s\n' "$output"; false ;; esac
  (cd "$tmp" && bash "$root/hack/worker-upgrade-inputs.sh" defaults equal "$baseline")
  rc=0; output=$(scenario_check "$tmp" moved) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the moved run wants its candidate to move the Talos chart defaults [sysctls] from the baseline's, and it moves []"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; output=$(scenario_check "$tmp" "") || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"unknown worker upgrade scenario: <unset>"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; output=$(cd "$tmp" && bash "$root/hack/worker-upgrade-inputs.sh" defaults other "$baseline" 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"unknown worker upgrade scenario: other"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rm -rf "$tmp"
}

# replay_candidates SANDBOX VERSION runs finalize's candidate step in SANDBOX,
# a candidate_tree whose Talos release is VERSION, with stand-ins for git and
# make that compare the tree with its committed copy and record each push.
replay_candidates() {
  local file step
  step=$(yq '.jobs.finalize.steps[] | select(.name == "Build the worker upgrade candidates") | .run' .github/workflows/pull-requests.yaml)
  [ -n "$step" ] || { echo "finalize builds no worker upgrade candidates" >&2; return 1; }
  candidate_tree "$1"
  mkdir -p "$1/hack/testdata" "$1/packages/core/installer" "$1/_out/assets" "$1/tmp"
  command cp hack/worker-upgrade-inputs.sh "$1/hack/"
  command cp hack/testdata/worker-upgrade-baseline.json "$1/hack/testdata/"
  printf '%s\n' 'stamped: pr' > "$1/packages/core/installer/values.yaml"
  for file in packages/apps/kubernetes-nodes/files/worker-defaults.json packages/system/kubernetes-worker-classes/files/worker-defaults.json; do
    jq --arg version "$2" '.talos.version = $version' "$1/$file" > "$1/$file.orig"
    command cp "$1/$file.orig" "$1/$file"
  done
  command cp "$1/packages/core/installer/values.yaml" "$1/packages/core/installer/values.yaml.orig"
  (cd "$1" && RUNNER_TEMP="$1/tmp" IMAGE_TAG=pr-1-abc bash -c '
    tracked="packages/apps/kubernetes-nodes/files/worker-defaults.json packages/system/kubernetes-worker-classes/files/worker-defaults.json packages/core/installer/values.yaml"
    git() {
      local f
      case "$1 $2" in
        "show "*) cat _out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml ;;
        "diff --quiet") shift 4; for f in "$@"; do cmp -s "$f" "$f.orig" || return 1; done ;;
        "diff --binary") for f in $tracked; do cmp -s "$f" "$f.orig" || { echo "--- $f"; cat "$f"; }; done ;;
        "checkout HEAD") shift 3; for f in "$@"; do command cp "$f.orig" "$f"; done ;;
        *) echo "unexpected git $*" >&2; return 1 ;;
      esac
    }
    make() { local all="$*"; printf "%s\n" "$all" >> pushed; printf "stamped: %s\n" "${all##*IMAGE_TAG=}" > packages/core/installer/values.yaml; }
    '"$step")
}

# A candidate whose defaults are this tree's needs no packages artifact of its
# own, and each scenario starts from this tree, not from the one before it.
@test "finalize pushes a candidate only when its Talos defaults differ from the tree's" {
  tmp=$(mktemp -d)
  rc=0; output=$(replay_candidates "$tmp" v1.13.6 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(cat "$tmp/pushed")" = "-C packages/core/installer image-packages IMAGE_TAG=pr-1-abc-worker-upgrade-moved" ]
  [ ! -s "$tmp/_out/assets/worker-upgrade-equal.patch" ]
  grep --quiet --line-regexp 'stamped: pr-1-abc-worker-upgrade-moved' "$tmp/_out/assets/worker-upgrade-moved.patch"
  [ "$(grep --count '"vm.max_map_count": "262144"' "$tmp/_out/assets/worker-upgrade-moved.patch")" -eq 2 ]
  for file in packages/apps/kubernetes-nodes/files/worker-defaults.json packages/system/kubernetes-worker-classes/files/worker-defaults.json packages/core/installer/values.yaml; do
    cmp "$tmp/$file" "$tmp/$file.orig"
  done
  rm -rf "$tmp"
  tmp=$(mktemp -d)
  rc=0; output=$(replay_candidates "$tmp" v1.13.12 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(cat "$tmp/pushed")" = "$(printf '%s\n' '-C packages/core/installer image-packages IMAGE_TAG=pr-1-abc-worker-upgrade-equal' '-C packages/core/installer image-packages IMAGE_TAG=pr-1-abc-worker-upgrade-moved')" ]
  grep --quiet --line-regexp 'stamped: pr-1-abc-worker-upgrade-equal' "$tmp/_out/assets/worker-upgrade-equal.patch"
  [ "$(grep --count '"version": "v1.13.6"' "$tmp/_out/assets/worker-upgrade-equal.patch")" -eq 2 ]
  if grep --quiet 'vm.max_map_count' "$tmp/_out/assets/worker-upgrade-equal.patch"; then false; fi
  [ "$(grep --count '"version": "v1.13.6"' "$tmp/_out/assets/worker-upgrade-moved.patch")" -eq 2 ]
  rm -rf "$tmp"
}

@test "each worker upgrade run applies the candidate finalize built for it" {
  wf=.github/workflows/pull-requests.yaml
  [ "$(yq '.jobs["e2e-worker-upgrade"].strategy.matrix.include[].scenario' "$wf" | paste -s -d ' ' -)" = "equal moved" ]
  yq '.jobs.finalize.steps[] | select(.name == "Build the worker upgrade candidates") | .run' "$wf" | grep --quiet --line-regexp --fixed-strings 'for scenario in equal moved; do'
  [ "$(yq '.jobs["e2e-worker-upgrade"].env.COZY_WORKER_UPGRADE_SCENARIO' "$wf")" = '${{ matrix.scenario }}' ]
  uploaded=$(yq '.jobs.finalize.steps[] | select(.name == "Upload the worker upgrade candidates") | .with.name + " " + .with.path' "$wf")
  [ "$uploaded" = "worker-upgrade-candidates _out/assets/worker-upgrade-*.patch" ]
  [ "$(yq '.jobs["e2e-worker-upgrade"].steps[] | select(.name == "Download the worker upgrade candidates") | .with.name + " " + .with.path' "$wf")" = "worker-upgrade-candidates _out/assets" ]
  [ "$(yq '.jobs["e2e-worker-upgrade"].steps[] | select(.name == "Apply the candidate of this run") | .run' "$wf")" = 'git apply "_out/assets/worker-upgrade-${COZY_WORKER_UPGRADE_SCENARIO}.patch"' ]
  [ "$(yq '.jobs["e2e-worker-upgrade"].steps[] | select(.name == "Record required upgrade job budget") | .env.JOB_NAME' "$wf")" = "$(yq '.jobs["e2e-worker-upgrade"].name' "$wf")" ]
  grep --quiet --fixed-strings -- '--env COZY_WORKER_UPGRADE_SCENARIO="${COZY_WORKER_UPGRADE_SCENARIO}"' packages/core/testing/Makefile
}

@test "finalize builds the worker upgrade candidates after its own patch, and they cannot fail it" {
  wf=.github/workflows/pull-requests.yaml
  steps=$(yq --output-format=json '.jobs.finalize.steps | map(.name)' "$wf")
  patch=$(jq 'index("Upload git diff patch")' <<< "$steps")
  spent=0
  for step in "Build the worker upgrade candidates" "Upload the worker upgrade candidates"; do
    [ "$(jq --arg step "$step" 'index($step)' <<< "$steps")" -gt "$patch" ] || { echo "$step does not come after finalize's own patch" >&2; false; }
    [ "$(yq ".jobs.finalize.steps[] | select(.name == \"$step\") | .[\"continue-on-error\"]" "$wf")" = true ] || { echo "$step can fail finalize" >&2; false; }
    minutes=$(yq ".jobs.finalize.steps[] | select(.name == \"$step\") | .[\"timeout-minutes\"]" "$wf")
    [[ "$minutes" =~ ^[1-9][0-9]*$ ]] || { echo "$step has no timeout of its own: $minutes" >&2; false; }
    spent=$(( spent + minutes ))
  done
  cap=$(yq '.jobs.finalize["timeout-minutes"]' "$wf")
  [ $(( spent * 2 )) -le "$cap" ] || { echo "the candidate steps may take ${spent} of finalize's ${cap} minutes" >&2; false; }
}

# A run whose candidate is not its own stops before it creates anything.
@test "the preflight refuses a candidate that moves other Talos defaults than its run checks" {
  tmp=$(mktemp -d)
  candidate_tree "$tmp"
  mkdir -p "$tmp/_out/worker-upgrade-baseline/packages/core/installer" "$tmp/hack/testdata"
  : > "$tmp/_out/worker-upgrade-baseline/packages/core/installer/Chart.yaml"
  command cp hack/testdata/worker-upgrade-baseline.json "$tmp/_out/worker-upgrade-baseline/bundle.json"
  command cp hack/worker-upgrade-inputs.sh "$tmp/hack/"
  printf '%s\n' 'current-context: synthetic' > "$tmp/kubeconfig"
  preflight() { (cd "$tmp" && KUBECONFIG="$tmp/kubeconfig" COZY_WORKER_UPGRADE_SCENARIO=$1 bash -c '. "$1"
    cozy_worker_upgrade_reserve_from() { echo 1; }
    cozy_worker_upgrade_budget() { :; }
    helm() { bash hack/worker-upgrade-inputs.sh values _out/worker-upgrade-baseline/bundle.json; }
    cozy_worker_upgrade_preflight' _ "$OLDPWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh" 2>&1); }
  rc=0; output=$(preflight equal) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the equal run wants its candidate to move the Talos chart defaults [] from the baseline's, and it moves [version]"*) ;; *) printf '%s\n' "$output"; false ;; esac
  (cd "$tmp" && bash "$OLDPWD/hack/worker-upgrade-inputs.sh" defaults equal "$tmp/_out/worker-upgrade-baseline/packages/apps/kubernetes-nodes/values.yaml")
  rc=0; output=$(preflight equal) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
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
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\nplatform-roots\nrelease-actions\ntenant\nsnapshot\nmigration unmoved\nsnapshot\ninterval\nsnapshot\nverified')" ]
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
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\nplatform-roots\nrelease-actions\ntenant\nsnapshot\nmigration unmoved\nsnapshot')" ]
}

@test "moved chart defaults are recorded and passed to the migration, and still no worker rolls" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/upgrade-order.sh moved 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\nplatform-roots\nrelease-actions\ntenant\nsnapshot\nmigration version\nsnapshot\ninterval\nsnapshot\nchart defaults changed between baseline and candidate: version\nverified')" ]
  order_rejected_on moved-md0-rolled converged/md0
  case "$output" in *verified*) printf '%s\n' "$output"; false ;; esac
}

# The sample after the platform converges tells a worker the upgrade
# replaced from one replaced once the migration is judged.
@test "a worker that differs once the platform converges fails the run before the migration is judged" {
  order_rejected_on converged-rolled converged/custom
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\nplatform-roots\nrelease-actions\ntenant\nsnapshot')" ]
}

@test "a worker that differs right after the migration fails the run before the stable sample and is not verified" {
  order_rejected_on after-rolled after/custom
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\nplatform-roots\nrelease-actions\ntenant\nsnapshot\nmigration unmoved\nsnapshot')" ]
}

@test "a worker that differs at the stable sample fails the run and is not verified" {
  order_rejected_on stable-rolled stable/custom
  [ "$output" = "$(printf 'upgrade\nreadiness\ncandidate-source\nreadiness\nplatform-roots\nrelease-actions\ntenant\nsnapshot\nmigration unmoved\nsnapshot\ninterval\nsnapshot')" ]
}

@test "upgrade root validation rejects duplicate or missing UIDs" {
  for roots in \
    '[{"name":"one","namespace":"cozy-system","uid":""}]' \
    '[{"name":"one","namespace":"cozy-system","uid":"a"},{"name":"other","namespace":"cozy-system","uid":"a"}]'; do
    rc=0; output=$(env ROOTS="$roots" bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_roots_valid <(echo "[]") <<< "$ROOTS"' 2>&1) || rc=$?
    [ "$rc" -ne 0 ]
  done
}

@test "upgrade platform roots are every platform workload the upgrade created" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-roots.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = new-root ]
}

@test "the platform roots a rollback reads add to those the upgrade recorded" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/platform-roots.sh rollback 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$output" = "new-root recreated-root" ]
}

@test "candidate readiness waits for app generators to consume the candidate bundle" {
  tmp=$(mktemp -d)
  for mode in current old-source; do
    mkdir "$tmp/$mode"
    rc=0; output=$(bash hack/testdata/worker-upgrade/candidate-ready.sh "$tmp/$mode" "$mode" 2>&1) || rc=$?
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

@test "platform convergence leaves out the releases it is told to and judges the rest" {
  rc=0; output=$(ORPHANED=1 LEFT_OUT='["cozy-system/kubernetes-worker-classes"]' bash hack/testdata/worker-upgrade/platform-producers.sh current 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  rc=0; output=$(ORPHANED=1 LEFT_OUT='["cozy-system/kubernetes-worker-classes-crds"]' bash hack/testdata/worker-upgrade/platform-producers.sh current 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"platform artifact producers have not consumed the candidate bundle"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "platform convergence judges actions the upgrade caused" {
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

@test "a passing upgrade suite whose upgrade created no platform workload records valid empty roots" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh pass-emptyroots 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
}

@test "upgrade root validation fails closed without the snapshot taken before the upgrade" {
  rc=0; output=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_roots_valid /nonexistent/before.json <<< "[]"' 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
}

@test "a failed upgrade suite without roots is marked unchecked instead of leak-checked" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh fail-noroots 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nsynthetic: suite not run: the required worker upgrade failed\nsynthetic: suite not run: the required worker upgrade failed\nunchecked: the required upgrade failed before it recorded its platform roots, so the leak guard cannot tell its workloads from leaks')" ]
}

@test "a suite that fails before the upgrade starts is leak-checked, not marked unchecked" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/runner-order.sh fail-nobefore 2>&1) || rc=$?
  [ "$rc" -ne 0 ]
  [ "$output" = "$(printf 'kubernetes-latest\nsynthetic: suite not run: the required worker upgrade failed\nsynthetic: suite not run: the required worker upgrade failed\nleak guard ran on kubernetes-latest')" ]
}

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

@test "required reserves sum the required operations, the teardown, every later step, the cleanup and every other Test of the file" {
  tmp=$(mktemp -d)
  lib="$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh"
  printf '%s\n' 'apiVersion: chainsaw.kyverno.io/v1alpha1' 'kind: Test' 'spec:' '  steps:' '  - try:' \
    '    - script: {timeout: 10m, content: "cozy_worker_upgrade_preflight"}' \
    '    - script: {timeout: 20m, content: "apply"}' \
    '    - script: {timeout: 5m, content: "cozy_worker_upgrade_run_bounded x"}' \
    '    finally:' '    - script: {timeout: 3m, content: "cozy_cleanup x"}' \
    '  - try:' '    - script: {timeout: 4m, content: "later"}' \
    '    finally:' '    - script: {timeout: 1m, content: "later cleanup"}' \
    '---' 'apiVersion: chainsaw.kyverno.io/v1alpha1' 'kind: Test' 'spec:' '  steps:' '  - try:' \
    '    - script: {timeout: 99m, content: "other"}' > "$tmp/suite.yaml"
  printf '%s\n' 'apiVersion: chainsaw.kyverno.io/v1alpha2' 'kind: Configuration' 'spec:' '  timeouts:' '    cleanup: 2m' > "$tmp/config.yaml"
  rc=0; output=$(COZY_WORKER_UPGRADE_SUITE="$tmp/suite.yaml" COZY_CHAINSAW_CONFIG="$tmp/config.yaml" bash -c '. "$1"; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_preflight; cozy_worker_upgrade_reserve_from cozy_worker_upgrade_run_bounded; cozy_worker_upgrade_reserve_from later' _ "$lib" 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$output" = "$(printf '8760\n6960\n6480')" ]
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

@test "native PATH timeout executes a heredoc payload" {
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
  [ "$(yq 'select(document_index == 0)' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml | yq '[.spec.steps[].try[] | select(.script.content // "" | contains("run_kubernetes_test")) | select(.script.content | contains("cozy_worker_upgrade_decline_green_capture"))] | length')" -eq 1 ]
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

# A stage that grows without the step growing fails here, not at the step
# timeout.
@test "the upgrade and rollback steps outlast the sums of their stage ceilings" {
  for kind in apply rollback; do
    bound=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_'"$kind"'_bound')
    [ "$bound" -gt 0 ]
    step=$(yq 'select(document_index == 0) | .spec.steps[].try[] | select(.script.content // "" | contains("cozy_worker_upgrade_run_bounded \"$(cozy_worker_upgrade_'"$kind"'_bound)\"")) | .script.timeout' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml)
    case "$step" in *m) step=$(( ${step%m} * 60 )) ;; *) echo "no single $kind step: $step" >&2; false ;; esac
    [ "$step" -ge $(( bound + 60 )) ] || { echo "the $kind step's ${step}s do not outlast the ${bound}s stage sum" >&2; false; }
  done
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
  bound=$(body cozy_worker_upgrade_rollback_bound)
  for name in $(grep -oE '^_cozy_worker_rollback_[a-z_]+_secs=' "$lib" | tr -d =) _cozy_worker_upgrade_installer_secs _cozy_worker_upgrade_operator_secs _cozy_worker_upgrade_sources_secs _cozy_worker_upgrade_converge_secs _cozy_worker_upgrade_tenant_secs _cozy_worker_upgrade_snapshot_secs; do
    case "$bound" in *"$name"*) ;; *) echo "$name is not in the rollback bound" >&2; false ;; esac
  done
  for fn in cozy_worker_upgrade_apply cozy_worker_upgrade_candidate_ready cozy_worker_upgrade_platform_converged cozy_worker_upgrade_releases_ready cozy_worker_upgrade_migrated cozy_worker_upgrade_rollback cozy_worker_upgrade_restore cozy_worker_upgrade_restored cozy_worker_upgrade_pool_refused cozy_worker_upgrade_package_released cozy_worker_upgrade_baseline_pool; do
    text=$(body "$fn")
    [ -n "$text" ] || { echo "no body for $fn" >&2; false; }
    if printf '%s\n' "$text" | grep -nE -- '--timeout[= ]"?[0-9]|date \+%s\) \+ [0-9]|sleep [0-9]{2,}'; then
      echo "$fn waits on a literal instead of a stage ceiling" >&2
      false
    fi
  done
}

@test "the bound counts the snapshot ceiling once per snapshot" {
  lib=hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  for kind in apply rollback; do
    one=$(bash -c '. "$1"; cozy_worker_upgrade_'"$kind"'_bound' _ "$lib")
    for stage in snapshot:'cozy_worker_upgrade_snapshot "' tenant:'cozy_worker_upgrade_tenant "'; do
      two=$(bash -c '. "$1"; _cozy_worker_upgrade_'"${stage%%:*}"'_secs=$(( _cozy_worker_upgrade_'"${stage%%:*}"'_secs + 1 )); cozy_worker_upgrade_'"$kind"'_bound' _ "$lib")
      calls=$(awk -v f="cozy_worker_upgrade_$kind() {" '$0 == f { on = 1 } on { print } on && $0 == "}" { exit }' "$lib" | grep -c "${stage#*:}")
      [ "$calls" -ge 1 ]
      [ $(( two - one )) -eq "$calls" ] || { echo "$kind counts ${stage%%:*} $(( two - one )) times and runs it $calls times" >&2; false; }
    done
  done
}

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

# The tenant connection's ceiling is priced by hand from these waits.
@test "the tenant connection waits the bound prices" {
  text=$(awk '$0 == "cozy_worker_upgrade_tenant() {" { on = 1 } on { print } on && $0 == "}" { exit }' hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh)
  [ "$(printf '%s\n' "$text" | grep -oE -- '--timeout=[0-9]+s|timeout [0-9]+' | paste -s -d '|' -)" = "--timeout=60s|timeout 90|timeout 60" ]
}

@test "the upgrade apply records each stage before it starts" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/upgrade-order.sh stages 2>&1) || rc=$?
  [ "$rc" -eq 0 ]
  [ "$(printf '%s\n' "$output" | tail -n 1)" = "stable snapshot" ]
  [ "$(yq 'select(document_index == 0)' hack/e2e-chainsaw/kubernetes-latest/chainsaw-test.yaml | yq '[.spec.steps[].try[] | select(.script.content // "" | contains("cozy_worker_upgrade_run_bounded"))] | length')" -eq 2 ]
}

@test "the rollback restores, rolls the platform back and releases the worker classes package in that order, and only then is verified" {
  rc=0; output=$(bash hack/testdata/worker-upgrade/rollback-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  digest=$(jq --raw-output '.packagesRef | sub("^digest="; "")' hack/testdata/worker-upgrade-baseline.json)
  [ "$output" = "$(printf '%s\n' restore restored tenant 'snapshot restored' 'installer rollback' 'operator rollout' "sources $digest" "converged $digest [\"cozy-system/kubernetes-worker-classes\",\"cozy-system/kubernetes-worker-classes-crds\"]" platform-roots tenant 'snapshot rolled-back' refused package baseline-pool 'snapshot final' verified)" ]
  [ "$(bash hack/testdata/worker-upgrade/rollback-order.sh stages 2>/dev/null)" = "final snapshot" ]
}

@test "a worker that differs at any sample of the rollback fails it there and is not verified" {
  for sample in restored rolled-back final; do
    rc=0; output=$(bash hack/testdata/worker-upgrade/rollback-order.sh "$sample-rolled" 2>/dev/null) || rc=$?
    [ "$rc" -ne 0 ] || { echo "$sample: passed" >&2; false; }
    [ "$(printf '%s\n' "$output" | tail -n 1)" = "snapshot $sample" ] || { printf '%s: %s\n' "$sample" "$output" >&2; false; }
  done
}

@test "the equal run's upgrade leaves the verification to its rollback" {
  rc=0; output=$(COZY_WORKER_UPGRADE_SCENARIO=equal bash hack/testdata/worker-upgrade/upgrade-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = snapshot ]
  rc=0; output=$(COZY_WORKER_UPGRADE_SCENARIO=moved bash hack/testdata/worker-upgrade/upgrade-order.sh 2>&1) || rc=$?
  [ "$(printf '%s\n' "$output" | tail -n 1)" = verified ]
}

@test "the restored pools are held without a class, their hook leaves them for the hold, and nothing else changed" {
  rc=0; output=$(MODE=restored bash hack/testdata/worker-upgrade/restored.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$output" | tail -n 1)" = restored ]
  while IFS='@' read -r mode message; do
    rc=0; output=$(MODE=$mode bash hack/testdata/worker-upgrade/restored.sh 2>&1) || rc=$?
    [ "$rc" -ne 0 ] || { echo "accepted: $mode" >&2; false; }
    case "$output" in *"$message"*) ;; *) printf '%s: %s\n' "$mode" "$output"; false ;; esac
  done <<'CASES'
classed@pool md0 is on talos after the restore
unheld@pool custom carries no migration hold after the restore
other-reason@the hook did not leave pool custom for its migration hold; its hook said: pool tenant-test/kubernetes-nodes-example-custom stays without a WorkerClass: it has a class
rewritten@the restore changed values of pool md0 besides its class and OS keys: version
stale@pool md0: its release did not reconcile the restore, or the hook Job that upgrade ran did not complete, within 4s
unreconciled@pool md0: its release did not reconcile the restore, or the hook Job that upgrade ran did not complete, within 4s
failed@the hook Job kubernetes-nodes-example-md0-workerclass-migration the restore of pool md0 ran failed: Job was active longer than specified deadline
stalled@HelmRelease tenant-test/pool stalled while applying generation 3: UpgradeFailed: retries exhausted
CASES
}

# restore_run TOOL runs the restore stage with TOOL, a shell body standing in
# for the restore tool, which records its arguments in args.
restore_run() {
  local tmp rc=0 lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  tmp=$(mktemp -d)
  mkdir -p "$tmp/_out/bin" "$tmp/_out/cozyreport/snapshots/worker-upgrade"
  printf '#!/usr/bin/env bash\nprintf "%%s\\n" "$*" > args\n%s\n' "$1" > "$tmp/_out/bin/workerclass-restore"
  chmod +x "$tmp/_out/bin/workerclass-restore"
  output=$(cd "$tmp" && KUBECONFIG=/kube/config COZY_UPGRADE_CONTEXT=ctx bash -c '. "$1"; cozy_worker_upgrade_restore example' _ "$lib" 2>&1) || rc=$?
  args=$(cat "$tmp/args" 2>/dev/null || true)
  rm -rf "$tmp"
  return "$rc"
}

@test "the restore stage runs the tool on every pool against the baseline chart, and fails unless both pools were restored" {
  restore_run 'printf "tenant-test/kubernetes-nodes-example-custom: restored\n{}\ntenant-test/kubernetes-nodes-example-md0: restored\n{}\n"' || { printf '%s\n' "$output"; false; }
  [ "$args" = "--kubeconfig /kube/config --context ctx --old-chart _out/worker-upgrade-baseline/packages/apps/kubernetes-nodes --all --apply" ]
  rc=0; restore_run 'echo "1 of 2 pools failed" >&2; exit 1' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the restore tool failed with status 1:"*"1 of 2 pools failed"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; restore_run 'printf "tenant-test/kubernetes-nodes-example-custom: skipped: the pool has no class\ntenant-test/kubernetes-nodes-example-md0: restored\n"' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the restore tool did not restore pool custom"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

# pool_stage FUNCTION CREATE runs FUNCTION with kubectl create standing in as
# CREATE, a shell body that reads the manifest, and the rest of kubectl as
# KUBECTL, if set; it leaves the manifests sent in created.
pool_stage() {
  local tmp rc=0 lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  tmp=$(mktemp -d)
  output=$(cd "$tmp" && CREATE=$2 bash -c '. "$1"
    COZY_UPGRADE_CONTEXT=ctx
    _cozy_worker_rollback_pool_secs=${CEILING:-4}
    cozy_e2e_storage_class() { echo local; }
    cozy_worker_upgrade_minor() { echo v1.35; }
    cozy_guard_helmrelease() { :; }
    kubectl() {
      case " $* " in
        *" create --filename - "*) cat >> created; eval "$CREATE" ;;
        *) eval "${KUBECTL:-return 1}" ;;
      esac
    }
    '"$1"' example' _ "$lib" 2>&1) || rc=$?
  created=$(cat "$tmp/created" 2>/dev/null || true)
  rm -rf "$tmp"
  return "$rc"
}

refusal='echo "The kubernetesnodeses \"example-rollback\" is invalid: : ValidatingAdmissionPolicy '"'"'cozystack-kubernetesnodes-os-settings'"'"' with binding '"'"'cozystack-kubernetesnodes-os-settings'"'"' denied request" >&2; return 1'

@test "before the package is released, the pool the baseline creates is refused by the pool policy and no other way" {
  pool_stage cozy_worker_upgrade_pool_refused "$refusal" || { printf '%s\n' "$output"; false; }
  spec=$(printf '%s\n' "$created" | yq --output-format=json '.spec')
  [ "$(printf '%s\n' "$spec" | jq --compact-output '[has("workerClassName"), has("talos"), has("kernelModules"), .minReplicas, .cluster]')" = '[false,false,false,0,"example"]' ]
  [ "$(printf '%s\n' "$created" | yq '.metadata.name + " " + .metadata.namespace')" = "example-rollback tenant-test" ]
  rc=0; pool_stage cozy_worker_upgrade_pool_refused 'return 0' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the baseline created pool example-rollback while the worker classes package was installed"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; pool_stage cozy_worker_upgrade_pool_refused 'echo "error: the server could not find the requested resource" >&2; return 1' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"failed for another reason than the pool policy: error: the server could not find the requested resource"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

@test "after the package is released, the baseline creates the pool, its release is Ready with a MachineDeployment, and the package stays gone" {
  ready='case " $* " in
    *" get helmrelease kubernetes-nodes-example-rollback "*) echo "{\"metadata\":{\"generation\":1},\"status\":{\"observedGeneration\":1,\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}}" ;;
    *" get machinedeployments.v1beta1.cluster.x-k8s.io kubernetes-example-rollback "*) echo machinedeployment/kubernetes-example-rollback ;;
    *" get helmreleases.helm.toolkit.fluxcd.io kubernetes-worker-classes kubernetes-worker-classes-crds "*) [ "${BACK:-}" != unreadable ] || { echo "error: the server is currently unable to handle the request" >&2; return 1; }; printf "%s" "${BACK:-}" ;;
    *) return 1 ;;
  esac'
  # The first create still meets the deleted policy.
  KUBECTL=$ready pool_stage cozy_worker_upgrade_baseline_pool '[ -e seen ] || { : > seen; '"$refusal"'; }' || { printf '%s\n' "$output"; false; }
  [ "$(printf '%s\n' "$created" | grep --count '^kind: KubernetesNodes$')" -eq 2 ]
  rc=0; KUBECTL=$ready pool_stage cozy_worker_upgrade_baseline_pool "$refusal" || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the pool policy still refused pool example-rollback 4s after the worker classes package was released"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; KUBECTL=$ready pool_stage cozy_worker_upgrade_baseline_pool 'echo "denied by another policy" >&2; return 1' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the baseline could not create pool example-rollback: denied by another policy"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; BACK=helmrelease.helm.toolkit.fluxcd.io/kubernetes-worker-classes KUBECTL=$ready pool_stage cozy_worker_upgrade_baseline_pool 'return 0' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the HelmReleases of the worker classes Package came back on the baseline"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; BACK=unreadable KUBECTL=$ready pool_stage cozy_worker_upgrade_baseline_pool 'return 0' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"could not read whether the HelmReleases of the worker classes Package came back on the baseline"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; KUBECTL='case " $* " in *" get helmrelease "*) echo "{\"metadata\":{\"generation\":1},\"status\":{\"observedGeneration\":1,\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}}" ;; *) return 0 ;; esac' pool_stage cozy_worker_upgrade_baseline_pool 'return 0' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"the release of pool example-rollback was not Ready with a MachineDeployment within 4s"*) ;; *) printf '%s\n' "$output"; false ;; esac
  rc=0; KUBECTL='case " $* " in *" get helmrelease "*) echo "{\"metadata\":{\"generation\":1},\"status\":{\"observedGeneration\":1,\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}}" ;; *) echo "error: the server is currently unable to handle the request" >&2; return 1 ;; esac' pool_stage cozy_worker_upgrade_baseline_pool 'return 0' || rc=$?
  [ "$rc" -ne 0 ]
  case "$output" in *"could not read the MachineDeployment of pool example-rollback"*) ;; *) printf '%s\n' "$output"; false ;; esac
}

# package_stage MUTATION runs the release of the worker classes package
# against a cluster where it went as designed, changed by MUTATION.
package_stage() {
  local tmp rc=0 lib=$PWD/hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh
  tmp=$(mktemp -d)
  mkdir -p "$tmp/_out/cozyreport/snapshots/worker-upgrade"
  printf '%s\n' '{"custom":{"class":"legacy-b"}}' > "$tmp/_out/cozyreport/snapshots/worker-upgrade/migration.json"
  output=$(cd "$tmp" && MUTATION=$1 bash -c '. "$1"
    COZY_UPGRADE_CONTEXT=ctx
    kubectl() {
      case " $* " in
        *" delete helmreleases.helm.toolkit.fluxcd.io kubernetes-worker-classes kubernetes-worker-classes-crds "*"--wait=true"*) [ "$MUTATION" != undeleted ] ;;
        *" get packages.cozystack.io cozystack.kubernetes-worker-classes "*) [ "$MUTATION" != package ] ;;
        *" get customresourcedefinitions.apiextensions.k8s.io workerclasses.cozystack.io "*) [ "$MUTATION" != crd ] ;;
        *" get workerclasses.cozystack.io "*) if [ "$MUTATION" = classes ]; then echo "{\"items\":[{\"metadata\":{\"name\":\"talos\"}}]}"; else echo "{\"items\":[{\"metadata\":{\"name\":\"talos\"}},{\"metadata\":{\"name\":\"legacy-b\"}}]}"; fi ;;
        *" get validatingadmissionpolicies.admissionregistration.k8s.io cozystack-kubernetesnodes-os-settings "*)
          [ "$MUTATION" != policy-unreadable ] || { echo "error: the server is currently unable to handle the request" >&2; return 1; }
          [ "$MUTATION" != policy ] || echo validatingadmissionpolicy/cozystack-kubernetesnodes-os-settings ;;
        *) echo "unexpected kubectl $*" >&2; return 1 ;;
      esac
    }
    cozy_worker_upgrade_package_released' _ "$lib" 2>&1) || rc=$?
  rm -rf "$tmp"
  return "$rc"
}

@test "releasing the worker classes package keeps the Package, the CRD and the classes, and takes the pool policy" {
  package_stage none || { printf '%s\n' "$output"; false; }
  while IFS='@' read -r mutation message; do
    rc=0; package_stage "$mutation" || rc=$?
    [ "$rc" -ne 0 ] || { echo "accepted: $mutation" >&2; false; }
    case "$output" in *"$message"*) ;; *) printf '%s: %s\n' "$mutation" "$output"; false ;; esac
  done <<'CASES'
package@the worker classes Package did not stay
crd@the WorkerClass CRD did not stay
classes@the classes talos and legacy-b did not both stay: ["talos"]
policy@the pool policy outlived the worker classes package
policy-unreadable@could not read whether the pool policy outlived the worker classes package
CASES
  rc=0; package_stage undeleted || rc=$?
  [ "$rc" -ne 0 ]
}

@test "the run that rolls back skips the candidate OpenAPI checks, and the other runs them" {
  rc=0; output=$(COZY_WORKER_UPGRADE_SCENARIO=equal bash hack/testdata/worker-upgrade/runner-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$output" = "$(printf 'kubernetes-latest\npostgres\nbucket')" ]
  rc=0; output=$(COZY_WORKER_UPGRADE_SCENARIO=moved bash hack/testdata/worker-upgrade/runner-order.sh 2>&1) || rc=$?
  [ "$rc" -eq 0 ] || { printf '%s\n' "$output"; false; }
  [ "$output" = "$(printf 'kubernetes-latest\nopenapi\npostgres\nbucket')" ]
}

@test "the run that rolls back builds the restore tool where the rollback runs it, before the sandbox takes the tree" {
  wf=.github/workflows/pull-requests.yaml
  steps=$(yq --output-format=json '.jobs["e2e-worker-upgrade"].steps | map(.name)' "$wf")
  build=$(jq 'index("Build the restore tool")' <<< "$steps")
  [ "$(jq 'index("Set up Go")' <<< "$steps")" -lt "$build" ]
  [ "$build" -lt "$(jq 'index("Prepare environment")' <<< "$steps")" ]
  for step in "Set up Go" "Build the restore tool"; do
    [ "$(yq ".jobs[\"e2e-worker-upgrade\"].steps[] | select(.name == \"$step\") | .if" "$wf")" = "matrix.scenario == 'equal'" ]
  done
  bin=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; printf "%s" "$COZY_WORKER_RESTORE_BIN"')
  [ "$(yq '.jobs["e2e-worker-upgrade"].steps[] | select(.name == "Build the restore tool") | .run' "$wf")" = "CGO_ENABLED=0 go build -o $bin ./cmd/workerclass-restore" ]
  for scenario in $(yq '.jobs["e2e-worker-upgrade"].strategy.matrix.include[].scenario' "$wf"); do
    rolls=no
    if COZY_WORKER_UPGRADE_SCENARIO=$scenario bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; cozy_worker_upgrade_rolls_back'; then rolls=yes; fi
    case "$scenario:$rolls" in equal:yes|moved:no) ;; *) echo "scenario $scenario rolls back: $rolls" >&2; false ;; esac
  done
}

@test "the baseline's pool chart the rollback proves against renders where the job extracts it" {
  tmp=$(mktemp -d)
  step=$(yq '.jobs["e2e-worker-upgrade"].steps[] | select(.name == "Prepare immutable worker upgrade baseline") | .run' .github/workflows/pull-requests.yaml)
  printf '%s\n' "$step" | grep --quiet --line-regexp --fixed-strings 'bash hack/worker-upgrade-inputs.sh old-chart hack/testdata/worker-upgrade-baseline.json _out/worker-upgrade-baseline'
  chart=$(bash -c '. hack/e2e-chainsaw/_lib/run-kubernetes-upgrade.sh; printf "%s" "$COZY_WORKER_RESTORE_CHART"')
  [ "$chart" = _out/worker-upgrade-baseline/packages/apps/kubernetes-nodes ]
  bash hack/worker-upgrade-inputs.sh old-chart hack/testdata/worker-upgrade-baseline.json "$tmp/baseline"
  # Helm 3 logs the chart's cozy-lib symlink on stderr in a line YAML cannot
  # parse, so stderr stays out of the render.
  rendered=$(helm template kubernetes-nodes-example-md0 "$tmp/baseline/${chart#_out/worker-upgrade-baseline/}" --namespace tenant-test --set cluster=example --set resources.cpu=1 --set resources.memory=4Gi --set _cluster.cluster-domain=cozy.local 2>"$tmp/helm.err") || { cat "$tmp/helm.err"; false; }
  name=$(printf '%s\n' "$rendered" | yq 'select(.kind == "MachineDeployment") | .metadata.name') || { printf '%s\n' "$rendered"; false; }
  [ "$name" = kubernetes-example-md0 ] || { printf 'MachineDeployment %s in:\n%s\n' "$name" "$rendered"; false; }
  rm -rf "$tmp"
}
