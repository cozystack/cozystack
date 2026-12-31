#!/usr/bin/env bash
set -euo pipefail
command=${1:?expected values, prepare, old-chart, deadline or defaults}
bundle=${2:?expected pinned baseline bundle, job start or scenario}
if [ "$command" = deadline ]; then
  # The E2E job's timeout-minutes, less the reserve for the report and teardown
  # steps that run after the suites.
  jq --null-input --arg started "$bundle" '($started | fromdateiso8601) + (285 - 35) * 60'
  exit
fi
if [ "$command" = defaults ]; then
  # defaults SCENARIO BASELINE_VALUES writes a worker upgrade run's candidate
  # into this tree: both copies of the Talos defaults become the baseline pool
  # chart's, moved in the moved run.
  talos=$(yq --exit-status --output-format=json '.talos | select(tag == "!!map")' "${3:?expected the baseline kubernetes-nodes values}")
  case "$bundle" in
    equal) ;;
    moved) talos=$(jq '.sysctls += {"vm.max_map_count": "262144"}' <<< "$talos") ;;
    *) echo "unknown worker upgrade scenario: $bundle" >&2; exit 1 ;;
  esac
  for file in packages/apps/kubernetes-nodes/files/worker-defaults.json packages/system/kubernetes-worker-classes/files/worker-defaults.json; do
    jq --argjson talos "$talos" '.talos = $talos' "$file" > "$file.new"
    mv "$file.new" "$file"
  done
  exit
fi
jq --exit-status '
  (.tag | test("^v[0-9]+\\.[0-9]+\\.[0-9]+$")) and
  (.source | test("^[0-9a-f]{40}$")) and
  (.operatorImage | test("^[^[:space:]]+@sha256:[0-9a-f]{64}$")) and
  (.packagesURL | test("^oci://[^[:space:]]+$")) and
  (.packagesRef | test("^digest=sha256:[0-9a-f]{64}$")) and
  (.counterparts | type == "object" and all(to_entries[]; (.key | test("^[0-9a-f]{40}$")) and (.value | test("^[0-9a-f]{40}$")))) and
  (.releasePreparation | type == "array" and all(.[]; test("^[0-9a-f]{40}$")))
' "$bundle" >/dev/null
case "$command" in
  values)
    jq '{cozystackOperator:{image:.operatorImage,platformSourceUrl:.packagesURL,platformSourceRef:.packagesRef}}' "$bundle"
    ;;
  prepare)
    output=${3:?expected output directory}
    [ ! -e "$output" ] || { echo "baseline output already exists: $output" >&2; exit 1; }
    source=$(jq --raw-output .source "$bundle")
    tag=$(jq --raw-output .tag "$bundle")
    git rev-parse --verify "${source}:packages/core/installer/Chart.yaml" >/dev/null
    [ "$(git rev-parse --verify --quiet "refs/tags/${tag}^{commit}")" = "$source" ] || {
      echo "baseline source $source is not the commit of release tag $tag" >&2
      exit 1
    }
    git show "${source}:packages/core/installer/values.yaml" \
      | yq --output-format=json '.cozystackOperator | {"operatorImage": .image, "packagesURL": .platformSourceUrl, "packagesRef": .platformSourceRef}' - \
      | jq --exit-status --slurpfile bundle "$bundle" '. == ($bundle[0] | {operatorImage, packagesURL, packagesRef})' >/dev/null || {
      echo "the baseline bundle does not pin what the installer of $tag pins" >&2
      exit 1
    }
    # Clusters a baseline without per-tenant etcd creates run on the shared
    # tenant-root DataStore, which the e2e install no longer provides.
    git cat-file -e "${source}:packages/apps/kubernetes/templates/etcd.yaml" 2>/dev/null || {
      echo "baseline source $source predates per-tenant etcd (no packages/apps/kubernetes/templates/etcd.yaml)" >&2
      exit 1
    }
    target='.migrations.targetVersion | select(tag == "!!int")'
    baseline_target=$(git show "${source}:packages/core/platform/values.yaml" | yq --exit-status "$target" -)
    candidate_target=$(yq --exit-status "$target" packages/core/platform/values.yaml)
    [ "$baseline_target" -le "$candidate_target" ] || {
      echo "baseline $tag has platform migration target $baseline_target, past the candidate's $candidate_target" >&2
      exit 1
    }
    # A release is cut on its own branch, so it is not an ancestor of the
    # candidate, and the upgrade would roll back whatever only the release has.
    # The checks below make the bundle record that difference, which is
    # reviewed by hand; git cherry compares no merge, so they also refuse a
    # merge that changes more than its parents merge to, or merges more than
    # two. They do not prove that a release commit git cherry matches differs
    # from its match in no whitespace, which YAML reads, nor that a backport
    # resolved against the release branch makes the same change as its
    # counterpart, nor that release preparation only re-pins images and writes
    # the changelog.
    fork=$(git merge-base HEAD "$source")
    cherry=$(git cherry HEAD "$source" "$fork")
    unrecorded=''
    # sed -n, not --quiet, below: BSD sed, the one macOS ships, rejects the long option.
    while read -r commit; do
      jq --exit-status --arg commit "$commit" '.releasePreparation | index($commit)' "$bundle" >/dev/null && continue
      counterpart=$(jq --raw-output --arg commit "$commit" '.counterparts[$commit] // empty' "$bundle")
      [ -n "$counterpart" ] && git merge-base --is-ancestor "$counterpart" HEAD 2>/dev/null \
        && ! git merge-base --is-ancestor "$counterpart" "$source" && continue
      unrecorded="$unrecorded $commit"
    done < <(sed -n 's/^+ //p' <<< "$cherry")
    [ -z "$unrecorded" ] || {
      echo "baseline $tag has commits the candidate lacks, unrecorded or recorded with a counterpart that is not the candidate's own:$unrecorded" >&2
      exit 1
    }
    changed=$(git rev-list --min-parents=3 "$fork..$source" | tr '\n' ' ')
    merges=$(git rev-list --min-parents=2 --max-parents=2 "$fork..$source")
    while read -r merge; do
      [ -n "$merge" ] || continue
      remerge=$(git show --no-show-signature --remerge-diff --format= "$merge")
      [ -z "$remerge" ] || changed="$changed$merge "
    done <<< "$merges"
    [ -z "$changed" ] || {
      echo "baseline $tag has merges that change more than their parents merge to, or merge more than two: $changed" >&2
      exit 1
    }
    # -p, not --parents: BSD mkdir, the one macOS ships, rejects the long option.
    mkdir -p "$output"
    git archive --format=tar --output="$output/installer.tar" "$source" packages/core/installer packages/apps/kubernetes/values.yaml packages/apps/kubernetes-nodes/values.yaml packages/apps/kubernetes-nodes/files/versions.yaml
    tar --extract --file="$output/installer.tar" --directory="$output"
    cp "$bundle" "$output/bundle.json"
    ;;
  old-chart)
    # The baseline's pool chart with the library it renders through, which
    # the restore tool proves restored values against.
    output=${3:?expected output directory}
    mkdir -p "$output"
    git archive --format=tar "$(jq --raw-output .source "$bundle")" packages/apps/kubernetes-nodes packages/library/cozy-lib | tar --extract --directory="$output"
    ;;
  *) echo "unsupported worker upgrade input command: $command" >&2; exit 1 ;;
esac
