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
from typing import Any, Optional

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import pin_voicepack_release as pinner  # noqa: E402

REPO_ROOT = Path(__file__).resolve().parents[1]
VERSION_RE = re.compile(r'^v?(\d+)\.(\d+)\.(\d+)(?:[-+][A-Za-z0-9.-]+)?$')
ENTRY_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")
ARCHIVE_RE = re.compile(r"-linux-(amd64|arm64)\.(?:tar\.gz|tar\.xz)$")
VOICEPACKS_TAG_RE = re.compile(r"^voicepacks-v([0-9]+)$")
ASSET_VERSION_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+$")
SEMVER_RE = re.compile(r"^v?([0-9]+)\.([0-9]+)\.([0-9]+)(?:[-+][A-Za-z0-9.-]+)?$")
DEFAULT_ALLOWLIST_REL = Path("configs") / "data-auto-bump-allowlist.json"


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


def _load_repo_allowlist(
    repo: Path, allowlist_path: Optional[Path]
) -> tuple[dict[str, dict[str, Any]], Optional[Path], Optional[str]]:
    path = allowlist_path
    if path is None:
        candidate = repo / DEFAULT_ALLOWLIST_REL
        if candidate.exists():
            path = candidate
    try:
        allowlist = pinner.load_allowlist(path)
    except pinner.PinError as exc:
        return {}, path, str(exc)
    seen_entries: dict[str, str] = {}
    for engine, cfg in allowlist.items():
        entry_id = cfg["entry_id"]
        if entry_id in seen_entries:
            return {}, path, (
                f"allowlist entry_id {entry_id!r} is used by both "
                f"{seen_entries[entry_id]} and {engine}"
            )
        seen_entries[entry_id] = engine
    return allowlist, path, None


def _data_body(
    engine: str,
    entry_id: str,
    old_ref: str,
    new_ref: str,
    asset_version: str,
    bump: dict[str, Any],
    *,
    infer_asset_version: bool = False,
) -> str:
    lines = [
        f"Automated data-only upstream bump for `{engine}` ({entry_id}).",
        "",
        f"- data release: `{old_ref}` -> `{new_ref}`",
        f"- updated asset version: `{asset_version}`",
        f"- upstream repo: `{bump.get('repo', '')}`",
        "- plugin binary version unchanged (no engine rebuild; data-only update).",
        "- Metadata updated: source URL/revision, build recipe and asset version constants.",
    ]
    if infer_asset_version:
        lines.append(
            "- Snapshot rollover: per-asset versions are read from the verified release "
            "manifest (mixed versions preserved); unchanged archives keep their bytes."
        )
    lines.extend(
        [
            "- Updated by the watch workflow under the data auto-bump allowlist; no signing",
            "  key or catalog publish was used.",
            "",
            "Please review the verified lock/metadata diff and let CI run. Merging to",
            "`main` triggers the targeted catalog publish workflow, which pauses at",
            "the protected `plugin-catalog` environment for signing approval.",
            "",
            "Checklist:",
            "- [ ] pin_voicepack_release verification (manifests/digests allowlist/immutable snapshot) passed in this PR's CI",
            "- [ ] no new asset IDs; removed archives are superseded versions of pinned assets",
            "- [ ] plugin binary version and build-revisions entries unchanged",
            "- [ ] publish plan selects only the affected data group",
        ]
    )
    return "\n".join(lines) + "\n"


