# NVIDIA layer on a Kairos worker OS image: open kernel modules built against
# the Hadron kernel the base runs, the driver's glibc userspace in a side
# prefix, and nvidia-ctk for the CDI hooks of the tenant gpu-operator. The node
# then looks like a Talos worker with the NVIDIA extensions to that addon:
# driver root /, nvidia-ctk in /usr/local/bin, /dev/char links made by the host.
#
# The driver is not fetched here. Pass the NVIDIA .run installer as the named
# build context `nvidia` and its file name in NVIDIA_RUN: the data-center
# driver for passthrough, or the vGPU guest (grid) driver. A grid image is
# licensed software and stays in a private registry.
#
#   docker buildx build images/kairos-worker-nvidia --platform linux/amd64 \
#     --build-context nvidia=<dir with the .run> \
#     --build-arg NVIDIA_RUN=NVIDIA-Linux-x86_64-595.91.07-grid.run --target test
#
# The licensed target adds the vGPU license: the client configuration token as
# the build secret nvidia-client-token, and FeatureType.
#
# BASE_IMAGE and HADRON_TOOLCHAIN_IMAGE must be the same Hadron release, or the
# modules do not match the kernel; the test stage checks that they do.
ARG BASE_IMAGE=ghcr.io/cozystack/cozystack/kairos-worker-base-v1.35:v1.6.0-kairos.1@sha256:e595069a1083b6b91aab773fdf1d0cbe2743074cae801fb0fb5853154db8456e
ARG HADRON_TOOLCHAIN_IMAGE=ghcr.io/kairos-io/hadron-toolchain:v0.5.3@sha256:61d118d11bf07bd5716a67be91e9254e4316b8bbfcaf32d2451d4b3247cbe244
ARG GLIBC_IMAGE=ubuntu:24.04@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18

# The installer is a glibc program, so it is unpacked, not run, and on a glibc
# system.
FROM ${GLIBC_IMAGE} AS driver
ARG NVIDIA_RUN
RUN --mount=type=bind,from=nvidia,source=.,target=/src \
    test -n "${NVIDIA_RUN}" \
    && sh "/src/${NVIDIA_RUN}" --extract-only --target /driver > /dev/null \
    && test -d /driver/kernel-open

FROM --platform=$BUILDPLATFORM ${HADRON_TOOLCHAIN_IMAGE} AS modules
# The toolchain builds for the kernel it runs on, so the recipe is amd64 to
# amd64 only; fail early instead of building modules for the wrong kernel.
ARG BUILDARCH
ARG TARGETARCH
RUN test "${BUILDARCH}" = amd64 && test "${TARGETARCH}" = amd64
# kbuild reads ARCH, and the toolchain exports ARCH=x86-64, which it does not
# know.
ENV ARCH=x86_64
WORKDIR /build
RUN kver=$(cat /usr/share/kernel-misc/kernel-version) \
    && tarball="linux-${kver}.tar.xz" \
    && curl -fsSL --retry 5 --retry-all-errors --connect-timeout 30 "https://cdn.kernel.org/pub/linux/kernel/v${kver%%.*}.x/${tarball}" -o "${tarball}" \
    && curl -fsSL --retry 5 --retry-all-errors --connect-timeout 30 "https://cdn.kernel.org/pub/linux/kernel/v${kver%%.*}.x/sha256sums.asc" \
       | awk -v f="${tarball}" '$2 == f {print $1 "  " f}' > sum \
    && test -s sum && sha256sum -c sum \
    && tar -xf "${tarball}" && rm "${tarball}" sum && mv "linux-${kver}" linux
WORKDIR /build/linux
# The base kernel signed its modules with a key that was thrown away after its
# build, so these modules stay unsigned. They load, tainting the kernel, on a
# VM without Secure Boot, which is how the pool's VMs boot.
RUN cp /usr/share/kernel-misc/kernel-config .config \
    && ./scripts/config --disable MODULE_SIG --disable MODULE_SIG_ALL --disable MODULE_SIG_FORCE \
    && make -s olddefconfig \
    && make -s -j"$(nproc)" modules_prepare \
    && cp /usr/share/kernel-misc/Module.symvers .
