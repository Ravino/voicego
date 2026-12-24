#!/usr/bin/env bash
# Per-user installer for the optional voicego Newfon engine plugin.
#
# Installs the plugin, Rulex dictionary and generated engine config into XDG
# per-user paths, appends one engine stanza to the user's voicego.toml (with
# backup and rollback), and never overwrites existing user configuration. It
# requires no root privileges, makes no network requests in bundle mode, and
# never starts, stops or reloads services or plays audio.
set -Eeuo pipefail
umask 022

PROG=${0##*/}
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)

bundle_opt=
voicego_repo_opt=
newfon_source_opt=
build_only=no
work_dir_opt=
voicego_plugin_opt=
voicegod_opt=
from_config_opt=
configure_gorca=no
use_rulex=true
dry_run=no
out_opt=

usage() {
  cat <<'EOF'
Usage: install-linux.sh [OPTIONS]

Install the optional Newfon speech engine for the current user (no root).

Source:
  --bundle DIR           Install a prebuilt bundle (verified against manifest.json).
  --voicego-repo DIR     VoiceGo checkout for a source build (auto-detected from
                         the script location when omitted).
  --newfon-source DIR    Pinned Newfon source tree passed to build.py as --newfon
                         (source-build mode; otherwise build.py clones pinned pins).
  --build-only           Build the bundle (source-build mode) and exit; install nothing.
  --out DIR              Bundle output directory for --build-only
                         (default: <repo>/build/newfon-bundle).
  --work-dir DIR         Working directory for source builds
                         (default: mkdtemp under $XDG_CACHE_HOME/voicego or repo build/).

Configuration/validation:
  --from-config PATH     Seed user config when no user voicego.toml exists
                         (default seed: readable /etc/voicego/voicego.toml).
  --configure-gorca      Also fill missing [speech] output_module/voice keys in
                         $XDG_CONFIG_HOME/gorca/gorca.toml (opt-in).
  --no-rulex             Generate engine config with use_rulex = false.
  --voicegod PATH        voicegod binary used only for `-lint` (auto-detected).
  --voicego-plugin PATH  voicego-plugin binary used only for `check` (auto-detected).

Other:
  --dry-run              Verify inputs and print planned actions; write nothing and
                         run no validation/build binaries.
  -h, --help             Show this help and exit.

Paths are per-user XDG paths under HOME. Existing engine configs and any existing
newfon engine stanza are left untouched; changes are backed up and rolled back on
failure. Services are never started or restarted, and no audio is played.
EOF
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

usage_error() {
  printf 'error: %s\n' "$*" >&2
  printf 'Try %s --help.\n' "$PROG" >&2
  exit 2
}

warn() {
  printf 'warning: %s\n' "$*" >&2
}

info() {
  printf '%s\n' "$*"
}

require_value() {
  local opt=$1
  if [[ $# -lt 2 || -z ${2:-} ]]; then
    usage_error "$opt requires a value"
  fi
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case $1 in
      -h|--help)
        usage
        exit 0
        ;;
      --bundle)
        require_value "$@"
        bundle_opt=$2
        shift 2
        ;;
      --bundle=*)
        bundle_opt=${1#*=}
        [[ -n $bundle_opt ]] || usage_error "--bundle requires a value"
        shift
        ;;
      --voicego-repo)
        require_value "$@"
        voicego_repo_opt=$2
        shift 2
        ;;
      --voicego-repo=*)
        voicego_repo_opt=${1#*=}
        [[ -n $voicego_repo_opt ]] || usage_error "--voicego-repo requires a value"
        shift
        ;;
      --newfon-source)
        require_value "$@"
        newfon_source_opt=$2
        shift 2
        ;;
      --newfon-source=*)
        newfon_source_opt=${1#*=}
        [[ -n $newfon_source_opt ]] || usage_error "--newfon-source requires a value"
        shift
        ;;
      --build-only)
        build_only=yes
        shift
        ;;
      --work-dir)
        require_value "$@"
        work_dir_opt=$2
        shift 2
        ;;
      --work-dir=*)
        work_dir_opt=${1#*=}
        [[ -n $work_dir_opt ]] || usage_error "--work-dir requires a value"
        shift
        ;;
      --out)
        require_value "$@"
        out_opt=$2
        shift 2
        ;;
      --out=*)
        out_opt=${1#*=}
        [[ -n $out_opt ]] || usage_error "--out requires a value"
        shift
        ;;
      --voicegod)
        require_value "$@"
        voicegod_opt=$2
        shift 2
        ;;
      --voicegod=*)
        voicegod_opt=${1#*=}
        [[ -n $voicegod_opt ]] || usage_error "--voicegod requires a value"
        shift
        ;;
      --voicego-plugin)
        require_value "$@"
        voicego_plugin_opt=$2
        shift 2
        ;;
      --voicego-plugin=*)
        voicego_plugin_opt=${1#*=}
        [[ -n $voicego_plugin_opt ]] || usage_error "--voicego-plugin requires a value"
        shift
        ;;
      --from-config)
        require_value "$@"
        from_config_opt=$2
        shift 2
        ;;
      --from-config=*)
        from_config_opt=${1#*=}
        [[ -n $from_config_opt ]] || usage_error "--from-config requires a value"
        shift
        ;;
      --configure-gorca)
        configure_gorca=yes
        shift
        ;;
      --no-rulex)
        use_rulex=false
        shift
        ;;
      --dry-run)
        dry_run=yes
        shift
        ;;
      --)
        shift
        if [[ $# -gt 0 ]]; then
          usage_error "unexpected argument: $1"
        fi
        ;;
      -*)
        usage_error "unknown option: $1"
        ;;
      *)
        usage_error "unexpected argument: $1"
        ;;
    esac
  done
}

