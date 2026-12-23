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
* ``watch --lock PATH --out PATH [--summary-md PATH]`` queries the GitHub REST
  API (or the Debian Sources API for entries with ``watched: "debian"``)
  read-only for each pinned entry and writes a deterministic JSON diff (array
  fields sorted, keys sorted, no timestamps).  Exit status is 0 on a successful
  check even when upstream changed; API/parse/lock errors are non-zero.

Lock semantics:
* Entries pinned to a GitHub repository watch releases or tags.  Entries with
  ``needs_pin: true`` are deliberately skipped by the watcher until a human
  sets a ref (and commit for tag watches).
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
    "artifact_source",
    "inputs",
}
ARTIFACT_REQUIRED_KEYS = {"id"}
ARTIFACT_OPTIONAL_KEYS = {"url", "archive", "sha256", "size", "needs_pin"}
INPUT_REQUIRED_KEYS = {"id", "repo", "commit", "target", "url", "sha256", "size"}
INPUT_OPTIONAL_KEYS = {"needs_pin"}
KINDS = ("source", "data", "models")
ARTIFACT_SOURCES = ("upstream", "built")
WATCHED = ("releases", "tags", "debian")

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

DEFAULT_GITHUB_API_URL = "https://api.github.com"
DEFAULT_DEBIAN_API_URL = "https://sources.debian.org/api"
DEFAULT_TOKEN_ENV = "GITHUB_TOKEN"
USER_AGENT = "voicego-plugin-upstreams-watch"
API_VERSION = "2022-11-28"
HTTP_TIMEOUT = 20.0

FetchFn = Callable[[str, dict[str, str]], Any]


class LockError(RuntimeError):
    """Raised when the lock file cannot be read or parsed."""


class UpstreamError(RuntimeError):
    """Raised when a GitHub API request or response cannot be used."""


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
    raw: Any, where: str, *, built: bool, errors: list[str]
) -> Optional[str]:
    """Validate one expected artifact; return its file name when valid."""
    if not isinstance(raw, dict):
        errors.append(f"{where}: must be an object")
        return None
    keys = set(raw)
    required = ARTIFACT_REQUIRED_KEYS
    optional = ARTIFACT_OPTIONAL_KEYS
    for missing in sorted(required - keys):
        errors.append(f"{where}: missing required field '{missing}'")
    for unknown in sorted(keys - required - optional):
        errors.append(f"{where}: unknown field '{unknown}'")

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
    artifact_ids: list[str] = []
    basenames: list[str] = []
    for art_index, artifact in enumerate(artifacts):
        art_where = f"{where}.expected_artifacts[{art_index}]"
        base = _validate_artifact(
            artifact, art_where, built=artifact_source == "built", errors=errors
        )
        if isinstance(artifact, dict):
            art_id = artifact.get("id")
            if isinstance(art_id, str):
                artifact_ids.append(art_id)
            if base:
                basenames.append(base)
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


def _fetch_json(url: str, headers: dict[str, str]) -> Any:
    request = urllib.request.Request(url, headers=headers, method="GET")
    try:
        with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT) as response:
            body = response.read()
    except urllib.error.HTTPError as exc:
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
        return fetcher(url, headers)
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


def _get_release(
    fetcher: FetchFn, base: str, headers: dict[str, str], repo: str, ref: Optional[str]
) -> tuple[str, list[dict[str, Any]]]:
    encoded_repo = urllib.parse.quote(repo, safe="/")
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


def _get_latest_tag(
    fetcher: FetchFn, base: str, headers: dict[str, str], repo: str
) -> tuple[str, Optional[str]]:
    encoded_repo = urllib.parse.quote(repo, safe="/")
    url = f"{base}/repos/{encoded_repo}/tags?per_page=1"
    payload = _request_json(fetcher, url, headers)
    if not isinstance(payload, list) or not payload:
        raise UpstreamError(f"GitHub API response for {url}: expected a non-empty list")
    first = payload[0]
    if not isinstance(first, dict):
        raise UpstreamError(f"GitHub API response for {url}: tag entry is not an object")
    name = first.get("name")
    if not isinstance(name, str) or not name:
        raise UpstreamError(f"GitHub API response for {url}: tag name is missing")
    commit = None
    commit_obj = first.get("commit")
    if isinstance(commit_obj, dict) and isinstance(commit_obj.get("sha"), str):
        commit = commit_obj["sha"]
    return name, commit


def _expected_name(artifact: dict[str, Any]) -> str:
    name = _artifact_name(artifact)
    if not name:
        raise UpstreamError(
            f"expected artifact {artifact.get('id')!r} has no usable file name"
        )
    return name


def _compare_assets(
    expected: list[dict[str, Any]], observed: list[dict[str, Any]]
) -> tuple[list[str], list[str], list[str]]:
    expected_by_name = {_expected_name(art): art for art in expected}
    observed_by_name = {asset["name"]: asset for asset in observed}
    added = sorted(set(observed_by_name) - set(expected_by_name))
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


