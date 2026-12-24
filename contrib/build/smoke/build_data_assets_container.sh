#!/usr/bin/env bash
# Build deterministic catalog data assets inside the digest-pinned Debian 11
# builder image (contrib/build/Dockerfile.builder-debian11).
#
# Usage:
#   contrib/build/smoke/build_data_assets_container.sh \
#     --inputs DIR --selection-env FILE --out DIR [--jobs N] [--arch ARCH] \
#     [--force] [--keep-work]
#
# The host mounts the repository read-only at /repo, each resolved pinned
# input root read-only under /inputs/<engine>, and the output/work directories
# writable.  The container runs with --network none --read-only --cap-drop ALL
# and the host uid/gid.  Package versions pinned in the builder Dockerfile are
# verified before the build; a stale or mismatched local image is rebuilt once
# (image preparation uses the host network, the asset build never does).
#
# Outputs match the catalog builder's expected layout:
#   <out>/rhvoice/<asset>-<version>.tar.gz (+ .sha256) + manifest
#   <out>/espeak/...
#   <out>/espeak-ng/...
#   <out>/newfon/...
set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"
LOCK_FILE="$REPO_ROOT/contrib/build/builder-images.lock"
DOCKERFILE="$REPO_ROOT/contrib/build/Dockerfile.builder-debian11"

die() { printf 'ERROR: %s\n' "$*" >&2; exit 2; }
usage() { sed -n '2,18p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

INSIDE=0
INPUTS=""
SELECTION_ENV=""
OUT=""
ARCH="amd64"
JOBS="$(nproc 2>/dev/null || echo 4)"
FORCE=0
KEEP_WORK=0

while [ "$#" -gt 0 ]; do
    case "$1" in
        --inside) INSIDE=1; shift ;;
        --inputs) [ "$#" -ge 2 ] || die "--inputs needs a value"; INPUTS="$2"; shift 2 ;;
        --selection-env) [ "$#" -ge 2 ] || die "--selection-env needs a value"; SELECTION_ENV="$2"; shift 2 ;;
        --out) [ "$#" -ge 2 ] || die "--out needs a value"; OUT="$2"; shift 2 ;;
        --arch) [ "$#" -ge 2 ] || die "--arch needs a value"; ARCH="$2"; shift 2 ;;
        --jobs) [ "$#" -ge 2 ] || die "--jobs needs a value"; JOBS="$2"; shift 2 ;;
        --force) FORCE=1; shift ;;
        --keep-work) KEEP_WORK=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown option: $1 (try --help)" ;;
    esac
done
case "$ARCH" in amd64|arm64) ;; *) die "unsupported arch: $ARCH" ;; esac
case "$JOBS" in ''|*[!0-9]*|0) die "--jobs must be a positive integer" ;; esac

