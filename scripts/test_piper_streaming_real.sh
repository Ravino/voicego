#!/usr/bin/env bash
# test_piper_streaming_real.sh — run the piper-streaming install-contract check
# and the real-tag (CGO/ORT/eSpeak-NG) plugin tests without touching the live
# daemon or audio stack.
#
# The runner first executes scripts/test_piper_streaming_contract.sh (plugin
# bundle layout/manifest/requirement contract plus voice asset flat-root
# contract, including negative cases), then compiles and runs
#   go test -count=1 -v -tags piper_streaming_real ./cmd/voicego-engine-piper-streaming
# with CGO flags and library paths resolved from local artifacts:
#   - patched eSpeak NG stage (default
#     build/piper-streaming-native-work/espeak-stage, kept by
#     scripts/build_piper_streaming_native.sh --keep-work);
#   - ORT 1.24.4 libonnxruntime.so (default: bundle lib/ or
#     build/piper-bundle/lib; override with PIPER_STREAMING_ORT_LIB_DIR);
#   - a qualified flat-root voice bundle (PIPER_STREAMING_REAL_BUNDLE, or
#     PIPER_STREAMING_REAL_MODEL_ARCHIVE, or a local
#     build/piper-streaming-split/dist-*/piper-streaming-en_US-amy-low-*.tar.gz
#     extracted into the project temp root). No network is used.
#
# Safe on hosts without ORT/eSpeak/model inputs: each missing prerequisite is
# reported explicitly and the script exits 0 with SKIP (exit 3 with
# PIPER_STREAMING_REAL_STRICT=1). It is not part of `make gate`; run it via
# `make piper-streaming-real-test` after building the native artifacts.
#
# Usage:
#   scripts/test_piper_streaming_real.sh
#
# Environment:
#   GO                              go command (default: go)
#   PIPER_STREAMING_ESPEAK_STAGE    patched eSpeak NG stage directory
#   PIPER_STREAMING_ORT_LIB_DIR     directory containing libonnxruntime.so
#   PIPER_STREAMING_REAL_BUNDLE     qualified voice bundle directory
#   PIPER_STREAMING_REAL_MODEL_ARCHIVE
#                                   qualified voice asset .tar.gz
#   PIPER_STREAMING_BUNDLE          plugin bundle for the contract check
#   PIPER_STREAMING_TEST_TMP        scratch parent (default <repo>/tmp/piper-streaming-test)
#   PIPER_STREAMING_REAL_STRICT     1 -> missing prerequisites exit 3 (default 0)
#   PIPER_STREAMING_SKIP_CONTRACT   1 -> skip the contract check (default 0)
#   PIPER_STREAMING_TEST_TIMEOUT    go test timeout (default 600s)
#
# Exit codes:
#   0 pass (or clear SKIP for missing local native/model inputs)
#   1 test or contract failure
#   2 usage / bad explicit input / tool error
#   3 PIPER_STREAMING_REAL_STRICT=1 and prerequisites were missing
set -uo pipefail
umask 022

HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
STRICT="${PIPER_STREAMING_REAL_STRICT:-0}"
SKIP_CONTRACT="${PIPER_STREAMING_SKIP_CONTRACT:-0}"
TIMEOUT="${PIPER_STREAMING_TEST_TIMEOUT:-600s}"
TMP_BASE="${PIPER_STREAMING_TEST_TMP:-${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${REPO_ROOT}/tmp}}/piper-streaming-test}"
BUNDLE="${PIPER_STREAMING_BUNDLE:-${REPO_ROOT}/build/piper-streaming-bundle}"

