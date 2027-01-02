#!/bin/bash
# Isolated 2.8 plugin install/synth smoke test for a disposable container.
set -euo pipefail

stage=""
bin=""
scripts=""
image_id="unknown"
role="positive"
glibc_expected=""
piper_models_dir=""
piper_streaming_models_dir=""
engines_filter=""
arch="amd64"
url_prefix="https://github.com/Ravino/voicego/releases/download/plugin-catalog/"
models_prefix="https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/"

usage() {
  echo "usage: $0 --stage DIR --bin DIR --scripts DIR --image-id ID --role positive|negative --glibc VERSION [--arch amd64|arm64] [--piper-models-dir DIR] [--piper-streaming-models-dir DIR] [--engines all|ENGINE,ENGINE...]" >&2
  exit 2
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --stage) stage="${2:-}"; shift 2 ;;
    --bin) bin="${2:-}"; shift 2 ;;
    --scripts) scripts="${2:-}"; shift 2 ;;
    --image-id) image_id="${2:-}"; shift 2 ;;
    --role) role="${2:-}"; shift 2 ;;
    --glibc) glibc_expected="${2:-}"; shift 2 ;;
    --piper-models-dir) piper_models_dir="${2:-}"; shift 2 ;;
    --piper-streaming-models-dir) piper_streaming_models_dir="${2:-}"; shift 2 ;;
    --engines) engines_filter="${2:-}"; shift 2 ;;
    --arch) arch="${2:-}"; shift 2 ;;
    --url-prefix) url_prefix="${2:-}"; shift 2 ;;
    --models-url-prefix) models_prefix="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "smoke_install_2_8: unknown argument: $1" >&2; usage ;;
  esac
done
selected_engines=()
if [ -n "$engines_filter" ] && [ "$engines_filter" != "all" ]; then
  IFS=',' read -r -a selected_engines <<< "$engines_filter"
  for engine in "${selected_engines[@]}"; do
    case "$engine" in
      rhvoice|espeak|espeak-ng|piper|piper-streaming|newfon|granit|lumen|vesper|zarya|kadet|largo|tremola) ;;
      *) echo "smoke_install_2_8: unknown engine in --engines: $engine" >&2; exit 2 ;;
    esac
  done
fi

engine_selected() {
  local engine="$1"
  if [ "${#selected_engines[@]}" -eq 0 ]; then
    return 0
  fi
  local item
  for item in "${selected_engines[@]}"; do
    if [ "$item" = "$engine" ]; then
      return 0
    fi
  done
  return 1
}
for req in stage bin scripts image_id glibc_expected; do
  [ -n "${!req}" ] || usage
done
case "$role" in positive|negative) ;; *) usage ;; esac
case "$arch" in
  amd64|arm64) ;;
  aarch64) arch="arm64" ;;
  *) usage ;;
esac

fail() {
  echo "smoke_install_2_8: $*" >&2
  exit 1
}
log() { echo "=== $*"; }

if [ ! -f /.dockerenv ] && [ ! -f /run/.containerenv ]; then
  fail "refusing to run outside a disposable container"
fi
case "$stage" in
  */.local/*|*/bin/voicegod|*/libexec/voicego*) fail "refusing production-like stage path: $stage" ;;
esac
stage="$(readlink -f "$stage")"
bin="$(readlink -f "$bin")"
scripts="$(readlink -f "$scripts")"
[ -d "$stage/catalog" ] || fail "missing stage catalog: $stage/catalog"
smoke_catalog="$stage/smoke-catalog"
[ -d "$smoke_catalog" ] || fail "missing signed smoke catalog: $smoke_catalog"
[ -f "$smoke_catalog/plugin-index-v2.json" ] || fail "missing signed smoke catalog index"
[ -f "$smoke_catalog/plugin-index-v2.json.sig" ] || fail "missing signed smoke catalog signature"
[ -f "$smoke_catalog/trust-key.json" ] || fail "missing smoke catalog trust key"
if [ -d "$stage/cli/$arch" ]; then
  cli_dir="$stage/cli/$arch"
else
  cli_dir="$stage/cli"
fi
[ -x "$cli_dir/voicego" ] || fail "missing staged static $arch voicego CLI"
[ -x "$cli_dir/voicegod" ] || fail "missing staged static $arch voicegod"
[ -x "$bin/smoke-asset-server" ] || fail "missing smoke-asset-server"
[ -x "$bin/ssip-probe" ] || fail "missing ssip-probe"
[ -x "$bin/smoke-elfcheck" ] || fail "missing smoke-elfcheck"
[ -x "$bin/smoke-runtime-check" ] || fail "missing smoke-runtime-check"
[ -x "$scripts/smoke_plugin_bundle.sh" ] || fail "missing smoke_plugin_bundle.sh"
[ -f "$scripts/smoke_select.sh" ] || fail "missing smoke_select.sh"
# shellcheck source=smoke_select.sh
. "$scripts/smoke_select.sh"

# Verify the container matches the expected glibc baseline.
actual_glibc="$(ldd --version 2>&1 | sed -n '1s/.* //p')"
case "$actual_glibc" in
  *.*) ;;
  *) fail "cannot determine container glibc version: $actual_glibc" ;;
esac
if [ "$role" = negative ]; then
  case "$actual_glibc" in
    2.28*) ;;
    *) fail "negative image expected glibc 2.28, got $actual_glibc" ;;
  esac
elif [ "$glibc_expected" != "rolling" ]; then
  if awk -v a="$actual_glibc" -v e="$glibc_expected" 'BEGIN { split(a,x,"."); split(e,y,"."); exit !(x[1]+0==y[1]+0 && x[2]+0>=y[2]+0) }'; then :; else
    fail "container glibc $actual_glibc is older than expected baseline $glibc_expected"
  fi
