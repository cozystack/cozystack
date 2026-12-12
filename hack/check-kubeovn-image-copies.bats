#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# Unit tests for hack/check-kubeovn-image-copies.sh.
#
# packages/system/kubeovn/images/kubeovn/Dockerfile is a hand-kept copy of
# upstream's dist/images/Dockerfile, and `make update` rewrites only ARG VERSION
# and ARG TAG in it. When v1.15.26 added kube-ovn-bfdd-supervisor to the image,
# our copy kept the v1.15.10 set and the binary went missing, which nothing in
# the tree noticed. The checker compares what each file copies, and this suite
# runs it over the real Dockerfile against a verbatim copy of upstream's for the
# vendored appVersion -- a synthetic pair alone would only assert the shape we
# already imagined.
#
# cozytest.sh's awk parser recognizes only @test blocks and a bare `}` on its
# own line; there is no bats `run` or `$status`. Assertions are direct shell
# tests, and an expected failure is written as `if CHECK ...; then ... exit 1`.
# -----------------------------------------------------------------------------

load test_helper

REPO_ROOT="$(cd "$(dirname "${BATS_TEST_FILENAME:-$0}")/.." && pwd)"
CHECK="$REPO_ROOT/hack/check-kubeovn-image-copies.sh"
OURS="$REPO_ROOT/packages/system/kubeovn/images/kubeovn/Dockerfile"
CHART="$REPO_ROOT/packages/system/kubeovn/charts/kube-ovn/Chart.yaml"