if [ "$INSIDE" = 1 ]; then
    # Container side.  Paths are fixed by the host-side bind mounts.
    [ -d /repo/scripts ] || die "container missing /repo mount"
    for engine in rhvoice espeak espeak-ng newfon; do
        [ -d "/inputs/${engine}" ] || die "container missing /inputs/${engine}"
    done
    [ -d /out ] || die "container missing /out"
    for var in RHVOICE_SOURCE_URL RHVOICE_SOURCE_REVISION \
               ESPEAK_SOURCE_URL ESPEAK_SOURCE_REVISION \
               ESPEAK_NG_SOURCE_URL ESPEAK_NG_SOURCE_REVISION \
               NEWFON_SOURCE_URL NEWFON_SOURCE_REVISION; do
        [ -n "${!var:-}" ] || die "container missing ${var}"
    done
    export HOME=/work/home TMPDIR=/work/tmp XDG_CACHE_HOME=/work/cache \
        LC_ALL=C.UTF-8 LANG=C.UTF-8 TZ=UTC SOURCE_DATE_EPOCH=0 \
        PYTHONDONTWRITEBYTECODE=1
    mkdir -p "$HOME" "$TMPDIR" "$XDG_CACHE_HOME" \
        /work/espeak-ng-stage /work/espeak-ng-work \
        /out/rhvoice /out/espeak /out/espeak-ng /out/newfon

    python3 -B /repo/scripts/build_rhvoice_data_assets.py \
        --input /inputs/rhvoice \
        --source-url "${RHVOICE_SOURCE_URL}" \
        --source-revision "${RHVOICE_SOURCE_REVISION}" \
        --out-dir /out/rhvoice \
        --manifest-out /out/rhvoice/rhvoice-data-manifest.json
    python3 -B /repo/scripts/build_espeak_data_asset.py \
        --input /inputs/espeak \
        --source-url "${ESPEAK_SOURCE_URL}" \
        --source-revision "${ESPEAK_SOURCE_REVISION}" \
        --out-dir /out/espeak \
        --manifest-out /out/espeak/espeak-data-manifest.json
    bash /repo/scripts/build_espeak_ng_native.sh \
        --source /inputs/espeak-ng \
        --stage /work/espeak-ng-stage \
        --work-dir /work/espeak-ng-work \
        --source-date-epoch 0 \
        --jobs "${JOBS}" \
        --force
    python3 -B /repo/scripts/build_espeak_ng_data_asset.py \
        --input /work/espeak-ng-stage/share/espeak-ng-data \
        --source-url "${ESPEAK_NG_SOURCE_URL}" \
        --source-revision "${ESPEAK_NG_SOURCE_REVISION}" \
        --out-dir /out/espeak-ng \
        --manifest-out /out/espeak-ng/espeak-ng-data-manifest.json
    python3 -B /repo/contrib/build/smoke/build_newfon_data_payload.py \
        --input /inputs/newfon \
        --out-dir /work/newfon-payload \
        --work-dir /work/newfon-work
    python3 -B /repo/scripts/build_newfon_data_asset.py \
        --input /work/newfon-payload \
        --source-url "${NEWFON_SOURCE_URL}" \
        --source-revision "${NEWFON_SOURCE_REVISION}" \
        --out-dir /out/newfon \
        --manifest-out /out/newfon/newfon-rulex-data-manifest.json
    for manifest in \
        /out/rhvoice/rhvoice-data-manifest.json \
        /out/espeak/espeak-data-manifest.json \
        /out/espeak-ng/espeak-ng-data-manifest.json \
        /out/newfon/newfon-rulex-data-manifest.json; do
        test -s "${manifest}"
    done
    exit 0
fi

[ -n "$INPUTS" ] || die "--inputs is required"
[ -d "$INPUTS" ] || die "--inputs is not a directory: $INPUTS"
INPUTS="$(cd "$INPUTS" && pwd)"
[ -n "$SELECTION_ENV" ] || die "--selection-env is required"
[ -f "$SELECTION_ENV" ] || die "missing selection env: $SELECTION_ENV"
SELECTION_ENV="$(cd "$(dirname "$SELECTION_ENV")" && pwd)/$(basename "$SELECTION_ENV")"
[ -n "$OUT" ] || die "--out is required"
[ -f "$LOCK_FILE" ] || die "missing builder lock file: $LOCK_FILE"
[ -f "$DOCKERFILE" ] || die "missing builder Dockerfile: $DOCKERFILE"
command -v docker >/dev/null 2>&1 || die "docker CLI not found"
docker info >/dev/null 2>&1 || die "cannot reach the Docker daemon"
HOST_ARCH_RAW="$(docker info --format '{{.Architecture}}' 2>/dev/null || true)"
case "$HOST_ARCH_RAW" in
    x86_64|amd64) HOST_ARCH=amd64 ;;
    aarch64|arm64) HOST_ARCH=arm64 ;;
    *) die "unsupported Docker daemon architecture: ${HOST_ARCH_RAW:-unknown}" ;;
esac
[ "$ARCH" = "$HOST_ARCH" ] || die "requested --arch $ARCH does not match Docker daemon architecture $HOST_ARCH"

