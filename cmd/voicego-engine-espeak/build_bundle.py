#!/usr/bin/env python3
"""Build a self-contained voicego-engine-espeak release bundle.

The bundle contains the classic espeak plugin binary linked with the
espeak_real tag, the example engine config, the espeak license and a
manifest.json (schema v1). Classic espeak runtime libraries (libespeak.so.1)
and voice data (espeak-data) stay system-provided (or user-supplied); the
plugin links dynamically to libespeak and the installer preflights those
runtime dependencies before writing anything.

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
ENGINE = "espeak"
PLUGIN_BIN = "voicego-engine-espeak"
EXAMPLE_CONFIG = "espeak.example.toml"
LICENSE_BUNDLE_NAME = "espeak-LICENSE.txt"
PACKAGE = "./cmd/voicego-engine-espeak"
PLUGIN_SOURCE_REL = "cmd/voicego-engine-espeak/engine.go"
PLUGIN_VERSION_FALLBACK = "1.0.0"
RUNTIME_SONAME = "libespeak.so.1"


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


def build_env(repo_root: Path, go_path: Path, tmp_dir: Path, include_dir: Path, lib_dir: Path) -> dict[str, str]:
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
    go_bin = str(go_path.parent)
    env["PATH"] = go_bin + os.pathsep + env.get("PATH", "")

    cflags = [f"-I{include_dir}"]
    existing_cflags = env.get("CGO_CFLAGS", "").strip()
    if existing_cflags:
        cflags.insert(0, existing_cflags)
    env["CGO_CFLAGS"] = " ".join(cflags)

    ldflags = [f"-L{lib_dir}", f"-Wl,-rpath-link,{lib_dir}"]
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


def locate_espeak(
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
            raise BuildError(f"--espeak-root is not a directory: {root}")
        candidates = [root] if (root / "include/espeak/speak_lib.h").is_file() else []
        if (root / "usr/include/espeak/speak_lib.h").is_file():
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
        if (candidate / "espeak/speak_lib.h").is_file():
            include_dir = candidate
            break
    if include_dir is None:
        raise BuildError(
            "classic espeak development headers not found (espeak/speak_lib.h).\n"
            "Install libespeak-dev (Debian/Ubuntu: sudo apt install libespeak-dev) "
            "or pass --espeak-root PREFIX / --include-dir DIR.\n"
            "For a rootless extracted-package build, unpack libespeak-dev (and its "
            "runtime packages) under a prefix and pass --espeak-root PREFIX together "
            "with --lib-dir PREFIX/usr/lib/<multiarch>."
        )

    lib_dir = None
    for candidate in lib_candidates:
        if not candidate.is_dir():
            continue
        if (candidate / "libespeak.so").exists() or (candidate / "libespeak.so.1").exists():
            lib_dir = candidate
            break
    if lib_dir is None:
        raise BuildError(
            "classic espeak linker library not found (libespeak.so / libespeak.so.1).\n"
            "Install libespeak-dev or pass --lib-dir DIR / --espeak-root PREFIX."
        )
    if not (lib_dir / "libespeak.so").exists():
        raise BuildError(
            f"linker-visible libespeak.so is missing in {lib_dir}; "
            "install libespeak-dev or point --lib-dir at a directory containing the "
            "development symlink (the runtime package alone ships only libespeak.so.1)."
        )
    return include_dir, lib_dir


def locate_license(repo_root: Path, override: str | None) -> Path:
    if override:
        path = _absolute(override)
        if path.is_symlink() or not path.is_file():
            raise BuildError(f"--license is not a regular file: {path}")
        if path.stat().st_size == 0:
            raise BuildError(f"--license file is empty: {path}")
        return path
    candidates = [
        repo_root / "cmd/voicego-engine-espeak/espeak-LICENSE.txt",
        Path("/usr/share/doc/libespeak1/copyright"),
    ]
    for candidate in candidates:
        if candidate.is_file() and not candidate.is_symlink() and candidate.stat().st_size > 0:
            return candidate
    raise BuildError(
        "classic espeak license text not found; expected "
        "cmd/voicego-engine-espeak/espeak-LICENSE.txt or pass --license FILE"
    )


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


def file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def check_bundle_linkage(plugin: Path, readelf: Path) -> None:
    proc = subprocess.run(
        [str(readelf), "-d", str(plugin)],
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        check=False,
    )
    if proc.returncode != 0:
        raise BuildError(f"readelf -d failed on {plugin}:\n{proc.stdout}")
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
    if RUNTIME_SONAME not in needed:
        raise BuildError(
            f"{PLUGIN_BIN} does not link {RUNTIME_SONAME}; DT_NEEDED={needed}"
        )
    for name in needed:
        if name != RUNTIME_SONAME and name.startswith(("libespeak", "libRHVoice", "libsherpa", "libonnxruntime")):
            raise BuildError(f"{PLUGIN_BIN} unexpectedly links forbidden library {name}")
    for rpath in rpaths:
        if not (rpath == "$ORIGIN" or rpath.startswith("$ORIGIN/")):
            raise BuildError(f"{PLUGIN_BIN} embeds a non-relocatable RPATH/RUNPATH: {rpath}")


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
    for required in (PLUGIN_BIN, EXAMPLE_CONFIG, LICENSE_BUNDLE_NAME):
        if required not in files:
            raise BuildError(f"required bundle file missing from manifest: {required}")
    if not any(name.endswith("-LICENSE.txt") for name in files):
        raise BuildError("bundle contains no *-LICENSE.txt license")
    if not (int(files[PLUGIN_BIN]["mode"], 8) & 0o111):
        raise BuildError(f"{PLUGIN_BIN} is not executable in manifest")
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
    out = _absolute(args.out) if args.out else repo_root / "build/espeak-bundle"
    out = validate_out_dir(out, args.force)

    go_path = find_go(repo_root, args.go)
    readelf_path = shutil.which("readelf")
    if not readelf_path:
        raise BuildError("required tool not found on PATH: readelf (binutils)")
    include_dir, lib_dir = locate_espeak(args.espeak_root, args.include_dir, args.lib_dir)
    license_path = locate_license(repo_root, args.license)
    example_path = repo_root / "cmd/voicego-engine-espeak/espeak.example.toml"
    if example_path.is_symlink() or not example_path.is_file():
        raise BuildError(f"missing example config: {example_path}")

    out.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.stage-", dir=out.parent))
    os.chmod(stage, 0o755)
    tmp_dir = stage / ".tmp"
    tmp_dir.mkdir()
    try:
        env = build_env(repo_root, go_path, tmp_dir, include_dir, lib_dir)
        # Compile first into a build subdirectory so no temp artifacts land in
        # the final bundle layout.
        build_bin = stage / PLUGIN_BIN
        run_checked(
            [
                str(go_path), "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                "-tags", "espeak_real", "-o", str(build_bin), PACKAGE,
            ],
            cwd=repo_root,
            env=env,
            what="go build -tags espeak_real",
        )
        shutil.rmtree(tmp_dir, ignore_errors=True)
        if build_bin.is_symlink() or not build_bin.is_file():
            raise BuildError(f"go build did not produce {build_bin}")
        if build_bin.stat().st_size == 0:
            raise BuildError(f"go build produced an empty binary: {build_bin}")
        os.chmod(build_bin, 0o755)
        check_bundle_linkage(build_bin, Path(readelf_path))

        copy_regular_file(example_path, stage / EXAMPLE_CONFIG, 0o644, "example config")
        copy_regular_file(license_path, stage / LICENSE_BUNDLE_NAME, 0o644, "classic espeak license")

        write_manifest(
            stage,
            {
                "engine": ENGINE,
                "plugin_version": detect_plugin_version(repo_root),
                "tags": ["espeak_real"],
                "runtime_requirements": {
                    "libraries": [RUNTIME_SONAME],
                    "data_path_default": "/usr/lib/<multiarch>",
                    "note": "classic espeak system packages (libespeak1 + espeak-data), "
                            "resolved by the system dynamic loader without LD_LIBRARY_PATH; "
                            "voice_data_path is the parent directory containing espeak-data "
                            "(empty uses libespeak's compiled-in default), and rootless data "
                            "goes in a user prefix passed as voice_data_path",
                },
                "build": {
                    "go": "trimpath buildvcs=false",
                    "espeak_include": include_dir.name,
                    "espeak_lib": lib_dir.name,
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
    p.add_argument("--out", default=None, help="output bundle directory (default: <repo>/build/espeak-bundle)")
    p.add_argument("--force", action="store_true", help="replace an existing output directory")
    p.add_argument("--go", default=None, help="go binary to use")
    p.add_argument("--espeak-root", default=None, help="extracted/system prefix containing classic espeak headers/libs")
    p.add_argument("--include-dir", default=None, help="directory containing espeak/speak_lib.h")
    p.add_argument("--lib-dir", default=None, help="directory containing libespeak.so")
    p.add_argument("--license", default=None, help="classic espeak license text file")
    return p


def main(argv: list[str] | None = None) -> int:
    args = parser().parse_args(argv)
    try:
        out = build(args)
    except BuildError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"built classic espeak bundle: {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
