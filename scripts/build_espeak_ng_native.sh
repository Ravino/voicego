#!/usr/bin/env bash
# Build libespeak-ng.so.1 from the pinned upstream eSpeak NG 1.52.0 source
# into a prefix containing:
#
#   include/espeak-ng/{encoding.h,espeak_ng.h,speak_lib.h}
#   include/espeak/speak_lib.h
#   lib/libespeak-ng.so.1 (+ non-glibc runtime closure)
#   share/espeak-ng-data/ (generated voice data for the data-asset builder)
#
# Audio output (pcaudiolib) and external libsonic are disabled: the engine
# plugin consumes PCM through the callback API, and sonic is an optional
# speed-up backend that would add an external runtime dependency.  Internal
# Klatt/speechPlayer/MBROLA/async support stays at upstream defaults.  The
# staged source is copied first and never modified in place.
set -euo pipefail

usage() {
    cat <<'EOF'
usage: build_espeak_ng_native.sh --source DIR --stage DIR [options]

  --source DIR               staged eSpeak NG source root (Makefile.am + configure.ac)
  --stage DIR                output prefix (include/, lib/, share/espeak-ng-data/)
  --work-dir DIR             scratch build directory (default: mktemp under TMPDIR)
  --runtime-lib-dir DIR      extra directory searched for runtime dependencies (repeatable)
  --source-date-epoch SEC    reproducible epoch (default: SOURCE_DATE_EPOCH or 0)
  --jobs N                   parallel make jobs (default: nproc)
  --keep-work                keep the scratch work directory
  --force                    allow a non-empty --stage (existing files replaced)
EOF
}

die() { echo "build_espeak_ng_native.sh: error: $*" >&2; exit 1; }
log() { echo "build_espeak_ng_native.sh: $*" >&2; }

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
if [ ! -f "$SRC/configure.ac" ] && [ -f "$SRC/source/configure.ac" ]; then
    SRC="$SOURCE/source"
fi
[ -f "$SRC/configure.ac" ] || die "no eSpeak NG configure.ac under $SOURCE"
[ -f "$SRC/Makefile.am" ] || die "source lacks Makefile.am: $SRC"
[ -f "$SRC/src/espeak-ng.c" ] || die "source lacks src/espeak-ng.c: $SRC"
[ -f "$SRC/src/libespeak-ng/compiledata.c" ] || die "source lacks src/libespeak-ng/compiledata.c: $SRC"
[ -f "$SRC/phsource/phonemes" ] || die "source lacks phsource/phonemes: $SRC"
[ -d "$SRC/dictsource" ] || die "source lacks dictsource directory: $SRC"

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
    WORK_DIR="$(mktemp -d "$TMP_BASE/espeak-ng-native.XXXXXX")"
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

SRC_COPY="$WORK_DIR/espeak-ng"
rm -rf -- "$SRC_COPY"
mkdir -p "$SRC_COPY"
cp -a "$SRC/." "$SRC_COPY/"
rm -rf -- "$SRC_COPY/.git"
chmod -R u+w "$SRC_COPY"

# Make dictionary generation byte-reproducible.  Upstream rgroup_sorter()
# breaks ties between equal (or two-byte-truncated UTF-8) group names by heap
# address, so the merged rule order for groups such as Danish ø/øs/ør and
# Thai groups depends on allocator layout and the ESPEAK_DATA_PATH length.
# Keep source order as the tie-breaker instead.
python3 -I - "$SRC_COPY/src/libespeak-ng/compiledict.c" <<'PY_PATCH'
import sys
path = sys.argv[1]
with open(path, encoding="utf-8") as f:
    text = f.read()
marker = "ESPEAK_REPRO_GROUP_ORDER"
if marker not in text:
    replacements = [
        (
            "\tint group3_ix;\n} RGROUP;",
            "\tint group3_ix;\n\tint seq; /* ESPEAK_REPRO_GROUP_ORDER */\n} RGROUP;",
        ),
        (
            "\tix = strcmp(a->name, b->name);\n\tif (ix != 0) return ix;\n\treturn (uintptr_t)a->start - (uintptr_t)b->start;",
            "\tix = strcmp(a->name, b->name);\n\tif (ix != 0) return ix;\n\t/* ESPEAK_REPRO_GROUP_ORDER: stable source order, not heap addresses */\n\tif (a->seq < b->seq) return -1;\n\tif (a->seq > b->seq) return 1;\n\treturn 0;",
        ),
        (
            "\t\t\t\tstrcpy(rgroup[n_rgroups].name, ctx->group_name);\n\t\t\t\trgroup[n_rgroups].group3_ix = ctx->group3_ix;\n\t\t\t\trgroup[n_rgroups].start = output_rule_group(n_rules, rules, ctx->group_name, &rgroup[n_rgroups].length);",
            "\t\t\t\tstrcpy(rgroup[n_rgroups].name, ctx->group_name);\n\t\t\t\trgroup[n_rgroups].group3_ix = ctx->group3_ix;\n\t\t\t\trgroup[n_rgroups].seq = n_rgroups;\n\t\t\t\trgroup[n_rgroups].start = output_rule_group(n_rules, rules, ctx->group_name, &rgroup[n_rgroups].length);",
        ),
    ]
    for old, new in replacements:
        if text.count(old) != 1:
            raise SystemExit(f"compiledict.c patch anchor count {text.count(old)}: {old!r}")
        text = text.replace(old, new)
    with open(path, "w", encoding="utf-8") as f:
        f.write(text)
