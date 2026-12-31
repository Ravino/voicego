#!/usr/bin/env python3
"""Pin a packed engine voice-pack release into the plugin upstreams lock.

Reads the release manifest and archives produced by
``build_engine_voice_assets.py pack-release``, verifies archive SHA-256/size
and sidecars, and writes the matching ``kind: "data"`` lock entry
(``<engine>-voice-packs``) with pinned URLs, digests and sizes.

For releases that keep older archives alongside a new asset version under an
immutable shared release, the combined ``voicepacks-manifest.json`` may still
describe the older version.  In that case a versioned combined manifest
(``voicepacks-manifest-<version>.json``) or the per-asset
``<asset_id>-<version>.manifest.json`` sidecars are used instead.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import stat
import sys
import tempfile
from pathlib import Path
from typing import Any, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

REPO_ROOT = SCRIPT_DIR.parent
DEFAULT_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"


class PinError(RuntimeError):
    """The voice-pack release cannot be pinned safely."""


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _engine_config(engine: str) -> dict[str, Any]:
    if engine == "lumen":
        return {
            "packs": metadata.LUMEN_VOICE_PACKS,
            "version": metadata.LUMEN_VOICE_ASSET_VERSION,
            "tag": metadata.LUMEN_VOICE_SOURCE_REVISION,
            "recipe": metadata.LUMEN_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.LUMEN_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-lumen",
            "license": metadata.LUMEN_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Lumen VGTTSIX1 voice packs (yar, yar_premium, kira, "
                "kira_premium, mila, mila_premium) published as the voicepacks-v1 "
                "data-only release of the external engine repository; consumed as "
                "schema-2 catalog data assets installed under the lumen engine "
                "data_path. Archives are deterministic and contain no vendor "
                "identifiers."
            ),
        }
    if engine == "vesper":
        return {
            "packs": metadata.VESPER_VOICE_PACKS,
            "version": metadata.VESPER_VOICE_ASSET_VERSION,
            "tag": metadata.VESPER_VOICE_SOURCE_REVISION,
            "recipe": metadata.VESPER_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.VESPER_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-vesper",
            "license": metadata.VESPER_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Vesper VSPK1 voice banks (mark, taya) published as the "
                "voicepacks-v1 data-only release of the external engine "
                "repository; consumed as schema-2 catalog data assets installed "
                "under the vesper engine data_path. Archives are deterministic "
                "and contain no vendor identifiers."
            ),
        }
    if engine == "zarya":
        return {
            "packs": [(pack, display) for pack, display, _rate in metadata.ZARYA_VOICE_PACKS],
            "version": metadata.ZARYA_VOICE_ASSET_VERSION,
            "tag": metadata.ZARYA_VOICE_SOURCE_REVISION,
            "recipe": metadata.ZARYA_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.ZARYA_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-zarya",
            "license": metadata.ZARYA_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Zarya Sonya voice pack (meta.tsv, unitdb.dat, "
                "samples.pcm) published as the voicepacks-v1 data-only release "
                "of the external engine repository; consumed as a schema-2 "
                "catalog data asset installed under the zarya engine data_path. "
                "The archive is deterministic and contains no vendor identifiers."
            ),
        }
    if engine == "kadet":
        return {
            "packs": [(pack, display) for pack, display, _rate in metadata.KADET_VOICE_PACKS],
            "version": metadata.KADET_VOICE_ASSET_VERSION,
            "tag": metadata.KADET_VOICE_SOURCE_REVISION,
            "recipe": metadata.KADET_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.KADET_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-kadet",
            "license": metadata.KADET_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Kadet Egor voice pack (meta.tsv, pack.json, units.pcm) "
                "published as the voicepacks-v1 data-only release of the "
                "external engine repository; consumed as a schema-2 catalog "
                "data asset installed under the kadet engine data_path. The "
                "archive is deterministic and contains no vendor identifiers."
            ),
        }
    if engine == "largo":
        return {
            "packs": [(pack, display) for pack, display, _rate in metadata.LARGO_VOICE_PACKS],
            "version": metadata.LARGO_VOICE_ASSET_VERSION,
            "tag": metadata.LARGO_VOICE_SOURCE_REVISION,
            "recipe": metadata.LARGO_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.LARGO_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-largo",
            "license": metadata.LARGO_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Largo LGP1 voice packs (lina, dan) published as the "
                "voicepacks-v1 data-only release of the external engine "
                "repository; consumed as schema-2 catalog data assets installed "
                "under the largo engine data_path. Archives are deterministic "
                "and contain no vendor identifiers."
            ),
        }
    if engine == "tremola":
        return {
            "packs": [(pack, display) for pack, display, _rate in metadata.TREMOLA_VOICE_PACKS],
            "version": metadata.TREMOLA_VOICE_ASSET_VERSION,
            "tag": metadata.TREMOLA_VOICE_SOURCE_REVISION,
            "recipe": metadata.TREMOLA_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.TREMOLA_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-tremola",
            "license": metadata.TREMOLA_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Tremola full ten-voice pack (meta.tsv, pack.json, "
                "manifest.json, engine.json, frontend_tables.json, voice.pcm, "
                "builtin_banks.bin, dicts/*.tsv) published as the voicepacks-v1 "
                "data-only release of the external engine repository; consumed "
                "as a schema-2 catalog data asset installed under the tremola "
                "engine data_path. The archive is deterministic and contains no "
                "vendor identifiers."
            ),
        }
    raise PinError(f"unsupported engine {engine!r}")


def _read_release_manifest(path: Path) -> dict[str, Any]:
    try:
        st = path.lstat()
    except OSError as exc:
        raise PinError(f"cannot stat release manifest {path}: {exc}") from exc
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        raise PinError(f"release manifest is not a regular file: {path}")
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except OSError as exc:
        raise PinError(f"cannot read release manifest {path}: {exc}") from exc
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PinError(f"invalid release manifest JSON: {exc}") from exc
    if not isinstance(doc, dict):
        raise PinError(f"release manifest must be a JSON object: {path}")
    return doc


def _manifest_matches(doc: dict[str, Any], engine: str, tag: str, version: str) -> bool:
    return (
        doc.get("engine") == engine
        and doc.get("tag") == tag
        and doc.get("asset_version") == version
    )


def _per_asset_manifest_assets(
    engine: str,
    release_dir: Path,
    tag: str,
    version: str,
    cfg: dict[str, Any],
) -> Optional[list[dict[str, Any]]]:
    expected_packs = [pack for pack, _display in cfg["packs"]]
    assets: list[dict[str, Any]] = []
    for pack in expected_packs:
        asset_id = f"{engine}-voice-{pack}"
        path = release_dir / f"{asset_id}-{version}.manifest.json"
        if not path.exists() and not path.is_symlink():
            return None
        doc = _read_release_manifest(path)
        if doc.get("engine") != engine or doc.get("asset_version") != version:
            raise PinError(f"per-asset manifest engine/version mismatch: {path.name}")
        if doc.get("id") not in (None, pack) or doc.get("asset_id") != asset_id:
            raise PinError(f"per-asset manifest pack/asset_id mismatch: {path.name}")
        expected_archive = f"{asset_id}-{version}.tar.gz"
        if doc.get("archive") != expected_archive:
            raise PinError(f"per-asset manifest archive mismatch: {path.name}")
        source_revision = doc.get("source_revision")
        if source_revision is not None and source_revision != tag:
            raise PinError(f"per-asset manifest source_revision mismatch: {path.name}")
        assets.append(
            {
                "id": pack,
                "asset_id": asset_id,
                "archive": doc.get("archive"),
                "sha256": doc.get("sha256"),
                "size": doc.get("size"),
            }
        )
    return assets


def _release_assets(
    engine: str,
    release_dir: Path,
    tag: str,
    version: str,
    cfg: dict[str, Any],
) -> list[Any]:
    manifest_path = release_dir / "voicepacks-manifest.json"
    if manifest_path.exists() or manifest_path.is_symlink():
        doc = _read_release_manifest(manifest_path)
        if _manifest_matches(doc, engine, tag, version):
            assets = doc.get("assets")
            if not isinstance(assets, list) or not assets:
                raise PinError("release manifest has no assets")
            return assets
    versioned_path = release_dir / f"voicepacks-manifest-{version}.json"
    if versioned_path.exists() or versioned_path.is_symlink():
        doc = _read_release_manifest(versioned_path)
        if not _manifest_matches(doc, engine, tag, version):
            raise PinError("versioned release manifest engine/tag/version mismatch")
        assets = doc.get("assets")
        if not isinstance(assets, list) or not assets:
            raise PinError("versioned release manifest has no assets")
        return assets
    assets = _per_asset_manifest_assets(engine, release_dir, tag, version, cfg)
    if assets is not None:
        return assets
    if manifest_path.exists() or manifest_path.is_symlink():
        raise PinError(
            f"release manifest does not describe {engine} {tag} asset version "
            f"{version} and no versioned or per-asset manifests were found"
        )
    raise PinError(f"release manifest not found: {manifest_path}")


def build_entry(engine: str, release_dir: Path, tag: Optional[str], version: Optional[str]) -> dict[str, Any]:
    cfg = _engine_config(engine)
    tag = tag or cfg["tag"]
    version = version or cfg["version"]
    if tag != cfg["tag"] or version != cfg["version"]:
        raise PinError(
            f"{engine}: release tag/version {tag}/{version} != metadata "
            f"{cfg['tag']}/{cfg['version']}"
        )
    if release_dir.is_symlink() or not release_dir.is_dir():
        raise PinError(f"release directory is not a real directory: {release_dir}")
    assets = _release_assets(engine, release_dir, tag, version, cfg)
    expected_packs = [pack for pack, _display in cfg["packs"]]
    artifacts: list[dict[str, Any]] = []
    seen: list[str] = []
    for asset in assets:
        if not isinstance(asset, dict):
            raise PinError("release manifest asset must be an object")
        pack = asset.get("id")
        asset_id = asset.get("asset_id")
        archive = asset.get("archive")
        sha = asset.get("sha256")
        size = asset.get("size")
        if pack not in expected_packs:
            raise PinError(f"unexpected voice pack {pack!r}")
        seen.append(pack)
        if asset_id != f"{engine}-voice-{pack}":
            raise PinError(f"asset_id {asset_id!r} does not match pack {pack!r}")
        expected_archive = f"{asset_id}-{version}.tar.gz"
        if archive != expected_archive:
            raise PinError(f"archive {archive!r} != expected {expected_archive!r}")
        if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
            raise PinError(f"invalid sha256 for {pack!r}")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            raise PinError(f"invalid size for {pack!r}")
        archive_path = release_dir / archive
        try:
            ast = archive_path.lstat()
        except OSError as exc:
            raise PinError(f"cannot stat archive {archive_path}: {exc}") from exc
        if stat.S_ISLNK(ast.st_mode) or not stat.S_ISREG(ast.st_mode):
            raise PinError(f"archive is not a regular file: {archive_path}")
        if ast.st_size != size or _sha256_file(archive_path) != sha:
            raise PinError(f"archive {archive_path} does not match manifest digest/size")
        sidecar = release_dir / (archive + ".sha256")
        if not sidecar.is_file() or sidecar.is_symlink():
            raise PinError(f"missing sidecar {sidecar.name}")
        if sidecar.read_bytes() != f"{sha}  {archive}\n".encode("ascii"):
            raise PinError(f"sidecar {sidecar.name} does not match archive digest")
        artifacts.append(
            {
                "archive": archive,
                "id": asset_id,
                "sha256": sha,
                "size": size,
                "url": f"https://github.com/{cfg['repo']}/releases/download/{tag}/{archive}",
            }
        )
    if sorted(seen) != sorted(expected_packs):
        raise PinError(
            f"release packs {sorted(seen)} != expected {sorted(expected_packs)}"
        )
    return {
        "artifact_source": "upstream",
        "asset_watch": "pinned-only",
        "build_recipe_id": cfg["recipe"],
        "expected_artifacts": sorted(artifacts, key=lambda a: a["id"]),
        "id": cfg["entry"],
        "kind": "data",
        "license": cfg["license"],
        "notes": cfg["notes"],
        "ref": tag,
        "release_tag_pattern": "^voicepacks-v[0-9]+$",
        "repo": cfg["repo"],
        "source_url": f"https://github.com/{cfg['repo']}/releases/tag/{tag}",
        "track_latest": True,
        "watched": "releases",
    }


def _write_json_atomic(path: Path, payload: Any) -> None:
    if path.is_symlink():
        raise PinError(f"refusing to write symlink path {path}")
    text = json.dumps(payload, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}-", dir=str(path.parent))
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
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--engine", required=True, choices=("lumen", "vesper", "zarya", "kadet", "largo", "tremola"))
    parser.add_argument("--release-dir", required=True, type=Path)
    parser.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    parser.add_argument("--tag", default=None)
    parser.add_argument("--version", default=None)
    parser.add_argument("--write-lock", action="store_true")
    args = parser.parse_args(argv)
    try:
        lock = pu.load_lock(args.lock)
        entry = build_entry(args.engine, args.release_dir, args.tag, args.version)
        entries = [
            e
            for e in lock.get("entries", [])
            if not (isinstance(e, dict) and e.get("id") == entry["id"])
        ]
        entries.append(entry)
        entries.sort(key=lambda e: e["id"])
        new_lock = dict(lock)
        new_lock["entries"] = entries
        errors = pu.validate_lock(new_lock)
        if errors:
            raise PinError(f"updated lock is invalid: {errors[0]}")
        if args.write_lock:
            _write_json_atomic(args.lock, new_lock)
            print(f"pinned {entry['id']} ({args.engine} {entry['ref']}) into {args.lock}")
        else:
            print(json.dumps(entry, indent=2, sort_keys=True, ensure_ascii=False))
        return 0
    except (PinError, pu.LockError, OSError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
