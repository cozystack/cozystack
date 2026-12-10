#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for talos_spec_block in hack/e2e-chainsaw/_lib/run-kubernetes.sh
#
# It is the composition point for the tenant KubernetesNodes CR's `spec.talos`: the
# Talos OS image cache contributes imageFactoryURL when available. The result is
# spliced into an unquoted heredoc directly under `spec:`, so an indentation slip
# does not fail this function -- it produces a CR the API rejects, and every
# kubernetes-* suite dies at tenant creation with an error that points at the CR
# rather than at this line.
#
# The resolver is replaced with a stub after sourcing, which reduces this to the
# pure composition it is: the resolver has its own coverage in
# hack/talos-image-cache_test.bats and needs a cluster to mean anything.
#
# The assertion goes through yq on a spliced document rather than through grep
# on the string, so what it pins is "the CR parses and the key lands under
# spec.talos", which is the actual contract. A string match would keep passing
# on a block indented into the wrong parent.
#
# CI runs this file under Bats through `make bats-unit-tests`. It also remains
# compatible with the legacy `hack/cozytest.sh` translator, whose awk parser
# recognizes only @test blocks and a bare `}` on its own line. The tests avoid
# `run` and `$status` for that compatibility path. Sourcing run-kubernetes.sh
# only defines functions and touches no cluster.
#
# Run with: bats hack/run-kubernetes-talos-spec_test.bats
# -----------------------------------------------------------------------------

load test_helper

# Splice a talos_spec_block result under `spec:` of a minimal CR and print the
# document, so yq can be asked what the tenant apiserver would see.
spec_doc() {
    printf 'apiVersion: apps.cozystack.io/v1alpha1\nkind: KubernetesNodes\nmetadata:\n  name: t\nspec:\n%s\n  cluster: t\n' "$1"
}

@test "no Talos image cache renders nothing, so the chart default applies" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf ''; }
    out=$(talos_spec_block)
    [ -z "$out" ] || { echo "expected no spec.talos block when the image cache is down, got [$out]" >&2; exit 1; }
}

@test "the Talos image cache renders imageFactoryURL and no registryMirrors" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    spec_doc "$(talos_spec_block)" > "$work/cr.yaml"
    got=$(yq '.spec.talos.imageFactoryURL' "$work/cr.yaml")
    [ "$got" = "http://talos-image-cache.kube-system.svc" ] || { echo "imageFactoryURL did not land under spec.talos, got [$got]" >&2; cat "$work/cr.yaml" >&2; rm -rf "$work"; exit 1; }
    mirrors=$(yq '.spec.talos.registryMirrors' "$work/cr.yaml")
    [ "$mirrors" = "null" ] || { echo "e2e must not inject registryMirrors, got [$mirrors]" >&2; rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "the key the sandbox keys off is spelled the way the chart declares it" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    # talos_spec_block writes imageFactoryURL by hand. If the chart ever renames
    # it, the CR would be rejected only at e2e time, and this file is the cheapest
    # place to notice.
    yq -e '.talos | has("imageFactoryURL")' packages/apps/kubernetes-nodes/values.yaml >/dev/null \
        || { echo "packages/apps/kubernetes-nodes/values.yaml has no talos.imageFactoryURL; talos_spec_block would emit a key the pool chart ignores" >&2; exit 1; }
}

fixture_pool_values() {
    call=$(yq '.spec.steps[0].try[0].script.content' "hack/e2e-chainsaw/kubernetes-$1/chainsaw-test.yaml" | awk '/^[[:space:]]*run_kubernetes_test / {print}')
    [ -n "$call" ] || return 1
    run_kubernetes_test() { version_expr=$1; talos_version=${7:-}; }
    eval "$call"
    minor=$(yq "$version_expr" packages/apps/kubernetes/files/versions.yaml)
    spec_doc "$(talos_spec_block "$talos_version")" | yq ".spec.version = \"$minor\" | .spec"
}

@test "the latest worker fixture renders its selected Kubernetes minor with an explicit Talos release" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf ''; }
    work=$(mktemp -d)
    fixture_pool_values latest > "$work/values.yaml"
    out=$(helm template kubernetes-nodes-t-md0 packages/apps/kubernetes-nodes \
        --namespace tenant-test --values "$work/values.yaml" \
        --set _cluster.cluster-domain=cozy.local --set instanceType= \
        --set resources.cpu=2 --set resources.memory=4Gi 2>"$work/helm.err") \
        || { cat "$work/helm.err" >&2; return 1; }
    minor=$(yq 'keys | sort_by(.) | .[-1]' packages/apps/kubernetes-nodes/files/versions.yaml)
    [ "$(yq '.version' "$work/values.yaml")" = "$minor" ]
    [ "$(yq '.talos.version' "$work/values.yaml")" = "$COZY_E2E_LATEST_TALOS_RELEASE" ]
    [ "$(printf '%s\n' "$out" | yq 'select(.kind == "MachineDeployment") | .spec.template.spec.version')" = "$(yq ".\"$minor\"" packages/apps/kubernetes-nodes/files/versions.yaml)" ]
    rm -rf "$work"
}

