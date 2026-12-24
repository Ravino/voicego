#!/usr/bin/env python3
"""Build, test and verify the optional Linux Newfon engine bundle.

The builder verifies that the pinned Newfon checkout (and all pinned
submodules) are clean and at the exact expected revisions, stages only the
tracked git trees (never untracked or modified files), applies the repository's
Rulex patches to the staged copy, builds the native core, Rulex/LMDB shared
library, lexholder and Rulex database, runs native Go tests, and atomically
publishes a standalone bundle with a deterministic manifest.
"""

from __future__ import annotations

import argparse
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Iterable, Mapping, Sequence

_SCRIPTS_DIR = Path(__file__).resolve().parents[2] / "scripts"
if str(_SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(_SCRIPTS_DIR))

import native_bundle_common as native  # noqa: E402


# ---------------------------------------------------------------------------
# Pins (single source of truth for build.py and its tests)
# ---------------------------------------------------------------------------

NEWFON_URL = "https://github.com/nikkov199525/newfon.git"
NEWFON_REVISION = "d3e37c282ae8ce87e7008db9d74a4a252faa19a3"
CORE_URL = "https://github.com/nikkov199525/Newfon_core"
CORE_REVISION = "a1ea7e1d3347e08a8d75f485a7c9235ea3998241"
RULEX_URL = "https://github.com/poretsky/rulex"
RULEX_REVISION = "3569d696088082da15f4c184da03041f83733fbb"
LMDB_URL = "https://github.com/LMDB/lmdb"
LMDB_REVISION = "ba47717cc87753f86f24135c17bfaaa82d5daf53"


@dataclass(frozen=True)
class Pin:
    name: str
    path: str
    url: str
    revision: str
    slug: str


PINS = (
    Pin("newfon", "", NEWFON_URL, NEWFON_REVISION, "newfon"),
    Pin("Newfon_core", "Newfon_core", CORE_URL, CORE_REVISION, "Newfon_core"),
    Pin("external/rulex", "external/rulex", RULEX_URL, RULEX_REVISION, "rulex"),
    Pin("external/lmdb", "external/lmdb", LMDB_URL, LMDB_REVISION, "lmdb"),
)
TOP_PIN = PINS[0]
SUB_PINS = PINS[1:]

PACKAGE = "./cmd/voicego-engine-newfon"
PLUGIN_BIN = "voicego-engine-newfon"
RULEX_LIB = "librulexdb-newfon.so.2"
RULEX_LIB_DIR = "lib"
RULEX_LIB_REL = f"{RULEX_LIB_DIR}/{RULEX_LIB}"
LEXHOLDER_BIN = "lexholder-ru"
RULEX_DB = "rulex.db"
EXAMPLE_CONFIG = "newfon.example.toml"
MANIFEST_NAME = "manifest.json"
MANIFEST_SCHEMA_VERSION = 1
PLUGIN_VERSION_FALLBACK = "0.5.0"
LOCALE_NAME = "ru_RU.KOI8-R"
LOCALE_CHARSET_NAME = "ru_RU.koi8r"  # what upstream lexholder.c asks glibc for
EXPECTED_CHARMAP = "KOI8-R"

REPO_ROOT = Path(__file__).resolve().parents[2]
PATCH_DIR_REL = Path("cmd/voicego-engine-newfon/patches")
EXAMPLE_CONFIG_REL = Path("cmd/voicego-engine-newfon") / EXAMPLE_CONFIG
ENGINE_SOURCE_REL = Path("cmd/voicego-engine-newfon/engine.go")

CORE_SOURCES = (
    "female",
    "intonator",
    "male",
    "numerics",
    "sink",
    "soundproducer",
    "speechrate_control",
    "synth",
    "text2speech",
    "time_planner",
    "transcription",
    "utterance",
    "voices",
)
RULEX_DATA = (
    ("X", "explicit.dict"),
    ("M", "implicit.dict"),
    ("L", "lexicon.rules"),
    ("G", "general.rules"),
    ("P", "prefix.rules"),
    ("C", "correction.rules"),
)
LICENSE_FILES = (
    ("Newfon_core/LICENSE", "Newfon_core-LICENSE.txt"),
    ("external/rulex/LICENSE.LGPL-2", "Rulex-library-LICENSE.txt"),
    ("external/rulex/LICENSE.GPL-2", "Rulex-tools-LICENSE.txt"),
    ("external/lmdb/libraries/liblmdb/LICENSE", "LMDB-LICENSE.txt"),
)
REQUIRED_BUNDLE_FILES = (
    PLUGIN_BIN,
    RULEX_LIB_REL,
    EXAMPLE_CONFIG,
)

_ALLOWED_NEEDED_RE = re.compile(
    r"^(?:librulexdb-newfon\.so\.2|lib(?:c|m|pthread|dl|rt|resolv|gcc_s)\.so(?:\.[0-9]+)*)$"
)
# Linux dynamic loaders appear as DT_NEEDED on some architectures/toolchains
# (for example ld-linux-aarch64.so.1 in arm64 CI bundles). Accept the glibc,
# musl, and legacy arch loader names by pattern rather than an amd64-only list.
_LINUX_DYNAMIC_LOADER_RE = re.compile(
    r"^(?:ld64|ld(?:-(?:linux|musl)(?:-[a-z0-9_]+)*)?)\.so(?:\.[0-9]+)+$"
)
_FORBIDDEN_NEEDED_RE = re.compile(
    r"libespeak|libespeak-ng|librhvoice|sherpa|onnxruntime"
)
_PIN_REVISION_RE = re.compile(r"[0-9a-f]{40}")
_SHA256_RE = re.compile(r"[0-9a-f]{64}")


class BuildError(RuntimeError):
    """A deterministic, user-facing build error."""


def validate_pin_revision(revision: object, *, label: str) -> str:
    """Require a pinned revision to be a lowercase 40-hex git object id."""
    if not isinstance(revision, str) or not _PIN_REVISION_RE.fullmatch(revision):
        raise BuildError(
            f"invalid pinned revision for {label}: expected 40 lowercase hex digits, "
            f"got {revision!r}"
        )
    return revision


def pins_metadata() -> dict[str, dict[str, str]]:
    """Return the canonical manifest pins mapping derived from PINS."""
    return {
        pin.name: {
            "path": pin.path,
            "url": pin.url,
            "revision": pin.revision,
        }
        for pin in PINS
    }


# ---------------------------------------------------------------------------
# Small shell / file helpers
# ---------------------------------------------------------------------------


def _format_command(argv: Sequence[object]) -> str:
    return " ".join(shlex.quote(str(arg)) for arg in argv)


def _tail(text: str | bytes | None, limit: int = 1200) -> str:
    if text is None:
        return ""
    if isinstance(text, bytes):
        text = text.decode("utf-8", "replace")
    text = text.strip()
    if len(text) > limit:
        text = "...[truncated]\n" + text[-limit:]
    return text


def _execute(
    argv: Sequence[object],
    *,
    cwd: Path | str | None = None,
    env: Mapping[str, str] | None = None,
    capture: bool = False,
    input_text: str | None = None,
) -> subprocess.CompletedProcess:
    cmd = [str(arg) for arg in argv]
    try:
        if capture:
            return subprocess.run(
                cmd,
                cwd=str(cwd) if cwd is not None else None,
                env=dict(env) if env is not None else None,
                input=input_text,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                encoding="utf-8",
                errors="replace",
            )
        return subprocess.run(
            cmd,
            cwd=str(cwd) if cwd is not None else None,
            env=dict(env) if env is not None else None,
            input=input_text,
            text=True,
            encoding="utf-8",
            errors="replace",
        )
    except FileNotFoundError as exc:
        raise BuildError(f"required tool not found: {cmd[0]}") from exc
    except OSError as exc:
        raise BuildError(f"cannot execute {cmd[0]}: {exc}") from exc


def _run_capture_nocheck(
    argv: Sequence[object],
    *,
    cwd: Path | str | None = None,
    env: Mapping[str, str] | None = None,
    input_text: str | None = None,
) -> subprocess.CompletedProcess:
    return _execute(argv, cwd=cwd, env=env, capture=True, input_text=input_text)


def run_checked(
    argv: Sequence[object],
    *,
    cwd: Path | str | None = None,
    env: Mapping[str, str] | None = None,
    capture: bool = False,
    input_text: str | None = None,
    what: str | None = None,
) -> subprocess.CompletedProcess:
    proc = _execute(argv, cwd=cwd, env=env, capture=capture, input_text=input_text)
    if proc.returncode != 0:
        description = what or _format_command(argv)
        detail = ""
        if capture:
            detail = _tail((proc.stderr or "") + ("\n" + proc.stdout if proc.stdout else ""))
        message = f"{description} failed with exit code {proc.returncode}"
        if detail:
            message += f":\n{detail}"
        raise BuildError(message)
    return proc


