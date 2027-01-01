#!/usr/bin/env python3
"""Helpers for reading the published plugin-catalog base release.

The publish workflow never trusts the working tree or cached artifacts for the
base catalog: release assets metadata is fetched from the GitHub API, the
mutable trio is downloaded and verified by ``plugin_catalog_plan.py``, and
only the base assets needed by the selected smoke engines are downloaded.
"""
from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any

# Representative smoke data assets (same selection as the slim smoke stage).
SMOKE_DATA_ASSETS: dict[str, tuple[str, ...]] = {
    "rhvoice": ("rhvoice-lang-ru", "rhvoice-voice-irina"),
    "espeak": ("espeak-data",),
    "espeak-ng": ("espeak-ng-data",),
    "newfon": ("newfon-rulex-data",),
    "granit": (
        "granit-voice-miron16ct",
        "granit-voice-miron16",
        "granit-voice-miron11",
    ),
    "lumen": ("lumen-voice-yar",),
    "vesper": ("vesper-voice-mark", "vesper-voice-taya"),
    "zarya": ("zarya-voice-sonya",),
    "kadet": ("kadet-voice-egor",),
    "largo": ("largo-voice-lina", "largo-voice-dan"),
    "tremola": ("tremola-voice-full",),
    "piper-streaming": ("piper-streaming-ru_RU-irina-medium",),
    # External engine-release model/voice packs are fetched by
    # fetch_piper_models.py; these rows also drive the rewrite --limit-assets
    # filter so only the fetched descriptor stays in the smoke catalog.
    "piper": ("ru_RU-irina-medium",),
}

# Engines whose data assets are hosted on an external immutable release and
# therefore never downloaded from the main plugin-catalog release.
EXTERNAL_SMOKE_DATA_ENGINES = ("piper", "piper-streaming")


def smoke_asset_limits(plan: dict[str, Any]) -> dict[str, tuple[str, ...]]:
    """Return rewrite --limit-assets selections for unchanged smoke engines.

    Changed engines (plan.smoke_engines) keep every published data asset so
    changed voice packs are exercised; classic piper is always limited to the
    single externally hosted model fetched for smoke because its descriptors
    are not catalog-hosted data archives.
    """
    changed = {
        item.strip()
        for item in str(plan.get("smoke_engines", "")).split(",")
        if item.strip()
    }
    limits: dict[str, tuple[str, ...]] = {}
    for engine, ids in sorted(SMOKE_DATA_ASSETS.items()):
        if engine in changed and engine not in EXTERNAL_SMOKE_DATA_ENGINES:
            continue
        limits[engine] = tuple(ids)
    return limits


class ReleaseError(Exception):
    pass


def _run_gh(args: list[str]) -> str:
    env = dict(os.environ)
    if not env.get("GH_TOKEN") and env.get("GITHUB_TOKEN"):
        env["GH_TOKEN"] = env["GITHUB_TOKEN"]
    proc = subprocess.run(
        ["gh", *args], capture_output=True, text=True, env=env
    )
    if proc.returncode != 0:
        raise ReleaseError(
            f"gh {' '.join(args[:3])} failed: {proc.stderr.strip()[-400:]}"
        )
    return proc.stdout


def fetch_assets(repo: str, tag: str) -> list[dict[str, Any]]:
    release = json.loads(_run_gh(["api", f"repos/{repo}/releases/tags/{tag}"]))
    if not isinstance(release, dict):
        raise ReleaseError("release response is not an object")
    if release.get("tag_name") != tag:
        raise ReleaseError(f"release tag mismatch: {release.get('tag_name')!r}")
    if release.get("draft") or release.get("prerelease"):
        raise ReleaseError("catalog release must be published and non-prerelease")
    release_id = release.get("id")
    if not isinstance(release_id, int) or isinstance(release_id, bool):
        raise ReleaseError("release id is missing")
    assets: list[dict[str, Any]] = []
    page = 1
    seen: set[str] = set()
    while True:
        batch = json.loads(
            _run_gh(
                [
                    "api",
                    f"repos/{repo}/releases/{release_id}/assets?per_page=100&page={page}",
                ]
            )
        )
        if not isinstance(batch, list):
            raise ReleaseError("release assets response is not a list")
        for item in batch:
            if not isinstance(item, dict) or not isinstance(item.get("name"), str):
                raise ReleaseError("malformed release asset entry")
            if item["name"] in seen:
                raise ReleaseError(f"duplicate release asset {item['name']}")
            seen.add(item["name"])
            assets.append(item)
        if len(batch) < 100:
            break
        page += 1
        if page > 100:
            raise ReleaseError("release assets pagination exceeded limit")
    return assets


