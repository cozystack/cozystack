#!/bin/sh
# Overlay current-main image references onto packages a PR did NOT rebuild.
#
# Source of truth: the cozystack-packages:main OCI artifact build-main.yaml
# already publishes (`make build` -> packages/core/installer image-packages does
# `flux push artifact oci://$REGISTRY/cozystack-packages:main --path=packages`).
# That artifact is the ENTIRE current-main packages tree with every image
# reference digest-pinned to the images build-main just pushed.
#
# We walk the shared image-reference file set in that tree and
# overlay the repo's copy when it differs only in image-reference lines. This is
# deliberately driven by the artifact, NOT the per-package build matrix, so it
# covers the WHOLE first-party tree — apps/, system/, core/, AND extra/,
# library/, ... For any file build-main did not rebuild, the artifact copy is
# byte-identical to the committed copy and is skipped; only files carrying a
# rebuilt current-main digest differ and get overlaid. So a fix merged to ANY
# first-party image (e.g. the objectstorage-sidecar ref under extra/seaweedfs)
# takes effect in e2e and the installer artifact, instead of the frozen
# last-release refs committed in the repo (e.g. v1.5.0).
#
# Skipped, except for main's pin of the very disk tag the tree holds bare (see
# bare_pin_of_same_tag):
#   - units the PR itself rebuilt (BUILT_JSON, the plan job's matrix): their
#     pr-<N>-<sha> refs, already applied in finalize, are authoritative.
#   - packages the PR EDITED (TOUCHED, the plan job's changed-package dirs): the
#     PR's committed refs are its intent (e.g. an upstream image bump in a
#     non-build-unit package), so they win over the artifact.
#   - packages/core/talos and packages/core/installer: owned by dedicated jobs
#     (the input-gated build-talos job / the finalize installer build), so their
#     own files are skipped. A successful Talos job also adds its actual
#     output package, packages/extra/bootbox, to BUILT_JSON at the call site,
#     and a successful Kairos worker disk job adds packages/apps/kubernetes-nodes.
#   - vendored charts/ subtrees: upstream chart values we do not build.
#
# Surgical + self-validating: a file is overlaid only when every line that
# differs from the current-main version is image-reference-bearing. The repo's
# committed refs use the release registry (ghcr) while the artifact uses the CI
# registry (OCIR), so refs differ in registry host / tag / digest — and charts
# split those across separate lines (`repository:`, `tag:`, `digest:`, or the
# host alone in kube-ovn's `address:`), not all of which carry '@sha256:'. The
# img_line comment lists the line shapes that count as image-related, and why
# each. A blank line is not a change: `yq -i`, which every `make image` uses to
# stamp the ref, drops one.
# If any OTHER line differs — the PR branched from a
# main whose config for that file differs from the artifact's base — the file is
# left on its committed ref (safe degradation, logged, never fatal), except
# that a bare first-party ref in it, one with no digest, still takes the
# artifact's ref (see replace_bare_refs). CI checks out the pull_request merge
# commit (main + PR), so for an unbuilt file the config matches main as of
# that merge commit. It is fixed when the run starts, so a rerun, or a PR not
# pushed to since, can be older than the artifact and drift on files it never
# touched.
#
# Usage: hack/overlay-main-images.sh <mainpkgs-dir> <built-matrix-json> [touched-pkg-dirs]
#        <mainpkgs-dir>     = extracted cozystack-packages:main tree; its root holds
#                             apps/ system/ core/ extra/ ... (the CONTENTS of
#                             packages/).
#        <built-matrix-json> = JSON array of package dirs the PR rebuilt (skipped).
#        [touched-pkg-dirs]  = whitespace-separated package dirs the PR edited
#                             (no trailing slash); skipped as well.
#        (run from the repo root)
set -eu

MAINPKGS="${1:?usage: overlay-main-images.sh <mainpkgs-dir> <built-matrix-json> [touched-pkg-dirs]}"
MAINPKGS="${MAINPKGS%/}"
BUILT_JSON="${2:-[]}"
# Package dirs the PR itself EDITED (whitespace-separated, no trailing slash).
# Their committed refs ARE the PR's intent — e.g. an upstream image bump in a
# package that is NOT a build unit (keycloak, cert-manager, ingress-nginx, …) —
# so the overlay skips them, bare_pin_of_same_tag aside. Without this, such an
# edit differs from the artifact only on image-reference lines, the drift check
# passes, and the overlay would silently revert the PR's bump (e2e then tests the stale image). The plan
# job derives this from `git diff --name-only` and passes it via env, not from
# untrusted PR input.
TOUCHED="${3:-}"

