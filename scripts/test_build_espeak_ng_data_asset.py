#!/usr/bin/env python3
"""Offline tests for the deterministic eSpeak NG data asset builder.

Covers build_espeak_ng_data_asset.py with synthetic espeak-ng-data payloads
that mirror the verified eSpeak NG 1.52.0 layout (required top-level data
files, top-level *_dict dictionaries, voices/ tree) plus the expected
upstream lock artifact record.
"""
from __future__ import annotations

import contextlib
import io
import json
import os
import shutil
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import build_espeak_ng_data_asset as builder  # noqa: E402
import data_asset_common as common  # noqa: E402


def write_file(path: Path, data: bytes | str = b"payload") -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    if isinstance(data, str):
        data = data.encode("utf-8")
    path.write_bytes(data)


def make_espeak_ng_root(root: Path) -> Path:
    write_file(root / "phondata", b"phondata")
    write_file(root / "phonindex", b"phonindex")
    write_file(root / "phontab", b"phontab")
    write_file(root / "phondata-manifest", b"# manifest\n")
    write_file(root / "intonations", b"intonations")
    write_file(root / "en_dict", b"en-dict")
    write_file(root / "ru_dict", b"ru-dict")
    write_file(root / "voices" / "en", b"language en\n")
    write_file(root / "voices" / "ru", b"language ru\n")
    write_file(root / "voices" / "!v" / "f1", b"variant\n")
    write_file(root / "lang" / "en" / "phonemes", b"phonemes\n")
    write_file(root / "mbrola_ph" / "en1", b"mbrola\n")
    return root


def run_main(argv: list[str]) -> tuple[int, str, str]:
    out = io.StringIO()
    err = io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        rc = builder.main(argv)
    return rc, out.getvalue(), err.getvalue()


def load_json(path: Path):
    return json.loads(path.read_text(encoding="utf-8"))


def tar_members(path: Path) -> list[tarfile.TarInfo]:
    with tarfile.open(path, "r:gz") as tf:
        return tf.getmembers()


