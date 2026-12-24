#!/usr/bin/env python3
"""Build a self-contained voicego-engine-espeak-ng release bundle.

The bundle contains the eSpeak NG plugin binary linked with the
espeak_ng_real tag, the bundled libespeak-ng runtime and its non-glibc
closure in lib/, the example engine config, the eSpeak NG license notices and
a schema-2 plugin.json manifest. Voice data (espeak-ng-data) remains a
separate data asset selected by the user's engine config.

The output directory must be absent or empty unless --force is given.
"""
from __future__ import annotations

import argparse
import os
import platform
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import native_bundle_common as native  # noqa: E402

ENGINE = "espeak-ng"
PLUGIN_BIN = "voicego-engine-espeak-ng"
EXAMPLE_CONFIG = "espeak-ng.example.toml"
LICENSE_BUNDLE_NAME = "espeak-ng-LICENSE.txt"
PACKAGE = "./cmd/voicego-engine-espeak-ng"
PLUGIN_SOURCE_REL = "cmd/voicego-engine-espeak-ng/engine.go"
PLUGIN_VERSION_FALLBACK = "1.0.0"
RUNTIME_SONAME = "libespeak-ng.so.1"
REQUIRED_HEADERS = (
    "espeak-ng/encoding.h",
    "espeak-ng/espeak_ng.h",
    "espeak-ng/speak_lib.h",
)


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


def _valid_goroot(path: Path) -> bool:
    return (path / "src/runtime").is_dir() and (path / "pkg/tool").is_dir()


