#!/usr/bin/env python3
"""Local Ed25519 signing helper for voicego plugin bundles.

The bundle signature format matches internal/pluginmgr: plugin.json.sig is a
JSON envelope {"key_id": ..., "sig": base64(ed25519(domain + plugin.json))}
with domain "voicego-plugin-manifest-v1\\n". Signing keys are local PKCS#8 PEM
Ed25519 private keys (mode 0600); trust files are JSON public-key files accepted
by `voicego plugin install --trust-key FILE` and VOICEGO_PLUGIN_TRUST_KEYS.

Commands:
  keygen          generate a PKCS#8 PEM private key + trust JSON public key
  sign-manifest   write plugin.json.sig for a bundle manifest
  verify-manifest verify plugin.json.sig against a trust JSON file

Exit codes: 0 success, 1 verification/IO failure, 2 usage/argument error.
"""
from __future__ import annotations

import argparse
import json
import os
import stat
import sys
import tempfile
from pathlib import Path

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_catalog_common as common  # noqa: E402

DOMAIN = common.MANIFEST_SIG_DOMAIN


def usage_error(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(2)


def fail(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(1)


def atomic_write(path: Path, data: bytes, mode: int) -> None:
    parent = path.parent
    parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{path.name}.", dir=parent)
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp_name, path)
        os.chmod(path, mode)
    except BaseException:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def read_regular(path: Path, what: str, max_bytes: int = 4 << 20) -> bytes:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if not stat.S_ISREG(st.st_mode):
        fail(f"{what} is not a regular file: {path}")
    if st.st_size > max_bytes:
        fail(f"{what} is too large ({st.st_size} bytes): {path}")
    try:
        return path.read_bytes()
    except OSError as exc:
        fail(f"cannot read {what} {path}: {exc}")


def check_key_perms(path: Path) -> None:
    st = path.lstat()
    if stat.S_IMODE(st.st_mode) & 0o077:
        fail(f"signing key {path} must not be group/world accessible (run: chmod 600 {path})")


def cmd_keygen(args: argparse.Namespace) -> int:
    key_path = Path(args.key).expanduser()
    pub_path = Path(args.pub).expanduser()
    key_id = args.key_id.strip()
    if not key_id or any(c.isspace() for c in key_id):
        usage_error("--key-id must be a non-empty string without whitespace")
    if key_path.exists() and not args.force:
        fail(f"signing key already exists: {key_path} (pass --force to replace)")
    if pub_path.exists() and not args.force:
        fail(f"trust file already exists: {pub_path} (pass --force to replace)")

    private_bytes: bytes | None = None
    try:
        from cryptography.hazmat.primitives import serialization
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
    except ImportError:
        private_bytes = None
    if private_bytes is None:
        # OpenSSL fallback: generate a PKCS#8 PEM Ed25519 key in a private temp file.
        key_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd, tmp_key = tempfile.mkstemp(prefix=".keygen.", dir=key_path.parent)
        os.fchmod(fd, 0o600)
        os.close(fd)
        try:
            import subprocess
            proc = subprocess.run(
                ["openssl", "genpkey", "-algorithm", "ED25519", "-out", tmp_key],
                stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False,
            )
            if proc.returncode != 0:
                fail("openssl genpkey failed: " + proc.stderr.decode("utf-8", "replace").strip())
            private_bytes = Path(tmp_key).read_bytes()
        finally:
            try:
                os.unlink(tmp_key)
            except OSError:
                pass
    else:
        key = Ed25519PrivateKey.generate()
        private_bytes = key.private_bytes(
            encoding=serialization.Encoding.PEM,
            format=serialization.PrivateFormat.PKCS8,
            encryption_algorithm=serialization.NoEncryption(),
        )

    # Derive the public key through the same signer used for signing so PEM,
    # fallback and trust JSON formats stay identical across environments.
    key_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd, tmp_key = tempfile.mkstemp(prefix=".keygen.", dir=key_path.parent)
    os.fchmod(fd, 0o600)
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(private_bytes)
            fh.flush()
            os.fsync(fh.fileno())
        signer = common.Ed25519Signer(Path(tmp_key), key_id)
        digest = signer.public_key_b64
    finally:
        try:
            os.unlink(tmp_key)
        except OSError:
            pass

    atomic_write(key_path, private_bytes, 0o600)
    trust = json.dumps({"key_id": key_id, "public_key": digest}, indent=2) + "\n"
    atomic_write(pub_path, trust.encode("utf-8"), 0o644)
    print(f"key_id: {key_id}")
    print(f"private key: {key_path} (0600)")
    print(f"public trust: {pub_path}")
    print(f"public_key: {digest}")
    return 0


def cmd_sign_manifest(args: argparse.Namespace) -> int:
    manifest = Path(args.manifest).expanduser()
    key_path = Path(args.key).expanduser()
    key_id = args.key_id.strip()
    if not key_id or any(c.isspace() for c in key_id):
        usage_error("--key-id must be a non-empty string without whitespace")
    data = read_regular(manifest, "bundle manifest", common.MAX_MANIFEST_BYTES)
    try:
        doc = json.loads(data.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"bundle manifest is not valid JSON: {exc}")
    if not isinstance(doc, dict):
        fail("bundle manifest must be a JSON object")
    check_key_perms(key_path)
    try:
        signer = common.Ed25519Signer(key_path, key_id)
    except common.CatalogError as exc:
        fail(str(exc))
    sig_bytes = signer.sign(DOMAIN, data)
    out = Path(args.out).expanduser() if args.out else manifest.with_name(manifest.name + ".sig")
    atomic_write(out, sig_bytes, 0o644)
    print(f"signed {manifest} -> {out} (key_id={key_id})")
    return 0


def load_trust(path: Path) -> list[dict]:
    raw = read_regular(path, "trust key file", 1 << 20)
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"trust key file {path} is not valid JSON: {exc}")
    if isinstance(doc, list):
        entries = doc
    elif isinstance(doc, dict) and isinstance(doc.get("keys"), list):
        entries = doc["keys"]
    elif isinstance(doc, dict):
        entries = [doc]
    else:
        fail(f"trust key file {path} must be a JSON object, array or {{keys: [...]}}")
    out = []
    for entry in entries:
        if not isinstance(entry, dict):
            fail(f"trust key file {path}: entry is not an object")
        key_id = entry.get("key_id")
        pub = entry.get("public_key", entry.get("key"))
        if not isinstance(key_id, str) or not key_id:
            fail(f"trust key file {path}: entry missing key_id")
        if not isinstance(pub, str) or not pub.strip():
            fail(f"trust key file {path}: entry {key_id} missing public_key")
        out.append({"key_id": key_id, "public_key": pub})
    if not out:
        fail(f"trust key file {path} contains no keys")
    return out


