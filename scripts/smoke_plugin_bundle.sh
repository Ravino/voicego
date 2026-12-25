#!/bin/bash
# Validate an extracted or archived plugin bundle without touching host audio.
set -euo pipefail

archive=""
bundle_dir=""
engine=""
elfcheck=""
work=""
arch="amd64"
skip_ldd=0

usage() {
  echo "usage: $0 --engine NAME --elfcheck PATH (--archive FILE | --dir DIR) [--arch amd64|arm64] [--work DIR] [--skip-ldd]" >&2
  exit 2
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --archive) archive="${2:-}"; shift 2 ;;
    --dir) bundle_dir="${2:-}"; shift 2 ;;
    --engine) engine="${2:-}"; shift 2 ;;
    --elfcheck) elfcheck="${2:-}"; shift 2 ;;
    --arch) arch="${2:-}"; shift 2 ;;
    --work) work="${2:-}"; shift 2 ;;
    --skip-ldd) skip_ldd=1; shift ;;
    -h|--help) usage ;;
    *) echo "smoke_plugin_bundle: unknown argument: $1" >&2; usage ;;
  esac
done
[ -n "$engine" ] || usage
[ -n "$elfcheck" ] || usage
case "$arch" in
  amd64|arm64) ;;
  aarch64) arch="arm64" ;;
  *) usage ;;
esac
if [ -n "$archive" ] && [ -n "$bundle_dir" ]; then usage; fi
if [ -z "$archive" ] && [ -z "$bundle_dir" ]; then usage; fi
[ -x "$elfcheck" ] || { echo "smoke_plugin_bundle: elfcheck not executable: $elfcheck" >&2; exit 1; }

own_work=0
if [ -z "$work" ]; then
  script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
  repo_root="$(cd -- "${script_dir}/.." && pwd)"
  tmp_parent="${TMPDIR:-${TEST_TMP_ROOT:-${VOICEGO_TEST_TMP_ROOT:-${repo_root}/tmp}}}"
  mkdir -p "${tmp_parent}"
  work="$(mktemp -d "${tmp_parent}/vg-bundle.XXXXXX")"
  own_work=1
else
  mkdir -p "$work"
fi
cleanup() {
  if [ "$own_work" = 1 ]; then rm -rf -- "$work"; fi
}
trap cleanup EXIT

if [ -n "$archive" ]; then
  [ -f "$archive" ] || { echo "missing archive: $archive" >&2; exit 1; }
  sidecar="${archive}.sha256"
  [ -f "$sidecar" ] || { echo "missing archive sidecar: $sidecar" >&2; exit 1; }
  ( cd "$(dirname "$archive")" && sha256sum -c --status "$(basename "$sidecar")" )
  # Reject links, special files, absolute paths and parent traversal before extraction.
  tar -tzf "$archive" | while IFS= read -r name; do
    case "$name" in
      /*) echo "unsafe absolute tar path: $name" >&2; exit 1 ;;
    esac
    if printf '%s' "$name" | awk -F/ '{ for (i=1;i<=NF;i++) if ($i=="..") exit 1 }'; then :; else
      echo "unsafe tar path: $name" >&2; exit 1
    fi
  done
  tar -tzvf "$archive" | while IFS= read -r line; do
    type="${line:0:1}"
    case "$type" in
      -|d) ;;
      *) echo "unsafe tar member type '$type': $line" >&2; exit 1 ;;
    esac
  done
  bundle_dir="$work/${engine}-bundle"
  [ ! -e "$bundle_dir" ] || { echo "refusing to reuse $bundle_dir" >&2; exit 1; }
  mkdir -p "$bundle_dir"
  ( umask 022; tar -xzf "$archive" -C "$bundle_dir" --no-same-owner --no-same-permissions )
fi

[ -d "$bundle_dir" ] || { echo "missing bundle dir: $bundle_dir" >&2; exit 1; }
bundle_dir="$(readlink -f "$bundle_dir")"
if find "$bundle_dir" -type l -print -quit | grep -q .; then
  echo "bundle contains symlink: $bundle_dir" >&2; exit 1
fi
if find "$bundle_dir" ! -type f ! -type d -print -quit | grep -q .; then
  echo "bundle contains special file: $bundle_dir" >&2; exit 1
fi
if [ ! -f "$bundle_dir/plugin.json" ] && [ ! -f "$bundle_dir/manifest.json" ]; then
  echo "bundle has neither plugin.json nor manifest.json: $bundle_dir" >&2; exit 1
fi
if [ -L "$bundle_dir/voicego-engine-$engine" ] || [ ! -x "$bundle_dir/voicego-engine-$engine" ]; then
  echo "bundle missing executable engine binary voicego-engine-$engine" >&2; exit 1
fi

"$elfcheck" -engine "$engine" -arch "$arch" "$bundle_dir"

if [ "$skip_ldd" = 1 ]; then
  echo "LDD_SKIPPED engine=$engine"
  exit 0
fi

ldd_check() {
  local file="$1" out line target base
  if ! out="$(env -i PATH="$PATH" LC_ALL=C ldd "$file" 2>&1)"; then
    echo "ldd failed for $file: $out" >&2
    exit 1
  fi
  while IFS= read -r line; do
    case "$line" in
      *"not found"*) echo "unresolved library for $file: $line" >&2; exit 1 ;;
    esac
    case "$line" in
      *"=>"*) ;;
      *) continue ;;
    esac
    target="$(printf '%s\n' "$line" | sed -n 's/.*=>[[:space:]]*\([^ ]*\).*/\1/p')"
    [ -n "$target" ] || continue
    [ -e "$target" ] || { echo "unresolved target for $file: $line" >&2; exit 1; }
    base="$(basename "$target")"
    case "$base" in
      libc.so.*|libm.so.*|libdl.so.*|libpthread.so.*|librt.so.*|libresolv.so.*|libutil.so.*|ld-linux-*)
        continue ;;
    esac
    case "$target" in
      "$bundle_dir"/*) ;;
      *) echo "system library escape for $file: $line" >&2; exit 1 ;;
    esac
  done <<EOF
$out
EOF
}

ldd_check "$bundle_dir/voicego-engine-$engine"
while IFS= read -r lib; do
  ldd_check "$lib"
done < <(find "$bundle_dir" -type f \( -path '*/lib/*.so*' -o -name '*.so' -o -name '*.so.*' \) | sort)
echo "BUNDLE_OK engine=$engine dir=$bundle_dir"