def build_env(
    repo_root: Path,
    go_path: Path,
    tmp_dir: Path,
    include_dir: Path,
    lib_dir: Path,
    link_dir: Path,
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

    ldflags = [f"-L{link_dir}", f"-L{lib_dir}", f"-Wl,-rpath-link,{lib_dir}"]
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
            "Install libespeak-ng-dev or pass --espeak-ng-root PREFIX / --include-dir DIR."
        )

    lib_dir = None
    for candidate in lib_candidates:
        if not candidate.is_dir():
            continue
        if (candidate / "libespeak-ng.so").exists() or (candidate / RUNTIME_SONAME).exists():
            lib_dir = candidate
            break
    if lib_dir is None:
        raise BuildError(
            "eSpeak NG libraries not found (libespeak-ng.so / libespeak-ng.so.1).\n"
            "Build them with scripts/build_espeak_ng_native.sh or pass --lib-dir DIR / --espeak-ng-root PREFIX."
        )
    if not ((lib_dir / RUNTIME_SONAME).is_file() or (lib_dir / RUNTIME_SONAME).is_symlink()):
        raise BuildError(
            f"runtime library {RUNTIME_SONAME} is missing in {lib_dir}; "
            "stage the eSpeak NG runtime library in that directory."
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
        repo_root / "contrib/build/espeak-ng/espeak-ng-LICENSE.txt",
        Path("/usr/share/doc/libespeak-ng1/copyright"),
        Path("/usr/share/doc/espeak-ng/copyright"),
    ]
    for candidate in candidates:
        if candidate.is_file() and not candidate.is_symlink() and candidate.stat().st_size > 0:
            return candidate
    raise BuildError(
        "eSpeak NG license text not found; expected "
        "contrib/build/espeak-ng/espeak-ng-LICENSE.txt or pass --license FILE"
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


def runtime_search_dirs(seed: Path, ldd_path: str) -> list[Path]:
    """Return default runtime search dirs plus dirs ldd resolves for *seed*."""
    dirs = list(native.default_runtime_search_dirs())
    seen = set(dirs)
    if not seed.is_file():
        return dirs
    env = os.environ.copy()
    env.pop("LD_LIBRARY_PATH", None)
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
        return dirs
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


def build(args: argparse.Namespace) -> Path:
    repo_root = _absolute(args.repo)
    if not (repo_root / "go.mod").is_file():
        raise BuildError(f"not a voicego checkout (missing go.mod): {repo_root}")
    out = _absolute(args.out) if args.out else repo_root / "build/espeak-ng-bundle"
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

    include_dir, lib_dir = locate_espeak_ng(args.espeak_ng_root, args.include_dir, args.lib_dir)
    license_path = locate_license(repo_root, args.license)
    example_path = repo_root / "cmd/voicego-engine-espeak-ng/espeak-ng.example.toml"
    if example_path.is_symlink() or not example_path.is_file():
        raise BuildError(f"missing example config: {example_path}")

    out.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.stage-", dir=out.parent))
    os.chmod(stage, 0o755)
    tmp_dir = stage / ".tmp"
    tmp_dir.mkdir()
    try:
        link_dir = tmp_dir / "link"
        make_link_dir(lib_dir, link_dir, RUNTIME_SONAME)
        env = build_env(repo_root, go_path, tmp_dir, include_dir, lib_dir, link_dir)
        build_bin = stage / PLUGIN_BIN
        run_checked(
            [
                str(go_path), "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                "-ldflags=-buildid= -s -w",
                "-tags", "espeak_ng_real", "-o", str(build_bin), PACKAGE,
            ],
            cwd=repo_root,
            env=env,
            what="go build -tags espeak_ng_real",
        )
        shutil.rmtree(tmp_dir, ignore_errors=True)
        if build_bin.is_symlink() or not build_bin.is_file():
            raise BuildError(f"go build did not produce {build_bin}")
        if build_bin.stat().st_size == 0:
            raise BuildError(f"go build produced an empty binary: {build_bin}")
        os.chmod(build_bin, 0o755)

        copy_regular_file(example_path, stage / EXAMPLE_CONFIG, 0o644, "example config")
        copy_regular_file(license_path, stage / LICENSE_BUNDLE_NAME, 0o644, "eSpeak NG license")

        runtime_sources = [lib_dir] + [_absolute(p) for p in (args.runtime_lib_dir or [])]
        try:
            native.collect_runtime_libraries(
                runtime_sources,
                (RUNTIME_SONAME,),
                stage / "lib",
                search_dirs=runtime_search_dirs(lib_dir / RUNTIME_SONAME, ldd_path),
                readelf=readelf_path,
            )
            native.configure_runpaths(stage, ENGINE, patchelf=maybe_patchelf, readelf=readelf_path)
            files = native.collect_staged_files(stage)
            report, hr = native.audit_bundle_or_raise(
                stage,
                ENGINE,
                arch=args.arch,
                existing_sidecar=_absolute(args.host_requirements) if args.host_requirements else None,
                readelf=readelf_path,
                ldd=ldd_path,
            )
            manifest = native.build_schema_manifest(
                ENGINE,
                args.version or detect_plugin_version(repo_root),
                args.revision or detect_revision(repo_root),
                files,
                host_requirements=hr,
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
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--repo", default=str(Path(__file__).resolve().parents[1]), help="voicego checkout (default: repo root)")
    p.add_argument("--out", default=None, help="output bundle directory (default: <repo>/build/espeak-ng-bundle)")
    p.add_argument("--force", action="store_true", help="replace an existing output directory")
    p.add_argument("--go", default=None, help="go binary to use")
    p.add_argument("--espeak-ng-root", default=None, help="staged/system prefix containing eSpeak NG headers/libs")
    p.add_argument("--include-dir", default=None, help="directory containing espeak-ng/espeak_ng.h")
    p.add_argument("--lib-dir", default=None, help="directory containing libespeak-ng.so.1")
    p.add_argument("--runtime-lib-dir", action="append", default=[], help="extra directory searched for runtime deps")
    p.add_argument("--license", default=None, help="eSpeak NG license text file")
    p.add_argument("--version", default=None, help="plugin version override")
    p.add_argument("--revision", default=None, help="manifest source.revision override")
    p.add_argument("--arch", default="amd64", choices=["amd64", "arm64"], help="target architecture")
    p.add_argument("--patchelf", default=None, help="patchelf binary (default: PATH/PATCHELF)")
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
    print(f"built eSpeak NG bundle: {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
