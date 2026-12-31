#!/usr/bin/env python3
"""Validate and watch tracked upstream pins for the voicego plugin catalog.

``plugins/upstreams.lock.json`` is the read-only source of truth for upstream
sources, models and data used by the plugin catalog (ADR-0019 Phase 4).
This tool never edits the lock, never signs and never auto-discovers pins:

* ``validate --lock PATH [--require-pinned]`` checks schema version 1,
  required fields, safe identifiers, deterministic ordering and semantic
  constraints.  ``--require-pinned`` additionally fails if any entry,
  expected artifact or pinned archive input still has ``needs_pin: true``;
  without it the check succeeds and reports the pending pin count.
* ``watch --lock PATH --out PATH [--summary-md PATH] [--entry ID]...``
  queries the GitHub REST API (or the Debian Sources API for entries with
  ``watched: "debian"``) read-only for each selected entry and writes a
  deterministic JSON diff (array fields sorted, keys sorted, no timestamps).
  Each entry is isolated: an API/parse failure is recorded as
  ``status: "error"`` on that entry and the walk continues, so partial results
  are still written.  The report carries top-level ``changed``, ``errors``
  (count), ``error_entries``, ``pending_pin`` and per-entry results.  Exit
  status is 0 for a completed walk (changed, unchanged, or partial with
  per-entry errors, which the workflow surfaces and fails closed on);
  lock/schema and fatal argument errors are non-zero.

Lock semantics:
* Entries pinned to a GitHub repository watch releases or tags.  Entries with
  ``needs_pin: true`` are deliberately skipped by the watcher until a human
  sets a ref (and commit for tag watches); they are still listed in the
  report's ``pending_pin`` block and fail ``validate --require-pinned``.
* Tag watchers match names against the optional ``tag_pattern`` regular
  expression (default: plain version-like tags such as ``1.52.0`` or
  ``v1.2``; non-version prefixes such as ``android/1.48.15`` are ignored).
  All tag pages are scanned (up to a bounded number) and matching tags are
  ordered by numeric version, never by API order.  When the entry has
  ``commit``, the locked tag ref is resolved (annotated tag objects are
  dereferenced) and compared with the pinned commit; a missing or moved tag
  is reported as changed.
* Release watchers compare ``expected_artifacts`` with upstream release
  assets.  ``asset_watch: "all"`` (default) reports added, removed and mutated
  assets; ``asset_watch: "pinned-only"`` reports only removed or mutated
  pinned artifacts and ignores unrelated extra release assets (for example a
  large shared release used as a superset).  When the entry has ``commit``,
  the locked release tag ref is also resolved and compared with the pinned
  commit.
* Source watchers pinned directly to a commit (``kind: "source"`` with a
  40-hex ``ref`` for a repository without a release tag, such as the main-repo
  ``piper-streaming-source`` entry) resolve ``ref`` through the GitHub commits
  API and compare the observed commit with the locked ``commit`` instead of
  requesting a release/tag endpoint.
* Entries with ``watched: "debian"`` use ``repo: "debian/<source-package>"``
  and watch the Debian Sources API for the newest upstream release prefix
  (for example ``1.48.15+dfsg-4`` -> ``1.48.15``).
* ``artifact_source: "upstream"`` (the default) means ``expected_artifacts``
  are upstream release assets compared by URL basename/size/digest.
  ``artifact_source: "built"`` means they are CI-built catalog outputs: the
  watcher still tracks the upstream source ref/tag, but does not compare the
  declared outputs with upstream release assets.  Built artifacts must either
  carry both ``sha256`` and ``size`` or be explicitly marked ``needs_pin: true``
  with null hashes/sizes (never invent digests).  Each artifact must give a
  ``url`` or an ``archive`` file name; pending artifacts are listed in the
  watch report under ``needs_pin_artifacts``.
* Each entry may declare an optional ``inputs`` array of pinned upstream
  archives (for example RHVoice submodule archives or Debian source tarballs).
  Every input has ``id``, ``repo``, ``commit``, ``target``, ``url``,
  ``sha256`` and ``size``; ``needs_pin: true`` with null digest/size is only
  allowed while acquiring pins.  Targets are safe normalized relative POSIX
  paths, inputs are sorted by ``id`` and pending inputs are reported under
  ``needs_pin_inputs``.

Pure Python 3 stdlib.  The fetcher is injectable for offline unit tests.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path
from typing import Any, Callable, Optional

SCHEMA_VERSION = 1
LOCK_TOP_LEVEL_KEYS = {"schema_version", "entries"}
ENTRY_REQUIRED_KEYS = {
    "id",
    "kind",
    "repo",
    "ref",
    "source_url",
    "license",
    "watched",
    "expected_artifacts",
    "build_recipe_id",
    "notes",
}
ENTRY_OPTIONAL_KEYS = {
    "commit",
    "needs_pin",
    "track_latest",
    "tag_pattern",
    "release_tag_pattern",
    "asset_watch",
    "artifact_source",
    "inputs",
    "engine",
}
ARTIFACT_REQUIRED_KEYS = {"id"}
ARTIFACT_OPTIONAL_KEYS = {"url", "archive", "sha256", "size", "needs_pin"}
ARTIFACT_ENGINE_REQUIRED_KEYS = {"id", "arch", "url", "archive", "sha256", "size"}
ENGINE_OBJECT_KEYS = {
    "name",
    "version",
    "c_abi",
    "header_sha256",
    "supported_arches",
    "min_glibc",
}
ENGINE_C_ABI_KEYS = {"major", "minor"}
INPUT_REQUIRED_KEYS = {"id", "repo", "commit", "target", "url", "sha256", "size"}
INPUT_OPTIONAL_KEYS = {"needs_pin"}
KINDS = ("source", "data", "models", "engine")
ENGINE_ARCHES = ("amd64", "arm64")
ENGINE_SEMVER_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$")
ENGINE_GLIBC_RE = re.compile(r"^[0-9]+\.[0-9]+$")
ARTIFACT_SOURCES = ("upstream", "built")
WATCHED = ("releases", "tags", "debian")
ASSET_WATCH = ("all", "pinned-only")

ID_RE = re.compile(r"^[a-z][a-z0-9._-]{0,63}$")
ARTIFACT_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
REPO_RE = re.compile(
    r"^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$"
)
COMMIT_RE = re.compile(r"^[0-9a-f]{40}$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
ARCHIVE_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$")
INPUT_BASENAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._+%-]{0,255}$")
TARGET_RE = re.compile(r"^[A-Za-z0-9._+-]+(?:/[A-Za-z0-9._+-]+)*$")
TARGET_MAX_LENGTH = 256
DEBIAN_REPO_RE = re.compile(r"^debian/[a-z0-9][a-z0-9+.-]{0,63}$")
DEBIAN_UPSTREAM_RE = re.compile(r"^(\d+(?:\.\d+)+)")
# Matches version-like tags such as ``1.52.0`` or ``v1.2``.  Tags with a
# non-version prefix (for example ``android/1.48.15``) are ignored unless the
# lock entry supplies an explicit ``tag_pattern``.
DEFAULT_TAG_PATTERN = r"^[vV]?[0-9]+(?:\.[0-9]+)*$"
TAG_PATTERN_MAX_LENGTH = 256
TAG_PAGE_SIZE = 100
MAX_TAG_PAGES = 10

DEFAULT_GITHUB_API_URL = "https://api.github.com"
DEFAULT_DEBIAN_API_URL = "https://sources.debian.org/api"
DEFAULT_TOKEN_ENV = "GITHUB_TOKEN"
USER_AGENT = "voicego-plugin-upstreams-watch"
API_VERSION = "2022-11-28"
HTTP_TIMEOUT = 20.0
SUMMARY_MAX_LIST_ITEMS = 10
SUMMARY_MAX_VALUE_LENGTH = 120
SUMMARY_MAX_LENGTH = 60000

FetchFn = Callable[[str, dict[str, str]], Any]


class LockError(RuntimeError):
    """Raised when the lock file cannot be read or parsed."""


class UpstreamError(RuntimeError):
    """Raised when a GitHub API request or response cannot be used."""


class UpstreamNotFoundError(UpstreamError):
    """Raised when a GitHub API resource does not exist (HTTP 404)."""


def _is_https_url(value: Any) -> bool:
    if not isinstance(value, str) or not value:
        return False
    parsed = urllib.parse.urlparse(value)
    return parsed.scheme == "https" and bool(parsed.netloc)


def _basename(url: str) -> str:
    return urllib.parse.urlparse(url).path.rsplit("/", 1)[-1]


def _artifact_name(artifact: dict[str, Any]) -> Optional[str]:
    archive = artifact.get("archive")
    if isinstance(archive, str) and ARCHIVE_RE.match(archive):
        return archive
    url = artifact.get("url")
    if _is_https_url(url):
        base = _basename(url)
        return base or None
    return None


def _validate_artifact(
    raw: Any,
    where: str,
    *,
    built: bool,
    errors: list[str],
    engine: bool = False,
) -> Optional[str]:
    """Validate one expected artifact; return its file name when valid."""
    if not isinstance(raw, dict):
        errors.append(f"{where}: must be an object")
        return None
    keys = set(raw)
    if engine:
        required = ARTIFACT_ENGINE_REQUIRED_KEYS
        optional = set()
        for missing in sorted(required - keys):
            errors.append(f"{where}: missing required field '{missing}'")
        for unknown in sorted(keys - required - optional):
            errors.append(f"{where}: unknown field '{unknown}'")
        arch = raw.get("arch")
        if arch not in ENGINE_ARCHES:
            errors.append(
                f"{where}.arch: must be one of {', '.join(ENGINE_ARCHES)}"
            )
        if raw.get("needs_pin") is not None:
            errors.append(f"{where}.needs_pin: not supported for engine artifacts")
    else:
        required = ARTIFACT_REQUIRED_KEYS
        optional = ARTIFACT_OPTIONAL_KEYS
        for missing in sorted(required - keys):
            errors.append(f"{where}: missing required field '{missing}'")
        for unknown in sorted(keys - required - optional):
            errors.append(f"{where}: unknown field '{unknown}'")
        if "arch" in keys:
            errors.append(f"{where}.arch: only supported for kind='engine' artifacts")

    artifact_id = raw.get("id")
    if not isinstance(artifact_id, str) or not ARTIFACT_ID_RE.match(artifact_id):
        errors.append(f"{where}.id: must match {ARTIFACT_ID_RE.pattern}")

    url = raw.get("url")
    archive = raw.get("archive")
    if url is None and archive is None:
        errors.append(f"{where}: must include 'url' or 'archive'")
    if url is not None and not _is_https_url(url):
        errors.append(f"{where}.url: must be an https URL")
    if archive is not None:
        if (
            not isinstance(archive, str)
            or not ARCHIVE_RE.match(archive)
            or archive in {".", ".."}
        ):
            errors.append(
                f"{where}.archive: must be a safe file name matching {ARCHIVE_RE.pattern}"
            )
    if _is_https_url(url):
        base = _basename(url)
        if not base:
            errors.append(f"{where}.url: must include a file name")
        elif isinstance(archive, str) and archive and archive != base:
            errors.append(f"{where}.archive: must match the url file name '{base}'")

    needs_pin = raw.get("needs_pin", False)
    if "needs_pin" in raw and not isinstance(needs_pin, bool):
        errors.append(f"{where}.needs_pin: must be a boolean")
        needs_pin = False
    if needs_pin and not built:
        errors.append(
            f"{where}.needs_pin: only allowed for artifact_source='built' entries"
        )

    sha = raw.get("sha256")
    size = raw.get("size")
    if needs_pin:
        if sha is not None:
            errors.append(f"{where}.sha256: must be null or omitted when needs_pin is true")
        if size is not None:
            errors.append(f"{where}.size: must be null or omitted when needs_pin is true")
    else:
        if not isinstance(sha, str) or not SHA256_RE.match(sha):
            errors.append(
                f"{where}.sha256: must be 64 lowercase hex characters (or set needs_pin)"
            )
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            errors.append(
                f"{where}.size: must be a positive integer (or set needs_pin)"
            )

    return _artifact_name(raw)


def _validate_input(
    raw: Any, where: str, errors: list[str]
) -> Optional[str]:
    """Validate one pinned archive input; return its target when valid."""
    if not isinstance(raw, dict):
        errors.append(f"{where}: must be an object")
        return None
    keys = set(raw)
    for missing in sorted(INPUT_REQUIRED_KEYS - keys):
        errors.append(f"{where}: missing required field '{missing}'")
    for unknown in sorted(keys - INPUT_REQUIRED_KEYS - INPUT_OPTIONAL_KEYS):
        errors.append(f"{where}: unknown field '{unknown}'")

    input_id = raw.get("id")
    if not isinstance(input_id, str) or not ID_RE.match(input_id):
        errors.append(f"{where}.id: must match {ID_RE.pattern}")

    repo = raw.get("repo")
    if not isinstance(repo, str) or not (
        REPO_RE.match(repo) or DEBIAN_REPO_RE.match(repo)
    ):
        errors.append(
            f"{where}.repo: must be an 'owner/name' GitHub repo or 'debian/<source-package>'"
        )

    commit = raw.get("commit")
    if not isinstance(commit, str) or not COMMIT_RE.match(commit):
        errors.append(f"{where}.commit: must be 40 lowercase hex characters")

    target = raw.get("target")
    target_ok = False
    if not isinstance(target, str) or not target:
        errors.append(f"{where}.target: must be a non-empty relative POSIX path")
    elif len(target) > TARGET_MAX_LENGTH:
        errors.append(
            f"{where}.target: exceeds maximum length {TARGET_MAX_LENGTH}"
        )
    elif (
        target.startswith("/")
        or "\\" in target
        or "\x00" in target
        or not TARGET_RE.match(target)
    ):
        errors.append(
            f"{where}.target: must be a normalized relative POSIX path"
        )
    elif any(part in (".", "..") for part in target.split("/")):
        errors.append(f"{where}.target: must not contain '.' or '..' components")
    else:
        target_ok = True

    url = raw.get("url")
    if not _is_https_url(url):
        errors.append(f"{where}.url: must be an https URL")
    else:
        parsed = urllib.parse.urlparse(url)
        encoded_base = parsed.path.rsplit("/", 1)[-1]
        base = urllib.parse.unquote(encoded_base)
        if not base or not INPUT_BASENAME_RE.match(base):
            errors.append(
                f"{where}.url: archive basename must be a safe non-empty file name"
            )
        elif "/" in base or "\\" in base or "\x00" in base:
            errors.append(f"{where}.url: archive basename is unsafe")

    needs_pin = raw.get("needs_pin", False)
    if "needs_pin" in raw and not isinstance(needs_pin, bool):
        errors.append(f"{where}.needs_pin: must be a boolean")
        needs_pin = False
    sha = raw.get("sha256")
    size = raw.get("size")
    if needs_pin:
        if sha is not None:
            errors.append(
                f"{where}.sha256: must be null or omitted when needs_pin is true"
            )
        if size is not None:
            errors.append(
                f"{where}.size: must be null or omitted when needs_pin is true"
            )
    else:
        if not isinstance(sha, str) or not SHA256_RE.match(sha):
            errors.append(
                f"{where}.sha256: must be 64 lowercase hex characters (or set needs_pin)"
            )
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            errors.append(
                f"{where}.size: must be a positive integer (or set needs_pin)"
            )
    return target if target_ok else None


def _validate_engine_object(raw: Any, where: str, errors: list[str]) -> None:
    if not isinstance(raw, dict):
        errors.append(f"{where}: must be an object")
        return
    keys = set(raw)
    for missing in sorted(ENGINE_OBJECT_KEYS - keys):
        errors.append(f"{where}: missing required field '{missing}'")
    for unknown in sorted(keys - ENGINE_OBJECT_KEYS):
        errors.append(f"{where}: unknown field '{unknown}'")
    name = raw.get("name")
    if not isinstance(name, str) or not ID_RE.match(name):
        errors.append(f"{where}.name: must match {ID_RE.pattern}")
    version = raw.get("version")
    if not isinstance(version, str) or not ENGINE_SEMVER_RE.match(version):
        errors.append(f"{where}.version: must be a semantic version")
    c_abi = raw.get("c_abi")
    if not isinstance(c_abi, dict):
        errors.append(f"{where}.c_abi: must be an object")
    else:
        ckeys = set(c_abi)
        for missing in sorted(ENGINE_C_ABI_KEYS - ckeys):
            errors.append(f"{where}.c_abi: missing required field '{missing}'")
        for unknown in sorted(ckeys - ENGINE_C_ABI_KEYS):
            errors.append(f"{where}.c_abi: unknown field '{unknown}'")
        major = c_abi.get("major")
        minor = c_abi.get("minor")
        if isinstance(major, bool) or not isinstance(major, int) or major < 1:
            errors.append(f"{where}.c_abi.major: must be a positive integer")
        if isinstance(minor, bool) or not isinstance(minor, int) or minor < 0:
            errors.append(f"{where}.c_abi.minor: must be a non-negative integer")
    header = raw.get("header_sha256")
    if not isinstance(header, str) or not SHA256_RE.match(header):
        errors.append(
            f"{where}.header_sha256: must be 64 lowercase hex characters"
        )
    arches = raw.get("supported_arches")
    if not isinstance(arches, list) or not arches:
        errors.append(f"{where}.supported_arches: must be a non-empty list")
    else:
        for idx, arch in enumerate(arches):
            if arch not in ENGINE_ARCHES:
                errors.append(
                    f"{where}.supported_arches[{idx}]: must be one of "
                    f"{', '.join(ENGINE_ARCHES)}"
                )
        if len(arches) != len(set(arches)):
            errors.append(f"{where}.supported_arches: duplicate architecture")
        if arches != sorted(arches):
            errors.append(f"{where}.supported_arches: must be sorted")
    min_glibc = raw.get("min_glibc")
    if not isinstance(min_glibc, str) or not ENGINE_GLIBC_RE.match(min_glibc):
        errors.append(f"{where}.min_glibc: must look like '2.31'")


def _validate_entry(raw: Any, index: int, errors: list[str]) -> None:
    where = f"entries[{index}]"
    if not isinstance(raw, dict):
        errors.append(f"{where}: must be an object")
        return
    if isinstance(raw.get("id"), str):
        where = f"entries[{index}] ({raw['id']})"

    keys = set(raw)
    required = ENTRY_REQUIRED_KEYS
    optional = ENTRY_OPTIONAL_KEYS
    for missing in sorted(required - keys):
        errors.append(f"{where}: missing required field '{missing}'")
    for unknown in sorted(keys - required - optional):
        errors.append(f"{where}: unknown field '{unknown}'")

    entry_id = raw.get("id")
    if not isinstance(entry_id, str) or not ID_RE.match(entry_id):
        errors.append(f"{where}.id: must match {ID_RE.pattern}")
    kind = raw.get("kind")
    if kind not in KINDS:
        errors.append(f"{where}.kind: must be one of {', '.join(KINDS)}")
    watched = raw.get("watched")
    if watched not in WATCHED:
        errors.append(f"{where}.watched: must be one of {', '.join(WATCHED)}")
    repo = raw.get("repo")
    if watched == "debian":
        if not isinstance(repo, str) or not DEBIAN_REPO_RE.match(repo):
            errors.append(
                f"{where}.repo: must be 'debian/<source-package>' for watched='debian'"
            )
    elif not isinstance(repo, str) or not REPO_RE.match(repo):
        errors.append(f"{where}.repo: must be an 'owner/name' GitHub repo")
    if not _is_https_url(raw.get("source_url")):
        errors.append(f"{where}.source_url: must be an https URL")

    license_value = raw.get("license")
    if not isinstance(license_value, str) or not license_value.strip():
        errors.append(f"{where}.license: must be a non-empty string")
    recipe = raw.get("build_recipe_id")
    if not isinstance(recipe, str) or not ID_RE.match(recipe):
        errors.append(f"{where}.build_recipe_id: must match {ID_RE.pattern}")
    if not isinstance(raw.get("notes"), str):
        errors.append(f"{where}.notes: must be a string")

    needs_pin = raw.get("needs_pin", False)
    if "needs_pin" in raw and not isinstance(needs_pin, bool):
        errors.append(f"{where}.needs_pin: must be a boolean")
        needs_pin = False
    artifact_source = raw.get("artifact_source", "upstream")
    if artifact_source not in ARTIFACT_SOURCES:
        errors.append(
            f"{where}.artifact_source: must be one of {', '.join(ARTIFACT_SOURCES)}"
        )
        artifact_source = "upstream"
    track_latest = raw.get("track_latest", True)
    if "track_latest" in raw and not isinstance(track_latest, bool):
        errors.append(f"{where}.track_latest: must be a boolean")
        track_latest = True
    if not track_latest and watched != "releases":
        errors.append(
            f"{where}.track_latest: false is only supported with watched='releases'"
        )
    tag_pattern = raw.get("tag_pattern")
    if tag_pattern is not None:
        if watched != "tags":
            errors.append(
                f"{where}.tag_pattern: only supported with watched='tags'"
            )
        if (
            not isinstance(tag_pattern, str)
            or not tag_pattern
            or len(tag_pattern) > TAG_PATTERN_MAX_LENGTH
        ):
            errors.append(
                f"{where}.tag_pattern: must be a non-empty string of at most "
                f"{TAG_PATTERN_MAX_LENGTH} characters"
            )
        else:
            try:
                re.compile(tag_pattern)
            except re.error as exc:
                errors.append(
                    f"{where}.tag_pattern: invalid regular expression: {exc}"
                )
    release_tag_pattern = raw.get("release_tag_pattern")
    if release_tag_pattern is not None:
        if watched != "releases":
            errors.append(
                f"{where}.release_tag_pattern: only supported with watched='releases'"
            )
        if not track_latest:
            errors.append(
                f"{where}.release_tag_pattern: only supported when track_latest is true"
            )
        if (
            not isinstance(release_tag_pattern, str)
            or not release_tag_pattern
            or len(release_tag_pattern) > TAG_PATTERN_MAX_LENGTH
        ):
            errors.append(
                f"{where}.release_tag_pattern: must be a non-empty string of at most "
                f"{TAG_PATTERN_MAX_LENGTH} characters"
            )
        else:
            try:
                re.compile(release_tag_pattern)
            except re.error as exc:
                errors.append(
                    f"{where}.release_tag_pattern: invalid regular expression: {exc}"
                )
    asset_watch = raw.get("asset_watch", "all")
    if "asset_watch" in raw and not isinstance(asset_watch, str):
        errors.append(f"{where}.asset_watch: must be a string")
        asset_watch = "all"
    if asset_watch not in ASSET_WATCH:
        errors.append(
            f"{where}.asset_watch: must be one of {', '.join(ASSET_WATCH)}"
        )
    if "asset_watch" in raw and watched != "releases":
        errors.append(
            f"{where}.asset_watch: only supported with watched='releases'"
        )
    if (
        "asset_watch" in raw
        and artifact_source != "upstream"
    ):
        errors.append(
            f"{where}.asset_watch: only supported for artifact_source='upstream'"
        )
    if watched == "debian" and "commit" in raw:
        errors.append(f"{where}.commit: not supported with watched='debian'")

    ref = raw.get("ref")
    if needs_pin:
        if ref is not None:
            errors.append(f"{where}.ref: must be null when needs_pin is true")
        if "commit" in raw:
            errors.append(f"{where}.commit: must be omitted when needs_pin is true")
    else:
        if not isinstance(ref, str) or not ref:
            errors.append(
                f"{where}.ref: must be a non-empty tag/release (or set needs_pin)"
            )
        elif ref != ref.strip() or any(ch.isspace() or ord(ch) < 32 for ch in ref):
            errors.append(f"{where}.ref: must not contain whitespace or controls")

    if "commit" in raw:
        commit = raw["commit"]
        if not isinstance(commit, str) or not COMMIT_RE.match(commit):
            errors.append(f"{where}.commit: must be 40 lowercase hex characters")

    if kind == "engine":
        if "engine" not in raw:
            errors.append(f"{where}: kind='engine' requires field 'engine'")
        else:
            _validate_engine_object(raw.get("engine"), f"{where}.engine", errors)
        if "inputs" in raw:
            errors.append(f"{where}.inputs: not supported for kind='engine'")
        if "needs_pin" in raw:
            errors.append(f"{where}.needs_pin: not supported for kind='engine'")
        if watched != "releases":
            errors.append(f"{where}.watched: kind='engine' requires watched='releases'")
        if artifact_source != "upstream":
            errors.append(
                f"{where}.artifact_source: kind='engine' requires artifact_source='upstream'"
            )
        if "commit" not in raw:
            errors.append(f"{where}: kind='engine' requires field 'commit'")
        engine_obj = raw.get("engine") if isinstance(raw.get("engine"), dict) else {}
        version = engine_obj.get("version")
        if isinstance(ref, str) and isinstance(version, str):
            if ref not in (version, "v" + version):
                errors.append(
                    f"{where}.ref: must equal engine.version (optionally prefixed with 'v')"
                )
        source_url = raw.get("source_url")
        repo = raw.get("repo")
        if isinstance(source_url, str) and isinstance(repo, str) and isinstance(ref, str):
            expected_source = f"https://github.com/{repo}/releases/tag/{ref}"
            if source_url != expected_source:
                errors.append(
                    f"{where}.source_url: must be {expected_source!r}"
                )
    elif "engine" in raw:
        errors.append(f"{where}.engine: only supported for kind='engine'")
    if "inputs" in raw:
        inputs = raw.get("inputs")
        if not isinstance(inputs, list):
            errors.append(f"{where}.inputs: must be a list")
        else:
            input_ids: list[str] = []
            input_targets: list[str] = []
            for input_index, input_item in enumerate(inputs):
                input_where = f"{where}.inputs[{input_index}]"
                target = _validate_input(input_item, input_where, errors)
                if isinstance(input_item, dict):
                    item_id = input_item.get("id")
                    if isinstance(item_id, str):
                        input_ids.append(item_id)
                if target:
                    input_targets.append(target)
            if len(input_ids) != len(set(input_ids)):
                errors.append(f"{where}.inputs: duplicate input ids")
            if len(input_targets) != len(set(input_targets)):
                errors.append(f"{where}.inputs: duplicate input targets")
            if input_ids and input_ids != sorted(input_ids):
                errors.append(f"{where}.inputs: must be sorted by id")

    artifacts = raw.get("expected_artifacts")
    if not isinstance(artifacts, list):
        errors.append(f"{where}.expected_artifacts: must be a list")
        return
    if artifact_source == "built" and not artifacts:
        errors.append(
            f"{where}.expected_artifacts: must not be empty for artifact_source='built'"
        )
    if kind == "engine" and not artifacts:
        errors.append(
            f"{where}.expected_artifacts: must not be empty for kind='engine'"
        )
    artifact_ids: list[str] = []
    basenames: list[str] = []
    engine_arches: list[str] = []
    for art_index, artifact in enumerate(artifacts):
        art_where = f"{where}.expected_artifacts[{art_index}]"
        base = _validate_artifact(
            artifact,
            art_where,
            built=artifact_source == "built",
            errors=errors,
            engine=kind == "engine",
        )
        if isinstance(artifact, dict):
            art_id = artifact.get("id")
            if isinstance(art_id, str):
                artifact_ids.append(art_id)
            if base:
                basenames.append(base)
            if kind == "engine":
                arch = artifact.get("arch")
                if isinstance(arch, str) and arch in ENGINE_ARCHES:
                    engine_arches.append(arch)
                url = artifact.get("url")
                archive = artifact.get("archive")
                if (
                    isinstance(url, str)
                    and isinstance(repo, str)
                    and isinstance(ref, str)
                    and isinstance(archive, str)
                ):
                    expected_url = (
                        f"https://github.com/{repo}/releases/download/{ref}/{archive}"
                    )
                    if url != expected_url:
                        errors.append(
                            f"{art_where}.url: must be {expected_url!r}"
                        )
    if kind == "engine":
        if len(engine_arches) != len(set(engine_arches)):
            errors.append(
                f"{where}.expected_artifacts: duplicate architecture"
            )
        engine_obj = raw.get("engine") if isinstance(raw.get("engine"), dict) else {}
        supported = engine_obj.get("supported_arches")
        if isinstance(supported, list):
            expected_arches = sorted(a for a in supported if a in ENGINE_ARCHES)
            if sorted(engine_arches) != expected_arches:
                errors.append(
                    f"{where}.expected_artifacts: architectures must match engine.supported_arches"
                )
    if len(artifact_ids) != len(set(artifact_ids)):
        errors.append(f"{where}.expected_artifacts: duplicate artifact ids")
    if len(basenames) != len(set(basenames)):
        errors.append(f"{where}.expected_artifacts: duplicate artifact file names")
    if artifact_ids and artifact_ids != sorted(artifact_ids):
        errors.append(f"{where}.expected_artifacts: must be sorted by id")


def validate_lock(data: Any) -> list[str]:
    """Return deterministic validation errors for a parsed lock document."""
    errors: list[str] = []
    if not isinstance(data, dict):
        return ["lock: top level must be a JSON object"]
    keys = set(data)
    for missing in sorted(LOCK_TOP_LEVEL_KEYS - keys):
        errors.append(f"lock: missing required field '{missing}'")
    for unknown in sorted(keys - LOCK_TOP_LEVEL_KEYS):
        errors.append(f"lock: unknown field '{unknown}'")
    version = data.get("schema_version")
    if isinstance(version, bool) or version != SCHEMA_VERSION:
        errors.append(f"lock.schema_version: must be integer {SCHEMA_VERSION}")
    entries = data.get("entries")
    if not isinstance(entries, list) or not entries:
        errors.append("lock.entries: must be a non-empty list")
        return errors
    for index, entry in enumerate(entries):
        _validate_entry(entry, index, errors)
    ids = [
        entry["id"]
        for entry in entries
        if isinstance(entry, dict) and isinstance(entry.get("id"), str)
    ]
    if len(ids) != len(set(ids)):
        errors.append("lock.entries: duplicate entry ids")
    if ids and ids != sorted(ids):
        errors.append("lock.entries: entries must be sorted by id")
    return errors


def _reject_duplicate_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    result: dict[str, Any] = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate key '{key}'")
        result[key] = value
    return result


def load_lock(path: Path) -> dict[str, Any]:
    """Read and parse the lock JSON, rejecting duplicate keys."""
    try:
        text = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise LockError(f"{path}: cannot read lock: {exc}") from None
    try:
        data = json.loads(text, object_pairs_hook=_reject_duplicate_keys)
    except (json.JSONDecodeError, ValueError) as exc:
        raise LockError(f"{path}: invalid lock JSON: {exc}") from None
    if not isinstance(data, dict):
        raise LockError(f"{path}: lock top level must be a JSON object")
    return data


AUTH_HEADER_NAMES = frozenset({"authorization", "proxy-authorization"})


def _is_github_host(host: str) -> bool:
    host = host.lower().rstrip(".")
    return host == "github.com" or host.endswith(".github.com")


def _headers_for_url(url: str, headers: dict[str, str]) -> dict[str, str]:
    """Return request headers, keeping credentials for GitHub hosts only."""
    host = (urllib.parse.urlsplit(url).hostname or "").rstrip(".")
    if _is_github_host(host):
        return dict(headers)
    return {
        name: value
        for name, value in headers.items()
        if name.lower() not in AUTH_HEADER_NAMES
    }


def _fetch_json(url: str, headers: dict[str, str]) -> Any:
    request = urllib.request.Request(
        url, headers=_headers_for_url(url, headers), method="GET"
    )
    try:
        with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT) as response:
            body = response.read()
    except urllib.error.HTTPError as exc:
        if exc.code == 404:
            raise UpstreamNotFoundError(
                f"GitHub API HTTP 404 for {url}"
            ) from None
        raise UpstreamError(f"GitHub API HTTP {exc.code} for {url}") from None
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        reason = getattr(exc, "reason", exc)
        raise UpstreamError(f"GitHub API request failed for {url}: {reason}") from None
    try:
        return json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise UpstreamError(f"GitHub API returned invalid JSON for {url}: {exc}") from None


def _request_json(fetcher: FetchFn, url: str, headers: dict[str, str]) -> Any:
    try:
        return fetcher(url, _headers_for_url(url, headers))
    except UpstreamError:
        raise
    except Exception as exc:  # pragma: no cover - defensive wrapper
        raise UpstreamError(f"GitHub API request failed for {url}: {exc}") from None


def _exchange_headers(token: str) -> dict[str, str]:
    headers = {
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": API_VERSION,
        "User-Agent": USER_AGENT,
    }
    if token:
        headers["Authorization"] = f"Bearer {token}"
    return headers


def _normalize_release_assets(raw: Any, url: str) -> list[dict[str, Any]]:
    if not isinstance(raw, list):
        raise UpstreamError(f"GitHub API response for {url}: assets is not a list")
    assets: list[dict[str, Any]] = []
    for index, item in enumerate(raw):
        if not isinstance(item, dict):
            raise UpstreamError(
                f"GitHub API response for {url}: assets[{index}] is not an object"
            )
        name = item.get("name")
        if not isinstance(name, str) or not name:
            raise UpstreamError(
                f"GitHub API response for {url}: assets[{index}].name is missing"
            )
        download_url = item.get("browser_download_url")
        size = item.get("size")
        digest = item.get("digest")
        assets.append(
            {
                "name": name,
                "url": download_url if isinstance(download_url, str) else "",
                "size": size if isinstance(size, int) and not isinstance(size, bool) else None,
                "digest": digest if isinstance(digest, str) else None,
            }
        )
    return assets


def _release_payload_for_latest(
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    encoded_repo: str,
    release_tag_pattern: str,
) -> tuple[str, dict[str, Any]]:
    try:
        pattern = re.compile(release_tag_pattern)
    except re.error as exc:
        raise UpstreamError(
            f"invalid release_tag_pattern {release_tag_pattern!r}: {exc}"
        ) from None
    page = 1
    while True:
        url = f"{base}/repos/{encoded_repo}/releases?per_page=100&page={page}"
        payload = _request_json(fetcher, url, headers)
        if not isinstance(payload, list):
            raise UpstreamError(
                f"GitHub API response for {url}: expected a list of releases"
            )
        for item in payload:
            if not isinstance(item, dict):
                raise UpstreamError(
                    f"GitHub API response for {url}: release entry is not an object"
                )
            if item.get("draft") or item.get("prerelease"):
                continue
            tag = item.get("tag_name")
            if not isinstance(tag, str) or not tag:
                raise UpstreamError(
                    f"GitHub API response for {url}: tag_name is missing"
                )
            if pattern.search(tag):
                return tag, item
        if len(payload) < 100:
            raise UpstreamNotFoundError(
                f"no published release matching {release_tag_pattern!r} for {encoded_repo}"
            )
        page += 1
        if page > 50:
            raise UpstreamError("GitHub releases pagination exceeded safety limit")


def _get_release(
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    repo: str,
    ref: Optional[str],
    *,
    release_tag_pattern: Optional[str] = None,
) -> tuple[str, list[dict[str, Any]]]:
    encoded_repo = urllib.parse.quote(repo, safe="/")
    if ref is None and release_tag_pattern is not None:
        tag, payload = _release_payload_for_latest(
            fetcher, base, headers, encoded_repo, release_tag_pattern
        )
        url = f"{base}/repos/{encoded_repo}/releases/tags/{urllib.parse.quote(tag, safe='')}"
        return tag, _normalize_release_assets(payload.get("assets", []), url)
    if ref is None:
        url = f"{base}/repos/{encoded_repo}/releases/latest"
    else:
        encoded_ref = urllib.parse.quote(ref, safe="")
        url = f"{base}/repos/{encoded_repo}/releases/tags/{encoded_ref}"
    payload = _request_json(fetcher, url, headers)
    if not isinstance(payload, dict):
        raise UpstreamError(f"GitHub API response for {url}: expected an object")
    tag = payload.get("tag_name")
    if not isinstance(tag, str) or not tag:
        raise UpstreamError(f"GitHub API response for {url}: tag_name is missing")
    return tag, _normalize_release_assets(payload.get("assets", []), url)


def _compile_tag_pattern(entry: dict[str, Any]) -> re.Pattern[str]:
    pattern = entry.get("tag_pattern")
    if pattern is None:
        pattern = DEFAULT_TAG_PATTERN
    try:
        return re.compile(pattern)
    except re.error as exc:
        raise UpstreamError(
            f"entry {entry.get('id')!r}: invalid tag_pattern: {exc}"
        ) from None


def _tag_version_key(name: str) -> tuple[tuple[int, ...], str]:
    """Order tags by their numeric version portion, not by API order."""
    match = re.search(r"[0-9]+(?:\.[0-9]+)*", name)
    if not match:
        return ((), name)
    parts = [int(part) for part in match.group(0).split(".")]
    while len(parts) > 1 and parts[-1] == 0:
        parts.pop()
    return (tuple(parts), name)


def _get_latest_tag(
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    repo: str,
    pattern: re.Pattern[str],
) -> tuple[str, Optional[str]]:
    encoded_repo = urllib.parse.quote(repo, safe="/")
    matches: list[tuple[str, Optional[str]]] = []
    last_url = ""
    for page in range(1, MAX_TAG_PAGES + 1):
        url = (
            f"{base}/repos/{encoded_repo}/tags"
            f"?per_page={TAG_PAGE_SIZE}&page={page}"
        )
        last_url = url
        payload = _request_json(fetcher, url, headers)
        if not isinstance(payload, list):
            raise UpstreamError(
                f"GitHub API response for {url}: expected a list"
            )
        for index, item in enumerate(payload):
            if not isinstance(item, dict):
                raise UpstreamError(
                    f"GitHub API response for {url}: tags[{index}] is not an object"
                )
            name = item.get("name")
            if not isinstance(name, str) or not name:
                raise UpstreamError(
                    f"GitHub API response for {url}: tags[{index}] name is missing"
                )
            if not pattern.fullmatch(name):
                continue
            commit = None
            commit_obj = item.get("commit")
            if isinstance(commit_obj, dict) and isinstance(commit_obj.get("sha"), str):
                commit = commit_obj["sha"]
            matches.append((name, commit))
        if len(payload) < TAG_PAGE_SIZE:
            break
    if not matches:
        raise UpstreamError(
            f"GitHub API tags for {repo}: no tag matches pattern "
            f"{pattern.pattern!r} (last URL {last_url})"
        )
    return max(matches, key=lambda item: _tag_version_key(item[0]))


def _get_tag_commit(
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    repo: str,
    ref: str,
) -> str:
    """Resolve the commit a tag ref points at (dereferencing annotated tags)."""
    encoded_repo = urllib.parse.quote(repo, safe="/")
    encoded_ref = urllib.parse.quote(ref, safe="")
    url = f"{base}/repos/{encoded_repo}/git/ref/tags/{encoded_ref}"
    try:
        payload = _request_json(fetcher, url, headers)
    except UpstreamNotFoundError:
        raise UpstreamNotFoundError(
            f"tag ref {ref!r} not found in {repo}"
        ) from None
    if not isinstance(payload, dict):
        raise UpstreamError(f"GitHub API response for {url}: expected an object")
    obj = payload.get("object")
    if not isinstance(obj, dict):
        raise UpstreamError(f"GitHub API response for {url}: object is missing")
    sha = obj.get("sha")
    obj_type = obj.get("type")
    if not isinstance(sha, str) or not COMMIT_RE.match(sha):
        raise UpstreamError(f"GitHub API response for {url}: object.sha is missing")
    if obj_type == "commit":
        return sha
    if obj_type == "tag":
        tag_url = f"{base}/repos/{encoded_repo}/git/tags/{sha}"
        tag_payload = _request_json(fetcher, tag_url, headers)
        inner = (
            tag_payload.get("object") if isinstance(tag_payload, dict) else None
        )
        if (
            isinstance(inner, dict)
            and inner.get("type") == "commit"
            and isinstance(inner.get("sha"), str)
            and COMMIT_RE.match(inner["sha"])
        ):
            return inner["sha"]
        raise UpstreamError(
            f"GitHub API response for {tag_url}: annotated tag does not point at a commit"
        )
    raise UpstreamError(
        f"GitHub API response for {url}: unsupported tag object type {obj_type!r}"
    )


def _is_commit_pinned_source(entry: dict[str, Any]) -> bool:
    """Return true for source entries pinned directly to a commit SHA."""
    if entry.get("kind") != "source":
        return False
    ref = entry.get("ref")
    return isinstance(ref, str) and COMMIT_RE.fullmatch(ref) is not None


def _get_commit(
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    repo: str,
    ref: str,
) -> str:
    """Resolve a commit-pinned source ref and return its commit SHA."""
    encoded_repo = urllib.parse.quote(repo, safe="/")
    encoded_ref = urllib.parse.quote(ref, safe="")
    url = f"{base}/repos/{encoded_repo}/commits/{encoded_ref}"
    try:
        payload = _request_json(fetcher, url, headers)
    except UpstreamNotFoundError:
        raise UpstreamNotFoundError(
            f"commit {ref!r} not found in {repo}"
        ) from None
    if not isinstance(payload, dict):
        raise UpstreamError(f"GitHub API response for {url}: expected an object")
    sha = payload.get("sha")
    if not isinstance(sha, str) or not COMMIT_RE.match(sha):
        raise UpstreamError(f"GitHub API response for {url}: sha is missing")
    if sha != ref:
        raise UpstreamError(
            f"GitHub API response for {url}: sha {sha!r} does not match requested commit"
        )
    return sha


def _expected_name(artifact: dict[str, Any]) -> str:
    name = _artifact_name(artifact)
    if not name:
        raise UpstreamError(
            f"expected artifact {artifact.get('id')!r} has no usable file name"
        )
    return name


def _compare_assets(
    expected: list[dict[str, Any]],
    observed: list[dict[str, Any]],
    *,
    pinned_only: bool = False,
) -> tuple[list[str], list[str], list[str]]:
    expected_by_name = {_expected_name(art): art for art in expected}
    observed_by_name = {asset["name"]: asset for asset in observed}
    added = (
        []
        if pinned_only
        else sorted(set(observed_by_name) - set(expected_by_name))
    )
    removed = sorted(set(expected_by_name) - set(observed_by_name))
    mutated: list[str] = []
    for name in sorted(set(expected_by_name) & set(observed_by_name)):
        want = expected_by_name[name]
        got = observed_by_name[name]
        want_url = want.get("url")
        if want_url and got["url"] and got["url"] != want_url:
            mutated.append(name)
            continue
        if isinstance(want.get("size"), int) and got["size"] is not None:
            if got["size"] != want["size"]:
                mutated.append(name)
                continue
        want_sha = want.get("sha256")
        digest = got["digest"]
        if want_sha and isinstance(digest, str) and digest.lower().startswith("sha256:"):
            if digest.split(":", 1)[1].lower() != want_sha:
                mutated.append(name)
    return added, removed, sorted(mutated)


def _is_engine_sidecar(name: str, expected_archives: set[str]) -> bool:
    """Return True for engine release sidecars of pinned archives."""
    if name.endswith(".sha256") and name[:-7] in expected_archives:
        return True
    suffix = ".manifest.json"
    if name.endswith(suffix):
        stem = name[: -len(suffix)]
        for archive in expected_archives:
            candidate = archive
            for ext in (".tar.gz", ".tar.xz", ".tar.bz2", ".tgz", ".tar", ".zip"):
                if candidate.endswith(ext):
                    candidate = candidate[: -len(ext)]
                    break
            if stem == candidate:
                return True
    return False


def _normalize_debian_version(version: Any, url: str) -> Optional[str]:
    if not isinstance(version, str):
        return None
    match = DEBIAN_UPSTREAM_RE.match(version)
    if not match:
        return None
    return match.group(1)


def _version_key(upstream: str) -> tuple[int, ...]:
    return tuple(int(part) for part in upstream.split("."))


def _get_debian_latest(
    fetcher: FetchFn, base: str, headers: dict[str, str], repo: str
) -> str:
    package = repo.split("/", 1)[1]
    encoded = urllib.parse.quote(package, safe="")
    url = f"{base}/src/{encoded}/"
    payload = _request_json(fetcher, url, headers)
    if not isinstance(payload, dict):
        raise UpstreamError(f"Debian Sources API response for {url}: expected an object")
    versions_raw = payload.get("versions")
    if not isinstance(versions_raw, list):
        raise UpstreamError(
            f"Debian Sources API response for {url}: versions is not a list"
        )
    candidates: dict[str, tuple[int, ...]] = {}
    for item in versions_raw:
        version = item.get("version") if isinstance(item, dict) else item
        upstream = _normalize_debian_version(version, url)
        if upstream:
            candidates[upstream] = _version_key(upstream)
    if not candidates:
        raise UpstreamError(
            f"Debian Sources API response for {url}: no usable upstream versions"
        )
    return max(candidates, key=lambda name: (candidates[name], name))


def _entry_result_base(entry: dict[str, Any]) -> dict[str, Any]:
    locked_ref = entry.get("ref")
    locked_commit = entry.get("commit")
    artifact_source = entry.get("artifact_source", "upstream")
    pending_artifacts = sorted(
        str(artifact["id"])
        for artifact in entry.get("expected_artifacts", [])
        if artifact.get("needs_pin", False)
    )
    pending_inputs = sorted(
        str(input_item["id"])
        for input_item in entry.get("inputs", [])
        if input_item.get("needs_pin", False)
    )
    locked_inputs = [
        {
            "id": input_item["id"],
            "repo": input_item["repo"],
            "commit": input_item["commit"],
            "target": input_item["target"],
            "url": input_item["url"],
            "sha256": input_item.get("sha256"),
            "size": input_item.get("size"),
            "needs_pin": input_item.get("needs_pin", False),
        }
        for input_item in sorted(entry.get("inputs", []), key=lambda item: item["id"])
    ]
    return {
        "id": entry["id"],
        "kind": entry.get("kind", "plugin"),
        "status": "ok",
        "locked_ref": locked_ref,
        "locked_commit": locked_commit,
        "artifact_source": artifact_source,
        "asset_watch": entry.get("asset_watch", "all"),
        "observed_ref": None,
        "observed_commit": None,
        "changed": False,
        "assets_added": [],
        "assets_removed": [],
        "assets_changed": [],
        "needs_pin_artifacts": pending_artifacts,
        "needs_pin_inputs": pending_inputs,
        "inputs": locked_inputs,
    }


def _watch_entry(
    entry: dict[str, Any],
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    *,
    debian_base: str = DEFAULT_DEBIAN_API_URL,
) -> dict[str, Any]:
    result = _entry_result_base(entry)
    if entry.get("needs_pin", False):
        result["status"] = "skipped"
        result["skipped"] = "needs_pin"
        return result

    locked_ref = entry.get("ref")
    locked_commit = entry.get("commit")
    artifact_source = entry.get("artifact_source", "upstream")
    observed_commit: Optional[str] = None
    watched = entry["watched"]
    if watched == "debian":
        observed_ref = _get_debian_latest(fetcher, debian_base, headers, entry["repo"])
        changed = observed_ref != locked_ref
    elif watched == "tags":
        pattern = _compile_tag_pattern(entry)
        observed_ref, observed_commit = _get_latest_tag(
            fetcher, base, headers, entry["repo"], pattern
        )
        locked_ref_commit: Optional[str] = None
        locked_tag_missing = False
        if locked_ref:
            try:
                locked_ref_commit = _get_tag_commit(
                    fetcher, base, headers, entry["repo"], str(locked_ref)
                )
            except UpstreamNotFoundError:
                locked_tag_missing = True
        result["locked_ref_commit"] = locked_ref_commit
        if locked_tag_missing:
            result["locked_tag_missing"] = True
        ref_changed = observed_ref != locked_ref
        commit_changed = bool(
            locked_tag_missing
            or (
                locked_commit
                and locked_ref_commit
                and locked_commit != locked_ref_commit
            )
        )
        if (
            not ref_changed
            and locked_ref_commit
            and observed_commit
            and observed_commit != locked_ref_commit
        ):
            # The tag list and the tag ref disagree; fail closed.
            commit_changed = True
        changed = ref_changed or commit_changed
    elif _is_commit_pinned_source(entry):
        observed_ref = locked_ref
        observed_commit = _get_commit(
            fetcher, base, headers, entry["repo"], str(locked_ref)
        )
        expected_commit = str(locked_commit) if locked_commit else str(locked_ref)
        changed = observed_commit != expected_commit
    else:
        track_latest = entry.get("track_latest", True)
        release_ref = None if track_latest else str(locked_ref)
        release_tag_pattern = entry.get("release_tag_pattern") if track_latest else None
        observed_ref, observed_assets = _get_release(
            fetcher,
            base,
            headers,
            entry["repo"],
            release_ref,
            release_tag_pattern=release_tag_pattern,
        )
        added: list[str] = []
        removed: list[str] = []
        mutated: list[str] = []
        if artifact_source == "upstream":
            expected = [
                artifact
                for artifact in entry["expected_artifacts"]
                if not artifact.get("needs_pin", False)
            ]
            if expected:
                added, removed, mutated = _compare_assets(
                    expected,
                    observed_assets,
                    pinned_only=entry.get("asset_watch", "all") == "pinned-only",
                )
                if entry.get("kind") == "engine":
                    expected_names = {_expected_name(art) for art in expected}
                    added = [
                        name
                        for name in added
                        if not _is_engine_sidecar(name, expected_names)
                    ]
        ref_changed = observed_ref != locked_ref
        commit_changed = False
        if locked_commit:
            try:
                locked_ref_commit = _get_tag_commit(
                    fetcher, base, headers, entry["repo"], str(locked_ref)
                )
            except UpstreamNotFoundError:
                result["locked_tag_missing"] = True
                commit_changed = True
            else:
                result["locked_ref_commit"] = locked_ref_commit
                if not track_latest and observed_ref == locked_ref:
                    observed_commit = locked_ref_commit
                commit_changed = locked_ref_commit != locked_commit
        changed = ref_changed or commit_changed or bool(added or removed or mutated)
        result["assets_added"] = added
        result["assets_removed"] = removed
        result["assets_changed"] = mutated

    result["observed_ref"] = observed_ref
    result["observed_commit"] = observed_commit
    result["changed"] = changed
    return result


def _validate_api_url(api_url: str) -> str:
    base = api_url.rstrip("/")
    if not _is_https_url(base):
        raise UpstreamError(f"GitHub API URL must be https: {api_url!r}")
    return base


def _select_entries(
    lock: dict[str, Any], entry_ids: Optional[list[str]]
) -> list[dict[str, Any]]:
    entries = sorted(lock["entries"], key=lambda entry: entry["id"])
    if not entry_ids:
        return entries
    wanted = set(entry_ids)
    known = {entry["id"] for entry in entries}
    unknown = sorted(wanted - known)
    if unknown:
        raise LockError(f"unknown entry id: {unknown[0]}")
    return [entry for entry in entries if entry["id"] in wanted]


def watch_lock(
    lock: dict[str, Any],
    *,
    api_url: str = DEFAULT_GITHUB_API_URL,
    debian_api_url: str = DEFAULT_DEBIAN_API_URL,
    token: str = "",
    fetcher: Optional[FetchFn] = None,
    entry_ids: Optional[list[str]] = None,
) -> dict[str, Any]:
    """Compare the lock with upstream GitHub/Debian state (read-only).

    Each entry is isolated: an upstream API/parse failure is recorded on that
    entry (``status: "error"``) and does not hide results for other entries.
    """
    errors = validate_lock(lock)
    if errors:
        raise LockError(f"invalid lock: {errors[0]}")
    base = _validate_api_url(api_url)
    debian_base = _validate_api_url(debian_api_url)
    headers = _exchange_headers(token)
    fetch = fetcher if fetcher is not None else _fetch_json
    entries = _select_entries(lock, entry_ids)
    results: list[dict[str, Any]] = []
    for entry in entries:
        try:
            result = _watch_entry(
                entry, fetch, base, headers, debian_base=debian_base
            )
        except UpstreamError as exc:
            result = _entry_result_base(entry)
            result["status"] = "error"
            result["error"] = str(exc)
        except Exception as exc:  # pragma: no cover - defensive isolation
            result = _entry_result_base(entry)
            result["status"] = "error"
            result["error"] = f"unexpected error: {exc}"
        results.append(result)
    error_entries = sorted(
        result["id"] for result in results if result.get("status") == "error"
    )
    return {
        "schema_version": SCHEMA_VERSION,
        "changed": any(result["changed"] for result in results),
        "errors": len(error_entries),
        "error_entries": error_entries,
        "pending_pin": pending_pin_report({"entries": entries}),
        "entries": results,
    }


def render_watch_json(report: dict[str, Any]) -> str:
    """Render the watch report with deterministic key order."""
    return json.dumps(report, indent=2, sort_keys=True, ensure_ascii=False) + "\n"


def _clean_text(value: str) -> str:
    return "".join(
        ch if ord(ch) >= 32 and ord(ch) != 127 else " " for ch in value
    )


def _truncate_text(value: str, limit: int = SUMMARY_MAX_VALUE_LENGTH) -> str:
    if len(value) <= limit:
        return value
    return value[:limit] + "...(truncated)"


def _value_text(value: Any) -> str:
    if isinstance(value, str):
        return value
    return json.dumps(value, ensure_ascii=False)


def _md_code(raw: str) -> str:
    """Render untrusted text as a Markdown inline code span (neutralizes HTML,
    mentions and fences) with a delimiter longer than any backtick run."""
    text = _clean_text(raw)
    max_run = 0
    run = 0
    for ch in text:
        if ch == "`":
            run += 1
            if run > max_run:
                max_run = run
        else:
            run = 0
    fence = "`" * (max_run + 1)
    if text.startswith("`") or text.endswith("`"):
        text = f" {text} "
    return f"{fence}{text}{fence}"


def _md_value(value: Any) -> str:
    return _md_code(_truncate_text(_value_text(value)))


def _md_list(values: list[Any]) -> str:
    if not values:
        return "[]"
    shown = values[:SUMMARY_MAX_LIST_ITEMS]
    payload = json.dumps(
        [_truncate_text(_value_text(value)) for value in shown],
        ensure_ascii=False,
    )
    extra = len(values) - len(shown)
    if extra:
        payload += f" (+{extra} more; see JSON artifact)"
    return _md_code(payload)


def render_summary_md(report: dict[str, Any]) -> str:
    """Render a deterministic, bounded, Markdown-safe watch report summary."""
    pending = report.get("pending_pin", {})
    error_entries = report.get("error_entries", [])
    lines = [
        "# Plugin upstream watch",
        "",
        f"- Changed: {'yes' if report['changed'] else 'no'}",
        f"- Errors: {report.get('errors', len(error_entries))}",
        f"- Pending pins: {pending.get('total', 0)}",
        "",
    ]
    error_rows = [
        entry
        for entry in report.get("entries", [])
        if entry.get("status") == "error"
    ]
    if error_rows:
        lines.extend(["## Errors", ""])
        for entry in error_rows:
            lines.append(
                f"- {_md_value(entry['id'])}: "
                f"{_md_value(entry.get('error', 'unknown error'))}"
            )
        lines.append("")
    if pending.get("total"):
        lines.extend(["## Pending pins", ""])
        for key, label in (
            ("pending_entries", "pending_entries"),
            ("pending_artifacts", "pending_artifacts"),
            ("pending_inputs", "pending_inputs"),
        ):
            items = pending.get(key, [])
            if items:
                lines.append(f"- {label}: {_md_list(items)}")
        lines.append("")
    lines.extend(["## Entries", ""])
    for entry in report.get("entries", []):
        lines.append(f"### {entry['id']}")
        lines.append("")
        lines.append(f"- status: {_md_value(entry.get('status', 'ok'))}")
        if entry.get("kind") == "engine":
            lines.append("- kind: engine")
        lines.append(f"- locked_ref: {_md_value(entry['locked_ref'])}")
        lines.append(f"- observed_ref: {_md_value(entry['observed_ref'])}")
        if entry.get("locked_commit") is not None:
            lines.append(f"- locked_commit: {_md_value(entry['locked_commit'])}")
        if entry.get("observed_commit") is not None:
            lines.append(f"- observed_commit: {_md_value(entry['observed_commit'])}")
        if entry.get("locked_ref_commit") is not None:
            lines.append(
                f"- locked_ref_commit: {_md_value(entry['locked_ref_commit'])}"
            )
        if entry.get("locked_tag_missing"):
            lines.append("- locked_tag_missing: yes")
        if "skipped" in entry:
            lines.append(f"- skipped: {_md_value(entry['skipped'])}")
        if entry.get("error"):
            lines.append(f"- error: {_md_value(entry['error'])}")
        lines.append(f"- changed: {'yes' if entry['changed'] else 'no'}")
        if entry.get("asset_watch", "all") != "all":
            lines.append(f"- asset_watch: {_md_value(entry['asset_watch'])}")
        lines.append(f"- assets_added: {_md_list(entry['assets_added'])}")
        lines.append(f"- assets_removed: {_md_list(entry['assets_removed'])}")
        lines.append(f"- assets_changed: {_md_list(entry['assets_changed'])}")
        lines.append(
            f"- needs_pin_artifacts: {_md_list(entry['needs_pin_artifacts'])}"
        )
        lines.append(
            f"- needs_pin_inputs: {_md_list(entry['needs_pin_inputs'])}"
        )
        if entry.get("inputs"):
            lines.append(f"- inputs: {len(entry['inputs'])}")
        if entry.get("kind") == "engine" and entry.get("changed"):
            lines.extend(
                [
                    "",
                    "Engine bump checklist:",
                    "- Update plugins/upstreams.lock.json engine ref/commit, artifact sha256/size, and engine metadata after auditing the release.",
                    "- Run scripts/pin_engine_release.py --write-lock --write-revisions (or update plugins/build-revisions.json) and review the diff.",
                    "- Run scripts/engine_staticlib_audit.py, resolver tests, and make gate/race.",
                    "- Dispatch the publish workflow manually; the watch workflow is read-only.",
                ]
            )
        lines.append("")
    text = "\n".join(lines).rstrip("\n") + "\n"
    if len(text) > SUMMARY_MAX_LENGTH:
        marker = "\n... (summary truncated; see JSON artifact)\n"
        text = text[: SUMMARY_MAX_LENGTH - len(marker)] + marker
    return text


def pending_pin_report(lock: dict[str, Any]) -> dict[str, Any]:
    """Return entries/artifacts that still require human pinning."""
    pending_entries = sorted(
        entry["id"] for entry in lock.get("entries", []) if entry.get("needs_pin", False)
    )
    pending_artifacts = sorted(
        f"{entry['id']}:{artifact['id']}"
        for entry in lock.get("entries", [])
        for artifact in entry.get("expected_artifacts", [])
        if artifact.get("needs_pin", False)
    )
    pending_inputs = sorted(
        f"{entry['id']}:{input_item['id']}"
        for entry in lock.get("entries", [])
        for input_item in entry.get("inputs", [])
        if input_item.get("needs_pin", False)
    )
    return {
        "pending_entries": pending_entries,
        "pending_artifacts": pending_artifacts,
        "pending_inputs": pending_inputs,
        "total": len(pending_entries) + len(pending_artifacts) + len(pending_inputs),
    }


def _cmd_validate(args: argparse.Namespace) -> int:
    try:
        data = load_lock(Path(args.lock))
    except LockError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    errors = validate_lock(data)
    if errors:
        for error in errors:
            print(f"error: {error}", file=sys.stderr)
        return 1
    pending = pending_pin_report(data)
    if args.require_pinned and pending["total"]:
        for entry_id in pending["pending_entries"]:
            print(f"error: entry needs pin: {entry_id}", file=sys.stderr)
        for artifact_id in pending["pending_artifacts"]:
            print(f"error: artifact needs pin: {artifact_id}", file=sys.stderr)
        for input_id in pending["pending_inputs"]:
            print(f"error: input needs pin: {input_id}", file=sys.stderr)
        return 1
    print(
        f"ok: {args.lock}: schema_version {SCHEMA_VERSION}, "
        f"{len(data['entries'])} entries, "
        f"{pending['total']} needs_pin"
    )
    return 0


def _write_text(path: Path, text: str) -> None:
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")
    except OSError as exc:
        raise UpstreamError(f"cannot write {path}: {exc}") from None


def _cmd_watch(args: argparse.Namespace, fetcher: Optional[FetchFn]) -> int:
    try:
        data = load_lock(Path(args.lock))
    except LockError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    errors = validate_lock(data)
    if errors:
        for error in errors:
            print(f"error: {error}", file=sys.stderr)
        return 1
    token = ""
    if args.token_env:
        token = os.environ.get(args.token_env, "")
    try:
        report = watch_lock(
            data,
            api_url=args.github_api_url,
            debian_api_url=args.debian_api_url,
            token=token,
            fetcher=fetcher,
            entry_ids=args.entry,
        )
        _write_text(Path(args.out), render_watch_json(report))
        if args.summary_md:
            _write_text(Path(args.summary_md), render_summary_md(report))
    except (LockError, UpstreamError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(
        f"ok: {len(report['entries'])} entries, "
        f"changed={'yes' if report['changed'] else 'no'}, "
        f"errors={report['errors']}, "
        f"pending_pin={report['pending_pin']['total']}"
    )
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Validate and watch tracked plugin upstream pins (ADR-0019)."
    )
    subparsers = parser.add_subparsers(dest="command", required=True)

    validate_parser = subparsers.add_parser(
        "validate", help="validate plugins/upstreams.lock.json"
    )
    validate_parser.add_argument("--lock", required=True, help="path to lock JSON")
    validate_parser.add_argument(
        "--require-pinned",
        action="store_true",
        help="fail when any entry or expected artifact still has needs_pin=true",
    )

    watch_parser = subparsers.add_parser(
        "watch",
        help=(
            "query GitHub read-only and emit a deterministic diff "
            "(per-entry errors are recorded, not fatal)"
        ),
    )
    watch_parser.add_argument("--lock", required=True, help="path to lock JSON")
    watch_parser.add_argument("--out", required=True, help="output JSON path")
    watch_parser.add_argument("--summary-md", help="optional Markdown summary path")
    watch_parser.add_argument(
        "--entry",
        action="append",
        help="optional lock entry id to watch (repeatable; default: all entries)",
    )
    watch_parser.add_argument(
        "--github-api-url",
        default=DEFAULT_GITHUB_API_URL,
        help=f"GitHub REST API base URL (default: {DEFAULT_GITHUB_API_URL})",
    )
    watch_parser.add_argument(
        "--debian-api-url",
        default=DEFAULT_DEBIAN_API_URL,
        help=(
            "Debian Sources API base URL "
            f"(default: {DEFAULT_DEBIAN_API_URL})"
        ),
    )
    watch_parser.add_argument(
        "--token-env",
        default=DEFAULT_TOKEN_ENV,
        help=(
            "environment variable holding a read-only GitHub token "
            f"(default: {DEFAULT_TOKEN_ENV}; empty value disables auth)"
        ),
    )
    return parser


def main(argv: Optional[list[str]] = None, *, fetcher: Optional[FetchFn] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    if args.command == "validate":
        return _cmd_validate(args)
    if args.command == "watch":
        return _cmd_watch(args, fetcher)
    parser.error(f"unknown command: {args.command}")
    return 2  # pragma: no cover


if __name__ == "__main__":
    raise SystemExit(main())
