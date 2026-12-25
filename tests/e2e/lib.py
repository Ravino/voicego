#!/usr/bin/env python3
"""Shared harness for voicego v2.7 (ADR-0017) CLI/plugin e2e tests.

Standard library plus `cryptography` (ed25519). Every test runs against
isolated XDG/HOME directories under a user-owned scratch directory; nothing
touches the production voicego install, live daemon, audio stack or session
bus.
"""

from __future__ import annotations

import base64
import errno
import gzip
import hashlib
import http.server
import io
import json
import os
import pty
import re
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tarfile
import threading
import time
import traceback
import uuid
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Iterable

try:
    from cryptography.hazmat.primitives import serialization
    from cryptography.hazmat.primitives.asymmetric.ed25519 import (
        Ed25519PrivateKey,
        Ed25519PublicKey,
    )
except Exception as exc:  # pragma: no cover - environment diagnostic
    raise SystemExit(f"e2e fixtures require the 'cryptography' Python package: {exc}")

REPO_ROOT = Path(__file__).resolve().parents[2]
BIN_DIR = Path(os.environ.get("VOICEGO_E2E_BIN_DIR", REPO_ROOT / "build" / "w8b-bin"))
VOICE_BIN = BIN_DIR / "voicego"
VOICEGOD_BIN = BIN_DIR / "voicegod"
FAKE_ENGINE_BIN = BIN_DIR / "voicego-engine-fake"

INDEX_SIG_DOMAIN = b"voicego-plugin-index-v1\n"
MANIFEST_SIG_DOMAIN = b"voicego-plugin-manifest-v1\n"
TAR_MTIME = 1700000000
GOOS = "linux"
GOARCH = "amd64"

EXIT_OK = 0
EXIT_OPERATIONAL = 1
EXIT_USAGE = 2
EXIT_VALIDATION = 3
EXIT_RUNTIME = 4
EXIT_CONFLICT = 5


# ---------------------------------------------------------------------------
# Result reporting
# ---------------------------------------------------------------------------


class SkipTest(Exception):
    """Raised to mark one test scenario as skipped with a reason."""


class Reporter:
    def __init__(self, suite: str):
        self.suite = suite
        self.passed = 0
        self.failed = 0
        self.skipped = 0
        self.failures: list[tuple[str, str]] = []
        self.skips: list[tuple[str, str]] = []

    def pass_(self, name: str) -> None:
        self.passed += 1
        print(f"PASS [{self.suite}] {name}", flush=True)

    def fail(self, name: str, detail: str) -> None:
        self.failed += 1
        self.failures.append((name, detail))
        one_line = detail.replace("\n", " | ")[:800]
        print(f"FAIL [{self.suite}] {name}: {one_line}", flush=True)

    def skip(self, name: str, reason: str) -> None:
        self.skipped += 1
        self.skips.append((name, reason))
        print(f"SKIP [{self.suite}] {name}: {reason}", flush=True)

    def run(self, name: str, fn: Callable[[], None]) -> None:
        try:
            fn()
        except SkipTest as exc:
            self.skip(name, str(exc))
        except AssertionError as exc:
            self.fail(name, str(exc))
        except Exception as exc:  # noqa: BLE001 - report unexpected failures
            tb = traceback.format_exc(limit=4)
            self.fail(name, f"{type(exc).__name__}: {exc} :: {tb}")
        else:
            self.pass_(name)

    def summary(self) -> int:
        total = self.passed + self.failed + self.skipped
        print(
            f"SUMMARY [{self.suite}] total={total} passed={self.passed} "
            f"failed={self.failed} skipped={self.skipped}",
            flush=True,
        )
        return 0 if self.failed == 0 else 1


ANSI_RE = re.compile(r"\x1b\[[0-9;?]*[A-Za-z]")


def strip_ansi(text: str) -> str:
    return ANSI_RE.sub("", text)


def extract_json_objects(text: str) -> list[dict[str, Any]]:
    """Extract top-level JSON objects from a transcript with echo/prompts."""
    clean = text.replace("\r", "")
    dec = json.JSONDecoder()
    out: list[dict[str, Any]] = []
    i = 0
    while True:
        i = clean.find("{", i)
        if i < 0:
            break
        try:
            obj, end = dec.raw_decode(clean, i)
        except Exception:  # noqa: BLE001 - skip non-JSON braces
            i += 1
            continue
        if isinstance(obj, dict):
            out.append(obj)
        i = end
    return out


def require(cond: bool, msg: str) -> None:
    if not cond:
        raise AssertionError(msg)


def require_eq(got: Any, want: Any, msg: str) -> None:
    if got != want:
        raise AssertionError(f"{msg}: got {got!r}, want {want!r}")


def skip(reason: str) -> None:
    raise SkipTest(reason)


# ---------------------------------------------------------------------------
# Safe scratch directory (mirrors scripts/lib/safe_test_path.sh)
# ---------------------------------------------------------------------------


def _mode_safe_dir(path: Path, *, allow_root_sticky_ancestor: bool = False) -> bool:
    try:
        st = path.lstat()
    except OSError:
        return False
    if not stat.S_ISDIR(st.st_mode):
        return False
    if st.st_uid == os.geteuid():
        if st.st_mode & 0o022 and not (
            allow_root_sticky_ancestor and st.st_mode & stat.S_ISVTX
        ):
            return False
        return True
    if allow_root_sticky_ancestor and st.st_uid == 0:
        # Only root-owned directories on the ancestor chain are tolerated,
        # and only when not group/world-writable unless sticky (/tmp).
        if st.st_mode & 0o022 and not (st.st_mode & stat.S_ISVTX):
            return False
        return True
    return False


def is_safe_user_dir(path: Path) -> bool:
    """True when path is a user-owned dir with no unsafe writable ancestor."""
    if not path.exists():
        return False
    if not _mode_safe_dir(path):
        return False
    for anc in path.resolve().parents:
        if not _mode_safe_dir(anc, allow_root_sticky_ancestor=True):
            return False
    # The resolved path itself must still be user-owned and not writable by
    # group/other even if it was reached through a symlink.
    st = path.resolve().lstat()
    return st.st_uid == os.geteuid() and not (st.st_mode & 0o022)


