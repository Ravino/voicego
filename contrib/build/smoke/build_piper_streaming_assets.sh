#!/usr/bin/env bash
# FROZEN LEGACY data builder for the piper-streaming-models lock entry
# (split-streaming-bundle-v1). Retained for the ADR-0024 deprecation window;
# new catalog builds verify the immutable external voicepacks-v1 release with
# scripts/build_piper_streaming_voice_assets.py.
#
# Build deterministic piper-streaming catalog data assets from the pinned
# upstream Piper model archives.
#
# Usage:
#   contrib/build/smoke/build_piper_streaming_assets.sh \
#     --lock FILE --out DIR --work-dir DIR [--version VERSION] \
#     [--qualification-evidence DIR] \
#     [--threads N] [--reps-long N] [--reps-medium N] [--reps-short N] \
#     [--python PYTHON]
#
# The host Python must be 3.12+ with the dependencies pinned in
# requirements-piper-streaming.txt (evidence mode needs onnx only).  The
# wrapper downloads the five lock-pinned vits-piper-*.tar.bz2 archives into
# <work-dir>/upstream (verifying sha256 and size), splits every model fresh in
# <work-dir>/splits, and writes the five archives, .sha256 sidecars and
# piper-streaming-models-manifest.json into --out.  By default it measures
# live qualification timing.  With --qualification-evidence DIR it instead
# binds the recorded reference-host <voice>.qualification.json reports in DIR
# to the fresh splits and re-evaluates the checks without timing.  The reports
# stay in --work-dir, never in --out or inside a bundle.  The --out directory
# is rebuilt from scratch; do not point it at shared data-assets output.
set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
LOCK="$REPO_ROOT/plugins/upstreams.lock.json"
OUT=""
WORK_DIR=""
VERSION="1.0.0"
THREADS="4"
REPS_LONG="7"
REPS_MEDIUM="9"
REPS_SHORT="11"
QUALIFICATION_EVIDENCE=""
PYTHON="${PYTHON:-python3}"

die() { printf 'ERROR: %s\n' "$*" >&2; exit 2; }
usage() {
    sed -n '2,/^set -Eeuo pipefail$/p' "${BASH_SOURCE[0]}" | sed '$d' | sed 's/^# \{0,1\}//'
}

while [ "$#" -gt 0 ]; do
    case "$1" in
        --lock) [ "$#" -ge 2 ] || die "--lock needs a value"; LOCK="$2"; shift 2 ;;
        --out) [ "$#" -ge 2 ] || die "--out needs a value"; OUT="$2"; shift 2 ;;
        --work-dir) [ "$#" -ge 2 ] || die "--work-dir needs a value"; WORK_DIR="$2"; shift 2 ;;
        --version) [ "$#" -ge 2 ] || die "--version needs a value"; VERSION="$2"; shift 2 ;;
        --threads) [ "$#" -ge 2 ] || die "--threads needs a value"; THREADS="$2"; shift 2 ;;
        --reps-long) [ "$#" -ge 2 ] || die "--reps-long needs a value"; REPS_LONG="$2"; shift 2 ;;
        --reps-medium) [ "$#" -ge 2 ] || die "--reps-medium needs a value"; REPS_MEDIUM="$2"; shift 2 ;;
        --reps-short) [ "$#" -ge 2 ] || die "--reps-short needs a value"; REPS_SHORT="$2"; shift 2 ;;
        --qualification-evidence)
            [ "$#" -ge 2 ] || die "--qualification-evidence needs a value"
            QUALIFICATION_EVIDENCE="$2"; shift 2 ;;
        --python) [ "$#" -ge 2 ] || die "--python needs a value"; PYTHON="$2"; shift 2 ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown option: $1 (try --help)" ;;
    esac
done

[ -n "$OUT" ] || die "--out is required"
[ -n "$WORK_DIR" ] || die "--work-dir is required"
[ -f "$LOCK" ] || die "missing lock file: $LOCK"
[ -z "$QUALIFICATION_EVIDENCE" ] || [ -d "$QUALIFICATION_EVIDENCE" ] || \
    die "missing qualification evidence directory: $QUALIFICATION_EVIDENCE"
case "$VERSION" in ''|*[!0-9.]*) die "invalid --version: $VERSION" ;; esac
for n in "$THREADS" "$REPS_LONG" "$REPS_MEDIUM" "$REPS_SHORT"; do
    case "$n" in ''|*[!0-9]*|0) die "threads/repetition counts must be positive integers" ;; esac
done
export PYTHONDONTWRITEBYTECODE=1
"$PYTHON" -B -c 'import sys; raise SystemExit(0 if sys.version_info >= (3, 12) else 1)' || \
    die "python3 >= 3.12 is required for piper-streaming split/qualify (got $("$PYTHON" --version 2>&1))"

mkdir -p "$WORK_DIR"
upstream="$WORK_DIR/upstream"
splits="$WORK_DIR/splits"
rm -rf "$splits" "$OUT"
mkdir -p "$upstream" "$splits" "$OUT"

"$PYTHON" -B "$SCRIPT_DIR/fetch_piper_models.py" \
    --lock "$LOCK" \
    --entry piper-models \
    --out "$upstream"

PACKAGE_ARGS=(
    package-set
    --archives-dir "$upstream"
    --lock "$LOCK"
    --out "$OUT"
    --manifest-out "$OUT/piper-streaming-models-manifest.json"
    --work-dir "$splits"
    --version "$VERSION"
    --threads "$THREADS"
    --reps-long "$REPS_LONG"
    --reps-medium "$REPS_MEDIUM"
    --reps-short "$REPS_SHORT"
)
if [ -n "$QUALIFICATION_EVIDENCE" ]; then
    PACKAGE_ARGS+=(--qualification-evidence "$QUALIFICATION_EVIDENCE")
fi
"$PYTHON" -B "$REPO_ROOT/scripts/piper_streaming_models.py" "${PACKAGE_ARGS[@]}"
