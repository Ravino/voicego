#!/usr/bin/env python3
"""Build the deterministic Newfon Rulex data asset for schema-2 catalogs.

Reads an explicit source tree or tar archive containing ``rulex.db`` and the
``locale/ru_RU.KOI8-R/`` tree and emits
``newfon-rulex-data-0.5.0.tar.gz`` whose archive root is the payload contents
(``rulex.db``, ``locale/ru_RU.KOI8-R/LC_CTYPE`` and the remaining locale
files).  The catalog install path is ``rulex``; the engine's catalog-bound
``data_path`` points at the parent ``data`` directory and appends
``rulex/rulex.db`` plus the adjacent ``locale/`` lookup.

Recipe: ``newfon-rulex-data-build-v1``.  The input is always explicit
(``--input``); the script never reads host system data implicitly, never
publishes, and rejects native libraries/ELF files.  Only the Python standard
library is used.
"""
from __future__ import annotations

import argparse
import sys
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from data_asset_common import (  # noqa: E402
    DataAssetError,
    PayloadEntry,
    collect_payload,
    fail,
    load_license_map,
    payload_digest,
    payload_summary,
    resolve_input_root,
    validate_asset_version,
    write_deterministic_tar_gz,
    write_manifest,
)

BUILD_RECIPE = "newfon-rulex-data-build-v1"
ASSET_ID = "newfon-rulex-data"
INSTALL_PATH = "rulex"
DEFAULT_ASSET_VERSION = "0.5.0"
DEFAULT_SOURCE_URL = "https://github.com/nikkov199525/newfon"
DEFAULT_SOURCE_REVISION = "d3e37c282ae8ce87e7008db9d74a4a252faa19a3"
DEFAULT_LICENSE = {
    "license": "MIT AND LGPL-2.1-only AND GPL-2.0-only AND OpenLDAP-2.8",
    "license_class": "free",
    "license_url": DEFAULT_SOURCE_URL,
}

RULEX_DB = "rulex.db"
LOCALE_CTYPE_REL = "locale/ru_RU.KOI8-R/LC_CTYPE"


def _is_newfon_data_root(path: Path) -> bool:
    """Recognise a payload root even when one required marker is missing."""
    db = path / RULEX_DB
    db_ok = db.is_file() and not db.is_symlink()
    locale_root = path / "locale" / "ru_RU.KOI8-R"
    locale_ok = locale_root.is_dir() and not locale_root.is_symlink()
    return db_ok or locale_ok


def validate_newfon_data(payload_dir: Path) -> dict:
    """Validate a Newfon data payload against the catalog generic_tree rules."""
    root = Path(payload_dir)
    entries = collect_payload(root)
    if not entries:
        fail("newfon-rulex-data payload is empty")
    by_rel: dict[str, PayloadEntry] = {entry.rel: entry for entry in entries}

    db_entry = by_rel.get(RULEX_DB)
    if db_entry is None or db_entry.kind != "file":
        fail(f"newfon-rulex-data payload missing required regular file {RULEX_DB!r}")
    if db_entry.size == 0:
        fail(f"newfon-rulex-data payload file {RULEX_DB!r} is empty")

    ctype_entry = by_rel.get(LOCALE_CTYPE_REL)
    if ctype_entry is None or ctype_entry.kind != "file":
        fail(
            "newfon-rulex-data payload missing required regular file "
            f"{LOCALE_CTYPE_REL!r}"
        )
    if ctype_entry.size == 0:
        fail(f"newfon-rulex-data payload file {LOCALE_CTYPE_REL!r} is empty")

    for entry in entries:
        if entry.rel == "lib" or entry.rel.startswith("lib/"):
            fail(
                "newfon-rulex-data payload contains forbidden lib/ entry "
                f"{entry.rel!r}"
            )

    files, total = payload_summary(entries)
    if total <= 0:
        fail("newfon-rulex-data payload is empty")
    return {"entries": entries, "files": files, "bytes": total}


