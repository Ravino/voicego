#!/usr/bin/env bash
# Clone, build and check Newfon, then connect it to VoiceGo and Gorca on Linux.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
source_repo=$(cd -- "$here/../.." && pwd)
voicego_rev=c2d0f91b8585a63fbcf72ece12887d65634afc3d
newfon_rev=d3e37c282ae8ce87e7008db9d74a4a252faa19a3
desktop_user=${SUDO_USER:-nayk}
work_dir=
bundle=
build_only=no

usage() {
  echo 'Usage: bash install-newfon.sh [--user USER] [--work-dir DIR] [--bundle DIR] [--build-only]'
  echo 'Keep newfon.patch beside this script. Run as root to install into the system.'
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --user) desktop_user=${2:?Missing --user value}; shift 2 ;;
    --work-dir) work_dir=${2:?Missing --work-dir value}; shift 2 ;;
    --bundle) bundle=$(realpath -- "${2:?Missing --bundle value}"); shift 2 ;;
    --build-only) build_only=yes; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done

if [[ "$here" != "$source_repo/cmd/voicego-engine-newfon" ]]; then
  source_repo=
  [[ -r "$here/newfon.patch" ]] || { echo 'Missing newfon.patch beside the script' >&2; exit 1; }
fi
if [[ "$build_only" == no && "$EUID" != 0 ]]; then
  echo 'Run as root for installation, or pass --build-only.' >&2
  exit 1
fi
tools=(git python3 go localedef locale)
if [[ -z "$bundle" ]]; then tools+=("${CC:-cc}" "${AR:-ar}"); fi
for tool in "${tools[@]}"; do
  command -v "$tool" >/dev/null || { echo "Missing build tool: $tool" >&2; exit 1; }
done
if [[ "$(LC_ALL=ru_RU.KOI8-R locale charmap 2>/dev/null || true)" != KOI8-R ]]; then
  if [[ "$EUID" != 0 ]]; then
    echo 'Generate the Rulex locale as root: localedef -i ru_RU -f KOI8-R ru_RU.KOI8-R' >&2
    exit 1
  fi
  localedef -i ru_RU -f KOI8-R ru_RU.KOI8-R
fi

if [[ -z "$work_dir" ]]; then work_dir=$(mktemp -d /var/tmp/voicego-newfon.XXXXXX); fi
mkdir -p -- "$work_dir"
work_dir=$(realpath -- "$work_dir")
voicego=${source_repo:-$work_dir/voicego}
newfon="$work_dir/newfon"
out=${bundle:-$work_dir/bin}
export GOMAXPROCS=${GOMAXPROCS:-2}

checkout() {
  local repo=$1 url=$2 revision=$3
  if [[ ! -d "$repo/.git" ]]; then
    git clone --no-checkout "$url" "$repo"
    git -C "$repo" checkout --detach "$revision"
  fi
  [[ "$(git -C "$repo" rev-parse HEAD)" == "$revision" ]] || {
    echo "Unexpected Git revision in $repo" >&2
    exit 1
  }
}

if [[ -z "$source_repo" ]]; then
  checkout "$voicego" https://github.com/Ravino/voicego.git "$voicego_rev"
  if ! git -C "$voicego" apply --reverse --check "$here/newfon.patch" 2>/dev/null; then
    git -C "$voicego" apply --check "$here/newfon.patch"
    git -C "$voicego" apply "$here/newfon.patch"
  fi
fi
cd "$voicego"
if [[ -z "$bundle" ]]; then
  checkout "$newfon" https://github.com/nikkov199525/newfon.git "$newfon_rev"
  git -C "$newfon" submodule update --init --depth 1 -- Newfon_core external/rulex external/lmdb
  python3 cmd/voicego-engine-newfon/build.py --newfon "$newfon" --out "$out"
fi
for item in voicego-engine-newfon librulexdb-newfon.so.2 rulex.db; do
  [[ -f "$out/$item" ]] || { echo "Missing bundle file: $out/$item" >&2; exit 1; }
done
go build -o "$work_dir/voicego-plugin" ./cmd/voicego-plugin
example="$voicego/cmd/voicego-engine-newfon/newfon.example.toml"
test_config="$work_dir/test-newfon.toml"
python3 - "$example" "$out/rulex.db" "$test_config" <<'PY'
import json
from pathlib import Path
import sys

