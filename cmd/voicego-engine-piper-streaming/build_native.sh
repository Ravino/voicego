#!/usr/bin/env bash
# Build the native voicego-engine-piper-streaming plugin and a signed plugin bundle
# (.tar.gz with plugin.json, plugin.json.sig, binary, runtime libs, config
# template, engine licenses and main LICENSE).
#
# Usage: build_native.sh [--engine-dir DIR] [--arch ARCH] [--out DIR]
#                        [--signing-key FILE] [--key-id ID]
#
# ENGINE_DIR defaults to $PIPER_STREAMING_ENGINE_DIR and must contain the pinned piper
# normalized engine release inputs: include/piper_streaming_tts.h, libpiper_streaming_tts.a (top
# level or lib/), declared runtime libraries under lib/, LICENSE and
# licenses/*.txt. Piper VITS model packs are separate catalog data assets and
# are NOT included.
# ARCH: amd64 (host default) or arm64 (cross-compiled with aarch64-linux-gnu-gcc).
# Default output: <repo>/build/piper-streaming-plugin
# Signing: Ed25519 plugin.json.sig; key defaults to
# ~/.config/voicego/trust/local-signing.key and key id voicego-local-2026.
set -Eeuo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/../.." && pwd)"
ENGINE_DIR="${PIPER_STREAMING_ENGINE_DIR:-}"
OUT="${PIPER_STREAMING_OUT:-$REPO_ROOT/build/piper-streaming-plugin}"
TARGET_ARCH=""
SIGNING_KEY="${PIPER_STREAMING_SIGNING_KEY:-${VOICEGO_PLUGIN_SIGNING_KEY:-${HOME:-}/.config/voicego/trust/local-signing.key}}"
KEY_ID="${PIPER_STREAMING_SIGNING_KEY_ID:-${VOICEGO_PLUGIN_SIGNING_KEY_ID:-voicego-local-2026}}"

while [ $# -gt 0 ]; do
    case "$1" in
        --engine-dir) ENGINE_DIR="$2"; shift 2 ;;
        --engine-dir=*) ENGINE_DIR="${1#*=}"; shift ;;
        --arch) TARGET_ARCH="$2"; shift 2 ;;
        --arch=*) TARGET_ARCH="${1#*=}"; shift ;;
        --out) OUT=$2; shift 2 ;;
        --out=*) OUT=${1#*=}; shift ;;
        --signing-key) SIGNING_KEY="$2"; shift 2 ;;
        --signing-key=*) SIGNING_KEY="${1#*=}"; shift ;;
        --key-id) KEY_ID="$2"; shift 2 ;;
        --key-id=*) KEY_ID="${1#*=}"; shift ;;
        -h|--help)
            sed -n '2,14p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *) echo "build_native.sh: unknown argument: $1" >&2; exit 2 ;;
    esac
done

if [ -z "$ENGINE_DIR" ]; then
    echo "build_native.sh: set PIPER_STREAMING_ENGINE_DIR or pass --engine-dir (extracted Piper normalized engine release directory)" >&2
    exit 2
fi
ENGINE_DIR="$(cd -- "$ENGINE_DIR" && pwd)"
if [ ! -f "$ENGINE_DIR/include/piper_streaming_tts.h" ]; then
    echo "build_native.sh: missing $ENGINE_DIR/include/piper_streaming_tts.h" >&2
    exit 1
fi
if [ ! -d "$ENGINE_DIR/licenses" ]; then
    echo "build_native.sh: missing $ENGINE_DIR/licenses (engine license notices)" >&2
    exit 1
fi
if [ ! -f "$ENGINE_DIR/LICENSE" ]; then
    echo "build_native.sh: missing $ENGINE_DIR/LICENSE" >&2
    exit 1
fi
RUNTIME_LIBS=(
    libonnxruntime.so
    libespeak-ng.so.1
    libstdc++.so.6
    libgcc_s.so.1
)
for lib in "${RUNTIME_LIBS[@]}"; do
    if [ ! -f "$ENGINE_DIR/lib/$lib" ]; then
        echo "build_native.sh: missing declared runtime library $ENGINE_DIR/lib/$lib" >&2
        exit 1
    fi
done

# Load the project-local Go toolchain when the environment has not set it up.
if ! command -v go >/dev/null 2>&1 && [ -f "$REPO_ROOT/.envrc" ]; then
    # shellcheck disable=SC1091
    . "$REPO_ROOT/.envrc"
