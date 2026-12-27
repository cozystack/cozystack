#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for worker_class_block and talos_image_cache_class in
# hack/e2e-chainsaw/_lib/run-kubernetes.sh
#
# A pool carries no Talos settings, so the e2e Talos OS image cache reaches the
# workers through a WorkerClass the pool names. The class line is spliced into an
# unquoted heredoc directly under `spec:`, so an indentation slip produces a CR
# the API rejects at tenant creation; the assertions go through yq on a spliced
# document for that reason.
#
# The resolver and kubectl are replaced with stubs after sourcing: the resolver
# has its own coverage in hack/talos-image-cache_test.bats, and sourcing
# run-kubernetes.sh only defines functions and touches no cluster.
#
# CI runs this file under Bats through `make bats-unit-tests`. It stays
# compatible with the legacy `hack/cozytest.sh` translator: @test blocks and a
# bare `}` on its own line, no `run` and no `$status`.
#
# Run with: bats hack/run-kubernetes-worker-class_test.bats
# -----------------------------------------------------------------------------

load test_helper

spec_doc() {
    printf 'apiVersion: apps.cozystack.io/v1alpha1\nkind: KubernetesNodes\nmetadata:\n  name: t\nspec:\n%s\n  cluster: t\n' "$1"
}

@test "without the Talos image cache the pool names the platform class" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf ''; }
    kubectl() { echo "kubectl must not run without the cache: $*" >&2; return 1; }
    work=$(mktemp -d)
    spec_doc "$(worker_class_block)" > "$work/cr.yaml"
    got=$(yq '.spec.workerClassName' "$work/cr.yaml")
    rm -rf "$work"
    [ "$got" = "talos" ] || { echo "expected workerClassName talos, got [$got]" >&2; exit 1; }
}

@test "the Talos image cache publishes its class and the pool names it" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    kubectl() {
        case "$*" in
            'apply --filename -') cat > "$work/class.yaml" ;;
            *) echo "unexpected kubectl $*" >&2; return 1 ;;
        esac
    }
    spec_doc "$(worker_class_block)" > "$work/cr.yaml"
    got=$(yq '.spec.workerClassName' "$work/cr.yaml")
    [ "$got" = "e2e-talos-image-cache" ] || { echo "workerClassName did not land under spec, got [$got]" >&2; cat "$work/cr.yaml" >&2; rm -rf "$work"; exit 1; }
    url=$(yq '.spec.bootstrapConfig.imageFactoryURL' "$work/class.yaml")
    [ "$url" = "http://talos-image-cache.kube-system.svc" ] || { echo "the class does not import from the cache, got [$url]" >&2; cat "$work/class.yaml" >&2; rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "a failed class publication fails the block" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    kubectl() { cat > /dev/null; return 1; }
    if worker_class_block > /dev/null; then
        echo "worker_class_block succeeded although the class was not published" >&2
        exit 1
    fi
}

@test "the image cache class is the platform class apart from its factory" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    class=$(talos_image_cache_class http://talos-image-cache.kube-system.svc)
    [ "$(printf '%s\n' "$class" | yq '.spec.bootstrapProvider')" = talos ] || { echo "bootstrapProvider is not talos" >&2; exit 1; }
    [ "$(printf '%s\n' "$class" | yq '.spec.infrastructureProvider')" = kubevirt ] || { echo "infrastructureProvider is not kubevirt" >&2; exit 1; }
    for key in version schematicID installerRepository; do
        want=$(jq --raw-output ".talos.${key}" packages/system/kubernetes-worker-classes/files/worker-defaults.json)
        got=$(printf '%s\n' "$class" | yq ".spec.bootstrapConfig.${key}")
        [ -n "$want" ] && [ "$want" != null ] && [ "$got" = "$want" ] || { echo "bootstrapConfig.${key}: got [$got], want [$want]" >&2; exit 1; }
    done
}
