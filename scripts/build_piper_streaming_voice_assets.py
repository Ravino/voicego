#!/usr/bin/env python3
"""Verify and stage the pinned piper-streaming voice catalog data assets.

ADR-0024 Phase 4 replaces the legacy in-repo split streaming model descriptors
with manifest-driven data assets whose archives stay hosted on the immutable
``Ravino/voicego-engine-piper-streaming`` ``voicepacks-v1`` release (Option B).
``build-catalog`` reads the pinned ``piper-streaming-voice-packs`` lock entry,
fetches each archive (or reads it from ``--release-dir``), verifies its
sha256/size, validates the ``piper-streaming-<voice>/`` split bundle layout and
qualification metadata, deterministically repacks it and compares the rebuilt
archive bytes to the pin, then writes ``piper-streaming-data-manifest.json``
consumed by the catalog publish workflow.  The archives themselves are NOT
copied into the catalog output directory; catalog data descriptors point
directly at the engine repository release URLs.

Only Python's standard library is used.
"""
from __future__ import annotations

import argparse
import gzip
import hashlib
import io
import json
import os
import re
import shutil
import sys
import tarfile
import tempfile
from pathlib import Path
from typing import Any, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from data_asset_common import (  # noqa: E402
    DataAssetError,
    PayloadEntry,
    collect_payload,
    extract_input_archive,
    fail,
    payload_summary,
    write_manifest,
)
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

ENGINE = "piper-streaming"
CATALOG_MANIFEST_NAME = "piper-streaming-data-manifest.json"
MAX_ARCHIVE = 2 << 30
MAX_CONTEXT_FRAMES = 12
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")
REQUIRED_QUALIFICATION_CHECKS = (
    "receptive_field",
    "roundtrip",
    "long_first_pcm",
    "medium_first_pcm",
    "short_first_pcm",
    "long_total_rtf",
)


def _sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _validate_out_dir(out: Path, force: bool) -> None:
    if out.exists() or out.is_symlink():
        if not force:
            fail(f"output path already exists (use --force): {out}")
        if out.is_symlink() or not out.is_dir():
            fail(f"output path is not a real directory: {out}")


def _stage_dir(out: Path) -> Path:
    try:
        out.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        fail(f"cannot create output parent {out.parent}: {exc}")
    stage = Path(tempfile.mkdtemp(prefix=f".{out.name}.", dir=str(out.parent)))
    os.chmod(stage, 0o755)
    return stage


def _replace_out(stage: Path, out: Path, force: bool) -> None:
    if out.exists() or out.is_symlink():
        if not force:
            fail(f"output path already exists: {out}")
        if out.is_symlink() or not out.is_dir():
            fail(f"output path is not a real directory: {out}")
        backup = out.with_name(f".{out.name}.old")
        if backup.exists():
            shutil.rmtree(backup, ignore_errors=True)
        try:
            os.rename(out, backup)
        except OSError as exc:
            fail(f"cannot replace output directory {out}: {exc}")
        try:
            os.rename(stage, out)
        except OSError as exc:
            os.rename(backup, out)
            fail(f"cannot install output directory {out}: {exc}")
        shutil.rmtree(backup, ignore_errors=True)
    else:
        try:
            os.rename(stage, out)
        except OSError as exc:
            fail(f"cannot install output directory {out}: {exc}")


def _lock_entry(lock: Path, entry_id: str) -> dict[str, Any]:
    try:
        doc = pu.load_lock(lock)
    except pu.LockError as exc:
        fail(str(exc))
    errors = pu.validate_lock(doc)
    if errors:
        fail("upstream lock is invalid: " + "; ".join(errors[:5]))
    entries = [
        e for e in doc.get("entries", []) if isinstance(e, dict) and e.get("id") == entry_id
    ]
    if len(entries) != 1:
        fail(f"upstream lock must contain exactly one {entry_id} entry")
    entry = entries[0]
    if entry.get("kind") != "data":
        fail(f"{entry_id} must have kind='data'")
    if entry.get("artifact_source", "upstream") != "upstream":
        fail(f"{entry_id} must have artifact_source='upstream'")
    return entry


