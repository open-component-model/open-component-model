# syntax=docker/dockerfile:1@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e

# ClamAV scanner service image of Open Delivery Gear: the clamav-scanner binary
# and the clamscan and freshclam executables it runs. Build context: the
# bindings/go module root, as for the controller Dockerfile, whose stages this
# file follows.

# Build the clamav-scanner binary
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
# GOFIPS140 in the project root .env, passed in by `task docker-build/clamav-scanner`.
ARG GOFIPS140
# Cross-compiled on the build platform; the caches are shared with the other
# image builds of this module and locked, see the controller Dockerfile.
# GOTOOLCHAIN=local: build with the image's Go only; a toolchain mismatch with
# go.mod fails instead of downloading another toolchain.
RUN --mount=type=cache,target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 GOTOOLCHAIN=local GOFIPS140="${GOFIPS140:?GOFIPS140 build arg is required, see root .env}" GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o clamav-scanner ./kubernetes/controller/cmd/clamav-scanner

# Upstream ClamAV release, for the target platform: the Debian-based image without
# signatures (the tags without "-debian" are Alpine-based and exist for amd64
# only). Same release as CLAMAV_VERSION in the project root .env (Renovate group
# "ClamAV"; `task docker-build/clamav-scanner` fails if they diverge). clamscan
# and freshclam are third-party builds that are linked dynamically and not
# against the Go Cryptographic Module: the FIPS statement of this image covers
# /clamav-scanner only (.github/workflows/image-scan.yml).
FROM clamav/clamav:1.5.5_base-debian@sha256:ef1f3c00021476174e1218ee50b19b5b5c958296525d5e63fc053c9381fff0da AS clamav

# What clamscan and freshclam need at run time, collected from the ClamAV image
# into /runtime: the two executables, the shared libraries they are linked
# against, the dynamic loader, the character set conversions of the C library
# and the certificate ClamAV verifies the signatures of its database with; and,
# under /usr/share, the copyright notices and licence texts of all of them.
# Nothing else of the ClamAV image reaches the final image: no shell, no package
# manager, no package database.
#
# Left out on purpose: libclamunrar, the module ClamAV loads to unpack RAR
# archives. It is under the UnRAR licence, which this image does not
# redistribute. clamscan therefore does not unpack RAR archives; the scanner
# reports every RAR archive among the scanned files as not scanned.
#
# The stage runs on the build platform and only reads the files of the target
# platform (readelf instead of ldd), so that it needs no emulation.
FROM --platform=${BUILDPLATFORM} golang:1.27.4@sha256:205c7636d74e0ffbe3d007162df7d74f859f5a8c8322dfb9f907977686c126cf AS runtime
RUN --mount=type=bind,from=clamav,source=/,target=/clamav <<'EOF'
#!/bin/bash
set -euo pipefail
root=/clamav
out=/runtime

