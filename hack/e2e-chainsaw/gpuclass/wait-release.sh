#!/bin/bash
set -euo pipefail

# shellcheck source=hack/e2e-chainsaw/_lib/remediation-guard.sh
source "$(dirname -- "${BASH_SOURCE[0]}")/../_lib/remediation-guard.sh"

# Usage: wait-release.sh <namespace> <release> <budget-seconds>. A bare
# `timeout` exits 124 and prints nothing, so the budget is enforced from here
# to name the release that missed it.
if [ -z "${WAIT_RELEASE_BUDGET_ENFORCED:-}" ]; then
  status=0
  WAIT_RELEASE_BUDGET_ENFORCED=1 timeout "${3:?budget in seconds}" bash "${BASH_SOURCE[0]}" "$1" "$2" || status=$?
  if [ "$status" -eq 124 ]; then
    printf 'HelmRelease %s/%s was not Ready within its %ss budget\n' "$1" "$2" "$3" >&2
  fi
  exit "$status"
fi

exec 3< <(exec kubectl --namespace "$1" get helmreleases \
  --field-selector "metadata.name=$2" --watch --output='jsonpath={@}{"\n"}')
watcher=$!
trap 'kill "$watcher" 2>/dev/null || :; wait "$watcher" 2>/dev/null || :' EXIT

while IFS= read -r event <&3; do
  statuses=$(kubectl --namespace "$1" get helmrelease "$2" \
    --output "jsonpath=${HELMRELEASE_HISTORY_JSONPATH}") || {
    printf 'cannot read the history of HelmRelease %s/%s\n' "$1" "$2" >&2
    exit 1
  }
  if helmrelease_has_remediation_cycle "$statuses"; then
    printf 'HelmRelease %s/%s has failed history: %s\n' "$1" "$2" "$statuses" >&2
    exit 1
  fi
  verdict=$(printf '%s\n' "$event" | jq --raw-output '
    (.items // [.])[] |
    if .spec.install.strategy.name != "RetryOnFailure" then
      error("Application HelmRelease must use RetryOnFailure")
    elif any(.status.conditions[]?; (.type == "Stalled" and .status == "True") or
        (.type == "Ready" and .status == "False" and ((.reason // "") | IN("InstallFailed", "UpgradeFailed")))) then
      error("HelmRelease failed: " + (.status | tojson))
    elif any(.status.conditions[]?; .type == "Ready" and .status == "True") and
        .status.observedGeneration == .metadata.generation then
      if (.status.history | type) != "array" or (.status.history | length) == 0 or
          any(.status.history[]; (.status | type) != "string" or .status == "") then
        error("Ready HelmRelease has no readable action history at generation " +
          (.metadata.generation | tostring))
      else "ready" end
    else empty end')
  if [ "$verdict" = ready ]; then
    exit 0
  fi
done

echo "HelmRelease $1/$2 watch ended before observed Ready" >&2
exit 1
