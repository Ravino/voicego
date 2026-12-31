#!/usr/bin/env python3
"""Build the classic espeak signed plugin bundle (schema 2) for v2.7.

This is a frozen legacy pre-1.1.0 release/packaging wrapper around
cmd/voicego-engine-espeak/build_bundle_legacy.py (the legacy bundled-libespeak
builder). The new external staticlib path is
cmd/voicego-engine-espeak/build_bundle.py. It consumes a legacy classic-espeak
bundle (or runs build_bundle_legacy.py into a scratch dir under build/),
validates its files, emits a schema-2 manifest (plugin.json) with the
classic espeak runtime_config, requirements and the catalog-owned espeak-data
asset descriptor, packs a deterministic .tar.gz archive, optionally signs
plugin.json with an external ed25519 release key, and optionally writes a
plugin-catalog entry (+ signature) for the bundle. Catalog generation requires
a pinned espeak-data build manifest (--espeak-data-manifest).

The signing key is intentionally NOT stored in the repository. Pass
--signing-key with a PKCS#8 PEM Ed25519 private key and --key-id; use
--allow-unsigned only for local test bundles. Catalog publication is an owner/
CI step outside this script (see docs/INSTALL.md classic espeak section).

Exit codes: 0 success, 1 build/validation failure, 2 usage/tool error.
"""
from __future__ import annotations

import argparse
import base64
import gzip
import hashlib
import io
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_plugin_catalog as catalog_builder  # noqa: E402
import native_bundle_common as native  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402

REPO_DEFAULT = Path(__file__).resolve().parent.parent
LEGACY_BUILDER_REL = "cmd/voicego-engine-espeak/build_bundle_legacy.py"
REQUIRED_BINARY = "voicego-engine-espeak"
REQUIRED_EXAMPLE = "espeak.example.toml"
REQUIRED_LICENSE_SUFFIX = "-LICENSE.txt"
SEMVER_RE = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$"
)
MANIFEST_SIG_DOMAIN = common.MANIFEST_SIG_DOMAIN
INDEX_SIG_DOMAIN = common.INDEX_SIG_DOMAIN
DEFAULT_URL_BASE = common.DEFAULT_URL_BASE


