#!/usr/bin/env bash
# Isolated Debian 11 native-bundle runner for voicego engines.
#
# Usage:
#   scripts/build_native_bundles_container.sh \
#     --engine rhvoice|espeak|espeak-ng|piper|piper-streaming|newfon|granit|lumen|vesper|zarya|largo --arch amd64|arm64 \
#     --distro debian11 \
#     --inputs DIR --out DIR --go-version VER [--smoke-data DIR] \
#     [--revision REV] [--version VER] [--source-date-epoch SEC] \
#     [--jobs N] [--force] [--keep-work]
#
# The host copies the repo (no .git), --inputs, the Go module cache and
# optional smoke data into a fresh workdir under build/native/, then runs the
# builder inside a digest-pinned Debian 11 image with:
#   docker run --rm --network none --read-only ...
# Only that workdir is mounted at /work. No host HOME, D-Bus, audio devices,
# production sockets or signing keys are exposed. The container produces the
# bundle, sidecar, ELF audit report, deterministic archive + sha256 and an
# unpacked-bundle handshake/version smoke log. Nothing is signed or published.
set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
LOCK_FILE="$REPO_ROOT/contrib/build/builder-images.lock"
DOCKERFILE="$REPO_ROOT/contrib/build/Dockerfile.builder-debian11"

die() { printf 'ERROR: %s\n' "$*" >&2; exit 2; }
usage() { sed -n '2,18p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

ENGINE=""
ARCH=""
DISTRO=""
INPUTS=""
OUT=""
GO_VERSION=""
SMOKE_DATA=""
REVISION=""
PLUGIN_VERSION=""
EPOCH="${SOURCE_DATE_EPOCH:-0}"
JOBS="$(nproc 2>/dev/null || echo 4)"
FORCE=0
KEEP_WORK=0

while [ "$#" -gt 0 ]; do
    case "$1" in
        --engine) [ "$#" -ge 2 ] || die "--engine needs a value"; ENGINE="$2"; shift 2 ;;
        --arch) [ "$#" -ge 2 ] || die "--arch needs a value"; ARCH="$2"; shift 2 ;;
        --distro) [ "$#" -ge 2 ] || die "--distro needs a value"; DISTRO="$2"; shift 2 ;;
        --inputs) [ "$#" -ge 2 ] || die "--inputs needs a value"; INPUTS="$2"; shift 2 ;;
        --out) [ "$#" -ge 2 ] || die "--out needs a value"; OUT="$2"; shift 2 ;;
        --go-version) [ "$#" -ge 2 ] || die "--go-version needs a value"; GO_VERSION="$2"; shift 2 ;;
        --smoke-data) [ "$#" -ge 2 ] || die "--smoke-data needs a value"; SMOKE_DATA="$2"; shift 2 ;;
        --revision) [ "$#" -ge 2 ] || die "--revision needs a value"; REVISION="$2"; shift 2 ;;
        --version) [ "$#" -ge 2 ] || die "--version needs a value"; PLUGIN_VERSION="$2"; shift 2 ;;
        --source-date-epoch) [ "$#" -ge 2 ] || die "--source-date-epoch needs a value"; EPOCH="$2"; shift 2 ;;
        --jobs) [ "$#" -ge 2 ] || die "--jobs needs a value"; JOBS="$2"; shift 2 ;;
        --force) FORCE=1; shift ;;
        --keep-work) KEEP_WORK=1; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "unknown option: $1 (try --help)" ;;
    esac
done

[ -n "$ENGINE" ] || die "--engine is required"
case "$ENGINE" in rhvoice|espeak|espeak-ng|piper|piper-streaming|newfon|granit|lumen|vesper|zarya|largo) ;; *) die "unsupported --engine: $ENGINE" ;; esac
[ -n "$ARCH" ] || die "--arch is required"
case "$ARCH" in amd64|arm64) ;; *) die "unsupported --arch: $ARCH (supported: amd64, arm64)" ;; esac
[ -n "$DISTRO" ] || die "--distro is required"
[ "$DISTRO" = "debian11" ] || die "unsupported --distro: $DISTRO (supported: debian11)"
[ -n "$INPUTS" ] || die "--inputs is required"
[ -d "$INPUTS" ] || die "--inputs is not a directory: $INPUTS"
INPUTS="$(cd "$INPUTS" && pwd)"
[ -n "$OUT" ] || die "--out is required"
[ -n "$GO_VERSION" ] || die "--go-version is required"
case "$EPOCH" in ''|*[!0-9]*) die "--source-date-epoch must be a non-negative integer" ;; esac
case "$JOBS" in ''|*[!0-9]*|0) die "--jobs must be a positive integer" ;; esac
[ -f "$LOCK_FILE" ] || die "missing builder lock file: $LOCK_FILE"
[ -f "$DOCKERFILE" ] || die "missing builder Dockerfile: $DOCKERFILE"
if [ -n "$SMOKE_DATA" ]; then [ -d "$SMOKE_DATA" ] || die "--smoke-data is not a directory: $SMOKE_DATA"; SMOKE_DATA="$(cd "$SMOKE_DATA" && pwd)"; fi
if [ "$ENGINE" = "newfon" ] && [ -n "$PLUGIN_VERSION" ]; then die "--version is not supported for newfon (its version comes from the pinned source)"; fi

# Validate the lock against the requested distro/arch/go version and the
# Dockerfile content. The lock is the single source for the image tag and pins.
lock_vals="$(python3 - "$LOCK_FILE" "$DISTRO" "$ARCH" "$GO_VERSION" <<'PY_LOCK'
import json, sys
lock_path, distro, arch, go_version = sys.argv[1:5]
doc = json.load(open(lock_path, encoding="utf-8"))
if doc.get("schema") != 2:
    raise SystemExit(f"unsupported builder lock schema: {doc.get('schema')!r}")
builders = doc.get("builders")
if not isinstance(builders, dict):
    raise SystemExit("builder lock is missing builders map")
b = builders.get(arch)
if not isinstance(b, dict):
    raise SystemExit(f"builder lock has no builder entry for arch {arch!r}")
g = b.get("go") or {}
env = doc.get("environment") or {}
if b.get("distro") != distro:
    raise SystemExit(f"lock builder distro {b.get('distro')!r} != {distro!r}")
if b.get("arch") != arch:
    raise SystemExit(f"lock builder arch {b.get('arch')!r} != {arch!r}")
if b.get("platform") != f"linux/{arch}":
    raise SystemExit(f"lock builder platform {b.get('platform')!r} != 'linux/{arch}'")
if g.get("version") != go_version:
    raise SystemExit(f"lock Go version {g.get('version')!r} != requested {go_version!r}")
if g.get("arch") != arch:
    raise SystemExit(f"lock Go arch {g.get('arch')!r} != {arch!r}")
if b.get("glibc") != "2.31":
    raise SystemExit(f"unexpected lock glibc baseline: {b.get('glibc')!r}")
if env.get("SOURCE_DATE_EPOCH") != "0" or env.get("TZ") != "UTC" or env.get("GOTOOLCHAIN") != "local" or env.get("CGO_ENABLED") != "1":
    raise SystemExit("lock environment is missing the expected reproducible/CGO settings")
for key in ("tag", "dockerfile", "base_image", "base_digest"):
    if not b.get(key):
        raise SystemExit(f"lock builders.{arch}.{key} is missing")
