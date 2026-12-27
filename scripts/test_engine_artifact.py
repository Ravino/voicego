#!/usr/bin/env python3
"""Offline tests for external-engine artifact audit, resolution and pinning."""
from __future__ import annotations

import hashlib
import io
import json
import shutil
import struct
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

import engine_staticlib_audit as esa  # noqa: E402
import pin_engine_release as pin  # noqa: E402
import plugin_build_revisions as pbr  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

HAVE_TOOLS = all(shutil.which(t) for t in ("gcc", "ar", "readelf"))
COMMIT_A = "a" * 40
COMMIT_B = "b" * 40
HEADER = b"""#ifndef GRANIT_TTS_H
#define GRANIT_TTS_H
#define GRANIT_TTS_ABI_VERSION 1u
#endif
"""


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def run(cmd: list[str], cwd: Path | None = None) -> None:
    subprocess.run(
        cmd, cwd=cwd, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE
    )


def write_ar(path: Path, members: list[tuple[str, bytes]]) -> None:
    """Write a minimal GNU ar archive (short names only)."""
    out = bytearray(b"!<arch>\n")
    for name, data in members:
        header = (
            f"{name + '/':<16}"
            f"{'0':<12}"
            f"{'0':<6}"
            f"{'0':<6}"
            f"{'100644':<8}"
            f"{len(data):<10}"
            "`\n"
        ).encode("ascii")
        assert len(header) == 60
        out.extend(header)
        out.extend(data)
        if len(data) % 2:
            out.extend(b"\n")
    path.write_bytes(bytes(out))


def write_tar_gz(path: Path, files: dict[str, bytes]) -> None:
    with tarfile.open(path, "w:gz") as tf:
        for name in sorted(files):
            data = files[name]
            info = tarfile.TarInfo(name)
            info.size = len(data)
            info.mode = 0o644
            info.mtime = 0
            tf.addfile(info, io.BytesIO(data))


def compile_object(root: Path, name: str = "granit.o", extra: str = "") -> bytes:
    src = root / (name + ".c")
    obj = root / name
    src.write_text(
        "const char *granit_marker = \"granit\";\n"
        + extra
        + "int granit_probe(void) { return 7; }\n",
        encoding="utf-8",
    )
    run(["gcc", "-c", "-fno-stack-protector", "-o", str(obj), str(src)])
    return obj.read_bytes()