def _canonical_split_meta(meta: dict[str, Any]) -> dict[str, Any]:
    """Strip run-dependent qualification fields as the release packer does."""
    canonical = json.loads(json.dumps(meta))
    qualification = canonical.get("qualification")
    if not isinstance(qualification, dict):
        return canonical
    qualification.pop("timing", None)
    qualification.pop("environment", None)
    checks = qualification.get("checks")
    if isinstance(checks, dict):
        for name, keys in (
            ("long_first_pcm", ("reduction_ratio",)),
            ("medium_first_pcm", ("reduction_ratio",)),
            ("short_first_pcm", ("regression_ms",)),
            ("long_total_rtf", ("ratio_p50", "ratio_p95")),
        ):
            check = checks.get(name)
            if isinstance(check, dict):
                for key in keys:
                    check.pop(key, None)
    return canonical


def _canonical_split_bytes(meta: dict[str, Any]) -> bytes:
    canonical = _canonical_split_meta(meta)
    return (
        json.dumps(canonical, indent=2, ensure_ascii=False, sort_keys=False) + "\n"
    ).encode("utf-8")


def _tar_add_bytes(tar: tarfile.TarFile, arcname: str, data: bytes, root: str) -> None:
    info = tarfile.TarInfo(name=f"{root}/{arcname}")
    info.size = len(data)
    info.mode = 0o644
    info.mtime = 0
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    tar.addfile(info, io.BytesIO(data))


def _tar_add_path(
    tar: tarfile.TarFile, arcname: str, source: Path, root: str
) -> None:
    try:
        st = os.lstat(source)
    except OSError as exc:
        fail(f"cannot stat archive member {arcname}: {exc}")
    if os.path.islink(source):
        fail(f"archive member must not be a symlink: {arcname}")
    if os.path.isdir(source):
        info = tarfile.TarInfo(name=f"{root}/{arcname}")
        info.type = tarfile.DIRTYPE
        info.mode = 0o755
        info.mtime = 0
        info.uid = info.gid = 0
        info.uname = info.gname = ""
        tar.addfile(info)
        with os.scandir(source) as scan:
            names = sorted(entry.name for entry in scan)
        for name in names:
            _tar_add_path(tar, f"{arcname}/{name}", source / name, root)
        return
    if not os.path.isfile(source):
        fail(f"archive member must be a regular file or directory: {arcname}")
    size = st.st_size
    info = tarfile.TarInfo(name=f"{root}/{arcname}")
    info.size = size
    info.mode = 0o644
    info.mtime = 0
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    with source.open("rb") as fh:
        tar.addfile(info, fh)


def _is_int(value: object) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def _is_finite_number(value: object) -> bool:
    return (
        isinstance(value, (int, float))
        and not isinstance(value, bool)
        and value == value
        and value not in (float("inf"), float("-inf"))
    )


