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
            "rhvoice": ("rhvoice-voice-packs", "rhvoice-voice-pack-release-v1", "1.1.0"),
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
        rhvoice_allow = allowlist["rhvoice"]
        self.assertEqual(rhvoice_allow["tag"], "voicepacks-v3")
        self.assertEqual(rhvoice_allow["version"], "1.1.0")
        policy = rhvoice_allow["new_asset_policy"]
        self.assertEqual(policy["asset_version"], "1.0.0")
        self.assertEqual(policy["voice_list_constant"], "RHVOICE_RUSSIAN_VOICES")
        self.assertEqual(policy["license_map_constant"], "RHVOICE_VOICE_LICENSES")
        self.assertEqual(
            rhvoice_allow["asset_version_map_constant"],
            "RHVOICE_VOICE_ASSET_VERSIONS",
        )
        self.assertEqual(rhvoice_allow["asset_versions"]["rhvoice-voice-aleksandr-hq"], "1.1.0")
        self.assertEqual(rhvoice_allow["asset_versions"]["rhvoice-lang-ru"], "1.0.0")
        self.assertEqual(len(rhvoice_allow["asset_versions"]), 24)
        rhvoice_cfg = pinner._engine_config("rhvoice", ALLOWLIST_PATH)
        self.assertEqual(
            rhvoice_cfg["asset_version_map_constant"],
            "RHVOICE_VOICE_ASSET_VERSIONS",
        )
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
                "no-asset-changes:zarya-voice-packs",
                data_report(
                    lock,
                    entry={"assets_added": [], "assets_removed": [], "assets_changed": []},
                ),
                lock,
            )
        )
        cases.append(
            (
                "assets-changed:zarya-voice-packs",
                data_report(
                    lock,
                    entry={
                        "assets_added": [],
                        "assets_changed": ["zarya-voice-sonya-1.0.0.tar.gz"],
                    },
                ),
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


RHVOICE_OLD_VERSIONS = {
    "rhvoice-voice-aleksandr-hq": "1.1.0",
}


def rhvoice_old_archive(asset_id: str) -> str:
    version = RHVOICE_OLD_VERSIONS.get(asset_id, "1.0.0")
    return f"{asset_id}-{version}.tar.gz"


def rhvoice_report(
    entry: dict,
    *,
    locked_ref: str = "voicepacks-v3",
    observed_ref: str = "voicepacks-v4",
    removed: list[str],
    mutated: list[str],
    added: list[str] | None = None,
) -> dict:
    return {
        "schema_version": 1,
        "changed": True,
        "errors": 0,
        "error_entries": [],
        "pending_pin": {"total": 0, "entries": []},
        "entries": [
            {
                "id": "rhvoice-voice-packs",
                "kind": "data",
                "status": "ok",
                "locked_ref": locked_ref,
                "observed_ref": observed_ref,
                "observed_commit": "a" * 40,
                "changed": True,
                "assets_added": list(added or []),
                "assets_removed": removed,
                "assets_changed": mutated,
            }
        ],
    }


def write_rhvoice_snapshot(
    release: Path,
    asset_ids: list[str],
    *,
    tag: str,
    changed: dict[str, str],
    old_payloads: dict[str, bytes] | None = None,
    new_assets: dict[str, dict[str, str]] | None = None,
) -> tuple[dict[str, tuple[str, str, int]], dict[str, bytes]]:
    release.mkdir(parents=True, exist_ok=True)
    payloads = dict(old_payloads or {})
    meta: dict[str, tuple[str, str, int]] = {}
    assets = []
    max_version = (0, 0, 0)
    for asset_id in asset_ids:
        version = changed.get(asset_id, RHVOICE_OLD_VERSIONS.get(asset_id, "1.0.0"))
        data = payloads.get(asset_id)
        if data is None:
            data = f"payload-{asset_id}-{version}\n".encode("ascii")
        if asset_id in changed:
            data = f"changed-{asset_id}-{version}\n".encode("ascii")
        payloads[asset_id] = data
        archive = f"{asset_id}-{version}.tar.gz"
        (release / archive).write_bytes(data)
        sha = sha256_bytes(data)
        (release / (archive + ".sha256")).write_text(
            f"{sha}  {archive}\n", encoding="ascii"
        )
        meta[asset_id] = (archive, sha, len(data))
        manifest_asset = {
            "id": asset_id,
            "asset_id": asset_id,
            "asset_version": version,
            "archive": archive,
            "sha256": sha,
            "size": len(data),
        }
        if new_assets and asset_id in new_assets:
            info = new_assets[asset_id]
            slug = info["slug"]
            manifest_asset.update(
                {
                    "kind": "voice",
                    "install_path": f"voices/{slug}",
                    "language": "ru",
                    "requires": ["rhvoice-lang-ru"],
                    "voice": info["voice"],
                    "license": info["license"],
                    "license_class": info["license_class"],
                    "license_url": info["license_url"],
                }
            )
        assets.append(manifest_asset)
        parts = tuple(int(p) for p in version.split("."))
        max_version = max(max_version, parts)
    manifest = {
        "engine": "rhvoice",
        "tag": tag,
        "asset_version": ".".join(str(p) for p in max_version),
        "assets": assets,
    }
    (release / "voicepacks-manifest.json").write_text(
        json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    return meta, payloads


class SnapshotRolloverTest(unittest.TestCase):
    def test_current_lock_snapshot_report_is_eligible(self) -> None:
        lock = load_lock()
        entry = entry_by_id(lock, "rhvoice-voice-packs")
        archives = [art["archive"] for art in entry["expected_artifacts"]]
        old_ahq = "rhvoice-voice-aleksandr-hq-1.1.0.tar.gz"
        self.assertIn(old_ahq, archives)
        report = rhvoice_report(
            entry,
            removed=[old_ahq],
            mutated=[name for name in archives if name != old_ahq],
        )
        plan = bump.analyze(report=report, lock=lock, repo=REPO_ROOT)
        self.assertTrue(plan["eligible"], plan["reasons"])
        self.assertEqual(len(plan["bumps"]), 1)
        item = plan["bumps"][0]
        self.assertEqual(item["engine"], "rhvoice")
        self.assertEqual(item["old_ref"], "voicepacks-v3")
        self.assertEqual(item["new_ref"], "voicepacks-v4")
        self.assertTrue(item["infer_asset_version"])
        self.assertEqual(item["asset_version"], "1.2.0")

        # A pure snapshot rollover with URL mutations and hidden new voice
        # assets (no removed/replaced archives) is eligible; the pinner
        # verifies additions against new_asset_policy.
        url_only = rhvoice_report(entry, removed=[], mutated=archives)
        plan = bump.analyze(report=url_only, lock=lock, repo=REPO_ROOT)
        self.assertTrue(plan["eligible"], plan["reasons"])
        item = plan["bumps"][0]
        self.assertEqual(item["old_ref"], "voicepacks-v3")
        self.assertEqual(item["new_ref"], "voicepacks-v4")
        self.assertTrue(item["infer_asset_version"])
        self.assertEqual(item["asset_version"], "1.1.0")

    def test_snapshot_rollover_apply_updates_urls_mixed_versions_and_metadata(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="rhvoice-rollover-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            repo = prepare_repo(root)
            lock_path = repo / "plugins" / "upstreams.lock.json"
            allowlist_path = repo / "configs" / "data-auto-bump-allowlist.json"
            metadata_path = repo / "scripts" / "plugin_catalog_metadata.py"
            cfg = pinner._engine_config("rhvoice", allowlist_path)
            asset_ids = list(cfg["asset_ids"])
            lock = json.loads(lock_path.read_text(encoding="utf-8"))
            entry = entry_by_id(lock, "rhvoice-voice-packs")
            old_release = root / "old-release"
            old_meta, old_payloads = write_rhvoice_snapshot(
                old_release, asset_ids, tag="voicepacks-v3", changed={}
            )
            by_id = {art["id"]: art for art in entry["expected_artifacts"]}
            self.assertEqual(sorted(by_id), asset_ids)
            for asset_id in asset_ids:
                archive, sha, size = old_meta[asset_id]
                by_id[asset_id].update(
                    {
                        "archive": archive,
                        "sha256": sha,
                        "size": size,
                        "url": "https://github.com/Ravino/voicego-engine-rhvoice/"
                        f"releases/download/voicepacks-v3/{archive}",
                    }
                )
            entry["ref"] = "voicepacks-v3"
            entry["source_url"] = (
                "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v3"
            )
            lock_path.write_text(
                json.dumps(lock, indent=2, sort_keys=True) + "\n", encoding="utf-8"
            )
            removed = ["rhvoice-voice-aleksandr-hq-1.1.0.tar.gz"]
            mutated = sorted(
                rhvoice_old_archive(asset_id)
                for asset_id in asset_ids
                if asset_id != "rhvoice-voice-aleksandr-hq"
            )
            report = rhvoice_report(entry, removed=removed, mutated=mutated)
            plan = bump.analyze(report=report, lock=lock, repo=repo)
            self.assertTrue(plan["eligible"], plan["reasons"])
            item = plan["bumps"][0]

            new_release = root / "new-release"
            write_rhvoice_snapshot(
                new_release,
                asset_ids,
                tag="voicepacks-v4",
                changed={"rhvoice-voice-aleksandr-hq": "1.2.0"},
                old_payloads=old_payloads,
            )
            before_meta = metadata_path.read_text(encoding="utf-8")
            before_lock = lock_path.read_text(encoding="utf-8")
            before_allow = allowlist_path.read_text(encoding="utf-8")
            dry = bump.apply_bump(
                bump=item, repo=repo, dry_run=True, release_dir=new_release
            )
            self.assertNotIn("--version", dry["pin_command"])
            self.assertEqual(metadata_path.read_text(encoding="utf-8"), before_meta)
            self.assertEqual(lock_path.read_text(encoding="utf-8"), before_lock)
            self.assertEqual(allowlist_path.read_text(encoding="utf-8"), before_allow)

            summary = bump.apply_bump(
                bump=item, repo=repo, dry_run=False, release_dir=new_release
            )
            self.assertEqual(summary["asset_version"], "1.2.0")
            updated = json.loads(lock_path.read_text(encoding="utf-8"))
            self.assertEqual(pu.validate_lock(updated), [])
            new_entry = entry_by_id(updated, "rhvoice-voice-packs")
            self.assertEqual(new_entry["ref"], "voicepacks-v4")
            self.assertEqual(
                new_entry["source_url"],
                "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v4",
            )
            new_by_id = {art["id"]: art for art in new_entry["expected_artifacts"]}
            for asset_id in asset_ids:
                art = new_by_id[asset_id]
                self.assertTrue(
                    art["url"].startswith(
                        "https://github.com/Ravino/voicego-engine-rhvoice/"
                        "releases/download/voicepacks-v4/"
                    )
                )
                if asset_id == "rhvoice-voice-aleksandr-hq":
                    self.assertEqual(art["archive"], "rhvoice-voice-aleksandr-hq-1.2.0.tar.gz")
                    self.assertEqual(
                        art["sha256"],
                        sha256_bytes(
                            (new_release / "rhvoice-voice-aleksandr-hq-1.2.0.tar.gz").read_bytes()
                        ),
                    )
                else:
                    self.assertEqual(art["archive"], rhvoice_old_archive(asset_id))
                    self.assertEqual(art["sha256"], old_meta[asset_id][1])
                    self.assertEqual(art["size"], old_meta[asset_id][2])
            meta_text = metadata_path.read_text(encoding="utf-8")
            self.assertIn('RHVOICE_VOICE_SOURCE_REVISION = "voicepacks-v4"', meta_text)
            self.assertIn(
                'RHVOICE_VOICE_SOURCE_URL = "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v4"',
                meta_text,
            )
            self.assertIn('RHVOICE_VOICE_ASSET_VERSION = "1.2.0"', meta_text)
            self.assertIn('"rhvoice-voice-aleksandr-hq": "1.2.0"', meta_text)
            self.assertIn('"rhvoice-lang-ru": "1.0.0"', meta_text)
            compile(meta_text, str(metadata_path), "exec")
            allow = json.loads(allowlist_path.read_text(encoding="utf-8"))
            self.assertEqual(allow["engines"]["rhvoice"]["tag"], "voicepacks-v4")
            self.assertEqual(allow["engines"]["rhvoice"]["version"], "1.2.0")
            self.assertEqual(
                allow["engines"]["rhvoice"]["asset_versions"]["rhvoice-voice-aleksandr-hq"],
                "1.2.0",
            )
            self.assertEqual(
                allow["engines"]["rhvoice"]["asset_versions"]["rhvoice-lang-ru"],
                "1.0.0",
            )
            self.assertEqual(allow["engines"]["rhvoice"]["asset_versions"]["rhvoice-voice-yuriy"], "1.0.0")

    def test_snapshot_rollover_planner_and_pinner_fail_closed(self) -> None:
        lock = load_lock()
        entry = entry_by_id(lock, "rhvoice-voice-packs")
        archives = [art["archive"] for art in entry["expected_artifacts"]]
        old_ahq = "rhvoice-voice-aleksandr-hq-1.1.0.tar.gz"
        other = [name for name in archives if name != old_ahq]
        base = rhvoice_report(entry, removed=[old_ahq], mutated=other)
        cases: list[tuple[str, dict, dict]] = []
        cases.append(
            (
                "incomplete-asset-diff:rhvoice-voice-packs",
                rhvoice_report(entry, removed=[old_ahq], mutated=other[:-1]),
                lock,
            )
        )
        cases.append(
            (
                "assets-changed:rhvoice-voice-packs",
                rhvoice_report(entry, removed=[old_ahq], mutated=other + [old_ahq]),
                lock,
            )
        )
        cases.append(
            (
                "assets-changed:rhvoice-voice-packs",
                rhvoice_report(entry, removed=[old_ahq], mutated=other + ["unknown-1.0.0.tar.gz"]),
                lock,
            )
        )
        bad_url_lock = copy.deepcopy(lock)
        bad_entry = entry_by_id(bad_url_lock, "rhvoice-voice-packs")
        for art in bad_entry["expected_artifacts"]:
            if art["id"] == "rhvoice-voice-irina":
                art["url"] = "https://example.invalid/irina.tar.gz"
        cases.append(
            (
                "unexpected-asset-url:rhvoice-voice-packs:rhvoice-voice-irina-1.0.0.tar.gz",
                base,
                bad_url_lock,
            )
        )
        for expected, report, lock_doc in cases:
            plan = bump.analyze(report=report, lock=lock_doc, repo=REPO_ROOT)
            self.assertFalse(plan["eligible"], expected)
            self.assertTrue(
                any(expected in reason for reason in plan["reasons"]),
                f"{expected} not in {plan['reasons']}",
            )
        # Pinning rejects same-name archive content mutation and non-monotonic
        # asset version replacements.
        with tempfile.TemporaryDirectory(
            prefix="rhvoice-pinner-fail-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            repo = prepare_repo(root)
            lock_path = repo / "plugins" / "upstreams.lock.json"
            allowlist_path = repo / "configs" / "data-auto-bump-allowlist.json"
            cfg = pinner._engine_config("rhvoice", allowlist_path)
            asset_ids = list(cfg["asset_ids"])
            lock_doc = json.loads(lock_path.read_text(encoding="utf-8"))
            entry_doc = entry_by_id(lock_doc, "rhvoice-voice-packs")
            old_release = root / "old-release"
            old_meta, old_payloads = write_rhvoice_snapshot(
                old_release, asset_ids, tag="voicepacks-v3", changed={}
            )
            by_id = {art["id"]: art for art in entry_doc["expected_artifacts"]}
            for asset_id in asset_ids:
                archive, sha, size = old_meta[asset_id]
                by_id[asset_id].update(
                    {
                        "archive": archive,
                        "sha256": sha,
                        "size": size,
                        "url": "https://github.com/Ravino/voicego-engine-rhvoice/"
                        f"releases/download/voicepacks-v3/{archive}",
                    }
                )
            lock_path.write_text(
                json.dumps(lock_doc, indent=2, sort_keys=True) + "\n", encoding="utf-8"
            )
            tampered = root / "tampered"
            mutated_payloads = dict(old_payloads)
            mutated_payloads["rhvoice-voice-anna"] = b"tampered-anna\n"
            write_rhvoice_snapshot(
                tampered,
                asset_ids,
                tag="voicepacks-v4",
                changed={"rhvoice-voice-aleksandr-hq": "1.2.0"},
                old_payloads=mutated_payloads,
            )
            proc = subprocess.run(
                [
                    sys.executable,
                    "-B",
                    str(repo / "scripts" / "pin_voicepack_release.py"),
                    "--engine",
                    "rhvoice",
                    "--tag",
                    "voicepacks-v4",
                    "--lock",
                    str(lock_path),
                    "--allowlist",
                    str(allowlist_path),
                    "--release-dir",
                    str(tampered),
                    "--allow-release-change",
                    "--write-lock",
                ],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("immutable archive", proc.stderr)

            regressed = root / "regressed"
            write_rhvoice_snapshot(
                regressed,
                asset_ids,
                tag="voicepacks-v4",
                changed={"rhvoice-voice-aleksandr-hq": "1.0.5"},
                old_payloads=old_payloads,
            )
            # Manifest declares a lower version for the replaced archive; the
            # pinner must reject the non-monotonic replacement.
            manifest_path = regressed / "voicepacks-manifest.json"
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            # Rename generated 1.0.5 archive only if needed; synthetic writer
            # already used the requested version. Ensure max version remains
            # valid semver for manifest selection.
            manifest["asset_version"] = "1.0.5"
            manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
            proc = subprocess.run(
                [
                    sys.executable,
                    "-B",
                    str(repo / "scripts" / "pin_voicepack_release.py"),
                    "--engine",
                    "rhvoice",
                    "--tag",
                    "voicepacks-v4",
                    "--lock",
                    str(lock_path),
                    "--allowlist",
                    str(allowlist_path),
                    "--release-dir",
                    str(regressed),
                    "--allow-release-change",
                    "--write-lock",
                ],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("newer asset version", proc.stderr)


class NewVoiceSnapshotTest(unittest.TestCase):
    NEW_ID = "rhvoice-voice-test-rus"
    NEW_META = {
        "slug": "test-rus",
        "voice": "Test-Rus",
        "license": "CC-BY-SA-4.0",
        "license_class": "free",
        "license_url": "https://creativecommons.org/licenses/by-sa/4.0/",
    }

    def _prepare_v3_repo(self, root: Path) -> tuple[Path, Path, Path, Path, dict, dict, dict]:
        repo = prepare_repo(root)
        lock_path = repo / "plugins" / "upstreams.lock.json"
        allowlist_path = repo / "configs" / "data-auto-bump-allowlist.json"
        metadata_path = repo / "scripts" / "plugin_catalog_metadata.py"
        cfg = pinner._engine_config("rhvoice", allowlist_path)
        asset_ids = list(cfg["asset_ids"])
        lock = json.loads(lock_path.read_text(encoding="utf-8"))
        entry = entry_by_id(lock, "rhvoice-voice-packs")
        old_release = root / "old-release"
        old_meta, old_payloads = write_rhvoice_snapshot(
            old_release, asset_ids, tag="voicepacks-v3", changed={}
        )
        by_id = {art["id"]: art for art in entry["expected_artifacts"]}
        for asset_id in asset_ids:
            archive, sha, size = old_meta[asset_id]
            by_id[asset_id].update(
                {
                    "archive": archive,
                    "sha256": sha,
                    "size": size,
                    "url": "https://github.com/Ravino/voicego-engine-rhvoice/"
                    f"releases/download/voicepacks-v3/{archive}",
                }
            )
        entry["ref"] = "voicepacks-v3"
        entry["source_url"] = (
            "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v3"
        )
        lock_path.write_text(
            json.dumps(lock, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        return repo, lock_path, allowlist_path, metadata_path, entry, old_meta, old_payloads

    def test_v4_new_voice_url_mutation_and_mixed_versions_apply(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="rhvoice-v4-new-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            (
                repo,
                lock_path,
                allowlist_path,
                metadata_path,
                old_entry,
                old_meta,
                old_payloads,
            ) = self._prepare_v3_repo(root)
            asset_ids = sorted(old_meta)
            removed = [old_meta["rhvoice-voice-aleksandr-hq"][0]]
            mutated = sorted(
                old_meta[asset_id][0]
                for asset_id in asset_ids
                if asset_id != "rhvoice-voice-aleksandr-hq"
            )
            report = rhvoice_report(old_entry, removed=removed, mutated=mutated)
            lock = json.loads(lock_path.read_text(encoding="utf-8"))
            plan = bump.analyze(report=report, lock=lock, repo=repo)
            self.assertTrue(plan["eligible"], plan["reasons"])
            item = plan["bumps"][0]
            self.assertEqual(item["new_ref"], "voicepacks-v4")
            self.assertTrue(item["infer_asset_version"])
            self.assertEqual(item["metadata_constants"]["asset_version"], "RHVOICE_VOICE_ASSET_VERSION")

            new_release = root / "new-release"
            write_rhvoice_snapshot(
                new_release,
                asset_ids + [self.NEW_ID],
                tag="voicepacks-v4",
                changed={"rhvoice-voice-aleksandr-hq": "1.2.0"},
                old_payloads=old_payloads,
                new_assets={self.NEW_ID: dict(self.NEW_META)},
            )
            dry = bump.apply_bump(
                bump=item, repo=repo, dry_run=True, release_dir=new_release
            )
            self.assertNotIn("--version", dry["pin_command"])
            summary = bump.apply_bump(
                bump=item, repo=repo, dry_run=False, release_dir=new_release
            )
            self.assertEqual(summary["asset_version"], "1.2.0")
            self.assertEqual(summary["new_asset_ids"], [self.NEW_ID])
            updated = json.loads(lock_path.read_text(encoding="utf-8"))
            self.assertEqual(pu.validate_lock(updated), [])
            new_entry = entry_by_id(updated, "rhvoice-voice-packs")
            self.assertEqual(new_entry["ref"], "voicepacks-v4")
            artifacts = {art["id"]: art for art in new_entry["expected_artifacts"]}
            self.assertEqual(len(artifacts), 25)
            new_art = artifacts[self.NEW_ID]
            self.assertEqual(new_art["archive"], f"{self.NEW_ID}-1.0.0.tar.gz")
            self.assertEqual(
                new_art["url"],
                "https://github.com/Ravino/voicego-engine-rhvoice/releases/download/"
                f"voicepacks-v4/{self.NEW_ID}-1.0.0.tar.gz",
            )
            self.assertEqual(
                new_art["sha256"],
                sha256_bytes((new_release / new_art["archive"]).read_bytes()),
            )
            self.assertEqual(
                artifacts["rhvoice-voice-aleksandr-hq"]["archive"],
                "rhvoice-voice-aleksandr-hq-1.2.0.tar.gz",
            )
            self.assertTrue(
                artifacts["rhvoice-voice-irina"]["url"].endswith(
                    "/voicepacks-v4/rhvoice-voice-irina-1.0.0.tar.gz"
                )
            )
            meta_text = metadata_path.read_text(encoding="utf-8")
            compile(meta_text, str(metadata_path), "exec")
            self.assertIn('RHVOICE_VOICE_SOURCE_REVISION = "voicepacks-v4"', meta_text)
            self.assertIn('RHVOICE_VOICE_ASSET_VERSION = "1.2.0"', meta_text)
            self.assertIn(f'"{self.NEW_ID}": "1.0.0"', meta_text)
            self.assertIn('("test-rus", "Test-Rus")', meta_text)
            self.assertIn('"test-rus": {', meta_text)
            self.assertIn('"license": "CC-BY-SA-4.0"', meta_text)
            allow = json.loads(allowlist_path.read_text(encoding="utf-8"))
            rh = allow["engines"]["rhvoice"]
            self.assertEqual(rh["tag"], "voicepacks-v4")
            self.assertEqual(rh["version"], "1.2.0")
            self.assertIn(self.NEW_ID, rh["asset_ids"])
            self.assertEqual(rh["asset_ids"], sorted(rh["asset_ids"]))
            self.assertEqual(rh["asset_versions"][self.NEW_ID], "1.0.0")
            self.assertEqual(rh["asset_versions"]["rhvoice-voice-aleksandr-hq"], "1.2.0")
            self.assertEqual(len(rh["asset_ids"]), 25)

    def test_v4_explicit_added_and_mutated_report_is_eligible(self) -> None:
        lock = load_lock()
        entry = entry_by_id(lock, "rhvoice-voice-packs")
        archives = sorted(art["archive"] for art in entry["expected_artifacts"])
        old_ahq = "rhvoice-voice-aleksandr-hq-1.1.0.tar.gz"
        self.assertIn(old_ahq, archives)
        report = rhvoice_report(
            entry,
            added=[
                "rhvoice-voice-aleksandr-hq-1.2.0.tar.gz",
                f"{self.NEW_ID}-1.0.0.tar.gz",
            ],
            removed=[old_ahq],
            mutated=[name for name in archives if name != old_ahq],
        )
        plan = bump.analyze(report=report, lock=lock, repo=REPO_ROOT)
        self.assertTrue(plan["eligible"], plan["reasons"])
        item = plan["bumps"][0]
        self.assertFalse(item["infer_asset_version"])
        self.assertEqual(item["asset_version"], "1.2.0")
        summary = bump.apply_bump(
            bump=item,
            repo=REPO_ROOT,
            dry_run=True,
            allowlist_path=ALLOWLIST_PATH,
        )
        self.assertIn("--version", summary["pin_command"])
        self.assertIn("1.2.0", summary["pin_command"])

        bad = copy.deepcopy(report)
        bad["entries"][0]["assets_added"] = [
            "rhvoice-voice--bad-1.0.0.tar.gz"
        ]
        result = bump.analyze(report=bad, lock=lock, repo=REPO_ROOT)
        self.assertFalse(result["eligible"])
        self.assertTrue(
            any("new-asset-not-allowlisted" in r for r in result["reasons"]),
            result["reasons"],
        )
        bad_version = copy.deepcopy(report)
        bad_version["entries"][0]["assets_added"] = [
            f"{self.NEW_ID}-1.1.0.tar.gz"
        ]
        result = bump.analyze(report=bad_version, lock=lock, repo=REPO_ROOT)
        self.assertFalse(result["eligible"])
        self.assertTrue(
            any("new-asset-initial-version" in r for r in result["reasons"]),
            result["reasons"],
        )

    def test_pinner_fail_closed_for_malformed_new_asset_and_fresh_policy(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="rhvoice-v4-fail-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            cfg = pinner._engine_config("rhvoice", ALLOWLIST_PATH)
            asset_ids = list(cfg["asset_ids"])

            def release(name: str, version: str, meta: dict[str, str]):
                path = root / name
                write_rhvoice_snapshot(
                    path,
                    asset_ids + [self.NEW_ID],
                    tag="voicepacks-v4",
                    changed={"rhvoice-voice-aleksandr-hq": version},
                    new_assets={self.NEW_ID: meta},
                )
                return path

            # New asset must start at the allowlisted initial version.
            bad_version = release("bad-version", "1.2.0", dict(self.NEW_META))
            component = bad_version / "voicepacks-manifest.json"
            manifest = json.loads(component.read_text(encoding="utf-8"))
            for asset in manifest["assets"]:
                if asset["asset_id"] == self.NEW_ID:
                    asset["asset_version"] = "1.1.0"
                    asset["archive"] = f"{self.NEW_ID}-1.1.0.tar.gz"
            component.write_text(json.dumps(manifest), encoding="utf-8")
            old_archive = bad_version / f"{self.NEW_ID}-1.0.0.tar.gz"
            new_archive = bad_version / f"{self.NEW_ID}-1.1.0.tar.gz"
            old_archive.rename(new_archive)
            old_sidecar = bad_version / (old_archive.name + ".sha256")
            if old_sidecar.exists():
                old_sidecar.unlink()
            (bad_version / (new_archive.name + ".sha256")).write_text(
                f"{sha256_bytes(new_archive.read_bytes())}  {new_archive.name}\n",
                encoding="ascii",
            )
            with self.assertRaisesRegex(pinner.PinError, "allowlisted initial version"):
                pinner.build_entry(
                    "rhvoice",
                    bad_version,
                    "voicepacks-v4",
                    "1.2.0",
                    allowlist_path=ALLOWLIST_PATH,
                    expected_asset_ids=asset_ids,
                )

            bad_license = release(
                "bad-license",
                "1.2.0",
                {**self.NEW_META, "license_class": "proprietary"},
            )
            with self.assertRaisesRegex(pinner.PinError, "license_class"):
                pinner.build_entry(
                    "rhvoice",
                    bad_license,
                    "voicepacks-v4",
                    "1.2.0",
                    allowlist_path=ALLOWLIST_PATH,
                    expected_asset_ids=asset_ids,
                )

            bad_profile = release(
                "bad-profile",
                "1.2.0",
                {**self.NEW_META, "voice": "bad\nprofile"},
            )
            with self.assertRaisesRegex(pinner.PinError, "voice profile"):
                pinner.build_entry(
                    "rhvoice",
                    bad_profile,
                    "voicepacks-v4",
                    "1.2.0",
                    allowlist_path=ALLOWLIST_PATH,
                    expected_asset_ids=asset_ids,
                )

            bad_id_path = root / "bad-id"
            bad_asset_id = "rhvoice-voice--bad"
            write_rhvoice_snapshot(
                bad_id_path,
                asset_ids + [bad_asset_id],
                tag="voicepacks-v4",
                changed={},
                new_assets={
                    bad_asset_id: {**self.NEW_META, "slug": "-bad", "voice": "Bad"}
                },
            )
            with self.assertRaisesRegex(pinner.PinError, "not allowlisted by new_asset_policy"):
                pinner.build_entry(
                    "rhvoice",
                    bad_id_path,
                    "voicepacks-v4",
                    "1.1.0",
                    allowlist_path=ALLOWLIST_PATH,
                    expected_asset_ids=asset_ids,
                )

            # A removed pinned asset ID fails closed.
            missing = root / "missing"
            write_rhvoice_snapshot(
                missing,
                [aid for aid in asset_ids if aid != "rhvoice-voice-anna"],
                tag="voicepacks-v4",
                changed={},
            )
            with self.assertRaisesRegex(pinner.PinError, "missing allowlisted"):
                pinner.build_entry(
                    "rhvoice",
                    missing,
                    "voicepacks-v4",
                    "1.1.0",
                    allowlist_path=ALLOWLIST_PATH,
                    expected_asset_ids=asset_ids,
                )


class ExternalEntriesTest(unittest.TestCase):
    def test_lock_validates_without_legacy_entries(self) -> None:
        lock = load_lock()
        self.assertEqual(pu.validate_lock(lock), [])
        present = {e["id"] for e in lock["entries"]}
        legacy_ids = {
            "rhvoice-source",
            "rhvoice-data",
            "espeak-native-source",
            "espeak-data",
            "piper-models",
            "piper-streaming-source",
            "piper-streaming-models",
        }
        self.assertEqual(present & legacy_ids, set())
        expected_recipes = {
            "rhvoice-engine": "rhvoice-engine-release-v1",
            "rhvoice-voice-packs": "rhvoice-voice-pack-release-v1",
            "espeak-engine": "espeak-engine-release-v1",
            "espeak-voice-packs": "espeak-voice-pack-release-v1",
            "piper-engine": "piper-engine-release-v1",
            "piper-voice-packs": "piper-model-release-v1",
            "piper-streaming-engine": "piper-streaming-engine-release-v1",
            "piper-streaming-voice-packs": "piper-streaming-voice-pack-release-v1",
        }
        for entry_id, recipe in expected_recipes.items():
            entry = entry_by_id(lock, entry_id)
            self.assertEqual(entry["build_recipe_id"], recipe, entry_id)
            artifacts = entry["expected_artifacts"]
            self.assertTrue(artifacts, entry_id)
            for artifact in artifacts:
                self.assertNotIn("needs_pin", artifact, entry_id)
                self.assertEqual(len(str(artifact.get("sha256", ""))), 64, entry_id)
        self.assertEqual(entry_by_id(lock, "espeak-ng-data")["kind"], "data")

    def test_external_contracts_and_legacy_cleanup_tables(self) -> None:
        for engine in ("rhvoice", "espeak", "piper", "piper-streaming"):
            self.assertIn(engine, ec.ENGINE_CONTRACTS)
            self.assertIn(engine, resolver.ENGINE_CONTRACTS)
            self.assertNotIn(engine, resolver.NATIVE_ENGINES)
            self.assertNotIn(engine, resolver.DATA_ENGINES)
        self.assertEqual(set(resolver.NATIVE_ENGINES), {"espeak-ng"})
        self.assertEqual(set(resolver.DATA_ENGINES), {"espeak-ng", "newfon"})
        script = (SCRIPTS_DIR / "build_native_bundles_container.sh").read_text(
            encoding="utf-8"
        )
        self.assertNotIn("has_engine_release_entry", script)
        self.assertRegex(
            script,
            r"espeak\|rhvoice\|piper\|piper-streaming\|granit\|lumen",
        )
        self.assertIn("build_external_engine_release", script)
        for rel in (
            "scripts/build_espeak_data_asset.py",
            "scripts/build_espeak_native.sh",
            "scripts/build_espeak_plugin_bundle.py",
            "scripts/build_rhvoice_data_assets.py",
            "scripts/build_rhvoice_native.sh",
            "scripts/build_piper_streaming_native.sh",
            "scripts/piper_streaming_models.py",
            "cmd/voicego-engine-espeak/build_bundle_legacy.py",
            "cmd/voicego-engine-rhvoice/build_bundle_legacy.py",
            "cmd/voicego-engine-piper/build_bundle_legacy.py",
            "cmd/voicego-engine-piper-streaming/build_bundle_legacy.py",
        ):
            self.assertFalse((REPO_ROOT / rel).exists(), rel)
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
