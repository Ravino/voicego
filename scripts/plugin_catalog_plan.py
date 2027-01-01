#!/usr/bin/env python3
"""Plan a targeted, incremental schema-2 plugin catalog publish.

The planner is the single source of truth for what a publish run rebuilds,
reuses, smokes and verifies (ADR-0023).  It verifies the published signed
catalog base and every referenced remote asset, compares the desired in-repo
state (engine plugin versions, build-revision pins, lock expected artifacts and
catalog metadata) with the published index, and emits an allowlisted plan for
the workflow matrices.  It never signs, uploads, or mutates the repository.

Usage:
  python3 scripts/plugin_catalog_plan.py plan \\
      --repo . --base-dir build/base-catalog --assets-json build/base-assets.json \\
      --targets auto --arches all --mode publish \\
      --out build/catalog-plan.json [--github-output "$GITHUB_OUTPUT"]

``--base-dir`` holds the verified fetched ``plugin-index-v2.json``,
``.sig`` and ``SHA256SUMS``; ``--assets-json`` is the GitHub release assets
metadata list (name/size/digest).  Offline tests call the same library with
local fixtures.  Fail-closed conditions: unknown/unallowlisted target, bad
arch, missing/malformed pin, unsigned/tampered base index, remote asset
digest/size mismatch, same-version build-revision drift, frozen legacy
inventory drift.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Any, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import build_plugin_catalog as builder  # noqa: E402
import plugin_build_revisions as build_revisions  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_legacy_release as legacy_release  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402


class PlanError(Exception):
    """Raised for fail-closed planning errors."""


SUPPORTED_ENGINES = (
    "rhvoice",
    "espeak",
    "espeak-ng",
    "piper",
    "piper-streaming",
    "newfon",
    "granit",
    "lumen",
    "vesper",
    "zarya",
    "kadet",
    "largo",
    "tremola",
)
ARCHES = ("amd64", "arm64")
ARCH_RUNNERS = {"amd64": "ubuntu-24.04", "arm64": "ubuntu-24.04-arm"}

# Data build units.  The core data assets are produced together by the
# digest-pinned container recipe, so they form one build target.  External
# engine repositories publish their data as immutable voicepacks-vN releases
# staged by the thin build_<engine>_voice_assets.py verifiers.
DATA_GROUPS: dict[str, dict[str, Any]] = {
    "core": {
        "engines": ("espeak-ng", "newfon"),
        "recipes": (
            "espeak-ng-data-build-v1",
            "newfon-rulex-data-build-v1",
        ),
    },
    "espeak": {"engines": ("espeak",), "recipes": ("espeak-voice-pack-release-v1",)},
    "rhvoice": {"engines": ("rhvoice",), "recipes": ("rhvoice-voice-pack-release-v1",)},
    "piper": {"engines": ("piper",), "recipes": ("piper-model-release-v1",)},
    "granit": {"engines": ("granit",), "recipes": ("granit-voice-pack-release-v1",)},
    "lumen": {"engines": ("lumen",), "recipes": ("lumen-voice-pack-release-v1",)},
    "vesper": {"engines": ("vesper",), "recipes": ("vesper-voice-pack-release-v1",)},
    "zarya": {"engines": ("zarya",), "recipes": ("zarya-voice-pack-release-v1",)},
    "kadet": {"engines": ("kadet",), "recipes": ("kadet-voice-pack-release-v1",)},
    "largo": {"engines": ("largo",), "recipes": ("largo-voice-pack-release-v1",)},
    "tremola": {"engines": ("tremola",), "recipes": ("tremola-voice-pack-release-v1",)},
    "piper-streaming": {
        "engines": ("piper-streaming",),
        "recipes": ("piper-streaming-voice-pack-release-v1",),
    },
}

DATA_ENTRY_BY_ENGINE: dict[str, str] = {
    "rhvoice": "rhvoice-voice-packs",
    "espeak": "espeak-voice-packs",
    "piper": "piper-voice-packs",
    "espeak-ng": "espeak-ng-data",
    "newfon": "newfon-rulex-data",
    "granit": "granit-voice-packs",
    "lumen": "lumen-voice-packs",
    "vesper": "vesper-voice-packs",
    "zarya": "zarya-voice-packs",
    "kadet": "kadet-voice-packs",
    "largo": "largo-voice-packs",
    "tremola": "tremola-voice-packs",
    "piper-streaming": "piper-streaming-voice-packs",
}
ALIAS_DATA_GROUP: dict[str, str] = {
    engine: ("core" if engine in DATA_GROUPS["core"]["engines"] else engine)
    for engine in DATA_ENTRY_BY_ENGINE
}

CANONICAL_SMOKE_IDS = {"amd64": "debian-12", "arm64": "debian-11"}
# Cross-engine bootstrap dependencies of scripts/smoke_install_2_8.sh flows.
# The rhvoice flow starts a daemon with newfon before installing rhvoice with
# --recommended to exercise one live reload; keep the bootstrap engine in the
# slim smoke catalog without adding it to the selected engine rows.
SMOKE_FLOW_BOOTSTRAP_ENGINES: dict[str, tuple[str, ...]] = {
    "rhvoice": ("newfon",),
}
ALL_TARGET_TOKENS = (
    ["engine:" + engine for engine in SUPPORTED_ENGINES]
    + ["data:" + group for group in DATA_GROUPS]
    + ["models:piper"]
)


def _sha256_bytes(data: bytes) -> str:
    return common.sha256_bytes(data)


def _canonical_json_bytes(value: Any) -> bytes:
    return common.canonical_json(value)


def _sha256_file(path: Path) -> str:
    import hashlib

    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _read_regular(path: Path, what: str) -> bytes:
    try:
        mode = path.lstat().st_mode
    except OSError as exc:
        raise PlanError(f"missing {what} {path}: {exc}") from exc
    import stat

    if stat.S_ISLNK(mode) or not stat.S_ISREG(mode):
        raise PlanError(f"{what} must be a regular non-symlink file: {path}")
    try:
        return path.read_bytes()
    except OSError as exc:
        raise PlanError(f"cannot read {what} {path}: {exc}") from exc


def trio_digest(index: bytes, sig: bytes, sums: bytes) -> str:
    return _sha256_bytes(
        _canonical_json_bytes(
            {
                "plugin-index-v2.json": _sha256_bytes(index),
                "plugin-index-v2.json.sig": _sha256_bytes(sig),
                "SHA256SUMS": _sha256_bytes(sums),
            }
        )
    )


def _asset_reference_details(catalog: dict[str, Any]) -> dict[str, tuple[str, int]]:
    refs: dict[str, tuple[str, int]] = {}
    plugins = catalog.get("plugins")
    if not isinstance(plugins, dict):
        raise PlanError("base catalog has no plugins mapping")

    def add(name: str, sha: Any, size: Any, where: str) -> None:
        if not isinstance(name, str) or not name or "/" in name or name in {".", ".."}:
            raise PlanError(f"{where}: invalid asset name {name!r}")
        if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
            raise PlanError(f"{where}: invalid sha256 for {name!r}")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            raise PlanError(f"{where}: invalid size for {name!r}")
        previous = refs.get(name)
        if previous is not None and previous != (sha, size):
            raise PlanError(f"{where}: conflicting digest/size for {name!r}")
        refs[name] = (sha, size)

    def basename(url: Any, where: str) -> str:
        if not isinstance(url, str) or "/" not in url:
            raise PlanError(f"{where}: invalid asset URL {url!r}")
        return url.rsplit("/", 1)[1]

    for engine, plugin in sorted(plugins.items()):
        if not isinstance(plugin, dict):
            raise PlanError(f"base catalog plugin {engine!r} is not an object")
        for version, vdoc in sorted((plugin.get("versions") or {}).items()):
            if not isinstance(vdoc, dict):
                raise PlanError(f"base catalog {engine}@{version} is not an object")
            for asset in vdoc.get("assets") or []:
                if not isinstance(asset, dict):
                    continue
                if asset.get("variant") != "bundled":
                    continue
                name = basename(asset.get("url"), f"base {engine}@{version}")
                add(name, asset.get("sha256"), asset.get("size"), f"base {engine}@{version}")
        for desc in plugin.get("assets") or []:
            if not isinstance(desc, dict):
                continue
            for art in desc.get("artifacts") or []:
                if not isinstance(art, dict):
                    continue
                if art.get("variant") != "data":
                    continue
                name = basename(art.get("url"), f"base {engine} asset {desc.get('id')}")
                add(name, art.get("sha256"), art.get("size"), f"base {engine} asset {desc.get('id')}")
    return refs


def _external_reference_digests(catalog: dict[str, Any]) -> dict[str, str]:
    """Checksums for catalog data assets hosted outside the catalog release.

    Option B stores classic piper model archives on the engine repository's
    immutable voicepacks-v1 release; their SHA256SUMS entries are covered by
    the signed catalog but never exist as plugin-catalog release assets.
    """
    result: dict[str, str] = {}
    plugins = catalog.get("plugins")
    if not isinstance(plugins, dict):
        return result
    for engine, plugin in plugins.items():
        base = metadata.EXTERNAL_DATA_URL_BASES.get(engine)
        if not base or not isinstance(plugin, dict):
            continue
        prefix = base.rstrip("/") + "/"
        for desc in plugin.get("assets") or []:
            if not isinstance(desc, dict):
                continue
            for art in desc.get("artifacts") or []:
                if not isinstance(art, dict) or art.get("variant") != "data":
                    continue
                url = art.get("url")
                digest = art.get("sha256")
                if not isinstance(url, str) or not url.startswith(prefix):
                    continue
                name = url.rsplit("/", 1)[-1]
                if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest):
                    continue
                result[name] = digest
                sidecar = f"{digest}  {name}\n".encode("ascii")
                result[name + ".sha256"] = _sha256_bytes(sidecar)
    return result


def _release_asset_digest(asset: dict[str, Any], name: str) -> str:
    digest = asset.get("digest")
    if not isinstance(digest, str) or not digest.lower().startswith("sha256:"):
        raise PlanError(f"release asset {name!r} has no sha256 digest metadata")
    value = digest.split(":", 1)[1].lower()
    if not re.fullmatch(r"[0-9a-f]{64}", value):
        raise PlanError(f"release asset {name!r} has malformed digest")
    return value


def verify_signed_base(
    *,
    base_dir: Path,
    assets: list[dict[str, Any]],
    trust_key_b64: str,
    trust_key_id: str = "",
) -> dict[str, Any]:
    """Verify the published base trio, signature, index and remote assets."""
    index_bytes = _read_regular(base_dir / builder.INDEX_FILENAME, "base catalog index")
    sig_bytes = _read_regular(base_dir / builder.INDEX_SIG_FILENAME, "base catalog signature")
    sums_bytes = _read_regular(base_dir / builder.SHA256SUMS_FILENAME, "base SHA256SUMS")
    try:
        index_doc = json.loads(index_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PlanError(f"base catalog index is not valid JSON: {exc}") from exc
    if not isinstance(index_doc, dict) or index_doc.get("schema_version") != 2:
        raise PlanError("base catalog index must be schema_version 2")
    if common.canonical_json(index_doc) != index_bytes:
        raise PlanError("base catalog index is not canonical JSON")
    try:
        common.validate_catalog(index_doc)
    except common.CatalogError as exc:
        raise PlanError(f"base catalog index invalid: {exc}") from exc
    try:
        sig, key_id = common.parse_signature_envelope(sig_bytes)
    except common.CatalogError as exc:
        raise PlanError(f"base index signature invalid: {exc}") from exc
    if not trust_key_b64:
        raise PlanError("trust key is not configured")
    if not common.verify_ed25519(common.INDEX_SIG_DOMAIN, index_bytes, sig, trust_key_b64):
        raise PlanError("base index signature does not verify with the configured trust key")
    if trust_key_id and key_id and key_id != trust_key_id:
        raise PlanError(f"base index key_id {key_id!r} != configured trust key id {trust_key_id!r}")
    try:
        sums_text = sums_bytes.decode("ascii")
    except UnicodeDecodeError as exc:
        raise PlanError(f"base SHA256SUMS is not ASCII: {exc}") from exc
    try:
        sums = builder._parse_sha256sums(sums_text, context="base SHA256SUMS")
    except common.CatalogError as exc:
        raise PlanError(str(exc)) from exc
    refs = _asset_reference_details(index_doc)
    external_refs = _external_reference_digests(index_doc)
    expected: dict[str, str] = {}
    for name, (digest, _size) in refs.items():
        expected[name] = digest
        expected[name + ".sha256"] = _sha256_bytes(f"{digest}  {name}\n".encode("ascii"))
    expected[builder.INDEX_FILENAME] = _sha256_bytes(index_bytes)
    expected[builder.INDEX_SIG_FILENAME] = _sha256_bytes(sig_bytes)
    missing = sorted(set(expected) - set(sums))
    extra = sorted(set(sums) - set(expected))
    if missing or extra:
        raise PlanError(
            f"base SHA256SUMS coverage mismatch: missing={missing} extra={extra}"
        )
    for name in sorted(expected):
        if sums[name] != expected[name]:
            raise PlanError(f"base SHA256SUMS digest mismatch for {name!r}")

    by_name: dict[str, dict[str, Any]] = {}
    for item in assets:
        if not isinstance(item, dict) or not isinstance(item.get("name"), str):
            raise PlanError("release assets metadata contains a malformed entry")
        name = item["name"]
        if name in by_name:
            raise PlanError(f"release has duplicate asset name {name!r}")
        by_name[name] = item

    def verify_remote(name: str, expected_sha: str, expected_size: int, what: str) -> None:
        asset = by_name.get(name)
        if asset is None:
            raise PlanError(f"missing remote asset {name!r} ({what})")
        size = asset.get("size")
        if isinstance(size, bool) or not isinstance(size, int) or size != expected_size:
            raise PlanError(
                f"remote asset {name!r} size {size!r} != expected {expected_size} ({what})"
            )
        remote_sha = _release_asset_digest(asset, name)
        if remote_sha != expected_sha:
            raise PlanError(
                f"remote asset {name!r} digest mismatch ({what}): {remote_sha} != {expected_sha}"
            )

    for name, (digest, size) in sorted(refs.items()):
        if name in external_refs:
            if external_refs[name] != digest:
                raise PlanError(f"external catalog asset {name!r} digest mismatch")
            continue
        verify_remote(name, digest, size, "referenced catalog asset")
        sidecar = name + ".sha256"
        sidecar_bytes = f"{digest}  {name}\n".encode("ascii")
        if sidecar in external_refs:
            if external_refs[sidecar] != _sha256_bytes(sidecar_bytes):
                raise PlanError(f"external catalog sidecar {sidecar!r} digest mismatch")
            continue
        verify_remote(sidecar, _sha256_bytes(sidecar_bytes), len(sidecar_bytes), "asset sidecar")
    verify_remote(builder.INDEX_FILENAME, _sha256_bytes(index_bytes), len(index_bytes), "index")
    verify_remote(
        builder.INDEX_SIG_FILENAME, _sha256_bytes(sig_bytes), len(sig_bytes), "signature"
    )
    verify_remote(
        builder.SHA256SUMS_FILENAME, _sha256_bytes(sums_bytes), len(sums_bytes), "checksums"
    )

    frozen = legacy_release.load_frozen_legacy_inventory()
    for name, entry in sorted(frozen.items()):
        verify_remote(name, entry["sha256"], entry["size"], "frozen schema-1 legacy asset")

    return {
        "catalog": index_doc,
        "refs": refs,
        "by_name": by_name,
        "index_sha256": _sha256_bytes(index_bytes),
        "trio_sha256": trio_digest(index_bytes, sig_bytes, sums_bytes),
        "index_bytes": index_bytes,
        "sig_bytes": sig_bytes,
        "sums_bytes": sums_bytes,
        "sums": sums,
        "frozen_legacy_count": len(frozen),
    }


def verify_base_unchanged(
    *,
    base_dir: Path,
    assets: list[dict[str, Any]],
    trust_key_b64: str,
    trust_key_id: str = "",
    expected_index_sha256: str,
    expected_trio_sha256: str,
) -> dict[str, Any]:
    """Re-verify the published base and abort if another publish landed."""
    state = verify_signed_base(
        base_dir=base_dir,
        assets=assets,
        trust_key_b64=trust_key_b64,
        trust_key_id=trust_key_id,
    )
    if state["index_sha256"] != expected_index_sha256:
        raise PlanError(
            "published base index digest changed since planning: "
            f"{state['index_sha256']} != {expected_index_sha256}"
        )
    if state["trio_sha256"] != expected_trio_sha256:
        raise PlanError(
            "published base catalog trio digest changed since planning: "
            f"{state['trio_sha256']} != {expected_trio_sha256}"
        )
    return state


def load_lock(path: Path) -> dict[str, Any]:
    try:
        doc = json.loads(_read_regular(path, "upstream lock").decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PlanError(f"upstream lock is invalid JSON: {exc}") from exc
    if not isinstance(doc, dict) or not isinstance(doc.get("entries"), list):
        raise PlanError("upstream lock has no entries list")
    return doc


def _lock_expected_by_id(lock: dict[str, Any], entry_id: str) -> dict[str, dict[str, Any]]:
    for entry in lock["entries"]:
        if isinstance(entry, dict) and entry.get("id") == entry_id:
            result: dict[str, dict[str, Any]] = {}
            for art in entry.get("expected_artifacts") or []:
                if isinstance(art, dict) and isinstance(art.get("id"), str):
                    result[art["id"]] = art
            return result
    return {}


def _published_data_descriptors(base_catalog: dict[str, Any], engine: str) -> dict[str, dict[str, Any]]:
    plugin = (base_catalog.get("plugins") or {}).get(engine)
    if not isinstance(plugin, dict):
        return {}
    result: dict[str, dict[str, Any]] = {}
    for desc in plugin.get("assets") or []:
        if not isinstance(desc, dict) or not isinstance(desc.get("id"), str):
            continue
        result[desc["id"]] = desc
    return result


def _descriptor_data_artifact(desc: dict[str, Any]) -> Optional[dict[str, Any]]:
    for art in desc.get("artifacts") or []:
        if isinstance(art, dict) and art.get("variant") == "data":
            return art
    return None


def _template_archive_identity(engine: str, template: dict[str, Any], url_base: str) -> dict[str, Any]:
    """Expected archive name/sha/size for a data template if the metadata embeds them."""
    asset_id = template["id"]
    asset_version = template.get("asset_version", "1.0.0")
    archive = metadata.data_archive_name(asset_id, asset_version)
    payload = {
        "id": asset_id,
        "asset_version": asset_version,
        "archive": archive,
        "url": metadata.data_url_base(engine, url_base).rstrip("/") + "/" + archive,
    }
    return payload


def _data_target_state(
    *,
    engine: str,
    base_catalog: dict[str, Any],
    lock: dict[str, Any],
    url_base: str,
) -> dict[str, Any]:
    """Classify one engine's data assets: unchanged, metadata-refresh or rebuild."""
    templates = metadata.asset_templates(engine)
    published = _published_data_descriptors(base_catalog, engine)
    if not templates:
        return {"engine": engine, "status": "none", "reasons": []}
    reasons: list[str] = []
    rebuild = False
    if not published:
        return {
            "engine": engine,
            "status": "rebuild",
            "reasons": ["engine data descriptors missing from published catalog"],
        }
    expected_entry = _lock_expected_by_id(lock, DATA_ENTRY_BY_ENGINE.get(engine, ""))
    if engine in DATA_ENTRY_BY_ENGINE and not expected_entry:
        raise PlanError(
            f"missing or malformed lock entry {DATA_ENTRY_BY_ENGINE.get(engine)!r} for engine {engine}"
        )
    for template in templates:
        asset_id = template["id"]
        desc = published.get(asset_id)
        if desc is None:
            rebuild = True
            reasons.append(f"published catalog lacks data asset {asset_id}")
            continue
        if desc.get("asset_version") != template.get("asset_version"):
            rebuild = True
            reasons.append(
                f"{asset_id} asset_version {desc.get('asset_version')!r} != "
                f"template {template.get('asset_version')!r}"
            )
            continue
        art = _descriptor_data_artifact(desc)
        if art is None:
            raise PlanError(f"published {engine} asset {asset_id} has no data artifact")
        expected_identity = _template_archive_identity(engine, template, url_base)
        expected_archive = expected_identity["archive"]
        if art.get("url") != expected_identity["url"] or desc.get("id") != asset_id:
            rebuild = True
            reasons.append(f"{asset_id} archive URL differs from metadata template")
            continue
        lock_art = expected_entry.get(asset_id)
        if lock_art is not None:
            if "sha256" in lock_art and art.get("sha256") != lock_art.get("sha256"):
                rebuild = True
                reasons.append(f"{asset_id} sha256 differs from lock expected artifact")
            if "size" in lock_art and art.get("size") != lock_art.get("size"):
                rebuild = True
                reasons.append(f"{asset_id} size differs from lock expected artifact")
            if "archive" in lock_art and lock_art.get("archive") not in (None, expected_archive):
                rebuild = True
                reasons.append(
                    f"{asset_id} lock archive {lock_art.get('archive')!r} != {expected_archive!r}"
                )
        else:
            raise PlanError(f"lock entry for {engine} lacks expected artifact {asset_id!r}")
        # Non-archive descriptor metadata (license/display fields) may change
        # without rebuilding an archive.
        for field in ("license", "license_url", "license_class", "display_name", "description"):
            if field in template and desc.get(field) != template.get(field):
                reasons.append(f"{asset_id} metadata field {field} differs")
    if rebuild:
        status = "rebuild"
    elif reasons:
        status = "refresh"
    else:
        status = "unchanged"
    return {"engine": engine, "status": status, "reasons": reasons}


