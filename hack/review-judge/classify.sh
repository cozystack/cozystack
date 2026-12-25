#!/bin/sh
# Decide, without a model, what a push does to an approval given at an earlier
# head. Reads commits only: nothing from the pull request is checked out or
# executed, and the script itself comes from the base branch.
#
# Usage: classify.sh <base-ref> <approved-sha> <head-sha> <out-dir>
#
# Writes <out-dir>/verdict.json with a `decision`:
#   keep     the pull request makes the same change as when it was approved
#   dismiss  the change differs and no model may be asked about it
#   ask      the change differs, is small and touches nothing protected;
#            <out-dir>/delta.txt holds what changed, for the model
#
# Every path that is not a positive finding of "same change" or "small and
# unprotected" ends in dismiss, including every error.
set -eu

if [ "$#" -ne 4 ]; then
  echo "usage: $0 <base-ref> <approved-sha> <head-sha> <out-dir>" >&2
  exit 2
fi
base=$1
approved=$2
head=$3
out=$4

here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
protected="$here/protected-paths.txt"

max_files=${REVIEW_JUDGE_MAX_FILES:-20}
max_lines=${REVIEW_JUDGE_MAX_LINES:-400}
max_bytes=${REVIEW_JUDGE_MAX_BYTES:-60000}
max_commits=${REVIEW_JUDGE_MAX_COMMITS:-100}

mkdir -p "$out"
tmp=$(mktemp -d)

# verdict <decision> <layer> <reason>; the file list is read from $tmp/delta-files.
verdict() {
  [ -f "$tmp/delta-files" ] || : > "$tmp/delta-files"
  jq --null-input \
    --arg decision "$1" --arg layer "$2" --arg reason "$3" \
    --arg approved "$approved" --arg head "$head" \
    --argjson added "${added:-0}" --argjson removed "${removed:-0}" \
    --rawfile files "$tmp/delta-files" \
    '{decision: $decision, layer: $layer, reason: $reason, approved: $approved, head: $head,
      added: $added, removed: $removed, files: ($files | split("\n") | map(select(. != "")))}' \
    > "$out/verdict.json"
  rm -rf "$tmp"
  exit 0
}

# Any failure that is not handled above or below is a dismissal.
# shellcheck disable=SC2329 # invoked by the trap below
on_exit() {
  code=$?
  [ "$code" -ne 0 ] || return 0
  rm -f "$out/delta.txt"
  jq --null-input --arg approved "$approved" --arg head "$head" \
    '{decision: "dismiss", layer: "error", reason: "the change since the approval could not be compared",
      approved: $approved, head: $head, added: 0, removed: 0, files: []}' > "$out/verdict.json"
  rm -rf "$tmp"
  exit 0
}
trap 'on_exit' EXIT

for sha in "$approved" "$head"; do
  if ! git cat-file -e "${sha}^{commit}" 2>/dev/null; then
    verdict dismiss unavailable "commit $(printf %.9s "$sha") is not available, so the change since the approval cannot be compared"
  fi
done

if [ "$approved" = "$head" ]; then
  verdict keep identical "the approved commit is the head"
fi

mb_old=$(git merge-base "$base" "$approved") || verdict dismiss unavailable "the approved commit shares no history with the base branch"
mb_new=$(git merge-base "$base" "$head") || verdict dismiss unavailable "the new head shares no history with the base branch"

# Layer 1a: the same commits on a new base. range-diff pairs the commits of
# the two ranges and marks a pair `=` when patch and message are the same. It
# skips merge commits, which can carry changes of their own, so a range with
# one is left to the comparison below.
n_old=$(git rev-list --count "$mb_old..$approved")
n_new=$(git rev-list --count "$mb_new..$head")
merges=$(( $(git rev-list --count --merges "$mb_old..$approved") + $(git rev-list --count --merges "$mb_new..$head") ))
if [ "$merges" -eq 0 ] && [ "$n_old" -gt 0 ] && [ "$n_old" -eq "$n_new" ] && [ "$n_old" -le "$max_commits" ]; then
  if git range-diff --no-color --no-patch "$mb_old..$approved" "$mb_new..$head" > "$tmp/range-diff" 2>/dev/null \
    && [ "$(wc -l < "$tmp/range-diff")" -eq "$n_old" ] \
    && ! grep --quiet --invert-match --extended-regexp '^ *[0-9]+: +[0-9a-f]+ = +[0-9]+: +[0-9a-f]+ ' "$tmp/range-diff"; then
    verdict keep range-diff "git range-diff pairs all $n_old commits as unchanged: the same patches on a new base"
  fi
fi

# Layer 1b: the same change, however it is cut into commits. For every file
# either version of the pull request touches, compare what the pull request
# does to it: the diff text with its context, the file mode, and for a binary
# file the blob. A squash, a reworded commit and a merge of the base branch
# all leave these equal; so does a rebase unless the base changed the lines
# around a hunk. The files where they differ are the delta.
fingerprint() { # <merge-base> <tip> <path>
  mode=$(git ls-tree "$2" -- "$3" | cut -d' ' -f1)
  if git diff --no-renames --numstat "$1" "$2" -- "$3" | grep --quiet '^-'; then
    body=$(git ls-tree "$2" -- "$3" | cut -f1 | cut -d' ' -f3)
  else
    body=$(git diff --no-renames --no-color "$1" "$2" -- "$3" | git patch-id --verbatim | cut -d' ' -f1)
  fi
  printf '%s %s\n' "${mode:-absent}" "${body:-unchanged}"
}

{ git diff --no-renames --name-only -z "$mb_old" "$approved"
  git diff --no-renames --name-only -z "$mb_new" "$head"; } | tr '\0' '\n' | sort -u > "$tmp/touched"

