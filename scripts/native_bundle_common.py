#!/usr/bin/env python3
"""Shared helpers for schema-2 native plugin bundles (ADR-0019 Phase 3).

Provides deterministic tar.gz writing, schema-2 manifest emission through
``plugin_catalog_metadata.manifest_metadata``, bundled-library requirement
normalization for RHVoice/classic eSpeak, ELF audit + host-requirements
sidecar emission, and RUNPATH configuration via patchelf.
"""
from __future__ import annotations

import gzip
import hashlib
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Iterable, Optional

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import elf_audit  # noqa: E402
import engine_contracts as ec  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402

REPORT_SCHEMA_VERSION = 1
SUPPORTED_ARCHES = ("amd64", "arm64")

# engine -> (requirement id, soname, bundle-relative path)
BUNDLED_REQUIREMENTS: dict[str, tuple[str, str, str]] = {
    "rhvoice": ("rhvoice_library", "libRHVoice.so.5", "lib/libRHVoice.so.5"),
    "espeak": ("libespeak", "libespeak.so.1", "lib/libespeak.so.1"),
}

MANIFEST_NAME_SCHEMA2 = "plugin.json"
MANIFEST_NAME_SCHEMA1 = "manifest.json"


class BundleError(Exception):
    """Raised when bundle assembly, auditing or packing fails."""


def normalize_arch(arch: str) -> str:
    """Normalize canonical Linux architecture names (accept aarch64 alias)."""
    if arch == "aarch64":
        return "arm64"
    if arch not in SUPPORTED_ARCHES:
        raise BundleError(
            f"unsupported arch {arch!r} (supported: {', '.join(SUPPORTED_ARCHES)})"
        )
    return arch


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def canonical_json_bytes(obj: Any) -> bytes:
    return (json.dumps(obj, sort_keys=True, indent=2, ensure_ascii=False) + "\n").encode("utf-8")


def sidecar_name(engine: str) -> str:
    return f"{engine}.host-requirements.json"


def report_name(engine: str) -> str:
    return f"{engine}.elf-report.json"


def _run(cmd: list[str], what: str) -> subprocess.CompletedProcess[str]:
    try:
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            errors="replace",
            check=False,
        )
    except OSError as exc:
        raise BundleError(f"cannot run {what}: {exc}") from exc
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip()
        raise BundleError(f"{what} failed with exit {proc.returncode}: {detail}")
    return proc


def patchelf_binary(value: Optional[str] = None) -> str:
    candidate = value or os.environ.get("PATCHELF") or "patchelf"
    if "/" in candidate:
        p = Path(candidate)
        if not (p.is_file() and os.access(p, os.X_OK)):
            raise BundleError(f"patchelf is not an executable file: {p}")
        return str(p)
    import shutil

    found = shutil.which(candidate)
    if not found:
        raise BundleError(f"patchelf not found (install patchelf or pass --patchelf): {candidate}")
    return found


def set_runpath(path: Path, runpath: str, *, patchelf: Optional[str] = None, readelf: str = "readelf") -> None:
    """Set RUNPATH (never RPATH) on *path* and verify the result with readelf."""
    tool = patchelf_binary(patchelf)
    # --remove-rpath clears both RPATH and RUNPATH; --set-rpath without
    # --force-rpath then emits RUNPATH on modern patchelf/ELF.
    subprocess.run([tool, "--remove-rpath", str(path)], stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False)
    _run([tool, "--set-rpath", runpath, str(path)], f"patchelf --set-rpath {runpath} on {path}")
    dyn = elf_audit.readelf_dynamic(path, readelf)
    if dyn["rpath"]:
        raise BundleError(f"{path}: patchelf left RPATH {dyn['rpath']!r} (want RUNPATH {runpath!r})")
    if dyn["runpath"] != [runpath]:
        raise BundleError(f"{path}: RUNPATH is {dyn['runpath']!r}, want [{runpath!r}]")


