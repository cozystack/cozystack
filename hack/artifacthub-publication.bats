#!/usr/bin/env bats

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
FINALIZE="$REPO_ROOT/.github/workflows/pull-requests-release.yaml"

setup() {
  strict_setup
  mkdir -p "$BATS_TEST_TMPDIR/bin"
  yq --exit-status '.jobs.finalize.steps[] | select(.name == "Publish Artifact Hub metadata") | .run' "$FINALIZE" > "$BATS_TEST_TMPDIR/publish.sh"
  WORKDIR="$REPO_ROOT/$(yq --exit-status '.jobs.finalize.steps[] | select(.name == "Publish Artifact Hub metadata") | .working-directory' "$FINALIZE")"
  cat > "$BATS_TEST_TMPDIR/bin/oras" <<'SH'
#!/bin/sh
printf '%s\n' "$@" > "$ORAS_ARGS"
pwd > "$ORAS_CWD"
exit "${ORAS_STATUS:-0}"
SH
  chmod +x "$BATS_TEST_TMPDIR/bin/oras"
  export PATH="$BATS_TEST_TMPDIR/bin:$PATH"
  export ORAS_ARGS="$BATS_TEST_TMPDIR/args" ORAS_CWD="$BATS_TEST_TMPDIR/cwd"
}

@test "metadata publication targets the chart repository with Artifact Hub media types" {
  export REGISTRY=ghcr.io/example/charts
  (cd "$WORKDIR" && bash "$BATS_TEST_TMPDIR/publish.sh")
  expected="$(printf '%s\n' push ghcr.io/example/charts/cozy-installer:artifacthub.io --annotation org.opencontainers.image.source=https://github.com/cozystack/cozystack --config /dev/null:application/vnd.cncf.artifacthub.config.v1+yaml artifacthub-repo.yml:application/vnd.cncf.artifacthub.repository-metadata.layer.v1.yaml)"
  [ "$(cat "$ORAS_ARGS")" = "$expected" ]
  [ "$(cat "$ORAS_CWD")" = "$REPO_ROOT/packages/core/installer" ]
  [ -f "$(cat "$ORAS_CWD")/artifacthub-repo.yml" ]
}

@test "PR checks lint the installer metadata and propagate lint failures" {
  workflow="$REPO_ROOT/.github/workflows/artifacthub.yaml"
  yq --exit-status '.jobs.artifacthub.steps[] | select(.name == "Lint installer metadata") | .run' "$workflow" > "$BATS_TEST_TMPDIR/lint.sh"
  cat > "$BATS_TEST_TMPDIR/bin/ah" <<'SH'
#!/bin/sh
printf '%s\n' "$@" > "$ORAS_ARGS"
exit "${AH_STATUS:-0}"
SH
  chmod +x "$BATS_TEST_TMPDIR/bin/ah"
  (cd "$REPO_ROOT" && bash "$BATS_TEST_TMPDIR/lint.sh")
  [ "$(cat "$ORAS_ARGS")" = "$(printf '%s\n' lint --kind helm --path packages/core/installer)" ]
  export AH_STATUS=42
  run bash "$BATS_TEST_TMPDIR/lint.sh"
  [ "$status" -eq 42 ]
}

@test "Artifact Hub checks are limited to installer and workflow changes" {
  paths="$(yq --exit-status '.on.pull_request.paths[]' "$REPO_ROOT/.github/workflows/artifacthub.yaml")"
  [ "$paths" = "$(printf '%s\n' 'packages/core/installer/**' '.github/workflows/artifacthub.yaml')" ]
}

@test "the installer chart ships a README for Artifact Hub" {
  chart="$REPO_ROOT/packages/core/installer"
  version="$(yq '.version' "$chart/Chart.yaml")"
  helm package "$chart" --destination "$BATS_TEST_TMPDIR"
  tar --extract --gzip --file "$BATS_TEST_TMPDIR/cozy-installer-$version.tgz" --to-stdout cozy-installer/README.md > "$BATS_TEST_TMPDIR/README.md"
  [ -s "$BATS_TEST_TMPDIR/README.md" ]
}

@test "a failed metadata push fails the release step" {
  export REGISTRY=ghcr.io/example/charts ORAS_STATUS=42
  run bash -c 'cd "$1" && bash "$2"' -- "$REPO_ROOT" "$BATS_TEST_TMPDIR/publish.sh"
  [ "$status" -eq 42 ]
}

@test "metadata publication runs only for stable releases before announcing the release" {
  condition="$(yq '.jobs.finalize.steps[] | select(.name == "Publish Artifact Hub metadata") | .if' "$FINALIZE")"
  [ "$condition" = "\${{ !contains(steps.get_tag.outputs.tag, '-') }}" ]
  names="$(yq '.jobs.finalize.steps[].name' "$FINALIZE")"
  chart="$(printf '%s\n' "$names" | grep --line-number '^Publish stable cozy-installer chart$' | awk -F: '{print $1}')"
  metadata="$(printf '%s\n' "$names" | grep --line-number '^Publish Artifact Hub metadata$' | awk -F: '{print $1}')"
  release="$(printf '%s\n' "$names" | grep --line-number '^Publish draft release$' | awk -F: '{print $1}')"
  [ "$chart" -lt "$metadata" ]
  [ "$metadata" -lt "$release" ]
}
