#!/usr/bin/env python3
"""Offline tests for incremental catalog assembly/verification and smoke helpers."""
from __future__ import annotations

import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
SMOKE_DIR = REPO_ROOT / "contrib" / "build" / "smoke"
for path in (SCRIPTS_DIR, SMOKE_DIR):
    if str(path) not in sys.path:
        sys.path.insert(0, str(path))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import build_plugin_catalog as builder  # noqa: E402
import plugin_catalog_assemble as assemble  # noqa: E402
import plugin_catalog_base_release as base_release  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_catalog_plan as planner  # noqa: E402
import plugin_catalog_smoke_stage as smoke_stage  # noqa: E402
import plugin_catalog_verify as verify  # noqa: E402
import rewrite_smoke_catalog as rewrite  # noqa: E402
import test_plugin_catalog_plan as plan_test  # noqa: E402


def make_key(path: Path, key_id: str) -> common.Ed25519Signer:
    path.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(
        ["openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(path)],
        check=True,
        capture_output=True,
    )
    path.chmod(0o600)
    return common.Ed25519Signer(path, key_id)


def signed_engine_archive(
    path: Path, engine: str, publisher: common.Ed25519Signer
) -> None:
    manifest = json.dumps(
        {"schema_version": 2, "engine": engine, "plugin_version": "1.0.0"},
        sort_keys=True,
    ).encode("utf-8")
    signature = publisher.sign(common.MANIFEST_SIG_DOMAIN, manifest)
    path.parent.mkdir(parents=True, exist_ok=True)
    with tarfile.open(path, "w:gz") as tf:
        for name, payload in (("plugin.json", manifest), ("plugin.json.sig", signature)):
            info = tarfile.TarInfo(name)
            info.size = len(payload)
            info.mode = 0o644
            tf.addfile(info, io.BytesIO(payload))
    path.chmod(0o644)
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    (path.parent / (path.name + ".sha256")).write_text(
        f"{digest}  {path.name}\n", encoding="ascii"
    )


def write_bundle(root: Path, engine: str, version: str) -> tuple[Path, Path]:
    bundle = root / f"{engine}-bundle-{version}"
    bundle.mkdir(parents=True)
    binary = f"voicego-engine-{engine}"
    (bundle / binary).write_bytes(b"new binary\n")
    (bundle / binary).chmod(0o755)
    (bundle / f"{engine}.example.toml").write_text("[engine]\n", encoding="utf-8")
    (bundle / f"{engine}.example.toml").chmod(0o644)
    (bundle / "LICENSE.txt").write_text("license\n", encoding="utf-8")
    (bundle / "LICENSE.txt").chmod(0o644)
    files = {}
    for name, mode in ((binary, "0755"), (f"{engine}.example.toml", "0644"), ("LICENSE.txt", "0644")):
        data = (bundle / name).read_bytes()
        files[name] = {
            "sha256": common.sha256_bytes(data),
            "size": len(data),
            "mode": mode,
        }
    manifest = {
        "schema_version": 1,
        "engine": engine,
        "plugin_version": version,
        "files": files,
    }
    (bundle / "manifest.json").write_text(
        json.dumps(manifest, sort_keys=True) + "\n", encoding="utf-8"
    )
    (bundle / "manifest.json").chmod(0o644)
    return bundle, bundle


def write_host(path: Path, engine: str, arch: str) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(
            {
                "os": "linux",
                "arch": arch,
                "libc": {"type": "glibc", "min_version": "2.31"},
                "glibcxx_max": "3.4.30",
                "kernel_min": "5.10",
                "bundled_libs": ["libstdc++.so.6"],
            },
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )
    return path


def write_data_manifest(root: Path, engine: str) -> Path:
    import plugin_catalog_metadata as metadata

    folder = root / f"data-{engine}"
    folder.mkdir(parents=True, exist_ok=True)
    entries = []
    for template in metadata.asset_templates(engine):
        asset_id = str(template["id"])
        version = str(template["asset_version"])
        archive_name = metadata.data_archive_name(asset_id, version)
        payload = f"data:{engine}:{asset_id}:{version}".encode("ascii")
        archive = folder / archive_name
        archive.write_bytes(payload)
        entries.append(
            {
                "id": asset_id,
                "asset_version": version,
                "archive": archive_name,
                "sha256": hashlib.sha256(payload).hexdigest(),
                "size": len(payload),
            }
        )
    manifest = folder / f"{engine}-data-manifest.json"
    manifest.write_text(
        json.dumps(
            {"schema_version": 1, "engine": engine, "assets": entries},
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )
    return manifest


def run_builder(argv: list[str], cwd: Path) -> subprocess.CompletedProcess:
    return subprocess.run(
        [sys.executable, "-B", str(SCRIPTS_DIR / "build_plugin_catalog.py"), *argv],
        capture_output=True,
        text=True,
        cwd=cwd,
    )


class IncrementalHelpersTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(
            prefix="voicego-incremental-test-", dir=str(vg_tmp.tmp_root())
        )
        self.root = Path(self.tmp.name)
        self.repo, self.expected = plan_test.make_temp_repo(
            self.root, dict(plan_test.VERSIONS)
        )
        self.base = plan_test.make_base(
            self.root, dict(plan_test.VERSIONS), self.expected
        )

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def _write_merged(self, *, name: str, signed: bool) -> dict:
        versions = dict(plan_test.VERSIONS)
        versions["newfon"] = "0.6.1"
        repo2, _ = plan_test.make_temp_repo(self.root / name, versions)
        bundle, _ = write_bundle(self.root / name / "bundles", "newfon", "0.6.1")
        host_amd = write_host(self.root / name / "hosts" / "amd", "newfon", "amd64")
        host_arm = write_host(self.root / name / "hosts" / "arm", "newfon", "arm64")
        out = self.root / name / "out"
        argv = [
            "--repo", str(repo2),
            "--engines", "newfon",
            "--arch", "amd64,arm64",
            "--bundle", f"newfon:amd64={bundle}",
            "--bundle", f"newfon:arm64={bundle}",
            "--host-requirements", f"newfon:amd64={host_amd}",
            "--host-requirements", f"newfon:arm64={host_arm}",
            "--base-index", str(self.base["dir"] / builder.INDEX_FILENAME),
            "--base-sums", str(self.base["dir"] / builder.SHA256SUMS_FILENAME),
            "--out-dir", str(out),
            "--work-dir", str(self.root / name / "work"),
            "--force",
        ]
        signer = None
        if signed:
            signer = make_key(self.root / name / "key.pem", "release-key")
            argv.extend(
                [
                    "--signing-key", str(self.root / name / "key.pem"),
                    "--key-id", "release-key",
                    "--write-checksums",
                ]
            )
        else:
            argv.append("--allow-unsigned")
        proc = run_builder(argv, self.root / name)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        plan = {
            "targets_requested": "auto",
            "assemble_engines": ["newfon"],
            "assemble_data_only_engines": [],
            "data_manifest_engines": [],
            "native_engines": ["newfon"],
            "desired_versions": {"newfon": "0.6.1"},
            "build_matrix": [
                {"engine": "newfon", "arch": "amd64", "runner": "ubuntu-24.04"},
                {"engine": "newfon", "arch": "arm64", "runner": "ubuntu-24.04-arm"},
            ],
            "arches": ["amd64", "arm64"],
        }
        return {
            "out": out,
            "plan": plan,
            "signer": signer,
            "repo": repo2,
            "bundle": bundle,
            "host_amd": host_amd,
            "host_arm": host_arm,
        }

    def test_verify_merged_unsigned_and_signed(self) -> None:
        unsigned = self._write_merged(name="unsigned", signed=False)
        info = verify.verify_merged_catalog(
            catalog_dir=unsigned["out"],
            base_index_path=self.base["dir"] / builder.INDEX_FILENAME,
            base_sums_path=self.base["dir"] / builder.SHA256SUMS_FILENAME,
            plan=unsigned["plan"],
            stage=None,
            signed=False,
        )
        self.assertEqual(info["plugins"], len(plan_test.planner.SUPPORTED_ENGINES))
        self.assertGreater(info["referenced_assets"], 10)
        # Tampering with an untouched engine entry must fail.
        broken = self.root / "unsigned-broken"
        shutil.copytree(unsigned["out"], broken)
        index_path = broken / builder.INDEX_FILENAME
        index = json.loads(index_path.read_text(encoding="utf-8"))
        index["plugins"]["rhvoice"]["catalog_tags"] = ["tampered"]
        index_path.write_bytes(common.canonical_json(index))
        with self.assertRaises(verify.VerifyError):
            verify.verify_merged_catalog(
                catalog_dir=broken,
                base_index_path=self.base["dir"] / builder.INDEX_FILENAME,
                base_sums_path=self.base["dir"] / builder.SHA256SUMS_FILENAME,
                plan=unsigned["plan"],
                stage=None,
                signed=False,
            )

        signed = self._write_merged(name="signed", signed=True)
        signer = signed["signer"]
        assert signer is not None
        info = verify.verify_merged_catalog(
            catalog_dir=signed["out"],
            base_index_path=self.base["dir"] / builder.INDEX_FILENAME,
            base_sums_path=self.base["dir"] / builder.SHA256SUMS_FILENAME,
            plan=signed["plan"],
            stage=None,
            signed=True,
            trust_key_b64=signer.public_key_b64,
            trust_key_id="release-key",
        )
        self.assertTrue(info["signed"])
        self.assertGreater(info["sums_union"], info["local_files"])
        sums = (signed["out"] / builder.SHA256SUMS_FILENAME).read_text(encoding="ascii")
        self.assertIn("rhvoice-1.0.4-linux-amd64.tar.gz", sums)
        self.assertIn("newfon-0.6.1-linux-amd64.tar.gz", sums)
        # Wrong trust key rejected.
        other = make_key(self.root / "other.pem", "release-key")
        with self.assertRaises(verify.VerifyError):
            verify.verify_merged_catalog(
                catalog_dir=signed["out"],
                base_index_path=self.base["dir"] / builder.INDEX_FILENAME,
                base_sums_path=self.base["dir"] / builder.SHA256SUMS_FILENAME,
                plan=signed["plan"],
                stage=None,
                signed=True,
                trust_key_b64=other.public_key_b64,
                trust_key_id="release-key",
            )

    def test_partial_arch_same_version_preserves_other_arch(self) -> None:
        newfon_version = plan_test.VERSIONS["newfon"]
        # Fresh baseline build with both arches and checksums.
        repo = self.repo
        out_base = self.root / "partial-base"
        bundle_base, _ = write_bundle(self.root / "partial-b", "newfon", newfon_version)
        host_amd = write_host(self.root / "partial-hosts" / "amd", "newfon", "amd64")
        host_arm = write_host(self.root / "partial-hosts" / "arm", "newfon", "arm64")
        data_manifest = write_data_manifest(self.root / "partial-data", "newfon")
        base_key = self.root / "partial-key.pem"
        make_key(base_key, "k")
        argv = [
            "--repo", str(repo),
            "--engines", "newfon",
            "--arch", "amd64,arm64",
            "--bundle", f"newfon:amd64={bundle_base}",
            "--bundle", f"newfon:arm64={bundle_base}",
            "--host-requirements", f"newfon:amd64={host_amd}",
            "--host-requirements", f"newfon:arm64={host_arm}",
            "--data-manifest", f"newfon={data_manifest}",
            "--out-dir", str(out_base),
            "--work-dir", str(self.root / "partial-work-base"),
            "--force",
            "--signing-key", str(base_key),
            "--key-id", "k",
            "--write-checksums",
        ]
        proc = run_builder(argv, self.root)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        # Rebuild only amd64 with identical bytes at the same version.
        out_partial = self.root / "partial-out"
        argv2 = [
            "--repo", str(repo),
            "--engines", "newfon",
            "--arch", "amd64",
            "--bundle", f"newfon:amd64={bundle_base}",
            "--host-requirements", f"newfon:amd64={host_amd}",
            "--base-index", str(out_base / builder.INDEX_FILENAME),
            "--base-sums", str(out_base / builder.SHA256SUMS_FILENAME),
            "--out-dir", str(out_partial),
            "--work-dir", str(self.root / "partial-work-2"),
            "--force",
            "--signing-key", str(base_key),
            "--key-id", "k",
            "--write-checksums",
        ]
        proc = run_builder(argv2, self.root)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        merged = json.loads(
            (out_partial / builder.INDEX_FILENAME).read_text(encoding="utf-8")
        )
        assets = merged["plugins"]["newfon"]["versions"][newfon_version]["assets"]
        arches = {asset["arch"] for asset in assets if asset.get("variant") == "bundled"}
        self.assertEqual(arches, {"amd64", "arm64"})

    def test_smoke_rewrite_partial_and_stage(self) -> None:
        ephemeral = make_key(self.root / "smoke-key.pem", "smoke-key")
        # The base catalog fixture has no publisher keys, so set them
        # explicitly for the smoke rewrite test.
        base_signer = make_key(self.root / "base-key.pem", "base-key")
        catalog = json.loads(json.dumps(self.base["catalog"]))
        for engine, plugin in catalog["plugins"].items():
            if engine in ("espeak", "newfon"):
                plugin["publisher_key"] = (
                    ephemeral.public_key_b64 if engine == "newfon" else base_signer.public_key_b64
                )
        index_bytes = common.canonical_json(catalog)
        signed_dir = self.root / "smoke-signed"
        signed_dir.mkdir()
        (signed_dir / rewrite.INDEX_FILENAME).write_bytes(index_bytes)
        (signed_dir / rewrite.INDEX_SIG_FILENAME).write_bytes(
            ephemeral.sign(common.INDEX_SIG_DOMAIN, index_bytes)
        )
        signed_engine_archive(
            signed_dir / "newfon-0.6.0-linux-amd64.tar.gz", "newfon", ephemeral
        )
        base_dir = self.root / "smoke-base"
        base_dir.mkdir()
        signed_engine_archive(
            base_dir / "espeak-1.0.4-linux-amd64.tar.gz", "espeak", base_signer
        )
        stage = self.root / "smoke-stage-input"
        stage.mkdir()
        # Keep one newfon data archive present in the stage; others are pruned.
        newfon_plugin = catalog["plugins"]["newfon"]
        asset_id = newfon_plugin["assets"][0]["id"]
        data_name = newfon_plugin["assets"][0]["artifacts"][0]["url"].rsplit("/", 1)[-1]
        (stage / "catalog").mkdir()
        (stage / "catalog" / data_name).write_bytes(b"data-bytes\n")
        out = self.root / "smoke-catalog"
        proc = subprocess.run(
            [
                sys.executable, "-B",
                str(SMOKE_DIR / "rewrite_smoke_catalog.py"),
                "--signed-dir", str(signed_dir),
                "--stage", str(stage),
                "--out", str(out),
                "--key", str(self.root / "smoke-key.pem"),
                "--key-id", "smoke-key",
                "--url-base", "http://127.0.0.1:8765",
                "--arches", "amd64",
                "--engines", "espeak,newfon",
                "--base-dir", str(base_dir),
                "--base-key-id", "base-key",
                "--base-public-key", base_signer.public_key_b64,
                "--catalog-url-base", common.DEFAULT_URL_BASE,
                "--limit-assets", f"newfon={asset_id}",
            ],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        smoke_index = json.loads((out / rewrite.INDEX_FILENAME).read_text(encoding="utf-8"))
        self.assertEqual(set(smoke_index["plugins"]), {"espeak", "newfon"})
        for plugin in smoke_index["plugins"].values():
            for asset in plugin.get("versions", {}).values():
                for version_asset in asset.get("assets", []):
                    self.assertTrue(version_asset["url"].startswith("http://127.0.0.1:8765/"))
            for data_asset in plugin.get("assets", []):
                for artifact in data_asset.get("artifacts", []):
                    self.assertTrue(artifact["url"].startswith("http://127.0.0.1:8765/"))
        trust = json.loads((out / "trust-key.json").read_text(encoding="utf-8"))
        self.assertEqual(
            {entry["key_id"] for entry in trust["keys"]}, {"smoke-key", "base-key"}
        )
        self.assertTrue((out / "espeak-1.0.4-linux-amd64.tar.gz").is_file())
        self.assertTrue((out / "newfon-0.6.0-linux-amd64.tar.gz").is_file())
        self.assertEqual(
            [item["id"] for item in smoke_index["plugins"]["newfon"]["assets"]], [asset_id]
        )
        # Slim smoke stage carries only the smoke catalog plus referenced data.
        staged = self.root / "smoke-stage-out"
        info = smoke_stage.prepare_stage(
            smoke_catalog=out, stage=stage, out=staged
        )
        self.assertEqual(info["data_archives"], 1)
        self.assertTrue((staged / "smoke-catalog" / rewrite.INDEX_FILENAME).is_file())
        self.assertTrue((staged / "catalog" / data_name).is_file())
        self.assertFalse((staged / "cli").exists())

    def test_split_arch_smoke_catalog(self) -> None:
        smoke_catalog = self.root / "split-smoke-catalog"
        smoke_catalog.mkdir()
        for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "trust-key.json"):
            (smoke_catalog / name).write_text("{}\n", encoding="utf-8")
        for arch in ("amd64", "arm64"):
            for engine in ("piper", "espeak"):
                archive = smoke_catalog / f"{engine}-1.0.0-linux-{arch}.tar.gz"
                archive.write_bytes(f"{engine}-{arch}\n".encode("ascii"))
                (smoke_catalog / (archive.name + ".sha256")).write_text(
                    f"{'0' * 64}  {archive.name}\n", encoding="ascii"
                )
        for arch in ("amd64", "arm64"):
            out = self.root / f"split-smoke-{arch}"
            info = smoke_stage.split_arch_catalog(
                smoke_catalog=smoke_catalog, out=out, arch=arch
            )
            other = "arm64" if arch == "amd64" else "amd64"
            self.assertEqual(info["arch"], arch)
            self.assertEqual(info["pruned"], 4)
            self.assertEqual(info["kept"], 7)
            for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "trust-key.json"):
                self.assertTrue((out / name).is_file())
            self.assertTrue((out / f"piper-1.0.0-linux-{arch}.tar.gz").is_file())
            self.assertTrue(
                (out / f"espeak-1.0.0-linux-{arch}.tar.gz.sha256").is_file()
            )
            self.assertEqual(list(out.glob(f"*-linux-{other}.tar.gz*")), [])
        cli_out = self.root / "split-smoke-cli"
        proc = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPTS_DIR / "plugin_catalog_smoke_stage.py"),
                "split-arch",
                "--smoke-catalog",
                str(smoke_catalog),
                "--out",
                str(cli_out),
                "--arch",
                "arm64",
            ],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        info = json.loads(proc.stdout)
        self.assertEqual(info["arch"], "arm64")
        self.assertFalse((cli_out / "piper-1.0.0-linux-amd64.tar.gz").exists())
        missing = self.root / "split-smoke-missing"
        with self.assertRaises(smoke_stage.StageError):
            smoke_stage.split_arch_catalog(
                smoke_catalog=missing, out=self.root / "split-bad", arch="amd64"
            )
        incomplete = self.root / "split-incomplete"
        incomplete.mkdir()
        (incomplete / "plugin-index-v2.json").write_text("{}\n", encoding="utf-8")
        with self.assertRaises(smoke_stage.StageError):
            smoke_stage.split_arch_catalog(
                smoke_catalog=incomplete, out=self.root / "split-bad", arch="amd64"
            )

    def test_smoke_piper_limit_matches_stage(self) -> None:
        ephemeral = make_key(self.root / "piper-smoke-key.pem", "piper-smoke-key")
        base_signer = make_key(self.root / "piper-base-key.pem", "base-key")
        catalog = json.loads(json.dumps(self.base["catalog"]))
        piper_plugin = catalog["plugins"]["piper"]
        self.assertGreater(len(piper_plugin["assets"]), 1)
        piper_plugin["publisher_key"] = ephemeral.public_key_b64
        index_bytes = common.canonical_json(catalog)
        signed_dir = self.root / "piper-signed"
        signed_dir.mkdir()
        (signed_dir / rewrite.INDEX_FILENAME).write_bytes(index_bytes)
        (signed_dir / rewrite.INDEX_SIG_FILENAME).write_bytes(
            ephemeral.sign(common.INDEX_SIG_DOMAIN, index_bytes)
        )
        signed_engine_archive(
            signed_dir / "piper-1.1.1-linux-amd64.tar.gz", "piper", ephemeral
        )
        base_dir = self.root / "piper-base"
        base_dir.mkdir()
        stage = self.root / "piper-stage"
        (stage / "catalog").mkdir(parents=True)
        model_dir = stage / "smoke-assets" / "piper"
        model_dir.mkdir(parents=True)
        model_name = "ru_RU-irina-medium-1.1.0.tar.gz"
        model_dir.joinpath(model_name).write_bytes(b"piper-model-bytes\n")
        out = self.root / "piper-smoke-catalog"
        proc = subprocess.run(
            [
                sys.executable, "-B",
                str(SMOKE_DIR / "rewrite_smoke_catalog.py"),
                "--signed-dir", str(signed_dir),
                "--stage", str(stage),
                "--out", str(out),
                "--key", str(self.root / "piper-smoke-key.pem"),
                "--key-id", "piper-smoke-key",
                "--url-base", "http://127.0.0.1:8765",
                "--arches", "amd64",
                "--engines", "piper",
                "--base-dir", str(base_dir),
                "--base-key-id", "base-key",
                "--base-public-key", base_signer.public_key_b64,
                "--catalog-url-base", common.DEFAULT_URL_BASE,
                "--limit-assets", "piper=ru_RU-irina-medium",
            ],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        smoke_index = json.loads((out / rewrite.INDEX_FILENAME).read_text(encoding="utf-8"))
        piper_assets = smoke_index["plugins"]["piper"]["assets"]
        self.assertEqual([asset["id"] for asset in piper_assets], ["ru_RU-irina-medium"])
        for artifact in piper_assets[0]["artifacts"]:
            self.assertEqual(artifact["url"], f"http://127.0.0.1:8765/{model_name}")
        staged = self.root / "piper-smoke-stage"
        info = smoke_stage.prepare_stage(
            smoke_catalog=out, stage=stage, out=staged
        )
        self.assertEqual(info["piper_models"], 1)
        self.assertEqual(info["data_archives"], 0)
        self.assertTrue((staged / "smoke-assets" / "piper" / model_name).is_file())

    def test_base_release_changed_engines_include_all_data_archives(self) -> None:
        base_index = self.base["catalog"]
        base_plan = {
            "smoke_catalog_engines": "rhvoice,lumen",
            "smoke_engines": "",
            "native_engines": [],
            "data_manifest_engines": [],
            "build_matrix": [],
            "arches": ["amd64"],
        }
        static_names = base_release.smoke_download_names(base_index, base_plan)
        self.assertIn("rhvoice-voice-irina-1.0.0.tar.gz", static_names)
        self.assertIn("lumen-voice-yar-1.0.0.tar.gz", static_names)
        self.assertNotIn("rhvoice-voice-anna-1.0.0.tar.gz", static_names)
        self.assertNotIn("lumen-voice-kira-1.0.0.tar.gz", static_names)
        changed_plan = dict(base_plan, smoke_engines="rhvoice,lumen")
        changed_names = base_release.smoke_download_names(base_index, changed_plan)
        for engine in ("rhvoice", "lumen"):
            for archive in base_release._all_data_archive_names(base_index, engine):
                self.assertIn(archive, changed_names, archive)
                self.assertIn(archive + ".sha256", changed_names, archive)
        self.assertIn("rhvoice-voice-anna-1.0.0.tar.gz", changed_names)
        self.assertIn("lumen-voice-kira-1.0.0.tar.gz", changed_names)

    def test_piper_native_rebuild_preserves_model_descriptors(self) -> None:
        versions = dict(plan_test.VERSIONS)
        versions["piper"] = "1.1.2"
        name = "piper-native-rebuild"
        repo2, _ = plan_test.make_temp_repo(self.root / name, versions)
        bundle, _ = write_bundle(self.root / name / "bundles", "piper", "1.1.2")
        host_amd = write_host(self.root / name / "hosts" / "amd", "piper", "amd64")
        out = self.root / name / "out"
        proc = run_builder(
            [
                "--repo", str(repo2),
                "--engines", "piper",
                "--arch", "amd64",
                "--bundle", f"piper:amd64={bundle}",
                "--host-requirements", f"piper:amd64={host_amd}",
                "--base-index", str(self.base["dir"] / builder.INDEX_FILENAME),
                "--base-sums", str(self.base["dir"] / builder.SHA256SUMS_FILENAME),
                "--out-dir", str(out),
                "--work-dir", str(self.root / name / "work"),
                "--force",
                "--allow-unsigned",
            ],
            self.root / name,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        merged = json.loads((out / builder.INDEX_FILENAME).read_text(encoding="utf-8"))
        plugin = merged["plugins"]["piper"]
        self.assertIn("1.1.2", plugin["versions"])
        self.assertEqual(
            plugin["assets"], self.base["catalog"]["plugins"]["piper"]["assets"]
        )

    def test_piper_native_rebuild_applies_metadata_refresh(self) -> None:
        template = metadata.PLUGIN_ASSETS["piper"][0]
        old_display = template["display_name"]
        host = plan_test.host_requirements("amd64")
        manifest = metadata.manifest_metadata(
            "piper",
            "1.1.2",
            "a" * 40,
            plan_test.manifest_files("piper"),
            host_requirements=host,
        )
        payload = b"piper-refresh-bytes\n"
        result = {
            "engine": "piper",
            "version": "1.1.2",
            "arch": "amd64",
            "manifest": manifest,
            "archive_name": "piper-1.1.2-linux-amd64.tar.gz",
            "sha256": common.sha256_bytes(payload),
            "size": len(payload),
            "host_requirements": host,
        }
        try:
            template["display_name"] = "Refreshed piper model"
            merged = builder.build_catalog_doc(
                [result],
                arch=None,
                url_base=common.DEFAULT_URL_BASE,
                signer=None,
                generated_at=None,
                base_plugins=json.loads(json.dumps(self.base["catalog"]["plugins"])),
            )
        finally:
            template["display_name"] = old_display
        assets = merged["plugins"]["piper"]["assets"]
        self.assertEqual(assets[0]["id"], "ru_RU-irina-medium")
        self.assertEqual(assets[0]["display_name"], "Refreshed piper model")

    def test_smoke_download_and_limit_keep_changed_voice_asset(self) -> None:
        plan = {
            "smoke_catalog_engines": "lumen,espeak",
            "smoke_engines": "lumen",
            "native_engines": [],
            "data_manifest_engines": [],
            "build_matrix": [],
            "arches": ["amd64"],
        }
        names = base_release.smoke_download_names(self.base["catalog"], plan)
        self.assertIn("lumen-voice-kira-1.0.0.tar.gz", names)
        limits = base_release.smoke_asset_limits(plan)
        self.assertNotIn("lumen", limits)
        self.assertEqual(limits.get("espeak"), ("espeak-data",))
        self.assertEqual(limits.get("piper"), ("ru_RU-irina-medium",))
        ephemeral = make_key(self.root / "limit-key.pem", "limit-key")
        catalog = json.loads(json.dumps(self.base["catalog"]))
        for engine in ("lumen", "espeak"):
            catalog["plugins"][engine]["publisher_key"] = ephemeral.public_key_b64
        index_bytes = common.canonical_json(catalog)
        signed_dir = self.root / "limit-signed"
        signed_dir.mkdir()
        (signed_dir / rewrite.INDEX_FILENAME).write_bytes(index_bytes)
        (signed_dir / rewrite.INDEX_SIG_FILENAME).write_bytes(
            ephemeral.sign(common.INDEX_SIG_DOMAIN, index_bytes)
        )
        for engine, version in (("lumen", "1.0.1"), ("espeak", "1.0.4")):
            signed_engine_archive(
                signed_dir / f"{engine}-{version}-linux-amd64.tar.gz",
                engine,
                ephemeral,
            )
        stage = self.root / "limit-stage"
        (stage / "catalog").mkdir(parents=True)
        for name in names:
            if "-linux-amd64.tar.gz" in name or "-linux-arm64.tar.gz" in name:
                continue
            (stage / "catalog" / name).write_bytes(f"staged:{name}\n".encode("ascii"))
        out = self.root / "limit-smoke-catalog"
        argv = [
            sys.executable, "-B",
            str(SMOKE_DIR / "rewrite_smoke_catalog.py"),
            "--signed-dir", str(signed_dir),
            "--stage", str(stage),
            "--out", str(out),
            "--key", str(self.root / "limit-key.pem"),
            "--key-id", "limit-key",
            "--url-base", "http://127.0.0.1:8765",
            "--arches", "amd64",
            "--engines", "lumen,espeak",
            "--catalog-url-base", common.DEFAULT_URL_BASE,
        ]
        for engine, ids in sorted(limits.items()):
            argv.extend(["--limit-assets", f"{engine}={','.join(ids)}"])
        proc = subprocess.run(argv, capture_output=True, text=True)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        smoke_index = json.loads((out / rewrite.INDEX_FILENAME).read_text(encoding="utf-8"))
        lumen_ids = {item["id"] for item in smoke_index["plugins"]["lumen"]["assets"]}
        self.assertIn("lumen-voice-kira", lumen_ids)
        self.assertEqual(len(lumen_ids), len(self.base["catalog"]["plugins"]["lumen"]["assets"]))
        espeak_ids = [item["id"] for item in smoke_index["plugins"]["espeak"]["assets"]]
        self.assertEqual(espeak_ids, ["espeak-data"])
        staged = self.root / "limit-smoke-stage"
        info = smoke_stage.prepare_stage(smoke_catalog=out, stage=stage, out=staged)
        self.assertTrue(
            (staged / "catalog" / "lumen-voice-kira-1.0.0.tar.gz").is_file()
        )
        self.assertGreaterEqual(info["data_archives"], 1)

    def test_catalog_arguments_modes_and_dry_run(self) -> None:
        repo = self.root / "assemble-repo"
        native = repo / "release"
        # Build a minimal prepare_catalog_inputs native artifact tree.
        art = native / "native-rhvoice-amd64"
        bundle = art / "rhvoice-bundle"
        bundle.mkdir(parents=True)
        binary = bundle / "voicego-engine-rhvoice"
        binary.write_bytes(b"bin\n")
        binary.chmod(0o755)
        files = {
            "voicego-engine-rhvoice": {
                "sha256": common.sha256_bytes(b"bin\n"),
                "size": 4,
                "mode": "0755",
            }
        }
        manifest = {
            "schema_version": 2,
            "engine": "rhvoice",
            "plugin_version": "1.0.4",
            "files": files,
        }
        (bundle / "plugin.json").write_text(
            json.dumps(manifest, sort_keys=True) + "\n", encoding="utf-8"
        )
        (bundle / "plugin.json").chmod(0o644)
        (art / "rhvoice.host-requirements.json").write_text(
            json.dumps(
                {"os": "linux", "arch": "amd64", "libc": {"type": "glibc", "min_version": "2.31"}},
                sort_keys=True,
            )
            + "\n",
            encoding="utf-8",
        )
        stage = repo / "stage"
        data_root = stage / "data-assets" / "newfon"
        data_root.mkdir(parents=True)
        manifest_path = data_root / "newfon-rulex-data-manifest.json"
        manifest_path.write_text(json.dumps({"assets": []}) + "\n", encoding="utf-8")
        base_index = self.base["dir"] / builder.INDEX_FILENAME
        base_sums = self.base["dir"] / builder.SHA256SUMS_FILENAME
        plan = {
            "targets_requested": "auto",
            "assemble_engines": ["newfon", "rhvoice"],
            "assemble_data_only_engines": ["newfon"],
            "data_manifest_engines": ["newfon"],
            "native_engines": ["rhvoice"],
            "smoke_catalog_engines": "newfon,rhvoice",
            "build_matrix": [
                {"engine": "rhvoice", "arch": "amd64", "runner": "ubuntu-24.04"}
            ],
        }
        argv, prepared = assemble.catalog_arguments(
            plan=plan,
            stage=stage,
            native_root=native,
            base_index=base_index,
            base_sums=base_sums,
            out_dir=repo / "out",
            work_dir=repo / "work",
            url_base="https://example.invalid/plugin-catalog",
            mode="assemble",
            repo_root=REPO_ROOT,
        )
        joined = " ".join(argv)
        self.assertIn("--engines newfon,rhvoice", joined)
        self.assertIn("--data-manifest newfon=", joined)
        self.assertIn("--data-only-engine newfon", joined)
        self.assertIn("--base-index", joined)
        self.assertIn("--base-sums", joined)
        self.assertIn("--allow-unsigned", joined)
        self.assertIn("--bundle rhvoice:amd64=", joined)
        self.assertTrue(prepared)
        # Signed mode adds key, write-checksums and publish flags.
        signed_argv, _ = assemble.catalog_arguments(
            plan=plan,
            stage=stage,
            native_root=native,
            base_index=base_index,
            base_sums=base_sums,
            out_dir=repo / "out",
            work_dir=repo / "work",
            url_base="https://example.invalid/plugin-catalog",
            mode="signed",
            signing_key=self.root / "key.pem",
            key_id="release-key",
            write_checksums=True,
            publish=True,
            release_repo="Ravino/voicego",
            expected_base_index_sha256="a" * 64,
            expected_base_trio_sha256="b" * 64,
            repo_root=REPO_ROOT,
        )
        joined = " ".join(signed_argv)
        self.assertIn("--signing-key", joined)
        self.assertIn("--write-checksums", joined)
        self.assertIn("--publish", joined)
        self.assertIn("--release-repo Ravino/voicego", joined)
        self.assertIn(f"--expected-base-index-sha256 {'a' * 64}", joined)
        self.assertIn(f"--expected-base-trio-sha256 {'b' * 64}", joined)
        self.assertNotIn("--allow-unsigned", joined)
        # Full all-target mode omits base merge flags and requires both arches.
        full_plan = dict(plan)
        full_plan["targets_requested"] = "all"
        full_plan["assemble_data_only_engines"] = []
        full_plan["arches"] = ["amd64", "arm64"]
        full_argv, _ = assemble.catalog_arguments(
            plan=full_plan,
            stage=stage,
            native_root=native,
            base_index=base_index,
            base_sums=base_sums,
            out_dir=repo / "out",
            work_dir=repo / "work",
            url_base="https://example.invalid/plugin-catalog",
            mode="assemble",
            repo_root=REPO_ROOT,
        )
        joined_full = " ".join(full_argv)
        self.assertNotIn("--base-index", joined_full)
        self.assertNotIn("--data-only-engine", joined_full)
        # Full mode with a partial arch request must fail closed instead of
        # silently dropping the unselected architecture.
        partial_full = dict(full_plan, arches=["amd64"])
        with self.assertRaises(assemble.AssembleError):
            assemble.catalog_arguments(
                plan=partial_full,
                stage=stage,
                native_root=native,
                base_index=base_index,
                base_sums=base_sums,
                out_dir=repo / "out",
                work_dir=repo / "work",
                url_base="https://example.invalid/plugin-catalog",
                mode="assemble",
                repo_root=REPO_ROOT,
            )
        # Missing data manifest fails closed.
        manifest_path.unlink()
        with self.assertRaises(assemble.AssembleError):
            assemble.catalog_arguments(
                plan=plan,
                stage=stage,
                native_root=native,
                base_index=base_index,
                base_sums=base_sums,
                out_dir=repo / "out",
                work_dir=repo / "work",
                url_base="https://example.invalid/plugin-catalog",
                mode="assemble",
                repo_root=REPO_ROOT,
            )

    def test_rhvoice_smoke_catalog_includes_flow_bootstrap_engine(self) -> None:
        versions = dict(plan_test.VERSIONS)
        versions["espeak"] = "1.0.5"
        versions["rhvoice"] = "1.0.5"
        name = "rhvoice-espeak-smoke"
        repo2, _ = plan_test.make_temp_repo(self.root / name, versions)
        plan = planner.compute_plan(
            repo=repo2,
            lock_path=repo2 / "plugins" / "upstreams.lock.json",
            revisions_path=repo2 / "plugins" / "build-revisions.json",
            base=planner.verify_signed_base(
                base_dir=self.base["dir"],
                assets=self.base["assets"],
                trust_key_b64=self.base["trust_key"],
                trust_key_id=self.base["key_id"],
            ),
            requests=["auto"],
            arches_requested=["amd64", "arm64"],
            mode="publish",
            targets_raw="auto",
            smoke_rows_all=planner.parse_smoke_lock(
                repo2 / "contrib" / "build" / "smoke-images.lock"
            ),
            event_name="workflow_dispatch",
        )
        self.assertEqual(plan["smoke_engines"], "espeak,rhvoice")
        catalog_engines = plan["smoke_catalog_engines"].split(",")
        self.assertIn("newfon", catalog_engines)
        self.assertIn("rhvoice", catalog_engines)
        self.assertIn("espeak", catalog_engines)

        # Audit every engine flow in smoke_install_2_8.sh for cross-engine
        # install/bootstrap dependencies and keep them aligned with the
        # planner's smoke catalog bootstrap contract.
        flow = ""
        dependencies: dict[str, set[str]] = {}
        script = (REPO_ROOT / "scripts" / "smoke_install_2_8.sh").read_text(
            encoding="utf-8"
        )
        for line in script.splitlines():
            opened = re.match(r"^if engine_selected ([a-z0-9-]+); then$", line)
            if opened:
                flow = opened.group(1)
                dependencies.setdefault(flow, set())
                continue
            if not flow:
                continue
            used = re.match(
                r'^\s*(?:write_env_config|install_from_catalog) "\$e" ([a-z0-9-]+)\b',
                line,
            )
            if used and used.group(1) != flow:
                dependencies[flow].add(used.group(1))
        audit = {engine: sorted(used) for engine, used in dependencies.items() if used}
        expected = {
            engine: sorted(used)
            for engine, used in planner.SMOKE_FLOW_BOOTSTRAP_ENGINES.items()
        }
        self.assertEqual(audit, expected)
        for flow_engine in plan["smoke_engines"].split(","):
            for dependency in audit.get(flow_engine, []):
                self.assertIn(dependency, catalog_engines)

        base_index = self.base["catalog"]
        names = base_release.smoke_download_names(base_index, plan)
        for engine, version in (("newfon", "0.6.0"), ("espeak-ng", "1.0.2")):
            for arch in plan["arches"]:
                archive = f"{engine}-{version}-linux-{arch}.tar.gz"
                self.assertIn(archive, names)
                self.assertIn(archive + ".sha256", names)
        self.assertNotIn("rhvoice-1.0.4-linux-amd64.tar.gz", names)
        self.assertNotIn("espeak-1.0.4-linux-amd64.tar.gz", names)
        self.assertIn("rhvoice-voice-anna-1.0.0.tar.gz", names)
        self.assertIn("newfon-rulex-data-0.5.0.tar.gz", names)

        ephemeral = make_key(self.root / name / "smoke-key.pem", "smoke-key")
        catalog = json.loads(json.dumps(base_index))
        for engine in catalog_engines:
            catalog["plugins"][engine]["publisher_key"] = ephemeral.public_key_b64
        index_bytes = common.canonical_json(catalog)
        signed_dir = self.root / name / "signed"
        signed_dir.mkdir(parents=True)
        (signed_dir / rewrite.INDEX_FILENAME).write_bytes(index_bytes)
        (signed_dir / rewrite.INDEX_SIG_FILENAME).write_bytes(
            ephemeral.sign(common.INDEX_SIG_DOMAIN, index_bytes)
        )
        for engine in catalog_engines:
            version = next(iter(base_index["plugins"][engine]["versions"]))
            for arch in plan["arches"]:
                signed_engine_archive(
                    signed_dir / f"{engine}-{version}-linux-{arch}.tar.gz",
                    engine,
                    ephemeral,
                )
        stage = self.root / name / "stage"
        (stage / "catalog").mkdir(parents=True)
        for item in names:
            if re.search(r"-linux-(?:amd64|arm64)\.tar\.gz(?:\.sha256)?$", item):
                continue
            (stage / "catalog" / item).write_bytes(
                f"staged:{item}\n".encode("ascii")
            )
        limits = base_release.smoke_asset_limits(plan)
        out = self.root / name / "smoke-catalog"
        argv = [
            sys.executable, "-B",
            str(SMOKE_DIR / "rewrite_smoke_catalog.py"),
            "--signed-dir", str(signed_dir),
            "--stage", str(stage),
            "--out", str(out),
            "--key", str(self.root / name / "smoke-key.pem"),
            "--key-id", "smoke-key",
            "--url-base", "http://127.0.0.1:8765",
            "--arches", ",".join(plan["arches"]),
            "--engines", plan["smoke_catalog_engines"],
            "--catalog-url-base", common.DEFAULT_URL_BASE,
        ]
        for engine, ids in sorted(limits.items()):
            argv.extend(["--limit-assets", f"{engine}={','.join(ids)}"])
        proc = subprocess.run(argv, capture_output=True, text=True)
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        smoke_index = json.loads(
            (out / rewrite.INDEX_FILENAME).read_text(encoding="utf-8")
        )
        self.assertEqual(set(smoke_index["plugins"]), set(catalog_engines))
        rhvoice_ids = {
            asset["id"] for asset in smoke_index["plugins"]["rhvoice"]["assets"]
        }
        self.assertIn("rhvoice-voice-anna", rhvoice_ids)
        self.assertIn("newfon", smoke_index["plugins"])
        staged = self.root / name / "staged"
        info = smoke_stage.prepare_stage(smoke_catalog=out, stage=stage, out=staged)
        self.assertGreaterEqual(info["data_archives"], 1)
        for arch in plan["arches"]:
            self.assertTrue(
                (
                    staged
                    / "smoke-catalog"
                    / f"newfon-0.6.0-linux-{arch}.tar.gz"
                ).is_file()
            )
        self.assertTrue(
            (staged / "catalog" / "rhvoice-voice-anna-1.0.0.tar.gz").is_file()
        )
        self.assertTrue(
            (staged / "catalog" / "newfon-rulex-data-0.5.0.tar.gz").is_file()
        )

    def test_base_release_smoke_download_selection(self) -> None:
        base_index = self.base["catalog"]
        plan = {
            "smoke_catalog_engines": "espeak,newfon",
            "native_engines": ["newfon"],
            "data_manifest_engines": [],
            "build_matrix": [
                {"engine": "newfon", "arch": "amd64", "runner": "ubuntu-24.04"}
            ],
            "arches": ["amd64"],
        }
        names = base_release.smoke_download_names(base_index, plan)
        self.assertIn("espeak-1.0.4-linux-amd64.tar.gz", names)
        self.assertIn("espeak-1.0.4-linux-amd64.tar.gz.sha256", names)
        self.assertNotIn("newfon-0.6.0-linux-amd64.tar.gz", names)
        self.assertTrue(any(name.startswith("newfon-rulex-data-") for name in names))
        plan_data_built = dict(plan, data_manifest_engines=["newfon"])
        names2 = base_release.smoke_download_names(base_index, plan_data_built)
        self.assertFalse(any(name.startswith("newfon-rulex-data-") for name in names2))
        self.assertNotIn("newfon-0.6.0-linux-arm64.tar.gz", names2)


if __name__ == "__main__":
    unittest.main(verbosity=2)
