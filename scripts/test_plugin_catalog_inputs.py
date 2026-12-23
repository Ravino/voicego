#!/usr/bin/env python3
"""Tests for scripts/resolve_plugin_inputs.py (offline, no upstream network)."""
from __future__ import annotations

import hashlib
import io
import json
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

COMMIT = "1" * 40


def _write_tar(
    path: Path,
    files: dict[str, bytes],
    *,
    prefix: str = "",
    extra: list[tarfile.TarInfo] | None = None,
    directories: list[str] | None = None,
) -> Path:
    with tarfile.open(path, "w:gz") as tf:
        for directory in sorted(directories or []):
            info = tarfile.TarInfo(prefix + directory)
            info.type = tarfile.DIRTYPE
            info.mode = 0o755
            info.mtime = 0
            tf.addfile(info)
        for name, data in sorted(files.items()):
            info = tarfile.TarInfo(prefix + name)
            info.size = len(data)
            info.mode = 0o644
            info.mtime = 0
            tf.addfile(info, io.BytesIO(data))
        for info in extra or []:
            tf.addfile(info, io.BytesIO(b"") if info.isfile() else None)
    return path


def _sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _archive_input(
    input_id: str,
    archive: Path,
    target: str,
    *,
    url: str | None = None,
    commit: str = COMMIT,
    repo: str = "RHVoice/Russian",
) -> dict[str, object]:
    data = archive.read_bytes()
    return {
        "id": input_id,
        "repo": repo,
        "commit": commit,
        "target": target,
        "url": url or f"https://example.invalid/{input_id}/{archive.name}",
        "sha256": _sha256(data),
        "size": len(data),
    }


def _entry(
    entry_id: str,
    kind: str,
    inputs: list[dict[str, object]],
    *,
    repo: str = "RHVoice/RHVoice",
    ref: str = "1.0.0",
) -> dict[str, object]:
    return {
        "id": entry_id,
        "kind": kind,
        "repo": repo,
        "ref": ref,
        "source_url": "https://example.invalid/source",
        "license": "test metadata only",
        "watched": "tags",
        "expected_artifacts": [],
        "build_recipe_id": "test-build-v1",
        "notes": "test fixture",
        "inputs": sorted(inputs, key=lambda item: str(item["id"])),
    }


def _lock(*entries: dict[str, object]) -> dict[str, object]:
    return {
        "schema_version": 1,
        "entries": sorted(entries, key=lambda item: str(item["id"])),
    }


class FakeDownloads:
    def __init__(self, files: dict[str, bytes]) -> None:
        self.files = files
        self.calls: list[str] = []

    def __call__(self, url: str, dest: Path) -> None:
        self.calls.append(url)
        if url not in self.files:
            raise AssertionError(f"unexpected URL {url}")
        dest.write_bytes(self.files[url])