def fail(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(1)


def usage_error(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(2)


def classic_config_schema() -> dict:
    """Return the classic eSpeak config schema from the central metadata."""
    return metadata.config_schema("espeak")

def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def canonical_json(obj: object) -> bytes:
    return (json.dumps(obj, indent=2, ensure_ascii=False) + "\n").encode("utf-8")


def read_regular(path: Path, what: str) -> bytes:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if not path.is_file() or path.is_symlink():
        fail(f"{what} is not a regular file: {path}")
    try:
        return path.read_bytes()
    except OSError as exc:
        fail(f"cannot read {what} {path}: {exc}")


def validate_relative_name(name: str) -> None:
    if not name or name.startswith("/") or "\\" in name or "\x00" in name:
        fail(f"unsafe bundle file name: {name!r}")
    parts = name.split("/")
    if any(p in ("", ".", "..") for p in parts):
        fail(f"non-canonical bundle file name: {name!r}")
    if len(name) > 1024 or any(len(p) > 255 for p in parts):
        fail(f"bundle file name too long: {name!r}")
    if name in ("plugin.json", "plugin.json.sig"):
        fail(f"legacy bundle must not contain {name}")


def validate_legacy_bundle(bundle: Path) -> tuple[dict, dict[str, bytes]]:
    manifest_path = bundle / "manifest.json"
    raw = read_regular(manifest_path, "legacy manifest")
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"legacy manifest.json is not valid JSON: {exc}")
    if not isinstance(doc, dict):
        fail("legacy manifest.json must be a JSON object")
    if doc.get("schema_version") != 1:
        fail(f"legacy manifest schema_version={doc.get('schema_version')!r}, want 1")
    if doc.get("engine") != "espeak":
        fail(f"legacy manifest engine={doc.get('engine')!r}, want espeak")
    version = doc.get("plugin_version")
    if not isinstance(version, str) or not SEMVER_RE.match(version):
        fail(f"legacy manifest plugin_version={version!r} is not strict SemVer")
    files = doc.get("files")
    if not isinstance(files, dict) or not files:
        fail("legacy manifest files must be a non-empty object")

    contents: dict[str, bytes] = {}
    for name, entry in files.items():
        if not isinstance(name, str) or not isinstance(entry, dict):
            fail(f"invalid legacy files entry: {name!r}")
        validate_relative_name(name)
        if name == "manifest.json":
            fail("legacy manifest files must not list manifest.json")
        path = bundle / name
        data = read_regular(path, f"bundle file {name}")
        digest = entry.get("sha256")
        if not isinstance(digest, str) or len(digest) != 64 or any(c not in "0123456789abcdef" for c in digest):
            fail(f"legacy manifest {name}: invalid sha256")
        if sha256_bytes(data) != digest:
            fail(f"legacy bundle {name}: sha256 mismatch")
        mode = entry.get("mode")
        if mode not in ("0644", "0755"):
            fail(f"legacy bundle {name}: unsupported mode {mode!r}")
        actual_mode = f"{path.lstat().st_mode & 0o777:04o}"
        if actual_mode != mode:
            fail(f"legacy bundle {name}: mode {actual_mode}, manifest says {mode}")
        contents[name] = data

    # Reject unlisted files (except manifest.json) so the bundle archive is exact.
    for child in sorted(bundle.rglob("*")):
        if child.is_dir() and not child.is_symlink():
            continue
        rel = child.relative_to(bundle).as_posix()
        if rel == "manifest.json":
            continue
        if rel not in contents:
            fail(f"legacy bundle contains unlisted file: {rel}")

    if REQUIRED_BINARY not in contents:
        fail(f"legacy bundle missing binary {REQUIRED_BINARY}")
    if files[REQUIRED_BINARY]["mode"] != "0755":
        fail(f"legacy bundle binary {REQUIRED_BINARY} is not mode 0755")
    if REQUIRED_EXAMPLE not in contents:
        fail(f"legacy bundle missing config template {REQUIRED_EXAMPLE}")
    if files[REQUIRED_EXAMPLE]["mode"] != "0644":
        fail(f"legacy bundle template {REQUIRED_EXAMPLE} is not mode 0644")
    licenses = [
        n
        for n, d in contents.items()
        if d and (n.rsplit("/", 1)[-1] == "LICENSE.txt" or n.endswith(REQUIRED_LICENSE_SUFFIX))
    ]
    if not licenses:
        fail("legacy bundle has no non-empty *-LICENSE.txt file")
    return doc, contents


def validate_native_bundle(bundle: Path) -> tuple[dict, dict[str, bytes], bytes]:
    """Validate a builder-produced schema-2 bundle directory."""
    manifest_path = bundle / "plugin.json"
    raw_manifest = read_regular(manifest_path, "plugin.json")
    try:
        manifest = json.loads(raw_manifest.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"plugin.json is not valid JSON: {exc}")
    try:
        common.validate_manifest(manifest)
    except Exception as exc:
        fail(f"plugin.json failed manifest validation: {exc}")
    if manifest.get("schema_version") != 2:
        fail(f"plugin.json schema_version={manifest.get('schema_version')!r}, want 2")
    if manifest.get("engine") != "espeak":
        fail(f"plugin.json engine={manifest.get('engine')!r}, want espeak")
    files = manifest.get("files")
    if not isinstance(files, dict) or not files:
        fail("plugin.json files must be a non-empty object")
    contents: dict[str, bytes] = {}
    for name, entry in files.items():
        if not isinstance(name, str) or not isinstance(entry, dict):
            fail(f"invalid plugin.json files entry: {name!r}")
        if name in ("plugin.json", "plugin.json.sig", "manifest.json"):
            fail(f"plugin.json must not list reserved file {name}")
        path = bundle / name
        data = read_regular(path, f"bundle file {name}")
        if entry.get("sha256") != sha256_bytes(data):
            fail(f"bundle {name}: sha256 mismatch with plugin.json")
        if entry.get("size") != len(data):
            fail(f"bundle {name}: size mismatch with plugin.json")
        mode = f"{path.lstat().st_mode & 0o777:04o}"
        if entry.get("mode") != mode:
            fail(f"bundle {name}: mode {mode}, manifest says {entry.get('mode')}")
        contents[name] = data
    # Reject unlisted files and non-regular entries.
    for child in sorted(bundle.rglob("*")):
        if child.is_symlink():
            fail(f"symlink not allowed in bundle: {child.relative_to(bundle)}")
        if child.is_dir():
            continue
        rel = child.relative_to(bundle).as_posix()
        if rel == "plugin.json":
            continue
        if rel not in contents:
            fail(f"bundle contains unlisted file: {rel}")
    if REQUIRED_BINARY not in contents:
        fail(f"bundle missing binary {REQUIRED_BINARY}")
    if "lib/libespeak.so.1" not in contents:
        fail("bundle missing lib/libespeak.so.1")
    if not any(n.endswith(REQUIRED_LICENSE_SUFFIX) for n in contents):
        fail("bundle has no *-LICENSE.txt file")
    return manifest, contents, raw_manifest


def run_native_builder(
    args: argparse.Namespace, repo: Path, scratch: Path, arch: str, revision: str
) -> tuple[Path, Path]:
    builder = repo / LEGACY_BUILDER_REL
    if not builder.is_file():
        fail(f"espeak builder not found: {builder}")
    out = scratch / "espeak-bundle"
    sidecar = scratch / native.sidecar_name("espeak")
    report = scratch / native.report_name("espeak")
    cmd = [
        sys.executable,
        str(builder),
        "--repo",
        str(repo),
        "--out",
        str(out),
        "--sidecar-out",
        str(sidecar),
        "--report",
        str(report),
        "--revision",
        revision,
    ]
    if arch in ("amd64", "arm64"):
        cmd += ["--arch", arch]
    for flag, value in (
        ("--go", args.go),
        ("--espeak-root", args.espeak_root),
        ("--include-dir", args.include_dir),
        ("--lib-dir", args.lib_dir),
        ("--license", args.license),
        ("--version", args.version),
        ("--patchelf", args.patchelf),
    ):
        if value:
            cmd += [flag, value]
    for value in args.runtime_lib_dir or []:
        cmd += ["--runtime-lib-dir", value]
    env = os.environ.copy()
    env["TMPDIR"] = str(scratch)
    try:
        proc = subprocess.run(cmd, cwd=str(repo), env=env, check=False)
    except OSError as exc:
        fail(f"cannot run espeak builder: {exc}")
    if proc.returncode != 0:
        fail(f"espeak builder failed with exit {proc.returncode}")
    if not sidecar.is_file():
        fail(f"espeak builder did not produce host-requirements sidecar {sidecar}")
    return out, sidecar


def validate_host_sidecar(path: Path) -> dict:
    raw = read_regular(path, "host requirements sidecar")
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"host requirements sidecar is not valid JSON: {exc}")
    try:
        common.validate_host_requirements(doc, "espeak host requirements")
    except Exception as exc:
        fail(f"invalid host requirements sidecar: {exc}")
    return doc