for key in ("url", "sha256", "size"):
    if not g.get(key):
        raise SystemExit(f"lock builders.{arch}.go.{key} is missing")
print("\t".join([
    b["tag"], b["dockerfile"], b["base_image"], b["base_digest"],
    g["version"], g["sha256"], str(g["size"]), g["url"],
]))
PY_LOCK
)" || die "builder lock validation failed"
IFS=$'\t' read -r IMAGE DOCKERFILE_REL BASE_IMAGE BASE_DIGEST LOCK_GO_VERSION GO_SHA256 GO_SIZE GO_URL <<< "$lock_vals"
case "$GO_SHA256" in ???????????????????????????????????????????????????????????????? ) ;; *) die "invalid Go sha256 in lock: $GO_SHA256" ;; esac
case "$GO_SIZE" in ''|*[!0-9]*) die "invalid Go size in lock: $GO_SIZE" ;; esac
[ "$DOCKERFILE_REL" = "contrib/build/Dockerfile.builder-debian11" ] || die "unexpected lock dockerfile path: $DOCKERFILE_REL"
grep -Fq 'ARG BASE_IMAGE=' "$DOCKERFILE" || die "Dockerfile BASE_IMAGE is not parameterized"
grep -Fq 'ARG BASE_DIGEST=' "$DOCKERFILE" || die "Dockerfile BASE_DIGEST is not parameterized"
grep -Fq 'FROM ${BASE_IMAGE}@${BASE_DIGEST}' "$DOCKERFILE" || die "Dockerfile FROM does not use parameterized base digest"
grep -Fq 'ARG GO_ARCH=' "$DOCKERFILE" || die "Dockerfile GO_ARCH is not parameterized"
grep -Fq 'ARG GO_VERSION=' "$DOCKERFILE" || die "Dockerfile GO_VERSION is not parameterized"
grep -Fq 'ARG GO_SHA256=' "$DOCKERFILE" || die "Dockerfile GO_SHA256 is not parameterized"
grep -Fq 'ARG GO_SIZE=' "$DOCKERFILE" || die "Dockerfile GO_SIZE is not parameterized"
grep -Fq 'https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz' "$DOCKERFILE" || die "Dockerfile Go tarball URL is not architecture-parameterized"

OUT_PARENT="$(dirname "$OUT")"
OUT_ABS="$(python3 - "$OUT" "$REPO_ROOT" <<'PY_OUT'
import os, sys
out = os.path.abspath(sys.argv[1])
repo = os.path.realpath(sys.argv[2])
native = os.path.join(repo, "build", "native")
if out == "/" or out == repo or repo.startswith(out.rstrip("/") + "/"):
    raise SystemExit(f"refusing unsafe --out path (ancestor of repo or /): {out}")
if out == native or native.startswith(out.rstrip("/") + "/"):
    raise SystemExit(f"refusing --out path that is build/native or its ancestor: {out}")
print(out)
PY_OUT
)" || die "unsafe --out path: $OUT"
OUT="$OUT_ABS"
OUT_PARENT="$(dirname "$OUT")"

if [ -e "$OUT" ] || [ -L "$OUT" ]; then
    if [ "$FORCE" != 1 ]; then die "--out exists (pass --force to replace): $OUT"; fi
    if [ -L "$OUT" ] || [ ! -d "$OUT" ]; then die "--out must be a real directory to replace with --force: $OUT"; fi
fi

if [ -d "$INPUTS" ]; then
    if ! find "$INPUTS" -mindepth 1 -maxdepth 1 -print -quit | grep -q .; then die "--inputs is empty: $INPUTS"; fi
fi

if [ -z "$REVISION" ]; then
    if REVISION="$(git -C "$REPO_ROOT" rev-parse --short=12 HEAD 2>/dev/null)"; then :; else REVISION="source"; fi
fi
case "$REVISION" in ''|*[!A-Za-z0-9._+-]*) die "invalid --revision value: $REVISION" ;; esac
if [ -n "$PLUGIN_VERSION" ]; then
    case "$PLUGIN_VERSION" in ''|*[!A-Za-z0-9._+-]*) die "invalid --version value: $PLUGIN_VERSION" ;; esac
fi

command -v docker >/dev/null 2>&1 || die "docker CLI not found"
docker info >/dev/null 2>&1 || die "cannot reach the Docker daemon"
HOST_ARCH_RAW="$(docker info --format '{{.Architecture}}' 2>/dev/null || true)"
case "$HOST_ARCH_RAW" in
    x86_64|amd64) HOST_ARCH=amd64 ;;
    aarch64|arm64) HOST_ARCH=arm64 ;;
    *) die "unsupported Docker daemon architecture: ${HOST_ARCH_RAW:-unknown}" ;;
esac
[ "$ARCH" = "$HOST_ARCH" ] || die "requested --arch $ARCH does not match Docker daemon architecture $HOST_ARCH (cross-arch/qemu builds are not supported)"

# Verify the image has the expected toolchain (read-only, no network, no host env).
builder_image_ok() {
    docker run --rm --network none --read-only --cap-drop ALL \
        --security-opt no-new-privileges \
        --user "$(id -u):$(id -g)" \
        -e HOME=/nonexistent -e TMPDIR=/tmp \
        "$IMAGE" bash -c '
            set -euo pipefail
            /usr/local/go/bin/go version
            readelf --version | sed -n "1p"
            patchelf --version
            localedef --version | sed -n "1p"
            autoconf --version | sed -n "1p"
            automake --version | sed -n "1p"
            libtool --version | sed -n "1p"
            libtoolize --version | sed -n "1p"
        ' >/dev/null
}

