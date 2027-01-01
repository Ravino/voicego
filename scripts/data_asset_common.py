#!/usr/bin/env python3
"""Shared deterministic data-asset packaging helpers (ADR-0019 Phase 2).

Used by the current data and voice asset builders (for example
``build_espeak_ng_data_asset.py``, ``build_newfon_data_asset.py`` and the
external voice-pack verifiers).
Only the Python standard library is used.  The helpers enforce the same safe
layout rules as the Go asset extractor: regular files/dirs only, canonical
relative POSIX paths, bounded counts/sizes, no symlinks/special files, no
native libraries, deterministic sorted USTAR tarballs with fixed metadata and
gzip headers without name/mtime.
"""
from __future__ import annotations

import gzip
import hashlib
import json
import os
import re
import stat
import tarfile
import tempfile
from dataclasses import dataclass
from pathlib import Path

import vg_tmp  # noqa: E402

vg_tmp.configure()
from typing import Callable, Iterable, Optional

# Mirror internal/pluginmgr/archive limits and asset extractor limits.
MAX_FILES = 4096
MAX_DIRS = 4096
MAX_FILE = 2 << 30
MAX_TOTAL = 2 << 30
MAX_ARCHIVE = 2 << 30
MAX_PATH_LENGTH = 1024
MAX_PATH_COMPONENT = 255

FIXED_MTIME = 0
FILE_MODE = 0o644
DIR_MODE = 0o755

SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$")
NATIVE_LIB_RE = re.compile(r"\.so(?:\.\d+)*$")


class DataAssetError(Exception):
    """Invalid source layout, unsafe input or packaging failure."""


def fail(message: str) -> None:
    raise DataAssetError(message)


def validate_asset_version(value: str) -> str:
    if not isinstance(value, str) or not SEMVER_RE.match(value):
        fail(f"asset version {value!r} is not a valid semver triple")
    return value


def validate_relpath(name: str, *, is_dir: bool = False) -> str:
    """Validate a canonical relative POSIX path (mirrors archive.ValidatePath)."""
    if not isinstance(name, str) or not name:
        fail("empty member path")
    if len(name.encode("utf-8")) > MAX_PATH_LENGTH:
        fail(f"member path too long ({len(name.encode('utf-8'))} bytes): {name!r}")
    if "\\" in name or "\x00" in name:
        fail(f"member path contains forbidden characters: {name!r}")
    if name.startswith("/") or os.path.isabs(name):
        fail(f"absolute member path: {name!r}")
    parts = name.split("/")
    for comp in parts:
        if comp in ("", ".", ".."):
            fail(f"unsafe member path component in {name!r}")
        if len(comp.encode("utf-8")) > MAX_PATH_COMPONENT:
            fail(f"member path component too long in {name!r}")
    if not is_dir and name.endswith("/"):
        fail(f"file member path ends with slash: {name!r}")
    return name


@dataclass(frozen=True)
class PayloadEntry:
    rel: str
    kind: str  # "file" | "dir"
    path: Path
    size: int


def _reject_native_file(path: Path) -> None:
    name = path.name
    if NATIVE_LIB_RE.search(name):
        fail(f"native library is not allowed in a data asset: {path.name!r}")
    try:
        with path.open("rb") as fh:
            magic = fh.read(4)
    except OSError as exc:
        fail(f"cannot read payload file {path}: {exc}")
    if magic == b"\x7fELF":
        fail(f"ELF/native binary is not allowed in a data asset: {path.name!r}")