def _plan_data_bump(
    *,
    entry: dict[str, Any],
    lock_entry: dict[str, Any],
    engine: str,
    cfg: dict[str, Any],
    allowlist_path: Optional[Path],
    changed_engine_names: set[str],
    report_entries_by_id: dict[str, dict[str, Any]],
) -> tuple[Optional[dict[str, Any]], list[str]]:
    entry_id = lock_entry["id"]
    reasons: list[str] = []
    if entry.get("status") != "ok" or entry.get("skipped") or entry.get("error"):
        return None, [f"incomplete-entry:{entry_id}"]
    if entry.get("locked_tag_missing"):
        return None, [f"locked-tag-missing:{entry_id}"]
    if engine in changed_engine_names:
        return None, [f"engine-changed:{engine}"]
    if lock_entry.get("track_latest") is not True:
        return None, [f"not-track-latest:{entry_id}"]
    if lock_entry.get("asset_watch") != "pinned-only":
        return None, [f"not-pinned-only:{entry_id}"]
    tag_pattern = lock_entry.get("release_tag_pattern")
    if not isinstance(tag_pattern, str) or not tag_pattern:
        return None, [f"missing-release-tag-pattern:{entry_id}"]
    try:
        compiled_pattern = re.compile(tag_pattern)
    except re.error:
        return None, [f"invalid-release-tag-pattern:{entry_id}"]
    old_ref = entry.get("locked_ref")
    new_ref = entry.get("observed_ref")
    if not isinstance(old_ref, str) or not isinstance(new_ref, str):
        return None, [f"missing-refs:{entry_id}"]
    old_match = VOICEPACKS_TAG_RE.fullmatch(old_ref)
    new_match = VOICEPACKS_TAG_RE.fullmatch(new_ref)
    if (
        old_match is None
        or new_match is None
        or int(new_match.group(1)) <= int(old_match.group(1))
    ):
        return None, [f"non-bump-ref:{entry_id}"]
    if (
        compiled_pattern.fullmatch(old_ref) is None
        or compiled_pattern.fullmatch(new_ref) is None
    ):
        return None, [f"release-tag-pattern-mismatch:{entry_id}"]
    if lock_entry.get("repo") != cfg["repo"] or lock_entry.get("build_recipe_id") != cfg["recipe"]:
        return None, [f"allowlist-metadata-mismatch:{entry_id}"]
    lock_engine_entry = cfg.get("engine_lock_entry")
    if lock_engine_entry:
        engine_report = report_entries_by_id.get(lock_engine_entry)
        if engine_report is not None and engine_report.get("changed"):
            return None, [f"engine-changed:{engine}"]
    try:
        pin_cfg = pinner._engine_config(engine, allowlist_path)
    except pinner.PinError as exc:
        return None, [f"allowlist-config-error:{entry_id}:{exc}"]
    if lock_entry.get("license") != pin_cfg.get("license"):
        return None, [f"license-mismatch:{entry_id}"]
    expected_artifacts = lock_entry.get("expected_artifacts")
    if not isinstance(expected_artifacts, list) or not expected_artifacts:
        return None, [f"missing-expected-artifacts:{entry_id}"]
    expected_by_archive: dict[str, str] = {}
    expected_art_by_archive: dict[str, dict[str, Any]] = {}
    expected_ids: list[str] = []
    expected_versions: dict[str, str] = {}
    for art in expected_artifacts:
        if not isinstance(art, dict):
            return None, [f"malformed-expected-artifact:{entry_id}"]
        art_id = art.get("id")
        archive = art.get("archive") or art.get("name")
        if not isinstance(art_id, str) or not isinstance(archive, str) or not archive:
            return None, [f"malformed-expected-artifact:{entry_id}"]
        expected_ids.append(art_id)
        if archive in expected_by_archive:
            return None, [f"duplicate-expected-archive:{entry_id}"]
        expected_by_archive[archive] = art_id
        expected_art_by_archive[archive] = art
        suffix_prefix = art_id + "-"
        version_part = archive[len(suffix_prefix):] if archive.startswith(suffix_prefix) else ""
        version_match = re.fullmatch(r"([0-9]+\.[0-9]+\.[0-9]+)\.tar\.gz", version_part)
        if version_match:
            expected_versions[art_id] = version_match.group(1)
    if sorted(expected_ids) != sorted(cfg["asset_ids"]):
        return None, [f"asset-allowlist-mismatch:{entry_id}"]
    added = entry.get("assets_added") or []
    removed = entry.get("assets_removed") or []
    mutated = entry.get("assets_changed") or []
    if not isinstance(added, list) or not isinstance(removed, list) or not isinstance(mutated, list):
        return None, [f"malformed-asset-lists:{entry_id}"]
    if any(not isinstance(name, str) or not name for name in added + removed + mutated):
        return None, [f"malformed-asset-lists:{entry_id}"]
    if (
        len(added) != len(set(added))
        or len(removed) != len(set(removed))
        or len(mutated) != len(set(mutated))
    ):
        return None, [f"duplicate-asset-lists:{entry_id}"]
    if set(removed) & set(mutated):
        return None, [f"assets-changed:{entry_id}"]

    def validate_mutated(names: list[str]) -> list[str]:
        for name in names:
            if name not in expected_by_archive or name in removed:
                return [f"assets-changed:{entry_id}"]
            expected_url = (
                f"https://github.com/{cfg['repo']}/releases/download/{old_ref}/{name}"
            )
            if expected_art_by_archive[name].get("url") != expected_url:
                return [f"unexpected-asset-url:{entry_id}:{name}"]
        return []

    archive_patterns = []
    for pattern in cfg["archive_patterns"]:
        try:
            archive_patterns.append(re.compile(pattern))
        except re.error as exc:
            return None, [f"invalid-allowlist-pattern:{entry_id}:{exc}"]

    infer_asset_version = False
    if not added:
        # Pinned-only snapshot rollover: unchanged archives keep their names but
        # their per-tag release URLs mutate; replaced archives are removed and
        # hidden new archives (new voice assets) stay invisible to the watcher.
        # The pinner verifies the immutable release manifest, applies the
        # allowlist new-asset policy, and infers per-asset versions.
        if not removed and not mutated:
            return None, [f"no-asset-changes:{entry_id}"]
        if any(name not in expected_by_archive for name in removed):
            return None, [f"unexpected-removed-assets:{entry_id}"]
        bad_mutated = validate_mutated(mutated)
        if bad_mutated:
            return None, bad_mutated
        if (set(removed) | set(mutated)) != set(expected_by_archive):
            return None, [f"incomplete-asset-diff:{entry_id}"]
        for archive in expected_by_archive:
            asset_id = expected_by_archive[archive]
            if expected_versions.get(asset_id) is None:
                return None, [f"unparseable-old-asset-version:{entry_id}"]
        removed_ids = {expected_by_archive[name] for name in removed}
        hint_versions = {
            asset_id: (
                _bump_minor_version(expected_versions[asset_id])
                if asset_id in removed_ids
                else expected_versions[asset_id]
            )
            for asset_id in expected_ids
        }
        asset_version = max(hint_versions.values(), key=parse_semver_tuple)
        infer_asset_version = True
    else:
        bad_mutated = validate_mutated(mutated)
        if bad_mutated:
            return None, bad_mutated
        if any(name not in expected_by_archive for name in removed):
            return None, [f"unexpected-removed-assets:{entry_id}"]
        policy = cfg.get("new_asset_policy")
        if policy is not None and not isinstance(policy, dict):
            return None, [f"allowlist-config-error:{entry_id}:invalid new_asset_policy"]
        added_existing: dict[str, str] = {}
        added_new: dict[str, str] = {}
        seen_added_ids: set[str] = set()
        for name in added:
            if name in expected_by_archive:
                return None, [f"reused-archive-name:{entry_id}"]
            if not any(pattern.fullmatch(name) for pattern in archive_patterns):
                return None, [f"archive-not-allowlisted:{entry_id}:{name}"]
            parsed = re.fullmatch(r"(.+)-([0-9]+\.[0-9]+\.[0-9]+)\.tar\.gz", name)
            if parsed is None:
                return None, [f"archive-not-allowlisted:{entry_id}:{name}"]
            candidate_id, version = parsed.group(1), parsed.group(2)
            matched = []
            for asset_id in cfg["asset_ids"]:
                prefix = asset_id + "-"
                if not name.startswith(prefix):
                    continue
                version_match = re.fullmatch(
                    r"([0-9]+\.[0-9]+\.[0-9]+)\.tar\.gz", name[len(prefix):]
                )
                if version_match:
                    matched.append((asset_id, version_match.group(1)))
            if len(matched) > 1:
                return None, [f"new-or-ambiguous-asset-id:{entry_id}:{name}"]
            if len(matched) == 1:
                asset_id, matched_version = matched[0]
                if asset_id != candidate_id or matched_version != version:
                    return None, [f"new-or-ambiguous-asset-id:{entry_id}:{name}"]
                if asset_id in added_existing:
                    return None, [f"ambiguous-asset-version:{entry_id}"]
                added_existing[asset_id] = version
                seen_added_ids.add(asset_id)
                continue
            # Not an existing asset: only allowlisted new asset IDs starting
            # at the policy's initial version are accepted; everything else
            # fails closed.
            if not isinstance(policy, dict):
                return None, [f"new-or-ambiguous-asset-id:{entry_id}:{name}"]
            id_pattern = policy.get("id_pattern")
            if not isinstance(id_pattern, str) or re.fullmatch(id_pattern, candidate_id) is None:
                return None, [f"new-asset-not-allowlisted:{entry_id}:{name}"]
            if version != policy.get("asset_version"):
                return None, [f"new-asset-initial-version:{entry_id}:{name}"]
            if candidate_id in cfg["asset_ids"] or candidate_id in seen_added_ids:
                return None, [f"ambiguous-asset-version:{entry_id}"]
            added_new[candidate_id] = version
            seen_added_ids.add(candidate_id)
        if added_existing and not removed:
            return None, [f"no-removed-assets:{entry_id}"]
        removed_ids = {expected_by_archive[name] for name in removed}
        if removed_ids != set(added_existing):
            return None, [f"removed-added-asset-mismatch:{entry_id}"]
        for asset_id in sorted(added_existing):
            old_version = expected_versions.get(asset_id)
            if old_version is None:
                return None, [f"unparseable-old-asset-version:{entry_id}"]
            new_version = added_existing[asset_id]
            if parse_semver_tuple(new_version) <= parse_semver_tuple(old_version):
                return None, [f"non-bump-asset-version:{entry_id}"]
        resulting = dict(expected_versions)
        resulting.update(added_existing)
        resulting.update(added_new)
        asset_version = max(resulting.values(), key=parse_semver_tuple)
    bump = {
        "kind": "data",
        "engine": engine,
        "entry_id": entry_id,
        "repo": cfg["repo"],
        "old_ref": old_ref,
        "new_ref": new_ref,
        "observed_commit": entry.get("observed_commit"),
        "old_plugin_version": None,
        "new_plugin_version": None,
        "asset_version": asset_version,
        "infer_asset_version": infer_asset_version,
        "version_file": None,
        "branch": f"auto-bump/{engine}-{new_ref}",
        "title": f"Auto-bump {engine} data to {new_ref}",
        "metadata_file": "scripts/plugin_catalog_metadata.py",
        "metadata_constants": dict(cfg["metadata_constants"]),
        "body": "",
    }
    bump["body"] = _data_body(
        engine,
        entry_id,
        old_ref,
        new_ref,
        asset_version,
        bump,
        infer_asset_version=infer_asset_version,
    )
    return bump, []


