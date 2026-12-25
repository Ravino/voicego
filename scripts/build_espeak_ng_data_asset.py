#!/usr/bin/env python3
"""Build the deterministic eSpeak NG data asset (ADR-0019 Phase 2).

Reads a pinned eSpeak NG 1.52.0 data tree (input directory or tar archive,
either the ``espeak-ng-data`` directory itself or a tree containing it, such
as an install tree ``share/espeak-ng-data`` or a rebuilt source tree) and
emits ``espeak-ng-data-<asset_version>.tar.gz`` whose archive root is the
payload contents (``phondata``, ``phonindex``, ``phontab``,
``phondata-manifest``, ``intonations``, top-level ``*_dict`` files and
``voices/``).  The catalog install path is ``espeak-ng-data``; the runtime
``voice_data_path`` holds the parent directory because
``espeak_ng_InitializePath`` appends ``espeak-ng-data``.

Recipe: ``espeak-ng-data-build-v1``.  The input is always explicit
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

BUILD_RECIPE = "espeak-ng-data-build-v1"
ASSET_ID = "espeak-ng-data"
INSTALL_PATH = "espeak-ng-data"
DEFAULT_ASSET_VERSION = "1.0.0"
DEFAULT_SOURCE_URL = "https://github.com/espeak-ng/espeak-ng/releases/tag/1.52.0"
DEFAULT_SOURCE_REVISION = "1.52.0"
DEFAULT_LICENSE = {
    "license": "GPL-3.0-or-later",
    "license_class": "free",
    "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
}

REQUIRED_ROOT_FILES = (
    "phondata",
    "phonindex",
    "phontab",
    "phondata-manifest",
    "intonations",
)
FORBIDDEN_ROOT_ENTRIES = ("espeak-ng-data", "espeak-data")


def _top_level(entries: list[PayloadEntry]) -> dict[str, PayloadEntry]:
    roots: dict[str, PayloadEntry] = {}
    for entry in entries:
        if "/" not in entry.rel:
            roots[entry.rel] = entry
    return roots


def validate_espeak_ng_data(payload_dir: Path) -> dict:
    """Validate an ``espeak-ng-data`` payload against espeak_ng_data rules."""
    entries = collect_payload(payload_dir)
    if not entries:
        fail("espeak-ng-data payload is empty")
    roots = _top_level(entries)
    for name in REQUIRED_ROOT_FILES:
        entry = roots.get(name)
        if entry is None or entry.kind != "file":
            fail(f"espeak-ng-data payload missing required regular file {name!r}")
    has_dict = any(
        e.kind == "file" and e.rel.endswith("_dict") and e.rel != "_dict"
        for e in roots.values()
    )
    if not has_dict:
        fail("espeak-ng-data payload missing a top-level *_dict file")
    voices = roots.get("voices")
    if voices is None or voices.kind != "dir":
        fail("espeak-ng-data payload missing required voices/ directory")
    if not any(e.kind == "file" and e.rel.startswith("voices/") for e in entries):
        fail("espeak-ng-data payload voices/ directory contains no regular files")
    for forbidden in FORBIDDEN_ROOT_ENTRIES:
        if forbidden in roots:
            fail(
                "espeak-ng-data payload contains forbidden root entry "
                f"{forbidden!r}"
            )
    files, total = payload_summary(entries)
    if total <= 0:
        fail("espeak-ng-data payload is empty")
    return {"entries": entries, "files": files, "bytes": total}


def _is_espeak_ng_root(path: Path) -> bool:
    # Recognise the payload root even when one required marker (phondata or
    # voices/) is missing so validation reports the specific missing entry
    # instead of a generic "layout not found" error.
    has_marker = any(
        (path / name).is_file() and not (path / name).is_symlink()
        for name in REQUIRED_ROOT_FILES
    )
    phondata_ok = (path / "phondata").is_file() and not (path / "phondata").is_symlink()
    voices_ok = (path / "voices").is_dir() and not (path / "voices").is_symlink()
    return has_marker and (phondata_ok or voices_ok)


def expected_artifacts_record(asset: dict) -> list[dict]:
    """Return the upstream lock ``expected_artifacts`` entry for this asset."""
    return [
        {
            "archive": asset["archive"],
            "id": asset["id"],
            "sha256": asset["sha256"],
            "size": asset["size"],
        }
    ]


def build_asset(
    *,
    input_path: Path,
    out_dir: Path,
    manifest_out: Path | None,
    expected_artifacts_out: Path | None = None,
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
    root, temp_dir = resolve_input_root(Path(input_path), _is_espeak_ng_root)
    try:
        payload = validate_espeak_ng_data(root)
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
            # Mirror classic espeak-data: a recommended install must produce
            # a usable engine, so the data asset is selected by --recommended.
            "recommended": True,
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
            else Path(out_dir) / "espeak-ng-data-manifest.json"
        )
        write_manifest(target_manifest, manifest)
        if expected_artifacts_out is not None:
            write_manifest(
                Path(expected_artifacts_out), expected_artifacts_record(meta)
            )
        return manifest
    finally:
        if temp_dir is not None:
            import shutil

            shutil.rmtree(temp_dir, ignore_errors=True)


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--input", required=True, help="espeak-ng-data directory or tar archive (payload itself or tree containing it)")
    p.add_argument(
        "--out-dir",
        default=str(REPO_ROOT / "build" / "data-assets" / "espeak-ng"),
        help="output directory for the archive (default: build/data-assets/espeak-ng)",
    )
    p.add_argument("--manifest-out", default=None, help="manifest JSON path (default: <out-dir>/espeak-ng-data-manifest.json)")
    p.add_argument(
        "--expected-artifacts-out",
        default=None,
        help="optional path to write the upstream lock expected_artifacts JSON list",
    )
    p.add_argument("--asset-version", default=DEFAULT_ASSET_VERSION)
    p.add_argument("--source-url", default=DEFAULT_SOURCE_URL)
    p.add_argument("--source-revision", default=DEFAULT_SOURCE_REVISION)
    p.add_argument("--license-map", default=None, help="optional JSON license override file keyed by asset id")
    p.add_argument("--dry-run", action="store_true", help="validate input and report the planned asset without writing")
    return p


def main(argv: list[str] | None = None) -> int:
    args = parser().parse_args(argv)
    try:
        overrides = load_license_map(Path(args.license_map) if args.license_map else None)
        manifest = build_asset(
            input_path=Path(args.input),
            out_dir=Path(args.out_dir),
            manifest_out=Path(args.manifest_out) if args.manifest_out else None,
            expected_artifacts_out=(
                Path(args.expected_artifacts_out)
                if args.expected_artifacts_out
                else None
            ),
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
            Path(args.out_dir) / "espeak-ng-data-manifest.json"
        )
        print(f"manifest: {target}")
        if args.expected_artifacts_out:
            print(f"expected-artifacts: {args.expected_artifacts_out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