def collect_payload(
    src_dir: Path,
    *,
    reject_native: bool = True,
    max_files: int = MAX_FILES,
    max_total: int = MAX_TOTAL,
    max_file: int = MAX_FILE,
) -> list[PayloadEntry]:
    """Inventory one payload tree, rejecting unsafe entries and native libs."""
    root = Path(src_dir)
    try:
        st = os.lstat(root)
    except OSError as exc:
        fail(f"cannot stat payload directory {root}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        fail(f"payload path {root} is not a real directory")

    entries: list[PayloadEntry] = []
    files = 0
    dirs = 0
    total = 0

    def walk(dir_path: Path, rel_dir: str) -> None:
        nonlocal files, dirs, total
        try:
            children = sorted(os.scandir(dir_path), key=lambda e: e.name)
        except OSError as exc:
            fail(f"cannot scan payload directory {dir_path}: {exc}")
        for child in children:
            rel = child.name if not rel_dir else f"{rel_dir}/{child.name}"
            validate_relpath(rel, is_dir=True)
            try:
                lst = child.stat(follow_symlinks=False)
            except OSError as exc:
                fail(f"cannot stat payload entry {child.path}: {exc}")
            mode = lst.st_mode
            if stat.S_ISLNK(mode):
                fail(f"payload contains a symlink: {rel}")
            if stat.S_ISDIR(mode):
                dirs += 1
                if dirs > MAX_DIRS:
                    fail(f"payload has more than {MAX_DIRS} directories")
                entries.append(PayloadEntry(rel=rel, kind="dir", path=Path(child.path), size=0))
                walk(Path(child.path), rel)
                continue
            if not stat.S_ISREG(mode):
                fail(f"payload contains a non-regular file: {rel}")
            files += 1
            if files > max_files:
                fail(f"payload has more than {max_files} files")
            size = lst.st_size
            if size > max_file:
                fail(f"payload file {rel} is too large ({size} bytes > {max_file})")
            total += size
            if total > max_total:
                fail(f"payload extracted size exceeds limit ({total} > {max_total} bytes)")
            if reject_native:
                _reject_native_file(Path(child.path))
            entries.append(PayloadEntry(rel=rel, kind="file", path=Path(child.path), size=size))

    walk(root, "")
    entries.sort(key=lambda e: e.rel)
    return entries


def payload_summary(entries: Iterable[PayloadEntry]) -> tuple[int, int]:
    files = 0
    total = 0
    for entry in entries:
        if entry.kind == "file":
            files += 1
            total += entry.size
    return files, total


def payload_digest(payloads: dict[str, list[PayloadEntry]]) -> str:
    """Deterministic digest over selected payloads (logical root + contents)."""
    hasher = hashlib.sha256()
    hasher.update(b"voicego-data-asset-source-v1\0")
    for logical_root in sorted(payloads):
        hasher.update(logical_root.encode("utf-8"))
        hasher.update(b"\0")
        for entry in sorted(payloads[logical_root], key=lambda e: e.rel):
            if entry.kind != "file":
                continue
            hasher.update(entry.rel.encode("utf-8"))
            hasher.update(b"\0")
            hasher.update(str(entry.size).encode("ascii"))
            hasher.update(b"\0")
            fhash = hashlib.sha256()
            try:
                with entry.path.open("rb") as fh:
                    while True:
                        chunk = fh.read(1 << 20)
                        if not chunk:
                            break
                        fhash.update(chunk)
            except OSError as exc:
                fail(f"cannot read payload file {entry.path}: {exc}")
            hasher.update(fhash.digest())
        hasher.update(b"\1")
    return hasher.hexdigest()


def sha256_file(path: Path) -> str:
    hasher = hashlib.sha256()
    try:
        with Path(path).open("rb") as fh:
            while True:
                chunk = fh.read(1 << 20)
                if not chunk:
                    break
                hasher.update(chunk)
    except OSError as exc:
        fail(f"cannot read {path}: {exc}")
    return hasher.hexdigest()


def write_deterministic_tar_gz(
    archive_path: Path,
    entries: list[PayloadEntry],
    *,
    compresslevel: int = 9,
) -> tuple[str, int]:
    """Write a deterministic USTAR tar.gz and return (sha256, byte size).

    Metadata is fixed: sorted members, mtime 0, uid/gid 0, empty owner names,
    0644 files / 0755 dirs, gzip mtime 0 and no stored filename.
    """
    ordered = sorted(entries, key=lambda e: e.rel)
    seen: set[str] = set()
    out = Path(archive_path)
    try:
        out.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        fail(f"cannot create output directory {out.parent}: {exc}")
    fd, tmp_name = tempfile.mkstemp(prefix=f".{out.name}.", suffix=".tmp", dir=str(out.parent))
    tmp_path = Path(tmp_name)
    try:
        with os.fdopen(fd, "wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=FIXED_MTIME, compresslevel=compresslevel) as gz:
                with tarfile.open(fileobj=gz, mode="w|", format=tarfile.USTAR_FORMAT) as tar:
                    for entry in ordered:
                        if entry.rel in seen:
                            fail(f"duplicate tar member {entry.rel!r}")
                        seen.add(entry.rel)
                        if entry.kind == "dir":
                            ti = tarfile.TarInfo(entry.rel)
                            ti.type = tarfile.DIRTYPE
                            ti.mode = DIR_MODE
                            ti.size = 0
                            ti.mtime = FIXED_MTIME
                            ti.uid = ti.gid = 0
                            ti.uname = ti.gname = ""
                            tar.addfile(ti)
                            continue
                        if entry.kind != "file":
                            fail(f"unsupported payload entry kind {entry.kind!r}")
                        ti = tarfile.TarInfo(entry.rel)
                        ti.type = tarfile.REGTYPE
                        ti.mode = FILE_MODE
                        ti.size = entry.size
                        ti.mtime = FIXED_MTIME
                        ti.uid = ti.gid = 0
                        ti.uname = ti.gname = ""
                        try:
                            with entry.path.open("rb") as src:
                                tar.addfile(ti, fileobj=src)
                        except OSError as exc:
                            fail(f"cannot read payload file {entry.path}: {exc}")
        os.chmod(tmp_path, FILE_MODE)
        digest = sha256_file(tmp_path)
        size = tmp_path.stat().st_size
        os.replace(tmp_path, out)
        return digest, size
    except Exception:
        try:
            tmp_path.unlink()
        except OSError:
            pass
        raise


def _normalize_member_name(raw: str, *, is_dir: bool) -> Optional[str]:
    name = raw
    while name.startswith("./"):
        name = name[2:]
    if is_dir:
        name = name.rstrip("/")
    if name in ("", "."):
        return None
    return name


def extract_input_archive(archive_path: Path, dest_dir: Path) -> Path:
    """Safely extract a tar/tar.gz/tar.bz2/xz input archive into dest_dir."""
    src = Path(archive_path)
    try:
        st = os.lstat(src)
    except OSError as exc:
        fail(f"cannot stat input archive {src}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"input archive {src} is not a regular file")
    if st.st_size > MAX_ARCHIVE:
        fail(f"input archive {src} exceeds compressed size limit {MAX_ARCHIVE} bytes")
    dest = Path(dest_dir)
    dest.mkdir(parents=True, exist_ok=True)

    files = 0
    dirs = 0
    total = 0
    seen: dict[str, str] = {}
    try:
        tf = tarfile.open(src, mode="r:*")
    except (tarfile.TarError, OSError) as exc:
        fail(f"cannot open input archive {src}: {exc}")
    with tf:
        try:
            members = tf
            for member in members:
                name = _normalize_member_name(member.name, is_dir=member.isdir())
                if name is None:
                    if member.isdir():
                        continue
                    fail(f"input archive has an empty member name")
                validate_relpath(name, is_dir=member.isdir())
                if name in seen:
                    fail(f"input archive has duplicate entry {name!r}")
                if member.isdir():
                    if member.size != 0:
                        fail(f"input archive directory {name!r} has non-zero size")
                    dirs += 1
                    if dirs > MAX_DIRS:
                        fail(f"input archive has more than {MAX_DIRS} directories")
                    seen[name] = "dir"
                    target = dest.joinpath(*name.split("/"))
                    try:
                        target.mkdir(parents=True, exist_ok=True)
                    except OSError as exc:
                        fail(f"cannot create directory {name!r}: {exc}")
                    continue
                if not (member.isreg() or member.type == tarfile.REGTYPE):
                    fail(f"input archive contains unsupported member type {member.type!r}: {name!r}")
                files += 1
                if files > MAX_FILES:
                    fail(f"input archive has more than {MAX_FILES} files")
                size = member.size
                if size < 0 or size > MAX_FILE:
                    fail(f"input archive file {name!r} exceeds per-file limit")
                total += size
                if total > MAX_TOTAL:
                    fail(f"input archive extracted size exceeds limit {MAX_TOTAL} bytes")
                parent_rel = name.rsplit("/", 1)[0] if "/" in name else ""
                if parent_rel:
                    parent = dest.joinpath(*parent_rel.split("/"))
                    try:
                        parent.mkdir(parents=True, exist_ok=True)
                    except OSError as exc:
                        fail(f"cannot create directory {parent_rel!r}: {exc}")
                    # A parent must not have been a file member.
                    parts = parent_rel.split("/")
                    for i in range(1, len(parts) + 1):
                        prefix = "/".join(parts[:i])
                        if seen.get(prefix) == "file":
                            fail(f"input archive path {prefix!r} is both a file and a directory")
                seen[name] = "file"
                target = dest.joinpath(*name.split("/"))
                try:
                    extracted = tf.extractfile(member)
                    if extracted is None:
                        fail(f"input archive member {name!r} has no data")
                    with extracted, target.open("xb") as out_fh:
                        remaining = size
                        while remaining:
                            chunk = extracted.read(min(1 << 20, remaining))
                            if not chunk:
                                fail(f"input archive member {name!r} is truncated")
                            out_fh.write(chunk)
                            remaining -= len(chunk)
                except FileExistsError:
                    fail(f"input archive path {name!r} collides with an existing directory/file")
                except OSError as exc:
                    fail(f"cannot extract input archive member {name!r}: {exc}")
        except tarfile.TarError as exc:
            fail(f"cannot read input archive {src}: {exc}")
    return dest


def find_candidate_dirs(
    root: Path,
    predicate: Callable[[Path], bool],
    *,
    max_depth: int = 4,
) -> list[Path]:
    """Find candidate data roots at or under root, without following symlinks."""
    matches: list[Path] = []
    stack: list[tuple[Path, int]] = [(Path(root), 0)]
    while stack:
        current, depth = stack.pop()
        try:
            lst = os.lstat(current)
        except OSError as exc:
            fail(f"cannot stat {current}: {exc}")
        if stat.S_ISLNK(lst.st_mode) or not stat.S_ISDIR(lst.st_mode):
            continue
        if predicate(current):
            matches.append(current)
            continue
        if depth >= max_depth:
            continue
        try:
            children = sorted(os.scandir(current), key=lambda e: e.name)
        except OSError as exc:
            fail(f"cannot scan {current}: {exc}")
        for child in reversed(children):
            try:
                cst = child.stat(follow_symlinks=False)
            except OSError as exc:
                fail(f"cannot stat {child.path}: {exc}")
            if stat.S_ISDIR(cst.st_mode) and not stat.S_ISLNK(cst.st_mode):
                stack.append((Path(child.path), depth + 1))
    matches.sort(key=lambda p: (len(p.parts), str(p)))
    return matches


def resolve_input_root(input_path: Path, predicate: Callable[[Path], bool], *, scratch_parent: Path | None = None) -> tuple[Path, Path | None]:
    """Resolve an input directory or archive to one candidate data root.

    Returns (data_root, temp_extract_dir_or_None).  The caller owns cleanup of
    the temporary directory when returned.
    """
    src = Path(input_path)
    try:
        lst = os.lstat(src)
    except OSError as exc:
        fail(f"cannot stat input {src}: {exc}")
    temp_dir: Path | None = None
    if stat.S_ISDIR(lst.st_mode):
        search_root = src
    elif stat.S_ISREG(lst.st_mode):
        temp_dir = Path(tempfile.mkdtemp(prefix="voicego-data-input-", dir=str(scratch_parent) if scratch_parent else None))
        try:
            search_root = extract_input_archive(src, temp_dir)
        except Exception:
            _rmtree(temp_dir)
            raise
    else:
        fail(f"input {src} must be a directory or a regular tar archive")
    try:
        candidates = find_candidate_dirs(search_root, predicate)
        if not candidates:
            fail(f"input {src} does not contain the expected data layout")
        if len(candidates) > 1:
            rel = ", ".join(str(c.relative_to(search_root)) if c != search_root else "." for c in candidates[:4])
            fail(f"input {src} contains multiple candidate data roots: {rel}")
        return candidates[0], temp_dir
    except Exception:
        if temp_dir is not None:
            _rmtree(temp_dir)
        raise


def _rmtree(path: Path) -> None:
    import shutil

    shutil.rmtree(path, ignore_errors=True)


def parse_info_file(path: Path) -> dict[str, str]:
    """Parse a key=value info file with no duplicate keys."""
    p = Path(path)
    try:
        lst = os.lstat(p)
        if stat.S_ISLNK(lst.st_mode) or not stat.S_ISREG(lst.st_mode):
            fail(f"info file {p} is not a regular file")
        raw = p.read_bytes()
    except OSError as exc:
        fail(f"cannot read info file {p}: {exc}")
    if b"\x00" in raw:
        fail(f"info file {p} contains a NUL byte")
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        fail(f"info file {p} is not valid UTF-8: {exc}")
    values: dict[str, str] = {}
    for lineno, line in enumerate(text.splitlines(), 1):
        if not line.strip():
            continue
        if "=" not in line:
            fail(f"info file {p}:{lineno}: expected key=value")
        key, value = line.split("=", 1)
        key = key.strip()
        value = value.strip()
        if not key:
            fail(f"info file {p}:{lineno}: empty key")
        if key in values:
            fail(f"info file {p}:{lineno}: duplicate key {key!r}")
        values[key] = value
    return values


def parse_int_field(info: dict[str, str], key: str, path: Path) -> int:
    if key not in info:
        fail(f"info file {path}: missing {key!r}")
    raw = info[key]
    if not re.fullmatch(r"-?[0-9]+", raw):
        fail(f"info file {path}: {key!r} must be an integer, got {raw!r}")
    return int(raw)


def write_manifest(path: Path, doc: dict) -> None:
    out = Path(path)
    try:
        out.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        fail(f"cannot create manifest directory {out.parent}: {exc}")
    payload = (json.dumps(doc, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")
    fd, tmp_name = tempfile.mkstemp(prefix=f".{out.name}.", suffix=".tmp", dir=str(out.parent))
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(payload)
        os.chmod(tmp, FILE_MODE)
        os.replace(tmp, out)
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def load_license_map(path: Path | None) -> dict[str, dict[str, str]]:
    """Load optional per-asset license overrides keyed by asset id."""
    if path is None:
        return {}
    p = Path(path)
    try:
        raw = p.read_text(encoding="utf-8")
        doc = json.loads(raw)
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"cannot read license map {p}: {exc}")
    if not isinstance(doc, dict):
        fail(f"license map {p} must be a JSON object keyed by asset id")
    out: dict[str, dict[str, str]] = {}
    for asset_id, value in doc.items():
        if not isinstance(asset_id, str) or not isinstance(value, dict):
            fail(f"license map {p}: entry {asset_id!r} must be an object")
        allowed = {"license", "license_url", "license_class"}
        unknown = set(value) - allowed
        if unknown:
            fail(f"license map {p}: entry {asset_id!r} has unknown keys {sorted(unknown)}")
        cleaned: dict[str, str] = {}
        for key in allowed:
            if key in value:
                if not isinstance(value[key], str) or not value[key].strip():
                    fail(f"license map {p}: {asset_id}.{key} must be a non-empty string")
                cleaned[key] = value[key]
        if "license_class" in cleaned and cleaned["license_class"] not in ("free", "nonfree", "unknown"):
            fail(f"license map {p}: {asset_id}.license_class must be free, nonfree or unknown")
        out[asset_id] = cleaned
    return out


def default_license() -> dict[str, str]:
    return {"license": "unknown", "license_class": "unknown"}


def apply_license(
    base: dict[str, str],
    overrides: dict[str, dict[str, str]],
    asset_id: str,
    default_url: str,
) -> dict[str, str]:
    merged = dict(base)
    merged.update(overrides.get(asset_id, {}))
    merged.setdefault("license_url", default_url)
    merged.setdefault("license", "unknown")
    merged.setdefault("license_class", "unknown")
    if bool(merged.get("license", "").strip()) and merged.get("license") != "unknown" and merged.get("license_class") == "unknown":
        # Leave classification to the metadata table; do not invent a class.
        pass
    return {
        "license": merged["license"],
        "license_class": merged["license_class"],
        "license_url": merged["license_url"],
    }
