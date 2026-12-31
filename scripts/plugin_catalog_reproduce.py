#!/usr/bin/env python3
"""Compare reproduced target artifacts and the rebuilt merged catalog index."""
from __future__ import annotations

import argparse
import hashlib
import json
import sys
from pathlib import Path
from typing import Any


class ReproduceError(Exception):
    pass


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def _regular(path: Path, what: str) -> Path:
    try:
        mode = path.lstat().st_mode
    except OSError as exc:
        raise ReproduceError(f"cannot stat {what} {path}: {exc}") from exc
    if not path.is_file() or path.is_symlink():
        raise ReproduceError(f"{what} must be a regular file: {path}")
    return path


def compare_artifacts(
    *,
    plan: dict[str, Any],
    original_native: Path,
    repro_native: Path,
    original_data: Path,
    repro_data: Path,
) -> dict[str, int]:
    checked = 0
    for row in plan.get("build_matrix") or []:
        if not isinstance(row, dict):
            raise ReproduceError("plan build_matrix contains a non-object row")
        engine = str(row.get("engine"))
        arch = str(row.get("arch"))
        name = f"native-{engine}-{arch}.tar"
        first = _regular(original_native / name, f"original native artifact {name}")
        second = _regular(repro_native / name, f"reproduced native artifact {name}")
        if _sha256(first) != _sha256(second):
            raise ReproduceError(f"reproduced native artifact differs: {name}")
        checked += 1
    for row in plan.get("data_matrix") or []:
        if not isinstance(row, dict):
            raise ReproduceError("plan data_matrix contains a non-object row")
        target = str(row.get("target"))
        name = f"data-{target}.tar"
        first = _regular(original_data / name, f"original data artifact {name}")
        second = _regular(repro_data / name, f"reproduced data artifact {name}")
        if _sha256(first) != _sha256(second):
            raise ReproduceError(f"reproduced data artifact differs: {name}")
        checked += 1
    return {"artifacts": checked}


def compare_index(*, contract_index: Path, rebuilt_index: Path) -> dict[str, str]:
    first = _regular(contract_index, "contract merged index")
    second = _regular(rebuilt_index, "rebuilt merged index")
    if first.read_bytes() != second.read_bytes():
        raise ReproduceError(
            "rebuilt merged unsigned catalog index differs from the assembled contract index"
        )
    return {"sha256": _sha256(first)}


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    artifacts = sub.add_parser("compare-artifacts")
    artifacts.add_argument("--plan", type=Path, required=True)
    artifacts.add_argument("--original-native", type=Path, required=True)
    artifacts.add_argument("--repro-native", type=Path, required=True)
    artifacts.add_argument("--original-data", type=Path, required=True)
    artifacts.add_argument("--repro-data", type=Path, required=True)
    index = sub.add_parser("compare-index")
    index.add_argument("--contract-index", type=Path, required=True)
    index.add_argument("--rebuilt-index", type=Path, required=True)
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        if args.command == "compare-artifacts":
            plan = json.loads(args.plan.read_text(encoding="utf-8"))
            if not isinstance(plan, dict):
                raise ReproduceError("plan is not an object")
            info = compare_artifacts(
                plan=plan,
                original_native=args.original_native,
                repro_native=args.repro_native,
                original_data=args.original_data,
                repro_data=args.repro_data,
            )
        else:
            info = compare_index(
                contract_index=args.contract_index,
                rebuilt_index=args.rebuilt_index,
            )
        print(json.dumps(info, sort_keys=True))
        return 0
    except (OSError, json.JSONDecodeError, ReproduceError) as exc:
        print(f"reproduce verification failed: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
