#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for refresh_talos_config_template in
# packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh, which the
# talos-reconcile Job runs for a pool that keeps a TalosConfigTemplate the chart
# would now render under another name.
#
# The template's content came from the values the pool had when it was
# rendered and is data to the Job: only the run-time values may change, and the
# content must not pass through the shell on its way back. kubectl is a stub
# that serves a live template; yq and jq are the real ones the Job's image
# carries.
#
# CI runs this file under Bats and, because it sources a shell file, under the
# POSIX compatibility lane of hack/cozytest.sh: @test blocks with a bare `}`,
# no `run` and no `$status`.
#
# Run with: bats hack/talos-tct-refresh_test.bats
# -----------------------------------------------------------------------------

load test_helper

# live_template <dir>: writes the TalosConfigTemplate the stub serves, its
# run-time values those of export_runtime, and a sysctl holding shell syntax.
live_template() {
    cat > "$1/data.yaml" <<'DATA'
version: v1alpha1
persist: true
machine:
  type: worker
  token: talos-token
  sysctls:
    "kernel.example": "$(touch BOOM)`touch BOOM`"
  network:
    # management CoreDNS
    nameservers:
      - 10.95.0.10
    searchDomains:
      - svc.cozy.local
    extraHostEntries:
      - ip: 10.95.0.1
        aliases:
          - kubernetes-myk8s.tenant-test.svc
          - kubernetes-myk8s.tenant-test.svc.cluster.local
  ca:
    crt: VEFMT1NDQQ==
  install:
    image: registry.example.com/installer/abc:v1.13.12
cluster:
  id: cluster-id
  secret: cluster-secret
  controlPlane:
    endpoint: https://kubernetes-myk8s.tenant-test.svc:6443
  token: bootstrap-token
  ca:
    crt: SzhTQ0E=
DATA
    jq --null-input --rawfile data "$1/data.yaml" '{
        apiVersion: "bootstrap.cluster.x-k8s.io/v1alpha3", kind: "TalosConfigTemplate",
        metadata: {name: "kubernetes-myk8s-md0-aaaaaa", namespace: "tenant-test", resourceVersion: "7", uid: "u",
                   ownerReferences: [{kind: "KamajiControlPlane", name: "kubernetes-myk8s", uid: "old-kcp"}]},
        spec: {template: {spec: {generateType: "none", talosVersion: "v1.13.12", data: $data}}}}' > "$1/live.json"
}

export_runtime() {
    NS=tenant-test RELEASE=kubernetes-myk8s TCT_NAME=kubernetes-myk8s-md0-aaaaaa KCP_UID=kcp-uid
    SVC_IP=10.95.0.1 COREDNS_IP=10.95.0.10 TALOS_TOKEN=talos-token TALOS_CA_B64=VEFMT1NDQQ==
    K8S_CA_B64=SzhTQ0E= CLUSTER_ID=cluster-id CLUSTER_SECRET=cluster-secret BOOTSTRAP_TOKEN=bootstrap-token
}

@test "current run-time values leave the template alone" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate"*) cat "$work/live.json" ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    refresh_talos_config_template > /dev/null
    if [ -e "$work/calls" ]; then
        echo "the template was written although nothing changed:" >&2; cat "$work/calls" >&2; rm -rf "$work"; exit 1
    fi
    rm -rf "$work"
}

