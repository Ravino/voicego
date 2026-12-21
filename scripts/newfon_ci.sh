#!/usr/bin/env bash
# newfon_ci.sh — optional native Newfon/Rulex CI lane (Linux, network + native tools).
#
# Runs the same checks as the optional `newfon-native` GitHub Actions job and
# `make newfon-ci`; never part of `make gate`. No live daemon, audio device,
# systemd unit or production path is touched; scratch state lives under
# build/newfon-ci-work.* and is removed on exit, logs stay in NEWFON_CI_LOG_DIR.
#
# Steps:
#   1. shellcheck (installer, this script, plugin contract script) when present;
#      set NEWFON_CI_REQUIRE_SHELLCHECK=1 to make a missing shellcheck fatal;
#   2. locale preflight: verify the system ru_RU.KOI8-R locale without LOCPATH,
#      pick a unique private-use probe locale name (absent from locale -a and
#      verified not to resolve without LOCPATH, so glibc name fallback cannot
#      mask an ignored LOCPATH), generate an isolated probe locale with
#      localedef in a clean locale environment, and verify its charmap through
#      LOCPATH. Platforms that ignore LOCPATH are distinguished with a repaired
#      capability probe using the same unique name and, when the system locale
#      is verified, skip the isolated load with a clear SKIP message and rely
#      on the system locale; broken localedef output still fails;
#   3. build.py unit tests (python3 -m unittest discover -s cmd/voicego-engine-newfon
#      -p build_test.py; a path to unittest would treat the hyphenated directory
#      name as a module and fail);
#   4. installer contract tests (cmd/voicego-engine-newfon/install_contract_test.sh);
#   5. native bundle build via build.py --out NEWFON_OUT --race --require-locale
#      (auto-clones the pinned upstream sources unless NEWFON_SRC is given) and
#      asserts the compiled bundled locale exists;
#   6. Rulex ASan/UBSan harness (cmd/voicego-engine-newfon/rulex_ctest.sh);
#   7. black-box voicego-plugin checks on the native plugin:
#        - with the bundled rulex.db and bundled locale resolution (LOCPATH unset),
#        - negative copy without locale/db: must pass with graceful warning;
#   8. ldd/readelf assertions: librulexdb-newfon.so.2 resolves inside the bundle,
#      no TTS libraries, no unexpected system DT_NEEDED entries, $ORIGIN RPATH;
#   9. voicegod invariant: `go list -deps ./cmd/voicegod` has no newfon package,
#      and the built voicegod links no TTS library;
#  10. real installer end-to-end in a scratch HOME/XDG with real voicegod -lint
#      and voicego-plugin check, then plugin check + lint on the installed files.
#
# Environment:
#   GO                        go command (default: go)
#   PYTHON                    python3 command (default: python3)
#   NEWFON_OUT                bundle output dir (default: <repo>/build/newfon-bundle;
#                             must be absent or empty when build.py starts)
#   NEWFON_SRC                optional pinned local Newfon checkout for build.py
#   NEWFON_WORK_DIR           optional persistent build.py work directory
#   NEWFON_CI_LOG_DIR         log directory (default: <repo>/build/newfon-ci-logs)
#   NEWFON_CI_REQUIRE_SHELLCHECK  1 = fail when shellcheck is absent
#
# Exit codes: 0 all checks passed, 1 a check failed, 2 usage error.
set -Eeuo pipefail
umask 022

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
GO_BIN="${GO:-go}"
PYTHON_BIN="${PYTHON:-python3}"

usage() {
    printf 'usage: %s (no arguments; configure via environment)\n' "$0" >&2
}

if [ "$#" -gt 0 ]; then
    usage
    exit 2
fi

die() {
    printf 'newfon-ci: error: %s\n' "$*" >&2
    exit 1
}

