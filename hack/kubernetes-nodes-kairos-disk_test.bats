#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# A Kairos pool boots <imageRepository of its class>:<tag>, the tag being the
# one images/kairos-worker-<minor>.tag carries for the pool's Kubernetes minor
# (design-proposals/worker-class-os-profile in cozystack/community, Design item
# 4). The tag changes with every disk build, so the chart's own tests match it
# by shape; this one renders a pool at every minor that has a disk and requires
# the exact tag and release that minor's file names.
#
# Run with: bats hack/kubernetes-nodes-kairos-disk_test.bats
# -----------------------------------------------------------------------------

load test_helper

CHART=packages/apps/kubernetes-nodes

@test "a Kairos pool boots its class repository under the tag the chart carries for its minor" {
    copy="$BATS_TEST_TMPDIR/chart"
    cp -RL "$CHART" "$copy"
    cases=""
    for f in "$CHART"/images/kairos-worker-v*.tag; do
        minor="$(basename "$f" .tag)"
        minor="${minor#kairos-worker-}"
        ref="$(sed -E 's/@.*$//' "$f")"
        tag="${ref##*:}"
        cases="${cases}$(jq -nc --arg minor "$minor" --arg tag "$tag" '{minor: $minor, tag: $tag, release: ($tag | sub("-.*$"; ""))}')
"
    done
    [ -n "$cases" ]
    printf '%s' "$cases" | jq -s '
      {suite: "the disk of every Kairos minor",
       templates: ["templates/nodegroup.yaml"],
       release: {name: "kubernetes-nodes-myk8s-md0", namespace: "tenant-test"},
       capabilities: {apiVersions: ["cozystack.io/v1alpha1/WorkerClass"]},
       set: {cluster: "myk8s", _cluster: {"cluster-domain": "cozy.local"}, instanceType: "",
             resources: {cpu: "2", memory: "4Gi"}, workerClassName: "kairos"},
       kubernetesProvider: {
         scheme: {"cozystack.io/v1alpha1/WorkerClass": {gvr: {group: "cozystack.io", version: "v1alpha1", resource: "workerclasses"}, namespaced: false},
                  "cluster.x-k8s.io/v1beta1/MachineSet": {gvr: {group: "cluster.x-k8s.io", version: "v1beta1", resource: "machinesets"}, namespaced: true},
                  "infrastructure.cluster.x-k8s.io/v1alpha1/KubevirtMachineTemplate": {gvr: {group: "infrastructure.cluster.x-k8s.io", version: "v1alpha1", resource: "kubevirtmachinetemplates"}, namespaced: true}},
         objects: [{apiVersion: "cozystack.io/v1alpha1", kind: "WorkerClass", metadata: {name: "kairos"},
                    spec: {bootstrapProvider: "kairos", bootstrapConfig: {imageRepository: "registry.example.com/kairos"},
                           infrastructureProvider: "kubevirt"}},
                   {apiVersion: "cluster.x-k8s.io/v1beta1", kind: "MachineSet", metadata: {name: "ignored-ms", namespace: "tenant-test"},
                    spec: {template: {spec: {infrastructureRef: {kind: "Other", name: "ignored"}}}}},
                   {apiVersion: "infrastructure.cluster.x-k8s.io/v1alpha1", kind: "KubevirtMachineTemplate",
                    metadata: {name: "ignored-kmt", namespace: "tenant-test"}}]},
       tests: [.[] | {
         it: "boots the \(.tag) disk at \(.minor)",
         set: {version: .minor},
         asserts: [
           {equal: {path: "spec.template.spec.virtualMachineTemplate.spec.dataVolumeTemplates[0].spec.source.registry.url",
                    value: "docker://registry.example.com/kairos:\(.tag)"},
            documentSelector: {path: "kind", value: "KubevirtMachineTemplate"}},
           {equal: {path: "spec.template.spec.version", value: .release},
            documentSelector: {path: "kind", value: "MachineDeployment"}}]}]}' \
        > "$copy/tests/kairos_disk_minors_test.yaml"
    run helm unittest --file tests/kairos_disk_minors_test.yaml "$copy"
    [ "$status" -eq 0 ] || { echo "$output" >&2; return 1; }
}

# The values schema offers no minor from v1.35 on without a disk, and no
# sshKeys other than a list; helm-unittest validates the schema, so these
# refusals render a copy of the chart without it, on the values of
# tests/kairos_pool_test.yaml.
@test "a Kairos pool refuses a minor without a disk and sshKeys that is not a list" {
    copy="$BATS_TEST_TMPDIR/chart"
    cp -RL "$CHART" "$copy"
    yq '.tests = [
      {"it": "refuses a minor without a disk", "template": "templates/talos-reconcile-job.yaml",
       "set": {"version": "v1.38"},
       "asserts": [{"failedTemplate": {"errorPattern": "pool version v1.38: no Kairos worker disk is built for this Kubernetes minor"}}]},
      {"it": "refuses sshKeys that is not a list", "template": "templates/talos-reconcile-job.yaml",
       "set": {"sshKeys": "ssh-ed25519 AAAA one"},
       "asserts": [{"failedTemplate": {"errorPattern": "sshKeys must be a list of keys"}}]}]' \
        "$CHART/tests/kairos_pool_test.yaml" > "$copy/tests/kairos_schemaless_test.yaml"
    run helm unittest --skip-schema-validation --file tests/kairos_schemaless_test.yaml "$copy"
    [ "$status" -eq 0 ] || { echo "$output" >&2; return 1; }
}

# The Makefile builds a disk for every minor of files/versions.yaml from
# kairosMinimumKubernetesMinor on, under a tag that starts with the minor's
# patch, and the chart reads the tag from these files: a missing file refuses
# the minor, and a file left on an older patch boots that patch.
@test "every minor the Kairos disk build covers has its tag files, on the patch of the version map" {
    minimum="$(yq -r '.kairosMinimumKubernetesMinor | sub("^v1\\.";"")' "$CHART/files/kairos-defaults.json")"
    minors="$(yq -r "keys | .[] | select((sub(\"^v1\\\\.\";\"\") | tonumber) >= $minimum)" "$CHART/files/versions.yaml")"
    [ -n "$minors" ]
    for minor in $minors; do
        patch="$(yq -r ".\"$minor\"" "$CHART/files/versions.yaml")"
        for f in "$CHART/images/kairos-worker-$minor.tag" "$CHART/images/kairos-worker-base-$minor.tag"; do
            [ -s "$f" ] || { echo "$f is missing for $minor" >&2; return 1; }
            tag="$(sed -E 's/@.*$//; s/^.*://' "$f")"
            case "$tag" in
                "$patch"-*) ;;
                *) echo "$f carries $tag, not a tag of $patch" >&2; return 1 ;;
            esac
        done
    done
}
