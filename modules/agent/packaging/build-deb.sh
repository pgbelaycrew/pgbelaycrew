#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# Build pgbelaycrew-agent Linux artifacts for amd64 and arm64.
# Version is read from modules/agent/VERSION.
#
# Supported formats:
#   deb       — Debian/Ubuntu
#   rpm       — RHEL/Fedora/CentOS/Rocky/Alma/SUSE
#   apk       — Alpine
#   archlinux — Arch (.pkg.tar.zst)
#   tgz       — generic linux tarball (.tar.gz)
#
# Docker mode (default): only `docker` is required on the host. Cross-
# compilation runs in a golang container, packaging in goreleaser/nfpm,
# tarballing reuses the golang image.
#
# Native mode (--no-docker): requires `go`, `nfpm`, and `tar` on PATH.
#
# Usage:
#   build-deb.sh                                  # all formats × all arches
#   build-deb.sh --formats deb,rpm                # explicit formats
#   build-deb.sh --formats apk --arch arm64       # one combination
#   build-deb.sh --arch amd64,arm64               # explicit arches
#   build-deb.sh --no-docker                      # use host toolchain
#   build-deb.sh --with-walg                      # bundle wal-g binary
#   build-deb.sh --with-walg --walg-version v3.0.5
#
# WAL-G bundle: --with-walg downloads the wal-g binary from the project's
# GitHub releases and ships it at /usr/local/bin/wal-g (matches the default
# walg.binary_path in agent.toml.example). The bundled artifact uses the
# package name "pgbelaycrew-agent-bundle" so the plain and bundled variants
# don't clash on upgrade. Override the source with:
#   WALG_VERSION       (default: "latest", resolved via the GitHub API)
#   WALG_URL_TEMPLATE  (default GitHub release, 24.04, pg flavor)
#                      placeholders: @VERSION@ @ARCH@  (arch is amd64|aarch64)
#
# Output (under modules/agent/dist/):
#   pgbelaycrew-agent[-bundle]_<ver>_<arch>.deb
#   pgbelaycrew-agent[-bundle]-<ver>-<rel>.<rpmarch>.rpm
#   pgbelaycrew-agent[-bundle]_<ver>_<arch>.apk
#   pgbelaycrew-agent[-bundle]-<ver>-<rel>-<archarch>.pkg.tar.zst
#   pgbelaycrew-agent[-bundle]_<VERSION>_linux_<arch>.tar.gz

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
AGENT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
DIST_DIR="${AGENT_DIR}/dist"
BUILD_DIR="${DIST_DIR}/build"
ARCHIVE_DIR="${BUILD_DIR}/archive"
NFPM_CFG_DIR="${DIST_DIR}/nfpm"

PACKAGE="pgbelaycrew-agent"
GO_IMAGE="${GO_IMAGE:-golang:1.24-bookworm}"
NFPM_IMAGE="${NFPM_IMAGE:-goreleaser/nfpm:latest}"

NFPM_FORMATS="deb rpm apk archlinux"
ALL_FORMATS="deb,rpm,apk,archlinux,tgz"
ALL_ARCHES="amd64,arm64"

FORMATS="${ALL_FORMATS}"
ARCHES="${ALL_ARCHES}"
USE_DOCKER=1
WITH_WALG=0
WALG_VERSION="${WALG_VERSION:-latest}"
# Default URL template lives in its own variable: embedding it directly in a
# ${VAR:-default} expansion breaks because the first '}' inside the default
# closes the parameter expansion early.
# Asset naming requires wal-g v3.0.8+ (older releases used
# wal-g-pg-ubuntu-<distro>-<arch> and shipped no 24.04 aarch64 build);
# override WALG_URL_TEMPLATE if pinning an older WALG_VERSION.
WALG_DEFAULT_URL='https://github.com/wal-g/wal-g/releases/download/@VERSION@/wal-g-pg-24.04-@ARCH@.tar.gz'
WALG_URL_TEMPLATE="${WALG_URL_TEMPLATE:-$WALG_DEFAULT_URL}"
WALG_RELEASES_API="${WALG_RELEASES_API:-https://api.github.com/repos/wal-g/wal-g/releases/latest}"

