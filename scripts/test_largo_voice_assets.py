#!/usr/bin/env python3
"""Tests for the Largo voice-pack release/catalog packing script."""
from __future__ import annotations

import json
import struct
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True
SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_largo_voice_assets as packer  # noqa: E402
import data_asset_common  # noqa: E402
import plugin_upstreams as pu  # noqa: E402


def _lgp_bytes(
    *,
    name: str,
    language: str = "ru",
    sample_rate: int = 44000,
    symbols: tuple[str, ...] = ("a", "b"),
    pcm: bytes = b"\x01\x00\x02\x00\x03\x00\x04\x00",
    bad_magic: bool = False,
) -> bytes:
    out = bytearray()
    out += b"LGP0\x00\x00\x00\x00" if bad_magic else b"LGP1\x00\x00\x00\x00"
    out += struct.pack("<II", 1, sample_rate)

    def wstr(text: str) -> None:
        raw = text.encode("utf-8")
        out.extend(struct.pack("<H", len(raw)))
        out.extend(raw)

    wstr(name)
    wstr(language)
    out += struct.pack("<H", len(symbols))
    for sym in symbols:
        wstr(sym)
    out += struct.pack("<I", 1)  # one entry
    out += struct.pack("<IIH", 0, len(pcm) // 2, 1)
    # one phone: sym, start_off, end_off, l_ticks, r_ticks, f0_l, f0_r, flags, pad
    out += struct.pack("<HIIIIHHBB", 0, 0, len(pcm) // 2, 10, 10, 120, 120, 1, 0)
    pcm_offset = len(out)
    out += struct.pack("<QQ", pcm_offset, len(pcm))
    out += pcm
    return bytes(out)


def _write_pack_dirs(
    root: Path,
    *,
    presets: str | None = None,
    lina_bytes: bytes | None = None,
    dan_bytes: bytes | None = None,
) -> None:
    for pack, default_name in (("lina", "Lina"), ("dan", "Dan")):
        pack_dir = root / pack
        pack_dir.mkdir(mode=0o755, parents=True, exist_ok=True)
        if pack == "lina":
            data = lina_bytes if lina_bytes is not None else _lgp_bytes(name=default_name)
        else:
            data = dan_bytes if dan_bytes is not None else _lgp_bytes(name=default_name)
        (pack_dir / f"{pack}.lgp").write_bytes(data)
        if presets is not None:
            (pack_dir / "presets.toml").write_text(presets, encoding="utf-8")


def _lock_for(release_dir: Path, *, mutate_sha: bool = False) -> dict:
    artifacts = []
    for asset_id, archive in (
        ("largo-voice-lina", "largo-voice-lina-1.0.0.tar.gz"),
        ("largo-voice-dan", "largo-voice-dan-1.0.0.tar.gz"),
    ):
        data = (release_dir / archive).read_bytes()
        sha = packer._sha256_bytes(data)
        if mutate_sha:
            sha = "0" * 64
        artifacts.append(
            {
                "archive": archive,
                "id": asset_id,
                "sha256": sha,
                "size": len(data),
                "url": "https://github.com/Ravino/voicego-engine-largo/releases/download/voicepacks-v1/"
                + archive,
            }
        )
    return {
        "schema_version": 1,
        "entries": [
            {
                "id": "largo-voice-packs",
                "kind": "data",
                "repo": "Ravino/voicego-engine-largo",
                "ref": "voicepacks-v1",
                "source_url": "https://github.com/Ravino/voicego-engine-largo/releases/tag/voicepacks-v1",
                "license": "test",
                "watched": "releases",
                "track_latest": True,
                "release_tag_pattern": r"^voicepacks-v[0-9]+$",
                "asset_watch": "pinned-only",
                "artifact_source": "upstream",
                "build_recipe_id": "largo-voice-pack-release-v1",
                "notes": "test",
                "expected_artifacts": sorted(artifacts, key=lambda a: a["id"]),
            }
        ],
    }


class LargoVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="largo-voice-test-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_pack_release_and_build_catalog_from_release_and_cache(self) -> None:
        src = self.root / "src"
        _write_pack_dirs(src, presets="[personas.warm]\npitch_semitones = 1.5\n")
        release = self.root / "release"
        packer.pack_release(
            input_dir=src,
            out=release,
            version="1.0.0",
            tag="voicepacks-v1",
        )
        names = sorted(p.name for p in release.iterdir())
        for name in (
            "largo-voice-lina-1.0.0.tar.gz",
            "largo-voice-lina-1.0.0.tar.gz.sha256",
            "largo-voice-lina-1.0.0.manifest.json",
            "largo-voice-dan-1.0.0.tar.gz",
            "largo-voice-dan-1.0.0.tar.gz.sha256",
            "largo-voice-dan-1.0.0.manifest.json",
            "voicepacks-manifest.json",
            "SHA256SUMS",
        ):
            self.assertIn(name, names)

        # Rebuilding identical inputs yields byte-identical deterministic archives.
        again = self.root / "release-again"
        packer.pack_release(
            input_dir=src,
            out=again,
            version="1.0.0",
            tag="voicepacks-v1",
        )
        for name in (
            "largo-voice-lina-1.0.0.tar.gz",
            "largo-voice-dan-1.0.0.tar.gz",
            "voicepacks-manifest.json",
            "SHA256SUMS",
        ):
            self.assertEqual((release / name).read_bytes(), (again / name).read_bytes())

        lock_doc = _lock_for(release)
        lock_path = self.root / "upstreams.lock.json"
        lock_path.write_text(json.dumps(lock_doc), encoding="utf-8")
        # Validate our lock fixture through the real validator.
        pu.validate_lock(lock_doc)

        out = self.root / "catalog"
        packer.build_catalog(
            lock=lock_path,
            entry_id="largo-voice-packs",
            out=out,
            cache_dir=self.root / "cache",
            release_dir=release,
        )
        catalog_names = sorted(p.name for p in out.iterdir())
        for name in (
            "largo-voice-lina-1.0.0.tar.gz",
            "largo-voice-lina-1.0.0.tar.gz.sha256",
            "largo-voice-dan-1.0.0.tar.gz",
            "largo-voice-dan-1.0.0.tar.gz.sha256",
            "largo-voice-data-manifest.json",
        ):
            self.assertIn(name, catalog_names)
        manifest = json.loads((out / "largo-voice-data-manifest.json").read_text(encoding="utf-8"))
        self.assertEqual(manifest["engine"], "largo")
        self.assertEqual(
            [a["id"] for a in manifest["assets"]],
            ["largo-voice-lina", "largo-voice-dan"],
        )
        for asset in manifest["assets"]:
            self.assertEqual(asset["install_path"], asset["voice"])
            self.assertEqual(asset["files"], 2)  # <pack>.lgp + presets.toml
            self.assertEqual(asset["kind"], "voice")
            self.assertEqual(asset["license_class"], "unknown")

        # Cache-only path (no --release-dir, no network) verifies pinned hashes.
        cache = self.root / "cache"
        cache.mkdir(mode=0o755)
        for archive in (
            "largo-voice-lina-1.0.0.tar.gz",
            "largo-voice-dan-1.0.0.tar.gz",
        ):
            data = (release / archive).read_bytes()
            (cache / packer._sha256_bytes(data)).write_bytes(data)
        out_cache = self.root / "catalog-cache"
        packer.build_catalog(
            lock=lock_path,
            entry_id="largo-voice-packs",
            out=out_cache,
            cache_dir=cache,
            release_dir=None,
        )
        self.assertEqual(
            (out / "largo-voice-data-manifest.json").read_bytes(),
            (out_cache / "largo-voice-data-manifest.json").read_bytes(),
        )

    def test_rejects_vendor_private_and_bad_packs(self) -> None:
        vendor_term = "Voca" + "lizer"
        bad_cases = {
            "vendor_symbol": dict(symbols=(vendor_term, "a")),
            "private_presets": dict(presets="version\tprivate/local only, do not redistribute\n"),
            "bad_magic": dict(bad_magic=True),
            "bad_rate": dict(sample_rate=12000),
            "wrong_name": dict(name="Other"),
        }
        for case, kwargs in bad_cases.items():
            with self.subTest(case=case):
                root = self.root / case
                src = root / "src"
                presets = kwargs.pop("presets", None)
                _write_pack_dirs(src, presets=presets, lina_bytes=_lgp_bytes(**{"name": "Lina", **kwargs}))
                with self.assertRaises(data_asset_common.DataAssetError):
                    packer.pack_release(
                        input_dir=src,
                        out=root / "out",
                        version="1.0.0",
                        tag="voicepacks-v1",
                    )

    def test_rejects_tampered_lock_and_extra_files(self) -> None:
        src = self.root / "src"
        _write_pack_dirs(src)
        release = self.root / "release"
        packer.pack_release(
            input_dir=src,
            out=release,
            version="1.0.0",
            tag="voicepacks-v1",
        )
        lock_path = self.root / "tampered.lock.json"
        lock_path.write_text(json.dumps(_lock_for(release, mutate_sha=True)), encoding="utf-8")
        with self.assertRaises(data_asset_common.DataAssetError):
            packer.build_catalog(
                lock=lock_path,
                entry_id="largo-voice-packs",
                out=self.root / "out-tampered",
                cache_dir=self.root / "cache",
                release_dir=release,
            )

        bad_src = self.root / "bad-src"
        _write_pack_dirs(bad_src)
        (bad_src / "lina" / "extra.txt").write_text("nope", encoding="utf-8")
        with self.assertRaises(data_asset_common.DataAssetError):
            packer.pack_release(
                input_dir=bad_src,
                out=self.root / "out-extra",
                version="1.0.0",
                tag="voicepacks-v1",
            )


if __name__ == "__main__":
    unittest.main()
