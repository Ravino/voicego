#!/usr/bin/env python3
"""Tests for scripts/vg_tmp.py safe scratch-root guard and related defaults."""
from __future__ import annotations

import contextlib
import importlib.util
import os
import shutil
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

E2E_DIR = REPO_ROOT / "tests" / "e2e"
if str(E2E_DIR) not in sys.path:
    sys.path.insert(0, str(E2E_DIR))
import lib as e2e_lib  # noqa: E402


def _load_build_bundle():
    path = REPO_ROOT / "cmd" / "voicego-engine-piper" / "build_bundle.py"
    spec = importlib.util.spec_from_file_location("piper_build_bundle", path)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@contextlib.contextmanager
def _clean_tmp_env(**overrides: str):
    keys = ("TMPDIR", "TEST_TMP_ROOT", "VOICEGO_TEST_TMP_ROOT")
    saved = {key: os.environ.get(key) for key in keys}
    try:
        for key in keys:
            os.environ.pop(key, None)
        for key, value in overrides.items():
            os.environ[key] = value
        yield
    finally:
        for key, value in saved.items():
            if value is None:
                os.environ.pop(key, None)
            else:
                os.environ[key] = value


class VgTmpGuardTest(unittest.TestCase):
    def setUp(self) -> None:
        vg_tmp.PY_TMP_ROOT.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.scratch = Path(tempfile.mkdtemp(prefix="vg-tmp-test-", dir=vg_tmp.PY_TMP_ROOT))
        self.addCleanup(shutil.rmtree, self.scratch, True)

    def test_tmpdir_root_fails_closed(self) -> None:
        with _clean_tmp_env(TMPDIR="/tmp"):
            with self.assertRaises(vg_tmp.UnsafeTmpRootError) as ctx:
                vg_tmp.tmp_root()
        self.assertIn("/tmp", str(ctx.exception))
        self.assertIn("not usable", str(ctx.exception))

    def test_missing_override_under_shared_dir_fails_without_creating(self) -> None:
        candidate = Path(f"/tmp/vg-tmp-unsafe-test-{os.getpid()}")
        self.assertFalse(candidate.exists())
        with _clean_tmp_env(TEST_TMP_ROOT=str(candidate)):
            with self.assertRaises(vg_tmp.UnsafeTmpRootError) as ctx:
                vg_tmp.tmp_root()
        self.assertIn("shared directory", str(ctx.exception))
        self.assertFalse(candidate.exists())

    def test_existing_world_writable_root_rejected(self) -> None:
        bad = self.scratch / "bad"
        bad.mkdir(mode=0o700)
        os.chmod(bad, 0o777)
        self.addCleanup(os.chmod, bad, 0o700)
        with _clean_tmp_env(TEST_TMP_ROOT=str(bad)):
            with self.assertRaises(vg_tmp.UnsafeTmpRootError) as ctx:
                vg_tmp.tmp_root()
        self.assertIn("group/world-writable", str(ctx.exception))

    def test_missing_safe_root_created_owner_only(self) -> None:
        candidate = self.scratch / "nested" / "root"
        with _clean_tmp_env(TEST_TMP_ROOT=str(candidate)):
            root = vg_tmp.tmp_root()
        self.assertEqual(root, candidate.resolve())
        self.assertEqual(stat.S_IMODE(candidate.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(candidate.parent.stat().st_mode), 0o700)

    def test_existing_safe_root_permissions_preserved(self) -> None:
        existing = self.scratch / "existing"
        existing.mkdir(mode=0o750)
        os.chmod(existing, 0o750)
        with _clean_tmp_env(TEST_TMP_ROOT=str(existing)):
            root = vg_tmp.tmp_root()
        self.assertEqual(root, existing.resolve())
        self.assertEqual(stat.S_IMODE(existing.stat().st_mode), 0o750)

    def test_per_run_tmpdir_inside_override_selected(self) -> None:
        base = self.scratch / "base"
        base.mkdir(mode=0o700)
        run = base / "run"
        with _clean_tmp_env(TEST_TMP_ROOT=str(base), TMPDIR=str(run)):
            root = vg_tmp.tmp_root()
        self.assertEqual(root, run.resolve())
        self.assertEqual(stat.S_IMODE(run.stat().st_mode), 0o700)

    def test_configure_points_tempfile_and_tmpdir_at_root(self) -> None:
        root = self.scratch / "configured"
        saved_tempdir = tempfile.tempdir
        saved_tmpdir = os.environ.get("TMPDIR")
        try:
            with _clean_tmp_env(TEST_TMP_ROOT=str(root)):
                got = vg_tmp.configure()
                self.assertEqual(got, root.resolve())
                self.assertEqual(tempfile.tempdir, str(root.resolve()))
                self.assertEqual(os.environ.get("TMPDIR"), str(root.resolve()))
        finally:
            tempfile.tempdir = saved_tempdir
            if saved_tmpdir is None:
                os.environ.pop("TMPDIR", None)
            else:
                os.environ["TMPDIR"] = saved_tmpdir


class DefaultsTest(unittest.TestCase):
    def setUp(self) -> None:
        vg_tmp.PY_TMP_ROOT.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.scratch = Path(tempfile.mkdtemp(prefix="vg-tmp-defaults-", dir=vg_tmp.PY_TMP_ROOT))
        self.addCleanup(shutil.rmtree, self.scratch, True)

    def test_piper_build_bundle_respects_tmpdir_and_defaults_to_project_tmp(self) -> None:
        builder = _load_build_bundle()
        override = self.scratch / "piper-tmp"
        override.mkdir(mode=0o700)
        with _clean_tmp_env(TMPDIR=str(override)):
            self.assertEqual(builder.default_tmp_dir(REPO_ROOT), override.resolve())
        with _clean_tmp_env():
            root = builder.default_tmp_dir(REPO_ROOT)
        self.assertEqual(root, vg_tmp.PY_TMP_ROOT.resolve())
        with _clean_tmp_env(TMPDIR="/tmp"):
            with self.assertRaises(vg_tmp.UnsafeTmpRootError):
                builder.default_tmp_dir(REPO_ROOT)

    def test_e2e_scratch_base_defaults_to_project_tmp(self) -> None:
        fake_repo = self.scratch / "repo"
        fake_repo.mkdir(mode=0o700)
        fake_tmp = fake_repo / "tmp"
        fake_tmp.mkdir(mode=0o700)
        with _clean_tmp_env(), mock.patch.object(e2e_lib, "REPO_ROOT", fake_repo):
            self.assertEqual(e2e_lib.find_scratch_base(), fake_tmp)

    def test_e2e_scratch_base_keeps_explicit_override(self) -> None:
        fake_repo = self.scratch / "repo2"
        fake_repo.mkdir(mode=0o700)
        override = self.scratch / "e2e-override"
        override.mkdir(mode=0o700)
        with _clean_tmp_env(TEST_TMP_ROOT=str(override)), mock.patch.object(
            e2e_lib, "REPO_ROOT", fake_repo
        ):
            self.assertEqual(e2e_lib.find_scratch_base(), override)

    def test_e2e_scratch_base_fails_without_safe_candidate(self) -> None:
        with _clean_tmp_env(), mock.patch.object(
            e2e_lib, "is_safe_user_dir", return_value=False
        ):
            with self.assertRaises(SystemExit) as ctx:
                e2e_lib.find_scratch_base()
        self.assertIn("no safe user-owned scratch", str(ctx.exception))


if __name__ == "__main__":
    unittest.main()