COPY --from=driver /driver/kernel-open /build/kernel-open
WORKDIR /build/kernel-open
RUN kr=$(cat /usr/share/kernel-misc/kernel-release) \
    && { make -j"$(nproc)" SYSSRC=/build/linux SYSOUT=/build/linux modules > /build/make.log 2>&1 \
         || { grep -E -m 40 'error' /build/make.log; tail -n 40 /build/make.log; exit 1; }; } \
    && mkdir -p "/out/usr/lib/modules/${kr}/updates" \
    && cp ./*.ko "/out/usr/lib/modules/${kr}/updates/"

FROM ${GLIBC_IMAGE} AS userspace
ARG NVIDIA_CONTAINER_TOOLKIT_VERSION=1.19.0
ARG NVIDIA_CONTAINER_TOOLKIT_SHA256=871fafb9888cd9a9f1a2140a48def2416da02d71227cef68ebeec38115ad390b
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends ca-certificates curl > /dev/null
COPY --from=driver /driver /driver
# The compute libraries only: the graphics ones need X11 and GTK. NVIDIA's
# binaries and libraries need glibc. glibc and the libraries go to
# /usr/libc/lib, which only the glibc loader reads through /etc/ld.so.conf, so
# the musl system does not see them. The glibc ldconfig goes to
# /sbin/ldconfig, which the CDI update-ldcache hook runs.
RUN set -eu; o=/out; d=/driver; v=$(ls "$d"/libcuda.so.*.* | sed 's#.*/libcuda\.so\.##'); \
    mkdir -p $o/usr/libc/lib $o/usr/bin $o/usr/lib/nvidia/gridd $o/usr/lib/firmware/nvidia/$v $o/etc; \
    for b in nvidia-smi nvidia-persistenced nvidia-modprobe nvidia-debugdump nvidia-cuda-mps-control nvidia-cuda-mps-server nvidia-gridd; do \
      [ -e "$d/$b" ] && install -m 0755 "$d/$b" $o/usr/bin/; \
    done; \
    for l in libcuda libnvidia-ml libnvidia-ptxjitcompiler libnvidia-nvvm libnvidia-gpucomp libnvidia-tls \
             libnvidia-allocator libnvidia-cfg libnvidia-opencl libnvidia-sandboxutils libnvidia-rtcore \
             libnvoptix libcudadebugger libnvcuvid libnvidia-encode; do \
      [ -e "$d/$l.so.$v" ] || continue; \
      cp "$d/$l.so.$v" $o/usr/libc/lib/; \
      ln -sf "$l.so.$v" "$o/usr/libc/lib/$l.so.1"; \
      ln -sf "$l.so.1" "$o/usr/libc/lib/$l.so"; \
    done; \
    for f in libnvidia-nvvm70.so.4 libnvidia-api.so.1; do [ -e "$d/$f" ] && cp "$d/$f" $o/usr/libc/lib/; done; \
    [ -e $o/usr/libc/lib/libnvidia-nvvm.so.$v ] && ln -sf libnvidia-nvvm.so.$v $o/usr/libc/lib/libnvidia-nvvm.so.4; \
    if [ -e "$d/libFlxCore64.so.2018.02" ]; then \
      cp "$d/libFlxCore64.so.2018.02" $o/usr/lib/nvidia/gridd/; \
      ln -sf libFlxCore64.so.2018.02 $o/usr/lib/nvidia/gridd/libFlxCore64.so; \
      install -D -m 0644 "$d/init-scripts/systemd/nvidia-gridd.service" $o/usr/lib/systemd/system/nvidia-gridd.service; \
    fi; \
    cp "$d"/firmware/*.bin $o/usr/lib/firmware/nvidia/$v/; \
    curl -fsSL --retry 5 --retry-all-errors --connect-timeout 30 "https://github.com/NVIDIA/nvidia-container-toolkit/releases/download/v${NVIDIA_CONTAINER_TOOLKIT_VERSION}/nvidia-container-toolkit_${NVIDIA_CONTAINER_TOOLKIT_VERSION}_deb_amd64.tar.gz" -o /tmp/tk.tgz; \
    echo "${NVIDIA_CONTAINER_TOOLKIT_SHA256}  /tmp/tk.tgz" | sha256sum -c - > /dev/null; \
    tar -xzf /tmp/tk.tgz -C /tmp --wildcards '*/nvidia-container-toolkit-base_*_amd64.deb'; \
    dpkg-deb -x /tmp/release-*/packages/*/amd64/nvidia-container-toolkit-base_*_amd64.deb /tmp/tk; \
    install -m 0755 /tmp/tk/usr/bin/nvidia-ctk /tmp/tk/usr/bin/nvidia-cdi-hook /tmp/tk/usr/bin/nvidia-container-runtime $o/usr/bin/; \
    cp -L /lib64/ld-linux-x86-64.so.2 $o/usr/lib/; \
    resolve() { LD_LIBRARY_PATH=$o/usr/libc/lib:$o/usr/lib/nvidia/gridd ldd $o/usr/bin/* $o/usr/libc/lib/*.so.* $o/usr/lib/nvidia/gridd/*.so.* 2>/dev/null || true; }; \
    for dep in $(resolve | awk '$3 ~ /^\/(usr\/)?lib\/x86_64-linux-gnu\// {print $3}' | sort -u); do cp -L "$dep" $o/usr/libc/lib/; done; \
    if resolve | grep 'not found'; then exit 1; fi; \
    echo /usr/libc/lib > $o/etc/ld.so.conf; \
    ldconfig -r $o -f /etc/ld.so.conf; \
    cp /sbin/ldconfig.real /ldconfig