fi

S="${TMPDIR:-/tmp}/vg-smoke"
[ ! -L "$S" ] || fail "refusing symlink scratch root: $S"
mkdir -p "$S"
chmod 755 "$S"
W="$(mktemp -d "$S/run.XXXXXX")"
chmod 755 "$W"
server_pid=""
daemon_pid=""
cleanup() {
  if [ -n "$daemon_pid" ]; then
    kill -TERM -- "-$daemon_pid" 2>/dev/null || kill -TERM "$daemon_pid" 2>/dev/null || true
    for _ in $(seq 1 50); do kill -0 "$daemon_pid" 2>/dev/null || break; sleep 0.1; done
    kill -KILL -- "-$daemon_pid" 2>/dev/null || kill -KILL "$daemon_pid" 2>/dev/null || true
    daemon_pid=""
  fi
  if [ -n "$server_pid" ]; then
    kill -TERM -- "-$server_pid" 2>/dev/null || kill -TERM "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
    server_pid=""
  fi
}
trap cleanup EXIT INT TERM HUP

# Minimal base images must not supply the bundled TTS libraries.
for d in /usr/lib /lib /usr/local/lib; do
  [ -d "$d" ] || continue
  found="$(find "$d" -maxdepth 5 \( -name 'librhvoice*' -o -name 'libespeak.so*' -o -name 'libespeak-ng*' -o -name 'libonnxruntime*' -o -name 'libsherpa*' \) -print -quit 2>/dev/null || true)"
  [ -z "$found" ] || fail "system TTS library present in base image: $found"
done

listen_addr="127.0.0.1:18080"

start_asset_server() {
  local ready="$W/asset-server.addr" log="$W/asset-server.log"
  local args=(
    -listen "$listen_addr"
    -dir "$smoke_catalog"
    -dir "$stage/catalog"
    -ready-file "$ready"
    -log-file "$log"
  )
  if [ -n "$piper_models_dir" ]; then
    [ -d "$piper_models_dir" ] || fail "missing piper models dir: $piper_models_dir"
    args+=(-dir "$piper_models_dir")
  fi
  if [ -n "$piper_streaming_models_dir" ]; then
    [ -d "$piper_streaming_models_dir" ] || fail "missing piper-streaming models dir: $piper_streaming_models_dir"
    args+=(-dir "$piper_streaming_models_dir")
  fi
  setsid env -i PATH="$PATH" LC_ALL=C "$bin/smoke-asset-server" "${args[@]}" >"$W/asset-server.stdout" 2>&1 &
  server_pid=$!
  for _ in $(seq 1 100); do
    [ -s "$ready" ] && break
    kill -0 "$server_pid" 2>/dev/null || { cat "$W/asset-server.stdout" >&2 || true; fail "asset server died"; }
    sleep 0.05
  done
  [ -s "$ready" ] || fail "asset server did not become ready"
  local addr
  addr="$(tr -d '\r\n' < "$ready")"
  [ "$addr" = "$listen_addr" ] || fail "asset server listened on $addr, expected $listen_addr"
  grep -qF "http://${listen_addr}/" "$smoke_catalog/plugin-index-v2.json" || \
    fail "signed smoke catalog is not bound to loopback ${listen_addr}"
}

INDEX="$smoke_catalog/plugin-index-v2.json"
TRUST_KEY="$smoke_catalog/trust-key.json"

start_asset_server

if [ "$role" = negative ]; then
  if ! neg_engine="$(smoke_choose_negative_engine "$arch" "$smoke_catalog" "${selected_engines[@]}")"; then
    fail "negative smoke found no selected engine with exactly one $arch archive in smoke catalog"
  fi
  log "negative host compatibility: engine=$neg_engine image=$image_id glibc=$actual_glibc"
  e="$W/neg"
  mkdir -p "$e"/{home,config/voicego/engines.d,config/voicego/engines,data,state,cache,runtime,tmp}
  chmod 755 "$e" "$e"/{home,config,config/voicego,config/voicego/engines.d,config/voicego/engines,data,state,cache,runtime,tmp}
  printf '[server]\nlog_level = "info"\n' > "$e/config/voicego/voicego.toml"
  chmod 644 "$e/config/voicego/voicego.toml"
  run_cli() {
    env -i HOME="$e/home" XDG_CONFIG_HOME="$e/config" XDG_DATA_HOME="$e/data" \
      XDG_STATE_HOME="$e/state" XDG_CACHE_HOME="$e/cache" XDG_RUNTIME_DIR="$e/runtime" \
      TMPDIR="$e/tmp" PATH="$PATH" LC_ALL=C "$cli_dir/voicego" "$@"
  }
  set +e
  info_out="$(run_cli plugin info "$neg_engine" --index "$INDEX" --trust-key "$TRUST_KEY" --json 2>"$e/info.err")"
  info_rc=$?
  set -e
  combined="$info_out
$(cat "$e/info.err")"
  printf '%s\n' "$combined" > "$e/info.combined"
  if [ "$info_rc" -eq 0 ]; then
    printf '%s\n' "$info_out" | grep -Eqi 'unmet|incompatible|compatible[^a-z]*false|requires.*glibc|host libc' || \
      fail "negative info did not report incompatibility: $info_out"
  else
    printf '%s\n' "$combined" | grep -Eqi 'unmet|incompatible|glibc|host libc' || \
      fail "negative info failed without compatibility reason: $combined"
  fi
  set +e
  install_out="$(run_cli plugin install "$neg_engine" --index "$INDEX" --trust-key "$TRUST_KEY" --yes --json 2>"$e/install.err")"
  install_rc=$?
  set -e
  install_combined="$install_out