# Upstream dist/images/Dockerfile at v1.17.4, copied verbatim. Bump it in the
# same change that bumps the chart: `make update` re-runs the same comparison
# against the tag it pulls, so the two cannot disagree for long.
UPSTREAM_VERSION=1.17.4
upstream_dockerfile() {
    cat <<'EOF'
ARG VERSION=latest
ARG BASE_TAG=$VERSION
FROM kubeovn/kube-ovn-base:$BASE_TAG AS setcap

COPY *.sh /kube-ovn/
COPY ovn-db-check.py /kube-ovn/ovn-db-check.py
COPY kubectl-ko /kube-ovn/kubectl-ko
COPY kubectl-ko-node-agent /kube-ovn/kubectl-ko-node-agent
COPY 01-kube-ovn.conflist /kube-ovn/01-kube-ovn.conflist

COPY kube-ovn /kube-ovn/kube-ovn
COPY kube-ovn-acl-sample /kube-ovn/kube-ovn-acl-sample
COPY kube-ovn-acl-sample /kube-ovn/kube-ovn-acl-sample-listener
COPY kube-ovn-cmd /kube-ovn/kube-ovn-cmd
COPY kube-ovn-bfdd-supervisor /kube-ovn/kube-ovn-bfdd-supervisor
COPY kube-ovn-daemon /kube-ovn/kube-ovn-daemon
COPY kube-ovn-tproxy /kube-ovn/kube-ovn-tproxy
COPY --chmod=0111 kube-ovn-nm-helper /kube-ovn/kube-ovn-nm-helper
COPY kube-ovn-ipsec /kube-ovn/kube-ovn-ipsec
COPY kube-ovn-controller /kube-ovn/kube-ovn-controller
COPY vpc-egress-gateway-observer /kube-ovn/vpc-egress-gateway-observer
RUN ln -s /kube-ovn/kube-ovn-cmd /kube-ovn/kube-ovn-monitor && \
    ln -s /kube-ovn/kube-ovn-cmd /kube-ovn/kube-ovn-speaker && \
    ln -s /kube-ovn/kube-ovn-cmd /kube-ovn/kube-ovn-webhook && \
    ln -s /kube-ovn/kube-ovn-cmd /kube-ovn/kube-ovn-leader-checker && \
    ln -s /kube-ovn/kube-ovn-cmd /kube-ovn/kube-ovn-ic-controller && \
    ln -s /kube-ovn/kube-ovn-controller /kube-ovn/kube-ovn-pinger && \
    setcap CAP_SYS_ADMIN+ep /kube-ovn/kube-ovn-tproxy && \
    setcap CAP_NET_ADMIN,CAP_NET_RAW+eip /kube-ovn/kube-ovn-acl-sample-listener && \
    setcap CAP_NET_BIND_SERVICE+eip /kube-ovn/kube-ovn-cmd && \
    setcap CAP_NET_RAW,CAP_NET_BIND_SERVICE+eip /kube-ovn/kube-ovn-controller && \
    setcap CAP_NET_ADMIN,CAP_NET_RAW,CAP_NET_BIND_SERVICE+eip /kube-ovn/kube-ovn-daemon && \
    setcap CAP_NET_ADMIN+eip /kube-ovn/vpc-egress-gateway-observer

FROM kubeovn/kube-ovn-base:$BASE_TAG

COPY --chmod=0644 logrotate/* /etc/logrotate.d/
COPY grace_stop_ovn_controller /usr/share/ovn/scripts/grace_stop_ovn_controller
COPY --chmod=0644 THIRD-PARTY-NOTICES /usr/share/doc/kube-ovn/THIRD-PARTY-NOTICES
COPY --chmod=0644 licenses /usr/share/doc/kube-ovn/licenses

COPY --from=setcap /kube-ovn /kube-ovn
RUN setcap CAP_NET_ADMIN,CAP_NET_BIND_SERVICE+eip "$(readlink -f "$(which ovs-vswitchd)")" && \
    test "$(getcap /kube-ovn/kube-ovn-tproxy)" = "/kube-ovn/kube-ovn-tproxy cap_sys_admin=ep" && \
    test "$(getcap /kube-ovn/kube-ovn)" = "" && \
    test "$(getcap /kube-ovn/kube-ovn-acl-sample)" = "" && \
    test "$(getcap /kube-ovn/kube-ovn-acl-sample-listener)" = "/kube-ovn/kube-ovn-acl-sample-listener cap_net_admin,cap_net_raw=eip" && \
    test "$(getcap /kube-ovn/kube-ovn-cmd)" = "/kube-ovn/kube-ovn-cmd cap_net_bind_service=eip" && \
    test "$(getcap /kube-ovn/kube-ovn-controller)" = "/kube-ovn/kube-ovn-controller cap_net_bind_service,cap_net_raw=eip" && \
    test "$(getcap /kube-ovn/kube-ovn-daemon)" = "/kube-ovn/kube-ovn-daemon cap_net_bind_service,cap_net_admin,cap_net_raw=eip" && \
    test "$(getcap /kube-ovn/kube-ovn-nm-helper)" = "" && \
    test "$(stat -c %a /kube-ovn/kube-ovn-nm-helper)" = "111" && \
    test "$(getcap /kube-ovn/vpc-egress-gateway-observer)" = "/kube-ovn/vpc-egress-gateway-observer cap_net_admin=eip"

RUN /kube-ovn/iptables-wrapper-installer.sh --no-sanity-check

WORKDIR /kube-ovn
EOF
}

@test "the fixture tracks the vendored chart version" {
    # Chart.yaml quotes the value.
    appversion=$(awk '$1 == "appVersion:" {gsub(/"/, "", $2); print $2}' "$CHART")
    if [ "$appversion" != "$UPSTREAM_VERSION" ]; then
        echo "FAIL: chart appVersion is $appversion, fixture is v$UPSTREAM_VERSION" >&2
        echo "Refresh upstream_dockerfile() from dist/images/Dockerfile at v$appversion." >&2
        return 1
    fi
}

@test "our Dockerfile copies everything upstream's does" {
    upstream_dockerfile | "$CHECK" "$OURS" -
}

@test "a binary upstream added and we did not is reported" {
    ours=$(mktemp)
    upstream=$(mktemp)
    upstream_dockerfile > "$upstream"
    grep -v 'kube-ovn-bfdd-supervisor' "$OURS" > "$ours"

    if "$CHECK" "$ours" "$upstream" 2>/dev/null; then
        echo "FAIL: a missing binary passed the check" >&2
        return 1
    fi
    if ! "$CHECK" "$ours" "$upstream" 2>&1 | grep -q 'kube-ovn-bfdd-supervisor'; then
        echo "FAIL: the report does not name the missing binary" >&2
        return 1
    fi
}

@test "a copy we make and upstream does not is reported" {
    ours=$(mktemp)
    upstream=$(mktemp)
    upstream_dockerfile > "$upstream"
    sed -e 's|^COPY --from=builder /source/dist/images/kube-ovn-cmd .*|&\nCOPY --from=builder /source/dist/images/kube-ovn-invented /kube-ovn/kube-ovn-invented|' "$OURS" > "$ours"

    if "$CHECK" "$ours" "$upstream" 2>/dev/null; then
        echo "FAIL: an extra copy passed the check" >&2
        return 1
    fi
    if ! "$CHECK" "$ours" "$upstream" 2>&1 | grep -q 'kube-ovn-invented'; then
        echo "FAIL: the report does not name the extra copy" >&2
        return 1
    fi
}

@test "COPY lines in the builder stage are ours alone and not compared" {
    # A builder-stage COPY, such as the patches a clone-and-patch build feeds
    # in, has no upstream counterpart. Reading it would make the check fail on
    # every run.
    ours=$(mktemp)
    upstream=$(mktemp)
    upstream_dockerfile > "$upstream"
    sed -e 's|^WORKDIR /source$|&\nCOPY extra-build-input /some/where|' "$OURS" > "$ours"
    if ! grep -q '^COPY extra-build-input ' "$ours"; then
        echo "FAIL: the builder-stage anchor is gone, nothing was injected" >&2
        return 1
    fi

    "$CHECK" "$ours" "$upstream"
}

@test "a destination that differs is reported even when the source matches" {
    ours=$(mktemp)
    upstream=$(mktemp)
    upstream_dockerfile > "$upstream"
    sed -e 's|/kube-ovn/kube-ovn-daemon$|/kube-ovn/kube-ovn-daemon-typo|' "$OURS" > "$ours"

    if "$CHECK" "$ours" "$upstream" 2>/dev/null; then
        echo "FAIL: a retargeted copy passed the check" >&2
        return 1
    fi
}

@test "the checker reads the file it is given and not the tree" {
    empty=$(mktemp)
    upstream=$(mktemp)
    upstream_dockerfile > "$upstream"
    printf 'FROM scratch\n' > "$empty"

    if "$CHECK" "$empty" "$upstream" 2>/dev/null; then
        echo "FAIL: a Dockerfile with no copies at all passed the check" >&2
        return 1
    fi
}
