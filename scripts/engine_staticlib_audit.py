#!/usr/bin/env python3
"""Audit a normalized external-engine staticlib input directory.

Verifies the pinned engine release contract used by the granit pilot and any
future ``kind: "engine"`` lock entries:

* ``include/granit_tts.h`` exists, is a regular file, matches the pinned
  SHA-256 and declares the expected C ABI major (and minor when the header
  provides ``GRANIT_TTS_ABI_MAJOR``/``MINOR`` macros);
* ``libgranit_tts.a`` (top level or under ``lib/``) is a GNU ar archive whose
  members are all ELF64 little-endian relocatable objects for the requested
  architecture;
* GLIBC versions recorded in object ``.gnu.version_r`` needs do not exceed the
  configured baseline;
* the engine input directory contains no shared libraries or stray ELF
  executables (``.so``/CLI binaries from an upstream release must already have
  been filtered out by the resolver).

Relocatable ELF objects generally carry unversioned undefined symbol
references; the final plugin bundle's :mod:`elf_audit` pass is the authority
for the linked binary's host GLIBC requirement.

Exit codes: 0 audit passed, 1 audit violations, 2 usage/I/O error.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import struct
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Optional

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import elf_audit  # noqa: E402

REPORT_SCHEMA_VERSION = 1
ELF_MAGIC = b"\x7fELF"
ET_REL = 1
DEFAULT_ENGINE = "granit"
HEADER_REL = "include/granit_tts.h"
STATICLIB_NAMES = ("libgranit_tts.a", "lib/libgranit_tts.a")


def _engine_contract(engine: str) -> tuple[str, tuple[str, ...], re.Pattern[str], re.Pattern[str], re.Pattern[str]]:
    if not re.fullmatch(r"[a-z][a-z0-9]*", engine):
        raise EngineAuditError(f"invalid engine name {engine!r}")
    prefix = engine.upper() + "_TTS"
    header = f"include/{engine}_tts.h"
    lib = f"lib{engine}_tts.a"
    names = (lib, f"lib/{lib}")
    version_re = re.compile(
        rf"^\s*#define\s+{prefix}_ABI_VERSION\s+(\d+)(?:u|U|ul|UL)?\b", re.MULTILINE
    )
    major_re = re.compile(
        rf"^\s*#define\s+{prefix}_ABI_MAJOR\s+(\d+)(?:u|U|ul|UL)?\b", re.MULTILINE
    )
    minor_re = re.compile(
        rf"^\s*#define\s+{prefix}_ABI_MINOR\s+(\d+)(?:u|U|ul|UL)?\b", re.MULTILINE
    )
    return header, names, version_re, major_re, minor_re
GLIBC_SCAN_RE = re.compile(rb"GLIBC_([0-9]+(?:\.[0-9]+)+)")


class EngineAuditError(Exception):
    """Usage or I/O failure before an audit report can be produced."""


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    try:
        with Path(path).open("rb") as fh:
            for chunk in iter(lambda: fh.read(1 << 20), b""):
                h.update(chunk)
    except OSError as exc:
        raise EngineAuditError(f"cannot read {path}: {exc}") from exc
    return h.hexdigest()


def version_tuple(value: str) -> tuple[int, ...]:
    return tuple(int(part) for part in value.split("."))


def _parse_ar(data: bytes, what: str) -> list[tuple[str, bytes]]:
    """Parse a GNU ar archive, resolving the long-name table."""
    if not data.startswith(b"!<arch>\n"):
        raise EngineAuditError(f"{what}: not an ar archive")
    pos = 8
    longnames = b""
    members: list[tuple[str, bytes]] = []
    while pos < len(data):
        if pos + 60 > len(data):
            raise EngineAuditError(f"{what}: truncated ar member header")
        header = data[pos : pos + 60]
        pos += 60
        if header[58:60] != b"`\n":
            raise EngineAuditError(f"{what}: invalid ar member header")
        raw_name = header[:16].decode("ascii", "strict").rstrip()
        try:
            size = int(header[48:58].decode("ascii", "strict").strip())
        except (UnicodeDecodeError, ValueError) as exc:
            raise EngineAuditError(f"{what}: invalid ar member size") from exc
        if size < 0 or pos + size > len(data):
            raise EngineAuditError(f"{what}: truncated ar member")
        payload = data[pos : pos + size]
        pos += size
        if pos % 2:
            pos += 1
        if raw_name in ("/", "/SYM64/"):
            continue
        if raw_name == "//":
            longnames = payload
            continue
        if raw_name.startswith("#1/"):
            try:
                name_len = int(raw_name[3:])
            except ValueError as exc:
                raise EngineAuditError(f"{what}: invalid BSD ar long name") from exc
            if name_len > len(payload):
                raise EngineAuditError(f"{what}: truncated BSD ar long name")
            name = payload[:name_len].decode("utf-8", "replace").rstrip("\x00")
            payload = payload[name_len:]
        elif raw_name.startswith("/") and raw_name[1:].isdigit():
            offset = int(raw_name[1:])
            if offset >= len(longnames):
                raise EngineAuditError(f"{what}: invalid ar long name offset {offset}")
            end = longnames.find(b"/\n", offset)
            if end < 0:
                end = len(longnames)
            name = longnames[offset:end].decode("utf-8", "replace")
        else:
            name = raw_name.rstrip("/")
        members.append((name, payload))
    return members


def _parse_header(data: bytes, path: Path, engine: str = DEFAULT_ENGINE) -> dict[str, Any]:
    _, _, version_re, major_re, minor_re = _engine_contract(engine)
    prefix = engine.upper() + "_TTS"
    try:
        text = data.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise EngineAuditError(f"{path}: header is not valid UTF-8: {exc}") from exc
    version_match = version_re.search(text)
    major_match = major_re.search(text)
    minor_match = minor_re.search(text)
    if not version_match and not major_match:
        raise EngineAuditError(
            f"{path}: no {prefix}_ABI_VERSION or {prefix}_ABI_MAJOR macro found"
        )
    abi_version = int(version_match.group(1)) if version_match else None
    if major_match or minor_match:
        if not (major_match and minor_match):
            raise EngineAuditError(
                f"{path}: {prefix}_ABI_MAJOR and {prefix}_ABI_MINOR must appear together"
            )
        major = int(major_match.group(1))
        minor = int(minor_match.group(1))
    else:
        major = int(abi_version)
        minor = 0
    return {
        "sha256": hashlib.sha256(data).hexdigest(),
        "size": len(data),
        "abi_version": abi_version,
        "abi_major": major,
        "abi_minor": minor,
    }


def _locate_staticlib(
    engine_dir: Path, violations: list[str], staticlib_names: tuple[str, ...] = STATICLIB_NAMES
) -> Optional[Path]:
    found = []
    for rel in staticlib_names:
        path = engine_dir / rel
        if path.is_symlink():
            violations.append(f"staticlib path must not be a symlink: {rel}")
            continue
        if path.exists():
            if not path.is_file():
                violations.append(f"staticlib is not a regular file: {rel}")
            else:
                found.append(path)
    if not found:
        violations.append(f"missing {staticlib_names[0]} (expected at top level or under lib/)")
        return None
    if len(found) > 1:
        violations.append(f"ambiguous staticlib: both {staticlib_names[0]} and {staticlib_names[1]} exist")
        return None
    return found[0]


def _scan_engine_dir(
    engine_dir: Path,
    staticlib: Optional[Path],
    violations: list[str],
    header_rel: str = HEADER_REL,
) -> None:
    header = engine_dir / header_rel
    if header.is_symlink() or not header.is_file():
        violations.append(f"missing regular header {header_rel}")
    for root, dirs, files in os.walk(engine_dir, followlinks=False):
        for d in dirs:
            p = Path(root) / d
            if p.is_symlink():
                violations.append(f"symlink directory in engine input: {p.relative_to(engine_dir)}")
        for name in sorted(files):
            p = Path(root) / name
            rel = p.relative_to(engine_dir).as_posix()
            if p.is_symlink():
                violations.append(f"symlink in engine input: {rel}")
                continue
            if name.endswith(".so") or ".so." in name:
                violations.append(f"shared library must not be present in engine input: {rel}")
                continue
            if staticlib is not None and p.resolve() == staticlib.resolve():
                continue
            try:
                with p.open("rb") as fh:
                    magic = fh.read(4)
            except OSError as exc:
                violations.append(f"cannot read engine input {rel}: {exc}")
                continue
            if magic == ELF_MAGIC:
                violations.append(f"unexpected ELF file in engine input: {rel}")


def audit_engine_dir(
    engine_dir: Path,
    arch: str,
    *,
    header_sha256: Optional[str] = None,
    abi_major: Optional[int] = None,
    abi_minor: Optional[int] = None,
    max_glibc: str = "2.31",
    readelf: str = "readelf",
    engine: str = DEFAULT_ENGINE,
) -> dict[str, Any]:
    """Return an audit report; ``report["ok"]`` is False on violations."""
    if arch not in ("amd64", "arm64"):
        raise EngineAuditError(f"unsupported arch {arch!r} (want amd64 or arm64)")
    try:
        version_tuple(max_glibc)
    except ValueError as exc:
        raise EngineAuditError(f"invalid max glibc version {max_glibc!r}") from exc
    engine_dir = Path(engine_dir)
    if engine_dir.is_symlink() or not engine_dir.is_dir():
        raise EngineAuditError(f"engine directory is not a real directory: {engine_dir}")
    violations: list[str] = []
    report: dict[str, Any] = {
        "schema_version": REPORT_SCHEMA_VERSION,
        "engine_dir": str(engine_dir.resolve()),
        "arch": arch,
        "expected": {
            "header_sha256": header_sha256,
            "abi_major": abi_major,
            "abi_minor": abi_minor,
            "max_glibc": max_glibc,
        },
        "header": None,
        "staticlib": None,
        "glibc": {
            "max_allowed": max_glibc,
            "observed_max": None,
            "observed_versions": [],
        },
        "violations": violations,
        "ok": False,
    }
    header_name, staticlib_names, _, _, _ = _engine_contract(engine)
    header_rel = engine_dir / header_name
    if header_rel.is_symlink() or not header_rel.is_file():
        violations.append(f"missing regular header {header_name}")
    else:
        try:
            raw_header = header_rel.read_bytes()
            header_info = _parse_header(raw_header, header_rel, engine)
        except OSError as exc:
            raise EngineAuditError(f"cannot read {header_rel}: {exc}") from exc
        except EngineAuditError as exc:
            violations.append(str(exc))
            header_info = None
        if header_info is not None:
            header_info["path"] = header_name
            report["header"] = header_info
            if header_sha256 and header_info["sha256"] != header_sha256:
                violations.append(
                    f"header sha256 {header_info['sha256']} != pinned {header_sha256}"
                )
            if abi_major is not None and header_info["abi_major"] != abi_major:
                violations.append(
                    f"header ABI major {header_info['abi_major']} != expected {abi_major}"
                )
            if abi_minor is not None and header_info["abi_minor"] != abi_minor:
                violations.append(
                    f"header ABI minor {header_info['abi_minor']} != expected {abi_minor}"
                )
    staticlib = _locate_staticlib(engine_dir, violations, staticlib_names)
    _scan_engine_dir(engine_dir, staticlib, violations, header_name)
    if staticlib is not None:
        try:
            data = staticlib.read_bytes()
        except OSError as exc:
            raise EngineAuditError(f"cannot read {staticlib}: {exc}") from exc
        members = _parse_ar(data, str(staticlib))
        objective_members = [(name, payload) for name, payload in members if name]
        if not objective_members:
            violations.append("staticlib contains no object members")
        machine_want = elf_audit.ARCH_MACHINE[arch][0]
        object_count = 0
        for name, payload in objective_members:
            if not name.endswith(".o"):
                violations.append(f"unexpected non-object archive member {name!r}")
                continue
            if len(payload) < 64 or payload[:4] != ELF_MAGIC:
                violations.append(f"archive member {name!r} is not an ELF object")
                continue
            ei_class = payload[4]
            ei_data = payload[5]
            e_type, e_machine = struct.unpack_from("<HH", payload, 16)
            if ei_class != 2 or ei_data != 1:
                violations.append(f"archive member {name!r} is not ELF64 little-endian")
            if e_type != ET_REL:
                violations.append(f"archive member {name!r} is not a relocatable object (type {e_type})")
            if e_machine != machine_want:
                violations.append(
                    f"archive member {name!r} machine {e_machine} does not match {arch} ({machine_want})"
                )
            object_count += 1
        report["staticlib"] = {
            "path": staticlib.relative_to(engine_dir).as_posix(),
            "sha256": hashlib.sha256(data).hexdigest(),
            "size": len(data),
            "object_count": object_count,
        }
        observed_versions: set[str] = set()
        observed_max: Optional[str] = None
        try:
            proc = subprocess.run(
                [readelf, "--version-info", "--wide", str(staticlib)],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                errors="replace",
                timeout=120,
                check=False,
            )
            if proc.returncode != 0:
                violations.append(f"readelf --version-info failed: {proc.stderr.strip() or 'no output'}")
            else:
                parsed = elf_audit.parse_version_info(proc.stdout)
                observed_versions.update(parsed["glibc"])
                observed_max = parsed["glibc_max"]
        except OSError as exc:
            raise EngineAuditError(f"cannot run readelf ({readelf}): {exc}") from exc
        # Also catch literal version strings embedded in object metadata.
        for version_bytes in GLIBC_SCAN_RE.findall(data):
            observed_versions.add(version_bytes.decode("ascii"))
        if observed_versions:
            observed_max = max(observed_versions, key=version_tuple)
            if version_tuple(observed_max) > version_tuple(max_glibc):
                violations.append(
                    f"staticlib requires GLIBC_{observed_max} > allowed {max_glibc}"
                )
        report["glibc"] = {
            "max_allowed": max_glibc,
            "observed_max": observed_max,
            "observed_versions": sorted(observed_versions, key=version_tuple),
        }
    report["ok"] = not violations
    return report


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--engine", default=DEFAULT_ENGINE, help="engine name (default: granit)")
    p.add_argument("--engine-dir", required=True, help="normalized engine input directory")
    p.add_argument("--arch", required=True, choices=["amd64", "arm64"], help="target architecture")
    p.add_argument("--header-sha256", default=None, help="expected include/granit_tts.h SHA-256")
    p.add_argument("--abi-major", type=int, default=None, help="expected C ABI major version")
    p.add_argument("--abi-minor", type=int, default=None, help="expected C ABI minor version")
    p.add_argument("--max-glibc", default="2.31", help="maximum allowed GLIBC symbol version (default: 2.31)")
    p.add_argument("--readelf", default="readelf", help="readelf binary (default: PATH readelf)")
    p.add_argument("--json-out", default=None, help="optional JSON report output path")
    p.add_argument("--quiet", action="store_true", help="suppress the JSON report on stdout")
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        report = audit_engine_dir(
            Path(args.engine_dir),
            args.arch,
            header_sha256=args.header_sha256,
            abi_major=args.abi_major,
            abi_minor=args.abi_minor,
            max_glibc=args.max_glibc,
            readelf=args.readelf,
            engine=args.engine,
        )
    except EngineAuditError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    if args.json_out:
        out = Path(args.json_out)
        out.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp = tempfile.mkstemp(prefix=".engine-audit-", dir=str(out.parent))
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                json.dump(report, fh, indent=2, sort_keys=True, ensure_ascii=False)
                fh.write("\n")
            os.chmod(tmp, 0o644)
            os.replace(tmp, out)
        except Exception:
            try:
                os.unlink(tmp)
            except OSError:
                pass
            raise
    if not args.quiet:
        print(json.dumps(report, indent=2, sort_keys=True, ensure_ascii=False))
    if not report["ok"]:
        for violation in report["violations"]:
            print(f"engine audit: {violation}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