example, database, target = map(Path, sys.argv[1:])
text = example.read_text()
text = text.replace('"/usr/local/share/voicego/newfon/rulex.db"', json.dumps(str(database), ensure_ascii=False))
target.write_text(text)
PY
"$work_dir/voicego-plugin" check "$out/voicego-engine-newfon" --config "$test_config"
echo "Checked Linux bundle: $out"
if [[ "$build_only" == yes ]]; then exit 0; fi

entry=$(getent passwd "$desktop_user")
IFS=: read -r _ _ uid gid _ desktop_home _ <<<"$entry"
[[ "$uid" != 0 && -d "$desktop_home" ]] || { echo 'Specify the desktop user with --user.' >&2; exit 1; }
runtime="/run/user/$uid"
socket="$runtime/voicego/voicego.sock"
[[ -S "$runtime/bus" ]] || { echo "Start a desktop session for $desktop_user first." >&2; exit 1; }
as_desktop() {
  runuser -u "$desktop_user" -- env XDG_RUNTIME_DIR="$runtime" DBUS_SESSION_BUS_ADDRESS="unix:path=$runtime/bus" \
    SPEECHD_ADDRESS="unix_socket:$socket" SPEECHD_CMD=/bin/false "$@"
}

voicegod=$(command -v voicegod)
gorca=$(command -v gorca)
conf=/etc/voicego/voicego.toml
profile="$desktop_home/.config/gorca/gorca.toml"
engine_conf=/etc/voicego/engines/newfon.toml
bin_dir=/usr/local/libexec/voicego
data_dir=/usr/local/share/voicego/newfon
backup=$(mktemp -d /var/backups/voicego-newfon.XXXXXX)
changed=()
voicego_restarted=no
gorca_restarted=no
declare -A recorded=()

put_file() {
  local source=$1 target=$2 mode=$3 owner=${4:-root} group=${5:-root} tmp
  if [[ -z "${recorded[$target]+present}" ]]; then
    if [[ -e "$target" || -L "$target" ]]; then cp -a --parents -- "$target" "$backup"; fi
    recorded[$target]=yes
    changed+=("$target")
  fi
  tmp=$(mktemp --tmpdir="$(dirname -- "$target")" .newfon.XXXXXX)
  install -m "$mode" -o "$owner" -g "$group" -- "$source" "$tmp"
  mv -fT -- "$tmp" "$target"
}

