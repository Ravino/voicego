#!/usr/bin/env python3
"""Pack and verify the Tremola full ten-voice pack for catalog delivery.

Two subcommands are supported:

``pack-release``
    Read a clean Tremola pack directory (``meta.tsv``, ``pack.json``,
    ``manifest.json``, ``engine.json``, ``frontend_tables.json``,
    ``voice.pcm``, ``builtin_banks.bin`` and ``dicts/*.tsv``), validate its
    metadata and PCM layout, build the deterministic release archive
    ``tremola-voice-full-<version>.tar.gz`` with its ``.sha256`` sidecar and
    per-pack ``.manifest.json``, plus ``voicepacks-manifest.json`` and
    ``SHA256SUMS``.  This output is uploaded to the
    ``Ravino/voicego-engine-tremola`` ``voicepacks-v1`` release.

``build-catalog``
    Read the pinned ``tremola-voice-packs`` lock entry, fetch the release
    archive through the content-addressed cache (or ``--release-dir`` for a
    local release copy), verify its pinned SHA-256/size and clean metadata,
    deterministically repack and compare the bytes, then write the catalog
    data archives, sidecars and ``tremola-voice-data-manifest.json`` consumed
    by the catalog publish workflow.

The voice pack is a data-only catalog asset installed under the engine's
``data_path`` as ``full/`` (15 files including ``dicts/en_front.bin``, 10
voices, 642 units). It is never bundled into the plugin archive and never
committed to git. Only Python's standard library is used.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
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

PACK_FILES = (
    "builtin_banks.bin",
    "dicts/en_front.bin",
    "dicts/owndict_stress.tsv",
    "dicts/owndict_yo.tsv",
    "dicts/ru_rules_blocks.tsv",
    "dicts/ru_stress_base.tsv",
    "dicts/ru_stress_c3.tsv",
    "dicts/ru_stress_dict.tsv",
    "dicts/ru_stress_extra.tsv",
    "engine.json",
    "frontend_tables.json",
    "manifest.json",
    "meta.tsv",
    "pack.json",
    "voice.pcm",
)
EXPECTED_VOICES = (
    "diktor",
    "petrovich",
    "faraon",
    "gremlin",
    "kingkong",
    "mysh",
    "elfy",
    "titan",
    "pyero",
    "kapitan",
)
EXPECTED_SAMPLE_RATE = 22050
EXPECTED_UNIT_COUNT = 642
DICTIONARY_FILES = {
    "stress_base": "dicts/ru_stress_base.tsv",
    "stress_dict": "dicts/ru_stress_dict.tsv",
    "stress_extra": "dicts/ru_stress_extra.tsv",
    "stress_c3": "dicts/ru_stress_c3.tsv",
    "rules_blocks": "dicts/ru_rules_blocks.tsv",
    "owndict": "dicts/owndict_yo.tsv",
    "owndict_stress": "dicts/owndict_stress.tsv",
    "en_front": "dicts/en_front.bin",
}
EN_FRONT_MAGIC = b"TREMENF1"
CATALOG_MANIFEST_NAME = "tremola-voice-data-manifest.json"
RELEASE_MANIFEST_NAME = "voicepacks-manifest.json"
REQUIRED_META_KEYS = (
    "name",
    "engine",
    "language",
    "sample_rate",
    "channels",
    "sample_format",
    "version",
    "voices",
)
# Clean-room guard: no vendor TTS names or redistribution restrictions may
# appear in published pack metadata.  The terms are assembled from fragments
# so this public script itself stays free of vendor names.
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
    "win" + "dows",
    r"\.dl" + r"l\b",
    r"\.ex" + r"e\b",
)
VENDOR_RE = re.compile("(?i)(" + "|".join(_VENDOR_TERMS) + ")")
PRIVATE_RE = re.compile(r"(?i)(do not redistribute|local use only|private/local|redistribut)")
SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$")
MAX_PACK_FILE = 2 << 30
MAX_PACK_BYTES = 2 << 30
TEXT_VALIDATE_FILES = (
    "meta.tsv",
    "pack.json",
    "manifest.json",
    "engine.json",
    "frontend_tables.json",
)


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _parse_tsv(text: str, label: str) -> dict[str, str]:
    values: dict[str, str] = {}
    for lineno, raw_line in enumerate(text.splitlines(), 1):
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        if "\t" not in line:
            fail(f"{label}:{lineno}: expected key<TAB>value")
        key, value = line.split("\t", 1)
        key = key.strip()
        value = value.strip()
        if not key or key in values:
            fail(f"{label}:{lineno}: duplicate or empty meta.tsv key")
        values[key] = value
    missing = [key for key in REQUIRED_META_KEYS if not values.get(key)]
    if missing:
        fail(f"{label}: meta.tsv missing required keys: {', '.join(missing)}")
    return values


def _validate_clean_text(raw: bytes, label: str) -> str:
    try:
        text = raw.decode("utf-8")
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
    for pack_id, _display, sample_rate in metadata.TREMOLA_VOICE_PACKS:
        if pack_id == pack:
            return sample_rate
    fail(f"unknown Tremola voice pack {pack!r}")


def _validate_meta(pack: str, meta_bytes: bytes, label: str) -> dict[str, Any]:
    text = _validate_clean_text(meta_bytes, f"{label}/meta.tsv")
    fields = _parse_tsv(text, f"{label}/meta.tsv")
    if fields["name"] != pack:
        fail(f"{label}: meta.tsv name {fields['name']!r} != {pack!r}")
    if fields["engine"] != "tremola":
        fail(f"{label}: meta.tsv engine {fields['engine']!r} != 'tremola'")
    if fields["language"] != "ru":
        fail(f"{label}: meta.tsv language {fields['language']!r} != 'ru'")
    if not SEMVER_RE.fullmatch(fields["version"]):
        fail(f"{label}: meta.tsv version {fields['version']!r} is not a semver triple")
    if fields.get("channels") != "1":
        fail(f"{label}: meta.tsv channels {fields.get('channels')!r} != '1'")
    if fields.get("sample_format") != "s16le":
        fail(
            f"{label}: meta.tsv sample_format {fields.get('sample_format')!r} != 's16le'"
        )
    try:
        rate = int(fields["sample_rate"])
    except ValueError:
        fail(f"{label}: meta.tsv sample_rate {fields['sample_rate']!r} is not an integer")
    expected_rate = _expected_sample_rate(pack)
    if rate != expected_rate:
        fail(f"{label}: meta.tsv sample_rate {rate} != expected {expected_rate}")
    voices = tuple(part.strip() for part in fields["voices"].split(",") if part.strip())
    if voices != EXPECTED_VOICES:
        fail(f"{label}: meta.tsv voices {voices!r} != {EXPECTED_VOICES!r}")
    return {"fields": fields, "sample_rate": rate, "voices": list(voices)}


def _read_json(path: Path, label: str) -> dict[str, Any]:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"{label}: cannot stat {path.name}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label}: {path.name} must be a regular file")
    if st.st_size <= 0 or st.st_size > MAX_PACK_FILE:
        fail(f"{label}: {path.name} has invalid size {st.st_size}")
    try:
        raw = path.read_bytes()
    except OSError as exc:
        fail(f"{label}: cannot read {path.name}: {exc}")
    text = _validate_clean_text(raw, f"{label}/{path.name}")
    try:
        doc = json.loads(text)
    except json.JSONDecodeError as exc:
        fail(f"{label}: {path.name} is not valid JSON: {exc}")
    if not isinstance(doc, dict):
        fail(f"{label}: {path.name} must be an object")
    return doc


def _validate_pack_payload(pack_dir: Path, pack: str, meta: dict[str, Any], label: str) -> dict[str, Any]:
    pack_doc = _read_json(pack_dir / "pack.json", label)
    if pack_doc.get("format") != "voicego.tremola.voicepack" or pack_doc.get("version") != 1:
        fail(f"{label}: pack.json format/version mismatch")
    if pack_doc.get("id") != pack or pack_doc.get("engine") != "tremola":
        fail(f"{label}: pack.json id/engine mismatch")
    if pack_doc.get("language") != "ru":
        fail(f"{label}: pack.json language must be 'ru'")
    if pack_doc.get("sample_rate") != meta["sample_rate"] or pack_doc.get("channels") != 1:
        fail(f"{label}: pack.json sample rate/channels mismatch")
    if pack_doc.get("sample_format") != "s16le" or pack_doc.get("bits_per_sample") != 16:
        fail(f"{label}: pack.json audio format must be mono s16le 16-bit")
    voices = pack_doc.get("voices")
    if not isinstance(voices, list) or len(voices) != len(EXPECTED_VOICES):
        fail(f"{label}: pack.json must list exactly {len(EXPECTED_VOICES)} voices")
    voice_ids: list[str] = []
    default_ids: list[str] = []
    for index, voice in enumerate(voices):
        if not isinstance(voice, dict):
            fail(f"{label}: pack.json voices[{index}] must be an object")
        vid = voice.get("id")
        if not isinstance(vid, str) or not vid:
            fail(f"{label}: pack.json voices[{index}].id is invalid")
        voice_ids.append(vid)
        timbre = voice.get("timbre")
        speed = voice.get("speed")
        if isinstance(timbre, bool) or not isinstance(timbre, int) or not 0 <= timbre <= 9:
            fail(f"{label}: pack.json voices[{index}].timbre invalid")
        if isinstance(speed, bool) or not isinstance(speed, int) or not 0 <= speed <= 9:
            fail(f"{label}: pack.json voices[{index}].speed invalid")
        if voice.get("default") is True:
            default_ids.append(vid)
    if tuple(voice_ids) != EXPECTED_VOICES:
        fail(f"{label}: pack.json voices {voice_ids!r} != {EXPECTED_VOICES!r}")
    if pack_doc.get("default_voice") != "diktor" or default_ids != ["diktor"]:
        fail(f"{label}: pack.json default voice must be diktor")
    dictionaries = pack_doc.get("dictionaries")
    if not isinstance(dictionaries, dict) or dictionaries != DICTIONARY_FILES:
        fail(f"{label}: pack.json dictionaries table mismatch")
    for key, rel in DICTIONARY_FILES.items():
        if not isinstance(rel, str) or not (pack_dir / rel).is_file():
            fail(f"{label}: missing dictionary file {rel!r} ({key})")
    en_front_path = pack_dir / DICTIONARY_FILES["en_front"]
    try:
        with en_front_path.open("rb") as fh:
            en_front_head = fh.read(len(EN_FRONT_MAGIC))
    except OSError as exc:
        fail(f"{label}: cannot read {DICTIONARY_FILES['en_front']}: {exc}")
    if en_front_head != EN_FRONT_MAGIC:
        fail(f"{label}: {DICTIONARY_FILES['en_front']} has invalid header magic")
    if en_front_path.stat().st_size <= len(EN_FRONT_MAGIC):
        fail(f"{label}: {DICTIONARY_FILES['en_front']} has invalid size")
    for field, expected in (
        ("meta_file", "meta.tsv"),
        ("manifest_file", "manifest.json"),
        ("engine_file", "engine.json"),
        ("frontend_file", "frontend_tables.json"),
        ("pcm_file", "voice.pcm"),
        ("banks_file", "builtin_banks.bin"),
    ):
        if pack_doc.get(field) != expected:
            fail(f"{label}: pack.json {field} != {expected!r}")
    preset_table = pack_doc.get("preset_table")
    if not isinstance(preset_table, list) or len(preset_table) != 10:
        fail(f"{label}: pack.json preset_table must have 10 rows")
    if any(not isinstance(row, list) or len(row) != 6 for row in preset_table):
        fail(f"{label}: pack.json preset_table rows must have 6 columns")

    manifest_doc = _read_json(pack_dir / "manifest.json", label)
    if manifest_doc.get("format") != "tremola-pack/1":
        fail(f"{label}: manifest.json format mismatch")
    if manifest_doc.get("pcm_file") != "voice.pcm" or manifest_doc.get("sample_rate") != 22050:
        fail(f"{label}: manifest.json pcm_file/sample_rate mismatch")
    if manifest_doc.get("channels") != 1 or manifest_doc.get("bits_per_sample") != 16:
        fail(f"{label}: manifest.json audio format mismatch")
    if manifest_doc.get("dictionaries") != DICTIONARY_FILES:
        fail(f"{label}: manifest.json dictionaries table mismatch")
    units = manifest_doc.get("units")
    if not isinstance(units, list) or not units:
        fail(f"{label}: manifest.json units must be a non-empty list")
    if len(units) != EXPECTED_UNIT_COUNT:
        fail(f"{label}: manifest.json units {len(units)} != {EXPECTED_UNIT_COUNT}")
    pcm_path = pack_dir / "voice.pcm"
    try:
        pcm = pcm_path.read_bytes()
    except OSError as exc:
        fail(f"{label}: cannot read voice.pcm: {exc}")
    if len(pcm) < 2 or len(pcm) % 2 != 0:
        fail(f"{label}: voice.pcm must be a non-empty even-length S16LE stream")
    cursor = 0
    for idx, unit in enumerate(units):
        if not isinstance(unit, dict):
            fail(f"{label}: manifest.json units[{idx}] must be an object")
        if not isinstance(unit.get("id"), str) or not unit["id"]:
            fail(f"{label}: manifest.json units[{idx}].id invalid")
        offset = unit.get("pcm_offset")
        samples = unit.get("pcm_samples")
        if isinstance(offset, bool) or not isinstance(offset, int) or offset < 0:
            fail(f"{label}: manifest.json units[{idx}].pcm_offset invalid")
        if isinstance(samples, bool) or not isinstance(samples, int) or samples <= 0:
            fail(f"{label}: manifest.json units[{idx}].pcm_samples invalid")
        if offset != cursor:
            fail(f"{label}: manifest.json units[{idx}] pcm_offset {offset} != contiguous {cursor}")
        if offset + 4 > len(pcm):
            fail(f"{label}: manifest.json units[{idx}] block header exceeds voice.pcm")
        header_samples = int.from_bytes(pcm[offset : offset + 4], "little")
        if header_samples != samples:
            fail(
                f"{label}: manifest.json units[{idx}] pcm_samples {samples} != "
                f"voice.pcm block header {header_samples}"
            )
        cursor = offset + 4 + samples * 2
        if cursor > len(pcm):
            fail(f"{label}: manifest.json units[{idx}] exceeds voice.pcm")
    if cursor != len(pcm):
        fail(f"{label}: manifest.json units cover {cursor} bytes, voice.pcm has {len(pcm)}")
    provenance = manifest_doc.get("provenance")
    if isinstance(provenance, dict) and provenance.get("units_total") not in (None, len(units)):
        fail(f"{label}: manifest.json provenance.units_total mismatch")

    engine_doc = _read_json(pack_dir / "engine.json", label)
    if engine_doc.get("format") != "tremola-engine/1":
        fail(f"{label}: engine.json format mismatch")
    frontend_doc = _read_json(pack_dir / "frontend_tables.json", label)
    if not isinstance(frontend_doc, (dict, list)):
        fail(f"{label}: frontend_tables.json must be an object or list")

    result = dict(meta)
    result.update(
        {
            "format": "voicego.tremola.voicepack",
            "display_name": pack_doc.get("name") or pack,
            "pcm_bytes": len(pcm),
            "pcm_sha256": _sha256_bytes(pcm),
            "unit_count": len(units),
            "dictionaries": dict(DICTIONARY_FILES),
            "has_frontend_tables": True,
            "has_builtin_banks": True,
            "has_en_front": True,
        }
    )
    return result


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
    try:
        with tarfile.open(path, "r:gz") as tf:
            members = tf.getmembers()
            if len(members) != len(PACK_FILES):
                fail(
                    f"{label}: archive must contain exactly {len(PACK_FILES)} files, "
                    f"got {[m.name for m in members]}"
                )
            by_name: dict[str, tarfile.TarInfo] = {}
            for member in members:
                if not (member.isreg() and member.type == tarfile.REGTYPE):
                    fail(f"{label}: archive entry {member.name!r} is not a regular file")
                name = member.name
                if name.startswith("./"):
                    name = name[2:]
                if name not in PACK_FILES:
                    fail(f"{label}: unexpected archive entry {member.name!r}")
                if name in by_name:
                    fail(f"{label}: duplicate archive entry {name!r}")
                if member.size <= 0 or member.size > MAX_PACK_FILE:
                    fail(f"{label}: archive entry {name!r} has invalid size {member.size}")
                by_name[name] = member
            if sorted(by_name) != sorted(PACK_FILES):
                fail(f"{label}: archive entries {sorted(by_name)} != {sorted(PACK_FILES)}")
            dest.mkdir(mode=0o755, parents=True, exist_ok=True)
            for name in PACK_FILES:
                source = tf.extractfile(by_name[name])
                if source is None:
                    fail(f"{label}: archive payload is missing {name!r}")
                target = dest / name
                target.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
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
            meta_bytes = (dest / "meta.tsv").read_bytes()
            info = _validate_meta(pack, meta_bytes, label)
            return _validate_pack_payload(dest, pack, info, label)
    except (OSError, tarfile.TarError) as exc:
        fail(f"{label}: cannot read archive {path}: {exc}")
        raise AssertionError


def _file_entries(pack_dir: Path, label: str) -> list[PayloadEntry]:
    entries = collect_payload(pack_dir, reject_native=True)
    files = [entry for entry in entries if entry.kind == "file"]
    names = sorted(entry.rel for entry in files)
    if names != sorted(PACK_FILES):
        fail(f"{label}: payload files {names} != {sorted(PACK_FILES)}")
    return files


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


def _validate_pack_dir(pack_dir: Path, pack: str, label: str) -> dict[str, Any]:
    if pack_dir.is_symlink() or not pack_dir.is_dir():
        fail(f"{label}: pack directory is not a real directory: {pack_dir}")
    _file_entries(pack_dir, label)
    meta_bytes = (pack_dir / "meta.tsv").read_bytes()
    info = _validate_meta(pack, meta_bytes, label)
    return _validate_pack_payload(pack_dir, pack, info, label)


def pack_release(
    *,
    pack_dir: Path,
    out: Path,
    version: str,
    tag: str,
    pack: str = "full",
    force: bool = False,
) -> Path:
    _validate_out_dir(out, force)
    if not SEMVER_RE.fullmatch(version):
        fail(f"release version {version!r} must be a semver triple")
    if not re.fullmatch(r"[a-z0-9_]+", pack):
        fail(f"invalid voice pack id {pack!r}")
    source_url = (
        f"https://github.com/Ravino/voicego-engine-tremola/releases/tag/{tag}"
    )
    info = _validate_pack_dir(pack_dir, pack, f"release {pack}")
    entries = _file_entries(pack_dir, f"release {pack}")
    files, total = payload_summary(entries)
    if files != len(PACK_FILES) or total <= 0:
        fail(f"{pack}: invalid payload summary files={files} bytes={total}")
    file_records = []
    for name in PACK_FILES:
        path = pack_dir / name
        file_records.append(
            {
                "path": name,
                "size": path.stat().st_size,
                "sha256": _sha256_file(path),
            }
        )
    with tempfile.TemporaryDirectory(prefix="tremola-voice-release-") as tmp_root:
        tmp = Path(tmp_root)
        archive_name = f"tremola-voice-{pack}-{version}.tar.gz"
        archive_path = tmp / archive_name
        sha, size = write_deterministic_tar_gz(archive_path, entries)
        sidecar_path = tmp / (archive_name + ".sha256")
        sidecar_path.write_bytes(f"{sha}  {archive_name}\n".encode("ascii"))
        manifest_name = f"tremola-voice-{pack}-{version}.manifest.json"
        manifest_doc = {
            "schema_version": 1,
            "name": f"tremola-voice-{pack}",
            "engine": "tremola",
            "id": pack,
            "asset_id": f"tremola-voice-{pack}",
            "asset_version": version,
            "archive": archive_name,
            "sha256": sha,
            "size": size,
            "format": "tar.gz",
            "install_path": pack,
            "files": file_records,
            "bytes": total,
            "pack": info,
            "license": metadata.TREMOLA_VOICE_LICENSE["license"],
            "license_class": metadata.TREMOLA_VOICE_LICENSE["license_class"],
            "license_url": metadata.TREMOLA_VOICE_LICENSE["license_url"],
            "source_url": source_url,
            "source_revision": tag,
            "build_recipe": metadata.TREMOLA_VOICE_DATA_BUILD_RECIPE,
        }
        manifest_path = tmp / manifest_name
        manifest_path.write_bytes(
            (json.dumps(manifest_doc, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")
        )
        combined = {
            "schema_version": 1,
            "name": "tremola-voicepacks",
            "engine": "tremola",
            "tag": tag,
            "asset_version": version,
            "source_url": source_url,
            "source_revision": tag,
            "build_recipe": metadata.TREMOLA_VOICE_DATA_BUILD_RECIPE,
            "license": metadata.TREMOLA_VOICE_LICENSE["license"],
            "license_class": metadata.TREMOLA_VOICE_LICENSE["license_class"],
            "license_url": metadata.TREMOLA_VOICE_LICENSE["license_url"],
            "assets": [
                {
                    "id": pack,
                    "asset_id": f"tremola-voice-{pack}",
                    "asset_version": version,
                    "archive": archive_name,
                    "sha256": sha,
                    "size": size,
                    "manifest": manifest_name,
                    "sidecar": archive_name + ".sha256",
                    "install_path": pack,
                    "sample_rate": info["sample_rate"],
                    "voices": info["voices"],
                }
            ],
        }
        combined_path = tmp / RELEASE_MANIFEST_NAME
        combined_path.write_bytes(
            (json.dumps(combined, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")
        )
        unique_files = {
            archive_name: archive_path,
            archive_name + ".sha256": sidecar_path,
            manifest_name: manifest_path,
            RELEASE_MANIFEST_NAME: combined_path,
        }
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
    templates = metadata.asset_templates("tremola")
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
        with tempfile.TemporaryDirectory(prefix="tremola-voice-catalog-") as tmp_root:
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
                _read_pack_archive(source, pack, f"{entry_id} {asset_id}", payload_dir)
                entries = _file_entries(payload_dir, f"{entry_id} {asset_id}")
                files, total = payload_summary(entries)
                if files != len(PACK_FILES) or total <= 0:
                    fail(f"{asset_id}: invalid payload summary files={files} bytes={total}")
                rebuilt = tmp / f"rebuilt-{archive}"
                rebuilt_sha, rebuilt_size = write_deterministic_tar_gz(rebuilt, entries)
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
                "engine": "tremola",
                "recipe": metadata.TREMOLA_VOICE_DATA_BUILD_RECIPE,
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
    rel.add_argument("--pack-dir", required=True, type=Path, help="directory with the 15 Tremola pack files")
    rel.add_argument("--pack", default="full", help="voice pack id (default: full)")
    rel.add_argument("--out", required=True, type=Path)
    rel.add_argument("--version", default=metadata.TREMOLA_VOICE_ASSET_VERSION)
    rel.add_argument("--tag", default=metadata.TREMOLA_VOICE_SOURCE_REVISION)
    rel.add_argument("--force", action="store_true")
    cat = sub.add_parser("build-catalog", help="fetch/verify pinned packs and build catalog data assets")
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=metadata.TREMOLA_VOICE_LOCK_ENTRY)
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
                pack_dir=args.pack_dir,
                out=args.out,
                version=args.version,
                tag=args.tag,
                pack=args.pack,
                force=args.force,
            )
            print(f"built Tremola voice pack release assets: {out}")
        else:
            out = build_catalog(
                lock=args.lock,
                entry_id=args.entry,
                out=args.out,
                cache_dir=args.cache_dir,
                release_dir=args.release_dir,
                force=args.force,
            )
            print(f"built Tremola catalog voice data assets: {out}")
    except (DataAssetError, resolver.ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
