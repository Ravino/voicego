#!/usr/bin/env python3
"""Engine-agnostic CI command registry for the reusable engine workflow.

The monorepo CI planner selects one or more engines; this registry maps each
allowlisted engine to its pinned input resolver, native test target and optional
isolated smoke target.  Keeping the mapping in one Python module means new
engines add one registry row instead of being hardcoded across workflow YAML.

Subcommands are deliberately small wrappers used by ``engine-build.yml``:
``prepare`` resolves pinned inputs, ``test`` runs the engine tests and ``smoke``
runs the isolated smoke (or exits 0 when the engine has no smoke target).
"""
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[1]
LOCK_PATH = "plugins/upstreams.lock.json"
CACHE_DIR = "build/pins/cache"

# engine -> {resolver, test, smoke}
ENGINE_COMMANDS: dict[str, dict[str, Any]] = {
    "rhvoice": {
        "resolver": ("native", "rhvoice"),
        "test": ["make", "rhvoice-install-test"],
        "smoke": [],
    },
    "espeak": {
        "resolver": ("native", "espeak"),
        "test": ["make", "espeak-install-test"],
        "smoke": [],
    },
    "espeak-ng": {
        "resolver": ("native", "espeak-ng"),
        "test": ["go", "test", "-count=1", "./cmd/voicego-engine-espeak-ng"],
        "smoke": [],
    },
    "piper": {
        "resolver": ("piper", "piper"),
        "test": ["make", "piper-install-test"],
        "smoke": [],
    },
    "piper-streaming": {
        "resolver": ("native", "piper-streaming"),
        "test": ["make", "piper-streaming-contract-test"],
        "smoke": [],
    },
    "newfon": {
        "resolver": ("engine", "newfon"),
        "test": ["make", "newfon-test"],
        "smoke": ["make", "newfon-smoke"],
    },
    "granit": {
        "resolver": ("engine", "granit"),
        "test": ["make", "granit-test"],
        "smoke": ["make", "granit-smoke"],
    },
    "lumen": {
        "resolver": ("engine", "lumen"),
        "test": ["make", "lumen-test"],
        "smoke": ["make", "lumen-smoke"],
    },
    "vesper": {
        "resolver": ("engine", "vesper"),
        "test": ["make", "vesper-test"],
        "smoke": ["make", "vesper-smoke"],
    },
    "zarya": {
        "resolver": ("engine", "zarya"),
        "test": ["make", "zarya-test"],
        "smoke": ["make", "zarya-smoke"],
    },
    "kadet": {
        "resolver": ("engine", "kadet"),
        "test": ["make", "kadet-test"],
        "smoke": ["make", "kadet-smoke"],
    },
    "largo": {
        "resolver": ("engine", "largo"),
        "test": ["make", "largo-test"],
        "smoke": ["make", "largo-smoke"],
    },
    "tremola": {
        "resolver": ("engine", "tremola"),
        "test": ["make", "tremola-test"],
        "smoke": ["make", "tremola-smoke"],
    },
}


class CommandError(Exception):
    pass


def engine_spec(engine: str) -> dict[str, Any]:
    spec = ENGINE_COMMANDS.get(engine)
    if spec is None:
        raise CommandError(
            f"unsupported engine {engine!r}; expected one of "
            f"{', '.join(sorted(ENGINE_COMMANDS))}"
        )
    return spec


