#!/usr/bin/env python3
"""Deterministic, fail-closed auto-bump planner for watched engine releases.

Consumes the read-only upstream watch report, decides whether the changed
engine releases are eligible for an automated pin/version-bump PR, and (in
``apply``) edits the plugin version and runs the existing pin script.

The tool never has signing capability, never publishes a catalog and never
merges a pull request.  Ineligible reports simply produce ``eligible: false``
and reasons so the existing watch issue remains the manual fallback.
"""
from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[1]
VERSION_RE = re.compile(r'^v?(\d+)\.(\d+)\.(\d+)(?:[-+][A-Za-z0-9.-]+)?$')
ENTRY_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")
ARCHIVE_RE = re.compile(r"-linux-(amd64|arm64)\.(?:tar\.gz|tar\.xz)$")


class BumpError(Exception):
    pass


def parse_version(ref: str) -> tuple[int, int, int] | None:
    match = VERSION_RE.fullmatch(ref)
    if not match:
        return None
    return tuple(int(part) for part in match.groups())  # type: ignore[return-value]


def bump_patch(version: str) -> str:
    match = re.fullmatch(r"(\d+)\.(\d+)\.(\d+)", version)
    if not match:
        raise BumpError(f"plugin version {version!r} is not plain semver")
    major, minor, patch = (int(part) for part in match.groups())
    return f"{major}.{minor}.{patch + 1}"


def _engine_entries(lock: dict[str, Any]) -> dict[str, dict[str, Any]]:
    entries = lock.get("entries")
    if not isinstance(entries, list):
        raise BumpError("lock has no entries list")
    result: dict[str, dict[str, Any]] = {}
    for entry in entries:
        if not isinstance(entry, dict) or entry.get("kind") != "engine":
            continue
        engine = (entry.get("engine") or {}).get("name")
        entry_id = entry.get("id")
        if not isinstance(engine, str) or not isinstance(entry_id, str):
            raise BumpError("malformed engine lock entry")
        result[entry_id] = entry
    return result


def _read_plugin_version(repo: Path, engine: str) -> tuple[Path, str]:
    folder = repo / "cmd" / f"voicego-engine-{engine}"
    for name in ("engine.go", "version.go"):
        path = folder / name
        if not path.is_file():
            continue
        text = path.read_text(encoding="utf-8")
        match = re.search(r'pluginVersion\s*=\s*"([^"]+)"', text)
        if match:
            return path, match.group(1)
    raise BumpError(f"cannot locate pluginVersion for engine {engine}")


def _body(
    engine: str,
    entry_id: str,
    old_ref: str,
    new_ref: str,
    old_plugin: str,
    new_plugin: str,
    report_entry: dict[str, Any],
) -> str:
    lines = [
        f"Automated upstream bump for `{engine}` ({entry_id}).",
        "",
        f"- engine release: `{old_ref}` -> `{new_ref}`",
        f"- plugin binary version: `{old_plugin}` -> `{new_plugin}`",
        f"- upstream repo: `{(report_entry.get('repo') or '')}`",
        f"- observed commit: `{(report_entry.get('observed_commit') or 'unknown')}`",
        "- Updated by the watch workflow; no signing key or catalog publish was used.",
        "",
        "Please review the verified lock/version diff and let CI run. Merging to",
        "`main` triggers the targeted catalog publish workflow, which pauses at",
        "the protected `plugin-catalog` environment for signing approval.",
        "",
        "Checklist:",
        "- [ ] pin_engine_release verification and staticlib audit passed in this PR's CI",
        "- [ ] plugin version and build-revisions entries reviewed",
        "- [ ] publish plan selects only the affected engine",
    ]
    return "\n".join(lines) + "\n"


