#!/usr/bin/env python3
"""Build a self-contained voicego-engine-piper release bundle.

The bundle contains the plugin binary linked with the piper_real tag, its
sherpa-onnx/onnxruntime shared libraries and their non-glibc closure under
lib/ (resolved through $ORIGIN/lib), the example engine config, both
third-party licenses and a schema-2 plugin.json manifest. Voice models are NOT
bundled: they are supplied by the user and referenced from the generated
engine config.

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

SCRIPT_DIR = Path(__file__).resolve().parents[2] / "scripts"
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import native_bundle_common as native  # noqa: E402

ENGINE = "piper"
PLUGIN_BIN = "voicego-engine-piper"
EXAMPLE_CONFIG = "piper.example.toml"
ONNXRUNTIME_LICENSE = "onnxruntime-LICENSE.txt"
SHERPA_LICENSE = "sherpa-onnx-LICENSE.txt"
PACKAGE = "./cmd/voicego-engine-piper"
SHERPA_MODULE = "github.com/k2-fsa/sherpa-onnx-go-linux"
PLUGIN_SOURCE_REL = "cmd/voicego-engine-piper/engine.go"
PLUGIN_VERSION_FALLBACK = "1.1.0"
LIB_FILES = (
    "libsherpa-onnx-c-api.so",
    "libsherpa-onnx-cxx-api.so",
    "libonnxruntime.so",
)
MAIN_LIBS = ("libsherpa-onnx-c-api.so", "libonnxruntime.so")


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


def default_tmp_dir(repo_root: Path) -> Path:
    """Return the early build-step scratch dir under the project tmp root.

    Uses scripts/vg_tmp.py (which validates the safe path and respects
    TEST_TMP_ROOT / TMPDIR overrides) when importable, falling back to an
    explicit TMPDIR or ``<repo>/tmp/.py``.
    """
    try:
        import vg_tmp  # type: ignore[import-not-found]
    except ImportError:
        override = os.environ.get("TMPDIR")
        root = (
            _absolute(override)
            if override
            else _absolute(repo_root) / "tmp" / ".py"
        )
        root.mkdir(parents=True, exist_ok=True, mode=0o700)
        return root
    return vg_tmp.tmp_root()


def build_env(repo_root: Path, go_path: Path, tmp_dir: Path) -> dict[str, str]:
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
        module_dir = (
            lib_dir.parents[1]
            if lib_dir.parent.name.endswith("-linux-gnu") or "gnueabihf" in lib_dir.parent.name
            else lib_dir
        )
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

    env = build_env(repo_root, go_path, default_tmp_dir(repo_root))
    lib_source, module_dir = locate_sherpa_libs(repo_root, go_path, env, args.sherpa_lib_dir)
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
                "-ldflags=-buildid= -s -w",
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
        try:
            runtime_sources = [_absolute(lib_source)] + [_absolute(p) for p in (args.runtime_lib_dir or [])]
            native.collect_runtime_libraries(
                runtime_sources,
                LIB_FILES,
                bundled_lib_dir,
                search_dirs=native.default_runtime_search_dirs(),
                readelf=readelf_path,
            )
            native.configure_runpaths(stage, ENGINE, patchelf=maybe_patchelf, readelf=readelf_path)
        except native.BundleError as exc:
            raise BuildError(str(exc)) from exc

        copy_regular_file(example_path, stage / EXAMPLE_CONFIG, 0o644, "example config")
        copy_regular_file(onnx_license, stage / ONNXRUNTIME_LICENSE, 0o644, "onnxruntime license")
        copy_regular_file(sherpa_license, stage / SHERPA_LICENSE, 0o644, "sherpa-onnx license")

        files = native.collect_staged_files(stage)
        try:
            for required in (PLUGIN_BIN, EXAMPLE_CONFIG, ONNXRUNTIME_LICENSE, SHERPA_LICENSE):
                if required not in files:
                    raise native.BundleError(f"required bundle file missing: {required}")
            for name in LIB_FILES:
                if f"lib/{name}" not in files:
                    raise native.BundleError(f"required bundled library missing: lib/{name}")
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
    p.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]), help="voicego checkout (default: repo root)")
    p.add_argument("--out", default=None, help="output bundle directory (default: <repo>/build/piper-bundle)")
    p.add_argument("--force", action="store_true", help="replace an existing output directory")
    p.add_argument("--go", default=None, help="go binary to use")
    p.add_argument("--patchelf", default=None, help="patchelf binary to use (default: PATH)")
    p.add_argument("--sherpa-lib-dir", default=None, help="directory containing the arch sherpa/onnxruntime .so files")
    p.add_argument("--runtime-lib-dir", action="append", default=[], help="extra directory searched for runtime deps")
    p.add_argument("--onnxruntime-license", default=None, help="onnxruntime license text file")
    p.add_argument("--sherpa-license", default=None, help="sherpa-onnx license text file")
    p.add_argument("--version", default=None, help="plugin version override")
    p.add_argument("--revision", default=None, help="manifest source.revision override")
    p.add_argument("--arch", default="amd64", choices=["amd64", "arm64"], help="target architecture")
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
    print(f"built Piper bundle: {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
