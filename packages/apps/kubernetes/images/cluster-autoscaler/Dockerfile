ARG builder_image=docker.io/library/golang:1.27@sha256:e432b43af23a9328d56a7c499be0476810aa344acbcf65fc7c455d4ff5a40602
ARG BASEIMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

FROM --platform=$BUILDPLATFORM ${builder_image} AS builder
ARG GOPROXY
ARG AUTOSCALER_VERSION

RUN git clone --filter=blob:none --depth=1 --sparse \
      --branch cluster-autoscaler-${AUTOSCALER_VERSION} \
      https://github.com/kubernetes/autoscaler /src/autoscaler \
 && git -C /src/autoscaler sparse-checkout set cluster-autoscaler

WORKDIR /src/autoscaler/cluster-autoscaler
COPY *.diff /patches/
RUN git -C /src/autoscaler apply /patches/*.diff

# Tests run on the build host; only the application is cross-compiled.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go test ./cloudprovider/clusterapi

ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    make build VERSION=${AUTOSCALER_VERSION} GOOS=${TARGETOS} GOARCH=${TARGETARCH}

FROM ${BASEIMAGE}
ARG TARGETARCH
COPY --from=builder /src/autoscaler/cluster-autoscaler/cluster-autoscaler-${TARGETARCH} /cluster-autoscaler
WORKDIR /
CMD ["/cluster-autoscaler"]
