#!/usr/bin/env bash
# FROZEN LEGACY (pre-1.1.0): classic eSpeak 1.1.0+ links the external static
# C ABI wrapper (include/espeak_tts.h + libespeak_tts.a) from
# Ravino/voicego-engine-espeak via cmd/voicego-engine-espeak/build_native.sh.
#
# Build classic libespeak.so.1 from the pinned Debian source
# 1.48.15+dfsg-4 into a prefix containing include/ and lib/.
#
# Audio backends are disabled (AUDIO=none: the plugin consumes PCM through
# libespeak's retrieval callback).  Debian patches are applied in series order
# except the "sonic" patch, which would introduce an external libsonic
# dependency; the bundled upstream sonic.cpp is compiled into the library
# instead, keeping the runtime graph to libespeak + libstdc++/libgcc_s/glibc.
# The staged source is copied first and never modified in place.
set -euo pipefail

usage() {
    cat <<'EOF'
usage: build_espeak_native.sh --source DIR --stage DIR [options]

  --source DIR               staged Debian espeak source root (contains src/Makefile)
  --stage DIR                output prefix (include/, lib/)
  --work-dir DIR             scratch build directory (default: mktemp under TMPDIR)
  --runtime-lib-dir DIR      extra directory searched for runtime dependencies (repeatable)
  --source-date-epoch SEC    reproducible epoch (default: SOURCE_DATE_EPOCH or 0)
  --jobs N                   parallel make jobs (default: nproc)
  --keep-work                keep the scratch work directory
  --force                    allow a non-empty --stage (existing lib/include files replaced)
EOF
}

die() { echo "build_espeak_native.sh: error: $*" >&2; exit 1; }
log() { echo "build_espeak_native.sh: $*" >&2; }

SOURCE=""
STAGE=""
WORK_DIR=""
JOBS="$(nproc 2>/dev/null || echo 2)"
EPOCH="${SOURCE_DATE_EPOCH:-0}"
KEEP_WORK=0
FORCE=0
RUNTIME_DIRS=()

while [ "$#" -gt 0 ]; do
    case "$1" in
        --source) SOURCE="${2:-}"; shift 2 ;;
        --stage) STAGE="${2:-}"; shift 2 ;;
        --work-dir) WORK_DIR="${2:-}"; shift 2 ;;
        --runtime-lib-dir) RUNTIME_DIRS+=("${2:-}"); shift 2 ;;
        --source-date-epoch) EPOCH="${2:-}"; shift 2 ;;
        --jobs) JOBS="${2:-}"; shift 2 ;;
        --keep-work) KEEP_WORK=1; shift ;;
        --force) FORCE=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown argument: $1" ;;
    esac
done

[ -n "$SOURCE" ] || die "--source is required"
[ -n "$STAGE" ] || die "--stage is required"
[ -d "$SOURCE" ] || die "source directory does not exist: $SOURCE"
case "$EPOCH" in (''|*[!0-9]*) die "--source-date-epoch must be a non-negative integer: $EPOCH" ;; esac
case "$JOBS" in (''|*[!0-9]*) die "--jobs must be a positive integer: $JOBS" ;; esac
[ "$JOBS" -gt 0 ] || die "--jobs must be positive"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

SRC="$SOURCE"
if [ ! -f "$SRC/src/Makefile" ] && [ -f "$SRC/espeak/src/Makefile" ]; then
    SRC="$SOURCE/espeak"
fi
[ -f "$SRC/src/Makefile" ] || die "no classic espeak src/Makefile under $SOURCE"
[ -f "$SRC/src/speak_lib.h" ] || die "source lacks src/speak_lib.h: $SRC"

STAGE="$(python3 -I -c 'import os,sys; print(os.path.abspath(sys.argv[1]))' "$STAGE")"
if [ -e "$STAGE" ] && [ ! -d "$STAGE" ]; then
    die "stage path exists and is not a directory: $STAGE"
fi
if [ -d "$STAGE" ] && [ -n "$(ls -A "$STAGE" 2>/dev/null)" ] && [ "$FORCE" -ne 1 ]; then
    die "stage directory must be absent or empty (use --force to replace): $STAGE"
fi

if [ -z "$WORK_DIR" ]; then
    TMP_BASE="${TMPDIR:-${TEST_TMP_ROOT:-${VOICEGO_TEST_TMP_ROOT:-$REPO_ROOT/tmp/native}}}"
    mkdir -p "$TMP_BASE"
    WORK_DIR="$(mktemp -d "$TMP_BASE/espeak-native.XXXXXX")"
    CLEAN_WORK=1
else
    WORK_DIR="$(python3 -I -c 'import os,sys; print(os.path.abspath(sys.argv[1]))' "$WORK_DIR")"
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

SRC_COPY="$WORK_DIR/espeak"
rm -rf -- "$SRC_COPY"
mkdir -p "$SRC_COPY"
cp -a "$SRC/." "$SRC_COPY/"
rm -rf -- "$SRC_COPY/.git"

