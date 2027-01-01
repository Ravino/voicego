#!/usr/bin/env python3
"""Verify a merged, incremental schema-2 catalog against its verified base.

Unlike ``contrib/build/smoke/verify_stage.py`` (which validates a complete
from-scratch stage tree), this verifier understands base-index merges: local
archives must match their index descriptors, reused assets must match the
verified base ``SHA256SUMS``, untouched engine entries must be byte-identical
to the base plugin entry, and signed catalogs must carry a complete
``SHA256SUMS`` union over new and reused references.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import re
import stat
import sys
import tarfile
from pathlib import Path
from typing import Any

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_plugin_catalog as builder  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_catalog_plan as planner  # noqa: E402

MANIFESTS = {
    "rhvoice": "rhvoice-data-manifest.json",
    "espeak": "espeak-data-manifest.json",
    "espeak-ng": "espeak-ng-data-manifest.json",
    "newfon": "newfon-rulex-data-manifest.json",
    "piper": "piper-data-manifest.json",
    "granit": "granit-voice-data-manifest.json",
    "lumen": "lumen-voice-data-manifest.json",
    "vesper": "vesper-voice-data-manifest.json",
    "zarya": "zarya-voice-data-manifest.json",
    "kadet": "kadet-voice-data-manifest.json",
    "largo": "largo-voice-data-manifest.json",
    "tremola": "tremola-voice-data-manifest.json",
    "piper-streaming": "piper-streaming-models-manifest.json",
}


class VerifyError(Exception):
    pass


def _regular(path: Path, what: str) -> Path:
    try:
        mode = path.lstat().st_mode
    except OSError as exc:
        raise VerifyError(f"cannot stat {what} {path}: {exc}") from exc
    if stat.S_ISLNK(mode) or not stat.S_ISREG(mode):
        raise VerifyError(f"{what} must be a regular non-symlink file: {path}")
    return path


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _tar_manifest_signature(
    path: Path, engine: str, publisher_key: str
) -> None:
    try:
        with tarfile.open(path, "r:gz") as tf:
            names = tf.getnames()
            if names.count("plugin.json") != 1:
                raise VerifyError(f"{engine} archive must contain one plugin.json")
            if names.count("plugin.json.sig") != 1:
                raise VerifyError(f"{engine} signed archive is missing plugin.json.sig")
            manifest = tf.extractfile("plugin.json")
            signature = tf.extractfile("plugin.json.sig")
            if manifest is None or signature is None:
                raise VerifyError(f"{engine} archive manifest/signature is unreadable")
            manifest_bytes = manifest.read()
            sig_bytes = signature.read()
    except (OSError, tarfile.TarError) as exc:
        raise VerifyError(f"cannot inspect {engine} archive {path}: {exc}") from exc
    try:
        sig, key_id = common.parse_signature_envelope(sig_bytes)
    except common.CatalogError as exc:
        raise VerifyError(f"{engine} archive signature envelope invalid: {exc}") from exc
    if not isinstance(key_id, str) or not key_id:
        raise VerifyError(f"{engine} archive signature has no key_id")
    if not common.verify_ed25519(
        common.MANIFEST_SIG_DOMAIN, manifest_bytes, sig, publisher_key
    ):
        raise VerifyError(
            f"{engine} archive manifest signature does not verify with publisher_key"
        )


def _asset_sizes(index: dict[str, Any]) -> dict[str, int]:
    sizes: dict[str, int] = {}
    plugins = index.get("plugins") or {}
    if not isinstance(plugins, dict):
        return sizes
    for plugin in plugins.values():
        if not isinstance(plugin, dict):
            continue
        for vdoc in (plugin.get("versions") or {}).values():
            if not isinstance(vdoc, dict):
                continue
            for asset in vdoc.get("assets") or []:
                if isinstance(asset, dict) and asset.get("variant") == "bundled":
                    url = asset.get("url")
                    size = asset.get("size")
                    if isinstance(url, str) and isinstance(size, int):
                        sizes[url.rsplit("/", 1)[-1]] = size
        for desc in plugin.get("assets") or []:
            if not isinstance(desc, dict):
                continue
            for art in desc.get("artifacts") or []:
                if isinstance(art, dict) and art.get("variant") == "data":
                    url = art.get("url")
                    size = art.get("size")
                    if isinstance(url, str) and isinstance(size, int):
                        sizes[url.rsplit("/", 1)[-1]] = size
    return sizes


def verify_merged_catalog(
    *,
    catalog_dir: Path,
    base_index_path: Path,
    base_sums_path: Path,
    plan: dict[str, Any],
    stage: Path | None,
    signed: bool,
    trust_key_b64: str = "",
    trust_key_id: str = "",
) -> dict[str, Any]:
    if not catalog_dir.is_dir() or catalog_dir.is_symlink():
        raise VerifyError(f"missing catalog directory: {catalog_dir}")
    index_path = _regular(catalog_dir / builder.INDEX_FILENAME, "catalog index")
    index_bytes = index_path.read_bytes()
    try:
        index = json.loads(index_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise VerifyError(f"catalog index is not valid JSON: {exc}") from exc
    if not isinstance(index, dict) or index.get("schema_version") != 2:
        raise VerifyError("catalog index must be schema_version 2")
    if common.canonical_json(index) != index_bytes:
        raise VerifyError("catalog index is not canonical JSON")
    try:
        common.validate_catalog(index)
    except common.CatalogError as exc:
        raise VerifyError(f"catalog index invalid: {exc}") from exc
    base_index_bytes = _regular(base_index_path, "base index").read_bytes()
    base_index = json.loads(base_index_bytes.decode("utf-8"))
    base_refs = builder._base_asset_references(base_index)
    try:
        base_sums = builder._parse_sha256sums(
            _regular(base_sums_path, "base SHA256SUMS").read_text(encoding="ascii"),
            context="base SHA256SUMS",
        )
    except (UnicodeDecodeError, common.CatalogError) as exc:
        raise VerifyError(f"invalid base SHA256SUMS: {exc}") from exc
    refs = builder._base_asset_references(index)
    external_digests = builder._external_catalog_asset_digests(
        {builder.INDEX_FILENAME: {"path": index_path}}
    )
    expected_names = set(builder._checksums_with_sidecars(refs))
    expected_names.add(builder.INDEX_FILENAME)
    if signed:
        expected_names.add(builder.INDEX_SIG_FILENAME)

    v1 = sorted(catalog_dir.glob("plugin-index.json*"))
    if v1:
        raise VerifyError(f"catalog contains frozen v1 files: {[p.name for p in v1]}")
    actual_files: dict[str, Path] = {}
    for child in sorted(catalog_dir.iterdir()):
        _regular(child, "catalog entry")
        actual_files[child.name] = child
    selected_native_engines = {str(e) for e in plan.get("native_engines") or []}
    for name in sorted(set(refs) & set(base_refs)):
        if refs[name] == base_refs[name]:
            continue
        is_selected_native = any(
            name.startswith(engine + "-") and "-linux-" in name
            for engine in selected_native_engines
        )
        if not (name in actual_files and is_selected_native):
            raise VerifyError(
                f"immutable asset {name} digest changed from base: "
                f"{refs[name]} != {base_refs[name]}"
            )
    allowed_actual = set(expected_names)
    if signed:
        allowed_actual.add(builder.SHA256SUMS_FILENAME)
    extras = sorted(set(actual_files) - allowed_actual)
    if extras:
        raise VerifyError(f"catalog has unexpected local files: {extras}")
    for name, path in actual_files.items():
        if name.endswith(".sha256") and name[:-7] not in refs:
            raise VerifyError(f"sidecar {name} does not reference a catalog asset")

    sums_union: dict[str, str] = {}
    if signed:
        sig_path = _regular(
            catalog_dir / builder.INDEX_SIG_FILENAME, "catalog signature"
        )
        sig_bytes = sig_path.read_bytes()
        if not trust_key_b64:
            raise VerifyError("signed catalog verification requires a trust key")
        try:
            sig, key_id = common.parse_signature_envelope(sig_bytes)
        except common.CatalogError as exc:
            raise VerifyError(f"catalog signature envelope invalid: {exc}") from exc
        if trust_key_id and key_id and key_id != trust_key_id:
            raise VerifyError(
                f"catalog signature key_id {key_id!r} != expected {trust_key_id!r}"
            )
        if not common.verify_ed25519(
            common.INDEX_SIG_DOMAIN, index_bytes, sig, trust_key_b64
        ):
            raise VerifyError("catalog signature does not verify with trust key")
        try:
            recorded = builder._parse_sha256sums(
                _regular(
                    catalog_dir / builder.SHA256SUMS_FILENAME, "SHA256SUMS"
                ).read_text(encoding="ascii"),
                context="catalog SHA256SUMS",
            )
        except (UnicodeDecodeError, common.CatalogError) as exc:
            raise VerifyError(f"invalid catalog SHA256SUMS: {exc}") from exc
        if set(recorded) != expected_names:
            raise VerifyError(
                "SHA256SUMS coverage mismatch: "
                f"missing={sorted(expected_names - set(recorded))} "
                f"extra={sorted(set(recorded) - expected_names)}"
            )
        for name, digest in sorted(recorded.items()):
            local = catalog_dir / name
            if local.exists() or local.is_symlink():
                _regular(local, f"catalog file {name}")
                if _sha256(local) != digest:
                    raise VerifyError(f"SHA256SUMS digest mismatch for {name}")
            elif name in external_digests:
                if external_digests[name] != digest:
                    raise VerifyError(
                        f"SHA256SUMS external entry {name} does not match catalog descriptor"
                    )
            elif base_sums.get(name) != digest:
                raise VerifyError(
                    f"SHA256SUMS non-local entry {name} does not match base SHA256SUMS"
                )
        sums_union = recorded
    else:
        if (catalog_dir / builder.INDEX_SIG_FILENAME).exists():
            raise VerifyError("unsigned catalog unexpectedly contains a signature")
        if (catalog_dir / builder.SHA256SUMS_FILENAME).exists():
            raise VerifyError("unsigned catalog unexpectedly contains SHA256SUMS")

    # Every referenced asset must be either local (matching the index) or a
    # verbatim base reference with the matching digest in base SHA256SUMS.
    local_names = set(actual_files)
    sizes = _asset_sizes(index)
    for name, digest in sorted(refs.items()):
        size = sizes.get(name)
        if size is None:
            raise VerifyError(f"catalog descriptor for asset {name} has no size")
        local = catalog_dir / name
        if name in local_names:
            _regular(local, f"local asset {name}")
            if local.stat().st_size != size or _sha256(local) != digest:
                raise VerifyError(f"local asset {name} does not match index descriptor")
            sidecar = catalog_dir / (name + ".sha256")
            if name in base_refs:
                # A rebuilt native archive can legitimately replace an archive
                # under the same name only when its descriptor changed; base
                # immutability was checked above.
                pass
            if not sidecar.is_file():
                raise VerifyError(f"local asset {name} is missing its sidecar")
            if sidecar.read_bytes() != f"{digest}  {name}\n".encode("ascii"):
                raise VerifyError(f"local sidecar {name}.sha256 differs from digest")
        else:
            if external_digests.get(name) == digest:
                pass
            elif base_refs.get(name) != digest:
                raise VerifyError(
                    f"non-local asset {name} is not a byte-identical base reference"
                )
            elif base_sums.get(name) != digest:
                raise VerifyError(
                    f"non-local asset {name} digest missing from base SHA256SUMS"
                )

    # Untouched engine entries are copied verbatim from the base index.
    selected = {str(e) for e in plan.get("assemble_engines") or []}
    if str(plan.get("smoke_catalog_engines", "")).strip():
        # Smoke builds use the smoke selection; callers may pass an explicit
        # selected list via plan["assemble_engines"].
        pass
    base_plugins = base_index.get("plugins") or {}
    plugins = index.get("plugins") or {}
    if set(plugins) != set(base_plugins):
        raise VerifyError("merged catalog plugin set differs from base")
    for engine, plugin in sorted(plugins.items()):
        if engine not in selected:
            if plugin != base_plugins.get(engine):
                raise VerifyError(
                    f"untouched engine {engine} is not byte-identical to base entry"
                )

    # Verify newly built data manifests and local archives.
    native_arches: dict[str, set[str]] = {}
    for row in plan.get("build_matrix") or []:
        if isinstance(row, dict):
            native_arches.setdefault(str(row.get("engine")), set()).add(str(row.get("arch")))
    if stage is not None:
        data_root = stage / "data-assets"
        for engine in plan.get("data_manifest_engines") or []:
            engine = str(engine)
            manifest_path = data_root / engine / MANIFESTS.get(engine, "")
            if not manifest_path.is_file():
                raise VerifyError(f"missing built data manifest for {engine}")
            doc = json.loads(manifest_path.read_text(encoding="utf-8"))
            descriptors = {
                desc.get("id"): desc
                for desc in (plugins.get(engine) or {}).get("assets") or []
                if isinstance(desc, dict)
            }
            for asset in doc.get("assets") or []:
                if not isinstance(asset, dict):
                    raise VerifyError(f"{engine} manifest has non-object asset")
                asset_id = asset.get("id")
                desc = descriptors.get(asset_id)
                if desc is None:
                    raise VerifyError(f"{engine} catalog missing rebuilt asset {asset_id}")
                arts = [
                    art
                    for art in desc.get("artifacts") or []
                    if isinstance(art, dict) and art.get("variant") == "data"
                ]
                if len(arts) != 1:
                    raise VerifyError(f"{engine} asset {asset_id} has no unique data artifact")
                art = arts[0]
                archive = asset.get("archive")
                if art.get("url", "").rsplit("/", 1)[-1] != archive:
                    raise VerifyError(f"{engine} asset {asset_id} archive URL mismatch")
                if art.get("sha256") != asset.get("sha256") or art.get("size") != asset.get("size"):
                    raise VerifyError(f"{engine} asset {asset_id} digest/size mismatch")
                if engine in metadata.EXTERNAL_DATA_URL_BASES:
                    base = metadata.data_url_base(engine).rstrip("/")
                    if art.get("url") != f"{base}/{archive}":
                        raise VerifyError(
                            f"{engine} asset {asset_id} external URL {art.get('url')!r} "
                            f"does not match {base}/{archive}"
                        )
                    continue
                local = catalog_dir / str(archive)
                if not local.is_file():
                    raise VerifyError(f"rebuilt data archive missing locally: {archive}")
                if _sha256(local) != asset.get("sha256") or local.stat().st_size != asset.get("size"):
                    raise VerifyError(f"rebuilt data archive mismatch: {archive}")

    # Newly built native engine archives are signed (signed mode) or unsigned
    # (unsigned merge), and descriptors must point at the built archive names.
    for engine, arches in sorted(native_arches.items()):
        plugin = plugins.get(engine) or {}
        versions = plugin.get("versions") or {}
        desired = str((plan.get("desired_versions") or {}).get(engine, ""))
        if desired not in versions:
            raise VerifyError(f"native engine {engine} missing built version {desired!r}")
        docs = {
            asset.get("arch"): asset
            for asset in (versions.get(desired) or {}).get("assets") or []
            if isinstance(asset, dict) and asset.get("variant") == "bundled"
        }
        for arch in sorted(arches):
            asset = docs.get(arch)
            if asset is None:
                raise VerifyError(f"native engine {engine} missing {arch} bundled asset")
            name = f"{engine}-{desired}-linux-{arch}.tar.gz"
            if asset.get("url", "").rsplit("/", 1)[-1] != name:
                raise VerifyError(f"{engine} {arch} archive name mismatch")
            local = catalog_dir / name
            if not local.is_file():
                raise VerifyError(f"{engine} {arch} rebuilt archive missing locally")
            if _sha256(local) != asset.get("sha256") or local.stat().st_size != asset.get("size"):
                raise VerifyError(f"{engine} {arch} archive differs from descriptor")
            if signed:
                publisher_key = plugin.get("publisher_key", "")
                if not isinstance(publisher_key, str) or not publisher_key:
                    raise VerifyError(f"{engine} signed catalog plugin has no publisher_key")
                _tar_manifest_signature(local, f"{engine} {arch}", publisher_key)
            else:
                try:
                    with tarfile.open(local, "r:gz") as tf:
                        if tf.getnames().count("plugin.json.sig") != 0:
                            raise VerifyError(
                                f"unsigned {engine} {arch} archive contains a signature"
                            )
                except (OSError, tarfile.TarError) as exc:
                    raise VerifyError(f"cannot inspect {engine} {arch} archive: {exc}") from exc

    return {
        "plugins": len(plugins),
        "local_files": len(actual_files),
        "referenced_assets": len(refs),
        "signed": signed,
        "sums_union": len(sums_union),
    }


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    verify = sub.add_parser("verify-catalog")
    verify.add_argument("--catalog-dir", type=Path, required=True)
    verify.add_argument("--base-index", type=Path, required=True)
    verify.add_argument("--base-sums", type=Path, required=True)
    verify.add_argument("--plan", type=Path, required=True)
    verify.add_argument("--stage", type=Path, default=None)
    verify.add_argument("--signed", action="store_true")
    verify.add_argument("--trust-key-b64", default="")
    verify.add_argument("--trust-key-id", default="")
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        plan = json.loads(args.plan.read_text(encoding="utf-8"))
        info = verify_merged_catalog(
            catalog_dir=args.catalog_dir,
            base_index_path=args.base_index,
            base_sums_path=args.base_sums,
            plan=plan,
            stage=args.stage,
            signed=args.signed,
            trust_key_b64=args.trust_key_b64,
            trust_key_id=args.trust_key_id,
        )
        print(json.dumps(info, sort_keys=True))
        return 0
    except (OSError, json.JSONDecodeError, VerifyError, common.CatalogError, planner.PlanError) as exc:
        print(f"catalog verification failed: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
