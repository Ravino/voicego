#!/usr/bin/env bash
# test_piper_streaming_real.sh — run the piper-streaming install-contract check
# and the real-tag plugin tests against the external piper-streaming C ABI
# staticlib input, without touching the live daemon or audio stack.
#
# The runner validates the normalized engine input
# (PIPER_STREAMING_ENGINE_DIR: include/piper_streaming_tts.h,
# libpiper_streaming_tts.a and the four declared runtime libraries under lib/)
# and a qualified split voice archive (PIPER_STREAMING_REAL_MODEL_ARCHIVE or
# PIPER_STREAMING_REAL_BUNDLE), optionally runs the plugin bundle contract
# check, then compiles and runs:
#   go test -count=1 -v -tags piper_streaming_real \
#       ./cmd/voicego-engine-piper-streaming
# with CGO/LD paths derived from the normalized engine input. No host audio,
# daemon, or production paths are touched; scratch stays under the project temp
# root.
#
# Environment:
#   GO                                 go command (default: go)
#   PIPER_STREAMING_ENGINE_DIR         normalized engine input directory
#                                      (default build/native-inputs/piper-streaming-amd64)
#   PIPER_STREAMING_REAL_MODEL_ARCHIVE qualified split voice asset .tar.gz
#   PIPER_STREAMING_REAL_BUNDLE        extracted split voice bundle directory
#   PIPER_STREAMING_BUNDLE             plugin bundle for the contract check
#   PIPER_STREAMING_TEST_TMP           scratch parent (default <repo>/tmp/piper-streaming-test)
#   PIPER_STREAMING_REAL_STRICT        1 -> missing prerequisites exit 3 (default 0)
#   PIPER_STREAMING_SKIP_CONTRACT      1 -> skip the contract check (default 0)
#   PIPER_STREAMING_TEST_TIMEOUT       go test timeout (default 600s)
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

# Resolve the voice model source (bundle directory or archive).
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

# Resolve the normalized external engine input.
ENGINE_DIR="${PIPER_STREAMING_ENGINE_DIR:-${REPO_ROOT}/build/native-inputs/piper-streaming-amd64}"
if [[ "${ENGINE_DIR}" != /* ]]; then
    ENGINE_DIR="${REPO_ROOT}/${ENGINE_DIR}"
fi
ENGINE_MISSING=""
if [[ ! -f "${ENGINE_DIR}/include/piper_streaming_tts.h" || ! -f "${ENGINE_DIR}/lib/libonnxruntime.so" ]]; then
    ENGINE_MISSING="normalized piper-streaming engine input not found at ${ENGINE_DIR} (run scripts/resolve_plugin_inputs.py engine --engine piper-streaming --arch amd64 --out ${ENGINE_DIR}, or set PIPER_STREAMING_ENGINE_DIR)"
else
    staticlib="${ENGINE_DIR}/libpiper_streaming_tts.a"
    if [[ ! -f "${staticlib}" ]]; then
        staticlib="${ENGINE_DIR}/lib/libpiper_streaming_tts.a"
    fi
    if [[ ! -f "${staticlib}" ]]; then
        ENGINE_MISSING="normalized piper-streaming staticlib missing under ${ENGINE_DIR}"
    fi
    for lib in libonnxruntime.so libespeak-ng.so.1 libstdc++.so.6 libgcc_s.so.1; do
        if [[ ! -f "${ENGINE_DIR}/lib/${lib}" ]]; then
            ENGINE_MISSING="normalized piper-streaming runtime library missing: ${ENGINE_DIR}/lib/${lib}"
            break
        fi
    done
fi

MISSING=()
if [[ -n "${ENGINE_MISSING}" ]]; then
    MISSING+=("${ENGINE_MISSING}")
fi
if [[ -z "${MODEL_DIR}" && -z "${MODEL_ARCHIVE}" ]]; then
    MISSING+=("qualified piper-streaming voice bundle not found (set PIPER_STREAMING_REAL_BUNDLE or PIPER_STREAMING_REAL_MODEL_ARCHIVE)")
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

# Validate the selected voice bundle directory (flat root, required files,
# sidecar, espeak-ng-data, qualification).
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

# Compute CGO flags using the same helper as build_bundle.py.
CGO_LDFLAGS_TEXT="$(
    PYTHONPATH="${HERE}" python3 -B - "${ENGINE_DIR}" <<'PY'
import sys
from pathlib import Path
import native_bundle_common as native

engine_dir = Path(sys.argv[1])
staticlib = engine_dir / "libpiper_streaming_tts.a"
if not staticlib.is_file():
    staticlib = engine_dir / "lib" / "libpiper_streaming_tts.a"
print(native.engine_cgo_ldflags("piper-streaming", engine_dir, staticlib))
PY
)" || {
    echo "FATAL: piper-streaming real tests: failed to compute CGO_LDFLAGS" >&2
    exit 2
}

mkdir -p -- "${SCRATCH}/tmp"
echo "RUN:  piper-streaming real tests: go test -count=1 -v -timeout ${TIMEOUT} -tags piper_streaming_real ./cmd/voicego-engine-piper-streaming"
echo "      engine input=${ENGINE_DIR}"
echo "      voice bundle=${MODEL_DIR}"
CGO_ENABLED=1 \
CGO_CFLAGS="-I${ENGINE_DIR}/include" \
CGO_LDFLAGS="${CGO_LDFLAGS_TEXT}" \
LD_LIBRARY_PATH="${ENGINE_DIR}/lib${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" \
TMPDIR="${SCRATCH}/tmp" \
PIPER_STREAMING_TEST_MODELS_DIR="${MODEL_DIR}" \
"${GO_BIN}" test -count=1 -v -timeout "${TIMEOUT}" \
    -tags piper_streaming_real ./cmd/voicego-engine-piper-streaming
test_rc=$?
if [[ "${test_rc}" -ne 0 ]]; then
    echo "FAIL: piper-streaming real tests: go test failed" >&2
    exit 1
fi
echo "PASS: piper-streaming real tests"
exit 0
