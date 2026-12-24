#!/usr/bin/env python3
"""Offline tests for scripts/build_newfon_data_asset.py.

Scratch data lives under the repository's build/ tree and is removed after
each test; no network or host data is touched.
"""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import shutil
import sys
import tarfile
import tempfile
import unittest

sys.dont_write_bytecode = True

HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parents[1]
SCRIPTS = REPO_ROOT / "scripts"
for path in (str(SCRIPTS), str(SCRIPTS)):
    if path not in sys.path:
        sys.path.insert(0, path)
import build_newfon_data_asset as builder  # noqa: E402
from data_asset_common import DataAssetError  # noqa: E402


class NewfonDataAssetTests(unittest.TestCase):
    def setUp(self) -> None:
        scratch = REPO_ROOT / "build"
        scratch.mkdir(parents=True, exist_ok=True)
        self.tmp = Path(tempfile.mkdtemp(prefix="newfon-data-test-", dir=scratch))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

    def _payload(self, root: Path) -> Path:
        (root / "locale" / "ru_RU.KOI8-R" / "LC_MESSAGES").mkdir(parents=True)
        (root / "rulex.db").write_bytes(b"rulex database bytes\n")
        (root / "locale" / "ru_RU.KOI8-R" / "LC_CTYPE").write_bytes(b"locale ctype\n")
        (root / "locale" / "ru_RU.KOI8-R" / "LC_MESSAGES" / "SYS_LC_MESSAGES").write_bytes(
            b"locale messages\n"
        )
        return root

    def _build(self, payload: Path, out: Path, *, dry_run: bool = False) -> dict:
        return builder.build_asset(
            input_path=payload,
            out_dir=out,
            manifest_out=None,
            asset_version="0.5.0",
            source_url=builder.DEFAULT_SOURCE_URL,
            source_revision=builder.DEFAULT_SOURCE_REVISION,
            license_overrides={},
            dry_run=dry_run,
        )

    def test_builds_deterministic_archive_and_manifest(self) -> None:
        payload = self._payload(self.tmp / "input")
        out1 = self.tmp / "out1"
        out2 = self.tmp / "out2"
        manifest1 = self._build(payload, out1)
        manifest2 = self._build(payload, out2)
        self.assertEqual(manifest1, manifest2)
        archive1 = out1 / "newfon-rulex-data-0.5.0.tar.gz"
        archive2 = out2 / "newfon-rulex-data-0.5.0.tar.gz"
        self.assertEqual(archive1.read_bytes(), archive2.read_bytes())
        asset = manifest1["assets"][0]
        self.assertEqual(asset["id"], "newfon-rulex-data")
        self.assertEqual(asset["kind"], "data")
        self.assertEqual(asset["asset_version"], "0.5.0")
        self.assertEqual(asset["install_path"], "rulex")
        self.assertEqual(asset["archive"], "newfon-rulex-data-0.5.0.tar.gz")
        self.assertEqual(asset["format"], "tar.gz")
        self.assertEqual(asset["build_recipe"], "newfon-rulex-data-build-v1")
        self.assertEqual(manifest1["schema_version"], 1)
        self.assertEqual(manifest1["build_recipe"], "newfon-rulex-data-build-v1")
        self.assertEqual(
            asset["sha256"], hashlib.sha256(archive1.read_bytes()).hexdigest()
        )
        self.assertEqual(asset["size"], archive1.stat().st_size)
        self.assertEqual(asset["files"], 3)
        self.assertGreater(asset["bytes"], 0)
        self.assertEqual(asset["requires"], [])
        self.assertEqual(asset["conflicts"], [])
        self.assertEqual(asset["replaces"], [])
        self.assertIs(asset["recommended"], False)
        manifest_path = out1 / "newfon-rulex-data-manifest.json"
        self.assertEqual(
            json.loads(manifest_path.read_text(encoding="utf-8")), manifest1
        )
        with tarfile.open(archive1, "r:gz") as tf:
            members = tf.getmembers()
        names = [m.name for m in members]
        self.assertEqual(
            names,
            [
                "locale",
                "locale/ru_RU.KOI8-R",
                "locale/ru_RU.KOI8-R/LC_CTYPE",
                "locale/ru_RU.KOI8-R/LC_MESSAGES",
                "locale/ru_RU.KOI8-R/LC_MESSAGES/SYS_LC_MESSAGES",
                "rulex.db",
            ],
        )
        for member in members:
            self.assertEqual(member.mtime, 0)
            self.assertEqual(member.uid, 0)
            self.assertEqual(member.gid, 0)
            expected_mode = 0o755 if member.isdir() else 0o644
            self.assertEqual(member.mode, expected_mode)

    def test_dry_run_validates_without_writing(self) -> None:
        payload = self._payload(self.tmp / "dry-input")
        out = self.tmp / "dry-out"
        preview = self._build(payload, out, dry_run=True)
        self.assertTrue(preview["dry_run"])
        self.assertIsNone(preview["assets"][0]["sha256"])
        self.assertIsNone(preview["assets"][0]["size"])
        self.assertFalse(out.exists())

    def test_rejects_missing_required_payload_entries(self) -> None:
        missing_db = self._payload(self.tmp / "missing-db")
        (missing_db / "rulex.db").unlink()
        with self.assertRaises(DataAssetError) as ctx:
            self._build(missing_db, self.tmp / "out-missing-db")
        self.assertIn("rulex.db", str(ctx.exception))

        missing_ctype = self._payload(self.tmp / "missing-ctype")
        (missing_ctype / "locale" / "ru_RU.KOI8-R" / "LC_CTYPE").unlink()
        with self.assertRaises(DataAssetError) as ctx:
            self._build(missing_ctype, self.tmp / "out-missing-ctype")
        self.assertIn("LC_CTYPE", str(ctx.exception))

        empty_db = self._payload(self.tmp / "empty-db")
        (empty_db / "rulex.db").write_bytes(b"")
        with self.assertRaises(DataAssetError) as ctx:
            self._build(empty_db, self.tmp / "out-empty-db")
        self.assertIn("empty", str(ctx.exception))

    def test_rejects_forbidden_lib_native_and_elf_entries(self) -> None:
        lib_payload = self._payload(self.tmp / "with-lib")
        (lib_payload / "lib").mkdir()
        (lib_payload / "lib" / "readme.txt").write_bytes(b"not a library\n")
        with self.assertRaises(DataAssetError) as ctx:
            self._build(lib_payload, self.tmp / "out-lib")
        self.assertIn("forbidden lib/", str(ctx.exception))

        so_payload = self._payload(self.tmp / "with-so")
        (so_payload / "locale" / "ru_RU.KOI8-R" / "libevil.so.1").write_bytes(b"ELF-ish")
        with self.assertRaises(DataAssetError) as ctx:
            self._build(so_payload, self.tmp / "out-so")
        self.assertIn("native library", str(ctx.exception))

        elf_payload = self._payload(self.tmp / "with-elf")
        (elf_payload / "helper").write_bytes(b"\x7fELF" + b"\x00" * 32)
        with self.assertRaises(DataAssetError) as ctx:
            self._build(elf_payload, self.tmp / "out-elf")
        self.assertIn("ELF", str(ctx.exception))

    def test_accepts_rulex_named_root_from_installed_layout(self) -> None:
        wrapper = self.tmp / "wrapper"
        payload = self._payload(wrapper / "rulex")
        out = self.tmp / "out-wrapper"
        manifest = self._build(wrapper, out)
        self.assertEqual(manifest["assets"][0]["id"], "newfon-rulex-data")

    def test_cli_main_success_and_failure_exit_codes(self) -> None:
        payload = self._payload(self.tmp / "cli-input")
        out = self.tmp / "cli-out"
        code = builder.main(
            [
                "--input",
                str(payload),
                "--out-dir",
                str(out),
                "--asset-version",
                "0.5.0",
            ]
        )
        self.assertEqual(code, 0)
        self.assertTrue((out / "newfon-rulex-data-0.5.0.tar.gz").is_file())
        bad = self.tmp / "cli-bad"
        bad.mkdir()
        self.assertEqual(builder.main(["--input", str(bad), "--out-dir", str(self.tmp / "cli-out2")]), 2)


if __name__ == "__main__":
    unittest.main()
