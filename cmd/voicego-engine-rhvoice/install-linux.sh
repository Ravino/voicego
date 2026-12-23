#!/usr/bin/env bash
# Per-user installer for the optional voicego RHVoice engine plugin.
#
# Installs the plugin binary and generated engine config into XDG per-user
# paths, appends one engine stanza to the user's voicego.toml (with backup and
# rollback), and never overwrites existing user configuration. It requires no
# root privileges, makes no network requests in bundle mode, and never starts,
# stops or reloads services or plays audio.
#
# Schema-2 bundles carry the RHVoice runtime library (lib/libRHVoice.so.5 plus
# its bundled dependencies); the installer stages them in a private per-engine
# plugin lib/ directory resolved through the plugin RUNPATH. Voice data
# (rhvoice-*) stays system-provided or user-supplied; data and bundled
# libraries are preflighted before any file is written and actionable
# instructions are printed when they are missing.
set -Eeuo pipefail
umask 022

PROG=${0##*/}
SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)

bundle_opt=
voicego_repo_opt=
build_only=no
work_dir_opt=
voicego_plugin_opt=
voicegod_opt=
from_config_opt=
data_path_opt=
default_voice_opt=
default_language_opt=
rhvoice_root_opt=
include_dir_opt=
lib_dir_opt=
license_opt=
dry_run=no
out_opt=