def _semver_key(version: str) -> tuple[int, int, int]:
    parts = version.split(".")
    if len(parts) != 3 or not all(p.isdigit() for p in parts):
        raise ReleaseError(f"invalid published version {version!r}")
    return tuple(int(p) for p in parts)  # type: ignore[return-value]


def _latest_version(plugin: dict[str, Any], engine: str) -> tuple[str, dict[str, Any]]:
    versions = plugin.get("versions")
    if not isinstance(versions, dict) or not versions:
        raise ReleaseError(f"base catalog plugin {engine} has no versions")
    name = max(versions, key=_semver_key)
    doc = versions[name]
    if not isinstance(doc, dict):
        raise ReleaseError(f"base catalog plugin {engine} version {name} is malformed")
    return name, doc


def _bundled_archive_name(
    base_index: dict[str, Any], engine: str, arch: str
) -> str:
    plugin = (base_index.get("plugins") or {}).get(engine)
    if not isinstance(plugin, dict):
        raise ReleaseError(f"base catalog has no plugin {engine}")
    _version, doc = _latest_version(plugin, engine)
    names = {
        asset["url"].rsplit("/", 1)[-1]
        for asset in doc.get("assets") or []
        if isinstance(asset, dict)
        and asset.get("variant") == "bundled"
        and asset.get("arch") == arch
        and isinstance(asset.get("url"), str)
    }
    if len(names) != 1:
        raise ReleaseError(
            f"base catalog {engine} {arch} must reference one archive: {sorted(names)}"
        )
    return next(iter(names))


def _data_archive_name(
    base_index: dict[str, Any], engine: str, asset_id: str
) -> str:
    plugin = (base_index.get("plugins") or {}).get(engine)
    if not isinstance(plugin, dict):
        raise ReleaseError(f"base catalog has no plugin {engine}")
    for desc in plugin.get("assets") or []:
        if not isinstance(desc, dict) or desc.get("id") != asset_id:
            continue
        for artifact in desc.get("artifacts") or []:
            if (
                isinstance(artifact, dict)
                and artifact.get("variant") == "data"
                and isinstance(artifact.get("url"), str)
            ):
                return artifact["url"].rsplit("/", 1)[-1]
    raise ReleaseError(f"base catalog {engine} is missing data asset {asset_id!r}")


def _all_data_archive_names(
    base_index: dict[str, Any], engine: str
) -> list[str]:
    plugin = (base_index.get("plugins") or {}).get(engine)
    if not isinstance(plugin, dict):
        raise ReleaseError(f"base catalog has no plugin {engine}")
    names: set[str] = set()
    for desc in plugin.get("assets") or []:
        if not isinstance(desc, dict):
            continue
        for artifact in desc.get("artifacts") or []:
            if (
                isinstance(artifact, dict)
                and artifact.get("variant") == "data"
                and isinstance(artifact.get("url"), str)
            ):
                names.add(artifact["url"].rsplit("/", 1)[-1])
    return sorted(names)


