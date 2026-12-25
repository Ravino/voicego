#!/usr/bin/env python3
"""Tests for scripts/install_release.sh (published as release asset install.sh).

Runs the POSIX sh online installer against local release mirrors
(``file://`` and a loopback HTTP server) with fake tarballs whose embedded
install.sh records its argv. Covers latest and pinned-version selection,
SHA-256 verification, checksum mismatch, unsupported architecture/OS,
argument forwarding, exit-status propagation and temporary-directory cleanup.
No external network, root, daemon or audio device is used.
"""
from __future__ import annotations

import hashlib
import http.server
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import threading
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()
INSTALLER = SCRIPTS_DIR / "install_release.sh"


def _tmp_parent() -> Path:
    return vg_tmp.tmp_root()


def _clean_env() -> dict[str, str]:
    env = {
        k: v
        for k, v in os.environ.items()
        if k
        not in {
            "VOICEGO_VERSION",
            "VOICEGO_BASE_URL",
            "TMPDIR",
            "FAKE_INSTALLER_LOG",
            "FAKE_INSTALLER_EXIT",
            "FAKE_UNAME_S",
            "FAKE_UNAME_M",
        }
    }
    env["LC_ALL"] = "C"
    return env


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _write_installer_script(path: Path, body: str) -> None:
    path.write_text(body, encoding="utf-8")
    path.chmod(0o755)


def _make_tarball(
    dest: Path, version: str, *, marker: str = "ok", arch: str = "amd64"
) -> Path:
    top = f"voicego-{version}-linux-{arch}"
    script = f"""#!/bin/sh
set -eu
if [ -n "${{FAKE_INSTALLER_LOG:-}}" ]; then
    {{
        printf 'installed-version={version}\\n'
        printf 'marker={marker}\\n'
        for a in "$@"; do
            printf 'arg=%s\\n' "$a"
        done
    }} > "${{FAKE_INSTALLER_LOG}}"
fi
if [ -n "${{FAKE_INSTALLER_EXIT:-}}" ]; then
    exit "${{FAKE_INSTALLER_EXIT}}"
fi
echo "fake tarball installer installed {version}"
"""
    dest.parent.mkdir(parents=True, exist_ok=True)
    with tarfile.open(dest, "w:gz") as tf:
        info = tarfile.TarInfo(f"{top}/install.sh")
        data = script.encode("utf-8")
        info.size = len(data)
        info.mode = 0o755
        import io

        tf.addfile(info, io.BytesIO(data))
    return dest


class ReleaseFixture:
    """A local release-asset directory tree under ``base``."""

    def __init__(self, base: Path) -> None:
        self.base = base
        self.assets: dict[str, Path] = {}

    def add_release(
        self,
        *,
        version: str,
        marker: str = "ok",
        latest: bool = False,
        arches: tuple[str, ...] = ("amd64",),
        include_upx_only: bool = False,
        include_upx: bool = True,
        include_src: bool = True,
        include_other_assets: bool = True,
        checksum_override: str | None = None,
    ) -> Path:
        if latest:
            asset_dir = self.base / "latest" / "download"
        else:
            asset_dir = self.base / "download" / f"voicego-v{version}"
        asset_dir.mkdir(parents=True, exist_ok=True)
        entries: list[str] = []
        multi = len(arches) > 1
        for arch in arches:
            arch_marker = f"{marker}-{arch}" if multi else marker
            tar_name = f"voicego-{version}-linux-{arch}.tar.gz"
            tar_path = _make_tarball(
                asset_dir / tar_name, version, marker=arch_marker, arch=arch
            )
            if not include_upx_only:
                digest = checksum_override or _sha256(tar_path)
                entries.append(f"{digest}  {tar_name}")
            if include_upx:
                upx_tar = asset_dir / f"voicego-{version}-linux-{arch}-upx.tar.gz"
                upx_tar.write_bytes(b"not-the-default-tarball")
                entries.append(f"{_sha256(upx_tar)}  {upx_tar.name}")
        if include_src:
            src = asset_dir / f"voicego-{version}-src.tar.gz"
            src.write_bytes(b"source-snapshot")
            entries.append(f"{_sha256(src)}  {src.name}")
        if include_other_assets:
            other: list[tuple[str, bytes]] = []
            for arch in arches:
                rpm_arch = {"amd64": "x86_64", "arm64": "aarch64"}[arch]
                other.extend(
                    [
                        (f"voicego_{version}-1_{arch}.deb", b"deb-payload"),
                        (f"voicego-{version}-1.{rpm_arch}.rpm", b"rpm-payload"),
                    ]
                )
                if arch == "amd64":
                    other.append(
                        (f"voicego-{version}-1-x86_64.pkg.tar.zst", b"arch-payload")
                    )
            other.append(("install.sh", INSTALLER.read_bytes()))
            for name, body in other:
                p = asset_dir / name
                p.write_bytes(body)
                entries.append(f"{_sha256(p)}  {name}")
        entries.sort()
        (asset_dir / "SHA256SUMS").write_text("\n".join(entries) + "\n", encoding="utf-8")
        self.assets[("latest" if latest else version)] = asset_dir
        return asset_dir


class InstallReleaseTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(
            tempfile.mkdtemp(prefix=self.__class__.__name__ + "-", dir=str(_tmp_parent()))
        )
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.base = self.tmp / "releases"
        self.tmpdir = self.tmp / "tmp"
        self.tmpdir.mkdir()
        self.log = self.tmp / "installer.log"
        self.bin_dir = self.tmp / "bin"
        self.bin_dir.mkdir()
        _write_installer_script(
            self.bin_dir / "uname",
            """#!/bin/sh
case "${1:-}" in
    -s) printf '%s\\n' "${FAKE_UNAME_S:-Linux}" ;;
    -m) printf '%s\\n' "${FAKE_UNAME_M:-x86_64}" ;;
    *) printf 'Linux\\n' ;;
esac
""",
        )
        self.sh = shutil.which("dash") or shutil.which("sh")
        assert self.sh is not None

    def run_installer(
        self,
        *args: str,
        base: Path | None = None,
        env: dict[str, str] | None = None,
        path_prefix: Path | None = None,
        log: bool = True,
    ) -> subprocess.CompletedProcess:
        full_env = _clean_env()
        full_env.update(
            {
                "PATH": f"{path_prefix or self.bin_dir}:{os.environ.get('PATH', '/usr/bin:/bin')}",
                "TMPDIR": str(self.tmpdir),
                "VOICEGO_BASE_URL": f"file://{base or self.base}",
            }
        )
        if log:
            full_env["FAKE_INSTALLER_LOG"] = str(self.log)
        if env:
            full_env.update(env)
        return subprocess.run(
            [self.sh, str(INSTALLER), *args],
            env=full_env,
            cwd=str(self.tmp),
            text=True,
            capture_output=True,
            timeout=60,
            check=False,
        )

    def assert_tmp_clean(self) -> None:
        self.assertEqual(list(self.tmpdir.iterdir()), [])

    def test_latest_success_forwards_args_and_cleans_up(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="latest")
        proc = self.run_installer(
            "--prefix", str(self.tmp / "prefix"), "--no-units", "--uninstall"
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("fake tarball installer installed 2.8.4", proc.stdout)
        log = self.log.read_text(encoding="utf-8").splitlines()
        self.assertIn("installed-version=2.8.4", log)
        self.assertIn("marker=latest", log)
        self.assertIn("arg=--prefix", log)
        self.assertIn(f"arg={self.tmp / 'prefix'}", log)
        self.assertIn("arg=--no-units", log)
        self.assertIn("arg=--uninstall", log)
        self.assert_tmp_clean()

    def test_system_flag_is_forwarded(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="system")
        proc = self.run_installer("--system")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        log = self.log.read_text(encoding="utf-8").splitlines()
        self.assertIn("arg=--system", log)
        self.assert_tmp_clean()

    def test_pinned_version_and_env_version(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="latest")
        fixture.add_release(version="2.7.9", marker="pinned")
        for args, env in [
            (("--version", "2.7.9"), {}),
            (("--version=v2.7.9",), {}),
            ((), {"VOICEGO_VERSION": "voicego-v2.7.9"}),
        ]:
            with self.subTest(args=args, env=env):
                if self.log.exists():
                    self.log.unlink()
                proc = self.run_installer(*args, env=env)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                log = self.log.read_text(encoding="utf-8").splitlines()
                self.assertIn("installed-version=2.7.9", log)
                self.assertIn("marker=pinned", log)
                self.assert_tmp_clean()

    def test_empty_or_missing_version_value_is_rejected(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="latest")
        for args in (
            ("--version=",),
            ("--version", ""),
            ("--system", "--version=", "--prefix", "/tmp/x"),
            ("--prefix", "/tmp/x", "--version", "", "--no-units"),
            ("--version",),
            ("--system", "--version"),
        ):
            with self.subTest(args=args):
                if self.log.exists():
                    self.log.unlink()
                proc = self.run_installer(*args, base=self.tmp / "missing")
                self.assertNotEqual(proc.returncode, 0)
                if args in (("--version",), ("--system", "--version")):
                    self.assertIn("--version needs a value", proc.stderr)
                else:
                    self.assertIn(
                        "--version needs a non-empty value", proc.stderr
                    )
                self.assertFalse(self.log.exists())
                self.assert_tmp_clean()

    def test_version_flag_anywhere_and_forwarded_args_order(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="latest")
        fixture.add_release(version="2.7.9", marker="pinned")
        cases = [
            (
                ("--system", "--version", "2.7.9", "--prefix", "/tmp/x", "--no-units"),
                ["arg=--system", "arg=--prefix", "arg=/tmp/x", "arg=--no-units"],
            ),
            (
                ("--prefix", "/tmp/a", "--version=v2.7.9", "--uninstall", "--prefix", "/tmp/b"),
                ["arg=--prefix", "arg=/tmp/a", "arg=--uninstall", "arg=--prefix", "arg=/tmp/b"],
            ),
            (
                ("--system", "--version", "2.7.9"),
                ["arg=--system"],
            ),
        ]
        for args, expected_args in cases:
            with self.subTest(args=args):
                if self.log.exists():
                    self.log.unlink()
                proc = self.run_installer(*args)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                log = self.log.read_text(encoding="utf-8").splitlines()
                self.assertIn("installed-version=2.7.9", log)
                self.assertIn("marker=pinned", log)
                self.assertEqual(
                    [line for line in log if line.startswith("arg=")],
                    expected_args,
                )
                self.assert_tmp_clean()

    def test_double_dash_stops_option_parsing_and_forwards_literals(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="latest")
        fixture.add_release(version="2.7.9", marker="pinned")
        proc = self.run_installer("--", "--version", "2.7.9", "--no-units")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        log = self.log.read_text(encoding="utf-8").splitlines()
        self.assertIn("installed-version=2.8.4", log)
        self.assertIn("marker=latest", log)
        self.assertEqual(
            [line for line in log if line.startswith("arg=")],
            ["arg=--version", "arg=2.7.9", "arg=--no-units"],
        )
        self.assert_tmp_clean()

    def test_required_tools_include_awk_and_tr(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True)
        for omitted in ("awk", "tr"):
            with self.subTest(omitted=omitted):
                tool_dir = self.tmp / f"tools-omit-{omitted}"
                tool_dir.mkdir()
                for name in (
                    "curl",
                    "tar",
                    "sha256sum",
                    "uname",
                    "mktemp",
                    "awk",
                    "tr",
                ):
                    if name == omitted:
                        continue
                    found = shutil.which(name)
                    self.assertIsNotNone(found, name)
                    os.symlink(found, tool_dir / name)
                if self.log.exists():
                    self.log.unlink()
                proc = self.run_installer(
                    base=self.tmp / "missing",
                    env={"PATH": str(tool_dir)},
                )
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn(
                    f"required tool not found: {omitted}", proc.stderr
                )
                self.assertFalse(self.log.exists())
                self.assert_tmp_clean()

    def test_http_mirror_success(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="http")

        class QuietHandler(http.server.SimpleHTTPRequestHandler):
            def log_message(self, fmt, *args):  # noqa: D401
                pass

        handler = lambda *a, **kw: QuietHandler(*a, directory=str(self.base), **kw)
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        base_url = f"http://127.0.0.1:{server.server_address[1]}"
        proc = self.run_installer(env={"VOICEGO_BASE_URL": base_url})
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("fake tarball installer installed 2.8.4", proc.stdout)
        self.assertIn("marker=http", self.log.read_text(encoding="utf-8"))
        self.assert_tmp_clean()

    def test_checksum_mismatch_fails_before_installer(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(
            version="2.8.4", latest=True, marker="bad", checksum_override="0" * 64
        )
        proc = self.run_installer()
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("SHA-256 mismatch for voicego-2.8.4-linux-amd64.tar.gz", proc.stderr)
        self.assertFalse(self.log.exists())
        self.assert_tmp_clean()

    def test_unsupported_arch_and_os(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True)
        for env, needle in [
            ({"FAKE_UNAME_M": "armv7l"}, "unsupported architecture 'armv7l'"),
            ({"FAKE_UNAME_M": "i686"}, "unsupported architecture 'i686'"),
            ({"FAKE_UNAME_M": "riscv64"}, "unsupported architecture 'riscv64'"),
            ({"FAKE_UNAME_S": "Darwin"}, "unsupported operating system 'Darwin'"),
        ]:
            with self.subTest(env=env):
                if self.log.exists():
                    self.log.unlink()
                proc = self.run_installer(env=env, base=self.tmp / "does-not-exist")
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn(needle, proc.stderr)
                self.assertFalse(self.log.exists())
                self.assert_tmp_clean()

    def test_amd64_alias_is_accepted(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="amd64")
        proc = self.run_installer(env={"FAKE_UNAME_M": "amd64"})
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("marker=amd64", self.log.read_text(encoding="utf-8"))

    def test_arm64_aliases_and_tarball_selection(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(
            version="2.8.4",
            latest=True,
            arches=("amd64", "arm64"),
            marker="multi",
        )
        for machine in ("aarch64", "arm64"):
            with self.subTest(machine=machine):
                if self.log.exists():
                    self.log.unlink()
                proc = self.run_installer(env={"FAKE_UNAME_M": machine})
                self.assertEqual(proc.returncode, 0, proc.stderr)
                log = self.log.read_text(encoding="utf-8").splitlines()
                self.assertIn("installed-version=2.8.4", log)
                self.assertIn("marker=multi-arm64", log)
                self.assert_tmp_clean()
        if self.log.exists():
            self.log.unlink()
        proc = self.run_installer(env={"FAKE_UNAME_M": "x86_64"})
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("marker=multi-amd64", self.log.read_text(encoding="utf-8"))
        self.assert_tmp_clean()

    def test_arm64_host_rejects_amd64_only_release(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="amd64only")
        proc = self.run_installer(env={"FAKE_UNAME_M": "aarch64"})
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(
            "could not find a unique default arm64 tarball", proc.stderr
        )
        self.assertFalse(self.log.exists())
        self.assert_tmp_clean()

    def test_no_default_tarball_in_sums_and_version_mismatch(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(
            version="2.8.4",
            latest=True,
            include_upx_only=True,
            include_src=True,
        )
        proc = self.run_installer()
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(
            "could not find a unique default amd64 tarball", proc.stderr
        )
        self.assertFalse(self.log.exists())
        self.assert_tmp_clean()

        fixture.add_release(version="2.8.4")
        proc = self.run_installer("--version", "9.9.9")
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("failed to download", proc.stderr)
        self.assertFalse(self.log.exists())
        self.assert_tmp_clean()

    def test_installer_exit_status_propagates_and_tmp_is_cleaned(self) -> None:
        fixture = ReleaseFixture(self.base)
        fixture.add_release(version="2.8.4", latest=True, marker="fail")
        proc = self.run_installer(env={"FAKE_INSTALLER_EXIT": "7"})
        self.assertEqual(proc.returncode, 7, proc.stderr)
        self.assertTrue(self.log.exists())
        self.assert_tmp_clean()

    def test_help_exits_zero_without_network(self) -> None:
        proc = self.run_installer("--help", base=self.tmp / "missing")
        self.assertEqual(proc.returncode, 0)
        self.assertIn("VOICEGO_BASE_URL", proc.stdout)
        self.assertIn("--version", proc.stdout)
        self.assertIn("anywhere before a literal --", proc.stdout)
        self.assertFalse(self.log.exists())
        self.assert_tmp_clean()


if __name__ == "__main__":
    unittest.main(verbosity=2)
