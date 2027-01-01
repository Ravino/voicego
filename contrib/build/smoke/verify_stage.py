#!/usr/bin/env python3
"""Strictly verify the staged 2.8 plugin catalog inputs and outputs."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import stat
import sys
import tarfile
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[3]
DEFAULT_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
HEX64 = re.compile(r"^[0-9a-f]{64}$")
MODES = {"0644": 0o644, "0755": 0o755}
SAFE_NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._+-]*$")
SUPPORTED_ARCHES = ("amd64", "arm64")
ENGINES = ("rhvoice", "espeak", "piper", "piper-streaming", "newfon", "espeak-ng", "granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola")
NATIVE_ENGINES = ("rhvoice", "piper", "piper-streaming", "newfon", "espeak-ng", "espeak", "granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola")
ELF_MACHINE = {"amd64": 62, "arm64": 183}
STREAMING_MODEL_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1"
)
STREAMING_MODEL_SOURCE_REVISION = "voicepacks-v1"
STREAMING_MODEL_DATA_BUILD_RECIPE = "piper-streaming-voice-pack-release-v1"
STREAMING_MODEL_DATA_URL_BASE = (
    "https://github.com/Ravino/voicego-engine-piper-streaming/releases/download/voicepacks-v1/"
)
PIPER_MODEL_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1"
)
PIPER_MODEL_SOURCE_REVISION = "voicepacks-v1"
PIPER_MODEL_DATA_BUILD_RECIPE = "piper-model-release-v1"
PIPER_MODEL_ASSET_VERSION = "1.1.0"
PIPER_MODEL_DATA_URL_BASE = (
    "https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/"
)
PIPER_MODEL_IDS = {
    "de_DE-thorsten-medium",
    "en_US-amy-low",
    "en_US-lessac-medium",
    "ru_RU-dmitri-medium",
    "ru_RU-irina-medium",
}


def _streaming_model_expectation(
    language: str, voice: str, *, recommended: bool = False
) -> dict[str, Any]:
    return {
        "kind": "piper_streaming_model",
        "asset_version": "1.0.0",
        "requires_plugin": ">=1.0.0 <2.0.0",
        "min_voicego": "2.8.0",
        "language": language,
        "voice": voice,
        "recommended": recommended,
        "tags": ["model", "piper", "piper-streaming", "streaming", "vits", language],
        "source_url": STREAMING_MODEL_SOURCE_URL,
        "source_revision": STREAMING_MODEL_SOURCE_REVISION,
        "build_recipe": STREAMING_MODEL_DATA_BUILD_RECIPE,
    }


# Model assets keep the classic Piper language/voice stem and upstream
# tts-models provenance; the plugin-level source pin is verified elsewhere.
STREAMING_MODEL_EXPECTED = {
    "piper-streaming-de_DE-thorsten-medium": _streaming_model_expectation(
        "de-DE", "de_DE-thorsten-medium"
    ),
    "piper-streaming-en_US-amy-low": _streaming_model_expectation(
        "en-US", "en_US-amy-low"
    ),
    "piper-streaming-en_US-lessac-medium": _streaming_model_expectation(
        "en-US", "en_US-lessac-medium"
    ),
    "piper-streaming-ru_RU-dmitri-medium": _streaming_model_expectation(
        "ru-RU", "ru_RU-dmitri-medium"
    ),
    "piper-streaming-ru_RU-irina-medium": _streaming_model_expectation(
        "ru-RU", "ru_RU-irina-medium", recommended=True
    ),
}
STREAMING_MODEL_IDS = set(STREAMING_MODEL_EXPECTED)



def normalize_arch(value: str) -> str:
    arch = value.strip()
    if arch == "aarch64":
        arch = "arm64"
    if arch not in SUPPORTED_ARCHES:
        fail(f"unsupported arch {value!r} (want amd64 or arm64)")
    return arch


def parse_arches(values: list[str] | None) -> list[str]:
    if not values:
        return ["amd64"]
    arches: list[str] = []
    for value in values:
        for part in value.split(","):
            if not part.strip():
                continue
            arch = normalize_arch(part)
            if arch not in arches:
                arches.append(arch)
    if not arches:
        fail("no architectures requested")
    return arches


def section_path(stage: Path, section: str, arch: str, arches: list[str]) -> Path:
    per_arch = stage / section / arch
    if per_arch.exists() or len(arches) > 1:
        return per_arch
    return stage / section


def staged_bundle(stage: Path, engine: str, arch: str, arches: list[str]) -> Path:
    return section_path(stage, "bundles", arch, arches) / engine


def staged_sidecar(stage: Path, engine: str, arch: str, arches: list[str]) -> Path:
    return section_path(stage, "host-requirements", arch, arches) / f"{engine}.host-requirements.json"


def staged_espeak_archive(stage: Path, arch: str, arches: list[str]) -> Path:
    espeak_dir = section_path(stage, "espeak", arch, arches)
    archives = sorted(espeak_dir.glob(f"espeak-*-linux-{arch}.tar.gz"))
    if len(archives) != 1:
        fail(f"expected one espeak {arch} archive in {espeak_dir}, got {len(archives)}")
    return archives[0]


def espeak_legacy_layout(stage: Path, arch: str, arches: list[str]) -> bool:
    """True for the frozen pre-1.1.0 staged archive layout (no bundle dir)."""
    if staged_bundle(stage, "espeak", arch, arches).is_dir():
        return False
    return section_path(stage, "espeak", arch, arches).is_dir()


def native_artifact_dir(native_root: Path, engine: str, arch: str) -> Path:
    preferred = native_root / f"native-{engine}-{arch}"
    if preferred.exists():
        return preferred
    legacy = native_root / f"native-{engine}"
    if arch == "amd64" and legacy.exists():
        return legacy
    return preferred


def elf_machine(path: Path, label: str) -> int:
    try:
        with path.open("rb") as fh:
            header = fh.read(20)
    except OSError as exc:
        fail(f"cannot read {label}: {exc}")
    if len(header) < 20 or header[:4] != b"\x7fELF" or header[5] != 1:
        fail(f"{label} is not a little-endian ELF binary")
    return int.from_bytes(header[18:20], "little")


def fail(message: str) -> None:
    print(f"verify_stage: {message}", file=sys.stderr)
    raise SystemExit(1)


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    try:
        with path.open("rb") as fh:
            for chunk in iter(lambda: fh.read(1 << 20), b""):
                digest.update(chunk)
    except OSError as exc:
        fail(f"cannot read {path}: {exc}")
    return digest.hexdigest()


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def check_regular(path: Path, label: str, *, executable: bool = False) -> os.stat_result:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {label} {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label} must be a regular non-symlink file: {path}")
    if st.st_size == 0:
        fail(f"{label} is empty: {path}")
    if executable and not (st.st_mode & 0o111):
        fail(f"{label} is not executable: {path}")
    return st


def read_json(path: Path, label: str) -> dict[str, Any]:
    check_regular(path, label)
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except Exception as exc:
        fail(f"invalid {label} JSON {path}: {exc}")
    if not isinstance(doc, dict):
        fail(f"{label} must be a JSON object: {path}")
    return doc


def safe_rel(name: object, label: str) -> str:
    if not isinstance(name, str) or not name or name.startswith("/") or "\\" in name:
        fail(f"invalid relative path in {label}: {name!r}")
    if any(part in ("", ".", "..") for part in name.split("/")):
        fail(f"unsafe relative path in {label}: {name!r}")
    return name


def check_tree(root: Path, listed: set[str], allowed_extra: set[str], label: str) -> None:
    if root.is_symlink() or not root.is_dir():
        fail(f"missing {label} directory: {root}")
    for current, dirs, files in os.walk(root, topdown=True, followlinks=False):
        cpath = Path(current)
        for d in dirs:
            if (cpath / d).is_symlink():
                fail(f"{label} contains symlinked directory: {cpath / d}")
        for fname in files:
            path = cpath / fname
            rel = path.relative_to(root).as_posix()
            st = path.lstat()
            if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                fail(f"{label} contains non-regular file: {rel}")
            if rel not in listed and rel not in allowed_extra:
                fail(f"{label} contains unlisted file: {rel}")


def validate_manifest_files(
    bundle: Path, doc: dict[str, Any], engine: str, label: str, *, allow_no_size: bool
) -> dict[str, dict]:
    if doc.get("schema_version") != 1:
        fail(f"{label}: schema_version must be 1")
    if doc.get("engine") != engine:
        fail(f"{label}: engine {doc.get('engine')!r} != {engine!r}")
    version = doc.get("plugin_version")
    if not isinstance(version, str) or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
        fail(f"{label}: invalid plugin_version {version!r}")
    files = doc.get("files")
    if not isinstance(files, dict) or not files:
        fail(f"{label}: files must be a non-empty object")
    required = f"voicego-engine-{engine}"
    if required not in files:
        fail(f"{label}: missing {required}")
    out: dict[str, dict] = {}
    for raw_name, entry in files.items():
        name = safe_rel(raw_name, label)
        if not isinstance(entry, dict):
            fail(f"{label}: invalid entry for {name}")
        mode = entry.get("mode")
        if mode not in MODES:
            fail(f"{label}: unsupported mode for {name}: {mode!r}")
        sha = entry.get("sha256")
        if not isinstance(sha, str) or not HEX64.fullmatch(sha):
            fail(f"{label}: invalid sha256 for {name}")
        size = entry.get("size")
        if size is None and allow_no_size:
            pass
        elif isinstance(size, bool) or not isinstance(size, int) or size < 0:
            fail(f"{label}: invalid size for {name}")
        path = bundle.joinpath(*name.split("/"))
        st = check_regular(path, f"{label} file {name}")
        if path.stat().st_mode & 0o777 != MODES[mode]:
            fail(f"{label}: {name} mode differs from manifest")
        if sha256_file(path) != sha or (size is not None and st.st_size != size):
            fail(f"{label}: {name} content differs from manifest")
        if name == required and mode != "0755":
            fail(f"{label}: {required} must have mode 0755")
        out[name] = entry
    return out


def verify_sidecar(path: Path, engine: str, arch: str = "amd64") -> dict[str, Any]:
    doc = read_json(path, f"{engine} host-requirements sidecar")
    if doc.get("os") != "linux" or doc.get("arch") != arch:
        fail(f"{engine} host-requirements must target linux {arch}")
    libc = doc.get("libc")
    if not isinstance(libc, dict) or not isinstance(libc.get("type"), str):
        fail(f"{engine} host-requirements sidecar missing libc")
    if not isinstance(doc.get("bundled_libs"), list):
        fail(f"{engine} host-requirements sidecar missing bundled_libs")
    return doc


def verify_stage_bundles(stage: Path, arches: list[str]) -> dict[str, dict[str, dict[str, Any]]]:
    sidecars: dict[str, dict[str, dict[str, Any]]] = {}
    for arch in arches:
        sidecars[arch] = {}
        for engine in NATIVE_ENGINES:
            if engine == "espeak" and espeak_legacy_layout(stage, arch, arches):
                espeak_dir = section_path(stage, "espeak", arch, arches)
                if espeak_dir.is_symlink() or not espeak_dir.is_dir():
                    fail(f"missing staged espeak {arch} directory: {espeak_dir}")
                archives = sorted(espeak_dir.glob(f"espeak-*-linux-{arch}.tar.gz"))
                if len(archives) != 1:
                    fail(f"expected one espeak {arch} archive in {espeak_dir}, got {len(archives)}")
                archive = archives[0]
                check_regular(archive, f"staged espeak {arch} archive")
                shas = sorted(espeak_dir.glob(f"espeak-*-linux-{arch}.tar.gz.sha256"))
                if len(shas) != 1 or shas[0].name != archive.name + ".sha256":
                    fail(f"staged espeak {arch} archive sidecar is missing or mismatched")
                check_regular(shas[0], f"staged espeak {arch} sidecar")
                digest = sha256_file(archive)
                if shas[0].read_bytes() != f"{digest}  {archive.name}\n".encode("ascii"):
                    fail(f"staged espeak {arch} sidecar does not match archive")
                allowed = {archive.name, shas[0].name}
                for child in espeak_dir.iterdir():
                    if child.name not in allowed:
                        fail(f"unexpected staged espeak {arch} file: {child.name}")
                sidecars[arch]["espeak"] = verify_sidecar(
                    staged_sidecar(stage, "espeak", arch, arches), "espeak", arch
                )
                continue
            bundle = staged_bundle(stage, engine, arch, arches)
            manifest = read_json(bundle / "manifest.json", f"{engine} {arch} staged manifest")
            listed = validate_manifest_files(
                bundle, manifest, engine, f"{engine} {arch} staged manifest", allow_no_size=True
            )
            check_tree(bundle, set(listed), {"manifest.json"}, f"{engine} {arch} staged bundle")
            if (bundle / "plugin.json").exists():
                fail(f"{engine} {arch} staged bundle must not contain schema-2 plugin.json")
            sidecar = staged_sidecar(stage, engine, arch, arches)
            sidecars[arch][engine] = verify_sidecar(sidecar, engine, arch)
    return sidecars

def verify_cli(stage: Path, arches: list[str]) -> None:
    for arch in arches:
        cli_dir = section_path(stage, "cli", arch, arches)
        for name in ("voicego", "voicegod"):
            path = cli_dir / name
            check_regular(path, f"staged {arch} {name}", executable=True)
            machine = elf_machine(path, f"staged {arch} {name}")
            if machine != ELF_MACHINE[arch]:
                fail(
                    f"staged {arch} {name} ELF machine {machine} != expected "
                    f"{ELF_MACHINE[arch]}"
                )

def verify_data_assets(stage: Path) -> dict[str, list[dict[str, Any]]]:
    result: dict[str, list[dict[str, Any]]] = {}
    expected_recipes = {
        "rhvoice": (
            ("rhvoice-voice-pack-release-v1", "rhvoice-data-build-v1"),
            "rhvoice-data-manifest.json",
        ),
        "espeak": (
            ("espeak-voice-pack-release-v1", "espeak-classic-data-build-v1"),
            "espeak-data-manifest.json",
        ),
        "espeak-ng": ("espeak-ng-data-build-v1", "espeak-ng-data-manifest.json"),
        "granit": ("granit-voice-pack-release-v1", "granit-voice-data-manifest.json"),
        "lumen": ("lumen-voice-pack-release-v1", "lumen-voice-data-manifest.json"),
        "vesper": ("vesper-voice-pack-release-v1", "vesper-voice-data-manifest.json"),
        "zarya": ("zarya-voice-pack-release-v1", "zarya-voice-data-manifest.json"),
        "kadet": ("kadet-voice-pack-release-v1", "kadet-voice-data-manifest.json"),
        "largo": ("largo-voice-pack-release-v1", "largo-voice-data-manifest.json"),
        "tremola": ("tremola-voice-pack-release-v1", "tremola-voice-data-manifest.json"),
        "piper": (PIPER_MODEL_DATA_BUILD_RECIPE, "piper-data-manifest.json"),
        "piper-streaming": (
            STREAMING_MODEL_DATA_BUILD_RECIPE,
            "piper-streaming-data-manifest.json",
        ),
    }
    optional_recipes = {
        "newfon": ("newfon-rulex-data-build-v1", "newfon-rulex-data-manifest.json"),
    }
    for engine, spec in optional_recipes.items():
        if (stage / "data-assets" / engine).is_dir():
            expected_recipes[engine] = spec
    for engine, (recipe, manifest_name) in expected_recipes.items():
        allowed_recipes = (recipe,) if isinstance(recipe, str) else tuple(recipe)
        root = stage / "data-assets" / engine
        manifest = read_json(root / manifest_name, f"{engine} data manifest")
        if manifest.get("schema_version") != 1:
            fail(f"{engine} data manifest schema_version must be 1")
        actual_recipe = manifest.get("recipe", manifest.get("build_recipe"))
        if actual_recipe not in allowed_recipes:
            fail(f"{engine} data manifest recipe mismatch")
        if engine == "piper":
            if manifest.get("source_url") != PIPER_MODEL_SOURCE_URL:
                fail("piper data manifest source_url mismatch")
            if manifest.get("source_revision") != PIPER_MODEL_SOURCE_REVISION:
                fail("piper data manifest source_revision mismatch")
        if engine == "piper-streaming":
            if manifest.get("source_url") != STREAMING_MODEL_SOURCE_URL:
                fail("piper-streaming data manifest source_url mismatch")
            if manifest.get("source_revision") != STREAMING_MODEL_SOURCE_REVISION:
                fail("piper-streaming data manifest source_revision mismatch")
        if manifest.get("dry_run") is True:
            fail(f"{engine} data manifest is a dry-run preview")
        assets = manifest.get("assets")
        if not isinstance(assets, list) or not assets:
            fail(f"{engine} data manifest has no assets")
        allowed = {manifest_name}
        checked: list[dict[str, Any]] = []
        seen_ids: set[str] = set()
        for asset in assets:
            if not isinstance(asset, dict):
                fail(f"{engine} data manifest asset must be an object")
            asset_id = asset.get("id")
            asset_version = asset.get("asset_version")
            if not isinstance(asset_id, str) or not SAFE_NAME.fullmatch(asset_id):
                fail(f"{engine} data manifest asset id is invalid: {asset_id!r}")
            if asset_id in seen_ids:
                fail(f"{engine} data manifest duplicates asset id {asset_id!r}")
            seen_ids.add(asset_id)
            if not isinstance(asset_version, str) or not re.fullmatch(
                r"[0-9]+\.[0-9]+\.[0-9]+", asset_version
            ):
                fail(f"{engine} data manifest asset {asset_id} has invalid asset_version")
            archive = safe_rel(asset.get("archive"), f"{engine} data manifest")
            expected_archive = f"{asset_id}-{asset_version}.tar.gz"
            if archive != expected_archive or not SAFE_NAME.fullmatch(archive):
                fail(
                    f"{engine} data manifest archive {archive!r} != {expected_archive!r}"
                )
            sha = asset.get("sha256")
            size = asset.get("size")
            if not isinstance(sha, str) or not HEX64.fullmatch(sha):
                fail(f"{engine} data asset {archive}: invalid sha256")
            if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
                fail(f"{engine} data asset {archive}: invalid size")
            if engine == "piper":
                expected_url = f"{PIPER_MODEL_DATA_URL_BASE}{archive}"
                if asset.get("url") != expected_url:
                    fail(
                        f"piper data manifest asset {asset_id} url "
                        f"{asset.get('url')!r} != {expected_url!r}"
                    )
                if asset.get("build_recipe") != PIPER_MODEL_DATA_BUILD_RECIPE:
                    fail(f"piper data manifest asset {asset_id} build_recipe mismatch")
                if asset.get("source_url") != PIPER_MODEL_SOURCE_URL or asset.get(
                    "source_revision"
                ) != PIPER_MODEL_SOURCE_REVISION:
                    fail(f"piper data manifest asset {asset_id} source provenance mismatch")
            elif engine == "piper-streaming":
                expected_url = f"{STREAMING_MODEL_DATA_URL_BASE}{archive}"
                asset_url = asset.get("url")
                if asset_url is not None and asset_url != expected_url:
                    fail(
                        f"piper-streaming data manifest asset {asset_id} url "
                        f"{asset_url!r} != {expected_url!r}"
                    )
                if asset.get("build_recipe") != STREAMING_MODEL_DATA_BUILD_RECIPE:
                    fail(
                        f"piper-streaming data manifest asset {asset_id} "
                        "build_recipe mismatch"
                    )
                if asset.get("source_url") != STREAMING_MODEL_SOURCE_URL or asset.get(
                    "source_revision"
                ) != STREAMING_MODEL_SOURCE_REVISION:
                    fail(
                        f"piper-streaming data manifest asset {asset_id} "
                        "source provenance mismatch"
                    )
            else:
                path = root / archive
                st = check_regular(path, f"{engine} data archive {archive}")
                if st.st_size != size or sha256_file(path) != sha:
                    fail(f"{engine} data archive mismatch: {archive}")
                allowed.add(archive)
                if engine in ("granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola") or (
                    engine == "espeak" and actual_recipe == "espeak-voice-pack-release-v1"
                ) or (
                    engine == "rhvoice" and actual_recipe == "rhvoice-voice-pack-release-v1"
                ):
                    sidecar = archive + ".sha256"
                    sidecar_path = root / sidecar
                    check_regular(sidecar_path, f"{engine} data sidecar {sidecar}")
                    if sidecar_path.read_bytes() != f"{sha}  {archive}\n".encode("ascii"):
                        fail(f"{engine} data sidecar mismatch: {sidecar}")
                    allowed.add(sidecar)
            checked.append(asset)
        if engine == "espeak" and seen_ids != {"espeak-data"}:
            fail("espeak data manifest must contain only espeak-data")
        if engine == "espeak-ng" and seen_ids != {"espeak-ng-data"}:
            fail("espeak-ng data manifest must contain only espeak-ng-data")
        if engine == "piper-streaming" and seen_ids != STREAMING_MODEL_IDS:
            fail(
                "piper-streaming data manifest ids "
                f"{sorted(seen_ids)} != {sorted(STREAMING_MODEL_IDS)}"
            )
        if engine == "newfon" and seen_ids != {"newfon-rulex-data"}:
            fail("newfon data manifest must contain only newfon-rulex-data")
        if engine == "granit" and seen_ids != {
            "granit-voice-miron16ct",
            "granit-voice-miron16",
            "granit-voice-miron11",
        }:
            fail("granit data manifest must contain exactly the three Miron voice packs")
        if engine == "lumen" and seen_ids != {
            "lumen-voice-yar", "lumen-voice-yar_premium",
            "lumen-voice-kira", "lumen-voice-kira_premium",
            "lumen-voice-mila", "lumen-voice-mila_premium",
        }:
            fail("lumen data manifest must contain exactly the six Lumen voice packs")
        if engine == "vesper" and seen_ids != {"vesper-voice-mark", "vesper-voice-taya"}:
            fail("vesper data manifest must contain exactly the two Vesper voice packs")
        if engine == "zarya" and seen_ids != {"zarya-voice-sonya"}:
            fail("zarya data manifest must contain exactly the Sonya voice pack")
        if engine == "kadet" and seen_ids != {"kadet-voice-egor"}:
            fail("kadet data manifest must contain exactly the Egor voice pack")
        if engine == "largo" and seen_ids != {"largo-voice-lina", "largo-voice-dan"}:
            fail("largo data manifest must contain exactly the Lina and Dan voice packs")
        if engine == "tremola" and seen_ids != {"tremola-voice-full"}:
            fail("tremola data manifest must contain exactly the full voice pack")
        if engine == "piper" and seen_ids != PIPER_MODEL_IDS:
            fail("piper data manifest ids " f"{sorted(seen_ids)} != {sorted(PIPER_MODEL_IDS)}")
        if engine == "rhvoice" and not any(
            aid.startswith("rhvoice-voice-") for aid in seen_ids
        ):
            fail("rhvoice data manifest contains no rhvoice-voice-* asset")
        if engine == "rhvoice" and "rhvoice-lang-ru" not in seen_ids:
            fail("rhvoice data manifest is missing rhvoice-lang-ru")
        for child in root.iterdir():
            if child.name not in allowed:
                fail(f"unexpected {engine} data asset file: {child.name}")
        result[engine] = checked
    return result


def verify_piper_models(stage: Path, lock: Path) -> list[dict[str, Any]]:
    doc = read_json(lock, "upstream lock")
    entries = doc.get("entries")
    if not isinstance(entries, list):
        fail("upstream lock entries must be a list")
    matches = [
        e for e in entries if isinstance(e, dict) and e.get("id") == "piper-voice-packs"
    ]
    if len(matches) != 1:
        fail("upstream lock must contain exactly one piper-voice-packs entry")
    artifacts = matches[0].get("expected_artifacts")
    if not isinstance(artifacts, list) or not artifacts:
        fail("piper-voice-packs lock entry has no expected_artifacts")
    root = stage / "smoke-assets" / "piper"
    if root.is_symlink() or not root.is_dir():
        fail(f"missing staged piper smoke models directory: {root}")
    checked: list[dict[str, Any]] = []
    allowed: set[str] = set()
    for artifact in artifacts:
        if not isinstance(artifact, dict):
            fail("piper-voice-packs artifact must be an object")
        url = artifact.get("url")
        sha = artifact.get("sha256")
        size = artifact.get("size")
        if not isinstance(url, str) or not isinstance(sha, str) or not HEX64.fullmatch(sha):
            fail("piper-voice-packs artifact has invalid url/sha256")
        name = url.rsplit("/", 1)[-1]
        archive = artifact.get("archive", name)
        if archive != name:
            fail(f"piper-voice-packs artifact archive mismatch: {archive!r} != {name!r}")
        if not re.fullmatch(
            r"[a-z]{2}_[A-Z]{2}-[A-Za-z0-9_]+-(?:low|medium|high)"
            r"-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz",
            name,
        ):
            fail(f"piper-voice-packs artifact has unsafe name: {name!r}")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            fail(f"piper-voice-packs artifact {name} has invalid size")
        allowed.add(name)
        path = root / name
        if not path.exists() and not path.is_symlink():
            checked.append(artifact)
            continue
        st = check_regular(path, f"piper smoke model {name}")
        if st.st_size != size or sha256_file(path) != sha:
            fail(f"piper smoke model mismatch: {name}")
        checked.append(artifact)
    present = False
    for child in root.iterdir():
        if child.name not in allowed:
            fail(f"unexpected piper smoke model file: {child.name}")
        present = True
    if not present:
        fail(f"missing staged piper smoke models in {root}")
    return checked

def verify_streaming_model_assets(streaming_models: object) -> None:
    if not isinstance(streaming_models, list):
        fail("catalog piper-streaming has no model assets")
    streaming_by_id = {
        a.get("id"): a for a in streaming_models if isinstance(a, dict)
    }
    if set(streaming_by_id) != STREAMING_MODEL_IDS:
        fail(
            f"catalog piper-streaming model asset ids {sorted(streaming_by_id)} "
            f"!= {sorted(STREAMING_MODEL_IDS)}"
        )
    for model_id, expected in STREAMING_MODEL_EXPECTED.items():
        item = streaming_by_id[model_id]
        if item.get("kind") != expected["kind"]:
            fail(f"catalog {model_id} kind must be {expected['kind']}")
        if item.get("asset_version") != expected["asset_version"]:
            fail(
                f"catalog {model_id} asset_version must be "
                f"{expected['asset_version']}"
            )
        if item.get("requires_plugin") != expected["requires_plugin"]:
            fail(f"catalog {model_id} requires_plugin mismatch")
        if item.get("min_voicego") != expected["min_voicego"]:
            fail(
                f"catalog {model_id} min_voicego must be {expected['min_voicego']}"
            )
        if (
            item.get("language") != expected["language"]
            or item.get("voice") != expected["voice"]
        ):
            fail(f"catalog {model_id} language/voice mismatch")
        if item.get("source_url") != expected["source_url"]:
            fail(f"catalog {model_id} source_url mismatch")
        if item.get("source_revision") != expected["source_revision"]:
            fail(f"catalog {model_id} source_revision mismatch")
        if item.get("build_recipe") != expected["build_recipe"]:
            fail(f"catalog {model_id} build_recipe mismatch")
        if item.get("tags") != expected["tags"]:
            fail(f"catalog {model_id} tags mismatch")
        if item.get("recommended") is not expected["recommended"]:
            fail(
                f"catalog {model_id} recommended must be {expected['recommended']}"
            )


def lock_entry_artifacts(lock: Path, entry_id: str) -> list[dict[str, Any]]:
    doc = read_json(lock, "upstream lock")
    entries = doc.get("entries")
    if not isinstance(entries, list):
        fail("upstream lock entries must be a list")
    matches = [
        e for e in entries if isinstance(e, dict) and e.get("id") == entry_id
    ]
    if len(matches) != 1:
        fail(f"upstream lock must contain exactly one {entry_id} entry")
    artifacts = matches[0].get("expected_artifacts")
    if not isinstance(artifacts, list) or not artifacts:
        fail(f"{entry_id} lock entry has no expected_artifacts")
    return artifacts


def verify_catalog(
    stage: Path,
    catalog: Path,
    arches: list[str],
    sidecars: dict[str, dict[str, dict[str, Any]]],
    data_assets: dict[str, list[dict[str, Any]]],
    piper_artifacts: list[dict[str, Any]],
    *,
    signed: bool,
    allow_file_urls: bool,
    streaming_artifacts: list[dict[str, Any]] | None = None,
) -> set[str]:
    if catalog.is_symlink() or not catalog.is_dir():
        fail(f"missing catalog directory: {catalog}")
    index = read_json(catalog / "plugin-index-v2.json", "catalog index")
    if index.get("schema_version") != 2:
        fail("catalog schema_version must be 2")
    if index.get("asset_contract_version") != 1:
        fail("catalog asset_contract_version must be 1")
    if index.get("requires_manifest_schema") != 2:
        fail("catalog requires_manifest_schema must be 2")
    v1 = sorted(catalog.glob("plugin-index.json*"))
    if v1:
        fail(f"catalog unexpectedly contains frozen v1 files: {[p.name for p in v1]}")
    if signed:
        check_regular(catalog / "plugin-index-v2.json.sig", "catalog signature")
        check_regular(catalog / "SHA256SUMS", "catalog SHA256SUMS")
    else:
        if (catalog / "plugin-index-v2.json.sig").exists():
            fail("unsigned catalog unexpectedly contains a signature")
        if (catalog / "SHA256SUMS").exists():
            fail("unsigned catalog unexpectedly contains SHA256SUMS")

    allowed_files: set[str] = {"plugin-index-v2.json"}
    if signed:
        allowed_files.update({"plugin-index-v2.json.sig", "SHA256SUMS"})

    plugins = index.get("plugins")
    if not isinstance(plugins, dict) or set(plugins) != set(ENGINES):
        fail(f"catalog plugins must be exactly {sorted(ENGINES)}")

    expected_versions: dict[str, str] = {}
    for engine in NATIVE_ENGINES:
        versions: set[str] = set()
        for arch in arches:
            if engine == "espeak" and espeak_legacy_layout(stage, arch, arches):
                archive = staged_espeak_archive(stage, arch, arches)
                m = re.fullmatch(
                    rf"espeak-([0-9]+\.[0-9]+\.[0-9]+)-linux-{re.escape(arch)}\.tar\.gz",
                    archive.name,
                )
                if not m:
                    fail(f"unexpected espeak archive name: {archive.name}")
                versions.add(m.group(1))
                continue
            manifest = read_json(
                staged_bundle(stage, engine, arch, arches) / "manifest.json",
                f"{engine} {arch} manifest",
            )
            version = manifest.get("plugin_version")
            if not isinstance(version, str):
                fail(f"{engine} {arch} manifest has invalid plugin_version")
            versions.add(version)
        if len(versions) != 1:
            fail(f"{engine} staged plugin versions differ across arches: {sorted(versions)}")
        expected_versions[engine] = next(iter(versions))

    def check_url(url: object, name: str) -> None:
        if not isinstance(url, str) or not url:
            fail(f"asset {name} has missing url")
        if allow_file_urls:
            ok = url.startswith(("https://", "http://127.0.0.1/", "file://"))
        else:
            ok = url.startswith(("https://", "http://127.0.0.1/"))
        if not ok:
            fail(f"asset {name} has unsupported url scheme: {url}")
        if url.rsplit("/", 1)[-1] != name:
            fail(f"asset {name} url basename mismatch: {url}")

    declared: set[str] = set()
    for engine in ENGINES:
        plugin = plugins[engine]
        if not isinstance(plugin, dict):
            fail(f"catalog plugin {engine} must be an object")
        versions = plugin.get("versions")
        if not isinstance(versions, dict) or set(versions) != {expected_versions[engine]}:
            fail(
                f"catalog {engine} versions {sorted(versions) if isinstance(versions, dict) else versions!r} "
                f"!= staged {expected_versions[engine]!r}"
            )
        version_doc = versions[expected_versions[engine]]
        if not isinstance(version_doc, dict):
            fail(f"catalog {engine} version entry must be an object")
        if engine == "granit":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog granit min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 3:
                fail("catalog granit must expose the three Miron voice-pack assets")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog granit version must carry config_schema")
        if engine == "lumen":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog lumen min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 6:
                fail("catalog lumen must expose the six Lumen voice-pack assets")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog lumen version must carry config_schema")
        if engine == "vesper":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog vesper min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 2:
                fail("catalog vesper must expose the two Vesper voice-pack assets")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog vesper version must carry config_schema")
        if engine == "zarya":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog zarya min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 1:
                fail("catalog zarya must expose the Sonya voice-pack asset")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog zarya version must carry config_schema")
        if engine == "kadet":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog kadet min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 1:
                fail("catalog kadet must expose the Egor voice-pack asset")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog kadet version must carry config_schema")
        if engine == "largo":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog largo min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 2:
                fail("catalog largo must expose the Lina and Dan voice-pack assets")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog largo version must carry config_schema")
        if engine == "tremola":
            if version_doc.get("min_voicego") != "2.8.1":
                fail("catalog tremola min_voicego must be 2.8.1")
            if not isinstance(plugin.get("assets"), list) or len(plugin["assets"]) != 1:
                fail("catalog tremola must expose the full voice-pack asset")
            if not isinstance(version_doc.get("config_schema"), dict):
                fail("catalog tremola version must carry config_schema")
        assets = version_doc.get("assets")
        if not isinstance(assets, list) or len(assets) != len(arches):
            fail(
                f"catalog {engine} version must contain {len(arches)} bundle asset(s), "
                f"got {len(assets) if isinstance(assets, list) else assets!r}"
            )
        by_arch: dict[str, dict[str, Any]] = {}
        for asset in assets:
            if not isinstance(asset, dict):
                fail(f"catalog {engine} bundle asset must be an object")
            asset_arch = asset.get("arch")
            if asset.get("variant") != "bundled" or asset.get("os") != "linux":
                fail(f"catalog {engine} bundle asset variant/os mismatch")
            if asset_arch not in arches:
                fail(f"catalog {engine} bundle asset arch {asset_arch!r} is not staged")
            if asset_arch in by_arch:
                fail(f"catalog {engine} has duplicate bundle assets for {asset_arch}")
            by_arch[asset_arch] = asset
        if set(by_arch) != set(arches):
            fail(
                f"catalog {engine} bundle asset arches {sorted(by_arch)} != {sorted(arches)}"
            )

        for arch in arches:
            asset = by_arch[arch]
            host = asset.get("host_requirements")
            if not isinstance(host, dict):
                fail(f"catalog {engine} {arch} bundle asset is missing host_requirements")
            if host != sidecars[arch][engine]:
                fail(
                    f"catalog {engine} {arch} host_requirements differs from staged sidecar"
                )
            name = f"{engine}-{expected_versions[engine]}-linux-{arch}.tar.gz"
            check_url(asset.get("url"), name)
            sha = asset.get("sha256")
            size = asset.get("size")
            if not isinstance(sha, str) or not HEX64.fullmatch(sha):
                fail(f"catalog {engine} {arch} bundle asset has invalid sha256")
            if isinstance(size, bool) or not isinstance(size, int) or size < 0:
                fail(f"catalog {engine} {arch} bundle asset has invalid size")
            path = catalog / name
            st = check_regular(path, f"catalog {engine} {arch} archive")
            if st.st_size != size or sha256_file(path) != sha:
                fail(f"catalog {engine} {arch} archive mismatch: {name}")
            try:
                with tarfile.open(path, "r:gz") as tf:
                    member_names = tf.getnames()
            except (OSError, tarfile.TarError) as exc:
                fail(f"cannot inspect catalog {engine} {arch} archive: {exc}")
            if member_names.count("plugin.json") != 1:
                fail(f"catalog {engine} {arch} archive must contain one plugin.json")
            has_signature = member_names.count("plugin.json.sig")
            if signed:
                if has_signature != 1:
                    fail(f"signed catalog {engine} {arch} archive is missing plugin.json.sig")
            else:
                if has_signature != 0:
                    fail(
                        f"unsigned catalog {engine} {arch} archive unexpectedly contains "
                        "plugin.json.sig"
                    )
                if engine == "espeak" and espeak_legacy_layout(stage, arch, arches):
                    staged_archive = staged_espeak_archive(stage, arch, arches)
                    if path.read_bytes() != staged_archive.read_bytes():
                        fail(
                            f"catalog espeak {arch} archive differs from staged espeak archive"
                        )
            sidecar = catalog / (name + ".sha256")
            check_regular(sidecar, f"catalog {engine} {arch} sidecar")
            if sidecar.read_bytes() != f"{sha}  {name}\n".encode("ascii"):
                fail(f"catalog {engine} {arch} sidecar mismatch: {name}.sha256")
            declared.add(name)
            allowed_files.update({name, name + ".sha256"})

    def find_plugin_asset(engine: str, asset_id: str) -> dict[str, Any]:
        assets = plugins[engine].get("assets")
        if not isinstance(assets, list):
            fail(f"catalog {engine} has no data assets list")
        for item in assets:
            if isinstance(item, dict) and item.get("id") == asset_id:
                return item
        fail(f"catalog {engine} is missing data asset {asset_id}")
        raise AssertionError

    for engine, assets in data_assets.items():
        if engine in ("piper", "piper-streaming"):
            continue
        catalog_assets = plugins[engine].get("assets")
        if not isinstance(catalog_assets, list) or len(catalog_assets) != len(assets):
            fail(f"catalog {engine} data asset count differs from staged manifest")
        for expected in assets:
            asset_id = expected.get("id")
            item = find_plugin_asset(engine, asset_id)
            artifacts = item.get("artifacts")
            if not isinstance(artifacts, list) or len(artifacts) != 1:
                fail(f"catalog {engine} asset {asset_id} must have one artifact")
            art = artifacts[0]
            archive = expected["archive"]
            check_url(art.get("url"), archive)
            if art.get("sha256") != expected["sha256"] or art.get("size") != expected["size"]:
                fail(f"catalog {engine} asset {asset_id} artifact differs from data manifest")
            expected_recommended = asset_id in {
                "rhvoice-lang-ru",
                "rhvoice-voice-irina",
                "espeak-data",
                "espeak-ng-data",
                "piper-streaming-ru_RU-irina-medium",
                "granit-voice-miron16ct",
                "granit-voice-miron16",
                "granit-voice-miron11",
                "lumen-voice-yar",
                "lumen-voice-yar_premium",
                "lumen-voice-kira",
                "lumen-voice-kira_premium",
                "lumen-voice-mila",
                "lumen-voice-mila_premium",
                "vesper-voice-mark",
                "vesper-voice-taya",
                "zarya-voice-sonya",
                "kadet-voice-egor",
                "largo-voice-lina",
                "largo-voice-dan",
                "tremola-voice-full",
            }
            if item.get("recommended") is not expected_recommended:
                fail(
                    f"catalog {engine} asset {asset_id} recommended must be "
                    f"{expected_recommended}"
                )
            expected_min_voicego = (
                "2.8.1"
                if engine in ("newfon", "espeak-ng", "granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola")
                else "2.8.0"
            )
            if item.get("min_voicego") != expected_min_voicego:
                fail(
                    f"catalog {engine} asset {asset_id} min_voicego must be "
                    f"{expected_min_voicego}"
                )
            path = catalog / archive
            st = check_regular(path, f"catalog data archive {archive}")
            if st.st_size != expected["size"] or sha256_file(path) != expected["sha256"]:
                fail(f"catalog data archive mismatch: {archive}")
            sidecar = catalog / (archive + ".sha256")
            check_regular(sidecar, f"catalog data sidecar {archive}")
            if sidecar.read_bytes() != f"{expected['sha256']}  {archive}\n".encode("ascii"):
                fail(f"catalog data sidecar mismatch: {archive}.sha256")
            declared.add(archive)
            allowed_files.update({archive, archive + ".sha256"})

    lang = find_plugin_asset("rhvoice", "rhvoice-lang-ru")
    if lang.get("kind") != "language" or lang.get("language") != "ru":
        fail("catalog rhvoice-lang-ru metadata mismatch")
    irina = find_plugin_asset("rhvoice", "rhvoice-voice-irina")
    if irina.get("kind") != "voice" or irina.get("voice") != "Irina":
        fail("catalog rhvoice-voice-irina metadata mismatch")
    espeak_data = find_plugin_asset("espeak", "espeak-data")
    if espeak_data.get("kind") != "data":
        fail("catalog espeak-data metadata mismatch")
    espeak_ng_data = find_plugin_asset("espeak-ng", "espeak-ng-data")
    if espeak_ng_data.get("kind") != "data":
        fail("catalog espeak-ng-data metadata mismatch")

    verify_streaming_model_assets(plugins["piper-streaming"].get("assets"))

    catalog_models = plugins["piper"].get("assets")
    if not isinstance(catalog_models, list):
        fail("catalog piper has no model assets")
    by_id = {a.get("id"): a for a in catalog_models if isinstance(a, dict)}
    expected_ids = {
        "ru_RU-irina-medium",
        "en_US-amy-low",
        "en_US-lessac-medium",
        "ru_RU-dmitri-medium",
        "de_DE-thorsten-medium",
    }
    if set(by_id) != expected_ids:
        fail(f"catalog piper model asset ids {sorted(by_id)} != {sorted(expected_ids)}")
    if by_id["ru_RU-irina-medium"].get("recommended") is not True:
        fail("catalog piper ru_RU-irina-medium must be recommended")
    lock_by_id = {a.get("id"): a for a in piper_artifacts if isinstance(a, dict)}
    external_digests: dict[str, str] = {}
    for model_id, item in by_id.items():
        artifacts = item.get("artifacts")
        if not isinstance(artifacts, list) or len(artifacts) != 1:
            fail(f"catalog piper model {model_id} must have one artifact")
        art = artifacts[0]
        pinned = lock_by_id.get(model_id)
        if pinned is None:
            fail(f"catalog piper model {model_id} is not pinned in the lock")
        archive = pinned.get("archive") or pinned["url"].rsplit("/", 1)[-1]
        check_url(art.get("url"), archive)
        if art.get("sha256") != pinned["sha256"] or art.get("size") != pinned["size"]:
            fail(f"catalog piper model {model_id} differs from lock pin")
        if item.get("asset_version") != PIPER_MODEL_ASSET_VERSION:
            fail(f"catalog piper model {model_id} asset_version mismatch")
        if item.get("kind") != "model" or item.get("language") is None or item.get("voice") != model_id:
            fail(f"catalog piper model {model_id} metadata mismatch")
        if item.get("source_url") != PIPER_MODEL_SOURCE_URL:
            fail(f"catalog piper model {model_id} source_url mismatch")
        if item.get("source_revision") != PIPER_MODEL_SOURCE_REVISION:
            fail(f"catalog piper model {model_id} source_revision mismatch")
        if item.get("build_recipe") != PIPER_MODEL_DATA_BUILD_RECIPE:
            fail(f"catalog piper model {model_id} build_recipe mismatch")
        digest = art.get("sha256")
        if isinstance(digest, str):
            external_digests[archive] = digest
            sidecar = f"{digest}  {archive}\n".encode("ascii")
            external_digests[archive + ".sha256"] = sha256_bytes(sidecar)
    if streaming_artifacts is not None:
        streaming_by_id = {
            a.get("id"): a
            for a in plugins["piper-streaming"].get("assets") or []
            if isinstance(a, dict)
        }
        lock_streaming = {
            a.get("id"): a for a in streaming_artifacts if isinstance(a, dict)
        }
        for model_id, item in streaming_by_id.items():
            artifacts = item.get("artifacts")
            if not isinstance(artifacts, list) or len(artifacts) != 1:
                fail(f"catalog {model_id} must have one artifact")
            art = artifacts[0]
            pinned = lock_streaming.get(model_id)
            if pinned is None:
                fail(f"catalog {model_id} is not pinned in the lock")
            archive = pinned.get("archive") or pinned["url"].rsplit("/", 1)[-1]
            check_url(art.get("url"), archive)
            if art.get("sha256") != pinned["sha256"] or art.get("size") != pinned["size"]:
                fail(f"catalog {model_id} differs from lock pin")
            digest = art.get("sha256")
            if isinstance(digest, str):
                external_digests[archive] = digest
                sidecar = f"{digest}  {archive}\n".encode("ascii")
                external_digests[archive + ".sha256"] = sha256_bytes(sidecar)
    # Model archives are hosted on the external engine release and are not
    # part of the catalog release file set; SHA256SUMS still covers them.
    for name in sorted(external_digests):
        if name in declared or name in allowed_files:
            fail(f"unexpected model archive in catalog file set: {name}")

    for child in sorted(catalog.iterdir()):
        check_regular(child, "catalog entry")
        if child.name not in allowed_files:
            fail(f"unexpected catalog file: {child.name}")

    if signed:
        try:
            lines = (catalog / "SHA256SUMS").read_text(encoding="ascii").splitlines()
        except UnicodeDecodeError as exc:
            fail(f"catalog SHA256SUMS is not ASCII: {exc}")
        recorded: dict[str, str] = {}
        allowed_sums = (allowed_files - {"SHA256SUMS"}) | set(external_digests)
        for line in lines:
            m = re.fullmatch(r"([0-9a-f]{64})  ([A-Za-z0-9][A-Za-z0-9._+-]*)", line)
            if not m:
                fail(f"catalog SHA256SUMS invalid line: {line!r}")
            digest, name = m.groups()
            if name in recorded or name == "SHA256SUMS" or name not in allowed_sums:
                fail(f"catalog SHA256SUMS invalid or duplicate entry: {name!r}")
            recorded[name] = digest
            if name in external_digests:
                if external_digests[name] != digest:
                    fail(f"catalog SHA256SUMS external digest mismatch: {name}")
            elif sha256_file(catalog / name) != digest:
                fail(f"catalog SHA256SUMS digest mismatch: {name}")
        expected = allowed_sums
        if set(recorded) != expected:
            fail(
                "catalog SHA256SUMS coverage mismatch: "
                f"missing={sorted(expected - set(recorded))} extra={sorted(set(recorded) - expected)}"
            )
    return allowed_files

def verify_native_root(
    stage: Path,
    native_root: Path,
    arches: list[str],
    sidecars: dict[str, dict[str, dict[str, Any]]],
) -> None:
    for arch in arches:
        for engine in ENGINES:
            art = native_artifact_dir(native_root, engine, arch)
            if art.is_symlink() or not art.is_dir():
                fail(f"missing native artifact directory: {art}")
            bundle = art / f"{engine}-bundle"
            legacy_espeak = (
                engine == "espeak"
                and not bundle.is_dir()
                and espeak_legacy_layout(stage, arch, arches)
            )
            if not legacy_espeak and (bundle.is_symlink() or not bundle.is_dir()):
                fail(f"missing native bundle directory: {bundle}")
            host = read_json(
                art / f"{engine}.host-requirements.json",
                f"{engine} {arch} native host-requirements sidecar",
            )
            if host != sidecars[arch][engine]:
                fail(
                    f"{engine} {arch} staged host-requirements differs from native sidecar"
                )
            for name in (f"{engine}.elf-report.json", f"{engine}.smoke.txt"):
                check_regular(art / name, f"{engine} {arch} native {name}")
            archives = sorted(art.glob(f"{engine}-*-linux-{arch}.tar.gz"))
            if len(archives) != 1:
                fail(
                    f"expected one native {engine} {arch} archive in {art}, "
                    f"got {len(archives)}"
                )
            archive = archives[0]
            check_regular(archive, f"{engine} {arch} native archive")
            native_sha = art / (archive.name + ".sha256")
            check_regular(native_sha, f"{engine} {arch} native archive sidecar")
            digest = sha256_file(archive)
            if native_sha.read_bytes() != f"{digest}  {archive.name}\n".encode("ascii"):
                fail(f"{engine} {arch} native archive sidecar mismatch")

            if legacy_espeak:
                stage_archive = staged_espeak_archive(stage, arch, arches)
                if stage_archive.name != archive.name or sha256_file(stage_archive) != digest:
                    fail(f"staged espeak {arch} archive differs from native espeak archive")
                continue

            staged_plugin_bundle = staged_bundle(stage, engine, arch, arches)
            if (bundle / "plugin.json").exists():
                plugin = read_json(
                    bundle / "plugin.json", f"{engine} {arch} native plugin.json"
                )
                if plugin.get("schema_version") != 2:
                    fail(f"{engine} {arch} native plugin.json schema_version must be 2")
                listed = plugin.get("files")
                if not isinstance(listed, dict) or not listed:
                    fail(f"{engine} {arch} native plugin.json files must be non-empty")
                check_tree(bundle, set(listed), {"plugin.json"}, f"{engine} {arch} native bundle")
                staged_manifest = read_json(
                    staged_plugin_bundle / "manifest.json",
                    f"{engine} {arch} staged manifest",
                )
                staged_listed = staged_manifest.get("files")
                if not isinstance(staged_listed, dict) or set(staged_listed) != set(listed):
                    fail(f"{engine} {arch} staged bundle file set differs from native plugin.json")
                for name, entry in listed.items():
                    safe_rel(name, f"{engine} {arch} native plugin.json")
                    path = bundle.joinpath(*name.split("/"))
                    checked = check_regular(path, f"{engine} {arch} native file {name}")
                    sha = entry.get("sha256")
                    size = entry.get("size")
                    mode = entry.get("mode")
                    if not isinstance(sha, str) or sha256_file(path) != sha:
                        fail(f"{engine} {arch} native file content mismatch: {name}")
                    if size is not None and checked.st_size != size:
                        fail(f"{engine} {arch} native file size mismatch: {name}")
                    if mode not in MODES or (checked.st_mode & 0o777) != MODES[mode]:
                        fail(f"{engine} {arch} native file mode mismatch: {name}")
                    staged_path = staged_plugin_bundle.joinpath(*name.split("/"))
                    if sha256_file(staged_path) != sha:
                        fail(
                            f"{engine} {arch} staged file content differs from native: {name}"
                        )
            elif (bundle / "manifest.json").exists():
                native_manifest = read_json(
                    bundle / "manifest.json", f"{engine} {arch} native manifest"
                )
                listed = validate_manifest_files(
                    bundle,
                    native_manifest,
                    engine,
                    f"{engine} {arch} native manifest",
                    allow_no_size=True,
                )
                check_tree(bundle, set(listed), {"manifest.json"}, f"{engine} {arch} native bundle")
                staged_manifest = read_json(
                    staged_plugin_bundle / "manifest.json",
                    f"{engine} {arch} staged manifest",
                )
                staged_listed = staged_manifest.get("files")
                if not isinstance(staged_listed, dict) or set(staged_listed) != set(listed):
                    fail(f"{engine} {arch} staged bundle file set differs from native manifest")
                for name, entry in listed.items():
                    if (
                        sha256_file(staged_plugin_bundle.joinpath(*name.split("/")))
                        != entry["sha256"]
                    ):
                        fail(f"{engine} {arch} staged file content differs from native: {name}")
            else:
                fail(f"{engine} {arch} native bundle has neither plugin.json nor manifest.json")

def verify_espeak_sidecar_vs_stage(
    stage: Path,
    arches: list[str],
    sidecars: dict[str, dict[str, dict[str, Any]]],
) -> None:
    for arch in arches:
        sidecar = verify_sidecar(
            staged_sidecar(stage, "espeak", arch, arches), "espeak", arch
        )
        if sidecar != sidecars[arch]["espeak"]:
            fail(f"espeak {arch} staged sidecar mismatch")

def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--stage", required=True, type=Path)
    parser.add_argument("--native-root", type=Path, default=None)
    parser.add_argument("--catalog-dir", type=Path, default=None)
    parser.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    parser.add_argument(
        "--arch",
        action="append",
        default=None,
        help="target architecture (amd64 or arm64; repeatable or comma-separated; default amd64)",
    )
    parser.add_argument("--signed", action="store_true")
    parser.add_argument("--allow-file-urls", action="store_true")
    args = parser.parse_args()
    stage = args.stage
    if stage.is_symlink() or not stage.is_dir():
        fail(f"missing stage directory: {stage}")
    arches = parse_arches(args.arch)
    sidecars = verify_stage_bundles(stage, arches)
    verify_cli(stage, arches)
    data_assets = verify_data_assets(stage)
    piper_artifacts = verify_piper_models(stage, args.lock)
    streaming_artifacts = lock_entry_artifacts(
        args.lock, "piper-streaming-voice-packs"
    )
    catalog = args.catalog_dir if args.catalog_dir is not None else stage / "catalog"
    verify_catalog(
        stage,
        catalog,
        arches,
        sidecars,
        data_assets,
        piper_artifacts,
        signed=args.signed,
        allow_file_urls=args.allow_file_urls,
        streaming_artifacts=streaming_artifacts,
    )
    if args.native_root is not None:
        verify_native_root(stage, args.native_root, arches, sidecars)
    print(
        f"STAGE_OK engines={','.join(ENGINES)} arches={','.join(arches)} "
        f"signed={str(args.signed).lower()} "
        f"native_root={'yes' if args.native_root is not None else 'no'}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
