# go-nvml loads the host driver's libnvidia-ml.so.1 with dlopen through cgo,
# so the binary links glibc: the builder runs on the target platform, since
# the golang image has no cross toolchain, and the runtime carries glibc too.
# Both are Debian 13.
FROM golang:1.27@sha256:e432b43af23a9328d56a7c499be0476810aa344acbcf65fc7c455d4ff5a40602 AS builder
ARG GOPROXY

WORKDIR /workspace

COPY go.mod go.sum ./
RUN for attempt in 1 2 3; do go mod download && break; [ "$attempt" = 3 ] && exit 1; sleep $((attempt * 10)); done

COPY cmd/gpu-host-agent cmd/gpu-host-agent/
COPY internal/gpuhost internal/gpuhost/

RUN CGO_ENABLED=1 go build -trimpath -o /gpu-host-agent ./cmd/gpu-host-agent

FROM gcr.io/distroless/base-debian13@sha256:c2a088eab6618548f6f9077d9db72fe5a8ddc4829e20c7d4a93d1e1bd3105cec

COPY --from=builder /gpu-host-agent /gpu-host-agent

ENTRYPOINT ["/gpu-host-agent"]