path_abs() {
  local p=$1
  case $p in
    /*) printf '%s\n' "$p" ;;
    *) printf '%s/%s\n' "$PWD" "$p" ;;
  esac
}

normalize_abs_path() {
  local val=$1 rest part result=
  local -a parts=()
  case $val in
    /*) ;;
    *) return 1 ;;
  esac
  rest=${val#/}
  while [[ -n $rest ]]; do
    if [[ $rest == */* ]]; then
      part=${rest%%/*}
      rest=${rest#*/}
    else
      part=$rest
      rest=
    fi
    case $part in
      ''|.) ;;
      ..) return 1 ;;
      *) parts+=("$part") ;;
    esac
  done
  ((${#parts[@]} > 0)) || return 1
  for part in "${parts[@]}"; do
    result+="/$part"
  done
  printf '%s\n' "$result"
}

xdg_dir() {
  local var=$1 fallback=$2 val normalized
  val=${!var:-}
  if [[ -n $val ]]; then
    if normalized=$(normalize_abs_path "$val"); then
      printf '%s\n' "$normalized"
      return 0
    fi
    warn "ignoring non-absolute or root $var=$val; using \$HOME/$fallback"
  fi
  printf '%s/%s\n' "$HOME" "$fallback"
}

check_core_tools() {
  local tool
  for tool in chmod cp date dirname find grep id install mkdir mktemp mv rm sha256sum sort stat tail timeout; do
    command -v "$tool" >/dev/null 2>&1 || die "missing required tool: $tool"
  done
  command -v python3 >/dev/null 2>&1 || die "python3 >= 3.11 is required"
  if ! python3 - <<'PY'
import sys
try:
    import tomllib  # noqa: F401
except Exception:
    raise SystemExit(1)
if sys.version_info < (3, 11):
    raise SystemExit(1)
PY
  then
    die "python3 >= 3.11 with tomllib is required"
  fi
}

path_parent_dir() {
  local path=$1
  dirname -- "$path"
}

check_ancestor_dir() {
  local path=$1 cur
  cur=$(dirname -- "$path")
  while [[ ! -e $cur && ! -L $cur ]]; do
    if [[ $cur == / || $cur == . ]]; then
      break
    fi
    cur=$(dirname -- "$cur")
  done
  if [[ ! -d $cur ]]; then
    die "path component is not a directory: $cur"
  fi
}

check_not_directory() {
  if [[ -d $1 ]]; then
    die "target path is a directory: $1"
  fi
}

verify_bundle() {
  local dir=$1
  python3 - "$dir" <<'PY'
import hashlib
import json
import os
import stat
import sys
from pathlib import Path, PurePosixPath


MANIFEST_SCHEMA_VERSION = 1


def fail(msg):
    print(f"error: bundle verification: {msg}", file=sys.stderr)
    raise SystemExit(1)


def parse_mode(value, rel):
    if isinstance(value, bool):
        fail(f"invalid manifest mode for {rel}: {value!r}")
    if isinstance(value, int):
        return value & 0o777
    if isinstance(value, str):
        text = value.strip()
        if text.lower().startswith("0o"):
            text = text[2:]
        try:
            return int(text, 8) & 0o777
        except ValueError:
            fail(f"invalid manifest mode for {rel}: {value!r}")
    fail(f"invalid manifest mode for {rel}: {value!r}")


def norm_rel(value):
    if not isinstance(value, str) or not value:
        fail("invalid manifest file path: must be a non-empty string")
    pure = PurePosixPath(value)
    if pure.is_absolute() or ".." in pure.parts or not pure.parts:
        fail(f"unsafe path in manifest: {value!r}")
    if value.startswith("./") or "/./" in value or value.endswith("/."):
        fail(f"non-canonical path in manifest: {value!r}")
    result = str(pure)
    if result == "manifest.json":
        fail("manifest.json must not list itself")
    return result


root = Path(sys.argv[1])
try:
    root_st = root.lstat()
except OSError as exc:
    fail(f"cannot stat bundle directory: {exc}")
if stat.S_ISLNK(root_st.st_mode) or not stat.S_ISDIR(root_st.st_mode):
    fail("bundle is not a directory")
root_mode = stat.S_IMODE(root_st.st_mode)
if root_mode & 0o022:
    fail(f"bundle directory is group/world writable: {root_mode:04o}")

manifest_path = root / "manifest.json"
if manifest_path.is_symlink() or not manifest_path.is_file():
    fail("missing manifest.json")
manifest_mode = stat.S_IMODE(manifest_path.stat().st_mode)
if manifest_mode != 0o644:
    fail(f"manifest.json mode must be 0644, found {manifest_mode:04o}")
try:
    raw = manifest_path.read_bytes()
except OSError as exc:
    fail(f"cannot read manifest.json: {exc}")
if len(raw) < 16:
    fail("manifest.json is too short")
try:
    manifest = json.loads(raw.decode("utf-8"))
except (UnicodeDecodeError, json.JSONDecodeError) as exc:
    fail(f"invalid manifest.json: {exc}")
if not isinstance(manifest, dict):
    fail("manifest.json must be a JSON object")
if manifest.get("schema_version") != MANIFEST_SCHEMA_VERSION:
    fail(f"unexpected manifest schema_version: {manifest.get('schema_version')!r}")

files_raw = manifest.get("files")
entries = {}
if not isinstance(files_raw, dict):
    fail("manifest.json must contain a files mapping")
for rel_raw, meta in files_raw.items():
    rel = norm_rel(rel_raw)
    if not isinstance(meta, dict):
        fail(f"manifest entry for {rel} must be an object")
    digest = meta.get("sha256")
    if not isinstance(digest, str) or len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
        fail(f"invalid sha256 for {rel} in manifest")
    if "mode" not in meta:
        fail(f"manifest entry for {rel} is missing mode")
    entries[rel] = (digest, parse_mode(meta["mode"], rel))

required = (
    "voicego-engine-newfon",
    "lib/librulexdb-newfon.so.2",
    "rulex.db",
    "newfon.example.toml",
)
for req in required:
    if req not in entries:
        fail(f"required bundle file missing from manifest: {req}")

for rel, (want_hash, want_mode) in entries.items():
    candidate = root / rel
    cur = root
    for part in PurePosixPath(rel).parts:
        cur = cur / part
        if cur.is_symlink():
            fail(f"symlink not allowed in bundle: {rel}")
    if not candidate.exists():
        fail(f"missing file listed in manifest.json: {rel}")
    st = candidate.stat()
    if not stat.S_ISREG(st.st_mode):
        fail(f"not a regular file: {rel}")
    actual_mode = stat.S_IMODE(st.st_mode)
    if actual_mode & 0o022:
        fail(f"{rel} is group/world writable (mode {actual_mode:04o})")
    if actual_mode != want_mode:
        fail(f"mode mismatch for {rel}: manifest {want_mode:04o}, file {actual_mode:04o}")
    if st.st_size == 0 and rel in required:
        fail(f"required bundle file is empty: {rel}")
    digest = hashlib.sha256()
    try:
        with candidate.open("rb") as fh:
            for chunk in iter(lambda: fh.read(1024 * 1024), b""):
                digest.update(chunk)
    except OSError as exc:
        fail(f"cannot read {rel}: {exc}")
    if digest.hexdigest().lower() != want_hash:
        fail(f"sha256 mismatch for {rel}")

if not (entries["voicego-engine-newfon"][1] & 0o111):
    fail("voicego-engine-newfon must be executable")

for dirpath, dirnames, filenames in os.walk(root, topdown=True, followlinks=False):
    for name in list(dirnames):
        p = Path(dirpath) / name
        if p.is_symlink():
            fail(f"symlink not allowed in bundle: {p.relative_to(root).as_posix()}")
        mode = stat.S_IMODE(p.stat().st_mode)
        if mode & 0o022:
            fail(
                f"bundle directory is group/world writable: "
                f"{p.relative_to(root).as_posix()} ({mode:04o})"
            )
    for name in filenames:
        p = Path(dirpath) / name
        rel = p.relative_to(root).as_posix()
        if p.is_symlink():
            fail(f"symlink not allowed in bundle: {rel}")
        st = os.lstat(p)
        if not stat.S_ISREG(st.st_mode):
            fail(f"non-regular file in bundle: {rel}")
        if rel == "manifest.json":
            continue
        if rel not in entries:
            fail(f"file not listed in manifest.json: {rel}")

licenses = [p for p in root.iterdir() if p.name.endswith("-LICENSE.txt")]
if not licenses:
    fail("bundle contains no *-LICENSE.txt license files")
for lic in licenses:
    if lic.is_symlink() or not lic.is_file():
        fail(f"license entry is not a regular file: {lic.name}")
    lic_rel = lic.relative_to(root).as_posix()
    if lic_rel not in entries:
        fail(f"license file not listed in manifest.json: {lic.name}")
    if lic.stat().st_size == 0:
        fail(f"license file is empty: {lic.name}")
PY
}

inspect_root_config() {
  local root_conf=$1 seed_path=$2
  python3 - "$root_conf" "$seed_path" <<'PY'
import sys
import tomllib
from pathlib import Path

root = Path(sys.argv[1])
seed_arg = sys.argv[2]


def parse(path, what):
    try:
        raw = path.read_bytes()
    except OSError as exc:
        raise SystemExit(f"error: cannot read {what} {path}: {exc}")
    try:
        doc = tomllib.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
        raise SystemExit(f"error: invalid TOML in {what} {path}: {exc}")
    if not isinstance(doc, dict):
        raise SystemExit(f"error: invalid TOML document in {what} {path}")
    return doc


def has_newfon(doc):
    engines = doc.get("engines")
    if not isinstance(engines, dict):
        return False
    entries = engines.get("engine")
    if not isinstance(entries, list):
        return False
    return any(isinstance(item, dict) and item.get("name") == "newfon" for item in entries)


if root.exists() or root.is_symlink():
    if root.is_dir():
        raise SystemExit(f"error: root config path is a directory: {root}")
    doc = parse(root, "root config")
    print("existing_newfon" if has_newfon(doc) else "append")
elif not seed_arg:
    print("no_seed")
else:
    seed = Path(seed_arg)
    if not seed.is_file():
        raise SystemExit(f"error: seed config not found or not a regular file: {seed}")
    doc = parse(seed, "seed config")
    print("seed_newfon" if has_newfon(doc) else "seed_append")
PY
}

write_root_candidate() {
  local source_path=$1 engine_conf=$2 out_path=$3
  python3 - "$source_path" "$engine_conf" "$out_path" <<'PY'
import json
import sys
import tomllib
from pathlib import Path

source_path, engine_conf, out_path = sys.argv[1:4]
source = Path(source_path)
engine_conf = Path(engine_conf)
out = Path(out_path)
try:
    original = source.read_bytes()
except OSError as exc:
    raise SystemExit(f"error: cannot read config seed/source {source}: {exc}")
try:
    doc = tomllib.loads(original.decode("utf-8"))
except (UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
    raise SystemExit(f"error: invalid TOML in {source}: {exc}")
if not isinstance(doc, dict):
    raise SystemExit(f"error: invalid TOML document in {source}")


def newfon_entries(document):
    engines = document.get("engines")
    if not isinstance(engines, dict):
        return []
    entries = engines.get("engine")
    if not isinstance(entries, list):
        return []
    return [item for item in entries if isinstance(item, dict) and item.get("name") == "newfon"]


before = newfon_entries(doc)
if before:
    candidate = original
else:
    stanza = (
        "# Added by voicego-engine-newfon install-linux.sh\n"
        "[[engines.engine]]\n"
        'name = "newfon"\n'
        "enabled = true\n"
        'load = "eager"\n'
        'validate = "strict"\n'
        f"config = {json.dumps(str(engine_conf), ensure_ascii=False)}\n"
    ).encode("utf-8")
    sep = b""
    if original:
        if not original.endswith(b"\n"):
            sep += b"\n"
        sep += b"\n"
    candidate = original + sep + stanza

try:
    updated = tomllib.loads(candidate.decode("utf-8"))
except (UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
    raise SystemExit(f"error: generated root config is not valid TOML: {exc}")
if not isinstance(updated, dict):
    raise SystemExit("error: generated root config is not a TOML document")
after = newfon_entries(updated)
if not after:
    raise SystemExit("error: generated root config has no newfon engine entry")
if not before:
    if len(after) != 1:
        raise SystemExit("error: generated root config has duplicate newfon engine entries")
    item = after[0]
    expected = {
        "name": "newfon",
        "enabled": True,
        "load": "eager",
        "validate": "strict",
        "config": str(engine_conf),
    }
    for key, value in expected.items():
        if item.get(key) != value:
            raise SystemExit(f"error: generated newfon stanza has wrong {key}: {item.get(key)!r}")
elif candidate != original:
    raise SystemExit("error: existing newfon config was modified unexpectedly")
try:
    out.write_bytes(candidate)
except OSError as exc:
    raise SystemExit(f"error: cannot write candidate root config {out}: {exc}")
PY
}

engine_config_tool() {
  local mode=$1 example=$2 existing_conf=$3 db_path=$4 use_value=$5 out_path=${6:-}
  python3 - "$mode" "$example" "$existing_conf" "$db_path" "$use_value" "$out_path" <<'PY'
import json
import re
import sys
import tomllib
from pathlib import Path

mode, example_arg, existing_arg, db_arg, use_arg, out_arg = sys.argv[1:7]
example = Path(example_arg)
existing = Path(existing_arg)
db_path = Path(db_arg)
use_rulex = use_arg == "true"

try:
    original_text = example.read_text(encoding="utf-8")
except OSError as exc:
    raise SystemExit(f"error: cannot read example config {example}: {exc}")
try:
    original_doc = tomllib.loads(original_text)
except tomllib.TOMLDecodeError as exc:
    raise SystemExit(f"error: invalid TOML in example config {example}: {exc}")
if not isinstance(original_doc, dict):
    raise SystemExit(f"error: invalid TOML document in {example}")

desired = {
    "sample_rate": "10000",
    "use_rulex": "true" if use_rulex else "false",
    "rulex_dictionary": json.dumps(str(db_path), ensure_ascii=False),
}
order = ("sample_rate", "use_rulex", "rulex_dictionary")
legacy = {"interpolation_multiplier", "interpolation_algorithm"}


def transform(text):
    lines = text.splitlines(keepends=True)
    out = []
    seen = set()
    in_table = False

    def append_missing():
        if out and not out[-1].endswith(("\n", "\r")):
            out.append("\n")
        for name in order:
            if name not in seen:
                out.append(f"{name} = {desired[name]}\n")
                seen.add(name)

    for line in lines:
        stripped = line.lstrip()
        if not in_table and stripped.startswith("["):
            in_table = True
            append_missing()
        if not in_table:
            match = re.match(r"^[ \t]*([A-Za-z0-9_-]+)[ \t]*=", line)
            if match:
                key = match.group(1)
                if key in legacy:
                    continue
                if key in desired:
                    ending = "\r\n" if line.endswith("\r\n") else "\n"
                    out.append(f"{key} = {desired[key]}{ending}")
                    seen.add(key)
                    continue
        out.append(line)
    if not in_table:
        append_missing()
    return "".join(out)


try:
    candidate_text = transform(original_text)
    candidate_doc = tomllib.loads(candidate_text)
except tomllib.TOMLDecodeError as exc:
    raise SystemExit(f"error: generated engine config is not valid TOML: {exc}")
if not isinstance(candidate_doc, dict):
    raise SystemExit("error: generated engine config is not a TOML document")
if candidate_doc.get("sample_rate") != 10000:
    raise SystemExit("error: generated engine config has wrong sample_rate")
if candidate_doc.get("use_rulex") is not use_rulex:
    raise SystemExit("error: generated engine config has wrong use_rulex")
if candidate_doc.get("rulex_dictionary") != str(db_path):
    raise SystemExit("error: generated engine config has wrong rulex_dictionary")
for key in legacy:
    if key in candidate_doc:
        raise SystemExit(f"error: generated engine config still contains legacy key {key}")

if mode == "check":
    voice = candidate_doc.get("default_voice")
    if existing.is_file():
        try:
            existing_doc = tomllib.loads(existing.read_text(encoding="utf-8"))
        except (OSError, UnicodeDecodeError, tomllib.TOMLDecodeError):
            existing_doc = None
        if isinstance(existing_doc, dict) and isinstance(existing_doc.get("default_voice"), str) and existing_doc["default_voice"]:
            voice = existing_doc["default_voice"]
    if not isinstance(voice, str) or not voice:
        voice = "newfon-male-1"
    if "\n" in voice or "\r" in voice:
        raise SystemExit("error: default_voice must be a single-line string")
    print(voice)
elif mode == "write":
    out = Path(out_arg)
    try:
        out.write_bytes(candidate_text.encode("utf-8"))
    except OSError as exc:
        raise SystemExit(f"error: cannot write engine config candidate {out}: {exc}")
else:
    raise SystemExit(f"internal error: unknown mode {mode}")
PY
}

gorca_config_tool() {
  local mode=$1 gorca_path=$2 default_voice=$3 out_path=${4:-}
  python3 - "$mode" "$gorca_path" "$default_voice" "$out_path" <<'PY'
import json
import re
import sys
import tomllib
from pathlib import Path

mode, gorca_arg, voice, out_arg = sys.argv[1:5]
path = Path(gorca_arg)


def fail(msg):
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(1)


if path.is_dir():
    fail(f"gorca config path is a directory: {path}")
try:
    text = path.read_text(encoding="utf-8")
except (OSError, UnicodeDecodeError) as exc:
    fail(f"cannot read gorca config {path}: {exc}")
try:
    doc = tomllib.loads(text)
except tomllib.TOMLDecodeError as exc:
    fail(f"invalid TOML in gorca config {path}: {exc}")
if not isinstance(doc, dict):
    fail(f"invalid TOML document in gorca config {path}")
speech = doc.get("speech", {})
if speech is None:
    speech = {}
if not isinstance(speech, dict):
    fail("gorca [speech] is not a table")

missing = []
if "output_module" not in speech:
    missing.append(("output_module", "newfon"))
if "voice" not in speech:
    missing.append(("voice", voice))

if not missing:
    if mode == "write":
        try:
            Path(out_arg).write_text(text, encoding="utf-8")
        except OSError as exc:
            fail(f"cannot write gorca candidate {out_arg}: {exc}")
    print("unchanged")
    raise SystemExit(0)

rendered = [f"{key} = {json.dumps(value, ensure_ascii=False)}\n" for key, value in missing]
lines = text.splitlines(keepends=True)
header_re = re.compile(r"^[ \t]*\[[ \t]*speech[ \t]*\][ \t]*(?:#.*)?(?:\r?\n)?$")
header_idx = None
for idx, line in enumerate(lines):
    if header_re.match(line):
        header_idx = idx
        break

if header_idx is not None:
    end = len(lines)
    for j in range(header_idx + 1, len(lines)):
        if re.match(r"^[ \t]*\[", lines[j]):
            end = j
            break
    prefix = ""
    if end > 0 and not lines[end - 1].endswith(("\n", "\r")):
        prefix = "\n"
    candidate = "".join(lines[:end]) + prefix + "".join(rendered) + "".join(lines[end:])
else:
    if "speech" in doc:
        fail("existing gorca [speech] table uses an inline/dotted layout; edit it manually")
    separator = ""
    if text:
        separator = "" if text.endswith("\n") else "\n"
        separator += "\n"
    candidate = text + separator + "[speech]\n" + "".join(rendered)

try:
    updated = tomllib.loads(candidate)
except tomllib.TOMLDecodeError as exc:
    fail(f"generated gorca config is not valid TOML: {exc}")
if not isinstance(updated, dict):
    fail("generated gorca config is not a TOML document")
for key, value in doc.items():
    if key == "speech":
        continue
    if key not in updated or updated[key] != value:
        fail(f"gorca merge changed unrelated section {key}")
for key in updated:
    if key not in doc and key != "speech":
        fail(f"gorca merge added unexpected section {key}")
updated_speech = updated.get("speech")
if not isinstance(updated_speech, dict):
    fail("generated gorca config has no [speech] table")
for key, value in speech.items():
    if key not in updated_speech or updated_speech[key] != value:
        fail(f"gorca merge changed existing speech key {key}")
for key, value in missing:
    if updated_speech.get(key) != value:
        fail(f"gorca merge did not set speech.{key}")

if mode == "write":
    try:
        Path(out_arg).write_text(candidate, encoding="utf-8")
    except OSError as exc:
        fail(f"cannot write gorca candidate {out_arg}: {exc}")
elif mode != "check":
    fail(f"internal error: unknown mode {mode}")
print("update")
PY
}

check_plugin_permissions() {
  local plugin_dir=$1
  python3 - "$plugin_dir" <<'PY'
import os
import shlex
import stat
import sys

plugin_dir = sys.argv[1]


def fail(msg):
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(1)


if not os.path.lexists(plugin_dir):
    raise SystemExit(0)
if not os.path.exists(plugin_dir):
    fail(f"plugin directory is a broken symlink: {plugin_dir}")
if not os.path.isdir(plugin_dir):
    fail(f"plugin directory exists but is not a directory: {plugin_dir}")
resolved = os.path.realpath(plugin_dir)
mode = stat.S_IMODE(os.stat(resolved).st_mode)
if mode & 0o022:
    fail(
        f"plugin directory {resolved} is group/world-writable (mode {mode:04o}); "
        f"fix with: chmod go-w {shlex.quote(resolved)}"
    )
PY
}

print_locale_remediation() {
  cat >&2 <<EOF
Per-user remediation (no root required; needs locale source data present):
  mkdir -p "$data_dir/locale"
  localedef --no-archive -i ru_RU -f KOI8-R "$data_dir/locale/ru_RU.KOI8-R"
The Newfon plugin resolves a locale beside rulex.db automatically.
EOF
}

locale_dir_usable() {
  local dir=$1 found
  [[ -d $dir && ! -L $dir ]] || return 1
  found=$(find "$dir" -type f -print -quit 2>/dev/null || true)
  [[ -n $found ]]
}

check_system_locale() {
  local charmap
  if command -v locale >/dev/null 2>&1; then
    charmap=$(LC_ALL=ru_RU.KOI8-R locale charmap 2>/dev/null || true)
    if [[ $charmap == KOI8-R ]]; then
      info "system locale ru_RU.KOI8-R is available"
      return 0
    fi
    warn "system locale ru_RU.KOI8-R is not available"
  else
    warn "locale tool not found; cannot verify the system ru_RU.KOI8-R locale"
  fi
  print_locale_remediation
}

resolve_source_repo() {
  local candidate=
  if [[ -n $voicego_repo_opt ]]; then
    candidate=$voicego_repo_opt
  elif [[ -d $SCRIPT_DIR/../.. ]]; then
    candidate=$(cd -- "$SCRIPT_DIR/../.." 2>/dev/null && pwd) || candidate=
  fi
  [[ -n $candidate && -d $candidate ]] || die "cannot locate voicego checkout; pass --voicego-repo DIR or use --bundle DIR"
  repo_root=$(cd -- "$candidate" && pwd)
  [[ -f $repo_root/go.mod ]] || die "not a voicego checkout (missing go.mod): $repo_root"
  if ! grep -Eq '^[[:space:]]*module[[:space:]]+voicego[[:space:]]*$' "$repo_root/go.mod"; then
    die "not a voicego checkout (go.mod module is not voicego): $repo_root"
  fi
  [[ -f $repo_root/cmd/voicego-engine-newfon/build.py ]] || die "missing cmd/voicego-engine-newfon/build.py in $repo_root"
}

check_source_tools() {
  local tool
  for tool in git go "${CC:-cc}" "${AR:-ar}"; do
    command -v "$tool" >/dev/null 2>&1 || die "missing required build tool: $tool"
  done
}

resolve_validation_binary() {
  local opt=$1 value=$2 abs=
  if [[ -z $value ]]; then
    return 0
  fi
  case $value in
    */*)
      abs=$(path_abs "$value")
      ;;
    *)
      abs=$(command -v "$value" 2>/dev/null || true)
      ;;
  esac
  if [[ -z $abs || ! -f $abs || ! -x $abs ]]; then
    die "$opt is not an executable file: $value"
  fi
  printf '%s\n' "$abs"
}

compute_backup_dir() {
  printf '%s/backups/newfon-%s-%s\n' "$state_root" "$(date -u +%Y%m%dT%H%M%SZ)" "$$"
}

main() {
parse_args "$@"

if [[ $(id -u) -eq 0 ]]; then
  die "refusing to run as root; run as the current desktop user without elevated privileges"
fi
if [[ -z ${HOME:-} ]]; then
  die "HOME must be set"
fi
if ! home_clean=$(normalize_abs_path "$HOME"); then
  die "HOME must be an absolute path other than /: $HOME"
fi
HOME=$home_clean
if [[ ! -d $HOME ]]; then
  die "HOME directory does not exist: $HOME"
fi

config_home=$(xdg_dir XDG_CONFIG_HOME .config)
data_home=$(xdg_dir XDG_DATA_HOME .local/share)
cache_home=$(xdg_dir XDG_CACHE_HOME .cache)
state_home=$(xdg_dir XDG_STATE_HOME .local/state)
config_root="$config_home/voicego"
data_root="$data_home/voicego"
cache_root="$cache_home/voicego"
state_root="$state_home/voicego"
engine_conf="$config_root/engines/newfon.toml"
root_conf="$config_root/voicego.toml"
plugin_dir="$data_root/plugins"
data_dir="$data_root/newfon"
gorca_path="$config_home/gorca/gorca.toml"

check_core_tools

if [[ -n $bundle_opt ]]; then
  [[ -z $voicego_repo_opt ]] || usage_error "--voicego-repo cannot be used with --bundle"
  [[ -z $newfon_source_opt ]] || usage_error "--newfon-source cannot be used with --bundle"
  [[ $build_only == no ]] || usage_error "--build-only cannot be used with --bundle"
  [[ -z $out_opt ]] || usage_error "--out is only valid with --build-only"
fi
if [[ -n $out_opt && $build_only == no ]]; then
  usage_error "--out requires --build-only"
fi
if [[ $build_only == yes ]]; then
  [[ -z $bundle_opt ]] || usage_error "--build-only cannot be used with --bundle"
  [[ -z $from_config_opt ]] || usage_error "--from-config cannot be used with --build-only"
  [[ $configure_gorca == no ]] || usage_error "--configure-gorca cannot be used with --build-only"
fi

voicegod_bin=
if [[ -n $voicegod_opt ]]; then
  voicegod_bin=$(resolve_validation_binary --voicegod "$voicegod_opt")
fi
plugin_bin=
if [[ -n $voicego_plugin_opt ]]; then
  plugin_bin=$(resolve_validation_binary --voicego-plugin "$voicego_plugin_opt")
fi

bundle=
repo_root=
newfon_source=
work_dir=
work_dir_owned=no
planned_build_out=
example_file=
locale_source=
license_files=()

if [[ -n $bundle_opt ]]; then
  bundle_abs=$(path_abs "$bundle_opt")
  [[ -d $bundle_abs ]] || die "bundle directory not found: $bundle_opt"
  bundle=$(cd -- "$bundle_abs" && pwd)
  verify_bundle "$bundle"
  locale_source=
  if locale_dir_usable "$bundle/locale/ru_RU.KOI8-R"; then
    locale_source="$bundle/locale/ru_RU.KOI8-R"
  fi
  shopt -s nullglob
  license_files=("$bundle"/*-LICENSE.txt)
  shopt -u nullglob
  ((${#license_files[@]} > 0)) || die "bundle contains no *-LICENSE.txt license files"
else
  resolve_source_repo
  check_source_tools
  if [[ -n $newfon_source_opt ]]; then
    newfon_source_abs=$(path_abs "$newfon_source_opt")
    [[ -d $newfon_source_abs ]] || die "--newfon-source is not a directory: $newfon_source_opt"
    newfon_source=$(cd -- "$newfon_source_abs" && pwd)
  fi

  if [[ $build_only == yes ]]; then
    out_plan=${out_opt:-"$repo_root/build/newfon-bundle"}
    planned_build_out=$(path_abs "$out_plan")
    if [[ $dry_run == yes ]]; then
      info "Dry run: no files will be written and no build commands will be run."
      printf 'Build: would run python3 %q --out %q --with-data' "$repo_root/cmd/voicego-engine-newfon/build.py" "$planned_build_out"
      if [[ -n $newfon_source ]]; then
        printf ' --newfon %q' "$newfon_source"
      fi
      printf '\n'
      exit 0
    fi
    if [[ -n $work_dir_opt ]]; then
      work_dir=$(path_abs "$work_dir_opt")
      if [[ -e $work_dir && ! -d $work_dir ]]; then
        die "--work-dir exists and is not a directory: $work_dir"
      fi
      mkdir -p -- "$work_dir" || die "cannot create work directory: $work_dir"
      work_dir=$(cd -- "$work_dir" && pwd)
    fi
    build_args=(python3 "$repo_root/cmd/voicego-engine-newfon/build.py" --out "$planned_build_out" --with-data)
    if [[ -n $newfon_source ]]; then
      build_args+=(--newfon "$newfon_source")
    fi
    if ! (cd -- "$repo_root" && "${build_args[@]}"); then
      printf 'error: build.py failed\n' >&2
      if [[ -n $work_dir && -d $work_dir ]]; then
        warn "work directory preserved: $work_dir"
      fi
      exit 1
    fi
    verify_bundle "$planned_build_out"
    info "Built bundle: $planned_build_out"
    exit 0
  fi

  if [[ -n $work_dir_opt ]]; then
    planned_work_dir=$(path_abs "$work_dir_opt")
    if [[ $dry_run == yes ]]; then
      work_dir=$planned_work_dir
    else
      if [[ -e $work_dir_opt && ! -d $work_dir_opt ]]; then
        die "--work-dir exists and is not a directory: $work_dir_opt"
      fi
      mkdir -p -- "$planned_work_dir" || die "cannot create work directory: $planned_work_dir"
      work_dir=$(cd -- "$planned_work_dir" && pwd)
      work_dir_owned=no
    fi
  else
    if [[ $dry_run == yes ]]; then
      work_dir="$cache_root/newfon-work.XXXXXX"
    else
      base_dir=
      if mkdir -p -- "$cache_root" 2>/dev/null; then
        base_dir=$cache_root
      else
        base_dir="$repo_root/build"
        mkdir -p -- "$base_dir" || die "cannot create build working base: $base_dir"
      fi
      work_dir=$(mktemp -d --tmpdir="$base_dir" newfon-work.XXXXXX) || die "cannot create working directory under $base_dir"
      work_dir_owned=yes
    fi
  fi

  planned_build_out="$work_dir/bundle"
  if [[ $dry_run == yes ]]; then
    example_file="$repo_root/cmd/voicego-engine-newfon/newfon.example.toml"
    [[ -f $example_file ]] || die "missing example config in repo: $example_file"
  else
    build_args=(python3 "$repo_root/cmd/voicego-engine-newfon/build.py" --out "$planned_build_out" --with-data)
    if [[ -n $newfon_source ]]; then
      build_args+=(--newfon "$newfon_source")
    fi
    if ! (cd -- "$repo_root" && "${build_args[@]}"); then
      printf 'error: build.py failed\n' >&2
      if [[ -n $work_dir && -d $work_dir ]]; then
        warn "work directory preserved: $work_dir"
      fi
      exit 1
    fi
    bundle=$planned_build_out
    verify_bundle "$bundle"
    example_file="$bundle/newfon.example.toml"
    locale_source=
    if locale_dir_usable "$bundle/locale/ru_RU.KOI8-R"; then
      locale_source="$bundle/locale/ru_RU.KOI8-R"
    fi
    shopt -s nullglob
    license_files=("$bundle"/*-LICENSE.txt)
    shopt -u nullglob
    ((${#license_files[@]} > 0)) || die "bundle contains no *-LICENSE.txt license files"
  fi
fi

if [[ -z $example_file ]]; then
  example_file="$bundle/newfon.example.toml"
fi

trap cleanup_and_rollback EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

if [[ -z $voicegod_bin ]]; then
  voicegod_bin=$(command -v voicegod 2>/dev/null || true)
fi
if [[ -z $plugin_bin ]]; then
  plugin_bin=$(command -v voicego-plugin 2>/dev/null || true)
fi

engine_conf_exists=no
if [[ -e $engine_conf || -L $engine_conf ]]; then
  if [[ -d $engine_conf ]]; then
    die "engine config path is a directory: $engine_conf"
  fi
  engine_conf_exists=yes
fi
check_not_directory "$root_conf"
check_not_directory "$plugin_dir/voicego-engine-newfon"
check_not_directory "$plugin_dir/lib/librulexdb-newfon.so.2"
check_not_directory "$data_dir/rulex.db"
check_ancestor_dir "$root_conf"
check_ancestor_dir "$engine_conf"
check_ancestor_dir "$plugin_dir/voicego-engine-newfon"
check_ancestor_dir "$plugin_dir/lib"
check_ancestor_dir "$data_dir/rulex.db"

check_plugin_permissions "$plugin_dir"

if ! default_voice=$(engine_config_tool check "$example_file" "$engine_conf" "$data_dir/rulex.db" "$use_rulex" ""); then
  exit 1
fi

seed_path=
if ! root_action=$(inspect_root_config "$root_conf" ""); then
  exit 1
fi
if [[ $root_action == no_seed ]]; then
  if [[ -n $from_config_opt ]]; then
    seed_path=$(path_abs "$from_config_opt")
    if [[ ! -f $seed_path ]]; then
      die "--from-config seed not found or not a regular file: $from_config_opt"
    fi
    if ! root_action=$(inspect_root_config "$root_conf" "$seed_path"); then
      exit 1
    fi
  else
    system_seed=/etc/voicego/voicego.toml
    if [[ -f $system_seed && -r $system_seed ]]; then
      seed_path=$system_seed
      if ! root_action=$(inspect_root_config "$root_conf" "$seed_path"); then
        exit 1
      fi
    else
      die "no user config at $root_conf and no readable seed at $system_seed; create it first or pass --from-config PATH"
    fi
  fi
elif [[ -n $from_config_opt ]]; then
  warn "existing user config $root_conf found; ignoring --from-config"
fi

if [[ -n $seed_path ]]; then
  warn "creating user config from $seed_path; the new user config shadows the system config from now on"
fi

gorca_action=none
if [[ $configure_gorca == yes ]]; then
  check_ancestor_dir "$gorca_path"
  if [[ ! -e $gorca_path && ! -L $gorca_path ]]; then
    gorca_action=absent
  else
    if [[ -d $gorca_path ]]; then
      die "gorca config path is a directory: $gorca_path"
    fi
    if ! gorca_action=$(gorca_config_tool check "$gorca_path" "$default_voice"); then
      exit 1
    fi
  fi
fi

if [[ $dry_run == yes ]]; then
  planned_backup=$(compute_backup_dir)
  info "Dry run: no files will be written and no validation/build commands will be run."
  if [[ -n $bundle ]]; then
    info "Source: verified bundle $bundle"
  else
    printf 'Build: would run python3 %q --out %q' "$repo_root/cmd/voicego-engine-newfon/build.py" "$planned_build_out"
    if [[ -n $newfon_source ]]; then
      printf ' --newfon %q' "$newfon_source"
    fi
    printf '\n'
    info "Source: would verify built bundle $planned_build_out"
  fi
  info "Paths:"
  info "  plugin dir: $plugin_dir"
  info "  plugin: $plugin_dir/voicego-engine-newfon (0755)"
  info "  library: $plugin_dir/lib/librulexdb-newfon.so.2 (0644)"
  info "  data dir: $data_dir"
  info "  dictionary: $data_dir/rulex.db (0644)"
  if ((${#license_files[@]} > 0)); then
    for lic in "${license_files[@]}"; do
      info "  license: $data_dir/${lic##*/} (0644)"
    done
  else
    info "  licenses: *-LICENSE.txt from built bundle -> $data_dir (0644)"
  fi
  if [[ -n $locale_source ]]; then
    info "  locale: $locale_source -> $data_dir/locale/ru_RU.KOI8-R"
  else
    info "  locale: no bundled locale; system locale ru_RU.KOI8-R will be checked at install time"
  fi
  if [[ $engine_conf_exists == yes ]]; then
    info "  engine config: $engine_conf (leave untouched; already exists)"
  else
    info "  engine config: $engine_conf (generate from $example_file; sample_rate=10000, use_rulex=$use_rulex)"
  fi
  case $root_action in
    existing_newfon)
      info "  root config: $root_conf (leave untouched; newfon engine entry already present)"
      ;;
    append)
      info "  root config: $root_conf (append newfon engine stanza at EOF; validate then rename)"
      ;;
    seed_append)
      info "  root config: $root_conf (create from seed $seed_path and append newfon engine stanza)"
      ;;
    seed_newfon)
      info "  root config: $root_conf (create from seed $seed_path; seed already has newfon entry)"
      ;;
    *)
      die "internal error: unexpected root config action $root_action"
      ;;
  esac
  case $gorca_action in
    none)
      info "  gorca config: not touched (pass --configure-gorca to opt in)"
      ;;
    absent)
      info "  gorca config: $gorca_path (not present; skipped with warning)"
      ;;
    unchanged)
      info "  gorca config: $gorca_path (already has output_module and voice; leave untouched)"
      ;;
    update)
      info "  gorca config: $gorca_path (fill missing [speech] output_module/voice; preserve existing bytes)"
      ;;
    *)
      die "internal error: unexpected gorca action $gorca_action"
      ;;
  esac
  if [[ -n $voicegod_bin ]]; then
    info "  validation: would run $voicegod_bin -lint -config <candidate>"
  else
    info "  validation: voicegod not found; -lint validation would be skipped with a warning"
  fi
  if [[ -n $plugin_bin ]]; then
    info "  validation: would run $plugin_bin check $plugin_dir/voicego-engine-newfon --config $engine_conf"
  elif [[ -n $repo_root ]] && command -v go >/dev/null 2>&1; then
    info "  validation: voicego-plugin not found; would run go run ./cmd/voicego-plugin check ..."
  else
    info "  validation: voicego-plugin not found; plugin check would be skipped with a warning"
  fi
  info "  backup dir (if changes are needed): $planned_backup"
  info "Dry run complete: nothing was written."
  exit 0