@unittest.skipUnless(HAVE_TOOLS, "requires gcc, ar, readelf")
class EngineStaticlibAuditTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.TemporaryDirectory(prefix="engine-audit-test-")
        cls.root = Path(cls.tmp.name)
        cls.obj = compile_object(cls.root)
        cls.glibc_obj = compile_object(
            cls.root, "glibc.o", 'const char *granit_libc_marker = "GLIBC_2.40";\n'
        )

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp.cleanup()

    def make_dir(
        self,
        name: str,
        *,
        obj: bytes | None = None,
        header: bytes = HEADER,
        staticlib_rel: str = "libgranit_tts.a",
    ) -> Path:
        d = self.root / name
        if d.exists():
            shutil.rmtree(d)
        (d / "include").mkdir(parents=True)
        (d / "dicts").mkdir()
        (d / "include" / "granit_tts.h").write_bytes(header)
        (d / "dicts" / "ru.tsv").write_text("a\tb\n", encoding="utf-8")
        (d / "LICENSE").write_text("MIT\n", encoding="utf-8")
        target = d / staticlib_rel
        target.parent.mkdir(parents=True, exist_ok=True)
        write_ar(target, [("granit.o", self.obj if obj is None else obj)])
        return d

    def test_positive_and_header_hash(self) -> None:
        d = self.make_dir("positive")
        report = esa.audit_engine_dir(
            d,
            "amd64",
            header_sha256=sha(HEADER),
            abi_major=1,
            abi_minor=0,
            max_glibc="2.31",
        )
        self.assertTrue(report["ok"], report["violations"])
        self.assertEqual(report["header"]["abi_major"], 1)
        self.assertEqual(report["staticlib"]["object_count"], 1)
        self.assertEqual(report["glibc"]["observed_versions"], [])
        bad_hash = esa.audit_engine_dir(
            d, "amd64", header_sha256="0" * 64, abi_major=1, abi_minor=0
        )
        self.assertFalse(bad_hash["ok"])
        self.assertTrue(
            any("header sha256" in item for item in bad_hash["violations"])
        )
        bad_abi = esa.audit_engine_dir(d, "amd64", abi_major=2, abi_minor=0)
        self.assertFalse(bad_abi["ok"])
        self.assertTrue(any("ABI major" in item for item in bad_abi["violations"]))
        rc = esa.main(["--engine-dir", str(d), "--arch", "amd64", "--abi-major", "1"])
        self.assertEqual(rc, 0)
        rc = esa.main(["--engine-dir", str(d), "--arch", "amd64", "--abi-major", "2"])
        self.assertEqual(rc, 1)

    def test_rejects_shared_libs_symlinks_and_wrong_arch(self) -> None:
        d = self.make_dir("so")
        (d / "libgranit_tts.so").write_bytes(b"not allowed\n")
        report = esa.audit_engine_dir(d, "amd64")
        self.assertFalse(report["ok"])
        self.assertTrue(any("shared library" in v for v in report["violations"]))

        d = self.make_dir("symlink")
        (d / "include" / "granit_tts.h").unlink()
        (d / "include" / "granit_tts.h").symlink_to("/etc/hostname")
        report = esa.audit_engine_dir(d, "amd64")
        self.assertFalse(report["ok"])

        d = self.make_dir("libdir", staticlib_rel="lib/libgranit_tts.a")
        report = esa.audit_engine_dir(d, "amd64")
        self.assertTrue(report["ok"], report["violations"])
        self.assertEqual(report["staticlib"]["path"], "lib/libgranit_tts.a")

        d = self.make_dir("ambiguous")
        (d / "lib").mkdir()
        (d / "lib" / "libgranit_tts.a").write_bytes((d / "libgranit_tts.a").read_bytes())
        report = esa.audit_engine_dir(d, "amd64")
        self.assertFalse(report["ok"])
        self.assertTrue(any("ambiguous" in v for v in report["violations"]))

        arm_obj = bytearray(self.obj)
        struct.pack_into("<H", arm_obj, 18, 183)
        d = self.make_dir("wrong-arch", obj=bytes(arm_obj))
        report = esa.audit_engine_dir(d, "amd64")
        self.assertFalse(report["ok"])
        self.assertTrue(any("does not match amd64" in v for v in report["violations"]))

        d = self.make_dir("bad-member")
        write_ar(d / "libgranit_tts.a", [("notes.txt", b"hello\n")])
        report = esa.audit_engine_dir(d, "amd64")
        self.assertFalse(report["ok"])

    def test_glibc_floor_scan(self) -> None:
        d = self.make_dir("glibc", obj=self.glibc_obj)
        report = esa.audit_engine_dir(d, "amd64", max_glibc="2.31")
        self.assertFalse(report["ok"])
        self.assertTrue(any("GLIBC_2.40" in v for v in report["violations"]))
        report = esa.audit_engine_dir(d, "amd64", max_glibc="2.40")
        self.assertTrue(report["ok"], report["violations"])


