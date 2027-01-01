#!/usr/bin/env bash
# FROZEN LEGACY source builder for pre-1.1.0 piper-streaming bundles.
# Retained for the ADR-0024 deprecation window; new bundles link the pinned
# external C ABI staticlib from Ravino/voicego-engine-piper-streaming via
# scripts/build_native_bundles_container.sh / build_bundle.py --engine-dir.
#
# Build the native piper-streaming release bundle from pinned eSpeak NG 1.52.0
# source (with the espeak_TextToPhonemesWithTerminator backport), a local
# ONNX Runtime 1.24.4 lib directory, and the voicego Go toolchain.
#
# The wrapper copies the eSpeak NG source into a fresh scratch tree, applies
# scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch, invokes
# scripts/build_espeak_ng_native.sh to stage the patched headers/libespeak-ng
# runtime, and then invokes
# cmd/voicego-engine-piper-streaming/build_bundle.py to produce the complete
# schema-2 plugin bundle (binary, private lib/ closure, notices, manifest and
# ELF audit sidecars).
#
# Pinned inputs (see plugins/upstreams.lock.json and ADR-0020):
#   eSpeak NG 1.52.0 commit 4870adfa25b1a32b4361592f1be8a40337c58d6c
#   archive sha256 cd83f84c4e495f281ac14e919aecf2834306ec1ea1b498de8ef6000f3a0f90de
#   backport patch sha256 751c199210a2d36b73d5056b4a85b80a2fbdbfdb3b657f23f752a13f7e219de7
#   ONNX Runtime 1.24.4 inputs extracted per arch from pinned
#   k2-fsa/sherpa-onnx-go-linux commit b8fe2b0a5eacb71198da811b1f4139350759c9f5
#   (archive sha256 186852b16092ccac918600477960c7e2cd73101d27ff5a42995197ad70c53ebc):
#     amd64 libonnxruntime.so sha256 88468d42d3381c18a7bd3f99a01f07293ff8c9e38f71fd5bcc5fa08c101d31bf
#       size 25008897 bytes (pre-patchelf; final bundled bytes depend on patchelf)
#     arm64 libonnxruntime.so sha256 7b31d696ba5020ae72c967e499e802af8123778f1540237bff155db15fe0d7d7
#       size 32116504 bytes (pre-patchelf; final bundled bytes depend on patchelf)
set -euo pipefail

usage() {
    cat <<'EOF'
usage: build_piper_streaming_native.sh (--espeak-source DIR | --espeak-stage DIR) \
       --ort-lib-dir DIR [options]

Build inputs:
  --espeak-source DIR        extracted pinned eSpeak NG 1.52.0 source (patched in a copy)
  --espeak-stage DIR         prebuilt patched eSpeak NG prefix (include/ + lib/ + share/)
  --ort-lib-dir DIR          directory containing libonnxruntime.so (ORT 1.24.4)
  --espeak-archive FILE      optional pinned eSpeak NG source archive to verify source URL/pin
  --ort-sha256 HEX           expected SHA-256 of input libonnxruntime.so
                             (optional; must match the canonical pin for --arch)
  --ort-size BYTES           expected size of input libonnxruntime.so
                             (optional; must match the canonical pin for --arch)

Bundle output:
  --out DIR                  bundle directory (default: <repo>/build/piper-streaming-bundle)
  --force                    replace an existing output directory
  --runtime-lib-dir DIR      extra runtime-dependency search dir (repeatable)
  --plugin-license FILE      plugin license text (default: package LICENSE.txt)
  --espeak-license FILE      eSpeak NG license text
  --espeak-source-offer FILE eSpeak NG corresponding-source offer text
  --onnxruntime-license FILE ONNX Runtime license text
  --version VER              plugin version override
  --revision REV             manifest source.revision override
  --arch ARCH                target arch: amd64/x86_64 or arm64/aarch64 (default: amd64)
  --host-requirements FILE   existing sidecar to verify against fresh audit
  --sidecar-out FILE         host-requirements sidecar output path
  --report FILE              ELF audit report output path
  --archive-out FILE         optional deterministic bundle .tar.gz output

Build tools and scratch:
  --go PATH                  go binary (default: project toolchain/PATH)
  --patchelf PATH            patchelf binary (default: PATH/PATCHELF)
  --readelf PATH             readelf binary (default: PATH)
  --ldd PATH                 ldd binary (default: PATH)
  --jobs N                   parallel make jobs for eSpeak NG
  --source-date-epoch SEC    reproducible epoch (default: SOURCE_DATE_EPOCH or 0)
  --work-dir DIR             scratch directory (default: fresh directory under build/native)
  --keep-work                keep the scratch directory
EOF
}

