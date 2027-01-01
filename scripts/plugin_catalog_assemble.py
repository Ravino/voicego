#!/usr/bin/env python3
"""Build the merged schema-2 catalog for a publish plan.

The publish workflow calls this helper in three modes:

* ``assemble``: unsigned merged catalog (selected native/data targets merged
  onto the verified base index);
* ``smoke``: ephemeral signed catalog for the selected smoke engines, built
  on the same verified base;
* ``signed``: production-signed catalog for the protected publish job.

The helper only invokes the existing deterministic catalog builder with
explicitly selected inputs; it never reads or writes workflow secrets.
"""
from __future__ import annotations

import argparse
import json
import shutil
import subprocess
import sys
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[1]
DATA_MANIFEST_FILES: dict[str, str] = {
    "rhvoice": "rhvoice-data-manifest.json",
    "espeak": "espeak-data-manifest.json",
    "espeak-ng": "espeak-ng-data-manifest.json",
    "newfon": "newfon-rulex-data-manifest.json",
    "piper": "piper-data-manifest.json",
    "granit": "granit-voice-data-manifest.json",
    "lumen": "lumen-voice-data-manifest.json",
    "vesper": "vesper-voice-data-manifest.json",
    "zarya": "zarya-voice-data-manifest.json",
    "kadet": "kadet-voice-data-manifest.json",
    "largo": "largo-voice-data-manifest.json",
    "tremola": "tremola-voice-data-manifest.json",
    "piper-streaming": "piper-streaming-models-manifest.json",
}


class AssembleError(Exception):
    pass


def _copy(src: Path, dest: Path) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    if src.is_dir():
        if dest.exists():
            shutil.rmtree(dest)
        shutil.copytree(src, dest)
    else:
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, dest)


def _native_rows(plan: dict[str, Any], selected: set[str]) -> dict[str, list[str]]:
    by_arch: dict[str, list[str]] = {}
    for row in plan.get("build_matrix") or []:
        if not isinstance(row, dict):
            continue
        engine = row.get("engine")
        arch = row.get("arch")
        if engine in selected and arch in ("amd64", "arm64"):
            by_arch.setdefault(str(arch), []).append(str(engine))
    return {arch: sorted(set(engines)) for arch, engines in by_arch.items()}


