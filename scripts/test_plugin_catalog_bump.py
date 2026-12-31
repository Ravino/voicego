#!/usr/bin/env python3
"""Offline tests for deterministic watch auto-bump planning."""
from __future__ import annotations

import copy
import importlib.util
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

import plugin_catalog_bump as bump  # noqa: E402


def load_lock() -> dict:
    return json.loads(
        (REPO_ROOT / "plugins" / "upstreams.lock.json").read_text(encoding="utf-8")
    )


def zarya_entry(lock: dict) -> dict:
    for entry in lock["entries"]:
        if entry.get("id") == "zarya-engine":
            return entry
    raise AssertionError("missing zarya-engine lock entry")


def make_report(lock: dict) -> dict:
    entry = zarya_entry(lock)
    old_ref = entry["ref"]
    old_names = [item["archive"] for item in entry["expected_artifacts"]]
    return {
        "schema_version": 1,
        "changed": True,
        "errors": 0,
        "error_entries": [],
        "pending_pin": {"total": 0, "entries": []},
        "entries": [
            {
                "id": "zarya-engine",
                "kind": "engine",
                "status": "ok",
                "locked_ref": old_ref,
                "observed_ref": "v0.3.0",
                "observed_commit": "a" * 40,
                "changed": True,
                "assets_added": [
                    "zarya-tts-0.3.0-linux-amd64.tar.gz",
                    "zarya-tts-0.3.0-linux-arm64.tar.gz",
                ],
                "assets_removed": old_names,
                "assets_changed": [],
                "needs_pin_artifacts": [],
                "needs_pin_inputs": [],
            }
        ],
    }


def report_for_lock(lock: dict, new_ref: str, commit: str) -> dict:
    entry = zarya_entry(lock)
    old_ref = entry["ref"]
    old_version = old_ref.lstrip("v")
    new_version = new_ref.lstrip("v")
    old_names = [item["archive"] for item in entry["expected_artifacts"]]
    added = [
        name.replace(f"-{old_version}-", f"-{new_version}-")
        for name in old_names
    ]
    return {
        "schema_version": 1,
        "changed": True,
        "errors": 0,
        "error_entries": [],
        "pending_pin": {"total": 0, "entries": []},
        "entries": [
            {
                "id": "zarya-engine",
                "kind": "engine",
                "status": "ok",
                "locked_ref": old_ref,
                "observed_ref": new_ref,
                "observed_commit": commit,
                "changed": True,
                "assets_added": added,
                "assets_removed": old_names,
                "assets_changed": [],
                "needs_pin_artifacts": [],
                "needs_pin_inputs": [],
            }
        ],
    }


FAKE_PIN_SCRIPT = """#!/usr/bin/env python3
import argparse
import json
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--engine", required=True)
parser.add_argument("--ref", required=True)
parser.add_argument("--lock", required=True)
parser.add_argument("--revisions", required=True)
parser.add_argument("--work-dir", required=True)
parser.add_argument("--commit", default="")
parser.add_argument("--write-lock", action="store_true")
parser.add_argument("--write-revisions", action="store_true")
args = parser.parse_args()
path = Path(args.lock)
lock = json.loads(path.read_text(encoding="utf-8"))
entry_id = f"{args.engine}-engine"
for entry in lock["entries"]:
    if entry.get("id") != entry_id:
        continue
    old_ref = entry["ref"]
    old_version = old_ref.lstrip("v")
    new_version = args.ref.lstrip("v")
    entry["ref"] = args.ref
    entry["commit"] = args.commit
    entry["engine"]["version"] = new_version
    entry["source_url"] = (
        f"https://github.com/{entry['repo']}/releases/tag/{args.ref}"
    )
    for artifact in entry["expected_artifacts"]:
        name = artifact["archive"].replace(
            f"-{old_version}-", f"-{new_version}-"
        )
        artifact["archive"] = name
        artifact["url"] = (
            f"https://github.com/{entry['repo']}/releases/download/"
            f"{args.ref}/{name}"
        )
    if args.ref == "v0.4.0":
        entry["engine"]["header_sha256"] = "0" * 64
    path.write_text(
        json.dumps(lock, indent=2, sort_keys=True) + "\\n", encoding="utf-8"
    )
    break
else:
    raise SystemExit(f"lock entry not found: {entry_id}")
if args.write_revisions:
    Path(args.revisions).write_text(
        json.dumps({"schema_version": 1, "revisions": {}}) + "\\n",
        encoding="utf-8",
    )
"""


