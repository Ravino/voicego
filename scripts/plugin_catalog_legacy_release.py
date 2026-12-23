#!/usr/bin/env python3
"""Workflow helpers for frozen legacy schema-1 catalog release assets.

The single authoritative inventory is ``FROZEN_LEGACY_RELEASE_ASSETS`` in
``scripts/build_plugin_catalog.py``.  The catalog publish workflow imports this
helper and fails closed when the inventory source, helper API or any frozen
asset fingerprint is missing or inconsistent.
"""
from __future__ import annotations

import importlib.util
import re
import sys
from pathlib import Path
from typing import Any, Callable

_SHA256_RE = re.compile(r"[0-9a-f]{64}")
_BUILDER_PATH = Path(__file__).resolve().with_name("build_plugin_catalog.py")
_MODULE_NAME = "_voicego_build_plugin_catalog_inventory"


class FrozenLegacyError(RuntimeError):
    """Raised when the frozen legacy inventory or release state is invalid."""


def _load_builder_module():
    if not _BUILDER_PATH.is_file() or _BUILDER_PATH.is_symlink():
        raise FrozenLegacyError(
            f"missing frozen legacy inventory source {_BUILDER_PATH.name}"
        )
    try:
        spec = importlib.util.spec_from_file_location(_MODULE_NAME, _BUILDER_PATH)
        if spec is None or spec.loader is None:
            raise FrozenLegacyError(
                "cannot load frozen legacy inventory source module spec"
            )
        module = importlib.util.module_from_spec(spec)
        sys.modules[_MODULE_NAME] = module
        spec.loader.exec_module(module)
    except FrozenLegacyError:
        sys.modules.pop(_MODULE_NAME, None)
        raise
    except Exception as exc:
        sys.modules.pop(_MODULE_NAME, None)
        raise FrozenLegacyError(
            f"cannot import frozen legacy inventory source: {exc}"
        ) from exc
    return module