PY_PATCH

COMMON_FLAGS="-O2 -g0 -fno-ident -ffile-prefix-map=$SRC_COPY=/espeak-ng -fdebug-prefix-map=$SRC_COPY=/espeak-ng -fmacro-prefix-map=$SRC_COPY=/espeak-ng"
LINK_FLAGS="-Wl,--as-needed -Wl,-z,relro -Wl,-z,now -Wl,--build-id=none"
export SOURCE_DATE_EPOCH="$EPOCH"
export LC_ALL=C LANG=C TZ=UTC

# The release tarball ships autotools inputs but no generated configure.
(
    cd "$SRC_COPY"
    ./autogen.sh
    CC="${CC:-gcc}" CXX="${CXX:-g++}" \
        CFLAGS="$COMMON_FLAGS" CXXFLAGS="$COMMON_FLAGS" LDFLAGS="$LINK_FLAGS" \
        ./configure \
            --prefix=/usr \
            --libdir=/usr/lib \
            --disable-rpath \
            --without-pcaudiolib \
            --without-sonic
    make -j "$JOBS"
)

BUILT=""
for candidate in "$SRC_COPY"/src/.libs/libespeak-ng.so.*; do
    [ -f "$candidate" ] || continue
    [ ! -L "$candidate" ] || continue
    if readelf -d "$candidate" 2>/dev/null | grep -q 'SONAME.*libespeak-ng.so.1'; then
        BUILT="$candidate"
        break
    fi
done
if [ -z "$BUILT" ]; then
    while IFS= read -r candidate; do
        [ -n "$candidate" ] || continue
        if readelf -d "$candidate" 2>/dev/null | grep -q 'SONAME.*libespeak-ng.so.1'; then
            BUILT="$candidate"
            break
        fi
    done < <(find "$SRC_COPY/src" -maxdepth 3 -type f -name 'libespeak-ng.so.*' | sort)
fi
[ -n "$BUILT" ] || die "built libespeak-ng shared library not found under $SRC_COPY/src"

DATA_SRC="$SRC_COPY/espeak-ng-data"
[ -d "$DATA_SRC" ] || die "generated espeak-ng-data directory not found: $DATA_SRC"

mkdir -p "$STAGE/lib" "$STAGE/include/espeak-ng" "$STAGE/include/espeak" "$STAGE/share"
rm -f -- "$STAGE/lib/libespeak-ng.so.1"
cp -f -- "$BUILT" "$STAGE/lib/libespeak-ng.so.1"
for header in encoding.h espeak_ng.h speak_lib.h; do
    [ -f "$SRC_COPY/src/include/espeak-ng/$header" ] || die "missing public header: $header"
    cp -f -- "$SRC_COPY/src/include/espeak-ng/$header" "$STAGE/include/espeak-ng/$header"
done
cp -f -- "$SRC_COPY/src/include/espeak/speak_lib.h" "$STAGE/include/espeak/speak_lib.h"
chmod 0644 \
    "$STAGE/lib/libespeak-ng.so.1" \
    "$STAGE/include/espeak-ng/encoding.h" \
    "$STAGE/include/espeak-ng/espeak_ng.h" \
    "$STAGE/include/espeak-ng/speak_lib.h" \
    "$STAGE/include/espeak/speak_lib.h"

rm -rf -- "$STAGE/share/espeak-ng-data"
mkdir -p "$STAGE/share/espeak-ng-data"
cp -a "$DATA_SRC/." "$STAGE/share/espeak-ng-data/"
STAGED_DATA="$STAGE/share/espeak-ng-data"
if find "$STAGED_DATA" -type l | grep -q .; then
    find "$STAGED_DATA" -type l -print >&2
    die "staged espeak-ng-data contains symlinks"
fi
if find "$STAGED_DATA" ! -type f ! -type d | grep -q .; then
    find "$STAGED_DATA" ! -type f ! -type d -print >&2
    die "staged espeak-ng-data contains non-regular entries"
fi
for required in phondata phonindex phontab phondata-manifest intonations; do
    [ -f "$STAGED_DATA/$required" ] && [ ! -L "$STAGED_DATA/$required" ] \
        || die "staged espeak-ng-data missing required file: $required"
done
[ -n "$(find "$STAGED_DATA" -maxdepth 1 -type f -name '*_dict' -print -quit)" ] \
    || die "staged espeak-ng-data has no top-level *_dict file"
[ -d "$STAGED_DATA/voices" ] && [ -n "$(find "$STAGED_DATA/voices" -type f -print -quit)" ] \
    || die "staged espeak-ng-data has no voices/ files"
for forbidden in espeak-ng-data espeak-data; do
    [ ! -e "$STAGED_DATA/$forbidden" ] || die "staged espeak-ng-data contains forbidden entry: $forbidden"
done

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
seeds = ["libespeak-ng.so.1"]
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

readelf -d "$STAGE/lib/libespeak-ng.so.1" | grep -q 'SONAME.*libespeak-ng.so.1' \
    || die "bad SONAME for libespeak-ng.so.1"
if readelf -d "$STAGE/lib/libespeak-ng.so.1" | grep -Eq 'NEEDED.*(pcaudio|portaudio|pulse|sonic|asound|jack)'; then
    die "libespeak-ng unexpectedly depends on an external audio/sonic backend"
fi

log "staged eSpeak NG library, headers and data in $STAGE"
