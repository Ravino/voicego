#!/usr/bin/env python3
"""Build a Newfon Rulex data payload from a resolved pinned source tree.

The input is the ``newfon/`` source tree produced by
``scripts/resolve_plugin_inputs.py data --engine newfon`` (or the resolved
output directory that contains it).  The helper copies the tree into a
private build directory, applies the repository's pinned Rulex patches,
builds ``librulexdb-newfon.so.2`` / ``lexholder-ru`` with the same low-level
helpers used by ``cmd/voicego-engine-newfon/build.py``, generates the
``ru_RU.KOI8-R`` locale and ``rulex.db``, and writes the payload expected by
``scripts/build_newfon_data_asset.py``::

    <out-dir>/rulex.db
    <out-dir>/locale/ru_RU.KOI8-R/...

The script does not modify the resolved input or the Newfon build script and
never builds the Go plugin.  Only the Python standard library is used.
"""
from __future__ import annotations

import argparse
import importlib.util
import json
import os
import shutil
import sys
import tempfile
from pathlib import Path
from types import ModuleType

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[2]

PATCH_DIR_REL = Path("cmd") / "voicego-engine-newfon" / "patches"
BUILD_SCRIPT_REL = Path("cmd") / "voicego-engine-newfon" / "build.py"


class PayloadError(RuntimeError):
    """The Newfon data payload cannot be produced safely."""


def _fail(message: str) -> None:
    raise PayloadError(message)