case "${TMP_BASE}" in
    /*) ;;
    *) TMP_BASE="${REPO_ROOT}/${TMP_BASE}" ;;
esac
if [[ -z "${TMP_BASE}" || "${TMP_BASE}" == "/" ]]; then
    echo "test_piper_streaming_real.sh: refusing unsafe scratch root: ${TMP_BASE}" >&2
    exit 2
fi
if [[ "${STRICT}" != "0" && "${STRICT}" != "1" ]]; then
    echo "test_piper_streaming_real.sh: PIPER_STREAMING_REAL_STRICT must be 0 or 1" >&2
    exit 2
fi
if ! command -v "${GO_BIN}" >/dev/null 2>&1; then
    echo "FATAL: go command not found: ${GO_BIN}" >&2
    echo "       source .envrc or export PATH/GOPATH/GOCACHE/GOTOOLCHAIN from .envrc" >&2
    exit 2
fi
if ! command -v python3 >/dev/null 2>&1; then
    echo "FATAL: python3 is required for bundle/archive checks" >&2
    exit 2
fi
cd "${REPO_ROOT}" || exit 2

mkdir -p -- "${TMP_BASE}"
SCRATCH="$(mktemp -d "${TMP_BASE}/piper-streaming-real.XXXXXX")"
cleanup() {
    local rc=$?
    trap - EXIT INT TERM HUP
    if [[ -n "${SCRATCH:-}" && "${SCRATCH}" == "${TMP_BASE}"/piper-streaming-real.* && -d "${SCRATCH}" ]]; then
        rm -rf -- "${SCRATCH}"
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# Resolve the voice model source (bundle directory or archive) first so the
# contract check can validate the archive's flat-root/qualification metadata.
MODEL_DIR="${PIPER_STREAMING_REAL_BUNDLE:-}"
MODEL_ARCHIVE="${PIPER_STREAMING_REAL_MODEL_ARCHIVE:-}"
MODEL_ERROR=""
if [[ -n "${MODEL_DIR}" ]]; then
    if [[ "${MODEL_DIR}" != /* ]]; then
        MODEL_DIR="${REPO_ROOT}/${MODEL_DIR}"
    fi
    if [[ ! -d "${MODEL_DIR}" ]]; then
        MODEL_ERROR="PIPER_STREAMING_REAL_BUNDLE is not a directory: ${MODEL_DIR}"
        MODEL_DIR=""
    fi
elif [[ -n "${MODEL_ARCHIVE}" ]]; then
    if [[ "${MODEL_ARCHIVE}" != /* ]]; then
        MODEL_ARCHIVE="${REPO_ROOT}/${MODEL_ARCHIVE}"
    fi
    if [[ ! -f "${MODEL_ARCHIVE}" ]]; then
        MODEL_ERROR="PIPER_STREAMING_REAL_MODEL_ARCHIVE is not a file: ${MODEL_ARCHIVE}"
        MODEL_ARCHIVE=""
    fi
else
    for cand in "${REPO_ROOT}"/build/piper-streaming-split/dist-*/piper-streaming-en_US-amy-low-*.tar.gz; do
        if [[ -f "${cand}" ]]; then
            MODEL_ARCHIVE="${cand}"
        fi
    done
fi

# Install-contract check, including plugin bundle and voice layout negatives.
if [[ "${SKIP_CONTRACT}" != "1" ]]; then
    env_args=(
        "PIPER_STREAMING_BUNDLE=${BUNDLE}"
        "PIPER_STREAMING_TEST_TMP=${TMP_BASE}"
        "PIPER_STREAMING_CONTRACT_STRICT=${STRICT}"
    )
    if [[ -n "${MODEL_ARCHIVE}" ]]; then
        env_args+=("PIPER_STREAMING_VOICE_ARCHIVE=${MODEL_ARCHIVE}")
    fi
    env "${env_args[@]}" bash "${HERE}/test_piper_streaming_contract.sh"
    contract_rc=$?
    if [[ "${contract_rc}" -eq 3 ]]; then
        exit 3
    elif [[ "${contract_rc}" -ne 0 ]]; then
        exit "${contract_rc}"
    fi
fi

if [[ -n "${MODEL_ERROR}" ]]; then
    echo "FATAL: piper-streaming real tests: ${MODEL_ERROR}" >&2
    exit 2
fi