def cmd_verify_manifest(args: argparse.Namespace) -> int:
    manifest = Path(args.manifest).expanduser()
    sig_path = Path(args.sig).expanduser()
    trust_path = Path(args.pub).expanduser()
    data = read_regular(manifest, "bundle manifest", common.MAX_MANIFEST_BYTES)
    sig_raw = read_regular(sig_path, "manifest signature", common.MAX_SIGNATURE_BYTES)
    try:
        sig, key_id = common.parse_signature_envelope(sig_raw)
    except common.CatalogError as exc:
        fail(str(exc))
    entries = load_trust(trust_path)
    matched = [e for e in entries if key_id in (None, "", e["key_id"]) or e["key_id"] == "*"]
    if not matched:
        fail(f"no trusted key matches signature key_id {key_id!r}")
    for entry in matched:
        if common.verify_ed25519(DOMAIN, data, sig, entry["public_key"]):
            print(f"verified {manifest} with key_id={entry['key_id']}")
            return 0
    fail(f"signature verification failed for {manifest} (key_id={key_id!r})")
    return 1


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)

    p = sub.add_parser("keygen", help="generate Ed25519 signing key + trust JSON")
    p.add_argument("--key", required=True, help="private key output path (PKCS#8 PEM, 0600)")
    p.add_argument("--pub", required=True, help="trust key JSON output path")
    p.add_argument("--key-id", required=True)
    p.add_argument("--force", action="store_true")
    p.set_defaults(func=cmd_keygen)

    p = sub.add_parser("sign-manifest", help="write plugin.json.sig")
    p.add_argument("--manifest", required=True)
    p.add_argument("--key", required=True)
    p.add_argument("--key-id", required=True)
    p.add_argument("--out")
    p.set_defaults(func=cmd_sign_manifest)

    p = sub.add_parser("verify-manifest", help="verify plugin.json.sig")
    p.add_argument("--manifest", required=True)
    p.add_argument("--sig", required=True)
    p.add_argument("--pub", required=True, help="trust key JSON file")
    p.set_defaults(func=cmd_verify_manifest)

    args = parser.parse_args(argv)
    return args.func(args)


if __name__ == "__main__":
    sys.exit(main())
