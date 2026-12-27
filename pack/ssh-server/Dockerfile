# Static Go SSH server staging image for GPUStack Instances.
# Build target: the default final FROM scratch stage; builder compiles cmd/gpustack-sshd.
# Platforms: linux/amd64 and linux/arm64.
# Run from the repository root:
#   PACKAGE_ARCH=amd64 PACKAGE_TAG=dev make package ssh-server
# Set PACKAGE_NAMESPACE to select the image namespace; PACKAGE_PUSH=true publishes.

ARG GO_VERSION="1.27.3"
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine3.24 AS builder

ARG TARGETOS
ARG TARGETARCH
ARG GPUSTACK_GIT_VERSION="dev"
ARG GPUSTACK_GIT_COMMIT="HEAD"

WORKDIR /src

# Copy module manifests, local replace directories, and gpustack-sshd sources.
COPY go.mod go.sum ./
COPY staging/ ./staging/
COPY cmd/gpustack-sshd/ ./cmd/gpustack-sshd/
COPY pkg/sshserver/ ./pkg/sshserver/

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath \
      -ldflags="-s -w -X main.version=${GPUSTACK_GIT_VERSION} -X main.gitCommit=${GPUSTACK_GIT_COMMIT}" \
      -o /gpustack-sshd ./cmd/gpustack-sshd

FROM scratch
COPY --from=builder /gpustack-sshd /gpustack-sshd
ENTRYPOINT ["/gpustack-sshd"]