def find_scratch_base() -> Path:
    candidates: list[Path] = []
    for var in ("TEST_TMP_ROOT", "VOICEGO_TEST_TMP_ROOT"):
        val = os.environ.get(var, "").strip()
        if val:
            candidates.append(Path(val))
    # Project-local default (same root as scripts/vg_tmp.py); no /tmp fallback.
    candidates.append(REPO_ROOT / "tmp")
    xdg_rt = os.environ.get("XDG_RUNTIME_DIR", "").strip()
    if xdg_rt:
        candidates.append(Path(xdg_rt) / "vgt")
    candidates.append(Path(f"/run/user/{os.geteuid()}/vgt"))
    candidates.append(REPO_ROOT / "build" / "tmp")
    for cand in candidates:
        if cand.exists():
            if is_safe_user_dir(cand):
                return cand
            continue
        parent = cand.parent
        if parent.exists() and is_safe_user_dir(parent):
            try:
                cand.mkdir(mode=0o700)
                os.chmod(cand, 0o700)
            except OSError:
                continue
            if is_safe_user_dir(cand):
                return cand
    raise SystemExit(
        "no safe user-owned scratch directory available; "
        "set TEST_TMP_ROOT to a short user-owned 0700 path "
        "or fix permissions on <repo>/tmp"
    )


class RunDir:
    """A uniquely named, user-owned scratch directory under the test root.

    Names are deliberately short: the daemon creates go-plugin UNIX sockets
    under XDG_RUNTIME_DIR/voicego/plugins/g-<n>/plugin-dir<n>/plugin<n>, and
    Linux AF_UNIX sun_path is capped at 108 bytes including the NUL byte.
    """

    _NAME_RE = re.compile(r"vge[0-9a-f]{6}")

    def __init__(self) -> None:
        self.base = find_scratch_base()
        # 9 chars total keeps the worst plugin socket path well under 108
        # bytes even under /run/user/<uid>/vgt.
        name = f"vge{os.urandom(3).hex()}"
        self.path = self.base / name
        os.mkdir(self.path, 0o700)
        os.chmod(self.path, 0o700)
        self._keep = os.environ.get("W8B_KEEP", "") not in ("", "0")
        self._counter = 0

    def new_dir(self, prefix: str) -> Path:
        self._counter += 1
        p = self.path / f"{prefix}{self._counter}"
        os.mkdir(p, 0o700)
        os.chmod(p, 0o700)
        return p

    def cleanup(self) -> None:
        if self._keep:
            print(f"KEEP {self.path}", flush=True)
            return
        # Only remove our own directory, never the shared base or siblings.
        try:
            st = self.path.lstat()
        except OSError:
            return
        if not stat.S_ISDIR(st.st_mode) or st.st_uid != os.geteuid():
            return
        if self.path.parent != self.base or not self._NAME_RE.fullmatch(self.path.name):
            return
        shutil.rmtree(self.path, ignore_errors=True)

    def __enter__(self) -> "RunDir":
        return self

    def __exit__(self, *exc: object) -> None:
        self.cleanup()


# ---------------------------------------------------------------------------
# Subprocess environment
# ---------------------------------------------------------------------------


@dataclass
class RunResult:
    argv: list[str]
    rc: int
    out: str
    err: str

    def json(self) -> Any:
        try:
            return json.loads(self.out)
        except Exception as exc:  # noqa: BLE001
            raise AssertionError(
                f"stdout is not valid JSON ({exc}); rc={self.rc} "
                f"out={self.out[:300]!r} err={self.err[:300]!r}"
            ) from exc

    def brief(self) -> str:
        return (
            f"rc={self.rc} out={self.out[:240]!r} err={self.err[:240]!r}"
        )


SCRUB_ENV_PREFIXES = (
    "VOICEGO_",
    "XDG_",
)
SCRUB_ENV_EXACT = (
    "HOME",
    "TMPDIR",
    "TMP",
    "TEMP",
    "EDITOR",
    "VISUAL",
    "PAGER",
    "NO_COLOR",
    "LD_PRELOAD",
    "LD_LIBRARY_PATH",
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "ALL_PROXY",
    "NO_PROXY",
    "http_proxy",
    "https_proxy",
    "all_proxy",
    "no_proxy",
)


def base_environment() -> dict[str, str]:
    env = {"PATH": os.environ.get("PATH", "/usr/bin:/bin")}
    env["LANG"] = "C.UTF-8"
    env["LC_ALL"] = "C.UTF-8"
    env["TZ"] = "UTC"
    env["TERM"] = "xterm-256color"
    return env


