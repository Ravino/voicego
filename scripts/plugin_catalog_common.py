#!/usr/bin/env python3
"""Shared helpers for building and signing the voicego plugin catalog.

Python 3.10-compatible stdlib (plus optional ``cryptography`` for Ed25519
signing/verification; ``openssl`` is used as a fallback).  The W6 schema-1
manifest, catalog and signature envelope formats match
``internal/pluginmgr`` and ``scripts/build_espeak_plugin_bundle.py``.
"""
from __future__ import annotations

import base64
import gzip
import hashlib
import io
import json
import os
import platform
import re
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path
from typing import Any, Iterable, Optional
from urllib.parse import urlparse

REPO_DEFAULT = Path(__file__).resolve().parent.parent
SEMVER_RE = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$"
)
ENGINE_NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")
PROTOCOL_MAJOR = 1
PROTOCOL_MIN_MINOR = 0
MIN_VOICEGO = "2.7.0"
MANIFEST_SIG_DOMAIN = b"voicego-plugin-manifest-v1\n"
INDEX_SIG_DOMAIN = b"voicego-plugin-index-v1\n"
DEFAULT_URL_BASE = "https://github.com/Ravino/voicego/releases/download/plugin-catalog/"
SOURCE_URL = "https://github.com/Ravino/voicego"
PUBLISHER = "voicego"
DEFAULT_KEY_ID = "voicego-catalog-2026"
DEFAULT_RELEASE_REPO = "Ravino/voicego"
CATALOG_TAG = "plugin-catalog"
MAX_MANIFEST_BYTES = 1 << 20
MAX_SIGNATURE_BYTES = 256 << 10
MAX_SINGLE_FILE_SIZE = 512 << 20
MAX_EXTRACTED_SIZE = 2 << 30
MAX_CATALOG_ASSET_SIZE = 256 << 20
MAX_MODEL_ARCHIVE_SIZE = 2 << 30
MODEL_ASSET_FORMATS = ("tar.gz", "tar.bz2")
MODEL_ASSET_COMPONENT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
MAX_PATH_BYTES = 1024
MAX_PATH_COMPONENT_BYTES = 255
ALLOWED_MODES = {"0644": 0o644, "0755": 0o755}
MANIFEST_NAME = "plugin.json"
SIGNATURE_NAME = "plugin.json.sig"
SIGNATURE_ENVELOPE_SCHEMA = 1


class CatalogError(RuntimeError):
    """A build, validation, signing or publication error."""


def fail(msg: str) -> None:
    raise CatalogError(msg)


def usage_error(msg: str) -> None:
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(2)


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def canonical_json(obj: Any) -> bytes:
    return (json.dumps(obj, indent=2, ensure_ascii=False) + "\n").encode("utf-8")


def read_regular(path: Path, what: str, *, max_bytes: Optional[int] = None) -> bytes:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {what} {path}: {exc}")
    if path.is_symlink() or not path.is_file():
        fail(f"{what} is not a regular file: {path}")
    if max_bytes is not None and st.st_size > max_bytes:
        fail(f"{what} {path} is too large ({st.st_size} bytes, max {max_bytes})")
    try:
        return path.read_bytes()
    except OSError as exc:
        fail(f"cannot read {what} {path}: {exc}")


def validate_engine_name(name: str) -> None:
    if not isinstance(name, str) or not ENGINE_NAME_RE.match(name) or len(name.encode("utf-8")) > 64:
        fail(f"invalid engine name {name!r}")


def validate_semver(value: str, what: str) -> None:
    if not isinstance(value, str) or not SEMVER_RE.match(value):
        fail(f"{what} {value!r} is not a strict semantic version")


def validate_relative_name(name: str, *, allow_reserved: bool = False) -> None:
    if not isinstance(name, str) or not name:
        fail("manifest file path is empty")
    if "\\" in name or "\x00" in name or name.startswith("/"):
        fail(f"manifest file path is not a canonical relative POSIX path: {name!r}")
    raw = name.encode("utf-8")
    if len(raw) > MAX_PATH_BYTES:
        fail(f"manifest file path is too long: {name!r}")
    parts = name.split("/")
    for part in parts:
        if part in ("", ".", ".."):
            fail(f"manifest file path is not canonical: {name!r}")
        if len(part.encode("utf-8")) > MAX_PATH_COMPONENT_BYTES:
            fail(f"manifest file path component is too long: {name!r}")
    if not allow_reserved and name in (MANIFEST_NAME, SIGNATURE_NAME):
        fail(f"manifest files must not list {name}")


