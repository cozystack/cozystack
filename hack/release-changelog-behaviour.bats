#!/usr/bin/env bats
# EXECUTES the release-changelog logic instead of asserting about its YAML.
#
# Its companion, hack/release-changelog-contract.bats, greps the workflow files.
# That catches a rename or a deleted `if:`, and nothing else: it cannot tell
# whether the shell inside a `run:` block does what the step name claims, and it
# stays green while the logic underneath is wrong. Everything here runs for real
# against throwaway git repositories and asserts on outcomes.
#
# What is genuinely covered:
#
#   * The generation outcome gate, including drafts left by failed reviews.
#   * The github-script steps that set a release body, finalize's and
#     update-releasenotes', taken verbatim from the workflows and run under node
#     against fixture trees.
#   * The GitHub Actions `needs` + `if:` semantics the whole non-blocking design
#     rests on, run under `act` when Docker is available (see
#     hack/testdata/needs-semantics.yaml).
#
# Still NOT covered, and worth saying plainly:
#
#   * The AI generation step. Unobservable without Copilot and a paid run.
#   * The real GitHub API calls — gh pr create/edit, updateRelease. Only their
#     surrounding shell is exercised.
#   * That the sparse tooling checkout resolves on GitHub's runners. actions/
#     checkout is not runnable here; the contract suite pins its presence.
#
# Test-level EXIT traps replace Bats' own handler and hide failing TAP results.
# Cleanup follows aborting assertions; see docs/agents/e2e-testing.md.

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
PARSE_RC="$REPO_ROOT/hack/parse-rc-tag.sh"
PROMOTE="$REPO_ROOT/.github/workflows/promote-rc.yaml"
FINALIZE="$REPO_ROOT/.github/workflows/pull-requests-release.yaml"
SYNC="$REPO_ROOT/.github/workflows/update-releasenotes.yaml"

# Body of a top-level workflow job, so an assertion about one job cannot be
# satisfied — or broken — by an unrelated one. Same shape as the contract suite's.
job_block() {
  awk -v job="  $1:" '
    $0 == job { inside = 1; next }
    /^  [a-z0-9_-]+:$/ { inside = 0 }
    inside' "$2"
}

# One named step, for pins about a specific script rather than about a job. The
# parse job is ~180 lines, most of them the e2e gate, so a job-scoped negative
# pin still fires on string handling that has nothing to do with tag policy.
step_block() {
  awk -v name="      - name: $1" '
    $0 == name { inside = 1; next }
    /^      - name: / { inside = 0 }
    inside' "$2"
}

# Executable lines only: a YAML comment mentioning the pinned pattern must not
# satisfy — or break — a pin. Same helper the contract suite uses.
code_lines() {
  local rc=0
  grep -v '^[[:space:]]*#' || rc=$?
  [ "$rc" -le 1 ]
}