usage() { sed -n '2,41p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

# --- Argument parsing --------------------------------------------------------
while [[ $# -gt 0 ]]; do
    case "$1" in
        --formats)              FORMATS="$2"; shift 2 ;;
        --formats=*)            FORMATS="${1#*=}"; shift ;;
        --arch|--arches)        ARCHES="$2"; shift 2 ;;
        --arch=*|--arches=*)    ARCHES="${1#*=}"; shift ;;
        --no-docker)            USE_DOCKER=0; shift ;;
        --docker)               USE_DOCKER=1; shift ;;
        --with-walg)            WITH_WALG=1; shift ;;
        --walg-version)         WALG_VERSION="$2"; shift 2 ;;
        --walg-version=*)       WALG_VERSION="${1#*=}"; shift ;;
        --walg-url)             WALG_URL_TEMPLATE="$2"; shift 2 ;;
        --walg-url=*)           WALG_URL_TEMPLATE="${1#*=}"; shift ;;
        -h|--help)              usage; exit 0 ;;
        *)
            echo "error: unknown argument: $1" >&2
            usage >&2
            exit 1
            ;;
    esac
done

if [[ "${WITH_WALG}" == "1" ]]; then
    PKG_NAME="${PACKAGE}-bundle"
else
    PKG_NAME="${PACKAGE}"
fi

IFS=',' read -ra FORMAT_LIST <<< "${FORMATS}"
IFS=',' read -ra ARCH_LIST   <<< "${ARCHES}"

for f in "${FORMAT_LIST[@]}"; do
    case "${f}" in
        deb|rpm|apk|archlinux|tgz) ;;
        *) echo "error: invalid format '${f}' (expected: deb, rpm, apk, archlinux, tgz)" >&2; exit 1 ;;
    esac
done
for a in "${ARCH_LIST[@]}"; do
    case "${a}" in
        amd64|arm64) ;;
        *) echo "error: invalid arch '${a}' (expected: amd64, arm64)" >&2; exit 1 ;;
    esac
done

contains() { local needle="$1"; shift; for x in "$@"; do [[ "$x" == "$needle" ]] && return 0; done; return 1; }

NEED_NFPM=0
NEED_TAR=0
for f in "${FORMAT_LIST[@]}"; do
    case "${f}" in
        tgz) NEED_TAR=1 ;;
        *)   NEED_NFPM=1 ;;
    esac
done

# --- Read VERSION ------------------------------------------------------------
VERSION_FILE="${AGENT_DIR}/VERSION"
if [[ ! -f "${VERSION_FILE}" ]]; then
    echo "error: VERSION file not found at ${VERSION_FILE}" >&2
    exit 1
fi
VERSION="$(tr -d '[:space:]' < "${VERSION_FILE}")"
if [[ -z "${VERSION}" ]]; then
    echo "error: VERSION file is empty" >&2
    exit 1
fi

# rpm and apk reject '-' in Version:. Replace with '.' so a single sanitized
# version works across all four nfpm formats. release stays at "1" (numeric,
# required by apk). The original VERSION is still used in the tarball name.
PKG_VERSION="${VERSION//-/.}"
PKG_RELEASE="1"

COMMIT="$(git -C "${AGENT_DIR}" rev-parse --short HEAD 2>/dev/null || echo unknown)"
BUILD_DATE="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# --- Tooling check -----------------------------------------------------------
if [[ "${USE_DOCKER}" == "1" ]]; then
    if ! command -v docker >/dev/null 2>&1; then
        echo "error: docker is required (or use --no-docker)" >&2
        exit 1
    fi
else
    command -v go >/dev/null 2>&1 || { echo "error: 'go' required for --no-docker mode" >&2; exit 1; }
    [[ "${NEED_NFPM}" == "1" ]] && { command -v nfpm >/dev/null 2>&1 || { echo "error: 'nfpm' required" >&2; exit 1; }; }
    [[ "${NEED_TAR}" == "1" ]]  && { command -v tar  >/dev/null 2>&1 || { echo "error: 'tar' required" >&2; exit 1; }; }
fi

if [[ "${WITH_WALG}" == "1" ]]; then
    command -v curl >/dev/null 2>&1 || { echo "error: 'curl' required for --with-walg" >&2; exit 1; }
    command -v tar  >/dev/null 2>&1 || { echo "error: 'tar' required for --with-walg" >&2; exit 1; }
fi

mkdir -p "${BUILD_DIR}" "${NFPM_CFG_DIR}" "${ARCHIVE_DIR}" "${DIST_DIR}"

# --- Docker / native runners -------------------------------------------------
in_go() {
    if [[ "${USE_DOCKER}" == "1" ]]; then
        docker run --rm \
            -v "${AGENT_DIR}:/work" \
            -w /work \
            --user "$(id -u):$(id -g)" \
            -e GOCACHE=/tmp/go-cache \
            -e GOMODCACHE=/tmp/go-modcache \
            -e HOME=/tmp \
            "$@"
    else
        ( cd "${AGENT_DIR}" && env "$@" )
    fi
}

