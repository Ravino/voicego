#!/usr/bin/env python3
"""Tests for the thin piper-streaming voice catalog verifier."""
from __future__ import annotations

import contextlib
import gzip
import hashlib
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

import build_piper_streaming_voice_assets as verifier  # noqa: E402
import data_asset_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

REAL_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
ENTRY_ID = "piper-streaming-voice-packs"
BASE_URL = (
    "https://github.com/Ravino/voicego-engine-piper-streaming/"
    "releases/download/voicepacks-v1/"
)
CHECKS = (
    "receptive_field",
    "roundtrip",
    "long_first_pcm",
    "medium_first_pcm",
    "short_first_pcm",
    "long_total_rtf",
)


def _sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def make_split(voice: str, encoder: bytes, decoder: bytes) -> bytes:
    meta = {
        "schema_version": 1,
        "splitter": {"name": "piper-streaming-splitter", "version": "1.0.0"},
        "source": {
            "voice": voice,
            "onnx": {"sha256": "0" * 64, "size": 1},
        },
        "assets": {
            "encoder": {"file": "encoder.onnx", "sha256": _sha(encoder), "size": len(encoder)},
            "decoder": {"file": "decoder.onnx", "sha256": _sha(decoder), "size": len(decoder)},
        },
        "model": {
            "latent_name": "z",
            "hop_length": 256,
            "sample_rate": 22050,
            "frame_rate_hz": 86.1328125,
        },
        "streaming": {
            "context_frames": 12,
            "context_frames_required": 10,
            "context_probe": [
                {"context_frames": 0, "max_abs_diff": 0.4, "rms_diff": 0.03, "drift_samples": 0},
                {"context_frames": 12, "max_abs_diff": 1.3e-6, "rms_diff": 1.0e-7, "drift_samples": 0},
            ],
        },
        "qualification": {
            "status": "pass",
            "failed": [],
            "checks": {name: {"pass": True} for name in CHECKS},
        },
    }
    return (json.dumps(meta, indent=2, ensure_ascii=False, sort_keys=False) + "\n").encode("utf-8")


def make_payload(root: Path, voice: str) -> None:
    root.mkdir(parents=True)
    encoder = f"encoder fixture {voice}\n".encode("ascii")
    decoder = f"decoder fixture {voice}\n".encode("ascii")
    (root / "encoder.onnx").write_bytes(encoder)
    (root / "decoder.onnx").write_bytes(decoder)
    (root / "tokens.txt").write_bytes(b"0 _\n1 a\n")
    (root / "split.json").write_bytes(make_split(voice, encoder, decoder))
    (root / f"{voice}.onnx.json").write_text(
        json.dumps({"audio": {"sample_rate": 22050}, "language": "fixture"}, indent=2) + "\n",
        encoding="utf-8",
    )
    data = root / "espeak-ng-data"
    data.mkdir()
    for name in ("phondata", "phonindex", "phontab", "intonations"):
        (data / name).write_bytes(f"{name} for {voice}\n".encode("ascii"))
    (data / "voices").mkdir()
    (data / "voices" / "fixture").write_bytes(b"name fixture\n")


def _tar_add(tar: tarfile.TarFile, arcname: str, path: Path, root: str) -> None:
    if path.is_dir():
        info = tarfile.TarInfo(name=f"{root}/{arcname}")
        info.type = tarfile.DIRTYPE
        info.mode = 0o755
        info.mtime = 0
        info.uid = info.gid = 0
        info.uname = info.gname = ""
        tar.addfile(info)
        for child in sorted(path.iterdir(), key=lambda p: p.name):
            _tar_add(tar, f"{arcname}/{child.name}", child, root)
    else:
        data = path.read_bytes()
        info = tarfile.TarInfo(name=f"{root}/{arcname}")
        info.size = len(data)
        info.mode = 0o644
        info.mtime = 0
        info.uid = info.gid = 0
        info.uname = info.gname = ""
        tar.addfile(info, io.BytesIO(data))