def _validate_qualification(meta: dict[str, Any], asset_id: str) -> None:
    streaming = meta.get("streaming")
    if not isinstance(streaming, dict):
        fail(f"{asset_id}: split.json streaming must be an object")
    context = streaming.get("context_frames")
    if not _is_int(context) or context <= 0 or context > MAX_CONTEXT_FRAMES:
        fail(
            f"{asset_id}: split.json streaming.context_frames must be a positive "
            f"integer <= {MAX_CONTEXT_FRAMES}, got {context!r}"
        )
    required = streaming.get("context_frames_required")
    if not _is_int(required) or required < 0 or required > context:
        fail(
            f"{asset_id}: split.json streaming.context_frames_required "
            f"{required!r} is outside 0..{context}"
        )
    probe = streaming.get("context_probe")
    if not isinstance(probe, list) or not probe:
        fail(f"{asset_id}: split.json streaming.context_probe must be a non-empty array")
    for index, item in enumerate(probe):
        if not isinstance(item, dict) or not item:
            fail(
                f"{asset_id}: split.json streaming.context_probe[{index}] "
                "must be a non-empty object"
            )
        for key in ("context_frames", "max_abs_diff", "rms_diff", "drift_samples"):
            if key not in item:
                fail(
                    f"{asset_id}: split.json streaming.context_probe[{index}] "
                    f"is missing {key}"
                )
        if not _is_int(item.get("context_frames")):
            fail(
                f"{asset_id}: split.json streaming.context_probe[{index}]."
                "context_frames must be an integer"
            )
        for key in ("max_abs_diff", "rms_diff", "drift_samples"):
            if not _is_finite_number(item.get(key)):
                fail(
                    f"{asset_id}: split.json streaming.context_probe[{index}]."
                    f"{key} must be a finite number"
                )
    qualification = meta.get("qualification")
    if not isinstance(qualification, dict):
        fail(f"{asset_id}: split.json qualification must be an object")
    if qualification.get("status") != "pass":
        fail(
            f"{asset_id}: split.json qualification status "
            f"{qualification.get('status')!r} is not 'pass'"
        )
    failed = qualification.get("failed")
    if not isinstance(failed, list) or failed:
        fail(f"{asset_id}: split.json qualification.failed must be an empty array")
    checks = qualification.get("checks")
    if not isinstance(checks, dict) or not checks:
        fail(f"{asset_id}: split.json qualification.checks must be a non-empty object")
    missing = [name for name in REQUIRED_QUALIFICATION_CHECKS if name not in checks]
    if missing:
        fail(
            f"{asset_id}: split.json qualification is missing checks: "
            + ", ".join(missing)
        )
    for name, check in checks.items():
        if not isinstance(check, dict) or check.get("pass") is not True:
            fail(f"{asset_id}: split.json qualification check {name!r} did not pass")


