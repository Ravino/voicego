#!/usr/bin/env python3
"""Offline simulation tests for the plugin-catalog watch workflow.

Validates the workflow YAML and shell syntax, runs the workflow's report
classification Python block against synthetic watch reports, and exercises the
issue create/update/close shell steps with an ephemeral fake ``gh``.  No
network, GitHub API, repository mutation, build or publish step is touched.
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
WORKFLOW = REPO_ROOT / ".github" / "workflows" / "plugin-catalog-watch.yml"
PUBLISH_WORKFLOW = (
    REPO_ROOT / ".github" / "workflows" / "plugin-catalog-publish.yml"
)
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import plugin_upstreams as pu  # noqa: E402

COMMIT_A = "1" * 40
COMMIT_B = "2" * 40
SHA_A = "a" * 64
SHA_B = "b" * 64

FAKE_GH = r'''#!/usr/bin/env python3
import json
import os
import sys
from pathlib import Path

STATE = Path(os.environ["FAKE_GH_STATE"])


def load():
    return json.loads(STATE.read_text(encoding="utf-8"))


def save(state):
    STATE.write_text(json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def die(message):
    print(message, file=sys.stderr)
    raise SystemExit(1)


def option(args, name, default=None):
    if name not in args:
        return default
    idx = args.index(name)
    if idx + 1 >= len(args):
        die(f"fake gh: option {name} is missing a value")
    return args[idx + 1]


def find_issue(state, number):
    for issue in state["issues"]:
        if issue["number"] == number:
            return issue
    die(f"fake gh: issue #{number} not found")


args = sys.argv[1:]
state = load()
state.setdefault("calls", []).append(args)
save(state)

if args[:2] == ["label", "create"]:
    if len(args) < 3:
        die("fake gh: label create missing name")
    if args[2] not in state.setdefault("labels", []):
        state["labels"].append(args[2])
    save(state)
    print(f"fake gh: created label {args[2]}")
    raise SystemExit(0)

if args[:2] == ["issue", "list"]:
    label = option(args, "--label")
    wanted_state = option(args, "--state", "open")
    issues = []
    for issue in sorted(state["issues"], key=lambda item: item["number"]):
        if wanted_state and issue.get("state") != wanted_state:
            continue
        if label and label not in issue.get("labels", []):
            continue
        issues.append(issue)
    jq = option(args, "--jq")
    if jq == ".[].number":
        if issues:
            print("\n".join(str(issue["number"]) for issue in issues))
    else:
        print(json.dumps(issues, indent=2, sort_keys=True))
    raise SystemExit(0)

if args[:2] == ["issue", "create"]:
    title = option(args, "--title")
    body_file = option(args, "--body-file")
    label = option(args, "--label")
    if not title or not body_file:
        die("fake gh: issue create requires --title and --body-file")
    number = state.get("next_number", 1)
    state["next_number"] = number + 1
    issue = {
        "number": number,
        "state": "open",
        "title": title,
        "labels": [label] if label else [],
        "body": Path(body_file).read_text(encoding="utf-8"),
        "comments": [],
    }
    state["issues"].append(issue)
    save(state)
    print(f"https://github.com/Ravino/voicego/issues/{number}")
    raise SystemExit(0)

if args[:2] == ["issue", "edit"]:
    if len(args) < 3 or not args[2].isdigit():
        die("fake gh: issue edit requires a numeric issue number")
    issue = find_issue(state, int(args[2]))
    title = option(args, "--title")
    body_file = option(args, "--body-file")
    if title:
        issue["title"] = title
    if body_file:
        issue["body"] = Path(body_file).read_text(encoding="utf-8")
    save(state)
    print(f"fake gh: edited issue #{issue['number']}")
    raise SystemExit(0)

if args[:2] == ["issue", "close"]:
    if len(args) < 3 or not args[2].isdigit():
        die("fake gh: issue close requires a numeric issue number")
    issue = find_issue(state, int(args[2]))
    comment = option(args, "--comment")
    if comment:
        issue.setdefault("comments", []).append(comment)
    issue["state"] = "closed"
    save(state)
    print(f"fake gh: closed issue #{issue['number']}")
    raise SystemExit(0)

die(f"fake gh: unsupported command {args!r}")
'''


def load_workflow() -> dict:
    import yaml

    data = yaml.safe_load(WORKFLOW.read_text(encoding="utf-8"))
    if not isinstance(data, dict) or not isinstance(data.get("jobs"), dict):
        raise AssertionError("workflow YAML did not parse into jobs")
    return data


def find_step(workflow: dict, job: str, name: str) -> dict:
    for step in workflow["jobs"][job].get("steps", []):
        if step.get("name") == name:
            return step
    raise AssertionError(f"workflow step {name!r} not found in job {job!r}")


def extract_python_heredoc(run: str) -> str:
    marker = "<<'PY'\n"
    if marker not in run:
        raise AssertionError("workflow run block has no python heredoc")
    start = run.index(marker) + len(marker)
    end = run.find("\nPY", start)
    if end < 0:
        raise AssertionError("workflow python heredoc is unterminated")
    return run[start:end] + "\n"


def test_yaml_and_shell_syntax(workflow: dict, tmp_root: Path) -> None:
    shell_dir = tmp_root / "shell-check"
    shell_dir.mkdir(parents=True, exist_ok=True)
    count = 0
    for job_name, job in workflow["jobs"].items():
        for step in job.get("steps", []):
            run = step.get("run")
            if not isinstance(run, str):
                continue
            script_path = shell_dir / f"{count:03d}-{job_name}.sh"
            script_path.write_text(run, encoding="utf-8")
            proc = subprocess.run(
                ["bash", "-n", str(script_path)],
                text=True,
                capture_output=True,
                check=False,
            )
            if proc.returncode != 0:
                raise AssertionError(
                    f"bash -n failed for {job_name}/{step.get('name')}: {proc.stderr}"
                )
            count += 1
    if count == 0:
        raise AssertionError("workflow has no run blocks checked")
    print(f"yaml/shell: parsed {len(workflow['jobs'])} jobs; bash -n passed {count} run blocks")


def test_workflow_structure(workflow: dict) -> None:
    # PyYAML implements YAML 1.1, where the unquoted key ``on`` parses as True.
    triggers = workflow.get("on", workflow.get(True))
    if not isinstance(triggers, dict):
        raise AssertionError("workflow has no triggers mapping")
    if "schedule" not in triggers or "workflow_dispatch" not in triggers:
        raise AssertionError("watch workflow must support schedule and workflow_dispatch")
    if "repository_dispatch" not in triggers:
        raise AssertionError("watch workflow must accept optional repository_dispatch")
    if triggers["schedule"] != [{"cron": "17 3 * * 1"}]:
        raise AssertionError(
            "watch schedule must be weekly Monday at 03:17 UTC (17 3 * * 1)"
        )
    if any(key in triggers for key in ("pull_request", "pull_request_target", "push")):
        raise AssertionError(
            "watch workflow must not run on push/PR triggers that could cascade into publish"
        )
    if set(workflow["jobs"]) != {"watch", "auto-bump", "report"}:
        raise AssertionError(
            "watch workflow must contain only watch/report/auto-bump jobs; "
            "no build or publish job"
        )
    dispatch = triggers["workflow_dispatch"] or {}
    entry_input = dispatch.get("inputs", {}).get("entry", {})
    if entry_input.get("type") != "string":
        raise AssertionError("workflow_dispatch entry input must be a string")
    if workflow.get("permissions") != {"contents": "read"}:
        raise AssertionError("workflow default permissions must be contents: read only")

    watch = workflow["jobs"]["watch"]
    if watch.get("permissions") != {"contents": "read"}:
        raise AssertionError("watch job permissions must be contents: read only")
    watch_if = str(watch.get("if", ""))
    if "github.repository == 'Ravino/voicego'" not in watch_if:
        raise AssertionError("watch job must guard the canonical repository")
    if "github.event.repository.default_branch" not in watch_if:
        raise AssertionError("watch job must guard the default branch")
    outputs = watch.get("outputs", {})
    for key in ("changed", "errors", "pending_pin", "validate_ok"):
        if key not in outputs:
            raise AssertionError(f"watch job missing output {key!r}")

    validate_step = find_step(workflow, "watch", "Validate upstream lock (fail closed on unpinned entries)")
    if validate_step.get("continue-on-error") is not True:
        raise AssertionError("validate step must continue on error so report can open the issue")
    if "--require-pinned" not in validate_step.get("run", ""):
        raise AssertionError("validate step must use --require-pinned")

    watch_step = find_step(workflow, "watch", "Watch upstreams (read-only API token)")
    run = watch_step.get("run", "")
    for needle in ("--entry", "--out", "--summary-md", "GITHUB_OUTPUT", "pending_pin"):
        if needle not in run:
            raise AssertionError(f"watch step missing {needle!r}")
    if "per_page=1" in run:
        raise AssertionError("watch step must not rely on per_page=1 tag fetching")
    env = watch_step.get("env", {})
    if "GITHUB_TOKEN" not in env or "WATCH_ENTRY" not in env:
        raise AssertionError("watch step must pass token and optional entry input")
    if "WATCH_ENTRY" not in run:
        raise AssertionError("watch step must validate and use WATCH_ENTRY")

    failure_diag = find_step(workflow, "watch", "Write watch failure diagnostics")
    if failure_diag.get("if") != "failure()":
        raise AssertionError("watch failure diagnostics must run when the watch job fails")
    if "watch-failure.md" not in failure_diag.get("run", ""):
        raise AssertionError("watch failure diagnostics must write watch-failure.md")

    upload_step = find_step(workflow, "watch", "Upload watch report")
    if upload_step.get("if") != "always()":
        raise AssertionError("watch report artifact must upload on every outcome")
    if upload_step.get("with", {}).get("if-no-files-found") != "warn":
        raise AssertionError("missing watch artifact should warn, not fail the job")
    if "upload-artifact" not in str(upload_step.get("uses", "")):
        raise AssertionError("upload step must use upload-artifact")

    report = workflow["jobs"]["report"]
    if report.get("needs") != "watch":
        raise AssertionError("report job must need watch")
    if report.get("if") != "needs.watch.result == 'success' || needs.watch.result == 'failure'":
        raise AssertionError("report job must run on successful or failed watch")
    if report.get("permissions") != {"issues": "write"}:
        raise AssertionError("report job must have only issues: write")
    if any("checkout" in str(step.get("uses", "")) for step in report.get("steps", [])):
        raise AssertionError("report job must not check out the repository")
    download_step = next(
        (
            step
            for step in report.get("steps", [])
            if "download-artifact" in str(step.get("uses", ""))
        ),
        None,
    )
    if download_step is None:
        raise AssertionError("report job must download the watch artifact")
    if download_step.get("continue-on-error") is not True:
        raise AssertionError("missing watch artifact must not skip report job")

    for step_name in (
        "Close watch issue when upstream is clean",
        "Create or update single watch issue",
        "Fail closed on incomplete or unpinned watch",
    ):
        find_step(workflow, "report", step_name)

    forbidden = (
        "git commit",
        "git push",
        "gh release",
        "release upload",
        "plugin_catalog_publish",
        "plugin_catalog_sign",
        "go build",
        "make build",
    )
    for job_name, job in workflow["jobs"].items():
        if job_name == "auto-bump":
            continue
        for step in job.get("steps", []):
            text = str(step.get("run", ""))
            for needle in forbidden:
                if needle in text:
                    raise AssertionError(
                        f"watch workflow step {job_name}/{step.get('name')} contains forbidden {needle!r}"
                    )
    auto = workflow["jobs"]["auto-bump"]
    if auto.get("needs") != "watch":
        raise AssertionError("auto-bump job must need watch")
    if auto.get("environment") != "catalog-automation":
        raise AssertionError("auto-bump job must use catalog-automation environment")
    if auto.get("permissions") != {"contents": "read"}:
        raise AssertionError("auto-bump default GITHUB_TOKEN must stay contents: read")
    if "needs.watch.outputs.errors != 'true'" not in str(auto.get("if", "")):
        raise AssertionError("auto-bump must not run on watch errors")
    if "needs.watch.outputs.changed == 'true'" not in str(auto.get("if", "")):
        raise AssertionError("auto-bump must be skipped when watch reports no changes")
    if eval_condition(
        str(auto.get("if", "")),
        {
            "changed": "false",
            "errors": "false",
            "pending_pin": "false",
            "validate_ok": "success",
        },
        watch_result="success",
    ):
        raise AssertionError("auto-bump must be skipped on a clean no-change run")
    auto_text = "\n".join(
        str(step.get("run", "")) + str(step.get("uses", ""))
        for step in auto.get("steps", [])
    )
    for needle in (
        "CATALOG_AUTOMATION_APP_ID",
        "CATALOG_AUTOMATION_PRIVATE_KEY",
        "actions/create-github-app-token@v1",
        "gh pr create",
        "plugin_catalog_bump.py plan",
        "plugin_catalog_bump.py apply",
    ):
        if needle not in auto_text:
            raise AssertionError(f"auto-bump job missing {needle!r}")
    if "gh pr merge" in auto_text:
        raise AssertionError("auto-bump must never merge pull requests")
    for step in auto.get("steps", []):
        text = str(step.get("run", "")) + str(step.get("with", ""))
        for needle in ("PLUGIN_CATALOG_SIGNING_KEY", "SIGNING_KEY", "plugin_catalog_sign"):
            if needle in text:
                raise AssertionError(f"auto-bump must never receive signing material: {needle!r}")
    if auto.get("env", {}).get("GH_TOKEN") != "${{ github.token }}":
        raise AssertionError("auto-bump checkout env must not inline the App token")
    dispatch_step = find_step(workflow, "watch", "Validate repository_dispatch payload")
    if "allowlist" not in dispatch_step.get("run", ""):
        raise AssertionError("repository_dispatch payload must be validated against allowlist")
    print("structure: triggers, permissions, guards, artifact and read-only assertions passed")


def test_publish_trigger_contract() -> None:
    import yaml

    data = yaml.safe_load(PUBLISH_WORKFLOW.read_text(encoding="utf-8"))
    triggers = data.get("on", data.get(True))
    if not isinstance(triggers, dict):
        raise AssertionError("publish workflow has no triggers mapping")
    if set(triggers) != {"workflow_dispatch", "push"}:
        raise AssertionError(
            "publish must trigger only from workflow_dispatch and main push"
        )
    push = triggers.get("push")
    if not isinstance(push, dict) or push.get("branches") != ["main"]:
        raise AssertionError("publish push trigger must be restricted to main")
    paths = push.get("paths")
    if not isinstance(paths, list) or not paths:
        raise AssertionError("publish main push trigger must be path-filtered")
    for forbidden in ("schedule", "pull_request", "pull_request_target", "repository_dispatch"):
        if forbidden in triggers:
            raise AssertionError(f"publish workflow must not trigger on {forbidden}")
    print(
        "publish triggers: workflow_dispatch + path-filtered main push only; "
        "no schedule/PR cascade"
    )


def eval_condition(expr: str, outputs: dict[str, str], watch_result: str = "success") -> bool:
    text = " ".join(str(expr).split())

    def eval_expr(part: str) -> bool:
        or_parts = part.split(" || ")
        if len(or_parts) > 1:
            return any(eval_expr(item) for item in or_parts)
        and_parts = part.split(" && ")
        if len(and_parts) > 1:
            return all(eval_expr(item) for item in and_parts)
        atom = part.strip()
        match = re.fullmatch(r"([A-Za-z0-9_.]+)\s*(==|!=)\s*'([^']*)'", atom)
        if not match:
            raise AssertionError(f"unsupported workflow condition atom: {atom!r}")
        name, op, expected = match.groups()
        if name == "needs.watch.result":
            actual = watch_result
        elif name.startswith("needs.watch.outputs."):
            key = name.split(".")[-1]
            if key not in outputs:
                raise AssertionError(f"condition references missing output {key!r}")
            actual = outputs[key]
        else:
            raise AssertionError(f"unsupported condition reference: {name!r}")
        return actual == expected if op == "==" else actual != expected

    return eval_expr(text)


class FakeFetcher:
    def __init__(self, routes: dict[str, object]):
        self.routes = routes
        self.calls: list[str] = []

    def __call__(self, url: str, headers: dict[str, str]) -> object:
        self.calls.append(url)
        if url not in self.routes:
            raise AssertionError(f"unexpected URL: {url}")
        value = self.routes[url]
        if isinstance(value, BaseException):
            raise value
        return value


def base_entry(entry_id: str, **overrides: object) -> dict:
    entry = {
        "id": entry_id,
        "kind": "source",
        "repo": "RHVoice/RHVoice",
        "ref": "1.18.5",
        "source_url": "https://github.com/RHVoice/RHVoice/releases/tag/1.18.5",
        "license": "metadata only",
        "watched": "releases",
        "expected_artifacts": [],
        "build_recipe_id": "download-upstream-archive-v1",
        "notes": "workflow simulation",
    }
    entry.update(overrides)
    return entry


def make_lock(*entries: dict) -> dict:
    return {
        "schema_version": 1,
        "entries": sorted(entries, key=lambda item: item["id"]),
    }


def release_payload(tag: str, assets: list[dict] | None = None) -> dict:
    return {"tag_name": tag, "assets": assets or []}


def tag_ref_payload(sha: str) -> dict:
    return {"object": {"sha": sha, "type": "commit"}}


def make_fixture(tmp_root: Path, name: str, issues: list[dict] | None = None) -> dict:
    base = tmp_root / name
    workspace = base / "workspace"
    workspace.mkdir(parents=True)
    bin_dir = base / "bin"
    bin_dir.mkdir()
    fake_gh = bin_dir / "gh"
    fake_gh.write_text(FAKE_GH, encoding="utf-8")
    fake_gh.chmod(0o755)
    state_path = base / "gh-state.json"
    state = {
        "issues": issues or [],
        "next_number": 1 + max((issue["number"] for issue in issues or []), default=0),
        "labels": [],
        "calls": [],
    }
    state_path.write_text(json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    env = os.environ.copy()
    env.update(
        {
            "PATH": f"{bin_dir}:{env.get('PATH', '')}",
            "FAKE_GH_STATE": str(state_path),
            "GH_TOKEN": "fake-token",
            "GH_REPO": "Ravino/voicego",
            "GITHUB_SERVER_URL": "https://github.com",
            "GITHUB_REPOSITORY": "Ravino/voicego",
            "GITHUB_RUN_ID": "101",
            "GITHUB_SHA": "f" * 40,
            "WATCH_LOCK": "plugins/upstreams.lock.json",
        }
    )
    return {
        "base": base,
        "workspace": workspace,
        "state_path": state_path,
        "env": env,
        "workflow": None,
    }


def write_watch_report(fixture: dict, report: dict) -> dict:
    out_dir = fixture["workspace"] / "build" / "upstreams-watch"
    out_dir.mkdir(parents=True, exist_ok=True)
    json_path = out_dir / "upstreams-watch.json"
    md_path = out_dir / "upstreams-watch.md"
    json_path.write_text(pu.render_watch_json(report), encoding="utf-8")
    md_path.write_text(pu.render_summary_md(report), encoding="utf-8")
    return {"json": json_path, "md": md_path}


def run_parser(fixture: dict, report_path: Path) -> subprocess.CompletedProcess:
    workflow = fixture["workflow"]
    step = find_step(workflow, "watch", "Watch upstreams (read-only API token)")
    script = extract_python_heredoc(step["run"])
    return subprocess.run(
        [sys.executable, "-B", "-", str(report_path)],
        input=script,
        cwd=fixture["workspace"],
        env=fixture["env"],
        text=True,
        capture_output=True,
        check=False,
    )


def parse_outputs(proc: subprocess.CompletedProcess, label: str) -> dict[str, str]:
    if proc.returncode != 0:
        raise AssertionError(
            f"{label}: watch parser failed (rc={proc.returncode}): {proc.stderr[-1000:]}"
        )
    outputs: dict[str, str] = {}
    for line in proc.stdout.splitlines():
        if not line.strip():
            continue
        if "=" not in line:
            raise AssertionError(f"{label}: unexpected parser line {line!r}")
        key, value = line.split("=", 1)
        outputs[key] = value
    for key in ("changed", "errors", "pending_pin"):
        if outputs.get(key) not in ("true", "false"):
            raise AssertionError(f"{label}: parser output {key!r} invalid: {outputs!r}")
    return outputs


def read_gh_state(fixture: dict) -> dict:
    return json.loads(fixture["state_path"].read_text(encoding="utf-8"))


def run_report_job(
    fixture: dict,
    outputs: dict[str, str],
    *,
    validate_ok: str,
    watch_result: str = "success",
    run_id: str = "101",
) -> list[tuple[str, int, subprocess.CompletedProcess]]:
    workflow = fixture["workflow"]
    report_job = workflow["jobs"]["report"]
    prepared = dict(outputs)
    prepared["validate_ok"] = validate_ok
    results: list[tuple[str, int, subprocess.CompletedProcess]] = []
    if not eval_condition(report_job["if"], prepared, watch_result):
        return results
    env = fixture["env"].copy()
    env["GITHUB_RUN_ID"] = run_id
    for step in report_job.get("steps", []):
        if "run" not in step:
            continue
        condition = step.get("if")
        if condition is not None and not eval_condition(condition, prepared, watch_result):
            continue
        step_env = env.copy()
        for key, value in (step.get("env") or {}).items():
            text = str(value)
            text = text.replace("${{ github.token }}", "fake-token")
            text = text.replace("${{ needs.watch.result }}", watch_result)
            for out_key in ("changed", "errors", "pending_pin", "validate_ok"):
                text = text.replace(
                    f"${{{{ needs.watch.outputs.{out_key} }}}}",
                    prepared.get(out_key, ""),
                )
            if "${{" in text:
                raise AssertionError(f"unresolved workflow expression in {key}: {text}")
            step_env[key] = text
        proc = subprocess.run(
            ["bash", "-euo", "pipefail", "-c", step["run"]],
            cwd=fixture["workspace"],
            env=step_env,
            text=True,
            capture_output=True,
            check=False,
        )
        results.append((step["name"], proc.returncode, proc))
        if proc.returncode != 0:
            break
    return results


def test_watch_parser_fail_closed(tmp_root: Path) -> None:
    fixture = make_fixture(tmp_root, "parser")
    fixture["workflow"] = load_workflow()
    good_reports = {
        "clean": {
            "schema_version": 1,
            "changed": False,
            "errors": 0,
            "error_entries": [],
            "pending_pin": {
                "pending_entries": [],
                "pending_artifacts": [],
                "pending_inputs": [],
                "total": 0,
            },
            "entries": [],
        },
        "errors": {
            "schema_version": 1,
            "changed": True,
            "errors": 1,
            "error_entries": ["rhvoice-voice-packs"],
            "pending_pin": {
                "pending_entries": [],
                "pending_artifacts": [],
                "pending_inputs": [],
                "total": 0,
            },
            "entries": [],
        },
        "pending": {
            "schema_version": 1,
            "changed": False,
            "errors": 0,
            "error_entries": [],
            "pending_pin": {
                "pending_entries": ["new-engine"],
                "pending_artifacts": [],
                "pending_inputs": [],
                "total": 1,
            },
            "entries": [],
        },
    }
    expected = {
        "clean": {"changed": "false", "errors": "false", "pending_pin": "false"},
        "errors": {"changed": "true", "errors": "true", "pending_pin": "false"},
        "pending": {"changed": "false", "errors": "false", "pending_pin": "true"},
    }
    for name, report in good_reports.items():
        path = fixture["base"] / f"{name}.json"
        path.write_text(json.dumps(report), encoding="utf-8")
        outputs = parse_outputs(run_parser(fixture, path), name)
        if outputs != expected[name]:
            raise AssertionError(f"{name}: unexpected parser outputs {outputs!r}")

    malformed = {
        "missing changed": {
            "errors": 0,
            "error_entries": [],
            "pending_pin": {"total": 0},
        },
        "non-bool changed": {
            "changed": "no",
            "errors": 0,
            "error_entries": [],
            "pending_pin": {"total": 0},
        },
        "error count mismatch": {
            "changed": False,
            "errors": 1,
            "error_entries": [],
            "pending_pin": {"total": 0},
        },
        "missing pending total": {
            "changed": False,
            "errors": 0,
            "error_entries": [],
            "pending_pin": {},
        },
    }
    for name, payload in malformed.items():
        path = fixture["base"] / f"bad-{name.replace(' ', '-')}.json"
        path.write_text(json.dumps(payload), encoding="utf-8")
        proc = run_parser(fixture, path)
        if proc.returncode == 0:
            raise AssertionError(f"malformed report {name!r} must fail closed")
        if not proc.stderr.strip():
            raise AssertionError(f"malformed report {name!r} must explain the failure")
    bad_json = fixture["base"] / "bad-json.json"
    bad_json.write_text("{not json", encoding="utf-8")
    if run_parser(fixture, bad_json).returncode == 0:
        raise AssertionError("invalid JSON report must fail closed")
    print("parser: clean/errors/pending outputs and malformed-report fail-closed checks passed")


def test_partial_report_other_entries_and_error_issue(tmp_root: Path) -> None:
    fixture = make_fixture(tmp_root, "partial")
    workflow = load_workflow()
    fixture["workflow"] = workflow

    espeak = base_entry(
        "espeak-ng-data",
        kind="data",
        repo="espeak-ng/espeak-ng",
        ref="1.52.0",
        source_url="https://github.com/espeak-ng/espeak-ng",
        watched="tags",
        commit=COMMIT_A,
        tag_pattern=r"^[0-9]+\.[0-9]+(\.[0-9]+)?$",
    )
    amy = {
        "id": "en_US-amy-low",
        "archive": "en_US-amy-low-1.1.0.tar.gz",
        "url": "https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/en_US-amy-low-1.1.0.tar.gz",
        "sha256": SHA_A,
        "size": 100,
    }
    irina = {
        "id": "ru_RU-irina-medium",
        "archive": "ru_RU-irina-medium-1.1.0.tar.gz",
        "url": "https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/ru_RU-irina-medium-1.1.0.tar.gz",
        "sha256": SHA_B,
        "size": 200,
    }
    piper = base_entry(
        "piper-voice-packs",
        kind="data",
        repo="Ravino/voicego-engine-piper",
        ref="voicepacks-v1",
        source_url="https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1",
        build_recipe_id="piper-model-release-v1",
        expected_artifacts=[amy, irina],
        track_latest=False,
        asset_watch="pinned-only",
    )
    rhvoice = base_entry(
        "rhvoice-voice-packs",
        kind="data",
        repo="Ravino/voicego-engine-rhvoice",
        ref="voicepacks-v1",
        source_url="https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v1",
        build_recipe_id="rhvoice-voice-pack-release-v1",
    )
    tags_url = (
        "https://api.github.com/repos/espeak-ng/espeak-ng/tags"
        "?per_page=100&page=1"
    )
    ref_url = (
        "https://api.github.com/repos/espeak-ng/espeak-ng/git/ref/tags/1.52.0"
    )
    piper_url = (
        "https://api.github.com/repos/Ravino/voicego-engine-piper/releases/tags/voicepacks-v1"
    )
    rhvoice_url = (
        "https://api.github.com/repos/Ravino/voicego-engine-rhvoice/releases/latest"
    )
    observed_assets = [
        {
            "name": amy["archive"],
            "browser_download_url": amy["url"],
            "size": amy["size"],
            "digest": "sha256:" + SHA_A,
        },
        {
            "name": irina["archive"],
            "browser_download_url": irina["url"],
            "size": irina["size"],
            "digest": "sha256:" + SHA_B,
        },
        {
            "name": "uncurated-extra-1.1.0.tar.gz",
            "browser_download_url": "https://github.com/x/extra.tar.gz",
            "size": 5,
            "digest": "sha256:" + "e" * 64,
        },
    ]
    fetcher = FakeFetcher(
        {
            tags_url: [
                {"name": "android/1.48.15", "commit": {"sha": COMMIT_B}},
                {"name": "1.9.0", "commit": {"sha": COMMIT_B}},
                {"name": "1.53.0", "commit": {"sha": COMMIT_B}},
                {"name": "1.52.0", "commit": {"sha": COMMIT_A}},
            ],
            ref_url: tag_ref_payload(COMMIT_A),
            piper_url: release_payload("voicepacks-v1", observed_assets),
            rhvoice_url: pu.UpstreamError("GitHub API HTTP 500 for x"),
        }
    )
    report = pu.watch_lock(make_lock(espeak, piper, rhvoice), fetcher=fetcher)
    if not report["changed"] or report["errors"] != 1:
        raise AssertionError(f"unexpected synthetic report: {report!r}")
    if report["error_entries"] != ["rhvoice-voice-packs"]:
        raise AssertionError(f"unexpected error entries: {report['error_entries']!r}")
    by_id = {entry["id"]: entry for entry in report["entries"]}
    if by_id["espeak-ng-data"]["observed_ref"] != "1.53.0":
        raise AssertionError("out-of-order tag selection did not pick 1.53.0")
    if by_id["piper-voice-packs"]["changed"] or by_id["piper-voice-packs"]["assets_added"]:
        raise AssertionError("pinned-only piper watch must ignore extra release assets")

    paths = write_watch_report(fixture, report)
    outputs = parse_outputs(run_parser(fixture, paths["json"]), "partial")
    if outputs != {"changed": "true", "errors": "true", "pending_pin": "false"}:
        raise AssertionError(f"unexpected partial outputs: {outputs!r}")

    results = run_report_job(fixture, outputs, validate_ok="success", run_id="201")
    names = [name for name, _, _ in results]
    if names != [
        "Create or update single watch issue",
        "Fail closed on incomplete or unpinned watch",
    ]:
        raise AssertionError(f"unexpected report steps for partial run: {names!r}")
    if results[0][1] != 0:
        raise AssertionError(f"issue creation failed: {results[0][2].stderr}")
    if results[1][1] == 0:
        raise AssertionError("partial run with an error entry must fail closed")
    state = read_gh_state(fixture)
    if len(state["issues"]) != 1:
        raise AssertionError(f"expected one watch issue, got {state['issues']!r}")
    issue = state["issues"][0]
    body = issue["body"]
    for needle in (
        "Summary: watch_result=success changed=true errors=true pending_pin=false lock_validate=success",
        "## Errors",
        "rhvoice-voice-packs",
        "`GitHub API HTTP 500 for x`",
        "### espeak-ng-data",
        "### piper-voice-packs",
        "1.53.0",
        "plugin-catalog-watch",
        "plugins/build-revisions.json",
    ):
        if needle not in body:
            raise AssertionError(f"issue body missing {needle!r}: {body[:2000]!r}")
    if issue["labels"] != ["plugin-catalog-watch"]:
        raise AssertionError(f"issue label mismatch: {issue['labels']!r}")

    # A repeated run updates the single open issue instead of creating another.
    results = run_report_job(fixture, outputs, validate_ok="success", run_id="202")
    if results and results[-1][1] == 0:
        raise AssertionError("repeated partial run must still fail closed")
    state = read_gh_state(fixture)
    if len(state["issues"]) != 1:
        raise AssertionError("repeated run must update, not duplicate, the watch issue")
    if "actions/runs/202" not in state["issues"][0]["body"]:
        raise AssertionError("updated issue body must carry the latest run id")
    create_calls = [call for call in state["calls"] if call[:2] == ["issue", "create"]]
    edit_calls = [call for call in state["calls"] if call[:2] == ["issue", "edit"]]
    if len(create_calls) != 1 or len(edit_calls) != 1:
        raise AssertionError(
            f"repeated run must update, not recreate: creates={len(create_calls)} edits={len(edit_calls)}"
        )
    print("partial: error isolation, tag pattern, pinned-only assets, issue update and fail-closed passed")


def test_engine_watch_issue_checklist(tmp_root: Path) -> None:
    fixture = make_fixture(tmp_root, "engine")
    workflow = load_workflow()
    fixture["workflow"] = workflow
    amd = {
        "id": "granit-engine-amd64",
        "arch": "amd64",
        "url": "https://github.com/Ravino/voicego-engine-granit/releases/download/v0.1.0/granit-tts-0.1.0-linux-amd64.tar.gz",
        "archive": "granit-tts-0.1.0-linux-amd64.tar.gz",
        "sha256": SHA_A,
        "size": 100,
    }
    engine = base_entry(
        "granit-engine",
        kind="engine",
        repo="Ravino/voicego-engine-granit",
        ref="v0.1.0",
        commit=COMMIT_A,
        source_url="https://github.com/Ravino/voicego-engine-granit/releases/tag/v0.1.0",
        build_recipe_id="granit-engine-release-v1",
        expected_artifacts=[amd],
        engine={
            "name": "granit",
            "version": "0.1.0",
            "c_abi": {"major": 1, "minor": 0},
            "header_sha256": SHA_B,
            "supported_arches": ["amd64"],
            "min_glibc": "2.31",
        },
    )
    latest_url = "https://api.github.com/repos/Ravino/voicego-engine-granit/releases/latest"
    ref_url = "https://api.github.com/repos/Ravino/voicego-engine-granit/git/ref/tags/v0.1.0"
    observed = [
        {
            "name": amd["archive"],
            "browser_download_url": amd["url"],
            "size": amd["size"],
            "digest": "sha256:" + SHA_A,
        },
        {
            "name": amd["archive"] + ".sha256",
            "browser_download_url": "https://github.com/x/amd.sha256",
            "size": 80,
        },
        {
            "name": "granit-tts-0.1.0-linux-amd64.manifest.json",
            "browser_download_url": "https://github.com/x/amd.manifest.json",
            "size": 400,
        },
    ]
    report = pu.watch_lock(
        make_lock(engine),
        fetcher=FakeFetcher(
            {latest_url: release_payload("v0.1.0", observed), ref_url: tag_ref_payload(COMMIT_A)}
        ),
    )
    if report["changed"] or report["errors"]:
        raise AssertionError(f"engine sidecars changed the report: {report!r}")
    paths = write_watch_report(fixture, report)
    outputs = parse_outputs(run_parser(fixture, paths["json"]), "engine")
    if outputs != {"changed": "false", "errors": "false", "pending_pin": "false"}:
        raise AssertionError(f"unexpected engine outputs: {outputs!r}")
    bumped = pu.watch_lock(
        make_lock(engine),
        fetcher=FakeFetcher(
            {
                latest_url: release_payload(
                    "v0.2.0",
                    observed
                    + [
                        {
                            "name": "granit-tts-0.2.0-linux-amd64.tar.gz",
                            "browser_download_url": "https://github.com/x/0.2.0.tar.gz",
                            "size": 10,
                        }
                    ],
                ),
                ref_url: tag_ref_payload(COMMIT_B),
            }
        ),
    )
    if not bumped["changed"]:
        raise AssertionError("new engine release must be reported")
    paths = write_watch_report(fixture, bumped)
    outputs = parse_outputs(run_parser(fixture, paths["json"]), "engine-bump")
    results = run_report_job(fixture, outputs, validate_ok="success", run_id="501")
    if results[0][1] != 0:
        raise AssertionError(f"engine issue creation failed: {results[0][2].stderr}")
    state = read_gh_state(fixture)
    if len(state["issues"]) != 1:
        raise AssertionError("engine bump did not open one issue")
    body = state["issues"][0]["body"]
    for needle in ("### granit-engine", "kind: engine", "Engine bump checklist:"):
        if needle not in body:
            raise AssertionError(f"engine issue body missing {needle!r}: {body[:2000]!r}")
    if "granit-tts-0.1.0-linux-amd64.tar.gz.sha256" in body:
        raise AssertionError("engine sidecar reported as added in issue body")
    print("engine-watch: sidecars ignored, engine bump checklist rendered")


def test_clean_run_skips_report_and_closes_stale_issue(tmp_root: Path) -> None:
    stale = {
        "number": 7,
        "state": "open",
        "title": "plugin catalog upstream changes",
        "labels": ["plugin-catalog-watch"],
        "body": "old body",
        "comments": [],
    }
    fixture = make_fixture(tmp_root, "clean", issues=[])
    workflow = load_workflow()
    fixture["workflow"] = workflow
    entry = base_entry(
        "rhvoice-voice-packs",
        kind="data",
        repo="Ravino/voicego-engine-rhvoice",
        ref="voicepacks-v1",
        source_url="https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v1",
        build_recipe_id="rhvoice-voice-pack-release-v1",
    )
    rhvoice_url = (
        "https://api.github.com/repos/Ravino/voicego-engine-rhvoice/releases/latest"
    )
    report = pu.watch_lock(
        make_lock(entry),
        fetcher=FakeFetcher({rhvoice_url: release_payload("voicepacks-v1")}),
    )
    if report["changed"] or report["errors"] or report["pending_pin"]["total"]:
        raise AssertionError(f"expected clean report: {report!r}")
    paths = write_watch_report(fixture, report)
    outputs = parse_outputs(run_parser(fixture, paths["json"]), "clean")
    if outputs != {"changed": "false", "errors": "false", "pending_pin": "false"}:
        raise AssertionError(f"unexpected clean outputs: {outputs!r}")

    # With no open issue, the clean run performs no create/edit/close mutation.
    results = run_report_job(fixture, outputs, validate_ok="success", run_id="301")
    if [name for name, _, _ in results] != ["Close watch issue when upstream is clean"]:
        raise AssertionError(f"unexpected clean report steps: {results!r}")
    if results[0][1] != 0:
        raise AssertionError(f"clean close step failed: {results[0][2].stderr}")
    state = read_gh_state(fixture)
    if state["issues"]:
        raise AssertionError(f"clean run must not create an issue: {state['issues']!r}")
    for call in state["calls"]:
        if call[:2] in (["issue", "create"], ["issue", "edit"], ["issue", "close"]):
            raise AssertionError(f"clean run with no open issue mutated an issue: {call!r}")

    # An existing stale open issue is closed with a short comment.
    state["issues"] = [stale]
    state["calls"] = []
    fixture["state_path"].write_text(json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    results = run_report_job(fixture, outputs, validate_ok="success", run_id="302")
    if results[0][1] != 0:
        raise AssertionError(f"stale issue close failed: {results[0][2].stderr}")
    state = read_gh_state(fixture)
    if len(state["issues"]) != 1 or state["issues"][0]["state"] != "closed":
        raise AssertionError(f"stale issue was not closed: {state['issues']!r}")
    comments = state["issues"][0]["comments"]
    if len(comments) != 1 or "Upstream watch is clean again" not in comments[0]:
        raise AssertionError(f"stale issue close comment missing: {comments!r}")
    if any(call[:2] in (["issue", "create"], ["issue", "edit"]) for call in state["calls"]):
        raise AssertionError("clean run must not create or edit an issue")

    # Re-running is idempotent: no open issue, no additional close call.
    state["calls"] = []
    fixture["state_path"].write_text(json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    results = run_report_job(fixture, outputs, validate_ok="success", run_id="303")
    if results[0][1] != 0:
        raise AssertionError(f"idempotent clean close failed: {results[0][2].stderr}")
    state = read_gh_state(fixture)
    if any(call[:2] == ["issue", "close"] for call in state["calls"]):
        raise AssertionError("clean re-run must not close anything twice")
    if len(state["issues"]) != 1:
        raise AssertionError("clean re-run must not create issues")
    print("clean: unchanged run skips create/update, closes stale issue once, and stays idempotent")


def test_current_lock_tag_entry_is_clean() -> None:
    lock = json.loads(
        (REPO_ROOT / "plugins" / "upstreams.lock.json").read_text(encoding="utf-8")
    )
    entry = next(
        item for item in lock["entries"] if item["id"] == "espeak-ng-data"
    )
    commit = entry["commit"]
    tags_url = (
        "https://api.github.com/repos/espeak-ng/espeak-ng/tags"
        "?per_page=100&page=1"
    )
    ref_url = "https://api.github.com/repos/espeak-ng/espeak-ng/git/ref/tags/1.52.0"
    fetcher = FakeFetcher(
        {
            tags_url: [{"name": "1.52.0", "commit": {"sha": commit}}],
            ref_url: tag_ref_payload(commit),
        }
    )
    report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
    if report["changed"] or report["errors"] or report["pending_pin"]["total"]:
        raise AssertionError(f"tag watch not clean: {report!r}")
    result = report["entries"][0]
    if (
        result["status"] != "ok"
        or result["observed_ref"] != entry["ref"]
        or result["observed_commit"] != commit
        or fetcher.calls != [tags_url, ref_url]
    ):
        raise AssertionError(f"unexpected tag watch result: {result!r}")
    print("tag entry: current lock resolves by tag and commit without changes")


def test_pending_pin_fails_closed(tmp_root: Path) -> None:
    fixture = make_fixture(tmp_root, "pending-pin")
    workflow = load_workflow()
    fixture["workflow"] = workflow
    pending_entry = base_entry(
        "new-engine",
        ref=None,
        needs_pin=True,
        repo="example/new-engine",
        source_url="https://github.com/example/new-engine",
    )
    lock = make_lock(pending_entry)
    lock_path = fixture["base"] / "lock.json"
    lock_path.write_text(
        json.dumps(lock, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    validate_proc = subprocess.run(
        [
            sys.executable,
            "-B",
            str(SCRIPTS_DIR / "plugin_upstreams.py"),
            "validate",
            "--lock",
            str(lock_path),
            "--require-pinned",
        ],
        text=True,
        capture_output=True,
        check=False,
    )
    if validate_proc.returncode == 0:
        raise AssertionError("validate --require-pinned must fail on needs_pin entries")
    if "needs pin" not in validate_proc.stderr:
        raise AssertionError(
            f"validate --require-pinned output missing reason: {validate_proc.stderr!r}"
        )

    report = pu.watch_lock(lock, fetcher=FakeFetcher({}))
    if report["pending_pin"]["total"] != 1 or report["changed"] or report["errors"]:
        raise AssertionError(f"unexpected pending-pin report: {report!r}")
    paths = write_watch_report(fixture, report)
    outputs = parse_outputs(run_parser(fixture, paths["json"]), "pending")
    if outputs != {"changed": "false", "errors": "false", "pending_pin": "true"}:
        raise AssertionError(f"unexpected pending outputs: {outputs!r}")

    results = run_report_job(fixture, outputs, validate_ok="failure", run_id="401")
    names = [name for name, _, _ in results]
    if names != [
        "Create or update single watch issue",
        "Fail closed on incomplete or unpinned watch",
    ]:
        raise AssertionError(f"unexpected pending report steps: {names!r}")
    if results[0][1] != 0:
        raise AssertionError(f"pending issue creation failed: {results[0][2].stderr}")
    if results[1][1] == 0:
        raise AssertionError("pending pins must fail the run closed")
    state = read_gh_state(fixture)
    if len(state["issues"]) != 1:
        raise AssertionError(f"pending pin did not open one issue: {state['issues']!r}")
    body = state["issues"][0]["body"]
    for needle in (
        "Summary: watch_result=success changed=false errors=false pending_pin=true lock_validate=failure",
        "Lock validation with `--require-pinned`: FAILED",
        "## Pending pins",
        "new-engine",
        "plugins/build-revisions.json",
    ):
        if needle not in body:
            raise AssertionError(f"pending issue body missing {needle!r}: {body[:2000]!r}")
    print("pending-pin: validate --require-pinned, issue notification and fail-closed passed")

    # A fatal watch failure (for example a malformed lock or crash) leaves no
    # summary Markdown or job outputs, but the report job still opens/updates
    # the issue with a failure notice and then fails closed.
    fatal_fixture = make_fixture(tmp_root, "fatal-watch-failure")
    fatal_fixture["workflow"] = workflow
    results = run_report_job(
        fatal_fixture,
        {},
        validate_ok="success",
        watch_result="failure",
        run_id="402",
    )
    names = [name for name, _, _ in results]
    if names != [
        "Create or update single watch issue",
        "Fail closed on incomplete or unpinned watch",
    ]:
        raise AssertionError(f"unexpected fatal-watch steps: {names!r}")
    if results[0][1] != 0:
        raise AssertionError(f"fatal watch issue creation failed: {results[0][2].stderr}")
    if results[1][1] == 0:
        raise AssertionError("fatal watch failure must fail the run closed")
    fatal_state = read_gh_state(fatal_fixture)
    if len(fatal_state["issues"]) != 1:
        raise AssertionError(f"fatal watch failure did not open one issue: {fatal_state!r}")
    fatal_body = fatal_state["issues"][0]["body"]
    for needle in (
        "Plugin upstream watch failed before producing a complete report",
        "watch_result=failure",
        "fatal watch failure",
        "workflow run log",
    ):
        if needle not in fatal_body:
            raise AssertionError(
                f"fatal watch issue body missing {needle!r}: {fatal_body[:2000]!r}"
            )
    print("fatal-watch: missing report still opens issue with failure notice and fails closed")


def main() -> int:
    tmp_root = Path(
        tempfile.mkdtemp(
            prefix="voicego-catalog-watch-workflow-sim-",
            dir=str(vg_tmp.tmp_root()),
        )
    )
    try:
        workflow = load_workflow()
        test_yaml_and_shell_syntax(workflow, tmp_root)
        test_workflow_structure(workflow)
        test_publish_trigger_contract()
        test_watch_parser_fail_closed(tmp_root)
        test_partial_report_other_entries_and_error_issue(tmp_root)
        test_engine_watch_issue_checklist(tmp_root)
        test_clean_run_skips_report_and_closes_stale_issue(tmp_root)
        test_current_lock_tag_entry_is_clean()
        test_pending_pin_fails_closed(tmp_root)
    finally:
        shutil.rmtree(tmp_root, ignore_errors=True)
    print("plugin catalog watch workflow simulation passed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
