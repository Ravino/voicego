#!/usr/bin/env python3
"""Build a self-contained voicego-engine-piper-streaming release bundle.

The bundle contains the plugin binary linked with the ``piper_streaming_real`` tag
against the pinned external piper-streaming C ABI staticlib (``libpiper_streaming_tts.a``), the
four declared runtime libraries under ``lib/``, the example engine config, the
main and engine license texts (root LICENSE and ``licenses/*.txt``), and a
schema-2 ``plugin.json`` manifest with the piper_streaming_model data asset contract.
Piper Streaming split VITS model packs are separate catalog data assets installed
under ``models_path`` and are never included in the plugin archive.

The engine input directory must be normalized: ``include/piper_streaming_tts.h``,
``libpiper_streaming_tts.a`` (top level or ``lib/``), declared runtime libraries under
``lib/``, root ``LICENSE`` and ``licenses/*.txt``/``*.md``. CLI executables,
docs, configs and upstream sources from the release tarball are stripped by the
resolver and must not be present.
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

REPO_ROOT = Path(__file__).resolve().parents[2]
SCRIPT_DIR = REPO_ROOT / "scripts"
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import engine_staticlib_audit as esa  # noqa: E402
import native_bundle_common as native  # noqa: E402

ENGINE = "piper-streaming"
PLUGIN_BIN = "voicego-engine-piper-streaming"
EXAMPLE_CONFIG = "piper-streaming.example.toml"
ENGINE_LICENSE = "LICENSE-ENGINE.txt"
PACKAGE = "./cmd/voicego-engine-piper-streaming"
PLUGIN_SOURCE_REL = "cmd/voicego-engine-piper-streaming/engine.go"
PLUGIN_VERSION_FALLBACK = "1.1.0"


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
        tail = "\n".join(output.splitlines()[-20:])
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
    try:
        import vg_tmp  # type: ignore[import-not-found]
    except ImportError:
        override = os.environ.get("TMPDIR")
        root = _absolute(override) if override else _absolute(repo_root) / "tmp" / ".py"
        root.mkdir(parents=True, exist_ok=True, mode=0o700)
        return root
    return vg_tmp.tmp_root()


def build_env(repo_root: Path, go_path: Path, tmp_dir: Path) -> dict[str, str]:
    env = dict(os.environ)
    env["LC_ALL"] = "C"
    env["LANG"] = "C"
    env["TZ"] = "UTC"
    env["SOURCE_DATE_EPOCH"] = "0"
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


def detect_plugin_version(repo_root: Path) -> str:
    try:
        text = (repo_root / PLUGIN_SOURCE_REL).read_text(encoding="utf-8")
    except OSError:
        return PLUGIN_VERSION_FALLBACK
    match = re.search(r'^\s*pluginVersion\s*=\s*"([^"]+)"', text, re.MULTILINE)
    return match.group(1) if match else PLUGIN_VERSION_FALLBACK


def detect_revision(repo_root: Path) -> str:
    try:
        out = subprocess.check_output(
            ["git", "-C", str(repo_root), "rev-parse", "HEAD"],
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
        rev = out.decode("ascii", "strict").strip()
        if re.match(r"^[0-9a-f]{40}$", rev):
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


def copy_regular_file(source: Path, destination: Path, mode: int, what: str) -> None:
    if source.is_symlink() or not source.is_file():
        raise BuildError(f"{what} is not a regular file: {source}")
    if source.stat().st_size == 0:
        raise BuildError(f"{what} is empty: {source}")
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source, destination)
    os.chmod(destination, mode)


def locate_staticlib(engine_dir: Path) -> Path:
    return native.locate_engine_staticlib(engine_dir, ENGINE)


def locate_header(engine_dir: Path) -> Path:
    return native.locate_engine_header(engine_dir, ENGINE)


def build(args: argparse.Namespace) -> Path:
    repo_root = _absolute(args.repo)
    if not (repo_root / "go.mod").is_file():
        raise BuildError(f"not a voicego checkout (missing go.mod): {repo_root}")
    out = _absolute(args.out) if args.out else repo_root / "build/piper-streaming-bundle"
    out = validate_out_dir(out, args.force)

    engine_dir = _absolute(args.engine_dir or os.environ.get("PIPER_STREAMING_ENGINE_DIR", ""))
    if not engine_dir.is_dir():
        raise BuildError(
            "missing --engine-dir (or PIPER_STREAMING_ENGINE_DIR) pointing at the normalized "
            "piper-streaming release inputs"
        )
    header_path = locate_header(engine_dir)
    staticlib_path = locate_staticlib(engine_dir)

    expected_header = args.header_sha256 or os.environ.get("PIPER_STREAMING_HEADER_SHA256") or None
    abi_major = args.abi_major if args.abi_major is not None else int(os.environ.get("PIPER_STREAMING_ABI_MAJOR", "1"))
    abi_minor = args.abi_minor if args.abi_minor is not None else 0
    max_glibc = args.max_glibc or os.environ.get("PIPER_STREAMING_MAX_GLIBC", "2.31")
    try:
        audit = esa.audit_engine_dir(
            engine_dir,
            args.arch,
            header_sha256=expected_header,
            abi_major=abi_major,
            abi_minor=abi_minor,
            max_glibc=max_glibc,
            engine=ENGINE,
        )
    except esa.EngineAuditError as exc:
        raise BuildError(f"engine input audit failed: {exc}") from exc
    if not audit.get("ok"):
        raise BuildError(
            "engine input audit failed: " + "; ".join(audit.get("violations") or [])
        )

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

    example_path = repo_root / "cmd/voicego-engine-piper-streaming/piper-streaming.example.toml"
    if example_path.is_symlink() or not example_path.is_file():
        raise BuildError(f"missing example config: {example_path}")
    main_license = repo_root / "LICENSE"
    if main_license.is_symlink() or not main_license.is_file():
        raise BuildError(f"missing main LICENSE: {main_license}")

    env = build_env(repo_root, go_path, default_tmp_dir(repo_root))
    if args.arch == "arm64":
        env.setdefault("CC", os.environ.get("AARCH64_CC", "aarch64-linux-gnu-gcc"))
        if shutil.which(env["CC"]) is None:
            raise BuildError(f"cross compiler not found: {env['CC']}")
    elif args.arch == "amd64":
        env["GOARCH"] = "amd64"
    env["GOOS"] = "linux"
    env["GOARCH"] = args.arch
    env["CGO_ENABLED"] = "1"
    env["CGO_CFLAGS"] = f"-I{header_path.parent}"
    env["CGO_LDFLAGS"] = native.engine_cgo_ldflags(ENGINE, engine_dir, staticlib_path)
    env["TZ"] = "UTC"
    env["SOURCE_DATE_EPOCH"] = "0"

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
                "-tags", "piper_streaming_real", "-o", str(plugin_path), PACKAGE,
            ],
            cwd=repo_root,
            env=env,
            what="go build -tags piper_streaming_real",
        )
        shutil.rmtree(tmp_dir, ignore_errors=True)
        if plugin_path.is_symlink() or not plugin_path.is_file():
            raise BuildError(f"go build did not produce {plugin_path}")
        if plugin_path.stat().st_size == 0:
            raise BuildError(f"go build produced an empty binary: {plugin_path}")
        os.chmod(plugin_path, 0o755)

        # The declared runtime libraries are staged under lib/ and located via
        # the $ORIGIN RUNPATH; the ELF audit verifies the closure below.
        lib_dir = stage / "lib"
        lib_dir.mkdir(mode=0o755)
        os.chmod(lib_dir, 0o755)
        try:
            native.stage_runtime_libs(engine_dir, lib_dir, ENGINE)
        except native.BundleError as exc:
            raise BuildError(str(exc)) from exc

        copy_regular_file(example_path, stage / EXAMPLE_CONFIG, 0o644, "example config")
        copy_regular_file(main_license, stage / "LICENSE.txt", 0o644, "main license")
        copy_regular_file(engine_dir / "LICENSE", stage / ENGINE_LICENSE, 0o644, "engine LICENSE")
        licenses_src = engine_dir / "licenses"
        if licenses_src.is_dir():
            licenses = sorted(
                p for p in licenses_src.iterdir()
                if p.is_file() and not p.is_symlink() and p.suffix in (".txt", ".md")
            )
            if len(licenses) > 64:
                raise BuildError(f"too many engine license files under {licenses_src}: {len(licenses)}")
            if licenses:
                dst_lic = stage / "licenses"
                dst_lic.mkdir(mode=0o755)
                os.chmod(dst_lic, 0o755)
                for src in licenses:
                    copy_regular_file(src, dst_lic / src.name, 0o644, f"engine license {src.name}")

        try:
            native.configure_runpaths(stage, ENGINE, patchelf=maybe_patchelf, readelf=readelf_path)
            files = native.collect_staged_files(stage)
            for required in (PLUGIN_BIN, EXAMPLE_CONFIG, "LICENSE.txt", ENGINE_LICENSE):
                if required not in files:
                    raise native.BundleError(f"required bundle file missing: {required}")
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
            if manifest.get("schema_version") != 2:
                raise native.BundleError(
                    f"piper-streaming bundle must emit schema-2 manifest, got {manifest.get('schema_version')}"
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
            manifest_path = out / ("manifest.json" if (out / "manifest.json").is_file() else "plugin.json")
            try:
                native.pack_bundle_archive(out, archive_out, manifest_name=manifest_path.name)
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
    p.add_argument("--engine-dir", default=None, help="normalized piper-streaming engine input directory (or PIPER_STREAMING_ENGINE_DIR)")
    p.add_argument("--out", default=None, help="output bundle directory (default: <repo>/build/piper-streaming-bundle)")
    p.add_argument("--force", action="store_true", help="replace an existing output directory")
    p.add_argument("--go", default=None, help="go binary to use")
    p.add_argument("--patchelf", default=None, help="patchelf binary to use (default: PATH)")
    p.add_argument("--version", default=None, help="plugin version override")
    p.add_argument("--revision", default=None, help="manifest source.revision override")
    p.add_argument("--arch", default="amd64", choices=["amd64", "arm64"], help="target architecture")
    p.add_argument("--header-sha256", default=None, help="expected include/piper_streaming_tts.h SHA-256")
    p.add_argument("--abi-major", type=int, default=None, help="expected C ABI major (default: 1)")
    p.add_argument("--abi-minor", type=int, default=None, help="expected C ABI minor (default: 0)")
    p.add_argument("--max-glibc", default=None, help="maximum staticlib GLIBC version (default: 2.31)")
    p.add_argument("--readelf", default=None, help="readelf binary (default: PATH)")
    p.add_argument("--ldd", default=None, help="ldd binary (default: PATH)")
    p.add_argument("--host-requirements", default=None, help="existing sidecar to verify against fresh audit")
    p.add_argument("--sidecar-out", default=None, help="host-requirements sidecar output path")
    p.add_argument("--report", default=None, help="ELF audit report output path")
    p.add_argument("--archive-out", default=None, help="optional deterministic bundle .tar.gz output")
    return p


LEGACY_ONLY_FLAGS = {
    "--espeak-ng-root",
    "--include-dir",
    "--lib-dir",
    "--ort-lib-dir",
    "--ort-sha256",
    "--ort-size",
    "--espeak-source",
    "--espeak-archive",
    "--runtime-lib-dir",
    "--plugin-license",
    "--espeak-license",
    "--espeak-source-offer",
    "--onnxruntime-license",
}
NEW_ONLY_FLAGS = {
    "--engine-dir",
    "--header-sha256",
    "--abi-major",
    "--abi-minor",
    "--max-glibc",
    "--readelf",
    "--ldd",
    "--host-requirements",
    "--archive-out",
}


def _legacy_invocation(argv: list[str]) -> bool:
    flags = {arg.split("=", 1)[0] for arg in argv if arg.startswith("--")}
    if flags & LEGACY_ONLY_FLAGS:
        return True
    if os.environ.get("PIPER_STREAMING_ENGINE_DIR"):
        return False
    if flags & NEW_ONLY_FLAGS:
        return False
    return True


def main(argv: list[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    if _legacy_invocation(raw_argv):
        legacy = Path(__file__).resolve().with_name("build_bundle_legacy.py")
        if not legacy.is_file():
            print(f"error: frozen legacy piper-streaming builder not found: {legacy}", file=sys.stderr)
            return 1
        proc = subprocess.run(
            [sys.executable, str(legacy), *raw_argv], check=False
        )
        return proc.returncode
    args = parser().parse_args(raw_argv)
    try:
        out = build(args)
    except BuildError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"built piper-streaming bundle: {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
