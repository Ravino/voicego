#!/usr/bin/env python3
"""Map changed monorepo paths to core CI jobs and engine CI matrix rows.

The planner always runs in the CI workflow so the required ``ci-summary``
check never stays Pending because of workflow-level path filters.  It is
deterministic and fail-safe: unknown paths run the core suite, docs-only changes
skip everything, and missing base commits or oversized diffs fall back to the
full core + all-engine matrix.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import Any

ENGINES = (
    "rhvoice",
    "espeak",
    "espeak-ng",
    "piper",
    "piper-streaming",
    "newfon",
    "granit",
    "lumen",
    "vesper",
    "zarya",
    "kadet",
    "largo",
    "tremola",
)

MAX_COMMITS = 1000
MAX_FILES = 3000

DOC_PATTERNS = (
    re.compile(r"^docs/"),
    re.compile(r".*\.md$", re.IGNORECASE),
    re.compile(r"^LICENSE$"),
    re.compile(r"^\.github/ISSUE_TEMPLATE/"),
    re.compile(r"^\.github/PULL_REQUEST_TEMPLATE"),
)

# Shared plugin infrastructure: conservative full engine matrix plus core.
SHARED_ENGINE_PATHS = (
    "go.mod",
    "go.sum",
    "Makefile",
    "pkg/api/",
    "pkg/sdk/",
    "internal/pluginmgr/",
    "internal/plugin/",
    "internal/engine/",
    "scripts/plugin_build_revisions.py",
    "scripts/plugin_catalog_metadata.py",
    "scripts/build_native_bundles_container.sh",
    "scripts/engine_staticlib_audit.py",
    "scripts/elf_audit.py",
    "scripts/resolve_plugin_inputs.py",
    "scripts/plugin_ci_commands.py",
    "scripts/ci_target_plan.py",
    "scripts/smoke_plugin_bundle.sh",
    "scripts/voice_engine_smoke.sh",
    "scripts/lib/",
    "plugins/upstreams.lock.json",
    "plugins/build-revisions.json",
    "contrib/build/smoke-images.lock",
    ".github/workflows/engine-build.yml",
    ".github/workflows/ci.yml",
)

ENGINE_PREFIXES = (
    ("espeak-ng", ("espeak-ng", "espeak_ng")),
    ("piper-streaming", ("piper-streaming", "piper_streaming")),
    ("rhvoice", ("rhvoice",)),
    ("espeak", ("espeak",)),
    ("piper", ("piper",)),
    ("newfon", ("newfon",)),
    ("granit", ("granit",)),
    ("lumen", ("lumen",)),
    ("vesper", ("vesper",)),
    ("zarya", ("zarya",)),
    ("kadet", ("kadet",)),
    ("largo", ("largo",)),
    ("tremola", ("tremola",)),
)


def _is_doc(path: str) -> bool:
    return any(pattern.search(path) for pattern in DOC_PATTERNS)


def _engine_for_path(path: str) -> str | None:
    match = re.match(r"^cmd/voicego-engine-([a-z0-9-]+)/", path)
    if match and match.group(1) in ENGINES:
        return match.group(1)
    match = re.match(r"^packaging/metadata/([a-z0-9-]+)/", path)
    if match and match.group(1) in ENGINES:
        return match.group(1)
    if path.startswith("scripts/"):
        name = path[len("scripts/") :]
        while True:
            stripped = False
            for prefix in ("test_", "build_"):
                if name.startswith(prefix):
                    name = name[len(prefix) :]
                    stripped = True
            if not stripped:
                break
        for engine, prefixes in ENGINE_PREFIXES:
            for prefix in prefixes:
                if re.match(
                    rf"^{re.escape(prefix)}(?:[._-]|$)", name, re.IGNORECASE
                ):
                    return engine
    return None


def _is_shared_engine_path(path: str) -> bool:
    for prefix in SHARED_ENGINE_PATHS:
        if prefix.endswith("/"):
            if path.startswith(prefix):
                return True
        elif path == prefix:
            return True
    return False


def plan_changes(changed_files: list[str]) -> dict[str, Any]:
    files = sorted(
        {
            path.strip().removeprefix("./")
            for path in changed_files
            if path.strip()
        }
    )
    non_docs = [path for path in files if not _is_doc(path)]
    result: dict[str, Any] = {
        "changed_files": len(files),
        "docs_only": bool(files) and not non_docs,
        "fallback_full": False,
        "reason": "mapped",
        "core": False,
        "engines": [],
    }
    if not files:
        # An empty diff (for example an empty push edge case) is not proof that
        # nothing relevant changed; run the core suite conservatively.
        result.update(core=True, reason="empty-diff")
        return _finish(result, changed_files=files)
    if result["docs_only"]:
        result.update(core=False, reason="docs-only")
        return _finish(result, changed_files=files)

    engines: set[str] = set()
    core = False
    for path in non_docs:
        if _is_shared_engine_path(path):
            core = True
            engines.update(ENGINES)
            continue
        engine = _engine_for_path(path)
        if engine is not None:
            engines.add(engine)
            continue
        core = True
    result["core"] = core
    result["engines"] = sorted(engines)
    return _finish(result, changed_files=files)


def _finish(result: dict[str, Any], *, changed_files: list[str]) -> dict[str, Any]:
    engines = sorted(result.get("engines") or [])
    result["engines"] = engines
    result["has_engines"] = bool(engines)
    result["has_core"] = bool(result.get("core"))
    result["engine_matrix"] = {
        "include": [
            {"engine": engine, "arch": "amd64", "runner": "ubuntu-24.04"}
            for engine in engines
        ]
    }
    return result


def full_plan(reason: str) -> dict[str, Any]:
    result: dict[str, Any] = {
        "changed_files": 0,
        "docs_only": False,
        "fallback_full": True,
        "reason": reason,
        "core": True,
        "engines": list(ENGINES),
    }
    return _finish(result, changed_files=[])


def _git(repo: Path, args: list[str]) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["git", *args],
        cwd=repo,
        capture_output=True,
        text=True,
    )


def git_changed_files(repo: Path, base: str, head: str) -> tuple[list[str] | None, str]:
    if not base or set(base) == {"0"}:
        return None, "missing-base"
    if _git(repo, ["cat-file", "-e", f"{base}^{{commit}}"]).returncode != 0:
        return None, "unknown-base"
    merge_base = _git(repo, ["merge-base", base, head])
    if merge_base.returncode != 0 or not merge_base.stdout.strip():
        return None, "missing-merge-base"
    mb = merge_base.stdout.strip()
    count = _git(repo, ["rev-list", "--count", f"{mb}..{head}"])
    if count.returncode != 0:
        return None, "rev-list-failed"
    try:
        commits = int(count.stdout.strip() or "0")
    except ValueError:
        return None, "rev-list-invalid"
    if commits > MAX_COMMITS:
        return None, f"too-many-commits:{commits}"
    diff = _git(repo, ["diff", "--name-only", "-z", mb, head])
    if diff.returncode != 0:
        return None, "diff-failed"
    files = [item for item in diff.stdout.split("\0") if item]
    if len(files) > MAX_FILES:
        return None, f"too-many-files:{len(files)}"
    return files, "git-diff"


def compute_plan(
    *,
    repo: Path | None,
    base: str,
    head: str,
    changed_files: list[str] | None,
    fallback_full: bool,
) -> dict[str, Any]:
    if fallback_full:
        return full_plan("forced-full")
    if changed_files is None:
        if repo is None:
            return full_plan("missing-changed-files")
        files, reason = git_changed_files(repo, base, head)
        if files is None:
            return full_plan(reason)
        return plan_changes(files)
    return plan_changes(changed_files)


def write_github_output(path: Path, plan: dict[str, Any]) -> None:
    values = {
        "core": "true" if plan["core"] else "false",
        "has_engines": "true" if plan["has_engines"] else "false",
        "engines": ",".join(plan["engines"]),
        "docs_only": "true" if plan["docs_only"] else "false",
        "fallback_full": "true" if plan["fallback_full"] else "false",
        "reason": str(plan["reason"]),
        "engine_matrix": json.dumps(plan["engine_matrix"], sort_keys=True),
        "changed_files": str(plan.get("changed_files", 0)),
    }
    lines = [f"{key}={value}\n" for key, value in values.items()]
    with path.open("a", encoding="utf-8") as fh:
        fh.writelines(lines)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    plan = sub.add_parser("plan", help="compute the CI target plan")
    plan.add_argument("--repo", type=Path, default=Path("."))
    plan.add_argument("--base", default="")
    plan.add_argument("--head", default="")
    plan.add_argument("--changed-files", type=Path, default=None)
    plan.add_argument("--fallback-full", action="store_true")
    plan.add_argument("--json-out", type=Path, default=None)
    plan.add_argument("--github-output", type=Path, default=None)
    return parser


def main() -> int:
    args = build_parser().parse_args()
    if args.command != "plan":
        return 2
    changed: list[str] | None = None
    if args.changed_files is not None:
        changed = args.changed_files.read_text(encoding="utf-8").splitlines()
    plan = compute_plan(
        repo=args.repo,
        base=args.base,
        head=args.head,
        changed_files=changed,
        fallback_full=args.fallback_full,
    )
    text = json.dumps(plan, indent=2, sort_keys=True) + "\n"
    if args.json_out is not None:
        args.json_out.parent.mkdir(parents=True, exist_ok=True)
        args.json_out.write_text(text, encoding="utf-8")
    if args.github_output is not None:
        write_github_output(args.github_output, plan)
    sys.stdout.write(text)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