if [ ! -d "$MAINPKGS" ]; then
  echo "No current-main packages tree at $MAINPKGS — unbuilt packages keep committed refs"
  exit 0
fi

# shellcheck source=hack/lib/image-refs.sh
. "$(dirname "$0")/lib/image-refs.sh"

# Dirs whose files keep their refs, apart from bare_pin_of_same_tag: the two units
# owned by dedicated jobs, every unit the PR rebuilt, and every package the PR
# edited (its committed refs are the PR's intent). Space-wrapped for whole-token
# matching.
skip=" packages/core/talos packages/core/installer $(echo "$BUILT_JSON" | tr -d '[]"' | tr ',' ' ') $TOUCHED "

# A changed line is image-reference-bearing if it carries a full ref (@sha256:),
# is a split ref key (image/repository/registry/tag/digest), a prefixed *Image
# key holding a repository path, an `address:` holding a registry path, or a
# `--…-image=` arg.
#
# The prefixed-key branch exists because a chart that renders several images
# names the extra ones after what they are for — chBackupClientImage,
# rabbitmqBackupClientImage, redisBackupClientImage. Those used to pass only
# through the `@sha256:` branch, so one pinned by tag alone read as a config
# change and cost its WHOLE file the overlay: that is how
# backupstrategy-controller kept serving a release image two months older than
# the tree in every lane that did not rebuild it (#4257).
#
# Two things keep that branch narrow, and neither is the trailing `:`. The
# `[A-Za-z]+` demands a letter BEFORE `image`, which a key that begins with it
# has nothing to put there — that, not the colon, is why `imagePullPolicy:` and
# `imagePullSecrets:` do not match, with the colon or without it. The colon
# earns its place on the other side: it is where the value scan starts, so
# `clientImage: "ghcr.io/…"` stops matching if it goes, which is what the test
# named "a suffixed image key is a ref, not a config change" holds. And the
# value has to contain a `/`, which a repository path always does and an
# operator-settable knob named after an image does not: `vddkImage: ""`
# (core/platform, migration-controller) is configuration the build never
# stamps, and taking it from the artifact in silence is the opposite of what
# this script is for. The exact-key branch keeps no such requirement, because
# `tag:` and `digest:` legitimately hold values with no slash in them.
#
# The address branch is for a chart that keeps its whole registry host in one
# key beside a bare repository: kube-ovn's global.registry.address, which its
# `make image` stamps with the build registry. Read as config, that line costs
# kube-ovn its overlay on every PR that does not rebuild it, and the PR then
# runs the committed digest under the current chart. The value must start
# with `host/`, the host a lowercase DNS name that begins with a letter. A
# registry path does; a bare host, a `scheme://` URL (keycloak's Vault address)
# and an interface address in CIDR notation do not, and the last two carry a
# `/`, so the *Image branch's guard would not be enough here.
img_line='(@sha256:|^[[:space:]]*(- )?(image|repository|registry|tag|digest):|^[[:space:]]*(- )?[A-Za-z]+[Ii]mage:[[:space:]]*"?[^"[:space:]]*/|^[[:space:]]*address:[[:space:]]*[a-z][a-z0-9.-]*/|--[A-Za-z-]*image=)'

# ...and, in an images/*.tag file only, a bare reference: a whole line that is
# one ref with no YAML key around it, which is the entire format of that file
# (hack/lib/image-refs.sh: "a plain file holding one ref"). Every branch above
# needs either a key or an `@sha256:`, and a .tag file carries neither until a
# build stamps it, so an unstamped one is classified as a non-ref change, the
# drift guard keeps the committed ref, and the overlay never replaces the
# placeholder it exists to replace. 17 of the 19 .tag files in the tree pass on
# `@sha256:` alone, which is why this went unnoticed; the exception that proves
# it is packages/extra/seaweedfs/images/seaweedfs-cosi-driver.tag, digest-less
# but third-party, so build-main never rebuilds it, the artifact copy is
# byte-identical and this test is never reached.
#
# Scoped to *.tag because only there is a whole line known to be a reference and
# nothing else. An unkeyed line in a values.yaml is genuinely unclassifiable and
# must keep counting as drift. hack/promote-rewrite-tags.sh carries a second
# match branch for this same shape and for this same reason.
bare_ref_line='^[^[:space:]#][^[:space:]]*/[^[:space:]]+$'