@unittest.skipUnless(HAVE_TOOLS, "requires gcc, ar, readelf")
class EngineResolverAndPinTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.TemporaryDirectory(prefix="engine-resolver-test-")
        cls.root = Path(cls.tmp.name)
        cls.obj = compile_object(cls.root)
        cls.release = cls.root / "release"
        cls.release.mkdir()
        cls.lock = cls.make_lock()
        cls.artifacts: dict[str, dict[str, object]] = {}
        for arch in ("amd64", "arm64"):
            archive = cls.release / f"granit-tts-0.1.0-linux-{arch}.tar.gz"
            files = {
                "include/granit_tts.h": HEADER,
                "libgranit_tts.a": cls.make_ar(),
                "dicts/ru.tsv": b"a\tb\n",
                "LICENSE": b"MIT OR Apache-2.0\n",
                "LICENSE-MIT": b"MIT\n",
                "libgranit_tts.so": b"shared ignored\n",
                "granit-tts": b"#!/bin/sh\nexit 0\n",
                "docs/README.md": b"docs\n",
            }
            write_tar_gz(archive, files)
            digest = hashlib.sha256(archive.read_bytes()).hexdigest()
            size = archive.stat().st_size
            manifest = {
                "name": "granit-tts",
                "version": "0.1.0",
                "tag": "v0.1.0",
                "platform": f"linux-{arch}",
                "archive": archive.name,
                "archive_sha256": digest,
                "files": {
                    name: sha(data)
                    for name, data in files.items()
                    if name in ("include/granit_tts.h", "libgranit_tts.a")
                },
            }
            (cls.release / f"granit-tts-0.1.0-linux-{arch}.manifest.json").write_text(
                json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
            )
            (cls.release / f"{archive.name}.sha256").write_text(
                f"{digest}  {archive.name}\n", encoding="utf-8"
            )
            cls.artifacts[arch] = {
                "archive": archive.name,
                "sha256": digest,
                "size": size,
                "path": archive,
            }

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp.cleanup()

    @classmethod
    def make_ar(cls) -> bytes:
        path = cls.root / "libgranit_tts.a"
        write_ar(path, [("granit.o", cls.obj)])
        return path.read_bytes()

    @classmethod
    def make_lock(cls) -> dict[str, object]:
        arts = []
        for arch in ("amd64", "arm64"):
            arts.append(
                {
                    "id": f"granit-engine-{arch}",
                    "arch": arch,
                    "archive": f"granit-tts-0.1.0-linux-{arch}.tar.gz",
                    "url": f"https://github.com/Ravino/voicego-engine-granit/releases/download/v0.1.0/granit-tts-0.1.0-linux-{arch}.tar.gz",
                    "sha256": "0" * 64,
                    "size": 1,
                }
            )
        return {
            "schema_version": 1,
            "entries": [
                {
                    "id": "granit-engine",
                    "kind": "engine",
                    "repo": "Ravino/voicego-engine-granit",
                    "ref": "v0.1.0",
                    "commit": COMMIT_A,
                    "watched": "releases",
                    "track_latest": True,
                    "asset_watch": "all",
                    "source_url": "https://github.com/Ravino/voicego-engine-granit/releases/tag/v0.1.0",
                    "license": "MIT OR Apache-2.0",
                    "build_recipe_id": "granit-engine-release-v1",
                    "artifact_source": "upstream",
                    "notes": "test",
                    "engine": {
                        "name": "granit",
                        "version": "0.1.0",
                        "c_abi": {"major": 1, "minor": 0},
                        "header_sha256": sha(HEADER),
                        "supported_arches": ["amd64", "arm64"],
                        "min_glibc": "2.31",
                    },
                    "expected_artifacts": arts,
                }
            ],
        }

    def patched_lock(self, arch: str = "amd64") -> dict[str, object]:
        lock = json.loads(json.dumps(self.lock))
        art = next(
            a for a in lock["entries"][0]["expected_artifacts"] if a["arch"] == arch
        )
        art["sha256"] = self.artifacts[arch]["sha256"]
        art["size"] = self.artifacts[arch]["size"]
        return lock

    def test_resolver_stages_only_contract_files(self) -> None:
        lock = self.patched_lock()
        self.assertEqual(pu.validate_lock(lock), [])
        cache = self.root / "cache"
        cache.mkdir(exist_ok=True)
        data = Path(self.artifacts["amd64"]["path"]).read_bytes()
        (cache / self.artifacts["amd64"]["sha256"]).write_bytes(data)
        out = self.root / "resolved-amd64"
        meta = resolver.resolve_engine_entry(
            lock=lock,
            engine="granit",
            arch="amd64",
            out_dir=out,
            cache_dir=cache,
            no_network=True,
        )
        self.assertEqual(meta["kind"], "engine")
        self.assertEqual(meta["engine"], "granit")
        self.assertEqual(meta["entry_commit"], COMMIT_A)
        self.assertEqual(
            meta["files"],
            [
                "LICENSE",
                "LICENSE-MIT",
                "dicts/ru.tsv",
                "include/granit_tts.h",
                "libgranit_tts.a",
            ],
        )
        self.assertTrue((out / "libgranit_tts.a").is_file())
        self.assertEqual((out / "include" / "granit_tts.h").read_bytes(), HEADER)
        self.assertFalse((out / "libgranit_tts.so").exists())
        self.assertFalse((out / "granit-tts").exists())
        self.assertTrue(meta["staticlib_audit"]["ok"])

        # Wrong arch artifact fails the audit before replacing the output.
        lock = self.patched_lock("arm64")
        cache_arm = self.root / "cache-arm"
        cache_arm.mkdir(exist_ok=True)
        (cache_arm / self.artifacts["arm64"]["sha256"]).write_bytes(
            Path(self.artifacts["arm64"]["path"]).read_bytes()
        )
        with self.assertRaisesRegex(resolver.ResolveError, "machine"):
            resolver.resolve_engine_entry(
                lock=lock,
                engine="granit",
                arch="arm64",
                out_dir=self.root / "resolved-bad",
                cache_dir=cache_arm,
                no_network=True,
            )

    def test_resolver_rejects_links_in_engine_archive(self) -> None:
        lock = self.patched_lock("amd64")
        archive = self.root / "link.tar.gz"
        with tarfile.open(archive, "w:gz") as tf:
            for name, data in (
                ("include/granit_tts.h", HEADER),
                ("libgranit_tts.a", self.make_ar()),
            ):
                info = tarfile.TarInfo(name)
                info.size = len(data)
                tf.addfile(info, io.BytesIO(data))
            link = tarfile.TarInfo("include/escape")
            link.type = tarfile.SYMTYPE
            link.linkname = "/etc/passwd"
            tf.addfile(link)
        digest = hashlib.sha256(archive.read_bytes()).hexdigest()
        art = lock["entries"][0]["expected_artifacts"][0]
        art["sha256"] = digest
        art["size"] = archive.stat().st_size
        cache = self.root / "cache-link"
        cache.mkdir(exist_ok=True)
        (cache / digest).write_bytes(archive.read_bytes())
        with self.assertRaisesRegex(resolver.ResolveError, "links are not allowed"):
            resolver.resolve_engine_entry(
                lock=lock,
                engine="granit",
                arch="amd64",
                out_dir=self.root / "resolved-link",
                cache_dir=cache,
                no_network=True,
            )

    def test_pin_offline_updates_lock_and_revisions(self) -> None:
        lock_path = self.root / "upstreams.lock.json"
        revisions_path = self.root / "build-revisions.json"
        summary_path = self.root / "summary.json"
        lock_path.write_text(
            json.dumps(self.lock, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        revisions_path.write_text(
            json.dumps({"schema_version": 1, "revisions": {}}, indent=2, sort_keys=True)
            + "\n",
            encoding="utf-8",
        )
        rc = pin.main(
            [
                "--engine",
                "granit",
                "--ref",
                "v0.1.0",
                "--commit",
                COMMIT_A,
                "--from-dir",
                str(self.release),
                "--lock",
                str(lock_path),
                "--revisions",
                str(revisions_path),
                "--summary-out",
                str(summary_path),
                "--write-lock",
            ]
        )
        self.assertEqual(rc, 0)
        updated = json.loads(lock_path.read_text(encoding="utf-8"))
        entry = updated["entries"][0]
        self.assertEqual(
            [a["sha256"] for a in entry["expected_artifacts"]],
            [
                self.artifacts["amd64"]["sha256"],
                self.artifacts["arm64"]["sha256"],
            ],
        )
        self.assertEqual(entry["engine"]["header_sha256"], sha(HEADER))
        self.assertEqual(entry["engine"]["c_abi"], {"major": 1, "minor": 0})
        summary = json.loads(summary_path.read_text(encoding="utf-8"))
        self.assertTrue(summary["lock_changed"])
        self.assertTrue(summary["revisions_changed"])
        revisions = json.loads(revisions_path.read_text(encoding="utf-8"))
        expected_version = pbr.detect_plugin_version("granit", REPO_ROOT)
        self.assertEqual(
            revisions["revisions"]["granit"], {expected_version: COMMIT_A}
        )

        # A different commit for the same plugin version is rejected.
        rc = pin.main(
            [
                "--engine",
                "granit",
                "--ref",
                "v0.1.0",
                "--commit",
                COMMIT_B,
                "--from-dir",
                str(self.release),
                "--lock",
                str(lock_path),
                "--revisions",
                str(revisions_path),
                "--summary-out",
                str(summary_path),
                "--write-lock",
            ]
        )
        self.assertEqual(rc, 2)

    def test_pin_rejects_manifest_and_sidecar_tampering(self) -> None:
        for label, mutate in (
            (
                "manifest archive hash",
                lambda d: self._mutate_manifest(
                    d, lambda doc: doc.__setitem__("archive_sha256", "0" * 64)
                ),
            ),
            (
                "manifest file hash",
                lambda d: self._mutate_manifest(
                    d,
                    lambda doc: doc["files"].__setitem__(
                        "include/granit_tts.h", "0" * 64
                    ),
                ),
            ),
            ("sha sidecar", lambda d: self._mutate_sidecar(d)),
        ):
            with self.subTest(label=label):
                work = self.root / ("tamper-" + label.replace(" ", "-"))
                if work.exists():
                    shutil.rmtree(work)
                shutil.copytree(self.release, work)
                mutate(work)
                lock_path = self.root / f"lock-{label.replace(' ', '-')}.json"
                lock_path.write_text(
                    json.dumps(self.lock, indent=2, sort_keys=True) + "\n",
                    encoding="utf-8",
                )
                rc = pin.main(
                    [
                        "--engine",
                        "granit",
                        "--ref",
                        "v0.1.0",
                        "--commit",
                        COMMIT_A,
                        "--from-dir",
                        str(work),
                        "--lock",
                        str(lock_path),
                        "--revisions",
                        str(self.root / "missing-revisions.json"),
                        "--summary-out",
                        str(self.root / "bad-summary.json"),
                    ]
                )
                self.assertNotEqual(rc, 0, label)

    @staticmethod
    def _mutate_manifest(directory: Path, mutate) -> None:
        path = directory / "granit-tts-0.1.0-linux-amd64.manifest.json"
        doc = json.loads(path.read_text(encoding="utf-8"))
        mutate(doc)
        path.write_text(json.dumps(doc) + "\n", encoding="utf-8")

    @staticmethod
    def _mutate_sidecar(directory: Path) -> None:
        path = directory / "granit-tts-0.1.0-linux-amd64.tar.gz.sha256"
        path.write_text("0" * 64 + "  granit-tts-0.1.0-linux-amd64.tar.gz\n", encoding="utf-8")


if __name__ == "__main__":
    unittest.main(verbosity=2)
