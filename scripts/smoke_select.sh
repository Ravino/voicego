# shellcheck shell=bash
# Shared smoke-catalog selection helpers for scripts/smoke_install_2_8.sh.
# Sourced inside the disposable smoke container; pure bash, no external tools.

SMOKE_ALL_ENGINES="rhvoice espeak espeak-ng piper piper-streaming newfon granit lumen vesper zarya kadet largo tremola"

smoke_engine_archives() {
  local engine="$1" arch="$2" catalog="$3"
  local candidate base
  shopt -s nullglob
  for candidate in "$catalog/${engine}-"*-linux-"${arch}".tar.gz; do
    [ -e "$candidate" ] || continue
    base="$(basename "$candidate")"
    if [ "$engine" = espeak ]; then
      case "$base" in
        espeak-ng-*) continue ;;
      esac
    fi
    if [ "$engine" = piper ]; then
      case "$base" in
        piper-streaming-*) continue ;;
      esac
    fi
    printf '%s\n' "$candidate"
  done
  shopt -u nullglob
}

# Print the first selected engine that has exactly one staged archive for arch.
# Arguments: ARCH CATALOG [SELECTED_ENGINE ...]
smoke_choose_negative_engine() {
  local arch="$1" catalog="$2"
  shift 2
  local -a engines=("$@")
  local engine archive count
  if [ "${#engines[@]}" -eq 0 ]; then
    read -r -a engines <<< "${SMOKE_ALL_ENGINES}"
  fi
  for engine in "${engines[@]}"; do
    [ -n "$engine" ] || continue
    case " ${SMOKE_ALL_ENGINES} " in
      *" ${engine} "*) ;;
      *) continue ;;
    esac
    count=0
    while IFS= read -r archive; do
      [ -n "$archive" ] && count=$((count + 1))
    done < <(smoke_engine_archives "$engine" "$arch" "$catalog")
    if [ "$count" -eq 1 ]; then
      printf '%s\n' "$engine"
      return 0
    fi
  done
  return 1
}