fi

locale_installed=no
engine_conf_created=no

stage_plugin
stage_data
if [[ -n $locale_source ]]; then
  locale_installed=yes
fi
stage_engine_config
stage_root_config
stage_gorca
verify_installed "$locale_installed" "$engine_conf_created"
run_plugin_check

info "Installation complete."
if [[ $backup_created == yes ]]; then
  info "Backup: $backup_dir"
  info "Manual rollback: restore files listed as existed=yes in $backup_dir/manifest.tsv from $backup_dir/files/<path-without-leading-slash>; delete files listed as existed=no."
else
  info "No files changed."
fi
if [[ -n $locale_source ]]; then
  info "Bundled locale installed: $data_dir/locale/ru_RU.KOI8-R"
else
  check_system_locale
fi
info "Manual next step: restart your voicego user service when convenient; no service was started, stopped or reloaded and no audio was played."
if [[ $work_dir_owned == yes && -n $work_dir && -d $work_dir ]]; then
  if rm -rf -- "$work_dir"; then
    work_dir_owned=no
  else
    warn "could not remove temporary work directory: $work_dir"
  fi
fi
exit 0
}

backup_created=no
backup_dir=
rollback_armed=no
rollback_in_progress=no
declare -a changed_paths=()
declare -a created_dirs=()
declare -A recorded_paths=()

