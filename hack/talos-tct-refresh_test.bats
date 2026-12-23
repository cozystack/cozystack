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
# that serves a live template, in the tests of a replace a stateful one that
# keeps the templates as files; yq and jq are the real ones the Job's image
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
    NS=tenant-test RELEASE=kubernetes-myk8s KCP_UID=kcp-uid
    TCT_NAME=kubernetes-myk8s-md0-aaaaaa TCT_COPY_NAME=copy-kubernetes-myk8s-md0-aaaaaa
    SVC_IP=10.95.0.1 COREDNS_IP=10.95.0.10 TALOS_TOKEN=talos-token TALOS_CA_B64=VEFMT1NDQQ==
    K8S_CA_B64=SzhTQ0E= CLUSTER_ID=cluster-id CLUSTER_SECRET=cluster-secret BOOTSTRAP_TOKEN=bootstrap-token
}

# live_cluster <dir>: the live template of live_template, as the one object of
# the cluster stateful_kubectl serves from <dir>/objects.
live_cluster() {
    live_template "$1"
    mkdir "$1/objects"
    cp "$1/live.json" "$1/objects/kubernetes-myk8s-md0-aaaaaa.json"
}

# stateful_kubectl: kubectl over the TalosConfigTemplates under $work/objects,
# one file per object, refusing a change of spec as CABPT's webhook does, and
# logging every write to $work/calls. The write DIE_AFTER names ("delete
# <name>", "apply <name>") is the last of the run: it lands, and every call
# after it fails without effect, as from a pod that is gone. FAIL_CREATE names
# a template whose create fails as on an apiserver that is briefly away.
stateful_kubectl() {
    [ ! -e "$work/dead" ] || { echo "$*" >> "$work/after-death"; exit 137; }
    stub_verb="" stub_name="" stub_ignore=no stub_prev=""
    for stub_arg in "$@"; do
        case "$stub_arg" in
            get|apply|delete) [ -n "$stub_verb" ] || stub_verb=$stub_arg ;;
            --ignore-not-found) stub_ignore=yes ;;
        esac
        [ "$stub_prev" != talosconfigtemplate ] || stub_name=$stub_arg
        stub_prev=$stub_arg
    done
    case "$stub_verb" in
        get) [ ! -e "$work/objects/$stub_name.json" ] || cat "$work/objects/$stub_name.json"; return 0 ;;
        apply)
            stub_manifest=$(cat)
            stub_name=$(printf '%s' "$stub_manifest" | jq --raw-output '.metadata.name')
            ;;
        delete) ;;
        *) echo "unexpected kubectl $*" >&2; return 1 ;;
    esac
    stub_file="$work/objects/$stub_name.json"
    echo "$stub_verb $stub_name" >> "$work/calls"
    case "$stub_verb" in
        apply)
            if [ "$stub_name" = "${FAIL_CREATE:-}" ] && [ ! -e "$stub_file" ]; then
                echo 'the server is currently unable to handle the request' >&2
                return 1
            fi
            if [ -e "$stub_file" ] && [ "$(jq --compact-output '.spec' "$stub_file")" != "$(printf '%s' "$stub_manifest" | jq --compact-output '.spec')" ]; then
                echo "TalosConfigTemplate.bootstrap.cluster.x-k8s.io \"$stub_name\" is invalid: spec: Invalid value: TalosConfigTemplate.Spec is immutable" >&2
                return 1
            fi
            printf '%s\n' "$stub_manifest" > "$stub_file"
            ;;
        delete)
            if [ -e "$stub_file" ]; then
                rm "$stub_file"
            elif [ "$stub_ignore" = no ]; then
                echo "Error from server (NotFound): talosconfigtemplates.bootstrap.cluster.x-k8s.io \"$stub_name\" not found" >&2
                return 1
            fi
            ;;
    esac
    [ "$stub_verb $stub_name" != "${DIE_AFTER:-}" ] || { : > "$work/dead"; exit 137; }
}