abs_repo_path() {
    case "$1" in
        "") printf '' ;;
        /*) printf '%s\n' "$1" ;;
        *) printf '%s/%s\n' "${REPO}" "$1" ;;
    esac
}

OUT_DIR="$(abs_repo_path "${NEWFON_OUT:-build/newfon-bundle}")"
LOG_DIR="$(abs_repo_path "${NEWFON_CI_LOG_DIR:-build/newfon-ci-logs}")"
NEWFON_SRC_IN="${NEWFON_SRC:-}"
if [ -n "${NEWFON_SRC_IN}" ]; then
    NEWFON_SRC_IN="$(abs_repo_path "${NEWFON_SRC_IN}")"
fi
NEWFON_WORK_DIR_IN="${NEWFON_WORK_DIR:-}"
if [ -n "${NEWFON_WORK_DIR_IN}" ]; then
    NEWFON_WORK_DIR_IN="$(abs_repo_path "${NEWFON_WORK_DIR_IN}")"
fi

mkdir -p "${REPO}/build" "${LOG_DIR}"
WORK_DIR="$(mktemp -d "${REPO}/build/newfon-ci-work.XXXXXX")"

cleanup() {
    local rc=$?
    if [ -n "${WORK_DIR:-}" ] && [ -d "${WORK_DIR}" ]; then
        rm -rf -- "${WORK_DIR}"
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

cd "${REPO}" || die "cannot enter repository root ${REPO}"

for required in \
    cmd/voicego-engine-newfon/install-linux.sh \
    cmd/voicego-engine-newfon/build.py \
    cmd/voicego-engine-newfon/build_test.py \
    cmd/voicego-engine-newfon/rulex_ctest.sh \
    cmd/voicego-engine-newfon/install_contract_test.sh; do
    if [ ! -f "${REPO}/${required}" ]; then
        die "missing required file: ${required}"
    fi
done

require_tool() {
    if ! command -v "$1" >/dev/null 2>&1; then
        die "required tool not found on PATH: $1"
    fi
}

require_tool "${PYTHON_BIN}"
require_tool "${GO_BIN}"
require_tool gcc
require_tool ar
require_tool git
require_tool ldd
require_tool readelf
require_tool localedef
require_tool locale

if [ -e "${OUT_DIR}" ]; then
    if [ ! -d "${OUT_DIR}" ]; then
        die "NEWFON_OUT exists and is not a directory: ${OUT_DIR}"
    fi
    if [ -n "$(find "${OUT_DIR}" -mindepth 1 -print -quit)" ]; then
        die "NEWFON_OUT must be absent or empty: ${OUT_DIR} (remove it or set NEWFON_OUT)"
    fi
fi

run_step() {
    local name="$1"
    shift
    printf '== newfon-ci: %s ==\n' "${name}"
    "$@" 2>&1 | tee "${LOG_DIR}/${name}.log"
}

shellcheck_step() {
    local files=(
        cmd/voicego-engine-newfon/install-linux.sh
        scripts/newfon_ci.sh
        scripts/plugin_contract_check.sh
    )
    if command -v shellcheck >/dev/null 2>&1; then
        echo "shellcheck -x ${files[*]}"
        shellcheck -x "${files[@]}"
        echo "OK: shellcheck clean"
        return 0
    fi
    if [ "${NEWFON_CI_REQUIRE_SHELLCHECK:-0}" = "1" ]; then
        echo "FAIL: shellcheck is required but not found on PATH" >&2
        return 1
    fi
    echo "SKIP: shellcheck not found on PATH (set NEWFON_CI_REQUIRE_SHELLCHECK=1 to require it)"
}

manifest_check() {
    local manifest="$1"
    "${PYTHON_BIN}" - "${manifest}" <<'PY'
import json
import sys

with open(sys.argv[1], encoding="utf-8") as fh:
    data = json.load(fh)
if not isinstance(data, dict):
    raise SystemExit("manifest.json root is not a JSON object")
print(f"OK: manifest.json parsed ({len(data)} top-level keys)")
PY
}

locale_tool_diagnostics() {
    printf 'localedef: %s\n' "$(command -v localedef || true)"
    printf 'locale: %s\n' "$(command -v locale || true)"
    localedef --version 2>&1 | sed -n '1p' || true
    locale --version 2>&1 | sed -n '1p' || true
    if command -v dpkg-query >/dev/null 2>&1; then
        dpkg-query -W -f='  ${Package} ${Version} ${Architecture}\n' \
            libc6 libc-bin libc6-dev locales 2>/dev/null || true
    fi
    printf 'locale env: LC_ALL=%s LANG=%s LANGUAGE=%s LOCPATH=%s GCONV_PATH=%s\n' \
        "${LC_ALL-<unset>}" "${LANG-<unset>}" "${LANGUAGE-<unset>}" \
        "${LOCPATH-<unset>}" "${GCONV_PATH-<unset>}"
    printf 'ru_RU locales from locale -a:\n'
    env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL=C LANG=C locale -a 2>/dev/null | grep -i '^ru_RU' | \
        sed 's/^/  /' || true
}

find_system_locale_dir() {
    local locale_name="$1"
    local locale_base
    for locale_base in /usr/lib/locale /usr/lib64/locale /usr/lib32/locale; do
        if [ -s "${locale_base}/${locale_name}/LC_CTYPE" ]; then
            printf '%s\n' "${locale_base}/${locale_name}"
            return 0
        fi
    done
    return 1
}

locale_tree_check() {
    local locale_root="$1"
    local reference_root="${2:-}"
    "${PYTHON_BIN}" - "${locale_root}" "${reference_root}" <<'PY'
import pathlib
import sys

root = pathlib.Path(sys.argv[1])
reference = pathlib.Path(sys.argv[2]) if len(sys.argv) > 2 and sys.argv[2] else None
required = {
    "LC_ADDRESS",
    "LC_COLLATE",
    "LC_CTYPE",
    "LC_IDENTIFICATION",
    "LC_MEASUREMENT",
    "LC_MESSAGES/SYS_LC_MESSAGES",
    "LC_MONETARY",
    "LC_NAME",
    "LC_NUMERIC",
    "LC_PAPER",
    "LC_TELEPHONE",
    "LC_TIME",
}

def collect_tree(path, label):
    if path.is_symlink() or not path.is_dir():
        raise SystemExit(f"FAIL: {label} is not a real directory: {path}")
    entries = {}
    for child in sorted(path.rglob("*")):
        rel = child.relative_to(path).as_posix()
        if child.is_symlink():
            raise SystemExit(f"FAIL: {label} contains symlink: {rel}")
        if child.is_dir():
            continue
        if not child.is_file():
            raise SystemExit(f"FAIL: {label} contains non-regular file: {rel}")
        data = child.read_bytes()
        if not data:
            raise SystemExit(f"FAIL: {label} contains empty file: {rel}")
        entries[rel] = data
    return entries

entries = collect_tree(root, "locale tree")
missing = sorted(required - entries.keys())
if missing:
    raise SystemExit(f"FAIL: locale tree is missing required files: {', '.join(missing)}")
for name in ("LC_CTYPE", "LC_IDENTIFICATION"):
    if b"KOI8-R" not in entries[name]:
        raise SystemExit(f"FAIL: locale tree {name} does not embed the KOI8-R charset")
if reference is not None:
    ref_entries = collect_tree(reference, "reference locale tree")
    if entries.keys() != ref_entries.keys():
        missing = sorted(ref_entries.keys() - entries.keys())
        extra = sorted(entries.keys() - ref_entries.keys())
        raise SystemExit(
            "FAIL: bundled locale file set differs from reference "
            f"(missing={missing}, extra={extra})"
        )
    for rel in sorted(entries):
        if entries[rel] != ref_entries[rel]:
            raise SystemExit(
                f"FAIL: bundled locale file {rel} differs from freshly generated reference"
            )
print(f"OK: locale tree {root} validated ({len(entries)} regular files)")
PY
}

choose_probe_locale_name() {
    local preflight_root="$1"
    local probe_err="${preflight_root}/probe-name.err"
    local available=""
    local candidate=""
    local fallback=""
    local language=""
    local territory=""
    local codeset=""
    local probe_rc=0
    local probe_charmap=""
    local shadowed=0

    available="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL=C LANG=C locale -a 2>/dev/null || true)"
    # qaa is an ISO 639-3 private-use language and QQ/ZZ/XY are private-use
    # territories. glibc strips codeset, normalized codeset, territory and
    # modifier parts when looking up a missing locale (ru_XX.KOI8-R can fall
    # back to ru.KOI8-R or ru_XX), so reject installed candidates and verify
    # empirically that the chosen name does not resolve without LOCPATH.
    for candidate in qaa_QQ.KOI8-R qaa_ZZ.KOI8-R qaa_XY.KOI8-R; do
        language="${candidate%%_*}"
        territory="${candidate%%.*}"
        codeset="${candidate#*.}"
        shadowed=0
        for fallback in "${candidate}" "${territory}" "${language}.${codeset}" "${language}"; do
            if printf '%s\n' "${available}" | grep -Fqx -- "${fallback}"; then
                shadowed=1
                break
            fi
        done
        if [ "${shadowed}" -eq 1 ]; then
            echo "probe locale candidate ${candidate} is installed system-wide; trying next" >&2
            continue
        fi
        probe_rc=0
        probe_charmap=""
        : > "${probe_err}"
        probe_charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
            LC_ALL="${candidate}" LANG=C TZ=UTC \
            locale charmap 2>"${probe_err}")" || probe_rc=$?
        if [ "${probe_rc}" -eq 0 ] && [ ! -s "${probe_err}" ]; then
            echo "probe locale candidate ${candidate} resolves without LOCPATH (charmap=${probe_charmap}); trying next" >&2
            continue
        fi
        if [ "${probe_charmap}" = "KOI8-R" ]; then
            echo "probe locale candidate ${candidate} reports KOI8-R without LOCPATH; trying next" >&2
            continue
        fi
        printf '%s\n' "${candidate}"
        return 0
    done
    return 1
}

locale_locpath_probe() {
    local probe_root="$1"
    local known_good_dir="$2"
    local probe_name="$3"
    local probe_parent="${probe_root}/parent"
    local probe_err="${probe_root}/charmap.err"
    local probe_rc=0
    local probe_charmap=""

    rm -rf -- "${probe_root}"
    mkdir -p -- "${probe_parent}"
    ln -s -- "${known_good_dir}" "${probe_parent}/${probe_name}"
    probe_charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="${probe_name}" LANG=C TZ=UTC LOCPATH="${probe_parent}" \
        locale charmap 2>"${probe_err}")" || probe_rc=$?
    printf 'LOCPATH capability probe charmap: %s (rc=%s)\n' \
        "${probe_charmap}" "${probe_rc}"
    if [ "${probe_rc}" -eq 0 ] && [ "${probe_charmap}" = "KOI8-R" ] && \
       [ ! -s "${probe_err}" ]; then
        return 0
    fi
    if [ -s "${probe_err}" ]; then
        echo "LOCPATH capability probe stderr:"
        sed -n '1,20p' "${probe_err}"
    fi
    return 1
}

locale_diag_load() {
    local diag_root="$1"
    local label="$2"
    local locpath_parent="$3"
    local name="$4"
    local err_file="${diag_root}/${label}.err"
    local rc=0
    local charmap=""
    local err_lines="0"

    charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="${name}" LANG=C TZ=UTC LOCPATH="${locpath_parent}" \
        locale charmap 2>"${err_file}")" || rc=$?
    if [ -s "${err_file}" ]; then
        err_lines="$(wc -l < "${err_file}" | tr -d ' ')"
    fi
    printf 'diagnostics: load %-24s charmap=%s rc=%s stderr_lines=%s\n' \
        "${label}" "${charmap}" "${rc}" "${err_lines}"
    if [ -s "${err_file}" ]; then
        sed -n '1,6p' "${err_file}" | sed 's/^/  /' || true
    fi
}

locale_diag_traced_load() {
    local diag_root="$1"
    local label="$2"
    local locpath_parent="$3"
    local name="$4"
    local probe_name="$5"
    local preflight_root="$6"
    local err_file="${diag_root}/${label}.err"
    local trace_file="${diag_root}/${label}.strace"
    local rc=0
    local charmap=""
    local trace_lines="0"

    if ! command -v strace >/dev/null 2>&1; then
        echo "diagnostics: strace not available (label=${label})"
        return 0
    fi
    charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="${name}" LANG=C TZ=UTC LOCPATH="${locpath_parent}" \
        strace -f -qq -s 256 -e trace=%file,mmap -o "${trace_file}" \
        locale charmap 2>"${err_file}")" || rc=$?
    if [ -f "${trace_file}" ]; then
        trace_lines="$(wc -l < "${trace_file}" | tr -d ' ')"
    fi
    printf 'diagnostics: strace %s charmap=%s rc=%s trace_lines=%s\n' \
        "${label}" "${charmap}" "${rc}" "${trace_lines}"
    if [ -s "${err_file}" ]; then
        sed -n '1,10p' "${err_file}" | sed 's/^/  stderr: /' || true
    fi
    if [ -s "${trace_file}" ]; then
        echo "diagnostics: strace ${label} filtered lines:"
        grep -nF -e "${preflight_root}" -e "${probe_name}" \
            -e "/usr/lib/locale" -e "gconv" -e "ENOENT" -e "EACCES" \
            -e "EINVAL" -e "EPERM" -e "EIO" -e "ENOMEM" -e "EFAULT" \
            -e "mmap(" "${trace_file}" 2>/dev/null | \
            sed -n '1,120p' | sed 's/^/  /' || true
    fi
}

locale_load_failure_diagnostics() {
    local preflight_root="$1"
    local probe_dir="$2"
    local probe_name="$3"
    local system_locale_dir="${4:-}"
    local diag_root="${preflight_root}/load-failure-diag"
    local alt_tmp=""
    local path=""
    local paths=(
        "${preflight_root}"
        "${preflight_root}/parent"
        "${probe_dir}"
        "${probe_dir}/LC_CTYPE"
        "${probe_dir}/LC_MESSAGES"
        "${probe_dir}/LC_MESSAGES/SYS_LC_MESSAGES"
    )

    printf 'diagnostics: id=%s umask=%s cwd=%s\n' \
        "$(id)" "$(umask)" "$(pwd)"
    printf 'diagnostics: probe realpath=%s\n' \
        "$(readlink -f -- "${probe_dir}" 2>/dev/null || true)"
    printf 'diagnostics: apparmor=%s\n' \
        "$(cat /proc/self/attr/current 2>/dev/null || echo unavailable)"
    ulimit -a 2>&1 | sed 's/^/diagnostics: ulimit /' || true
    echo "diagnostics: safe environment:"
    env | LC_ALL=C grep -E \
        '^(LC_[A-Z]+|LANG|LANGUAGE|LOCPATH|GCONV_PATH|LOCALE_ALIAS_PATH|NLSPATH|I18NPATH|LD_[A-Z0-9_]+|GLIBC_[A-Z0-9_]+|MALLOC_[A-Z0-9_]+|SOURCE_DATE_EPOCH|TZ|HOME|TMPDIR)=' | \
        LC_ALL=C sort | sed 's/^/  /' || true

    if [ -n "${system_locale_dir}" ]; then
        paths+=("${system_locale_dir}" "${system_locale_dir}/LC_CTYPE")
    fi
    for path in "${paths[@]}"; do
        if [ ! -e "${path}" ] && [ ! -L "${path}" ]; then
            echo "diagnostics: missing path ${path}"
            continue
        fi
        printf 'diagnostics: stat %s\n' "${path}"
        stat -c '  type=%F mode=%a owner=%u:%g size=%s blocks=%b inode=%i' \
            "${path}" 2>&1 || true
        if command -v findmnt >/dev/null 2>&1; then
            findmnt -no TARGET,SOURCE,FSTYPE,OPTIONS -T "${path}" 2>&1 | \
                sed 's/^/  mount: /' || true
        else
            stat -f -c '  fs=%T bsize=%s' "${path}" 2>&1 || true
        fi
    done
    echo "diagnostics: probe tree listing:"
    # shellcheck disable=SC2012  # modes/ACL markers are the point of this listing
    ls -la -- "${preflight_root}/parent" "${probe_dir}" \
        "${probe_dir}/LC_MESSAGES" 2>&1 | sed 's/^/  /' || true
    find "${probe_dir}" -maxdepth 3 -printf '  %M %u:%g %s %p -> %l\n' \
        2>&1 | LC_ALL=C sort || true

    echo "diagnostics: locale file digests (generated vs system reference):"
    "${PYTHON_BIN}" -I - "${probe_dir}" "${system_locale_dir}" <<'PY' || \
        echo "diagnostics: locale file digest comparison failed"
import hashlib
import pathlib
import sys

generated = pathlib.Path(sys.argv[1])
ref_arg = sys.argv[2] if len(sys.argv) > 2 else ""
reference = pathlib.Path(ref_arg) if ref_arg else None


def collect(root):
    files = {}
    if root is None or not root.is_dir():
        return files
    for path in sorted(root.rglob("*")):
        if path.is_file():
            files[path.relative_to(root).as_posix()] = path.read_bytes()
    return files


def header(data):
    if len(data) < 8:
        return f" magic=short({len(data)})"
    magic = int.from_bytes(data[0:4], "little")
    nstrings = int.from_bytes(data[4:8], "little")
    return f" magic=0x{magic:08x} nstrings={nstrings}"


gen_files = collect(generated)
ref_files = collect(reference)
for rel in sorted(set(gen_files) | set(ref_files)):
    gen_data = gen_files.get(rel)
    ref_data = ref_files.get(rel)
    if gen_data is None:
        print(f"  {rel}: missing in generated, reference size={len(ref_data)}")
        continue
    line = (
        f"  {rel}: size={len(gen_data)}{header(gen_data)}"
        f" sha256={hashlib.sha256(gen_data).hexdigest()[:16]}"
    )
    if ref_data is not None:
        if gen_data == ref_data:
            line += " reference=identical"
        else:
            limit = min(len(gen_data), len(ref_data))
            diff = next(
                (i for i in range(limit) if gen_data[i] != ref_data[i]), limit
            )
            line += (
                f" reference=DIFFERENT size={len(ref_data)}"
                f"{header(ref_data)} first_diff_offset={diff}"
            )
            if diff < limit:
                line += (
                    f" generated=0x{gen_data[diff]:02x}"
                    f" reference=0x{ref_data[diff]:02x}"
                )
    print(line)
PY

    mkdir -p -- "${diag_root}"

    # Capture the original failing load (and the passing system-tree load when
    # present) before any experiment modifies or copies files.
    locale_diag_traced_load "${diag_root}" failed_generated \
        "${preflight_root}/parent" "${probe_name}" "${probe_name}" \
        "${preflight_root}"
    if [ -n "${system_locale_dir}" ] && \
       [ -L "${preflight_root}/locpath-probe/parent/${probe_name}" ]; then
        locale_diag_traced_load "${diag_root}" system_symlink \
            "${preflight_root}/locpath-probe/parent" "${probe_name}" \
            "${probe_name}" "${preflight_root}"
    fi

    # Retry the original tree after a durability sync, then isolate whether
    # the failure follows the tree contents, the directory entry type or the
    # filesystem holding the tree.
    sync "${probe_dir}/LC_CTYPE" 2>/dev/null || sync || true
    locale_diag_load "${diag_root}" sync_retry \
        "${preflight_root}/parent" "${probe_name}"

    if mkdir -p -- "${diag_root}/copy-generated-parent" && \
       cp -R --preserve=mode,timestamps -- "${probe_dir}" \
           "${diag_root}/copy-generated-parent/${probe_name}"; then
        locale_diag_load "${diag_root}" copy_generated_workspace \
            "${diag_root}/copy-generated-parent" "${probe_name}"
    else
        echo "diagnostics: copy of generated probe tree within workspace failed"
    fi
    if mkdir -p -- "${diag_root}/symlink-generated-parent" && \
       ln -s -- "${probe_dir}" \
           "${diag_root}/symlink-generated-parent/${probe_name}"; then
        locale_diag_load "${diag_root}" symlink_generated \
            "${diag_root}/symlink-generated-parent" "${probe_name}"
    else
        echo "diagnostics: symlink to generated probe tree failed"
    fi
    if [ -n "${system_locale_dir}" ]; then
        if mkdir -p -- "${diag_root}/copy-system-parent" && \
           cp -R --preserve=mode,timestamps -- "${system_locale_dir}" \
               "${diag_root}/copy-system-parent/${probe_name}"; then
            locale_diag_load "${diag_root}" copy_system_workspace \
                "${diag_root}/copy-system-parent" "${probe_name}"
        else
            echo "diagnostics: copy of system locale tree within workspace failed"
        fi
    fi

    alt_tmp="$(mktemp -d "${TMPDIR:-/tmp}/newfon-locale-diag.XXXXXX")" || alt_tmp=""
    if [ -n "${alt_tmp}" ]; then
        if mkdir -p -- "${alt_tmp}/parent" && \
           cp -R --preserve=mode,timestamps -- "${probe_dir}" "${alt_tmp}/parent/${probe_name}"; then
            locale_diag_load "${diag_root}" copy_generated_tmp \
                "${alt_tmp}/parent" "${probe_name}"
        else
            echo "diagnostics: copy of generated probe tree to ${alt_tmp} failed"
        fi
        rm -rf -- "${alt_tmp}"
    fi

    if chmod -R u+rwX,go+rX -- "${probe_dir}"; then
        locale_diag_load "${diag_root}" chmod_retry \
            "${preflight_root}/parent" "${probe_name}"
    fi
}

locale_preflight() {
    local preflight_root="${WORK_DIR}/locale-preflight"
    local probe_name=""
    local probe_dir=""
    local localedef_log="${preflight_root}/localedef.log"
    local charmap_err="${preflight_root}/charmap.err"
    local no_locpath_err="${preflight_root}/no-locpath-charmap.err"
    local system_err="${preflight_root}/system-charmap.err"
    local localedef_rc=0
    local charmap_rc=0
    local no_locpath_rc=0
    local system_rc=0
    local charmap=""
    local no_locpath_charmap=""
    local system_charmap=""
    local system_ok=0
    local locpath_probe_rc=2
    local system_locale_dir=""

    rm -rf -- "${preflight_root}"
    mkdir -p -- "${preflight_root}/parent" "${preflight_root}/tmp"
    locale_tool_diagnostics

    # A verified system ru_RU.KOI8-R locale is the production fallback when a
    # platform or glibc build does not honor LOCPATH for bundled locales.
    system_charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="ru_RU.KOI8-R" LANG=C TZ=UTC \
        locale charmap 2>"${system_err}")" || system_rc=$?
    printf 'system ru_RU.KOI8-R locale charmap (no LOCPATH): %s (rc=%s)\n' \
        "${system_charmap}" "${system_rc}"
    if [ "${system_rc}" -eq 0 ] && [ "${system_charmap}" = "KOI8-R" ] && \
       [ ! -s "${system_err}" ]; then
        system_ok=1
        echo "OK: system ru_RU.KOI8-R locale verified without LOCPATH"
    else
        if [ -s "${system_err}" ]; then
            echo "system locale stderr:"
            sed -n '1,20p' "${system_err}"
        fi
        echo "NOTE: system ru_RU.KOI8-R locale is not usable; relying on isolated LOCPATH locale"
    fi

    if ! probe_name="$(choose_probe_locale_name "${preflight_root}")"; then
        echo "FAIL: no probe locale name is absent from locale -a and unresolvable without LOCPATH" >&2
        locale_tool_diagnostics >&2
        return 1
    fi
    echo "probe locale name: ${probe_name} (absent from locale -a and not resolvable without LOCPATH)"
    probe_dir="${preflight_root}/parent/${probe_name}"

    env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL=C LANG=C TZ=UTC TMPDIR="${preflight_root}/tmp" \
        localedef --no-archive -i ru_RU -f KOI8-R "${probe_dir}" \
        >"${localedef_log}" 2>&1 || localedef_rc=$?
    if [ -s "${localedef_log}" ]; then
        sed -n '1,80p' "${localedef_log}"
    fi
    if [ "${localedef_rc}" -ne 0 ] || [ ! -s "${probe_dir}/LC_CTYPE" ]; then
        echo "FAIL: localedef could not generate the isolated probe locale (rc=${localedef_rc})" >&2
        locale_tool_diagnostics >&2
        return 1
    fi
    if ! locale_tree_check "${probe_dir}"; then
        echo "FAIL: localedef output has an invalid locale tree structure" >&2
        locale_tool_diagnostics >&2
        return 1
    fi

    # First assert that the probe name cannot resolve through any system
    # fallback without LOCPATH (a clean success would make the test meaningless).
    no_locpath_charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="${probe_name}" LANG=C TZ=UTC \
        locale charmap 2>"${no_locpath_err}")" || no_locpath_rc=$?
    printf 'no-LOCPATH probe locale charmap: %s (rc=%s)\n' \
        "${no_locpath_charmap}" "${no_locpath_rc}"
    if { [ "${no_locpath_rc}" -eq 0 ] && [ ! -s "${no_locpath_err}" ]; } || \
       [ "${no_locpath_charmap}" = "KOI8-R" ]; then
        if [ -s "${no_locpath_err}" ]; then
            echo "no-LOCPATH probe stderr:"
            sed -n '1,20p' "${no_locpath_err}"
        fi
        echo "FAIL: probe locale ${probe_name} resolves without LOCPATH; cannot trust the LOCPATH probe" >&2
        locale_tool_diagnostics >&2
        return 1
    fi

    charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="${probe_name}" LANG=C TZ=UTC LOCPATH="${preflight_root}/parent" \
        locale charmap 2>"${charmap_err}")" || charmap_rc=$?
    printf 'isolated preflight locale charmap: %s (rc=%s)\n' "${charmap}" "${charmap_rc}"
    if [ "${charmap_rc}" -eq 0 ] && [ "${charmap}" = "KOI8-R" ] && \
       [ ! -s "${charmap_err}" ]; then
        printf '1\n' > "${WORK_DIR}/locale_locpath_supported"
        echo "OK: isolated localedef generation and charmap verification passed"
        return 0
    fi

    # Loading the generated tree through LOCPATH failed. Distinguish a platform
    # that ignores LOCPATH from broken localedef output by loading a verified
    # system locale tree through LOCPATH under the same unique probe name.
    if [ "${system_ok}" -eq 1 ]; then
        if system_locale_dir="$(find_system_locale_dir "ru_RU.KOI8-R")"; then
            if locale_locpath_probe "${preflight_root}/locpath-probe" \
                "${system_locale_dir}" "${probe_name}"; then
                locpath_probe_rc=0
            else
                locpath_probe_rc=1
            fi
        else
            echo "NOTE: system ru_RU.KOI8-R locale directory not found under /usr/lib/locale; cannot confirm LOCPATH support"
            locpath_probe_rc=2
        fi
    fi

    if [ "${locpath_probe_rc}" -eq 0 ]; then
        if [ -s "${charmap_err}" ]; then
            echo "isolated preflight locale stderr:" >&2
            sed -n '1,80p' "${charmap_err}" >&2
        fi
        echo "FAIL: LOCPATH is honored but localedef-generated probe locale ${probe_name} failed to load (expected KOI8-R)" >&2
        locale_tool_diagnostics >&2
        locale_load_failure_diagnostics "${preflight_root}" "${probe_dir}" \
            "${probe_name}" "${system_locale_dir}"
        return 1
    fi
    if [ "${system_ok}" -ne 1 ]; then
        if [ -s "${charmap_err}" ]; then
            echo "isolated preflight locale stderr:" >&2
            sed -n '1,80p' "${charmap_err}" >&2
        fi
        echo "FAIL: LOCPATH is not honored on this platform and system ru_RU.KOI8-R locale is unavailable" >&2
        locale_tool_diagnostics >&2
        locale_load_failure_diagnostics "${preflight_root}" "${probe_dir}" \
            "${probe_name}" "${system_locale_dir}"
        return 1
    fi
    printf '0\n' > "${WORK_DIR}/locale_locpath_supported"
    echo "SKIP: isolated LOCPATH preflight skipped: this platform ignores LOCPATH (probe locale ${probe_name} and the verified system locale tree were not loaded through LOCPATH); generated localedef output passed structural validation"
    echo "OK: system ru_RU.KOI8-R locale satisfies locale preflight without LOCPATH"
    return 0
}

locale_check() {
    local locale_dir="$1"
    local verify_root="${WORK_DIR}/locale-check"
    local flag_file="${WORK_DIR}/locale_locpath_supported"
    local locpath_supported="1"
    local probe_name=""
    local reference_root=""
    local reference_dir=""
    local localedef_log="${verify_root}/localedef.log"
    local charmap_err="${verify_root}/charmap.err"
    local localedef_rc=0
    local charmap_rc=0
    local charmap=""

    rm -rf -- "${verify_root}"
    mkdir -p -- "${verify_root}"
    # locale_preflight runs inside run_step's pipeline subshell, so it records
    # the LOCPATH decision in a file instead of relying on a global variable.
    if [ -r "${flag_file}" ]; then
        IFS= read -r locpath_supported < "${flag_file}" || true
    fi
    if [ "${locpath_supported}" != "1" ]; then
        reference_root="${verify_root}/reference"
        reference_dir="${reference_root}/ru_RU.KOI8-R"
        mkdir -p -- "${reference_root}"
        env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
            LC_ALL=C LANG=C TZ=UTC TMPDIR="${verify_root}" \
            localedef --no-archive -i ru_RU -f KOI8-R "${reference_dir}" \
            >"${localedef_log}" 2>&1 || localedef_rc=$?
        if [ -s "${localedef_log}" ]; then
            sed -n '1,80p' "${localedef_log}"
        fi
        if [ "${localedef_rc}" -ne 0 ] || [ ! -s "${reference_dir}/LC_CTYPE" ]; then
            echo "FAIL: cannot generate reference locale for LOCPATH-free bundle validation (rc=${localedef_rc})" >&2
            return 1
        fi
        if ! locale_tree_check "${locale_dir}/ru_RU.KOI8-R" "${reference_dir}"; then
            echo "FAIL: bundled locale does not match freshly generated localedef output" >&2
            return 1
        fi
        echo "OK: bundled ru_RU.KOI8-R locale matches freshly generated localedef reference (validated without LOCPATH because this platform ignores LOCPATH)"
        return 0
    fi
    if ! locale_tree_check "${locale_dir}/ru_RU.KOI8-R"; then
        echo "FAIL: bundled locale tree is invalid" >&2
        return 1
    fi
    # Use a unique probe name verified not to resolve without LOCPATH, so a
    # broken bundle cannot silently fall back to an installed system locale.
    if ! probe_name="$(choose_probe_locale_name "${verify_root}")"; then
        echo "FAIL: no probe locale name is absent from locale -a and unresolvable without LOCPATH" >&2
        return 1
    fi
    echo "bundled locale probe name: ${probe_name}"
    ln -s -- "${locale_dir}/ru_RU.KOI8-R" "${verify_root}/${probe_name}"
    charmap="$(env -u LOCPATH -u GCONV_PATH -u LANGUAGE -u LOCALE_ALIAS_PATH \
        LC_ALL="${probe_name}" LANG=C TZ=UTC LOCPATH="${verify_root}" \
        locale charmap 2>"${charmap_err}")" || charmap_rc=$?
    printf 'bundled locale charmap: %s (rc=%s)\n' "${charmap}" "${charmap_rc}"
    if [ "${charmap_rc}" -ne 0 ] || [ "${charmap}" != "KOI8-R" ] || \
       [ -s "${charmap_err}" ]; then
        if [ -s "${charmap_err}" ]; then
            echo "locale stderr:" >&2
            sed -n '1,80p' "${charmap_err}" >&2
        fi
        echo "FAIL: bundled locale charmap is not KOI8-R" >&2
        return 1
    fi
    echo "OK: bundled ru_RU.KOI8-R locale loads through isolated LOCPATH"
}

make_plugin_configs() {
    local example="$1"
    local database="$2"
    local check_cfg="$3"
    local negative_cfg="$4"
    local missing_db="$5"
    "${PYTHON_BIN}" - "${example}" "${database}" "${check_cfg}" "${negative_cfg}" "${missing_db}" <<'PY'
import json
import pathlib
import re
import sys

example = pathlib.Path(sys.argv[1])
database = sys.argv[2]
check_cfg = pathlib.Path(sys.argv[3])
negative_cfg = pathlib.Path(sys.argv[4])
missing_db = sys.argv[5]
text = example.read_text(encoding="utf-8")

def quoted(value: str) -> str:
    return json.dumps(value, ensure_ascii=False)

def with_rulex_enabled(content: str) -> str:
    pattern = r"(?m)^([ \t]*use_rulex[ \t]*=[ \t]*).*$"
    replaced, count = re.subn(pattern, lambda m: m.group(1) + "true", content, count=1)
    if count != 1:
        raise SystemExit("newfon.example.toml has no use_rulex assignment")
    return replaced

def with_database(value: str) -> str:
    pattern = r"(?m)^([ \t]*rulex_dictionary[ \t]*=[ \t]*).*$"
    replaced, count = re.subn(pattern, lambda m: m.group(1) + quoted(value), text, count=1)
    if count != 1:
        raise SystemExit("newfon.example.toml has no rulex_dictionary assignment")
    return with_rulex_enabled(replaced)

check_cfg.write_text(with_database(database), encoding="utf-8")
negative_cfg.write_text(with_database(missing_db), encoding="utf-8")
print(f"wrote plugin configs: {check_cfg}, {negative_cfg}")
PY
}

go_list_check() {
    local deps
    echo "== voicegod dependency graph (go list -deps) =="
    deps="$("${GO_BIN}" list -deps ./cmd/voicegod)" || return 1
    if printf '%s\n' "${deps}" | grep -q 'voicego/cmd/voicego-engine-newfon'; then
        echo "FAIL: voicegod imports voicego/cmd/voicego-engine-newfon" >&2
        return 1
    fi
    if printf '%s\n' "${deps}" | grep -qi 'newfon'; then
        echo "FAIL: voicegod dependency graph mentions newfon" >&2
        return 1
    fi
    echo "OK: voicegod dependency graph contains no newfon package"
}

voicegod_linkage_check() {
    local binary="$1"
    local ldd_out
    echo "== voicegod ldd =="
    if ldd_out="$(ldd "${binary}" 2>&1)"; then
        printf '%s\n' "${ldd_out}"
        if printf '%s\n' "${ldd_out}" | grep -q 'not found'; then
            echo "FAIL: unresolved shared library in voicegod" >&2
            return 1
        fi
        if printf '%s\n' "${ldd_out}" | grep -qE 'libespeak|libespeak-ng|librhvoice|sherpa|onnxruntime'; then
            echo "FAIL: voicegod links a TTS library" >&2
            return 1
        fi
        echo "OK: voicegod links no TTS library"
        return 0
    fi
    printf '%s\n' "${ldd_out}"
    case "${ldd_out}" in
        *"not a dynamic executable"*|*"not a dynamic object"*)
            echo "OK: voicegod is statically linked (no dynamic TTS dependency)"
            return 0
            ;;
    esac
    echo "FAIL: ldd failed on voicegod" >&2
    return 1
}

bundle_linkage_check() {
    local plugin="$1"
    local bundle="$2"
    local ldd_out resolved expected needed lib
    echo "== native plugin ldd/readelf =="
    ldd_out="$(ldd "${plugin}")" || {
        printf '%s\n' "${ldd_out}"
        echo "FAIL: ldd failed on ${plugin}" >&2
        return 1
    }
    printf '%s\n' "${ldd_out}"
    if printf '%s\n' "${ldd_out}" | grep -q 'not found'; then
        echo "FAIL: unresolved shared library in native plugin" >&2
        return 1
    fi
    resolved="$(printf '%s\n' "${ldd_out}" | awk '/librulexdb-newfon\.so\.2[[:space:]]*=>/ {print $3; exit}')"
    expected="$(readlink -f "${bundle}/librulexdb-newfon.so.2")"
    if [ -z "${resolved}" ]; then
        echo "FAIL: ldd did not resolve librulexdb-newfon.so.2" >&2
        return 1
    fi
    if [ "$(readlink -f "${resolved}")" != "${expected}" ]; then
        echo "FAIL: librulexdb-newfon.so.2 resolved outside bundle: ${resolved}" >&2
        return 1
    fi
    echo "OK: librulexdb-newfon.so.2 resolves inside bundle: ${resolved}"

    needed="$(readelf -d "${plugin}" | sed -n 's/.*(NEEDED).*\[\(.*\)\].*/\1/p')"
    if [ -z "${needed}" ]; then
        echo "FAIL: readelf found no DT_NEEDED entries in native plugin" >&2
        return 1
    fi
    printf 'DT_NEEDED:\n'
    printf '%s\n' "${needed}" | sed 's/^/  /'
    if printf '%s\n' "${needed}" | grep -qE 'libespeak|libespeak-ng|librhvoice|sherpa|onnxruntime'; then
        echo "FAIL: native plugin links a TTS library" >&2
        return 1
    fi
    while IFS= read -r lib; do
        [ -n "${lib}" ] || continue
        case "${lib}" in
            librulexdb-newfon.so.2|libc.so.*|libm.so.*|libpthread.so.*|libdl.so.*|librt.so.*|libgcc_s.so.*)
                ;;
            *)
                echo "FAIL: unexpected DT_NEEDED dependency in native plugin: ${lib}" >&2
                return 1
                ;;
        esac
    done <<< "${needed}"
    if ! readelf -d "${plugin}" | grep -qE '\((RPATH|RUNPATH)\).*[$]ORIGIN'; then
        echo "FAIL: native plugin lacks an \$ORIGIN RPATH/RUNPATH" >&2
        return 1
    fi
    echo "OK: native plugin depends only on allowed system libraries and bundled Rulex"
}

