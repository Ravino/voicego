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
ENGINES = ("rhvoice", "espeak", "piper", "newfon")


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


def verify_sidecar(path: Path, engine: str) -> dict[str, Any]:
    doc = read_json(path, f"{engine} host-requirements sidecar")
    if doc.get("os") != "linux" or doc.get("arch") != "amd64":
        fail(f"{engine} host-requirements must target linux amd64")
    libc = doc.get("libc")
    if not isinstance(libc, dict) or not isinstance(libc.get("type"), str):
        fail(f"{engine} host-requirements sidecar missing libc")
    if not isinstance(doc.get("bundled_libs"), list):
        fail(f"{engine} host-requirements sidecar missing bundled_libs")
    return doc


def verify_stage_bundles(stage: Path) -> dict[str, dict[str, Any]]:
    sidecars: dict[str, dict[str, Any]] = {}
    for engine in ("rhvoice", "piper", "newfon"):
        bundle = stage / "bundles" / engine
        manifest = read_json(bundle / "manifest.json", f"{engine} staged manifest")
        listed = validate_manifest_files(
            bundle, manifest, engine, f"{engine} staged manifest", allow_no_size=True
        )
        check_tree(bundle, set(listed), {"manifest.json"}, f"{engine} staged bundle")
        if (bundle / "plugin.json").exists():
            fail(f"{engine} staged bundle must not contain schema-2 plugin.json")
        sidecar = stage / "host-requirements" / f"{engine}.host-requirements.json"
        sidecars[engine] = verify_sidecar(sidecar, engine)

    espeak_dir = stage / "espeak"
    if espeak_dir.is_symlink() or not espeak_dir.is_dir():
        fail(f"missing staged espeak directory: {espeak_dir}")
    archives = sorted(espeak_dir.glob("espeak-*-linux-amd64.tar.gz"))
    if len(archives) != 1:
        fail(f"expected one espeak archive in {espeak_dir}, got {len(archives)}")
    archive = archives[0]
    check_regular(archive, "staged espeak archive")
    shas = sorted(espeak_dir.glob("espeak-*-linux-amd64.tar.gz.sha256"))
    if len(shas) != 1 or shas[0].name != archive.name + ".sha256":
        fail("staged espeak archive sidecar is missing or mismatched")
    check_regular(shas[0], "staged espeak sidecar")
    digest = sha256_file(archive)
    if shas[0].read_bytes() != f"{digest}  {archive.name}\n".encode("ascii"):
        fail("staged espeak sidecar does not match archive")
    allowed = {archive.name, shas[0].name}
    for child in espeak_dir.iterdir():
        if child.name not in allowed:
            fail(f"unexpected staged espeak file: {child.name}")
    sidecars["espeak"] = verify_sidecar(
        stage / "host-requirements" / "espeak.host-requirements.json", "espeak"
    )
    return sidecars


def verify_cli(stage: Path) -> None:
    for name in ("voicego", "voicegod"):
        path = stage / "cli" / name
        check_regular(path, f"staged {name}", executable=True)
        with path.open("rb") as fh:
            if fh.read(4) != b"\x7fELF":
                fail(f"staged {name} is not an ELF binary")