def file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with Path(path).open("rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def require_tool(name: str, purpose: str) -> str:
    if not name:
        raise BuildError(f"required tool is not configured ({purpose})")
    found = shutil.which(name)
    if not found:
        raise BuildError(f"required tool not found on PATH: {name} ({purpose})")
    return found


def locale_probe_path() -> str | None:
    """Return the executable locale probe helper next to this script, if any.

    The helper queries glibc's charmap from an unconfined Python process;
    locale(1) is intentionally not used as a fallback because Ubuntu 26.04
    confines it with AppArmor, which makes LOCPATH trees unreadable.
    """
    probe = Path(__file__).resolve().parent / "locale_probe.py"
    if probe.is_file() and os.access(probe, os.X_OK):
        return str(probe)
    return None


def _tool_version(cmd: str, args: Sequence[str], env: Mapping[str, str] | None = None) -> str:
    proc = _run_capture_nocheck([cmd, *args], env=env)
    if proc.returncode != 0:
        return "unknown"
    for line in proc.stdout.splitlines():
        line = line.strip()
        if line:
            return line
    return "unknown"


@dataclass
class Toolchain:
    cc_cmd: str
    cc_path: str
    ar_cmd: str
    ar_path: str
    git_path: str
    go_path: str
    ldd_path: str
    readelf_path: str
    localedef_path: str | None
    locale_path: str | None
    versions: dict[str, str] = field(default_factory=dict)


_TOOL_PROBES = (
    ("cc", ("--version",)),
    ("ar", ("--version",)),
    ("go", ("version",)),
    ("git", ("--version",)),
    ("ldd", ("--version",)),
    ("readelf", ("--version",)),
    ("localedef", ("--version",)),
    ("locale", ("--version",)),
)


def check_toolchain(*, env: Mapping[str, str] | None = None) -> Toolchain:
    """Verify required tools exist early and collect their version lines."""
    cc_cmd = os.environ.get("CC") or "cc"
    cc_path = shutil.which(cc_cmd)
    if not cc_path:
        raise BuildError(
            f"C compiler not found: {cc_cmd!r} (install gcc/clang or set CC)"
        )
    ar_cmd = os.environ.get("AR") or "ar"
    ar_path = shutil.which(ar_cmd)
    if not ar_path:
        raise BuildError(
            f"archiver not found: {ar_cmd!r} (install binutils or set AR)"
        )
    git_path = require_tool("git", "source verification, archive staging and patch application")
    go_path = require_tool("go", "native plugin build and tests")
    ldd_path = require_tool("ldd", "bundle shared-library resolution check")
    readelf_path = require_tool("readelf", "bundle DT_NEEDED/RUNPATH check")
    localedef_path = shutil.which("localedef")
    locale_path = locale_probe_path()

    versions: dict[str, str] = {}
    probe_commands = {
        "cc": cc_cmd,
        "ar": ar_cmd,
        "go": go_path,
        "git": git_path,
        "ldd": ldd_path,
        "readelf": readelf_path,
        "localedef": localedef_path,
        "locale": locale_path,
    }
    for name, args in _TOOL_PROBES:
        cmd = probe_commands.get(name)
        if cmd:
            versions[name] = _tool_version(cmd, args, env=env)
        else:
            versions[name] = "unavailable"
    return Toolchain(
        cc_cmd=cc_cmd,
        cc_path=cc_path,
        ar_cmd=ar_cmd,
        ar_path=ar_path,
        git_path=git_path,
        go_path=go_path,
        ldd_path=ldd_path,
        readelf_path=readelf_path,
        localedef_path=localedef_path,
        locale_path=locale_path,
        versions=versions,
    )


# ---------------------------------------------------------------------------
# Git pins, clean-worktree verification and archive staging
# ---------------------------------------------------------------------------


def _repo_root_check(path: Path) -> Path:
    path = Path(path)
    if not path.exists():
        raise BuildError(f"Newfon source checkout does not exist: {path}")
    if not path.is_dir():
        raise BuildError(f"Newfon source checkout is not a directory: {path}")
    proc = _run_capture_nocheck(["git", "-C", str(path), "rev-parse", "--show-toplevel"])
    if proc.returncode != 0:
        detail = _tail(proc.stderr or proc.stdout)
        message = f"not a git checkout: {path}"
        if detail:
            message += f" ({detail})"
        raise BuildError(message)
    top = Path(proc.stdout.strip()).resolve()
    if top != path.resolve():
        raise BuildError(
            f"{path} is not a git checkout root (repository root is {top}); "
            "initialize submodules or pass the pinned top-level Newfon checkout"
        )
    return top


def get_worktree_status(path: Path) -> str:
    path = Path(path)
    proc = _run_capture_nocheck(
        [
            "git",
            "-C",
            str(path),
            "status",
            "--porcelain",
            "--untracked-files=all",
            "--ignore-submodules=none",
        ]
    )
    if proc.returncode != 0:
        detail = _tail(proc.stderr or proc.stdout)
        raise BuildError(f"cannot inspect git status for {path}: {detail}")
    return proc.stdout


def check_clean_worktree(path: Path, label: str | None = None) -> None:
    path = Path(path)
    status = get_worktree_status(path)
    if not status.strip():
        return
    lines = status.rstrip().splitlines()
    shown = "\n".join(lines[:20])
    if len(lines) > 20:
        shown += f"\n... ({len(lines) - 20} more entries)"
    subject = label or str(path)
    raise BuildError(
        f"source checkout is not clean (modified, staged or untracked files): {subject}\n"
        f"{shown}\n"
        "build.py never modifies the source checkout; commit, stash or remove these "
        "changes before building (untracked files must be removed even though staging "
        "uses git archive)"
    )


def require_revision(
    path: Path, expected: str, *, label: str | None = None, check_clean: bool = True
) -> str:
    """Require one git checkout to be at *expected* and fully clean."""
    path = Path(path)
    validate_pin_revision(expected, label=label or str(path))
    _repo_root_check(path)
    proc = _run_capture_nocheck(["git", "-C", str(path), "rev-parse", "HEAD"])
    if proc.returncode != 0:
        detail = _tail(proc.stderr or proc.stdout)
        raise BuildError(f"cannot read git HEAD of {path}: {detail}")
    revision = proc.stdout.strip()
    if revision != expected:
        subject = label or str(path)
        raise BuildError(
            f"pinned revision mismatch for {subject}: expected {expected}, found {revision} "
            f"(checkout {path} is not at the pinned Newfon revision)"
        )
    if check_clean:
        check_clean_worktree(path, label or str(path))
    return revision


def _verify_pin(pin: Pin, repo: Path) -> None:
    label = "top-level Newfon (newfon)" if pin.path == "" else f"Newfon submodule {pin.path}"
    require_revision(repo, pin.revision, label=label)


def verify_checkout(newfon: Path, *, pins: Sequence[Pin] = PINS) -> None:
    """Verify the top-level Newfon checkout and all pinned submodules."""
    newfon = Path(newfon)
    if not pins:
        raise BuildError("no pinned Newfon revisions configured")
    for pin in pins:
        label = "top-level Newfon (newfon)" if pin.path == "" else f"Newfon submodule {pin.path}"
        validate_pin_revision(pin.revision, label=label)
    # Check the top-level revision first, then each submodule in full so a
    # dirty/untracked file inside a submodule is reported with its own path
    # instead of only as a generic "modified submodule" line from the parent.
    require_revision(
        newfon,
        pins[0].revision,
        label="top-level Newfon (newfon)",
        check_clean=False,
    )
    for pin in pins[1:]:
        sub = newfon / pin.path
        if not sub.exists():
            raise BuildError(
                f"missing Newfon submodule {pin.path} at {sub}; initialize submodules "
                f"(expected pin {pin.revision})"
            )
        _verify_pin(pin, sub)
    check_clean_worktree(newfon, "top-level Newfon (newfon)")


def _git_archive_bytes(repo: Path) -> bytes:
    cmd = ["git", "-C", str(repo), "archive", "--format=tar", "HEAD"]
    try:
        proc = subprocess.run(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            check=False,
        )
    except OSError as exc:
        raise BuildError(f"cannot run git archive for {repo}: {exc}") from exc
    if proc.returncode != 0:
        detail = _tail(proc.stderr)
        raise BuildError(f"git archive failed for {repo}: {detail}")
    return proc.stdout


def _safe_tar_target(destination: Path, member: tarfile.TarInfo) -> Path:
    name = member.name
    if not name or name in (".", "./"):
        return destination
    if name.startswith("/"):
        raise BuildError(f"unsafe absolute path in git archive of staged source: {name!r}")
    pure = PurePosixPath(name)
    if any(part == ".." for part in pure.parts):
        raise BuildError(f"unsafe parent path in git archive: {name!r}")
    if not pure.parts:
        return destination
    target = destination.joinpath(*pure.parts)
    return target


def extract_git_archive(repo: Path, destination: Path) -> None:
    """Extract only the committed HEAD tree of *repo* into *destination*."""
    destination = Path(destination)
    destination.mkdir(parents=True, exist_ok=True)
    data = _git_archive_bytes(Path(repo))
    try:
        with tarfile.open(fileobj=io.BytesIO(data), mode="r:") as archive:
            for member in archive.getmembers():
                target = _safe_tar_target(destination, member)
                if member.issym() or member.islnk():
                    raise BuildError(
                        f"symlinks/hardlinks are not allowed in staged Newfon sources: "
                        f"{member.name!r} (repository {repo})"
                    )
                if target == destination:
                    continue
                if member.isdir():
                    target.mkdir(parents=True, exist_ok=True)
                    os.chmod(target, 0o755)
                    continue
                if not member.isfile():
                    raise BuildError(
                        f"unsupported entry in git archive of {repo}: {member.name!r}"
                    )
                target.parent.mkdir(parents=True, exist_ok=True)
                source = archive.extractfile(member)
                if source is None:
                    raise BuildError(f"cannot read archive member {member.name!r} from {repo}")
                with target.open("wb") as out:
                    shutil.copyfileobj(source, out)
                mode = 0o755 if (member.mode & 0o111) else 0o644
                os.chmod(target, mode)
    except BuildError:
        raise
    except (tarfile.TarError, OSError, EOFError) as exc:
        raise BuildError(f"failed to extract git archive from {repo}: {exc}") from exc


def assert_no_symlinks(root: Path) -> None:
    root = Path(root)
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        for name in list(dirnames) + list(filenames):
            candidate = Path(dirpath) / name
            if candidate.is_symlink():
                rel = candidate.relative_to(root).as_posix()
                raise BuildError(f"symlink not allowed in staged tree: {rel}")
            if name in dirnames and not candidate.is_dir():
                raise BuildError(f"non-directory in staged tree: {candidate}")
            if name in filenames and not candidate.is_file():
                raise BuildError(f"non-regular file in staged tree: {candidate}")


def stage_sources(
    top_repo: Path,
    sub_repos: Sequence[tuple[str, Path]],
    destination: Path,
) -> Path:
    """Stage exact tracked trees from top_repo and sub_repos via git archive."""
    destination = Path(destination)
    if destination.exists() or destination.is_symlink():
        raise BuildError(f"staging destination already exists: {destination}")
    destination.mkdir(parents=True)
    extract_git_archive(top_repo, destination)
    for rel, repo in sub_repos:
        pure = PurePosixPath(rel)
        if pure.is_absolute() or any(part == ".." for part in pure.parts):
            raise BuildError(f"unsafe submodule staging path: {rel!r}")
        target = destination.joinpath(*pure.parts)
        if target.is_symlink():
            raise BuildError(f"staged submodule path is a symlink: {rel!r}")
        if target.exists():
            # git archive emits an empty directory for gitlink entries; only
            # that empty placeholder may be replaced by the submodule tree.
            if not target.is_dir():
                raise BuildError(
                    f"staged tree has a non-directory at submodule path {rel!r}"
                )
            entries = list(target.iterdir())
            if entries:
                raise BuildError(
                    f"staged tree already contains files at submodule path {rel!r}; "
                    "refusing to overlay"
                )
            target.rmdir()
        target.mkdir(parents=True)
        extract_git_archive(Path(repo), target)
    assert_no_symlinks(destination)
    return destination


def clone_pinned(url: str, revision: str, destination: Path, *, env: Mapping[str, str] | None = None) -> Path:
    """Clone/fetch exactly *revision* from *url* into *destination* (offline-friendly reuse)."""
    validate_pin_revision(revision, label=url)
    destination = Path(destination)
    destination.parent.mkdir(parents=True, exist_ok=True)
    if destination.is_symlink():
        raise BuildError(f"source cache path is a symlink; refusing to use it: {destination}")
    if destination.exists():
        if not destination.is_dir():
            raise BuildError(f"source cache path is not a directory: {destination}")
        try:
            _repo_root_check(destination)
            head = _run_capture_nocheck(
                ["git", "-C", str(destination), "rev-parse", "HEAD"]
            )
            status = get_worktree_status(destination)
            if head.returncode == 0 and head.stdout.strip() == revision and not status.strip():
                return destination
        except BuildError:
            pass
        shutil.rmtree(destination)
    destination.mkdir(parents=True)
    init = _run_capture_nocheck(["git", "init", "-q", str(destination)], env=env)
    if init.returncode != 0:
        raise BuildError(f"cannot initialize source clone {destination}: {_tail(init.stderr)}")
    remote = _run_capture_nocheck(
        ["git", "-C", str(destination), "remote", "add", "origin", url], env=env
    )
    if remote.returncode != 0:
        raise BuildError(f"cannot configure source remote for {url}: {_tail(remote.stderr)}")
    fetch = _run_capture_nocheck(
        ["git", "-C", str(destination), "fetch", "-q", "--depth", "1", "origin", revision],
        env=env,
    )
    if fetch.returncode != 0:
        detail = _tail(fetch.stderr or fetch.stdout)
        raise BuildError(
            f"failed to fetch pinned source {url} at revision {revision}: {detail}\n"
            "Check network access or pass --newfon PATH with the pinned local checkout."
        )
    checkout = _run_capture_nocheck(
        ["git", "-C", str(destination), "checkout", "-q", "--detach", "FETCH_HEAD"],
        env=env,
    )
    if checkout.returncode != 0:
        detail = _tail(checkout.stderr or checkout.stdout)
        raise BuildError(f"failed to check out pinned source {url}@{revision}: {detail}")
    head = _run_capture_nocheck(["git", "-C", str(destination), "rev-parse", "HEAD"], env=env)
    got = head.stdout.strip() if head.returncode == 0 else ""
    if got != revision:
        raise BuildError(
            f"revision mismatch after cloning {url}: expected {revision}, found {got or 'unknown'}"
        )
    check_clean_worktree(destination, f"cloned source {url}@{revision}")
    return destination


# ---------------------------------------------------------------------------
# Patches
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class PatchInfo:
    path: Path
    rel_path: str
    sha256: str


def discover_patches(repo_root: Path) -> list[PatchInfo]:
    repo_root = Path(repo_root)
    patch_dir = repo_root / PATCH_DIR_REL
    if not patch_dir.exists():
        raise BuildError(f"missing Newfon patch directory: {patch_dir}")
    if patch_dir.is_symlink() or not patch_dir.is_dir():
        raise BuildError(f"Newfon patch path is not a directory: {patch_dir}")
    patches: list[PatchInfo] = []
    for candidate in sorted(patch_dir.iterdir(), key=lambda item: item.name):
        if candidate.name.startswith(".") or not candidate.name.endswith(".patch"):
            continue
        if candidate.is_symlink() or not candidate.is_file():
            raise BuildError(f"patch entry is not a regular file: {candidate}")
        patches.append(
            PatchInfo(
                path=candidate,
                rel_path=candidate.relative_to(repo_root).as_posix(),
                sha256=file_sha256(candidate),
            )
        )
    return patches


def apply_patches(stage_root: Path, patches: Sequence[PatchInfo]) -> list[dict[str, str]]:
    """Apply repository patches only to the staged copy with git apply --check first."""
    stage_root = Path(stage_root)
    # The default work directory lives under <repo>/build/. When git apply runs
    # in a subdirectory of an enclosing repository it resolves patch paths
    # relative to that repository and silently ignores paths outside the
    # subdirectory. Stop repository discovery at the stage's parent so patches
    # are always applied to the staged files regardless of where it lives.
    apply_root = stage_root.resolve()
    apply_env = dict(os.environ)
    for key in (
        "GIT_DIR",
        "GIT_WORK_TREE",
        "GIT_INDEX_FILE",
        "GIT_COMMON_DIR",
        "GIT_PREFIX",
    ):
        apply_env.pop(key, None)
    apply_env["GIT_CEILING_DIRECTORIES"] = str(apply_root.parent)
    records: list[dict[str, str]] = []
    for patch in patches:
        patch_path = Path(patch.path)
        if patch_path.is_symlink() or not patch_path.is_file():
            raise BuildError(f"patch file is missing or not regular: {patch_path}")
        if file_sha256(patch_path) != patch.sha256:
            raise BuildError(f"patch file changed while building: {patch.rel_path}")
        check = _run_capture_nocheck(
            ["git", "apply", "--check", str(patch_path)],
            cwd=apply_root,
            env=apply_env,
        )
        if check.returncode != 0:
            detail = _tail(check.stderr or check.stdout)
            raise BuildError(
                f"patch {patch.rel_path} does not apply to the staged Newfon tree: {detail}\n"
                f"Refresh {patch.rel_path} against pinned Newfon revision {NEWFON_REVISION} "
                "(or update the pins and patch together) and regenerate parity fixtures."
            )
        applied = _run_capture_nocheck(
            ["git", "apply", str(patch_path)],
            cwd=apply_root,
            env=apply_env,
        )
        if applied.returncode != 0:
            detail = _tail(applied.stderr or applied.stdout)
            raise BuildError(f"failed to apply patch {patch.rel_path}: {detail}")
        records.append({"path": patch.rel_path, "sha256": patch.sha256})
    return records


# ---------------------------------------------------------------------------
# Work directory and output-directory safety
# ---------------------------------------------------------------------------


def _absolute(path: Path | str) -> Path:
    return Path(os.path.abspath(os.path.expanduser(os.fspath(path))))


def validate_out_dir(out: Path) -> Path:
    """Require --out to be absent or an empty directory, never a symlink/file."""
    out = _absolute(out)
    if out.is_symlink():
        raise BuildError(f"output path must not be a symlink: {out}")
    if out.exists():
        if not out.is_dir():
            raise BuildError(f"output path exists and is not a directory: {out}")
        try:
            entries = list(out.iterdir())
        except OSError as exc:
            raise BuildError(f"cannot inspect output directory {out}: {exc}") from exc
        if entries:
            raise BuildError(
                f"output directory must be absent or empty: {out} "
                f"({len(entries)} existing entries)"
            )
    else:
        parent = out.parent
        if parent.exists() and not parent.is_dir():
            raise BuildError(f"output parent is not a directory: {parent}")
    return out


def _clear_own_dir(path: Path) -> Path:
    if path.is_symlink() or (path.exists() and not path.is_dir()):
        raise BuildError(f"work directory contains an unexpected entry: {path}")
    if path.exists():
        shutil.rmtree(path)
    path.mkdir(parents=True)
    return path


@contextmanager
def work_directory(work_arg: Path | None, repo_root: Path):
    """Yield a scratch work directory; temporary roots are cleaned on exit."""
    repo_root = Path(repo_root)
    owned = False
    if work_arg is None:
        base = repo_root / "build"
        try:
            base.mkdir(parents=True, exist_ok=True)
        except OSError as exc:
            raise BuildError(f"cannot create build directory {base}: {exc}") from exc
        if not base.is_dir():
            raise BuildError(f"build path is not a directory: {base}")
        root = Path(tempfile.mkdtemp(prefix="newfon-build-", dir=base))
        owned = True
    else:
        root = _absolute(work_arg)
        if root.is_symlink():
            raise BuildError(f"work directory must not be a symlink: {root}")
        if root.exists() and not root.is_dir():
            raise BuildError(f"work directory exists and is not a directory: {root}")
        try:
            root.mkdir(parents=True, exist_ok=True)
        except OSError as exc:
            raise BuildError(f"cannot create work directory {root}: {exc}") from exc
    try:
        for name in ("stage", "build", "locale", "lexholder-locale", "tmp"):
            _clear_own_dir(root / name)
        sources = root / "sources"
        if sources.is_symlink() or (sources.exists() and not sources.is_dir()):
            raise BuildError(f"work directory sources entry is invalid: {sources}")
        sources.mkdir(parents=True, exist_ok=True)
        yield root
    finally:
        if owned:
            shutil.rmtree(root, ignore_errors=True)


def finalize_bundle(stage_bundle: Path, out: Path) -> Path:
    """Atomically rename a prepared sibling staging directory onto *out*."""
    out = validate_out_dir(out)
    stage_bundle = Path(stage_bundle)
    if not stage_bundle.is_dir() or stage_bundle.is_symlink():
        raise BuildError(f"bundle staging directory is invalid: {stage_bundle}")
    try:
        out.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        raise BuildError(f"cannot create output parent {out.parent}: {exc}") from exc
    # Re-validate immediately before the atomic rename.
    out = validate_out_dir(out)
    try:
        os.rename(stage_bundle, out)
    except OSError as exc:
        raise BuildError(f"cannot publish bundle atomically at {out}: {exc}") from exc
    return out


# ---------------------------------------------------------------------------
# Locale handling
# ---------------------------------------------------------------------------


@dataclass
class LocaleInfo:
    requested: str
    mode: str  # "auto", "none" or "provided"
    bundled: bool = False
    source: str | None = None  # "generated" or "provided"
    canonical_dir: Path | None = None
    system_available: bool = False
    system_charmap: str | None = None
    verified: bool = False
    generation_error: str | None = None
    lexholder_locale: str | None = None
    lexholder_fallback: bool = False

    @property
    def available(self) -> bool:
        return self.bundled or self.system_available

    @property
    def work_parent(self) -> Path | None:
        return self.canonical_dir.parent if self.canonical_dir is not None else None


def _env_without_locale(env: Mapping[str, str] | None = None) -> dict[str, str]:
    result = dict(os.environ if env is None else env)
    result["LC_ALL"] = "C"
    result["LANG"] = "C"
    result["TZ"] = "UTC"
    result.pop("LANGUAGE", None)
    return result


_LOCALE_CMD_UNSET = object()


def locale_charmap(
    locale_name: str,
    *,
    locpath: Path | str | None = None,
    env: Mapping[str, str] | None = None,
    locale_cmd: str | None | object = _LOCALE_CMD_UNSET,
) -> str | None:
    # An explicit None means "the locale probe is known to be unavailable";
    # only an omitted argument falls back to the bundled locale_probe.py helper.
    if locale_cmd is _LOCALE_CMD_UNSET:
        cmd = locale_probe_path()
    else:
        cmd = locale_cmd
    if not cmd:
        return None
    assert isinstance(cmd, str)
    run_env = _env_without_locale(env)
    run_env["LC_ALL"] = locale_name
    if locpath is None:
        run_env.pop("LOCPATH", None)
    else:
        run_env["LOCPATH"] = str(locpath)
    proc = _run_capture_nocheck([cmd, "charmap"], env=run_env)
    if proc.returncode != 0:
        return None
    value = proc.stdout.strip()
    return value or None


def _locale_dir_has_files(path: Path) -> bool:
    path = Path(path)
    if not path.is_dir():
        return False
    for root, _dirs, files in os.walk(path, followlinks=False):
        for name in files:
            candidate = Path(root) / name
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in locale directory: {candidate}")
            if candidate.stat().st_size > 0:
                return True
    return False


def _verify_locale_tree(parent: Path, name: str, *, locale_cmd: str | None, label: str) -> tuple[bool, str | None]:
    target = Path(parent) / name
    if not target.is_dir() or target.is_symlink():
        return False, f"{label} directory is missing: {target}"
    try:
        if not _locale_dir_has_files(target):
            return False, f"{label} directory is empty: {target}"
    except BuildError as exc:
        return False, str(exc)
    if locale_cmd:
        charmap = locale_charmap(name, locpath=parent, locale_cmd=locale_cmd)
        if charmap != EXPECTED_CHARMAP:
            return False, f"{label} charmap check returned {charmap!r} instead of {EXPECTED_CHARMAP!r}"
    return True, None


def _validate_provided_locale_path(value: Path | str) -> Path:
    supplied = _absolute(value)
    if supplied.is_symlink():
        raise BuildError(f"--locale DIR must not be a symlink: {supplied}")
    if not supplied.exists():
        raise BuildError(f"--locale DIR does not exist: {supplied}")
    if not supplied.is_dir():
        raise BuildError(f"--locale DIR is not a directory: {supplied}")
    if (supplied / LOCALE_NAME).is_dir():
        canonical = supplied / LOCALE_NAME
    elif supplied.name == LOCALE_NAME:
        canonical = supplied
    else:
        raise BuildError(
            f"--locale DIR must be the {LOCALE_NAME} locale directory or its parent: {supplied}"
        )
    if canonical.is_symlink():
        raise BuildError(f"--locale locale directory must not be a symlink: {canonical}")
    for dirpath, dirnames, filenames in os.walk(canonical, followlinks=False):
        for name in list(dirnames) + list(filenames):
            candidate = Path(dirpath) / name
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in --locale directory: {candidate}")
    if not _locale_dir_has_files(canonical):
        raise BuildError(f"--locale directory contains no locale files: {canonical}")
    return canonical


def _normalize_tree_modes(root: Path, *, dir_mode: int = 0o755, file_mode: int = 0o644) -> None:
    root = Path(root)
    if root.is_symlink() or not root.is_dir():
        raise BuildError(f"invalid locale tree: {root}")
    os.chmod(root, dir_mode)
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        for name in dirnames:
            candidate = Path(dirpath) / name
            if candidate.is_symlink() or not candidate.is_dir():
                raise BuildError(f"invalid locale directory entry: {candidate}")
            os.chmod(candidate, dir_mode)
        for name in filenames:
            candidate = Path(dirpath) / name
            if candidate.is_symlink() or not candidate.is_file():
                raise BuildError(f"invalid locale file entry: {candidate}")
            os.chmod(candidate, file_mode)


def copy_locale_tree(source_root: Path, destination_root: Path) -> None:
    """Copy a locale tree while normalizing modes and rejecting symlinks."""
    source_root = Path(source_root)
    destination_root = Path(destination_root)
    if destination_root.exists():
        raise BuildError(f"locale destination already exists: {destination_root}")
    os.makedirs(destination_root, mode=0o755)
    os.chmod(destination_root, 0o755)
    for dirpath, dirnames, filenames in os.walk(source_root, followlinks=False):
        rel = Path(dirpath).relative_to(source_root)
        dest_dir = destination_root / rel
        dest_dir.mkdir(parents=True, exist_ok=True)
        os.chmod(dest_dir, 0o755)
        for name in dirnames:
            candidate = Path(dirpath) / name
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in locale tree: {candidate}")
        for name in filenames:
            source_file = Path(dirpath) / name
            if source_file.is_symlink() or not source_file.is_file():
                raise BuildError(f"locale entry is not a regular file: {source_file}")
            destination_file = dest_dir / name
            with source_file.open("rb") as src, destination_file.open("wb") as dst:
                shutil.copyfileobj(src, dst)
            os.chmod(destination_file, 0o644)


def _generate_locale(
    parent: Path,
    name: str,
    *,
    localedef_cmd: str | None,
    locale_cmd: str | None,
    env: Mapping[str, str] | None,
) -> tuple[bool, str | None]:
    human = f"{name} locale"
    if not localedef_cmd:
        return False, "localedef not found on PATH (install the locales package)"
    parent = Path(parent)
    parent.mkdir(parents=True, exist_ok=True)
    target = parent / name
    if target.exists() or target.is_symlink():
        raise BuildError(f"locale generation target already exists: {target}")
    proc = _run_capture_nocheck(
        [localedef_cmd, "--no-archive", "-i", "ru_RU", "-f", EXPECTED_CHARMAP, str(target)],
        env=_env_without_locale(env),
    )
    if proc.returncode != 0:
        detail = _tail(proc.stderr or proc.stdout) or f"exit code {proc.returncode}"
        if target.exists():
            shutil.rmtree(target, ignore_errors=True)
        return False, f"localedef failed: {detail}"
    ok, error = _verify_locale_tree(parent, name, locale_cmd=locale_cmd, label=human)
    if not ok:
        if target.exists():
            shutil.rmtree(target, ignore_errors=True)
        return False, error
    return True, None


def prepare_locale(
    locale_arg: str | Path,
    provided_dir: Path | None,
    work_root: Path,
    *,
    tools: Toolchain,
    env: Mapping[str, str] | None,
    require_locale: bool,
) -> LocaleInfo:
    """Generate/copy the bundled locale and always detect system availability."""
    work_locale_parent = Path(work_root) / "locale"
    info = LocaleInfo(requested=str(locale_arg), mode="auto")
    if locale_arg == "auto":
        info.mode = "auto"
        ok, error = _generate_locale(
            work_locale_parent,
            LOCALE_NAME,
            localedef_cmd=tools.localedef_path,
            locale_cmd=tools.locale_path,
            env=env,
        )
        if ok:
            info.bundled = True
            info.source = "generated"
            info.canonical_dir = work_locale_parent / LOCALE_NAME
            info.verified = True
            _normalize_tree_modes(info.canonical_dir)
        else:
            info.generation_error = error
            if error:
                print(f"build.py: locale: bundled locale unavailable ({error})", file=sys.stderr)
    elif locale_arg == "none":
        info.mode = "none"
    else:
        info.mode = "provided"
        if provided_dir is None:
            provided_dir = _validate_provided_locale_path(locale_arg)
        destination = work_locale_parent / LOCALE_NAME
        copy_locale_tree(provided_dir, destination)
        ok, error = _verify_locale_tree(
            work_locale_parent,
            LOCALE_NAME,
            locale_cmd=tools.locale_path,
            label=f"provided {LOCALE_NAME} locale",
        )
        if not ok:
            raise BuildError(f"--locale DIR is unusable: {error}")
        info.bundled = True
        info.source = "provided"
        info.canonical_dir = destination
        info.verified = True

    system_charmap = (
        locale_charmap(LOCALE_NAME, locpath=None, locale_cmd=tools.locale_path)
        if tools.locale_path
        else None
    )
    info.system_charmap = system_charmap
    info.system_available = system_charmap == EXPECTED_CHARMAP

    if require_locale and not info.available:
        reason = info.generation_error or "system locale check failed"
        if not tools.locale_path:
            reason = "locale probe is not available and no bundled locale was generated"
        raise BuildError(
            f"--require-locale: {LOCALE_NAME} is unavailable ({reason}); install the "
            "locales package to generate it with localedef, install the system locale, "
            f"or pass --locale DIR containing {LOCALE_NAME}"
        )
    return info


def _prepare_lexholder_locale(
    info: LocaleInfo,
    work_root: Path,
    *,
    tools: Toolchain,
    env: Mapping[str, str] | None,
) -> tuple[Path | None, str | None]:
    """Return (LOCPATH parent, fallback reason).

    A non-None parent provides the exact ru_RU.koi8r directory that upstream
    lexholder.c asks glibc for. (None, None) means the system locale works.
    (None, reason) means no locale is available; the caller may then use the C
    fallback shim, because all pinned Rulex datasets are already KOI8-R
    lowercase and folding is a no-op for them.
    """
    parent = Path(work_root) / "lexholder-locale"
    parent.mkdir(parents=True, exist_ok=True)
    if info.canonical_dir is not None:
        target = parent / LOCALE_CHARSET_NAME
        copy_locale_tree(info.canonical_dir, target)
        ok, error = _verify_locale_tree(
            parent,
            LOCALE_CHARSET_NAME,
            locale_cmd=tools.locale_path,
            label=f"lexholder {LOCALE_CHARSET_NAME} locale",
        )
        if not ok:
            return None, f"cannot prepare {LOCALE_CHARSET_NAME} locale for lexholder: {error}"
        return parent, None

    if tools.locale_path:
        charmap = locale_charmap(
            LOCALE_CHARSET_NAME,
            locpath=None,
            locale_cmd=tools.locale_path,
        )
        if charmap == EXPECTED_CHARMAP:
            return None, None

    ok, error = _generate_locale(
        parent,
        LOCALE_CHARSET_NAME,
        localedef_cmd=tools.localedef_path,
        locale_cmd=tools.locale_path,
        env=env,
    )
    if ok:
        _normalize_tree_modes(parent / LOCALE_CHARSET_NAME)
        return parent, None

    return None, error or f"{LOCALE_CHARSET_NAME} locale is unavailable"


# ---------------------------------------------------------------------------
# Native compilation, database generation and Go build/test
# ---------------------------------------------------------------------------


def _build_env(
    epoch: int | None,
    tmp_dir: Path,
    *,
    extra: Mapping[str, str] | None = None,
) -> dict[str, str]:
    env = dict(os.environ)
    env["LC_ALL"] = "C"
    env["LANG"] = "C"
    env["TZ"] = "UTC"
    env.pop("LANGUAGE", None)
    env["TMPDIR"] = str(tmp_dir)
    if epoch is not None:
        env["SOURCE_DATE_EPOCH"] = str(epoch)
    if extra:
        env.update(extra)
    return env


def parse_source_date_epoch(value: str) -> int:
    text = value.strip()
    if not text or not text.isdigit():
        raise BuildError(f"SOURCE_DATE_EPOCH must be a non-negative integer, got {value!r}")
    return int(text)


def source_date_epoch(top_repo: Path, *, env: Mapping[str, str] | None = None) -> int:
    override = os.environ.get("SOURCE_DATE_EPOCH")
    if override is not None:
        return parse_source_date_epoch(override)
    proc = _run_capture_nocheck(
        ["git", "-C", str(top_repo), "show", "-s", "--format=%ct", "HEAD"], env=env
    )
    if proc.returncode != 0:
        detail = _tail(proc.stderr or proc.stdout)
        raise BuildError(f"cannot read pinned commit timestamp from {top_repo}: {detail}")
    try:
        return parse_source_date_epoch(proc.stdout)
    except BuildError as exc:
        raise BuildError(f"invalid commit timestamp for {top_repo}: {proc.stdout.strip()!r}") from exc


def _prefix_flags(*roots: Path) -> list[str]:
    flags: list[str] = []
    for root in roots:
        flags.append(f"-ffile-prefix-map={root}=.")
    return flags


def _require_staged_file(stage_root: Path, rel: str, what: str) -> Path:
    path = stage_root / rel
    if path.is_symlink() or not path.is_file():
        raise BuildError(f"missing {what} in staged Newfon tree: {rel}")
    return path


def _compile_core(
    stage_root: Path,
    build_dir: Path,
    *,
    tools: Toolchain,
    env: Mapping[str, str],
    prefix_flags: Sequence[str],
) -> Path:
    core_src = stage_root / "Newfon_core/src"
    _require_staged_file(stage_root, "Newfon_core/include/newfon_core.h", "Newfon core header")
    for name in CORE_SOURCES:
        _require_staged_file(stage_root, f"Newfon_core/src/{name}.c", "Newfon core source")
    obj_dir = build_dir / "obj"
    obj_dir.mkdir(parents=True, exist_ok=True)
    objects: list[str] = []
    for name in CORE_SOURCES:
        obj = obj_dir / f"{name}.o"
        argv = [
            tools.cc_cmd,
            "-O2",
            "-std=gnu11",
            "-fPIC",
            "-fstack-protector-strong",
            *prefix_flags,
            "-I",
            "Newfon_core/include",
            "-I",
            "Newfon_core/src",
            "-c",
            f"Newfon_core/src/{name}.c",
            "-o",
            str(obj),
        ]
        run_checked(argv, cwd=stage_root, env=env, what=f"C compile Newfon core {name}.c")
        objects.append(str(obj))
    library = build_dir / "libnewfon_core.a"
    if library.exists():
        library.unlink()
    run_checked(
        [tools.ar_cmd, "crsD", str(library), *objects],
        cwd=build_dir,
        env=env,
        what="archive libnewfon_core.a",
    )
    return library


def _compile_rulex_library(
    stage_root: Path,
    build_dir: Path,
    *,
    tools: Toolchain,
    env: Mapping[str, str],
    prefix_flags: Sequence[str],
) -> Path:
    for rel in (
        "external/rulex/src/lexdb.c",
        "external/rulex/src/coder.c",
        "external/rulex/src/lexdb.h",
        "external/rulex/src/coder.h",
        "external/lmdb/libraries/liblmdb/mdb.c",
        "external/lmdb/libraries/liblmdb/midl.c",
        "external/lmdb/libraries/liblmdb/lmdb.h",
        "external/lmdb/libraries/liblmdb/midl.h",
    ):
        _require_staged_file(stage_root, rel, "Rulex/LMDB source")
    output = build_dir / RULEX_LIB
    argv = [
        tools.cc_cmd,
        "-O2",
        "-std=gnu11",
        "-fPIC",
        "-fstack-protector-strong",
        "-shared",
        "-pthread",
        *prefix_flags,
        "-Wl,-soname," + RULEX_LIB,
        "-Wl,--enable-new-dtags",
        "-Wl,-rpath,$ORIGIN",
        "-I",
        "external/rulex/src",
        "-I",
        "external/lmdb/libraries/liblmdb",
        "-o",
        str(output),
        "external/rulex/src/lexdb.c",
        "external/rulex/src/coder.c",
        "external/lmdb/libraries/liblmdb/mdb.c",
        "external/lmdb/libraries/liblmdb/midl.c",
    ]
    run_checked(argv, cwd=stage_root, env=env, what=f"link {RULEX_LIB}")
    return output


_LEXHOLDER_FALLBACK_SHIM = """\
/* Build-local locale fallback for lexholder-ru; upstream source is unchanged.
 * The pinned Rulex datasets contain no uppercase bytes, so C-locale case
 * folding produces the same database as ru_RU.koi8r when that locale is not
 * installed and localedef is unavailable. */
#include <locale.h>

char *__real_setlocale(int category, const char *locale);

char *__wrap_setlocale(int category, const char *locale) {
    char *result = __real_setlocale(category, locale);
    if (!result && locale != 0) {
        result = __real_setlocale(category, "C");
    }
    return result;
}
"""


def _compile_lexholder(
    stage_root: Path,
    build_dir: Path,
    *,
    tools: Toolchain,
    env: Mapping[str, str],
    prefix_flags: Sequence[str],
    locale_fallback: bool = False,
) -> Path:
    _require_staged_file(stage_root, "external/rulex/src/lexholder.c", "Rulex lexholder source")
    output = build_dir / LEXHOLDER_BIN
    extra_sources: list[str] = []
    extra_ldflags: list[str] = []
    if locale_fallback:
        shim = build_dir / "lexholder-locale-fallback.c"
        shim.write_text(_LEXHOLDER_FALLBACK_SHIM, encoding="ascii", newline="\n")
        extra_sources.append(str(shim))
        extra_ldflags.append("-Wl,--wrap=setlocale")
    argv = [
        tools.cc_cmd,
        "-O2",
        "-std=gnu11",
        *prefix_flags,
        "-I",
        "external/rulex/src",
        "-I",
        "external/lmdb/libraries/liblmdb",
        "-o",
        str(output),
        "external/rulex/src/lexholder.c",
        *extra_sources,
        "-L",
        str(build_dir),
        "-Wl,-rpath,$ORIGIN/lib:$ORIGIN",
        "-pthread",
        "-l:" + RULEX_LIB,
        *extra_ldflags,
    ]
    run_checked(argv, cwd=stage_root, env=env, what="link lexholder-ru")
    if output.is_symlink() or not output.is_file():
        raise BuildError(f"lexholder build did not produce a regular file: {output}")
    return output


def _generate_rulex_db(
    stage_root: Path,
    build_dir: Path,
    lexholder: Path,
    *,
    lex_locale_parent: Path | None,
    env: Mapping[str, str],
) -> Path:
    for _flag, name in RULEX_DATA:
        _require_staged_file(stage_root, f"external/rulex/data/{name}", "Rulex dataset")
    database = build_dir / RULEX_DB
    if database.exists():
        raise BuildError(f"stale Rulex database exists in build directory: {database}")
    lex_env = dict(env)
    if lex_locale_parent is not None:
        lex_env["LOCPATH"] = str(lex_locale_parent)
    else:
        lex_env.pop("LOCPATH", None)
    for flag, name in RULEX_DATA:
        argv = [
            str(lexholder),
            "-q",
            "-f",
            f"external/rulex/data/{name}",
            f"-{flag}",
            str(database),
        ]
        proc = _run_capture_nocheck(argv, cwd=stage_root, env=lex_env)
        if proc.returncode != 0:
            detail = _tail(proc.stderr or proc.stdout)
            raise BuildError(
                f"lexholder-ru failed while loading {name} ({detail}); cannot generate {RULEX_DB}"
            )
    if not database.is_file() or database.is_symlink() or database.stat().st_size == 0:
        raise BuildError(f"lexholder-ru did not produce a usable database: {database}")
    return database


def _go_env(
    env: Mapping[str, str],
    *,
    tools: Toolchain,
    stage_root: Path,
    build_dir: Path,
    database: Path | None,
    locale_info: LocaleInfo | None,
) -> dict[str, str]:
    go_env = dict(env)
    go_env["CC"] = tools.cc_cmd
    go_env["CGO_ENABLED"] = "1"

    include_dirs = [
        stage_root / "Newfon_core/include",
        stage_root / "Newfon_core/src",
        stage_root / "external/rulex/src",
        stage_root / "external/lmdb/libraries/liblmdb",
    ]
    cpath = [str(path) for path in include_dirs]
    existing_cpath = os.environ.get("CPATH")
    if existing_cpath:
        cpath.append(existing_cpath)
    go_env["CPATH"] = os.pathsep.join(cpath)

    library_path = [str(build_dir)]
    existing_library_path = os.environ.get("LIBRARY_PATH")
    if existing_library_path:
        library_path.append(existing_library_path)
    go_env["LIBRARY_PATH"] = os.pathsep.join(library_path)

    cflags = ["-O2", "-fstack-protector-strong"]
    existing_cflags = os.environ.get("CGO_CFLAGS", "").strip()
    if existing_cflags:
        cflags.insert(0, existing_cflags)
    go_env["CGO_CFLAGS"] = " ".join(cflags)

    ldflags = [
        "-Wl,--enable-new-dtags",
        "-Wl,-rpath,$ORIGIN/lib:$ORIGIN",
        "-lnewfon_core",
        "-l:" + RULEX_LIB,
        "-lm",
        "-pthread",
    ]
    existing_ldflags = os.environ.get("CGO_LDFLAGS", "").strip()
    if existing_ldflags:
        ldflags.insert(0, existing_ldflags)
    go_env["CGO_LDFLAGS"] = " ".join(ldflags)

    ld_library_path = [str(build_dir)]
    existing_ld_library_path = os.environ.get("LD_LIBRARY_PATH")
    if existing_ld_library_path:
        ld_library_path.append(existing_ld_library_path)
    go_env["LD_LIBRARY_PATH"] = os.pathsep.join(ld_library_path)
    if database is not None:
        go_env["NEWFON_RULEX_TEST_DB"] = str(database)
    else:
        go_env.pop("NEWFON_RULEX_TEST_DB", None)

    if (
        locale_info is not None
        and locale_info.bundled
        and locale_info.work_parent is not None
    ):
        locpath = [str(locale_info.work_parent)]
        existing_locpath = os.environ.get("LOCPATH")
        if existing_locpath:
            locpath.append(existing_locpath)
        go_env["LOCPATH"] = os.pathsep.join(locpath)
    return go_env


def _run_native_go_tests(
    repo_root: Path,
    go_env: Mapping[str, str],
    *,
    tools: Toolchain,
    race: bool,
) -> None:
    argv = [
        tools.go_path,
        "test",
        "-count=1",
        "-v",
        "-trimpath",
        "-buildvcs=false",
        "-tags",
        "newfon",
    ]
    if race:
        argv.append("-race")
    argv.append(PACKAGE)
    run_checked(argv, cwd=repo_root, env=go_env, what="go test -tags newfon")


def _build_plugin(
    repo_root: Path,
    build_dir: Path,
    go_env: Mapping[str, str],
    *,
    tools: Toolchain,
) -> Path:
    plugin = build_dir / PLUGIN_BIN
    argv = [
        tools.go_path,
        "build",
        "-trimpath",
        "-buildvcs=false",
        "-tags",
        "newfon",
        "-o",
        str(plugin),
        PACKAGE,
    ]
    run_checked(argv, cwd=repo_root, env=go_env, what="go build -tags newfon")
    if not plugin.is_file() or plugin.is_symlink():
        raise BuildError(f"go build did not produce {plugin}")
    os.chmod(plugin, 0o755)
    return plugin


_SUPPORTED_TARGET_ARCHES = ("amd64", "arm64")
_ELF_MACHINE_TO_ARCH = {62: "amd64", 183: "arm64"}


def detect_elf_arch(binary: Path) -> str:
    """Detect the canonical target architecture from an ELF64 LE header."""
    binary = Path(binary)
    try:
        with binary.open("rb") as handle:
            header = handle.read(64)
    except OSError as exc:
        raise BuildError(f"cannot read ELF header for {binary}: {exc}") from exc
    if len(header) < 64:
        raise BuildError(f"file is too short for an ELF header: {binary}")
    if header[:4] != b"\x7fELF":
        raise BuildError(f"not an ELF file (bad magic): {binary}")
    if header[4] != 2 or header[5] != 1:
        raise BuildError(
            f"unsupported ELF class/encoding in {binary}: need ELF64 little-endian"
        )
    machine = int.from_bytes(header[18:20], "little")
    arch = _ELF_MACHINE_TO_ARCH.get(machine)
    if arch is None:
        raise BuildError(
            f"unsupported ELF machine {machine} in {binary} "
            f"(supported: {', '.join(_SUPPORTED_TARGET_ARCHES)})"
        )
    return arch


def resolve_target_arch(arch: str | None, plugin: Path) -> str:
    """Resolve an explicit target arch or detect it from the built plugin ELF."""
    if arch is None:
        return detect_elf_arch(plugin)
    try:
        return native.normalize_arch(arch)
    except native.BundleError as exc:
        raise BuildError(str(exc)) from exc


def _run_asan_harness(
    repo_root: Path,
    stage_root: Path,
    *,
    env: Mapping[str, str],
) -> None:
    bash = shutil.which("bash")
    if not bash:
        raise BuildError("required tool not found on PATH: bash (for --asan rulex_ctest.sh)")
    script = Path(repo_root) / "cmd/voicego-engine-newfon/rulex_ctest.sh"
    if script.is_symlink() or not script.is_file():
        raise BuildError(f"missing ASan harness script: {script}")
    asan_env = dict(env)
    asan_env["RULEX_SRC"] = str(stage_root / "external/rulex")
    asan_env["LMDB_SRC"] = str(stage_root / "external/lmdb")
    run_checked(
        [bash, str(script)],
        cwd=repo_root,
        env=asan_env,
        what="Rulex ASan/UBSan harness (rulex_ctest.sh)",
    )


# ---------------------------------------------------------------------------
# Bundle assembly, linkage checks and manifest
# ---------------------------------------------------------------------------


def _copy_regular_file(source: Path, destination: Path, mode: int, *, what: str) -> None:
    source = Path(source)
    destination = Path(destination)
    if source.is_symlink() or not source.is_file():
        raise BuildError(f"{what} is not a regular file: {source}")
    if source.stat().st_size == 0:
        raise BuildError(f"{what} is empty: {source}")
    destination.parent.mkdir(parents=True, exist_ok=True)
    with source.open("rb") as src, destination.open("wb") as dst:
        shutil.copyfileobj(src, dst, 1024 * 1024)
    os.chmod(destination, mode)


def _write_regular_bytes(data: bytes, destination: Path, mode: int, *, what: str) -> None:
    if not data:
        raise BuildError(f"{what} is empty")
    destination = Path(destination)
    destination.parent.mkdir(parents=True, exist_ok=True)
    destination.write_bytes(data)
    os.chmod(destination, mode)


def read_worktree_example_config(repo_root: Path) -> bytes:
    """Read newfon.example.toml from the working tree at a deterministic path."""
    path = Path(repo_root) / EXAMPLE_CONFIG_REL
    rel = EXAMPLE_CONFIG_REL.as_posix()
    if path.is_symlink() or not path.is_file():
        raise BuildError(f"example config is not a regular file: {rel}")
    try:
        data = path.read_bytes()
    except OSError as exc:
        raise BuildError(f"cannot read example config {rel}: {exc}") from exc
    if not data:
        raise BuildError(f"example config is empty: {rel}")
    return data


def _check_bundle_linkage(
    bundle_root: Path,
    *,
    tools: Toolchain,
    env: Mapping[str, str],
) -> None:
    plugin = bundle_root / PLUGIN_BIN
    library = bundle_root / RULEX_LIB_REL
    executable_checks = [(plugin, f"{PLUGIN_BIN} linkage", PLUGIN_BIN)]
    lexholder = bundle_root / LEXHOLDER_BIN
    if lexholder.exists() or lexholder.is_symlink():
        if lexholder.is_symlink() or not lexholder.is_file():
            raise BuildError(f"{LEXHOLDER_BIN} is not a regular file in bundle")
        executable_checks.append((lexholder, f"{LEXHOLDER_BIN} linkage", LEXHOLDER_BIN))
    checks = [
        (binary, label, display_name, True)
        for binary, label, display_name in executable_checks
    ]
    checks.append((library, f"{RULEX_LIB} linkage", RULEX_LIB, False))
    clean_env = dict(env)
    for key in ("LD_LIBRARY_PATH", "LD_PRELOAD", "LD_AUDIT"):
        clean_env.pop(key, None)
    for binary, label, display_name, is_executable in checks:
        ldd_proc = _execute([tools.ldd_path, str(binary)], env=clean_env, capture=True)
        ldd_output = (ldd_proc.stdout or "") + "\n" + (ldd_proc.stderr or "")
        if ldd_proc.returncode != 0:
            raise BuildError(f"{label} check failed (ldd exit {ldd_proc.returncode}):\n{_tail(ldd_output)}")
        if "not found" in ldd_output:
            missing = [
                line.strip()
                for line in ldd_output.splitlines()
                if "not found" in line
            ]
            raise BuildError(f"{label} has unresolved libraries:\n" + "\n".join(missing))
        if is_executable:
            resolved = None
            for line in (ldd_proc.stdout or "").splitlines():
                match = re.match(r"^\s*" + re.escape(RULEX_LIB) + r"\s*=>\s*(\S+)", line)
                if match:
                    resolved = match.group(1)
                    break
            if not resolved:
                raise BuildError(
                    f"{display_name} does not link to {RULEX_LIB}; ldd output:\n{_tail(ldd_output)}"
                )
            if os.path.realpath(resolved) != os.path.realpath(library):
                raise BuildError(
                    f"{display_name} resolves {RULEX_LIB} outside the bundle: "
                    f"{resolved} (expected {library})"
                )

        readelf_proc = _execute(
            [tools.readelf_path, "-d", str(binary)], env=clean_env, capture=True
        )
        if readelf_proc.returncode != 0:
            raise BuildError(
                f"{label} readelf -d failed (exit {readelf_proc.returncode}):\n"
                f"{_tail(readelf_proc.stderr or readelf_proc.stdout)}"
            )
        needed: list[str] = []
        runpaths: list[str] = []
        rpath_entries: list[str] = []
        for line in (readelf_proc.stdout or "").splitlines():
            if "(NEEDED)" in line:
                match = re.search(r"\[([^\]]+)\]", line)
                if match:
                    needed.append(match.group(1))
            elif "(RPATH)" in line:
                match = re.search(r"\[([^\]]+)\]", line)
                if match:
                    rpath_entries.extend(part for part in match.group(1).split(":") if part)
            elif "(RUNPATH)" in line:
                match = re.search(r"\[([^\]]+)\]", line)
                if match:
                    runpaths.extend(part for part in match.group(1).split(":") if part)
        if not needed:
            raise BuildError(f"{label} has no DT_NEEDED entries")
        for name in needed:
            if _FORBIDDEN_NEEDED_RE.search(name):
                raise BuildError(f"{label} must not link TTS library {name}")
            if not (
                _ALLOWED_NEEDED_RE.match(name)
                or _LINUX_DYNAMIC_LOADER_RE.match(name)
            ):
                raise BuildError(f"{label} has unexpected shared dependency {name}")
        if rpath_entries:
            raise BuildError(
                f"{label} must not use legacy DT_RPATH (expected RUNPATH only): "
                f"{':'.join(rpath_entries)}"
            )
        expected_runpath = "$ORIGIN/lib:$ORIGIN" if is_executable else "$ORIGIN"
        if not runpaths and not rpath_entries:
            if is_executable and display_name == PLUGIN_BIN:
                raise BuildError(
                    f"{display_name} has no RUNPATH/RPATH for $ORIGIN/lib:$ORIGIN"
                )
            raise BuildError(f"{display_name} has no RUNPATH/RPATH for $ORIGIN")
        if ":".join(runpaths) != expected_runpath:
            raise BuildError(
                f"{display_name} RUNPATH must be {expected_runpath!r}, "
                f"found {':'.join(runpaths)!r}"
            )


def _detect_plugin_version(repo_root: Path) -> str:
    source = Path(repo_root) / ENGINE_SOURCE_REL
    try:
        text = source.read_text(encoding="utf-8")
    except OSError:
        return PLUGIN_VERSION_FALLBACK
    match = re.search(r'PluginVersion\s*:\s*"([^"]+)"', text)
    return match.group(1) if match else PLUGIN_VERSION_FALLBACK


def _manifest_files(bundle_root: Path) -> dict[str, dict[str, str]]:
    bundle_root = Path(bundle_root)
    files: dict[str, dict[str, str]] = {}
    for dirpath, dirnames, filenames in os.walk(bundle_root, followlinks=False):
        for name in sorted(dirnames):
            candidate = Path(dirpath) / name
            if candidate.is_symlink():
                rel = candidate.relative_to(bundle_root).as_posix()
                raise BuildError(f"symlink not allowed in bundle: {rel}")
        for name in sorted(filenames):
            candidate = Path(dirpath) / name
            rel = candidate.relative_to(bundle_root).as_posix()
            if rel == MANIFEST_NAME:
                continue
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in bundle: {rel}")
            st = candidate.lstat()
            if not stat.S_ISREG(st.st_mode):
                raise BuildError(f"non-regular file in bundle: {rel}")
            files[rel] = {
                "sha256": file_sha256(candidate),
                "mode": f"{stat.S_IMODE(st.st_mode):04o}",
            }
    return dict(sorted(files.items()))


def write_manifest(bundle_root: Path, metadata: Mapping[str, object]) -> dict:
    bundle_root = Path(bundle_root)
    files = _manifest_files(bundle_root)
    manifest = dict(metadata)
    manifest["schema_version"] = MANIFEST_SCHEMA_VERSION
    manifest["files"] = files
    data = json.dumps(manifest, indent=2, sort_keys=True, ensure_ascii=True) + "\n"
    manifest_path = bundle_root / MANIFEST_NAME
    with manifest_path.open("w", encoding="utf-8", newline="\n") as fh:
        fh.write(data)
    os.chmod(manifest_path, 0o644)
    return manifest


def _parse_manifest_mode(value: object, rel: str) -> int:
    if isinstance(value, bool):
        raise BuildError(f"invalid manifest mode for {rel}")
    if isinstance(value, int):
        return value & 0o777
    if isinstance(value, str):
        text = value.strip()
        if text.lower().startswith("0o"):
            text = text[2:]
        try:
            return int(text, 8) & 0o777
        except ValueError as exc:
            raise BuildError(f"invalid manifest mode for {rel}: {value!r}") from exc
    raise BuildError(f"invalid manifest mode for {rel}: {value!r}")


_EXPECTED_BUNDLE_MODES = {
    PLUGIN_BIN: 0o755,
    RULEX_LIB_REL: 0o644,
    RULEX_DB: 0o644,
    EXAMPLE_CONFIG: 0o644,
    LEXHOLDER_BIN: 0o755,
}
_LOCALE_METADATA_KEYS = {
    "requested",
    "bundled",
    "source",
    "system",
    "system_charmap",
    "available",
    "path",
    "verified",
    "lexholder_locale",
    "lexholder_fallback",
}


def _require_manifest_bool(value: object, label: str) -> bool:
    if not isinstance(value, bool):
        raise BuildError(f"manifest {label} must be a boolean")
    return value


def _validate_manifest_metadata(
    manifest: Mapping[str, object],
    entries: Mapping[str, tuple[str, int]],
    bundle_root: Path,
    *,
    repo_root: Path | None,
) -> None:
    """Cross-check manifest metadata against build pins, files and bundle contents."""
    if manifest.get("engine") != "newfon":
        raise BuildError(
            f"manifest engine must be 'newfon', found {manifest.get('engine')!r}"
        )
    plugin_version = manifest.get("plugin_version")
    if not isinstance(plugin_version, str) or not plugin_version:
        raise BuildError("manifest plugin_version must be a non-empty string")
    if repo_root is not None:
        expected_version = _detect_plugin_version(Path(repo_root))
        if plugin_version != expected_version:
            raise BuildError(
                f"manifest plugin_version {plugin_version!r} does not match "
                f"engine source version {expected_version!r}"
            )
    newfon_revision = manifest.get("newfon_revision")
    if newfon_revision != NEWFON_REVISION:
        raise BuildError(
            f"manifest newfon_revision {newfon_revision!r} does not match pinned "
            f"revision {NEWFON_REVISION!r}"
        )

    pins = manifest.get("pins")
    if not isinstance(pins, dict):
        raise BuildError("manifest pins must be an object")
    expected_pins = pins_metadata()
    if set(pins) != set(expected_pins):
        raise BuildError(
            "manifest pins do not match configured pins: "
            f"expected {sorted(expected_pins)}, found {sorted(pins)}"
        )
    for name, expected in expected_pins.items():
        item = pins[name]
        if not isinstance(item, dict):
            raise BuildError(f"manifest pin {name!r} must be an object")
        if set(item) != {"path", "url", "revision"}:
            raise BuildError(
                f"manifest pin {name!r} must have exactly path, url and revision"
            )
        for field_name in ("path", "url", "revision"):
            if item[field_name] != expected[field_name]:
                raise BuildError(
                    f"manifest pin {name!r} {field_name} mismatch: "
                    f"expected {expected[field_name]!r}, found {item[field_name]!r}"
                )
        validate_pin_revision(item["revision"], label=f"manifest pin {name}")
    if pins["newfon"]["revision"] != newfon_revision:
        raise BuildError("manifest newfon_revision does not match pins.newfon.revision")
    if manifest.get("tags") != ["newfon"]:
        raise BuildError(
            f"manifest tags must be ['newfon'], found {manifest.get('tags')!r}"
        )

    tools = manifest.get("tools")
    expected_tool_keys = {name for name, _args in _TOOL_PROBES}
    if not isinstance(tools, dict) or set(tools) != expected_tool_keys:
        found = sorted(tools) if isinstance(tools, dict) else tools
        raise BuildError(
            "manifest tools must list exactly the probed toolchain entries: "
            f"expected {sorted(expected_tool_keys)}, found {found!r}"
        )
    for name, value in tools.items():
        if not isinstance(value, str) or not value:
            raise BuildError(f"manifest tool version for {name!r} must be a non-empty string")
    c_compiler = manifest.get("c_compiler")
    if not isinstance(c_compiler, str) or c_compiler != tools["cc"]:
        raise BuildError(
            f"manifest c_compiler {c_compiler!r} does not match tools.cc {tools['cc']!r}"
        )
    go_version = manifest.get("go_version")
    if not isinstance(go_version, str) or go_version != tools["go"]:
        raise BuildError(
            f"manifest go_version {go_version!r} does not match tools.go {tools['go']!r}"
        )

    build_meta = manifest.get("build")
    if not isinstance(build_meta, dict) or set(build_meta) != {
        "race",
        "asan",
        "skip_tests",
        "keep_tools",
        "source_date_epoch",
    }:
        raise BuildError(
            "manifest build must contain exactly race, asan, skip_tests, "
            "keep_tools and source_date_epoch"
        )
    for key in ("race", "asan", "skip_tests", "keep_tools"):
        _require_manifest_bool(build_meta[key], f"build.{key}")
    epoch = build_meta["source_date_epoch"]
    if isinstance(epoch, bool) or not isinstance(epoch, int) or epoch < 0:
        raise BuildError("manifest build.source_date_epoch must be a non-negative integer")
    keep_tools = build_meta["keep_tools"]
    assert isinstance(keep_tools, bool)
    if keep_tools and LEXHOLDER_BIN not in entries:
        raise BuildError(
            f"manifest build.keep_tools is true but {LEXHOLDER_BIN} is missing "
            "from manifest files"
        )
    if not keep_tools and LEXHOLDER_BIN in entries:
        raise BuildError(
            f"manifest lists optional tool {LEXHOLDER_BIN} but build.keep_tools is false"
        )

    patches = manifest.get("patches")
    if not isinstance(patches, list) or not patches:
        raise BuildError("manifest patches must be a non-empty list")
    patch_prefix = PATCH_DIR_REL.as_posix().rstrip("/") + "/"
    seen_patch_paths: set[str] = set()
    for item in patches:
        if not isinstance(item, dict) or set(item) != {"path", "sha256"}:
            raise BuildError("manifest patch entries must have exactly path and sha256")
        rel = item["path"]
        digest = item["sha256"]
        if not isinstance(rel, str) or not rel:
            raise BuildError("manifest patch path must be a non-empty string")
        pure = PurePosixPath(rel)
        if (
            pure.is_absolute()
            or ".." in pure.parts
            or rel.startswith("./")
            or not rel.startswith(patch_prefix)
            or not rel.endswith(".patch")
        ):
            raise BuildError(f"invalid manifest patch path: {rel!r}")
        if rel in seen_patch_paths:
            raise BuildError(f"duplicate manifest patch path: {rel}")
        if not isinstance(digest, str) or not _SHA256_RE.fullmatch(digest):
            raise BuildError(f"invalid patch sha256 for {rel} in manifest")
        seen_patch_paths.add(rel)
    if repo_root is not None:
        expected_patches = [
            {"path": patch.rel_path, "sha256": patch.sha256}
            for patch in discover_patches(Path(repo_root))
        ]
        if patches != expected_patches:
            raise BuildError(
                "manifest patch list does not match tracked patch files: "
                f"expected {expected_patches!r}, found {patches!r}"
            )

    rulex_db = manifest.get("rulex_db")
    if rulex_db is None:
        if RULEX_DB in entries:
            raise BuildError(
                "manifest lists rulex.db but is missing rulex_db metadata"
            )
    else:
        if not isinstance(rulex_db, dict) or set(rulex_db) != {"path", "sha256", "bytes"}:
            raise BuildError("manifest rulex_db must contain exactly path, sha256 and bytes")
        if RULEX_DB not in entries:
            raise BuildError(
                "manifest rulex_db metadata requires a rulex.db files entry"
            )
        if rulex_db["path"] != RULEX_DB:
            raise BuildError(
                f"manifest rulex_db.path must be {RULEX_DB!r}, found {rulex_db['path']!r}"
            )
        db_hash, _db_mode = entries[RULEX_DB]
        if rulex_db["sha256"] != db_hash:
            raise BuildError("manifest rulex_db.sha256 does not match files entry for rulex.db")
        db_bytes = rulex_db["bytes"]
        if isinstance(db_bytes, bool) or not isinstance(db_bytes, int) or db_bytes <= 0:
            raise BuildError("manifest rulex_db.bytes must be a positive integer")
        actual_db_bytes = (bundle_root / RULEX_DB).stat().st_size
        if db_bytes != actual_db_bytes:
            raise BuildError(
                f"manifest rulex_db.bytes {db_bytes} does not match rulex.db size "
                f"{actual_db_bytes}"
            )

    locale_entries = [rel for rel in entries if rel == "locale" or rel.startswith("locale/")]
    if "locale" not in manifest:
        if locale_entries:
            raise BuildError(
                "manifest lists locale files but is missing locale metadata: "
                + ", ".join(sorted(locale_entries))
            )
        for rel, expected_mode in _EXPECTED_BUNDLE_MODES.items():
            if rel in entries and entries[rel][1] != expected_mode:
                raise BuildError(
                    f"unexpected mode for {rel}: manifest {entries[rel][1]:04o}, "
                    f"expected {expected_mode:04o}"
                )
        for _rel_source, bundle_name in LICENSE_FILES:
            if bundle_name in entries and entries[bundle_name][1] != 0o644:
                raise BuildError(
                    f"unexpected mode for {bundle_name}: manifest "
                    f"{entries[bundle_name][1]:04o}, expected 0644"
                )
        return

    locale = manifest.get("locale")
    if not isinstance(locale, dict) or set(locale) != _LOCALE_METADATA_KEYS:
        raise BuildError(
            "manifest locale must contain exactly " + ", ".join(sorted(_LOCALE_METADATA_KEYS))
        )
    requested = locale["requested"]
    if not isinstance(requested, str) or not requested:
        raise BuildError("manifest locale.requested must be a non-empty string")
    bundled = _require_manifest_bool(locale["bundled"], "locale.bundled")
    system = _require_manifest_bool(locale["system"], "locale.system")
    available = _require_manifest_bool(locale["available"], "locale.available")
    verified = _require_manifest_bool(locale["verified"], "locale.verified")
    lexholder_fallback = _require_manifest_bool(
        locale["lexholder_fallback"], "locale.lexholder_fallback"
    )
    if available != (bundled or system):
        raise BuildError("manifest locale.available must equal bundled or system")
    system_charmap = locale["system_charmap"]
    if system_charmap is not None and (
        not isinstance(system_charmap, str) or not system_charmap
    ):
        raise BuildError("manifest locale.system_charmap must be null or a non-empty string")
    if system and system_charmap != EXPECTED_CHARMAP:
        raise BuildError(
            f"manifest locale.system is true but system_charmap is {system_charmap!r} "
            f"(expected {EXPECTED_CHARMAP!r})"
        )
    if not system and system_charmap == EXPECTED_CHARMAP:
        raise BuildError(
            f"manifest locale.system is false but system_charmap is {system_charmap!r}"
        )
    locale_prefix = f"locale/{LOCALE_NAME}"
    if bundled:
        if locale["source"] not in ("generated", "provided"):
            raise BuildError(
                "manifest locale.source must be 'generated' or 'provided' when bundled"
            )
        if locale["path"] != locale_prefix:
            raise BuildError(
                f"manifest locale.path must be {locale_prefix!r}, found {locale['path']!r}"
            )
        if verified is not True:
            raise BuildError("manifest locale.verified must be true when bundled")
        bundled_locale_files = [
            rel for rel in entries if rel.startswith(locale_prefix + "/")
        ]
        if not bundled_locale_files:
            raise BuildError(
                "manifest locale.bundled is true but no locale files are listed"
            )
        for rel in bundled_locale_files:
            if entries[rel][1] != 0o644:
                raise BuildError(
                    f"unexpected mode for locale file {rel}: {entries[rel][1]:04o} "
                    "(expected 0644)"
                )
    else:
        if locale["source"] is not None:
            raise BuildError("manifest locale.source must be null when not bundled")
        if locale["path"] is not None:
            raise BuildError("manifest locale.path must be null when not bundled")
        if verified is not False:
            raise BuildError("manifest locale.verified must be false when not bundled")
        if locale_entries:
            raise BuildError(
                "manifest lists locale files but locale.bundled is false: "
                + ", ".join(sorted(locale_entries))
            )
    lexholder_locale = locale["lexholder_locale"]
    if lexholder_fallback:
        if lexholder_locale != "C-fallback":
            raise BuildError(
                "manifest locale.lexholder_locale must be 'C-fallback' when "
                "lexholder_fallback is true"
            )
    elif lexholder_locale != LOCALE_CHARSET_NAME:
        raise BuildError(
            f"manifest locale.lexholder_locale must be {LOCALE_CHARSET_NAME!r} when "
            f"lexholder_fallback is false, found {lexholder_locale!r}"
        )

    for rel, expected_mode in _EXPECTED_BUNDLE_MODES.items():
        if rel in entries and entries[rel][1] != expected_mode:
            raise BuildError(
                f"unexpected mode for {rel}: manifest {entries[rel][1]:04o}, "
                f"expected {expected_mode:04o}"
            )
    for _rel_source, bundle_name in LICENSE_FILES:
        if bundle_name in entries and entries[bundle_name][1] != 0o644:
            raise BuildError(
                f"unexpected mode for {bundle_name}: manifest "
                f"{entries[bundle_name][1]:04o}, expected 0644"
            )


def validate_bundle(bundle_root: Path, *, repo_root: Path | None = REPO_ROOT) -> dict:
    """Validate bundle layout, permissions, hashes and manifest (installer-compatible)."""
    bundle_root = Path(bundle_root)
    if bundle_root.is_symlink() or not bundle_root.is_dir():
        raise BuildError(f"bundle is not a directory: {bundle_root}")
    root_mode = stat.S_IMODE(bundle_root.stat().st_mode)
    if root_mode & 0o022:
        raise BuildError(f"bundle directory is group/world writable: {root_mode:04o}")
    manifest_path = bundle_root / MANIFEST_NAME
    if manifest_path.is_symlink() or not manifest_path.is_file():
        raise BuildError(f"missing bundle manifest: {manifest_path}")
    manifest_mode = stat.S_IMODE(manifest_path.stat().st_mode)
    if manifest_mode != 0o644:
        raise BuildError(
            f"{MANIFEST_NAME} mode must be 0644, found {manifest_mode:04o}"
        )
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise BuildError(f"cannot parse {MANIFEST_NAME}: {exc}") from exc
    if not isinstance(manifest, dict):
        raise BuildError(f"{MANIFEST_NAME} must be a JSON object")
    if manifest.get("schema_version") != MANIFEST_SCHEMA_VERSION:
        raise BuildError(
            f"unexpected manifest schema_version: {manifest.get('schema_version')!r}"
        )
    files = manifest.get("files")
    if not isinstance(files, dict):
        raise BuildError(f"{MANIFEST_NAME} must contain a files mapping")
    entries: dict[str, tuple[str, int]] = {}
    for rel, meta in files.items():
        if not isinstance(rel, str) or not rel:
            raise BuildError(f"invalid manifest path: {rel!r}")
        pure = PurePosixPath(rel)
        if pure.is_absolute() or ".." in pure.parts or rel in ("manifest.json",):
            raise BuildError(f"unsafe manifest path: {rel!r}")
        if rel.startswith("./") or "/./" in rel or rel.endswith("/."):
            raise BuildError(f"non-canonical manifest path: {rel!r}")
        if not isinstance(meta, dict):
            raise BuildError(f"manifest entry for {rel} must be an object")
        digest = meta.get("sha256")
        if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-f]{64}", digest):
            raise BuildError(f"invalid sha256 for {rel} in manifest")
        if "mode" not in meta:
            raise BuildError(f"manifest entry for {rel} is missing mode")
        entries[rel] = (digest, _parse_manifest_mode(meta["mode"], rel))
    for required in REQUIRED_BUNDLE_FILES:
        if required not in entries:
            raise BuildError(f"required bundle file missing from manifest: {required}")

    for rel, (want_hash, want_mode) in entries.items():
        candidate = bundle_root / rel
        current = bundle_root
        for part in PurePosixPath(rel).parts:
            current = current / part
            if current.is_symlink():
                raise BuildError(f"symlink not allowed in bundle: {rel}")
        if not candidate.exists():
            raise BuildError(f"missing file listed in manifest: {rel}")
        st = candidate.stat()
        if not stat.S_ISREG(st.st_mode):
            raise BuildError(f"not a regular file in bundle: {rel}")
        actual_mode = stat.S_IMODE(st.st_mode)
        if actual_mode & 0o022:
            raise BuildError(f"{rel} is group/world writable (mode {actual_mode:04o})")
        if actual_mode != want_mode:
            raise BuildError(
                f"mode mismatch for {rel}: manifest {want_mode:04o}, file {actual_mode:04o}"
            )
        if st.st_size == 0 and rel in REQUIRED_BUNDLE_FILES:
            raise BuildError(f"required bundle file is empty: {rel}")
        if rel == LEXHOLDER_BIN and st.st_size == 0:
            raise BuildError(f"{LEXHOLDER_BIN} is empty: {rel}")
        if file_sha256(candidate) != want_hash:
            raise BuildError(f"sha256 mismatch for {rel}")
    if not (entries[PLUGIN_BIN][1] & 0o111):
        raise BuildError(f"{PLUGIN_BIN} must be executable")

    seen: set[str] = set()
    for dirpath, dirnames, filenames in os.walk(bundle_root, followlinks=False):
        for name in list(dirnames):
            candidate = Path(dirpath) / name
            if candidate.is_symlink():
                rel = candidate.relative_to(bundle_root).as_posix()
                raise BuildError(f"symlink not allowed in bundle: {rel}")
            mode = stat.S_IMODE(candidate.stat().st_mode)
            if mode & 0o022:
                raise BuildError(
                    f"bundle directory is group/world writable: {candidate.relative_to(bundle_root).as_posix()} ({mode:04o})"
                )
        for name in filenames:
            candidate = Path(dirpath) / name
            rel = candidate.relative_to(bundle_root).as_posix()
            if candidate.is_symlink():
                raise BuildError(f"symlink not allowed in bundle: {rel}")
            st = candidate.lstat()
            if not stat.S_ISREG(st.st_mode):
                raise BuildError(f"non-regular file in bundle: {rel}")
            if rel == MANIFEST_NAME:
                continue
            if rel not in entries:
                raise BuildError(f"file not listed in manifest: {rel}")
            seen.add(rel)
    missing_from_disk = set(entries) - seen
    if missing_from_disk:
        raise BuildError(
            "manifest lists files missing from bundle: " + ", ".join(sorted(missing_from_disk))
        )
    licenses = [p for p in bundle_root.iterdir() if p.name.endswith("-LICENSE.txt")]
    if not licenses:
        raise BuildError("bundle contains no *-LICENSE.txt license files")
    for license_path in licenses:
        if license_path.is_symlink() or not license_path.is_file():
            raise BuildError(f"license entry is not a regular file: {license_path.name}")
        rel = license_path.relative_to(bundle_root).as_posix()
        if rel not in entries:
            raise BuildError(f"license file not listed in manifest: {license_path.name}")
        if license_path.stat().st_size == 0:
            raise BuildError(f"license file is empty: {license_path.name}")
        if entries[rel][1] != 0o644:
            raise BuildError(
                f"unexpected mode for {license_path.name}: manifest "
                f"{entries[rel][1]:04o}, expected 0644"
            )
    _validate_manifest_metadata(
        manifest, entries, bundle_root, repo_root=repo_root
    )
    return manifest