write_changelog() {
  dest="$1"; version="$2"
  mkdir -p "$(dirname "$dest")"
  cat > "$dest" <<EOF
<!--
https://github.com/cozystack/cozystack/releases/tag/v${version}
-->

# v${version} (2026-07-22)

Fixture changelog.

## Fixes

* **Something**: description ([**@someone**](https://github.com/someone) in #1).

**Full Changelog**: https://github.com/cozystack/cozystack/compare/v1.0.0...v${version}
EOF
}

# Exactly <count> copies of <string> and no newline; awk passes the bytes of a
# multi-byte <string> through untouched.
repeat() {
  awk -v s="$1" -v n="$2" 'BEGIN { for (i = 0; i < n; i++) printf "%s", s }'
}

# node runs the workflows' github-script, so it is required, not optional: a
# test that passes without it has run nothing. The unit lane's runner has it,
# which hack/pr-labeler-contract.bats already depends on.
need_node() {
  command -v node >/dev/null 2>&1 && return 0
  echo "node is required to run the workflows' github-script steps" >&2
  return 1
}

# Runs one github-script step under node with its script exactly as the
# workflow carries it, from <tree> as the working directory; github and core
# are stand-ins. Leaves the step's log in <out>/log, one line per call to GitHub
# or core in <out>/calls (ending in `ok`, or `threw` if the step threw), and
# each body sent with updateRelease in <out>/body.<release_id>.
#
#   run_step <workflow> <job> <step> <tree> <releases.json> <out> [<tag>]
run_step() {
  mkdir -p "$6"
  JOB="$2" STEP="$3" yq '.jobs[strenv(JOB)].steps[] | select(.name == strenv(STEP)) | .with.script' "$1" > "$6/script.js"
  [ -s "$6/script.js" ] || { echo "no script for step '$3' in $1" >&2; return 1; }
  cat > "$6/harness.js" <<'JS'
const fs = require('fs');
const path = require('path');
const [scriptFile, releasesFile, outDir] = process.argv.slice(2);
let script = fs.readFileSync(scriptFile, 'utf8');
if (process.env.TAG) script = script.split('${{ steps.get_tag.outputs.tag }}').join(process.env.TAG);
if (script.includes('${{')) throw new Error('an expression in the script was left unsubstituted');
const releases = JSON.parse(fs.readFileSync(releasesFile, 'utf8'));
const calls = [];
const github = { rest: { repos: {
  listReleases: async () => ({ data: releases }),
  updateRelease: async (p) => {
    const keys = Object.keys(p).filter((k) => !['owner', 'repo', 'release_id', 'body'].includes(k)).sort();
    calls.push(['updateRelease', p.release_id, ...keys.map((k) => `${k}=${p[k]}`), ...('body' in p ? ['body'] : [])].join(' '));
    if ('body' in p) fs.writeFileSync(path.join(outDir, `body.${p.release_id}`), p.body);
    return { data: { ...releases.find((r) => r.id === p.release_id), ...p } };
  },
} } };
const context = { repo: { owner: 'cozystack', repo: 'cozystack' } };
const core = {
  setOutput: (k, v) => calls.push(`setOutput ${k}=${v}`),
  setFailed: (m) => calls.push(`setFailed ${m}`),
};
const AsyncFunction = Object.getPrototypeOf(async function () {}).constructor;
new AsyncFunction('require', 'github', 'context', 'core', script)(require, github, context, core)
  .then(() => 'ok', (e) => `threw ${e.message}`)
  .then((result) => fs.writeFileSync(path.join(outDir, 'calls'), calls.concat(result).join('\n') + '\n'));
JS
  ( cd "$4" && TAG="${7:-}" node "$6/harness.js" "$6/script.js" "$5" "$6" > "$6/log" 2>&1 ) || {
    echo "node failed for step '$3':" >&2; sed 's/^/    /' "$6/log" >&2; return 1; }
  [ -s "$6/calls" ] || { echo "step '$3' recorded nothing" >&2; return 1; }
}

# finalize decides in Resolve draft release and publishes in Publish draft
# release, which gets the decision as step outputs wired to env in the workflow.
# Runs both and reads that wiring from the workflow itself, so a renamed output
# or env key fails here instead of publishing with an empty release id. The
# publish step's calls and log land in <out>, the resolve step's in <out>.resolve.
#
#   run_publish <tree> <releases.json> <out> <tag>
run_publish() {
  run_step "$FINALIZE" finalize 'Resolve draft release' "$1" "$2" "$3.resolve" "$4" || return 1
  [ "$(tail -n 1 "$3.resolve/calls")" = ok ] || {
    echo "Resolve draft release did not finish:" >&2
    sed 's/^/  /' "$3.resolve/calls" "$3.resolve/log" >&2; return 1; }
  wiring="$(yq '.jobs.finalize.steps[] | select(.name == "Publish draft release") | .env | to_entries | .[] | .key + " " + .value' "$FINALIZE")"
  [ -n "$wiring" ] || { echo "Publish draft release is wired to no env" >&2; return 1; }
  exports=""
  while read -r key expr; do
    name="$(printf '%s' "$expr" | sed -n 's/^\${{ steps\.resolve\.outputs\.\([a-z_]*\) }}$/\1/p')"
    [ -n "$name" ] || { echo "$key is not wired to a Resolve draft release output: $expr" >&2; return 1; }
    exports="$exports export $key='$(sed -n "s/^setOutput $name=//p" "$3.resolve/calls")';"
  done <<EOF
$wiring
EOF
  ( eval "$exports"; run_step "$FINALIZE" finalize 'Publish draft release' "$1" "$2" "$3" "$4" )
}

# The body finalize publishes for v1.7.0 in place of one over 100000 bytes.
LINK_V170='The release notes for v1.7.0 are too long for a GitHub release description; the full changelog is [docs/changelogs/v1.7.0.md](https://github.com/cozystack/cozystack/blob/v1.7.0/docs/changelogs/v1.7.0.md).'

# The rc-tag parser is shared by changelog-rc.yaml and mirrored inline by the
# reusable changelog-generate.yaml. It must REJECT whitespace outright, not strip
# it: a stripped 'v1. 6.0-rc.2' silently becomes a different tag, and a caller
# keying its concurrency lane on the raw input would race two spellings of the
# same tag to push the same staging branch. Execute it on the adversarial inputs
# from the review directly.
@test "parse-rc-tag: accepts a canonical rc tag and rejects whitespace / malformed ones" {
  [ -x "$PARSE_RC" ] || { echo "hack/parse-rc-tag.sh missing or not executable" >&2; exit 1; }

  # Canonical tag: exactly the three reconstructed key=value lines.
  out="$("$PARSE_RC" v1.6.0-rc.2)" || { echo "parse-rc-tag rejected a valid rc tag" >&2; exit 1; }
  want="rc_tag=v1.6.0-rc.2
stable_version=1.6.0
rc_branch=release-1.6.0-rc.2"
  [ "$out" = "$want" ] || {
    echo "parse-rc-tag output is wrong for v1.6.0-rc.2." >&2
    echo "want:" >&2; printf '%s\n' "$want" | sed 's/^/  /' >&2
    echo "got:"  >&2; printf '%s\n' "$out"  | sed 's/^/  /' >&2
    exit 1
  }

  # Every adversarial input must be REJECTED (exit non-zero) AND write nothing to
  # stdout, so a caller's `>> "$GITHUB_OUTPUT"` never gets a stray line from a
  # partially-accepted parse.
  tab="$(printf '\t')"
  for bad in \
    'v1. 6.0-rc.2' \
    ' v1.6.0-rc.2' \
    'v1.6.0-rc.2 ' \
    "v1.6.0-rc.2${tab}" \
    'v1.6.0' \
    'v1.6.0-rc' \
    '1.6.0-rc.2' \
    'v1.6.0-rc.2x' \
    ''; do
    if o="$("$PARSE_RC" "$bad" 2>/dev/null)"; then
      echo "parse-rc-tag ACCEPTED an invalid input: '$bad'" >&2
      exit 1
    fi
    [ -z "$o" ] || {
      echo "parse-rc-tag rejected '$bad' but still wrote to stdout: '$o'" >&2
      exit 1
    }
  done
}

@test "a failed generation cannot publish a draft that passes structural validation" {
  export STABLE_VERSION=1.8.1
  export CHANGELOG_TOOLS="$BATS_TEST_TMPDIR"
  export GITHUB_OUTPUT="$BATS_TEST_TMPDIR/output"
  mkdir -p "$CHANGELOG_TOOLS/hack"
  printf '%s\n' '#!/bin/sh' 'exit 0' > "$CHANGELOG_TOOLS/hack/validate-changelog.sh"
  chmod +x "$CHANGELOG_TOOLS/hack/validate-changelog.sh"
  step="$(yq -r '.jobs.changelog.steps[] | select(.id == "changelog_status") | .run' "$REPO_ROOT/.github/workflows/changelog-generate.yaml")"
  for pair in failure:false cancelled:false success:true skipped:true; do
    : > "$GITHUB_OUTPUT"
    GENERATION_OUTCOME="${pair%:*}" bash -eu -c "$step"
    [ "$(cat "$GITHUB_OUTPUT")" = "present=${pair#*:}" ] || {
      echo "${pair%:*} reported $(cat "$GITHUB_OUTPUT")" >&2
      exit 1
    }
  done
}

# promote-rc.yaml's rc-tag parse is github-script (JS), so mirror its exact policy
# under node and run the adversarial inputs from the review through it: whitespace
# is REJECTED, never trimmed-and-accepted. The greps keep the mirror honest.
@test "promote-rc parse: rejects whitespace-bearing rc tags (mirrors the workflow's github-script)" {
  command -v node >/dev/null || { echo "node unavailable; skipping"; return 0; }
  tmp="$(mktemp -d)"

  cat > "$tmp/parse.js" <<'JS'
function parse(rc) {
  if (/\s/.test(rc)) return 'reject:whitespace';
  const m = rc.match(/^v(\d+)\.(\d+)\.(\d+)-rc\.(\d+)$/);
  if (!m) return 'reject:format';
  return 'accept:' + m[1] + '.' + m[2] + '.' + m[3];
}
const lines = process.argv.slice(2).map((a) => a + '=' + parse(a));
require('fs').writeFileSync(1, lines.join('\n') + '\n');
JS

  tab="$(printf '\t')"
  node "$tmp/parse.js" \
    'v1.6.0-rc.2' \
    ' v1.6.0-rc.2' \
    'v1.6.0-rc.2 ' \
    "v1.6.0-rc.2${tab}" \
    'v1. 6.0-rc.2' \
    'v1.6.0' > "$tmp/out.txt" 2>"$tmp/err.txt" || { echo "node failed:" >&2; cat "$tmp/err.txt" >&2; exit 1; }

  want="v1.6.0-rc.2=accept:1.6.0
 v1.6.0-rc.2=reject:whitespace
v1.6.0-rc.2 =reject:whitespace
v1.6.0-rc.2${tab}=reject:whitespace
v1. 6.0-rc.2=reject:whitespace
v1.6.0=reject:format"
  got="$(cat "$tmp/out.txt")"
  [ "$got" = "$want" ] || {
    echo "promote parse policy mismatch." >&2
    echo "want:" >&2; printf '%s\n' "$want" | sed 's/^/  /' >&2
    echo "got:"  >&2; printf '%s\n' "$got"  | sed 's/^/  /' >&2
    exit 1
  }

  # The mirror must match what promote-rc.yaml actually does: reject whitespace,
  # and NOT trim-and-accept. Scoped to the parse STEP, not the parse job: the job
  # also holds the e2e gate's github-script, whose own string handling would
  # otherwise trip a negative pin about tag policy.
  parse_step="$(step_block 'Parse and validate rc tag' "$PROMOTE")"
  [ -n "$parse_step" ] || { echo "promote-rc.yaml has no 'Parse and validate rc tag' step." >&2; exit 1; }
  printf '%s\n' "$parse_step" | code_lines | grep -qF '/\s/.test(rc)' || {
    echo "promote-rc.yaml's parse no longer rejects whitespace with /\\s/.test(rc)." >&2; exit 1; }
  printf '%s\n' "$parse_step" | code_lines | grep -qF '.trim()' && {
    echo "promote-rc.yaml's parse still trims the rc tag; policy diverges from the changelog job." >&2; exit 1; }
  rm -rf "$tmp"
  return 0
}

# finalize's Resolve and Publish draft release steps, run as the workflow carries
# them, one merge-commit tree per case. Whatever the tree holds, the release is
# published: with the release notes, else the changelog, else the draft's own
# body, and with a link in place of anything over 100000 bytes, since the tags
# already exist and a body GitHub refuses would strand the release.
@test "finalize: publishes the release notes, else the changelog, and a link over 100000 bytes" {
  need_node
  tmp="$(mktemp -d)"
  cat > "$tmp/releases.json" <<'EOF'
[
  {"id": 1, "draft": true, "prerelease": false, "tag_name": "v1.7.0", "name": "v1.7.0", "body": "Promoted from v1.7.0-rc.3."},
  {"id": 2, "draft": false, "prerelease": false, "tag_name": "v1.6.5", "name": "v1.6.5", "body": "v1.6.5"}
]
EOF
  notes=docs/releasenotes/v1.7.0.md
  cl=docs/changelogs/v1.7.0.md
  for c in notes blanknotes changelog neither blank at over multibyte overnotes; do
    mkdir -p "$tmp/$c/docs/releasenotes" "$tmp/$c/docs/changelogs"
  done
  printf '# Cozystack v1.7.0\n\nThe highlights.\n' > "$tmp/notes/$notes"
  printf ' \n\t\n' > "$tmp/blanknotes/$notes"
  printf '   \n\n \n' > "$tmp/blank/$cl"
  for c in notes blanknotes changelog; do write_changelog "$tmp/$c/$cl" 1.7.0; done
  repeat a 100000 > "$tmp/at/$cl"
  repeat a 100001 > "$tmp/over/$cl"
  # 40000 characters, 120000 bytes: the limit is in bytes.
  repeat '€' 40000 > "$tmp/multibyte/$cl"
  repeat a 100001 > "$tmp/overnotes/$notes"
  write_changelog "$tmp/overnotes/$cl" 1.7.0

  for spec in notes:$notes blanknotes:$cl changelog:$cl at:$cl over:link multibyte:link overnotes:link neither:none blank:none; do
    c="${spec%%:*}"; want="${spec#*:}"
    run_publish "$tmp/$c" "$tmp/releases.json" "$tmp/out.$c" v1.7.0
    with_body=' body'
    [ "$want" != none ] || with_body=''
    expected="$(printf 'ok\nupdateRelease 1 draft=false make_latest=true prerelease=false%s\n' "$with_body")"
    [ "$(sort "$tmp/out.$c/calls")" = "$expected" ] || {
      echo "$c: finalize did something other than publishing v1.7.0:" >&2
      sed 's/^/  /' "$tmp/out.$c/calls" "$tmp/out.$c/log" >&2; exit 1; }
    case "$want" in
      none)
        grep -q '^::warning::' "$tmp/out.$c/log" || {
          echo "$c: the draft's body was kept without a ::warning::" >&2; exit 1; } ;;
      link)
        [ "$(cat "$tmp/out.$c/body.1")" = "$LINK_V170" ] || {
          echo "$c: the body over 100000 bytes was not replaced by the link:" >&2
          head -c 300 "$tmp/out.$c/body.1" >&2; exit 1; }
        grep -q '^::warning::.* bytes, over MAX_BODY_BYTES' "$tmp/out.$c/log" || {
          echo "$c: the link was published without a ::warning::" >&2; exit 1; } ;;
      *)
        cmp -s "$tmp/out.$c/body.1" "$tmp/$c/$want" || {
          echo "$c: the body is not $want byte for byte" >&2; exit 1; }
        grep -qF "Release body from $want ($(wc -c < "$tmp/$c/$want") bytes)" "$tmp/out.$c/log" || {
          echo "$c: the log does not give the body's source and byte length:" >&2
          sed 's/^/  /' "$tmp/out.$c/log" >&2; exit 1; } ;;
    esac
  done
  rm -rf "$tmp"
}