def parse_requested_targets(raw: str) -> list[str]:
    value = (raw or "auto").strip()
    if not value:
        raise PlanError("targets must not be empty")
    if value in {"auto", "all"}:
        return [value]
    tokens = [part.strip() for part in value.split(",")]
    if any(not token for token in tokens):
        raise PlanError(f"invalid targets list {raw!r}")
    allowed = set(ALL_TARGET_TOKENS) | {
        "data:" + alias for alias in ALIAS_DATA_GROUP
    }
    result: list[str] = []
    for token in tokens:
        if token in {"all", "auto"}:
            if len(tokens) != 1:
                raise PlanError(f"{token!r} cannot be combined with other targets")
        if token not in allowed:
            raise PlanError(
                f"unknown or unallowlisted target {token!r}; allowed: "
                + ", ".join(sorted(allowed))
            )
        if token not in result:
            result.append(token)
    return result


def parse_arches(raw: str) -> list[str]:
    value = (raw or "all").strip()
    if value in {"", "all"}:
        return list(ARCHES)
    parts = [part.strip() for part in value.split(",")]
    if not parts or any(part not in ARCHES for part in parts):
        raise PlanError(f"unsupported arches {raw!r}; allowed: all, amd64, arm64")
    if len(set(parts)) != len(parts):
        raise PlanError(f"duplicate arches in {raw!r}")
    return [arch for arch in ARCHES if arch in parts]


