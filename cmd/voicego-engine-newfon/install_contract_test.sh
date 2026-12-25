#!/usr/bin/env bash
# Automated contract tests for voicego-engine-newfon/install-linux.sh.
#
# Runs with no arguments. Every scenario uses a scratch HOME/XDG tree and
# stubbed validation/network/service tools; the real HOME, production voicegod,
# systemd/session bus, speech-dispatcher and audio devices are never touched.
# The installer is always invoked as a child process with isolated environment.
set -Eeuo pipefail
umask 022

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
INSTALLER="$SCRIPT_DIR/install-linux.sh"
REPO_ROOT=$(cd -- "$SCRIPT_DIR/../.." && pwd)

if [[ ! -f $INSTALLER ]]; then
  printf 'error: installer not found: %s\n' "$INSTALLER" >&2
  exit 1
fi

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
SCRATCH=$(mktemp -d "$TMP_BASE/newfon-install-test.XXXXXX")

cleanup() {
  local rc=$?
  trap - EXIT INT TERM HUP
  if [[ -n ${SCRATCH:-} && $SCRATCH == "$TMP_BASE"/newfon-install-test.* && -d $SCRATCH ]]; then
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
      tail -n 30 "$err" >&2
    fi
    if [[ -s $out ]]; then
      printf -- '--- stdout (tail) ---\n' >&2
      tail -n 20 "$out" >&2
    fi
  fi
  rm -f -- "$out" "$err"
}

fail_test() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

assert_eq() {
  local got=$1 want=$2 label=${3:-equality}
  [[ $got == "$want" ]] || fail_test "$label: got [$got], want [$want]"
}

assert_contains() {
  local hay=$1 needle=$2 label=${3:-contains}
  [[ $hay == *"$needle"* ]] || fail_test "$label: output does not contain [$needle]"
}

assert_not_contains() {
  local hay=$1 needle=$2 label=${3:-not-contains}
  [[ $hay != *"$needle"* ]] || fail_test "$label: output unexpectedly contains [$needle]"
}

assert_file() { [[ -f $1 ]] || fail_test "expected regular file: $1"; }
assert_dir() { [[ -d $1 ]] || fail_test "expected directory: $1"; }
assert_not_exists() { [[ ! -e $1 && ! -L $1 ]] || fail_test "expected absent: $1"; }

assert_mode() {
  local got
  got=$(stat -c '%a' -- "$1")
  assert_eq "$got" "$2" "mode of $1"
}

assert_file_equals() {
  cmp -s -- "$1" "$2" || fail_test "file contents differ: $1 vs $2"
}

assert_empty_file() {
  [[ ! -s $1 ]] || fail_test "expected empty file: $1 (content: $(head -c 200 -- "$1"))"
}

assert_no_forbidden() {
  if [[ -s $FORBIDDEN_LOG ]]; then
    fail_test "service/network/audio tool was invoked: $(tr '\n' ';' < "$FORBIDDEN_LOG")"
  fi
}

assert_spy_count() {
  local tool=$1 want=$2 count
  count=$(grep -c "^tool=$tool\$" "$SPY_LOG" || true)
  assert_eq "$count" "$want" "spy invocation count for $tool"
}

assert_xdg_absent() {
  assert_not_exists "$XDG_CONFIG_HOME/voicego"
  assert_not_exists "$XDG_DATA_HOME/voicego"
  assert_not_exists "$XDG_STATE_HOME/voicego"
}

assert_home_empty() {
  local entry
  entry=$(find "$HOME" -mindepth 1 -print -quit)
  assert_eq "$entry" "" "HOME entries after dry-run"
}

setup_env() {
  local root=$1
  mkdir -p -- "$root/home" "$root/bin" "$root/tmp"
  export HOME="$root/home"
  export XDG_CONFIG_HOME="$root/xdg-config"
  export XDG_DATA_HOME="$root/xdg-data"
  export XDG_CACHE_HOME="$root/xdg-cache"
  export XDG_STATE_HOME="$root/xdg-state"
  export TMPDIR="$root/tmp"
  export PATH="$root/bin:/usr/bin:/bin"
  export SPY_LOG="$root/spy.log"
  export FORBIDDEN_LOG="$root/forbidden.log"
  export TOOL_LOG="$root/tools.log"
  export BUILD_SPY_LOG="$root/build.log"
  unset LOCPATH SPY_VOICEGOD_FAIL SPY_PLUGIN_FAIL BUILD_SPY_MODE || true
  : > "$SPY_LOG"
  : > "$FORBIDDEN_LOG"
  : > "$TOOL_LOG"
  : > "$BUILD_SPY_LOG"
}

install_spies() {
  local bin=$1 name
  cat > "$bin/voicegod" <<'EOF'
#!/bin/bash
set -euo pipefail
{
  printf 'tool=voicegod\n'
  printf 'cwd=%s\n' "$PWD"
  for arg in "$@"; do printf 'arg=%s\n' "$arg"; done
  printf 'env_VOICEGO_PLUGIN_CONFIG=%s\n' "${VOICEGO_PLUGIN_CONFIG:-}"
} >> "${SPY_LOG:?}"
if [[ ${SPY_VOICEGOD_FAIL:-0} != 0 ]]; then
  printf 'spy voicegod: rejected candidate config\n' >&2
  exit "${SPY_VOICEGOD_FAIL}"
fi
exit 0
EOF
  cat > "$bin/voicego-plugin" <<'EOF'
#!/bin/bash
set -euo pipefail
{
  printf 'tool=voicego-plugin\n'
  printf 'cwd=%s\n' "$PWD"
  for arg in "$@"; do printf 'arg=%s\n' "$arg"; done
  printf 'env_VOICEGO_PLUGIN_CONFIG=%s\n' "${VOICEGO_PLUGIN_CONFIG:-}"
} >> "${SPY_LOG:?}"
if [[ ${SPY_PLUGIN_FAIL:-0} != 0 ]]; then
  printf 'spy voicego-plugin: check failed\n' >&2
  exit "${SPY_PLUGIN_FAIL}"
fi
exit 0
EOF
  for name in systemctl service sudo curl wget git go spd-say pactl pw-cli pulseaudio pipewire; do
    cat > "$bin/$name" <<'EOF'
#!/bin/bash
printf 'tool=%s args=%s\n' "${0##*/}" "$*" >> "${FORBIDDEN_LOG:?}"
exit 90
EOF
  done
  chmod 0755 -- "$bin/voicegod" "$bin/voicego-plugin" \
    "$bin/systemctl" "$bin/service" "$bin/sudo" "$bin/curl" "$bin/wget" \
    "$bin/git" "$bin/go" "$bin/spd-say" "$bin/pactl" "$bin/pw-cli" \
    "$bin/pulseaudio" "$bin/pipewire"
}

make_source_tool_stubs() {
  local bin=$1 name
  for name in git go cc ar; do
    cat > "$bin/$name" <<'EOF'
#!/bin/bash
printf 'tool=%s args=%s\n' "${0##*/}" "$*" >> "${TOOL_LOG:?}"
exit 0
EOF
    chmod 0755 -- "$bin/$name"
  done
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
  local dir=$1
  python3 - "$dir" <<'PY'
import hashlib
import json
import os
import stat
import sys
from pathlib import Path

root = Path(sys.argv[1])
files = {}
for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
    dirnames.sort()
    for name in sorted(filenames):
        p = Path(dirpath) / name
        if p.is_symlink() or not p.is_file():
            continue
        rel = p.relative_to(root).as_posix()
        if rel == "manifest.json":
            continue
        st = p.stat()
        files[rel] = {
            "sha256": hashlib.sha256(p.read_bytes()).hexdigest(),
            "mode": f"{stat.S_IMODE(st.st_mode):04o}",
        }
manifest = root / "manifest.json"
manifest.write_text(
    json.dumps({"schema_version": 1, "files": files}, indent=2, sort_keys=True) + "\n",
    encoding="utf-8",
)
os.chmod(manifest, 0o644)
PY
}

make_bundle() {
  local dir=$1 with_locale=${2:-no}
  mkdir -p -- "$dir"
  chmod 0755 -- "$dir"
  cat > "$dir/voicego-engine-newfon" <<'EOF'
#!/bin/sh
echo stub-newfon-plugin
EOF
  mkdir -p -- "$dir/lib"
  chmod 0755 -- "$dir/lib"
  printf 'stub librulexdb-newfon\n' > "$dir/lib/librulexdb-newfon.so.2"
  printf 'stub rulex database\n' > "$dir/rulex.db"
  {
    printf 'interpolation_multiplier = 4\n'
    printf 'interpolation_algorithm = "sinc"\n'
    sed -E 's/^[[:space:]]*sample_rate[[:space:]]*=.*/sample_rate = 22050/' \
      "$REPO_ROOT/cmd/voicego-engine-newfon/newfon.example.toml"
  } > "$dir/newfon.example.toml"
  printf 'Newfon license text\n' > "$dir/Newfon-LICENSE.txt"
  chmod 0755 -- "$dir/voicego-engine-newfon"
  chmod 0644 -- "$dir/lib/librulexdb-newfon.so.2" "$dir/rulex.db" \
    "$dir/newfon.example.toml" "$dir/Newfon-LICENSE.txt"
  if [[ $with_locale == yes ]]; then
    mkdir -p -- "$dir/locale/ru_RU.KOI8-R"
    chmod 0755 -- "$dir/locale" "$dir/locale/ru_RU.KOI8-R"
    printf 'LC_CTYPE placeholder\n' > "$dir/locale/ru_RU.KOI8-R/LC_CTYPE"
    chmod 0644 -- "$dir/locale/ru_RU.KOI8-R/LC_CTYPE"
  fi
  write_manifest "$dir"
}

setup_bundle_env() {
  local root=$1 with_locale=${2:-yes}
  setup_env "$root"
  install_spies "$root/bin"
  make_bundle "$root/bundle" "$with_locale"
  write_seed "$root/seed.toml"
}

