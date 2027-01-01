#!/usr/bin/env python3
"""Offline tests for the targeted monorepo CI planner and workflows."""
from __future__ import annotations

import contextlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import ci_target_plan as planner  # noqa: E402
import plugin_ci_commands as commands  # noqa: E402


class CiTargetPlanTest(unittest.TestCase):
    def test_docs_only_and_unknown_paths(self) -> None:
        docs = planner.plan_changes(["docs/guide.md", "README.md", "LICENSE"])
        self.assertTrue(docs["docs_only"])
        self.assertFalse(docs["core"])
        self.assertEqual(docs["engines"], [])
        self.assertFalse(docs["has_engines"])
        core = planner.plan_changes(["internal/dispatch/queue.go"])
        self.assertTrue(core["core"])
        self.assertEqual(core["engines"], [])
        mixed = planner.plan_changes(["docs/guide.md", "cmd/voicego-engine-zarya/main.go"])
        self.assertFalse(mixed["docs_only"])
        self.assertFalse(mixed["core"])
        self.assertEqual(mixed["engines"], ["zarya"])

    def test_engine_paths_map_to_narrow_matrix(self) -> None:
        cases = {
            "cmd/voicego-engine-zarya/main.go": "zarya",
            "cmd/voicego-engine-espeak-ng/main.go": "espeak-ng",
            "scripts/build_zarya_voice_assets.py": "zarya",
            "scripts/test_build_zarya_voice_assets.py": "zarya",
            "scripts/granit_smoke.sh": "granit",
            "scripts/build_espeak_ng_data_asset.py": "espeak-ng",
            "packaging/metadata/kadet/plugin.json": "kadet",
        }
        for path, engine in cases.items():
            plan = planner.plan_changes([path])
            self.assertEqual(plan["engines"], [engine], path)
            self.assertFalse(plan["core"], path)
            self.assertTrue(plan["has_engines"])
            rows = plan["engine_matrix"]["include"]
            self.assertEqual(
                rows,
                [{"engine": engine, "arch": "amd64", "runner": "ubuntu-24.04"}],
            )
        both = planner.plan_changes(
            ["scripts/zarya_smoke.sh", "scripts/largo_smoke.sh"]
        )
        self.assertEqual(both["engines"], ["largo", "zarya"])
        self.assertEqual(len(both["engine_matrix"]["include"]), 2)

    def test_shared_paths_trigger_core_and_all_engines(self) -> None:
        for path in (
            "pkg/sdk/engine/iface.go",
            "internal/pluginmgr/trust.go",
            "go.mod",
            "plugins/upstreams.lock.json",
            "scripts/plugin_build_revisions.py",
            ".github/workflows/engine-build.yml",
        ):
            plan = planner.plan_changes([path])
            self.assertTrue(plan["core"], path)
            self.assertEqual(plan["engines"], sorted(planner.ENGINES), path)
            self.assertTrue(plan["has_engines"])

    def test_empty_diff_and_fallback_full(self) -> None:
        empty = planner.plan_changes([])
        self.assertTrue(empty["core"])
        self.assertEqual(empty["engines"], [])
        self.assertEqual(empty["reason"], "empty-diff")
        full = planner.full_plan("missing-base")
        self.assertTrue(full["core"])
        self.assertTrue(full["fallback_full"])
        self.assertEqual(full["engines"], sorted(planner.ENGINES))
        self.assertTrue(full["has_engines"])

    def test_git_diff_and_missing_base_fallback(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="voicego-ci-plan-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            repo = Path(tmp) / "repo"
            repo.mkdir()
            env = dict(
                os.environ,
                GIT_AUTHOR_NAME="Test",
                GIT_AUTHOR_EMAIL="test@example.invalid",
                GIT_COMMITTER_NAME="Test",
                GIT_COMMITTER_EMAIL="test@example.invalid",
            )
            subprocess.run(["git", "init", "-q"], cwd=repo, env=env, check=True)
            (repo / "cmd" / "voicego-engine-zarya").mkdir(parents=True)
            (repo / "README.md").write_text("base\n", encoding="utf-8")
            subprocess.run(["git", "add", "."], cwd=repo, env=env, check=True)
            subprocess.run(
                ["git", "commit", "-q", "-m", "base"], cwd=repo, env=env, check=True
            )
            base = subprocess.run(
                ["git", "rev-parse", "HEAD"],
                cwd=repo,
                env=env,
                text=True,
                capture_output=True,
                check=True,
            ).stdout.strip()
            (repo / "cmd" / "voicego-engine-zarya" / "main.go").write_text(
                "package main\n", encoding="utf-8"
            )
            subprocess.run(["git", "add", "."], cwd=repo, env=env, check=True)
            subprocess.run(
                ["git", "commit", "-q", "-m", "zarya"], cwd=repo, env=env, check=True
            )
            head = subprocess.run(
                ["git", "rev-parse", "HEAD"],
                cwd=repo,
                env=env,
                text=True,
                capture_output=True,
                check=True,
            ).stdout.strip()
            plan = planner.compute_plan(
                repo=repo,
                base=base,
                head=head,
                changed_files=None,
                fallback_full=False,
            )
            self.assertEqual(plan["engines"], ["zarya"])
            self.assertFalse(plan["core"])
            self.assertEqual(plan["reason"], "mapped")
            missing = planner.compute_plan(
                repo=repo,
                base="0" * 40,
                head=head,
                changed_files=None,
                fallback_full=False,
            )
            self.assertTrue(missing["fallback_full"])
            self.assertTrue(missing["core"])
            self.assertTrue(missing["has_engines"])
            # CLI writes GITHUB_OUTPUT values with a valid JSON matrix.
            changed = Path(tmp) / "changed.txt"
            changed.write_text(
                "scripts/zarya_smoke.sh\nscripts/largo_smoke.sh\n", encoding="utf-8"
            )
            out = Path(tmp) / "gh-output"
            json_out = Path(tmp) / "plan.json"
            proc = subprocess.run(
                [
                    sys.executable,
                    "-B",
                    str(SCRIPTS_DIR / "ci_target_plan.py"),
                    "plan",
                    "--repo",
                    str(repo),
                    "--changed-files",
                    str(changed),
                    "--json-out",
                    str(json_out),
                    "--github-output",
                    str(out),
                ],
                capture_output=True,
                text=True,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            values = dict(
                line.split("=", 1)
                for line in out.read_text(encoding="utf-8").splitlines()
                if "=" in line
            )
            self.assertEqual(values["core"], "false")
            self.assertEqual(values["has_engines"], "true")
            matrix = json.loads(values["engine_matrix"])
            self.assertEqual(
                [row["engine"] for row in matrix["include"]],
                ["largo", "zarya"],
            )


class CiWorkflowTest(unittest.TestCase):
    def test_ci_workflow_structure(self) -> None:
        import yaml

        workflow = yaml.safe_load(
            (REPO_ROOT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
        )
        triggers = workflow.get(True) or workflow.get("on") or {}
        if "pull_request" not in triggers:
            raise AssertionError("ci workflow missing pull_request trigger")
        if triggers["pull_request"] not in (None, {}):
            raise AssertionError("pull_request must stay unfiltered for stable checks")
        self.assertIn("merge_group", triggers)
        jobs = workflow["jobs"]
        self.assertIn("changes", jobs)
        self.assertNotIn("if", jobs["changes"])
        self.assertIn("steps", jobs["changes"])
        changes_runs = "\n".join(
            step.get("run", "") for step in jobs["changes"]["steps"] if step.get("run")
        )
        self.assertIn("scripts/ci_target_plan.py plan", changes_runs)
        for output in ("core", "has_engines", "engine_matrix"):
            self.assertIn(output, jobs["changes"]["outputs"])
        core_jobs = (
            "build-vet-fmt",
            "test",
            "race",
            "plugin-contract",
            "python-stdlib-tests",
            "ctest",
            "real-headless-tests",
            "security",
        )
        for job in core_jobs:
            data = jobs[job]
            self.assertEqual(data.get("needs"), "changes", job)
            self.assertEqual(data.get("if"), "needs.changes.outputs.core == 'true'", job)
        self.assertNotIn("installer-contracts", jobs)
        self.assertNotIn("test-race-summary", jobs)
        engine_ci = jobs["engine-ci"]
        self.assertEqual(engine_ci.get("needs"), "changes")
        self.assertEqual(engine_ci.get("if"), "needs.changes.outputs.has_engines == 'true'")
        self.assertEqual(engine_ci.get("uses"), "./.github/workflows/engine-build.yml")
        self.assertEqual(
            engine_ci["with"]["mode"], "ci"
        )
        self.assertIn("fromJSON(needs.changes.outputs.engine_matrix)", str(engine_ci))
        summary = jobs["ci-summary"]
        self.assertEqual(summary.get("if"), "always()")
        for job in ("changes", "engine-ci", *core_jobs):
            self.assertIn(job, summary["needs"])
        summary_runs = "\n".join(
            step.get("run", "") for step in summary["steps"] if step.get("run")
        )
        self.assertIn('result not in ("success", "skipped")', summary_runs)
        # No build/test job references repository secrets.
        raw = (REPO_ROOT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
        self.assertNotIn("secrets.", raw)
        self.assertEqual(workflow.get("permissions"), {"contents": "read"})

    def test_engine_build_ci_mode_is_secret_free(self) -> None:
        import yaml

        for name in ("engine-build.yml", "data-assets.yml"):
            path = REPO_ROOT / ".github/workflows" / name
            text = path.read_text(encoding="utf-8")
            self.assertNotIn("secrets.", text, name)
            workflow = yaml.safe_load(text)
            triggers = workflow.get(True) or workflow.get("on") or {}
            self.assertIn("workflow_call", triggers, name)
            self.assertEqual(workflow.get("permissions"), {"contents": "read"}, name)
        workflow = yaml.safe_load(
            (REPO_ROOT / ".github/workflows/engine-build.yml").read_text(encoding="utf-8")
        )
        inputs = (workflow.get(True) or workflow.get("on"))["workflow_call"]["inputs"]
        self.assertIn("mode", inputs)
        self.assertEqual(workflow["jobs"]["ci"]["if"], "inputs.mode == 'ci'")
        self.assertEqual(workflow["jobs"]["build"]["if"], "inputs.mode != 'ci'")
        ci_job = workflow["jobs"]["ci"]
        ci_env = ci_job.get("env", {})
        for key in ("TEST_TMP_ROOT", "VOICEGO_TEST_TMP_ROOT"):
            value = ci_env.get(key, "")
            self.assertTrue(value.startswith("/tmp/vg"), (key, value))
            self.assertLessEqual(
                len(value) + 3, 31, "with_test_tmp appends '/.xx' and allows <=31 chars"
            )
        ci_runs = "\n".join(
            step.get("run", "") for step in ci_job["steps"] if step.get("run")
        )
        for needle in (
            "scripts/plugin_ci_commands.py info",
            "scripts/plugin_ci_commands.py packages",
            "scripts/plugin_ci_commands.py prepare",
            "scripts/plugin_ci_commands.py test",
            "scripts/plugin_ci_commands.py smoke",
        ):
            self.assertIn(needle, ci_runs)
        for step in ci_job["steps"]:
            env = step.get("env") or {}
            for key in ("TEST_TMP_ROOT", "VOICEGO_TEST_TMP_ROOT"):
                if key in env:
                    value = env[key]
                    self.assertTrue(value.startswith("/tmp/vg"), (step.get("name"), value))
                    self.assertLessEqual(len(value) + 3, 31)

    def test_ci_engine_commands_use_short_test_tmp_root(self) -> None:
        captured: list[tuple[list[str], dict[str, str]]] = []

        def fake_run(cmd, **kwargs):
            captured.append((list(cmd), dict(kwargs["env"])))
            return subprocess.CompletedProcess(cmd, 0)

        long_root = "/home/runner/work/voicego/voicego/tmp"
        with mock.patch.dict(
            os.environ,
            {
                "GITHUB_ACTIONS": "true",
                "TEST_TMP_ROOT": long_root,
                "VOICEGO_TEST_TMP_ROOT": long_root,
            },
            clear=True,
        ):
            with mock.patch.object(commands.subprocess, "run", side_effect=fake_run), \
                 contextlib.redirect_stdout(io.StringIO()):
                for engine in planner.ENGINES:
                    commands.run_phase(engine, "test", repo=REPO_ROOT)
                    commands.run_phase(engine, "smoke", repo=REPO_ROOT)
        self.assertTrue(captured)
        make_calls = [cmd for cmd, _ in captured if cmd and cmd[0] == "make"]
        self.assertTrue(make_calls)
        for engine in planner.ENGINES:
            spec = commands.engine_spec(engine)
            commands_for_engine = spec["commands"] + spec["smoke"]
            captured_cmds = [cmd for cmd, _ in captured if cmd in commands_for_engine]
            self.assertEqual(
                sorted(map(tuple, captured_cmds)),
                sorted(map(tuple, commands_for_engine)),
                engine,
            )
            if any(cmd[0] == "make" for cmd in commands_for_engine):
                self.assertTrue(
                    any(cmd[0] == "make" for cmd in captured_cmds),
                    f"no make command captured for {engine}",
                )
        for cmd, env in captured:
            root = env.get("TEST_TMP_ROOT", "")
            self.assertEqual(root, commands.CI_TEST_TMP_ROOT, cmd)
            self.assertEqual(env.get("VOICEGO_TEST_TMP_ROOT"), root, cmd)
            self.assertLessEqual(len(root) + 3, 31, cmd)
        smoke_engines = [
            engine for engine in planner.ENGINES
            if commands.engine_spec(engine)["smoke"]
        ]
        self.assertIn("newfon", smoke_engines)
        for engine in smoke_engines:
            build_script = (
                REPO_ROOT / "cmd" / f"voicego-engine-{engine}" / "build_native.sh"
            )
            self.assertTrue(build_script.is_file(), engine)
            build_text = build_script.read_text(encoding="utf-8")
            self.assertIn("VOICEGO_PLUGIN_SIGNING_KEY", build_text, engine)
            prefix = engine.upper().replace("-", "_")
            self.assertIn(f"{prefix}_SIGNING_KEY", build_text, engine)
        keygen_calls = [
            cmd for cmd, _ in captured
            if any("plugin_bundle_sign.py" in part for part in cmd) and "keygen" in cmd
        ]
        self.assertEqual(len(keygen_calls), len(smoke_engines))
        for engine in smoke_engines:
            smoke_cmd = commands.engine_spec(engine)["smoke"][0]
            matches = [env for cmd, env in captured if cmd == smoke_cmd]
            self.assertEqual(len(matches), 1, engine)
            env = matches[0]
            key = env.get("VOICEGO_PLUGIN_SIGNING_KEY", "")
            self.assertTrue(key.startswith("/tmp/vg-ci/trust/"), (engine, key))
            self.assertEqual(env.get("VOICEGO_PLUGIN_SIGNING_KEY_ID"), "voicego-local-2026")
            prefix = engine.upper().replace("-", "_")
            self.assertEqual(env.get(f"{prefix}_SIGNING_KEY"), key, engine)
            self.assertEqual(
                env.get(f"{prefix}_SIGNING_KEY_ID"), "voicego-local-2026", engine
            )
        # The long inherited root is replaced; a local invocation is untouched.
        with mock.patch.dict(
            os.environ,
            {"TEST_TMP_ROOT": "/www/voicego/tmp/cg"},
            clear=True,
        ):
            captured.clear()
            with mock.patch.object(commands.subprocess, "run", side_effect=fake_run), \
                 contextlib.redirect_stdout(io.StringIO()):
                commands.run_phase("espeak-ng", "test", repo=REPO_ROOT)
                commands.run_phase("newfon", "smoke", repo=REPO_ROOT)
        self.assertTrue(captured)
        for cmd, env in captured:
            self.assertEqual(env.get("TEST_TMP_ROOT"), "/www/voicego/tmp/cg")
            self.assertNotIn("VOICEGO_TEST_TMP_ROOT", env)
            self.assertNotIn("VOICEGO_PLUGIN_SIGNING_KEY", env, cmd)
            self.assertNotIn("NEWFON_SIGNING_KEY", env, cmd)

    def test_ci_smoke_generates_ephemeral_signing_key(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="voicego-ci-signing-", dir=str(vg_tmp.tmp_root())
        ) as raw:
            root = Path(raw)
            env = {
                "GITHUB_ACTIONS": "true",
                "TEST_TMP_ROOT": str(root),
                "HOME": str(root / "home"),
            }
            result = commands._prepare_ci_smoke_signing(env, REPO_ROOT, "newfon")
            key = Path(env["VOICEGO_PLUGIN_SIGNING_KEY"])
            self.assertTrue(key.is_file())
            self.assertTrue(key.is_relative_to(root))
            self.assertNotIn("home", key.relative_to(root).parts)
            self.assertEqual(key.stat().st_mode & 0o777, 0o600)
            self.assertTrue((root / "trust" / "local-trust.pub").is_file())
            self.assertEqual(result, root / "trust")
            self.assertEqual(env["VOICEGO_PLUGIN_SIGNING_KEY_ID"], "voicego-local-2026")
            self.assertEqual(env["NEWFON_SIGNING_KEY"], str(key))
            local_env = {"TEST_TMP_ROOT": str(root), "HOME": str(root / "home")}
            self.assertIsNone(
                commands._prepare_ci_smoke_signing(local_env, REPO_ROOT, "newfon")
            )
            self.assertNotIn("VOICEGO_PLUGIN_SIGNING_KEY", local_env)
            self.assertNotIn("NEWFON_SIGNING_KEY", local_env)

    def test_yaml_and_shell_syntax(self) -> None:
        import yaml

        count = 0
        for name in ("ci.yml", "engine-build.yml", "data-assets.yml"):
            path = REPO_ROOT / ".github/workflows" / name
            workflow = yaml.safe_load(path.read_text(encoding="utf-8"))
            for job in workflow["jobs"].values():
                for step in job.get("steps", []) or []:
                    run = step.get("run")
                    if not isinstance(run, str):
                        continue
                    proc = subprocess.run(
                        ["bash", "-n"],
                        input=run,
                        text=True,
                        capture_output=True,
                    )
                    if proc.returncode != 0:
                        raise AssertionError(
                            f"{name} shell syntax error in {step.get('name')}: {proc.stderr}"
                        )
                    count += 1
        print(f"ci yaml/shell: bash -n passed {count} run blocks")

    def test_engine_registry_covers_all_engines(self) -> None:
        self.assertEqual(
            sorted(commands.ENGINE_COMMANDS), sorted(planner.ENGINES)
        )
        for engine in planner.ENGINES:
            info = commands.engine_spec(engine)
            self.assertIn(info["resolver"][0], ("native", "engine", "piper"), engine)
            self.assertTrue(info["commands"], engine)
            if engine in ("rhvoice", "espeak", "espeak-ng", "piper", "piper-streaming"):
                self.assertEqual(info["smoke"], [], engine)
            else:
                self.assertTrue(info["smoke"], engine)
        espeak_ng = commands.engine_spec("espeak-ng")
        self.assertIn(["make", "engine-espeak-ng-real"], espeak_ng["commands"])
        self.assertEqual(espeak_ng["packages"], ["pkg-config", "libespeak-ng-dev"])
        piper_streaming = commands.engine_spec("piper-streaming")
        self.assertIn(
            ["go", "test", "-count=1", "./cmd/voicego-engine-piper-streaming"],
            piper_streaming["commands"],
        )
        self.assertFalse(
            any("contract-test" in " ".join(cmd) for cmd in piper_streaming["commands"])
        )
        for engine, script in (
            ("zarya", "test_zarya_voice_assets.py"),
            ("espeak-ng", "test_build_espeak_ng_data_asset.py"),
            ("piper-streaming", "test_piper_streaming_voice_assets.py"),
        ):
            names = [
                item.name
                for item in commands.engine_test_scripts(REPO_ROOT, engine)
            ]
            self.assertIn(script, names, engine)
        espeak_names = [
            item.name for item in commands.engine_test_scripts(REPO_ROOT, "espeak")
        ]
        self.assertNotIn("test_build_espeak_ng_data_asset.py", espeak_names)
        proc = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPTS_DIR / "plugin_ci_commands.py"),
                "info",
                "--engine",
                "zarya",
            ],
            capture_output=True,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        doc = json.loads(proc.stdout)
        self.assertEqual(doc["commands"], [["make", "zarya-test"]])
        self.assertEqual(doc["smoke"], [["make", "zarya-smoke"]])
        self.assertEqual(doc["packages"], [])
        self.assertIn("test_zarya_voice_assets.py", doc["python_tests"])
        packages = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPTS_DIR / "plugin_ci_commands.py"),
                "packages",
                "--engine",
                "espeak-ng",
            ],
            capture_output=True,
            text=True,
        )
        self.assertEqual(packages.returncode, 0, packages.stderr)
        self.assertEqual(packages.stdout.strip(), "pkg-config libespeak-ng-dev")
        bad = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPTS_DIR / "plugin_ci_commands.py"),
                "info",
                "--engine",
                "unknown",
            ],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(bad.returncode, 0)


if __name__ == "__main__":
    unittest.main(verbosity=2)