def validate_mode(mode: Any, what: str) -> str:
    if mode not in ALLOWED_MODES:
        fail(f"{what} mode {mode!r} must be \"0644\" or \"0755\"")
    return str(mode)


def detect_arch(arch: Optional[str] = None) -> str:
    value = (arch or platform.machine() or "").strip()
    mapping = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "aarch64": "arm64",
        "arm64": "arm64",
        "armv7l": "arm",
        "armv7": "arm",
        "armhf": "arm",
        "arm": "arm",
        "i386": "386",
        "i686": "386",
        "386": "386",
        "riscv64": "riscv64",
    }
    if value not in mapping:
        fail(f"unsupported architecture {value!r}; pass --arch (amd64, arm64, arm, 386, riscv64)")
    return mapping[value]


def detect_revision(repo: Path) -> str:
    try:
        proc = subprocess.run(
            ["git", "-C", str(repo), "rev-parse", "--short=12", "HEAD"],
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            text=True,
            check=False,
        )
    except OSError:
        return "source"
    rev = proc.stdout.strip()
    return rev if proc.returncode == 0 and rev else "source"


def _octal_field(value: int, length: int) -> bytes:
    digits = format(value, "o")
    max_digits = length - 1
    if len(digits) > max_digits:
        fail(f"value {value} does not fit in a {length}-byte tar field")
    return digits.rjust(max_digits, "0").encode("ascii") + b"\0"


def _tar_name_fields(name: str) -> tuple[bytes, bytes]:
    raw = name.encode("utf-8")
    if len(raw) <= 100:
        return raw, b""
    # USTAR prefix/name split at a slash; Go archive/tar accepts prefix+name.
    slashes = [i for i, b in enumerate(raw) if b == ord("/")]
    for idx in reversed(slashes):
        prefix = raw[:idx]
        suffix = raw[idx + 1 :]
        if 0 < len(prefix) <= 155 and 0 < len(suffix) <= 100:
            return suffix, prefix
    fail(f"tar member name too long for USTAR: {name!r}")


def _tar_header(name: str, size: int, mode: int) -> bytes:
    mname, mprefix = _tar_name_fields(name)
    h = bytearray(512)
    h[0 : len(mname)] = mname
    h[100:108] = f"{mode:07o}\0".encode("ascii")
    h[108:116] = b"0000000\0"
    h[116:124] = b"0000000\0"
    h[124:136] = f"{size:011o}\0".encode("ascii")
    h[136:148] = b"00000000000\0"
    h[148:156] = b"        "
    h[156:157] = b"0"
    h[257:263] = b"ustar\0"
    h[263:265] = b"00"
    h[345 : 345 + len(mprefix)] = mprefix
    checksum = sum(h)
    h[148:156] = f"{checksum:06o}\0 ".encode("ascii")
    return bytes(h)


def write_tar_gz(path: Path, entries: Iterable[tuple[str, bytes, int]]) -> None:
    """Write a deterministic flat tar.gz (USTAR, mtime 0, no gzip name/mtime)."""
    normalized = sorted(((name, data, mode) for name, data, mode in entries), key=lambda e: e[0])
    seen: set[str] = set()
    tar_bytes = bytearray()
    for name, data, mode in normalized:
        validate_relative_name(name, allow_reserved=True)
        if name in seen:
            fail(f"duplicate tar member {name!r}")
        seen.add(name)
        if mode not in (0o644, 0o755):
            fail(f"tar member {name!r} has unsupported mode {mode:o}")
        if not isinstance(data, bytes):
            fail(f"tar member {name!r} data is not bytes")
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
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(gz_buffer.getvalue())
    except OSError as exc:
        fail(f"cannot write {path}: {exc}")


def read_archive(path: Path) -> tuple[dict[str, bytes], dict[str, int]]:
    """Read a flat W6 bundle archive; return (files, modes)."""
    data: dict[str, bytes] = {}
    modes: dict[str, int] = {}
    try:
        with tarfile.open(path, mode="r:gz") as tf:
            for member in tf.getmembers():
                name = member.name
                validate_relative_name(name, allow_reserved=True)
                if name in data:
                    fail(f"bundle {path} contains duplicate member {name!r}")
                if not member.isfile():
                    fail(f"bundle {path} contains non-regular member {name!r}")
                if member.size > MAX_SINGLE_FILE_SIZE:
                    fail(f"bundle {path} member {name!r} is too large")
                f = tf.extractfile(member)
                if f is None:
                    fail(f"bundle {path}: cannot read member {name!r}")
                blob = f.read()
                if len(blob) != member.size:
                    fail(f"bundle {path}: short read for member {name!r}")
                data[name] = blob
                modes[name] = member.mode & 0o777
    except (OSError, tarfile.TarError) as exc:
        fail(f"cannot read bundle archive {path}: {exc}")
    return data, modes


