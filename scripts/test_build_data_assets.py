#!/usr/bin/env python3
"""Offline tests for the deterministic data-asset packaging recipes.

Covers build_rhvoice_data_assets.py, build_espeak_data_asset.py and the shared
data_asset_common helpers using synthetic layouts that mirror the verified
host RHVoice (languages/Russian + voices/<slug>) and classic eSpeak 1.48
(espeak-data) trees.
"""
from __future__ import annotations

import contextlib
import io
import json
import os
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

import build_espeak_data_asset as espeak_build  # noqa: E402
import build_rhvoice_data_assets as rhvoice_build  # noqa: E402
import data_asset_common as common  # noqa: E402


def write_file(path: Path, data: bytes | str = b"payload") -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    if isinstance(data, str):
        data = data.encode("utf-8")
    path.write_bytes(data)


def make_rhvoice_root(root: Path, *, extra_voices: bool = True) -> Path:
    lang = root / "languages" / "Russian"
    write_file(lang / "language.info", "name=Russian\nformat=2\nrevision=14\n")
    write_file(lang / "phonemes.xml", "<phonemes/>\n")
    write_file(lang / "labelling.xml", "<labelling/>\n")
    write_file(lang / "phrasing.dt", b"phrasing\n")
    write_file(lang / "pitch-mod.dt", b"pitch\n")
    write_file(lang / "dict.fst", b"fst-dict")
    write_file(lang / "g2p.fst", b"fst-g2p")

    voices = {
        "irina": ("Irina", "Russian"),
        "evgeniy-rus": ("Evgeniy-Rus", "Russian"),
    }
    if extra_voices:
        voices["alan"] = ("Alan", "English")
    for slug, (profile, language) in voices.items():
        vdir = root / "voices" / slug
        write_file(
            vdir / "voice.info",
            f"name={profile}\nlanguage={language}\ngender=female\nformat=4\nrevision=1\n",
        )
        write_file(vdir / "voice.params", b"params")
        write_file(vdir / "16000" / "voice.data", b"voice16")
        write_file(vdir / "16000" / "bap.pdf", b"pdf")
        write_file(vdir / "24000" / "voice.data", b"voice24")
    return root


def make_espeak_root(root: Path) -> Path:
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
    return root


def run_main(module, argv: list[str]) -> tuple[int, str, str]:
    out = io.StringIO()
    err = io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        rc = module.main(argv)
    return rc, out.getvalue(), err.getvalue()


def load_manifest(path: Path) -> dict:
    return json.loads(path.read_text(encoding="utf-8"))


def tar_members(path: Path) -> list[tarfile.TarInfo]:
    with tarfile.open(path, mode="r:gz") as tf:
        return tf.getmembers()


