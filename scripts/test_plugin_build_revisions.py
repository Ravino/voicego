#!/usr/bin/env python3
"""Tests for per-engine pinned build revisions used by catalog publishing."""
from __future__ import annotations

import contextlib
import hashlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import build_plugin_catalog as builder  # noqa: E402
import plugin_build_revisions as revisions  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402

PIN_FILE = REPO_ROOT / "plugins" / "build-revisions.json"
EXPECTED_PINS = {
    "espeak": {
        "1.0.1": "69ac1312e7c4439f3ad8ca4412f615c2e62ed05d",
        "1.0.2": "9670de2e591df8c5f7200ceb4e1134cc7979fa72",
        "1.0.3": "7c62bb4885d45ed9efb0161732760cfa56598f2e",
        "1.0.4": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
        "1.1.0": "9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15",
    },
    "piper": {
        "1.1.0": "69ac1312e7c4439f3ad8ca4412f615c2e62ed05d",
        "1.1.1": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
        "1.2.0": "ada7419e8e946ffcb1ff3a29344009f52017d861",
    },
    "piper-streaming": {
        "1.0.0": "d79a511d0639f14db1be335f91120f1d7111b5df",
        "1.0.1": "2a638ec3d159cfb2f395a4e34fe8de981765cf13",
        "1.0.2": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
        "1.1.0": "8adf86c5dd7f75d0a996bac4d2c03aa025953a11",
    },
    "rhvoice": {
        "1.0.2": "69ac1312e7c4439f3ad8ca4412f615c2e62ed05d",
        "1.0.3": "7c62bb4885d45ed9efb0161732760cfa56598f2e",
        "1.0.4": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
        "1.1.0": "b216c73628e90ec2245b00ac7f595a9918db9796",
    },
    "newfon": {
        "0.5.0": "571f5c578cf86a5f8d97cfd328d7399008f0400c",
        "0.5.1": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
        "0.6.0": "bdc5a3540bcd99b09a39d8b45ffab6f4781098f0",
    },
    "espeak-ng": {
        "1.0.0": "571f5c578cf86a5f8d97cfd328d7399008f0400c",
        "1.0.1": "7c62bb4885d45ed9efb0161732760cfa56598f2e",
        "1.0.2": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
    },
    "granit": {
        "1.0.0": "8a58f03158e6bef11410dc337468bc3546e8bc45",
        "1.0.1": "8a58f03158e6bef11410dc337468bc3546e8bc45",
    },
    "lumen": {
        "1.0.0": "1a25075c072923e67cfb15671b0f56e1f89e1507",
        "1.0.1": "acf5e0286b493ccd9d4a7f78bab65c4af91370b1",
    },
    "vesper": {
        "1.0.0": "214d62f3f89d282870d2b0a47152195beff0c672",
        "1.0.1": "6f4d798704215e6eb501ca933f6848b23c584647",
    },
    "zarya": {
        "1.0.0": "d3f5d554479ba863c014c435f27e5bdcbc7d9e3f",
    },
    "kadet": {
        "1.0.0": "55e7371f14bcf08a9aecda8d30b6ed5b20e76b94",
    },
    "largo": {
        "1.0.0": "285745170c286ed3b9139e0d6b5a76e2552a0161",
    },
    "tremola": {
        "1.0.0": "5bceb30539044cf7b5bfee21b4b1c622ce6e141e",
        "1.0.1": "614dc8ce067681a137e0d61a4bfb0fbddc1ef85e",
    },
}
EXPECTED_RESOLVED = {
    "espeak": "9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15",
    "piper": "ada7419e8e946ffcb1ff3a29344009f52017d861",
    "piper-streaming": "8adf86c5dd7f75d0a996bac4d2c03aa025953a11",
    "rhvoice": "b216c73628e90ec2245b00ac7f595a9918db9796",
    "newfon": "bdc5a3540bcd99b09a39d8b45ffab6f4781098f0",
    "espeak-ng": "a9d2d8ad8e9423da1cd6e7657b5d2495b1b6d701",
    "granit": "8a58f03158e6bef11410dc337468bc3546e8bc45",
    "lumen": "acf5e0286b493ccd9d4a7f78bab65c4af91370b1",
    "vesper": "6f4d798704215e6eb501ca933f6848b23c584647",
    "zarya": "d3f5d554479ba863c014c435f27e5bdcbc7d9e3f",
    "kadet": "55e7371f14bcf08a9aecda8d30b6ed5b20e76b94",
    "largo": "285745170c286ed3b9139e0d6b5a76e2552a0161",
    "tremola": "614dc8ce067681a137e0d61a4bfb0fbddc1ef85e",
}
EXTERNAL_PIN_ENGINES = {"espeak", "rhvoice", "piper", "piper-streaming", "granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola", "newfon"}
PIN_OLD = EXPECTED_PINS["espeak"]["1.0.1"]
PIN_NEW = EXPECTED_PINS["newfon"]["0.5.0"]


