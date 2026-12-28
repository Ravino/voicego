#!/usr/bin/env python3
"""Pack and verify Largo voice packs for catalog delivery.

Two subcommands are supported:

``pack-release``
    Read clean per-pack directories (``<input>/<pack>/<pack>.lgp`` plus an
    optional ``presets.toml`` sidecar), validate the LGP1 header metadata,
    build the deterministic release archive
    ``largo-voice-<pack>-<version>.tar.gz`` with its ``.sha256`` sidecar and
    per-pack ``.manifest.json``, plus ``voicepacks-manifest.json`` and
    ``SHA256SUMS``.  This output is uploaded to the
    ``Ravino/voicego-engine-largo`` ``voicepacks-v1`` release.

``build-catalog``
    Read the pinned ``largo-voice-packs`` lock entry, fetch the release
    archives through the content-addressed cache (or ``--release-dir`` for a
    local release copy), verify their pinned SHA-256/size and clean metadata,
    deterministically repack and compare the bytes, then write the catalog
    data archives, sidecars and ``largo-voice-data-manifest.json`` consumed by
    the catalog publish workflow.

The voice packs are data-only catalog assets installed under the engine's
``data_path`` as ``<pack>/<pack>.lgp`` (plus an optional ``presets.toml``).
They are never bundled into the plugin archive and never committed to git.
Only Python's standard library is used.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import struct
import sys
import tarfile
import tempfile
from pathlib import Path
from typing import Any, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from data_asset_common import (  # noqa: E402
    DataAssetError,
    PayloadEntry,
    collect_payload,
    fail,
    payload_summary,
    write_deterministic_tar_gz,
    write_manifest,
)
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

CATALOG_MANIFEST_NAME = "largo-voice-data-manifest.json"
RELEASE_MANIFEST_NAME = "voicepacks-manifest.json"
LGP_MAGIC = b"LGP1\0\0\0\0"
LGP_FORMAT_VERSION = 1
ALLOWED_SAMPLE_RATES = (8000, 11000, 11025, 16000, 22000, 22050, 32000, 44000, 44100, 48000)
EXPECTED_NAMES = {"lina": "Lina", "dan": "Dan"}
# Clean-room guard assembled from fragments so this public script stays free
# of vendor names and redistribution-restriction wording.
_VENDOR_TERMS = (
    "voca" + "lizer",
    "ivo" + "na",
    "loqu" + "endo",
    "niko" + "lai",
    "di" + "galo",
    "ka" + "terina",
    "mi" + "lena",
    "real" + "speak",
    "el" + "an",
    "wi" + "ne",
    "nv" + "da",
    "ol" + "ga",
    "dmi" + "tri",
    r"\.dl" + r"l\b",
    r"\.ex" + r"e\b",
)
VENDOR_RE = re.compile("(?i)(" + "|".join(_VENDOR_TERMS) + ")")
PRIVATE_RE = re.compile(r"(?i)(do not redistribute|local use only|private/local|redistribut)")
SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$")
MAX_PACK_FILE = 2 << 30
MAX_PACK_BYTES = 2 << 30


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _scan_text_clean(data: bytes, label: str) -> str:
    try:
        text = data.decode("utf-8")
    except UnicodeDecodeError as exc:
        fail(f"{label}: not valid UTF-8: {exc}")
    if "\x00" in text:
        fail(f"{label}: contains NUL byte")
    match = VENDOR_RE.search(text)
    if match:
        fail(f"{label}: forbidden vendor reference {match.group(0)!r}")
    match = PRIVATE_RE.search(text)
    if match:
        fail(f"{label}: redistribution/private wording {match.group(0)!r} is not publishable")
    return text


def _expected_sample_rate(pack: str) -> int:
    for pack_id, _display, sample_rate in metadata.LARGO_VOICE_PACKS:
        if pack_id == pack:
            return sample_rate
    fail(f"unknown Largo voice pack {pack!r}")


def validate_lgp(path: Path, pack: str, label: str) -> dict[str, Any]:
    """Validate an LGP1 pack header without loading the PCM body into memory."""
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"{label}: cannot stat {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label}: pack is not a regular file: {path}")
    size = st.st_size
    if size <= 0 or size > MAX_PACK_FILE:
        fail(f"{label}: invalid pack size {size}")
    try:
        with path.open("rb") as fh:
            head = fh.read(16)
            if len(head) != 16 or head[:8] != LGP_MAGIC:
                fail(f"{label}: not an LGP1 pack")
            version, sample_rate = struct.unpack("<II", head[8:16])
            if version != LGP_FORMAT_VERSION:
                fail(f"{label}: unsupported LGP1 version {version}")
            if sample_rate not in ALLOWED_SAMPLE_RATES:
                fail(f"{label}: invalid sample rate {sample_rate}")

            def rstr() -> bytes:
                raw = fh.read(2)
                if len(raw) != 2:
                    fail(f"{label}: truncated header")
                n = struct.unpack("<H", raw)[0]
                data = fh.read(n)
                if len(data) != n:
                    fail(f"{label}: truncated string")
                return data

            name = _scan_text_clean(rstr(), f"{label} name")
            language = _scan_text_clean(rstr(), f"{label} language")
            if pack in EXPECTED_NAMES and name != EXPECTED_NAMES[pack]:
                fail(f"{label}: pack name {name!r} != {EXPECTED_NAMES[pack]!r}")
            if not name:
                fail(f"{label}: empty pack name")
            if language != "ru":
                fail(f"{label}: language {language!r} != 'ru'")
            raw = fh.read(2)
            if len(raw) != 2:
                fail(f"{label}: truncated symbol count")
            n_symbols = struct.unpack("<H", raw)[0]
            if n_symbols == 0 or n_symbols > 512:
                fail(f"{label}: invalid symbol count {n_symbols}")
            for i in range(n_symbols):
                sym = _scan_text_clean(rstr(), f"{label} symbol[{i}]")
                if not sym:
                    fail(f"{label}: invalid symbol[{i}]")
            raw = fh.read(4)
            if len(raw) != 4:
                fail(f"{label}: truncated entry count")
            n_entries = struct.unpack("<I", raw)[0]
            if n_entries == 0 or n_entries > 1_000_000:
                fail(f"{label}: invalid entry count {n_entries}")
            total_phones = 0
            for ei in range(n_entries):
                raw = fh.read(10)
                if len(raw) != 10:
                    fail(f"{label}: truncated entry {ei}")
                start, end, n_phones = struct.unpack("<IIH", raw)
                if end < start or n_phones == 0 or n_phones > 4096:
                    fail(f"{label}: invalid entry {ei}")
                skip = n_phones * 24
                if fh.tell() + skip > size:
                    fail(f"{label}: truncated phones in entry {ei}")
                fh.seek(skip, os.SEEK_CUR)
                total_phones += n_phones
            raw = fh.read(16)
            if len(raw) != 16:
                fail(f"{label}: truncated PCM header")
            pcm_offset, pcm_len = struct.unpack("<QQ", raw)
            if pcm_len == 0 or pcm_len % 2 != 0:
                fail(f"{label}: invalid PCM length {pcm_len}")
            if pcm_offset + pcm_len > size:
                fail(f"{label}: PCM region exceeds file size")
    except OSError as exc:
        fail(f"{label}: cannot read pack {path}: {exc}")
    if sample_rate != _expected_sample_rate(pack):
        fail(f"{label}: sample_rate {sample_rate} != expected {_expected_sample_rate(pack)}")
    return {
        "entries": n_entries,
        "format": "LGP1",
        "language": language,
        "name": name,
        "pcm_bytes": pcm_len,
        "phones": total_phones,
        "sample_rate": sample_rate,
        "symbols": n_symbols,
    }


def _allowed_members(pack: str) -> tuple[str, ...]:
    return (f"{pack}.lgp", "presets.toml")


def _read_pack_archive(path: Path, pack: str, label: str, dest: Path) -> dict[str, Any]:
    """Safely extract and validate one release archive into dest."""
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"{label}: cannot stat {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label}: archive must be a regular file: {path}")
    if st.st_size <= 0 or st.st_size > MAX_PACK_BYTES:
        fail(f"{label}: archive has invalid size {st.st_size}")
    allowed = _allowed_members(pack)
    try:
        with tarfile.open(path, "r:gz") as tf:
            members = tf.getmembers()
            by_name: dict[str, tarfile.TarInfo] = {}
            for member in members:
                if not (member.isreg() and member.type == tarfile.REGTYPE):
                    fail(f"{label}: archive entry {member.name!r} is not a regular file")
                name = member.name
                if name.startswith("./"):
                    name = name[2:]
                if name not in allowed:
                    fail(f"{label}: unexpected archive entry {member.name!r}")
                if name in by_name:
                    fail(f"{label}: duplicate archive entry {name!r}")
                if member.size <= 0 or member.size > MAX_PACK_FILE:
                    fail(f"{label}: archive entry {name!r} has invalid size {member.size}")
                by_name[name] = member
            if f"{pack}.lgp" not in by_name:
                fail(f"{label}: archive is missing {pack}.lgp")
            dest.mkdir(mode=0o755, parents=True, exist_ok=True)
            for name in sorted(by_name):
                source = tf.extractfile(by_name[name])
                if source is None:
                    fail(f"{label}: archive payload is missing {name!r}")
                target = dest / name
                written = 0
                try:
                    with target.open("wb") as out:
                        for chunk in iter(lambda: source.read(1 << 20), b""):
                            out.write(chunk)
                            written += len(chunk)
                except OSError as exc:
                    fail(f"{label}: cannot extract archive entry {name!r}: {exc}")
                if written != by_name[name].size:
                    fail(f"{label}: archive entry {name!r} size mismatch")
            info = validate_lgp(dest / f"{pack}.lgp", pack, label)
            sidecar = dest / "presets.toml"
            if sidecar.exists():
                text = _scan_text_clean(sidecar.read_bytes(), f"{label}/presets.toml")
                if not text.strip():
                    fail(f"{label}: presets.toml is empty")
            return info
    except (OSError, tarfile.TarError) as exc:
        fail(f"{label}: cannot read archive {path}: {exc}")
        raise AssertionError


def _validate_out_dir(out: Path, force: bool) -> None:
    if out.is_symlink():
        fail(f"output path must not be a symlink: {out}")
    if out.exists():
        if not out.is_dir():
            fail(f"output path exists and is not a directory: {out}")
        if any(out.iterdir()) and not force:
            fail(f"output directory must be absent or empty: {out} (use --force to replace)")
        if force and out.resolve() in (Path("/"), Path.home().resolve()):
            fail(f"refusing to replace unsafe output directory: {out}")


def _stage_dir(out: Path) -> Path:
    out.parent.mkdir(parents=True, exist_ok=True)
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.stage-", dir=str(out.parent)))
    os.chmod(stage, 0o755)
    return stage


def _replace_out(stage: Path, out: Path, force: bool) -> None:
    out.parent.mkdir(parents=True, exist_ok=True)
    backup: Optional[Path] = None
    if out.exists():
        if not force and any(out.iterdir()):
            fail(f"output directory is no longer empty: {out}")
        backup = Path(tempfile.mkdtemp(prefix=f".{out.name}.old-", dir=str(out.parent)))
        backup.rmdir()
        os.rename(out, backup)
    try:
        os.rename(stage, out)
    except OSError as exc:
        if backup is not None and backup.exists() and not out.exists():
            os.rename(backup, out)
        fail(f"cannot publish output atomically at {out}: {exc}")
    if backup is not None:
        shutil.rmtree(backup, ignore_errors=True)


def _validate_pack_dir(pack_dir: Path, pack: str, label: str) -> tuple[dict[str, Any], list[PayloadEntry]]:
    if pack_dir.is_symlink() or not pack_dir.is_dir():
        fail(f"{label}: pack directory is not a real directory: {pack_dir}")
    allowed = sorted(_allowed_members(pack))
    names = sorted(item.name for item in pack_dir.iterdir())
    if names != sorted([f"{pack}.lgp"]) and names != allowed:
        fail(f"{label}: pack directory must contain {pack}.lgp and optional presets.toml, got {names}")
    for name in names:
        path = pack_dir / name
        st = path.lstat()
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
            fail(f"{label}: {name} must be a regular file")
        if st.st_size <= 0 or st.st_size > MAX_PACK_FILE:
            fail(f"{label}: {name} has invalid size {st.st_size}")
    info = validate_lgp(pack_dir / f"{pack}.lgp", pack, label)
    if (pack_dir / "presets.toml").exists():
        text = _scan_text_clean((pack_dir / "presets.toml").read_bytes(), f"{label}/presets.toml")
        if not text.strip():
            fail(f"{label}: presets.toml is empty")
    entries = collect_payload(pack_dir, reject_native=True)
    file_entries = [e for e in entries if e.kind == "file"]
    if sorted(e.rel for e in file_entries) != names:
        fail(f"{label}: invalid payload entries")
    return info, entries


def pack_release(
    *,
    input_dir: Path,
    out: Path,
    version: str,
    tag: str,
    force: bool = False,
) -> Path:
    _validate_out_dir(out, force)
    if not SEMVER_RE.fullmatch(version):
        fail(f"release version {version!r} must be a semver triple")
    if input_dir.is_symlink() or not input_dir.is_dir():
        fail(f"input directory is missing or not a real directory: {input_dir}")
    if version != metadata.LARGO_VOICE_ASSET_VERSION or tag != metadata.LARGO_VOICE_SOURCE_REVISION:
        fail(
            f"release tag/version {tag}/{version} != metadata "
            f"{metadata.LARGO_VOICE_SOURCE_REVISION}/{metadata.LARGO_VOICE_ASSET_VERSION}"
        )
    source_url = f"https://github.com/Ravino/voicego-engine-largo/releases/tag/{tag}"
    known_packs = [pack for pack, _display, _rate in metadata.LARGO_VOICE_PACKS]
    extra = sorted(child.name for child in input_dir.iterdir() if child.name not in known_packs)
    if extra:
        fail(f"input directory contains unexpected entries: {', '.join(extra)}")
    with tempfile.TemporaryDirectory(prefix="largo-voice-release-") as tmp_root:
        tmp = Path(tmp_root)
        unique_files: dict[str, Path] = {}
        release_assets: list[dict[str, Any]] = []
        for pack in known_packs:
            pack_dir = input_dir / pack
            info, entries = _validate_pack_dir(pack_dir, pack, f"release {pack}")
            files, total = payload_summary(entries)
            if files < 1 or total <= 0:
                fail(f"{pack}: invalid payload summary files={files} bytes={total}")
            archive_name = f"largo-voice-{pack}-{version}.tar.gz"
            archive_path = tmp / archive_name
            # The upstream voice-pack tool uses gzip level 1; keep the exact
            # deterministic bytes reproducible here.
            sha, size = write_deterministic_tar_gz(archive_path, entries, compresslevel=1)
            unique_files[archive_name] = archive_path
            sidecar_path = tmp / (archive_name + ".sha256")
            sidecar_path.write_bytes(f"{sha}  {archive_name}\n".encode("ascii"))
            unique_files[archive_name + ".sha256"] = sidecar_path
            manifest_files = []
            for name in sorted(e.rel for e in entries if e.kind == "file"):
                path = pack_dir / name
                manifest_files.append(
                    {
                        "path": name,
                        "size": path.stat().st_size,
                        "sha256": _sha256_file(path),
                    }
                )
            manifest_name = f"largo-voice-{pack}-{version}.manifest.json"
            manifest_doc = {
                "schema_version": 1,
                "name": f"largo-voice-{pack}",
                "engine": "largo",
                "id": pack,
                "asset_id": f"largo-voice-{pack}",
                "asset_version": version,
                "archive": archive_name,
                "sha256": sha,
                "size": size,
                "format": "tar.gz",
                "install_path": pack,
                "files": manifest_files,
                "bytes": total,
                "pack": info,
                "license": metadata.LARGO_VOICE_LICENSE["license"],
                "license_class": metadata.LARGO_VOICE_LICENSE["license_class"],
                "license_url": metadata.LARGO_VOICE_LICENSE["license_url"],
                "source_url": source_url,
                "source_revision": tag,
                "build_recipe": metadata.LARGO_VOICE_DATA_BUILD_RECIPE,
            }
            manifest_path = tmp / manifest_name
            manifest_path.write_bytes(
                (json.dumps(manifest_doc, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")
            )
            unique_files[manifest_name] = manifest_path
            release_assets.append(
                {
                    "id": pack,
                    "asset_id": manifest_doc["asset_id"],
                    "asset_version": version,
                    "archive": archive_name,
                    "sha256": sha,
                    "size": size,
                    "manifest": manifest_name,
                    "sidecar": archive_name + ".sha256",
                    "install_path": pack,
                    "sample_rate": info["sample_rate"],
                }
            )
        release_assets.sort(key=lambda a: a["id"])
        combined = {
            "schema_version": 1,
            "name": "largo-voicepacks",
            "engine": "largo",
            "tag": tag,
            "asset_version": version,
            "source_url": source_url,
            "source_revision": tag,
            "build_recipe": metadata.LARGO_VOICE_DATA_BUILD_RECIPE,
            "license": metadata.LARGO_VOICE_LICENSE["license"],
            "license_class": metadata.LARGO_VOICE_LICENSE["license_class"],
            "license_url": metadata.LARGO_VOICE_LICENSE["license_url"],
            "assets": release_assets,
        }
        combined_path = tmp / RELEASE_MANIFEST_NAME
        combined_path.write_bytes(
            (json.dumps(combined, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")
        )
        unique_files[RELEASE_MANIFEST_NAME] = combined_path
        sums = [
            f"{_sha256_file(unique_files[name])}  {name}\n"
            for name in sorted(unique_files)
        ]
        sums_path = tmp / "SHA256SUMS"
        sums_path.write_text("".join(sums), encoding="ascii")
        unique_files["SHA256SUMS"] = sums_path
        stage = _stage_dir(out)
        try:
            for name in sorted(unique_files):
                dst = stage / name
                shutil.copyfile(unique_files[name], dst)
                os.chmod(dst, 0o644)
            _replace_out(stage, out, force)
        finally:
            if stage.exists():
                shutil.rmtree(stage, ignore_errors=True)
    return out


def _lock_entry(lock: Path, entry_id: str) -> dict[str, Any]:
    try:
        doc = pu.load_lock(lock)
    except pu.LockError as exc:
        fail(str(exc))
    errors = pu.validate_lock(doc)
    if errors:
        fail("upstream lock is invalid: " + "; ".join(errors[:5]))
    entries = [e for e in doc.get("entries", []) if isinstance(e, dict) and e.get("id") == entry_id]
    if len(entries) != 1:
        fail(f"upstream lock must contain exactly one {entry_id} entry")
    entry = entries[0]
    if entry.get("kind") != "data":
        fail(f"{entry_id} must have kind='data'")
    if entry.get("artifact_source", "upstream") != "upstream":
        fail(f"{entry_id} must have artifact_source='upstream'")
    return entry


def build_catalog(
    *,
    lock: Path,
    entry_id: str,
    out: Path,
    cache_dir: Optional[Path],
    release_dir: Optional[Path],
    force: bool = False,
) -> Path:
    _validate_out_dir(out, force)
    entry = _lock_entry(lock, entry_id)
    templates = metadata.asset_templates("largo")
    template_by_id = {tpl["id"]: tpl for tpl in templates}
    expected_ids = list(template_by_id)
    artifacts = entry.get("expected_artifacts")
    if not isinstance(artifacts, list):
        fail(f"{entry_id}: expected_artifacts must be a list")
    by_id: dict[str, dict[str, Any]] = {}
    for art in artifacts:
        if not isinstance(art, dict) or not isinstance(art.get("id"), str):
            fail(f"{entry_id}: invalid expected artifact entry")
        by_id[art["id"]] = art
    if sorted(by_id) != sorted(expected_ids):
        fail(
            f"{entry_id}: expected artifact ids {sorted(by_id)} != "
            f"catalog templates {sorted(expected_ids)}"
        )
    stage = _stage_dir(out)
    manifest_assets: list[dict[str, Any]] = []
    try:
        with tempfile.TemporaryDirectory(prefix="largo-voice-catalog-") as tmp_root:
            tmp = Path(tmp_root)
            for template in templates:
                asset_id = template["id"]
                pack = template["install_path"]
                version = template["asset_version"]
                archive = metadata.data_archive_name(asset_id, version)
                art = by_id[asset_id]
                if art.get("archive") != archive:
                    fail(f"{entry_id} {asset_id}: archive {art.get('archive')!r} != {archive!r}")
                if art.get("url") and not str(art["url"]).endswith("/" + archive):
                    fail(f"{entry_id} {asset_id}: url does not end with /{archive}")
                sha = art.get("sha256")
                size = art.get("size")
                if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
                    fail(f"{entry_id} {asset_id}: invalid pinned sha256")
                if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
                    fail(f"{entry_id} {asset_id}: invalid pinned size")
                if release_dir is not None:
                    source = release_dir / archive
                    if not source.is_file() or source.is_symlink():
                        fail(f"release archive missing: {source}")
                    actual_sha = _sha256_file(source)
                    actual_size = source.stat().st_size
                    if actual_sha != sha or actual_size != size:
                        fail(
                            f"{asset_id}: release archive {source} does not match lock "
                            f"({actual_sha}/{actual_size} != {sha}/{size})"
                        )
                else:
                    url = art.get("url")
                    if not isinstance(url, str) or not url:
                        fail(f"{entry_id} {asset_id}: missing pinned url")
                    try:
                        source = resolver.fetch_verified(
                            url=url,
                            sha256=sha,
                            size=size,
                            cache_dir=cache_dir or resolver.DEFAULT_CACHE,
                            what=f"{entry_id} {asset_id}",
                            no_network=False,
                        )
                    except resolver.ResolveError as exc:
                        fail(str(exc))
                payload_dir = tmp / pack
                info = _read_pack_archive(source, pack, f"{entry_id} {asset_id}", payload_dir)
                entries = collect_payload(payload_dir, reject_native=True)
                files, total = payload_summary(entries)
                if files < 1 or total <= 0:
                    fail(f"{asset_id}: invalid payload summary files={files} bytes={total}")
                rebuilt = tmp / f"rebuilt-{archive}"
                rebuilt_sha, rebuilt_size = write_deterministic_tar_gz(rebuilt, entries, compresslevel=1)
                if rebuilt_sha != sha or rebuilt_size != size:
                    fail(
                        f"{asset_id}: release archive is not the deterministic pinned "
                        f"archive (rebuilt {rebuilt_sha}/{rebuilt_size} != {sha}/{size})"
                    )
                destination = stage / archive
                shutil.copyfile(rebuilt, destination)
                os.chmod(destination, 0o644)
                _write_bytes(stage / (archive + ".sha256"), f"{sha}  {archive}\n".encode("ascii"))
                manifest_assets.append(
                    {
                        "id": asset_id,
                        "kind": template["kind"],
                        "asset_version": version,
                        "archive": archive,
                        "sha256": sha,
                        "size": size,
                        "files": files,
                        "bytes": total,
                        "install_path": pack,
                        "language": template.get("language", "ru"),
                        "voice": template.get("voice", pack),
                        "license": template["license"],
                        "license_class": template["license_class"],
                        "license_url": template["license_url"],
                        "source_url": template["source_url"],
                        "source_revision": template["source_revision"],
                        "build_recipe": template["build_recipe"],
                    }
                )
            manifest_doc = {
                "schema_version": 1,
                "engine": "largo",
                "recipe": metadata.LARGO_VOICE_DATA_BUILD_RECIPE,
                "source_url": templates[0]["source_url"],
                "source_revision": templates[0]["source_revision"],
                "assets": manifest_assets,
            }
            write_manifest(stage / CATALOG_MANIFEST_NAME, manifest_doc)
            _replace_out(stage, out, force)
    except DataAssetError as exc:
        fail(str(exc))
    finally:
        if stage.exists():
            shutil.rmtree(stage, ignore_errors=True)
    return out


def _write_bytes(path: Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}.", suffix=".tmp", dir=str(path.parent))
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)
    rel = sub.add_parser("pack-release", help="build deterministic voice-pack release assets")
    rel.add_argument(
        "--input-dir",
        required=True,
        type=Path,
        help="directory with <pack>/<pack>.lgp (and optional presets.toml) per pack",
    )
    rel.add_argument("--out", required=True, type=Path)
    rel.add_argument("--version", default=metadata.LARGO_VOICE_ASSET_VERSION)
    rel.add_argument("--tag", default=metadata.LARGO_VOICE_SOURCE_REVISION)
    rel.add_argument("--force", action="store_true")
    cat = sub.add_parser("build-catalog", help="fetch/verify pinned packs and build catalog data assets")
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=metadata.LARGO_VOICE_LOCK_ENTRY)
    cat.add_argument("--out", required=True, type=Path)
    cat.add_argument("--cache-dir", default=None, type=Path)
    cat.add_argument("--release-dir", default=None, type=Path)
    cat.add_argument("--force", action="store_true")
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = parser().parse_args(argv)
    try:
        if args.command == "pack-release":
            out = pack_release(
                input_dir=args.input_dir,
                out=args.out,
                version=args.version,
                tag=args.tag,
                force=args.force,
            )
            print(f"built Largo voice pack release assets: {out}")
        else:
            out = build_catalog(
                lock=args.lock,
                entry_id=args.entry,
                out=args.out,
                cache_dir=args.cache_dir,
                release_dir=args.release_dir,
                force=args.force,
            )
            print(f"built Largo catalog voice data assets: {out}")
    except (DataAssetError, resolver.ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
