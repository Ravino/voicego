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

``configure()`` sets both ``tempfile.tempdir`` and ``TMPDIR`` so subprocesses
inherit the same root. Call it at import time from tests and helpers that use
``tempfile`` with an implicit directory.
"""
from __future__ import annotations

import os
import tempfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
PROJECT_TMP_ROOT = REPO_ROOT / "tmp"
PY_TMP_ROOT = PROJECT_TMP_ROOT / ".py"


def _within(path: Path, root: Path) -> bool:
    try:
        path.resolve().relative_to(root.resolve())
        return True
    except (OSError, ValueError):
        return False


def tmp_root() -> Path:
    """Return (creating if needed) the active project scratch root."""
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
    root.mkdir(parents=True, exist_ok=True, mode=0o700)
    return root


def configure() -> Path:
    """Point Python ``tempfile`` and child-process ``TMPDIR`` at tmp_root()."""
    root = tmp_root()
    tempfile.tempdir = str(root)
    os.environ["TMPDIR"] = str(root)
    return root