def parse_signature_envelope(data: bytes) -> tuple[bytes, Optional[str]]:
    try:
        doc = json.loads(data.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"invalid signature envelope JSON: {exc}")
    if not isinstance(doc, dict):
        fail("signature envelope must be a JSON object")
    raw_sig = doc.get("sig", doc.get("signature"))
    if not isinstance(raw_sig, str) or not raw_sig.strip():
        fail("signature envelope is missing sig")
    sig = decode_b64(raw_sig, "signature")
    if len(sig) != 64:
        fail(f"signature envelope has {len(sig)} bytes, want 64")
    key_id = doc.get("key_id")
    if key_id is not None and not isinstance(key_id, str):
        fail("signature envelope key_id must be a string")
    return sig, key_id


def decode_b64(value: str, what: str) -> bytes:
    compact = "".join(value.split())
    if not compact:
        fail(f"{what} is empty")
    padded = compact + "=" * ((4 - len(compact) % 4) % 4)
    try:
        if "-" in compact or "_" in compact:
            return base64.urlsafe_b64decode(padded.encode("ascii"))
        return base64.b64decode(padded.encode("ascii"), validate=True)
    except Exception:
        fail(f"{what} is not valid base64")


def _validate_key_id(key_id: str) -> None:
    if not isinstance(key_id, str) or not key_id or any(ch.isspace() for ch in key_id):
        fail("key_id must be a non-empty string without whitespace")


class Ed25519Signer:
    """Ed25519 PKCS#8 PEM signer producing voicego JSON signature envelopes."""

    def __init__(self, key_path: Path, key_id: str) -> None:
        _validate_key_id(key_id)
        self.key_path = Path(key_path).resolve()
        self.key_id = key_id
        key_bytes = read_regular(self.key_path, "signing key")
        self._priv: Any = None
        self._pub_raw: bytes
        try:
            from cryptography.hazmat.primitives import serialization
            from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
        except ImportError:
            self._pub_raw = self._openssl_public_key()
            return
        try:
            key = serialization.load_pem_private_key(key_bytes, password=None)
        except Exception as exc:
            fail(f"cannot load signing key {self.key_path} as PKCS#8 PEM: {exc}")
        if not isinstance(key, Ed25519PrivateKey):
            fail(f"signing key {self.key_path} is not an Ed25519 private key")
        self._priv = key
        self._pub_raw = key.public_key().public_bytes(
            serialization.Encoding.Raw, serialization.PublicFormat.Raw
        )

    @staticmethod
    def _run_openssl(args: list[str], *, input_data: Optional[bytes] = None) -> bytes:
        try:
            proc = subprocess.run(
                ["openssl", *args],
                input=input_data,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                check=False,
            )
        except OSError as exc:
            fail(f"cannot run openssl for signing key: {exc}")
        if proc.returncode != 0:
            detail = proc.stderr.decode("utf-8", "replace").strip().splitlines()
            tail = detail[-1] if detail else "openssl failed"
            fail(f"openssl failed while handling signing key: {tail}")
        return proc.stdout

    def _openssl_public_key(self) -> bytes:
        # Read the public key directly from the external key path; never copy
        # private key bytes to a scratch file in the work tree.
        der = self._run_openssl(
            ["pkey", "-in", str(self.key_path), "-pubout", "-outform", "DER"]
        )
        if len(der) < 32:
            fail("openssl returned an invalid Ed25519 public key")
        return der[-32:]

    @property
    def public_key_b64(self) -> str:
        return base64.b64encode(self._pub_raw).decode("ascii")

    def sign(self, domain: bytes, data: bytes) -> bytes:
        message = domain + data
        if self._priv is not None:
            signature = self._priv.sign(message)
        else:
            # OpenSSL 3 requires a regular file for the one-shot Ed25519 input.
            # The message is public signed content; the key stays at its path.
            with tempfile.NamedTemporaryFile(prefix="voicego-catalog-msg-") as tmp:
                tmp.write(message)
                tmp.flush()
                signature = self._run_openssl(
                    [
                        "pkeyutl",
                        "-sign",
                        "-rawin",
                        "-inkey",
                        str(self.key_path),
                        "-in",
                        tmp.name,
                    ]
                )
            if len(signature) != 64:
                fail(f"openssl returned a {len(signature)}-byte signature, want 64")
        envelope = {"key_id": self.key_id, "sig": base64.b64encode(signature).decode("ascii")}
        return canonical_json(envelope)


