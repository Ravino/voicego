#!/usr/bin/env bash
# Contract tests for cmd/voicego-engine-piper/install-linux.sh.
#
# Every scenario runs against a scratch HOME/XDG tree and stub validator /
# service / network tools. The real home directory, production services, audio
# devices and the network are never touched. Bundle fixtures use tiny ELF
# binaries compiled with the host C compiler so ldd/RUNPATH preflight is
# exercised without invoking Go.
set -Eeuo pipefail
umask 022

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
INSTALLER="$SCRIPT_DIR/install-linux.sh"
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)
ENGINE=piper
PLUGIN=voicego-engine-piper
EXAMPLE="$SCRIPT_DIR/piper.example.toml"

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
SCRATCH=$(mktemp -d "$TMP_BASE/piper-install-test.XXXXXX")

cleanup() {
  local rc=$?
  trap - EXIT INT TERM HUP
  if [[ -n ${SCRATCH:-} && $SCRATCH == "$TMP_BASE"/piper-install-test.* && -d $SCRATCH ]]; then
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

add_forbidden_spy() {
  local tool=$1
  cat > "$CASE_DIR/bin/$tool" <<EOF
#!/bin/bash
printf 'tool=$tool args=%s\\n' "\$*" >> "\${FORBIDDEN_LOG:?}"
exit 91
EOF
  chmod 0755 -- "$CASE_DIR/bin/$tool"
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
    "display_name": "Piper (sherpa-onnx)",
    "description": "Contract-test fixture piper bundle.",
    "source": {"url": "https://example.invalid/voicego"},
    "engine_defaults": {"load": "eager", "config_template": "piper.example.toml"},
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
  cat > "$fdir/ort.c" <<'EOF'
int ort_contract_marker(void) { return 11; }
EOF
  cc -shared -fPIC -Wl,-soname,libonnxruntime.so -o "$fdir/lib/libonnxruntime.so" "$fdir/ort.c"
  cat > "$fdir/capi.c" <<'EOF'
extern int ort_contract_marker(void);
int sherpa_contract_marker(void) { return ort_contract_marker() + 1; }
EOF
  cc -shared -fPIC -Wl,-soname,libsherpa-onnx-c-api.so -o "$fdir/lib/libsherpa-onnx-c-api.so" \
    "$fdir/capi.c" "$fdir/lib/libonnxruntime.so" -Wl,-rpath,'$ORIGIN'
  cat > "$fdir/cxx.c" <<'EOF'
extern int sherpa_contract_marker(void);
int sherpa_cxx_contract_marker(void) { return sherpa_contract_marker() + 1; }
EOF
  cc -shared -fPIC -Wl,-soname,libsherpa-onnx-cxx-api.so -o "$fdir/lib/libsherpa-onnx-cxx-api.so" \
    "$fdir/cxx.c" "$fdir/lib/libsherpa-onnx-c-api.so" -Wl,-rpath,'$ORIGIN'
  cat > "$fdir/plugin.c" <<'EOF'
extern int sherpa_contract_marker(void);
int main(void) { return sherpa_contract_marker() == 12 ? 0 : 1; }
EOF
  cc -o "$fdir/plugin" "$fdir/plugin.c" "$fdir/lib/libsherpa-onnx-c-api.so" \
    -Wl,-rpath,'$ORIGIN/lib:$ORIGIN' -Wl,--enable-new-dtags
  chmod 0755 -- "$fdir/plugin"
}

make_bundle() {
  local dir=$1
  rm -rf -- "$dir"
  mkdir -p -- "$dir/lib"
  chmod 0755 -- "$dir" "$dir/lib"
  install -m 0755 -- "$SCRATCH/fixtures/$ENGINE/plugin" "$dir/$PLUGIN"
  install -m 0644 -- "$EXAMPLE" "$dir/piper.example.toml"
  install -m 0644 -- "$SCRATCH/fixtures/$ENGINE/lib/libonnxruntime.so" "$dir/lib/libonnxruntime.so"
  install -m 0644 -- "$SCRATCH/fixtures/$ENGINE/lib/libsherpa-onnx-c-api.so" "$dir/lib/libsherpa-onnx-c-api.so"
  install -m 0644 -- "$SCRATCH/fixtures/$ENGINE/lib/libsherpa-onnx-cxx-api.so" "$dir/lib/libsherpa-onnx-cxx-api.so"
  printf 'MIT fixture onnxruntime license text\n' > "$dir/onnxruntime-LICENSE.txt"
  printf 'Apache fixture sherpa-onnx license text\n' > "$dir/sherpa-onnx-LICENSE.txt"
  chmod 0644 -- "$dir/onnxruntime-LICENSE.txt" "$dir/sherpa-onnx-LICENSE.txt"
  write_manifest "$dir" "$ENGINE"
}

make_models() {
  local dir=$1 mode=${2:-both}
  rm -rf -- "$dir"
  mkdir -p -- "$dir"
  if [[ $mode == both ]]; then
    add_model "$dir/en_US-amy-low" en_US-amy-low '{"audio":{"sample_rate":16000},"language":{"code":"en_US","family":"en"}}'
  fi
  add_model "$dir/ru_RU-denis-medium" ru_RU-denis-medium '{"audio":{"sample_rate":22050},"language":{"code":"ru_RU","family":"ru"}}'
}

add_model() {
  local bdir=$1 voice=$2 card=${3:-}
  mkdir -p -- "$bdir/espeak-ng-data"
  printf 'dummy onnx payload for %s\n' "$voice" > "$bdir/$voice.onnx"
  printf 'token 0\n' > "$bdir/tokens.txt"
  if [[ -n $card ]]; then printf '%s\n' "$card" > "$bdir/$voice.onnx.json"; fi
  chmod 0755 -- "$bdir" "$bdir/espeak-ng-data"
  chmod 0644 -- "$bdir/$voice.onnx" "$bdir/tokens.txt"
  [[ -z $card ]] || chmod 0644 -- "$bdir/$voice.onnx.json"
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
  cp -- "$EXAMPLE" "$repo/cmd/$PLUGIN/piper.example.toml"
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
  local bundle models seed
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  bundle="$CASE_DIR/bundle"
  models="$CASE_DIR/models"
  seed="$CASE_DIR/seed.toml"

  run_install_ok help --help
  assert_contains "$LAST_OUT" "Usage: install-linux.sh" "help usage"
  assert_contains "$LAST_OUT" "--bundle DIR" "help bundle option"
  assert_contains "$LAST_OUT" "--models-dir DIR" "help models option"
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

  run_install_fail bundle_with_build_opt --bundle "$bundle" --sherpa-lib-dir "$CASE_DIR/libdir"
  assert_eq "$LAST_RC" 2 "bundle+build-option exit"
  assert_contains "$LAST_ERR" "Piper build options cannot be used with --bundle" "build option conflict"

  run_install_fail out_without_build_only --out "$CASE_DIR/out" --dry-run
  assert_eq "$LAST_RC" 2 "out without build-only exit"

  run_install_fail build_only_models --build-only --models-dir "$models"
  assert_eq "$LAST_RC" 2 "build-only+models exit"
  assert_contains "$LAST_ERR" "models/config options cannot be used with --build-only" "build-only models conflict"

  run_install_fail build_only_seed --build-only --from-config "$seed"
  assert_eq "$LAST_RC" 2 "build-only+from-config exit"

  run_install_fail unknown_validation_bin --bundle "$bundle" --voicegod "$CASE_DIR/no-such-voicegod"
  assert_contains "$LAST_ERR" "not an executable file" "invalid voicegod path"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_home_validation_and_xdg_fallback() {
  new_case home_validation
  local seed models bundle
  write_seed "$CASE_DIR/seed.toml"
  make_models "$CASE_DIR/models"
  make_bundle "$CASE_DIR/bundle"
  seed="$CASE_DIR/seed.toml"
  models="$CASE_DIR/models"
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
  run_install_ok fallback --bundle "$bundle" --models-dir "$models" --from-config "$seed" \
    --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "ignoring non-absolute or root XDG_CONFIG_HOME" "XDG config warning"
  assert_contains "$LAST_ERR" "ignoring non-absolute or root XDG_DATA_HOME" "XDG data warning"
  assert_file "$HOME/.config/voicego/engines/piper.toml"
  assert_file "$HOME/.local/share/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$HOME/.local/share/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  assert_file "$HOME/.local/share/voicego/plugins/piper/lib/libsherpa-onnx-c-api.so"
  assert_no_forbidden
}

test_bundle_verification_matrix() {
  new_case bundle_matrix
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local base="$CASE_DIR/base" bad
  make_bundle "$base"
  local models="$CASE_DIR/models" seed="$CASE_DIR/seed.toml"

  check_bad() {
    local name=$1 needle=$2
    local dir="$CASE_DIR/bad-$name"
    run_install_fail "bad-$name" --bundle "$dir" --models-dir "$models" --from-config "$seed" --dry-run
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
  copy_bad short_manifest; printf '{}' > "$bad/plugin.json"; chmod 0644 "$bad/plugin.json"; check_bad short_manifest "too short"
  copy_bad invalid_json; printf '{"schema_version": oops}\n' > "$bad/plugin.json"; chmod 0644 "$bad/plugin.json"; check_bad invalid_json "invalid plugin.json"
  copy_bad manifest_mode; chmod 0600 "$bad/plugin.json"; check_bad manifest_mode "plugin.json mode must be 0644"
  copy_bad schema; manifest_python "$bad/plugin.json" 'doc["schema_version"] = 1'; check_bad schema "unexpected manifest schema_version"
  copy_bad engine; manifest_python "$bad/plugin.json" 'doc["engine"] = "rhvoice"'; check_bad engine "manifest engine is not piper"
  copy_bad files_type; manifest_python "$bad/plugin.json" 'doc["files"] = []'; check_bad files_type "files mapping"
  copy_bad traversal; manifest_python "$bad/plugin.json" 'doc["files"]["../escape"] = {"sha256": "0"*64, "size": 0, "mode": "0644"}'; check_bad traversal "unsafe path in manifest"
  copy_bad absolute; manifest_python "$bad/plugin.json" 'doc["files"]["/tmp/escape"] = {"sha256": "0"*64, "size": 0, "mode": "0644"}'; check_bad absolute "unsafe path in manifest"
  copy_bad self; manifest_python "$bad/plugin.json" 'doc["files"]["plugin.json"] = {"sha256": "0"*64, "size": 0, "mode": "0644"}'; check_bad self "must not list itself"
  copy_bad listed_signature; manifest_python "$bad/plugin.json" 'doc["files"]["plugin.json.sig"] = {"sha256": "0"*64, "size": 1, "mode": "0644"}'; check_bad listed_signature "plugin.json.sig must not be listed"
  copy_bad bad_sha; manifest_python "$bad/plugin.json" 'doc["files"]["piper.example.toml"]["sha256"] = "0"*64'; check_bad bad_sha "sha256 mismatch"
  copy_bad bad_mode; manifest_python "$bad/plugin.json" 'doc["files"]["piper.example.toml"]["mode"] = "0755"'; check_bad bad_mode "mode mismatch"
  copy_bad unsupported_mode; manifest_python "$bad/plugin.json" 'doc["files"]["piper.example.toml"]["mode"] = "0600"'; check_bad unsupported_mode "unsupported manifest mode"
  copy_bad bad_digest_format; manifest_python "$bad/plugin.json" 'doc["files"]["piper.example.toml"]["sha256"] = "XYZ"'; check_bad bad_digest_format "invalid sha256"
  copy_bad missing_mode; manifest_python "$bad/plugin.json" 'del doc["files"]["piper.example.toml"]["mode"]'; check_bad missing_mode "missing mode"
  copy_bad missing_size; manifest_python "$bad/plugin.json" 'del doc["files"]["piper.example.toml"]["size"]'; check_bad missing_size "missing size"
  copy_bad bad_size; manifest_python "$bad/plugin.json" 'doc["files"]["piper.example.toml"]["size"] = "large"'; check_bad bad_size "invalid size"
  copy_bad size_mismatch; manifest_python "$bad/plugin.json" 'doc["files"]["piper.example.toml"]["size"] += 1'; check_bad size_mismatch "size mismatch"
  copy_bad bad_signature_mode; printf 'fixture signature\n' > "$bad/plugin.json.sig"; chmod 0600 "$bad/plugin.json.sig"; check_bad bad_signature_mode "plugin.json.sig mode must be 0644"

  copy_bad root_writable; chmod 0775 "$bad"; check_bad root_writable "bundle directory is group/world writable"
  copy_bad dir_writable; mkdir -p "$bad/sub"; chmod 0775 "$bad/sub"; check_bad dir_writable "bundle directory is group/world writable: sub"
  copy_bad file_writable; chmod 0664 "$bad/piper.example.toml"; check_bad file_writable "group/world writable"
  copy_bad extra_file; printf 'extra\n' > "$bad/extra.txt"; chmod 0644 "$bad/extra.txt"; check_bad extra_file "file not listed in plugin.json"
  copy_bad missing_file; rm -f "$bad/piper.example.toml"; check_bad missing_file "missing file listed in plugin.json"
  copy_bad fifo; mkfifo "$bad/pipe"; check_bad fifo "non-regular file"
  copy_bad symlink_file; ln -sf "$base/piper.example.toml" "$bad/piper.example.toml"; check_bad symlink_file "symlink not allowed in bundle"
  copy_bad symlink_dir; ln -s "$base" "$bad/linkdir"; check_bad symlink_dir "symlink not allowed in bundle"
  copy_bad non_exec; chmod 0644 "$bad/$PLUGIN"; manifest_python "$bad/plugin.json" 'doc["files"]["voicego-engine-piper"]["mode"] = "0644"'; check_bad non_exec "must be executable"
  copy_bad empty_plugin; : > "$bad/$PLUGIN"; chmod 0755 -- "$bad/$PLUGIN"; write_manifest "$bad" "$ENGINE"; check_bad empty_plugin "required bundle file is empty"

  copy_bad no_required_plugin; rm -f "$bad/$PLUGIN"; manifest_python "$bad/plugin.json" 'del doc["files"]["voicego-engine-piper"]'; check_bad no_required_plugin "required bundle file missing"
  copy_bad no_required_example; rm -f "$bad/piper.example.toml"; manifest_python "$bad/plugin.json" 'del doc["files"]["piper.example.toml"]'; check_bad no_required_example "required bundle file missing"
  copy_bad no_capi; rm -f "$bad/lib/libsherpa-onnx-c-api.so"; manifest_python "$bad/plugin.json" 'del doc["files"]["lib/libsherpa-onnx-c-api.so"]'; check_bad no_capi "required bundle file missing"
  copy_bad no_cxxapi; rm -f "$bad/lib/libsherpa-onnx-cxx-api.so"; manifest_python "$bad/plugin.json" 'del doc["files"]["lib/libsherpa-onnx-cxx-api.so"]'; check_bad no_cxxapi "required bundle file missing"
  copy_bad no_onnx; rm -f "$bad/lib/libonnxruntime.so"; manifest_python "$bad/plugin.json" 'del doc["files"]["lib/libonnxruntime.so"]'; check_bad no_onnx "required bundle file missing"
  copy_bad no_onnx_license; rm -f "$bad/onnxruntime-LICENSE.txt"; manifest_python "$bad/plugin.json" 'del doc["files"]["onnxruntime-LICENSE.txt"]'; check_bad no_onnx_license "required bundle license missing from manifest"
  copy_bad no_sherpa_license; rm -f "$bad/sherpa-onnx-LICENSE.txt"; manifest_python "$bad/plugin.json" 'del doc["files"]["sherpa-onnx-LICENSE.txt"]'; check_bad no_sherpa_license "required bundle license missing from manifest"
  copy_bad empty_license; : > "$bad/onnxruntime-LICENSE.txt"; write_manifest "$bad" "$ENGINE"; check_bad empty_license "required bundle file is empty"

  ln -s "$base" "$CASE_DIR/bad-link-bundle"
  run_install_fail bad-link-bundle --bundle "$CASE_DIR/bad-link-bundle" --models-dir "$models" --from-config "$seed" --dry-run
  assert_contains "$LAST_ERR" "bundle is not a directory" "symlink bundle root"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_runtime_preflight_diagnostics() {
  new_case valid_runtime
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local bundle="$CASE_DIR/bundle" models="$CASE_DIR/models" seed="$CASE_DIR/seed.toml"

  # Clean ldd/RUNPATH path: no LD_LIBRARY_PATH is needed.
  run_install_ok valid --bundle "$bundle" --models-dir "$models" --from-config "$seed" \
    --default-voice en_US-amy-low --default-language en-US
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/lib/libsherpa-onnx-c-api.so"
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/lib/libonnxruntime.so"
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/lib/libsherpa-onnx-cxx-api.so"

  # A non-dynamic plugin fails ldd with actionable remediation.
  new_case non_dynamic_plugin
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  printf '#!/bin/sh\nexit 0\n' > "$CASE_DIR/bundle/$PLUGIN"
  chmod 0755 -- "$CASE_DIR/bundle/$PLUGIN"
  write_manifest "$CASE_DIR/bundle" "$ENGINE"
  run_install_fail non_dynamic --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "bundled Piper runtime libraries are missing or do not resolve outside LD_LIBRARY_PATH" "ldd failure remediation"
  assert_contains "$LAST_ERR" "lib/libsherpa-onnx-c-api.so" "remediation lib list"
  assert_no_voicego_tree

  # Libraries resolved outside the bundle lib directory are rejected.
  new_case outside_libdir
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$CASE_DIR/outside"
  cp -- "$SCRATCH/fixtures/$ENGINE/lib/"*.so "$CASE_DIR/outside/"
  cat > "$CASE_DIR/plugin_outside.c" <<'EOF'
extern int sherpa_contract_marker(void);
int main(void) { return sherpa_contract_marker() == 12 ? 0 : 1; }
EOF
  cc -o "$CASE_DIR/bundle/$PLUGIN" "$CASE_DIR/plugin_outside.c" "$CASE_DIR/outside/libsherpa-onnx-c-api.so" \
    -Wl,-rpath,"$CASE_DIR/outside" -Wl,--enable-new-dtags
  chmod 0755 -- "$CASE_DIR/bundle/$PLUGIN"
  write_manifest "$CASE_DIR/bundle" "$ENGINE"
  run_install_fail outside --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "outside the bundled library directory" "outside library dir rejection"
  assert_no_voicego_tree

  # A broken cxx-api library must be caught by preflight even though the
  # plugin itself only links c-api directly.
  new_case broken_cxx
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  cat > "$CASE_DIR/missing.c" <<'EOF'
int missing_contract_marker(void) { return 3; }
EOF
  cc -shared -fPIC -Wl,-soname,libmissing-contract.so -o "$CASE_DIR/libmissing-contract.so" "$CASE_DIR/missing.c"
  cat > "$CASE_DIR/cxx_missing.c" <<'EOF'
extern int missing_contract_marker(void);
extern int sherpa_contract_marker(void);
int sherpa_cxx_contract_marker(void) { return missing_contract_marker() + sherpa_contract_marker(); }
EOF
  cc -shared -fPIC -Wl,-soname,libsherpa-onnx-cxx-api.so -o "$CASE_DIR/bundle/lib/libsherpa-onnx-cxx-api.so" \
    "$CASE_DIR/cxx_missing.c" "$CASE_DIR/libmissing-contract.so" "$CASE_DIR/bundle/lib/libsherpa-onnx-c-api.so" \
    -Wl,-rpath,'$ORIGIN'
  rm -f -- "$CASE_DIR/libmissing-contract.so"
  chmod 0644 -- "$CASE_DIR/bundle/lib/libsherpa-onnx-cxx-api.so"
  write_manifest "$CASE_DIR/bundle" "$ENGINE"
  run_install_fail broken_cxx --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "libmissing-contract.so" "cxx preflight missing dependency"
  assert_contains "$LAST_ERR" "bundled Piper runtime libraries are missing" "cxx preflight remediation"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_models_selection_and_remediation() {
  new_case models_default
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  export LD_LIBRARY_PATH="$CASE_DIR/should-not-matter"

  # Both voices: default en_US-amy-low with normalized en-US language.
  run_install_ok both --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/piper.toml" '
assert doc["models_path"] == "'"$CASE_DIR/models"'", doc
assert doc["default_voice"] == "en_US-amy-low", doc
assert doc["default_language"] == "en-US", doc
assert "num_threads" in doc and isinstance(doc["num_threads"], int), doc
'

  # Russian-only models: default falls back with a warning and derives ru-RU.
  new_case models_ru_only
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models" ru-only
  write_seed "$CASE_DIR/seed.toml"
  run_install_ok ru_only --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" 'default voice "en_US-amy-low" is not installed; selecting' "default fallback warning"
  assert_contains "$LAST_OUT" "Selected default voice: ru_RU-denis-medium (language ru-RU)" "selected voice notice"
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/piper.toml" '
assert doc["default_voice"] == "ru_RU-denis-medium", doc
assert doc["default_language"] == "ru-RU", doc
'

  # A single bundle directory may be passed directly.
  new_case models_direct_bundle
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models" ru-only
  write_seed "$CASE_DIR/seed.toml"
  run_install_ok direct --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models/ru_RU-denis-medium" \
    --from-config "$CASE_DIR/seed.toml"
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/piper.toml" '
assert doc["models_path"] == "'"$CASE_DIR/models/ru_RU-denis-medium"'", doc
assert doc["default_voice"] == "ru_RU-denis-medium", doc
assert doc["default_language"] == "ru-RU", doc
'

  # Filename prefix language fallback (no .onnx.json) and explicit language.
  new_case models_filename_lang
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models" ru-only
  rm -rf -- "$CASE_DIR/models"
  mkdir -p "$CASE_DIR/models/voice1" "$CASE_DIR/models/voice1/espeak-ng-data"
  printf 'dummy\n' > "$CASE_DIR/models/voice1/foo.onnx"
  printf 'tokens\n' > "$CASE_DIR/models/voice1/tokens.txt"
  chmod 0755 "$CASE_DIR/models" "$CASE_DIR/models/voice1" "$CASE_DIR/models/voice1/espeak-ng-data"
  chmod 0644 "$CASE_DIR/models/voice1/foo.onnx" "$CASE_DIR/models/voice1/tokens.txt"
  write_seed "$CASE_DIR/seed.toml"
  run_install_fail no_language --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice foo
  assert_contains "$LAST_ERR" "cannot derive a wire language for voice 'foo'" "missing language error"
  assert_no_voicego_tree
  run_install_ok explicit_language --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice foo --default-language en-US
  parse_toml "$XDG_CONFIG_HOME/voicego/engines/piper.toml" '
assert doc["default_voice"] == "foo", doc
assert doc["default_language"] == "en-US", doc
'

  # Unknown voice lists available catalogue names.
  new_case models_unknown_voice
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  run_install_fail unknown --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice nope
  assert_contains "$LAST_ERR" "default_voice 'nope' is not present in the Piper catalogue" "unknown voice error"
  assert_contains "$LAST_ERR" "en_US-amy-low" "available voice amy"
  assert_contains "$LAST_ERR" "ru_RU-denis-medium" "available voice denis"
  assert_no_voicego_tree

  # Missing model directory prints manual download instructions, no network.
  new_case models_missing
  make_bundle "$CASE_DIR/bundle"
  write_seed "$CASE_DIR/seed.toml"
  run_install_fail missing --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/no-such-models" \
    --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "Piper models are user-supplied and were not found or are incomplete" "missing models remediation"
  assert_contains "$LAST_ERR" "vits-piper-en_US-amy-low.tar.bz2" "manual download hint"
  assert_contains "$LAST_ERR" "--models-dir" "rerun hint"
  assert_no_voicego_tree
  assert_no_forbidden

  # Fresh default models dir is $XDG_DATA_HOME/voicego/models.
  run_install_fail default_models_missing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "Piper model directory not found: $XDG_DATA_HOME/voicego/models" "default models dir"
  assert_no_voicego_tree

  # Incomplete bundles (no tokens/espeak-ng-data/onnx, or ambiguous onnx).
  new_case models_incomplete
  make_bundle "$CASE_DIR/bundle"
  write_seed "$CASE_DIR/seed.toml"
  mkdir -p "$CASE_DIR/models/empty" "$CASE_DIR/models/empty/espeak-ng-data"
  run_install_fail empty_bundle --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "no usable Piper VITS bundles under" "empty bundle error"
  assert_contains "$LAST_ERR" "Piper models are user-supplied" "incomplete remediation"

  add_model "$CASE_DIR/models/good" good-voice '{"language":{"code":"en_US"}}'
  rm -f "$CASE_DIR/models/good/tokens.txt"
  run_install_fail no_tokens --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "no usable Piper VITS bundles under" "missing tokens rejected"

  rm -rf "$CASE_DIR/models"
  add_model "$CASE_DIR/models/ambig" ambig-one '{"language":{"code":"en_US"}}'
  printf 'duplicate\n' > "$CASE_DIR/models/ambig/ambig-two.onnx"
  run_install_fail ambiguous --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "no usable Piper VITS bundles under" "ambiguous onnx rejected"
  assert_no_voicego_tree

  # Existing config with empty models_path probes $HOME/.local/share/voicego/models.
  new_case existing_empty_models_path
  make_bundle "$CASE_DIR/bundle"
  write_seed "$CASE_DIR/seed.toml"
  make_models "$HOME/.local/share/voicego/models"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines"
  cat > "$XDG_CONFIG_HOME/voicego/engines/piper.toml" <<'EOF'
# existing piper config with empty paths
models_path = ""
default_voice = ""
default_language = ""
num_threads = 2
EOF
  local engine_before
  engine_before=$(sha256sum "$XDG_CONFIG_HOME/voicego/engines/piper.toml" | cut -d' ' -f1)
  run_install_ok existing_empty --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml" \
    --models-dir "$CASE_DIR/elsewhere" --default-voice ru_RU-denis-medium
  assert_contains "$LAST_ERR" "engine config already exists; ignoring --models-dir/--default-voice/--default-language" "ignored flags warning"
  assert_eq "$(sha256sum "$XDG_CONFIG_HOME/voicego/engines/piper.toml" | cut -d' ' -f1)" "$engine_before" "existing empty config untouched"
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  assert_no_forbidden

  # Existing config with unknown voice fails with available voices.
  new_case existing_bad_voice
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines"
  cat > "$XDG_CONFIG_HOME/voicego/engines/piper.toml" <<EOF
models_path = "$CASE_DIR/models"
default_voice = "missing-voice"
default_language = "en-US"
EOF
  run_install_fail existing_bad_voice --bundle "$CASE_DIR/bundle"
  assert_contains "$LAST_ERR" "default_voice 'missing-voice' is not present in the Piper catalogue" "existing unknown voice"
  assert_contains "$LAST_ERR" "available voices: en_US-amy-low, ru_RU-denis-medium" "existing available voices"
  assert_not_exists "$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  assert_no_forbidden
}

test_fresh_install_seed_backup_idempotent() {
  new_case fresh
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local bundle="$CASE_DIR/bundle" models="$CASE_DIR/models" seed="$CASE_DIR/seed.toml"

  run_install_ok fresh --bundle "$bundle" --models-dir "$models" --from-config "$seed" \
    --default-voice en_US-amy-low --default-language en-US
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_link="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  local lib_dir="$XDG_DATA_HOME/voicego/plugins/piper/lib"
  local data_dir="$XDG_DATA_HOME/voicego/piper"
  assert_file "$plugin_file"; assert_mode "$plugin_file" 755
  assert_symlink "$plugin_link" "piper/$PLUGIN"
  assert_dir "$lib_dir"
  local lib
  for lib in libonnxruntime.so libsherpa-onnx-c-api.so libsherpa-onnx-cxx-api.so; do
    assert_file "$lib_dir/$lib"; assert_mode "$lib_dir/$lib" 644
  done
  assert_file "$data_dir/onnxruntime-LICENSE.txt"; assert_mode "$data_dir/onnxruntime-LICENSE.txt" 644
  assert_file "$data_dir/sherpa-onnx-LICENSE.txt"; assert_mode "$data_dir/sherpa-onnx-LICENSE.txt" 644
  grep -q 'MIT fixture onnxruntime' "$data_dir/onnxruntime-LICENSE.txt" || fail_test "onnx license bytes"
  grep -q 'Apache fixture sherpa-onnx' "$data_dir/sherpa-onnx-LICENSE.txt" || fail_test "sherpa license bytes"
  assert_file "$engine_conf"; assert_mode "$engine_conf" 644
  assert_file "$root_conf"; assert_mode "$root_conf" 644
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$(sha256sum "$SCRATCH/fixtures/$ENGINE/plugin" | cut -d' ' -f1)" "installed plugin bytes"
  grep -q '\[logging\]' "$root_conf" || fail_test "seed content missing from root config"

  parse_toml "$engine_conf" '
assert doc["models_path"] == "'"$models"'", doc
assert doc["default_voice"] == "en_US-amy-low", doc
assert doc["default_language"] == "en-US", doc
assert "num_threads" in doc, doc
'
  parse_toml "$root_conf" '
entries = doc["engines"]["engine"]
matching = [e for e in entries if isinstance(e, dict) and e.get("name") == "piper"]
assert len(matching) == 1, entries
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

  local ldd_out
  ldd_out=$(env -u LD_LIBRARY_PATH ldd -- "$plugin_file" 2>&1)
  assert_contains "$ldd_out" "libsherpa-onnx-c-api.so => $lib_dir/libsherpa-onnx-c-api.so" "installed plugin c-api path"
  assert_contains "$ldd_out" "libonnxruntime.so => $lib_dir/libonnxruntime.so" "installed plugin onnxruntime path"
  ldd_ort=$(env -u LD_LIBRARY_PATH ldd -- "$lib_dir/libsherpa-onnx-c-api.so" 2>&1)
  assert_contains "$ldd_ort" "libonnxruntime.so => $lib_dir/libonnxruntime.so" "bundled c-api rpath resolution"

  local backups_dir="$XDG_STATE_HOME/voicego/backups"
  assert_dir "$backups_dir"
  assert_eq "$(find "$backups_dir" -mindepth 1 -maxdepth 1 -type d | wc -l)" 1 "backup directory count"
  local backup_dir
  backup_dir=$(find "$backups_dir" -mindepth 1 -maxdepth 1 -type d | head -1)
  assert_mode "$backup_dir" 700
  assert_file "$backup_dir/manifest.tsv"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "$engine_conf" "backup manifest engine config"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "$root_conf" "backup manifest root config"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "$lib_dir/libonnxruntime.so" "backup manifest onnxruntime"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "$data_dir/onnxruntime-LICENSE.txt" "backup manifest license"
  assert_contains "$LAST_OUT" "Backup: $backup_dir" "backup reported"

  # Idempotent second run: no new backup, no config churn, stanza stays unique.
  local root_before engine_before plugin_before lib_before
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  plugin_before=$(sha256sum "$plugin_file" | cut -d' ' -f1)
  lib_before=$(sha256sum "$lib_dir/libonnxruntime.so" | cut -d' ' -f1)
  : > "$SPY_LOG"
  run_install_ok second --bundle "$bundle" --models-dir "$models" --from-config "$seed" \
    --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "engine config already exists; leaving byte-for-byte untouched" "existing engine warning"
  assert_contains "$LAST_ERR" "existing user config" "existing root warning"
  assert_contains "$LAST_OUT" "unchanged: $plugin_file" "plugin unchanged"
  assert_contains "$LAST_OUT" "unchanged: $plugin_link" "plugin activation link unchanged"
  assert_contains "$LAST_OUT" "unchanged: $root_conf" "root unchanged"
  assert_contains "$LAST_OUT" "No files changed." "no changes reported"
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "root config unchanged on rerun"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "engine config unchanged on rerun"
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$plugin_before" "plugin unchanged on rerun"
  assert_eq "$(sha256sum "$lib_dir/libonnxruntime.so" | cut -d' ' -f1)" "$lib_before" "library unchanged on rerun"
  assert_eq "$(find "$backups_dir" -mindepth 1 -maxdepth 1 -type d | wc -l)" 1 "no new backup on rerun"
  parse_toml "$root_conf" '
matching = [e for e in doc["engines"]["engine"] if isinstance(e, dict) and e.get("name") == "piper"]
assert len(matching) == 1, matching
'
  assert_no_forbidden
}

test_existing_config_append_and_untouched() {
  new_case existing_config
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local lib_dir="$XDG_DATA_HOME/voicego/plugins/piper/lib"
  local data_dir="$XDG_DATA_HOME/voicego/piper"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")" "$lib_dir" "$data_dir"
  cat > "$engine_conf" <<EOF
# user-managed Piper config (must remain byte-for-byte untouched)
models_path = "$CASE_DIR/models"
default_voice = "ru_RU-denis-medium"
default_language = "ru-RU"
num_threads = 3
EOF
  chmod 0600 -- "$engine_conf"
  cat > "$root_conf" <<'EOF'
# existing user config
socket = "/var/tmp/voicego-test-fixture/existing.sock"

[logging]
level = "debug"
EOF
  chmod 0600 -- "$root_conf"
  printf 'old plugin bytes\n' > "$plugin_file"; chmod 0755 -- "$plugin_file"
  printf 'old onnx lib bytes\n' > "$lib_dir/libonnxruntime.so"; chmod 0644 -- "$lib_dir/libonnxruntime.so"
  printf 'old c-api lib bytes\n' > "$lib_dir/libsherpa-onnx-c-api.so"; chmod 0644 -- "$lib_dir/libsherpa-onnx-c-api.so"
  printf 'old license bytes\n' > "$data_dir/onnxruntime-LICENSE.txt"; chmod 0644 -- "$data_dir/onnxruntime-LICENSE.txt"
  local engine_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)

  run_install_ok existing --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/elsewhere" \
    --default-voice en_US-amy-low --default-language en-US --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "engine config already exists; ignoring --models-dir/--default-voice/--default-language" "ignored engine flags warning"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "existing engine config untouched"
  assert_mode "$engine_conf" 600
  parse_toml "$root_conf" '
assert doc["logging"]["level"] == "debug", doc
matching = [e for e in doc["engines"]["engine"] if isinstance(e, dict) and e.get("name") == "piper"]
assert len(matching) == 1, doc
assert matching[0]["config"] == "'"$engine_conf"'", matching
'
  assert_mode "$root_conf" 600
  assert_contains "$(cat "$root_conf")" "# existing user config" "existing root prefix preserved"
  assert_symlink "$plugin_file" "piper/$PLUGIN"
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$(sha256sum "$SCRATCH/fixtures/$ENGINE/plugin" | cut -d' ' -f1)" "plugin updated"
  grep -q 'MIT fixture onnxruntime' "$data_dir/onnxruntime-LICENSE.txt" || fail_test "license updated"
  assert_file "$lib_dir/libsherpa-onnx-cxx-api.so"

  local backup_dir
  backup_dir=$(find "$XDG_STATE_HOME/voicego/backups" -mindepth 1 -maxdepth 1 -type d | head -1)
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "yes	755	$plugin_file" "plugin backed up with mode"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "yes	600	$root_conf" "root backed up with mode"
  assert_contains "$(cat "$backup_dir/manifest.tsv")" "yes	644	$lib_dir/libonnxruntime.so" "library backed up with mode"
  local rel=${plugin_file#/}
  assert_file "$backup_dir/files/$rel"
  assert_eq "$(cat "$backup_dir/files/$rel")" "old plugin bytes" "plugin backup content"
  assert_no_forbidden

  # Existing root config with a piper stanza is byte-for-byte untouched.
  new_case existing_stanza
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  engine_conf="$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")"
  cat > "$engine_conf" <<EOF
models_path = "$CASE_DIR/models"
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 2
EOF
  cat > "$root_conf" <<EOF
# custom placement comment
[logging]
level = "info"

[[engines.engine]]
config = "$engine_conf"
enabled = false
load = "lazy"
name = "piper"
validate = "warn"
# trailing comment
EOF
  local root_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  run_install_ok existing_stanza --bundle "$CASE_DIR/bundle"
  assert_contains "$LAST_OUT" "unchanged: $root_conf" "existing stanza root unchanged"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "existing stanza engine untouched"
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "existing stanza root untouched"
  assert_no_forbidden
}

test_no_seed_invalid_config_and_conflicts() {
  new_case no_seed
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  if [[ ! -e /etc/voicego/voicego.toml ]]; then
    run_install_fail no_seed --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
      --default-voice en_US-amy-low --default-language en-US
    assert_contains "$LAST_ERR" "no user config" "no seed error"
    assert_no_voicego_tree
  fi
  run_install_fail missing_seed --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/no-such-seed" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "--from-config seed not found" "missing seed"
  assert_no_voicego_tree

  write_seed "$CASE_DIR/bad-seed.toml"
  printf 'this is [ not toml\n' > "$CASE_DIR/bad-seed.toml"
  run_install_fail bad_seed --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/bad-seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "invalid TOML in seed config" "invalid seed"
  assert_no_voicego_tree

  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  run_install_fail engine_path_dir --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/no-such-seed" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "engine config path is a directory" "engine dir conflict"
  rm -rf -- "$XDG_CONFIG_HOME"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/voicego.toml"
  run_install_fail root_path_dir --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/no-such-seed" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "target path is a directory" "root dir conflict"
  rm -rf -- "$XDG_CONFIG_HOME"

  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$XDG_DATA_HOME/voicego/plugins"
  chmod 0775 -- "$XDG_DATA_HOME/voicego/plugins"
  run_install_fail plugin_dir_writable --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "group/world-writable" "plugin dir writable failure"
  assert_contains "$LAST_ERR" "chmod go-w" "chmod remediation"
  assert_not_exists "$XDG_CONFIG_HOME/voicego/engines/piper.toml"

  chmod 0755 -- "$XDG_DATA_HOME/voicego/plugins"
  mkdir -p -- "$XDG_DATA_HOME/voicego/plugins/piper"
  printf 'not a directory\n' > "$XDG_DATA_HOME/voicego/plugins/piper/lib"
  run_install_fail plugin_lib_file --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "target path exists and is not a directory: $XDG_DATA_HOME/voicego/plugins/piper/lib" "plugin lib file conflict"
  assert_not_exists "$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  assert_not_exists "$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  rm -f -- "$XDG_DATA_HOME/voicego/plugins/piper/lib"

  # Existing engine config invalid TOML fails before writing anything new.
  new_case invalid_existing
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines"
  printf 'models_path = [broken\n' > "$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  local before
  before=$(sha256sum "$XDG_CONFIG_HOME/voicego/engines/piper.toml" | cut -d' ' -f1)
  run_install_fail invalid_existing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_ERR" "cannot parse existing engine config" "invalid existing config"
  assert_eq "$(sha256sum "$XDG_CONFIG_HOME/voicego/engines/piper.toml" | cut -d' ' -f1)" "$before" "invalid existing untouched"
  assert_not_exists "$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  assert_no_forbidden
}

test_rollback_lint_failure() {
  new_case rollback_lint_fresh
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  export SPY_VOICEGOD_FAIL=7
  run_install_fail lint_fresh --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "voicegod -lint rejected the candidate config" "lint rejection"
  assert_contains "$LAST_OUT" "rollback complete" "rollback completion"
  assert_no_voicego_tree
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 0
  assert_no_forbidden

  new_case rollback_lint_existing
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local lib_dir="$XDG_DATA_HOME/voicego/plugins/piper/lib"
  local data_dir="$XDG_DATA_HOME/voicego/piper"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")" "$lib_dir" "$data_dir"
  cat > "$engine_conf" <<EOF
# sentinel engine config
models_path = "$CASE_DIR/models"
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 2
EOF
  chmod 0640 -- "$engine_conf"
  cp -- "$CASE_DIR/seed.toml" "$root_conf"; chmod 0640 -- "$root_conf"
  printf 'sentinel plugin\n' > "$plugin_file"; chmod 0755 -- "$plugin_file"
  printf 'sentinel onnx lib\n' > "$lib_dir/libonnxruntime.so"; chmod 0640 -- "$lib_dir/libonnxruntime.so"
  printf 'sentinel c-api lib\n' > "$lib_dir/libsherpa-onnx-c-api.so"; chmod 0644 -- "$lib_dir/libsherpa-onnx-c-api.so"
  printf 'sentinel license\n' > "$data_dir/onnxruntime-LICENSE.txt"; chmod 0640 -- "$data_dir/onnxruntime-LICENSE.txt"
  local engine_before root_before plugin_before lib_before lic_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  plugin_before=$(sha256sum "$plugin_file" | cut -d' ' -f1)
  lib_before=$(sha256sum "$lib_dir/libonnxruntime.so" | cut -d' ' -f1)
  lic_before=$(sha256sum "$data_dir/onnxruntime-LICENSE.txt" | cut -d' ' -f1)
  export SPY_VOICEGOD_FAIL=9
  run_install_fail lint_existing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_OUT" "rollback complete" "existing rollback complete"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "engine restored"
  assert_mode "$engine_conf" 640
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "root restored"
  assert_mode "$root_conf" 640
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$plugin_before" "plugin restored"
  assert_mode "$plugin_file" 755
  assert_eq "$(sha256sum "$lib_dir/libonnxruntime.so" | cut -d' ' -f1)" "$lib_before" "onnxruntime library restored"
  assert_mode "$lib_dir/libonnxruntime.so" 640
  assert_eq "$(sha256sum "$data_dir/onnxruntime-LICENSE.txt" | cut -d' ' -f1)" "$lic_before" "license restored"
  assert_mode "$data_dir/onnxruntime-LICENSE.txt" 640
  assert_not_exists "$lib_dir/libsherpa-onnx-cxx-api.so"
  assert_not_exists "$XDG_STATE_HOME/voicego/backups"
  assert_spy_count voicego-plugin 0
  assert_no_forbidden
}

test_rollback_plugin_check_failure() {
  new_case rollback_plugin_fresh
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  export SPY_PLUGIN_FAIL=5
  run_install_fail plugin_fresh --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "voicego-plugin check failed" "plugin check rejection"
  assert_contains "$LAST_OUT" "rollback complete" "plugin rollback complete"
  assert_no_voicego_tree
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  new_case rollback_plugin_existing
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local lib_dir="$XDG_DATA_HOME/voicego/plugins/piper/lib"
  local data_dir="$XDG_DATA_HOME/voicego/piper"
  mkdir -p -- "$(dirname "$engine_conf")" "$(dirname "$root_conf")" "$lib_dir" "$data_dir"
  cat > "$engine_conf" <<EOF
# sentinel engine config
models_path = "$CASE_DIR/models"
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 2
EOF
  cat > "$root_conf" <<'EOF'
# pre-existing user config without piper
[logging]
level = "info"
EOF
  printf 'sentinel plugin\n' > "$plugin_file"; chmod 0755 -- "$plugin_file"
  printf 'sentinel onnx lib\n' > "$lib_dir/libonnxruntime.so"; chmod 0644 -- "$lib_dir/libonnxruntime.so"
  printf 'sentinel license\n' > "$data_dir/onnxruntime-LICENSE.txt"; chmod 0644 -- "$data_dir/onnxruntime-LICENSE.txt"
  local engine_before root_before plugin_before lib_before lic_before
  engine_before=$(sha256sum "$engine_conf" | cut -d' ' -f1)
  root_before=$(sha256sum "$root_conf" | cut -d' ' -f1)
  plugin_before=$(sha256sum "$plugin_file" | cut -d' ' -f1)
  lib_before=$(sha256sum "$lib_dir/libonnxruntime.so" | cut -d' ' -f1)
  lic_before=$(sha256sum "$data_dir/onnxruntime-LICENSE.txt" | cut -d' ' -f1)
  export SPY_PLUGIN_FAIL=6
  run_install_fail plugin_existing --bundle "$CASE_DIR/bundle" --from-config "$CASE_DIR/seed.toml"
  assert_contains "$LAST_OUT" "rollback complete" "existing plugin rollback complete"
  assert_eq "$(sha256sum "$engine_conf" | cut -d' ' -f1)" "$engine_before" "engine restored"
  assert_eq "$(sha256sum "$root_conf" | cut -d' ' -f1)" "$root_before" "root restored without stanza"
  assert_eq "$(sha256sum "$plugin_file" | cut -d' ' -f1)" "$plugin_before" "plugin restored"
  assert_eq "$(sha256sum "$lib_dir/libonnxruntime.so" | cut -d' ' -f1)" "$lib_before" "onnxruntime restored"
  assert_eq "$(sha256sum "$data_dir/onnxruntime-LICENSE.txt" | cut -d' ' -f1)" "$lic_before" "license restored"
  assert_not_exists "$lib_dir/libsherpa-onnx-c-api.so"
  assert_not_exists "$lib_dir/libsherpa-onnx-cxx-api.so"
  assert_not_exists "$data_dir/sherpa-onnx-LICENSE.txt"
  assert_not_exists "$XDG_STATE_HOME/voicego/backups"
  assert_no_forbidden
}

test_dry_run_bundle_and_source_write_nothing() {
  new_case dry_run_bundle
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  add_forbidden_spy go
  add_forbidden_spy ldd
  run_install_ok dry_bundle --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US --dry-run
  assert_contains "$LAST_OUT" "Runtime preflight would run ldd on" "dry run ldd skipped"
  assert_contains "$LAST_OUT" "Dry run: no files will be written and no validation/build commands will be run." "dry run notice"
  assert_contains "$LAST_OUT" "Source: verified bundle" "dry run source"
  assert_contains "$LAST_OUT" "default voice: en_US-amy-low (language en-US)" "dry run voice"
  assert_contains "$LAST_OUT" "Dry run complete: nothing was written." "dry run complete"
  assert_no_voicego_tree
  assert_eq "$(cat "$SPY_LOG")" "" "dry run ran no validators"
  assert_no_forbidden
  [[ ! -e $HOME/.config && ! -e $HOME/.local ]] || fail_test "dry run wrote under HOME"

  new_case dry_run_source_build_only
  add_forbidden_spy go
  add_forbidden_spy ldd
  run_install_ok dry_build --voicego-repo "$REPO_ROOT" --build-only --out "$CASE_DIR/out" \
    --sherpa-lib-dir "$CASE_DIR/sherpalibs" --dry-run
  assert_contains "$LAST_OUT" "Build: would run" "build-only dry run command"
  assert_contains "$LAST_OUT" "build_bundle.py" "build-only dry run script"
  assert_contains "$LAST_OUT" "--sherpa-lib-dir" "build-only forwarded libs"
  assert_not_exists "$CASE_DIR/out"
  assert_no_voicego_tree
  assert_no_forbidden

  new_case dry_run_source_full
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  add_forbidden_spy go
  add_forbidden_spy ldd
  run_install_ok dry_full --voicego-repo "$REPO_ROOT" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --dry-run
  assert_contains "$LAST_OUT" "Build: would run" "source full dry run build"
  assert_contains "$LAST_OUT" "Source: would verify built bundle" "source full dry run verify"
  assert_contains "$LAST_OUT" "Dry run: no files will be written and no validation/build commands will be run." "source full dry run notice"
  assert_contains "$LAST_OUT" "Dry run complete: nothing was written." "source full dry run complete"
  assert_no_voicego_tree
  assert_no_forbidden
}

test_source_mode_installer_flow() {
  local base_bundle="$SCRATCH/fixtures/source-bundle"
  local fdir="$SCRATCH/fixtures/$ENGINE"
  rm -rf -- "$base_bundle"
  mkdir -p -- "$base_bundle/lib"
  install -m 0755 -- "$fdir/plugin" "$base_bundle/$PLUGIN"
  install -m 0644 -- "$EXAMPLE" "$base_bundle/piper.example.toml"
  install -m 0644 -- "$fdir/lib/libonnxruntime.so" "$base_bundle/lib/libonnxruntime.so"
  install -m 0644 -- "$fdir/lib/libsherpa-onnx-c-api.so" "$base_bundle/lib/libsherpa-onnx-c-api.so"
  install -m 0644 -- "$fdir/lib/libsherpa-onnx-cxx-api.so" "$base_bundle/lib/libsherpa-onnx-cxx-api.so"
  printf 'MIT fixture onnxruntime license text\n' > "$base_bundle/onnxruntime-LICENSE.txt"
  printf 'Apache fixture sherpa-onnx license text\n' > "$base_bundle/sherpa-onnx-LICENSE.txt"
  chmod 0644 -- "$base_bundle/onnxruntime-LICENSE.txt" "$base_bundle/sherpa-onnx-LICENSE.txt"
  write_manifest "$base_bundle" "$ENGINE"

  new_case source_build_only
  local fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_spy go
  printf 'onnx license fixture\n' > "$CASE_DIR/onnx-license.txt"
  printf 'sherpa license fixture\n' > "$CASE_DIR/sherpa-license.txt"
  printf '#!/bin/sh\nexit 0\n' > "$CASE_DIR/patchelf-stub"
  chmod 0755 -- "$CASE_DIR/patchelf-stub"
  mkdir -p -- "$CASE_DIR/sh-libs"
  export STUB_BUNDLE="$base_bundle"
  run_install_ok build_only --voicego-repo "$fake" --build-only --out "$CASE_DIR/out" \
    --patchelf "$CASE_DIR/patchelf-stub" --sherpa-lib-dir "$CASE_DIR/sh-libs" \
    --onnxruntime-license "$CASE_DIR/onnx-license.txt" --sherpa-license "$CASE_DIR/sherpa-license.txt"
  assert_file "$CASE_DIR/out/plugin.json"
  assert_file "$CASE_DIR/out/$PLUGIN"
  assert_contains "$LAST_OUT" "Built bundle: $CASE_DIR/out" "built bundle message"
  assert_no_voicego_tree
  assert_no_forbidden
  python3 - "$STUB_LOG" "$CASE_DIR/out" "$CASE_DIR" <<'PY'
import json, sys
args = json.loads(open(sys.argv[1], encoding="utf-8").read().splitlines()[-1])
out, case = sys.argv[2:4]
def value(flag):
    return args[args.index(flag) + 1]
assert value("--out") == out, args
assert value("--patchelf") == case + "/patchelf-stub", args
assert value("--sherpa-lib-dir") == case + "/sh-libs", args
assert value("--onnxruntime-license") == case + "/onnx-license.txt", args
assert value("--sherpa-license") == case + "/sherpa-license.txt", args
PY

  # Full source install with a caller-owned --work-dir (preserved afterwards).
  new_case source_full_workdir
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_spy go
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  mkdir -p -- "$CASE_DIR/work"
  export STUB_BUNDLE="$base_bundle"
  run_install_ok source_workdir --voicego-repo "$fake" --work-dir "$CASE_DIR/work" \
    --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml" \
    --default-voice en_US-amy-low --default-language en-US
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  assert_file "$CASE_DIR/work/bundle/plugin.json"
  assert_contains "$LAST_OUT" "Installation complete." "source full install complete"
  assert_contains "$(cat "$STUB_LOG")" "--out" "builder logged"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  # Owned work directory under XDG cache is removed after a successful install.
  new_case source_full_owned_cleanup
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_spy go
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  export STUB_BUNDLE="$base_bundle"
  run_install_ok source_owned --voicego-repo "$fake" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  if find "$XDG_CACHE_HOME/voicego" -maxdepth 1 -name 'piper-work.*' -print -quit 2>/dev/null | grep -q .; then
    fail_test "owned source work directory was not removed"
  fi
  assert_no_forbidden

  # Failed source build preserves its work directory for inspection.
  new_case source_build_failure
  fake="$CASE_DIR/fakerepo"
  install_fake_builder_repo "$fake" "$base_bundle"
  add_forbidden_spy go
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  export STUB_BUNDLE="$base_bundle"
  export STUB_FAIL=1
  run_install_fail source_fail --voicego-repo "$fake" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "build_bundle.py failed" "builder failure surfaced"
  assert_contains "$LAST_ERR" "work directory preserved:" "workdir preservation warning"
  preserved=$(find "$XDG_CACHE_HOME/voicego" -maxdepth 1 -name 'piper-work.*' -type d -print -quit)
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
  add_forbidden_spy go
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  printf 'not a directory\n' > "$CASE_DIR/workfile"
  export STUB_BUNDLE="$base_bundle"
  run_install_fail workdir_file --voicego-repo "$fake" --work-dir "$CASE_DIR/workfile" \
    --models-dir "$CASE_DIR/models" --from-config "$CASE_DIR/seed.toml" \
    --default-voice en_US-amy-low --default-language en-US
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
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  local out="$CASE_DIR/standalone.out" err="$CASE_DIR/standalone.err"
  if ! "$standalone" --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US >"$out" 2>"$err"; then
    cat -- "$err" >&2
    fail_test "standalone copied installer failed"
  fi
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$XDG_DATA_HOME/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  assert_file "$XDG_DATA_HOME/voicego/plugins/piper/lib/libsherpa-onnx-c-api.so"
  assert_file "$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  assert_no_forbidden

  new_case custom_xdg
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  export XDG_CONFIG_HOME="$CASE_DIR/custom/config"
  export XDG_DATA_HOME="$CASE_DIR/custom/data"
  export XDG_STATE_HOME="$CASE_DIR/custom/state"
  export XDG_CACHE_HOME="$CASE_DIR/custom/cache"
  run_install_ok custom --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_file "$CASE_DIR/custom/data/voicego/plugins/piper/$PLUGIN"
  assert_symlink "$CASE_DIR/custom/data/voicego/plugins/$PLUGIN" "piper/$PLUGIN"
  assert_file "$CASE_DIR/custom/data/voicego/plugins/piper/lib/libonnxruntime.so"
  assert_file "$CASE_DIR/custom/config/voicego/engines/piper.toml"
  assert_file "$CASE_DIR/custom/config/voicego/voicego.toml"
  assert_dir "$CASE_DIR/custom/state/voicego/backups"
  assert_not_exists "$HOME/.config/voicego"
  assert_not_exists "$HOME/.local/share/voicego"
  assert_no_forbidden
}

test_symlink_root_config() {
  new_case symlink_append
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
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
  run_install_fail symlink_append --bundle "$CASE_DIR/bundle" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  assert_contains "$LAST_ERR" "refusing to modify symlinked root config: $root_conf -> $target" "symlink root rejection"
  [[ -L $root_conf ]] || fail_test "symlink root config was replaced"
  assert_eq "$(readlink -- "$root_conf")" "$target" "symlink target preserved"
  assert_eq "$(sha256sum "$target" | cut -d' ' -f1)" "$target_before" "symlink target unchanged"
  assert_not_exists "$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  assert_not_exists "$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  assert_no_forbidden

  # A symlinked root config that already lists piper stays untouched.
  new_case symlink_existing_stanza
  make_bundle "$CASE_DIR/bundle"
  make_models "$CASE_DIR/models"
  root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  target="$CASE_DIR/dotfiles/voicego.toml"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  mkdir -p -- "$(dirname "$target")" "$(dirname "$root_conf")" "$(dirname "$engine_conf")"
  cat > "$engine_conf" <<EOF
models_path = "$CASE_DIR/models"
default_voice = "en_US-amy-low"
default_language = "en-US"
num_threads = 2
EOF
  cat > "$target" <<EOF
[logging]
level = "info"

[[engines.engine]]
name = "piper"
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
  if [[ ! -f $REPO_ROOT/cmd/voicego-engine-piper/backend_real.go \
        || ! -f $REPO_ROOT/cmd/voicego-engine-piper/rpath_real.go ]]; then
    skip "actual_source_build_and_install" "legacy pre-1.2.0 piper backend sources are frozen in history; bundle tests cover the installed legacy path"
    return 0
  fi
  local sherpa_dir=
  if [[ -n $GO_BIN ]]; then
    local gopath=$REPO_ROOT/.toolchain/gopath
    local candidate
    for candidate in "$gopath"/pkg/mod/github.com/k2-fsa/sherpa-onnx-go-linux@*/lib/x86_64-unknown-linux-gnu; do
      if [[ -f $candidate/libsherpa-onnx-c-api.so && -f $candidate/libonnxruntime.so ]]; then
        sherpa_dir=$candidate
        break
      fi
    done
  fi
  if [[ -z $sherpa_dir || -z $GO_BIN ]]; then
    skip "actual_source_build_and_install" "sherpa-onnx module libraries or Go toolchain not available"
    return 0
  fi

  new_case actual_build_only
  install_go_wrapper
  allow_real_git
  run_install_ok actual_build --voicego-repo "$REPO_ROOT" --build-only --out "$CASE_DIR/out"
  assert_file "$CASE_DIR/out/plugin.json"
  assert_file "$CASE_DIR/out/$PLUGIN"
  assert_file "$CASE_DIR/out/lib/libsherpa-onnx-c-api.so"
  assert_file "$CASE_DIR/out/lib/libonnxruntime.so"
  assert_file "$CASE_DIR/out/lib/libsherpa-onnx-cxx-api.so"
  local needed
  needed=$(readelf -d "$CASE_DIR/out/$PLUGIN" | grep NEEDED)
  assert_contains "$needed" "libsherpa-onnx-c-api.so" "actual plugin links c-api"
  assert_not_contains "$needed" "libonnxruntime.so" "plugin does not directly link onnxruntime"
  assert_not_contains "$needed" "libRHVoice" "no rhvoice link"
  local actual_dynamic
  actual_dynamic=$(readelf -d "$CASE_DIR/out/$PLUGIN")
  assert_contains "$actual_dynamic" 'Library runpath: [$ORIGIN/lib:$ORIGIN]' 'actual plugin RUNPATH is exactly $ORIGIN/lib:$ORIGIN'
  assert_not_contains "$actual_dynamic" "$REPO_ROOT" "actual plugin RUNPATH has no repo path"
  assert_not_contains "$actual_dynamic" "/pkg/mod/" "actual plugin RUNPATH has no module cache path"
  assert_contains "$(cat "$CASE_DIR/out/plugin.json")" '"engine": "piper"' "actual manifest engine"
  assert_contains "$(cat "$CASE_DIR/out/plugin.json")" '"schema_version": 2' "actual manifest schema 2"
  local built_libs=()
  local built_lib
  for built_lib in "$CASE_DIR/out/lib/"*; do
    built_libs+=("${built_lib##*/}")
  done
  assert_no_voicego_tree
  assert_no_forbidden

  new_case actual_full_install
  install_go_wrapper
  allow_real_git
  make_models "$CASE_DIR/models"
  write_seed "$CASE_DIR/seed.toml"
  run_install_ok actual_full --voicego-repo "$REPO_ROOT" --models-dir "$CASE_DIR/models" \
    --from-config "$CASE_DIR/seed.toml" --default-voice en_US-amy-low --default-language en-US
  local plugin_file="$XDG_DATA_HOME/voicego/plugins/piper/$PLUGIN"
  local plugin_link="$XDG_DATA_HOME/voicego/plugins/$PLUGIN"
  local lib_dir="$XDG_DATA_HOME/voicego/plugins/piper/lib"
  assert_file "$plugin_file"; assert_mode "$plugin_file" 755
  assert_symlink "$plugin_link" "piper/$PLUGIN"
  local lib
  for lib in libonnxruntime.so libsherpa-onnx-c-api.so libsherpa-onnx-cxx-api.so; do
    assert_file "$lib_dir/$lib"; assert_mode "$lib_dir/$lib" 644
  done
  for lib in "${built_libs[@]}"; do
    assert_file "$lib_dir/$lib"; assert_mode "$lib_dir/$lib" 644
  done
  assert_file "$XDG_CONFIG_HOME/voicego/engines/piper.toml"
  assert_file "$XDG_CONFIG_HOME/voicego/voicego.toml"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden
  local ldd_out
  ldd_out=$(env -u LD_LIBRARY_PATH ldd -- "$plugin_file" 2>&1)
  assert_contains "$ldd_out" "libsherpa-onnx-c-api.so => $lib_dir/libsherpa-onnx-c-api.so" "actual ldd c-api bundled"
  assert_contains "$ldd_out" "libonnxruntime.so => $lib_dir/libonnxruntime.so" "actual ldd onnxruntime bundled"
  local cxx_ldd
  cxx_ldd=$(env -u LD_LIBRARY_PATH ldd -- "$lib_dir/libsherpa-onnx-cxx-api.so" 2>&1)
  assert_contains "$cxx_ldd" "libsherpa-onnx-c-api.so => $lib_dir/libsherpa-onnx-c-api.so" "actual cxx-api resolves bundled c-api"
  assert_contains "$cxx_ldd" "libonnxruntime.so => $lib_dir/libonnxruntime.so" "actual cxx-api resolves bundled onnxruntime"
  if find "$XDG_CACHE_HOME/voicego" -maxdepth 2 -name 'libonnxruntime.so' -print -quit 2>/dev/null | grep -q .; then
    fail_test "actual source workdir was not cleaned up"
  fi
}

prepare_fixture

run_test "cli_guards_and_usage" test_cli_guards_and_usage
run_test "home_validation_and_xdg_fallback" test_home_validation_and_xdg_fallback
run_test "bundle_verification_matrix" test_bundle_verification_matrix
run_test "runtime_preflight_diagnostics" test_runtime_preflight_diagnostics
run_test "models_selection_and_remediation" test_models_selection_and_remediation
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