def _load_build_module(repo_root: Path) -> ModuleType:
    build_script = repo_root / BUILD_SCRIPT_REL
    if build_script.is_symlink() or not build_script.is_file():
        _fail(f"missing Newfon build script: {build_script}")
    spec = importlib.util.spec_from_file_location(
        "voicego_newfon_build", build_script
    )
    if spec is None or spec.loader is None:
        _fail(f"cannot load Newfon build script: {build_script}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


def _resolve_source_root(input_path: Path) -> Path:
    root = Path(input_path)
    if root.is_symlink():
        _fail(f"input must not be a symlink: {root}")
    if not root.is_dir():
        _fail(f"input is not a directory: {root}")
    candidates = [root, root / "newfon"]
    for candidate in candidates:
        if (candidate / "src" / "Makefile").is_file():
            return candidate
        if (candidate / "Newfon_core").is_dir() and (candidate / "external").is_dir():
            return candidate
    _fail(
        f"input does not contain a Newfon source tree (src/Makefile, "
        f"Newfon_core, external): {root}"
    )
    raise AssertionError("unreachable")


def _copy_regular_tree(source: Path, destination: Path, *, what: str) -> None:
    source = Path(source)
    destination = Path(destination)
    if destination.exists() or destination.is_symlink():
        _fail(f"{what} destination already exists: {destination}")
    destination.mkdir(mode=0o755, parents=True)
    for dirpath, dirnames, filenames in os.walk(source, followlinks=False):
        rel = Path(dirpath).relative_to(source)
        target_dir = destination / rel
        target_dir.mkdir(parents=True, exist_ok=True)
        os.chmod(target_dir, 0o755)
        for name in dirnames:
            entry = Path(dirpath) / name
            if entry.is_symlink():
                _fail(f"{what} contains a symlink: {entry}")
        for name in filenames:
            entry = Path(dirpath) / name
            if entry.is_symlink() or not entry.is_file():
                _fail(f"{what} contains a non-regular file: {entry}")
            target = target_dir / name
            with entry.open("rb") as src, target.open("xb") as dst:
                shutil.copyfileobj(src, dst)
            os.chmod(target, 0o644)


def _require_regular(root: Path, rel: str, what: str) -> Path:
    path = root / rel
    if path.is_symlink() or not path.is_file():
        _fail(f"{root}: missing {what}: {rel}")
    return path


def _validate_source_tree(stage_root: Path, build: ModuleType) -> None:
    for flag, name in build.RULEX_DATA:
        _require_regular(
            stage_root, f"external/rulex/data/{name}", "Rulex dataset"
        )
    for rel in (
        "external/rulex/src/lexholder.c",
        "external/rulex/src/lexdb.c",
        "external/rulex/src/coder.c",
        "external/rulex/src/lexdb.h",
        "external/rulex/src/coder.h",
        "external/lmdb/libraries/liblmdb/mdb.c",
        "external/lmdb/libraries/liblmdb/midl.c",
        "external/lmdb/libraries/liblmdb/lmdb.h",
        "external/lmdb/libraries/liblmdb/midl.h",
        "Newfon_core/include/newfon_core.h",
        "src/Makefile",
    ):
        _require_regular(stage_root, rel, "Newfon source marker")


def _minimal_env(module: ModuleType, work_root: Path) -> dict[str, str]:
    tmp_dir = work_root / "tmp"
    tmp_dir.mkdir(parents=True, exist_ok=True)
    return module._build_env(None, tmp_dir)


def _toolchain(module: ModuleType, *, locale_mode: str) -> object:
    cc_cmd = os.environ.get("CC") or "cc"
    cc_path = shutil.which(cc_cmd)
    if not cc_path:
        _fail(f"C compiler not found: {cc_cmd!r}")
    ar_cmd = os.environ.get("AR") or "ar"
    ar_path = shutil.which(ar_cmd)
    if not ar_path:
        _fail(f"archiver not found: {ar_cmd!r}")
    git_path = shutil.which("git")
    if not git_path:
        _fail("git not found on PATH")
    localedef_path = shutil.which("localedef")
    if locale_mode == "auto" and not localedef_path:
        _fail(
            "localedef not found on PATH (install the locales package for "
            "--locale auto)"
        )
    locale_path = module.locale_probe_path()
    if locale_path is None:
        _fail("locale_probe.py helper is not available next to build.py")
    return module.Toolchain(
        cc_cmd=cc_cmd,
        cc_path=cc_path,
        ar_cmd=ar_cmd,
        ar_path=ar_path,
        git_path=git_path,
        go_path="",
        ldd_path="",
        readelf_path="",
        localedef_path=localedef_path if locale_mode == "auto" else None,
        locale_path=locale_path,
    )


def build_payload(
    *,
    input_path: Path,
    out_dir: Path,
    repo_root: Path,
    locale: str,
    work_dir: Path | None = None,
) -> dict:
    repo_root = Path(repo_root).resolve()
    out_dir = Path(out_dir)
    if out_dir.exists() or out_dir.is_symlink():
        _fail(f"payload output already exists: {out_dir}")
    input_root = _resolve_source_root(Path(input_path))

    module = _load_build_module(repo_root)
    patch_dir = repo_root / PATCH_DIR_REL
    if not patch_dir.is_dir():
        _fail(f"missing Newfon patch directory: {patch_dir}")

    created_temp_work = work_dir is None
    if work_dir is None:
        parent = repo_root / "build"
        parent.mkdir(parents=True, exist_ok=True)
        work_root = Path(
            tempfile.mkdtemp(prefix=".newfon-data-payload-", dir=str(parent))
        )
    else:
        work_root = Path(work_dir)
        if work_root.exists() or work_root.is_symlink():
            _fail(f"work directory already exists: {work_root}")
        work_root.mkdir(parents=True)
        work_root = work_root.resolve()

    try:
        stage_root = work_root / "stage"
        _copy_regular_tree(input_root, stage_root, what="Newfon source tree")
        _validate_source_tree(stage_root, module)
        patches = module.discover_patches(repo_root)
        if not patches:
            _fail(f"no Newfon patches found in {patch_dir}")
        module.apply_patches(stage_root, patches)

        build_dir = work_root / "build"
        build_dir.mkdir(parents=True, exist_ok=True)
        env = _minimal_env(module, work_root)
        tools = _toolchain(module, locale_mode=locale)

        locale_arg: str | Path = locale
        locale_info = module.prepare_locale(
            locale_arg,
            None,
            work_root,
            tools=tools,
            env=env,
            require_locale=True,
        )
        if not locale_info.bundled or locale_info.canonical_dir is None:
            reason = locale_info.generation_error or "no bundled locale was generated"
            _fail(f"cannot produce bundled ru_RU.KOI8-R locale: {reason}")

        lex_parent, fallback_reason = module._prepare_lexholder_locale(
            locale_info, work_root, tools=tools, env=env
        )
        prefix_flags = module._prefix_flags(stage_root, build_dir)
        module._compile_rulex_library(
            stage_root,
            build_dir,
            tools=tools,
            env=env,
            prefix_flags=prefix_flags,
        )
        lexholder = module._compile_lexholder(
            stage_root,
            build_dir,
            tools=tools,
            env=env,
            prefix_flags=prefix_flags,
            locale_fallback=lex_parent is None and fallback_reason is not None,
        )
        database = module._generate_rulex_db(
            stage_root,
            build_dir,
            lexholder,
            lex_locale_parent=lex_parent,
            env=env,
        )
        if database.is_symlink() or not database.is_file() or database.stat().st_size == 0:
            _fail(f"generated Rulex database is invalid: {database}")

        if out_dir.exists() or out_dir.is_symlink():
            _fail(f"payload output already exists: {out_dir}")
        out_dir.mkdir(parents=True)
        target_db = out_dir / module.RULEX_DB
        with database.open("rb") as src, target_db.open("xb") as dst:
            shutil.copyfileobj(src, dst)
        os.chmod(target_db, 0o644)
        locale_parent = out_dir / "locale"
        locale_parent.mkdir(mode=0o755)
        target_locale = locale_parent / module.LOCALE_NAME
        module.copy_locale_tree(locale_info.canonical_dir, target_locale)

        summary = {
            "payload": str(out_dir.resolve()),
            "rulex_db": str(target_db.resolve()),
            "rulex_db_size": target_db.stat().st_size,
            "locale": str(target_locale.resolve()),
            "locale_files": sum(1 for p in target_locale.rglob("*") if p.is_file()),
            "locale_source": locale_info.source,
            "locale_lexholder_fallback": lex_parent is None
            and fallback_reason is not None,
        }
        return summary
    finally:
        if created_temp_work:
            shutil.rmtree(work_root, ignore_errors=True)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument(
        "--input",
        required=True,
        help="resolved newfon input tree (or its parent containing newfon/)",
    )
    parser.add_argument(
        "--out-dir", required=True, help="new payload directory (must not exist)"
    )
    parser.add_argument(
        "--locale",
        default="auto",
        help="'auto', 'none' or a ru_RU.KOI8-R locale directory (default: auto)",
    )
    parser.add_argument(
        "--repo-root",
        default=str(REPO_ROOT),
        help="voicego repository root containing cmd/voicego-engine-newfon",
    )
    parser.add_argument(
        "--work-dir",
        help="explicit private work directory (kept after the run; must not exist)",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    out_dir = Path(args.out_dir)
    existed = out_dir.exists() or out_dir.is_symlink()
    try:
        summary = build_payload(
            input_path=Path(args.input),
            out_dir=out_dir,
            repo_root=Path(args.repo_root),
            locale=args.locale,
            work_dir=Path(args.work_dir) if args.work_dir else None,
        )
    except Exception as exc:  # noqa: BLE001 - concise CLI failure
        if not existed and out_dir.is_dir() and not out_dir.is_symlink():
            shutil.rmtree(out_dir, ignore_errors=True)
        print(f"build_newfon_data_payload.py: error: {exc}", file=sys.stderr)
        return 1
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