def verify_ed25519(domain: bytes, data: bytes, signature: bytes, public_key_b64: str) -> bool:
    pub = decode_b64(public_key_b64, "public key")
    if len(pub) != 32 or len(signature) != 64:
        return False
    message = domain + data
    try:
        from cryptography.exceptions import InvalidSignature
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    except ImportError:
        return _verify_ed25519_openssl(message, signature, pub)
    try:
        Ed25519PublicKey.from_public_bytes(pub).verify(signature, message)
        return True
    except InvalidSignature:
        return False


def _verify_ed25519_openssl(message: bytes, signature: bytes, pub_raw: bytes) -> bool:
    der = bytes.fromhex("302a300506032b6570032100") + pub_raw
    with tempfile.TemporaryDirectory(prefix="voicego-catalog-verify-") as tmp:
        tmp_path = Path(tmp)
        pub_path = tmp_path / "pub.der"
        sig_path = tmp_path / "sig.bin"
        pub_path.write_bytes(der)
        sig_path.write_bytes(signature)
        try:
            proc = subprocess.run(
                [
                    "openssl",
                    "pkeyutl",
                    "-verify",
                    "-rawin",
                    "-pubin",
                    "-keyform",
                    "DER",
                    "-inkey",
                    str(pub_path),
                    "-sigfile",
                    str(sig_path),
                ],
                input=message,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                check=False,
            )
        except OSError:
            return False
        return proc.returncode == 0


def validate_config_schema(schema: Any, engine: str) -> None:
    if not isinstance(schema, dict):
        fail(f"{engine}: config_schema must be an object")
    if schema.get("schema") != 1:
        fail(f"{engine}: config_schema.schema must be 1")
    extra = schema.get("additional_keys")
    if extra is not None and not isinstance(extra, bool):
        fail(f"{engine}: config_schema.additional_keys must be boolean")
    fields = schema.get("fields", [])
    if not isinstance(fields, list):
        fail(f"{engine}: config_schema.fields must be a list")
    seen: set[str] = set()
    allowed_types = {"string", "integer", "number", "boolean", "path", "string_list", "table"}
    for idx, field in enumerate(fields):
        if not isinstance(field, dict):
            fail(f"{engine}: config_schema.fields[{idx}] must be an object")
        key = field.get("key")
        if not isinstance(key, str) or not key.strip():
            fail(f"{engine}: config_schema.fields[{idx}] has an empty key")
        parts = key.split(".")
        if any(not p for p in parts):
            fail(f"{engine}: config_schema field {key!r} has an invalid dotted key")
        if key in seen:
            fail(f"{engine}: config_schema duplicate key {key!r}")
        seen.add(key)
        ftype = field.get("type")
        if ftype not in allowed_types:
            fail(f"{engine}: config_schema field {key!r} has unsupported type {ftype!r}")
        enum_source = field.get("enum_source", "")
        if enum_source not in ("", "voices", "languages"):
            fail(f"{engine}: config_schema field {key!r} has unsupported enum_source {enum_source!r}")
        if "pattern" in field:
            try:
                re.compile(field["pattern"])
            except (TypeError, re.error) as exc:
                fail(f"{engine}: config_schema field {key!r} has invalid pattern: {exc}")


