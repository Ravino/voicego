#!/bin/bash
# check_native_prereqs.sh — probe host prerequisites for the real-tag builds.
#
# The real engine/sink backends are behind build tags and need native packages
# (headers + link libraries) or the sherpa-onnx Go module. This script reports
# exactly which prerequisites are present and which are missing so that gate
# tooling can distinguish "prerequisite missing on this host" from an actual
# build or linkage violation.
#
# Usage:
#   scripts/check_native_prereqs.sh [target ...]
#
# Targets (default: core release targets: sinks pipewire espeak-ng):
#   sinks      ALSA/JACK sink tags (alsa_real,jack_real): pkg-config alsa jack samplerate
#   pipewire   pipewire_real sink headers: pkg-config libpipewire-0.3 +
#              <pipewire/pipewire.h> (headers only: libpipewire-0.3.so.0 is
#              dlopened at runtime, so no -lpipewire link library is required)
#   voicegod   combined voicegod audio tags (alsa_real,jack_real,pipewire_real):
#              sinks + pipewire
#   espeak-ng  libespeak-ng: <espeak-ng/speak_lib.h> + -lespeak-ng
#   espeak     (optional out-of-core plugin) normalized external engine
#              input in ESPEAK_ENGINE_DIR: include/espeak_tts.h + libespeak_tts.a
#   rhvoice    (optional out-of-core plugin) normalized external engine
#              input in RHVOICE_ENGINE_DIR: include/rhvoice_tts.h +
#              libRHVoice_tts.a
#   piper      (optional out-of-core plugin) normalized external engine
#              input in PIPER_ENGINE_DIR: include/piper_tts.h +
#              libpiper_tts.a + lib/ runtime libraries
#   piper-streaming (optional out-of-core plugin) normalized external engine
#              input in PIPER_STREAMING_ENGINE_DIR: include/piper_streaming_tts.h +
#              libpiper_streaming_tts.a + lib/ runtime libraries
#
# Exit codes:
#   0  all requested prerequisites are present
#   3  one or more prerequisites are missing (host is prerequisite-limited;
#      this is NOT a build or linkage failure)
#   2  usage / tool error
#
# Environment:
#   GO          go command (default: go)
#   CC          C compiler used for header/link probes (default: cc)
#   CGO_CFLAGS  extra compiler flags (passed to the same probes)
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
CC_BIN="${CC:-$(command -v cc || command -v gcc || true)}"
CGO_FLAGS=()
if [ -n "${CGO_CFLAGS:-}" ]; then
    # Word splitting is intentional: CGO_CFLAGS is a flag list.
    read -r -a CGO_FLAGS <<< "${CGO_CFLAGS}"
fi

have_cc() {
    [ -n "${CC_BIN}" ] && command -v "${CC_BIN}" >/dev/null 2>&1
}

# check_header <include-path> — true if the C compiler can preprocess it.
check_header() {
    local hdr=$1
    have_cc || return 1
    printf '#include <%s>\n' "${hdr}" | \
        "${CC_BIN}" ${CGO_FLAGS[@]+"${CGO_FLAGS[@]}"} -E -x c - >/dev/null 2>&1
}

# check_link <libflag> [extra flags...] — true if the linker can resolve it.
check_link() {
    local lib=$1
    shift
    have_cc || return 1
    printf 'int main(void){return 0;}\n' | \
        "${CC_BIN}" ${CGO_FLAGS[@]+"${CGO_FLAGS[@]}"} -x c - "${lib}" "$@" -o /dev/null >/dev/null 2>&1
}

join_semi() {
    local out="" item
    for item in "$@"; do
        if [ -z "${out}" ]; then
            out="${item}"
        else
            out="${out}; ${item}"
        fi
    done
    printf '%s' "${out}"
}

check_sinks() {
    local missing=()
    if ! command -v pkg-config >/dev/null 2>&1; then
        echo "MISSING: sinks: pkg-config not found (install pkg-config + libasound2-dev libjack-jackd2-dev libsamplerate0-dev)"
        return 3
    fi
    local p
    for p in alsa jack samplerate; do
        if ! pkg-config --exists "${p}" 2>/dev/null; then
            missing+=("pkg-config ${p}")
        fi
    done
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      sinks: pkg-config alsa jack samplerate present"
        return 0
    fi
    echo "MISSING: sinks: $(join_semi "${missing[@]}") not found (install libasound2-dev libjack-jackd2-dev libsamplerate0-dev)"
    return 3
}