# Load the resolver selection environment and validate its input directories.
set -a
# shellcheck disable=SC1090
. "$SELECTION_ENV"
set +a
for engine in rhvoice espeak espeak-ng newfon; do
    prefix="$(printf '%s' "$engine" | tr 'a-z-' 'A-Z_')"
    input_var="${prefix}_DATA_INPUT"
    input_dir="${!input_var:-}"
    [ -n "$input_dir" ] || die "selection env is missing ${input_var}"
    [ -d "$input_dir" ] || die "${input_var} is not a directory: $input_dir"
    input_dir="$(cd "$input_dir" && pwd)"
    case "$input_dir" in
        *:*|*,*) die "${input_var} path contains unsupported characters: $input_dir" ;;
    esac
    printf -v "MOUNT_INPUT_${prefix}" '%s' "$input_dir"
    for suffix in SOURCE_URL SOURCE_REVISION; do
        name="${prefix}_${suffix}"
        [ -n "${!name:-}" ] || die "selection env is missing ${name}"
    done
done

OUT_ABS="$(python3 - "$OUT" "$REPO_ROOT" <<'PY_OUT'
import os, sys
out = os.path.abspath(sys.argv[1])
repo = os.path.realpath(sys.argv[2])
if out == "/" or out == repo or repo.startswith(out.rstrip("/") + "/"):
    raise SystemExit(f"refusing unsafe --out path: {out}")
if os.path.realpath(out) == os.path.realpath(os.path.join(repo, "build")):
    raise SystemExit(f"refusing --out build root: {out}")
print(out)
PY_OUT
)" || die "unsafe --out path: $OUT"
OUT="$OUT_ABS"
if [ -e "$OUT" ] || [ -L "$OUT" ]; then
    if [ -L "$OUT" ] || [ ! -d "$OUT" ]; then die "--out must be a real directory: $OUT"; fi
    if [ -n "$(ls -A "$OUT" 2>/dev/null)" ]; then
        [ "$FORCE" = 1 ] || die "--out exists and is not empty (pass --force to replace): $OUT"
        rm -rf -- "$OUT"
    fi
fi
mkdir -p "$OUT"
mkdir -p "$(dirname "$OUT")"
WORK="$(mktemp -d "$(dirname "$OUT")/.data-assets-work.XXXXXX")"
chmod 700 "$WORK"
CHECK_DIR="$WORK/check"
mkdir -p "$CHECK_DIR"
cleanup() {
    if [ "$KEEP_WORK" = 1 ]; then
        printf 'kept work directory: %s\n' "$WORK" >&2
    else
        rm -rf -- "$WORK"
    fi
}
trap cleanup EXIT INT TERM HUP

# Validate the builder lock and extract image pins.
lock_vals="$(python3 - "$LOCK_FILE" "$ARCH" <<'PY_LOCK'
import json, sys
lock_path, arch = sys.argv[1:3]
doc = json.load(open(lock_path, encoding="utf-8"))
if doc.get("schema") != 2:
    raise SystemExit(f"unsupported builder lock schema: {doc.get('schema')!r}")
b = (doc.get("builders") or {}).get(arch)
if not isinstance(b, dict):
    raise SystemExit(f"builder lock has no entry for arch {arch!r}")
g = b.get("go") or {}
for key in ("tag", "dockerfile", "base_image", "base_digest", "distro", "platform", "glibc"):
    if not b.get(key):
        raise SystemExit(f"lock builders.{arch}.{key} is missing")
for key in ("url", "sha256", "size", "version", "arch"):
    if not g.get(key):
        raise SystemExit(f"lock builders.{arch}.go.{key} is missing")
print("\t".join([
    b["tag"], b["dockerfile"], b["base_image"], b["base_digest"],
    b["platform"], b["distro"], b["glibc"],
    g["version"], g["sha256"], str(g["size"]), g["url"], g["arch"],
]))
PY_LOCK
)" || die "builder lock validation failed"
IFS=$'\t' read -r IMAGE DOCKERFILE_REL BASE_IMAGE BASE_DIGEST PLATFORM DISTRO GLIBC \
    LOCK_GO_VERSION GO_SHA256 GO_SIZE GO_URL GO_ARCH <<< "$lock_vals"