fi
if ! command -v go >/dev/null 2>&1; then
    echo "build_native.sh: go not found (source $REPO_ROOT/.envrc or load the local toolchain)" >&2
    exit 1
fi

VERSION="$(sed -n 's/^[[:space:]]*\(const[[:space:]]\+\)\?pluginVersion[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\2/p' "$SCRIPT_DIR/engine.go" | head -n 1)"
if [ -z "$VERSION" ]; then
    echo "build_native.sh: could not read pluginVersion from engine.go" >&2
    exit 1
fi
HOST_ARCH="$(go env GOHOSTARCH)"
HOST_OS="$(go env GOHOSTOS)"
if [ -z "$TARGET_ARCH" ]; then
    TARGET_ARCH="$HOST_ARCH"
fi
case "$TARGET_ARCH" in
    aarch64) TARGET_ARCH=arm64 ;;
    amd64|arm64) ;;
    *) echo "build_native.sh: unsupported --arch $TARGET_ARCH (want amd64 or arm64)" >&2; exit 2 ;;
esac
if [ "$HOST_OS" != linux ]; then
    echo "build_native.sh: only Linux is supported (host GOOS=$HOST_OS)" >&2
    exit 1
fi
TARGET_OS=linux

STATICLIB="$ENGINE_DIR/libpiper_streaming_tts.a"
if [ ! -f "$STATICLIB" ] && [ -f "$ENGINE_DIR/lib/libpiper_streaming_tts.a" ]; then
    STATICLIB="$ENGINE_DIR/lib/libpiper_streaming_tts.a"
fi
if [ ! -f "$STATICLIB" ]; then
    echo "build_native.sh: missing libpiper_streaming_tts.a under $ENGINE_DIR" >&2
    exit 1
fi

if [ "$TARGET_ARCH" != "$HOST_ARCH" ]; then
    case "$TARGET_ARCH" in
        arm64) CROSS_CC="${AARCH64_CC:-aarch64-linux-gnu-gcc}" ;;
        amd64) CROSS_CC="${AMD64_CC:-x86_64-linux-gnu-gcc}" ;;
    esac
    if ! command -v "$CROSS_CC" >/dev/null 2>&1; then
        echo "build_native.sh: cross compiler $CROSS_CC not found for $TARGET_ARCH" >&2
        exit 1
    fi
fi

if [ ! -f "$SIGNING_KEY" ]; then
    echo "build_native.sh: signing key not found: $SIGNING_KEY" >&2
    echo "  create one with: python3 $REPO_ROOT/scripts/plugin_bundle_sign.py keygen --key ~/.config/voicego/trust/local-signing.key --pub ~/.config/voicego/trust/local-trust.pub --key-id voicego-local-2026" >&2
    exit 1
fi

mkdir -p "$OUT"
OUT="$(cd -- "$OUT" && pwd)"
if [ "$TARGET_ARCH" = "$HOST_ARCH" ]; then
    STAGE="$OUT"
else
    STAGE="$OUT/$TARGET_ARCH"
    mkdir -p "$STAGE"
    STAGE="$(cd -- "$STAGE" && pwd)"
fi
BUNDLE="$OUT/voicego-engine-piper-streaming-${VERSION}-linux-${TARGET_ARCH}.tar.gz"
rm -rf "$STAGE/licenses" "$STAGE"/LICENSE-ENGINE.txt
cd "$REPO_ROOT"

export CGO_ENABLED=1 GOOS="$TARGET_OS" GOARCH="$TARGET_ARCH"
export CGO_CFLAGS="-I$ENGINE_DIR/include"
LDFLAGS="$STATICLIB -L$ENGINE_DIR/lib -Wl,-rpath-link,$ENGINE_DIR/lib"
for lib in "${RUNTIME_LIBS[@]}"; do
    LDFLAGS="$LDFLAGS -l:$lib"
done
export CGO_LDFLAGS="$LDFLAGS -Wl,--no-as-needed -lm -lpthread -ldl"
if [ "$TARGET_ARCH" != "$HOST_ARCH" ]; then
    export CC="$CROSS_CC"
fi
go build -trimpath -buildvcs=false '-ldflags=-buildid= -s -w' -tags piper_streaming_real -o "$STAGE/voicego-engine-piper-streaming" ./cmd/voicego-engine-piper-streaming
chmod 0755 "$STAGE/voicego-engine-piper-streaming"
if ! command -v patchelf >/dev/null 2>&1; then
    echo "build_native.sh: patchelf is required to set the standard $ORIGIN runpath" >&2
    exit 1