def _bump_minor_version(version: str) -> str:
    major, minor, _patch = parse_semver_tuple(version)
    return f"{major}.{minor + 1}.0"


def parse_semver_tuple(version: str) -> tuple[int, int, int]:
    match = re.fullmatch(r"([0-9]+)\.([0-9]+)\.([0-9]+)", version)
    if not match:
        raise BumpError(f"invalid semantic version {version!r}")
    return tuple(int(part) for part in match.groups())  # type: ignore[return-value]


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
    allowlist_path: Optional[Path] = None,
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
    lock_by_id: dict[str, dict[str, Any]] = {}
    for item in lock.get("entries", []):
        if isinstance(item, dict) and isinstance(item.get("id"), str):
            lock_by_id[item["id"]] = item
    report_entries_by_id = {
        item["id"]: item
        for item in entries
        if isinstance(item, dict) and isinstance(item.get("id"), str)
    }
    allowlist, resolved_allowlist_path, allowlist_error = _load_repo_allowlist(
        repo, allowlist_path
    )
    allowlist_entries = {
        cfg["entry_id"]: (engine, cfg) for engine, cfg in allowlist.items()
    }
    changed = [entry for entry in entries if isinstance(entry, dict) and entry.get("changed")]
    if not changed:
        reasons.append("no-changed-entries")
    changed_engine_names = {
        (lock_by_id[eid].get("engine") or {}).get("name")
        for eid in report_entries_by_id
        if eid in lock_by_id
        and lock_by_id[eid].get("kind") == "engine"
        and report_entries_by_id[eid].get("changed")
    }
    bumps: list[dict[str, Any]] = []
    for entry in changed:
        entry_id = entry.get("id")
        if not isinstance(entry_id, str) or entry_id not in lock_by_id:
            reasons.append(f"unsupported-entry:{entry_id}")
            continue
        lock_entry = lock_by_id[entry_id]
        lock_kind = lock_entry.get("kind")
        if lock_kind == "engine":
            if entry.get("kind") != "engine":
                reasons.append(f"not-engine:{entry_id}")
                continue
            if entry_id not in engine_entries:
                reasons.append(f"unsupported-entry:{entry_id}")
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
                "kind": "engine",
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
        elif lock_kind == "data":
            if entry.get("kind") != "data":
                reasons.append(f"not-data:{entry_id}")
                continue
            if allowlist_error is not None:
                reasons.append(f"allowlist-error:{entry_id}:{allowlist_error}")
                continue
            if entry_id not in allowlist_entries:
                reasons.append(f"data-entry-not-allowlisted:{entry_id}")
                continue
            engine, cfg = allowlist_entries[entry_id]
            data_bump, data_reasons = _plan_data_bump(
                entry=entry,
                lock_entry=lock_entry,
                engine=engine,
                cfg=cfg,
                allowlist_path=resolved_allowlist_path,
                changed_engine_names=changed_engine_names,
                report_entries_by_id=report_entries_by_id,
            )
            if data_bump is None:
                reasons.extend(data_reasons)
                continue
            bumps.append(data_bump)
        else:
            reasons.append(f"unsupported-entry:{entry_id}")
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


