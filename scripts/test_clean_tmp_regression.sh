#!/bin/bash
# test_clean_tmp_regression.sh — self-contained regression for
# scripts/clean_test_tmp.sh. Verifies the default (30-minute) age guard keeps
# a fresh run dir, removes old run dirs, ignores unrelated dirs, and that
# --all still respects the two-hex run-dir shape. Uses a throwaway root under
# the project-local temp root (TEST_TMP_ROOT / <repo>/tmp) and NEVER touches
# real /tmp (VOICEGO_CLEAN_LEGACY_TMP_ROOT is redirected).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/.." && pwd)"
CLEAN="${HERE}/clean_test_tmp.sh"
# Scratch lives under the project-local test root (never root /tmp); if killed
# before the EXIT trap, the directory name matches clean_test_tmp.sh's
# voicego-guard-regress.* pattern under the project scratch root.
WORK_TMP_ROOT="${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${REPO}/tmp}}"
mkdir -p "${WORK_TMP_ROOT}"
TMP_BASE="$(mktemp -d "${WORK_TMP_ROOT}/voicego-guard-regress.XXXXXX")"
trap 'rm -rf -- "${TMP_BASE}"' EXIT

ROOT="${TMP_BASE}/root"
LEGACY="${TMP_BASE}/legacy"
mkdir -p "${ROOT}" "${LEGACY}"

old_run="${ROOT}/.a1"
fresh_run="${ROOT}/.b2"
legacy_run="${ROOT}/c3"
py_old="${ROOT}/.py/voicego-old-1"
py_fresh="${ROOT}/.py/voicego-fresh-2"
not_run="${ROOT}/zzz"
mkdir -p "${old_run}" "${fresh_run}" "${legacy_run}" "${py_old}" "${py_fresh}" "${not_run}"
# 2 hours old (older than default 30m) using touch -d.
touch -d '2 hours ago' "${old_run}" "${legacy_run}" "${py_old}"
touch "${fresh_run}" "${py_fresh}"
mkdir -p "${LEGACY}/voicego-engine-bin-old" "${LEGACY}/voicego-engine-bin-new" \
         "${LEGACY}/voicego-guard-regress.old" "${LEGACY}/unrelated"
touch -d '2 hours ago' "${LEGACY}/voicego-engine-bin-old" \
                       "${LEGACY}/voicego-guard-regress.old"
mkdir -p "${ROOT}/voicego-stub-bin-old" "${ROOT}/voicego-stub-bin-new" "${ROOT}/other"
touch -d '2 hours ago' "${ROOT}/voicego-stub-bin-old"

run_clean() {
    VOICEGO_TEST_TMP_ROOT="${ROOT}" VOICEGO_CLEAN_LEGACY_TMP_ROOT="${LEGACY}" \
        "${CLEAN}" "$@"
}

fail() { echo "FAIL: $*" >&2; exit 1; }

# Default dry-run: old matching dirs are eligible; fresh/unrelated are not.
out="$(run_clean --dry-run)"
echo "${out}" | grep -q "would remove: ${old_run}" || fail "old run dir not eligible: ${out}"
echo "${out}" | grep -q "would remove: ${legacy_run}" || fail "old legacy run dir not eligible: ${out}"
echo "${out}" | grep -q "would remove: ${py_old}" || fail "old Python tmp dir not eligible: ${out}"
echo "${out}" | grep -q "would remove: ${LEGACY}/voicego-engine-bin-old" || fail "old legacy bin dir not eligible: ${out}"
echo "${out}" | grep -q "would remove: ${LEGACY}/voicego-guard-regress.old" || fail "old legacy guard dir not eligible: ${out}"
echo "${out}" | grep -q "would remove: ${ROOT}/voicego-stub-bin-old" || fail "old root-level bin dir not eligible: ${out}"
if echo "${out}" | grep -q "${fresh_run}"; then fail "fresh run dir eligible by default: ${out}"; fi
if echo "${out}" | grep -q "${py_fresh}"; then fail "fresh Python tmp dir eligible by default: ${out}"; fi
if echo "${out}" | grep -q "${not_run}"; then fail "unrelated run dir eligible: ${out}"; fi
if echo "${out}" | grep -q "voicego-engine-bin-new"; then fail "fresh legacy bin dir eligible: ${out}"; fi
if echo "${out}" | grep -q "voicego-stub-bin-new"; then fail "fresh root-level bin dir eligible: ${out}"; fi
if echo "${out}" | grep -q "${ROOT}/other"; then fail "unrelated root dir eligible: ${out}"; fi