run_step shellcheck shellcheck_step
run_step locale-preflight locale_preflight
run_step build-unittest "${PYTHON_BIN}" -m unittest discover -v \
    -s cmd/voicego-engine-newfon -p build_test.py
run_step install-contract bash cmd/voicego-engine-newfon/install_contract_test.sh

build_args=(--out "${OUT_DIR}" --race --require-locale)
if [ -n "${NEWFON_SRC_IN}" ]; then
    build_args+=(--newfon "${NEWFON_SRC_IN}")
fi
if [ -n "${NEWFON_WORK_DIR_IN}" ]; then
    build_args+=(--work-dir "${NEWFON_WORK_DIR_IN}")
fi
run_step native-build "${PYTHON_BIN}" cmd/voicego-engine-newfon/build.py "${build_args[@]}"
if [ -n "${NEWFON_SRC_IN}" ]; then
    # Reuse the same local checkout for the sanitizer harness instead of
    # letting rulex_ctest.sh fetch or reuse an unrelated staged tree.
    run_step rulex-ctest env NEWFON_SRC="${NEWFON_SRC_IN}" \
        bash cmd/voicego-engine-newfon/rulex_ctest.sh
else
    run_step rulex-ctest bash cmd/voicego-engine-newfon/rulex_ctest.sh