# --- WAL-G download ----------------------------------------------------------
# Maps our arch label to the one used in the WAL-G release filename.
walg_release_arch() {
    case "$1" in
        amd64) echo "amd64" ;;
        arm64) echo "aarch64" ;;
        *)     echo "error: walg_release_arch: unsupported arch '$1'" >&2; exit 1 ;;
    esac
}

# Resolve WALG_VERSION=latest by querying the GitHub releases API for the
# wal-g project. Runs once per invocation; safe to call multiple times.
resolve_walg_version() {
    [[ "${WALG_VERSION}" != "latest" ]] && return 0
    echo "==> Resolving latest wal-g release (${WALG_RELEASES_API})"
    local resolved
    resolved="$(curl -fsSL "${WALG_RELEASES_API}" \
        | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' \
        | head -n1)"
    if [[ -z "${resolved}" ]]; then
        echo "error: could not resolve latest wal-g version from ${WALG_RELEASES_API}" >&2
        echo "       (pin a version with --walg-version vX.Y.Z if you've hit the GitHub API rate limit)" >&2
        exit 1
    fi
    WALG_VERSION="${resolved}"
    echo "==> Using wal-g ${WALG_VERSION}"
}

# Download (and cache) the wal-g binary for the given arch, then stage it
# next to the agent binary so nfpm/tar can pick it up with a relative path.
download_walg() {
    local arch="$1"
    local walg_arch
    walg_arch="$(walg_release_arch "${arch}")"
    local cache_dir="${DIST_DIR}/walg-cache"
    local cached="${cache_dir}/wal-g-${WALG_VERSION}-${arch}"
    mkdir -p "${cache_dir}"

    if [[ ! -x "${cached}" ]]; then
        local url="${WALG_URL_TEMPLATE//@VERSION@/${WALG_VERSION}}"
        url="${url//@ARCH@/${walg_arch}}"
        echo "==> Downloading wal-g ${WALG_VERSION} ${arch} from ${url}"

        local tmp="${cache_dir}/.dl-${WALG_VERSION}-${arch}"
        rm -f "${tmp}"
        curl -fSL --retry 3 --retry-delay 2 -o "${tmp}" "${url}"

        if gzip -t "${tmp}" 2>/dev/null; then
            local extract_dir="${cache_dir}/.extract-${WALG_VERSION}-${arch}"
            rm -rf "${extract_dir}"
            mkdir -p "${extract_dir}"
            tar -xzf "${tmp}" -C "${extract_dir}"
            local found
            found="$(find "${extract_dir}" -type f \( -name 'wal-g' -o -name 'wal-g-*' \) | head -n1)"
            if [[ -z "${found}" ]]; then
                echo "error: no wal-g binary found inside ${url}" >&2
                exit 1
            fi
            install -m 0755 "${found}" "${cached}"
            rm -rf "${extract_dir}" "${tmp}"
        else
            install -m 0755 "${tmp}" "${cached}"
            rm -f "${tmp}"
        fi
    else
        echo "==> wal-g ${WALG_VERSION} ${arch} (cached)"
    fi

    install -m 0755 "${cached}" "${BUILD_DIR}/${arch}/wal-g"
}

# --- Build helpers -----------------------------------------------------------
go_build() {
    local arch="$1"
    local out_rel="dist/build/${arch}/${PACKAGE}"
    local ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildDate=${BUILD_DATE}"

    mkdir -p "${BUILD_DIR}/${arch}"

    echo "==> go build linux/${arch}"
    if [[ "${USE_DOCKER}" == "1" ]]; then
        docker run --rm \
            -v "${AGENT_DIR}:/work" \
            -w /work \
            --user "$(id -u):$(id -g)" \
            -e CGO_ENABLED=0 -e GOOS=linux -e GOARCH="${arch}" \
            -e GOCACHE=/tmp/go-cache -e GOMODCACHE=/tmp/go-modcache -e HOME=/tmp \
            "${GO_IMAGE}" \
            go build -trimpath -ldflags "${ldflags}" -o "/work/${out_rel}" ./cmd/agent
    else
        ( cd "${AGENT_DIR}" && \
          CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
          go build -trimpath -ldflags "${ldflags}" -o "${out_rel}" ./cmd/agent )
    fi
}

nfpm_package() {
    local cfg_rel="$1" packager="$2"

    if [[ "${USE_DOCKER}" == "1" ]]; then
        docker run --rm \
            -v "${AGENT_DIR}:/work" \
            -w /work \
            --user "$(id -u):$(id -g)" \
            "${NFPM_IMAGE}" \
            package --config "${cfg_rel}" --packager "${packager}" --target dist/
    else
        ( cd "${AGENT_DIR}" && \
          nfpm package --config "${cfg_rel}" --packager "${packager}" --target dist/ )
    fi
}