class Env:
    """One isolated XDG/HOME/config fixture root."""

    def __init__(self, run_dir: RunDir, name: str = "case"):
        self.run_dir = run_dir
        self.root = run_dir.new_dir(name)
        self.home = self._dir("home")
        self.config_home = self._dir("config")
        self.data_home = self._dir("data")
        self.state_home = self._dir("state")
        self.cache_home = self._dir("cache")
        self.rt = self._dir("rt")
        self.tmp = self._dir("tmp")
        self.work = self._dir("work")
        self.libexec = self._dir("libexec")
        self.daemon_dir = self._dir("daemon")
        self.cfg_dir = self.config_home / "voicego"
        self.engines_dir = self.cfg_dir / "engines"
        self.engines_d = self.cfg_dir / "engines.d"
        self.cfg_dir.mkdir(mode=0o700)
        self.engines_dir.mkdir(mode=0o700)
        self.engines_d.mkdir(mode=0o700)
        (self.rt / "voicego").mkdir(mode=0o700)
        self.root_config = self.cfg_dir / "voicego.toml"
        self.socket_path = self.rt / "voicego" / "voicego.sock"
        env = base_environment()
        env.update(
            {
                "HOME": str(self.home),
                "TMPDIR": str(self.tmp),
                "TMP": str(self.tmp),
                "TEMP": str(self.tmp),
                "XDG_CONFIG_HOME": str(self.config_home),
                "XDG_DATA_HOME": str(self.data_home),
                "XDG_STATE_HOME": str(self.state_home),
                "XDG_CACHE_HOME": str(self.cache_home),
                "XDG_RUNTIME_DIR": str(self.rt),
            }
        )
        self.env = env

    def _dir(self, name: str) -> Path:
        p = self.root / name
        p.mkdir(mode=0o700)
        os.chmod(p, 0o700)
        return p

    # -- common paths ------------------------------------------------------
    @property
    def plugins_root(self) -> Path:
        return self.data_home / "voicego" / "plugins"

    @property
    def downloads_dir(self) -> Path:
        return self.cache_home / "voicego" / "downloads"

    @property
    def catalog_cache_dir(self) -> Path:
        return self.cache_home / "voicego" / "catalog"

    @property
    def ledger_dir(self) -> Path:
        return self.state_home / "voicego" / "plugins"

    def ledger_path(self, engine: str) -> Path:
        return self.ledger_dir / f"{engine}.json"

    def dropin_path(self, engine: str) -> Path:
        return self.engines_d / f"{engine}.toml"

    def engine_config_path(self, engine: str) -> Path:
        return self.engines_dir / f"{engine}.toml"

    def runtime_file(self) -> Path:
        return self.rt / "voicego" / "runtime.json"

    # -- standard root config (matches internal/ctl test fixture) ----------
    write_standard_config = True  # see write_standard_config() below

    def write_standard_config(
        self,
        *,
        defaults_engine: str = "alpha",
        with_alpha_entry: bool = True,
        extra: str = "",
        log_file: Path | None = None,
    ) -> Path:
        out_path = self.cfg_dir / "output-null.toml"
        write_file(
            out_path,
            '# output endpoint\nname = "null"\nendpoint = "null"\n',
            0o600,
        )
        alpha_path = self.engines_dir / "alpha.toml"
        if not alpha_path.exists():
            write_file(alpha_path, 'voice = "en"\n', 0o600)
        lines = [
            "# voicego e2e test config",
            "[transports.unix]",
            "enabled = true",
            f"path = {json.dumps(str(self.socket_path))}",
            "",
            "[server]",
            "# keep this comment",
            'log_level = "info"',
        ]
        if log_file is not None:
            lines.append(f"log_file = {json.dumps(str(log_file))}")
        lines += [
            "",
            "[engines]",
            f"plugin_dir = {json.dumps(str(self.libexec))}",
            "",
            "[defaults]",
            f"engine = {json.dumps(defaults_engine)}",
            'output_module = "null"',
            "",
            "[[include.output]]",
            f"path = {json.dumps(str(out_path))}",
        ]
        if with_alpha_entry:
            lines += [
                "",
                "[[engines.engine]]",
                'name = "alpha"',
                "enabled = true",
                f"config = {json.dumps(str(alpha_path))}",
            ]
        if extra:
            lines += ["", extra]
        write_file(self.root_config, "\n".join(lines) + "\n", 0o600)
        return self.root_config

    # -- running commands --------------------------------------------------
    def run(
        self,
        argv: list[str],
        *,
        input_text: str | None = None,
        timeout: float = 90.0,
        env_extra: dict[str, str] | None = None,
        cwd: Path | None = None,
    ) -> RunResult:
        env = dict(self.env)
        env["PYTHONDONTWRITEBYTECODE"] = "1"
        if env_extra:
            env.update(env_extra)
        stdin: Any = subprocess.DEVNULL
        if input_text is not None:
            stdin = subprocess.PIPE
        proc = subprocess.run(  # noqa: S603 - fixed test binary path
            [str(a) for a in argv],
            input=input_text,
            stdin=stdin if input_text is None else None,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            encoding="utf-8",
            errors="replace",
            env=env,
            cwd=str(cwd or self.work),
            timeout=timeout,
            start_new_session=True,
        )
        return RunResult([str(a) for a in argv], proc.returncode, proc.stdout, proc.stderr)

    def vg(self, *args: str | Path, **kwargs: Any) -> RunResult:
        return self.run([VOICE_BIN, *args], **kwargs)

    def vg_bin(self, binary: Path, *args: str | Path, **kwargs: Any) -> RunResult:
        return self.run([binary, *args], **kwargs)

    def cleanup(self) -> None:
        shutil.rmtree(self.root, ignore_errors=True)


def write_file(path: Path, data: str | bytes, mode: int = 0o600) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    raw = data.encode() if isinstance(data, str) else data
    # O_NOFOLLOW avoids writing through a planted symlink.
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, mode)
    try:
        os.write(fd, raw)
    finally:
        os.close(fd)
    os.chmod(path, mode)


def read_file(path: Path) -> bytes:
    return path.read_bytes()


# ---------------------------------------------------------------------------
# Cryptographic fixtures (ed25519, domain-separated signatures)
# ---------------------------------------------------------------------------


@dataclass
class Key:
    key_id: str
    private: Ed25519PrivateKey
    public_b64: str

    @property
    def public_raw(self) -> bytes:
        return self.private.public_key().public_bytes(
            serialization.Encoding.Raw, serialization.PublicFormat.Raw
        )


def json_canonical(obj: Any) -> bytes:
    # Go json.MarshalIndent(obj, "", "  ") + "\n" with ASCII-only fixture text.
    return (json.dumps(obj, indent=2, ensure_ascii=True) + "\n").encode()


def make_key(key_id: str) -> Key:
    # Deterministic test-only key material so fixture generation is reproducible.
    seed = hashlib.sha256(b"voicego-w8b-test-key:" + key_id.encode()).digest()
    priv = Ed25519PrivateKey.from_private_bytes(seed)
    pub = priv.public_key().public_bytes(
        serialization.Encoding.Raw, serialization.PublicFormat.Raw
    )
    return Key(key_id=key_id, private=priv, public_b64=base64.b64encode(pub).decode())


def sign_bytes(domain: bytes, data: bytes, key: Key, key_id: str | None = None) -> bytes:
    sig = key.private.sign(domain + data)
    env = {
        "key_id": key.key_id if key_id is None else key_id,
        "sig": base64.b64encode(sig).decode(),
    }
    return json_canonical(env)


def sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