fi

BUNDLE_DIR="$(cd "${OUT_DIR}" && pwd -P)"
PLUGIN_BIN="${BUNDLE_DIR}/voicego-engine-newfon"
for required in voicego-engine-newfon librulexdb-newfon.so.2 rulex.db newfon.example.toml manifest.json; do
    if [ ! -f "${BUNDLE_DIR}/${required}" ]; then
        die "bundle is missing ${required}: ${BUNDLE_DIR}"
    fi
done
if [ ! -x "${PLUGIN_BIN}" ]; then
    die "bundle plugin is not executable: ${PLUGIN_BIN}"
fi
if [ ! -d "${BUNDLE_DIR}/locale/ru_RU.KOI8-R" ] || \
   [ -z "$(find "${BUNDLE_DIR}/locale/ru_RU.KOI8-R" -type f -print -quit)" ]; then
    die "bundle has no compiled ru_RU.KOI8-R locale under ${BUNDLE_DIR}/locale"
fi

run_step manifest-check manifest_check "${BUNDLE_DIR}/manifest.json"
run_step locale-check locale_check "${BUNDLE_DIR}/locale"

run_step build-voicego-plugin "${GO_BIN}" build -o "${WORK_DIR}/voicego-plugin" ./cmd/voicego-plugin
run_step build-voicegod "${GO_BIN}" build -o "${WORK_DIR}/voicegod" ./cmd/voicegod
run_step go-list-invariant go_list_check
run_step voicegod-linkage voicegod_linkage_check "${WORK_DIR}/voicegod"
run_step bundle-linkage bundle_linkage_check "${PLUGIN_BIN}" "${BUNDLE_DIR}"

