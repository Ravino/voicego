#!/usr/bin/env bash
# rulex_ctest.sh — build and run the Rulex bounds/C-shim sanitizer harness.
#
# Compiles testdata/rulex_bounds_test.c together with the patched Rulex
# sources (lexdb.c, coder.c, lexholder.c, rulex.c) and LMDB under
# AddressSanitizer and UndefinedBehaviorSanitizer, then runs it. lexholder.c
# and rulex.c are compiled through generated wrapper translation units that
# rename their tool main() and expose the patched static helpers to focused
# tests. The harness exercises malformed coder inputs, corrupt/truncated LMDB
# databases, and the lexholder/rulex hardening helpers.
#
# The patched sources are resolved in this order:
#   1. RULEX_SRC and LMDB_SRC environment variables (either patched sources
#      or pristine checkouts; both trees are staged and validated);
#   2. NEWFON_SRC, a Newfon checkout with external/rulex and external/lmdb;
#   3. existing local build/rulex-stage and build/lmdb-stage trees;
#   4. a shallow clone of the pinned Rulex and LMDB revisions.
#
# Every resolved C source tree is copied into the work directory and checked
# against pinned SHA-256 manifests derived from the recorded upstream
# revisions (NEWFON_REVISION, RULEX_REVISION, LMDB_REVISION). A pristine
# Rulex tree must match the pinned base before the tracked patch is applied;
# an already patched tree must reverse-apply the tracked patch to that exact
# base before being patched again and compiled. Git checkouts passed directly
# or through NEWFON_SRC are additionally required to have the pinned HEAD.
# This prevents stale or partially patched local stages from passing.
#
# All scratch files live under build/rulex-ctest.* and are removed on exit.
# No live daemon, audio device or system path is touched.

set -Eeuo pipefail
umask 022

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "${HERE}/../.." && pwd)"
TEST_SOURCE="${HERE}/testdata/rulex_bounds_test.c"
PATCH_FILE="${HERE}/patches/rulex-bounds.patch"
RULEX_REPO_URL="https://github.com/poretsky/rulex"
LMDB_REPO_URL="https://github.com/LMDB/lmdb"
# Keep these in sync with build.py.
NEWFON_REVISION="d3e37c282ae8ce87e7008db9d74a4a252faa19a3"
RULEX_REVISION="3569d696088082da15f4c184da03041f83733fbb"
LMDB_REVISION="ba47717cc87753f86f24135c17bfaaa82d5daf53"

RULEX_SOURCE_FILES=(coder.c coder.h lexdb.c lexdb.h lexholder.c rulex.c)
LMDB_SOURCE_FILES=(mdb.c midl.c lmdb.h midl.h)

die() {
    printf 'rulex-ctest: error: %s\n' "$*" >&2
    exit 1
}

if [ "$#" -gt 0 ]; then
    printf 'usage: %s (no arguments; configure via environment)\n' \
        "${BASH_SOURCE[0]}" >&2
    exit 2
fi

for required in "${TEST_SOURCE}" "${PATCH_FILE}"; do
    [ -f "${required}" ] || die "missing required file: ${required}"
done

CC_BIN="${CC:-cc}"
command -v "${CC_BIN}" >/dev/null 2>&1 || die "C compiler not found: ${CC_BIN}"
command -v git >/dev/null 2>&1 || die "required tool not found: git"
command -v sha256sum >/dev/null 2>&1 || die "required tool not found: sha256sum"

mkdir -p "${REPO}/build"
WORK_DIR="$(mktemp -d "${REPO}/build/rulex-ctest.XXXXXX")"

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