[ "$DOCKERFILE_REL" = "contrib/build/Dockerfile.builder-debian11" ] || die "unexpected lock dockerfile path: $DOCKERFILE_REL"
[ "$PLATFORM" = "linux/$ARCH" ] || die "unexpected lock platform: $PLATFORM"
[ "$DISTRO" = "debian11" ] && [ "$GLIBC" = "2.31" ] || die "unexpected lock distro/glibc"
[ "$GO_ARCH" = "$ARCH" ] || die "unexpected lock Go arch: $GO_ARCH"
case "$GO_SHA256" in ???????????????????????????????????????????????????????????????? ) ;; *) die "invalid Go sha256 in lock" ;; esac
case "$GO_SIZE" in ''|*[!0-9]*) die "invalid Go size in lock" ;; esac
grep -Fq 'ARG BASE_IMAGE=' "$DOCKERFILE" || die "Dockerfile BASE_IMAGE is not parameterized"
grep -Fq 'ARG BASE_DIGEST=' "$DOCKERFILE" || die "Dockerfile BASE_DIGEST is not parameterized"
grep -Fq 'FROM ${BASE_IMAGE}@${BASE_DIGEST}' "$DOCKERFILE" || die "Dockerfile FROM does not use parameterized base digest"
grep -Fq 'ARG GO_ARCH=' "$DOCKERFILE" || die "Dockerfile GO_ARCH is not parameterized"
grep -Fq 'ARG GO_VERSION=' "$DOCKERFILE" || die "Dockerfile GO_VERSION is not parameterized"
grep -Fq 'ARG GO_SHA256=' "$DOCKERFILE" || die "Dockerfile GO_SHA256 is not parameterized"
grep -Fq 'ARG GO_SIZE=' "$DOCKERFILE" || die "Dockerfile GO_SIZE is not parameterized"
grep -Fq 'https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz' "$DOCKERFILE" || die "Dockerfile Go tarball URL is not architecture-parameterized"

# Extract exact package pins from the Dockerfile apt install block.
python3 - "$DOCKERFILE" "$CHECK_DIR/pins.tsv" <<'PY_PINS'
import re, sys
dockerfile, out = sys.argv[1:3]
pins = []
in_install = False
for line in open(dockerfile, encoding="utf-8"):
    if "apt-get" in line and " install " in line:
        in_install = True
        continue
    if not in_install:
        continue
    m = re.match(r"^\s+([a-z0-9][a-z0-9+.-]*)=([^\s\\]+)\s*\\?$", line)
    if m:
        pins.append((m.group(1), m.group(2)))
        continue
    if line.strip().startswith("&&"):
        break
required = {"autoconf", "automake", "gcc", "g++", "libtool", "locales", "libc-bin", "python3"}
missing = sorted(required - {name for name, _ in pins})
if missing:
    raise SystemExit(f"Dockerfile is missing strict pins for: {', '.join(missing)}")
if not pins:
    raise SystemExit("Dockerfile has no exact package pins")
with open(out, "w", encoding="utf-8") as fh:
    for name, version in pins:
        fh.write(f"{name}\t{version}\n")
PY_PINS
cat > "$CHECK_DIR/image-check.sh" <<'CHECK'
set -euo pipefail
/usr/local/go/bin/go version
readelf --version | sed -n '1p'
patchelf --version
localedef --version | sed -n '1p'
autoconf --version | sed -n '1p'
automake --version | sed -n '1p'
libtoolize --version | sed -n "1p"
python3 - <<'PY'
import subprocess, sys
pins = {}
with open("/check/pins.tsv", encoding="utf-8") as fh:
    for line in fh:
        name, version = line.rstrip("\n").split("\t")
        pins[name] = version
out = subprocess.check_output(
    ["dpkg-query", "-W", "-f=${Package}\t${Version}\n", *sorted(pins)],
    text=True,
)
actual = dict(line.split("\t", 1) for line in out.splitlines() if line)
bad = [
    f"{name}: expected {version}, got {actual.get(name, '<missing>')}"
    for name, version in sorted(pins.items())
    if actual.get(name) != version
]
if bad:
    print("Dockerfile package pins do not match image:\n  " + "\n  ".join(bad), file=sys.stderr)
    raise SystemExit(1)
print(f"verified {len(pins)} pinned builder packages")
PY
CHECK

