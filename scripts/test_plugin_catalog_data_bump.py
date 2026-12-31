#!/usr/bin/env python3
"""Offline tests for ADR-0024 Phase 0 data auto-bump and dual-accept lock support."""
from __future__ import annotations

import copy
import hashlib
import json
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

import engine_contracts as ec  # noqa: E402
import pin_voicepack_release as pinner  # noqa: E402
import plugin_catalog_bump as bump  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

LOCK_PATH = REPO_ROOT / "plugins" / "upstreams.lock.json"
ALLOWLIST_PATH = REPO_ROOT / "configs" / "data-auto-bump-allowlist.json"


def load_lock() -> dict:
    return json.loads(LOCK_PATH.read_text(encoding="utf-8"))


def entry_by_id(lock: dict, entry_id: str) -> dict:
    for entry in lock["entries"]:
        if entry.get("id") == entry_id:
            return entry
    raise AssertionError(f"missing lock entry {entry_id}")


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def data_report(lock: dict, **overrides) -> dict:
    entry = entry_by_id(lock, "zarya-voice-packs")
    old_archive = entry["expected_artifacts"][0]["archive"]
    base = {
        "schema_version": 1,
        "changed": True,
        "errors": 0,
        "error_entries": [],
        "pending_pin": {"total": 0, "entries": []},
        "entries": [
            {
                "id": "zarya-voice-packs",
                "kind": "data",
                "status": "ok",
                "locked_ref": "voicepacks-v1",
                "observed_ref": "voicepacks-v2",
                "observed_commit": "a" * 40,
                "changed": True,
                "assets_added": ["zarya-voice-sonya-1.0.1.tar.gz"],
                "assets_removed": [old_archive],
                "assets_changed": [],
            }
        ],
    }
    entry_report = base["entries"][0]
    for key, value in overrides.items():
        if key == "entry":
            entry_report.update(value)
        else:
            base[key] = value
    return base


def write_archive(release_dir: Path, asset_id: str, version: str, payload: bytes | None = None) -> tuple[str, str, int]:
    archive = f"{asset_id}-{version}.tar.gz"
    data = payload if payload is not None else f"payload-{asset_id}-{version}\n".encode()
    path = release_dir / archive
    path.write_bytes(data)
    sha = sha256_bytes(data)
    (release_dir / (archive + ".sha256")).write_text(
        f"{sha}  {archive}\n", encoding="ascii"
    )
    return archive, sha, len(data)


def write_zarya_release(release_dir: Path, version: str = "1.0.1", tag: str = "voicepacks-v2") -> None:
    release_dir.mkdir(parents=True, exist_ok=True)
    archive, sha, size = write_archive(release_dir, "zarya-voice-sonya", version)
    manifest = {
        "engine": "zarya",
        "tag": tag,
        "asset_version": version,
        "assets": [
            {
                "id": "sonya",
                "asset_id": "zarya-voice-sonya",
                "archive": archive,
                "sha256": sha,
                "size": size,
            }
        ],
    }
    (release_dir / "voicepacks-manifest.json").write_text(
        json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )


def copy_scripts(repo: Path) -> None:
    (repo / "scripts").mkdir(parents=True)
    for name in (
        "plugin_catalog_bump.py",
        "plugin_catalog_common.py",
        "plugin_catalog_metadata.py",
        "plugin_upstreams.py",
        "pin_voicepack_release.py",
        "vg_tmp.py",
    ):
        shutil.copy2(SCRIPTS_DIR / name, repo / "scripts" / name)


def prepare_repo(root: Path) -> Path:
    repo = root / "repo"
    copy_scripts(repo)
    (repo / "plugins").mkdir()
    shutil.copy2(LOCK_PATH, repo / "plugins" / "upstreams.lock.json")
    (repo / "configs").mkdir()
    shutil.copy2(ALLOWLIST_PATH, repo / "configs" / "data-auto-bump-allowlist.json")
    (repo / "cmd" / "voicego-engine-zarya").mkdir(parents=True)
    (repo / "cmd" / "voicego-engine-zarya" / "engine.go").write_text(
        'package main\n\nconst pluginVersion = "1.0.0"\n', encoding="utf-8"
    )
    return repo