def catalog_arguments(
    *,
    plan: dict[str, Any],
    stage: Path,
    native_root: Path,
    base_index: Path,
    base_sums: Path,
    out_dir: Path,
    work_dir: Path,
    url_base: str,
    mode: str,
    signing_key: Path | None = None,
    key_id: str = "",
    write_checksums: bool = False,
    publish: bool = False,
    release_repo: str = "",
    expected_base_index_sha256: str = "",
    expected_base_trio_sha256: str = "",
    repo_root: Path = REPO_ROOT,
) -> tuple[list[str], list[Path]]:
    """Return builder argv and staged input paths (does not run the builder)."""
    if mode not in {"assemble", "smoke", "signed"}:
        raise AssembleError(f"unsupported mode {mode!r}")
    full_mode = plan.get("targets_requested") == "all"
    if full_mode:
        plan_arches = [
            str(item) for item in (plan.get("arches") or []) if isinstance(item, str)
        ]
        if set(plan_arches) != {"amd64", "arm64"}:
            raise AssembleError(
                "targets=all requires both amd64 and arm64 so no published "
                f"architecture is dropped (plan arches={plan_arches})"
            )
    if mode == "assemble":
        selected = [str(e) for e in plan.get("assemble_engines") or []]
        data_only = set() if full_mode else {
            str(e) for e in plan.get("assemble_data_only_engines") or []
        }
    elif mode == "smoke":
        selected = [
            item.strip()
            for item in str(plan.get("smoke_catalog_engines", "")).split(",")
            if item.strip()
        ]
        native_engines = set(plan.get("native_engines") or [])
        data_only = set() if full_mode else {
            engine for engine in selected if engine not in native_engines
        }
    else:
        selected = [str(e) for e in plan.get("assemble_engines") or []]
        data_only = set() if full_mode else {
            str(e) for e in plan.get("assemble_data_only_engines") or []
        }
        if signing_key is None:
            raise AssembleError("signed mode requires --signing-key")
    selected = sorted(dict.fromkeys(selected))
    if not selected:
        raise AssembleError("plan selects no engines to build")
    data_manifest_engines = {
        str(e) for e in plan.get("data_manifest_engines") or [] if str(e) in selected
    }
    native_by_arch = _native_rows(plan, set(selected))
    data_root = stage / "data-assets"
    builder = repo_root / "scripts" / "build_plugin_catalog.py"
    argv: list[str] = ["--engines", ",".join(selected)]
    for engine in sorted(data_manifest_engines):
        manifest = data_root / engine / DATA_MANIFEST_FILES[engine]
        if not manifest.is_file():
            raise AssembleError(f"missing built data manifest for {engine}: {manifest}")
        argv.extend(["--data-manifest", f"{engine}={manifest}"])
    for engine in sorted(data_only):
        argv.extend(["--data-only-engine", engine])
    argv.extend(
        [
            "--require-pinned-revisions",
            "--url-base",
            url_base,
            "--out-dir",
            str(out_dir),
            "--work-dir",
            str(work_dir),
            "--force",
        ]
    )
    if not full_mode:
        argv.extend(
            [
                "--base-index",
                str(base_index),
                "--base-sums",
                str(base_sums),
            ]
        )
    if signing_key is None:
        argv.append("--allow-unsigned")
    else:
        argv.extend(["--signing-key", str(signing_key), "--key-id", key_id])
        if write_checksums:
            argv.append("--write-checksums")
        if publish:
            argv.append("--publish")
            if release_repo:
                argv.extend(["--release-repo", release_repo])
            if expected_base_index_sha256:
                argv.extend(
                    ["--expected-base-index-sha256", expected_base_index_sha256]
                )
            if expected_base_trio_sha256:
                argv.extend(
                    ["--expected-base-trio-sha256", expected_base_trio_sha256]
                )

    prepared: list[Path] = []
    for arch in sorted(native_by_arch):
        engines = native_by_arch[arch]
        espeak_new_layout = any(
            (candidate / "espeak-bundle").is_dir()
            for candidate in (
                native_root / f"native-espeak-{arch}",
                native_root / "native-espeak",
                native_root,
            )
        )
        prepared_engines = [
            engine for engine in engines if engine != "espeak" or espeak_new_layout
        ]
        if prepared_engines:
            prep_dir = stage / "prepared-native" / arch
            if prep_dir.exists():
                shutil.rmtree(prep_dir)
            prep_dir.mkdir(parents=True, exist_ok=True)
            cmd = [
                sys.executable,
                "-B",
                str(repo_root / "contrib" / "build" / "smoke" / "prepare_catalog_inputs.py"),
                "--native-root",
                str(native_root),
                "--engines",
                ",".join(prepared_engines),
                "--arch",
                arch,
                "--out",
                str(prep_dir),
            ]
            proc = subprocess.run(cmd, capture_output=True, text=True)
            if proc.returncode != 0:
                raise AssembleError(
                    f"prepare_catalog_inputs failed for {arch}: "
                    f"{(proc.stderr or proc.stdout).strip()[-500:]}"
                )
            for engine in prepared_engines:
                bundle_src = prep_dir / engine
                host_src = prep_dir / "host-requirements" / f"{engine}.host-requirements.json"
                if not bundle_src.is_dir() or not host_src.is_file():
                    raise AssembleError(
                        f"prepared native inputs missing for {engine} {arch}"
                    )
                bundle_dest = stage / "bundles" / arch / engine
                _copy(bundle_src, bundle_dest)
                host_dest = (
                    stage / "host-requirements" / arch / f"{engine}.host-requirements.json"
                )
                _copy(host_src, host_dest)
                argv.extend(
                    [
                        "--bundle",
                        f"{engine}:{arch}={bundle_dest}",
                        "--host-requirements",
                        f"{engine}:{arch}={host_dest}",
                    ]
                )
                prepared.extend([bundle_dest, host_dest])
        if "espeak" in engines and not espeak_new_layout:
            native_dir = native_root / f"native-espeak-{arch}"
            matches = sorted(native_dir.glob(f"espeak-*-linux-{arch}.tar.gz"))
            if len(matches) != 1:
                raise AssembleError(
                    f"expected one espeak archive for {arch} in {native_dir}, got {len(matches)}"
                )
            archive = matches[0]
            sidecar = native_dir / (archive.name + ".sha256")
            host_src = native_dir / "espeak.host-requirements.json"
            if not sidecar.is_file() or not host_src.is_file():
                raise AssembleError(f"espeak native artifact incomplete for {arch}")
            espeak_dir = stage / "espeak" / arch
            espeak_dir.mkdir(parents=True, exist_ok=True)
            for src in (archive, sidecar):
                dest = espeak_dir / src.name
                _copy(src, dest)
                prepared.append(dest)
            host_dest = stage / "host-requirements" / arch / "espeak.host-requirements.json"
            _copy(host_src, host_dest)
            prepared.append(host_dest)
            argv.extend(
                [
                    "--espeak-bundle",
                    f"espeak:{arch}={espeak_dir / archive.name}",
                    "--host-requirements",
                    f"espeak:{arch}={host_dest}",
                ]
            )
    return [str(builder), *argv], prepared


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    build = sub.add_parser("build-catalog", help="run the catalog builder for a plan")
    build.add_argument("--plan", type=Path, required=True)
    build.add_argument("--stage", type=Path, required=True)
    build.add_argument("--native-root", type=Path, default=Path("build/native-artifacts"))
    build.add_argument("--base-index", type=Path, required=True)
    build.add_argument("--base-sums", type=Path, required=True)
    build.add_argument("--out-dir", type=Path, required=True)
    build.add_argument("--work-dir", type=Path, required=True)
    build.add_argument("--url-base", required=True)
    build.add_argument(
        "--mode", choices=("assemble", "smoke", "signed"), required=True
    )
    build.add_argument("--signing-key", type=Path, default=None)
    build.add_argument("--key-id", default="")
    build.add_argument("--write-checksums", action="store_true")
    build.add_argument("--publish", action="store_true")
    build.add_argument("--release-repo", default="")
    build.add_argument("--expected-base-index-sha256", default="")
    build.add_argument("--expected-base-trio-sha256", default="")
    build.add_argument("--repo-root", type=Path, default=REPO_ROOT)
    build.add_argument("--dry-run", action="store_true")
    return parser


