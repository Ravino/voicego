#!/usr/bin/env python3
"""Strict ELF audit for native plugin bundles and data-asset archives.

Implements the ADR-0019 Phase 3 contract:

* bundle layout: ``voicego-engine-<engine>`` at root, shared libraries under
  ``lib/`` (legacy root library allowed only for newfon's rulexdb);
* ELF64, little-endian, expected machine (amd64/x86-64 or arm64/aarch64);
* engine RUNPATH exactly ``$ORIGIN/lib:$ORIGIN``, library RUNPATH exactly
  ``$ORIGIN``; RPATH anywhere is rejected;
* DT_NEEDED outside the bundle may only be the glibc family; every other
  runtime dependency must be present in ``lib/`` (or the newfon legacy root);
* bundled glibc (``libc.so*``, loader and the rest of the glibc family) is a
  hard failure;
* ``ldd`` with an empty ``LD_LIBRARY_PATH`` in a scratch environment must
  resolve every non-glibc dependency inside the bundle;
* emits strict host requirements with mandatory ``glibcxx_max`` and
  ``bundled_libs`` fields matching internal/hostcompat/requirements.go.

Exit codes: 0 success, 1 audit violations/mismatch, 2 usage or I/O error.
"""
from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
import re
import struct
import subprocess
import sys
import tarfile
import tempfile
import zipfile
from pathlib import Path

import vg_tmp  # noqa: E402

vg_tmp.configure()
from typing import Any, Iterable, Optional

sys.dont_write_bytecode = True

REPORT_SCHEMA_VERSION = 1

# Allowed host (outside-bundle) DT_NEEDED names: glibc family only.
GLIBC_ALLOWED_NEEDED = frozenset(
    {
        "libc.so.6",
        "libm.so.6",
        "libdl.so.2",
        "libpthread.so.0",
        "librt.so.1",
        "ld-linux-x86-64.so.2",
        "ld-linux-aarch64.so.1",
        "libresolv.so.2",
    }
)

# Names that must never be bundled: glibc, the dynamic loader and the other
# glibc runtime libraries (the plan calls out libc/ld as a hard failure and
# requires glibc-only deps to stay on the host).
GLIBC_FAMILY_NAMES = GLIBC_ALLOWED_NEEDED


def _is_glibc_name(name: str) -> bool:
    base = name.rsplit("/", 1)[-1]
    if base in GLIBC_FAMILY_NAMES:
        return True
    if base.startswith(("libc.so", "ld-linux", "ld-musl")):
        return True
    # libm/libdl/libpthread/librt/libresolv versioned forms bundled would also
    # be glibc copies.
    for prefix in (
        "libm.so",
        "libdl.so",
        "libpthread.so",
        "librt.so",
        "libresolv.so",
        "libutil.so",
        "libanl.so",
    ):
        if base.startswith(prefix):
            return True
    return False


ARCH_MACHINE = {
    "amd64": (62, "x86-64"),  # EM_X86_64
    "x86_64": (62, "x86-64"),
    "arm64": (183, "AArch64"),  # EM_AARCH64
    "aarch64": (183, "AArch64"),
}

ALLOWED_OS = ("linux",)

ELF_MAGIC = b"\x7fELF"
ELFCLASS64 = 2
ELFDATA2LSB = 1
ET_EXEC = 2
ET_DYN = 3

NATIVE_NAME_RE = re.compile(
    r"(?:^|/)(?:lib[^/]*\.so(?:\.[0-9]+)*|[^/]*\.so(?:\.[0-9]+)+|ld-linux[^/]*|ld-musl[^/]*)$"
)
NEWFON_ROOT_LIB_RE = re.compile(r"^librulexdb-newfon\.so(?:\.[0-9]+)*$")
SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+(?:\.[0-9]+)?$")
VERSION_SYMBOL_RE = re.compile(r"^(GLIBC|GLIBCXX|CXXABI)_([0-9]+(?:\.[0-9]+)*)$")


class AuditError(Exception):
    """I/O or tooling error that prevents an audit from completing."""


# ---------------------------------------------------------------------------
# Version helpers


def version_tuple(version: str) -> tuple[int, ...]:
    parts = [int(p) for p in version.split(".")]
    while len(parts) < 4:
        parts.append(0)
    return tuple(parts[: max(4, len(parts))])


