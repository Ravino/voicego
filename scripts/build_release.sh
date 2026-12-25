#!/bin/bash
# build_release.sh — build one voicego release variant (default or upx) stage,
# optionally UPX-pack binaries, and produce the release tarball/.deb (via
# packaging/build_packages.sh when present, otherwise a built-in fallback).
#
# Stage contract:
#   <repo>/build/release/voicego-<artifact-version>-linux-<arch>[-upx]/
#     usr/bin/voicegod
#     usr/bin/voicego                 (control/plugin CLI, static pure Go)
#     usr/bin/voicego-plugin
#     usr/libexec/voicego/voicego-engine-espeak-ng
#     usr/share/voicego/engines/espeak-ng/plugin.json  (core engine metadata)
#     usr/share/doc/voicego/{INSTALL.md,PLUGIN_CONTRACT.md,PLUGIN_DEV.md,PLUGIN_SDK.md,ENGINE_CONTRACT.md,SPEC_V2.md}
#     usr/share/doc/voicego/examples/...
#     usr/share/voicego/build-info.txt
#   plus (when packaging/build_packages.sh exists) its overlays:
#     etc/voicego/..., usr/lib/systemd/user/..., usr/share/doc/voicego/...
#   Artifacts land in <repo>/build/release/:
#     default: voicego-<artifact-version>-linux-<arch>.tar.gz
#              voicego_<deb-version>_<arch>.deb
#     upx:     voicego-<artifact-version>-linux-<arch>-upx.tar.gz
#              voicego-upx_<deb-version>_<arch>.deb
#     voicego-<artifact-version>-src.tar.gz   (tracked git source snapshot;
#                                              shared by both variants, skipped
#                                              with SKIP_SOURCE_SNAPSHOT=1)
#     SHA256SUMS
#
# Builds:
#   - voicegod with -tags alsa_real,jack_real,pipewire_real (links NO TTS
#     library and NO hard libpipewire — the PipeWire sink dlopens
#     libpipewire-0.3.so.0 at runtime; invariant checked by
#     scripts/verify_ldd.sh stage mode before UPX);
#   - the core engine plugin espeak-ng with its espeak_ng_real tag (classic
#     espeak, RHVoice and piper are optional out-of-core per-user plugins built
#     separately and are not part of the core release);
#   - cmd/voicego (voicego control/plugin CLI; CGO disabled, -trimpath, no
#     TTS/audio libraries, -X main.version=<VERSION>) staged as usr/bin/voicego,
#     plus the core engine metadata packaging/metadata/espeak-ng/plugin.json
#     staged as usr/share/voicego/engines/espeak-ng/plugin.json;
#   - cmd/voicego-plugin (developer CLI; CGO disabled, -trimpath, no TTS/audio
#     libraries) staged as usr/bin/voicego-plugin;
#   - developer docs + examples source from the checkout (also re-overlaid by
#     packaging/build_packages.sh with docs/Orca/systemd examples);
#   - a deterministic tracked-source snapshot voicego-<artifact-version>-src.tar.gz
#     (git archive HEAD on a clean tree; a dirty local dry-run snapshots the
#     working tree and records source_snapshot_dirty=1) for building
#     third-party plugins. The snapshot has no vendored modules: offline
#     builds need a warm Go module cache.
#
# Flags: -trimpath, -ldflags "-s -w -X voicego/internal/server.versionOverride=<VERSION>".
# UPX (default off) packs every staged executable with `upx --best --lzma` and
# verifies with `upx -t`; default variant binaries stay unpacked and the build
# does not invoke upx (the strict unpacked check runs in
# scripts/release_check.sh). Linkage is verified on the pre-UPX
# stage (UPX removes the outer ELF dynamic section, so ldd must inspect a
# decompressed copy — scripts/verify_ldd.sh and scripts/release_check.sh handle
# that).
#
# Environment:
#   VERSION / RELEASE_VERSION  release version; default:
#                              `git describe --tags --always --dirty` with a
#                              leading "voicego-" stripped (e.g. v2.0.4 or
#                              v2.0.4-12-gabc1234-dirty). A leading "v" is
#                              stripped for artifact/stage file names.
#   ARCH                       amd64 (default) or arm64; native cgo build only
#   GOAMD64                    amd64 micro-architecture level, default v1 for
#                              broad Linux compatibility (v3 optional)
#   VARIANT                    default (default) or upx; upx adds the -upx
#                              artifact suffix and requires UPX=1. Derived
#                              from UPX when unset; when both are set they
#                              must agree (default/0, upx/1).
#   UPX                        0 (default) unpacked binaries; 1 pack with
#                              upx --best --lzma (requires VARIANT=upx)
#   PGO                        auto (default: use cmd/voicegod/default.pgo or
#                              PGO_PROFILE if present, else off), 1 (generate a
#                              fresh profile with scripts/gen_pgo.sh), 0/off.
#                              PGO is optional: generated profiles vary run to
#                              run (not byte-reproducible) and the existing
#                              perf analysis shows no Go hotspot it could fix.
#   PGO_PROFILE                explicit profile path (implies PGO on)
#   ALLOW_MISSING_ENGINES      1 = local dry-run: warn-skip engines whose
#                              prerequisites or build are unavailable (never
#                              for release/CI, which require the core engine
#                              espeak-ng)
#   ALLOW_DIRTY_SOURCE         1 = allow a dirty/untracked working tree for a
#                              local dry-run (implied by
#                              ALLOW_MISSING_ENGINES=1). The source snapshot
#                              is then built from the working tree so it
#                              matches the staged files, and build-info
#                              records source_snapshot_dirty=1. A release
#                              build (ALLOW_MISSING_ENGINES=0) requires a
#                              clean tree and uses deterministic
#                              `git archive HEAD`.
#   PLUGIN_TRUST_KEY_ID        key_id for the optional embedded project
#                              ed25519 public key (default
#                              voicego-project-placeholder)
#   PLUGIN_TRUST_KEY_B64       optional embedded project ed25519 public key
#                              (base64 or hex, single token, public key only).
#                              When unset/empty the CLI embeds no project key
#                              and refuses the default catalog with an
#                              actionable error unless an explicit trust key or
#                              --allow-unsigned is given. Never pass private
#                              key material.
#   RELEASE_ROOT               output/stage parent (default build/release)
#   GO                         go command (default go)
#   SKIP_PACKAGING             1 = build stage only (no tarball/.deb)
#   SKIP_SOURCE_SNAPSHOT       1 = do not write the shared source snapshot
#                              (used by parallel variant builds; the release
#                              meta job builds it once via
#                              scripts/build_source_snapshot.sh)
#
# Exit codes: 0 success, 1 build/packaging failure, 2 usage/tool error,
# 3 prerequisite-limited (an engine prerequisite is missing and
# ALLOW_MISSING_ENGINES is not 1).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
CALLER_PWD="${PWD}"