# The draft lookup is the first thing finalize does after the tags exist, and it
# runs before the retag, so a release with no draft stops the job while no stable
# image name has been written.
@test "finalize: a missing draft fails in Resolve draft release, before anything is published" {
  need_node
  tmp="$(mktemp -d)"
  printf '[{"id": 2, "draft": false, "prerelease": false, "tag_name": "v1.6.5", "name": "v1.6.5", "body": "v1.6.5"}]\n' > "$tmp/releases.json"
  mkdir -p "$tmp/tree"
  run_step "$FINALIZE" finalize 'Resolve draft release' "$tmp/tree" "$tmp/releases.json" "$tmp/out" v1.7.0
  grep -qF 'threw Draft release for v1.7.0 not found' "$tmp/out/calls" || {
    echo "a missing draft did not stop Resolve draft release:" >&2
    sed 's/^/  /' "$tmp/out/calls" "$tmp/out/log" >&2; exit 1; }
  if grep -q '^updateRelease' "$tmp/out/calls"; then
    echo "Resolve draft release wrote to a release it could not resolve" >&2; exit 1
  fi
  rm -rf "$tmp"
}

# An older patch cut after a newer minor must not take `latest`: it is published
# without it, and the newest release is asserted as latest again.
@test "finalize: an older patch is published without latest and the newest release keeps it" {
  need_node
  tmp="$(mktemp -d)"
  cat > "$tmp/releases.json" <<'EOF'
[
  {"id": 5, "draft": true, "prerelease": false, "tag_name": "v1.6.6", "name": "v1.6.6", "body": "draft"},
  {"id": 3, "draft": false, "prerelease": false, "tag_name": "v1.7.0", "name": "v1.7.0", "body": "v1.7.0"},
  {"id": 2, "draft": false, "prerelease": false, "tag_name": "v1.6.5", "name": "v1.6.5", "body": "v1.6.5"}
]
EOF
  mkdir -p "$tmp/tree/docs/changelogs"
  write_changelog "$tmp/tree/docs/changelogs/v1.6.6.md" 1.6.6
  run_publish "$tmp/tree" "$tmp/releases.json" "$tmp/out" v1.6.6
  want="ok
updateRelease 3 make_latest=true
updateRelease 5 draft=false make_latest=false prerelease=false body"
  [ "$(sort "$tmp/out/calls")" = "$want" ] || {
    echo "an older patch did not leave latest with v1.7.0:" >&2
    sed 's/^/  /' "$tmp/out/calls" "$tmp/out/log" >&2; exit 1; }
  grep -qx 'setOutput make_latest=false' "$tmp/out.resolve/calls" || {
    echo "Resolve draft release did not decide make_latest=false for an older patch" >&2; exit 1; }
  rm -rf "$tmp"
}

