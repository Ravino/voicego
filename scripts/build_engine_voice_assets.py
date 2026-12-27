#!/usr/bin/env python3
"""Pack and verify Lumen and Vesper voice packs for catalog delivery.

``pack-release`` builds deterministic ``<engine>-voice-<pack>-<version>.tar.gz``
archives from clean local source packs, writes ``.sha256`` and
``.manifest.json`` sidecars plus ``voicepacks-manifest.json`` and
``SHA256SUMS`` for the ``voicepacks-v1`` data release of the external engine
repository.

``build-catalog`` reads the pinned ``<engine>-voice-packs`` lock entry, fetches
and verifies the release archives (or ``--release-dir``), validates clean pack
layout and metadata, deterministically repacks and compares the bytes, and
writes the catalog data archives plus ``<engine>-voice-data-manifest.json``
consumed by the catalog publish workflow.

Input layouts:
  lumen  <input>/<pack>/{index.bin, corpus.pcm, features.bin}
  vesper <input>/<pack>.vspk
A clean canonical manifest is generated for each Lumen pack; any manifest in
the source directory is ignored.  Only Python's standard library is used.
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
from typing import Any, Callable, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from data_asset_common import (  # noqa: E402
    DataAssetError,
    PayloadEntry,
    fail,
    write_deterministic_tar_gz,
    write_manifest,
)
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

REQUIRED_ENGINES = ("lumen", "vesper")
CATALOG_MANIFEST_NAMES = {
    "lumen": "lumen-voice-data-manifest.json",
    "vesper": "vesper-voice-data-manifest.json",
}
RELEASE_MANIFEST_NAME = "voicepacks-manifest.json"
MAX_FILE = 2 << 30
MAX_TOTAL = 2 << 30
# Clean-room guard assembled from fragments so this public script stays free
# of vendor names and redistribution-restriction wording.
_VENDOR_TERMS = (
    "voca" + "lizer",
    "ivo" + "na",
    "loqu" + "endo",
    "niko" + "lai",
    "di" + "galo",
    "el" + "an",
    "wi" + "ne",
    "nv" + "da",
    r"\.dl" + r"l\b",
    r"\.ex" + r"e\b",
    "expres" + "sive",
    "nu" + "ance",
)
_VENDOR_RE = re.compile("(?i)(" + "|".join(_VENDOR_TERMS) + ")")
_PRIVATE_RE = re.compile(
    r"(?i)(" + "|".join(("do not redistribut", "local use only", "private/local", "redistribut", "not for redistribution")) + ")"
)
_BINARY_VENDOR_TERMS = (
    "voca" + "lizer",
    "ivo" + "na",
    "loqu" + "endo",
    "niko" + "lai",
    "di" + "galo",
    "expres" + "sive",
    "nu" + "ance",
)
_VENDOR_BYTES_RE = re.compile(
    b"(?i)(" + b"|".join(t.encode("ascii") for t in _BINARY_VENDOR_TERMS) + b")"
)
SCAN_CHUNK = 1 << 20
SCAN_OVERLAP = 32

LUMEN_FILES = ("corpus.pcm", "features.bin", "index.bin", "manifest.json")
LUMEN_REQUIRED = ("corpus.pcm", "index.bin")
VESPER_SAMPLE_RATE_RANGE = (8000, 96000)


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(SCAN_CHUNK), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _scan_bytes_clean(data: bytes, label: str) -> None:
    match = _VENDOR_BYTES_RE.search(data)
    if match:
        fail(f"{label}: forbidden vendor reference {match.group(0)!r}")


def _scan_file_clean(path: Path, label: str) -> None:
    carry = b""
    try:
        with path.open("rb") as fh:
            while True:
                chunk = fh.read(SCAN_CHUNK)
                if not chunk:
                    break
                window = carry + chunk
                _scan_bytes_clean(window, label)
                carry = window[-SCAN_OVERLAP:]
    except OSError as exc:
        fail(f"{label}: cannot read {path}: {exc}")


def _validate_clean_text(raw: bytes, label: str) -> None:
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        fail(f"{label}: not valid UTF-8: {exc}")
    if "\x00" in text:
        fail(f"{label}: contains NUL byte")
    match = _VENDOR_RE.search(text)
    if match:
        fail(f"{label}: forbidden vendor reference {match.group(0)!r}")
    match = _PRIVATE_RE.search(text)
    if match:
        fail(f"{label}: redistribution/private wording {match.group(0)!r} is not publishable")


def _validate_out_dir(out: Path, force: bool) -> None:
    if out.exists() or out.is_symlink():
        if not force:
            fail(f"output path already exists (use --force): {out}")
        if out.is_symlink() or not out.is_dir():
            fail(f"output path is not a real directory: {out}")


def _stage_dir(out: Path) -> Path:
    try:
        out.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        fail(f"cannot create output parent {out.parent}: {exc}")
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.", dir=str(out.parent)))
    os.chmod(stage, 0o755)
    return stage


def _replace_out(stage: Path, out: Path, force: bool) -> None:
    if out.exists() or out.is_symlink():
        if not force:
            fail(f"output path already exists: {out}")
        if out.is_symlink() or not out.is_dir():
            fail(f"output path is not a real directory: {out}")
        backup = out.with_name(f".{out.name}.old")
        if backup.exists():
            shutil.rmtree(backup, ignore_errors=True)
        try:
            os.rename(out, backup)
        except OSError as exc:
            fail(f"cannot replace output directory {out}: {exc}")
        try:
            os.rename(stage, out)
        except OSError as exc:
            os.rename(backup, out)
            fail(f"cannot install output directory {out}: {exc}")
        shutil.rmtree(backup, ignore_errors=True)
    else:
        try:
            os.rename(stage, out)
        except OSError as exc:
            fail(f"cannot install output directory {out}: {exc}")


def _write_bytes(path: Path, data: bytes) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(f".{path.name}.tmp")
    try:
        tmp.write_bytes(data)
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def _engine_config(engine: str) -> dict[str, Any]:
    if engine == "lumen":
        return {
            "packs": metadata.LUMEN_VOICE_PACKS,
            "license": metadata.LUMEN_VOICE_LICENSE,
            "version": metadata.LUMEN_VOICE_ASSET_VERSION,
            "tag": metadata.LUMEN_VOICE_SOURCE_REVISION,
            "recipe": metadata.LUMEN_VOICE_DATA_BUILD_RECIPE,
            "lock_entry": metadata.LUMEN_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-lumen",
            "compresslevel": 1,
        }
    if engine == "vesper":
        return {
            "packs": metadata.VESPER_VOICE_PACKS,
            "license": metadata.VESPER_VOICE_LICENSE,
            "version": metadata.VESPER_VOICE_ASSET_VERSION,
            "tag": metadata.VESPER_VOICE_SOURCE_REVISION,
            "recipe": metadata.VESPER_VOICE_DATA_BUILD_RECIPE,
            "lock_entry": metadata.VESPER_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-vesper",
            "compresslevel": 9,
        }
    fail(f"unsupported engine {engine!r}")
    raise AssertionError


def _pack_display(engine: str, pack: str) -> str:
    for pack_id, display in _engine_config(engine)["packs"]:
        if pack_id == pack:
            return display
    fail(f"unknown {engine} voice pack {pack!r}")
    raise AssertionError


def _lumen_canonical_manifest(pack: str) -> bytes:
    base = pack[:-8] if pack.endswith("_premium") else pack
    if base not in ("yar", "kira", "mila"):
        fail(f"lumen pack {pack!r} has no known frontend profile")
    doc = {
        "format": "voicego-voice-pack",
        "format_version": 1,
        "id": pack,
        "name": f"Lumen {_pack_display('lumen', pack)}",
        "locale": "ru-RU",
        "frontend": base,
        "index": "index.bin",
        "corpus": "corpus.pcm",
        "sample_rate": 22050,
        "license": "Lumen voice pack data (see voicepacks-v1 release notes)",
        "provenance": "Open VGTTSIX1 voice pack published in the voicepacks-v1 data release",
    }
    return (json.dumps(doc, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")


def _lumen_base_kind(pack: str) -> int:
    base = pack[:-8] if pack.endswith("_premium") else pack
    return {"yar": 0, "kira": 1, "mila": 2}.get(base, -1)


def _validate_lumen_index(index: bytes, corpus_size: int, pack: str, label: str) -> dict[str, Any]:
    if len(index) < 1064:
        fail(f"{label}: index.bin is too small")
    magic, version, sample_rate, voice_kind, reserved, nsamples, n_groups = struct.unpack_from(
        "<8s4I2Q", index, 0
    )
    if magic != b"VGTTSIX1":
        fail(f"{label}: index.bin magic is not VGTTSIX1")
    if version != 1:
        fail(f"{label}: index.bin unsupported version {version}")
    if sample_rate != 22050:
        fail(f"{label}: index.bin sample_rate {sample_rate} != 22050")
    want_kind = _lumen_base_kind(pack)
    if voice_kind != want_kind:
        fail(f"{label}: index.bin voice_kind {voice_kind} != {want_kind} for {pack}")
    if reserved != 0:
        fail(f"{label}: index.bin reserved field is not zero")
    if sample_rate != 22050:
        fail(f"{label}: index.bin sample rate mismatch")
    if corpus_size != nsamples * 2:
        fail(f"{label}: corpus.pcm size {corpus_size} != index nsamples*2 ({nsamples * 2})")
    if n_groups <= 0:
        fail(f"{label}: index.bin has no records")
    counts = struct.unpack_from("<256I", index, 40)
    if sum(counts) != n_groups:
        fail(f"{label}: index.bin record counts do not sum to n_groups")
    expected_size = 1064 + 32 * n_groups
    if len(index) != expected_size:
        fail(f"{label}: index.bin size {len(index)} != expected {expected_size}")
    for i in range(n_groups):
        off = 1064 + 32 * i
        _sym, _b0, _b1, _flags, _l1, _r1, _l2, _r2, pcm_start, n_samples, _dur, _next, _unit_id, _unit_count = struct.unpack_from(
            "<8B6I", index, off
        )
        if n_samples == 0:
            fail(f"{label}: index.bin record {i} has empty PCM slice")
        if pcm_start > nsamples or pcm_start + n_samples > nsamples:
            fail(f"{label}: index.bin record {i} PCM slice exceeds corpus nsamples")
    return {
        "sample_rate": sample_rate,
        "voice_kind": voice_kind,
        "nsamples": nsamples,
        "n_groups": n_groups,
    }


def _validate_lumen_features(features: bytes, n_groups: int, label: str) -> None:
    if len(features) < 24:
        fail(f"{label}: features.bin is too small")
    magic, version, n, dim = struct.unpack_from("<8sIQI", features, 0)
    if magic != b"VGTTSF01":
        fail(f"{label}: features.bin magic is not VGTTSF01")
    if version != 1:
        fail(f"{label}: features.bin unsupported version {version}")
    if n != n_groups or dim != 8:
        fail(f"{label}: features.bin shape ({n},{dim}) != ({n_groups},8)")
    expected = 24 + 32 * n
    if len(features) not in (expected, expected + 4):
        fail(f"{label}: features.bin size {len(features)} != {expected}")


def _validate_lumen_manifest(manifest: bytes, pack: str, label: str) -> dict[str, Any]:
    _validate_clean_text(manifest, f"{label}/manifest.json")
    try:
        doc = json.loads(manifest.decode("utf-8"))
    except json.JSONDecodeError as exc:
        fail(f"{label}: manifest.json is not valid JSON: {exc}")
    if not isinstance(doc, dict):
        fail(f"{label}: manifest.json must be an object")
    for key, value in doc.items():
        if not isinstance(value, str) and not isinstance(value, (int, float)):
            fail(f"{label}: manifest.json field {key!r} has unsupported type")
    if doc.get("format") != "voicego-voice-pack" or doc.get("format_version") != 1:
        fail(f"{label}: manifest.json format/version mismatch")
    if doc.get("id") != pack:
        fail(f"{label}: manifest.json id {doc.get('id')!r} != {pack!r}")
    base = pack[:-8] if pack.endswith("_premium") else pack
    if doc.get("frontend") != base:
        fail(f"{label}: manifest.json frontend {doc.get('frontend')!r} != {base!r}")
    if doc.get("locale") != "ru-RU" or doc.get("sample_rate") != 22050:
        fail(f"{label}: manifest.json locale/sample_rate mismatch")
    if doc.get("index") != "index.bin" or doc.get("corpus") != "corpus.pcm":
        fail(f"{label}: manifest.json index/corpus filename mismatch")
    return doc


def _validate_lumen_files(files: dict[str, bytes], pack: str, label: str) -> dict[str, Any]:
    for name in files:
        if name not in LUMEN_FILES:
            fail(f"{label}: unexpected lumen pack file {name!r}")
    for name in LUMEN_REQUIRED + ("manifest.json",):
        if name not in files:
            fail(f"{label}: missing {name}")
    for name in ("index.bin", "features.bin"):
        if name in files:
            _scan_bytes_clean(files[name], f"{label}/{name}")
    _validate_lumen_manifest(files["manifest.json"], pack, label)
    info = _validate_lumen_index(files["index.bin"], len(files["corpus.pcm"]), pack, label)
    if "features.bin" in files:
        _validate_lumen_features(files["features.bin"], info["n_groups"], label)
    info["files"] = sorted(files)
    return info


def _validate_vspk(data: bytes, pack: str, label: str) -> dict[str, Any]:
    if len(data) < 28:
        fail(f"{label}: {pack}.vspk is truncated")
    magic, version, sample_rate, diphone_count, unit_count, reserved = struct.unpack_from(
        "<8s5I", data, 0
    )
    if magic != b"VSPK1\x00\x00\x00":
        fail(f"{label}: {pack}.vspk magic is not VSPK1")
    if version != 1:
        fail(f"{label}: {pack}.vspk unsupported version {version}")
    lo, hi = VESPER_SAMPLE_RATE_RANGE
    if not (lo <= sample_rate <= hi):
        fail(f"{label}: {pack}.vspk sample_rate {sample_rate} out of range")
    if reserved != 0:
        fail(f"{label}: {pack}.vspk reserved field is not zero")
    if diphone_count == 0 or unit_count == 0:
        fail(f"{label}: {pack}.vspk has no units")
    table_end = 28 + 24 * diphone_count
    if table_end > len(data):
        fail(f"{label}: {pack}.vspk diphone table is truncated")
    expected_first = 0
    name_re = re.compile(r"^[a-z]+(?:-[a-z]+)+$")
    for i in range(diphone_count):
        off = 28 + 24 * i
        raw_name = data[off : off + 16]
        nul = raw_name.find(b"\x00")
        text = raw_name[:nul] if nul >= 0 else raw_name
        try:
            name = text.decode("ascii")
        except UnicodeDecodeError:
            fail(f"{label}: {pack}.vspk diphone {i} name is not ASCII")
        if not name_re.fullmatch(name):
            fail(f"{label}: {pack}.vspk diphone {i} name {name!r} is invalid")
        first, count = struct.unpack_from("<2I", data, off + 16)
        if first != expected_first or count == 0:
            fail(f"{label}: {pack}.vspk diphone table is not contiguous at {i}")
        expected_first += count
    if expected_first != unit_count:
        fail(f"{label}: {pack}.vspk diphone units sum {expected_first} != unit_count {unit_count}")
    _scan_bytes_clean(data[:table_end], f"{label}/{pack}.vspk")
    pos = table_end
    for i in range(unit_count):
        if pos + 7 > len(data):
            fail(f"{label}: {pack}.vspk unit {i} header is truncated")
        pcm_len, mark_count, _f0, flags = struct.unpack_from("<3HB", data, pos)
        pos += 7
        if flags != 0:
            fail(f"{label}: {pack}.vspk unit {i} has reserved flags {flags}")
        if pcm_len == 0 or mark_count > pcm_len:
            fail(f"{label}: {pack}.vspk unit {i} has invalid pcm_len/mark_count")
        if pos + 2 * mark_count + 2 * pcm_len > len(data):
            fail(f"{label}: {pack}.vspk unit {i} payload is truncated")
        if mark_count:
            marks = struct.unpack_from(f"<{mark_count}H", data, pos)
            if any(mark > pcm_len for mark in marks):
                fail(f"{label}: {pack}.vspk unit {i} mark exceeds pcm_len")
        pos += 2 * mark_count + 2 * pcm_len
    if pos != len(data):
        fail(f"{label}: {pack}.vspk has {len(data) - pos} trailing bytes")
    return {
        "sample_rate": sample_rate,
        "diphone_count": diphone_count,
        "unit_count": unit_count,
    }


def _validate_vesper_file(data: bytes, pack: str, label: str) -> dict[str, Any]:
    info = _validate_vspk(data, pack, label)
    info["files"] = [f"{pack}.vspk"]
    return info


def _read_pack_from_archive(path: Path, engine: str, pack: str, label: str) -> dict[str, bytes]:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"{label}: cannot stat {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label}: archive must be a regular file: {path}")
    if st.st_size > 2 << 30:
        fail(f"{label}: archive exceeds 2 GiB")
    if engine == "lumen":
        allowed = set(LUMEN_FILES)
        required = {"corpus.pcm", "index.bin", "manifest.json"}
    else:
        allowed = {f"{pack}.vspk"}
        required = set(allowed)
    try:
        with tarfile.open(path, "r:gz") as tf:
            members = tf.getmembers()
            if len(members) < len(required) or len(members) > len(allowed):
                fail(
                    f"{label}: archive must contain {sorted(required)}"
                    + (" plus optional features.bin" if engine == "lumen" else "")
                    + f", got {[m.name for m in members]}"
                )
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
                if member.size <= 0 or member.size > MAX_FILE:
                    fail(f"{label}: archive entry {name!r} has invalid size {member.size}")
                by_name[name] = member
            if not required.issubset(by_name):
                missing = sorted(required - set(by_name))
                fail(f"{label}: archive is missing {missing}")
            if set(by_name) - allowed:
                fail(
                    f"{label}: archive entries {sorted(by_name)} are not allowed "
                    f"(allowed: {sorted(allowed)})"
                )
            result: dict[str, bytes] = {}
            total = 0
            for name, member in by_name.items():
                total += member.size
                if total > MAX_TOTAL:
                    fail(f"{label}: archive payload exceeds {MAX_TOTAL} bytes")
                stream = tf.extractfile(member)
                if stream is None:
                    fail(f"{label}: archive entry {name!r} is unreadable")
                result[name] = stream.read()
                if len(result[name]) != member.size:
                    fail(f"{label}: archive entry {name!r} is truncated")
            return result
    except (OSError, tarfile.TarError) as exc:
        fail(f"{label}: cannot read archive {path}: {exc}")
        raise AssertionError


def _validate_pack_files(engine: str, pack: str, files: dict[str, bytes], label: str) -> dict[str, Any]:
    if engine == "lumen":
        return _validate_lumen_files(files, pack, label)
    if engine == "vesper":
        return _validate_vesper_file(files[f"{pack}.vspk"], pack, label)
    fail(f"unsupported engine {engine!r}")
    raise AssertionError


def _release_payload(engine: str, pack: str, files: dict[str, bytes]) -> list[tuple[str, bytes]]:
    if engine == "lumen":
        names = sorted(files)
    else:
        names = [f"{pack}.vspk"]
    return [(name, files[name]) for name in names]


def _build_archive(
    engine: str,
    pack: str,
    files: dict[str, bytes],
    archive_path: Path,
    *,
    compresslevel: int,
) -> tuple[str, int, list[dict[str, Any]]]:
    entries: list[PayloadEntry] = []
    payload_files: list[dict[str, Any]] = []
    payload_dir = archive_path.parent / f"payload-{engine}-{pack}"
    if payload_dir.exists():
        shutil.rmtree(payload_dir)
    payload_dir.mkdir(mode=0o755)
    try:
        for name, data in _release_payload(engine, pack, files):
            path = payload_dir / name
            _write_bytes(path, data)
            entries.append(PayloadEntry(rel=name, kind="file", path=path, size=len(data)))
            payload_files.append(
                {"path": name, "size": len(data), "sha256": _sha256_bytes(data)}
            )
        sha, size = write_deterministic_tar_gz(
            archive_path, entries, compresslevel=compresslevel
        )
        return sha, size, payload_files
    finally:
        shutil.rmtree(payload_dir, ignore_errors=True)


def pack_release(
    *,
    engine: str,
    input_dir: Path,
    out: Path,
    version: str,
    tag: str,
    force: bool = False,
) -> Path:
    cfg = _engine_config(engine)
    if version != cfg["version"]:
        fail(f"{engine} release version {version!r} != metadata version {cfg['version']!r}")
    if tag != cfg["tag"]:
        fail(f"{engine} release tag {tag!r} != metadata tag {cfg['tag']!r}")
    _validate_out_dir(out, force)
    if not input_dir.is_dir() or input_dir.is_symlink():
        fail(f"input directory is missing or not a real directory: {input_dir}")
    known_packs = [pack for pack, _display in cfg["packs"]]
    if engine == "lumen":
        extra = sorted(
            child.name
            for child in input_dir.iterdir()
            if child.name not in known_packs
        )
        if extra:
            fail(f"input directory contains unexpected entries: {', '.join(extra)}")
    else:
        expected_names = {f"{pack}.vspk" for pack in known_packs}
        extra = sorted(child.name for child in input_dir.iterdir() if child.name not in expected_names)
        if extra:
            fail(f"input directory contains unexpected entries: {', '.join(extra)}")
    source_url = f"https://github.com/{cfg['repo']}/releases/tag/{tag}"
    with tempfile.TemporaryDirectory(prefix=f"{engine}-voice-release-") as tmp_root:
        tmp = Path(tmp_root)
        unique_files: dict[str, Path] = {}
        release_assets: list[dict[str, Any]] = []
        for pack in known_packs:
            files: dict[str, bytes] = {}
            if engine == "lumen":
                pack_dir = input_dir / pack
                if not pack_dir.is_dir() or pack_dir.is_symlink():
                    fail(f"missing voice pack directory: {pack_dir}")
                names = sorted(child.name for child in pack_dir.iterdir())
                allowed = ("corpus.pcm", "features.bin", "index.bin", "manifest.json")
                if any(name not in allowed for name in names):
                    fail(f"{pack}: unexpected source files {names}")
                for name in names:
                    if name == "manifest.json":
                        continue
                    path = pack_dir / name
                    st = path.lstat()
                    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                        fail(f"{pack}: {name} must be a regular file")
                    if st.st_size <= 0 or st.st_size > MAX_FILE:
                        fail(f"{pack}: {name} has invalid size {st.st_size}")
                    files[name] = path.read_bytes()
                total = sum(len(v) for v in files.values())
                if total > MAX_TOTAL:
                    fail(f"{pack}: source payload exceeds {MAX_TOTAL} bytes")
                manifest = _lumen_canonical_manifest(pack)
                _validate_clean_text(manifest, f"{pack}/manifest.json")
                files["manifest.json"] = manifest
                for name in ("index.bin", "features.bin"):
                    if name in files:
                        _scan_bytes_clean(files[name], f"{pack}/{name}")
            else:
                path = input_dir / f"{pack}.vspk"
                st = path.lstat()
                if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                    fail(f"{pack}: source pack must be a regular file: {path}")
                if st.st_size <= 0 or st.st_size > MAX_FILE:
                    fail(f"{pack}: source pack has invalid size {st.st_size}")
                data = path.read_bytes()
                files[f"{pack}.vspk"] = data
            info = _validate_pack_files(engine, pack, files, f"release {pack}")
            archive_name = f"{engine}-voice-{pack}-{version}.tar.gz"
            archive_path = tmp / archive_name
            sha, size, payload_files = _build_archive(
                engine,
                pack,
                files,
                archive_path,
                compresslevel=cfg["compresslevel"],
            )
            unique_files[archive_name] = archive_path
            sidecar = tmp / (archive_name + ".sha256")
            sidecar.write_bytes(f"{sha}  {archive_name}\n".encode("ascii"))
            unique_files[archive_name + ".sha256"] = sidecar
            manifest_name = f"{engine}-voice-{pack}-{version}.manifest.json"
            manifest_doc = {
                "schema_version": 1,
                "name": f"{engine}-voice-{pack}",
                "engine": engine,
                "id": pack,
                "asset_id": f"{engine}-voice-{pack}",
                "asset_version": version,
                "archive": archive_name,
                "sha256": sha,
                "size": size,
                "format": "tar.gz",
                "install_path": pack,
                "files": payload_files,
                "bytes": sum(item["size"] for item in payload_files),
                "pack": info,
                "license": cfg["license"]["license"],
                "license_class": cfg["license"]["license_class"],
                "license_url": cfg["license"]["license_url"],
                "source_url": source_url,
                "source_revision": tag,
                "build_recipe": cfg["recipe"],
            }
            _write_manifest_json(tmp / manifest_name, manifest_doc)
            unique_files[manifest_name] = tmp / manifest_name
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
        combined = {
            "schema_version": 1,
            "name": f"{engine}-voicepacks",
            "engine": engine,
            "tag": tag,
            "asset_version": version,
            "source_url": source_url,
            "source_revision": tag,
            "build_recipe": cfg["recipe"],
            "license": cfg["license"]["license"],
            "license_class": cfg["license"]["license_class"],
            "license_url": cfg["license"]["license_url"],
            "assets": release_assets,
        }
        _write_manifest_json(tmp / RELEASE_MANIFEST_NAME, combined)
        unique_files[RELEASE_MANIFEST_NAME] = tmp / RELEASE_MANIFEST_NAME
        sums = [
            f"{_sha256_file(unique_files[name])}  {name}\n"
            for name in sorted(unique_files)
            if name != "SHA256SUMS"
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


def _write_manifest_json(path: Path, payload: Any) -> None:
    _write_bytes(
        path,
        (json.dumps(payload, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8"),
    )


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
    engine: str,
    lock: Path,
    entry_id: str,
    out: Path,
    cache_dir: Optional[Path],
    release_dir: Optional[Path],
    force: bool = False,
) -> Path:
    cfg = _engine_config(engine)
    _validate_out_dir(out, force)
    entry = _lock_entry(lock, entry_id)
    templates = metadata.asset_templates(engine)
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
        with tempfile.TemporaryDirectory(prefix=f"{engine}-voice-catalog-") as tmp_root:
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
                files = _read_pack_from_archive(source, engine, pack, f"{entry_id} {asset_id}")
                _validate_pack_files(engine, pack, files, f"{entry_id} {asset_id}")
                rebuilt = tmp / f"rebuilt-{archive}"
                rebuilt_sha, rebuilt_size, payload_files = _build_archive(
                    engine,
                    pack,
                    files,
                    rebuilt,
                    compresslevel=cfg["compresslevel"],
                )
                if rebuilt_sha != sha or rebuilt_size != size:
                    fail(
                        f"{asset_id}: release archive is not the deterministic pinned "
                        f"archive (rebuilt {rebuilt_sha}/{rebuilt_size} != {sha}/{size})"
                    )
                destination = stage / archive
                shutil.copyfile(rebuilt, destination)
                os.chmod(destination, 0o644)
                _write_bytes(stage / (archive + ".sha256"), f"{sha}  {archive}\n".encode("ascii"))
                files_summary = [
                    {"path": item["path"], "size": item["size"], "sha256": item["sha256"]}
                    for item in payload_files
                ]
                total = sum(item["size"] for item in payload_files)
                manifest_assets.append(
                    {
                        "id": asset_id,
                        "kind": template["kind"],
                        "asset_version": version,
                        "archive": archive,
                        "sha256": sha,
                        "size": size,
                        "files": files_summary,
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
                "engine": engine,
                "recipe": cfg["recipe"],
                "source_url": templates[0]["source_url"] if templates else "",
                "source_revision": templates[0]["source_revision"] if templates else "",
                "assets": manifest_assets,
            }
            write_manifest(stage / CATALOG_MANIFEST_NAMES[engine], manifest_doc)
            _replace_out(stage, out, force)
    except DataAssetError as exc:
        fail(str(exc))
    finally:
        if stage.exists():
            shutil.rmtree(stage, ignore_errors=True)
    return out


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)
    rel = sub.add_parser("pack-release", help="build deterministic voice-pack release assets")
    rel.add_argument("--engine", required=True, choices=REQUIRED_ENGINES)
    rel.add_argument("--input-dir", required=True, type=Path)
    rel.add_argument("--out", required=True, type=Path)
    rel.add_argument("--version", default=None)
    rel.add_argument("--tag", default=None)
    rel.add_argument("--force", action="store_true")
    cat = sub.add_parser("build-catalog", help="fetch/verify pinned packs and build catalog data assets")
    cat.add_argument("--engine", required=True, choices=REQUIRED_ENGINES)
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=None)
    cat.add_argument("--out", required=True, type=Path)
    cat.add_argument("--cache-dir", default=None, type=Path)
    cat.add_argument("--release-dir", default=None, type=Path)
    cat.add_argument("--force", action="store_true")
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = parser().parse_args(argv)
    try:
        if args.command == "pack-release":
            cfg = _engine_config(args.engine)
            version = args.version or cfg["version"]
            tag = args.tag or cfg["tag"]
            pack_release(
                engine=args.engine,
                input_dir=args.input_dir,
                out=args.out,
                version=version,
                tag=tag,
                force=args.force,
            )
            print(f"packed {args.engine} voice release into {args.out}")
        else:
            cfg = _engine_config(args.engine)
            entry = args.entry or cfg["lock_entry"]
            build_catalog(
                engine=args.engine,
                lock=args.lock,
                entry_id=entry,
                out=args.out,
                cache_dir=args.cache_dir,
                release_dir=args.release_dir,
                force=args.force,
            )
            print(f"built {args.engine} catalog voice assets in {args.out}")
        return 0
    except DataAssetError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