check_pipewire() {
    if ! command -v pkg-config >/dev/null 2>&1; then
        echo "MISSING: pipewire_real: pkg-config not found (install pkg-config + libpipewire-0.3-dev)"
        return 3
    fi
    local missing=()
    if ! pkg-config --exists libpipewire-0.3 2>/dev/null; then
        missing+=("pkg-config libpipewire-0.3")
    fi
    if [ "${#missing[@]}" -eq 0 ]; then
        # The real backend includes pipewire/pipewire.h (headers only; the
        # library is dlopened at runtime, no -lpipewire link). Verify the
        # header actually preprocesses with the pkg-config include flags.
        if ! have_cc; then
            missing+=("C compiler (set CC)")
        else
            local pc_cflags=()
            read -r -a pc_cflags <<< "$(pkg-config --cflags libpipewire-0.3 2>/dev/null || true)"
            if ! printf '#include <pipewire/pipewire.h>\n' | \
                "${CC_BIN}" ${CGO_FLAGS[@]+"${CGO_FLAGS[@]}"} \
                ${pc_cflags[@]+"${pc_cflags[@]}"} -E -x c - >/dev/null 2>&1; then
                missing+=("header <pipewire/pipewire.h>")
            fi
        fi
    fi
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      pipewire_real: pkg-config libpipewire-0.3 + header <pipewire/pipewire.h> present (runtime libpipewire dlopened)"
        return 0
    fi
    echo "MISSING: pipewire_real: $(join_semi "${missing[@]}") not found (install libpipewire-0.3-dev; the runtime libpipewire-0.3.so.0 is dlopened, not link-required)"
    return 3
}

# check_voicegod: the daemon binary is built with sinks + pipewire_real tags;
# both prerequisites must be present to build and verify the full tag set.
check_voicegod() {
    local rc=0
    check_sinks || rc=3
    check_pipewire || rc=3
    return "${rc}"
}

check_espeak() {
    local dir="${ESPEAK_ENGINE_DIR:-}"
    if [ -z "${dir}" ]; then
        echo "MISSING: espeak_real: ESPEAK_ENGINE_DIR not set (normalized external engine release input)"
        return 3
    fi
    local missing=()
    [ -f "${dir}/include/espeak_tts.h" ] || missing+=("header include/espeak_tts.h")
    [ -f "${dir}/libespeak_tts.a" ] || [ -f "${dir}/lib/libespeak_tts.a" ] || missing+=("staticlib libespeak_tts.a")
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      espeak_real: normalized external engine input present (${dir})"
        return 0
    fi
    echo "MISSING: espeak_real: $(join_semi "${missing[@]}") in ${dir} (run scripts/resolve_plugin_inputs.py engine --engine espeak)"
    return 3
}

check_espeak_ng() {
    if ! have_cc; then
        echo "MISSING: espeak_ng_real: C compiler not found (set CC) (install libespeak-ng-dev)"
        return 3
    fi
    local missing=()
    check_header 'espeak-ng/speak_lib.h' || missing+=("header <espeak-ng/speak_lib.h>")
    check_link '-lespeak-ng' -lm || missing+=("library -lespeak-ng")
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      espeak_ng_real: header <espeak-ng/speak_lib.h> + -lespeak-ng present"
        return 0
    fi
    echo "MISSING: espeak_ng_real: $(join_semi "${missing[@]}") not found (install libespeak-ng-dev)"
    return 3
}