# A tag deleted and pushed again orphans its draft: GitHub renames the draft's
# tag_name to untagged-<hash> and keeps its name. Resolve repairs the tag before
# any registry write, and Publish undrafts the release Resolve settled on, not
# one it looks up again. A draft that shares only the name, because it belongs
# to another tag, is never taken over.
@test "finalize: an orphaned draft is repaired in Resolve and published by its id, another tag's draft is not taken" {
  need_node
  tmp="$(mktemp -d)"
  cat > "$tmp/releases.json" <<'EOF'
[
  {"id": 7, "draft": true, "prerelease": false, "tag_name": "untagged-0123456789abcdef", "name": "v1.7.0", "body": "draft"},
  {"id": 2, "draft": false, "prerelease": false, "tag_name": "v1.6.5", "name": "v1.6.5", "body": "v1.6.5"}
]
EOF
  mkdir -p "$tmp/tree/docs/changelogs"
  write_changelog "$tmp/tree/docs/changelogs/v1.7.0.md" 1.7.0
  run_publish "$tmp/tree" "$tmp/releases.json" "$tmp/out" v1.7.0
  grep -qx 'updateRelease 7 tag_name=v1.7.0' "$tmp/out.resolve/calls" || {
    echo "Resolve draft release did not repair the orphaned draft's tag:" >&2
    sed 's/^/  /' "$tmp/out.resolve/calls" >&2; exit 1; }
  grep -qx 'setOutput draft_id=7' "$tmp/out.resolve/calls" || {
    echo "Resolve draft release did not hand the repaired draft to Publish draft release" >&2; exit 1; }
  want="ok
updateRelease 7 draft=false make_latest=true prerelease=false body"
  [ "$(sort "$tmp/out/calls")" = "$want" ] || {
    echo "the repaired draft is not the release that was published:" >&2
    sed 's/^/  /' "$tmp/out/calls" "$tmp/out/log" >&2; exit 1; }

  printf '[{"id": 8, "draft": true, "prerelease": true, "tag_name": "v1.7.0-rc.2", "name": "v1.7.0", "body": "draft"}]\n' > "$tmp/other.json"
  run_step "$FINALIZE" finalize 'Resolve draft release' "$tmp/tree" "$tmp/other.json" "$tmp/out.other" v1.7.0
  grep -qF 'threw Draft release for v1.7.0 not found' "$tmp/out.other/calls" || {
    echo "a draft of another tag was taken for v1.7.0:" >&2
    sed 's/^/  /' "$tmp/out.other/calls" >&2; exit 1; }
  if grep -q '^updateRelease' "$tmp/out.other/calls"; then
    echo "Resolve draft release edited the draft of another tag" >&2; exit 1
  fi
  rm -rf "$tmp"
}