def configure_runpaths(
    bundle_dir: Path,
    engine: str,
    *,
    patchelf: Optional[str] = None,
    readelf: str = "readelf",
) -> None:
    """Apply the canonical RUNPATH policy to the engine and bundled libraries."""
    engine_bin = bundle_dir / f"voicego-engine-{engine}"
    if not engine_bin.is_file():
        raise BundleError(f"missing engine binary: {engine_bin}")
    set_runpath(engine_bin, "$ORIGIN/lib:$ORIGIN", patchelf=patchelf, readelf=readelf)
    lib_dir = bundle_dir / "lib"
    if lib_dir.is_dir():
        for p in sorted(lib_dir.iterdir()):
            if p.is_symlink():
                raise BundleError(f"symlink in lib/: {p}")
            if p.is_file() and p.read_bytes()[:4] == b"\x7fELF":
                set_runpath(p, "$ORIGIN", patchelf=patchelf, readelf=readelf)


def collect_staged_files(
    bundle_dir: Path,
    *,
    exclude: Iterable[str] = (),
) -> dict[str, dict[str, Any]]:
    """Collect regular files as manifest file entries (sha256, size, mode).

    Symlinks, special files and unsupported modes are rejected; paths are
    relative POSIX names.  Directories are implied by file names.
    """
    excluded = set(exclude) | {MANIFEST_NAME_SCHEMA2, MANIFEST_NAME_SCHEMA1, "plugin.json.sig"}
    files: dict[str, dict[str, Any]] = {}
    for root, dirs, names in os.walk(bundle_dir, followlinks=False):
        for d in dirs:
            p = Path(root) / d
            if p.is_symlink():
                raise BundleError(f"symlink directory in bundle: {p.relative_to(bundle_dir)}")
        for name in sorted(names):
            p = Path(root) / name
            rel = p.relative_to(bundle_dir).as_posix()
            if p.is_symlink():
                raise BundleError(f"symlink in bundle: {rel}")
            if not p.is_file():
                raise BundleError(f"non-regular file in bundle: {rel}")
            if rel in excluded:
                continue
            st = p.stat()
            mode = st.st_mode & 0o777
            if mode not in (0o644, 0o755):
                raise BundleError(f"bundle file {rel} has unsupported mode {mode:04o} (want 0644 or 0755)")
            files[rel] = {
                "sha256": sha256_file(p),
                "size": st.st_size,
                "mode": f"{mode:04o}",
            }
    if not files:
        raise BundleError(f"bundle directory {bundle_dir} is empty")
    return {k: files[k] for k in sorted(files)}


def _normalize_bundled_requirements(
    engine: str,
    manifest: dict[str, Any],
    files: dict[str, dict[str, Any]],
) -> None:
    spec = BUNDLED_REQUIREMENTS.get(engine)
    if spec is None:
        return
    req_id, soname, rel = spec
    if rel not in files:
        return
    runtime = manifest.get("runtime")
    if not isinstance(runtime, dict):
        return
    reqs = runtime.get("requirements")
    if not isinstance(reqs, list):
        return
    bundled_entry = {
        "id": req_id,
        "kind": "library",
        "soname": soname,
        "provided_by": ["bundled"],
        "bundled_path": rel,
        "optional": False,
    }
    replaced = False
    for idx, req in enumerate(reqs):
        if isinstance(req, dict) and req.get("id") == req_id:
            reqs[idx] = bundled_entry
            replaced = True
            break
    if not replaced:
        reqs.insert(0, bundled_entry)


def build_schema_manifest(
    engine: str,
    plugin_version: str,
    revision: str,
    files: dict[str, dict[str, Any]],
    *,
    host_requirements: Optional[dict[str, Any]] = None,
) -> dict[str, Any]:
    """Emit a manifest via the central metadata helper and validate it."""
    import inspect

    try:
        params = inspect.signature(metadata.manifest_metadata).parameters
    except (TypeError, ValueError):
        params = {}
    if "host_requirements" in params:
        manifest = metadata.manifest_metadata(
            engine, plugin_version, revision, files, host_requirements=host_requirements
        )
    else:
        manifest = metadata.manifest_metadata(engine, plugin_version, revision, files)
    _normalize_bundled_requirements(engine, manifest, files)
    try:
        common.validate_manifest(manifest)
    except Exception as exc:
        raise BundleError(f"manifest validation failed for {engine}: {exc}") from exc
    return manifest


