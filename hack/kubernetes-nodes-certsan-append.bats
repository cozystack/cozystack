#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# The pool's talos-reconcile Job adds the address its workers dial to the
# tenant apiserver certificate. The control-plane release owns every other
# entry of KamajiControlPlane.spec.network.certSANs, the names the tenant
# declared in controlPlane.apiServer.certSANs included, so the Job must append
# the address when it is missing and never write back the entries it read: a
# replacing patch would drop the declared names on every pool reconcile.
#
# helm-unittest cannot run the script, so these tests render the Job, cut out
# the block between the "BEGIN certSAN append" and "END certSAN append"
# markers, and run it against a fake kubectl that serves a given SAN list and
# logs every patch.
#
# Needs `helm` and Bash, and must run from the repo root.
# Run with: bats hack/kubernetes-nodes-certsan-append.bats
# -----------------------------------------------------------------------------

load test_helper

setup() {
    strict_setup
    work=$(mktemp -d)
    helm template kubernetes-nodes-myk8s-md0 packages/apps/kubernetes-nodes \
        --namespace tenant-test \
        --set cluster=myk8s \
        --set _cluster.cluster-domain=cozy.local \
        --set version=v1.35 \
        --set minReplicas=0 --set maxReplicas=3 \
        --set instanceType="" \
        --set diskSize=20Gi --set storageClass=replicated \
        --set resources.cpu=2 --set resources.memory=4Gi \
        --show-only templates/talos-reconcile-job.yaml > "$work/job.yaml" 2>"$work/err" \
        || { cat "$work/err" >&2; return 1; }
    sed -n '/# BEGIN certSAN append/,/# END certSAN append/p' "$work/job.yaml" > "$work/block.sh"
    [ -s "$work/block.sh" ]

    mkdir -p "$work/bin"
    cat > "$work/bin/kubectl" <<'KUBECTL'
#!/usr/bin/env bash
echo "$*" >> "$FAKE_LOG"
case " $* " in
  *" get kamajicontrolplane "*) [ -n "$FAKE_SANS" ] && printf '%s\n' $FAKE_SANS ;;
esac
exit 0
KUBECTL
    chmod +x "$work/bin/kubectl"
}

teardown() {
    rm -rf "$work"
}

run_block() {
    FAKE_SANS="$1" FAKE_LOG="$work/log" PATH="$work/bin:$PATH" \
        NS=tenant-test RELEASE=kubernetes-myk8s SVC_IP=10.96.0.42 \
        sh "$work/block.sh"
}

@test "appends the address and keeps the declared names" {
    run run_block "kubernetes-myk8s.tenant-test.svc kubernetes-myk8s.tenant-test.svc.cozy.local api.example.org 192.0.2.20"
    [ "$status" -eq 0 ]
    run grep -c ' patch ' "$work/log"
    [ "$output" = 1 ]
    grep -F -- '--type=json' "$work/log"
    grep -F -- '[{"op":"add","path":"/spec/network/certSANs/-","value":"10.96.0.42"}]' "$work/log"
    if grep ' patch ' "$work/log" | grep -qF 'api.example.org'; then
        echo "FAIL: the patch wrote back a name the control-plane release owns"; false
    fi
}

@test "writes nothing when the address is already there" {
    run run_block "kubernetes-myk8s.tenant-test.svc api.example.org 10.96.0.42"
    [ "$status" -eq 0 ]
    if grep -q ' patch ' "$work/log"; then
        echo "FAIL: patched a list that already covers the address"; false
    fi
}

@test "does not mistake a longer address for the one it needs" {
    run run_block "kubernetes-myk8s.tenant-test.svc 10.96.0.420"
    [ "$status" -eq 0 ]
    grep -F '"value":"10.96.0.42"}]' "$work/log"
}

@test "creates the list when the control plane has none" {
    run run_block ""
    [ "$status" -eq 0 ]
    grep -F -- '[{"op":"add","path":"/spec/network/certSANs","value":["10.96.0.42"]}]' "$work/log"
}
