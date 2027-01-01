#!/usr/bin/env python3
"""Build deterministic RHVoice data assets (ADR-0019 Phase 2 Stream C).

FROZEN LEGACY (pre-1.1.0): the new catalog path verifies the external
Ravino/voicego-engine-rhvoice ``voicepacks-vN`` release with
``scripts/build_rhvoice_voice_assets.py`` (recipe
``rhvoice-voice-pack-release-v1``). This builder and its
``rhvoice-data-build-v1`` recipe stay available for already-published legacy
versions and dual-accept tests.

Reads a pinned RHVoice data source tree (input directory or tar archive shaped
like a DESTDIR install with ``languages/`` + ``voices/``) and emits catalog-
ready deterministic ``.tar.gz`` archives for the shared Russian language
payload (``rhvoice-lang-ru``, install path ``languages/Russian``) and each
Russian voice (``rhvoice-voice-<slug>``, install path ``voices/<slug>``), plus
a JSON build manifest consumed by the catalog metadata builders.

Recipe: ``rhvoice-data-build-v1``.  The source input is always explicit
(``--input``); the script never reads host system data implicitly, never
publishes, and never copies native libraries (rejected during validation).
Only the Python standard library is used.
"""
from __future__ import annotations

import argparse
import re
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
    default_license,
    fail,
    load_license_map,
    parse_info_file,
    parse_int_field,
    payload_digest,
    payload_summary,
    resolve_input_root,
    validate_asset_version,
    write_deterministic_tar_gz,
    write_manifest,
)

BUILD_RECIPE = "rhvoice-data-build-v1"
DEFAULT_SOURCE_URL = "https://github.com/RHVoice/RHVoice/releases/tag/1.18.5"
DEFAULT_SOURCE_REVISION = "1.18.5"
DEFAULT_ASSET_VERSION = "1.0.0"
DEFAULT_LANGUAGE = "Russian"
LANGUAGE_TAGS = {"Russian": "ru"}
SLUG_RE = re.compile(r"^[a-z0-9][a-z0-9._-]*$")

LANGUAGE_REQUIRED = (
    "language.info",
    "phonemes.xml",
    "labelling.xml",
    "phrasing.dt",
    "pitch-mod.dt",
)
LANGUAGE_FORBIDDEN_ROOT = ("voice.info", "voice.params", "16000", "24000")
VOICE_FORBIDDEN_ROOT = ("language.info", "phonemes.xml")
VOICE_RATE_DIRS = ("16000", "24000")

# Verified from the pinned RHVoice 1.18.5 data submodule README/license files.
# Unverified assets stay "unknown" and may be overridden via --license-map.
_CC_BY_NC_ND_4 = {
    "license": "CC-BY-NC-ND-4.0",
    "license_class": "nonfree",
    "license_url": "https://creativecommons.org/licenses/by-nc-nd/4.0/",
}
BUILTIN_VOICE_LICENSES = {
    "rhvoice-voice-irina": dict(_CC_BY_NC_ND_4),
    "rhvoice-voice-aleksandr-hq": {
        "license": "CC-BY-SA-4.0",
        "license_class": "free",
        "license_url": "https://creativecommons.org/licenses/by-sa/4.0/",
    },
    "rhvoice-voice-elena": {
        "license": "GPL-3.0-only",
        "license_class": "free",
        "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
    },
    **{
        f"rhvoice-voice-{slug}": dict(_CC_BY_NC_ND_4)
        for slug in (
            "arina", "artemiy", "evgeniy-rus", "mikhail", "pavel", "tatiana",
            "timofey", "umka", "victoria", "vitaliy", "vitaliy-ng",
            "vsevolod", "yuriy",
        )
    },
}


def _top_level(entries: list[PayloadEntry]) -> dict[str, PayloadEntry]:
    roots: dict[str, PayloadEntry] = {}
    for entry in entries:
        if "/" not in entry.rel:
            roots[entry.rel] = entry
    return roots


