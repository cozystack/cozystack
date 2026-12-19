#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for talos_class_block and talos_image_cache_class in
# hack/e2e-chainsaw/_lib/run-kubernetes.sh
#
# A pool carries no Talos settings, so the e2e Talos OS image cache reaches
# workers through a WorkerClass the pool selects. The class line is spliced into
# an unquoted heredoc directly under `spec:`, so an indentation slip produces a
# CR the API rejects at tenant creation; the assertions go through yq on a
# spliced document for that reason.
#
# The resolver and kubectl are replaced with stubs after sourcing: the resolver
# has its own coverage in hack/talos-image-cache_test.bats, and sourcing
# run-kubernetes.sh only defines functions and touches no cluster.
#
# CI runs this file under Bats through `make bats-unit-tests`. It stays
# compatible with the legacy `hack/cozytest.sh` translator: @test blocks and a
# bare `}` on its own line, no `run` and no `$status`.
#
# Run with: bats hack/run-kubernetes-talos-class_test.bats
# -----------------------------------------------------------------------------

load test_helper

spec_doc() {
    printf 'apiVersion: apps.cozystack.io/v1alpha1\nkind: KubernetesNodes\nmetadata:\n  name: t\nspec:\n%s\n  cluster: t\n' "$1"
}

@test "no Talos image cache selects no class, so the platform class applies" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf ''; }
    kubectl() { echo "kubectl must not run without the cache: $*" >&2; return 1; }
    unset KUBECONFIG COZY_E2E_CONTEXT
    out=$(talos_class_block)
    [ -z "$out" ] || { echo "expected no class when the image cache is down, got [$out]" >&2; exit 1; }
}

@test "the Talos image cache publishes its class and the pool selects it" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    kubectl() {
        case "$*" in
            *'apply --filename -') cat > "$work/class.yaml" ;;
            *'wait '*) echo "$*" > "$work/wait" ;;
        esac
    }
    spec_doc "$(COZY_E2E_CONTEXT=test talos_class_block)" > "$work/cr.yaml"
    got=$(yq '.spec.workerClassName' "$work/cr.yaml")
    [ "$got" = "e2e-talos-image-cache" ] || { echo "workerClassName did not land under spec, got [$got]" >&2; cat "$work/cr.yaml" >&2; rm -rf "$work"; exit 1; }
    [ "$(yq '.spec.talos' "$work/cr.yaml")" = "null" ] || { echo "the pool must carry no talos settings" >&2; rm -rf "$work"; exit 1; }
    grep -q 'finalizers' "$work/wait" || { echo "the class must be protected before the pool selects it" >&2; rm -rf "$work"; exit 1; }
    [ "$(yq '.spec.talos.imageFactoryURL' "$work/class.yaml")" = "http://talos-image-cache.kube-system.svc" ] || { echo "class does not import from the cache" >&2; cat "$work/class.yaml" >&2; rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "the image cache class keeps every other Talos setting at the chart default" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    class=$(talos_image_cache_class http://talos-image-cache.kube-system.svc)
    for key in version schematicID installerRepository; do
        want=$(jq --raw-output ".talos.${key}" packages/apps/kubernetes-nodes/files/worker-defaults.json)
        got=$(printf '%s\n' "$class" | yq ".spec.talos.${key}")
        [ -n "$want" ] && [ "$want" != null ] && [ "$got" = "$want" ] || { echo "talos.${key}: got [$got], want [$want]" >&2; exit 1; }
    done
}

@test "the cache class uses an explicit context on every management call" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    resolve_talos_image_factory_url() { printf 'http://talos-image-cache.kube-system.svc'; }
    work=$(mktemp -d)
    kubectl() {
        case "$*" in *'apply --filename -') cat > "$work/class.yaml" ;; esac
        printf '%s\n' "$*" >> "$work/calls"
    }
    COZY_E2E_CONTEXT=explicit-cache-context talos_class_block > "$work/pool.yaml"
    [ "$(wc -l < "$work/calls" | tr -d ' ')" = 3 ]
    if grep -v '^--context explicit-cache-context ' "$work/calls"; then
        echo "a management call omitted its explicit context" >&2
        false
    fi
    rm -rf "$work"
}

@test "the cluster and its pool go to the context their WorkerClass went to" {
    . hack/e2e-chainsaw/_lib/run-kubernetes.sh
    work=$(mktemp -d)
    kubectl() { printf '%s\n' "$*" >> "$work/calls"; cat > /dev/null; }
    printf 'kind: KubernetesNodes\n' | tenant_apply explicit-cache-context
    printf 'kind: KubernetesNodes\n' | tenant_apply ""
    [ "$(sed -n 1p "$work/calls")" = "--context explicit-cache-context apply --filename -" ] || { cat "$work/calls" >&2; rm -rf "$work"; exit 1; }
    [ "$(sed -n 2p "$work/calls")" = "apply --filename -" ] || { cat "$work/calls" >&2; rm -rf "$work"; exit 1; }
    [ "$(grep -c '^  tenant_apply "$talos_context" <<EOF$' hack/e2e-chainsaw/_lib/run-kubernetes.sh)" = 2 ] || { echo "the Kubernetes CR and the pool are not both applied on the class context" >&2; rm -rf "$work"; exit 1; }
    rm -rf "$work"
}