class BumpPlanTest(unittest.TestCase):
    def test_eligible_engine_plan_and_dry_run(self) -> None:
        lock = load_lock()
        plan = bump.analyze(
            report=make_report(lock), lock=lock, repo=REPO_ROOT
        )
        self.assertTrue(plan["eligible"], plan["reasons"])
        self.assertEqual(len(plan["bumps"]), 1)
        item = plan["bumps"][0]
        self.assertEqual(item["engine"], "zarya")
        self.assertEqual(item["old_ref"], zarya_entry(lock)["ref"])
        self.assertEqual(item["new_ref"], "v0.3.0")
        self.assertEqual(item["new_plugin_version"], bump.bump_patch(item["old_plugin_version"]))
        self.assertEqual(item["branch"], "auto-bump/zarya-0.3.0")
        with tempfile.TemporaryDirectory(
            prefix="voicego-bump-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            plan_file = root / "plan.json"
            plan_file.write_text(json.dumps(plan), encoding="utf-8")
            proc = subprocess.run(
                [
                    sys.executable,
                    "-B",
                    str(SCRIPTS_DIR / "plugin_catalog_bump.py"),
                    "apply",
                    "--plan",
                    str(plan_file),
                    "--repo",
                    str(REPO_ROOT),
                    "--engine",
                    "zarya",
                    "--dry-run",
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            summary = json.loads(proc.stdout)
            self.assertTrue(summary["dry_run"])
            self.assertTrue(any("pin_engine_release.py" in part for part in summary["pin_command"]))
            self.assertIn("--write-lock", summary["pin_command"])
            self.assertIn("--write-revisions", summary["pin_command"])
            self.assertIn("--ref", summary["pin_command"])
            self.assertIn("v0.3.0", summary["pin_command"])

    def _prepare_bump_repo(self, root: Path) -> tuple[Path, Path]:
        repo = root / "repo"
        (repo / "scripts").mkdir(parents=True)
        (repo / "plugins").mkdir()
        (repo / "cmd" / "voicego-engine-zarya").mkdir(parents=True)
        metadata_path = repo / "scripts" / "plugin_catalog_metadata.py"
        shutil.copy2(
            REPO_ROOT / "scripts" / "plugin_catalog_metadata.py", metadata_path
        )
        shutil.copy2(
            REPO_ROOT / "plugins" / "upstreams.lock.json",
            repo / "plugins" / "upstreams.lock.json",
        )
        (repo / "cmd" / "voicego-engine-zarya" / "engine.go").write_text(
            'package main\n\nconst pluginVersion = "1.0.0"\n',
            encoding="utf-8",
        )
        (repo / "scripts" / "pin_engine_release.py").write_text(
            FAKE_PIN_SCRIPT, encoding="utf-8"
        )
        return repo, metadata_path

    def _provenance(self, metadata_path: Path, module_name: str) -> dict:
        spec = importlib.util.spec_from_file_location(module_name, metadata_path)
        module = importlib.util.module_from_spec(spec)
        assert spec.loader is not None
        spec.loader.exec_module(module)
        return module.ENGINE_VERSION_PROVENANCE["zarya"]

    def test_two_consecutive_bumps_update_provenance_and_contract_guard(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="voicego-bump-apply-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            repo, metadata_path = self._prepare_bump_repo(root)
            lock_path = repo / "plugins" / "upstreams.lock.json"
            expected = [
                ("v0.3.0", "a" * 40, "1.0.1"),
                ("v0.3.1", "b" * 40, "1.0.2"),
            ]
            for index, (new_ref, commit, new_version) in enumerate(expected):
                lock = json.loads(lock_path.read_text(encoding="utf-8"))
                report = report_for_lock(lock, new_ref, commit)
                plan = bump.analyze(report=report, lock=lock, repo=repo)
                self.assertTrue(plan["eligible"], plan["reasons"])
                item = plan["bumps"][0]
                self.assertEqual(item["old_plugin_version"], f"1.0.{index}")
                self.assertEqual(item["new_plugin_version"], new_version)
                summary = bump.apply_bump(
                    bump=item, repo=repo, dry_run=False
                )
                updated_lock = json.loads(lock_path.read_text(encoding="utf-8"))
                updated_entry = zarya_entry(updated_lock)
                self.assertEqual(updated_entry["ref"], new_ref)
                self.assertEqual(updated_entry["commit"], commit)
                self.assertEqual(
                    summary["metadata_source_revision"], commit
                )
                provenance = self._provenance(
                    metadata_path, f"metadata_copy_{index}"
                )
                self.assertEqual(provenance["source_revision"], commit)
                self.assertEqual(
                    provenance["source_url"],
                    "https://github.com/Ravino/voicego-engine-zarya/"
                    f"releases/tag/{new_ref}",
                )
                self.assertEqual(provenance["license"], "MIT OR Apache-2.0")
                engine_text = (
                    repo / "cmd" / "voicego-engine-zarya" / "engine.go"
                ).read_text(encoding="utf-8")
                self.assertIn(f'pluginVersion = "{new_version}"', engine_text)

            # A release whose header/ABI/arches/license metadata changed must
            # be rejected by the post-pin contract comparison instead of
            # silently bypassing the old dead report flags.
            lock = json.loads(lock_path.read_text(encoding="utf-8"))
            report = report_for_lock(lock, "v0.4.0", "c" * 40)
            plan = bump.analyze(report=report, lock=lock, repo=repo)
            self.assertTrue(plan["eligible"], plan["reasons"])
            with self.assertRaises(bump.BumpError) as ctx:
                bump.apply_bump(bump=plan["bumps"][0], repo=repo, dry_run=False)
            self.assertIn("header/ABI/supported arches/license", str(ctx.exception))
            provenance = self._provenance(metadata_path, "metadata_copy_guard")
            self.assertEqual(provenance["source_revision"], "b" * 40)

    def test_ineligible_cases_fail_closed(self) -> None:
        lock = load_lock()
        base = make_report(lock)
        cases = []
        no_change = copy.deepcopy(base)
        no_change["changed"] = False
        no_change["entries"][0]["changed"] = False
        cases.append(("no-changes", no_change))
        with_errors = copy.deepcopy(base)
        with_errors["errors"] = 1
        with_errors["error_entries"] = ["zarya-engine"]
        cases.append(("watch-errors", with_errors))
        pending = copy.deepcopy(base)
        pending["pending_pin"] = {"total": 1, "entries": [{"id": "x"}]}
        cases.append(("pending-pins", pending))
        data = copy.deepcopy(base)
        data["entries"][0]["kind"] = "data"
        cases.append(("not-engine", data))
        old = copy.deepcopy(base)
        old["entries"][0]["observed_ref"] = old["entries"][0]["locked_ref"]
        cases.append(("non-bump-ref", old))
        mutated = copy.deepcopy(base)
        mutated["entries"][0]["assets_changed"] = ["zarya-tts-0.2.0-linux-amd64.tar.gz"]
        cases.append(("assets-changed", mutated))
        missing_arch = copy.deepcopy(base)
        missing_arch["entries"][0]["assets_added"] = ["zarya-tts-0.3.0-linux-amd64.tar.gz"]
        cases.append(("missing-added-arches", missing_arch))
        tag_missing = copy.deepcopy(base)
        tag_missing["entries"][0]["locked_tag_missing"] = True
        cases.append(("locked-tag-missing", tag_missing))
        for expected, report in cases:
            plan = bump.analyze(report=report, lock=lock, repo=REPO_ROOT)
            self.assertFalse(plan["eligible"], expected)
            self.assertEqual(plan["bumps"], [], expected)
            self.assertTrue(
                any(expected in reason for reason in plan["reasons"]),
                f"{expected} not in {plan['reasons']}",
            )

    def test_patch_version_is_deterministic(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="voicego-bump-version-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            path = Path(tmp) / "engine.go"
            path.write_text('package main\n\nconst pluginVersion = "1.2.3"\n', encoding="utf-8")
            bump._patch_version(path, "1.2.3", "1.2.4")
            text = path.read_text(encoding="utf-8")
            self.assertIn('pluginVersion = "1.2.4"', text)
            self.assertNotIn('"1.2.3"', text)
            with self.assertRaises(bump.BumpError):
                bump._patch_version(path, "1.2.3", "1.2.5")

    def test_plan_cli_writes_output(self) -> None:
        lock = load_lock()
        with tempfile.TemporaryDirectory(
            prefix="voicego-bump-cli-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            report = root / "report.json"
            report.write_text(json.dumps(make_report(lock)), encoding="utf-8")
            out = root / "plan.json"
            proc = subprocess.run(
                [
                    sys.executable,
                    "-B",
                    str(SCRIPTS_DIR / "plugin_catalog_bump.py"),
                    "plan",
                    "--report",
                    str(report),
                    "--lock",
                    str(REPO_ROOT / "plugins" / "upstreams.lock.json"),
                    "--repo",
                    str(REPO_ROOT),
                    "--out",
                    str(out),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            doc = json.loads(out.read_text(encoding="utf-8"))
            self.assertTrue(doc["eligible"])
            self.assertEqual(doc["bumps"][0]["engine"], "zarya")


if __name__ == "__main__":
    unittest.main(verbosity=2)