build_builder_image() {
    printf '==> building builder image %s from %s\n' "$IMAGE" "$DOCKERFILE_REL" >&2
    # --network=host is only for one-time image preparation (apt + Go
    # tarball); the engine build below always runs with --network none.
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

# Ensure the digest-pinned Debian 11 builder image exists and carries the
# current toolchain (autotools are required by the espeak-ng build). Stale
# local images from an earlier builder Dockerfile are rebuilt once.
if docker image inspect "$IMAGE" >/dev/null 2>&1 && ! builder_image_ok; then
    printf '==> rebuilding stale builder image %s\n' "$IMAGE" >&2
    build_builder_image
fi
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    build_builder_image
fi
builder_image_ok || die "builder image toolchain check failed: $IMAGE"

mkdir -p "$REPO_ROOT/build/native"
WORKDIR="$(mktemp -d "$REPO_ROOT/build/native/run-${ENGINE}.XXXXXX")"
chmod 0755 "$WORKDIR"
CNAME="voicego-native-${ENGINE}-$$-${RANDOM}"
CONTAINER_STARTED=0

cleanup() {
    local rc=$?
    trap - EXIT INT TERM HUP
    set +e
    if [ "$CONTAINER_STARTED" = 1 ]; then
        docker rm -f "$CNAME" >/dev/null 2>&1 || true
    fi
    if [ "$KEEP_WORK" = 0 ] && [ -n "${WORKDIR:-}" ] && [ -d "$WORKDIR" ]; then
        case "$WORKDIR" in
            "$REPO_ROOT/build/native"/run-*)
                # Copied Go module cache trees may be read-only (0550/0440);
                # restore owner write bits so the scratch tree can be removed.
                chmod -R u+rwX -- "$WORKDIR" 2>/dev/null || true
                rm -rf -- "$WORKDIR"
                ;;
        esac
    fi
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# Workdir layout: everything the container can see lives under /work.
mkdir -p "$WORKDIR"/{repo,inputs,smoke-data,stage,work,workout,artifacts,smoke,unpacked,home,tmp,gopath/pkg,gocache}
chmod 0700 "$WORKDIR/tmp"
mkdir -p "$WORKDIR/gopath/pkg"
MODCACHE=""
for candidate in "$REPO_ROOT/.toolchain/gopath/pkg/mod" "${GOPATH:-}/pkg/mod" "${HOME:-/nonexistent}/go/pkg/mod"; do
    if [ -n "$candidate" ] && [ -d "$candidate" ]; then MODCACHE="$candidate"; break; fi
done
[ -n "$MODCACHE" ] || die "Go module cache not found (expected .toolchain/gopath/pkg/mod or GOPATH/pkg/mod)"
printf '==> copying repo, inputs, module cache and scratch data into %s\n' "$WORKDIR" >&2
for item in go.mod go.sum LICENSE cmd internal pkg plugins scripts packaging contrib; do
    [ -e "$REPO_ROOT/$item" ] || continue
    cp -a --reflink=auto "$REPO_ROOT/$item" "$WORKDIR/repo/"
done
# The Newfon builder reads its tracked example config and patch set from the
# repo HEAD via git (never from the worktree), so it needs the repo gitdir.
if [ "$ENGINE" = "newfon" ] && [ -d "$REPO_ROOT/.git" ]; then
    cp -a --reflink=auto "$REPO_ROOT/.git" "$WORKDIR/repo/.git"
fi
cp -a --reflink=auto "$INPUTS/." "$WORKDIR/inputs/"
SMOKE_PROVIDED=0
if [ -n "$SMOKE_DATA" ]; then
    cp -a --reflink=auto "$SMOKE_DATA/." "$WORKDIR/smoke-data/"
    SMOKE_PROVIDED=1
fi
cp -a --reflink=auto "$MODCACHE" "$WORKDIR/gopath/pkg/mod"

# The in-container script is written by the host and mounted through /work.
cat > "$WORKDIR/inside.sh" <<'INSIDE_EOF'
#!/usr/bin/env bash
set -Eeuo pipefail
export PATH="/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
export HOME=/work/home TMPDIR=/work/tmp
export GOROOT=/usr/local/go GOPATH=/work/gopath GOMODCACHE=/work/gopath/pkg/mod GOCACHE=/work/gocache
export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=1
export SOURCE_DATE_EPOCH="${EPOCH:-0}"
export LC_ALL=C.UTF-8 LANG=C.UTF-8 TZ=UTC
export DEBIAN_FRONTEND=noninteractive
GO_BIN="${GO_BIN:-/usr/local/go/bin/go}"
: "${ENGINE:?}" "${ARCH:?}" "${EPOCH:=0}" "${JOBS:=4}" "${REVISION:=source}"
export GO_BIN

mkdir -p /work/home /work/tmp /work/stage /work/work /work/workout /work/artifacts /work/smoke /work/unpacked
LOG() { printf '\n== %s ==\n' "$*"; }
FAIL() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

LOG "container environment"
cat /etc/debian_version
uname -a
"$GO_BIN" version
gcc --version | sed -n '1p'
readelf --version | sed -n '1p'
patchelf --version
sha256sum --version | sed -n '1p'

find_rhvoice_source() {
    local f d
    while IFS= read -r f; do
        d="$(dirname "$f")"
        if [ -d "$d/src" ] && grep -qiE 'project[[:space:]]*\([^)]*RHVoice' "$f" 2>/dev/null; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 6 -type f -name CMakeLists.txt | sort)
    return 1
}
find_espeak_source() {
    local mf d
    while IFS= read -r mf; do
        d="${mf%/src/Makefile}"
        if [ -f "$d/src/espeak.cpp" ] && [ -f "$d/src/speak_lib.h" ]; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 7 -type f -path '*/src/Makefile' | sort)
    return 1
}
find_espeak_ng_source() {
    local cf d
    while IFS= read -r cf; do
        d="$(dirname "$cf")"
        if [ -f "$d/Makefile.am" ] && [ -f "$d/src/libespeak-ng/compiledata.c" ] && [ -f "$d/src/espeak-ng.c" ]; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 7 -type f -name configure.ac | sort)
    return 1
}
find_sherpa_lib_dir() {
    local f d
    while IFS= read -r f; do
        d="$(dirname "$f")"
        if [ -f "$d/libsherpa-onnx-c-api.so" ] && [ -f "$d/libsherpa-onnx-cxx-api.so" ] && [ -f "$d/libonnxruntime.so" ]; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 8 -type f -name libonnxruntime.so | sort)
    return 1
}
find_piper_streaming_ort_lib_dir() {
    local triple f d
    case "$ARCH" in
        amd64|x86_64) triple="x86_64-unknown-linux-gnu" ;;
        arm64|aarch64) triple="aarch64-unknown-linux-gnu" ;;
        *) return 1 ;;
    esac
    while IFS= read -r f; do
        d="$(dirname "$f")"
        if [ "$(basename "$d")" = "$triple" ]; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 8 -type f -name libonnxruntime.so | sort)
    return 1
}
find_newfon_source() {
    local mf d
    while IFS= read -r mf; do
        d="${mf%/src/Makefile}"
        if [ -d "$d/Newfon_core" ] && { [ -d "$d/.git" ] || [ -f "$d/.git" ]; }; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 5 -type f -path '*/src/Makefile' | sort)
    return 1
}
find_granit_engine_dir() {
    local h d
    while IFS= read -r h; do
        d="${h%/include/granit_tts.h}"
        if [ -f "$d/libgranit_tts.a" ] || [ -f "$d/lib/libgranit_tts.a" ]; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 4 -type f -path '*/include/granit_tts.h' | sort)
    return 1
}
find_external_engine_dir() {
    local engine="$1" header h d lib
    header="include/${engine}_tts.h"
    lib="lib${engine}_tts.a"
    while IFS= read -r h; do
        d="${h%/${header}}"
        if [ -f "$d/$lib" ] || [ -f "$d/lib/$lib" ]; then
            printf '%s\n' "$d"; return 0
        fi
    done < <(find /work/inputs -maxdepth 4 -type f -path "*/${header}" | sort)
    return 1
}