builder_image_ok() {
    docker run --rm --network none --read-only --cap-drop ALL \
        --security-opt no-new-privileges \
        --user "$(id -u):$(id -g)" \
        --mount "type=bind,src=$CHECK_DIR,dst=/check,readonly" \
        -e HOME=/nonexistent -e TMPDIR=/tmp \
        "$IMAGE" bash /check/image-check.sh >/dev/null 2>&1
}

build_builder_image() {
    printf '==> building builder image %s from %s\n' "$IMAGE" "$DOCKERFILE_REL" >&2
    docker build \
        --network=host \
        --build-arg "BASE_IMAGE=${BASE_IMAGE}" \
        --build-arg "BASE_DIGEST=${BASE_DIGEST}" \
        --build-arg "GO_ARCH=${ARCH}" \
        --build-arg "GO_VERSION=${LOCK_GO_VERSION}" \
        --build-arg "GO_SHA256=${GO_SHA256}" \
        --build-arg "GO_SIZE=${GO_SIZE}" \
        -f "$DOCKERFILE" \
        -t "$IMAGE" \
        "$REPO_ROOT/contrib/build" >&2
}

if ! builder_image_ok; then
    build_builder_image
    builder_image_ok || die "builder image failed toolchain/package pin verification: $IMAGE"
fi

# Map input directories requested by the selection env to stable mount points.
MOUNT_DIRS=()
add_mount() {
    local var="$1" dst="$2" dir
    dir="${!var}"
    MOUNT_DIRS+=(--mount "type=bind,src=${dir},dst=/inputs/${dst},readonly")
}
add_mount MOUNT_INPUT_RHVOICE rhvoice
add_mount MOUNT_INPUT_ESPEAK espeak
add_mount MOUNT_INPUT_ESPEAK_NG espeak-ng
add_mount MOUNT_INPUT_NEWFON newfon

printf '==> building data assets in %s (out=%s)\n' "$IMAGE" "$OUT" >&2
docker run --rm --network none --read-only --cap-drop ALL \
    --security-opt no-new-privileges \
    --user "$(id -u):$(id -g)" \
    --tmpfs /tmp:rw,nosuid,nodev,size=2g \
    --mount "type=bind,src=$REPO_ROOT,dst=/repo,readonly" \
    "${MOUNT_DIRS[@]}" \
    --mount "type=bind,src=$OUT,dst=/out" \
    --mount "type=bind,src=$WORK,dst=/work" \
    -e HOME=/work/home -e TMPDIR=/work/tmp -e XDG_CACHE_HOME=/work/cache \
    -e LC_ALL=C.UTF-8 -e LANG=C.UTF-8 -e TZ=UTC -e SOURCE_DATE_EPOCH=0 \
    -e PYTHONDONTWRITEBYTECODE=1 \
    -e "JOBS=$JOBS" \
    -e "RHVOICE_SOURCE_URL=${RHVOICE_SOURCE_URL}" \
    -e "RHVOICE_SOURCE_REVISION=${RHVOICE_SOURCE_REVISION}" \
    -e "ESPEAK_SOURCE_URL=${ESPEAK_SOURCE_URL}" \
    -e "ESPEAK_SOURCE_REVISION=${ESPEAK_SOURCE_REVISION}" \
    -e "ESPEAK_NG_SOURCE_URL=${ESPEAK_NG_SOURCE_URL}" \
    -e "ESPEAK_NG_SOURCE_REVISION=${ESPEAK_NG_SOURCE_REVISION}" \
    -e "NEWFON_SOURCE_URL=${NEWFON_SOURCE_URL}" \
    -e "NEWFON_SOURCE_REVISION=${NEWFON_SOURCE_REVISION}" \
    "$IMAGE" bash /repo/contrib/build/smoke/build_data_assets_container.sh --inside --jobs "$JOBS"

for manifest in \
    "$OUT/rhvoice/rhvoice-data-manifest.json" \
    "$OUT/espeak/espeak-data-manifest.json" \
    "$OUT/espeak-ng/espeak-ng-data-manifest.json" \
    "$OUT/newfon/newfon-rulex-data-manifest.json"; do
    [ -s "$manifest" ] || die "missing data asset manifest: $manifest"
done
printf 'data assets built: %s\n' "$OUT"