def _update_metadata_constants(
    path: Path,
    mapping: dict[str, str],
    values: dict[str, str],
) -> None:
    if path.is_symlink() or not path.is_file():
        raise BumpError(f"metadata file is not a regular file: {path}")
    text = path.read_text(encoding="utf-8")
    for semantic in sorted(mapping):
        if semantic not in values:
            continue
        const = mapping[semantic]
        if not isinstance(const, str) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", const):
            raise BumpError(f"invalid metadata constant name {const!r}")
        pattern = re.compile(
            r"(?m)^" + re.escape(const) + r"[ \t]*=[ \t]*(?:\"[^\"\n]*\"|\(\s*\"[^\"\n]*\"\s*\))[ \t]*$"
        )
        matches = list(pattern.finditer(text))
        if len(matches) != 1:
            raise BumpError(
                f"expected exactly one {const} assignment in {path}, found {len(matches)}"
            )
        match = matches[0]
        replacement = f"{const} = {json.dumps(values[semantic])}"
        text = text[: match.start()] + replacement + text[match.end() :]
    path.write_text(text, encoding="utf-8")


def _update_metadata_version_map(
    path: Path, const: str, versions: dict[str, str]
) -> None:
    if path.is_symlink() or not path.is_file():
        raise BumpError(f"metadata file is not a regular file: {path}")
    if not isinstance(const, str) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", const):
        raise BumpError(f"invalid metadata version map constant {const!r}")
    text = path.read_text(encoding="utf-8")
    pattern = re.compile(
        r"(?ms)^"
        + re.escape(const)
        + r"[ \t]*:[ \t]*dict\[str,[ \t]*str\][ \t]*=[ \t]*\{\n.*?^\}[ \t]*\n?"
    )
    matches = list(pattern.finditer(text))
    if len(matches) != 1:
        raise BumpError(
            f"expected exactly one {const} mapping in {path}, found {len(matches)}"
        )
    lines = [f"{const}: dict[str, str] = {{"]
    for asset_id in sorted(versions):
        version = versions[asset_id]
        if not isinstance(version, str) or ASSET_VERSION_RE.fullmatch(version) is None:
            raise BumpError(f"invalid asset version {version!r} for {asset_id}")
        lines.append(f"    {json.dumps(asset_id)}: {json.dumps(version)},")
    lines.append("}")
    replacement = "\n".join(lines) + "\n"
    match = matches[0]
    text = text[: match.start()] + replacement + text[match.end() :]
    path.write_text(text, encoding="utf-8")


