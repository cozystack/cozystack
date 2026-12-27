#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# A pool without a class records on its MachineDeployment the WorkerClass spec
# that reproduces its render. The migration moves a pool whose recorded spec
# equals the platform class talos onto that class, so a pool on the chart
# defaults has to record the spec the worker classes package renders from the
# same Talos settings.
# The spec is left out when it would take more than half of the 256 KiB the
# API server allows an object's annotations; the values that cross that line
# are too large to write into a helm-unittest suite, so they are generated
# here.
#
# Run with: bats hack/kubernetes-nodes-class-spec_test.bats
# -----------------------------------------------------------------------------

load test_helper

# render_spec_annotation <sysctl value length>: prints the length of the
# recorded class spec, or 0 when the chart leaves it out.
render_spec_annotation() {
    work=$(mktemp -d)
    printf 'cluster: myk8s\n_cluster:\n  cluster-domain: cozy.local\nversion: "v1.35"\ninstanceType: ""\nresources: {cpu: "2", memory: 4Gi}\ntalos:\n  sysctls:\n    net.example.big: "%s"\n' \
        "$(head -c "$1" /dev/zero | tr '\0' 'a')" > "$work/values.yaml"
    helm template kubernetes-nodes-myk8s-md0 packages/apps/kubernetes-nodes --namespace tenant-test \
        --values "$work/values.yaml" --show-only templates/nodegroup.yaml 2>/dev/null > "$work/render.yaml" || true
    [ -s "$work/render.yaml" ] || { rm -rf "$work"; return 1; }
    yq 'select(.kind == "MachineDeployment") | .metadata.annotations["workerclasses.cozystack.io/class-spec"] // "" | length' "$work/render.yaml"
    rm -rf "$work"
}

@test "a class spec within 128 KiB is recorded" {
    got=$(render_spec_annotation 120000)
    [ "$got" -gt 120000 ] && [ "$got" -le 131072 ] || { echo "expected the spec recorded, got length [$got]" >&2; exit 1; }
}

@test "a class spec over 128 KiB is left out" {
    got=$(render_spec_annotation 131072)
    [ "$got" = 0 ] || { echo "expected no class-spec annotation, got length [$got]" >&2; exit 1; }
}

@test "a pool on the chart defaults records the spec the worker classes package renders from the same Talos settings" {
    work=$(mktemp -d)
    talos=$(jq --compact-output '.talos' packages/apps/kubernetes-nodes/files/worker-defaults.json)
    helm template kubernetes-nodes-myk8s-md0 packages/apps/kubernetes-nodes --namespace tenant-test \
        --set cluster=myk8s --set _cluster.cluster-domain=cozy.local --set instanceType="" \
        --set resources.cpu=2 --set resources.memory=4Gi \
        --show-only templates/nodegroup.yaml 2>/dev/null \
        | yq --output-format=json 'select(.kind == "MachineDeployment") | .metadata.annotations["workerclasses.cozystack.io/class-spec"] | from_json' > "$work/pool.json"
    helm template kubernetes-worker-classes packages/system/kubernetes-worker-classes --namespace cozy-system \
        --set-json platform.talos="$talos" --show-only templates/talos-class.yaml 2>/dev/null \
        | yq --output-format=json '.spec' > "$work/class.json"
    if ! { [ -s "$work/pool.json" ] && [ -s "$work/class.json" ] && diff <(jq --sort-keys . "$work/pool.json") <(jq --sort-keys . "$work/class.json") >&2; }; then
        rm -rf "$work"
        exit 1
    fi
    rm -rf "$work"
}
