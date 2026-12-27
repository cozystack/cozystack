# Kairos worker OS on Hadron: kubelet, kubeadm and
# containerd, joined to the tenant control plane by `kubeadm join` from the
# Kairos bootstrap provider. The Makefile builds one per Kubernetes minor in
# files/versions.yaml and turns it into a bootable disk with AuroraBoot.
# hadron and hadron-toolchain move together: the toolchain stage fetches what
# the hadron stage runs.
ARG HADRON_IMAGE=ghcr.io/kairos-io/hadron:v0.6.3@sha256:a5a4722531411b7dec68f5e2dae2ecd777616f6ca459f6e712ff492dfbf3410e
ARG HADRON_TOOLCHAIN_IMAGE=ghcr.io/kairos-io/hadron-toolchain:v0.6.3@sha256:d0204de8ede02e5cde551aed3ce3c6e78a9089d9f4eb29b52b1b5e9cc44cd435
ARG KAIROS_INIT_IMAGE=quay.io/kairos/kairos-init:v4.8.0@sha256:c2c46efef57e043e4573d9028f745989ea40fa1ab2b7c0925d244d231d7fb3fb

FROM ${KAIROS_INIT_IMAGE} AS kairos-init

# The upstream kubelet release binary links against glibc and Hadron is musl,
# so kubelet is built from source without cgo, with the Go toolchain its tree
# names, which go fetches through GOPROXY. The upstream kubeadm is static and
# is taken from the same release; the bootstrap provider refuses a join unless
# kubeadm's version equals the Machine's to the patch.
FROM --platform=$BUILDPLATFORM golang:1.27@sha256:3680233e3204827fbdc66088528ae6d4b3d034f51d03a99d454f6de034888244 AS kubelet
ARG GOPROXY
ARG KUBERNETES_VERSION
ARG TARGETARCH
WORKDIR /src
RUN test -n "${KUBERNETES_VERSION}" \
    && curl -fsSL "https://dl.k8s.io/release/${KUBERNETES_VERSION}/kubernetes-src.tar.gz" -o /tmp/src.tgz \
    && echo "$(curl -fsSL "https://dl.k8s.io/release/${KUBERNETES_VERSION}/kubernetes-src.tar.gz.sha512")  /tmp/src.tgz" | sha512sum -c - \
    && tar -xzf /tmp/src.tgz && rm /tmp/src.tgz
RUN export GOTOOLCHAIN="go$(cat .go-version)"; \
    CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH}" go build -trimpath \
      -ldflags "-s -w -X k8s.io/component-base/version.gitVersion=${KUBERNETES_VERSION} -X k8s.io/component-base/version.gitTreeState=clean" \
      -o /out/kubelet ./cmd/kubelet

FROM ${HADRON_TOOLCHAIN_IMAGE} AS fetch
ARG TARGETARCH
ARG KUBERNETES_VERSION
# Release assets on GitHub can be replaced after publication, so their
# digests are pinned here and bumped with the versions; containerd publishes no
# checksum for its unit file at all.
# renovate: datasource=github-releases depName=containerd/containerd
ARG CONTAINERD_VERSION=2.3.9
ARG CONTAINERD_SHA256_AMD64=f4bf30757586f83e8b8e5adb2cf1a2d4b0056108b3fa88308a324a52da1469b6
ARG CONTAINERD_SHA256_ARM64=57181c08cd11a694560635e597b112fdaa655af58c1238d9f47b9487a84269fb
ARG CONTAINERD_SERVICE_SHA256=1941362cbaa89dd591b99c32b050d82c583d3cd2e5fa63085d7017457ec5fca8
# renovate: datasource=github-releases depName=opencontainers/runc
ARG RUNC_VERSION=v1.5.4
ARG RUNC_SHA256_AMD64=cb3340bc6f990d86cb1bd0167f2e74fdf0c035238adac367960f623838f95a1c
ARG RUNC_SHA256_ARM64=bfe0d025eef4c1da81e025e8cca5cc542063ae166d0c870fa63ebee640ca8124
# renovate: datasource=github-releases depName=containernetworking/plugins
ARG CNI_PLUGINS_VERSION=v1.9.1
ARG CNI_PLUGINS_SHA256_AMD64=b98f74a0f8522f0a83867178729c1aa70f2158f90c45a2ca8fa791db1c76b303
ARG CNI_PLUGINS_SHA256_ARM64=56171987d3947707c3563db2f4001bccaf50fd63468611b9f3cbecb1375ee7ec
WORKDIR /dest
COPY --from=kubelet /out/kubelet usr/bin/
RUN case "${TARGETARCH}" in \
      amd64) containerd_sha="${CONTAINERD_SHA256_AMD64}" runc_sha="${RUNC_SHA256_AMD64}" cni_sha="${CNI_PLUGINS_SHA256_AMD64}" ;; \
      arm64) containerd_sha="${CONTAINERD_SHA256_ARM64}" runc_sha="${RUNC_SHA256_ARM64}" cni_sha="${CNI_PLUGINS_SHA256_ARM64}" ;; \
      *) echo "no pinned digests for ${TARGETARCH}" >&2; exit 1 ;; \
    esac && \
    mkdir -p usr/bin usr/sbin opt/cni/bin usr/lib/systemd/system && \
    curl -fL "https://dl.k8s.io/release/${KUBERNETES_VERSION}/bin/linux/${TARGETARCH}/kubeadm" -o usr/bin/kubeadm && \
    echo "$(curl -fsSL "https://dl.k8s.io/release/${KUBERNETES_VERSION}/bin/linux/${TARGETARCH}/kubeadm.sha512")  usr/bin/kubeadm" | sha512sum -c - && \
    chmod 0755 usr/bin/kubeadm && \
    curl -fL "https://github.com/containerd/containerd/releases/download/v${CONTAINERD_VERSION}/containerd-static-${CONTAINERD_VERSION}-linux-${TARGETARCH}.tar.gz" -o /tmp/containerd.tgz && \
    echo "${containerd_sha}  /tmp/containerd.tgz" | sha256sum -c - && \
    tar -xzf /tmp/containerd.tgz -C usr && \
    curl -fL "https://raw.githubusercontent.com/containerd/containerd/v${CONTAINERD_VERSION}/containerd.service" -o usr/lib/systemd/system/containerd.service && \
    echo "${CONTAINERD_SERVICE_SHA256}  usr/lib/systemd/system/containerd.service" | sha256sum -c - && \
    sed -i 's#/usr/local/bin/containerd#/usr/bin/containerd#' usr/lib/systemd/system/containerd.service && \
    curl -fL "https://github.com/opencontainers/runc/releases/download/${RUNC_VERSION}/runc.${TARGETARCH}" -o /tmp/runc && \
    echo "${runc_sha}  /tmp/runc" | sha256sum -c - && \
    install -m 0755 /tmp/runc usr/sbin/runc && \
    curl -fL "https://github.com/containernetworking/plugins/releases/download/${CNI_PLUGINS_VERSION}/cni-plugins-linux-${TARGETARCH}-${CNI_PLUGINS_VERSION}.tgz" -o /tmp/cni.tgz && \
    echo "${cni_sha}  /tmp/cni.tgz" | sha256sum -c - && \
    tar -xzf /tmp/cni.tgz -C opt/cni/bin