def verify_data_assets(stage: Path) -> dict[str, list[dict[str, Any]]]:
    result: dict[str, list[dict[str, Any]]] = {}
    expected_recipes = {
        "rhvoice": ("rhvoice-data-build-v1", "rhvoice-data-manifest.json"),
        "espeak": ("espeak-classic-data-build-v1", "espeak-data-manifest.json"),
    }
    for engine, (recipe, manifest_name) in expected_recipes.items():
        root = stage / "data-assets" / engine
        manifest = read_json(root / manifest_name, f"{engine} data manifest")
        if manifest.get("schema_version") != 1:
            fail(f"{engine} data manifest schema_version must be 1")
        if manifest.get("recipe", manifest.get("build_recipe")) != recipe:
            fail(f"{engine} data manifest recipe mismatch")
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
            path = root / archive
            st = check_regular(path, f"{engine} data archive {archive}")
            if st.st_size != size or sha256_file(path) != sha:
                fail(f"{engine} data archive mismatch: {archive}")
            allowed.add(archive)
            checked.append(asset)
        if engine == "espeak" and seen_ids != {"espeak-data"}:
            fail("espeak data manifest must contain only espeak-data")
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
    matches = [e for e in entries if isinstance(e, dict) and e.get("id") == "piper-models"]
    if len(matches) != 1:
        fail("upstream lock must contain exactly one piper-models entry")
    artifacts = matches[0].get("expected_artifacts")
    if not isinstance(artifacts, list) or not artifacts:
        fail("piper-models lock entry has no expected_artifacts")
    root = stage / "smoke-assets" / "piper"
    if root.is_symlink() or not root.is_dir():
        fail(f"missing staged piper smoke models directory: {root}")
    checked: list[dict[str, Any]] = []
    allowed: set[str] = set()
    for artifact in artifacts:
        if not isinstance(artifact, dict):
            fail("piper-models artifact must be an object")
        url = artifact.get("url")
        sha = artifact.get("sha256")
        size = artifact.get("size")
        if not isinstance(url, str) or not isinstance(sha, str) or not HEX64.fullmatch(sha):
            fail("piper-models artifact has invalid url/sha256")
        name = url.rsplit("/", 1)[-1]
        if not re.fullmatch(r"vits-piper-[A-Za-z0-9._-]+\.tar\.bz2", name):
            fail(f"piper-models artifact has unsafe name: {name!r}")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            fail(f"piper-models artifact {name} has invalid size")
        path = root / name
        st = check_regular(path, f"piper smoke model {name}")
        if st.st_size != size or sha256_file(path) != sha:
            fail(f"piper smoke model mismatch: {name}")
        allowed.add(name)
        checked.append(artifact)
    for child in root.iterdir():
        if child.name not in allowed:
            fail(f"unexpected piper smoke model file: {child.name}")
    return checked