CHECK_CFG="${WORK_DIR}/newfon-check.toml"
NEG_CFG="${WORK_DIR}/newfon-negative.toml"
run_step plugin-configs make_plugin_configs \
    "${BUNDLE_DIR}/newfon.example.toml" \
    "${BUNDLE_DIR}/rulex.db" \
    "${CHECK_CFG}" \
    "${NEG_CFG}" \
    "${WORK_DIR}/missing-rulex.db"

NEG_DIR="${WORK_DIR}/no-rulex"
mkdir -p "${NEG_DIR}"
cp "${PLUGIN_BIN}" "${BUNDLE_DIR}/librulexdb-newfon.so.2" "${NEG_DIR}/"
NEG_PLUGIN="${NEG_DIR}/voicego-engine-newfon"

run_step plugin-check-bundled env -u LOCPATH -u NEWFON_RULEX_TEST_DB \
    VOICEGO_PLUGIN_CONFIG="${CHECK_CFG}" \
    "${WORK_DIR}/voicego-plugin" check "${PLUGIN_BIN}" --config "${CHECK_CFG}"
run_step plugin-check-negative env -u LOCPATH -u NEWFON_RULEX_TEST_DB \
    VOICEGO_PLUGIN_CONFIG="${NEG_CFG}" \
    "${WORK_DIR}/voicego-plugin" check "${NEG_PLUGIN}" --config "${NEG_CFG}"