die() { echo "build_piper_streaming_native.sh: error: $*" >&2; exit 1; }
log() { echo "build_piper_streaming_native.sh: $*" >&2; }

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PATCH_FILE="$REPO_ROOT/scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch"
ESPEAK_BUILDER="$REPO_ROOT/scripts/build_espeak_ng_native.sh"
BUNDLE_BUILDER="$REPO_ROOT/cmd/voicego-engine-piper-streaming/build_bundle.py"

ESPEAK_SOURCE=""
ESPEAK_STAGE=""
ESPEAK_ARCHIVE=""
ORT_LIB_DIR=""
ORT_SHA256=""
ORT_SIZE=""
OUT="$REPO_ROOT/build/piper-streaming-bundle"
WORK_DIR=""
JOBS=""
EPOCH="${SOURCE_DATE_EPOCH:-0}"
KEEP_WORK=0
FORCE=0
GO_BIN=""
PATCHELF_BIN=""
READELF_BIN=""
LDD_BIN=""
PLUGIN_LICENSE=""
ESPEAK_LICENSE=""
ESPEAK_SOURCE_OFFER=""
ORT_LICENSE=""
VERSION=""
REVISION=""
ARCH="amd64"
HOST_REQUIREMENTS=""
SIDECAR_OUT=""
REPORT_OUT=""
ARCHIVE_OUT=""
RUNTIME_DIRS=()

while [ "$#" -gt 0 ]; do
    case "$1" in
        --espeak-source) ESPEAK_SOURCE="${2:-}"; shift 2 ;;
        --source) ESPEAK_SOURCE="${2:-}"; shift 2 ;;
        --espeak-stage) ESPEAK_STAGE="${2:-}"; shift 2 ;;
        --espeak-archive) ESPEAK_ARCHIVE="${2:-}"; shift 2 ;;
        --ort-lib-dir) ORT_LIB_DIR="${2:-}"; shift 2 ;;
        --ort-sha256) ORT_SHA256="${2:-}"; shift 2 ;;
        --ort-size) ORT_SIZE="${2:-}"; shift 2 ;;
        --out) OUT="${2:-}"; shift 2 ;;
        --force) FORCE=1; shift ;;
        --runtime-lib-dir) RUNTIME_DIRS+=("${2:-}"); shift 2 ;;
        --plugin-license) PLUGIN_LICENSE="${2:-}"; shift 2 ;;
        --espeak-license) ESPEAK_LICENSE="${2:-}"; shift 2 ;;
        --espeak-source-offer) ESPEAK_SOURCE_OFFER="${2:-}"; shift 2 ;;
        --onnxruntime-license) ORT_LICENSE="${2:-}"; shift 2 ;;
        --version) VERSION="${2:-}"; shift 2 ;;
        --revision) REVISION="${2:-}"; shift 2 ;;
        --arch) ARCH="${2:-}"; shift 2 ;;
        --host-requirements) HOST_REQUIREMENTS="${2:-}"; shift 2 ;;
        --sidecar-out) SIDECAR_OUT="${2:-}"; shift 2 ;;
        --report) REPORT_OUT="${2:-}"; shift 2 ;;
        --archive-out) ARCHIVE_OUT="${2:-}"; shift 2 ;;
        --go) GO_BIN="${2:-}"; shift 2 ;;
        --patchelf) PATCHELF_BIN="${2:-}"; shift 2 ;;
        --readelf) READELF_BIN="${2:-}"; shift 2 ;;
        --ldd) LDD_BIN="${2:-}"; shift 2 ;;
        --jobs) JOBS="${2:-}"; shift 2 ;;
        --source-date-epoch) EPOCH="${2:-}"; shift 2 ;;
        --work-dir) WORK_DIR="${2:-}"; shift 2 ;;
        --keep-work) KEEP_WORK=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown argument: $1" ;;
    esac
done

[ -n "$ORT_LIB_DIR" ] || die "--ort-lib-dir is required"
[ -d "$ORT_LIB_DIR" ] || die "--ort-lib-dir is not a directory: $ORT_LIB_DIR"
[ -f "$ORT_LIB_DIR/libonnxruntime.so" ] || die "missing libonnxruntime.so under $ORT_LIB_DIR"
[ -f "$ESPEAK_BUILDER" ] || die "missing eSpeak NG native builder: $ESPEAK_BUILDER"
[ -f "$BUNDLE_BUILDER" ] || die "missing bundle builder: $BUNDLE_BUILDER"
[ -f "$PATCH_FILE" ] || die "missing eSpeak NG backport patch: $PATCH_FILE"

