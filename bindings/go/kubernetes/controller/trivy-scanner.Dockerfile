# syntax=docker/dockerfile:1@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e

# Trivy scanner service image of Open Delivery Gear: the trivy-scanner binary
# and the trivy executable it runs. Build context: the bindings/go module root,
# as for the controller Dockerfile, whose stages this file follows.

# Build the trivy-scanner binary
FROM --platform=${BUILDPLATFORM} golang:1.27.4@sha256:205c7636d74e0ffbe3d007162df7d74f859f5a8c8322dfb9f907977686c126cf AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    go mod download

# Copy the whole bindings/go module source: the scanner service is a package
# inside this module and imports sibling binding packages.
COPY . .

# Go Cryptographic Module version (FIPS 140-3). Required; the source of truth is
# GOFIPS140 in the project root .env, passed in by `task docker-build/trivy-scanner`.
ARG GOFIPS140
# Cross-compiled on the build platform; the caches are shared with the other
# image builds of this module and locked, see the controller Dockerfile.
# GOTOOLCHAIN=local: build with the image's Go only; a toolchain mismatch with
# go.mod fails instead of downloading another toolchain.
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOTOOLCHAIN=local GOFIPS140="${GOFIPS140:?GOFIPS140 build arg is required, see root .env}" GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o trivy-scanner ./kubernetes/controller/cmd/trivy-scanner

# Upstream Trivy release, for the target platform. Same release as TRIVY_VERSION
# in the project root .env (Renovate group "Trivy"; `task docker-build/trivy-scanner`
# fails if they diverge). The binary is static. It is a third-party build that is
# not linked against the Go Cryptographic Module: the FIPS statement of this
# image covers /trivy-scanner only (.github/workflows/image-scan.yml).
FROM aquasec/trivy:0.76.2@sha256:8f6bb947dbc528902e11f2f5be52f7b519f6a39d5d148f41166f2040499768fb AS trivy

# Garden Linux FIPS image: source of the CA bundle for the TLS connections of
# the scanner service and of trivy (vulnerability database downloads), which the
# final image copies by its path so nothing else from this image reaches it.
FROM --platform=${BUILDPLATFORM} ghcr.io/gardenlinux/gardenlinux/fips:1877.25@sha256:74ae1f81d0723434024f591d8c2872852201b99b9f18c0fbe10221b16e60e01d AS certs

# trivy-scanner and trivy are static, so the image needs no libc.
FROM scratch
# scratch defines no PATH; the Trivy driver looks up trivy on PATH.
ENV PATH=/usr/local/bin
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /workspace/trivy-scanner /trivy-scanner
COPY --from=trivy /usr/local/bin/trivy /usr/local/bin/trivy
# scratch sets no HOME, which resolves to / and is not writable by the nonroot
# user, so point it at /tmp. The scanner keeps the vulnerability databases
# (<tmp>/trivy unless cacheDir is configured), uploads and extracted content
# there (os.TempDir()); scratch has no /tmp, and WORKDIR creates it owned by
# USER, so only UID 65532 can write to it. The chart mounts volumes there.
ENV HOME=/tmp
USER 65532:65532
WORKDIR /tmp
WORKDIR /

# scratch has nothing a health check could run; the chart defines Kubernetes
# liveness and readiness probes, and Kubernetes ignores HEALTHCHECK.
HEALTHCHECK NONE

ENTRYPOINT ["/trivy-scanner"]
CMD ["--ocm-config=/etc/ocm/config.yaml"]