# check_restored <dir> <svc-ip>: the template under its own name holds the
# content of the live one with the apiserver address <svc-ip>, owned by the
# KamajiControlPlane, and no copy is left beside it.
check_restored() {
    restored="$1/objects/kubernetes-myk8s-md0-aaaaaa.json"
    [ -e "$restored" ] || { echo "the template is gone" >&2; return 1; }
    [ ! -e "$1/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" ] || { echo "the copy outlived the template's return" >&2; return 1; }
    jq --raw-output '.spec.template.spec.data' "$restored" > "$1/restored.yaml"
    [ "$(yq '.machine.network.extraHostEntries[0].ip' "$1/restored.yaml")" = "$2" ] || { echo "the apiserver address is not $2" >&2; return 1; }
    yq --output-format=json '.machine.network.extraHostEntries[0].ip = "10.95.0.1"' "$1/restored.yaml" > "$1/restored.json"
    yq --output-format=json '.' "$1/data.yaml" > "$1/kept.json"
    diff "$1/kept.json" "$1/restored.json" >&2 || { echo "the template lost content of the kept one" >&2; return 1; }
    [ "$(jq --raw-output '.metadata.ownerReferences[0].uid' "$restored")" = kcp-uid ] || { echo "the template is not owned by the KamajiControlPlane" >&2; return 1; }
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
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2 K8S_CA_B64=TkVXQ0E=
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
    (cd "$work" && refresh_talos_config_template > /dev/null)
    expected=$(printf '%s\n' \
        'apply kubernetes-myk8s-md0-aaaaaa' \
        'apply copy-kubernetes-myk8s-md0-aaaaaa' \
        'delete kubernetes-myk8s-md0-aaaaaa' \
        'apply kubernetes-myk8s-md0-aaaaaa' \
        'delete copy-kubernetes-myk8s-md0-aaaaaa')
    [ "$(cat "$work/calls")" = "$expected" ] || { cat "$work/calls" >&2; rm -rf "$work"; exit 1; }
    [ ! -e "$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" ] || { echo "the copy outlived the replace" >&2; rm -rf "$work"; exit 1; }
    applied="$work/objects/kubernetes-myk8s-md0-aaaaaa.json"
    jq --raw-output '.spec.template.spec.data' "$applied" > "$work/new.yaml"
    yq --output-format=json '.machine.network.extraHostEntries[0].ip = "10.95.0.1" | .cluster.ca.crt = "SzhTQ0E="' "$work/new.yaml" > "$work/new.json"
    yq --output-format=json '.' "$work/data.yaml" > "$work/old.json"
    diff "$work/old.json" "$work/new.json" >&2 || { echo "the refresh changed more than the run-time values" >&2; rm -rf "$work"; exit 1; }
    [ "$(yq '.machine.network.extraHostEntries[0].ip' "$work/new.yaml")" = 10.95.0.2 ] || { rm -rf "$work"; exit 1; }
    [ "$(yq '.machine.sysctls["kernel.example"]' "$work/new.yaml")" = '$(touch BOOM)`touch BOOM`' ] || { echo "the sysctl did not survive literally" >&2; rm -rf "$work"; exit 1; }
    [ ! -e "$work/BOOM" ] || { echo "the content of the template ran through the shell" >&2; rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.metadata.ownerReferences[0].uid' "$applied")" = kcp-uid ] || { rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.spec.template.spec.talosVersion' "$applied")" = v1.13.12 ] || { rm -rf "$work"; exit 1; }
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

@test "a kept template that is gone and has no copy is reported, not made up" {
    work=$(mktemp -d)
    mkdir "$work/objects"
    export_runtime
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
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

@test "an apply that fails after the delete fails the run and keeps the copy for the next one" {
    work=$(mktemp -d)
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
    FAIL_CREATE=kubernetes-myk8s-md0-aaaaaa
    rc=0
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || rc=$?
    [ "$rc" -ne 0 ] || { echo "a template left deleted was reported as replaced" >&2; rm -rf "$work"; exit 1; }
    [ "$(tail -n 1 "$work/calls")" = 'apply kubernetes-myk8s-md0-aaaaaa' ] || { echo "the run went on after the failed apply:" >&2; cat "$work/calls" >&2; rm -rf "$work"; exit 1; }
    [ -e "$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" ] || { echo "the copy is gone while the template is" >&2; rm -rf "$work"; exit 1; }
    unset FAIL_CREATE
    (cd "$work" && refresh_talos_config_template > /dev/null)
    check_restored "$work" 10.95.0.2 || { rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "a run killed between the delete and the apply leaves a copy the next run restores" {
    work=$(mktemp -d)
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
    DIE_AFTER="delete kubernetes-myk8s-md0-aaaaaa"
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || true
    [ -e "$work/dead" ] || { echo "the run did not reach the delete" >&2; rm -rf "$work"; exit 1; }
    copy="$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json"
    [ -e "$copy" ] || { echo "nothing is left to restore the template from" >&2; rm -rf "$work"; exit 1; }
    [ "$(jq --raw-output '.metadata.ownerReferences[0] | .kind + " " + .uid' "$copy")" = "KamajiControlPlane kcp-uid" ] || { echo "the copy is not owned by the KamajiControlPlane" >&2; rm -rf "$work"; exit 1; }
    rm "$work/dead"
    unset DIE_AFTER
    SVC_IP=10.95.0.3
    (cd "$work" && refresh_talos_config_template > /dev/null)
    check_restored "$work" 10.95.0.3 || { rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "a run killed between the copy and the delete is completed by the next run" {
    work=$(mktemp -d)
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
    DIE_AFTER="apply copy-kubernetes-myk8s-md0-aaaaaa"
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || true
    [ -e "$work/dead" ] || { echo "the run did not reach the copy" >&2; rm -rf "$work"; exit 1; }
    [ -e "$work/objects/kubernetes-myk8s-md0-aaaaaa.json" ] || { echo "the run deleted the template after it died" >&2; rm -rf "$work"; exit 1; }
    [ -e "$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" ] || { echo "the run left no copy" >&2; rm -rf "$work"; exit 1; }
    rm "$work/dead"
    unset DIE_AFTER
    # Another address than the first run's, so the copy that run left is stale.
    SVC_IP=10.95.0.3
    (cd "$work" && refresh_talos_config_template > /dev/null)
    check_restored "$work" 10.95.0.3 || { rm -rf "$work"; exit 1; }
    rm -rf "$work"
}

@test "a copy that cannot be written leaves the template alone" {
    work=$(mktemp -d)
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
    FAIL_CREATE=copy-kubernetes-myk8s-md0-aaaaaa
    rc=0
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || rc=$?
    calls=$(cat "$work/calls")
    kept=yes
    cmp -s "$work/live.json" "$work/objects/kubernetes-myk8s-md0-aaaaaa.json" || kept=no
    rm -rf "$work"
    [ "$rc" -ne 0 ] || { echo "a failed copy was reported as done" >&2; exit 1; }
    [ "$calls" = "$(printf '%s\n' 'apply kubernetes-myk8s-md0-aaaaaa' 'apply copy-kubernetes-myk8s-md0-aaaaaa')" ] || { echo "the template was touched after its copy failed: $calls" >&2; exit 1; }
    [ "$kept" = yes ] || { echo "the template changed" >&2; exit 1; }
}

@test "a restore whose apply fails keeps the copy" {
    work=$(mktemp -d)
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() { stateful_kubectl "$@"; }
    DIE_AFTER="delete kubernetes-myk8s-md0-aaaaaa"
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || true
    rm "$work/dead"
    unset DIE_AFTER
    FAIL_CREATE=kubernetes-myk8s-md0-aaaaaa
    rc=0
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || rc=$?
    last=$(tail -n 1 "$work/calls")
    copy=no
    [ ! -e "$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" ] || copy=yes
    rm -rf "$work"
    [ "$last" = 'apply kubernetes-myk8s-md0-aaaaaa' ] || { echo "the restore did not end at its apply: $last" >&2; exit 1; }
    [ "$rc" -ne 0 ] || { echo "a failed restore was reported as done" >&2; exit 1; }
    [ "$copy" = yes ] || { echo "the copy is gone while the template is" >&2; exit 1; }
}

# foreign_copy <dir> <mark>: under the copy's name, an object the Job did not
# write, carrying <mark> as the name of the template it copies, or no mark
# when <mark> is empty.
foreign_copy() {
    jq --arg mark "$2" '.metadata.name = "copy-kubernetes-myk8s-md0-aaaaaa" | .metadata.uid = "other"
        | .spec.template.spec.data = "machine:\n  type: worker\n  token: another-pool\n"
        | if $mark == "" then . else .metadata.annotations["workerclasses.cozystack.io/copy-of"] = $mark end' \
        "$1/live.json" > "$1/objects/copy-kubernetes-myk8s-md0-aaaaaa.json"
    cp "$1/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" "$1/foreign.json"
}

@test "an object the Job did not write under the copy's name stops the replace and is left alone" {
    for mark in "" kubernetes-myk8s-md0-bbbbbb; do
        work=$(mktemp -d)
        live_cluster "$work"
        foreign_copy "$work" "$mark"
        export_runtime
        SVC_IP=10.95.0.2
        . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
        kubectl() { stateful_kubectl "$@"; }
        rc=0
        (cd "$work" && refresh_talos_config_template) > /dev/null 2> "$work/stderr" || rc=$?
        calls=$(cat "$work/calls")
        refused=no
        grep -q 'is not a copy of' "$work/stderr" && refused=yes
        foreign=kept
        cmp -s "$work/foreign.json" "$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" || foreign=changed
        template=kept
        cmp -s "$work/live.json" "$work/objects/kubernetes-myk8s-md0-aaaaaa.json" || template=changed
        rm -rf "$work"
        [ "$rc" -ne 0 ] || { echo "a replace without a copy was reported as done (mark '$mark')" >&2; exit 1; }
        [ "$refused" = yes ] || { echo "the run did not stop at the copy's mark (mark '$mark')" >&2; exit 1; }
        [ "$calls" = 'apply kubernetes-myk8s-md0-aaaaaa' ] || { echo "the run went on after the refused apply (mark '$mark'): $calls" >&2; exit 1; }
        [ "$foreign" = kept ] || { echo "the object under the copy's name was touched (mark '$mark')" >&2; exit 1; }
        [ "$template" = kept ] || { echo "the template was deleted with no copy of it (mark '$mark')" >&2; exit 1; }
    done
}

@test "an object the Job did not write under the copy's name is not restored from" {
    for mark in "" kubernetes-myk8s-md0-bbbbbb; do
        work=$(mktemp -d)
        live_template "$work"
        mkdir "$work/objects"
        foreign_copy "$work" "$mark"
        export_runtime
        . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
        kubectl() { stateful_kubectl "$@"; }
        out=$(cd "$work" && refresh_talos_config_template)
        foreign=kept
        cmp -s "$work/foreign.json" "$work/objects/copy-kubernetes-myk8s-md0-aaaaaa.json" || foreign=changed
        restored=no
        [ ! -e "$work/objects/kubernetes-myk8s-md0-aaaaaa.json" ] || restored=yes
        rm -rf "$work"
        [ "$restored" = no ] || { echo "the template was restored from an object the Job did not write (mark '$mark')" >&2; exit 1; }
        [ "$foreign" = kept ] || { echo "the object under the copy's name was touched (mark '$mark')" >&2; exit 1; }
        case "$out" in *"does not exist"*) ;; *) echo "no report (mark '$mark'), got [$out]" >&2; exit 1 ;; esac
    done
}

@test "an apply accepted at once deletes nothing" {
    work=$(mktemp -d)
    live_template "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate kubernetes-myk8s-md0-aaaaaa "*) cat "$work/live.json" ;;
            *"apply --server-side"*) cat > /dev/null ;;
            *) echo "$*" >> "$work/calls" ;;
        esac
    }
    refresh_talos_config_template > /dev/null
    calls=none
    [ ! -e "$work/calls" ] || calls=$(cat "$work/calls")
    rm -rf "$work"
    [ "$calls" = none ] || { echo "an accepted apply went on to: $calls" >&2; exit 1; }
}

