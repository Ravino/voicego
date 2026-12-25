#!/usr/bin/env python3
"""Project-local temporary directory defaults for voicego scripts/tests.

All Python scratch and ``tempfile`` defaults resolve under the repo-local temp
root (``<repo>/tmp``) instead of root ``/tmp`` or ``$XDG_RUNTIME_DIR``.

Override precedence:
  1. an explicit per-run ``TMPDIR`` located inside ``TEST_TMP_ROOT`` /
     ``VOICEGO_TEST_TMP_ROOT`` (how ``scripts/with_test_tmp.sh`` works);
  2. ``TEST_TMP_ROOT`` (documented override) or ``VOICEGO_TEST_TMP_ROOT``;
  3. an explicit ``TMPDIR`` from the caller;
  4. ``<repo>/tmp/.py`` (dot-directory so Go's ``./...`` never scans it).

Every candidate root is checked with the same ancestor-chain rule as
``scripts/lib/safe_test_path.sh`` / ``scripts/with_test_tmp.sh``: existing
components must be owned by the current user or root and must not be
group/world-writable (a root-owned sticky directory such as ``/tmp`` is
tolerated only as a strict ancestor).  Unsafe roots fail closed with
``UnsafeTmpRootError`` instead of silently writing outside ``<repo>/tmp``.

Missing roots are created owner-only (0700) without changing permissions of
existing directories.  Creating a root directly under a shared root-owned
sticky ancestor (for example a missing ``/tmp/<name>``) is refused; create
such an override beforehand with mode 0700 (as CI/``with_test_tmp.sh`` do).

``configure()`` sets both ``tempfile.tempdir`` and ``TMPDIR`` so subprocesses
inherit the same root. Call it at import time from tests and helpers that use
``tempfile`` with an implicit directory.
"""
from __future__ import annotations

import os
import stat
import tempfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
PROJECT_TMP_ROOT = REPO_ROOT / "tmp"
PY_TMP_ROOT = PROJECT_TMP_ROOT / ".py"


class UnsafeTmpRootError(RuntimeError):
    """Raised when the selected scratch root fails the safe-path guard."""


def _within(path: Path, root: Path) -> bool:
    try:
        path.resolve().relative_to(root.resolve())
        return True
    except (OSError, ValueError):
        return False


def _nearest_existing(path: Path) -> Path:
    current = path
    while not os.path.lexists(current):
        parent = current.parent
        if parent == current:
            break
        current = parent
    return current


def _canonical(path: Path) -> Path:
    return Path(os.path.realpath(os.path.abspath(os.fspath(path))))


def _check_safe_path(path: Path) -> tuple[bool, str, Path]:
    """Mirror scripts/lib/safe_test_path.sh vg_safe_path across realpath."""
    canon = _canonical(path)
    if canon == Path("/"):
        return False, "refusing the filesystem root", canon
    euid = os.geteuid()
    parts = [part for part in canon.parts if part not in ("/", "")]
    prefix = Path("/")
    last = len(parts) - 1
    seen_missing = False
    for index, part in enumerate(parts):
        prefix = prefix / part
        if seen_missing:
            continue
        try:
            st = os.stat(prefix)
        except FileNotFoundError:
            seen_missing = True
            continue
        except OSError as exc:
            return False, f"cannot stat {prefix}: {exc}", canon
        if not stat.S_ISDIR(st.st_mode):
            return False, f"{prefix} is not a directory", canon
        owner = st.st_uid
        mode = stat.S_IMODE(st.st_mode)
        if owner not in (euid, 0):
            return False, f"{prefix} is not owned by the current user or root", canon
        if mode & 0o022:
            shared_sticky = (
                index != last
                and owner == 0
                and bool(mode & stat.S_ISVTX)
            )
            if not shared_sticky:
                return False, f"{prefix} is group/world-writable", canon
        if index == last and owner != euid:
            return False, f"{prefix} is not owned by the current user", canon
    return True, "", canon


def _validate_root(candidate: Path) -> Path:
    safe, reason, canon = _check_safe_path(candidate)
    if not safe:
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate} is not usable: {reason}. "
            "Use a user-owned directory not writable by group/other under the "
            "repo tmp/ root, or set TEST_TMP_ROOT to a short safe user-owned "
            "0700 path."
        )
    if canon == REPO_ROOT.resolve():
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate} resolves to the repository root; "
            "use a dedicated user-owned 0700 directory instead."
        )
    if os.path.lexists(canon):
        if not (os.access(canon, os.W_OK | os.X_OK)):
            raise UnsafeTmpRootError(
                f"FATAL: scratch root {candidate} is not writable/searchable."
            )
        return canon

    existing = _nearest_existing(canon)
    try:
        st = os.stat(existing)
    except OSError as exc:
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate}: cannot inspect {existing}: {exc}"
        ) from exc
    if not stat.S_ISDIR(st.st_mode):
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate}: nearest existing path {existing} "
            "is not a directory."
        )
    if not os.access(existing, os.W_OK | os.X_OK):
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate}: nearest existing component "
            f"{existing} is not writable/searchable."
        )
    if st.st_uid != os.geteuid():
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate} would be created under shared "
            f"directory {existing}; create it beforehand with mode 0700 or pick "
            "a root under <repo>/tmp or a user-owned TEST_TMP_ROOT."
        )
    # Create each missing component owner-only without changing existing dirs.
    missing: list[Path] = []
    cur = canon
    while not os.path.lexists(cur):
        missing.append(cur)
        parent = cur.parent
        if parent == cur:
            break
        cur = parent
    for component in reversed(missing):
        try:
            os.mkdir(component, 0o700)
        except FileExistsError:
            pass
        except OSError as exc:
            raise UnsafeTmpRootError(
                f"FATAL: cannot create scratch root component {component}: {exc}"
            ) from exc
        try:
            os.chmod(component, 0o700)
        except OSError as exc:
            raise UnsafeTmpRootError(
                f"FATAL: cannot set mode on scratch root component {component}: {exc}"
            ) from exc
    safe, reason, canon = _check_safe_path(candidate)
    if not safe:
        raise UnsafeTmpRootError(
            f"FATAL: scratch root {candidate} is unsafe after creation: {reason}."
        )
    return canon


def tmp_root() -> Path:
    """Return (creating if needed, owner-only) the active project scratch root."""
    explicit = os.environ.get("TEST_TMP_ROOT") or os.environ.get("VOICEGO_TEST_TMP_ROOT")
    tmpdir = os.environ.get("TMPDIR")
    if tmpdir and explicit and _within(Path(tmpdir), Path(explicit)):
        root = Path(tmpdir)
    elif explicit:
        root = Path(explicit)
    elif tmpdir:
        root = Path(tmpdir)
    else:
        root = PY_TMP_ROOT
    return _validate_root(root)


def configure() -> Path:
    """Point Python ``tempfile`` and child-process ``TMPDIR`` at tmp_root()."""
    root = tmp_root()
    tempfile.tempdir = str(root)
    os.environ["TMPDIR"] = str(root)
    return root