# ---------------------------------------------------------------------------
# Tar.gz bundle construction
# ---------------------------------------------------------------------------


@dataclass
class TarEntry:
    name: str
    data: bytes = b""
    mode: int = 0o644
    typeflag: bytes = tarfile.REGTYPE
    linkname: str = ""


def build_tar_gz(entries: Iterable[TarEntry], out_path: Path | None = None) -> bytes:
    entries = list(entries)
    used = 0
    for ent in entries:
        if len(ent.name) > 100 or len(ent.linkname) > 100:
            raise AssertionError("fixture tar member names must be <= 100 bytes")
        used += 512
        if ent.typeflag == tarfile.REGTYPE:
            used += (len(ent.data) + 511) // 512 * 512
    tar_buf = io.BytesIO()
    with tarfile.open(fileobj=tar_buf, mode="w", format=tarfile.GNU_FORMAT) as tf:
        for ent in entries:
            info = tarfile.TarInfo(name=ent.name)
            info.mtime = TAR_MTIME
            info.mode = ent.mode
            info.uid = 0
            info.gid = 0
            info.uname = ""
            info.gname = ""
            info.type = ent.typeflag
            if ent.typeflag == tarfile.REGTYPE:
                info.size = len(ent.data)
                tf.addfile(info, io.BytesIO(ent.data))
            else:
                if ent.typeflag in (tarfile.SYMTYPE, tarfile.LNKTYPE):
                    info.linkname = ent.linkname
                info.size = 0
                tf.addfile(info)
    tar_raw = tar_buf.getvalue()
    # Python pads archives to 10240-byte records; Go's archive reader requires
    # exactly two trailing zero blocks (1024 bytes) after the last entry.
    tar_raw = tar_raw[: used + 1024]
    buf = io.BytesIO()
    with gzip.GzipFile(
        filename="", mode="wb", fileobj=buf, mtime=0, compresslevel=1
    ) as gz:
        gz.write(tar_raw)
    raw = buf.getvalue()
    if out_path is not None:
        out_path.parent.mkdir(parents=True, exist_ok=True)
        os.chmod(out_path.parent, 0o700)
        write_file(out_path, raw, 0o644)
    return raw


def read_tar_gz(path: Path) -> list[TarEntry]:
    entries: list[TarEntry] = []
    with tarfile.open(path, mode="r:gz") as tf:
        for member in tf.getmembers():
            data = b""
            if member.isfile():
                f = tf.extractfile(member)
                if f is not None:
                    data = f.read()
            entries.append(
                TarEntry(
                    name=member.name,
                    data=data,
                    mode=member.mode & 0o7777,
                    typeflag=member.type.encode() if isinstance(member.type, str) else member.type,
                    linkname=member.linkname,
                )
            )
    return entries


@dataclass
class Bundle:
    path: Path
    manifest: dict[str, Any]
    manifest_bytes: bytes
    sig_bytes: bytes | None
    sha256: str
    size: int


