#!/bin/bash
# test_guard_regression.sh — regression test for the espeak / espeak-ng
# substring trap.
#
# Builds two fake "plugin" binaries in a tmpdir whose names differ only by
# a "-ng" suffix (mirroring voicego-engine-espeak vs voicego-engine-espeak-ng),
# spawns them as long-running sleep processes, then asks the guard's
# --all-children mode to verify both. Asserts:
#
#   * each fake-engine child reports FRESH against its own disk binary
#   * the espeak-ng child is NOT mis-attributed to the espeak disk binary
#     (which is what a buggy `pgrep -f voicego-engine-espeak` would do)
#   * mutating one fake binary on disk after spawn triggers exit 99 (STALE)
#
# Bash-only, no extra deps.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GUARD="${HERE}/test_harness_guard.sh"

tmp_root="${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${HERE}/../tmp}}"
tmp_root="$(realpath -m -- "${tmp_root}")"
mkdir -p "${tmp_root}"
tmp=$(mktemp -d "${tmp_root}/guard-regress.XXXXXX")
trap 'rm -rf "${tmp}"; [ -n "${parent_pid:-}" ] && kill "${parent_pid}" 2>/dev/null || true; [ -n "${child_a:-}" ] && kill "${child_a}" 2>/dev/null || true; [ -n "${child_b:-}" ] && kill "${child_b}" 2>/dev/null || true' EXIT

libexec="${tmp}/libexec"
mkdir -p "${libexec}"

# Two binaries with deliberately different content so md5s differ.
bin_a="${libexec}/voicego-engine-espeak"
bin_b="${libexec}/voicego-engine-espeak-ng"
# Use printf to ensure distinct bytes; both must be valid ELF for exec().
# Simpler: copy /bin/sleep into both paths, then poison bin_b to be a copy
# of bin_a + an extra byte (different md5, still executable).
cp /bin/sleep "${bin_a}"
cp /bin/sleep "${bin_b}"
# Append a unique byte to differentiate (ELF tolerates trailing bytes).
printf '\xAA' >> "${bin_b}"
chmod 750 "${bin_a}" "${bin_b}"

md5_a=$(md5sum "${bin_a}" | awk '{print $1}')
md5_b=$(md5sum "${bin_b}" | awk '{print $1}')
if [ "${md5_a}" = "${md5_b}" ]; then
    echo "BUG IN TEST: bin_a and bin_b have the same md5 — cannot disambiguate" >&2
    exit 2
fi

# A "parent" process so we have something to pass to --all-children.
# It just spawns the two engine processes as direct children and waits.
parent_script="${tmp}/parent.sh"
cat > "${parent_script}" <<EOF
#!/bin/bash
"${bin_a}" 300 &
echo \$! > "${tmp}/child_a.pid"
"${bin_b}" 300 &
echo \$! > "${tmp}/child_b.pid"
wait
EOF
chmod 750 "${parent_script}"

"${parent_script}" &
parent_pid=$!

# Wait up to 3 s for both child pid-files to appear.
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15; do
    if [ -s "${tmp}/child_a.pid" ] && [ -s "${tmp}/child_b.pid" ]; then
        break
    fi
    sleep 0.2
done
child_a=$(cat "${tmp}/child_a.pid" 2>/dev/null || true)
child_b=$(cat "${tmp}/child_b.pid" 2>/dev/null || true)
if [ -z "${child_a}" ] || [ -z "${child_b}" ]; then
    echo "FAIL: children did not start" >&2
    exit 1
fi

echo "--- regression setup ---"
echo "parent_pid=${parent_pid}"
echo "child_a (voicego-engine-espeak)    pid=${child_a} md5=${md5_a}"
echo "child_b (voicego-engine-espeak-ng) pid=${child_b} md5=${md5_b}"
echo "libexec=${libexec}"

# --- Case 1: both fresh, should pass with exit 0 -----------------------------
echo
echo "--- case 1: both children fresh — expect FRESH lines for BOTH basenames ---"
out=$("${GUARD}" --all-children "${parent_pid}" "${libexec}")
echo "${out}"
echo "${out}" | grep -Fq "FRESH: voicego-engine-espeak pid=${child_a} md5=${md5_a}" \
    || { echo "FAIL: espeak child not reported FRESH with its own md5" >&2; exit 1; }
echo "${out}" | grep -Fq "FRESH: voicego-engine-espeak-ng pid=${child_b} md5=${md5_b}" \
    || { echo "FAIL: espeak-ng child not reported FRESH with its own md5" >&2; exit 1; }
# Buggy substring matcher would have reported espeak-ng's pid against the
# espeak disk binary (md5 mismatch ⇒ STALE). Confirm the inverse mapping
# never appears.
if echo "${out}" | grep -Fq "voicego-engine-espeak pid=${child_b}"; then
    echo "FAIL: espeak-ng pid mis-attributed to espeak basename — SUBSTRING REGRESSION" >&2
    exit 1
fi
if echo "${out}" | grep -Fq "voicego-engine-espeak-ng pid=${child_a}"; then
    echo "FAIL: espeak pid mis-attributed to espeak-ng basename" >&2
    exit 1
fi
echo "PASS: case 1 — both children correctly disambiguated"

# --- Case 2: poison espeak-ng disk binary, expect STALE (exit 99) -----------
echo
echo "--- case 2: poison espeak-ng disk binary after spawn — expect exit 99 ---"
# Linux refuses write() to an in-use executable (ETXTBSY). Re-create the
# file by writing a fresh copy to a sibling path and atomically renaming
# over — rename(2) is fine on a busy executable; the running process keeps
# its original inode via /proc/<pid>/exe (which is the whole point of the
# guard).
cp "${bin_b}" "${bin_b}.tmp"
printf '\xBB' >> "${bin_b}.tmp"
mv "${bin_b}.tmp" "${bin_b}"
new_md5_b=$(md5sum "${bin_b}" | awk '{print $1}')
if [ "${new_md5_b}" = "${md5_b}" ]; then
    echo "BUG IN TEST: poison did not change disk md5" >&2
    exit 2
fi
set +e
"${GUARD}" --all-children "${parent_pid}" "${libexec}" >"${tmp}/case2.out" 2>&1
rc=$?
set -e
cat "${tmp}/case2.out"
if [ "${rc}" -ne 99 ]; then
    echo "FAIL: expected exit 99 on stale espeak-ng, got ${rc}" >&2
    exit 1
fi
grep -Fq "FATAL: voicego-engine-espeak-ng pid=${child_b}" "${tmp}/case2.out" \
    || { echo "FAIL: expected FATAL line for espeak-ng" >&2; exit 1; }
# Espeak should STILL be FRESH (proves the failure is scoped, not blanket).
grep -Fq "FRESH: voicego-engine-espeak pid=${child_a} md5=${md5_a}" "${tmp}/case2.out" \
    || { echo "FAIL: espeak child should still be FRESH" >&2; exit 1; }
echo "PASS: case 2 — only espeak-ng reported stale; espeak unaffected"

echo
echo "ALL REGRESSION TESTS PASSED"
