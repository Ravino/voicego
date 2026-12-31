#!/usr/bin/env bash
# Contract tests for cmd/voicego-engine-espeak/install-linux.sh.
#
# Every scenario runs against a scratch HOME/XDG tree and stub validator /
# service / network tools. The real home directory, production services, audio
# devices and the network are never touched. Bundle fixtures use tiny ELF
# binaries compiled with the host C compiler so ldd preflight is exercised.
set -Eeuo pipefail
umask 022

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
INSTALLER="$SCRIPT_DIR/install-linux.sh"
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
ENGINE=espeak
PLUGIN=voicego-engine-espeak
EXAMPLE="$SCRIPT_DIR/espeak.example.toml"

[[ -f $INSTALLER ]] || { printf 'error: installer not found: %s\n' "$INSTALLER" >&2; exit 1; }
[[ -f $EXAMPLE ]] || { printf 'error: example config not found: %s\n' "$EXAMPLE" >&2; exit 1; }

TMP_BASE=${TEST_TMP_ROOT:-${VOICEGO_TEST_TMP_ROOT:-$REPO_ROOT/tmp}}
case $TMP_BASE in
  /*) ;;
  *) TMP_BASE="$REPO_ROOT/$TMP_BASE" ;;
esac
if [[ -z $TMP_BASE || $TMP_BASE == / ]]; then
  printf 'error: refusing unsafe TEST_TMP_ROOT: %q\n' "${TEST_TMP_ROOT:-}" >&2
  exit 1
fi
mkdir -p -- "$TMP_BASE"
SCRATCH=$(mktemp -d "$TMP_BASE/espeak-install-test.XXXXXX")

cleanup() {
  local rc=$?
  trap - EXIT INT TERM HUP
  if [[ -n ${SCRATCH:-} && $SCRATCH == "$TMP_BASE"/espeak-install-test.* && -d $SCRATCH ]]; then
    rm -rf -- "$SCRATCH"
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

TOTAL=0
FAILED=0
SKIPPED=0

pass() { printf 'ok - %s\n' "$1"; }
skip() { printf 'ok - %s # skip: %s\n' "$1" "$2"; }

run_test() {
  local name=$1
  shift
  TOTAL=$((TOTAL + 1))
  local out="$SCRATCH/.case-${TOTAL}.out"
  local err="$SCRATCH/.case-${TOTAL}.err"
  local rc=0
  if ( "$@" ) >"$out" 2>"$err"; then
    pass "$name"
  else
    rc=$?
    FAILED=$((FAILED + 1))
    printf 'not ok - %s (exit %d)\n' "$name" "$rc" >&2
    if [[ -s $err ]]; then
      printf -- '--- stderr (tail) ---\n' >&2
      tail -n 40 "$err" >&2
    fi
    if [[ -s $out ]]; then
      printf -- '--- stdout (tail) ---\n' >&2
      tail -n 40 "$out" >&2
    fi
  fi
  rm -f -- "$out" "$err"
}

fail_test() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }
assert_eq() { local got=$1 want=$2 label=${3:-equality}; [[ $got == "$want" ]] || fail_test "$label: got [$got], want [$want]"; }
assert_contains() { local hay=$1 needle=$2 label=${3:-contains}; [[ $hay == *"$needle"* ]] || fail_test "$label: output does not contain [$needle]"; }
assert_not_contains() { local hay=$1 needle=$2 label=${3:-not-contains}; [[ $hay != *"$needle"* ]] || fail_test "$label: output unexpectedly contains [$needle]"; }
assert_file() { [[ -f $1 && ! -L $1 ]] || fail_test "expected regular file: $1"; }
assert_symlink() {
  [[ -L $1 ]] || fail_test "expected symlink: $1"
  [[ $(readlink -- "$1") == "$2" ]] || fail_test "symlink $1 points to [$(readlink -- "$1")], want [$2]"
}
assert_dir() { [[ -d $1 ]] || fail_test "expected directory: $1"; }
assert_not_exists() { [[ ! -e $1 && ! -L $1 ]] || fail_test "expected absent: $1"; }
assert_mode() { local got; got=$(stat -c '%a' -- "$1"); assert_eq "$got" "$2" "mode of $1"; }
assert_file_equals() { cmp -s -- "$1" "$2" || fail_test "file contents differ: $1 vs $2"; }
assert_no_forbidden() {
  if [[ -s $FORBIDDEN_LOG ]]; then
    fail_test "forbidden tool was invoked: $(tr '\n' ';' < "$FORBIDDEN_LOG")"
  fi
}
assert_spy_count() {
  local tool=$1 want=$2 count
  count=$(grep -c "^tool=$tool\$" "$SPY_LOG" || true)
  assert_eq "$count" "$want" "spy invocation count for $tool"
}
assert_no_voicego_tree() {
  local root
  for root in "$XDG_CONFIG_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME" "$XDG_CACHE_HOME"; do
    assert_not_exists "$root/voicego"
  done
}

run_install_ok() {
  local label=$1
  shift
  local out="$CASE_DIR/${label}.out" err="$CASE_DIR/${label}.err"
  if ! "$INSTALLER" "$@" >"$out" 2>"$err"; then
    printf -- '--- installer stderr ---\n' >&2
    cat -- "$err" >&2
    printf -- '--- installer stdout ---\n' >&2
    cat -- "$out" >&2
    fail_test "$label: installer failed unexpectedly"
  fi
  LAST_OUT=$(cat -- "$out")
  LAST_ERR=$(cat -- "$err")
}

run_install_fail() {
  local label=$1
  shift
  local out="$CASE_DIR/${label}.out" err="$CASE_DIR/${label}.err"
  local rc=0
  "$INSTALLER" "$@" >"$out" 2>"$err" || rc=$?
  if [[ $rc -eq 0 ]]; then
    printf -- '--- installer stdout ---\n' >&2
    cat -- "$out" >&2
    fail_test "$label: installer succeeded unexpectedly"
  fi
  LAST_RC=$rc
  LAST_OUT=$(cat -- "$out")
  LAST_ERR=$(cat -- "$err")
}

run_install_cmd_fail() {
  local label=$1
  shift
  local out="$CASE_DIR/${label}.out" err="$CASE_DIR/${label}.err"
  local rc=0
  "$@" >"$out" 2>"$err" || rc=$?
  if [[ $rc -eq 0 ]]; then
    printf -- '--- command stdout ---\n' >&2
    cat -- "$out" >&2
    fail_test "$label: command succeeded unexpectedly"
  fi
  LAST_RC=$rc
  LAST_OUT=$(cat -- "$out")
  LAST_ERR=$(cat -- "$err")
}

new_case() {
  local name=$1
  CASE_DIR="$SCRATCH/cases/$name"
  [[ ! -e $CASE_DIR ]] || fail_test "duplicate case name $name"
  mkdir -p -- "$CASE_DIR/home" "$CASE_DIR/bin" "$CASE_DIR/.tmp"
  chmod 0755 -- "$CASE_DIR"
  export HOME="$CASE_DIR/home"
  export XDG_CONFIG_HOME="$CASE_DIR/xdg-config"
  export XDG_DATA_HOME="$CASE_DIR/xdg-data"
  export XDG_CACHE_HOME="$CASE_DIR/xdg-cache"
  export XDG_STATE_HOME="$CASE_DIR/xdg-state"
  export TMPDIR="$CASE_DIR/.tmp"
  export PATH="$CASE_DIR/bin:/usr/bin:/bin"
  export SPY_LOG="$CASE_DIR/spy.log"
  export FORBIDDEN_LOG="$CASE_DIR/forbidden.log"
  export STUB_LOG="$CASE_DIR/stub-build.log"
  : > "$SPY_LOG"
  : > "$FORBIDDEN_LOG"
  : > "$STUB_LOG"
  unset LD_LIBRARY_PATH SPY_VOICEGOD_FAIL SPY_PLUGIN_FAIL STUB_FAIL STUB_BUNDLE || true

  cat > "$CASE_DIR/bin/voicegod" <<'EOF'
#!/bin/bash
set -euo pipefail
{
  printf 'tool=voicegod\n'
  for arg in "$@"; do printf 'arg=%s\n' "$arg"; done
} >> "${SPY_LOG:?}"
if [[ ${SPY_VOICEGOD_FAIL:-0} != 0 ]]; then
  printf 'spy voicegod: rejected candidate config\n' >&2
  exit "${SPY_VOICEGOD_FAIL}"
fi
exit 0
EOF
  cat > "$CASE_DIR/bin/voicego-plugin" <<'EOF'
#!/bin/bash
set -euo pipefail
{
  printf 'tool=voicego-plugin\n'
  for arg in "$@"; do printf 'arg=%s\n' "$arg"; done
  printf 'env_VOICEGO_PLUGIN_CONFIG=%s\n' "${VOICEGO_PLUGIN_CONFIG:-}"
} >> "${SPY_LOG:?}"
if [[ ${SPY_PLUGIN_FAIL:-0} != 0 ]]; then
  printf 'spy voicego-plugin: check failed\n' >&2
  exit "${SPY_PLUGIN_FAIL}"
fi
exit 0
EOF
  local name_tool
  for name_tool in sudo systemctl service curl wget git spd-say pactl pw-cli pipewire pulseaudio; do
    cat > "$CASE_DIR/bin/$name_tool" <<'EOF'
#!/bin/bash
printf 'tool=%s args=%s\n' "${0##*/}" "$*" >> "${FORBIDDEN_LOG:?}"
exit 90
EOF
    chmod 0755 -- "$CASE_DIR/bin/$name_tool"
  done
  chmod 0755 -- "$CASE_DIR/bin/voicegod" "$CASE_DIR/bin/voicego-plugin"
}

