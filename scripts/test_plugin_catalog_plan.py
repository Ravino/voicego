#!/usr/bin/env python3
"""Offline tests for the catalog publish planner and base-index merge."""
from __future__ import annotations

import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import build_plugin_catalog as builder  # noqa: E402
import plugin_build_revisions as revisions  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_catalog_plan as planner  # noqa: E402


def sha256_text(value: str) -> str:
    return hashlib.sha256(value.encode("utf-8")).hexdigest()


def host_requirements(arch: str) -> dict[str, object]:
    return {
        "os": "linux",
        "arch": arch,
        "libc": {"type": "glibc", "min_version": "2.31"},
        "glibcxx_max": "3.4.30",
        "kernel_min": "5.10",
        "bundled_libs": ["libstdc++.so.6"],
    }


def manifest_files(engine: str) -> dict[str, dict[str, object]]:
    files: dict[str, dict[str, object]] = {
        f"voicego-engine-{engine}": {"sha256": "1" * 64, "size": 1, "mode": "0755"},
        f"{engine}.example.toml": {"sha256": "2" * 64, "size": 1, "mode": "0644"},
        "LICENSE.txt": {"sha256": "3" * 64, "size": 1, "mode": "0644"},
    }
    if engine == "rhvoice":
        files["lib/libRHVoice.so.5"] = {"sha256": "4" * 64, "size": 1, "mode": "0644"}
    if engine == "espeak":
        files["lib/libespeak.so.1"] = {"sha256": "5" * 64, "size": 1, "mode": "0644"}
    if engine == "newfon":
        files["lib/librulexdb-newfon.so.2"] = {"sha256": "6" * 64, "size": 1, "mode": "0644"}
    if engine == "espeak-ng":
        files["lib/libespeak-ng.so.1"] = {"sha256": "7" * 64, "size": 1, "mode": "0644"}
    for spec in metadata.REQUIREMENT_SPECS.get(engine, []):
        entry = spec.get("entry") or {}
        bundled = entry.get("bundled_path")
        if isinstance(bundled, str) and bundled not in files:
            files[bundled] = {"sha256": "9" * 64, "size": 1, "mode": "0644"}
    return files


def data_specs_for(engine: str, lock_expected: dict[str, dict[str, object]]) -> dict[str, dict[str, object]]:
    specs: dict[str, dict[str, object]] = {}
    for template in metadata.asset_templates(engine):
        asset_id = str(template["id"])
        asset_version = str(template["asset_version"])
        art = lock_expected[asset_id]
        specs[asset_id] = {
            "id": asset_id,
            "asset_version": asset_version,
            "archive_name": metadata.data_archive_name(asset_id, asset_version),
            "sha256": art["sha256"],
            "size": art["size"],
        }
    return specs


def build_lock(versions: dict[str, str], engine_versions: dict[str, str] | None = None) -> tuple[dict, dict[str, dict[str, dict]]]:
    entries = []
    expected_by_engine: dict[str, dict[str, dict]] = {}
    for engine, entry_id in planner.DATA_ENTRY_BY_ENGINE.items():
        expected = {}
        for template in metadata.asset_templates(engine):
            asset_id = str(template["id"])
            asset_version = str(template["asset_version"])
            digest = sha256_text(f"data:{engine}:{asset_id}:{asset_version}")
            size = 1000 + int(digest[:4], 16)
            expected[asset_id] = {
                "id": asset_id,
                "archive": metadata.data_archive_name(asset_id, asset_version),
                "sha256": digest,
                "size": size,
            }
        expected_by_engine[engine] = expected
        entries.append(
            {
                "id": entry_id,
                "kind": "data",
                "expected_artifacts": [expected[key] for key in sorted(expected)],
            }
        )
    return {"schema_version": 1, "entries": entries}, expected_by_engine


