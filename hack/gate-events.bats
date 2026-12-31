#!/usr/bin/env bats

# Which events start the E2E suite and what they leave in the required
# "E2E Tests" status, for same-repo and fork pull requests
# (docs/agents/e2e-testing.md §10). hack/testdata/gate-events/table.js takes the
# guards and scripts out of the two workflows and runs them on a table of events.

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"

run_table() {
  if ! command -v node >/dev/null; then
    [ -z "${CI:-}" ] || { echo "FAIL: node is required in CI" >&2; return 1; }
    skip "node is not installed"
  fi
  yq -o=json "$REPO_ROOT/.github/workflows/pull-requests.yaml" > "$BATS_TEST_TMPDIR/pull-requests.json"
  yq -o=json "$REPO_ROOT/.github/workflows/e2e-fork.yaml" > "$BATS_TEST_TMPDIR/e2e-fork.json"
  cd "$REPO_ROOT"
  RUNNER_TEMP="$BATS_TEST_TMPDIR" node hack/testdata/gate-events/table.js "$1" "$BATS_TEST_TMPDIR"
}

@test "same-repo pull requests: every event starts what it should" {
  run_table same-repo
}

@test "fork pull requests: every run starts what it should" {
  run_table fork
}

@test "no job reads a ref GitHub leaves empty on a review" {
  refs="$(grep -vE '^ *#' "$REPO_ROOT/.github/workflows/pull-requests.yaml" | grep -nE 'github\.(base|head)_ref' || true)"
  [ -z "$refs" ] || { echo "FAIL: read it from github.event.pull_request: $refs" >&2; false; }
}