def _update_metadata_voice_list(
    path: Path, const: str, pairs: dict[str, str]
) -> None:
    if path.is_symlink() or not path.is_file():
        raise BumpError(f"metadata file is not a regular file: {path}")
    if not isinstance(const, str) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", const):
        raise BumpError(f"invalid metadata voice list constant {const!r}")
    if not pairs:
        return
    text = path.read_text(encoding="utf-8")
    pattern = re.compile(
        r"(?ms)^"
        + re.escape(const)
        + r"[ \t]*:[ \t]*list\[tuple\[str,[ \t]*str\]\][ \t]*=[ \t]*\[\n(.*?)^\][ \t]*\n?"
    )
    matches = list(pattern.finditer(text))
    if len(matches) != 1:
        raise BumpError(
            f"expected exactly one {const} mapping in {path}, found {len(matches)}"
        )
    body = matches[0].group(1)
    existing: dict[str, str] = {}
    parsed_lines = 0
    for line in body.splitlines():
        if not line.strip():
            continue
        line_match = re.fullmatch(r'\s*\("([^"]+)", "([^"]+)"\),\s*', line)
        if line_match is None:
            raise BumpError(f"{const}: unexpected entry format in {path}")
        slug, profile = line_match.group(1), line_match.group(2)
        if slug in existing:
            raise BumpError(f"{const}: duplicate voice slug {slug!r}")
        existing[slug] = profile
        parsed_lines += 1
    if parsed_lines != len([line for line in body.splitlines() if line.strip()]):
        raise BumpError(f"{const}: malformed voice list in {path}")
    profiles = set(existing.values())
    for slug, profile in sorted(pairs.items()):
        if slug in existing:
            if existing[slug] != profile:
                raise BumpError(
                    f"{const}: existing voice {slug!r} profile {existing[slug]!r} "
                    f"!= manifest {profile!r}"
                )
            continue
        if profile in profiles:
            raise BumpError(
                f"{const}: duplicate voice profile {profile!r} for {slug!r}"
            )
        existing[slug] = profile
        profiles.add(profile)
    lines = [f"{const}: list[tuple[str, str]] = ["]
    for slug in sorted(existing):
        lines.append(f"    ({json.dumps(slug)}, {json.dumps(existing[slug])}),")
    lines.append("]")
    replacement = "\n".join(lines) + "\n"
    match = matches[0]
    text = text[: match.start()] + replacement + text[match.end() :]
    path.write_text(text, encoding="utf-8")


def _update_metadata_license_map(
    path: Path, const: str, entries: dict[str, dict[str, str]]
) -> None:
    if path.is_symlink() or not path.is_file():
        raise BumpError(f"metadata file is not a regular file: {path}")
    if not isinstance(const, str) or not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", const):
        raise BumpError(f"invalid metadata license map constant {const!r}")
    if not entries:
        return
    text = path.read_text(encoding="utf-8")
    pattern = re.compile(
        r"(?ms)^"
        + re.escape(const)
        + r"[ \t]*:[ \t]*dict\[str,[ \t]*dict\[str,[ \t]*str\]\][ \t]*=[ \t]*\{\n(.*?)^\}[ \t]*\n?"
    )
    matches = list(pattern.finditer(text))
    if len(matches) != 1:
        raise BumpError(
            f"expected exactly one {const} mapping in {path}, found {len(matches)}"
        )
    body = matches[0].group(1)
    additions = []
    for slug in sorted(entries):
        info = entries[slug]
        if re.search(r'["\']' + re.escape(slug) + r'["\']', body):
            raise BumpError(f"{const}: voice {slug!r} already has license metadata")
        values = {}
        for field in ("license", "license_class", "license_url"):
            value = info.get(field)
            if not isinstance(value, str) or not value:
                raise BumpError(f"{const}.{slug}.{field}: missing value")
            values[field] = value
        additions.append(f"    {json.dumps(slug)}: {{\n")
        for field in ("license", "license_class", "license_url"):
            additions.append(f"        {json.dumps(field)}: {json.dumps(values[field])},\n")
        additions.append("    },\n")
    if not body.endswith("\n"):
        body += "\n"
    replacement = (
        f"{const}: dict[str, dict[str, str]] = {{\n"
        + body
        + "".join(additions)
        + "}\n"
    )
    match = matches[0]
    text = text[: match.start()] + replacement + text[match.end() :]
    path.write_text(text, encoding="utf-8")


