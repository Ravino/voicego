#!/usr/bin/env python3
"""Build, sign and optionally publish the voicego W6 plugin catalog.

Converts legacy schema-1 engine bundles (manifest.json + engine binary +
example config + licenses + bundled libraries) into deterministic ``.tar.gz``
bundles, writes a signed schema-2 ``plugin-index-v2.json`` (signed over
``voicego-plugin-index-v2\n``), and copies everything into ``build/catalog``
by default.  RHVoice, Piper and classic eSpeak manifests are emitted as schema
2 with catalog asset descriptors (RHVoice, Piper, Newfon and eSpeak/GNU
eSpeak-ng); Newfon and eSpeak-ng require voicego 2.8.1.

Data assets (RHVoice language/voice packs, classic ``espeak-data``,
``espeak-ng-data``, ``newfon-rulex-data``, the three Granit Miron voice packs,
the five ``piper-streaming`` voice bundles, and the external-engine voice
packs including ``kadet-voice-egor`` and ``tremola-voice-full``) are supplied
by a pinned data build manifest passed with ``--data-manifest ENGINE=PATH``.
For external engines (``piper``, ``piper-streaming``) catalog URLs point at
the immutable engine repository ``voicepacks-v1`` release and no local archive
is staged.  The manifest JSON contract is::

    {
      "schema_version": 1,
      "engine": "rhvoice" | "espeak" | "espeak-ng" | "newfon" | "granit" |
                "lumen" | "vesper" | "zarya" | "kadet" | "largo" |
                "tremola" | "piper-streaming",
      "recipe": "rhvoice-voice-pack-release-v1" | "rhvoice-data-build-v1" |
                "espeak-voice-pack-release-v1" | "espeak-classic-data-build-v1" |
                "espeak-ng-data-build-v1" | "newfon-rulex-data-build-v1" |
                "granit-voice-pack-release-v1" | "lumen-voice-pack-release-v1" |
                "vesper-voice-pack-release-v1" | "zarya-voice-pack-release-v1" |
                "kadet-voice-pack-release-v1" | "largo-voice-pack-release-v1" |
                "tremola-voice-pack-release-v1" |
                "piper-streaming-voice-pack-release-v1" |
                "split-streaming-bundle-v1",
      "assets": [
        {
          "id": "rhvoice-lang-ru",
          "asset_version": "1.0.0",
          "archive": "rhvoice-lang-ru-1.0.0.tar.gz",
          "path": "relative/or/absolute/path/to/archive.tar.gz",
          "sha256": "<64 lowercase hex>",
          "size": 12345,
          "license": "...", "license_url": "...", "license_class": "free|nonfree|unknown"
        }
      ]
    }

``archive`` is optional when the source filename already matches
``<id>-<asset_version>.tar.gz``; the descriptor version is fixed by the catalog
metadata.  The builder verifies each archive's SHA-256 and size before
assembling descriptors, stages archives and ``.sha256`` sidecars beside the
plugin bundles, refuses to overwrite an immutable data archive whose digest
differs, and uploads them only with the explicit ``--publish`` flag.

Examples:
  # Local signed dry run using existing W6 espeak bundle and legacy snapshots:
  python3 scripts/build_plugin_catalog.py \\
      --engines rhvoice,piper,newfon,espeak \\
      --bundle rhvoice=build/catalog-work/snapshot-rhvoice \\
      --bundle piper=build/catalog-work/snapshot-piper \\
      --bundle newfon=build/catalog-work/snapshot-newfon \\
      --espeak-bundle build/plugin-bundles/espeak-1.0.0-linux-amd64.tar.gz \\
      --signing-key "$HOME/.config/voicego/signing/plugin-catalog-ed25519.pem" \\
      --out-dir build/catalog

  # Multi-arch build (repeatable scoped ENGINE:ARCH=PATH inputs merge into
  # one catalog version carrying linux-amd64 and linux-arm64 assets; Piper
  # universal models are emitted with os/arch "any"):
  python3 scripts/build_plugin_catalog.py --allow-unsigned \\
      --engines newfon --arch amd64,arm64 \\
      --bundle newfon:amd64=build/native/newfon/amd64 \\
      --bundle newfon:arm64=build/native/newfon/arm64 \\
      --host-requirements newfon:amd64=build/native/newfon/amd64-host-requirements.json \\
      --host-requirements newfon:arm64=build/native/newfon/arm64-host-requirements.json \\
      --out-dir build/catalog-work/test-unsigned

  # Unsigned local dry run:
  python3 scripts/build_plugin_catalog.py --allow-unsigned \\
      --bundle rhvoice=build/catalog-work/snapshot-rhvoice \\
      --out-dir build/catalog-work/test-unsigned

Never copy the signing key into the repository.  Publication is opt-in via
``--publish`` and uses the GitHub CLI (``gh``).  ``--publish`` first queries
the existing ``plugin-catalog`` release asset list/digests and refuses to
overwrite any versioned bundle, data archive or sidecar whose bytes differ;
identical immutable assets are skipped and new ones are uploaded without
``--clobber``.  Only ``plugin-index-v2.json``, ``plugin-index-v2.json.sig``
and ``SHA256SUMS`` may be replaced (with ``--clobber``) after local schema,
Ed25519 signature and checksum verification.  Frozen schema-1 index names are
rejected.  Before CI publish jobs run, call
``python3 scripts/plugin_upstreams.py validate --lock plugins/upstreams.lock.json``
(optionally with ``--require-pinned`` once all pending data pins are filled).
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Callable, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

from plugin_catalog_common import (  # noqa: E402
    CATALOG_TAG,
    DEFAULT_KEY_ID,
    DEFAULT_RELEASE_REPO,
    DEFAULT_URL_BASE,
    INDEX_SIG_DOMAIN,
    MANIFEST_NAME,
    MANIFEST_SIG_DOMAIN,
    REPO_DEFAULT,
    SIGNATURE_NAME,
    SOURCE_URL,
    CatalogError,
    Ed25519Signer,
    canonical_json,
    detect_arch,
    detect_revision,
    fail,
    parse_signature_envelope,
    read_archive,
    read_regular,
    sha256_bytes,
    usage_error,
    validate_catalog,
    validate_host_requirements,
    validate_legacy_bundle,
    validate_manifest,
    validate_plugin_assets_against_manifest,
    validate_semver,
    verify_ed25519,
    write_file_checked,
    write_tar_gz,
)
import plugin_build_revisions as build_revisions  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
from plugin_catalog_metadata import (  # noqa: E402
    ENGINE_META,
    ENGINE_ORDER,
    ESPEAK_DATA_BUILD_RECIPE,
    ESPEAK_NG_DATA_BUILD_RECIPE,
    ESPEAK_VOICE_DATA_BUILD_RECIPE,
    GRANIT_VOICE_DATA_BUILD_RECIPE,
    KADET_VOICE_DATA_BUILD_RECIPE,
    LARGO_VOICE_DATA_BUILD_RECIPE,
    LUMEN_VOICE_DATA_BUILD_RECIPE,
    NEWFON_DATA_BUILD_RECIPE,
    PIPER_MODEL_DATA_BUILD_RECIPE,
    PIPER_STREAMING_BUILD_RECIPE,
    PIPER_STREAMING_VOICE_DATA_BUILD_RECIPE,
    RHVOICE_DATA_BUILD_RECIPE,
    RHVOICE_VOICE_DATA_BUILD_RECIPE,
    TREMOLA_VOICE_DATA_BUILD_RECIPE,
    VESPER_VOICE_DATA_BUILD_RECIPE,
    ZARYA_VOICE_DATA_BUILD_RECIPE,
    asset_template_ids,
    asset_templates,
    catalog_plugin,
    catalog_version,
    data_archive_name,
    manifest_metadata,
    manifest_tags,
)

ALL_ENGINES = tuple(ENGINE_ORDER) + ("espeak",)
_ARCH_ORDER = ("amd64", "arm64", "arm", "386", "riscv64")
INDEX_FILENAME = "plugin-index-v2.json"
INDEX_SIG_FILENAME = INDEX_FILENAME + ".sig"
DEFAULT_SIGNING_KEY_EXAMPLE = (
    "$HOME/.config/voicego/signing/plugin-catalog-ed25519.pem"
)
# Only these catalog pointers may be replaced on an existing release after
# local verification.  Every versioned plugin bundle, data archive and sidecar
# is immutable and is never uploaded with --clobber.
SHA256SUMS_FILENAME = "SHA256SUMS"
PUBLISH_MUTABLE_METADATA = (INDEX_FILENAME, INDEX_SIG_FILENAME, SHA256SUMS_FILENAME)
PUBLISH_FROZEN_V1 = ("plugin-index.json", "plugin-index.json.sig")

# Frozen schema-1 assets on the live plugin-catalog release before the first
# schema-2 publish.  Publish verification requires any present frozen asset to
# match this inventory, exempts it from schema-2 SHA256SUMS coverage and never
# uploads, replaces or deletes it.  Names are therefore reserved: a local
# schema-2 output must use a bumped version instead of colliding here.
# Sidecar entries are the exact ``<bundle sha256>  <bundle name>\n`` files.
FROZEN_LEGACY_RELEASE_ASSETS: dict[str, dict[str, Any]] = {
    "plugin-index.json": {
        "size": 21880,
        "sha256": "5623655bc0d4c1bb4c1092b3de61d8359a176dcd941f2915da5049e597bbbfb5",
    },
    "plugin-index.json.sig": {
        "size": 140,
        "sha256": "9bfcca7d465ca07a0570cb402161f063824edda60e25c4c9f9ca7a9feb8ed76e",
    },
    "espeak-1.0.0-linux-amd64.tar.gz": {
        "size": 9768855,
        "sha256": "99763b67cc7cccafe6c09205de563b715bdba304cb7e5882339cc708c6bbd610",
    },
    "espeak-1.0.0-linux-amd64.tar.gz.sha256": {
        "size": 98,
        "sha256": "6b80d3dc294d8227ec9a89b4b35a31484d97f437a945d7b0fcde2d79dae2003b",
    },
    "newfon-0.3.0-linux-amd64.tar.gz": {
        "size": 10613773,
        "sha256": "d17b494b50df763d82e6295c4c27cb6ed97bc7be60b3aeb5dda914bb83c6d125",
    },
    "newfon-0.3.0-linux-amd64.tar.gz.sha256": {
        "size": 98,
        "sha256": "76374d82318b11da56d5430393dc7717707d1a4138fd3172d48a73519d3f039f",
    },
    "piper-1.0.0-linux-amd64.tar.gz": {
        "size": 19555573,
        "sha256": "4687ab5802e016809615a197b761d9f4f8451052e9c751a8c4f327c8470e90be",
    },
    "piper-1.0.0-linux-amd64.tar.gz.sha256": {
        "size": 97,
        "sha256": "655df775185a6cf0e63d878127e4c492cf17da824a1b44979ef45a431d8aa66e",
    },
    "rhvoice-1.0.1-linux-amd64.tar.gz": {
        "size": 9743050,
        "sha256": "179b838596bcd3ced6326786d03618965b9a93f50471c03cdb3d78a384d86201",
    },
    "rhvoice-1.0.1-linux-amd64.tar.gz.sha256": {
        "size": 99,
        "sha256": "ed56e600b952bddee5511dbcdf8842f9b51dc5528f6fc77ea6f9e3fcee66d59f",
    },
}
PUBLISH_FROZEN_LEGACY_NAMES = frozenset(FROZEN_LEGACY_RELEASE_ASSETS)


def frozen_legacy_release_inventory() -> dict[str, dict[str, Any]]:
    """Return a copy of the frozen legacy schema-1 release inventory."""
    return {
        name: dict(entry)
        for name, entry in FROZEN_LEGACY_RELEASE_ASSETS.items()
    }


def frozen_legacy_asset(name: str) -> Optional[dict[str, Any]]:
    """Return the frozen legacy inventory entry for ``name``, if any."""
    entry = FROZEN_LEGACY_RELEASE_ASSETS.get(name)
    return dict(entry) if entry is not None else None


def parse_args(argv: Optional[list[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Build the signed voicego plugin catalog from legacy bundles.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "Signing key example (external, never commit it):\n"
            f"  {DEFAULT_SIGNING_KEY_EXAMPLE}\n"
            "The private key must be PKCS#8 PEM Ed25519.  Without --signing-key\n"
            "pass --allow-unsigned for a local dry run."
        ),
    )
    parser.add_argument("--repo", type=Path, default=REPO_DEFAULT, help="voicego repository root")
    parser.add_argument(
        "--out-dir",
        type=Path,
        default=None,
        help="output directory (default: <repo>/build/catalog)",
    )
    parser.add_argument(
        "--work-dir",
        type=Path,
        default=None,
        help="scratch directory for staging and espeak wrapper output (default: <repo>/build/catalog-work)",
    )
    parser.add_argument(
        "--input-root",
        type=Path,
        default=None,
        help="root containing <engine>-bundle legacy dirs (default: <repo>/build)",
    )
    parser.add_argument(
        "--bundle",
        action="append",
        default=[],
        metavar="ENGINE[:ARCH]=DIR",
        help=(
            "bundle directory override for an engine (repeatable; ARCH scopes "
            "the override for multi-arch builds)"
        ),
    )
    parser.add_argument(
        "--engines",
        default=None,
        help=(
            "comma-separated engines to build (default: rhvoice,piper,newfon; "
            "espeak is added automatically when --espeak-bundle/--espeak-legacy-dir is given)"
        ),
    )
    parser.add_argument(
        "--espeak-bundle",
        action="append",
        default=[],
        metavar="[ENGINE:ARCH=]ARCHIVE",
        help=(
            "prebuilt classic espeak .tar.gz (repeatable; ENGINE:ARCH= scopes "
            "the archive for multi-arch builds)"
        ),
    )
    parser.add_argument(
        "--espeak-legacy-dir",
        type=Path,
        default=None,
        help="legacy classic espeak bundle dir, converted via scripts/build_espeak_plugin_bundle.py",
    )
    parser.add_argument(
        "--espeak-wrapper",
        type=Path,
        default=None,
        help="path to build_espeak_plugin_bundle.py (default: scripts/build_espeak_plugin_bundle.py)",
    )
    parser.add_argument(
        "--host-requirements",
        action="append",
        default=[],
        metavar="ENGINE[:ARCH]=PATH",
        help=(
            "host-requirements sidecar for a native plugin bundle (repeatable; "
            "ARCH scopes the sidecar for multi-arch builds; defaults to "
            "<bundle-parent>/<engine>.host-requirements.json)"
        ),
    )
    parser.add_argument(
        "--data-manifest",
        action="append",
        default=[],
        metavar="ENGINE=PATH",
        help=(
            "pinned data build manifest for schema-2 data assets (repeatable; "
            "required for rhvoice, espeak, espeak-ng and newfon)"
        ),
    )
    parser.add_argument(
        "--arch",
        default=None,
        help=(
            "target architecture (amd64, arm64, arm, 386, riscv64); comma-separated "
            "with scoped ENGINE:ARCH inputs"
        ),
    )
    parser.add_argument(
        "--revision",
        default=None,
        help=(
            "legacy single manifest source revision override for all engines "
            "(default: per-engine pins from --revision-pins)"
        ),
    )
    parser.add_argument(
        "--revision-pins",
        type=Path,
        default=None,
        metavar="PATH",
        help=(
            "pinned build revisions file keyed by engine and plugin version "
            "(default: <repo>/plugins/build-revisions.json)"
        ),
    )
    parser.add_argument(
        "--require-pinned-revisions",
        action="store_true",
        help=(
            "fail closed unless every engine/plugin version has a pinned build "
            "revision; forbids --revision"
        ),
    )
    parser.add_argument(
        "--url-base",
        default=DEFAULT_URL_BASE,
        help=f"asset URL base (default: {DEFAULT_URL_BASE})",
    )
    parser.add_argument(
        "--signing-key",
        default=None,
        help=(
            "Ed25519 PKCS#8 PEM private key path (external, never copy into the repo); "
            f"example: {DEFAULT_SIGNING_KEY_EXAMPLE}"
        ),
    )
    parser.add_argument("--key-id", default=DEFAULT_KEY_ID, help=f"signature key_id (default: {DEFAULT_KEY_ID})")
    parser.add_argument("--allow-unsigned", action="store_true", help="build without signatures for local dry runs")
    parser.add_argument(
        "--force",
        action="store_true",
        help=(
            "replace existing mutable catalog outputs; immutable data archives "
            "with different content are still refused"
        ),
    )
    parser.add_argument(
        "--generated-at",
        default=None,
        help="optional catalog generated_at timestamp (omitted by default for deterministic output)",
    )
    parser.add_argument(
        "--write-checksums",
        action="store_true",
        help=(
            "write SHA256SUMS for a signed build without publishing; used by "
            "the protected publish workflow between signing and preflight"
        ),
    )
    parser.add_argument(
        "--publish",
        action="store_true",
        help=(
            "upload outputs to the GitHub release plugin-catalog; immutable "
            "versioned assets are never clobbered and existing bytes must match, "
            "only verified index/signature/SHA256SUMS metadata may be replaced"
        ),
    )
    parser.add_argument(
        "--release-repo",
        default=DEFAULT_RELEASE_REPO,
        help=f"GitHub repository for --publish (default: {DEFAULT_RELEASE_REPO})",
    )
    parser.add_argument(
        "--base-index",
        type=Path,
        default=None,
        help=(
            "verified published schema-2 plugin-index-v2.json to merge with; "
            "engines not selected for rebuild/refresh are copied verbatim and "
            "reused asset digests are included in SHA256SUMS"
        ),
    )
    parser.add_argument(
        "--base-sums",
        type=Path,
        default=None,
        help=(
            "verified published SHA256SUMS matching --base-index; required to "
            "carry reused asset digests into the merged SHA256SUMS"
        ),
    )
    parser.add_argument(
        "--expected-base-index-sha256",
        default="",
        help=(
            "expected published base plugin-index-v2.json sha256; --publish "
            "fails before any mutable pointer update if the release differs"
        ),
    )
    parser.add_argument(
        "--expected-base-trio-sha256",
        default="",
        help=(
            "expected published base mutable trio digest; --publish re-checks "
            "it immediately before clobbering the pointer files"
        ),
    )
    parser.add_argument(
        "--data-only-engine",
        action="append",
        default=[],
        choices=ALL_ENGINES,
        help=(
            "engine refreshed without rebuilding its native bundle (metadata/"
            "data asset update); requires --base-index and an existing base "
            "plugin entry (repeatable)"
        ),
    )
    return parser.parse_args(argv)


def _espeak_bundle_values(args: argparse.Namespace) -> list[str]:
    raw = getattr(args, "espeak_bundle", None)
    if raw is None:
        return []
    if isinstance(raw, (str, Path)):
        return [str(raw)]
    return [str(item) for item in raw]


def parse_engines(args: argparse.Namespace) -> list[str]:
    espeak_bundles = _espeak_bundle_values(args)
    if espeak_bundles and args.espeak_legacy_dir:
        usage_error("pass only one of --espeak-bundle and --espeak-legacy-dir")
    for value in espeak_bundles:
        archive = value.split("=", 1)[1] if "=" in value else value
        if Path(archive).suffixes[-2:] != [".tar", ".gz"]:
            usage_error(f"--espeak-bundle must be a .tar.gz archive, got {value!r}")
    if args.espeak_legacy_dir and not args.espeak_legacy_dir.is_dir():
        usage_error(f"--espeak-legacy-dir is not a directory: {args.espeak_legacy_dir}")
    if args.engines:
        selected = [part.strip() for part in args.engines.split(",") if part.strip()]
        if not selected:
            usage_error("--engines must list at least one engine")
    else:
        selected = list(ENGINE_ORDER)
    if (espeak_bundles or args.espeak_legacy_dir) and "espeak" not in selected:
        selected.append("espeak")
    seen: set[str] = set()
    for engine in selected:
        if engine not in ALL_ENGINES:
            usage_error(f"unknown engine {engine!r} (known: {', '.join(ALL_ENGINES)})")
        if engine in seen:
            usage_error(f"engine {engine!r} listed more than once")
        seen.add(engine)
    data_only = set(getattr(args, "data_only_engine", None) or [])
    espeak_bundle_override = False
    for value in args.bundle or []:
        if "=" in value:
            lhs = value.split("=", 1)[0].strip()
            eng = lhs.split(":", 1)[0].strip()
            if eng == "espeak":
                espeak_bundle_override = True
    if (
        "espeak" in seen
        and "espeak" not in data_only
        and not (espeak_bundles or args.espeak_legacy_dir or espeak_bundle_override)
    ):
        usage_error(
            "engine espeak requires --bundle espeak[:ARCH]=DIR, "
            "--espeak-bundle or --espeak-legacy-dir"
        )
    return selected


DATA_MANIFEST_RECIPES = {
    "rhvoice": RHVOICE_VOICE_DATA_BUILD_RECIPE,
    "espeak": ESPEAK_VOICE_DATA_BUILD_RECIPE,
    "piper": PIPER_MODEL_DATA_BUILD_RECIPE,
    "espeak-ng": ESPEAK_NG_DATA_BUILD_RECIPE,
    "newfon": NEWFON_DATA_BUILD_RECIPE,
    "granit": GRANIT_VOICE_DATA_BUILD_RECIPE,
    "lumen": LUMEN_VOICE_DATA_BUILD_RECIPE,
    "vesper": VESPER_VOICE_DATA_BUILD_RECIPE,
    "zarya": ZARYA_VOICE_DATA_BUILD_RECIPE,
    "kadet": KADET_VOICE_DATA_BUILD_RECIPE,
    "largo": LARGO_VOICE_DATA_BUILD_RECIPE,
    "tremola": TREMOLA_VOICE_DATA_BUILD_RECIPE,
    "piper-streaming": PIPER_STREAMING_VOICE_DATA_BUILD_RECIPE,
}
# Frozen pre-migration data recipes accepted alongside the current recipe for
# already-published versions (dual-accept deprecation window).
LEGACY_DATA_MANIFEST_RECIPES = {
    "espeak": (ESPEAK_DATA_BUILD_RECIPE,),
    "rhvoice": (RHVOICE_DATA_BUILD_RECIPE,),
    "piper-streaming": (PIPER_STREAMING_BUILD_RECIPE,),
}
DATA_ARTIFACT_OVERRIDE_FIELDS = (
    "license",
    "license_url",
    "license_class",
    "display_name",
    "description",
)
DATA_MANIFEST_ALLOWED_TOP = {
    "schema_version", "engine", "recipe", "build_recipe", "assets", "artifacts",
    "language", "language_tag", "source_input_sha256", "source_revision", "source_url",
}
DATA_MANIFEST_ALLOWED_ENTRY = {
    "id", "kind", "asset_version", "archive", "archive_name", "filename", "path",
    "archive_path", "sha256", "size", "bytes", "format", "files", "install_path",
    "language", "voice", "upstream_language", "upstream_voice", "recommended",
    "tags", "requires", "conflicts", "replaces", "license", "license_url",
    "license_class", "source_url", "source_revision", "build_recipe",
    "display_name", "description", "metadata",
}


def parse_data_manifests(values: list[str]) -> dict[str, Path]:
    manifests: dict[str, Path] = {}
    for value in values:
        if "=" not in value:
            usage_error(f"--data-manifest expects ENGINE=PATH, got {value!r}")
        engine, raw_path = value.split("=", 1)
        engine = engine.strip()
        if engine not in DATA_MANIFEST_RECIPES:
            usage_error(
                f"--data-manifest engine must be one of "
                f"{', '.join(sorted(DATA_MANIFEST_RECIPES))}, got {engine!r}"
            )
        if not raw_path.strip():
            usage_error(f"--data-manifest {engine}= requires a file path")
        if engine in manifests:
            usage_error(f"--data-manifest {engine} given more than once")
        manifests[engine] = Path(raw_path).expanduser()
    return manifests


def _canonical_input_arch(raw: str, what: str) -> str:
    value = raw.strip()
    if not value:
        usage_error(f"{what} requires a non-empty architecture")
    try:
        return detect_arch(value)
    except CatalogError:
        usage_error(f"{what} has unsupported architecture {raw!r}")


def _split_scoped_key(
    raw: str, *, flag: str
) -> tuple[str, Optional[str]]:
    lhs = raw.strip()
    if ":" not in lhs:
        return lhs, None
    engine, raw_arch = lhs.split(":", 1)
    engine = engine.strip()
    arch = _canonical_input_arch(raw_arch, f"{flag} {lhs}")
    return engine, arch


def parse_arch_list(raw: Optional[str]) -> Optional[list[str]]:
    if raw is None:
        return None
    arches: list[str] = []
    for part in raw.split(","):
        if not part.strip():
            usage_error(f"--arch contains an empty architecture: {raw!r}")
        arch = _canonical_input_arch(part, "--arch")
        if arch not in arches:
            arches.append(arch)
    if not arches:
        usage_error("--arch must list at least one architecture")
    return arches


def parse_host_requirement_paths(values: list[str]) -> dict[str, Path]:
    paths: dict[str, Path] = {}
    for value in values:
        if "=" not in value:
            usage_error(
                f"--host-requirements expects ENGINE[:ARCH]=PATH, got {value!r}"
            )
        lhs, raw_path = value.split("=", 1)
        engine, arch = _split_scoped_key(lhs, flag="--host-requirements")
        if engine not in ALL_ENGINES:
            usage_error(
                f"--host-requirements engine must be one of "
                f"{', '.join(ALL_ENGINES)}, got {engine!r}"
            )
        key = f"{engine}:{arch}" if arch is not None else engine
        if not raw_path.strip():
            usage_error(f"--host-requirements {lhs}= requires a file path")
        if key in paths:
            usage_error(f"--host-requirements {key} given more than once")
        paths[key] = Path(raw_path).expanduser()
    return paths


def _find_host_requirements_sidecar(
    engine: str,
    candidates: list[Path],
    explicit: Optional[Path],
) -> Path:
    if explicit is not None:
        path = explicit.resolve()
        if not path.is_file():
            fail(f"{engine} host-requirements sidecar not found: {path}")
        return path
    for candidate in candidates:
        if candidate.exists() or candidate.is_symlink():
            return candidate.resolve()
    fail(
        f"{engine} bundle requires a host-requirements sidecar; pass "
        f"--host-requirements {engine}=PATH or place {engine}.host-requirements.json "
        f"at one of: {', '.join(str(p) for p in candidates)}"
    )


def load_host_requirements_sidecar(
    path: Path,
    *,
    engine: str,
    arch: str,
) -> dict[str, Any]:
    """Load, strictly validate and identity-check a native bundle sidecar."""
    path = Path(path)
    if path.is_symlink() or not path.is_file():
        fail(f"{engine} host-requirements sidecar is not a regular file: {path}")
    raw = read_regular(path, f"{engine} host-requirements sidecar", max_bytes=1 << 20)
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"{engine} host-requirements sidecar {path}: invalid JSON: {exc}")
    validate_host_requirements(doc, f"{engine} host-requirements sidecar {path}")
    if doc.get("os") != "linux":
        fail(f"{engine} host-requirements sidecar {path}: os must be linux")
    if doc.get("arch") != arch:
        fail(
            f"{engine} host-requirements sidecar {path}: arch {doc.get('arch')!r} "
            f"!= target arch {arch!r}"
        )
    name = path.name
    suffix = ".host-requirements.json"
    if name.endswith(suffix):
        declared_engine = name[: -len(suffix)]
        if declared_engine != engine:
            fail(
                f"{engine} host-requirements sidecar {path}: filename engine "
                f"{declared_engine!r} != {engine!r}"
            )
    return doc


def sha256_file(path: Path, what: str) -> tuple[str, int]:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if path.is_symlink() or not path.is_file():
        fail(f"{what} is not a regular file: {path}")
    digest = hashlib.sha256()
    total = 0
    try:
        with path.open("rb") as fh:
            while True:
                chunk = fh.read(1024 * 1024)
                if not chunk:
                    break
                digest.update(chunk)
                total += len(chunk)
    except OSError as exc:
        fail(f"cannot read {what} {path}: {exc}")
    if total != st.st_size:
        fail(f"{what} {path} size changed while hashing ({st.st_size} -> {total})")
    return digest.hexdigest(), total


def verify_staged_data_artifact(spec: dict[str, Any], label: str) -> None:
    path = spec.get("staged_path")
    if not isinstance(path, Path):
        fail(f"{label} is missing staged_path")
    digest, size = sha256_file(path, f"data artifact {spec['id']}")
    if digest != spec.get("sha256") or size != spec.get("size"):
        fail(
            f"{label} file {path} does not match declared sha256/size "
            f"(declared {spec.get('sha256')}/{spec.get('size')}, actual {digest}/{size})"
        )


def load_data_manifest(path: Path, engine: str) -> dict[str, dict[str, Any]]:
    """Load and verify a pinned data build manifest for *engine*.

    Returns a mapping asset id -> normalized spec with ``staged_path``,
    ``archive_name``, ``sha256``, ``size`` and optional license overrides.
    """
    if engine not in DATA_MANIFEST_RECIPES:
        fail(f"engine {engine!r} does not use catalog-hosted data artifacts")
    manifest_path = Path(path).expanduser().resolve()
    raw = read_regular(manifest_path, "data build manifest", max_bytes=1 << 20)
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"invalid data build manifest JSON {manifest_path}: {exc}")
    if not isinstance(doc, dict):
        fail(f"data build manifest {manifest_path} must be a JSON object")
    unknown = set(doc) - DATA_MANIFEST_ALLOWED_TOP
    if unknown:
        fail(
            f"data build manifest {manifest_path} has unknown field(s): "
            + ", ".join(sorted(unknown))
        )
    schema_version = doc.get("schema_version", 1)
    if schema_version != 1:
        fail(f"data build manifest {manifest_path}: schema_version must be 1")
    declared_engine = doc.get("engine")
    if declared_engine is not None and declared_engine != engine:
        fail(
            f"data build manifest {manifest_path}: engine {declared_engine!r} "
            f"does not match {engine!r}"
        )
    allowed_recipes = {
        DATA_MANIFEST_RECIPES[engine],
        *LEGACY_DATA_MANIFEST_RECIPES.get(engine, ()),
    }
    for recipe in (doc.get("recipe"), doc.get("build_recipe")):
        if recipe is not None and recipe not in allowed_recipes:
            fail(
                f"data build manifest {manifest_path}: recipe {recipe!r} != "
                f"{DATA_MANIFEST_RECIPES[engine]!r}"
            )
    entries = doc.get("assets")
    if entries is None:
        entries = doc.get("artifacts")
    if not isinstance(entries, list) or not entries:
        fail(f"data build manifest {manifest_path}: assets must be a non-empty list")

    templates = {asset["id"]: asset for asset in asset_templates(engine)}
    expected_ids = set(templates)
    specs: dict[str, dict[str, Any]] = {}
    for idx, entry in enumerate(entries):
        label = f"data build manifest {manifest_path} assets[{idx}]"
        if not isinstance(entry, dict):
            fail(f"{label} must be an object")
        unknown = set(entry) - DATA_MANIFEST_ALLOWED_ENTRY
        if unknown:
            fail(f"{label} has unknown field(s): {', '.join(sorted(unknown))}")
        if "needs_pin" in entry or "needs_pin" in doc:
            fail(f"{label} must be pinned (needs_pin is not allowed)")
        asset_id = entry.get("id")
        if not isinstance(asset_id, str) or asset_id not in templates:
            fail(f"{label} references unknown {engine} data asset id {asset_id!r}")
        if asset_id in specs:
            fail(f"data build manifest {manifest_path} duplicates asset {asset_id!r}")
        template_version = templates[asset_id]["asset_version"]
        asset_version = entry.get("asset_version", template_version)
        if asset_version != template_version:
            fail(
                f"{label} asset_version {asset_version!r} != catalog metadata "
                f"version {template_version!r}"
            )
        expected_archive = data_archive_name(asset_id, template_version)
        declared_archive = None
        for key in ("archive", "archive_name", "filename"):
            if key in entry:
                if not isinstance(entry[key], str) or not entry[key].strip():
                    fail(f"{label} {key} must be a non-empty string")
                if declared_archive is not None and declared_archive != entry[key]:
                    fail(f"{label} has conflicting archive names")
                declared_archive = entry[key]
        if declared_archive is not None and declared_archive != expected_archive:
            fail(
                f"{label} archive {declared_archive!r} != expected {expected_archive!r}"
            )
        external = engine in metadata.EXTERNAL_DATA_URL_BASES
        raw_source_path = entry.get("path", entry.get("archive_path"))
        if external:
            # External data assets live on the immutable engine repository
            # release; the manifest records verified digests/sizes and URLs.
            sha = entry.get("sha256")
            if not isinstance(sha, str) or len(sha) != 64 or any(ch not in "0123456789abcdef" for ch in sha):
                fail(f"{label} has an invalid sha256")
            size = entry.get("size")
            if not isinstance(size, int) or isinstance(size, bool) or size <= 0:
                fail(f"{label} has an invalid size")
            url = entry.get("url")
            expected_base = metadata.data_url_base(engine).rstrip("/")
            expected_url = f"{expected_base}/{expected_archive}"
            if url is not None and url != expected_url:
                fail(f"{label} url {url!r} != expected {expected_url!r}")
            spec: dict[str, Any] = {
                "id": asset_id,
                "asset_version": asset_version,
                "archive_name": expected_archive,
                "external": True,
                "url": expected_url,
                "sha256": sha,
                "size": size,
            }
        else:
            if raw_source_path is None:
                # Data builders place archives beside the manifest and identify
                # them by ``archive``; accept that layout without inventing a path.
                raw_source_path = declared_archive or expected_archive
            if not isinstance(raw_source_path, str) or not raw_source_path.strip():
                fail(f"{label} requires a path or archive name for the built data archive")
            source_path = Path(raw_source_path).expanduser()
            if not source_path.is_absolute():
                source_path = manifest_path.parent / source_path
            if source_path.is_symlink():
                fail(f"{label} data archive must not be a symlink: {source_path}")
            source_path = source_path.resolve()
            if declared_archive is None and source_path.name != expected_archive:
                fail(
                    f"{label} archive filename {source_path.name!r} != expected "
                    f"{expected_archive!r} (name the archive or pass archive)"
                )
            sha = entry.get("sha256")
            if not isinstance(sha, str) or len(sha) != 64 or any(ch not in "0123456789abcdef" for ch in sha):
                fail(f"{label} has an invalid sha256")
            size = entry.get("size")
            if not isinstance(size, int) or isinstance(size, bool) or size <= 0:
                fail(f"{label} has an invalid size")
            actual_sha, actual_size = sha256_file(source_path, f"data artifact {asset_id}")
            if actual_size != size:
                fail(
                    f"{label} {source_path} size mismatch: declared {size}, actual {actual_size}"
                )
            if actual_sha != sha:
                fail(
                    f"{label} {source_path} sha256 mismatch: declared {sha}, actual {actual_sha}"
                )
            spec = {
                "id": asset_id,
                "asset_version": asset_version,
                "archive_name": expected_archive,
                "staged_path": source_path,
                "sha256": sha,
                "size": size,
            }
        metadata_section = entry.get("metadata")
        if metadata_section is not None:
            if not isinstance(metadata_section, dict):
                fail(f"{label} metadata must be an object when present")
            unknown_meta = set(metadata_section) - set(DATA_ARTIFACT_OVERRIDE_FIELDS)
            if unknown_meta:
                fail(
                    f"{label} metadata has unknown field(s): "
                    + ", ".join(sorted(unknown_meta))
                )
        for field in DATA_ARTIFACT_OVERRIDE_FIELDS:
            value = entry.get(field)
            if value is None and isinstance(metadata_section, dict):
                value = metadata_section.get(field)
            if value is None:
                continue
            if not isinstance(value, str) or not value.strip():
                fail(f"{label} {field} must be a non-empty string")
            if field == "license_class" and value not in ("free", "nonfree", "unknown"):
                fail(f"{label} license_class {value!r} must be free, nonfree or unknown")
            spec[field] = value
        specs[asset_id] = spec
    missing = sorted(expected_ids - set(specs))
    if missing:
        fail(
            f"data build manifest {manifest_path} is missing {engine} data asset(s): "
            + ", ".join(missing)
        )
    return specs


def parse_bundle_overrides(values: list[str]) -> dict[str, Path]:
    overrides: dict[str, Path] = {}
    for value in values:
        if "=" not in value:
            usage_error(f"--bundle expects ENGINE[:ARCH]=DIR, got {value!r}")
        lhs, raw_dir = value.split("=", 1)
        engine, arch = _split_scoped_key(lhs, flag="--bundle")
        if engine not in ALL_ENGINES:
            usage_error(f"--bundle engine must be one of {', '.join(ALL_ENGINES)}, got {engine!r}")
        key = f"{engine}:{arch}" if arch is not None else engine
        if not raw_dir.strip():
            usage_error(f"--bundle {lhs}= requires a directory")
        if key in overrides:
            usage_error(f"--bundle {key} given more than once")
        overrides[key] = Path(raw_dir).expanduser()
    return overrides


def parse_espeak_bundles(values: list[str]) -> dict[str, Path]:
    bundles: dict[str, Path] = {}
    for value in values:
        if "=" in value:
            lhs, raw_archive = value.split("=", 1)
            engine, arch = _split_scoped_key(lhs, flag="--espeak-bundle")
            if engine != "espeak":
                usage_error(f"--espeak-bundle engine must be espeak, got {engine!r}")
            key = f"espeak:{arch}" if arch is not None else "espeak"
        else:
            raw_archive = value
            key = "espeak"
        if not raw_archive.strip():
            usage_error(f"--espeak-bundle {value!r} requires an archive path")
        if key in bundles:
            usage_error(f"--espeak-bundle {key} given more than once")
        bundles[key] = Path(raw_archive).expanduser()
    return bundles


def _key_engine(key: str) -> str:
    return key.split(":", 1)[0]


def _key_arch(key: str) -> Optional[str]:
    return key.split(":", 1)[1] if ":" in key else None


def legacy_dir_for(
    engine: str,
    args: argparse.Namespace,
    overrides: dict[str, Path],
    arch: Optional[str] = None,
) -> Path:
    if arch is not None:
        scoped_key = f"{engine}:{arch}"
        if scoped_key in overrides:
            return overrides[scoped_key]
    if engine in overrides:
        return overrides[engine]
    root = args.input_root if args.input_root is not None else Path(args.repo) / "build"
    return root / f"{engine}-bundle"


def _read_bundle_plugin_version(bundle_dir: Path, engine: str) -> str:
    """Read plugin_version from a legacy or schema-2 bundle manifest."""
    bundle_dir = Path(bundle_dir)
    last_error: Optional[str] = None
    for name in ("manifest.json", "plugin.json"):
        path = bundle_dir / name
        if not path.is_file():
            continue
        try:
            doc = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
            last_error = f"{path}: invalid JSON: {exc}"
            continue
        version = doc.get("plugin_version") if isinstance(doc, dict) else None
        if isinstance(version, str) and version:
            return version
        last_error = f"{path}: missing non-empty plugin_version"
    if last_error:
        fail(f"cannot resolve {engine} plugin version: {last_error}")
    fail(
        f"cannot resolve {engine} plugin version: {bundle_dir} has neither "
        "manifest.json nor plugin.json"
    )


def manifest_files_from_contents(contents: dict[str, bytes], legacy: dict[str, Any]) -> dict[str, dict[str, Any]]:
    legacy_files = legacy["files"]
    files: dict[str, dict[str, Any]] = {}
    for name in sorted(contents):
        entry = legacy_files[name]
        data = contents[name]
        files[name] = {
            "sha256": sha256_bytes(data),
            "size": len(data),
            "mode": entry["mode"],
        }
    return files


def verify_archive(
    archive_path: Path,
    *,
    expected_engine: str,
    signer: Optional[Ed25519Signer],
    require_signature: bool,
    manifest: Optional[dict[str, Any]] = None,
) -> tuple[dict[str, Any], bytes, str]:
    """Verify an archive, its manifest and optional signature.

    Returns (manifest, manifest_bytes, sha256).
    """
    raw = read_regular(archive_path, "bundle archive")
    digest = sha256_bytes(raw)
    data, modes = read_archive(archive_path)
    if MANIFEST_NAME not in data:
        fail(f"bundle {archive_path} is missing plugin.json")
    manifest_bytes = data[MANIFEST_NAME]
    try:
        parsed = json.loads(manifest_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"bundle {archive_path}: invalid plugin.json: {exc}")
    if parsed.get("engine") != expected_engine:
        fail(f"bundle {archive_path}: engine {parsed.get('engine')!r} != {expected_engine!r}")
    validate_manifest(parsed)
    if manifest is not None and parsed != manifest:
        fail(f"bundle {archive_path}: manifest differs from expected manifest")
    sig_present = SIGNATURE_NAME in data
    if require_signature and not sig_present:
        fail(f"bundle {archive_path} is missing {SIGNATURE_NAME}")
    if sig_present:
        sig, key_id = parse_signature_envelope(data[SIGNATURE_NAME])
        if signer is not None:
            if not verify_ed25519(MANIFEST_SIG_DOMAIN, manifest_bytes, sig, signer.public_key_b64):
                fail(f"bundle {archive_path}: manifest signature does not verify with the signing key")
            if key_id and key_id != signer.key_id:
                fail(f"bundle {archive_path}: signature key_id {key_id!r} != {signer.key_id!r}")
    from plugin_catalog_common import validate_published_files

    validate_published_files(parsed, data, modes)
    return parsed, manifest_bytes, digest


def build_legacy_engine(
    engine: str,
    bundle_dir: Path,
    *,
    revision: str,
    arch: str,
    signer: Optional[Ed25519Signer],
    staging_dir: Path,
    host_requirements_path: Optional[Path] = None,
) -> dict[str, Any]:
    legacy, contents = validate_legacy_bundle(bundle_dir, engine)
    validate_semver(str(legacy.get("plugin_version", "")), f"{engine} plugin_version")
    template = f"{engine}.example.toml"
    if template not in contents:
        fail(f"legacy {engine} bundle is missing {template}")
    if legacy["files"][template].get("mode") != "0644":
        fail(f"legacy {engine} bundle {template} must have mode 0644")
    if host_requirements_path is None:
        fail(f"{engine} bundle requires a host-requirements sidecar")
    host_requirements = load_host_requirements_sidecar(
        Path(host_requirements_path), engine=engine, arch=arch
    )
    files = manifest_files_from_contents(contents, legacy)
    manifest = manifest_metadata(
        engine,
        legacy["plugin_version"],
        revision,
        files,
        host_requirements=host_requirements,
    )
    validate_manifest(manifest)
    manifest_bytes = canonical_json(manifest)
    entries: list[tuple[str, bytes, int]] = []
    for name, data in contents.items():
        entries.append((name, data, int(legacy["files"][name]["mode"], 8)))
    entries.append((MANIFEST_NAME, manifest_bytes, 0o644))
    if signer is not None:
        signature = signer.sign(MANIFEST_SIG_DOMAIN, manifest_bytes)
        entries.append((SIGNATURE_NAME, signature, 0o644))
    version = manifest["plugin_version"]
    archive_name = f"{engine}-{version}-linux-{arch}.tar.gz"
    staged_archive = staging_dir / archive_name
    write_tar_gz(staged_archive, entries)
    digest = sha256_bytes(staged_archive.read_bytes())
    size = staged_archive.stat().st_size
    # Verify our own output before it can reach the index.
    verify_archive(
        staged_archive,
        expected_engine=engine,
        signer=signer,
        require_signature=signer is not None,
        manifest=manifest,
    )
    return {
        "engine": engine,
        "arch": arch,
        "version": version,
        "manifest": manifest,
        "archive_name": archive_name,
        "staged_path": staged_archive,
        "sha256": digest,
        "size": size,
        "catalog_tags": list(ENGINE_META[engine]["catalog_tags"]),
        "host_requirements": host_requirements,
    }


def run_wrapper_espeak(
    wrapper: Path,
    legacy_dir: Path,
    *,
    repo: Path,
    revision: str,
    arch: str,
    signer: Optional[Ed25519Signer],
    scratch_dir: Path,
    out_dir: Path,
) -> Path:
    if not wrapper.is_file():
        fail(f"espeak wrapper not found: {wrapper}")
    cmd = [
        sys.executable,
        str(wrapper),
        "--repo",
        str(repo),
        "--input-dir",
        str(legacy_dir),
        "--out-dir",
        str(out_dir),
        "--arch",
        arch,
        "--revision",
        revision,
        "--force",
    ]
    if signer is not None:
        cmd.extend(["--signing-key", str(signer.key_path), "--key-id", signer.key_id])
    else:
        cmd.append("--allow-unsigned")
    proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=False)
    if proc.returncode != 0:
        lines = (proc.stderr or proc.stdout or "").strip().splitlines()
        tail = " | ".join(lines[-3:]) if lines else "wrapper failed without output"
        fail(f"espeak wrapper failed (exit {proc.returncode}): {tail}")
    expected_glob = f"espeak-*-linux-{arch}.tar.gz"
    matches = sorted(out_dir.glob(expected_glob))
    if len(matches) != 1:
        fail(f"espeak wrapper produced {len(matches)} archives matching {expected_glob} in {out_dir}")
    return matches[0]


def import_espeak_engine(
    args: argparse.Namespace,
    *,
    arch: str,
    revision: Optional[str],
    signer: Optional[Ed25519Signer],
    staging_dir: Path,
    host_requirements_path: Optional[Path] = None,
    source_archive: Optional[Path] = None,
    resolve_revision: Optional[Callable[[str, str], str]] = None,
) -> dict[str, Any]:
    def resolve(version: str) -> str:
        if resolve_revision is not None:
            return resolve_revision("espeak", version)
        if revision is None:
            fail("espeak revision resolution is unavailable")
        return revision

    expected_revision: Optional[str] = None
    if source_archive is None:
        legacy_values = _espeak_bundle_values(args)
        if legacy_values:
            if len(legacy_values) != 1:
                fail("import_espeak_engine accepts one explicit source archive at a time")
            legacy_value = legacy_values[0]
            if "=" in legacy_value:
                fail("scoped --espeak-bundle entries must be resolved by the caller")
            source_archive = Path(legacy_value).expanduser().resolve()
    if source_archive is not None:
        source_archive = Path(source_archive).expanduser().resolve()
        if not source_archive.is_file():
            fail(f"--espeak-bundle not found: {source_archive}")
    else:
        wrapper = args.espeak_wrapper or (Path(args.repo) / "scripts" / "build_espeak_plugin_bundle.py")
        legacy_dir = Path(args.espeak_legacy_dir).resolve()
        expected_revision = resolve(_read_bundle_plugin_version(legacy_dir, "espeak"))
        wrapper_out = staging_dir / "espeak-wrapper-out"
        wrapper_out.mkdir(parents=True, exist_ok=True)
        source_archive = run_wrapper_espeak(
            Path(wrapper).resolve(),
            legacy_dir,
            repo=Path(args.repo).resolve(),
            revision=expected_revision,
            arch=arch,
            signer=signer,
            scratch_dir=staging_dir,
            out_dir=wrapper_out,
        )
    manifest, manifest_bytes, digest = verify_archive(
        source_archive,
        expected_engine="espeak",
        signer=signer,
        require_signature=False,
    )
    if manifest.get("schema_version") != 2:
        fail(
            f"espeak bundle {source_archive} must use a schema-2 manifest with "
            "runtime_config and assets (rebuild with scripts/build_espeak_plugin_bundle.py)"
        )
    version = manifest["plugin_version"]
    validate_semver(str(version), "espeak plugin_version")
    if expected_revision is None:
        expected_revision = resolve(str(version))
    source = manifest.get("source")
    stamped_revision = source.get("revision") if isinstance(source, dict) else None
    if stamped_revision != expected_revision:
        fail(
            f"espeak bundle {source_archive}: plugin.json source.revision "
            f"{stamped_revision!r} != resolved revision {expected_revision!r} "
            f"for espeak@{version}"
        )
    expected_name = f"espeak-{version}-linux-{arch}.tar.gz"
    if source_archive.name != expected_name:
        fail(f"espeak bundle filename {source_archive.name!r} does not match expected {expected_name!r}")
    sidecar_path = _find_host_requirements_sidecar(
        "espeak",
        [
            source_archive.parent / "espeak.host-requirements.json",
        ],
        host_requirements_path,
    )
    host_requirements = load_host_requirements_sidecar(
        sidecar_path, engine="espeak", arch=arch
    )
    staged_archive = staging_dir / expected_name
    data, modes = read_archive(source_archive)
    if signer is not None and SIGNATURE_NAME not in data:
        # The prebuilt wrapper archive may be unsigned.  Sign its exact
        # plugin.json bytes and rebuild a deterministic archive with the
        # sidecar inside; never modify the source archive in place.
        signature = signer.sign(MANIFEST_SIG_DOMAIN, manifest_bytes)
        entries = [(name, data[name], modes[name]) for name in data]
        entries.append((SIGNATURE_NAME, signature, 0o644))
        write_tar_gz(staged_archive, entries)
    else:
        shutil.copyfile(source_archive, staged_archive)
    os.chmod(staged_archive, 0o644)
    # Verify the staged copy as well (it is what the URL will serve).
    verify_archive(
        staged_archive,
        expected_engine="espeak",
        signer=signer,
        require_signature=signer is not None,
        manifest=manifest,
    )
    digest = sha256_bytes(staged_archive.read_bytes())
    return {
        "engine": "espeak",
        "arch": arch,
        "version": version,
        "manifest": manifest,
        "archive_name": expected_name,
        "staged_path": staged_archive,
        "sha256": digest,
        "size": staged_archive.stat().st_size,
        "catalog_tags": ["espeak", "classic"],
        "host_requirements": host_requirements,
    }


def _manifest_compatibility_identity(manifest: dict[str, Any]) -> str:
    """Return a stable identity for cross-arch catalog metadata.

    ``files`` hashes and modes legitimately differ between amd64 and arm64
    bundles; every other manifest field must agree because a catalog version
    carries one shared metadata record for all architecture assets.
    """
    without_files = {key: value for key, value in manifest.items() if key != "files"}
    return canonical_json(without_files).decode("utf-8")


_DATA_SPEC_IDENTITY_FIELDS = (
    "id",
    "asset_version",
    "archive_name",
    "sha256",
    "size",
    "license",
    "license_url",
    "license_class",
    "display_name",
    "description",
)


def _data_spec_identity(spec: dict[str, Any]) -> tuple[tuple[str, str], ...]:
    return tuple(
        (field, canonical_json(spec.get(field)).decode("utf-8"))
        for field in _DATA_SPEC_IDENTITY_FIELDS
    )


def load_base_catalog(index_path: Path) -> tuple[dict[str, Any], bytes]:
    """Load and validate a published schema-2 catalog index for base merging."""
    raw = read_regular(index_path, "base catalog index")
    try:
        catalog = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"base catalog index is not valid JSON: {exc}")
    if not isinstance(catalog, dict) or catalog.get("schema_version") != 2:
        fail("base catalog index must be schema_version 2")
    if canonical_json(catalog) != raw:
        fail("base catalog index is not canonical JSON")
    validate_catalog(catalog)
    plugins = catalog.get("plugins")
    if not isinstance(plugins, dict):
        fail("base catalog index has no plugins mapping")
    return catalog, raw


def _base_asset_references(catalog: dict[str, Any]) -> dict[str, str]:
    """Return archive name -> sha256 for every asset referenced by the index."""
    refs: dict[str, str] = {}
    plugins = catalog.get("plugins") or {}

    def add(name: str, sha: Any, where: str) -> None:
        if not isinstance(name, str) or not name or "/" in name or name in {".", ".."}:
            fail(f"{where}: invalid referenced asset name {name!r}")
        if not isinstance(sha, str) or len(sha) != 64 or any(
            ch not in "0123456789abcdef" for ch in sha
        ):
            fail(f"{where}: invalid referenced asset sha256 for {name!r}")
        existing = refs.get(name)
        if existing is not None and existing != sha:
            fail(f"{where}: conflicting referenced asset digest for {name!r}")
        refs[name] = sha

    def from_url(url: Any, where: str) -> str:
        if not isinstance(url, str) or not url or "/" not in url:
            fail(f"{where}: invalid asset URL {url!r}")
        return url.rsplit("/", 1)[1]

    for engine, plugin in sorted(plugins.items()):
        if not isinstance(plugin, dict):
            fail(f"base catalog plugin {engine!r} is not an object")
        for version, vdoc in sorted((plugin.get("versions") or {}).items()):
            if not isinstance(vdoc, dict):
                continue
            for asset in vdoc.get("assets") or []:
                if not isinstance(asset, dict):
                    continue
                if asset.get("variant") != "bundled":
                    continue
                name = from_url(asset.get("url"), f"base {engine}@{version}")
                add(name, asset.get("sha256"), f"base {engine}@{version}")
        for desc in plugin.get("assets") or []:
            if not isinstance(desc, dict):
                continue
            for art in desc.get("artifacts") or []:
                if not isinstance(art, dict):
                    continue
                if art.get("variant") != "data":
                    continue
                name = from_url(art.get("url"), f"base {engine} asset {desc.get('id')}")
                add(name, art.get("sha256"), f"base {engine} asset {desc.get('id')}")
    return refs


def _checksums_with_sidecars(refs: dict[str, str]) -> dict[str, str]:
    entries = dict(refs)
    for name, digest in refs.items():
        sidecar = name + ".sha256"
        if sidecar in entries:
            fail(f"referenced asset name collides with sidecar path: {sidecar}")
        entries[sidecar] = sha256_bytes(f"{digest}  {name}\n".encode("ascii"))
    return entries


def _base_descriptor_specs(
    engine: str, plugin: dict[str, Any], url_base: str
) -> dict[str, dict[str, Any]]:
    """Reconstruct data artifact specs from base catalog descriptors.

    Used when a native-only rebuild or metadata refresh keeps previously
    published data assets: the archive names, digests and sizes are taken from
    the verified base index and checked against the current metadata templates.
    """
    descriptors = plugin.get("assets") or []
    templates = {template["id"]: template for template in asset_templates(engine)}
    specs: dict[str, dict[str, Any]] = {}
    base = metadata.data_url_base(engine, url_base).rstrip("/")
    for desc in descriptors:
        if not isinstance(desc, dict):
            fail(f"base {engine} asset descriptor is not an object")
        asset_id = desc.get("id")
        template = templates.get(asset_id) if isinstance(asset_id, str) else None
        if template is None:
            fail(f"base {engine} asset descriptor has unknown id {asset_id!r}")
        if desc.get("asset_version") != template.get("asset_version"):
            fail(
                f"base {engine} asset {asset_id!r} version {desc.get('asset_version')!r} "
                f"!= metadata template version {template.get('asset_version')!r}; "
                "build the data target instead of refreshing metadata"
            )
        artifacts = desc.get("artifacts") or []
        data_artifacts = [a for a in artifacts if isinstance(a, dict) and a.get("variant") == "data"]
        if len(data_artifacts) != 1:
            fail(f"base {engine} asset {asset_id!r} must have exactly one data artifact")
        art = data_artifacts[0]
        archive_name = data_archive_name(asset_id, template["asset_version"])
        if art.get("url") != f"{base}/{archive_name}":
            fail(
                f"base {engine} asset {asset_id!r} URL {art.get('url')!r} "
                f"!= expected {base}/{archive_name}; build the data target instead"
            )
        sha = art.get("sha256")
        size = art.get("size")
        if not isinstance(sha, str) or len(sha) != 64:
            fail(f"base {engine} asset {asset_id!r} has invalid sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            fail(f"base {engine} asset {asset_id!r} has invalid size")
        specs[asset_id] = {
            "id": asset_id,
            "asset_version": template["asset_version"],
            "archive_name": archive_name,
            "sha256": sha,
            "size": size,
        }
        if engine in metadata.EXTERNAL_DATA_URL_BASES:
            specs[asset_id]["external"] = True
            specs[asset_id]["url"] = art.get("url")
    missing = sorted(set(templates) - set(specs))
    extra = sorted(set(specs) - set(templates))
    if missing or extra:
        fail(
            f"base {engine} data descriptors do not match metadata templates: "
            f"missing={missing} extra={extra}"
        )
    return specs


def build_catalog_doc(
    results: list[dict[str, Any]],
    *,
    arch: Optional[str],
    url_base: str,
    signer: Optional[Ed25519Signer],
    generated_at: Optional[str],
    base_plugins: Optional[dict[str, Any]] = None,
    data_only_engines: Optional[dict[str, Optional[dict[str, Any]]]] = None,
) -> dict[str, Any]:
    # Normalize every result to its target architecture and the bundled asset
    # descriptor it contributes.  ``arch`` is kept for single-architecture
    # callers; multi-arch builds pass ``arch=None`` and rely on result["arch"].
    entries: list[tuple[dict[str, Any], str, dict[str, Any]]] = []
    for result in results:
        engine = result["engine"]
        version = result["version"]
        manifest = result["manifest"]
        filename = result["archive_name"]
        result_arch = result.get("arch")
        if arch is not None:
            target_arch = arch
            if result_arch is not None and result_arch != target_arch:
                fail(
                    f"{engine}@{version} catalog result arch {result_arch!r} != "
                    f"requested arch {target_arch!r}"
                )
        else:
            if not isinstance(result_arch, str) or not result_arch:
                fail(f"{engine}@{version} catalog result is missing its target arch")
            target_arch = result_arch
        try:
            canonical_arch = detect_arch(target_arch)
        except CatalogError:
            fail(f"{engine}@{version} catalog result has unsupported arch {target_arch!r}")
        if canonical_arch != target_arch:
            fail(
                f"{engine}@{version} catalog result arch {target_arch!r} must be "
                f"canonical {canonical_arch!r}"
            )
        if not isinstance(manifest, dict) or manifest.get("engine") != engine:
            fail(f"{engine} catalog result manifest engine mismatch")
        if manifest.get("plugin_version") != version:
            fail(
                f"{engine} catalog result version {version!r} != manifest "
                f"plugin_version {manifest.get('plugin_version')!r}"
            )
        expected_filename = f"{engine}-{version}-linux-{target_arch}.tar.gz"
        if filename != expected_filename:
            fail(
                f"{engine} catalog bundle filename {filename!r} != expected "
                f"{expected_filename!r}"
            )
        host_requirements = result.get("host_requirements")
        if not isinstance(host_requirements, dict):
            fail(
                f"{engine}@{version} bundle asset requires host_requirements "
                "from a verified ELF audit sidecar"
            )
        validate_host_requirements(
            host_requirements, f"{engine}@{version} bundle host_requirements"
        )
        if (
            host_requirements.get("os") != "linux"
            or host_requirements.get("arch") != target_arch
        ):
            fail(
                f"{engine}@{version} host_requirements os/arch "
                f"{host_requirements.get('os')}/{host_requirements.get('arch')} "
                f"!= linux/{target_arch}"
            )
        asset = {
            "variant": "bundled",
            "os": "linux",
            "arch": target_arch,
            "url": url_base.rstrip("/") + "/" + filename,
            "sha256": result["sha256"],
            "size": result["size"],
            "format": "tar.gz",
            "host_requirements": json.loads(json.dumps(host_requirements)),
        }
        entries.append((result, target_arch, asset))

    by_engine: dict[str, list[tuple[dict[str, Any], str, dict[str, Any]]]] = {}
    for entry in entries:
        by_engine.setdefault(entry[0]["engine"], []).append(entry)

    plugins: dict[str, Any] = {}
    base_plugins = base_plugins or {}
    for engine in sorted(by_engine):
        engine_entries = by_engine[engine]
        merged_data: dict[str, dict[str, Any]] = {}
        by_version: dict[str, list[tuple[dict[str, Any], str, dict[str, Any]]]] = {}
        for result, target_arch, asset in engine_entries:
            version = result["version"]
            by_version.setdefault(version, []).append((result, target_arch, asset))
            data_specs = result.get("data_artifacts")
            if data_specs is None:
                continue
            if not isinstance(data_specs, dict):
                fail(f"{engine}@{version} data_artifacts must be a mapping")
            for asset_id in sorted(data_specs):
                spec = data_specs[asset_id]
                if not isinstance(spec, dict):
                    fail(f"{engine}@{version} data artifact {asset_id!r} spec must be an object")
                if asset_id in merged_data:
                    if _data_spec_identity(merged_data[asset_id]) != _data_spec_identity(spec):
                        fail(
                            f"{engine}@{version} has conflicting data artifact specs "
                            f"for {asset_id!r} across architectures"
                        )
                else:
                    merged_data[asset_id] = spec
        base_plugin = base_plugins.get(engine)
        if not merged_data and isinstance(base_plugin, dict):
            # Native-only rebuild: reuse the verified archive digests/sizes from
            # the base descriptors while materializing the current metadata
            # templates, so descriptor metadata refreshes (source URL, recipe,
            # display fields) are not lost when the native bundle is rebuilt in
            # the same transaction.
            merged_data = _base_descriptor_specs(engine, base_plugin, url_base)
        plugin = catalog_plugin(
            engine,
            signer.public_key_b64 if signer is not None else "",
            url_base=url_base,
            artifact_specs=merged_data if merged_data else None,
        )
        versions: dict[str, Any] = {}
        baseline_manifest: Optional[dict[str, Any]] = None
        for version in sorted(by_version):
            items = sorted(by_version[version], key=lambda item: item[1])
            assets: list[dict[str, Any]] = []
            seen_asset_keys: set[tuple[str, str, str]] = set()
            version_manifest: Optional[dict[str, Any]] = None
            version_identity: Optional[str] = None
            for result, target_arch, asset in items:
                manifest = result["manifest"]
                asset_key = (asset["variant"], asset["os"], asset["arch"])
                if asset_key in seen_asset_keys:
                    fail(
                        f"{engine}@{version} duplicates catalog asset "
                        f"{asset_key[0]}/{asset_key[1]}/{asset_key[2]}"
                    )
                seen_asset_keys.add(asset_key)
                identity = _manifest_compatibility_identity(manifest)
                if version_identity is None:
                    version_identity = identity
                    version_manifest = manifest
                elif identity != version_identity:
                    fail(
                        f"{engine}@{version} manifest metadata differs across "
                        f"architectures ({target_arch})"
                    )
                assets.append(asset)
            assert version_manifest is not None
            if baseline_manifest is None:
                baseline_manifest = version_manifest
            versions[version] = catalog_version(
                engine, version, version_manifest, assets=assets
            )
            if isinstance(base_plugin, dict):
                base_versions = base_plugin.get("versions") or {}
                base_version = base_versions.get(version)
                if isinstance(base_version, dict):
                    base_by_arch = {
                        a.get("arch"): a
                        for a in base_version.get("assets") or []
                        if isinstance(a, dict) and a.get("variant") == "bundled"
                    }
                    for asset in assets:
                        base_asset = base_by_arch.get(asset["arch"])
                        if base_asset is None:
                            fail(
                                f"{engine}@{version} adds arch {asset['arch']} already "
                                "published under the same version; bump pluginVersion"
                            )
                        if (
                            base_asset.get("sha256") != asset["sha256"]
                            or base_asset.get("size") != asset["size"]
                        ):
                            fail(
                                f"{engine}@{version} ({asset['arch']}) built bytes differ "
                                "from the published same-version asset; bump "
                                "pluginVersion and pin instead of reusing a version"
                            )
        if isinstance(base_plugin, dict):
            base_versions = base_plugin.get("versions") or {}
            # Preserve unchanged architecture assets inside a partially
            # rebuilt version (for example an amd64-only dispatch).  Older
            # versions of a rebuilt engine are replaced exactly as in a full
            # from-scratch build.
            for base_version_name, base_version_doc in sorted(base_versions.items()):
                if not isinstance(base_version_doc, dict):
                    continue
                if base_version_name not in versions:
                    continue
                rebuilt = versions[base_version_name]
                existing_assets = rebuilt.get("assets")
                if not isinstance(existing_assets, list):
                    continue
                seen_keys = {
                    (asset.get("variant"), asset.get("os"), asset.get("arch"))
                    for asset in existing_assets
                    if isinstance(asset, dict)
                }
                for base_asset in base_version_doc.get("assets") or []:
                    if not isinstance(base_asset, dict):
                        continue
                    key = (
                        base_asset.get("variant"),
                        base_asset.get("os"),
                        base_asset.get("arch"),
                    )
                    if key in seen_keys:
                        continue
                    existing_assets.append(json.loads(json.dumps(base_asset)))
                    seen_keys.add(key)
                existing_assets.sort(
                    key=lambda asset: (
                        str(asset.get("variant", "")),
                        str(asset.get("os", "")),
                        str(asset.get("arch", "")),
                    )
                    if isinstance(asset, dict)
                    else ("", "", "")
                )
        plugin["versions"] = versions
        # Verify the materialized data descriptors still match the staged
        # archives (URL base, archive name, SHA-256 and size).
        specs = merged_data
        base = metadata.data_url_base(engine, url_base).rstrip("/")
        for desc in plugin["assets"]:
            artifacts = desc.get("artifacts") or []
            data_artifacts = [a for a in artifacts if a.get("variant") == "data"]
            if not data_artifacts:
                continue
            if len(data_artifacts) != 1:
                fail(f"{engine} asset {desc['id']!r} must have exactly one data artifact")
            art = data_artifacts[0]
            expected_archive = data_archive_name(desc["id"], desc["asset_version"])
            expected_url = f"{base}/{expected_archive}"
            if art.get("url") != expected_url:
                fail(
                    f"{engine} asset {desc['id']!r} data URL {art.get('url')!r} "
                    f"!= expected {expected_url!r}"
                )
            spec = specs.get(desc["id"])
            if not isinstance(spec, dict):
                fail(f"{engine} asset {desc['id']!r} has no staged data artifact spec")
            if art.get("sha256") != spec.get("sha256") or art.get("size") != spec.get("size"):
                fail(
                    f"{engine} asset {desc['id']!r} descriptor sha256/size mismatch "
                    "against staged data artifact"
                )
            if spec.get("external"):
                if not str(art.get("url", "")).startswith(
                    metadata.data_url_base(engine, url_base).rstrip("/") + "/"
                ):
                    fail(
                        f"{engine} asset {desc['id']!r} external URL {art.get('url')!r} "
                        "does not use the external data base"
                    )
            elif "staged_path" in spec:
                if spec.get("archive_name") not in (None, expected_archive):
                    fail(
                        f"{engine} asset {desc['id']!r} archive name "
                        f"{spec.get('archive_name')!r} != {expected_archive!r}"
                    )
                verify_staged_data_artifact(spec, f"{engine} asset {desc['id']!r}")
        if signer is None and "publisher_key" in plugin:
            del plugin["publisher_key"]
        if baseline_manifest is not None:
            validate_plugin_assets_against_manifest(plugin["assets"], baseline_manifest, engine)
        plugins[engine] = plugin

    for engine, data_specs in sorted((data_only_engines or {}).items()):
        if engine in plugins:
            fail(f"engine {engine} was selected both for a native build and a data-only refresh")
        base_plugin = base_plugins.get(engine)
        if not isinstance(base_plugin, dict):
            fail(f"data-only engine {engine} requires a matching base catalog plugin entry")
        if data_specs is not None:
            if not isinstance(data_specs, dict):
                fail(f"data-only engine {engine} specs must be a mapping")
            if signer is None and data_specs:
                pass
            plugin = catalog_plugin(
                engine,
                signer.public_key_b64 if signer is not None else "",
                url_base=url_base,
                artifact_specs=data_specs if data_specs else None,
            )
        else:
            specs = _base_descriptor_specs(engine, base_plugin, url_base)
            plugin = catalog_plugin(
                engine,
                signer.public_key_b64 if signer is not None else "",
                url_base=url_base,
                artifact_specs=specs,
            )
        plugin["versions"] = json.loads(json.dumps(base_plugin.get("versions") or {}))
        # A data-only refresh keeps the previously published engine archive,
        # whose manifest signature was made by the base catalog key.  Preserve
        # that plugin publisher key even when the new index is signed by a
        # different key (for example the ephemeral smoke catalog key).
        base_publisher_key = base_plugin.get("publisher_key")
        if isinstance(base_publisher_key, str) and base_publisher_key:
            plugin["publisher_key"] = base_publisher_key
        if signer is None and "publisher_key" in plugin:
            del plugin["publisher_key"]
        plugins[engine] = plugin

    for engine, base_plugin in sorted(base_plugins.items()):
        if engine not in plugins:
            # Untouched engines are copied verbatim from the verified base index.
            plugins[engine] = json.loads(json.dumps(base_plugin))

    catalog: dict[str, Any] = {
        "schema_version": 2,
        "asset_contract_version": 1,
        "requires_manifest_schema": 2,
    }
    if generated_at:
        catalog["generated_at"] = generated_at
    catalog["plugins"] = plugins
    return catalog


def write_sidecar(path: Path, archive_name: str, digest: str) -> None:
    write_file_checked(path, f"{digest}  {archive_name}\n".encode("ascii"))


def _rehash_file(path: Path) -> tuple[str, int]:
    """Read a staged file back from disk and return (sha256, size)."""
    hasher = hashlib.sha256()
    size = 0
    with path.open("rb") as handle:
        while True:
            chunk = handle.read(1024 * 1024)
            if not chunk:
                break
            hasher.update(chunk)
            size += len(chunk)
    return hasher.hexdigest(), size


def _copy_to_temp_file(source: Path, temp_path: Path, mode: int) -> tuple[str, int]:
    """Copy source bytes into temp_path, fsync it and return (sha256, size)."""
    hasher = hashlib.sha256()
    size = 0
    with source.open("rb") as src, temp_path.open("wb") as dst:
        while True:
            chunk = src.read(1024 * 1024)
            if not chunk:
                break
            hasher.update(chunk)
            size += len(chunk)
            dst.write(chunk)
        dst.flush()
        os.fsync(dst.fileno())
    os.chmod(temp_path, mode)
    return hasher.hexdigest(), size


def _stage_bytes(
    out_dir: Path,
    dest_name: str,
    data: bytes,
    *,
    mode: int = 0o644,
) -> Path:
    fd, raw_temp = tempfile.mkstemp(prefix=f".{dest_name}.", suffix=".tmp", dir=out_dir)
    temp_path = Path(raw_temp)
    try:
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(temp_path, mode)
        expected_sha = sha256_bytes(data)
        actual_sha, actual_size = _rehash_file(temp_path)
        if actual_sha != expected_sha or actual_size != len(data):
            fail(
                f"staged bytes for {dest_name} changed during write: "
                f"{actual_sha}/{actual_size} != {expected_sha}/{len(data)}"
            )
        return temp_path
    except BaseException:
        try:
            temp_path.unlink()
        except OSError:
            pass
        raise


def _stage_copy(
    out_dir: Path,
    dest_name: str,
    source: Path,
    expected_sha256: str,
    expected_size: int,
    *,
    mode: int = 0o644,
) -> Path:
    fd, raw_temp = tempfile.mkstemp(prefix=f".{dest_name}.", suffix=".tmp", dir=out_dir)
    os.close(fd)
    temp_path = Path(raw_temp)
    try:
        copied_sha, copied_size = _copy_to_temp_file(source, temp_path, mode)
        # Re-read the staged copy from disk to close any TOCTOU window between
        # the source read and rename into the output directory.
        actual_sha, actual_size = _rehash_file(temp_path)
        if (
            copied_sha != expected_sha256
            or copied_size != expected_size
            or actual_sha != expected_sha256
            or actual_size != expected_size
        ):
            fail(
                f"staged copy for {dest_name} mismatch: copied "
                f"{copied_sha}/{copied_size}, rehashed {actual_sha}/{actual_size}, "
                f"expected {expected_sha256}/{expected_size}"
            )
        return temp_path
    except BaseException:
        try:
            temp_path.unlink()
        except OSError:
            pass
        raise


def _fsync_directory(path: Path) -> None:
    try:
        fd = os.open(path, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
    except OSError:
        return
    try:
        os.fsync(fd)
    except OSError:
        pass
    finally:
        os.close(fd)


def _format_sha256sums(entries: dict[str, str]) -> bytes:
    """Render deterministic sha256sum output for ``entries`` (name -> digest)."""
    lines: list[str] = []
    for name in sorted(entries, key=lambda item: item.encode("utf-8")):
        digest = entries[name]
        if (
            not isinstance(name, str)
            or not name
            or "/" in name
            or name in {".", ".."}
            or name == SHA256SUMS_FILENAME
            or not name.isascii()
            or any(ch.isspace() for ch in name)
        ):
            fail(f"invalid checksum entry name {name!r}")
        if (
            not isinstance(digest, str)
            or len(digest) != 64
            or any(ch not in "0123456789abcdef" for ch in digest)
        ):
            fail(f"invalid checksum digest for {name!r}")
        lines.append(f"{digest}  {name}\n")
    return "".join(lines).encode("ascii")


def _parse_sha256sums(text: str, *, context: str) -> dict[str, str]:
    recorded: dict[str, str] = {}
    for lineno, line in enumerate(text.splitlines(), 1):
        parts = line.split("  ", 1)
        if len(parts) != 2:
            fail(f"{context} line {lineno} has invalid format")
        digest, name = parts
        if (
            len(digest) != 64
            or any(ch not in "0123456789abcdef" for ch in digest)
            or not name
            or "/" in name
            or name in {".", ".."}
            or not name.isascii()
            or any(ch.isspace() for ch in name)
        ):
            fail(f"{context} line {lineno} has invalid format")
        if name in recorded:
            fail(f"{context} lists {name!r} more than once")
        if name == SHA256SUMS_FILENAME:
            fail(f"{context} must not list itself")
        recorded[name] = digest
    return recorded


def _verify_sha256sums_coverage(
    recorded: dict[str, str],
    expected_digests: dict[str, str],
    *,
    context: str,
) -> None:
    missing = sorted(set(expected_digests) - set(recorded))
    extra = sorted(set(recorded) - set(expected_digests))
    if missing or extra:
        fail(
            f"{context} coverage mismatch: "
            f"missing={missing} extra={extra}"
        )
    for name in sorted(recorded):
        if recorded[name] != expected_digests[name]:
            fail(f"{context} digest mismatch for {name!r}")


def write_outputs(
    *,
    out_dir: Path,
    results: list[dict[str, Any]],
    index_bytes: bytes,
    index_sig: Optional[bytes],
    force: bool,
    generate_checksums: bool = True,
    extra_data_specs: Optional[list[dict[str, Any]]] = None,
    reused_checksums: Optional[dict[str, str]] = None,
    required_checksum_names: Optional[set[str]] = None,
) -> tuple[list[Path], list[Path]]:
    out_dir = out_dir.resolve()
    # Signed catalog outputs include SHA256SUMS covering every produced file.
    # Unsigned local dry runs never create it (matching the published
    # contract), and the workflow's pre-publish staging step opts out because
    # it computes the same checksums itself before the final signed publish.
    write_sums = index_sig is not None and generate_checksums
    # Each plan is one destination file.  ``action`` is "write" (new or
    # replaceable), "keep" (immutable byte-identical file) or "remove" (stale
    # signature when signing is disabled).
    plans: list[dict[str, Any]] = []
    data_plans: list[dict[str, Any]] = []

    def add_plan(
        dest: Path,
        *,
        kind: str,
        source: Optional[Path] = None,
        data: Optional[bytes] = None,
        expected_sha256: Optional[str] = None,
        expected_size: Optional[int] = None,
        action: str = "write",
    ) -> None:
        plans.append(
            {
                "dest": dest,
                "kind": kind,
                "source": source,
                "data": data,
                "expected_sha256": expected_sha256,
                "expected_size": expected_size,
                "action": action,
                "existed": dest.exists() or dest.is_symlink(),
            }
        )

    def add_data_spec(asset_id: str, spec: dict[str, Any]) -> None:
        data_name = spec.get("archive_name") or data_archive_name(
            asset_id, spec.get("asset_version", "1.0.0")
        )
        if spec.get("external"):
            # External data assets are verified and hashed from the pinned
            # release; they are never written into the local output directory.
            return
        staged_path = spec.get("staged_path")
        if not isinstance(staged_path, Path):
            fail(f"data artifact {asset_id!r} is missing staged_path")
        dest = out_dir / data_name
        existing = next((p for p in data_plans if p["dest"] == dest), None)
        if existing is not None:
            if _data_spec_identity(existing["spec"]) != _data_spec_identity(spec):
                fail(
                    f"conflicting data artifact specs for {asset_id!r} "
                    f"at output path {dest}"
                )
            return
        data_plans.append(
            {
                "dest": dest,
                "kind": "data",
                "source": staged_path,
                "expected_sha256": spec.get("sha256"),
                "expected_size": spec.get("size"),
                "spec": spec,
                "asset_id": asset_id,
                "existed": dest.exists() or dest.is_symlink(),
            }
        )

    for result in results:
        archive_name = result["archive_name"]
        staged = result.get("staged_path")
        if not isinstance(staged, Path):
            fail(f"bundle {archive_name!r} is missing staged_path")
        expected_sha = result.get("sha256")
        expected_size = result.get("size")
        if not isinstance(expected_sha, str) or not isinstance(expected_size, int):
            fail(f"bundle {archive_name!r} is missing sha256/size")
        add_plan(
            out_dir / archive_name,
            kind="archive",
            source=staged,
            expected_sha256=expected_sha,
            expected_size=expected_size,
        )
        sidecar_bytes = f"{expected_sha}  {archive_name}\n".encode("ascii")
        add_plan(
            out_dir / (archive_name + ".sha256"),
            kind="sidecar",
            data=sidecar_bytes,
            expected_sha256=sha256_bytes(sidecar_bytes),
            expected_size=len(sidecar_bytes),
        )
        for asset_id in sorted(result.get("data_artifacts") or {}):
            add_data_spec(asset_id, result["data_artifacts"][asset_id])

    for spec in extra_data_specs or []:
        if not isinstance(spec, dict) or not isinstance(spec.get("id"), str):
            fail("extra data artifact spec must be an object with a string id")
        add_data_spec(spec["id"], spec)

    index_path = out_dir / INDEX_FILENAME
    sig_path = out_dir / INDEX_SIG_FILENAME
    checksum_path = out_dir / SHA256SUMS_FILENAME
    planned_paths = [plan["dest"] for plan in plans] + [index_path, sig_path]
    if write_sums:
        planned_paths.append(checksum_path)
    if not force:
        existing = [p for p in planned_paths if p.exists() or p.is_symlink()]
        if existing:
            fail(
                "refusing to overwrite existing outputs without --force: "
                + ", ".join(str(p) for p in existing[:4])
                + (" ..." if len(existing) > 4 else "")
            )
    for dest in planned_paths:
        if dest.is_symlink():
            fail(f"refusing to write through symlink output path: {dest}")

    add_plan(
        index_path,
        kind="index",
        data=index_bytes,
        expected_sha256=sha256_bytes(index_bytes),
        expected_size=len(index_bytes),
    )
    if index_sig is not None:
        add_plan(
            sig_path,
            kind="signature",
            data=index_sig,
            expected_sha256=sha256_bytes(index_sig),
            expected_size=len(index_sig),
        )
    elif sig_path.exists():
        plans.append(
            {
                "dest": sig_path,
                "kind": "stale-signature",
                "source": None,
                "data": None,
                "expected_sha256": None,
                "expected_size": None,
                "action": "remove",
                "existed": True,
            }
        )
    if not write_sums and (checksum_path.exists() or checksum_path.is_symlink()):
        plans.append(
            {
                "dest": checksum_path,
                "kind": "stale-checksums",
                "source": None,
                "data": None,
                "expected_sha256": None,
                "expected_size": None,
                "action": "remove",
                "existed": True,
            }
        )

    # Data archives are immutable: reject any digest/size mismatch even with
    # --force, and skip byte-identical files for idempotent rebuilds.
    data_actions: list[dict[str, Any]] = []
    seen_paths: set[Path] = set()
    for plan in plans:
        if plan["dest"] in seen_paths:
            fail(f"duplicate catalog output path {plan['dest']}")
        seen_paths.add(plan["dest"])
    for plan in data_plans:
        dest = plan["dest"]
        if dest in seen_paths:
            fail(f"duplicate data artifact output path {dest}")
        seen_paths.add(dest)
        spec = plan["spec"]
        verify_staged_data_artifact(spec, f"data asset {spec.get('id')!r}")
        digest = spec["sha256"]
        size = spec["size"]
        action = "write"
        if dest.exists() or dest.is_symlink():
            if dest.is_symlink() or not dest.is_file():
                fail(f"immutable data asset path is not a regular file: {dest}")
            existing_digest, existing_size = sha256_file(
                dest, f"existing data asset {dest.name}"
            )
            if existing_digest != digest or existing_size != size:
                fail(
                    f"refusing to overwrite immutable data asset {dest}: existing "
                    f"{existing_digest}/{existing_size} != expected {digest}/{size}"
                )
            action = "keep"
        data_actions.append({**plan, "action": action})
        sidecar_path = dest.with_name(dest.name + ".sha256")
        if sidecar_path in seen_paths:
            fail(f"duplicate data artifact sidecar output path {sidecar_path}")
        seen_paths.add(sidecar_path)
        expected_sidecar = f"{digest}  {dest.name}\n".encode("ascii")
        sidecar_action = "write"
        if sidecar_path.exists() or sidecar_path.is_symlink():
            if sidecar_path.is_symlink() or not sidecar_path.is_file():
                fail(
                    f"immutable data asset sidecar is not a regular file: {sidecar_path}"
                )
            try:
                existing_sidecar = sidecar_path.read_bytes()
            except OSError as exc:
                fail(f"cannot read existing data sidecar {sidecar_path}: {exc}")
            if existing_sidecar != expected_sidecar:
                fail(
                    f"refusing to overwrite immutable data asset sidecar {sidecar_path} "
                    "with different content"
                )
            sidecar_action = "keep"
        data_actions.append(
            {
                "dest": sidecar_path,
                "kind": "data-sidecar",
                "source": None,
                "data": expected_sidecar,
                "expected_sha256": sha256_bytes(expected_sidecar),
                "expected_size": len(expected_sidecar),
                "action": sidecar_action,
                "existed": sidecar_path.exists() or sidecar_path.is_symlink(),
            }
        )

    if write_sums:
        if checksum_path in seen_paths:
            fail(f"duplicate catalog checksum output path {checksum_path}")
        seen_paths.add(checksum_path)
        checksum_entries: dict[str, str] = {}
        for name, digest in sorted((reused_checksums or {}).items()):
            if not isinstance(name, str) or not isinstance(digest, str):
                fail(f"invalid reused checksum entry {name!r}")
            checksum_entries[name] = digest
        local_entries: dict[str, str] = {}
        for plan in plans:
            if plan["action"] == "remove":
                continue
            digest = plan.get("expected_sha256")
            if not isinstance(digest, str):
                fail(f"missing digest for catalog output {plan['dest'].name!r}")
            local_entries[plan["dest"].name] = digest
        for plan in data_actions:
            digest = plan.get("expected_sha256")
            if not isinstance(digest, str):
                fail(f"missing digest for catalog output {plan['dest'].name!r}")
            local_entries[plan["dest"].name] = digest
        for name, digest in local_entries.items():
            reused = checksum_entries.get(name)
            if reused is not None and reused != digest:
                fail(
                    f"local output {name!r} conflicts with reused base asset digest: "
                    f"{digest} != {reused}"
                )
            checksum_entries[name] = digest
        if required_checksum_names is not None:
            required = set(required_checksum_names)
            missing = sorted(required - set(checksum_entries))
            extra = sorted(set(checksum_entries) - required)
            if missing or extra:
                fail(
                    "merged SHA256SUMS coverage mismatch: "
                    f"missing={missing} extra={extra}"
                )
        sums_bytes = _format_sha256sums(checksum_entries)
        add_plan(
            checksum_path,
            kind="checksums",
            data=sums_bytes,
            expected_sha256=sha256_bytes(sums_bytes),
            expected_size=len(sums_bytes),
        )

    try:
        out_dir.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        fail(f"cannot create output directory {out_dir}: {exc}")

    staged: list[tuple[Path, Path, bool]] = []  # (temp, dest, existed)
    committed_new: list[Path] = []
    try:
        all_plans = plans + data_actions
        write_plans = [
            plan
            for plan in all_plans
            if plan["action"] == "write" and plan["kind"] != "checksums"
        ]
        # Commit the checksum pointer last, after every file it covers has
        # been staged and verified.
        write_plans.extend(
            plan
            for plan in all_plans
            if plan["action"] == "write" and plan["kind"] == "checksums"
        )
        for plan in write_plans:
            dest = plan["dest"]
            if plan["source"] is not None:
                temp_path = _stage_copy(
                    out_dir,
                    dest.name,
                    plan["source"],
                    plan["expected_sha256"],
                    plan["expected_size"],
                )
            else:
                temp_path = _stage_bytes(out_dir, dest.name, plan["data"])
            staged.append((temp_path, dest, bool(plan["existed"])))

        for temp_path, dest, existed in staged:
            os.replace(temp_path, dest)
            if not existed:
                committed_new.append(dest)
        stale_sigs = [
            plan for plan in plans if plan["action"] == "remove"
        ]
        for plan in stale_sigs:
            if plan["dest"].exists() or plan["dest"].is_symlink():
                plan["dest"].unlink()
        _fsync_directory(out_dir)
    except CatalogError:
        for temp_path, _, _ in staged:
            try:
                temp_path.unlink()
            except OSError:
                pass
        for dest in committed_new:
            try:
                dest.unlink()
            except OSError:
                pass
        raise
    except OSError as exc:
        for temp_path, _, _ in staged:
            try:
                temp_path.unlink()
            except OSError:
                pass
        for dest in committed_new:
            try:
                dest.unlink()
            except OSError:
                pass
        fail(f"cannot write catalog outputs: {exc}")

    final_assets: list[Path] = []
    for plan in plans:
        if plan["kind"] in {"archive", "sidecar"}:
            final_assets.append(plan["dest"])
    for plan in data_actions:
        final_assets.append(plan["dest"])
    index_plans = [plan for plan in plans if plan["kind"] == "index"]
    if len(index_plans) != 1:
        fail("internal error: missing index output plan")
    metadata_paths = [index_path] + ([sig_path] if index_sig is not None else [])
    if write_sums:
        metadata_paths.append(checksum_path)
    return final_assets, metadata_paths

def _run_gh(args: list[str]) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            ["gh", *args],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            check=False,
        )
    except OSError as exc:
        fail(f"cannot run GitHub CLI (gh): {exc}")


def _gh_error(proc: subprocess.CompletedProcess[str]) -> str:
    return " ".join((proc.stderr or proc.stdout or "").split())[-300:]


def _parse_sha256_digest(value: Any) -> Optional[str]:
    if not isinstance(value, str):
        return None
    lowered = value.lower()
    if not lowered.startswith("sha256:"):
        return None
    digest = lowered.split(":", 1)[1]
    if len(digest) != 64 or any(ch not in "0123456789abcdef" for ch in digest):
        return None
    return digest


def _normalize_release_asset(raw: Any, where: str, repo: str, tag: str) -> dict[str, Any]:
    if not isinstance(raw, dict):
        fail(f"{where}: release asset is not an object")
    name = raw.get("name")
    if not isinstance(name, str) or not name or "/" in name or name in {".", ".."}:
        fail(f"{where}: release asset has invalid name {name!r}")
    size = raw.get("size")
    if isinstance(size, bool) or not isinstance(size, int) or size < 0:
        fail(f"{where}: release asset {name!r} has invalid size")
    digest_raw = raw.get("digest")
    digest = _parse_sha256_digest(digest_raw)
    if digest_raw is not None and digest is None:
        fail(f"{where}: release asset {name!r} has malformed digest {digest_raw!r}")
    asset_id = raw.get("id")
    return {
        "name": name,
        "size": size,
        "digest": digest,
        "id": asset_id if isinstance(asset_id, int) and not isinstance(asset_id, bool) else None,
    }


def _release_assets_from_api(
    release_repo: str, tag: str
) -> Optional[dict[str, dict[str, Any]]]:
    """Return existing release assets by name, or None when release is absent."""
    view = _run_gh(["api", f"repos/{release_repo}/releases/tags/{tag}"])
    if view.returncode != 0:
        text = f"{view.stderr or ''}\n{view.stdout or ''}"
        if "HTTP 404" in text or "Not Found" in text:
            return None
        fail(f"gh api release lookup {tag} failed: {_gh_error(view)}")
    try:
        release = json.loads(view.stdout)
    except json.JSONDecodeError as exc:
        fail(f"gh api release lookup {tag} returned invalid JSON: {exc}")
    if not isinstance(release, dict):
        fail(f"gh api release lookup {tag}: expected an object")
    assets: list[Any]
    release_id = release.get("id")
    if isinstance(release_id, int) and not isinstance(release_id, bool):
        assets = []
        page = 1
        while True:
            proc = _run_gh(
                [
                    "api",
                    f"repos/{release_repo}/releases/{release_id}/assets"
                    f"?per_page=100&page={page}",
                ]
            )
            if proc.returncode != 0:
                fail(f"gh api release assets {tag} failed: {_gh_error(proc)}")
            try:
                batch = json.loads(proc.stdout)
            except json.JSONDecodeError as exc:
                fail(f"gh api release assets {tag} returned invalid JSON: {exc}")
            if not isinstance(batch, list):
                fail(f"gh api release assets {tag}: expected a list")
            assets.extend(batch)
            if len(batch) < 100:
                break
            page += 1
            if page > 50:
                fail("gh api release assets pagination exceeded safety limit")
    else:
        raw_assets = release.get("assets", [])
        if not isinstance(raw_assets, list):
            fail(f"gh api release lookup {tag}: assets is not a list")
        assets = raw_assets
    result: dict[str, dict[str, Any]] = {}
    for index, raw in enumerate(assets):
        asset = _normalize_release_asset(
            raw, f"release {tag} assets[{index}]", release_repo, tag
        )
        if asset["name"] in result:
            fail(f"release {tag} has duplicate asset name {asset['name']!r}")
        result[asset["name"]] = asset
    return result


def _remote_asset_sha256(
    asset: dict[str, Any],
    *,
    release_repo: str,
    tag: str,
    expected_size: int,
) -> str:
    """Return the remote asset SHA-256, downloading it only when API digest is absent."""
    if asset["size"] != expected_size:
        fail(
            f"refusing to overwrite immutable release asset {asset['name']}: "
            f"existing size {asset['size']} != local size {expected_size}"
        )
    if asset["digest"] is not None:
        return str(asset["digest"])
    temp_dir = Path(tempfile.mkdtemp(prefix="voicego-release-check-"))
    try:
        proc = _run_gh(
            [
                "release",
                "download",
                tag,
                "--repo",
                release_repo,
                "--pattern",
                asset["name"],
                "--dir",
                str(temp_dir),
            ]
        )
        if proc.returncode != 0:
            fail(f"gh release download {asset['name']} failed: {_gh_error(proc)}")
        downloaded = temp_dir / asset["name"]
        if downloaded.is_symlink() or not downloaded.is_file():
            fail(f"downloaded release asset is not a regular file: {asset['name']}")
        actual_size = downloaded.stat().st_size
        if actual_size != expected_size:
            fail(
                f"downloaded release asset {asset['name']} size {actual_size} "
                f"!= local size {expected_size}"
            )
        digest, _ = sha256_file(downloaded, f"downloaded release asset {asset['name']}")
        return digest
    finally:
        shutil.rmtree(temp_dir, ignore_errors=True)


def _verify_publish_metadata(
    local: dict[str, dict[str, Any]],
    public_key_b64: Optional[str],
    reused_checksums: Optional[dict[str, str]] = None,
) -> None:
    index_present = INDEX_FILENAME in local
    sig_present = INDEX_SIG_FILENAME in local
    if index_present != sig_present:
        fail(
            "publishing must include both plugin-index-v2.json and "
            "plugin-index-v2.json.sig"
        )
    if index_present:
        try:
            catalog = json.loads(local[INDEX_FILENAME]["path"].read_bytes())
        except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
            fail(f"refusing to publish invalid schema-2 index JSON: {exc}")
        if not isinstance(catalog, dict) or catalog.get("schema_version") != 2:
            fail("refusing to publish a non-schema-2 plugin index")
        validate_catalog(catalog)
        if not public_key_b64:
            fail("refusing to publish plugin index signature without a public key")
        sig_bytes, _ = parse_signature_envelope(
            local[INDEX_SIG_FILENAME]["path"].read_bytes()
        )
        if not verify_ed25519(
            INDEX_SIG_DOMAIN,
            local[INDEX_FILENAME]["path"].read_bytes(),
            sig_bytes,
            public_key_b64,
        ):
            fail("refusing to replace index/signature: local signature verification failed")
    if SHA256SUMS_FILENAME not in local:
        fail(
            "refusing to publish without SHA256SUMS: publish assets must include "
            "verified checksum coverage"
        )
    try:
        text = local[SHA256SUMS_FILENAME]["path"].read_text(encoding="ascii")
    except (OSError, UnicodeDecodeError) as exc:
        fail(f"refusing to publish invalid SHA256SUMS: {exc}")
    recorded = _parse_sha256sums(text, context="SHA256SUMS")
    expected_digests = {
        name: digest
        for name, digest in (reused_checksums or {}).items()
        if name != SHA256SUMS_FILENAME and name not in {"plugin-index-v2.json", "plugin-index-v2.json.sig"}
    }
    for name, info in local.items():
        if name == SHA256SUMS_FILENAME:
            continue
        existing = expected_digests.get(name)
        if existing is not None and existing != info["sha256"]:
            fail(f"local publish asset {name!r} conflicts with reused base digest")
        expected_digests[name] = info["sha256"]
    _verify_sha256sums_coverage(recorded, expected_digests, context="SHA256SUMS")


def _download_release_asset(
    name: str,
    *,
    release_repo: str,
    tag: str,
    expected_size: Optional[int] = None,
) -> bytes:
    temp_dir = Path(tempfile.mkdtemp(prefix="voicego-release-check-"))
    try:
        proc = _run_gh(
            [
                "release",
                "download",
                tag,
                "--repo",
                release_repo,
                "--pattern",
                name,
                "--dir",
                str(temp_dir),
            ]
        )
        if proc.returncode != 0:
            fail(f"gh release download {name} failed: {_gh_error(proc)}")
        downloaded = temp_dir / name
        if downloaded.is_symlink() or not downloaded.is_file():
            fail(f"downloaded release asset is not a regular file: {name}")
        actual_size = downloaded.stat().st_size
        if expected_size is not None and actual_size != expected_size:
            fail(
                f"downloaded release asset {name} size {actual_size} "
                f"!= expected size {expected_size}"
            )
        try:
            return downloaded.read_bytes()
        except OSError as exc:
            fail(f"cannot read downloaded release asset {name}: {exc}")
    finally:
        shutil.rmtree(temp_dir, ignore_errors=True)


def _remote_sha256sums_text(
    local: dict[str, dict[str, Any]],
    remote_asset: dict[str, Any],
    *,
    release_repo: str,
    tag: str,
) -> str:
    local_info = local[SHA256SUMS_FILENAME]
    remote_size = remote_asset["size"]
    remote_digest = remote_asset["digest"]
    if (
        remote_digest is not None
        and remote_size == local_info["size"]
        and remote_digest == local_info["sha256"]
    ):
        try:
            return local_info["path"].read_text(encoding="ascii")
        except (OSError, UnicodeDecodeError) as exc:
            fail(f"refusing to publish invalid SHA256SUMS: {exc}")
    data = _download_release_asset(
        SHA256SUMS_FILENAME,
        release_repo=release_repo,
        tag=tag,
        expected_size=remote_size,
    )
    if remote_digest is not None and sha256_bytes(data) != remote_digest:
        fail("downloaded remote SHA256SUMS does not match release asset digest")
    try:
        return data.decode("ascii")
    except UnicodeDecodeError as exc:
        fail(f"refusing to publish: remote SHA256SUMS is not ASCII: {exc}")


def _verify_frozen_legacy_assets(
    existing: dict[str, dict[str, Any]],
    *,
    release_repo: str,
    tag: str,
) -> None:
    """Require every present frozen legacy asset to match its frozen bytes."""
    for name in sorted(FROZEN_LEGACY_RELEASE_ASSETS):
        asset = existing.get(name)
        if asset is None:
            continue
        frozen = FROZEN_LEGACY_RELEASE_ASSETS[name]
        actual_size = asset["size"]
        if actual_size != frozen["size"]:
            fail(
                "refusing to publish: frozen legacy schema-1 asset "
                f"{name!r} size {actual_size} != frozen inventory size "
                f"{frozen['size']}"
            )
        remote_sha = _remote_asset_sha256(
            asset,
            release_repo=release_repo,
            tag=tag,
            expected_size=frozen["size"],
        )
        if remote_sha != frozen["sha256"]:
            fail(
                "refusing to publish: frozen legacy schema-1 asset "
                f"{name!r} sha256 {remote_sha} != frozen inventory sha256 "
                f"{frozen['sha256']}"
            )


def _external_catalog_asset_digests(local: dict[str, dict[str, Any]]) -> dict[str, str]:
    """Return checksums for data assets hosted outside the catalog release.

    Option B keeps classic piper model archives on the immutable engine
    repository release; the catalog index still lists them and SHA256SUMS
    covers both archives and sidecars, but the main plugin-catalog release does
    not host their bytes.
    """
    result: dict[str, str] = {}
    if INDEX_FILENAME not in local:
        return result
    try:
        catalog = json.loads(local[INDEX_FILENAME]["path"].read_bytes())
    except (OSError, UnicodeDecodeError, json.JSONDecodeError):
        return result
    if not isinstance(catalog, dict):
        return result
    for engine, plugin in (catalog.get("plugins") or {}).items():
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
                if not isinstance(digest, str) or len(digest) != 64:
                    continue
                result[name] = digest
                sidecar = f"{digest}  {name}\n".encode("ascii")
                result[name + ".sha256"] = sha256_bytes(sidecar)
    return result


def _verify_remote_publish_metadata(
    local: dict[str, dict[str, Any]],
    existing: dict[str, dict[str, Any]],
    *,
    release_repo: str,
    tag: str,
) -> None:
    """Fail closed unless an existing release's metadata is self-consistent.

    Frozen legacy schema-1 assets are verified byte-for-byte against the
    frozen inventory and exempted from schema-2 SHA256SUMS coverage checks.
    A release with schema-2 assets but no checksum file, or whose checksum
    file has stale, missing or extra coverage relative to the existing release
    assets, is refused before any upload.  A consistent older checksum file is
    allowed to be replaced later together with the signed index pointers.
    """
    _verify_frozen_legacy_assets(existing, release_repo=release_repo, tag=tag)
    remote_sums = existing.get(SHA256SUMS_FILENAME)
    if remote_sums is None:
        schema2_assets = sorted(
            name for name in existing if name not in PUBLISH_FROZEN_LEGACY_NAMES
        )
        if schema2_assets:
            fail(
                "refusing to publish: existing release has catalog assets but is "
                f"missing SHA256SUMS: {schema2_assets[:4]}"
            )
        return
    text = _remote_sha256sums_text(
        local, remote_sums, release_repo=release_repo, tag=tag
    )
    recorded = _parse_sha256sums(text, context="remote SHA256SUMS")
    required_remote = {
        name
        for name in existing
        if name != SHA256SUMS_FILENAME
        and name not in PUBLISH_FROZEN_LEGACY_NAMES
        and name in local
    }
    required_remote.update(
        name
        for name in (INDEX_FILENAME, INDEX_SIG_FILENAME)
        if name in existing
    )
    missing = sorted(required_remote - set(recorded))
    if missing:
        fail(
            "refusing to publish: remote SHA256SUMS is missing coverage for "
            f"{missing}"
        )
    external = _external_catalog_asset_digests(local)
    for name in sorted(recorded):
        if name not in existing:
            expected_external = external.get(name)
            if expected_external is None:
                fail(
                    "refusing to publish: remote SHA256SUMS references unknown remote "
                    f"file {name!r}"
                )
            if recorded[name] != expected_external:
                fail(
                    "refusing to publish: external asset SHA256SUMS digest mismatch "
                    f"for {name!r}"
                )
            continue
        asset = existing[name]
        remote_sha = _remote_asset_sha256(
            asset,
            release_repo=release_repo,
            tag=tag,
            expected_size=asset["size"],
        )
        if remote_sha != recorded[name]:
            fail(
                "refusing to publish: stale remote SHA256SUMS digest for "
                f"{name!r}"
            )


def _remote_trio_state(
    existing: dict[str, dict[str, Any]],
    *,
    release_repo: str,
    tag: str,
) -> tuple[str, str] | None:
    """Return (index_sha256, trio_digest) for the remote mutable trio."""
    if not any(name in existing for name in PUBLISH_MUTABLE_METADATA):
        return None
    missing = [name for name in PUBLISH_MUTABLE_METADATA if name not in existing]
    if missing:
        fail(
            "refusing to publish: remote release has an incomplete mutable "
            f"catalog trio: missing {missing}"
        )
    digests: dict[str, str] = {}
    for name in PUBLISH_MUTABLE_METADATA:
        asset = existing[name]
        digests[name] = _remote_asset_sha256(
            asset,
            release_repo=release_repo,
            tag=tag,
            expected_size=asset["size"],
        )
    trio = sha256_bytes(
        canonical_json(
            {
                INDEX_FILENAME: digests[INDEX_FILENAME],
                INDEX_SIG_FILENAME: digests[INDEX_SIG_FILENAME],
                SHA256SUMS_FILENAME: digests[SHA256SUMS_FILENAME],
            }
        )
    )
    return digests[INDEX_FILENAME], trio


def _verify_expected_remote_base(
    existing: dict[str, dict[str, Any]],
    *,
    release_repo: str,
    tag: str,
    expected_index_sha256: str,
    expected_trio_sha256: str,
) -> tuple[str, str] | None:
    state = _remote_trio_state(
        existing, release_repo=release_repo, tag=tag
    )
    if expected_index_sha256 or expected_trio_sha256:
        if state is None:
            fail(
                "refusing to publish: expected verified base trio is missing "
                "from the remote release"
            )
        index_sha, trio_sha = state
        if expected_index_sha256 and index_sha != expected_index_sha256:
            fail(
                "refusing to publish: published base index digest changed since "
                f"planning: remote {index_sha} != expected {expected_index_sha256}"
            )
        if expected_trio_sha256 and trio_sha != expected_trio_sha256:
            fail(
                "refusing to publish: published base catalog trio digest changed "
                f"since planning: remote {trio_sha} != expected {expected_trio_sha256}"
            )
    return state


def _verify_race_barrier(
    *,
    initial_state: tuple[str, str] | None,
    current: dict[str, dict[str, Any]],
    initial_names: set[str],
    uploaded_names: set[str],
    release_repo: str,
    tag: str,
    expected_index_sha256: str,
    expected_trio_sha256: str,
) -> None:
    """Fail closed if another publish landed during immutable uploads.

    GitHub release asset uploads have no compare-and-swap primitive, so the
    publish helper re-reads release metadata and compares the remote mutable
    trio immediately before clobbering any pointer file.  A concurrent publish
    that changed the trio (or added assets outside this transaction) aborts
    without overwriting it; the operator re-plans/re-dispatches.
    """
    current_state = _verify_expected_remote_base(
        current,
        release_repo=release_repo,
        tag=tag,
        expected_index_sha256=expected_index_sha256,
        expected_trio_sha256=expected_trio_sha256,
    )
    if current_state != initial_state:
        fail(
            "refusing to publish: mutable catalog trio changed during publish "
            "(concurrent publish barrier); re-plan and re-dispatch"
        )
    unexpected = sorted(
        set(current) - initial_names - uploaded_names
    )
    if unexpected:
        fail(
            "refusing to publish: release gained unexpected asset(s) during "
            f"publish: {unexpected[:6]}"
        )


def publish_catalog(
    *,
    release_repo: str,
    tag: str,
    assets: list[Path],
    public_key_b64: Optional[str] = None,
    reused_checksums: Optional[dict[str, str]] = None,
    expected_base_index_sha256: str = "",
    expected_base_trio_sha256: str = "",
) -> None:
    """Publish immutable versioned assets and verified mutable catalog metadata.

    Versioned plugin bundles, data archives and sidecars are immutable: an
    existing release asset is accepted only when its size and SHA-256 match the
    local file and is skipped otherwise; any difference aborts before upload.
    Only ``plugin-index-v2.json``, its ``.sig`` and ``SHA256SUMS`` may replace
    existing release assets, and only after local schema, Ed25519 signature and
    checksum verification.  Frozen legacy schema-1 assets are verified against
    the frozen inventory and never modified; local assets colliding with their
    names are rejected.
    """
    if shutil.which("gh") is None:
        fail("--publish requires the GitHub CLI (gh) on PATH")

    local: dict[str, dict[str, Any]] = {}
    for path in assets:
        try:
            st = path.lstat()
        except OSError as exc:
            fail(f"cannot stat publish asset {path}: {exc}")
        if path.is_symlink() or not path.is_file():
            fail(f"publish asset must be a regular non-symlink file: {path}")
        name = path.name
        if name in PUBLISH_FROZEN_V1:
            fail(f"refusing to publish frozen schema-1 index file {name}")
        if name in FROZEN_LEGACY_RELEASE_ASSETS:
            fail(
                f"refusing to publish local asset {name!r}: name collides with "
                "frozen legacy schema-1 release inventory"
            )
        if not name or "/" in name or name in {".", ".."}:
            fail(f"invalid publish asset name {name!r}")
        if name in local:
            fail(f"duplicate publish asset name {name!r}")
        digest, size = sha256_file(path, f"publish asset {name}")
        local[name] = {"path": path, "sha256": digest, "size": size}

    _verify_publish_metadata(local, public_key_b64, reused_checksums)

    existing = _release_assets_from_api(release_repo, tag)
    if existing is None:
        create = _run_gh(
            [
                "release",
                "create",
                tag,
                "--repo",
                release_repo,
                "--title",
                "voicego plugin catalog",
                "--notes",
                "Signed voicego plugin catalog index and plugin bundles.",
                "--latest=false",
            ]
        )
        if create.returncode != 0:
            fail(f"gh release create {tag} failed: {_gh_error(create)}")
        print(f"release: created {release_repo}@{tag}")
        existing = {}
    else:
        print(f"release: updating {release_repo}@{tag}")

    _verify_remote_publish_metadata(
        local, existing, release_repo=release_repo, tag=tag
    )
    initial_state = _verify_expected_remote_base(
        existing,
        release_repo=release_repo,
        tag=tag,
        expected_index_sha256=expected_base_index_sha256,
        expected_trio_sha256=expected_base_trio_sha256,
    )
    initial_names = set(existing)

    # Preflight every asset before uploading anything.  A mismatch must fail
    # closed rather than rely on gh --clobber.
    upload_new: list[Path] = []
    replace_mutable: list[Path] = []
    for name in PUBLISH_MUTABLE_METADATA:
        info = local.get(name)
        if info is None:
            continue
        path = info["path"]
        if name in existing:
            remote = existing[name]
            remote_digest = remote["digest"]
            if remote_digest == info["sha256"] and remote["size"] == info["size"]:
                print(f"unchanged: {name} (mutable metadata already matches)")
                continue
            replace_mutable.append(path)
        else:
            upload_new.append(path)
    for name in sorted(local):
        if name in PUBLISH_MUTABLE_METADATA:
            continue
        info = local[name]
        path = info["path"]
        if name in existing:
            remote_sha = _remote_asset_sha256(
                existing[name],
                release_repo=release_repo,
                tag=tag,
                expected_size=info["size"],
            )
            if remote_sha != info["sha256"]:
                fail(
                    f"refusing to overwrite immutable release asset {name}: "
                    f"existing sha256 {remote_sha} != local {info['sha256']}"
                )
            print(f"unchanged: {name} (immutable asset already matches)")
        else:
            upload_new.append(path)

    # Immutable and new assets are uploaded WITHOUT --clobber: a concurrent
    # change makes gh fail instead of overwriting versioned bytes.
    uploaded_names: set[str] = set()
    if upload_new:
        proc = _run_gh(
            [
                "release",
                "upload",
                tag,
                "--repo",
                release_repo,
                *[str(path) for path in upload_new],
            ]
        )
        if proc.returncode != 0:
            fail(f"gh release upload {tag} failed: {_gh_error(proc)}")
        uploaded_names.update(path.name for path in upload_new)

    if replace_mutable:
        names = [path.name for path in replace_mutable]
        if any(name not in PUBLISH_MUTABLE_METADATA for name in names):
            fail("internal error: refusing to clobber a non-metadata release asset")
        # Re-read the release immediately before the pointer update.  Any
        # concurrent publish that changed the trio or added assets aborts here
        # with zero mutable writes.
        current = _release_assets_from_api(release_repo, tag)
        if current is None:
            fail("refusing to publish: release disappeared before pointer update")
        _verify_race_barrier(
            initial_state=initial_state,
            current=current,
            initial_names=initial_names,
            uploaded_names=uploaded_names,
            release_repo=release_repo,
            tag=tag,
            expected_index_sha256=expected_base_index_sha256,
            expected_trio_sha256=expected_base_trio_sha256,
        )
        # Upload the mutable trio in deterministic order with SHA256SUMS last.
        proc = _run_gh(
            [
                "release",
                "upload",
                tag,
                "--repo",
                release_repo,
                "--clobber",
                *[str(path) for path in replace_mutable],
            ]
        )
        if proc.returncode != 0:
            fail(f"gh release upload --clobber metadata {tag} failed: {_gh_error(proc)}")

    if upload_new or replace_mutable:
        print(
            f"published: {len(upload_new)} new asset(s), "
            f"{len(replace_mutable)} verified mutable metadata replacement(s) to "
            f"{release_repo}@{tag}"
        )
    else:
        print(f"published: nothing to upload for {release_repo}@{tag}")

def main(argv: Optional[list[str]] = None) -> int:
    args = parse_args(argv)
    repo = Path(args.repo).resolve()
    if not (repo / "scripts" / "build_espeak_plugin_bundle.py").is_file() and not args.espeak_wrapper:
        # The wrapper is only required for espeak; keep legacy-only builds usable.
        pass
    if args.allow_unsigned and args.signing_key:
        usage_error("--allow-unsigned and --signing-key are mutually exclusive")
    if not args.allow_unsigned and not args.signing_key:
        usage_error(
            "pass --signing-key PATH or --allow-unsigned; example signing key: "
            + DEFAULT_SIGNING_KEY_EXAMPLE
        )
    if args.publish and args.allow_unsigned:
        usage_error("--publish requires a signing key (unsigned builds are local dry runs)")
    if args.generated_at is not None:
        if not args.generated_at.strip() or any(ch.isspace() for ch in args.generated_at):
            usage_error("--generated-at must be a non-empty string without whitespace")

    require_pinned = bool(getattr(args, "require_pinned_revisions", False))
    if require_pinned and args.revision is not None:
        usage_error("--require-pinned-revisions forbids an explicit --revision")
    legacy_revision: Optional[str] = None
    pins: Optional[dict[str, dict[str, str]]] = None
    pins_path: Optional[Path] = None
    if args.revision is not None:
        if not args.revision:
            usage_error("--revision must not be empty")
        legacy_revision = args.revision
    else:
        pins_path = (
            Path(args.revision_pins).expanduser().resolve()
            if args.revision_pins is not None
            else build_revisions.default_pins_path(repo)
        )
        if pins_path.is_file():
            try:
                pins = build_revisions.load_pins(pins_path)
            except build_revisions.BuildRevisionError as exc:
                fail(f"invalid revision pins: {exc}")
        elif require_pinned or args.revision_pins is not None:
            fail(f"revision pins file not found: {pins_path}")
        else:
            legacy_revision = detect_revision(repo)
            if not legacy_revision:
                usage_error("--revision must not be empty")

    fallback_revision: Optional[str] = None

    def resolve_revision_for(engine: str, version: str) -> str:
        nonlocal fallback_revision
        if legacy_revision is not None:
            return legacy_revision
        if pins is not None:
            try:
                return build_revisions.resolve_revision(pins, engine, version)
            except build_revisions.BuildRevisionError as exc:
                if require_pinned:
                    fail(f"{exc} (pins file: {pins_path})")
        if fallback_revision is None:
            fallback_revision = detect_revision(repo)
            if not fallback_revision:
                fail(
                    f"cannot resolve build revision for {engine}@{version}: "
                    "no pin and no git HEAD revision"
                )
        return fallback_revision

    selected_engines = parse_engines(args)
    data_only_engines = list(dict.fromkeys(args.data_only_engine or []))
    base_catalog: Optional[dict[str, Any]] = None
    base_plugins: dict[str, Any] = {}
    base_refs: dict[str, str] = {}
    if args.base_sums is not None and args.base_index is None:
        usage_error("--base-sums requires --base-index")
    if args.base_index is not None:
        if args.base_sums is None:
            usage_error("--base-index requires --base-sums with the verified published SHA256SUMS")
        base_catalog, _base_raw = load_base_catalog(args.base_index)
        base_plugins = base_catalog.get("plugins") or {}
        base_refs = _base_asset_references(base_catalog)
        try:
            base_sums_text = read_regular(args.base_sums, "base SHA256SUMS").decode("ascii")
        except UnicodeDecodeError as exc:
            fail(f"base SHA256SUMS is not ASCII: {exc}")
        base_sums = _parse_sha256sums(base_sums_text, context="base SHA256SUMS")
        for name, digest in base_refs.items():
            if base_sums.get(name) != digest:
                fail(f"base SHA256SUMS is missing or mismatched for referenced asset {name!r}")
            sidecar = name + ".sha256"
            expected_sidecar = sha256_bytes(f"{digest}  {name}\n".encode("ascii"))
            if base_sums.get(sidecar) != expected_sidecar:
                fail(f"base SHA256SUMS sidecar mismatch for {name!r}")
    for engine in data_only_engines:
        if engine not in selected_engines:
            usage_error(f"--data-only-engine {engine} must also be listed in --engines")
        if base_catalog is None:
            usage_error("--data-only-engine requires --base-index")
        if not isinstance(base_plugins.get(engine), dict):
            fail(f"data-only engine {engine} is not present in the base catalog")
    overrides = parse_bundle_overrides(args.bundle)
    for key in overrides:
        engine = _key_engine(key)
        if engine not in selected_engines:
            usage_error(f"--bundle {key}= given but engine {engine} is not selected")
    host_requirement_paths = parse_host_requirement_paths(args.host_requirements)
    for key in host_requirement_paths:
        engine = _key_engine(key)
        if engine not in selected_engines:
            usage_error(
                f"--host-requirements {key}= given but engine {engine} is not selected"
            )
    espeak_bundles = parse_espeak_bundles(_espeak_bundle_values(args))
    scoped_arches: set[str] = set()
    scoped_input = False
    for label, mapping in (
        ("--bundle", overrides),
        ("--host-requirements", host_requirement_paths),
        ("--espeak-bundle", espeak_bundles),
    ):
        for key in mapping:
            entry_arch = _key_arch(key)
            if entry_arch is None:
                continue
            scoped_input = True
            scoped_arches.add(entry_arch)
    given_arches = parse_arch_list(args.arch)
    if scoped_input:
        for label, mapping in (
            ("--bundle", overrides),
            ("--host-requirements", host_requirement_paths),
            ("--espeak-bundle", espeak_bundles),
        ):
            for key in mapping:
                if _key_arch(key) is None:
                    usage_error(
                        f"{label} {key}= cannot mix scoped ENGINE:ARCH inputs "
                        "with unscoped inputs"
                    )
        if given_arches is not None and set(given_arches) != scoped_arches:
            usage_error(
                f"--arch {args.arch!r} does not match scoped input architectures "
                f"{', '.join(sorted(scoped_arches))}"
            )
        arches = sorted(scoped_arches, key=lambda value: (_ARCH_ORDER.index(value), value))
        for engine in selected_engines:
            if engine in data_only_engines:
                continue
            for arch in arches:
                if engine == "espeak":
                    if (
                        f"espeak:{arch}" not in espeak_bundles
                        and f"espeak:{arch}" not in overrides
                    ):
                        usage_error(
                            f"engine espeak requires --bundle espeak:{arch}=DIR or "
                            f"--espeak-bundle espeak:{arch}=ARCHIVE"
                        )
                elif f"{engine}:{arch}" not in overrides:
                    usage_error(
                        f"engine {engine} requires --bundle {engine}:{arch}=DIR"
                    )
    else:
        if given_arches is not None:
            arches = given_arches
        else:
            arches = [detect_arch(args.arch)]
        if len(arches) != 1:
            usage_error(
                "multiple --arch values require scoped ENGINE:ARCH inputs for "
                "--bundle, --espeak-bundle and --host-requirements"
            )
    data_manifests = parse_data_manifests(args.data_manifest)
    for engine in data_manifests:
        if engine not in selected_engines:
            usage_error(f"--data-manifest {engine}= given but engine {engine} is not selected")
    for engine in selected_engines:
        if engine in DATA_MANIFEST_RECIPES and engine not in data_manifests:
            if base_catalog is not None and isinstance(base_plugins.get(engine), dict):
                # Merge mode can keep verified base data descriptors for a
                # native-only rebuild or metadata refresh.
                continue
            usage_error(
                f"engine {engine} requires --data-manifest {engine}=PATH pointing at "
                "the pinned data build manifest (see script docstring)"
            )
    loaded_data: dict[str, dict[str, dict[str, Any]]] = {}
    for engine, manifest_path in data_manifests.items():
        loaded_data[engine] = load_data_manifest(manifest_path, engine)

    out_dir = (args.out_dir if args.out_dir is not None else repo / "build" / "catalog").resolve()
    work_dir = (
        args.work_dir if args.work_dir is not None else repo / "build" / "catalog-work"
    ).resolve()
    try:
        work_dir.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        fail(f"cannot create work directory {work_dir}: {exc}")

    signer: Optional[Ed25519Signer] = None
    if not args.allow_unsigned:
        signer = Ed25519Signer(Path(args.signing_key).expanduser(), args.key_id)

    results: list[dict[str, Any]] = []
    pinned_pubkey = os.environ.get("VOICEGO_CATALOG_PUBLIC_KEY", "").strip()
    if signer is not None and pinned_pubkey and signer.public_key_b64 != pinned_pubkey:
        fail(
            "signing key public key does not match VOICEGO_CATALOG_PUBLIC_KEY "
            f"(got {signer.public_key_b64})"
        )

    data_only_specs: dict[str, Optional[dict[str, Any]]] = {}
    extra_data_specs: list[dict[str, Any]] = []
    for engine in data_only_engines:
        specs = loaded_data.get(engine)
        data_only_specs[engine] = specs
        if specs:
            for asset_id in sorted(specs):
                extra_data_specs.append(specs[asset_id])

    with tempfile.TemporaryDirectory(prefix=".catalog-stage-", dir=str(work_dir)) as scratch_raw:
        scratch = Path(scratch_raw)
        data_attached: set[str] = set()
        for arch in arches:
            for engine in selected_engines:
                if engine in data_only_engines:
                    continue
                espeak_key = f"espeak:{arch}" if scoped_input else "espeak"
                espeak_override = (
                    espeak_key in overrides
                    or (espeak_key == "espeak" and "espeak" in overrides)
                )
                if engine == "espeak" and not espeak_override:
                    host_key = f"espeak:{arch}" if scoped_input else "espeak"
                    result = import_espeak_engine(
                        args,
                        arch=arch,
                        revision=legacy_revision,
                        signer=signer,
                        staging_dir=scratch,
                        host_requirements_path=host_requirement_paths.get(host_key),
                        source_archive=espeak_bundles.get(espeak_key),
                        resolve_revision=resolve_revision_for,
                    )
                else:
                    host_key = f"{engine}:{arch}" if scoped_input else engine
                    bundle_dir = legacy_dir_for(
                        engine,
                        args,
                        overrides,
                        arch if scoped_input else None,
                    )
                    sidecar_path = _find_host_requirements_sidecar(
                        engine,
                        [
                            bundle_dir.parent / f"{engine}.host-requirements.json",
                            bundle_dir / f"{engine}.host-requirements.json",
                        ],
                        host_requirement_paths.get(host_key),
                    )
                    if legacy_revision is not None:
                        engine_revision = legacy_revision
                    else:
                        engine_revision = resolve_revision_for(
                            engine, _read_bundle_plugin_version(bundle_dir, engine)
                        )
                    result = build_legacy_engine(
                        engine,
                        bundle_dir,
                        revision=engine_revision,
                        arch=arch,
                        signer=signer,
                        staging_dir=scratch,
                        host_requirements_path=sidecar_path,
                    )
                if engine in loaded_data and engine not in data_attached:
                    result["data_artifacts"] = loaded_data[engine]
                    data_attached.add(engine)
                results.append(result)

        catalog = build_catalog_doc(
            results,
            arch=arches[0] if len(arches) == 1 else None,
            url_base=args.url_base,
            signer=signer,
            generated_at=args.generated_at,
            base_plugins=base_plugins if base_catalog is not None else None,
            data_only_engines=data_only_specs if base_catalog is not None else None,
        )
        validate_catalog(catalog)
        if base_catalog is not None:
            merged_refs = _base_asset_references(catalog)
            for name, digest in base_refs.items():
                if name in merged_refs and merged_refs[name] != digest:
                    fail(
                        f"merged catalog changes digest of published immutable asset "
                        f"{name!r}: {merged_refs[name]} != {digest}"
                    )
            merged_checksums = _checksums_with_sidecars(merged_refs)
            required_checksum_names = set(merged_checksums) | {
                INDEX_FILENAME,
                INDEX_SIG_FILENAME,
            }
            reused_checksums: Optional[dict[str, str]] = merged_checksums
        else:
            reused_checksums = None
            required_checksum_names = None
        index_bytes = canonical_json(catalog)
        index_sig = signer.sign(INDEX_SIG_DOMAIN, index_bytes) if signer is not None else None
        if index_sig is not None:
            sig, key_id = parse_signature_envelope(index_sig)
            if not verify_ed25519(INDEX_SIG_DOMAIN, index_bytes, sig, signer.public_key_b64):
                fail("generated index signature failed self-verification")
            if key_id != signer.key_id:
                fail("generated index signature key_id mismatch")

        produced_assets, index_paths = write_outputs(
            out_dir=out_dir,
            results=results,
            index_bytes=index_bytes,
            index_sig=index_sig,
            force=args.force,
            generate_checksums=args.publish or args.write_checksums,
            extra_data_specs=extra_data_specs,
            reused_checksums=reused_checksums,
            required_checksum_names=required_checksum_names,
        )
        for result in results:
            print(
                f"built: {out_dir / result['archive_name']} "
                f"({result['size']} bytes, sha256 {result['sha256']})"
            )
            for asset_id in sorted(result.get("data_artifacts") or {}):
                spec = result["data_artifacts"][asset_id]
                print(
                    f"data: {out_dir / spec['archive_name']} "
                    f"({spec['size']} bytes, sha256 {spec['sha256']}, asset {asset_id})"
                )
        print(f"index: {out_dir / INDEX_FILENAME}")
        if signer is not None:
            print(f"signature: {out_dir / INDEX_SIG_FILENAME} (key_id {signer.key_id})")
            print(f"publisher_key: {signer.public_key_b64}")
        else:
            print(f"unsigned: local dry run (no {INDEX_SIG_FILENAME})")
        if args.publish:
            publish_catalog(
                release_repo=args.release_repo,
                tag=CATALOG_TAG,
                assets=produced_assets + index_paths,
                public_key_b64=signer.public_key_b64 if signer is not None else None,
                reused_checksums=reused_checksums,
                expected_base_index_sha256=args.expected_base_index_sha256,
                expected_base_trio_sha256=args.expected_base_trio_sha256,
            )
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except CatalogError as exc:
        print(f"error: {exc}", file=sys.stderr)
        raise SystemExit(1)
    except KeyboardInterrupt:
        raise SystemExit(130)