usage() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

case "${1:-}" in
    -h|--help)
        usage
        exit 0
        ;;
    "")
        ;;
    *)
        echo "FATAL: unexpected argument: $1 (see --help)" >&2
        exit 2
        ;;
esac

# resolve_abs PATH — make a caller-relative path absolute before any cd.
resolve_abs() {
    case "$1" in
        /*) printf '%s' "$1" ;;
        *) printf '%s/%s' "${CALLER_PWD}" "$1" ;;
    esac
}

resolve_go() {
    local p="${GO:-go}"
    local resolved
    resolved="$(command -v "${p}" 2>/dev/null || true)"
    if [ -n "${resolved}" ]; then
        printf '%s' "${resolved}"
        return 0
    fi
    case "${p}" in
        /*) printf '%s' "${p}" ;;
        *) printf '%s/%s' "${CALLER_PWD}" "${p}" ;;
    esac
}
GO_BIN="$(resolve_go)"
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO:-go}" >&2
    exit 2
fi

VERSION_INPUT="${VERSION:-${RELEASE_VERSION:-}}"
if [ -z "${VERSION_INPUT}" ]; then
    VERSION_INPUT="$(git -C "${REPO}" describe --tags --always --dirty 2>/dev/null || echo "0.0.0-dev")"
fi
VERSION="${VERSION_INPUT#voicego-}"
ARTIFACT_VERSION="${VERSION#v}"
if [ -z "${VERSION}" ] || [ -z "${ARTIFACT_VERSION}" ]; then
    echo "FATAL: empty release version" >&2
    exit 2
fi
case "${VERSION}" in
    *[!A-Za-z0-9.+~_-]*)
        echo "FATAL: version contains unsupported characters: ${VERSION}" >&2
        exit 2
        ;;
esac

ARCH="${ARCH:-amd64}"
case "${ARCH}" in
    x86_64) ARCH="amd64" ;;
    aarch64) ARCH="arm64" ;;
esac
case "${ARCH}" in
    amd64|arm64) ;;
    *) echo "FATAL: unsupported ARCH=${ARCH} (supported: amd64, arm64)" >&2; exit 2 ;;
esac
HOST_ARCH="$("${GO_BIN}" env GOHOSTARCH)"
if [ "${HOST_ARCH}" != "${ARCH}" ]; then
    echo "FATAL: ARCH=${ARCH} but go host arch is ${HOST_ARCH}; real CGO release builds must be native" >&2
    exit 2
fi

GOAMD64_VALUE=""
if [ "${ARCH}" = "amd64" ]; then
    GOAMD64_VALUE="${GOAMD64:-v1}"
    case "${GOAMD64_VALUE}" in
        v1|v2|v3|v4) ;;
        *) echo "FATAL: GOAMD64 must be v1..v4, got ${GOAMD64_VALUE}" >&2; exit 2 ;;
    esac
    export GOAMD64="${GOAMD64_VALUE}"
fi

VARIANT="${VARIANT:-}"
UPX="${UPX:-}"
case "${VARIANT}" in ""|default|upx) ;; *) echo "FATAL: VARIANT must be default or upx, got ${VARIANT}" >&2; exit 2 ;; esac
case "${UPX}" in ""|0|1) ;; *) echo "FATAL: UPX must be 0 or 1" >&2; exit 2 ;; esac
if [ -z "${VARIANT}" ]; then
    if [ "${UPX}" = "1" ]; then VARIANT="upx"; else VARIANT="default"; fi
fi
if [ -z "${UPX}" ]; then
    if [ "${VARIANT}" = "upx" ]; then UPX=1; else UPX=0; fi
fi
if [ "${VARIANT}" = "upx" ] && [ "${UPX}" != "1" ]; then
    echo "FATAL: VARIANT=upx requires UPX=1 (got UPX=${UPX})" >&2
    exit 2
fi
if [ "${VARIANT}" = "default" ] && [ "${UPX}" != "0" ]; then
    echo "FATAL: VARIANT=default requires UPX=0 (got UPX=${UPX})" >&2
    exit 2
fi
VARIANT_SUFFIX=""
PKG_NAME="voicego"
if [ "${VARIANT}" = "upx" ]; then
    VARIANT_SUFFIX="-upx"
    PKG_NAME="voicego-upx"
fi
ALLOW_MISSING_ENGINES="${ALLOW_MISSING_ENGINES:-0}"
case "${ALLOW_MISSING_ENGINES}" in 0|1) ;; *) echo "FATAL: ALLOW_MISSING_ENGINES must be 0 or 1" >&2; exit 2 ;; esac
ALLOW_DIRTY_SOURCE="${ALLOW_DIRTY_SOURCE:-}"
case "${ALLOW_DIRTY_SOURCE}" in ""|0|1) ;; *) echo "FATAL: ALLOW_DIRTY_SOURCE must be 0 or 1" >&2; exit 2 ;; esac
if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ] && [ -z "${ALLOW_DIRTY_SOURCE}" ]; then
    ALLOW_DIRTY_SOURCE=1
fi
ALLOW_DIRTY_SOURCE="${ALLOW_DIRTY_SOURCE:-0}"
SKIP_PACKAGING="${SKIP_PACKAGING:-0}"
case "${SKIP_PACKAGING}" in 0|1) ;; *) echo "FATAL: SKIP_PACKAGING must be 0 or 1" >&2; exit 2 ;; esac
SKIP_SOURCE_SNAPSHOT="${SKIP_SOURCE_SNAPSHOT:-0}"
case "${SKIP_SOURCE_SNAPSHOT}" in 0|1) ;; *) echo "FATAL: SKIP_SOURCE_SNAPSHOT must be 0 or 1" >&2; exit 2 ;; esac

# Source snapshot provenance: a release build must come from a clean tree so
# the HEAD-only snapshot matches the staged binaries/docs. A dirty local
# dry-run may snapshot the working tree (flagged in build-info).
SOURCE_COMMIT=""
SOURCE_SNAPSHOT_DIRTY=0
if git -C "${REPO}" rev-parse --verify HEAD >/dev/null 2>&1; then
    SOURCE_COMMIT="$(git -C "${REPO}" rev-parse HEAD)"
    if [ -n "$(git -C "${REPO}" status --porcelain --untracked-files=normal 2>/dev/null || true)" ]; then
        SOURCE_SNAPSHOT_DIRTY=1
        if [ "${ALLOW_DIRTY_SOURCE}" -eq 1 ]; then
            echo "WARN: working tree has uncommitted/untracked changes; source snapshot will be built from the working tree (dirty local dry-run, source_snapshot_dirty=1; release/CI requires a clean tree)" >&2
        else
            echo "FATAL: working tree has uncommitted/untracked changes; commit/stash them for a release build, or set ALLOW_DIRTY_SOURCE=1 (or ALLOW_MISSING_ENGINES=1) for a local dry-run" >&2
            exit 2
        fi
    fi
fi

if [ -z "${RELEASE_ROOT:-}" ]; then
    RELEASE_ROOT="${REPO}/build/release"
fi
case "${RELEASE_ROOT}" in
    /*) ;;
    *) RELEASE_ROOT="${CALLER_PWD}/${RELEASE_ROOT}" ;;
esac
mkdir -p "${RELEASE_ROOT}"
RELEASE_ROOT="$(cd "${RELEASE_ROOT}" && pwd)"
STAGE_DIR="${RELEASE_ROOT}/voicego-${ARTIFACT_VERSION}-linux-${ARCH}${VARIANT_SUFFIX}"
export CGO_ENABLED=1

echo "== voicego release build =="
echo "version:   ${VERSION} (artifacts: ${ARTIFACT_VERSION})"
echo "variant:   ${VARIANT}"
echo "arch:      ${ARCH}${GOAMD64_VALUE:+ GOAMD64=${GOAMD64_VALUE}}"
echo "stage:     ${STAGE_DIR}"
echo "upx:       ${UPX}"
echo "go:        $("${GO_BIN}" version)"

# --- PGO selection ----------------------------------------------------------
pgo_arg="-pgo=off"
pgo_state="off"
PGO_MODE="${PGO:-auto}"
if [ -n "${PGO_PROFILE:-}" ]; then
    PGO_PROFILE="$(resolve_abs "${PGO_PROFILE}")"
    if [ ! -r "${PGO_PROFILE}" ]; then
        echo "FATAL: PGO_PROFILE is not readable: ${PGO_PROFILE}" >&2
        exit 2
    fi
    pgo_arg="-pgo=${PGO_PROFILE}"
    pgo_state="file:${PGO_PROFILE}"
else
    case "${PGO_MODE}" in
        0|false|off)
            ;;
        1|true|on)
            mkdir -p "${RELEASE_ROOT}/.pgo"
            PGO_PROFILE="${RELEASE_ROOT}/.pgo/voicegod.pgo"
            GO="${GO_BIN}" PGO_OUTPUT="${PGO_PROFILE}" "${HERE}/gen_pgo.sh" >/dev/null
            pgo_arg="-pgo=${PGO_PROFILE}"
            pgo_state="generated"
            ;;
        auto)
            if [ -r "${REPO}/cmd/voicegod/default.pgo" ]; then
                pgo_arg="-pgo=${REPO}/cmd/voicegod/default.pgo"
                pgo_state="default.pgo"
            fi
            ;;
        *)
            PGO_MODE="$(resolve_abs "${PGO_MODE}")"
            if [ -r "${PGO_MODE}" ]; then
                pgo_arg="-pgo=${PGO_MODE}"
                pgo_state="file:${PGO_MODE}"
            else
                echo "FATAL: PGO must be auto|0|1 or a readable profile path, got ${PGO_MODE}" >&2
                exit 2
            fi
            ;;
    esac
fi
echo "pgo:       ${pgo_state}"

LDFLAGS_STR="-s -w -X voicego/internal/server.versionOverride=${VERSION}"
GO_BUILD_COMMON=(-trimpath -ldflags "${LDFLAGS_STR}")
# voicego-plugin has no version symbol; CGO is disabled (pure Go CLI).
PLUGIN_LDFLAGS_STR="-s -w"
GO_BUILD_PLUGIN=(-trimpath -ldflags "${PLUGIN_LDFLAGS_STR}")
# voicego control CLI: static pure Go, version stamped into main.version and
# optional project trust public key injected via -ldflags -X. Public key only;
# an empty key leaves the placeholder (no embedded trust keys).
PLUGIN_TRUST_KEY_ID="${PLUGIN_TRUST_KEY_ID:-voicego-project-placeholder}"
PLUGIN_TRUST_KEY_B64="${PLUGIN_TRUST_KEY_B64:-}"
case "${PLUGIN_TRUST_KEY_ID}" in
    *[[:space:]]*)
        echo "FATAL: PLUGIN_TRUST_KEY_ID must be a single token without whitespace" >&2
        exit 2
        ;;
esac
case "${PLUGIN_TRUST_KEY_B64}" in
    *[[:space:]]*)
        echo "FATAL: PLUGIN_TRUST_KEY_B64 must be a single base64/hex token without whitespace (public key only)" >&2
        exit 2
        ;;
esac
CLI_LDFLAGS_STR="-s -w -X main.version=${VERSION} -X voicego/internal/pluginmgr.EmbeddedKeyID=${PLUGIN_TRUST_KEY_ID} -X voicego/internal/pluginmgr.EmbeddedPublicKeyB64=${PLUGIN_TRUST_KEY_B64}"
GO_BUILD_CLI=(-trimpath -ldflags "${CLI_LDFLAGS_STR}")

rm -rf "${STAGE_DIR}"
mkdir -p "${STAGE_DIR}/usr/bin" "${STAGE_DIR}/usr/libexec/voicego" "${STAGE_DIR}/usr/share/voicego"
STAGE_DIR="$(cd "${STAGE_DIR}" && pwd)"

engines_built=()
engines_skipped=()

# probe_prereq <label> <outvar> — returns 0 present, 3 missing, else fatal.
probe_prereq() {
    local label=$1
    local out rc
    set +e
    out="$("${HERE}/check_native_prereqs.sh" "${label}" 2>&1)"
    rc=$?
    set -e
    if [ "${rc}" -eq 3 ]; then
        echo "SKIP: prerequisite missing for ${label}:" >&2
        printf '%s\n' "${out}" | sed 's/^/      /' >&2
        return 3
    fi
    if [ "${rc}" -ne 0 ]; then
        echo "FATAL: prerequisite probe failed for ${label} (rc=${rc})" >&2
        printf '%s\n' "${out}" >&2
        exit 2
    fi
    return 0
}

# --- voicegod (audio-sink real tags, NO TTS library) ------------------------
# pipewire_real needs libpipewire-0.3 headers at build time only; the runtime
# library is dlopened (no libpipewire DT_NEEDED). A local ALLOW_MISSING_ENGINES=1
# dry-run may omit pipewire_real if the headers are missing; release/CI requires
# it.
VOICEGOD_TAGS="alsa_real,jack_real,pipewire_real"
set +e
prc=0
probe_prereq sinks || prc=$?
set -e
if [ "${prc}" -ne 0 ]; then
    echo "FATAL: voicegod sink prerequisites are missing (pkg-config alsa jack samplerate)" >&2
    exit 3
fi
set +e
prc=0
probe_prereq pipewire || prc=$?
set -e
if [ "${prc}" -ne 0 ]; then
    if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
        echo "WARN:    building voicegod without pipewire_real (libpipewire-0.3 headers missing; allowed by ALLOW_MISSING_ENGINES=1)" >&2
        VOICEGOD_TAGS="alsa_real,jack_real"
    else
        echo "FATAL: voicegod pipewire prerequisite is missing (libpipewire-0.3-dev headers; the runtime library is dlopened)" >&2
        exit 3
    fi
fi
echo "BUILD: voicegod (-tags ${VOICEGOD_TAGS})"
if ! (cd "${REPO}" && "${GO_BIN}" build "${GO_BUILD_COMMON[@]}" "${pgo_arg}" -tags "${VOICEGOD_TAGS}" -o "${STAGE_DIR}/usr/bin/voicegod" ./cmd/voicegod); then
    echo "FATAL: voicegod build failed" >&2
    exit 1
fi
chmod 0755 "${STAGE_DIR}/usr/bin/voicegod"

# --- control CLI (voicego) ---------------------------------------------------
# Pure-Go control/plugin CLI: CGO disabled, no TTS/audio/pipewire libs.
echo "BUILD: voicego (CGO_ENABLED=0 -trimpath)"
if ! (cd "${REPO}" && CGO_ENABLED=0 "${GO_BIN}" build "${GO_BUILD_CLI[@]}" -pgo=off -o "${STAGE_DIR}/usr/bin/voicego" ./cmd/voicego); then
    echo "FATAL: voicego CLI build failed" >&2
    exit 1
fi
chmod 0755 "${STAGE_DIR}/usr/bin/voicego"

# --- developer CLI (voicego-plugin) -----------------------------------------
# Pure-Go developer tool: build with CGO disabled, no TTS/audio/pipewire libs.
echo "BUILD: voicego-plugin (CGO_ENABLED=0 -trimpath)"
if ! (cd "${REPO}" && CGO_ENABLED=0 "${GO_BIN}" build "${GO_BUILD_PLUGIN[@]}" -pgo=off -o "${STAGE_DIR}/usr/bin/voicego-plugin" ./cmd/voicego-plugin); then
    echo "FATAL: voicego-plugin build failed" >&2
    exit 1
fi
chmod 0755 "${STAGE_DIR}/usr/bin/voicego-plugin"

# --- engine plugins ---------------------------------------------------------
build_engine() {
    local name=$1 tags=$2 prereq=$3 pkg=$4
    local out="${STAGE_DIR}/usr/libexec/voicego/voicego-engine-${name}"
    local prc=0
    probe_prereq "${prereq}" || prc=$?
    if [ "${prc}" -ne 0 ]; then
        if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
            echo "SKIP:    engine ${name} (prerequisite missing; allowed by ALLOW_MISSING_ENGINES=1)" >&2
            engines_skipped+=("${name}")
            return 0
        fi
        echo "FATAL: prerequisite missing for engine ${name}; install native dev packages or set ALLOW_MISSING_ENGINES=1 for a local dry-run (release/CI requires the core engine espeak-ng)" >&2
        exit 3
    fi
    echo "BUILD:   voicego-engine-${name} (-tags ${tags})"
    if ! (cd "${REPO}" && "${GO_BIN}" build "${GO_BUILD_COMMON[@]}" -pgo=off -tags "${tags}" -o "${out}" "${pkg}"); then
        if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
            echo "SKIP:    engine ${name} (build failed; allowed by ALLOW_MISSING_ENGINES=1; see error above)" >&2
            rm -f "${out}"
            engines_skipped+=("${name}")
            return 0
        fi
        echo "FATAL: engine ${name} build failed (-tags ${tags})" >&2
        exit 1
    fi
    chmod 0755 "${out}"
    engines_built+=("${name}")
}

build_engine espeak-ng espeak_ng_real espeak-ng ./cmd/voicego-engine-espeak-ng

# --- developer docs + example sources ---------------------------------------
# Staged here so even SKIP_PACKAGING=1 builds carry the developer contract
# artifacts; packaging/build_packages.sh re-overlays the same files (plus
# docs, Orca add-on and systemd examples) into the final artifacts.
mkdir -p "${STAGE_DIR}/usr/share/doc/voicego"
if [ -f "${REPO}/docs/INSTALL.md" ]; then
    install -m 0644 "${REPO}/docs/INSTALL.md" "${STAGE_DIR}/usr/share/doc/voicego/INSTALL.md"
fi
if [ -f "${REPO}/LICENSE" ]; then
    install -m 0644 "${REPO}/LICENSE" "${STAGE_DIR}/usr/share/doc/voicego/LICENSE"
fi
for doc in PLUGIN_CONTRACT.md PLUGIN_DEV.md PLUGIN_SDK.md ENGINE_CONTRACT.md SPEC_V2.md; do
    if [ -f "${REPO}/docs/${doc}" ]; then
        install -m 0644 "${REPO}/docs/${doc}" "${STAGE_DIR}/usr/share/doc/voicego/${doc}"
    else
        echo "WARN:    developer doc missing: docs/${doc}" >&2
    fi
done
if [ -d "${REPO}/examples" ]; then
    while IFS= read -r -d '' rel; do
        rel="${rel#./}"
        install -D -m 0644 "${REPO}/examples/${rel}" \
            "${STAGE_DIR}/usr/share/doc/voicego/examples/${rel}"
    done < <(cd "${REPO}/examples" && find . -type f -print0 | sort -z)
    echo "DOCS:    staged docs + examples under usr/share/doc/voicego/"
else
    echo "WARN:    examples/ directory missing; developer examples not staged" >&2
fi

# --- core engine metadata ---------------------------------------------------
# Packaging data is not compiled into the CLI/daemon; install it under the
# standard share path so plugin/daemon core lookup (and `voicego plugin list`)
# can describe espeak-ng.
if [ ! -f "${REPO}/packaging/metadata/espeak-ng/plugin.json" ]; then
    echo "FATAL: core engine metadata missing: packaging/metadata/espeak-ng/plugin.json" >&2
    exit 1
fi
install -D -m 0644 "${REPO}/packaging/metadata/espeak-ng/plugin.json" \
    "${STAGE_DIR}/usr/share/voicego/engines/espeak-ng/plugin.json"

# --- build-info metadata ----------------------------------------------------
{
    echo "format=1"
    echo "version=${VERSION}"
    echo "artifact_version=${ARTIFACT_VERSION}"
    echo "arch=${ARCH}"
    echo "goamd64=${GOAMD64_VALUE}"
    echo "pgo=${pgo_state}"
    echo "variant=${VARIANT}"
    echo "upx=${UPX}"
    echo "voicegod_tags=${VOICEGOD_TAGS}"
    echo "voicego=1"
    echo "voicego_plugin=1"
    echo "engines_built=${engines_built[*]:-}"
    echo "engines_skipped=${engines_skipped[*]:-}"
    echo "source_snapshot_commit=${SOURCE_COMMIT:-unknown}"
    echo "source_snapshot_dirty=${SOURCE_SNAPSHOT_DIRTY}"
} > "${STAGE_DIR}/usr/share/voicego/build-info.txt"

# --- linkage invariant on the pre-UPX stage --------------------------------
skip_manifest="$(mktemp "${RELEASE_ROOT}/.verify-ldd-skip.XXXXXX")"
trap 'rm -f "${skip_manifest}"' EXIT
for e in ${engines_skipped[@]+"${engines_skipped[@]}"}; do
    printf 'voicego-engine-%s\n' "${e}" >> "${skip_manifest}"
done
set +e
VERIFY_STAGE_ROOT="${STAGE_DIR}" VERIFY_SKIPPED_FILE="${skip_manifest}" \
    VERIFY_TMP_DIR="${TEST_TMP_ROOT:-${VOICEGO_TEST_TMP_ROOT:-${REPO}/tmp}}/verify-ldd-tmp" \
    "${HERE}/verify_ldd.sh"
vrc=$?
set -e
if [ "${vrc}" -eq 3 ] && [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
    echo "NOTE: linkage invariant verified for built binaries; skipped engines: ${engines_skipped[*]:-none}"
elif [ "${vrc}" -ne 0 ]; then
    echo "FATAL: verify_ldd failed on staged binaries (rc=${vrc})" >&2
    exit "${vrc}"
fi
rm -f "${skip_manifest}"
trap - EXIT

# --- source snapshot tarball ------------------------------------------------
# Shared by both variants; built once by the release meta job or by a local
# default build. Parallel variant builds pass SKIP_SOURCE_SNAPSHOT=1 so only
# one writer touches the shared snapshot.
if [ "${SKIP_SOURCE_SNAPSHOT}" -eq 1 ]; then
    echo "SKIP:    source snapshot (SKIP_SOURCE_SNAPSHOT=1)"
else
    ALLOW_DIRTY_SOURCE="${ALLOW_DIRTY_SOURCE}" \
        "${HERE}/build_source_snapshot.sh" --release-root "${RELEASE_ROOT}" --version "${VERSION}"
fi

# --- UPX pack ---------------------------------------------------------------
if [ "${UPX}" -eq 1 ]; then
    if ! command -v upx >/dev/null 2>&1; then
        echo "FATAL: UPX=1 but upx command not found (install upx-ucl or set UPX=0)" >&2
        exit 2
    fi
    shopt -s nullglob
    for bin in "${STAGE_DIR}/usr/bin/voicegod" "${STAGE_DIR}/usr/bin/voicego" "${STAGE_DIR}/usr/bin/voicego-plugin" "${STAGE_DIR}"/usr/libexec/voicego/voicego-engine-*; do
        [ -f "${bin}" ] || continue
        before="$(stat -c '%s' "${bin}")"
        # UPX also reads an environment variable named UPX as command-line
        # options (and rejects "UPX=1"); clear it for the tool invocation while
        # keeping the build flag interface below.
        if ! upx_out="$(env -u UPX upx --best --lzma "${bin}" 2>&1)"; then
            echo "FATAL: upx --best --lzma failed on ${bin}; build with UPX=0 only if packing is intentionally disabled" >&2
            printf '%s\n' "${upx_out}" | sed 's/^/      /' >&2
            exit 1
        fi
        if ! env -u UPX upx -t "${bin}" >/dev/null 2>&1; then
            echo "FATAL: upx -t failed on packed ${bin}" >&2
            exit 1
        fi
        after="$(stat -c '%s' "${bin}")"
        echo "UPX:     $(basename "${bin}"): ${before} -> ${after} bytes"
    done
    shopt -u nullglob
fi

# --- assert packing state matches variant -----------------------------------
# upx variant: every executable must pass `upx -t`. The default variant never
# packs and does not invoke upx; the strict unpacked check runs in
# scripts/release_check.sh (which requires upx on PATH, e.g. in CI verify).
verified_bins=("${STAGE_DIR}/usr/bin/voicegod" "${STAGE_DIR}/usr/bin/voicego" "${STAGE_DIR}/usr/bin/voicego-plugin")
shopt -s nullglob
for ebin in "${STAGE_DIR}"/usr/libexec/voicego/voicego-engine-*; do
    [ -f "${ebin}" ] && verified_bins+=("${ebin}")
done
shopt -u nullglob
if [ "${VARIANT}" = "upx" ]; then
    for bin in "${verified_bins[@]}"; do
        env -u UPX upx -t "${bin}" >/dev/null 2>&1 || {
            echo "FATAL: variant=upx but $(basename "${bin}") is not UPX-packed (upx -t failed)" >&2
            exit 1
        }
    done
    echo "PACK:    variant=upx: ${#verified_bins[@]} binaries pass upx -t"
else
    echo "PACK:    variant=default: ${#verified_bins[@]} binaries left unpacked (UPX=0; upx not invoked)"
fi

# --- packaging --------------------------------------------------------------
if [ "${SKIP_PACKAGING}" -eq 1 ]; then
    echo "SKIP: packaging (SKIP_PACKAGING=1)"
    echo "stage ready: ${STAGE_DIR}"
    exit 0
fi

if [ -x "${REPO}/packaging/build_packages.sh" ] || [ -f "${REPO}/packaging/build_packages.sh" ]; then
    pack_args=(--stage "${STAGE_DIR}" --version "${ARTIFACT_VERSION}" --arch "${ARCH}" --variant "${VARIANT}" --out "${RELEASE_ROOT}")
    if [ "${ALLOW_MISSING_ENGINES}" -eq 1 ]; then
        pack_args+=(--allow-missing-engines)
    fi
    echo "PACK:    packaging/build_packages.sh ${pack_args[*]}"
    if ! bash "${REPO}/packaging/build_packages.sh" "${pack_args[@]}"; then
        echo "FATAL: packaging/build_packages.sh failed" >&2
        exit 1
    fi
else
    echo "PACK:    packaging/build_packages.sh absent; using scripts fallback packaging"
    # Overlay configs + rootfs assets the same way the packaging plan does.
    if [ -d "${REPO}/configs/release" ]; then
        mkdir -p "${STAGE_DIR}/etc/voicego"
        cp -a "${REPO}/configs/release/." "${STAGE_DIR}/etc/voicego/"
    elif [ -d "${REPO}/configs" ]; then
        mkdir -p "${STAGE_DIR}/etc/voicego"
        cp -a "${REPO}/configs/engines" "${REPO}/configs/outputs" "${STAGE_DIR}/etc/voicego/"
        if [ -f "${REPO}/configs/voicego.toml.example" ]; then
            cp "${REPO}/configs/voicego.toml.example" "${STAGE_DIR}/etc/voicego/voicego.toml"
        fi
    fi
    if [ -d "${REPO}/packaging/rootfs" ]; then
        cp -a "${REPO}/packaging/rootfs/." "${STAGE_DIR}/"
    fi
    mkdir -p "${STAGE_DIR}/usr/share/doc/voicego"
    for f in "${REPO}/LICENSE" "${REPO}/docs/INSTALL.md"; do
        [ -f "${f}" ] && install -m 0644 "${f}" "${STAGE_DIR}/usr/share/doc/voicego/"
    done
    stage_base="$(basename "${STAGE_DIR}")"
    tar_name="${stage_base}.tar.gz"
    tar_path="${RELEASE_ROOT}/${tar_name}"
    tar --owner=0 --group=0 --numeric-owner -czf "${tar_path}" \
        -C "${RELEASE_ROOT}" "${stage_base}"
    echo "built:   ${tar_path}"
    if command -v dpkg-deb >/dev/null 2>&1 && dpkg-deb --help 2>&1 | grep -q -- '--root-owner-group'; then
        deb_version="${ARTIFACT_VERSION}"
        case "${deb_version}" in
            *-*) ;;
            *) deb_version="${deb_version}-1" ;;
        esac
        if [[ ! "${deb_version}" =~ ^[0-9] ]]; then
            deb_version="0~${deb_version}"
        fi
        deb_arch="${ARCH}"
        case "${ARCH}" in x86_64) deb_arch="amd64" ;; esac
        deb_work="$(mktemp -d "${RELEASE_ROOT}/.debroot.XXXXXX")"
        cp -a "${STAGE_DIR}/." "${deb_work}/"
        rm -rf "${deb_work}/DEBIAN"
        installed_size="$(du -sk "${deb_work}" | awk '{print $1}')"
        mkdir -p "${deb_work}/DEBIAN"
        if [ "${VARIANT}" = "upx" ]; then
            pkg_desc="SSIP-compatible speech server (UPX-packed variant)"
            deb_relations="$(printf 'Provides: voicego\nConflicts: voicego\nReplaces: voicego')"
        else
            pkg_desc="SSIP-compatible speech server (speech-dispatcher protocol)"
            deb_relations="Conflicts: voicego-upx"
        fi
        if [ -f "${REPO}/packaging/deb/DEBIAN/control.in" ]; then
            DEB_RELATIONS="${deb_relations}" awk -v pkgname="${PKG_NAME}" -v pkgdesc="${pkg_desc}" \
                -v version="${deb_version}" -v arch="${deb_arch}" \
                -v maintainer="VoiceGo Maintainers <maintainers@voicego.invalid>" \
                -v installed_size="${installed_size}" '
                $0 == "@DEB_RELATIONS@" { if (ENVIRON["DEB_RELATIONS"] != "") print ENVIRON["DEB_RELATIONS"]; next }
                {
                    gsub(/@PKGNAME@/, pkgname)
                    gsub(/@PKGDESC@/, pkgdesc)
                    gsub(/@VERSION@/, version)
                    gsub(/@ARCH@/, arch)
                    gsub(/@MAINTAINER@/, maintainer)
                    gsub(/@INSTALLED_SIZE@/, installed_size)
                    print
                }' "${REPO}/packaging/deb/DEBIAN/control.in" > "${deb_work}/DEBIAN/control"
        else
            {
                printf 'Package: %s\n' "${PKG_NAME}"
                printf 'Version: %s\n' "${deb_version}"
                printf 'Architecture: %s\n' "${deb_arch}"
                printf 'Maintainer: %s\n' "VoiceGo Maintainers <maintainers@voicego.invalid>"
                printf 'Installed-Size: %s\n' "${installed_size}"
                printf 'Section: sound\nPriority: optional\n'
                [ -n "${deb_relations}" ] && printf '%s\n' "${deb_relations}"
                printf 'Description: %s\n' "${pkg_desc}"
            } > "${deb_work}/DEBIAN/control"
        fi
        chmod 0644 "${deb_work}/DEBIAN/control"
        if [ -f "${REPO}/packaging/deb/DEBIAN/postinst" ]; then
            install -m 0755 "${REPO}/packaging/deb/DEBIAN/postinst" "${deb_work}/DEBIAN/postinst"
        fi
        deb_name="${PKG_NAME}_${deb_version}_${deb_arch}.deb"
        deb_path="${RELEASE_ROOT}/${deb_name}"
        dpkg-deb --root-owner-group --build "${deb_work}" "${deb_path}" >/dev/null
        rm -rf "${deb_work}"
        echo "built:   ${deb_path}"
    fi
    # SHA256SUMS (merge entries for other arches, atomic replace).
    sums_tmp="${RELEASE_ROOT}/.SHA256SUMS.tmp.$$"
    if [ -f "${RELEASE_ROOT}/SHA256SUMS" ]; then
        grep -vE "[[:space:]](voicego-${ARTIFACT_VERSION}-linux-${ARCH}${VARIANT_SUFFIX}\\.tar\\.gz|voicego${VARIANT_SUFFIX}_.*_${ARCH}\\.deb)$" \
            "${RELEASE_ROOT}/SHA256SUMS" > "${sums_tmp}" || true
    else
        : > "${sums_tmp}"
    fi
    (cd "${RELEASE_ROOT}" && sha256sum "${tar_name}" >> "${sums_tmp}")
    if [ -f "${deb_path:-}" ]; then
        (cd "${RELEASE_ROOT}" && sha256sum "$(basename "${deb_path}")" >> "${sums_tmp}")
    fi
    LC_ALL=C sort -k2 "${sums_tmp}" > "${RELEASE_ROOT}/SHA256SUMS"
    rm -f "${sums_tmp}"
fi

# Refresh existing <artifact>.sha256 sidecars: packaging/build_packages.sh
# updates SHA256SUMS but leaves pre-existing sidecars untouched, so a rebuild
# at the same version would otherwise leave stale checksums behind.
shopt -s nullglob
for side in "${RELEASE_ROOT}"/voicego-*-linux-"${ARCH}"*.tar.gz.sha256 \
            "${RELEASE_ROOT}"/voicego_*_"${ARCH}".deb.sha256 \
            "${RELEASE_ROOT}"/voicego-upx_*_"${ARCH}".deb.sha256; do
    base="${side%.sha256}"
    [ -f "${base}" ] || continue
    hash="$(sha256sum "${base}" | awk '{print $1}')"
    side_tmp="${side}.tmp.$$"
    printf '%s  %s\n' "${hash}" "$(basename "${base}")" > "${side_tmp}"
    mv -- "${side_tmp}" "${side}"
done
shopt -u nullglob

echo "== release build complete =="
echo "stage: ${STAGE_DIR}"
if [ "${#engines_skipped[@]}" -gt 0 ]; then
    echo "NOTE: skipped engines (ALLOW_MISSING_ENGINES=1 local dry-run): ${engines_skipped[*]}"
fi
ls -lh "${RELEASE_ROOT}"/voicego-* "${RELEASE_ROOT}"/*.deb "${RELEASE_ROOT}/SHA256SUMS" 2>/dev/null | sed 's/^/  /' || true
