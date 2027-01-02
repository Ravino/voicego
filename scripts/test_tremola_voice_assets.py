#!/usr/bin/env python3
"""Tests for the Tremola full voice-pack release/catalog packing script."""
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

import build_tremola_voice_assets as packer  # noqa: E402
import data_asset_common  # noqa: E402
import pin_voicepack_release as pinner  # noqa: E402
import plugin_upstreams as pu  # noqa: E402


def _pcm_and_units() -> tuple[bytes, list[dict[str, object]]]:
    pcm = bytearray()
    units: list[dict[str, object]] = []
    for index in range(packer.EXPECTED_UNIT_COUNT):
        offset = len(pcm)
        pcm += struct.pack("<I", 1)
        pcm += struct.pack("<h", (index % 100) + 1)
        units.append({"id": f"unit-{index:03d}", "pcm_offset": offset, "pcm_samples": 1})
    return bytes(pcm), units


def _pack_files() -> dict[str, bytes]:
    voices = ", ".join(packer.EXPECTED_VOICES)
    meta = "\n".join(
        [
            "name\tfull",
            "engine\ttremola",
            "language\tru",
            "sample_rate\t22050",
            "channels\t1",
            "sample_format\ts16le",
            "version\t1.0.2",
            f"voices\t{voices}",
        ]
    ) + "\n"
    pack_doc = {
        "format": "voicego.tremola.voicepack",
        "version": 1,
        "id": "full",
        "name": "Tremola Russian Character Voices",
        "engine": "tremola",
        "language": "ru",
        "sample_rate": 22050,
        "channels": 1,
        "sample_format": "s16le",
        "bits_per_sample": 16,
        "default_voice": "diktor",
        "voices": [
            {
                "id": voice,
                "timbre": index % 10,
                "speed": index % 10,
                "default": voice == "diktor",
            }
            for index, voice in enumerate(packer.EXPECTED_VOICES)
        ],
        "dictionaries": dict(packer.DICTIONARY_FILES),
        "meta_file": "meta.tsv",
        "manifest_file": "manifest.json",
        "engine_file": "engine.json",
        "frontend_file": "frontend_tables.json",
        "pcm_file": "voice.pcm",
        "banks_file": "builtin_banks.bin",
        "preset_table": [[0] * 6 for _ in range(10)],
    }
    pcm, units = _pcm_and_units()
    manifest_doc = {
        "format": "tremola-pack/1",
        "pcm_file": "voice.pcm",
        "sample_rate": 22050,
        "channels": 1,
        "bits_per_sample": 16,
        "dictionaries": dict(packer.DICTIONARY_FILES),
        "units": units,
        "provenance": {"units_total": len(units)},
    }
    files: dict[str, bytes] = {
        "meta.tsv": meta.encode("utf-8"),
        "pack.json": (json.dumps(pack_doc, indent=2, sort_keys=True) + "\n").encode("utf-8"),
        "manifest.json": (json.dumps(manifest_doc, indent=2, sort_keys=True) + "\n").encode("utf-8"),
        "engine.json": (json.dumps({"format": "tremola-engine/1"}, sort_keys=True) + "\n").encode("utf-8"),
        "frontend_tables.json": b"{}\n",
        "builtin_banks.bin": b"bank-data\n",
        "voice.pcm": pcm,
    }
    for rel in packer.DICTIONARY_FILES.values():
        if rel == "dicts/en_front.bin":
            files[rel] = b"TREMENF1" + b"\x00" * 16
        else:
            files[rel] = b"word\t1\n"
    return files


def _write_pack(root: Path, **overrides: bytes) -> None:
    files = _pack_files()
    files.update(overrides)
    for rel, data in files.items():
        path = root / rel
        path.parent.mkdir(mode=0o755, parents=True, exist_ok=True)
        path.write_bytes(data)