# --- nfpm config generator ---------------------------------------------------
# One config per (arch, format) so each packager gets its native paths
# (systemd location, apparmor vs selinux, depends) without nfpm `overrides`.
write_nfpm_cfg() {
    local arch="$1" fmt="$2"
    local cfg="${NFPM_CFG_DIR}/nfpm-${arch}-${fmt}.yaml"

    local systemd_dst depends_yaml extra_contents
    case "${fmt}" in
        deb)
            systemd_dst="/lib/systemd/system/${PACKAGE}.service"
            depends_yaml=$'  - adduser\n  - systemd'
            # No AppArmor profile: path-based mediation broke the agent in
            # production three ways with zero audit trail — fcntl locks on
            # the SQLite store, flock on the PID file, and connect() to the
            # PG socket inside the systemd sandbox (namespace path
            # resolution). The hardened systemd unit remains the supported
            # confinement. postinst.sh unloads any profile left behind by
            # older packages.
            extra_contents=""
            ;;
        rpm)
            systemd_dst="/usr/lib/systemd/system/${PACKAGE}.service"
            depends_yaml=$'  - shadow-utils\n  - systemd'
            extra_contents=$'  - src: packaging/selinux/pgbelaycrew-agent.te\n    dst: /usr/share/pgbelaycrew/selinux/pgbelaycrew-agent.te\n    file_info:\n      mode: 0644'
            ;;
        apk)
            # Alpine: BusyBox provides adduser/addgroup; no hard deps. Some
            # Alpine systems run systemd, but most use OpenRC — operator
            # ships an init.d script if needed.
            systemd_dst="/lib/systemd/system/${PACKAGE}.service"
            depends_yaml=""
            extra_contents=""
            ;;
        archlinux)
            systemd_dst="/usr/lib/systemd/system/${PACKAGE}.service"
            depends_yaml=$'  - systemd'
            extra_contents=""
            ;;
        *)
            echo "error: write_nfpm_cfg: unsupported format '${fmt}'" >&2
            exit 1
            ;;
    esac

    local description
    if [[ "${WITH_WALG}" == "1" ]]; then
        description=$'  Local agent for pgBelayCrew: wraps WAL-G, runs verifications,\n  orchestrates restores under control of a remote console.\n  This bundle ships the wal-g binary at /usr/local/bin/wal-g (version '"${WALG_VERSION}"$').'
    else
        description=$'  Local agent for pgBelayCrew: wraps WAL-G, runs verifications,\n  orchestrates restores under control of a remote console.'
    fi

    {
        cat <<EOF
name: ${PKG_NAME}
arch: ${arch}
platform: linux
version: ${PKG_VERSION}
release: ${PKG_RELEASE}
section: admin
priority: optional
maintainer: pgBelayCrew maintainers <ops@pgbelaycrew.io>
vendor: pgBelayCrew
homepage: https://pgbelaycrew.io
license: Apache-2.0
description: |
${description}
EOF
        if [[ -n "${depends_yaml}" ]]; then
            printf 'depends:\n%s\n' "${depends_yaml}"
        fi
        cat <<EOF
contents:
  - src: dist/build/${arch}/${PACKAGE}
    dst: /usr/bin/${PACKAGE}
    file_info:
      mode: 0755
  - src: systemd/pgbelaycrew-agent.service
    dst: ${systemd_dst}
    file_info:
      mode: 0644
  - src: packaging/sql/observer-role.sql
    dst: /usr/share/pgbelaycrew/observer-role.sql
    file_info:
      mode: 0644
  - src: packaging/sql/restore-point-wrapper.sql
    dst: /usr/share/pgbelaycrew/restore-point-wrapper.sql
    file_info:
      mode: 0644
  - src: packaging/agent.toml.example
    dst: /usr/share/pgbelaycrew/agent.toml.example
    file_info:
      mode: 0644
EOF
        if [[ "${WITH_WALG}" == "1" ]]; then
            cat <<EOF
  - src: dist/build/${arch}/wal-g
    dst: /usr/local/bin/wal-g
    file_info:
      mode: 0755
EOF
        fi
        if [[ -n "${extra_contents}" ]]; then
            printf '%s\n' "${extra_contents}"
        fi
        cat <<EOF
scripts:
  postinstall: packaging/postinst.sh
  preremove: packaging/prerm.sh
  postremove: packaging/postrm.sh
EOF
    } > "${cfg}"

    echo "${cfg}"
}