def analyze(
    *,
    report: dict[str, Any],
    lock: dict[str, Any],
    repo: Path,
) -> dict[str, Any]:
    if not isinstance(report, dict) or not isinstance(lock, dict):
        raise BumpError("report and lock must be JSON objects")
    reasons: list[str] = []
    if report.get("changed") is not True:
        reasons.append("no-changes")
    errors = report.get("errors")
    error_entries = report.get("error_entries")
    if (
        isinstance(errors, bool)
        or not isinstance(errors, int)
        or errors != 0
        or not isinstance(error_entries, list)
        or len(error_entries) != 0
    ):
        reasons.append("watch-errors")
    pending = report.get("pending_pin") or {}
    if not isinstance(pending, dict) or pending.get("total") != 0:
        reasons.append("pending-pins")
    entries = report.get("entries")
    if not isinstance(entries, list):
        raise BumpError("report has no entries list")
    engine_entries = _engine_entries(lock)
    changed = [entry for entry in entries if isinstance(entry, dict) and entry.get("changed")]
    if not changed:
        reasons.append("no-changed-entries")
    bumps: list[dict[str, Any]] = []
    for entry in changed:
        entry_id = entry.get("id")
        if not isinstance(entry_id, str) or entry_id not in engine_entries:
            reasons.append(f"unsupported-entry:{entry_id}")
            continue
        if entry.get("kind") != "engine":
            reasons.append(f"not-engine:{entry_id}")
            continue
        if entry.get("status") != "ok" or entry.get("skipped") or entry.get("error"):
            reasons.append(f"incomplete-entry:{entry_id}")
            continue
        if entry.get("locked_tag_missing"):
            reasons.append(f"locked-tag-missing:{entry_id}")
            continue
        if entry.get("assets_changed"):
            reasons.append(f"assets-changed:{entry_id}")
            continue
        lock_entry = engine_entries[entry_id]
        old_ref = entry.get("locked_ref")
        new_ref = entry.get("observed_ref")
        if not isinstance(old_ref, str) or not isinstance(new_ref, str):
            reasons.append(f"missing-refs:{entry_id}")
            continue
        old_version = parse_version(old_ref)
        new_version = parse_version(new_ref)
        if old_version is None or new_version is None or new_version <= old_version:
            reasons.append(f"non-bump-ref:{entry_id}")
            continue
        engine = lock_entry["engine"]["name"]
        if not ENTRY_RE.fullmatch(engine):
            reasons.append(f"bad-engine-name:{entry_id}")
            continue
        supported = [
            arch
            for arch in lock_entry.get("engine", {}).get("supported_arches", [])
            if arch in ("amd64", "arm64")
        ]
        if set(supported) != {"amd64", "arm64"}:
            reasons.append(f"incomplete-supported-arches:{entry_id}")
            continue
        added = entry.get("assets_added") or []
        removed = entry.get("assets_removed") or []
        expected_names = {
            str(artifact.get("archive") or artifact.get("name") or "")
            for artifact in lock_entry.get("expected_artifacts") or []
            if isinstance(artifact, dict)
        }
        if any(name not in expected_names for name in removed):
            reasons.append(f"unexpected-removed-assets:{entry_id}")
            continue
        added_arches = set()
        for name in added:
            if not isinstance(name, str):
                continue
            match = ARCHIVE_RE.search(name)
            if match:
                added_arches.add(match.group(1))
        if added and not {"amd64", "arm64"} <= added_arches:
            reasons.append(f"missing-added-arches:{entry_id}")
            continue
        try:
            version_path, old_plugin = _read_plugin_version(repo, engine)
        except BumpError as exc:
            reasons.append(f"missing-plugin-version:{engine}:{exc}")
            continue
        new_plugin = bump_patch(old_plugin)
        branch = f"auto-bump/{engine}-{new_ref.lstrip('v')}"
        bump = {
            "engine": engine,
            "entry_id": entry_id,
            "repo": lock_entry.get("repo", ""),
            "old_ref": old_ref,
            "new_ref": new_ref,
            "observed_commit": entry.get("observed_commit"),
            "old_plugin_version": old_plugin,
            "new_plugin_version": new_plugin,
            "version_file": str(version_path.relative_to(repo)),
            "branch": branch,
            "title": f"Auto-bump {engine} to {new_ref}",
            "metadata_file": "scripts/plugin_catalog_metadata.py",
            "metadata_provenance_key": engine,
            "body": _body(
                engine,
                entry_id,
                old_ref,
                new_ref,
                old_plugin,
                new_plugin,
                {**entry, "repo": lock_entry.get("repo", "")},
            ),
        }
        bumps.append(bump)
    eligible = not reasons and bool(bumps)
    if eligible and any(not ENTRY_RE.fullmatch(b["engine"]) for b in bumps):
        eligible = False
        reasons.append("bad-engine-name")
    return {
        "schema_version": 1,
        "eligible": eligible,
        "reasons": sorted(set(reasons)),
        "bumps": bumps if eligible else [],
        "changed_entries": sorted(
            str(entry.get("id")) for entry in changed if isinstance(entry, dict)
        ),
    }