def _lock_asset_versions(
    entry: dict[str, Any], cfg: dict[str, Any]
) -> dict[str, str]:
    artifacts = entry.get("expected_artifacts")
    if not isinstance(artifacts, list) or not artifacts:
        raise BumpError(f"{entry.get('id')}: pinned lock has no expected artifacts")
    versions: dict[str, str] = {}
    for art in artifacts:
        if not isinstance(art, dict) or not isinstance(art.get("id"), str):
            raise BumpError(f"{entry.get('id')}: malformed expected artifact")
        asset_id = art["id"]
        archive = art.get("archive")
        if not isinstance(archive, str) or not archive.startswith(asset_id + "-"):
            raise BumpError(f"{entry.get('id')}: bad archive name for {asset_id}")
        match = re.fullmatch(
            r"([0-9]+\.[0-9]+\.[0-9]+)\.tar\.gz", archive[len(asset_id) + 1 :]
        )
        if match is None:
            raise BumpError(f"{entry.get('id')}: cannot parse asset version for {asset_id}")
        versions[asset_id] = match.group(1)
    expected_ids = sorted(cfg.get("asset_ids") or [])
    missing = sorted(set(expected_ids) - set(versions))
    if missing:
        raise BumpError(
            f"{entry.get('id')}: pinned lock is missing allowlisted asset IDs {missing}"
        )
    extras = sorted(set(versions) - set(expected_ids))
    policy = cfg.get("new_asset_policy")
    for asset_id in extras:
        if not isinstance(policy, dict):
            raise BumpError(
                f"{entry.get('id')}: new asset ID {asset_id!r} is not allowlisted"
            )
        if re.fullmatch(str(policy.get("id_pattern")), asset_id) is None:
            raise BumpError(
                f"{entry.get('id')}: new asset ID {asset_id!r} is not allowlisted"
            )
        if versions[asset_id] != policy.get("asset_version"):
            raise BumpError(
                f"{entry.get('id')}: new asset {asset_id!r} must start at "
                f"{policy.get('asset_version')!r}"
            )
    return versions


def _update_allowlist_release(
    path: Path,
    engine: str,
    new_ref: str,
    active_version: str,
    asset_versions: dict[str, str],
) -> None:
    if path.is_symlink() or not path.is_file():
        raise BumpError(f"allowlist config is not a regular file: {path}")
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise BumpError(f"cannot read allowlist config {path}: {exc}") from exc
    engines = doc.get("engines") if isinstance(doc, dict) else None
    if not isinstance(engines, dict) or not isinstance(engines.get(engine), dict):
        raise BumpError(f"allowlist config {path} has no {engine!r} entry")
    engines[engine]["tag"] = new_ref
    engines[engine]["version"] = active_version
    if "asset_versions" in engines[engine]:
        engines[engine]["asset_ids"] = sorted(asset_versions)
        engines[engine]["asset_versions"] = dict(sorted(asset_versions.items()))
    path.write_text(
        json.dumps(doc, indent=2, sort_keys=True, ensure_ascii=False) + "\n",
        encoding="utf-8",
    )


def _update_new_voice_metadata(
    metadata_path: Path,
    *,
    engine: str,
    cfg: dict[str, Any],
    asset_versions: dict[str, str],
    new_asset_ids: list[str],
    release_dir: Path,
    tag: str,
) -> None:
    if not new_asset_ids:
        return
    policy = cfg.get("new_asset_policy")
    if not isinstance(policy, dict):
        raise BumpError(
            f"{engine}: new asset IDs {new_asset_ids} are not allowlisted"
        )
    voice_const = policy.get("voice_list_constant")
    license_const = policy.get("license_map_constant")
    if voice_const is None and license_const is None:
        return
    if not isinstance(voice_const, str) or not isinstance(license_const, str):
        raise BumpError(
            f"{engine}: new_asset_policy must set voice_list_constant and "
            "license_map_constant together"
        )
    prefix = policy.get("install_path_prefix")
    id_prefix = policy.get("asset_id_prefix")
    if not isinstance(prefix, str) or not prefix:
        raise BumpError(f"{engine}: new_asset_policy.install_path_prefix is required")
    if not isinstance(id_prefix, str) or not id_prefix:
        raise BumpError(f"{engine}: new_asset_policy.asset_id_prefix is required")
    active_version = max(asset_versions.values(), key=parse_semver_tuple)
    raw_assets = pinner.release_manifest_assets(
        engine, release_dir, tag, active_version, cfg=cfg
    )
    by_asset_id = {
        str(asset.get("asset_id")): asset
        for asset in raw_assets
        if isinstance(asset, dict) and isinstance(asset.get("asset_id"), str)
    }
    voice_entries: dict[str, str] = {}
    license_entries: dict[str, dict[str, str]] = {}
    for asset_id in sorted(new_asset_ids):
        raw = by_asset_id.get(asset_id)
        if raw is None:
            raise BumpError(
                f"{engine}: release manifest has no metadata for new asset {asset_id!r}"
            )
        version = asset_versions.get(asset_id)
        archive = raw.get("archive")
        if not isinstance(version, str) or not isinstance(archive, str):
            raise BumpError(f"{engine}: malformed release metadata for {asset_id!r}")
        pinner._validate_new_asset(raw, asset_id, version, archive, cfg)
        install_path = raw.get("install_path")
        if not isinstance(install_path, str) or not install_path.startswith(prefix):
            raise BumpError(
                f"{engine}: new asset {asset_id!r} install_path {install_path!r} "
                f"is not under {prefix!r}"
            )
        slug = install_path[len(prefix):]
        if asset_id != id_prefix + slug:
            raise BumpError(
                f"{engine}: new asset {asset_id!r} does not match {id_prefix!r} + {slug!r}"
            )
        profile = raw.get("voice")
        if not isinstance(profile, str) or not profile:
            raise BumpError(f"{engine}: new asset {asset_id!r} has no voice profile")
        voice_entries[slug] = profile
        license_entries[slug] = {
            "license": str(raw.get("license")),
            "license_class": str(raw.get("license_class")),
            "license_url": str(raw.get("license_url")),
        }
    _update_metadata_voice_list(metadata_path, voice_const, voice_entries)
    _update_metadata_license_map(metadata_path, license_const, license_entries)