def version_max(values: Iterable[str]) -> Optional[str]:
    best: Optional[str] = None
    best_t: Optional[tuple[int, ...]] = None
    for value in values:
        t = version_tuple(value)
        if best_t is None or t > best_t:
            best, best_t = value, t
    return best


def version_at_least(a: str, b: str) -> bool:
    return version_tuple(a) >= version_tuple(b)


# ---------------------------------------------------------------------------
# Low-level ELF/readelf/ldd parsing


def parse_elf_header(data: bytes) -> dict[str, Any]:
    """Parse the ELF header from the first bytes of a file."""
    if len(data) < 64:
        raise AuditError("file is too short for an ELF header")
    if data[:4] != ELF_MAGIC:
        raise AuditError("bad ELF magic")
    ei_class = data[4]
    ei_data = data[5]
    if ei_class != ELFCLASS64:
        raise AuditError(f"unsupported ELF class {ei_class} (want ELF64)")
    if ei_data != ELFDATA2LSB:
        raise AuditError(f"unsupported ELF data encoding {ei_data} (want little-endian)")
    e_type, e_machine = struct.unpack_from("<HH", data, 16)
    return {
        "class": "ELF64",
        "data": "little-endian",
        "type_code": e_type,
        "type": {ET_EXEC: "EXEC", ET_DYN: "DYN"}.get(e_type, f"type-{e_type}"),
        "machine_code": e_machine,
        "machine": {
            62: "x86-64",
            183: "AArch64",
        }.get(e_machine, f"machine-{e_machine}"),
    }


def _run_tool(cmd: list[str], what: str, env: Optional[dict[str, str]] = None) -> subprocess.CompletedProcess[str]:
    try:
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            errors="replace",
            env=env,
            timeout=60,
            check=False,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise AuditError(f"cannot run {what} ({cmd[0]}): {exc}") from exc
    return proc


def readelf_dynamic(path: Path, readelf: str = "readelf") -> dict[str, Any]:
    proc = _run_tool([readelf, "-d", "--wide", str(path)], "readelf -d")
    if proc.returncode != 0:
        raise AuditError(f"readelf -d failed for {path}: {proc.stderr.strip() or 'no output'}")
    return parse_readelf_dynamic(proc.stdout)


def parse_readelf_dynamic(text: str) -> dict[str, Any]:
    """Parse ``readelf -d`` output."""
    needed: list[str] = []
    soname: Optional[str] = None
    rpaths: list[str] = []
    runpaths: list[str] = []
    tags: list[str] = []
    for line in text.splitlines():
        m = re.search(r"\(([A-Z0-9_]+)\)\s*(.*)$", line)
        if not m:
            continue
        tag, rest = m.group(1), m.group(2).strip()
        tags.append(tag)
        if tag == "NEEDED":
            mm = re.search(r"Shared library:\s*\[(.*?)\]", rest)
            if mm:
                needed.append(mm.group(1))
        elif tag == "SONAME":
            mm = re.search(r"Library soname:\s*\[(.*?)\]", rest)
            if mm:
                soname = mm.group(1)
        elif tag == "RPATH":
            mm = re.search(r"Library rpath:\s*\[(.*?)\]", rest)
            rpaths.append(mm.group(1) if mm else rest)
        elif tag == "RUNPATH":
            mm = re.search(r"Library runpath:\s*\[(.*?)\]", rest)
            runpaths.append(mm.group(1) if mm else rest)
    return {
        "needed": needed,
        "soname": soname,
        "rpath": rpaths,
        "runpath": runpaths,
        "tags": tags,
    }


def readelf_versions(path: Path, readelf: str = "readelf") -> dict[str, Any]:
    proc = _run_tool([readelf, "--version-info", "--wide", str(path)], "readelf --version-info")
    if proc.returncode != 0:
        raise AuditError(
            f"readelf --version-info failed for {path}: {proc.stderr.strip() or 'no output'}"
        )
    return parse_version_info(proc.stdout)