class Fixtures:
    """Builds keys, trust files, signed bundles and catalogs."""

    def __init__(self, work: Path, *, fake_binary: Path | None = None):
        self.work = work
        self.keys_dir = work / "keys"
        self.bundles_dir = work / "bundles"
        self.catalogs_dir = work / "catalogs"
        for d in (self.keys_dir, self.bundles_dir, self.catalogs_dir):
            d.mkdir(mode=0o700, parents=True, exist_ok=True)
            os.chmod(d, 0o700)
        self._n = 0
        self.fake_bin = fake_binary or FAKE_ENGINE_BIN
        if not self.fake_bin.is_file():
            raise SystemExit(f"missing fake engine binary: {self.fake_bin}")
        self._fake_bytes: bytes | None = None
        self.main = make_key("w8b-main")
        self.other = make_key("w8b-other")
        self.trust_main = self.write_trust("trust-main.json", self.main)
        self.trust_other = self.write_trust("trust-other.json", self.other)

    @property
    def fake_bytes(self) -> bytes:
        if self._fake_bytes is None:
            self._fake_bytes = self.fake_bin.read_bytes()
        return self._fake_bytes

    def _next_id(self) -> int:
        self._n += 1
        return self._n

    def write_trust(self, filename: str, key: Key, *, key_id: str | None = None) -> Path:
        data = {
            "key_id": key.key_id if key_id is None else key_id,
            "public_key": key.public_b64,
        }
        p = self.keys_dir / filename
        write_file(p, json_canonical(data), 0o600)
        return p

    def small_binary(self, engine: str, version: str) -> bytes:
        return f"#!/bin/sh\n# fixture {engine} {version}\nexit 0\n".encode()

    def build_bundle(
        self,
        engine: str,
        version: str,
        *,
        binary: bytes | None = None,
        binary_name: str | None = None,
        template: str | None = 'voice = "en"\n',
        template_name: str | None = None,
        license_text: str | None = None,
        extras: dict[str, tuple[bytes, int]] | None = None,
        runtime: dict[str, Any] | None = None,
        voices: dict[str, Any] | None = None,
        manifest_mutator: Callable[[dict[str, Any]], None] | None = None,
        raw_manifest: dict[str, Any] | None = None,
        manifest_bytes_override: bytes | None = None,
        sign_key: Key | None = None,
        sign_key_id: str | None = None,
        signed: bool = True,
        drop_sig: bool = False,
        entries_override: list[TarEntry] | None = None,
        replace_entries: dict[str, bytes] | None = None,
        append_entries: list[TarEntry] | None = None,
        omit_manifest_entry: bool = False,
        display_name: str | None = None,
        description: str | None = None,
        load: str = "eager",
        min_voicego: str = "2.7.0",
        engine_protocol: dict[str, int] | None = None,
        filename: str | None = None,
        path: Path | None = None,
    ) -> Bundle:
        bin_bytes = binary if binary is not None else self.fake_bytes
        bin_rel = binary_name or f"voicego-engine-{engine}"
        tpl_rel = template_name or f"{engine}.toml"
        lic_rel = f"{engine}-LICENSE.txt"
        lic_bytes = (
            license_text.encode()
            if license_text is not None
            else f"MIT License\n\nFixture license for {engine}.\n".encode()
        )
        contents: dict[str, tuple[bytes, int]] = {}
        contents[bin_rel] = (bin_bytes, 0o755)
        contents[lic_rel] = (lic_bytes, 0o644)
        if template is not None:
            contents[tpl_rel] = (template.encode(), 0o644)
        if extras:
            for rel, (data, mode) in extras.items():
                contents[rel] = (data, mode)

        if raw_manifest is not None:
            manifest = json.loads(json.dumps(raw_manifest))
        else:
            files: dict[str, dict[str, Any]] = {}
            for rel, (data, mode) in contents.items():
                files[rel] = {
                    "sha256": sha256_hex(data),
                    "size": len(data),
                    "mode": f"{mode:04o}",
                }
            manifest = {
                "schema_version": 1,
                "engine": engine,
                "plugin_version": version,
                "display_name": display_name or f"Test {engine}",
                "description": description or f"Fixture plugin {engine}",
                "publisher": "W8b Test Publisher",
                "source": {
                    "url": f"https://example.test/plugins/{engine}",
                    "revision": "w8b",
                },
                "tags": ["test"],
                "engine_defaults": {"load": load},
                "compatibility": {
                    "engine_protocol": engine_protocol
                    or {"major": 1, "min_minor": 0},
                    "min_voicego": min_voicego,
                },
                "voices": voices
                or {
                    "mode": "enumerated",
                    "items": [{"name": "en", "language": "en"}],
                },
                "files": files,
            }
            if template is not None:
                manifest["engine_defaults"]["config_template"] = tpl_rel
            if runtime is not None:
                manifest["runtime"] = runtime
            if manifest_mutator is not None:
                manifest_mutator(manifest)

        if manifest_bytes_override is not None:
            manifest_bytes = manifest_bytes_override
        else:
            manifest_bytes = json_canonical(manifest)

        sig_bytes: bytes | None = None
        if signed and not drop_sig:
            sig_bytes = sign_bytes(
                MANIFEST_SIG_DOMAIN,
                manifest_bytes,
                sign_key or self.main,
                sign_key_id,
            )

        if entries_override is not None:
            entries = list(entries_override)
        else:
            entries = []
            if not omit_manifest_entry:
                entries.append(TarEntry("plugin.json", manifest_bytes, 0o644))
            if sig_bytes is not None:
                entries.append(TarEntry("plugin.json.sig", sig_bytes, 0o644))
            for rel in sorted(contents):
                data, mode = contents[rel]
                if replace_entries and rel in replace_entries:
                    data = replace_entries[rel]
                entries.append(TarEntry(rel, data, mode))
            if append_entries:
                entries.extend(append_entries)

        if path is None:
            n = self._next_id()
            fname = filename or f"{engine}-{version}-{n}.tar.gz"
            path = self.bundles_dir / fname
        raw = build_tar_gz(entries, path)
        return Bundle(
            path=path,
            manifest=manifest,
            manifest_bytes=manifest_bytes,
            sig_bytes=sig_bytes,
            sha256=sha256_hex(raw),
            size=len(raw),
        )

    def rewrite_bundle_member(
        self, src: Path, member: str, new_data: bytes, *, filename: str | None = None
    ) -> Path:
        entries = read_tar_gz(src)
        replaced = False
        out: list[TarEntry] = []
        for ent in entries:
            if ent.name == member:
                ent = TarEntry(ent.name, new_data, ent.mode, ent.typeflag, ent.linkname)
                replaced = True
            out.append(ent)
        if not replaced:
            raise AssertionError(f"bundle {src} has no member {member!r}")
        n = self._next_id()
        dst = self.bundles_dir / (filename or f"rewritten-{n}.tar.gz")
        build_tar_gz(out, dst)
        return dst

    # -- catalog helpers ---------------------------------------------------
    def asset_for(
        self,
        bundle: Bundle,
        *,
        url: str | None = None,
        variant: str = "bundled",
        os_name: str = GOOS,
        arch: str = GOARCH,
        sha256: str | None = None,
        size: int | None = None,
    ) -> dict[str, Any]:
        return {
            "variant": variant,
            "os": os_name,
            "arch": arch,
            "url": url or ("file://" + str(bundle.path)),
            "sha256": sha256 or bundle.sha256,
            "size": bundle.size if size is None else size,
            "format": "tar.gz",
        }

    def catalog(
        self,
        plugins: dict[str, dict[str, Any]],
        *,
        schema_version: int = 1,
        generated_at: str = "2026-12-22T10:00:00Z",
        mutator: Callable[[dict[str, Any]], None] | None = None,
    ) -> dict[str, Any]:
        cat: dict[str, Any] = {
            "schema_version": schema_version,
            "generated_at": generated_at,
            "plugins": plugins,
        }
        if mutator is not None:
            mutator(cat)
        return cat

    def plugin_entry(
        self,
        engine: str,
        versions: dict[str, Bundle | dict[str, Any]],
        *,
        key: str | None = None,
        display_name: str | None = None,
        description: str | None = None,
        publisher_key: str | None = "default",
        source_repo: str = "https://example.test/repo",
        extra: dict[str, Any] | None = None,
    ) -> tuple[str, dict[str, Any]]:
        key = key or engine
        out_versions: dict[str, Any] = {}
        for ver, val in versions.items():
            if isinstance(val, Bundle):
                out_versions[ver] = {
                    "plugin_version": ver,
                    "engine_protocol": {"major": 1, "min_minor": 0},
                    "min_voicego": "2.7.0",
                    "assets": [self.asset_for(val)],
                }
            else:
                out_versions[ver] = val
        entry: dict[str, Any] = {
            "engine": engine,
            "display_name": display_name or f"Catalog {key}",
            "description": description or f"Catalog fixture {key}",
            "publisher_key": (
                self.main.public_b64
                if publisher_key == "default"
                else publisher_key
            ),
            "source_repo": source_repo,
            "versions": out_versions,
        }
        if extra:
            entry.update(extra)
        return key, entry

    def write_catalog(
        self,
        plugins: dict[str, dict[str, Any]],
        *,
        sign_key: Key | None = None,
        sign_key_id: str | None = None,
        schema_version: int = 1,
        mutator: Callable[[dict[str, Any]], None] | None = None,
        raw_bytes: bytes | None = None,
        signature_bytes: bytes | None = None,
        dir_name: str | None = None,
    ) -> "CatalogFiles":
        if dir_name is None:
            dir_name = f"cat-{self._next_id():03d}"
        cdir = self.catalogs_dir / dir_name
        cdir.mkdir(mode=0o700, parents=True, exist_ok=True)
        os.chmod(cdir, 0o700)
        data = raw_bytes
        if data is None:
            cat = self.catalog(plugins, schema_version=schema_version, mutator=mutator)
            data = json_canonical(cat)
        index_path = cdir / "plugin-index.json"
        write_file(index_path, data, 0o644)
        sig_path = cdir / "plugin-index.json.sig"
        sig_data = signature_bytes
        if sig_data is None and sign_key is not None:
            sig_data = sign_bytes(INDEX_SIG_DOMAIN, data, sign_key, sign_key_id)
        if sig_data is not None:
            write_file(sig_path, sig_data, 0o644)
        return CatalogFiles(dir=cdir, index=index_path, sig=sig_path if sig_data is not None else None)

    def simple_catalog(
        self,
        engine: str,
        versions: dict[str, Bundle],
        *,
        sign_key: Key | None = None,
        sign_key_id: str | None = None,
        publisher_key: str | None = "default",
        **kwargs: Any,
    ) -> "CatalogFiles":
        key, entry = self.plugin_entry(
            engine, versions, publisher_key=publisher_key
        )
        return self.write_catalog({key: entry}, sign_key=sign_key, sign_key_id=sign_key_id, **kwargs)


