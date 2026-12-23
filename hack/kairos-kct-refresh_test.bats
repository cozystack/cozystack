#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for refresh_kairos_config_template in
# packages/apps/kubernetes-nodes/files/kairos-kct-refresh.sh, which the
# kairos-reconcile Job runs for a pool that keeps a KairosConfigTemplate the
# chart would now render under another name.
#
# The template's content came from the values the pool had when it was
# rendered and is data to the Job: only the apiserver address and the
# nameserver may change, and the content must not pass through the shell on
# its way back. kubectl is a stub that serves a live template; jq is the real
# one the Job's image carries.
#
# CI runs this file under Bats and, because it sources a shell file, under the
# POSIX compatibility lane of hack/cozytest.sh: @test blocks with a bare `}`,
# no `run` and no `$status`.
#
# Run with: bats hack/kairos-kct-refresh_test.bats
# -----------------------------------------------------------------------------

load test_helper

# live_template <dir>: writes the KairosConfigTemplate the stub serves, its
# run-time values those of export_runtime, and an SSH key holding shell syntax.
live_template() {
    jq --null-input '{
        apiVersion: "bootstrap.cluster.x-k8s.io/v1beta2", kind: "KairosConfigTemplate",
        metadata: {name: "kubernetes-myk8s-md0-kairos-aaaaaa", namespace: "tenant-test", resourceVersion: "7", uid: "u",
                   ownerReferences: [{kind: "KamajiControlPlane", name: "kubernetes-myk8s", uid: "old-kcp"}]},
        spec: {template: {spec: {
            role: "worker", distribution: "kubeadm", kubernetesVersion: "v1.35.2",
            sshPublicKey: "ssh-ed25519 AAAA $(touch BOOM) `touch BOOM`",
            files: [
              {path: "/etc/hosts", permissions: "0644", owner: "root:root",
               content: "127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n10.95.0.1 kubernetes-myk8s.tenant-test.svc kubernetes-myk8s.tenant-test.svc.cluster.local\n"},
              {path: "/etc/systemd/resolved.conf.d/cozystack.conf", permissions: "0644", owner: "root:root",
               content: "[Resolve]\nDNS=10.96.0.10\nDomains=svc.cozy.local cozy.local svc.cluster.local cluster.local\n"},
              {path: "/etc/kubernetes/kairos-patches/kubeletconfiguration1+merge.yaml", permissions: "0600", owner: "root:root",
               content: "systemReserved:\n  cpu: \"100m\"\n"}]}}}}' > "$1/live.json"
}

export_runtime() {
    NS=tenant-test RELEASE=kubernetes-myk8s KCT_NAME=kubernetes-myk8s-md0-kairos-aaaaaa KCP_UID=kcp-uid
    SVC_IP=10.95.0.1 COREDNS_IP=10.96.0.10
}

@test "current run-time values leave the template alone" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    . packages/apps/kubernetes-nodes/files/kairos-kct-refresh.sh
    kubectl() {
        case "$*" in
            *"get kairosconfigtemplate"*) cat "$work/live.json" ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    refresh_kairos_config_template > /dev/null
    if [ -e "$work/calls" ]; then
        echo "the template was written although nothing changed:" >&2; cat "$work/calls" >&2; rm -rf "$work"; exit 1
    fi
    rm -rf "$work"
}

@test "changed run-time values reach the hosts entry and the nameserver and nothing else" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    SVC_IP=10.95.0.2 COREDNS_IP=10.96.0.20
    . packages/apps/kubernetes-nodes/files/kairos-kct-refresh.sh
    kubectl() {
        case "$*" in
            *"get kairosconfigtemplate"*) cat "$work/live.json" ;;
            *"apply --server-side"*) cat > "$work/applied.json" ;;
            *) echo "unexpected kubectl $*" >&2; return 1 ;;
        esac
    }
    (cd "$work" && refresh_kairos_config_template > /dev/null)
    hosts=$(jq --raw-output '.spec.template.spec.files[] | select(.path == "/etc/hosts").content' "$work/applied.json")
    dns=$(jq --raw-output '.spec.template.spec.files[] | select(.path == "/etc/systemd/resolved.conf.d/cozystack.conf").content' "$work/applied.json")
    printf '%s\n' "$hosts" | grep -qx '10.95.0.2 kubernetes-myk8s.tenant-test.svc kubernetes-myk8s.tenant-test.svc.cluster.local' \
        || { echo "hosts: $hosts" >&2; rm -rf "$work"; exit 1; }
    printf '%s\n' "$dns" | grep -qx 'DNS=10.96.0.20' || { echo "resolved: $dns" >&2; rm -rf "$work"; exit 1; }
    jq '.spec | .template.spec.files |= map(.content |= (gsub("10\\.95\\.0\\.2"; "10.95.0.1") | gsub("DNS=10\\.96\\.0\\.20"; "DNS=10.96.0.10")))' "$work/applied.json" > "$work/new.json"
    jq '.spec' "$work/live.json" > "$work/old.json"
    diff "$work/old.json" "$work/new.json" >&2 || { echo "the refresh changed more than the run-time values" >&2; rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.spec.template.spec.sshPublicKey' "$work/applied.json")" = 'ssh-ed25519 AAAA $(touch BOOM) `touch BOOM`' ] \
        || { echo "the key did not survive literally" >&2; rm -rf "$work"; exit 1; }
    [ ! -e "$work/BOOM" ] || { echo "the content of the template ran through the shell" >&2; rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.metadata.ownerReferences[0].uid' "$work/applied.json")" = kcp-uid ] || { rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.metadata.name' "$work/applied.json")" = kubernetes-myk8s-md0-kairos-aaaaaa ] || { rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "a kept template that is gone is reported, not made up" {
    work=$(mktemp -d)
    export_runtime
    . packages/apps/kubernetes-nodes/files/kairos-kct-refresh.sh
    kubectl() {
        case "$*" in
            *"get kairosconfigtemplate kubernetes-myk8s-md0-kairos-aaaaaa --ignore-not-found"*) ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    out=$(refresh_kairos_config_template)
    calls=no
    [ ! -e "$work/calls" ] || calls=yes
    rm -rf "$work"
    [ "$calls" = no ] || { echo "a missing template was written" >&2; exit 1; }
    case "$out" in *"does not exist"*) ;; *) echo "no report, got [$out]" >&2; exit 1 ;; esac
}

@test "a failed read or apply fails the refresh" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/kairos-kct-refresh.sh
    kubectl() {
        case "$*" in
            *"get kairosconfigtemplate"*) echo 'Unauthorized' >&2; return 1 ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    rc=0
    refresh_kairos_config_template > /dev/null 2>&1 || rc=$?
    [ "$rc" -ne 0 ] && [ ! -e "$work/calls" ] || { echo "a failed read went on: rc=$rc" >&2; rm -rf "$work"; exit 1; }
    kubectl() {
        case "$*" in
            *"get kairosconfigtemplate"*) cat "$work/live.json" ;;
            *"apply --server-side"*) cat > /dev/null; echo 'admission webhook denied the request' >&2; return 1 ;;
            *) echo "unexpected kubectl $*" >&2; return 1 ;;
        esac
    }
    rc=0
    refresh_kairos_config_template > /dev/null 2>&1 || rc=$?
    rm -rf "$work"
    [ "$rc" -ne 0 ] || { echo "a failed apply was reported as done" >&2; exit 1; }
}