def verify_catalog(
    stage: Path,
    catalog: Path,
    sidecars: dict[str, dict[str, Any]],
    data_assets: dict[str, list[dict[str, Any]]],
    piper_artifacts: list[dict[str, Any]],
    *,
    signed: bool,
    allow_file_urls: bool,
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

    expected_versions = {
        "rhvoice": read_json(stage / "bundles" / "rhvoice" / "manifest.json", "rhvoice manifest")["plugin_version"],
        "piper": read_json(stage / "bundles" / "piper" / "manifest.json", "piper manifest")["plugin_version"],
        "newfon": read_json(stage / "bundles" / "newfon" / "manifest.json", "newfon manifest")["plugin_version"],
    }
    espeak_archive = sorted((stage / "espeak").glob("espeak-*-linux-amd64.tar.gz"))[0]
    m = re.fullmatch(r"espeak-([0-9]+\.[0-9]+\.[0-9]+)-linux-amd64\.tar\.gz", espeak_archive.name)
    if not m:
        fail(f"unexpected espeak archive name: {espeak_archive.name}")
    expected_versions["espeak"] = m.group(1)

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
        assets = version_doc.get("assets")
        if not isinstance(assets, list) or len(assets) != 1:
            fail(f"catalog {engine} version must contain one bundle asset")
        asset = assets[0]
        if not isinstance(asset, dict):
            fail(f"catalog {engine} bundle asset must be an object")
        if asset.get("variant") != "bundled" or asset.get("os") != "linux" or asset.get("arch") != "amd64":
            fail(f"catalog {engine} bundle asset variant/os/arch mismatch")
        host = asset.get("host_requirements")
        if not isinstance(host, dict):
            fail(f"catalog {engine} bundle asset is missing host_requirements")
        if host != sidecars[engine]:
            fail(f"catalog {engine} host_requirements differs from staged sidecar")
        name = f"{engine}-{expected_versions[engine]}-linux-amd64.tar.gz"
        check_url(asset.get("url"), name)
        sha = asset.get("sha256")
        size = asset.get("size")
        if not isinstance(sha, str) or not HEX64.fullmatch(sha):
            fail(f"catalog {engine} bundle asset has invalid sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size < 0:
            fail(f"catalog {engine} bundle asset has invalid size")
        path = catalog / name
        st = check_regular(path, f"catalog {engine} archive")
        if st.st_size != size or sha256_file(path) != sha:
            fail(f"catalog {engine} archive mismatch: {name}")
        try:
            with tarfile.open(path, "r:gz") as tf:
                member_names = tf.getnames()
        except (OSError, tarfile.TarError) as exc:
            fail(f"cannot inspect catalog {engine} archive: {exc}")
        if member_names.count("plugin.json") != 1:
            fail(f"catalog {engine} archive must contain one plugin.json")
        has_signature = member_names.count("plugin.json.sig")
        if signed:
            if has_signature != 1:
                fail(f"signed catalog {engine} archive is missing plugin.json.sig")
        else:
            if has_signature != 0:
                fail(f"unsigned catalog {engine} archive unexpectedly contains plugin.json.sig")
            if engine == "espeak" and (path.read_bytes() != espeak_archive.read_bytes()):
                fail("catalog espeak archive differs from staged espeak archive")
        sidecar = catalog / (name + ".sha256")
        check_regular(sidecar, f"catalog {engine} sidecar")
        if sidecar.read_bytes() != f"{sha}  {name}\n".encode("ascii"):
            fail(f"catalog {engine} sidecar mismatch: {name}.sha256")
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

    catalog_models = plugins["piper"].get("assets")
    if not isinstance(catalog_models, list):
        fail("catalog piper has no model assets")
    by_id = {a.get("id"): a for a in catalog_models if isinstance(a, dict)}
    expected_ids = {
        "ru_RU-irina-medium",
        "en_US-amy-low",
    }
    if set(by_id) != expected_ids:
        fail(f"catalog piper model asset ids {sorted(by_id)} != {sorted(expected_ids)}")
    if by_id["ru_RU-irina-medium"].get("recommended") is not True:
        fail("catalog piper ru_RU-irina-medium must be recommended")
    lock_by_name = {a["url"].rsplit("/", 1)[-1]: a for a in piper_artifacts}
    for model_id, item in by_id.items():
        artifacts = item.get("artifacts")
        if not isinstance(artifacts, list) or len(artifacts) != 1:
            fail(f"catalog piper model {model_id} must have one artifact")
        art = artifacts[0]
        archive = f"vits-piper-{model_id}.tar.bz2"
        check_url(art.get("url"), archive)
        if archive not in lock_by_name:
            fail(f"catalog piper model {model_id} is not pinned in the lock")
        pinned = lock_by_name[archive]
        if art.get("sha256") != pinned["sha256"] or art.get("size") != pinned["size"]:
            fail(f"catalog piper model {model_id} differs from lock pin")
    # Model archives are downloaded from upstream at install time and are not
    # part of the catalog release file set.
    for name in ("vits-piper-ru_RU-irina-medium.tar.bz2", "vits-piper-en_US-amy-low.tar.bz2"):
        if name not in declared and name in allowed_files:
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
        for line in lines:
            m = re.fullmatch(r"([0-9a-f]{64})  ([A-Za-z0-9][A-Za-z0-9._+-]*)", line)
            if not m:
                fail(f"catalog SHA256SUMS invalid line: {line!r}")
            digest, name = m.groups()
            if name in recorded or name == "SHA256SUMS" or name not in allowed_files:
                fail(f"catalog SHA256SUMS invalid or duplicate entry: {name!r}")
            recorded[name] = digest
            if sha256_file(catalog / name) != digest:
                fail(f"catalog SHA256SUMS digest mismatch: {name}")
        expected = allowed_files - {"SHA256SUMS"}
        if set(recorded) != expected:
            fail(
                "catalog SHA256SUMS coverage mismatch: "
                f"missing={sorted(expected - set(recorded))} extra={sorted(set(recorded) - expected)}"
            )
    return allowed_files


def verify_native_root(stage: Path, native_root: Path, sidecars: dict[str, dict[str, Any]]) -> None:
    for engine in ENGINES:
        art = native_root / f"native-{engine}"
        if art.is_symlink() or not art.is_dir():
            fail(f"missing native artifact directory: {art}")
        bundle = art / f"{engine}-bundle"
        if bundle.is_symlink() or not bundle.is_dir():
            fail(f"missing native bundle directory: {bundle}")
        host = read_json(
            art / f"{engine}.host-requirements.json",
            f"{engine} native host-requirements sidecar",
        )
        if host != sidecars[engine]:
            fail(f"{engine} staged host-requirements differs from native sidecar")
        for name in (f"{engine}.elf-report.json", f"{engine}.smoke.txt"):
            check_regular(art / name, f"{engine} native {name}")
        archives = sorted(art.glob(f"{engine}-*-linux-amd64.tar.gz"))
        if len(archives) != 1:
            fail(f"expected one native {engine} archive in {art}, got {len(archives)}")
        archive = archives[0]
        check_regular(archive, f"{engine} native archive")
        native_sha = art / (archive.name + ".sha256")
        check_regular(native_sha, f"{engine} native archive sidecar")
        digest = sha256_file(archive)
        if native_sha.read_bytes() != f"{digest}  {archive.name}\n".encode("ascii"):
            fail(f"{engine} native archive sidecar mismatch")

        if engine == "espeak":
            stage_archive = sorted((stage / "espeak").glob("espeak-*-linux-amd64.tar.gz"))[0]
            if stage_archive.name != archive.name or sha256_file(stage_archive) != digest:
                fail("staged espeak archive differs from native espeak archive")
            continue

        staged_bundle = stage / "bundles" / engine
        if (bundle / "plugin.json").exists():
            plugin = read_json(bundle / "plugin.json", f"{engine} native plugin.json")
            if plugin.get("schema_version") != 2:
                fail(f"{engine} native plugin.json schema_version must be 2")
            listed = plugin.get("files")
            if not isinstance(listed, dict) or not listed:
                fail(f"{engine} native plugin.json files must be non-empty")
            check_tree(bundle, set(listed), {"plugin.json"}, f"{engine} native bundle")
            staged_manifest = read_json(
                staged_bundle / "manifest.json", f"{engine} staged manifest"
            )
            staged_listed = staged_manifest.get("files")
            if not isinstance(staged_listed, dict) or set(staged_listed) != set(listed):
                fail(f"{engine} staged bundle file set differs from native plugin.json")
            for name, entry in listed.items():
                safe_rel(name, f"{engine} native plugin.json")
                path = bundle.joinpath(*name.split("/"))
                checked = check_regular(path, f"{engine} native file {name}")
                sha = entry.get("sha256")
                size = entry.get("size")
                mode = entry.get("mode")
                if not isinstance(sha, str) or sha256_file(path) != sha:
                    fail(f"{engine} native file content mismatch: {name}")
                if size is not None and checked.st_size != size:
                    fail(f"{engine} native file size mismatch: {name}")
                if mode not in MODES or (checked.st_mode & 0o777) != MODES[mode]:
                    fail(f"{engine} native file mode mismatch: {name}")
                staged_path = staged_bundle.joinpath(*name.split("/"))
                if sha256_file(staged_path) != sha:
                    fail(f"{engine} staged file content differs from native: {name}")
        elif (bundle / "manifest.json").exists():
            native_manifest = read_json(bundle / "manifest.json", f"{engine} native manifest")
            listed = validate_manifest_files(
                bundle, native_manifest, engine, f"{engine} native manifest", allow_no_size=True
            )
            check_tree(bundle, set(listed), {"manifest.json"}, f"{engine} native bundle")
            staged_manifest = read_json(
                staged_bundle / "manifest.json", f"{engine} staged manifest"
            )
            staged_listed = staged_manifest.get("files")
            if not isinstance(staged_listed, dict) or set(staged_listed) != set(listed):
                fail(f"{engine} staged bundle file set differs from native manifest")
            for name, entry in listed.items():
                if sha256_file(staged_bundle.joinpath(*name.split("/"))) != entry["sha256"]:
                    fail(f"{engine} staged file content differs from native: {name}")
        else:
            fail(f"{engine} native bundle has neither plugin.json nor manifest.json")


def verify_espeak_sidecar_vs_stage(stage: Path, sidecars: dict[str, dict[str, Any]]) -> None:
    sidecar = verify_sidecar(stage / "host-requirements" / "espeak.host-requirements.json", "espeak")
    if sidecar != sidecars["espeak"]:
        fail("espeak staged sidecar mismatch")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--stage", required=True, type=Path)
    parser.add_argument("--native-root", type=Path, default=None)
    parser.add_argument("--catalog-dir", type=Path, default=None)
    parser.add_argument("--lock", type=Path, default=DEFAULT_LOCK)
    parser.add_argument("--signed", action="store_true")
    parser.add_argument("--allow-file-urls", action="store_true")
    args = parser.parse_args()
    stage = args.stage
    if stage.is_symlink() or not stage.is_dir():
        fail(f"missing stage directory: {stage}")
    sidecars = verify_stage_bundles(stage)
    verify_cli(stage)
    data_assets = verify_data_assets(stage)
    piper_artifacts = verify_piper_models(stage, args.lock)
    catalog = args.catalog_dir if args.catalog_dir is not None else stage / "catalog"
    verify_catalog(
        stage,
        catalog,
        sidecars,
        data_assets,
        piper_artifacts,
        signed=args.signed,
        allow_file_urls=args.allow_file_urls,
    )
    if args.native_root is not None:
        verify_native_root(stage, args.native_root, sidecars)
    print(
        f"STAGE_OK engines={','.join(ENGINES)} signed={str(args.signed).lower()} "
        f"native_root={'yes' if args.native_root is not None else 'no'}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
