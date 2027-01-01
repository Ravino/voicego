#!/usr/bin/env python3
"""Tests for the thin classical Piper model catalog verifier."""
from __future__ import annotations

import contextlib
import gzip
import io
import json
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_piper_voice_assets as verifier  # noqa: E402
import data_asset_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

REAL_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
BASE_URL = (
    "https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/"
)


def make_payload(root: Path, asset_id: str) -> None:
    root.mkdir(parents=True)
    (root / f"{asset_id}.onnx").write_bytes(
        f"vits model fixture {asset_id}\n".encode("ascii")
    )
    (root / f"{asset_id}.onnx.json").write_text(
        json.dumps({"model_type": "vits", "language": "fixture"}, indent=2) + "\n",
        encoding="utf-8",
    )
    (root / "tokens.txt").write_bytes(b"0 _\n1 a\n")
    data = root / "espeak-ng-data"
    data.mkdir()
    (data / "phontab").write_bytes(f"phon table for {asset_id}\n".encode("ascii"))
    (data / "voices").mkdir()
    (data / "voices" / "fixture").write_bytes(b"name fixture\n")


def pack_payload(payload: Path, archive: Path, asset_id: str) -> tuple[str, int]:
    expected_root = f"vits-piper-{asset_id}"
    entries = [common.PayloadEntry(rel=expected_root, kind="dir", path=payload, size=0)]
    for entry in common.collect_payload(payload):
        entries.append(
            common.PayloadEntry(
                rel=f"{expected_root}/{entry.rel}",
                kind=entry.kind,
                path=entry.path,
                size=entry.size,
            )
        )
    return common.write_deterministic_tar_gz(archive, entries)


def make_payloads(root: Path) -> dict[str, Path]:
    payloads: dict[str, Path] = {}
    for template in metadata.asset_templates("piper"):
        asset_id = template["id"]
        payload = root / f"vits-piper-{asset_id}"
        make_payload(payload, asset_id)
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
        if isinstance(e, dict) and e.get("id") == "piper-voice-packs"
    ]
    assert len(matches) == 1
    entry = matches[0]
    by_id = {a["id"]: a for a in entry["expected_artifacts"]}
    templates = metadata.asset_templates("piper")
    assert sorted(by_id) == sorted(t["id"] for t in templates)
    for template in templates:
        asset_id = template["id"]
        archive = metadata.data_archive_name(asset_id, template["asset_version"])
        sha, size = pack_payload(payloads[asset_id], release / archive, asset_id)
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


class PiperVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="piper-voice-assets-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _build(
        self, lock: Path, release: Path | None, out: Path, *, cache: Path | None = None
    ) -> Path:
        return verifier.build_catalog(
            lock=lock,
            entry_id="piper-voice-packs",
            out=out,
            cache_dir=cache,
            release_dir=release,
        )

    def test_build_catalog_from_release_and_cache(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(self.root / "fixture", payloads)
        out = self.root / "out"
        self._build(lock, release, out)
        # Option B: model archives stay hosted on the engine release, so only
        # the data manifest is staged in the catalog output directory.
        self.assertEqual(
            sorted(p.name for p in out.iterdir()), ["piper-data-manifest.json"]
        )
        manifest = json.loads(
            (out / "piper-data-manifest.json").read_text(encoding="utf-8")
        )
        self.assertEqual(manifest["schema_version"], 1)
        self.assertEqual(manifest["engine"], "piper")
        self.assertEqual(manifest["recipe"], "piper-model-release-v1")
        self.assertEqual(manifest["source_revision"], "voicepacks-v1")
        self.assertEqual(
            manifest["source_url"],
            "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1",
        )
        templates = metadata.asset_templates("piper")
        assets = manifest["assets"]
        self.assertEqual([a["id"] for a in assets], [t["id"] for t in templates])
        by_id = {a["id"]: a for a in assets}
        irina = by_id["ru_RU-irina-medium"]
        self.assertEqual(irina["kind"], "model")
        self.assertEqual(irina["asset_version"], "1.1.0")
        self.assertEqual(irina["archive"], "ru_RU-irina-medium-1.1.0.tar.gz")
        self.assertEqual(irina["install_path"], "vits-piper-ru_RU-irina-medium")
        self.assertEqual(irina["language"], "ru-RU")
        self.assertEqual(irina["voice"], "ru_RU-irina-medium")
        self.assertEqual(irina["build_recipe"], "piper-model-release-v1")
        self.assertEqual(irina["source_revision"], "voicepacks-v1")
        self.assertEqual(irina["source_url"], metadata.PIPER_MODEL_SOURCE_URL)
        self.assertNotIn("url", irina)
        self.assertTrue(irina["recommended"])
        self.assertEqual(irina["files"], 5)
        self.assertGreater(irina["bytes"], 0)
        for asset, template in zip(assets, templates):
            self.assertEqual(asset["id"], template["id"])
            self.assertEqual(asset["kind"], template["kind"])
            self.assertEqual(asset["asset_version"], template["asset_version"])
            self.assertEqual(asset["install_path"], template["install_path"])
            self.assertEqual(asset["language"], template["language"])
            self.assertEqual(asset["voice"], template["voice"])
            self.assertEqual(asset["recommended"], template["recommended"])
            self.assertEqual(asset["sha256"], common.sha256_file(
                release / asset["archive"]
            ))
            pinned = {
                a["id"]: a for a in (
                    e for e in pu.load_lock(lock)["entries"]
                    if isinstance(e, dict) and e.get("id") == "piper-voice-packs"
                ).__next__()["expected_artifacts"]
            }[asset["id"]]
            self.assertEqual(pinned["url"], BASE_URL + asset["archive"])
            self.assertEqual(pinned["sha256"], asset["sha256"])
            self.assertEqual(pinned["size"], asset["size"])

        # Same pinned archives resolved through the verified cache, no release dir.
        cache = self.root / "cache"
        cache.mkdir()
        for asset in assets:
            shutil.copyfile(release / asset["archive"], cache / asset["sha256"])
        cached = self.root / "out-cache"
        self._build(lock, None, cached, cache=cache)
        self.assertEqual(
            (out / "piper-data-manifest.json").read_bytes(),
            (cached / "piper-data-manifest.json").read_bytes(),
        )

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

    def test_rejects_tampered_digest_bad_url_and_bad_payloads(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(
            self.root / "bad-sha", payloads, bad_sha_for="en_US-amy-low"
        )
        self._cli_failure(
            lock, release, self.root / "out-bad-sha", "does not match lock"
        )

        bad_url_root = self.root / "bad-url"
        lock_url, release_url = make_lock(bad_url_root, payloads)
        doc = pu.load_lock(lock_url)
        entry = [
            e for e in doc["entries"] if isinstance(e, dict)
            and e.get("id") == "piper-voice-packs"
        ][0]
        entry["expected_artifacts"][0]["url"] = (
            "https://github.com/Ravino/voicego-engine-piper/releases/download/"
            "voicepacks-v1/other-1.1.0.tar.gz"
        )
        lock_url.write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        self._cli_failure(
            lock_url, release_url, self.root / "out-bad-url", "url "
        )

        bad_missing = make_payloads(self.root / "bad-missing")
        (bad_missing["de_DE-thorsten-medium"] / "tokens.txt").unlink()
        lock2, release2 = make_lock(self.root / "bad-missing-fixture", bad_missing)
        self._cli_failure(
            lock2, release2, self.root / "out-bad-missing",
            "missing required regular file",
        )

        bad_root = make_payloads(self.root / "bad-root")
        lock3, release3 = make_lock(self.root / "bad-root-fixture", bad_root)
        wrong_asset = "en_US-lessac-medium"
        wrong_archive = release3 / "en_US-lessac-medium-1.1.0.tar.gz"
        entries = [
            common.PayloadEntry(rel="wrong-root", kind="dir",
                                path=bad_root[wrong_asset], size=0)
        ]
        for entry in common.collect_payload(bad_root[wrong_asset]):
            entries.append(
                common.PayloadEntry(
                    rel=f"wrong-root/{entry.rel}",
                    kind=entry.kind,
                    path=entry.path,
                    size=entry.size,
                )
            )
        wrong_sha, wrong_size = common.write_deterministic_tar_gz(
            wrong_archive, entries
        )
        doc3 = pu.load_lock(lock3)
        entry3 = [
            e for e in doc3["entries"] if isinstance(e, dict)
            and e.get("id") == "piper-voice-packs"
        ][0]
        for art in entry3["expected_artifacts"]:
            if art["id"] == wrong_asset:
                art["sha256"] = wrong_sha
                art["size"] = wrong_size
        lock3.write_text(
            json.dumps(doc3, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        self._cli_failure(
            lock3, release3, self.root / "out-bad-root", "archive root"
        )

        bad_data = make_payloads(self.root / "bad-data")
        shutil.rmtree(bad_data["ru_RU-irina-medium"] / "espeak-ng-data")
        (bad_data["ru_RU-irina-medium"] / "espeak-ng-data").write_bytes(b"not a dir\n")
        lock4, release4 = make_lock(self.root / "bad-data-fixture", bad_data)
        self._cli_failure(
            lock4, release4, self.root / "out-bad-data",
            "missing required espeak-ng-data/ directory",
        )

        # Repack parity: an archive with the same payload but non-deterministic
        # gzip metadata is rejected even when its lock digest matches its bytes.
        payloads5 = make_payloads(self.root / "payloads-nondet")
        fixture5 = self.root / "nondet"
        fixture5.mkdir(parents=True)
        release5 = fixture5 / "release"
        release5.mkdir()
        doc5 = pu.load_lock(REAL_LOCK)
        entry5 = [
            e for e in doc5["entries"] if isinstance(e, dict)
            and e.get("id") == "piper-voice-packs"
        ][0]
        by_id5 = {a["id"]: a for a in entry5["expected_artifacts"]}
        templates = metadata.asset_templates("piper")
        for index, template in enumerate(templates):
            asset_id = template["id"]
            archive = metadata.data_archive_name(asset_id, template["asset_version"])
            payload = payloads5[asset_id]
            dest = release5 / archive
            if index == 0:
                root_name = f"vits-piper-{asset_id}"
                with dest.open("wb") as raw:
                    with gzip.GzipFile(fileobj=raw, mode="wb", mtime=12345) as gz:
                        with tarfile.open(fileobj=gz, mode="w") as tf:
                            def add(path: Path, rel: str) -> None:
                                info = tf.gettarinfo(str(path), arcname=rel)
                                info.uid = info.gid = 0
                                info.uname = info.gname = ""
                                if path.is_file():
                                    with path.open("rb") as fh:
                                        tf.addfile(info, fh)
                                else:
                                    tf.addfile(info)
                            add(payload, root_name)
                            for child in sorted(payload.rglob("*")):
                                add(child, f"{root_name}/{child.relative_to(payload).as_posix()}")
                sha5 = common.sha256_file(dest)
                size5 = dest.stat().st_size
            else:
                sha5, size5 = pack_payload(payload, dest, asset_id)
            by_id5[asset_id].update(
                {
                    "archive": archive,
                    "sha256": sha5,
                    "size": size5,
                    "url": BASE_URL + archive,
                }
            )
        lock5 = fixture5 / "upstreams.lock.json"
        lock5.write_text(
            json.dumps(doc5, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        self._cli_failure(
            lock5, release5, self.root / "out-nondet",
            "not the deterministic pinned archive",
        )

    def test_verify_data_assets_external_manifest_only(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(self.root / "fixture", payloads)
        data_root = self.root / "data-root"
        self._build(lock, release, data_root / "piper")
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
            "piper",
        ]
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("piper=5", proc.stdout)

        # No local archives or sidecars are expected for Option B assets; an
        # unexpected local file in the data directory is rejected.
        extra = data_root / "piper" / "en_US-amy-low-1.1.0.tar.gz"
        extra.write_bytes(b"should not be staged\n")
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("data dir contents", proc.stderr)
        extra.unlink()

        manifest_path = data_root / "piper" / "piper-data-manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        removed = manifest["assets"].pop()
        manifest_path.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("expected five models", proc.stderr)
        manifest["assets"].append(removed)
        manifest_path.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )

        manifest_path.unlink()
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("cannot stat piper manifest", proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