class RhvoiceBuildTest(unittest.TestCase):
    def _build(self, input_path: Path, out: Path, *extra: str) -> tuple[int, str, str]:
        argv = ["--input", str(input_path), "--out-dir", str(out), *extra]
        return run_main(rhvoice_build, argv)

    def test_deterministic_archives_layout_and_manifest(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src")
            out1, out2 = tmp / "out1", tmp / "out2"
            rc, _, err = self._build(src, out1)
            self.assertEqual(rc, 0, err)
            rc, _, err = self._build(src, out2)
            self.assertEqual(rc, 0, err)
            m1 = load_manifest(out1 / "rhvoice-data-manifest.json")
            m2 = load_manifest(out2 / "rhvoice-data-manifest.json")
            self.assertEqual(m1, m2)
            self.assertEqual(
                [a["id"] for a in m1["assets"]],
                ["rhvoice-lang-ru", "rhvoice-voice-evgeniy-rus", "rhvoice-voice-irina"],
            )
            self.assertEqual(m1["build_recipe"], "rhvoice-data-build-v1")
            self.assertEqual(m1["source_revision"], "1.18.5")
            self.assertEqual(len(m1["source_input_sha256"]), 64)

            by_id = {a["id"]: a for a in m1["assets"]}
            lang = by_id["rhvoice-lang-ru"]
            self.assertEqual(lang["kind"], "language")
            self.assertEqual(lang["asset_version"], "1.0.0")
            self.assertEqual(lang["install_path"], "languages/Russian")
            self.assertEqual(lang["language"], "ru")
            self.assertEqual(lang["upstream_language"], "Russian")
            self.assertNotIn("voice", lang)
            self.assertEqual(lang["requires"], [])
            self.assertTrue(lang["recommended"])
            self.assertEqual(lang["license"], "unknown")
            self.assertEqual(lang["license_class"], "unknown")
            self.assertEqual(lang["archive"], "rhvoice-lang-ru-1.0.0.tar.gz")
            self.assertEqual(lang["files"], 7)
            self.assertEqual(lang["bytes"], sum(
                len(x) for x in [
                    b"name=Russian\nformat=2\nrevision=14\n", b"<phonemes/>\n",
                    b"<labelling/>\n", b"phrasing\n", b"pitch\n", b"fst-dict",
                    b"fst-g2p",
                ]
            ))

            irina = by_id["rhvoice-voice-irina"]
            self.assertEqual(irina["kind"], "voice")
            self.assertEqual(irina["install_path"], "voices/irina")
            self.assertEqual(irina["voice"], "Irina")
            self.assertEqual(irina["language"], "ru")
            self.assertEqual(irina["requires"], ["rhvoice-lang-ru"])
            self.assertTrue(irina["recommended"])
            self.assertEqual(irina["license"], "CC-BY-NC-ND-4.0")
            self.assertEqual(irina["license_class"], "nonfree")
            self.assertEqual(irina["license_url"], "https://creativecommons.org/licenses/by-nc-nd/4.0/")
            self.assertEqual(irina["archive"], "rhvoice-voice-irina-1.0.0.tar.gz")

            evgeniy = by_id["rhvoice-voice-evgeniy-rus"]
            self.assertEqual(evgeniy["voice"], "Evgeniy-Rus")
            self.assertFalse(evgeniy["recommended"])
            self.assertEqual(evgeniy["license"], "CC-BY-NC-ND-4.0")
            self.assertEqual(evgeniy["license_class"], "nonfree")
            self.assertEqual(evgeniy["license_url"], "https://creativecommons.org/licenses/by-nc-nd/4.0/")
            self.assertNotIn("rhvoice-voice-alan", by_id)

            for asset in m1["assets"]:
                for out in (out1, out2):
                    archive = out / asset["archive"]
                    self.assertTrue(archive.is_file())
                    self.assertEqual(common.sha256_file(archive), asset["sha256"])
                    self.assertEqual(archive.stat().st_size, asset["size"])
                archive = out1 / asset["archive"]
                raw = archive.read_bytes()
                self.assertEqual(raw[0:2], b"\x1f\x8b")
                # gzip FLG has no FNAME (bit 3) and MTIME is zero.
                self.assertEqual(raw[3] & 0x08, 0)
                self.assertEqual(raw[4:8], b"\x00\x00\x00\x00")
                members = tar_members(archive)
                names = [m.name for m in members]
                self.assertEqual(names, sorted(names))
                self.assertEqual(len(names), len(set(names)))
                for member in members:
                    self.assertEqual(member.mtime, 0)
                    self.assertEqual(member.uid, 0)
                    self.assertEqual(member.gid, 0)
                    self.assertEqual(member.uname, "")
                    self.assertEqual(member.gname, "")
                    self.assertTrue(member.isfile() or member.isdir())
                    self.assertIn(member.mode & 0o777, (0o644, 0o755))
                    self.assertFalse(member.name.startswith("/"))
                    self.assertNotIn("..", member.name.split("/"))
                if asset["kind"] == "language":
                    self.assertEqual(
                        names,
                        sorted(["language.info", "phonemes.xml", "labelling.xml",
                                "phrasing.dt", "pitch-mod.dt", "dict.fst", "g2p.fst"]),
                    )
                else:
                    self.assertIn("voice.info", names)
                    self.assertIn("voice.params", names)
                    self.assertIn("16000/voice.data", names)
                    self.assertIn("24000/voice.data", names)
                    self.assertNotIn("languages/Russian", names)
                    self.assertTrue(all(not n.startswith("voices/") for n in names))

    def test_custom_asset_version_and_voice_filter(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src")
            out = tmp / "out"
            manifest_out = tmp / "custom" / "manifest.json"
            rc, _, err = self._build(
                src, out, "--asset-version", "2.1.0", "--voices", "irina",
                "--manifest-out", str(manifest_out),
            )
            self.assertEqual(rc, 0, err)
            self.assertFalse((out / "rhvoice-data-manifest.json").exists())
            m = load_manifest(manifest_out)
            self.assertEqual(
                [a["id"] for a in m["assets"]], ["rhvoice-lang-ru", "rhvoice-voice-irina"]
            )
            self.assertEqual(m["assets"][0]["archive"], "rhvoice-lang-ru-2.1.0.tar.gz")
            self.assertTrue((out / "rhvoice-voice-irina-2.1.0.tar.gz").is_file())

    def test_archive_input_matches_directory_input(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src")
            audio_out = tmp / "out-dir"
            rc, _, err = self._build(src, audio_out)
            self.assertEqual(rc, 0, err)

            archive = tmp / "rhvoice-src.tar.gz"
            with tarfile.open(archive, "w:gz") as tf:
                tf.add(src, arcname="RHVoice-1.18.5")
            out_arc = tmp / "out-archive"
            rc, _, err = self._build(archive, out_arc)
            self.assertEqual(rc, 0, err)
            m1 = load_manifest(audio_out / "rhvoice-data-manifest.json")
            m2 = load_manifest(out_arc / "rhvoice-data-manifest.json")
            self.assertEqual(m1, m2)

    def test_license_map_and_dry_run(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src")
            lic = tmp / "lic.json"
            lic.write_text(json.dumps({
                "rhvoice-lang-ru": {
                    "license": "GPL-2.0-or-later",
                    "license_class": "free",
                    "license_url": "https://example.invalid/lang-license",
                },
                "rhvoice-voice-irina": {
                    "license": "CC-BY-NC-ND-4.0",
                    "license_class": "nonfree",
                    "license_url": "https://example.invalid/irina-license",
                },
            }), encoding="utf-8")
            out = tmp / "out"
            rc, _, err = self._build(src, out, "--license-map", str(lic))
            self.assertEqual(rc, 0, err)
            by_id = {a["id"]: a for a in load_manifest(out / "rhvoice-data-manifest.json")["assets"]}
            self.assertEqual(by_id["rhvoice-lang-ru"]["license"], "GPL-2.0-or-later")
            self.assertEqual(by_id["rhvoice-lang-ru"]["license_class"], "free")
            self.assertEqual(by_id["rhvoice-voice-irina"]["license_url"], "https://example.invalid/irina-license")

            bad = tmp / "badlic.json"
            bad.write_text(json.dumps({"no-such-asset": {"license": "MIT"}}), encoding="utf-8")
            rc, _, err = self._build(src, tmp / "bad-out", "--license-map", str(bad))
            self.assertEqual(rc, 2)
            self.assertIn("unknown asset id", err)

            dry_out = tmp / "dry"
            rc, stdout, err = self._build(src, dry_out, "--dry-run")
            self.assertEqual(rc, 0, err)
            self.assertFalse(dry_out.exists())
            doc = json.loads(stdout)
            self.assertTrue(doc["dry_run"])
            self.assertIsNone(doc["assets"][0]["sha256"])
            self.assertEqual(len(doc["assets"]), 3)

    def _expect_rejected(self, mutate, needle: str | None = None) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src")
            mutate(src)
            rc, _, err = self._build(src, tmp / "out")
            self.assertEqual(rc, 2, f"expected rejection, stderr={err!r}")
            if needle:
                self.assertIn(needle, err)
            self.assertFalse((tmp / "out" / "rhvoice-data-manifest.json").exists())

    def test_rhvoice_layout_rejections(self) -> None:
        lang = lambda s: s / "languages" / "Russian"  # noqa: E731
        irina = lambda s: s / "voices" / "irina"  # noqa: E731
        cases = [
            ("missing phonemes", lambda s: (lang(s) / "phonemes.xml").unlink(), "phonemes.xml"),
            ("missing phrasing", lambda s: (lang(s) / "phrasing.dt").unlink(), "phrasing.dt"),
            ("missing fst", lambda s: [(lang(s) / n).unlink() for n in ("dict.fst", "g2p.fst")], "*.fst"),
            ("voice.info in language", lambda s: write_file(lang(s) / "voice.info", b"name=x"), "voice.info"),
            ("16000 in language", lambda s: write_file(lang(s) / "16000" / "voice.data", b"x"), "16000"),
            ("lang name mismatch", lambda s: write_file(lang(s) / "language.info", b"name=English\nformat=2\n"), "does not match"),
            ("lang duplicate key", lambda s: write_file(lang(s) / "language.info", b"name=Russian\nname=Russian\nformat=2\n"), "duplicate key"),
            ("lang bad format", lambda s: write_file(lang(s) / "language.info", b"name=Russian\nformat=x\n"), "integer"),
            ("missing voice.params", lambda s: (irina(s) / "voice.params").unlink(), "voice.params"),
            ("missing voice.data", lambda s: (irina(s) / "16000" / "voice.data").unlink() or (irina(s) / "24000" / "voice.data").unlink(), "voice.data"),
            ("no sample dir", lambda s: __import__("shutil").rmtree(irina(s) / "24000") or __import__("shutil").rmtree(irina(s) / "16000"), "16000"),
            ("language.info in voice", lambda s: write_file(irina(s) / "language.info", b"name=Russian\nformat=2\n"), "language.info"),
            ("fst in voice", lambda s: write_file(irina(s) / "x.fst", b"x"), ".fst"),
            ("profile name mismatch", lambda s: write_file(irina(s) / "voice.info", b"name=Anna\nlanguage=Russian\nformat=4\n"), "does not match slug"),
            ("duplicate voice key", lambda s: write_file(irina(s) / "voice.info", b"name=Irina\nname=Irina\nlanguage=Russian\nformat=4\n"), "duplicate key"),
            ("noninteger voice format", lambda s: write_file(irina(s) / "voice.info", b"name=Irina\nlanguage=Russian\nformat=five\n"), "integer"),
            ("nascent symlink", lambda s: os.symlink("/etc/passwd", irina(s) / "link"), "symlink"),
            ("symlink dir", lambda s: os.symlink("/etc", lang(s) / "linked"), "symlink"),
            ("elf file", lambda s: write_file(irina(s) / "helper", b"\x7fELFrest"), "ELF"),
            ("native lib name", lambda s: write_file(irina(s) / "libfoo.so.1", b"not elf"), "native library"),
        ]
        for name, mutate, needle in cases:
            with self.subTest(case=name):
                self._expect_rejected(mutate, needle)

    def test_rhvoice_slug_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src", extra_voices=False)
            src.joinpath("voices", "Irina").mkdir()
            src.joinpath("voices", "Irina", "voice.info").write_text(
                "name=Irina\nlanguage=Russian\nformat=4\n", encoding="utf-8"
            )
            src.joinpath("voices", "Irina", "voice.params").write_bytes(b"p")
            src.joinpath("voices", "Irina", "16000").mkdir()
            src.joinpath("voices", "Irina", "16000", "voice.data").write_bytes(b"d")
            rc, _, err = self._build(src, tmp / "out")
            self.assertEqual(rc, 2)
            self.assertIn("slug", err)

    def test_rhvoice_fifo_rejected(self) -> None:
        if not hasattr(os, "mkfifo"):
            self.skipTest("mkfifo unavailable")
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src", extra_voices=False)
            os.mkfifo(src / "voices" / "irina" / "16000" / "pipe")
            rc, _, err = self._build(src, tmp / "out")
            self.assertEqual(rc, 2)
            self.assertIn("non-regular", err)

    def test_rhvoice_archive_rejects_unsafe_members(self) -> None:
        cases = {
            "traversal": lambda tf, tmp: _tar_file(tf, "../evil", b"x"),
            "absolute": lambda tf, tmp: _tar_file(tf, "/tmp/evil", b"x"),
            "symlink": lambda tf, tmp: _tar_special(tf, "voices/link", tarfile.SYMTYPE, "target"),
            "hardlink": lambda tf, tmp: _tar_special(tf, "voices/hard", tarfile.LNKTYPE, "phondata"),
            "dotdot_component": lambda tf, tmp: _tar_file(tf, "a/../b", b"x"),
            "backslash": lambda tf, tmp: _tar_file(tf, "a\\b", b"x"),
        }
        for name, populate in cases.items():
            with self.subTest(case=name), tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                archive = tmp / "bad.tar.gz"
                with tarfile.open(archive, "w:gz") as tf:
                    populate(tf, tmp)
                rc, _, err = self._build(archive, tmp / "out")
                self.assertEqual(rc, 2, f"stderr={err!r}")
                self.assertFalse((tmp / "evil").exists())
                self.assertFalse((tmp / "out").exists())

    def test_rhvoice_voice_validator_rejects_language_mismatch(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_rhvoice_root(tmp / "src", extra_voices=False)
            write_file(src / "voices" / "irina" / "voice.info",
                       b"name=Irina\nlanguage=English\nformat=4\n")
            with self.assertRaises(common.DataAssetError) as ctx:
                rhvoice_build.validate_rhvoice_voice(src / "voices" / "irina", "irina", "Russian")
            self.assertIn("does not match language", str(ctx.exception))

    def test_rhvoice_missing_layout_and_no_russian_voices(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            empty = tmp / "empty"
            empty.mkdir()
            rc, _, err = self._build(empty, tmp / "out")
            self.assertEqual(rc, 2)
            self.assertIn("does not contain", err)
            src = make_rhvoice_root(tmp / "src")
            import shutil

            shutil.rmtree(src / "voices")
            (src / "voices").mkdir()
            write_file(src / "voices" / "alan" / "voice.info", "name=Alan\nlanguage=English\nformat=4\n")
            rc, _, err = self._build(src, tmp / "out2")
            self.assertEqual(rc, 2)
            self.assertIn("no voices", err)


class EspeakBuildTest(unittest.TestCase):
    def _build(self, input_path: Path, out: Path, *extra: str) -> tuple[int, str, str]:
        argv = ["--input", str(input_path), "--out-dir", str(out), *extra]
        return run_main(espeak_build, argv)

    def test_deterministic_archive_layout_and_manifest(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_espeak_root(tmp / "espeak-data")
            out1, out2 = tmp / "out1", tmp / "out2"
            rc, _, err = self._build(src, out1)
            self.assertEqual(rc, 0, err)
            rc, _, err = self._build(src, out2)
            self.assertEqual(rc, 0, err)
            m1 = load_manifest(out1 / "espeak-data-manifest.json")
            m2 = load_manifest(out2 / "espeak-data-manifest.json")
            self.assertEqual(m1, m2)
            self.assertEqual(len(m1["assets"]), 1)
            asset = m1["assets"][0]
            self.assertEqual(asset["id"], "espeak-data")
            self.assertEqual(asset["kind"], "data")
            self.assertEqual(asset["asset_version"], "1.0.1")
            self.assertEqual(asset["install_path"], "espeak-data")
            self.assertEqual(asset["archive"], "espeak-data-1.0.1.tar.gz")
            self.assertEqual(asset["format"], "tar.gz")
            self.assertEqual(asset["build_recipe"], "espeak-classic-data-build-v1")
            self.assertEqual(asset["source_revision"], "1.48.15+dfsg-4")
            self.assertEqual(asset["license"], "GPL-3.0-or-later")
            self.assertEqual(asset["license_class"], "free")
            self.assertEqual(asset["requires"], [])
            self.assertEqual(asset["files"], 10)
            self.assertEqual(asset["bytes"], sum(
                len(x) for x in [
                    b"phondata", b"phonindex", b"phontab", b"# manifest\n",
                    b"intonations", b"en-dict", b"ru-dict", b"language en\n",
                    b"language ru\n", b"variant\n",
                ]
            ))
            for out in (out1, out2):
                archive = out / asset["archive"]
                self.assertTrue(archive.is_file())
                self.assertEqual(common.sha256_file(archive), asset["sha256"])
                self.assertEqual(archive.stat().st_size, asset["size"])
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
                ]),
            )
            for member in members:
                self.assertEqual((member.mtime, member.uid, member.gid, member.uname, member.gname), (0, 0, 0, "", ""))
                self.assertTrue(member.isfile() or member.isdir())
                self.assertFalse(member.name.startswith("espeak-data/"))
                self.assertIsNone(member.linkname or None)

    def test_input_forms_match_and_asset_version(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            data_dir = make_espeak_root(tmp / "tree" / "espeak-data")
            out_dir = tmp / "out-dir"
            rc, _, err = self._build(data_dir, out_dir)
            self.assertEqual(rc, 0, err)
            base = load_manifest(out_dir / "espeak-data-manifest.json")

            # Parent dir containing espeak-data.
            out_parent = tmp / "out-parent"
            rc, _, err = self._build(tmp / "tree", out_parent)
            self.assertEqual(rc, 0, err)
            self.assertEqual(base, load_manifest(out_parent / "espeak-data-manifest.json"))

            # Archive with upstream-style wrapper.
            archive = tmp / "espeak-1.48.04.tar.gz"
            with tarfile.open(archive, "w:gz") as tf:
                tf.add(tmp / "tree", arcname="espeak-1.48.04")
            out_arc = tmp / "out-arc"
            rc, _, err = self._build(archive, out_arc)
            self.assertEqual(rc, 0, err)
            self.assertEqual(base, load_manifest(out_arc / "espeak-data-manifest.json"))

            out_ver = tmp / "out-ver"
            mout = tmp / "m" / "espeak.json"
            rc, _, err = self._build(data_dir, out_ver, "--asset-version", "1.2.3", "--manifest-out", str(mout))
            self.assertEqual(rc, 0, err)
            self.assertTrue((out_ver / "espeak-data-1.2.3.tar.gz").is_file())
            self.assertEqual(load_manifest(mout)["assets"][0]["asset_version"], "1.2.3")

    def test_dry_run_and_license_map(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_espeak_root(tmp / "espeak-data")
            dry = tmp / "dry"
            rc, stdout, err = self._build(src, dry, "--dry-run")
            self.assertEqual(rc, 0, err)
            self.assertFalse(dry.exists())
            doc = json.loads(stdout)
            self.assertTrue(doc["dry_run"])
            self.assertIsNone(doc["assets"][0]["sha256"])

            lic = tmp / "lic.json"
            lic.write_text(json.dumps({
                "espeak-data": {"license": "GPL-3.0-or-later", "license_class": "free",
                                "license_url": "https://example.invalid/espeak"}
            }), encoding="utf-8")
            rc, _, err = self._build(src, tmp / "out", "--license-map", str(lic))
            self.assertEqual(rc, 0, err)
            self.assertEqual(
                load_manifest(tmp / "out" / "espeak-data-manifest.json")["assets"][0]["license_url"],
                "https://example.invalid/espeak",
            )
            bad = tmp / "bad.json"
            bad.write_text(json.dumps({"other": {"license": "MIT"}}), encoding="utf-8")
            rc, _, err = self._build(src, tmp / "bad", "--license-map", str(bad))
            self.assertEqual(rc, 2)
            self.assertIn("unknown asset id", err)

    def test_voices_subdir_only_and_wrapper_rejection(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            src = make_espeak_root(tmp / "espeak-data")
            import shutil

            shutil.rmtree(src / "voices")
            write_file(src / "voices" / "lang" / "en", b"language en\n")
            rc, _, err = self._build(src, tmp / "out")
            self.assertEqual(rc, 0, err)
            names = [m.name for m in tar_members(tmp / "out" / "espeak-data-1.0.1.tar.gz")]
            self.assertIn("voices/lang/en", names)

            # A wrapper directory at archive root is unwrapped; but a stray
            # espeak-ng-data root inside the payload is forbidden.
            src2 = make_espeak_root(tmp / "espeak2" / "espeak-data")
            write_file(src2 / "espeak-ng-data" / "phondata", b"ng")
            rc, _, err = self._build(src2, tmp / "out2")
            self.assertEqual(rc, 2)
            self.assertIn("espeak-ng-data", err)

    def test_espeak_layout_rejections(self) -> None:
        cases = [
            ("missing phondata", lambda s: (s / "phondata").unlink(), "phondata"),
            ("missing intonations", lambda s: (s / "intonations").unlink(), "intonations"),
            ("missing dict", lambda s: [(s / n).unlink() for n in ("en_dict", "ru_dict")], "*_dict"),
            ("missing voices", lambda s: __import__("shutil").rmtree(s / "voices"), "voices/"),
            ("empty voices", lambda s: [p.unlink() for p in (s / "voices").rglob("*") if p.is_file()], "voices/"),
            ("empty voices subdir only", lambda s: [p.unlink() for p in (s / "voices").rglob("*") if p.is_file()] or (s / "voices" / "empty").mkdir(), "voices/"),
            ("espeak-ng-data", lambda s: write_file(s / "espeak-ng-data" / "x", b"x"), "espeak-ng-data"),
            ("elf", lambda s: write_file(s / "voices" / "en", b"\x7fELFjunk"), "ELF"),
            ("native lib", lambda s: write_file(s / "libespeak.so.1", b"not elf"), "native library"),
            ("symlink", lambda s: os.symlink("/etc/passwd", s / "voices" / "evil"), "symlink"),
        ]
        for name, mutate, needle in cases:
            with self.subTest(case=name), tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                src = make_espeak_root(tmp / "espeak-data")
                mutate(src)
                rc, _, err = self._build(src, tmp / "out")
                self.assertEqual(rc, 2, f"stderr={err!r}")
                self.assertIn(needle, err)
                self.assertFalse((tmp / "out" / "espeak-data-manifest.json").exists())

    def test_espeak_fifo_and_archive_unsafe(self) -> None:
        if hasattr(os, "mkfifo"):
            with tempfile.TemporaryDirectory() as td:
                tmp = Path(td)
                src = make_espeak_root(tmp / "espeak-data")
                os.mkfifo(src / "voices" / "pipe")
                rc, _, err = self._build(src, tmp / "out")
                self.assertEqual(rc, 2)
                self.assertIn("non-regular", err)
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            archive = tmp / "bad.tar.gz"
            with tarfile.open(archive, "w:gz") as tf:
                _tar_file(tf, "../escape", b"x")
            rc, _, err = self._build(archive, tmp / "out")
            self.assertEqual(rc, 2)
            self.assertFalse((tmp / "escape").exists())


def _tar_file(tf: tarfile.TarFile, name: str, data: bytes) -> None:
    ti = tarfile.TarInfo(name)
    ti.size = len(data)
    ti.mode = 0o644
    ti.mtime = 0
    tf.addfile(ti, io.BytesIO(data))


def _tar_special(tf: tarfile.TarFile, name: str, kind: bytes, linkname: str) -> None:
    ti = tarfile.TarInfo(name)
    ti.type = kind
    ti.linkname = linkname
    ti.mode = 0o644
    ti.mtime = 0
    tf.addfile(ti)


class CommonHelperTest(unittest.TestCase):
    def test_parse_info_file_rules(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            info = tmp / "info"
            info.write_text("name=Irina\nlanguage=Russian\nformat=4\n", encoding="utf-8")
            parsed = common.parse_info_file(info)
            self.assertEqual(parsed["name"], "Irina")
            self.assertEqual(common.parse_int_field(parsed, "format", info), 4)
            info.write_text("name=A\nname=B\n", encoding="utf-8")
            with self.assertRaises(common.DataAssetError):
                common.parse_info_file(info)
            info.write_text("name=A\nformat=x\n", encoding="utf-8")
            with self.assertRaises(common.DataAssetError):
                common.parse_int_field(common.parse_info_file(info), "format", info)
            info.write_text("name=A\n\x00bad\n", encoding="utf-8")
            with self.assertRaises(common.DataAssetError):
                common.parse_info_file(info)

    def test_validate_relpath(self) -> None:
        for good in ("a", "a/b", "voices/!v/f1", "a.b/c_d-1"):
            common.validate_relpath(good)
        for bad in ("", "/abs", "a//b", "a/./b", "a/../b", "a\\b", "a/\x00b", "a/"):
            with self.subTest(bad=bad), self.assertRaises(common.DataAssetError):
                common.validate_relpath(bad)


if __name__ == "__main__":
    unittest.main()