$(cat "$e/install.err")"
  printf '%s\n' "$install_combined" > "$e/install.combined"
  [ "$install_rc" -ne 0 ] || fail "$neg_engine install succeeded on glibc 2.28 host"
  printf '%s\n' "$install_combined" | grep -Eqi 'unmet|incompatible|glibc|host libc|host requirement' || \
    fail "$neg_engine refusal lacked unmet compatibility reason: $install_combined"
  [ ! -e "$e/config/voicego/engines/${neg_engine}.toml" ] || fail "$neg_engine engine config was written on refusal"
  [ ! -e "$e/config/voicego/engines.d/${neg_engine}.toml" ] || fail "$neg_engine drop-in was written on refusal"
  sleep 0.2
  if grep -Eq "GET /[^ ]*${neg_engine}-[^ ]*\.tar\.gz" "$W/asset-server.log" 2>/dev/null; then
    fail "$neg_engine archive was downloaded before compatibility refusal"
  fi
  echo "NEGATIVE_OK engine=$neg_engine image=$image_id glibc=$actual_glibc rc=$install_rc"
  exit 0
fi

# Check every catalog engine archive on this distro before install flows.
for engine in rhvoice espeak espeak-ng piper piper-streaming newfon granit lumen vesper zarya kadet largo tremola; do
  engine_selected "$engine" || continue
  shopt -s nullglob
  archives=()
  for candidate in "$smoke_catalog/${engine}-"*-linux-"${arch}".tar.gz; do
    if [ "$engine" = espeak ]; then
      case "$(basename "$candidate")" in
        espeak-ng-*) continue ;;
      esac
    fi
    if [ "$engine" = piper ]; then
      case "$(basename "$candidate")" in
        piper-streaming-*) continue ;;
      esac
    fi
    archives+=("$candidate")
  done
  shopt -u nullglob
  [ "${#archives[@]}" -eq 1 ] || fail "expected one signed $engine $arch archive in smoke catalog, got ${#archives[@]}"
  "$scripts/smoke_plugin_bundle.sh" \
    --archive "${archives[0]}" --engine "$engine" --arch "$arch" \
    --elfcheck "$bin/smoke-elfcheck" --work "$W/bundles"
done

write_env_config() {
  local e="$1" eng="$2" lang="$3" voice="$4"
  mkdir -p "$e"/{home,config/voicego/engines.d,config/voicego/engines,data,state,cache,runtime,tmp}
  chmod 755 "$e" "$e"/{home,config,config/voicego,config/voicego/engines.d,config/voicego/engines,data,state,cache,runtime,tmp}
  printf 'name = "null"\n' > "$e/config/voicego/outputs-null.toml"
  cat > "$e/config/voicego/voicego.toml" <<TOML
[server]
log_level = "info"
log_format = "text"
log_file = ""
queue_size = 64
sink_open_timeout_ms = 1500
metrics_cache_ms = 1000
metrics_interval = "200ms"
sink_prewarm = false

[transports.unix]
enabled = true
path = "\$XDG_RUNTIME_DIR/voicego/voicego.sock"
mtls_enabled = false

[transports.tcp]
enabled = false
host = "127.0.0.1"
port = 6560
plain_allowed = "loopback_only"
mtls_enabled = false

[defaults]
engine = "$eng"
language = "$lang"
voice = "$voice"
output_module = "null"

[engines]

[[include.output]]
path = "$e/config/voicego/outputs-null.toml"
TOML
  chmod 644 "$e/config/voicego/"*.toml
}

set_env_vars() {
  local e="$1"
  export HOME="$e/home" XDG_CONFIG_HOME="$e/config" XDG_DATA_HOME="$e/data" \
    XDG_STATE_HOME="$e/state" XDG_CACHE_HOME="$e/cache" XDG_RUNTIME_DIR="$e/runtime" \
    TMPDIR="$e/tmp" LC_ALL=C
  unset NOTIFY_SOCKET LISTEN_FDS LISTEN_PID LISTEN_FDNAMES WATCHDOG_USEC WATCHDOG_PID \
    JACK_DEFAULT_SERVER VOICEGO_ALSA_REAL_DEVICE VOICEGO_JACK_DUMMY_SERVER || true
}

run_cli() {
  env -i HOME="$HOME" XDG_CONFIG_HOME="$XDG_CONFIG_HOME" XDG_DATA_HOME="$XDG_DATA_HOME" \
    XDG_STATE_HOME="$XDG_STATE_HOME" XDG_CACHE_HOME="$XDG_CACHE_HOME" \
    XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR" TMPDIR="$TMPDIR" PATH="$PATH" LC_ALL=C \
    "$cli_dir/voicego" "$@"
}