# A release with no release notes publishes exactly what finalize published
# before they existed. Every shipped changelog is a fixture; one over 100000
# bytes, which GitHub may refuse, publishes the link instead.
@test "finalize: without release notes a shipped changelog is published byte for byte, or as the link over 100000 bytes" {
  need_node
  tmp="$(mktemp -d)"
  checked=0
  verbatim=0
  for f in "$REPO_ROOT"/docs/changelogs/v*.md; do
    [ -f "$f" ] || continue
    tag="$(basename "$f" .md)"
    mkdir -p "$tmp/$tag/docs/changelogs"
    cp "$f" "$tmp/$tag/docs/changelogs/"
    printf '[{"id": 1, "draft": true, "prerelease": false, "tag_name": "%s", "name": "%s", "body": "draft"}]\n' "$tag" "$tag" > "$tmp/$tag.json"
    run_publish "$tmp/$tag" "$tmp/$tag.json" "$tmp/out.$tag" "$tag"
    # The prerelease flag reaches Publish as an output of Resolve, so it is
    # asserted here, on every shipped tag, rather than assumed from the body.
    case "$tag" in
      *-*) flags='make_latest=false prerelease=true' ;;
      *)   flags='make_latest=true prerelease=false' ;;
    esac
    grep -qxF "updateRelease 1 draft=false $flags body" "$tmp/out.$tag/calls" || {
      echo "$tag: published with the wrong flags, want $flags:" >&2
      sed 's/^/  /' "$tmp/out.$tag/calls" >&2; exit 1; }
    if [ "$(wc -c < "$f")" -le 100000 ]; then
      cmp -s "$tmp/out.$tag/body.1" "$f" || { echo "$tag: not published byte for byte" >&2; exit 1; }
      verbatim=$((verbatim + 1))
    else
      grep -qF "/blob/$tag/docs/changelogs/$tag.md)." "$tmp/out.$tag/body.1" || {
        echo "$tag: over 100000 bytes but not published as the link" >&2; exit 1; }
    fi
    checked=$((checked + 1))
  done
  [ "$checked" -ge 10 ] && [ "$verbatim" -ge 10 ] || {
    echo "$checked changelog(s) checked, $verbatim verbatim; the glob broke and this verifies nothing." >&2; exit 1; }
  rm -rf "$tmp"
}