def validate_manifest(manifest: Any) -> None:
    if not isinstance(manifest, dict):
        fail("manifest must be an object")
    if manifest.get("schema_version") != 1:
        fail("manifest schema_version must be 1")
    engine = manifest.get("engine")
    validate_engine_name(str(engine))
    validate_semver(str(manifest.get("plugin_version", "")), "manifest plugin_version")
    source = manifest.get("source")
    if not isinstance(source, dict) or not str(source.get("url", "")).strip():
        fail("manifest source.url is required")
    compat = manifest.get("compatibility")
    if not isinstance(compat, dict) or not isinstance(compat.get("engine_protocol"), dict):
        fail("manifest compatibility.engine_protocol is required")
    proto = compat["engine_protocol"]
    if proto.get("major") != PROTOCOL_MAJOR:
        fail("manifest compatibility.engine_protocol.major must be 1")
    if not isinstance(proto.get("min_minor"), int) or proto["min_minor"] < 0 or proto["min_minor"] > 64:
        fail("manifest compatibility.engine_protocol.min_minor is invalid")
    validate_semver(str(compat.get("min_voicego", "")), "manifest compatibility.min_voicego")
    defaults = manifest.get("engine_defaults") or {}
    if not isinstance(defaults, dict):
        fail("manifest engine_defaults must be an object")
    if defaults.get("load", "") not in ("", "eager", "lazy"):
        fail("manifest engine_defaults.load must be eager or lazy")
    files = manifest.get("files")
    if not isinstance(files, dict) or not files:
        fail("manifest files table is empty")
    total = 0
    binary = f"voicego-engine-{engine}"
    found_binary = False
    found_license = False
    template = defaults.get("config_template", "")
    if template:
        validate_relative_name(template)
        if template not in files:
            fail(f"manifest config_template {template!r} is not listed in files")
    for name, entry in files.items():
        validate_relative_name(name)
        if not isinstance(entry, dict):
            fail(f"manifest file {name!r} entry must be an object")
        if not HEX64_RE.match(str(entry.get("sha256", ""))):
            fail(f"manifest file {name!r} has an invalid sha256")
        size = entry.get("size")
        if not isinstance(size, int) or isinstance(size, bool) or size < 0 or size > MAX_SINGLE_FILE_SIZE:
            fail(f"manifest file {name!r} has invalid size {size!r}")
        total += size
        if total > MAX_EXTRACTED_SIZE:
            fail("manifest file sizes exceed the extracted size limit")
        mode = validate_mode(entry.get("mode"), f"manifest file {name!r}")
        if name == binary:
            if mode != "0755":
                fail(f"manifest engine binary {binary!r} must have mode 0755")
            found_binary = True
        base = name.rsplit("/", 1)[-1]
        if (base == "LICENSE.txt" or base.endswith("-LICENSE.txt")) and size > 0:
            found_license = True
        if template and name == template and mode != "0644":
            fail(f"manifest config_template {template!r} must have mode 0644")
    if not found_binary:
        fail(f"manifest is missing engine binary {binary!r}")
    if not found_license:
        fail("manifest requires at least one non-empty LICENSE.txt or *-LICENSE.txt")
    voices = manifest.get("voices")
    if voices is not None:
        if not isinstance(voices, dict):
            fail("manifest voices must be an object")
        mode = voices.get("mode")
        if mode not in ("dynamic", "enumerated"):
            fail(f"manifest voices.mode {mode!r} must be dynamic or enumerated")
        items = voices.get("items", [])
        if not isinstance(items, list):
            fail("manifest voices.items must be a list")
        if mode == "enumerated" and not items:
            fail("manifest voices.mode enumerated requires items")
        seen_voices: set[tuple[str, str]] = set()
        for idx, item in enumerate(items):
            if not isinstance(item, dict) or not isinstance(item.get("name"), str) or not item["name"].strip():
                fail(f"manifest voices.items[{idx}] has an invalid name")
            key = (str(item.get("language", "")), item["name"])
            if key in seen_voices:
                fail(f"manifest voices.items[{idx}] duplicates voice {item['name']!r}")
            seen_voices.add(key)
    schema = manifest.get("config_schema")
    if schema is not None:
        validate_config_schema(schema, str(engine))
    runtime = manifest.get("runtime")
    if runtime is not None:
        if not isinstance(runtime, dict):
            fail("manifest runtime must be an object")
        reqs = runtime.get("requirements", [])
        if not isinstance(reqs, list):
            fail("manifest runtime.requirements must be a list")
        seen_reqs: set[str] = set()
        for idx, req in enumerate(reqs):
            if not isinstance(req, dict):
                fail(f"manifest runtime.requirements[{idx}] must be an object")
            rid = req.get("id")
            if not isinstance(rid, str) or not rid.strip():
                fail(f"manifest runtime.requirements[{idx}] has an empty id")
            if rid in seen_reqs:
                fail(f"manifest runtime requirement {rid!r} is duplicated")
            seen_reqs.add(rid)
            if req.get("kind") not in ("library", "data_dir", "model_dir"):
                fail(f"manifest runtime requirement {rid!r} has an invalid kind")
            provided = req.get("provided_by")
            if not isinstance(provided, list) or not provided:
                fail(f"manifest runtime requirement {rid!r} has empty provided_by")
            if any(p not in ("system", "bundled", "user") for p in provided):
                fail(f"manifest runtime requirement {rid!r} has an invalid provided_by value")
            bpath = req.get("bundled_path")
            if "bundled" in provided:
                if not isinstance(bpath, str) or not bpath:
                    fail(f"manifest runtime requirement {rid!r} needs bundled_path for bundled")
                validate_relative_name(bpath)
                if bpath not in files:
                    fail(f"manifest runtime requirement {rid!r} bundled_path {bpath!r} is not listed in files")
            elif bpath:
                validate_relative_name(bpath)
                if bpath not in files:
                    fail(f"manifest runtime requirement {rid!r} bundled_path {bpath!r} is not listed in files")


LOOPBACK_HOSTS = {"127.0.0.1", "localhost", "::1"}


