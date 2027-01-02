#!/usr/bin/env python3
"""Tests for the thin RHVoice voice-pack catalog verifier."""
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

import build_rhvoice_voice_assets as verifier  # noqa: E402
import data_asset_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

REAL_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
BASE_URL = (
    "https://github.com/Ravino/voicego-engine-rhvoice/releases/download/voicepacks-v3/"
)


def make_language_payload(root: Path) -> None:
    root.mkdir(parents=True)
    (root / "language.info").write_text(
        "name=Russian\nformat=1\n", encoding="utf-8"
    )
    for name in (
        "phonemes.xml",
        "labelling.xml",
        "phrasing.dt",
        "pitch-mod.dt",
        "g2p.fst",
        "dict.fst",
    ):
        (root / name).write_bytes(f"rhvoice language fixture {name}\n".encode("ascii"))
    (root / "other").mkdir()
    (root / "other" / "nested.txt").write_bytes(b"nested\n")


def make_voice_payload(root: Path, slug: str, profile: str, *, rate: str = "16000") -> None:
    root.mkdir(parents=True)
    (root / "voice.info").write_text(
        f"name={profile}\nlanguage=Russian\nformat=1\n", encoding="utf-8"
    )
    (root / "voice.params").write_bytes(f"params for {profile}\n".encode("ascii"))
    (root / rate).mkdir()
    (root / rate / "voice.data").write_bytes(
        f"pcm data for {profile}\n".encode("ascii")
    )
    (root / rate / "voice.index").write_bytes(b"index\n")


def make_payloads(root: Path) -> dict[str, Path]:
    payloads: dict[str, Path] = {}
    templates = metadata.asset_templates("rhvoice")
    for index, template in enumerate(templates):
        asset_id = template["id"]
        payload = root / asset_id
        if template["kind"] == "language":
            make_language_payload(payload)
        else:
            slug = template["install_path"].split("/", 1)[1]
            rate = "24000" if index % 2 else "16000"
            make_voice_payload(payload, slug, template["voice"], rate=rate)
        payloads[asset_id] = payload
    return payloads


def make_lock(
    root: Path,
    payloads: dict[str, Path],
    *,
    bad_sha_for: str | None = None,
) -> tuple[Path, Path]:
    root.mkdir(parents=True, exist_ok=True)
    release = root / "release"
    release.mkdir()
    doc = pu.load_lock(REAL_LOCK)
    matches = [
        e
        for e in doc["entries"]
        if isinstance(e, dict) and e.get("id") == "rhvoice-voice-packs"
    ]
    assert len(matches) == 1
    entry = matches[0]
    by_id = {a["id"]: a for a in entry["expected_artifacts"]}
    templates = metadata.asset_templates("rhvoice")
    assert sorted(by_id) == sorted(t["id"] for t in templates)
    for template in templates:
        asset_id = template["id"]
        archive = metadata.data_archive_name(asset_id, template["asset_version"])
        entries = common.collect_payload(payloads[asset_id])
        sha, size = common.write_deterministic_tar_gz(release / archive, entries)
        if bad_sha_for == asset_id:
            sha = "0" * 64
        by_id[asset_id].update(
            {
                "archive": archive,
                "sha256": sha,
                "size": size,
                "url": BASE_URL + archive,
            }
        )
    lock = root / "upstreams.lock.json"
    lock.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return lock, release


class RhvoiceVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="rhvoice-voice-assets-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _build(
        self, lock: Path, release: Path | None, out: Path, *, cache: Path | None = None
    ) -> Path:
        return verifier.build_catalog(
            lock=lock,
            entry_id="rhvoice-voice-packs",
            out=out,
            cache_dir=cache,
            release_dir=release,
        )

    def test_build_catalog_from_release_and_cache(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(self.root / "fixture", payloads)
        out = self.root / "out"
        self._build(lock, release, out)
        templates = metadata.asset_templates("rhvoice")
        expected_names = {"rhvoice-data-manifest.json"}
        for template in templates:
            archive = metadata.data_archive_name(
                template["id"], template["asset_version"]
            )
            expected_names.update({archive, archive + ".sha256"})
            self.assertEqual(
                (out / (archive + ".sha256")).read_text(encoding="ascii"),
                f"{common.sha256_file(release / archive)}  {archive}\n",
            )
        self.assertEqual(
            sorted(p.name for p in out.iterdir()), sorted(expected_names)
        )
        manifest = json.loads(
            (out / "rhvoice-data-manifest.json").read_text(encoding="utf-8")
        )
        self.assertEqual(manifest["schema_version"], 1)
        self.assertEqual(manifest["engine"], "rhvoice")
        self.assertEqual(manifest["recipe"], "rhvoice-voice-pack-release-v1")
        self.assertEqual(manifest["source_revision"], "voicepacks-v3")
        self.assertEqual(
            manifest["source_url"],
            "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v3",
        )
        self.assertEqual(manifest["language"], "Russian")
        self.assertEqual(manifest["language_tag"], "ru")
        assets = manifest["assets"]
        self.assertEqual(
            [a["id"] for a in assets], [t["id"] for t in templates]
        )
        language = assets[0]
        self.assertEqual(language["id"], "rhvoice-lang-ru")
        self.assertEqual(language["kind"], "language")
        self.assertEqual(language["asset_version"], "1.0.0")
        self.assertEqual(language["install_path"], "languages/Russian")
        self.assertEqual(language["build_recipe"], "rhvoice-voice-pack-release-v1")
        self.assertEqual(language["source_revision"], "voicepacks-v3")
        self.assertEqual(language["files"], 8)
        self.assertGreater(language["bytes"], 0)
        self.assertTrue(language["recommended"])
        for asset, template in zip(assets[1:], templates[1:]):
            self.assertEqual(asset["kind"], "voice")
            self.assertEqual(asset["asset_version"], template["asset_version"])
            expected_version = (
                "1.1.0"
                if asset["id"] == "rhvoice-voice-aleksandr-hq"
                else "1.0.0"
            )
            self.assertEqual(asset["asset_version"], expected_version)
            self.assertEqual(asset["install_path"], template["install_path"])
            self.assertEqual(asset["voice"], template["voice"])
            self.assertEqual(asset["language"], "ru")
            self.assertEqual(asset["upstream_language"], "Russian")
            self.assertEqual(asset["requires"], ["rhvoice-lang-ru"])
            self.assertEqual(asset["files"], 4)
            self.assertEqual(
                asset["recommended"], template["id"] == "rhvoice-voice-irina"
            )

        by_id = {asset["id"]: asset for asset in assets}
        for slug, profile in (
            ("dasha-rus", "Dasha-Rus"),
            ("lyudmila-rus", "Lyudmila-Rus"),
            ("michal-rus", "Michal-Rus"),
            ("ryhor-rus", "Ryhor-Rus"),
            ("seva", "Seva"),
        ):
            asset = by_id[f"rhvoice-voice-{slug}"]
            self.assertEqual(asset["asset_version"], "1.0.0")
            self.assertEqual(asset["voice"], profile)
            self.assertEqual(asset["install_path"], f"voices/{slug}")
            self.assertTrue(asset["archive"].endswith("-1.0.0.tar.gz"))
        self.assertEqual(by_id["rhvoice-voice-dasha-rus"]["license"], "CC-BY-SA-4.0")
        self.assertEqual(by_id["rhvoice-voice-lyudmila-rus"]["license"], "CC-BY-NC-SA-4.0")
        self.assertEqual(by_id["rhvoice-voice-seva"]["license"], "CC-BY-NC-ND-4.0")

        cache = self.root / "cache"
        cache.mkdir()
        for asset in assets:
            shutil.copyfile(
                release / asset["archive"], cache / asset["sha256"]
            )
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

    def test_rejects_tampered_digest_and_bad_payloads(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(
            self.root / "bad-sha", payloads, bad_sha_for="rhvoice-voice-anna"
        )
        self._cli_failure(
            lock, release, self.root / "out-bad-sha", "does not match lock"
        )

        bad_lang = make_payloads(self.root / "bad-lang")
        (bad_lang["rhvoice-lang-ru"] / "phonemes.xml").unlink()
        lock2, release2 = make_lock(self.root / "bad-lang-fixture", bad_lang)
        self._cli_failure(
            lock2,
            release2,
            self.root / "out-bad-lang",
            "missing required regular file",
        )

        forbidden_lang = make_payloads(self.root / "forbidden-lang")
        (forbidden_lang["rhvoice-lang-ru"] / "voice.info").write_text(
            "name=Bad\n", encoding="utf-8"
        )
        lock3, release3 = make_lock(self.root / "forbidden-lang-fixture", forbidden_lang)
        self._cli_failure(
            lock3,
            release3,
            self.root / "out-forbidden-lang",
            "forbidden root entry",
        )

        bad_voice = make_payloads(self.root / "bad-voice")
        for rate in ("16000", "24000"):
            rate_dir = bad_voice["rhvoice-voice-aleksandr"] / rate
            if rate_dir.exists():
                shutil.rmtree(rate_dir)
        lock4, release4 = make_lock(self.root / "bad-voice-fixture", bad_voice)
        self._cli_failure(
            lock4,
            release4,
            self.root / "out-bad-voice",
            "has neither a 16000/ nor a 24000/ sample directory",
        )

        wrong_lang = make_payloads(self.root / "wrong-lang")
        info = wrong_lang["rhvoice-voice-anna"] / "voice.info"
        info.write_text(
            "name=Anna\nlanguage=English\nformat=1\n", encoding="utf-8"
        )
        lock5, release5 = make_lock(self.root / "wrong-lang-fixture", wrong_lang)
        self._cli_failure(
            lock5,
            release5,
            self.root / "out-wrong-lang",
            "does not match language payload",
        )

    def test_verify_data_assets_new_recipe_requires_sidecars(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(self.root / "fixture", payloads)
        out = self.root / "catalog"
        self._build(lock, release, out)
        data_root = self.root / "data-root"
        shutil.copytree(out, data_root / "rhvoice")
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
            "rhvoice",
        ]
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("rhvoice=24", proc.stdout)
        sidecar = data_root / "rhvoice" / "rhvoice-lang-ru-1.0.0.tar.gz.sha256"
        sidecar.unlink()
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("rhvoice data sidecar", proc.stderr)

        # ADR-0024 Phase 5: the removed legacy recipe is rejected even without
        # sidecars; only the external voice-pack release recipe is accepted.
        for old_sidecar in (data_root / "rhvoice").glob("*.sha256"):
            old_sidecar.unlink()
        manifest_path = data_root / "rhvoice" / "rhvoice-data-manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        manifest["recipe"] = "rhvoice-data-build-v1"
        for asset in manifest["assets"]:
            asset["build_recipe"] = "rhvoice-data-build-v1"
        manifest_path.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("rhvoice manifest recipe", proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