mutate_manifest() {
  local dir=$1 kind=$2
  python3 - "$dir/manifest.json" "$kind" <<'PY'
import json
import sys
from pathlib import Path

path = Path(sys.argv[1])
kind = sys.argv[2]
doc = json.loads(path.read_text(encoding="utf-8"))
files = doc["files"]
empty_sha = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
if kind == "drop-required":
    files.pop("rulex.db")
elif kind == "list-self":
    files["manifest.json"] = {"sha256": "0" * 64, "mode": "0644"}
elif kind == "unsafe-path":
    files["../escape"] = {"sha256": "0" * 64, "mode": "0644"}
elif kind == "noncanonical":
    files["./rulex.db"] = files.pop("rulex.db")
elif kind == "absolute":
    files["/etc/passwd"] = {"sha256": "0" * 64, "mode": "0644"}
elif kind == "bad-digest":
    files["rulex.db"]["sha256"] = "z" * 64
elif kind == "missing-digest":
    files["rulex.db"].pop("sha256")
elif kind == "missing-mode":
    files["rulex.db"].pop("mode")
elif kind == "bad-mode":
    files["rulex.db"]["mode"] = "not-a-mode"
elif kind == "nonexec-manifest":
    files["voicego-engine-newfon"]["mode"] = "0644"
elif kind == "group-writable-manifest":
    files["voicego-engine-newfon"]["mode"] = "0666"
elif kind == "drop-license":
    files.pop("Newfon-LICENSE.txt")
elif kind == "empty-rulex":
    files["rulex.db"]["sha256"] = empty_sha
elif kind == "empty-license":
    files["Newfon-LICENSE.txt"]["sha256"] = empty_sha
elif kind == "missing-files":
    doc.pop("files", None)
elif kind == "schema-missing":
    doc.pop("schema_version", None)
elif kind == "schema-wrong":
    doc["schema_version"] = 2
elif kind == "schema-string":
    doc["schema_version"] = "1"
elif kind == "files-list":
    doc["files"] = []
elif kind == "uppercase-digest":
    files["rulex.db"]["sha256"] = files["rulex.db"]["sha256"].upper()
else:
    raise SystemExit(f"unknown manifest mutation: {kind}")
path.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")
PY
  chmod 0644 -- "$dir/manifest.json"
}

expected_root_with_stanza() {
  local original=$1 engine_conf=$2 out=$3
  python3 - "$original" "$engine_conf" "$out" <<'PY'
import json
import sys
from pathlib import Path

orig = Path(sys.argv[1]).read_bytes()
engine_conf = sys.argv[2]
stanza = (
    "# Added by voicego-engine-newfon install-linux.sh\n"
    "[[engines.engine]]\n"
    'name = "newfon"\n'
    "enabled = true\n"
    'load = "eager"\n'
    'validate = "strict"\n'
    f"config = {json.dumps(engine_conf, ensure_ascii=False)}\n"
).encode("utf-8")
sep = b""
if orig:
    if not orig.endswith(b"\n"):
        sep += b"\n"
    sep += b"\n"
Path(sys.argv[3]).write_bytes(orig + sep + stanza)
PY
}

make_fake_repo() {
  local repo=$1
  mkdir -p -- "$repo/cmd/voicego-engine-newfon"
  cat > "$repo/go.mod" <<'EOF'
module voicego

go 1.24
EOF
  cp -- "$REPO_ROOT/cmd/voicego-engine-newfon/newfon.example.toml" \
    "$repo/cmd/voicego-engine-newfon/newfon.example.toml"
  cat > "$repo/cmd/voicego-engine-newfon/build.py" <<'PY'
import json
import os
import pathlib
import shutil
import sys

args = sys.argv[1:]
out = None
newfon = None
i = 0
while i < len(args):
    if args[i] == "--out" and i + 1 < len(args):
        out = args[i + 1]
        i += 2
    elif args[i] == "--newfon" and i + 1 < len(args):
        newfon = args[i + 1]
        i += 2
    else:
        i += 1

log = os.environ.get("BUILD_SPY_LOG")
if log:
    with open(log, "a", encoding="utf-8") as fh:
        fh.write("args=" + json.dumps(args) + "\n")
        fh.write("cwd=" + os.getcwd() + "\n")
        fh.write("newfon=" + str(newfon) + "\n")

mode = os.environ.get("BUILD_SPY_MODE", "ok")
if mode == "fail":
    print("error: missing patch patches/0001-newfon.patch", file=sys.stderr)
    raise SystemExit(1)
if not out:
    print("build stub: --out missing", file=sys.stderr)
    raise SystemExit(2)
source = pathlib.Path(os.environ["BUILD_SPY_BUNDLE"])
target = pathlib.Path(out)
if target.exists():
    shutil.rmtree(target)
shutil.copytree(source, target)
PY
}

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

test_cli_guards_and_usage() {
  bash -n "$INSTALLER"
  bash -n "$SCRIPT_DIR/install_contract_test.sh"

  local help
  help=$(bash "$INSTALLER" --help)
  assert_contains "$help" "Usage: install-linux.sh" "help header"
  assert_contains "$help" "--bundle DIR" "help bundle option"
  assert_contains "$help" "--dry-run" "help dry-run option"

  local text
  text=$(<"$INSTALLER")
  local token
  for token in c2d0f91 SUDO_USER nayk /usr/local/libexec /etc/voicego/engines \
    newfon.patch /var/backups spd-say systemctl killall pkill; do
    assert_not_contains "$text" "$token" "stale/safety token in installer"
  done
  assert_contains "$text" "refusing to run as root" "root refusal guard"

  setup_env "$SCRATCH/cli-env"
  install_spies "$SCRATCH/cli-env/bin"

  usage_fail() {
    local label=$1
    shift
    local rc=0 out
    out=$(bash "$INSTALLER" "$@" 2>&1) || rc=$?
    assert_eq "$rc" 2 "$label exit code"
    assert_contains "$out" "error:" "$label error prefix"
  }
  usage_fail "unknown option" --bogus
  usage_fail "missing bundle value" --bundle
  usage_fail "unexpected positional" positional
  usage_fail "bundle plus repo conflict" --bundle "$SCRATCH/nope" --voicego-repo "$SCRATCH/repo"
  usage_fail "bundle plus build-only" --bundle "$SCRATCH/nope" --build-only
  usage_fail "out without build-only" --out "$SCRATCH/out"
  usage_fail "build-only with from-config" --build-only --from-config "$SCRATCH/seed"
  usage_fail "build-only with gorca" --build-only --configure-gorca
  assert_xdg_absent
  assert_home_empty
  assert_no_forbidden
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0

  if command -v unshare >/dev/null 2>&1 && unshare -r true >/dev/null 2>&1; then
    local rc=0 out
    out=$(unshare -r env HOME="$HOME" PATH="$PATH" bash "$INSTALLER" --dry-run 2>&1) || rc=$?
    assert_eq "$rc" 1 "root refusal exit code"
    assert_contains "$out" "refusing to run as root" "root refusal message"
  else
    printf 'note: unshare -r unavailable; root execution refusal checked statically only\n' >&2
  fi
}

