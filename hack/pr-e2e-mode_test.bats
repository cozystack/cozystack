#!/usr/bin/env bats
# Where the e2e suite runs for a "Pull Request" workflow run, and whether it
# decides the required "E2E Tests" status there (docs/agents/e2e-testing.md
# §10). plan in pull-requests.yaml reads this for every run.

load test_helper

ROOT="$(pwd)"
MODE="$ROOT/hack/pr-e2e-mode.sh"

mode_for() {
  event="$1"
  queue="$2"
  shift 2
  list="$(mktemp)"
  if [ "$#" -gt 0 ]; then
    printf '%s\n' "$@" > "$list"
  fi
  "$MODE" "$event" "$queue" "$list"
  rm -f "$list"
}

@test "the merge queue always runs the suite as the gate" {
  [ "$(mode_for merge_group true)" = gate ]
  [ "$(mode_for merge_group false)" = gate ]
  [ "$(mode_for merge_group unknown e2e)" = gate ]
}

@test "a pull request on a branch with a queue defers the suite to it" {
  [ "$(mode_for pull_request true)" = deferred ]
  [ "$(mode_for pull_request true kind/bug area/testing)" = deferred ]
}

@test "a label asks for the suite on the pull request without making it the gate" {
  [ "$(mode_for pull_request true e2e)" = optional ]
  [ "$(mode_for pull_request true kind/bug full-e2e)" = optional ]
}

@test "a label is matched whole, not as a part of another label" {
  [ "$(mode_for pull_request true upgrade-e2e)" = deferred ]
  [ "$(mode_for pull_request true e2e-something)" = deferred ]
  [ "$(mode_for pull_request true do-not-release)" = deferred ]
}

@test "a pull request on a branch without a queue keeps the suite as the gate" {
  [ "$(mode_for pull_request false)" = gate ]
  [ "$(mode_for pull_request false e2e)" = gate ]
}

@test "a queue lookup that did not answer keeps the suite as the gate" {
  [ "$(mode_for pull_request unknown)" = gate ]
  [ "$(mode_for pull_request '')" = gate ]
  [ "$(mode_for pull_request TRUE)" = gate ]
}

@test "a release promotion keeps its own rules whatever its base has" {
  [ "$(mode_for pull_request true release)" = gate ]
  [ "$(mode_for pull_request true release full-e2e)" = gate ]
}

@test "a missing labels file is a usage error, not a verdict" {
  if out="$("$MODE" pull_request true /nonexistent/labels 2>/dev/null)"; then
    echo "FAIL: expected a non-zero exit, got '$out'"
    false
  fi
  if out="$("$MODE" pull_request true 2>/dev/null)"; then
    echo "FAIL: expected a non-zero exit, got '$out'"
    false
  fi
}
