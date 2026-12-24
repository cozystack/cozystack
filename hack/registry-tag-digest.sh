#!/bin/sh
# Prints the digest <repo>:<tag> names in its registry, or nothing when the
# registry does not have the tag. Any other answer fails, so a build that
# pushes a tag only when it is new never reads an outage or a missing login as
# "not pushed yet" and pushes the tag again.
set -eu
ref="${1:?usage: registry-tag-digest.sh <repo>:<tag>}"
docker buildx version >/dev/null
err="$(mktemp)"
if manifest="$(docker buildx imagetools inspect --format '{{json .Manifest}}' "$ref" 2>"$err")"; then
  rm -f "$err"
  digest="$(printf '%s' "$manifest" | jq -r '.digest // empty')"
  printf '%s\n' "$digest" | grep -Eqx 'sha256:[0-9a-f]{64}' || { echo "$ref: no sha256 digest in the registry's answer" >&2; exit 1; }
  printf '%s\n' "$digest"
  exit 0
fi
if grep -qE ': not found$|manifest unknown' "$err"; then
  rm -f "$err"
  exit 0
fi
echo "cannot read $ref: $(tr '\n' ' ' <"$err")" >&2
rm -f "$err"
exit 1