def assemble_bundle(
    bundle_root: Path,
    *,
    plugin: Path,
    rulex_library: Path,
    database: Path | None = None,
    lexholder: Path | None = None,
    stage_root: Path,
    repo_root: Path,
    locale_info: LocaleInfo | None = None,
    with_data: bool = False,
    keep_tools: bool = False,
    metadata: Mapping[str, object],
    tools: Toolchain,
    env: Mapping[str, str],
    example_config: bytes,
) -> dict:
    """Populate a fresh bundle staging directory and write its manifest.

    The default bundle is binary-only (plugin, lib/librulexdb-newfon.so.2,
    licenses and example config).  Data assets (rulex.db and locale/) are
    included only with ``with_data=True`` for manual/legacy installs; the
    catalog ships them as the separate newfon-rulex-data asset.
    """
    bundle_root = Path(bundle_root)
    os.chmod(bundle_root, 0o755)
    _copy_regular_file(plugin, bundle_root / PLUGIN_BIN, 0o755, what="Newfon plugin")
    lib_dir = bundle_root / RULEX_LIB_DIR
    lib_dir.mkdir(mode=0o755)
    os.chmod(lib_dir, 0o755)
    _copy_regular_file(rulex_library, bundle_root / RULEX_LIB_REL, 0o644, what=RULEX_LIB)

    _write_regular_bytes(
        example_config,
        bundle_root / EXAMPLE_CONFIG,
        0o644,
        what="example config",
    )

    for rel_source, bundle_name in LICENSE_FILES:
        source = Path(stage_root) / rel_source
        _copy_regular_file(source, bundle_root / bundle_name, 0o644, what=f"license {rel_source}")

    if with_data and database is not None:
        _copy_regular_file(database, bundle_root / RULEX_DB, 0o644, what=RULEX_DB)

    if keep_tools:
        if lexholder is None:
            raise BuildError(f"keep_tools requested but {LEXHOLDER_BIN} was not built")
        _copy_regular_file(lexholder, bundle_root / LEXHOLDER_BIN, 0o755, what=LEXHOLDER_BIN)

    if with_data and locale_info is not None and locale_info.bundled:
        if locale_info.canonical_dir is None:
            raise BuildError("bundled locale metadata has no canonical directory")
        locale_root = bundle_root / "locale"
        os.makedirs(locale_root, mode=0o755, exist_ok=True)
        os.chmod(locale_root, 0o755)
        copy_locale_tree(locale_info.canonical_dir, locale_root / LOCALE_NAME)

    assert_no_symlinks(bundle_root)
    _check_bundle_linkage(bundle_root, tools=tools, env=env)

    manifest_meta = dict(metadata)
    if with_data and database is not None:
        db_path = bundle_root / RULEX_DB
        db_stat = db_path.stat()
        manifest_meta["rulex_db"] = {
            "path": RULEX_DB,
            "sha256": file_sha256(db_path),
            "bytes": db_stat.st_size,
        }
    if with_data and locale_info is not None:
        manifest_meta["locale"] = {
            "requested": locale_info.requested,
            "bundled": locale_info.bundled,
            "source": locale_info.source,
            "system": locale_info.system_available,
            "system_charmap": locale_info.system_charmap,
            "available": locale_info.available,
            "path": f"locale/{LOCALE_NAME}" if locale_info.bundled else None,
            "verified": locale_info.verified,
            "lexholder_locale": locale_info.lexholder_locale,
            "lexholder_fallback": locale_info.lexholder_fallback,
        }
    write_manifest(bundle_root, manifest_meta)
    return validate_bundle(bundle_root, repo_root=repo_root)

