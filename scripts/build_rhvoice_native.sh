#!/usr/bin/env bash
# FROZEN LEGACY (pre-1.1.0): RHVoice 1.1.0+ links the external static C ABI
# wrapper (include/rhvoice_tts.h + libRHVoice_tts.a) from
# Ravino/voicego-engine-rhvoice via cmd/voicego-engine-rhvoice/build_native.sh.
#
# Build the minimal RHVoice native runtime (RHVoice + RHVoice_core) from a
# staged source tree into a prefix containing include/ and lib/.
#
# The staged source is never modified in place: it is copied into a scratch
# work directory, where the small deterministic build fixes are applied to the
# copy:
#   * CMake target versions/SOVERSIONs match the upstream SCons ABI
#     (libRHVoice.so.5.4.0 / libRHVoice_core.so.10.3.0);
#   * upstream CMake harden() is reduced to the explicit Debian-11 hardening
#     flags below (no sanitizer/LTO flags);
#   * the sole Boost use in src/core/voice.cpp (ASCII lower-case + '-' -> '_')
#     is replaced with standard C++ so the minimal build needs no Boost
#     submodule.  The package client is disabled by ENABLE_PKG=0.
#
# All non-glibc DT_NEEDED libraries are copied next to RHVoice in lib/ and
# stripped.  The caller still runs the ELF audit on the final bundle.
set -euo pipefail

usage() {
    cat <<'EOF'
usage: build_rhvoice_native.sh --source DIR --stage DIR [options]

  --source DIR               staged source root (contains RHVoice/ or CMakeLists.txt)
  --stage DIR                output prefix (include/, lib/)
  --work-dir DIR             scratch build directory (default: mktemp under TMPDIR)
  --runtime-lib-dir DIR      extra directory searched for runtime dependencies (repeatable)
  --source-date-epoch SEC    reproducible epoch (default: SOURCE_DATE_EPOCH or 0)
  --jobs N                   parallel make jobs (default: nproc)
  --keep-work                keep the scratch work directory
  --force                    allow a non-empty --stage (existing lib/include files replaced)
EOF
}

die() { echo "build_rhvoice_native.sh: error: $*" >&2; exit 1; }
log() { echo "build_rhvoice_native.sh: $*" >&2; }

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
if [ ! -f "$SRC/CMakeLists.txt" ] && [ -f "$SRC/RHVoice/CMakeLists.txt" ]; then
    SRC="$SOURCE/RHVoice"
fi
[ -f "$SRC/CMakeLists.txt" ] || die "no RHVoice CMakeLists.txt under $SOURCE"
[ -f "$SRC/src/lib/CMakeLists.txt" ] || die "source lacks src/lib/CMakeLists.txt: $SRC"
[ -f "$SRC/src/core/CMakeLists.txt" ] || die "source lacks src/core/CMakeLists.txt: $SRC"

# Resolve the stage path without requiring the stage itself to exist yet.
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
    WORK_DIR="$(mktemp -d "$TMP_BASE/rhvoice-native.XXXXXX")"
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

SRC_COPY="$WORK_DIR/RHVoice"
BUILD_DIR="$WORK_DIR/build"
rm -rf -- "$SRC_COPY" "$BUILD_DIR"
mkdir -p "$SRC_COPY" "$BUILD_DIR"
cp -a "$SRC/." "$SRC_COPY/"
rm -rf -- "$SRC_COPY/.git"
# Never carry host-specific build products into the deterministic source copy.
find "$SRC_COPY" -type f \( -name '*.o' -o -name '*.so' -o -name '*.so.*' \) -delete

python3 -I - "$SRC_COPY" <<'PY'
from pathlib import Path
import sys

root = Path(sys.argv[1])

def replace_once(path: Path, old: str, new: str, *, what: str) -> None:
    text = path.read_text(encoding="utf-8")
    if old not in text:
        raise SystemExit(f"expected build patch not found in {path}: {what}")
    if text.count(old) != 1:
        raise SystemExit(f"ambiguous build patch in {path}: {what}")
    path.write_text(text.replace(old, new), encoding="utf-8")