def is_allowed_url(url: Any, *, allow_local: bool = False) -> bool:
    """Return True if *url* is an allowed catalog URL.

    Remote URLs must use https.  Plain http is accepted only for exact
    loopback hostnames.  Userinfo and whitespace/control characters are always
    rejected.  When *allow_local* is set, ``file://`` URLs (with an empty or
    ``localhost`` authority) and absolute POSIX paths are also accepted, as
    they were for local signed/input catalogs before.
    """
    if not isinstance(url, str) or not url:
        return False
    if any(ord(ch) <= 0x20 or ord(ch) == 0x7F or ch == "\\" for ch in url):
        return False
    if allow_local and url.startswith("/"):
        return not url.startswith("//")
    try:
        parsed = urlparse(url)
        parsed.port  # validates bracket syntax and port range
    except ValueError:
        return False
    if parsed.username is not None or parsed.password is not None or "@" in parsed.netloc:
        return False
    scheme = parsed.scheme.lower()
    host = parsed.hostname
    if scheme == "https":
        return bool(host)
    if scheme == "http":
        return host in LOOPBACK_HOSTS
    if allow_local and scheme == "file":
        return parsed.netloc in ("", "localhost") and parsed.path.startswith("/")
    return False


def _url_self_test() -> None:
    good_remote = [
        "https://example.com/a.tar.gz",
        "http://127.0.0.1:8080/a.tar.gz",
        "http://localhost/a.tar.gz",
        "http://[::1]:9000/a.tar.gz",
    ]
    good_local = ["file:///tmp/a.tar.gz", "file://localhost/tmp/a.tar.gz", "/tmp/a.tar.gz"]
    bad = [
        "",
        "http://localhost.evil/a.tar.gz",
        "http://127.0.0.1.evil/a.tar.gz",
        "http://127.0.0.1@evil.com/a.tar.gz",
        "http://user:pass@localhost/a.tar.gz",
        "https://user@example.com/a.tar.gz",
        "https://example.com@evil.com/a.tar.gz",
        "http://example.com/a.tar.gz",
        "ftp://example.com/a.tar.gz",
        "https:///no-host.tar.gz",
        "//evil.example/a.tar.gz",
        "https://example.com/a b.tar.gz",
        "https://example.com/a.tar.gz\n",
        "file://evil.example/tmp/a.tar.gz",
        "file://user@localhost/tmp/a.tar.gz",
        "http://127.0.0.1:bad/a.tar.gz",
        "http://[::1/a.tar.gz",
    ]
    for u in good_remote:
        if not is_allowed_url(u):
            raise AssertionError(f"rejected valid remote URL {u!r}")
    for u in good_local:
        if not is_allowed_url(u, allow_local=True):
            raise AssertionError(f"rejected valid local URL {u!r}")
        if is_allowed_url(u):
            raise AssertionError(f"accepted local URL without allow_local {u!r}")
    for u in bad:
        if is_allowed_url(u) or is_allowed_url(u, allow_local=True):
            raise AssertionError(f"accepted forbidden URL {u!r}")


if __name__ == "__main__":
    _url_self_test()
    print("url validation self-test ok")


