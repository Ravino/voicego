#!/usr/bin/env python3
"""Tests for the Kadet voice-pack release/catalog packing script."""
from __future__ import annotations

import hashlib
import json
import shutil
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True
SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_kadet_voice_assets as packer  # noqa: E402


def _write_pack(root: Path, *, vendor: bool = False, private: bool = False, bad_hash: bool = False) -> None:
    root.mkdir(mode=0o755)
    vendor_term = "Voca" + "lizer"
    version = (
        "version\tprivate/local only, do not redistribute\n"
        if private
        else "version\t1.0.0\n"
    )
    meta = (
        "name\tegor\n"
        "language\tru\n"
        "sample_rate\t22050\n"
        "channels\t1\n"
        "sample_format\ts16le\n"
        "engine\tkadet\n"
        + version
    )
    if vendor:
        meta += f"source\t{vendor_term}\n"
    (root / "meta.tsv").write_text(meta, encoding="utf-8")
    pcm = b"\x01\x00\x02\x00\x03\x00\x04\x00"
    (root / "units.pcm").write_bytes(pcm)
    digest = hashlib.sha256(pcm if not bad_hash else pcm + b"\x00").hexdigest()
    pack = {
        "format": "voicego.kadet.voicepack",
        "version": 1,
        "voice": "egor",
        "description": "Kadet allophone test bank (22050 Hz mono S16LE).",
        "sample_rate": 22050,
        "channels": 1,
        "sample_format": "s16le",
        "endianness": "little",
        "segment_count": 1,
        "units": [
            {
                "id": 0,
                "offset": 0,
                "samples": 4,
                "sha256": digest,
            }
        ],
    }
    (root / "pack.json").write_text(json.dumps(pack, indent=2), encoding="utf-8")


def _lock_for(release_dir: Path, *, mutate_sha: bool = False) -> dict:
    archive = "kadet-voice-egor-1.0.0.tar.gz"
    data = (release_dir / archive).read_bytes()
    sha = packer._sha256_bytes(data)
    if mutate_sha:
        sha = "0" * 64
    return {
        "schema_version": 1,
        "entries": [
            {
                "id": "kadet-voice-packs",
                "kind": "data",
                "repo": "Ravino/voicego-engine-kadet",
                "ref": "voicepacks-v1",
                "source_url": "https://github.com/Ravino/voicego-engine-kadet/releases/tag/voicepacks-v1",
                "license": "test",
                "watched": "releases",
                "track_latest": True,
                "release_tag_pattern": r"^voicepacks-v[0-9]+$",
                "asset_watch": "pinned-only",
                "artifact_source": "upstream",
                "build_recipe_id": "kadet-voice-pack-release-v1",
                "notes": "test",
                "expected_artifacts": [
                    {
                        "archive": archive,
                        "id": "kadet-voice-egor",
                        "sha256": sha,
                        "size": len(data),
                        "url": "https://github.com/Ravino/voicego-engine-kadet/releases/download/voicepacks-v1/"
                        + archive,
                    }
                ],
            }
        ],
    }


class KadetVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="kadet-voice-test-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_pack_release_and_build_catalog_from_release_and_cache(self) -> None:
        src = self.root / "src"
        _write_pack(src)
        release = self.root / "release"
        packer.pack_release(
            pack_dir=src, out=release, version="1.0.0", tag="voicepacks-v1"
        )
        names = sorted(p.name for p in release.iterdir())
        self.assertIn("kadet-voice-egor-1.0.0.tar.gz", names)
        self.assertIn("kadet-voice-egor-1.0.0.tar.gz.sha256", names)
        self.assertIn("kadet-voice-egor-1.0.0.manifest.json", names)
        self.assertIn("SHA256SUMS", names)
        self.assertIn("voicepacks-manifest.json", names)
        combined = json.loads((release / "voicepacks-manifest.json").read_text())
        self.assertEqual([a["id"] for a in combined["assets"]], ["egor"])
        self.assertEqual(combined["engine"], "kadet")
        for line in (release / "SHA256SUMS").read_text().splitlines():
            digest, name = line.split("  ", 1)
            self.assertEqual(digest, packer._sha256_file(release / name))

        # The catalog builder must accept the kadet data manifest recipe;
        # otherwise the publish pipeline fails after building the asset.
        import build_plugin_catalog as catalog_builder
        from plugin_catalog_metadata import KADET_VOICE_DATA_BUILD_RECIPE

        self.assertEqual(
            catalog_builder.DATA_MANIFEST_RECIPES.get("kadet"),
            KADET_VOICE_DATA_BUILD_RECIPE,
        )
        parsed = catalog_builder.parse_data_manifests(["kadet=manifest.json"])
        self.assertEqual(parsed, {"kadet": Path("manifest.json")})

        # Deterministic rebuild produces identical bytes.
        release2 = self.root / "release2"
        packer.pack_release(
            pack_dir=src, out=release2, version="1.0.0", tag="voicepacks-v1"
        )
        for name in names:
            self.assertEqual((release / name).read_bytes(), (release2 / name).read_bytes(), name)

        lock_doc = _lock_for(release)
        lock_path = self.root / "upstreams.lock.json"
        lock_path.write_text(json.dumps(lock_doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")

        out = self.root / "catalog-data"
        packer.build_catalog(
            lock=lock_path,
            entry_id="kadet-voice-packs",
            out=out,
            cache_dir=None,
            release_dir=release,
        )
        manifest = json.loads((out / "kadet-voice-data-manifest.json").read_text())
        self.assertEqual(manifest["engine"], "kadet")
        self.assertEqual(manifest["recipe"], "kadet-voice-pack-release-v1")
        self.assertEqual([a["id"] for a in manifest["assets"]], ["kadet-voice-egor"])
        for asset in manifest["assets"]:
            self.assertEqual(asset["install_path"], "egor")
            self.assertEqual(asset["voice"], "egor")
            self.assertEqual(asset["license_class"], "unknown")
            self.assertEqual(asset["build_recipe"], "kadet-voice-pack-release-v1")
            self.assertEqual(asset["files"], 3)
            archive_bytes = (out / asset["archive"]).read_bytes()
            self.assertEqual(packer._sha256_bytes(archive_bytes), asset["sha256"])
            self.assertEqual(len(archive_bytes), asset["size"])
            sidecar = (out / (asset["archive"] + ".sha256")).read_text()
            self.assertEqual(sidecar, f"{asset['sha256']}  {asset['archive']}\n")

        # Pinned cache path (no release directory) resolves without network.
        cache = self.root / "cache"
        cache.mkdir()
        for artifact in lock_doc["entries"][0]["expected_artifacts"]:
            shutil.copyfile(release / artifact["archive"], cache / artifact["sha256"])
        cached_out = self.root / "catalog-data-cache"
        packer.build_catalog(
            lock=lock_path,
            entry_id="kadet-voice-packs",
            out=cached_out,
            cache_dir=cache,
            release_dir=None,
        )
        for name in sorted(p.name for p in out.iterdir()):
            self.assertEqual((out / name).read_bytes(), (cached_out / name).read_bytes(), name)

    def test_rejects_vendor_private_and_invalid_pack_metadata(self) -> None:
        cases = [
            ("vendor", {"vendor": True}, "forbidden vendor reference"),
            ("private", {"private": True}, "redistribution/private wording"),
            ("bad_hash", {"bad_hash": True}, "sha256 does not match units.pcm"),
        ]
        for name, mutation, needle in cases:
            with self.subTest(name=name):
                src = self.root / f"src-{name}"
                _write_pack(src, **mutation)
                with self.assertRaises(packer.DataAssetError) as ctx:
                    packer.pack_release(
                        pack_dir=src,
                        out=self.root / f"release-{name}",
                        version="1.0.0",
                        tag="voicepacks-v1",
                    )
                self.assertIn(needle, str(ctx.exception))

    def test_rejects_tampered_lock_and_pack_id(self) -> None:
        src = self.root / "src"
        _write_pack(src)
        release = self.root / "release"
        packer.pack_release(
            pack_dir=src, out=release, version="1.0.0", tag="voicepacks-v1"
        )
        bad_lock = self.root / "bad-lock.json"
        bad_lock.write_text(json.dumps(_lock_for(release, mutate_sha=True)))
        with self.assertRaises(packer.DataAssetError) as ctx:
            packer.build_catalog(
                lock=bad_lock,
                entry_id="kadet-voice-packs",
                out=self.root / "out-bad-sha",
                cache_dir=None,
                release_dir=release,
            )
        self.assertIn("does not match lock", str(ctx.exception))

        # Archive whose meta.tsv name differs from the catalog template fails.
        from data_asset_common import PayloadEntry, write_deterministic_tar_gz

        bad_tmp = self.root / "bad-pack-tmp"
        bad_tmp.mkdir()
        meta_text = (src / "meta.tsv").read_text().replace(
            "name\tegor\n", "name\tother\n"
        )
        (bad_tmp / "meta.tsv").write_text(meta_text)
        shutil.copyfile(src / "pack.json", bad_tmp / "pack.json")
        shutil.copyfile(src / "units.pcm", bad_tmp / "units.pcm")
        entries = [
            PayloadEntry(
                rel=name,
                kind="file",
                path=bad_tmp / name,
                size=(bad_tmp / name).stat().st_size,
            )
            for name in packer.PACK_FILES
        ]
        write_deterministic_tar_gz(release / "kadet-voice-egor-1.0.0.tar.gz", entries)
        bad_lock2 = self.root / "bad-lock2.json"
        bad_lock2.write_text(json.dumps(_lock_for(release)))
        with self.assertRaises(packer.DataAssetError) as ctx:
            packer.build_catalog(
                lock=bad_lock2,
                entry_id="kadet-voice-packs",
                out=self.root / "out-bad-id",
                cache_dir=None,
                release_dir=release,
            )
        self.assertIn("meta.tsv name", str(ctx.exception))


if __name__ == "__main__":
    unittest.main(verbosity=2)