usage() {
  cat <<'EOF'
Usage: install-linux.sh [OPTIONS]

Install the optional RHVoice speech engine for the current user (no root).

Source:
  --bundle DIR           Install a prebuilt bundle (verified against plugin.json).
  --voicego-repo DIR     VoiceGo checkout for a source build (auto-detected from
                         the script location when omitted).
  --build-only           Build the bundle (source-build mode) and exit; install nothing.
  --out DIR              Bundle output directory for --build-only
                         (default: <repo>/build/rhvoice-bundle).
  --work-dir DIR         Working directory for source builds
                         (default: mkdtemp under $XDG_CACHE_HOME/voicego or repo build/).
  --rhvoice-root DIR     (source build) prefix containing RHVoice headers/libs.
  --include-dir DIR      (source build) directory containing RHVoice.h.
  --lib-dir DIR          (source build) directory containing libRHVoice.so.
  --license FILE         (source build) RHVoice license text to bundle.

RHVoice runtime (preflighted before writing):
  --data-path DIR        RHVoice data directory holding voices/ and languages/
                         (default: existing config data_path or /usr/share/RHVoice).
  --default-voice NAME   Voice profile for a fresh config (default: Irina when
                         installed, otherwise the first Russian/available voice).
  --default-language LANG
                         Fallback language for a fresh config (default: derived
                         from the selected voice).

Configuration/validation:
  --from-config PATH     Seed user config when no user voicego.toml exists
                         (default seed: readable /etc/voicego/voicego.toml).
  --voicegod PATH        voicegod binary used only for `-lint` (auto-detected).
  --voicego-plugin PATH  voicego-plugin binary used only for `check` (auto-detected).

Other:
  --dry-run              Verify inputs and print planned actions; write nothing and
                         run no validation/build binaries.
  -h, --help             Show this help and exit.

Paths are per-user XDG paths under HOME. Existing engine configs and any existing
rhvoice engine stanza are left untouched; changes are backed up and rolled back
on failure. Services are never started or restarted, and no audio is played.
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
      -h|--help) usage; exit 0 ;;
      --bundle) require_value "$@"; bundle_opt=$2; shift 2 ;;
      --bundle=*) bundle_opt=${1#*=}; [[ -n $bundle_opt ]] || usage_error "--bundle requires a value"; shift ;;
      --voicego-repo) require_value "$@"; voicego_repo_opt=$2; shift 2 ;;
      --voicego-repo=*) voicego_repo_opt=${1#*=}; [[ -n $voicego_repo_opt ]] || usage_error "--voicego-repo requires a value"; shift ;;
      --build-only) build_only=yes; shift ;;
      --work-dir) require_value "$@"; work_dir_opt=$2; shift 2 ;;
      --work-dir=*) work_dir_opt=${1#*=}; [[ -n $work_dir_opt ]] || usage_error "--work-dir requires a value"; shift ;;
      --out) require_value "$@"; out_opt=$2; shift 2 ;;
      --out=*) out_opt=${1#*=}; [[ -n $out_opt ]] || usage_error "--out requires a value"; shift ;;
      --voicegod) require_value "$@"; voicegod_opt=$2; shift 2 ;;
      --voicegod=*) voicegod_opt=${1#*=}; [[ -n $voicegod_opt ]] || usage_error "--voicegod requires a value"; shift ;;
      --voicego-plugin) require_value "$@"; voicego_plugin_opt=$2; shift 2 ;;
      --voicego-plugin=*) voicego_plugin_opt=${1#*=}; [[ -n $voicego_plugin_opt ]] || usage_error "--voicego-plugin requires a value"; shift ;;
      --from-config) require_value "$@"; from_config_opt=$2; shift 2 ;;
      --from-config=*) from_config_opt=${1#*=}; [[ -n $from_config_opt ]] || usage_error "--from-config requires a value"; shift ;;
      --data-path) require_value "$@"; data_path_opt=$2; shift 2 ;;
      --data-path=*) data_path_opt=${1#*=}; [[ -n $data_path_opt ]] || usage_error "--data-path requires a value"; shift ;;
      --default-voice) require_value "$@"; default_voice_opt=$2; shift 2 ;;
      --default-voice=*) default_voice_opt=${1#*=}; [[ -n $default_voice_opt ]] || usage_error "--default-voice requires a value"; shift ;;
      --default-language) require_value "$@"; default_language_opt=$2; shift 2 ;;
      --default-language=*) default_language_opt=${1#*=}; [[ -n $default_language_opt ]] || usage_error "--default-language requires a value"; shift ;;
      --rhvoice-root) require_value "$@"; rhvoice_root_opt=$2; shift 2 ;;
      --rhvoice-root=*) rhvoice_root_opt=${1#*=}; [[ -n $rhvoice_root_opt ]] || usage_error "--rhvoice-root requires a value"; shift ;;
      --include-dir) require_value "$@"; include_dir_opt=$2; shift 2 ;;
      --include-dir=*) include_dir_opt=${1#*=}; [[ -n $include_dir_opt ]] || usage_error "--include-dir requires a value"; shift ;;
      --lib-dir) require_value "$@"; lib_dir_opt=$2; shift 2 ;;
      --lib-dir=*) lib_dir_opt=${1#*=}; [[ -n $lib_dir_opt ]] || usage_error "--lib-dir requires a value"; shift ;;
      --license) require_value "$@"; license_opt=$2; shift 2 ;;
      --license=*) license_opt=${1#*=}; [[ -n $license_opt ]] || usage_error "--license requires a value"; shift ;;
      --dry-run) dry_run=yes; shift ;;
      --) shift; if [[ $# -gt 0 ]]; then usage_error "unexpected argument: $1"; fi ;;
      -*) usage_error "unknown option: $1" ;;
      *) usage_error "unexpected argument: $1" ;;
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
  case $val in /*) ;; *) return 1 ;; esac
  rest=${val#/}
  while [[ -n $rest ]]; do
    if [[ $rest == */* ]]; then part=${rest%%/*}; rest=${rest#*/}; else part=$rest; rest=; fi
    case $part in
      ''|.) ;;
      ..) return 1 ;;
      *) parts+=("$part") ;;
    esac
  done
  ((${#parts[@]} > 0)) || return 1
  for part in "${parts[@]}"; do result+="/$part"; done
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
  for tool in chmod cp date dirname find grep id install ln mkdir mktemp mv readlink rm sha256sum sort stat tail timeout; do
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
  dirname -- "$1"
}

check_ancestor_dir() {
  local path=$1 cur
  cur=$(dirname -- "$path")
  while [[ ! -e $cur && ! -L $cur ]]; do
    if [[ $cur == / || $cur == . ]]; then break; fi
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
check_directory_or_absent() { if [[ ( -e $1 || -L $1 ) && ! -d $1 ]]; then die "target path exists and is not a directory: $1"; fi; }

verify_bundle() {
  local dir=$1
  python3 - "$dir" <<'PY'
import hashlib
import json
import os
import stat
import sys
from pathlib import Path, PurePosixPath

MANIFEST_NAME = "plugin.json"
SIGNATURE_NAME = "plugin.json.sig"
MANIFEST_SCHEMA_VERSION = 2
MANIFEST_MAX_BYTES = 1 << 20
SIGNATURE_MAX_BYTES = 256 << 10


def fail(msg):
    print(f"error: bundle verification: {msg}", file=sys.stderr)
    raise SystemExit(1)


def parse_mode(value, rel):
    if not isinstance(value, str):
        fail(f"invalid manifest mode for {rel}: {value!r}")
    text = value.strip()
    if text.lower().startswith("0o"):
        text = text[2:]
    try:
        mode = int(text, 8) & 0o777
    except ValueError:
        fail(f"invalid manifest mode for {rel}: {value!r}")
    if mode not in (0o644, 0o755):
        fail(f"unsupported manifest mode for {rel}: {value!r} (only 0644 and 0755 are allowed)")
    return mode


def norm_rel(value):
    if not isinstance(value, str) or not value:
        fail("invalid manifest file path: must be a non-empty string")
    pure = PurePosixPath(value)
    if pure.is_absolute() or ".." in pure.parts or not pure.parts:
        fail(f"unsafe path in manifest: {value!r}")
    if value.startswith("./") or "/./" in value or value.endswith("/."):
        fail(f"non-canonical path in manifest: {value!r}")
    result = str(pure)
    if result != value:
        fail(f"non-canonical path in manifest: {value!r}")
    if result == MANIFEST_NAME:
        fail("plugin.json must not list itself")
    if result == SIGNATURE_NAME:
        fail("plugin.json.sig must not be listed in files")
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

manifest_path = root / MANIFEST_NAME
if manifest_path.is_symlink() or not manifest_path.is_file():
    fail("missing plugin.json")
manifest_st = manifest_path.stat()
manifest_mode = stat.S_IMODE(manifest_st.st_mode)
if manifest_mode != 0o644:
    fail(f"plugin.json mode must be 0644, found {manifest_mode:04o}")
if manifest_st.st_size > MANIFEST_MAX_BYTES:
    fail("plugin.json is too large")
try:
    raw = manifest_path.read_bytes()
except OSError as exc:
    fail(f"cannot read plugin.json: {exc}")
if len(raw) < 16:
    fail("plugin.json is too short")
try:
    manifest = json.loads(raw.decode("utf-8"))
except (UnicodeDecodeError, json.JSONDecodeError) as exc:
    fail(f"invalid plugin.json: {exc}")
if not isinstance(manifest, dict):
    fail("plugin.json must be a JSON object")
if manifest.get("schema_version") != MANIFEST_SCHEMA_VERSION:
    fail(f"unexpected manifest schema_version: {manifest.get('schema_version')!r}")
if manifest.get("engine") != "rhvoice":
    fail(f"manifest engine is not rhvoice: {manifest.get('engine')!r}")

signature_path = root / SIGNATURE_NAME
if signature_path.is_symlink() or signature_path.exists():
    if signature_path.is_symlink() or not signature_path.is_file():
        fail(f"{SIGNATURE_NAME} is not a regular file")
    signature_mode = stat.S_IMODE(signature_path.stat().st_mode)
    if signature_mode != 0o644:
        fail(f"{SIGNATURE_NAME} mode must be 0644, found {signature_mode:04o}")
    if signature_path.stat().st_size > SIGNATURE_MAX_BYTES:
        fail(f"{SIGNATURE_NAME} is too large")

files_raw = manifest.get("files")
entries = {}
if not isinstance(files_raw, dict) or not files_raw:
    fail("plugin.json must contain a files mapping")
for rel_raw, meta in files_raw.items():
    rel = norm_rel(rel_raw)
    if not isinstance(meta, dict):
        fail(f"manifest entry for {rel} must be an object")
    digest = meta.get("sha256")
    if not isinstance(digest, str) or len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
        fail(f"invalid sha256 for {rel} in manifest")
    if "size" not in meta:
        fail(f"manifest entry for {rel} is missing size")
    size = meta["size"]
    if isinstance(size, bool) or not isinstance(size, int) or size < 0:
        fail(f"invalid size for {rel} in manifest: {size!r}")
    if "mode" not in meta:
        fail(f"manifest entry for {rel} is missing mode")
    entries[rel] = (digest, size, parse_mode(meta["mode"], rel))

required = (
    "voicego-engine-rhvoice",
    "rhvoice.example.toml",
    "lib/libRHVoice.so.5",
)
for req in required:
    if req not in entries:
        fail(f"required bundle file missing from manifest: {req}")
if not any(rel.endswith("-LICENSE.txt") for rel in entries):
    fail("bundle contains no *-LICENSE.txt license files")

for rel, (want_hash, want_size, want_mode) in entries.items():
    candidate = root / rel
    cur = root
    for part in PurePosixPath(rel).parts:
        cur = cur / part
        if cur.is_symlink():
            fail(f"symlink not allowed in bundle: {rel}")
    if not candidate.exists():
        fail(f"missing file listed in plugin.json: {rel}")
    st = candidate.stat()
    if not stat.S_ISREG(st.st_mode):
        fail(f"not a regular file: {rel}")
    actual_mode = stat.S_IMODE(st.st_mode)
    if actual_mode & 0o022:
        fail(f"{rel} is group/world writable (mode {actual_mode:04o})")
    if actual_mode != want_mode:
        fail(f"mode mismatch for {rel}: manifest {want_mode:04o}, file {actual_mode:04o}")
    if st.st_size != want_size:
        fail(f"size mismatch for {rel}: manifest {want_size}, file {st.st_size}")
    if st.st_size == 0 and (rel in required or rel.endswith("-LICENSE.txt")):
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

if not (entries["voicego-engine-rhvoice"][2] & 0o111):
    fail("voicego-engine-rhvoice must be executable")

for dirpath, dirnames, filenames in os.walk(root, topdown=True, followlinks=False):
    for name in list(dirnames):
        p = Path(dirpath) / name
        if p.is_symlink():
            fail(f"symlink not allowed in bundle: {p.relative_to(root).as_posix()}")
        mode = stat.S_IMODE(p.stat().st_mode)
        if mode & 0o022:
            fail(f"bundle directory is group/world writable: {p.relative_to(root).as_posix()} ({mode:04o})")
    for name in filenames:
        p = Path(dirpath) / name
        rel = p.relative_to(root).as_posix()
        if p.is_symlink():
            fail(f"symlink not allowed in bundle: {rel}")
        st = os.lstat(p)
        if not stat.S_ISREG(st.st_mode):
            fail(f"non-regular file in bundle: {rel}")
        if rel in (MANIFEST_NAME, SIGNATURE_NAME):
            continue
        if rel not in entries:
            fail(f"file not listed in plugin.json: {rel}")

for lic in (p for p in root.iterdir() if p.name.endswith("-LICENSE.txt")):
    if lic.is_symlink() or not lic.is_file():
        fail(f"license entry is not a regular file: {lic.name}")
    lic_rel = lic.relative_to(root).as_posix()
    if lic_rel not in entries:
        fail(f"license file not listed in plugin.json: {lic.name}")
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


def has_engine(doc):
    engines = doc.get("engines")
    if not isinstance(engines, dict):
        return False
    entries = engines.get("engine")
    if not isinstance(entries, list):
        return False
    return any(isinstance(item, dict) and item.get("name") == "rhvoice" for item in entries)


if root.exists() or root.is_symlink():
    if root.is_dir():
        raise SystemExit(f"error: root config path is a directory: {root}")
    doc = parse(root, "root config")
    print("existing_rhvoice" if has_engine(doc) else "append")
elif not seed_arg:
    print("no_seed")
else:
    seed = Path(seed_arg)
    if not seed.is_file():
        raise SystemExit(f"error: seed config not found or not a regular file: {seed}")
    doc = parse(seed, "seed config")
    print("seed_rhvoice" if has_engine(doc) else "seed_append")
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


def entries_for(document):
    engines = document.get("engines")
    if not isinstance(engines, dict):
        return []
    entries = engines.get("engine")
    if not isinstance(entries, list):
        return []
    return [item for item in entries if isinstance(item, dict) and item.get("name") == "rhvoice"]


before = entries_for(doc)
if before:
    candidate = original
else:
    stanza = (
        "# Added by voicego-engine-rhvoice install-linux.sh\n"
        "[[engines.engine]]\n"
        'name = "rhvoice"\n'
        "enabled = true\n"
        'load = "eager"\n'
        'validate = "warn"\n'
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
after = entries_for(updated)
if not after:
    raise SystemExit("error: generated root config has no rhvoice engine entry")
if not before:
    if len(after) != 1:
        raise SystemExit("error: generated root config has duplicate rhvoice engine entries")
    item = after[0]
    expected = {
        "name": "rhvoice",
        "enabled": True,
        "load": "eager",
        "validate": "warn",
        "config": str(engine_conf),
    }
    for key, value in expected.items():
        if item.get(key) != value:
            raise SystemExit(f"error: generated rhvoice stanza has wrong {key}: {item.get(key)!r}")
elif candidate != original:
    raise SystemExit("error: existing rhvoice config was modified unexpectedly")
try:
    out.write_bytes(candidate)
except OSError as exc:
    raise SystemExit(f"error: cannot write candidate root config {out}: {exc}")
PY
}

rhvoice_existing_fields() {
  local conf=$1
  python3 - "$conf" <<'PY'
import sys
import tomllib
from pathlib import Path

path = Path(sys.argv[1])
try:
    doc = tomllib.loads(path.read_text(encoding="utf-8"))
except (OSError, UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
    raise SystemExit(f"error: cannot parse existing engine config {path}: {exc}")
if not isinstance(doc, dict):
    raise SystemExit(f"error: existing engine config is not a TOML table: {path}")


def field(name):
    value = doc.get(name, "")
    if value is None:
        return ""
    if not isinstance(value, str):
        raise SystemExit(f"error: existing engine config {path}: {name} must be a string")
    if "\n" in value or "\r" in value or "\t" in value:
        raise SystemExit(f"error: existing engine config {path}: {name} contains control characters")
    return value


print("\t".join((field("data_path"), field("default_voice"), field("default_language"))))
PY
}

# inspect voices under data_dir. Modes:
#   fresh    <data_dir> <requested_voice> <requested_language> -> stable voice<TAB>language
#   existing <data_dir> <existing_voice> <existing_language>   -> stable voice<TAB>language
scan_voices() {
  local mode=$1 data_dir=$2 voice_arg=$3 lang_arg=$4
  python3 - "$mode" "$data_dir" "$voice_arg" "$lang_arg" <<'PY'
import sys
from pathlib import Path

mode, data_arg, voice_arg, lang_arg = sys.argv[1:5]
data_dir = Path(data_arg)

LANG_MAP = {
    "english": "en", "russian": "ru", "polish": "pl", "ukrainian": "uk",
    "czech": "cs", "slovak": "sk", "georgian": "ka", "kyrgyz": "ky",
    "serbian": "sr", "croatian": "hr", "bulgarian": "bg", "spanish": "es",
    "german": "de", "french": "fr", "italian": "it", "portuguese": "pt",
    "esperanto": "eo", "lithuanian": "lt", "latvian": "lv", "kazakh": "kk",
    "uzbek": "uz", "macedonian": "mk", "romanian": "ro", "hungarian": "hu",
    "finnish": "fi", "swedish": "sv", "norwegian": "no", "danish": "da",
    "turkish": "tr", "arabic": "ar", "hebrew": "he", "greek": "el",
}


def fail(msg):
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(1)


def normalize_lang(text):
    key = text.strip().lower()
    if key in LANG_MAP:
        return LANG_MAP[key]
    code = key.replace("_", "-")
    if code and all(c.isalpha() or c in "-" for c in code):
        return code
    return ""


voices = []
seen = set()
voices_dir = data_dir / "voices"
if not voices_dir.is_dir():
    fail(f"RHVoice voices directory not found: {voices_dir}")
for info in sorted(voices_dir.glob("*/voice.info")):
    if not info.is_file():
        continue
    name = ""
    language = ""
    try:
        for raw in info.read_text(encoding="utf-8", errors="replace").splitlines():
            line = raw.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            key = key.strip().lower()
            value = value.strip()
            if key == "name":
                name = value
            elif key == "language":
                language = value
    except OSError as exc:
        fail(f"cannot read {info}: {exc}")
    if not name or name in seen:
        continue
    seen.add(name)
    voices.append((name, normalize_lang(language)))

if not voices:
    fail(f"no RHVoice voice profiles with name= found under {voices_dir}")
voices.sort(key=lambda item: (item[0].lower(), item[0]))
names = [name for name, _ in voices]
by_name = {name: lang for name, lang in voices}
name_folded = {}
for name in names:
    name_folded.setdefault(name.casefold(), []).append(name)


def validate_lang(value, label):
    if not value:
        return ""
    if any(ch in value for ch in "\r\n\t"):
        fail(f"{label} must be a single-line string")
    value = value.strip()
    if not value:
        fail(f"{label} must not be empty")
    return value


def unknown_voice_error(wanted):
    msg = f"default_voice {wanted!r} is not installed; available voices: {', '.join(names)}"
    folded = name_folded.get(wanted.casefold(), [])
    if folded:
        msg += f" (voice names are case-sensitive; did you mean {folded[0]!r}?)"
    if voices and all(lang.startswith("en") for _, lang in voices):
        msg += " (only English voices are installed; install an RHVoice Russian package or choose an English voice)"
    fail(msg)


if mode == "existing":
    voice = voice_arg
    if voice:
        if voice not in by_name:
            unknown_voice_error(voice)
    lang = validate_lang(lang_arg, "existing default_language")
    if voice and not lang:
        lang = by_name[voice]
    print(f"{voice}\t{lang}")
    raise SystemExit(0)

if mode != "fresh":
    fail(f"internal error: unknown voice scan mode {mode}")

requested_voice = voice_arg
requested_lang = validate_lang(lang_arg, "default_language")
if requested_voice:
    if requested_voice not in by_name:
        unknown_voice_error(requested_voice)
    voice = requested_voice
else:
    voice = ""
    if "Irina" in by_name:
        voice = "Irina"
    else:
        russian = [name for name, lang in voices if lang == "ru"]
        if russian:
            voice = russian[0]
            print(
                f'warning: default voice "Irina" is not installed; selecting {voice!r}',
                file=sys.stderr,
            )
        else:
            voice = names[0]
            print(
                f'warning: default voice "Irina" is not installed; selecting {voice!r}',
                file=sys.stderr,
            )
lang = requested_lang or by_name.get(voice, "")
if not lang:
    fail(
        f"cannot derive a wire language for voice {voice!r}; "
        "pass --default-language LANG explicitly"
    )
print(f"{voice}\t{lang}")
PY
}

rhvoice_config_tool() {
  local mode=$1 example=$2 existing_conf=$3 data_path=$4 voice=$5 lang=$6 out_path=${7:-}
  python3 - "$mode" "$example" "$existing_conf" "$data_path" "$voice" "$lang" "$out_path" <<'PY'
import json
import re
import sys
import tomllib
from pathlib import Path

mode, example_arg, existing_arg, data_arg, voice, lang, out_arg = sys.argv[1:8]
example = Path(example_arg)
existing = Path(existing_arg)
data_path = data_arg

if any(ch in data_arg + voice + lang for ch in "\r\n\t"):
    raise SystemExit("error: data_path, default_voice and default_language must be single-line")
if not data_arg or not voice or not lang:
    raise SystemExit("error: data_path, default_voice and default_language must not be empty")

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
    "data_path": json.dumps(data_path, ensure_ascii=False),
    "default_voice": json.dumps(voice, ensure_ascii=False),
    "default_language": json.dumps(lang, ensure_ascii=False),
}
order = ("data_path", "default_voice", "default_language")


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
if candidate_doc.get("data_path") != data_path:
    raise SystemExit("error: generated engine config has wrong data_path")
if candidate_doc.get("default_voice") != voice:
    raise SystemExit("error: generated engine config has wrong default_voice")
if candidate_doc.get("default_language") != lang:
    raise SystemExit("error: generated engine config has wrong default_language")
if "punctuation" not in candidate_doc or "capitals" not in candidate_doc:
    raise SystemExit("error: generated engine config lost punctuation/capitals keys")

if mode == "write":
    out = Path(out_arg)
    try:
        out.write_bytes(candidate_text.encode("utf-8"))
    except OSError as exc:
        raise SystemExit(f"error: cannot write engine config candidate {out}: {exc}")
elif mode != "check":
    raise SystemExit(f"internal error: unknown mode {mode}")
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

print_rhvoice_library_remediation() {
  local plugin=$1
  cat >&2 <<EOF
RHVoice runtime libraries are not resolvable for: $plugin

This schema-2 bundle supplies lib/libRHVoice.so.5 (and any other bundled
runtime libraries), and the installer stages them in the plugin's private lib/
directory next to the engine binary. Re-extract or rebuild the bundle
from a complete release archive, or check that the installed engine directory
and its lib/ directory were not modified or removed.
Runtime libraries are resolved through the plugin RUNPATH
(\$ORIGIN/lib:\$ORIGIN) without LD_LIBRARY_PATH, matching the systemd user
service runtime. The installer never uses a user-owned shared library prefix.

For RHVoice voice data only (the schema-2 bundle already supplies
lib/libRHVoice.so.5):
  mkdir -p "\$prefix" && cd "\$prefix"
  apt-get download rhvoice-russian rhvoice-english
  for deb in ./*.deb; do dpkg-deb -x "\$deb" "\$prefix"; done
  ./install-linux.sh --bundle DIR --data-path "\$prefix/usr/share/RHVoice"
Then restart your voicego user service yourself when convenient (this installer
never starts, stops or reloads services).
EOF
}

print_rhvoice_data_remediation() {
  local data_dir=$1
  cat >&2 <<EOF
RHVoice voice data was not found or is incomplete at: $data_dir
Expected '$data_dir/voices/*/voice.info' and '$data_dir/languages/'.

Recommended system packages:
  Debian/Ubuntu: sudo apt install rhvoice-russian rhvoice-english
  Arch:          sudo pacman -S rhvoice-voice-irina rhvoice-voice-alan
  Fedora/openSUSE: install the RHVoice voice packages from your repos

Rootless data alternative:
  apt-get download rhvoice-russian rhvoice-english
  for deb in ./*.deb; do dpkg-deb -x "\$deb" "\$prefix"; done
  then pass --data-path "\$prefix/usr/share/RHVoice".
EOF
}

rhvoice_runtime_preflight() {
  local plugin=$1 expected_lib_dir=${2:-}
  local ldd_out ldd_rc=0 missing expected_lib=
  if ! command -v ldd >/dev/null 2>&1; then
    warn "ldd not found; cannot preflight RHVoice runtime libraries"
    return 0
  fi
  ldd_out=$({ unset LD_LIBRARY_PATH; ldd -- "$plugin"; } 2>&1) || ldd_rc=$?
  if [[ $ldd_rc -ne 0 ]]; then
    printf '%s\n' "$ldd_out" | tail -n 5 >&2
    print_rhvoice_library_remediation "$plugin"
    die "ldd cannot inspect the RHVoice plugin binary"
  fi
  missing=$(printf '%s\n' "$ldd_out" | grep -E '(^|[[:space:]])[^[:space:]]+ => not found$' || true)
  if [[ -n $missing ]]; then
    printf '%s\n' "$missing" >&2
    print_rhvoice_library_remediation "$plugin"
    die "RHVoice runtime dependencies are missing"
  fi
  if ! printf '%s\n' "$ldd_out" | grep -q 'libRHVoice\.so\.5 =>'; then
    print_rhvoice_library_remediation "$plugin"
    die "libRHVoice.so.5 is not linked by $plugin"
  fi
  if [[ -n $expected_lib_dir ]]; then
    expected_lib=$(cd -- "$expected_lib_dir" && pwd -P)/libRHVoice.so.5
    if ! printf '%s\n' "$ldd_out" | grep -Fq "libRHVoice.so.5 => $expected_lib ("; then
      printf '%s\n' "$ldd_out" | grep 'libRHVoice\.so\.5 =>' >&2 || true
      printf 'error: expected libRHVoice.so.5 to resolve from %s\n' "$expected_lib" >&2
      print_rhvoice_library_remediation "$plugin"
      die "libRHVoice.so.5 does not resolve from the plugin's private lib directory"
    fi
  fi
}

print_rhvoice_voice_remediation() {
  local data_dir=$1
  print_rhvoice_data_remediation "$data_dir"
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
  [[ -f $repo_root/cmd/voicego-engine-rhvoice/build_bundle.py ]] || die "missing cmd/voicego-engine-rhvoice/build_bundle.py in $repo_root"
}

check_source_tools() {
  local tool
  for tool in python3 go "${CC:-cc}" readelf; do
    command -v "$tool" >/dev/null 2>&1 || die "missing required build tool: $tool"
  done
}

resolve_validation_binary() {
  local opt=$1 value=$2 abs=
  if [[ -z $value ]]; then return 0; fi
  case $value in
    */*) abs=$(path_abs "$value") ;;
    *) abs=$(command -v "$value" 2>/dev/null || true) ;;
  esac
  if [[ -z $abs || ! -f $abs || ! -x $abs ]]; then
    die "$opt is not an executable file: $value"
  fi
  printf '%s\n' "$abs"
}

compute_backup_dir() {
  printf '%s/backups/rhvoice-%s-%s\n' "$state_root" "$(date -u +%Y%m%dT%H%M%SZ)" "$$"
}

build_bundle_command() {
  local out=$1
  BUILD_ARGS=(python3 "$repo_root/cmd/voicego-engine-rhvoice/build_bundle.py" --out "$out")
  if [[ -n $rhvoice_root_opt ]]; then BUILD_ARGS+=(--rhvoice-root "$(path_abs "$rhvoice_root_opt")"); fi
  if [[ -n $include_dir_opt ]]; then BUILD_ARGS+=(--include-dir "$(path_abs "$include_dir_opt")"); fi
  if [[ -n $lib_dir_opt ]]; then BUILD_ARGS+=(--lib-dir "$(path_abs "$lib_dir_opt")"); fi
  if [[ -n $license_opt ]]; then BUILD_ARGS+=(--license "$(path_abs "$license_opt")"); fi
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
engine_conf="$config_root/engines/rhvoice.toml"
root_conf="$config_root/voicego.toml"
plugin_root="$data_root/plugins"
plugin_dir="$plugin_root/rhvoice"
plugin_lib_dir="$plugin_dir/lib"
plugin_file="$plugin_dir/voicego-engine-rhvoice"
plugin_link="$plugin_root/voicego-engine-rhvoice"
plugin_link_target="rhvoice/voicego-engine-rhvoice"
data_dir="$data_root/rhvoice"

check_core_tools

if [[ -n $bundle_opt ]]; then
  [[ -z $voicego_repo_opt ]] || usage_error "--voicego-repo cannot be used with --bundle"
  [[ $build_only == no ]] || usage_error "--build-only cannot be used with --bundle"
  [[ -z $out_opt ]] || usage_error "--out is only valid with --build-only"
  [[ -z $rhvoice_root_opt && -z $include_dir_opt && -z $lib_dir_opt && -z $license_opt ]] || usage_error "RHVoice build options cannot be used with --bundle"
fi
if [[ -n $out_opt && $build_only == no ]]; then
  usage_error "--out requires --build-only"
fi
if [[ $build_only == yes ]]; then
  [[ -z $bundle_opt ]] || usage_error "--build-only cannot be used with --bundle"
  [[ -z $from_config_opt ]] || usage_error "--from-config cannot be used with --build-only"
  [[ -z $data_path_opt && -z $default_voice_opt && -z $default_language_opt ]] || usage_error "runtime/config options cannot be used with --build-only"
fi

voicegod_bin=
if [[ -n $voicegod_opt ]]; then voicegod_bin=$(resolve_validation_binary --voicegod "$voicegod_opt"); fi
plugin_bin=
if [[ -n $voicego_plugin_opt ]]; then plugin_bin=$(resolve_validation_binary --voicego-plugin "$voicego_plugin_opt"); fi

bundle=
repo_root=
work_dir=
work_dir_owned=no
planned_build_out=
example_file=
license_files=()
bundle_libs=()
BUILD_ARGS=()

if [[ -n $bundle_opt ]]; then
  bundle_abs=$(path_abs "$bundle_opt")
  [[ -d $bundle_abs ]] || die "bundle directory not found: $bundle_opt"
  bundle=$(cd -- "$bundle_abs" && pwd)
  verify_bundle "$bundle"
  shopt -s nullglob
  license_files=("$bundle"/*-LICENSE.txt)
  bundle_libs=("$bundle"/lib/*)
  shopt -u nullglob
  ((${#license_files[@]} > 0)) || die "bundle contains no *-LICENSE.txt license files"
  [[ -f $bundle/lib/libRHVoice.so.5 ]] || die "bundle is missing lib/libRHVoice.so.5"
else
  resolve_source_repo
  check_source_tools
  if [[ $build_only == yes ]]; then
    out_plan=${out_opt:-"$repo_root/build/rhvoice-bundle"}
    planned_build_out=$(path_abs "$out_plan")
    build_bundle_command "$planned_build_out"
    if [[ $dry_run == yes ]]; then
      info "Dry run: no files will be written and no build commands will be run."
      [[ -n $work_dir_opt ]] && info "Work directory: $(path_abs "$work_dir_opt")"
      printf 'Build: would run'; printf ' %q' "${BUILD_ARGS[@]}"; printf '\n'
      exit 0
    fi
    if [[ -n $work_dir_opt ]]; then
      work_dir=$(path_abs "$work_dir_opt")
      if [[ -e $work_dir && ! -d $work_dir ]]; then die "--work-dir exists and is not a directory: $work_dir"; fi
      mkdir -p -- "$work_dir" || die "cannot create work directory: $work_dir"
      work_dir=$(cd -- "$work_dir" && pwd)
    fi
    if ! (cd -- "$repo_root" && "${BUILD_ARGS[@]}"); then
      printf 'error: build_bundle.py failed\n' >&2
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
      if [[ -e $work_dir_opt && ! -d $work_dir_opt ]]; then die "--work-dir exists and is not a directory: $work_dir_opt"; fi
      mkdir -p -- "$planned_work_dir" || die "cannot create work directory: $planned_work_dir"
      work_dir=$(cd -- "$planned_work_dir" && pwd)
      work_dir_owned=no
    fi
  else
    if [[ $dry_run == yes ]]; then
      work_dir="$cache_root/rhvoice-work.XXXXXX"
    else
      base_dir=
      if mkdir -p -- "$cache_root" 2>/dev/null; then base_dir=$cache_root; else base_dir="$repo_root/build"; mkdir -p -- "$base_dir" || die "cannot create build working base: $base_dir"; fi
      work_dir=$(mktemp -d --tmpdir="$base_dir" rhvoice-work.XXXXXX) || die "cannot create working directory under $base_dir"
      work_dir_owned=yes
    fi
  fi

  planned_build_out="$work_dir/bundle"
  if [[ $dry_run == yes ]]; then
    example_file="$repo_root/cmd/voicego-engine-rhvoice/rhvoice.example.toml"
    [[ -f $example_file ]] || die "missing example config in repo: $example_file"
  else
    build_bundle_command "$planned_build_out"
    if ! (cd -- "$repo_root" && "${BUILD_ARGS[@]}"); then
      printf 'error: build_bundle.py failed\n' >&2
      if [[ -n $work_dir && -d $work_dir ]]; then warn "work directory preserved: $work_dir"; fi
      exit 1
    fi
    bundle=$planned_build_out
    verify_bundle "$bundle"
    example_file="$bundle/rhvoice.example.toml"
    shopt -s nullglob
    license_files=("$bundle"/*-LICENSE.txt)
    bundle_libs=("$bundle"/lib/*)
    shopt -u nullglob
    ((${#license_files[@]} > 0)) || die "bundle contains no *-LICENSE.txt license files"
    [[ -f $bundle/lib/libRHVoice.so.5 ]] || die "bundle is missing lib/libRHVoice.so.5"
  fi
fi

if [[ -z $example_file ]]; then
  example_file="$bundle/rhvoice.example.toml"
fi

trap cleanup_and_rollback EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

if [[ -z $voicegod_bin ]]; then voicegod_bin=$(command -v voicegod 2>/dev/null || true); fi
if [[ -z $plugin_bin ]]; then plugin_bin=$(command -v voicego-plugin 2>/dev/null || true); fi

engine_conf_exists=no
if [[ -e $engine_conf || -L $engine_conf ]]; then
  if [[ -d $engine_conf ]]; then die "engine config path is a directory: $engine_conf"; fi
  engine_conf_exists=yes
fi
check_not_directory "$root_conf"
check_not_directory "$plugin_link"
check_not_directory "$plugin_file"
check_ancestor_dir "$root_conf"
check_ancestor_dir "$engine_conf"
check_ancestor_dir "$plugin_link"
check_ancestor_dir "$plugin_file"
check_directory_or_absent "$plugin_dir"
check_directory_or_absent "$plugin_lib_dir"
check_ancestor_dir "$plugin_lib_dir"

check_plugin_permissions "$plugin_root"
check_plugin_permissions "$plugin_dir"

# Preflight the bundle plugin's shared-library dependencies before writing.
if [[ -n $bundle ]]; then
  bundle_plugin="$bundle/voicego-engine-rhvoice"
else
  bundle_plugin="$planned_build_out/voicego-engine-rhvoice"
fi
if [[ $dry_run == no ]]; then
  rhvoice_runtime_preflight "$bundle_plugin" "$bundle/lib"
fi

existing_data_path=
existing_voice=
existing_lang=
if [[ $engine_conf_exists == yes ]]; then
  fields=$(rhvoice_existing_fields "$engine_conf") || exit 1
  IFS=$'\t' read -r existing_data_path existing_voice existing_lang <<<"$fields"
  if [[ -n $data_path_opt || -n $default_voice_opt || -n $default_language_opt ]]; then
    warn "engine config already exists; ignoring --data-path/--default-voice/--default-language and leaving it untouched: $engine_conf"
  fi
  if [[ -n $existing_data_path ]]; then
    data_path=$existing_data_path
  else
    data_path=/usr/share/RHVoice
  fi
else
  if [[ -n $data_path_opt ]]; then
    data_path_abs=$(path_abs "$data_path_opt")
    if [[ ! -d $data_path_abs ]]; then
      print_rhvoice_data_remediation "$data_path_abs"
      die "--data-path is not a directory: $data_path_opt"
    fi
    data_path=$(cd -- "$data_path_abs" && pwd -P)
  else
    data_path=/usr/share/RHVoice
    if [[ ! -d $data_path ]]; then
      print_rhvoice_data_remediation "$data_path"
      die "RHVoice voice data not found at $data_path; install the voice packages or pass --data-path DIR"
    fi
  fi
fi

if [[ ! -d $data_path || ! -d $data_path/voices || ! -d $data_path/languages ]]; then
  print_rhvoice_data_remediation "$data_path"
  die "RHVoice data directory is incomplete: $data_path"
fi
if [[ -z $(find "$data_path/voices" -type f -name voice.info -print -quit 2>/dev/null || true) ]]; then
  print_rhvoice_data_remediation "$data_path"
  die "no RHVoice voices found under $data_path/voices"
fi

if [[ $engine_conf_exists == yes ]]; then
  if ! scan_out=$(scan_voices existing "$data_path" "$existing_voice" "$existing_lang"); then
    exit 1
  fi
  IFS=$'\t' read -r effective_voice effective_lang <<<"$scan_out"
else
  if ! scan_out=$(scan_voices fresh "$data_path" "$default_voice_opt" "$default_language_opt"); then
    exit 1
  fi
  IFS=$'\t' read -r effective_voice effective_lang <<<"$scan_out"
  if [[ -z $default_voice_opt && $effective_voice != Irina ]]; then
    info "Selected default voice: $effective_voice (language $effective_lang)"
  fi
fi

if [[ $engine_conf_exists == no ]]; then
  if ! rhvoice_config_tool check "$example_file" "$engine_conf" "$data_path" "$effective_voice" "$effective_lang" >/dev/null; then
    exit 1
  fi
fi

seed_path=
if ! root_action=$(inspect_root_config "$root_conf" ""); then exit 1; fi
if [[ $root_action == no_seed ]]; then
  if [[ -n $from_config_opt ]]; then
    seed_path=$(path_abs "$from_config_opt")
    if [[ ! -f $seed_path ]]; then die "--from-config seed not found or not a regular file: $from_config_opt"; fi
    if ! root_action=$(inspect_root_config "$root_conf" "$seed_path"); then exit 1; fi
  else
    system_seed=/etc/voicego/voicego.toml
    if [[ -f $system_seed && -r $system_seed ]]; then
      seed_path=$system_seed
      if ! root_action=$(inspect_root_config "$root_conf" "$seed_path"); then exit 1; fi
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
case $root_action in
  append|seed_append|seed_rhvoice) reject_symlinked_root_config ;;
esac

if [[ $dry_run == yes ]]; then
  planned_backup=$(compute_backup_dir)
  info "Dry run: no files will be written and no validation/build commands will be run."
  if [[ -n $bundle ]]; then
    info "Source: verified bundle $bundle"
  else
    build_bundle_command "$planned_build_out"
    printf 'Build: would run'; printf ' %q' "${BUILD_ARGS[@]}"; printf '\n'
    info "Source: would verify built bundle $planned_build_out"
  fi
  info "RHVoice runtime:"
  info "  data path: $data_path"
  info "  default voice: $effective_voice (language $effective_lang)"
  if [[ $dry_run == no ]]; then
    info "  libraries: ldd preflight passed for $bundle_plugin"
  else
    info "  libraries: ldd preflight would be run for $bundle_plugin"
  fi
  info "Paths:"
  info "  plugin root: $plugin_root"
  info "  plugin dir: $plugin_dir"
  info "  plugin: $plugin_file (0755)"
  info "  plugin activation: $plugin_link -> $plugin_link_target"
  if ((${#bundle_libs[@]} > 0)); then
    for lib in "${bundle_libs[@]}"; do
      [[ -f $lib ]] || continue
      info "  library: $plugin_lib_dir/${lib##*/} (0644)"
    done
  else
    info "  libraries: bundle lib/* -> $plugin_lib_dir (0644)"
  fi
  if ((${#license_files[@]} > 0)); then
    for lic in "${license_files[@]}"; do
      info "  license: $data_dir/${lic##*/} (0644)"
    done
  else
    info "  licenses: *-LICENSE.txt from built bundle -> $data_dir (0644)"
  fi
  if [[ $engine_conf_exists == yes ]]; then
    info "  engine config: $engine_conf (leave untouched; already exists)"
  else
    info "  engine config: $engine_conf (generate from $example_file; data_path=$data_path, default_voice=$effective_voice, default_language=$effective_lang)"
  fi
  case $root_action in
    existing_rhvoice) info "  root config: $root_conf (leave untouched; rhvoice engine entry already present)" ;;
    append) info "  root config: $root_conf (append rhvoice engine stanza at EOF; validate then rename)" ;;
    seed_append) info "  root config: $root_conf (create from seed $seed_path and append rhvoice engine stanza)" ;;
    seed_rhvoice) info "  root config: $root_conf (create from seed $seed_path; seed already has rhvoice entry)" ;;
    *) die "internal error: unexpected root config action $root_action" ;;
  esac
  if [[ -n $voicegod_bin ]]; then
    info "  validation: would run $voicegod_bin -lint -config <candidate>"
  else
    info "  validation: voicegod not found; -lint validation would be skipped with a warning"
  fi
  if [[ -n $plugin_bin ]]; then
    info "  validation: would run $plugin_bin check $plugin_file --config $engine_conf"
  elif [[ -n $repo_root ]] && command -v go >/dev/null 2>&1; then
    info "  validation: voicego-plugin not found; would run go run ./cmd/voicego-plugin check ..."
  else
    info "  validation: voicego-plugin not found; plugin check would be skipped with a warning"
  fi
  info "  backup dir (if changes are needed): $planned_backup"
  info "Dry run complete: nothing was written."
  exit 0
fi

engine_conf_created=no

stage_libraries
stage_plugin
stage_licenses
stage_engine_config
stage_root_config
rhvoice_runtime_preflight "$plugin_file" "$plugin_lib_dir"
verify_installed "$engine_conf_created"
run_plugin_check

info "Installation complete."
if [[ $backup_created == yes ]]; then
  info "Backup: $backup_dir"
  info "Manual rollback: restore files listed as existed=yes in $backup_dir/manifest.tsv from $backup_dir/files/<path-without-leading-slash>; delete files listed as existed=no."
else
  info "No files changed."
fi
info "RHVoice configuration: data_path=$data_path, default_voice=$effective_voice, default_language=$effective_lang"
info "Note: bundled RHVoice runtime libraries are installed in the plugin's private lib directory and resolved through the plugin RUNPATH without LD_LIBRARY_PATH."
info "Manual next step: restart your voicego user service when convenient; no service was started, stopped or reloaded and no audio was played."
if [[ $work_dir_owned == yes && -n $work_dir && -d $work_dir ]]; then
  if rm -rf -- "$work_dir"; then work_dir_owned=no; else warn "could not remove temporary work directory: $work_dir"; fi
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
    if [[ -d $target ]]; then return 0; fi
    die "path is a broken or non-directory symlink: $target"
  fi
  if [[ -e $target ]]; then
    if [[ -d $target ]]; then return 0; fi
    die "path exists and is not a directory: $target"
  fi
  cur=$target
  while [[ ! -e $cur && ! -L $cur ]]; do
    missing=("$cur" "${missing[@]}")
    parent=$(path_parent_dir "$cur")
    if [[ $parent == "$cur" ]]; then break; fi
    cur=$parent
  done
  if [[ ! -d $cur ]]; then
    if [[ -L $cur ]]; then die "path is a broken or non-directory symlink: $cur"; fi
    die "path exists and is not a directory: $cur"
  fi
  local dir
  for dir in "${missing[@]}"; do
    if ! mkdir -m "$mode" -- "$dir"; then die "cannot create directory: $dir"; fi
    created_dirs+=("$dir")
    rollback_armed=yes
  done
}

ensure_backup() {
  if [[ $backup_created == yes ]]; then return 0; fi
  local backups_parent="$state_root/backups"
  make_tracked_dir "$backups_parent" 0755
  local base candidate suffix=1
  base=$(compute_backup_dir)
  candidate=$base
  while [[ -e $candidate || -L $candidate ]]; do
    suffix=$((suffix + 1))
    candidate="${base}-${suffix}"
  done
  if ! mkdir -m 0700 -- "$candidate"; then die "cannot create backup directory: $candidate"; fi
  backup_dir=$candidate
  created_dirs+=("$backup_dir")
  backup_created=yes
  rollback_armed=yes
  info "Backup directory: $backup_dir"
}

record_path() {
  local target=$1
  if [[ -n ${recorded_paths["$target"]:-} ]]; then return 0; fi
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
  printf '%s\t%s\t%s\n' "$existed" "$mode" "$target" >> "$backup_dir/manifest.tsv" || die "cannot record backup manifest entry for $target"
  recorded_paths["$target"]=1
  changed_paths+=("$target")
}

put_file() {
  local source=$1 target=$2 mode=$3
  if [[ -d $target && ! -L $target ]]; then die "target path is a directory: $target"; fi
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
  tmp=$(mktemp "$parent/.rhvoice.XXXXXX") || die "cannot create temporary file in $parent"
  if ! install -m "$mode" -- "$source" "$tmp" || ! mv -fT -- "$tmp" "$target"; then
    rm -f -- "$tmp"
    die "cannot install $target"
  fi
  info "installed: $target (mode $mode)"
}

put_symlink() {
  local target=$1 link_target=$2
  if [[ -d $target && ! -L $target ]]; then die "target path is a directory: $target"; fi
  local parent
  parent=$(path_parent_dir "$target")
  make_tracked_dir "$parent" 0755
  if [[ -L $target && $(readlink -- "$target") == "$link_target" ]]; then
    info "unchanged: $target"
    return 0
  fi
  record_path "$target"
  local tmpdir
  tmpdir=$(mktemp -d "$parent/.rhvoice-link.XXXXXX") || die "cannot create temporary directory in $parent"
  if ! ln -s -- "$link_target" "$tmpdir/link" || ! mv -fT -- "$tmpdir/link" "$target"; then
    rm -rf -- "$tmpdir"
    die "cannot install symlink $target"
  fi
  rmdir -- "$tmpdir" || die "cannot remove temporary directory $tmpdir"
  info "installed: $target -> $link_target"
}

stage_plugin() {
  make_tracked_dir "$plugin_dir" 0755
  put_file "$bundle/voicego-engine-rhvoice" "$plugin_file" 0755
  put_symlink "$plugin_link" "$plugin_link_target"
}

stage_libraries() {
  local lib
  make_tracked_dir "$plugin_lib_dir" 0755
  if ((${#bundle_libs[@]} == 0)); then
    shopt -s nullglob
    bundle_libs=("$bundle"/lib/*)
    shopt -u nullglob
  fi
  for lib in "${bundle_libs[@]}"; do
    [[ -f $lib && ! -L $lib ]] || die "bundle library is not a regular file: $lib"
    put_file "$lib" "$plugin_lib_dir/${lib##*/}" 0644
  done
}

stage_licenses() {
  make_tracked_dir "$data_dir" 0755
  local lic base
  for lic in "${license_files[@]}"; do
    base=${lic##*/}
    put_file "$lic" "$data_dir/$base" 0644
  done
}

stage_engine_config() {
  if [[ -e $engine_conf || -L $engine_conf ]]; then
    warn "engine config already exists; leaving byte-for-byte untouched: $engine_conf"
    return 0
  fi
  local parent tmp
  parent=$(path_parent_dir "$engine_conf")
  make_tracked_dir "$parent" 0755
  tmp=$(mktemp "$parent/.rhvoice-engine.XXXXXX") || die "cannot create temporary engine config in $parent"
  if ! rhvoice_config_tool write "$example_file" "$engine_conf" "$data_path" "$effective_voice" "$effective_lang" "$tmp" >/dev/null; then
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

reject_symlinked_root_config() {
  if [[ -L $root_conf ]]; then
    local target
    target=$(readlink -- "$root_conf" 2>/dev/null) || target='?'
    die "refusing to modify symlinked root config: $root_conf -> $target; update the target config directly or replace the symlink with a regular file"
  fi
}

stage_root_config() {
  case $root_action in
    existing_rhvoice)
      info "unchanged: $root_conf (rhvoice engine entry already present)"
      return 0
      ;;
    append|seed_append|seed_rhvoice) ;;
    *) die "internal error: unexpected root config action $root_action" ;;
  esac
  reject_symlinked_root_config
  make_tracked_dir "$config_root" 0755
  local source=$root_conf mode=0644 tmp
  if [[ $root_action == seed_append || $root_action == seed_rhvoice ]]; then
    source=$seed_path
  else
    mode=$(stat -Lc '%a' -- "$root_conf") || die "cannot read mode of $root_conf"
  fi
  tmp=$(mktemp "$config_root/.rhvoice-voicego.XXXXXX") || die "cannot create temporary root config in $config_root"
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
      if [[ -n $lint_out ]]; then printf '%s\n' "$lint_out" | tail -n 5 >&2; fi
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
    info "updated: $root_conf (appended rhvoice engine stanza)"
  else
    info "created: $root_conf from seed $seed_path"
  fi
}

verify_installed() {
  local engine_was_created=$1
  python3 - "$plugin_dir" "$plugin_lib_dir" "$plugin_link" "$data_dir" "$engine_conf" "$engine_was_created" "$data_path" "$effective_voice" "$effective_lang" "$bundle/plugin.json" "${license_files[@]}" <<'PY'
import hashlib
import json
import os
import stat
import sys
import tomllib
from pathlib import Path, PurePosixPath

plugin_dir = Path(sys.argv[1])
plugin_lib_dir = Path(sys.argv[2])
plugin_link = Path(sys.argv[3])
data_dir = Path(sys.argv[4])
engine_conf = Path(sys.argv[5])
engine_created = sys.argv[6] == "yes"
data_path = sys.argv[7]
voice = sys.argv[8]
lang = sys.argv[9]
manifest_path = Path(sys.argv[10])
license_sources = [Path(arg) for arg in sys.argv[11:]]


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


def check_digest(path, rel, meta):
    try:
        want_hash = meta["sha256"]
        want_size = meta["size"]
        want_mode = int(meta["mode"], 8)
    except (KeyError, TypeError, ValueError):
        fail(f"invalid manifest entry for {rel}")
    st = path.lstat()
    if st.st_size != want_size:
        fail(f"installed size mismatch for {rel}: {st.st_size}, expected {want_size}")
    if stat.S_IMODE(st.st_mode) != want_mode:
        fail(f"installed mode mismatch for {rel}: {oct(stat.S_IMODE(st.st_mode))}, expected {oct(want_mode)}")
    digest = hashlib.sha256()
    try:
        with path.open("rb") as fh:
            for chunk in iter(lambda: fh.read(1024 * 1024), b""):
                digest.update(chunk)
    except OSError as exc:
        fail(f"cannot hash installed file {path}: {exc}")
    if digest.hexdigest() != want_hash:
        fail(f"installed digest mismatch for {rel}")


try:
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
    fail(f"cannot read verified manifest {manifest_path}: {exc}")
files_meta = manifest.get("files") if isinstance(manifest, dict) else None
if not isinstance(files_meta, dict):
    fail("verified manifest has no files mapping")

bin_rel = "voicego-engine-rhvoice"
if bin_rel not in files_meta:
    fail(f"manifest does not list {bin_rel}")
check_file(plugin_dir / bin_rel, mode_required=0o755, executable=True, nonempty=True)
check_digest(plugin_dir / bin_rel, bin_rel, files_meta[bin_rel])
check_dir(plugin_dir, "plugin directory")
check_dir(plugin_lib_dir, "plugin library directory")
lib_entries = {rel: meta for rel, meta in files_meta.items() if rel.startswith("lib/")}
if "lib/libRHVoice.so.5" not in lib_entries:
    fail("manifest does not list lib/libRHVoice.so.5")
for rel, meta in sorted(lib_entries.items()):
    parts = PurePosixPath(rel).parts
    if len(parts) != 2 or parts[0] != "lib":
        fail(f"unsupported bundled library path in manifest: {rel}")
    installed_lib = plugin_lib_dir / parts[1]
    check_file(installed_lib, mode_required=0o644, nonempty=True)
    check_digest(installed_lib, rel, meta)
for entry in sorted(plugin_lib_dir.iterdir()):
    try:
        st = entry.lstat()
    except OSError as exc:
        fail(f"cannot stat plugin library entry {entry}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"unexpected non-regular entry in plugin library directory: {entry}")
    if st.st_mode & 0o022:
        fail(f"plugin library entry is group/world-writable: {entry}")

if not license_sources:
    fail("no license files were part of the bundle")
for src in license_sources:
    check_file(data_dir / src.name, mode_required=0o644, nonempty=True)
check_dir(data_dir, "data directory")

expected_link_target = f"{plugin_dir.name}/{bin_rel}"
try:
    link_st = plugin_link.lstat()
except OSError as exc:
    fail(f"cannot stat plugin activation symlink {plugin_link}: {exc}")
if not stat.S_ISLNK(link_st.st_mode):
    fail(f"plugin activation path is not a symlink: {plugin_link}")
actual_link_target = os.readlink(plugin_link)
if actual_link_target != expected_link_target:
    fail(f"plugin activation symlink {plugin_link} points to {actual_link_target!r}, expected {expected_link_target!r}")
check_dir(plugin_link.parent, "plugin root directory")
try:
    resolved_link = plugin_link.resolve(strict=True)
    resolved_binary = (plugin_dir / bin_rel).resolve(strict=True)
except OSError as exc:
    fail(f"cannot resolve plugin activation symlink {plugin_link}: {exc}")
if resolved_link != resolved_binary:
    fail(f"plugin activation symlink {plugin_link} resolves to {resolved_link}, expected {resolved_binary}")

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
    if doc.get("data_path") != data_path:
        fail("engine config has wrong data_path")
    if doc.get("default_voice") != voice:
        fail("engine config has wrong default_voice")
    if doc.get("default_language") != lang:
        fail("engine config has wrong default_language")
PY
}

run_plugin_check() {
  local out rc=0
  if [[ -n $plugin_bin ]]; then
    out=$(VOICEGO_PLUGIN_CONFIG="$engine_conf" timeout 60s "$plugin_bin" check "$plugin_file" --config "$engine_conf" 2>&1) || rc=$?
    if [[ $rc -ne 0 ]]; then
      if [[ -n $out ]]; then printf '%s\n' "$out" | tail -n 5 >&2; fi
      die "voicego-plugin check failed (exit $rc)"
    fi
    info "plugin check passed: voicego-plugin check"
    return 0
  fi
  if [[ -n $repo_root ]] && command -v go >/dev/null 2>&1; then
    out=$(cd -- "$repo_root" && VOICEGO_PLUGIN_CONFIG="$engine_conf" timeout 90s go run ./cmd/voicego-plugin check "$plugin_file" --config "$engine_conf" 2>&1) || rc=$?
    if [[ $rc -ne 0 ]]; then
      if [[ -n $out ]]; then printf '%s\n' "$out" | tail -n 5 >&2; fi
      die "voicego-plugin check (go run) failed (exit $rc)"
    fi
    info "plugin check passed: go run ./cmd/voicego-plugin"
    return 0
  fi
  warn "voicego-plugin not found; skipping plugin conformance check"
  return 0
}

# shellcheck disable=SC2329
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
        mkdir -p -- "$dir" || { failed=1; warn "rollback: cannot recreate parent directory for $target"; continue; }
      fi
      tmpdir=$(mktemp -d "$dir/.rhvoice-rollback.XXXXXX") || { failed=1; warn "rollback: cannot create temporary directory in $dir"; continue; }
      if cp -a -- "$src" "$tmpdir/item" && mv -fT -- "$tmpdir/item" "$target"; then
        info "rolled back: $target"
      else
        failed=1
        warn "rollback: failed to restore $target"
      fi
      rm -rf -- "$tmpdir" || true
    else
      if [[ -e $target || -L $target ]]; then
        if rm -f -- "$target"; then info "removed: $target"; else failed=1; warn "rollback: failed to remove $target"; fi
      fi
    fi
  done
  if [[ $failed -eq 0 && $backup_created == yes && -n $backup_dir ]]; then
    if ! rm -rf -- "$backup_dir"; then failed=1; warn "rollback: failed to remove backup directory $backup_dir"; fi
  fi
  for ((i=${#created_dirs[@]} - 1; i >= 0; i--)); do
    dir=${created_dirs[$i]}
    if [[ -d $dir && ! -L $dir ]]; then rmdir -- "$dir" 2>/dev/null || true; fi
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

# shellcheck disable=SC2329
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
