#!/usr/bin/env python3
"""Offline tests for ADR-0024 Phase 0 engine contract enablers."""
from __future__ import annotations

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
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import engine_contracts as ec  # noqa: E402
import engine_staticlib_audit as esa  # noqa: E402
import native_bundle_common as native  # noqa: E402
import pin_engine_release as pin  # noqa: E402
import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as resolver  # noqa: E402

HAVE_TOOLS = all(shutil.which(t) for t in ("gcc", "ar", "readelf"))


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def run(cmd: list[str], cwd: Path | None = None) -> None:
    subprocess.run(
        cmd, cwd=cwd, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE
    )


def write_ar(path: Path, members: list[tuple[str, bytes]]) -> None:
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


def compile_object(root: Path, name: str, c_source: str) -> bytes:
    src = root / (name + ".c")
    obj = root / name
    src.write_text(c_source, encoding="utf-8")
    run(["gcc", "-c", "-fno-stack-protector", "-o", str(obj), str(src)])
    return obj.read_bytes()


def compile_shared(
    root: Path,
    name: str,
    c_source: str,
    *,
    soname: str | None = None,
    extra: list[str] | None = None,
) -> Path:
    src = root / (name + ".c")
    src.write_text(c_source, encoding="utf-8")
    out = root / name
    cmd = [
        "gcc",
        "-shared",
        "-fPIC",
        "-nostdlib",
        f"-Wl,-soname,{soname or name}",
        "-o",
        str(out),
        str(src),
    ]
    if extra:
        cmd.extend(extra)
    run(cmd)
    return out


def make_engine_dir(
    root: Path,
    engine: str,
    *,
    header: bytes | None = None,
    staticlib_obj: bytes | None = None,
    runtime_libs: dict[str, Path] | None = None,
) -> Path:
    contract = ec.contract_for(engine)
    d = root / engine
    if d.exists():
        shutil.rmtree(d)
    (d / "include").mkdir(parents=True)
    header_name = contract["header"]
    if header is None:
        prefix = ec.c_prefix_for(engine)
        header = (
            f"#ifndef TEST_H\n#define TEST_H\n"
            f"#define {prefix}_ABI_VERSION 1u\n"
            f"#define {prefix}_ABI_MAJOR 1u\n"
            f"#define {prefix}_ABI_MINOR 0u\n"
            f"#endif\n"
        ).encode("ascii")
    (d / header_name).write_bytes(header)
    (d / "LICENSE").write_text("test license\n", encoding="utf-8")
    (d / "LICENSE-MIT").write_text("MIT\n", encoding="utf-8")
    (d / "LICENSE-APACHE").write_text("Apache\n", encoding="utf-8")
    obj = staticlib_obj
    if obj is None:
        obj = compile_object(
            root, f"{engine}.o", "int probe(void) { return 7; }\n"
        )
    lib_out = contract["staticlib_out"]
    write_ar(d / lib_out, [("probe.o", obj)])
    declared = ec.runtime_libs_for(engine)
    (d / "lib").mkdir()
    sources = dict(runtime_libs or {})
    for name in declared:
        if name in sources and sources[name].exists():
            shutil.copy2(sources[name], d / "lib" / name)
        else:
            # Build a minimal dependency-free shared object with the right SONAME.
            target = root / f"gen-{name}"
            if not target.exists():
                compile_shared(
                    root,
                    f"gen-{name}",
                    "int generated_fn(void) { return 1; }\n",
                    soname=name,
                )
            shutil.copy2(root / f"gen-{name}", d / "lib" / name)
    return d