def parse_smoke_lock(path: Path) -> list[dict[str, Any]]:
    try:
        lock = json.loads(_read_regular(path, "smoke image lock").decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PlanError(f"invalid smoke image lock: {exc}") from exc
    if not isinstance(lock, dict) or lock.get("schema_version") != 2:
        raise PlanError("smoke image lock schema_version must be 2")
    rows: list[dict[str, Any]] = []
    for arch in ARCHES:
        entry = (lock.get("arches") or {}).get(arch)
        if not isinstance(entry, dict) or not isinstance(entry.get("images"), list):
            raise PlanError(f"smoke image lock missing {arch} images")
        for item in entry["images"]:
            if not isinstance(item, dict):
                raise PlanError("smoke image lock entry is not an object")
            for field in ("id", "image", "digest", "glibc", "role"):
                if not isinstance(item.get(field), str) or not item[field]:
                    raise PlanError(f"smoke image lock {arch} entry missing {field}")
            rows.append(
                {
                    "id": item["id"],
                    "arch": arch,
                    "runner": ARCH_RUNNERS[arch],
                    "image": item["image"],
                    "digest": item["digest"],
                    "glibc": item["glibc"],
                    "role": item["role"],
                }
            )
    return rows


def _engine_pin_state(
    repo: Path,
    version: str,
    pins: dict[str, dict[str, str]],
    engine: str,
) -> Optional[str]:
    try:
        return build_revisions.resolve_revision(pins, engine, version)
    except build_revisions.BuildRevisionError as exc:
        raise PlanError(f"missing or malformed build-revision pin for {engine}@{version}: {exc}") from exc


def _published_version(base_catalog: dict[str, Any], engine: str) -> Optional[str]:
    plugin = (base_catalog.get("plugins") or {}).get(engine)
    if not isinstance(plugin, dict):
        return None
    versions = plugin.get("versions") or {}
    if not isinstance(versions, dict) or not versions:
        return None
    # The current published version is the highest semver key present.
    def key(value: str) -> tuple[int, ...]:
        match = re.fullmatch(r"([0-9]+)\.([0-9]+)\.([0-9]+)(?:[.-].*)?", value)
        if not match:
            return (-1,)
        return tuple(int(part) for part in match.groups())

    return sorted(versions, key=key)[-1]


def compute_plan(
    *,
    repo: Path,
    lock_path: Path,
    revisions_path: Path,
    base: dict[str, Any],
    requests: list[str],
    arches_requested: list[str],
    mode: str,
    targets_raw: str,
    smoke_rows_all: list[dict[str, Any]],
    changed_paths: Optional[list[str]] = None,
    event_name: str = "workflow_dispatch",
    explicit_core_gate: Optional[bool] = None,
) -> dict[str, Any]:
    base_catalog = base["catalog"]
    lock = load_lock(lock_path)
    try:
        pins_doc = json.loads(_read_regular(revisions_path, "build-revisions pins").decode("utf-8"))
        pins = build_revisions.validate_pins_document(pins_doc, str(revisions_path))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise PlanError(f"invalid build-revisions pins: {exc}") from exc
    except build_revisions.BuildRevisionError as exc:
        raise PlanError(str(exc)) from exc

    url_base = common.DEFAULT_URL_BASE
    all_mode = requests == ["all"]
    auto_mode = requests == ["auto"]
    explicit_engines: set[str] = set()
    explicit_data_groups: set[str] = set()
    if not auto_mode and not all_mode:
        for token in requests:
            if token.startswith("engine:"):
                explicit_engines.add(token.split(":", 1)[1])
            elif token.startswith("data:"):
                group = ALIAS_DATA_GROUP.get(token.split(":", 1)[1], token.split(":", 1)[1])
                explicit_data_groups.add(group)
            elif token == "models:piper":
                # Retained alias for the classic piper model data group.
                explicit_data_groups.add("piper")
    if all_mode:
        explicit_engines = set(SUPPORTED_ENGINES)
    desired_versions_by_engine: dict[str, str] = {}
    native_rebuild: dict[str, list[str]] = {}
    native_reuse: dict[str, list[str]] = {}
    refresh_engines: set[str] = set()
    data_rebuild: dict[str, list[str]] = {}
    data_refresh_engines: set[str] = set()
    reasons: list[str] = []

    for engine in SUPPORTED_ENGINES:
        try:
            desired_version = build_revisions.detect_plugin_version(engine, repo)
        except build_revisions.BuildRevisionError as exc:
            raise PlanError(str(exc)) from exc
        desired_versions_by_engine[engine] = desired_version
        pin = _engine_pin_state(repo, desired_version, pins, engine)
        published_version = _published_version(base_catalog, engine)
        plugin = (base_catalog.get("plugins") or {}).get(engine)
        base_version_doc = (
            (plugin.get("versions") or {}).get(desired_version)
            if isinstance(plugin, dict)
            else None
        )
        if base_version_doc is not None:
            # Same version is already published. Fail closed when a 40-hex
            # provenance revision matches a build pin and disagrees.
            base_source_revision = base_version_doc.get("source_revision")
            if (
                not all_mode
                and isinstance(base_source_revision, str)
                and re.fullmatch(r"[0-9a-f]{40}", base_source_revision)
                and base_source_revision != pin
                and engine in {"granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola", "newfon"}
            ):
                raise PlanError(
                    f"{engine}@{desired_version} published with source_revision "
                    f"{base_source_revision} but build pin is {pin}; bump pluginVersion "
                    "instead of reusing a version with a different pin"
                )
            if all_mode:
                reasons.append(f"{engine}@{desired_version} full rebuild requested")
                native_rebuild[engine] = list(arches_requested)
            else:
                # Explicitly requesting an engine that is already published with
                # the desired version is a verification/reuse request, not a rebuild.
                if engine in explicit_engines:
                    reasons.append(f"{engine}@{desired_version} already published; reusing immutable assets")
                native_reuse[engine] = list(arches_requested if engine in explicit_engines else ARCHES)
        else:
            if published_version is None:
                reasons.append(f"{engine}@{desired_version} missing from published catalog")
            else:
                reasons.append(
                    f"{engine}@{desired_version} not published (base has {published_version})"
                )
            if not (auto_mode or all_mode or engine in explicit_engines):
                # Explicit other target does not implicitly rebuild this engine.
                continue
            native_rebuild[engine] = list(arches_requested)

    for engine in SUPPORTED_ENGINES:
        state = _data_target_state(
            engine=engine,
            base_catalog=base_catalog,
            lock=lock,
            url_base=url_base,
        )
        status = state["status"]
        if status in {"rebuild", "refresh"}:
            reasons.extend(f"{engine}: {reason}" for reason in state["reasons"])
        group = ALIAS_DATA_GROUP[engine]
        if status == "rebuild" or (all_mode and status != "none"):
            if auto_mode or all_mode or group in explicit_data_groups or engine in explicit_data_groups:
                data_rebuild.setdefault(group, []).append(engine)
        elif status == "refresh":
            if auto_mode or all_mode or group in explicit_data_groups or engine in explicit_data_groups:
                data_refresh_engines.add(engine)

    # Explicit engine requests for engines that only need metadata/data refresh
    # still allow a native rebuild? No: explicit unchanged targets reuse bytes.
    # Explicit data target that matches the lock but isn't stale is a verify.
    for engine in sorted(explicit_engines):
        if engine not in native_rebuild and engine not in native_reuse:
            if not auto_mode and not all_mode:
                reasons.append(f"{engine} already published; reusing immutable assets")

    # A partial-architecture native rebuild would publish a version without
    # the other published architecture and silently drop it from the catalog.
    # Require an explicit full arch set for native rebuilds (data/metadata-only
    # publishes may still target a subset and keep base entries verbatim).
    for engine in sorted(native_rebuild):
        plugin = (base_catalog.get("plugins") or {}).get(engine)
        published_arches: set[str] = set()
        if isinstance(plugin, dict):
            for vdoc in (plugin.get("versions") or {}).values():
                if not isinstance(vdoc, dict):
                    continue
                for asset in vdoc.get("assets") or []:
                    if (
                        isinstance(asset, dict)
                        and asset.get("variant") == "bundled"
                        and asset.get("arch") in ARCHES
                    ):
                        published_arches.add(str(asset["arch"]))
        missing_arches = sorted(published_arches - set(arches_requested))
        if missing_arches:
            raise PlanError(
                f"native rebuild of {engine} requested for arches "
                f"{arches_requested}, but the published catalog has assets for "
                f"{sorted(published_arches)}; dropping unselected arches is not "
                "allowed (rebuild all published arches or use a data/metadata target)"
            )

    # Build matrices.
    build_rows: list[dict[str, str]] = []
    for engine in sorted(native_rebuild):
        for arch in native_rebuild[engine]:
            build_rows.append({"engine": engine, "arch": arch, "runner": ARCH_RUNNERS[arch]})
    data_rows: list[dict[str, Any]] = []
    # Under an explicit engine target that changes native bytes, data targets
    # are not rebuilt unless stale/auto/all.
    for group in sorted(data_rebuild):
        engines = sorted(set(data_rebuild[group]))
        data_rows.append(
            {
                "target": group,
                "engines": ",".join(engines),
                "runner": "ubuntu-24.04",
            }
        )
    assemble_data_only_engines: set[str] = set()
    for group in data_rebuild:
        for engine in data_rebuild[group]:
            if engine not in native_rebuild:
                assemble_data_only_engines.add(engine)
    # Engines whose native bundle is rebuilt do not need a separate data-only
    # refresh: builder attaches rebuilt data manifests or keeps base descriptors.
    for engine in data_refresh_engines:
        if engine not in native_rebuild:
            assemble_data_only_engines.add(engine)
            refresh_engines.add(engine)
    for engine in explicit_engines:
        if engine in native_rebuild:
            continue
        if engine in data_refresh_engines or engine in assemble_data_only_engines:
            continue
        # Explicit engine with no native/data change: refresh metadata only if
        # metadata differs; otherwise pure reuse.
        templates_differ = False
        plugin = (base_catalog.get("plugins") or {}).get(engine)
        if isinstance(plugin, dict):
            published = {d.get("id"): d for d in plugin.get("assets") or [] if isinstance(d, dict)}
            for template in metadata.asset_templates(engine):
                desc = published.get(template["id"])
                if expected := template.get("asset_version"):
                    if desc is None or desc.get("asset_version") != expected:
                        templates_differ = True
        if templates_differ:
            assemble_data_only_engines.add(engine)
            refresh_engines.add(engine)

    has_native = bool(build_rows)
    has_data = bool(data_rows)
    has_changes = has_native or has_data or bool(assemble_data_only_engines)

    # Data manifests are needed for engines whose data was rebuilt.
    data_manifest_engines = sorted(
        {engine for engines in data_rebuild.values() for engine in engines}
    )

    # Smoke selection.
    smoke_engine_set: set[str] = set(native_rebuild)
    for engine in assemble_data_only_engines:
        smoke_engine_set.add(engine)
    # For a data-only core rebuild, run the owning core engines that changed.
    for engine in data_manifest_engines:
        smoke_engine_set.add(engine)
    changed_engines = sorted(smoke_engine_set)
    # Canonical merged-catalog rows install one changed engine and one
    # unchanged engine whose base entry is copied byte-for-byte into the merged
    # index.  Prefer small, data-light engines so targeted runs stay cheap.
    canonical_engine = ""
    for candidate in ("espeak", "espeak-ng", "zarya", "granit"):
        if candidate not in changed_engines:
            canonical_engine = candidate
            break
    if not canonical_engine:
        for candidate in SUPPORTED_ENGINES:
            if candidate not in changed_engines:
                canonical_engine = candidate
                break
    smoke_catalog_engines = list(changed_engines)
    if canonical_engine and canonical_engine not in smoke_catalog_engines:
        smoke_catalog_engines.append(canonical_engine)
    # Smoke rows may bootstrap a flow with an engine outside the row's selected
    # engines (rhvoice starts newfon first). Keep those bootstrap engines in
    # the slim catalog so install_from_catalog can resolve them offline.
    for flow_engine in list(smoke_catalog_engines):
        for bootstrap in SMOKE_FLOW_BOOTSTRAP_ENGINES.get(flow_engine, ()):
            if bootstrap not in smoke_catalog_engines:
                smoke_catalog_engines.append(bootstrap)
    smoke_catalog_engines = sorted(smoke_catalog_engines)
    canonical_smoke = (
        ",".join(changed_engines + [canonical_engine])
        if canonical_engine
        else ",".join(changed_engines)
    )
    negative_smoke = has_native
    smoke_rows: list[dict[str, Any]] = []
    if has_changes:
        if has_native:
            for row in smoke_rows_all:
                if row["arch"] not in arches_requested:
                    continue
                copy_row = dict(row)
                copy_row["engines"] = ",".join(changed_engines)
                copy_row["canonical"] = ""
                if row["arch"] in CANONICAL_SMOKE_IDS and row["id"] == CANONICAL_SMOKE_IDS[row["arch"]]:
                    copy_row["canonical"] = canonical_smoke
                smoke_rows.append(copy_row)
        else:
            # Data/metadata-only publishes run canonical rows only and no
            # negative glibc matrix.
            for row in smoke_rows_all:
                if row["role"] != "positive":
                    continue
                if row["arch"] not in arches_requested:
                    continue
                if CANONICAL_SMOKE_IDS.get(row["arch"]) != row["id"]:
                    continue
                copy_row = dict(row)
                copy_row["engines"] = ",".join(changed_engines)
                copy_row["canonical"] = canonical_smoke
                smoke_rows.append(copy_row)
    else:
        smoke_rows = []

    # Reuse/reproduce targets.
    reuse_targets: list[str] = []
    for engine in sorted(native_reuse):
        reuse_targets.append(f"engine:{engine}")
    for engine in SUPPORTED_ENGINES:
        if engine not in native_rebuild and engine not in assemble_data_only_engines:
            if engine not in [f"engine:{e}" for e in native_reuse]:
                reuse_targets.append(f"engine:{engine}")
    reproduce_native = [
        {"engine": engine, "arch": arch, "runner": ARCH_RUNNERS[arch]}
        for engine in sorted(native_rebuild)
        for arch in native_rebuild[engine]
    ]
    reproduce_data = sorted(data_rebuild)

    if explicit_core_gate is not None:
        core_gate = explicit_core_gate
    elif event_name == "push":
        pin_metadata_paths = (
            "plugins/upstreams.lock.json",
            "plugins/build-revisions.json",
            "scripts/plugin_catalog_metadata.py",
        )
        # Unknown/zero before SHA (for example a new ref or forced push) must
        # run the core gate rather than assume only pin paths changed.
        core_paths_changed = not changed_paths
        for path in changed_paths or []:
            if core_paths_changed:
                break
            if path.startswith("cmd/voicego-engine-") and path.endswith("/engine.go"):
                continue
            if path.startswith("scripts/build_") and path.endswith("_voice_assets.py"):
                continue
            if path in pin_metadata_paths:
                continue
            core_paths_changed = True
            break
        core_gate = core_paths_changed
    else:
        core_gate = True

    plan = {
        "schema_version": 1,
        "mode": mode,
        "targets_requested": targets_raw,
        "targets_resolved": requests,
        "arches": arches_requested,
        "base_index_sha256": base["index_sha256"],
        "base_trio_sha256": base["trio_sha256"],
        "base_assets_count": len(base["by_name"]),
        "frozen_legacy_count": base["frozen_legacy_count"],
        "desired_versions": desired_versions_by_engine,
        "build_matrix": build_rows,
        "build_matrix_json": json.dumps({"include": build_rows}, separators=(",", ":")),
        "data_matrix": data_rows,
        "data_matrix_json": json.dumps({"include": data_rows}, separators=(",", ":")),
        "smoke_matrix": smoke_rows,
        "smoke_matrix_json": json.dumps({"include": smoke_rows}, separators=(",", ":")),
        "smoke_engines": ",".join(changed_engines),
        "smoke_catalog_engines": ",".join(smoke_catalog_engines),
        "canonical_engine": canonical_engine,
        "negative_smoke": negative_smoke,
        "has_native": has_native,
        "has_data": has_data,
        "has_changes": has_changes,
        "native_engines": sorted(native_rebuild),
        "assemble_engines": sorted(
            set(native_rebuild) | set(assemble_data_only_engines)
        ),
        "data_targets": sorted(data_rebuild),
        "piper_native_built": "piper-streaming" in native_rebuild,
        "piper_data_built": "piper-streaming" in data_rebuild,
        "piper_tests": (
            "piper-streaming" in native_rebuild
            or "piper-streaming" in data_rebuild
        ),
        "assemble_data_only_engines": sorted(assemble_data_only_engines),
        "refresh_engines": sorted(refresh_engines),
        "data_manifest_engines": data_manifest_engines,
        "reproduce_native": reproduce_native,
        "reproduce_data": reproduce_data,
        "reuse_targets": reuse_targets,
        "core_gate": core_gate,
        "reasons": reasons,
        "explanation": "; ".join(reasons) if reasons else "published catalog already matches desired state",
    }
    return plan


def read_plan_outputs(plan: dict[str, Any]) -> dict[str, str]:
    outputs = {
        "mode": str(plan["mode"]),
        "arches": ",".join(plan["arches"]),
        "has_changes": "true" if plan["has_changes"] else "false",
        "has_native": "true" if plan["has_native"] else "false",
        "has_data": "true" if plan["has_data"] else "false",
        "core_gate": "true" if plan["core_gate"] else "false",
        "negative_smoke": "true" if plan["negative_smoke"] else "false",
        "build_matrix": plan["build_matrix_json"],
        "data_matrix": plan["data_matrix_json"],
        "smoke_matrix": plan["smoke_matrix_json"],
        "smoke_engines": plan["smoke_engines"],
        "smoke_catalog_engines": plan["smoke_catalog_engines"],
        "canonical_engine": plan["canonical_engine"],
        "native_engines": ",".join(plan["native_engines"]),
        "assemble_engines": ",".join(plan["assemble_engines"]),
        "data_targets": ",".join(plan["data_targets"]),
        "piper_native_built": "true" if plan["piper_native_built"] else "false",
        "piper_data_built": "true" if plan["piper_data_built"] else "false",
        "piper_tests": "true" if plan["piper_tests"] else "false",
        "base_index_sha256": plan["base_index_sha256"],
        "base_trio_sha256": plan["base_trio_sha256"],
        "assemble_data_only_engines": ",".join(plan["assemble_data_only_engines"]),
        "data_manifest_engines": ",".join(plan["data_manifest_engines"]),
        "refresh_engines": ",".join(plan["refresh_engines"]),
        "reproduce_native_json": json.dumps(
            {"include": plan["reproduce_native"]}, separators=(",", ":")
        ),
        "reproduce_data": ",".join(plan["reproduce_data"]),
        "reuse_targets_json": json.dumps(plan["reuse_targets"], separators=(",", ":")),
        "explanation": plan["explanation"].replace("\n", " ")[:1000],
    }
    return outputs


def write_github_output(path: Path, outputs: dict[str, str]) -> None:
    with path.open("a", encoding="utf-8") as handle:
        for key, value in outputs.items():
            handle.write(f"{key}={value}\n")


def _git_changed_paths(repo: Path, before: str, after: str) -> list[str]:
    proc = subprocess.run(
        ["git", "diff", "--name-only", before, after],
        cwd=repo,
        capture_output=True,
        text=True,
        check=False,
    )
    if proc.returncode != 0:
        raise PlanError(f"git diff {before} {after} failed: {proc.stderr.strip()[-300:]}")
    return [line for line in proc.stdout.splitlines() if line.strip()]


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    plan = sub.add_parser("plan", help="verify base and emit the publish plan")
    plan.add_argument("--repo", type=Path, default=common.REPO_DEFAULT)
    plan.add_argument("--lock", type=Path, default=None)
    plan.add_argument("--revisions", type=Path, default=None)
    plan.add_argument("--base-dir", type=Path, required=True)
    plan.add_argument("--assets-json", type=Path, required=True)
    plan.add_argument("--trust-key-b64", default=None)
    plan.add_argument("--trust-key-id", default="")
    plan.add_argument("--targets", default="auto")
    plan.add_argument("--arches", default="all")
    plan.add_argument("--mode", choices=("publish", "plan-only"), default="publish")
    plan.add_argument("--out", type=Path, required=True)
    plan.add_argument("--github-output", type=Path, default=None)
    plan.add_argument("--smoke-lock", type=Path, default=None)
    plan.add_argument("--event-name", default=os.environ.get("GITHUB_EVENT_NAME", "workflow_dispatch"))
    plan.add_argument("--base-sha", default=os.environ.get("GITHUB_EVENT_BEFORE", ""))
    plan.add_argument("--head-sha", default=os.environ.get("GITHUB_SHA", ""))
    plan.add_argument("--core-gate", choices=("auto", "true", "false"), default="auto")

    verify = sub.add_parser("verify-base", help="re-verify base trio and digests")
    verify.add_argument("--base-dir", type=Path, required=True)
    verify.add_argument("--assets-json", type=Path, required=True)
    verify.add_argument("--trust-key-b64", default=None)
    verify.add_argument("--trust-key-id", default="")
    verify.add_argument("--expected-index-sha256", required=True)
    verify.add_argument("--expected-trio-sha256", required=True)
    return parser


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    trust_key = args.trust_key_b64 or os.environ.get("CATALOG_PUBLIC_KEY_B64", "")
    try:
        try:
            assets = json.loads(_read_regular(args.assets_json, "release assets metadata").decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise PlanError(f"release assets metadata is invalid JSON: {exc}") from exc
        if not isinstance(assets, list):
            raise PlanError("release assets metadata must be a JSON list")
        if args.command == "verify-base":
            state = verify_base_unchanged(
                base_dir=args.base_dir,
                assets=assets,
                trust_key_b64=trust_key,
                trust_key_id=args.trust_key_id or os.environ.get("CATALOG_KEY_ID", ""),
                expected_index_sha256=args.expected_index_sha256,
                expected_trio_sha256=args.expected_trio_sha256,
            )
            print(
                json.dumps(
                    {
                        "index_sha256": state["index_sha256"],
                        "trio_sha256": state["trio_sha256"],
                    },
                    sort_keys=True,
                )
            )
            return 0
        base = verify_signed_base(
            base_dir=args.base_dir,
            assets=assets,
            trust_key_b64=trust_key,
            trust_key_id=args.trust_key_id or os.environ.get("CATALOG_KEY_ID", ""),
        )
        repo = args.repo.resolve()
        lock_path = args.lock or repo / "plugins" / "upstreams.lock.json"
        revisions_path = args.revisions or repo / "plugins" / "build-revisions.json"
        smoke_lock = args.smoke_lock or repo / "contrib" / "build" / "smoke-images.lock"
        requests = parse_requested_targets(args.targets)
        arches = parse_arches(args.arches)
        changed_paths: Optional[list[str]] = None
        if args.event_name == "push" and args.base_sha and args.head_sha and args.base_sha != "0" * 40:
            changed_paths = _git_changed_paths(repo, args.base_sha, args.head_sha)
        explicit_gate = None
        if args.core_gate == "true":
            explicit_gate = True
        elif args.core_gate == "false":
            explicit_gate = False
        plan = compute_plan(
            repo=repo,
            lock_path=lock_path,
            revisions_path=revisions_path,
            base=base,
            requests=requests,
            arches_requested=arches,
            mode=args.mode,
            targets_raw=args.targets,
            smoke_rows_all=parse_smoke_lock(smoke_lock),
            changed_paths=changed_paths,
            event_name=args.event_name,
            explicit_core_gate=explicit_gate,
        )
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(
            json.dumps(plan, indent=2, sort_keys=True, ensure_ascii=False) + "\n",
            encoding="utf-8",
        )
        if args.github_output is not None:
            write_github_output(args.github_output, read_plan_outputs(plan))
        print(json.dumps(
            {
                "has_changes": plan["has_changes"],
                "has_native": plan["has_native"],
                "has_data": plan["has_data"],
                "build_rows": len(plan["build_matrix"]),
                "data_rows": len(plan["data_matrix"]),
                "smoke_rows": len(plan["smoke_matrix"]),
                "explanation": plan["explanation"],
            },
            sort_keys=True,
        ))
        return 0
    except (PlanError, common.CatalogError, build_revisions.BuildRevisionError) as exc:
        print(f"plan error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