def _validate_split_meta(
    root: Path,
    entries_rel: list[PayloadEntry],
    template: dict[str, Any],
    asset_id: str,
) -> None:
    roots = {e.rel: e for e in entries_rel if "/" not in e.rel}
    required = {
        "encoder.onnx": "file",
        "decoder.onnx": "file",
        "tokens.txt": "file",
        "split.json": "file",
        "espeak-ng-data": "dir",
    }
    config_name = f"{template['voice']}.onnx.json"
    required[config_name] = "file"
    for name, kind in required.items():
        entry = roots.get(name)
        if entry is None or entry.kind != kind:
            label = "directory" if kind == "dir" else "regular file"
            fail(f"{asset_id}: payload missing required {label} {name!r}")
    if not any(e.kind == "file" and e.rel.startswith("espeak-ng-data/") for e in entries_rel):
        fail(f"{asset_id}: espeak-ng-data/ contains no regular files")
    root_onnx = sorted(name for name in roots if name.endswith(".onnx"))
    if root_onnx != ["decoder.onnx", "encoder.onnx"]:
        fail(
            f"{asset_id}: root .onnx entries must be exactly decoder.onnx and "
            f"encoder.onnx, got {root_onnx}"
        )
    sidecars = sorted(name for name in roots if name.endswith(".onnx.json"))
    if sidecars != [config_name]:
        fail(
            f"{asset_id}: expected exactly one config sidecar {config_name!r}, "
            f"got {sidecars}"
        )
    allowed_root = {
        "encoder.onnx",
        "decoder.onnx",
        "tokens.txt",
        "split.json",
        "espeak-ng-data",
        config_name,
    }
    unexpected = sorted(name for name in roots if name not in allowed_root)
    if unexpected:
        fail(f"{asset_id}: unexpected root entries in payload: {unexpected}")
    for entry in entries_rel:
        if entry.rel.startswith("/") or ".." in entry.rel.split("/"):
            fail(f"{asset_id}: unsafe payload path {entry.rel!r}")
        if entry.kind == "file" and (
            entry.path.name.endswith(".tar")
            or ".tar." in entry.path.name
            or entry.path.name.endswith(".tgz")
        ):
            fail(f"{asset_id}: forbidden archive inside payload: {entry.rel!r}")
    try:
        meta = json.loads((root / "split.json").read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"{asset_id}: invalid split.json: {exc}")
    if not isinstance(meta, dict):
        fail(f"{asset_id}: split.json must be a JSON object")
    if meta.get("schema_version") != 1:
        fail(f"{asset_id}: unsupported split.json schema_version: {meta.get('schema_version')!r}")
    splitter = meta.get("splitter")
    if (
        not isinstance(splitter, dict)
        or splitter.get("name") != "piper-streaming-splitter"
        or not splitter.get("version")
    ):
        fail(f"{asset_id}: split.json splitter name/version missing")
    source = meta.get("source")
    if not isinstance(source, dict):
        fail(f"{asset_id}: split.json source must be an object")
    if source.get("voice") != template["voice"]:
        fail(
            f"{asset_id}: split.json source.voice {source.get('voice')!r} "
            f"!= {template['voice']!r}"
        )
    source_onnx = source.get("onnx")
    if not isinstance(source_onnx, dict) or not HEX64_RE.match(
        str(source_onnx.get("sha256") or "")
    ):
        fail(f"{asset_id}: split.json source.onnx.sha256 missing or invalid")
    assets = meta.get("assets")
    if not isinstance(assets, dict):
        fail(f"{asset_id}: split.json assets must be an object")
    for name, key in (("encoder.onnx", "encoder"), ("decoder.onnx", "decoder")):
        record = assets.get(key)
        if not isinstance(record, dict):
            fail(f"{asset_id}: split.json assets.{key} must be an object")
        if record.get("file") != name:
            fail(f"{asset_id}: split.json assets.{key}.file must be {name}")
        path = root / name
        if record.get("sha256") != _sha256_file(path):
            fail(f"{asset_id}: split.json checksum mismatch for {name}")
        if record.get("size") != path.stat().st_size:
            fail(f"{asset_id}: split.json size mismatch for {name}")
    model = meta.get("model")
    if not isinstance(model, dict):
        fail(f"{asset_id}: split.json model must be an object")
    for key in ("hop_length", "sample_rate", "frame_rate_hz", "latent_name"):
        if key not in model:
            fail(f"{asset_id}: split.json model.{key} missing")
    _validate_qualification(meta, asset_id)