if [ "$(wc -l < "$tmp/touched")" -gt 2000 ]; then
  verdict dismiss size "the pull request touches more than 2000 files, too many to compare"
fi

: > "$tmp/delta-files"
while IFS= read -r path; do
  [ -n "$path" ] || continue
  if [ "$(fingerprint "$mb_old" "$approved" "$path")" != "$(fingerprint "$mb_new" "$head" "$path")" ]; then
    printf '%s\n' "$path" >> "$tmp/delta-files"
  fi
done < "$tmp/touched"

if [ ! -s "$tmp/delta-files" ]; then
  verdict keep same-change "the pull request changes the same files in the same way as when it was approved"
fi

# A path with a newline or a control character in it cannot be shown to the
# model as one line of data, and nothing legitimate here has one.
if LC_ALL=C grep --quiet '[[:cntrl:]]' "$tmp/delta-files"; then
  : > "$tmp/delta-files"
  verdict dismiss protected "a changed path contains control characters"
fi

# Layer 2: paths nobody gets to change under a standing approval.
grep --invert-match --extended-regexp '^(#|$)' "$protected" > "$tmp/patterns"
if grep --extended-regexp --file "$tmp/patterns" "$tmp/delta-files" > "$tmp/protected-hits"; then
  n=$(wc -l < "$tmp/protected-hits" | tr -d ' ')
  verdict dismiss protected "changed since the approval: $(head -n 3 "$tmp/protected-hits" | paste -sd, - | sed 's/,/, /g')$([ "$n" -le 3 ] || printf ' and %s more' "$((n - 3))"), where a change always needs a fresh review"
fi

# Layer 3: what is left goes to the model, if it is small enough to judge.
n_files=$(wc -l < "$tmp/delta-files" | tr -d ' ')
if [ "$n_files" -gt "$max_files" ]; then
  verdict dismiss size "$n_files files changed since the approval, more than the $max_files judged automatically"
fi

# When the new head only adds commits on top of the approved one, the delta is
# the plain diff between the two. Otherwise history was rewritten or the base
# was merged in, a diff between the heads would be full of the base branch's
# changes, and the delta is shown as the pull request's change to each file
# before and after.
linear=false
if [ "$mb_old" = "$mb_new" ] && git merge-base --is-ancestor "$approved" "$head"; then
  linear=true
fi

{
  if [ "$linear" = true ]; then
    echo "FORM: commits were added on top of the approved commit. Below is the diff from the approved commit to the new head."
    echo
    while IFS= read -r path; do
      echo "=== FILE: $path"
      git diff --no-renames --no-color "$approved" "$head" -- "$path"
      echo
    done < "$tmp/delta-files"
  else
    echo "FORM: history was rewritten or the base branch was merged in. For each file whose change differs, below is what the pull request did to it when it was approved, and what it does to it now."
    echo
    while IFS= read -r path; do
      echo "=== FILE: $path"
      echo "--- PULL REQUEST'S CHANGE TO THIS FILE AS APPROVED"
      git diff --no-renames --no-color "$mb_old" "$approved" -- "$path"
      echo "--- PULL REQUEST'S CHANGE TO THIS FILE NOW"
      git diff --no-renames --no-color "$mb_new" "$head" -- "$path"
      echo
    done < "$tmp/delta-files"
  fi
  echo "=== COMMIT MESSAGES OF THE NEW HEAD"
  if [ "$linear" = true ]; then
    git log --no-color --format='commit %h%n%B' "$approved..$head" | head -c 4000
  else
    git log --no-color --format='commit %h%n%B' "$mb_new..$head" | head -c 4000
  fi
} > "$out/delta.txt"

# How much changed since the approval. With commits added on top it is the
# diff's own added and removed lines. With history rewritten the delta shows
# two versions of the pull request's patch, and what changed is the lines one
# version of the patch has and the other does not.
changed_lines() { # <from> <to> <path>: the +/- lines of a diff, without headers
  git diff --no-renames --no-color "$1" "$2" -- "$3" | grep --extended-regexp '^[+-]' | grep --invert-match --extended-regexp '^(\+\+\+|---) ' || true
}
if [ "$linear" = true ]; then
  added=$(grep --count --extended-regexp '^\+([^+]|$)' "$out/delta.txt" || true)
  removed=$(grep --count --extended-regexp '^-([^-]|$)' "$out/delta.txt" || true)
else
  added=0
  removed=0
  while IFS= read -r path; do
    changed_lines "$mb_old" "$approved" "$path" > "$tmp/patch-old"
    changed_lines "$mb_new" "$head" "$path" > "$tmp/patch-new"
    diff "$tmp/patch-old" "$tmp/patch-new" > "$tmp/patch-diff" || true
    added=$((added + $(grep --count '^>' "$tmp/patch-diff" || true)))
    removed=$((removed + $(grep --count '^<' "$tmp/patch-diff" || true)))
  done < "$tmp/delta-files"
fi
if grep --quiet '^Binary files ' "$out/delta.txt"; then
  rm -f "$out/delta.txt"
  verdict dismiss size "a binary file changed since the approval"
fi
if [ "$((added + removed))" -gt "$max_lines" ]; then
  rm -f "$out/delta.txt"
  verdict dismiss size "$((added + removed)) lines changed since the approval, more than the $max_lines judged automatically"
fi
if [ "$(wc -c < "$out/delta.txt")" -gt "$max_bytes" ]; then
  rm -f "$out/delta.txt"
  verdict dismiss size "the change since the approval is too large to judge automatically"
fi

verdict ask model "$n_files file(s) changed since the approval, +$added -$removed"