def write_manifest(bundle_dir: Path, manifest: dict[str, Any]) -> Path:
    schema_version = manifest.get("schema_version")
    name = MANIFEST_NAME_SCHEMA2 if schema_version == 2 else MANIFEST_NAME_SCHEMA1
    path = bundle_dir / name
    if path.is_symlink():
        raise BundleError(f"manifest path is a symlink: {path}")
    path.write_bytes(canonical_json_bytes(manifest))
    os.chmod(path, 0o644)
    return path


def audit_bundle_or_raise(
    bundle_dir: Path,
    engine: str,
    *,
    arch: str = "amd64",
    os_name: str = "linux",
    existing_sidecar: Optional[Path] = None,
    readelf: str = "readelf",
    ldd: str = "ldd",
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Run the strict ELF audit and return ``(report, host_requirements)``."""
    arch = normalize_arch(arch)
    try:
        report = elf_audit.audit_bundle(
            bundle_dir, engine, arch=arch, os_name=os_name, readelf=readelf, ldd=ldd
        )
    except elf_audit.AuditError as exc:
        raise BundleError(f"ELF audit failed to run: {exc}") from exc
    if not report["ok"]:
        detail = "; ".join(report["violations"][:12])
        raise BundleError(f"ELF audit failed for {engine}: {detail}")
    hr = report.get("host_requirements")
    if not isinstance(hr, dict):
        raise BundleError("ELF audit succeeded without host_requirements")
    try:
        common.validate_host_requirements(hr, f"{engine} host requirements")
    except Exception as exc:
        raise BundleError(f"invalid host requirements from audit: {exc}") from exc
    if existing_sidecar is not None:
        try:
            existing = json.loads(Path(existing_sidecar).read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            raise BundleError(f"cannot read host requirements sidecar {existing_sidecar}: {exc}") from exc
        if existing != hr:
            raise BundleError(
                f"sidecar {existing_sidecar} does not match fresh ELF audit of {bundle_dir}"
            )
    return report, hr


def write_audit_sidecars(
    report: dict[str, Any],
    hr: dict[str, Any],
    *,
    sidecar_path: Path,
    report_path: Path,
) -> None:
    sidecar_path.parent.mkdir(parents=True, exist_ok=True)
    report_path.parent.mkdir(parents=True, exist_ok=True)
    for path, doc in ((sidecar_path, hr), (report_path, report)):
        tmp = path.with_name(path.name + ".tmp")
        tmp.write_bytes(canonical_json_bytes(doc))
        os.replace(tmp, path)


def audit_bundle_to_sidecar(
    bundle_dir: Path,
    engine: str,
    *,
    arch: str = "amd64",
    os_name: str = "linux",
    sidecar_path: Optional[Path] = None,
    report_path: Optional[Path] = None,
    existing_sidecar: Optional[Path] = None,
    readelf: str = "readelf",
    ldd: str = "ldd",
) -> dict[str, Any]:
    """Run the strict ELF audit and write the host-requirements sidecar."""
    report, hr = audit_bundle_or_raise(
        bundle_dir,
        engine,
        arch=arch,
        os_name=os_name,
        existing_sidecar=existing_sidecar,
        readelf=readelf,
        ldd=ldd,
    )
    out_dir = bundle_dir.parent
    rep = report_path or (out_dir / report_name(engine))
    side = sidecar_path or (out_dir / sidecar_name(engine))
    write_audit_sidecars(report, hr, sidecar_path=side, report_path=rep)
    return report


def default_runtime_search_dirs() -> list[Path]:
    import platform as _platform

    machine = _platform.machine().lower()
    multi = {
        "x86_64": "x86_64-linux-gnu",
        "amd64": "x86_64-linux-gnu",
        "aarch64": "aarch64-linux-gnu",
        "arm64": "aarch64-linux-gnu",
    }.get(machine, "")
    dirs: list[Path] = []
    if multi:
        dirs.extend([Path("/usr/lib") / multi, Path("/lib") / multi])
    dirs.extend([Path("/usr/lib64"), Path("/lib64"), Path("/usr/lib"), Path("/lib")])
    return [d for d in dirs if d.is_dir()]


def collect_runtime_libraries(
    source_dirs: Iterable[Path],
    seeds: Iterable[str],
    dest_lib_dir: Path,
    *,
    search_dirs: Iterable[Path] = (),
    readelf: str = "readelf",
) -> list[str]:
    """Copy the non-glibc DT_NEEDED closure of *seeds* into ``dest/lib``.

    Every dependency must be a regular file in one of *source_dirs* or
    *search_dirs*; glibc-family dependencies stay on the host.  Returns the
    sorted list of copied bare library names.
    """
    lookup: dict[str, tuple[Path, Path]] = {}
    all_dirs = [Path(d) for d in source_dirs] + [Path(d) for d in search_dirs]
    for idx, directory in enumerate(all_dirs):
        if not directory.is_dir():
            continue
        for p in sorted(directory.iterdir()):
            if p.name in lookup:
                continue
            if not p.exists() or not p.is_file():
                continue
            if p.suffix != ".so" and ".so." not in p.name:
                continue
            try:
                real = p.resolve(strict=True)
            except OSError:
                continue
            lookup[p.name] = (real, p)
    dest_lib_dir.mkdir(parents=True, exist_ok=True)
    copied: dict[str, Path] = {}
    queue: list[tuple[str, str]] = []
    for seed in seeds:
        if seed not in lookup:
            raise BundleError(
                f"required runtime library {seed!r} not found in "
                f"{', '.join(str(d) for d in all_dirs)}"
            )
        queue.append((seed, "seed"))
    while queue:
        name, parent = queue.pop(0)
        if _is_glibc_dep(name):
            continue
        if name in copied:
            continue
        if name not in lookup:
            raise BundleError(
                f"runtime dependency {name!r} (needed by {parent}) not found in "
                f"{', '.join(str(d) for d in all_dirs)}"
            )
        real, link = lookup[name]
        if real.is_symlink() or not real.is_file():
            raise BundleError(f"runtime library {name!r} does not resolve to a regular file: {link}")
        dest = dest_lib_dir / name
        tmp = dest.with_name(dest.name + ".tmp")
        tmp.write_bytes(real.read_bytes())
        os.chmod(tmp, 0o644)
        os.replace(tmp, dest)
        copied[name] = dest
        dyn = elf_audit.readelf_dynamic(real, readelf)
        for dep in dyn["needed"]:
            if dep not in copied:
                queue.append((dep, name))
    return sorted(copied)


def engine_header_rel(engine: str) -> str:
    try:
        return ec.header_name_for(engine)
    except ec.EngineContractError as exc:
        raise BundleError(str(exc)) from exc


def locate_engine_header(engine_dir: Path, engine: str) -> Path:
    rel = engine_header_rel(engine)
    candidate = engine_dir / rel
    if not candidate.is_file() or candidate.is_symlink():
        raise BundleError(f"missing {rel} under engine dir {engine_dir}")
    return candidate


def locate_engine_staticlib(engine_dir: Path, engine: str) -> Path:
    try:
        candidates = ec.staticlib_names_for(engine)
        out_name = ec.staticlib_out_for(engine)
    except ec.EngineContractError as exc:
        raise BundleError(str(exc)) from exc
    for rel in candidates:
        candidate = engine_dir / rel
        if candidate.is_file() and not candidate.is_symlink():
            return candidate
    raise BundleError(f"missing {out_name} under engine dir {engine_dir}")


def engine_link_flags(engine: str) -> list[str]:
    try:
        return list(ec.link_flags_for(engine))
    except ec.EngineContractError as exc:
        raise BundleError(str(exc)) from exc


def engine_runtime_libs(engine: str) -> list[str]:
    try:
        return list(ec.runtime_libs_for(engine))
    except ec.EngineContractError as exc:
        raise BundleError(str(exc)) from exc


def engine_cgo_ldflags(engine: str, engine_dir: Path, staticlib_path: Path) -> str:
    """Return CGO_LDFLAGS for a contract engine input directory.

    Declared ``runtime_libs`` are linked dynamically from the normalized
    ``lib/`` directory (``-L`` + rpath-link + ``-l:<soname>``) before the
    contract ``link_flags``; static-only engines keep their C/C++ link flags.
    """
    flags = [str(staticlib_path)]
    runtime_libs = engine_runtime_libs(engine)
    if runtime_libs:
        lib_dir = engine_dir / "lib"
        flags.extend(
            [
                f"-L{lib_dir}",
                f"-Wl,-rpath-link,{lib_dir}",
                *[f"-l:{name}" for name in runtime_libs],
            ]
        )
    flags.extend(engine_link_flags(engine))
    return " ".join(flags)


def stage_runtime_libs(engine_dir: Path, dest_lib_dir: Path, engine: str) -> list[str]:
    """Copy exactly the contract's declared runtime libs into ``dest_lib_dir``."""
    runtime_libs = engine_runtime_libs(engine)
    dest_lib_dir.mkdir(parents=True, exist_ok=True)
    copied: list[str] = []
    for name in runtime_libs:
        src = engine_dir / "lib" / name
        if src.is_symlink() or not src.is_file():
            raise BundleError(f"missing declared runtime library lib/{name} under {engine_dir}")
        if src.stat().st_size == 0:
            raise BundleError(f"declared runtime library lib/{name} is empty")
        dst = dest_lib_dir / name
        shutil.copyfile(src, dst)
        os.chmod(dst, 0o644)
        copied.append(name)
    return copied


def _is_glibc_dep(name: str) -> bool:
    return name in elf_audit.GLIBC_ALLOWED_NEEDED or name.startswith(
        ("libc.so", "ld-linux", "ld-musl")
    )


# ---------------------------------------------------------------------------
# Deterministic tar.gz (USTAR, fixed mtime/uid/gid, sorted members)


def _validate_rel_name(name: str) -> None:
    if not name or name.startswith("/") or "\\" in name or "\x00" in name:
        raise BundleError(f"unsafe archive member name: {name!r}")
    parts = name.split("/")
    if any(p in ("", ".", "..") for p in parts):
        raise BundleError(f"non-canonical archive member name: {name!r}")
    if len(name) > 1024 or any(len(p) > 255 for p in parts):
        raise BundleError(f"archive member name too long: {name!r}")
    if not name.isascii():
        raise BundleError(f"non-ASCII archive member name is not supported: {name!r}")


def _split_ustar_name(name: str) -> tuple[str, str]:
    raw = name.encode("ascii")
    if len(raw) <= 100:
        return name, ""
    for idx in range(len(name) - 1, -1, -1):
        if name[idx] == "/":
            prefix, suffix = name[:idx], name[idx + 1 :]
            if 0 < len(prefix) <= 155 and 0 < len(suffix) <= 100:
                return suffix, prefix
    raise BundleError(f"archive member name too long for USTAR: {name!r}")


def _tar_header(name: str, size: int, mode: int) -> bytes:
    mname, mprefix = _split_ustar_name(name)
    raw_name = mname.encode("ascii")
    raw_prefix = mprefix.encode("ascii")
    h = bytearray(512)
    h[0 : len(raw_name)] = raw_name
    h[100:108] = f"{mode:07o}\0".encode("ascii")
    h[108:116] = b"0000000\0"
    h[116:124] = b"0000000\0"
    h[124:136] = f"{size:011o}\0".encode("ascii")
    h[136:148] = b"00000000000\0"
    h[148:156] = b"        "
    h[156:157] = b"0"
    h[257:263] = b"ustar\0"
    h[263:265] = b"00"
    h[345 : 345 + len(raw_prefix)] = raw_prefix
    checksum = sum(h)
    h[148:156] = f"{checksum:06o}\0 ".encode("ascii")
    return bytes(h)


def write_tar_gz(path: Path, entries: Iterable[tuple[str, bytes, int]]) -> None:
    """Write a deterministic flat tar.gz (USTAR, mtime 0, gzip mtime 0)."""
    normalized = sorted(((name, data, mode) for name, data, mode in entries), key=lambda e: e[0])
    seen: set[str] = set()
    tar_bytes = bytearray()
    for name, data, mode in normalized:
        _validate_rel_name(name)
        if name in seen:
            raise BundleError(f"duplicate archive member: {name!r}")
        seen.add(name)
        if mode not in (0o644, 0o755):
            raise BundleError(f"archive member {name!r} has unsupported mode {mode:o}")
        if not isinstance(data, bytes):
            raise BundleError(f"archive member {name!r} data is not bytes")
        tar_bytes += _tar_header(name, len(data), mode)
        tar_bytes += data
        pad = (-len(data)) % 512
        if pad:
            tar_bytes += b"\0" * pad
    tar_bytes += b"\0" * 1024
    gz_buffer = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=gz_buffer, mtime=0, compresslevel=9) as gz:
        gz.write(bytes(tar_bytes))
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    try:
        tmp.write_bytes(gz_buffer.getvalue())
        os.replace(tmp, path)
    except OSError as exc:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise BundleError(f"cannot write archive {path}: {exc}") from exc