def _validate_archive(
    source: Path,
    template: dict[str, Any],
    asset_id: str,
    sha: str,
    size: int,
    tmp: Path,
) -> tuple[Path, int, int]:
    """Verify the deterministic tar.gz layout and rebuild parity.

    Returns (rebuilt_path, files, bytes).
    """
    if source.stat().st_size > MAX_ARCHIVE:
        fail(f"{asset_id}: release archive exceeds size limit ({MAX_ARCHIVE})")
    extract_dir = tmp / f"extract-{asset_id}"
    extract_dir.mkdir(parents=True, exist_ok=False)
    extract_input_archive(source, extract_dir)
    children = sorted(extract_dir.iterdir(), key=lambda p: p.name)
    expected_root = template["install_path"]
    if len(children) != 1 or not children[0].is_dir() or children[0].is_symlink():
        fail(
            f"{asset_id}: archive must contain a single top-level directory "
            f"{expected_root}/; found {[p.name for p in children]}"
        )
    if children[0].name != expected_root:
        fail(
            f"{asset_id}: archive root {children[0].name!r} != {expected_root!r}"
        )
    root = children[0]
    entries_rel = collect_payload(root)
    _validate_split_meta(root, entries_rel, template, asset_id)
    prefixed: list[PayloadEntry] = [PayloadEntry(rel=expected_root, kind="dir", path=root, size=0)]
    for entry in entries_rel:
        prefixed.append(
            PayloadEntry(
                rel=f"{expected_root}/{entry.rel}",
                kind=entry.kind,
                path=entry.path,
                size=entry.size,
            )
        )
    files, total = payload_summary(prefixed)
    # Repack with the legacy deterministic release layout (root first, bundle
    # members in catalog order, canonical split.json, PAX headers) and require
    # byte identity with the pinned release archive.
    meta = json.loads((root / "split.json").read_text(encoding="utf-8"))
    canonical_split = _canonical_split_bytes(meta)
    rebuilt = tmp / f"rebuilt-{asset_id}.tar.gz"
    with rebuilt.open("wb") as raw:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w") as tar:
                root_info = tarfile.TarInfo(name=expected_root)
                root_info.type = tarfile.DIRTYPE
                root_info.mode = 0o755
                root_info.mtime = 0
                root_info.uid = root_info.gid = 0
                root_info.uname = root_info.gname = ""
                tar.addfile(root_info)
                for arcname in ("encoder.onnx", "decoder.onnx"):
                    _tar_add_path(tar, arcname, root / arcname, expected_root)
                _tar_add_bytes(tar, "split.json", canonical_split, expected_root)
                for arcname in ("tokens.txt", f"{template['voice']}.onnx.json"):
                    _tar_add_path(tar, arcname, root / arcname, expected_root)
                _tar_add_path(tar, "espeak-ng-data", root / "espeak-ng-data", expected_root)
    rebuilt_sha = _sha256_file(rebuilt)
    rebuilt_size = rebuilt.stat().st_size
    if rebuilt_sha != sha or rebuilt_size != size:
        fail(
            f"{asset_id}: release archive is not the deterministic pinned archive "
            f"(rebuilt {rebuilt_sha}/{rebuilt_size} != {sha}/{size})"
        )
    return rebuilt, files, total


