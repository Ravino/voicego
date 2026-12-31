#!/usr/bin/env python3
"""Pin an external engine release artifact into the plugin upstreams lock.

Reads a GitHub release (or a pre-downloaded ``--from-dir`` release asset
directory), verifies the per-architecture engine tarballs against their
``.sha256``/``.manifest.json`` sidecars when present, extracts the header and
C ABI version from the archive, audits archive safety and updates the
``kind: "engine"`` lock entry plus the matching ``plugins/build-revisions.json``
pin for the current granit plugin version.

Examples::

    # Dry-run from already downloaded release assets (offline):
    python3 scripts/pin_engine_release.py --engine granit --ref v0.1.0 \\
        --commit 8a58f03158e6bef11410dc337468bc3546e8bc45 \\
        --from-dir build/granit-engine-release-v0.1.0

    # Download the release assets, verify, and write lock + build revisions:
    python3 scripts/pin_engine_release.py --engine granit --ref v0.1.0 \
        --write-lock

Use ``--write-lock`` only after reviewing the generated diff.  The tool never
invents hashes: every value comes from verified bytes.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import sys
import tarfile
import tempfile
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Callable, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_upstreams as pu  # noqa: E402
import plugin_build_revisions as pbr  # noqa: E402
import engine_staticlib_audit as esa  # noqa: E402
import engine_contracts as ec  # noqa: E402

REPO_ROOT = SCRIPT_DIR.parent
DEFAULT_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
DEFAULT_REVISIONS = REPO_ROOT / "plugins" / "build-revisions.json"
DEFAULT_WORK_DIR = REPO_ROOT / "build" / "pins"
DEFAULT_ENGINE = "granit"
DEFAULT_ENGINE_PREFIX = "granit"
DEFAULT_LICENSE = "MIT OR Apache-2.0 (engine code and dictionaries; voice packs licensed separately)"


def _contract(engine: str) -> tuple[str, tuple[str, ...], str]:
    try:
        contract = ec.contract_for(engine)
    except ec.EngineContractError as exc:
        raise PinError(str(exc)) from exc
    return (
        contract["header"],
        tuple(contract["staticlib_candidates"]),
        ec.c_prefix_for(engine),
    )


def _default_notes(engine: str) -> str:
    try:
        lib = ec.staticlib_out_for(engine)
        cname = ec.c_name_for(engine)
    except ec.EngineContractError as exc:
        raise PinError(str(exc)) from exc
    runtime = ec.runtime_libs_for(engine) if engine in ec.ENGINE_CONTRACTS else ()
    runtime_note = (
        f", declared runtime libraries ({', '.join('lib/' + name for name in runtime)})"
        if runtime
        else ""
    )
    return (
        f"Pinned {engine}-tts staticlib release consumed by cmd/voicego-engine-{engine}; "
        "artifacts are upstream GitHub release tarballs. The resolver stages only the "
        f"header include/{cname}_tts.h, {lib}{runtime_note}, runtime dictionaries "
        "and licenses; other shared libraries and CLI executables are never "
        "extracted or linked. "
        "Voice packs are delivered separately as pinned data assets from the "
        f"{engine}-voice-packs lock entry."
    )


DEFAULT_NOTES = _default_notes(DEFAULT_ENGINE)
ARCH_RE = re.compile(r"linux-(amd64|arm64)\.tar\.gz$")
SEMVER_RE = re.compile(r"^v?([0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?)$")


class PinError(RuntimeError):
    """The release cannot be verified or pinned safely."""


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _is_regular(path: Path, what: str) -> None:
    try:
        st = os.lstat(path)
    except OSError as exc:
        raise PinError(f"{what}: cannot stat {path}: {exc}") from exc
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        raise PinError(f"{what}: not a regular file: {path}")
    if st.st_size <= 0:
        raise PinError(f"{what}: empty file: {path}")


def _safe_members(tf: tarfile.TarFile, archive: Path) -> list[tuple[tarfile.TarInfo, str]]:
    out: list[tuple[tarfile.TarInfo, str]] = []
    seen: set[str] = set()
    for member in tf.getmembers():
        if member.islnk() or member.issym():
            raise PinError(f"{archive}: link member not allowed: {member.name!r}")
        if not (member.isdir() or member.isreg()):
            raise PinError(f"{archive}: unsupported member type: {member.name!r}")
        name = member.name
        if name.startswith("./"):
            name = name[2:]
        if name.endswith("/") and name != "/":
            name = name[:-1]
        if not name or name == ".":
            if member.isdir():
                continue
            raise PinError(f"{archive}: empty member name")
        if name.startswith("/") or "\\" in name or "\x00" in name:
            raise PinError(f"{archive}: unsafe member name {name!r}")
        parts = name.split("/")
        if any(part in ("", ".", "..") for part in parts):
            raise PinError(f"{archive}: unsafe member path {name!r}")
        if name in seen:
            raise PinError(f"{archive}: duplicate member {name!r}")
        seen.add(name)
        if member.isdir() and member.size != 0:
            raise PinError(f"{archive}: directory {name!r} has data")
        out.append((member, name))
    return out


def _inspect_archive(archive: Path, arch: str, engine: str = DEFAULT_ENGINE) -> dict[str, Any]:
    """Inspect a release tarball for the engine header and staticlib."""
    header_name, static_candidates, _ = _contract(engine)
    _is_regular(archive, "engine archive")
    try:
        with tarfile.open(archive, "r:*") as tf:
            members = _safe_members(tf, archive)
            by_name = {name: member for member, name in members}
            if header_name not in by_name:
                raise PinError(f"{archive}: missing {header_name}")
            staticlib_name = None
            for cand in static_candidates:
                if cand in by_name:
                    staticlib_name = cand
                    break
            if staticlib_name is None:
                raise PinError(f"{archive}: missing one of {', '.join(static_candidates)}")
            declared_runtime = ec.runtime_libs_for(engine)
            missing_runtime = [
                name for name in declared_runtime if f"lib/{name}" not in by_name
            ]
            if missing_runtime:
                raise PinError(
                    f"{archive}: missing declared runtime librar"
                    f"{'y' if len(missing_runtime) == 1 else 'ies'} "
                    f"{', '.join('lib/' + name for name in missing_runtime)}"
                )
            # Only dynamic-runtime contracts restrict lib/*.so to an explicit
            # allowlist. Static-only engines ignore upstream shared libraries
            # (resolver stages only the staticlib/contract files).
            if declared_runtime:
                unexpected_runtime = sorted(
                    name
                    for name in by_name
                    if name.startswith("lib/")
                    and ("/" not in name[4:])
                    and (name.endswith(".so") or ".so." in name)
                    and name[4:] not in declared_runtime
                )
                if unexpected_runtime:
                    raise PinError(
                        f"{archive}: undeclared shared runtime librar"
                        f"{'y' if len(unexpected_runtime) == 1 else 'ies'} in lib/: "
                        f"{', '.join(unexpected_runtime)}"
                    )
            header_info = tf.extractfile(by_name[header_name])
            if header_info is None:
                raise PinError(f"{archive}: header has no data")
            header_bytes = header_info.read()
            info = esa._parse_header(header_bytes, Path(header_name), engine)
            has_dicts = any(
                name.startswith("dicts/") and name.endswith(".tsv") for name in by_name
            )
            return {
                "header_sha256": info["sha256"],
                "abi_major": info["abi_major"],
                "abi_minor": info["abi_minor"],
                "abi_version": info["abi_version"],
                "staticlib": staticlib_name,
                "runtime_libs": list(declared_runtime),
                "has_dicts": has_dicts,
                "file_names": sorted(by_name),
            }
    except PinError:
        raise
    except (tarfile.TarError, OSError, esa.EngineAuditError) as exc:
        raise PinError(f"{archive}: cannot inspect engine archive: {exc}") from exc


def _verify_manifest_files(
    archive_path: Path, manifest: dict[str, Any], archive_name: str
) -> None:
    files = manifest.get("files")
    if not isinstance(files, dict) or not files:
        raise PinError(f"{archive_name}: manifest files map is missing or empty")
    listed_hashes: dict[str, str] = {}
    for rel, digest in files.items():
        if (
            not isinstance(rel, str)
            or not rel
            or rel.startswith("/")
            or "\\" in rel
            or "\x00" in rel
            or any(part in ("", ".", "..") for part in rel.split("/"))
        ):
            raise PinError(f"{archive_name}: manifest has unsafe file path {rel!r}")
        if not isinstance(digest, str) or not pu.SHA256_RE.match(digest):
            raise PinError(f"{archive_name}: manifest file {rel!r} has invalid sha256")
        listed_hashes[rel] = digest
    try:
        with tarfile.open(archive_path, "r:*") as tf:
            members = {name: member for member, name in _safe_members(tf, archive_path)}
            for rel, expected in sorted(listed_hashes.items()):
                member = members.get(rel)
                if member is None:
                    raise PinError(f"{archive_name}: manifest file {rel!r} missing from archive")
                stream = tf.extractfile(member)
                if stream is None:
                    raise PinError(f"{archive_name}: manifest file {rel!r} unreadable")
                digest = hashlib.sha256()
                for chunk in iter(lambda: stream.read(1 << 20), b""):
                    digest.update(chunk)
                if digest.hexdigest() != expected:
                    raise PinError(
                        f"{archive_name}: manifest hash mismatch for {rel!r}: "
                        f"expected {expected}, got {digest.hexdigest()}"
                    )
    except PinError:
        raise
    except (tarfile.TarError, OSError) as exc:
        raise PinError(f"{archive_name}: cannot verify manifest files: {exc}") from exc


def _verify_sha_sidecar(archive_path: Path, archive_name: str, sha: str) -> Optional[Path]:
    sidecar = archive_path.with_name(archive_name + ".sha256")
    if not sidecar.exists():
        return None
    _is_regular(sidecar, f"{archive_name} .sha256 sidecar")
    text = sidecar.read_text(encoding="utf-8", errors="replace").strip()
    parts = text.split()
    if len(parts) < 1 or not pu.SHA256_RE.match(parts[0]):
        raise PinError(f"{sidecar}: malformed sha256 sidecar")
    if parts[0] != sha:
        raise PinError(
            f"{sidecar}: sidecar sha256 {parts[0]} != computed archive sha256 {sha}"
        )
    if len(parts) >= 2 and parts[1].lstrip("*") != archive_name:
        raise PinError(
            f"{sidecar}: sidecar names {parts[1]!r}, expected {archive_name!r}"
        )
    return sidecar


def _candidate_arch_for_archive(name: str) -> Optional[str]:
    match = ARCH_RE.search(name)
    return match.group(1) if match else None


def collect_release_assets(
    source_dir: Path,
    *,
    engine: str,
    ref: str,
    supported_arches: tuple[str, ...] = ("amd64", "arm64"),
) -> list[dict[str, Any]]:
    """Inspect release assets in ``source_dir`` and return verified artifacts."""
    if source_dir.is_symlink() or not source_dir.is_dir():
        raise PinError(f"release asset directory is not a real directory: {source_dir}")
    version_match = SEMVER_RE.match(ref)
    if not version_match:
        raise PinError(f"ref {ref!r} is not a version tag")
    version = version_match.group(1)
    manifests: dict[str, tuple[Path, dict[str, Any]]] = {}
    manifest_paths = sorted(source_dir.glob("*.manifest.json"))
    for path in manifest_paths:
        _is_regular(path, "release manifest")
        try:
            doc = json.loads(path.read_text(encoding="utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise PinError(f"{path}: invalid manifest JSON: {exc}") from exc
        if not isinstance(doc, dict):
            raise PinError(f"{path}: manifest must be an object")
        tag = doc.get("tag")
        if isinstance(tag, str) and tag != ref:
            continue
        if doc.get("version") not in (None, version):
            continue
        archive = doc.get("archive")
        if not isinstance(archive, str) or not archive:
            raise PinError(f"{path}: manifest archive is missing")
        platform = doc.get("platform")
        arch = None
        if isinstance(platform, str) and platform.startswith("linux-"):
            arch = platform[len("linux-") :]
        if arch is None:
            arch = _candidate_arch_for_archive(archive)
        if arch not in supported_arches:
            continue
        if arch in manifests:
            raise PinError(f"{path}: duplicate release manifest for arch {arch}")
        manifests[arch] = (path, doc)

    results: list[dict[str, Any]] = []
    for arch in supported_arches:
        manifest_path: Optional[Path] = None
        manifest: Optional[dict[str, Any]] = None
        if arch in manifests:
            manifest_path, manifest = manifests[arch]
            archive_name = manifest["archive"]
            if not isinstance(archive_name, str) or not archive_name:
                raise PinError(f"{manifest_path}: archive field is invalid")
            archive_path = source_dir / archive_name
        else:
            candidates = []
            for path in sorted(source_dir.iterdir()):
                if not path.is_file() or path.is_symlink():
                    continue
                if path.name.endswith(".tar.gz") and _candidate_arch_for_archive(path.name) == arch:
                    candidates.append(path)
            if len(candidates) != 1:
                raise PinError(
                    f"expected exactly one linux-{arch} release archive in {source_dir}, "
                    f"found {len(candidates)}"
                )
            archive_path = candidates[0]
            archive_name = archive_path.name
        _is_regular(archive_path, f"engine archive {arch}")
        sha = _sha256_file(archive_path)
        size = archive_path.stat().st_size
        if manifest is not None:
            if manifest.get("archive_sha256") not in (None, sha):
                raise PinError(
                    f"{manifest_path}: archive_sha256 {manifest.get('archive_sha256')} != {sha}"
                )
            if manifest.get("version") not in (None, version):
                raise PinError(f"{manifest_path}: manifest version mismatch")
            if manifest.get("tag") not in (None, ref):
                raise PinError(f"{manifest_path}: manifest tag mismatch")
            if isinstance(manifest.get("platform"), str) and manifest["platform"] != f"linux-{arch}":
                raise PinError(f"{manifest_path}: manifest platform mismatch")
            _verify_manifest_files(archive_path, manifest, archive_name)
        _verify_sha_sidecar(archive_path, archive_name, sha)
        info = _inspect_archive(archive_path, arch, engine)
        if manifest is not None:
            files = manifest.get("files") if isinstance(manifest.get("files"), dict) else {}
            header_name, static_name_candidates, _ = _contract(engine)
            listed = files.get(header_name)
            if listed is not None and listed != info["header_sha256"]:
                raise PinError(
                    f"{manifest_path}: header hash {listed} != archive header {info['header_sha256']}"
                )
            static_candidates = [c for c in static_name_candidates if c in files]
            if static_candidates:
                expected_static = files[static_candidates[0]]
                with tarfile.open(archive_path, "r:*") as tf:
                    member = tf.getmember(static_candidates[0])
                    stream = tf.extractfile(member)
                    if stream is None:
                        raise PinError(f"{archive_path}: staticlib unreadable")
                    digest = hashlib.sha256()
                    for chunk in iter(lambda: stream.read(1 << 20), b""):
                        digest.update(chunk)
                    if digest.hexdigest() != expected_static:
                        raise PinError(f"{manifest_path}: staticlib hash mismatch")
                    info["staticlib_sha256"] = digest.hexdigest()
                    runtime_hashes: dict[str, str] = {}
                    for runtime_name in ec.runtime_libs_for(engine):
                        rel = f"lib/{runtime_name}"
                        expected_runtime = files.get(rel)
                        if expected_runtime is None:
                            continue
                        runtime_member = tf.getmember(rel)
                        runtime_stream = tf.extractfile(runtime_member)
                        if runtime_stream is None:
                            raise PinError(f"{archive_path}: runtime library {rel} unreadable")
                        runtime_digest = hashlib.sha256()
                        for chunk in iter(lambda: runtime_stream.read(1 << 20), b""):
                            runtime_digest.update(chunk)
                        if runtime_digest.hexdigest() != expected_runtime:
                            raise PinError(
                                f"{manifest_path}: runtime library {rel} hash mismatch"
                            )
                        runtime_hashes[rel] = runtime_digest.hexdigest()
                    if runtime_hashes:
                        info["runtime_lib_sha256"] = runtime_hashes
        results.append(
            {
                "arch": arch,
                "archive": archive_name,
                "path": archive_path,
                "sha256": sha,
                "size": size,
                "manifest": str(manifest_path) if manifest_path else None,
                "info": info,
            }
        )
    return results


def download_release_assets(
    *,
    repo: str,
    ref: str,
    out_dir: Path,
    work_dir: Path,
    token: str = "",
) -> Path:
    """Download the release tarballs and sidecars into ``out_dir``."""
    headers = pu._exchange_headers(token)
    tag, assets = pu._get_release(
        pu._fetch_json, pu.DEFAULT_GITHUB_API_URL, headers, repo, ref
    )
    if tag != ref:
        raise PinError(f"GitHub release tag {tag!r} != requested {ref!r}")
    wanted: list[dict[str, Any]] = []
    for asset in assets:
        name = asset["name"]
        if _candidate_arch_for_archive(name):
            wanted.append(asset)
        elif name.endswith(".tar.gz.sha256") or name.endswith(".manifest.json"):
            # Sidecars are fetched alongside engine tarballs.
            if any(
                name == a["name"] + ".sha256"
                or name
                == a["name"][: -len(".tar.gz")] + ".manifest.json"
                for a in assets
                if _candidate_arch_for_archive(a["name"])
            ):
                wanted.append(asset)
    if not wanted:
        raise PinError(f"release {repo}@{ref} has no engine tarball assets")
    out_dir.mkdir(parents=True, exist_ok=True)
    if out_dir.is_symlink() or not out_dir.is_dir():
        raise PinError(f"download directory is not a real directory: {out_dir}")
    for asset in wanted:
        dest = out_dir / asset["name"]
        if not asset.get("url"):
            raise PinError(f"release asset {asset['name']!r} has no download URL")
        request = urllib.request.Request(
            asset["url"], headers={"User-Agent": pu.USER_AGENT}, method="GET"
        )
        try:
            with urllib.request.urlopen(request, timeout=pu.HTTP_TIMEOUT) as response:
                final = response.geturl()
                if not final.startswith("https://"):
                    raise PinError(f"download redirected to non-https URL: {final}")
                with dest.open("wb") as fh:
                    while True:
                        chunk = response.read(1 << 20)
                        if not chunk:
                            break
                        fh.write(chunk)
        except PinError:
            raise
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            raise PinError(f"cannot download {asset['url']}: {exc}") from exc
        if isinstance(asset.get("size"), int) and dest.stat().st_size != asset["size"]:
            raise PinError(
                f"downloaded {asset['name']} size {dest.stat().st_size} != API size {asset['size']}"
            )
    return out_dir


def resolve_commit(repo: str, ref: str, explicit: Optional[str], token: str = "") -> str:
    if explicit is not None:
        if not pu.COMMIT_RE.fullmatch(explicit):
            raise PinError(f"commit must be 40 lowercase hex characters, got {explicit!r}")
        return explicit
    headers = pu._exchange_headers(token)
    try:
        return pu._get_tag_commit(pu._fetch_json, pu.DEFAULT_GITHUB_API_URL, headers, repo, ref)
    except pu.UpstreamError as exc:
        raise PinError(f"cannot resolve tag {ref!r} commit in {repo}: {exc}") from exc


def build_lock_entry(
    *,
    lock: dict[str, Any],
    engine: str,
    repo: str,
    ref: str,
    commit: str,
    artifacts: list[dict[str, Any]],
    min_glibc: str,
    license_value: Optional[str],
    notes: Optional[str],
) -> dict[str, Any]:
    version_match = SEMVER_RE.match(ref)
    if not version_match:
        raise PinError(f"ref {ref!r} is not a semantic version tag")
    version = version_match.group(1)
    existing: Optional[dict[str, Any]] = None
    for entry in lock.get("entries", []):
        if (
            isinstance(entry, dict)
            and entry.get("kind") == "engine"
            and isinstance(entry.get("engine"), dict)
            and entry["engine"].get("name") == engine
        ):
            existing = entry
            break
    entry_id = existing["id"] if existing else f"{engine}-engine"
    header_hashes = {a["info"]["header_sha256"] for a in artifacts}
    if len(header_hashes) != 1:
        raise PinError(f"header hashes differ across architectures: {sorted(header_hashes)}")
    abis = {(a["info"]["abi_major"], a["info"]["abi_minor"]) for a in artifacts}
    if len(abis) != 1:
        raise PinError(f"C ABI versions differ across architectures: {sorted(abis)}")
    abi_major, abi_minor = next(iter(abis))
    existing_artifacts = {}
    if existing:
        for art in existing.get("expected_artifacts", []):
            if isinstance(art, dict) and isinstance(art.get("arch"), str):
                existing_artifacts[art["arch"]] = art
    expected_artifacts = []
    for artifact in sorted(artifacts, key=lambda a: a["arch"]):
        arch = artifact["arch"]
        art_id = existing_artifacts.get(arch, {}).get("id") or f"{engine}-engine-{arch}"
        expected_artifacts.append(
            {
                "id": art_id,
                "arch": arch,
                "archive": artifact["archive"],
                "url": f"https://github.com/{repo}/releases/download/{ref}/{artifact['archive']}",
                "sha256": artifact["sha256"],
                "size": artifact["size"],
            }
        )
    entry: dict[str, Any] = dict(existing) if existing else {}
    entry.update(
        {
            "id": entry_id,
            "kind": "engine",
            "repo": repo,
            "ref": ref,
            "commit": commit,
            "watched": "releases",
            "track_latest": True,
            "release_tag_pattern": (existing or {}).get("release_tag_pattern")
            or r"^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
            "asset_watch": "all",
            "source_url": f"https://github.com/{repo}/releases/tag/{ref}",
            "license": license_value
            or (existing or {}).get("license")
            or DEFAULT_LICENSE,
            "build_recipe_id": (existing or {}).get("build_recipe_id")
            or f"{engine}-engine-release-v1",
            "artifact_source": "upstream",
            "notes": notes if notes is not None else (existing or {}).get("notes", DEFAULT_NOTES),
            "engine": {
                "name": engine,
                "version": version,
                "c_abi": {"major": abi_major, "minor": abi_minor},
                "header_sha256": next(iter(header_hashes)),
                "supported_arches": sorted(a["arch"] for a in artifacts),
                "min_glibc": min_glibc,
            },
            "expected_artifacts": sorted(expected_artifacts, key=lambda a: a["id"]),
        }
    )
    entry.pop("needs_pin", None)
    entry.pop("inputs", None)
    return entry


def _write_json_atomic(path: Path, payload: Any) -> None:
    if path.is_symlink():
        raise PinError(f"refusing to write symlink path {path}")
    text = json.dumps(payload, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}-", dir=str(path.parent))
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument("--lock", type=Path, default=DEFAULT_LOCK, help="upstream lock path")
    parser.add_argument("--revisions", type=Path, default=DEFAULT_REVISIONS, help="build revisions path")
    parser.add_argument("--engine", default=DEFAULT_ENGINE, help="engine name (default: granit)")
    parser.add_argument("--github-repo", default=None, help="owner/name GitHub repository (default: from existing lock entry)")
    parser.add_argument("--ref", required=True, help="release tag, for example v0.1.0")
    parser.add_argument("--commit", default=None, help="engine source commit (40 hex); required offline")
    parser.add_argument("--from-dir", type=Path, default=None, help="local directory with downloaded release assets (offline)")
    parser.add_argument("--work-dir", type=Path, default=DEFAULT_WORK_DIR, help="scratch download/summary directory")
    parser.add_argument("--min-glibc", default="2.31", help="minimum host glibc baseline for the engine artifacts (default: 2.31)")
    parser.add_argument("--license", default=None, help="override lock license description")
    parser.add_argument("--notes", default=None, help="override lock notes")
    parser.add_argument("--write-lock", action="store_true", help="atomically update --lock and --revisions")
    parser.add_argument("--write-revisions", action="store_true", help="atomically update --revisions only")
    parser.add_argument("--summary-out", type=Path, default=None, help="JSON pin summary path (default: <work-dir>/pin-summary.json)")
    return parser


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        if not args.ref or not isinstance(args.ref, str):
            raise PinError("--ref is required")
        lock = pu.load_lock(args.lock)
        existing = None
        for entry in lock.get("entries", []):
            if (
                isinstance(entry, dict)
                and entry.get("kind") == "engine"
                and isinstance(entry.get("engine"), dict)
                and entry["engine"].get("name") == args.engine
            ):
                existing = entry
                break
        repo = args.github_repo or (existing or {}).get("repo")
        if not isinstance(repo, str) or not pu.REPO_RE.match(repo):
            raise PinError(
                "--github-repo is required when the lock has no matching engine entry"
            )
        asset_dir: Path
        if args.from_dir is not None:
            asset_dir = args.from_dir
        else:
            asset_dir = args.work_dir / "release" / args.engine / args.ref
            download_release_assets(
                repo=repo,
                ref=args.ref,
                out_dir=asset_dir,
                work_dir=args.work_dir,
                token=os.environ.get(pu.DEFAULT_TOKEN_ENV, ""),
            )
        artifacts = collect_release_assets(asset_dir, engine=args.engine, ref=args.ref)
        commit = resolve_commit(repo, args.ref, args.commit, token=os.environ.get(pu.DEFAULT_TOKEN_ENV, ""))
        new_entry = build_lock_entry(
            lock=lock,
            engine=args.engine,
            repo=repo,
            ref=args.ref,
            commit=commit,
            artifacts=artifacts,
            min_glibc=args.min_glibc,
            license_value=args.license,
            notes=args.notes if args.notes is not None else (None if existing else _default_notes(args.engine)),
        )
        new_lock = dict(lock)
        entries = [e for e in lock.get("entries", []) if not (isinstance(e, dict) and e.get("id") == new_entry["id"])]
        entries.append(new_entry)
        entries.sort(key=lambda e: e["id"])
        new_lock["entries"] = entries
        errors = pu.validate_lock(new_lock)
        if errors:
            raise PinError(f"updated lock is invalid: {errors[0]}")
        plugin_repo = args.lock.resolve().parent.parent if args.lock.resolve().parent.name == "plugins" else REPO_ROOT
        plugin_version = pbr.detect_plugin_version(args.engine, plugin_repo)
        revisions_doc = json.loads(args.revisions.read_text(encoding="utf-8")) if args.revisions.exists() else {
            "schema_version": 1,
            "revisions": {},
        }
        if args.revisions.is_symlink():
            raise PinError(f"refusing to read symlink revisions path {args.revisions}")
        pbr.validate_pins_document(revisions_doc, str(args.revisions))
        new_revisions = json.loads(json.dumps(revisions_doc))
        engine_pins = new_revisions["revisions"].setdefault(args.engine, {})
        previous_pin = engine_pins.get(plugin_version)
        if previous_pin is not None and previous_pin != commit:
            raise PinError(
                f"{args.engine}@{plugin_version} is already pinned to {previous_pin}; "
                f"bump pluginVersion before pinning {commit} (catalog archives are immutable)"
            )
        revision_changed = previous_pin is None
        engine_pins[plugin_version] = commit
        errors = pbr.validate_pins_document(new_revisions, str(args.revisions))
        summary = {
            "schema_version": 1,
            "engine": args.engine,
            "repo": repo,
            "ref": args.ref,
            "commit": commit,
            "plugin_version": plugin_version,
            "plugin_revision_pin": commit,
            "assets_dir": str(asset_dir.resolve()),
            "artifacts": [
                {
                    "arch": a["arch"],
                    "archive": a["archive"],
                    "sha256": a["sha256"],
                    "size": a["size"],
                    "header_sha256": a["info"]["header_sha256"],
                    "abi_major": a["info"]["abi_major"],
                    "abi_minor": a["info"]["abi_minor"],
                    "staticlib": a["info"]["staticlib"],
                    "runtime_libs": a["info"].get("runtime_libs", []),
                    "runtime_lib_sha256": a["info"].get("runtime_lib_sha256", {}),
                    "has_dicts": a["info"]["has_dicts"],
                }
                for a in artifacts
            ],
            "lock_entry": new_entry,
            "lock_changed": new_lock != lock,
            "revisions_changed": revision_changed or new_revisions != revisions_doc,
        }
        write_lock = args.write_lock or args.write_revisions
        if args.write_lock:
            _write_json_atomic(args.lock, new_lock)
            _write_json_atomic(args.revisions, new_revisions)
        elif args.write_revisions:
            _write_json_atomic(args.revisions, new_revisions)
        summary["written"] = {
            "lock": bool(args.write_lock),
            "revisions": bool(args.write_lock or args.write_revisions),
        }
        summary_path = args.summary_out or (args.work_dir / "pin-summary.json")
        _write_json_atomic(summary_path, summary)
        if args.write_lock:
            print(f"pinned {args.engine}@{args.ref} ({commit}) into {args.lock} and {args.revisions}")
        else:
            print(json.dumps(new_entry, indent=2, sort_keys=True, ensure_ascii=False))
            print(f"summary: {summary_path}")
        return 0
    except (PinError, pu.LockError, pbr.BuildRevisionError, OSError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