def parse_version_info(text: str) -> dict[str, Any]:
    """Extract required GLIBC/GLIBCXX/CXXABI versions from .gnu.version_r.

    ``readelf --version-info`` prints version definitions and version needs.
    A definition in libstdc++.so does not require a host version, so only the
    "Version needs section" blocks are considered.  Each need entry names the
    file (libc.so.6, libstdc++.so.6, ...) that provides the symbol version.
    """
    versions: dict[str, set[str]] = {"GLIBC": set(), "GLIBCXX": set(), "CXXABI": set()}
    by_file: dict[str, set[str]] = {}
    in_needs = False
    current_file: Optional[str] = None
    for line in text.splitlines():
        stripped = line.strip()
        if "Version needs section" in stripped:
            in_needs = True
            current_file = None
            continue
        if in_needs and stripped.startswith("Version definition section"):
            in_needs = False
            current_file = None
            continue
        if in_needs and stripped.startswith("Version symbols section"):
            in_needs = False
            current_file = None
            continue
        if not in_needs:
            continue
        fm = re.search(r"\bFile:\s*(\S+)\s+Cnt:", stripped)
        if fm:
            current_file = fm.group(1)
            by_file.setdefault(current_file, set())
            continue
        nm = re.search(r"\bName:\s*(\S+)\b", stripped)
        if nm:
            symbol = nm.group(1)
            sm = VERSION_SYMBOL_RE.match(symbol)
            if sm:
                family, ver = sm.group(1), sm.group(2)
                versions[family].add(ver)
                if current_file:
                    by_file.setdefault(current_file, set()).add(symbol)
    return {
        "glibc": sorted(versions["GLIBC"], key=version_tuple),
        "glibc_max": version_max(versions["GLIBC"]),
        "glibcxx": sorted(versions["GLIBCXX"], key=version_tuple),
        "glibcxx_max": version_max(versions["GLIBCXX"]),
        "cxxabi": sorted(versions["CXXABI"], key=version_tuple),
        "cxxabi_max": version_max(versions["CXXABI"]),
        "by_file": {k: sorted(v) for k, v in sorted(by_file.items())},
    }


def clean_ldd_env() -> dict[str, str]:
    """Environment with an explicitly empty LD_LIBRARY_PATH."""
    env = {
        "PATH": "/usr/bin:/bin",
        "LC_ALL": "C",
        "LANG": "C",
        "LD_LIBRARY_PATH": "",
        "HOME": "/nonexistent",
    }
    return env


def ldd_elf(path: Path, ldd: str = "ldd") -> list[dict[str, Any]]:
    proc = _run_tool([ldd, str(path)], "ldd", env=clean_ldd_env())
    if proc.returncode != 0:
        raise AuditError(f"ldd failed for {path}: {proc.stderr.strip() or proc.stdout.strip()}")
    return parse_ldd(proc.stdout, str(path))


def parse_ldd(text: str, what: str = "") -> list[dict[str, Any]]:
    entries: list[dict[str, Any]] = []
    for raw in text.splitlines():
        line = raw.strip()
        if not line:
            continue
        if line.startswith("linux-vdso") or line.startswith("linux-gate"):
            entries.append({"line": line, "name": line.split()[0], "resolved": None, "kind": "vdso"})
            continue
        if "not found" in line:
            name = line.split("=>")[0].strip()
            entries.append({"line": line, "name": name, "resolved": None, "kind": "not-found"})
            continue
        if "=>" in line:
            left, right = line.split("=>", 1)
            name = left.strip()
            resolved_part = right.strip()
            target = resolved_part.split(" (", 1)[0].strip()
            if not target:
                entries.append({"line": line, "name": name, "resolved": None, "kind": "not-found"})
            else:
                entries.append({"line": line, "name": name, "resolved": target, "kind": "library"})
            continue
        if line.startswith("statically linked") or line.startswith("not a dynamic executable"):
            entries.append({"line": line, "name": what.rsplit("/", 1)[-1], "resolved": None, "kind": "static"})
            continue
        # Loader line: absolute path without "=>".
        target = line.split(" (", 1)[0].strip()
        if target.startswith("/"):
            entries.append(
                {
                    "line": line,
                    "name": target.rsplit("/", 1)[-1],
                    "resolved": target,
                    "kind": "loader",
                }
            )
            continue
        entries.append({"line": line, "name": line, "resolved": None, "kind": "unknown"})
    return entries


