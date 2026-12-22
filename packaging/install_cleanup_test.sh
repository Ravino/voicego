#!/bin/bash
# install_cleanup_test.sh — lightweight regression for packaging/install.sh
# legacy core classic espeak/RHVoice/piper cleanup.
#
# Runs entirely in a scratch tree under build/ (or TEST_TMP_ROOT), never
# touches live paths, never starts/stops services and never plays audio.
# Verifies that install/upgrade/uninstall remove old core classic espeak/
# RHVoice/piper binaries, bundled piper libraries, byte-identical shipped
# engine configs and the legacy piper models README, while preserving
# modified/custom configs and per-user out-of-core plugin directories.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
FIXTURES="${HERE}/testdata/legacy-core"

tmp_root="${TEST_TMP_ROOT:-${REPO}/build}"
mkdir -p "${tmp_root}"
scratch="$(mktemp -d "${tmp_root}/install-cleanup-test.XXXXXX")"
cleanup() {
    rm -rf -- "${scratch}"
}
trap cleanup EXIT INT TERM HUP

failures=0
fail() {
    echo "FAIL: $*" >&2
    failures=$((failures + 1))
}

assert_gone() {
    local path=$1
    if [ -e "${path}" ] || [ -L "${path}" ]; then
        fail "expected removed: ${path}"
    fi
}

assert_exists() {
    local path=$1
    if [ ! -e "${path}" ]; then
        fail "expected present: ${path}"
    fi
}

assert_content() {
    local path=$1 expected=$2
    if [ ! -f "${path}" ]; then
        fail "expected file missing: ${path}"
        return 0
    fi
    if [ "$(<"${path}")" != "${expected}" ]; then
        fail "content changed: ${path}"
    fi
}

assert_fixture_hash() {
    local path=$1 expected=$2 actual
    actual="$(sha256sum -- "${path}" | awk '{print $1}')"
    if [ "${actual}" != "${expected}" ]; then
        fail "test fixture drift: ${path} (got ${actual}, want ${expected})"
    fi
}

assert_fixture_hash "${FIXTURES}/engines/espeak.toml" \
    bf4632ec862c53c22c4bd3f280e3356a7b21952b52536dcb57175303943c4b64
assert_fixture_hash "${FIXTURES}/engines/rhvoice.toml" \
    75733fbcacbdd354fafb604962b8ebaa31a6e1953c58292bd310bd2ea3033ca9
assert_fixture_hash "${FIXTURES}/engines/piper.toml" \
    3b415e3034c83243b00656202d1982a09d8455527a32f028c191535394e0c6ed
assert_fixture_hash "${FIXTURES}/piper-models/README" \
    27cb1c9425c264339ea644c2f49c431d44e07de4d5d50b48d8bba59fde2f2797

payload="${scratch}/payload"
prefix="${scratch}/prefix"
config="${scratch}/config"
data_home="${scratch}/data"
home_dir="${scratch}/home"
spool="${scratch}/tmp"
units="${scratch}/units"

mkdir -p "${payload}/usr/bin" "${payload}/usr/libexec/voicego" \
    "${payload}/etc/voicego/engines" "${payload}/etc/voicego/outputs" \
    "${payload}/usr/share/doc/voicego" \
    "${prefix}/libexec/voicego/lib" "${config}/engines" \
    "${data_home}/voicego/plugins/lib" "${home_dir}" "${spool}"

cp "${HERE}/install.sh" "${payload}/install.sh"
printf '#!/bin/sh\nexit 0\n' > "${payload}/usr/bin/voicegod"
chmod 0755 "${payload}/usr/bin/voicegod"
printf '#!/bin/sh\nexit 0\n' > "${payload}/usr/bin/voicego"
chmod 0755 "${payload}/usr/bin/voicego"
printf '#!/bin/sh\nexit 0\n' > "${payload}/usr/bin/voicego-plugin"
chmod 0755 "${payload}/usr/bin/voicego-plugin"
e=espeak-ng
printf '#!/bin/sh\nexit 0\n' > "${payload}/usr/libexec/voicego/voicego-engine-${e}"
chmod 0755 "${payload}/usr/libexec/voicego/voicego-engine-${e}"
printf '# core %s config\n' "${e}" > "${payload}/etc/voicego/engines/${e}.toml"
printf '# core output config\n' > "${payload}/etc/voicego/outputs/pipewire.toml"
cat > "${payload}/etc/voicego/voicego.toml" <<'EOF'
[engines]
plugin_dir = "/usr/libexec/voicego"
EOF
printf '# test docs\n' > "${payload}/usr/share/doc/voicego/INSTALL.md"
mkdir -p "${payload}/usr/share/voicego/engines/espeak-ng"
cp "${HERE}/metadata/espeak-ng/plugin.json" \
    "${payload}/usr/share/voicego/engines/espeak-ng/plugin.json"