@dataclass
class CatalogFiles:
    dir: Path
    index: Path
    sig: Path | None

    @property
    def index_str(self) -> str:
        return str(self.index)


# ---------------------------------------------------------------------------
# Local loopback HTTP server (no external network)
# ---------------------------------------------------------------------------


class LocalHTTPServer:
    def __init__(self, root: Path):
        self.root = root
        self.requests: list[tuple[str, str]] = []
        self.routes: dict[str, tuple[int, bytes, str]] = {}
        self._httpd: http.server.ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    def start(self) -> "LocalHTTPServer":
        outer = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt: str, *args: Any) -> None:  # noqa: D401
                return

            def _serve(self, head_only: bool = False) -> None:
                path = self.path.split("?", 1)[0]
                outer.requests.append((self.command, path))
                if path in outer.routes:
                    status, body, ctype = outer.routes[path]
                else:
                    rel = path.lstrip("/")
                    target = (outer.root / rel).resolve()
                    try:
                        target.relative_to(outer.root.resolve())
                    except ValueError:
                        status, body, ctype = 404, b"not found\n", "text/plain"
                    else:
                        if target.is_file():
                            status, body, ctype = 200, target.read_bytes(), "application/octet-stream"
                        else:
                            status, body, ctype = 404, b"not found\n", "text/plain"
                self.send_response(status)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                if not head_only:
                    self.wfile.write(body)

            def do_GET(self) -> None:  # noqa: N802
                self._serve(False)

            def do_HEAD(self) -> None:  # noqa: N802
                self._serve(True)

        self._httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._httpd.daemon_threads = True
        port = self._httpd.server_address[1]
        self.base_url = f"http://127.0.0.1:{port}"
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()
        return self

    def url(self, rel: str) -> str:
        return self.base_url + "/" + rel.lstrip("/")

    def publish_catalog(self, rel_dir: str, cat: CatalogFiles) -> str:
        """Make an existing catalog dir available under /<rel_dir>/."""
        subdir = (self.root / rel_dir).resolve()
        try:
            subdir.relative_to(self.root.resolve())
        except ValueError as exc:
            raise AssertionError("catalog dir must be under server root") from exc
        subdir.mkdir(parents=True, exist_ok=True)
        for p in (cat.index, cat.sig):
            if p is not None and p.exists():
                write_file(subdir / p.name, p.read_bytes(), 0o644)
        return self.url(rel_dir + "/plugin-index.json")

    def stop(self) -> None:
        if self._httpd is not None:
            self._httpd.shutdown()
            self._httpd.server_close()
            self._httpd = None
        if self._thread is not None:
            self._thread.join(timeout=5)
            self._thread = None

    def __enter__(self) -> "LocalHTTPServer":
        return self.start()

    def __exit__(self, *exc: object) -> None:
        self.stop()


# ---------------------------------------------------------------------------
# Read-only SSIP client
# ---------------------------------------------------------------------------


class SSIPError(Exception):
    pass