def main() -> int:
    args = build_parser().parse_args()
    if args.command != "build-catalog":
        return 2
    try:
        plan = json.loads(args.plan.read_text(encoding="utf-8"))
        if not isinstance(plan, dict):
            raise AssembleError("plan is not an object")
        if args.stage.exists() and args.stage.is_symlink():
            raise AssembleError("stage must not be a symlink")
        (args.stage / "data-assets").mkdir(parents=True, exist_ok=True)
        argv, _prepared = catalog_arguments(
            plan=plan,
            stage=args.stage,
            native_root=args.native_root,
            base_index=args.base_index,
            base_sums=args.base_sums,
            out_dir=args.out_dir,
            work_dir=args.work_dir,
            url_base=args.url_base,
            mode=args.mode,
            signing_key=args.signing_key,
            key_id=args.key_id,
            write_checksums=args.write_checksums,
            publish=args.publish,
            release_repo=args.release_repo,
            expected_base_index_sha256=args.expected_base_index_sha256,
            expected_base_trio_sha256=args.expected_base_trio_sha256,
            repo_root=args.repo_root,
        )
        if args.dry_run:
            print(json.dumps({"argv": argv}, indent=2))
            return 0
        proc = subprocess.run([sys.executable, "-B", *argv])
        return proc.returncode
    except (OSError, json.JSONDecodeError, AssembleError) as exc:
        print(f"assemble error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
