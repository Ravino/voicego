#!/usr/bin/env bash
# Cross-engine installer coexistence contract test.
#
# Installs schema-2 classic espeak, RHVoice and Piper bundles into the same
# scratch XDG tree in several orders. Every engine bundles different
# libstdc++.so.6 and libgcc_s.so.1 fixtures; the test verifies that each
# engine keeps its own private lib/ digests and resolves them through its
# RUNPATH from both the real plugin path and the activation symlink. Only
# scratch HOME/XDG trees and stub validator/service tools are used; the live
# desktop, audio stack and network are never touched.
set -Eeuo pipefail
umask 022

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)
ESPEAK_INSTALLER="$REPO_ROOT/cmd/voicego-engine-espeak/install-linux.sh"
RHVOICE_INSTALLER="$REPO_ROOT/cmd/voicego-engine-rhvoice/install-linux.sh"
PIPER_INSTALLER="$REPO_ROOT/cmd/voicego-engine-piper/install-linux.sh"

for f in "$ESPEAK_INSTALLER" "$RHVOICE_INSTALLER" "$PIPER_INSTALLER" \
  "$REPO_ROOT/cmd/voicego-engine-espeak/espeak.example.toml" \
  "$REPO_ROOT/cmd/voicego-engine-rhvoice/rhvoice.example.toml" \
  "$REPO_ROOT/cmd/voicego-engine-piper/piper.example.toml"; do
  [[ -f $f ]] || { printf 'error: required file not found: %s\n' "$f" >&2; exit 1; }
done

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
SCRATCH=$(mktemp -d "$TMP_BASE/plugin-coexistence-test.XXXXXX")

cleanup() {
  local rc=$?
  trap - EXIT INT TERM HUP
  if [[ -n ${SCRATCH:-} && $SCRATCH == "$TMP_BASE"/plugin-coexistence-test.* && -d $SCRATCH ]]; then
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
fail_test() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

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
    [[ ! -s $err ]] || { printf -- '--- stderr (tail) ---\n' >&2; tail -n 40 "$err" >&2; }
    [[ ! -s $out ]] || { printf -- '--- stdout (tail) ---\n' >&2; tail -n 40 "$out" >&2; }
  fi
  rm -f -- "$out" "$err"
}

assert_eq() { local got=$1 want=$2 label=${3:-equality}; [[ $got == "$want" ]] || fail_test "$label: got [$got], want [$want]"; }
assert_contains() { local hay=$1 needle=$2 label=${3:-contains}; [[ $hay == *"$needle"* ]] || fail_test "$label: output does not contain [$needle]"; }
assert_file() { [[ -f $1 && ! -L $1 ]] || fail_test "expected regular file: $1"; }
assert_dir() { [[ -d $1 && ! -L $1 ]] || fail_test "expected directory: $1"; }
assert_not_exists() { [[ ! -e $1 && ! -L $1 ]] || fail_test "expected absent: $1"; }
assert_symlink() {
  [[ -L $1 ]] || fail_test "expected symlink: $1"
  [[ $(readlink -- "$1") == "$2" ]] || fail_test "symlink $1 points to [$(readlink -- "$1")], want [$2]"
}
assert_mode() { local got; got=$(stat -c '%a' -- "$1"); assert_eq "$got" "$2" "mode of $1"; }
assert_same_bytes() {
  [[ $(sha256sum -- "$1" | cut -d' ' -f1) == "$(sha256sum -- "$2" | cut -d' ' -f1)" ]] ||
    fail_test "file contents differ: $1 vs $2"
}
assert_no_forbidden() {
  if [[ -s $FORBIDDEN_LOG ]]; then
    fail_test "forbidden tool was invoked: $(tr '\n' ';' < "$FORBIDDEN_LOG")"
  fi
}

write_seed() {
  local file=$1
  cat > "$file" <<'EOF'
# scratch voicego config for coexistence contract tests
socket = "/var/tmp/voicego-test-fixture/coexist.sock"

[logging]
level = "info"
EOF
}