discover_smoke() {
    python3 - "$ENGINE" "${SMOKE_PROVIDED:-0}" <<'PY_SMOKE_EOF'
import json, os, shlex, sys
from pathlib import Path

engine = sys.argv[1]
provided = sys.argv[2] == "1"
root = Path("/work/smoke-data")
cfg = Path("/work/smoke/config.toml")

def bounded_dirs(base, max_depth):
    if not base.exists():
        return []
    out, stack = [], [(base, 0)]
    while stack:
        d, depth = stack.pop()
        out.append(d)
        if depth < max_depth:
            try:
                children = sorted(d.iterdir(), key=lambda p: p.name)
            except OSError:
                continue
            for child in reversed(children):
                if child.is_dir() and not child.is_symlink():
                    stack.append((child, depth + 1))
    return out

def is_piper_bundle(d):
    try:
        if not (d / "espeak-ng-data").is_dir() or not (d / "tokens.txt").is_file():
            return False
        return any(p.is_file() and p.name.endswith(".onnx") for p in d.iterdir())
    except OSError:
        return False

found = False
note = ""
cfg_text = ""
if engine == "rhvoice":
    data_dir = None
    if provided:
        for d in bounded_dirs(root, 3):
            if (d / "voices").is_dir() and (d / "languages").is_dir():
                data_dir = d
                break
    if data_dir is not None:
        cfg_text = f"data_path = {json.dumps(str(data_dir))}\n"
        found = True
        note = f"rhvoice data_path={data_dir}"
    else:
        note = "no RHVoice data directory (voices/+languages/) in --smoke-data"
elif engine == "espeak":
    data_dir = None
    if provided:
        for d in bounded_dirs(root, 5):
            if d.name == "espeak-data" and d.is_dir():
                data_dir = d.parent
                break
    if data_dir is not None:
        cfg_text = f"voice_data_path = {json.dumps(str(data_dir))}\n"
        found = True
        note = f"espeak voice_data_path={data_dir}"
    else:
        note = "no espeak-data directory in --smoke-data"
elif engine == "espeak-ng":
    data_dir = None
    if provided:
        for d in bounded_dirs(root, 5):
            if d.name == "espeak-ng-data" and d.is_dir():
                data_dir = d
                break
    if data_dir is not None:
        cfg_text = f"voice_data_path = {json.dumps(str(data_dir))}\n"
        found = True
        note = f"espeak-ng voice_data_path={data_dir}"
    else:
        note = "no espeak-ng-data directory in --smoke-data"
elif engine == "piper":
    models = None
    if provided:
        for d in bounded_dirs(root, 4):
            try:
                subs = [c for c in d.iterdir() if c.is_dir() and not c.name.startswith(".")]
            except OSError:
                subs = []
            if any(is_piper_bundle(c) for c in subs):
                models = d
                break
        if models is None and is_piper_bundle(root):
            # --smoke-data itself is one bundle; the scanner expects a parent
            # directory whose subdirectories are bundles.
            models = root.parent
            note = f"piper models_path={models} (single bundle in smoke-data root)"
    if models is not None:
        cfg_text = f"models_path = {json.dumps(str(models))}\npreload_voices = []\n"
        found = True
        if not note:
            note = f"piper models_path={models} (preload disabled for handshake smoke)"
    else:
        note = "no piper VITS bundle (onnx+tokens.txt+espeak-ng-data) in --smoke-data"
elif engine == "piper-streaming":
    models = None
    def is_streaming_bundle(d):
        try:
            if not (d / "espeak-ng-data").is_dir() or not (d / "tokens.txt").is_file():
                return False
            return all((d / name).is_file() for name in ("encoder.onnx", "decoder.onnx", "split.json"))
        except OSError:
            return False
    if provided:
        for d in bounded_dirs(root, 4):
            try:
                subs = [c for c in d.iterdir() if c.is_dir() and not c.name.startswith(".")]
            except OSError:
                subs = []
            if any(is_streaming_bundle(c) for c in subs):
                models = d
                break
        if models is None and is_streaming_bundle(root):
            models = root.parent
            note = f"piper-streaming models_path={models} (single bundle in smoke-data root)"
    if models is not None:
        cfg_text = f"models_path = {json.dumps(str(models))}\npreload_voices = []\nload = \"lazy\"\n"
        found = True
        if not note:
            note = f"piper-streaming models_path={models} (preload disabled for handshake smoke)"
    else:
        note = "no piper-streaming split bundle (encoder.onnx+decoder.onnx+tokens.txt+split.json+espeak-ng-data) in --smoke-data"
elif engine == "newfon":
    found = True
    cfg_text = ""
    note = "newfon initialized with empty config (no Rulex locale/dictionary required)"
elif engine == "granit":
    found = True
    cfg_text = ""
    note = "granit initialized with empty config (VGV1 voice packs are catalog data assets)"
elif engine == "lumen":
    found = True
    cfg_text = ""
    note = "lumen initialized with empty config (VGTTSIX1 voice packs are catalog data assets)"
elif engine == "vesper":
    found = True
    cfg_text = ""
    note = "vesper initialized with empty config (VSPK1 voice packs are catalog data assets)"
elif engine == "zarya":
    found = True
    cfg_text = ""
    note = "zarya initialized with empty config (meta.tsv/unitdb.dat/samples.pcm voice pack is a catalog data asset)"
elif engine == "largo":
    found = True
    cfg_text = ""
    note = "largo initialized with empty config (LGP1 .lgp voice packs are catalog data assets)"
else:
    raise SystemExit(f"unknown engine: {engine}")

if found:
    cfg.write_text(cfg_text, encoding="utf-8")
print("SMOKE_FOUND=" + ("1" if found else "0"))
print("SMOKE_NOTE=" + shlex.quote(note))
print("SMOKE_CFG=" + shlex.quote(str(cfg)))
PY_SMOKE_EOF
}

LOG "engine=${ENGINE} arch=${ARCH} epoch=${EPOCH} revision=${REVISION} version=${PLUGIN_VERSION:-auto}"
BUNDLE="/work/workout/${ENGINE}-bundle"
ART="/work/artifacts"

