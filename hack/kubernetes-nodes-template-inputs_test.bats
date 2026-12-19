#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# packages/apps/kubernetes-nodes renders new bootstrap and machine templates for
# an existing pool when its input digest changes, and the digest leaves out the
# fields files/no-template-fields.json lists. A listed field that a template
# does read would let a change to it slip past, so every listed field is changed
# here and must leave the template names and the digest as they were, while a
# field the list leaves out, a known one or one the chart has never heard of,
# moves the digest.
#
# Run with: bats hack/kubernetes-nodes-template-inputs_test.bats
# -----------------------------------------------------------------------------

load test_helper

CHART=packages/apps/kubernetes-nodes

# render_inputs [--set ...]: prints the recorded bootstrap template, machine
# template and input digest of the pool's MachineDeployment.
render_inputs() {
    helm template kubernetes-nodes-myk8s-md0 "$CHART" --namespace tenant-test \
        --set cluster=myk8s --set _cluster.cluster-domain=cozy.local --set instanceType="" \
        --set resources.cpu=2 --set resources.memory=4Gi "$@" \
        --show-only templates/nodegroup.yaml 2>/dev/null \
        | yq 'select(.kind == "MachineDeployment") | .metadata.annotations
              | [.["workerclasses.cozystack.io/bootstrap-template"], .["workerclasses.cozystack.io/infrastructure-template"], .["workerclasses.cozystack.io/input-digest"]]
              | join(" ")'
}

# A value for each listed field other than its default.
changed_value() {
    case "$1" in
        minReplicas) echo 2 ;;
        maxReplicas) echo 7 ;;
        maxUnavailable) echo 1 ;;
        maxUnhealthy) echo 10% ;;
        nodeStartupTimeout) echo 45m ;;
        readyUnknownTimeout) echo 7m ;;
        readyFalseTimeout) echo 15m ;;
        maxNodeProvisionTime) echo 50m ;;
        *) return 1 ;;
    esac
}

@test "a field the digest leaves out feeds no template" {
    base=$(render_inputs)
    [ -n "$base" ] && [ "$base" != "null" ] || { echo "the baseline did not render" >&2; exit 1; }
    for field in $(jq --raw-output '.[]' "$CHART/files/no-template-fields.json"); do
        value=$(changed_value "$field") || { echo "no test value for $field; add one to changed_value" >&2; exit 1; }
        got=$(render_inputs --set "$field=$value")
        [ "$got" = "$base" ] || { echo "$field=$value changed [$base] into [$got]" >&2; exit 1; }
    done
}

@test "a field the digest does not leave out moves it" {
    base=$(render_inputs | cut -d' ' -f3)
    for set in diskSize=30Gi unknownField=x; do
        got=$(render_inputs --set "$set" | cut -d' ' -f3)
        [ -n "$got" ] && [ "$got" != "$base" ] || { echo "$set left the digest at [$got]" >&2; exit 1; }
    done
}