REAL_HOME="${WORK_DIR}/install-home"
SEED="${WORK_DIR}/install-seed.toml"
OUTPUT_CONF="${REAL_HOME}/.config/voicego/outputs/null.toml"
mkdir -p "${REAL_HOME}"
"${PYTHON_BIN}" - "${SEED}" "${WORK_DIR}/voicego.sock" "${OUTPUT_CONF}" <<'PY'
import json
import pathlib
import sys

seed = pathlib.Path(sys.argv[1])
sock = json.dumps(sys.argv[2], ensure_ascii=False)
output_conf = pathlib.Path(sys.argv[3])
output_conf.parent.mkdir(parents=True, exist_ok=True)
output_conf.write_text('name = "null"\n', encoding="utf-8")
# config.Validate resolves [defaults].output_module against loaded
# [[include.output]] entries even during -lint (sinks are not opened).
output_path = json.dumps(output_conf.as_posix(), ensure_ascii=False)
seed.write_text(f"""[server]
log_level = "warn"

[transports.unix]
enabled = true
path = {sock}
mtls_enabled = false

[defaults]
engine = "newfon"
language = "ru"
voice = "newfon-male-1"
output_module = "null"

[[include.output]]
path = {output_path}
""", encoding="utf-8")
PY

PYTHON_DIR="$(dirname "$(command -v "${PYTHON_BIN}")")"
SAFE_PATH="${PYTHON_DIR}:/usr/bin:/bin"
run_step install-e2e env -u LOCPATH -u XDG_CONFIG_HOME -u XDG_DATA_HOME \
    -u XDG_CACHE_HOME -u XDG_STATE_HOME -u VOICEGO_PLUGIN_CONFIG \
    HOME="${REAL_HOME}" PATH="${SAFE_PATH}" \
    bash cmd/voicego-engine-newfon/install-linux.sh \
        --bundle "${BUNDLE_DIR}" \
        --from-config "${SEED}" \
        --voicegod "${WORK_DIR}/voicegod" \
        --voicego-plugin "${WORK_DIR}/voicego-plugin"