def detect_arch(value: str | None) -> str:
    raw = (value or platform.machine()).strip()
    mapping = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "aarch64": "arm64",
        "arm64": "arm64",
        "armv7l": "arm",
        "armhf": "arm",
        "i386": "386",
        "i686": "386",
        "riscv64": "riscv64",
    }
    arch = mapping.get(raw.lower(), raw.lower())
    if not re.match(r"^[a-z0-9][a-z0-9_-]*$", arch):
        usage_error(f"invalid architecture: {raw!r}")
    return arch


def detect_revision(repo: Path) -> str:
    try:
        out = subprocess.check_output(
            ["git", "-C", str(repo), "rev-parse", "--short=12", "HEAD"],
            stderr=subprocess.DEVNULL,
            timeout=10,
        )
        rev = out.decode("ascii", "strict").strip()
        if re.match(r"^[0-9a-f]{7,40}$", rev):
            return rev
    except (OSError, subprocess.SubprocessError, UnicodeDecodeError):
        pass
    return "source"


def sign_ed25519(domain: bytes, data: bytes, key_path: Path, key_id: str) -> tuple[bytes, str]:
    """Return (signature envelope JSON bytes, raw public key base64)."""
    if not key_id or any(c.isspace() for c in key_id):
        usage_error("--key-id must be a non-empty token without whitespace")
    key_bytes = read_regular(key_path, "signing key")
    try:
        from cryptography.hazmat.primitives import serialization
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

        try:
            priv = serialization.load_pem_private_key(key_bytes, password=None)
        except Exception as exc:
            fail(f"cannot load PKCS#8 PEM Ed25519 signing key {key_path}: {exc}")
        if not isinstance(priv, Ed25519PrivateKey):
            fail(f"signing key {key_path} is not an Ed25519 private key")
        signature = priv.sign(domain + data)
        raw_pub = priv.public_key().public_bytes(
            encoding=serialization.Encoding.Raw,
            format=serialization.PublicFormat.Raw,
        )
    except ImportError:
        signature, raw_pub = sign_ed25519_openssl(domain + data, key_path)
    envelope = {
        "key_id": key_id,
        "sig": base64.b64encode(signature).decode("ascii"),
    }
    return canonical_json(envelope), base64.b64encode(raw_pub).decode("ascii")