# Resolve ORT shared library directory.
ORT_DIR="${PIPER_STREAMING_ORT_LIB_DIR:-}"
if [[ -n "${ORT_DIR}" ]]; then
    case "${ORT_DIR}" in
        /*) ;;
        *) ORT_DIR="${REPO_ROOT}/${ORT_DIR}" ;;
    esac
fi
ORT_MISSING=""
if [[ -n "${ORT_DIR}" ]]; then
    if [[ ! -f "${ORT_DIR}/libonnxruntime.so" ]]; then
        ORT_MISSING="PIPER_STREAMING_ORT_LIB_DIR has no libonnxruntime.so: ${ORT_DIR}"
        ORT_DIR=""
    fi
else
    for cand in \
        "${REPO_ROOT}/build/piper-streaming-bundle/lib" \
        "${REPO_ROOT}/build/piper-bundle/lib"; do
        if [[ -f "${cand}/libonnxruntime.so" ]]; then
            ORT_DIR="${cand}"
            break
        fi
    done
    if [[ -z "${ORT_DIR}" ]]; then
        ORT_MISSING="ORT 1.24.4 libonnxruntime.so not found (set PIPER_STREAMING_ORT_LIB_DIR; expected build/piper-streaming-bundle/lib or build/piper-bundle/lib)"
    fi
fi

# Resolve the patched eSpeak NG stage.
STAGE="${PIPER_STREAMING_ESPEAK_STAGE:-${REPO_ROOT}/build/piper-streaming-native-work/espeak-stage}"
case "${STAGE}" in
    /*) ;;
    *) STAGE="${REPO_ROOT}/${STAGE}" ;;
esac
STAGE_MISSING=""
if [[ ! -f "${STAGE}/include/espeak-ng/speak_lib.h" || ! -f "${STAGE}/lib/libespeak-ng.so.1" ]]; then
    STAGE_MISSING="patched eSpeak NG stage not found at ${STAGE} (run scripts/build_piper_streaming_native.sh with --espeak-source <pinned tree> --keep-work, or set PIPER_STREAMING_ESPEAK_STAGE)"
elif ! grep -q 'espeak_TextToPhonemesWithTerminator' "${STAGE}/include/espeak-ng/speak_lib.h"; then
    STAGE_MISSING="eSpeak NG stage header lacks espeak_TextToPhonemesWithTerminator backport: ${STAGE}/include/espeak-ng/speak_lib.h"
fi

# Collect missing prerequisites; skip clearly rather than failing obscurely.
MISSING=()
if [[ -n "${ORT_MISSING}" ]]; then
    MISSING+=("${ORT_MISSING}")
fi
if [[ -n "${STAGE_MISSING}" ]]; then
    MISSING+=("${STAGE_MISSING}")
fi
if [[ -z "${MODEL_DIR}" && -z "${MODEL_ARCHIVE}" ]]; then
    MISSING+=("qualified piper-streaming voice bundle not found (set PIPER_STREAMING_REAL_BUNDLE or PIPER_STREAMING_REAL_MODEL_ARCHIVE, or build a split voice archive under build/piper-streaming-split/dist-*/)")
fi

if [[ "${#MISSING[@]}" -gt 0 ]]; then
    echo "SKIP: piper-streaming real tests: local native/model prerequisites missing; real-tag tests not run"
    for item in "${MISSING[@]}"; do
        echo "      - ${item}"
    done
    if [[ "${STRICT}" == "1" ]]; then
        exit 3
    fi
    exit 0
fi

# Extract the qualified archive into scratch when no bundle directory was given.
if [[ -z "${MODEL_DIR}" ]]; then
    MODEL_ROOT="${SCRATCH}/model-archive"
    mkdir -p -- "${MODEL_ROOT}"
    top_name="$(python3 -I - "${MODEL_ARCHIVE}" "${MODEL_ROOT}" <<'PY'
import sys
import tarfile

archive, dest = sys.argv[1], sys.argv[2]
with tarfile.open(archive, "r:gz") as tf:
    members = tf.getmembers()
    tops = set()
    for m in members:
        name = m.name.rstrip("/")
        if not name:
            continue
        if name.startswith("/") or ".." in name.split("/"):
            raise SystemExit(f"unsafe archive member path: {m.name}")
        if m.issym() or m.islnk():
            raise SystemExit(f"symlink/hardlink in archive: {m.name}")
        if not (m.isfile() or m.isdir()):
            raise SystemExit(f"special file in archive: {m.name}")
        tops.add(name.split("/")[0])
    if len(tops) != 1:
        raise SystemExit(f"archive must contain one top-level directory, got {sorted(tops)}")
    tf.extractall(dest)
    print(next(iter(tops)))
PY
)"
    extract_rc=$?
    if [[ "${extract_rc}" -ne 0 || -z "${top_name}" ]]; then
        echo "FATAL: piper-streaming real tests: failed to extract voice archive (${MODEL_ARCHIVE})" >&2
        exit 1
    fi
    MODEL_DIR="${MODEL_ROOT}/${top_name}"
fi

# Validate the selected voice bundle directory enough to avoid obscure test
# failures (flat root, required files, sidecar, espeak-ng-data, qualification).
python3 -I - "${MODEL_DIR}" <<'PY'
import json
import os
import stat
import sys