make_tracked_dir() {
  local target=$1 mode=$2
  local cur parent
  local -a missing=()
  if [[ -L $target ]]; then
    if [[ -d $target ]]; then
      return 0
    fi
    die "path is a broken or non-directory symlink: $target"
  fi
  if [[ -e $target ]]; then
    if [[ -d $target ]]; then
      return 0
    fi
    die "path exists and is not a directory: $target"
  fi
  cur=$target
  while [[ ! -e $cur && ! -L $cur ]]; do
    missing=("$cur" "${missing[@]}")
    parent=$(path_parent_dir "$cur")
    if [[ $parent == "$cur" ]]; then
      break
    fi
    cur=$parent
  done
  if [[ ! -d $cur ]]; then
    if [[ -L $cur ]]; then
      die "path is a broken or non-directory symlink: $cur"
    fi
    die "path exists and is not a directory: $cur"
  fi
  local dir
  for dir in "${missing[@]}"; do
    if ! mkdir -m "$mode" -- "$dir"; then
      die "cannot create directory: $dir"
    fi
    created_dirs+=("$dir")
    rollback_armed=yes
  done
}

ensure_backup() {
  if [[ $backup_created == yes ]]; then
    return 0
  fi
  local backups_parent="$state_root/backups"
  make_tracked_dir "$backups_parent" 0755
  local base candidate suffix=1
  base=$(compute_backup_dir)
  candidate=$base
  while [[ -e $candidate || -L $candidate ]]; do
    suffix=$((suffix + 1))
    candidate="${base}-${suffix}"
  done
  if ! mkdir -m 0700 -- "$candidate"; then
    die "cannot create backup directory: $candidate"
  fi
  backup_dir=$candidate
  created_dirs+=("$backup_dir")
  backup_created=yes
  rollback_armed=yes
  info "Backup directory: $backup_dir"
}