class ResolveInputsTest(unittest.TestCase):
    def _rhvoice_data_lock(self, root: Path) -> tuple[dict[str, object], FakeDownloads]:
        lang = _write_tar(
            root / "lang.tar.gz",
            {
                "language.info": b"name=Russian\n",
                "phonemes.xml": b"<phonemes/>\n",
            },
            prefix="Russian-1111111/",
        )
        voice = _write_tar(
            root / "voice.tar.gz",
            {
                "voice.info": b"name=Irina\n",
                "voice.params": b"params\n",
            },
            prefix="irina-rus-2222222/",
        )
        entries = _entry(
            "rhvoice-data",
            "data",
            [
                _archive_input("rhvoice-lang-ru", lang, "languages/Russian"),
                _archive_input(
                    "rhvoice-voice-irina",
                    voice,
                    "voices/irina",
                    repo="RHVoice/irina-rus",
                    commit="2" * 40,
                ),
            ],
        )
        files = {
            str(entries["inputs"][0]["url"]): lang.read_bytes(),
            str(entries["inputs"][1]["url"]): voice.read_bytes(),
        }
        return _lock(entries), FakeDownloads(files)

    def test_resolves_data_tree_deterministically_and_uses_cache(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, downloads = self._rhvoice_data_lock(root)
            self.assertEqual(pu.validate_lock(lock), [])
            cache = root / "cache"
            out1 = root / "out1"
            meta1 = resolver.resolve_entry(
                lock=lock,
                kind="data",
                engine="rhvoice",
                out_dir=out1,
                cache_dir=cache,
                download_fn=downloads,
            )
            self.assertEqual(len(downloads.calls), 2)
            self.assertEqual(
                (out1 / "languages" / "Russian" / "language.info").read_bytes(),
                b"name=Russian\n",
            )
            self.assertEqual(
                (out1 / "voices" / "irina" / "voice.info").read_bytes(),
                b"name=Irina\n",
            )
            self.assertEqual(meta1["schema_version"], 1)
            self.assertEqual(meta1["kind"], "data")
            self.assertEqual(meta1["engine"], "rhvoice")
            self.assertEqual(meta1["entry"], "rhvoice-data")
            self.assertEqual(meta1["source_revision"], "1.0.0")
            self.assertEqual(meta1["input_root"], str(out1.resolve()))
            self.assertEqual(
                [item["id"] for item in meta1["inputs"]],
                ["rhvoice-lang-ru", "rhvoice-voice-irina"],
            )
            for item in meta1["inputs"]:
                self.assertEqual(item["files"], 2)
            # Second resolution uses the content-addressed cache only.
            out2 = root / "out2"
            meta2 = resolver.resolve_entry(
                lock=lock,
                kind="data",
                engine="rhvoice",
                out_dir=out2,
                cache_dir=cache,
                download_fn=downloads,
                no_network=True,
            )
            self.assertEqual(len(downloads.calls), 2)
            self.assertEqual(meta1["inputs"], meta2["inputs"])
            self.assertEqual(
                sorted(p.relative_to(out1) for p in out1.rglob("*") if p.is_file()),
                sorted(p.relative_to(out2) for p in out2.rglob("*") if p.is_file()),
            )

    def test_resolves_espeak_data_and_native_layouts(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            orig = _write_tar(
                root / "orig.tar.xz",
                {
                    "src/Makefile": b"all:\n",
                    "src/speak_lib.h": b"int espeak_Initialize();\n",
                    "espeak-data/phondata": b"data",
                    "espeak-data/voices/en": b"name english\n",
                },
                prefix="espeak-1.48.04+dfsg/",
            )
            debian = _write_tar(
                root / "debian.tar.xz",
                {"changelog": b"espeak (1.48.04+dfsg-9)\n", "rules": b"#!/usr/bin/make\n"},
                prefix="debian/",
            )
            orig_bytes = orig.read_bytes()
            debian_bytes = debian.read_bytes()

            def lock_for(target_prefix: str) -> dict[str, object]:
                entry = _entry(
                    "espeak-native-source",
                    "source",
                    [
                        _archive_input(
                            "espeak-debian",
                            debian,
                            f"{target_prefix}/debian",
                            repo="debian/espeak",
                            commit="3" * 40,
                        ),
                        _archive_input(
                            "espeak-orig",
                            orig,
                            target_prefix,
                            repo="debian/espeak",
                        ),
                    ],
                    repo="debian/espeak",
                )
                return _lock(entry)

            files = {
                str(entry_input["url"]): (
                    debian_bytes if entry_input["id"] == "espeak-debian" else orig_bytes
                )
                for entry_input in lock_for("espeak")["entries"][0]["inputs"]
            }
            native_lock = lock_for("espeak")
            native_downloads = FakeDownloads(files)
            self.assertEqual(pu.validate_lock(native_lock), [])
            native_out = root / "native"
            resolver.resolve_entry(
                lock=native_lock,
                kind="native",
                engine="espeak",
                out_dir=native_out,
                cache_dir=root / "cache",
                download_fn=native_downloads,
            )
            self.assertTrue((native_out / "espeak" / "src" / "Makefile").is_file())
            self.assertTrue((native_out / "espeak" / "debian" / "changelog").is_file())

            data_entry = _entry(
                "espeak-data",
                "data",
                [
                    _archive_input(
                        "espeak-debian",
                        debian,
                        "source/debian",
                        repo="debian/espeak",
                        commit="3" * 40,
                        url=str(
                            next(
                                item["url"]
                                for item in native_lock["entries"][0]["inputs"]
                                if item["id"] == "espeak-debian"
                            )
                        ),
                    ),
                    _archive_input(
                        "espeak-orig",
                        orig,
                        "source",
                        repo="debian/espeak",
                        url=str(
                            next(
                                item["url"]
                                for item in native_lock["entries"][0]["inputs"]
                                if item["id"] == "espeak-orig"
                            )
                        ),
                    ),
                ],
                repo="debian/espeak",
            )
            data_out = root / "data"
            resolver.resolve_entry(
                lock=_lock(data_entry),
                kind="data",
                engine="espeak",
                out_dir=data_out,
                cache_dir=root / "cache",
                download_fn=native_downloads,
                no_network=True,
            )
            self.assertTrue(
                (data_out / "source" / "espeak-data" / "phondata").is_file()
            )
            self.assertTrue(
                (data_out / "source" / "debian" / "changelog").is_file()
            )

    def test_resolves_rhvoice_native_submodules(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            source = _write_tar(
                root / "rhvoice.tar.gz",
                {
                    "CMakeLists.txt": b"project(RHVoice)\n",
                    "src/CMakeLists.txt": b"add_library(RHVoice)\n",
                },
                prefix="RHVoice-abc/",
            )
            ccache = _write_tar(
                root / "ccache.tar.gz",
                {"CMakeLists.txt": b"# ccache module\n"},
                prefix="Ccache-111/",
            )
            sanitizers = _write_tar(
                root / "sanitizers.tar.gz",
                {"README.md": b"sanitizers module\n"},
                prefix="sanitizers-222/",
            )
            entry = _entry(
                "rhvoice-source",
                "source",
                [
                    _archive_input(
                        "ccache-cmake",
                        ccache,
                        "RHVoice/cmake/thirdParty/CCache",
                        repo="TheLartians/Ccache.cmake",
                        commit="4" * 40,
                    ),
                    _archive_input("rhvoice-source", source, "RHVoice"),
                    _archive_input(
                        "sanitizers-cmake",
                        sanitizers,
                        "RHVoice/cmake/thirdParty/sanitizers",
                        repo="arsenm/sanitizers-cmake",
                        commit="5" * 40,
                    ),
                ],
            )
            lock = _lock(entry)
            files = {
                str(item["url"]): {
                    "ccache-cmake": ccache,
                    "rhvoice-source": source,
                    "sanitizers-cmake": sanitizers,
                }[str(item["id"])].read_bytes()
                for item in entry["inputs"]
            }
            self.assertEqual(pu.validate_lock(lock), [])
            out = root / "native"
            meta = resolver.resolve_entry(
                lock=lock,
                kind="native",
                engine="rhvoice",
                out_dir=out,
                cache_dir=root / "cache",
                download_fn=FakeDownloads(files),
            )
            self.assertEqual(meta["entry"], "rhvoice-source")
            self.assertTrue(
                (out / "RHVoice" / "cmake" / "thirdParty" / "CCache" / "CMakeLists.txt").is_file()
            )
            self.assertTrue(
                (out / "RHVoice" / "cmake" / "thirdParty" / "sanitizers" / "README.md").is_file()
            )

    def test_rejects_tampered_missing_and_wrong_downloads(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, downloads = self._rhvoice_data_lock(root)
            cache = root / "cache"
            cache.mkdir()
            first = lock["entries"][0]["inputs"][0]
            self.assertIsInstance(first, dict)
            cache_file = cache / str(first["sha256"])
            cache_file.write_bytes(b"tampered")
            with self.assertRaisesRegex(resolver.ResolveError, "size mismatch"):
                resolver.resolve_entry(
                    lock=lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=root / "out1",
                    cache_dir=cache,
                    download_fn=downloads,
                )
            cache_file.write_bytes(b"x" * int(first["size"]))
            with self.assertRaisesRegex(resolver.ResolveError, "sha256 mismatch"):
                resolver.resolve_entry(
                    lock=lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=root / "out2",
                    cache_dir=cache,
                    download_fn=downloads,
                )
            # No network and no cache entry: fail closed.
            with self.assertRaisesRegex(resolver.ResolveError, "not present in cache"):
                resolver.resolve_entry(
                    lock=lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=root / "out3",
                    cache_dir=root / "empty-cache",
                    no_network=True,
                )
            # A downloader producing the wrong bytes must not populate cache.
            bad_root = root / "bad-download"
            bad_root.mkdir()
            bad_lock, _ = self._rhvoice_data_lock(bad_root)
            bad_cache = bad_root / "cache"
            with self.assertRaisesRegex(resolver.ResolveError, "size mismatch|sha256 mismatch"):
                resolver.resolve_entry(
                    lock=bad_lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=bad_root / "out",
                    cache_dir=bad_cache,
                    download_fn=lambda url, dest: dest.write_bytes(b"wrong"),
                )
            self.assertEqual(list(bad_cache.iterdir()), [])

    def test_rejects_unpinned_and_unsafe_targets(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, _ = self._rhvoice_data_lock(root)
            entry = lock["entries"][0]
            self.assertIsInstance(entry, dict)
            input_item = dict(entry["inputs"][0])
            for mutate, pattern in [
                (lambda i: i.__setitem__("needs_pin", True), "needs_pin"),
                (lambda i: i.pop("sha256"), "unpinned sha256"),
                (lambda i: i.__setitem__("sha256", None), "unpinned sha256"),
                (lambda i: i.__setitem__("size", None), "unpinned size"),
                (lambda i: i.__setitem__("size", 0), "unpinned size"),
                (lambda i: i.__setitem__("target", "../escape"), "unsafe target"),
                (lambda i: i.__setitem__("target", "/absolute"), "unsafe target"),
                (lambda i: i.__setitem__("target", "a/../b"), "unsafe target"),
                (lambda i: i.__setitem__("target", "a//b"), "unsafe target"),
            ]:
                bad = dict(input_item)
                mutate(bad)
                with self.subTest(mutate=mutate), self.assertRaisesRegex(
                    resolver.ResolveError, pattern
                ):
                    resolver.validate_inputs_pinned(
                        {**entry, "inputs": [bad]}
                    )
            with self.assertRaisesRegex(resolver.ResolveError, "needs_pin"):
                resolver.validate_inputs_pinned({**entry, "needs_pin": True})
            with self.assertRaisesRegex(resolver.ResolveError, "no pinned inputs"):
                resolver.validate_inputs_pinned({**entry, "inputs": []})
            # Tampered SHA in a structurally valid lock is rejected by resolver.
            bad_lock = _lock(
                _entry(
                    "rhvoice-data",
                    "data",
                    [
                        _archive_input(
                            "rhvoice-lang-ru",
                            root / "lang.tar.gz",
                            "languages/Russian",
                        )
                    ],
                )
            )
            # lang.tar.gz already exists from fixture setup.
            bad_lock["entries"][0]["inputs"][0]["sha256"] = "0" * 64
            with self.assertRaises(resolver.ResolveError):
                resolver.resolve_entry(
                    lock=bad_lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=root / "out",
                    cache_dir=root / "cache",
                    no_network=True,
                )

    def test_rejects_archive_traversal_symlinks_and_duplicate_members(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            cases: list[tuple[str, Path]] = []
            traversal = _write_tar(root / "traversal.tar.gz", {"../evil": b"x"}, prefix="")
            cases.append(("unsafe archive member path", traversal))
            absolute = _write_tar(root / "absolute.tar.gz", {"x": b"x"}, prefix="/")
            cases.append(("absolute archive member name", absolute))
            link = tarfile.TarInfo("root/link")
            link.type = tarfile.SYMTYPE
            link.linkname = "/etc/passwd"
            symlink = _write_tar(
                root / "symlink.tar.gz", {"root/file": b"x"}, prefix="", extra=[link]
            )
            cases.append(("link member", symlink))
            hard = tarfile.TarInfo("root/hard")
            hard.type = tarfile.LNKTYPE
            hard.linkname = "root/file"
            hardlink = _write_tar(
                root / "hardlink.tar.gz", {"root/file": b"x"}, prefix="", extra=[hard]
            )
            cases.append(("link member", hardlink))
            # Duplicate member names in one archive.
            duplicate = root / "duplicate.tar.gz"
            with tarfile.open(duplicate, "w:gz") as tf:
                for _ in range(2):
                    info = tarfile.TarInfo("root/file.txt")
                    data = b"same"
                    info.size = len(data)
                    tf.addfile(info, io.BytesIO(data))
            cases.append(("duplicate archive member", duplicate))
            for pattern, archive in cases:
                with self.subTest(archive=archive.name), self.assertRaisesRegex(
                    resolver.ResolveError, pattern
                ):
                    resolver.extract_input_archive(
                        archive, root / ("out-" + archive.stem), "target", what="test"
                    )
            # A symlinked cache entry is always rejected.
            good = _write_tar(root / "good.tar.gz", {"root/data": b"data"})
            digest = _sha256(good.read_bytes())
            cache = root / "cache"
            cache.mkdir()
            (cache / digest).symlink_to(good)
            with self.assertRaisesRegex(resolver.ResolveError, "not a regular file"):
                resolver.fetch_verified(
                    url="https://example.invalid/good.tar.gz",
                    sha256=digest,
                    size=good.stat().st_size,
                    cache_dir=cache,
                    what="test",
                    no_network=True,
                )

    def test_rejects_existing_output_and_non_empty_directory(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, downloads = self._rhvoice_data_lock(root)
            out = root / "out"
            out.mkdir()
            (out / "keep").write_text("x", encoding="utf-8")
            with self.assertRaisesRegex(resolver.ResolveError, "not empty"):
                resolver.resolve_entry(
                    lock=lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=out,
                    cache_dir=root / "cache",
                    download_fn=downloads,
                )
            self.assertEqual((out / "keep").read_text(encoding="utf-8"), "x")
            link = root / "out-link"
            link.symlink_to(out)
            with self.assertRaisesRegex(resolver.ResolveError, "not a directory"):
                resolver.resolve_entry(
                    lock=lock,
                    kind="data",
                    engine="rhvoice",
                    out_dir=link,
                    cache_dir=root / "cache",
                    download_fn=downloads,
                )

    def test_cli_writes_metadata_and_fails_closed_without_cache(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, _ = self._rhvoice_data_lock(root)
            lock_path = root / "lock.json"
            lock_path.write_text(json.dumps(lock, indent=2, sort_keys=True), encoding="utf-8")
            # Populate the cache via an in-process resolution using a separate out.
            resolver.resolve_entry(
                lock=lock,
                kind="data",
                engine="rhvoice",
                out_dir=root / "seed",
                cache_dir=root / "cache",
                download_fn=FakeDownloads(
                    {
                        str(item["url"]): Path(
                            {
                                "rhvoice-lang-ru": root / "lang.tar.gz",
                                "rhvoice-voice-irina": root / "voice.tar.gz",
                            }[str(item["id"])]
                        ).read_bytes()
                        for item in lock["entries"][0]["inputs"]
                    }
                ),
            )
            metadata_path = root / "resolution.json"
            out = root / "out"
            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    str(SCRIPT_DIR / "resolve_plugin_inputs.py"),
                    "data",
                    "--lock",
                    str(lock_path),
                    "--engine",
                    "rhvoice",
                    "--out",
                    str(out),
                    "--cache-dir",
                    str(root / "cache"),
                    "--metadata-out",
                    str(metadata_path),
                    "--no-network",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            printed = json.loads(proc.stdout)
            written = json.loads(metadata_path.read_text(encoding="utf-8"))
            self.assertEqual(printed, written)
            self.assertEqual(written["input_root"], str(out.resolve()))
            self.assertTrue((out / "languages" / "Russian" / "language.info").is_file())
            # Missing cache entry with --no-network exits 2 without creating out.
            failed_out = root / "failed"
            proc = subprocess.run(
                [
                    sys.executable,
                    "-I",
                    str(SCRIPT_DIR / "resolve_plugin_inputs.py"),
                    "data",
                    "--lock",
                    str(lock_path),
                    "--engine",
                    "rhvoice",
                    "--out",
                    str(failed_out),
                    "--cache-dir",
                    str(root / "missing-cache"),
                    "--no-network",
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 2)
            self.assertIn("not present in cache", proc.stderr)
            self.assertFalse(failed_out.exists())

    def test_repo_lock_entries_are_resolvable_contract(self) -> None:
        lock = pu.load_lock(REPO_ROOT / "plugins" / "upstreams.lock.json")
        self.assertEqual(pu.validate_lock(lock), [])
        for engine, entry_id in resolver.DATA_ENGINES.items():
            entry = resolver._entry_for_engine(lock, engine, "data")
            self.assertEqual(entry["id"], entry_id)
            inputs = resolver.validate_inputs_pinned(entry)
            self.assertTrue(inputs)
            for item in inputs:
                self.assertNotIn("needs_pin", item)
        for engine, entry_id in resolver.NATIVE_ENGINES.items():
            entry = resolver._entry_for_engine(lock, engine, "native")
            self.assertEqual(entry["id"], entry_id)
            inputs = resolver.validate_inputs_pinned(entry)
            self.assertTrue(inputs)


if __name__ == "__main__":
    unittest.main()
