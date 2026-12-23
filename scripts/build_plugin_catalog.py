#!/usr/bin/env python3
"""Build, sign and optionally publish the voicego W6 plugin catalog.

Converts legacy schema-1 engine bundles (manifest.json + engine binary +
example config + licenses + bundled libraries) into W6 schema-1 deterministic
``.tar.gz`` bundles, writes a signed ``plugin-index.json``, and copies
everything into ``build/catalog`` by default.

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

  # Unsigned local dry run:
  python3 scripts/build_plugin_catalog.py --allow-unsigned \\
      --bundle rhvoice=build/catalog-work/snapshot-rhvoice \\
      --out-dir build/catalog-work/test-unsigned

Never copy the signing key into the repository.  Publication is opt-in via
``--publish`` and uses the GitHub CLI (``gh release``).
"""
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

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
    validate_legacy_bundle,
    validate_manifest,
    validate_semver,
    verify_ed25519,
    write_file_checked,
    write_tar_gz,
)
from plugin_catalog_metadata import (  # noqa: E402
    ENGINE_META,
    ENGINE_ORDER,
    catalog_plugin,
    catalog_version,
    manifest_metadata,
    manifest_tags,
)

ALL_ENGINES = tuple(ENGINE_ORDER) + ("espeak",)
DEFAULT_SIGNING_KEY_EXAMPLE = (
    "$HOME/.config/voicego/signing/plugin-catalog-ed25519.pem"
)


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
        metavar="ENGINE=DIR",
        help="legacy bundle directory override for an engine (repeatable)",
    )
    parser.add_argument(
        "--engines",
        default=None,
        help=(
            "comma-separated engines to build (default: rhvoice,piper,newfon; "
            "espeak is added automatically when --espeak-bundle/--espeak-legacy-dir is given)"
        ),
    )
    parser.add_argument("--espeak-bundle", type=Path, default=None, help="prebuilt W6 classic espeak .tar.gz")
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
    parser.add_argument("--arch", default=None, help="target architecture (amd64, arm64, arm, 386, riscv64)")
    parser.add_argument("--revision", default=None, help="manifest source revision (default: git HEAD)")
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
    parser.add_argument("--force", action="store_true", help="overwrite existing catalog outputs")
    parser.add_argument(
        "--generated-at",
        default=None,
        help="optional catalog generated_at timestamp (omitted by default for deterministic output)",
    )
    parser.add_argument("--publish", action="store_true", help="upload outputs to GitHub release plugin-catalog")
    parser.add_argument(
        "--release-repo",
        default=DEFAULT_RELEASE_REPO,
        help=f"GitHub repository for --publish (default: {DEFAULT_RELEASE_REPO})",
    )
    return parser.parse_args(argv)


def parse_engines(args: argparse.Namespace) -> list[str]:
    if args.espeak_bundle and args.espeak_legacy_dir:
        usage_error("pass only one of --espeak-bundle and --espeak-legacy-dir")
    if args.espeak_bundle and args.espeak_bundle.suffixes[-2:] != [".tar", ".gz"]:
        usage_error("--espeak-bundle must be a .tar.gz archive")
    if args.espeak_legacy_dir and not args.espeak_legacy_dir.is_dir():
        usage_error(f"--espeak-legacy-dir is not a directory: {args.espeak_legacy_dir}")
    if args.engines:
        selected = [part.strip() for part in args.engines.split(",") if part.strip()]
        if not selected:
            usage_error("--engines must list at least one engine")
    else:
        selected = list(ENGINE_ORDER)
    if (args.espeak_bundle or args.espeak_legacy_dir) and "espeak" not in selected:
        selected.append("espeak")
    seen: set[str] = set()
    for engine in selected:
        if engine not in ALL_ENGINES:
            usage_error(f"unknown engine {engine!r} (known: {', '.join(ALL_ENGINES)})")
        if engine in seen:
            usage_error(f"engine {engine!r} listed more than once")
        seen.add(engine)
    if "espeak" in seen and not (args.espeak_bundle or args.espeak_legacy_dir):
        usage_error("engine espeak requires --espeak-bundle or --espeak-legacy-dir")
    return selected


def parse_bundle_overrides(values: list[str]) -> dict[str, Path]:
    overrides: dict[str, Path] = {}
    for value in values:
        if "=" not in value:
            usage_error(f"--bundle expects ENGINE=DIR, got {value!r}")
        engine, raw_dir = value.split("=", 1)
        engine = engine.strip()
        if engine not in ENGINE_ORDER:
            usage_error(f"--bundle engine must be one of {', '.join(ENGINE_ORDER)}, got {engine!r}")
        if not raw_dir.strip():
            usage_error(f"--bundle {engine}= requires a directory")
        if engine in overrides:
            usage_error(f"--bundle {engine} given more than once")
        overrides[engine] = Path(raw_dir).expanduser()
    return overrides