if [ -n "$ESPEAK_SOURCE" ] && [ -n "$ESPEAK_STAGE" ]; then
    die "pass only one of --espeak-source or --espeak-stage"
fi
if [ -z "$ESPEAK_SOURCE" ] && [ -z "$ESPEAK_STAGE" ]; then
    die "one of --espeak-source or --espeak-stage is required"
fi
actual="$(sha256sum "$PATCH_FILE" | awk '{print $1}')"
[ "$actual" = "751c199210a2d36b73d5056b4a85b80a2fbdbfdb3b657f23f752a13f7e219de7" ] \
    || die "backport patch sha256 mismatch: $actual (expected pinned patch)"

if [ -n "$ESPEAK_ARCHIVE" ]; then
    [ -f "$ESPEAK_ARCHIVE" ] || die "--espeak-archive not found: $ESPEAK_ARCHIVE"
    actual="$(sha256sum "$ESPEAK_ARCHIVE" | awk '{print $1}')"
    [ "$actual" = "cd83f84c4e495f281ac14e919aecf2834306ec1ea1b498de8ef6000f3a0f90de" ] \
        || die "--espeak-archive sha256 mismatch: $actual (expected pinned 1.52.0 commit archive)"
    actual_size="$(stat -c %s "$ESPEAK_ARCHIVE")"
    [ "$actual_size" = "17747711" ] \
        || die "--espeak-archive size mismatch: $actual_size (expected 17747711)"
fi
if [ -n "$ESPEAK_STAGE" ]; then
    [ -d "$ESPEAK_STAGE" ] || die "--espeak-stage is not a directory: $ESPEAK_STAGE"
    stage_header="$ESPEAK_STAGE/include/espeak-ng/speak_lib.h"
    [ -f "$stage_header" ] || die "--espeak-stage lacks include/espeak-ng/speak_lib.h: $ESPEAK_STAGE"
    actual="$(sha256sum "$stage_header" | awk '{print $1}')"
    [ "$actual" = "2221ea88ddbb9a439a4549cb7ac61604ae1016f3ba184572d2a21f9e9325d9ca" ] \
        || die "--espeak-stage speak_lib.h sha256 mismatch: $actual (expected patched header)"
fi
if [ -n "$ESPEAK_SOURCE" ]; then
    [ -d "$ESPEAK_SOURCE" ] || die "--espeak-source is not a directory: $ESPEAK_SOURCE"
fi
case "$EPOCH" in (''|*[!0-9]*) die "--source-date-epoch must be a non-negative integer: $EPOCH" ;; esac
if [ -n "$JOBS" ]; then
    case "$JOBS" in (''|*[!0-9]*) die "--jobs must be a positive integer: $JOBS" ;; esac
    [ "$JOBS" -gt 0 ] || die "--jobs must be positive"
fi

case "$ARCH" in
    amd64|x86_64)
        CANON_ORT_ARCH="amd64"
        CANON_ORT_SHA256="88468d42d3381c18a7bd3f99a01f07293ff8c9e38f71fd5bcc5fa08c101d31bf"
        CANON_ORT_SIZE="25008897"
        ;;
    arm64|aarch64)
        CANON_ORT_ARCH="arm64"
        CANON_ORT_SHA256="7b31d696ba5020ae72c967e499e802af8123778f1540237bff155db15fe0d7d7"
        CANON_ORT_SIZE="32116504"
        ;;
    *)
        die "unsupported --arch $ARCH (want amd64/x86_64 or arm64/aarch64)"
        ;;
esac
if [ -n "$ORT_SHA256" ] && [ "$ORT_SHA256" != "$CANON_ORT_SHA256" ]; then
    die "--ort-sha256 $ORT_SHA256 does not match canonical $CANON_ORT_ARCH ORT 1.24.4 pin $CANON_ORT_SHA256"
fi
if [ -n "$ORT_SIZE" ] && [ "$ORT_SIZE" != "$CANON_ORT_SIZE" ]; then
    die "--ort-size $ORT_SIZE does not match canonical $CANON_ORT_ARCH ORT 1.24.4 pin $CANON_ORT_SIZE"
fi
ORT_SHA256="$CANON_ORT_SHA256"
ORT_SIZE="$CANON_ORT_SIZE"
case "$ORT_SHA256" in
    ????????????????????????????????????????????????????????????????) ;;
    *) die "--ort-sha256 must be 64 lowercase hex characters: $ORT_SHA256" ;;