def smoke_download_names(base_index: dict[str, Any], plan: dict[str, Any]) -> list[str]:
    engines = [
        item.strip()
        for item in str(plan.get("smoke_catalog_engines", "")).split(",")
        if item.strip()
    ]
    changed_engines = {
        item.strip()
        for item in str(plan.get("smoke_engines", "")).split(",")
        if item.strip()
    }
    native_built = set(plan.get("native_engines") or [])
    data_built = set(plan.get("data_manifest_engines") or [])
    build_rows = plan.get("build_matrix") or []
    native_arches: dict[str, set[str]] = {}
    for row in build_rows:
        if isinstance(row, dict):
            native_arches.setdefault(str(row.get("engine")), set()).add(str(row.get("arch")))
    arches = [str(item) for item in (plan.get("arches") or []) if isinstance(item, str)]
    if not arches:
        arches = ["amd64", "arm64"]
    names: set[str] = set()
    for engine in engines:
        plugin = (base_index.get("plugins") or {}).get(engine)
        if not isinstance(plugin, dict):
            raise ReleaseError(f"base catalog has no plugin {engine}")
        for arch in arches:
            if engine in native_built and arch in native_arches.get(engine, set()):
                continue
            archive = _bundled_archive_name(base_index, engine, arch)
            names.add(archive)
            names.add(archive + ".sha256")
        if engine in EXTERNAL_SMOKE_DATA_ENGINES:
            # External engine-release data assets are fetched separately; they
            # are never downloaded from the catalog release.
            continue
        if engine in data_built:
            continue
        if engine in changed_engines:
            # Changed engines keep every published data asset in the smoke
            # catalog so changed voice packs (for example rhvoice-voice-anna or
            # lumen-voice-kira) are exercised instead of being pruned away.
            for archive in _all_data_archive_names(base_index, engine):
                names.add(archive)
                names.add(archive + ".sha256")
            continue
        for asset_id in SMOKE_DATA_ASSETS.get(engine, ()):
            archive = _data_archive_name(base_index, engine, asset_id)
            names.add(archive)
            names.add(archive + ".sha256")
    return sorted(names)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)

    fetch = sub.add_parser("fetch-assets", help="fetch release assets metadata")
    fetch.add_argument("--repo", required=True)
    fetch.add_argument("--tag", required=True)
    fetch.add_argument("--out", type=Path, required=True)

    names = sub.add_parser(
        "smoke-download-names",
        help="emit base release asset names needed by the selected smoke stage",
    )
    names.add_argument("--base-index", type=Path, required=True)
    names.add_argument("--plan", type=Path, required=True)
    names.add_argument("--out", type=Path, required=True)

    one = sub.add_parser("select-name", help="emit one base catalog asset name")
    one.add_argument("--base-index", type=Path, required=True)
    one.add_argument("--engine", required=True)
    one.add_argument("--kind", choices=("bundled", "data"), required=True)
    one.add_argument("--arch", default="amd64")
    one.add_argument("--asset-id", default="")
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        if args.command == "fetch-assets":
            assets = fetch_assets(args.repo, args.tag)
            args.out.parent.mkdir(parents=True, exist_ok=True)
            args.out.write_text(
                json.dumps(assets, indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            print(f"fetched {len(assets)} release assets from {args.repo}@{args.tag}")
            return 0
        base_index = json.loads(args.base_index.read_text(encoding="utf-8"))
        if not isinstance(base_index, dict):
            raise ReleaseError("base index is not an object")
        if args.command == "smoke-download-names":
            plan = json.loads(args.plan.read_text(encoding="utf-8"))
            if not isinstance(plan, dict):
                raise ReleaseError("plan is not an object")
            names = smoke_download_names(base_index, plan)
            args.out.write_text("\n".join(names) + ("\n" if names else ""), encoding="utf-8")
            print(f"selected {len(names)} base release assets for smoke")
            return 0
        if args.command == "select-name":
            if args.kind == "bundled":
                name = _bundled_archive_name(base_index, args.engine, args.arch)
            else:
                if not args.asset_id:
                    raise ReleaseError("--kind data requires --asset-id")
                name = _data_archive_name(base_index, args.engine, args.asset_id)
            print(name)
            return 0
    except (OSError, json.JSONDecodeError, ReleaseError) as exc:
        print(f"base release helper error: {exc}", file=sys.stderr)
        return 2
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
