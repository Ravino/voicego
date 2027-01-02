#!/usr/bin/env python3
"""Prepare the slim, targeted smoke staging tree from a merged smoke catalog.

The tree contains only the ephemeral signed smoke catalog, the data archives
referenced by that catalog (and their sidecars), and the one external model per
selected piper / piper-streaming flow.  CLI binaries and smoke tools are
shipped in separate per-arch catalog-tools artifacts.  The ``split-arch``
subcommand derives per-arch smoke catalogs so a smoke row only downloads the
engine archives for its own architecture (negative rows need no data or model
assets).
"""
from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import stat
import sys
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_catalog_common as common  # noqa: E402

ENGINE_ASSET_RE = re.compile(
    r"^(rhvoice|piper-streaming|piper|newfon|espeak-ng|espeak|granit|lumen|vesper|zarya|kadet|largo|tremola)"
    r"-[A-Za-z0-9][A-Za-z0-9._+-]*-linux-(amd64|arm64)\.tar\.gz(?:\.sha256)?$"
)


class StageError(Exception):
    pass


def _check_regular(path: Path, what: str) -> None:
    try:
        mode = path.lstat().st_mode
    except OSError as exc:
        raise StageError(f"cannot stat {what} {path}: {exc}") from exc
    if stat.S_ISLNK(mode) or not stat.S_ISREG(mode):
        raise StageError(f"{what} must be a regular non-symlink file: {path}")


def _link_or_copy(src: Path, dest: Path) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    if dest.exists() or dest.is_symlink():
        if dest.is_symlink() or not dest.is_file():
            raise StageError(f"refusing non-regular staging target: {dest}")
        dest.unlink()
    try:
        os.link(src, dest)
    except OSError:
        shutil.copy2(src, dest)
    os.chmod(dest, 0o644)


EXTERNAL_MODEL_ENGINES = ("piper", "piper-streaming")
SUPPORTED_ARCHES = ("amd64", "arm64")
REQUIRED_CATALOG_FILES = (
    "plugin-index-v2.json",
    "plugin-index-v2.json.sig",
    "trust-key.json",
)


def _external_model_names(index: dict) -> dict[str, str]:
    """Return external-model archive names mapped to their engine."""
    plugins = index.get("plugins")
    if not isinstance(plugins, dict):
        return {}
    owners: dict[str, str] = {}
    for engine in EXTERNAL_MODEL_ENGINES:
        plugin = plugins.get(engine)
        if not isinstance(plugin, dict):
            continue
        for desc in plugin.get("assets") or []:
            if not isinstance(desc, dict):
                continue
            for art in desc.get("artifacts") or []:
                if not isinstance(art, dict):
                    continue
                url = art.get("url")
                if isinstance(url, str) and "/" in url:
                    owners[url.rsplit("/", 1)[-1]] = engine
    return owners


def _catalog_urls(index: dict) -> list[str]:
    urls: set[str] = set()
    plugins = index.get("plugins")
    if not isinstance(plugins, dict):
        raise StageError("smoke catalog has no plugins mapping")
    for plugin in plugins.values():
        if not isinstance(plugin, dict):
            continue
        for desc in plugin.get("assets") or []:
            if not isinstance(desc, dict):
                continue
            for art in desc.get("artifacts") or []:
                if isinstance(art, dict) and isinstance(art.get("url"), str):
                    urls.add(art["url"])
        for vdoc in (plugin.get("versions") or {}).values():
            if not isinstance(vdoc, dict):
                continue
            for art in vdoc.get("assets") or []:
                if isinstance(art, dict) and isinstance(art.get("url"), str):
                    urls.add(art["url"])
    return sorted(urls)


