#!/usr/bin/env python3
"""Tests for scripts/resolve_plugin_inputs.py (offline, no upstream network)."""
from __future__ import annotations

import contextlib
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

import vg_tmp  # noqa: E402

vg_tmp.configure()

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

    def _espeak_ng_source_tar(
        self,
        root: Path,
        files: dict[str, bytes] | None = None,
        *,
        directories: list[str] | None = None,
    ) -> Path:
        payload = {
            "Makefile.am": b"SUBDIRS = src\n",
            "configure.ac": b"AC_INIT([espeak-ng], [1.52.0])\n",
            "src/espeak-ng.c": b"int main(void) { return 0; }\n",
            "src/libespeak-ng/compiledata.c": b"/* compiledata */\n",
            "phsource/phonemes": b"phoneme data\n",
        }
        payload.update(files or {})
        return _write_tar(
            root / "espeak-ng.tar.gz",
            payload,
            prefix="espeak-ng-1.52.0/",
            directories=directories if directories is not None else ["dictsource"],
        )

    def _espeak_ng_lock(
        self, root: Path, *, source: Path | None = None
    ) -> tuple[dict[str, object], FakeDownloads]:
        archive = source or self._espeak_ng_source_tar(root)
        entry = _entry(
            "espeak-ng-data",
            "data",
            [
                _archive_input(
                    "espeak-ng-source",
                    archive,
                    "source",
                    repo="espeak-ng/espeak-ng",
                    commit="6" * 40,
                )
            ],
            repo="espeak-ng/espeak-ng",
            ref="1.52.0",
        )
        entry["build_recipe_id"] = "espeak-ng-data-build-v1"
        entry["artifact_source"] = "built"
        entry["expected_artifacts"] = [
            {
                "id": "espeak-ng-data",
                "archive": "espeak-ng-data-1.0.0.tar.gz",
                "sha256": "a" * 64,
                "size": 1234,
            }
        ]
        files = {str(item["url"]): archive.read_bytes() for item in entry["inputs"]}
        return _lock(entry), FakeDownloads(files)

    def test_resolves_espeak_ng_data_and_native_with_pinned_artifact(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, downloads = self._espeak_ng_lock(root)
            self.assertEqual(pu.validate_lock(lock), [])
            artifacts = resolver.validate_expected_artifacts_pinned(lock["entries"][0])
            self.assertEqual([item["id"] for item in artifacts], ["espeak-ng-data"])
            for kind in ("data", "native"):
                with self.subTest(kind=kind):
                    out = root / kind
                    meta = resolver.resolve_entry(
                        lock=lock,
                        kind=kind,
                        engine="espeak-ng",
                        out_dir=out,
                        cache_dir=root / "cache",
                        download_fn=downloads,
                        no_network=kind == "native",
                    )
                    self.assertEqual(meta["kind"], kind)
                    self.assertEqual(meta["engine"], "espeak-ng")
                    self.assertEqual(meta["entry"], "espeak-ng-data")
                    self.assertEqual(meta["source_revision"], "1.52.0")
                    self.assertEqual(meta["input_root"], str(out.resolve()))
                    self.assertTrue(
                        (out / "source" / "src" / "espeak-ng.c").is_file()
                    )
            self.assertEqual(len(downloads.calls), 1)
            parser = resolver.build_parser()
            for kind in ("data", "native"):
                args = parser.parse_args(
                    [kind, "--engine", "espeak-ng", "--out", str(root / "cli")]
                )
                self.assertEqual(args.engine, "espeak-ng")
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                parser.parse_args(["data", "--engine", "unknown", "--out", "x"])

    def test_espeak_ng_rejects_incomplete_source_tree(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            cases = [
                ("missing marker", {"src/espeak-ng.c": None}, None, "source/src/espeak-ng.c"),
                (
                    "missing dictsource",
                    {},
                    [],
                    "source/dictsource",
                ),
            ]
            for name, removed, directories, pattern in cases:
                with self.subTest(case=name):
                    case_root = root / name.replace(" ", "-")
                    case_root.mkdir()
                    files = {
                        key: value
                        for key, value in {
                            "Makefile.am": b"SUBDIRS = src\n",
                            "configure.ac": b"AC_INIT([espeak-ng], [1.52.0])\n",
                            "src/espeak-ng.c": b"int main(void) { return 0; }\n",
                            "src/libespeak-ng/compiledata.c": b"/* compiledata */\n",
                            "phsource/phonemes": b"phoneme data\n",
                        }.items()
                        if key not in removed
                    }
                    source = _write_tar(
                        case_root / "espeak-ng.tar.gz",
                        files,
                        prefix="espeak-ng-1.52.0/",
                        directories=directories,
                    )
                    lock, downloads = self._espeak_ng_lock(case_root, source=source)
                    with self.assertRaisesRegex(resolver.ResolveError, pattern):
                        resolver.resolve_entry(
                            lock=lock,
                            kind="data",
                            engine="espeak-ng",
                            out_dir=case_root / "out",
                            cache_dir=case_root / "cache",
                            download_fn=downloads,
                        )
                    self.assertFalse((case_root / "out").exists())

    def _newfon_lock(
        self,
        root: Path,
        *,
        omitted: set[str] | None = None,
    ) -> tuple[dict[str, object], FakeDownloads]:
        omitted = omitted or set()
        commit = "1" * 40
        components = [
            (
                "newfon",
                "newfon",
                "nikkov199525/newfon",
                "newfon-abc/",
                {"src/Makefile": b"all:\n"},
            ),
            (
                "newfon-core",
                "newfon/Newfon_core",
                "nikkov199525/Newfon_core",
                "Newfon_core-abc/",
                {
                    "include/newfon_core.h": b"int newfon_core_init(void);\n",
                    "Makefile": b"all:\n",
                },
            ),
            (
                "rulex",
                "newfon/external/rulex",
                "poretsky/rulex",
                "rulex-abc/",
                {
                    "src/lexholder.c": b"int lexholder(void) { return 0; }\n",
                    "src/lexdb.c": b"int lexdb(void) { return 0; }\n",
                    "src/coder.c": b"int coder(void) { return 0; }\n",
                    "src/lexdb.h": b"int lexdb(void);\n",
                    "src/coder.h": b"int coder(void);\n",
                    "data/explicit.dict": b"explicit\n",
                    "data/implicit.dict": b"implicit\n",
                    "data/lexicon.rules": b"lexicon\n",
                    "data/general.rules": b"general\n",
                    "data/prefix.rules": b"prefix\n",
                    "data/correction.rules": b"correction\n",
                },
            ),
            (
                "lmdb",
                "newfon/external/lmdb",
                "LMDB/lmdb",
                "lmdb-abc/",
                {
                    "libraries/liblmdb/mdb.c": b"int mdb(void) { return 0; }\n",
                    "libraries/liblmdb/midl.c": b"int midl(void) { return 0; }\n",
                    "libraries/liblmdb/lmdb.h": b"int mdb(void);\n",
                    "libraries/liblmdb/midl.h": b"int midl(void);\n",
                },
            ),
        ]
        inputs: list[dict[str, object]] = []
        urls: dict[str, bytes] = {}
        for input_id, target, repo, prefix, payload in components:
            kept = {
                name: data
                for name, data in payload.items()
                if f"{target}/{name}" not in omitted
            }
            archive = _write_tar(
                root / f"newfon-{input_id}.tar.gz",
                kept,
                prefix=prefix,
            )
            item = _archive_input(
                input_id,
                archive,
                target,
                repo=repo,
                commit=commit,
            )
            inputs.append(item)
            urls[str(item["url"])] = archive.read_bytes()
        data_entry = _entry(
            "newfon-rulex-data",
            "data",
            inputs,
            repo="nikkov199525/newfon",
            ref="V2026.10.26",
        )
        data_entry["commit"] = commit
        data_entry["source_url"] = "https://example.invalid/newfon-tag"
        data_entry["build_recipe_id"] = "newfon-rulex-data-build-v1"
        data_entry["artifact_source"] = "built"
        data_entry["expected_artifacts"] = [
            {
                "id": "newfon-rulex-data",
                "archive": "newfon-rulex-data-0.5.0.tar.gz",
                "sha256": "b" * 64,
                "size": 4321,
            }
        ]
        source_entry = _entry(
            "newfon-source",
            "source",
            [dict(item) for item in inputs],
            repo="nikkov199525/newfon",
            ref="V2026.10.26",
        )
        source_entry["commit"] = commit
        source_entry["source_url"] = "https://example.invalid/newfon-tag"
        source_entry["build_recipe_id"] = "newfon-source-build-v1"
        return _lock(data_entry, source_entry), FakeDownloads(urls)

    def test_resolves_newfon_data_and_external_engine_contract(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, downloads = self._newfon_lock(root)
            self.assertEqual(pu.validate_lock(lock), [])
            data_entry = next(
                item for item in lock["entries"] if item["id"] == "newfon-rulex-data"
            )
            artifacts = resolver.validate_expected_artifacts_pinned(data_entry)
            self.assertEqual(
                [item["id"] for item in artifacts], ["newfon-rulex-data"]
            )
            out = root / "data"
            meta = resolver.resolve_entry(
                lock=lock,
                kind="data",
                engine="newfon",
                out_dir=out,
                cache_dir=root / "cache",
                download_fn=downloads,
            )
            self.assertEqual(meta["kind"], "data")
            self.assertEqual(meta["engine"], "newfon")
            self.assertEqual(meta["entry"], "newfon-rulex-data")
            self.assertEqual(meta["source_revision"], "1" * 40)
            self.assertEqual(
                meta["source_url"], "https://example.invalid/newfon-tag"
            )
            self.assertEqual(
                [item["id"] for item in meta["inputs"]],
                ["lmdb", "newfon", "newfon-core", "rulex"],
            )
            self.assertTrue((out / "newfon" / "src" / "Makefile").is_file())
            self.assertTrue(
                (
                    out
                    / "newfon"
                    / "external"
                    / "rulex"
                    / "data"
                    / "correction.rules"
                ).is_file()
            )
            self.assertTrue(
                (
                    out
                    / "newfon"
                    / "external"
                    / "lmdb"
                    / "libraries"
                    / "liblmdb"
                    / "mdb.c"
                ).is_file()
            )
            self.assertEqual(len(downloads.calls), 4)
            # The native build no longer resolves an upstream source tree: newfon
            # is consumed through the pinned staticlib engine release contract.
            self.assertNotIn("newfon", resolver.NATIVE_ENGINES)
            contract = resolver.ENGINE_CONTRACTS["newfon"]
            self.assertEqual(contract["header"], "include/newfon_tts.h")
            self.assertEqual(contract["staticlib_out"], "libnewfon_tts.a")
            self.assertEqual(contract["licenses_prefix"], "licenses/")
            with self.assertRaisesRegex(
                resolver.ResolveError, "unsupported native engine 'newfon'"
            ):
                resolver.resolve_entry(
                    lock=lock,
                    kind="native",
                    engine="newfon",
                    out_dir=root / "native",
                    cache_dir=root / "cache",
                    download_fn=downloads,
                )
            parser = resolver.build_parser()
            args = parser.parse_args(
                ["data", "--engine", "newfon", "--out", str(root / "cli")]
            )
            self.assertEqual(args.engine, "newfon")
            with self.assertRaises(SystemExit):
                parser.parse_args(
                    ["native", "--engine", "newfon", "--out", str(root / "cli")]
                )

    def test_newfon_rejects_incomplete_source_tree(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            cases = [
                (
                    "missing rulex rules",
                    {"newfon/external/rulex/data/correction.rules"},
                    "newfon/external/rulex/data/correction.rules",
                ),
                (
                    "missing lmdb source",
                    {"newfon/external/lmdb/libraries/liblmdb/mdb.c"},
                    "newfon/external/lmdb/libraries/liblmdb/mdb.c",
                ),
            ]
            for name, omitted, pattern in cases:
                with self.subTest(case=name):
                    case_root = root / name.replace(" ", "-")
                    case_root.mkdir()
                    lock, downloads = self._newfon_lock(
                        case_root, omitted=omitted
                    )
                    kind_out = case_root / "data-out"
                    with self.assertRaisesRegex(
                        resolver.ResolveError, pattern
                    ):
                        resolver.resolve_entry(
                            lock=lock,
                            kind="data",
                            engine="newfon",
                            out_dir=kind_out,
                            cache_dir=case_root / "cache",
                            download_fn=downloads,
                        )
                    self.assertFalse(kind_out.exists())

    def test_rejects_unpinned_expected_artifacts(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-resolve-test-") as raw:
            root = Path(raw)
            lock, _ = self._espeak_ng_lock(root)
            entry = lock["entries"][0]
            self.assertIsInstance(entry, dict)
            artifact = dict(entry["expected_artifacts"][0])
            cases = [
                (lambda e: e.__setitem__("expected_artifacts", []), "requires pinned expected_artifacts"),
                (lambda e: e["expected_artifacts"][0].__setitem__("needs_pin", True), "needs_pin"),
                (lambda e: e["expected_artifacts"][0].pop("sha256"), "unpinned sha256"),
                (lambda e: e["expected_artifacts"][0].__setitem__("sha256", "A" * 64), "unpinned sha256"),
                (lambda e: e["expected_artifacts"][0].__setitem__("size", 0), "unpinned size"),
                (lambda e: e["expected_artifacts"][0].__setitem__("size", True), "unpinned size"),
                (lambda e: e["expected_artifacts"][0].pop("archive"), "no archive or url"),
            ]
            for mutate, pattern in cases:
                bad = json.loads(json.dumps(entry))
                mutate(bad)
                with self.subTest(pattern=pattern), self.assertRaisesRegex(
                    resolver.ResolveError, pattern
                ):
                    resolver.validate_expected_artifacts_pinned(bad)
            # A built entry without any artifact record is rejected at resolution time.
            bad_lock = json.loads(json.dumps(lock))
            bad_lock["entries"][0]["expected_artifacts"] = []
            with self.assertRaisesRegex(
                resolver.ResolveError,
                "must not be empty for artifact_source='built'",
            ):
                resolver.resolve_entry(
                    lock=bad_lock,
                    kind="data",
                    engine="espeak-ng",
                    out_dir=root / "out",
                    cache_dir=root / "cache",
                    no_network=True,
                )
            # Upstream entries without expected artifacts remain valid.
            upstream = json.loads(json.dumps(entry))
            upstream.pop("artifact_source")
            upstream["expected_artifacts"] = []
            self.assertEqual(resolver.validate_expected_artifacts_pinned(upstream), [])
            self.assertEqual(artifact["id"], "espeak-ng-data")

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
            for item in resolver.validate_expected_artifacts_pinned(entry):
                self.assertNotIn("needs_pin", item)
        for engine, entry_id in resolver.NATIVE_ENGINES.items():
            entry = resolver._entry_for_engine(lock, engine, "native")
            self.assertEqual(entry["id"], entry_id)
            inputs = resolver.validate_inputs_pinned(entry)
            self.assertTrue(inputs)
            for item in resolver.validate_expected_artifacts_pinned(entry):
                self.assertNotIn("needs_pin", item)


if __name__ == "__main__":
    unittest.main()
