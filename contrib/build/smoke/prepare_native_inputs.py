#!/usr/bin/env python3
"""Stage pinned native source inputs for build_native_bundles_container.sh.

Currently handles newfon, whose upstream lock/resolver entry does not exist:
it either verifies and copies an existing pinned checkout (including .git and
submodule worktrees) or clones the exact pins from cmd/voicego-engine-newfon/build.py.
"""
from __future__ import annotations

import argparse
import importlib.util
import shutil
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[3]
BUILD_PY = REPO_ROOT / "cmd" / "voicego-engine-newfon" / "build.py"


def load_newfon_build():
    spec = importlib.util.spec_from_file_location("voicego_newfon_build", BUILD_PY)
    if spec is None or spec.loader is None:
        raise SystemExit(f"cannot load {BUILD_PY}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--engine", required=True, choices=["newfon"])
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--source-dir", type=Path, default=None)
    args = parser.parse_args()
    build = load_newfon_build()
    out = args.out
    if args.source_dir is not None:
        source = args.source_dir.resolve()
        try:
            build.verify_checkout(source)
        except build.BuildError as exc:
            raise SystemExit(f"prepare_native_inputs: source checkout invalid: {exc}")
        if out.exists():
            if out.is_symlink() or not out.is_dir():
                raise SystemExit(f"prepare_native_inputs: refusing to replace {out}")
            shutil.rmtree(out)
        out.parent.mkdir(parents=True, exist_ok=True)
        shutil.copytree(source, out, symlinks=True)
        try:
            build.verify_checkout(out)
        except build.BuildError as exc:
            raise SystemExit(f"prepare_native_inputs: staged checkout invalid: {exc}")
        print(f"staged verified newfon checkout at {out}")
        return 0

    if out.exists():
        if out.is_symlink() or not out.is_dir():
            raise SystemExit(f"prepare_native_inputs: refusing to replace {out}")
        shutil.rmtree(out)
    out.parent.mkdir(parents=True, exist_ok=True)
    pins = build.PINS
    top = pins[0]
    build.clone_pinned(top.url, top.revision, out)
    for pin in pins[1:]:
        build.clone_pinned(pin.url, pin.revision, out / pin.path)
    try:
        build.verify_checkout(out)
    except build.BuildError as exc:
        raise SystemExit(f"prepare_native_inputs: cloned checkout invalid: {exc}")
    print(f"cloned verified newfon checkout at {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