FROM ${HADRON_IMAGE} AS os
ARG KUBERNETES_VERSION
COPY --from=fetch /dest/ /
COPY rootfs/ /
# yip creates a missing parent directory from the file's mode plus owner
# execute (0644 gives 0744), so systemd-resolved could not enter a directory
# first created for a resolved.conf drop-in.
RUN systemctl enable containerd.service kubelet.service \
    && install -d -m 0755 /etc/systemd/resolved.conf.d

RUN --mount=type=bind,from=kairos-init,src=/kairos-init,dst=/kairos-init \
    /kairos-init --version "${KUBERNETES_VERSION}" --stage install

# cisHardening, on by default since kairos-init v4.4.0, sets loose rp_filter,
# router-advertisement and redirect sysctls and a kernel module blocklist; it
# stays off until those are checked against the CNI a tenant worker runs.
RUN --mount=type=bind,from=kairos-init,src=/kairos-init,dst=/kairos-init \
    /kairos-init --version "${KUBERNETES_VERSION}" --stage init --skip-step cisHardening

# A dynamically linked binary does not run on musl Hadron, which the node
# would only show when kubelet fails to start; refuse it at build time.
FROM --platform=$BUILDPLATFORM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6 AS static-check
RUN apk add --no-cache file
COPY --from=os /usr/bin/kubelet /usr/bin/kubeadm /check/
RUN set -eux; \
    for b in /check/kubelet /check/kubeadm; do \
      file "$b" | grep -q 'statically linked'; \
      if file "$b" | grep -q interpreter; then exit 1; fi; \
    done; \
    touch /static-ok

FROM os AS test
ARG KUBERNETES_VERSION
COPY --from=static-check /static-ok /tmp/
RUN set -eux; \
    for b in /usr/bin/kubelet /usr/bin/kubeadm; do \
      if out=$(ldd "$b" 2>&1); then echo "$b is dynamic: $out"; exit 1; fi; \
      echo "$out" | grep -q 'Not a valid dynamic program'; \
    done; \
    test "$(kubelet --version)" = "Kubernetes ${KUBERNETES_VERSION}"; \
    test "$(kubeadm version --output short)" = "${KUBERNETES_VERSION}"; \
    containerd --version; \
    runc --version | head -1; \
    test -x /opt/cni/bin/loopback; \
    for u in containerd.service kubelet.service; do systemctl is-enabled "$u"; done; \
    test -s /etc/kairos-release; \
    find /etc/systemd/resolved.conf.d -maxdepth 0 -type d -perm 0755 | grep -q .; \
    for s in 'EnvironmentFile=-/var/lib/kubelet/kubeadm-flags.env' 'EnvironmentFile=-/etc/sysconfig/kubelet' \
             '--kubeconfig=/etc/kubernetes/kubelet.conf' '$KUBELET_KUBEADM_ARGS'; do \
      grep -q -F -e "$s" /usr/lib/systemd/system/kubelet.service; \
    done; \
    ! command -v k3s

FROM os