def make_temp_repo(root: Path, versions: dict[str, str]) -> tuple[Path, dict[str, dict[str, dict]]]:
    repo = root / "repo"
    (repo / "plugins").mkdir(parents=True)
    (repo / "contrib" / "build").mkdir(parents=True)
    for engine, version in versions.items():
        folder = repo / "cmd" / f"voicego-engine-{engine}"
        folder.mkdir(parents=True, exist_ok=True)
        filename = "version.go" if engine == "newfon" else "engine.go"
        (folder / filename).write_text(
            f'package main\n\nconst pluginVersion = "{version}"\n\npluginVersion = "{version}"\n',
            encoding="utf-8",
        )
    lock, expected = build_lock(versions)
    (repo / "plugins" / "upstreams.lock.json").write_text(
        json.dumps(lock, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    pins = {"schema_version": 1, "revisions": {}}
    external = {"granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola", "newfon"}
    for engine, version in versions.items():
        provenance = metadata.ENGINE_VERSION_PROVENANCE[engine].get("source_revision", "")
        if (
            engine in external
            and version == VERSIONS.get(engine)
            and len(provenance) == 40
            and all(ch in "0123456789abcdef" for ch in provenance)
        ):
            commit = provenance
        else:
            commit = sha256_text(f"pin:{engine}:{version}")[:40]
        pins["revisions"][engine] = {version: commit}
    (repo / "plugins" / "build-revisions.json").write_text(
        json.dumps(pins, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    shutil.copy2(
        REPO_ROOT / "contrib" / "build" / "smoke-images.lock",
        repo / "contrib" / "build" / "smoke-images.lock",
    )
    return repo, expected


def make_base(root: Path, versions: dict[str, str], expected: dict[str, dict[str, dict]]) -> dict:
    base_dir = root / "base"
    base_dir.mkdir(parents=True)
    staging = root / "staging"
    staging.mkdir()
    results = []
    for engine in planner.SUPPORTED_ENGINES:
        version = versions[engine]
        data_artifacts = data_specs_for(engine, expected.get(engine, {}))
        for arch in planner.ARCHES:
            archive_name = f"{engine}-{version}-linux-{arch}.tar.gz"
            staged = staging / archive_name
            payload = f"bundle:{engine}:{version}:{arch}".encode("ascii")
            staged.write_bytes(payload)
            result = {
                "engine": engine,
                "version": version,
                "arch": arch,
                "manifest": metadata.manifest_metadata(
                    engine,
                    version,
                    sha256_text(f"pin:{engine}:{version}")[:40],
                    manifest_files(engine),
                    host_requirements=host_requirements(arch),
                ),
                "archive_name": archive_name,
                "staged_path": staged,
                "sha256": common.sha256_bytes(payload),
                "size": len(payload),
                "catalog_tags": list(metadata.ENGINE_META[engine]["catalog_tags"]),
                "host_requirements": host_requirements(arch),
            }
            if data_artifacts:
                result["data_artifacts"] = data_artifacts
            results.append(result)
    catalog = builder.build_catalog_doc(
        results,
        arch=None,
        url_base=common.DEFAULT_URL_BASE,
        signer=None,
        generated_at=None,
    )
    common.validate_catalog(catalog)
    index_bytes = common.canonical_json(catalog)
    (base_dir / builder.INDEX_FILENAME).write_bytes(index_bytes)
    key_path = root / "signing.pem"
    subprocess.run(
        ["openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(key_path)],
        check=True,
        capture_output=True,
    )
    key_path.chmod(0o600)
    signer = common.Ed25519Signer(key_path, "test-key")
    sig_bytes = signer.sign(common.INDEX_SIG_DOMAIN, index_bytes)
    (base_dir / builder.INDEX_SIG_FILENAME).write_bytes(sig_bytes)
    refs = builder._base_asset_references(catalog)
    checksums = builder._checksums_with_sidecars(refs)
    checksums[builder.INDEX_FILENAME] = common.sha256_bytes(index_bytes)
    checksums[builder.INDEX_SIG_FILENAME] = common.sha256_bytes(sig_bytes)
    sums_bytes = builder._format_sha256sums(checksums)
    (base_dir / builder.SHA256SUMS_FILENAME).write_bytes(sums_bytes)

    sizes: dict[str, int] = {builder.INDEX_FILENAME: len(index_bytes), builder.INDEX_SIG_FILENAME: len(sig_bytes)}
    for plugin in catalog["plugins"].values():
        for version_doc in (plugin.get("versions") or {}).values():
            for asset in version_doc.get("assets") or []:
                name = asset["url"].rsplit("/", 1)[1]
                sizes[name] = asset["size"]
        for desc in plugin.get("assets") or []:
            for art in desc.get("artifacts") or []:
                if art.get("variant") == "data":
                    name = art["url"].rsplit("/", 1)[1]
                    sizes[name] = art["size"]
    assets = []
    next_id = 1000
    remote_entries = dict(checksums)
    remote_entries[builder.SHA256SUMS_FILENAME] = common.sha256_bytes(sums_bytes)
    for name, digest in sorted(remote_entries.items()):
        if name == builder.SHA256SUMS_FILENAME:
            size = len(sums_bytes)
        elif name.endswith(".sha256"):
            size = len(f"{digest}  {name[:-7]}\n")
        elif name in sizes:
            size = sizes[name]
        else:
            raise AssertionError(f"unknown size for {name}")
        assets.append(
            {
                "id": next_id,
                "name": name,
                "size": size,
                "digest": "sha256:" + digest,
            }
        )
        next_id += 1
    for name, entry in sorted(
        __import__("plugin_catalog_legacy_release").load_frozen_legacy_inventory().items()
    ):
        assets.append(
            {
                "id": next_id,
                "name": name,
                "size": entry["size"],
                "digest": "sha256:" + entry["sha256"],
            }
        )
        next_id += 1
    assets_path = root / "assets.json"
    assets_path.write_text(json.dumps(assets, indent=2) + "\n", encoding="utf-8")
    return {
        "dir": base_dir,
        "assets": assets,
        "assets_path": assets_path,
        "trust_key": signer.public_key_b64,
        "key_id": signer.key_id,
        "index_sha256": common.sha256_bytes(index_bytes),
        "trio_sha256": planner.trio_digest(index_bytes, sig_bytes, sums_bytes),
        "catalog": catalog,
    }


def write_signed_catalog_variant(base: dict, *, new_root: Path, mutate_catalog=None) -> Path:
    """Re-sign a modified catalog + sums for verification negative tests."""
    catalog = json.loads(json.dumps(base["catalog"]))
    if mutate_catalog is not None:
        mutate_catalog(catalog)
    common.validate_catalog(catalog)
    index_bytes = common.canonical_json(catalog)
    key_path = new_root / "resign.pem"
    subprocess.run(
        ["openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(key_path)],
        check=True,
        capture_output=True,
    )
    key_path.chmod(0o600)
    signer = common.Ed25519Signer(key_path, base["key_id"])
    sig_bytes = signer.sign(common.INDEX_SIG_DOMAIN, index_bytes)
    refs = builder._base_asset_references(catalog)
    checksums = builder._checksums_with_sidecars(refs)
    checksums[builder.INDEX_FILENAME] = common.sha256_bytes(index_bytes)
    checksums[builder.INDEX_SIG_FILENAME] = common.sha256_bytes(sig_bytes)
    sums_bytes = builder._format_sha256sums(checksums)
    base["dir"].joinpath(builder.INDEX_FILENAME).write_bytes(index_bytes)
    base["dir"].joinpath(builder.INDEX_SIG_FILENAME).write_bytes(sig_bytes)
    base["dir"].joinpath(builder.SHA256SUMS_FILENAME).write_bytes(sums_bytes)
    base["trust_key"] = signer.public_key_b64
    base["index_sha256"] = common.sha256_bytes(index_bytes)
    base["trio_sha256"] = planner.trio_digest(index_bytes, sig_bytes, sums_bytes)
    return base["dir"]


VERSIONS = {
    "rhvoice": "1.0.4",
    "espeak": "1.0.4",
    "espeak-ng": "1.0.2",
    "piper": "1.1.1",
    "piper-streaming": "1.0.2",
    "newfon": "0.6.0",
    "granit": "1.0.1",
    "lumen": "1.0.1",
    "vesper": "1.0.1",
    "zarya": "1.0.0",
    "kadet": "1.0.0",
    "largo": "1.0.0",
    "tremola": "1.0.0",
}


class PlannerTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(prefix="voicego-plan-test-", dir=str(vg_tmp.tmp_root()))
        self.root = Path(self.tmp.name)
        self.repo, self.expected = make_temp_repo(self.root, dict(VERSIONS))
        self.base = make_base(self.root, dict(VERSIONS), self.expected)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def plan(self, **overrides):
        kwargs = dict(
            repo=self.repo,
            lock_path=self.repo / "plugins" / "upstreams.lock.json",
            revisions_path=self.repo / "plugins" / "build-revisions.json",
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
                self.repo / "contrib" / "build" / "smoke-images.lock"
            ),
            event_name="workflow_dispatch",
        )
        kwargs.update(overrides)
        return planner.compute_plan(**kwargs)

    def test_verify_signed_base_and_noop_plan(self):
        state = planner.verify_signed_base(
            base_dir=self.base["dir"],
            assets=self.base["assets"],
            trust_key_b64=self.base["trust_key"],
            trust_key_id=self.base["key_id"],
        )
        self.assertEqual(state["index_sha256"], self.base["index_sha256"])
        self.assertEqual(state["trio_sha256"], self.base["trio_sha256"])
        self.assertEqual(state["frozen_legacy_count"], 10)
        plan = self.plan()
        self.assertFalse(plan["has_changes"])
        self.assertEqual(plan["build_matrix"], [])
        self.assertEqual(plan["data_matrix"], [])
        self.assertEqual(plan["smoke_matrix"], [])
        self.assertFalse(plan["negative_smoke"])
        self.assertTrue(plan["core_gate"])
        self.assertEqual(plan["base_index_sha256"], self.base["index_sha256"])
        self.assertEqual(plan["base_trio_sha256"], self.base["trio_sha256"])
        outputs = planner.read_plan_outputs(plan)
        self.assertEqual(outputs["has_changes"], "false")
        self.assertEqual(json.loads(outputs["build_matrix"]), {"include": []})

    def test_verify_base_rejects_tampering(self):
        # Wrong trust key / tampered signature.
        with self.assertRaises(planner.PlanError):
            planner.verify_signed_base(
                base_dir=self.base["dir"],
                assets=self.base["assets"],
                trust_key_b64="A" * 43,
            )
        # Tampered remote asset digest.
        assets = json.loads(json.dumps(self.base["assets"]))
        for item in assets:
            if item["name"].endswith("-linux-amd64.tar.gz"):
                item["digest"] = "sha256:" + "0" * 64
                break
        with self.assertRaises(planner.PlanError):
            planner.verify_signed_base(
                base_dir=self.base["dir"],
                assets=assets,
                trust_key_b64=self.base["trust_key"],
            )
        # Missing remote asset.
        assets = [item for item in self.base["assets"] if not item["name"].endswith(".sha256")][: -1]
        with self.assertRaises(planner.PlanError):
            planner.verify_signed_base(
                base_dir=self.base["dir"],
                assets=assets,
                trust_key_b64=self.base["trust_key"],
            )
        # Frozen legacy inventory drift.
        assets = json.loads(json.dumps(self.base["assets"]))
        for item in assets:
            if item["name"] == "plugin-index.json":
                item["size"] += 1
                break
        with self.assertRaises(planner.PlanError):
            planner.verify_signed_base(
                base_dir=self.base["dir"],
                assets=assets,
                trust_key_b64=self.base["trust_key"],
            )
        # Base sums drift.
        sums = self.base["dir"] / builder.SHA256SUMS_FILENAME
        original = sums.read_bytes()
        sums.write_bytes(original.replace(b"  plugin-index-v2.json", b"  plugin-index-v2.jsonX", 1))
        with self.assertRaises(planner.PlanError):
            planner.verify_signed_base(
                base_dir=self.base["dir"],
                assets=self.base["assets"],
                trust_key_b64=self.base["trust_key"],
            )
        sums.write_bytes(original)
        # verify-base digest drift abort.
        with self.assertRaises(planner.PlanError):
            planner.verify_base_unchanged(
                base_dir=self.base["dir"],
                assets=self.base["assets"],
                trust_key_b64=self.base["trust_key"],
                expected_index_sha256="0" * 64,
                expected_trio_sha256=self.base["trio_sha256"],
            )

    def test_targeted_engine_bump_plan(self):
        versions = dict(VERSIONS)
        versions["newfon"] = "0.6.1"
        repo2, expected2 = make_temp_repo(self.root / "bump", versions)
        # Existing base remains at 1.0.0; only newfon version changes.
        plan = self.plan(repo=repo2, lock_path=repo2 / "plugins" / "upstreams.lock.json",
                         revisions_path=repo2 / "plugins" / "build-revisions.json")
        self.assertTrue(plan["has_changes"])
        self.assertTrue(plan["has_native"])
        self.assertFalse(plan["has_data"])
        self.assertEqual(
            plan["build_matrix"],
            [
                {"engine": "newfon", "arch": "amd64", "runner": "ubuntu-24.04"},
                {"engine": "newfon", "arch": "arm64", "runner": "ubuntu-24.04-arm"},
            ],
        )
        self.assertEqual(plan["data_matrix"], [])
        self.assertTrue(plan["negative_smoke"])
        self.assertEqual(plan["smoke_engines"], "newfon")
        self.assertEqual(len(plan["smoke_matrix"]), 17)
        for row in plan["smoke_matrix"]:
            self.assertEqual(row["engines"], "newfon")
        self.assertEqual(
            sum(1 for row in plan["smoke_matrix"] if row["canonical"]),
            2,
        )
        self.assertEqual(plan["canonical_engine"], "espeak")
        self.assertEqual(plan["smoke_catalog_engines"], "espeak,newfon")
        self.assertIn("engine:zarya", plan["reuse_targets"])
        self.assertNotIn("engine:newfon", plan["reuse_targets"])

    def test_partial_arch_native_rebuild_rejected(self):
        versions = dict(VERSIONS)
        versions["rhvoice"] = "1.0.5"
        repo2, _ = make_temp_repo(self.root / "partial", versions)
        with self.assertRaises(planner.PlanError) as ctx:
            self.plan(
                repo=repo2,
                lock_path=repo2 / "plugins" / "upstreams.lock.json",
                revisions_path=repo2 / "plugins" / "build-revisions.json",
                arches_requested=["amd64"],
            )
        self.assertIn("dropping unselected arches is not allowed", str(ctx.exception))
        # targets=all with a single arch would also drop every arm64 entry.
        with self.assertRaises(planner.PlanError) as ctx:
            self.plan(
                requests=["all"],
                targets_raw="all",
                arches_requested=["amd64"],
            )
        self.assertIn("dropping unselected arches is not allowed", str(ctx.exception))
        # Data-only publishes may still restrict arches and keep base entries.
        lock_path = self.repo / "plugins" / "upstreams.lock.json"
        lock = json.loads(lock_path.read_text(encoding="utf-8"))
        for entry in lock["entries"]:
            if entry["id"] == "granit-voice-packs":
                entry["expected_artifacts"][0]["sha256"] = "f" * 64
        lock_path.write_text(json.dumps(lock, indent=2) + "\n", encoding="utf-8")
        plan = self.plan(arches_requested=["amd64"])
        self.assertTrue(plan["has_data"])
        self.assertFalse(plan["has_native"])
        self.assertEqual({row["arch"] for row in plan["smoke_matrix"]}, {"amd64"})

    def test_legacy_piper_published_assets_trigger_rebuild(self):
        lock = json.loads(
            (self.repo / "plugins" / "upstreams.lock.json").read_text(encoding="utf-8")
        )
        legacy_assets = []
        for template in metadata.asset_templates("piper"):
            asset_id = str(template["id"])
            legacy_assets.append(
                {
                    "id": asset_id,
                    "kind": "model",
                    "asset_version": "1.0.0",
                    "artifacts": [
                        {
                            "variant": "linux-amd64",
                            "arch": "amd64",
                            "url": (
                                "https://github.com/k2-fsa/sherpa-onnx/releases/download/"
                                f"tts-models/vits-piper-{asset_id}.tar.bz2"
                            ),
                            "sha256": "a" * 64,
                            "size": 1,
                            "format": "tar.bz2",
                        }
                    ],
                }
            )
        base_catalog = {"plugins": {"piper": {"assets": legacy_assets}}}
        state = planner._data_target_state(
            engine="piper",
            base_catalog=base_catalog,
            lock=lock,
            url_base=common.DEFAULT_URL_BASE,
        )
        self.assertEqual(state["status"], "rebuild")
        self.assertTrue(any("asset_version" in reason for reason in state["reasons"]))
        # A same-version descriptor without the data artifact remains a hard error.
        first_version = str(metadata.asset_templates("piper")[0]["asset_version"])
        for asset in legacy_assets:
            asset["asset_version"] = first_version
        with self.assertRaises(planner.PlanError) as ctx:
            planner._data_target_state(
                engine="piper",
                base_catalog=base_catalog,
                lock=lock,
                url_base=common.DEFAULT_URL_BASE,
            )
        self.assertIn("has no data artifact", str(ctx.exception))

    def test_models_piper_refresh_is_live(self):
        self.assertEqual(
            planner.parse_requested_targets("models:piper"), ["models:piper"]
        )
        import copy

        catalog = copy.deepcopy(self.base["catalog"])
        catalog["plugins"]["piper"]["assets"][0]["description"] = "stale metadata description"
        plan = self.plan(
            requests=["models:piper"],
            targets_raw="models:piper",
            base={
                "catalog": catalog,
                "index_sha256": self.base["index_sha256"],
                "trio_sha256": self.base["trio_sha256"],
                "frozen_legacy_count": 10,
                "by_name": {},
            },
        )
        self.assertTrue(plan["has_changes"])
        self.assertIn("piper", plan["assemble_data_only_engines"])
        self.assertIn("piper", plan["refresh_engines"])
        self.assertEqual(plan["data_matrix"], [])

    def test_push_without_before_sha_runs_core_gate(self):
        plan = self.plan(
            event_name="push",
            changed_paths=None,
            explicit_core_gate=None,
        )
        self.assertTrue(plan["core_gate"])

    def test_data_rebuild_plan_and_filtered_smoke(self):
        lock_path = self.repo / "plugins" / "upstreams.lock.json"
        lock = json.loads(lock_path.read_text(encoding="utf-8"))
        for entry in lock["entries"]:
            if entry["id"] == "granit-voice-packs":
                entry["expected_artifacts"][0]["sha256"] = "f" * 64
        lock_path.write_text(json.dumps(lock, indent=2) + "\n", encoding="utf-8")
        plan = self.plan()
        self.assertTrue(plan["has_changes"])
        self.assertFalse(plan["has_native"])
        self.assertTrue(plan["has_data"])
        self.assertEqual(plan["build_matrix"], [])
        self.assertEqual(
            plan["data_matrix"],
            [{"target": "granit", "engines": "granit", "runner": "ubuntu-24.04"}],
        )
        self.assertEqual(plan["data_manifest_engines"], ["granit"])
        self.assertIn("granit", plan["assemble_data_only_engines"])
        self.assertFalse(plan["negative_smoke"])
        self.assertEqual(len(plan["smoke_matrix"]), 2)
        self.assertEqual({row["arch"] for row in plan["smoke_matrix"]}, {"amd64", "arm64"})
        self.assertTrue(all(row["role"] == "positive" for row in plan["smoke_matrix"]))

    def test_targets_validation(self):
        self.assertEqual(planner.parse_requested_targets("auto"), ["auto"])
        self.assertEqual(
            planner.parse_requested_targets("engine:zarya,data:granit"),
            ["engine:zarya", "data:granit"],
        )
        with self.assertRaises(planner.PlanError):
            planner.parse_requested_targets("engine:unknown")
        with self.assertRaises(planner.PlanError):
            planner.parse_requested_targets("engine:zarya,auto")
        with self.assertRaises(planner.PlanError):
            planner.parse_arches("riscv64")
        plan = self.plan(requests=["engine:zarya"], targets_raw="engine:zarya")
        self.assertFalse(plan["has_changes"])
        self.assertIn("engine:zarya", plan["reuse_targets"])

    def test_core_gate_policy(self):
        plan = self.plan(
            event_name="push",
            changed_paths=["plugins/build-revisions.json", "cmd/voicego-engine-zarya/engine.go"],
            explicit_core_gate=None,
        )
        self.assertFalse(plan["core_gate"])
        plan = self.plan(
            event_name="push",
            changed_paths=["cmd/voicegod/main.go", "plugins/build-revisions.json"],
            explicit_core_gate=None,
        )
        self.assertTrue(plan["core_gate"])


class BaseMergeBuilderTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(prefix="voicego-merge-test-", dir=str(vg_tmp.tmp_root()))
        self.root = Path(self.tmp.name)
        self.repo, self.expected = make_temp_repo(self.root, dict(VERSIONS))
        self.base = make_base(self.root, dict(VERSIONS), self.expected)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def _bundle(self, name: str, engine: str, version: str, arch: str, payload: bytes) -> Path:
        bundle = self.root / name / f"{engine}-bundle"
        bundle.mkdir(parents=True, exist_ok=True)
        binary = f"voicego-engine-{engine}"
        (bundle / binary).write_bytes(payload)
        (bundle / binary).chmod(0o755)
        template = f"{engine}.example.toml"
        (bundle / template).write_text("[engine]\n", encoding="utf-8")
        (bundle / template).chmod(0o644)
        (bundle / "LICENSE.txt").write_text("license text\n", encoding="utf-8")
        (bundle / "LICENSE.txt").chmod(0o644)
        files = {
            binary: {
                "sha256": common.sha256_bytes(payload),
                "size": len(payload),
                "mode": "0755",
            },
            template: {
                "sha256": common.sha256_bytes(b"[engine]\n"),
                "size": len(b"[engine]\n"),
                "mode": "0644",
            },
            "LICENSE.txt": {
                "sha256": common.sha256_bytes(b"license text\n"),
                "size": len(b"license text\n"),
                "mode": "0644",
            },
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
        return bundle

    def test_merge_reuses_untouched_and_union_checksums(self):
        # Rebuild only newfon from a new bundle while keeping granit/piper etc.
        versions = dict(VERSIONS)
        versions["newfon"] = "0.6.1"
        repo2, expected2 = make_temp_repo(self.root / "merge", versions)
        # Copy the merged repo files but keep base catalog at 0.6.0.
        newfon_bundle = self._bundle("bundles", "newfon", "0.6.1", "amd64", b"new newfon bytes\n")
        out_dir = self.root / "merged-out"
        args = [
            "--repo", str(repo2),
            "--allow-unsigned",
            "--engines", "newfon",
            "--arch", "amd64",
            "--bundle", f"newfon:amd64={newfon_bundle}",
            "--host-requirements",
            f"newfon:amd64={self._write_host('newfon-amd64', 'amd64')}",
            "--base-index", str(self.base["dir"] / builder.INDEX_FILENAME),
            "--base-sums", str(self.base["dir"] / builder.SHA256SUMS_FILENAME),
            "--out-dir", str(out_dir),
            "--work-dir", str(self.root / "work"),
            "--force",
        ]
        # The merged catalog keeps base data descriptors for newfon even
        # without a new data manifest.
        proc = subprocess.run(
            [sys.executable, "-B", str(SCRIPTS_DIR / "build_plugin_catalog.py"), *args],
            capture_output=True,
            text=True,
            cwd=self.root,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr + proc.stdout)
        merged = json.loads((out_dir / builder.INDEX_FILENAME).read_text(encoding="utf-8"))
        base_catalog = self.base["catalog"]
        # Untouched engines are byte-identical canonical objects.
        import copy

        for engine in planner.SUPPORTED_ENGINES:
            if engine == "newfon":
                continue
            self.assertEqual(
                common.canonical_json(merged["plugins"][engine]),
                common.canonical_json(base_catalog["plugins"][engine]),
                f"untouched engine {engine} changed",
            )
        newfon_new = merged["plugins"]["newfon"]
        self.assertIn("0.6.1", newfon_new["versions"])
        self.assertNotIn("0.6.0", newfon_new["versions"])
        self.assertEqual(
            newfon_new["assets"], base_catalog["plugins"]["newfon"]["assets"]
        )
        # Local newfon archive only; no unsigned SHA256SUMS.
        self.assertTrue((out_dir / "newfon-0.6.1-linux-amd64.tar.gz").is_file())
        self.assertFalse((out_dir / "newfon-0.6.0-linux-amd64.tar.gz").exists())
        self.assertFalse((out_dir / "granit-1.0.0-linux-amd64.tar.gz").exists())

    def _write_host(self, name: str, arch: str) -> Path:
        folder = self.root / "hosts" / name
        folder.mkdir(parents=True, exist_ok=True)
        path = folder / "newfon.host-requirements.json"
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
            ),
            encoding="utf-8",
        )
        return path

    def test_same_version_changed_bytes_rejected(self):
        versions = dict(VERSIONS)
        # Same newfon 1.0.0 version but different bundle bytes.
        bundle = self._bundle("bad-bundle", "newfon", "0.6.0", "amd64", b"different bytes\n")
        repo2, _ = make_temp_repo(self.root / "samever", versions)
        args = [
            "--repo", str(repo2),
            "--allow-unsigned",
            "--engines", "newfon",
            "--arch", "amd64",
            "--bundle", f"newfon:amd64={bundle}",
            "--host-requirements",
            f"newfon:amd64={self._write_host('newfon-bad', 'amd64')}",
            "--base-index", str(self.base["dir"] / builder.INDEX_FILENAME),
            "--base-sums", str(self.base["dir"] / builder.SHA256SUMS_FILENAME),
            "--out-dir", str(self.root / "bad-out"),
            "--work-dir", str(self.root / "bad-work"),
            "--force",
        ]
        proc = subprocess.run(
            [sys.executable, "-B", str(SCRIPTS_DIR / "build_plugin_catalog.py"), *args],
            capture_output=True,
            text=True,
            cwd=self.root,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("same-version", proc.stderr + proc.stdout + proc.stderr)


if __name__ == "__main__":
    unittest.main(verbosity=2)