esac
case "$ORT_SHA256" in
    *[!0-9a-f]*) die "--ort-sha256 must be 64 lowercase hex characters: $ORT_SHA256" ;;
esac
case "$ORT_SIZE" in
    ''|*[!0-9]*) die "--ort-size must be a positive integer: $ORT_SIZE" ;;
esac
[ "$ORT_SIZE" -gt 0 ] || die "--ort-size must be positive"

ORT_LIB_DIR="$(python3 -I -c 'import os,sys; print(os.path.abspath(os.path.expanduser(sys.argv[1])))' "$ORT_LIB_DIR")"
ORT_FILE="$ORT_LIB_DIR/libonnxruntime.so"
actual="$(sha256sum "$ORT_FILE" | awk '{print $1}')"
[ "$actual" = "$ORT_SHA256" ] || die "libonnxruntime.so sha256 mismatch: $actual (expected $ORT_SHA256)"
actual="$(stat -c %s "$ORT_FILE")"
[ "$actual" = "$ORT_SIZE" ] || die "libonnxruntime.so size mismatch: $actual (expected $ORT_SIZE)"

if [ -z "$WORK_DIR" ]; then
    TMP_BASE="${TMPDIR:-${TEST_TMP_ROOT:-${VOICEGO_TEST_TMP_ROOT:-$REPO_ROOT/tmp/native}}}"
    mkdir -p "$TMP_BASE"
    WORK_DIR="$(mktemp -d "$TMP_BASE/piper-streaming-native.XXXXXX")"
    CLEAN_WORK=1
else
    WORK_DIR="$(python3 -I -c 'import os,sys; print(os.path.abspath(os.path.expanduser(sys.argv[1])))' "$WORK_DIR")"
    mkdir -p "$WORK_DIR"
    CLEAN_WORK=0
fi
if [ "$KEEP_WORK" -eq 1 ]; then CLEAN_WORK=0; fi

cleanup() {
    if [ "$CLEAN_WORK" -eq 1 ] && [ -n "${WORK_DIR:-}" ]; then
        rm -rf -- "$WORK_DIR"
    fi
}
trap cleanup EXIT

RUNTIME_ARGS=()
for d in "${RUNTIME_DIRS[@]}"; do
    RUNTIME_ARGS+=(--runtime-lib-dir "$d")
done

if [ -n "$ESPEAK_SOURCE" ]; then
    SRC="$ESPEAK_SOURCE"
    if [ ! -f "$SRC/configure.ac" ] && [ -f "$SRC/source/configure.ac" ]; then
        SRC="$SRC/source"
    fi
    [ -f "$SRC/configure.ac" ] || die "no eSpeak NG configure.ac under $ESPEAK_SOURCE"
    [ -f "$SRC/src/libespeak-ng/speech.c" ] || die "source lacks src/libespeak-ng/speech.c"
    [ -f "$SRC/src/include/espeak-ng/speak_lib.h" ] || die "source lacks src/include/espeak-ng/speak_lib.h"
    if grep -q 'espeak_TextToPhonemesWithTerminator' "$SRC/src/include/espeak-ng/speak_lib.h" 2>/dev/null; then
        die "eSpeak NG source already contains espeak_TextToPhonemesWithTerminator; pass a clean pinned 1.52.0 source tree"
    fi
    check_hash() {
        local rel="$1" want="$2" got
        got="$(sha256sum "$SRC/$rel" | awk '{print $1}')"
        [ "$got" = "$want" ] || die "eSpeak NG pre-patch source hash mismatch for $rel: $got (expected $want)"
    }
    check_hash "src/libespeak-ng/speech.c" "70584c853082141ae4c1de6254e4601085ea0ca06054fb8055852fb2768a70bf"
    check_hash "src/include/espeak-ng/speak_lib.h" "3218ca1573c58f0191830425ca2ebc823f63895de5967b0d1dced987830bfdce"
    check_hash "configure.ac" "7cfaf6486602088ebed146537c78f9b67a557f8f1e57f8f458601cf4a7582c31"

    PATCHED_SRC="$WORK_DIR/patched-espeak-ng"
    rm -rf -- "$PATCHED_SRC"
    mkdir -p "$PATCHED_SRC"
    cp -a "$SRC/." "$PATCHED_SRC/"
    rm -rf -- "$PATCHED_SRC/.git"
    chmod -R u+w "$PATCHED_SRC"
    log "applying eSpeak NG backport patch in $PATCHED_SRC"
    (cd "$PATCHED_SRC" && patch -p1 --batch --forward --no-backup-if-mismatch < "$PATCH_FILE")
    grep -q 'espeak_TextToPhonemesWithTerminator' "$PATCHED_SRC/src/include/espeak-ng/speak_lib.h" \
        || die "backport patch did not update src/include/espeak-ng/speak_lib.h"
    grep -q 'espeak_TextToPhonemesWithTerminator' "$PATCHED_SRC/src/libespeak-ng/speech.c" \
        || die "backport patch did not update src/libespeak-ng/speech.c"

    STAGE="$WORK_DIR/espeak-stage"
    NATIVE_ARGS=(
        --source "$PATCHED_SRC"
        --stage "$STAGE"
        --work-dir "$WORK_DIR/espeak-build"
        --source-date-epoch "$EPOCH"
    )
    if [ -n "$JOBS" ]; then NATIVE_ARGS+=(--jobs "$JOBS"); fi
    if [ "$FORCE" -eq 1 ]; then NATIVE_ARGS+=(--force); fi
    if [ "$KEEP_WORK" -eq 1 ]; then NATIVE_ARGS+=(--keep-work); fi
    NATIVE_ARGS+=("${RUNTIME_ARGS[@]}")
    log "building patched eSpeak NG stage at $STAGE"
    bash "$ESPEAK_BUILDER" "${NATIVE_ARGS[@]}"