# User-owned files and an optional out-of-core per-user plugin install must
# survive every core install/uninstall operation.
printf '# user root config\n' > "${config}/custom.toml"
printf '# user engine config\n' > "${config}/engines/custom.toml"
printf 'user plugin binary marker\n' > "${data_home}/voicego/plugins/voicego-engine-espeak"
printf 'user plugin binary marker\n' > "${data_home}/voicego/plugins/voicego-engine-rhvoice"
printf 'user plugin binary marker\n' > "${data_home}/voicego/plugins/voicego-engine-piper"
printf 'user plugin lib marker\n' > "${data_home}/voicego/plugins/lib/libonnxruntime.so"

seed_legacy_bins_libs() {
    mkdir -p "${prefix}/libexec/voicego/lib"
    local e lib
    for e in espeak rhvoice piper; do
        printf 'legacy core binary\n' > "${prefix}/libexec/voicego/voicego-engine-${e}"
        chmod 0755 "${prefix}/libexec/voicego/voicego-engine-${e}"
    done
    for lib in libsherpa-onnx-c-api.so libsherpa-onnx-cxx-api.so libonnxruntime.so; do
        printf 'legacy piper library\n' > "${prefix}/libexec/voicego/lib/${lib}"
    done
}

seed_legacy_readme() {
    mkdir -p "${prefix}/share/voicego/piper-models"
    cp "${FIXTURES}/piper-models/README" \
        "${prefix}/share/voicego/piper-models/README"
}

run_installer() {
    local action=$1
    shift
    local op=()
    if [ "${action}" = "uninstall" ]; then
        op=(--uninstall)
    fi
    env -u NOTIFY_SOCKET -u LISTEN_FDS -u LISTEN_PID -u LISTEN_FDNAMES \
        -u WATCHDOG_USEC -u WATCHDOG_PID \
        HOME="${home_dir}" \
        XDG_CONFIG_HOME="${scratch}/xdg-config" \
        XDG_DATA_HOME="${data_home}" \
        XDG_CACHE_HOME="${scratch}/cache" \
        XDG_STATE_HOME="${scratch}/state" \
        TMPDIR="${spool}" \
        PATH="/usr/bin:/bin" \
        bash "${payload}/install.sh" ${op[@]+"${op[@]}"} \
        --prefix "${prefix}" --config-dir "${config}" \
        --systemd-dir "${units}" --no-units "$@"
}

assert_user_state_kept() {
    assert_content "${config}/custom.toml" "# user root config"
    assert_content "${config}/engines/custom.toml" "# user engine config"
    assert_content "${data_home}/voicego/plugins/voicego-engine-espeak" "user plugin binary marker"
    assert_content "${data_home}/voicego/plugins/voicego-engine-rhvoice" "user plugin binary marker"
    assert_content "${data_home}/voicego/plugins/voicego-engine-piper" "user plugin binary marker"
    assert_content "${data_home}/voicego/plugins/lib/libonnxruntime.so" "user plugin lib marker"
}

# Scenario A: upgrade install over an old core tree.
seed_legacy_bins_libs
seed_legacy_readme
mkdir -p "${config}/engines"
cp "${FIXTURES}/engines/espeak.toml" "${config}/engines/espeak.toml"
cp "${FIXTURES}/engines/rhvoice.toml" "${config}/engines/rhvoice.toml"
cp "${FIXTURES}/engines/piper.toml" "${config}/engines/piper.toml"

run_installer install >/dev/null

for e in espeak rhvoice piper; do
    assert_gone "${prefix}/libexec/voicego/voicego-engine-${e}"