# A drifted file keeps its committed refs. For a ref pinned by digest that is an
# older image which pulls and matches the PR's config, so it is the safe answer.
# A first-party ref with no digest is not: docs/agents/image-refs.md forbids it
# except as the first commit of a new image, whose tag was never pushed, and
# keeping that makes the component fail to pull. The merge commit CI checks out
# is fixed when the run starts, so a PR whose merge commit predates a config
# change to such a file drifts on it, and a new image fails every such PR until
# a release stamps its ref (#5328).
#
# replace_bare_refs <cur> <new> rewrites, in <cur> only, each line whose value is
# a bare first-party ref (ghcr.io/cozystack/cozystack/<name>:<tag>, no digest)
# under an image key, taking the line from <new> that has the same key and
# indentation, an @sha256: digest and the same first-party image, i.e. a path
# ending in /cozystack/<name>. Exactly one such line must exist; two are
# ambiguous, and none means build-main did not stamp it, or the key moved
# (another indentation or parent) or the image was renamed on main since the
# PR's merge commit. Every other line of
# <cur> stays as the PR has it.
#
# The trade-off is deliberate. A bare first-party ref that does exist (an older
# release tag or a moving `latest`, #4264) also takes main's image, so it runs
# with the PR's older config rather than as committed. It is the same component
# built from the tree, and a digest-less ref is not reproducible anyway; the
# alternative is a ref that may not pull at all. Third-party refs are never
# touched: main can bump one alongside its config, and the committed pair is
# the one known to work together. The split shape (`repository:` + `tag:`
# without `digest:`) is not handled, nor is a single-quoted value or one
# followed by a `# comment`; such a line stays as committed, and no package
# writes a bare first-party ref that way today. Prints nothing and fails when
# the file could not be rewritten, so the caller counts it as failed.
#
# Prints the number of lines replaced.
replace_bare_refs() {
  tmp="$1.overlay-bare.$$"
  n=$(awk -v newf="$2" -v out="$tmp" '
    function key_prefix(s) {
      if (match(s, /^[[:space:]]*(- )?([A-Za-z]+[Ii]mage|image):[[:space:]]*/)) return substr(s, 1, RLENGTH)
      return ""
    }
    function ref_value(s, p,   v) {
      v = substr(s, length(p) + 1)
      sub(/[[:space:]]+$/, "", v)
      gsub(/"/, "", v)
      return v
    }
    function image_name(v) {
      sub(/@.*/, "", v)
      sub(/.*\//, "", v)
      sub(/:.*/, "", v)
      return v
    }
    BEGIN {
      while ((getline l < newf) > 0) {
        p = key_prefix(l)
        if (p == "" || index(l, "@sha256:") == 0) continue
        v = ref_value(l, p)
        name = image_name(v)
        if (index(v, "/cozystack/" name ":") == 0) continue
        k = p SUBSEP name
        cnt[k]++
        line[k] = l
      }
      close(newf)
    }
    {
      p = key_prefix($0)
      if (p != "") {
        v = ref_value($0, p)
        if (v ~ /^ghcr\.io\/cozystack\/cozystack\/[^@[:space:]\/]+:[^@[:space:]\/]+$/) {
          k = p SUBSEP image_name(v)
          if (cnt[k] == 1) { print line[k] > out; r++; next }
        }
      }
      print > out
    }
    END { close(out); print r + 0 }
  ' "$1")
  case "$n" in
    ''|*[!0-9]*) rm -f "$tmp"; return 1 ;;
    0) rm -f "$tmp" ;;
    *) mv "$tmp" "$1" || { rm -f "$tmp"; return 1; } ;;
  esac
  echo "$n"
}

skip_file() {
  for _overlay_dir in $skip; do
    case "$1" in "$_overlay_dir"/*) return 0 ;; esac
  done
  return 1
}

# bare_pin_of_same_tag <cur> <new> succeeds when <cur> is an images/*.tag that
# names, without a digest, an image a cluster pulls by tag, and <new> pins that
# image under the same tag. Such a tag names one build, so both name the same
# bytes, and the committed ref may name a registry the tag has not reached yet:
# a new disk tag is in the public registry only from the next nightly or
# release on.
bare_pin_of_same_tag() {
  case "$1" in *.tag) ;; *) return 1 ;; esac
  _overlay_cur=$(cat "$1")
  _overlay_new=$(cat "$2")
  case "$_overlay_new" in *@sha256:*) ;; *) return 1 ;; esac
  image_ref_tag_pulled "${_overlay_cur%:*}" || return 1
  _overlay_new=${_overlay_new%%@*}
  [ "${_overlay_cur##*/}" = "${_overlay_new##*/}" ]
}