case "$ENGINE" in
    rhvoice)
        SRC="$(find_rhvoice_source)" || FAIL "RHVoice source not found under /work/inputs (need CMakeLists.txt with project(RHVoice))"
        LOG "RHVoice source: $SRC"
        rm -rf /work/stage/rhvoice /work/work/rhvoice-native
        bash /work/repo/scripts/build_rhvoice_native.sh \
            --source "$SRC" --stage /work/stage/rhvoice \
            --work-dir /work/work/rhvoice-native \
            --source-date-epoch "$EPOCH" --jobs "$JOBS"
        build_args=(
            --repo /work/repo --out "$BUNDLE" --force --go "$GO_BIN"
            --include-dir /work/stage/rhvoice/include
            --lib-dir /work/stage/rhvoice/lib
            --license /work/repo/cmd/voicego-engine-rhvoice/RHVoice-LICENSE.txt
            --arch "$ARCH" --revision "$REVISION"
            --sidecar-out "$ART/rhvoice.host-requirements.json"
            --report "$ART/rhvoice.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || build_args+=(--version "$PLUGIN_VERSION")
        python3 /work/repo/cmd/voicego-engine-rhvoice/build_bundle.py "${build_args[@]}"
        ;;
    espeak)
        SRC="$(find_espeak_source)" || FAIL "classic espeak source not found under /work/inputs (need src/Makefile + src/espeak.cpp)"
        LOG "classic espeak source: $SRC"
        rm -rf /work/stage/espeak /work/work/espeak-native
        bash /work/repo/scripts/build_espeak_native.sh \
            --source "$SRC" --stage /work/stage/espeak \
            --work-dir /work/work/espeak-native \
            --source-date-epoch "$EPOCH" --jobs "$JOBS"
        build_args=(
            --repo /work/repo --out "$BUNDLE" --force --go "$GO_BIN"
            --include-dir /work/stage/espeak/include
            --lib-dir /work/stage/espeak/lib
            --license /work/repo/cmd/voicego-engine-espeak/espeak-LICENSE.txt
            --arch "$ARCH" --revision "$REVISION"
            --sidecar-out "$ART/espeak.host-requirements.json"
            --report "$ART/espeak.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || build_args+=(--version "$PLUGIN_VERSION")
        python3 /work/repo/cmd/voicego-engine-espeak/build_bundle.py "${build_args[@]}"
        ;;
    espeak-ng)
        SRC="$(find_espeak_ng_source)" || FAIL "eSpeak NG source not found under /work/inputs (need configure.ac, Makefile.am, src/libespeak-ng/compiledata.c)"
        LOG "eSpeak NG source: $SRC"
        rm -rf /work/stage/espeak-ng /work/work/espeak-ng-native
        bash /work/repo/scripts/build_espeak_ng_native.sh \
            --source "$SRC" --stage /work/stage/espeak-ng \
            --work-dir /work/work/espeak-ng-native \
            --source-date-epoch "$EPOCH" --jobs "$JOBS"
        build_args=(
            --repo /work/repo --out "$BUNDLE" --force --go "$GO_BIN"
            --espeak-ng-root /work/stage/espeak-ng
            --license /work/repo/contrib/build/espeak-ng/espeak-ng-LICENSE.txt
            --arch "$ARCH" --revision "$REVISION"
            --sidecar-out "$ART/espeak-ng.host-requirements.json"
            --report "$ART/espeak-ng.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || build_args+=(--version "$PLUGIN_VERSION")
        python3 /work/repo/scripts/build_espeak_ng_plugin_bundle.py "${build_args[@]}"
        ;;
    piper)
        LIB_DIR="$(find_sherpa_lib_dir)" || FAIL "sherpa-onnx/onnxruntime libraries not found under /work/inputs"
        LOG "sherpa-onnx library dir: $LIB_DIR"
        build_args=(
            --repo /work/repo --out "$BUNDLE" --force --go "$GO_BIN"
            --sherpa-lib-dir "$LIB_DIR"
            --arch "$ARCH" --revision "$REVISION"
            --sidecar-out "$ART/piper.host-requirements.json"
            --report "$ART/piper.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || build_args+=(--version "$PLUGIN_VERSION")
        python3 /work/repo/cmd/voicego-engine-piper/build_bundle.py "${build_args[@]}"
        ;;
    piper-streaming)
        SRC="$(find_espeak_ng_source)" || FAIL "patched eSpeak NG source not found under /work/inputs (need configure.ac, Makefile.am, src/libespeak-ng/compiledata.c)"
        LIB_DIR="$(find_piper_streaming_ort_lib_dir)" || FAIL "onnxruntime library for arch ${ARCH} not found under /work/inputs (need */lib/*-unknown-linux-gnu/libonnxruntime.so)"
        LOG "eSpeak NG source: $SRC"
        LOG "onnxruntime library dir: $LIB_DIR"
        rm -rf /work/work/piper-streaming-native
        streaming_args=(
            --out "$BUNDLE" --force --go "$GO_BIN"
            --espeak-source "$SRC" --ort-lib-dir "$LIB_DIR"
            --work-dir /work/work/piper-streaming-native
            --source-date-epoch "$EPOCH" --jobs "$JOBS"
            --arch "$ARCH" --revision "$REVISION"
            --sidecar-out "$ART/piper-streaming.host-requirements.json"
            --report "$ART/piper-streaming.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || streaming_args+=(--version "$PLUGIN_VERSION")
        bash /work/repo/scripts/build_piper_streaming_native.sh "${streaming_args[@]}"
        ;;
    newfon)
        SRC="$(find_newfon_source)" || FAIL "Newfon checkout (with .git and Newfon_core) not found under /work/inputs"
        LOG "Newfon checkout: $SRC"
        rm -rf /work/work/newfon "$BUNDLE"
        newfon_build=(--newfon "$SRC" --out "$BUNDLE" --work-dir /work/work/newfon --locale auto --skip-tests)
        if python3 /work/repo/cmd/voicego-engine-newfon/build.py --help 2>&1 | grep -q -- '--arch'; then
            newfon_build+=(--arch "$ARCH")
        fi
        python3 /work/repo/cmd/voicego-engine-newfon/build.py "${newfon_build[@]}"
        cp /work/workout/newfon.host-requirements.json "$ART/newfon.host-requirements.json"
        cp /work/workout/newfon.elf-report.json "$ART/newfon.elf-report.json"
        ;;
    granit)
        GRANIT_INPUT_DIR="$(find_granit_engine_dir)" || FAIL "normalized Granit engine input (include/granit_tts.h + libgranit_tts.a) not found under /work/inputs"
        LOG "Granit engine input: $GRANIT_INPUT_DIR"
        mapfile -t granit_meta < <(python3 - /work/repo/plugins/upstreams.lock.json granit <<'PY_GRANIT_LOCK'
import json, sys
lock = json.load(open(sys.argv[1], encoding="utf-8"))
engine = sys.argv[2]
matches = [e for e in lock.get("entries", []) if e.get("kind") == "engine" and (e.get("engine") or {}).get("name") == engine]
if len(matches) != 1:
    raise SystemExit(f"lock has {len(matches)} engine entries for {engine}")
meta = matches[0]["engine"]
print(meta["header_sha256"])
print(meta["c_abi"]["major"])
print(meta["c_abi"]["minor"])
print(meta["min_glibc"])
PY_GRANIT_LOCK
        )
        [ "${#granit_meta[@]}" -eq 4 ] || FAIL "could not read granit metadata from plugins/upstreams.lock.json"
        build_args=(
            --repo /work/repo --out "$BUNDLE" --force --go "$GO_BIN"
            --engine-dir "$GRANIT_INPUT_DIR"
            --arch "$ARCH" --revision "$REVISION"
            --header-sha256 "${granit_meta[0]}"
            --abi-major "${granit_meta[1]}" --abi-minor "${granit_meta[2]}"
            --max-glibc "${granit_meta[3]}"
            --sidecar-out "$ART/granit.host-requirements.json"
            --report "$ART/granit.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || build_args+=(--version "$PLUGIN_VERSION")
        python3 /work/repo/cmd/voicego-engine-granit/build_bundle.py "${build_args[@]}"
        ;;
    lumen|vesper|zarya|largo)
        ENGINE_INPUT_DIR="$(find_external_engine_dir "$ENGINE")" || FAIL "normalized ${ENGINE} engine input (include/${ENGINE}_tts.h + lib${ENGINE}_tts.a) not found under /work/inputs"
        LOG "${ENGINE} engine input: $ENGINE_INPUT_DIR"
        mapfile -t engine_meta < <(python3 - /work/repo/plugins/upstreams.lock.json "$ENGINE" <<'PY_ENGINE_LOCK'
import json, sys
lock = json.load(open(sys.argv[1], encoding="utf-8"))
engine = sys.argv[2]
matches = [e for e in lock.get("entries", []) if e.get("kind") == "engine" and (e.get("engine") or {}).get("name") == engine]
if len(matches) != 1:
    raise SystemExit(f"lock has {len(matches)} engine entries for {engine}")
meta = matches[0]["engine"]
print(meta["header_sha256"])
print(meta["c_abi"]["major"])
print(meta["c_abi"]["minor"])
print(meta["min_glibc"])
PY_ENGINE_LOCK
        )
        [ "${#engine_meta[@]}" -eq 4 ] || FAIL "could not read ${ENGINE} metadata from plugins/upstreams.lock.json"
        build_args=(
            --repo /work/repo --out "$BUNDLE" --force --go "$GO_BIN"
            --engine-dir "$ENGINE_INPUT_DIR"
            --arch "$ARCH" --revision "$REVISION"
            --header-sha256 "${engine_meta[0]}"
            --abi-major "${engine_meta[1]}" --abi-minor "${engine_meta[2]}"
            --max-glibc "${engine_meta[3]}"
            --sidecar-out "$ART/${ENGINE}.host-requirements.json"
            --report "$ART/${ENGINE}.elf-report.json"
        )
        [ -z "$PLUGIN_VERSION" ] || build_args+=(--version "$PLUGIN_VERSION")
        python3 "/work/repo/cmd/voicego-engine-${ENGINE}/build_bundle.py" "${build_args[@]}"
        ;;
