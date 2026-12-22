#!/usr/bin/env bash
# End-to-end test runner for the voicego v2.7 CLI/plugin/ctl system (ADR-0017).
#
# Builds the voicego CLI, daemon and fake engine plugin into build/w8b-bin and
# runs every Python e2e suite under isolated XDG/HOME directories. Tests never
# touch the production voicego install, running voicegod service, audio stack,
# Orca or the session bus; test daemons use scripts/start_test_daemon.sh with
# the null sink and are stopped in their own process groups.
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/../.." && pwd)"
BIN_DIR="${VOICEGO_E2E_BIN_DIR:-$REPO_ROOT/build/w8b-bin}"
LOG_BASE="$REPO_ROOT/build/w8b-e2e-logs"

SUITES=(
    test_plugin_lifecycle.py
    test_plugin_security.py
    test_ctl_config.py
    test_console_pty.py
    test_daemon_ssip.py
)

usage() {
    cat <<'EOF'
Usage: tests/e2e/run_all.sh [options] [suite ...]

Options:
  --no-build     do not rebuild build/w8b-bin binaries
  --rebuild      rebuild build/w8b-bin binaries (default)
  --keep         keep per-suite scratch directories (W8B_KEEP=1)
  --list         list suites and exit
  -h, --help     show this help

Environment:
  TEST_TMP_ROOT / VOICEGO_TEST_TMP_ROOT
                 safe user-owned scratch base (default: lib.find_scratch_base)
  VOICEGO_E2E_BIN_DIR
                 binary directory (default: build/w8b-bin)
  W8B_E2E_LOG_DIR
                 log directory (default: build/w8b-e2e-logs/<utc>-<pid>)
EOF
}

DO_BUILD=1
KEEP=0
LIST=0
SELECTORS=()

while [[ $# -gt 0 ]]; do
    case "$1" in
        --no-build) DO_BUILD=0 ;;
        --rebuild) DO_BUILD=1 ;;
        --keep) KEEP=1 ;;
        --list) LIST=1 ;;
        -h|--help) usage; exit 0 ;;
        --)
            shift
            while [[ $# -gt 0 ]]; do SELECTORS+=("$1"); shift; done
            break ;;
        -*)
            echo "error: unknown option $1" >&2
            usage >&2
            exit 2 ;;
        *)
            SELECTORS+=("$1") ;;
    esac
    shift
done

if [[ "$LIST" -eq 1 ]]; then
    printf '%s\n' "${SUITES[@]}"
    exit 0
fi

# Resolve the Go toolchain. The .envrc-provided GOROOT may be stale in
# non-interactive shells, so prefer an explicit valid GOROOT, then the project
# toolchain module cache, then the repo-local toolchain.
setup_go_env() {
    local candidates=()
    if [[ -n "${GOROOT:-}" ]]; then
        candidates+=("$GOROOT")
    fi
    candidates+=(
        "/home/${USER:-$(id -un)}/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.linux-amd64"
        "$REPO_ROOT/.toolchain/go"
    )
    local root=""
    for cand in "${candidates[@]}"; do
        if [[ -x "$cand/bin/go" ]]; then
            root="$cand"
            break
        fi
    done
    if [[ -z "$root" ]]; then
        echo "error: no usable Go toolchain found (set GOROOT)" >&2
        exit 2
    fi
    export GOROOT="$root"
    export GOTOOLCHAIN=local
    export PATH="$GOROOT/bin:$PATH"
    if [[ -z "${GOPATH:-}" || ! -d "${GOPATH}" ]]; then
        if [[ -d "/home/${USER:-$(id -un)}/go" ]]; then
            export GOPATH="/home/${USER:-$(id -un)}/go"
        elif [[ -d "$REPO_ROOT/.toolchain/gopath" ]]; then
            export GOPATH="$REPO_ROOT/.toolchain/gopath"
        fi
    fi
    if [[ -z "${GOCACHE:-}" || ! -w "${GOCACHE}" ]]; then
        export GOCACHE="$REPO_ROOT/.toolchain/gocache"
    fi
    echo "toolchain: $(go version) (GOROOT=$GOROOT GOCACHE=$GOCACHE)"
}