def validate_catalog(catalog: Any) -> None:
    if not isinstance(catalog, dict):
        fail("catalog must be an object")
    if catalog.get("schema_version") != 1:
        fail("catalog schema_version must be 1")
    plugins = catalog.get("plugins")
    if not isinstance(plugins, dict) or not plugins:
        fail("catalog plugins must be a non-empty object")
    for engine, plugin in plugins.items():
        validate_engine_name(engine)
        if not isinstance(plugin, dict):
            fail(f"catalog plugin {engine!r} must be an object")
        if plugin.get("engine") not in (None, "", engine):
            fail(f"catalog plugin {engine!r} engine field does not match key")
        pub = plugin.get("publisher_key", "")
        if pub:
            raw = decode_b64(pub, f"catalog plugin {engine!r} publisher_key")
            if len(raw) != 32:
                fail(f"catalog plugin {engine!r} publisher_key is not 32 bytes")
        versions = plugin.get("versions")
        if not isinstance(versions, dict) or not versions:
            fail(f"catalog plugin {engine!r} versions must be non-empty")
        for version, ver in versions.items():
            validate_semver(str(version), f"catalog plugin {engine!r} version key")
            if not isinstance(ver, dict):
                fail(f"catalog plugin {engine!r} version {version!r} must be an object")
            validate_semver(str(ver.get("plugin_version", "")), f"catalog {engine}@{version} plugin_version")
            if _semver_core(str(ver["plugin_version"])) != _semver_core(str(version)):
                fail(f"catalog {engine}@{version} plugin_version is not semver-equivalent to version key")
            if ver.get("min_voicego"):
                validate_semver(str(ver["min_voicego"]), f"catalog {engine}@{version} min_voicego")
            assets = ver.get("assets")
            if not isinstance(assets, list) or not assets:
                fail(f"catalog {engine}@{version} assets must be non-empty")
            seen_assets: set[tuple[str, str, str]] = set()
            for idx, asset in enumerate(assets):
                if not isinstance(asset, dict):
                    fail(f"catalog {engine}@{version} asset[{idx}] must be an object")
                for field in ("variant", "os", "arch"):
                    if not isinstance(asset.get(field), str) or not asset[field].strip():
                        fail(f"catalog {engine}@{version} asset[{idx}] missing {field}")
                key = (asset["variant"], asset["os"], asset["arch"])
                if key in seen_assets:
                    fail(f"catalog {engine}@{version} has duplicate asset {key!r}")
                seen_assets.add(key)
                url = asset.get("url")
                if not isinstance(url, str) or not is_allowed_url(url, allow_local=True):
                    fail(f"catalog {engine}@{version} asset[{idx}] has unsupported url {url!r}")
                if not HEX64_RE.match(str(asset.get("sha256", ""))):
                    fail(f"catalog {engine}@{version} asset[{idx}] has an invalid sha256")
                size = asset.get("size")
                if not isinstance(size, int) or isinstance(size, bool) or size <= 0 or size > MAX_CATALOG_ASSET_SIZE:
                    fail(f"catalog {engine}@{version} asset[{idx}] has invalid size {size!r}")
                if not url.endswith(".tar.gz"):
                    fail(f"catalog {engine}@{version} asset[{idx}] url must end in .tar.gz")
            _validate_catalog_model_assets(engine, version, ver.get("model_assets"))


def _validate_model_component(value: Any, what: str) -> None:
    if (
        not isinstance(value, str)
        or not value
        or len(value) > 128
        or ".." in value
        or not MODEL_ASSET_COMPONENT_RE.match(value)
    ):
        fail(f"{what} has an invalid value {value!r}")


def _validate_catalog_model_assets(engine: str, version: str, models: Any) -> None:
    if models is None:
        return
    label = f"catalog {engine}@{version} model_assets"
    if not isinstance(models, list):
        fail(f"{label} must be an array")
    seen_ids: set[str] = set()
    for midx, model in enumerate(models):
        mlabel = f"{label}[{midx}]"
        if not isinstance(model, dict):
            fail(f"{mlabel} must be an object")
        mid = model.get("id")
        _validate_model_component(mid, f"{mlabel} id")
        if mid in seen_ids:
            fail(f"{label} has duplicate model asset id {mid!r}")
        seen_ids.add(mid)
        mlabel = f"{label} {mid}"
        install_path = model.get("install_path")
        if install_path not in (None, ""):
            _validate_model_component(install_path, f"{mlabel} install_path")
        license_url = model.get("license_url")
        if license_url not in (None, ""):
            if not isinstance(license_url, str):
                fail(f"{mlabel} license_url must be a string")
            if not is_allowed_url(license_url):
                fail(f"{mlabel} license_url has unsupported URL {license_url!r}")
        assets = model.get("assets")
        if not isinstance(assets, list) or not assets:
            fail(f"{mlabel} assets must be non-empty")
        seen_assets: set[tuple[str, str, str]] = set()
        for idx, asset in enumerate(assets):
            alabel = f"{mlabel} asset[{idx}]"
            if not isinstance(asset, dict):
                fail(f"{alabel} must be an object")
            for field in ("variant", "os", "arch"):
                if not isinstance(asset.get(field), str) or not asset[field].strip():
                    fail(f"{alabel} missing {field}")
            key = (asset["variant"], asset["os"], asset["arch"])
            if key in seen_assets:
                fail(f"{mlabel} has duplicate asset {key!r}")
            seen_assets.add(key)
            fmt = asset.get("format")
            if fmt not in MODEL_ASSET_FORMATS:
                fail(f"{alabel} has unsupported format {fmt!r} (want tar.gz or tar.bz2)")
            url = asset.get("url")
            if not isinstance(url, str) or not is_allowed_url(url, allow_local=True):
                fail(f"{alabel} has unsupported url {url!r}")
            if not url.endswith("." + fmt):
                fail(f"{alabel} url {url!r} does not match format {fmt!r}")
            if not HEX64_RE.match(str(asset.get("sha256", ""))):
                fail(f"{alabel} has an invalid sha256")
            size = asset.get("size")
            if (
                not isinstance(size, int)
                or isinstance(size, bool)
                or size <= 0
                or size > MAX_MODEL_ARCHIVE_SIZE
            ):
                fail(f"{alabel} has invalid size {size!r}")