else
    STAGE="$ESPEAK_STAGE"
    log "using prebuilt patched eSpeak NG stage at $STAGE"
fi

BUNDLE_ARGS=(
    --repo "$REPO_ROOT"
    --out "$OUT"
    --espeak-ng-root "$STAGE"
    --ort-lib-dir "$ORT_LIB_DIR"
    --ort-sha256 "$ORT_SHA256"
    --ort-size "$ORT_SIZE"
    --arch "$ARCH"
)
if [ -n "$ESPEAK_SOURCE" ]; then BUNDLE_ARGS+=(--espeak-source "$ESPEAK_SOURCE"); fi
if [ -n "$ESPEAK_ARCHIVE" ]; then BUNDLE_ARGS+=(--espeak-archive "$ESPEAK_ARCHIVE"); fi
if [ "$FORCE" -eq 1 ]; then BUNDLE_ARGS+=(--force); fi
if [ -n "$GO_BIN" ]; then BUNDLE_ARGS+=(--go "$GO_BIN"); fi
if [ -n "$PATCHELF_BIN" ]; then BUNDLE_ARGS+=(--patchelf "$PATCHELF_BIN"); fi
if [ -n "$READELF_BIN" ]; then BUNDLE_ARGS+=(--readelf "$READELF_BIN"); fi
if [ -n "$LDD_BIN" ]; then BUNDLE_ARGS+=(--ldd "$LDD_BIN"); fi
if [ -n "$PLUGIN_LICENSE" ]; then BUNDLE_ARGS+=(--plugin-license "$PLUGIN_LICENSE"); fi
if [ -n "$ESPEAK_LICENSE" ]; then BUNDLE_ARGS+=(--espeak-license "$ESPEAK_LICENSE"); fi
if [ -n "$ESPEAK_SOURCE_OFFER" ]; then BUNDLE_ARGS+=(--espeak-source-offer "$ESPEAK_SOURCE_OFFER"); fi
if [ -n "$ORT_LICENSE" ]; then BUNDLE_ARGS+=(--onnxruntime-license "$ORT_LICENSE"); fi
if [ -n "$VERSION" ]; then BUNDLE_ARGS+=(--version "$VERSION"); fi
if [ -n "$REVISION" ]; then BUNDLE_ARGS+=(--revision "$REVISION"); fi
if [ -n "$HOST_REQUIREMENTS" ]; then BUNDLE_ARGS+=(--host-requirements "$HOST_REQUIREMENTS"); fi
if [ -n "$SIDECAR_OUT" ]; then BUNDLE_ARGS+=(--sidecar-out "$SIDECAR_OUT"); fi
if [ -n "$REPORT_OUT" ]; then BUNDLE_ARGS+=(--report "$REPORT_OUT"); fi
if [ -n "$ARCHIVE_OUT" ]; then BUNDLE_ARGS+=(--archive-out "$ARCHIVE_OUT"); fi
BUNDLE_ARGS+=("${RUNTIME_ARGS[@]}")

log "building piper-streaming bundle at $OUT"
python3 -I "$BUNDLE_BUILDER" "${BUNDLE_ARGS[@]}"