def _apply_data_bump(
    *,
    bump: dict[str, Any],
    repo: Path,
    dry_run: bool,
    allowlist_path: Optional[Path] = None,
    release_dir: Optional[Path] = None,
) -> dict[str, Any]:
    engine = bump.get("engine")
    entry_id = bump.get("entry_id")
    if not isinstance(engine, str) or not ENTRY_RE.fullmatch(engine):
        raise BumpError(f"invalid engine name {engine!r}")
    if not isinstance(entry_id, str):
        raise BumpError("data bump plan has no entry_id")
    new_ref = bump.get("new_ref")
    asset_version = bump.get("asset_version")
    infer_asset_version = bool(bump.get("infer_asset_version"))
    if not isinstance(new_ref, str) or VOICEPACKS_TAG_RE.fullmatch(new_ref) is None:
        raise BumpError(f"invalid data release ref {new_ref!r}")
    if asset_version is None and infer_asset_version:
        asset_version = ""
    elif (
        not isinstance(asset_version, str)
        or ASSET_VERSION_RE.fullmatch(asset_version) is None
    ):
        raise BumpError(f"invalid asset version {asset_version!r}")
    resolved_allowlist = allowlist_path
    if resolved_allowlist is None:
        candidate = repo / DEFAULT_ALLOWLIST_REL
        if candidate.exists():
            resolved_allowlist = candidate
    if resolved_allowlist is None or not resolved_allowlist.exists():
        raise BumpError("data auto-bump allowlist config is missing")
    cfg = pinner._engine_config(engine, resolved_allowlist)
    if cfg.get("entry_id") != entry_id:
        raise BumpError(
            f"allowlist entry for {engine} is {cfg.get('entry_id')!r}, expected {entry_id!r}"
        )
    lock_path = repo / "plugins" / "upstreams.lock.json"
    lock = json.loads(lock_path.read_text(encoding="utf-8"))
    old_entry = None
    for item in lock.get("entries", []):
        if isinstance(item, dict) and item.get("id") == entry_id:
            old_entry = item
            break
    if old_entry is None or old_entry.get("kind") != "data":
        raise BumpError(f"lock entry {entry_id!r} is not a data entry")
    old_protected = pinner._protected_entry_fields(old_entry)
    old_ids = sorted(
        str(art.get("id"))
        for art in old_entry.get("expected_artifacts", [])
        if isinstance(art, dict) and isinstance(art.get("id"), str)
    )
    if old_ids != sorted(cfg.get("asset_ids", [])):
        raise BumpError(
            f"{entry_id}: lock asset IDs {old_ids} != allowlist {sorted(cfg.get('asset_ids', []))}"
        )
    metadata_path = repo / bump.get("metadata_file", "scripts/plugin_catalog_metadata.py")
    if metadata_path.is_symlink() or not metadata_path.is_file():
        raise BumpError(f"metadata file is not a regular file: {metadata_path}")
    mapping = cfg.get("metadata_constants") or {}
    values = {
        "source_url": f"https://github.com/{cfg['repo']}/releases/tag/{new_ref}",
        "source_revision": new_ref,
        "build_recipe": cfg["recipe"],
        "asset_version": asset_version,
    }
    pin_cmd = [
        sys.executable,
        "-B",
        str(repo / "scripts" / "pin_voicepack_release.py"),
        "--engine",
        engine,
        "--tag",
        new_ref,
        "--lock",
        str(lock_path),
        "--work-dir",
        str(repo / "build" / "auto-bump" / engine),
        "--allowlist",
        str(resolved_allowlist),
        "--allow-release-change",
        "--write-lock",
    ]
    if not infer_asset_version:
        pin_cmd.extend(["--version", asset_version])
    if release_dir is not None:
        pin_cmd.extend(["--release-dir", str(release_dir)])
    summary = {
        "kind": "data",
        "engine": engine,
        "entry_id": entry_id,
        "branch": bump.get("branch"),
        "title": bump.get("title"),
        "body": bump.get("body"),
        "version_file": None,
        "metadata_file": str(metadata_path.relative_to(repo)),
        "old_plugin_version": None,
        "new_plugin_version": None,
        "old_ref": bump.get("old_ref"),
        "new_ref": new_ref,
        "asset_version": asset_version,
        "new_asset_ids": [],
        "metadata_updates": values,
        "pin_command": pin_cmd,
        "dry_run": dry_run,
    }
    if dry_run:
        return summary
    old_lock_text = lock_path.read_text(encoding="utf-8")
    old_metadata_text = metadata_path.read_text(encoding="utf-8")
    old_allowlist_text = resolved_allowlist.read_text(encoding="utf-8")
    try:
        proc = subprocess.run(pin_cmd, cwd=repo)
        if proc.returncode != 0:
            raise BumpError(
                f"pin_voicepack_release failed for {engine} {new_ref} (exit {proc.returncode})"
            )
        new_lock = json.loads(lock_path.read_text(encoding="utf-8"))
        new_entry = None
        for item in new_lock.get("entries", []):
            if isinstance(item, dict) and item.get("id") == entry_id:
                new_entry = item
                break
        if new_entry is None:
            raise BumpError(f"pinned lock has no {entry_id!r} entry")
        if pinner._protected_entry_fields(new_entry) != old_protected:
            raise BumpError(
                f"{entry_id}: data update changed protected lock metadata; "
                "manual review is required"
            )
        if new_entry.get("ref") != new_ref:
            raise BumpError(f"{entry_id}: pinned ref {new_entry.get('ref')!r} != {new_ref!r}")
        new_ids = sorted(
            str(art.get("id"))
            for art in new_entry.get("expected_artifacts", [])
            if isinstance(art, dict) and isinstance(art.get("id"), str)
        )
        removed_ids = sorted(set(old_ids) - set(new_ids))
        if removed_ids:
            raise BumpError(
                f"{entry_id}: data update removed asset IDs {removed_ids}; "
                "manual review is required"
            )
        new_asset_ids = sorted(set(new_ids) - set(old_ids))
        asset_versions = _lock_asset_versions(new_entry, cfg)
        active_version = max(asset_versions.values(), key=parse_semver_tuple)
        values["asset_version"] = active_version
        _update_metadata_constants(metadata_path, mapping, values)
        version_map_constant = cfg.get("asset_version_map_constant")
        if version_map_constant:
            _update_metadata_version_map(
                metadata_path, version_map_constant, asset_versions
            )
        resolved_release = (
            Path(release_dir)
            if release_dir is not None
            else repo / "build" / "auto-bump" / engine / engine / new_ref
        )
        _update_new_voice_metadata(
            metadata_path,
            engine=engine,
            cfg=cfg,
            asset_versions=asset_versions,
            new_asset_ids=new_asset_ids,
            release_dir=resolved_release,
            tag=new_ref,
        )
        _update_allowlist_release(
            resolved_allowlist, engine, new_ref, active_version, asset_versions
        )
        summary["asset_version"] = active_version
        summary["new_asset_ids"] = new_asset_ids
        summary["metadata_updates"] = dict(values)
        # Engine plugin version files must remain untouched by data-only bumps.
        version_dir = repo / "cmd" / f"voicego-engine-{engine}"
        if version_dir.is_dir():
            _read_plugin_version(repo, engine)
    except Exception:
        lock_path.write_text(old_lock_text, encoding="utf-8")
        metadata_path.write_text(old_metadata_text, encoding="utf-8")
        resolved_allowlist.write_text(old_allowlist_text, encoding="utf-8")
        raise
    return summary