@test "a copy that cannot be read stops the replace before the delete" {
    work=$(mktemp -d)
    live_cluster "$work"
    export_runtime
    SVC_IP=10.95.0.2
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate copy-kubernetes-myk8s-md0-aaaaaa "*) echo 'the server is currently unable to handle the request' >&2; return 1 ;;
            *) stateful_kubectl "$@" ;;
        esac
    }
    rc=0
    (cd "$work" && refresh_talos_config_template) > /dev/null 2>&1 || rc=$?
    calls=$(cat "$work/calls")
    rm -rf "$work"
    [ "$rc" -ne 0 ] || { echo "a copy that could not be read was taken for none" >&2; exit 1; }
    [ "$calls" = 'apply kubernetes-myk8s-md0-aaaaaa' ] || { echo "the run went on without reading the copy: $calls" >&2; exit 1; }
}

@test "a copy that cannot be read fails the restore" {
    work=$(mktemp -d)
    mkdir "$work/objects"
    export_runtime
    . packages/apps/kubernetes-nodes/files/talos-tct-refresh.sh
    kubectl() {
        case "$*" in
            *"get talosconfigtemplate copy-kubernetes-myk8s-md0-aaaaaa "*) echo 'the server is currently unable to handle the request' >&2; return 1 ;;
            *) stateful_kubectl "$@" ;;
        esac
    }
    rc=0
    refresh_talos_config_template > /dev/null 2>&1 || rc=$?
    rm -rf "$work"
    [ "$rc" -ne 0 ] || { echo "a copy that could not be read was taken for none" >&2; exit 1; }
}