# Match upstream SCons libversions (src/lib/SConscript libversion=5.4.0,
# src/core/SConscript libversion=10.3.0).  CMake upstream derives these from
# the package version, which is 1.18.5 and would produce wrong SONAMEs.
replace_once(
    root / "src/lib/CMakeLists.txt",
    'set_target_properties(RHVoice PROPERTIES VERSION "${RHVOICE_VERSION}" SOVERSION "${RHVOICE_VERSION_MAJOR}")',
    'set_target_properties(RHVoice PROPERTIES VERSION 5.4.0 SOVERSION 5)',
    what="RHVoice ABI",
)
replace_once(
    root / "src/core/CMakeLists.txt",
    'set_target_properties(RHVoice_core PROPERTIES VERSION "${RHVOICE_VERSION}" SOVERSION "${RHVOICE_VERSION_MAJOR}")',
    'set_target_properties(RHVoice_core PROPERTIES VERSION 10.3.0 SOVERSION 10)',
    what="RHVoice_core ABI",
)

# Reduce upstream harden() to explicit, reproducible hardening.  Upstream's
# default list contains sanitizer/CFI flags that require Clang and also turns
# on LTO through PARENT_SCOPE.
hardening = root / "cmake/Hardening.cmake"
text = hardening.read_text(encoding="utf-8")
needle = "function(harden target)\n"
if needle not in text:
    raise SystemExit("expected harden(target) not found in Hardening.cmake")
replacement = """function(harden target)
\tif(HARDENING_PIC)
\t\tsetupPIC("${target}")
\tendif()
\tset_target_properties(${target} PROPERTIES COMPILE_FLAGS "-fstack-protector-strong" LINK_FLAGS "-Wl,--as-needed -Wl,-z,relro -Wl,-z,now -Wl,--build-id=none")
\ttarget_compile_options(${target} PRIVATE -D_FORTIFY_SOURCE=2)
\treturn()
"""
# Keep the rest of the file intact (CMake parses it), only the function body
# is short-circuited by return().  Remove the IPO mutation as well.
text = text.replace(needle, replacement, 1)
text = text.replace("\t\tset(CMAKE_INTERPROCEDURAL_OPTIMIZATION ON PARENT_SCOPE)\n", "")
hardening.write_text(text, encoding="utf-8")

# The minimal core build has exactly one Boost dependency in voice.cpp:
# boost::to_lower_copy(name, std::locale::classic()) + replace "-" with "_".
# The package client that needs Boost/json/interprocess is disabled by
# ENABLE_PKG=0.  Keep byte-for-byte ASCII classic-locale behaviour.
voice = root / "src/core/voice.cpp"
text = voice.read_text(encoding="utf-8")
old_include = '#include "boost/algorithm/string.hpp"\n'
if old_include not in text:
    raise SystemExit("expected boost include not found in voice.cpp")
text = text.replace(old_include, "", 1)
if "#include <algorithm>" not in text:
    text = text.replace("#include <locale>\n", "#include <algorithm>\n#include <locale>\n#include <string>\n", 1)
old_expr = 'id=boost::replace_all_copy(boost::to_lower_copy(name.get(), std::locale::classic()), "-", "_");'
new_expr = '''{
        std::string id_value(name.get());
        std::transform(id_value.begin(), id_value.end(), id_value.begin(),
          [](unsigned char c) {
            return static_cast<char>((c >= 'A' && c <= 'Z') ? (c - 'A' + 'a') : c);
          });
        std::replace(id_value.begin(), id_value.end(), '-', '_');
        id=id_value;
      }'''
if old_expr not in text:
    raise SystemExit("expected boost expression not found in voice.cpp")
text = text.replace(old_expr, new_expr, 1)
voice.write_text(text, encoding="utf-8")
PY

COMMON_FLAGS="-O2 -g0 -fno-ident -ffile-prefix-map=$SRC_COPY=/rhvoice -fdebug-prefix-map=$SRC_COPY=/rhvoice -fmacro-prefix-map=$SRC_COPY=/rhvoice"
LINK_FLAGS="-Wl,--as-needed -Wl,-z,relro -Wl,-z,now -Wl,--build-id=none"
export SOURCE_DATE_EPOCH="$EPOCH"
export LC_ALL=C LANG=C TZ=UTC

