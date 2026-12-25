#!/usr/bin/env python3
"""Independent Wave 2 Stream E checks for ADR-0019 Phase 2/3/4.

Covers ELF audit negative cases beyond test_elf_audit.py, lock fail-closed and
unpinned handling, deterministic archive/catalog output and frozen v1 bytes.
Offline, stdlib only, hermetic temp directories.
"""
from __future__ import annotations

import copy
import hashlib
import io
import json
import os
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import build_plugin_catalog as builder  # noqa: E402
import elf_audit as audit  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

HAVE_ELF_TOOLS = all(shutil.which(t) for t in ("gcc", "patchelf", "readelf", "ldd"))
SHA = "a" * 64
COMMIT = "b" * 40


def _write_mutated_tar(path: Path, members: list[tarfile.TarInfo], payloads: dict[str, bytes] | None = None) -> Path:
    with tarfile.open(path, "w:gz") as tf:
        for info in members:
            data = (payloads or {}).get(info.name, b"x")
            tf.addfile(info, io.BytesIO(data) if info.isfile() else None)
    return path


def _tar_file(name: str, data: bytes = b"x", mode: int = 0o644) -> tarfile.TarInfo:
    info = tarfile.TarInfo(name)
    info.size = len(data)
    info.mode = mode
    info.mtime = 0
    return info


class HostRequirementsNegativeTest(unittest.TestCase):
    def test_negative_matrix_and_valid(self) -> None:
        valid = {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": "3.4.30",
            "kernel_min": "5.10",
            "bundled_libs": ["libstdc++.so.6"],
        }
        self.assertIsNone(audit._validate_host_requirements(valid))
        musl_valid = {
            **valid,
            "libc": {"type": "musl", "min_version": "1.2.4"},
            "glibcxx_max": None,
        }
        self.assertIsNone(audit._validate_host_requirements(musl_valid))
        cases: list[tuple[str, object]] = [
            ("not dict", []),
            ("missing glibcxx_max", {k: v for k, v in valid.items() if k != "glibcxx_max"}),
            ("missing bundled_libs", {k: v for k, v in valid.items() if k != "bundled_libs"}),
            ("unsorted libs", {**valid, "bundled_libs": ["libz.so.1", "libstdc++.so.6"]}),
            ("duplicate libs", {**valid, "bundled_libs": ["libstdc++.so.6", "libstdc++.so.6"]}),
            ("bad libc version", {**valid, "libc": {"type": "glibc", "min_version": "x"}}),
            ("bad glibcxx", {**valid, "glibcxx_max": "latest"}),
            ("musl with glibcxx", {**musl_valid, "glibcxx_max": "3.4.30"}),
            ("bad os", {**valid, "os": "plan9"}),
            ("bad arch", {**valid, "arch": "riscv64"}),
            ("bundled glibc", {**valid, "bundled_libs": ["libc.so.6"]}),
        ]
        for label, doc in cases:
            with self.subTest(label=label):
                self.assertIsNotNone(audit._validate_host_requirements(doc))