write_manifest() {
  local dir=$1 engine=$2 display=$3 description=$4 template=$5
  python3 - "$dir" "$engine" "$display" "$description" "$template" <<'PY'
import hashlib
import json
import os
import stat
import sys
from pathlib import Path

root = Path(sys.argv[1])
engine, display, description, template = sys.argv[2:6]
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
        files[rel] = {
            "sha256": hashlib.sha256(p.read_bytes()).hexdigest(),
            "size": p.stat().st_size,
            "mode": f"{stat.S_IMODE(p.stat().st_mode):04o}",
        }
manifest = {
    "schema_version": 2,
    "engine": engine,
    "plugin_version": "1.1.0",
    "display_name": display,
    "description": description,
    "source": {"url": "https://example.invalid/voicego"},
    "engine_defaults": {"load": "eager", "config_template": template},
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

build_engine_fixture() {
  local engine=$1 id=$2 fdir="$SCRATCH/fixtures/$1" sofile
  mkdir -p -- "$fdir/lib"
  cat > "$fdir/cxx.c" <<EOF
int vg_cxx_marker(void) { return $id; }
EOF
  cc -shared -fPIC -nostdlib -Wl,-soname,libstdc++.so.6 \
    -o "$fdir/lib/libstdc++.so.6" "$fdir/cxx.c"
  cat > "$fdir/gcc.c" <<EOF
int vg_gcc_marker(void) { return $id; }
EOF
  cc -shared -fPIC -nostdlib -Wl,-soname,libgcc_s.so.1 \
    -o "$fdir/lib/libgcc_s.so.1" "$fdir/gcc.c"
  if [[ $engine == espeak ]]; then
    sofile=libespeak.so.1
    cat > "$fdir/engine.c" <<EOF
int espeak_contract_marker(void) { return $id; }
EOF
    cc -shared -fPIC -nostdlib -Wl,-soname,"$sofile" \
      -o "$fdir/lib/$sofile" "$fdir/engine.c"
    cat > "$fdir/plugin.c" <<EOF
extern int espeak_contract_marker(void);
extern int vg_cxx_marker(void);
extern int vg_gcc_marker(void);
int main(void) {
  return (espeak_contract_marker() == $id && vg_cxx_marker() == $id &&
          vg_gcc_marker() == $id) ? 0 : 1;
}
EOF
    cc -Wl,--no-as-needed -o "$fdir/plugin" "$fdir/plugin.c" \
      "$fdir/lib/libstdc++.so.6" "$fdir/lib/libgcc_s.so.1" "$fdir/lib/$sofile" \
      -Wl,--enable-new-dtags -Wl,-rpath,'$ORIGIN/lib:$ORIGIN'
  elif [[ $engine == rhvoice ]]; then
    sofile=libRHVoice.so.5
    cat > "$fdir/engine.c" <<EOF
int rhvoice_contract_marker(void) { return $id; }
EOF
    cc -shared -fPIC -nostdlib -Wl,-soname,"$sofile" \
      -o "$fdir/lib/$sofile" "$fdir/engine.c"
    cat > "$fdir/plugin.c" <<EOF
extern int rhvoice_contract_marker(void);
extern int vg_cxx_marker(void);
extern int vg_gcc_marker(void);
int main(void) {
  return (rhvoice_contract_marker() == $id && vg_cxx_marker() == $id &&
          vg_gcc_marker() == $id) ? 0 : 1;
}
EOF
    cc -Wl,--no-as-needed -o "$fdir/plugin" "$fdir/plugin.c" \
      "$fdir/lib/libstdc++.so.6" "$fdir/lib/libgcc_s.so.1" "$fdir/lib/$sofile" \
      -Wl,--enable-new-dtags -Wl,-rpath,'$ORIGIN/lib:$ORIGIN'
  else
    cat > "$fdir/ort.c" <<EOF
int ort_contract_marker(void) { return $id; }
EOF
    cc -shared -fPIC -nostdlib -Wl,-soname,libonnxruntime.so \
      -o "$fdir/lib/libonnxruntime.so" "$fdir/ort.c"
    cat > "$fdir/capi.c" <<EOF
extern int ort_contract_marker(void);
extern int vg_cxx_marker(void);
extern int vg_gcc_marker(void);
int sherpa_contract_marker(void) {
  return (ort_contract_marker() == $id && vg_cxx_marker() == $id &&
          vg_gcc_marker() == $id) ? 0 : 1;
}
EOF
    cc -shared -fPIC -Wl,--no-as-needed \
      -Wl,-soname,libsherpa-onnx-c-api.so -o "$fdir/lib/libsherpa-onnx-c-api.so" \
      "$fdir/capi.c" "$fdir/lib/libonnxruntime.so" \
      "$fdir/lib/libstdc++.so.6" "$fdir/lib/libgcc_s.so.1" \
      -Wl,--enable-new-dtags -Wl,-rpath,'$ORIGIN'
    cat > "$fdir/cxxapi.c" <<EOF
extern int sherpa_contract_marker(void);
extern int vg_cxx_marker(void);
extern int vg_gcc_marker(void);
int sherpa_cxx_contract_marker(void) {
  return (sherpa_contract_marker() == 0 && vg_cxx_marker() == $id &&
          vg_gcc_marker() == $id) ? 0 : 1;
}
EOF
    cc -shared -fPIC -Wl,--no-as-needed \
      -Wl,-soname,libsherpa-onnx-cxx-api.so -o "$fdir/lib/libsherpa-onnx-cxx-api.so" \
      "$fdir/cxxapi.c" "$fdir/lib/libsherpa-onnx-c-api.so" \
      "$fdir/lib/libonnxruntime.so" "$fdir/lib/libstdc++.so.6" \
      "$fdir/lib/libgcc_s.so.1" -Wl,--enable-new-dtags -Wl,-rpath,'$ORIGIN'
    cat > "$fdir/plugin.c" <<EOF
extern int ort_contract_marker(void);
extern int sherpa_contract_marker(void);
extern int sherpa_cxx_contract_marker(void);
extern int vg_cxx_marker(void);
extern int vg_gcc_marker(void);
int main(void) {
  return (ort_contract_marker() == $id && sherpa_contract_marker() == 0 &&
          sherpa_cxx_contract_marker() == 0 && vg_cxx_marker() == $id &&
          vg_gcc_marker() == $id) ? 0 : 1;
}
EOF
    cc -Wl,--no-as-needed -o "$fdir/plugin" "$fdir/plugin.c" \
      "$fdir/lib/libsherpa-onnx-c-api.so" \
      "$fdir/lib/libsherpa-onnx-cxx-api.so" \
      "$fdir/lib/libonnxruntime.so" "$fdir/lib/libstdc++.so.6" \
      "$fdir/lib/libgcc_s.so.1" \
      -Wl,--enable-new-dtags -Wl,-rpath,'$ORIGIN/lib:$ORIGIN'
  fi
  chmod 0755 -- "$fdir/plugin"
  chmod 0644 -- "$fdir/lib/"*.so*
}

prepare_fixtures() {
  build_engine_fixture espeak 101
  build_engine_fixture rhvoice 202
  build_engine_fixture piper 303
}

make_espeak_bundle() {
  local dir=$1 fdir="$SCRATCH/fixtures/espeak"
  rm -rf -- "$dir"; mkdir -p -- "$dir/lib"; chmod 0755 -- "$dir" "$dir/lib"
  install -m 0755 -- "$fdir/plugin" "$dir/voicego-engine-espeak"
  install -m 0644 -- "$fdir/lib/libespeak.so.1" "$dir/lib/libespeak.so.1"
  install -m 0644 -- "$fdir/lib/libstdc++.so.6" "$dir/lib/libstdc++.so.6"
  install -m 0644 -- "$fdir/lib/libgcc_s.so.1" "$dir/lib/libgcc_s.so.1"
  install -m 0644 -- "$REPO_ROOT/cmd/voicego-engine-espeak/espeak.example.toml" "$dir/espeak.example.toml"
  printf 'GNU GPL fixture license text\n' > "$dir/espeak-LICENSE.txt"
  chmod 0644 -- "$dir/espeak-LICENSE.txt"
  write_manifest "$dir" espeak "Classic espeak" "Coexistence fixture espeak bundle." espeak.example.toml
}

make_rhvoice_bundle() {
  local dir=$1 fdir="$SCRATCH/fixtures/rhvoice"
  rm -rf -- "$dir"; mkdir -p -- "$dir/lib"; chmod 0755 -- "$dir" "$dir/lib"
  install -m 0755 -- "$fdir/plugin" "$dir/voicego-engine-rhvoice"
  install -m 0644 -- "$fdir/lib/libRHVoice.so.5" "$dir/lib/libRHVoice.so.5"
  install -m 0644 -- "$fdir/lib/libstdc++.so.6" "$dir/lib/libstdc++.so.6"
  install -m 0644 -- "$fdir/lib/libgcc_s.so.1" "$dir/lib/libgcc_s.so.1"
  install -m 0644 -- "$REPO_ROOT/cmd/voicego-engine-rhvoice/rhvoice.example.toml" "$dir/rhvoice.example.toml"
  printf 'GNU GPL fixture license text\n' > "$dir/RHVoice-LICENSE.txt"
  chmod 0644 -- "$dir/RHVoice-LICENSE.txt"
  write_manifest "$dir" rhvoice "RHVoice" "Coexistence fixture rhvoice bundle." rhvoice.example.toml
}

make_piper_bundle() {
  local dir=$1 fdir="$SCRATCH/fixtures/piper"
  rm -rf -- "$dir"; mkdir -p -- "$dir/lib"; chmod 0755 -- "$dir" "$dir/lib"
  install -m 0755 -- "$fdir/plugin" "$dir/voicego-engine-piper"
  install -m 0644 -- "$fdir/lib/libonnxruntime.so" "$dir/lib/libonnxruntime.so"
  install -m 0644 -- "$fdir/lib/libsherpa-onnx-c-api.so" "$dir/lib/libsherpa-onnx-c-api.so"
  install -m 0644 -- "$fdir/lib/libsherpa-onnx-cxx-api.so" "$dir/lib/libsherpa-onnx-cxx-api.so"
  install -m 0644 -- "$fdir/lib/libstdc++.so.6" "$dir/lib/libstdc++.so.6"
  install -m 0644 -- "$fdir/lib/libgcc_s.so.1" "$dir/lib/libgcc_s.so.1"
  install -m 0644 -- "$REPO_ROOT/cmd/voicego-engine-piper/piper.example.toml" "$dir/piper.example.toml"
  printf 'MIT fixture onnxruntime license text\n' > "$dir/onnxruntime-LICENSE.txt"
  printf 'Apache fixture sherpa-onnx license text\n' > "$dir/sherpa-onnx-LICENSE.txt"
  chmod 0644 -- "$dir/onnxruntime-LICENSE.txt" "$dir/sherpa-onnx-LICENSE.txt"
  write_manifest "$dir" piper "Piper (sherpa-onnx)" "Coexistence fixture piper bundle." piper.example.toml
}

make_espeak_data() {
  local dir=$1
  rm -rf -- "$dir"; mkdir -p -- "$dir/espeak-data/voices/!v"
  printf 'name m1\n' > "$dir/espeak-data/voices/!v/m1"
  printf 'name en\n' > "$dir/espeak-data/voices/en"
  printf 'phondata fixture\n' > "$dir/espeak-data/phondata"
  chmod 0755 -- "$dir" "$dir/espeak-data" "$dir/espeak-data/voices" "$dir/espeak-data/voices/!v"
  chmod 0644 -- "$dir/espeak-data/voices/!v/m1" "$dir/espeak-data/voices/en" "$dir/espeak-data/phondata"
}

make_rhvoice_data() {
  local dir=$1 d
  rm -rf -- "$dir"; mkdir -p -- "$dir/languages" "$dir/voices"
  for d in irina:Irina:Russian alan:Alan:English bdl:Bdl:English; do
    local name rest disp lang
    name=${d%%:*}
    rest=${d#*:}
    disp=${rest%%:*}
    lang=${rest#*:}
    mkdir -p -- "$dir/voices/$name"
    printf 'name=%s\nlanguage=%s\n' "$disp" "$lang" > "$dir/voices/$name/voice.info"
    chmod 0755 -- "$dir/voices/$name"
    chmod 0644 -- "$dir/voices/$name/voice.info"
  done
  chmod 0755 -- "$dir" "$dir/languages" "$dir/voices"
}

make_piper_models() {
  local dir=$1
  rm -rf -- "$dir"; mkdir -p -- "$dir/en_US-amy-low/espeak-ng-data" \
    "$dir/ru_RU-denis-medium/espeak-ng-data"
  printf 'dummy onnx payload\n' > "$dir/en_US-amy-low/en_US-amy-low.onnx"
  printf 'token 0\n' > "$dir/en_US-amy-low/tokens.txt"
  printf '{"audio":{"sample_rate":16000},"language":{"code":"en_US","family":"en"}}\n' > "$dir/en_US-amy-low/en_US-amy-low.onnx.json"
  printf 'dummy onnx payload\n' > "$dir/ru_RU-denis-medium/ru_RU-denis-medium.onnx"
  printf 'token 0\n' > "$dir/ru_RU-denis-medium/tokens.txt"
  printf '{"audio":{"sample_rate":22050},"language":{"code":"ru_RU","family":"ru"}}\n' > "$dir/ru_RU-denis-medium/ru_RU-denis-medium.onnx.json"
  chmod 0755 -- "$dir" "$dir/en_US-amy-low" "$dir/en_US-amy-low/espeak-ng-data" \
    "$dir/ru_RU-denis-medium" "$dir/ru_RU-denis-medium/espeak-ng-data"
  chmod 0644 -- "$dir/en_US-amy-low/"* "$dir/ru_RU-denis-medium/"*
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
  export FORBIDDEN_LOG="$CASE_DIR/forbidden.log"
  export SPY_LOG="$CASE_DIR/spy.log"
  : > "$FORBIDDEN_LOG"
  : > "$SPY_LOG"
  unset LD_LIBRARY_PATH || true

  cat > "$CASE_DIR/bin/voicegod" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'tool=voicegod args=%s\n' "$*" >> "${SPY_LOG:?}"
exit 0
EOF
  cat > "$CASE_DIR/bin/voicego-plugin" <<'EOF'
#!/bin/bash
set -euo pipefail
printf 'tool=voicego-plugin args=%s\n' "$*" >> "${SPY_LOG:?}"
exit 0
EOF
  local t
  for t in sudo systemctl service curl wget git spd-say pactl pw-cli pipewire pulseaudio; do
    cat > "$CASE_DIR/bin/$t" <<'EOF'
#!/bin/bash
printf 'tool=%s args=%s\n' "${0##*/}" "$*" >> "${FORBIDDEN_LOG:?}"
exit 90
EOF
    chmod 0755 -- "$CASE_DIR/bin/$t"
  done
  chmod 0755 -- "$CASE_DIR/bin/voicegod" "$CASE_DIR/bin/voicego-plugin"

  make_espeak_bundle "$CASE_DIR/bundles/espeak"
  make_rhvoice_bundle "$CASE_DIR/bundles/rhvoice"
  make_piper_bundle "$CASE_DIR/bundles/piper"
  make_espeak_data "$CASE_DIR/data/espeak"
  make_rhvoice_data "$CASE_DIR/data/rhvoice"
  make_piper_models "$CASE_DIR/models/piper"
  write_seed "$CASE_DIR/seed.toml"
}

install_engine() {
  local engine=$1 out="$CASE_DIR/install-$engine.out" err="$CASE_DIR/install-$engine.err"
  local rc=0
  case $engine in
    espeak)
      env -u LD_LIBRARY_PATH "$ESPEAK_INSTALLER" \
        --bundle "$CASE_DIR/bundles/espeak" \
        --data-path "$CASE_DIR/data/espeak" \
        --from-config "$CASE_DIR/seed.toml" \
        --default-voice default --default-language en >"$out" 2>"$err" || rc=$?
      ;;
    rhvoice)
      env -u LD_LIBRARY_PATH "$RHVOICE_INSTALLER" \
        --bundle "$CASE_DIR/bundles/rhvoice" \
        --data-path "$CASE_DIR/data/rhvoice" \
        --from-config "$CASE_DIR/seed.toml" \
        --default-voice Irina --default-language ru >"$out" 2>"$err" || rc=$?
      ;;
    piper)
      env -u LD_LIBRARY_PATH "$PIPER_INSTALLER" \
        --bundle "$CASE_DIR/bundles/piper" \
        --models-dir "$CASE_DIR/models/piper" \
        --from-config "$CASE_DIR/seed.toml" \
        --default-voice en_US-amy-low --default-language en-US >"$out" 2>"$err" || rc=$?
      ;;
    *) fail_test "unknown engine: $engine" ;;
  esac
  if [[ $rc -ne 0 ]]; then
    printf -- '--- %s installer stderr ---\n' "$engine" >&2
    tail -n 40 "$err" >&2
    printf -- '--- %s installer stdout ---\n' "$engine" >&2
    tail -n 40 "$out" >&2
    fail_test "$engine installer failed (exit $rc)"
  fi
}