abs_path() {
    case "$1" in
        /*) printf '%s\n' "$1" ;;
        *) printf '%s/%s\n' "${PWD}" "$1" ;;
    esac
}

rulex_src_dir() {
    local path=$1
    if [ -f "${path}/src/lexdb.c" ]; then
        printf '%s/src\n' "${path}"
    elif [ -f "${path}/lexdb.c" ]; then
        printf '%s\n' "${path}"
    else
        return 1
    fi
}

lmdb_src_dir() {
    local path=$1
    if [ -f "${path}/libraries/liblmdb/mdb.c" ]; then
        printf '%s/libraries/liblmdb\n' "${path}"
    elif [ -f "${path}/mdb.c" ]; then
        printf '%s\n' "${path}"
    else
        return 1
    fi
}

sha256_file() {
    local line
    line="$(sha256sum -- "$1")"
    printf '%s\n' "${line%% *}"
}

# Pinned base hashes for the six Rulex sources at RULEX_REVISION / Newfon
# NEWFON_REVISION. The tracked patch touches five of them; lexdb.h is
# unchanged and is covered here to pin the complete C source set.
rulex_base_sha() {
    case "$1" in
        coder.c)
            printf '%s\n' \
                'fdd64e10bf666c2579406a32103080646fef6017d7ec4270e41c68bbc1c5f12b'
            ;;
        coder.h)
            printf '%s\n' \
                '02496d01377e5e1b374a23ab9512d2b4975f83d363006c18493de611234e10c7'
            ;;
        lexdb.c)
            printf '%s\n' \
                '673332d6a23f70123320f00c730bc6989512f506f11a31482e9d4314e814b022'
            ;;
        lexdb.h)
            printf '%s\n' \
                'a551d5c9d383f56190c1a90a904d035c988bacf8c34036731d58cae3d76c6d63'
            ;;
        lexholder.c)
            printf '%s\n' \
                '7970e6b41fb6ac34f32daf49d83099795df6ff8cafa2f40168f7087c0a706639'
            ;;
        rulex.c)
            printf '%s\n' \
                '97a8f953c30d7879d9db3dc2e2a86f9788b3032e6175c8de81adff0309ae921f'
            ;;
        *) return 1 ;;
    esac
}

# Pinned LMDB source hashes at LMDB_REVISION. LMDB is compiled unpatched.
lmdb_base_sha() {
    case "$1" in
        mdb.c)
            printf '%s\n' \
                'd74b70a18ed702628380b851fb7271410c05774f755441524707b19a02fbf2f9'
            ;;
        midl.c)
            printf '%s\n' \
                '26a37f2e94e147e7cce4c8875c94d239d528d1b7b6ac6dfa5d73673dd7fd29f6'
            ;;
        lmdb.h)
            printf '%s\n' \
                '90d3c88181696bcdf6b69b20ae3d0eeef9f4158713bb05ca4c820878297c6d9e'
            ;;
        midl.h)
            printf '%s\n' \
                'ff8babe69bb4a90aca5798789264c53de4f9efaee2f8cea3ab617c05d7e842d8'
            ;;
        *) return 1 ;;
    esac
}

rulex_file_marker() {
    case "$1" in
        coder.c|coder.h) printf '%s\n' 'pack_key_bounded' ;;
        lexdb.c|lexholder.c) printf '%s\n' 'bounded_strlen' ;;
        rulex.c) printf '%s\n' 'append_data' ;;
        *) return 1 ;;
    esac
}

check_required_sources() {
    local rs=$1 ls=$2 file
    for file in "${RULEX_SOURCE_FILES[@]}"; do
        [ -f "${rs}/${file}" ] || die "missing Rulex source: ${rs}/${file}"
    done
    for file in "${LMDB_SOURCE_FILES[@]}"; do
        [ -f "${ls}/${file}" ] || die "missing LMDB source: ${ls}/${file}"
    done
}

verify_rulex_base_hashes() {
    local dir=$1 file got expected
    for file in "${RULEX_SOURCE_FILES[@]}"; do
        got="$(sha256_file "${dir}/${file}")"
        expected="$(rulex_base_sha "${file}")"
        [ "${got}" = "${expected}" ] || \
            die "Rulex base mismatch for ${dir}/${file}: sha256 ${got}, expected ${expected} (pinned revisions: Newfon ${NEWFON_REVISION}, Rulex ${RULEX_REVISION})"
    done
}

verify_lmdb_base_hashes() {
    local dir=$1 file got expected
    for file in "${LMDB_SOURCE_FILES[@]}"; do
        got="$(sha256_file "${dir}/${file}")"
        expected="$(lmdb_base_sha "${file}")"
        [ "${got}" = "${expected}" ] || \
            die "LMDB base mismatch for ${dir}/${file}: sha256 ${got}, expected ${expected} (pinned revision: ${LMDB_REVISION})"
    done
}

RULEX_PATCH_STATE=""

detect_rulex_patch_state() {
    local dir=$1 file marker patched=0 missing=""
    for file in coder.c coder.h lexdb.c lexholder.c rulex.c; do
        marker="$(rulex_file_marker "${file}")"
        if grep -qF -- "${marker}" "${dir}/${file}"; then
            patched=$((patched + 1))
        else
            missing="${missing} ${file}"
        fi
    done
    if [ "${patched}" -eq 0 ]; then
        RULEX_PATCH_STATE="pristine"
    elif [ "${patched}" -eq 5 ]; then
        RULEX_PATCH_STATE="patched"
    else
        die "Rulex source tree ${dir} has a mixed patch state (${patched}/5 markers; missing:${missing})"
    fi
}

check_rulex_patch_markers() {
    local dir=$1 file marker
    for file in coder.c coder.h lexdb.c lexholder.c rulex.c; do
        marker="$(rulex_file_marker "${file}")"
        grep -qF -- "${marker}" "${dir}/${file}" || \
            die "Rulex source ${dir}/${file} is missing expected patch marker ${marker}"
    done
}

# Run git apply on an isolated staging copy without allowing it to discover
# an enclosing repository (the staging directory lives under this worktree).
git_apply_in() {
    local target=$1
    shift
    local ceiling
    ceiling="$(cd "$(dirname "${target}")" && pwd)"
    (
        cd "${target}"
        env -u GIT_DIR -u GIT_WORK_TREE -u GIT_INDEX_FILE \
            -u GIT_COMMON_DIR -u GIT_PREFIX \
            GIT_CEILING_DIRECTORIES="${ceiling}" \
            git apply "$@"
    )
}

apply_patch_checked() {
    local target=$1
    if ! git_apply_in "${target}" --check "${PATCH_FILE}"; then
        die "patches/rulex-bounds.patch does not apply to staged Rulex base sources"
    fi
    git_apply_in "${target}" "${PATCH_FILE}"
}

reverse_patch_checked() {
    local target=$1
    if ! git_apply_in "${target}" --reverse --check "${PATCH_FILE}"; then
        die "patched Rulex sources do not match patches/rulex-bounds.patch; cannot recover pinned base"
    fi
    git_apply_in "${target}" --reverse "${PATCH_FILE}"
}

validate_git_revision() {
    local root=$1 expected=$2 label=$3 got
    if [ ! -e "${root}/.git" ]; then
        return 0
    fi
    if ! got="$(git -C "${root}" rev-parse HEAD 2>/dev/null)"; then
        die "cannot read ${label} revision at ${root}"
    fi
    [ "${got}" = "${expected}" ] || \
        die "${label} revision mismatch at ${root}: expected ${expected}, got ${got}"
}

validate_source_git() {
    local path=$1 expected=$2 label=$3 parent
    if [ -e "${path}/.git" ]; then
        validate_git_revision "${path}" "${expected}" "${label}"
    else
        parent="$(dirname "${path}")"
        if [ -e "${parent}/.git" ]; then
            validate_git_revision "${parent}" "${expected}" "${label}"
        fi
    fi
}

clone_pinned() {
    local url=$1 revision=$2 dest=$3
    git init -q "${dest}"
    git -C "${dest}" remote add origin "${url}"
    if ! git -C "${dest}" fetch -q --depth 1 origin "${revision}"; then
        die "failed to fetch ${url} at ${revision}"
    fi
    git -C "${dest}" checkout -q FETCH_HEAD
    local got
    got="$(git -C "${dest}" rev-parse HEAD)"
    [ "${got}" = "${revision}" ] || \
        die "revision mismatch for ${url}: expected ${revision}, got ${got}"
}

RULES_SRC=""
LMDB_SRC_RESOLVED=""

# Copy both C source trees into an isolated staging tree, validate their
# pinned base identity and patch state, normalize them to base + tracked
# patch, and publish the staged paths.
prepare_sources() {
    local rs=$1 ls=$2 stage_root="${WORK_DIR}/sources"
    check_required_sources "${rs}" "${ls}"
    mkdir -p "${stage_root}/external/rulex/src" \
        "${stage_root}/external/lmdb/libraries/liblmdb"
    cp -a "${rs}/." "${stage_root}/external/rulex/src/"
    cp -a "${ls}/." "${stage_root}/external/lmdb/libraries/liblmdb/"
    RULES_SRC="${stage_root}/external/rulex/src"
    LMDB_SRC_RESOLVED="${stage_root}/external/lmdb/libraries/liblmdb"

    verify_lmdb_base_hashes "${LMDB_SRC_RESOLVED}"
    detect_rulex_patch_state "${RULES_SRC}"
    if [ "${RULEX_PATCH_STATE}" = "patched" ]; then
        reverse_patch_checked "${stage_root}"
    fi
    verify_rulex_base_hashes "${RULES_SRC}"
    apply_patch_checked "${stage_root}"
    check_rulex_patch_markers "${RULES_SRC}"
}

if [ -n "${RULEX_SRC:-}" ] || [ -n "${LMDB_SRC:-}" ]; then
    [ -n "${RULEX_SRC:-}" ] && [ -n "${LMDB_SRC:-}" ] || \
        die "set both RULEX_SRC and LMDB_SRC, or neither"
    RULEX_IN="$(abs_path "${RULEX_SRC}")"
    LMDB_IN="$(abs_path "${LMDB_SRC}")"
    RULEX_SRC_IN="$(rulex_src_dir "${RULEX_IN}")" || \
        die "RULEX_SRC does not contain a Rulex source tree: ${RULEX_IN}"
    LMDB_SRC_IN="$(lmdb_src_dir "${LMDB_IN}")" || \
        die "LMDB_SRC does not contain an LMDB source tree: ${LMDB_IN}"
    validate_source_git "${RULEX_IN}" "${RULEX_REVISION}" "Rulex source"
    validate_source_git "${LMDB_IN}" "${LMDB_REVISION}" "LMDB source"
    prepare_sources "${RULEX_SRC_IN}" "${LMDB_SRC_IN}"
elif [ -n "${NEWFON_SRC:-}" ]; then
    NEWFON_IN="$(abs_path "${NEWFON_SRC}")"
    [ -d "${NEWFON_IN}" ] || \
        die "NEWFON_SRC directory not found: ${NEWFON_IN}"
    validate_git_revision "${NEWFON_IN}" "${NEWFON_REVISION}" \
        "Newfon checkout"
    validate_git_revision "${NEWFON_IN}/external/rulex" \
        "${RULEX_REVISION}" "Rulex submodule"
    validate_git_revision "${NEWFON_IN}/external/lmdb" \
        "${LMDB_REVISION}" "LMDB submodule"
    prepare_sources "${NEWFON_IN}/external/rulex/src" \
        "${NEWFON_IN}/external/lmdb/libraries/liblmdb"
elif [ -f "${REPO}/build/rulex-stage/src/lexdb.c" ] && \
     [ -f "${REPO}/build/lmdb-stage/mdb.c" ]; then
    prepare_sources "${REPO}/build/rulex-stage/src" \
        "${REPO}/build/lmdb-stage"
else
    CLONE_STAGE="${WORK_DIR}/clone-stage"
    mkdir -p "${CLONE_STAGE}/external"
    clone_pinned "${RULEX_REPO_URL}" "${RULEX_REVISION}" \
        "${CLONE_STAGE}/external/rulex"
    clone_pinned "${LMDB_REPO_URL}" "${LMDB_REVISION}" \
        "${CLONE_STAGE}/external/lmdb"
    validate_git_revision "${CLONE_STAGE}/external/rulex" \
        "${RULEX_REVISION}" "Rulex clone"
    validate_git_revision "${CLONE_STAGE}/external/lmdb" \
        "${LMDB_REVISION}" "LMDB clone"
    prepare_sources "${CLONE_STAGE}/external/rulex/src" \
        "${CLONE_STAGE}/external/lmdb/libraries/liblmdb"
fi

# Compile the patched lexholder.c and rulex.c as wrapper translation units so
# their tool main() functions do not collide and the patched static helpers
# can be exercised directly by the sanitizer harness.
LEXHOLDER_WRAPPER="${WORK_DIR}/rulex_lexholder_wrapper.c"
cat > "${LEXHOLDER_WRAPPER}" <<'EOF'
#define main rulex_ctest_lexholder_tool_main
#include "lexholder.c"
#undef main

int rulex_test_lexholder_bounded_strlen(const char *s, size_t max_len,
                                        size_t *out)
{
  return bounded_strlen(s, max_len, out);
}

int rulex_test_lexholder_detect_implicit(RULEXDB *db, const char *key,
                                         const char *value)
{
  return detect_implicit(db, key, value);
}
EOF

RULEX_WRAPPER="${WORK_DIR}/rulex_rulex_wrapper.c"
cat > "${RULEX_WRAPPER}" <<'EOF'
#define main rulex_ctest_rulex_tool_main
#include "rulex.c"
#undef main

void rulex_test_append_data(char **buf, size_t *len, size_t *cap,
                            const char *data, size_t n)
{
  append_data(buf, len, cap, data, n);
}
EOF

BINARY="${WORK_DIR}/rulex_bounds_test"
"${CC_BIN}" -O1 -g -std=gnu11 -Wall -Wextra -Wno-unused-parameter \
    -fno-omit-frame-pointer -fsanitize=address,undefined -pthread \
    -I "${RULES_SRC}" -I "${LMDB_SRC_RESOLVED}" \
    -o "${BINARY}" \
    "${TEST_SOURCE}" \
    "${LEXHOLDER_WRAPPER}" \
    "${RULEX_WRAPPER}" \
    "${RULES_SRC}/lexdb.c" \
    "${RULES_SRC}/coder.c" \
    "${LMDB_SRC_RESOLVED}/mdb.c" \
    "${LMDB_SRC_RESOLVED}/midl.c"

RUN_DIR="${WORK_DIR}/run"
mkdir -p "${RUN_DIR}"
TMPDIR="${RUN_DIR}" \
    ASAN_OPTIONS="${ASAN_OPTIONS:-detect_leaks=0}" \
    UBSAN_OPTIONS="${UBSAN_OPTIONS:-print_stacktrace=1:halt_on_error=1}" \
    "${BINARY}"
