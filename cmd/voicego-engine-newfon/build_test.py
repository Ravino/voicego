#!/usr/bin/env python3
"""Offline unit tests for cmd/voicego-engine-newfon/build.py.

The tests use temporary git repositories and do not touch the network or any
live audio/daemon processes. Scratch directories live under the repository's
build/ tree and are removed after each test.
"""

from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))
import build  # noqa: E402

REPO_ROOT = HERE.parents[1]
SCRATCH_BASE = REPO_ROOT / "build"


def _git_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    env = dict(os.environ)
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    env["GIT_CONFIG_GLOBAL"] = os.devnull
    env["LC_ALL"] = "C"
    env["LANG"] = "C"
    env["GIT_AUTHOR_DATE"] = "2020-01-02T03:04:05+0000"
    env["GIT_COMMITTER_DATE"] = "2020-01-02T03:04:05+0000"
    if extra:
        env.update(extra)
    return env


def _git(repo: Path, *args: str, check: bool = True, extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
    proc = subprocess.run(
        ["git", "-C", str(repo), *args],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        env=_git_env(extra_env),
    )
    if check and proc.returncode != 0:
        raise AssertionError(
            f"git {' '.join(args)} failed in {repo}: {proc.stderr or proc.stdout}"
        )
    return proc


def _init_repo(path: Path, files: dict[str, str | bytes], message: str = "initial") -> str:
    path.mkdir(parents=True, exist_ok=True)
    subprocess.run(
        ["git", "init", "-q", str(path)],
        check=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=_git_env(),
    )
    _git(path, "config", "user.name", "Build Test")
    _git(path, "config", "user.email", "build-test@example.invalid")
    _git(path, "config", "commit.gpgsign", "false")
    for rel, content in files.items():
        target = path / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, bytes):
            target.write_bytes(content)
        else:
            target.write_text(content, encoding="utf-8")
    _git(path, "add", "-A")
    _git(path, "commit", "-q", "-m", message)
    return _git(path, "rev-parse", "HEAD").stdout.strip()


def _add_gitlink(repo: Path, rel: str, sha: str) -> None:
    _git(repo, "update-index", "--add", "--cacheinfo", f"160000,{sha},{rel}")


def _clone_local(source: Path, dest: Path) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    subprocess.run(
        ["git", "clone", "-q", str(source), str(dest)],
        check=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=_git_env(),
    )
    _git(dest, "config", "user.name", "Build Test")
    _git(dest, "config", "user.email", "build-test@example.invalid")
    _git(dest, "config", "commit.gpgsign", "false")


class BuildTestBase(unittest.TestCase):
    def setUp(self) -> None:
        SCRATCH_BASE.mkdir(parents=True, exist_ok=True)
        self.tmp = Path(tempfile.mkdtemp(prefix="newfon-build-test-", dir=SCRATCH_BASE))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)


class CheckoutFixtureMixin:
    """Create a clean fake Newfon checkout with three cloned submodule repos."""

    def make_checkout_fixture(self, root: Path) -> tuple[Path, tuple[build.Pin, ...], dict[str, Path]]:
        repos = root / "remotes"
        core_remote = repos / "core"
        rulex_remote = repos / "rulex"
        lmdb_remote = repos / "lmdb"
        core_sha = _init_repo(
            core_remote,
            {
                "include/newfon_core.h": "/* core header */\n",
                "src/voices.c": "/* core source */\n",
                "LICENSE": "core license\n",
            },
        )
        rulex_sha = _init_repo(
            rulex_remote,
            {
                "src/coder.c": "int coder(void) { return 1; }\n",
                "src/coder.h": "int coder(void);\n",
                "src/lexdb.c": "/* lexdb */\n",
                "src/lexholder.c": "/* lexholder */\n",
                "LICENSE.LGPL-2": "rulex library license\n",
            },
        )
        lmdb_sha = _init_repo(
            lmdb_remote,
            {
                "libraries/liblmdb/mdb.c": "/* mdb */\n",
                "libraries/liblmdb/midl.c": "/* midl */\n",
                "libraries/liblmdb/lmdb.h": "/* lmdb header */\n",
                "libraries/liblmdb/midl.h": "/* midl header */\n",
                "libraries/liblmdb/LICENSE": "lmdb license\n",
            },
        )
        top = root / "newfon"
        top.mkdir(parents=True)
        subprocess.run(
            ["git", "init", "-q", str(top)],
            check=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=_git_env(),
        )
        _git(top, "config", "user.name", "Build Test")
        _git(top, "config", "user.email", "build-test@example.invalid")
        _git(top, "config", "commit.gpgsign", "false")
        (top / "README.md").write_text("committed readme\n", encoding="utf-8")
        (top / "src").mkdir()
        (top / "src/main.c").write_text("int main(void) { return 0; }\n", encoding="utf-8")
        (top / ".gitmodules").write_text(
            "[submodule \"Newfon_core\"]\n\tpath = Newfon_core\n\turl = https://example.invalid/core\n"
            "[submodule \"external/rulex\"]\n\tpath = external/rulex\n\turl = https://example.invalid/rulex\n"
            "[submodule \"external/lmdb\"]\n\tpath = external/lmdb\n\turl = https://example.invalid/lmdb\n",
            encoding="utf-8",
        )
        _git(top, "add", "README.md", "src/main.c", ".gitmodules")
        _add_gitlink(top, "Newfon_core", core_sha)
        _add_gitlink(top, "external/rulex", rulex_sha)
        _add_gitlink(top, "external/lmdb", lmdb_sha)
        _git(top, "commit", "-q", "-m", "top")
        top_sha = _git(top, "rev-parse", "HEAD").stdout.strip()
        _clone_local(core_remote, top / "Newfon_core")
        _clone_local(rulex_remote, top / "external/rulex")
        _clone_local(lmdb_remote, top / "external/lmdb")
        pins = (
            build.Pin("newfon", "", "https://example.invalid/newfon.git", top_sha, "newfon"),
            build.Pin("Newfon_core", "Newfon_core", "https://example.invalid/core", core_sha, "core"),
            build.Pin("external/rulex", "external/rulex", "https://example.invalid/rulex", rulex_sha, "rulex"),
            build.Pin("external/lmdb", "external/lmdb", "https://example.invalid/lmdb", lmdb_sha, "lmdb"),
        )
        remotes = {
            "newfon": top,
            "Newfon_core": core_remote,
            "external/rulex": rulex_remote,
            "external/lmdb": lmdb_remote,
        }
        return top, pins, remotes