verify_engine_installed() {
  local engine=$1 phase=${2:-final}
  local plugin="voicego-engine-$engine"
  local plugin_root="$XDG_DATA_HOME/voicego/plugins"
  local plugin_dir="$plugin_root/$engine"
  local plugin_file="$plugin_dir/$plugin"
  local plugin_link="$plugin_root/$plugin"
  local lib_dir="$plugin_dir/lib"
  local fdir="$SCRATCH/fixtures/$engine"
  local lib resolved_dir ldd_out name

  assert_symlink "$plugin_link" "$engine/$plugin"
  assert_file "$plugin_file"
  assert_mode "$plugin_file" 755
  assert_dir "$plugin_dir"
  assert_dir "$lib_dir"

  resolved_dir=$(cd -- "$lib_dir" && pwd -P)
  for name in "$fdir/lib/"*; do
    local base=${name##*/}
    assert_file "$lib_dir/$base"
    assert_mode "$lib_dir/$base" 644
    assert_same_bytes "$lib_dir/$base" "$name"
  done
  # The private lib directory must hold exactly this engine's bundled libs.
  local want_entries got_entries
  want_entries=$(find "$fdir/lib" -maxdepth 1 -type f -printf '%f\n' | sort)
  got_entries=$(find "$lib_dir" -maxdepth 1 -type f -printf '%f\n' | sort)
  assert_eq "$got_entries" "$want_entries" "$engine private lib directory entries"

  ldd_out=$(env -u LD_LIBRARY_PATH ldd -- "$plugin_file" 2>&1) ||
    fail_test "$engine ldd failed: $ldd_out"
  for name in "$fdir/lib/"*; do
    local base=${name##*/}
    assert_contains "$ldd_out" "$base => $resolved_dir/$base" "$engine ldd resolves $base from private lib"
  done
  local required_so
  case $engine in
    espeak) required_so=libespeak.so.1 ;;
    rhvoice) required_so=libRHVoice.so.5 ;;
    piper) required_so=libsherpa-onnx-c-api.so ;;
  esac
  assert_contains "$ldd_out" "$required_so => $resolved_dir/$required_so" "$engine required shared library path"
  if [[ $engine == piper ]]; then
    local cxx_out
    cxx_out=$(env -u LD_LIBRARY_PATH ldd -- "$lib_dir/libsherpa-onnx-cxx-api.so" 2>&1) ||
      fail_test "piper cxx-api ldd failed: $cxx_out"
    for name in "$fdir/lib/"*; do
      local base=${name##*/}
      [[ $base == libsherpa-onnx-cxx-api.so ]] && continue
      assert_contains "$cxx_out" "$base => $resolved_dir/$base" "piper cxx-api ldd resolves $base from private lib"
    done
  fi

  # Both the real path and the relative activation symlink must run the plugin
  # against its own RUNPATH-resolved libstdc++/libgcc_s marker values.
  env -u LD_LIBRARY_PATH "$plugin_file" ||
    fail_test "$engine plugin execution via real path failed (bundled markers mismatch)"
  env -u LD_LIBRARY_PATH "$plugin_link" ||
    fail_test "$engine plugin execution via activation symlink failed (bundled markers mismatch)"

  if [[ $phase == final ]]; then
    local engine_conf="$XDG_CONFIG_HOME/voicego/engines/$engine.toml"
    assert_file "$engine_conf"
    assert_mode "$engine_conf" 644
  fi
}

