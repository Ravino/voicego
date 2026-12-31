#!/usr/bin/env python3
"""Create the ephemeral, offline signed catalog used by smoke containers.

The production builder signs the catalog with the real release key and points
asset URLs at the public release.  Smoke runs need a trusted signed catalog
without any production secret and without network access, so the workflow
generates an ephemeral Ed25519 key, builds a signed catalog with loopback
asset URLs, rewrites the upstream piper model URLs to loopback, and re-signs
the smoke-only index with that ephemeral key.  Only the public trust key and
public artifacts are copied into the smoke staging tree; the private key is
never written here and is shredded by the caller.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import re
import shutil
import stat
import sys
import tarfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(REPO_ROOT / "scripts"))

import plugin_catalog_common as common  # noqa: E402

INDEX_FILENAME = "plugin-index-v2.json"
INDEX_SIG_FILENAME = INDEX_FILENAME + ".sig"
MANIFEST_FILENAME = "plugin.json"
MANIFEST_SIG_FILENAME = "plugin.json.sig"
ENGINES = ("rhvoice", "piper-streaming", "piper", "newfon", "espeak-ng", "espeak", "granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola")
SUPPORTED_ARCHES = ("amd64", "arm64")
DEFAULT_MODELS_PREFIX = (
    "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/"
)
ENGINE_ASSET_RE = re.compile(
    r"^(rhvoice|piper-streaming|piper|newfon|espeak-ng|espeak|granit|lumen|vesper|zarya|kadet|largo|tremola)-[A-Za-z0-9][A-Za-z0-9._+-]*-linux-(amd64|arm64)\.tar\.gz(?:\.sha256)?$"
)


def fail(message: str) -> None:
    print(f"rewrite_smoke_catalog: {message}", file=sys.stderr)
    raise SystemExit(1)


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def check_regular(path: Path, what: str) -> None:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{what} must be a regular non-symlink file: {path}")


def verify_archive_signature(path: Path, public_key_b64: str, engine: str) -> None:
    try:
        with tarfile.open(path, "r:gz") as tf:
            names = tf.getnames()
            if names.count(MANIFEST_FILENAME) != 1:
                fail(f"{engine} archive must contain one {MANIFEST_FILENAME}")
            if names.count(MANIFEST_SIG_FILENAME) != 1:
                fail(f"{engine} archive is missing {MANIFEST_SIG_FILENAME}")
            manifest = tf.extractfile(MANIFEST_FILENAME)
            signature = tf.extractfile(MANIFEST_SIG_FILENAME)
            if manifest is None or signature is None:
                fail(f"{engine} archive manifest/signature is not a regular file")
            manifest_bytes = manifest.read()
            signature_bytes = signature.read()
    except (OSError, tarfile.TarError) as exc:
        fail(f"cannot inspect {engine} archive {path}: {exc}")
    try:
        sig, key_id = common.parse_signature_envelope(signature_bytes)
    except common.CatalogError as exc:
        fail(f"invalid {engine} manifest signature envelope: {exc}")
    if key_id is None or not isinstance(key_id, str) or not key_id:
        fail(f"invalid {engine} manifest signature key_id")
    if not common.verify_ed25519(
        common.MANIFEST_SIG_DOMAIN, manifest_bytes, sig, public_key_b64
    ):
        fail(f"{engine} manifest signature does not verify with ephemeral key")


def rewrite_urls(obj: object, *, models_prefix: str, url_base: str) -> int:
    changed = 0
    if isinstance(obj, dict):
        for key, value in list(obj.items()):
            if key == "url" and isinstance(value, str) and value.startswith(models_prefix):
                rest = value[len(models_prefix) :]
                if not rest or "/" in rest:
                    fail(f"unexpected piper model URL: {value}")
                obj[key] = url_base.rstrip("/") + "/" + rest
                changed += 1
            else:
                changed += rewrite_urls(value, models_prefix=models_prefix, url_base=url_base)
    elif isinstance(obj, list):
        for item in obj:
            changed += rewrite_urls(item, models_prefix=models_prefix, url_base=url_base)
    return changed


def limit_smoke_assets(index: dict, limits: dict[str, set[str]]) -> int:
    """Limit data assets for engines to an explicit smoke subset."""
    removed = 0
    plugins = index.get("plugins")
    if not isinstance(plugins, dict):
        return 0
    for engine, allowed in limits.items():
        plugin = plugins.get(engine)
        if not isinstance(plugin, dict):
            continue
        assets = plugin.get("assets")
        if not isinstance(assets, list):
            continue
        kept = []
        for asset in assets:
            if isinstance(asset, dict) and asset.get("id") not in allowed:
                removed += 1
                continue
            kept.append(asset)
        plugin["assets"] = kept
    return removed


def prune_missing_data_assets(index: dict, stage: Path) -> int:
    """Drop catalog data assets whose archive is not staged for smoke.

    The slim smoke stage intentionally carries only a representative subset of
    large voice packs (for example one Lumen pack); production catalog
    verification runs against the full staged tree before this rewrite.
    """
    pruned = 0
    plugins = index.get("plugins")
    if not isinstance(plugins, dict):
        return 0
    for plugin in plugins.values():
        if not isinstance(plugin, dict):
            continue
        assets = plugin.get("assets")
        if not isinstance(assets, list):
            continue
        kept: list[object] = []
        for asset in assets:
            if not isinstance(asset, dict):
                kept.append(asset)
                continue
            artifacts = asset.get("artifacts")
            if not isinstance(artifacts, list) or not artifacts:
                kept.append(asset)
                continue
            missing = False
            for artifact in artifacts:
                if not isinstance(artifact, dict):
                    continue
                url = artifact.get("url")
                if not isinstance(url, str):
                    continue
                name = url.rsplit("/", 1)[-1]
                if name.startswith("vits-piper-"):
                    continue
                if not (stage / "catalog" / name).is_file():
                    missing = True
                    break
            if missing:
                pruned += 1
            else:
                kept.append(asset)
        plugin["assets"] = kept
    return pruned


def collect_asset_urls(index: dict) -> list[str]:
    urls: list[str] = []
    plugins = index.get("plugins")
    if not isinstance(plugins, dict):
        fail("smoke catalog index has no plugins object")
    for engine in ENGINES:
        plugin = plugins.get(engine)
        if not isinstance(plugin, dict):
            fail(f"smoke catalog index is missing plugin {engine}")
        for asset in plugin.get("assets") or []:
            if not isinstance(asset, dict):
                continue
            for artifact in asset.get("artifacts") or []:
                if isinstance(artifact, dict) and isinstance(artifact.get("url"), str):
                    urls.append(artifact["url"])
        versions = plugin.get("versions")
        if not isinstance(versions, dict):
            fail(f"smoke catalog plugin {engine} has no versions")
        for version in versions.values():
            if not isinstance(version, dict):
                continue
            for asset in version.get("assets") or []:
                if isinstance(asset, dict) and isinstance(asset.get("url"), str):
                    urls.append(asset["url"])
    return urls


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--signed-dir", required=True, type=Path)
    parser.add_argument("--stage", required=True, type=Path)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--key", required=True, type=Path)
    parser.add_argument("--key-id", required=True)
    parser.add_argument("--url-base", required=True)
    parser.add_argument("--models-prefix", default=DEFAULT_MODELS_PREFIX)
    parser.add_argument("--arches", default="amd64")
    parser.add_argument(
        "--limit-assets",
        action="append",
        default=[],
        metavar="ENGINE=ID[,ID...]",
        help="limit an engine's smoke catalog data assets to the given ids",
    )
    args = parser.parse_args()
    requested_arches = [a.strip() for a in args.arches.split(",") if a.strip()]
    if not requested_arches or any(a not in SUPPORTED_ARCHES for a in requested_arches):
        fail(f"unsupported --arches {args.arches!r} (want {','.join(SUPPORTED_ARCHES)})")
    if len(set(requested_arches)) != len(requested_arches):
        fail(f"duplicate --arches value: {args.arches!r}")

    asset_limits: dict[str, set[str]] = {}
    for raw in args.limit_assets:
        if "=" not in raw:
            fail(f"--limit-assets expects ENGINE=ID[,ID...], got {raw!r}")
        engine, ids = raw.split("=", 1)
        engine = engine.strip()
        chosen = {item.strip() for item in ids.split(",") if item.strip()}
        if engine not in ENGINES or not chosen:
            fail(f"invalid --limit-assets value {raw!r}")
        asset_limits.setdefault(engine, set()).update(chosen)
    if not args.url_base.startswith("http://127.0.0.1:"):
        fail("smoke catalog URL base must be a loopback HTTP URL")
    if not args.models_prefix.endswith("/"):
        fail("models prefix must end with a slash")
    if args.out.exists() or args.out.is_symlink():
        fail(f"smoke catalog output already exists: {args.out}")
    if not args.signed_dir.is_dir() or args.signed_dir.is_symlink():
        fail(f"missing signed builder output: {args.signed_dir}")
    if not args.stage.is_dir() or args.stage.is_symlink():
        fail(f"missing staging tree: {args.stage}")

    try:
        signer = common.Ed25519Signer(args.key, args.key_id)
    except common.CatalogError as exc:
        fail(str(exc))
    public_key_b64 = signer.public_key_b64

    index_path = args.signed_dir / INDEX_FILENAME
    sig_path = args.signed_dir / INDEX_SIG_FILENAME
    check_regular(index_path, "signed index")
    check_regular(sig_path, "signed index signature")
    index_bytes = index_path.read_bytes()
    sig_bytes = sig_path.read_bytes()
    try:
        sig, _ = common.parse_signature_envelope(sig_bytes)
    except common.CatalogError as exc:
        fail(f"invalid signed index signature envelope: {exc}")
    if not common.verify_ed25519(
        common.INDEX_SIG_DOMAIN, index_bytes, sig, public_key_b64
    ):
        fail("builder index signature does not verify with the ephemeral key")
    try:
        index = json.loads(index_bytes.decode("utf-8"))
    except Exception as exc:
        fail(f"invalid signed index JSON: {exc}")
    for engine in ENGINES:
        plugin = index.get("plugins", {}).get(engine, {})
        if plugin.get("publisher_key") != public_key_b64:
            fail(f"{engine} publisher_key does not match the ephemeral key")

    pruned = limit_smoke_assets(index, asset_limits)
    pruned += prune_missing_data_assets(index, args.stage)
    changed = rewrite_urls(
        index, models_prefix=args.models_prefix, url_base=args.url_base
    )
    urls = collect_asset_urls(index)
    if not urls:
        fail("smoke catalog contains no asset URLs")
    prefix = args.url_base.rstrip("/") + "/"
    for url in urls:
        if not url.startswith(prefix):
            fail(f"smoke asset URL is not loopback: {url}")
    rewritten = common.canonical_json(index)
    new_sig = signer.sign(common.INDEX_SIG_DOMAIN, rewritten)
    try:
        new_sig_bytes, _ = common.parse_signature_envelope(new_sig)
    except common.CatalogError as exc:
        fail(f"invalid regenerated index signature: {exc}")
    if not common.verify_ed25519(
        common.INDEX_SIG_DOMAIN, rewritten, new_sig_bytes, public_key_b64
    ):
        fail("regenerated smoke index signature does not verify")

    out = args.out
    out.mkdir(mode=0o755, parents=False)
    engines_found: dict[tuple[str, str], bool] = {
        (engine, arch): False for engine in ENGINES for arch in requested_arches
    }
    seen_archives: set[tuple[str, str]] = set()
    for child in sorted(args.signed_dir.iterdir()):
        match = ENGINE_ASSET_RE.fullmatch(child.name)
        if not match:
            continue
        check_regular(child, "signed engine archive entry")
        engine, arch = match.group(1), match.group(2)
        if arch not in requested_arches:
            fail(f"signed builder output has unexpected arch archive: {child.name}")
        destination = out / child.name
        shutil.copyfile(child, destination)
        destination.chmod(0o644)
        if child.name.endswith(".tar.gz"):
            key = (engine, arch)
            if key in seen_archives:
                fail(f"signed builder output has duplicate {engine} archive for {arch}")
            seen_archives.add(key)
            sidecar = args.signed_dir / (child.name + ".sha256")
            check_regular(sidecar, f"signed {engine} sidecar")
            digest = sha256_file(child)
            if sidecar.read_bytes() != f"{digest}  {child.name}\n".encode("ascii"):
                fail(f"signed {engine} {arch} sidecar does not match archive")
            verify_archive_signature(child, public_key_b64, f"{engine} {arch}")
            engines_found[key] = True
    for (engine, arch), found in engines_found.items():
        if not found:
            fail(f"signed builder output is missing {engine} {arch} archive")

    # Verify referenced engine and data archives are available to the smoke
    # asset server.  Piper model archives are optional locally and mounted only
    # when the piper flow runs.
    for url in urls:
        name = url.rsplit("/", 1)[-1]
        if name.startswith("vits-piper-"):
            continue
        matches = [p for p in (out / name, args.stage / "catalog" / name) if p.is_file()]
        if not matches:
            fail(f"smoke asset archive is missing from stage: {name}")

    (out / INDEX_FILENAME).write_bytes(rewritten)
    (out / INDEX_SIG_FILENAME).write_bytes(new_sig)
    trust_key = json.dumps(
        {"key_id": args.key_id, "public_key": public_key_b64}, indent=2
    ).encode("utf-8") + b"\n"
    (out / "trust-key.json").write_bytes(trust_key)
    for name in (INDEX_FILENAME, INDEX_SIG_FILENAME, "trust-key.json"):
        (out / name).chmod(0o644)
    print(
        f"SMOKE_CATALOG_OK key_id={args.key_id} engines={len(ENGINES)} "
        f"arches={','.join(requested_arches)} "
        f"urls={len(urls)} rewritten_models={changed} pruned_assets={pruned}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