esac

[ -d "$BUNDLE" ] || FAIL "builder did not produce bundle directory: $BUNDLE"
[ -x "$BUNDLE/voicego-engine-${ENGINE}" ] || FAIL "missing executable engine binary in bundle"

if [ -f "$BUNDLE/plugin.json" ]; then
    MANIFEST_NAME="plugin.json"
elif [ -f "$BUNDLE/manifest.json" ]; then
    MANIFEST_NAME="manifest.json"
else
    FAIL "bundle has neither plugin.json nor manifest.json"
fi
PLUGIN_VERSION_DETECTED="$(python3 - "$BUNDLE/$MANIFEST_NAME" <<'PY_VER'
import json, sys
m = json.load(open(sys.argv[1], encoding="utf-8"))
v = m.get("plugin_version")
if not isinstance(v, str) or not v:
    raise SystemExit("manifest has no plugin_version")
print(v)
PY_VER
)"
ARCHIVE="$ART/${ENGINE}-${PLUGIN_VERSION_DETECTED}-linux-${ARCH}.tar.gz"
LOG "packing deterministic archive $ARCHIVE"
PYTHONPATH=/work/repo/scripts python3 - "$BUNDLE" "$ARCHIVE" "$MANIFEST_NAME" <<'PY_PACK'
import sys
from pathlib import Path
import native_bundle_common as native
bundle = Path(sys.argv[1])
archive = Path(sys.argv[2])
manifest_name = sys.argv[3]
digest, size = native.pack_bundle_archive(bundle, archive, manifest_name=manifest_name)
native.write_sha256_file(archive)
print(f"PACKED {archive.name} sha256={digest} size={size}")
PY_PACK