cmake -S "$SRC_COPY" -B "$BUILD_DIR" -G "Unix Makefiles" \
    -DCMAKE_BUILD_TYPE=Release \
    -DCMAKE_C_COMPILER="${CC:-gcc}" \
    -DCMAKE_CXX_COMPILER="${CXX:-g++}" \
    -DCMAKE_INSTALL_PREFIX="$STAGE" \
    -DCMAKE_INSTALL_LIBDIR=lib \
    -DCMAKE_C_FLAGS="$COMMON_FLAGS" \
    -DCMAKE_CXX_FLAGS="$COMMON_FLAGS" \
    -DCMAKE_SHARED_LINKER_FLAGS="$LINK_FLAGS" \
    -DCMAKE_EXE_LINKER_FLAGS="$LINK_FLAGS" \
    -DCMAKE_SKIP_BUILD_RPATH=ON \
    -DCMAKE_BUILD_WITH_INSTALL_RPATH=OFF \
    -DCMAKE_SKIP_INSTALL_RPATH=ON \
    -DCMAKE_POSITION_INDEPENDENT_CODE=ON \
    -DWITH_DATA=OFF \
    -DWITH_CLI11=OFF \
    -DENABLE_SONIC=OFF \
    -DENABLE_MAGE=OFF \
    -DENABLE_PKG=OFF \
    -DBUILD_CLIENT=OFF \
    -DBUILD_UTILS=OFF \
    -DBUILD_TESTS=OFF \
    -DBUILD_SERVICE=OFF \
    -DBUILD_SPEECHDISPATCHER_MODULE=OFF \
    -DWITH_LIBAO=OFF \
    -DWITH_PULSE=OFF \
    -DWITH_PORTAUDIO=OFF \
    -DHARDENING_PIC=ON \
    -DRHVOICE_VERSION_FROM_GIT=v1.18.5 \
    -DRHVOICE_VERSION_TIME="$EPOCH" \
    -DRHVOICE_VERSION_EXPORT=v1.18.5 \
    -DCMAKE_FIND_PACKAGE_PREFER_CONFIG=OFF

cmake --build "$BUILD_DIR" --target RHVoice RHVoice_core -j "$JOBS"

# Locate the real versioned files; never copy a symlink into the prefix.
find_one() {
    local pattern="$1"
    local found
    found="$(find "$BUILD_DIR" -type f -name "$pattern" | sort | head -n 1)"
    [ -n "$found" ] || die "built library matching $pattern not found under $BUILD_DIR"
    printf '%s\n' "$found"
}
RHVOICE_BUILT="$(find_one 'libRHVoice.so.5.4.0')"
CORE_BUILT="$(find_one 'libRHVoice_core.so.10.3.0')"

mkdir -p "$STAGE/lib" "$STAGE/include"
rm -f -- "$STAGE/lib/libRHVoice.so.5" "$STAGE/lib/libRHVoice_core.so.10"
cp -f -- "$RHVOICE_BUILT" "$STAGE/lib/libRHVoice.so.5"
cp -f -- "$CORE_BUILT" "$STAGE/lib/libRHVoice_core.so.10"
cp -f -- "$SRC_COPY/src/include/RHVoice.h" "$STAGE/include/RHVoice.h"
cp -f -- "$SRC_COPY/src/include/RHVoice_common.h" "$STAGE/include/RHVoice_common.h"
chmod 0644 "$STAGE/lib/libRHVoice.so.5" "$STAGE/lib/libRHVoice_core.so.10" \
    "$STAGE/include/RHVoice.h" "$STAGE/include/RHVoice_common.h"

# Bundle the non-glibc runtime closure (including libstdc++ and libgcc_s).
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
seeds = ["libRHVoice.so.5", "libRHVoice_core.so.10"]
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

# Finalize the prefix: all regular ELF libraries are stripped and 0644.
for f in "$STAGE"/lib/*; do
    [ -f "$f" ] || continue
    [ ! -L "$f" ] || die "symlink in staged lib directory: $f"
    chmod 0644 "$f"
    if head -c 4 "$f" 2>/dev/null | grep -q $'\x7fELF'; then
        strip --strip-unneeded "$f"
    fi
done

# Verify the SONAMEs and that hts_engine remained embedded in RHVoice_core.
readelf -d "$STAGE/lib/libRHVoice.so.5" | grep -q 'SONAME.*libRHVoice.so.5' || die "bad SONAME for libRHVoice.so.5"
readelf -d "$STAGE/lib/libRHVoice_core.so.10" | grep -q 'SONAME.*libRHVoice_core.so.10' || die "bad SONAME for libRHVoice_core.so.10"
if find "$STAGE" -maxdepth 2 -type f -name 'libhts_engine*' | grep -q .; then
    die "hts_engine was unexpectedly installed as a separate library"
fi
if readelf -d "$STAGE/lib/libRHVoice_core.so.10" | grep -q 'NEEDED.*libhts_engine'; then
    die "RHVoice_core unexpectedly depends on a separate libhts_engine"
fi

log "staged RHVoice libraries in $STAGE"