FROM ${BASE_IMAGE} AS gpu
COPY --from=modules /out/ /
COPY --from=userspace /out/ /
COPY rootfs/ /
# Hadron releases differ in where /sbin points, so the copy follows the link.
# gpu-operator runs its own pods under the RuntimeClass nvidia, so containerd
# gets a runtime of that name.
RUN --mount=type=bind,from=userspace,source=/ldconfig,target=/tmp/ldconfig \
    install -m 0755 /tmp/ldconfig /sbin/ldconfig \
    && depmod "$(ls /usr/lib/modules | head -n 1)" \
    && printf '%s\n' \
         "" \
         "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.nvidia]" \
         "  runtime_type = 'io.containerd.runc.v2'" \
         "" \
         "[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.nvidia.options]" \
         "  BinaryName = '/usr/bin/nvidia-container-runtime'" \
         "  SystemdCgroup = true" \
         >> /etc/containerd/config.toml \
    && systemctl enable nvidia-driver.service nvidia-persistenced.service \
    && if [ -e /usr/lib/systemd/system/nvidia-gridd.service ]; then systemctl enable nvidia-gridd.service; fi

FROM gpu AS test
RUN --mount=type=bind,source=test.sh,target=/test.sh sh /test.sh

FROM gpu AS licensed
ARG NVIDIA_FEATURE_TYPE=4
RUN --mount=type=secret,id=nvidia-client-token,required=true \
    test -e /usr/lib/systemd/system/nvidia-gridd.service \
    && install -d -m 0755 /etc/nvidia/ClientConfigToken \
    && install -m 0744 /run/secrets/nvidia-client-token /etc/nvidia/ClientConfigToken/client_configuration_token.tok \
    && printf 'FeatureType=%s\n' "${NVIDIA_FEATURE_TYPE}" > /etc/nvidia/gridd.conf

FROM licensed AS test-licensed
RUN --mount=type=bind,source=test.sh,target=/test.sh sh /test.sh licensed

FROM gpu