def load_frozen_legacy_inventory() -> dict[str, dict[str, Any]]:
    """Import and validate the frozen legacy inventory from the builder."""
    module = _load_builder_module()
    getter = getattr(module, "frozen_legacy_release_inventory", None)
    lookup = getattr(module, "frozen_legacy_asset", None)
    mapping = getattr(module, "FROZEN_LEGACY_RELEASE_ASSETS", None)
    if not callable(getter) or not callable(lookup):
        raise FrozenLegacyError(
            "frozen legacy inventory helpers are missing from "
            f"{_BUILDER_PATH.name}"
        )
    if not isinstance(mapping, dict) or not mapping:
        raise FrozenLegacyError(
            "frozen legacy inventory mapping is missing or empty"
        )
    try:
        raw = getter()
    except Exception as exc:
        raise FrozenLegacyError(
            f"frozen legacy inventory helper failed: {exc}"
        ) from exc
    if not isinstance(raw, dict) or not raw:
        raise FrozenLegacyError("frozen legacy inventory is empty or malformed")
    if set(raw) != set(mapping):
        raise FrozenLegacyError(
            "frozen legacy inventory helper and mapping disagree"
        )
    if lookup("__voicego-unknown-frozen-legacy-asset__") is not None:
        raise FrozenLegacyError(
            "frozen legacy lookup does not reject unknown asset names"
        )
    inventory: dict[str, dict[str, Any]] = {}
    for name, entry in sorted(raw.items()):
        if (
            not isinstance(name, str)
            or not name
            or name != name.strip()
            or "/" in name
            or name in {".", ".."}
        ):
            raise FrozenLegacyError(f"invalid frozen legacy asset name {name!r}")
        if not isinstance(entry, dict):
            raise FrozenLegacyError(
                f"invalid frozen legacy inventory entry for {name!r}"
            )
        size = entry.get("size")
        sha = entry.get("sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            raise FrozenLegacyError(f"invalid frozen legacy size for {name!r}")
        if not isinstance(sha, str) or not _SHA256_RE.fullmatch(sha):
            raise FrozenLegacyError(f"invalid frozen legacy sha256 for {name!r}")
        single = lookup(name)
        if (
            not isinstance(single, dict)
            or single.get("size") != size
            or single.get("sha256") != sha
        ):
            raise FrozenLegacyError(
                f"frozen legacy lookup disagrees with inventory for {name!r}"
            )
        inventory[name] = {"size": size, "sha256": sha}
    return inventory


def asset_fingerprint(asset: Any, name: str = "") -> dict[str, Any]:
    """Return the release-asset fingerprint fields tracked across publish."""
    if not isinstance(asset, dict):
        raise FrozenLegacyError(f"release asset {name!r} is not an object")
    return {
        "id": asset.get("id"),
        "size": asset.get("size"),
        "digest": asset.get("digest"),
        "updated_at": asset.get("updated_at"),
    }


def verify_frozen_assets(
    assets: Any,
    inventory: dict[str, dict[str, Any]],
    remote_sha: Callable[[dict[str, Any], str, int], str],
    *,
    require_all: bool = True,
    context: str = "release",
) -> dict[str, dict[str, Any]]:
    """Verify frozen assets are present and match the frozen inventory bytes."""
    if not isinstance(assets, dict):
        raise FrozenLegacyError(f"{context} asset list is not a mapping")
    missing = sorted(name for name in inventory if name not in assets)
    if require_all and missing:
        raise FrozenLegacyError(
            f"{context} is missing frozen legacy schema-1 asset(s): {missing}"
        )
    fingerprints: dict[str, dict[str, Any]] = {}
    for name in sorted(inventory):
        asset = assets.get(name)
        if asset is None:
            continue
        if not isinstance(asset, dict):
            raise FrozenLegacyError(f"{context} asset {name!r} is not an object")
        frozen = inventory[name]
        actual_size = asset.get("size")
        if (
            isinstance(actual_size, bool)
            or not isinstance(actual_size, int)
            or actual_size != frozen["size"]
        ):
            raise FrozenLegacyError(
                f"{context} frozen legacy schema-1 asset {name!r} size "
                f"{actual_size!r} != frozen inventory size {frozen['size']}"
            )
        remote = remote_sha(asset, name, frozen["size"])
        if not isinstance(remote, str) or not _SHA256_RE.fullmatch(remote):
            raise FrozenLegacyError(
                f"{context} frozen legacy schema-1 asset {name!r} has invalid sha256"
            )
        if remote != frozen["sha256"]:
            raise FrozenLegacyError(
                f"{context} frozen legacy schema-1 asset {name!r} sha256 {remote} "
                f"!= frozen inventory sha256 {frozen['sha256']}"
            )
        fingerprints[name] = asset_fingerprint(asset, name)
    return fingerprints


def verify_frozen_state(
    stored: Any,
    inventory: dict[str, dict[str, Any]],
) -> dict[str, dict[str, Any]]:
    """Validate fingerprints recorded before publish against the inventory."""
    if not isinstance(stored, dict) or set(stored) != set(inventory):
        raise FrozenLegacyError(
            "frozen legacy pre-publish fingerprints are missing or have "
            "unexpected asset names"
        )
    validated: dict[str, dict[str, Any]] = {}
    for name in sorted(inventory):
        fp = stored[name]
        if not isinstance(fp, dict):
            raise FrozenLegacyError(
                f"invalid frozen legacy pre-publish fingerprint for {name!r}"
            )
        size = fp.get("size")
        if (
            isinstance(size, bool)
            or not isinstance(size, int)
            or size != inventory[name]["size"]
        ):
            raise FrozenLegacyError(
                f"frozen legacy pre-publish fingerprint size for {name!r} "
                "does not match the frozen inventory"
            )
        validated[name] = dict(fp)
    return validated