class PinAndCleanlinessTests(BuildTestBase, CheckoutFixtureMixin):
    def test_clean_checkout_passes(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        build.verify_checkout(top, pins=pins)

    def test_wrong_top_level_pin_is_rejected(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        bad_pins = (build.Pin("newfon", "", pins[0].url, "0" * 40, "newfon"), *pins[1:])
        with self.assertRaises(build.BuildError) as ctx:
            build.verify_checkout(top, pins=bad_pins)
        message = str(ctx.exception)
        self.assertIn("top-level Newfon", message)
        self.assertIn("0" * 40, message)
        self.assertIn(pins[0].revision, message)

    def test_wrong_submodule_pin_is_rejected(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        bad = list(pins)
        bad[2] = build.Pin(
            "external/rulex",
            "external/rulex",
            pins[2].url,
            "f" * 40,
            "rulex",
        )
        with self.assertRaises(build.BuildError) as ctx:
            build.verify_checkout(top, pins=tuple(bad))
        message = str(ctx.exception)
        self.assertIn("external/rulex", message)
        self.assertIn("f" * 40, message)
        self.assertIn(pins[2].revision, message)

    def test_malformed_pins_are_rejected_before_git_or_network(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        for bad in ("", "abc", "0" * 39, "0" * 41, "A" * 40, "g" * 40):
            bad_top = (
                build.Pin("newfon", "", pins[0].url, bad, "newfon"),
                *pins[1:],
            )
            with self.assertRaises(build.BuildError) as ctx:
                build.verify_checkout(top, pins=bad_top)
            self.assertIn("invalid pinned revision", str(ctx.exception))
            self.assertIn("top-level Newfon", str(ctx.exception))
            bad_sub = list(pins)
            bad_sub[2] = build.Pin(
                "external/rulex", "external/rulex", pins[2].url, bad, "rulex"
            )
            with self.assertRaises(build.BuildError) as ctx:
                build.verify_checkout(top, pins=tuple(bad_sub))
            self.assertIn("invalid pinned revision", str(ctx.exception))
            self.assertIn("external/rulex", str(ctx.exception))
        dest = self.tmp / "clone-bad"
        with self.assertRaises(build.BuildError) as ctx:
            build.clone_pinned("https://example.invalid/x.git", "main", dest)
        self.assertIn("invalid pinned revision", str(ctx.exception))
        self.assertFalse(dest.exists())
        with self.assertRaises(build.BuildError) as ctx:
            build.require_revision(top, "not-a-sha")
        self.assertIn("invalid pinned revision", str(ctx.exception))

    def test_missing_submodule_is_rejected(self) -> None:
        top_sha = _init_repo(self.tmp / "minimal", {"README.md": "x\n"})
        pins = (
            build.Pin("newfon", "", "u", top_sha, "newfon"),
            build.Pin("Newfon_core", "Newfon_core", "u", top_sha, "core"),
        )
        with self.assertRaises(build.BuildError) as ctx:
            build.verify_checkout(self.tmp / "minimal", pins=pins)
        self.assertIn("missing Newfon submodule Newfon_core", str(ctx.exception))

    def test_dirty_tracked_file_rejected(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        (top / "README.md").write_text("local modification\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.verify_checkout(top, pins=pins)
        self.assertIn("not clean", str(ctx.exception))
        self.assertIn("README.md", str(ctx.exception))

    def test_untracked_file_rejected(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        (top / "stray-untracked.txt").write_text("stray\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.verify_checkout(top, pins=pins)
        message = str(ctx.exception)
        self.assertIn("not clean", message)
        self.assertIn("stray-untracked.txt", message)

    def test_untracked_file_in_submodule_rejected(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        (top / "external/rulex/src/stray.txt").write_text("stray\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.verify_checkout(top, pins=pins)
        self.assertIn("not clean", str(ctx.exception))
        self.assertIn("stray.txt", str(ctx.exception))

    def test_staged_change_rejected(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        (top / "src/main.c").write_text("int main(void) { return 2; }\n", encoding="utf-8")
        _git(top, "add", "src/main.c")
        with self.assertRaises(build.BuildError):
            build.verify_checkout(top, pins=pins)

    def test_require_revision_rejects_directory_nested_in_repo(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        with self.assertRaises(build.BuildError) as ctx:
            build.require_revision(top / "src", pins[0].revision)
        self.assertIn("not a git checkout", str(ctx.exception))

    def test_source_date_epoch_override_and_commit_time(self) -> None:
        top, _pins, _remotes = self.make_checkout_fixture(self.tmp)
        # Fixture commits use 2020-01-02T03:04:05+0000.
        self.assertEqual(build.source_date_epoch(top), 1577934245)
        with mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "12345"}):
            self.assertEqual(build.source_date_epoch(top), 12345)
        with mock.patch.dict(os.environ, {"SOURCE_DATE_EPOCH": "not-a-number"}):
            with self.assertRaises(build.BuildError):
                build.source_date_epoch(top)


class ArchiveStagingTests(BuildTestBase, CheckoutFixtureMixin):
    def test_archive_staging_uses_only_tracked_head_and_handles_gitlink_placeholders(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        # Make working-tree changes that must never appear in the staged tree.
        (top / "README.md").write_text("dirty modified readme\n", encoding="utf-8")
        (top / "untracked-top.txt").write_text("untracked top\n", encoding="utf-8")
        rulex = top / "external/rulex"
        (rulex / "src/coder.c").write_text("/* dirty coder */\n", encoding="utf-8")
        (rulex / "src/untracked-rulex.txt").write_text("untracked rulex\n", encoding="utf-8")

        stage = self.tmp / "stage" / "newfon"
        sub_repos = [(pin.path, top / pin.path) for pin in pins[1:]]
        build.stage_sources(top, sub_repos, stage)

        self.assertEqual((stage / "README.md").read_text(encoding="utf-8"), "committed readme\n")
        self.assertFalse((stage / "untracked-top.txt").exists())
        self.assertEqual(
            (stage / "external/rulex/src/coder.c").read_text(encoding="utf-8"),
            "int coder(void) { return 1; }\n",
        )
        self.assertFalse((stage / "external/rulex/src/untracked-rulex.txt").exists())
        self.assertEqual(
            (stage / "Newfon_core/include/newfon_core.h").read_text(encoding="utf-8"),
            "/* core header */\n",
        )
        self.assertFalse((stage / ".git").exists())
        build.assert_no_symlinks(stage)

    def test_archive_staging_rejects_tracked_symlink(self) -> None:
        repo = self.tmp / "symlink-repo"
        repo.mkdir()
        subprocess.run(
            ["git", "init", "-q", str(repo)],
            check=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=_git_env(),
        )
        _git(repo, "config", "user.name", "Build Test")
        _git(repo, "config", "user.email", "build-test@example.invalid")
        (repo / "real.txt").write_text("real\n", encoding="utf-8")
        os.symlink("real.txt", repo / "link.txt")
        _git(repo, "add", "real.txt", "link.txt")
        _git(repo, "commit", "-q", "-m", "symlink")
        with self.assertRaises(build.BuildError) as ctx:
            build.extract_git_archive(repo, self.tmp / "symlink-stage")
        self.assertIn("symlink", str(ctx.exception).lower())


class PatchTests(BuildTestBase, CheckoutFixtureMixin):
    def _patch_repo_root(self, patch_text: str, name: str = "rulex-bounds.patch") -> Path:
        repo_root = self.tmp / ("repo-root-" + name.replace(".", "-"))
        patch_dir = repo_root / "cmd/voicego-engine-newfon/patches"
        patch_dir.mkdir(parents=True, exist_ok=True)
        (patch_dir / name).write_text(patch_text, encoding="utf-8")
        return repo_root

    def _make_diff(self, original: str, modified: str, rel: str = "external/rulex/src/coder.c") -> str:
        repo = self.tmp / "diff-source"
        if repo.exists():
            shutil.rmtree(repo)
        sha = _init_repo(repo, {rel: original})
        self.assertTrue(sha)
        (repo / rel).write_text(modified, encoding="utf-8")
        return _git(repo, "diff").stdout

    def test_successful_patch_applies_only_to_staged_copy(self) -> None:
        top, pins, _remotes = self.make_checkout_fixture(self.tmp)
        stage = self.tmp / "stage" / "newfon"
        sub_repos = [(pin.path, top / pin.path) for pin in pins[1:]]
        build.stage_sources(top, sub_repos, stage)
        original_source = (top / "external/rulex/src/coder.c").read_text(encoding="utf-8")
        original_stage = (stage / "external/rulex/src/coder.c").read_text(encoding="utf-8")
        # Change the file size too: git's stat cache may otherwise consider a
        # same-size, same-second rewrite unchanged and emit an empty diff.
        patch_text = self._make_diff(
            original_source,
            "int coder(void) { return 33; }\n",
        )
        repo_root = self._patch_repo_root(patch_text)
        (repo_root / "cmd/voicego-engine-newfon/patches/ignored.txt").write_text("ignore\n", encoding="utf-8")
        patches = build.discover_patches(repo_root)
        self.assertEqual(len(patches), 1)
        self.assertEqual(
            patches[0].rel_path,
            "cmd/voicego-engine-newfon/patches/rulex-bounds.patch",
        )
        self.assertEqual(patches[0].sha256, build.file_sha256(patches[0].path))

        records = build.apply_patches(stage, patches)
        self.assertEqual(
            records,
            [{"path": patches[0].rel_path, "sha256": patches[0].sha256}],
        )
        self.assertEqual(
            (stage / "external/rulex/src/coder.c").read_text(encoding="utf-8"),
            "int coder(void) { return 33; }\n",
        )
        # The pinned source checkout is never modified.
        self.assertEqual(
            (top / "external/rulex/src/coder.c").read_text(encoding="utf-8"),
            original_source,
        )
        self.assertEqual(original_stage, original_source)
        self.assertEqual(
            _git(top, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none").stdout,
            "",
        )
        self.assertEqual(
            _git(stage, "status").returncode != 0 if (stage / ".git").exists() else True,
            True,
        )

    def test_patch_apply_failure_is_rejected_with_instructions(self) -> None:
        stage = self.tmp / "stage"
        (stage / "external/rulex/src").mkdir(parents=True)
        (stage / "external/rulex/src/coder.c").write_text("int coder(void) { return 1; }\n", encoding="utf-8")
        patch_text = (
            "diff --git a/external/rulex/src/coder.c b/external/rulex/src/coder.c\n"
            "--- a/external/rulex/src/coder.c\n"
            "+++ b/external/rulex/src/coder.c\n"
            "@@ -1,1 +1,1 @@\n"
            "-int coder(void) { return 999; }\n"
            "+int coder(void) { return 3; }\n"
        )
        repo_root = self._patch_repo_root(patch_text)
        patches = build.discover_patches(repo_root)
        with self.assertRaises(build.BuildError) as ctx:
            build.apply_patches(stage, patches)
        message = str(ctx.exception)
        self.assertIn("rulex-bounds.patch", message)
        self.assertIn("does not apply", message)
        self.assertIn("Refresh", message)
        self.assertEqual(
            (stage / "external/rulex/src/coder.c").read_text(encoding="utf-8"),
            "int coder(void) { return 1; }\n",
        )

    def test_patch_changed_after_discovery_is_rejected(self) -> None:
        stage = self.tmp / "stage"
        stage.mkdir()
        repo_root = self._patch_repo_root("irrelevant\n")
        patches = build.discover_patches(repo_root)
        patches[0].path.write_text("changed\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.apply_patches(stage, patches)
        self.assertIn("changed while building", str(ctx.exception))


def _make_bundle(
    root: Path, *, with_license: bool = True, with_data: bool = True
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    os.chmod(root, 0o755)
    files = {
        "voicego-engine-newfon": (b"#!/bin/sh\nexit 0\n", 0o755),
        "lib/librulexdb-newfon.so.2": (b"fake shared library\n", 0o644),
        "newfon.example.toml": (b"[speech]\n", 0o644),
    }
    if with_data:
        files["rulex.db"] = (b"fake rulex database\n", 0o644)
    if with_license:
        files["Newfon_core-LICENSE.txt"] = (b"license\n", 0o644)
    for rel, (content, mode) in files.items():
        target = root / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        if target.parent != root:
            os.chmod(target.parent, 0o755)
        target.write_bytes(content)
        os.chmod(target, mode)
    return root


def _test_tool_versions() -> dict[str, str]:
    return {
        "cc": "cc (test) 1.0",
        "ar": "ar (test) 1.0",
        "go": "go version go1.24.4 test",
        "git": "git version 2.0.0 test",
        "ldd": "ldd (test) 1.0",
        "readelf": "readelf (test) 1.0",
        "localedef": "localedef (test) 1.0",
        "locale": "locale (test) 1.0",
    }


def _test_patch_records(repo_root: Path = REPO_ROOT) -> list[dict[str, str]]:
    return [
        {"path": patch.rel_path, "sha256": patch.sha256}
        for patch in build.discover_patches(repo_root)
    ]


def _test_metadata(
    root: Path,
    *,
    repo_root: Path = REPO_ROOT,
    keep_tools: bool | None = None,
    locale_bundled: bool | None = None,
) -> dict:
    tools = _test_tool_versions()
    if keep_tools is None:
        keep_tools = (root / build.LEXHOLDER_BIN).is_file()
    if locale_bundled is None:
        locale_dir = root / "locale" / build.LOCALE_NAME
        locale_bundled = locale_dir.is_dir() and any(
            p.is_file() for p in locale_dir.rglob("*")
        )
    if locale_bundled:
        locale = {
            "requested": "auto",
            "bundled": True,
            "source": "provided",
            "system": False,
            "system_charmap": "ANSI_X3.4-1968",
            "available": True,
            "path": f"locale/{build.LOCALE_NAME}",
            "verified": True,
            "lexholder_locale": build.LOCALE_CHARSET_NAME,
            "lexholder_fallback": False,
        }
    else:
        locale = {
            "requested": "none",
            "bundled": False,
            "source": None,
            "system": False,
            "system_charmap": "ANSI_X3.4-1968",
            "available": False,
            "path": None,
            "verified": False,
            "lexholder_locale": build.LOCALE_CHARSET_NAME,
            "lexholder_fallback": False,
        }
    db_path = root / build.RULEX_DB
    metadata = {
        "engine": "newfon",
        "plugin_version": build._detect_plugin_version(repo_root),
        "newfon_revision": build.NEWFON_REVISION,
        "pins": build.pins_metadata(),
        "tags": ["newfon"],
        "c_compiler": tools["cc"],
        "go_version": tools["go"],
        "tools": tools,
        "build": {
            "race": False,
            "asan": False,
            "skip_tests": False,
            "keep_tools": bool(keep_tools),
            "source_date_epoch": 12345,
        },
        "patches": _test_patch_records(repo_root),
    }
    if db_path.is_file():
        metadata["rulex_db"] = {
            "path": build.RULEX_DB,
            "sha256": build.file_sha256(db_path),
            "bytes": db_path.stat().st_size,
        }
    locale_dir = root / "locale"
    if db_path.is_file() or locale_bundled or locale_dir.exists():
        metadata["locale"] = locale
    return metadata


def _write_test_manifest(
    root: Path,
    *,
    repo_root: Path = REPO_ROOT,
    keep_tools: bool | None = None,
    locale_bundled: bool | None = None,
    mutate=None,
) -> dict:
    metadata = _test_metadata(
        root,
        repo_root=repo_root,
        keep_tools=keep_tools,
        locale_bundled=locale_bundled,
    )
    if mutate is not None:
        mutate(metadata)
    build.write_manifest(root, metadata)
    return json.loads((root / "manifest.json").read_text(encoding="utf-8"))


def _rewrite_manifest(root: Path, mutate) -> dict:
    path = root / "manifest.json"
    manifest = json.loads(path.read_text(encoding="utf-8"))
    mutate(manifest)
    path.write_text(json.dumps(manifest), encoding="utf-8")
    return manifest


def _write_fake_link_tools(directory: Path) -> tuple[Path, Path]:
    directory.mkdir(parents=True, exist_ok=True)
    ldd_script = directory / "fake-ldd"
    readelf_script = directory / "fake-readelf"
    ldd_script.write_text(
        f"#!{sys.executable}\n"
        "import os, sys\n"
        "binary = sys.argv[1]\n"
        "name = os.path.basename(binary)\n"
        "mode = os.environ.get('FAKE_LINK_MODE', 'ok')\n"
        "is_exec = name != 'librulexdb-newfon.so.2'\n"
        "if mode == 'unresolved' and name == 'lexholder-ru':\n"
        "    print('librulexdb-newfon.so.2 => not found')\n"
        "    raise SystemExit(0)\n"
        "if is_exec and not (mode == 'lexholder_missing' and name == 'lexholder-ru'):\n"
        "    target = ('/tmp/outside/librulexdb-newfon.so.2'\n"
        "              if mode == 'outside' and name == 'lexholder-ru'\n"
        "              else os.path.join(os.path.dirname(binary), 'lib', 'librulexdb-newfon.so.2'))\n"
        "    print(f'\\tlibrulexdb-newfon.so.2 => {target} (0x0000000000000000)')\n"
        "print('\\tlibc.so.6 => /lib/x86_64-linux-gnu/libc.so.6 (0x0000000000000000)')\n",
        encoding="utf-8",
    )
    readelf_script.write_text(
        f"#!{sys.executable}\n"
        "import os, sys\n"
        "binary = sys.argv[-1]\n"
        "name = os.path.basename(binary)\n"
        "mode = os.environ.get('FAKE_LINK_MODE', 'ok')\n"
        "is_exec = name != 'librulexdb-newfon.so.2'\n"
        "if '--version-info' in sys.argv:\n"
        "    print(\"Version needs section '.gnu.version_r' contains 1 entry:\")\n"
        "    print('  0x0010: Version: 1  File: libc.so.6  Cnt: 1')\n"
        "    print('  0x0020: Name: GLIBC_2.17  Flags: none  Version: 2')\n"
        "    raise SystemExit(0)\n"
        "need_rulex = is_exec and not (\n"
        "    mode == 'lexholder_missing' and name == 'lexholder-ru'\n"
        ")\n"
        "if mode == 'no_needed' and name == 'lexholder-ru':\n"
        "    pass\n"
        "else:\n"
        "    if need_rulex:\n"
        "        print(' 0x0001 (NEEDED) Shared library: [librulexdb-newfon.so.2]')\n"
        "    if mode == 'bad_needed' and name == 'lexholder-ru':\n"
        "        print(' 0x0002 (NEEDED) Shared library: [libespeak-ng.so.1]')\n"
        "    elif mode == 'unexpected_dep' and name == 'lexholder-ru':\n"
        "        print(' 0x0002 (NEEDED) Shared library: [libevil.so.1]')\n"
        "    elif mode == 'arch_loader':\n"
        "        loader = os.environ.get('FAKE_LOADER_NAME', 'ld-linux-aarch64.so.1')\n"
        "        print(f' 0x0002 (NEEDED) Shared library: [{loader}]')\n"
        "    print(' 0x0003 (NEEDED) Shared library: [libc.so.6]')\n"
        "if is_exec and not (mode in ('no_rpath', 'lexholder_no_rpath') and name == 'lexholder-ru'):\n"
        "    print(' 0x0004 (RUNPATH) Library runpath: [$ORIGIN/lib:$ORIGIN]')\n"
        "elif not is_exec:\n"
        "    print(' 0x0004 (RUNPATH) Library runpath: [$ORIGIN]')\n",
        encoding="utf-8",
    )
    os.chmod(ldd_script, 0o755)
    os.chmod(readelf_script, 0o755)
    return ldd_script, readelf_script


def _fake_link_tools(directory: Path) -> build.Toolchain:
    ldd_script, readelf_script = _write_fake_link_tools(directory)
    return build.Toolchain(
        cc_cmd="cc",
        cc_path="/usr/bin/cc",
        ar_cmd="ar",
        ar_path="/usr/bin/ar",
        git_path="/usr/bin/git",
        go_path="/usr/bin/go",
        ldd_path=str(ldd_script),
        readelf_path=str(readelf_script),
        localedef_path=None,
        locale_path=None,
        versions=_test_tool_versions(),
    )


def _elf_header(
    machine: int,
    *,
    elf_class: int = 2,
    data_encoding: int = 1,
    magic: bytes = b"\x7fELF",
) -> bytes:
    header = bytearray(64)
    header[0:4] = magic
    header[4] = elf_class
    header[5] = data_encoding
    header[16:18] = (3).to_bytes(2, "little")  # ET_DYN
    header[18:20] = machine.to_bytes(2, "little")
    return bytes(header)


def _make_license_stage(stage_root: Path) -> None:
    for rel_source, _bundle_name in build.LICENSE_FILES:
        target = stage_root / rel_source
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(f"license text for {rel_source}\n", encoding="utf-8")


class WorktreeExampleConfigTests(BuildTestBase):
    def test_reads_working_tree_template_when_checkout_is_dirty(self) -> None:
        repo = self.tmp / "repo"
        _init_repo(
            repo,
            {build.EXAMPLE_CONFIG_REL.as_posix(): "committed example\n"},
        )
        (repo / build.EXAMPLE_CONFIG_REL).write_text(
            "dirty worktree example\n", encoding="utf-8"
        )
        self.assertEqual(
            build.read_worktree_example_config(repo),
            b"dirty worktree example\n",
        )

    def test_real_repository_template_is_seed_compatible(self) -> None:
        template = REPO_ROOT / build.EXAMPLE_CONFIG_REL
        data = build.read_worktree_example_config(REPO_ROOT)
        self.assertTrue(data)
        self.assertEqual(data, template.read_bytes())

        active: dict[str, str] = {}
        for raw in data.decode("utf-8").splitlines():
            line = raw.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            key = key.strip()
            if "." in key or "[" in key:
                continue
            active[key] = value.split("#", 1)[0].strip()
        self.assertEqual(active.get("use_rulex"), "false")
        self.assertNotIn("data_path", active)
        self.assertNotIn("rulex_dictionary", active)

    def test_rejects_missing_empty_and_non_regular_example(self) -> None:
        missing = self.tmp / "missing"
        missing.mkdir()
        with self.assertRaises(build.BuildError) as ctx:
            build.read_worktree_example_config(missing)
        self.assertIn("not a regular file", str(ctx.exception))

        empty = self.tmp / "empty"
        example = empty / build.EXAMPLE_CONFIG_REL
        example.parent.mkdir(parents=True)
        example.write_bytes(b"")
        with self.assertRaises(build.BuildError) as ctx:
            build.read_worktree_example_config(empty)
        self.assertIn("is empty", str(ctx.exception))

        directory = self.tmp / "directory"
        example_dir = directory / build.EXAMPLE_CONFIG_REL
        example_dir.mkdir(parents=True)
        with self.assertRaises(build.BuildError) as ctx:
            build.read_worktree_example_config(directory)
        self.assertIn("not a regular file", str(ctx.exception))

        repo = self.tmp / "symlink"
        (repo / "cmd/voicego-engine-newfon").mkdir(parents=True)
        (repo / "real.toml").write_text("real\n", encoding="utf-8")
        os.symlink("../../real.toml", repo / build.EXAMPLE_CONFIG_REL)
        with self.assertRaises(build.BuildError) as ctx:
            build.read_worktree_example_config(repo)
        self.assertIn("not a regular file", str(ctx.exception))


class ManifestMetadataTests(BuildTestBase):
    def test_validation_rejects_empty_license_file(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        (bundle / "Newfon_core-LICENSE.txt").write_bytes(b"")
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("license file is empty", str(ctx.exception))

    def test_validation_rejects_inconsistent_metadata(self) -> None:
        cases: list[tuple[str, object, str]] = []

        def case(name: str, mutate, expected: str) -> None:
            cases.append((name, mutate, expected))

        def setter(path: tuple[str, ...], value):
            def mutate(manifest: dict) -> None:
                target = manifest
                for key in path[:-1]:
                    target = target[key]
                target[path[-1]] = value
            return mutate

        case("engine", setter(("engine",), "other"), "engine must be 'newfon'")
        case(
            "plugin_version",
            setter(("plugin_version",), "9.9.9"),
            "does not match engine source version",
        )
        case(
            "pin revision",
            lambda m: m["pins"]["newfon"].__setitem__("revision", "1" * 40),
            "pin 'newfon' revision mismatch",
        )
        case(
            "pin shape",
            lambda m: m["pins"]["external/rulex"].pop("url"),
            "must have exactly path, url and revision",
        )
        case(
            "tags",
            setter(("tags",), ["newfon", "extra"]),
            "tags must be ['newfon']",
        )
        case(
            "tools missing key",
            lambda m: m["tools"].pop("ldd"),
            "tools must list exactly",
        )
        case(
            "tools empty value",
            setter(("tools", "cc"), ""),
            "tool version for 'cc'",
        )
        case(
            "c_compiler mismatch",
            setter(("c_compiler",), "different cc"),
            "c_compiler",
        )
        case(
            "go_version mismatch",
            setter(("go_version",), "different go"),
            "go_version",
        )
        case(
            "build key missing",
            lambda m: m["build"].pop("asan"),
            "manifest build must contain exactly",
        )
        case(
            "build keep_tools mismatch",
            setter(("build", "keep_tools"), True),
            "keep_tools is true but lexholder-ru is missing",
        )
        case(
            "patches empty",
            setter(("patches",), []),
            "patches must be a non-empty list",
        )
        case(
            "patch hash malformed",
            lambda m: m["patches"][0].__setitem__("sha256", "z" * 64),
            "invalid patch sha256",
        )
        case(
            "patch hash mismatch",
            lambda m: m["patches"][0].__setitem__("sha256", "0" * 64),
            "patch list does not match tracked patch files",
        )
        case(
            "rulex db hash mismatch",
            setter(("rulex_db", "sha256"), "0" * 64),
            "rulex_db.sha256 does not match files entry",
        )
        case(
            "rulex db bytes mismatch",
            setter(("rulex_db", "bytes"), 999),
            "rulex_db.bytes",
        )
        case(
            "locale bundled no files",
            lambda m: m["locale"].update(
                {
                    "bundled": True,
                    "available": True,
                    "source": "provided",
                    "path": f"locale/{build.LOCALE_NAME}",
                    "verified": True,
                }
            ),
            "no locale files are listed",
        )
        case(
            "locale system charmap mismatch",
            lambda m: m["locale"].update({"system": True, "available": True}),
            "system is true but system_charmap",
        )
        case(
            "locale lexholder mismatch",
            lambda m: m["locale"].update({"lexholder_fallback": True}),
            "lexholder_locale must be 'C-fallback'",
        )
        case(
            "locale available mismatch",
            setter(("locale", "available"), True),
            "locale.available must equal bundled or system",
        )

        for index, (name, mutate, expected) in enumerate(cases):
            with self.subTest(case=name):
                bundle = _make_bundle(self.tmp / f"case-{index}")
                manifest = _write_test_manifest(bundle)
                mutate(manifest)
                (bundle / "manifest.json").write_text(
                    json.dumps(manifest), encoding="utf-8"
                )
                with self.assertRaises(build.BuildError) as ctx:
                    build.validate_bundle(bundle)
                self.assertIn(expected, str(ctx.exception))

    def test_validation_checks_locale_files_and_expected_file_modes(self) -> None:
        bundle = _make_bundle(self.tmp / "locale-bundle")
        locale_root = bundle / "locale"
        locale_file = locale_root / build.LOCALE_NAME / "LC_CTYPE"
        locale_file.parent.mkdir(parents=True)
        os.chmod(locale_root, 0o755)
        os.chmod(locale_file.parent, 0o755)
        locale_file.write_bytes(b"KOI8-R locale data\n")
        os.chmod(locale_file, 0o644)
        _write_test_manifest(bundle)
        build.validate_bundle(bundle)

        # A locale file with an unexpected mode must fail even if the manifest
        # records the same mode.
        os.chmod(locale_file, 0o600)
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("unexpected mode for locale file", str(ctx.exception))

        # Locale entries contradict a non-bundled manifest.
        os.chmod(locale_file, 0o644)
        manifest = _write_test_manifest(bundle)
        manifest["locale"].update(
            {
                "bundled": False,
                "available": False,
                "source": None,
                "path": None,
                "verified": False,
            }
        )
        (bundle / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("locale files but locale.bundled is false", str(ctx.exception))

        # Known non-locale bundle files also have fixed expected modes.
        mode_bundle = _make_bundle(self.tmp / "mode-bundle")
        os.chmod(mode_bundle / build.RULEX_LIB_REL, 0o600)
        _write_test_manifest(mode_bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(mode_bundle)
        self.assertIn("unexpected mode for lib/librulexdb-newfon.so.2", str(ctx.exception))

    def test_optional_lexholder_is_hashed_and_mode_checked(self) -> None:
        bundle = _make_bundle(self.tmp / "lex-bundle")
        lexholder = bundle / "lexholder-ru"
        lexholder.write_bytes(b"fake lexholder binary\n")
        os.chmod(lexholder, 0o755)
        manifest = _write_test_manifest(bundle)
        self.assertEqual(manifest["files"]["lexholder-ru"]["mode"], "0755")
        self.assertEqual(
            manifest["files"]["lexholder-ru"]["sha256"],
            build.file_sha256(lexholder),
        )
        build.validate_bundle(bundle)

        # Tampered optional binary is caught by the manifest hash check.
        lexholder.write_bytes(b"tampered lexholder binary\n")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("sha256 mismatch for lexholder-ru", str(ctx.exception))

        # Wrong mode is rejected even when recorded consistently.
        lexholder.write_bytes(b"fake lexholder binary\n")
        os.chmod(lexholder, 0o644)
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("unexpected mode for lexholder-ru", str(ctx.exception))

        # Empty optional binary is rejected.
        os.chmod(lexholder, 0o755)
        lexholder.write_bytes(b"")
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("lexholder-ru is empty", str(ctx.exception))

    def test_lexholder_listed_without_keep_tools_is_rejected(self) -> None:
        bundle = _make_bundle(self.tmp / "lex-mismatch")
        lexholder = bundle / "lexholder-ru"
        lexholder.write_bytes(b"fake lexholder binary\n")
        os.chmod(lexholder, 0o755)
        manifest = _write_test_manifest(bundle)
        manifest["build"]["keep_tools"] = False
        (bundle / "manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("build.keep_tools is false", str(ctx.exception))

    def test_metadata_plugin_version_and_patches_use_repo_root(self) -> None:
        repo_root = self.tmp / "repo-root"
        patch_dir = repo_root / build.PATCH_DIR_REL
        patch_dir.mkdir(parents=True)
        patch_file = patch_dir / "rulex-bounds.patch"
        patch_file.write_text("test patch\n", encoding="utf-8")
        engine = repo_root / build.ENGINE_SOURCE_REL
        engine.parent.mkdir(parents=True, exist_ok=True)
        engine.write_text('PluginVersion: "1.2.3",\n', encoding="utf-8")
        bundle = _make_bundle(self.tmp / "repo-bundle")
        manifest = _write_test_manifest(bundle, repo_root=repo_root)
        build.validate_bundle(bundle, repo_root=repo_root)
        self.assertEqual(manifest["plugin_version"], "1.2.3")
        self.assertEqual(
            manifest["patches"],
            [{"path": patch_file.relative_to(repo_root).as_posix(),
              "sha256": build.file_sha256(patch_file)}],
        )
        # A different repo root changes the expected version/patch hash.
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle, repo_root=REPO_ROOT)
        self.assertIn("does not match", str(ctx.exception))
        patch_file.write_text("changed patch\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle, repo_root=repo_root)
        self.assertIn("patch list does not match tracked patch files", str(ctx.exception))


class BundleLinkageAndAssemblyTests(BuildTestBase):
    def _linkage_bundle(self, root: Path, *, with_lexholder: bool = True) -> Path:
        root.mkdir(parents=True, exist_ok=True)
        (root / build.PLUGIN_BIN).write_bytes(b"plugin\n")
        (root / build.RULEX_LIB_DIR).mkdir(parents=True, exist_ok=True)
        os.chmod(root / build.RULEX_LIB_DIR, 0o755)
        (root / build.RULEX_LIB_REL).write_bytes(b"library\n")
        if with_lexholder:
            (root / build.LEXHOLDER_BIN).write_bytes(b"lexholder\n")
        return root

    def test_linkage_covers_optional_lexholder(self) -> None:
        tools = _fake_link_tools(self.tmp / "fake-tools")
        bundle = self._linkage_bundle(self.tmp / "bundle-ok")
        build._check_bundle_linkage(bundle, tools=tools, env={"FAKE_LINK_MODE": "ok"})

        cases = [
            ("lexholder_missing", "lexholder-ru does not link to librulexdb-newfon.so.2"),
            ("bad_needed", "lexholder-ru linkage must not link TTS library libespeak-ng.so.1"),
            ("unexpected_dep", "lexholder-ru linkage has unexpected shared dependency libevil.so.1"),
            ("unresolved", "lexholder-ru linkage has unresolved libraries"),
            ("outside", "lexholder-ru resolves librulexdb-newfon.so.2 outside the bundle"),
            ("lexholder_no_rpath", "lexholder-ru has no RUNPATH/RPATH for $ORIGIN"),
        ]
        for mode, expected in cases:
            with self.subTest(mode=mode):
                with self.assertRaises(build.BuildError) as ctx:
                    build._check_bundle_linkage(
                        bundle, tools=tools, env={"FAKE_LINK_MODE": mode}
                    )
                self.assertIn(expected, str(ctx.exception))

        # Without the optional tool present, lexholder-specific failure modes do
        # not affect plugin/library validation.
        no_lex = self._linkage_bundle(self.tmp / "bundle-no-lex", with_lexholder=False)
        for mode in ("lexholder_missing", "bad_needed", "lexholder_no_rpath"):
            build._check_bundle_linkage(no_lex, tools=tools, env={"FAKE_LINK_MODE": mode})

    def test_linkage_rejects_unexpected_dependency_name(self) -> None:
        # The fake tool's unexpected dependency is libevil.so.1; match exact text.
        tools = _fake_link_tools(self.tmp / "fake-tools-exact")
        bundle = self._linkage_bundle(self.tmp / "bundle-exact")
        with self.assertRaises(build.BuildError) as ctx:
            build._check_bundle_linkage(
                bundle, tools=tools, env={"FAKE_LINK_MODE": "unexpected_dep"}
            )
        self.assertIn("libevil.so.1", str(ctx.exception))

    def test_linkage_accepts_architecture_dynamic_loaders(self) -> None:
        tools = _fake_link_tools(self.tmp / "fake-tools-loader")
        bundle = self._linkage_bundle(self.tmp / "bundle-loader")
        for loader in (
            "ld-linux-aarch64.so.1",
            "ld-linux-x86-64.so.2",
            "ld-linux.so.2",
            "ld-linux-armhf.so.3",
            "ld-linux-riscv64-lp64d.so.1",
            "ld-musl-aarch64.so.1",
            "ld64.so.2",
            "ld.so.1",
        ):
            with self.subTest(loader=loader):
                build._check_bundle_linkage(
                    bundle,
                    tools=tools,
                    env={"FAKE_LINK_MODE": "arch_loader", "FAKE_LOADER_NAME": loader},
                )

    def test_linkage_rejects_invalid_loader_names(self) -> None:
        tools = _fake_link_tools(self.tmp / "fake-tools-bad-loader")
        bundle = self._linkage_bundle(self.tmp / "bundle-bad-loader")
        for loader in (
            "ld-linux-aarch64.so",
            "libld-linux-aarch64.so.1",
            "ld-evil.so.1",
            "ld-linux-aarch64.so.1/evil",
        ):
            with self.subTest(loader=loader):
                with self.assertRaises(build.BuildError) as ctx:
                    build._check_bundle_linkage(
                        bundle,
                        tools=tools,
                        env={
                            "FAKE_LINK_MODE": "arch_loader",
                            "FAKE_LOADER_NAME": loader,
                        },
                    )
                self.assertIn("unexpected shared dependency", str(ctx.exception))

    def test_assemble_bundle_uses_worktree_example_and_lexholder_manifest(self) -> None:
        repo_root = self.tmp / "repo"
        _init_repo(
            repo_root,
            {
                "go.mod": "module voicego\n",
                build.EXAMPLE_CONFIG_REL.as_posix(): "committed example\n",
            },
        )
        patch_dir = repo_root / build.PATCH_DIR_REL
        patch_dir.mkdir(parents=True)
        patch_file = patch_dir / "rulex-bounds.patch"
        patch_file.write_text("test patch\n", encoding="utf-8")
        # The working-tree template is bundled, not the committed HEAD copy.
        (repo_root / build.EXAMPLE_CONFIG_REL).write_text(
            "worktree example\n", encoding="utf-8"
        )

        artifacts = self.tmp / "artifacts"
        artifacts.mkdir()
        plugin = artifacts / "plugin"
        plugin.write_bytes(b"plugin bytes\n")
        library = artifacts / "librulexdb-newfon.so.2"
        library.write_bytes(b"library bytes\n")
        database = artifacts / "rulex.db"
        database.write_bytes(b"database bytes\n")
        lexholder = artifacts / "lexholder-ru"
        lexholder.write_bytes(b"lexholder bytes\n")
        stage_root = self.tmp / "licenses"
        _make_license_stage(stage_root)
        tools = _fake_link_tools(self.tmp / "tools")
        example_config = build.read_worktree_example_config(repo_root)
        metadata = build._build_metadata(
            repo_root=repo_root,
            tools=tools,
            epoch=12345,
            patch_records=_test_patch_records(repo_root),
            race=False,
            asan=False,
            skip_tests=False,
            keep_tools=True,
        )
        locale_info = build.LocaleInfo(
            requested="none",
            mode="none",
            system_charmap="ANSI_X3.4-1968",
            lexholder_locale=build.LOCALE_CHARSET_NAME,
        )
        bundle = self.tmp / "assembled"
        bundle.mkdir()
        os.chmod(bundle, 0o755)
        manifest = build.assemble_bundle(
            bundle,
            plugin=plugin,
            rulex_library=library,
            database=database,
            lexholder=lexholder,
            stage_root=stage_root,
            repo_root=repo_root,
            locale_info=locale_info,
            with_data=True,
            keep_tools=True,
            metadata=metadata,
            tools=tools,
            env=_git_env(),
            example_config=example_config,
        )
        self.assertEqual(
            (bundle / build.EXAMPLE_CONFIG).read_bytes(),
            b"worktree example\n",
        )
        self.assertEqual(
            manifest["files"][build.EXAMPLE_CONFIG]["sha256"],
            build.file_sha256(bundle / build.EXAMPLE_CONFIG),
        )
        self.assertEqual(
            manifest["files"][build.LEXHOLDER_BIN]["sha256"],
            build.file_sha256(bundle / build.LEXHOLDER_BIN),
        )
        self.assertEqual(manifest["files"][build.LEXHOLDER_BIN]["mode"], "0755")
        self.assertEqual(manifest["build"]["keep_tools"], True)
        build.validate_bundle(bundle, repo_root=repo_root)

        # Without --keep-tools the optional binary is absent from bundle+manifest.
        bundle_no_lex = self.tmp / "assembled-no-lex"
        bundle_no_lex.mkdir()
        os.chmod(bundle_no_lex, 0o755)
        metadata_no_lex = dict(metadata)
        metadata_no_lex["build"] = dict(metadata["build"], keep_tools=False)
        manifest_no_lex = build.assemble_bundle(
            bundle_no_lex,
            plugin=plugin,
            rulex_library=library,
            database=database,
            lexholder=lexholder,
            stage_root=stage_root,
            repo_root=repo_root,
            locale_info=locale_info,
            with_data=True,
            keep_tools=False,
            metadata=metadata_no_lex,
            tools=tools,
            env=_git_env(),
            example_config=example_config,
        )
        self.assertNotIn(build.LEXHOLDER_BIN, manifest_no_lex["files"])
        self.assertFalse((bundle_no_lex / build.LEXHOLDER_BIN).exists())

    def test_assemble_binary_only_bundle_excludes_data(self) -> None:
        repo_root = self.tmp / "binary-repo"
        _init_repo(
            repo_root,
            {
                "go.mod": "module voicego\n",
                build.EXAMPLE_CONFIG_REL.as_posix(): "[speech]\n",
            },
        )
        patch_dir = repo_root / build.PATCH_DIR_REL
        patch_dir.mkdir(parents=True)
        (patch_dir / "rulex-bounds.patch").write_text("test patch\n", encoding="utf-8")
        artifacts = self.tmp / "binary-artifacts"
        artifacts.mkdir()
        plugin = artifacts / "plugin"
        plugin.write_bytes(b"plugin bytes\n")
        library = artifacts / "librulexdb-newfon.so.2"
        library.write_bytes(b"library bytes\n")
        database = artifacts / "rulex.db"
        database.write_bytes(b"database bytes\n")
        stage_root = self.tmp / "binary-licenses"
        _make_license_stage(stage_root)
        tools = _fake_link_tools(self.tmp / "binary-tools")
        example_config = build.read_worktree_example_config(repo_root)
        metadata = build._build_metadata(
            repo_root=repo_root,
            tools=tools,
            epoch=12345,
            patch_records=_test_patch_records(repo_root),
            race=False,
            asan=False,
            skip_tests=False,
            keep_tools=False,
        )
        bundle = self.tmp / "binary-bundle"
        bundle.mkdir()
        os.chmod(bundle, 0o755)
        manifest = build.assemble_bundle(
            bundle,
            plugin=plugin,
            rulex_library=library,
            database=database,
            lexholder=None,
            stage_root=stage_root,
            repo_root=repo_root,
            locale_info=None,
            with_data=False,
            keep_tools=False,
            metadata=metadata,
            tools=tools,
            env=_git_env(),
            example_config=example_config,
        )
        expected_files = {
            build.PLUGIN_BIN,
            build.RULEX_LIB_REL,
            build.EXAMPLE_CONFIG,
        } | {bundle_name for _rel_source, bundle_name in build.LICENSE_FILES}
        self.assertEqual(set(manifest["files"]), expected_files)
        self.assertTrue((bundle / "lib" / build.RULEX_LIB).is_file())
        self.assertFalse((bundle / build.RULEX_DB).exists())
        self.assertFalse((bundle / "locale").exists())
        self.assertNotIn("rulex_db", manifest)
        self.assertNotIn("locale", manifest)
        build.validate_bundle(bundle, repo_root=repo_root)

    def test_assemble_bundle_rejects_empty_example_bytes(self) -> None:
        with self.assertRaises(build.BuildError) as ctx:
            build._write_regular_bytes(
                b"", self.tmp / "empty-example", 0o644, what="example config"
            )
        self.assertIn("example config is empty", str(ctx.exception))


class ManifestAndBundleTests(BuildTestBase):
    def test_manifest_hashes_modes_and_validation(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        manifest = _write_test_manifest(bundle)
        self.assertEqual(manifest["schema_version"], build.MANIFEST_SCHEMA_VERSION)
        self.assertNotIn("manifest.json", manifest["files"])
        self.assertEqual(set(manifest["files"]), {
            "voicego-engine-newfon",
            "lib/librulexdb-newfon.so.2",
            "rulex.db",
            "newfon.example.toml",
            "Newfon_core-LICENSE.txt",
        })
        self.assertEqual(manifest["files"]["voicego-engine-newfon"]["mode"], "0755")
        self.assertEqual(manifest["files"]["rulex.db"]["mode"], "0644")
        self.assertEqual(manifest["files"]["lib/librulexdb-newfon.so.2"]["mode"], "0644")
        self.assertEqual(
            manifest["files"]["rulex.db"]["sha256"],
            build.file_sha256(bundle / "rulex.db"),
        )
        self.assertEqual(stat.S_IMODE((bundle / "manifest.json").stat().st_mode), 0o644)
        first_bytes = (bundle / "manifest.json").read_bytes()
        validated = build.validate_bundle(bundle)
        self.assertEqual(validated, manifest)
        # Rewriting produces byte-identical deterministic JSON.
        _write_test_manifest(bundle)
        self.assertEqual((bundle / "manifest.json").read_bytes(), first_bytes)
        self.assertEqual(first_bytes[-1:], b"\n")

    def test_manifest_accepts_int_and_0o_modes(self) -> None:
        self.assertEqual(build._parse_manifest_mode(0o755, "x"), 0o755)
        self.assertEqual(build._parse_manifest_mode("0755", "x"), 0o755)
        self.assertEqual(build._parse_manifest_mode("0o644", "x"), 0o644)
        with self.assertRaises(build.BuildError):
            build._parse_manifest_mode(True, "x")
        with self.assertRaises(build.BuildError):
            build._parse_manifest_mode("xyz", "x")

    def test_validation_rejects_tampered_content(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        _write_test_manifest(bundle)
        (bundle / "rulex.db").write_bytes(b"tampered\n")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("sha256 mismatch", str(ctx.exception))

    def test_validation_rejects_wrong_or_writable_mode(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        _write_test_manifest(bundle)
        os.chmod(bundle / "voicego-engine-newfon", 0o700)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("mode mismatch", str(ctx.exception))
        os.chmod(bundle / "voicego-engine-newfon", 0o777)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("group/world writable", str(ctx.exception))

    def test_validation_rejects_unlisted_and_missing_files(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        _write_test_manifest(bundle)
        (bundle / "extra.txt").write_text("extra\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("not listed in manifest", str(ctx.exception))
        (bundle / "extra.txt").unlink()
        manifest_path = bundle / "manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        manifest["files"]["missing.txt"] = {"sha256": "0" * 64, "mode": "0644"}
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("missing file listed in manifest", str(ctx.exception))

    def test_validation_rejects_missing_license_missing_required_and_symlink(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle", with_license=False)
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("no *-LICENSE.txt", str(ctx.exception))
        # Add a symlink; validation must reject it even though it is also unlisted.
        os.symlink("rulex.db", bundle / "link.db")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("symlink", str(ctx.exception).lower())
        (bundle / "link.db").unlink()
        # Required empty file.
        (bundle / "newfon.example.toml").write_bytes(b"")
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("required bundle file is empty", str(ctx.exception))

    def test_validation_rejects_unsafe_manifest_path_and_bad_manifest_mode(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        _write_test_manifest(bundle)
        manifest_path = bundle / "manifest.json"
        original = json.loads(manifest_path.read_text(encoding="utf-8"))
        bad = dict(original)
        files = dict(original["files"])
        files["../escape"] = {"sha256": "0" * 64, "mode": "0644"}
        bad["files"] = files
        manifest_path.write_text(json.dumps(bad), encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("unsafe manifest path", str(ctx.exception))
        manifest_path.write_text(json.dumps(original), encoding="utf-8")
        os.chmod(manifest_path, 0o666)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("mode must be 0644", str(ctx.exception))

    def test_validation_rejects_non_executable_plugin(self) -> None:
        bundle = _make_bundle(self.tmp / "bundle")
        os.chmod(bundle / "voicego-engine-newfon", 0o644)
        _write_test_manifest(bundle)
        with self.assertRaises(build.BuildError) as ctx:
            build.validate_bundle(bundle)
        self.assertIn("executable", str(ctx.exception))

    def test_copy_file_and_locale_modes_independent_of_umask(self) -> None:
        old_umask = os.umask(0o077)
        try:
            source = self.tmp / "source.bin"
            source.write_bytes(b"bytes\n")
            os.chmod(source, 0o600)
            dest = self.tmp / "dest.bin"
            build._copy_regular_file(source, dest, 0o644, what="test file")
            self.assertEqual(stat.S_IMODE(dest.stat().st_mode), 0o644)
            locale_src = self.tmp / "locale-src" / "ru_RU.KOI8-R"
            (locale_src / "LC_MESSAGES").mkdir(parents=True)
            (locale_src / "LC_CTYPE").write_bytes(b"ctype")
            (locale_src / "LC_MESSAGES" / "SYS_LC_MESSAGES").write_bytes(b"messages")
            locale_dest = self.tmp / "locale-dest" / "ru_RU.KOI8-R"
            build.copy_locale_tree(locale_src, locale_dest)
            self.assertEqual(stat.S_IMODE(locale_dest.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE((locale_dest / "LC_CTYPE").stat().st_mode), 0o644)
            self.assertEqual(
                stat.S_IMODE((locale_dest / "LC_MESSAGES").stat().st_mode), 0o755
            )
            self.assertEqual(
                stat.S_IMODE((locale_dest / "LC_MESSAGES" / "SYS_LC_MESSAGES").stat().st_mode),
                0o644,
            )
        finally:
            os.umask(old_umask)


class OutputSafetyAndFinalizationTests(BuildTestBase):
    def test_validate_out_dir_rules(self) -> None:
        absent = self.tmp / "absent"
        self.assertEqual(build.validate_out_dir(absent), absent)
        empty = self.tmp / "empty"
        empty.mkdir()
        self.assertEqual(build.validate_out_dir(empty), empty)
        nonempty = self.tmp / "nonempty"
        nonempty.mkdir()
        (nonempty / "file").write_text("x\n", encoding="utf-8")
        with self.assertRaises(build.BuildError):
            build.validate_out_dir(nonempty)
        file_path = self.tmp / "file"
        file_path.write_text("x\n", encoding="utf-8")
        with self.assertRaises(build.BuildError):
            build.validate_out_dir(file_path)
        target = self.tmp / "target"
        target.mkdir()
        link = self.tmp / "link"
        os.symlink(target, link)
        with self.assertRaises(build.BuildError):
            build.validate_out_dir(link)

    def test_finalize_bundle_atomic_into_absent_and_empty_out(self) -> None:
        stage = self.tmp / "stage-absent"
        stage.mkdir()
        (stage / "marker").write_text("ok\n", encoding="utf-8")
        out = self.tmp / "out-absent"
        result = build.finalize_bundle(stage, out)
        self.assertEqual(result, out)
        self.assertEqual((out / "marker").read_text(encoding="utf-8"), "ok\n")
        self.assertFalse(stage.exists())

        stage2 = self.tmp / "stage-empty"
        stage2.mkdir()
        (stage2 / "marker").write_text("ok2\n", encoding="utf-8")
        out2 = self.tmp / "out-empty"
        out2.mkdir()
        build.finalize_bundle(stage2, out2)
        self.assertEqual((out2 / "marker").read_text(encoding="utf-8"), "ok2\n")
        self.assertFalse(stage2.exists())

    def test_finalize_bundle_refuses_nonempty_out_and_keeps_stage(self) -> None:
        stage = self.tmp / "stage"
        stage.mkdir()
        (stage / "marker").write_text("new\n", encoding="utf-8")
        out = self.tmp / "out"
        out.mkdir()
        (out / "existing").write_text("old\n", encoding="utf-8")
        with self.assertRaises(build.BuildError):
            build.finalize_bundle(stage, out)
        self.assertTrue((stage / "marker").exists())
        self.assertEqual((out / "existing").read_text(encoding="utf-8"), "old\n")

    def test_build_preflight_rejects_nonempty_out_before_tooling(self) -> None:
        repo_root = self.tmp / "fake-repo"
        (repo_root / "cmd/voicego-engine-newfon").mkdir(parents=True)
        (repo_root / "go.mod").write_text("module voicego\n", encoding="utf-8")
        (repo_root / "cmd/voicego-engine-newfon/newfon.example.toml").write_text(
            "[speech]\n", encoding="utf-8"
        )
        out = self.tmp / "existing-out"
        out.mkdir()
        (out / "keep").write_text("keep\n", encoding="utf-8")
        with self.assertRaises(build.BuildError) as ctx:
            build.build(None, out, repo_root=repo_root)
        self.assertIn("absent or empty", str(ctx.exception))

    def test_work_directory_lifecycle(self) -> None:
        repo_root = self.tmp / "work-repo"
        repo_root.mkdir()
        with build.work_directory(None, repo_root) as root:
            self.assertTrue(root.is_dir())
            for name in ("stage", "build", "locale", "lexholder-locale", "tmp", "sources"):
                self.assertTrue((root / name).is_dir(), name)
        self.assertFalse(root.exists())

        persistent = self.tmp / "persistent-work"
        persistent.mkdir()
        (persistent / "keep.txt").write_text("keep\n", encoding="utf-8")
        (persistent / "stage").mkdir()
        (persistent / "stage" / "stale").write_text("stale\n", encoding="utf-8")
        with build.work_directory(persistent, repo_root) as root:
            self.assertEqual(root, persistent.resolve())
            self.assertEqual((root / "keep.txt").read_text(encoding="utf-8"), "keep\n")
            self.assertFalse((root / "stage" / "stale").exists())
            (root / "stage" / "fresh").write_text("fresh\n", encoding="utf-8")
        self.assertTrue(persistent.exists())
        self.assertTrue((persistent / "stage" / "fresh").exists())

        symlink = self.tmp / "work-link"
        os.symlink(persistent, symlink)
        with self.assertRaises(build.BuildError):
            with build.work_directory(symlink, repo_root):
                pass


class LocaleTests(BuildTestBase):
    def _tools(
        self,
        *,
        localedef: str | None = None,
        locale: str | None = None,
    ) -> build.Toolchain:
        return build.Toolchain(
            cc_cmd="cc",
            cc_path="/usr/bin/cc",
            ar_cmd="ar",
            ar_path="/usr/bin/ar",
            git_path="/usr/bin/git",
            go_path="/usr/bin/go",
            ldd_path="/usr/bin/ldd",
            readelf_path="/usr/bin/readelf",
            localedef_path=localedef,
            locale_path=locale,
            versions={},
        )

    def _locale_tree(self, parent: Path) -> Path:
        canonical = parent / build.LOCALE_NAME
        (canonical / "LC_MESSAGES").mkdir(parents=True)
        (canonical / "LC_CTYPE").write_bytes(b"KoI8-R ctype data")
        (canonical / "LC_MESSAGES" / "SYS_LC_MESSAGES").write_bytes(b"messages")
        return canonical

    def _write_script(self, directory: Path, name: str, body: str) -> str:
        directory.mkdir(parents=True, exist_ok=True)
        script = directory / name
        script.write_text("#!/bin/sh\n" + body, encoding="utf-8")
        os.chmod(script, 0o755)
        return str(script)

    def _fake_locale(
        self,
        directory: Path,
        *,
        system_available: bool = False,
        fixed_charmap: str | None = None,
        exit_code: int = 0,
    ) -> str:
        """Deterministic locale probe stand-in independent of the host."""
        system_flag = "1" if system_available else "0"
        if fixed_charmap is not None:
            return self._write_script(
                directory,
                "locale",
                f"if [ \"${{1:-}}\" != charmap ]; then exit 2; fi\n"
                f"printf '%s\\n' '{fixed_charmap}'\n",
            )
        return self._write_script(
            directory,
            "locale",
            f"if [ \"${{1:-}}\" != charmap ]; then exit 2; fi\n"
            f"if [ {exit_code} -ne 0 ]; then\n"
            f"  printf 'fake locale failure\\n' >&2\n"
            f"  exit {exit_code}\n"
            f"fi\n"
            f"case \"${{LC_ALL:-}}\" in\n"
            f"  {build.LOCALE_NAME}|{build.LOCALE_CHARSET_NAME}) ;;\n"
            f"  *) printf 'UTF-8\\n'; exit 0 ;;\n"
            f"esac\n"
            f"if [ '{system_flag}' = 1 ] && [ \"${{LC_ALL:-}}\" = {build.LOCALE_NAME} ]; then\n"
            f"  printf '{build.EXPECTED_CHARMAP}\\n'\n"
            f"  exit 0\n"
            f"fi\n"
            f"if [ -n \"${{LOCPATH:-}}\" ] && [ -d \"${{LOCPATH}}/${{LC_ALL}}\" ]; then\n"
            f"  printf '{build.EXPECTED_CHARMAP}\\n'\n"
            f"  exit 0\n"
            f"fi\n"
            f"printf 'ANSI_X3.4-1968\\n'\n",
        )

    def _fake_localedef(
        self,
        directory: Path,
        *,
        fail: bool = False,
    ) -> str:
        """Deterministic localedef(1) stand-in independent of the host."""
        if fail:
            return self._write_script(
                directory,
                "localedef",
                "printf 'fatal: fake localedef failure\\n' >&2\n"
                "exit 1\n",
            )
        return self._write_script(
            directory,
            "localedef",
            "if [ \"${1:-}\" != --no-archive ]; then exit 2; fi\n"
            "target=''\n"
            "for arg in \"$@\"; do target=\"$arg\"; done\n"
            "if [ -z \"$target\" ]; then exit 2; fi\n"
            "mkdir -p \"$target/LC_MESSAGES\" || exit 1\n"
            "printf 'fake locale ctype\\n' > \"$target/LC_CTYPE\" || exit 1\n"
            "printf 'fake locale messages\\n' > \"$target/LC_MESSAGES/SYS_LC_MESSAGES\" || exit 1\n"
            "exit 0\n",
        )

    def test_locale_none_does_not_bundle_or_require_locale(self) -> None:
        work = self.tmp / "work"
        info = build.prepare_locale(
            "none",
            None,
            work,
            tools=self._tools(),
            env=_git_env(),
            require_locale=False,
        )
        self.assertEqual(info.mode, "none")
        self.assertFalse(info.bundled)
        self.assertFalse(info.available)
        self.assertIsNone(info.canonical_dir)
        self.assertFalse((work / "locale").exists())
        with self.assertRaises(build.BuildError) as ctx:
            build.prepare_locale(
                "none",
                None,
                self.tmp / "work-required",
                tools=self._tools(),
                env=_git_env(),
                require_locale=True,
            )
        self.assertIn("--require-locale", str(ctx.exception))

    def test_auto_without_localedef_records_unavailable_and_require_fails(self) -> None:
        info = build.prepare_locale(
            "auto",
            None,
            self.tmp / "work",
            tools=self._tools(),
            env=_git_env(),
            require_locale=False,
        )
        self.assertFalse(info.bundled)
        self.assertFalse(info.available)
        self.assertIn("localedef not found", info.generation_error or "")
        with self.assertRaises(build.BuildError):
            build.prepare_locale(
                "auto",
                None,
                self.tmp / "work2",
                tools=self._tools(),
                env=_git_env(),
                require_locale=True,
            )

    def test_provided_locale_dir_validation_and_copy(self) -> None:
        parent = self.tmp / "provided"
        canonical = self._locale_tree(parent)
        self.assertEqual(build._validate_provided_locale_path(parent), canonical)
        self.assertEqual(build._validate_provided_locale_path(canonical), canonical)

        wrong = self.tmp / "wrong"
        wrong.mkdir()
        with self.assertRaises(build.BuildError):
            build._validate_provided_locale_path(wrong)
        empty_parent = self.tmp / "empty-parent"
        (empty_parent / build.LOCALE_NAME).mkdir(parents=True)
        with self.assertRaises(build.BuildError):
            build._validate_provided_locale_path(empty_parent)
        link_parent = self.tmp / "link-parent"
        link_parent.mkdir()
        os.symlink(canonical, link_parent / build.LOCALE_NAME)
        with self.assertRaises(build.BuildError):
            build._validate_provided_locale_path(link_parent)

        locale_cmd = self._fake_locale(self.tmp / "tools-provided", system_available=False)
        info = build.prepare_locale(
            str(parent),
            canonical,
            self.tmp / "work",
            tools=self._tools(locale=locale_cmd),
            env=_git_env(),
            require_locale=True,
        )
        self.assertTrue(info.bundled)
        self.assertEqual(info.source, "provided")
        self.assertTrue(info.available)
        self.assertFalse(info.system_available)
        self.assertEqual(info.mode, "provided")
        self.assertTrue((self.tmp / "work/locale" / build.LOCALE_NAME / "LC_CTYPE").exists())
        self.assertIsNone(info.generation_error)

    def test_provided_locale_dir_requires_matching_charmap(self) -> None:
        parent = self.tmp / "provided-bad-charmap"
        canonical = self._locale_tree(parent)
        locale_cmd = self._fake_locale(
            self.tmp / "tools-bad-charmap",
            fixed_charmap="UTF-8",
        )
        with self.assertRaises(build.BuildError) as ctx:
            build.prepare_locale(
                str(parent),
                canonical,
                self.tmp / "work-bad-charmap",
                tools=self._tools(locale=locale_cmd),
                env=_git_env(),
                require_locale=False,
            )
        self.assertIn("charmap check returned 'UTF-8'", str(ctx.exception))

    def test_locale_none_with_fake_system_locale_available(self) -> None:
        locale_cmd = self._fake_locale(self.tmp / "tools-system", system_available=True)
        info = build.prepare_locale(
            "none",
            None,
            self.tmp / "work-system",
            tools=self._tools(locale=locale_cmd),
            env=_git_env(),
            require_locale=True,
        )
        self.assertFalse(info.bundled)
        self.assertTrue(info.system_available)
        self.assertEqual(info.system_charmap, build.EXPECTED_CHARMAP)
        self.assertTrue(info.available)

    def test_fake_system_locale_ignored_when_tools_report_unavailable(self) -> None:
        # A host-installed ru_RU.KOI8-R locale and locale probes on PATH must
        # not change results when the recorded Toolchain has no locale probe.
        fake_bin = self.tmp / "host-bin"
        self._fake_locale(fake_bin, system_available=True)
        env = _git_env()
        with mock.patch.dict(os.environ, {"PATH": f"{fake_bin}{os.pathsep}{env['PATH']}"}):
            info = build.prepare_locale(
                "none",
                None,
                self.tmp / "work-host-none",
                tools=self._tools(),
                env=env,
                require_locale=False,
            )
            self.assertFalse(info.available)
            self.assertIsNone(info.system_charmap)
            auto = build.prepare_locale(
                "auto",
                None,
                self.tmp / "work-host-auto",
                tools=self._tools(),
                env=env,
                require_locale=False,
            )
            self.assertFalse(auto.bundled)
            self.assertFalse(auto.available)
            self.assertIn("localedef not found", auto.generation_error or "")
            parent, error = build._prepare_lexholder_locale(
                auto,
                self.tmp / "work-host-auto",
                tools=self._tools(),
                env=env,
            )
        self.assertIsNone(parent)
        self.assertIn("localedef not found", error or "")

    def test_auto_with_fake_localedef_bundles_and_prepares_lexholder(self) -> None:
        script_dir = self.tmp / "tools-auto-ok"
        tools = self._tools(
            localedef=self._fake_localedef(script_dir),
            locale=self._fake_locale(script_dir, system_available=False),
        )
        work = self.tmp / "work-auto-ok"
        info = build.prepare_locale(
            "auto",
            None,
            work,
            tools=tools,
            env=_git_env(),
            require_locale=True,
        )
        self.assertTrue(info.bundled)
        self.assertEqual(info.source, "generated")
        self.assertTrue(info.verified)
        self.assertIsNone(info.generation_error)
        self.assertFalse(info.system_available)
        self.assertEqual(info.system_charmap, "ANSI_X3.4-1968")
        self.assertEqual(info.lexholder_locale, None)
        self.assertTrue((work / "locale" / build.LOCALE_NAME / "LC_CTYPE").exists())

        parent, error = build._prepare_lexholder_locale(
            info, work, tools=tools, env=_git_env()
        )
        self.assertIsNone(error)
        self.assertEqual(parent, work / "lexholder-locale")
        self.assertTrue(
            (work / "lexholder-locale" / build.LOCALE_CHARSET_NAME / "LC_CTYPE").exists()
        )

    def test_auto_fake_localedef_failure_records_error_and_fallback(self) -> None:
        script_dir = self.tmp / "tools-auto-fail"
        tools = self._tools(
            localedef=self._fake_localedef(script_dir, fail=True),
            locale=self._fake_locale(script_dir, system_available=False),
        )
        work = self.tmp / "work-auto-fail"
        info = build.prepare_locale(
            "auto",
            None,
            work,
            tools=tools,
            env=_git_env(),
            require_locale=False,
        )
        self.assertFalse(info.bundled)
        self.assertFalse(info.available)
        self.assertIn("localedef failed", info.generation_error or "")
        self.assertIn("fake localedef failure", info.generation_error or "")
        parent, error = build._prepare_lexholder_locale(
            info, work, tools=tools, env=_git_env()
        )
        self.assertIsNone(parent)
        self.assertIn("localedef failed", error or "")

    def test_auto_generated_locale_fails_charmap_verification_and_cleans_up(self) -> None:
        script_dir = self.tmp / "tools-auto-bad-charmap"
        tools = self._tools(
            localedef=self._fake_localedef(script_dir),
            locale=self._fake_locale(
                script_dir,
                fixed_charmap="UTF-8",
            ),
        )
        work = self.tmp / "work-auto-bad-charmap"
        info = build.prepare_locale(
            "auto",
            None,
            work,
            tools=tools,
            env=_git_env(),
            require_locale=False,
        )
        self.assertFalse(info.bundled)
        self.assertIn("charmap check returned 'UTF-8'", info.generation_error or "")
        self.assertFalse((work / "locale" / build.LOCALE_NAME).exists())

    def test_real_localedef_generation_and_lexholder_locale(self) -> None:
        localedef = shutil.which("localedef")
        locale_probe = build.locale_probe_path()
        if not localedef or not locale_probe:
            self.skipTest("localedef or locale_probe.py not available")
        tools = self._tools(localedef=localedef, locale=locale_probe)
        work = self.tmp / "work-real-locale"
        info = build.prepare_locale(
            "auto",
            None,
            work,
            tools=tools,
            env=_git_env(),
            require_locale=False,
        )
        if not info.bundled:
            self.skipTest(f"localedef data unavailable: {info.generation_error}")
        self.assertEqual(info.source, "generated")
        self.assertEqual(
            build.locale_charmap(
                build.LOCALE_NAME,
                locpath=info.work_parent,
                locale_cmd=tools.locale_path,
            ),
            build.EXPECTED_CHARMAP,
        )
        parent, error = build._prepare_lexholder_locale(
            info, work, tools=tools, env=_git_env()
        )
        self.assertIsNone(error)
        self.assertEqual(parent, work / "lexholder-locale")
        self.assertEqual(
            build.locale_charmap(
                build.LOCALE_CHARSET_NAME,
                locpath=parent,
                locale_cmd=tools.locale_path,
            ),
            build.EXPECTED_CHARMAP,
        )

    def test_lexholder_locale_fallback_reason_without_locale_tools(self) -> None:
        work = self.tmp / "work-no-locale"
        info = build.LocaleInfo(requested="none", mode="none")
        parent, error = build._prepare_lexholder_locale(
            info, work, tools=self._tools(), env=_git_env()
        )
        self.assertIsNone(parent)
        self.assertIn("localedef not found", error or "")


class LocaleProbeCliTests(BuildTestBase):
    def _run_probe(
        self,
        *args: str,
        extra_env: dict[str, str] | None = None,
    ) -> subprocess.CompletedProcess[str]:
        env = _git_env()
        for name in ("LOCPATH", "GCONV_PATH", "LANGUAGE", "LOCALE_ALIAS_PATH"):
            env.pop(name, None)
        env.update({"LC_ALL": "C", "LANG": "C", "TZ": "UTC"})
        if extra_env:
            env.update(extra_env)
        return subprocess.run(
            [sys.executable, "-I", str(HERE / "locale_probe.py"), *args],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            env=env,
        )

    def test_helper_is_executable_and_returns_c_locale_charmap(self) -> None:
        probe = HERE / "locale_probe.py"
        self.assertTrue(probe.is_file())
        self.assertTrue(os.access(probe, os.X_OK))
        self.assertEqual(build.locale_probe_path(), str(probe.resolve()))
        proc = self._run_probe("charmap")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stderr, "")
        self.assertTrue(proc.stdout.endswith("\n"))
        self.assertTrue(proc.stdout.strip())

    def test_invalid_locale_fails_without_stdout(self) -> None:
        proc = self._run_probe(
            "charmap",
            extra_env={
                "LC_ALL": "qaa_QQ.KOI8-R",
                "LOCPATH": str(self.tmp / "missing-locale"),
            },
        )
        self.assertEqual(proc.returncode, 1)
        self.assertEqual(proc.stdout, "")
        lines = proc.stderr.splitlines()
        self.assertEqual(len(lines), 1, proc.stderr)
        self.assertTrue(lines[0].startswith("locale_probe: "), proc.stderr)

    def test_version_output_format(self) -> None:
        proc = self._run_probe("--version")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stderr, "")
        self.assertRegex(
            proc.stdout,
            r"^voicego locale probe \(python \d+\.\d+\.\d+\)\n$",
        )

    def test_unknown_arguments_use_usage_exit_code(self) -> None:
        for args in ((), ("bogus",), ("charmap", "extra"), ("--help",)):
            with self.subTest(args=args):
                proc = self._run_probe(*args)
                self.assertEqual(proc.returncode, 2)
                self.assertEqual(proc.stdout, "")
                self.assertIn("usage:", proc.stderr)


class ToolErrorTests(BuildTestBase):
    def test_missing_compiler_has_clear_error(self) -> None:
        empty = self.tmp / "empty-bin"
        empty.mkdir()
        with mock.patch.dict(os.environ, {"PATH": str(empty)}, clear=False):
            os.environ.pop("CC", None)
            with self.assertRaises(build.BuildError) as ctx:
                build.check_toolchain()
        self.assertIn("C compiler not found", str(ctx.exception))

    def test_cli_help_lists_required_options(self) -> None:
        proc = subprocess.run(
            [sys.executable, str(HERE / "build.py"), "--help"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        for option in (
            "--newfon",
            "--out",
            "--work-dir",
            "--race",
            "--asan",
            "--locale",
            "--require-locale",
            "--with-data",
            "--skip-tests",
            "--keep-tools",
            "--arch",
        ):
            self.assertIn(option, proc.stdout)
        parsed = build.build_parser().parse_args(["--out", str(self.tmp / "out")])
        self.assertFalse(parsed.with_data)
        self.assertIsNone(parsed.arch)
        parsed_data = build.build_parser().parse_args(
            ["--out", str(self.tmp / "out2"), "--with-data"]
        )
        self.assertTrue(parsed_data.with_data)
        parsed_arm = build.build_parser().parse_args(
            ["--out", str(self.tmp / "out3"), "--arch", "arm64"]
        )
        self.assertEqual(parsed_arm.arch, "arm64")
        with self.assertRaises(SystemExit) as ctx:
            build.build_parser().parse_args(
                ["--out", str(self.tmp / "out4"), "--arch", "riscv64"]
            )
        self.assertEqual(ctx.exception.code, 2)

    def test_data_only_options_require_with_data(self) -> None:
        repo = self.tmp / "repo-options"
        repo.mkdir()
        (repo / "go.mod").write_text("module voicego\n", encoding="utf-8")
        locale_dir = self.tmp / "locale" / build.LOCALE_NAME
        locale_dir.mkdir(parents=True)
        (locale_dir / "LC_CTYPE").write_bytes(b"locale\n")
        cases = (
            {"require_locale": True},
            {"locale": str(locale_dir)},
            {"keep_tools": True},
        )
        for kwargs in cases:
            with self.subTest(kwargs=kwargs):
                out = self.tmp / ("out-" + next(iter(kwargs)))
                with self.assertRaises(build.BuildError) as ctx:
                    build.build(None, out, repo_root=repo, **kwargs)
                self.assertIn("requires --with-data", str(ctx.exception))
                self.assertFalse(out.exists())


class ArchitectureTests(BuildTestBase):
    def _write_elf(self, name: str, machine: int) -> Path:
        path = self.tmp / name
        path.write_bytes(_elf_header(machine))
        return path

    def test_detect_elf_arch_reads_machine(self) -> None:
        self.assertEqual(build.detect_elf_arch(self._write_elf("amd64", 62)), "amd64")
        self.assertEqual(build.detect_elf_arch(self._write_elf("arm64", 183)), "arm64")

    def test_detect_elf_arch_rejects_invalid_headers(self) -> None:
        cases = (
            ("missing", None, "cannot read ELF header"),
            ("short", b"\x7fELF" + b"\x00" * 10, "too short for an ELF header"),
            ("magic", _elf_header(62, magic=b"BAD!"), "bad magic"),
            ("class32", _elf_header(62, elf_class=1), "ELF class/encoding"),
            ("big_endian", _elf_header(62, data_encoding=2), "ELF class/encoding"),
            ("machine", _elf_header(243), "unsupported ELF machine 243"),
        )
        for case, content, expected in cases:
            with self.subTest(case=case):
                path = self.tmp / f"bad-{case}"
                if content is not None:
                    path.write_bytes(content)
                with self.assertRaises(build.BuildError) as ctx:
                    build.detect_elf_arch(path)
                self.assertIn(expected, str(ctx.exception))

    def test_main_forwards_arch_flag(self) -> None:
        out = self.tmp / "main-out"
        with mock.patch.object(build, "build", return_value=out) as mocked_build, \
            mock.patch("builtins.print"):
            rc = build.main(["--out", str(out), "--arch", "arm64"])
        self.assertEqual(rc, 0)
        self.assertEqual(mocked_build.call_args.kwargs["arch"], "arm64")

    def test_resolve_target_arch_auto_and_explicit(self) -> None:
        arm = self._write_elf("resolve-arm64", 183)
        self.assertEqual(build.resolve_target_arch(None, arm), "arm64")
        self.assertEqual(build.resolve_target_arch("arm64", arm), "arm64")
        self.assertEqual(build.resolve_target_arch("amd64", arm), "amd64")
        self.assertEqual(build.resolve_target_arch("aarch64", arm), "arm64")
        with self.assertRaises(build.BuildError) as ctx:
            build.resolve_target_arch("riscv64", arm)
        self.assertIn("unsupported arch", str(ctx.exception))

    def _run_synthetic_build(
        self, *, machine: int, arch: str | None, case: str
    ) -> Path:
        repo = self.tmp / f"{case}-repo"
        (repo / "cmd" / "voicego-engine-newfon").mkdir(parents=True)
        (repo / "go.mod").write_text("module voicego\n", encoding="utf-8")
        (repo / build.EXAMPLE_CONFIG_REL).write_text("[speech]\n", encoding="utf-8")
        tools = _fake_link_tools(self.tmp / f"{case}-tools")
        out = self.tmp / case / "bundle"
        work = self.tmp / f"{case}-work"
        elf = _elf_header(machine)

        def fake_prepare_sources(newfon_arg, *, repo_root, work_root, env):
            root = work_root / "stage" / "newfon"
            root.mkdir(parents=True, exist_ok=True)
            return build.StagedSources(root=root, top_repo=work_root, patches=[])

        def fake_compile_core(stage_root, build_dir, **kwargs):
            build_dir.mkdir(parents=True, exist_ok=True)
            path = build_dir / "libnewfon_core.a"
            path.write_bytes(b"archive\n")
            return path

        def fake_compile_rulex_library(stage_root, build_dir, **kwargs):
            build_dir.mkdir(parents=True, exist_ok=True)
            path = build_dir / build.RULEX_LIB
            path.write_bytes(elf)
            return path

        def fake_build_plugin(repo_root_path, build_dir, go_env, *, tools):
            build_dir.mkdir(parents=True, exist_ok=True)
            path = build_dir / build.PLUGIN_BIN
            path.write_bytes(elf)
            os.chmod(path, 0o755)
            return path

        def fake_assemble_bundle(bundle_root, **kwargs):
            bundle_root = Path(bundle_root)
            os.chmod(bundle_root, 0o755)
            (bundle_root / build.PLUGIN_BIN).write_bytes(elf)
            os.chmod(bundle_root / build.PLUGIN_BIN, 0o755)
            lib_dir = bundle_root / build.RULEX_LIB_DIR
            lib_dir.mkdir(mode=0o755)
            (bundle_root / build.RULEX_LIB_REL).write_bytes(elf)
            os.chmod(bundle_root / build.RULEX_LIB_REL, 0o644)
            return {}

        with mock.patch.multiple(
            build,
            check_toolchain=mock.Mock(return_value=tools),
            _prepare_sources=fake_prepare_sources,
            source_date_epoch=mock.Mock(return_value=12345),
            _compile_core=fake_compile_core,
            _compile_rulex_library=fake_compile_rulex_library,
            _go_env=mock.Mock(return_value={"PATH": os.environ.get("PATH", "")}),
            _build_plugin=fake_build_plugin,
            _build_metadata=mock.Mock(return_value={}),
            assemble_bundle=fake_assemble_bundle,
        ):
            return build.build(
                None,
                out,
                work_dir=work,
                skip_tests=True,
                arch=arch,
                repo_root=repo,
            )

    def test_build_auto_detects_target_arch_in_sidecars(self) -> None:
        for machine, expected in ((62, "amd64"), (183, "arm64")):
            with self.subTest(expected=expected):
                case = f"auto-{expected}"
                out = self._run_synthetic_build(
                    machine=machine, arch=None, case=case
                )
                host_requirements = json.loads(
                    (out.parent / build.native.sidecar_name("newfon")).read_text(
                        encoding="utf-8"
                    )
                )
                report = json.loads(
                    (out.parent / build.native.report_name("newfon")).read_text(
                        encoding="utf-8"
                    )
                )
                self.assertEqual(host_requirements["arch"], expected)
                self.assertEqual(report["arch"], expected)
                expected_machine = "AArch64" if expected == "arm64" else "x86-64"
                self.assertEqual(
                    report["files"][build.PLUGIN_BIN]["elf_machine"],
                    expected_machine,
                )

    def test_build_explicit_arch_controls_audit(self) -> None:
        out = self._run_synthetic_build(machine=183, arch="arm64", case="explicit-arm64")
        report = json.loads(
            (out.parent / build.native.report_name("newfon")).read_text(
                encoding="utf-8"
            )
        )
        self.assertEqual(report["arch"], "arm64")
        with self.assertRaises(build.BuildError) as ctx:
            self._run_synthetic_build(
                machine=183, arch="amd64", case="explicit-mismatch"
            )
        self.assertIn(
            "voicego-engine-newfon: ELF machine AArch64 does not match requested arch amd64",
            str(ctx.exception),
        )
        self.assertFalse(
            (self.tmp / "explicit-mismatch" / "newfon.elf-report.json").exists()
        )


if __name__ == "__main__":
    unittest.main()