class EspeakNGDataBuildTest(unittest.TestCase):
    def _build(self, input_path: Path, out: Path, *extra: str) -> tuple[int, str, str]:
        return run_main(["--input", str(input_path), "--out-dir", str(out), *extra])

    def test_deterministic_archive_layout_and_manifest(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src1 = make_espeak_ng_root(tmp / "a" / "espeak-ng-data")
            src2 = make_espeak_ng_root(tmp / "b" / "espeak-ng-data")
            out1, out2 = tmp / "out1", tmp / "out2"
            rc, stdout, err = self._build(src1, out1)
            self.assertEqual(rc, 0, err)
            rc, _, err = self._build(src2, out2)
            self.assertEqual(rc, 0, err)
            m1 = load_json(out1 / "espeak-ng-data-manifest.json")
            m2 = load_json(out2 / "espeak-ng-data-manifest.json")
            self.assertEqual(m1, m2)
            self.assertEqual(len(m1["assets"]), 1)
            asset = m1["assets"][0]
            self.assertEqual(asset["id"], "espeak-ng-data")
            self.assertEqual(asset["kind"], "data")
            self.assertEqual(asset["asset_version"], "1.0.0")
            self.assertEqual(asset["install_path"], "espeak-ng-data")
            self.assertEqual(asset["archive"], "espeak-ng-data-1.0.0.tar.gz")
            self.assertEqual(asset["format"], "tar.gz")
            self.assertEqual(asset["build_recipe"], "espeak-ng-data-build-v1")
            self.assertEqual(asset["source_revision"], "1.52.0")
            self.assertEqual(
                asset["source_url"],
                "https://github.com/espeak-ng/espeak-ng/releases/tag/1.52.0",
            )
            self.assertEqual(asset["license"], "GPL-3.0-or-later")
            self.assertEqual(asset["license_class"], "free")
            self.assertEqual(asset["requires"], [])
            self.assertEqual(asset["conflicts"], [])
            self.assertEqual(asset["replaces"], [])
            self.assertTrue(asset["recommended"])
            payload_bytes = [
                b"phondata", b"phonindex", b"phontab", b"# manifest\n",
                b"intonations", b"en-dict", b"ru-dict", b"language en\n",
                b"language ru\n", b"variant\n", b"phonemes\n", b"mbrola\n",
            ]
            self.assertEqual(asset["files"], len(payload_bytes))
            self.assertEqual(asset["bytes"], sum(len(x) for x in payload_bytes))
            self.assertEqual(m1["build_recipe"], "espeak-ng-data-build-v1")
            self.assertEqual(m1["source_revision"], "1.52.0")
            self.assertIsInstance(m1["source_input_sha256"], str)
            self.assertEqual(len(m1["source_input_sha256"]), 64)
            for out in (out1, out2):
                archive = out / asset["archive"]
                self.assertTrue(archive.is_file())
                self.assertEqual(common.sha256_file(archive), asset["sha256"])
                self.assertEqual(archive.stat().st_size, asset["size"])
            self.assertEqual(
                (out1 / asset["archive"]).read_bytes(),
                (out2 / asset["archive"]).read_bytes(),
            )
            self.assertIn("sha256=" + asset["sha256"], stdout)
            archive = out1 / asset["archive"]
            raw = archive.read_bytes()
            self.assertEqual(raw[4:8], b"\x00\x00\x00\x00")
            self.assertEqual(raw[3] & 0x08, 0)
            members = tar_members(archive)
            names = [m.name for m in members]
            self.assertEqual(names, sorted(names))
            self.assertEqual(
                names,
                sorted([
                    "phondata", "phonindex", "phontab", "phondata-manifest",
                    "intonations", "en_dict", "ru_dict", "voices",
                    "voices/en", "voices/ru", "voices/!v", "voices/!v/f1",
                    "lang", "lang/en", "lang/en/phonemes",
                    "mbrola_ph", "mbrola_ph/en1",
                ]),
            )
            for member in members:
                self.assertEqual(
                    (member.mtime, member.uid, member.gid, member.uname, member.gname),
                    (0, 0, 0, "", ""),
                )
                self.assertTrue(member.isfile() or member.isdir())
                self.assertFalse(member.name.startswith("espeak-ng-data/"))
                self.assertFalse(member.name.startswith("espeak-data/"))
                self.assertIsNone(member.linkname or None)

    def test_expected_artifacts_record(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_espeak_ng_root(tmp / "share" / "espeak-ng-data")
            out = tmp / "out"
            expected = tmp / "lock" / "expected.json"
            rc, stdout, err = self._build(
                src, out, "--expected-artifacts-out", str(expected)
            )
            self.assertEqual(rc, 0, err)
            asset = load_json(out / "espeak-ng-data-manifest.json")["assets"][0]
            records = load_json(expected)
            self.assertEqual(
                records,
                [{
                    "archive": "espeak-ng-data-1.0.0.tar.gz",
                    "id": "espeak-ng-data",
                    "sha256": asset["sha256"],
                    "size": asset["size"],
                }],
            )
            self.assertEqual(len(asset["sha256"]), 64)
            self.assertGreater(asset["size"], 0)
            self.assertEqual(common.sha256_file(out / asset["archive"]), records[0]["sha256"])
            self.assertEqual((out / asset["archive"]).stat().st_size, records[0]["size"])
            self.assertIn("expected-artifacts:", stdout)

            # Dry-run never writes archive, manifest or expected artifacts.
            dry_out = tmp / "dry-out"
            dry_expected = tmp / "dry-expected.json"
            rc, _, err = self._build(
                src, dry_out, "--dry-run", "--expected-artifacts-out", str(dry_expected)
            )
            self.assertEqual(rc, 0, err)
            self.assertFalse(dry_out.exists())
            self.assertFalse(dry_expected.exists())

    def test_input_forms_match_and_asset_version(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            data_dir = make_espeak_ng_root(tmp / "install" / "share" / "espeak-ng-data")
            write_file(tmp / "install" / "share" / "unrelated", b"ignored")
            out_dir = tmp / "out-dir"
            rc, _, err = self._build(data_dir, out_dir)
            self.assertEqual(rc, 0, err)
            base = load_json(out_dir / "espeak-ng-data-manifest.json")

            # Entire install tree containing share/espeak-ng-data.
            out_parent = tmp / "out-parent"
            rc, _, err = self._build(tmp / "install", out_parent)
            self.assertEqual(rc, 0, err)
            self.assertEqual(base, load_json(out_parent / "espeak-ng-data-manifest.json"))

            # Source tree with generated espeak-ng-data at its root.
            source_tree = tmp / "source" / "espeak-ng-1.52.0"
            write_file(source_tree / "Makefile.am", b"# source marker\n")
            shutil.copytree(data_dir, source_tree / "espeak-ng-data")
            out_source = tmp / "out-source"
            rc, _, err = self._build(source_tree, out_source)
            self.assertEqual(rc, 0, err)
            self.assertEqual(base, load_json(out_source / "espeak-ng-data-manifest.json"))

            # Archive with upstream-style wrapper directory.
            archive = tmp / "espeak-ng-1.52.0.tar.gz"
            with tarfile.open(archive, "w:gz") as tf:
                tf.add(tmp / "install", arcname="espeak-ng-4870adf")
            out_arc = tmp / "out-arc"
            rc, _, err = self._build(archive, out_arc)
            self.assertEqual(rc, 0, err)
            self.assertEqual(base, load_json(out_arc / "espeak-ng-data-manifest.json"))

            out_ver = tmp / "out-ver"
            mout = tmp / "m" / "espeak-ng.json"
            rc, _, err = self._build(
                data_dir, out_ver, "--asset-version", "1.2.3", "--manifest-out", str(mout)
            )
            self.assertEqual(rc, 0, err)
            self.assertTrue((out_ver / "espeak-ng-data-1.2.3.tar.gz").is_file())
            self.assertEqual(
                load_json(mout)["assets"][0]["asset_version"], "1.2.3"
            )

    def test_dry_run_and_license_map(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_espeak_ng_root(tmp / "espeak-ng-data")
            dry = tmp / "dry"
            rc, stdout, err = self._build(src, dry, "--dry-run")
            self.assertEqual(rc, 0, err)
            self.assertFalse(dry.exists())
            doc = json.loads(stdout)
            self.assertTrue(doc["dry_run"])
            self.assertIsNone(doc["assets"][0]["sha256"])
            self.assertIsNone(doc["assets"][0]["size"])
            self.assertIsNone(doc["source_input_sha256"])

            lic = tmp / "lic.json"
            lic.write_text(
                json.dumps({
                    "espeak-ng-data": {
                        "license": "GPL-3.0-or-later",
                        "license_class": "free",
                        "license_url": "https://example.invalid/espeak-ng",
                    }
                }),
                encoding="utf-8",
            )
            rc, _, err = self._build(src, tmp / "out", "--license-map", str(lic))
            self.assertEqual(rc, 0, err)
            self.assertEqual(
                load_json(tmp / "out" / "espeak-ng-data-manifest.json")["assets"][0]["license_url"],
                "https://example.invalid/espeak-ng",
            )
            bad = tmp / "bad.json"
            bad.write_text(json.dumps({"other": {"license": "MIT"}}), encoding="utf-8")
            rc, _, err = self._build(src, tmp / "bad", "--license-map", str(bad))
            self.assertEqual(rc, 2)
            self.assertIn("unknown asset id", err)

    def test_voices_subdir_only_and_wrappers(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_espeak_ng_root(tmp / "espeak-ng-data")
            shutil.rmtree(src / "voices")
            write_file(src / "voices" / "lang" / "en", b"language en\n")
            rc, _, err = self._build(src, tmp / "out")
            self.assertEqual(rc, 0, err)
            names = [
                m.name
                for m in tar_members(tmp / "out" / "espeak-ng-data-1.0.0.tar.gz")
            ]
            self.assertIn("voices/lang/en", names)

    def test_espeak_ng_layout_rejections(self) -> None:
        cases = [
            ("missing phondata", lambda s: (s / "phondata").unlink(), "phondata"),
            ("missing phonindex", lambda s: (s / "phonindex").unlink(), "phonindex"),
            ("missing phontab", lambda s: (s / "phontab").unlink(), "phontab"),
            (
                "missing phondata-manifest",
                lambda s: (s / "phondata-manifest").unlink(),
                "phondata-manifest",
            ),
            ("missing intonations", lambda s: (s / "intonations").unlink(), "intonations"),
            ("phondata is dir", lambda s: ((s / "phondata").unlink(), (s / "phondata").mkdir()), "phondata"),
            ("missing dict", lambda s: [(s / n).unlink() for n in ("en_dict", "ru_dict")], "*_dict"),
            (
                "bare _dict only",
                lambda s: (
                    [(s / n).unlink() for n in ("en_dict", "ru_dict")],
                    write_file(s / "_dict", b"x"),
                ),
                "*_dict",
            ),
            ("missing voices", lambda s: shutil.rmtree(s / "voices"), "voices/"),
            (
                "empty voices",
                lambda s: [p.unlink() for p in (s / "voices").rglob("*") if p.is_file()],
                "voices/",
            ),
            (
                "voices empty subdir only",
                lambda s: (
                    [p.unlink() for p in (s / "voices").rglob("*") if p.is_file()],
                    (s / "voices" / "empty").mkdir(),
                ),
                "voices/",
            ),
            (
                "nested espeak-ng-data",
                lambda s: write_file(s / "espeak-ng-data" / "x", b"x"),
                "espeak-ng-data",
            ),
            (
                "nested espeak-data",
                lambda s: write_file(s / "espeak-data" / "x", b"x"),
                "espeak-data",
            ),
            (
                "top-level espeak-data file",
                lambda s: write_file(s / "espeak-data", b"x"),
                "espeak-data",
            ),
            ("elf", lambda s: write_file(s / "voices" / "en", b"\x7fELFjunk"), "ELF"),
            (
                "native lib",
                lambda s: write_file(s / "libespeak-ng.so.1", b"not elf"),
                "native library",
            ),
            (
                "symlink",
                lambda s: os.symlink("/etc/passwd", s / "voices" / "evil"),
                "symlink",
            ),
        ]
        for name, mutate, needle in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                src = make_espeak_ng_root(tmp / "espeak-ng-data")
                mutate(src)
                rc, _, err = self._build(src, tmp / "out")
                self.assertEqual(rc, 2, f"stderr={err!r}")
                self.assertIn(needle, err)
                self.assertFalse((tmp / "out" / "espeak-ng-data-manifest.json").exists())

    def test_fifo_and_unsafe_archive(self) -> None:
        if hasattr(os, "mkfifo"):
            with tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                src = make_espeak_ng_root(tmp / "espeak-ng-data")
                os.mkfifo(src / "voices" / "pipe")
                rc, _, err = self._build(src, tmp / "out")
                self.assertEqual(rc, 2)
                self.assertIn("non-regular", err)
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            archive = tmp / "bad.tar.gz"
            with tarfile.open(archive, "w:gz") as tf:
                ti = tarfile.TarInfo("../escape")
                ti.size = 1
                ti.mode = 0o644
                ti.mtime = 0
                tf.addfile(ti, io.BytesIO(b"x"))
            rc, _, err = self._build(archive, tmp / "out")
            self.assertEqual(rc, 2)
            self.assertFalse((tmp / "escape").exists())


if __name__ == "__main__":
    unittest.main(verbosity=2)