verify_root_config() {
  local root_conf="$XDG_CONFIG_HOME/voicego/voicego.toml"
  assert_file "$root_conf"
  python3 - "$root_conf" "$XDG_CONFIG_HOME/voicego/engines" <<'PY'
import os
import sys
import tomllib

root_conf, conf_dir = sys.argv[1:3]
with open(root_conf, "rb") as fh:
    doc = tomllib.load(fh)
entries = doc.get("engines", {}).get("engine", [])
assert isinstance(entries, list), entries
for engine in ("espeak", "rhvoice", "piper"):
    matching = [e for e in entries if isinstance(e, dict) and e.get("name") == engine]
    assert len(matching) == 1, (engine, entries)
    conf = matching[0]["config"]
    assert conf == os.path.join(conf_dir, engine + ".toml"), (engine, conf)
    assert os.path.isfile(conf), conf
PY
}

run_order_case() {
  local label=$1 order=$2 legacy=${3:-no}
  new_case "$label"
  local plugin_root="$XDG_DATA_HOME/voicego/plugins"
  if [[ $legacy == yes ]]; then
    mkdir -p -- "$plugin_root/lib"
    printf 'legacy shared libstdc++ sentinel\n' > "$plugin_root/lib/libstdc++.so.6"
    printf 'legacy shared libgcc sentinel\n' > "$plugin_root/lib/libgcc_s.so.1"
    chmod 0644 -- "$plugin_root/lib/libstdc++.so.6" "$plugin_root/lib/libgcc_s.so.1"
  fi

  local engine
  for engine in $order; do
    install_engine "$engine"
  done

  if [[ $legacy == yes ]]; then
    assert_file "$plugin_root/lib/libstdc++.so.6"
    assert_file "$plugin_root/lib/libgcc_s.so.1"
    assert_eq "$(cat "$plugin_root/lib/libstdc++.so.6")" "legacy shared libstdc++ sentinel" "legacy shared libstdc++ untouched"
    assert_eq "$(cat "$plugin_root/lib/libgcc_s.so.1")" "legacy shared libgcc sentinel" "legacy shared libgcc untouched"
  else
    assert_not_exists "$plugin_root/lib"
  fi

  for engine in espeak rhvoice piper; do
    verify_engine_installed "$engine"
  done
  verify_root_config

  # The three engines must have distinct libstdc++ and libgcc_s bytes in
  # their private directories.
  local d1 d2 d3
  d1=$(sha256sum "$plugin_root/espeak/lib/libstdc++.so.6" | cut -d' ' -f1)
  d2=$(sha256sum "$plugin_root/rhvoice/lib/libstdc++.so.6" | cut -d' ' -f1)
  d3=$(sha256sum "$plugin_root/piper/lib/libstdc++.so.6" | cut -d' ' -f1)
  [[ $d1 != "$d2" && $d1 != "$d3" && $d2 != "$d3" ]] ||
    fail_test "libstdc++ digests are not distinct across engines"
  d1=$(sha256sum "$plugin_root/espeak/lib/libgcc_s.so.1" | cut -d' ' -f1)
  d2=$(sha256sum "$plugin_root/rhvoice/lib/libgcc_s.so.1" | cut -d' ' -f1)
  d3=$(sha256sum "$plugin_root/piper/lib/libgcc_s.so.1" | cut -d' ' -f1)
  [[ $d1 != "$d2" && $d1 != "$d3" && $d2 != "$d3" ]] ||
    fail_test "libgcc_s digests are not distinct across engines"

  assert_eq "$(grep -c '^tool=voicego-plugin ' "$SPY_LOG")" 3 "voicego-plugin check invocations"
  assert_eq "$(grep -c '^tool=voicegod ' "$SPY_LOG")" 3 "voicegod lint invocations"
  assert_no_forbidden
}

prepare_fixtures

run_test "coexistence espeak->rhvoice->piper with legacy shared-lib sentinels" \
  run_order_case forward_legacy "espeak rhvoice piper" yes
run_test "coexistence piper->rhvoice->espeak" \
  run_order_case reverse "piper rhvoice espeak" no
run_test "coexistence rhvoice->piper->espeak" \
  run_order_case rotated "rhvoice piper espeak" no

printf '%d tests, %d failed\n' "$TOTAL" "$FAILED"
[[ $FAILED -eq 0 ]]