start_daemon() {
  local e="$1" log="$e/daemon.log"
  setsid env -i HOME="$HOME" XDG_CONFIG_HOME="$XDG_CONFIG_HOME" XDG_DATA_HOME="$XDG_DATA_HOME" \
    XDG_STATE_HOME="$XDG_STATE_HOME" XDG_CACHE_HOME="$XDG_CACHE_HOME" \
    XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR" TMPDIR="$TMPDIR" PATH="$PATH" LC_ALL=C \
    "$cli_dir/voicegod" -config "$e/config/voicego/voicego.toml" -shutdown-grace 3s >"$log" 2>&1 &
  daemon_pid=$!
  for _ in $(seq 1 150); do
    if [ -S "$e/runtime/voicego/voicego.sock" ] && grep -qF 'msg="voicegod: ready"' "$log"; then break; fi
    kill -0 "$daemon_pid" 2>/dev/null || { sed -n '1,120p' "$log" >&2; fail "daemon died during startup"; }
    sleep 0.2
  done
  [ -S "$e/runtime/voicego/voicego.sock" ] || fail "daemon socket not ready"
  grep -qF 'msg="voicegod: ready"' "$log" || fail "daemon readiness line not found"
  local exe
  exe="$(readlink -f "/proc/$daemon_pid/exe" 2>/dev/null || true)"
  [ "$exe" = "$(readlink -f "$cli_dir/voicegod")" ] || fail "daemon exe mismatch: $exe"
  case "$exe" in
    /www/*|*/\.local/*) fail "refusing production-like daemon exe: $exe" ;;
  esac
}

stop_daemon() {
  [ -n "$daemon_pid" ] || return 0
  kill -TERM -- "-$daemon_pid" 2>/dev/null || kill -TERM "$daemon_pid" 2>/dev/null || true
  for _ in $(seq 1 100); do kill -0 "$daemon_pid" 2>/dev/null || break; sleep 0.1; done
  if kill -0 "$daemon_pid" 2>/dev/null; then
    kill -KILL -- "-$daemon_pid" 2>/dev/null || kill -KILL "$daemon_pid" 2>/dev/null || true
  fi
  wait "$daemon_pid" 2>/dev/null || true
  daemon_pid=""
}

wait_runtime() {
  local e="$1" eng="$2" generation="$3" reload="$4" state="${5:-READY}"
  local args=(-file "$e/runtime/voicego/runtime.json" -engine "$eng" -state "$state")
  if [ "$generation" != "-" ]; then args+=(-generation "$generation"); fi
  if [ "$reload" = 1 ]; then args+=(-expect-reload); fi
  for _ in $(seq 1 100); do
    if "$bin/smoke-runtime-check" "${args[@]}" >/dev/null 2>&1; then
      if [ "$state" = REGISTERED ]; then
        # A lazy engine stays REGISTERED on disk until the first SIGHUP reload.
        for _ in 1 2 3; do
          sleep 0.2
          "$bin/smoke-runtime-check" "${args[@]}" >/dev/null 2>&1 \
            || fail "engine $eng left REGISTERED before the first request"
        done
      fi
      "$bin/smoke-runtime-check" "${args[@]}"
      return 0
    fi
    sleep 0.2
  done
  "$bin/smoke-runtime-check" "${args[@]}" || true
  fail "runtime.json did not reach expected state (engine=$eng state=$state generation=$generation reload=$reload)"
}

wait_pcm() {
  local log="$1" min="$2" bytes reqs
  for _ in $(seq 1 300); do
    bytes="$(grep 'metrics snapshot' "$log" 2>/dev/null | sed -n 's/.*audio_bytes_written_total=\([0-9][0-9]*\).*/\1/p' | tail -1 || true)"
    reqs="$(grep 'metrics snapshot' "$log" 2>/dev/null | sed -n 's/.*requests_completed_total=\([0-9][0-9]*\).*/\1/p' | tail -1 || true)"
    if [ -n "$bytes" ] && [ -n "$reqs" ] && [ "$bytes" -gt "$min" ] && [ "$reqs" -ge 1 ]; then
      echo "PCM_OK bytes=$bytes requests=$reqs"
      return 0
    fi
    sleep 0.2
  done
  grep 'metrics snapshot' "$log" | tail -5 >&2 || true
  fail "no PCM written to null sink (baseline=$min)"
}

install_from_catalog() {
  local e="$1"; shift
  run_cli plugin install "$@" --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/install.json"
}

check_config() {
  local file="$1"; shift
  [ -f "$file" ] || fail "missing config file: $file"
  local pat
  for pat in "$@"; do
    grep -Eq "$pat" "$file" || fail "config $file missing pattern: $pat"
  done
}

check_asset_installed() {
  local engine="$1" asset="$2" e="$3"
  run_cli plugin asset list "$engine" --installed --json --index "$INDEX" --trust-key "$TRUST_KEY" >"$e/assets-$asset.json"
  grep -qF "$asset" "$e/assets-$asset.json" || fail "installed asset $asset not listed for $engine"
}

check_asset_not_installed() {
  local engine="$1" asset="$2" e="$3"
  run_cli plugin asset list "$engine" --installed --json --index "$INDEX" --trust-key "$TRUST_KEY" >"$e/assets-$asset.json"
  if grep -qF "$asset" "$e/assets-$asset.json"; then
    fail "optional asset $asset unexpectedly installed for $engine"
  fi
}

if engine_selected newfon; then
# --- Newfon default install: no data asset, installs and speaks without Rulex ---
log "newfon default flow (no rulex data)"
e="$W/newfon"
write_env_config "$e" newfon ru newfon-male-1
set_env_vars "$e"
run_cli plugin info newfon --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "newfon"' "$e/info.json" || grep -qF '"name": "newfon"' "$e/info.json" || fail "newfon info output unexpected"
install_from_catalog "$e" newfon --yes --no-reload
check_config "$e/config/voicego/engines/newfon.toml" \
  '^[[:space:]]*default_voice[[:space:]]*=' \
  '^[[:space:]]*use_rulex[[:space:]]*=[[:space:]]*false([[:space:]]*(#.*)?)?$'
if grep -Eq '^[[:space:]]*data_path[[:space:]]*=' "$e/config/voicego/engines/newfon.toml"; then
  fail "default newfon install must not seed data_path without the data asset"
fi
check_asset_not_installed newfon newfon-rulex-data "$e"
[ -f "$e/config/voicego/engines.d/newfon.toml" ] || fail "newfon drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/newfon/0.6.0" --engine newfon --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
start_daemon "$e"
wait_runtime "$e" newfon 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine newfon -language ru \
  -voice newfon-male-1 -text "привет" -timeout 30s | tee "$e/ssip.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