def _lock_for(release_dir: Path, *, mutate_sha: bool = False) -> dict:
    archive = "tremola-voice-full-1.0.2.tar.gz"
    data = (release_dir / archive).read_bytes()
    sha = "0" * 64 if mutate_sha else packer._sha256_bytes(data)
    return {
        "schema_version": 1,
        "entries": [
            {
                "id": "tremola-voice-packs",
                "kind": "data",
                "repo": "Ravino/voicego-engine-tremola",
                "ref": "voicepacks-v1",
                "source_url": "https://github.com/Ravino/voicego-engine-tremola/releases/tag/voicepacks-v1",
                "license": "test",
                "watched": "releases",
                "track_latest": True,
                "release_tag_pattern": r"^voicepacks-v[0-9]+$",
                "asset_watch": "pinned-only",
                "artifact_source": "upstream",
                "build_recipe_id": "tremola-voice-pack-release-v1",
                "notes": "test",
                "expected_artifacts": [
                    {
                        "archive": archive,
                        "id": "tremola-voice-full",
                        "sha256": sha,
                        "size": len(data),
                        "url": "https://github.com/Ravino/voicego-engine-tremola/releases/download/voicepacks-v1/"
                        + archive,
                    }
                ],
            }
        ],
    }


class TremolaVoicePinTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="tremola-voice-pin-test-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _release(self) -> Path:
        src = self.root / "pack" / "full"
        _write_pack(src)
        release = self.root / "release"
        packer.pack_release(
            pack_dir=src,
            out=release,
            version="1.0.2",
            tag="voicepacks-v1",
        )
        return release

    def _stale_shared_index(self, release: Path) -> None:
        stale = json.loads((release / "voicepacks-manifest.json").read_text(encoding="utf-8"))
        stale["asset_version"] = "1.0.0"
        stale["assets"][0]["asset_version"] = "1.0.0"
        stale["assets"][0]["archive"] = "tremola-voice-full-1.0.0.tar.gz"
        (release / "voicepacks-manifest.json").write_text(
            json.dumps(stale, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )

    def test_pin_uses_per_asset_manifest_when_shared_index_is_older(self) -> None:
        release = self._release()
        entry = pinner.build_entry("tremola", release, None, None)
        self.assertEqual(entry["ref"], "voicepacks-v1")
        self.assertEqual(entry["expected_artifacts"][0]["archive"], "tremola-voice-full-1.0.2.tar.gz")

        self._stale_shared_index(release)
        entry = pinner.build_entry("tremola", release, None, None)
        art = entry["expected_artifacts"][0]
        archive = "tremola-voice-full-1.0.2.tar.gz"
        data = (release / archive).read_bytes()
        self.assertEqual(art["id"], "tremola-voice-full")
        self.assertEqual(art["archive"], archive)
        self.assertEqual(art["sha256"], packer._sha256_bytes(data))
        self.assertEqual(art["size"], len(data))
        self.assertEqual(
            art["url"],
            "https://github.com/Ravino/voicego-engine-tremola/releases/download/voicepacks-v1/"
            + archive,
        )
        lock = {"schema_version": 1, "entries": [entry]}
        self.assertEqual(pu.validate_lock(lock), [])

    def test_pin_uses_versioned_combined_manifest(self) -> None:
        release = self._release()
        combined = json.loads((release / "voicepacks-manifest.json").read_text(encoding="utf-8"))
        self._stale_shared_index(release)
        (release / "voicepacks-manifest-1.0.2.json").write_text(
            json.dumps(combined, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        (release / "tremola-voice-full-1.0.2.manifest.json").unlink()
        entry = pinner.build_entry("tremola", release, None, None)
        self.assertEqual(entry["expected_artifacts"][0]["archive"], "tremola-voice-full-1.0.2.tar.gz")

    def test_pin_rejects_stale_index_without_versioned_assets(self) -> None:
        release = self._release()
        self._stale_shared_index(release)
        (release / "tremola-voice-full-1.0.2.manifest.json").unlink()
        with self.assertRaises(pinner.PinError) as ctx:
            pinner.build_entry("tremola", release, None, None)
        self.assertIn("1.0.2", str(ctx.exception))


class TremolaVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="tremola-voice-test-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def test_pack_release_and_build_catalog_from_release_and_cache(self) -> None:
        src = self.root / "pack" / "full"
        _write_pack(src)
        release = self.root / "release"
        packer.pack_release(
            pack_dir=src,
            out=release,
            version="1.0.2",
            tag="voicepacks-v1",
        )
        names = sorted(p.name for p in release.iterdir())
        for name in (
            "tremola-voice-full-1.0.2.tar.gz",
            "tremola-voice-full-1.0.2.tar.gz.sha256",
            "tremola-voice-full-1.0.2.manifest.json",
            "voicepacks-manifest.json",
            "SHA256SUMS",
        ):
            self.assertIn(name, names)

        again = self.root / "release-again"
        packer.pack_release(
            pack_dir=src,
            out=again,
            version="1.0.2",
            tag="voicepacks-v1",
        )
        for name in (
            "tremola-voice-full-1.0.2.tar.gz",
            "voicepacks-manifest.json",
            "SHA256SUMS",
        ):
            self.assertEqual((release / name).read_bytes(), (again / name).read_bytes())

        release_manifest = json.loads(
            (release / "voicepacks-manifest.json").read_text(encoding="utf-8")
        )
        self.assertEqual(release_manifest["name"], "tremola-voicepacks")
        self.assertEqual(release_manifest["assets"][0]["id"], "full")
        self.assertEqual(release_manifest["assets"][0]["sample_rate"], 22050)
        self.assertEqual(
            release_manifest["assets"][0]["voices"], list(packer.EXPECTED_VOICES)
        )
        self.assertEqual(release_manifest["asset_version"], "1.0.2")
        per_pack = json.loads(
            (release / "tremola-voice-full-1.0.2.manifest.json").read_text(encoding="utf-8")
        )
        self.assertEqual(per_pack["asset_version"], "1.0.2")
        self.assertEqual(len(per_pack["files"]), 15)
        self.assertIn("dicts/en_front.bin", [f["path"] for f in per_pack["files"]])
        self.assertTrue(per_pack["pack"]["has_en_front"])

        lock_doc = _lock_for(release)
        lock_path = self.root / "upstreams.lock.json"
        lock_path.write_text(json.dumps(lock_doc), encoding="utf-8")
        pu.validate_lock(lock_doc)

        out = self.root / "catalog"
        packer.build_catalog(
            lock=lock_path,
            entry_id="tremola-voice-packs",
            out=out,
            cache_dir=self.root / "cache",
            release_dir=release,
        )
        catalog_names = sorted(p.name for p in out.iterdir())
        for name in (
            "tremola-voice-full-1.0.2.tar.gz",
            "tremola-voice-full-1.0.2.tar.gz.sha256",
            "tremola-voice-data-manifest.json",
        ):
            self.assertIn(name, catalog_names)
        manifest = json.loads(
            (out / "tremola-voice-data-manifest.json").read_text(encoding="utf-8")
        )
        self.assertEqual(manifest["engine"], "tremola")
        self.assertEqual(manifest["recipe"], "tremola-voice-pack-release-v1")
        self.assertEqual([a["id"] for a in manifest["assets"]], ["tremola-voice-full"])
        asset = manifest["assets"][0]
        self.assertEqual(asset["install_path"], "full")
        self.assertEqual(asset["voice"], "full")
        self.assertEqual(asset["files"], 15)
        self.assertEqual(asset["kind"], "voice")
        self.assertEqual(asset["license_class"], "unknown")

        cache = self.root / "cache"
        cache.mkdir(mode=0o755)
        data = (release / "tremola-voice-full-1.0.2.tar.gz").read_bytes()
        (cache / packer._sha256_bytes(data)).write_bytes(data)
        out_cache = self.root / "catalog-cache"
        packer.build_catalog(
            lock=lock_path,
            entry_id="tremola-voice-packs",
            out=out_cache,
            cache_dir=cache,
            release_dir=None,
        )
        self.assertEqual(
            (out / "tremola-voice-data-manifest.json").read_bytes(),
            (out_cache / "tremola-voice-data-manifest.json").read_bytes(),
        )

    def test_rejects_vendor_private_and_bad_packs(self) -> None:
        vendor_term = "voca" + "lizer"
        base = _pack_files()
        pack_doc = json.loads(base["pack.json"])
        manifest_doc = json.loads(base["manifest.json"])

        def mutated_pack(**changes: object) -> bytes:
            doc = dict(pack_doc)
            doc.update(changes)
            return (json.dumps(doc, sort_keys=True) + "\n").encode("utf-8")

        def mutated_manifest(**changes: object) -> bytes:
            doc = dict(manifest_doc)
            doc.update(changes)
            return (json.dumps(doc, sort_keys=True) + "\n").encode("utf-8")

        bad_units = list(manifest_doc["units"])
        bad_units[0] = dict(bad_units[0], pcm_offset=4)
        header_mismatch = bytearray(base["voice.pcm"])
        header_mismatch[:4] = struct.pack("<I", 2)
        meta_vendor = base["meta.tsv"].replace(b"full", vendor_term.encode("ascii"), 1)
        meta_private = base["meta.tsv"] + b"note\tprivate/local only\n"
        wrong_voices = [dict(v) for v in pack_doc["voices"]]
        wrong_voices[0], wrong_voices[1] = wrong_voices[1], wrong_voices[0]

        bad_cases = {
            "vendor_name": dict(
                **{"meta.tsv": meta_vendor}
            ),
            "private_meta": dict(**{"meta.tsv": meta_private}),
            "wrong_default": dict(
                **{"pack.json": mutated_pack(default_voice="petrovich")}
            ),
            "wrong_voice_order": dict(
                **{"pack.json": mutated_pack(voices=wrong_voices)}
            ),
            "non_contiguous_units": dict(
                **{"manifest.json": mutated_manifest(units=bad_units)}
            ),
            "pcm_header_mismatch": dict(
                **{"voice.pcm": bytes(header_mismatch)}
            ),
            "bad_en_front_magic": dict(
                **{"dicts/en_front.bin": b"BADMAGIC" + b"\x00" * 16}
            ),
            "wrong_sample_rate": dict(
                **{"meta.tsv": base["meta.tsv"].replace(b"22050", b"16000", 1)}
            ),
        }
        for case, overrides in bad_cases.items():
            with self.subTest(case=case):
                root = self.root / case
                src = root / "pack" / "full"
                _write_pack(src, **overrides)
                with self.assertRaises(data_asset_common.DataAssetError):
                    packer.pack_release(
                        pack_dir=src,
                        out=root / "out",
                        version="1.0.2",
                        tag="voicepacks-v1",
                    )

    def test_rejects_tampered_lock_and_extra_files(self) -> None:
        src = self.root / "pack" / "full"
        _write_pack(src)
        release = self.root / "release"
        packer.pack_release(
            pack_dir=src,
            out=release,
            version="1.0.2",
            tag="voicepacks-v1",
        )
        lock_path = self.root / "tampered.lock.json"
        lock_path.write_text(
            json.dumps(_lock_for(release, mutate_sha=True)), encoding="utf-8"
        )
        with self.assertRaises(data_asset_common.DataAssetError):
            packer.build_catalog(
                lock=lock_path,
                entry_id="tremola-voice-packs",
                out=self.root / "out-tampered",
                cache_dir=self.root / "cache",
                release_dir=release,
            )

        bad_src = self.root / "bad-src"
        _write_pack(bad_src)
        (bad_src / "extra.txt").write_text("nope", encoding="utf-8")
        with self.assertRaises(data_asset_common.DataAssetError):
            packer.pack_release(
                pack_dir=bad_src,
                out=self.root / "out-extra",
                version="1.0.2",
                tag="voicepacks-v1",
            )


if __name__ == "__main__":
    unittest.main()