def legacy_dir_for(engine: str, args: argparse.Namespace, overrides: dict[str, Path]) -> Path:
    if engine in overrides:
        return overrides[engine]
    root = args.input_root if args.input_root is not None else Path(args.repo) / "build"
    return root / f"{engine}-bundle"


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
) -> dict[str, Any]:
    legacy, contents = validate_legacy_bundle(bundle_dir, engine)
    validate_semver(str(legacy.get("plugin_version", "")), f"{engine} plugin_version")
    template = f"{engine}.example.toml"
    if template not in contents:
        fail(f"legacy {engine} bundle is missing {template}")
    if legacy["files"][template].get("mode") != "0644":
        fail(f"legacy {engine} bundle {template} must have mode 0644")
    files = manifest_files_from_contents(contents, legacy)
    manifest = manifest_metadata(engine, legacy["plugin_version"], revision, files)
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
        "version": version,
        "manifest": manifest,
        "archive_name": archive_name,
        "staged_path": staged_archive,
        "sha256": digest,
        "size": size,
        "catalog_tags": list(ENGINE_META[engine]["catalog_tags"]),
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
    revision: str,
    signer: Optional[Ed25519Signer],
    staging_dir: Path,
) -> dict[str, Any]:
    if args.espeak_bundle:
        source_archive = Path(args.espeak_bundle).resolve()
        if not source_archive.is_file():
            fail(f"--espeak-bundle not found: {source_archive}")
    else:
        wrapper = args.espeak_wrapper or (Path(args.repo) / "scripts" / "build_espeak_plugin_bundle.py")
        wrapper_out = staging_dir / "espeak-wrapper-out"
        wrapper_out.mkdir(parents=True, exist_ok=True)
        source_archive = run_wrapper_espeak(
            Path(wrapper).resolve(),
            Path(args.espeak_legacy_dir).resolve(),
            repo=Path(args.repo).resolve(),
            revision=revision,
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
    version = manifest["plugin_version"]
    validate_semver(str(version), "espeak plugin_version")
    expected_name = f"espeak-{version}-linux-{arch}.tar.gz"
    if source_archive.name != expected_name:
        fail(f"espeak bundle filename {source_archive.name!r} does not match expected {expected_name!r}")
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
        "version": version,
        "manifest": manifest,
        "archive_name": expected_name,
        "staged_path": staged_archive,
        "sha256": digest,
        "size": staged_archive.stat().st_size,
        "catalog_tags": ["espeak", "classic"],
    }


def build_catalog_doc(
    results: list[dict[str, Any]],
    *,
    arch: str,
    url_base: str,
    signer: Optional[Ed25519Signer],
    generated_at: Optional[str],
) -> dict[str, Any]:
    plugins: dict[str, Any] = {}
    for result in sorted(results, key=lambda r: r["engine"]):
        engine = result["engine"]
        version = result["version"]
        manifest = result["manifest"]
        filename = result["archive_name"]
        asset = {
            "variant": "bundled",
            "os": "linux",
            "arch": arch,
            "url": url_base.rstrip("/") + "/" + filename,
            "sha256": result["sha256"],
            "size": result["size"],
            "format": "tar.gz",
        }
        if engine == "espeak":
            ver: dict[str, Any] = {
                "plugin_version": version,
                "engine_protocol": manifest["compatibility"]["engine_protocol"],
                "min_voicego": manifest["compatibility"]["min_voicego"],
                "assets": [asset],
            }
            if manifest.get("voices"):
                ver["voices"] = manifest["voices"]
            if manifest.get("config_schema"):
                ver["config_schema"] = manifest["config_schema"]
            runtime = manifest.get("runtime") or {}
            if runtime.get("model_requirements"):
                ver["model_requirements"] = runtime["model_requirements"]
            plugin = {
                "engine": engine,
                "display_name": manifest.get("display_name") or "eSpeak (classic)",
                "description": manifest.get("description") or "",
                "source_repo": (manifest.get("source") or {}).get("url") or SOURCE_URL,
                "tags": list(result["catalog_tags"]),
                "versions": {version: ver},
            }
        else:
            plugin = catalog_plugin(engine, signer.public_key_b64 if signer is not None else "")
            plugin["versions"] = {version: catalog_version(engine, version, manifest, asset)}
        if signer is not None:
            plugin["publisher_key"] = signer.public_key_b64
        elif "publisher_key" in plugin:
            del plugin["publisher_key"]
        plugins[engine] = plugin
    catalog: dict[str, Any] = {"schema_version": 1}
    if generated_at:
        catalog["generated_at"] = generated_at
    catalog["plugins"] = plugins
    return catalog


def write_sidecar(path: Path, archive_name: str, digest: str) -> None:
    write_file_checked(path, f"{digest}  {archive_name}\n".encode("ascii"))