def canonical_json(obj: object) -> str:
    return json.dumps(obj, indent=2, sort_keys=True) + "\n"


def write_pins(path: Path, obj: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(canonical_json(obj), encoding="utf-8")


def host_requirements(arch: str = "amd64") -> dict[str, object]:
    return {
        "os": "linux",
        "arch": arch,
        "libc": {"type": "glibc", "min_version": "2.31"},
        "glibcxx_max": "3.4.30",
        "kernel_min": "5.10",
        "bundled_libs": ["libstdc++.so.6"],
    }


def write_engine_source(root: Path, engine: str, content: str) -> None:
    path = root / revisions.ENGINE_VERSION_SOURCES[engine][0]
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")


def make_espeak_bundle(
    root: Path,
    *,
    revision: str,
    version: str = "1.0.1",
    arch: str = "amd64",
    name_dir: Path | None = None,
) -> Path:
    directory = root if name_dir is None else name_dir
    directory.mkdir(parents=True, exist_ok=True)
    (directory / "espeak.host-requirements.json").write_text(
        json.dumps(host_requirements(arch)), encoding="utf-8"
    )
    files: dict[str, tuple[bytes, int]] = {
        "voicego-engine-espeak": (b"#!/bin/sh\nexit 0\n", 0o755),
        "espeak.example.toml": (b"# classic template\n", 0o644),
        "espeak-LICENSE.txt": (b"GPLv3 text\n", 0o644),
        "lib/libespeak.so.1": (b"fake libespeak\n", 0o644),
    }
    file_entries = {
        name: {
            "sha256": common.sha256_bytes(data),
            "size": len(data),
            "mode": f"{mode:04o}",
        }
        for name, (data, mode) in files.items()
    }
    manifest = metadata.manifest_metadata("espeak", version, revision, file_entries)
    common.validate_manifest(manifest)
    entries = [(name, data, mode) for name, (data, mode) in files.items()]
    entries.append((builder.MANIFEST_NAME, common.canonical_json(manifest), 0o644))
    archive = directory / f"espeak-{version}-linux-{arch}.tar.gz"
    common.write_tar_gz(archive, entries)
    return archive


class PinsFileTest(unittest.TestCase):
    def test_tracked_pins_file_is_canonical_and_exact(self) -> None:
        raw = PIN_FILE.read_text(encoding="utf-8")
        self.assertEqual(raw, canonical_json(json.loads(raw)))
        self.assertEqual(revisions.load_pins(PIN_FILE), EXPECTED_PINS)
        self.assertEqual(EXPECTED_PINS, {
            engine: revisions.load_pins(PIN_FILE)[engine]
            for engine in EXPECTED_PINS
        })

    def _git(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            ["git", *args],
            cwd=REPO_ROOT,
            text=True,
            capture_output=True,
            check=False,
        )

    def test_tracked_pins_are_ancestors_of_head(self) -> None:
        try:
            git_dir = self._git("rev-parse", "--git-dir")
        except OSError as exc:
            self.skipTest(f"git unavailable: {exc}")
        if git_dir.returncode != 0:
            self.skipTest("not a git checkout")
        shallow = self._git("rev-parse", "--is-shallow-repository")
        if shallow.returncode != 0:
            self.skipTest(f"git rev-parse failed: {shallow.stderr.strip()}")
        if shallow.stdout.strip() == "true":
            self.skipTest(
                "shallow clone: cannot verify pin reachability "
                "(checkout with fetch-depth: 0)"
            )
        pins = revisions.load_pins(PIN_FILE)
        unique_pins = sorted(
            {
                sha
                for engine, versions in pins.items()
                if engine not in EXTERNAL_PIN_ENGINES
                for sha in versions.values()
            }
        )
        self.assertTrue(unique_pins)
        for sha in unique_pins:
            with self.subTest(pin=sha):
                proc = self._git("merge-base", "--is-ancestor", sha, "HEAD")
                self.assertEqual(
                    proc.returncode,
                    0,
                    f"pinned revision {sha} is not an ancestor of HEAD: "
                    f"{proc.stderr.strip()}",
                )

    def test_granit_pin_matches_engine_lock(self) -> None:
        pins = revisions.load_pins(PIN_FILE)
        lock = json.loads(
            (REPO_ROOT / "plugins" / "upstreams.lock.json").read_text(encoding="utf-8")
        )
        revisions.check_engine_lock(lock, "espeak", pins["espeak"]["1.1.0"])
        revisions.check_engine_lock(lock, "rhvoice", pins["rhvoice"]["1.1.0"])
        revisions.check_engine_lock(lock, "piper", pins["piper"]["1.2.0"])
        revisions.check_engine_lock(lock, "granit", pins["granit"]["1.0.0"])
        with self.assertRaisesRegex(revisions.BuildRevisionError, "does not match"):
            revisions.check_engine_lock(lock, "granit", PIN_NEW)
        revisions.check_engine_lock(lock, "zarya", pins["zarya"]["1.0.0"])
        revisions.check_engine_lock(lock, "kadet", pins["kadet"]["1.0.0"])
        revisions.check_engine_lock(lock, "newfon", pins["newfon"]["0.6.0"])
        revisions.check_engine_lock(lock, "largo", pins["largo"]["1.0.0"])
        revisions.check_engine_lock(lock, "tremola", pins["tremola"]["1.0.1"])

    def test_detects_all_five_engines_and_resolves_expected_pins(self) -> None:
        pins = revisions.load_pins(PIN_FILE)
        for engine, expected in EXPECTED_RESOLVED.items():
            version = revisions.detect_plugin_version(engine, REPO_ROOT)
            self.assertEqual(
                revisions.resolve_revision(pins, engine, version), expected
            )
            self.assertEqual(
                revisions.resolve_engine_revision(engine, REPO_ROOT), expected
            )

    def test_parses_engine_specific_version_declarations(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-revisions-detect-") as raw:
            root = Path(raw)
            write_engine_source(
                root, "espeak", 'const pluginVersion = "1.1.0"\n'
            )
            write_engine_source(
                root, "piper", 'const pluginVersion = "1.2.0"\n'
            )
            write_engine_source(
                root, "piper-streaming", 'const pluginVersion = "1.1.0"\n'
            )
            write_engine_source(
                root, "rhvoice", 'const pluginVersion = "1.1.0"\n'
            )
            write_engine_source(
                root, "espeak-ng", 'const pluginVersion = "1.0.2"\n'
            )
            write_engine_source(
                root,
                "newfon",
                'const pluginVersion = "0.6.0"\n',
            )
            write_engine_source(
                root,
                "granit",
                'const (\n\tengineName = "granit"\n\tpluginVersion = "1.0.1"\n)\n',
            )
            write_engine_source(
                root,
                "lumen",
                'const (\n\tengineName = "lumen"\n\tpluginVersion = "1.0.1"\n)\n',
            )
            write_engine_source(
                root,
                "vesper",
                'const (\n\tengineName = "vesper"\n\tpluginVersion = "1.0.1"\n)\n',
            )
            write_engine_source(
                root,
                "zarya",
                'const (\n\tengineName = "zarya"\n\tpluginVersion = "1.0.0"\n)\n',
            )
            write_engine_source(
                root,
                "kadet",
                'const (\n\tengineName = "kadet"\n\tpluginVersion = "1.0.0"\n)\n',
            )
            write_engine_source(
                root,
                "largo",
                'const (\n\tengineName = "largo"\n\tpluginVersion = "1.0.0"\n)\n',
            )
            write_engine_source(
                root,
                "tremola",
                'const (\n\tengineName = "tremola"\n\tpluginVersion = "1.0.1"\n)\n',
            )
            for engine, expected in EXPECTED_RESOLVED.items():
                version = revisions.detect_plugin_version(engine, root)
                self.assertEqual(revisions.resolve_revision(
                    EXPECTED_PINS, engine, version
                ), expected)

    def test_validation_rejects_malformed_pins(self) -> None:
        cases = {
            "not object": [],
            "missing schema_version": {"revisions": {"espeak": {"1.0.1": PIN_OLD}}},
            "missing revisions": {"schema_version": 1},
            "extra top key": {
                "schema_version": 1,
                "revisions": {"espeak": {"1.0.1": PIN_OLD}},
                "extra": True,
            },
            "bool schema": {
                "schema_version": True,
                "revisions": {"espeak": {"1.0.1": PIN_OLD}},
            },
            "string schema": {
                "schema_version": "1",
                "revisions": {"espeak": {"1.0.1": PIN_OLD}},
            },
            "unsupported schema": {
                "schema_version": 2,
                "revisions": {"espeak": {"1.0.1": PIN_OLD}},
            },
            "revisions list": {"schema_version": 1, "revisions": []},
            "engine not object": {
                "schema_version": 1,
                "revisions": {"espeak": []},
            },
            "engine empty": {"schema_version": 1, "revisions": {"espeak": {}}},
            "unknown engine": {
                "schema_version": 1,
                "revisions": {"unknown": {"1.0.0": PIN_OLD}},
            },
            "bad engine key": {
                "schema_version": 1,
                "revisions": {"Espeak": {"1.0.0": PIN_OLD}},
            },
            "bad version": {
                "schema_version": 1,
                "revisions": {"espeak": {"1.0": PIN_OLD}},
            },
            "leading zero version": {
                "schema_version": 1,
                "revisions": {"espeak": {"01.0.0": PIN_OLD}},
            },
            "uppercase sha": {
                "schema_version": 1,
                "revisions": {"espeak": {"1.0.1": PIN_OLD.upper()}},
            },
            "short sha": {
                "schema_version": 1,
                "revisions": {"espeak": {"1.0.1": "abc123"}},
            },
            "non-string sha": {
                "schema_version": 1,
                "revisions": {"espeak": {"1.0.1": 123}},
            },
        }
        for label, doc in cases.items():
            with self.subTest(label=label):
                with self.assertRaises(revisions.BuildRevisionError):
                    revisions.validate_pins_document(doc, label)

    def test_load_pins_rejects_duplicate_keys_and_bad_json(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-revisions-file-") as raw:
            root = Path(raw)
            duplicate = root / "duplicate.json"
            duplicate.write_text(
                '{"schema_version": 1, "revisions": {"espeak": {"1.0.1": "'
                + PIN_OLD
                + '", "1.0.1": "'
                + PIN_NEW
                + '"}}}\n',
                encoding="utf-8",
            )
            with self.assertRaisesRegex(revisions.BuildRevisionError, "duplicate JSON key"):
                revisions.load_pins(duplicate)
            invalid = root / "invalid.json"
            invalid.write_text("{not json", encoding="utf-8")
            with self.assertRaisesRegex(revisions.BuildRevisionError, "invalid JSON"):
                revisions.load_pins(invalid)
            with self.assertRaisesRegex(revisions.BuildRevisionError, "not found"):
                revisions.load_pins(root / "missing.json")

    def test_resolution_fails_closed(self) -> None:
        with self.assertRaisesRegex(revisions.BuildRevisionError, "unknown engine"):
            revisions.resolve_revision(EXPECTED_PINS, "unknown", "1.0.0")
        with self.assertRaisesRegex(revisions.BuildRevisionError, "no build revision pin"):
            revisions.resolve_revision(EXPECTED_PINS, "espeak", "9.9.9")
        with self.assertRaisesRegex(
            revisions.BuildRevisionError, "no build revision pin for engine"
        ):
            revisions.resolve_revision({"espeak": {"1.0.1": PIN_OLD}}, "piper", "1.1.0")
        with self.assertRaisesRegex(revisions.BuildRevisionError, "40 lowercase hex"):
            revisions.resolve_revision(
                {"espeak": {"1.0.1": "not-a-sha"}}, "espeak", "1.0.1"
            )

    def test_version_detection_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-revisions-detect-") as raw:
            root = Path(raw)
            with self.assertRaisesRegex(revisions.BuildRevisionError, "unknown engine"):
                revisions.detect_plugin_version("unknown", root)
            with self.assertRaisesRegex(revisions.BuildRevisionError, "cannot detect"):
                revisions.detect_plugin_version("espeak", root)
            write_engine_source(root, "espeak", "const other = 1\n")
            with self.assertRaisesRegex(revisions.BuildRevisionError, "no version declaration"):
                revisions.detect_plugin_version("espeak", root)
            write_engine_source(root, "espeak", 'const pluginVersion = "1.0"\n')
            with self.assertRaisesRegex(revisions.BuildRevisionError, "strict semver"):
                revisions.detect_plugin_version("espeak", root)


class RevisionCliTest(unittest.TestCase):
    def run_cli(self, *args: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [sys.executable, "-B", str(SCRIPT_DIR / "plugin_build_revisions.py"), *args],
            cwd=REPO_ROOT,
            env={"PATH": os.environ.get("PATH", ""), "PYTHONDONTWRITEBYTECODE": "1"},
            text=True,
            capture_output=True,
            check=False,
        )

    def test_resolve_all_engines(self) -> None:
        for engine, expected in EXPECTED_RESOLVED.items():
            with self.subTest(engine=engine):
                proc = self.run_cli(
                    "resolve", "--engine", engine, "--repo", str(REPO_ROOT)
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertEqual(proc.stdout, expected + "\n")
                self.assertEqual(proc.stderr, "")

    def test_failures_exit_nonzero_with_stderr(self) -> None:
        proc = self.run_cli(
            "resolve", "--engine", "unknown", "--repo", str(REPO_ROOT)
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("unknown engine", proc.stderr)
        self.assertEqual(proc.stdout, "")

        with tempfile.TemporaryDirectory(prefix="voicego-revisions-cli-") as raw:
            root = Path(raw)
            write_engine_source(root, "espeak", 'const pluginVersion = "1.0.1"\n')
            proc = self.run_cli("resolve", "--engine", "espeak", "--repo", str(root))
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("revision pins file not found", proc.stderr)

            pins = root / "pins.json"
            write_pins(pins, {"schema_version": 1, "revisions": {}})
            proc = self.run_cli(
                "resolve", "--engine", "espeak", "--repo", str(root),
                "--file", str(pins),
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("no build revision pin", proc.stderr)

            pins.write_text("{invalid", encoding="utf-8")
            proc = self.run_cli(
                "resolve", "--engine", "espeak", "--repo", str(root),
                "--file", str(pins),
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("invalid JSON", proc.stderr)


class BuilderPinnedRevisionTest(unittest.TestCase):
    def _newfon_fixture(self, root: Path) -> dict[str, Path]:
        bundle = root / "bundle"
        (bundle / "lib").mkdir(parents=True)
        files: dict[str, tuple[bytes, int]] = {
            "voicego-engine-newfon": (b"#!/bin/sh\nexit 0\n", 0o755),
            "newfon.example.toml": (b"# newfon\n", 0o644),
            "newfon-LICENSE.txt": (b"MIT\n", 0o644),
            "lib/librulexdb-newfon.so.2": (b"fake lib\n", 0o644),
        }
        manifest_files: dict[str, object] = {}
        for name, (content, mode) in files.items():
            path = bundle / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(content)
            path.chmod(mode)
            manifest_files[name] = {
                "sha256": hashlib.sha256(content).hexdigest(),
                "size": len(content),
                "mode": f"{mode:04o}",
            }
        (bundle / "manifest.json").write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "engine": "newfon",
                    "plugin_version": "0.5.0",
                    "files": manifest_files,
                }
            ),
            encoding="utf-8",
        )
        sidecar = root / "newfon.host-requirements.json"
        sidecar.write_text(json.dumps(host_requirements("amd64")), encoding="utf-8")
        archive = root / "newfon-rulex-data-0.5.0.tar.gz"
        common.write_tar_gz(archive, [("rulex.db", b"rulex payload\n", 0o644)])
        data = archive.read_bytes()
        data_manifest = root / "newfon-data-manifest.json"
        data_manifest.write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "engine": "newfon",
                    "recipe": builder.DATA_MANIFEST_RECIPES["newfon"],
                    "assets": [
                        {
                            "id": "newfon-rulex-data",
                            "asset_version": "0.5.0",
                            "archive": archive.name,
                            "sha256": hashlib.sha256(data).hexdigest(),
                            "size": len(data),
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )
        return {
            "bundle": bundle,
            "sidecar": sidecar,
            "data_manifest": data_manifest,
        }

    def _run_builder(
        self,
        root: Path,
        fixture: dict[str, Path],
        *,
        out_name: str,
        extra: list[str],
        required: bool = True,
    ) -> int:
        argv = [
            "--repo",
            str(root),
            "--engines",
            "newfon",
            "--bundle",
            f"newfon={fixture['bundle']}",
            "--host-requirements",
            f"newfon={fixture['sidecar']}",
            "--data-manifest",
            f"newfon={fixture['data_manifest']}",
            "--arch",
            "amd64",
            "--allow-unsigned",
            "--out-dir",
            str(root / out_name),
            "--work-dir",
            str(root / (out_name + "-work")),
        ]
        if required:
            argv.append("--require-pinned-revisions")
        argv.extend(extra)
        with contextlib.redirect_stdout(io.StringIO()):
            return builder.main(argv)

    def test_catalog_build_uses_pinned_revision_and_preserves_catalog_provenance(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-builder-pins-") as raw:
            root = Path(raw)
            fixture = self._newfon_fixture(root)
            write_pins(
                root / "plugins" / "build-revisions.json",
                {
                    "schema_version": 1,
                    "revisions": {"newfon": {"0.5.0": PIN_NEW}},
                },
            )
            self.assertEqual(
                self._run_builder(root, fixture, out_name="out", extra=[]), 0
            )
            out = root / "out"
            archive = out / "newfon-0.5.0-linux-amd64.tar.gz"
            data, _ = common.read_archive(archive)
            manifest = json.loads(data["plugin.json"].decode("utf-8"))
            self.assertEqual(manifest["source"]["revision"], PIN_NEW)
            catalog = json.loads(
                (out / builder.INDEX_FILENAME).read_text(encoding="utf-8")
            )
            version = catalog["plugins"]["newfon"]["versions"]["0.5.0"]
            self.assertNotEqual(version["source_revision"], PIN_NEW)
            self.assertEqual(
                version["source_revision"],
                metadata.ENGINE_VERSION_PROVENANCE["newfon"]["source_revision"],
            )

    def test_explicit_revision_remains_legacy_override(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-builder-legacy-") as raw:
            root = Path(raw)
            fixture = self._newfon_fixture(root)
            write_pins(
                root / "plugins" / "build-revisions.json",
                {
                    "schema_version": 1,
                    "revisions": {"newfon": {"0.5.0": PIN_NEW}},
                },
            )
            override = "0123456789abcdef0123456789abcdef01234567"
            self.assertEqual(
                self._run_builder(
                    root,
                    fixture,
                    out_name="out",
                    extra=["--revision", override],
                    required=False,
                ),
                0,
            )
            data, _ = common.read_archive(
                root / "out" / "newfon-0.5.0-linux-amd64.tar.gz"
            )
            manifest = json.loads(data["plugin.json"].decode("utf-8"))
            self.assertEqual(manifest["source"]["revision"], override)

    def test_require_pinned_revisions_fails_on_missing_pin_or_explicit_revision(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-builder-missing-") as raw:
            root = Path(raw)
            fixture = self._newfon_fixture(root)
            write_pins(
                root / "plugins" / "build-revisions.json",
                {"schema_version": 1, "revisions": {}},
            )
            with self.assertRaisesRegex(
                common.CatalogError,
                "no build revision pin for engine 'newfon' \\(plugin version 0.5.0\\)",
            ):
                self._run_builder(root, fixture, out_name="out", extra=[])

            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                with self.assertRaises(SystemExit) as ctx:
                    self._run_builder(
                        root,
                        fixture,
                        out_name="out2",
                        extra=["--revision", PIN_OLD],
                    )
            self.assertEqual(ctx.exception.code, 2)
            self.assertIn(
                "--require-pinned-revisions forbids an explicit --revision",
                stderr.getvalue(),
            )

    def test_require_pinned_revisions_fails_when_pins_file_missing(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-builder-nopins-") as raw:
            root = Path(raw)
            fixture = self._newfon_fixture(root)
            with self.assertRaisesRegex(
                common.CatalogError, "revision pins file not found"
            ):
                self._run_builder(root, fixture, out_name="out", extra=[])

    def test_prebuilt_espeak_bundle_revision_is_verified(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-espeak-rev-") as raw:
            root = Path(raw)
            matching = make_espeak_bundle(root / "matching", revision=PIN_OLD)
            staging = root / "staging"
            staging.mkdir()
            args = SimpleNamespace(espeak_bundle=[], espeak_legacy_dir=None)
            result = builder.import_espeak_engine(
                args,
                arch="amd64",
                revision=None,
                signer=None,
                staging_dir=staging,
                source_archive=matching,
                resolve_revision=lambda engine, version: (
                    PIN_OLD if (engine, version) == ("espeak", "1.0.1") else ""
                ),
            )
            self.assertEqual(result["version"], "1.0.1")
            data, _ = common.read_archive(result["staged_path"])
            manifest = json.loads(data["plugin.json"].decode("utf-8"))
            self.assertEqual(manifest["source"]["revision"], PIN_OLD)

            mismatched = make_espeak_bundle(root / "mismatched", revision=PIN_NEW)
            with self.assertRaisesRegex(
                common.CatalogError,
                "plugin.json source.revision",
            ) as ctx:
                builder.import_espeak_engine(
                    args,
                    arch="amd64",
                    revision=None,
                    signer=None,
                    staging_dir=staging,
                    source_archive=mismatched,
                    resolve_revision=lambda engine, version: PIN_OLD,
                )
            self.assertIn("resolved revision", str(ctx.exception))

    def test_espeak_wrapper_receives_resolved_pin(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-espeak-wrapper-") as raw:
            root = Path(raw)
            legacy = root / "legacy"
            legacy.mkdir()
            (legacy / "manifest.json").write_text(
                json.dumps(
                    {
                        "schema_version": 1,
                        "engine": "espeak",
                        "plugin_version": "1.0.1",
                        "files": {},
                    }
                ),
                encoding="utf-8",
            )
            archive = make_espeak_bundle(root / "wrapper-out", revision=PIN_OLD)
            args = SimpleNamespace(
                espeak_bundle=[],
                espeak_legacy_dir=legacy,
                espeak_wrapper=root / "wrapper.py",
                repo=root,
            )
            calls: list[str] = []

            def fake_wrapper(*_args: object, **kwargs: object) -> Path:
                calls.append(str(kwargs["revision"]))
                return archive

            with mock.patch.object(
                builder, "run_wrapper_espeak", side_effect=fake_wrapper
            ):
                result = builder.import_espeak_engine(
                    args,
                    arch="amd64",
                    revision=None,
                    signer=None,
                    staging_dir=root / "staging",
                    resolve_revision=lambda engine, version: (
                        PIN_OLD if (engine, version) == ("espeak", "1.0.1") else ""
                    ),
                )
            self.assertEqual(calls, [PIN_OLD])
            self.assertEqual(result["version"], "1.0.1")


if __name__ == "__main__":
    unittest.main(verbosity=2)