add_forbidden_go_spy() {
  cat > "$CASE_DIR/bin/go" <<'EOF'
#!/bin/bash
printf 'tool=go args=%s\n' "$*" >> "${FORBIDDEN_LOG:?}"
exit 91
EOF
  chmod 0755 -- "$CASE_DIR/bin/go"
}

allow_real_git() {
  # The real bundle builder records source.revision via a read-only local
  # `git rev-parse` when present; replace the forbidden-tool spy only in
  # tests that exercise build_bundle.py.
  local real_git
  real_git=$(PATH=/usr/bin:/bin command -v git 2>/dev/null || true)
  [[ -n $real_git ]] || fail_test "real git is required for actual source build metadata"
  cat > "$CASE_DIR/bin/git" <<EOF
#!/bin/sh
exec "$real_git" "\$@"
EOF
  chmod 0755 -- "$CASE_DIR/bin/git"
}

write_seed() {
  local file=$1
  cat > "$file" <<'EOF'
# scratch voicego config for installer contract tests
socket = "/var/tmp/voicego-test-fixture/contract.sock"

[logging]
level = "info"
EOF
}

write_manifest() {
  local dir=$1 engine=$2
  python3 - "$dir" "$engine" <<'PY'
import hashlib
import json
import os
import stat
import sys
from pathlib import Path

root = Path(sys.argv[1])
engine = sys.argv[2]
files = {}
for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
    dirnames.sort()
    for name in sorted(filenames):
        p = Path(dirpath) / name
        rel = p.relative_to(root).as_posix()
        if rel in ("plugin.json", "plugin.json.sig"):
            continue
        if p.is_symlink() or not p.is_file():
            continue
        digest = hashlib.sha256(p.read_bytes()).hexdigest()
        files[rel] = {
            "sha256": digest,
            "size": p.stat().st_size,
            "mode": f"{stat.S_IMODE(p.stat().st_mode):04o}",
        }
manifest = {
    "schema_version": 2,
    "engine": engine,
    "plugin_version": "1.1.0",
    "display_name": "Classic espeak",
    "description": "Contract-test fixture espeak bundle.",
    "source": {"url": "https://example.invalid/voicego"},
    "engine_defaults": {"load": "eager", "config_template": "espeak.example.toml"},
    "compatibility": {
        "engine_protocol": {"major": 1, "min_minor": 0},
        "min_voicego": "2.8.0",
    },
    "files": dict(sorted(files.items())),
    "runtime_config": {"additional_keys": False, "fields": []},
    "assets": {"contract_version": 1, "kinds": {}},
}
path = root / "plugin.json"
path.write_text(json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8")
os.chmod(path, 0o644)
PY
}

manifest_python() {
  local manifest=$1 code=$2
  python3 - "$manifest" "$code" <<'PY'
import json
import os
import sys

path, code = sys.argv[1:3]
with open(path, encoding="utf-8") as fh:
    doc = json.load(fh)
ns = {"doc": doc}
exec(code, ns)
with open(path, "w", encoding="utf-8") as fh:
    json.dump(ns["doc"], fh, indent=2, sort_keys=True)
    fh.write("\n")
os.chmod(path, 0o644)
PY
}

prepare_fixture() {
  local fdir="$SCRATCH/fixtures/$ENGINE"
  mkdir -p -- "$fdir/lib"
  cat > "$fdir/lib.c" <<'EOF'
int espeak_contract_marker(void) { return 7; }
EOF
  cc -shared -fPIC -Wl,-soname,libespeak.so.1 -o "$fdir/lib/libespeak.so.1" "$fdir/lib.c"
  ln -s libespeak.so.1 "$fdir/lib/libespeak.so"
  cat > "$fdir/plugin.c" <<'EOF'
extern int espeak_contract_marker(void);
int main(void) { return espeak_contract_marker() == 7 ? 0 : 1; }
EOF
  cc -o "$fdir/plugin" "$fdir/plugin.c" -L"$fdir/lib" -lespeak \
    -Wl,--enable-new-dtags -Wl,-rpath,'$ORIGIN/lib:$ORIGIN'
  chmod 0755 -- "$fdir/plugin"
  # Same plugin without RUNPATH plus an extra dependency available only through
  # LD_LIBRARY_PATH; the installer preflight must ignore LD_LIBRARY_PATH
  # (matching the systemd runtime).
  cat > "$fdir/extra.c" <<'EOF'
int espeak_contract_extra(void) { return 5; }
EOF
  cc -shared -fPIC -Wl,-soname,libespeak_contract_extra.so \
    -o "$fdir/lib/libespeak_contract_extra.so" "$fdir/extra.c"
  cc -o "$fdir/plugin_no_rpath" "$fdir/plugin.c" -L"$fdir/lib" \
    -Wl,--no-as-needed -lespeak_contract_extra -lespeak -Wl,--enable-new-dtags
  chmod 0755 -- "$fdir/plugin_no_rpath"
  printf 'fixture classic espeak plugin\n' > "$fdir/note.txt"
}

make_bundle() {
  local dir=$1
  rm -rf -- "$dir"
  mkdir -p -- "$dir"
  chmod 0755 -- "$dir"
  mkdir -p -- "$dir/lib"
  chmod 0755 -- "$dir/lib"
  install -m 0755 -- "$SCRATCH/fixtures/$ENGINE/plugin" "$dir/$PLUGIN"
  install -m 0644 -- "$SCRATCH/fixtures/$ENGINE/lib/libespeak.so.1" "$dir/lib/libespeak.so.1"
  install -m 0644 -- "$EXAMPLE" "$dir/espeak.example.toml"
  printf 'GNU GPL fixture license text\n' > "$dir/espeak-LICENSE.txt"
  chmod 0644 -- "$dir/espeak-LICENSE.txt"
  write_manifest "$dir" "$ENGINE"
}

make_data() {
  local dir=$1
  rm -rf -- "$dir"
  mkdir -p -- "$dir/espeak-data/voices/!v"
  printf 'name m1\n' > "$dir/espeak-data/voices/!v/m1"
  printf 'name en\n' > "$dir/espeak-data/voices/en"
  # Debian/Ubuntu ship phondata as a regular file, not a directory.
  printf 'phondata fixture\n' > "$dir/espeak-data/phondata"
  chmod 0755 -- "$dir" "$dir/espeak-data" "$dir/espeak-data/voices" \
    "$dir/espeak-data/voices/!v"
  chmod 0644 -- "$dir/espeak-data/voices/!v/m1" "$dir/espeak-data/voices/en" \
    "$dir/espeak-data/phondata"
}

parse_toml() {
  local file=$1 code=$2
  python3 - "$file" "$code" <<'PY'
import sys
import tomllib

path, code = sys.argv[1:3]
with open(path, "rb") as fh:
    doc = tomllib.load(fh)
ns = {"doc": doc}
exec(code, ns)
PY
}

resolve_go_bin() {
  local candidate
  for candidate in "${GO_OVERRIDE:-}" "$REPO_ROOT/.toolchain/go/bin/go" /usr/lib/go-1.24/bin/go "$(command -v go 2>/dev/null || true)"; do
    [[ -n $candidate && -x $candidate ]] || continue
    if env -u GOROOT -u GOTOOLCHAIN "$candidate" version >/dev/null 2>&1; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  return 1
}
GO_BIN=$(resolve_go_bin || true)

install_go_wrapper() {
  local bin=$CASE_DIR/bin/go
  [[ -n $GO_BIN ]] || fail_test "no working go binary"
  cat > "$bin" <<EOF
#!/bin/bash
set -euo pipefail
unset GOROOT GOTOOLCHAIN
if [[ -z \${GOPATH:-} && -d "$REPO_ROOT/.toolchain/gopath" ]]; then export GOPATH="$REPO_ROOT/.toolchain/gopath"; fi
if [[ -z \${GOCACHE:-} && -d "$REPO_ROOT/.toolchain/gocache" ]]; then export GOCACHE="$REPO_ROOT/.toolchain/gocache"; fi
exec "$GO_BIN" "\$@"
EOF
  chmod 0755 -- "$bin"
}

install_fake_builder_repo() {
  local repo=$1 bundle=$2
  mkdir -p -- "$repo/cmd/$PLUGIN"
  printf 'module voicego\n\ngo 1.24\n' > "$repo/go.mod"
  cp -- "$EXAMPLE" "$repo/cmd/$PLUGIN/espeak.example.toml"
  cat > "$repo/cmd/$PLUGIN/build_bundle.py" <<'PY'
#!/usr/bin/env python3
import json
import os
import pathlib
import shutil
import sys

args = sys.argv[1:]
out = None
for idx, arg in enumerate(args):
    if arg == "--out" and idx + 1 < len(args):
        out = args[idx + 1]
log = os.environ.get("STUB_LOG", "")
if log:
    pathlib.Path(log).write_text(json.dumps(args) + "\n", encoding="utf-8")
if os.environ.get("STUB_FAIL") == "1":
    print("stub builder: forced failure", file=sys.stderr)
    raise SystemExit(1)
if not out:
    print("stub builder: missing --out", file=sys.stderr)
    raise SystemExit(2)
target = pathlib.Path(out)
if target.exists():
    shutil.rmtree(target)
shutil.copytree(os.environ["STUB_BUNDLE"], target)
print(f"stub builder wrote {target}")
PY
  chmod 0755 -- "$repo/cmd/$PLUGIN/build_bundle.py"
}

# ---------------------------------------------------------------------------

test_cli_guards_and_usage() {
  new_case cli_guards
  local bundle data seed
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  bundle="$CASE_DIR/bundle"
  data="$CASE_DIR/data"
  seed="$CASE_DIR/seed.toml"

  run_install_ok help --help
  assert_contains "$LAST_OUT" "Usage: install-linux.sh" "help usage"
  assert_contains "$LAST_OUT" "--bundle DIR" "help bundle option"
  assert_no_voicego_tree

  run_install_fail unknown_option --definitely-not-an-option
  assert_eq "$LAST_RC" 2 "unknown option exit"
  assert_contains "$LAST_ERR" "unknown option" "unknown option message"

  run_install_fail missing_value --bundle
  assert_eq "$LAST_RC" 2 "missing value exit"
  assert_contains "$LAST_ERR" "--bundle requires a value" "missing value message"

  run_install_fail unexpected_arg extra-positional
  assert_eq "$LAST_RC" 2 "unexpected argument exit"

  run_install_fail bundle_with_repo --bundle "$bundle" --voicego-repo "$REPO_ROOT"
  assert_eq "$LAST_RC" 2 "bundle+repo conflict exit"
  assert_contains "$LAST_ERR" "--voicego-repo cannot be used with --bundle" "bundle repo conflict"

  run_install_fail bundle_with_build_only --bundle "$bundle" --build-only
  assert_eq "$LAST_RC" 2 "bundle+build-only exit"

  run_install_fail bundle_with_out --bundle "$bundle" --out "$CASE_DIR/out"
  assert_eq "$LAST_RC" 2 "bundle+out exit"

  run_install_fail bundle_with_build_opt --bundle "$bundle" --espeak-root "$CASE_DIR/root"
  assert_eq "$LAST_RC" 2 "bundle+build-option exit"
  assert_contains "$LAST_ERR" "classic espeak build options cannot be used with --bundle" "build option conflict"

  run_install_fail out_without_build_only --bundle "$bundle" --out "$CASE_DIR/out"
  assert_eq "$LAST_RC" 2 "out without build-only exit"
  run_install_fail out_only --out "$CASE_DIR/out" --dry-run
  assert_eq "$LAST_RC" 2 "out only exit"

  run_install_fail build_only_runtime_opt --build-only --data-path "$CASE_DIR/data"
  assert_eq "$LAST_RC" 2 "build-only+runtime option exit"
  assert_contains "$LAST_ERR" "runtime/config options cannot be used with --build-only" "build-only runtime conflict"

  run_install_fail build_only_seed --build-only --from-config "$seed"
  assert_eq "$LAST_RC" 2 "build-only+from-config exit"

  run_install_fail unknown_validation_bin --bundle "$bundle" --voicegod "$CASE_DIR/no-such-voicegod"
  assert_contains "$LAST_ERR" "not an executable file" "invalid voicegod path"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_home_validation_and_xdg_fallback() {
  new_case home_validation
  local seed data bundle
  write_seed "$CASE_DIR/seed.toml"
  make_data "$CASE_DIR/data"
  make_bundle "$CASE_DIR/bundle"
  seed="$CASE_DIR/seed.toml"
  data="$CASE_DIR/data"
  bundle="$CASE_DIR/bundle"

  run_install_cmd_fail no_home env -u HOME "$INSTALLER" --bundle "$bundle" --dry-run
  assert_contains "$LAST_ERR" "HOME must be set" "HOME unset"

  run_install_cmd_fail relative_home env HOME=relative/path "$INSTALLER" --bundle "$bundle" --dry-run
  assert_contains "$LAST_ERR" "HOME must be an absolute path" "HOME relative"

  run_install_cmd_fail root_home env HOME=/ "$INSTALLER" --bundle "$bundle" --dry-run
  assert_contains "$LAST_ERR" "HOME must be an absolute path" "HOME root"

  run_install_cmd_fail missing_home env HOME="$CASE_DIR/no-such-home" "$INSTALLER" --bundle "$bundle" --dry-run
  assert_contains "$LAST_ERR" "HOME directory does not exist" "HOME missing"

  export XDG_CONFIG_HOME=relative/config
  export XDG_DATA_HOME=/
  export XDG_STATE_HOME="$CASE_DIR/xdg-state-ok"
  export XDG_CACHE_HOME="$CASE_DIR/xdg-cache-ok"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_ok fallback --bundle "$bundle" --data-path "$data" --from-config "$seed" \
    --default-voice default --default-language en
  assert_contains "$LAST_ERR" "ignoring non-absolute or root XDG_CONFIG_HOME" "XDG config warning"
  assert_contains "$LAST_ERR" "ignoring non-absolute or root XDG_DATA_HOME" "XDG data warning"
  assert_file "$HOME/.config/voicego/engines/espeak.toml"
  assert_file "$HOME/.local/share/voicego/plugins/espeak/$PLUGIN"
  assert_symlink "$HOME/.local/share/voicego/plugins/$PLUGIN" "espeak/$PLUGIN"
  assert_file "$HOME/.local/share/voicego/plugins/espeak/lib/libespeak.so.1"
  assert_no_forbidden
}

test_bundle_verification_matrix() {
  new_case bundle_matrix
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local base="$CASE_DIR/base" bad
  make_bundle "$base"
  local data="$CASE_DIR/data" seed="$CASE_DIR/seed.toml"

  check_bad() {
    local name=$1 needle=$2
    local dir="$CASE_DIR/bad-$name"
    run_install_fail "bad-$name" --bundle "$dir" --data-path "$data" --from-config "$seed" --dry-run
    assert_contains "$LAST_ERR" "$needle" "bundle error for $name"
    assert_no_voicego_tree
  }
  copy_bad() {
    local name=$1
    bad="$CASE_DIR/bad-$name"
    cp -a -- "$base" "$bad"
    chmod -R u+w -- "$bad"
  }

  copy_bad missing_manifest; rm -f "$bad/plugin.json"; check_bad missing_manifest "missing plugin.json"
  copy_bad short_manifest; printf '{}' > "$bad/plugin.json"; chmod 0644 "$bad/plugin.json"; check_bad short_manifest "plugin.json is too short"
  copy_bad invalid_json; printf '{"schema_version": oops}\n' > "$bad/plugin.json"; chmod 0644 "$bad/plugin.json"; check_bad invalid_json "invalid plugin.json"
  copy_bad manifest_mode; chmod 0600 "$bad/plugin.json"; check_bad manifest_mode "plugin.json mode must be 0644"
  copy_bad schema; manifest_python "$bad/plugin.json" 'doc["schema_version"] = 1'; check_bad schema "unexpected manifest schema_version"
  copy_bad engine; manifest_python "$bad/plugin.json" 'doc["engine"] = "piper"'; check_bad engine "manifest engine is not espeak"
  copy_bad files_type; manifest_python "$bad/plugin.json" 'doc["files"] = []'; check_bad files_type "plugin.json must contain a files mapping"
  copy_bad files_empty; manifest_python "$bad/plugin.json" 'doc["files"] = {}'; check_bad files_empty "plugin.json must contain a files mapping"
  copy_bad traversal; manifest_python "$bad/plugin.json" 'doc["files"]["../escape"] = {"sha256": "0"*64, "size": 1, "mode": "0644"}'; check_bad traversal "unsafe path in manifest"
  copy_bad absolute; manifest_python "$bad/plugin.json" 'doc["files"]["/tmp/escape"] = {"sha256": "0"*64, "size": 1, "mode": "0644"}'; check_bad absolute "unsafe path in manifest"
  copy_bad self; manifest_python "$bad/plugin.json" 'doc["files"]["plugin.json"] = {"sha256": "0"*64, "size": 1, "mode": "0644"}'; check_bad self "must not list itself"
  copy_bad listed_signature; manifest_python "$bad/plugin.json" 'doc["files"]["plugin.json.sig"] = {"sha256": "0"*64, "size": 1, "mode": "0644"}'; check_bad listed_signature "plugin.json.sig must not be listed"
  copy_bad bad_sha; manifest_python "$bad/plugin.json" 'doc["files"]["espeak.example.toml"]["sha256"] = "0"*64'; check_bad bad_sha "sha256 mismatch"
  copy_bad bad_mode; manifest_python "$bad/plugin.json" 'doc["files"]["espeak.example.toml"]["mode"] = "0755"'; check_bad bad_mode "mode mismatch"
  copy_bad bad_digest_format; manifest_python "$bad/plugin.json" 'doc["files"]["espeak.example.toml"]["sha256"] = "XYZ"'; check_bad bad_digest_format "invalid sha256"
  copy_bad missing_mode; manifest_python "$bad/plugin.json" 'del doc["files"]["espeak.example.toml"]["mode"]'; check_bad missing_mode "missing mode"
  copy_bad missing_size; manifest_python "$bad/plugin.json" 'del doc["files"]["espeak.example.toml"]["size"]'; check_bad missing_size "missing size"
  copy_bad bad_size; manifest_python "$bad/plugin.json" 'doc["files"]["espeak.example.toml"]["size"] = -1'; check_bad bad_size "invalid size"
  copy_bad size_mismatch; manifest_python "$bad/plugin.json" 'doc["files"]["espeak.example.toml"]["size"] += 1'; check_bad size_mismatch "size mismatch"
  copy_bad signature_mode; printf 'signature fixture\n' > "$bad/plugin.json.sig"; chmod 0600 "$bad/plugin.json.sig"; check_bad signature_mode "plugin.json.sig mode must be 0644"
  copy_bad signature_symlink; ln -s "$base/plugin.json" "$bad/plugin.json.sig"; check_bad signature_symlink "plugin.json.sig is not a regular file"

  copy_bad root_writable; chmod 0775 "$bad"; check_bad root_writable "bundle directory is group/world writable"
  copy_bad dir_writable; mkdir -p "$bad/sub"; chmod 0775 "$bad/sub"; check_bad dir_writable "bundle directory is group/world writable: sub"
  copy_bad file_writable; chmod 0664 "$bad/espeak.example.toml"; check_bad file_writable "group/world writable"
  copy_bad extra_file; printf 'extra\n' > "$bad/extra.txt"; chmod 0644 "$bad/extra.txt"; check_bad extra_file "file not listed in plugin.json"
  copy_bad missing_file; rm -f "$bad/espeak.example.toml"; check_bad missing_file "missing file listed in plugin.json"
  copy_bad fifo; mkfifo "$bad/pipe"; check_bad fifo "non-regular file"
  copy_bad symlink_file; ln -sf "$base/espeak.example.toml" "$bad/espeak.example.toml"; check_bad symlink_file "symlink not allowed in bundle"
  copy_bad symlink_dir; ln -s "$base" "$bad/linkdir"; check_bad symlink_dir "symlink not allowed in bundle"
  copy_bad non_exec; chmod 0644 "$bad/$PLUGIN"; manifest_python "$bad/plugin.json" 'doc["files"]["voicego-engine-espeak"]["mode"] = "0644"'; check_bad non_exec "must be executable"
  copy_bad empty_plugin; : > "$bad/$PLUGIN"; chmod 0755 "$bad/$PLUGIN"; write_manifest "$bad" "$ENGINE"; check_bad empty_plugin "required bundle file is empty"

  copy_bad no_required_plugin; rm -f "$bad/$PLUGIN"; manifest_python "$bad/plugin.json" 'del doc["files"]["voicego-engine-espeak"]'; check_bad no_required_plugin "required bundle file missing"
  copy_bad no_required_example; rm -f "$bad/espeak.example.toml"; manifest_python "$bad/plugin.json" 'del doc["files"]["espeak.example.toml"]'; check_bad no_required_example "required bundle file missing"
  copy_bad no_required_lib; rm -f "$bad/lib/libespeak.so.1"; manifest_python "$bad/plugin.json" 'del doc["files"]["lib/libespeak.so.1"]'; check_bad no_required_lib "required bundle file missing"
  copy_bad empty_lib; : > "$bad/lib/libespeak.so.1"; write_manifest "$bad" "$ENGINE"; check_bad empty_lib "required bundle file is empty"
  copy_bad no_license; rm -f "$bad/espeak-LICENSE.txt"; manifest_python "$bad/plugin.json" 'del doc["files"]["espeak-LICENSE.txt"]'; check_bad no_license "contains no *-LICENSE.txt"
  copy_bad empty_license; : > "$bad/espeak-LICENSE.txt"; write_manifest "$bad" "$ENGINE"; check_bad empty_license "required bundle file is empty"

  # A bundle directory that is itself a symlink must be rejected.
  ln -s "$base" "$CASE_DIR/bad-link-bundle"
  run_install_fail bad-link-bundle --bundle "$CASE_DIR/bad-link-bundle" --data-path "$data" --from-config "$seed" --dry-run
  assert_contains "$LAST_ERR" "bundle is not a directory" "symlink bundle root"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_runtime_deps_and_data_diagnostics() {
  new_case runtime_deps
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local bundle="$CASE_DIR/bundle" data="$CASE_DIR/data" seed="$CASE_DIR/seed.toml"

  # The fixture plugin resolves libespeak.so.1 through its own RUNPATH, so
  # the bundle installs without LD_LIBRARY_PATH.
  unset LD_LIBRARY_PATH || true
  run_install_ok with_rpath --bundle "$bundle" --data-path "$data" --from-config "$seed" \
    --default-voice default --default-language en
  local plugins_dir="$XDG_DATA_HOME/voicego/plugins"
  assert_file "$plugins_dir/espeak/$PLUGIN"
  assert_symlink "$plugins_dir/$PLUGIN" "espeak/$PLUGIN"
  assert_file "$plugins_dir/espeak/lib/libespeak.so.1"
  assert_mode "$plugins_dir/espeak/lib/libespeak.so.1" 644
  local installed_ldd
  installed_ldd=$(env -u LD_LIBRARY_PATH ldd -- "$plugins_dir/espeak/$PLUGIN" 2>&1) || true
  assert_contains "$installed_ldd" "libespeak.so.1 => $plugins_dir/espeak/lib/libespeak.so.1" "installed plugin resolves bundled lib"

  # A plugin without RUNPATH must NOT be accepted via LD_LIBRARY_PATH: the
  # preflight is isolated like the systemd user service and reports missing libs.
  new_case missing_lib
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  install -m 0755 -- "$SCRATCH/fixtures/$ENGINE/plugin_no_rpath" "$CASE_DIR/bundle/$PLUGIN"
  write_manifest "$CASE_DIR/bundle" "$ENGINE"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_fail missing_lib --bundle "$CASE_DIR/bundle" \
    --data-path "$CASE_DIR/data" --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "classic espeak runtime dependencies are missing" "missing lib failure"
  assert_contains "$LAST_ERR" "schema-2 bundle supplies lib/libespeak.so.1" "bundled library hint"
  assert_not_contains "$LAST_ERR" "libespeak1" "no stale system libespeak1 package claim"
  assert_not_contains "$LAST_ERR" "apt-get download" "no misleading rootless library remediation"
  assert_contains "$LAST_ERR" "private lib/" "private library directory hint"
  assert_contains "$LAST_ERR" "without" "systemd runtime hint"
  assert_contains "$LAST_ERR" "LD_LIBRARY_PATH" "LD_LIBRARY_PATH isolation hint"
  assert_no_voicego_tree

  # A non-dynamic plugin fails ldd with actionable remediation.
  new_case non_dynamic_plugin
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  make_bundle "$CASE_DIR/bundle"
  printf '#!/bin/sh\nexit 0\n' > "$CASE_DIR/bundle/$PLUGIN"
  chmod 0755 -- "$CASE_DIR/bundle/$PLUGIN"
  write_manifest "$CASE_DIR/bundle" "$ENGINE"
  run_install_fail non_dynamic --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "ldd cannot inspect the classic espeak plugin binary" "ldd failure remediation"
  assert_contains "$LAST_ERR" "Classic espeak runtime libraries are not resolvable" "ldd remediation guidance"
  assert_no_voicego_tree

  # Missing data path is preflighted with package instructions.
  new_case missing_data
  make_bundle "$CASE_DIR/bundle"
  write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_fail missing_data --bundle "$CASE_DIR/bundle" \
    --data-path "$CASE_DIR/no-such-data" --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "--data-path is not a directory" "data remediation"
  assert_contains "$LAST_ERR" "Classic espeak data was not found or is incomplete" "data remediation guidance"
  assert_contains "$LAST_ERR" "espeak-data" "data package hint"
  assert_contains "$LAST_ERR" "schema-2 bundle already supplies" "data-only remediation matches bundled runtime"
  assert_not_contains "$LAST_ERR" "libespeak1" "no stale libespeak1 claim in data remediation"
  assert_no_voicego_tree

  # Incomplete data directory: missing phondata, empty phondata file, and
  # empty voices.
  mkdir -p "$CASE_DIR/incomplete/espeak-data/voices"
  printf 'name en\n' > "$CASE_DIR/incomplete/espeak-data/voices/en"
  run_install_fail incomplete_data --bundle "$CASE_DIR/bundle" \
    --data-path "$CASE_DIR/incomplete" --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "classic espeak data directory is incomplete" "incomplete data"
  mkdir -p "$CASE_DIR/empty-phondata/espeak-data/voices"
  printf 'name en\n' > "$CASE_DIR/empty-phondata/espeak-data/voices/en"
  : > "$CASE_DIR/empty-phondata/espeak-data/phondata"
  run_install_fail empty_phondata --bundle "$CASE_DIR/bundle" \
    --data-path "$CASE_DIR/empty-phondata" --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "classic espeak data directory is incomplete" "empty phondata"
  mkdir -p "$CASE_DIR/empty-voices/espeak-data/voices"
  printf 'phondata fixture\n' > "$CASE_DIR/empty-voices/espeak-data/phondata"
  run_install_fail empty_voices --bundle "$CASE_DIR/bundle" \
    --data-path "$CASE_DIR/empty-voices" --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "no classic espeak voice data found" "empty voices"
  assert_no_voicego_tree

  # Real Debian layout: nonempty regular-file phondata directly under
  # espeak-data (regression for the former directory-only predicate).
  new_case real_phondata_file
  make_bundle "$CASE_DIR/bundle"
  mkdir -p "$CASE_DIR/data/espeak-data/voices"
  printf 'name en\n' > "$CASE_DIR/data/espeak-data/voices/en"
  printf 'phondata fixture\n' > "$CASE_DIR/data/espeak-data/phondata"
  write_seed "$CASE_DIR/seed.toml"
  unset LD_LIBRARY_PATH || true
  run_install_ok real_layout --bundle "$CASE_DIR/bundle" \
    --data-path "$CASE_DIR/data" --from-config "$CASE_DIR/seed.toml" \
    --default-voice default --default-language en
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "espeak/$PLUGIN"
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/espeak.toml" '
assert doc["voice_data_path"] == "'"$CASE_DIR/data"'", doc
assert doc["default_voice"] == "default", doc
assert doc["default_language"] == "en", doc
'
  assert_no_forbidden
}

test_data_path_and_defaults() {
  new_case data_path_and_defaults
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local bundle="$CASE_DIR/bundle" data="$CASE_DIR/data" seed="$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"

  # Passing espeak-data itself (not its parent) gets an actionable error.
  run_install_fail data_path_itself --bundle "$bundle" --data-path "$data/espeak-data" \
    --from-config "$seed"
  assert_contains "$LAST_ERR" "looks like the espeak-data directory itself" "espeak-data dir hint"
  assert_no_voicego_tree

  # Defaults are default/en.
  run_install_ok defaults --bundle "$bundle" --data-path "$data" --from-config "$seed"
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/espeak.toml" '
assert doc["voice_data_path"] == "'"$data"'", doc
assert doc["default_voice"] == "default", doc
assert doc["default_language"] == "en", doc
assert doc["punctuation"] in doc and doc["capitals"] in doc, doc
'

  # Explicit voice/language options are written verbatim.
  new_case explicit_defaults
  make_bundle "$CASE_DIR/bundle"; make_data "$CASE_DIR/data"; write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_ok explicit --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en-us --default-language en-us
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/espeak.toml" '
assert doc["default_voice"] == "en-us", doc
assert doc["default_language"] == "en-us", doc
'

  # Control characters in new default options are rejected before writing.
  new_case invalid_default_values
  make_bundle "$CASE_DIR/bundle"; make_data "$CASE_DIR/data"; write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_fail bad_voice --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice $'bad\tvoice'
  assert_contains "$LAST_ERR" "default_voice must be a non-empty single-line string" "control char voice"
  assert_no_voicego_tree
  run_install_fail bad_lang --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-language $'en\nus'
  assert_contains "$LAST_ERR" "default_language must be a non-empty single-line string" "control char language"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_fresh_install_seed_backup_idempotent() {
  new_case fresh
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local bundle="$CASE_DIR/bundle" data="$CASE_DIR/data" seed="$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"

  run_install_ok fresh --bundle "$bundle" --data-path "$data" --from-config "$seed" \
    --default-voice default --default-language en
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_root="$XDG_DATA_HOME/voicego/plugins"
  local plugin_dir="$plugin_root/espeak"
  local plugin_file="$plugin_dir/$PLUGIN"
  local plugin_link="$plugin_root/$PLUGIN"
  local plugin_lib_dir="$plugin_dir/lib"
  local license_file="$XDG_DATA_HOME/voicego/espeak/espeak-LICENSE.txt"
  assert_file "$plugin_file"; assert_mode "$plugin_file" 755
  assert_symlink "$plugin_link" "espeak/$PLUGIN"
  assert_file "$plugin_lib_dir/libespeak.so.1"; assert_mode "$plugin_lib_dir/libespeak.so.1" 644
  assert_eq "$(sha256sum "$plugin_lib_dir/libespeak.so.1" | cut -d' ' -f1)" "$(sha256sum "$SCRATCH/fixtures/$ENGINE/lib/libespeak.so.1" | cut -d' ' -f1)" "installed bundled library bytes"
  assert_file "$license_file"; assert_mode "$license_file" 644
  assert_file "$engine_conf"; assert_mode "$engine_conf" 644
  assert_file "$root_conf"; assert_mode "$root_conf" 644
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$(sha256sum "$SCRATCH/fixtures/$ENGINE/plugin" | cut -d' ' -f1)" "installed plugin bytes"
  grep -q 'GNU GPL fixture license text' "$license_file" || fail_test "license bytes not installed"
  grep -q '\[logging\]' "$root_conf" || fail_test "seed content missing from root config"

  parse_toml "$engine_conf" '
assert doc["voice_data_path"] == "'"$data"'", doc
assert doc["default_voice"] == "default", doc
assert doc["default_language"] == "en", doc
assert "punctuation" in doc and "capitals" in doc, doc
'
  parse_toml "$root_conf" '
engines = doc["engines"]["engine"]
matching = [e for e in engines if isinstance(e, dict) and e.get("name") == "espeak"]
assert len(matching) == 1, engines
entry = matching[0]
assert entry["enabled"] is True, entry
assert entry["load"] == "eager", entry
assert entry["validate"] == "warn", entry
assert entry["config"] == "'"$engine_conf"'", entry
'

  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_contains "$(cat "$SPY_LOG")" "env_VOICEGO_PLUGIN_CONFIG=$engine_conf" "plugin config env"
  assert_contains "$(cat "$SPY_LOG")" "arg=check" "plugin check command"
  assert_contains "$(cat "$SPY_LOG")" "arg=$plugin_file" "plugin check path"
  assert_contains "$(cat "$SPY_LOG")" "arg=--config" "plugin check config flag"
  assert_contains "$(cat "$SPY_LOG")" "arg=$engine_conf" "plugin check config path"
  assert_contains "$(cat "$SPY_LOG")" "arg=-lint" "lint invocation"

  ldd_out=$(env -u LD_LIBRARY_PATH ldd -- "$plugin_file" 2>&1)
  assert_contains "$ldd_out" "libespeak.so.1 => $plugin_lib_dir/libespeak.so.1" "installed plugin ldd resolves private bundled lib"

  local backups_dir="$XDG_STATE_HOME/voicego/backups"
  assert_dir "$backups_dir"
  local backup_count
  backup_count=$(find "$backups_dir" -mindepth 1 -maxdepth 1 -type d | wc -l)
  assert_eq "$backup_count" 1 "backup directory count"
  local backup_dir
  backup_dir=$(find "$backups_dir" -mindepth 1 -maxdepth 1 -type d | head -1)
  assert_mode "$backup_dir" 700
  assert_file "$backup_dir/manifest.tsv"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "$engine_conf" "backup manifest engine config"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "$root_conf" "backup manifest root config"
  assert_contains "$LAST_OUT" "Backup: $backup_dir" "backup reported"

  # Idempotent second run: no new backup, no config churn, stanza stays unique.
  local root_before engine_before plugin_before
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  plugin_before=$(sha256sum "$plugin_file" | cut -d' ' -f1)
  : > "$SPY_LOG"
  run_install_ok second --bundle "$bundle" --data-path "$data" --from-config "$seed" \
    --default-voice default --default-language en
  assert_contains "$LAST_ERR" "engine config already exists; leaving byte-for-byte untouched" "existing engine warning"
  assert_contains "$LAST_ERR" "existing user config" "existing root warning"
  assert_contains "$LAST_OUT" "unchanged: $plugin_file" "plugin unchanged"
  assert_contains "$LAST_OUT" "unchanged: $plugin_link" "activation symlink unchanged"
  assert_contains "$LAST_OUT" "unchanged: $root_conf" "root unchanged"
  assert_contains "$LAST_OUT" "No files changed." "no changes reported"
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "root config unchanged on rerun"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "engine config unchanged on rerun"
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$plugin_before" "plugin unchanged on rerun"
  assert_eq "$(find "$backups_dir" -mindepth 1 -maxdepth 1 -type d | wc -l)" 1 "no new backup on rerun"
  parse_toml "$root_conf" '
matching = [e for e in doc["engines"]["engine"] if isinstance(e, dict) and e.get("name") == "espeak"]
assert len(matching) == 1, matching
'
  assert_no_forbidden
}

test_existing_config_append_and_untouched() {
  new_case existing_config
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local data="$CASE_DIR/data" engine_conf="$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local license_file="$XDG_DATA_HOME/voicego/espeak/espeak-LICENSE.txt"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")/.." "$XDG_DATA_HOME/voicego/plugins" "$XDG_DATA_HOME/voicego/espeak"
  cat > "$engine_conf" <<EOF
# user-managed classic espeak config (must remain byte-for-byte untouched)
voice_data_path = "$data"
default_voice = "en-us"
default_language = "en"
punctuation = "all"
capitals = "word"
EOF
  chmod 0600 -- "$engine_conf"
  cp -- "$CASE_DIR/seed.toml" "$root_conf"
  printf 'user root config\n' >> "$root_conf"
  # Replace the seed above with a valid TOML root config without espeak.
  cat > "$root_conf" <<'EOF'
# existing user config
socket = "/var/tmp/voicego-test-fixture/existing.sock"

[logging]
level = "debug"
EOF
  chmod 0600 -- "$root_conf"
  printf 'old plugin bytes\n' > "$plugin_file"; chmod 0755 -- "$plugin_file"
  printf 'old license bytes\n' > "$license_file"; chmod 0644 -- "$license_file"
  local engine_before root_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"

  run_install_ok existing --bundle "$CASE_DIR/bundle" --default-voice en-us --default-language en-us \
    --data-path "$CASE_DIR/elsewhere" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "engine config already exists; ignoring --data-path/--default-voice/--default-language" "ignored engine flags warning"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "existing engine config untouched"
  assert_mode "$engine_conf" 600
  assert_not_contains "$(cat "$root_conf")" "espeak.example.toml"
  parse_toml "$root_conf" '
assert doc["logging"]["level"] == "debug", doc
matching = [e for e in doc["engines"]["engine"] if isinstance(e, dict) and e.get("name") == "espeak"]
assert len(matching) == 1, doc
assert matching[0]["config"] == "'"$engine_conf"'", matching
'
  assert_mode "$root_conf" 600
  assert_contains "$(cat "$root_conf")" "# existing user config" "existing root prefix preserved"
  assert_symlink "$plugin_file" "espeak/$PLUGIN"
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/$PLUGIN"
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/lib/libespeak.so.1"
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$(sha256sum "$SCRATCH/fixtures/$ENGINE/plugin" | cut -d' ' -f1)" "plugin updated"
  grep -q 'GNU GPL fixture license text' "$license_file" || fail_test "license updated"

  local backup_dir
  backup_dir=$(find "$XDG_STATE_HOME/voicego/backups" -mindepth 1 -maxdepth 1 -type d | head -1)
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "yes	755	$plugin_file" "plugin backed up with mode"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "yes	600	$root_conf" "root backed up with mode"
  local rel=${plugin_file#/}
  assert_file "$backup_dir/files/$rel"
  assert_eq "$(cat "$backup_dir/files/$rel")" "old plugin bytes" "plugin backup content"
  assert_no_forbidden

  # Existing root config with an espeak stanza is byte-for-byte untouched.
  new_case existing_stanza
  make_bundle "$CASE_DIR/bundle"; make_data "$CASE_DIR/data"
  engine_conf="$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")"
  cat > "$engine_conf" <<EOF
voice_data_path = "$CASE_DIR/data"
default_voice = "en-us"
default_language = "en"
punctuation = "none"
capitals = "none"
EOF
  cat > "$root_conf" <<EOF
# custom placement comment
[logging]
level = "info"

[[engines.engine]]
config = "$engine_conf"
enabled = false
load = "lazy"
name = "espeak"
validate = "warn"
# trailing comment
EOF
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_ok existing_stanza --bundle "$CASE_DIR/bundle"
  assert_contains "$LAST_OUT" "unchanged: $root_conf" "existing stanza root unchanged"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "existing stanza engine untouched"
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "existing stanza root untouched"
  assert_no_forbidden
}

test_no_seed_invalid_config_and_conflicts() {
  new_case no_seed
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  if [[ ! -e /etc/voicego/voicego.toml ]]; then
    run_install_fail no_seed --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
      --default-voice default --default-language en
    assert_contains "$LAST_ERR" "no user config" "no seed error"
    assert_no_voicego_tree
  fi
  run_install_fail missing_seed --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/no-such-seed" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "--from-config seed not found" "missing seed"
  assert_no_voicego_tree

  write_seed "$CASE_DIR/bad-seed.toml"
  printf 'this is [ not toml\n' > "$CASE_DIR/bad-seed.toml"
  run_install_fail bad_seed --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/bad-seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "invalid TOML in seed config" "invalid seed"
  assert_no_voicego_tree

  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  run_install_fail engine_path_dir --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/no-such-seed" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "engine config path is a directory" "engine dir conflict"
  rm -rf -- "$XDG_CONFIG_HOME"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/voicego.toml"
  run_install_fail root_path_dir --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/no-such-seed" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "target path is a directory" "root dir conflict"
  rm -rf -- "$XDG_CONFIG_HOME"

  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$XDG_DATA_HOME/voicego/plugins"
  chmod 0775 -- "$XDG_DATA_HOME/voicego/plugins"
  run_install_fail plugin_dir_writable --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "group/world-writable" "plugin dir writable failure"
  assert_contains "$LAST_ERR" "chmod go-w" "chmod remediation"
  assert_not_exists "$XDG_CONFIG_HOME/voicego/engines/espeak.toml"

  # Existing engine config invalid TOML fails before writing anything new.
  new_case invalid_existing
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines"
  printf 'voice_data_path = [broken\n' > "$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  local before
  before=$(sha256sum "$XDG_CONFIG_HOME/voicego/engines/espeak.toml" | cut -d' ' -f1)
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_fail invalid_existing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "cannot parse existing engine config" "invalid existing config"
  assert_eq "$(sha256sum "$XDG_CONFIG_HOME/voicego/engines/espeak.toml" | cut -d' ' -f1)" "$before" "invalid existing untouched"
  assert_not_exists "$XDG_DATA_HOME/voicego/plugins/$PLUGIN"

  # Existing config with a control character in default_voice is rejected.
  new_case existing_bad_voice
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines"
  cat > "$XDG_CONFIG_HOME/voicego/engines/espeak.toml" <<EOF
voice_data_path = "$CASE_DIR/data"
default_voice = "bad\tvoice"
default_language = "en"
EOF
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_fail existing_bad_voice --bundle "$CASE_DIR/bundle"
  assert_contains "$LAST_ERR" "contains control characters" "existing control characters"
  assert_no_forbidden
}

test_rollback_lint_failure() {
  new_case rollback_lint_fresh
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export SPY_VOICEGOD_FAIL=7
  run_install_fail lint_fresh --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "voicegod -lint rejected the candidate config" "lint rejection"
  assert_contains "$LAST_OUT" "rollback complete" "rollback completion"
  assert_file_equals "$CASE_DIR/seed.toml" "$CASE_DIR/seed.toml"
  assert_no_voicego_tree
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 0
  assert_no_forbidden

  new_case rollback_lint_existing
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local license_file="$XDG_DATA_HOME/voicego/espeak/espeak-LICENSE.txt"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")" "$(dirname "$plugin_file")" "$(dirname "$license_file")"
  cat > "$engine_conf" <<EOF
# sentinel engine config
voice_data_path = "$CASE_DIR/data"
default_voice = "en-us"
default_language = "en"
EOF
  chmod 0640 -- "$engine_conf"
  cp -- "$CASE_DIR/seed.toml" "$root_conf"; chmod 0640 -- "$root_conf"
  printf 'sentinel plugin\n' > "$plugin_file"; chmod 0755 -- "$plugin_file"
  printf 'sentinel license\n' > "$license_file"; chmod 0644 -- "$license_file"
  local engine_before root_before plugin_before lic_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  plugin_before=$(sha256sum "$plugin_file" | cut -d' ' -f1)
  lic_before=$(sha256sum "$license_file" | cut -d' ' -f1)
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export SPY_VOICEGOD_FAIL=9
  run_install_fail lint_existing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_OUT" "rollback complete" "existing rollback complete"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "engine restored"
  assert_mode "$engine_conf" 640
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "root restored"
  assert_mode "$root_conf" 640
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$plugin_before" "plugin restored"
  assert_mode "$plugin_file" 755
  assert_eq "$(sha256sum "$license_file" | cut -d' ' -f1)" "$lic_before" "license restored"
  assert_not_exists "$XDG_STATE_HOME/voicego/backups"
  assert_spy_count voicego-plugin 0
  assert_no_forbidden
}

test_rollback_plugin_check_failure() {
  new_case rollback_plugin_fresh
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export SPY_PLUGIN_FAIL=5
  run_install_fail plugin_fresh --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "voicego-plugin check failed" "plugin check rejection"
  assert_contains "$LAST_OUT" "rollback complete" "plugin rollback complete"
  assert_no_voicego_tree
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  new_case rollback_plugin_existing
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local license_file="$XDG_DATA_HOME/voicego/espeak/espeak-LICENSE.txt"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")" "$(dirname "$plugin_file")" "$(dirname "$license_file")"
  cat > "$engine_conf" <<EOF
# sentinel engine config
voice_data_path = "$CASE_DIR/data"
default_voice = "en-us"
default_language = "en"
EOF
  cat > "$root_conf" <<'EOF'
# pre-existing user config without espeak
[logging]
level = "info"
EOF
  printf 'sentinel plugin\n' > "$plugin_file"; chmod 0755 -- "$plugin_file"
  printf 'sentinel license\n' > "$license_file"
  local engine_before root_before plugin_before lic_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  plugin_before=$(sha256sum "$plugin_file" | cut -d' ' -f1)
  lic_before=$(sha256sum "$license_file" | cut -d' ' -f1)
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export SPY_PLUGIN_FAIL=6
  run_install_fail plugin_existing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_OUT" "rollback complete" "existing plugin rollback complete"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "engine restored"
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "root restored without stanza"
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$plugin_before" "plugin restored"
  assert_eq "$(sha256sum "$license_file" | cut -d' ' -f1)" "$lic_before" "license restored"
  assert_not_exists "$XDG_STATE_HOME/voicego/backups"
  assert_no_forbidden
}

test_dry_run_bundle_and_source_write_nothing() {
  new_case dry_run_bundle
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  add_forbidden_go_spy
  # Dry-run must not run ldd even though the bundle contains runtime libs.
  run_install_ok dry_bundle --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en --dry-run
  assert_contains "$LAST_OUT" "Dry run: no files will be written and no validation/build commands will be run." "dry run notice"
  assert_contains "$LAST_OUT" "Source: verified bundle" "dry run source"
  assert_contains "$LAST_OUT" "libraries: ldd preflight would be run" "dry run ldd skipped"
  assert_contains "$LAST_OUT" "default voice: default (language en)" "dry run voice"
  assert_contains "$LAST_OUT" "would run" "dry run validators"
  assert_contains "$LAST_OUT" "Dry run complete: nothing was written." "dry run complete"
  assert_no_voicego_tree
  assert_eq "$(cat "$SPY_LOG")" "" "dry run ran no validators"
  assert_no_forbidden
  [[ ! -e $HOME/.config && ! -e $HOME/.local ]] || fail_test "dry run wrote under HOME"

  new_case dry_run_source_build_only
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  add_forbidden_go_spy
  run_install_ok dry_build --voicego-repo "$REPO_ROOT" --build-only --out "$CASE_DIR/out" \
    --espeak-root "$CASE_DIR/rroot" --dry-run
  assert_contains "$LAST_OUT" "Build: would run" "build-only dry run command"
  assert_contains "$LAST_OUT" "build_bundle.py" "build-only dry run script"
  assert_contains "$LAST_OUT" "--espeak-root" "build-only forwarded root"
  assert_contains "$LAST_OUT" "Dry run: no files will be written and no build commands will be run." "build-only dry run notice"
  assert_not_exists "$CASE_DIR/out"
  assert_no_voicego_tree
  assert_no_forbidden

  new_case dry_run_source_full
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  add_forbidden_go_spy
  run_install_ok dry_full --voicego-repo "$REPO_ROOT" --espeak-root "$CASE_DIR/rroot" \
    --data-path "$CASE_DIR/data" --from-config "$CASE_DIR/seed.toml" --dry-run
  assert_contains "$LAST_OUT" "Build: would run" "source full dry run build"
  assert_contains "$LAST_OUT" "Source: would verify built bundle" "source full dry run verify"
  assert_contains "$LAST_OUT" "Dry run complete: nothing was written." "source full dry run complete"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_source_mode_installer_flow() {
  local base_bundle="$SCRATCH/fixtures/source-bundle"
  local fdir="$SCRATCH/fixtures/$ENGINE"
  mkdir -p -- "$base_bundle/lib"
  chmod 0755 -- "$base_bundle" "$base_bundle/lib"
  install -m 0755 -- "$fdir/plugin" "$base_bundle/$PLUGIN"
  install -m 0644 -- "$fdir/lib/libespeak.so.1" "$base_bundle/lib/libespeak.so.1"
  install -m 0644 -- "$EXAMPLE" "$base_bundle/espeak.example.toml"
  printf 'GNU GPL fixture license text\n' > "$base_bundle/espeak-LICENSE.txt"
  chmod 0644 -- "$base_bundle/espeak-LICENSE.txt"
  write_manifest "$base_bundle" "$ENGINE"

  new_case source_build_only
  local fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_go_spy
  printf 'custom license fixture\n' > "$CASE_DIR/license.txt"
  mkdir -p -- "$CASE_DIR/rroot/include" "$CASE_DIR/rroot/lib"
  export STUB_BUNDLE="$base_bundle"
  run_install_ok build_only --voicego-repo "$fake" --build-only --out "$CASE_DIR/out" \
    --espeak-root "$CASE_DIR/rroot" --include-dir "$CASE_DIR/rroot/include" \
    --lib-dir "$CASE_DIR/rroot/lib" --license "$CASE_DIR/license.txt"
  assert_file "$CASE_DIR/out/plugin.json"
  assert_file "$CASE_DIR/out/$PLUGIN"
  assert_file "$CASE_DIR/out/lib/libespeak.so.1"
  assert_contains "$(cat "$CASE_DIR/out/plugin.json")" '"schema_version": 2' "source bundle schema 2"
  assert_contains "$LAST_OUT" "Built bundle: $CASE_DIR/out" "built bundle message"
  assert_no_voicego_tree
  assert_no_forbidden
  python3 - "$STUB_LOG" "$CASE_DIR/out" "$CASE_DIR/rroot" <<'PY'
import json, sys
args = json.loads(open(sys.argv[1], encoding="utf-8").read().splitlines()[-1])
out, root = sys.argv[2:4]
def value(flag):
    return args[args.index(flag) + 1]
assert value("--out") == out, args
assert value("--espeak-root") == root, args
assert value("--include-dir") == root + "/include", args
assert value("--lib-dir") == root + "/lib", args
assert value("--license").endswith("/license.txt"), args
PY

  # Full source install with a caller-owned --work-dir (preserved afterwards).
  new_case source_full_workdir
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_go_spy
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$CASE_DIR/work"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export STUB_BUNDLE="$base_bundle"
  run_install_ok source_workdir --voicego-repo "$fake" --work-dir "$CASE_DIR/work" \
    --espeak-root "$CASE_DIR/rroot" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "espeak/$PLUGIN"
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/lib/libespeak.so.1"
  assert_file "$CASE_DIR/work/bundle/plugin.json"
  assert_file "$CASE_DIR/work/bundle/lib/libespeak.so.1"
  assert_contains "$LAST_OUT" "Installation complete." "source full install complete"
  assert_contains "$(cat "$STUB_LOG")" "--out" "builder logged"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  # Owned work directory under XDG cache is removed after a successful install.
  new_case source_full_owned_cleanup
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_go_spy
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export STUB_BUNDLE="$base_bundle"
  run_install_ok source_owned --voicego-repo "$fake" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "espeak/$PLUGIN"
  if find "$XDG_CACHE_HOME/voicego" -maxdepth 1 -name 'espeak-work.*' -print -quit 2>/dev/null | grep -q .; then
    fail_test "owned source work directory was not removed"
  fi
  assert_no_forbidden

  # Failed source build preserves its work directory for inspection.
  new_case source_build_failure
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_go_spy
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  export STUB_FAIL=1
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  export STUB_BUNDLE="$base_bundle"
  run_install_fail source_fail --voicego-repo "$fake" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "build_bundle.py failed" "builder failure surfaced"
  assert_contains "$LAST_ERR" "work directory preserved:" "workdir preservation warning"
  preserved=$(find "$XDG_CACHE_HOME/voicego" -maxdepth 1 -name 'espeak-work.*' -type d -print -quit)
  [[ -n $preserved && -d $preserved ]] || fail_test "failed source workdir not preserved"
  assert_not_exists "$XDG_CONFIG_HOME/voicego"
  assert_not_exists "$XDG_DATA_HOME/voicego"
  assert_not_exists "$XDG_STATE_HOME/voicego"
  unset STUB_FAIL
  assert_no_forbidden

  # --work-dir pointing at a regular file is rejected.
  new_case source_workdir_file
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_go_spy
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  printf 'not a directory\n' > "$CASE_DIR/workfile"
  export STUB_BUNDLE="$base_bundle"
  run_install_fail workdir_file --voicego-repo "$fake" --work-dir "$CASE_DIR/workfile" \
    --data-path "$CASE_DIR/data" --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "exists and is not a directory" "work-dir file conflict"
  assert_no_voicego_tree
}

test_standalone_and_custom_xdg() {
  new_case standalone
  local standalone="$CASE_DIR/standalone/install-linux.sh"
  mkdir -p -- "$(dirname "$standalone")"
  cp -- "$INSTALLER" "$standalone"
  chmod 0755 -- "$standalone"
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  local out="$CASE_DIR/standalone.out" err="$CASE_DIR/standalone.err"
  if ! "$standalone" --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en >"$out" 2>"$err"; then
    cat -- "$err" >&2
    fail_test "standalone copied installer failed"
  fi
  assert_file "$XDG_DATA_HOME/voicego/plugins/espeak/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "espeak/$PLUGIN"
  assert_file "$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  assert_no_forbidden

  new_case custom_xdg
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  export XDG_CONFIG_HOME="$CASE_DIR/custom/config"
  export XDG_DATA_HOME="$CASE_DIR/custom/data"
  export XDG_STATE_HOME="$CASE_DIR/custom/state"
  export XDG_CACHE_HOME="$CASE_DIR/custom/cache"
  export LD_LIBRARY_PATH="$SCRATCH/fixtures/$ENGINE/lib"
  run_install_ok custom --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_file "$CASE_DIR/custom/data/voicego/plugins/espeak/$PLUGIN"
  assert_symlink "$CASE_DIR/custom/data/voicego/plugins/$PLUGIN" "espeak/$PLUGIN"
  assert_file "$CASE_DIR/custom/data/voicego/plugins/espeak/lib/libespeak.so.1"
  assert_file "$CASE_DIR/custom/config/voicego/engines/espeak.toml"
  assert_file "$CASE_DIR/custom/config/voicego/voicego.toml"
  assert_dir "$CASE_DIR/custom/state/voicego/backups"
  assert_not_exists "$HOME/.config/voicego"
  assert_not_exists "$HOME/.local/share/voicego"
  assert_no_forbidden
}

test_symlink_root_config() {
  new_case symlink_append
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local target="$CASE_DIR/dotfiles/voicego.toml"
  mkdir -p -- "$(dirname "$target")" "$(dirname "$root_conf")"
  write_seed "$target"
  ln -s "$target" "$root_conf"
  local target_before
  target_before=$(sha256sum "$target" | cut -d' ' -f1)

  # Modifying a symlinked root config (dotfiles/stow) is rejected, leaving the
  # link and its target untouched and installing no plugin files.
  run_install_fail symlink_append --bundle "$CASE_DIR/bundle" --data-path "$CASE_DIR/data" \
    --from-config "$CASE_DIR/seed.toml" --default-voice default --default-language en
  assert_contains "$LAST_ERR" "refusing to modify symlinked root config: $root_conf -> $target" "symlink root rejection"
  [[ -L $root_conf ]] || fail_test "symlink root config was replaced"
  assert_eq "$(readlink -- "$root_conf")" "$target" "symlink target preserved"
  assert_eq "$(sha256sum "$target" | cut -d' ' -f1)" "$target_before" "symlink target unchanged"
  assert_not_exists "$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  assert_not_exists "$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  assert_no_forbidden

  # A symlinked root config that already lists espeak stays untouched.
  new_case symlink_existing_stanza
  make_bundle "$CASE_DIR/bundle"
  make_data "$CASE_DIR/data"
  root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  target="$CASE_DIR/dotfiles/voicego.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  mkdir -p -- "$(dirname "$target")" "$(dirname "$root_conf")" "$(dirname "$engine_conf")"
  cat > "$engine_conf" <<EOF
voice_data_path = "$CASE_DIR/data"
default_voice = "en-us"
default_language = "en"
punctuation = "none"
capitals = "none"
EOF
  cat > "$target" <<EOF
[logging]
level = "info"

[[engines.engine]]
name = "espeak"
enabled = true
load = "eager"
validate = "warn"
config = "$engine_conf"
EOF
  ln -s "$target" "$root_conf"
  target_before=$(sha256sum "$target" | cut -d' ' -f1)
  run_install_ok symlink_existing_stanza --bundle "$CASE_DIR/bundle"
  assert_contains "$LAST_OUT" "unchanged: $root_conf" "symlink existing stanza unchanged"
  [[ -L $root_conf ]] || fail_test "symlink root config replaced on unchanged path"
  assert_eq "$(readlink -- "$root_conf")" "$target" "symlink target preserved on unchanged path"
  assert_eq "$(sha256sum "$target" | cut -d' ' -f1)" "$target_before" "symlink target unchanged on unchanged path"
  assert_no_forbidden
}

test_actual_source_build_and_install() {
  if [[ ! -f $REPO_ROOT/cmd/voicego-engine-espeak/backend_real.go \
        || ! -f $REPO_ROOT/cmd/voicego-engine-espeak/callback.c ]]; then
    skip "actual_source_build_and_install" "legacy pre-1.1.0 classic espeak backend sources are frozen in history; bundle tests cover the installed legacy path"
    SKIPPED=$((SKIPPED + 1))
    return 0
  fi
  local es_root=${ESPEAK_TEST_ROOT:-}
  local multi
  multi=$(gcc -print-multiarch 2>/dev/null || echo x86_64-linux-gnu)
  if [[ -z $es_root ]]; then
    local cand
    for cand in /usr; do
      if [[ -f $cand/include/espeak/speak_lib.h && -e $cand/lib/$multi/libespeak.so ]]; then
        es_root=$cand
        break
      elif [[ -f $cand/usr/include/espeak/speak_lib.h && -e $cand/usr/lib/$multi/libespeak.so ]]; then
        es_root=$cand
        break
      fi
    done
  fi
  if [[ -z $es_root || -z $GO_BIN ]]; then
    skip "actual_source_build_and_install" "classic espeak dev headers/libs or Go toolchain not available"
    SKIPPED=$((SKIPPED + 1))
    return 0
  fi
  if [[ -f $es_root/usr/include/espeak/speak_lib.h ]]; then
    es_lib="$es_root/usr/lib/$multi"
    es_inc="$es_root/usr/include"
  elif [[ -f $es_root/include/espeak/speak_lib.h ]]; then
    es_lib="$es_root/lib/$multi"
    es_inc="$es_root/include"
  else
    fail_test "classic espeak headers not found under $es_root"
  fi
  [[ -d $es_lib ]] || fail_test "classic espeak lib directory not found under $es_root"

  new_case actual_build_only
  install_go_wrapper
  allow_real_git
  run_install_ok actual_build --voicego-repo "$REPO_ROOT" --build-only --out "$CASE_DIR/out" \
    --espeak-root "$es_root"
  assert_file "$CASE_DIR/out/plugin.json"
  assert_file "$CASE_DIR/out/$PLUGIN"
  assert_file "$CASE_DIR/out/lib/libespeak.so.1"
  local out_runpath
  out_runpath=$(readelf -d "$CASE_DIR/out/$PLUGIN" | grep -E 'RUNPATH|RPATH')
  assert_contains "$out_runpath" '$ORIGIN/lib' "actual plugin RUNPATH uses bundled libs"
  local needed
  needed=$(readelf -d "$CASE_DIR/out/$PLUGIN" | grep NEEDED)
  assert_contains "$needed" "libespeak.so.1" "actual plugin links libespeak.so.1"
  assert_not_contains "$needed" "libespeak-ng" "no espeak-ng link"
  assert_not_contains "$needed" "libRHVoice" "no RHVoice link"
  assert_not_contains "$needed" "libsherpa" "no sherpa link"
  assert_not_contains "$needed" "libonnxruntime" "no onnxruntime link"
  assert_contains "$(cat "$CASE_DIR/out/plugin.json")" '"schema_version": 2' "actual plugin schema 2"
  assert_contains "$(cat "$CASE_DIR/out/plugin.json")" '"engine": "espeak"' "actual plugin engine"
  assert_no_voicego_tree
  assert_no_forbidden

  local actual_bundle="$CASE_DIR/out"
  local probe_ldd
  probe_ldd=$(env -u LD_LIBRARY_PATH ldd -- "$actual_bundle/$PLUGIN" 2>&1 || true)
  assert_contains "$probe_ldd" "libespeak.so.1 => $actual_bundle/lib/libespeak.so.1" "actual plugin resolves bundled lib via RUNPATH"
  local actual_lib_names=()
  mapfile -t actual_lib_names < <(find "$actual_bundle/lib" -maxdepth 1 -type f -printf '%f\n' | sort)

  new_case actual_full_install
  install_go_wrapper
  allow_real_git
  make_data "$CASE_DIR/data"
  write_seed "$CASE_DIR/seed.toml"
  run_install_ok actual_full --voicego-repo "$REPO_ROOT" --espeak-root "$es_root" \
    --include-dir "$es_inc" --lib-dir "$es_lib" \
    --data-path "$CASE_DIR/data" --from-config "$CASE_DIR/seed.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/espeak/$PLUGIN"
  local plugin_link="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local plugin_lib_dir="$XDG_DATA_HOME/voicego/plugins/espeak/lib"
  assert_file "$plugin_file"; assert_mode "$plugin_file" 755
  assert_symlink "$plugin_link" "espeak/$PLUGIN"
  assert_dir "$plugin_lib_dir"
  local lib_name
  for lib_name in "${actual_lib_names[@]}"; do
    assert_file "$plugin_lib_dir/$lib_name"
    assert_mode "$plugin_lib_dir/$lib_name" 644
  done
  local installed_ldd
  installed_ldd=$(env -u LD_LIBRARY_PATH ldd -- "$plugin_file" 2>&1 || true)
  assert_contains "$installed_ldd" "libespeak.so.1 => $plugin_lib_dir/libespeak.so.1" "actual installed plugin resolves staged lib"
  assert_file "$XDG_CONFIG_HOME/voicego/engines/espeak.toml"
  assert_file "$XDG_CONFIG_HOME/voicego/voicego.toml"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden
  if find "$XDG_CACHE_HOME/voicego" -maxdepth 1 -name 'espeak-work.*' -print -quit 2>/dev/null | grep -q .; then
    fail_test "actual source workdir was not cleaned up"
  fi
}

prepare_fixture

run_test "cli_guards_and_usage" test_cli_guards_and_usage
run_test "home_validation_and_xdg_fallback" test_home_validation_and_xdg_fallback
run_test "bundle_verification_matrix" test_bundle_verification_matrix
run_test "runtime_deps_and_data_diagnostics" test_runtime_deps_and_data_diagnostics
run_test "data_path_and_defaults" test_data_path_and_defaults
run_test "fresh_install_seed_backup_idempotent" test_fresh_install_seed_backup_idempotent
run_test "existing_config_append_and_untouched" test_existing_config_append_and_untouched
run_test "no_seed_invalid_config_and_conflicts" test_no_seed_invalid_config_and_conflicts
run_test "rollback_lint_failure" test_rollback_lint_failure
run_test "rollback_plugin_check_failure" test_rollback_plugin_check_failure
run_test "dry_run_bundle_and_source_write_nothing" test_dry_run_bundle_and_source_write_nothing
run_test "source_mode_installer_flow" test_source_mode_installer_flow
run_test "standalone_and_custom_xdg" test_standalone_and_custom_xdg
run_test "symlink_root_config" test_symlink_root_config
run_test "actual_source_build_and_install" test_actual_source_build_and_install

printf '\n%d tests, %d failed\n' "$TOTAL" "$FAILED"
if ((FAILED > 0)); then
  exit 1
fi