record_path() {
  local target=$1
  if [[ -n ${recorded_paths["$target"]:-} ]]; then
    return 0
  fi
  ensure_backup
  local existed=no mode=unknown rel backup_file backup_parent
  if [[ -e $target || -L $target ]]; then
    existed=yes
    mode=$(stat -c '%a' -- "$target" 2>/dev/null || printf 'unknown')
    rel=${target#/}
    backup_file="$backup_dir/files/$rel"
    backup_parent=$(path_parent_dir "$backup_file")
    mkdir -p -- "$backup_parent" || die "cannot prepare backup directory for $target"
    cp -a -- "$target" "$backup_file" || die "cannot back up $target"
  fi
  printf '%s\t%s\t%s\n' "$existed" "$mode" "$target" >> "$backup_dir/manifest.tsv" \
    || die "cannot record backup manifest entry for $target"
  recorded_paths["$target"]=1
  changed_paths+=("$target")
}

put_file() {
  local source=$1 target=$2 mode=$3
  if [[ -d $target && ! -L $target ]]; then
    die "target path is a directory: $target"
  fi
  local parent
  parent=$(path_parent_dir "$target")
  make_tracked_dir "$parent" 0755
  local src_hash dst_hash dst_mode tmp
  src_hash=$(sha256sum -- "$source")
  src_hash=${src_hash%% *}
  if [[ -f $target && ! -L $target ]]; then
    dst_hash=$(sha256sum -- "$target")
    dst_hash=${dst_hash%% *}
    dst_mode=$(stat -c '%a' -- "$target")
    if [[ $dst_hash == "$src_hash" ]] && (( 8#$dst_mode == 8#$mode )); then
      info "unchanged: $target"
      return 0
    fi
  fi
  record_path "$target"
  tmp=$(mktemp "$parent/.newfon.XXXXXX") || die "cannot create temporary file in $parent"
  if ! install -m "$mode" -- "$source" "$tmp" || ! mv -fT -- "$tmp" "$target"; then
    rm -f -- "$tmp"
    die "cannot install $target"
  fi
  info "installed: $target (mode $mode)"
}

install_locale_tree() {
  local src=$1 dst_root=$2
  make_tracked_dir "$dst_root" 0755
  local entry rel target
  while IFS= read -r -d '' entry; do
    rel=${entry#"$src"/}
    target="$dst_root/$rel"
    make_tracked_dir "$target" 0755
  done < <(find "$src" -mindepth 1 -type d -print0 | LC_ALL=C sort -z)
  while IFS= read -r -d '' entry; do
    rel=${entry#"$src"/}
    target="$dst_root/$rel"
    put_file "$entry" "$target" 0644
  done < <(find "$src" -mindepth 1 -type f -print0 | LC_ALL=C sort -z)
}

stage_plugin() {
  make_tracked_dir "$plugin_dir" 0755
  make_tracked_dir "$plugin_dir/lib" 0755
  put_file "$bundle/lib/librulexdb-newfon.so.2" "$plugin_dir/lib/librulexdb-newfon.so.2" 0644
  put_file "$bundle/voicego-engine-newfon" "$plugin_dir/voicego-engine-newfon" 0755
}

stage_data() {
  make_tracked_dir "$data_dir" 0755
  put_file "$bundle/rulex.db" "$data_dir/rulex.db" 0644
  local lic base
  for lic in "${license_files[@]}"; do
    base=${lic##*/}
    put_file "$lic" "$data_dir/$base" 0644
  done
  if [[ -n $locale_source ]]; then
    install_locale_tree "$locale_source" "$data_dir/locale/ru_RU.KOI8-R"
  fi
}

stage_engine_config() {
  if [[ -e $engine_conf || -L $engine_conf ]]; then
    warn "engine config already exists; leaving byte-for-byte untouched: $engine_conf"
    return 0
  fi
  local parent tmp
  parent=$(path_parent_dir "$engine_conf")
  make_tracked_dir "$parent" 0755
  tmp=$(mktemp "$parent/.newfon-engine.XXXXXX") || die "cannot create temporary engine config in $parent"
  if ! engine_config_tool write "$example_file" "$engine_conf" "$data_dir/rulex.db" "$use_rulex" "$tmp" >/dev/null; then
    rm -f -- "$tmp"
    exit 1
  fi
  if ! chmod 0644 -- "$tmp"; then
    rm -f -- "$tmp"
    die "cannot set mode on engine config candidate: $tmp"
  fi
  record_path "$engine_conf"
  if ! mv -fT -- "$tmp" "$engine_conf"; then
    rm -f -- "$tmp"
    die "cannot install engine config: $engine_conf"
  fi
  engine_conf_created=yes
  info "installed: $engine_conf (mode 0644)"
}

stage_root_config() {
  case $root_action in
    existing_newfon)
      info "unchanged: $root_conf (newfon engine entry already present)"
      return 0
      ;;
    append|seed_append|seed_newfon)
      ;;
    *)
      die "internal error: unexpected root config action $root_action"
      ;;
  esac
  make_tracked_dir "$config_root" 0755
  local source=$root_conf mode=0644 tmp
  if [[ $root_action == seed_append || $root_action == seed_newfon ]]; then
    source=$seed_path
  else
    mode=$(stat -Lc '%a' -- "$root_conf") || die "cannot read mode of $root_conf"
  fi
  tmp=$(mktemp "$config_root/.newfon-voicego.XXXXXX") || die "cannot create temporary root config in $config_root"
  if ! write_root_candidate "$source" "$engine_conf" "$tmp"; then
    rm -f -- "$tmp"
    exit 1
  fi
  if ! chmod "$mode" -- "$tmp"; then
    rm -f -- "$tmp"
    die "cannot set mode on root config candidate: $tmp"
  fi
  if [[ -n $voicegod_bin ]]; then
    local lint_out lint_rc=0
    lint_out=$(timeout 10s "$voicegod_bin" -lint -config "$tmp" 2>&1) || lint_rc=$?
    if [[ $lint_rc -ne 0 ]]; then
      rm -f -- "$tmp"
      if [[ -n $lint_out ]]; then
        printf '%s\n' "$lint_out" | tail -n 5 >&2
      fi
      die "voicegod -lint rejected the candidate config (exit $lint_rc)"
    fi
    info "validated root config candidate with voicegod -lint"
  else
    warn "voicegod not found; skipping -lint validation of $root_conf"
  fi
  record_path "$root_conf"
  if ! mv -fT -- "$tmp" "$root_conf"; then
    rm -f -- "$tmp"
    die "cannot install root config: $root_conf"
  fi
  if [[ $root_action == append ]]; then
    info "updated: $root_conf (appended newfon engine stanza)"
  else
    info "created: $root_conf from seed $seed_path"
  fi
}

stage_gorca() {
  case $gorca_action in
    none)
      return 0
      ;;
    absent)
      warn "gorca config not found; --configure-gorca skipped: $gorca_path"
      return 0
      ;;
    unchanged)
      info "unchanged: $gorca_path (speech output_module and voice already set)"
      return 0
      ;;
    update)
      ;;
    *)
      die "internal error: unexpected gorca action $gorca_action"
      ;;
  esac
  local parent mode tmp
  parent=$(path_parent_dir "$gorca_path")
  if [[ ! -d $parent ]]; then
    die "gorca config parent directory is missing: $parent"
  fi
  mode=$(stat -Lc '%a' -- "$gorca_path") || die "cannot read mode of gorca config: $gorca_path"
  tmp=$(mktemp "$parent/.newfon-gorca.XXXXXX") || die "cannot create temporary gorca config in $parent"
  if ! gorca_config_tool write "$gorca_path" "$default_voice" "$tmp" >/dev/null; then
    rm -f -- "$tmp"
    exit 1
  fi
  if ! chmod "$mode" -- "$tmp"; then
    rm -f -- "$tmp"
    die "cannot set mode on gorca config candidate: $tmp"
  fi
  record_path "$gorca_path"
  if ! mv -fT -- "$tmp" "$gorca_path"; then
    rm -f -- "$tmp"
    die "cannot install gorca config: $gorca_path"
  fi
  info "updated: $gorca_path (filled missing [speech] output_module/voice)"
}