# ---------------------------------------------------------------------------
# Build orchestration
# ---------------------------------------------------------------------------


@dataclass
class StagedSources:
    root: Path
    top_repo: Path
    patches: list[dict[str, str]]
    local_checkout: Path | None = None


def _prepare_sources(
    newfon_arg: Path | None,
    *,
    repo_root: Path,
    work_root: Path,
    env: Mapping[str, str],
) -> StagedSources:
    if newfon_arg is not None:
        local = _absolute(newfon_arg)
        verify_checkout(local)
        top_repo = local
        sub_repos: list[tuple[str, Path]] = [
            (pin.path, local / pin.path) for pin in SUB_PINS
        ]
        local_checkout = local
    else:
        sources = work_root / "sources"
        top_repo = clone_pinned(TOP_PIN.url, TOP_PIN.revision, sources / TOP_PIN.slug, env=env)
        _verify_pin(TOP_PIN, top_repo)
        sub_repos = []
        for pin in SUB_PINS:
            repo = clone_pinned(pin.url, pin.revision, sources / pin.slug, env=env)
            _verify_pin(pin, repo)
            sub_repos.append((pin.path, repo))
        local_checkout = None

    stage_root = work_root / "stage" / "newfon"
    stage_sources(top_repo, sub_repos, stage_root)
    patches = discover_patches(repo_root)
    if not patches:
        raise BuildError(
            f"no *.patch files found in {repo_root / PATCH_DIR_REL}; "
            "the tracked Rulex bounds patch is required"
        )
    patch_records = apply_patches(stage_root, patches)
    return StagedSources(
        root=stage_root,
        top_repo=top_repo,
        patches=patch_records,
        local_checkout=local_checkout,
    )