# --- Tarball builder ---------------------------------------------------------
# Produces a versioned wrapper directory with the binary at the root and
# supporting files at their project-relative paths.
build_tarball() {
    local arch="$1"
    local wrapper="${PKG_NAME}_${VERSION}_linux_${arch}"
    local stage="${ARCHIVE_DIR}/${wrapper}"
    local out="${DIST_DIR}/${wrapper}.tar.gz"

    rm -rf "${stage}"
    mkdir -p "${stage}/systemd" "${stage}/packaging/sql"

    install -m 0755 "${BUILD_DIR}/${arch}/${PACKAGE}" "${stage}/${PACKAGE}"
    if [[ "${WITH_WALG}" == "1" ]]; then
        install -m 0755 "${BUILD_DIR}/${arch}/wal-g" "${stage}/wal-g"
    fi

    [[ -f "${AGENT_DIR}/README.md" ]] && cp "${AGENT_DIR}/README.md" "${stage}/"
    for lic in LICENSE LICENSE.md LICENSE.txt; do
        [[ -f "${AGENT_DIR}/${lic}" ]] && cp "${AGENT_DIR}/${lic}" "${stage}/"
    done
    cp "${AGENT_DIR}/systemd/pgbelaycrew-agent.service"        "${stage}/systemd/"
    cp "${AGENT_DIR}/packaging/sql/observer-role.sql"          "${stage}/packaging/sql/"
    cp "${AGENT_DIR}/packaging/sql/restore-point-wrapper.sql"  "${stage}/packaging/sql/"
    cp "${AGENT_DIR}/packaging/agent.toml.example"             "${stage}/packaging/"
    # The tarball install path reuses the same postinst/postrm scripts the
    # native packages run, via install-tarball.sh at the wrapper root.
    install -m 0755 "${AGENT_DIR}/packaging/install-tarball.sh" "${stage}/install.sh"
    install -m 0755 "${AGENT_DIR}/packaging/postinst.sh"        "${stage}/packaging/postinst.sh"
    install -m 0755 "${AGENT_DIR}/packaging/prerm.sh"           "${stage}/packaging/prerm.sh"
    install -m 0755 "${AGENT_DIR}/packaging/postrm.sh"          "${stage}/packaging/postrm.sh"

    echo "==> tar ${out#${AGENT_DIR}/}"
    if [[ "${USE_DOCKER}" == "1" ]]; then
        docker run --rm \
            -v "${AGENT_DIR}:/work" \
            -w /work \
            --user "$(id -u):$(id -g)" \
            "${GO_IMAGE}" \
            tar --owner=0 --group=0 --numeric-owner \
                -czf "dist/${wrapper}.tar.gz" \
                -C "dist/build/archive" "${wrapper}"
    else
        local tar_owner_flags=()
        if tar --owner=0 --group=0 -cf /dev/null --files-from=/dev/null 2>/dev/null; then
            tar_owner_flags=(--owner=0 --group=0 --numeric-owner)
        fi
        tar "${tar_owner_flags[@]}" \
            -czf "${out}" \
            -C "${ARCHIVE_DIR}" "${wrapper}"
    fi
}

# --- Build binaries ----------------------------------------------------------
echo "==> Building ${PKG_NAME} ${VERSION} (pkg version=${PKG_VERSION} release=${PKG_RELEASE})"
if [[ "${WITH_WALG}" == "1" ]]; then
    resolve_walg_version
fi
for arch in "${ARCH_LIST[@]}"; do
    go_build "${arch}"
    if [[ "${WITH_WALG}" == "1" ]]; then
        download_walg "${arch}"
    fi
done

# --- Package -----------------------------------------------------------------
for arch in "${ARCH_LIST[@]}"; do
    for fmt in "${FORMAT_LIST[@]}"; do
        if [[ "${fmt}" == "tgz" ]]; then
            build_tarball "${arch}"
        else
            cfg_abs="$(write_nfpm_cfg "${arch}" "${fmt}")"
            cfg_rel="${cfg_abs#${AGENT_DIR}/}"
            echo "==> Packaging ${PKG_NAME} ${arch} ${fmt}"
            nfpm_package "${cfg_rel}" "${fmt}"
        fi
    done
done

echo "==> Done. Artifacts:"
{
    ls -1 "${DIST_DIR}"/*.deb         2>/dev/null
    ls -1 "${DIST_DIR}"/*.rpm         2>/dev/null
    ls -1 "${DIST_DIR}"/*.apk         2>/dev/null
    ls -1 "${DIST_DIR}"/*.pkg.tar.zst 2>/dev/null
    ls -1 "${DIST_DIR}"/*.tar.gz      2>/dev/null
} | sed 's/^/    /' || true