def _semver_core(version: str) -> str:
    return version.split("+", 1)[0]


def validate_published_files(manifest: dict, archive_data: dict[str, bytes], archive_modes: dict[str, int]) -> None:
    """Cross-check a bundle archive against its manifest files table."""
    files = manifest["files"]
    for name, entry in files.items():
        if name not in archive_data:
            fail(f"bundle archive is missing listed file {name!r}")
        blob = archive_data[name]
        if len(blob) != entry["size"]:
            fail(f"bundle file {name!r} size {len(blob)} != manifest {entry['size']}")
        if sha256_bytes(blob) != entry["sha256"]:
            fail(f"bundle file {name!r} sha256 does not match manifest")
        if archive_modes.get(name) != ALLOWED_MODES[entry["mode"]]:
            fail(f"bundle file {name!r} mode {archive_modes.get(name, 0):o} != manifest {entry['mode']}")
    for name in archive_data:
        if name not in files and name not in (MANIFEST_NAME, SIGNATURE_NAME):
            fail(f"bundle archive contains unlisted file {name!r}")


def validate_legacy_bundle(bundle_dir: Path, engine: str) -> tuple[dict, dict[str, bytes]]:
    """Validate a legacy schema-1 manifest.json bundle and return (manifest, files)."""
    if not bundle_dir.is_dir():
        fail(f"legacy bundle directory not found: {bundle_dir}")
    manifest_path = bundle_dir / "manifest.json"
    manifest_data = read_regular(manifest_path, "legacy manifest", max_bytes=MAX_MANIFEST_BYTES)
    try:
        legacy = json.loads(manifest_data.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        fail(f"invalid legacy manifest JSON {manifest_path}: {exc}")
    if not isinstance(legacy, dict):
        fail(f"legacy manifest {manifest_path} must be an object")
    if legacy.get("schema_version") != 1:
        fail(f"legacy manifest {manifest_path}: schema_version must be 1")
    if legacy.get("engine") != engine:
        fail(f"legacy manifest {manifest_path}: engine {legacy.get('engine')!r} != {engine!r}")
    version = legacy.get("plugin_version")
    validate_semver(str(version or ""), f"legacy {engine} plugin_version")
    files = legacy.get("files")
    if not isinstance(files, dict) or not files:
        fail(f"legacy manifest {manifest_path}: files must be a non-empty object")
    required_binary = f"voicego-engine-{engine}"
    if required_binary not in files:
        fail(f"legacy manifest {manifest_path}: missing {required_binary}")
    contents: dict[str, bytes] = {}
    listed = set(files.keys())
    for name, entry in files.items():
        validate_relative_name(name)
        if not isinstance(entry, dict):
            fail(f"legacy manifest {manifest_path}: invalid file entry {name!r}")
        mode = validate_mode(entry.get("mode"), f"legacy manifest file {name!r}")
        sha = entry.get("sha256")
        if not HEX64_RE.match(str(sha or "")):
            fail(f"legacy manifest {manifest_path}: invalid sha256 for {name!r}")
        path = bundle_dir.joinpath(*name.split("/"))
        data = read_regular(path, f"legacy bundle file {name!r}")
        actual_mode = path.stat().st_mode & 0o777
        if actual_mode != ALLOWED_MODES[mode]:
            fail(f"legacy bundle file {name!r} mode {actual_mode:o} != manifest {mode}")
        if sha256_bytes(data) != sha:
            fail(f"legacy bundle file {name!r} sha256 does not match legacy manifest")
        if name == required_binary and mode != "0755":
            fail(f"legacy bundle binary {required_binary} must have mode 0755")
        contents[name] = data
    # Reject unlisted files (the legacy manifest itself is allowed).
    for root, dirs, filenames in os.walk(bundle_dir, topdown=True, followlinks=False):
        root_path = Path(root)
        for d in list(dirs):
            if (root_path / d).is_symlink():
                fail(f"legacy bundle contains symlinked directory: {root_path / d}")
        for fname in filenames:
            full = root_path / fname
            rel = full.relative_to(bundle_dir).as_posix()
            if rel == "manifest.json":
                continue
            if rel not in listed:
                fail(f"legacy bundle contains unlisted file: {rel}")
    return legacy, contents


def write_file_checked(path: Path, data: bytes, *, mode: int = 0o644) -> None:
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)
        os.chmod(path, mode)
    except OSError as exc:
        fail(f"cannot write {path}: {exc}")
