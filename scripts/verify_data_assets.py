#!/usr/bin/env python3
"""Verify built catalog data assets against manifests and lock pins.

Default checks every engine.  ``--engines`` restricts the check to selected
targets for incremental publishes; lock entries for unselected engines are
ignored while malformed lock entries for selected engines still fail closed.
"""
from __future__ import annotations
import hashlib
import json
import posixpath
import re
import stat
import sys
import urllib.parse
from pathlib import Path

DATA_ROOT = Path("build/data-assets")
LOCK = Path("plugins/upstreams.lock.json")
SPECS = {
    "rhvoice": {
        "recipe": "rhvoice-voice-pack-release-v1",
        "recipes": (
            "rhvoice-voice-pack-release-v1",
            "rhvoice-data-build-v1",
        ),
        "manifest": "rhvoice-data-manifest.json",
        "sidecars_recipes": ("rhvoice-voice-pack-release-v1",),
        "required": "rhvoice-lang-ru",
        "pattern": re.compile(
            r"^(?:rhvoice-lang-[a-z][a-z0-9-]*|rhvoice-voice-[a-z0-9][a-z0-9._-]*)$"
        ),
        "output_re": re.compile(
            r"^rhvoice-(?:lang-[a-z][a-z0-9-]*|voice-[a-z0-9][a-z0-9._-]*)"
            r"-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": True,
    },
    "espeak": {
        "recipe": "espeak-voice-pack-release-v1",
        "recipes": (
            "espeak-voice-pack-release-v1",
            "espeak-classic-data-build-v1",
        ),
        "manifest": "espeak-data-manifest.json",
        "required": "espeak-data",
        "sidecars_recipes": ("espeak-voice-pack-release-v1",),
        "pattern": re.compile(r"^espeak-data$"),
        "output_re": re.compile(
            r"^espeak-data-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
    },
    "espeak-ng": {
        "recipe": "espeak-ng-data-build-v1",
        "manifest": "espeak-ng-data-manifest.json",
        "required": "espeak-ng-data",
        "pattern": re.compile(r"^espeak-ng-data$"),
        "output_re": re.compile(
            r"^espeak-ng-data-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
    },
    "newfon": {
        "recipe": "newfon-rulex-data-build-v1",
        "manifest": "newfon-rulex-data-manifest.json",
        "required": "newfon-rulex-data",
        "pattern": re.compile(r"^newfon-rulex-data$"),
        "output_re": re.compile(
            r"^newfon-rulex-data-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
    },
    "granit": {
        "recipe": "granit-voice-pack-release-v1",
        "manifest": "granit-voice-data-manifest.json",
        "required": "granit-voice-miron16ct",
        "sidecars": True,
        "pattern": re.compile(r"^granit-voice-(?:miron16ct|miron16|miron11)$"),
        "output_re": re.compile(
            r"^granit-voice-(?:miron16ct|miron16|miron11)-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "granit-voice-miron16ct",
            "granit-voice-miron16",
            "granit-voice-miron11",
        },
    },
    "lumen": {
        "recipe": "lumen-voice-pack-release-v1",
        "manifest": "lumen-voice-data-manifest.json",
        "required": "lumen-voice-yar",
        "sidecars": True,
        "pattern": re.compile(
            r"^lumen-voice-(?:yar|yar_premium|kira|kira_premium|mila|mila_premium)$"
        ),
        "output_re": re.compile(
            r"^lumen-voice-(?:yar|yar_premium|kira|kira_premium|mila|mila_premium)-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "lumen-voice-yar",
            "lumen-voice-yar_premium",
            "lumen-voice-kira",
            "lumen-voice-kira_premium",
            "lumen-voice-mila",
            "lumen-voice-mila_premium",
        },
    },
    "vesper": {
        "recipe": "vesper-voice-pack-release-v1",
        "manifest": "vesper-voice-data-manifest.json",
        "required": "vesper-voice-mark",
        "sidecars": True,
        "pattern": re.compile(r"^vesper-voice-(?:mark|taya)$"),
        "output_re": re.compile(
            r"^vesper-voice-(?:mark|taya)-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "vesper-voice-mark",
            "vesper-voice-taya",
        },
    },
    "zarya": {
        "recipe": "zarya-voice-pack-release-v1",
        "manifest": "zarya-voice-data-manifest.json",
        "required": "zarya-voice-sonya",
        "sidecars": True,
        "pattern": re.compile(r"^zarya-voice-sonya$"),
        "output_re": re.compile(
            r"^zarya-voice-sonya-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "zarya-voice-sonya",
        },
    },
    "kadet": {
        "recipe": "kadet-voice-pack-release-v1",
        "manifest": "kadet-voice-data-manifest.json",
        "required": "kadet-voice-egor",
        "sidecars": True,
        "pattern": re.compile(r"^kadet-voice-egor$"),
        "output_re": re.compile(
            r"^kadet-voice-egor-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "kadet-voice-egor",
        },
    },
    "largo": {
        "recipe": "largo-voice-pack-release-v1",
        "manifest": "largo-voice-data-manifest.json",
        "required": "largo-voice-lina",
        "sidecars": True,
        "pattern": re.compile(r"^largo-voice-(?:lina|dan)$"),
        "output_re": re.compile(
            r"^largo-voice-(?:lina|dan)-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "largo-voice-lina",
            "largo-voice-dan",
        },
    },
    "tremola": {
        "recipe": "tremola-voice-pack-release-v1",
        "manifest": "tremola-voice-data-manifest.json",
        "required": "tremola-voice-full",
        "sidecars": True,
        "pattern": re.compile(r"^tremola-voice-full$"),
        "output_re": re.compile(
            r"^tremola-voice-full-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "tremola-voice-full",
        },
    },
    "piper": {
        "recipe": "piper-model-release-v1",
        "manifest": "piper-data-manifest.json",
        "required": "ru_RU-irina-medium",
        "sidecars": True,
        "external": True,
        "pattern": re.compile(r"^[a-z]{2}_[A-Z]{2}-[a-z0-9_]+-(?:low|medium|high)$"),
        "output_re": re.compile(
            r"^[a-z]{2}_[A-Z]{2}-[a-z0-9_]+-(?:low|medium|high)-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "de_DE-thorsten-medium",
            "en_US-amy-low",
            "en_US-lessac-medium",
            "ru_RU-dmitri-medium",
            "ru_RU-irina-medium",
        },
    },
    "piper-streaming": {
        "recipe": "piper-streaming-voice-pack-release-v1",
        "recipes": (
            "piper-streaming-voice-pack-release-v1",
            "split-streaming-bundle-v1",
        ),
        "manifest": "piper-streaming-data-manifest.json",
        "required": "piper-streaming-ru_RU-irina-medium",
        "external": True,
        "pattern": re.compile(r"^piper-streaming-[A-Za-z0-9_.-]+$"),
        "output_re": re.compile(
            r"^piper-streaming-[A-Za-z0-9_.-]+-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz(?:\.sha256)?$"
        ),
        "need_voice": False,
        "expected_ids": {
            "piper-streaming-de_DE-thorsten-medium",
            "piper-streaming-en_US-amy-low",
            "piper-streaming-en_US-lessac-medium",
            "piper-streaming-ru_RU-dmitri-medium",
            "piper-streaming-ru_RU-irina-medium",
        },
    },
}

import argparse

parser = argparse.ArgumentParser()
parser.add_argument("--data-root", type=Path, default=DATA_ROOT)
parser.add_argument("--lock", type=Path, default=LOCK)
parser.add_argument("--engines", default="")
args = parser.parse_args()
DATA_ROOT = args.data_root
LOCK = args.lock
if args.engines.strip():
    selected = [item.strip() for item in args.engines.split(",") if item.strip()]
    unknown = sorted(set(selected) - set(SPECS))
    if unknown:
        print(
            "data asset verification failed: unknown data asset engine(s): "
            + ", ".join(unknown),
            file=sys.stderr,
        )
        raise SystemExit(1)
    SPECS = {engine: spec for engine, spec in SPECS.items() if engine in selected}
    if not SPECS:
        print("data asset verification failed: no engines selected", file=sys.stderr)
        raise SystemExit(1)

def fail(message: str) -> None:
    print(f"data asset verification failed: {message}", file=sys.stderr)
    raise SystemExit(1)

def check_regular(path: Path, what: str) -> None:
    try:
        mode = path.lstat().st_mode
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if stat.S_ISLNK(mode) or not stat.S_ISREG(mode):
        fail(f"{what} must be a regular non-symlink file: {path}")

def check_dir(path: Path, what: str) -> None:
    try:
        mode = path.lstat().st_mode
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if stat.S_ISLNK(mode) or not stat.S_ISDIR(mode):
        fail(f"{what} must be a real directory: {path}")

def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()

check_dir(DATA_ROOT, "data asset root")
built: dict[str, dict[str, dict]] = {}
for engine, spec in SPECS.items():
    root = DATA_ROOT / engine
    check_dir(root, f"{engine} data asset dir")
    manifest_path = root / spec["manifest"]
    check_regular(manifest_path, f"{engine} manifest")
    try:
        doc = json.loads(manifest_path.read_text(encoding="utf-8"))
    except Exception as exc:
        fail(f"invalid {engine} manifest {manifest_path}: {exc}")
    if not isinstance(doc, dict):
        fail(f"{engine} manifest must be a JSON object")
    if doc.get("schema_version") != 1:
        fail(f"{engine} manifest schema_version must be 1")
    if doc.get("dry_run"):
        fail(f"{engine} manifest is a dry-run preview")
    recipe = doc.get("recipe", doc.get("build_recipe"))
    allowed_recipes = spec.get("recipes", (spec["recipe"],))
    if recipe not in allowed_recipes:
        fail(f"{engine} manifest recipe {recipe!r} not in {list(allowed_recipes)!r}")
    assets = doc.get("assets")
    if not isinstance(assets, list) or not assets:
        fail(f"{engine} manifest assets must be a non-empty list")
    engine_assets: dict[str, dict] = {}
    expected_names = {spec["manifest"]}
    for index, asset in enumerate(assets):
        where = f"{engine} manifest assets[{index}]"
        if not isinstance(asset, dict):
            fail(f"{where} must be an object")
        asset_id = asset.get("id")
        version = asset.get("asset_version")
        if not isinstance(asset_id, str) or not spec["pattern"].match(asset_id):
            fail(f"{where} has invalid id {asset_id!r}")
        if not isinstance(version, str) or not re.fullmatch(
            r"[0-9]+\.[0-9]+\.[0-9]+", version
        ):
            fail(f"{where} has invalid asset_version {version!r}")
        archive = asset.get("archive")
        expected_archive = f"{asset_id}-{version}.tar.gz"
        if archive != expected_archive:
            fail(f"{where} archive {archive!r} != {expected_archive!r}")
        sha = asset.get("sha256")
        if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
            fail(f"{where} has invalid sha256")
        size = asset.get("size")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            fail(f"{where} has invalid size")
        if asset_id in engine_assets:
            fail(f"{engine} manifest duplicates asset id {asset_id!r}")
        external = bool(spec.get("external"))
        engine_assets[asset_id] = {
            "archive": archive,
            "sha256": sha,
            "size": size,
        }
        if not external:
            archive_path = root / archive
            check_regular(archive_path, f"{engine} data archive")
            actual_sha = sha256_file(archive_path)
            actual_size = archive_path.stat().st_size
            if actual_sha != sha or actual_size != size:
                fail(
                    f"{engine} archive {archive} mismatch: manifest {sha}/{size}, "
                    f"actual {actual_sha}/{actual_size}"
                )
            expected_names.add(archive)
            sidecar_required = bool(spec.get("sidecars")) or recipe in spec.get(
                "sidecars_recipes", ()
            )
            if sidecar_required:
                sidecar = archive + ".sha256"
                sidecar_path = root / sidecar
                check_regular(sidecar_path, f"{engine} data sidecar")
                if sidecar_path.read_bytes() != f"{sha}  {archive}\n".encode("ascii"):
                    fail(
                        f"{engine} data sidecar {sidecar} does not match "
                        f"archive {archive} sha256"
                    )
                expected_names.add(sidecar)
    if spec["required"] not in engine_assets:
        fail(f"{engine} manifest is missing required asset {spec['required']!r}")
    if engine == "rhvoice":
        voices = [aid for aid in engine_assets if aid.startswith("rhvoice-voice-")]
        if not voices:
            fail("rhvoice manifest contains no rhvoice-voice-* asset")
    if engine == "espeak" and set(engine_assets) != {"espeak-data"}:
        fail("espeak manifest must contain only espeak-data")
    if engine == "espeak-ng" and set(engine_assets) != {"espeak-ng-data"}:
        fail("espeak-ng manifest must contain only espeak-ng-data")
    if engine == "newfon" and set(engine_assets) != {"newfon-rulex-data"}:
        fail("newfon manifest must contain only newfon-rulex-data")
    if engine == "piper" and set(engine_assets) != spec["expected_ids"]:
        fail("piper manifest asset ids do not match the expected five models")
    if engine == "piper-streaming" and set(engine_assets) != spec["expected_ids"]:
        fail("piper-streaming manifest asset ids do not match the expected five voices")
    if engine == "granit" and set(engine_assets) != spec["expected_ids"]:
        fail("granit manifest asset ids do not match the expected three Miron voices")
    if engine == "lumen" and set(engine_assets) != spec["expected_ids"]:
        fail("lumen manifest asset ids do not match the expected six Lumen voices")
    if engine == "vesper" and set(engine_assets) != spec["expected_ids"]:
        fail("vesper manifest asset ids do not match the expected two Vesper voices")
    if engine == "zarya" and set(engine_assets) != spec["expected_ids"]:
        fail("zarya manifest asset ids do not match the expected Sonya voice")
    if engine == "kadet" and set(engine_assets) != spec["expected_ids"]:
        fail("kadet manifest asset ids do not match the expected Egor voice")
    if engine == "largo" and set(engine_assets) != spec["expected_ids"]:
        fail("largo manifest asset ids do not match the expected Lina and Dan voices")
    if engine == "tremola" and set(engine_assets) != spec["expected_ids"]:
        fail("tremola manifest asset ids do not match the expected full voice pack")
    actual_names = set()
    for child in root.iterdir():
        check_regular(child, f"{engine} data dir entry")
        actual_names.add(child.name)
    if actual_names != expected_names:
        fail(
            f"{engine} data dir contents {sorted(actual_names)} != expected "
            f"{sorted(expected_names)}"
        )
    built[engine] = engine_assets

lock_doc = json.loads(LOCK.read_text(encoding="utf-8"))
lock_entry_ids = {
    entry.get("id") for entry in lock_doc.get("entries", []) if isinstance(entry, dict)
}
# Frozen legacy data entries stay in the lock during the deprecation window;
# when the external replacement entry exists the verifier only uses the new
# production pins.
LEGACY_ENTRIES_REPLACED_BY = {
    "espeak-data": "espeak-voice-packs",
    "rhvoice-data": "rhvoice-voice-packs",
    "piper-models": "piper-voice-packs",
    "piper-streaming-models": "piper-streaming-voice-packs",
}
seen_outputs = {engine: set() for engine in SPECS}
for entry in lock_doc.get("entries", []):
    if not isinstance(entry, dict):
        continue
    if LEGACY_ENTRIES_REPLACED_BY.get(entry.get("id")) in lock_entry_ids:
        continue
    if entry.get("kind") != "data":
        continue
    artifacts = entry.get("expected_artifacts", []) or []
    if not isinstance(artifacts, list):
        fail(f"lock entry {entry.get('id')!r}: expected_artifacts must be a list")
    for artifact in artifacts:
        if not isinstance(artifact, dict):
            fail(f"lock entry {entry.get('id')!r}: expected_artifacts entry must be an object")
        artifact_id = artifact.get("id")
        archive = artifact.get("archive")
        url = artifact.get("url")
        url_base = None
        if isinstance(url, str):
            url_base = posixpath.basename(urllib.parse.urlparse(url).path)
            if not url_base:
                fail(f"lock artifact {artifact_id!r}: url has no file name")
        if isinstance(archive, str) and archive:
            if url_base is not None and url_base != archive:
                fail(
                    f"lock artifact {artifact_id!r}: archive {archive!r} != "
                    f"URL basename {url_base!r}"
                )
            base = archive
        else:
            base = url_base

        target_engine = None
        target_asset_id = None
        target_asset = None
        if isinstance(artifact_id, str):
            for engine in SPECS:
                if artifact_id in built[engine]:
                    target_engine = engine
                    target_asset_id = artifact_id
                    target_asset = built[engine][artifact_id]
                    break
        if target_engine is None and isinstance(base, str):
            for engine in SPECS:
                for candidate_id, asset in built[engine].items():
                    if base == asset["archive"]:
                        target_engine = engine
                        target_asset_id = candidate_id
                        target_asset = asset
                        break
                if target_engine is not None:
                    break

        output_like_engines: list[str] = []
        if target_engine is not None:
            output_like_engines = [target_engine]
        elif isinstance(base, str):
            for engine, spec in SPECS.items():
                output_like = bool(spec["output_re"].match(base))
                if engine == "rhvoice" and isinstance(artifact_id, str):
                    output_like = output_like or artifact_id.startswith(
                        ("rhvoice-lang-", "rhvoice-voice-")
                    )
                if engine == "espeak" and artifact_id == "espeak-data":
                    output_like = True
                if engine == "espeak-ng" and artifact_id == "espeak-ng-data":
                    output_like = True
                if engine == "newfon" and artifact_id == "newfon-rulex-data":
                    output_like = True
                if engine == "piper-streaming" and isinstance(artifact_id, str):
                    output_like = output_like or artifact_id.startswith(
                        "piper-streaming-"
                    )
                if engine == "granit" and isinstance(artifact_id, str):
                    output_like = output_like or artifact_id.startswith(
                        "granit-voice-"
                    )
                if engine in ("lumen", "vesper", "zarya", "kadet", "largo", "tremola") and isinstance(artifact_id, str):
                    output_like = output_like or artifact_id.startswith(f"{engine}-voice-")
                if output_like:
                    output_like_engines.append(engine)
        elif isinstance(artifact_id, str):
            if artifact_id.startswith(("rhvoice-lang-", "rhvoice-voice-")):
                output_like_engines.append("rhvoice")
            elif artifact_id == "espeak-data":
                output_like_engines.append("espeak")
            elif artifact_id == "espeak-ng-data":
                output_like_engines.append("espeak-ng")
            elif artifact_id == "newfon-rulex-data":
                output_like_engines.append("newfon")
            elif artifact_id.startswith("piper-streaming-"):
                output_like_engines.append("piper-streaming")
            elif artifact_id.startswith("granit-voice-"):
                output_like_engines.append("granit")
            elif artifact_id.startswith(("lumen-voice-", "vesper-voice-", "zarya-voice-", "largo-voice-", "kadet-voice-", "tremola-voice-")):
                output_like_engines.append(artifact_id.split("-", 1)[0])

        if target_engine is None:
            if output_like_engines:
                fail(
                    f"lock entry {entry.get('id')!r} expects "
                    f"{', '.join(output_like_engines)} output artifact "
                    f"{artifact_id!r} ({base!r}) that was not built"
                )
            continue

        if base != target_asset["archive"]:
            fail(
                f"lock artifact {artifact_id!r} name {base!r} != built "
                f"archive {target_asset['archive']!r}"
            )
        needs_pin = artifact.get("needs_pin", False)
        if not isinstance(needs_pin, bool):
            fail(f"lock artifact {artifact_id!r}: needs_pin must be boolean")
        if needs_pin:
            if artifact.get("sha256") is not None or artifact.get("size") is not None:
                fail(
                    f"lock artifact {artifact_id!r} is marked needs_pin but "
                    "declares sha256/size"
                )
            seen_outputs[target_engine].add(target_asset_id)
            continue
        sha = artifact.get("sha256")
        size = artifact.get("size")
        if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
            fail(f"lock artifact {artifact_id!r}: invalid pinned sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            fail(f"lock artifact {artifact_id!r}: invalid pinned size")
        if sha != target_asset["sha256"] or size != target_asset["size"]:
            fail(
                f"lock expected artifact {artifact_id!r} ({base}) "
                "sha256/size does not match the built data archive"
            )
        seen_outputs[target_engine].add(target_asset_id)
for engine, assets in built.items():
    missing = sorted(set(assets) - seen_outputs[engine])
    if missing:
        fail(
            f"lock does not declare built {engine} output artifact(s): "
            + ", ".join(missing)
        )

print(
    "verified data assets: "
    + ", ".join(
        f"{engine}={len(assets)}" for engine, assets in sorted(built.items())
    )
)