# ---------------------------------------------------------------------------
# Bundle audit


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _is_within(path: Path, root: Path) -> bool:
    try:
        path.resolve().relative_to(root.resolve())
        return True
    except ValueError:
        return False


def _is_engine_library_name(name: str, engine: str) -> bool:
    if engine == "newfon":
        return bool(NEWFON_ROOT_LIB_RE.match(name))
    return False


def _archive_scan_data(path: Path) -> dict[str, Any]:
    """Audit a data-asset archive for ELF/native files without extracting."""
    violations: list[str] = []
    entries: list[dict[str, Any]] = []
    name = path.name
    members: list[tuple[str, Optional[tarfile.TarInfo], Optional[zipfile.ZipInfo], Any]] = []

    if not path.is_file():
        raise AuditError(f"data archive not found: {path}")
    try:
        tf = tarfile.open(path, mode="r:*")
    except tarfile.TarError:
        tf = None
    if tf is not None:
        try:
            for info in tf.getmembers():
                members.append((info.name, info, None, tf))
        finally:
            pass
    else:
        try:
            zf = zipfile.ZipFile(path)
        except (zipfile.BadZipFile, OSError) as exc:
            raise AuditError(f"cannot read data archive {path}: {exc}") from exc
        try:
            for info in zf.infolist():
                members.append((info.filename, None, info, zf))
        finally:
            pass

    if not members:
        violations.append("data archive is empty")

    for member_name, tinfo, zinfo, handle in members:
        is_tar = tinfo is not None
        is_dir = tinfo.isdir() if is_tar else zinfo.is_dir()
        is_symlink = tinfo.issym() if is_tar else ((zinfo.external_attr >> 16) & 0o170000) == 0o120000
        is_regular = tinfo.isfile() if is_tar else not is_dir and not is_symlink
        mode = (tinfo.mode if is_tar else (zinfo.external_attr >> 16) & 0o777)
        size = int(tinfo.size if is_tar else zinfo.file_size)
        entry: dict[str, Any] = {
            "name": member_name,
            "size": size,
            "mode": f"{mode:04o}",
            "kind": "file" if is_regular else ("dir" if is_dir else "non-regular"),
        }
        if member_name.startswith("/") or ".." in Path(member_name).parts:
            violations.append(f"{member_name}: unsafe archive member path")
        if not is_regular and not is_dir:
            violations.append(f"{member_name}: non-regular archive member is not allowed")
        if is_dir:
            entries.append(entry)
            continue
        if is_regular:
            head = b""
            if is_tar:
                fh = handle.extractfile(tinfo)
                if fh is not None:
                    head = fh.read(4)
            else:
                with handle.open(zinfo) as fh:
                    head = fh.read(4)
            entry["is_elf"] = head == ELF_MAGIC
            if head == ELF_MAGIC:
                violations.append(f"{member_name}: ELF file is not allowed in a data asset")
            elif NATIVE_NAME_RE.search(member_name):
                violations.append(f"{member_name}: native library/executable name is not allowed in a data asset")
            elif mode & 0o111:
                entry["executable"] = True
            if NATIVE_NAME_RE.search(member_name) and head == ELF_MAGIC:
                pass
        entries.append(entry)
    return {
        "schema_version": REPORT_SCHEMA_VERSION,
        "mode": "data-archive",
        "archive": str(path),
        "sha256": _sha256(path),
        "ok": not violations,
        "violations": violations,
        "entries": entries,
    }