# Default real run: removes old, leaves fresh and unrelated.
run_clean > /dev/null
[ ! -e "${old_run}" ] || fail "old run dir was not removed"
[ ! -e "${legacy_run}" ] || fail "old legacy run dir was not removed"
[ ! -e "${py_old}" ] || fail "old Python tmp dir was not removed"
[ -d "${fresh_run}" ] || fail "fresh run dir was removed by default"
[ -d "${py_fresh}" ] || fail "fresh Python tmp dir was removed by default"
[ -d "${not_run}" ] || fail "unrelated dir was removed"
[ ! -e "${LEGACY}/voicego-engine-bin-old" ] || fail "old legacy bin dir was not removed"
[ ! -e "${LEGACY}/voicego-guard-regress.old" ] || fail "old legacy guard dir was not removed"
[ ! -e "${ROOT}/voicego-stub-bin-old" ] || fail "old root-level bin dir was not removed"
[ -d "${ROOT}/voicego-stub-bin-new" ] || fail "fresh root-level bin dir was removed"
[ -d "${ROOT}/other" ] || fail "unrelated root dir was removed"
[ -d "${LEGACY}/voicego-engine-bin-new" ] || fail "fresh legacy bin dir was removed"
[ -d "${LEGACY}/unrelated" ] || fail "unrelated legacy dir was removed"

# --all removes the fresh matching run dir but still ignores non-hex names.
out_all="$(run_clean --all --dry-run)"
echo "${out_all}" | grep -q "would remove: ${fresh_run}" || fail "--all did not include fresh run dir: ${out_all}"
out_rm="$(run_clean --all)"
echo "${out_rm}" | grep -q "removing: ${fresh_run}" || fail "--all did not remove fresh run dir: ${out_rm}"
[ ! -e "${fresh_run}" ] || fail "--all left fresh run dir"
[ -d "${not_run}" ] || fail "--all removed non-hex unrelated dir"

# Unknown flag is a usage error (exit 2).
set +e
run_clean --bogus >/dev/null 2>&1
rc=$?
set -e
[ "${rc}" -eq 2 ] || fail "unknown arg exit ${rc}, want 2"

# Unsafe cleanup roots are refused (exit 2), including an explicit "/" or repo root.
set +e
VOICEGO_TEST_TMP_ROOT="/" "${CLEAN}" --dry-run >/dev/null 2>&1
rc_root=$?
VOICEGO_TEST_TMP_ROOT="${REPO}" "${CLEAN}" --dry-run >/dev/null 2>&1
rc_repo=$?
set -e
[ "${rc_root}" -eq 2 ] || fail "unsafe root / exit ${rc_root}, want 2"
[ "${rc_repo}" -eq 2 ] || fail "unsafe repo root exit ${rc_repo}, want 2"

# HOME unset (cron/systemd): safe cleanup still succeeds; unsafe roots are
# still refused, including the user's passwd home when it can be resolved.
set +e
out_no_home="$(env -u HOME VOICEGO_TEST_TMP_ROOT="${ROOT}" \
    VOICEGO_CLEAN_LEGACY_TMP_ROOT="${LEGACY}" "${CLEAN}" --dry-run 2>&1)"
rc_no_home=$?
env -u HOME VOICEGO_TEST_TMP_ROOT="/" "${CLEAN}" --dry-run >/dev/null 2>&1
rc_no_home_root=$?
env -u HOME VOICEGO_TEST_TMP_ROOT="${REPO}" "${CLEAN}" --dry-run >/dev/null 2>&1
rc_no_home_repo=$?
HOME="${TMP_BASE}/fakehome" VOICEGO_TEST_TMP_ROOT="${TMP_BASE}/fakehome" \
    "${CLEAN}" --dry-run >/dev/null 2>&1
rc_home=$?
pw_home="$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f6 || true)"
if [ -z "${pw_home}" ] && [ -r /etc/passwd ]; then
    pw_home="$(awk -F: -v uid="$(id -u)" '$3 == uid { print $6; exit }' /etc/passwd 2>/dev/null || true)"
fi
rc_no_home_pwhome=0
if [ -n "${pw_home}" ]; then
    env -u HOME VOICEGO_TEST_TMP_ROOT="${pw_home}" "${CLEAN}" --dry-run >/dev/null 2>&1
    rc_no_home_pwhome=$?
fi
set -e
[ "${rc_no_home}" -eq 0 ] || fail "HOME unset safe cleanup exit ${rc_no_home}: ${out_no_home}"
if echo "${out_no_home}" | grep -qi "unbound variable"; then
    fail "HOME unset error: ${out_no_home}"
fi
[ "${rc_no_home_root}" -eq 2 ] || fail "HOME unset unsafe / exit ${rc_no_home_root}, want 2"
[ "${rc_no_home_repo}" -eq 2 ] || fail "HOME unset unsafe repo root exit ${rc_no_home_repo}, want 2"
[ "${rc_home}" -eq 2 ] || fail "unsafe HOME root exit ${rc_home}, want 2"
if [ -n "${pw_home}" ]; then
    [ "${rc_no_home_pwhome}" -eq 2 ] || fail "HOME unset passwd home (${pw_home}) exit ${rc_no_home_pwhome}, want 2"
fi

echo "PASS: clean_test_tmp defaults safe (age guard, shape filter, explicit legacy scan roots, HOME unset)"