verify_installed() {
  local locale_was_installed=$1 engine_was_created=$2
  python3 - "$plugin_dir" "$data_dir" "$engine_conf" "$locale_was_installed" "$engine_was_created" "$use_rulex" "${license_files[@]}" <<'PY'
import os
import stat
import sys
import tomllib
from pathlib import Path

plugin_dir = Path(sys.argv[1])
data_dir = Path(sys.argv[2])
engine_conf = Path(sys.argv[3])
locale_installed = sys.argv[4] == "yes"
engine_created = sys.argv[5] == "yes"
use_rulex = sys.argv[6] == "true"
license_sources = [Path(arg) for arg in sys.argv[7:]]


def fail(msg):
    print(f"error: post-install verification failed: {msg}", file=sys.stderr)
    raise SystemExit(1)


def check_file(path, mode_required=None, executable=False, nonempty=False):
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat installed file {path}: {exc}")
    if stat.S_ISLNK(st.st_mode):
        fail(f"installed path is a symlink: {path}")
    if not stat.S_ISREG(st.st_mode):
        fail(f"installed path is not a regular file: {path}")
    if st.st_mode & 0o022:
        fail(f"installed file is group/world-writable: {path}")
    if executable and not (st.st_mode & stat.S_IXUSR):
        fail(f"installed plugin is not executable: {path}")
    if nonempty and st.st_size == 0:
        fail(f"installed file is empty: {path}")
    if mode_required is not None and stat.S_IMODE(st.st_mode) != mode_required:
        fail(f"installed file {path} has mode {oct(stat.S_IMODE(st.st_mode))}, expected {oct(mode_required)}")


def check_dir(path, label, mode_required=None):
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {label} {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        fail(f"{label} is not a directory: {path}")
    if st.st_mode & 0o022:
        fail(f"{label} is group/world-writable: {path}")
    if mode_required is not None and stat.S_IMODE(st.st_mode) != mode_required:
        fail(f"{label} {path} has mode {oct(stat.S_IMODE(st.st_mode))}, expected {oct(mode_required)}")


check_file(plugin_dir / "voicego-engine-newfon", mode_required=0o755, executable=True, nonempty=True)
check_dir(plugin_dir / "lib", "plugin lib directory", mode_required=0o755)
check_file(plugin_dir / "lib" / "librulexdb-newfon.so.2", mode_required=0o644, nonempty=True)
check_file(data_dir / "rulex.db", mode_required=0o644, nonempty=True)
if not license_sources:
    fail("no license files were part of the bundle")
for src in license_sources:
    check_file(data_dir / src.name, mode_required=0o644, nonempty=True)

if locale_installed:
    loc_root = data_dir / "locale" / "ru_RU.KOI8-R"
    check_dir(loc_root, "bundled locale directory", mode_required=0o755)
    file_count = 0
    for root, dirs, files in os.walk(loc_root, followlinks=False):
        root_path = Path(root)
        for name in dirs:
            check_dir(root_path / name, "bundled locale subdirectory", mode_required=0o755)
        for name in files:
            check_file(root_path / name, mode_required=0o644)
            file_count += 1
    if file_count == 0:
        fail(f"installed bundled locale directory is empty: {loc_root}")

if not data_dir.is_dir():
    fail(f"data directory is not a directory: {data_dir}")
try:
    resolved_plugin = plugin_dir.resolve(strict=True)
except OSError as exc:
    fail(f"cannot resolve plugin directory {plugin_dir}: {exc}")
if not resolved_plugin.is_dir():
    fail(f"resolved plugin directory is not a directory: {resolved_plugin}")
if resolved_plugin.stat().st_mode & 0o022:
    fail(f"resolved plugin directory is group/world-writable: {resolved_plugin}")

if engine_created:
    try:
        with engine_conf.open("rb") as fh:
            doc = tomllib.load(fh)
    except Exception as exc:
        fail(f"cannot parse engine config {engine_conf}: {exc}")
    if not isinstance(doc, dict):
        fail(f"engine config is not a TOML table: {engine_conf}")
    if doc.get("sample_rate") != 10000:
        fail("engine config has wrong sample_rate")
    if doc.get("use_rulex") is not use_rulex:
        fail("engine config has wrong use_rulex")
    if doc.get("rulex_dictionary") != str(data_dir / "rulex.db"):
        fail("engine config has wrong rulex_dictionary")
    for legacy in ("interpolation_multiplier", "interpolation_algorithm"):
        if legacy in doc:
            fail(f"engine config still contains legacy key {legacy}")
PY
}

run_plugin_check() {
  local out rc=0
  if [[ -n $plugin_bin ]]; then
    out=$(VOICEGO_PLUGIN_CONFIG="$engine_conf" timeout 60s "$plugin_bin" check "$plugin_dir/voicego-engine-newfon" --config "$engine_conf" 2>&1) || rc=$?
    if [[ $rc -ne 0 ]]; then
      if [[ -n $out ]]; then
        printf '%s\n' "$out" | tail -n 5 >&2
      fi
      die "voicego-plugin check failed (exit $rc)"
    fi
    info "plugin check passed: voicego-plugin check"
    return 0
  fi
  if [[ -n $repo_root ]] && command -v go >/dev/null 2>&1; then
    out=$(cd -- "$repo_root" && VOICEGO_PLUGIN_CONFIG="$engine_conf" timeout 90s go run ./cmd/voicego-plugin check "$plugin_dir/voicego-engine-newfon" --config "$engine_conf" 2>&1) || rc=$?
    if [[ $rc -ne 0 ]]; then
      if [[ -n $out ]]; then
        printf '%s\n' "$out" | tail -n 5 >&2
      fi
      die "voicego-plugin check (go run) failed (exit $rc)"
    fi
    info "plugin check passed: go run ./cmd/voicego-plugin"
    return 0
  fi
  warn "voicego-plugin not found; skipping plugin conformance check"
  return 0
}

# shellcheck disable=SC2329  # called from cleanup_and_rollback
rollback_changes() {
  local failed=0 target rel src dir tmpdir
  local i
  printf 'error: installation failed; rolling back changes\n' >&2
  for ((i=${#changed_paths[@]} - 1; i >= 0; i--)); do
    target=${changed_paths[$i]}
    rel=${target#/}
    src="$backup_dir/files/$rel"
    dir=$(path_parent_dir "$target")
    if [[ -e $src || -L $src ]]; then
      if [[ ! -d $dir ]]; then
        mkdir -p -- "$dir" || {
          failed=1
          warn "rollback: cannot recreate parent directory for $target"
          continue
        }
      fi
      tmpdir=$(mktemp -d "$dir/.newfon-rollback.XXXXXX") || {
        failed=1
        warn "rollback: cannot create temporary directory in $dir"
        continue
      }
      if cp -a -- "$src" "$tmpdir/item" && mv -fT -- "$tmpdir/item" "$target"; then
        info "rolled back: $target"
      else
        failed=1
        warn "rollback: failed to restore $target"
      fi
      rm -rf -- "$tmpdir" || true
    else
      if [[ -e $target || -L $target ]]; then
        if rm -f -- "$target"; then
          info "removed: $target"
        else
          failed=1
          warn "rollback: failed to remove $target"
        fi
      fi
    fi
  done
  if [[ $failed -eq 0 && $backup_created == yes && -n $backup_dir ]]; then
    if ! rm -rf -- "$backup_dir"; then
      failed=1
      warn "rollback: failed to remove backup directory $backup_dir"
    fi
  fi
  for ((i=${#created_dirs[@]} - 1; i >= 0; i--)); do
    dir=${created_dirs[$i]}
    if [[ -d $dir && ! -L $dir ]]; then
      rmdir -- "$dir" 2>/dev/null || true
    fi
  done
  if [[ $failed -ne 0 ]]; then
    if [[ $backup_created == yes && -n $backup_dir && -e $backup_dir ]]; then
      warn "rollback incomplete; backup preserved at $backup_dir"
    else
      warn "rollback incomplete"
    fi
  else
    info "rollback complete"
  fi
}

# shellcheck disable=SC2329  # invoked via EXIT/INT/TERM/HUP traps
cleanup_and_rollback() {
  local rc=$?
  trap - EXIT INT TERM HUP
  if [[ $rc -ne 0 ]]; then
    if [[ $rollback_armed == yes && $rollback_in_progress == no ]]; then
      rollback_in_progress=yes
      rollback_changes
    fi
    if [[ -n $work_dir && $work_dir_owned == yes && -d $work_dir ]]; then
      warn "work directory preserved for inspection: $work_dir"
    fi
  fi
  exit "$rc"
}

main "$@"