# --- Newfon with explicit Rulex data asset: seeds data_path and uses Rulex ---
log "newfon rulex data flow"
e="$W/newfon-rulex"
write_env_config "$e" newfon ru newfon-male-1
set_env_vars "$e"
install_from_catalog "$e" newfon --asset newfon-rulex-data --yes --no-reload
check_config "$e/config/voicego/engines/newfon.toml" \
  '^[[:space:]]*default_voice[[:space:]]*=' \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
[ -f "$e/config/voicego/engines.d/newfon.toml" ] || fail "newfon drop-in missing"
check_asset_installed newfon newfon-rulex-data "$e"
rulex_data="$e/data/voicego/engines/newfon/data"
[ -f "$rulex_data/rulex/rulex.db" ] || fail "newfon rulex.db missing at $rulex_data/rulex/rulex.db"
[ -f "$rulex_data/rulex/locale/ru_RU.KOI8-R/LC_CTYPE" ] || fail "newfon rulex locale missing under $rulex_data/rulex/locale"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/newfon/0.6.0" --engine newfon --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
sed -i 's/^[[:space:]]*use_rulex[[:space:]]*=[[:space:]]*false/use_rulex = true/' "$e/config/voicego/engines/newfon.toml"
check_config "$e/config/voicego/engines/newfon.toml" \
  '^[[:space:]]*use_rulex[[:space:]]*=[[:space:]]*true'
start_daemon "$e"
wait_runtime "$e" newfon 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine newfon -language ru \
  -voice newfon-male-1 -text "привет" -timeout 30s | tee "$e/ssip.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected granit; then
# --- Granit: schema-2 bundle + recommended catalog voice packs ---
log "granit flow (three catalog voice packs)"
e="$W/granit"
write_env_config "$e" granit ru miron16ct
set_env_vars "$e"
run_cli plugin info granit --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "granit"' "$e/info.json" || grep -qF '"name": "granit"' "$e/info.json" || fail "granit info output unexpected"
install_from_catalog "$e" granit --yes --no-reload
[ -f "$e/config/voicego/engines/granit.toml" ] || fail "granit engine config missing"
check_config "$e/config/voicego/engines/granit.toml" \
  '^[[:space:]]*default_preset[[:space:]]*=[[:space:]]*"neutral"' \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
granit_data="$e/data/voicego/engines/granit/data"
grep -qF "data_path = \"$granit_data\"" "$e/config/voicego/engines/granit.toml" || \
  fail "granit data_path was not seeded to $granit_data"
for pack in miron16ct miron16 miron11; do
  check_asset_installed granit "granit-voice-$pack" "$e"
  [ -f "$granit_data/$pack/pack.ini" ] || fail "granit asset $pack pack.ini missing at $granit_data/$pack"
  [ -f "$granit_data/$pack/voice.vgv" ] || fail "granit asset $pack voice.vgv missing at $granit_data/$pack"
done
[ -f "$e/config/voicego/engines.d/granit.toml" ] || fail "granit drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/granit/1.0.1" --engine granit --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
for voice in miron16ct miron16 miron11; do
  sed -i "s/^voice = \".*\"$/voice = \"$voice\"/" "$e/config/voicego/voicego.toml"
  chmod 644 "$e/config/voicego/voicego.toml"
  grep -qF "voice = \"$voice\"" "$e/config/voicego/voicego.toml" || fail "granit default voice $voice not set"
  start_daemon "$e"
  wait_runtime "$e" granit 0 0
  "$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine granit -language ru \
    -voice "$voice" -text "привет" -timeout 30s | tee "$e/ssip-$voice.txt"
  wait_pcm "$e/daemon.log" 0
  stop_daemon
done
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected lumen; then
# --- Lumen: schema-2 bundle + recommended catalog voice packs ---
log "lumen flow"
lumen_packs=""
for pack in yar yar_premium kira kira_premium mila mila_premium; do
  if grep -qF "\"lumen-voice-$pack\"" "$INDEX"; then lumen_packs="$lumen_packs $pack"; fi
done
[ -n "$lumen_packs" ] || fail "smoke catalog has no lumen voice assets"
lumen_default="yar"
case " $lumen_packs " in *" yar_premium "*) lumen_default="yar_premium" ;; esac
e="$W/lumen"
write_env_config "$e" lumen ru "$lumen_default"
set_env_vars "$e"
run_cli plugin info lumen --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "lumen"' "$e/info.json" || grep -qF '"name": "lumen"' "$e/info.json" || fail "lumen info output unexpected"
install_from_catalog "$e" lumen --yes --no-reload
[ -f "$e/config/voicego/engines/lumen.toml" ] || fail "lumen engine config missing"
check_config "$e/config/voicego/engines/lumen.toml" \
  '^[[:space:]]*default_preset[[:space:]]*=[[:space:]]*"neutral"' \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
lumen_data="$e/data/voicego/engines/lumen/data"
grep -qF "data_path = \"$lumen_data\"" "$e/config/voicego/engines/lumen.toml" || \
  fail "lumen data_path was not seeded to $lumen_data"
for pack in $lumen_packs; do
  check_asset_installed lumen "lumen-voice-$pack" "$e"
  [ -f "$lumen_data/$pack/manifest.json" ] || fail "lumen asset $pack manifest.json missing at $lumen_data/$pack"
  [ -f "$lumen_data/$pack/index.bin" ] || fail "lumen asset $pack index.bin missing at $lumen_data/$pack"
  [ -f "$lumen_data/$pack/corpus.pcm" ] || fail "lumen asset $pack corpus.pcm missing at $lumen_data/$pack"
