#!/usr/bin/env python3
"""Tests for the Zarya voice-pack release/catalog packing script."""
from __future__ import annotations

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

import build_zarya_voice_assets as packer  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402


def _write_pack(root: Path, *, vendor: bool = False, private: bool = False) -> None:
    root.mkdir(mode=0o755)
    vendor_term = "Voca" + "lizer"
    version = (
        "version\tprivate/local only, do not redistribute\n"
        if private
        else "version\t0.1.0\n"
    )
    meta = (
        "name\tsonya\n"
        "language\tru\n"
        "sample_rate\t22050\n"
        "channels\t1\n"
        "sample_format\ts16le\n"
        "engine\tzarya\n"
        + version
    )
    if vendor:
        meta += f"source\t{vendor_term}\n"
    (root / "meta.tsv").write_text(meta, encoding="utf-8")
    (root / "unitdb.dat").write_bytes(b"ZARYA-DB" + bytes(range(64)))
    (root / "samples.pcm").write_bytes(b"\x01\x00\x02\x00" * 16)


def _lock_for(release_dir: Path, *, mutate_sha: bool = False) -> dict:
    archive = "zarya-voice-sonya-1.0.0.tar.gz"
    data = (release_dir / archive).read_bytes()
    sha = packer._sha256_bytes(data)
    if mutate_sha:
        sha = "0" * 64
    return {
        "schema_version": 1,
        "entries": [
            {
                "id": "zarya-voice-packs",
                "kind": "data",
                "repo": "Ravino/voicego-engine-zarya",
                "ref": "voicepacks-v1",
                "source_url": "https://github.com/Ravino/voicego-engine-zarya/releases/tag/voicepacks-v1",
                "license": "test",
                "watched": "releases",
                "track_latest": True,
                "release_tag_pattern": r"^voicepacks-v[0-9]+$",
                "asset_watch": "pinned-only",
                "artifact_source": "upstream",
                "build_recipe_id": "zarya-voice-pack-release-v1",
                "notes": "test",
                "expected_artifacts": [
                    {
                        "archive": archive,
                        "id": "zarya-voice-sonya",
                        "sha256": sha,
                        "size": len(data),
                        "url": "https://github.com/Ravino/voicego-engine-zarya/releases/download/voicepacks-v1/"
                        + archive,
                    }
                ],
            }
        ],
    }


class ZaryaVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="zarya-voice-test-")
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
        self.assertIn("zarya-voice-sonya-1.0.0.tar.gz", names)
        self.assertIn("zarya-voice-sonya-1.0.0.tar.gz.sha256", names)
        self.assertIn("zarya-voice-sonya-1.0.0.manifest.json", names)
        self.assertIn("SHA256SUMS", names)
        self.assertIn("voicepacks-manifest.json", names)
        combined = json.loads((release / "voicepacks-manifest.json").read_text())
        self.assertEqual([a["id"] for a in combined["assets"]], ["sonya"])
        self.assertEqual(combined["engine"], "zarya")
        for line in (release / "SHA256SUMS").read_text().splitlines():
            digest, name = line.split("  ", 1)
            self.assertEqual(digest, packer._sha256_file(release / name))

        # Deterministic rebuild produces identical bytes.
        release2 = self.root / "release2"
        packer.pack_release(
            pack_dir=src, out=release2, version="1.0.0", tag="voicepacks-v1"
        )
        for name in names:
            self.assertEqual((release / name).read_bytes(), (release2 / name).read_bytes(), name)

        lock_path = self.root / "upstreams.lock.json"
        lock_doc = _lock_for(release)
        lock_path.write_text(json.dumps(lock_doc, indent=2, sort_keys=True) + "\n")

        out = self.root / "catalog-data"
        packer.build_catalog(
            lock=lock_path,
            entry_id="zarya-voice-packs",
            out=out,
            cache_dir=None,
            release_dir=release,
        )
        manifest = json.loads((out / "zarya-voice-data-manifest.json").read_text())
        self.assertEqual(manifest["engine"], "zarya")
        self.assertEqual(manifest["recipe"], "zarya-voice-pack-release-v1")
        self.assertEqual(
            [a["id"] for a in manifest["assets"]], ["zarya-voice-sonya"]
        )
        for asset in manifest["assets"]:
            self.assertEqual(asset["install_path"], "sonya")
            self.assertEqual(asset["voice"], "sonya")
            self.assertEqual(asset["license_class"], "unknown")
            self.assertEqual(asset["build_recipe"], "zarya-voice-pack-release-v1")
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
            entry_id="zarya-voice-packs",
            out=cached_out,
            cache_dir=cache,
            release_dir=None,
        )
        for name in sorted(p.name for p in out.iterdir()):
            self.assertEqual((out / name).read_bytes(), (cached_out / name).read_bytes(), name)

    def test_rejects_vendor_and_private_pack_metadata(self) -> None:
        for name, mutation, needle in (
            ("vendor", {"vendor": True}, "forbidden vendor reference"),
            ("private", {"private": True}, "redistribution/private wording"),
        ):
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
                entry_id="zarya-voice-packs",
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
            "name\tsonya\n", "name\tother\n"
        )
        (bad_tmp / "meta.tsv").write_text(meta_text)
        shutil.copyfile(src / "unitdb.dat", bad_tmp / "unitdb.dat")
        shutil.copyfile(src / "samples.pcm", bad_tmp / "samples.pcm")
        entries = [
            PayloadEntry(
                rel=name,
                kind="file",
                path=bad_tmp / name,
                size=(bad_tmp / name).stat().st_size,
            )
            for name in packer.PACK_FILES
        ]
        write_deterministic_tar_gz(release / "zarya-voice-sonya-1.0.0.tar.gz", entries)
        bad_lock2 = self.root / "bad-lock2.json"
        bad_lock2.write_text(json.dumps(_lock_for(release)))
        with self.assertRaises(packer.DataAssetError) as ctx:
            packer.build_catalog(
                lock=bad_lock2,
                entry_id="zarya-voice-packs",
                out=self.root / "out-bad-id",
                cache_dir=None,
                release_dir=release,
            )
        self.assertIn("meta.tsv name", str(ctx.exception))


if __name__ == "__main__":
    unittest.main(verbosity=2)
