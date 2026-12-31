#!/usr/bin/env python3
"""Resolve immutable build revisions for published plugin bundles.

``plugins/build-revisions.json`` pins the ``source.revision`` embedded in each
published bundle's ``plugin.json`` by ``(engine, plugin_version)``.  A pinned
40-lowercase-hex git commit keeps published assets byte-identical across
publishes while letting new plugin versions get new stable pins.

The engine's current plugin version is read from its source (the same
declarations the native bundle builders use), so the CLI resolves the pin for
the version present in the checked out tree::

    python3 scripts/plugin_build_revisions.py resolve \\
        --engine espeak --repo .

Failures (missing/unknown engine, malformed pins file, missing pin) exit
nonzero with a diagnostic on stderr.
"""
from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path
from typing import Any

SCHEMA_VERSION = 1
DEFAULT_PINS_REL = Path("plugins") / "build-revisions.json"
SHA40_RE = re.compile(r"^[0-9a-f]{40}$")
ENGINE_KEY_RE = re.compile(r"^[a-z0-9][a-z0-9-]*$")
SEMVER_RE = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$"
)

# engine -> (source file relative to the repo, version regex)
ENGINE_VERSION_SOURCES: dict[str, tuple[str, re.Pattern[str]]] = {
    "espeak": (
        "cmd/voicego-engine-espeak/engine.go",
        re.compile(r'const\s+pluginVersion\s*=\s*"([^"]+)"'),
    ),
    "piper": (
        "cmd/voicego-engine-piper/engine.go",
        re.compile(r'const\s+pluginVersion\s*=\s*"([^"]+)"'),
    ),
    "rhvoice": (
        "cmd/voicego-engine-rhvoice/engine.go",
        re.compile(r'const\s+pluginVersion\s*=\s*"([^"]+)"'),
    ),
    "newfon": (
        "cmd/voicego-engine-newfon/version.go",
        re.compile(r'^\s*const\s+pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "espeak-ng": (
        "cmd/voicego-engine-espeak-ng/engine.go",
        re.compile(r'const\s+pluginVersion\s*=\s*"([^"]+)"'),
    ),
    "piper-streaming": (
        "cmd/voicego-engine-piper-streaming/engine.go",
        re.compile(r'const\s+pluginVersion\s*=\s*"([^"]+)"'),
    ),
    "granit": (
        "cmd/voicego-engine-granit/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "lumen": (
        "cmd/voicego-engine-lumen/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "vesper": (
        "cmd/voicego-engine-vesper/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "zarya": (
        "cmd/voicego-engine-zarya/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "kadet": (
        "cmd/voicego-engine-kadet/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "largo": (
        "cmd/voicego-engine-largo/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
    "tremola": (
        "cmd/voicego-engine-tremola/engine.go",
        re.compile(r'^\s*pluginVersion\s*=\s*"([^"]+)"', re.MULTILINE),
    ),
}
REVISION_PIN_ENGINES = tuple(ENGINE_VERSION_SOURCES)


class BuildRevisionError(Exception):
    """Raised when a revision pin cannot be loaded or resolved."""


def default_pins_path(repo: Path) -> Path:
    return Path(repo) / DEFAULT_PINS_REL


def validate_revision(value: object, what: str) -> str:
    if not isinstance(value, str) or not SHA40_RE.fullmatch(value):
        raise BuildRevisionError(
            f"{what}: revision must be 40 lowercase hex digits, got {value!r}"
        )
    return value


def _reject_duplicate_keys(pairs: list[tuple[str, Any]]) -> dict[str, Any]:
    result: dict[str, Any] = {}
    for key, value in pairs:
        if key in result:
            raise BuildRevisionError(f"duplicate JSON key: {key!r}")
        result[key] = value
    return result


def _load_json(path: Path) -> Any:
    try:
        raw = path.read_text(encoding="utf-8")
    except FileNotFoundError as exc:
        raise BuildRevisionError(f"revision pins file not found: {path}") from exc
    except OSError as exc:
        raise BuildRevisionError(f"cannot read revision pins file {path}: {exc}") from exc
    try:
        return json.loads(raw, object_pairs_hook=_reject_duplicate_keys)
    except BuildRevisionError:
        raise
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise BuildRevisionError(f"{path}: invalid JSON: {exc}") from exc


def validate_pins_document(doc: object, source: str = "revision pins") -> dict[str, dict[str, str]]:
    """Validate a parsed pins document and return the normalized mapping."""
    if not isinstance(doc, dict):
        raise BuildRevisionError(f"{source}: top-level JSON value must be an object")
    expected_top = {"schema_version", "revisions"}
    keys = set(doc)
    if keys != expected_top:
        missing = sorted(expected_top - keys)
        extra = sorted(keys - expected_top)
        detail = []
        if missing:
            detail.append(f"missing {', '.join(missing)}")
        if extra:
            detail.append(f"unexpected {', '.join(extra)}")
        raise BuildRevisionError(
            f"{source}: top-level keys must be exactly schema_version and revisions ({'; '.join(detail)})"
        )
    schema_version = doc["schema_version"]
    if isinstance(schema_version, bool) or not isinstance(schema_version, int):
        raise BuildRevisionError(
            f"{source}: schema_version must be integer {SCHEMA_VERSION}, got {schema_version!r}"
        )
    if schema_version != SCHEMA_VERSION:
        raise BuildRevisionError(
            f"{source}: unsupported schema_version {schema_version}, expected {SCHEMA_VERSION}"
        )
    raw_revisions = doc["revisions"]
    if not isinstance(raw_revisions, dict):
        raise BuildRevisionError(f"{source}: revisions must be an object keyed by engine")
    revisions: dict[str, dict[str, str]] = {}
    for engine, versions in raw_revisions.items():
        if not isinstance(engine, str) or not ENGINE_KEY_RE.fullmatch(engine):
            raise BuildRevisionError(f"{source}: invalid engine key {engine!r}")
        if engine not in ENGINE_VERSION_SOURCES:
            raise BuildRevisionError(
                f"{source}: unknown engine {engine!r} "
                f"(known: {', '.join(REVISION_PIN_ENGINES)})"
            )
        if not isinstance(versions, dict) or not versions:
            raise BuildRevisionError(
                f"{source}: revisions.{engine} must be a non-empty object keyed by plugin version"
            )
        normalized: dict[str, str] = {}
        for version, revision in versions.items():
            if not isinstance(version, str) or not SEMVER_RE.fullmatch(version):
                raise BuildRevisionError(
                    f"{source}: revisions.{engine}: invalid plugin version key {version!r}"
                )
            normalized[version] = validate_revision(
                revision, f"{source}: revisions.{engine}.{version}"
            )
        revisions[engine] = normalized
    return revisions


def load_pins(path: Path) -> dict[str, dict[str, str]]:
    """Load and validate ``path``, returning ``{engine: {version: sha}}``."""
    doc = _load_json(Path(path))
    return validate_pins_document(doc, str(path))


def detect_plugin_version(engine: str, repo: Path) -> str:
    """Detect the engine's current plugin version from its source declaration."""
    source = ENGINE_VERSION_SOURCES.get(engine)
    if source is None:
        raise BuildRevisionError(
            f"unknown engine {engine!r} (known: {', '.join(REVISION_PIN_ENGINES)})"
        )
    rel_path, pattern = source
    path = Path(repo) / rel_path
    try:
        text = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise BuildRevisionError(
            f"cannot detect plugin version for engine {engine!r} from {path}: {exc}"
        ) from exc
    match = pattern.search(text)
    if not match:
        raise BuildRevisionError(
            f"cannot detect plugin version for engine {engine!r}: no version declaration in {path}"
        )
    version = match.group(1).strip()
    if not SEMVER_RE.fullmatch(version):
        raise BuildRevisionError(
            f"engine {engine!r} plugin version {version!r} in {path} is not strict semver"
        )
    return version


def resolve_revision(pins: dict[str, dict[str, str]], engine: str, version: str) -> str:
    """Return the pinned revision for ``(engine, version)`` or fail closed."""
    if engine not in ENGINE_VERSION_SOURCES:
        raise BuildRevisionError(
            f"unknown engine {engine!r} (known: {', '.join(REVISION_PIN_ENGINES)})"
        )
    versions = pins.get(engine)
    if not isinstance(versions, dict):
        raise BuildRevisionError(
            f"no build revision pin for engine {engine!r} (plugin version {version})"
        )
    revision = versions.get(version)
    if revision is None:
        known = ", ".join(sorted(versions)) or "none"
        raise BuildRevisionError(
            f"no build revision pin for {engine}@{version} (pinned versions: {known})"
        )
    return validate_revision(revision, f"revisions.{engine}.{version}")


def resolve_engine_revision(engine: str, repo: Path, file: Path | None = None) -> str:
    """Detect ``engine``'s version in ``repo`` and return its pinned revision."""
    version = detect_plugin_version(engine, Path(repo))
    pins_path = Path(file) if file is not None else default_pins_path(Path(repo))
    pins = load_pins(pins_path)
    return resolve_revision(pins, engine, version)


def _cmd_resolve(args: argparse.Namespace) -> int:
    try:
        revision = resolve_engine_revision(args.engine, args.repo, args.file)
    except BuildRevisionError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(revision)
    return 0


def check_engine_lock(lock: dict[str, Any], engine: str, revision: str) -> None:
    """Verify the upstreams lock pins the engine's build revision and name."""
    entries = lock.get("entries") if isinstance(lock, dict) else None
    if not isinstance(entries, list):
        raise BuildRevisionError("lock: entries must be a list")
    matches = [
        entry
        for entry in entries
        if isinstance(entry, dict) and entry.get("kind") == "engine"
        and isinstance(entry.get("engine"), dict)
        and entry["engine"].get("name") == engine
    ]
    if len(matches) != 1:
        raise BuildRevisionError(
            f"lock: expected exactly one kind='engine' entry for {engine!r}, found {len(matches)}"
        )
    entry = matches[0]
    if entry.get("commit") != revision:
        raise BuildRevisionError(
            f"lock: {entry.get('id')} commit {entry.get('commit')!r} does not match "
            f"build-revisions pin {revision!r} for {engine}"
        )


def _cmd_check_lock(args: argparse.Namespace) -> int:
    try:
        revision = resolve_engine_revision(args.engine, args.repo, args.file)
        lock_path = Path(args.lock) if args.lock else Path(args.repo) / "plugins" / "upstreams.lock.json"
        lock = _load_json(lock_path)
        check_engine_lock(lock, args.engine, revision)
    except BuildRevisionError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    print(f"{args.engine}@{detect_plugin_version(args.engine, Path(args.repo))}: {revision}")
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Resolve pinned plugin build revisions from plugins/build-revisions.json",
    )
    sub = parser.add_subparsers(dest="command", required=True)
    resolve = sub.add_parser(
        "resolve",
        help="print the pinned revision for an engine's current plugin version",
    )
    resolve.add_argument("--engine", required=True, help="engine name (espeak, piper, piper-streaming, rhvoice, newfon, espeak-ng, granit, lumen, vesper, zarya, kadet, largo, tremola)")
    resolve.add_argument("--repo", type=Path, required=True, help="voicego repository root")
    resolve.add_argument(
        "--file",
        type=Path,
        default=None,
        help="revision pins file (default: <repo>/plugins/build-revisions.json)",
    )
    resolve.set_defaults(func=_cmd_resolve)
    check = sub.add_parser(
        "check-lock",
        help="verify an engine's build revision matches the upstreams lock commit",
    )
    check.add_argument("--engine", required=True, help="engine name (granit, lumen, vesper, zarya, kadet, largo, tremola, newfon)")
    check.add_argument("--repo", type=Path, required=True, help="voicego repository root")
    check.add_argument(
        "--file",
        type=Path,
        default=None,
        help="revision pins file (default: <repo>/plugins/build-revisions.json)",
    )
    check.add_argument(
        "--lock",
        type=Path,
        default=None,
        help="upstreams lock file (default: <repo>/plugins/upstreams.lock.json)",
    )
    check.set_defaults(func=_cmd_check_lock)
    args = parser.parse_args(argv)
    return int(args.func(args))


if __name__ == "__main__":
    raise SystemExit(main())