def audit_bundle(
    bundle_dir: Path,
    engine: str,
    *,
    arch: str = "amd64",
    os_name: str = "linux",
    readelf: str = "readelf",
    ldd: str = "ldd",
) -> dict[str, Any]:
    """Audit a native plugin bundle directory and return a report dict."""
    violations: list[str] = []
    files_report: dict[str, Any] = {}
    if os_name not in ALLOWED_OS:
        violations.append(f"unsupported os {os_name!r} (want linux)")
    arch_norm = arch
    if arch in ("x86_64",):
        arch_norm = "amd64"
    elif arch in ("aarch64",):
        arch_norm = "arm64"
    if arch_norm not in ARCH_MACHINE:
        violations.append(f"unsupported arch {arch!r} (want amd64 or arm64)")
    want_machine = ARCH_MACHINE.get(arch_norm, (None, None))[0]
    expected_engine_rel = f"voicego-engine-{engine}"
    if not bundle_dir.is_dir():
        raise AuditError(f"bundle directory not found: {bundle_dir}")

    all_entries: list[Path] = []
    for root, dirs, files in os.walk(bundle_dir, followlinks=False):
        dirs.sort()
        for d in list(dirs):
            p = Path(root) / d
            if p.is_symlink():
                violations.append(f"{p.relative_to(bundle_dir)}: symlink directories are not allowed")
                dirs.remove(d)
        for f in sorted(files):
            all_entries.append(Path(root) / f)

    if not (bundle_dir / expected_engine_rel).is_file():
        violations.append(f"missing engine binary at bundle root: {expected_engine_rel}")

    elf_paths: list[Path] = []
    for p in all_entries:
        rel = p.relative_to(bundle_dir).as_posix()
        if p.is_symlink():
            violations.append(f"{rel}: symlinks are not allowed in native bundles")
            files_report[rel] = {"kind": "symlink", "violations": ["symlink"]}
            continue
        if not p.is_file():
            violations.append(f"{rel}: non-regular file in bundle")
            continue
        try:
            head = p.read_bytes()[:64]
        except OSError as exc:
            violations.append(f"{rel}: cannot read: {exc}")
            continue
        if head[:4] != ELF_MAGIC:
            continue
        elf_paths.append(p)
        if rel == expected_engine_rel:
            role = "engine"
        elif rel.startswith("lib/") and rel.count("/") == 1:
            role = "library"
        elif _is_engine_library_name(rel, engine):
            role = "library"
        else:
            role = "unexpected"
            violations.append(f"{rel}: ELF file outside engine root or lib/ is not allowed")
        files_report[rel] = {"kind": role, "size": p.stat().st_size, "sha256": _sha256(p)}

    bundled_libs: set[str] = set()
    bundled_names: set[str] = set()
    bundled_lib_paths: list[Path] = []
    host_needed: set[str] = set()
    all_glibc_versions: list[str] = []
    all_glibcxx_versions: list[str] = []
    all_cxxabi_versions: list[str] = []
    libstdcpp_bundled = False
    all_needed: dict[str, list[str]] = {}

    for p in elf_paths:
        rel = p.relative_to(bundle_dir).as_posix()
        entry = files_report[rel]
        role = entry["kind"]
        try:
            header = parse_elf_header(p.read_bytes()[:64])
        except (AuditError, OSError) as exc:
            violations.append(f"{rel}: invalid ELF header: {exc}")
            entry["violations"] = ["invalid ELF header"]
            continue
        entry.update(
            {
                "elf_class": header["class"],
                "elf_data": header["data"],
                "elf_type": header["type"],
                "elf_machine": header["machine"],
            }
        )
        if header["type_code"] not in (ET_EXEC, ET_DYN):
            violations.append(f"{rel}: ELF type {header['type']} is not executable/shared object")
        if want_machine is not None and header["machine_code"] != want_machine:
            violations.append(
                f"{rel}: ELF machine {header['machine']} does not match requested arch {arch_norm}"
            )
        try:
            dyn = readelf_dynamic(p, readelf)
        except AuditError as exc:
            violations.append(f"{rel}: {exc}")
            entry["violations"] = entry.get("violations", []) + ["not a dynamic ELF"]
            continue
        entry["needed"] = dyn["needed"]
        entry["soname"] = dyn["soname"]
        entry["rpath"] = dyn["rpath"]
        entry["runpath"] = dyn["runpath"]

        if role == "library":
            bundled_lib_paths.append(p)
            libname = dyn["soname"] or p.name
            bundled_libs.add(libname)
            bundled_names.add(p.name)
            if dyn["soname"]:
                bundled_names.add(dyn["soname"])
            if p.name == "libstdc++.so.6" or dyn["soname"] == "libstdc++.so.6":
                libstdcpp_bundled = True
            if _is_glibc_name(p.name) or _is_glibc_name(libname):
                violations.append(f"{rel}: bundling glibc-family library ({p.name}) is forbidden")

        if dyn["rpath"]:
            violations.append(f"{rel}: RPATH is forbidden (found {dyn['rpath']!r}); use RUNPATH")
        want_runpath = "$ORIGIN/lib:$ORIGIN" if role == "engine" else "$ORIGIN"
        if role in ("engine", "library"):
            if dyn["runpath"] != [want_runpath]:
                violations.append(
                    f"{rel}: RUNPATH must be exactly [{want_runpath!r}], found {dyn['runpath']!r}"
                )
        elif dyn["runpath"] and dyn["runpath"] != ["$ORIGIN/lib:$ORIGIN"]:
            violations.append(f"{rel}: unexpected RUNPATH {dyn['runpath']!r}")

        all_needed[rel] = list(dyn["needed"])
        for dep in dyn["needed"]:
            if _is_glibc_name(dep):
                if dep not in GLIBC_ALLOWED_NEEDED:
                    violations.append(f"{rel}: unsupported host glibc dependency {dep!r}")
                host_needed.add(dep)

        try:
            ver = readelf_versions(p, readelf)
        except AuditError as exc:
            violations.append(f"{rel}: {exc}")
            ver = {"glibc": [], "glibc_max": None, "glibcxx": [], "glibcxx_max": None, "cxxabi": [], "cxxabi_max": None, "by_file": {}}
        entry["glibc_versions"] = ver["glibc"]
        entry["glibc_max"] = ver["glibc_max"]
        entry["glibcxx_max"] = ver["glibcxx_max"]
        entry["cxxabi_max"] = ver["cxxabi_max"]
        entry["version_files"] = ver["by_file"]
        all_glibc_versions.extend(ver["glibc"])
        all_glibcxx_versions.extend(ver["glibcxx"])
        all_cxxabi_versions.extend(ver["cxxabi"])

    # Resolve DT_NEEDED against the bundle and check the allowlist.
    lib_by_name: dict[str, Path] = {}
    for p in bundled_lib_paths:
        lib_by_name[p.name] = p
        rel = p.relative_to(bundle_dir).as_posix()
        soname = files_report.get(rel, {}).get("soname")
        if soname:
            lib_by_name[soname] = p
    host_libstdcpp_needed = False
    for rel, needed in sorted(all_needed.items()):
        for dep in needed:
            if _is_glibc_name(dep):
                if dep not in lib_by_name and dep == "libstdc++.so.6":
                    host_libstdcpp_needed = True
                continue
            if dep not in lib_by_name:
                violations.append(
                    f"{rel}: DT_NEEDED {dep!r} is not bundled in lib/ (only glibc may come from host)"
                )
                if dep == "libstdc++.so.6":
                    host_libstdcpp_needed = True
            elif _is_glibc_name(lib_by_name[dep].name):
                violations.append(f"{rel}: DT_NEEDED {dep!r} resolves to bundled glibc")

    # ldd with empty LD_LIBRARY_PATH inside a scratch cwd.
    for p in elf_paths:
        rel = p.relative_to(bundle_dir).as_posix()
        entry = files_report.get(rel, {})
        try:
            with tempfile.TemporaryDirectory(prefix="elf-audit-") as td:
                proc = subprocess.run(
                    [ldd, str(p.resolve())],
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    text=True,
                    errors="replace",
                    env=clean_ldd_env(),
                    cwd=td,
                    timeout=60,
                    check=False,
                )
            if proc.returncode != 0:
                raise AuditError(proc.stderr.strip() or proc.stdout.strip() or "ldd exited non-zero")
            ldd_entries = parse_ldd(proc.stdout, str(p))
        except (AuditError, OSError, subprocess.TimeoutExpired) as exc:
            violations.append(f"{rel}: ldd failed: {exc}")
            entry["ldd"] = []
            continue
        dep_records: list[dict[str, Any]] = []
        for item in ldd_entries:
            if item["kind"] in ("vdso",):
                continue
            if item["kind"] == "not-found":
                violations.append(f"{rel}: ldd could not resolve {item['name']!r}")
                dep_records.append({"name": item["name"], "kind": "not-found", "inside_bundle": False})
                continue
            if item["kind"] == "static":
                # ldd prints "statically linked" for a shared library with no
                # DT_NEEDED entries; that is valid.  A static engine is not.
                if role == "library" and not entry.get("needed"):
                    continue
                violations.append(f"{rel}: not a dynamically linked ELF")
                continue
            if item["kind"] == "loader":
                if not _is_glibc_name(item["name"]):
                    violations.append(f"{rel}: unexpected loader {item['resolved']!r}")
                dep_records.append(
                    {
                        "name": item["name"],
                        "kind": "loader",
                        "resolved": item["resolved"],
                        "inside_bundle": _is_within(Path(item["resolved"]), bundle_dir),
                    }
                )
                continue
            resolved = item.get("resolved")
            if item["kind"] == "unknown" or not resolved:
                violations.append(f"{rel}: unrecognized ldd line {item['line']!r}")
                continue
            name = item["name"]
            rpath = Path(resolved)
            inside = _is_within(rpath, bundle_dir)
            if _is_glibc_name(name):
                if inside:
                    violations.append(f"{rel}: host glibc dependency {name!r} resolved inside bundle")
            else:
                if not inside:
                    violations.append(
                        f"{rel}: non-glibc dependency {name!r} resolved outside bundle: {resolved}"
                    )
                elif not _is_within(rpath, bundle_dir / "lib") and not (
                    _is_within(rpath, bundle_dir)
                    and _is_engine_library_name(name, engine)
                ):
                    violations.append(f"{rel}: dependency {name!r} resolved outside lib/: {resolved}")
                if name in GLIBC_FAMILY_NAMES:
                    violations.append(f"{rel}: dependency {name!r} resolved as host glibc")
            dep_records.append(
                {
                    "name": name,
                    "kind": item["kind"],
                    "resolved": resolved,
                    "inside_bundle": inside,
                }
            )
        entry["ldd"] = dep_records

    glibc_max = version_max(all_glibc_versions)
    if glibc_max is None:
        violations.append("no GLIBC symbol versions found in bundle ELFs")
        glibc_max = "2.0"
    glibcxx_measured = version_max(all_glibcxx_versions)
    cxxabi_measured = version_max(all_cxxabi_versions)
    if host_libstdcpp_needed:
        violations.append(
            "host libstdc++.so.6 is required by DT_NEEDED; bundle libstdc++.so.6 in lib/ "
            "so glibcxx_max can be null"
        )
        glibcxx_max: Optional[str] = glibcxx_measured
    elif libstdcpp_bundled:
        glibcxx_max = None
    else:
        glibcxx_max = None if glibcxx_measured is None else glibcxx_measured

    libs_sorted = sorted(bundled_libs)
    host_requirements = {
        "os": "linux",
        "arch": arch_norm,
        "libc": {"type": "glibc", "min_version": glibc_max},
        "glibcxx_max": glibcxx_max,
        "bundled_libs": libs_sorted,
    }

    report = {
        "schema_version": REPORT_SCHEMA_VERSION,
        "mode": "native-bundle",
        "engine": engine,
        "os": os_name,
        "arch": arch_norm,
        "bundle_dir": str(bundle_dir),
        "ok": not violations,
        "violations": violations,
        "host_requirements": host_requirements if not violations else None,
        "measured": {
            "glibc_max": glibc_max,
            "glibcxx_max": glibcxx_measured,
            "cxxabi_max": cxxabi_measured,
            "host_libstdcpp_required": host_libstdcpp_needed,
            "bundled_libstdcpp": libstdcpp_bundled,
        },
        "bundled_libs": libs_sorted,
        "files": {k: files_report[k] for k in sorted(files_report)},
    }
    return report


