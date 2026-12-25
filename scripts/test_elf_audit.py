#!/usr/bin/env python3
"""Unit tests for scripts/elf_audit.py using small compiled ELF fixtures."""
from __future__ import annotations

import io
import json
import shutil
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

import elf_audit as audit  # noqa: E402

HAVE_TOOLS = all(shutil.which(t) for t in ("gcc", "patchelf", "readelf", "ldd"))


def _run(cmd: list[str], cwd: Path | None = None) -> None:
    subprocess.run(cmd, cwd=cwd, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)


@unittest.skipUnless(HAVE_TOOLS, "requires gcc, patchelf, readelf, ldd")
class ElfAuditTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls.tmp = tempfile.TemporaryDirectory(prefix="elf-audit-test-")
        root = Path(cls.tmp.name)
        cls.root = root
        (root / "libfoo.c").write_text("int foo(void) { return 42; }\n")
        (root / "main.c").write_text(
            "extern int foo(void);\nint main(void) { return foo() == 42 ? 0 : 1; }\n"
        )
        _run(
            [
                "gcc",
                "-shared",
                "-fPIC",
                "-Wl,-soname,libfoo.so.1",
                "-o",
                str(root / "libfoo.so.1"),
                str(root / "libfoo.c"),
            ]
        )
        _run(
            [
                "gcc",
                "-o",
                str(root / "engine"),
                str(root / "main.c"),
                f"-L{root}",
                "-l:libfoo.so.1",
            ]
        )

    @classmethod
    def tearDownClass(cls) -> None:
        cls.tmp.cleanup()

    def _make_bundle(self, name: str = "bundle") -> Path:
        b = self.root / name
        if b.exists():
            shutil.rmtree(b)
        (b / "lib").mkdir(parents=True)
        shutil.copy2(self.root / "engine", b / "voicego-engine-test")
        shutil.copy2(self.root / "libfoo.so.1", b / "lib" / "libfoo.so.1")
        _run(["patchelf", "--set-rpath", "$ORIGIN/lib:$ORIGIN", str(b / "voicego-engine-test")])
        _run(["patchelf", "--set-rpath", "$ORIGIN", str(b / "lib" / "libfoo.so.1")])
        return b

    def test_positive_bundle_and_verify_only(self) -> None:
        b = self._make_bundle()
        report = audit.audit_bundle(b, "test")
        self.assertTrue(report["ok"], report["violations"])
        hr = report["host_requirements"]
        self.assertEqual(hr["os"], "linux")
        self.assertEqual(hr["arch"], "amd64")
        self.assertEqual(hr["libc"]["type"], "glibc")
        self.assertIn("glibcxx_max", hr)
        self.assertIsNone(hr["glibcxx_max"])
        self.assertEqual(hr["bundled_libs"], ["libfoo.so.1"])
        out = self.root / "out.json"
        rep = self.root / "rep.json"
        rc = audit.main(
            [
                "--bundle-dir",
                str(b),
                "--engine",
                "test",
                "--out",
                str(out),
                "--report",
                str(rep),
            ]
        )
        self.assertEqual(rc, 0)
        self.assertEqual(json.loads(out.read_text()), hr)
        rc = audit.main(
            [
                "--bundle-dir",
                str(b),
                "--engine",
                "test",
                "--out",
                str(out),
                "--report",
                str(rep),
                "--verify-only",
            ]
        )
        self.assertEqual(rc, 0)
        out.write_text(json.dumps({**hr, "libc": {"type": "glibc", "min_version": "9.9"}}))
        rc = audit.main(
            [
                "--bundle-dir",
                str(b),
                "--engine",
                "test",
                "--out",
                str(out),
                "--report",
                str(rep),
                "--verify-only",
            ]
        )
        self.assertEqual(rc, 1)

    def test_bad_elf_magic(self) -> None:
        b = self._make_bundle()
        (b / "lib" / "broken.so").write_bytes(b"not an elf")
        (b / "lib" / "broken.so").write_bytes(b"\x7fELF" + b"\x00" * 60)
        report = audit.audit_bundle(b, "test")
        self.assertFalse(report["ok"])
        self.assertTrue(any("invalid ELF header" in v for v in report["violations"]))

    def test_rpath_and_wrong_runpath_rejected(self) -> None:
        b = self._make_bundle()
        _run(["patchelf", "--force-rpath", "--set-rpath", "$ORIGIN/lib:$ORIGIN", str(b / "voicego-engine-test")])
        report = audit.audit_bundle(b, "test")
        self.assertFalse(report["ok"])
        self.assertTrue(any("RPATH" in v for v in report["violations"]))
        b = self._make_bundle("bundle2")
        _run(["patchelf", "--set-rpath", "/absolute/path", str(b / "voicego-engine-test")])
        report = audit.audit_bundle(b, "test")
        self.assertFalse(report["ok"])
        self.assertTrue(any("RUNPATH must be exactly" in v for v in report["violations"]))

    def test_missing_needed_and_bundled_glibc_rejected(self) -> None:
        b = self._make_bundle()
        (b / "lib" / "libfoo.so.1").unlink()
        report = audit.audit_bundle(b, "test")
        self.assertFalse(report["ok"])
        self.assertTrue(any("not bundled" in v for v in report["violations"]))
        b = self._make_bundle("bundle2")
        shutil.copy2("/lib/x86_64-linux-gnu/libc.so.6", b / "lib" / "libc.so.6")
        report = audit.audit_bundle(b, "test")
        self.assertFalse(report["ok"])
        self.assertTrue(any("bundling glibc" in v for v in report["violations"]))

    def test_wrong_machine_rejected(self) -> None:
        b = self._make_bundle()
        p = b / "voicego-engine-test"
        data = bytearray(p.read_bytes())
        data[18:20] = (183).to_bytes(2, "little")  # pretend AArch64
        p.write_bytes(data)
        report = audit.audit_bundle(b, "test")
        self.assertFalse(report["ok"])
        self.assertTrue(any("machine" in v for v in report["violations"]))

    def test_libstdcpp_bundled_sets_glibcxx_null(self) -> None:
        if not shutil.which("g++"):
            self.skipTest("g++ unavailable")
        b = self.root / "bundle-cxx"
        if b.exists():
            shutil.rmtree(b)
        (b / "lib").mkdir(parents=True)
        src = self.root / "cxx.cpp"
        src.write_text('#include <string>\nint main(){ std::string s="x"; return s.size()==1?0:1; }\n')
        _run(["g++", "-o", str(b / "voicego-engine-test"), str(src)])
        _run(["patchelf", "--set-rpath", "$ORIGIN/lib:$ORIGIN", str(b / "voicego-engine-test")])
        libdir = Path("/usr/lib/x86_64-linux-gnu")
        for name in ("libstdc++.so.6", "libgcc_s.so.1"):
            dst = b / "lib" / name
            shutil.copy2(libdir / name, dst)
            _run(["patchelf", "--remove-rpath", str(dst)])
            _run(["patchelf", "--set-rpath", "$ORIGIN", str(dst)])
        report = audit.audit_bundle(b, "test")
        self.assertTrue(report["ok"], report["violations"])
        self.assertIsNone(report["host_requirements"]["glibcxx_max"])
        self.assertIn("libstdc++.so.6", report["host_requirements"]["bundled_libs"])

    def test_parse_version_info_ignores_definition_section(self) -> None:
        text = """
Version definition section '.gnu.version_d' contains 1 entry:
  0x001c: Rev: 1  Flags: BASE  Version: 1  Name: GLIBCXX_3.4.99
Version needs section '.gnu.version_r' contains 2 entries:
 Addr: 0x0000000000000000  Offset: 0x000000  Link: 5 (.dynstr)
  000000: Version: 1  File: libc.so.6  Cnt: 1
  0x0010:   Name: GLIBC_2.2.5  Flags: none  Version: 2
  000020: Version: 1  File: libstdc++.so.6  Cnt: 1
  0x0030:   Name: GLIBCXX_3.4.21  Flags: none  Version: 3
  0x0040:   Name: CXXABI_1.3.9  Flags: none  Version: 4
"""
        parsed = audit.parse_version_info(text)
        self.assertEqual(parsed["glibc_max"], "2.2.5")
        self.assertEqual(parsed["glibcxx_max"], "3.4.21")
        self.assertEqual(parsed["cxxabi_max"], "1.3.9")
        self.assertNotIn("3.4.99", parsed["glibcxx"])

    def test_data_archive_rejects_elf_and_native_names(self) -> None:
        def make(name: str, members: list[tuple[str, bytes]]) -> Path:
            p = self.root / name
            with tarfile.open(p, "w:gz") as tf:
                for mname, blob in members:
                    info = tarfile.TarInfo(mname)
                    info.size = len(blob)
                    info.mode = 0o644
                    info.mtime = 0
                    tf.addfile(info, io.BytesIO(blob))
            return p

        good = make("good.tar.gz", [("voice.raw", b"hello data"), ("LICENSE.txt", b"MIT")])
        report = audit._archive_scan_data(good)
        self.assertTrue(report["ok"], report["violations"])
        bad = make("bad.tar.gz", [("libevil.so", b"not really"), ("data.bin", b"\x7fELF" + b"\x00" * 60)])
        report = audit._archive_scan_data(bad)
        self.assertFalse(report["ok"])
        self.assertTrue(any("libevil.so" in v for v in report["violations"]))
        self.assertTrue(any("ELF file" in v for v in report["violations"]))
        rc = audit.main(["--data-archive", str(bad), "--report", str(self.root / "data-report.json")])
        self.assertEqual(rc, 1)


if __name__ == "__main__":
    unittest.main()