done
[ -f "$e/config/voicego/engines.d/lumen.toml" ] || fail "lumen drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/lumen/1.0.1" --engine lumen --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
for voice in $lumen_packs; do
  sed -i "s/^voice = \".*\"$/voice = \"$voice\"/" "$e/config/voicego/voicego.toml"
  chmod 644 "$e/config/voicego/voicego.toml"
  grep -qF "voice = \"$voice\"" "$e/config/voicego/voicego.toml" || fail "lumen default voice $voice not set"
  start_daemon "$e"
  wait_runtime "$e" lumen 0 0
  "$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine lumen -language ru \
    -voice "$voice" -text "привет" -timeout 120s | tee "$e/ssip-$voice.txt"
  wait_pcm "$e/daemon.log" 0
  stop_daemon
done
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected vesper; then
# --- Vesper: schema-2 bundle + recommended catalog VSPK1 voice packs ---
log "vesper flow"
vesper_packs=""
for pack in mark taya; do
  if grep -qF "\"vesper-voice-$pack\"" "$INDEX"; then vesper_packs="$vesper_packs $pack"; fi
done
[ -n "$vesper_packs" ] || fail "smoke catalog has no vesper voice assets"
e="$W/vesper"
write_env_config "$e" vesper ru mark
set_env_vars "$e"
run_cli plugin info vesper --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "vesper"' "$e/info.json" || grep -qF '"name": "vesper"' "$e/info.json" || fail "vesper info output unexpected"
install_from_catalog "$e" vesper --yes --no-reload
[ -f "$e/config/voicego/engines/vesper.toml" ] || fail "vesper engine config missing"
check_config "$e/config/voicego/engines/vesper.toml" \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
vesper_data="$e/data/voicego/engines/vesper/data"
grep -qF "data_path = \"$vesper_data\"" "$e/config/voicego/engines/vesper.toml" || \
  fail "vesper data_path was not seeded to $vesper_data"
for pack in $vesper_packs; do
  check_asset_installed vesper "vesper-voice-$pack" "$e"
  [ -f "$vesper_data/$pack/${pack}.vspk" ] || fail "vesper asset $pack ${pack}.vspk missing at $vesper_data/$pack"
done
[ -f "$e/config/voicego/engines.d/vesper.toml" ] || fail "vesper drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/vesper/1.0.1" --engine vesper --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
for voice in $vesper_packs; do
  sed -i "s/^voice = \".*\"$/voice = \"$voice\"/" "$e/config/voicego/voicego.toml"
  chmod 644 "$e/config/voicego/voicego.toml"
  grep -qF "voice = \"$voice\"" "$e/config/voicego/voicego.toml" || fail "vesper default voice $voice not set"
  start_daemon "$e"
  wait_runtime "$e" vesper 0 0
  "$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine vesper -language ru \
    -voice "$voice" -text "привет" -timeout 120s | tee "$e/ssip-$voice.txt"
  wait_pcm "$e/daemon.log" 0
  stop_daemon
done
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected zarya; then
# --- Zarya: schema-2 bundle + recommended catalog Sonya voice pack ---
log "zarya flow"
e="$W/zarya"
write_env_config "$e" zarya ru sonya
set_env_vars "$e"
run_cli plugin info zarya --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "zarya"' "$e/info.json" || grep -qF '"name": "zarya"' "$e/info.json" || fail "zarya info output unexpected"
install_from_catalog "$e" zarya --yes --no-reload
[ -f "$e/config/voicego/engines/zarya.toml" ] || fail "zarya engine config missing"
check_config "$e/config/voicego/engines/zarya.toml" \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
zarya_data="$e/data/voicego/engines/zarya/data"
grep -qF "data_path = \"$zarya_data\"" "$e/config/voicego/engines/zarya.toml" || \
  fail "zarya data_path was not seeded to $zarya_data"
check_asset_installed zarya zarya-voice-sonya "$e"
for file in meta.tsv unitdb.dat samples.pcm; do
  [ -f "$zarya_data/sonya/$file" ] || fail "zarya asset sonya $file missing at $zarya_data/sonya"
done
[ -f "$e/config/voicego/engines.d/zarya.toml" ] || fail "zarya drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/zarya/1.0.0" --engine zarya --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
start_daemon "$e"
wait_runtime "$e" zarya 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine zarya -language ru \
  -voice sonya -text "привет" -timeout 120s | tee "$e/ssip-sonya.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected kadet; then
# --- Kadet: schema-2 bundle + recommended catalog Egor voice pack ---
log "kadet flow"
e="$W/kadet"
write_env_config "$e" kadet ru egor
set_env_vars "$e"
run_cli plugin info kadet --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "kadet"' "$e/info.json" || grep -qF '"name": "kadet"' "$e/info.json" || fail "kadet info output unexpected"
install_from_catalog "$e" kadet --yes --no-reload
[ -f "$e/config/voicego/engines/kadet.toml" ] || fail "kadet engine config missing"
check_config "$e/config/voicego/engines/kadet.toml" \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
kadet_data="$e/data/voicego/engines/kadet/data"
grep -qF "data_path = \"$kadet_data\"" "$e/config/voicego/engines/kadet.toml" || \
  fail "kadet data_path was not seeded to $kadet_data"
check_asset_installed kadet kadet-voice-egor "$e"
for file in meta.tsv pack.json units.pcm; do
  [ -f "$kadet_data/egor/$file" ] || fail "kadet asset egor $file missing at $kadet_data/egor"