# update-releasenotes' sync step, run as the workflow carries it over one main
# checkout. It makes finalize's choice of file, but a body over 100000 bytes is
# never synced, not even as the link: the tags.yaml backstop ports a changelog
# to main without its release notes, and it would replace the body finalize
# published.
@test "update-releasenotes: syncs the release notes, else the changelog, and never a body over 100000 bytes" {
  need_node
  tmp="$(mktemp -d)"
  m="$tmp/main"
  mkdir -p "$m/docs/releasenotes" "$m/docs/changelogs"
  printf '# v1.0.1\n\nThe highlights.\n' > "$m/docs/releasenotes/v1.0.1.md"
  printf ' \n' > "$m/docs/releasenotes/v1.0.2.md"
  for v in 1 2 3 8 9; do write_changelog "$m/docs/changelogs/v1.0.$v.md" "1.0.$v"; done
  repeat a 100001 > "$m/docs/changelogs/v1.0.5.md"
  repeat '€' 40000 > "$m/docs/changelogs/v1.0.6.md"
  repeat a 100000 > "$m/docs/changelogs/v1.0.7.md"
  repeat a 100001 > "$m/docs/releasenotes/v1.0.9.md"
  UP_TO_DATE="$(cat "$m/docs/changelogs/v1.0.8.md")" node -e '
    const r = (v, body) => ({ id: v, draft: false, prerelease: false, tag_name: `v1.0.${v}`, name: `v1.0.${v}`, body });
    process.stdout.write(JSON.stringify([1, 2, 3, 4, 5, 6, 7, 9].map((v) => r(v, "old body")).concat(r(8, process.env.UP_TO_DATE))));' > "$tmp/releases.json"

  run_step "$SYNC" update-releasenotes 'Update release notes from changelogs' "$m" "$tmp/releases.json" "$tmp/out"
  want="updateRelease 1 body
updateRelease 2 body
updateRelease 3 body
updateRelease 7 body
ok"
  [ "$(cat "$tmp/out/calls")" = "$want" ] || {
    echo "The sync updated other releases than v1.0.1, v1.0.2, v1.0.3 and v1.0.7:" >&2
    sed 's/^/  /' "$tmp/out/calls" "$tmp/out/log" >&2; exit 1; }
  for pair in 1:releasenotes 2:changelogs 3:changelogs 7:changelogs; do
    v="${pair%%:*}"
    cmp -s "$tmp/out/body.$v" "$m/docs/${pair#*:}/v1.0.$v.md" || {
      echo "v1.0.$v was not synced with docs/${pair#*:}/v1.0.$v.md" >&2; exit 1; }
  done
  for v in 5 6 9; do
    grep -q "^::warning::.*over MAX_BODY_BYTES.*leaving the body of release v1.0.$v as it is" "$tmp/out/log" || {
      echo "v1.0.$v, over 100000 bytes, was left alone without a ::warning:: naming it" >&2; exit 1; }
  done
  rm -rf "$tmp"
}