def mixed_piper_streaming_release(release_dir: Path) -> tuple[list[str], dict[str, str]]:
    release_dir.mkdir(parents=True, exist_ok=True)
    cfg = pinner._engine_config("piper-streaming", ALLOWLIST_PATH)
    asset_ids = list(cfg["asset_ids"])
    versions = {asset_id: "1.0.0" for asset_id in asset_ids}
    versions[asset_ids[-1]] = "1.2.0"
    for asset_id in asset_ids:
        version = versions[asset_id]
        archive, sha, size = write_archive(release_dir, asset_id, version)
        manifest = {
            "engine": "piper-streaming",
            "tag": "voicepacks-v2",
            "asset_id": asset_id,
            "asset_version": version,
            "archive": archive,
            "sha256": sha,
            "size": size,
            "source_revision": "voicepacks-v2",
        }
        (release_dir / f"{asset_id}-{version}.manifest.json").write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
    return asset_ids, versions


class DataBumpTest(unittest.TestCase):
    def test_allowlist_config_and_new_engine_pin_configs(self) -> None:
        allowlist = pinner.load_allowlist(ALLOWLIST_PATH)
        for engine in ("rhvoice", "espeak", "piper", "piper-streaming", "zarya", "granit"):
            self.assertIn(engine, allowlist)
            cfg = allowlist[engine]
            self.assertEqual(
                set(cfg["metadata_constants"]),
                {"source_url", "source_revision", "build_recipe", "asset_version"},
            )
            self.assertEqual(cfg["asset_ids"], sorted(set(cfg["asset_ids"])))
        expected = {
            "rhvoice": ("rhvoice-voice-packs", "rhvoice-voice-pack-release-v1", "1.0.0"),
            "espeak": ("espeak-voice-packs", "espeak-voice-pack-release-v1", "1.0.1"),
            "piper": ("piper-voice-packs", "piper-model-release-v1", "1.1.0"),
            "piper-streaming": (
                "piper-streaming-voice-packs",
                "piper-streaming-voice-pack-release-v1",
                "1.0.0",
            ),
        }
        for engine, (entry_id, recipe, version) in expected.items():
            cfg = pinner._engine_config(engine, ALLOWLIST_PATH)
            self.assertEqual(cfg["entry"], entry_id)
            self.assertEqual(cfg["entry_id"], entry_id)
            self.assertEqual(cfg["recipe"], recipe)
            self.assertEqual(cfg["version"], version)
            self.assertEqual(cfg["asset_mode"], "asset_id")
            self.assertEqual(cfg["allow_release_change"], True)
        zarya_cfg = pinner._engine_config("zarya", ALLOWLIST_PATH)
        self.assertEqual(zarya_cfg["asset_mode"], "voice_pack")
        self.assertEqual(zarya_cfg["entry_id"], "zarya-voice-packs")
        # Existing engine metadata remains the source of truth for identity.
        with self.assertRaisesRegex(pinner.PinError, "does not match built-in metadata"):
            temp = Path(tempfile.mkdtemp(prefix="bad-allow-", dir=str(vg_tmp.tmp_root())))
            doc = json.loads(ALLOWLIST_PATH.read_text(encoding="utf-8"))
            doc["engines"]["zarya"]["repo"] = "Ravino/other"
            path = temp / "allow.json"
            path.write_text(json.dumps(doc), encoding="utf-8")
            try:
                pinner._engine_config("zarya", path)
            finally:
                shutil.rmtree(temp, ignore_errors=True)

    def test_plan_and_dry_run(self) -> None:
        lock = load_lock()
        report = data_report(lock)
        plan = bump.analyze(report=report, lock=lock, repo=REPO_ROOT)
        self.assertTrue(plan["eligible"], plan["reasons"])
        self.assertEqual(len(plan["bumps"]), 1)
        item = plan["bumps"][0]
        self.assertEqual(item["kind"], "data")
        self.assertEqual(item["engine"], "zarya")
        self.assertEqual(item["entry_id"], "zarya-voice-packs")
        self.assertEqual(item["old_ref"], "voicepacks-v1")
        self.assertEqual(item["new_ref"], "voicepacks-v2")
        self.assertIsNone(item["old_plugin_version"])
        self.assertIsNone(item["new_plugin_version"])
        self.assertEqual(item["asset_version"], "1.0.1")
        self.assertEqual(item["branch"], "auto-bump/zarya-voicepacks-v2")
        self.assertEqual(
            item["metadata_constants"],
            allowlist_entry_constants("zarya"),
        )
        with tempfile.TemporaryDirectory(
            prefix="data-bump-dry-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            release = root / "release"
            write_zarya_release(release)
            summary = bump.apply_bump(
                bump=item,
                repo=REPO_ROOT,
                dry_run=True,
                allowlist_path=ALLOWLIST_PATH,
                release_dir=release,
            )
            self.assertTrue(summary["dry_run"])
            self.assertIsNone(summary["version_file"])
            self.assertEqual(summary["new_plugin_version"], None)
            cmd = summary["pin_command"]
            self.assertTrue(any(part.endswith("pin_voicepack_release.py") for part in cmd))
            self.assertIn("--allow-release-change", cmd)
            self.assertIn("--write-lock", cmd)
            self.assertIn("--release-dir", cmd)
            self.assertIn("voicepacks-v2", cmd)
            self.assertIn("1.0.1", cmd)

    def test_end_to_end_apply_updates_lock_and_metadata_without_plugin_bump(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="data-bump-apply-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            repo = prepare_repo(root)
            release = root / "release"
            write_zarya_release(release)
            lock_path = repo / "plugins" / "upstreams.lock.json"
            metadata_path = repo / "scripts" / "plugin_catalog_metadata.py"
            engine_path = repo / "cmd" / "voicego-engine-zarya" / "engine.go"
            lock = json.loads(lock_path.read_text(encoding="utf-8"))
            report = data_report(lock)
            plan = bump.analyze(report=report, lock=lock, repo=repo)
            self.assertTrue(plan["eligible"], plan["reasons"])
            item = plan["bumps"][0]

            # Dry-run leaves the tree untouched.
            before_lock = lock_path.read_text(encoding="utf-8")
            before_meta = metadata_path.read_text(encoding="utf-8")
            before_engine = engine_path.read_text(encoding="utf-8")
            dry = bump.apply_bump(
                bump=item, repo=repo, dry_run=True, release_dir=release
            )
            self.assertTrue(dry["dry_run"])
            self.assertEqual(lock_path.read_text(encoding="utf-8"), before_lock)
            self.assertEqual(metadata_path.read_text(encoding="utf-8"), before_meta)

            summary = bump.apply_bump(
                bump=item, repo=repo, dry_run=False, release_dir=release
            )
            self.assertEqual(summary["entry_id"], "zarya-voice-packs")
            updated = json.loads(lock_path.read_text(encoding="utf-8"))
            self.assertEqual(pu.validate_lock(updated), [])
            entry = entry_by_id(updated, "zarya-voice-packs")
            self.assertEqual(entry["ref"], "voicepacks-v2")
            self.assertEqual(
                entry["source_url"],
                "https://github.com/Ravino/voicego-engine-zarya/releases/tag/voicepacks-v2",
            )
            art = entry["expected_artifacts"][0]
            self.assertEqual(art["archive"], "zarya-voice-sonya-1.0.1.tar.gz")
            self.assertEqual(
                art["url"],
                "https://github.com/Ravino/voicego-engine-zarya/releases/download/"
                "voicepacks-v2/zarya-voice-sonya-1.0.1.tar.gz",
            )
            self.assertEqual(
                art["sha256"],
                sha256_bytes(release.joinpath(art["archive"]).read_bytes()),
            )
            meta_text = metadata_path.read_text(encoding="utf-8")
            self.assertIn('ZARYA_VOICE_SOURCE_REVISION = "voicepacks-v2"', meta_text)
            self.assertIn('ZARYA_VOICE_ASSET_VERSION = "1.0.1"', meta_text)
            self.assertIn(
                'ZARYA_VOICE_SOURCE_URL = "https://github.com/Ravino/voicego-engine-zarya/releases/tag/voicepacks-v2"',
                meta_text,
            )
            self.assertIn(
                'ZARYA_VOICE_DATA_BUILD_RECIPE = "zarya-voice-pack-release-v1"',
                meta_text,
            )
            self.assertEqual(engine_path.read_text(encoding="utf-8"), before_engine)
            # The copied metadata module still imports cleanly.
            compile(meta_text, str(metadata_path), "exec")

    def test_apply_rolls_back_when_pin_verification_fails(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="data-bump-rollback-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            repo = prepare_repo(root)
            release = root / "release"
            write_zarya_release(release)
            manifest_path = release / "voicepacks-manifest.json"
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            manifest["assets"][0]["sha256"] = "0" * 64
            manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
            lock_path = repo / "plugins" / "upstreams.lock.json"
            metadata_path = repo / "scripts" / "plugin_catalog_metadata.py"
            before_lock = lock_path.read_text(encoding="utf-8")
            before_meta = metadata_path.read_text(encoding="utf-8")
            lock = json.loads(before_lock)
            plan = bump.analyze(report=data_report(lock), lock=lock, repo=repo)
            self.assertTrue(plan["eligible"], plan["reasons"])
            with self.assertRaises(bump.BumpError) as ctx:
                bump.apply_bump(
                    bump=plan["bumps"][0], repo=repo, dry_run=False, release_dir=release
                )
            self.assertIn("pin_voicepack_release failed", str(ctx.exception))
            self.assertEqual(lock_path.read_text(encoding="utf-8"), before_lock)
            self.assertEqual(metadata_path.read_text(encoding="utf-8"), before_meta)

    def test_fail_closed_planner_cases(self) -> None:
        lock = load_lock()
        cases: list[tuple[str, dict, dict]] = []

        with tempfile.TemporaryDirectory(
            prefix="data-bump-fail-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            # Explicit missing allowlist path.
            missing = root / "missing.json"
            base = data_report(lock)
            plan = bump.analyze(
                report=base, lock=lock, repo=REPO_ROOT, allowlist_path=missing
            )
            self.assertFalse(plan["eligible"])
            self.assertTrue(any("allowlist-error" in r for r in plan["reasons"]))

            malformed = root / "malformed.json"
            doc = json.loads(ALLOWLIST_PATH.read_text(encoding="utf-8"))
            del doc["engines"]["zarya"]["metadata_constants"]["asset_version"]
            malformed.write_text(json.dumps(doc), encoding="utf-8")
            plan = bump.analyze(
                report=base, lock=lock, repo=REPO_ROOT, allowlist_path=malformed
            )
            self.assertFalse(plan["eligible"])
            self.assertTrue(any("allowlist-error" in r for r in plan["reasons"]))

            # entry not listed in the allowlist
            excluded_path = root / "excluded.json"
            doc = json.loads(ALLOWLIST_PATH.read_text(encoding="utf-8"))
            del doc["engines"]["zarya"]
            excluded_path.write_text(json.dumps(doc), encoding="utf-8")
            plan = bump.analyze(
                report=base,
                lock=lock,
                repo=REPO_ROOT,
                allowlist_path=excluded_path,
            )
            self.assertFalse(plan["eligible"])
            self.assertIn("data-entry-not-allowlisted:zarya-voice-packs", plan["reasons"])

        # engine changed (both entries in report)
        engine_changed = data_report(lock)
        engine_changed["entries"].append(
            {
                "id": "zarya-engine",
                "kind": "engine",
                "status": "ok",
                "locked_ref": "v0.2.0",
                "observed_ref": "v0.3.0",
                "observed_commit": "b" * 40,
                "changed": True,
                "assets_added": ["zarya-tts-0.3.0-linux-amd64.tar.gz"],
                "assets_removed": [],
                "assets_changed": [],
            }
        )
        cases.append(("engine-changed:zarya", engine_changed, lock))

        lock_track_off = copy.deepcopy(lock)
        entry_by_id(lock_track_off, "zarya-voice-packs")["track_latest"] = False
        cases.append(("not-track-latest:zarya-voice-packs", data_report(lock), lock_track_off))

        lock_watch = copy.deepcopy(lock)
        entry_by_id(lock_watch, "zarya-voice-packs")["asset_watch"] = "all"
        cases.append(("not-pinned-only:zarya-voice-packs", data_report(lock), lock_watch))

        lock_pattern = copy.deepcopy(lock)
        entry_by_id(lock_pattern, "zarya-voice-packs")["release_tag_pattern"] = "^v[0-9]+\\.[0-9]+\\.[0-9]+$"
        cases.append(("release-tag-pattern-mismatch:zarya-voice-packs", data_report(lock), lock_pattern))

        cases.append(
            (
                "non-bump-ref:zarya-voice-packs",
                data_report(lock, entry={"observed_ref": "voicepacks-v1"}),
                lock,
            )
        )
        cases.append(
            (
                "non-bump-ref:zarya-voice-packs",
                data_report(lock, entry={"observed_ref": "voicepacks-v0"}),
                lock,
            )
        )
        cases.append(
            (
                "non-bump-ref:zarya-voice-packs",
                data_report(lock, entry={"observed_ref": "v1.0.0"}),
                lock,
            )
        )

        lock_repo = copy.deepcopy(lock)
        entry_by_id(lock_repo, "zarya-voice-packs")["repo"] = "Ravino/voicego-engine-other"
        cases.append(("allowlist-metadata-mismatch:zarya-voice-packs", data_report(lock), lock_repo))

        lock_recipe = copy.deepcopy(lock)
        entry_by_id(lock_recipe, "zarya-voice-packs")["build_recipe_id"] = "other-recipe-v1"
        cases.append(("allowlist-metadata-mismatch:zarya-voice-packs", data_report(lock), lock_recipe))

        lock_license = copy.deepcopy(lock)
        entry_by_id(lock_license, "zarya-voice-packs")["license"] = "Changed License"
        cases.append(("license-mismatch:zarya-voice-packs", data_report(lock), lock_license))

        cases.append(
            (
                "assets-changed:zarya-voice-packs",
                data_report(lock, entry={"assets_changed": ["zarya-voice-sonya-1.0.0.tar.gz"]}),
                lock,
            )
        )
        cases.append(
            (
                "no-added-assets:zarya-voice-packs",
                data_report(lock, entry={"assets_added": []}),
                lock,
            )
        )
        cases.append(
            (
                "no-removed-assets:zarya-voice-packs",
                data_report(lock, entry={"assets_removed": []}),
                lock,
            )
        )
        cases.append(
            (
                "unexpected-removed-assets:zarya-voice-packs",
                data_report(lock, entry={"assets_removed": ["zarya-voice-sonya-0.9.0.tar.gz"]}),
                lock,
            )
        )
        cases.append(
            (
                "reused-archive-name:zarya-voice-packs",
                data_report(
                    lock,
                    entry={
                        "assets_added": ["zarya-voice-sonya-1.0.0.tar.gz"],
                    },
                ),
                lock,
            )
        )
        cases.append(
            (
                "archive-not-allowlisted:zarya-voice-packs",
                data_report(
                    lock,
                    entry={"assets_added": ["zarya-voice-sonya-1.0.1.zip"]},
                ),
                lock,
            )
        )
        cases.append(
            (
                "new-or-ambiguous-asset-id:zarya-voice-packs",
                data_report(
                    lock,
                    entry={"assets_added": ["zarya-voice-olga-1.0.1.tar.gz"]},
                ),
                lock,
            )
        )
        cases.append(
            (
                "ambiguous-asset-version:zarya-voice-packs",
                data_report(
                    lock,
                    entry={
                        "assets_added": [
                            "zarya-voice-sonya-1.0.1.tar.gz",
                            "zarya-voice-sonya-1.0.2.tar.gz",
                        ]
                    },
                ),
                lock,
            )
        )

        lock_old = copy.deepcopy(lock)
        old_art = entry_by_id(lock_old, "zarya-voice-packs")["expected_artifacts"][0]
        old_art["archive"] = "zarya-voice-sonya-1.0.5.tar.gz"
        old_art["url"] = old_art["url"].replace("1.0.0.tar.gz", "1.0.5.tar.gz")
        cases.append(
            (
                "non-bump-asset-version:zarya-voice-packs",
                data_report(lock, entry={"assets_removed": ["zarya-voice-sonya-1.0.5.tar.gz"]}),
                lock_old,
            )
        )
        lock_unparsed = copy.deepcopy(lock)
        unp_art = entry_by_id(lock_unparsed, "zarya-voice-packs")["expected_artifacts"][0]
        unp_art["archive"] = "zarya-voice-sonya.tar.gz"
        unp_art["url"] = unp_art["url"].replace("zarya-voice-sonya-1.0.0.tar.gz", "zarya-voice-sonya.tar.gz")
        cases.append(
            (
                "unparseable-old-asset-version:zarya-voice-packs",
                data_report(lock, entry={"assets_removed": ["zarya-voice-sonya.tar.gz"]}),
                lock_unparsed,
            )
        )

        for expected, report, lock_doc in cases:
            plan = bump.analyze(report=report, lock=lock_doc, repo=REPO_ROOT)
            self.assertFalse(plan["eligible"], expected)
            self.assertEqual(plan["bumps"], [], expected)
            self.assertTrue(
                any(expected in reason for reason in plan["reasons"]),
                f"{expected} not in {plan['reasons']}",
            )

    def test_piper_streaming_mixed_per_asset_versions(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="ps-mixed-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            release = root / "release"
            asset_ids, versions = mixed_piper_streaming_release(release)
            entry = pinner.build_entry(
                "piper-streaming",
                release,
                "voicepacks-v2",
                "1.2.0",
                allowlist_path=ALLOWLIST_PATH,
                expected_asset_ids=asset_ids,
            )
            self.assertEqual(entry["id"], "piper-streaming-voice-packs")
            self.assertEqual(entry["ref"], "voicepacks-v2")
            self.assertEqual(entry["build_recipe_id"], "piper-streaming-voice-pack-release-v1")
            artifacts = {a["id"]: a for a in entry["expected_artifacts"]}
            self.assertEqual(sorted(artifacts), asset_ids)
            for asset_id in asset_ids:
                self.assertEqual(
                    artifacts[asset_id]["archive"],
                    f"{asset_id}-{versions[asset_id]}.tar.gz",
                )
            lock = {"schema_version": 1, "entries": [entry]}
            self.assertEqual(pu.validate_lock(lock), [])

            # An asset ID outside the allowlist is rejected on pin.
            bad = root / "bad"
            bad.mkdir()
            cfg = pinner._engine_config("piper-streaming", ALLOWLIST_PATH)
            for asset_id in list(cfg["asset_ids"]) + ["piper-streaming-extra"]:
                archive, sha, size = write_archive(bad, asset_id, "1.2.0")
            manifest = {
                "engine": "piper-streaming",
                "tag": "voicepacks-v2",
                "asset_version": "1.2.0",
                "assets": [
                    {
                        "asset_id": asset_id,
                        "asset_version": "1.2.0",
                        "archive": f"{asset_id}-1.2.0.tar.gz",
                        "sha256": sha256_bytes(
                            (bad / f"{asset_id}-1.2.0.tar.gz").read_bytes()
                        ),
                        "size": (bad / f"{asset_id}-1.2.0.tar.gz").stat().st_size,
                    }
                    for asset_id in list(cfg["asset_ids"]) + ["piper-streaming-extra"]
                ],
            }
            (bad / "voicepacks-manifest.json").write_text(
                json.dumps(manifest), encoding="utf-8"
            )
            with self.assertRaisesRegex(pinner.PinError, "unexpected voice pack or asset id"):
                pinner.build_entry(
                    "piper-streaming",
                    bad,
                    "voicepacks-v2",
                    "1.2.0",
                    allowlist_path=ALLOWLIST_PATH,
                )

    def test_pinner_protected_metadata_rejects_license_change(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="pinner-protected-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            repo = prepare_repo(root)
            release = root / "release"
            write_zarya_release(release)
            lock_path = repo / "plugins" / "upstreams.lock.json"
            lock = json.loads(lock_path.read_text(encoding="utf-8"))
            entry_by_id(lock, "zarya-voice-packs")["license"] = "Changed License"
            lock_path.write_text(json.dumps(lock, indent=2, sort_keys=True) + "\n", encoding="utf-8")
            proc = subprocess.run(
                [
                    sys.executable,
                    "-B",
                    str(repo / "scripts" / "pin_voicepack_release.py"),
                    "--engine",
                    "zarya",
                    "--tag",
                    "voicepacks-v2",
                    "--version",
                    "1.0.1",
                    "--lock",
                    str(lock_path),
                    "--allowlist",
                    str(repo / "configs" / "data-auto-bump-allowlist.json"),
                    "--release-dir",
                    str(release),
                    "--allow-release-change",
                    "--write-lock",
                ],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("protected lock metadata", proc.stderr)
            self.assertEqual(
                entry_by_id(
                    json.loads(lock_path.read_text(encoding="utf-8")),
                    "zarya-voice-packs",
                )["license"],
                "Changed License",
            )


def allowlist_entry_constants(engine: str) -> dict[str, str]:
    allowlist = pinner.load_allowlist(ALLOWLIST_PATH)
    return dict(allowlist[engine]["metadata_constants"])


class DualAcceptTest(unittest.TestCase):
    def _engine_entry(self, engine: str) -> dict:
        repo = f"Ravino/voicego-engine-{engine}"
        version = "1.0.0"
        ref = f"v{version}"
        artifacts = []
        for arch in ("amd64", "arm64"):
            archive = f"{engine}-tts-{version}-linux-{arch}.tar.gz"
            artifacts.append(
                {
                    "id": f"{engine}-engine-{arch}",
                    "arch": arch,
                    "archive": archive,
                    "url": f"https://github.com/{repo}/releases/download/{ref}/{archive}",
                    "sha256": "a" * 64,
                    "size": 100 + len(arch),
                }
            )
        artifacts.sort(key=lambda a: a["id"])
        return {
            "id": f"{engine}-engine",
            "kind": "engine",
            "repo": repo,
            "ref": ref,
            "commit": "b" * 40,
            "watched": "releases",
            "track_latest": True,
            "release_tag_pattern": r"^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
            "asset_watch": "all",
            "source_url": f"https://github.com/{repo}/releases/tag/{ref}",
            "license": "MIT",
            "build_recipe_id": f"{engine}-engine-release-v1",
            "artifact_source": "upstream",
            "notes": f"Pinned {engine} external engine release",
            "engine": {
                "name": engine,
                "version": version,
                "c_abi": {"major": 1, "minor": 0},
                "header_sha256": "c" * 64,
                "supported_arches": ["amd64", "arm64"],
                "min_glibc": "2.31",
            },
            "expected_artifacts": artifacts,
        }

    def _data_entry(self, engine: str) -> dict:
        cfg = pinner._engine_config(engine, ALLOWLIST_PATH)
        artifacts = []
        for asset_id in cfg["asset_ids"]:
            archive = f"{asset_id}-{cfg['version']}.tar.gz"
            artifacts.append(
                {
                    "id": asset_id,
                    "archive": archive,
                    "url": f"https://github.com/{cfg['repo']}/releases/download/"
                    f"voicepacks-v1/{archive}",
                    "sha256": "d" * 64,
                    "size": 200,
                }
            )
        artifacts.sort(key=lambda a: a["id"])
        return {
            "id": f"{engine}-voice-packs",
            "kind": "data",
            "repo": cfg["repo"],
            "ref": "voicepacks-v1",
            "watched": "releases",
            "track_latest": True,
            "release_tag_pattern": "^voicepacks-v[0-9]+$",
            "asset_watch": "pinned-only",
            "artifact_source": "upstream",
            "source_url": f"https://github.com/{cfg['repo']}/releases/tag/voicepacks-v1",
            "license": cfg["license"],
            "build_recipe_id": cfg["recipe"],
            "notes": f"Pinned {engine} external data release",
            "expected_artifacts": artifacts,
        }

    def test_lock_validates_with_legacy_and_external_entries(self) -> None:
        lock = load_lock()
        # Legacy in-repo entries remain present and pinned in the dual-accept window.
        legacy_ids = {
            "rhvoice-source",
            "rhvoice-data",
            "espeak-native-source",
            "espeak-data",
            "piper-models",
            "piper-streaming-source",
            "piper-streaming-models",
        }
        present = {e["id"] for e in lock["entries"]}
        for entry_id in legacy_ids:
            self.assertIn(entry_id, present)
        old_rhvoice_data = copy.deepcopy(entry_by_id(lock, "rhvoice-data"))
        old_espeak_data = copy.deepcopy(entry_by_id(lock, "espeak-data"))
        combined = copy.deepcopy(lock)
        synthetic_ids = {
            f"{engine}-{suffix}"
            for engine in ("rhvoice", "espeak", "piper", "piper-streaming")
            for suffix in ("engine", "voice-packs")
        }
        combined["entries"] = [
            e for e in combined["entries"] if e["id"] not in synthetic_ids
        ]
        for engine in ("rhvoice", "espeak", "piper", "piper-streaming"):
            combined["entries"].append(self._engine_entry(engine))
            combined["entries"].append(self._data_entry(engine))
        combined["entries"].sort(key=lambda e: e["id"])
        errors = pu.validate_lock(combined)
        self.assertEqual(errors, [])
        # Own old entries unchanged, new recipe IDs accepted.
        self.assertEqual(entry_by_id(combined, "rhvoice-data"), old_rhvoice_data)
        self.assertEqual(entry_by_id(combined, "espeak-data"), old_espeak_data)
        for engine in ("rhvoice", "espeak", "piper", "piper-streaming"):
            engine_entry = entry_by_id(combined, f"{engine}-engine")
            data_entry = entry_by_id(combined, f"{engine}-voice-packs")
            self.assertEqual(engine_entry["build_recipe_id"], f"{engine}-engine-release-v1")
            data_entry_recipe = {
                "rhvoice": "rhvoice-voice-pack-release-v1",
                "espeak": "espeak-voice-pack-release-v1",
                "piper": "piper-model-release-v1",
                "piper-streaming": "piper-streaming-voice-pack-release-v1",
            }[engine]
            self.assertEqual(data_entry["build_recipe_id"], data_entry_recipe)

    def test_legacy_and_external_contract_tables_are_dual_accepted(self) -> None:
        for engine in ("rhvoice", "espeak", "piper", "piper-streaming"):
            self.assertIn(engine, ec.ENGINE_CONTRACTS)
            self.assertIn(engine, resolver.ENGINE_CONTRACTS)
        # Legacy source/data recipes remain resolvable (frozen dual-accept window).
        for engine in ("rhvoice", "espeak", "piper-streaming"):
            self.assertIn(engine, resolver.NATIVE_ENGINES)
        for engine in ("rhvoice", "espeak"):
            self.assertIn(engine, resolver.DATA_ENGINES)
        # New external engine lock entries can be routed by the container script.
        script = (SCRIPTS_DIR / "build_native_bundles_container.sh").read_text(
            encoding="utf-8"
        )
        for engine in ("rhvoice", "piper", "piper-streaming"):
            self.assertIn(f"has_engine_release_entry {engine}", script)
        self.assertIn("has_engine_release_entry", script)
        self.assertRegex(script, r"espeak\|granit\|lumen")
        self.assertIn("build_external_engine_release", script)
        # New external data configs reject a missing allowlist instead of
        # silently inheriting legacy metadata defaults.
        with tempfile.TemporaryDirectory(
            prefix="dual-accept-allow-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            path = Path(tmp) / "allow.json"
            doc = json.loads(ALLOWLIST_PATH.read_text(encoding="utf-8"))
            del doc["engines"]["espeak"]
            path.write_text(json.dumps(doc), encoding="utf-8")
            with self.assertRaisesRegex(pinner.PinError, "unsupported engine"):
                pinner._engine_config("espeak", path)


if __name__ == "__main__":
    unittest.main(verbosity=2)