def _build_metadata(
    *,
    repo_root: Path,
    tools: Toolchain,
    epoch: int,
    patch_records: Sequence[Mapping[str, str]],
    race: bool,
    asan: bool,
    skip_tests: bool,
    keep_tools: bool,
) -> dict[str, object]:
    versions = dict(tools.versions)
    pins = pins_metadata()
    return {
        "schema_version": MANIFEST_SCHEMA_VERSION,
        "engine": "newfon",
        "plugin_version": _detect_plugin_version(repo_root),
        "newfon_revision": NEWFON_REVISION,
        "pins": pins,
        "tags": ["newfon"],
        "c_compiler": versions.get("cc", "unknown"),
        "go_version": versions.get("go", "unknown"),
        "tools": versions,
        "build": {
            "race": bool(race),
            "asan": bool(asan),
            "skip_tests": bool(skip_tests),
            "keep_tools": bool(keep_tools),
            "source_date_epoch": epoch,
        },
        "patches": [dict(item) for item in patch_records],
    }


def build(
    newfon: Path | str | None,
    out: Path | str,
    *,
    work_dir: Path | str | None = None,
    race: bool = False,
    asan: bool = False,
    locale: str | Path = "auto",
    require_locale: bool = False,
    with_data: bool = False,
    skip_tests: bool = False,
    keep_tools: bool = False,
    arch: str | None = None,
    repo_root: Path | str | None = None,
) -> Path:
    """Build the Newfon bundle into *out* (absent or empty) and return it."""
    if not sys.platform.startswith("linux"):
        raise BuildError("the Newfon/Rulex bundle can only be built on Linux")
    repo_root_path = _absolute(repo_root if repo_root is not None else REPO_ROOT)
    if not (repo_root_path / "go.mod").is_file():
        raise BuildError(f"not a voicego checkout (missing go.mod): {repo_root_path}")

    out_path = validate_out_dir(out)
    if work_dir is not None:
        work_candidate = _absolute(work_dir)
        try:
            out_relative = out_path.relative_to(work_candidate)
        except ValueError:
            out_relative = None
        if out_relative is not None:
            raise BuildError("--out must not be inside --work-dir")

    locale_arg_text = os.fspath(locale)
    provided_locale: Path | None = None
    if not with_data:
        if require_locale:
            raise BuildError("--require-locale requires --with-data")
        if locale_arg_text not in ("auto", "none"):
            raise BuildError("--locale DIR requires --with-data")
        if keep_tools:
            raise BuildError("--keep-tools requires --with-data")
    if locale_arg_text not in ("auto", "none"):
        provided_locale = _validate_provided_locale_path(locale_arg_text)

    # Read the bundled template directly from the checkout so it always matches
    # the source tree being built, before requiring other build tools.
    example_config = read_worktree_example_config(repo_root_path)
    # Verify a local checkout before requiring the compiler/Go toolchain so pin
    # errors are reported without waiting on or needing unrelated tools.
    require_tool("git", "source verification, archive staging and patch application")
    if newfon is not None:
        verify_checkout(_absolute(newfon))

    tools = check_toolchain()

    final_stage: Path | None = None
    try:
        with work_directory(Path(work_dir) if work_dir is not None else None, repo_root_path) as work_root:
            tmp_dir = work_root / "tmp"
            env = _build_env(None, tmp_dir)

            staged = _prepare_sources(
                Path(newfon) if newfon is not None else None,
                repo_root=repo_root_path,
                work_root=work_root,
                env=env,
            )

            epoch = source_date_epoch(staged.top_repo, env=env)
            env = _build_env(epoch, tmp_dir)

            locale_info: LocaleInfo | None = None
            lexholder: Path | None = None
            database: Path | None = None
            if with_data:
                locale_info = prepare_locale(
                    locale_arg_text,
                    provided_locale,
                    work_root,
                    tools=tools,
                    env=env,
                    require_locale=require_locale,
                )

            stage_root = staged.root
            build_dir = work_root / "build"
            prefix_flags = _prefix_flags(work_root, stage_root, build_dir)

            _compile_core(
                stage_root,
                build_dir,
                tools=tools,
                env=env,
                prefix_flags=prefix_flags,
            )
            rulex_library = _compile_rulex_library(
                stage_root,
                build_dir,
                tools=tools,
                env=env,
                prefix_flags=prefix_flags,
            )
            if with_data:
                assert locale_info is not None
                lex_locale_parent, lex_locale_error = _prepare_lexholder_locale(
                    locale_info, work_root, tools=tools, env=env
                )
                if lex_locale_error is not None:
                    locale_info.lexholder_fallback = True
                    locale_info.lexholder_locale = "C-fallback"
                    print(
                        "build.py: locale: Rulex lexholder ru_RU.koi8r locale is "
                        f"unavailable ({lex_locale_error}); using the verified C-locale "
                        "fallback (pinned datasets have no uppercase bytes)",
                        file=sys.stderr,
                    )
                else:
                    locale_info.lexholder_locale = LOCALE_CHARSET_NAME
                lexholder = _compile_lexholder(
                    stage_root,
                    build_dir,
                    tools=tools,
                    env=env,
                    prefix_flags=prefix_flags,
                    locale_fallback=locale_info.lexholder_fallback,
                )
                database = _generate_rulex_db(
                    stage_root,
                    build_dir,
                    lexholder,
                    lex_locale_parent=lex_locale_parent,
                    env=env,
                )

            if asan and not skip_tests:
                _run_asan_harness(repo_root_path, stage_root, env=env)

            go_env = _go_env(
                env,
                tools=tools,
                stage_root=stage_root,
                build_dir=build_dir,
                database=database,
                locale_info=locale_info,
            )
            if not skip_tests:
                _run_native_go_tests(repo_root_path, go_env, tools=tools, race=race)

            plugin = _build_plugin(
                repo_root_path,
                build_dir,
                go_env,
                tools=tools,
            )
            bundle_arch = resolve_target_arch(arch, plugin)

            metadata = _build_metadata(
                repo_root=repo_root_path,
                tools=tools,
                epoch=epoch,
                patch_records=staged.patches,
                race=race,
                asan=asan,
                skip_tests=skip_tests,
                keep_tools=keep_tools,
            )

            out_path.parent.mkdir(parents=True, exist_ok=True)
            final_stage = Path(
                tempfile.mkdtemp(
                    prefix=f".{out_path.name}.newfon-stage-",
                    dir=out_path.parent,
                )
            )
            assemble_bundle(
                final_stage,
                plugin=plugin,
                rulex_library=rulex_library,
                database=database,
                lexholder=lexholder,
                stage_root=stage_root,
                repo_root=repo_root_path,
                locale_info=locale_info,
                with_data=with_data,
                keep_tools=keep_tools,
                metadata=metadata,
                tools=tools,
                env=env,
                example_config=example_config,
            )
            # Audit the assembled tree before publishing so a violation leaves
            # no bundle and no sidecar behind.
            try:
                report, host_requirements = native.audit_bundle_or_raise(
                    final_stage,
                    "newfon",
                    arch=bundle_arch,
                    readelf=tools.readelf_path,
                    ldd=tools.ldd_path,
                )
            except native.BundleError as exc:
                raise BuildError(str(exc)) from exc
            finalize_bundle(final_stage, out_path)
            final_stage = None
            native.write_audit_sidecars(
                report,
                host_requirements,
                sidecar_path=out_path.parent / native.sidecar_name("newfon"),
                report_path=out_path.parent / native.report_name("newfon"),
            )
            return out_path
    except BuildError:
        if final_stage is not None and final_stage.exists():
            shutil.rmtree(final_stage, ignore_errors=True)
        raise
    except Exception:
        if final_stage is not None and final_stage.exists():
            shutil.rmtree(final_stage, ignore_errors=True)
        raise


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument(
        "--newfon",
        type=Path,
        default=None,
        metavar="PATH",
        help="pinned local Newfon checkout with initialized submodules; "
        "when omitted the pinned upstream Newfon and submodules are cloned into "
        "the work directory (network required; exact revisions verified)",
    )
    parser.add_argument(
        "--out",
        type=Path,
        required=True,
        metavar="DIR",
        help="bundle output directory; must be absent or empty and is populated atomically",
    )
    parser.add_argument(
        "--work-dir",
        type=Path,
        default=None,
        metavar="DIR",
        help="persistent scratch work directory (default: temporary directory under build/)",
    )
    parser.add_argument(
        "--race",
        action="store_true",
        help="run native Go tests with the race detector",
    )
    parser.add_argument(
        "--asan",
        action="store_true",
        help="run the Rulex C ASan/UBSan bounds harness (rulex_ctest.sh) against "
        "the staged patched sources (skipped by --skip-tests)",
    )
    parser.add_argument(
        "--locale",
        default="auto",
        metavar="auto|none|DIR",
        help="bundled ru_RU.KOI8-R locale: auto attempts localedef --no-archive, "
        "none omits it, or DIR copies an existing ru_RU.KOI8-R locale tree "
        "(default: auto)",
    )
    parser.add_argument(
        "--require-locale",
        action="store_true",
        help="with --with-data: fail unless ru_RU.KOI8-R is bundled or "
        "available system-wide",
    )
    parser.add_argument(
        "--with-data",
        action="store_true",
        help="include rulex.db and locale/ in the bundle for manual/legacy "
        "installs (the default bundle is binary-only; catalog data ships as "
        "the separate newfon-rulex-data asset)",
    )
    parser.add_argument(
        "--skip-tests",
        action="store_true",
        help="skip native Go tests and the ASan harness",
    )
    parser.add_argument(
        "--keep-tools",
        action="store_true",
        help="keep lexholder-ru in the bundle",
    )
    parser.add_argument(
        "--arch",
        default=None,
        choices=_SUPPORTED_TARGET_ARCHES,
        help="target architecture (default: auto-detect from the built "
        "voicego-engine-newfon ELF header)",
    )
    return parser


def main(argv: Sequence[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        out = build(
            args.newfon,
            args.out,
            work_dir=args.work_dir,
            race=args.race,
            asan=args.asan,
            locale=args.locale,
            require_locale=args.require_locale,
            with_data=args.with_data,
            skip_tests=args.skip_tests,
            keep_tools=args.keep_tools,
            arch=args.arch,
        )
    except BuildError as exc:
        print(f"build.py: error: {exc}", file=sys.stderr)
        return 1
    print(out / PLUGIN_BIN)
    return 0


if __name__ == "__main__":
    sys.exit(main())
