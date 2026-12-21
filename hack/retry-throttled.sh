#!/usr/bin/env bash
# Run a command, and run it again when it failed on a registry request-rate
# throttle. OCIR answers a tenancy going over its request rate with
# "toomanyrequests: Tenant rate limit exceeded" or a bare "429 Too Many
# Requests" on a blob HEAD, and buildx fails the whole image on either; the
# throttle clears within seconds, while the build it fails takes hours to rerun.
# The match is the one hack/stitch-multiarch.sh and hack/verify-multiarch.sh
# retry skopeo on, minus 5xx, which BuildKit already retries: case-blind,
# since a client may print the spec's TOOMANYREQUESTS code as it is.
#
# Only a failed attempt whose output carries one of those is retried. Any other
# failure is returned at once, so a broken build fails as fast as before. A
# failure that merely coincides with a throttled cache export, which buildx
# ignores, is retried too and fails again; that costs the delays, not a wrong
# result.
#
# Usage: hack/retry-throttled.sh <command> [args...]
# Output of every attempt goes to stdout, stderr merged into it.
#
# RETRY_THROTTLED_DELAYS  seconds before each retry (default "30 60 120"); the
#                         count is the number of retries
# RETRY_THROTTLED_SLEEP   command that sleeps (default "sleep"); tests stub it
set -uo pipefail

if [ "$#" -eq 0 ]; then
  echo "usage: retry-throttled.sh <command> [args...]" >&2
  exit 2
fi

read -r -d '' -a delays <<< "${RETRY_THROTTLED_DELAYS:-30 60 120}" || true
for d in "${delays[@]}"; do
  if ! [[ "$d" =~ ^[1-9][0-9]*$ ]]; then
    echo "retry-throttled: RETRY_THROTTLED_DELAYS must be positive whole seconds, got '$d'" >&2
    exit 2
  fi
done
sleep_cmd="${RETRY_THROTTLED_SLEEP:-sleep}"
throttled='toomanyrequests|too many requests|status:? 429|status code 429'

log="$(mktemp)" || exit 2
trap 'rm -f "$log"' EXIT

attempt=0
while :; do
  attempt=$((attempt + 1))
  "$@" 2>&1 | tee "$log"
  rc=${PIPESTATUS[0]}
  [ "$rc" -eq 0 ] && exit 0
  if [ "$attempt" -gt "${#delays[@]}" ] || ! grep -qiE "$throttled" "$log"; then
    exit "$rc"
  fi
  # Up to half the delay again, so parallel units throttled at the same moment
  # do not all come back at the same moment.
  base=${delays[$((attempt - 1))]}
  wait=$((base + RANDOM % (base / 2 + 1)))
  echo "retry-throttled: attempt $attempt of $* was throttled (exit $rc); retrying in ${wait}s" >&2
  # A sleep cut short, by a cancelled job say, ends the retries rather than
  # retrying at once into the throttle.
  $sleep_cmd "$wait" || exit "$rc"
done