def _patch_version(path: Path, old: str, new: str) -> None:
    text = path.read_text(encoding="utf-8")
    pattern = re.compile(r'(pluginVersion\s*=\s*")' + re.escape(old) + r'(")')
    updated, count = pattern.subn(rf"\g<1>{new}\g<2>", text)
    if count != 1:
        raise BumpError(
            f"expected exactly one pluginVersion={old!r} in {path}, found {count}"
        )
    path.write_text(updated, encoding="utf-8")


def _lock_engine_entry(lock: dict[str, Any], entry_id: str) -> dict[str, Any]:
    for entry in lock.get("entries") or []:
        if isinstance(entry, dict) and entry.get("id") == entry_id:
            if entry.get("kind") != "engine" or not isinstance(entry.get("engine"), dict):
                break
            return entry
    raise BumpError(f"lock entry {entry_id!r} is not an engine entry")


def _engine_contract(entry: dict[str, Any]) -> dict[str, Any]:
    engine = entry.get("engine") or {}
    return {
        "header_sha256": engine.get("header_sha256"),
        "c_abi": engine.get("c_abi"),
        "supported_arches": sorted(engine.get("supported_arches") or []),
        "license": entry.get("license"),
    }


def _update_provenance(
    repo: Path,
    engine: str,
    *,
    source_revision: str,
    source_url: str,
) -> Path:
    """Update ENGINE_VERSION_PROVENANCE[engine] after a verified pin bump."""
    if not ENTRY_RE.fullmatch(engine):
        raise BumpError(f"invalid engine name {engine!r}")
    if not re.fullmatch(r"[0-9a-f]{40}", source_revision):
        raise BumpError(f"invalid source revision for provenance: {source_revision!r}")
    if not isinstance(source_url, str) or not source_url.startswith("https://"):
        raise BumpError(f"invalid source url for provenance: {source_url!r}")
    path = repo / "scripts" / "plugin_catalog_metadata.py"
    text = path.read_text(encoding="utf-8")
    marker = "ENGINE_VERSION_PROVENANCE: dict[str, dict[str, str]] = {"
    start = text.find(marker)
    if start == -1:
        raise BumpError("ENGINE_VERSION_PROVENANCE table not found in metadata")
    pattern = re.compile(
        r'(?ms)^(    )"' + re.escape(engine) + r'": \{\n(.*?)^\1\},'
    )
    match = pattern.search(text, start)
    if match is None:
        raise BumpError(f"ENGINE_VERSION_PROVENANCE has no entry for {engine}")
    block = match.group(2)
    block, rev_count = re.subn(
        r'(?m)^(\s*"source_revision":\s*")[^"]*(",)',
        lambda m: m.group(1) + source_revision + m.group(2),
        block,
    )
    block, url_count = re.subn(
        r'(?m)^(\s*"source_url":\s*")[^"]*(",)',
        lambda m: m.group(1) + source_url + m.group(2),
        block,
    )
    if rev_count != 1 or url_count != 1:
        raise BumpError(
            f"ENGINE_VERSION_PROVENANCE[{engine}] has {rev_count} source_revision "
            f"and {url_count} source_url fields (expected one each)"
        )
    updated = (
        text[: match.start()]
        + match.group(1)
        + f'"{engine}": {{\n'
        + block
        + match.group(1)
        + "},"
        + text[match.end() :]
    )
    path.write_text(updated, encoding="utf-8")
    return path