root = os.path.abspath(sys.argv[1])
errors = []
if not os.path.isdir(root):
    raise SystemExit(f"voice bundle directory missing: {root}")

for name in ("encoder.onnx", "decoder.onnx", "tokens.txt", "split.json"):
    p = os.path.join(root, name)
    if not os.path.isfile(p) or os.path.islink(p):
        errors.append(f"missing required regular file: {name}")

sidecars = []
for entry in os.scandir(root):
    st = entry.stat(follow_symlinks=False)
    if stat.S_ISLNK(st.st_mode):
        errors.append(f"symlink not allowed at bundle root: {entry.name}")
    elif entry.name.endswith(".onnx.json"):
        if stat.S_ISREG(st.st_mode):
            sidecars.append(entry.name)
        else:
            errors.append(f"sidecar not regular: {entry.name}")
if len(sidecars) != 1:
    errors.append(f"expected exactly one *.onnx.json sidecar, got {len(sidecars)}")
for name in ("phondata", "phonindex", "phontab", "intonations"):
    p = os.path.join(root, "espeak-ng-data", name)
    if not os.path.isfile(p) or os.path.islink(p):
        errors.append(f"missing espeak-ng-data/{name}")

split_path = os.path.join(root, "split.json")
if os.path.isfile(split_path):
    try:
        with open(split_path, "r", encoding="utf-8") as fh:
            split = json.load(fh)
    except Exception as exc:  # noqa: BLE001
        errors.append(f"split.json invalid: {exc}")
        split = {}
    q = split.get("qualification") if isinstance(split, dict) else None
    checks = q.get("checks") if isinstance(q, dict) else None
    required = (
        "short_first_pcm",
        "medium_first_pcm",
        "long_first_pcm",
        "long_total_rtf",
        "receptive_field",
        "roundtrip",
    )
    if not isinstance(checks, dict):
        errors.append("split.json qualification.checks missing")
    else:
        for name in required:
            chk = checks.get(name)
            if not isinstance(chk, dict) or chk.get("pass") is not True:
                errors.append(f"split.json qualification.checks.{name} missing pass=true")

if errors:
    print(f"voice bundle is not qualified for real tests: {root}", file=sys.stderr)
    for err in errors:
        print(f"  - {err}", file=sys.stderr)
    raise SystemExit(1)
PY
model_rc=$?
if [[ "${model_rc}" -ne 0 ]]; then
    echo "FATAL: piper-streaming real tests: voice bundle validation failed (${MODEL_DIR})" >&2
    exit 2
fi

# Build a scratch link directory so -lespeak-ng/-lonnxruntime resolve to the
# staged SONAME libraries without changing any host files.
LINK_DIR="${SCRATCH}/link"
mkdir -p -- "${LINK_DIR}" "${SCRATCH}/tmp"
ln -sf "${ORT_DIR}/libonnxruntime.so" "${LINK_DIR}/libonnxruntime.so"
ln -sf "${STAGE}/lib/libespeak-ng.so.1" "${LINK_DIR}/libespeak-ng.so"

echo "RUN:  piper-streaming real tests: go test -count=1 -v -timeout ${TIMEOUT} -tags piper_streaming_real ./cmd/voicego-engine-piper-streaming"
echo "      ORT=${ORT_DIR}"
echo "      eSpeak stage=${STAGE}"
echo "      voice bundle=${MODEL_DIR}"
CGO_ENABLED=1 \
CGO_CFLAGS="-I${STAGE}/include" \
CGO_LDFLAGS="-L${LINK_DIR} -L${STAGE}/lib -L${ORT_DIR}" \
LD_LIBRARY_PATH="${LINK_DIR}:${STAGE}/lib:${ORT_DIR}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" \
TMPDIR="${SCRATCH}/tmp" \
PIPER_STREAMING_REAL_BUNDLE="${MODEL_DIR}" \
PIPER_STREAMING_ESPEAK_DATA="${MODEL_DIR}/espeak-ng-data" \
"${GO_BIN}" test -count=1 -v -timeout "${TIMEOUT}" \
    -tags piper_streaming_real ./cmd/voicego-engine-piper-streaming
test_rc=$?
if [[ "${test_rc}" -ne 0 ]]; then
    echo "FAIL: piper-streaming real tests: go test failed" >&2
    exit 1
fi
echo "PASS: piper-streaming real tests"
exit 0
