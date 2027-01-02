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
import urllib.error
import urllib.request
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


def _metadata_engine_config(engine: str) -> dict[str, Any]:
    if engine == "granit":
        return {
            "packs": [(pack, display) for pack, display, _rate in metadata.GRANIT_VOICE_PACKS],
            "version": metadata.GRANIT_VOICE_ASSET_VERSION,
            "tag": metadata.GRANIT_VOICE_SOURCE_REVISION,
            "recipe": metadata.GRANIT_VOICE_DATA_BUILD_RECIPE,
            "entry": metadata.GRANIT_VOICE_LOCK_ENTRY,
            "repo": "Ravino/voicego-engine-granit",
            "license": metadata.GRANIT_VOICE_LICENSE["license"],
            "notes": (
                "Pinned Granit VGV1 voice packs (miron16ct, miron16, miron11) "
                "published as voicepacks-vN data-only releases of the external "
                "engine repository; consumed as schema-2 catalog data assets "
                "installed under the granit engine data_path. Archives are "
                "deterministic and contain no vendor identifiers."
            ),
        }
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
                "builtin_banks.bin, dicts/*.tsv, dicts/en_front.bin) published as "
                "the voicepacks-v1 "
                "data-only release of the external engine repository; consumed "
                "as a schema-2 catalog data asset installed under the tremola "
                "engine data_path. The archive is deterministic and contains no "
                "vendor identifiers."
            ),
        }
    raise PinError(f"unsupported engine {engine!r}")


DEFAULT_ALLOWLIST = REPO_ROOT / "configs" / "data-auto-bump-allowlist.json"
ALLOWLIST_SCHEMA_VERSION = 1
ALLOWLIST_ENGINE_RE = re.compile(r"^[a-z][a-z0-9-]*$")
ALLOWLIST_IDENT_RE = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")
ALLOWLIST_METADATA_KEYS = ("source_url", "source_revision", "build_recipe", "asset_version")
NEW_ASSET_POLICY_KEYS = {
    "id_pattern",
    "asset_version",
    "asset_id_prefix",
    "install_path_prefix",
    "kind",
    "language",
    "requires",
    "voice_list_constant",
    "license_map_constant",
}


