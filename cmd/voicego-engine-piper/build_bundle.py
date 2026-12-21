#!/usr/bin/env python3
"""Build a self-contained voicego-engine-piper release bundle.

The bundle contains the plugin binary linked with the piper_real tag, its
sherpa-onnx/onnxruntime shared libraries under lib/ (resolved through
$ORIGIN/lib), the example engine config, both third-party licenses and a
manifest.json (schema v1). Voice models are NOT bundled: they are supplied by
the user and referenced from the generated engine config.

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
import stat
import subprocess
import sys
import tempfile
from pathlib import Path

MANIFEST_NAME = "manifest.json"
MANIFEST_SCHEMA_VERSION = 1
ENGINE = "piper"
PLUGIN_BIN = "voicego-engine-piper"
EXAMPLE_CONFIG = "piper.example.toml"
ONNXRUNTIME_LICENSE = "onnxruntime-LICENSE.txt"
SHERPA_LICENSE = "sherpa-onnx-LICENSE.txt"
PACKAGE = "./cmd/voicego-engine-piper"
SHERPA_MODULE = "github.com/k2-fsa/sherpa-onnx-go-linux"
PLUGIN_SOURCE_REL = "cmd/voicego-engine-piper/engine.go"
PLUGIN_VERSION_FALLBACK = "1.0.0"
LIB_FILES = (
    "libsherpa-onnx-c-api.so",
    "libsherpa-onnx-cxx-api.so",
    "libonnxruntime.so",
)
MAIN_LIBS = ("libsherpa-onnx-c-api.so", "libonnxruntime.so")
WANTED_RUNPATH = "$ORIGIN/lib:$ORIGIN"


class BuildError(Exception):
    pass


def _absolute(value: Path | str) -> Path:
    return Path(os.path.abspath(os.path.expanduser(os.fspath(value))))


def run_checked(argv: list[str], *, cwd: Path, env: dict[str, str], what: str) -> subprocess.CompletedProcess[str]:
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


def build_env(repo_root: Path, go_path: Path, tmp_dir: Path) -> dict[str, str]:
    env = dict(os.environ)
    env["LC_ALL"] = "C"
    env["LANG"] = "C"
    env["TZ"] = "UTC"
    env.pop("LANGUAGE", None)
    env["TMPDIR"] = str(tmp_dir)
    env["CGO_ENABLED"] = "1"
    goroot = env.get("GOROOT")
    if goroot and not Path(goroot).is_dir():
        env.pop("GOROOT", None)
    env["GOTOOLCHAIN"] = "local"
    env["GOPROXY"] = "off"
    toolchain = repo_root / ".toolchain"
    if toolchain.is_dir():
        if not env.get("GOPATH") and (toolchain / "gopath").is_dir():
            env["GOPATH"] = str(toolchain / "gopath")
        if not env.get("GOCACHE") and (toolchain / "gocache").is_dir():
            env["GOCACHE"] = str(toolchain / "gocache")
        if go_path == toolchain / "go/bin/go" and not env.get("GOROOT") and (toolchain / "go").is_dir():
            env["GOROOT"] = str(toolchain / "go")
    env["PATH"] = str(go_path.parent) + os.pathsep + env.get("PATH", "")
    return env


def module_version(repo_root: Path) -> str:
    text = (repo_root / "go.mod").read_text(encoding="utf-8")
    match = re.search(rf"^\s*{re.escape(SHERPA_MODULE)}\s+(v\S+)", text, re.MULTILINE)
    if not match:
        raise BuildError(f"go.mod does not require {SHERPA_MODULE}")
    return match.group(1)


def arch_lib_subdir() -> str:
    machine = platform.machine().lower()
    mapping = {
        "x86_64": "x86_64-unknown-linux-gnu",
        "amd64": "x86_64-unknown-linux-gnu",
        "aarch64": "aarch64-unknown-linux-gnu",
        "arm64": "aarch64-unknown-linux-gnu",
        "armv7l": "arm-unknown-linux-gnueabihf",
        "arm": "arm-unknown-linux-gnueabihf",
    }
    if machine not in mapping:
        raise BuildError(f"unsupported build host architecture for sherpa-onnx: {machine}")
    return mapping[machine]


def gomodcache_candidates(repo_root: Path, go_path: Path, env: dict[str, str]) -> list[Path]:
    candidates: list[Path] = []
    if os.environ.get("GOMODCACHE"):
        candidates.append(_absolute(os.environ["GOMODCACHE"]))
    for base in (
        env.get("GOPATH"),
        str(repo_root / ".toolchain/gopath"),
        str(Path.home() / "go"),
    ):
        if base:
            candidates.append(Path(base) / "pkg/mod")
    try:
        proc = subprocess.run(
            [str(go_path), "env", "GOMODCACHE"],
            cwd=str(repo_root),
            env=env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            candidates.append(Path(proc.stdout.strip()))
    except OSError:
        pass
    seen: set[Path] = set()
    uniq: list[Path] = []
    for candidate in candidates:
        if candidate not in seen:
            seen.add(candidate)
            uniq.append(candidate)
    return uniq


def locate_sherpa_libs(repo_root: Path, go_path: Path, env: dict[str, str], override: str | None) -> tuple[Path, Path]:
    version = module_version(repo_root)
    if override:
        lib_dir = _absolute(override)
        module_dir = lib_dir.parents[1] if lib_dir.parent.name.endswith("-linux-gnu") or "gnueabihf" in lib_dir.parent.name else lib_dir
    else:
        module_dir = None
        for cache in gomodcache_candidates(repo_root, go_path, env):
            candidate = cache / f"{SHERPA_MODULE}@{version}"
            if candidate.is_dir():
                module_dir = candidate
                break
        if module_dir is None:
            raise BuildError(
                f"sherpa-onnx module {SHERPA_MODULE}@{version} not found in the Go module cache.\n"
                "Populate it first (go mod download) or pass --sherpa-lib-dir DIR."
            )
        lib_dir = module_dir / "lib" / arch_lib_subdir()
    if not lib_dir.is_dir():
        raise BuildError(
            f"sherpa-onnx shared library directory not found for {arch_lib_subdir()}: {lib_dir}\n"
            "Pass --sherpa-lib-dir DIR containing the arch libs."
        )
    missing = [name for name in LIB_FILES if not (lib_dir / name).is_file()]
    if missing:
        raise BuildError(f"sherpa-onnx library directory {lib_dir} is missing: {', '.join(missing)}")
    return lib_dir, module_dir


def copy_regular_file(source: Path, destination: Path, mode: int, what: str) -> None:
    if source.is_symlink() or not source.is_file():
        raise BuildError(f"{what} is not a regular file: {source}")
    if source.stat().st_size == 0:
        raise BuildError(f"{what} is empty: {source}")
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source, destination)
    os.chmod(destination, mode)


def locate_license(repo_root: Path, module_dir: Path, names: tuple[str, ...], override: str | None, what: str) -> Path:
    if override:
        path = _absolute(override)
        if path.is_symlink() or not path.is_file() or path.stat().st_size == 0:
            raise BuildError(f"{what} license is not a nonempty regular file: {path}")
        return path
    candidates = [repo_root / "packaging/licenses" / name for name in names]
    candidates.extend(module_dir / name for name in names)
    for candidate in candidates:
        if candidate.is_file() and not candidate.is_symlink() and candidate.stat().st_size > 0:
            return candidate
    raise BuildError(f"{what} license text not found; pass the matching --*-license option")


def detect_plugin_version(repo_root: Path) -> str:
    try:
        text = (repo_root / PLUGIN_SOURCE_REL).read_text(encoding="utf-8")
    except OSError:
        return PLUGIN_VERSION_FALLBACK
    match = re.search(r'const\s+pluginVersion\s*=\s*"([^"]+)"', text)
    return match.group(1) if match else PLUGIN_VERSION_FALLBACK


def file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def readelf_dynamic(readelf: Path, path: Path) -> tuple[list[str], list[str]]:
    proc = subprocess.run(
        [str(readelf), "-d", str(path)],
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        check=False,
    )
    if proc.returncode != 0:
        raise BuildError(f"readelf -d failed on {path}:\n{proc.stdout}")
    needed: list[str] = []
    rpaths: list[str] = []
    for line in (proc.stdout or "").splitlines():
        if "(NEEDED)" in line:
            match = re.search(r"\[([^\]]+)\]", line)
            if match:
                needed.append(match.group(1))
        elif "(RPATH)" in line or "(RUNPATH)" in line:
            match = re.search(r"\[([^\]]+)\]", line)
            if match:
                rpaths.extend(part for part in match.group(1).split(":") if part)
    return needed, rpaths


def configure_runpath(plugin: Path, readelf: Path, patchelf: Path | None) -> None:
    if patchelf is not None:
        proc = subprocess.run(
            [str(patchelf), "--set-rpath", WANTED_RUNPATH, str(plugin)],
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            check=False,
        )
        if proc.returncode != 0:
            raise BuildError(f"patchelf --set-rpath failed:\n{proc.stdout}")
    needed, rpaths = readelf_dynamic(readelf, plugin)
    if "libsherpa-onnx-c-api.so" not in needed:
        raise BuildError(
            f"{PLUGIN_BIN} does not link libsherpa-onnx-c-api.so; DT_NEEDED={needed}"
        )
    c_api_needed, _ = readelf_dynamic(readelf, plugin.parent / "lib" / "libsherpa-onnx-c-api.so")
    if "libonnxruntime.so" not in c_api_needed:
        raise BuildError(
            "libsherpa-onnx-c-api.so does not link libonnxruntime.so; "
            f"DT_NEEDED={c_api_needed}"
        )
    origin = ("$ORIGIN/lib", "$ORIGIN")
    if not any(entry in rpaths for entry in origin):
        raise BuildError(
            f"{PLUGIN_BIN} has no $ORIGIN RUNPATH ({rpaths}); install patchelf or pass "
            f"--patchelf PATH and rebuild so it rewrites the RUNPATH to {WANTED_RUNPATH}"
        )
    first = rpaths[0]
    if first not in origin:
        raise BuildError(
            f"{PLUGIN_BIN} RUNPATH starts with {first!r}, not $ORIGIN/lib ($ORIGIN); "
            f"install patchelf or pass --patchelf PATH and rebuild to set {WANTED_RUNPATH}"
        )
    for entry in rpaths:
        if not (entry == "$ORIGIN" or entry.startswith("$ORIGIN/")):
            raise BuildError(
                f"{PLUGIN_BIN} RUNPATH still contains a build-host path ({entry}); "
                f"install patchelf or pass --patchelf PATH and rebuild to rewrite it to {WANTED_RUNPATH}"
            )


def verify_ldd(plugin: Path, lib_dir: Path) -> None:
    ldd = shutil.which("ldd")
    if not ldd:
        raise BuildError("required tool not found on PATH: ldd (libc-bin)")
    env = dict(os.environ)
    env.pop("LD_LIBRARY_PATH", None)
    proc = subprocess.run(
        [ldd, str(plugin)],
        env=env,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        check=False,
    )
    if proc.returncode != 0:
        raise BuildError(f"ldd failed on {plugin}:\n{proc.stdout}")
    resolved: dict[str, str] = {}
    for line in (proc.stdout or "").splitlines():
        line = line.strip()
        if "=>" in line:
            name, rest = line.split("=>", 1)
            target = rest.strip().split(" ", 1)[0]
            resolved[name.strip()] = target
        elif line.startswith("lib") and line.endswith(".so"):
            resolved[line] = line
    lib_real = lib_dir.resolve()
    for name in MAIN_LIBS:
        target = resolved.get(name)
        if not target or target == "not":
            raise BuildError(f"ldd could not resolve {name} for {plugin}:\n{proc.stdout}")
        target_path = Path(target)
        try:
            target_real = target_path.resolve()
        except OSError:
            target_real = target_path
        if lib_real not in target_real.parents:
            raise BuildError(
                f"ldd resolved {name} outside the bundle lib directory "
                f"({target}), expected under {lib_real};\n{proc.stdout}"
            )


def manifest_files(bundle_root: Path) -> dict[str, dict[str, str]]:
    files: dict[str, dict[str, str]] = {}
    for dirpath, dirnames, filenames in os.walk(bundle_root, followlinks=False):
        for name in sorted(dirnames):
            candidate = Path(dirpath) / name
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in bundle: {candidate.relative_to(bundle_root)}")
        for name in sorted(filenames):
            candidate = Path(dirpath) / name
            rel = candidate.relative_to(bundle_root).as_posix()
            if rel == MANIFEST_NAME:
                continue
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in bundle: {rel}")
            st = candidate.lstat()
            if not stat.S_ISREG(st.st_mode):
                raise BuildError(f"non-regular file in bundle: {rel}")
            if st.st_size == 0:
                raise BuildError(f"empty file in bundle: {rel}")
            files[rel] = {
                "sha256": file_sha256(candidate),
                "mode": f"{stat.S_IMODE(st.st_mode):04o}",
            }
    return dict(sorted(files.items()))


def write_manifest(bundle_root: Path, metadata: dict[str, object]) -> None:
    files = manifest_files(bundle_root)
    manifest = dict(metadata)
    manifest["schema_version"] = MANIFEST_SCHEMA_VERSION
    manifest["files"] = files
    data = json.dumps(manifest, indent=2, sort_keys=True, ensure_ascii=True) + "\n"
    manifest_path = bundle_root / MANIFEST_NAME
    manifest_path.write_text(data, encoding="utf-8")
    os.chmod(manifest_path, 0o644)


def validate_bundle(bundle_root: Path) -> None:
    manifest_path = bundle_root / MANIFEST_NAME
    if manifest_path.is_symlink() or not manifest_path.is_file():
        raise BuildError("manifest.json missing after write")
    if stat.S_IMODE(manifest_path.stat().st_mode) != 0o644:
        raise BuildError("manifest.json mode is not 0644")
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    if not isinstance(manifest, dict) or manifest.get("schema_version") != 1:
        raise BuildError("manifest schema is invalid")
    files = manifest.get("files")
    if not isinstance(files, dict) or not files:
        raise BuildError("manifest files mapping is empty")
    required = (PLUGIN_BIN, EXAMPLE_CONFIG, ONNXRUNTIME_LICENSE, SHERPA_LICENSE)
    required += tuple(f"lib/{name}" for name in LIB_FILES)
    for name in required:
        if name not in files:
            raise BuildError(f"required bundle file missing from manifest: {name}")
    if not any(name.endswith("-LICENSE.txt") for name in files):
        raise BuildError("bundle contains no *-LICENSE.txt license")
    if not (int(files[PLUGIN_BIN]["mode"], 8) & 0o111):
        raise BuildError(f"{PLUGIN_BIN} is not executable in manifest")
    for name, info in files.items():
        if name.startswith("lib/") and int(info["mode"], 8) & 0o022:
            raise BuildError(f"shared library mode is group/world writable: {name} ({info['mode']})")
    actual = manifest_files(bundle_root)
    if actual != files:
        raise BuildError("bundle contents do not match manifest.json")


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


def build(args: argparse.Namespace) -> Path:
    repo_root = _absolute(args.repo)
    if not (repo_root / "go.mod").is_file():
        raise BuildError(f"not a voicego checkout (missing go.mod): {repo_root}")
    out = _absolute(args.out) if args.out else repo_root / "build/piper-bundle"
    out = validate_out_dir(out, args.force)

    go_path = find_go(repo_root, args.go)
    readelf_path = shutil.which("readelf")
    if not readelf_path:
        raise BuildError("required tool not found on PATH: readelf (binutils)")
    env = build_env(repo_root, go_path, Path(tempfile.gettempdir()))
    lib_source, module_dir = locate_sherpa_libs(repo_root, go_path, env, args.sherpa_lib_dir)
    if args.patchelf:
        patchelf = _absolute(args.patchelf)
        if not (patchelf.is_file() and os.access(patchelf, os.X_OK)):
            raise BuildError(f"--patchelf is not an executable file: {patchelf}")
    else:
        found = shutil.which("patchelf")
        patchelf = Path(found) if found else None
    onnx_license = locate_license(
        repo_root, module_dir, (ONNXRUNTIME_LICENSE,), args.onnxruntime_license, "onnxruntime"
    )
    sherpa_license = locate_license(
        repo_root, module_dir, (SHERPA_LICENSE, "LICENSE"), args.sherpa_license, "sherpa-onnx"
    )
    example_path = repo_root / "cmd/voicego-engine-piper/piper.example.toml"
    if example_path.is_symlink() or not example_path.is_file():
        raise BuildError(f"missing example config: {example_path}")

    out.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.stage-", dir=out.parent))
    os.chmod(stage, 0o755)
    tmp_dir = stage / ".tmp"
    tmp_dir.mkdir()
    try:
        env["TMPDIR"] = str(tmp_dir)
        plugin_path = stage / PLUGIN_BIN
        run_checked(
            [
                str(go_path), "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                "-tags", "piper_real", "-o", str(plugin_path), PACKAGE,
            ],
            cwd=repo_root,
            env=env,
            what="go build -tags piper_real",
        )
        shutil.rmtree(tmp_dir, ignore_errors=True)
        if plugin_path.is_symlink() or not plugin_path.is_file():
            raise BuildError(f"go build did not produce {plugin_path}")
        if plugin_path.stat().st_size == 0:
            raise BuildError(f"go build produced an empty binary: {plugin_path}")
        os.chmod(plugin_path, 0o755)

        bundled_lib_dir = stage / "lib"
        bundled_lib_dir.mkdir(mode=0o755)
        os.chmod(bundled_lib_dir, 0o755)
        for name in LIB_FILES:
            copy_regular_file(lib_source / name, bundled_lib_dir / name, 0o644, f"sherpa library {name}")

        configure_runpath(plugin_path, Path(readelf_path), patchelf)
        verify_ldd(plugin_path, bundled_lib_dir)

        copy_regular_file(example_path, stage / EXAMPLE_CONFIG, 0o644, "example config")
        copy_regular_file(onnx_license, stage / ONNXRUNTIME_LICENSE, 0o644, "onnxruntime license")
        copy_regular_file(sherpa_license, stage / SHERPA_LICENSE, 0o644, "sherpa-onnx license")

        write_manifest(
            stage,
            {
                "engine": ENGINE,
                "plugin_version": detect_plugin_version(repo_root),
                "tags": ["piper_real"],
                "runtime_requirements": {
                    "libraries": list(LIB_FILES),
                    "library_subdir": "lib",
                    "runpath": WANTED_RUNPATH if patchelf is not None else "(see readelf -d)",
                    "models": "user-supplied VITS bundles (not included); see piper.example.toml",
                },
                "build": {
                    "go": "trimpath buildvcs=false",
                    "sherpa_onnx": module_version(repo_root),
                    "patchelf": bool(patchelf),
                },
            },
        )
        validate_bundle(stage)
        finalize_bundle(stage, out, args.force)
        stage = None  # type: ignore[assignment]
        return out
    finally:
        if stage is not None and stage.exists():
            shutil.rmtree(stage, ignore_errors=True)


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]), help="voicego checkout (default: repo root)")
    p.add_argument("--out", default=None, help="output bundle directory (default: <repo>/build/piper-bundle)")
    p.add_argument("--force", action="store_true", help="replace an existing output directory")
    p.add_argument("--go", default=None, help="go binary to use")
    p.add_argument("--patchelf", default=None, help="patchelf binary to use (default: PATH)")
    p.add_argument("--sherpa-lib-dir", default=None, help="directory containing the arch sherpa/onnxruntime .so files")
    p.add_argument("--onnxruntime-license", default=None, help="onnxruntime license text file")
    p.add_argument("--sherpa-license", default=None, help="sherpa-onnx license text file")
    return p


def main(argv: list[str] | None = None) -> int:
    args = parser().parse_args(argv)
    try:
        out = build(args)
    except BuildError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"built Piper bundle: {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