def build_asset(
    *,
    input_path: Path,
    out_dir: Path,
    manifest_out: Path | None,
    asset_version: str,
    source_url: str,
    source_revision: str,
    license_overrides: dict[str, dict[str, str]],
    dry_run: bool = False,
) -> dict:
    validate_asset_version(asset_version)
    if not source_url.strip() or not source_revision.strip():
        fail("source URL and source revision must be non-empty")
    unknown_overrides = sorted(set(license_overrides) - {ASSET_ID})
    if unknown_overrides:
        fail(f"license map contains unknown asset id(s): {', '.join(unknown_overrides)}")
    root, temp_dir = resolve_input_root(Path(input_path), _is_newfon_data_root)
    try:
        payload = validate_newfon_data(root)
        merged_license = dict(DEFAULT_LICENSE)
        merged_license.update(license_overrides.get(ASSET_ID, {}))
        archive_name = f"{ASSET_ID}-{asset_version}.tar.gz"
        meta = {
            "id": ASSET_ID,
            "kind": "data",
            "asset_version": asset_version,
            "install_path": INSTALL_PATH,
            "archive": archive_name,
            "format": "tar.gz",
            "files": payload["files"],
            "bytes": payload["bytes"],
            "license": merged_license["license"],
            "license_class": merged_license["license_class"],
            "license_url": merged_license["license_url"],
            "source_url": source_url,
            "source_revision": source_revision,
            "build_recipe": BUILD_RECIPE,
            "requires": [],
            "conflicts": [],
            "replaces": [],
            "recommended": False,
        }
        if dry_run:
            preview = dict(meta)
            preview["sha256"] = None
            preview["size"] = None
            return {
                "dry_run": True,
                "schema_version": 1,
                "build_recipe": BUILD_RECIPE,
                "source_url": source_url,
                "source_revision": source_revision,
                "source_input_sha256": None,
                "assets": [preview],
            }

        source_digest = payload_digest({INSTALL_PATH: payload["entries"]})
        out_dir = Path(out_dir)
        archive_path = out_dir / archive_name
        sha256, size = write_deterministic_tar_gz(archive_path, payload["entries"])
        meta["sha256"] = sha256
        meta["size"] = size
        manifest = {
            "schema_version": 1,
            "build_recipe": BUILD_RECIPE,
            "source_url": source_url,
            "source_revision": source_revision,
            "source_input_sha256": source_digest,
            "assets": [meta],
        }
        target_manifest = (
            Path(manifest_out)
            if manifest_out is not None
            else Path(out_dir) / "newfon-rulex-data-manifest.json"
        )
        write_manifest(target_manifest, manifest)
        return manifest
    finally:
        if temp_dir is not None:
            import shutil

            shutil.rmtree(temp_dir, ignore_errors=True)


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    p.add_argument(
        "--input",
        required=True,
        help="Newfon data source directory (with rulex.db and locale/) or tar archive",
    )
    p.add_argument(
        "--out-dir",
        default=str(REPO_ROOT / "build" / "data-assets" / "newfon"),
        help="output directory for the archive (default: build/data-assets/newfon)",
    )
    p.add_argument(
        "--manifest-out",
        default=None,
        help="manifest JSON path (default: <out-dir>/newfon-rulex-data-manifest.json)",
    )
    p.add_argument("--asset-version", default=DEFAULT_ASSET_VERSION)
    p.add_argument("--source-url", default=DEFAULT_SOURCE_URL)
    p.add_argument("--source-revision", default=DEFAULT_SOURCE_REVISION)
    p.add_argument(
        "--license-map",
        default=None,
        help="optional JSON license override file keyed by asset id",
    )
    p.add_argument(
        "--dry-run",
        action="store_true",
        help="validate input and report the planned asset without writing",
    )
    return p


def main(argv: list[str] | None = None) -> int:
    args = parser().parse_args(argv)
    try:
        overrides = load_license_map(Path(args.license_map) if args.license_map else None)
        manifest = build_asset(
            input_path=Path(args.input),
            out_dir=Path(args.out_dir),
            manifest_out=Path(args.manifest_out) if args.manifest_out else None,
            asset_version=args.asset_version,
            source_url=args.source_url,
            source_revision=args.source_revision,
            license_overrides=overrides,
            dry_run=args.dry_run,
        )
    except DataAssetError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    if args.dry_run:
        import json

        print(json.dumps(manifest, indent=2, sort_keys=True))
    else:
        asset = manifest["assets"][0]
        print(f"{asset['archive']}  sha256={asset['sha256']}  size={asset['size']}")
        target = args.manifest_out or str(
            Path(args.out_dir) / "newfon-rulex-data-manifest.json"
        )
        print(f"manifest: {target}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
