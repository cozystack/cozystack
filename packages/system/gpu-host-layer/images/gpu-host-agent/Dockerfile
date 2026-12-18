# go-nvml loads the host driver's libnvidia-ml.so.1 with dlopen through cgo,
# so the binary links glibc and the runtime carries glibc too. The builder,
# its cross libc for a foreign TARGETARCH and the runtime are all Debian 13;
# the builder tag names trixie so that a bump cannot move it to the next one.
FROM --platform=$BUILDPLATFORM golang:1.27-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS builder
ARG GOPROXY
ARG TARGETARCH

RUN case "$TARGETARCH" in \
      amd64) triple=x86_64-linux-gnu; gcc=gcc-x86-64-linux-gnu ;; \
      arm64) triple=aarch64-linux-gnu; gcc=gcc-aarch64-linux-gnu ;; \
      *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac && \
    if [ "$(dpkg --print-architecture)" != "$TARGETARCH" ]; then \
      apt-get update && \
      apt-get install --yes --no-install-recommends "$gcc" "libc6-dev-$TARGETARCH-cross" && \
      rm -rf /var/lib/apt/lists/*; \
    fi && \
    echo "$triple-gcc" > /target-cc

WORKDIR /workspace

COPY go.mod go.sum ./
RUN for attempt in 1 2 3; do go mod download && break; [ "$attempt" = 3 ] && exit 1; sleep $((attempt * 10)); done

COPY cmd/gpu-host-agent cmd/gpu-host-agent/
COPY internal/gpuhost internal/gpuhost/

RUN CGO_ENABLED=1 GOOS=linux GOARCH=$TARGETARCH CC="$(cat /target-cc)" go build -trimpath -o /gpu-host-agent ./cmd/gpu-host-agent

FROM gcr.io/distroless/base-debian13@sha256:c2a088eab6618548f6f9077d9db72fe5a8ddc4829e20c7d4a93d1e1bd3105cec

COPY --from=builder /gpu-host-agent /gpu-host-agent

ENTRYPOINT ["/gpu-host-agent"]
