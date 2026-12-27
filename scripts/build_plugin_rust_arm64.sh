#!/usr/bin/env bash
# Build a voicego engine plugin's dependency-free Rust staticlib for
# aarch64-unknown-linux-gnu and stage it for cgo cross-compilation.
#
# Usage: build_plugin_rust_arm64.sh --engine-dir DIR --lib NAME [--target TRIPLE]
#   --engine-dir  Rust crate root (contains Cargo.toml)
#   --lib         Cargo library name (e.g. my_engine_tts -> libmy_engine_tts.a)
# Output: <engine-dir>/dist/lib/aarch64-unknown-linux-gnu/lib<NAME>.a
#
# Requires the project-local Rust toolchain (or cargo on PATH) with the
# aarch64-unknown-linux-gnu rust-std target installed and the host
# aarch64-linux-gnu-gcc cross toolchain. Never uses sudo or the network.
set -Eeuo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "$SCRIPT_DIR/.." && pwd)"
ENGINE_DIR=""
LIB_NAME=""
TARGET="aarch64-unknown-linux-gnu"

while [ $# -gt 0 ]; do
    case "$1" in
        --engine-dir) ENGINE_DIR=$2; shift 2 ;;
        --engine-dir=*) ENGINE_DIR=${1#*=}; shift ;;
        --lib) LIB_NAME=$2; shift 2 ;;
        --lib=*) LIB_NAME=${1#*=}; shift ;;
        --target) TARGET=$2; shift 2 ;;
        --target=*) TARGET=${1#*=}; shift ;;
        -h|--help) sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "build_plugin_rust_arm64.sh: unknown argument: $1" >&2; exit 2 ;;
    esac
done
if [ -z "$ENGINE_DIR" ] || [ -z "$LIB_NAME" ]; then
    echo "build_plugin_rust_arm64.sh: --engine-dir and --lib are required" >&2
    exit 2
fi
if [ ! -f "$ENGINE_DIR/Cargo.toml" ]; then
    echo "build_plugin_rust_arm64.sh: no Cargo.toml in $ENGINE_DIR" >&2
    exit 1
fi
ENGINE_DIR="$(cd -- "$ENGINE_DIR" && pwd)"

# Load the project-local Rust toolchain when cargo is not on PATH.
if ! command -v cargo >/dev/null 2>&1; then
    TOOLCHAIN_ROOT="${VOICEGO_RUST_TOOLCHAIN:-$REPO_ROOT/.toolchain/rust}"
    if [ -d "$TOOLCHAIN_ROOT/rustup/toolchains" ] && [ -x "$TOOLCHAIN_ROOT/cargo/bin/cargo" ]; then
        export CARGO_HOME="${CARGO_HOME:-$TOOLCHAIN_ROOT/cargo}"
        export RUSTUP_HOME="${RUSTUP_HOME:-$TOOLCHAIN_ROOT/rustup}"
        tc="$(find "$TOOLCHAIN_ROOT/rustup/toolchains" -mindepth 1 -maxdepth 1 -type d | sort | head -n 1)"
        export PATH="$tc/bin:$TOOLCHAIN_ROOT/cargo/bin:$PATH"
    else
        echo "build_plugin_rust_arm64.sh: cargo not found on PATH and no local toolchain at $TOOLCHAIN_ROOT" >&2
        exit 1
    fi
fi

if ! command -v rustc >/dev/null 2>&1; then
    echo "build_plugin_rust_arm64.sh: rustc not found on PATH" >&2
    exit 1
fi

# Verify the target std is installed and give an actionable local fix.
if ! rustc --print target-list | grep -qx "$TARGET"; then
    echo "build_plugin_rust_arm64.sh: unknown Rust target $TARGET" >&2
    exit 1
fi
if ! rustc --print sysroot >/dev/null 2>&1 || [ ! -d "$(rustc --print sysroot)/lib/rustlib/$TARGET/lib" ]; then
    echo "build_plugin_rust_arm64.sh: Rust target $TARGET is not installed; run: rustup target add $TARGET (with the project-local RUSTUP_HOME/CARGO_HOME)" >&2
    exit 1
fi

case "$TARGET" in
    aarch64-unknown-linux-gnu)
        CROSS_CC="${AARCH64_CC:-aarch64-linux-gnu-gcc}"
        CROSS_AR="${AARCH64_AR:-aarch64-linux-gnu-ar}"
        ENV_SUFFIX="aarch64_unknown_linux_gnu"
        TARGET_DIR_NAME="aarch64-unknown-linux-gnu"
        ;;
    *)
        echo "build_plugin_rust_arm64.sh: unsupported target $TARGET" >&2
        exit 2
        ;;
esac
if ! command -v "$CROSS_CC" >/dev/null 2>&1; then
    echo "build_plugin_rust_arm64.sh: cross compiler $CROSS_CC not found" >&2
    exit 1
fi
if ! command -v "$CROSS_AR" >/dev/null 2>&1; then
    echo "build_plugin_rust_arm64.sh: cross archiver $CROSS_AR not found" >&2
    exit 1
fi

export "CC_${ENV_SUFFIX}=$CROSS_CC"
export "AR_${ENV_SUFFIX}=$CROSS_AR"
export "CARGO_TARGET_${ENV_SUFFIX^^}_LINKER=$CROSS_CC"
export CARGO_TARGET_DIR="${CARGO_TARGET_DIR:-$ENGINE_DIR/target}"
export CARGO_BUILD_JOBS="${CARGO_BUILD_JOBS:-4}"

cd "$ENGINE_DIR"
cargo build --release --lib --target "$TARGET"
STATIC="$CARGO_TARGET_DIR/$TARGET_DIR_NAME/release/lib${LIB_NAME}.a"
if [ ! -f "$STATIC" ]; then
    echo "build_plugin_rust_arm64.sh: expected staticlib missing: $STATIC" >&2
    exit 1
fi
DEST="$ENGINE_DIR/dist/lib/$TARGET_DIR_NAME"
install -d "$DEST"
install -m 0644 "$STATIC" "$DEST/lib${LIB_NAME}.a"
echo "staged arm64 staticlib: $DEST/lib${LIB_NAME}.a"