def validate_rhvoice_language(payload_dir: Path, expected_language: str) -> dict:
    """Validate a ``languages/<Lang>`` payload against rhvoice_data rules."""
    entries = collect_payload(payload_dir)
    roots = _top_level(entries)
    for name in LANGUAGE_REQUIRED:
        entry = roots.get(name)
        if entry is None or entry.kind != "file":
            fail(f"language payload missing required regular file {name!r}")
    if not any(e.kind == "file" and e.rel.endswith(".fst") for e in roots.values()):
        fail("language payload missing a top-level *.fst file")
    for name in LANGUAGE_FORBIDDEN_ROOT:
        if name in roots:
            fail(f"language payload contains forbidden root entry {name!r}")
    info = parse_info_file(Path(payload_dir) / "language.info")
    if "name" not in info or not info["name"]:
        fail("language.info is missing a non-empty 'name'")
    fmt = parse_int_field(info, "format", Path(payload_dir) / "language.info")
    if info["name"] != expected_language:
        fail(f"language.info name {info['name']!r} does not match requested language {expected_language!r}")
    files, total = payload_summary(entries)
    return {
        "info": info,
        "name": info["name"],
        "format": fmt,
        "entries": entries,
        "files": files,
        "bytes": total,
    }


def _has_sample_voice_data(entries: list[PayloadEntry], rate: str) -> bool:
    want = f"{rate}/voice.data"
    return any(e.kind == "file" and e.rel == want for e in entries)


def validate_rhvoice_voice(payload_dir: Path, slug: str, expected_language: str) -> dict:
    """Validate a ``voices/<slug>`` payload against rhvoice_data rules."""
    if not SLUG_RE.match(slug):
        fail(f"voice slug {slug!r} does not match {SLUG_RE.pattern}")
    entries = collect_payload(payload_dir)
    roots = _top_level(entries)
    for name in ("voice.info", "voice.params"):
        entry = roots.get(name)
        if entry is None or entry.kind != "file":
            fail(f"voice payload {slug!r} missing required regular file {name!r}")
    for name in VOICE_FORBIDDEN_ROOT:
        if name in roots:
            fail(f"voice payload {slug!r} contains forbidden root entry {name!r}")
    for rel, entry in roots.items():
        if rel.endswith(".fst"):
            fail(f"voice payload {slug!r} contains forbidden root *.fst entry {rel!r}")
    sample_dirs = []
    for rate in VOICE_RATE_DIRS:
        entry = roots.get(rate)
        if entry is None:
            continue
        if entry.kind != "dir":
            fail(f"voice payload {slug!r}: {rate} is not a directory")
        sample_dirs.append(rate)
    if not sample_dirs:
        fail(f"voice payload {slug!r} has neither a 16000/ nor a 24000/ sample directory")
    if not any(_has_sample_voice_data(entries, rate) for rate in sample_dirs):
        fail(f"voice payload {slug!r} has no voice.data under a sample-rate directory")
    info_path = Path(payload_dir) / "voice.info"
    info = parse_info_file(info_path)
    for key in ("name", "language", "format"):
        if key not in info or not info[key]:
            fail(f"voice.info for {slug!r} is missing a non-empty {key!r}")
    fmt = parse_int_field(info, "format", info_path)
    if info["name"].lower() != slug:
        fail(f"voice.info name {info['name']!r} does not match slug {slug!r} (lowercase)")
    if info["language"] != expected_language:
        fail(
            f"voice.info language {info['language']!r} for {slug!r} does not match "
            f"language payload {expected_language!r}"
        )
    files, total = payload_summary(entries)
    return {
        "info": info,
        "slug": slug,
        "name": info["name"],
        "language": info["language"],
        "format": fmt,
        "entries": entries,
        "files": files,
        "bytes": total,
    }


def _is_rhvoice_root(path: Path) -> bool:
    langs = path / "languages"
    voices = path / "voices"
    return langs.is_dir() and not langs.is_symlink() and voices.is_dir() and not voices.is_symlink()


def discover_voice_slugs(root: Path, language: str) -> list[str]:
    """Return sorted voice directory slugs whose voice.info language matches."""
    voices_dir = root / "voices"
    try:
        children = sorted(voices_dir.iterdir(), key=lambda p: p.name)
    except OSError as exc:
        fail(f"cannot list voices directory {voices_dir}: {exc}")
    slugs: list[str] = []
    for child in children:
        if child.is_symlink() or not child.is_dir():
            fail(f"voices directory contains a non-directory or symlink entry: {child.name}")
        info_path = child / "voice.info"
        if not info_path.is_file() or info_path.is_symlink():
            fail(f"voice directory {child.name!r} has no regular voice.info")
        info = parse_info_file(info_path)
        if info.get("language") == language:
            slugs.append(child.name)
    return slugs


