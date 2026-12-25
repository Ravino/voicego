#!/bin/sh
# install_release.sh — one-line online installer for VoiceGo release artifacts.
#
# Published as the `install.sh` release asset. It detects the host
# architecture (x86_64/amd64 or aarch64/arm64), selects the matching default
# (non-UPX) tarball, downloads it and SHA256SUMS from the same GitHub release,
# verifies the SHA-256, extracts to a temporary directory and runs the
# tarball's install.sh, forwarding arguments (per-user by default; --system,
# --prefix, --uninstall, ... are forwarded).
#
# Usage:
#   curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh
#   curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh -s -- --version 2.8.4
#   curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sudo sh -s -- --system
#
# Options consumed by this script (everything else is forwarded to the
# tarball's install.sh):
#   --version VER    release version/tag (e.g. 2.8.4, v2.8.4, voicego-v2.8.4);
#                    default: latest GitHub release
#   -h, --help       show this help
#
# Environment:
#   VOICEGO_VERSION   same as --version
#   VOICEGO_BASE_URL  releases root URL (default:
#                     https://github.com/Ravino/voicego/releases); tests can
#                     point it at a local file:// or HTTP mirror
#   TMPDIR            temporary directory root
#
# Requires: POSIX sh, curl, tar, sha256sum, uname.
set -eu
umask 022

DEFAULT_BASE_URL="https://github.com/Ravino/voicego/releases"

usage() {
    cat <<'EOF'
install.sh — download, verify and install a VoiceGo release tarball.

Usage:
  curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh
  curl -fsSL .../install.sh | sh -s -- [--version VER] [INSTALL.SH OPTIONS...]

Options consumed here:
  --version VER    release version/tag (e.g. 2.8.4, v2.8.4, voicego-v2.8.4);
                   default: latest GitHub release
  -h, --help       show this help

All other arguments are forwarded to the tarball's install.sh:
  (per-user default into ~/.local, --system, --prefix DIR, --config-dir DIR,
   --systemd-dir DIR, --no-units, --uninstall, --purge-config)

Environment:
  VOICEGO_VERSION   same as --version
  VOICEGO_BASE_URL  releases root URL (default:
                    https://github.com/Ravino/voicego/releases)
  TMPDIR            temporary directory root

The script supports x86_64/amd64 and aarch64/arm64 Linux release artifacts
and always selects the default (non-UPX) tarball for the host architecture.
It verifies SHA-256 against the release's SHA256SUMS before extracting and
running the installer.
EOF
}

die() {
    echo "install.sh: error: $*" >&2
    exit 1
}

VERSION="${VOICEGO_VERSION:-}"
BASE_URL="${VOICEGO_BASE_URL:-${DEFAULT_BASE_URL}}"

while [ "$#" -gt 0 ]; do
    case "$1" in
        --version)
            [ "$#" -ge 2 ] || die "--version needs a value"
            VERSION="$2"
            shift 2
            ;;
        --version=*)
            VERSION="${1#--version=}"
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        --)
            shift
            break
            ;;
        *)
            break
            ;;
    esac
done

for tool in curl tar sha256sum uname mktemp; do
    command -v "${tool}" >/dev/null 2>&1 || die "required tool not found: ${tool}"
done

if [ -n "${VERSION}" ]; then
    VERSION="${VERSION#voicego-}"
    VERSION="${VERSION#v}"
    [ -n "${VERSION}" ] || die "empty version"
    case "${VERSION}" in
        *[!A-Za-z0-9.+_~-]*) die "version contains unsupported characters: ${VERSION}" ;;
    esac
    ASSET_DIR="${BASE_URL%/}/download/voicego-v${VERSION}"
else
    ASSET_DIR="${BASE_URL%/}/latest/download"
fi

os="$(uname -s)"
[ "${os}" = "Linux" ] || die "unsupported operating system '${os}' (Linux only)"
machine="$(uname -m)"
case "${machine}" in
    x86_64|amd64) arch="amd64" ;;
    aarch64|arm64) arch="arm64" ;;
    *)
        die "unsupported architecture '${machine}' (only x86_64/amd64 and aarch64/arm64 release artifacts are published)"
        ;;
esac

tmp=""
cleanup() {
    if [ -n "${tmp}" ] && [ -d "${tmp}" ]; then
        rm -rf "${tmp}"
    fi
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

tmp="$(mktemp -d "${TMPDIR:-/tmp}/voicego-install.XXXXXX")" || die "failed to create temporary directory"

download() {
    url=$1
    dest=$2
    case "${url}" in
        file://*) curl -fsSL -o "${dest}" "${url}" ;;
        *) curl -fsSL --retry 3 --retry-delay 2 -o "${dest}" "${url}" ;;
    esac
}

sums="${tmp}/SHA256SUMS"
if ! download "${ASSET_DIR}/SHA256SUMS" "${sums}"; then
    die "failed to download ${ASSET_DIR}/SHA256SUMS"
fi

sum_line="$(awk -v ver="${VERSION}" -v arch="${arch}" '
    BEGIN { re = "^voicego-[A-Za-z0-9.+_~-]+-linux-" arch "\\.tar\\.gz$" }
    {
        hash = $1
        name = $2
        sub(/^\*/, "", name)
        if (name ~ re) {
            if (ver != "" && name != "voicego-" ver "-linux-" arch ".tar.gz") next
            print hash " " name
            n++
        }
    }
    END { if (n != 1) exit 1 }
' "${sums}")" || die "could not find a unique default ${arch} tarball in ${ASSET_DIR}/SHA256SUMS"
hash="${sum_line%% *}"
tar_name="${sum_line#* }"
case "${hash}" in
    *[!0-9a-fA-F]*) die "invalid SHA-256 in SHA256SUMS: ${hash}" ;;
esac
[ "${#hash}" -eq 64 ] || die "invalid SHA-256 in SHA256SUMS: ${hash}"
case "${tar_name}" in
    *"-linux-${arch}.tar.gz") ;;
    *) die "unexpected tarball name in SHA256SUMS: ${tar_name}" ;;
esac
case "${tar_name}" in
    */*|*..*|*[!A-Za-z0-9._+-]*) die "unsafe tarball name in SHA256SUMS: ${tar_name}" ;;
esac

tarball="${tmp}/${tar_name}"
if ! download "${ASSET_DIR}/${tar_name}" "${tarball}"; then
    die "failed to download ${ASSET_DIR}/${tar_name}"
fi

actual="$(sha256sum "${tarball}" | awk '{print $1}')"
expected="$(printf '%s' "${hash}" | tr 'A-F' 'a-f')"
actual="$(printf '%s' "${actual}" | tr 'A-F' 'a-f')"
if [ "${actual}" != "${expected}" ]; then
    echo "install.sh: error: SHA-256 mismatch for ${tar_name}" >&2
    echo "  expected: ${expected}" >&2
    echo "  actual:   ${actual}" >&2
    exit 1
fi

tar -xzf "${tarball}" -C "${tmp}" || die "failed to extract ${tar_name}"
top="${tar_name%.tar.gz}"
installer="${tmp}/${top}/install.sh"
[ -f "${installer}" ] || die "extracted tarball is missing ${top}/install.sh"

if [ -x "${installer}" ]; then
    exec_status=0
    "${installer}" "$@" || exec_status=$?
else
    command -v bash >/dev/null 2>&1 || die "tarball installer requires bash"
    exec_status=0
    bash "${installer}" "$@" || exec_status=$?
fi
exit "${exec_status}"