LOG "unpacking archive for round-trip verification and smoke"
rm -rf /work/unpacked/*
tar -xzf "$ARCHIVE" -C /work/unpacked
[ -x "/work/unpacked/voicego-engine-${ENGINE}" ] || FAIL "unpacked archive has no executable voicego-engine-${ENGINE}"
python3 - "$BUNDLE" /work/unpacked <<'PY_ROUNDTRIP'
import hashlib, os, sys
from pathlib import Path
bundle, unpacked = Path(sys.argv[1]), Path(sys.argv[2])
def scan(root):
    out = {}
    for dp, dns, fns in os.walk(root, followlinks=False):
        for d in dns:
            p = Path(dp) / d
            if p.is_symlink():
                raise SystemExit(f"symlink directory in tree: {p}")
        for fn in fns:
            p = Path(dp) / fn
            if p.is_symlink() or not p.is_file():
                raise SystemExit(f"non-regular file in tree: {p}")
            rel = p.relative_to(root).as_posix()
            out[rel] = (hashlib.sha256(p.read_bytes()).hexdigest(), p.stat().st_mode & 0o777)
    return out
a, b = scan(bundle), scan(unpacked)
if a != b:
    missing = sorted(set(a) - set(b))
    extra = sorted(set(b) - set(a))
    differ = sorted(k for k in set(a) & set(b) if a[k] != b[k])
    raise SystemExit(f"archive round-trip mismatch: missing={missing} extra={extra} differ={differ}")
print(f"ARCHIVE_ROUNDTRIP_OK files={len(a)}")
PY_ROUNDTRIP

LOG "explicit RUNPATH/RPATH check (readelf -d)"
check_runpath() {
    local f="$1" want="$2" dyn count
    dyn="$(readelf -d "$f")"
    if printf '%s\n' "$dyn" | grep -q 'Library rpath'; then
        printf '%s\n' "$dyn" >&2
        FAIL "RPATH (not RUNPATH) present on $f"
    fi
    count="$(printf '%s\n' "$dyn" | grep -cF "Library runpath: [$want]" || true)"
    [ "$count" = "1" ] || { printf '%s\n' "$dyn" >&2; FAIL "RUNPATH on $f is not exactly [$want]"; }
    printf 'RUNPATH_OK %s [%s]\n' "${f#/work/unpacked/}" "$want"
}
BIN_UNPACKED="/work/unpacked/voicego-engine-${ENGINE}"
check_runpath "$BIN_UNPACKED" '$ORIGIN/lib:$ORIGIN'
if [ -d /work/unpacked/lib ]; then
    for f in /work/unpacked/lib/*; do
        [ -f "$f" ] || continue
        if [ "$(head -c 4 "$f" | od -An -tx1 | tr -d ' \n')" = "7f454c46" ]; then
            check_runpath "$f" '$ORIGIN'
        fi
    done
fi
if [ "$ENGINE" = newfon ]; then
    for f in /work/unpacked/librulexdb-newfon.so*; do
        [ -f "$f" ] || continue
        check_runpath "$f" '$ORIGIN'
    done
fi

LOG "no bundled glibc / dynamic loader check"
if find /work/unpacked -type f -printf '%f\n' | grep -qE '^(libc\.so|libm\.so|libdl\.so|libpthread\.so|librt\.so|libresolv\.so|ld-linux|ld-musl)'; then
    find /work/unpacked -type f -printf '%f\n' | grep -E '^(libc\.so|libm\.so|libdl\.so|libpthread\.so|librt\.so|libresolv\.so|ld-linux|ld-musl)' >&2
    FAIL "bundle contains glibc or dynamic loader files"
fi
echo "GLIBC_BUNDLE_CHECK_OK"

LOG "ldd with empty LD_LIBRARY_PATH (unpacked bundle)"
set +e
LDD_OUTPUT="$(env -i \
    PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    HOME=/nonexistent TMPDIR=/work/tmp LC_ALL=C.UTF-8 LANG=C.UTF-8 TZ=UTC \
    LD_LIBRARY_PATH= \
    ldd "$BIN_UNPACKED" 2>&1)"
LDD_RC=$?
set -e
printf '%s\n' "$LDD_OUTPUT"
[ "$LDD_RC" = 0 ] || FAIL "ldd failed with exit $LDD_RC"
printf '%s\n' "$LDD_OUTPUT" | grep -q 'not found' && FAIL "ldd reports unresolved library"
python3 - "$ENGINE" "$LDD_OUTPUT" <<'PY_LDD'
import os, re, sys
from pathlib import Path
engine = sys.argv[1]
text = sys.argv[2]
bundle = Path("/work/unpacked").resolve()
libdir = (bundle / "lib").resolve()
glibc_allow = {
    "libc.so.6", "libm.so.6", "libdl.so.2", "libpthread.so.0", "librt.so.1",
    "libresolv.so.2", "ld-linux-x86-64.so.2", "ld-linux-aarch64.so.1",
}
required = {
    "rhvoice": ["libRHVoice.so.5", "libRHVoice_core.so.10"],
    "espeak": ["libespeak.so.1"],
    "espeak-ng": ["libespeak-ng.so.1"],
    "piper": ["libsherpa-onnx-c-api.so", "libonnxruntime.so"],
    "piper-streaming": ["libespeak-ng.so.1", "libonnxruntime.so"],
    "newfon": ["librulexdb-newfon.so.2"],
}.get(engine, [])
found = {}
violations = []
for raw in text.splitlines():
    line = raw.strip()
    m = re.match(r"^(\S+)\s+=>\s+(\S+)\s+\(0x", line)
    if m:
        name, path = m.groups()
        found[name] = path
        p = Path(path)
        try:
            resolved = p.resolve()
        except OSError:
            resolved = p
        if resolved == libdir or str(resolved).startswith(str(libdir) + os.sep):
            continue
        if resolved == bundle or str(resolved).startswith(str(bundle) + os.sep):
            if engine == "newfon" and resolved.name.startswith("librulexdb-newfon.so"):
                continue
            violations.append(f"non-lib bundled resolution {name} => {path}")
            continue
        if name in glibc_allow and (path.startswith("/lib/") or path.startswith("/lib64/") or path.startswith("/usr/lib/")):
            continue
        violations.append(f"non-bundle dependency {name} => {path}")
        continue
    m2 = re.match(r"^(/lib\S+|/usr/lib\S+)\s+\(0x", line)
    if m2:
        path = m2.group(1)
        if Path(path).name not in glibc_allow and not path.startswith("/lib64/ld-linux-"):
            violations.append(f"non-glibc system loader dependency {path}")
for name in required:
    path = found.get(name)
    if not path:
        violations.append(f"required bundled dependency {name} not reported by ldd")
        continue
    resolved = Path(path).resolve()
    if engine == "newfon":
        if not (resolved == bundle or str(resolved).startswith(str(bundle) + os.sep)):
            violations.append(f"{name} resolved outside bundle: {path}")
    else:
        if not str(resolved).startswith(str(libdir) + os.sep):
            violations.append(f"{name} resolved outside bundle lib/: {path}")
if violations:
    raise SystemExit("ldd policy violations:\n  " + "\n  ".join(violations))
print("LDD_POLICY_OK found=" + ",".join(sorted(found)))
PY_LDD

LOG "verify-only ELF audit on unpacked bundle"
python3 /work/repo/scripts/elf_audit.py \
    --bundle-dir /work/unpacked --engine "$ENGINE" --arch "$ARCH" --os linux \
    --out "$ART/${ENGINE}.host-requirements.json" \
    --report "$ART/${ENGINE}.elf-report.json" \
    --verify-only >/dev/null

LOG "smoke discovery"
smoke_vars="$(discover_smoke)"
eval "$smoke_vars"
printf 'SMOKE_DISCOVERY found=%s cfg=%s note=%s\n' "$SMOKE_FOUND" "$SMOKE_CFG" "$SMOKE_NOTE"
if [ "$SMOKE_FOUND" = "1" ]; then
    LOG "building black-box handshake/version probe (offline)"
    mkdir -p /work/repo/runner_smoke
    cat > /work/repo/runner_smoke/main.go <<'GO_PROBE_EOF'
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	hclog "github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"

	enginev1 "voicego/pkg/api/engine/v1"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.b.String())
}

func sanitizedEnv(base []string, cfg string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		switch {
		case key == "VOICEGO_ENGINE_STANDALONE":
			continue
		case strings.HasPrefix(key, "VOICEGO_ENGINE_"):
			continue
		case strings.HasPrefix(key, "PLUGIN_"):
			continue
		case key == enginev1.PluginConfigEnv:
			continue
		}
		out = append(out, kv)
	}
	if cfg != "" {
		out = append(out, enginev1.PluginConfigEnv+"="+cfg)
	}
	return out
}

func killGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func waitExit(client *plugin.Client, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		if client.Exited() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return client.Exited()
}

func run() error {
	if len(os.Args) != 4 {
		return fmt.Errorf("usage: probe <binary> <config> <expected-engine>")
	}
	bin, cfg, expected := os.Args[1], os.Args[2], os.Args[3]
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cmd := exec.Command(bin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = sanitizedEnv(os.Environ(), cfg)
	stderr := &lockedBuffer{}
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  enginev1.Handshake(),
		Plugins:          plugin.PluginSet{enginev1.PluginName: &enginev1.GRPCPlugin{}},
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Cmd:              cmd,
		StartTimeout:     45 * time.Second,
		Managed:          false,
		SkipHostEnv:      true,
		Logger:           hclog.NewNullLogger(),
		Stderr:           stderr,
		SyncStdout:       io.Discard,
		SyncStderr:       io.Discard,
	})
	defer func() {
		killGroup(cmd)
		client.Kill()
	}()

	proto, err := client.Client()
	if err != nil {
		return fmt.Errorf("start/handshake failed: %w; stderr=%s", err, stderr.String())
	}
	dispensed, err := proto.Dispense(enginev1.PluginName)
	if err != nil {
		return fmt.Errorf("dispense %q failed: %w; stderr=%s", enginev1.PluginName, err, stderr.String())
	}
	c, ok := dispensed.(enginev1.EngineServiceClient)
	if !ok {
		return fmt.Errorf("dispensed %T, want EngineServiceClient", dispensed)
	}
	info, err := c.GetInfo(ctx, &enginev1.Empty{})
	if err != nil {
		return fmt.Errorf("GetInfo failed: %w; stderr=%s", err, stderr.String())
	}
	if info.GetName() != expected {
		return fmt.Errorf("EngineInfo.name=%q, want %q", info.GetName(), expected)
	}
	if info.GetProtocolVersion() == 0 || info.GetPluginVersion() == "" || info.GetSdkVersion() == "" {
		return fmt.Errorf("EngineInfo missing version fields: %v", info)
	}
	fmt.Printf("SMOKE_INFO engine=%s plugin_version=%s library_version=%q protocol_version=%d protocol_minor=%d sdk_version=%s\n",
		info.GetName(), info.GetPluginVersion(), info.GetLibraryVersion(),
		info.GetProtocolVersion(), info.GetProtocolMinor(), info.GetSdkVersion())
	if _, err := c.Shutdown(ctx, &enginev1.Empty{}); err != nil {
		return fmt.Errorf("Shutdown failed: %w", err)
	}
	if err := proto.Close(); err != nil {
		return fmt.Errorf("closing plugin protocol: %w", err)
	}
	if !waitExit(client, 5*time.Second) {
		return fmt.Errorf("plugin process did not exit after Shutdown (stderr=%s)", stderr.String())
	}
	fmt.Println("SMOKE_PROCESS_EXIT_OK")
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "SMOKE_FAIL:", err)
		os.Exit(1)
	}
}
GO_PROBE_EOF
    ( cd /work/repo && CGO_ENABLED=0 "$GO_BIN" build -mod=readonly -trimpath -o /work/smoke/probe ./runner_smoke )
    set +e
    SMOKE_OUTPUT="$(env -i \
        PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
        HOME=/work/home TMPDIR=/work/tmp LC_ALL=C.UTF-8 LANG=C.UTF-8 TZ=UTC \
        LD_LIBRARY_PATH= \
        /work/smoke/probe "$BIN_UNPACKED" "$SMOKE_CFG" "$ENGINE" 2>&1)"
    SMOKE_RC=$?
    set -e
    printf '%s\n' "$SMOKE_OUTPUT"
    if [ "$SMOKE_RC" != 0 ] || ! printf '%s\n' "$SMOKE_OUTPUT" | grep -q '^SMOKE_PROCESS_EXIT_OK'; then
        printf 'status=failed\nengine=%s\nrc=%s\nnote=%s\n' "$ENGINE" "$SMOKE_RC" "$SMOKE_NOTE" > "$ART/${ENGINE}.smoke.txt"
        FAIL "unpacked bundle handshake/version smoke failed (rc=$SMOKE_RC)"
    fi
    printf 'status=passed\nengine=%s\nnote=%s\n' "$ENGINE" "$SMOKE_NOTE" > "$ART/${ENGINE}.smoke.txt"
    printf 'SMOKE_STATUS=passed engine=%s\n' "$ENGINE" >> "$ART/${ENGINE}.smoke.txt"
else
    printf 'status=skipped\nengine=%s\nnote=%s\n' "$ENGINE" "$SMOKE_NOTE" > "$ART/${ENGINE}.smoke.txt"
    printf 'SMOKE_SKIPPED engine=%s note=%s\n' "$ENGINE" "$SMOKE_NOTE"
fi

LOG "artifacts"
ls -la "$ART"
sha256sum "$ARCHIVE"
echo "NATIVE_CONTAINER_BUILD_OK engine=${ENGINE} bundle=${BUNDLE} archive=${ARCHIVE} manifest=${MANIFEST_NAME} plugin_version=${PLUGIN_VERSION_DETECTED}"
INSIDE_EOF

# Run isolated: no network, read-only root, only /work writable, no devices
# beyond Docker's minimal /dev, no host HOME/D-Bus/socket mounts, non-root user.
env_args=(
    -e "ENGINE=$ENGINE"
    -e "ARCH=$ARCH"
    -e "DISTRO=$DISTRO"
    -e "GO_VERSION=$GO_VERSION"
    -e "GO_BIN=/usr/local/go/bin/go"
    -e "EPOCH=$EPOCH"
    -e "JOBS=$JOBS"
    -e "REVISION=$REVISION"
    -e "PLUGIN_VERSION=$PLUGIN_VERSION"
    -e "SMOKE_PROVIDED=$SMOKE_PROVIDED"
    -e "GOROOT=/usr/local/go"
    -e "GOPATH=/work/gopath"
    -e "GOMODCACHE=/work/gopath/pkg/mod"
    -e "GOCACHE=/work/gocache"
    -e "GOTOOLCHAIN=local"
    -e "GOPROXY=off"
    -e "GOSUMDB=off"
    -e "CGO_ENABLED=1"
    -e "SOURCE_DATE_EPOCH=$EPOCH"
    -e "HOME=/work/home"
    -e "TMPDIR=/work/tmp"
    -e "LC_ALL=C.UTF-8"
    -e "LANG=C.UTF-8"
    -e "TZ=UTC"
    -e "PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)
set +e
CONTAINER_STARTED=1
docker run --rm --name "$CNAME" \
    --network none \
    --read-only \
    --cap-drop ALL \
    --security-opt no-new-privileges \
    --pids-limit 4096 \
    --user "$(id -u):$(id -g)" \
    -v "$WORKDIR:/work:rw" \
    -w /work \
    "${env_args[@]}" \
    "$IMAGE" bash /work/inside.sh > "$WORKDIR/docker.log" 2>&1
DOCKER_RC=$?
set -e
CONTAINER_STARTED=0
if [ "$DOCKER_RC" != 0 ]; then
    mkdir -p "$OUT_PARENT" 2>/dev/null || true
    FAILED_LOG="$OUT_PARENT/${ENGINE}.container-build.failed.log"
    cp -a "$WORKDIR/docker.log" "$FAILED_LOG" 2>/dev/null || true
    printf 'ERROR: containerized build failed (exit %s); log: %s\n' "$DOCKER_RC" "$FAILED_LOG" >&2
    tail -n 80 "$WORKDIR/docker.log" >&2 || true
    exit "$DOCKER_RC"
fi

# Verify expected container outputs and finalize bundle + sidecar/report/archive.
BUNDLE_STAGED="$WORKDIR/workout/${ENGINE}-bundle"
ART_STAGED="$WORKDIR/artifacts"
[ -d "$BUNDLE_STAGED" ] || die "container returned without bundle directory"
[ -f "$ART_STAGED/${ENGINE}.host-requirements.json" ] || die "container returned without host-requirements sidecar"
[ -f "$ART_STAGED/${ENGINE}.elf-report.json" ] || die "container returned without ELF audit report"
[ -f "$ART_STAGED/${ENGINE}.smoke.txt" ] || die "container returned without smoke status"
archive_count="$(find "$ART_STAGED" -maxdepth 1 -type f -name "${ENGINE}-*-linux-${ARCH}.tar.gz" | wc -l)"
[ "$archive_count" = "1" ] || die "expected one bundle archive, found $archive_count"
ARCHIVE_STAGED="$(find "$ART_STAGED" -maxdepth 1 -type f -name "${ENGINE}-*-linux-${ARCH}.tar.gz" -print -quit)"
[ -f "${ARCHIVE_STAGED}.sha256" ] || die "container returned without archive .sha256"

mkdir -p "$OUT_PARENT"
if [ -e "$OUT" ]; then
    [ "$FORCE" = 1 ] || die "--out exists (pass --force to replace): $OUT"
    [ ! -L "$OUT" ] && [ -d "$OUT" ] || die "--out must be a real directory: $OUT"
    rm -rf -- "$OUT"
fi
mkdir -p "$OUT"
cp -a "$BUNDLE_STAGED/." "$OUT/"
[ -x "$OUT/voicego-engine-${ENGINE}" ] || die "final bundle missing executable engine binary"

for f in "${ENGINE}.host-requirements.json" "${ENGINE}.elf-report.json" "${ENGINE}.smoke.txt"; do
    cp -a "$ART_STAGED/$f" "$OUT_PARENT/$f"
done
cp -a "$ARCHIVE_STAGED" "$OUT_PARENT/"
cp -a "${ARCHIVE_STAGED}.sha256" "$OUT_PARENT/"
LOG_DST="$OUT_PARENT/${ENGINE}.container-build.log"
cp -a "$WORKDIR/docker.log" "$LOG_DST"

if [ "$KEEP_WORK" = 1 ]; then
    printf 'kept workdir: %s\n' "$WORKDIR" >&2
fi
printf 'OK: engine=%s bundle=%s\n' "$ENGINE" "$OUT"
printf '    sidecar=%s\n' "$OUT_PARENT/${ENGINE}.host-requirements.json"
printf '    report=%s\n' "$OUT_PARENT/${ENGINE}.elf-report.json"
printf '    archive=%s\n' "$OUT_PARENT/$(basename "$ARCHIVE_STAGED")"
printf '    smoke=%s\n' "$OUT_PARENT/${ENGINE}.smoke.txt"
printf '    log=%s\n' "$LOG_DST"
sha256sum "$OUT_PARENT/$(basename "$ARCHIVE_STAGED")"
