#!/usr/bin/env python3
"""Verify and stage the pinned classic eSpeak catalog data asset.

ADR-0024 Phase 1 replaces the in-repo classic eSpeak data build with a thin
verifier.  ``build-catalog`` reads the pinned ``espeak-voice-packs`` lock entry,
fetches the immutable ``voicepacks-vN`` release archive (or reads it from
``--release-dir``), verifies its sha256/size, validates the classic
``espeak-data`` payload layout, deterministically repacks it and compares the
rebuilt archive bytes to the pinned digest, then writes the archive,
``.sha256`` sidecar and ``espeak-data-manifest.json`` consumed by the catalog
publish workflow.

The classic ``espeak-data`` layout is unchanged: archive root holds
``phondata``, ``phonindex``, ``phontab``, ``phondata-manifest``,
``intonations``, top-level ``*_dict`` files and ``voices/``.  Only Python's
standard library is used.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import sys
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
    resolve_input_root,
    write_deterministic_tar_gz,
    write_manifest,
)
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

ENGINE = "espeak"
CATALOG_MANIFEST_NAME = "espeak-data-manifest.json"
REQUIRED_ROOT_FILES = (
    "phondata",
    "phonindex",
    "phontab",
    "phondata-manifest",
    "intonations",
)
MAX_ARCHIVE = 2 << 30


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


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


def _is_espeak_root(path: Path) -> bool:
    phondata = path / "phondata"
    voices = path / "voices"
    has_marker = any(
        (path / name).is_file() and not (path / name).is_symlink()
        for name in REQUIRED_ROOT_FILES
    )
    phondata_ok = phondata.is_file() and not phondata.is_symlink()
    voices_ok = voices.is_dir() and not voices.is_symlink()
    return has_marker and (phondata_ok or voices_ok)


def _validate_payload(payload_dir: Path) -> tuple[list[PayloadEntry], int, int]:
    entries = collect_payload(payload_dir)
    roots = {entry.rel: entry for entry in entries if "/" not in entry.rel}
    for name in REQUIRED_ROOT_FILES:
        entry = roots.get(name)
        if entry is None or entry.kind != "file":
            fail(f"espeak-data payload missing required regular file {name!r}")
    has_dict = any(
        entry.kind == "file" and entry.rel.endswith("_dict") and entry.rel != "_dict"
        for entry in roots.values()
    )
    if not has_dict:
        fail("espeak-data payload missing a top-level *_dict file")
    voices = roots.get("voices")
    if voices is None or voices.kind != "dir":
        fail("espeak-data payload missing required voices/ directory")
    if not any(entry.kind == "file" and entry.rel.startswith("voices/") for entry in entries):
        fail("espeak-data payload voices/ directory contains no regular files")
    if "espeak-ng-data" in roots:
        fail("espeak-data payload contains forbidden root entry 'espeak-ng-data'")
    files, total = payload_summary(entries)
    return entries, files, total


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
    templates = metadata.asset_templates(ENGINE)
    template_by_id = {tpl["id"]: tpl for tpl in templates}
    expected_ids = sorted(template_by_id)
    artifacts = entry.get("expected_artifacts")
    if not isinstance(artifacts, list):
        fail(f"{entry_id}: expected_artifacts must be a list")
    by_id: dict[str, dict[str, Any]] = {}
    for art in artifacts:
        if not isinstance(art, dict) or not isinstance(art.get("id"), str):
            fail(f"{entry_id}: invalid expected artifact entry")
        by_id[art["id"]] = art
    if sorted(by_id) != expected_ids:
        fail(
            f"{entry_id}: expected artifact ids {sorted(by_id)} != "
            f"catalog templates {expected_ids}"
        )
    stage = _stage_dir(out)
    manifest_assets: list[dict[str, Any]] = []
    try:
        with tempfile.TemporaryDirectory(prefix="espeak-voice-catalog-") as tmp_root:
            tmp = Path(tmp_root)
            for template in templates:
                asset_id = template["id"]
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
                if source.stat().st_size > MAX_ARCHIVE:
                    fail(f"{asset_id}: release archive exceeds size limit")
                root, temp_dir = resolve_input_root(source, _is_espeak_root, scratch_parent=tmp)
                try:
                    entries, files, total = _validate_payload(root)
                    if files <= 0 or total <= 0:
                        fail(f"{asset_id}: invalid payload summary files={files} bytes={total}")
                    rebuilt = tmp / f"rebuilt-{archive}"
                    rebuilt_sha, rebuilt_size = write_deterministic_tar_gz(rebuilt, entries)
                    if rebuilt_sha != sha or rebuilt_size != size:
                        fail(
                            f"{asset_id}: release archive is not the deterministic pinned "
                            f"archive (rebuilt {rebuilt_sha}/{rebuilt_size} != {sha}/{size})"
                        )
                finally:
                    if temp_dir is not None:
                        shutil.rmtree(temp_dir, ignore_errors=True)
                destination = stage / archive
                shutil.copyfile(rebuilt, destination)
                os.chmod(destination, 0o644)
                (stage / (archive + ".sha256")).write_text(
                    f"{sha}  {archive}\n", encoding="ascii"
                )
                os.chmod(stage / (archive + ".sha256"), 0o644)
                manifest_assets.append(
                    {
                        "id": asset_id,
                        "kind": template["kind"],
                        "asset_version": version,
                        "archive": archive,
                        "format": "tar.gz",
                        "sha256": sha,
                        "size": size,
                        "files": files,
                        "bytes": total,
                        "install_path": template["install_path"],
                        "license": template["license"],
                        "license_class": template["license_class"],
                        "license_url": template["license_url"],
                        "source_url": template["source_url"],
                        "source_revision": template["source_revision"],
                        "build_recipe": template["build_recipe"],
                        "requires": [],
                        "conflicts": [],
                        "replaces": [],
                        "recommended": True,
                    }
                )
            manifest_doc = {
                "schema_version": 1,
                "engine": ENGINE,
                "recipe": metadata.ESPEAK_VOICE_DATA_BUILD_RECIPE,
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
    cat = sub.add_parser("build-catalog", help="verify pinned espeak-data release and stage catalog data assets")
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=metadata.ESPEAK_VOICE_LOCK_ENTRY)
    cat.add_argument("--out", required=True, type=Path)
    cat.add_argument("--cache-dir", default=None, type=Path)
    cat.add_argument("--release-dir", default=None, type=Path)
    cat.add_argument("--force", action="store_true")
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = parser().parse_args(argv)
    try:
        if args.command == "build-catalog":
            out = build_catalog(
                lock=args.lock,
                entry_id=args.entry,
                out=args.out,
                cache_dir=args.cache_dir,
                release_dir=args.release_dir,
                force=args.force,
            )
            print(f"built espeak catalog voice data assets: {out}")
        return 0
    except (DataAssetError, resolver.ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