def apply_bump(
    *,
    bump: dict[str, Any],
    repo: Path,
    dry_run: bool,
    allowlist_path: Optional[Path] = None,
    release_dir: Optional[Path] = None,
) -> dict[str, Any]:
    if bump.get("kind") == "data":
        return _apply_data_bump(
            bump=bump,
            repo=repo,
            dry_run=dry_run,
            allowlist_path=allowlist_path,
            release_dir=release_dir,
        )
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
    plan.add_argument("--allowlist", type=Path, default=None)
    apply = sub.add_parser("apply", help="apply one planned bump")
    apply.add_argument("--plan", type=Path, required=True)
    apply.add_argument("--repo", type=Path, default=REPO_ROOT)
    apply.add_argument("--engine", default="")
    apply.add_argument("--entry", default="")
    apply.add_argument("--allowlist", type=Path, default=None)
    apply.add_argument("--release-dir", type=Path, default=None)
    apply.add_argument("--dry-run", action="store_true")
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        if args.command == "plan":
            report = json.loads(args.report.read_text(encoding="utf-8"))
            lock = json.loads(args.lock.read_text(encoding="utf-8"))
            plan = analyze(
                report=report,
                lock=lock,
                repo=args.repo.resolve(),
                allowlist_path=args.allowlist,
            )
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
            if getattr(args, "entry", ""):
                selected = [b for b in bumps if b.get("entry_id") == args.entry]
                if len(selected) != 1:
                    raise BumpError(f"entry {args.entry!r} not found uniquely in plan")
            elif args.engine:
                selected = [b for b in bumps if b.get("engine") == args.engine]
                if len(selected) != 1:
                    raise BumpError(f"engine {args.engine!r} not found uniquely in plan")
            else:
                if len(bumps) != 1:
                    raise BumpError("plan contains multiple bumps; pass --engine")
                selected = bumps
            info = apply_bump(
                bump=selected[0],
                repo=args.repo.resolve(),
                dry_run=args.dry_run,
                allowlist_path=args.allowlist,
                release_dir=getattr(args, "release_dir", None),
            )
            print(json.dumps(info, sort_keys=True))
            return 0
    except (OSError, json.JSONDecodeError, BumpError) as exc:
        print(f"plugin_catalog_bump: {exc}", file=sys.stderr)
        return 2
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
