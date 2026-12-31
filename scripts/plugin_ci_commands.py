#!/usr/bin/env python3
"""Engine-agnostic CI command registry for the reusable engine workflow.

The monorepo CI planner selects one or more engines; this registry maps each
allowlisted engine to its pinned input resolver, native test commands (including
the engine's Python suites) and optional isolated smoke target.  Keeping the
mapping in one Python module means new engines add one registry row instead of
being hardcoded across workflow YAML.

Subcommands are deliberately small wrappers used by ``engine-build.yml``:
``prepare`` resolves pinned inputs, ``packages`` lists apt prerequisites,
``test`` runs commands and engine-specific Python tests, and ``smoke`` runs the
isolated smoke (or exits 0 when the engine has no smoke target).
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
# GitHub-hosted work-tree paths are too long for AF_UNIX test sockets
# (with_test_tmp appends "/.xx", keeping the total at <=31 chars).  Reusable CI
# jobs run on ephemeral runners, so a fixed short root is safe.  This is only
# applied when CI/GITHUB_ACTIONS is present; local Makefile defaults and guards
# are left untouched.
CI_TEST_TMP_ROOT = "/tmp/vg-ci"
MAX_TEST_TMP_ROOT_LEN = 28
CI_SIGNING_KEY_ID = "voicego-local-2026"

# engine -> {resolver, packages, commands, smoke}
ENGINE_COMMANDS: dict[str, dict[str, Any]] = {
    "rhvoice": {
        "resolver": ("native", "rhvoice"),
        "packages": [],
        "commands": [
            ["make", "rhvoice-install-test"],
            ["go", "test", "-count=1", "./cmd/voicego-engine-rhvoice"],
        ],
        "smoke": [],
    },
    "espeak": {
        "resolver": ("engine", "espeak"),
        "packages": [],
        "commands": [
            ["make", "espeak-install-test"],
            ["go", "test", "-count=1", "./cmd/voicego-engine-espeak"],
        ],
        "smoke": [],
    },
    "espeak-ng": {
        "resolver": ("native", "espeak-ng"),
        "packages": ["pkg-config", "libespeak-ng-dev"],
        "commands": [
            ["make", "engine-espeak-ng-real"],
            ["go", "test", "-count=1", "./cmd/voicego-engine-espeak-ng"],
        ],
        "smoke": [],
    },
    "piper": {
        "resolver": ("piper", "piper"),
        "packages": [],
        "commands": [
            ["make", "piper-install-test"],
            ["go", "test", "-count=1", "./cmd/voicego-engine-piper"],
        ],
        "smoke": [],
    },
    "piper-streaming": {
        "resolver": ("native", "piper-streaming"),
        "packages": [],
        "commands": [
            ["go", "test", "-count=1", "./cmd/voicego-engine-piper-streaming"],
        ],
        "smoke": [],
    },
    "newfon": {
        "resolver": ("engine", "newfon"),
        "packages": [],
        "commands": [["make", "newfon-test"]],
        "smoke": [["make", "newfon-smoke"]],
    },
    "granit": {
        "resolver": ("engine", "granit"),
        "packages": [],
        "commands": [["make", "granit-test"]],
        "smoke": [["make", "granit-smoke"]],
    },
    "lumen": {
        "resolver": ("engine", "lumen"),
        "packages": [],
        "commands": [["make", "lumen-test"]],
        "smoke": [["make", "lumen-smoke"]],
    },
    "vesper": {
        "resolver": ("engine", "vesper"),
        "packages": [],
        "commands": [["make", "vesper-test"]],
        "smoke": [["make", "vesper-smoke"]],
    },
    "zarya": {
        "resolver": ("engine", "zarya"),
        "packages": [],
        "commands": [["make", "zarya-test"]],
        "smoke": [["make", "zarya-smoke"]],
    },
    "kadet": {
        "resolver": ("engine", "kadet"),
        "packages": [],
        "commands": [["make", "kadet-test"]],
        "smoke": [["make", "kadet-smoke"]],
    },
    "largo": {
        "resolver": ("engine", "largo"),
        "packages": [],
        "commands": [["make", "largo-test"]],
        "smoke": [["make", "largo-smoke"]],
    },
    "tremola": {
        "resolver": ("engine", "tremola"),
        "packages": [],
        "commands": [["make", "tremola-test"]],
        "smoke": [["make", "tremola-smoke"]],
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


def engine_test_scripts(repo: Path, engine: str) -> list[Path]:
    """Return scripts/test_*.py suites owned by engine (longest token wins)."""
    variants: list[tuple[str, str]] = []
    for name in ENGINE_COMMANDS:
        for variant in {name, name.replace("-", "_")}:
            variants.append((variant, name))
    variants.sort(key=lambda item: len(item[0]), reverse=True)
    matched: list[Path] = []
    scripts_dir = repo / "scripts"
    if not scripts_dir.is_dir():
        return matched
    for path in sorted(scripts_dir.glob("test_*.py")):
        body = path.name[len("test_") :]
        if body.startswith("build_"):
            body = body[len("build_") :]
        owner = None
        for variant, name in variants:
            if (
                body == variant
                or body.startswith(variant + "_")
                or body.startswith(variant + ".")
            ):
                owner = name
                break
        if owner == engine:
            matched.append(path)
    return matched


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


def _is_ci(env: dict[str, str]) -> bool:
    return (
        env.get("GITHUB_ACTIONS", "").lower() == "true"
        or env.get("CI", "").lower() == "true"
    )


def _apply_ci_test_tmp_root(env: dict[str, str]) -> None:
    """Ensure CI runs use a short ephemeral TEST_TMP_ROOT for make/test wrappers."""
    if not _is_ci(env):
        return
    root = ""
    for key in ("VOICEGO_TEST_TMP_ROOT", "TEST_TMP_ROOT"):
        value = env.get(key)
        if (
            isinstance(value, str)
            and value.startswith("/")
            and len(value) <= MAX_TEST_TMP_ROOT_LEN
        ):
            root = value
            break
    if not root:
        root = CI_TEST_TMP_ROOT
    env["TEST_TMP_ROOT"] = root
    env["VOICEGO_TEST_TMP_ROOT"] = root


def _prepare_ci_smoke_signing(
    env: dict[str, str], repo: Path, engine: str
) -> Path | None:
    """Generate a throwaway signing key for CI smoke phases.

    The native engine smoke scripts build local signed bundles via
    build_native.sh, which otherwise looks for the developer key
    ``~/.config/voicego/trust/local-signing.key``.  On ephemeral CI runners
    create a fresh key under the CI scratch root and point both the generic and
    per-engine signing env vars at it; never use a real local key.
    """
    if not _is_ci(env):
        return None
    root = Path(env.get("TEST_TMP_ROOT") or CI_TEST_TMP_ROOT)
    trust_dir = root / "trust"
    key_path = trust_dir / "local-signing.key"
    pub_path = trust_dir / "local-trust.pub"
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    trust_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    signer = repo / "scripts" / "plugin_bundle_sign.py"
    proc = subprocess.run(
        [
            sys.executable,
            "-B",
            str(signer),
            "keygen",
            "--key",
            str(key_path),
            "--pub",
            str(pub_path),
            "--key-id",
            CI_SIGNING_KEY_ID,
            "--force",
        ],
        cwd=repo,
        env=env,
        capture_output=True,
        text=True,
    )
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or "").strip()[-300:]
        raise CommandError(f"ephemeral CI smoke signing keygen failed: {detail}")
    prefix = engine.upper().replace("-", "_")
    env["VOICEGO_PLUGIN_SIGNING_KEY"] = str(key_path)
    env["VOICEGO_PLUGIN_SIGNING_KEY_ID"] = CI_SIGNING_KEY_ID
    env[f"{prefix}_SIGNING_KEY"] = str(key_path)
    env[f"{prefix}_SIGNING_KEY_ID"] = CI_SIGNING_KEY_ID
    return trust_dir


def run_phase(engine: str, phase: str, *, repo: Path) -> int:
    spec = engine_spec(engine)
    commands = list(spec["commands"] if phase == "test" else spec["smoke"])
    env = dict(os.environ)
    _apply_ci_test_tmp_root(env)
    if phase == "smoke" and commands:
        _prepare_ci_smoke_signing(env, repo, engine)
    if phase == "test":
        # Native Make targets expect the resolved input directory and build
        # output under build/, matching Makefile defaults.
        env.setdefault(
            f"{engine.upper().replace('-', '_')}_ENGINE_DIR",
            str(repo / "build" / "native-inputs" / f"{engine}-amd64"),
        )
    ran = 0
    for cmd in commands:
        print(f"+ {' '.join(cmd)}", flush=True)
        rc = subprocess.run(cmd, cwd=repo, env=env).returncode
        if rc != 0:
            return rc
        ran += 1
    if phase == "test":
        for script in engine_test_scripts(repo, engine):
            cmd = [sys.executable, "-B", str(script)]
            print(f"+ {' '.join(cmd)}", flush=True)
            rc = subprocess.run(cmd, cwd=repo, env=env).returncode
            if rc != 0:
                return rc
            ran += 1
    if ran == 0:
        print(f"{engine}: no {phase} target configured; skipping")
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    info = sub.add_parser("info", help="show the registry entry for an engine")
    info.add_argument("--engine", required=True)
    info.add_argument("--repo", type=Path, default=REPO_ROOT)
    packages = sub.add_parser("packages", help="print apt packages for an engine")
    packages.add_argument("--engine", required=True)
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
            repo = args.repo.resolve()
            print(
                json.dumps(
                    {
                        "engine": args.engine,
                        "resolver": spec["resolver"][0],
                        "packages": spec["packages"],
                        "commands": spec["commands"],
                        "python_tests": [
                            path.name
                            for path in engine_test_scripts(repo, args.engine)
                        ],
                        "smoke": spec["smoke"],
                    },
                    sort_keys=True,
                )
            )
            return 0
        if args.command == "packages":
            spec = engine_spec(args.engine)
            print(" ".join(spec["packages"]))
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