done
assert_exists "${prefix}/libexec/voicego/voicego-engine-espeak-ng"
assert_exists "${prefix}/bin/voicego"
assert_exists "${prefix}/bin/voicego-plugin"
assert_exists "${prefix}/share/voicego/engines/espeak-ng/plugin.json"
assert_gone "${prefix}/libexec/voicego/lib/libsherpa-onnx-c-api.so"
assert_gone "${prefix}/libexec/voicego/lib/libsherpa-onnx-cxx-api.so"
assert_gone "${prefix}/libexec/voicego/lib/libonnxruntime.so"
assert_gone "${prefix}/libexec/voicego/lib"
assert_gone "${config}/engines/espeak.toml"
assert_gone "${config}/engines/rhvoice.toml"
assert_gone "${config}/engines/piper.toml"
assert_gone "${prefix}/share/voicego/piper-models/README"
assert_gone "${prefix}/share/voicego/piper-models"
assert_exists "${config}/engines/espeak-ng.toml"
assert_user_state_kept

# Scenario B: reinstall must preserve modified engine configs while still
# removing regenerated legacy binaries/libs.
seed_legacy_bins_libs
printf '# user modified espeak config\n' > "${config}/engines/espeak.toml"
printf '# user modified rhvoice config\n' > "${config}/engines/rhvoice.toml"
printf '# user modified piper config\n' > "${config}/engines/piper.toml"

run_installer install >/dev/null

assert_gone "${prefix}/libexec/voicego/voicego-engine-espeak"
assert_gone "${prefix}/libexec/voicego/voicego-engine-rhvoice"
assert_gone "${prefix}/libexec/voicego/voicego-engine-piper"
assert_gone "${prefix}/libexec/voicego/lib"
assert_content "${config}/engines/espeak.toml" "# user modified espeak config"
assert_content "${config}/engines/rhvoice.toml" "# user modified rhvoice config"
assert_content "${config}/engines/piper.toml" "# user modified piper config"
assert_user_state_kept

# Scenario C: uninstall removes shipped legacy configs/docs/binaries/libs but
# keeps modified configs, the root config and per-user plugin files.
seed_legacy_bins_libs
seed_legacy_readme
cp "${FIXTURES}/engines/espeak.toml" "${config}/engines/espeak.toml"
cp "${FIXTURES}/engines/piper.toml" "${config}/engines/piper.toml"

run_installer uninstall >/dev/null

assert_gone "${prefix}/bin/voicegod"
assert_gone "${prefix}/bin/voicego"
assert_gone "${prefix}/bin/voicego-plugin"
assert_gone "${prefix}/share/voicego/engines/espeak-ng/plugin.json"
assert_gone "${prefix}/share/voicego/engines/espeak-ng"
assert_gone "${prefix}/share/voicego/engines"
assert_gone "${prefix}/libexec/voicego/voicego-engine-espeak-ng"
assert_gone "${prefix}/libexec/voicego/voicego-engine-espeak"
assert_gone "${prefix}/libexec/voicego/voicego-engine-rhvoice"
assert_gone "${prefix}/libexec/voicego/voicego-engine-piper"
assert_gone "${prefix}/libexec/voicego/lib"
assert_gone "${prefix}/share/voicego/piper-models/README"
assert_gone "${prefix}/share/voicego/piper-models"
assert_gone "${config}/engines/espeak.toml"
assert_gone "${config}/engines/piper.toml"
assert_content "${config}/engines/rhvoice.toml" "# user modified rhvoice config"
assert_exists "${config}/voicego.toml"
assert_user_state_kept

# Explicit purge removes the config dir but still leaves per-user plugin files.
run_installer uninstall --purge-config >/dev/null
assert_gone "${config}"
assert_content "${data_home}/voicego/plugins/voicego-engine-espeak" "user plugin binary marker"
assert_content "${data_home}/voicego/plugins/voicego-engine-rhvoice" "user plugin binary marker"

if [ "${failures}" -ne 0 ]; then
    echo "install_cleanup_test: ${failures} assertion(s) failed" >&2
    exit 1
fi
echo "ok: install.sh legacy core cleanup (install/reinstall/uninstall/purge)"