class SSIPClient:
    """Minimal read-only SSIP client; never issues SET/SPEAK/OUTPUT_MODULE."""

    ALLOWED = {
        "HELLO",
        "QUIT",
        "BYE",
        "GET",
        "X-CAPABILITIES",
        "X-ENGINES",
        "X-LANGUAGES",
        "X-VOICES",
        "LIST",
    }

    def __init__(self, socket_path: Path | str, timeout: float = 5.0):
        self.socket_path = str(socket_path)
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(timeout)
        self.sock.connect(self.socket_path)
        self.f = self.sock.makefile("rwb")

    def close(self) -> None:
        try:
            self.f.close()
        finally:
            self.sock.close()

    def __enter__(self) -> "SSIPClient":
        return self

    def __exit__(self, *exc: object) -> None:
        try:
            self.cmd("QUIT")
        except Exception:  # noqa: BLE001
            pass
        self.close()

    def cmd(self, line: str) -> tuple[int, list[str], str]:
        verb = line.split(" ", 1)[0]
        if verb not in self.ALLOWED:
            raise SSIPError(f"refusing non-allowlisted SSIP verb {verb!r}")
        self.f.write((line + "\n").encode())
        self.f.flush()
        continuations: list[str] = []
        while True:
            raw = self.f.readline()
            if not raw:
                raise SSIPError(f"connection closed while reading reply to {line!r}")
            text = raw.decode("utf-8", "replace").rstrip("\r\n")
            if len(text) < 4 or not text[:3].isdigit() or text[3] not in " -":
                raise SSIPError(f"malformed reply line {text!r}")
            code = int(text[:3])
            sep = text[3]
            body = text[4:]
            if sep == "-":
                continuations.append(body)
                continue
            return code, continuations, body

    def ok(self, line: str) -> list[str]:
        code, cont, final = self.cmd(line)
        if code < 200 or code >= 300:
            raise AssertionError(f"SSIP {line!r} failed: {code} {final} (cont={cont})")
        return cont

    def hello(self) -> str:
        code, cont, final = self.cmd("HELLO")
        if code != 200:
            raise AssertionError(f"HELLO failed: {code} {final}")
        return final

    def get(self, name: str) -> str:
        code, cont, final = self.cmd("GET " + name)
        # voicego replies 251-<value> ... 251 OK GET RETURNED (WIRE_DIVERGENCES).
        if code not in (200, 251) and final != "OK GET RETURNED":
            raise AssertionError(f"GET {name} failed: {code} {final}")
        if final and final != "OK GET RETURNED":
            return final
        return cont[0] if cont else ""

    def capabilities(self) -> list[str]:
        return self.ok("X-CAPABILITIES")

    def engines(self) -> list[str]:
        return self.ok("X-ENGINES")

    def output_modules(self) -> list[str]:
        return self.ok("LIST OUTPUT_MODULES")

    def x_languages(self, engine: str | None = None) -> list[str]:
        return self.ok("X-LANGUAGES" + (f" {engine}" if engine else ""))

    def x_voices(self, engine: str | None = None) -> list[str]:
        return self.ok("X-VOICES" + (f" {engine}" if engine else ""))

    def list_synthesis_voices(self, *args: str) -> list[str]:
        suffix = (" " + " ".join(args)) if args else ""
        return self.ok("LIST SYNTHESIS_VOICES" + suffix)

    def list_languages(self) -> list[str]:
        return self.ok("LIST LANGUAGES")

    def list_voices_legacy(self) -> list[str]:
        return self.ok("LIST VOICES")

    def engine_names(self) -> list[str]:
        names = []
        for line in self.engines():
            parts = line.split()
            if parts:
                names.append(parts[0])
        return names


# ---------------------------------------------------------------------------
# PTY driver for the interactive ctl console
# ---------------------------------------------------------------------------


class PtySession:
    """Runs a command with stdin/stdout on a PTY and stderr on a pipe."""

    def __init__(self, env: Env, argv: list[str], *, timeout: float = 20.0):
        self.timeout = timeout
        self.master, slave = pty.openpty()
        # Resize to a sane 24x100 terminal.
        try:
            import fcntl
            import struct
            import termios

            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack("HHHH", 24, 100, 0, 0))
        except Exception:  # noqa: BLE001
            pass
        self.er, self.ew = os.pipe()
        full_env = dict(env.env)
        full_env["PYTHONDONTWRITEBYTECODE"] = "1"
        self.proc = subprocess.Popen(
            [str(a) for a in argv],
            stdin=slave,
            stdout=slave,
            stderr=self.ew,
            env=full_env,
            cwd=str(env.work),
            close_fds=True,
            start_new_session=True,
        )
        os.close(slave)
        os.close(self.ew)
        os.set_blocking(self.master, False)
        os.set_blocking(self.er, False)
        self.out = b""
        self.err = b""
        self._closed = False

    def _pump(self, wait: float = 0.2) -> None:
        fds = [self.master, self.er]
        r, _, _ = select.select(fds, [], [], wait)
        for fd in r:
            try:
                data = os.read(fd, 65536)
            except OSError:
                continue
            if not data:
                continue
            if fd == self.master:
                self.out += data
            else:
                self.err += data

    def read_until(
        self, needles: str | Iterable[str], *, timeout: float | None = None
    ) -> str:
        if isinstance(needles, str):
            needles = [needles]
        needles = list(needles)
        deadline = time.monotonic() + (timeout if timeout is not None else self.timeout)
        while time.monotonic() < deadline:
            self._pump(0.1)
            text = self.out_text
            for n in needles:
                if n in text:
                    return text
            if self.proc.poll() is not None:
                self._drain()
                return self.out_text
        raise AssertionError(
            f"timeout waiting for {needles!r}; stdout={self.out_text[-500:]!r} "
            f"stderr={self.err_text[-300:]!r}"
        )

    def read_until_anywhere(
        self, needles: str | Iterable[str], *, timeout: float | None = None
    ) -> str:
        """Like read_until but text may appear on stderr (e.g. --json prompt)."""
        if isinstance(needles, str):
            needles = [needles]
        needles = list(needles)
        deadline = time.monotonic() + (timeout if timeout is not None else self.timeout)
        while time.monotonic() < deadline:
            self._pump(0.1)
            both = self.out_text + "\n" + self.err_text
            for n in needles:
                if n in both:
                    return both
            if self.proc.poll() is not None:
                self._drain()
                return self.out_text + "\n" + self.err_text
        raise AssertionError(
            f"timeout waiting for {needles!r}; stdout={self.out_text[-500:]!r} "
            f"stderr={self.err_text[-300:]!r}"
        )

    def _drain(self) -> None:
        for _ in range(20):
            self._pump(0.05)

    def send_line(self, line: str) -> None:
        os.write(self.master, (line + "\n").encode())

    def send_eof(self) -> None:
        os.write(self.master, b"\x04")

    @property
    def out_text(self) -> str:
        return self.out.decode("utf-8", "replace")

    @property
    def err_text(self) -> str:
        return self.err.decode("utf-8", "replace")

    def wait(self, timeout: float | None = None) -> int:
        deadline = time.monotonic() + (timeout if timeout is not None else self.timeout)
        while time.monotonic() < deadline:
            self._pump(0.1)
            if self.proc.poll() is not None:
                self._drain()
                return self.proc.returncode
        raise AssertionError(
            f"process did not exit; stdout={self.out_text[-400:]!r} "
            f"stderr={self.err_text[-300:]!r}"
        )

    def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        if self.proc.poll() is None:
            try:
                os.killpg(self.proc.pid, signal.SIGKILL)
            except OSError:
                try:
                    self.proc.kill()
                except OSError:
                    pass
            try:
                self.proc.wait(timeout=3)
            except Exception:  # noqa: BLE001
                pass
        for fd in (self.master, self.er):
            try:
                os.close(fd)
            except OSError:
                pass

    def __enter__(self) -> "PtySession":
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()