done
[ -f "$e/config/voicego/engines.d/kadet.toml" ] || fail "kadet drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/kadet/1.0.0" --engine kadet --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
start_daemon "$e"
wait_runtime "$e" kadet 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine kadet -language ru \
  -voice egor -text "привет" -timeout 120s | tee "$e/ssip-egor.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected largo; then
# --- Largo: schema-2 bundle + recommended catalog Lina/Dan voice packs ---
log "largo flow"
e="$W/largo"
write_env_config "$e" largo ru lina
set_env_vars "$e"
run_cli plugin info largo --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "largo"' "$e/info.json" || grep -qF '"name": "largo"' "$e/info.json" || fail "largo info output unexpected"
install_from_catalog "$e" largo --yes --no-reload
[ -f "$e/config/voicego/engines/largo.toml" ] || fail "largo engine config missing"
check_config "$e/config/voicego/engines/largo.toml" \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
largo_data="$e/data/voicego/engines/largo/data"
grep -qF "data_path = \"$largo_data\"" "$e/config/voicego/engines/largo.toml" || \
  fail "largo data_path was not seeded to $largo_data"
for pack in lina dan; do
  check_asset_installed largo "largo-voice-$pack" "$e"
  [ -f "$largo_data/$pack/$pack.lgp" ] || fail "largo asset $pack $pack.lgp missing at $largo_data/$pack"
done
[ -f "$e/config/voicego/engines.d/largo.toml" ] || fail "largo drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/largo/1.0.0" --engine largo --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
for voice in lina dan; do
  sed -i "s/^voice = \".*\"$/voice = \"$voice\"/" "$e/config/voicego/voicego.toml"
  chmod 644 "$e/config/voicego/voicego.toml"
  grep -qF "voice = \"$voice\"" "$e/config/voicego/voicego.toml" || fail "largo default voice $voice not set"
  start_daemon "$e"
  wait_runtime "$e" largo 0 0
  "$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine largo -language ru \
    -voice "$voice" -text "привет" -timeout 120s | tee "$e/ssip-$voice.txt"
  wait_pcm "$e/daemon.log" 0
  stop_daemon
done
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected tremola; then
# --- Tremola: schema-2 bundle + recommended catalog full voice pack ---
log "tremola flow"
e="$W/tremola"
write_env_config "$e" tremola ru diktor
set_env_vars "$e"
run_cli plugin info tremola --index "$INDEX" --trust-key "$TRUST_KEY" --json >"$e/info.json"
grep -qF '"engine": "tremola"' "$e/info.json" || grep -qF '"name": "tremola"' "$e/info.json" || fail "tremola info output unexpected"
install_from_catalog "$e" tremola --yes --no-reload
[ -f "$e/config/voicego/engines/tremola.toml" ] || fail "tremola engine config missing"
check_config "$e/config/voicego/engines/tremola.toml" \
  '^[[:space:]]*default_voice[[:space:]]*=[[:space:]]*"diktor"' \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
tremola_data="$e/data/voicego/engines/tremola/data"
grep -qF "data_path = \"$tremola_data\"" "$e/config/voicego/engines/tremola.toml" || \
  fail "tremola data_path was not seeded to $tremola_data"
check_asset_installed tremola tremola-voice-full "$e"
for file in manifest.json pack.json meta.tsv voice.pcm dicts/ru_stress_dict.tsv dicts/en_front.bin; do
  [ -f "$tremola_data/full/$file" ] || fail "tremola asset full $file missing at $tremola_data/full"
done
[ -f "$e/config/voicego/engines.d/tremola.toml" ] || fail "tremola drop-in missing"
"$scripts/smoke_plugin_bundle.sh" --dir "$e/data/voicego/plugins/tremola/1.0.2" --engine tremola --arch "$arch" --elfcheck "$bin/smoke-elfcheck"
start_daemon "$e"
wait_runtime "$e" tremola 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine tremola -language ru \
  -voice diktor -text "привет" -timeout 120s | tee "$e/ssip-diktor.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected rhvoice; then
# --- RHVoice: recommended Russian language + Irina, seeds, one reload ---
log "rhvoice flow"
e="$W/rhvoice"
write_env_config "$e" newfon ru newfon-male-1
set_env_vars "$e"
install_from_catalog "$e" newfon --yes --no-reload
start_daemon "$e"
wait_runtime "$e" newfon 0 0
sed -i 's/^engine = "newfon"$/engine = "rhvoice"/; s/^language = "ru"$/language = "ru"/; s/^voice = "newfon-male-1"$/voice = "Irina"/' "$e/config/voicego/voicego.toml"
if ! run_cli plugin install rhvoice --index "$INDEX" --trust-key "$TRUST_KEY" --recommended --yes --wait 30s --json >"$e/install.json" 2>"$e/install.err"; then
  sed -n '1,80p' "$e/install.err" >&2 || true
  fail "rhvoice recommended install failed"
fi
check_config "$e/config/voicego/engines/rhvoice.toml" \
  '^[[:space:]]*default_voice[[:space:]]*=[[:space:]]*"Irina"' \
  '^[[:space:]]*default_language[[:space:]]*=[[:space:]]*"ru"' \
  '^[[:space:]]*data_path[[:space:]]*=[[:space:]]*"[^"]+"'
[ -f "$e/config/voicego/engines.d/rhvoice.toml" ] || fail "rhvoice drop-in missing"
check_asset_installed rhvoice rhvoice-lang-ru "$e"
check_asset_installed rhvoice rhvoice-voice-irina "$e"
wait_runtime "$e" rhvoice 1 1
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine rhvoice -language ru \
  -voice Irina -text "привет мир" -timeout 60s | tee "$e/ssip.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected espeak; then