def write_outputs(
    *,
    out_dir: Path,
    results: list[dict[str, Any]],
    index_bytes: bytes,
    index_sig: Optional[bytes],
    force: bool,
) -> tuple[list[Path], list[Path]]:
    out_dir = out_dir.resolve()
    outputs: list[tuple[Path, Path, str]] = []  # (dest, staged, kind)
    for result in results:
        archive_name = result["archive_name"]
        outputs.append((out_dir / archive_name, result["staged_path"], "archive"))
        outputs.append((out_dir / (archive_name + ".sha256"), Path(""), "sidecar"))
    index_path = out_dir / "plugin-index.json"
    sig_path = out_dir / "plugin-index.json.sig"
    planned_paths = [dest for dest, _, _ in outputs] + [index_path]
    if index_sig is not None:
        planned_paths.append(sig_path)
    else:
        planned_paths.append(sig_path)  # stale signature conflicts without --force too
    if not force:
        existing = [p for p in planned_paths if p.exists() or p.is_symlink()]
        if existing:
            fail(
                "refusing to overwrite existing outputs without --force: "
                + ", ".join(str(p) for p in existing[:4])
                + (" ..." if len(existing) > 4 else "")
            )
    try:
        out_dir.mkdir(parents=True, exist_ok=True)
        for dest, staged, kind in outputs:
            if kind == "archive":
                shutil.copyfile(staged, dest)
                os.chmod(dest, 0o644)
            else:
                result = next(r for r in results if dest.name == r["archive_name"] + ".sha256")
                write_sidecar(dest, result["archive_name"], result["sha256"])
        write_file_checked(index_path, index_bytes)
        if index_sig is not None:
            write_file_checked(sig_path, index_sig)
        elif sig_path.exists() or sig_path.is_symlink():
            sig_path.unlink()
    except OSError as exc:
        fail(f"cannot write catalog outputs: {exc}")
    final_assets: list[Path] = []
    for dest, _, _ in outputs:
        final_assets.append(dest)
    return final_assets, [index_path] + ([sig_path] if index_sig is not None else [])


def publish_catalog(*, release_repo: str, tag: str, assets: list[Path]) -> None:
    if shutil.which("gh") is None:
        fail("--publish requires the GitHub CLI (gh) on PATH")
    view = subprocess.run(
        ["gh", "release", "view", tag, "--repo", release_repo],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        check=False,
    )
    if view.returncode != 0:
        create = subprocess.run(
            [
                "gh",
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
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            check=False,
        )
        if create.returncode != 0:
            tail = " ".join((create.stderr or create.stdout or "").split())[-300:]
            fail(f"gh release create {tag} failed: {tail}")
        print(f"release: created {release_repo}@{tag}")
    else:
        print(f"release: updating {release_repo}@{tag}")
    seen: set[str] = set()
    ordered: list[str] = []
    for path in assets:
        raw = str(path)
        if raw not in seen:
            seen.add(raw)
            ordered.append(raw)
    upload = subprocess.run(
        ["gh", "release", "upload", tag, "--repo", release_repo, "--clobber", *ordered],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        check=False,
    )
    if upload.returncode != 0:
        tail = " ".join((upload.stderr or upload.stdout or "").split())[-300:]
        fail(f"gh release upload {tag} failed: {tail}")
    print(f"published: {len(ordered)} asset(s) to {release_repo}@{tag}")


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

    selected_engines = parse_engines(args)
    overrides = parse_bundle_overrides(args.bundle)
    for engine in overrides:
        if engine not in selected_engines:
            usage_error(f"--bundle {engine}= given but engine {engine} is not selected")

    arch = detect_arch(args.arch)
    revision = args.revision if args.revision is not None else detect_revision(repo)
    if not revision:
        usage_error("--revision must not be empty")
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

    with tempfile.TemporaryDirectory(prefix=".catalog-stage-", dir=str(work_dir)) as scratch_raw:
        scratch = Path(scratch_raw)
        for engine in selected_engines:
            if engine == "espeak":
                result = import_espeak_engine(
                    args,
                    arch=arch,
                    revision=revision,
                    signer=signer,
                    staging_dir=scratch,
                )
            else:
                bundle_dir = legacy_dir_for(engine, args, overrides)
                result = build_legacy_engine(
                    engine,
                    bundle_dir,
                    revision=revision,
                    arch=arch,
                    signer=signer,
                    staging_dir=scratch,
                )
            results.append(result)

        catalog = build_catalog_doc(
            results,
            arch=arch,
            url_base=args.url_base,
            signer=signer,
            generated_at=args.generated_at,
        )
        validate_catalog(catalog)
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
        )
        for result in results:
            print(
                f"built: {out_dir / result['archive_name']} "
                f"({result['size']} bytes, sha256 {result['sha256']})"
            )
        print(f"index: {out_dir / 'plugin-index.json'}")
        if signer is not None:
            print(f"signature: {out_dir / 'plugin-index.json.sig'} (key_id {signer.key_id})")
            print(f"publisher_key: {signer.public_key_b64}")
        else:
            print("unsigned: local dry run (no plugin-index.json.sig)")
        if args.publish:
            publish_catalog(
                release_repo=args.release_repo,
                tag=CATALOG_TAG,
                assets=produced_assets + index_paths,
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