class DataArchiveNegativeTest(unittest.TestCase):
    def test_unsafe_symlink_fifo_empty_and_zip_elf(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-e2e-data-") as raw:
            root = Path(raw)
            link = tarfile.TarInfo("data/link")
            link.type = tarfile.SYMTYPE
            link.linkname = "/etc/passwd"
            hard = tarfile.TarInfo("data/hard")
            hard.type = tarfile.LNKTYPE
            hard.linkname = "data/file"
            fifo = tarfile.TarInfo("data/fifo")
            fifo.type = tarfile.FIFOTYPE
            cases = [
                ("absolute path", [_tar_file("/abs/file")], "unsafe archive member path"),
                ("dotdot", [_tar_file("a/../escape")], "unsafe archive member path"),
                ("symlink", [_tar_file("data/file"), link], "non-regular archive member"),
                ("hardlink", [_tar_file("data/file"), hard], "non-regular archive member"),
                ("fifo", [_tar_file("data/file"), fifo], "non-regular archive member"),
                ("empty", [], "data archive is empty"),
                ("ELF", [_tar_file("payload.bin", b"\x7fELF" + b"\0" * 60)], "ELF file is not allowed"),
                ("native name", [_tar_file("lib/libfoo.so.1", b"x")], "native library/executable name"),
            ]
            for idx, (label, members, pattern) in enumerate(cases):
                path = root / f"case{idx}.tar.gz"
                payloads = {"payload.bin": b"\x7fELF" + b"\0" * 60}
                _write_mutated_tar(path, members, payloads)
                with self.subTest(label=label):
                    report = audit._archive_scan_data(path)
                    self.assertFalse(report["ok"])
                    self.assertTrue(any(pattern in v for v in report["violations"]), report["violations"])
            missing = root / "missing.tar.gz"
            with self.assertRaises(audit.AuditError):
                audit._archive_scan_data(missing)


@unittest.skipUnless(HAVE_ELF_TOOLS, "requires gcc, patchelf, readelf, ldd")
class BundleStructuralNegativeTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.TemporaryDirectory(prefix="voicego-e2e-bundle-")
        root = Path(cls.tmp.name)
        cls.root = root
        (root / "m.c").write_text("int main(void) { return 0; }\n", encoding="utf-8")
        subprocess.run(["gcc", "-o", str(root / "engine"), str(root / "m.c")], check=True)

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp.cleanup()

    def _base(self, name: str) -> Path:
        b = self.root / name
        if b.exists():
            shutil.rmtree(b)
        (b / "lib").mkdir(parents=True)
        shutil.copy2(self.root / "engine", b / "voicego-engine-demo")
        return b

    def test_missing_engine_symlinks_fifo_unexpected_elf(self) -> None:
        empty = self.root / "empty"
        empty.mkdir(exist_ok=True)
        report = audit.audit_bundle(empty, "demo")
        self.assertFalse(report["ok"])
        self.assertTrue(any("missing engine binary" in v for v in report["violations"]))

        b = self._base("symlinks")
        (b / "data.txt").write_text("ok\n", encoding="utf-8")
        (b / "link.txt").symlink_to(b / "data.txt")
        outside = self.root / "outside"
        outside.mkdir(exist_ok=True)
        (b / "linkdir").symlink_to(outside)
        report = audit.audit_bundle(b, "demo")
        self.assertTrue(any("symlinks are not allowed" in v for v in report["violations"]), report["violations"])
        self.assertTrue(any("symlink directories are not allowed" in v for v in report["violations"]), report["violations"])

        b = self._base("fifo")
        os.mkfifo(b / "pipe")
        report = audit.audit_bundle(b, "demo")
        self.assertTrue(any("non-regular file in bundle" in v for v in report["violations"]), report["violations"])

        b = self._base("unexpected")
        shutil.copy2(self.root / "engine", b / "extra-engine")
        report = audit.audit_bundle(b, "demo")
        self.assertTrue(any("ELF file outside engine root or lib/" in v for v in report["violations"]), report["violations"])

        b = self._base("bad-os-arch")
        report = audit.audit_bundle(b, "demo", os_name="windows", arch="riscv64")
        self.assertTrue(any("unsupported os" in v for v in report["violations"]), report["violations"])
        self.assertTrue(any("unsupported arch" in v for v in report["violations"]), report["violations"])


def _lock_entry(**overrides: object) -> dict[str, object]:
    entry: dict[str, object] = {
        "id": "demo",
        "kind": "source",
        "repo": "Owner/Repo",
        "ref": "v1.0.0",
        "source_url": "https://example.invalid/source",
        "license": "MIT",
        "watched": "releases",
        "expected_artifacts": [
            {
                "id": "demo-tar",
                "url": "https://example.invalid/demo-1.0.0.tar.gz",
                "sha256": SHA,
                "size": 10,
            }
        ],
        "build_recipe_id": "demo-v1",
        "notes": "",
    }
    entry.update(overrides)
    return entry


def _valid_lock() -> dict[str, object]:
    return {"schema_version": 1, "entries": [_lock_entry()]}


class LockFailClosedTest(unittest.TestCase):
    def test_valid_fixture_and_mutations(self) -> None:
        good = _valid_lock()
        self.assertEqual(pu.validate_lock(good), [])
        self.assertEqual(pu.pending_pin_report(good)["total"], 0)

        mutations: list[tuple[str, object, str]] = []
        cases = [
            ("schema bool", lambda d: d.__setitem__("schema_version", True), "schema_version"),
            ("schema 2", lambda d: d.__setitem__("schema_version", 2), "schema_version"),
            ("unknown top", lambda d: d.__setitem__("extra", 1), "unknown field"),
            ("empty entries", lambda d: d.__setitem__("entries", []), "non-empty list"),
            ("missing field", lambda d: d["entries"][0].pop("license"), "missing required field"),
            ("unknown entry field", lambda d: d["entries"][0].__setitem__("nope", 1), "unknown field"),
            ("bad repo", lambda d: d["entries"][0].__setitem__("repo", "not-a-repo"), "owner/name"),
            ("bad source url", lambda d: d["entries"][0].__setitem__("source_url", "http://x/y"), "https URL"),
            ("bad ref whitespace", lambda d: d["entries"][0].__setitem__("ref", "v 1"), "whitespace"),
            ("bad commit", lambda d: d["entries"][0].__setitem__("commit", "abc"), "40 lowercase hex"),
            ("tampered sha", lambda d: d["entries"][0]["expected_artifacts"][0].__setitem__("sha256", "A" * 64), "lowercase hex"),
            ("bad size zero", lambda d: d["entries"][0]["expected_artifacts"][0].__setitem__("size", 0), "positive integer"),
            ("bad artifact url", lambda d: d["entries"][0]["expected_artifacts"][0].__setitem__("url", "file:///x"), "https URL"),
            ("dup artifact ids", lambda d: d["entries"][0]["expected_artifacts"].append({**copy.deepcopy(d["entries"][0]["expected_artifacts"][0]), "url": "https://example.invalid/other.tar.gz"}), "duplicate artifact ids"),
            ("unsorted artifact ids", lambda d: d["entries"][0].__setitem__("expected_artifacts", [{"id": "z", "url": "https://example.invalid/z.tar.gz", "sha256": SHA, "size": 1}, {"id": "a", "url": "https://example.invalid/a.tar.gz", "sha256": SHA, "size": 1}]), "sorted by id"),
            ("needs_pin with ref", lambda d: d["entries"][0].__setitem__("needs_pin", True), "must be null when needs_pin"),
            ("needs_pin input sha", lambda d: d["entries"][0].__setitem__("inputs", [{"id": "a", "repo": "Owner/Repo", "commit": COMMIT, "target": "src", "url": "https://example.invalid/in.tar.gz", "sha256": SHA, "size": 1, "needs_pin": True}]), "must be null or omitted"),
            ("bad input target", lambda d: d["entries"][0].__setitem__("inputs", [{"id": "a", "repo": "Owner/Repo", "commit": COMMIT, "target": "../x", "url": "https://example.invalid/in.tar.gz", "sha256": SHA, "size": 1}]), "must not contain"),
            ("unsorted inputs", lambda d: d["entries"][0].__setitem__("inputs", [{"id": "b", "repo": "Owner/Repo", "commit": COMMIT, "target": "b", "url": "https://example.invalid/b.tar.gz", "sha256": SHA, "size": 1}, {"id": "a", "repo": "Owner/Repo", "commit": COMMIT, "target": "a", "url": "https://example.invalid/a.tar.gz", "sha256": SHA, "size": 1}]), "sorted by id"),
        ]
        for label, mutate, pattern in cases:
            doc = copy.deepcopy(good)
            mutate(doc)  # type: ignore[operator]
            with self.subTest(label=label):
                errors = pu.validate_lock(doc)
                self.assertTrue(any(pattern in e for e in errors), errors)
        # entries must be sorted and duplicate ids rejected.
        two = {
            "schema_version": 1,
            "entries": [
                _lock_entry(id="b", expected_artifacts=[{"id": "b", "url": "https://example.invalid/b.tar.gz", "sha256": SHA, "size": 1}]),
                _lock_entry(id="a", expected_artifacts=[{"id": "a", "url": "https://example.invalid/a.tar.gz", "sha256": SHA, "size": 1}]),
            ],
        }
        self.assertTrue(any("sorted by id" in e for e in pu.validate_lock(two)))
        dup = {"schema_version": 1, "entries": [_lock_entry(), _lock_entry()]}
        self.assertTrue(any("duplicate entry ids" in e for e in pu.validate_lock(dup)))
        # Built artifacts must be pinned or explicitly pending; pending fields fail closed.
        built = _valid_lock()
        built["entries"][0].update(
            {"artifact_source": "built", "expected_artifacts": [{"id": "out", "archive": "out.tar.gz"}]}
        )
        self.assertTrue(any("sha256" in e for e in pu.validate_lock(built)))
        built["entries"][0]["expected_artifacts"][0]["needs_pin"] = True
        self.assertEqual(pu.validate_lock(built), [])

    def test_duplicate_json_keys_and_cli_require_pinned(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-e2e-lock-") as raw:
            root = Path(raw)
            dup_path = root / "dup.json"
            dup_path.write_text('{"schema_version":1,"schema_version":1,"entries":[]}', encoding="utf-8")
            with self.assertRaises(pu.LockError):
                pu.load_lock(dup_path)

            pending_entry = _lock_entry(
                id="pending",
                ref=None,
                needs_pin=True,
                artifact_source="built",
                expected_artifacts=[{"id": "out", "archive": "out.tar.gz", "needs_pin": True}],
                inputs=[
                    {
                        "id": "src",
                        "repo": "Owner/Repo",
                        "commit": COMMIT,
                        "target": "src/main",
                        "url": "https://example.invalid/src.tar.gz",
                        "sha256": None,
                        "size": None,
                        "needs_pin": True,
                    }
                ],
            )
            pending_lock = {"schema_version": 1, "entries": [pending_entry]}
            self.assertEqual(pu.validate_lock(pending_lock), [])
            report = pu.pending_pin_report(pending_lock)
            self.assertEqual(report["total"], 3)
            self.assertEqual(report["pending_entries"], ["pending"])
            self.assertEqual(report["pending_inputs"], ["pending:src"])
            pending_path = root / "pending.json"
            pending_path.write_text(json.dumps(pending_lock), encoding="utf-8")

            cli = [sys.executable, str(SCRIPT_DIR / "plugin_upstreams.py"), "validate", "--lock", str(pending_path)]
            relaxed = subprocess.run(cli, capture_output=True, text=True, check=False)
            self.assertEqual(relaxed.returncode, 0, relaxed.stderr)
            strict = subprocess.run(cli + ["--require-pinned"], capture_output=True, text=True, check=False)
            self.assertNotEqual(strict.returncode, 0)
            self.assertIn("entry needs pin: pending", strict.stderr)
            self.assertIn("input needs pin: pending:src", strict.stderr)

            tampered_path = root / "tampered.json"
            bad = _valid_lock()
            bad["entries"][0]["expected_artifacts"][0]["sha256"] = "0" * 64
            tampered_path.write_text(json.dumps(bad), encoding="utf-8")
            # Mutating a hash alone keeps the document structurally valid but changes pin.
            self.assertEqual(pu.validate_lock(bad), [])
            repo_lock = SCRIPT_DIR.parent / "plugins" / "upstreams.lock.json"
            self.assertTrue(repo_lock.is_file())
            repo_doc = pu.load_lock(repo_lock)
            self.assertEqual(pu.validate_lock(repo_doc), [])


def _bundle_files(engine: str) -> dict[str, dict[str, object]]:
    files = {
        f"voicego-engine-{engine}": {"sha256": "1" * 64, "size": 1, "mode": "0755"},
        f"{engine}.example.toml": {"sha256": "2" * 64, "size": 1, "mode": "0644"},
        "LICENSE.txt": {"sha256": "3" * 64, "size": 1, "mode": "0644"},
    }
    if engine == "newfon":
        files["lib/librulexdb-newfon.so.2"] = {
            "sha256": "4" * 64,
            "size": 1,
            "mode": "0644",
        }
    if engine == "espeak-ng":
        files["lib/libespeak-ng.so.1"] = {
            "sha256": "5" * 64,
            "size": 1,
            "mode": "0644",
        }
    return files


# Current schema-2 bundle versions.  They must stay distinct from the frozen
# schema-1 release assets (espeak 1.0.0, newfon 0.3.0, piper 1.0.0,
# rhvoice 1.0.1).
CURRENT_BUNDLE_VERSIONS = {
    "espeak": "1.0.2",
    "newfon": "0.5.0",
    "piper": "1.1.0",
    "rhvoice": "1.0.2",
}


def _result(
    root: Path, engine: str = "espeak", version: str | None = None
) -> dict[str, object]:
    version = version or CURRENT_BUNDLE_VERSIONS[engine]
    staged = root / f"{engine}-{version}.tar.gz"
    staged.write_bytes(f"bundle:{engine}:{version}".encode("ascii"))
    digest = hashlib.sha256(staged.read_bytes()).hexdigest()
    result: dict[str, object] = {
        "engine": engine,
        "version": version,
        "manifest": metadata.manifest_metadata(engine, version, "rev", _bundle_files(engine)),
        "archive_name": f"{engine}-{version}-linux-amd64.tar.gz",
        "staged_path": staged,
        "sha256": digest,
        "size": staged.stat().st_size,
        "catalog_tags": list(metadata.ENGINE_META[engine]["catalog_tags"]),
        "host_requirements": {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": "3.4.30",
            "kernel_min": "5.10",
            "bundled_libs": ["libstdc++.so.6"],
        },
    }
    if engine == "newfon":
        result["data_artifacts"] = {
            "newfon-rulex-data": {
                "id": "newfon-rulex-data",
                "asset_version": "0.5.0",
                "archive_name": "newfon-rulex-data-0.5.0.tar.gz",
                "sha256": "d" * 64,
                "size": 123,
            }
        }
    return result


class DeterminismAndFrozenV1Test(unittest.TestCase):
    def test_archive_bytes_members_and_catalog_determinism(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-e2e-determinism-") as raw:
            root = Path(raw)
            entries = [
                ("b/file.txt", b"second", 0o644),
                ("a/run.sh", b"#!/bin/sh\n", 0o755),
                ("a/data.bin", b"\x00\x01", 0o644),
            ]
            first = root / "one.tar.gz"
            second = root / "two.tar.gz"
            common.write_tar_gz(first, entries)
            common.write_tar_gz(second, list(reversed(entries)))
            self.assertEqual(first.read_bytes(), second.read_bytes())
            self.assertEqual(hashlib.sha256(first.read_bytes()).hexdigest(), hashlib.sha256(second.read_bytes()).hexdigest())
            with tarfile.open(first, "r:gz") as tf:
                members = tf.getmembers()
                self.assertEqual([m.name for m in members], ["a/data.bin", "a/run.sh", "b/file.txt"])
                for member in members:
                    self.assertEqual(member.mtime, 0)
                    self.assertEqual(member.uid, 0)
                    self.assertEqual(member.gid, 0)
                    self.assertEqual(member.uname, "")
                    self.assertEqual(member.gname, "")
            # Duplicate members and invalid modes fail closed.
            with self.assertRaises(common.CatalogError):
                common.write_tar_gz(root / "dup.tar.gz", [("x", b"a", 0o644), ("x", b"b", 0o644)])
            with self.assertRaises(common.CatalogError):
                common.write_tar_gz(root / "mode.tar.gz", [("x", b"a", 0o600)])

            result = _result(root, "newfon")
            doc1 = builder.build_catalog_doc(
                [copy.deepcopy(result)],
                arch="amd64",
                url_base="https://mirror.example.invalid/catalog",
                signer=None,
                generated_at="2026-12-23T00:00:00Z",
            )
            doc2 = builder.build_catalog_doc(
                [copy.deepcopy(result)],
                arch="amd64",
                url_base="https://mirror.example.invalid/catalog",
                signer=None,
                generated_at="2026-12-23T00:00:00Z",
            )
            self.assertEqual(common.canonical_json(doc1), common.canonical_json(doc2))
            self.assertEqual(doc1["schema_version"], 2)
            common.validate_catalog(doc1)

    def test_write_outputs_preserves_frozen_v1_bytes(self) -> None:
        self.assertEqual(builder.PUBLISH_FROZEN_V1, ("plugin-index.json", "plugin-index.json.sig"))
        self.assertEqual(builder.INDEX_FILENAME, "plugin-index-v2.json")
        with tempfile.TemporaryDirectory(prefix="voicego-e2e-frozen-") as raw:
            root = Path(raw)
            out = root / "out"
            out.mkdir()
            v1 = out / "plugin-index.json"
            v1_sig = out / "plugin-index.json.sig"
            v1.write_bytes(b'{"schema_version":1,"frozen":true}\n')
            v1_sig.write_bytes(b'{"key_id":"k","sig":"s"}\n')
            v1_stat = v1.stat()
            v1_sig_stat = v1_sig.stat()
            result = _result(root)
            index = b'{"schema_version":2,"plugins":{}}\n'
            builder.write_outputs(
                out_dir=out,
                results=[result],
                index_bytes=index,
                index_sig=None,
                force=False,
            )
            # Rebuild with --force must leave frozen v1 byte-identical.
            builder.write_outputs(
                out_dir=out,
                results=[result],
                index_bytes=index,
                index_sig=None,
                force=True,
            )
            self.assertEqual(v1.read_bytes(), b'{"schema_version":1,"frozen":true}\n')
            self.assertEqual(v1_sig.read_bytes(), b'{"key_id":"k","sig":"s"}\n')
            self.assertEqual((v1.stat().st_ino, v1.stat().st_mtime_ns), (v1_stat.st_ino, v1_stat.st_mtime_ns))
            self.assertEqual((v1_sig.stat().st_ino, v1_sig.stat().st_mtime_ns), (v1_sig_stat.st_ino, v1_sig_stat.st_mtime_ns))
            self.assertEqual((out / "plugin-index-v2.json").read_bytes(), index)
            self.assertTrue((out / "espeak-1.0.2-linux-amd64.tar.gz").is_file())
            self.assertTrue((out / "espeak-1.0.2-linux-amd64.tar.gz.sha256").is_file())


if __name__ == "__main__":
    unittest.main()