INSTALLED_PLUGIN="${REAL_HOME}/.local/share/voicego/plugins/voicego-engine-newfon"
INSTALLED_ENGINE="${REAL_HOME}/.config/voicego/engines/newfon.toml"
INSTALLED_ROOT="${REAL_HOME}/.config/voicego/voicego.toml"
if [ ! -x "${INSTALLED_PLUGIN}" ]; then
    die "installed plugin missing: ${INSTALLED_PLUGIN}"
fi
if [ ! -f "${INSTALLED_ENGINE}" ] || [ ! -f "${INSTALLED_ROOT}" ]; then
    die "installed engine or root config missing under ${REAL_HOME}"
fi

run_step installed-plugin-check env -u LOCPATH -u NEWFON_RULEX_TEST_DB \
    -u VOICEGO_PLUGIN_CONFIG -u XDG_CONFIG_HOME -u XDG_DATA_HOME \
    -u XDG_CACHE_HOME -u XDG_STATE_HOME \
    HOME="${REAL_HOME}" \
    "${WORK_DIR}/voicego-plugin" check "${INSTALLED_PLUGIN}" --config "${INSTALLED_ENGINE}"
run_step installed-lint env -u LOCPATH -u NEWFON_RULEX_TEST_DB \
    -u VOICEGO_PLUGIN_CONFIG -u XDG_CONFIG_HOME -u XDG_DATA_HOME \
    -u XDG_CACHE_HOME -u XDG_STATE_HOME \
    HOME="${REAL_HOME}" \
    "${WORK_DIR}/voicegod" -lint -config "${INSTALLED_ROOT}"

echo "newfon-ci: all checks passed"