# resolve <path in the image>: the file a path leads to, following links inside
# the image, also absolute ones.
resolve() {
  local path="$1" target
  while [[ -L "${root}${path}" ]]; do
    target="$(readlink "${root}${path}")"
    if [[ "${target}" == /* ]]; then path="${target}"; else path="$(dirname "${path}")/${target}"; fi
  done
  [[ -f "${root}${path}" ]] || { echo "ERROR: ${1} leads to no file in the ClamAV image" >&2; exit 1; }
  printf '%s' "${path}"
}

# library <soname>: where the dynamic loader finds a library in the image.
library() {
  local candidate
  for candidate in "${root}/usr/lib/${1}" "${root}"/usr/lib/*-linux-gnu/"${1}"; do
    if [[ -e "${candidate}" || -L "${candidate}" ]]; then printf '%s' "${candidate#"${root}"}"; return; fi
  done
  echo "ERROR: library ${1} is not in the ClamAV image" >&2; exit 1
}

install -d "${out}/usr/local/bin" "${out}/usr/lib" "${out}/etc/clamav/certs"
pending=()
for tool in clamscan freshclam; do
  install -m 0755 "${root}$(resolve "/usr/bin/${tool}")" "${out}/usr/local/bin/${tool}"
  pending+=("${out}/usr/local/bin/${tool}")
done

# The libraries, flat in /usr/lib under the names they are asked for by: a
# directory the loader of both platforms searches.
declare -A copied=()
# The files of the image that were copied, for their copyright notices.
sources=()
needed=()
while (( ${#pending[@]} + ${#needed[@]} > 0 )); do
  for soname in "${needed[@]}"; do
    [[ -z "${copied[${soname}]:-}" ]] || continue
    copied[${soname}]=1
    source="$(resolve "$(library "${soname}")")"
    install -m 0644 "${root}${source}" "${out}/usr/lib/${soname}"
    sources+=("${source}")
    pending+=("${out}/usr/lib/${soname}")
  done
  needed=()
  for file in "${pending[@]}"; do
    while IFS= read -r soname; do needed+=("${soname}"); done \
      < <(readelf -d "${file}" | sed -n 's/.*(NEEDED).*\[\(.*\)\]$/\1/p')
  done
  pending=()
done

# The dynamic loader: a file of one name on every platform, /usr/lib/ld.so, so
# that the executables of the image are the same list everywhere; the path the
# executables of the platform ask for is a link to it.
interpreter="$(readelf -l "${out}/usr/local/bin/clamscan" | sed -n 's/.*program interpreter: \(.*\)\]$/\1/p')"
[[ -n "${interpreter}" ]] || { echo "ERROR: clamscan names no dynamic loader" >&2; exit 1; }
install -m 0755 "${root}$(resolve "${interpreter}")" "${out}/usr/lib/ld.so"
rm -f "${out}/usr/lib/$(basename "${interpreter}")"
install -d "${out}$(dirname "${interpreter}")"
ln -s /usr/lib/ld.so "${out}${interpreter}"

# The character set conversions of the C library, which ClamAV uses to read
# text in other encodings; the library loads them from this directory.
for gconv in "${root}"/usr/lib/*-linux-gnu/gconv; do
  target="${out}${gconv#"${root}"}"
  install -d "${target}"
  cp -rL "${gconv}/." "${target}/"
  find "${target}" -type d -exec chmod 0755 {} +
  find "${target}" -type f -exec chmod 0644 {} +
done

install -m 0644 "${root}"/etc/clamav/certs/* "${out}/etc/clamav/certs/"

# The copyright notices of what was copied. A library of the distribution has
# the notice of its Debian package, which the package lists of the image name;
# the libraries no package owns are ClamAV's own, as are the two executables.
declare -A packages=()
clamav=(clamscan freshclam)
for source in "${sources[@]}"; do
  list="$(grep -lxF -e "${source}" -e "${source#/usr}" "${root}"/var/lib/dpkg/info/*.list | head -n 1 || true)"
  if [[ -z "${list}" ]]; then clamav+=("$(basename "${source}")"); continue; fi
  package="$(basename "${list}" .list)"
  packages[${package%%:*}]=1
done
for package in "${!packages[@]}"; do
  install -D -m 0644 "${root}$(resolve "/usr/share/doc/${package}/copyright")" "${out}/usr/share/doc/${package}/copyright"
done
# The licence texts those notices refer to.
install -d "${out}/usr/share/common-licenses"
for licence in "${root}"/usr/share/common-licenses/*; do
  install -m 0644 "${root}$(resolve "${licence#"${root}"}")" "${out}/usr/share/common-licenses/$(basename "${licence}")"
done
install -d "${out}/usr/share/doc/clamav"
cat > "${out}/usr/share/doc/clamav/copyright" <<NOTICE
ClamAV

Files of this image built from ClamAV: ${clamav[*]}

They are taken unchanged from the image of the ClamAV project that the
Dockerfile of this image names (clamav/clamav, <version>_base-debian), which
builds them from the sources at https://github.com/Cisco-Talos/clamav, tag
clamav-<version>.

Copyright (C) 2013-2025 Cisco Systems, Inc. and/or its affiliates.
Copyright (C) 2007-2013 Sourcefire, Inc.

ClamAV is free software under the GNU General Public License, version 2:
/usr/share/common-licenses/GPL-2. libclammspack is libmspack, which ClamAV
bundles, under the GNU Lesser General Public License, version 2.1:
/usr/share/common-licenses/LGPL-2.1. The notices of the further third-party
code inside ClamAV are in the COPYING directory of its sources.

The module of ClamAV for RAR archives (libclamunrar, UnRAR licence) is not
part of this image.
NOTICE
chmod 0644 "${out}/usr/share/doc/clamav/copyright"
EOF

# Garden Linux FIPS image: source of the CA bundle for the TLS connections of
# the scanner service and of freshclam (signature database downloads), which the
# final image copies by its path so nothing else from this image reaches it.
FROM --platform=${BUILDPLATFORM} ghcr.io/gardenlinux/gardenlinux/fips:1877.25@sha256:74ae1f81d0723434024f591d8c2872852201b99b9f18c0fbe10221b16e60e01d AS certs

# clamav-scanner is static. clamscan and freshclam are not: the image carries the
# libraries and the loader collected above, and nothing else of a distribution.
FROM scratch
# scratch defines no PATH; the ClamAV driver looks up clamscan and freshclam on PATH.
ENV PATH=/usr/local/bin
COPY --from=certs /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /workspace/clamav-scanner /clamav-scanner
COPY --from=runtime /runtime/ /
# scratch sets no HOME, which resolves to / and is not writable by the nonroot
# user, so point it at /tmp. The scanner keeps the signature database
# (<tmp>/clamav unless cacheDir is configured), uploads and unpacked content
# there (os.TempDir()); scratch has no /tmp, and WORKDIR creates it owned by
# USER, so only UID 65532 can write to it. The chart mounts volumes there.
ENV HOME=/tmp
USER 65532:65532
WORKDIR /tmp
WORKDIR /

# scratch has nothing a health check could run; the chart defines Kubernetes
# liveness and readiness probes, and Kubernetes ignores HEALTHCHECK.
HEALTHCHECK NONE

ENTRYPOINT ["/clamav-scanner"]
CMD ["--ocm-config=/etc/ocm/config.yaml"]
