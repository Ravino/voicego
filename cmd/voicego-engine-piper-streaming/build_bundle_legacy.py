#!/usr/bin/env python3
"""FROZEN LEGACY builder for pre-1.1.0 piper-streaming plugin bundles.

Retained for the ADR-0024 deprecation window so the legacy in-repo source
recipe (piper-streaming-source / piper-streaming-source-build-v1) can still
rebuild already-published versions. New bundles are built by build_bundle.py
from the normalized external engine input.

The bundle contains the streaming Piper plugin binary linked with the
piper_streaming_real tag, the directly linked ONNX Runtime and backported
eSpeak NG runtime libraries and their non-glibc closure under lib/ (resolved
through $ORIGIN/lib), the example engine config, the plugin/eSpeak NG/ORT
notices (including the eSpeak NG corresponding-source offer) and a schema-2
plugin.json manifest. Split streaming voice bundles are NOT bundled: they are
supplied by the catalog or the user and referenced from models_path.

The output directory must be absent or empty unless --force is given.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_SCRIPTS = SCRIPT_DIR.parents[1] / "scripts"
if str(REPO_SCRIPTS) not in sys.path:
    sys.path.insert(0, str(REPO_SCRIPTS))

import native_bundle_common as native  # noqa: E402
import plugin_catalog_common as common  # noqa: E402

ENGINE = "piper-streaming"
PLUGIN_BIN = "voicego-engine-piper-streaming"
EXAMPLE_CONFIG = "piper-streaming.example.toml"
PLUGIN_LICENSE = "LICENSE.txt"
ESPEAK_LICENSE = "espeak-ng-LICENSE.txt"
ESPEAK_SOURCE_OFFER = "espeak-ng-SOURCE-OFFER.txt"
ORT_LICENSE = "onnxruntime-LICENSE.txt"
PACKAGE = "./cmd/voicego-engine-piper-streaming"
PLUGIN_SOURCE_REL = "cmd/voicego-engine-piper-streaming/engine.go"
PLUGIN_VERSION_FALLBACK = "1.0.2"
ESPEAK_SONAME = "libespeak-ng.so.1"
ORT_SONAME = "libonnxruntime.so"
LIB_FILES = (ESPEAK_SONAME, ORT_SONAME)
REQUIRED_HEADERS = (
    "espeak-ng/encoding.h",
    "espeak-ng/espeak_ng.h",
    "espeak-ng/speak_lib.h",
)
BACKPORT_SYMBOL = "espeak_TextToPhonemesWithTerminator"
EXPECTED_ORT_API_VERSION = "24"
ORT_VERSION = "1.24.4"
# Canonical pre-patchelf input pins: libonnxruntime.so extracted per arch from
# the pinned k2-fsa/sherpa-onnx-go-linux archive (plugins/upstreams.lock.json,
# commit b8fe2b0a5eacb71198da811b1f4139350759c9f5). Bundled output bytes vary
# with the patchelf version, so the input is pinned by digest/size and the
# final digest is recorded in BUILD-INPUTS.json.
ORT_PINS = {
    "amd64": (
        "88468d42d3381c18a7bd3f99a01f07293ff8c9e38f71fd5bcc5fa08c101d31bf",
        25008897,
    ),
    "arm64": (
        "7b31d696ba5020ae72c967e499e802af8123778f1540237bff155db15fe0d7d7",
        32116504,
    ),
}
ESPEAK_VERSION = "1.52.0"
ESPEAK_COMMIT = "4870adfa25b1a32b4361592f1be8a40337c58d6c"
ESPEAK_ARCHIVE_URL = (
    "https://github.com/espeak-ng/espeak-ng/archive/"
    f"{ESPEAK_COMMIT}.tar.gz"
)
ESPEAK_ARCHIVE_SHA256 = "cd83f84c4e495f281ac14e919aecf2834306ec1ea1b498de8ef6000f3a0f90de"
ESPEAK_ARCHIVE_SIZE = 17747711
ESPEAK_PATCH_REL = "scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch"
ESPEAK_PATCH_SHA256 = "751c199210a2d36b73d5056b4a85b80a2fbdbfdb3b657f23f752a13f7e219de7"
ESPEAK_PRE_PATCH_SHA256 = {
    "src/libespeak-ng/speech.c": "70584c853082141ae4c1de6254e4601085ea0ca06054fb8055852fb2768a70bf",
    "src/include/espeak-ng/speak_lib.h": "3218ca1573c58f0191830425ca2ebc823f63895de5967b0d1dced987830bfdce",
    "configure.ac": "7cfaf6486602088ebed146537c78f9b67a557f8f1e57f8f458601cf4a7582c31",
}
ESPEAK_PATCHED_HEADER_SHA256 = "2221ea88ddbb9a439a4549cb7ac61604ae1016f3ba184572d2a21f9e9325d9ca"
BUILD_INPUTS_JSON = "BUILD-INPUTS.json"
SOURCE_URL = "https://github.com/Ravino/voicego"
DISPLAY_NAME = "Piper Streaming (split VITS, ONNX Runtime)"
DESCRIPTION = (
    "Optional streaming Piper VITS speech engine with pre-split ONNX encoder/"
    "decoder models, direct ONNX Runtime 1.24.4 and a pinned eSpeak NG "
    "phonemizer; bundle libraries are private and voice models are supplied "
    "by the catalog or the user."
)
MODELS_DEFAULT = "~/.local/share/voicego/models-streaming"
MODELS_FORMAT = (
    "pre-split Piper VITS streaming bundle directories containing encoder.onnx, "
    "decoder.onnx, tokens.txt, one *.onnx.json sidecar, split.json and "
    "espeak-ng-data/"
)
MODELS_SIZE_HINT = "65 MB or more per voice bundle"
MODELS_REQUIREMENT_ID = "piper_streaming_models"
MODELS_ASSET_KIND = "piper_streaming_model"


class BuildError(Exception):
    pass


def sha256_path(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def verify_pinned_ort(ort_lib_dir: Path, sha256: str, size: int) -> None:
    lib = ort_lib_dir / ORT_SONAME
    if lib.is_symlink() or not lib.is_file():
        raise BuildError(f"{ORT_SONAME} is not a regular file: {lib}")
    actual_sha = sha256_path(lib)
    actual_size = lib.stat().st_size
    if actual_sha != sha256:
        raise BuildError(
            f"{ORT_SONAME} sha256 mismatch: {actual_sha} (expected pinned {sha256})"
        )
    if actual_size != size:
        raise BuildError(
            f"{ORT_SONAME} size mismatch: {actual_size} (expected pinned {size})"
        )


def resolve_ort_pin(
    arch: str, sha_arg: str | None, size_arg: str | None
) -> tuple[str, int]:
    canonical = ORT_PINS.get(arch)
    if canonical is not None:
        want_sha, want_size = canonical
        if sha_arg and sha_arg.lower() != want_sha:
            raise BuildError(
                f"--ort-sha256 {sha_arg} does not match canonical {arch} ORT "
                f"{ORT_VERSION} pin {want_sha}"
            )
        if size_arg and int(size_arg) != want_size:
            raise BuildError(
                f"--ort-size {size_arg} does not match canonical {arch} ORT "
                f"{ORT_VERSION} pin {want_size}"
            )
        return want_sha, want_size
    if not sha_arg or not size_arg:
        raise BuildError(
            f"arch {arch} has no canonical ORT pin; pass both --ort-sha256 and "
            "--ort-size with the pinned input digest/size"
        )
    sha = sha_arg.lower()
    if not re.fullmatch(r"[0-9a-f]{64}", sha):
        raise BuildError(f"--ort-sha256 must be 64 hex characters: {sha_arg}")
    try:
        size = int(size_arg)
    except ValueError as exc:
        raise BuildError(f"--ort-size must be a positive integer: {size_arg}") from exc
    if size <= 0:
        raise BuildError(f"--ort-size must be positive: {size_arg}")
    return sha, size


def verify_espeak_inputs(
    repo_root: Path,
    include_dir: Path,
    source_arg: str | None,
    archive_arg: str | None,
) -> dict:
    patch_path = repo_root / ESPEAK_PATCH_REL
    if not patch_path.is_file():
        raise BuildError(f"missing eSpeak NG backport patch: {patch_path}")
    patch_sha = sha256_path(patch_path)
    if patch_sha != ESPEAK_PATCH_SHA256:
        raise BuildError(
            f"eSpeak NG backport patch sha256 mismatch: {patch_sha} "
            f"(expected {ESPEAK_PATCH_SHA256})"
        )
    header = include_dir / "espeak-ng/speak_lib.h"
    header_sha = sha256_path(header)
    if header_sha != ESPEAK_PATCHED_HEADER_SHA256:
        raise BuildError(
            f"patched eSpeak NG header sha256 mismatch: {header_sha} "
            f"(expected {ESPEAK_PATCHED_HEADER_SHA256})"
        )
    archive_info = {
        "url": ESPEAK_ARCHIVE_URL,
        "sha256": ESPEAK_ARCHIVE_SHA256,
        "size": ESPEAK_ARCHIVE_SIZE,
        "verified": False,
    }
    if archive_arg:
        archive = _absolute(archive_arg)
        if not archive.is_file():
            raise BuildError(f"--espeak-archive not found: {archive}")
        archive_sha = sha256_path(archive)
        archive_size = archive.stat().st_size
        if archive_sha != ESPEAK_ARCHIVE_SHA256:
            raise BuildError(
                f"--espeak-archive sha256 mismatch: {archive_sha} "
                f"(expected {ESPEAK_ARCHIVE_SHA256})"
            )
        if archive_size != ESPEAK_ARCHIVE_SIZE:
            raise BuildError(
                f"--espeak-archive size mismatch: {archive_size} "
                f"(expected {ESPEAK_ARCHIVE_SIZE})"
            )
        archive_info["verified"] = True
    source_info: dict | None = None
    if source_arg:
        src = _absolute(source_arg)
        if not (src / "configure.ac").is_file() and (src / "source/configure.ac").is_file():
            src = src / "source"
        if not (src / "configure.ac").is_file():
            raise BuildError(f"--espeak-source has no configure.ac: {src}")
        actual = {}
        for rel, expected in ESPEAK_PRE_PATCH_SHA256.items():
            p = src / rel
            if not p.is_file():
                raise BuildError(f"--espeak-source missing {rel}: {src}")
            got = sha256_path(p)
            if got != expected:
                raise BuildError(
                    f"eSpeak NG source hash mismatch for {rel}: {got} "
                    f"(expected clean pinned pre-patch {expected})"
                )
            actual[rel] = got
        source_info = {"verified": True, "pre_patch_sha256": actual}
    return {
        "patch": {
            "path": ESPEAK_PATCH_REL,
            "sha256": patch_sha,
            "verified": True,
        },
        "patched_header_sha256": header_sha,
        "archive": archive_info,
        "source_tree": source_info,
    }


def _absolute(value: Path | str) -> Path:
    return Path(os.path.abspath(os.path.expanduser(os.fspath(value))))


def run_checked(
    argv: list[str], *, cwd: Path, env: dict[str, str], what: str
) -> subprocess.CompletedProcess[str]:
    try:
        proc = subprocess.run(
            argv,
            cwd=str(cwd),
            env=env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            check=False,
        )
    except OSError as exc:
        raise BuildError(f"cannot run {what}: {exc}") from exc
    if proc.returncode != 0:
        output = (proc.stdout or "").strip()
        tail = "\n".join(output.splitlines()[-15:])
        raise BuildError(f"{what} failed (exit {proc.returncode}):\n{tail}")
    return proc


def find_go(repo_root: Path, override: str | None) -> Path:
    candidates: list[Path] = []
    if override:
        candidates.append(_absolute(override))
    elif os.environ.get("GO"):
        candidates.append(_absolute(os.environ["GO"]))
    candidates.append(repo_root / ".toolchain/go/bin/go")
    found = shutil.which("go")
    if found:
        candidates.append(Path(found))
    for candidate in candidates:
        if candidate.is_file() and os.access(candidate, os.X_OK):
            return candidate
    raise BuildError(
        "Go toolchain not found; pass --go PATH or export GO/PATH "
        "(project-local toolchain: .toolchain/go/bin/go)"
    )


def _valid_goroot(path: Path) -> bool:
    return (path / "src/runtime").is_dir() and (path / "pkg/tool").is_dir()


def build_env(
    repo_root: Path,
    go_path: Path,
    tmp_dir: Path,
    include_dir: Path,
    espeak_lib_dir: Path,
    espeak_link_dir: Path,
    ort_lib_dir: Path,
) -> dict[str, str]:
    env = dict(os.environ)
    env["LC_ALL"] = "C"
    env["LANG"] = "C"
    env["TZ"] = "UTC"
    env.pop("LANGUAGE", None)
    env["TMPDIR"] = str(tmp_dir)
    env["CGO_ENABLED"] = "1"
    goroot = env.get("GOROOT")
    if goroot and not _valid_goroot(Path(goroot)):
        env.pop("GOROOT", None)
    env["GOTOOLCHAIN"] = "local"
    env["GOPROXY"] = "off"
    toolchain = repo_root / ".toolchain"
    if toolchain.is_dir():
        if not env.get("GOPATH") and (toolchain / "gopath").is_dir():
            env["GOPATH"] = str(toolchain / "gopath")
        if not env.get("GOCACHE") and (toolchain / "gocache").is_dir():
            env["GOCACHE"] = str(toolchain / "gocache")
    if not env.get("GOROOT"):
        derived = go_path.resolve().parent.parent
        if _valid_goroot(derived):
            env["GOROOT"] = str(derived)
    go_bin = str(go_path.parent)
    env["PATH"] = go_bin + os.pathsep + env.get("PATH", "")

    cflags = [f"-I{include_dir}"]
    existing_cflags = env.get("CGO_CFLAGS", "").strip()
    if existing_cflags:
        cflags.insert(0, existing_cflags)
    env["CGO_CFLAGS"] = " ".join(cflags)

    ldflags = [
        f"-L{espeak_link_dir}",
        f"-L{espeak_lib_dir}",
        f"-L{ort_lib_dir}",
        f"-Wl,-rpath-link,{espeak_lib_dir}",
        f"-Wl,-rpath-link,{ort_lib_dir}",
    ]
    existing_ldflags = env.get("CGO_LDFLAGS", "").strip()
    if existing_ldflags:
        ldflags.insert(0, existing_ldflags)
    env["CGO_LDFLAGS"] = " ".join(ldflags)
    return env


def _lib_candidates(root: Path) -> list[Path]:
    machine = platform.machine().lower()
    multiarch = {
        "x86_64": ["x86_64-linux-gnu"],
        "amd64": ["x86_64-linux-gnu"],
        "aarch64": ["aarch64-linux-gnu"],
        "arm64": ["aarch64-linux-gnu"],
    }.get(machine, [])
    roots = [root]
    if (root / "usr").is_dir() or (root / "include").is_dir():
        roots.append(root / "usr")
    out: list[Path] = []
    for base in roots:
        for arch in multiarch:
            out.append(base / "lib" / arch)
            out.append(base / "usr/lib" / arch)
        out.extend(base.glob("lib/*-linux-gnu"))
        out.extend(base.glob("usr/lib/*-linux-gnu"))
        out.extend([base / "lib64", base / "lib", base / "usr/lib64", base / "usr/lib"])
    seen: set[Path] = set()
    uniq: list[Path] = []
    for candidate in out:
        if candidate not in seen:
            seen.add(candidate)
            uniq.append(candidate)
    return uniq


def _has_headers(include_dir: Path) -> bool:
    return all((include_dir / rel).is_file() for rel in REQUIRED_HEADERS)


def locate_espeak_ng(
    root_arg: str | None,
    include_arg: str | None,
    lib_arg: str | None,
) -> tuple[Path, Path]:
    include_candidates: list[Path] = []
    lib_candidates: list[Path] = []
    if include_arg:
        include_candidates.append(_absolute(include_arg))
    if lib_arg:
        lib_candidates.append(_absolute(lib_arg))
    if root_arg:
        root = _absolute(root_arg)
        if not root.is_dir():
            raise BuildError(f"--espeak-ng-root is not a directory: {root}")
        candidates = [root] if _has_headers(root / "include") else []
        if _has_headers(root / "usr/include"):
            candidates.append(root / "usr")
        if not candidates:
            candidates = [root, root / "usr"]
        include_candidates.extend(c / "include" for c in candidates)
        lib_candidates.extend(_lib_candidates(root))
    else:
        include_candidates.extend([Path("/usr/local/include"), Path("/usr/include")])
        lib_candidates.extend(_lib_candidates(Path("/usr/local")))
        lib_candidates.extend(_lib_candidates(Path("/")))

    include_dir = None
    for candidate in include_candidates:
        if _has_headers(candidate):
            include_dir = candidate
            break
    if include_dir is None:
        raise BuildError(
            "eSpeak NG development headers not found "
            "(espeak-ng/espeak_ng.h, espeak-ng/speak_lib.h, espeak-ng/encoding.h).\n"
            "Build the patched runtime with scripts/build_piper_streaming_native.sh "
            "or pass --espeak-ng-root PREFIX / --include-dir DIR."
        )

    lib_dir = None
    for candidate in lib_candidates:
        if not candidate.is_dir():
            continue
        if (candidate / ESPEAK_SONAME).exists():
            lib_dir = candidate
            break
    if lib_dir is None:
        raise BuildError(
            "eSpeak NG runtime library not found (libespeak-ng.so.1).\n"
            "Build it with scripts/build_piper_streaming_native.sh or pass "
            "--lib-dir DIR / --espeak-ng-root PREFIX."
        )
    if not (lib_dir / ESPEAK_SONAME).is_file():
        raise BuildError(
            f"runtime library {ESPEAK_SONAME} is missing in {lib_dir}; "
            "stage the eSpeak NG runtime library in that directory."
        )
    return include_dir, lib_dir


def locate_ort_lib_dir(arg: str | None) -> Path:
    if not arg:
        raise BuildError(
            "--ort-lib-dir DIR is required (directory containing libonnxruntime.so)"
        )
    lib_dir = _absolute(arg)
    if not lib_dir.is_dir():
        raise BuildError(f"--ort-lib-dir is not a directory: {lib_dir}")
    lib = lib_dir / ORT_SONAME
    if not lib.is_file():
        raise BuildError(f"{ORT_SONAME} not found in --ort-lib-dir: {lib}")
    return lib_dir


def verify_espeak_backport(
    include_dir: Path, espeak_lib_dir: Path, readelf_path: str
) -> None:
    header = include_dir / "espeak-ng/speak_lib.h"
    try:
        text = header.read_text(encoding="utf-8", errors="replace")
    except OSError as exc:
        raise BuildError(f"cannot read eSpeak NG header {header}: {exc}") from exc
    if BACKPORT_SYMBOL not in text:
        raise BuildError(
            f"{header} does not declare {BACKPORT_SYMBOL}; apply "
            "scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch "
            "and rebuild eSpeak NG (scripts/build_piper_streaming_native.sh)."
        )
    lib = espeak_lib_dir / ESPEAK_SONAME
    try:
        proc = subprocess.run(
            [readelf_path, "--wide", "--dyn-syms", str(lib)],
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            check=False,
        )
    except OSError as exc:
        raise BuildError(f"cannot inspect {lib} with readelf: {exc}") from exc
    if proc.returncode != 0:
        raise BuildError(f"readelf failed for {lib} (exit {proc.returncode})")
    if BACKPORT_SYMBOL not in (proc.stdout or ""):
        raise BuildError(
            f"{lib} does not export {BACKPORT_SYMBOL}; the staged eSpeak NG "
            "library is not the patched build."
        )


def verify_ort_headers(repo_root: Path) -> None:
    header = repo_root / PACKAGE.removeprefix("./") / "third_party/onnxruntime/onnxruntime_c_api.h"
    if not header.is_file():
        raise BuildError(f"vendored ONNX Runtime header missing: {header}")
    text = header.read_text(encoding="utf-8", errors="replace")
    if not re.search(
        rf"^\s*#\s*define\s+ORT_API_VERSION\s+{EXPECTED_ORT_API_VERSION}\b",
        text,
        flags=re.MULTILINE,
    ):
        raise BuildError(
            f"{header} does not pin ORT_API_VERSION {EXPECTED_ORT_API_VERSION} "
            "(expected ONNX Runtime 1.24.4 headers)"
        )


def verify_binary_needed(build_bin: Path, readelf_path: str) -> None:
    try:
        proc = subprocess.run(
            [readelf_path, "-d", str(build_bin)],
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            check=False,
        )
    except OSError as exc:
        raise BuildError(f"cannot inspect plugin binary with readelf: {exc}") from exc
    if proc.returncode != 0:
        raise BuildError(
            f"readelf -d failed for {build_bin} (exit {proc.returncode}):\n"
            f"{(proc.stdout or '').strip()[-1500:]}"
        )
    output = proc.stdout or ""
    needed = set(re.findall(r"\(NEEDED\)\s+Shared library:\s+\[([^\]]+)\]", output))
    missing = [name for name in LIB_FILES if name not in needed]
    if missing:
        raise BuildError(
            f"{build_bin} does not link required runtime libraries: {', '.join(missing)} "
            f"(NEEDED: {', '.join(sorted(needed))})"
        )


def locate_file(repo_root: Path, override: str | None, default_rel: str, what: str) -> Path:
    if override:
        path = _absolute(override)
    else:
        path = repo_root / default_rel
    if path.is_symlink() or not path.is_file():
        raise BuildError(f"{what} is not a regular file: {path}")
    if path.stat().st_size == 0:
        raise BuildError(f"{what} is empty: {path}")
    return path


def copy_regular_file(source: Path, destination: Path, mode: int, what: str) -> None:
    if source.is_symlink() or not source.is_file():
        raise BuildError(f"{what} is not a regular file: {source}")
    if source.stat().st_size == 0:
        raise BuildError(f"{what} is empty: {source}")
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source, destination)
    os.chmod(destination, mode)


def detect_plugin_version(repo_root: Path) -> str:
    try:
        text = (repo_root / PLUGIN_SOURCE_REL).read_text(encoding="utf-8")
    except OSError:
        return PLUGIN_VERSION_FALLBACK
    match = re.search(r'const\s+pluginVersion\s*=\s*"([^"]+)"', text)
    return match.group(1) if match else PLUGIN_VERSION_FALLBACK


def detect_revision(repo_root: Path) -> str:
    try:
        out = subprocess.check_output(
            ["git", "-C", str(repo_root), "rev-parse", "--short=12", "HEAD"],
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
        rev = out.decode("ascii", "strict").strip()
        if re.match(r"^[0-9a-f]{7,40}$", rev):
            return rev
    except (OSError, subprocess.SubprocessError, UnicodeDecodeError):
        pass
    return "source"


def runtime_search_dirs(seeds: list[Path], ldd_path: str) -> list[Path]:
    """Return default runtime search dirs plus dirs ldd resolves for *seeds*."""
    dirs = list(native.default_runtime_search_dirs())
    seen = set(dirs)
    env = os.environ.copy()
    env.pop("LD_LIBRARY_PATH", None)
    for seed in seeds:
        if not seed.is_file():
            continue
        try:
            proc = subprocess.run(
                [ldd_path, "--", str(seed)],
                env=env,
                text=True,
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                check=False,
            )
        except OSError:
            continue
        for line in (proc.stdout or "").splitlines():
            if "=>" not in line:
                continue
            rest = line.split("=>", 1)[1].strip()
            target = rest.split()[0] if rest else ""
            if not target.startswith("/"):
                continue
            parent = Path(target).parent
            if parent.is_dir() and parent not in seen:
                seen.add(parent)
                dirs.append(parent)
    return dirs


def make_link_dir(lib_dir: Path, link_dir: Path, soname: str) -> None:
    link_dir.mkdir(parents=True, exist_ok=True)
    if (lib_dir / soname).exists() and not (link_dir / soname).exists():
        os.symlink(lib_dir / soname, link_dir / soname)
    base = soname.split(".so.", 1)[0] + ".so"
    if not (link_dir / base).exists() and (lib_dir / soname).exists():
        os.symlink(lib_dir / soname, link_dir / base)


def validate_out_dir(out: Path, force: bool) -> Path:
    if out.is_symlink():
        raise BuildError(f"output path must not be a symlink: {out}")
    if out.exists():
        if not out.is_dir():
            raise BuildError(f"output path exists and is not a directory: {out}")
        entries = list(out.iterdir())
        if entries and not force:
            raise BuildError(
                f"output directory must be absent or empty: {out} "
                f"({len(entries)} existing entries; use --force to replace)"
            )
        if force and out.resolve() in (Path("/"), Path.home().resolve()):
            raise BuildError(f"refusing to replace unsafe output directory: {out}")
    return out


def finalize_bundle(stage: Path, out: Path, force: bool) -> None:
    out = validate_out_dir(out, force)
    out.parent.mkdir(parents=True, exist_ok=True)
    backup: Path | None = None
    if out.exists() and any(out.iterdir()):
        backup = Path(tempfile.mkdtemp(prefix=f".{out.name}.old-", dir=out.parent))
        backup.rmdir()
        os.rename(out, backup)
    try:
        os.rename(stage, out)
    except OSError as exc:
        if backup is not None and backup.exists() and not out.exists():
            os.rename(backup, out)
        raise BuildError(f"cannot publish bundle atomically at {out}: {exc}") from exc
    if backup is not None:
        shutil.rmtree(backup, ignore_errors=True)


def _bundled_library(req_id: str, soname: str, rel: str) -> dict:
    return {
        "id": req_id,
        "kind": "library",
        "soname": soname,
        "provided_by": ["bundled"],
        "bundled_path": rel,
        "optional": False,
    }


def _config_fields() -> list[dict]:
    return [
        {
            "key": "models_path",
            "type": "path",
            "description": (
                "Directory scanned for pre-split streaming Piper voice bundles; "
                "empty probes the documented user and system model directories."
            ),
            "group": "models",
            "default": "",
        },
        {
            "key": "default_voice",
            "type": "string",
            "description": (
                "Streaming voice name (the sidecar stem) loaded when a request "
                "omits the voice; empty selects the first catalogue entry."
            ),
            "group": "voices",
            "default": "",
        },
        {
            "key": "default_language",
            "type": "string",
            "description": (
                "Fallback wire language (BCP-47) used when a request omits both "
                "voice and language."
            ),
            "group": "voices",
            "default": "",
        },
        {
            "key": "num_threads",
            "type": "integer",
            "description": (
                "ONNX Runtime intra-op thread count for VITS inference; values "
                "<= 0 select the default of 4."
            ),
            "group": "latency",
            "default": 4,
            "min": 0,
        },
        {
            "key": "preload_voices",
            "type": "string_list",
            "description": (
                "Voice names to warm at init; omitted under lazy selects no "
                "warm-up, omitted under eager warms the default/first voice, "
                "and an explicit empty list disables preloading."
            ),
            "group": "voices",
        },
        {
            "key": "load",
            "type": "string",
            "description": (
                "Model load policy: lazy opens no ONNX sessions at init; eager "
                "warms the configured default/first or preload_voices."
            ),
            "group": "runtime",
            "default": "eager",
            "enum": ["lazy", "eager"],
        },
    ]


def _asset_kinds() -> dict:
    return {
        "contract_version": 1,
        "kinds": {
            MODELS_ASSET_KIND: {
                "class": "data",
                "display": {"singular": "streaming model", "plural": "streaming models"},
                "binding": {
                    "requirement": MODELS_REQUIREMENT_ID,
                    "runtime_key": "models_path",
                    "root": "requirement",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": [
                        "encoder.onnx",
                        "decoder.onnx",
                        "tokens.txt",
                        "espeak-ng-data/",
                        "split.json",
                        "*.onnx.json",
                    ],
                    "forbidden": ["*.tar*"],
                },
                "install_options": {
                    "type": "object",
                    "additionalProperties": False,
                    "properties": {
                        "variant": {"type": "string", "enum_source": "artifacts.variant"},
                        "initial_default": {"type": "bool", "default": True},
                    },
                },
                "seeds": [
                    {
                        "runtime_key": "default_voice",
                        "value_from": "asset.voice",
                        "only_if_option": "initial_default",
                    },
                    {
                        "runtime_key": "default_language",
                        "value_from": "asset.language",
                        "only_if_option": "initial_default",
                    },
                ],
            }
        },
    }


def build_manifest(
    version: str,
    revision: str,
    files: dict,
    host_requirements: dict,
) -> dict:
    try:
        common.validate_host_requirements(host_requirements, f"manifest {ENGINE}")
    except common.CatalogError as exc:
        raise BuildError(str(exc)) from exc
    if host_requirements.get("os") == "any" or host_requirements.get("arch") == "any":
        raise BuildError(f"manifest {ENGINE} host_requirements must describe a native bundle")

    requirements = [
        _bundled_library(
            "piper_streaming_libespeak_ng",
            ESPEAK_SONAME,
            f"lib/{ESPEAK_SONAME}",
        ),
        _bundled_library(
            "piper_streaming_libonnxruntime",
            ORT_SONAME,
            f"lib/{ORT_SONAME}",
        ),
        {
            "id": MODELS_REQUIREMENT_ID,
            "kind": "model_dir",
            "config_key": "models_path",
            "default": MODELS_DEFAULT,
            "provided_by": ["catalog", "user"],
            "format": MODELS_FORMAT,
            "size_hint": MODELS_SIZE_HINT,
            "hint_url": SOURCE_URL,
            "optional": False,
        },
    ]

    manifest = {
        "schema_version": 2,
        "engine": ENGINE,
        "plugin_version": version,
        "display_name": DISPLAY_NAME,
        "description": DESCRIPTION,
        "publisher": common.PUBLISHER,
        "source": {"url": SOURCE_URL, "revision": revision},
        "tags": [ENGINE, "piper", "piper_streaming_real"],
        "engine_defaults": {"load": "eager", "config_template": EXAMPLE_CONFIG},
        "compatibility": {
            "engine_protocol": {"major": common.PROTOCOL_MAJOR, "min_minor": 3},
            "min_voicego": common.MIN_VOICEGO,
        },
        "runtime": {"requirements": requirements},
        "files": files,
        "voices": {"mode": "dynamic"},
        "runtime_config": {
            "schema": 1,
            "additional_keys": False,
            "fields": _config_fields(),
        },
        "assets": _asset_kinds(),
    }
    try:
        common.validate_manifest(manifest)
    except common.CatalogError as exc:
        raise BuildError(f"manifest validation failed: {exc}") from exc
    return manifest


def build(args: argparse.Namespace) -> Path:
    repo_root = _absolute(args.repo)
    if not (repo_root / "go.mod").is_file():
        raise BuildError(f"not a voicego checkout (missing go.mod): {repo_root}")
    out = _absolute(args.out) if args.out else repo_root / "build/piper-streaming-bundle"
    out = validate_out_dir(out, args.force)

    go_path = find_go(repo_root, args.go)
    readelf_path = args.readelf or (shutil.which("readelf") or "")
    ldd_path = args.ldd or (shutil.which("ldd") or "")
    if not readelf_path or not os.access(readelf_path, os.X_OK):
        raise BuildError("required tool not found: readelf (binutils) or --readelf")
    if not ldd_path or not os.access(ldd_path, os.X_OK):
        raise BuildError("required tool not found: ldd or --ldd")
    maybe_patchelf = args.patchelf or os.environ.get("PATCHELF")
    try:
        native.patchelf_binary(maybe_patchelf)
    except native.BundleError as exc:
        raise BuildError(str(exc)) from exc

    try:
        arch = native.normalize_arch(args.arch)
    except native.BundleError as exc:
        raise BuildError(str(exc)) from exc

    verify_ort_headers(repo_root)
    ort_sha, ort_size = resolve_ort_pin(arch, args.ort_sha256, args.ort_size)
    include_dir, espeak_lib_dir = locate_espeak_ng(
        args.espeak_ng_root, args.include_dir, args.lib_dir
    )
    ort_lib_dir = locate_ort_lib_dir(args.ort_lib_dir)
    verify_pinned_ort(ort_lib_dir, ort_sha, ort_size)
    espeak_provenance = verify_espeak_inputs(
        repo_root, include_dir, args.espeak_source, args.espeak_archive
    )
    verify_espeak_backport(include_dir, espeak_lib_dir, readelf_path)
    plugin_version = args.version or detect_plugin_version(repo_root)
    revision = args.revision or detect_revision(repo_root)

    plugin_license = locate_file(
        repo_root, args.plugin_license,
        "cmd/voicego-engine-piper-streaming/LICENSE.txt", "plugin license",
    )
    espeak_license = locate_file(
        repo_root, args.espeak_license,
        "contrib/build/espeak-ng/espeak-ng-LICENSE.txt", "eSpeak NG license",
    )
    source_offer = locate_file(
        repo_root, args.espeak_source_offer,
        "cmd/voicego-engine-piper-streaming/espeak-ng-SOURCE-OFFER.txt",
        "eSpeak NG source offer",
    )
    ort_license = locate_file(
        repo_root, args.onnxruntime_license,
        "packaging/licenses/onnxruntime-LICENSE.txt", "ONNX Runtime license",
    )
    example_path = repo_root / PACKAGE.removeprefix("./") / EXAMPLE_CONFIG
    if example_path.is_symlink() or not example_path.is_file():
        raise BuildError(f"missing example config: {example_path}")

    out.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.stage-", dir=out.parent))
    os.chmod(stage, 0o755)
    tmp_dir = stage / ".tmp"
    tmp_dir.mkdir()
    try:
        link_dir = tmp_dir / "link"
        make_link_dir(espeak_lib_dir, link_dir, ESPEAK_SONAME)
        env = build_env(
            repo_root, go_path, tmp_dir, include_dir,
            espeak_lib_dir, link_dir, ort_lib_dir,
        )
        build_bin = stage / PLUGIN_BIN
        run_checked(
            [
                str(go_path), "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                "-ldflags=-buildid= -s -w",
                "-tags", "piper_streaming_real", "-o", str(build_bin), PACKAGE,
            ],
            cwd=repo_root,
            env=env,
            what="go build -tags piper_streaming_real",
        )
        shutil.rmtree(tmp_dir, ignore_errors=True)
        if build_bin.is_symlink() or not build_bin.is_file():
            raise BuildError(f"go build did not produce {build_bin}")
        if build_bin.stat().st_size == 0:
            raise BuildError(f"go build produced an empty binary: {build_bin}")
        os.chmod(build_bin, 0o755)
        verify_binary_needed(build_bin, readelf_path)

        copy_regular_file(example_path, stage / EXAMPLE_CONFIG, 0o644, "example config")
        copy_regular_file(plugin_license, stage / PLUGIN_LICENSE, 0o644, "plugin license")
        copy_regular_file(espeak_license, stage / ESPEAK_LICENSE, 0o644, "eSpeak NG license")
        copy_regular_file(source_offer, stage / ESPEAK_SOURCE_OFFER, 0o644, "eSpeak NG source offer")
        copy_regular_file(ort_license, stage / ORT_LICENSE, 0o644, "ONNX Runtime license")

        runtime_sources = [espeak_lib_dir, ort_lib_dir]
        runtime_sources.extend(_absolute(p) for p in (args.runtime_lib_dir or []))
        search_dirs = runtime_search_dirs(
            [espeak_lib_dir / ESPEAK_SONAME, ort_lib_dir / ORT_SONAME],
            ldd_path,
        )
        search_dirs.extend(runtime_sources)
        try:
            native.collect_runtime_libraries(
                runtime_sources,
                LIB_FILES,
                stage / "lib",
                search_dirs=search_dirs,
                readelf=readelf_path,
            )
            for required_lib in LIB_FILES:
                staged = stage / "lib" / required_lib
                if not staged.is_file() or staged.stat().st_size == 0:
                    raise BuildError(f"runtime closure is missing required library {required_lib}")
            native.configure_runpaths(stage, ENGINE, patchelf=maybe_patchelf, readelf=readelf_path)
            bundled_ort = stage / "lib" / ORT_SONAME
            bundled_espeak = stage / "lib" / ESPEAK_SONAME
            provenance = {
                "schema_version": 1,
                "engine": ENGINE,
                "plugin_version": plugin_version,
                "source_revision": revision,
                "arch": arch,
                "onnxruntime": {
                    "version": ORT_VERSION,
                    "api_version": int(EXPECTED_ORT_API_VERSION),
                    "input": {
                        "file": ORT_SONAME,
                        "sha256": ort_sha,
                        "size": ort_size,
                    },
                    "bundled": {
                        "path": f"lib/{ORT_SONAME}",
                        "sha256": sha256_path(bundled_ort),
                        "size": bundled_ort.stat().st_size,
                    },
                    "note": (
                        "Input digest/size are canonical and enforced; bundled "
                        "bytes depend on the patchelf version used to set $ORIGIN."
                    ),
                },
                "espeak_ng": {
                    "version": ESPEAK_VERSION,
                    "commit": ESPEAK_COMMIT,
                    "patch": espeak_provenance["patch"],
                    "patched_header_sha256": espeak_provenance["patched_header_sha256"],
                    "upstream_archive": espeak_provenance["archive"],
                    "source_tree": espeak_provenance["source_tree"],
                    "bundled_library": {
                        "path": f"lib/{ESPEAK_SONAME}",
                        "sha256": sha256_path(bundled_espeak),
                        "size": bundled_espeak.stat().st_size,
                    },
                },
            }
            (stage / BUILD_INPUTS_JSON).write_text(
                json.dumps(provenance, indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            os.chmod(stage / BUILD_INPUTS_JSON, 0o644)
            files = native.collect_staged_files(stage)
            report, hr = native.audit_bundle_or_raise(
                stage,
                ENGINE,
                arch=arch,
                existing_sidecar=_absolute(args.host_requirements) if args.host_requirements else None,
                readelf=readelf_path,
                ldd=ldd_path,
            )
            manifest = build_manifest(
                plugin_version,
                revision,
                files,
                hr,
            )
            native.write_manifest(stage, manifest)
        except native.BundleError as exc:
            raise BuildError(str(exc)) from exc

        finalize_bundle(stage, out, args.force)
        stage = None  # type: ignore[assignment]
        sidecar_out = _absolute(args.sidecar_out) if args.sidecar_out else out.parent / native.sidecar_name(ENGINE)
        report_out = _absolute(args.report) if args.report else out.parent / native.report_name(ENGINE)
        native.write_audit_sidecars(report, hr, sidecar_path=sidecar_out, report_path=report_out)
        if args.archive_out:
            archive_out = _absolute(args.archive_out)
            if archive_out.exists() and not args.force:
                raise BuildError(f"refusing to overwrite existing archive {archive_out} (use --force)")
            try:
                native.pack_bundle_archive(out, archive_out, manifest_name="plugin.json")
                native.write_sha256_file(archive_out)
            except native.BundleError as exc:
                raise BuildError(str(exc)) from exc
        return out
    finally:
        if stage is not None and stage.exists():
            shutil.rmtree(stage, ignore_errors=True)


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    p.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]), help="voicego checkout (default: repo root)")
    p.add_argument("--out", default=None, help="output bundle directory (default: <repo>/build/piper-streaming-bundle)")
    p.add_argument("--force", action="store_true", help="replace an existing output directory")
    p.add_argument("--go", default=None, help="go binary to use")
    p.add_argument("--espeak-ng-root", default=None, help="patched eSpeak NG prefix containing include/ and lib/libespeak-ng.so.1")
    p.add_argument("--include-dir", default=None, help="directory containing patched espeak-ng/speak_lib.h")
    p.add_argument("--lib-dir", default=None, help="directory containing patched libespeak-ng.so.1")
    p.add_argument("--ort-lib-dir", required=True, help="directory containing libonnxruntime.so (ORT 1.24.4)")
    p.add_argument("--ort-sha256", default=None, help="expected input libonnxruntime.so SHA-256 (optional; must match canonical pin for --arch)")
    p.add_argument("--ort-size", type=int, default=None, help="expected input libonnxruntime.so size (optional; must match canonical pin for --arch)")
    p.add_argument("--espeak-source", default=None, help="clean pre-patch eSpeak NG source tree to verify pinned hashes")
    p.add_argument("--espeak-archive", default=None, help="pinned eSpeak NG source archive to verify SHA-256/size")
    p.add_argument("--runtime-lib-dir", action="append", default=[], help="extra directory searched for runtime deps")
    p.add_argument("--plugin-license", default=None, help="plugin license text file (default: package LICENSE.txt)")
    p.add_argument("--espeak-license", default=None, help="eSpeak NG license text file")
    p.add_argument("--espeak-source-offer", default=None, help="eSpeak NG corresponding-source offer text file")
    p.add_argument("--onnxruntime-license", default=None, help="ONNX Runtime license text file")
    p.add_argument("--version", default=None, help="plugin version override")
    p.add_argument("--revision", default=None, help="manifest source.revision override")
    p.add_argument("--arch", default="amd64", help="target architecture: amd64/x86_64 or arm64/aarch64")
    p.add_argument("--patchelf", default=None, help="patchelf binary to use (default: PATH/PATCHELF)")
    p.add_argument("--readelf", default=None, help="readelf binary (default: PATH)")
    p.add_argument("--ldd", default=None, help="ldd binary (default: PATH)")
    p.add_argument("--host-requirements", default=None, help="existing sidecar to verify against fresh audit")
    p.add_argument("--sidecar-out", default=None, help="host-requirements sidecar output path")
    p.add_argument("--report", default=None, help="ELF audit report output path")
    p.add_argument("--archive-out", default=None, help="optional deterministic bundle .tar.gz output")
    return p


def main(argv: list[str] | None = None) -> int:
    args = parser().parse_args(argv)
    try:
        out = build(args)
    except BuildError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"built piper-streaming bundle: {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
