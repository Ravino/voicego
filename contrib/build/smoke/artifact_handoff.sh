#!/usr/bin/env bash
# Deterministic tar wrapping for GitHub Actions artifact handoff.
# actions/upload-artifact does not preserve Unix file modes; tar archives do.
set -euo pipefail

die() {
  echo "artifact_handoff: $*" >&2
  exit 1
}

pack() {
  local src_root="$1"
  local member="$2"
  local archive="$3"
  case "${member}" in
    ""|/*|*..*|*/*) die "invalid member name: ${member}" ;;
  esac
  [ -d "${src_root}/${member}" ] || die "source directory missing: ${src_root}/${member}"
  [ ! -L "${src_root}/${member}" ] || die "source directory is a symlink: ${src_root}/${member}"
  mkdir -p "$(dirname "${archive}")"
  rm -f "${archive}"
  tar \
    --sort=name \
    --mtime='@0' \
    --owner=0 \
    --group=0 \
    --numeric-owner \
    --format=gnu \
    -cf "${archive}" \
    -C "${src_root}" \
    "${member}"
  [ -s "${archive}" ] || die "archive is empty: ${archive}"
}

unpack() {
  local archive="$1"
  local dest="$2"
  local member="$3"
  case "${member}" in
    ""|/*|*..*|*/*) die "invalid member name: ${member}" ;;
  esac
  [ -f "${archive}" ] || die "archive missing: ${archive}"
  [ ! -L "${archive}" ] || die "archive is a symlink: ${archive}"
  local entry
  local listing
  listing="$(tar -tf "${archive}")" || die "failed to list archive: ${archive}"
  while IFS= read -r entry; do
    [ -n "${entry}" ] || die "empty archive entry in ${archive}"
    case "${entry}" in
      "${member}"|"${member}"/*) ;;
      *) die "unexpected archive entry in ${archive}: ${entry}" ;;
    esac
    case "/${entry}/" in
      *"/../"*) die "archive entry escapes destination in ${archive}: ${entry}" ;;
    esac
  done <<< "${listing}"
  mkdir -p "${dest}"
  rm -rf "${dest:?}/${member}"
  tar \
    --extract \
    --file "${archive}" \
    --directory "${dest}" \
    --no-same-owner \
    --preserve-permissions
  [ -d "${dest}/${member}" ] || die "extracted directory missing: ${dest}/${member}"
}

if [ "$#" -lt 1 ]; then
  die "usage: $0 pack SRC_ROOT MEMBER ARCHIVE | unpack ARCHIVE DEST MEMBER"
fi
command="$1"
shift
case "${command}" in
  pack)
    [ "$#" -eq 3 ] || die "pack expects SRC_ROOT MEMBER ARCHIVE"
    pack "$1" "$2" "$3"
    ;;
  unpack)
    [ "$#" -eq 3 ] || die "unpack expects ARCHIVE DEST MEMBER"
    unpack "$1" "$2" "$3"
    ;;
  *)
    die "unknown command: ${command}"
    ;;
esac