test_home_validation_and_xdg_fallback() {
  setup_env "$SCRATCH/home-env"
  install_spies "$SCRATCH/home-env/bin"
  make_bundle "$SCRATCH/home-env/bundle" yes
  write_seed "$SCRATCH/home-env/seed.toml"

  local rc=0 out
  out=$(env -u HOME PATH="$PATH" bash "$INSTALLER" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "HOME unset"
  assert_contains "$out" "HOME must be set" "HOME unset message"

  rc=0
  out=$(env HOME=relative/home PATH="$PATH" bash "$INSTALLER" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "HOME relative"
  assert_contains "$out" "HOME must be an absolute path" "HOME relative message"

  rc=0
  out=$(env HOME=/ PATH="$PATH" bash "$INSTALLER" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "HOME root"
  assert_contains "$out" "HOME must be an absolute path" "HOME root message"

  rc=0
  out=$(env HOME="$SCRATCH/does-not-exist" PATH="$PATH" bash "$INSTALLER" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "HOME missing directory"
  assert_contains "$out" "HOME directory does not exist" "HOME missing message"

  # Invalid relative/root XDG variables fall back to HOME with warnings; a
  # trailing slash on HOME is normalized.
  rc=0
  out=$(env HOME="$HOME/" XDG_CONFIG_HOME=relative XDG_DATA_HOME=/ \
    XDG_CACHE_HOME=not-absolute XDG_STATE_HOME=bad \
    PATH="$PATH" bash "$INSTALLER" --dry-run --bundle "$SCRATCH/home-env/bundle" \
      --from-config "$SCRATCH/home-env/seed.toml" 2>&1) || rc=$?
  assert_eq "$rc" 0 "invalid XDG dry-run"
  assert_contains "$out" "ignoring non-absolute or root XDG_CONFIG_HOME" "XDG relative warning"
  assert_contains "$out" "ignoring non-absolute or root XDG_DATA_HOME" "XDG root warning"
  assert_contains "$out" "plugin dir: $HOME/.local/share/voicego/plugins" "XDG data fallback plugin path"
  assert_contains "$out" "data dir: $HOME/.local/share/voicego/newfon" "XDG data fallback path"
  assert_home_empty
  assert_xdg_absent
  assert_no_forbidden
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0

  # All-slash and root-normalizing XDG values must never resolve to /voicego.
  rc=0
  out=$(env HOME="$HOME" XDG_CONFIG_HOME=// XDG_DATA_HOME=/// \
    XDG_CACHE_HOME=/. XDG_STATE_HOME=/.. \
    PATH="$PATH" bash "$INSTALLER" --dry-run --bundle "$SCRATCH/home-env/bundle" \
      --from-config "$SCRATCH/home-env/seed.toml" 2>&1) || rc=$?
  assert_eq "$rc" 0 "all-slash XDG dry-run"
  assert_contains "$out" "ignoring non-absolute or root XDG_CONFIG_HOME=//" "XDG double-slash warning"
  assert_contains "$out" "ignoring non-absolute or root XDG_DATA_HOME=///" "XDG triple-slash warning"
  assert_contains "$out" "ignoring non-absolute or root XDG_CACHE_HOME=/." "XDG dot warning"
  assert_contains "$out" "ignoring non-absolute or root XDG_STATE_HOME=/.." "XDG dotdot warning"
  assert_contains "$out" "plugin dir: $HOME/.local/share/voicego/plugins" "XDG all-slash data fallback"
  assert_contains "$out" "engine config: $HOME/.config/voicego/engines/newfon.toml" "XDG all-slash config fallback"
  assert_contains "$out" "backup dir (if changes are needed): $HOME/.local/state/voicego/backups/" "XDG all-slash state fallback"
  assert_not_contains "$out" "plugin dir: /voicego" "no root voicego plugin path"
  assert_not_contains "$out" "engine config: /voicego" "no root voicego config path"
  assert_not_contains "$out" "backup dir (if changes are needed): /voicego" "no root voicego backup path"
  assert_home_empty
  assert_xdg_absent

  # Duplicate and trailing slashes on valid absolute paths are normalized.
  rc=0
  out=$(env HOME="$HOME" XDG_CONFIG_HOME="$HOME//.config//" \
    XDG_DATA_HOME="$HOME/.local//share/" XDG_CACHE_HOME="$HOME/.cache/" \
    XDG_STATE_HOME="$HOME/.local/state" \
    PATH="$PATH" bash "$INSTALLER" --dry-run --bundle "$SCRATCH/home-env/bundle" \
      --from-config "$SCRATCH/home-env/seed.toml" 2>&1) || rc=$?
  assert_eq "$rc" 0 "duplicate-slash XDG dry-run"
  assert_not_contains "$out" "ignoring non-absolute or root XDG" "no warning for normalizable XDG"
  assert_contains "$out" "plugin dir: $HOME/.local/share/voicego/plugins" "normalized data path"
  assert_contains "$out" "engine config: $HOME/.config/voicego/engines/newfon.toml" "normalized config path"
  assert_home_empty
  assert_xdg_absent

  # HOME itself must also reject all-slash/root-equivalent values.
  rc=0
  out=$(env HOME=// PATH="$PATH" bash "$INSTALLER" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "HOME double slash"
  assert_contains "$out" "HOME must be an absolute path" "HOME double slash message"
  assert_home_empty
  assert_xdg_absent
  assert_no_forbidden
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0
}

test_fresh_install_locale_seed_backup_idempotent() {
  local root="$SCRATCH/fresh"
  setup_bundle_env "$root" yes

  # An opt-in gorca config must stay untouched without --configure-gorca.
  mkdir -p -- "$XDG_CONFIG_HOME/gorca"
  cat > "$XDG_CONFIG_HOME/gorca/gorca.toml" <<'EOF'
[ui]
theme = "dark"

[speech]
rate = 50
EOF
  chmod 0640 -- "$XDG_CONFIG_HOME/gorca/gorca.toml"
  cp -p -- "$XDG_CONFIG_HOME/gorca/gorca.toml" "$root/gorca.orig"

  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  local data_dir="$XDG_DATA_HOME/voicego/newfon"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local backup_root="$XDG_STATE_HOME/voicego/backups"

  local out err
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/install.err")
  err=$(<"$root/install.err")

  assert_contains "$out" "Installation complete." "install completion"
  assert_contains "$out" "Bundled locale installed: $data_dir/locale/ru_RU.KOI8-R" "bundled locale message"
  assert_contains "$out" "Manual next step: restart your voicego user service when convenient; no service was started, stopped or reloaded and no audio was played." "manual next step"
  assert_contains "$out" "Backup: $backup_root/" "backup reported"
  assert_contains "$err" "creating user config from $root/seed.toml" "seed warning"
  assert_not_contains "$out$err" "system locale" "no system locale check when bundled"

  assert_file "$plugin_dir/voicego-engine-newfon"
  assert_file "$plugin_dir/lib/librulexdb-newfon.so.2"
  assert_file "$data_dir/rulex.db"
  assert_file "$data_dir/Newfon-LICENSE.txt"
  assert_file "$data_dir/locale/ru_RU.KOI8-R/LC_CTYPE"
  assert_file "$engine_conf"
  assert_file "$root_conf"
  assert_mode "$plugin_dir/voicego-engine-newfon" 755
  assert_mode "$plugin_dir/lib/librulexdb-newfon.so.2" 644
  assert_mode "$plugin_dir" 755
  assert_mode "$data_dir" 755
  assert_mode "$data_dir/rulex.db" 644
  assert_mode "$data_dir/Newfon-LICENSE.txt" 644
  assert_mode "$data_dir/locale/ru_RU.KOI8-R" 755
  assert_mode "$data_dir/locale/ru_RU.KOI8-R/LC_CTYPE" 644
  assert_mode "$engine_conf" 644
  assert_mode "$root_conf" 644
  assert_mode "$XDG_CONFIG_HOME/gorca/gorca.toml" 640
  assert_file_equals "$root/bundle/voicego-engine-newfon" "$plugin_dir/voicego-engine-newfon"
  assert_file_equals "$root/bundle/lib/librulexdb-newfon.so.2" "$plugin_dir/lib/librulexdb-newfon.so.2"
  assert_file_equals "$root/bundle/rulex.db" "$data_dir/rulex.db"
  assert_file_equals "$root/bundle/Newfon-LICENSE.txt" "$data_dir/Newfon-LICENSE.txt"
  assert_file_equals "$root/bundle/locale/ru_RU.KOI8-R/LC_CTYPE" "$data_dir/locale/ru_RU.KOI8-R/LC_CTYPE"
  assert_file_equals "$root/gorca.orig" "$XDG_CONFIG_HOME/gorca/gorca.toml"

  python3 - "$engine_conf" "$data_dir/rulex.db" <<'PY'
import sys
import tomllib
from pathlib import Path

text = Path(sys.argv[1]).read_text(encoding="utf-8")
doc = tomllib.loads(text)
assert doc.get("sample_rate") == 10000, doc.get("sample_rate")
assert doc.get("use_rulex") is True, doc.get("use_rulex")
assert doc.get("rulex_dictionary") == sys.argv[2], doc.get("rulex_dictionary")
assert doc.get("default_voice") == "newfon-male-1", doc.get("default_voice")
for legacy in ("interpolation_multiplier", "interpolation_algorithm"):
    assert legacy not in doc, legacy
    assert legacy not in text, legacy
PY

  expected_root_with_stanza "$root/seed.toml" "$engine_conf" "$root/expected-root.toml"
  assert_file_equals "$root/expected-root.toml" "$root_conf"
  python3 - "$root_conf" "$engine_conf" <<'PY'
import sys
import tomllib
from pathlib import Path

doc = tomllib.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
assert doc.get("socket") == "/var/tmp/voicego-test-fixture/contract.sock"
assert doc.get("logging") == {"level": "info"}
engines = doc.get("engines", {}).get("engine", [])
assert len(engines) == 1, engines
entry = engines[0]
assert entry == {
    "name": "newfon",
    "enabled": True,
    "load": "eager",
    "validate": "strict",
    "config": sys.argv[2],
}, entry
PY

  local backup_dir backup_count
  backup_count=$(find "$backup_root" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | wc -l)
  assert_eq "$backup_count" 1 "backup directory count"
  backup_dir=$(find "$backup_root" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | head -n1)
  assert_mode "$backup_dir" 700
  assert_file "$backup_dir/manifest.tsv"
  assert_mode "$backup_dir/manifest.tsv" 644
  assert_not_exists "$backup_dir/files"
  local target
  for target in "$plugin_dir/lib/librulexdb-newfon.so.2" "$plugin_dir/voicego-engine-newfon" \
    "$data_dir/rulex.db" "$data_dir/Newfon-LICENSE.txt" \
    "$data_dir/locale/ru_RU.KOI8-R/LC_CTYPE" "$engine_conf" "$root_conf"; do
    if ! grep -qF "$(printf 'no\tunknown\t%s' "$target")" "$backup_dir/manifest.tsv"; then
      fail_test "backup manifest missing entry for $target"
    fi
  done
  if grep -qF "$XDG_CONFIG_HOME/gorca/gorca.toml" "$backup_dir/manifest.tsv"; then
    fail_test "untouched gorca config was recorded in backup"
  fi

  local spy_text
  spy_text=$(<"$SPY_LOG")
  assert_contains "$spy_text" "tool=voicegod" "voicegod lint invoked"
  assert_contains "$spy_text" "arg=-lint" "voicegod lint flag"
  assert_contains "$spy_text" "arg=$XDG_CONFIG_HOME/voicego/.newfon-voicego." "voicegod candidate path"
  assert_contains "$spy_text" "tool=voicego-plugin" "plugin check invoked"
  assert_contains "$spy_text" "arg=$plugin_dir/voicego-engine-newfon" "plugin check target"
  assert_contains "$spy_text" "arg=--config" "plugin check config flag"
  assert_contains "$spy_text" "arg=$engine_conf" "plugin check config path"
  assert_contains "$spy_text" "env_VOICEGO_PLUGIN_CONFIG=$engine_conf" "plugin config env"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  # Second run must be idempotent: unchanged files, no new backup, no lint,
  # plugin check still runs, existing configs remain byte-identical.
  cp -p -- "$engine_conf" "$root/engine.after-first"
  cp -p -- "$root_conf" "$root/root.after-first"
  cp -p -- "$backup_dir/manifest.tsv" "$root/manifest.after-first"

  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/second.err")
  err=$(<"$root/second.err")
  assert_contains "$out" "unchanged: $plugin_dir/voicego-engine-newfon" "idempotent plugin unchanged"
  assert_contains "$out" "unchanged: $data_dir/rulex.db" "idempotent db unchanged"
  assert_contains "$out" "unchanged: $root_conf (newfon engine entry already present)" "existing newfon stanza"
  assert_contains "$out" "No files changed." "no files changed message"
  assert_contains "$err" "engine config already exists; leaving byte-for-byte untouched: $engine_conf" "existing engine config warning"
  assert_file_equals "$root/engine.after-first" "$engine_conf"
  assert_file_equals "$root/root.after-first" "$root_conf"
  assert_file_equals "$root/manifest.after-first" "$backup_dir/manifest.tsv"
  assert_eq "$(find "$backup_root" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | wc -l)" 1 "backup count after rerun"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 2
  assert_no_forbidden
}

test_no_rulex_and_missing_bundle_locale() {
  local root="$SCRATCH/no-rulex"
  setup_bundle_env "$root" no
  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  local data_dir="$XDG_DATA_HOME/voicego/newfon"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"

  local out err
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --no-rulex --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/install.err")
  err=$(<"$root/install.err")
  assert_contains "$out" "Installation complete." "no-rulex install completion"
  assert_not_exists "$data_dir/locale"
  python3 - "$engine_conf" "$data_dir/rulex.db" <<'PY'
import sys
import tomllib
from pathlib import Path

doc = tomllib.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
assert doc.get("sample_rate") == 10000
assert doc.get("use_rulex") is False
assert doc.get("rulex_dictionary") == sys.argv[2]
for legacy in ("interpolation_multiplier", "interpolation_algorithm"):
    assert legacy not in doc
PY

  local charmap
  charmap=$(LC_ALL=ru_RU.KOI8-R locale charmap 2>/dev/null || true)
  if [[ $charmap == KOI8-R ]]; then
    assert_contains "$out" "system locale ru_RU.KOI8-R is available" "system locale available message"
  else
    assert_contains "$err" "system locale ru_RU.KOI8-R is not available" "system locale warning"
    assert_contains "$err" "Per-user remediation" "locale remediation"
    assert_contains "$err" "localedef --no-archive -i ru_RU -f KOI8-R" "locale remediation command"
  fi
  assert_file "$plugin_dir/voicego-engine-newfon"
  assert_file "$root_conf"
  assert_mode "$engine_conf" 644
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  # The bundled example default must not leak into generated config: the
  # installer always sets use_rulex from its own default/flag.
  local root_false="$SCRATCH/example-default-false"
  setup_bundle_env "$root_false" yes
  python3 - "$root_false/bundle/newfon.example.toml" <<'PY'
import re
import sys
from pathlib import Path

path = Path(sys.argv[1])
text = path.read_text(encoding="utf-8")
text = re.sub(r"(?m)^[ \t]*use_rulex[ \t]*=.*$", "use_rulex = false", text)
path.write_text(text, encoding="utf-8")
PY
  write_manifest "$root_false/bundle"
  out=$(bash "$INSTALLER" --bundle "$root_false/bundle" --from-config "$root_false/seed.toml" \
    --voicegod "$root_false/bin/voicegod" --voicego-plugin "$root_false/bin/voicego-plugin" \
    2>"$root_false/install.err")
  assert_contains "$out" "Installation complete." "example false default install"
  python3 - "$XDG_CONFIG_HOME/voicego/engines/newfon.toml" <<'PY'
import sys
import tomllib
from pathlib import Path

doc = tomllib.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
assert doc.get("use_rulex") is True, doc.get("use_rulex")
assert doc.get("sample_rate") == 10000
PY
  assert_no_forbidden

  local root_missing="$SCRATCH/example-missing-use-rulex"
  setup_bundle_env "$root_missing" yes
  python3 - "$root_missing/bundle/newfon.example.toml" <<'PY'
import re
import sys
from pathlib import Path

path = Path(sys.argv[1])
text = path.read_text(encoding="utf-8")
text = re.sub(r"(?m)^[ \t]*use_rulex[ \t]*=.*$", "# use_rulex omitted by test", text)
path.write_text(text, encoding="utf-8")
PY
  write_manifest "$root_missing/bundle"
  out=$(bash "$INSTALLER" --bundle "$root_missing/bundle" --from-config "$root_missing/seed.toml" \
    --no-rulex --voicegod "$root_missing/bin/voicegod" \
    --voicego-plugin "$root_missing/bin/voicego-plugin" 2>"$root_missing/install.err")
  assert_contains "$out" "Installation complete." "example missing use_rulex install"
  python3 - "$XDG_CONFIG_HOME/voicego/engines/newfon.toml" <<'PY'
import sys
import tomllib
from pathlib import Path

doc = tomllib.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
assert doc.get("use_rulex") is False, doc.get("use_rulex")
assert doc.get("sample_rate") == 10000
PY
  assert_no_forbidden
}

test_root_config_append_preserves_existing() {
  local root="$SCRATCH/root-append"
  setup_bundle_env "$root" yes
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  mkdir -p -- "$(dirname -- "$root_conf")"
  cat > "$root_conf" <<'EOF'
# preserve this comment
socket = "/var/tmp/voicego-test-fixture/existing.sock"

[logging]
level = "debug"
EOF
  # Strip the final newline to exercise the explicit newline separator.
  python3 - "$root_conf" <<'PY'
import sys
from pathlib import Path
p = Path(sys.argv[1])
p.write_bytes(p.read_bytes().rstrip(b"\n"))
PY
  chmod 0600 -- "$root_conf"
  cp -p -- "$root_conf" "$root/original-root.toml"
  # --from-config must be ignored with a warning when the user config exists.
  write_seed "$root/other-seed.toml"

  local out err
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/other-seed.toml" \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/install.err")
  err=$(<"$root/install.err")
  assert_contains "$err" "existing user config $root_conf found; ignoring --from-config" "ignore from-config warning"
  assert_contains "$out" "updated: $root_conf (appended newfon engine stanza)" "root append message"
  assert_mode "$root_conf" 600
  expected_root_with_stanza "$root/original-root.toml" "$engine_conf" "$root/expected.toml"
  assert_file_equals "$root/expected.toml" "$root_conf"

  local backup_dir
  backup_dir=$(find "$XDG_STATE_HOME/voicego/backups" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | head -n1)
  assert_file "$backup_dir/manifest.tsv"
  local rel=${root_conf#/}
  if ! grep -qF "$(printf 'yes\t600\t%s' "$root_conf")" "$backup_dir/manifest.tsv"; then
    fail_test "backup manifest missing existing root config record"
  fi
  assert_file "$backup_dir/files/$rel"
  assert_mode "$backup_dir/files/$rel" 600
  assert_file_equals "$root/original-root.toml" "$backup_dir/files/$rel"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden
}

test_root_config_existing_newfon_entry_untouched() {
  local root="$SCRATCH/root-existing-newfon"
  setup_bundle_env "$root" yes
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  mkdir -p -- "$(dirname -- "$root_conf")"
  cat > "$root_conf" <<'EOF'
# custom newfon entry wins
[[engines.engine]]
name = "newfon"
enabled = false
load = "lazy"
validate = "strict"
config = "/custom/newfon.toml"
EOF
  chmod 0640 -- "$root_conf"
  cp -p -- "$root_conf" "$root/original-root.toml"

  local out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --voicegod "$root/bin/voicegod" \
    --voicego-plugin "$root/bin/voicego-plugin" 2>"$root/install.err")
  assert_contains "$out" "unchanged: $root_conf (newfon engine entry already present)" "existing newfon root message"
  assert_file_equals "$root/original-root.toml" "$root_conf"
  assert_mode "$root_conf" 640
  assert_file "$engine_conf"
  local backup_dir
  backup_dir=$(find "$XDG_STATE_HOME/voicego/backups" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | head -n1)
  if grep -qF "$root_conf" "$backup_dir/manifest.tsv"; then
    fail_test "existing root config with newfon entry should not be backed up"
  fi
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 1
  assert_no_forbidden
}

test_root_config_invalid_and_no_seed() {
  local root="$SCRATCH/root-invalid"
  setup_bundle_env "$root" yes
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  mkdir -p -- "$(dirname -- "$root_conf")"
  printf 'broken = [not valid toml\n' > "$root_conf"
  chmod 0644 -- "$root_conf"
  cp -p -- "$root_conf" "$root/broken-root.toml"

  local rc=0 out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --voicegod "$root/bin/voicegod" \
    --voicego-plugin "$root/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "invalid existing root config"
  assert_contains "$out" "invalid TOML in root config" "invalid root diagnostic"
  assert_file_equals "$root/broken-root.toml" "$root_conf"
  assert_not_exists "$XDG_DATA_HOME/voicego"
  assert_not_exists "$XDG_STATE_HOME/voicego"
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0

  # Invalid seed TOML when the user config does not exist.
  local root2="$SCRATCH/root-bad-seed"
  setup_bundle_env "$root2" yes
  printf 'seed = [bad\n' > "$root2/bad-seed.toml"
  rc=0
  out=$(bash "$INSTALLER" --bundle "$root2/bundle" --from-config "$root2/bad-seed.toml" \
    --voicegod "$root2/bin/voicegod" --voicego-plugin "$root2/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "invalid seed TOML"
  assert_contains "$out" "invalid TOML in seed config" "invalid seed diagnostic"
  assert_xdg_absent
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0

  # Missing or non-regular --from-config path.
  local root3="$SCRATCH/root-missing-seed"
  setup_bundle_env "$root3" yes
  rc=0
  out=$(bash "$INSTALLER" --bundle "$root3/bundle" --from-config "$root3/no-such.toml" 2>&1) || rc=$?
  assert_eq "$rc" 1 "missing from-config"
  assert_contains "$out" "--from-config seed not found or not a regular file" "missing seed message"
  rc=0
  out=$(bash "$INSTALLER" --bundle "$root3/bundle" --from-config "$root3/bundle" 2>&1) || rc=$?
  assert_eq "$rc" 1 "directory from-config"
  assert_contains "$out" "--from-config seed not found or not a regular file" "directory seed message"
  assert_xdg_absent

  # No user config and no --from-config: only run when the host has no
  # readable system seed, so the test never depends on host configuration.
  local root4="$SCRATCH/root-no-seed"
  setup_bundle_env "$root4" yes
  if [[ ! -f /etc/voicego/voicego.toml || ! -r /etc/voicego/voicego.toml ]]; then
    rc=0
    out=$(bash "$INSTALLER" --bundle "$root4/bundle" --voicegod "$root4/bin/voicegod" \
      --voicego-plugin "$root4/bin/voicego-plugin" 2>&1) || rc=$?
    assert_eq "$rc" 1 "no root config no seed"
    assert_contains "$out" "no user config at $XDG_CONFIG_HOME/voicego/voicego.toml" "no seed message"
    assert_contains "$out" "pass --from-config PATH" "no seed remediation"
    assert_xdg_absent
    assert_spy_count voicegod 0
    assert_spy_count voicego-plugin 0
  else
    printf 'note: readable /etc/voicego/voicego.toml present; skipping no-seed branch\n' >&2
  fi
  assert_no_forbidden
}

test_rollback_restores_existing_files() {
  local root="$SCRATCH/rollback-upgrade"
  setup_bundle_env "$root" yes
  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  local data_dir="$XDG_DATA_HOME/voicego/newfon"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  local backup_root="$XDG_STATE_HOME/voicego/backups"

  mkdir -p -- "$plugin_dir/lib" "$data_dir" "$(dirname -- "$root_conf")"
  chmod 0755 -- "$plugin_dir/lib"
  printf 'old plugin bytes\n' > "$plugin_dir/voicego-engine-newfon"
  chmod 0700 -- "$plugin_dir/voicego-engine-newfon"
  printf 'old lib bytes\n' > "$plugin_dir/lib/librulexdb-newfon.so.2"
  chmod 0640 -- "$plugin_dir/lib/librulexdb-newfon.so.2"
  printf 'old database bytes\n' > "$data_dir/rulex.db"
  chmod 0644 -- "$data_dir/rulex.db"
  cat > "$root_conf" <<'EOF'
# pre-existing user config
[logging]
level = "warning"
EOF
  chmod 0640 -- "$root_conf"

  cp -p -- "$plugin_dir/voicego-engine-newfon" "$root/old-plugin"
  cp -p -- "$plugin_dir/lib/librulexdb-newfon.so.2" "$root/old-lib"
  cp -p -- "$data_dir/rulex.db" "$root/old-db"
  cp -p -- "$root_conf" "$root/old-root"

  export SPY_PLUGIN_FAIL=7
  local rc=0 out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --voicegod "$root/bin/voicegod" \
    --voicego-plugin "$root/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "plugin check failure exit code"
  assert_contains "$out" "installation failed; rolling back changes" "rollback message"
  assert_contains "$out" "voicego-plugin check failed (exit 7)" "plugin check failure diagnostic"
  assert_contains "$out" "rollback complete" "rollback complete message"

  assert_file_equals "$root/old-plugin" "$plugin_dir/voicego-engine-newfon"
  assert_mode "$plugin_dir/voicego-engine-newfon" 700
  assert_file_equals "$root/old-lib" "$plugin_dir/lib/librulexdb-newfon.so.2"
  assert_mode "$plugin_dir/lib/librulexdb-newfon.so.2" 640
  assert_file_equals "$root/old-db" "$data_dir/rulex.db"
  assert_mode "$data_dir/rulex.db" 644
  assert_file_equals "$root/old-root" "$root_conf"
  assert_mode "$root_conf" 640
  assert_not_exists "$engine_conf"
  assert_not_exists "$data_dir/Newfon-LICENSE.txt"
  assert_not_exists "$data_dir/locale"
  assert_not_exists "$backup_root"
  if find "$root" -name '.newfon-*' -print -quit | grep -q .; then
    fail_test "temporary .newfon-* files left after rollback"
  fi
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden
}

test_rollback_lint_failure_fresh() {
  local root="$SCRATCH/rollback-lint"
  setup_bundle_env "$root" yes
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  export SPY_VOICEGOD_FAIL=9
  local rc=0 out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "lint failure exit code"
  assert_contains "$out" "voicegod -lint rejected the candidate config (exit 9)" "lint failure diagnostic"
  assert_contains "$out" "rollback complete" "lint rollback complete"
  assert_not_exists "$XDG_DATA_HOME/voicego"
  assert_not_exists "$engine_conf"
  assert_not_exists "$root_conf"
  assert_not_exists "$XDG_STATE_HOME/voicego"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 0
  assert_no_forbidden
}

test_path_and_permission_conflicts() {
  local root="$SCRATCH/path-conflicts"
  setup_bundle_env "$root" yes
  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  mkdir -p -- "$plugin_dir"
  chmod 0775 -- "$plugin_dir"
  local rc=0 out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "writable plugin dir exit"
  assert_contains "$out" "group/world-writable" "writable plugin dir message"
  assert_contains "$out" "chmod go-w" "writable plugin dir fix hint"
  assert_not_exists "$plugin_dir/voicego-engine-newfon"
  assert_not_exists "$XDG_STATE_HOME/voicego"

  local root2="$SCRATCH/plugin-path-directory"
  setup_bundle_env "$root2" yes
  mkdir -p -- "$XDG_DATA_HOME/voicego/plugins/voicego-engine-newfon"
  chmod 0755 -- "$XDG_DATA_HOME/voicego/plugins" "$XDG_DATA_HOME/voicego/plugins/voicego-engine-newfon"
  rc=0
  out=$(bash "$INSTALLER" --bundle "$root2/bundle" --from-config "$root2/seed.toml" \
    --voicegod "$root2/bin/voicegod" --voicego-plugin "$root2/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "plugin path directory exit"
  assert_contains "$out" "target path is a directory" "plugin path directory message"
  assert_not_exists "$XDG_STATE_HOME/voicego"

  local root3="$SCRATCH/engine-config-directory"
  setup_bundle_env "$root3" yes
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  chmod 0755 -- "$XDG_CONFIG_HOME/voicego" "$XDG_CONFIG_HOME/voicego/engines" \
    "$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  rc=0
  out=$(bash "$INSTALLER" --bundle "$root3/bundle" --from-config "$root3/seed.toml" \
    --voicegod "$root3/bin/voicegod" --voicego-plugin "$root3/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "engine config directory exit"
  assert_contains "$out" "engine config path is a directory" "engine config directory message"
  assert_not_exists "$XDG_DATA_HOME/voicego"
  assert_not_exists "$XDG_STATE_HOME/voicego"

  local root4="$SCRATCH/root-config-directory"
  setup_bundle_env "$root4" yes
  mkdir -p -- "$XDG_CONFIG_HOME/voicego/voicego.toml"
  chmod 0755 -- "$XDG_CONFIG_HOME/voicego" "$XDG_CONFIG_HOME/voicego/voicego.toml"
  rc=0
  out=$(bash "$INSTALLER" --bundle "$root4/bundle" --from-config "$root4/seed.toml" \
    --voicegod "$root4/bin/voicegod" --voicego-plugin "$root4/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "root config directory exit"
  assert_contains "$out" "target path is a directory" "root config directory message"
  assert_not_exists "$XDG_DATA_HOME/voicego"
  assert_no_forbidden
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0
}

test_existing_engine_config_and_gorca_voice() {
  local root="$SCRATCH/existing-engine"
  setup_bundle_env "$root" yes
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local gorca_path="$XDG_CONFIG_HOME/gorca/gorca.toml"
  mkdir -p -- "$(dirname -- "$engine_conf")" "$(dirname -- "$gorca_path")"
  cat > "$engine_conf" <<'EOF'
# custom existing engine config
default_voice = "newfon-female-2"
sample_rate = 16000
EOF
  chmod 0600 -- "$engine_conf"
  cp -p -- "$engine_conf" "$root/engine.old"
  cat > "$gorca_path" <<'EOF'
# keep gorca comment
[ui]
theme = "dark"

[speech]
# keep speech comment
rate = 50
EOF
  chmod 0640 -- "$gorca_path"
  cp -p -- "$gorca_path" "$root/gorca.old"

  local out err
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --configure-gorca --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/install.err")
  err=$(<"$root/install.err")
  assert_contains "$err" "engine config already exists; leaving byte-for-byte untouched: $engine_conf" "existing engine config warning"
  assert_file_equals "$root/engine.old" "$engine_conf"
  assert_mode "$engine_conf" 600
  assert_mode "$gorca_path" 640
  assert_contains "$(<"$gorca_path")" "# keep speech comment" "gorca comment preserved"
  python3 - "$gorca_path" <<'PY'
import sys
import tomllib
from pathlib import Path

doc = tomllib.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
assert doc.get("ui") == {"theme": "dark"}, doc
speech = doc.get("speech", {})
assert speech.get("rate") == 50, speech
assert speech.get("output_module") == "newfon", speech
assert speech.get("voice") == "newfon-female-2", speech
PY
  local backup_dir
  backup_dir=$(find "$XDG_STATE_HOME/voicego/backups" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | head -n1)
  if grep -qF "$engine_conf" "$backup_dir/manifest.tsv"; then
    fail_test "untouched engine config recorded in backup manifest"
  fi
  if ! grep -qF "$(printf 'yes\t640\t%s' "$gorca_path")" "$backup_dir/manifest.tsv"; then
    fail_test "updated gorca config not recorded in backup manifest"
  fi
  assert_file_equals "$root/gorca.old" "$backup_dir/files/${gorca_path#/}"
  assert_mode "$backup_dir/files/${gorca_path#/}" 640
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden
}

test_gorca_merge_cases() {
  # Case 1: existing [speech] with output_module but missing voice.
  local root="$SCRATCH/gorca-partial"
  setup_bundle_env "$root" yes
  local gorca="$XDG_CONFIG_HOME/gorca/gorca.toml"
  mkdir -p -- "$(dirname -- "$gorca")"
  cat > "$gorca" <<'EOF'
# top comment
[ui]
theme = "light"

[speech]
# speech comment
output_module = "existing-module"
rate = 55

[other]
flag = true
EOF
  chmod 0600 -- "$gorca"
  cp -p -- "$gorca" "$root/gorca.old"
  bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" --configure-gorca \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    >"$root/out" 2>"$root/err"
  assert_mode "$gorca" 600
  python3 - "$gorca" <<'PY'
import sys
import tomllib
from pathlib import Path

text = Path(sys.argv[1]).read_text(encoding="utf-8")
assert "# top comment" in text and "# speech comment" in text
doc = tomllib.loads(text)
assert doc.get("ui") == {"theme": "light"}
assert doc.get("other") == {"flag": True}
assert doc["speech"] == {"output_module": "existing-module", "rate": 55, "voice": "newfon-male-1"}, doc
PY
  assert_no_forbidden

  # Case 2: [speech] with neither key; both are inserted.
  local root2="$SCRATCH/gorca-both-missing"
  setup_bundle_env "$root2" yes
  local gorca2="$XDG_CONFIG_HOME/gorca/gorca.toml"
  mkdir -p -- "$(dirname -- "$gorca2")"
  printf '[speech]\n# only unrelated key\nsentence_pause = 20\n' > "$gorca2"
  chmod 0644 -- "$gorca2"
  bash "$INSTALLER" --bundle "$root2/bundle" --from-config "$root2/seed.toml" --configure-gorca \
    --voicegod "$root2/bin/voicegod" --voicego-plugin "$root2/bin/voicego-plugin" \
    >"$root2/out" 2>"$root2/err"
  python3 - "$gorca2" <<'PY'
import sys
import tomllib
from pathlib import Path

doc = tomllib.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
assert doc["speech"] == {
    "sentence_pause": 20,
    "output_module": "newfon",
    "voice": "newfon-male-1",
}, doc
PY
  assert_no_forbidden

  # Case 3: no [speech] table at all; one is appended preserving existing bytes.
  local root3="$SCRATCH/gorca-append"
  setup_bundle_env "$root3" yes
  local gorca3="$XDG_CONFIG_HOME/gorca/gorca.toml"
  mkdir -p -- "$(dirname -- "$gorca3")"
  cat > "$gorca3" <<'EOF'
# gorca settings
[ui]
theme = "dark"
EOF
  chmod 0644 -- "$gorca3"
  cp -p -- "$gorca3" "$root3/gorca.old"
  bash "$INSTALLER" --bundle "$root3/bundle" --from-config "$root3/seed.toml" --configure-gorca \
    --voicegod "$root3/bin/voicegod" --voicego-plugin "$root3/bin/voicego-plugin" \
    >"$root3/out" 2>"$root3/err"
  python3 - "$root3/gorca.old" "$gorca3" <<'PY'
import sys
import tomllib
from pathlib import Path

old = Path(sys.argv[1]).read_text(encoding="utf-8")
new = Path(sys.argv[2]).read_text(encoding="utf-8")
assert new.startswith(old), (old, new)
doc = tomllib.loads(new)
assert doc["ui"] == {"theme": "dark"}
assert doc["speech"] == {"output_module": "newfon", "voice": "newfon-male-1"}, doc
PY
  assert_no_forbidden

  # Case 4: both keys already present; file stays byte-for-byte untouched.
  local root4="$SCRATCH/gorca-unchanged"
  setup_bundle_env "$root4" yes
  local gorca4="$XDG_CONFIG_HOME/gorca/gorca.toml"
  mkdir -p -- "$(dirname -- "$gorca4")"
  cat > "$gorca4" <<'EOF'
[speech]
output_module = "other-module"
voice = "other-voice"
EOF
  chmod 0640 -- "$gorca4"
  cp -p -- "$gorca4" "$root4/gorca.old"
  local out
  out=$(bash "$INSTALLER" --bundle "$root4/bundle" --from-config "$root4/seed.toml" --configure-gorca \
    --voicegod "$root4/bin/voicegod" --voicego-plugin "$root4/bin/voicego-plugin" 2>"$root4/err")
  assert_contains "$out" "unchanged: $gorca4 (speech output_module and voice already set)" "gorca unchanged message"
  assert_file_equals "$root4/gorca.old" "$gorca4"
  assert_mode "$gorca4" 640
  local backup4
  backup4=$(find "$XDG_STATE_HOME/voicego/backups" -mindepth 1 -maxdepth 1 -type d -name 'newfon-*' | head -n1)
  if grep -qF "$gorca4" "$backup4/manifest.tsv"; then
    fail_test "unchanged gorca config recorded in backup"
  fi
  assert_no_forbidden

  # Case 5: gorca absent with --configure-gorca warns and skips.
  local root5="$SCRATCH/gorca-absent"
  setup_bundle_env "$root5" yes
  local gorca5="$XDG_CONFIG_HOME/gorca/gorca.toml"
  local err5
  out=$(bash "$INSTALLER" --bundle "$root5/bundle" --from-config "$root5/seed.toml" --configure-gorca \
    --voicegod "$root5/bin/voicegod" --voicego-plugin "$root5/bin/voicego-plugin" 2>"$root5/err")
  err5=$(<"$root5/err")
  assert_contains "$err5" "gorca config not found; --configure-gorca skipped: $gorca5" "absent gorca warning"
  assert_not_exists "$gorca5"
  assert_no_forbidden

  # Case 6: inline and dotted [speech] layouts fail with manual-edit guidance.
  local idx=0 layout root6 gorca6 rc out6
  for layout in 'speech = { output_module = "x", rate = 10 }' 'speech.voice = "x"'; do
    idx=$((idx + 1))
    root6="$SCRATCH/gorca-inline-$idx"
    setup_bundle_env "$root6" yes
    gorca6="$XDG_CONFIG_HOME/gorca/gorca.toml"
    mkdir -p -- "$(dirname -- "$gorca6")"
    printf '%s\n' "$layout" > "$gorca6"
    chmod 0644 -- "$gorca6"
    rc=0
    out6=$(bash "$INSTALLER" --bundle "$root6/bundle" --from-config "$root6/seed.toml" --configure-gorca \
      --voicegod "$root6/bin/voicegod" --voicego-plugin "$root6/bin/voicego-plugin" 2>&1) || rc=$?
    assert_eq "$rc" 1 "inline/dotted gorca exit"
    assert_contains "$out6" "existing gorca [speech] table uses an inline/dotted layout; edit it manually" "inline/dotted gorca diagnostic"
    assert_not_exists "$XDG_DATA_HOME/voicego"
    assert_not_exists "$XDG_STATE_HOME/voicego"
    assert_spy_count voicegod 0
    assert_spy_count voicego-plugin 0
  done
  assert_no_forbidden
}

test_bundle_rejection_matrix() {
  local root="$SCRATCH/bundle-reject"
  setup_bundle_env "$root" yes
  local good="$root/bundle"
  local seed="$root/seed.toml"
  local reject_base="$root/reject"
  mkdir -p -- "$reject_base"
  local total=0

  copy_mutated() {
    local dest="$reject_base/case-$1"
    rm -rf -- "$dest"
    cp -a -- "$good" "$dest"
    printf '%s\n' "$dest"
  }

  reject_case() {
    local name=$1 dir=$2 expected=${3:-} rc=0 out
    local case_root="$root/case-$name"
    setup_env "$case_root"
    install_spies "$case_root/bin"
    out=$(bash "$INSTALLER" --bundle "$dir" --from-config "$seed" --dry-run \
      --voicegod "$case_root/bin/voicegod" --voicego-plugin "$case_root/bin/voicego-plugin" 2>&1) || rc=$?
    if [[ $rc -ne 1 ]]; then
      fail_test "$name: installer exit $rc, want 1; output: $out"
    fi
    assert_contains "$out" "bundle verification" "$name bundle verification failure"
    if [[ -n $expected ]]; then
      assert_contains "$out" "$expected" "$name diagnostic"
    fi
    assert_xdg_absent
    assert_home_empty
    assert_no_forbidden
    assert_spy_count voicegod 0
    assert_spy_count voicego-plugin 0
    total=$((total + 1))
  }

  local dir
  dir=$(copy_mutated missing-manifest)
  rm -f -- "$dir/manifest.json"
  reject_case missing-manifest "$dir"

  dir=$(copy_mutated short-manifest)
  printf '{}' > "$dir/manifest.json"
  chmod 0644 -- "$dir/manifest.json"
  reject_case short-manifest "$dir"

  dir=$(copy_mutated invalid-json)
  printf 'this is not valid json 1234567890\n' > "$dir/manifest.json"
  chmod 0644 -- "$dir/manifest.json"
  reject_case invalid-json "$dir"

  dir=$(copy_mutated non-object-json)
  printf '[1,2,3,4,5,6,7,8,9,0]\n' > "$dir/manifest.json"
  chmod 0644 -- "$dir/manifest.json"
  reject_case non-object-json "$dir"

  dir=$(copy_mutated missing-files-mapping)
  mutate_manifest "$dir" missing-files
  reject_case missing-files-mapping "$dir"

  dir=$(copy_mutated drop-required)
  mutate_manifest "$dir" drop-required
  reject_case drop-required "$dir"

  dir=$(copy_mutated missing-listed-file)
  rm -f -- "$dir/rulex.db"
  reject_case missing-listed-file "$dir"

  dir=$(copy_mutated hash-mismatch)
  printf 'tampered rulex database\n' > "$dir/rulex.db"
  chmod 0644 -- "$dir/rulex.db"
  reject_case hash-mismatch "$dir"

  dir=$(copy_mutated mode-mismatch)
  chmod 0600 -- "$dir/lib/librulexdb-newfon.so.2"
  reject_case mode-mismatch "$dir"

  dir=$(copy_mutated group-world-writable-file)
  chmod 0664 -- "$dir/voicego-engine-newfon"
  reject_case group-world-writable-file "$dir"

  dir=$(copy_mutated writable-manifest)
  chmod 0666 -- "$dir/manifest.json"
  reject_case writable-manifest "$dir" "manifest.json mode must be 0644"

  dir=$(copy_mutated manifest-mode-0600)
  chmod 0600 -- "$dir/manifest.json"
  reject_case manifest-mode-0600 "$dir" "manifest.json mode must be 0644, found 0600"

  dir=$(copy_mutated missing-schema)
  mutate_manifest "$dir" schema-missing
  reject_case missing-schema "$dir" "unexpected manifest schema_version"

  dir=$(copy_mutated wrong-schema)
  mutate_manifest "$dir" schema-wrong
  reject_case wrong-schema "$dir" "unexpected manifest schema_version: 2"

  dir=$(copy_mutated string-schema)
  mutate_manifest "$dir" schema-string
  reject_case string-schema "$dir" "unexpected manifest schema_version: '1'"

  dir=$(copy_mutated files-list)
  mutate_manifest "$dir" files-list
  reject_case files-list "$dir" "files mapping"

  dir=$(copy_mutated uppercase-digest)
  mutate_manifest "$dir" uppercase-digest
  reject_case uppercase-digest "$dir" "invalid sha256"

  dir=$(copy_mutated writable-bundle-dir)
  chmod 0775 -- "$dir"
  reject_case writable-bundle-dir "$dir" "bundle directory is group/world writable"

  dir=$(copy_mutated writable-locale-dir)
  chmod 0775 -- "$dir/locale/ru_RU.KOI8-R"
  reject_case writable-locale-dir "$dir" "bundle directory is group/world writable"

  dir=$(copy_mutated symlink-listed)
  mv -- "$dir/rulex.db" "$reject_base/real-rulex-$total.db"
  ln -s -- "$reject_base/real-rulex-$total.db" "$dir/rulex.db"
  reject_case symlink-listed "$dir"

  dir=$(copy_mutated symlink-locale)
  mv -- "$dir/locale/ru_RU.KOI8-R/LC_CTYPE" "$reject_base/real-locale-$total"
  ln -s -- "$reject_base/real-locale-$total" "$dir/locale/ru_RU.KOI8-R/LC_CTYPE"
  reject_case symlink-locale "$dir"

  dir=$(copy_mutated extra-unlisted-file)
  printf 'extra\n' > "$dir/extra.txt"
  chmod 0644 -- "$dir/extra.txt"
  reject_case extra-unlisted-file "$dir"

  dir=$(copy_mutated no-listed-license)
  rm -f -- "$dir/Newfon-LICENSE.txt"
  mutate_manifest "$dir" drop-license
  reject_case no-listed-license "$dir"

  dir=$(copy_mutated unlisted-license)
  printf 'extra license\n' > "$dir/Second-LICENSE.txt"
  chmod 0644 -- "$dir/Second-LICENSE.txt"
  reject_case unlisted-license "$dir"

  dir=$(copy_mutated empty-license-file)
  : > "$dir/Newfon-LICENSE.txt"
  chmod 0644 -- "$dir/Newfon-LICENSE.txt"
  mutate_manifest "$dir" empty-license
  reject_case empty-license-file "$dir" "license file is empty"

  dir=$(copy_mutated non-executable-plugin)
  chmod 0644 -- "$dir/voicego-engine-newfon"
  mutate_manifest "$dir" nonexec-manifest
  reject_case non-executable-plugin "$dir"

  dir=$(copy_mutated empty-required-file)
  : > "$dir/rulex.db"
  chmod 0644 -- "$dir/rulex.db"
  mutate_manifest "$dir" empty-rulex
  reject_case empty-required-file "$dir"

  dir=$(copy_mutated manifest-lists-itself)
  mutate_manifest "$dir" list-self
  reject_case manifest-lists-itself "$dir"

  dir=$(copy_mutated unsafe-path)
  mutate_manifest "$dir" unsafe-path
  reject_case unsafe-path "$dir"

  dir=$(copy_mutated noncanonical-path)
  mutate_manifest "$dir" noncanonical
  reject_case noncanonical-path "$dir"

  dir=$(copy_mutated absolute-path)
  mutate_manifest "$dir" absolute
  reject_case absolute-path "$dir"

  dir=$(copy_mutated bad-digest)
  mutate_manifest "$dir" bad-digest
  reject_case bad-digest "$dir"

  dir=$(copy_mutated missing-digest)
  mutate_manifest "$dir" missing-digest
  reject_case missing-digest "$dir"

  dir=$(copy_mutated missing-mode)
  mutate_manifest "$dir" missing-mode
  reject_case missing-mode "$dir"

  dir=$(copy_mutated bad-mode)
  mutate_manifest "$dir" bad-mode
  reject_case bad-mode "$dir"

  # Missing bundle directory itself.
  local case_root="$root/case-missing-bundle-dir"
  setup_env "$case_root"
  install_spies "$case_root/bin"
  local rc=0 out
  out=$(bash "$INSTALLER" --bundle "$root/no-such-bundle" --from-config "$seed" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "missing bundle directory exit"
  assert_contains "$out" "bundle directory not found" "missing bundle directory diagnostic"
  assert_xdg_absent
  assert_home_empty

  if [[ $total -lt 20 ]]; then
    fail_test "expected at least 20 bundle rejection cases, ran $total"
  fi
}

test_dry_run_bundle_and_source_write_nothing() {
  local root="$SCRATCH/dry-run"
  setup_bundle_env "$root" yes
  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  local data_dir="$XDG_DATA_HOME/voicego/newfon"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"

  local out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --dry-run --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/dry.err")
  assert_contains "$out" "Dry run: no files will be written and no validation/build commands will be run." "dry-run header"
  assert_contains "$out" "Source: verified bundle $root/bundle" "dry-run verified source"
  assert_contains "$out" "plugin dir: $plugin_dir" "dry-run plugin dir"
  assert_contains "$out" "plugin: $plugin_dir/voicego-engine-newfon (0755)" "dry-run plugin path"
  assert_contains "$out" "dictionary: $data_dir/rulex.db (0644)" "dry-run dictionary"
  assert_contains "$out" "license: $data_dir/Newfon-LICENSE.txt (0644)" "dry-run license"
  assert_contains "$out" "locale: $root/bundle/locale/ru_RU.KOI8-R -> $data_dir/locale/ru_RU.KOI8-R" "dry-run locale"
  assert_contains "$out" "engine config: $engine_conf (generate from $root/bundle/newfon.example.toml; sample_rate=10000, use_rulex=true)" "dry-run engine config"
  assert_contains "$out" "root config: $root_conf (create from seed $root/seed.toml and append newfon engine stanza)" "dry-run root config"
  assert_contains "$out" "gorca config: not touched" "dry-run gorca not touched"
  assert_contains "$out" "validation: would run $root/bin/voicegod -lint -config <candidate>" "dry-run lint plan"
  assert_contains "$out" "validation: would run $root/bin/voicego-plugin check $plugin_dir/voicego-engine-newfon --config $engine_conf" "dry-run plugin plan"
  assert_contains "$out" "Dry run complete: nothing was written." "dry-run footer"
  assert_xdg_absent
  assert_home_empty
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0
  assert_no_forbidden

  local repo="$root/repo"
  make_fake_repo "$repo"
  make_source_tool_stubs "$root/bin"
  local src="$root/newfon-src"
  mkdir -p -- "$src"

  out=$(bash "$INSTALLER" --voicego-repo "$repo" --build-only --out "$root/out-bundle" --dry-run 2>"$root/dry-build.err")
  assert_contains "$out" "Build: would run python3" "dry-run source build plan"
  assert_contains "$out" "$repo/cmd/voicego-engine-newfon/build.py" "dry-run source build script"
  assert_contains "$out" "$root/out-bundle" "dry-run source build output"
  assert_not_exists "$root/out-bundle"
  assert_empty_file "$BUILD_SPY_LOG"

  out=$(bash "$INSTALLER" --voicego-repo "$repo" --newfon-source "$src" --dry-run \
    --from-config "$root/seed.toml" 2>"$root/dry-full.err")
  assert_contains "$out" "Dry run: no files will be written and no validation/build commands will be run." "dry-run source full header"
  assert_contains "$out" "Build: would run python3" "dry-run source full build plan"
  assert_contains "$out" "$repo/cmd/voicego-engine-newfon/build.py" "dry-run source full build script"
  assert_contains "$out" "--newfon $src" "dry-run source newfon arg"
  assert_contains "$out" "Dry run complete: nothing was written." "dry-run source full footer"
  assert_xdg_absent
  assert_home_empty
  assert_empty_file "$BUILD_SPY_LOG"
  assert_no_forbidden
}

test_source_build_only_full_and_failures() {
  local root="$SCRATCH/source"
  setup_env "$root"
  install_spies "$root/bin"
  make_source_tool_stubs "$root/bin"
  make_bundle "$root/fixture-bundle" yes
  write_seed "$root/seed.toml"
  local repo="$root/repo"
  make_fake_repo "$repo"
  local src="$root/newfon-src"
  mkdir -p -- "$src"
  export BUILD_SPY_BUNDLE="$root/fixture-bundle"

  # build-only success: builds bundle and exits without installing anything.
  local out
  out=$(bash "$INSTALLER" --voicego-repo "$repo" --newfon-source "$src" --build-only \
    --out "$root/out" --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/build-only.err")
  assert_contains "$out" "Built bundle: $root/out" "build-only built bundle message"
  assert_file "$root/out/manifest.json"
  assert_file_equals "$root/fixture-bundle/voicego-engine-newfon" "$root/out/voicego-engine-newfon"
  assert_xdg_absent
  assert_home_empty
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0
  local build_log
  build_log=$(<"$BUILD_SPY_LOG")
  assert_contains "$build_log" "\"--out\", \"$root/out\"" "build.py out args"
  assert_contains "$build_log" "\"--with-data\"" "build.py with-data args"
  assert_contains "$build_log" "\"--newfon\", \"$src\"" "build.py newfon args"
  assert_contains "$build_log" "cwd=$repo" "build.py cwd"
  assert_contains "$build_log" "newfon=$src" "build.py newfon parsed"
  assert_no_forbidden

  # build-only missing --newfon-source directory.
  local rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$repo" --newfon-source "$root/no-such-src" \
    --build-only --out "$root/out2" 2>&1) || rc=$?
  assert_eq "$rc" 1 "missing newfon-source exit"
  assert_contains "$out" "--newfon-source is not a directory" "missing newfon-source diagnostic"
  assert_not_exists "$root/out2"
  assert_xdg_absent

  # build-only build failure preserves explicit work dir and reports the
  # missing patch from build.py.
  local work="$root/work-build-only"
  export BUILD_SPY_MODE=fail
  rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$repo" --build-only --out "$root/out-fail" \
    --work-dir "$work" 2>&1) || rc=$?
  assert_eq "$rc" 1 "build-only failure exit"
  assert_contains "$out" "missing patch patches/0001-newfon.patch" "build-only missing patch output"
  assert_contains "$out" "error: build.py failed" "build-only failure summary"
  assert_contains "$out" "work directory preserved: $work" "build-only work dir preserved warning"
  assert_dir "$work"
  assert_not_exists "$root/out-fail"
  assert_xdg_absent
  assert_home_empty
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0

  # Full source failure preserves work dir, reports failure and writes nothing
  # into XDG/HOME.
  local work_full_fail="$root/work-full-fail"
  rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$repo" --work-dir "$work_full_fail" \
    --from-config "$root/seed.toml" --voicegod "$root/bin/voicegod" \
    --voicego-plugin "$root/bin/voicego-plugin" 2>&1) || rc=$?
  assert_eq "$rc" 1 "full source failure exit"
  assert_contains "$out" "missing patch patches/0001-newfon.patch" "full source missing patch output"
  assert_contains "$out" "error: build.py failed" "full source failure summary"
  assert_contains "$out" "work directory preserved: $work_full_fail" "full source work dir preserved warning"
  assert_dir "$work_full_fail"
  assert_xdg_absent
  assert_home_empty
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0

  # Full source success: fake build.py produces a bundle into the work dir and
  # the normal install path completes.
  unset BUILD_SPY_MODE
  : > "$BUILD_SPY_LOG"
  local work_full="$root/work-full"
  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  local data_dir="$XDG_DATA_HOME/voicego/newfon"
  local engine_conf="$XDG_CONFIG_HOME/voicego/engines/newfon.toml"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  out=$(bash "$INSTALLER" --voicego-repo "$repo" --work-dir "$work_full" \
    --from-config "$root/seed.toml" --voicegod "$root/bin/voicegod" \
    --voicego-plugin "$root/bin/voicego-plugin" 2>"$root/full.err")
  assert_contains "$out" "Installation complete." "full source install completion"
  assert_file "$work_full/bundle/manifest.json"
  assert_file_equals "$root/fixture-bundle/voicego-engine-newfon" "$plugin_dir/voicego-engine-newfon"
  assert_file_equals "$root/fixture-bundle/rulex.db" "$data_dir/rulex.db"
  expected_root_with_stanza "$root/seed.toml" "$engine_conf" "$root/expected-root.toml"
  assert_file_equals "$root/expected-root.toml" "$root_conf"
  build_log=$(<"$BUILD_SPY_LOG")
  assert_contains "$build_log" "\"--out\", \"$work_full/bundle\"" "full source build.py out args"
  assert_contains "$build_log" "\"--with-data\"" "full source build.py with-data args"
  assert_contains "$build_log" "cwd=$repo" "full source build.py cwd"
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
  assert_no_forbidden

  # Invalid repository shapes fail before building.
  local bad_repo="$root/bad-repo"
  mkdir -p -- "$bad_repo"
  printf 'module other\n' > "$bad_repo/go.mod"
  rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$bad_repo" --build-only --out "$root/bad-out" 2>&1) || rc=$?
  assert_eq "$rc" 1 "wrong module repo exit"
  assert_contains "$out" "go.mod module is not voicego" "wrong module repo message"
  assert_not_exists "$root/bad-out"

  rm -f -- "$bad_repo/go.mod"
  rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$bad_repo" --build-only --out "$root/bad-out" 2>&1) || rc=$?
  assert_eq "$rc" 1 "repo missing go.mod exit"
  assert_contains "$out" "missing go.mod" "repo missing go.mod message"

  printf 'module voicego\n' > "$bad_repo/go.mod"
  rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$bad_repo" --build-only --out "$root/bad-out" 2>&1) || rc=$?
  assert_eq "$rc" 1 "repo missing build.py exit"
  assert_contains "$out" "missing cmd/voicego-engine-newfon/build.py" "repo missing build.py message"

  local work_file="$root/work-is-file"
  printf 'not a dir\n' > "$work_file"
  rc=0
  out=$(bash "$INSTALLER" --voicego-repo "$repo" --work-dir "$work_file" \
    --from-config "$root/seed.toml" 2>&1) || rc=$?
  assert_eq "$rc" 1 "work-dir is file exit"
  assert_contains "$out" "--work-dir exists and is not a directory" "work-dir is file message"
}

test_standalone_copied_script_bundle() {
  local root="$SCRATCH/standalone"
  setup_bundle_env "$root" yes
  local standalone_dir="$root/outside-repo"
  mkdir -p -- "$standalone_dir" "$root/unrelated-cwd"
  local standalone="$standalone_dir/install-linux.sh"
  cp -- "$INSTALLER" "$standalone"
  chmod 0755 -- "$standalone"
  local plugin_dir="$XDG_DATA_HOME/voicego/plugins"
  local data_dir="$XDG_DATA_HOME/voicego/newfon"
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"

  local out
  out=$(cd "$root/unrelated-cwd" && "$standalone" --bundle "$root/bundle" \
    --from-config "$root/seed.toml" --voicegod "$root/bin/voicegod" \
    --voicego-plugin "$root/bin/voicego-plugin" 2>"$root/standalone.err")
  assert_contains "$out" "Installation complete." "standalone bundle install completion"
  assert_file "$plugin_dir/voicego-engine-newfon"
  assert_file "$data_dir/rulex.db"
  assert_file "$root_conf"
  assert_no_forbidden
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1

  # Without --bundle, a copied script outside a checkout cannot locate a repo.
  local root2="$SCRATCH/standalone-norepo"
  setup_env "$root2"
  install_spies "$root2/bin"
  mkdir -p -- "$root2/cwd"
  local rc=0
  out=$(cd "$root2/cwd" && "$standalone" --dry-run 2>&1) || rc=$?
  assert_eq "$rc" 1 "standalone without checkout exit"
  assert_contains "$out" "voicego checkout" "standalone without checkout message"
  assert_xdg_absent
  assert_home_empty
  assert_spy_count voicegod 0
  assert_spy_count voicego-plugin 0
  assert_no_forbidden
}

test_custom_xdg_paths() {
  local root="$SCRATCH/custom-xdg"
  setup_env "$root"
  install_spies "$root/bin"
  make_bundle "$root/bundle" yes
  write_seed "$root/seed.toml"
  export HOME="$root/home/"
  export XDG_CONFIG_HOME="$root/custom/config/"
  export XDG_DATA_HOME="$root/custom/data/"
  export XDG_CACHE_HOME="$root/custom/cache/"
  export XDG_STATE_HOME="$root/custom/state/"
  local config_root="$root/custom/config/voicego"
  local data_root="$root/custom/data/voicego"
  local engine_conf="$config_root/engines/newfon.toml"
  local plugin_dir="$data_root/plugins"

  local out
  out=$(bash "$INSTALLER" --bundle "$root/bundle" --from-config "$root/seed.toml" \
    --voicegod "$root/bin/voicegod" --voicego-plugin "$root/bin/voicego-plugin" \
    2>"$root/install.err")
  assert_contains "$out" "Installation complete." "custom XDG install"
  assert_file "$plugin_dir/voicego-engine-newfon"
  assert_file "$data_root/newfon/rulex.db"
  assert_file "$engine_conf"
  assert_file "$config_root/voicego.toml"
  assert_mode "$plugin_dir/voicego-engine-newfon" 755
  assert_mode "$engine_conf" 644
  assert_no_forbidden
  assert_spy_count voicegod 1
  assert_spy_count voicego-plugin 1
}

# ---------------------------------------------------------------------------
# Run all tests
# ---------------------------------------------------------------------------

run_test "cli_guards_and_usage" test_cli_guards_and_usage
run_test "home_validation_and_xdg_fallback" test_home_validation_and_xdg_fallback
run_test "fresh_install_locale_seed_backup_idempotent" test_fresh_install_locale_seed_backup_idempotent
run_test "no_rulex_and_missing_bundle_locale" test_no_rulex_and_missing_bundle_locale
run_test "root_config_append_preserves_existing" test_root_config_append_preserves_existing
run_test "root_config_existing_newfon_entry_untouched" test_root_config_existing_newfon_entry_untouched
run_test "root_config_invalid_and_no_seed" test_root_config_invalid_and_no_seed
run_test "rollback_restores_existing_files" test_rollback_restores_existing_files
run_test "rollback_lint_failure_fresh" test_rollback_lint_failure_fresh
run_test "path_and_permission_conflicts" test_path_and_permission_conflicts
run_test "existing_engine_config_and_gorca_voice" test_existing_engine_config_and_gorca_voice
run_test "gorca_merge_cases" test_gorca_merge_cases
run_test "bundle_rejection_matrix" test_bundle_rejection_matrix
run_test "dry_run_bundle_and_source_write_nothing" test_dry_run_bundle_and_source_write_nothing
run_test "source_build_only_full_and_failures" test_source_build_only_full_and_failures
run_test "standalone_copied_script_bundle" test_standalone_copied_script_bundle
run_test "custom_xdg_paths" test_custom_xdg_paths

printf '%d installer contract tests, %d failed\n' "$TOTAL" "$FAILED"
if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