def _go_modcache(repo: Path) -> Path:
    proc = subprocess.run(
        ["go", "env", "GOMODCACHE"],
        cwd=repo,
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0 or not proc.stdout.strip():
        raise CommandError(
            f"go env GOMODCACHE failed: {(proc.stderr or proc.stdout).strip()[-300:]}"
        )
    return Path(proc.stdout.strip())


def prepare_engine(engine: str, *, arch: str, repo: Path, cache_dir: Path) -> dict[str, Any]:
    spec = engine_spec(engine)
    resolver, resolved_engine = spec["resolver"]
    out = repo / "build" / "native-inputs" / f"{engine}-{arch}"
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True, exist_ok=True)
    if resolver == "piper":
        if arch == "amd64":
            go_arch = "x86_64"
        elif arch == "arm64":
            go_arch = "aarch64"
        else:
            raise CommandError(f"unsupported piper arch {arch!r}")
        src = (
            _go_modcache(repo)
            / "github.com"
            / "k2-fsa"
            / "sherpa-onnx-go-linux@v1.13.2"
            / "lib"
            / f"{go_arch}-unknown-linux-gnu"
        )
        if not src.is_dir():
            raise CommandError(
                f"missing sherpa-onnx Go module libraries at {src}; run go mod download first"
            )
        for child in src.iterdir():
            if child.is_dir():
                shutil.copytree(child, out / child.name, dirs_exist_ok=True)
            else:
                shutil.copy2(child, out / child.name)
        for lib in (
            "libonnxruntime.so",
            "libsherpa-onnx-c-api.so",
            "libsherpa-onnx-cxx-api.so",
        ):
            if not (out / lib).is_file():
                raise CommandError(f"piper input copy is missing {lib}")
        return {"engine": engine, "resolver": resolver, "out": str(out)}
    cmd = [
        sys.executable,
        "-B",
        str(repo / "scripts" / "resolve_plugin_inputs.py"),
        resolver,
        "--lock",
        str(repo / LOCK_PATH),
        "--engine",
        resolved_engine,
        "--out",
        str(out),
        "--cache-dir",
        str(cache_dir),
    ]
    if resolver == "engine":
        cmd.extend(["--arch", arch])
    proc = subprocess.run(cmd, cwd=repo)
    if proc.returncode != 0:
        raise CommandError(
            f"resolve_plugin_inputs {resolver} failed for {engine} ({arch})"
        )
    return {"engine": engine, "resolver": resolver, "out": str(out)}


def run_phase(engine: str, phase: str, *, repo: Path) -> int:
    spec = engine_spec(engine)
    cmd = list(spec[phase])
    if not cmd:
        print(f"{engine}: no {phase} target configured; skipping")
        return 0
    env = dict(os.environ)
    if phase == "test":
        # Native Make targets expect the resolved input directory and build
        # output under build/, matching Makefile defaults.
        env.setdefault(f"{engine.upper().replace('-', '_')}_ENGINE_DIR", str(repo / "build" / "native-inputs" / f"{engine}-amd64"))
    print(f"+ {' '.join(cmd)}", flush=True)
    return subprocess.run(cmd, cwd=repo, env=env).returncode


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    info = sub.add_parser("info", help="show the registry entry for an engine")
    info.add_argument("--engine", required=True)
    for name in ("prepare", "test", "smoke"):
        cmd = sub.add_parser(name, help=f"run the {name} phase for an engine")
        cmd.add_argument("--engine", required=True)
        cmd.add_argument("--arch", default="amd64")
        cmd.add_argument("--repo", type=Path, default=REPO_ROOT)
        cmd.add_argument("--cache-dir", type=Path, default=None)
    return parser


def main() -> int:
    args = build_parser().parse_args()
    try:
        if args.command == "info":
            spec = engine_spec(args.engine)
            print(
                json.dumps(
                    {
                        "engine": args.engine,
                        "resolver": spec["resolver"][0],
                        "test": spec["test"],
                        "smoke": spec["smoke"],
                    },
                    sort_keys=True,
                )
            )
            return 0
        repo = args.repo.resolve()
        if args.command == "prepare":
            cache = args.cache_dir or (repo / CACHE_DIR)
            info = prepare_engine(
                args.engine, arch=args.arch, repo=repo, cache_dir=cache
            )
            print(json.dumps(info, sort_keys=True))
            return 0
        if args.command in ("test", "smoke"):
            return run_phase(args.engine, args.command, repo=repo)
    except (CommandError, OSError) as exc:
        print(f"plugin_ci_commands: {exc}", file=sys.stderr)
        return 2
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
