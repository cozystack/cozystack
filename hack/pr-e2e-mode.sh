#!/bin/sh
# Print how a "Pull Request" workflow run treats the e2e suite:
#
#   gate      the suite runs and decides the required "E2E Tests" status
#   optional  the suite runs because a label asked for it and decides nothing;
#             the status reports the build
#   deferred  the suite does not run; the status reports the build
#
# The suite gates wherever nothing later will: in the merge queue itself, on a
# pull request whose base branch has no queue, and on a release promotion,
# which keeps its own rules. A pull request whose base branch has a queue is
# tested there, against what it will be merged into, so a push to it runs the
# suite only when it carries `e2e` or `full-e2e`.
#
# Anything but a definite "true" for the queue reads as no queue. A lookup that
# failed must leave the suite running on the pull request, since the other
# reading publishes a green that nothing stands behind.
#
# Usage: pr-e2e-mode.sh <event-name> <base-has-merge-queue> <labels-file>
#   <labels-file> holds the pull request's label names, one per line.
set -eu

if [ "$#" -ne 3 ] || [ ! -f "$3" ] || [ ! -r "$3" ]; then
  echo "usage: pr-e2e-mode.sh <event-name> <base-has-merge-queue> <readable-labels-file>" >&2
  exit 2
fi
event=$1
queue=$2
labels=$3

has_label() {
  if grep -qxF "$1" "$labels"; then
    return 0
  else
    status=$?
    if [ "$status" -ne 1 ]; then
      exit "$status"
    fi
    return 1
  fi
}

if [ "$event" = merge_group ]; then
  printf 'gate\n'
elif has_label release; then
  printf 'gate\n'
elif [ "$queue" != true ]; then
  printf 'gate\n'
elif has_label e2e || has_label full-e2e; then
  printf 'optional\n'
else
  printf 'deferred\n'
fi
