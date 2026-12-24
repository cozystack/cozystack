ARG VERSION=v1.20.2
ARG SOURCE_SHA256=2d9dd9697bf59dc592053734ac0dffe63892fc3e1a4d1fd28e1f44a0c5a49916
ARG UPSTREAM_DIGEST=sha256:2939231d0d3e3ebddcd80fffa168b7ddcc78fdf0dc864d1c8c126ff523c54f01
ARG CILIUM_BUILDER_IMAGE=quay.io/cilium/cilium-builder:e631dcf9a2cbbeb01852013a0262d045e9b23d72@sha256:03c3cd535844e38e9fe61f6715d5991446bb93c8ef5ce60169e8fa4f5c5afbfe

# The proxy patch changes the Go agent as well as BPF source, so patching files
# in the upstream runtime is not enough. Build the complete patched source with
# the exact builder upstream pins for this tag, then install it over the pinned
# upstream runtime, which retains its matching Envoy and auxiliary binaries.
FROM --platform=$BUILDPLATFORM ${CILIUM_BUILDER_IMAGE} AS builder
ARG VERSION
ARG SOURCE_SHA256

WORKDIR /go/src/github.com/cilium/cilium
RUN curl --fail --silent --show-error --location -o /tmp/source.tar.gz https://github.com/cilium/cilium/archive/refs/tags/${VERSION}.tar.gz && \
    echo "${SOURCE_SHA256}  /tmp/source.tar.gz" | sha256sum -c - && \
    tar -xzf /tmp/source.tar.gz --strip-components=1 && rm /tmp/source.tar.gz

COPY patches /patches
RUN git apply /patches/*.diff

ENV GOFLAGS=-mod=vendor

# go build never compiles _test.go files. Test every changed Go package once on
# the build platform before the cross-compiled image build; an empty list runs
# nothing, and reading it before the loop preserves git apply's exit status.
RUN files=$(git apply --numstat /patches/*.diff) || exit 1; \
    for dir in $(printf '%s\n' "$files" | cut -f3 | grep '\.go$' | xargs -r -n1 dirname | sort -u); do \
      (cd "$dir" && go test .) || exit 1; \
    done

ARG TARGETOS
ARG TARGETARCH
RUN make GOARCH=${TARGETARCH} \
    DESTDIR=/tmp/install/${TARGETOS}/${TARGETARCH} \
    PKG_BUILD=1 NOSTRIP=1 \
    build-container install-container-binary

FROM quay.io/cilium/cilium:${VERSION}@${UPSTREAM_DIGEST}
ARG TARGETOS
ARG TARGETARCH
COPY --from=builder /tmp/install/${TARGETOS}/${TARGETARCH}/ /
