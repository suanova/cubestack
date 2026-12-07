# Build args default to upstream; a cluster that cannot reach them mirrors the
# bases and overrides here (the operator's Dockerfile does the same).
ARG GOLANG_BASE=golang:1.27.3
ARG DISTROLESS_BASE=gcr.io/distroless/static:nonroot
FROM ${GOLANG_BASE} AS builder
ARG TARGETOS
ARG TARGETARCH
# proxy.golang.org is unreachable from the platform network without a proxy.
ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -a -o file-service ./cmd/file-service

FROM ${DISTROLESS_BASE}
WORKDIR /
COPY --from=builder /workspace/file-service .
# The service reads files owned by 1000:1000 and by 107:107 (the VM virtiofs
# identity), so it runs as root. It is not privileged: the chart adds the single
# DAC_OVERRIDE capability the service needs (see the chart for why).
USER 0:0
ENTRYPOINT ["/file-service"]
