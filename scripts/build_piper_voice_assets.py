#!/usr/bin/env python3
"""Verify and stage the pinned Piper classic model catalog data assets.

ADR-0024 Phase 3 replaces the legacy upstream piper model descriptors with
manifest-driven data assets whose archives stay hosted on the immutable
``Ravino/voicego-engine-piper`` ``voicepacks-v1`` release (Option B).
``build-catalog`` reads the pinned ``piper-voice-packs`` lock entry, fetches
each archive (or reads it from ``--release-dir``), verifies its sha256/size,
validates the classic ``vits-piper-<id>/`` VITS bundle layout, deterministically
repacks it and compares the rebuilt archive bytes to the pin, then writes
``piper-data-manifest.json`` consumed by the catalog publish workflow.  The
archives themselves are NOT copied into the catalog output directory; catalog
data descriptors point directly at the engine repository release URLs.

Only Python's standard library is used.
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
    extract_input_archive,
    fail,
    payload_summary,
    write_deterministic_tar_gz,
    write_manifest,
)
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

ENGINE = "piper"
CATALOG_MANIFEST_NAME = "piper-data-manifest.json"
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


def _lock_entry(lock: Path, entry_id: str) -> dict[str, Any]:
    try:
        doc = pu.load_lock(lock)
    except pu.LockError as exc:
        fail(str(exc))
    errors = pu.validate_lock(doc)
    if errors:
        fail("upstream lock is invalid: " + "; ".join(errors[:5]))
    entries = [
        e for e in doc.get("entries", []) if isinstance(e, dict) and e.get("id") == entry_id
    ]
    if len(entries) != 1:
        fail(f"upstream lock must contain exactly one {entry_id} entry")
    entry = entries[0]
    if entry.get("kind") != "data":
        fail(f"{entry_id} must have kind='data'")
    if entry.get("artifact_source", "upstream") != "upstream":
        fail(f"{entry_id} must have artifact_source='upstream'")
    return entry


def _validate_archive(source: Path, asset_id: str, sha: str, size: int, tmp: Path) -> tuple[Path, int, int]:
    """Verify the deterministic tar.gz layout and rebuild parity.

    Returns (rebuilt_path, files, bytes).
    """
    if source.stat().st_size > MAX_ARCHIVE:
        fail(f"{asset_id}: release archive exceeds size limit ({MAX_ARCHIVE})")
    extract_dir = tmp / f"extract-{asset_id}"
    extract_dir.mkdir(parents=True, exist_ok=False)
    extract_input_archive(source, extract_dir)
    children = sorted(extract_dir.iterdir(), key=lambda p: p.name)
    expected_root = f"vits-piper-{asset_id}"
    if len(children) != 1 or not children[0].is_dir() or children[0].is_symlink():
        fail(
            f"{asset_id}: archive must contain a single top-level directory "
            f"{expected_root}/; found {[p.name for p in children]}"
        )
    if children[0].name != expected_root:
        fail(
            f"{asset_id}: archive root {children[0].name!r} != {expected_root!r}"
        )
    root = children[0]
    entries_rel = collect_payload(root)
    roots = {e.rel: e for e in entries_rel if "/" not in e.rel}
    required_files = (f"{asset_id}.onnx", f"{asset_id}.onnx.json", "tokens.txt")
    for name in required_files:
        entry = roots.get(name)
        if entry is None or entry.kind != "file":
            fail(f"{asset_id}: payload missing required regular file {name!r}")
    data_dir = roots.get("espeak-ng-data")
    if data_dir is None or data_dir.kind != "dir":
        fail(f"{asset_id}: payload missing required espeak-ng-data/ directory")
    if not any(e.kind == "file" and e.rel.startswith("espeak-ng-data/") for e in entries_rel):
        fail(f"{asset_id}: espeak-ng-data/ contains no regular files")
    for entry in entries_rel:
        if entry.rel.startswith("/") or ".." in entry.rel.split("/"):
            fail(f"{asset_id}: unsafe payload path {entry.rel!r}")
    # Repack with the single top-level directory preserved and require byte
    # identity with the pinned release archive.
    prefixed: list[PayloadEntry] = [PayloadEntry(rel=expected_root, kind="dir", path=root, size=0)]
    for entry in entries_rel:
        prefixed.append(
            PayloadEntry(
                rel=f"{expected_root}/{entry.rel}",
                kind=entry.kind,
                path=entry.path,
                size=entry.size,
            )
        )
    files, total = payload_summary(prefixed)
    rebuilt = tmp / f"rebuilt-{asset_id}.tar.gz"
    rebuilt_sha, rebuilt_size = write_deterministic_tar_gz(rebuilt, prefixed)
    if rebuilt_sha != sha or rebuilt_size != size:
        fail(
            f"{asset_id}: release archive is not the deterministic pinned archive "
            f"(rebuilt {rebuilt_sha}/{rebuilt_size} != {sha}/{size})"
        )
    return rebuilt, files, total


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
    expected_base = metadata.data_url_base(ENGINE).rstrip("/")
    try:
        with tempfile.TemporaryDirectory(prefix="piper-voice-catalog-") as tmp_root:
            tmp = Path(tmp_root)
            for template in templates:
                asset_id = template["id"]
                version = template["asset_version"]
                archive = metadata.data_archive_name(asset_id, version)
                art = by_id[asset_id]
                if art.get("archive") != archive:
                    fail(f"{entry_id} {asset_id}: archive {art.get('archive')!r} != {archive!r}")
                sha = art.get("sha256")
                size = art.get("size")
                if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
                    fail(f"{entry_id} {asset_id}: invalid pinned sha256")
                if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
                    fail(f"{entry_id} {asset_id}: invalid pinned size")
                expected_url = f"{expected_base}/{archive}"
                if art.get("url") != expected_url:
                    fail(
                        f"{entry_id} {asset_id}: url {art.get('url')!r} != "
                        f"expected {expected_url!r}"
                    )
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
                    try:
                        source = resolver.fetch_verified(
                            url=expected_url,
                            sha256=sha,
                            size=size,
                            cache_dir=cache_dir or resolver.DEFAULT_CACHE,
                            what=f"{entry_id} {asset_id}",
                            no_network=False,
                        )
                    except resolver.ResolveError as exc:
                        fail(str(exc))
                _rebuilt, files, total = _validate_archive(source, asset_id, sha, size, tmp)
                manifest_asset: dict[str, Any] = {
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
                    "language": template.get("language"),
                    "voice": template.get("voice"),
                    "display_name": template["display_name"],
                    "description": template["description"],
                    "license": template["license"],
                    "license_class": template["license_class"],
                    "license_url": template["license_url"],
                    "source_url": template["source_url"],
                    "source_revision": template["source_revision"],
                    "build_recipe": template["build_recipe"],
                    "requires": list(template.get("requires", [])),
                    "conflicts": list(template.get("conflicts", [])),
                    "replaces": list(template.get("replaces", [])),
                    "recommended": bool(template.get("recommended", False)),
                }
                manifest_assets.append(manifest_asset)
            manifest_doc = {
                "schema_version": 1,
                "engine": ENGINE,
                "recipe": metadata.PIPER_MODEL_DATA_BUILD_RECIPE,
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
    cat = sub.add_parser(
        "build-catalog",
        help="verify pinned piper model release and stage catalog data manifest",
    )
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=metadata.PIPER_MODEL_LOCK_ENTRY)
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
            print(f"built piper catalog voice data manifest: {out}")
        return 0
    except (DataAssetError, resolver.ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
