#!/usr/bin/env python3
"""Shared helpers for building and signing the voicego plugin catalog.

Python 3.10-compatible stdlib (plus optional ``cryptography`` for Ed25519
signing/verification; ``openssl`` is used as a fallback).  Manifest schema 1
(asset-less bundles) and schema 2 (``runtime_config`` + ``assets``), schema-2
catalog format and signature envelopes match ``internal/pluginmgr`` and the
``scripts/plugin_catalog_metadata.py`` schema definitions.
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

import vg_tmp  # noqa: E402

vg_tmp.configure()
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
MIN_VOICEGO = "2.8.0"
MANIFEST_SIG_DOMAIN = b"voicego-plugin-manifest-v1\n"
INDEX_SIG_DOMAIN = b"voicego-plugin-index-v2\n"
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
ASSET_FORMATS = ("tar.gz", "tar.bz2")
ASSET_COMPONENT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
ASSET_KIND_RE = re.compile(r"^[a-z][a-z0-9_-]*$")
CATALOG_SCHEMA_VERSION = 2
ASSET_CONTRACT_VERSION = 1
REQUIRES_MANIFEST_SCHEMA = 2
MANIFEST_SCHEMA_1 = 1
MANIFEST_SCHEMA_2 = 2
LICENSE_CLASSES = ("free", "nonfree", "unknown")
ASSET_CLASSES = ("data",)  # library is reserved and rejected in catalog
ASSET_VALIDATORS = ("generic_tree", "piper_vits", "rhvoice_data", "espeak_data", "espeak_ng_data")
BINDING_ROOTS = ("requirement", "engine_data")
PATH_POLICIES = ("component", "relative")
HOST_OS = ("linux",)
HOST_ARCHES = ("amd64", "arm64")
LIBC_TYPES = ("glibc", "musl")
OPTION_SCALAR_TYPES = ("string", "bool", "int", "number")
# Backwards-compatible private aliases for callers of older helpers.
MODEL_ASSET_FORMATS = ASSET_FORMATS
MODEL_ASSET_COMPONENT_RE = ASSET_COMPONENT_RE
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


SEMVER_RANGE_TOKEN_RE = re.compile(r"^(>=|<=|>|<|=|\^|~)?(.+)$")


def _semver_compare_tuple(version: str) -> tuple[int, int, int, tuple[tuple[int, Any], ...]]:
    validate_semver(version, "semantic version")
    core = version.split("+", 1)[0]
    pre = ""
    if "-" in core:
        core, pre = core.split("-", 1)
    major, minor, patch = (int(part) for part in core.split("."))
    if pre:
        identifiers: list[tuple[int, Any]] = []
        for item in pre.split("."):
            if item.isdigit():
                identifiers.append((0, int(item)))
            else:
                identifiers.append((1, item))
        return major, minor, patch, tuple(identifiers)
    return major, minor, patch, ()


def compare_semver(left: str, right: str) -> int:
    """Compare two strict semantic versions (``-1``, ``0`` or ``1``)."""
    lcore = _semver_compare_tuple(left)
    rcore = _semver_compare_tuple(right)
    if lcore[:3] != rcore[:3]:
        return -1 if lcore[:3] < rcore[:3] else 1
    lpre, rpre = lcore[3], rcore[3]
    if not lpre and not rpre:
        return 0
    if not lpre:
        return 1
    if not rpre:
        return -1
    for li, ri in zip(lpre, rpre):
        if li == ri:
            continue
        # Numeric identifiers have lower precedence than alphanumeric ones.
        if li[0] != ri[0]:
            return -1 if li[0] < ri[0] else 1
        return -1 if li[1] < ri[1] else 1
    if len(lpre) == len(rpre):
        return 0
    return -1 if len(lpre) < len(rpre) else 1


def validate_semver_range(value: Any, what: str) -> None:
    """Validate a small comparator-based semver range (``>=1.1.0 <2.0.0``)."""
    if not isinstance(value, str) or not value.strip():
        fail(f"{what} must be a non-empty semver range")
    if value != value.strip():
        fail(f"{what} {value!r} has leading/trailing whitespace")
    for token in value.split():
        match = SEMVER_RANGE_TOKEN_RE.match(token)
        if not match:
            fail(f"{what} {value!r} has invalid comparator {token!r}")
        version = match.group(2)
        validate_semver(version, f"{what} comparator {token!r}")


def _next_compat_version(version: str, op: str) -> str:
    major, minor, patch, _ = _semver_compare_tuple(version)
    if op == "^":
        if major > 0:
            return f"{major + 1}.0.0"
        if minor > 0:
            return f"0.{minor + 1}.0"
        return f"0.0.{patch + 1}"
    return f"{major}.{minor + 1}.0"


def semver_satisfies(version: str, range_expr: str) -> bool:
    """Return True when strict semver *version* satisfies *range_expr*."""
    validate_semver(version, "semantic version")
    validate_semver_range(range_expr, "semver range")
    for token in range_expr.split():
        match = SEMVER_RANGE_TOKEN_RE.match(token)
        assert match is not None
        op = match.group(1) or "="
        bound = match.group(2)
        cmp = compare_semver(version, bound)
        if op in ("=", ""):
            ok = cmp == 0
        elif op == ">=":
            ok = cmp >= 0
        elif op == "<=":
            ok = cmp <= 0
        elif op == ">":
            ok = cmp > 0
        elif op == "<":
            ok = cmp < 0
        elif op in ("^", "~"):
            ok = cmp >= 0 and compare_semver(version, _next_compat_version(bound, op)) < 0
        else:  # pragma: no cover - regex restrict operators
            ok = False
        if not ok:
            return False
    return True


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
        msg_path = tmp_path / "msg.bin"
        pub_path.write_bytes(der)
        sig_path.write_bytes(signature)
        # OpenSSL 3 rejects non-seekable stdin for one-shot rawin verification.
        msg_path.write_bytes(message)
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
                    "-in",
                    str(msg_path),
                ],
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


def _validate_voices_section(voices: Any, label: str) -> None:
    if not isinstance(voices, dict):
        fail(f"{label} voices must be an object")
    mode = voices.get("mode")
    if mode not in ("dynamic", "enumerated"):
        fail(f"{label} voices.mode {mode!r} must be dynamic or enumerated")
    items = voices.get("items", [])
    if not isinstance(items, list):
        fail(f"{label} voices.items must be a list")
    if mode == "enumerated" and not items:
        fail(f"{label} voices.mode enumerated requires items")
    seen_voices: set[tuple[str, str]] = set()
    for idx, item in enumerate(items):
        if not isinstance(item, dict) or not isinstance(item.get("name"), str) or not item["name"].strip():
            fail(f"{label} voices.items[{idx}] has an invalid name")
        key = (str(item.get("language", "")), item["name"])
        if key in seen_voices:
            fail(f"{label} voices.items[{idx}] duplicates voice {item['name']!r}")
        seen_voices.add(key)


def _validate_requirement_entry(
    req: Any,
    idx: int,
    engine: str,
    schema_version: int,
    files: dict[str, Any],
) -> str:
    label = f"manifest {engine} runtime.requirements[{idx}]"
    if not isinstance(req, dict):
        fail(f"{label} must be an object")
    allowed = {
        "id", "kind", "soname", "provided_by", "bundled_path", "system_packages",
        "optional", "default", "config_key", "format", "size_hint", "license_url",
        "hint_url",
    }
    unknown = set(req) - allowed
    if unknown:
        fail(f"{label} has unknown field(s): {', '.join(sorted(unknown))}")
    rid = req.get("id")
    if not isinstance(rid, str) or not rid.strip():
        fail(f"{label} has an empty id")
    kinds = ("library", "data_dir", "model_dir")
    if schema_version >= MANIFEST_SCHEMA_2:
        kinds = kinds + ("voice_data", "data")
    if req.get("kind") not in kinds:
        fail(f"manifest runtime requirement {rid!r} has an invalid kind")
    providers = ("system", "bundled", "user")
    if schema_version >= MANIFEST_SCHEMA_2:
        providers = providers + ("catalog",)
    provided = req.get("provided_by")
    if not isinstance(provided, list) or not provided:
        fail(f"manifest runtime requirement {rid!r} has empty provided_by")
    if any(p not in providers for p in provided):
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
    if "config_key" in req and (not isinstance(req["config_key"], str) or not req["config_key"].strip()):
        fail(f"manifest runtime requirement {rid!r} config_key must be a non-empty string")
    if "default" in req and not isinstance(req["default"], str):
        fail(f"manifest runtime requirement {rid!r} default must be a string")
    if req.get("kind") in ("voice_data", "data") and not req.get("config_key"):
        fail(f"manifest runtime requirement {rid!r} {req.get('kind')} requires config_key")
    if "optional" in req and not isinstance(req["optional"], bool):
        fail(f"manifest runtime requirement {rid!r} optional must be boolean")
    if "system_packages" in req:
        if not isinstance(req["system_packages"], dict) or any(
            not isinstance(k, str) or not isinstance(v, str) for k, v in req["system_packages"].items()
        ):
            fail(f"manifest runtime requirement {rid!r} system_packages must map strings to strings")
    return rid


def _validate_runtime_requirements(
    runtime: Any,
    engine: str,
    schema_version: int,
    files: dict[str, Any],
) -> dict[str, dict[str, Any]]:
    if runtime is None:
        return {}
    if not isinstance(runtime, dict):
        fail("manifest runtime must be an object")
    allowed = {"requirements"}
    if schema_version == MANIFEST_SCHEMA_1:
        allowed.add("model_requirements")
    unknown = set(runtime) - allowed
    if unknown:
        fail(f"manifest {engine} runtime has unknown/legacy field(s): {', '.join(sorted(unknown))}")
    if "model_requirements" in runtime:
        fail(f"manifest {engine} runtime.model_requirements was removed; use catalog schema-2 descriptors")
    reqs = runtime.get("requirements", [])
    if not isinstance(reqs, list):
        fail("manifest runtime.requirements must be a list")
    by_id: dict[str, dict[str, Any]] = {}
    for idx, req in enumerate(reqs):
        rid = _validate_requirement_entry(req, idx, engine, schema_version, files)
        if rid in by_id:
            fail(f"manifest runtime requirement {rid!r} is duplicated")
        by_id[rid] = req
    return by_id


def _config_schema_keys(schema: dict[str, Any]) -> set[str]:
    return {field["key"] for field in schema.get("fields", [])}


def _validate_pattern_list(patterns: Any, label: str, *, required: bool = False) -> list[str]:
    if not isinstance(patterns, list):
        fail(f"{label} must be a list")
    if required and not patterns:
        fail(f"{label} must be non-empty")
    result: list[str] = []
    seen: set[str] = set()
    for idx, pattern in enumerate(patterns):
        if not isinstance(pattern, str) or not pattern or len(pattern) > 256:
            fail(f"{label}[{idx}] has an invalid glob pattern")
        if pattern.startswith("/") or "\\" in pattern or "\x00" in pattern or "**" in pattern:
            fail(f"{label}[{idx}] pattern {pattern!r} is not allowed")
        if any(part in ("", ".", "..") for part in pattern.rstrip("/").split("/")):
            fail(f"{label}[{idx}] pattern {pattern!r} is not canonical")
        if not re.match(r"^[A-Za-z0-9._*?/-]+$", pattern):
            fail(f"{label}[{idx}] pattern {pattern!r} uses unsupported glob syntax")
        if pattern in seen:
            fail(f"{label} has duplicate pattern {pattern!r}")
        seen.add(pattern)
        result.append(pattern)
    return result


def _validate_layout_spec(layout: Any, label: str) -> None:
    if not isinstance(layout, dict):
        fail(f"{label} layout must be an object")
    unknown = set(layout) - {"validator", "required", "forbidden"}
    if unknown:
        fail(f"{label} layout has unknown field(s): {', '.join(sorted(unknown))}")
    validator = layout.get("validator")
    if validator not in ASSET_VALIDATORS:
        fail(f"{label} layout.validator {validator!r} is not allowlisted")
    required = layout.get("required", [])
    forbidden = layout.get("forbidden", [])
    _validate_pattern_list(required, f"{label} layout.required")
    _validate_pattern_list(forbidden, f"{label} layout.forbidden")
    if validator == "piper_vits":
        missing = [p for p in ("*.onnx", "tokens.txt", "espeak-ng-data/") if p not in required]
        if missing:
            fail(f"{label} piper_vits layout is missing required patterns: {', '.join(missing)}")
    if validator == "espeak_data":
        missing = [
            p for p in (
                "phondata", "phonindex", "phontab", "phondata-manifest",
                "intonations", "*_dict", "voices/",
            ) if p not in required
        ]
        if missing:
            fail(f"{label} espeak_data layout is missing required patterns: {', '.join(missing)}")
        if "espeak-ng-data/" not in forbidden:
            fail(f"{label} espeak_data layout must forbid espeak-ng-data/")
    if validator == "espeak_ng_data":
        missing = [
            p for p in (
                "phondata", "phonindex", "phontab", "phondata-manifest",
                "intonations", "*_dict", "voices/",
            ) if p not in required
        ]
        if missing:
            fail(f"{label} espeak_ng_data layout is missing required patterns: {', '.join(missing)}")
        for pattern in ("espeak-ng-data/", "espeak-data/"):
            if pattern not in forbidden:
                fail(f"{label} espeak_ng_data layout must forbid {pattern}")
    if validator == "rhvoice_data":
        if not required:
            fail(f"{label} rhvoice_data layout requires at least one required pattern")
        if not forbidden:
            fail(f"{label} rhvoice_data layout requires forbidden patterns")


def _validate_option_property(name: str, prop: Any, label: str) -> None:
    if not re.match(r"^[a-z][a-z0-9_]*$", name):
        fail(f"{label} install option name {name!r} is invalid")
    if name in {"secret", "password", "token", "command", "url", "path", "file", "runtime_key", "config_key"}:
        fail(f"{label} install option {name!r} is forbidden (data-only options)")
    if not isinstance(prop, dict):
        fail(f"{label} install option {name!r} must be an object")
    allowed = {
        "type", "enum", "enum_source", "pattern", "minimum", "maximum",
        "minLength", "maxLength", "default", "description",
    }
    unknown = set(prop) - allowed
    if unknown:
        fail(f"{label} install option {name!r} has unknown field(s): {', '.join(sorted(unknown))}")
    ptype = prop.get("type")
    if ptype not in OPTION_SCALAR_TYPES:
        fail(f"{label} install option {name!r} has unsupported type {ptype!r}")
    if "enum" in prop and "enum_source" in prop:
        fail(f"{label} install option {name!r} cannot combine enum and enum_source")
    if "enum_source" in prop:
        if ptype != "string" or prop["enum_source"] != "artifacts.variant":
            fail(f"{label} install option {name!r} has unsupported enum_source {prop['enum_source']!r}")
    if "enum" in prop:
        enum = prop["enum"]
        if not isinstance(enum, list) or not enum:
            fail(f"{label} install option {name!r} enum must be a non-empty list")
        for value in enum:
            if ptype == "string" and not isinstance(value, str):
                fail(f"{label} install option {name!r} enum values must be strings")
            if ptype == "bool" and not isinstance(value, bool):
                fail(f"{label} install option {name!r} enum values must be booleans")
            if ptype == "int" and (not isinstance(value, int) or isinstance(value, bool)):
                fail(f"{label} install option {name!r} enum values must be integers")
            if ptype == "number" and (not isinstance(value, (int, float)) or isinstance(value, bool)):
                fail(f"{label} install option {name!r} enum values must be numbers")
        if len({json.dumps(v, sort_keys=True) for v in enum}) != len(enum):
            fail(f"{label} install option {name!r} enum has duplicate values")
    if "pattern" in prop:
        if ptype != "string" or not isinstance(prop["pattern"], str):
            fail(f"{label} install option {name!r} pattern requires a string")
        try:
            re.compile(prop["pattern"])
        except re.error as exc:
            fail(f"{label} install option {name!r} has invalid pattern: {exc}")
    for bound in ("minimum", "maximum"):
        if bound in prop:
            value = prop[bound]
            if ptype not in ("int", "number"):
                fail(f"{label} install option {name!r} {bound} requires int or number")
            if not isinstance(value, (int, float)) or isinstance(value, bool):
                fail(f"{label} install option {name!r} {bound} must be numeric")
            if ptype == "int" and not isinstance(value, int):
                fail(f"{label} install option {name!r} {bound} must be an integer")
    if "minimum" in prop and "maximum" in prop and prop["minimum"] > prop["maximum"]:
        fail(f"{label} install option {name!r} minimum exceeds maximum")
    for bound in ("minLength", "maxLength"):
        if bound in prop:
            value = prop[bound]
            if ptype != "string" or not isinstance(value, int) or isinstance(value, bool) or value < 0:
                fail(f"{label} install option {name!r} {bound} must be a non-negative integer for strings")
    if "minLength" in prop and "maxLength" in prop and prop["minLength"] > prop["maxLength"]:
        fail(f"{label} install option {name!r} minLength exceeds maxLength")
    if "default" in prop:
        _validate_option_value(prop["default"], prop, f"{label} install option {name!r} default")


def _validate_option_value(value: Any, prop: dict[str, Any], label: str) -> None:
    ptype = prop["type"]
    if ptype == "string" and not isinstance(value, str):
        fail(f"{label} must be a string")
    if ptype == "bool" and not isinstance(value, bool):
        fail(f"{label} must be a boolean")
    if ptype == "int" and (not isinstance(value, int) or isinstance(value, bool)):
        fail(f"{label} must be an integer")
    if ptype == "number" and (not isinstance(value, (int, float)) or isinstance(value, bool)):
        fail(f"{label} must be a number")
    if "enum" in prop and value not in prop["enum"]:
        fail(f"{label} is not one of the allowed enum values")
    if "pattern" in prop and isinstance(value, str) and re.search(prop["pattern"], value) is None:
        fail(f"{label} does not match pattern")


def _validate_install_options(options: Any, label: str, runtime_keys: set[str]) -> dict[str, dict[str, Any]]:
    if not isinstance(options, dict):
        fail(f"{label} install_options must be an object")
    unknown = set(options) - {"type", "properties", "required", "additionalProperties", "description"}
    if unknown:
        fail(f"{label} install_options has unknown field(s): {', '.join(sorted(unknown))}")
    if options.get("type") != "object":
        fail(f"{label} install_options.type must be object")
    if options.get("additionalProperties") is not False:
        fail(f"{label} install_options.additionalProperties must be false")
    if "description" in options and not isinstance(options["description"], str):
        fail(f"{label} install_options.description must be a string")
    props = options.get("properties")
    if not isinstance(props, dict):
        fail(f"{label} install_options.properties must be an object")
    for name, prop in props.items():
        if not isinstance(name, str):
            fail(f"{label} install_options property name must be a string")
        if name in runtime_keys:
            fail(f"{label} install option {name!r} must not shadow runtime_config key")
        _validate_option_property(name, prop, label)
    required = options.get("required", [])
    if not isinstance(required, list) or any(not isinstance(name, str) for name in required):
        fail(f"{label} install_options.required must be a string list")
    if len(set(required)) != len(required):
        fail(f"{label} install_options.required has duplicates")
    for name in required:
        if name not in props:
            fail(f"{label} install_options.required references unknown option {name!r}")
    return props


def _validate_seed_rule(rule: Any, idx: int, label: str, runtime_keys: set[str], options: dict[str, dict[str, Any]]) -> None:
    slabel = f"{label} seeds[{idx}]"
    if not isinstance(rule, dict):
        fail(f"{slabel} must be an object")
    unknown = set(rule) - {"runtime_key", "value_from", "only_if_option", "only_if_value"}
    if unknown:
        fail(f"{slabel} has unknown field(s): {', '.join(sorted(unknown))}")
    key = rule.get("runtime_key")
    if not isinstance(key, str) or key not in runtime_keys:
        fail(f"{slabel} runtime_key {key!r} is not declared in runtime_config")
    value_from = rule.get("value_from")
    if not isinstance(value_from, str) or not value_from:
        fail(f"{slabel} value_from must be a non-empty string")
    if value_from.startswith("asset."):
        field = value_from[len("asset."):]
        allowed_asset_fields = {"id", "kind", "asset_version", "language", "voice"}
        if field not in allowed_asset_fields:
            fail(
                f"{slabel} asset seed field {value_from!r} is not supported "
                f"(allowed: {', '.join(sorted(allowed_asset_fields))})"
            )
    elif value_from.startswith("install_option."):
        option = value_from[len("install_option."):]
        if option not in options:
            fail(f"{slabel} references unknown install option {option!r}")
    elif value_from.startswith("literal:") or value_from.startswith("literal."):
        if not value_from.split(":", 1)[-1].split(".", 1)[-1]:
            fail(f"{slabel} literal seed value is empty")
    else:
        fail(f"{slabel} value_from {value_from!r} must be asset.<field>, install_option.<name> or literal:<value>")
    only_if = rule.get("only_if_option")
    if only_if is not None:
        if not isinstance(only_if, str) or only_if not in options:
            fail(f"{slabel} only_if_option {only_if!r} is not a declared install option")
    if "only_if_value" in rule:
        if only_if is None:
            fail(f"{slabel} only_if_value requires only_if_option")
        _validate_option_value(rule["only_if_value"], options[only_if], f"{slabel} only_if_value")


def _validate_asset_kinds_section(
    assets_section: Any,
    label: str,
    runtime_keys: set[str],
    requirements: dict[str, dict[str, Any]],
) -> None:
    if not isinstance(assets_section, dict):
        fail(f"{label} manifest assets must be an object")
    unknown = set(assets_section) - {"contract_version", "kinds"}
    if unknown:
        fail(f"{label} manifest assets has unknown field(s): {', '.join(sorted(unknown))}")
    if assets_section.get("contract_version") != ASSET_CONTRACT_VERSION:
        fail(f"{label} manifest assets.contract_version must be {ASSET_CONTRACT_VERSION}")
    kinds = assets_section.get("kinds")
    if not isinstance(kinds, dict) or not kinds:
        fail(f"{label} manifest assets.kinds must be a non-empty object")
    for kind, spec in kinds.items():
        klabel = f"{label} asset kind {kind!r}"
        if not isinstance(kind, str) or not ASSET_KIND_RE.match(kind):
            fail(f"{label} has invalid asset kind {kind!r}")
        if not isinstance(spec, dict):
            fail(f"{klabel} must be an object")
        unknown = set(spec) - {"class", "display", "binding", "layout", "install_options", "seeds"}
        if unknown:
            fail(f"{klabel} has unknown field(s): {', '.join(sorted(unknown))}")
        cls = spec.get("class")
        if cls == "library":
            fail(f"{klabel} class library is reserved and rejected in catalog")
        if cls not in ASSET_CLASSES:
            fail(f"{klabel} class {cls!r} is invalid")
        display = spec.get("display")
        if not isinstance(display, dict):
            fail(f"{klabel} display must be an object")
        if set(display) != {"singular", "plural"}:
            fail(f"{klabel} display must have exactly singular and plural")
        for field in ("singular", "plural"):
            if not isinstance(display.get(field), str) or not display[field].strip():
                fail(f"{klabel} display.{field} must be a non-empty string")
        binding = spec.get("binding")
        if not isinstance(binding, dict):
            fail(f"{klabel} binding must be an object")
        allowed_binding = {"requirement", "runtime_key", "root", "path_policy"}
        unknown = set(binding) - allowed_binding
        if unknown:
            fail(f"{klabel} binding has unknown field(s): {', '.join(sorted(unknown))}")
        if set(binding) != allowed_binding:
            fail(f"{klabel} binding must contain requirement, runtime_key, root and path_policy")
        req_id = binding.get("requirement")
        if not isinstance(req_id, str) or not req_id.strip():
            fail(f"{klabel} binding.requirement must be a non-empty string")
        runtime_key = binding.get("runtime_key")
        if not isinstance(runtime_key, str) or runtime_key not in runtime_keys:
            fail(f"{klabel} binding.runtime_key {runtime_key!r} is not declared in runtime_config")
        root = binding.get("root")
        if root not in BINDING_ROOTS:
            fail(f"{klabel} binding.root {root!r} must be requirement or engine_data")
        policy = binding.get("path_policy")
        if policy not in PATH_POLICIES:
            fail(f"{klabel} binding.path_policy {policy!r} must be component or relative")
        if root == "requirement":
            req = requirements.get(req_id)
            if req is None:
                fail(f"{klabel} binding.requirement {req_id!r} is not declared in runtime.requirements")
            if req.get("config_key") != runtime_key:
                fail(
                    f"{klabel} binding.requirement {req_id!r} config_key "
                    f"{req.get('config_key')!r} != runtime_key {runtime_key!r}"
                )
        elif root == "engine_data":
            req = requirements.get(req_id)
            if req is None:
                fail(f"{klabel} binding.requirement {req_id!r} is not declared in runtime.requirements")
            if req.get("kind") not in ("voice_data", "data"):
                fail(
                    f"{klabel} binding.requirement {req_id!r} kind {req.get('kind')!r} "
                    "must be voice_data or data for engine_data bindings"
                )
            if "catalog" not in req.get("provided_by", []):
                fail(
                    f"{klabel} binding.requirement {req_id!r} must allow catalog provider "
                    "for engine_data bindings"
                )
            if req.get("config_key") != runtime_key:
                fail(
                    f"{klabel} binding.requirement {req_id!r} config_key "
                    f"{req.get('config_key')!r} != runtime_key {runtime_key!r}"
                )
        _validate_layout_spec(spec.get("layout"), klabel)
        validator = spec["layout"]["validator"]
        if validator in ("rhvoice_data", "espeak_data", "espeak_ng_data"):
            if root != "engine_data":
                fail(f"{klabel} layout validator {validator!r} requires binding.root engine_data")
            expected_policy = "relative" if validator == "rhvoice_data" else "component"
            if policy != expected_policy:
                fail(
                    f"{klabel} layout validator {validator!r} requires binding.path_policy "
                    f"{expected_policy!r}"
                )
        elif validator == "generic_tree" and root == "engine_data":
            if policy != "component":
                fail(
                    f"{klabel} layout validator 'generic_tree' requires binding.path_policy "
                    "'component' with binding.root engine_data"
                )
        elif root == "engine_data":
            fail(f"{klabel} binding.root engine_data is only valid for data tree validators")
        options: dict[str, dict[str, Any]] = {}
        if "install_options" in spec:
            options = _validate_install_options(spec["install_options"], klabel, runtime_keys)
        seeds = spec.get("seeds", [])
        if not isinstance(seeds, list):
            fail(f"{klabel} seeds must be a list")
        seen_seed_keys: set[str] = set()
        for idx, rule in enumerate(seeds):
            _validate_seed_rule(rule, idx, klabel, runtime_keys, options)
            key = rule["runtime_key"]
            if key in seen_seed_keys:
                fail(f"{klabel} has duplicate seed for runtime_key {key!r}")
            seen_seed_keys.add(key)


def validate_manifest(manifest: Any) -> None:
    if not isinstance(manifest, dict):
        fail("manifest must be an object")
    schema_version = manifest.get("schema_version")
    if schema_version not in (MANIFEST_SCHEMA_1, MANIFEST_SCHEMA_2):
        fail("manifest schema_version must be 1 or 2")
    engine = manifest.get("engine")
    validate_engine_name(str(engine))
    validate_semver(str(manifest.get("plugin_version", "")), "manifest plugin_version")
    allowed_top = {
        "schema_version", "engine", "plugin_version", "display_name", "description",
        "publisher", "source", "tags", "engine_defaults", "compatibility", "runtime",
        "files", "voices",
    }
    if schema_version == MANIFEST_SCHEMA_1:
        allowed_top.add("config_schema")
    else:
        allowed_top.update({"runtime_config", "assets"})
    unknown_top = set(manifest) - allowed_top
    if unknown_top:
        fail(f"manifest has unknown field(s): {', '.join(sorted(unknown_top))}")
    if schema_version == MANIFEST_SCHEMA_1:
        if "runtime_config" in manifest or "assets" in manifest:
            fail("manifest schema 1 cannot declare runtime_config or assets; use schema_version 2")
    else:
        if "config_schema" in manifest:
            fail("manifest schema 2 must use runtime_config instead of config_schema")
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
        _validate_voices_section(voices, f"manifest {engine}")
    if schema_version == MANIFEST_SCHEMA_1:
        schema = manifest.get("config_schema")
        if schema is not None:
            validate_config_schema(schema, str(engine))
    else:
        runtime_config = manifest.get("runtime_config")
        if not isinstance(runtime_config, dict):
            fail("manifest schema 2 requires runtime_config")
        validate_config_schema(runtime_config, str(engine))
        runtime_keys = _config_schema_keys(runtime_config)
        requirements = _validate_runtime_requirements(
            manifest.get("runtime"), str(engine), schema_version, files
        )
        _validate_asset_kinds_section(
            manifest.get("assets"), str(engine), runtime_keys, requirements
        )
        return
    _validate_runtime_requirements(manifest.get("runtime"), str(engine), schema_version, files)


def _validate_version_string(value: Any, what: str) -> None:
    if not isinstance(value, str) or not re.match(r"^[0-9]+\.[0-9]+(?:\.[0-9]+)?$", value):
        fail(f"{what} {value!r} is not a valid numeric version")


def _validate_bundled_lib(value: Any, what: str) -> None:
    if not isinstance(value, str) or not value or len(value) > 255:
        fail(f"{what} has an invalid library name")
    if "/" in value or "\\" in value or "\x00" in value or ".." in value or value in (".", ".."):
        fail(f"{what} must be a bare library file name")
    if not re.match(r"^[A-Za-z0-9][A-Za-z0-9._+-]*$", value):
        fail(f"{what} has an invalid library name {value!r}")
    if value.startswith(("libc.so", "ld-linux", "ld-musl")):
        fail(f"{what} must not bundle glibc or the dynamic loader ({value!r})")


def validate_host_requirements(hr: Any, what: str) -> None:
    """Validate schema-2 artifact host_requirements (data or native)."""
    if not isinstance(hr, dict):
        fail(f"{what} host_requirements must be an object")
    allowed = {"os", "arch", "libc", "glibcxx_max", "kernel_min", "bundled_libs"}
    unknown = set(hr) - allowed
    if unknown:
        fail(f"{what} host_requirements has unknown field(s): {', '.join(sorted(unknown))}")
    os_name = hr.get("os")
    arch = hr.get("arch")
    if os_name not in ("any",) + HOST_OS:
        fail(f"{what} host_requirements.os {os_name!r} is invalid")
    if arch not in ("any",) + HOST_ARCHES:
        fail(f"{what} host_requirements.arch {arch!r} is invalid")
    if os_name == "any" or arch == "any":
        if os_name != "any" or arch != "any":
            fail(f"{what} host_requirements must use os any with arch any (or both native)")
        # Inert data artifacts carry no native requirements.
        if set(hr) != {"os", "arch"}:
            fail(f"{what} data artifact host_requirements may only declare os and arch")
        return
    if arch not in HOST_ARCHES:
        fail(f"{what} host_requirements.arch {arch!r} is unsupported")
    if "libc" in hr and hr["libc"] is not None:
        libc = hr["libc"]
        if not isinstance(libc, dict):
            fail(f"{what} host_requirements.libc must be an object or null")
        unknown = set(libc) - {"type", "min_version"}
        if unknown:
            fail(f"{what} host_requirements.libc has unknown field(s): {', '.join(sorted(unknown))}")
        if libc.get("type") not in LIBC_TYPES:
            fail(f"{what} host_requirements.libc.type {libc.get('type')!r} is unsupported")
        _validate_version_string(libc.get("min_version"), f"{what} host_requirements.libc.min_version")
    if "glibcxx_max" not in hr:
        fail(f"{what} native host_requirements requires glibcxx_max (null when host libstdc++ is unused)")
    if hr["glibcxx_max"] is not None:
        _validate_version_string(hr["glibcxx_max"], f"{what} host_requirements.glibcxx_max")
    libc_req = hr.get("libc")
    if (
        isinstance(libc_req, dict)
        and libc_req.get("type") == "musl"
        and hr["glibcxx_max"] is not None
    ):
        fail(f"{what} musl host_requirements must not declare glibcxx_max")
    if "bundled_libs" not in hr:
        fail(f"{what} native host_requirements requires bundled_libs (possibly empty)")
    libs = hr["bundled_libs"]
    if not isinstance(libs, list):
        fail(f"{what} host_requirements.bundled_libs must be a list")
    seen_libs: set[str] = set()
    for idx, lib in enumerate(libs):
        _validate_bundled_lib(lib, f"{what} host_requirements.bundled_libs[{idx}]")
        if lib in seen_libs:
            fail(f"{what} host_requirements.bundled_libs has duplicate {lib!r}")
        seen_libs.add(lib)
    if "kernel_min" in hr:
        _validate_version_string(hr["kernel_min"], f"{what} host_requirements.kernel_min")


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


DESCRIPTOR_ALLOWED_FIELDS = {
    "id", "kind", "asset_version", "requires_plugin", "min_voicego",
    "display_name", "description", "language", "voice", "recommended", "tags",
    "license", "license_url", "license_class", "source_url", "source_revision",
    "build_recipe", "requires", "conflicts", "replaces", "install_path", "artifacts",
}
DESCRIPTOR_REQUIRED_FIELDS = {
    "id", "kind", "asset_version", "requires_plugin", "min_voicego",
    "display_name", "description", "license", "license_url", "license_class",
    "source_url", "source_revision", "build_recipe", "install_path", "artifacts",
}
DESCRIPTOR_FORBIDDEN_RUNTIME_FIELDS = {
    "runtime_config", "config_schema", "binding", "install_options", "seeds", "options",
    "runtime_key", "runtime_keys", "secret", "secrets", "command", "commands",
    "hook", "hooks", "script", "scripts", "env", "environment",
}
ARTIFACT_ALLOWED_FIELDS = {
    "variant", "os", "arch", "url", "sha256", "size", "format",
    "host_requirements", "layout",
}
RELEASE_ASSET_ALLOWED_FIELDS = {
    "variant", "os", "arch", "url", "sha256", "size", "format", "host_requirements",
}
VERSION_PROVENANCE_FIELDS = (
    "license", "license_url", "license_class", "source_url", "source_revision", "build_recipe",
)


def _validate_asset_component(value: Any, what: str) -> None:
    if (
        not isinstance(value, str)
        or not value
        or len(value) > 128
        or ".." in value
        or not ASSET_COMPONENT_RE.match(value)
    ):
        fail(f"{what} has an invalid value {value!r}")


def _validate_safe_install_path(value: Any, what: str) -> None:
    if not isinstance(value, str) or not value:
        fail(f"{what} must be a non-empty relative path")
    if len(value.encode("utf-8")) > MAX_PATH_BYTES:
        fail(f"{what} is too long")
    if value.startswith("/") or "\\" in value or "\x00" in value:
        fail(f"{what} must be a relative POSIX path: {value!r}")
    parts = value.split("/")
    for part in parts:
        if part in ("", ".", "..") or len(part.encode("utf-8")) > MAX_PATH_COMPONENT_BYTES:
            fail(f"{what} is not a canonical relative path: {value!r}")
        if not ASSET_COMPONENT_RE.match(part):
            fail(f"{what} has an invalid path component {part!r}")


def _validate_string_list(value: Any, what: str, *, required: bool = False) -> list[str]:
    if not isinstance(value, list):
        fail(f"{what} must be a list")
    if required and not value:
        fail(f"{what} must be non-empty")
    seen: set[str] = set()
    result: list[str] = []
    for idx, item in enumerate(value):
        if not isinstance(item, str) or not item or len(item) > 128:
            fail(f"{what}[{idx}] must be a non-empty string")
        if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in item):
            fail(f"{what}[{idx}] contains control characters")
        if item in seen:
            fail(f"{what} has duplicate value {item!r}")
        seen.add(item)
        result.append(item)
    return result


def _validate_asset_ref_list(value: Any, what: str) -> None:
    if value is None:
        return
    if not isinstance(value, list):
        fail(f"{what} must be a list")
    seen: set[str] = set()
    for idx, ref in enumerate(value):
        if not isinstance(ref, str) or not ref or len(ref) > 256:
            fail(f"{what}[{idx}] must be a non-empty asset reference")
        if not re.match(r"^[A-Za-z0-9][A-Za-z0-9._-]*(?:@[^\s]+)?$", ref):
            fail(f"{what}[{idx}] has an invalid asset reference {ref!r}")
        if "@" in ref:
            ref_id, ref_version = ref.split("@", 1)
            _validate_asset_component(ref_id, f"{what}[{idx}] asset id")
            validate_semver_range(ref_version, f"{what}[{idx}] asset version")
        if ref in seen:
            fail(f"{what} has duplicate reference {ref!r}")
        seen.add(ref)


def _layout_pin(pin: Any, what: str) -> dict[str, Any]:
    if isinstance(pin, str):
        if pin not in ASSET_VALIDATORS:
            fail(f"{what} layout pin {pin!r} is not allowlisted")
        return {"validator": pin}
    if isinstance(pin, dict):
        _validate_layout_spec(pin, what)
        return pin
    fail(f"{what} layout pin must be a validator name or layout object")
    raise AssertionError


def _layout_validator(pin: Any, what: str) -> str:
    return str(_layout_pin(pin, what)["validator"])


def _validate_layout_pin(pin: Any, layout: dict[str, Any], what: str) -> None:
    """A catalog layout pin may only narrow the manifest-signed layout."""
    parsed = _layout_pin(pin, what)
    expected_validator = layout["validator"]
    if parsed["validator"] != expected_validator:
        fail(
            f"{what} layout pin {parsed['validator']!r} "
            f"does not match manifest validator {expected_validator!r}"
        )
    if not isinstance(pin, dict):
        return
    if "required" in pin:
        manifest_required = list(layout.get("required", []))
        missing = [pattern for pattern in manifest_required if pattern not in pin["required"]]
        if missing:
            fail(
                f"{what} layout pin drops manifest required pattern(s): "
                f"{', '.join(missing)}"
            )
    if "forbidden" in pin:
        manifest_forbidden = set(layout.get("forbidden", []))
        if set(pin["forbidden"]) != manifest_forbidden:
            fail(f"{what} layout pin changes manifest forbidden patterns")


def _validate_descriptor_artifact(art: Any, label: str) -> None:
    if not isinstance(art, dict):
        fail(f"{label} must be an object")
    unknown = set(art) - ARTIFACT_ALLOWED_FIELDS
    if unknown:
        fail(f"{label} has unknown field(s): {', '.join(sorted(unknown))}")
    forbidden = set(art) & DESCRIPTOR_FORBIDDEN_RUNTIME_FIELDS
    if forbidden:
        fail(f"{label} must not declare runtime field(s): {', '.join(sorted(forbidden))}")
    missing = ARTIFACT_ALLOWED_FIELDS - {"layout"} - set(art)
    if missing:
        fail(f"{label} is missing field(s): {', '.join(sorted(missing))}")
    for field in ("variant", "os", "arch"):
        if not isinstance(art[field], str) or not art[field].strip():
            fail(f"{label} missing {field}")
    fmt = art["format"]
    if fmt not in ASSET_FORMATS:
        fail(f"{label} has unsupported format {fmt!r} (want tar.gz or tar.bz2)")
    url = art["url"]
    if not isinstance(url, str) or not is_allowed_url(url, allow_local=True):
        fail(f"{label} has unsupported url {url!r}")
    if not url.endswith("." + fmt):
        fail(f"{label} url {url!r} does not match format {fmt!r}")
    if not HEX64_RE.match(str(art.get("sha256", ""))):
        fail(f"{label} has an invalid sha256")
    size = art["size"]
    if not isinstance(size, int) or isinstance(size, bool) or size <= 0 or size > MAX_MODEL_ARCHIVE_SIZE:
        fail(f"{label} has invalid size {size!r}")
    if "host_requirements" not in art:
        fail(f"{label} requires host_requirements")
    validate_host_requirements(art["host_requirements"], label)
    if art["variant"] == "data":
        if art["os"] != "any" or art["arch"] != "any":
            fail(f"{label} data artifact must declare os=any and arch=any")
        if fmt != "tar.gz":
            fail(f"{label} data artifact must use tar.gz format")
        if art["host_requirements"] != {"os": "any", "arch": "any"}:
            fail(f"{label} data artifact host_requirements must be exactly os=any arch=any")
    if "layout" in art:
        _layout_validator(art["layout"], label)


def validate_asset_descriptor(descriptor: Any, label: str) -> None:
    if not isinstance(descriptor, dict):
        fail(f"{label} must be an object")
    forbidden = set(descriptor) & DESCRIPTOR_FORBIDDEN_RUNTIME_FIELDS
    if forbidden:
        fail(f"{label} must not declare runtime/install field(s): {', '.join(sorted(forbidden))}")
    unknown = set(descriptor) - DESCRIPTOR_ALLOWED_FIELDS
    if unknown:
        fail(f"{label} has unknown field(s): {', '.join(sorted(unknown))}")
    missing = DESCRIPTOR_REQUIRED_FIELDS - set(descriptor)
    if missing:
        fail(f"{label} is missing field(s): {', '.join(sorted(missing))}")
    _validate_asset_component(descriptor["id"], f"{label} id")
    kind = descriptor["kind"]
    if not isinstance(kind, str) or not ASSET_KIND_RE.match(kind):
        fail(f"{label} has invalid kind {kind!r}")
    validate_semver(str(descriptor["asset_version"]), f"{label} asset_version")
    validate_semver_range(descriptor["requires_plugin"], f"{label} requires_plugin")
    validate_semver(str(descriptor["min_voicego"]), f"{label} min_voicego")
    for field in ("display_name", "license", "source_url", "source_revision", "build_recipe"):
        if not isinstance(descriptor[field], str) or not descriptor[field].strip():
            fail(f"{label} {field} must be a non-empty string")
    if "description" in descriptor:
        if not isinstance(descriptor["description"], str) or not descriptor["description"].strip():
            fail(f"{label} description must be a non-empty string")
    for field in ("language", "voice"):
        if field in descriptor and (not isinstance(descriptor[field], str) or not descriptor[field].strip()):
            fail(f"{label} {field} must be a non-empty string")
    if "recommended" in descriptor and not isinstance(descriptor["recommended"], bool):
        fail(f"{label} recommended must be boolean")
    if "tags" in descriptor:
        _validate_string_list(descriptor["tags"], f"{label} tags")
    if descriptor["license_class"] not in LICENSE_CLASSES:
        fail(f"{label} license_class {descriptor['license_class']!r} must be free, nonfree or unknown")
    if not isinstance(descriptor["license_url"], str) or not is_allowed_url(descriptor["license_url"]):
        fail(f"{label} license_url has unsupported URL {descriptor['license_url']!r}")
    if not isinstance(descriptor["source_url"], str) or not is_allowed_url(descriptor["source_url"]):
        fail(f"{label} source_url has unsupported URL {descriptor['source_url']!r}")
    for field in ("requires", "conflicts", "replaces"):
        _validate_asset_ref_list(descriptor.get(field), f"{label} {field}")
    _validate_safe_install_path(descriptor["install_path"], f"{label} install_path")
    artifacts = descriptor["artifacts"]
    if not isinstance(artifacts, list) or not artifacts:
        fail(f"{label} artifacts must be non-empty")
    seen_artifacts: set[tuple[str, str, str]] = set()
    for idx, art in enumerate(artifacts):
        alabel = f"{label} artifacts[{idx}]"
        _validate_descriptor_artifact(art, alabel)
        key = (art["variant"], art["os"], art["arch"])
        if key in seen_artifacts:
            fail(f"{label} has duplicate artifact {key!r}")
        seen_artifacts.add(key)
    # Descriptor kind must have a usable artifact variant for variant selection.
    if not any(isinstance(art.get("variant"), str) and art["variant"] for art in artifacts):
        fail(f"{label} has no artifact variant")


def _validate_release_asset(asset: Any, label: str) -> None:
    if not isinstance(asset, dict):
        fail(f"{label} must be an object")
    unknown = set(asset) - RELEASE_ASSET_ALLOWED_FIELDS
    if unknown:
        fail(f"{label} has unknown field(s): {', '.join(sorted(unknown))}")
    for field in ("variant", "os", "arch"):
        if not isinstance(asset.get(field), str) or not asset[field].strip():
            fail(f"{label} missing {field}")
    fmt = asset.get("format")
    if fmt != "tar.gz":
        fail(f"{label} has unsupported format {fmt!r} (want tar.gz)")
    url = asset.get("url")
    if not isinstance(url, str) or not is_allowed_url(url, allow_local=True):
        fail(f"{label} has unsupported url {url!r}")
    if not url.endswith(".tar.gz"):
        fail(f"{label} url must end in .tar.gz")
    if not HEX64_RE.match(str(asset.get("sha256", ""))):
        fail(f"{label} has an invalid sha256")
    size = asset.get("size")
    if not isinstance(size, int) or isinstance(size, bool) or size <= 0 or size > MAX_CATALOG_ASSET_SIZE:
        fail(f"{label} has invalid size {size!r}")
    if "host_requirements" not in asset:
        fail(f"{label} requires host_requirements")
    hr = asset["host_requirements"]
    validate_host_requirements(hr, label)
    if hr.get("os") == "any" or hr.get("arch") == "any":
        fail(f"{label} native bundle host_requirements must be native, not any")
    if hr.get("os") != asset["os"] or hr.get("arch") != asset["arch"]:
        fail(
            f"{label} host_requirements os/arch {hr.get('os')}/{hr.get('arch')} "
            f"!= asset {asset['os']}/{asset['arch']}"
        )


def _validate_version_provenance(ver: dict[str, Any], label: str) -> None:
    present = [field for field in VERSION_PROVENANCE_FIELDS if field in ver]
    if not present:
        return
    for field in present:
        value = ver[field]
        if not isinstance(value, str) or not value.strip():
            fail(f"{label} {field} must be a non-empty string")
    if "license_class" in ver and ver["license_class"] not in LICENSE_CLASSES:
        fail(f"{label} license_class {ver['license_class']!r} must be free, nonfree or unknown")
    for field in ("license_url", "source_url"):
        if field in ver and not is_allowed_url(ver[field]):
            fail(f"{label} {field} has unsupported URL {ver[field]!r}")


def validate_catalog(catalog: Any) -> None:
    if not isinstance(catalog, dict):
        fail("catalog must be an object")
    if catalog.get("schema_version") != CATALOG_SCHEMA_VERSION:
        fail(f"catalog schema_version must be {CATALOG_SCHEMA_VERSION}")
    if catalog.get("asset_contract_version") != ASSET_CONTRACT_VERSION:
        fail(f"catalog asset_contract_version must be {ASSET_CONTRACT_VERSION}")
    if catalog.get("requires_manifest_schema") != REQUIRES_MANIFEST_SCHEMA:
        fail(f"catalog requires_manifest_schema must be {REQUIRES_MANIFEST_SCHEMA}")
    allowed_top = {
        "schema_version", "asset_contract_version", "requires_manifest_schema",
        "generated_at", "plugins",
    }
    unknown = set(catalog) - allowed_top
    if unknown:
        fail(f"catalog has unknown field(s): {', '.join(sorted(unknown))}")
    plugins = catalog.get("plugins")
    if not isinstance(plugins, dict) or not plugins:
        fail("catalog plugins must be a non-empty object")
    for engine, plugin in plugins.items():
        validate_engine_name(engine)
        if not isinstance(plugin, dict):
            fail(f"catalog plugin {engine!r} must be an object")
        allowed_plugin = {
            "engine", "display_name", "description", "source_repo", "publisher_key",
            "tags", "versions", "assets",
        }
        unknown = set(plugin) - allowed_plugin
        if unknown:
            fail(f"catalog plugin {engine!r} has unknown/legacy field(s): {', '.join(sorted(unknown))}")
        if plugin.get("engine") not in (None, "", engine):
            fail(f"catalog plugin {engine!r} engine field does not match key")
        pub = plugin.get("publisher_key", "")
        if pub:
            raw = decode_b64(pub, f"catalog plugin {engine!r} publisher_key")
            if len(raw) != 32:
                fail(f"catalog plugin {engine!r} publisher_key is not 32 bytes")
        if "tags" in plugin:
            _validate_string_list(plugin["tags"], f"catalog plugin {engine!r} tags")
        plugin_assets = plugin.get("assets")
        if not isinstance(plugin_assets, list):
            fail(f"catalog plugin {engine!r} assets must be a list")
        seen_descriptors: set[tuple[str, str]] = set()
        for idx, desc in enumerate(plugin_assets):
            dlabel = f"catalog plugin {engine!r} assets[{idx}]"
            validate_asset_descriptor(desc, dlabel)
            dkey = (desc["id"], desc["asset_version"])
            if dkey in seen_descriptors:
                fail(f"catalog plugin {engine!r} has duplicate asset {dkey!r}")
            seen_descriptors.add(dkey)
        descriptor_ids = {desc["id"] for desc in plugin_assets}
        for desc in plugin_assets:
            for ref in desc.get("requires", []) or []:
                ref_id = ref.split("@", 1)[0]
                if ref_id == desc["id"]:
                    fail(f"catalog plugin {engine!r} asset {desc['id']!r} requires itself")
                if ref_id not in descriptor_ids:
                    fail(
                        f"catalog plugin {engine!r} asset {desc['id']!r} requires unknown "
                        f"asset {ref_id!r} (must exist in the same plugin catalog)"
                    )
        versions = plugin.get("versions")
        if not isinstance(versions, dict) or not versions:
            fail(f"catalog plugin {engine!r} versions must be non-empty")
        for version, ver in versions.items():
            validate_semver(str(version), f"catalog plugin {engine!r} version key")
            if not isinstance(ver, dict):
                fail(f"catalog plugin {engine!r} version {version!r} must be an object")
            allowed_version = {
                "plugin_version", "engine_protocol", "min_voicego", "voices",
                "config_schema", "assets", *VERSION_PROVENANCE_FIELDS,
            }
            unknown = set(ver) - allowed_version
            if unknown:
                fail(
                    f"catalog {engine}@{version} has unknown/legacy field(s): "
                    f"{', '.join(sorted(unknown))}"
                )
            validate_semver(str(ver.get("plugin_version", "")), f"catalog {engine}@{version} plugin_version")
            if _semver_core(str(ver["plugin_version"])) != _semver_core(str(version)):
                fail(f"catalog {engine}@{version} plugin_version is not semver-equivalent to version key")
            if "engine_protocol" in ver:
                proto = ver["engine_protocol"]
                if not isinstance(proto, dict) or proto.get("major") != PROTOCOL_MAJOR:
                    fail(f"catalog {engine}@{version} engine_protocol.major must be 1")
                if not isinstance(proto.get("min_minor"), int) or proto["min_minor"] < 0 or proto["min_minor"] > 64:
                    fail(f"catalog {engine}@{version} engine_protocol.min_minor is invalid")
            if "min_voicego" in ver:
                validate_semver(str(ver["min_voicego"]), f"catalog {engine}@{version} min_voicego")
            _validate_version_provenance(ver, f"catalog {engine}@{version}")
            if "voices" in ver:
                _validate_voices_section(ver["voices"], f"catalog {engine}@{version}")
            if "config_schema" in ver:
                validate_config_schema(ver["config_schema"], f"catalog {engine}@{version}")
            assets = ver.get("assets")
            if not isinstance(assets, list) or not assets:
                fail(f"catalog {engine}@{version} assets must be non-empty")
            seen_assets: set[tuple[str, str, str]] = set()
            for idx, asset in enumerate(assets):
                alabel = f"catalog {engine}@{version} asset[{idx}]"
                _validate_release_asset(asset, alabel)
                key = (asset["variant"], asset["os"], asset["arch"])
                if key in seen_assets:
                    fail(f"catalog {engine}@{version} has duplicate asset {key!r}")
                seen_assets.add(key)
        # Every plugin-level descriptor must target at least one released plugin version.
        version_keys = [str(v) for v in versions]
        for desc in plugin_assets:
            if not any(semver_satisfies(v, desc["requires_plugin"]) for v in version_keys):
                fail(
                    f"catalog plugin {engine!r} asset {desc['id']!r} requires_plugin "
                    f"{desc['requires_plugin']!r} matches no released plugin version"
                )


def _descriptor_applicable(
    descriptor: dict[str, Any],
    manifest: dict[str, Any],
    host_version: Optional[str],
) -> bool:
    if manifest["schema_version"] == MANIFEST_SCHEMA_1:
        return False
    if not semver_satisfies(manifest["plugin_version"], descriptor["requires_plugin"]):
        return False
    if host_version is not None and compare_semver(host_version, descriptor["min_voicego"]) < 0:
        return False
    return True


def select_applicable_asset_descriptors(
    descriptors: Any,
    manifest: Any,
    host_version: Optional[str] = None,
) -> list[dict[str, Any]]:
    """Return catalog descriptors applicable to the installed manifest and host."""
    validate_manifest(manifest)
    if not isinstance(descriptors, list):
        fail("catalog assets must be a list")
    if host_version is not None:
        validate_semver(host_version, "host version")
    for idx, desc in enumerate(descriptors):
        validate_asset_descriptor(desc, f"catalog assets[{idx}]")
    if manifest["schema_version"] == MANIFEST_SCHEMA_1:
        return []
    return [
        desc for desc in descriptors
        if _descriptor_applicable(desc, manifest, host_version)
    ]


def validate_plugin_assets_against_manifest(
    descriptors: Any,
    manifest: Any,
    label: str,
    host_version: Optional[str] = None,
) -> None:
    """Cross-check applicable catalog asset descriptors against a bundle manifest."""
    validate_manifest(manifest)
    if not isinstance(descriptors, list):
        fail(f"{label} assets must be a list")
    if host_version is not None:
        validate_semver(host_version, "host version")
    # Reject malformed catalog descriptors even when they target another version.
    for idx, desc in enumerate(descriptors):
        validate_asset_descriptor(desc, f"{label} assets[{idx}]")
    schema_version = manifest["schema_version"]
    if schema_version == MANIFEST_SCHEMA_1:
        return
    applicable = [
        (idx, desc) for idx, desc in enumerate(descriptors)
        if _descriptor_applicable(desc, manifest, host_version)
    ]
    if not applicable:
        fail(
            f"{label} schema-2 manifest requires at least one catalog asset descriptor "
            f"applicable to plugin_version {manifest['plugin_version']!r}"
        )
    kinds = manifest["assets"]["kinds"]
    applicable_ids = {desc["id"] for _, desc in applicable}
    for idx, desc in applicable:
        dlabel = f"{label} assets[{idx}]"
        for ref in desc.get("requires", []) or []:
            ref_id = ref.split("@", 1)[0]
            if ref_id == desc["id"]:
                fail(f"{dlabel} requires itself")
            if ref_id not in applicable_ids:
                fail(
                    f"{dlabel} requires asset {ref_id!r} which is not applicable "
                    "to this plugin version"
                )
        kind = desc["kind"]
        spec = kinds.get(kind)
        if spec is None:
            fail(f"{dlabel} kind {kind!r} is not declared in manifest assets.kinds")
        if spec["binding"]["path_policy"] == "component":
            _validate_asset_component(desc["install_path"], f"{dlabel} install_path")
        else:
            _validate_safe_install_path(desc["install_path"], f"{dlabel} install_path")
        for aidx, art in enumerate(desc["artifacts"]):
            if "layout" in art:
                _validate_layout_pin(
                    art["layout"], spec["layout"], f"{dlabel} artifacts[{aidx}]"
                )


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
    """Atomically write data via a same-directory temp file, fsync and rename."""
    temp_path: Optional[Path] = None
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        fd, raw_temp = tempfile.mkstemp(
            prefix=f".{path.name}.", suffix=".tmp", dir=path.parent
        )
        temp_path = Path(raw_temp)
        with os.fdopen(fd, "wb") as handle:
            handle.write(data)
            handle.flush()
            os.fsync(handle.fileno())
        os.chmod(temp_path, mode)
        os.replace(temp_path, path)
        temp_path = None
        dir_fd = os.open(path.parent, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
        try:
            os.fsync(dir_fd)
        finally:
            os.close(dir_fd)
    except OSError as exc:
        if temp_path is not None:
            try:
                temp_path.unlink()
            except OSError:
                pass
        fail(f"cannot write {path}: {exc}")


if __name__ == "__main__":
    _url_self_test()
    print("url validation self-test ok")