def sign_ed25519_openssl(message: bytes, key_path: Path) -> tuple[bytes, bytes]:
    try:
        signature = subprocess.check_output(
            ["openssl", "pkeyutl", "-sign", "-rawin", "-inkey", str(key_path)],
            input=message,
            stderr=subprocess.PIPE,
            timeout=30,
        )
        der = subprocess.check_output(
            ["openssl", "pkey", "-in", str(key_path), "-pubout", "-outform", "DER"],
            stderr=subprocess.PIPE,
            timeout=30,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        fail(f"cannot sign with openssl: {exc}")
    if len(signature) != 64:
        fail("openssl produced an unexpected Ed25519 signature length")
    if len(der) < 32:
        fail("openssl produced an unexpected Ed25519 public key")
    return signature, der[-32:]


def _tar_header(name: str, size: int, mode: int) -> bytes:
    raw_name = name.encode("ascii")
    if len(raw_name) > 100:
        fail(f"tar member name too long for USTAR: {name!r}")
    h = bytearray(512)
    h[0 : len(raw_name)] = raw_name
    h[100:108] = f"{mode:07o}\0".encode("ascii")
    h[108:116] = b"0000000\0"
    h[116:124] = b"0000000\0"
    h[124:136] = f"{size:011o}\0".encode("ascii")
    h[136:148] = b"00000000000\0"
    h[148:156] = b"        "
    h[156:157] = b"0"
    h[257:263] = b"ustar\0"
    h[263:265] = b"00"
    checksum = sum(h)
    h[148:156] = f"{checksum:06o}\0 ".encode("ascii")
    return bytes(h)


def write_tar_gz(path: Path, entries: list[tuple[str, bytes, int]]) -> None:
    """Write a deterministic single-member tar.gz with canonical root files.

    The uncompressed tar stream ends immediately after the two zero end
    blocks with no record padding, matching the Go archive reader's strict
    "zero uncompressed bytes after the end marker" check.
    """
    entries = sorted(entries, key=lambda e: e[0])
    tar_bytes = bytearray()
    for name, data, mode in entries:
        tar_bytes += _tar_header(name, len(data), mode)
        tar_bytes += data
        pad = (-len(data)) % 512
        if pad:
            tar_bytes += b"\0" * pad
    tar_bytes += b"\0" * 1024
    gz_buffer = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=gz_buffer, mtime=0, compresslevel=9) as gz:
        gz.write(bytes(tar_bytes))
    try:
        with open(path, "wb") as f:
            f.write(gz_buffer.getvalue())
    except OSError as exc:
        fail(f"cannot write {path}: {exc}")


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Build the classic espeak signed schema-2 plugin bundle (v2.7).",
    )
    parser.add_argument("--repo", default=str(REPO_DEFAULT), help="repository root")
    parser.add_argument("--input-dir", help="existing legacy bundle directory (skips build_bundle.py)")
    parser.add_argument("--out-dir", default=None, help="output directory (default <repo>/build/plugin-bundles)")
    parser.add_argument("--force", action="store_true", help="overwrite existing output files")
    parser.add_argument("--arch", default=None, help="target architecture (default host GOARCH name)")
    parser.add_argument("--revision", default=None, help="manifest source.revision (default git short hash)")
    parser.add_argument("--url-base", default=DEFAULT_URL_BASE, help="catalog asset URL base")
    parser.add_argument("--signing-key", help="PKCS#8 PEM Ed25519 private key (external, never in repo)")
    parser.add_argument("--key-id", default="", help="signature key_id matching the trust key ring")
    parser.add_argument("--allow-unsigned", action="store_true", help="build an unsigned test bundle")
    parser.add_argument("--catalog-out", help="write a plugin-catalog JSON fragment for this bundle")
    parser.add_argument(
        "--espeak-data-manifest",
        help="pinned classic espeak-data build manifest (required with --catalog-out)",
    )
    parser.add_argument("--go", help="go command forwarded to the espeak builder")
    parser.add_argument("--espeak-root", help="classic espeak prefix forwarded to the espeak builder")
    parser.add_argument("--include-dir", help="classic espeak include dir forwarded to the espeak builder")
    parser.add_argument("--lib-dir", help="classic espeak lib dir forwarded to the espeak builder")
    parser.add_argument("--runtime-lib-dir", action="append", default=[], help="extra runtime library search dir forwarded to builder")
    parser.add_argument("--license", help="license file forwarded to the espeak builder")
    parser.add_argument("--version", help="plugin version override forwarded to the espeak builder")
    parser.add_argument("--patchelf", help="patchelf binary forwarded to the espeak builder")
    parser.add_argument("--host-requirements", help="host-requirements sidecar for --input-dir audit verification")
    args = parser.parse_args()

    repo = Path(args.repo).resolve()
    out_dir = Path(args.out_dir).resolve() if args.out_dir else (repo / "build/plugin-bundles")
    if out_dir == Path("/") or out_dir == Path.home():
        usage_error(f"refusing unsafe output directory: {out_dir}")
    signed = bool(args.signing_key)
    if signed and args.allow_unsigned:
        usage_error("--signing-key and --allow-unsigned are mutually exclusive")
    if not signed and not args.allow_unsigned:
        usage_error("signing is required: pass --signing-key FILE --key-id ID (or --allow-unsigned for local tests)")
    if signed and not args.key_id:
        usage_error("--key-id is required with --signing-key")
    if args.catalog_out and not signed:
        usage_error("--catalog-out requires --signing-key (catalog entries need publisher_key and a signature)")
    if args.catalog_out and not args.espeak_data_manifest:
        usage_error("--catalog-out requires --espeak-data-manifest PATH (pinned espeak-data SHA-256/size)")
    if args.espeak_data_manifest and not args.catalog_out:
        usage_error("--espeak-data-manifest requires --catalog-out")

    arch = detect_arch(args.arch)
    revision = args.revision or detect_revision(repo)

    scratch_parent = repo / "build"
    scratch_parent.mkdir(parents=True, exist_ok=True)
    scratch = Path(tempfile.mkdtemp(prefix=".espeak-w6-", dir=str(scratch_parent)))
    try:
        sidecar_source: Path | None = None
        native_bundle = False
        if args.input_dir:
            bundle_dir = Path(args.input_dir).resolve()
            if not bundle_dir.is_dir():
                usage_error(f"--input-dir is not a directory: {bundle_dir}")
            if (bundle_dir / "plugin.json").is_file():
                native_bundle = True
        else:
            bundle_dir, sidecar_source = run_native_builder(args, repo, scratch, arch, revision)
            native_bundle = True

        archive_entries: list[tuple[str, bytes, int]] = []
        if native_bundle:
            manifest, contents, manifest_bytes = validate_native_bundle(bundle_dir)
            version = manifest.get("plugin_version")
            if not isinstance(version, str) or not SEMVER_RE.match(version):
                fail(f"plugin.json plugin_version={version!r} is not strict SemVer")
            if sidecar_source is None and args.host_requirements:
                sidecar_source = Path(args.host_requirements).resolve()
            if sidecar_source is None:
                for candidate in (
                    bundle_dir.parent / native.sidecar_name("espeak"),
                    bundle_dir / native.sidecar_name("espeak"),
                ):
                    if candidate.is_file():
                        sidecar_source = candidate
                        break
            if sidecar_source is None or not sidecar_source.is_file():
                fail(
                    "native espeak bundle requires its host-requirements sidecar "
                    f"({native.sidecar_name('espeak')}); pass --host-requirements"
                )
            validate_host_sidecar(sidecar_source)
            try:
                native.audit_bundle_or_raise(
                    bundle_dir,
                    "espeak",
                    arch=arch if arch in ("amd64", "arm64") else "amd64",
                    existing_sidecar=sidecar_source,
                )
            except native.BundleError as exc:
                fail(f"bundle failed verification audit: {exc}")
            for name, data in sorted(contents.items()):
                mode = manifest["files"][name]["mode"]
                archive_entries.append((name, data, 0o755 if mode == "0755" else 0o644))
            archive_entries.append(("plugin.json", manifest_bytes, 0o644))
        else:
            legacy, contents = validate_legacy_bundle(bundle_dir)
            version = legacy["plugin_version"]
            manifest_files: dict[str, dict] = {}
            for name, data in sorted(contents.items()):
                mode_str = legacy["files"][name]["mode"]
                mode_bits = 0o755 if mode_str == "0755" else 0o644
                manifest_files[name] = {
                    "sha256": sha256_bytes(data),
                    "size": len(data),
                    "mode": mode_str,
                }
                archive_entries.append((name, data, mode_bits))
            try:
                manifest = native.build_schema_manifest("espeak", version, revision, manifest_files)
            except native.BundleError as exc:
                fail(str(exc))
            manifest_bytes = canonical_json(manifest)
            common.validate_manifest(manifest)
            archive_entries.append(("plugin.json", manifest_bytes, 0o644))

        public_key_b64 = ""
        signature_bytes = b""
        if signed:
            key_path = Path(args.signing_key).resolve()
            signature_bytes, public_key_b64 = sign_ed25519(
                MANIFEST_SIG_DOMAIN, manifest_bytes, key_path, args.key_id
            )
            archive_entries.append(("plugin.json.sig", signature_bytes, 0o644))

        archive_name = f"espeak-{version}-linux-{arch}.tar.gz"
        out_dir.mkdir(parents=True, exist_ok=True)
        archive_path = out_dir / archive_name
        sidecar_path = out_dir / (archive_name + ".sha256")
        for p in (archive_path, sidecar_path):
            if p.exists() and not args.force:
                fail(f"refusing to overwrite existing output {p} (use --force)")

        staged_archive = scratch / archive_name
        write_tar_gz(staged_archive, archive_entries)
        archive_data = staged_archive.read_bytes()
        archive_hash = sha256_bytes(archive_data)
        try:
            shutil.copyfile(staged_archive, archive_path)
            os.chmod(archive_path, 0o644)
            sidecar_path.write_text(f"{archive_hash}  {archive_name}\n", encoding="ascii")
            os.chmod(sidecar_path, 0o644)
            if native_bundle and sidecar_source is not None:
                host_out = out_dir / native.sidecar_name("espeak")
                if host_out.exists() and not args.force:
                    fail(f"refusing to overwrite existing output {host_out} (use --force)")
                shutil.copyfile(sidecar_source, host_out)
                os.chmod(host_out, 0o644)
        except OSError as exc:
            fail(f"cannot write bundle outputs: {exc}")
        print(f"built: {archive_path}")
        print(f"sha256: {archive_hash}  {archive_name}")

        if args.catalog_out:
            specs = catalog_builder.load_data_manifest(
                Path(args.espeak_data_manifest).expanduser(), "espeak"
            )
            result = {
                "engine": "espeak",
                "version": version,
                "manifest": manifest,
                "archive_name": archive_name,
                "sha256": archive_hash,
                "size": len(archive_data),
                "catalog_tags": list(metadata.ENGINE_META["espeak"]["catalog_tags"]),
                "data_artifacts": specs,
            }
            catalog = catalog_builder.build_catalog_doc(
                [result],
                arch=arch,
                url_base=args.url_base,
                signer=None,
                generated_at=None,
            )
            plugin = catalog["plugins"]["espeak"]
            plugin["publisher_key"] = public_key_b64
            common.validate_catalog(catalog)
            catalog_bytes = canonical_json(catalog)
            catalog_path = Path(args.catalog_out).resolve()
            catalog_sig_path = Path(str(catalog_path) + ".sig")
            for p in (catalog_path, catalog_sig_path):
                if p.exists() and not args.force:
                    fail(f"refusing to overwrite existing output {p} (use --force)")
            try:
                catalog_path.parent.mkdir(parents=True, exist_ok=True)
                catalog_path.write_bytes(catalog_bytes)
                os.chmod(catalog_path, 0o644)
                catalog_sig, _ = sign_ed25519(
                    INDEX_SIG_DOMAIN, catalog_bytes, Path(args.signing_key).resolve(), args.key_id
                )
                catalog_sig_path.write_bytes(catalog_sig)
                os.chmod(catalog_sig_path, 0o644)
            except OSError as exc:
                fail(f"cannot write catalog fragment: {exc}")
            print(f"catalog: {catalog_path} (+ {catalog_sig_path.name})")
    finally:
        shutil.rmtree(scratch, ignore_errors=True)
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except KeyboardInterrupt:
        raise SystemExit(130)
