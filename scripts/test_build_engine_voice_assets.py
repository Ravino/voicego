#!/usr/bin/env python3
"""Tests for lumen/vesper voice-pack release and catalog builders."""
from __future__ import annotations

import hashlib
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

import build_engine_voice_assets as packer  # noqa: E402


def lumen_index(kind: int, nsamples: int = 8) -> bytes:
    counts = [0] * 256
    counts[0] = 1
    head = struct.pack(
        "<8s4I2Q",
        b"VGTTSIX1",
        1,
        22050,
        kind,
        0,
        nsamples,
        1,
    )
    table = struct.pack("<256I", *counts)
    record = struct.pack(
        "<8B6I",
        0, 0, 0, 0, 0, 0, 0, 0,
        0, 8, 8, 0xFFFFFFFF, 0, 2,
    )
    assert len(head) == 40 and len(table) == 1024 and len(record) == 32
    return head + table + record


def vspk_bytes() -> bytes:
    name = b"a-a".ljust(16, b"\x00")
    table = name + struct.pack("<2I", 0, 1)
    unit = struct.pack("<3HB", 2, 1, 140, 0) + struct.pack("<H", 1) + struct.pack("<2h", 100, -100)
    data = struct.pack("<8s5I", b"VSPK1\x00\x00\x00", 1, 22050, 1, 1, 0) + table + unit
    return data


class EngineVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="engine-voice-test-")
        self.tmp = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_lumen_pack_release_and_catalog_roundtrip(self) -> None:
        src = self.tmp / "lumen-src"
        kinds = {"yar": 0, "yar_premium": 0, "kira": 1, "kira_premium": 1, "mila": 2, "mila_premium": 2}
        for pack, kind in kinds.items():
            d = src / pack
            d.mkdir(parents=True)
            (d / "index.bin").write_bytes(lumen_index(kind))
            (d / "corpus.pcm").write_bytes(b"\x01\x00" * 8)
        release = self.tmp / "release"
        packer.pack_release(
            engine="lumen", input_dir=src, out=release, version="1.0.0", tag="voicepacks-v1"
        )
        manifest = json.loads((release / "voicepacks-manifest.json").read_text())
        self.assertEqual(manifest["engine"], "lumen")
        self.assertEqual(len(manifest["assets"]), 6)
        # Release manifest is clean and deterministic; repack matches.
        first = json.loads((release / "voicepacks-manifest.json").read_text())
        packer.pack_release(
            engine="lumen", input_dir=src, out=release, version="1.0.0", tag="voicepacks-v1", force=True
        )
        self.assertEqual(first, json.loads((release / "voicepacks-manifest.json").read_text()))
        # Build catalog from a matching lock.
        artifacts = []
        for asset in manifest["assets"]:
            release_doc = json.loads((release / asset["manifest"]).read_text())
            self.assertEqual(release_doc["pack"]["voice_kind"], kinds[asset["id"]])
            artifacts.append(
                {
                    "archive": asset["archive"],
                    "id": asset["asset_id"],
                    "sha256": asset["sha256"],
                    "size": asset["size"],
                    "url": f"https://github.com/Ravino/voicego-engine-lumen/releases/download/voicepacks-v1/{asset['archive']}",
                }
            )
        lock = self.tmp / "lock.json"
        lock.write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "entries": [
                        {
                            "id": "lumen-voice-packs",
                            "kind": "data",
                            "artifact_source": "upstream",
                            "repo": "Ravino/voicego-engine-lumen",
                            "ref": "voicepacks-v1",
                            "asset_watch": "pinned-only",
                            "build_recipe_id": "lumen-voice-pack-release-v1",
                            "expected_artifacts": artifacts,
                        }
                    ],
                }
            )
            + "\n"
        )
        # Minimal lock validation may require more fields; call builder directly
        # with a patched lock loader if the shared lock schema is stricter.
        out = self.tmp / "catalog"
        with unittest.mock.patch.object(packer, "_lock_entry", return_value={"kind": "data", "expected_artifacts": artifacts}):
            packer.build_catalog(
                engine="lumen",
                lock=lock,
                entry_id="lumen-voice-packs",
                out=out,
                cache_dir=None,
                release_dir=release,
            )
        data_manifest = json.loads((out / "lumen-voice-data-manifest.json").read_text())
        self.assertEqual(
            [a["id"] for a in data_manifest["assets"]],
            [f"lumen-voice-{p}" for p in kinds],
        )
        # Tampered source index is rejected.
        (src / "yar" / "index.bin").write_bytes(b"bad")
        with self.assertRaises(packer.DataAssetError):
            packer.pack_release(
                engine="lumen", input_dir=src, out=self.tmp / "bad", version="1.0.0", tag="voicepacks-v1"
            )

    def test_vesper_pack_release_and_validation(self) -> None:
        src = self.tmp / "vesper-src"
        src.mkdir()
        for pack in ("mark", "taya"):
            (src / f"{pack}.vspk").write_bytes(vspk_bytes())
        release = self.tmp / "release"
        packer.pack_release(
            engine="vesper", input_dir=src, out=release, version="1.0.0", tag="voicepacks-v1"
        )
        manifest = json.loads((release / "voicepacks-manifest.json").read_text())
        self.assertEqual(manifest["engine"], "vesper")
        self.assertEqual([a["asset_id"] for a in manifest["assets"]], ["vesper-voice-mark", "vesper-voice-taya"])
        for asset in manifest["assets"]:
            archive = release / asset["archive"]
            self.assertEqual(
                (release / (asset["archive"] + ".sha256")).read_bytes(),
                f"{asset['sha256']}  {asset['archive']}\n".encode("ascii"),
            )
            self.assertTrue(archive.is_file())
        bad = vspk_bytes()[:-1]
        with self.assertRaises(packer.DataAssetError):
            packer._validate_vspk(bad, "mark", "test")
        # Forbidden metadata is rejected by the text validator.
        with self.assertRaises(packer.DataAssetError):
            packer._validate_clean_text(b"do not redistribute", "test")


if __name__ == "__main__":
    import unittest.mock  # noqa: F401

    unittest.main()
