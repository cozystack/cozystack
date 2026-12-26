# syntax = docker/dockerfile:experimental@sha256:600e5c62eedff338b3f7a0850beb7c05866e0ef27b2d2e8c02aa468e78496ff5
ARG VERSION="1.17.4"
ARG BASE_TAG=v$VERSION

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f as builder
ARG GOPROXY

ARG TAG="v1.17.4"
ARG TARGETARCH
RUN git clone --branch ${TAG} --depth 1 https://github.com/kubeovn/kube-ovn /source

WORKDIR /source

# Upstream hardcodes GOARCH in each target: build-go is amd64 only, and
# build-go-arm is its arm64 twin minus the `go mod tidy` and the test-server
# binary, which this image never copies.
RUN case "$TARGETARCH" in \
      amd64) make build-go ;; \
      arm64) go mod tidy && make build-go-arm ;; \
      *) echo "unsupported TARGETARCH=${TARGETARCH:-<empty>}" >&2; exit 1 ;; \
    esac

WORKDIR /source/dist/images

# copied from kube-ovn's dist/images/Dockerfile at the tag in ARG TAG
FROM kubeovn/kube-ovn-base:$BASE_TAG AS setcap

COPY --from=builder /source/dist/images/*.sh /kube-ovn/
COPY --from=builder /source/dist/images/ovn-db-check.py /kube-ovn/ovn-db-check.py
COPY --from=builder /source/dist/images/kubectl-ko /kube-ovn/kubectl-ko
COPY --from=builder /source/dist/images/kubectl-ko-node-agent /kube-ovn/kubectl-ko-node-agent
COPY --from=builder /source/dist/images/01-kube-ovn.conflist /kube-ovn/01-kube-ovn.conflist

COPY --from=builder /source/dist/images/kube-ovn /kube-ovn/kube-ovn
COPY --from=builder /source/dist/images/kube-ovn-acl-sample /kube-ovn/kube-ovn-acl-sample
COPY --from=builder /source/dist/images/kube-ovn-acl-sample /kube-ovn/kube-ovn-acl-sample-listener
COPY --from=builder /source/dist/images/kube-ovn-cmd /kube-ovn/kube-ovn-cmd
COPY --from=builder /source/dist/images/kube-ovn-bfdd-supervisor /kube-ovn/kube-ovn-bfdd-supervisor
COPY --from=builder /source/dist/images/kube-ovn-daemon /kube-ovn/kube-ovn-daemon
COPY --from=builder /source/dist/images/kube-ovn-tproxy /kube-ovn/kube-ovn-tproxy
COPY --chmod=0111 --from=builder /source/dist/images/kube-ovn-nm-helper /kube-ovn/kube-ovn-nm-helper
COPY --from=builder /source/dist/images/kube-ovn-ipsec /kube-ovn/kube-ovn-ipsec
COPY --from=builder /source/dist/images/kube-ovn-controller /kube-ovn/kube-ovn-controller
COPY --from=builder /source/dist/images/vpc-egress-gateway-observer /kube-ovn/vpc-egress-gateway-observer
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

COPY --chmod=0644 --from=builder /source/dist/images/logrotate/* /etc/logrotate.d/
COPY --from=builder /source/dist/images/grace_stop_ovn_controller /usr/share/ovn/scripts/grace_stop_ovn_controller
COPY --chmod=0644 --from=builder /source/dist/images/THIRD-PARTY-NOTICES /usr/share/doc/kube-ovn/THIRD-PARTY-NOTICES
COPY --chmod=0644 --from=builder /source/dist/images/licenses /usr/share/doc/kube-ovn/licenses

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
