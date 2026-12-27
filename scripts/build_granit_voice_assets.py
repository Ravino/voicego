#!/usr/bin/env python3
"""Pack and verify Granit Miron voice packs for catalog delivery.

Two subcommands are supported:

``pack-release``
    Read clean user-supplied VGV1 packs (``<input>/<pack>/pack.ini`` +
    ``voice.vgv``), validate their metadata, build deterministic release
    archives named ``granit-voice-<pack>-<version>.tar.gz`` with ``.sha256``
    sidecars and per-pack ``.manifest.json`` files, plus a combined
    ``voicepacks-manifest.json`` and ``SHA256SUMS``.  This output is uploaded to
    the ``Ravino/voicego-engine-granit`` ``voicepacks-v1`` release.

``build-catalog``
    Read the pinned ``granit-voice-packs`` lock entry, fetch the release
    archives through the content-addressed cache (or ``--release-dir`` for a
    local release copy), verify their pinned SHA-256/size and clean metadata,
    deterministically repack and compare the bytes, then write the catalog
    data archives, sidecars and ``granit-voice-data-manifest.json`` consumed by
    the catalog publish workflow.

The voice packs are data-only catalog assets installed under the engine's
``data_path`` as ``<pack>/pack.ini`` + ``<pack>/voice.vgv``.  They are never
bundled into the plugin archive and never committed to git.  Only Python's
standard library is used.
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

PACK_FILES = ("pack.ini", "voice.vgv")
CATALOG_MANIFEST_NAME = "granit-voice-data-manifest.json"
RELEASE_MANIFEST_NAME = "voicepacks-manifest.json"
REQUIRED_PACK_KEYS = (
    "id",
    "name",
    "language",
    "format",
    "audio",
    "version",
    "sample_rate",
    "license",
    "description",
)
# Clean-room guard: no vendor TTS names or redistribution restrictions may
# appear in published pack metadata or payload text.  The terms are assembled
# from fragments so this public script itself stays free of vendor names.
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
)
VENDOR_RE = re.compile("(?i)(" + "|".join(_VENDOR_TERMS) + ")")
PRIVATE_RE = re.compile(r"(?i)(do not redistribute|local use only|private/local|redistribut)")
ASCII_RUN_RE = re.compile(rb"[\x20-\x7e]{4,}")
MAX_PACK_FILES = 16
MAX_PACK_BYTES = 64 << 20
MAX_VGV_BYTES = 48 << 20


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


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


def _parse_pack_ini(text: str, label: str) -> dict[str, str]:
    values: dict[str, str] = {}
    section = None
    for lineno, raw_line in enumerate(text.splitlines(), 1):
        line = raw_line.strip()
        if not line or line.startswith(("#", ";")):
            continue
        if line.startswith("[") and line.endswith("]"):
            section = line[1:-1].strip()
            continue
        if section != "pack" or "=" not in line:
            fail(f"{label}: invalid pack.ini line {lineno}: {raw_line!r}")
        key, value = line.split("=", 1)
        key = key.strip()
        value = value.strip()
        if not key or key in values:
            fail(f"{label}: duplicate or empty pack.ini key at line {lineno}")
        values[key] = value
    missing = [key for key in REQUIRED_PACK_KEYS if not values.get(key)]
    if missing:
        fail(f"{label}: pack.ini missing required keys: {', '.join(missing)}")
    return values


def _validate_clean_text(raw: bytes, label: str) -> None:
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


def _validate_clean_payload(pack: str, voice: bytes, label: str) -> None:
    if len(voice) > MAX_VGV_BYTES:
        fail(f"{label}: voice.vgv is too large ({len(voice)} bytes)")
    if not voice.startswith(b"VGV1"):
        fail(f"{label}: voice.vgv does not start with the VGV1 magic")
    for run in ASCII_RUN_RE.finditer(voice):
        match = VENDOR_RE.search(run.group(0).decode("ascii", "ignore"))
        if match:
            fail(f"{label}: voice.vgv contains forbidden vendor string {match.group(0)!r}")


def _expected_sample_rate(pack: str) -> int:
    for pack_id, _display, sample_rate in metadata.GRANIT_VOICE_PACKS:
        if pack_id == pack:
            return sample_rate
    fail(f"unknown Granit voice pack {pack!r}")


def _validate_pack_files(pack: str, ini_bytes: bytes, voice_bytes: bytes, label: str) -> dict[str, Any]:
    _validate_clean_text(ini_bytes, f"{label}/pack.ini")
    fields = _parse_pack_ini(ini_bytes.decode("utf-8"), label)
    if fields["id"] != pack:
        fail(f"{label}: pack.ini id {fields['id']!r} != {pack!r}")
    if fields["language"] != "ru":
        fail(f"{label}: pack.ini language {fields['language']!r} != 'ru'")
    if fields["format"] != "vgv1":
        fail(f"{label}: pack.ini format {fields['format']!r} != 'vgv1'")
    if fields["audio"] != "voice.vgv":
        fail(f"{label}: pack.ini audio {fields['audio']!r} != 'voice.vgv'")
    try:
        rate = int(fields["sample_rate"])
    except ValueError:
        fail(f"{label}: pack.ini sample_rate {fields['sample_rate']!r} is not an integer")
    expected_rate = _expected_sample_rate(pack)
    if rate != expected_rate:
        fail(f"{label}: pack.ini sample_rate {rate} != expected {expected_rate}")
    if not voice_bytes:
        fail(f"{label}: voice.vgv is empty")
    _validate_clean_payload(pack, voice_bytes, label)
    return {"fields": fields, "sample_rate": rate}


def _payload_entries(tmp: Path) -> list[PayloadEntry]:
    entries = collect_payload(tmp, reject_native=True)
    names = [entry.rel for entry in entries if entry.kind == "file"]
    if sorted(names) != list(PACK_FILES):
        fail(f"pack payload must contain exactly {', '.join(PACK_FILES)}, got {names}")
    return entries


def _read_pack_archive(path: Path, pack: str, label: str) -> tuple[bytes, bytes]:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"{label}: cannot stat {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label}: archive must be a regular file: {path}")
    try:
        with tarfile.open(path, "r:gz") as tf:
            members = tf.getmembers()
            if len(members) != 2:
                fail(
                    f"{label}: archive must contain exactly {', '.join(PACK_FILES)}, "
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
                if member.size <= 0 or member.size > MAX_PACK_BYTES:
                    fail(f"{label}: archive entry {name!r} has invalid size {member.size}")
                by_name[name] = member
            if sorted(by_name) != list(PACK_FILES):
                fail(f"{label}: archive entries {sorted(by_name)} != {list(PACK_FILES)}")
            ini = tf.extractfile(by_name["pack.ini"])
            voice = tf.extractfile(by_name["voice.vgv"])
            if ini is None or voice is None:
                fail(f"{label}: archive payload is missing a required file")
            return ini.read(), voice.read()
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


def pack_release(
    *,
    input_dir: Path,
    out: Path,
    version: str,
    tag: str,
    force: bool = False,
) -> Path:
    _validate_out_dir(out, force)
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
        fail(f"release version {version!r} must be a semver triple")
    if not input_dir.is_dir() or input_dir.is_symlink():
        fail(f"input directory is missing or not a real directory: {input_dir}")
    source_url = f"https://github.com/Ravino/voicego-engine-granit/releases/tag/{tag}"
    known_packs = [pack for pack, _display, _rate in metadata.GRANIT_VOICE_PACKS]
    extra = sorted(
        child.name
        for child in input_dir.iterdir()
        if child.name not in known_packs
    )
    if extra:
        fail(f"input directory contains unexpected entries: {', '.join(extra)}")
    with tempfile.TemporaryDirectory(prefix="granit-voice-release-") as tmp_root:
        tmp_root_path = Path(tmp_root)
        unique_files: dict[str, Path] = {}
        release_assets: list[dict[str, Any]] = []
        for pack in known_packs:
            pack_dir = input_dir / pack
            if not pack_dir.is_dir() or pack_dir.is_symlink():
                fail(f"missing voice pack directory: {pack_dir}")
            names = sorted(child.name for child in pack_dir.iterdir())
            if names != list(PACK_FILES):
                fail(f"{pack} directory must contain exactly {list(PACK_FILES)}, got {names}")
            ini_path = pack_dir / "pack.ini"
            voice_path = pack_dir / "voice.vgv"
            for path in (ini_path, voice_path):
                st = path.lstat()
                if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                    fail(f"{pack}: {path.name} must be a regular file")
            ini_bytes = ini_path.read_bytes()
            voice_bytes = voice_path.read_bytes()
            info = _validate_pack_files(pack, ini_bytes, voice_bytes, f"release {pack}")
            entries: list[PayloadEntry] = []
            for name, data in (("pack.ini", ini_bytes), ("voice.vgv", voice_bytes)):
                payload_path = tmp_root_path / f"{pack}-{name}"
                payload_path.write_bytes(data)
                entries.append(PayloadEntry(rel=name, kind="file", path=payload_path, size=len(data)))
            archive_name = f"granit-voice-{pack}-{version}.tar.gz"
            archive_path = tmp_root_path / archive_name
            sha, size = write_deterministic_tar_gz(archive_path, entries)
            unique_files[archive_name] = archive_path
            sidecar_path = tmp_root_path / (archive_name + ".sha256")
            sidecar_path.write_bytes(f"{sha}  {archive_name}\n".encode("ascii"))
            unique_files[archive_name + ".sha256"] = sidecar_path
            manifest_name = f"granit-voice-{pack}-{version}.manifest.json"
            manifest_doc = {
                "schema_version": 1,
                "name": f"granit-voice-{pack}",
                "engine": "granit",
                "id": pack,
                "asset_id": f"granit-voice-{pack}",
                "asset_version": version,
                "archive": archive_name,
                "sha256": sha,
                "size": size,
                "format": "tar.gz",
                "install_path": pack,
                "files": [
                    {
                        "path": "pack.ini",
                        "size": len(ini_bytes),
                        "sha256": _sha256_bytes(ini_bytes),
                    },
                    {
                        "path": "voice.vgv",
                        "size": len(voice_bytes),
                        "sha256": _sha256_bytes(voice_bytes),
                    },
                ],
                "bytes": len(ini_bytes) + len(voice_bytes),
                "pack": info,
                "license": metadata.GRANIT_VOICE_LICENSE["license"],
                "license_class": metadata.GRANIT_VOICE_LICENSE["license_class"],
                "license_url": metadata.GRANIT_VOICE_LICENSE["license_url"],
                "source_url": source_url,
                "source_revision": tag,
                "build_recipe": metadata.GRANIT_VOICE_DATA_BUILD_RECIPE,
            }
            manifest_path = tmp_root_path / manifest_name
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
        combined = {
            "schema_version": 1,
            "name": "granit-voicepacks",
            "engine": "granit",
            "tag": tag,
            "asset_version": version,
            "source_url": source_url,
            "source_revision": tag,
            "build_recipe": metadata.GRANIT_VOICE_DATA_BUILD_RECIPE,
            "license": metadata.GRANIT_VOICE_LICENSE["license"],
            "license_class": metadata.GRANIT_VOICE_LICENSE["license_class"],
            "license_url": metadata.GRANIT_VOICE_LICENSE["license_url"],
            "assets": release_assets,
        }
        combined_path = tmp_root_path / RELEASE_MANIFEST_NAME
        combined_path.write_bytes(
            (json.dumps(combined, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")
        )
        unique_files[RELEASE_MANIFEST_NAME] = combined_path
        sums = [
            f"{_sha256_file(unique_files[name])}  {name}\n"
            for name in sorted(unique_files)
        ]
        sums_path = tmp_root_path / "SHA256SUMS"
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
    templates = metadata.asset_templates("granit")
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
        with tempfile.TemporaryDirectory(prefix="granit-voice-catalog-") as tmp_root:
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
                ini_bytes, voice_bytes = _read_pack_archive(source, pack, f"{entry_id} {asset_id}")
                _validate_pack_files(pack, ini_bytes, voice_bytes, f"{entry_id} {asset_id}")
                payload_dir = tmp / pack
                payload_dir.mkdir(mode=0o755)
                (payload_dir / "pack.ini").write_bytes(ini_bytes)
                (payload_dir / "voice.vgv").write_bytes(voice_bytes)
                entries = _payload_entries(payload_dir)
                files, total = payload_summary(entries)
                if files != 2 or total <= 0:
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
                "engine": "granit",
                "recipe": metadata.GRANIT_VOICE_DATA_BUILD_RECIPE,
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


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)
    rel = sub.add_parser("pack-release", help="build deterministic voice-pack release assets")
    rel.add_argument("--input-dir", required=True, type=Path, help="directory with <pack>/pack.ini and voice.vgv")
    rel.add_argument("--out", required=True, type=Path)
    rel.add_argument("--version", default=metadata.GRANIT_VOICE_ASSET_VERSION)
    rel.add_argument("--tag", default=metadata.GRANIT_VOICE_SOURCE_REVISION)
    rel.add_argument("--force", action="store_true")
    cat = sub.add_parser("build-catalog", help="fetch/verify pinned packs and build catalog data assets")
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=metadata.GRANIT_VOICE_LOCK_ENTRY)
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
            print(f"built Granit voice pack release assets: {out}")
        else:
            out = build_catalog(
                lock=args.lock,
                entry_id=args.entry,
                out=args.out,
                cache_dir=args.cache_dir,
                release_dir=args.release_dir,
                force=args.force,
            )
            print(f"built Granit catalog voice data assets: {out}")
    except (DataAssetError, resolver.ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
