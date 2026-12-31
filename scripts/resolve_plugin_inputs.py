#!/usr/bin/env python3
"""Resolve pinned lock ``inputs`` into safe recipe source trees.

The resolver is shared by build and sign/publish jobs.  It reads the lock,
requires every input to be pinned (no ``needs_pin``), downloads each archive
into a content-addressed cache, verifies its SHA-256 and size, extracts it
with traversal/device/hardlink rejection, accepts only in-tree relative
symlinks (the pinned eSpeak NG source archive contains one), and assembles
the per-engine input tree used by the data recipes or native source builds.

Examples::

    python3 scripts/resolve_plugin_inputs.py data \
        --lock plugins/upstreams.lock.json --engine rhvoice \
        --out build/data-inputs/rhvoice --cache-dir build/pins/cache

    python3 scripts/resolve_plugin_inputs.py native \
        --lock plugins/upstreams.lock.json --engine rhvoice \
        --out build/native-inputs/rhvoice --cache-dir build/pins/cache

The command fails closed on any missing, unpinned, tampered or unsafe input.
It writes ``resolution.json`` only when ``--metadata-out`` is supplied and
prints the same deterministic JSON summary on stdout.  Pure Python 3 stdlib.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import posixpath
import shutil
import stat
import sys
import tarfile
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Callable, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_upstreams as pu  # noqa: E402
import engine_staticlib_audit as esa  # noqa: E402

import vg_tmp  # noqa: E402

vg_tmp.configure()

REPO_ROOT = SCRIPT_DIR.parent
DEFAULT_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
DEFAULT_CACHE = REPO_ROOT / "build" / "pins" / "cache"
USER_AGENT = "voicego-resolve-plugin-inputs"
HTTP_TIMEOUT = 120.0
MAX_ARCHIVE_BYTES = 2 * 1024 * 1024 * 1024
MAX_EXTRACT_BYTES = 4 * 1024 * 1024 * 1024
MAX_FILES = 200_000
MAX_FILE_BYTES = 1024 * 1024 * 1024

DATA_ENGINES = {
    "rhvoice": "rhvoice-data",
    "espeak": "espeak-data",
    "espeak-ng": "espeak-ng-data",
    "newfon": "newfon-rulex-data",
}
NATIVE_ENGINES = {
    "rhvoice": "rhvoice-source",
    "espeak": "espeak-native-source",
    "espeak-ng": "espeak-ng-data",
    "piper-streaming": "piper-streaming-source",
}

# External engine release contracts consumed by the engine resolver.  Only
# files declared here are staged into the normalized engine input directory;
# upstream CLI executables, shared libraries and docs are validated for archive
# safety but never copied.
ENGINE_CONTRACTS: dict[str, dict[str, Any]] = {
    "granit": {
        "header": "include/granit_tts.h",
        "staticlib_candidates": ("libgranit_tts.a", "lib/libgranit_tts.a"),
        "staticlib_out": "libgranit_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".tsv",),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
    },
    "lumen": {
        "header": "include/lumen_tts.h",
        "staticlib_candidates": ("liblumen_tts.a", "lib/liblumen_tts.a"),
        "staticlib_out": "liblumen_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".dict",),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
    },
    "vesper": {
        "header": "include/vesper_tts.h",
        "staticlib_candidates": ("libvesper_tts.a", "lib/libvesper_tts.a"),
        "staticlib_out": "libvesper_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".dict", ".tsv"),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
    },
    "zarya": {
        "header": "include/zarya_tts.h",
        "staticlib_candidates": ("libzarya_tts.a", "lib/libzarya_tts.a"),
        "staticlib_out": "libzarya_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".tsv",),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
    },
    "largo": {
        "header": "include/largo_tts.h",
        "staticlib_candidates": ("liblargo_tts.a", "lib/liblargo_tts.a"),
        "staticlib_out": "liblargo_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".tsv",),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
    },
    "kadet": {
        "header": "include/kadet_tts.h",
        "staticlib_candidates": ("libkadet_tts.a", "lib/libkadet_tts.a"),
        "staticlib_out": "libkadet_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".txt",),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
    },
    "newfon": {
        "header": "include/newfon_tts.h",
        "staticlib_candidates": ("libnewfon_tts.a", "lib/libnewfon_tts.a"),
        "staticlib_out": "libnewfon_tts.a",
        "dicts_prefix": "dicts/",
        "dicts_suffix": (".tsv",),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
        "licenses_prefix": "licenses/",
        "licenses_suffix": (".txt",),
    },
    "tremola": {
        "header": "include/tremola_tts.h",
        "staticlib_candidates": ("libtremola_tts.a", "lib/libtremola_tts.a"),
        "staticlib_out": "libtremola_tts.a",
        "dicts_prefix": "",
        "dicts_suffix": (),
        "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
        "extra_prefixes": (
            ("configs/", (".json",)),
            ("docs/", (".md",)),
        ),
    },
}
ENGINE_MAX_FILES = 64
ENGINE_MAX_MEMBER_BYTES = 256 * 1024 * 1024
ENGINE_MAX_TOTAL_BYTES = 512 * 1024 * 1024

DownloadFn = Callable[[str, Path], None]


class ResolveError(RuntimeError):
    """The lock inputs cannot be resolved safely."""


def _fail(message: str) -> None:
    raise ResolveError(message)


def _is_symlink(path: Path) -> bool:
    try:
        return stat.S_ISLNK(os.lstat(path).st_mode)
    except OSError:
        return False


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    try:
        with Path(path).open("rb") as fh:
            for chunk in iter(lambda: fh.read(1 << 20), b""):
                digest.update(chunk)
    except OSError as exc:
        _fail(f"cannot read {path}: {exc}")
    return digest.hexdigest()


def _verify_file(path: Path, sha256: str, size: int, what: str) -> None:
    try:
        st = os.lstat(path)
    except OSError as exc:
        _fail(f"{what}: cannot stat cached archive {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        _fail(f"{what}: cached archive is not a regular file: {path}")
    if st.st_size != size:
        _fail(
            f"{what}: size mismatch for {path}: expected {size}, got {st.st_size}"
        )
    actual = sha256_file(path)
    if actual != sha256:
        _fail(
            f"{what}: sha256 mismatch for {path}: expected {sha256}, got {actual}"
        )


def _urlopen_download(url: str, dest: Path, *, timeout: float = HTTP_TIMEOUT) -> None:
    request = urllib.request.Request(
        url, headers={"User-Agent": USER_AGENT}, method="GET"
    )
    try:
        with urllib.request.urlopen(request, timeout=timeout) as response:
            final_url = response.geturl()
            if urllib.parse.urlparse(final_url).scheme != "https":
                _fail(f"download redirected to a non-https URL: {final_url}")
            with dest.open("wb") as out:
                while True:
                    chunk = response.read(1 << 20)
                    if not chunk:
                        break
                    out.write(chunk)
    except ResolveError:
        raise
    except urllib.error.HTTPError as exc:
        _fail(f"HTTP {exc.code} while downloading {url}")
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        reason = getattr(exc, "reason", exc)
        _fail(f"download failed for {url}: {reason}")


def fetch_verified(
    *,
    url: str,
    sha256: str,
    size: int,
    cache_dir: Path,
    what: str,
    download_fn: Optional[DownloadFn] = None,
    no_network: bool = False,
) -> Path:
    """Return a verified cached archive path for ``url``.

    Cache files are content-addressed by SHA-256.  An existing cache entry is
    always re-verified; a mismatch fails closed rather than overwriting a
    suspicious file.  Downloads are written to a temporary file, checked for
    exact size and digest, then atomically renamed into the cache.
    """
    cache = Path(cache_dir)
    try:
        cache.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        _fail(f"cannot create cache directory {cache}: {exc}")
    if _is_symlink(cache) or not cache.is_dir():
        _fail(f"cache path is not a real directory: {cache}")
    dest = cache / sha256
    if dest.exists() or _is_symlink(dest):
        _verify_file(dest, sha256, size, what)
        return dest
    if no_network:
        _fail(f"{what}: archive {sha256} not present in cache {cache}")
    fetcher = download_fn if download_fn is not None else _urlopen_download
    fd, tmp_name = tempfile.mkstemp(prefix=".download-", dir=str(cache))
    os.close(fd)
    tmp_path = Path(tmp_name)
    try:
        fetcher(url, tmp_path)
        st = os.lstat(tmp_path)
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
            _fail(f"{what}: downloader did not produce a regular file")
        if st.st_size > MAX_ARCHIVE_BYTES:
            _fail(f"{what}: downloaded archive exceeds maximum size")
        _verify_file(tmp_path, sha256, size, what)
        os.chmod(tmp_path, 0o644)
        # Do not overwrite an unexpected existing cache entry.
        if dest.exists() or _is_symlink(dest):
            _verify_file(dest, sha256, size, what)
            tmp_path.unlink()
        else:
            os.replace(tmp_path, dest)
        return dest
    except Exception:
        try:
            tmp_path.unlink()
        except OSError:
            pass
        raise


def _internal_relpath(name: str, what: str) -> str:
    if not isinstance(name, str) or not name:
        _fail(f"{what}: empty archive member name")
    if "\x00" in name or "\\" in name:
        _fail(f"{what}: unsafe archive member name {name!r}")
    if name.startswith("/"):
        _fail(f"{what}: absolute archive member name {name!r}")
    parts = name.split("/")
    for part in parts:
        if part in ("", ".", ".."):
            _fail(f"{what}: unsafe archive member path {name!r}")
    return name


def _normalize_member(name: str) -> Optional[str]:
    if "\x00" in name or "\\" in name:
        _fail(f"unsafe archive member name {name!r}")
    out = name
    while out.startswith("./"):
        out = out[2:]
    out = out.rstrip("/") if out.endswith("/") else out
    if out in ("", "."):
        return None
    return out


def _check_target(target: str, what: str) -> str:
    if not isinstance(target, str) or not target:
        _fail(f"{what}: empty target")
    if target.startswith("/") or "\\" in target or "\x00" in target:
        _fail(f"{what}: unsafe target {target!r}")
    parts = target.split("/")
    if any(part in ("", ".", "..") for part in parts):
        _fail(f"{what}: unsafe target {target!r}")
    return target


def _ensure_real_dir(path: Path, what: str) -> None:
    if path.exists() or _is_symlink(path):
        if _is_symlink(path) or not path.is_dir():
            _fail(f"{what}: not a real directory: {path}")
        return
    try:
        path.mkdir(parents=True)
    except OSError as exc:
        _fail(f"{what}: cannot create directory {path}: {exc}")


def _ensure_target_bases(root: Path, target: str, what: str) -> Path:
    _ensure_real_dir(root, what)
    current = root
    for part in target.split("/"):
        if _is_symlink(current):
            _fail(f"{what}: target path traverses a symlink: {current}")
        current = current / part
        if current.exists() or _is_symlink(current):
            if _is_symlink(current) or not current.is_dir():
                _fail(f"{what}: target component is not a real directory: {current}")
        else:
            try:
                current.mkdir()
            except OSError as exc:
                _fail(f"{what}: cannot create target directory {current}: {exc}")
    return current


def _archive_members(path: Path, what: str) -> list[tarfile.TarInfo]:
    try:
        st = os.lstat(path)
    except OSError as exc:
        _fail(f"{what}: cannot stat archive {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        _fail(f"{what}: archive is not a regular file: {path}")
    if st.st_size > MAX_ARCHIVE_BYTES:
        _fail(f"{what}: archive exceeds maximum size")
    try:
        with tarfile.open(path, "r:*") as tf:
            members = tf.getmembers()
    except (tarfile.TarError, OSError) as exc:
        _fail(f"{what}: cannot open tar archive {path}: {exc}")
    return members


def _symlink_target_ok(name: str, linkname: str) -> bool:
    """Allow only relative symlinks whose target stays inside the archive tree."""
    if not isinstance(linkname, str) or not linkname or linkname.startswith("/"):
        return False
    if "\x00" in linkname or "\\" in linkname:
        return False
    norm_name = _normalize_member(name)
    if norm_name is None:
        return False
    parent = norm_name.rsplit("/", 1)[0] if "/" in norm_name else ""
    target = posixpath.normpath(posixpath.join(parent, linkname))
    if target in ("", ".", "..") or target.startswith("../") or target.startswith("/"):
        return False
    return True


def _extract_tar(
    archive: Path,
    dest: Path,
    *,
    what: str,
    strip_single_root: bool = True,
    prefix_filter: Optional[str] = None,
) -> int:
    """Extract a tar safely into ``dest``; return number of files written."""
    members: list[tuple[tarfile.TarInfo, str]] = []
    names: list[str] = []
    for member in _archive_members(archive, what):
        if member.islnk() or (member.issym() and not _symlink_target_ok(member.name, member.linkname)):
            _fail(f"{what}: archive contains an unsafe link member {member.name!r}")
        if not (member.isdir() or member.isreg() or member.issym()):
            _fail(
                f"{what}: archive contains unsupported member type {member.type!r}: {member.name!r}"
            )
        name = _normalize_member(member.name)
        if name is None:
            if member.isdir():
                continue
            _fail(f"{what}: archive has an empty member name")
        _internal_relpath(name, what)
        if member.isdir() and member.size != 0:
            _fail(f"{what}: archive directory {name!r} has non-zero size")
        if member.issym() and member.size != 0:
            _fail(f"{what}: archive symlink {name!r} has non-zero size")
        members.append((member, name))
        names.append(name)

    strip_root: Optional[str] = None
    if strip_single_root and members:
        first = names[0].split("/", 1)[0]
        if all(name == first or name.startswith(first + "/") for name in names):
            if any(name == first and not member.isdir() for member, name in members):
                pass
            else:
                strip_root = first

    seen: set[str] = set()
    files = 0
    total = 0
    dest = Path(dest)
    _ensure_real_dir(dest, what)
    try:
        with tarfile.open(archive, "r:*") as tf:
            tf_members = tf.getmembers()
            if len(tf_members) != len(members):
                _fail(f"{what}: archive membership changed while reading")
            for index, (member, name) in enumerate(members):
                raw = tf_members[index]
                rel = name
                if prefix_filter is not None:
                    if rel == prefix_filter:
                        continue
                    if not rel.startswith(prefix_filter + "/"):
                        continue
                    rel = rel[len(prefix_filter) + 1 :]
                if strip_root is not None:
                    if rel == strip_root:
                        continue
                    if not rel.startswith(strip_root + "/"):
                        _fail(f"{what}: unexpected archive member {rel!r}")
                    rel = rel[len(strip_root) + 1 :]
                if not rel:
                    continue
                _internal_relpath(rel, what)
                if rel in seen:
                    _fail(f"{what}: duplicate archive member {rel!r}")
                seen.add(rel)
                parts = rel.split("/")
                current = dest
                for part in parts[:-1]:
                    current = current / part
                    if _is_symlink(current):
                        _fail(f"{what}: extraction traverses symlink {current}")
                    if current.exists():
                        if not current.is_dir():
                            _fail(f"{what}: path component is not a directory: {current}")
                    else:
                        current.mkdir()
                        os.chmod(current, 0o755)
                out_path = current / parts[-1]
                if raw.isdir():
                    if _is_symlink(out_path):
                        _fail(f"{what}: extraction collides with symlink {out_path}")
                    if out_path.exists() and not out_path.is_dir():
                        _fail(f"{what}: directory collides with existing file {out_path}")
                    out_path.mkdir(exist_ok=True)
                    os.chmod(out_path, 0o755)
                    continue
                if out_path.exists() or _is_symlink(out_path):
                    _fail(f"{what}: file extraction would overwrite {out_path}")
                if raw.issym():
                    link_parent = rel.rsplit("/", 1)[0] if "/" in rel else ""
                    link_target = posixpath.normpath(posixpath.join(link_parent, raw.linkname))
                    if (
                        raw.linkname.startswith("/")
                        or "\x00" in raw.linkname
                        or "\\" in raw.linkname
                        or link_target in ("", ".", "..")
                        or link_target.startswith("../")
                        or link_target.startswith("/")
                    ):
                        _fail(f"{what}: archive contains an unsafe link member {rel!r}")
                    files += 1
                    if files > MAX_FILES:
                        _fail(f"{what}: archive contains too many files")
                    try:
                        os.symlink(raw.linkname, out_path)
                    except OSError as exc:
                        _fail(f"{what}: cannot extract symlink {rel!r}: {exc}")
                    continue
                files += 1
                if files > MAX_FILES:
                    _fail(f"{what}: archive contains too many files")
                size = raw.size
                if size < 0 or size > MAX_FILE_BYTES:
                    _fail(f"{what}: archive member exceeds size limit: {rel!r}")
                total += size
                if total > MAX_EXTRACT_BYTES:
                    _fail(f"{what}: archive extracted size exceeds limit")
                extracted = tf.extractfile(raw)
                if extracted is None:
                    _fail(f"{what}: archive member has no data: {rel!r}")
                try:
                    with extracted, out_path.open("xb") as out:
                        remaining = size
                        while remaining:
                            chunk = extracted.read(min(1 << 20, remaining))
                            if not chunk:
                                _fail(f"{what}: archive member is truncated: {rel!r}")
                            out.write(chunk)
                            remaining -= len(chunk)
                except FileExistsError:
                    _fail(f"{what}: extraction collides with existing path {out_path}")
                except OSError as exc:
                    _fail(f"{what}: cannot extract {rel!r}: {exc}")
                mode = 0o755 if (raw.mode & 0o111) else 0o644
                os.chmod(out_path, mode)
    except ResolveError:
        raise
    except (tarfile.TarError, OSError) as exc:
        _fail(f"{what}: cannot extract archive {archive}: {exc}")
    return files


def _read_ar_members(data: bytes, what: str) -> dict[str, bytes]:
    if not data.startswith(b"!<arch>\n"):
        _fail(f"{what}: not an ar archive")
    pos = 8
    result: dict[str, bytes] = {}
    while pos < len(data):
        if pos + 60 > len(data):
            _fail(f"{what}: truncated ar member header")
        header = data[pos : pos + 60]
        pos += 60
        if header[58:60] != b"`\n":
            _fail(f"{what}: invalid ar member header")
        try:
            name = header[:16].decode("ascii").strip().rstrip("/")
            size = int(header[48:58].decode("ascii").strip())
        except (UnicodeDecodeError, ValueError):
            _fail(f"{what}: invalid ar member metadata")
        if size < 0 or pos + size > len(data):
            _fail(f"{what}: truncated ar member")
        result[name] = data[pos : pos + size]
        pos += size
        if pos % 2:
            pos += 1
    return result


def _extract_deb_espeak_v2(archive: Path, dest: Path, *, what: str) -> int:
    """Extract espeak-data from a Debian binary package into dest/espeak-data."""
    try:
        data = Path(archive).read_bytes()
    except OSError as exc:
        _fail(f"{what}: cannot read deb archive: {exc}")
    members = _read_ar_members(data, what)
    data_member = None
    for name in sorted(members):
        if name.startswith("data.tar"):
            data_member = members[name]
            break
    if data_member is None:
        _fail(f"{what}: deb archive has no data.tar member")
    with tempfile.TemporaryDirectory(prefix="voicego-deb-") as tmp:
        tmp_tar = Path(tmp) / "data.tar"
        tmp_tar.write_bytes(data_member)
        with tarfile.open(tmp_tar, "r:*") as tf:
            names = [_normalize_member(m.name) for m in tf.getmembers()]
        prefix = None
        for name in names:
            if not name:
                continue
            parts = name.split("/")
            if "espeak-data" in parts:
                idx = parts.index("espeak-data")
                candidate = "/".join(parts[: idx + 1])
                if prefix is None or len(candidate) < len(prefix):
                    prefix = candidate
        if prefix is None:
            _fail(f"{what}: deb archive does not contain espeak-data/")
        payload_dest = Path(dest) / "espeak-data"
        _ensure_real_dir(payload_dest, what)
        entries: list[tuple[tarfile.TarInfo, str]] = []
        with tarfile.open(tmp_tar, "r:*") as tf:
            for member in tf.getmembers():
                if member.issym() or member.islnk():
                    _fail(f"{what}: deb data archive contains a link member {member.name!r}")
                if not (member.isdir() or member.isreg()):
                    _fail(f"{what}: deb data archive contains unsupported member")
                name = _normalize_member(member.name)
                if not name:
                    continue
                if name == prefix:
                    continue
                if not name.startswith(prefix + "/"):
                    continue
                rel = name[len(prefix) + 1 :]
                _internal_relpath(rel, what)
                entries.append((member, rel))
            files = 0
            total = 0
            seen: set[str] = set()
            for member, rel in entries:
                if rel in seen:
                    _fail(f"{what}: duplicate deb member {rel!r}")
                seen.add(rel)
                out_path = payload_dest.joinpath(*rel.split("/"))
                if member.isdir():
                    _ensure_real_dir(out_path, what)
                    continue
                parent = out_path.parent
                _ensure_real_dir(parent, what)
                if out_path.exists() or _is_symlink(out_path):
                    _fail(f"{what}: deb extraction would overwrite {out_path}")
                size = member.size
                if size < 0 or size > MAX_FILE_BYTES:
                    _fail(f"{what}: deb member exceeds size limit")
                total += size
                if total > MAX_EXTRACT_BYTES:
                    _fail(f"{what}: deb payload exceeds size limit")
                files += 1
                if files > MAX_FILES:
                    _fail(f"{what}: deb payload has too many files")
                extracted = tf.extractfile(member)
                if extracted is None:
                    _fail(f"{what}: deb member has no data")
                with extracted, out_path.open("xb") as out:
                    remaining = size
                    while remaining:
                        chunk = extracted.read(min(1 << 20, remaining))
                        if not chunk:
                            _fail(f"{what}: deb member is truncated")
                        out.write(chunk)
                        remaining -= len(chunk)
                os.chmod(out_path, 0o755 if (member.mode & 0o111) else 0o644)
            return files


def extract_input_archive(
    archive: Path,
    out_root: Path,
    target: str,
    *,
    what: str,
) -> int:
    """Safely extract one input archive into ``out_root/target``."""
    target = _check_target(target, what)
    dest = _ensure_target_bases(Path(out_root), target, what)
    name = Path(archive).name
    if name.endswith(".deb"):
        return _extract_deb_espeak_v2(archive, dest, what=what)
    files = _extract_tar(archive, dest, what=what, strip_single_root=True)
    if files == 0:
        _fail(f"{what}: archive contains no files")
    return files


def _entry_for_engine(lock: dict[str, Any], engine: str, kind: str) -> dict[str, Any]:
    mapping = DATA_ENGINES if kind == "data" else NATIVE_ENGINES
    if engine not in mapping:
        _fail(f"unsupported {kind} engine {engine!r} (choose from {', '.join(mapping)})")
    entry_id = mapping[engine]
    for entry in lock.get("entries", []):
        if isinstance(entry, dict) and entry.get("id") == entry_id:
            return entry
    _fail(f"lock has no entry {entry_id!r} for {kind} engine {engine!r}")


def validate_inputs_pinned(entry: dict[str, Any]) -> list[dict[str, Any]]:
    """Return the entry's inputs after requiring every one to be pinned."""
    entry_id = entry.get("id", "<unknown>")
    if entry.get("needs_pin", False):
        _fail(f"entry {entry_id}: needs_pin is true")
    inputs = entry.get("inputs")
    if not isinstance(inputs, list) or not inputs:
        _fail(f"entry {entry_id}: no pinned inputs declared")
    result: list[dict[str, Any]] = []
    for item in inputs:
        if not isinstance(item, dict):
            _fail(f"entry {entry_id}: invalid input item")
        input_id = item.get("id", "<unknown>")
        if item.get("needs_pin", False):
            _fail(f"entry {entry_id}: input {input_id} needs_pin is true")
        sha = item.get("sha256")
        size = item.get("size")
        if not isinstance(sha, str) or not pu.SHA256_RE.match(sha):
            _fail(f"entry {entry_id}: input {input_id} has unpinned sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            _fail(f"entry {entry_id}: input {input_id} has unpinned size")
        url = item.get("url")
        if not isinstance(url, str) or not pu._is_https_url(url):
            _fail(f"entry {entry_id}: input {input_id} has a non-https url")
        target = _check_target(item.get("target"), f"{entry_id}:{input_id}")
        result.append({**item, "target": target})
    return sorted(result, key=lambda item: item["id"])


def validate_expected_artifacts_pinned(entry: dict[str, Any]) -> list[dict[str, Any]]:
    """Return the entry's expected artifacts after requiring every one pinned."""
    entry_id = entry.get("id", "<unknown>")
    artifact_source = entry.get("artifact_source", "upstream")
    artifacts = entry.get("expected_artifacts", [])
    if not isinstance(artifacts, list):
        _fail(f"entry {entry_id}: expected_artifacts must be a list")
    if artifact_source == "built" and not artifacts:
        _fail(
            f"entry {entry_id}: artifact_source='built' requires pinned expected_artifacts"
        )
    result: list[dict[str, Any]] = []
    for item in artifacts:
        if not isinstance(item, dict):
            _fail(f"entry {entry_id}: invalid expected artifact item")
        artifact_id = item.get("id", "<unknown>")
        if item.get("needs_pin", False):
            _fail(f"entry {entry_id}: expected artifact {artifact_id} needs_pin is true")
        sha = item.get("sha256")
        size = item.get("size")
        if not isinstance(sha, str) or not pu.SHA256_RE.match(sha):
            _fail(f"entry {entry_id}: expected artifact {artifact_id} has unpinned sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            _fail(f"entry {entry_id}: expected artifact {artifact_id} has unpinned size")
        if not item.get("archive") and not item.get("url"):
            _fail(
                f"entry {entry_id}: expected artifact {artifact_id} has no archive or url"
            )
        result.append(item)
    return sorted(result, key=lambda item: item["id"])


def _find_espeak_data(root: Path) -> Path:
    matches: list[Path] = []

    def walk(directory: Path, depth: int) -> None:
        if _is_symlink(directory):
            return
        name = directory.name
        if name == "espeak-data":
            phondata = directory / "phondata"
            voices = directory / "voices"
            if (
                phondata.is_file()
                and not _is_symlink(phondata)
                and voices.is_dir()
                and not _is_symlink(voices)
            ):
                matches.append(directory)
                return
        if depth >= 5:
            return
        try:
            children = sorted(directory.iterdir(), key=lambda p: p.name)
        except OSError:
            return
        for child in children:
            if not _is_symlink(child) and child.is_dir():
                walk(child, depth + 1)

    walk(Path(root), 0)
    if not matches:
        _fail(f"resolved tree {root} does not contain espeak-data")
    if len(matches) > 1:
        _fail(f"resolved tree {root} contains multiple espeak-data directories")
    return matches[0]


def _validate_espeak_ng_source(out: Path) -> None:
    source = out / "source"
    for rel in (
        "Makefile.am",
        "configure.ac",
        "src/espeak-ng.c",
        "src/libespeak-ng/compiledata.c",
        "phsource/phonemes",
    ):
        marker = source / rel
        if not marker.is_file() or _is_symlink(marker):
            _fail(f"{out}: missing espeak-ng source marker source/{rel}")
    dictsource = source / "dictsource"
    if not dictsource.is_dir() or _is_symlink(dictsource):
        _fail(f"{out}: missing espeak-ng source marker source/dictsource")


def _validate_piper_streaming_inputs(out: Path) -> None:
    _validate_espeak_ng_source(out)
    ort_root = out / "sherpa-onnx-go-linux"
    if not ort_root.is_dir() or _is_symlink(ort_root):
        _fail(f"{out}: missing sherpa-onnx-go-linux ORT input directory")
    for arch_dir in ("x86_64-unknown-linux-gnu", "aarch64-unknown-linux-gnu"):
        lib = ort_root / "lib" / arch_dir / "libonnxruntime.so"
        if not lib.is_file() or _is_symlink(lib):
            _fail(
                f"{out}: missing ONNX Runtime library "
                f"sherpa-onnx-go-linux/lib/{arch_dir}/libonnxruntime.so"
            )


def _validate_newfon_source(out: Path) -> None:
    source = out / "newfon"
    for rel in (
        "src/Makefile",
        "Newfon_core/include/newfon_core.h",
        "Newfon_core/Makefile",
        "external/rulex/src/lexholder.c",
        "external/rulex/src/lexdb.c",
        "external/rulex/src/coder.c",
        "external/rulex/src/lexdb.h",
        "external/rulex/src/coder.h",
        "external/rulex/data/explicit.dict",
        "external/rulex/data/implicit.dict",
        "external/rulex/data/lexicon.rules",
        "external/rulex/data/general.rules",
        "external/rulex/data/prefix.rules",
        "external/rulex/data/correction.rules",
        "external/lmdb/libraries/liblmdb/mdb.c",
        "external/lmdb/libraries/liblmdb/midl.c",
        "external/lmdb/libraries/liblmdb/lmdb.h",
        "external/lmdb/libraries/liblmdb/midl.h",
    ):
        marker = source / rel
        if not marker.is_file() or _is_symlink(marker):
            _fail(f"{out}: missing newfon source marker newfon/{rel}")


def validate_staged_tree(engine: str, kind: str, out: Path) -> None:
    """Verify the assembled tree has the minimum layout for its recipe."""
    if kind == "data":
        if engine == "rhvoice":
            lang = out / "languages" / "Russian"
            voices = out / "voices"
            if not lang.is_dir() or _is_symlink(lang):
                _fail(f"{out}: missing languages/Russian")
            if not voices.is_dir() or _is_symlink(voices):
                _fail(f"{out}: missing voices/")
            voice_dirs = [
                p for p in sorted(voices.iterdir()) if p.is_dir() and not _is_symlink(p)
            ]
            if not voice_dirs:
                _fail(f"{out}: voices/ has no voice directories")
            for voice in voice_dirs:
                info = voice / "voice.info"
                if not info.is_file() or _is_symlink(info):
                    _fail(f"{out}: voice {voice.name!r} has no regular voice.info")
        elif engine == "espeak":
            _find_espeak_data(out)
        elif engine == "espeak-ng":
            _validate_espeak_ng_source(out)
        elif engine == "newfon":
            _validate_newfon_source(out)
        return
    if engine == "rhvoice":
        source = out / "RHVoice"
        for marker in (
            source / "CMakeLists.txt",
            source / "src" / "CMakeLists.txt",
            source / "cmake" / "thirdParty" / "CCache" / "CMakeLists.txt",
        ):
            if not marker.is_file() or _is_symlink(marker):
                _fail(f"{out}: missing RHVoice source marker {marker.relative_to(out)}")
        sanitizers = source / "cmake" / "thirdParty" / "sanitizers"
        if not sanitizers.is_dir() or _is_symlink(sanitizers):
            _fail(f"{out}: missing RHVoice cmake/thirdParty/sanitizers")
        return
    if engine == "espeak":
        source = out / "espeak"
        for marker in (
            source / "src" / "Makefile",
            source / "src" / "speak_lib.h",
            source / "espeak-data",
            source / "debian" / "changelog",
        ):
            if not marker.exists() or _is_symlink(marker):
                _fail(f"{out}: missing eSpeak source marker {marker.relative_to(out)}")
        return
    if engine == "espeak-ng":
        _validate_espeak_ng_source(out)
        return
    if engine == "piper-streaming":
        _validate_piper_streaming_inputs(out)
        return
    _fail(f"unsupported {kind} engine {engine!r}")


def _prepare_output_parent(out: Path) -> Path:
    parent = out.parent
    try:
        parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        _fail(f"cannot create output parent {parent}: {exc}")
    if _is_symlink(parent) or not parent.is_dir():
        _fail(f"output parent is not a real directory: {parent}")
    if out.exists() or _is_symlink(out):
        if _is_symlink(out) or not out.is_dir():
            _fail(f"output path already exists and is not a directory: {out}")
        try:
            if any(out.iterdir()):
                _fail(f"output directory already exists and is not empty: {out}")
        except OSError as exc:
            _fail(f"cannot inspect output directory {out}: {exc}")
    return parent


def resolve_entry(
    *,
    lock: dict[str, Any],
    kind: str,
    engine: str,
    out_dir: Path,
    cache_dir: Optional[Path] = None,
    download_fn: Optional[DownloadFn] = None,
    no_network: bool = False,
    arch: Optional[str] = None,
) -> dict[str, Any]:
    """Resolve one engine's pinned inputs into ``out_dir`` atomically."""
    errors = pu.validate_lock(lock)
    if errors:
        _fail(f"invalid lock: {errors[0]}")
    if kind == "engine":
        if arch is None:
            _fail("engine resolution requires --arch")
        return resolve_engine_entry(
            lock=lock,
            engine=engine,
            arch=arch,
            out_dir=out_dir,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
    if kind not in ("data", "native"):
        _fail(f"unsupported resolution kind {kind!r}")
    entry = _entry_for_engine(lock, engine, kind)
    inputs = validate_inputs_pinned(entry)
    validate_expected_artifacts_pinned(entry)
    out = Path(out_dir)
    parent = _prepare_output_parent(out)
    temp_cache_ctx: Optional[tempfile.TemporaryDirectory[str]] = None
    if cache_dir is None:
        temp_cache_ctx = tempfile.TemporaryDirectory(
            prefix=".resolve-cache-", dir=str(parent)
        )
        cache = Path(temp_cache_ctx.name)
    else:
        cache = Path(cache_dir)
    staging = Path(tempfile.mkdtemp(prefix=f".resolve-{engine}-", dir=str(parent)))
    metadata: dict[str, Any] = {}
    try:
        ordered = sorted(inputs, key=lambda item: (len(item["target"].split("/")), item["id"]))
        staged_inputs: list[dict[str, Any]] = []
        for item in ordered:
            what = f"{entry['id']}:{item['id']}"
            archive = fetch_verified(
                url=item["url"],
                sha256=item["sha256"],
                size=item["size"],
                cache_dir=cache,
                what=what,
                download_fn=download_fn,
                no_network=no_network,
            )
            files = extract_input_archive(
                archive, staging, item["target"], what=what
            )
            staged_inputs.append(
                {
                    "id": item["id"],
                    "repo": item["repo"],
                    "commit": item["commit"],
                    "target": item["target"],
                    "url": item["url"],
                    "sha256": item["sha256"],
                    "size": item["size"],
                    "files": files,
                }
            )
            # Each declared target must exist as a non-empty directory after
            # extraction; an empty archive cannot silently satisfy a target.
            target_path = staging / item["target"]
            if not target_path.is_dir() or _is_symlink(target_path):
                _fail(f"{what}: target {item['target']!r} is not a directory")
            try:
                if not any(target_path.iterdir()):
                    _fail(f"{what}: target {item['target']!r} is empty")
            except OSError as exc:
                _fail(f"{what}: cannot inspect target {item['target']!r}: {exc}")

        validate_staged_tree(engine, kind, staging)
        if out.exists():
            try:
                out.rmdir()
            except OSError as exc:
                _fail(f"cannot replace empty output directory {out}: {exc}")
        try:
            os.rename(staging, out)
        except OSError as exc:
            _fail(f"cannot install resolved tree at {out}: {exc}")
        staged_inputs.sort(key=lambda item: item["id"])
        source_revision = entry.get("commit") or entry.get("ref")
        metadata = {
            "schema_version": 1,
            "kind": kind,
            "engine": engine,
            "entry": entry["id"],
            "entry_ref": entry.get("ref"),
            "entry_commit": entry.get("commit"),
            "source_url": entry.get("source_url"),
            "source_revision": source_revision,
            "input_root": str(out.resolve()),
            "inputs": staged_inputs,
        }
        return metadata
    finally:
        if staging.exists() or _is_symlink(staging):
            shutil.rmtree(staging, ignore_errors=True)
        if temp_cache_ctx is not None:
            temp_cache_ctx.cleanup()


def _engine_entry_for(lock: dict[str, Any], engine: str) -> dict[str, Any]:
    matches = [
        entry
        for entry in lock.get("entries", [])
        if isinstance(entry, dict)
        and entry.get("kind") == "engine"
        and isinstance(entry.get("engine"), dict)
        and entry["engine"].get("name") == engine
    ]
    if len(matches) != 1:
        _fail(
            f"lock has {len(matches)} kind='engine' entries for {engine!r} (want exactly 1)"
        )
    return matches[0]


def _extract_engine_artifact(
    archive: Path,
    staging: Path,
    contract: dict[str, Any],
    arch: str,
) -> list[str]:
    header_rel = contract["header"]
    staticlib_candidates = tuple(contract["staticlib_candidates"])
    staticlib_out = contract["staticlib_out"]
    dicts_prefix = contract.get("dicts_prefix", "")
    dicts_suffixes = tuple(contract.get("dicts_suffix", ()))
    dict_suffix = None
    licenses = set(contract["licenses"])
    licenses_prefix = contract.get("licenses_prefix", "")
    licenses_suffixes = tuple(contract.get("licenses_suffix", ()))
    extra_prefixes = tuple(contract.get("extra_prefixes", ()))
    wanted: dict[str, str] = {}
    dicts: dict[str, str] = {}
    extra_licenses: dict[str, str] = {}
    seen_any: set[str] = set()
    members_seen = 0
    total_bytes = 0
    try:
        with tarfile.open(archive, "r:*") as tf:
            for raw in tf.getmembers():
                members_seen += 1
                if members_seen > MAX_FILES:
                    _fail(f"engine archive {archive}: too many members")
                if raw.islnk() or raw.issym():
                    _fail(
                        f"engine archive {archive}: links are not allowed ({raw.name!r})"
                    )
                if not (raw.isdir() or raw.isreg()):
                    _fail(
                        f"engine archive {archive}: unsupported member type {raw.type!r} ({raw.name!r})"
                    )
                name = _normalize_member(raw.name)
                if name is None:
                    if raw.isdir():
                        continue
                    _fail(f"engine archive {archive}: empty member name")
                _internal_relpath(name, what=f"engine archive {archive}")
                if name in seen_any:
                    _fail(f"engine archive {archive}: duplicate member {name!r}")
                seen_any.add(name)
                if raw.isdir():
                    if raw.size != 0:
                        _fail(f"engine archive {archive}: directory {name!r} has data")
                    continue
                if raw.size < 0 or raw.size > ENGINE_MAX_MEMBER_BYTES:
                    _fail(f"engine archive {archive}: member {name!r} exceeds size limit")
                if name == header_rel:
                    wanted[name] = header_rel
                elif name in staticlib_candidates:
                    wanted[name] = staticlib_out
                elif (
                    name.startswith(dicts_prefix)
                    and "/" not in name[len(dicts_prefix) :]
                    and any(
                        name.endswith(sfx)
                        and name[len(dicts_prefix) : len(name) - len(sfx)]
                        for sfx in dicts_suffixes
                    )
                ):
                    dicts[name] = name
                elif name in licenses:
                    wanted[name] = name
                elif (
                    licenses_prefix
                    and name.startswith(licenses_prefix)
                    and "/" not in name[len(licenses_prefix) :]
                    and any(
                        name.endswith(sfx)
                        and name[len(licenses_prefix) : len(name) - len(sfx)]
                        for sfx in licenses_suffixes
                    )
                ):
                    extra_licenses[name] = name
                else:
                    for prefix, suffixes in extra_prefixes:
                        rest = name[len(prefix) :] if name.startswith(prefix) else None
                        if (
                            rest
                            and "/" not in rest
                            and any(rest.endswith(sfx) and len(rest) > len(sfx) for sfx in suffixes)
                        ):
                            extra_licenses[name] = name
                            break
            extracted = 0
            total_bytes = 0
            staged: set[str] = set()
            extracted_names: list[str] = []
            for src, dst in sorted({**wanted, **extra_licenses}.items()):
                raw = tf.getmember(src)
                if raw.size < 0 or raw.size > ENGINE_MAX_MEMBER_BYTES:
                    _fail(f"engine archive {archive}: member {src!r} exceeds size limit")
                total_bytes += raw.size
                if total_bytes > ENGINE_MAX_TOTAL_BYTES:
                    _fail(f"engine archive {archive}: extracted size exceeds limit")
                out_path = staging / Path(dst)
                if dst in staged or out_path.exists() or _is_symlink(out_path):
                    _fail(f"engine archive {archive}: duplicate extraction target {dst!r}")
                out_path.parent.mkdir(parents=True, exist_ok=True)
                data_stream = tf.extractfile(raw)
                if data_stream is None:
                    _fail(f"engine archive {archive}: member {src!r} has no data")
                with data_stream, out_path.open("xb") as out:
                    remaining = raw.size
                    while remaining:
                        chunk = data_stream.read(min(1 << 20, remaining))
                        if not chunk:
                            _fail(f"engine archive {archive}: member {src!r} is truncated")
                        out.write(chunk)
                        remaining -= len(chunk)
                os.chmod(out_path, 0o644)
                staged.add(dst)
                extracted += 1
                extracted_names.append(dst)
                if extracted > ENGINE_MAX_FILES:
                    _fail(f"engine archive {archive}: too many extracted files")
            for src, dst in sorted(dicts.items()):
                raw = tf.getmember(src)
                if raw.size < 0 or raw.size > ENGINE_MAX_MEMBER_BYTES:
                    _fail(f"engine archive {archive}: member {src!r} exceeds size limit")
                total_bytes += raw.size
                if total_bytes > ENGINE_MAX_TOTAL_BYTES:
                    _fail(f"engine archive {archive}: extracted size exceeds limit")
                out_path = staging / "dicts" / src[len(dicts_prefix) :]
                if dst in staged or out_path.exists() or _is_symlink(out_path):
                    _fail(f"engine archive {archive}: duplicate extraction target {dst!r}")
                out_path.parent.mkdir(parents=True, exist_ok=True)
                data_stream = tf.extractfile(raw)
                if data_stream is None:
                    _fail(f"engine archive {archive}: member {src!r} has no data")
                with data_stream, out_path.open("xb") as out:
                    remaining = raw.size
                    while remaining:
                        chunk = data_stream.read(min(1 << 20, remaining))
                        if not chunk:
                            _fail(f"engine archive {archive}: member {src!r} is truncated")
                        out.write(chunk)
                        remaining -= len(chunk)
                os.chmod(out_path, 0o644)
                staged.add(dst)
                extracted += 1
                extracted_names.append(dst)
            if header_rel not in staged:
                _fail(f"engine archive {archive}: missing required header {header_rel}")
            if staticlib_out not in staged:
                _fail(
                    f"engine archive {archive}: missing required staticlib one of "
                    f"{', '.join(staticlib_candidates)}"
                )
            return sorted(extracted_names)
    except ResolveError:
        raise
    except (tarfile.TarError, OSError) as exc:
        _fail(f"engine archive {archive}: cannot inspect/extract: {exc}")


def resolve_engine_entry(
    *,
    lock: dict[str, Any],
    engine: str,
    arch: str,
    out_dir: Path,
    cache_dir: Optional[Path] = None,
    download_fn: Optional[DownloadFn] = None,
    no_network: bool = False,
) -> dict[str, Any]:
    """Resolve a pinned engine release archive into a normalized input tree."""
    errors = pu.validate_lock(lock)
    if errors:
        _fail(f"invalid lock: {errors[0]}")
    if arch not in pu.ENGINE_ARCHES:
        _fail(f"unsupported engine arch {arch!r} (choose from {', '.join(pu.ENGINE_ARCHES)})")
    contract = ENGINE_CONTRACTS.get(engine)
    if contract is None:
        _fail(
            f"unsupported engine {engine!r} (known contracts: {', '.join(sorted(ENGINE_CONTRACTS))})"
        )
    entry = _engine_entry_for(lock, engine)
    engine_meta = entry["engine"]
    if arch not in engine_meta.get("supported_arches", []):
        _fail(f"engine {engine}: arch {arch!r} is not in supported_arches")
    artifacts = validate_expected_artifacts_pinned(entry)
    by_arch = [a for a in artifacts if a.get("arch") == arch]
    if len(by_arch) != 1:
        _fail(
            f"engine {engine}: expected exactly one pinned artifact for arch {arch!r}, found {len(by_arch)}"
        )
    artifact = by_arch[0]
    archive_name = artifact.get("archive")
    if not isinstance(archive_name, str) or not archive_name:
        _fail(f"engine {engine}: artifact for {arch} has no archive name")
    arch_sha = artifact.get("sha256")
    arch_size = artifact.get("size")
    if not isinstance(arch_sha, str) or not pu.SHA256_RE.match(arch_sha):
        _fail(f"engine {engine}: artifact for {arch} has unpinned sha256")
    if isinstance(arch_size, bool) or not isinstance(arch_size, int) or arch_size <= 0:
        _fail(f"engine {engine}: artifact for {arch} has unpinned size")
    archive_url = artifact.get("url")
    if not isinstance(archive_url, str) or not pu._is_https_url(archive_url):
        _fail(f"engine {engine}: artifact for {arch} has a non-https url")
    out = Path(out_dir)
    parent = _prepare_output_parent(out)
    temp_cache_ctx: Optional[tempfile.TemporaryDirectory[str]] = None
    if cache_dir is None:
        temp_cache_ctx = tempfile.TemporaryDirectory(
            prefix=".resolve-cache-", dir=str(parent)
        )
        cache = Path(temp_cache_ctx.name)
    else:
        cache = Path(cache_dir)
    staging = Path(tempfile.mkdtemp(prefix=f".resolve-{engine}-", dir=str(parent)))
    try:
        archive = fetch_verified(
            url=archive_url,
            sha256=arch_sha,
            size=arch_size,
            cache_dir=cache,
            what=f"{entry['id']}:{artifact['id']}",
            download_fn=download_fn,
            no_network=no_network,
        )
        files = _extract_engine_artifact(archive, staging, contract, arch)
        c_abi = engine_meta["c_abi"]
        report = esa.audit_engine_dir(
            staging,
            arch,
            header_sha256=engine_meta["header_sha256"],
            abi_major=c_abi["major"],
            abi_minor=c_abi["minor"],
            max_glibc=engine_meta["min_glibc"],
            engine=engine,
        )
        if not report.get("ok"):
            problems = "; ".join(report.get("violations") or ["unknown audit failure"])
            _fail(f"engine {engine} ({arch}) staticlib audit failed: {problems}")
        if out.exists():
            try:
                out.rmdir()
            except OSError as exc:
                _fail(f"cannot replace empty output directory {out}: {exc}")
        try:
            os.rename(staging, out)
        except OSError as exc:
            _fail(f"cannot install resolved engine tree at {out}: {exc}")
        metadata: dict[str, Any] = {
            "schema_version": 1,
            "kind": "engine",
            "engine": engine,
            "entry": entry["id"],
            "entry_ref": entry.get("ref"),
            "entry_commit": entry.get("commit"),
            "source_url": entry.get("source_url"),
            "source_revision": entry.get("commit") or entry.get("ref"),
            "arch": arch,
            "input_root": str(out.resolve()),
            "artifact": {
                "id": artifact["id"],
                "arch": arch,
                "archive": archive_name,
                "url": archive_url,
                "sha256": arch_sha,
                "size": arch_size,
            },
            "engine_metadata": {
                "name": engine_meta["name"],
                "version": engine_meta["version"],
                "c_abi": dict(c_abi),
                "header_sha256": engine_meta["header_sha256"],
                "min_glibc": engine_meta["min_glibc"],
            },
            "files": files,
            "staticlib_audit": {
                "ok": True,
                "header_sha256": report["header"]["sha256"]
                if report.get("header")
                else None,
                "staticlib_sha256": report["staticlib"]["sha256"]
                if report.get("staticlib")
                else None,
                "glibc": report.get("glibc"),
            },
        }
        return metadata
    finally:
        if staging.exists() or _is_symlink(staging):
            shutil.rmtree(staging, ignore_errors=True)
        if temp_cache_ctx is not None:
            temp_cache_ctx.cleanup()


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    engine_cmd = sub.add_parser("engine", help="resolve a pinned external engine release artifact")
    engine_cmd.add_argument("--lock", default=str(DEFAULT_LOCK), help="upstream lock path")
    engine_cmd.add_argument("--engine", required=True, help="external engine name (for example granit, lumen, vesper, zarya, kadet, largo, newfon)")
    engine_cmd.add_argument("--arch", required=True, choices=("amd64", "arm64"), help="target architecture")
    engine_cmd.add_argument("--out", required=True, help="output normalized engine input directory")
    engine_cmd.add_argument(
        "--cache-dir",
        default=str(DEFAULT_CACHE),
        help=f"verified archive cache directory (default: {DEFAULT_CACHE})",
    )
    engine_cmd.add_argument("--metadata-out", default=None, help="optional resolution JSON path")
    engine_cmd.add_argument(
        "--no-network",
        action="store_true",
        help="fail if an archive is not already present in --cache-dir",
    )
    for kind in ("data", "native"):
        cmd = sub.add_parser(kind, help=f"resolve {kind} recipe inputs")
        cmd.add_argument("--lock", default=str(DEFAULT_LOCK), help="upstream lock path")
        cmd.add_argument(
            "--engine",
            required=True,
            choices=tuple(sorted(DATA_ENGINES if kind == "data" else NATIVE_ENGINES)),
            help="engine whose inputs to resolve",
        )
        cmd.add_argument("--out", required=True, help="output input tree directory")
        cmd.add_argument(
            "--cache-dir",
            default=str(DEFAULT_CACHE),
            help=f"verified archive cache directory (default: {DEFAULT_CACHE})",
        )
        cmd.add_argument("--metadata-out", default=None, help="optional resolution JSON path")
        cmd.add_argument(
            "--no-network",
            action="store_true",
            help="fail if an archive is not already present in --cache-dir",
        )
    return parser


def _write_json(path: Path, payload: dict[str, Any]) -> None:
    text = json.dumps(payload, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".resolution-", dir=str(path.parent))
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        lock = pu.load_lock(Path(args.lock))
        metadata = resolve_entry(
            lock=lock,
            kind=args.command,
            engine=args.engine,
            out_dir=Path(args.out),
            cache_dir=Path(args.cache_dir),
            no_network=args.no_network,
            arch=getattr(args, "arch", None),
        )
        if args.metadata_out:
            _write_json(Path(args.metadata_out), metadata)
        print(json.dumps(metadata, indent=2, sort_keys=True, ensure_ascii=False))
        return 0
    except (pu.LockError, ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