rollback() {
  local rc=$? target tmp i
  if [[ "$rc" == 0 ]]; then return; fi
  set +e
  for ((i=${#changed[@]}-1; i>=0; i--)); do
    target=${changed[i]}
    if [[ -e "$backup$target" || -L "$backup$target" ]]; then
      tmp=$(mktemp --tmpdir="$(dirname -- "$target")" .newfon.rollback.XXXXXX)
      cp -a --remove-destination -- "$backup$target" "$tmp"
      mv -fT -- "$tmp" "$target"
    else
      rm -f -- "$target"
    fi
  done
  as_desktop systemctl --user daemon-reload
  if [[ "$voicego_restarted" == yes ]]; then as_desktop systemctl --user restart voicegod.service; fi
  if [[ "$gorca_restarted" == yes ]]; then as_desktop systemctl --user restart gorca.service; fi
  echo "Installation failed. Restored the changed files from $backup." >&2
}
trap rollback EXIT

install -d -m 0755 "$bin_dir" "$data_dir" "${engine_conf%/*}"
as_desktop install -d -m 0700 "${profile%/*}"
put_file "$out/librulexdb-newfon.so.2" "$bin_dir/librulexdb-newfon.so.2" 0644
put_file "$out/voicego-engine-newfon" "$bin_dir/voicego-engine-newfon" 0755
put_file "$out/rulex.db" "$data_dir/rulex.db" 0644
for license in "$out/"*-LICENSE.txt; do put_file "$license" "$data_dir/${license##*/}" 0644; done
if [[ ! -e "$engine_conf" ]]; then put_file "$example" "$engine_conf" 0644; fi

python3 - "$conf" "$engine_conf" "$profile" "$work_dir" <<'PY'
import json
from pathlib import Path
import re
import sys
import tomllib


def update_table(table, fields):
    missing = []
    for key, value in fields.items():
        line = f'{key} = {value}'
        table, count = re.subn(rf'(?m)^\s*{re.escape(key)}\s*=.*$', line, table)
        if not count:
            missing.append(line)
    return table.rstrip() + '\n' + ''.join(line + '\n' for line in missing) + '\n'


conf, engine_conf, profile, work = map(Path, sys.argv[1:])
original = conf.read_text()
database = tomllib.loads(original)
engine_name = 'newfon'
engines = database['engines'].get('engine', [])
entry = next((item for item in engines if item['name'] == engine_name), None)
fields = {'enabled': 'true', 'config': json.dumps(str(engine_conf))}
if entry is None:
    updated = original.rstrip() + '\n\n' + update_table(
        '[[engines.engine]]\nname = "newfon"\nload = "eager"\nvalidate = "strict"\n', fields,
    )
else:
    if entry.get('config'):
        fields.pop('config')
    header = re.compile(r'(?m)^[ \t]*\[\[engines\.engine\]\][^\n]*\n')
    sections = list(header.finditer(original))
    if len(sections) != len(engines):
        raise SystemExit('Cannot safely locate existing VoiceGo engine tables')
    start = sections[engines.index(entry)].start()
    header_end = sections[engines.index(entry)].end()
    rest = re.search(r'(?m)^[ \t]*\[', original[header_end:])
    end = len(original) if rest is None else header_end + rest.start()
    updated = original[:start] + update_table(original[start:end], fields) + original[end:]
result = tomllib.loads(updated)
assert result.get('defaults') == database.get('defaults')
assert next(item for item in result['engines']['engine'] if item['name'] == engine_name)['enabled']
(work / 'voicego.toml').write_text(updated)

original = profile.read_text() if profile.exists() else ''
fields = {
    'backend': '"voicego"', 'language': '"ru"',
    'output_module': '"newfon"', 'voice': '"newfon-male-1"',
}
section = re.search(r'(?m)^[ \t]*\[speech\][^\n]*(?:\n|$)', original)
if section is None:
    updated = original.rstrip() + '\n\n' + update_table('[speech]\n', fields)
else:
    rest = re.search(r'(?m)^[ \t]*\[', original[section.end():])
    end = len(original) if rest is None else section.end() + rest.start()
    updated = original[:section.start()] + update_table(original[section.start():end], fields) + original[end:]
result = tomllib.loads(updated)
assert result['speech']['output_module'] == engine_name
(work / 'gorca.toml').write_text(updated)
PY

# Keep the candidate in /etc/voicego so relative includes have the usual base.
candidate=$(mktemp --tmpdir="${conf%/*}" .voicego.newfon.XXXXXX)
install -m 0644 "$work_dir/voicego.toml" "$candidate"
if ! as_desktop "$voicegod" -lint -config "$candidate" >"$work_dir/voicego-lint.log" 2>&1; then
  tail -40 "$work_dir/voicego-lint.log" >&2
  rm -f -- "$candidate"
  exit 1
fi
put_file "$candidate" "$conf" 0644
rm -f -- "$candidate"
put_file "$work_dir/gorca.toml" "$profile" 0600 "$uid" "$gid"
as_desktop "$gorca" config check

if ! as_desktop systemctl --user show --value -p ExecStart gorca.service | grep -F "$socket" >/dev/null; then
  drop_in="$desktop_home/.config/systemd/user/gorca.service.d/20-voicego.conf"
  as_desktop install -d "${drop_in%/*}"
  cat >"$work_dir/gorca-voicego.conf" <<EOF
[Unit]
Wants=voicegod.service
After=voicegod.service

[Service]
ExecStart=
ExecStart=$gorca --speech=voicego --impersonate-orca --voicego-socket=%t/voicego/voicego.sock
EOF
  put_file "$work_dir/gorca-voicego.conf" "$drop_in" 0644 "$uid" "$gid"
fi
as_desktop systemctl --user daemon-reload
voicego_restarted=yes
as_desktop systemctl --user restart voicegod.service
as_desktop systemctl --user is-active voicegod.service
as_desktop spd-say -o newfon -l ru -L | grep -F newfon-male-1
as_desktop timeout 25 spd-say -o newfon -l ru -y newfon-male-1 -w 'Проверка Ньюфона и словаря ударений. Молоко и корова.'
if as_desktop systemctl --user is-active --quiet gorca.service; then
  gorca_restarted=yes
  as_desktop systemctl --user restart gorca.service
fi
echo "Newfon and Rulex are installed. Config backup: $backup"
