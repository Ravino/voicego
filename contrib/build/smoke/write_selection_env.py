#!/usr/bin/env python3
"""Write the shell selection environment from pinned data resolution metadata.

The data asset recipes consume RHVOICE_*, ESPEAK_*, ESPEAK_NG_* and NEWFON_*
variables.  This helper
validates the resolver metadata emitted by scripts/resolve_plugin_inputs.py and
writes those variables with shell-safe quoting, so neither the build job nor
the sign-publish job needs to parse the lock inline.
"""
from __future__ import annotations

import argparse
import json
import shlex
import sys
from pathlib import Path

ENGINES = ("rhvoice", "espeak", "espeak-ng", "newfon")
PREFIXES = {
    "rhvoice": "RHVOICE",
    "espeak": "ESPEAK",
    "espeak-ng": "ESPEAK_NG",
    "newfon": "NEWFON",
}


def fail(message: str) -> None:
    print(f"selection env failed: {message}", file=sys.stderr)
    raise SystemExit(1)


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--metadata", action="append", required=True)
    parser.add_argument("--out", required=True)
    args = parser.parse_args()

    seen: dict[str, dict] = {}
    for spec in args.metadata:
        if "=" not in spec:
            fail(f"--metadata expects ENGINE=PATH, got {spec!r}")
        engine, raw_path = spec.split("=", 1)
        if engine not in PREFIXES or engine in seen:
            fail(f"invalid or duplicate engine {engine!r}")
        path = Path(raw_path)
        if path.is_symlink() or not path.is_file():
            fail(f"missing resolution metadata for {engine}: {path}")
        try:
            doc = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            fail(f"invalid resolution metadata for {engine}: {exc}")
        if not isinstance(doc, dict):
            fail(f"resolution metadata for {engine} is not an object")
        if doc.get("engine") != engine or doc.get("kind") != "data":
            fail(f"resolution metadata for {engine} has wrong engine/kind")
        if doc.get("schema_version") != 1:
            fail(f"resolution metadata for {engine} has wrong schema_version")
        for key in ("input_root", "source_url", "source_revision"):
            value = doc.get(key)
            if not isinstance(value, str) or not value:
                fail(f"resolution metadata for {engine} is missing {key}")
        root = Path(doc["input_root"])
        if not root.is_dir():
            fail(f"resolved input root for {engine} is not a directory: {root}")
        seen[engine] = doc

    if set(seen) != set(PREFIXES):
        missing = sorted(set(PREFIXES) - set(seen))
        fail(
            "rhvoice, espeak, espeak-ng and newfon resolution metadata are required"
            + (f" (missing: {', '.join(missing)})" if missing else "")
        )

    lines = [
        "# Generated from pinned resolver metadata; do not edit.",
    ]
    for engine in ENGINES:
        doc = seen[engine]
        prefix = PREFIXES[engine]
        lines.extend(
            [
                f"{prefix}_DATA_INPUT={shlex.quote(doc['input_root'])}",
                f"{prefix}_SOURCE_URL={shlex.quote(doc['source_url'])}",
                f"{prefix}_SOURCE_REVISION={shlex.quote(doc['source_revision'])}",
            ]
        )
    out = Path(args.out)
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text("\n".join(lines) + "\n", encoding="utf-8")
    print(f"selection env written: {out}")


if __name__ == "__main__":
    main()