def pack_payload(payload: Path, archive: Path, voice: str) -> tuple[str, int]:
    root = f"piper-streaming-{voice}"
    with archive.open("wb") as raw:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w") as tar:
                root_info = tarfile.TarInfo(name=root)
                root_info.type = tarfile.DIRTYPE
                root_info.mode = 0o755
                root_info.mtime = 0
                root_info.uid = root_info.gid = 0
                root_info.uname = root_info.gname = ""
                tar.addfile(root_info)
                for name in ("encoder.onnx", "decoder.onnx", "split.json", "tokens.txt", f"{voice}.onnx.json", "espeak-ng-data"):
                    if not (payload / name).exists():
                        continue
                    _tar_add(tar, name, payload / name, root)
    return common.sha256_file(archive), archive.stat().st_size


def make_payloads(root: Path) -> dict[str, Path]:
    payloads: dict[str, Path] = {}
    for template in metadata.asset_templates("piper-streaming"):
        voice = template["voice"]
        payload = root / f"piper-streaming-{voice}"
        make_payload(payload, voice)
        payloads[template["id"]] = payload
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
        e for e in doc["entries"]
        if isinstance(e, dict) and e.get("id") == ENTRY_ID
    ]
    assert len(matches) == 1
    entry = matches[0]
    by_id = {a["id"]: a for a in entry["expected_artifacts"]}
    templates = metadata.asset_templates("piper-streaming")
    assert sorted(by_id) == sorted(t["id"] for t in templates)
    for template in templates:
        asset_id = template["id"]
        voice = template["voice"]
        archive = metadata.data_archive_name(asset_id, template["asset_version"])
        sha, size = pack_payload(payloads[asset_id], release / archive, voice)
        if bad_sha_for == asset_id:
            sha = "0" * 64
        by_id[asset_id].update(
            {"archive": archive, "sha256": sha, "size": size, "url": BASE_URL + archive}
        )
    lock = root / "upstreams.lock.json"
    lock.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return lock, release


class PiperStreamingVoiceAssetsTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="piper-streaming-voice-assets-")
        self.root = Path(self._tmp.name)

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _build(
        self, lock: Path, release: Path | None, out: Path, *, cache: Path | None = None
    ) -> Path:
        return verifier.build_catalog(
            lock=lock,
            entry_id=ENTRY_ID,
            out=out,
            cache_dir=cache,
            release_dir=release,
        )

    def test_build_catalog_from_release_and_cache(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(self.root / "fixture", payloads)
        out = self.root / "out"
        self._build(lock, release, out)
        self.assertEqual(
            sorted(p.name for p in out.iterdir()),
            ["piper-streaming-data-manifest.json"],
        )
        manifest = json.loads(
            (out / "piper-streaming-data-manifest.json").read_text(encoding="utf-8")
        )
        self.assertEqual(manifest["schema_version"], 1)
        self.assertEqual(manifest["engine"], "piper-streaming")
        self.assertEqual(manifest["recipe"], "piper-streaming-voice-pack-release-v1")
        self.assertEqual(manifest["source_revision"], "voicepacks-v1")
        self.assertEqual(
            manifest["source_url"],
            "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1",
        )
        templates = metadata.asset_templates("piper-streaming")
        assets = manifest["assets"]
        self.assertEqual([a["id"] for a in assets], [t["id"] for t in templates])
        by_id = {a["id"]: a for a in assets}
        irina = by_id["piper-streaming-ru_RU-irina-medium"]
        self.assertEqual(irina["kind"], "piper_streaming_model")
        self.assertEqual(irina["asset_version"], "1.0.0")
        self.assertEqual(irina["install_path"], "piper-streaming-ru_RU-irina-medium")
        self.assertEqual(irina["voice"], "ru_RU-irina-medium")
        self.assertEqual(irina["build_recipe"], "piper-streaming-voice-pack-release-v1")
        self.assertEqual(irina["source_revision"], "voicepacks-v1")
        self.assertNotIn("url", irina)
        self.assertTrue(irina["recommended"])
        self.assertEqual(irina["files"], 10)
        for asset, template in zip(assets, templates):
            self.assertEqual(asset["id"], template["id"])
            self.assertEqual(asset["kind"], template["kind"])
            self.assertEqual(asset["asset_version"], template["asset_version"])
            self.assertEqual(asset["install_path"], template["install_path"])
            self.assertEqual(asset["language"], template["language"])
            self.assertEqual(asset["voice"], template["voice"])
            self.assertEqual(asset["recommended"], template["recommended"])
            self.assertEqual(
                asset["sha256"], common.sha256_file(release / asset["archive"])
            )
            pinned = {
                a["id"]: a
                for a in (
                    e for e in pu.load_lock(lock)["entries"]
                    if isinstance(e, dict) and e.get("id") == ENTRY_ID
                ).__next__()["expected_artifacts"]
            }[asset["id"]]
            self.assertEqual(pinned["url"], BASE_URL + asset["archive"])
            self.assertEqual(pinned["sha256"], asset["sha256"])
            self.assertEqual(pinned["size"], asset["size"])

        cache = self.root / "cache"
        cache.mkdir()
        for asset in assets:
            shutil.copyfile(release / asset["archive"], cache / asset["sha256"])
        cached = self.root / "out-cache"
        self._build(lock, None, cached, cache=cache)
        self.assertEqual(
            (out / "piper-streaming-data-manifest.json").read_bytes(),
            (cached / "piper-streaming-data-manifest.json").read_bytes(),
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
            self.root / "bad-sha", payloads, bad_sha_for="piper-streaming-en_US-amy-low"
        )
        self._cli_failure(
            lock, release, self.root / "out-bad-sha", "does not match lock"
        )

        bad_url_root = self.root / "bad-url"
        lock_url, release_url = make_lock(bad_url_root, payloads)
        doc = pu.load_lock(lock_url)
        entry = [
            e for e in doc["entries"]
            if isinstance(e, dict) and e.get("id") == ENTRY_ID
        ][0]
        entry["expected_artifacts"][0]["url"] = (
            BASE_URL + "other-1.0.0.tar.gz"
        )
        lock_url.write_text(
            json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        self._cli_failure(lock_url, release_url, self.root / "out-bad-url", "url ")

        bad_missing = make_payloads(self.root / "bad-missing")
        (bad_missing["piper-streaming-de_DE-thorsten-medium"] / "tokens.txt").unlink()
        lock2, release2 = make_lock(self.root / "bad-missing-fixture", bad_missing)
        self._cli_failure(
            lock2,
            release2,
            self.root / "out-bad-missing",
            "missing required regular file",
        )

        bad_root = make_payloads(self.root / "bad-root")
        lock3, release3 = make_lock(self.root / "bad-root-fixture", bad_root)
        wrong_id = "piper-streaming-en_US-lessac-medium"
        wrong_voice = "en_US-lessac-medium"
        wrong_archive = release3 / f"{wrong_id}-1.0.0.tar.gz"
        wrong_payload = bad_root[wrong_id]
        with wrong_archive.open("wb") as raw:
            with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
                with tarfile.open(fileobj=gz, mode="w") as tar:
                    info = tarfile.TarInfo(name="wrong-root")
                    info.type = tarfile.DIRTYPE
                    info.mode = 0o755
                    info.mtime = 0
                    info.uid = info.gid = 0
                    info.uname = info.gname = ""
                    tar.addfile(info)
                    for name in (
                        "encoder.onnx",
                        "decoder.onnx",
                        "split.json",
                        "tokens.txt",
                        f"{wrong_voice}.onnx.json",
                        "espeak-ng-data",
                    ):
                        _tar_add(tar, name, wrong_payload / name, "wrong-root")
        doc3 = pu.load_lock(lock3)
        entry3 = [
            e for e in doc3["entries"]
            if isinstance(e, dict) and e.get("id") == ENTRY_ID
        ][0]
        for art in entry3["expected_artifacts"]:
            if art["id"] == wrong_id:
                art["sha256"] = common.sha256_file(wrong_archive)
                art["size"] = wrong_archive.stat().st_size
        lock3.write_text(
            json.dumps(doc3, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        self._cli_failure(lock3, release3, self.root / "out-bad-root", "archive root")

        bad_data = make_payloads(self.root / "bad-data")
        shutil.rmtree(bad_data["piper-streaming-ru_RU-irina-medium"] / "espeak-ng-data")
        (bad_data["piper-streaming-ru_RU-irina-medium"] / "espeak-ng-data").write_bytes(
            b"not a dir\n"
        )
        lock4, release4 = make_lock(self.root / "bad-data-fixture", bad_data)
        self._cli_failure(
            lock4,
            release4,
            self.root / "out-bad-data",
            "missing required directory 'espeak-ng-data'",
        )

        bad_qual = make_payloads(self.root / "bad-qual")
        voice = "en_US-amy-low"
        qual_root = bad_qual["piper-streaming-en_US-amy-low"]
        split = json.loads((qual_root / "split.json").read_text(encoding="utf-8"))
        split["qualification"]["checks"]["roundtrip"]["pass"] = False
        (qual_root / "split.json").write_text(
            json.dumps(split, indent=2, ensure_ascii=False) + "\n", encoding="utf-8"
        )
        lock5, release5 = make_lock(self.root / "bad-qual-fixture", bad_qual)
        self._cli_failure(
            lock5,
            release5,
            self.root / "out-bad-qual",
            "qualification check 'roundtrip' did not pass",
        )

        # Repack parity: non-deterministic gzip metadata is rejected even when
        # the archive digest in the lock matches its bytes.
        payloads6 = make_payloads(self.root / "payloads-nondet")
        fixture6 = self.root / "nondet"
        fixture6.mkdir(parents=True)
        release6 = fixture6 / "release"
        release6.mkdir()
        doc6 = pu.load_lock(REAL_LOCK)
        entry6 = [
            e for e in doc6["entries"]
            if isinstance(e, dict) and e.get("id") == ENTRY_ID
        ][0]
        by_id6 = {a["id"]: a for a in entry6["expected_artifacts"]}
        templates = metadata.asset_templates("piper-streaming")
        for index, template in enumerate(templates):
            asset_id = template["id"]
            archive = metadata.data_archive_name(asset_id, template["asset_version"])
            payload = payloads6[asset_id]
            dest = release6 / archive
            if index == 0:
                voice = template["voice"]
                root_name = f"piper-streaming-{voice}"
                with dest.open("wb") as raw:
                    with gzip.GzipFile(fileobj=raw, mode="wb", mtime=12345) as gz:
                        with tarfile.open(fileobj=gz, mode="w") as tf:
                            root_info = tarfile.TarInfo(name=root_name)
                            root_info.type = tarfile.DIRTYPE
                            root_info.mode = 0o755
                            root_info.mtime = 0
                            root_info.uid = root_info.gid = 0
                            root_info.uname = root_info.gname = ""
                            tf.addfile(root_info)
                            for name in (
                                "encoder.onnx",
                                "decoder.onnx",
                                "split.json",
                                "tokens.txt",
                                f"{voice}.onnx.json",
                                "espeak-ng-data",
                            ):
                                _tar_add(tf, name, payload / name, root_name)
                sha6 = common.sha256_file(dest)
                size6 = dest.stat().st_size
            else:
                sha6, size6 = pack_payload(payload, dest, template["voice"])
            by_id6[asset_id].update(
                {"archive": archive, "sha256": sha6, "size": size6, "url": BASE_URL + archive}
            )
        lock6 = fixture6 / "upstreams.lock.json"
        lock6.write_text(
            json.dumps(doc6, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        self._cli_failure(
            lock6,
            release6,
            self.root / "out-nondet",
            "not the deterministic pinned archive",
        )

    def test_verify_data_assets_external_manifest_only(self) -> None:
        payloads = make_payloads(self.root / "payloads")
        lock, release = make_lock(self.root / "fixture", payloads)
        data_root = self.root / "data-root"
        self._build(lock, release, data_root / "piper-streaming")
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
            "piper-streaming",
        ]
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("piper-streaming=5", proc.stdout)

        extra = data_root / "piper-streaming" / "piper-streaming-en_US-amy-low-1.0.0.tar.gz"
        extra.write_bytes(b"should not be staged\n")
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("data dir contents", proc.stderr)
        extra.unlink()

        manifest_path = data_root / "piper-streaming" / "piper-streaming-data-manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        removed = manifest["assets"].pop()
        manifest_path.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("expected five voices", proc.stderr)
        manifest["assets"].append(removed)
        manifest_path.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )

        manifest_path.unlink()
        proc = subprocess.run(cmd, text=True, capture_output=True, check=False)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("cannot stat piper-streaming manifest", proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