def prepare_stage(*, smoke_catalog: Path, stage: Path, out: Path) -> dict[str, int]:
    if not smoke_catalog.is_dir() or smoke_catalog.is_symlink():
        raise StageError(f"missing smoke catalog directory: {smoke_catalog}")
    out_index = smoke_catalog / "plugin-index-v2.json"
    out_sig = smoke_catalog / "plugin-index-v2.json.sig"
    trust = smoke_catalog / "trust-key.json"
    for path, what in (
        (out_index, "smoke index"),
        (out_sig, "smoke index signature"),
        (trust, "smoke trust key"),
    ):
        _check_regular(path, what)
    try:
        index = json.loads(out_index.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise StageError(f"invalid smoke catalog index: {exc}") from exc
    if not isinstance(index, dict):
        raise StageError("smoke catalog index is not an object")
    try:
        common.validate_catalog(index)
    except common.CatalogError as exc:
        raise StageError(f"smoke catalog index invalid: {exc}") from exc

    if out.exists() or out.is_symlink():
        if out.is_symlink() or not out.is_dir():
            raise StageError(f"stale non-directory staging output: {out}")
        shutil.rmtree(out)
    (out / "catalog").mkdir(parents=True, exist_ok=True)
    for engine in EXTERNAL_MODEL_ENGINES:
        (out / "smoke-assets" / engine).mkdir(parents=True, exist_ok=True)

    # Copy the signed smoke catalog (small index + selected engine archives).
    dest_catalog = out / "smoke-catalog"
    shutil.copytree(smoke_catalog, dest_catalog)
    for child in sorted(dest_catalog.iterdir()):
        _check_regular(child, "smoke catalog entry")
        child.chmod(0o644)

    copied_data = 0
    copied_models: dict[str, int] = {engine: 0 for engine in EXTERNAL_MODEL_ENGINES}
    external_names = _external_model_names(index)
    for url in _catalog_urls(index):
        name = url.rsplit("/", 1)[-1]
        if not name or "/" in name:
            raise StageError(f"invalid smoke catalog URL: {url}")
        owner = external_names.get(name)
        if owner is None and name.startswith("vits-piper-"):
            owner = "piper"
        if owner is not None:
            source = None
            for candidate in (
                stage / "smoke-assets" / owner / name,
                stage / "catalog" / name,
                smoke_catalog / name,
            ):
                if candidate.is_file():
                    source = candidate
                    break
            if source is None:
                raise StageError(f"missing {owner} model archive for smoke: {name}")
            _check_regular(source, f"{owner} model {name}")
            _link_or_copy(source, out / "smoke-assets" / owner / name)
            copied_models[owner] += 1
            continue
        if ENGINE_ASSET_RE.fullmatch(name):
            # Engine archives are copied inside smoke-catalog by the rewriter.
            if not (out / "smoke-catalog" / name).is_file():
                raise StageError(f"engine archive missing from smoke catalog: {name}")
            continue
        source = None
        for candidate in (
            stage / "catalog" / name,
            smoke_catalog / name,
        ):
            if candidate.is_file():
                source = candidate
                break
        if source is None:
            raise StageError(f"missing smoke data archive: {name}")
        _check_regular(source, f"smoke data archive {name}")
        _link_or_copy(source, out / "catalog" / name)
        copied_data += 1
        for sidecar_source in (
            stage / "catalog" / (name + ".sha256"),
            smoke_catalog / (name + ".sha256"),
        ):
            if sidecar_source.is_file():
                _check_regular(sidecar_source, f"sidecar {name}.sha256")
                _link_or_copy(sidecar_source, out / "catalog" / (name + ".sha256"))
                break

    return {
        "data_archives": copied_data,
        "piper_models": copied_models["piper"],
        "piper_streaming_models": copied_models["piper-streaming"],
        "catalog_entries": len(list(dest_catalog.iterdir())),
    }


def split_arch_catalog(*, smoke_catalog: Path, out: Path, arch: str) -> dict[str, int]:
    """Copy a smoke catalog keeping only engine archives for ``arch``.

    The signed index, signature and trust key are preserved verbatim.  Engine
    bundles and sidecars for the other architecture are dropped; every other
    entry is hardlinked or copied.  Data archives and piper models are not part
    of the smoke catalog and stay in the separate smoke-assets artifact.
    """
    if arch not in SUPPORTED_ARCHES:
        raise StageError(f"unsupported smoke catalog arch: {arch}")
    if not smoke_catalog.is_dir() or smoke_catalog.is_symlink():
        raise StageError(f"missing smoke catalog directory: {smoke_catalog}")
    if out.exists() or out.is_symlink():
        if out.is_symlink() or not out.is_dir():
            raise StageError(f"stale non-directory split output: {out}")
        shutil.rmtree(out)
    out.mkdir(parents=True, exist_ok=True)
    other = "arm64" if arch == "amd64" else "amd64"
    kept = 0
    pruned = 0
    for child in sorted(smoke_catalog.iterdir()):
        _check_regular(child, "smoke catalog entry")
        match = ENGINE_ASSET_RE.fullmatch(child.name)
        if match and match.group(2) == other:
            pruned += 1
            continue
        _link_or_copy(child, out / child.name)
        kept += 1
    for name in REQUIRED_CATALOG_FILES:
        _check_regular(out / name, f"split smoke catalog {name}")
    return {"arch": arch, "kept": kept, "pruned": pruned}


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    prep = sub.add_parser("prepare", help="build the slim smoke stage directory")
    prep.add_argument("--smoke-catalog", type=Path, required=True)
    prep.add_argument("--stage", type=Path, required=True)
    prep.add_argument("--out", type=Path, required=True)
    split = sub.add_parser(
        "split-arch", help="copy a smoke catalog filtered to one architecture"
    )
    split.add_argument("--smoke-catalog", type=Path, required=True)
    split.add_argument("--out", type=Path, required=True)
    split.add_argument("--arch", choices=SUPPORTED_ARCHES, required=True)
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        if args.command == "prepare":
            info = prepare_stage(
                smoke_catalog=args.smoke_catalog,
                stage=args.stage,
                out=args.out,
            )
            print(json.dumps(info, sort_keys=True))
            return 0
        if args.command == "split-arch":
            info = split_arch_catalog(
                smoke_catalog=args.smoke_catalog,
                out=args.out,
                arch=args.arch,
            )
            print(json.dumps(info, sort_keys=True))
            return 0
    except (OSError, StageError, common.CatalogError) as exc:
        print(f"smoke stage error: {exc}", file=sys.stderr)
        return 2
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