def pack_bundle_archive(
    bundle_dir: Path,
    archive_path: Path,
    *,
    manifest_name: Optional[str] = None,
    signer: Optional[Any] = None,
    extra_entries: Iterable[tuple[str, bytes, int]] = (),
) -> tuple[str, int]:
    """Pack a staged bundle directory into a deterministic .tar.gz.

    The archive contains all regular bundle files (excluding sidecars/reports
    if present in the directory) plus the manifest file itself.  Returns
    ``(sha256, size)``.
    """
    entries: list[tuple[str, bytes, int]] = []
    seen: set[str] = set()
    for root, dirs, names in os.walk(bundle_dir, followlinks=False):
        for d in dirs:
            p = Path(root) / d
            if p.is_symlink():
                raise BundleError(f"symlink directory in bundle: {p.relative_to(bundle_dir)}")
        for name in sorted(names):
            p = Path(root) / name
            rel = p.relative_to(bundle_dir).as_posix()
            if p.is_symlink():
                raise BundleError(f"symlink in bundle: {rel}")
            if not p.is_file():
                raise BundleError(f"non-regular file in bundle: {rel}")
            if rel.endswith(".host-requirements.json") or rel.endswith(".elf-report.json"):
                continue
            st = p.stat()
            mode = st.st_mode & 0o777
            if mode not in (0o644, 0o755):
                raise BundleError(f"bundle file {rel} has unsupported mode {mode:04o}")
            entries.append((rel, p.read_bytes(), mode))
            seen.add(rel)
    if manifest_name is not None and manifest_name not in seen:
        raise BundleError(f"bundle {bundle_dir} is missing {manifest_name}")
    if not seen:
        raise BundleError(f"bundle directory {bundle_dir} has no files")
    entries.extend(extra_entries)
    write_tar_gz(archive_path, entries)
    return sha256_file(archive_path), archive_path.stat().st_size


def write_sha256_file(archive_path: Path) -> Path:
    digest = sha256_file(archive_path)
    path = archive_path.with_name(archive_path.name + ".sha256")
    path.write_text(f"{digest}  {archive_path.name}\n", encoding="ascii")
    os.chmod(path, 0o644)
    return path


__all__ = [
    "BundleError",
    "BUNDLED_REQUIREMENTS",
    "SUPPORTED_ARCHES",
    "audit_bundle_or_raise",
    "audit_bundle_to_sidecar",
    "build_schema_manifest",
    "canonical_json_bytes",
    "collect_runtime_libraries",
    "collect_staged_files",
    "configure_runpaths",
    "default_runtime_search_dirs",
    "normalize_arch",
    "pack_bundle_archive",
    "patchelf_binary",
    "report_name",
    "set_runpath",
    "sha256_bytes",
    "sha256_file",
    "sidecar_name",
    "write_audit_sidecars",
    "write_manifest",
    "write_sha256_file",
    "write_tar_gz",
]