def build_catalog(
    *,
    lock: Path,
    entry_id: str,
    out: Path,
    cache_dir: Optional[Path],
    release_dir: Optional[Path],
    force: bool = False,
) -> Path:
    _validate_out_dir(out, force)
    entry = _lock_entry(lock, entry_id)
    templates = metadata.asset_templates(ENGINE)
    template_by_id = {tpl["id"]: tpl for tpl in templates}
    expected_ids = sorted(template_by_id)
    artifacts = entry.get("expected_artifacts")
    if not isinstance(artifacts, list):
        fail(f"{entry_id}: expected_artifacts must be a list")
    by_id: dict[str, dict[str, Any]] = {}
    for art in artifacts:
        if not isinstance(art, dict) or not isinstance(art.get("id"), str):
            fail(f"{entry_id}: invalid expected artifact entry")
        by_id[art["id"]] = art
    if sorted(by_id) != expected_ids:
        fail(
            f"{entry_id}: expected artifact ids {sorted(by_id)} != "
            f"catalog templates {expected_ids}"
        )
    stage = _stage_dir(out)
    manifest_assets: list[dict[str, Any]] = []
    expected_base = metadata.data_url_base(ENGINE).rstrip("/")
    try:
        with tempfile.TemporaryDirectory(prefix="piper-streaming-catalog-") as tmp_root:
            tmp = Path(tmp_root)
            for template in templates:
                asset_id = template["id"]
                version = template["asset_version"]
                archive = metadata.data_archive_name(asset_id, version)
                art = by_id[asset_id]
                if art.get("archive") != archive:
                    fail(f"{entry_id} {asset_id}: archive {art.get('archive')!r} != {archive!r}")
                sha = art.get("sha256")
                size = art.get("size")
                if not isinstance(sha, str) or not re.fullmatch(r"[0-9a-f]{64}", sha):
                    fail(f"{entry_id} {asset_id}: invalid pinned sha256")
                if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
                    fail(f"{entry_id} {asset_id}: invalid pinned size")
                expected_url = f"{expected_base}/{archive}"
                if art.get("url") != expected_url:
                    fail(
                        f"{entry_id} {asset_id}: url {art.get('url')!r} != "
                        f"expected {expected_url!r}"
                    )
                if release_dir is not None:
                    source = release_dir / archive
                    if not source.is_file() or source.is_symlink():
                        fail(f"release archive missing: {source}")
                    actual_sha = _sha256_file(source)
                    actual_size = source.stat().st_size
                    if actual_sha != sha or actual_size != size:
                        fail(
                            f"{asset_id}: release archive {source} does not match lock "
                            f"({actual_sha}/{actual_size} != {sha}/{size})"
                        )
                else:
                    try:
                        source = resolver.fetch_verified(
                            url=expected_url,
                            sha256=sha,
                            size=size,
                            cache_dir=cache_dir or resolver.DEFAULT_CACHE,
                            what=f"{entry_id} {asset_id}",
                            no_network=False,
                        )
                    except resolver.ResolveError as exc:
                        fail(str(exc))
                _rebuilt, files, total = _validate_archive(
                    source, template, asset_id, sha, size, tmp
                )
                manifest_asset: dict[str, Any] = {
                    "id": asset_id,
                    "kind": template["kind"],
                    "asset_version": version,
                    "archive": archive,
                    "format": "tar.gz",
                    "sha256": sha,
                    "size": size,
                    "files": files,
                    "bytes": total,
                    "install_path": template["install_path"],
                    "language": template.get("language"),
                    "voice": template.get("voice"),
                    "display_name": template["display_name"],
                    "description": template["description"],
                    "license": template["license"],
                    "license_class": template["license_class"],
                    "license_url": template["license_url"],
                    "source_url": template["source_url"],
                    "source_revision": template["source_revision"],
                    "build_recipe": template["build_recipe"],
                    "requires": list(template.get("requires", [])),
                    "conflicts": list(template.get("conflicts", [])),
                    "replaces": list(template.get("replaces", [])),
                    "recommended": bool(template.get("recommended", False)),
                }
                manifest_assets.append(manifest_asset)
            manifest_doc = {
                "schema_version": 1,
                "engine": ENGINE,
                "recipe": metadata.PIPER_STREAMING_VOICE_DATA_BUILD_RECIPE,
                "source_url": templates[0]["source_url"],
                "source_revision": templates[0]["source_revision"],
                "assets": manifest_assets,
            }
            write_manifest(stage / CATALOG_MANIFEST_NAME, manifest_doc)
            _replace_out(stage, out, force)
    except DataAssetError as exc:
        fail(str(exc))
    finally:
        if stage.exists():
            shutil.rmtree(stage, ignore_errors=True)
    return out


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="command", required=True)
    cat = sub.add_parser(
        "build-catalog",
        help="verify pinned piper-streaming voice release and stage catalog data manifest",
    )
    cat.add_argument("--lock", default=str(resolver.DEFAULT_LOCK), type=Path)
    cat.add_argument("--entry", default=metadata.PIPER_STREAMING_VOICE_LOCK_ENTRY)
    cat.add_argument("--out", required=True, type=Path)
    cat.add_argument("--cache-dir", default=None, type=Path)
    cat.add_argument("--release-dir", default=None, type=Path)
    cat.add_argument("--force", action="store_true")
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = parser().parse_args(argv)
    try:
        if args.command == "build-catalog":
            out = build_catalog(
                lock=args.lock,
                entry_id=args.entry,
                out=args.out,
                cache_dir=args.cache_dir,
                release_dir=args.release_dir,
                force=args.force,
            )
            print(f"built piper-streaming catalog voice data manifest: {out}")
        return 0
    except (DataAssetError, resolver.ResolveError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
