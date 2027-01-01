#!/usr/bin/env python3
"""Tests for the thin classic eSpeak voice-pack catalog verifier."""
from __future__ import annotations

import contextlib
import io
import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_espeak_voice_assets as verifier  # noqa: E402
import data_asset_common as common  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

REAL_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
ARCHIVE = "espeak-data-1.0.1.tar.gz"


def make_payload(root: Path) -> None:
    root.mkdir(parents=True)
    for name in (
        "phondata",
        "phonindex",
        "phontab",
        "phondata-manifest",
        "intonations",
        "en_dict",
    ):
        (root / name).write_bytes(f"classic espeak fixture {name}\n".encode("ascii"))
    voices = root / "voices"
    voices.mkdir()
    (voices / "en").write_bytes(b"name english\nlanguage en\n")


def pack_payload(payload: Path, archive: Path) -> tuple[str, int]:
    entries = common.collect_payload(payload)
    return common.write_deterministic_tar_gz(archive, entries)


def make_lock(root: Path, payload: Path, *, bad_sha: bool = False) -> tuple[Path, Path]:
    root.mkdir(parents=True, exist_ok=True)
    release = root / "release"
    release.mkdir()
    archive = release / ARCHIVE
    sha, size = pack_payload(payload, archive)
    if bad_sha:
        sha = "0" * 64
    doc = pu.load_lock(REAL_LOCK)
    entries = doc["entries"]
    matches = [e for e in entries if isinstance(e, dict) and e.get("id") == "espeak-voice-packs"]
    assert len(matches) == 1
    entry = matches[0]
    artifacts = entry["expected_artifacts"]
    assert len(artifacts) == 1
    artifacts[0].update(
        {
            "archive": ARCHIVE,
            "id": "espeak-data",
            "sha256": sha,
            "size": size,
            "url": "https://github.com/Ravino/voicego-engine-espeak/releases/download/"
            "voicepacks-v1/" + ARCHIVE,
        }
    )
    lock = root / "upstreams.lock.json"
    lock.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return lock, release


class EspeakVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="espeak-voice-assets-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _build(self, lock: Path, release: Path | None, out: Path, *, cache: Path | None = None) -> Path:
        return verifier.build_catalog(
            lock=lock,
            entry_id="espeak-voice-packs",
            out=out,
            cache_dir=cache,
            release_dir=release,
        )

    def test_build_catalog_from_release_and_cache(self) -> None:
        payload = self.root / "payload"
        make_payload(payload)
        lock, release = make_lock(self.root, payload)
        out = self.root / "out"
        self._build(lock, release, out)
        self.assertEqual(
            sorted(p.name for p in out.iterdir()),
            sorted([ARCHIVE, ARCHIVE + ".sha256", "espeak-data-manifest.json"]),
        )
        self.assertEqual(
            (out / (ARCHIVE + ".sha256")).read_text(encoding="ascii"),
            f"{common.sha256_file(release / ARCHIVE)}  {ARCHIVE}\n",
        )
        manifest = json.loads((out / "espeak-data-manifest.json").read_text(encoding="utf-8"))
        self.assertEqual(manifest["schema_version"], 1)
        self.assertEqual(manifest["engine"], "espeak")
        self.assertEqual(manifest["recipe"], "espeak-voice-pack-release-v1")
        self.assertEqual(manifest["source_revision"], "voicepacks-v1")
        self.assertEqual(
            manifest["source_url"],
            "https://github.com/Ravino/voicego-engine-espeak/releases/tag/voicepacks-v1",
        )
        assets = manifest["assets"]
        self.assertEqual([a["id"] for a in assets], ["espeak-data"])
        asset = assets[0]
        self.assertEqual(asset["asset_version"], "1.0.1")
        self.assertEqual(asset["install_path"], "espeak-data")
        self.assertEqual(asset["build_recipe"], "espeak-voice-pack-release-v1")
        self.assertEqual(asset["sha256"], common.sha256_file(release / ARCHIVE))
        self.assertEqual(asset["size"], (release / ARCHIVE).stat().st_size)
        self.assertEqual(asset["files"], 7)
        self.assertGreater(asset["bytes"], 0)
        self.assertTrue(asset["recommended"])

        # Same pinned archive resolved through the verified cache, no release dir.
        cache = self.root / "cache"
        cache.mkdir()
        shutil.copyfile(release / ARCHIVE, cache / asset["sha256"])
        cached = self.root / "out-cache"
        self._build(lock, None, cached, cache=cache)
        for name in sorted(p.name for p in out.iterdir()):
            self.assertEqual((out / name).read_bytes(), (cached / name).read_bytes(), name)

    def _cli_failure(self, lock: Path, release: Path, out: Path, needle: str) -> None:
        stderr = io.StringIO()
        stdout = io.StringIO()
        with contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(stdout):
            rc = verifier.main(
                [
                    "build-catalog",
                    "--lock",
                    str(lock),
                    "--release-dir",
                    str(release),
                    "--out",
                    str(out),
                ]
            )
        self.assertEqual(rc, 1)
        self.assertEqual(stdout.getvalue(), "")
        self.assertIn(needle, stderr.getvalue())

    def test_rejects_tampered_digest_and_bad_payload(self) -> None:
        payload = self.root / "payload"
        make_payload(payload)
        lock, release = make_lock(self.root, payload, bad_sha=True)
        self._cli_failure(
            lock, release, self.root / "out-bad-sha", "does not match lock"
        )

        bad_payload = self.root / "bad-payload"
        make_payload(bad_payload)
        (bad_payload / "phondata").unlink()
        lock2, release2 = make_lock(self.root / "bad", bad_payload)
        self._cli_failure(
            lock2,
            release2,
            self.root / "out-bad-payload",
            "missing required regular file",
        )

        forbidden = self.root / "forbidden-payload"
        make_payload(forbidden)
        (forbidden / "espeak-ng-data").mkdir()
        (forbidden / "espeak-ng-data" / "x").write_bytes(b"x\n")
        lock3, release3 = make_lock(self.root / "forbidden", forbidden)
        self._cli_failure(
            lock3,
            release3,
            self.root / "out-forbidden",
            "forbidden root entry",
        )

    def test_verify_data_assets_new_recipe_requires_sidecar(self) -> None:
        payload = self.root / "payload"
        make_payload(payload)
        lock, release = make_lock(self.root, payload)
        out = self.root / "catalog"
        self._build(lock, release, out)
        data_root = self.root / "data-root"
        shutil.copytree(out, data_root / "espeak")
        script = SCRIPT_DIR / "verify_data_assets.py"
        cmd = [
            sys.executable,
            "-B",
            str(script),
            "--data-root",
            str(data_root),
            "--lock",
            str(lock),
            "--engines",
            "espeak",
        ]
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("espeak=1", proc.stdout)
        (data_root / "espeak" / (ARCHIVE + ".sha256")).unlink()
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("espeak data sidecar", proc.stderr)

        # ADR-0024 Phase 5: the removed legacy recipe is rejected even without
        # sidecars; only the external voice-pack release recipe is accepted.
        manifest_path = data_root / "espeak" / "espeak-data-manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        manifest["recipe"] = "espeak-classic-data-build-v1"
        manifest["assets"][0]["build_recipe"] = "espeak-classic-data-build-v1"
        manifest_path.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("espeak manifest recipe", proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