def _canonical_json(doc: Any) -> str:
    return json.dumps(doc, sort_keys=True, indent=2, ensure_ascii=False) + "\n"


def _validate_host_requirements(doc: Any) -> Optional[str]:
    try:
        import plugin_catalog_common as common  # type: ignore
    except Exception:
        common = None
    if common is not None:
        try:
            common.validate_host_requirements(doc, "host requirements")
        except Exception as exc:
            return str(exc)
    # Also enforce the strict mandatory fields locally even without common.
    if not isinstance(doc, dict):
        return "host requirements must be an object"
    if "glibcxx_max" not in doc:
        return "host requirements missing glibcxx_max"
    if "bundled_libs" not in doc:
        return "host requirements missing bundled_libs"
    libs = doc.get("bundled_libs")
    if not isinstance(libs, list) or libs != sorted(libs) or len(libs) != len(set(libs)):
        return "host requirements bundled_libs must be sorted and unique"
    libc = doc.get("libc")
    if not isinstance(libc, dict) or not SEMVER_RE.match(str(libc.get("min_version", ""))):
        return "host requirements libc.min_version is invalid"
    if doc.get("glibcxx_max") is not None and not SEMVER_RE.match(str(doc["glibcxx_max"])):
        return "host requirements glibcxx_max is invalid"
    return None