if ! command -v python3 >/dev/null 2>&1; then
    echo "error: python3 is required" >&2
    exit 2
fi
if ! python3 -B -c 'import cryptography' >/dev/null 2>&1; then
    echo "error: python3 'cryptography' package is required for ed25519 fixtures" >&2
    exit 2
fi

if [[ "$DO_BUILD" -eq 1 ]]; then
    # Respect the RAM rule: if available RAM is below 4 GB limit go build.
    mem_avail_kb="$(awk '/^MemAvailable:/ {print $2; exit}' /proc/meminfo 2>/dev/null || true)"
    if [[ -n "$mem_avail_kb" && "$mem_avail_kb" -lt 4194304 ]]; then
        export GOMAXPROCS="${GOMAXPROCS:-6}"
        echo "note: available RAM below 4 GB; using GOMAXPROCS=$GOMAXPROCS"
    fi
    setup_go_env
    mkdir -p "$BIN_DIR"
    echo "building: $BIN_DIR/{voicego,voicegod,voicego-engine-fake}"
    (
        cd "$REPO_ROOT"
        go build -o "$BIN_DIR/" \
            ./cmd/voicego \
            ./cmd/voicegod \
            ./internal/testutil/fakeengine/cmd/voicego-engine-fake
    )
fi

for required in voicego voicegod voicego-engine-fake; do
    if [[ ! -x "$BIN_DIR/$required" ]]; then
        echo "error: missing binary $BIN_DIR/$required (run without --no-build)" >&2
        exit 2
    fi
done

export VOICEGO_E2E_BIN_DIR="$BIN_DIR"
export PYTHONDONTWRITEBYTECODE=1
if [[ "$KEEP" -eq 1 ]]; then
    export W8B_KEEP=1
fi

SCRATCH_DESC="${TEST_TMP_ROOT:-${VOICEGO_TEST_TMP_ROOT:-auto}}"
echo "e2e binaries: $BIN_DIR"
echo "scratch root: $SCRATCH_DESC"

selected=()
if [[ ${#SELECTORS[@]} -eq 0 ]]; then
    selected=("${SUITES[@]}")
else
    for sel in "${SELECTORS[@]}"; do
        matched=0
        for suite in "${SUITES[@]}"; do
            if [[ "$suite" == "$sel" || "${suite%.py}" == "$sel" || "$suite" == *"$sel"* ]]; then
                if [[ " ${selected[*]} " != *" $suite "* ]]; then
                    selected+=("$suite")
                fi
                matched=1
            fi
        done
        if [[ "$matched" -eq 0 ]]; then
            echo "error: no suite matches '$sel' (use --list)" >&2
            exit 2
        fi
    done
fi

LOG_DIR="${W8B_E2E_LOG_DIR:-$LOG_BASE/$(date -u +%Y%m%dT%H%M%SZ)-$$}"
mkdir -p "$LOG_DIR"

failed=0
ran=0
suites_failed=()
for suite in "${selected[@]}"; do
    ran=$((ran + 1))
    log_file="$LOG_DIR/${suite%.py}.log"
    printf '\n=== %s ===\n' "$suite"
    set +e
    python3 -B "$SCRIPT_DIR/$suite" 2>&1 | tee "$log_file"
    rc=${PIPESTATUS[0]}
    set -e
    if [[ "$rc" -ne 0 ]]; then
        failed=$((failed + 1))
        suites_failed+=("$suite")
    fi
done

printf '\n=== e2e summary ===\n'
printf 'suites run: %d, failed: %d\n' "$ran" "$failed"
printf 'logs: %s\n' "$LOG_DIR"
if [[ "$failed" -gt 0 ]]; then
    printf 'failed suites: %s\n' "${suites_failed[*]}"
    exit 1
fi
exit 0