# --- Classic eSpeak: bundle + espeak-data asset + synth ---
log "espeak flow"
e="$W/espeak"
write_env_config "$e" espeak en default
set_env_vars "$e"
install_from_catalog "$e" espeak --recommended --yes --no-reload
check_config "$e/config/voicego/engines/espeak.toml" '^[[:space:]]*voice_data_path[[:space:]]*=[[:space:]]*"[^"]+"'
[ -f "$e/config/voicego/engines.d/espeak.toml" ] || fail "espeak drop-in missing"
check_asset_installed espeak espeak-data "$e"
start_daemon "$e"
wait_runtime "$e" espeak 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine espeak -language en \
  -voice default -text "hello smoke" -timeout 60s | tee "$e/ssip.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected espeak-ng; then
# --- eSpeak NG: bundle + espeak-ng-data asset + synth ---
log "espeak-ng flow"
e="$W/espeak-ng"
write_env_config "$e" espeak-ng en-US "English (America)"
set_env_vars "$e"
install_from_catalog "$e" espeak-ng --recommended --yes --no-reload
check_config "$e/config/voicego/engines/espeak-ng.toml" '^[[:space:]]*voice_data_path[[:space:]]*=[[:space:]]*"[^"]+"'
[ -f "$e/config/voicego/engines.d/espeak-ng.toml" ] || fail "espeak-ng drop-in missing"
check_asset_installed espeak-ng espeak-ng-data "$e"
start_daemon "$e"
wait_runtime "$e" espeak-ng 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine espeak-ng -language en-US \
  -voice "English (America)" -text "hello smoke" -timeout 60s | tee "$e/ssip.txt"
wait_pcm "$e/daemon.log" 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
if engine_selected piper; then
# --- Piper: default Russian recommended model when pinned model archives are mounted ---
if [ -n "$piper_models_dir" ]; then
  log "piper flow"
  e="$W/piper"
  write_env_config "$e" piper ru-RU ru_RU-irina-medium
  set_env_vars "$e"
  install_from_catalog "$e" piper --recommended --yes --no-reload
  # The shipped piper template keeps models_path empty so the plugin probes
  # ~/.local/share/voicego/models, which is also the catalog asset destination.
  check_config "$e/config/voicego/engines/piper.toml" \
    '^[[:space:]]*default_voice[[:space:]]*=[[:space:]]*"ru_RU-irina-medium"' \
    '^[[:space:]]*default_language[[:space:]]*=[[:space:]]*"ru-RU"' \
    '^[[:space:]]*models_path[[:space:]]*=[[:space:]]*""'
  [ -f "$e/config/voicego/engines.d/piper.toml" ] || fail "piper drop-in missing"
  check_asset_installed piper ru_RU-irina-medium "$e"
  start_daemon "$e"
  wait_runtime "$e" piper 0 0
  "$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine piper -language ru-RU \
    -voice ru_RU-irina-medium -text "привет" -timeout 120s | tee "$e/ssip.txt"
  wait_pcm "$e/daemon.log" 0
  stop_daemon
  set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e
else
  log "piper flow skipped: no --piper-models-dir supplied"
fi

fi
if engine_selected piper-streaming; then
# --- piper-streaming: bundle + recommended split model hosted by the catalog ---
log "piper-streaming flow"
e="$W/piper-streaming"
write_env_config "$e" piper-streaming ru-RU ru_RU-irina-medium
set_env_vars "$e"
install_from_catalog "$e" piper-streaming --recommended --yes --no-reload
# The shipped template keeps models_path empty so the plugin probes
# ~/.local/share/voicego/models-streaming, which is also the catalog asset
# destination for the split streaming bundle.
check_config "$e/config/voicego/engines/piper-streaming.toml" \
  '^[[:space:]]*default_voice[[:space:]]*=[[:space:]]*"ru_RU-irina-medium"' \
  '^[[:space:]]*default_language[[:space:]]*=[[:space:]]*"ru-RU"' \
  '^[[:space:]]*models_path[[:space:]]*=[[:space:]]*""'
[ -f "$e/config/voicego/engines.d/piper-streaming.toml" ] || fail "piper-streaming drop-in missing"
check_asset_installed piper-streaming piper-streaming-ru_RU-irina-medium "$e"
start_daemon "$e"
# piper-streaming defaults to eager loading (engine_defaults.load = "eager"):
# the daemon spawns it at boot and it is READY before the first SSIP request.
wait_runtime "$e" piper-streaming 0 0
"$bin/ssip-probe" -sock "$e/runtime/voicego/voicego.sock" -engine piper-streaming -language ru-RU \
  -voice ru_RU-irina-medium -text "привет" -timeout 120s | tee "$e/ssip.txt"
wait_pcm "$e/daemon.log" 0
wait_runtime "$e" piper-streaming 0 0
stop_daemon
set +e; unset HOME XDG_CONFIG_HOME XDG_DATA_HOME XDG_STATE_HOME XDG_CACHE_HOME XDG_RUNTIME_DIR TMPDIR; set -e

fi
cleanup
trap - EXIT INT TERM HUP
stray=""
for p in /proc/[0-9]*; do
  [ -r "$p/exe" ] || continue
  tgt="$(readlink "$p/exe" 2>/dev/null || true)"
  case "$tgt" in
    "$W"/*|"$S"/*|"$cli_dir/"*) stray="$stray ${p##*/}:$tgt" ;;
  esac
done
[ -z "$stray" ] || fail "stray smoke processes:$stray"
echo "SMOKE_OK arch=$arch image=$image_id glibc=$actual_glibc piper=$([ -n "$piper_models_dir" ] && engine_selected piper && echo tested || echo skipped) piper_streaming=$(engine_selected piper-streaming && echo tested || echo skipped)"