def _asset_license(
    asset_id: str,
    base: dict[str, str],
    overrides: dict[str, dict[str, str]],
    default_url: str,
) -> dict[str, str]:
    merged = dict(base)
    merged.update(overrides.get(asset_id, {}))
    merged.setdefault("license_url", default_url)
    merged.setdefault("license", "unknown")
    merged.setdefault("license_class", "unknown")
    return {
        "license": merged["license"],
        "license_class": merged["license_class"],
        "license_url": merged["license_url"],
    }


def build_assets(
    *,
    input_path: Path,
    out_dir: Path,
    manifest_out: Path | None,
    asset_version: str,
    language: str,
    language_tag: str,
    voice_filter: list[str] | None,
    source_url: str,
    source_revision: str,
    license_overrides: dict[str, dict[str, str]],
    dry_run: bool = False,
) -> dict:
    validate_asset_version(asset_version)
    if not language or not language_tag:
        fail("language and language tag must be non-empty")
    if not source_url.strip() or not source_revision.strip():
        fail("source URL and source revision must be non-empty")
    root, temp_dir = resolve_input_root(Path(input_path), _is_rhvoice_root)
    try:
        language_dir = root / "languages" / language
        if language_dir.is_symlink() or not language_dir.is_dir():
            fail(f"input does not contain languages/{language}/")
        try:
            lang = validate_rhvoice_language(language_dir, language)
        except DataAssetError as exc:
            fail(f"languages/{language}: {exc}")

        available = discover_voice_slugs(root, language)
        if voice_filter is not None:
            selected = []
            for slug in voice_filter:
                if not slug or not SLUG_RE.match(slug):
                    fail(f"invalid --voices slug {slug!r}")
                if slug not in available:
                    fail(f"requested voice {slug!r} not found with language {language!r}")
                selected.append(slug)
            selected = sorted(set(selected))
        else:
            selected = sorted(available)
        if not selected:
            fail(f"no voices with language {language!r} found under voices/")
        for slug in selected:
            vdir = root / "voices" / slug
            if vdir.is_symlink() or not vdir.is_dir():
                fail(f"voice directory voices/{slug} is missing or not a real directory")

        lang_id = f"rhvoice-lang-{language_tag}"
        payloads: dict[str, list[PayloadEntry]] = {f"languages/{language}": lang["entries"]}
        planned: list[dict] = []

        def add_asset(
            asset_id: str,
            kind: str,
            install_path: str,
            logical_root: str,
            info: dict,
            *,
            voice: str | None = None,
            requires: list[str] | None = None,
            recommended: bool = False,
            base_license: dict[str, str] | None = None,
        ) -> None:
            entries = info["entries"]
            archive_name = f"{asset_id}-{asset_version}.tar.gz"
            meta = {
                "id": asset_id,
                "kind": kind,
                "asset_version": asset_version,
                "install_path": install_path,
                "language": language_tag,
                "upstream_language": language,
                "archive": archive_name,
                "format": "tar.gz",
                "files": info["files"],
                "bytes": info["bytes"],
                "requires": list(requires or []),
                "recommended": recommended,
                "source_url": source_url,
                "source_revision": source_revision,
                "build_recipe": BUILD_RECIPE,
            }
            if voice is not None:
                meta["voice"] = voice
            lic = _asset_license(
                asset_id,
                base_license if base_license is not None else default_license(),
                license_overrides,
                source_url,
            )
            meta.update(lic)
            planned.append(
                {
                    "meta": meta,
                    "entries": entries,
                    "logical_root": logical_root,
                }
            )

        add_asset(
            lang_id,
            "language",
            f"languages/{lang['name']}",
            f"languages/{language}",
            lang,
            recommended=True,
        )
        voice_asset_ids = []
        for slug in selected:
            vdir = root / "voices" / slug
            try:
                voice = validate_rhvoice_voice(vdir, slug, language)
            except DataAssetError as exc:
                fail(f"voices/{slug}: {exc}")
            asset_id = f"rhvoice-voice-{slug}"
            voice_asset_ids.append(asset_id)
            add_asset(
                asset_id,
                "voice",
                f"voices/{slug}",
                f"voices/{slug}",
                voice,
                voice=voice["name"],
                requires=[lang_id],
                recommended=(slug == "irina"),
                base_license=BUILTIN_VOICE_LICENSES.get(asset_id, default_license()),
            )

        known_ids = {lang_id, *voice_asset_ids}
        unknown_overrides = sorted(set(license_overrides) - known_ids)
        if unknown_overrides:
            fail(f"license map contains unknown asset id(s): {', '.join(unknown_overrides)}")

        source_digest = None
        if not dry_run:
            source_digest = payload_digest(
                {item["logical_root"]: item["entries"] for item in planned}
            )

        manifest_assets: list[dict] = []
        if dry_run:
            for item in planned:
                preview = dict(item["meta"])
                preview["sha256"] = None
                preview["size"] = None
                manifest_assets.append(preview)
            return {
                "dry_run": True,
                "schema_version": 1,
                "build_recipe": BUILD_RECIPE,
                "source_url": source_url,
                "source_revision": source_revision,
                "source_input_sha256": None,
                "language": language,
                "language_tag": language_tag,
                "assets": manifest_assets,
            }

        out_dir = Path(out_dir)
        for item in planned:
            meta = dict(item["meta"])
            archive_path = out_dir / meta["archive"]
            sha256, size = write_deterministic_tar_gz(archive_path, item["entries"])
            meta["sha256"] = sha256
            meta["size"] = size
            manifest_assets.append(meta)

        manifest = {
            "schema_version": 1,
            "build_recipe": BUILD_RECIPE,
            "source_url": source_url,
            "source_revision": source_revision,
            "source_input_sha256": source_digest,
            "language": language,
            "language_tag": language_tag,
            "assets": manifest_assets,
        }
        target_manifest = Path(manifest_out) if manifest_out is not None else Path(out_dir) / "rhvoice-data-manifest.json"
        write_manifest(target_manifest, manifest)
        return manifest
    finally:
        if temp_dir is not None:
            import shutil

            shutil.rmtree(temp_dir, ignore_errors=True)


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--input", required=True, help="RHVoice data source directory or tar archive")
    p.add_argument(
        "--out-dir",
        default=str(REPO_ROOT / "build" / "data-assets" / "rhvoice"),
        help="output directory for archives (default: build/data-assets/rhvoice)",
    )
    p.add_argument("--manifest-out", default=None, help="manifest JSON path (default: <out-dir>/rhvoice-data-manifest.json)")
    p.add_argument("--asset-version", default=DEFAULT_ASSET_VERSION)
    p.add_argument("--language", default=DEFAULT_LANGUAGE, help="RHVoice language directory/name (default: Russian)")
    p.add_argument("--language-tag", default=None, help="BCP-47 language tag (default: ru for Russian)")
    p.add_argument("--voices", default=None, help="comma-separated voice slugs (default: all voices for the language)")
    p.add_argument("--source-url", default=DEFAULT_SOURCE_URL)
    p.add_argument("--source-revision", default=DEFAULT_SOURCE_REVISION)
    p.add_argument("--license-map", default=None, help="optional JSON license override file keyed by asset id")
    p.add_argument("--dry-run", action="store_true", help="validate input and report planned assets without writing")
    return p


def main(argv: list[str] | None = None) -> int:
    args = parser().parse_args(argv)
    language_tag = args.language_tag
    if language_tag is None:
        if args.language not in LANGUAGE_TAGS:
            fail(f"no default language tag for {args.language!r}; pass --language-tag")
        language_tag = LANGUAGE_TAGS[args.language]
    voice_filter = None
    if args.voices is not None:
        voice_filter = [part.strip() for part in args.voices.split(",") if part.strip()]
        if not voice_filter:
            fail("--voices must list at least one slug")
    try:
        overrides = load_license_map(Path(args.license_map) if args.license_map else None)
        manifest = build_assets(
            input_path=Path(args.input),
            out_dir=Path(args.out_dir),
            manifest_out=Path(args.manifest_out) if args.manifest_out else None,
            asset_version=args.asset_version,
            language=args.language,
            language_tag=language_tag,
            voice_filter=voice_filter,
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
        for asset in manifest["assets"]:
            print(f"{asset['archive']}  sha256={asset['sha256']}  size={asset['size']}")
        target = args.manifest_out or str(Path(args.out_dir) / "rhvoice-data-manifest.json")
        print(f"manifest: {target}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
