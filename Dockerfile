# syntax=docker/dockerfile:1

# Build the manager binary natively on the build host ($BUILDPLATFORM) and
# cross-compile it for the requested target platform ($TARGETOS/$TARGETARCH).
# This avoids running the Go toolchain under QEMU emulation for linux/arm64.
FROM --platform=$BUILDPLATFORM golang:1.27 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY cmd/manager/main.go cmd/manager/main.go
COPY api/ api/
COPY internal/ internal/

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o manager ./cmd/manager

# Use distroless as minimal base image to package the manager binary.
# The final stage contains no RUN instructions, so the target-platform base
# image never has to execute under emulation either.
FROM gcr.io/distroless/static:nonroot
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
