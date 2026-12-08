ARG VERSION=v1.6.1
ARG SOURCE_SHA256=04e119a6c9cda1b17fde7148f61da4e5e5fa345bd744b2b8d67ec786ac8c1d28
ARG UPSTREAM_DIGEST=sha256:e45b6409b2afcca9d53256860445ce0a339900defa26ba7fbcc6a03255d1899a

# The binary links glibc through cgo (go-nvml loads libnvidia-ml.so.1 with
# dlopen), so the builder must not carry a newer glibc than the upstream
# runtime it is copied into; both are Debian 13 with glibc 2.41. The builder
# runs on the target platform, because cross-compiling cgo needs a cross
# toolchain the golang image does not have.
FROM golang:1.27@sha256:e432b43af23a9328d56a7c499be0476810aa344acbcf65fc7c455d4ff5a40602 AS builder
ARG GOPROXY
ARG VERSION
ARG SOURCE_SHA256

WORKDIR /workspace
RUN curl --fail --silent --show-error --location -o /tmp/source.tar.gz https://github.com/NVIDIA/kubevirt-gpu-device-plugin/archive/refs/tags/${VERSION}.tar.gz && \
    echo "${SOURCE_SHA256}  /tmp/source.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/source.tar.gz --strip-components=1 && rm /tmp/source.tar.gz

# The patches carry go.mod and go.sum but not vendor/, which would add tens of
# thousands of lines of go-nvml to this tree; vendor/ is regenerated from the
# patched go.sum instead.
COPY patches /patches
RUN git apply /patches/*.diff && go mod vendor

# go build never compiles a _test.go, so nothing else runs the tests of the
# packages the patches touch. The list is read into a variable first: a for
# loop drops the exit status of a command substitution, so a patch git cannot
# read would leave the list empty and the step green.
RUN files=$(git apply --numstat /patches/*.diff) || exit 1; \
    for dir in $(printf '%s\n' "$files" | cut -f3 | grep '\.go$' | xargs -r -n1 dirname | sort -u); do \
      (cd "$dir" && go test .) || exit 1; \
    done

RUN CGO_ENABLED=1 go build -trimpath -o nvidia-kubevirt-gpu-device-plugin ./cmd

# The upstream image keeps its pci.ids database and entrypoint. The notices are
# replaced too, because the patches add go-nvml to them.
FROM nvcr.io/nvidia/kubevirt-gpu-device-plugin:${VERSION}@${UPSTREAM_DIGEST}
COPY --from=builder /workspace/nvidia-kubevirt-gpu-device-plugin /usr/bin/nvidia-kubevirt-gpu-device-plugin
COPY --from=builder /workspace/THIRD_PARTY_NOTICES.md /licenses/THIRD_PARTY_NOTICES.md