def _write_report(path: Optional[Path], doc: dict[str, Any]) -> None:
    if path is None:
        return
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(_canonical_json(doc), encoding="utf-8")
    os.replace(tmp, path)


def _write_atomic(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(text, encoding="utf-8")
    os.replace(tmp, path)


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description="Strict ELF audit for voicego native bundles and data assets")
    p.add_argument("--bundle-dir", type=Path, help="Staged bundle directory to audit")
    p.add_argument("--engine", help="Engine name (rhvoice, espeak, piper, newfon)")
    p.add_argument("--arch", default="amd64", help="Target architecture (amd64 or arm64)")
    p.add_argument("--os", default="linux", dest="os_name", help="Target OS (linux)")
    p.add_argument("--out", type=Path, help="Write strict host-requirements JSON here")
    p.add_argument("--report", type=Path, help="Write full audit report JSON here")
    p.add_argument("--verify-only", action="store_true", help="Verify --out matches a fresh audit")
    p.add_argument("--data-archive", type=Path, help="Audit a data archive for ELF/native files")
    p.add_argument("--readelf", default=os.environ.get("READELF", "readelf"), help=argparse.SUPPRESS)
    p.add_argument("--ldd", default=os.environ.get("LDD", "ldd"), help=argparse.SUPPRESS)
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    script_dir = str(Path(__file__).resolve().parent)
    if script_dir not in sys.path:
        sys.path.insert(0, script_dir)

    if args.data_archive is not None:
        if args.bundle_dir or args.out or args.verify_only:
            print("elf_audit: --data-archive cannot be combined with bundle options", file=sys.stderr)
            return 2
        try:
            report = _archive_scan_data(args.data_archive)
        except AuditError as exc:
            print(f"elf_audit: {exc}", file=sys.stderr)
            return 2
        _write_report(args.report, report)
        print(_canonical_json(report), end="")
        return 0 if report["ok"] else 1

    if args.bundle_dir is None or not args.engine:
        print("elf_audit: --bundle-dir and --engine are required (or use --data-archive)", file=sys.stderr)
        return 2
    if args.verify_only and args.out is None:
        print("elf_audit: --verify-only requires --out", file=sys.stderr)
        return 2
    try:
        report = audit_bundle(
            args.bundle_dir,
            args.engine,
            arch=args.arch,
            os_name=args.os_name,
            readelf=args.readelf,
            ldd=args.ldd,
        )
    except AuditError as exc:
        print(f"elf_audit: {exc}", file=sys.stderr)
        return 2

    hr = report.get("host_requirements")
    if hr is not None:
        err = _validate_host_requirements(hr)
        if err:
            report["violations"].append(f"host requirements validation failed: {err}")
            report["ok"] = False
            report["host_requirements"] = None

    if args.verify_only:
        try:
            existing = json.loads(args.out.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            report["violations"].append(f"cannot read existing host requirements {args.out}: {exc}")
            report["ok"] = False
        else:
            if report["ok"] and existing != report["host_requirements"]:
                report["violations"].append(
                    f"existing host requirements {args.out} do not match fresh audit"
                )
                report["ok"] = False
    elif report["ok"] and hr is not None and args.out is not None:
        _write_atomic(args.out, _canonical_json(hr))
    elif not report["ok"] and args.out is not None:
        report["violations"].append("host requirements not written due to audit violations")

    report["ok"] = not report["violations"]
    _write_report(args.report, report)
    # Print the report to stdout for callers that capture it; avoid bloating tests.
    print(_canonical_json(report), end="")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