# ---------------------------------------------------------------------------
# Isolated test daemon management
# ---------------------------------------------------------------------------


def _read_exe(pid: int) -> str:
    try:
        exe = os.readlink(f"/proc/{pid}/exe")
    except OSError:
        return ""
    if exe.endswith(" (deleted)"):
        exe = exe[: -len(" (deleted)")]
    return exe


def processes_under(root: Path) -> list[tuple[int, str]]:
    """Return (pid, exe) for processes whose kernel image lives under root."""
    root_abs = str(root.resolve())
    out: list[tuple[int, str]] = []
    for entry in os.listdir("/proc"):
        if not entry.isdigit():
            continue
        pid = int(entry)
        if pid == os.getpid():
            continue
        exe = _read_exe(pid)
        if exe.startswith(root_abs + os.sep) or exe == root_abs:
            out.append((pid, exe))
    return out


class TestDaemon:
    """Starts voicegod through scripts/start_test_daemon.sh in its own group."""

    def __init__(
        self,
        env: Env,
        *,
        engine: str,
        config_path: Path | None = None,
        procname: str | None = None,
    ):
        self.env = env
        self.engine = engine
        self.config_path = config_path or env.root_config
        self.procname = procname or f"vgt-w8b-{os.getpid()}"
        self.install_bin = env.daemon_dir / "voicegod"
        self.socket = env.socket_path
        self.pidfile = Path(str(self.socket) + ".pid")
        self.log_path = env.daemon_dir / "voicegod.log"
        self.launcher = env.daemon_dir / "launch.sh"
        self.pid: int | None = None
        self.start_output = ""

    def write_launcher(self) -> None:
        script = (
            "#!/bin/bash\n"
            f'exec {sh_quote(str(self.install_bin))} -config '
            f'{sh_quote(str(self.config_path))} '
            f'>>{sh_quote(str(self.log_path))} 2>&1\n'
        )
        write_file(self.launcher, script, 0o700)

    def start(self) -> "TestDaemon":
        self.write_launcher()
        env = dict(self.env.env)
        env["PYTHONDONTWRITEBYTECODE"] = "1"
        cmd = [
            str(REPO_ROOT / "scripts" / "start_test_daemon.sh"),
            "--procname",
            self.procname,
            "--socket",
            str(self.socket),
            "--src-bin",
            str(VOICEGOD_BIN),
            "--install-bin",
            str(self.install_bin),
            "--libexec",
            str(self.env.libexec),
            "--launcher",
            str(self.launcher),
            "--skip-plugin-copy",
            "--engines",
            self.engine,
        ]
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
            cwd=str(self.env.work),
            timeout=40,
        )
        self.start_output = proc.stdout + proc.stderr
        if proc.returncode != 0:
            log = ""
            if self.log_path.exists():
                log = self.log_path.read_text(encoding="utf-8", errors="replace")[-1000:]
            raise AssertionError(
                f"start_test_daemon failed rc={proc.returncode}: "
                f"{self.start_output[-1200:]} log={log[-600:]}"
            )
        if not self.pidfile.exists():
            raise AssertionError("start_test_daemon succeeded but no pidfile")
        self.pid = int(self.pidfile.read_text().strip())
        return self

    def alive(self) -> bool:
        return self.pid is not None and Path(f"/proc/{self.pid}").exists()

    def stop(self) -> None:
        pid = self.pid
        if pid is None and self.pidfile.exists():
            try:
                pid = int(self.pidfile.read_text().strip())
            except ValueError:
                pid = None
        if pid is not None and Path(f"/proc/{pid}").exists():
            exe = _read_exe(pid)
            expected = {str(self.install_bin), str(self.install_bin.resolve())}
            if exe in expected:
                try:
                    pgid = os.getpgid(pid)
                except OSError:
                    pgid = 0
                target = -pgid if pgid == pid else pid
                try:
                    os.kill(target, signal.SIGTERM)
                except OSError:
                    pass
                for _ in range(40):
                    if not Path(f"/proc/{pid}").exists():
                        break
                    time.sleep(0.05)
                if Path(f"/proc/{pid}").exists():
                    try:
                        os.kill(target, signal.SIGKILL)
                    except OSError:
                        pass
                    for _ in range(20):
                        if not Path(f"/proc/{pid}").exists():
                            break
                        time.sleep(0.05)
        # Wait briefly for plugin children to exit with the daemon's group.
        for _ in range(40):
            if not processes_under(self.env.root):
                break
            time.sleep(0.05)
        leftovers = processes_under(self.env.root)
        if leftovers:
            raise AssertionError(
                f"daemon processes still alive under {self.env.root}: {leftovers}"
            )
        # Remove recorded pidfile/socket inside our own env only.
        for p in (self.pidfile, self.socket):
            try:
                p.unlink()
            except OSError:
                pass
        self.pid = None

    def cleanup(self) -> None:
        try:
            self.stop()
        except Exception as exc:  # noqa: BLE001
            print(f"WARN daemon cleanup: {exc}", file=sys.stderr, flush=True)


def sh_quote(s: str) -> str:
    return "'" + s.replace("'", "'\"'\"'") + "'"


def wait_for(predicate: Callable[[], bool], timeout: float, interval: float = 0.1) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(interval)
    return predicate()


def pid_alive(pid: int) -> bool:
    return Path(f"/proc/{pid}").exists()


def common_setup(suite: str) -> tuple[Reporter, RunDir, Fixtures]:
    if not VOICE_BIN.is_file():
        raise SystemExit(
            f"missing CLI binary {VOICE_BIN}; run tests/e2e/run_all.sh to build"
        )
    rep = Reporter(suite)
    run_dir = RunDir()
    fx = Fixtures(run_dir.path / "fixtures")
    return rep, run_dir, fx


def emit_summary(rep: Reporter) -> None:
    sys.exit(rep.summary())