fi
patchelf --set-rpath '$ORIGIN/lib:$ORIGIN' "$STAGE/voicego-engine-piper-streaming"
rm -rf "$STAGE/lib"
mkdir -p "$STAGE/lib"
for lib in "${RUNTIME_LIBS[@]}"; do
    install -m 0644 "$ENGINE_DIR/lib/$lib" "$STAGE/lib/$lib"
    patchelf --set-rpath '$ORIGIN' "$STAGE/lib/$lib"
done
install -m 0644 "$SCRIPT_DIR/piper-streaming.example.toml" "$STAGE/piper-streaming.example.toml"
install -m 0644 "$REPO_ROOT/LICENSE" "$STAGE/LICENSE.txt"
install -m 0644 "$ENGINE_DIR/LICENSE" "$STAGE/LICENSE-ENGINE.txt"
mkdir -p "$STAGE/licenses"
find "$ENGINE_DIR/licenses" -maxdepth 1 -type f \( -name '*.txt' -o -name '*.md' \) -print0 | while IFS= read -r -d '' src; do
    install -m 0644 "$src" "$STAGE/licenses/$(basename "$src")"
done

python3 - "$REPO_ROOT/scripts" "$STAGE" "$VERSION" <<'PY'
import hashlib, json, os, sys, tempfile
from pathlib import Path

scripts, out, version = sys.argv[1], Path(sys.argv[2]), sys.argv[3]
sys.path.insert(0, scripts)
import plugin_catalog_metadata as metadata

files = {}
for dirpath, _dirnames, filenames in os.walk(out):
    for filename in sorted(filenames):
        path = Path(dirpath) / filename
        rel = path.relative_to(out).as_posix()
        if rel in ("plugin.json", "plugin.json.sig") or path.is_symlink() or not path.is_file():
            continue
        digest = hashlib.sha256()
        size = 0
        with path.open("rb") as fh:
            for chunk in iter(lambda: fh.read(1 << 20), b""):
                digest.update(chunk)
                size += len(chunk)
        mode = "0755" if path.stat().st_mode & 0o111 else "0644"
        files[rel] = {"sha256": digest.hexdigest(), "size": size, "mode": mode}
files = {k: files[k] for k in sorted(files)}
manifest = metadata.manifest_metadata(
    "piper-streaming", version, os.environ.get("PIPER_STREAMING_SOURCE_REVISION", "local"), files
)
with tempfile.NamedTemporaryFile("w", dir=out, delete=False, encoding="utf-8") as tf:
    tf.write(json.dumps(manifest, indent=2, ensure_ascii=False, sort_keys=True) + "\n")
    tmp = tf.name
os.chmod(tmp, 0o644)
os.replace(tmp, os.path.join(out, "plugin.json"))
PY

python3 "$REPO_ROOT/scripts/plugin_bundle_sign.py" sign-manifest \
    --manifest "$STAGE/plugin.json" --key "$SIGNING_KEY" --key-id "$KEY_ID" \
    --out "$STAGE/plugin.json.sig"

# -blocking-factor=1 + USTAR keep the uncompressed stream at the 1024-byte
# end-of-archive marker: voicego's bundle reader rejects GNU tar's default
# 10 KiB record padding as trailing bytes after the end marker.
TAR_FILES=(plugin.json plugin.json.sig voicego-engine-piper-streaming piper-streaming.example.toml LICENSE.txt
           LICENSE-ENGINE.txt)
for lib in "${RUNTIME_LIBS[@]}"; do TAR_FILES+=("lib/$lib"); done
if [ -d "$STAGE/licenses" ]; then
    while IFS= read -r rel; do TAR_FILES+=("$rel"); done < <(cd "$STAGE" && find licenses -maxdepth 1 -type f -printf '%p\n' | sort)
fi
tar -C "$STAGE" --format=ustar --blocking-factor=1 --sort=name \
    --owner=0 --group=0 --numeric-owner \
    -czf "$BUNDLE" "${TAR_FILES[@]}"

echo "built native plugin: $STAGE/voicego-engine-piper-streaming ($TARGET_ARCH)"
echo "built signed bundle: $BUNDLE (key_id=$KEY_ID)"