def _watch_entry(
    entry: dict[str, Any],
    fetcher: FetchFn,
    base: str,
    headers: dict[str, str],
    *,
    debian_base: str = DEFAULT_DEBIAN_API_URL,
) -> dict[str, Any]:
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
    result: dict[str, Any] = {
        "id": entry["id"],
        "locked_ref": locked_ref,
        "locked_commit": locked_commit,
        "artifact_source": artifact_source,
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
    if entry.get("needs_pin", False):
        result["skipped"] = "needs_pin"
        return result

    observed_commit: Optional[str] = None
    watched = entry["watched"]
    if watched == "debian":
        observed_ref = _get_debian_latest(fetcher, debian_base, headers, entry["repo"])
        changed = observed_ref != locked_ref
    elif watched == "tags":
        observed_ref, observed_commit = _get_latest_tag(
            fetcher, base, headers, entry["repo"]
        )
        ref_changed = observed_ref != locked_ref
        commit_changed = bool(
            locked_commit and observed_commit and locked_commit != observed_commit
        )
        changed = ref_changed or commit_changed
    else:
        track_latest = entry.get("track_latest", True)
        release_ref = None if track_latest else str(locked_ref)
        observed_ref, observed_assets = _get_release(
            fetcher, base, headers, entry["repo"], release_ref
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
                added, removed, mutated = _compare_assets(expected, observed_assets)
        ref_changed = observed_ref != locked_ref
        changed = ref_changed or bool(added or removed or mutated)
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


def watch_lock(
    lock: dict[str, Any],
    *,
    api_url: str = DEFAULT_GITHUB_API_URL,
    debian_api_url: str = DEFAULT_DEBIAN_API_URL,
    token: str = "",
    fetcher: Optional[FetchFn] = None,
) -> dict[str, Any]:
    """Compare the lock with upstream GitHub/Debian state (read-only)."""
    errors = validate_lock(lock)
    if errors:
        raise LockError(f"invalid lock: {errors[0]}")
    base = _validate_api_url(api_url)
    debian_base = _validate_api_url(debian_api_url)
    headers = _exchange_headers(token)
    fetch = fetcher if fetcher is not None else _fetch_json
    entries = sorted(lock["entries"], key=lambda entry: entry["id"])
    results = [
        _watch_entry(entry, fetch, base, headers, debian_base=debian_base)
        for entry in entries
    ]
    return {
        "schema_version": SCHEMA_VERSION,
        "changed": any(result["changed"] for result in results),
        "entries": results,
    }


def render_watch_json(report: dict[str, Any]) -> str:
    """Render the watch report with deterministic key order."""
    return json.dumps(report, indent=2, sort_keys=True, ensure_ascii=False) + "\n"


def render_summary_md(report: dict[str, Any]) -> str:
    """Render a deterministic Markdown summary of a watch report."""
    lines = [
        "# Plugin upstream watch",
        "",
        f"- Changed: {'yes' if report['changed'] else 'no'}",
        "",
        "## Entries",
        "",
    ]
    for entry in report["entries"]:
        lines.append(f"### {entry['id']}")
        lines.append("")
        lines.append(f"- locked_ref: {json.dumps(entry['locked_ref'])}")
        lines.append(f"- observed_ref: {json.dumps(entry['observed_ref'])}")
        if entry.get("locked_commit") is not None:
            lines.append(f"- locked_commit: {json.dumps(entry['locked_commit'])}")
        if entry.get("observed_commit") is not None:
            lines.append(f"- observed_commit: {json.dumps(entry['observed_commit'])}")
        if "skipped" in entry:
            lines.append(f"- skipped: {entry['skipped']}")
        lines.append(f"- changed: {'yes' if entry['changed'] else 'no'}")
        lines.append(f"- assets_added: {json.dumps(entry['assets_added'])}")
        lines.append(f"- assets_removed: {json.dumps(entry['assets_removed'])}")
        lines.append(f"- assets_changed: {json.dumps(entry['assets_changed'])}")
        lines.append(
            f"- needs_pin_artifacts: {json.dumps(entry['needs_pin_artifacts'])}"
        )
        lines.append(
            f"- needs_pin_inputs: {json.dumps(entry['needs_pin_inputs'])}"
        )
        if entry.get("inputs"):
            lines.append(f"- inputs: {len(entry['inputs'])}")
        lines.append("")
    return "\n".join(lines).rstrip("\n") + "\n"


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
        )
        _write_text(Path(args.out), render_watch_json(report))
        if args.summary_md:
            _write_text(Path(args.summary_md), render_summary_md(report))
    except (LockError, UpstreamError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    pending = sum(
        len(entry.get("needs_pin_artifacts", [])) for entry in report["entries"]
    )
    print(
        f"ok: {len(report['entries'])} entries, "
        f"changed={'yes' if report['changed'] else 'no'}, "
        f"pending_artifacts={pending}"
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
        "watch", help="query GitHub read-only and emit a deterministic diff"
    )
    watch_parser.add_argument("--lock", required=True, help="path to lock JSON")
    watch_parser.add_argument("--out", required=True, help="output JSON path")
    watch_parser.add_argument("--summary-md", help="optional Markdown summary path")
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