check_rhvoice() {
    local dir="${RHVOICE_ENGINE_DIR:-}"
    if [ -z "${dir}" ]; then
        echo "MISSING: rhvoice_real: RHVOICE_ENGINE_DIR not set (normalized external engine release input)"
        return 3
    fi
    local missing=()
    [ -f "${dir}/include/rhvoice_tts.h" ] || missing+=("header include/rhvoice_tts.h")
    [ -f "${dir}/libRHVoice_tts.a" ] || [ -f "${dir}/lib/libRHVoice_tts.a" ] || missing+=("staticlib libRHVoice_tts.a")
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      rhvoice_real: normalized external engine input present (${dir})"
        return 0
    fi
    echo "MISSING: rhvoice_real: $(join_semi "${missing[@]}") in ${dir} (run scripts/resolve_plugin_inputs.py engine --engine rhvoice)"
    return 3
}

check_piper() {
    local dir="${PIPER_ENGINE_DIR:-}"
    if [ -z "${dir}" ]; then
        echo "MISSING: piper_real: PIPER_ENGINE_DIR not set (normalized external engine release input)"
        return 3
    fi
    local missing=()
    [ -f "${dir}/include/piper_tts.h" ] || missing+=("header include/piper_tts.h")
    [ -f "${dir}/libpiper_tts.a" ] || [ -f "${dir}/lib/libpiper_tts.a" ] || missing+=("staticlib libpiper_tts.a")
    local lib
    for lib in libsherpa-onnx-c-api.so libsherpa-onnx-cxx-api.so libonnxruntime.so libstdc++.so.6 libgcc_s.so.1; do
        [ -f "${dir}/lib/${lib}" ] || missing+=("lib/${lib}")
    done
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      piper_real: normalized external engine input present (${dir})"
        return 0
    fi
    echo "MISSING: piper_real: $(join_semi "${missing[@]}") in ${dir} (run scripts/resolve_plugin_inputs.py engine --engine piper)"
    return 3
}

check_piper_streaming() {
    local dir="${PIPER_STREAMING_ENGINE_DIR:-}"
    if [ -z "${dir}" ]; then
        echo "MISSING: piper_streaming_real: PIPER_STREAMING_ENGINE_DIR not set (normalized external engine release input)"
        return 3
    fi
    local missing=()
    [ -f "${dir}/include/piper_streaming_tts.h" ] || missing+=("header include/piper_streaming_tts.h")
    [ -f "${dir}/libpiper_streaming_tts.a" ] || [ -f "${dir}/lib/libpiper_streaming_tts.a" ] || missing+=("staticlib libpiper_streaming_tts.a")
    local lib
    for lib in libonnxruntime.so libespeak-ng.so.1 libstdc++.so.6 libgcc_s.so.1; do
        [ -f "${dir}/lib/${lib}" ] || missing+=("lib/${lib}")
    done
    if [ "${#missing[@]}" -eq 0 ]; then
        echo "ok:      piper_streaming_real: normalized external engine input present (${dir})"
        return 0
    fi
    echo "MISSING: piper_streaming_real: $(join_semi "${missing[@]}") in ${dir} (run scripts/resolve_plugin_inputs.py engine --engine piper-streaming)"
    return 3
}

targets=("$@")
if [ "${#targets[@]}" -eq 0 ]; then
    # Core release prerequisites only. Classic espeak, RHVoice and piper are
    # optional out-of-core per-user plugins and are probed only when named
    # explicitly.
    targets=(sinks pipewire espeak-ng)
fi

overall=0
for raw in "${targets[@]}"; do
    case "${raw}" in
        voicegod) target=voicegod ;;
        espeak_ng) target=espeak-ng ;;
        *) target="${raw}" ;;
    esac
    case "${target}" in
        sinks) check_sinks ;;
        pipewire) check_pipewire ;;
        voicegod) check_voicegod ;;
        espeak) check_espeak ;;
        espeak-ng) check_espeak_ng ;;
        rhvoice) check_rhvoice ;;
        piper) check_piper ;;
        piper-streaming) check_piper_streaming ;;
        *)
            echo "usage: $0 [sinks|pipewire|voicegod|espeak-ng] [espeak|rhvoice|piper|piper-streaming ...] (optional out-of-core plugins)" >&2
            exit 2
            ;;
    esac
    rc=$?
    if [ "${rc}" -eq 3 ]; then
        overall=3
    elif [ "${rc}" -ne 0 ]; then
        exit "${rc}"
    fi
done

exit "${overall}"
