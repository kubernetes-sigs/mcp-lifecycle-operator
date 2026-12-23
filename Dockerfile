# Generated from kubebuilder template:
# https://github.com/kubernetes-sigs/kubebuilder/blob/v4.11.1/pkg/plugins/golang/v4/scaffolds/internal/templates/dockerfile.go

# Build the manager binary
FROM --platform=${BUILDPLATFORM} golang:1.27.5 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the Go source (relies on .dockerignore to filter)
COPY . .

# Build
# the GOARCH has no default value to allow the binary to be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o manager ./cmd

# Build the manager binary with debug symbols
FROM golang:1.27.5 AS debug-builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -gcflags="all=-N -l" -o manager ./cmd

# Debug image with Delve
FROM golang:1.27.5 AS debug
RUN go install github.com/go-delve/delve/cmd/dlv@v1.26.3
WORKDIR /
COPY --from=debug-builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["dlv", "exec", "/manager", "--headless", "--listen=:40000", "--api-version=2", "--accept-multiclient", "--"]

# Use distroless as minimal base image to package the manager binary
# Refer to https://github.com/GoogleContainerTools/distroless for more details
FROM gcr.io/distroless/static:nonroot AS production
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]

# Build a coverage-instrumented manager binary for E2E code coverage (see #177).
# `go build -cover` instruments the main module's packages; at runtime the binary
# writes coverage data to $GOCOVERDIR. This image is for E2E runs only and is
# never shipped.
FROM --platform=${BUILDPLATFORM} golang:1.27.5 AS coverage-builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY . .

# The e2ecoverage build tag compiles cmd/coverage.go (the real coverage-flushing
# logic) in place of the production no-op stub, so the instrumented binary
# actually flushes counters to $GOCOVERDIR. See #177.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -cover -covermode=atomic -tags e2ecoverage -o manager ./cmd

# Coverage runtime image. Unlike the distroless production image, this uses a
# busybox base so that `kubectl cp` (which shells out to `tar` inside the
# container) can extract the collected coverage data from the running pod.
FROM busybox:1.38.0 AS coverage
WORKDIR /
COPY --from=coverage-builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]

# Code-mode data-plane images. They are built from the same module as the
# manager but ship as separate images, so executions never run through the
# operator and keep working while the operator is down.

# Build the code-mode dispatcher (execute_code MCP server).
FROM --platform=${BUILDPLATFORM} golang:1.27.5 AS dispatcher-builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o execute-code ./cmd/codemode-dispatcher

FROM gcr.io/distroless/static:nonroot AS dispatcher
WORKDIR /
COPY --from=dispatcher-builder /workspace/execute-code .
USER 65532:65532

ENTRYPOINT ["/execute-code"]

# Build the portable code-mode runner. The runner binary has no OpenShell
# dependency.
FROM --platform=${BUILDPLATFORM} golang:1.27.5 AS runner-builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY . .

# Output to /out/runner, not /workspace/runner: the latter is the source package
# directory, and `go build -o` into an existing directory fails (or nests the
# binary). /out keeps the binary path unambiguous for the COPY stage below.
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -o /out/runner ./runner

# The OpenShell sandbox runs the runner through /bin/sh and needs base64 to
# decode the script and sleep to keep the sandbox alive, so the runner image
# uses a UBI base instead of distroless. The tag is pinned like the other base
# images, and Dependabot keeps it current.
FROM registry.access.redhat.com/ubi9/ubi-minimal:9.9-1797914194 AS runner
COPY --from=runner-builder /out/runner /usr/local/bin/runner
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/runner"]