@test "the previous worker fixture keeps the shipped Talos release for its selected Kubernetes minor" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf ''; }
    work=$(mktemp -d)
    fixture_pool_values previous > "$work/values.yaml"
    [ "$(yq '.version' "$work/values.yaml")" = "$(yq 'keys | sort_by(.) | .[-2]' packages/apps/kubernetes-nodes/files/versions.yaml)" ]
    [ "$(yq '.talos.version' "$work/values.yaml")" = null ]
    out=$(helm template kubernetes-nodes-t-md0 packages/apps/kubernetes-nodes \
        --namespace tenant-test --values "$work/values.yaml" \
        --set _cluster.cluster-domain=cozy.local --set instanceType= \
        --set resources.cpu=2 --set resources.memory=4Gi 2>"$work/helm.err") \
        || { cat "$work/helm.err" >&2; return 1; }
    default=$(yq '.talos.version' packages/apps/kubernetes-nodes/values.yaml)
    url=$(printf '%s\n' "$out" | yq 'select(.kind == "KubevirtMachineTemplate") | .spec.template.spec.virtualMachineTemplate.spec.dataVolumeTemplates[0].spec.source.http.url')
    case "$url" in
        */"$default"/openstack-amd64.raw.xz) ;;
        *) echo "the previous fixture boots $url, not the default Talos release $default" >&2; exit 1 ;;
    esac
    rm -rf "$work"
}

@test "a pinned Talos release the mirror does not hold imports from the public factory" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    _TALOS_IMAGE_CACHE_RELEASES_FILE="$work/releases"
    talos_image_cache_releases > "$_TALOS_IMAGE_CACHE_RELEASES_FILE"
    spec_doc "$(talos_spec_block v1.14.6 2>"$work/err")" > "$work/values.yaml"
    [ "$(yq '.spec.talos.version' "$work/values.yaml")" = v1.14.6 ]
    [ "$(yq '.spec.talos.imageFactoryURL' "$work/values.yaml")" = null ]
    grep -qF 'does not hold Talos v1.14.6' "$work/err" || { echo "the dropped mirror was not reported: [$(cat "$work/err")]" >&2; rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "the release the latest suite pins keeps the image cache when the mirror holds it" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    _TALOS_IMAGE_CACHE_RELEASES_FILE="$work/releases"
    talos_image_cache_releases > "$_TALOS_IMAGE_CACHE_RELEASES_FILE"
    spec_doc "$(talos_spec_block "$COZY_E2E_LATEST_TALOS_RELEASE" 2>"$work/err")" > "$work/values.yaml"
    [ "$(yq '.spec.talos.version' "$work/values.yaml")" = "$COZY_E2E_LATEST_TALOS_RELEASE" ]
    [ "$(yq '.spec.talos.imageFactoryURL' "$work/values.yaml")" = http://talos-image-cache.kube-system.svc ]
    if grep -qF 'does not hold' "$work/err"; then echo "a held release was reported as missing: [$(cat "$work/err")]" >&2; rm -rf "$work"; exit 1; fi
    rm -rf "$work"
}

@test "a pinned release without the image cache names no missing release" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf ''; }
    work=$(mktemp -d)
    _TALOS_IMAGE_CACHE_RELEASES_FILE="$work/releases"
    spec_doc "$(talos_spec_block "$COZY_E2E_LATEST_TALOS_RELEASE" 2>"$work/err")" > "$work/values.yaml"
    [ "$(yq '.spec.talos.version' "$work/values.yaml")" = "$COZY_E2E_LATEST_TALOS_RELEASE" ]
    [ "$(yq '.spec.talos.imageFactoryURL' "$work/values.yaml")" = null ]
    if grep -qF 'does not hold' "$work/err"; then echo "a release was reported missing from a mirror that is not in use: [$(cat "$work/err")]" >&2; rm -rf "$work"; exit 1; fi
    rm -rf "$work"
}

@test "a pin equal to the cached default release keeps the image cache" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    default=$(yq '.talos.version' packages/apps/kubernetes-nodes/values.yaml)
    _TALOS_IMAGE_CACHE_RELEASES_FILE="$work/releases"
    printf '%s\n' "$default" > "$_TALOS_IMAGE_CACHE_RELEASES_FILE"
    spec_doc "$(talos_spec_block "$default")" > "$work/values.yaml"
    [ "$(yq '.spec.talos.version' "$work/values.yaml")" = "$default" ]
    [ "$(yq '.spec.talos.imageFactoryURL' "$work/values.yaml")" = http://talos-image-cache.kube-system.svc ]
    rm -rf "$work"
}

@test "the pinned release imports from the public factory when its seed failed" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    _TALOS_IMAGE_CACHE_RELEASES_FILE="$work/releases"
    yq '.talos.version' packages/apps/kubernetes-nodes/values.yaml > "$_TALOS_IMAGE_CACHE_RELEASES_FILE"
    spec_doc "$(talos_spec_block "$COZY_E2E_LATEST_TALOS_RELEASE")" > "$work/values.yaml"
    [ "$(yq '.spec.talos.version' "$work/values.yaml")" = "$COZY_E2E_LATEST_TALOS_RELEASE" ]
    [ "$(yq '.spec.talos.imageFactoryURL' "$work/values.yaml")" = null ]
    rm -rf "$work"
}