@test "a changed run-time value replaces the template and changes nothing else" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    SVC_IP=10.95.0.2 K8S_CA_B64=TkVXQ0E=
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate"*) cat "$work/live.json" ;;
            *"delete talosconfigtemplate kubernetes-myk8s-md0-aaaaaa"*) echo delete >> "$work/calls" ;;
            *"apply --server-side"*)
                cat > "$work/applied.json"
                echo apply >> "$work/calls"
                if [ ! -e "$work/refused" ]; then
                    : > "$work/refused"
                    echo 'TalosConfigTemplate.Spec is immutable' >&2
                    return 1
                fi
                ;;
            *) echo "unexpected kubectl $*" >&2; return 1 ;;
        esac
    }
    (cd "$work" && refresh_talos_config_template > /dev/null)
    [ "$(cat "$work/calls")" = "$(printf 'apply\ndelete\napply')" ] || { cat "$work/calls" >&2; rm -rf "$work"; exit 1; }
    jq --raw-output '.spec.template.spec.data' "$work/applied.json" > "$work/new.yaml"
    yq --output-format=json '.machine.network.extraHostEntries[0].ip = "10.95.0.1" | .cluster.ca.crt = "SzhTQ0E="' "$work/new.yaml" > "$work/new.json"
    yq --output-format=json '.' "$work/data.yaml" > "$work/old.json"
    diff "$work/old.json" "$work/new.json" >&2 || { echo "the refresh changed more than the run-time values" >&2; rm -rf "$work"; exit 1; }
    [ "$(yq '.machine.network.extraHostEntries[0].ip' "$work/new.yaml")" = 10.95.0.2 ] || { rm -rf "$work"; exit 1; }
    [ "$(yq '.machine.sysctls["kernel.example"]' "$work/new.yaml")" = '$(touch BOOM)`touch BOOM`' ] || { echo "the sysctl did not survive literally" >&2; rm -rf "$work"; exit 1; }
    [ ! -e "$work/BOOM" ] || { echo "the content of the template ran through the shell" >&2; rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.metadata.ownerReferences[0].uid' "$work/applied.json")" = kcp-uid ] || { rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.spec.template.spec.talosVersion' "$work/applied.json")" = v1.13.12 ] || { rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "a pool with its own nameservers keeps them" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    COREDNS_IP="" SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate"*) cat "$work/live.json" ;;
            *"apply --server-side"*) cat > "$work/applied.json" ;;
            *"delete talosconfigtemplate"*) ;;
            *) echo "unexpected kubectl $*" >&2; return 1 ;;
        esac
    }
    refresh_talos_config_template > /dev/null
    got=$(jq --raw-output '.spec.template.spec.data' "$work/applied.json" | yq --output-format=json --indent=0 '.machine.network.nameservers')
    rm -rf "$work"
    [ "$got" = '["10.95.0.10"]' ] || { echo "nameservers changed: $got" >&2; exit 1; }
}

@test "a kept template that is gone is reported, not made up" {
    work=$(mktemp -d)
    export_runtime
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate kubernetes-myk8s-md0-aaaaaa --ignore-not-found"*) ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    out=$(refresh_talos_config_template)
    calls=no
    [ ! -e "$work/calls" ] || calls=yes
    rm -rf "$work"
    [ "$calls" = no ] || { echo "a missing template was written" >&2; exit 1; }
    case "$out" in *"does not exist"*) ;; *) echo "no report, got [$out]" >&2; exit 1 ;; esac
}

@test "an apply refused for another reason than immutability deletes nothing" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate"*) cat "$work/live.json" ;;
            *"apply --server-side"*) cat > /dev/null; echo 'failed calling webhook "vtalosconfigtemplate.cluster.x-k8s.io"' >&2; return 1 ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    rc=0
    refresh_talos_config_template > /dev/null 2>&1 || rc=$?
    calls=none
    [ ! -e "$work/calls" ] || calls=$(cat "$work/calls")
    rm -rf "$work"
    [ "$rc" -ne 0 ] || { echo "a failed apply was reported as done" >&2; exit 1; }
    [ "$calls" = none ] || { echo "the template was touched after a failed apply: $calls" >&2; exit 1; }
}

@test "an apply that fails after the delete is retried until the template is back" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    SVC_IP=10.95.0.2 RETRY_SECONDS=0
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate"*) cat "$work/live.json" ;;
            *"delete talosconfigtemplate"*) echo delete >> "$work/calls" ;;
            *"apply --server-side"*)
                cat > "$work/applied.json"
                echo apply >> "$work/calls"
                case "$(grep -c apply "$work/calls")" in
                    1) echo 'TalosConfigTemplate.Spec is immutable' >&2; return 1 ;;
                    2) echo 'the server is currently unable to handle the request' >&2; return 1 ;;
                esac
                ;;
            *) echo "unexpected kubectl $*" >&2; return 1 ;;
        esac
    }
    out=$(refresh_talos_config_template 2>/dev/null)
    calls=$(cat "$work/calls")
    rm -rf "$work"
    [ "$calls" = "$(printf 'apply\ndelete\napply\napply')" ] || { echo "calls: $calls" >&2; exit 1; }
    case "$out" in
        *"TalosConfigTemplate kubernetes-myk8s-md0-aaaaaa is deleted and its apply failed; applying it again"*) ;;
        *) echo "a failed apply after the delete left no line in the log: [$out]" >&2; exit 1 ;;
    esac
}