class ContractTableTest(unittest.TestCase):
    def test_contract_allowlist_and_c_name_mapping(self) -> None:
        engine = ec.contract_for("piper-streaming")
        self.assertEqual(engine["c_name"], "piper_streaming")
        self.assertEqual(engine["header"], "include/piper_streaming_tts.h")
        self.assertEqual(engine["staticlib_out"], "libpiper_streaming_tts.a")
        self.assertEqual(
            engine["staticlib_candidates"],
            ("libpiper_streaming_tts.a", "lib/libpiper_streaming_tts.a"),
        )
        self.assertEqual(ec.c_prefix_for("piper-streaming"), "PIPER_STREAMING_TTS")
        rhvoice = ec.contract_for("rhvoice")
        self.assertEqual(rhvoice["header"], "include/rhvoice_tts.h")
        self.assertEqual(rhvoice["staticlib_out"], "libRHVoice_tts.a")
        self.assertEqual(
            rhvoice["staticlib_candidates"],
            ("libRHVoice_tts.a", "lib/libRHVoice_tts.a"),
        )
        for name in ("rhvoice", "espeak", "piper", "piper-streaming"):
            self.assertIn(name, ec.ENGINE_CONTRACTS)
            contract = ec.ENGINE_CONTRACTS[name]
            self.assertEqual(contract["c_name"], name.replace("-", "_"))
            self.assertEqual(resolver.ENGINE_CONTRACTS[name], contract)
        with self.assertRaises(ec.EngineContractError):
            ec.contract_for("piper_streaming")
        with self.assertRaises(ec.EngineContractError):
            ec.contract_for("nonexistent")

    def test_link_flags_and_runtime_lib_declarations(self) -> None:
        for name in ("granit", "newfon", "lumen", "vesper", "zarya", "kadet", "largo", "tremola"):
            self.assertEqual(ec.runtime_libs_for(name), ())
            self.assertEqual(
                ec.link_flags_for(name),
                ("-lpthread", "-ldl", "-lm", "-static-libgcc"),
            )
        for name in ("rhvoice", "espeak"):
            self.assertEqual(ec.runtime_libs_for(name), ())
            flags = ec.link_flags_for(name)
            self.assertIn("-Wl,--push-state,-Bstatic", flags)
            self.assertIn("-lstdc++", flags)
            self.assertIn("-lgcc", flags)
            self.assertIn("-lgcc_eh", flags)
            self.assertIn("-Wl,--pop-state", flags)
        self.assertEqual(
            ec.runtime_libs_for("piper"),
            (
                "libsherpa-onnx-c-api.so",
                "libsherpa-onnx-cxx-api.so",
                "libonnxruntime.so",
                "libstdc++.so.6",
                "libgcc_s.so.1",
            ),
        )
        self.assertEqual(
            ec.runtime_libs_for("piper-streaming"),
            (
                "libonnxruntime.so",
                "libespeak-ng.so.1",
                "libstdc++.so.6",
                "libgcc_s.so.1",
            ),
        )
        for name in ("piper", "piper-streaming"):
            flags = ec.link_flags_for(name)
            self.assertNotIn("-Wl,--push-state,-Bstatic", flags)
            self.assertIn("-Wl,--no-as-needed", flags)

    def test_contract_cli_and_container_script(self) -> None:
        proc = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPT_DIR / "engine_contracts.py"),
                "--engine",
                "piper-streaming",
                "--field",
                "header",
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout.strip(), "include/piper_streaming_tts.h")
        proc = subprocess.run(
            [
                sys.executable,
                "-B",
                str(SCRIPT_DIR / "engine_contracts.py"),
                "--engine",
                "piper-streaming",
                "--json",
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        doc = json.loads(proc.stdout)
        self.assertEqual(doc["c_name"], "piper_streaming")
        self.assertIn("libonnxruntime.so", doc["runtime_libs"])
        script = (SCRIPT_DIR / "build_native_bundles_container.sh").read_text(
            encoding="utf-8"
        )
        for needle in (
            "engine_contracts.py",
            "contract_field",
            "find_external_engine_dir",
            "build_external_engine_release",
            "runtime_libs",
            "link_flags",
        ):
            self.assertIn(needle, script)
        self.assertNotIn("has_engine_release_entry", script)
        self.assertRegex(
            script,
            r"espeak\|rhvoice\|piper\|piper-streaming\|granit\|lumen",
        )

    def test_build_bundle_templates_use_contract_helpers(self) -> None:
        for engine in (
            "espeak",
            "rhvoice",
            "granit",
            "newfon",
            "lumen",
            "vesper",
            "zarya",
            "kadet",
            "largo",
            "tremola",
        ):
            text = (
                REPO_ROOT / "cmd" / f"voicego-engine-{engine}" / "build_bundle.py"
            ).read_text(encoding="utf-8")
            self.assertIn("native.locate_engine_staticlib", text, engine)
            self.assertIn("native.locate_engine_header", text, engine)
            self.assertIn("native.engine_cgo_ldflags", text, engine)
            self.assertIn("native.stage_runtime_libs", text, engine)


@unittest.skipUnless(HAVE_TOOLS, "requires gcc, ar, readelf")
class RuntimeLibAuditTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.TemporaryDirectory(prefix="engine-contracts-test-")
        cls.root = Path(cls.tmp.name)
        cls.obj = compile_object(
            cls.root, "probe.o", "int probe(void) { return 7; }\n"
        )
        cls.libs: dict[str, Path] = {}
        # libsherpa-onnx-cxx-api.so depends on the declared c-api library.
        cls.libs["libsherpa-onnx-c-api.so"] = compile_shared(
            cls.root,
            "libsherpa-onnx-c-api.so",
            "int sherpa_c(void) { return 1; }\n",
            soname="libsherpa-onnx-c-api.so",
        )
        cls.libs["libsherpa-onnx-cxx-api.so"] = compile_shared(
            cls.root,
            "libsherpa-onnx-cxx-api.so",
            "extern int sherpa_c(void); int sherpa_cxx(void) { return sherpa_c() + 1; }\n",
            soname="libsherpa-onnx-cxx-api.so",
            extra=[
                f"-L{cls.root}",
                "-l:libsherpa-onnx-c-api.so",
            ],
        )
        for name in (
            "libonnxruntime.so",
            "libstdc++.so.6",
            "libgcc_s.so.1",
            "libespeak-ng.so.1",
        ):
            cls.libs[name] = compile_shared(
                cls.root,
                name,
                "int generated_fn(void) { return 2; }\n",
                soname=name,
            )

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp.cleanup()

    def test_piper_streaming_header_prefix_and_staticlib_glibc_floor(self) -> None:
        good = make_engine_dir(
            self.root,
            "piper-streaming",
            runtime_libs=self.libs,
        )
        report = esa.audit_engine_dir(
            good,
            "amd64",
            header_sha256=sha((good / "include/piper_streaming_tts.h").read_bytes()),
            abi_major=1,
            abi_minor=0,
            max_glibc="2.31",
            engine="piper-streaming",
        )
        self.assertTrue(report["ok"], report["violations"])
        self.assertEqual(report["runtime_libs"][0]["name"], "libespeak-ng.so.1")
        self.assertEqual(
            {item["name"] for item in report["runtime_libs"]},
            set(ec.runtime_libs_for("piper-streaming")),
        )
        # Wrong macro prefix (plain single-token C name) is rejected.
        bad_header = b"#define PIPER_STREAMINGTTS_ABI_VERSION 1u\n"
        with self.assertRaises(esa.EngineAuditError):
            esa._parse_header(
                bad_header,
                good / "include/piper_streaming_tts.h",
                "piper-streaming",
            )
        # Staticlib GLIBC literal floor.
        glibc_obj = compile_object(
            self.root,
            "glibc-new.o",
            'const char *marker = "GLIBC_2.40";\nint probe(void) { return 7; }\n',
        )
        d = make_engine_dir(
            self.root,
            "piper-streaming",
            staticlib_obj=glibc_obj,
            runtime_libs=self.libs,
        )
        report = esa.audit_engine_dir(
            d, "amd64", max_glibc="2.31", engine="piper-streaming"
        )
        self.assertFalse(report["ok"])
        self.assertTrue(
            any("staticlib requires GLIBC_2.40" in item for item in report["violations"])
        )

    def test_runtime_lib_audit_rejections(self) -> None:
        good = make_engine_dir(self.root, "piper", runtime_libs=self.libs)
        report = esa.audit_engine_dir(good, "amd64", engine="piper")
        self.assertTrue(report["ok"], report["violations"])

        # Wrong SONAME.
        d = make_engine_dir(self.root, "piper", runtime_libs=self.libs)
        shutil.copy2(self.libs["libsherpa-onnx-c-api.so"], d / "lib" / "libonnxruntime.so")
        report = esa.audit_engine_dir(d, "amd64", engine="piper")
        self.assertFalse(report["ok"])
        self.assertTrue(any("SONAME" in item for item in report["violations"]))

        # Missing declared library.
        d = make_engine_dir(self.root, "piper", runtime_libs=self.libs)
        (d / "lib" / "libgcc_s.so.1").unlink()
        report = esa.audit_engine_dir(d, "amd64", engine="piper")
        self.assertFalse(report["ok"])
        self.assertTrue(any("missing declared runtime library" in item for item in report["violations"]))

        # Undeclared shared library / ELF file.
        d = make_engine_dir(self.root, "piper", runtime_libs=self.libs)
        shutil.copy2(self.libs["libgcc_s.so.1"], d / "lib" / "libextra.so")
        report = esa.audit_engine_dir(d, "amd64", engine="piper")
        self.assertFalse(report["ok"])
        self.assertTrue(any("shared library must not be present" in item for item in report["violations"]))

        # Undeclared DT_NEEDED inside a declared runtime library.
        extra_lib = compile_shared(
            self.root, "libextra.so", "int extra(void) { return 1; }\n", soname="libextra.so"
        )
        undeclared = compile_shared(
            self.root,
            "libonnxruntime.so",
            "extern int extra(void); int ort(void) { return extra(); }\n",
            soname="libonnxruntime.so",
            extra=[f"-L{self.root}", "-l:libextra.so"],
        )
        d = make_engine_dir(self.root, "piper", runtime_libs={**self.libs, "libonnxruntime.so": undeclared})
        report = esa.audit_engine_dir(d, "amd64", engine="piper")
        self.assertFalse(report["ok"])
        self.assertTrue(any("needs undeclared library 'libextra.so'" in item for item in report["violations"]))
        del extra_lib

        # Wrong architecture in a runtime library.
        d = make_engine_dir(self.root, "piper", runtime_libs=self.libs)
        p = d / "lib" / "libonnxruntime.so"
        data = bytearray(p.read_bytes())
        data[18:20] = (183).to_bytes(2, "little")
        p.write_bytes(bytes(data))
        report = esa.audit_engine_dir(d, "amd64", engine="piper")
        self.assertFalse(report["ok"])
        self.assertTrue(any("machine" in item for item in report["violations"]))

        # GLIBC / GLIBCXX floors via a fake readelf wrapper.
        wrapper = self.root / "fake-readelf"
        version_text = self.root / "fake-version-info.txt"
        version_text.write_text(
            "Version needs section '.gnu.version_r' contains 2 entries:\n"
            "  000000: Version: 1  File: libc.so.6  Cnt: 1\n"
            "  0x0010:   Name: GLIBC_2.40  Flags: none  Version: 2\n"
            "  000020: Version: 1  File: libstdc++.so.6  Cnt: 1\n"
            "  0x0030:   Name: GLIBCXX_3.4.99  Flags: none  Version: 3\n",
            encoding="utf-8",
        )
        wrapper.write_text(
            "#!/bin/sh\n"
            'if [ "$1" = "--version-info" ]; then\n'
            f'  cat "{version_text}"\n'
            "  exit 0\n"
            "fi\n"
            f'exec "{shutil.which("readelf")}" "$@"\n',
            encoding="utf-8",
        )
        wrapper.chmod(0o755)
        d = make_engine_dir(self.root, "piper", runtime_libs=self.libs)
        report = esa.audit_engine_dir(d, "amd64", engine="piper", readelf=str(wrapper))
        self.assertFalse(report["ok"])
        violations = "\n".join(report["violations"])
        self.assertIn("GLIBC_2.40 > allowed 2.31", violations)
        self.assertIn("GLIBCXX_3.4.99 > allowed 3.4.28", violations)


@unittest.skipUnless(HAVE_TOOLS, "requires gcc, ar, readelf")
class ResolverRuntimeLibsTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.TemporaryDirectory(prefix="engine-resolver-libs-")
        cls.root = Path(cls.tmp.name)
        cls.obj = compile_object(cls.root, "piper.o", "int piper(void) { return 1; }\n")
        cls.libs: dict[str, bytes] = {}
        for name in ec.runtime_libs_for("piper"):
            path = compile_shared(
                cls.root,
                name,
                "int fn(void) { return 1; }\n",
                soname=name,
            )
            cls.libs[name] = path.read_bytes()
        cls.header = b"#define PIPER_TTS_ABI_VERSION 1u\n#define PIPER_TTS_ABI_MAJOR 1u\n#define PIPER_TTS_ABI_MINOR 0u\n"

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp.cleanup()

    def _archive(self, name: str, *, omit: str | None = None, extra: dict[str, bytes] | None = None) -> tuple[Path, str, int]:
        files = {
            "include/piper_tts.h": self.header,
            "libpiper_tts.a": (self.root / "libpiper_tts.a").read_bytes(),
            "LICENSE": b"MIT\n",
            "LICENSE-MIT": b"MIT\n",
            "LICENSE-APACHE": b"Apache\n",
        }
        for lib_name, data in self.libs.items():
            if lib_name != omit:
                files[f"lib/{lib_name}"] = data
        if extra:
            files.update(extra)
        archive = self.root / name
        write_tar_gz(archive, files)
        data = archive.read_bytes()
        return archive, sha(data), len(data)

    def setUp(self) -> None:
        if not (self.root / "libpiper_tts.a").exists():
            write_ar(self.root / "libpiper_tts.a", [("piper.o", self.obj)])

    def _lock_for(self, archive_name: str, digest: str, size: int) -> dict:
        return {
            "schema_version": 1,
            "entries": [
                {
                    "id": "piper-engine",
                    "kind": "engine",
                    "repo": "Ravino/voicego-engine-piper",
                    "ref": "v1.0.0",
                    "commit": "a" * 40,
                    "watched": "releases",
                    "track_latest": True,
                    "release_tag_pattern": "^v[0-9]+\\.[0-9]+\\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
                    "asset_watch": "all",
                    "source_url": "https://github.com/Ravino/voicego-engine-piper/releases/tag/v1.0.0",
                    "license": "MIT",
                    "build_recipe_id": "piper-engine-release-v1",
                    "artifact_source": "upstream",
                    "notes": "test",
                    "engine": {
                        "name": "piper",
                        "version": "1.0.0",
                        "c_abi": {"major": 1, "minor": 0},
                        "header_sha256": sha(self.header),
                        "supported_arches": ["amd64"],
                        "min_glibc": "2.31",
                    },
                    "expected_artifacts": [
                        {
                            "id": "piper-engine-amd64",
                            "arch": "amd64",
                            "archive": archive_name,
                            "url": f"https://github.com/Ravino/voicego-engine-piper/releases/download/v1.0.0/{archive_name}",
                            "sha256": digest,
                            "size": size,
                        }
                    ],
                }
            ],
        }

    def test_resolver_stages_declared_runtime_libs_only(self) -> None:
        archive, digest, size = self._archive(
            "piper-tts-1.0.0-linux-amd64.tar.gz",
            extra={
                "lib/libunexpected.so": self.libs["libgcc_s.so.1"],
                "lib/readme.txt": b"ignored\n",
            },
        )
        lock = self._lock_for(archive.name, digest, size)
        self.assertEqual(pu.validate_lock(lock), [])
        cache = self.root / "cache"
        cache.mkdir(exist_ok=True)
        (cache / digest).write_bytes(archive.read_bytes())
        out = self.root / "out"
        meta = resolver.resolve_engine_entry(
            lock=lock,
            engine="piper",
            arch="amd64",
            out_dir=out,
            cache_dir=cache,
            no_network=True,
        )
        self.assertTrue(meta["staticlib_audit"]["ok"])
        expected_files = sorted(
            [
                "LICENSE",
                "include/piper_tts.h",
                "libpiper_tts.a",
                *[f"lib/{name}" for name in ec.runtime_libs_for("piper")],
            ]
        )
        self.assertEqual(meta["files"], expected_files)
        self.assertEqual(
            {item["name"] for item in meta["staticlib_audit"]["runtime_libs"]},
            set(ec.runtime_libs_for("piper")),
        )
        for name in ec.runtime_libs_for("piper"):
            self.assertTrue((out / "lib" / name).is_file())
        self.assertFalse((out / "lib" / "libunexpected.so").exists())

    def test_resolver_rejects_missing_declared_runtime_lib(self) -> None:
        archive, digest, size = self._archive(
            "piper-tts-1.0.0-linux-amd64.tar.gz", omit="libonnxruntime.so"
        )
        lock = self._lock_for(archive.name, digest, size)
        cache = self.root / "cache-missing"
        cache.mkdir(exist_ok=True)
        (cache / digest).write_bytes(archive.read_bytes())
        with self.assertRaisesRegex(resolver.ResolveError, "missing declared runtime librar"):
            resolver.resolve_engine_entry(
                lock=lock,
                engine="piper",
                arch="amd64",
                out_dir=self.root / "out-missing",
                cache_dir=cache,
                no_network=True,
            )

    def test_pin_engine_release_hyphen_contract_and_runtime_libs(self) -> None:
        header, candidates, prefix = pin._contract("piper-streaming")
        self.assertEqual(header, "include/piper_streaming_tts.h")
        self.assertEqual(prefix, "PIPER_STREAMING_TTS")
        self.assertIn("libpiper_streaming_tts.a", candidates)
        ps_obj = compile_object(
            self.root, "ps.o", "int ps_probe(void) { return 1; }\n"
        )
        ps_header = (
            b"#define PIPER_STREAMING_TTS_ABI_VERSION 1u\n"
            b"#define PIPER_STREAMING_TTS_ABI_MAJOR 1u\n"
            b"#define PIPER_STREAMING_TTS_ABI_MINOR 0u\n"
        )
        files = {
            "include/piper_streaming_tts.h": ps_header,
            "LICENSE": b"MIT\n",
        }
        ar_path = self.root / "ps.a"
        write_ar(ar_path, [("ps.o", ps_obj)])
        files["libpiper_streaming_tts.a"] = ar_path.read_bytes()
        for name in ec.runtime_libs_for("piper-streaming"):
            files[f"lib/{name}"] = compile_shared(
                self.root,
                f"ps-{name}",
                "int fn(void) { return 1; }\n",
                soname=name,
            ).read_bytes()
        archive = self.root / "piper-streaming-tts-1.0.0-linux-amd64.tar.gz"
        write_tar_gz(archive, files)
        info = pin._inspect_archive(archive, "amd64", "piper-streaming")
        self.assertEqual(info["header_sha256"], sha(ps_header))
        self.assertEqual(info["abi_major"], 1)
        self.assertEqual(
            info["runtime_libs"], list(ec.runtime_libs_for("piper-streaming"))
        )
        missing = dict(files)
        missing.pop("lib/libonnxruntime.so")
        bad = self.root / "piper-streaming-missing.tar.gz"
        write_tar_gz(bad, missing)
        with self.assertRaisesRegex(pin.PinError, "missing declared runtime librar"):
            pin._inspect_archive(bad, "amd64", "piper-streaming")
        extra = dict(files)
        extra["lib/libextra.so"] = files["lib/libonnxruntime.so"]
        bad_extra = self.root / "piper-streaming-extra.tar.gz"
        write_tar_gz(bad_extra, extra)
        with self.assertRaisesRegex(pin.PinError, "undeclared shared runtime librar"):
            pin._inspect_archive(bad_extra, "amd64", "piper-streaming")
        # Static-only engine archives may still carry ignored lib/*.so files
        # (for example the lumen release layout); the resolver ignores them.
        lumen_obj = compile_object(
            self.root, "lumen.o", "int lumen_probe(void) { return 1; }\n"
        )
        write_ar(self.root / "liblumen_tts.a", [("lumen.o", lumen_obj)])
        lumen_files = {
            "include/lumen_tts.h": (
                b"#define LUMEN_TTS_ABI_VERSION 1u\n"
                b"#define LUMEN_TTS_ABI_MAJOR 1u\n"
                b"#define LUMEN_TTS_ABI_MINOR 0u\n"
            ),
            "liblumen_tts.a": (self.root / "liblumen_tts.a").read_bytes(),
            "LICENSE": b"MIT\n",
            "LIBRARY-SHARED": b"placeholder\n",
            "lib/liblumen_tts.so": b"\x7fELF ignored upstream shared lib\n",
        }
        lumen_archive = self.root / "lumen-tts-1.0.0-linux-amd64.tar.gz"
        write_tar_gz(lumen_archive, lumen_files)
        info = pin._inspect_archive(lumen_archive, "amd64", "lumen")
        self.assertEqual(info["staticlib"], "liblumen_tts.a")
        self.assertEqual(info["runtime_libs"], [])

    def test_resolver_stdout_contract_metadata(self) -> None:
        # Ensure the resolver contract table is shared with the audit/pin code.
        self.assertIs(resolver.ENGINE_CONTRACTS, ec.ENGINE_CONTRACTS)
        self.assertEqual(ec.staticlib_names_for("piper-streaming")[0], "libpiper_streaming_tts.a")


class NativeBundleHelpersTest(unittest.TestCase):
    def test_engine_cgo_ldflags_contracts(self) -> None:
        root = Path("/nonexistent/engine")
        staticlib = root / "libpiper_tts.a"
        flags = native.engine_cgo_ldflags("piper", root, staticlib)
        self.assertIn(f"-L{root / 'lib'}", flags)
        self.assertIn(f"-Wl,-rpath-link,{root / 'lib'}", flags)
        for name in ec.runtime_libs_for("piper"):
            self.assertIn(f"-l:{name}", flags)
        self.assertIn("-Wl,--no-as-needed", flags)
        cxx = native.engine_cgo_ldflags("rhvoice", root, root / "libRHVoice_tts.a")
        self.assertNotIn("-L", cxx)
        self.assertIn("-Wl,--push-state,-Bstatic", cxx)
        self.assertIn("-lstdc++", cxx)
        base = native.engine_cgo_ldflags("granit", root, root / "libgranit_tts.a")
        self.assertTrue(base.endswith("-lpthread -ldl -lm -static-libgcc"))

    def test_stage_runtime_libs_copies_only_declared(self) -> None:
        with tempfile.TemporaryDirectory(
            prefix="stage-libs-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            engine_dir = root / "engine"
            (engine_dir / "lib").mkdir(parents=True)
            for name in ec.runtime_libs_for("piper"):
                (engine_dir / "lib" / name).write_bytes(b"lib-" + name.encode())
            (engine_dir / "lib" / "libextra.so").write_bytes(b"extra")
            dest = root / "stage" / "lib"
            copied = native.stage_runtime_libs(engine_dir, dest, "piper")
            self.assertEqual(copied, list(ec.runtime_libs_for("piper")))
            self.assertEqual(
                sorted(p.name for p in dest.iterdir()),
                sorted(ec.runtime_libs_for("piper")),
            )
            (engine_dir / "lib" / "libonnxruntime.so").unlink()
            with self.assertRaisesRegex(native.BundleError, "missing declared runtime library"):
                native.stage_runtime_libs(engine_dir, root / "stage2" / "lib", "piper")


class ContainerLinkFixtureTest(unittest.TestCase):
    @unittest.skipUnless(
        os.environ.get("VOICEGO_TEST_DOCKER_LINK_FIXTURE") == "1",
        "set VOICEGO_TEST_DOCKER_LINK_FIXTURE=1 (requires Docker + Debian 11 builder image)",
    )
    def test_cxx_staticlink_fixture_in_debian11_builder(self) -> None:
        image = "voicego-builder-debian11:2.8.0-amd64"
        info = subprocess.run(
            ["docker", "image", "inspect", image],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        if info.returncode != 0:
            self.skipTest(f"builder image {image} not available")
        with tempfile.TemporaryDirectory(
            prefix="cxx-link-fixture-", dir=str(vg_tmp.tmp_root())
        ) as tmp:
            root = Path(tmp)
            (root / "wrapper.cpp").write_text(
                "#include <string>\n"
                "#include <stdexcept>\n"
                'extern "C" int fixture_call(const char *s) {\n'
                "    std::string v(s);\n"
                '    if (v.empty()) throw std::runtime_error("empty");\n'
                "    return (int)v.size();\n"
                "}\n",
                encoding="utf-8",
            )
            (root / "main.c").write_text(
                "#include <stdio.h>\n"
                "extern int fixture_call(const char *s);\n"
                "int main(void) { printf(\"%d\\n\", fixture_call(\"voicego\")); "
                'return fixture_call("voicego") == 7 ? 0 : 1; }\n',
                encoding="utf-8",
            )
            flags = " ".join(ec.STATIC_CXX_LINK_FLAGS)
            script = (
                "set -euo pipefail\n"
                "g++ -O2 -fno-stack-protector -c -o wrapper.o wrapper.cpp\n"
                "ar rcs libfixture_tts.a wrapper.o\n"
                "gcc -O2 -c -o main.o main.c\n"
                f"gcc -o fixture main.o libfixture_tts.a {flags}\n"
                "./fixture\n"
                "readelf -d fixture | grep NEEDED\n"
                "readelf --version-info --wide fixture\n"
            )
            proc = subprocess.run(
                [
                    "docker",
                    "run",
                    "--rm",
                    "--network",
                    "none",
                    "--read-only",
                    "--user",
                    f"{os.getuid()}:{os.getgid()}",
                    "-e",
                    "HOME=/tmp",
                    "-v",
                    f"{root}:/work:rw",
                    "-w",
                    "/work",
                    image,
                    "bash",
                    "-c",
                    script,
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertIn("7", proc.stdout)
            self.assertNotIn("libstdc++.so", proc.stdout)
            self.assertNotIn("libgcc_s.so", proc.stdout)
            # Parse observed GLIBC versions from readelf output.
            import re

            versions = set(re.findall(r"GLIBC_([0-9]+(?:\.[0-9]+)+)", proc.stdout))
            for version in versions:
                self.assertLessEqual(
                    tuple(int(p) for p in version.split(".")),
                    (2, 31),
                    f"unexpected glibc floor {version}",
                )


if __name__ == "__main__":
    unittest.main(verbosity=2)