# Apply Debian patches in series order, skipping "sonic" (see header).
SERIES="$SRC_COPY/debian/patches/series"
[ -f "$SERIES" ] || die "missing Debian patch series: $SERIES"
while IFS= read -r patch_name; do
    patch_name="${patch_name%%#*}"
    patch_name="$(printf '%s' "$patch_name" | tr -d '[:space:]')"
    [ -n "$patch_name" ] || continue
    if [ "$patch_name" = "sonic" ]; then
        log "skipping Debian sonic patch to keep the runtime self-contained"
        continue
    fi
    patch_file="$SRC_COPY/debian/patches/$patch_name"
    [ -f "$patch_file" ] || die "missing Debian patch: $patch_file"
    if patch -d "$SRC_COPY" -p1 -R --dry-run --batch --force <"$patch_file" >/dev/null 2>&1; then
        continue
    fi
    patch -d "$SRC_COPY" -p1 --forward --batch --no-backup-if-mismatch <"$patch_file" \
        || die "Debian patch failed: $patch_name"
done <"$SERIES"

# Debian build rules copy portaudio19.h to portaudio.h; keep the tree
# self-consistent even though AUDIO=none does not use a portaudio backend.
if [ -f "$SRC_COPY/src/portaudio19.h" ]; then
    cp -f -- "$SRC_COPY/src/portaudio19.h" "$SRC_COPY/src/portaudio.h"
fi

COMMON_FLAGS="-O2 -g0 -fno-ident -ffile-prefix-map=$SRC_COPY=/espeak -fdebug-prefix-map=$SRC_COPY=/espeak -fmacro-prefix-map=$SRC_COPY=/espeak"
LINK_FLAGS="-Wl,--as-needed -Wl,-z,relro -Wl,-z,now -Wl,--build-id=none"
export SOURCE_DATE_EPOCH="$EPOCH"
export LC_ALL=C LANG=C TZ=UTC

make -C "$SRC_COPY/src" -j "$JOBS" \
    CXX="${CXX:-g++}" \
    AUDIO=none \
    DATADIR=/usr/share/espeak-data \
    CXXFLAGS="$COMMON_FLAGS" \
    LDFLAGS="$LINK_FLAGS" \
    libespeak.so

BUILT=""
for candidate in "$SRC_COPY/src/libespeak.so.1.1.48" "$SRC_COPY/src/libespeak.so.1.48"; do
    if [ -f "$candidate" ] && [ ! -L "$candidate" ]; then
        BUILT="$candidate"
        break
    fi
done
if [ -z "$BUILT" ]; then
    BUILT="$(find "$SRC_COPY/src" -maxdepth 1 -type f -name 'libespeak.so.*' | sort | head -n 1)"
fi
[ -n "$BUILT" ] || die "built libespeak shared library not found under $SRC_COPY/src"

mkdir -p "$STAGE/lib" "$STAGE/include/espeak"
rm -f -- "$STAGE/lib/libespeak.so.1"
cp -f -- "$BUILT" "$STAGE/lib/libespeak.so.1"
cp -f -- "$SRC_COPY/src/speak_lib.h" "$STAGE/include/espeak/speak_lib.h"
chmod 0644 "$STAGE/lib/libespeak.so.1" "$STAGE/include/espeak/speak_lib.h"

RUNTIME_ARGS=()
for d in "${RUNTIME_DIRS[@]}"; do
    RUNTIME_ARGS+=(--runtime-lib-dir "$d")
done
python3 -I - "$SCRIPT_DIR" "$STAGE/lib" "${RUNTIME_ARGS[@]}" <<'PY'
from pathlib import Path
import sys
script_dir = Path(sys.argv[1])
sys.path.insert(0, str(script_dir))
import native_bundle_common as native

dest = Path(sys.argv[2])
seeds = ["libespeak.so.1"]
extra = []
args = sys.argv[3:]
i = 0
while i < len(args):
    if args[i] == "--runtime-lib-dir":
        if i + 1 >= len(args):
            raise SystemExit("missing --runtime-lib-dir argument")
        extra.append(Path(args[i + 1]))
        i += 2
    else:
        raise SystemExit(f"unknown argument: {args[i]}")
search = native.default_runtime_search_dirs()
native.collect_runtime_libraries([dest] + extra, seeds, dest, search_dirs=search)
PY

for f in "$STAGE"/lib/*; do
    [ -f "$f" ] || continue
    [ ! -L "$f" ] || die "symlink in staged lib directory: $f"
    chmod 0644 "$f"
    if head -c 4 "$f" 2>/dev/null | grep -q $'\x7fELF'; then
        strip --strip-unneeded "$f"
    fi
done

readelf -d "$STAGE/lib/libespeak.so.1" | grep -q 'SONAME.*libespeak.so.1' || die "bad SONAME for libespeak.so.1"
if readelf -d "$STAGE/lib/libespeak.so.1" | grep -Eq 'NEEDED.*(portaudio|pulse|sonic)'; then
    die "libespeak unexpectedly depends on an audio/sonic backend"
fi

log "staged classic espeak library in $STAGE"