# The one assumption no amount of YAML reading can settle: that GitHub really
# runs a job whose `needs` includes a FAILED job, when its `if:` gates only on a
# different, successful one. The entire non-blocking design rests on it. `act`
# executes the fixture workflow for real and the assertions below read its output.
#
# Docker-gated: no Docker, no verdict — and the test says so rather than passing
# quietly, because a silent skip here is indistinguishable from a green result on
# the one thing that most needs proving.
@test "act: open-pr runs when the changelog job fails, and failed-job outputs are empty" {
  if ! command -v act >/dev/null || ! docker info >/dev/null 2>&1; then
    echo "act or Docker unavailable — GitHub needs/if semantics NOT verified in this run." >&2
    return 0
  fi

  fixture="$REPO_ROOT/hack/testdata/needs-semantics.yaml"
  [ -f "$fixture" ] || { echo "missing fixture $fixture" >&2; exit 1; }

  image="debian:stable-slim"
  docker image inspect "$image" >/dev/null 2>&1 || {
    echo "$image not present locally and pulling is disabled — semantics NOT verified." >&2
    return 0
  }

  out="$(cd "$REPO_ROOT" && act push -W "$fixture" -P "ubuntu-latest=$image" --pull=false 2>&1 || true)"

  printf '%s\n' "$out" | grep -q 'OPEN_PR_RAN=yes' || {
    echo "open-pr did NOT run after the changelog job failed. The non-blocking" >&2
    echo "guarantee does not hold: a Copilot or npm outage would leave a pushed" >&2
    echo "staging branch and a drafted release with no promote PR." >&2
    printf '%s\n' "$out" | tail -40 >&2
    exit 1
  }

  printf '%s\n' "$out" | grep -q 'changelog_result=failure' || {
    echo "The fixture's changelog job did not actually fail; the test proved nothing." >&2
    exit 1
  }

  # Outputs of a failed job come back empty. This is WHY open-pr re-establishes
  # changelog presence from disk instead of trusting needs.changelog.outputs.
  printf '%s\n' "$out" | grep -q 'changelog_present=\[\]' || {
    echo "A failed job's outputs were expected to be empty. If they now propagate," >&2
    echo "the on-disk re-check in open-pr may be masking a simpler design." >&2
    exit 1
  }

  # And a successful job's outputs must still reach the dependent job.
  printf '%s\n' "$out" | grep -q 'stable_version=\[1.6.0\]' || {
    echo "promote's outputs did not reach open-pr; open-pr could not target the" >&2
    echo "right branch or version." >&2
    exit 1
  }
}