ref_only_change() {
  _overlay_pattern="$img_line"
  case "$1" in *.tag) _overlay_pattern="($img_line)|($bare_ref_line)" ;; esac
  if diff "$1" "$2" | sed -n 's/^[<>] //p' \
      | grep -vE '^[[:space:]]*$' | grep -qvE "$_overlay_pattern"; then
    return 1
  fi
}

matching_payload() {
  [ -f "$1" ] && [ -f "$2" ] && gzip --test "$1" &&
    gzip --decompress --stdout "$1" | cmp --silent "$2" -
}

overlaid=0
same=0
bare=0
bare_files=""
skipped=0
drift=0
drift_files=""
failed=0
# A compressed payload and its readable source must not split when any
# reference file in their package has non-reference drift.
for pair in $IMAGE_REF_GZIP_COPIES; do
  archive=${pair%%=*}
  plain=${pair#*=}
  # cut takes -d and -f because BSD cut, the one macOS ships, rejects
  # --delimiter and --fields.
  pkg=$(printf '%s\n' "$plain" | cut -d / -f 1,2)
  skip_file "packages/$plain" && continue
  if [ ! -f "packages/$plain" ] && [ ! -f "packages/$archive" ]; then continue; fi
  if [ ! -f "$MAINPKGS/$plain" ] && [ ! -f "$MAINPKGS/$archive" ]; then
    echo "base artifact predates $plain -> keeping package refs"
    skip="$skip packages/$pkg "
    continue
  fi
  if ! matching_payload "packages/$archive" "packages/$plain"; then
    echo "incomplete or mismatched image payload: $plain / $archive" >&2
    exit 1
  fi
  # A broken base artifact is main's defect, not this pull request's; the
  # committed refs were just checked whole.
  if ! matching_payload "$MAINPKGS/$archive" "$MAINPKGS/$plain"; then
    echo "::warning::base artifact has an incomplete or mismatched $plain / $archive -> keeping package refs"
    skip="$skip packages/$pkg "
    continue
  fi
  for new in $(image_ref_files "$MAINPKGS"); do
    case "${new#"$MAINPKGS"/}" in "$pkg"/*) ;; *) continue ;; esac
    cur="packages/${new#"$MAINPKGS"/}"
    [ -f "$cur" ] || continue
    if ! ref_only_change "$cur" "$new"; then
      echo "drift (non-ref change) in $cur -> keeping package refs together"
      drift=$((drift + 1))
      drift_files="$drift_files $pkg"
      skip="$skip packages/$pkg "
      break
    fi
  done
  skip_file "packages/$plain" && continue
  for tag in "$MAINPKGS/$pkg"/images/*.tag; do
    [ -f "$tag" ] || continue
    cur="packages/${tag#"$MAINPKGS"/}"
    [ -f "$cur" ] || continue
    # Only the image the payload deploys is held to it; another image of the
    # package overlays on its own.
    repo=$(sed -E 's/@.*//; s#:[^/:]*$##; s#.*/##' "$tag")
    grep -Fq -- "/$repo:" "$MAINPKGS/$plain" || grep -Fq -- "/$repo@" "$MAINPKGS/$plain" || continue
    if ! grep -Fq -- "$(cat "$cur")" "packages/$plain"; then
      echo "image tag does not match consumed payload: $cur" >&2
      exit 1
    fi
    if ! grep -Fq -- "$(cat "$tag")" "$MAINPKGS/$plain"; then
      echo "::warning::base artifact $cur is not the image its $plain deploys -> keeping package refs"
      skip="$skip packages/$pkg "
      break
    fi
  done
done

for new in $(image_ref_files "$MAINPKGS"); do
  # Artifact root == contents of packages/, so map back by re-adding the prefix.
  cur="packages/${new#"$MAINPKGS"/}"

  [ -f "$cur" ] || continue           # not in the PR tree -> don't introduce it

  if skip_file "$cur" && ! bare_pin_of_same_tag "$cur" "$new"; then
    skipped=$((skipped + 1))
    continue
  fi

  cmp -s "$cur" "$new" && { same=$((same + 1)); continue; }

  # Blank lines are dropped before the test. `yq -i` does not preserve them:
  # stamping a digest re-emits the document, and a blank line separating two
  # top-level keys does not come back. The stamp therefore changes a file the
  # PR never touched, on a line carrying no configuration at all, and the whole
  # file loses its overlay for it. That is not a corner case -- on the run
  # behind #4265 it was the entire remaining drift list: core/platform,
  # cozystack-api, dashboard, kubeovn-webhook and linstor-gui each differed
  # from the artifact by one blank line and their own ref, nothing else.
  if ! ref_only_change "$cur" "$new"; then
    drift=$((drift + 1))
    r=0
    case "$cur" in
      *.yaml)
        if ! r=$(replace_bare_refs "$cur" "$new"); then
          echo "WARN: rewriting bare refs failed for $cur (keeping committed refs)"
          failed=$((failed + 1))
          r=0
        fi
        ;;
    esac
    if [ "$r" -eq 0 ]; then
      echo "drift (non-ref change) in $cur -> keeping committed ref"
    else
      echo "drift (non-ref change) in $cur -> keeping committed refs except bare first-party ones"
      echo "bare first-party ref in $cur -> current-main ($r line(s)); its other refs stay committed"
      bare=$((bare + r))
      d=$(dirname "${cur#packages/}")
      bare_files="$bare_files $d"
    fi
    # Name the PACKAGE, not the directory the file happens to sit in: an
    # images/*.tag or a declared templates/ file would otherwise read as
    # "<pkg>/images" or "<pkg>/templates", which is not something anyone can
    # go and look at.
    drift_files="$drift_files $(printf '%s\n' "${cur#packages/}" | cut -d / -f 1,2)"
    continue
  fi

  if cp "$new" "$cur"; then
    echo "overlay: $cur -> current-main"
    overlaid=$((overlaid + 1))
  else
    echo "WARN: cp failed for $cur (keeping committed ref)"
    failed=$((failed + 1))
  fi
done

for pair in $IMAGE_REF_GZIP_COPIES; do
  archive=${pair%%=*}
  plain=${pair#*=}
  skip_file "packages/$plain" && continue
  [ -f "packages/$plain" ] || continue
  if ! cmp --silent "packages/$plain" "$MAINPKGS/$plain"; then
    echo "image payload source overlay failed: $plain" >&2
    exit 1
  fi
  pkg=$(printf '%s\n' "$plain" | cut -d / -f 1,2)
  for tag in "$MAINPKGS/$pkg"/images/*.tag; do
    [ -f "$tag" ] || continue
    cur="packages/${tag#"$MAINPKGS"/}"
    [ -f "$cur" ] || continue
    if ! cmp --silent "$cur" "$tag"; then
      echo "image tag overlay failed: $cur" >&2
      exit 1
    fi
  done
  if ! cmp --silent "packages/$archive" "$MAINPKGS/$archive"; then
    cp "$MAINPKGS/$archive" "packages/$archive" || exit 1
    echo "overlay: packages/$archive -> current-main"
    overlaid=$((overlaid + 1))
  fi
  matching_payload "packages/$archive" "packages/$plain" || exit 1
done


echo "Overlay current-main images: overlaid=$overlaid same=$same skipped(rebuilt/owned/edited)=$skipped drift=$drift bare-refs=$bare failed=$failed"

# Keeping the committed ref is the safe answer to a config that does not match
# the artifact, but it is not a neutral one: that component then runs its last
# RELEASE image in a lane whose job is to exercise the tree under review. Said
# once per file among hundreds of overlay lines, it reads as bookkeeping. Said
# once at the end, with the packages named, it is the first thing to check when
# a suite fails on behaviour the diff plainly contains — which is what #4257
# cost three unrelated PRs, one round each.
if [ "$drift" -gt 0 ]; then
  drift_pkgs=$(echo "$drift_files" | tr ' ' '\n' | grep -v '^$' | sort -u)
  except=""
  [ "$bare" -eq 0 ] || except=" (bare first-party refs excepted, see Image overlay bare refs)"
  printf '::warning title=Image overlay drift::%s package(s) kept committed release refs%s, so they run release images in this lane rather than current main: %s\n' \
    "$(printf '%s\n' "$drift_pkgs" | wc -l | tr -d ' ')" "$except" \
    "$(printf '%s' "$drift_pkgs" | tr '\n' ' ' | sed 's/ $//')"
fi
# Among those, a package whose bare first-party ref took main's image runs that
# image with the PR's older config, not its committed ref; name it separately
# so the warning above does not read as the whole story for it.
if [ "$bare" -gt 0 ]; then
  bare_pkgs=$(echo "$bare_files" | tr ' ' '\n' | grep -v '^$' | sort -u)
  printf '::warning title=Image overlay bare refs::%s drifted package(s) took current-main images for bare first-party refs, with the config committed in this PR: %s\n' \
    "$(printf '%s\n' "$bare_pkgs" | wc -l | tr -d ' ')" \
    "$(printf '%s' "$bare_pkgs" | tr '\n' ' ' | sed 's/ $//')"
fi