def load_allowlist(path: Optional[Path] = None) -> dict[str, dict[str, Any]]:
    """Load and strictly validate the data auto-bump allowlist config."""
    chosen = Path(path) if path is not None else DEFAULT_ALLOWLIST
    if not chosen.exists():
        if path is None:
            return {}
        raise PinError(f"allowlist config not found: {chosen}")
    if chosen.is_symlink() or not chosen.is_file():
        raise PinError(f"allowlist config is not a regular file: {chosen}")
    try:
        doc = json.loads(chosen.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PinError(f"cannot read allowlist config {chosen}: {exc}") from exc
    if not isinstance(doc, dict) or doc.get("schema_version") != ALLOWLIST_SCHEMA_VERSION:
        raise PinError(f"{chosen}: schema_version must be {ALLOWLIST_SCHEMA_VERSION}")
    engines = doc.get("engines")
    if not isinstance(engines, dict) or not engines:
        raise PinError(f"{chosen}: engines must be a non-empty object")
    known_keys = {
        "entry_id", "engine_lock_entry", "repo", "recipe", "asset_ids",
        "asset_version_map_constant", "asset_versions", "archive_patterns",
        "metadata_constants", "allow_release_change", "license", "notes",
        "tag", "version", "new_asset_policy",
    }
    result: dict[str, dict[str, Any]] = {}
    for engine, raw in sorted(engines.items()):
        where = f"{chosen}: engines.{engine}"
        if not isinstance(engine, str) or not ALLOWLIST_ENGINE_RE.match(engine):
            raise PinError(f"{chosen}: invalid engine name {engine!r}")
        if not isinstance(raw, dict):
            raise PinError(f"{where}: must be an object")
        unknown = sorted(set(raw) - known_keys)
        if unknown:
            raise PinError(f"{where}: unknown field {unknown[0]!r}")
        for field in ("entry_id", "repo", "recipe"):
            if not isinstance(raw.get(field), str) or not raw[field]:
                raise PinError(f"{where}.{field}: must be a non-empty string")
        if not pu.REPO_RE.match(raw["repo"]):
            raise PinError(f"{where}.repo: must be owner/name")
        if not re.fullmatch(r"[a-z0-9][a-z0-9._-]{0,63}", raw["recipe"]):
            raise PinError(f"{where}.recipe: invalid recipe id")
        asset_ids = raw.get("asset_ids")
        if (
            not isinstance(asset_ids, list)
            or not asset_ids
            or any(not isinstance(item, str) or not item for item in asset_ids)
            or len(asset_ids) != len(set(asset_ids))
            or asset_ids != sorted(asset_ids)
        ):
            raise PinError(f"{where}.asset_ids: must be a sorted list of unique strings")
        patterns = raw.get("archive_patterns")
        if not isinstance(patterns, list) or not patterns or len(patterns) > 16:
            raise PinError(f"{where}.archive_patterns: must be a non-empty list")
        for pattern in patterns:
            if not isinstance(pattern, str) or not pattern:
                raise PinError(f"{where}.archive_patterns: entries must be non-empty strings")
            try:
                compiled = re.compile(pattern)
            except re.error as exc:
                raise PinError(f"{where}.archive_patterns: invalid regex: {exc}") from exc
            if compiled.fullmatch("") or compiled.match("") is not None:
                raise PinError(f"{where}.archive_patterns: pattern must not match empty")
        asset_versions = raw.get("asset_versions")
        if asset_versions is not None:
            if not isinstance(asset_versions, dict) or set(asset_versions) != set(asset_ids):
                raise PinError(
                    f"{where}.asset_versions: must map exactly the allowlisted asset_ids"
                )
            for asset_id, version in asset_versions.items():
                if not isinstance(version, str) or not re.fullmatch(
                    r"[0-9]+\.[0-9]+\.[0-9]+", version
                ):
                    raise PinError(
                        f"{where}.asset_versions.{asset_id}: invalid semantic version"
                    )
            if "version" in raw and raw["version"] != max(
                asset_versions.values(),
                key=lambda value: tuple(int(part) for part in value.split(".")),
            ):
                raise PinError(
                    f"{where}.version: must match the maximum asset_versions value"
                )
        new_asset_policy = raw.get("new_asset_policy")
        if new_asset_policy is not None:
            if not isinstance(new_asset_policy, dict):
                raise PinError(f"{where}.new_asset_policy: must be an object")
            unknown_policy = sorted(set(new_asset_policy) - NEW_ASSET_POLICY_KEYS)
            if unknown_policy:
                raise PinError(
                    f"{where}.new_asset_policy: unknown field {unknown_policy[0]!r}"
                )
            for required in ("id_pattern", "asset_version"):
                if not isinstance(new_asset_policy.get(required), str) or not new_asset_policy[required]:
                    raise PinError(
                        f"{where}.new_asset_policy.{required}: must be a non-empty string"
                    )
            try:
                pattern = re.compile(new_asset_policy["id_pattern"])
            except re.error as exc:
                raise PinError(
                    f"{where}.new_asset_policy.id_pattern: invalid regex: {exc}"
                ) from exc
            if pattern.match("") is not None:
                raise PinError(
                    f"{where}.new_asset_policy.id_pattern: pattern must not match empty"
                )
            if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", new_asset_policy["asset_version"]):
                raise PinError(
                    f"{where}.new_asset_policy.asset_version: invalid semantic version"
                )
            for optional in (
                "asset_id_prefix",
                "install_path_prefix",
                "kind",
                "language",
            ):
                if optional in new_asset_policy and (
                    not isinstance(new_asset_policy[optional], str)
                    or not new_asset_policy[optional]
                ):
                    raise PinError(
                        f"{where}.new_asset_policy.{optional}: must be a non-empty string"
                    )
            requires = new_asset_policy.get("requires")
            if requires is not None:
                if (
                    not isinstance(requires, list)
                    or any(not isinstance(item, str) or not item for item in requires)
                    or requires != sorted(set(requires))
                ):
                    raise PinError(
                        f"{where}.new_asset_policy.requires: must be a sorted list of unique strings"
                    )
            for optional in ("voice_list_constant", "license_map_constant"):
                if optional in new_asset_policy and (
                    not isinstance(new_asset_policy[optional], str)
                    or not ALLOWLIST_IDENT_RE.match(new_asset_policy[optional])
                ):
                    raise PinError(
                        f"{where}.new_asset_policy.{optional}: invalid identifier"
                    )
            if (
                "voice_list_constant" in new_asset_policy
            ) != ("license_map_constant" in new_asset_policy):
                raise PinError(
                    f"{where}.new_asset_policy: voice_list_constant and "
                    "license_map_constant must be set together"
                )
            if "asset_version_map_constant" not in raw or asset_versions is None:
                raise PinError(
                    f"{where}.new_asset_policy: requires asset_version_map_constant "
                    "and asset_versions"
                )
        if not isinstance(raw.get("allow_release_change", False), bool):
            raise PinError(f"{where}.allow_release_change: must be a boolean")
        constants = raw.get("metadata_constants")
        if not isinstance(constants, dict):
            raise PinError(f"{where}.metadata_constants: must be an object")
        if set(constants) != set(ALLOWLIST_METADATA_KEYS):
            raise PinError(
                f"{where}.metadata_constants: must define exactly "
                f"{', '.join(ALLOWLIST_METADATA_KEYS)}"
            )
        for key, value in constants.items():
            if not isinstance(value, str) or not ALLOWLIST_IDENT_RE.match(value):
                raise PinError(f"{where}.metadata_constants.{key}: invalid identifier")
        for optional in (
            "engine_lock_entry",
            "asset_version_map_constant",
            "license",
            "notes",
            "tag",
            "version",
        ):
            if optional in raw and (not isinstance(raw[optional], str) or not raw[optional]):
                raise PinError(f"{where}.{optional}: must be a non-empty string")
        if "asset_version_map_constant" in raw and not ALLOWLIST_IDENT_RE.match(
            raw["asset_version_map_constant"]
        ):
            raise PinError(f"{where}.asset_version_map_constant: invalid identifier")
        entry = dict(raw)
        entry["archive_patterns"] = list(patterns)
        entry["asset_ids"] = list(asset_ids)
        entry["metadata_constants"] = dict(constants)
        if asset_versions is not None:
            entry["asset_versions"] = dict(asset_versions)
        if new_asset_policy is not None:
            entry["new_asset_policy"] = dict(new_asset_policy)
            if "requires" in new_asset_policy:
                entry["new_asset_policy"]["requires"] = list(new_asset_policy["requires"])
        result[engine] = entry
    return result


def _engine_config(engine: str, allowlist_path: Optional[Path] = None) -> dict[str, Any]:
    """Return the pin config for *engine* from metadata or the allowlist."""
    allowlist = load_allowlist(allowlist_path)
    allow = allowlist.get(engine)
    try:
        base = _metadata_engine_config(engine)
    except PinError:
        base = None
    if base is None:
        if allow is None:
            raise PinError(f"unsupported engine {engine!r}")
        for required in ("license", "notes", "tag", "version"):
            if not isinstance(allow.get(required), str) or not allow[required]:
                raise PinError(
                    f"allowlist entry for {engine}: missing required {required!r} "
                    "for an engine without built-in metadata config"
                )
        base = {
            "packs": [],
            "version": allow["version"],
            "tag": allow["tag"],
            "recipe": allow["recipe"],
            "entry": allow["entry_id"],
            "repo": allow["repo"],
            "license": allow["license"],
            "notes": allow["notes"],
            "asset_mode": "asset_id",
        }
    else:
        if allow is not None:
            for field, key in (("repo", "repo"), ("recipe", "recipe"), ("entry_id", "entry")):
                if allow.get(field) != base.get(key):
                    raise PinError(
                        f"allowlist entry for {engine}: {field} {allow.get(field)!r} "
                        f"does not match built-in metadata {base.get(key)!r}"
                    )
    cfg = dict(base)
    if allow is not None:
        cfg["allowlist"] = allow
        if "license" in allow:
            cfg["license"] = allow["license"]
        if "notes" in allow:
            cfg["notes"] = allow["notes"]
        cfg["asset_ids"] = list(allow["asset_ids"])
        cfg["archive_patterns"] = list(allow["archive_patterns"])
        cfg["metadata_constants"] = dict(allow["metadata_constants"])
        cfg["allow_release_change"] = bool(allow.get("allow_release_change", False))
        if "engine_lock_entry" in allow:
            cfg["engine_lock_entry"] = allow["engine_lock_entry"]
        if "asset_version_map_constant" in allow:
            cfg["asset_version_map_constant"] = allow["asset_version_map_constant"]
        if "new_asset_policy" in allow:
            cfg["new_asset_policy"] = dict(allow["new_asset_policy"])
    else:
        derived = [f"{engine}-voice-{pack}" for pack, _display in cfg["packs"]]
        cfg["asset_ids"] = sorted(derived)
        cfg["archive_patterns"] = []
        cfg["metadata_constants"] = {}
        cfg["allow_release_change"] = False
    cfg.setdefault("entry_id", cfg.get("entry"))
    if "asset_mode" not in cfg:
        cfg["asset_mode"] = "voice_pack"
    if cfg.get("asset_ids") != sorted(cfg.get("asset_ids") or []):
        raise PinError(f"{engine}: asset_ids must be sorted")
    return cfg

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


def _expected_asset_pairs(engine: str, cfg: dict[str, Any]) -> list[tuple[str, Optional[str]]]:
    if cfg.get("asset_mode") == "voice_pack":
        packs = [pack for pack, _display in cfg.get("packs", [])]
        pairs = [(f"{engine}-voice-{pack}", pack) for pack in packs]
    else:
        pairs = [(asset_id, None) for asset_id in cfg["asset_ids"]]
    pairs.sort(key=lambda item: item[0])
    return pairs


def _per_asset_manifest_assets(
    engine: str,
    release_dir: Path,
    tag: str,
    version: str,
    cfg: dict[str, Any],
) -> Optional[list[dict[str, Any]]]:
    assets: list[dict[str, Any]] = []
    generic = cfg.get("asset_mode") != "voice_pack"
    for asset_id, pack in _expected_asset_pairs(engine, cfg):
        path = release_dir / f"{asset_id}-{version}.manifest.json"
        if not path.exists() and not path.is_symlink():
            if not generic:
                return None
            candidates = sorted(release_dir.glob(f"{asset_id}-*.manifest.json"))
            if len(candidates) != 1:
                return None
            path = candidates[0]
        doc = _read_release_manifest(path)
        asset_version = doc.get("asset_version")
        if doc.get("engine") != engine or not isinstance(asset_version, str):
            raise PinError(f"per-asset manifest engine/version mismatch: {path.name}")
        if not generic and asset_version != version:
            raise PinError(f"per-asset manifest engine/version mismatch: {path.name}")
        if doc.get("asset_id") != asset_id:
            raise PinError(f"per-asset manifest asset_id mismatch: {path.name}")
        if pack is not None and doc.get("id") not in (None, pack):
            raise PinError(f"per-asset manifest pack/asset_id mismatch: {path.name}")
        expected_archive = f"{asset_id}-{asset_version}.tar.gz"
        if doc.get("archive") != expected_archive:
            raise PinError(f"per-asset manifest archive mismatch: {path.name}")
        source_revision = doc.get("source_revision")
        if source_revision is not None and source_revision != tag:
            raise PinError(f"per-asset manifest source_revision mismatch: {path.name}")
        assets.append(
            {
                "id": pack if pack is not None else doc.get("id"),
                "asset_id": asset_id,
                "asset_version": asset_version,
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


_NEW_ASSET_SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9._-]*$")
_NEW_ASSET_PROFILE_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$")
_LICENSE_CLASSES = ("free", "nonfree", "unknown")


def _validate_new_asset(
    asset: dict[str, Any],
    asset_id: str,
    asset_version: str,
    archive: str,
    cfg: dict[str, Any],
) -> None:
    policy = cfg.get("new_asset_policy")
    if not isinstance(policy, dict):
        raise PinError(
            f"unexpected voice pack or asset id {asset_id!r}; "
            "new asset IDs are not enabled in the allowlist"
        )
    if re.fullmatch(policy["id_pattern"], asset_id) is None:
        raise PinError(
            f"new asset id {asset_id!r} is not allowlisted by new_asset_policy"
        )
    if asset_version != policy["asset_version"]:
        raise PinError(
            f"new asset {asset_id!r} asset_version {asset_version!r} != "
            f"allowlisted initial version {policy['asset_version']!r}"
        )
    patterns = []
    for pattern in cfg.get("archive_patterns") or []:
        try:
            patterns.append(re.compile(pattern))
        except re.error as exc:
            raise PinError(f"invalid allowlist archive pattern: {exc}") from exc
    if not any(pattern.fullmatch(archive) for pattern in patterns):
        raise PinError(f"new archive {archive!r} is not allowlisted by archive_patterns")
    if asset.get("id") != asset_id:
        raise PinError(f"new asset {asset_id!r} manifest id {asset.get('id')!r} does not match asset_id")
    kind = policy.get("kind")
    if kind is not None and asset.get("kind") != kind:
        raise PinError(
            f"new asset {asset_id!r} kind {asset.get('kind')!r} != allowlisted {kind!r}"
        )
    language = policy.get("language")
    if language is not None and asset.get("language") != language:
        raise PinError(
            f"new asset {asset_id!r} language {asset.get('language')!r} != allowlisted {language!r}"
        )
    prefix = policy.get("install_path_prefix")
    if prefix is not None:
        install_path = asset.get("install_path")
        if not isinstance(install_path, str) or not install_path.startswith(prefix):
            raise PinError(
                f"new asset {asset_id!r} install_path {install_path!r} is not under {prefix!r}"
            )
        slug = install_path[len(prefix):]
        if not _NEW_ASSET_SLUG_RE.fullmatch(slug):
            raise PinError(f"new asset {asset_id!r} has invalid install slug {slug!r}")
        id_prefix = policy.get("asset_id_prefix")
        if id_prefix is not None and asset_id != id_prefix + slug:
            raise PinError(
                f"new asset id {asset_id!r} does not match {id_prefix!r} + slug {slug!r}"
            )
    requires = policy.get("requires")
    if requires is not None:
        got_requires = asset.get("requires")
        if (
            not isinstance(got_requires, list)
            or any(not isinstance(item, str) for item in got_requires)
            or sorted(got_requires) != requires
        ):
            raise PinError(
                f"new asset {asset_id!r} requires {got_requires!r} != allowlisted {requires!r}"
            )
    if "voice_list_constant" in policy:
        voice = asset.get("voice")
        if not isinstance(voice, str) or _NEW_ASSET_PROFILE_RE.fullmatch(voice) is None:
            raise PinError(f"new asset {asset_id!r} has invalid or missing voice profile {voice!r}")
    if "license_map_constant" in policy:
        license_name = asset.get("license")
        license_class = asset.get("license_class")
        license_url = asset.get("license_url")
        if not isinstance(license_name, str) or not license_name.strip():
            raise PinError(f"new asset {asset_id!r} has missing license metadata")
        if any(ord(ch) < 32 for ch in license_name):
            raise PinError(f"new asset {asset_id!r} has malformed license metadata")
        if license_class not in _LICENSE_CLASSES:
            raise PinError(
                f"new asset {asset_id!r} license_class {license_class!r} is not allowlisted"
            )
        if not isinstance(license_url, str) or not license_url.startswith("https://"):
            raise PinError(f"new asset {asset_id!r} has invalid license_url {license_url!r}")


def release_manifest_assets(
    engine: str,
    release_dir: Path,
    tag: str,
    version: str,
    *,
    allowlist_path: Optional[Path] = None,
    cfg: Optional[dict[str, Any]] = None,
) -> list[dict[str, Any]]:
    """Return the verified release manifest asset objects for *tag*."""
    resolved = cfg if cfg is not None else _engine_config(engine, allowlist_path)
    return _release_assets(engine, release_dir, tag, version, resolved)


def build_entry(
    engine: str,
    release_dir: Path,
    tag: Optional[str],
    version: Optional[str],
    *,
    allowlist_path: Optional[Path] = None,
    expected_asset_ids: Optional[list[str]] = None,
    allow_release_change: bool = False,
) -> dict[str, Any]:
    cfg = _engine_config(engine, allowlist_path)
    tag = tag or cfg["tag"]
    version = version or cfg["version"]
    allow_change = (
        allow_release_change
        or bool(cfg.get("allow_release_change"))
        or cfg.get("asset_mode") == "asset_id"
    )
    if (tag != cfg["tag"] or version != cfg["version"]) and not allow_change:
        raise PinError(
            f"{engine}: release tag/version {tag}/{version} != metadata "
            f"{cfg['tag']}/{cfg['version']}"
        )
    if release_dir.is_symlink() or not release_dir.is_dir():
        raise PinError(f"release directory is not a real directory: {release_dir}")
    pairs = _expected_asset_pairs(engine, cfg)
    expected_ids = [asset_id for asset_id, _pack in pairs]
    by_asset_id = {asset_id: pack for asset_id, pack in pairs}
    if expected_asset_ids is not None:
        locked = sorted(expected_asset_ids)
        if locked != expected_ids:
            raise PinError(
                f"{engine}: locked asset IDs {locked} != allowlist {expected_ids}; "
                "new or removed asset IDs require manual review"
            )
    assets = _release_assets(engine, release_dir, tag, version, cfg)
    mode = cfg.get("asset_mode", "voice_pack")
    artifacts: list[dict[str, Any]] = []
    seen: list[str] = []
    for asset in assets:
        if not isinstance(asset, dict):
            raise PinError("release manifest asset must be an object")
        declared_id = asset.get("id")
        asset_id = asset.get("asset_id")
        archive = asset.get("archive")
        sha = asset.get("sha256")
        size = asset.get("size")
        if mode == "voice_pack":
            pack = declared_id
            if pack not in {pack for _asset_id, pack in pairs}:
                raise PinError(f"unexpected voice pack {pack!r}")
            derived_asset_id = f"{engine}-voice-{pack}"
            if asset_id != derived_asset_id:
                raise PinError(f"asset_id {asset_id!r} does not match pack {pack!r}")
            asset_id = derived_asset_id
            label = repr(pack)
        else:
            if not isinstance(asset_id, str) or not asset_id:
                raise PinError("release manifest asset is missing asset_id")
            is_new_asset = asset_id not in by_asset_id
            if is_new_asset and not isinstance(cfg.get("new_asset_policy"), dict):
                raise PinError(f"unexpected voice pack or asset id {asset_id!r}")
            label = repr(asset_id)
        if asset_id in seen:
            raise PinError(f"duplicate release asset {asset_id!r}")
        seen.append(asset_id)
        asset_version = version
        if mode != "voice_pack":
            declared_version = asset.get("asset_version", version)
            if (
                not isinstance(declared_version, str)
                or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", declared_version)
            ):
                raise PinError(f"invalid asset_version for {label}")
            asset_version = declared_version
        expected_archive = f"{asset_id}-{asset_version}.tar.gz"
        if archive != expected_archive:
            raise PinError(f"archive {archive!r} != expected {expected_archive!r}")
        if mode != "voice_pack" and is_new_asset:
            _validate_new_asset(asset, asset_id, asset_version, archive, cfg)
        if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
            raise PinError(f"invalid sha256 for {label}")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            raise PinError(f"invalid size for {label}")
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
    missing_ids = sorted(set(expected_ids) - set(seen))
    if missing_ids:
        kind_label = "release packs" if mode == "voice_pack" else "release assets"
        raise PinError(
            f"{kind_label} {sorted(seen)} missing allowlisted {missing_ids}"
        )
    if mode == "voice_pack" and sorted(seen) != expected_ids:
        raise PinError(
            f"release packs {sorted(seen)} != expected {expected_ids}"
        )
    unexpected_new = sorted(set(seen) - set(expected_ids))
    if mode != "voice_pack" and unexpected_new and not isinstance(cfg.get("new_asset_policy"), dict):
        raise PinError(
            f"release assets {sorted(seen)} != expected {expected_ids}"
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


def download_release_assets(
    *, repo: str, tag: str, out_dir: Path, token: str = ""
) -> Path:
    """Download all assets of a GitHub data release into ``out_dir``."""
    headers = pu._exchange_headers(token)
    try:
        fetched_tag, assets = pu._get_release(
            pu._fetch_json, pu.DEFAULT_GITHUB_API_URL, headers, repo, tag
        )
    except pu.UpstreamError as exc:
        raise PinError(f"cannot resolve release {repo}@{tag}: {exc}") from exc
    if fetched_tag != tag:
        raise PinError(f"GitHub release tag {fetched_tag!r} != requested {tag!r}")
    if not assets:
        raise PinError(f"release {repo}@{tag} has no assets")
    if out_dir.is_symlink():
        raise PinError(f"download directory must not be a symlink: {out_dir}")
    out_dir.mkdir(parents=True, exist_ok=True)
    if not out_dir.is_dir():
        raise PinError(f"download directory is not a directory: {out_dir}")
    for asset in assets:
        name = asset.get("name")
        if (
            not isinstance(name, str)
            or not name
            or name in (".", "..")
            or "/" in name
            or "\\" in name
            or "\x00" in name
        ):
            raise PinError(f"release {repo}@{tag} has an unsafe asset name {name!r}")
        url = asset.get("url")
        if not isinstance(url, str) or not url.startswith("https://"):
            raise PinError(f"release asset {name!r} has no https download URL")
        dest = out_dir / name
        request = urllib.request.Request(
            url, headers={"User-Agent": pu.USER_AGENT}, method="GET"
        )
        try:
            with urllib.request.urlopen(request, timeout=pu.HTTP_TIMEOUT) as response:
                final = response.geturl()
                if not final.startswith("https://"):
                    raise PinError(f"download redirected to non-https URL: {final}")
                with dest.open("wb") as fh:
                    while True:
                        chunk = response.read(1 << 20)
                        if not chunk:
                            break
                        fh.write(chunk)
        except PinError:
            raise
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            raise PinError(f"cannot download {url}: {exc}") from exc
        if isinstance(asset.get("size"), int) and dest.stat().st_size != asset["size"]:
            raise PinError(
                f"downloaded {name} size {dest.stat().st_size} != API size {asset['size']}"
            )
    return out_dir


def _archive_version(asset_id: str, archive: Any) -> Optional[str]:
    if not isinstance(archive, str) or not archive.startswith(asset_id + "-"):
        return None
    match = re.fullmatch(
        r"([0-9]+\.[0-9]+\.[0-9]+)\.tar\.gz", archive[len(asset_id) + 1 :]
    )
    return match.group(1) if match else None


def _version_key(version: str) -> tuple[int, int, int]:
    parts = version.split(".")
    return (int(parts[0]), int(parts[1]), int(parts[2]))


def _validate_existing_transition(
    existing: dict[str, Any],
    entry: dict[str, Any],
    *,
    cfg: Optional[dict[str, Any]] = None,
) -> None:
    """Fail closed on removed IDs, non-monotonic or mutated data archives."""
    old_artifacts = {
        str(art["id"]): art
        for art in existing.get("expected_artifacts", [])
        if isinstance(art, dict) and isinstance(art.get("id"), str)
    }
    new_artifacts = {
        str(art["id"]): art
        for art in entry.get("expected_artifacts", [])
        if isinstance(art, dict) and isinstance(art.get("id"), str)
    }
    removed = sorted(set(old_artifacts) - set(new_artifacts))
    if removed:
        raise PinError(
            f"{entry['id']}: removed asset IDs {removed} require manual review"
        )
    added = sorted(set(new_artifacts) - set(old_artifacts))
    if added:
        policy = (cfg or {}).get("new_asset_policy")
        if not isinstance(policy, dict):
            raise PinError(
                f"{entry['id']}: new asset IDs {added} are not allowlisted"
            )
        for asset_id in added:
            new = new_artifacts[asset_id]
            new_archive = new.get("archive")
            new_version = _archive_version(asset_id, new_archive)
            if re.fullmatch(policy["id_pattern"], asset_id) is None:
                raise PinError(
                    f"{entry['id']}: new asset id {asset_id!r} is not allowlisted"
                )
            if new_version != policy["asset_version"]:
                raise PinError(
                    f"{entry['id']}: new asset {asset_id!r} must start at "
                    f"{policy['asset_version']} (got {new_version!r})"
                )
    for asset_id in sorted(set(old_artifacts) & set(new_artifacts)):
        old = old_artifacts[asset_id]
        new = new_artifacts[asset_id]
        old_archive = old.get("archive")
        new_archive = new.get("archive")
        if new_archive == old_archive:
            if (
                new.get("sha256") != old.get("sha256")
                or new.get("size") != old.get("size")
            ):
                raise PinError(
                    f"{entry['id']}: immutable archive {new_archive} changed "
                    "digest/size; bump its asset version instead"
                )
            continue
        old_version = _archive_version(asset_id, old_archive)
        new_version = _archive_version(asset_id, new_archive)
        if old_version is None or new_version is None:
            raise PinError(
                f"{entry['id']}: cannot determine archive versions for {asset_id}: "
                f"{old_archive!r} -> {new_archive!r}"
            )
        if _version_key(new_version) <= _version_key(old_version):
            raise PinError(
                f"{entry['id']}: superseded archive {old_archive!r} must be "
                f"replaced by a newer asset version than {old_version} (got {new_version})"
            )


def _detect_release_version(
    release_dir: Path, engine: str, tag: str
) -> Optional[str]:
    """Read the snapshot active asset version from a combined release manifest."""
    candidates: list[Path] = []
    combined = release_dir / "voicepacks-manifest.json"
    if combined.exists() or combined.is_symlink():
        candidates.append(combined)
    for path in sorted(release_dir.glob("voicepacks-manifest-*.json")):
        candidates.append(path)
    matches: list[str] = []
    for path in candidates:
        doc = _read_release_manifest(path)
        if doc.get("engine") != engine or doc.get("tag") != tag:
            continue
        version = doc.get("asset_version")
        if not isinstance(version, str) or not re.fullmatch(
            r"[0-9]+\.[0-9]+\.[0-9]+", version
        ):
            continue
        if version not in matches:
            matches.append(version)
    if len(matches) == 1:
        return matches[0]
    return None


def _protected_entry_fields(entry: dict[str, Any]) -> dict[str, Any]:
    return {
        "id": entry.get("id"),
        "kind": entry.get("kind"),
        "repo": entry.get("repo"),
        "build_recipe_id": entry.get("build_recipe_id"),
        "license": entry.get("license"),
        "track_latest": entry.get("track_latest"),
        "asset_watch": entry.get("asset_watch"),
        "release_tag_pattern": entry.get("release_tag_pattern"),
    }


def main(argv: Optional[list[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--engine", required=True)
    parser.add_argument("--release-dir", type=Path, default=None)
    parser.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    parser.add_argument("--allowlist", type=Path, default=None)
    parser.add_argument("--work-dir", type=Path, default=REPO_ROOT / "build" / "voicepacks")
    parser.add_argument("--tag", default=None)
    parser.add_argument("--version", default=None)
    parser.add_argument("--allow-release-change", action="store_true")
    parser.add_argument("--write-lock", action="store_true")
    args = parser.parse_args(argv)
    try:
        lock = pu.load_lock(args.lock)
        cfg = _engine_config(args.engine, args.allowlist)
        tag = args.tag or cfg["tag"]
        existing = None
        for item in lock.get("entries", []):
            if isinstance(item, dict) and item.get("id") == cfg["entry"]:
                existing = item
                break
        expected_asset_ids: Optional[list[str]] = None
        if existing is not None:
            expected_asset_ids = sorted(
                str(art["id"])
                for art in existing.get("expected_artifacts", [])
                if isinstance(art, dict) and isinstance(art.get("id"), str)
            )
        if args.release_dir is not None:
            release_dir = args.release_dir
        else:
            release_dir = args.work_dir / args.engine / tag
            download_release_assets(
                repo=cfg["repo"],
                tag=tag,
                out_dir=release_dir,
                token=os.environ.get(pu.DEFAULT_TOKEN_ENV, ""),
            )
        version = args.version
        if version is None:
            version = _detect_release_version(release_dir, args.engine, tag)
        entry = build_entry(
            args.engine,
            release_dir,
            args.tag,
            version,
            allowlist_path=args.allowlist,
            expected_asset_ids=expected_asset_ids,
            allow_release_change=args.allow_release_change,
        )
        if existing is not None:
            _validate_existing_transition(existing, entry, cfg=cfg)
        if existing is not None and _protected_entry_fields(existing) != _protected_entry_fields(entry):
            raise PinError(
                f"{entry['id']}: data update would change protected lock metadata "
                "(repo/recipe/license/watch flags); manual review is required"
            )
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