def apply_bump(
    *,
    bump: dict[str, Any],
    repo: Path,
    dry_run: bool,
) -> dict[str, Any]:
    engine = bump["engine"]
    if not ENTRY_RE.fullmatch(engine):
        raise BumpError(f"invalid engine name {engine!r}")
    old = bump["old_plugin_version"]
    new = bump["new_plugin_version"]
    version_path = repo / "cmd" / f"voicego-engine-{engine}"
    version_file = _read_plugin_version(repo, engine)[0]
    if bump.get("version_file") and (repo / bump["version_file"]).resolve() != version_file.resolve():
        raise BumpError("plan version file no longer matches repository state")
    pin_cmd = [
        sys.executable,
        "-B",
        str(repo / "scripts" / "pin_engine_release.py"),
        "--engine",
        engine,
        "--ref",
        bump["new_ref"],
        "--lock",
        str(repo / "plugins" / "upstreams.lock.json"),
        "--revisions",
        str(repo / "plugins" / "build-revisions.json"),
        "--work-dir",
        str(repo / "build" / "auto-bump" / engine),
        "--write-lock",
        "--write-revisions",
    ]
    observed_commit = bump.get("observed_commit")
    if isinstance(observed_commit, str) and re.fullmatch(r"[0-9a-f]{40}", observed_commit):
        pin_cmd.extend(["--commit", observed_commit])
    lock_path = repo / "plugins" / "upstreams.lock.json"
    lock = json.loads(lock_path.read_text(encoding="utf-8"))
    entry_id = bump.get("entry_id")
    if not isinstance(entry_id, str):
        raise BumpError("bump plan has no entry_id")
    old_contract = _engine_contract(_lock_engine_entry(lock, entry_id))
    summary = {
        "engine": engine,
        "branch": bump["branch"],
        "title": bump["title"],
        "body": bump["body"],
        "version_file": str(version_file.relative_to(repo)),
        "metadata_file": bump.get("metadata_file", "scripts/plugin_catalog_metadata.py"),
        "old_plugin_version": old,
        "new_plugin_version": new,
        "metadata_source_revision": bump.get("observed_commit"),
        "metadata_source_url": "",
        "pin_command": pin_cmd,
        "dry_run": dry_run,
    }
    if dry_run:
        return summary
    _patch_version(version_file, old, new)
    proc = subprocess.run(pin_cmd, cwd=repo)
    if proc.returncode != 0:
        raise BumpError(
            f"pin_engine_release failed for {engine} {bump['new_ref']} (exit {proc.returncode})"
        )
    new_lock = json.loads(lock_path.read_text(encoding="utf-8"))
    new_entry = _lock_engine_entry(new_lock, entry_id)
    if _engine_contract(new_entry) != old_contract:
        raise BumpError(
            f"{engine} release changed header/ABI/supported arches/license "
            "metadata; manual review is required instead of auto-bump"
        )
    source_revision = new_entry.get("commit")
    if not isinstance(source_revision, str) or not re.fullmatch(
        r"[0-9a-f]{40}", source_revision
    ):
        source_revision = bump.get("observed_commit")
    if not isinstance(source_revision, str):
        raise BumpError(f"{engine} pin has no 40-hex source revision")
    source_url = new_entry.get("source_url")
    if not isinstance(source_url, str) or not source_url.startswith("https://"):
        source_url = (
            f"https://github.com/{new_entry.get('repo', '')}/releases/tag/{bump['new_ref']}"
        )
    _update_provenance(
        repo,
        engine,
        source_revision=source_revision,
        source_url=source_url,
    )
    summary["metadata_source_revision"] = source_revision
    summary["metadata_source_url"] = source_url
    return summary


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    plan = sub.add_parser("plan", help="analyze a watch report and emit a bump plan")
    plan.add_argument("--report", type=Path, required=True)
    plan.add_argument("--lock", type=Path, required=True)
    plan.add_argument("--repo", type=Path, default=REPO_ROOT)
    plan.add_argument("--out", type=Path, default=None)
    apply = sub.add_parser("apply", help="apply one planned bump")
    apply.add_argument("--plan", type=Path, required=True)
    apply.add_argument("--repo", type=Path, default=REPO_ROOT)
    apply.add_argument("--engine", default="")
    apply.add_argument("--dry-run", action="store_true")
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        if args.command == "plan":
            report = json.loads(args.report.read_text(encoding="utf-8"))
            lock = json.loads(args.lock.read_text(encoding="utf-8"))
            plan = analyze(report=report, lock=lock, repo=args.repo.resolve())
            text = json.dumps(plan, indent=2, sort_keys=True) + "\n"
            if args.out is not None:
                args.out.parent.mkdir(parents=True, exist_ok=True)
                args.out.write_text(text, encoding="utf-8")
            sys.stdout.write(text)
            return 0
        if args.command == "apply":
            plan = json.loads(args.plan.read_text(encoding="utf-8"))
            if not isinstance(plan, dict) or plan.get("eligible") is not True:
                raise BumpError("plan is not eligible")
            bumps = plan.get("bumps")
            if not isinstance(bumps, list) or not bumps:
                raise BumpError("plan contains no bumps")
            if args.engine:
                selected = [b for b in bumps if b.get("engine") == args.engine]
                if len(selected) != 1:
                    raise BumpError(f"engine {args.engine!r} not found uniquely in plan")
            else:
                if len(bumps) != 1:
                    raise BumpError("plan contains multiple bumps; pass --engine")
                selected = bumps
            info = apply_bump(
                bump=selected[0], repo=args.repo.resolve(), dry_run=args.dry_run
            )
            print(json.dumps(info, sort_keys=True))
            return 0
    except (OSError, json.JSONDecodeError, BumpError) as exc:
        print(f"plugin_catalog_bump: {exc}", file=sys.stderr)
        return 2
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
