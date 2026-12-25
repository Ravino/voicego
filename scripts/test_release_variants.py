#!/usr/bin/env python3
"""Release-variant test suite for voicego.

Exercises the default/UPX release pipeline without native Go builds, real UPX
compression, network access, or an audio stack:

- release workflow structure, matrix graph, artifact handoff and security
  properties;
- version/name parsing in the workflow's meta step, build_packages.sh,
  build_arch_pkg.sh, build_release.sh and release_check.sh;
- fake-stage packaging for both variants (tarball + Debian, and Arch via
  stubbed makepkg/pacman);
- strict UPX packing-state enforcement in release_check.sh and transparent
  UPX decompression in verify_ldd.sh, using a tiny stub ``upx`` (never the
  host binary);
- deterministic source snapshots, clean/dirty-tree handling and SHA256SUMS
  merging in build_source_snapshot.sh.

All scratch data lives under ``$TEST_TMP_ROOT`` or the repo-local temp root
(``<repo>/tmp``) and is cleaned up.  No production daemon or audio service is
started or signalled.
"""
from __future__ import annotations

import hashlib
import os
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import textwrap
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()
WORKFLOW_PATH = REPO_ROOT / ".github" / "workflows" / "release.yml"
RELEASE_CHECK = SCRIPTS_DIR / "release_check.sh"
BUILD_RELEASE = SCRIPTS_DIR / "build_release.sh"
BUILD_SNAPSHOT = SCRIPTS_DIR / "build_source_snapshot.sh"
VERIFY_LDD = SCRIPTS_DIR / "verify_ldd.sh"
BUILD_PACKAGES = REPO_ROOT / "packaging" / "build_packages.sh"
BUILD_ARCH = REPO_ROOT / "packaging" / "arch" / "build_arch_pkg.sh"
BUILD_RPM = REPO_ROOT / "packaging" / "rpm" / "build_rpm_pkg.sh"
RPM_SPEC_IN = REPO_ROOT / "packaging" / "rpm" / "voicego.spec.in"
INSTALL_RELEASE = SCRIPTS_DIR / "install_release.sh"
MAKEFILE = REPO_ROOT / "Makefile"

PACKED_MARKER = "PACKED-MARKER"


def _tmp_parent() -> Path:
    return vg_tmp.tmp_root()


def _clean_env() -> dict[str, str]:
    env = {
        k: v
        for k, v in os.environ.items()
        if not (
            k.startswith("RELEASE_")
            or k.startswith("ALLOW_")
            or k.startswith("SKIP_")
            or k
            in {
                "UPX",
                "VARIANT",
                "VERSION",
                "GO",
                "GOAMD64",
                "KEEP",
                "ARCH",
                "PGO",
                "PGO_PROFILE",
                "MAKEPKG_STATE",
                "MAKEPKG_WRONG_NAME",
                "MAKEPKG_CAPTURE",
                "PACMAN_STATE",
                "PACMAN_PAYLOAD",
                "PACMAN_OVERRIDE_NAME",
                "PACMAN_OVERRIDE_VERSION",
                "PACMAN_OVERRIDE_ARCH",
                "PACMAN_OVERRIDE_PROVIDES",
                "PACMAN_OVERRIDE_CONFLICTS",
                "PACMAN_OMIT_PATH",
                "RPMBUILD_STATE",
                "RPMBUILD_CAPTURE",
                "RPMBUILD_WRONG_NAME",
                "RPM_STATE",
                "RPM_PAYLOAD",
                "RPM_OVERRIDE_NAME",
                "RPM_OVERRIDE_VERSION",
                "RPM_OVERRIDE_RELEASE",
                "RPM_OVERRIDE_ARCH",
                "RPM_OVERRIDE_SUMMARY",
                "RPM_OVERRIDE_PROVIDES",
                "RPM_OVERRIDE_CONFLICTS",
                "RPM_OVERRIDE_OBSOLETES",
                "RPM_OMIT_PATH",
                "RPM_OMIT_CONFIG",
                "VOICEGO_BASE_URL",
                "VOICEGO_VERSION",
            }
        )
    }
    env["LC_ALL"] = "C"
    env["TZ"] = "UTC"
    return env


def _write_exec(path: Path, text: str, mode: int = 0o755) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    path.chmod(mode)


def _fill_template(template: str, **values: str) -> str:
    out = template
    for key, val in values.items():
        out = out.replace("__" + key.upper() + "__", val)
    return out


def _sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def _write_upx_stub(bin_dir: Path) -> Path:
    """Write a stub upx that only checks/sets a text marker, never packs."""
    text = f"""#!/bin/bash
set -u
if [ "${{1:-}}" = "-t" ]; then
    f="${{2:-}}"
    if [ -f "$f" ] && grep -q '{PACKED_MARKER}' "$f" 2>/dev/null; then
        exit 0
    fi
    exit 1
fi
if [ "${{1:-}}" = "-d" ]; then
    shift
    out=""; inp=""
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -q) shift ;;
            -o) out="${{2:-}}"; shift 2 ;;
            *) inp="$1"; shift ;;
        esac
    done
    if [ -z "$out" ] || [ -z "$inp" ]; then exit 2; fi
    if grep -q '{PACKED_MARKER}' "$inp" 2>/dev/null; then
        sed '/{PACKED_MARKER}/d' "$inp" > "$out"
    else
        cp "$inp" "$out"
    fi
    chmod +x "$out" 2>/dev/null || true
    exit 0
fi
exit 2
"""
    path = bin_dir / "upx"
    _write_exec(path, text)
    return path


def _restricted_bin_dir(target: Path) -> Path:
    """Create a PATH dir with coreutils symlinks but WITHOUT upx."""
    names = [
        "bash",
        "sh",
        "env",
        "dirname",
        "basename",
        "mkdir",
        "mktemp",
        "cp",
        "mv",
        "rm",
        "cat",
        "tar",
        "gzip",
        "grep",
        "sed",
        "awk",
        "python3",
        "chmod",
        "find",
        "sort",
        "tail",
        "head",
        "wc",
        "stat",
        "date",
        "tr",
        "cut",
        "timeout",
        "readlink",
        "setsid",
        "install",
        "dpkg-deb",
        "sha256sum",
        "du",
        "sleep",
        "expr",
        "cmp",
        "diff",
        "true",
        "false",
        "uname",
        "id",
        "getconf",
        "printf",
    ]
    target.mkdir(parents=True, exist_ok=True)
    for name in names:
        found = shutil.which(name, path="/usr/bin:/bin")
        if not found:
            continue
        dst = target / name
        if not dst.exists():
            os.symlink(found, dst)
    return target


def _git(repo: Path, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess:
    full_env = _clean_env()
    full_env.update(
        {
            "GIT_AUTHOR_DATE": "2026-01-02T03:04:05+00:00",
            "GIT_COMMITTER_DATE": "2026-01-02T03:04:05+00:00",
            "GIT_CONFIG_NOSYSTEM": "1",
            "HOME": str(repo),
        }
    )
    if env:
        full_env.update(env)
    return subprocess.run(
        ["git", "-C", str(repo), *args],
        env=full_env,
        text=True,
        capture_output=True,
        check=False,
    )


def _tar_members(tar_path: Path) -> list[str]:
    with tarfile.open(tar_path, "r:gz") as tf:
        return tf.getnames()


def _tar_file_contents(tar_path: Path, member_suffix: str) -> bytes:
    with tarfile.open(tar_path, "r:gz") as tf:
        for m in tf.getmembers():
            if m.name.endswith(member_suffix):
                f = tf.extractfile(m)
                if f is not None:
                    return f.read()
    raise AssertionError(f"{member_suffix} not found in {tar_path}")


class BaseTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = Path(
            tempfile.mkdtemp(
                prefix=self.__class__.__name__ + "-", dir=str(_tmp_parent())
            )
        )
        self.addCleanup(shutil.rmtree, self.tmp, True)

    def run_cmd(
        self,
        cmd: list[str],
        *,
        env: dict[str, str] | None = None,
        cwd: Path | None = None,
        timeout: int = 120,
    ) -> subprocess.CompletedProcess:
        full_env = _clean_env()
        if env:
            full_env.update(env)
        return subprocess.run(
            cmd,
            env=full_env,
            cwd=str(cwd) if cwd else str(self.tmp),
            text=True,
            capture_output=True,
            timeout=timeout,
            check=False,
        )


# ---------------------------------------------------------------------------
# Shared stage fixtures
# ---------------------------------------------------------------------------


def fake_voicegod(version: str, packed: bool) -> str:
    marker = f"\n# {PACKED_MARKER}\n" if packed else "\n"
    return fill_script(
        """#!/bin/bash
if [ "${1:-}" = "-version" ]; then
    printf 'voicegod __VERSION__\\ngo=go1.26.12\\nmod=voicego\\t(devel)\\n'
    exit 0
fi
echo "fake voicegod: refusing non-version invocation: $*" >&2
exit 99
""",
        VERSION=version,
    ) + marker


def fake_voicego(version: str, packed: bool) -> str:
    marker = f"\n# {PACKED_MARKER}\n" if packed else "\n"
    return fill_script(
        """#!/bin/bash
case "${1:-}" in
    version) printf 'voicego __VERSION__\\n' ;;
    --help) printf 'Usage: voicego <command> [options]\\n' ;;
    --json)
        if [ "${2:-}" = "version" ]; then
            printf '{"version":"__VERSION__"}\\n'
        else
            echo "fake voicego: unsupported --json argument: ${2:-}" >&2
            exit 99
        fi
        ;;
    *)
        echo "fake voicego: unsupported invocation: $*" >&2
        exit 99
        ;;
esac
""",
        VERSION=version,
    ) + marker


def fake_voicego_plugin(packed: bool) -> str:
    marker = f"\n# {PACKED_MARKER}\n" if packed else "\n"
    return (
        """#!/bin/bash
if [ "${1:-}" = "--help" ]; then
    echo "voicego-plugin: developer CLI (test stub)"
    exit 0
fi
echo "fake voicego-plugin: refusing invocation: $*" >&2
exit 99
"""
        + marker
    )


def fill_script(template: str, **values: str) -> str:
    out = template
    for key, val in values.items():
        out = out.replace(f"__{key}__", val)
    return out


def default_build_info(version: str, variant: str, *, legacy: bool = False) -> str:
    upx = "1" if variant == "upx" else "0"
    lines = [
        "format=1",
        f"version={version}",
        "voicego=1",
        "engines_built=espeak-ng",
        "engines_skipped=",
        "source_snapshot_dirty=0",
    ]
    if not legacy:
        lines += [f"variant={variant}", f"upx={upx}"]
    return "\n".join(lines) + "\n"


def overlay_full(stage: Path) -> None:
    """Apply the same assets packaging/build_packages.sh overlays."""
    for src, dst in [
        (REPO_ROOT / "configs" / "release", stage / "etc" / "voicego"),
        (REPO_ROOT / "packaging" / "rootfs", stage),
    ]:
        shutil.copytree(src, dst, dirs_exist_ok=True)
    metadata = REPO_ROOT / "packaging" / "metadata" / "espeak-ng" / "plugin.json"
    dst = stage / "usr" / "share" / "voicego" / "engines" / "espeak-ng" / "plugin.json"
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(metadata, dst)
    docdir = stage / "usr" / "share" / "doc" / "voicego"
    docdir.mkdir(parents=True, exist_ok=True)
    shutil.copy2(REPO_ROOT / "docs" / "INSTALL.md", docdir / "INSTALL.md")
    shutil.copy2(REPO_ROOT / "LICENSE", docdir / "LICENSE")
    shutil.copy2(REPO_ROOT / "LICENSE", docdir / "copyright")
    for doc in [
        "PLUGIN_CONTRACT.md",
        "PLUGIN_DEV.md",
        "PLUGIN_SDK.md",
        "ENGINE_CONTRACT.md",
        "SPEC_V2.md",
    ]:
        shutil.copy2(REPO_ROOT / "docs" / doc, docdir / doc)
    shutil.copytree(
        REPO_ROOT / "examples", docdir / "examples", dirs_exist_ok=True
    )
    orca = docdir / "orca"
    orca.mkdir(parents=True, exist_ok=True)
    for src in (REPO_ROOT / "contrib" / "orca").iterdir():
        if src.is_file() and src.name != ".gitignore":
            shutil.copy2(src, orca / src.name)
    sysdir = stage / "usr" / "share" / "voicego" / "examples" / "systemd"
    sysdir.mkdir(parents=True, exist_ok=True)
    for name in ("voicegod-socket.conf", "voicegod-limits.conf", "README.md"):
        src = REPO_ROOT / "contrib" / "systemd" / name
        if src.is_file():
            shutil.copy2(src, sysdir / name)
    for path in stage.rglob("*"):
        if path.is_dir():
            pass
    # Packaging normalizes modes; keep binaries/engine executable.
    for rel in (
        "usr/bin/voicegod",
        "usr/bin/voicego",
        "usr/bin/voicego-plugin",
        "usr/libexec/voicego/voicego-engine-espeak-ng",
    ):
        p = stage / rel
        if p.exists():
            p.chmod(0o755)


def make_stage(
    root: Path,
    *,
    variant: str = "default",
    version: str = "2.8.3",
    packed: bool = False,
    full: bool = False,
    build_info: str | None = None,
    omit: tuple[str, ...] = (),
    binary_version: str | None = None,
    legacy: bool = False,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    binver = binary_version if binary_version is not None else version
    if "voicegod" not in omit:
        _write_exec(root / "usr" / "bin" / "voicegod", fake_voicegod(binver, packed))
    if "voicego" not in omit:
        _write_exec(root / "usr" / "bin" / "voicego", fake_voicego(binver, packed))
    if "plugin" not in omit:
        _write_exec(
            root / "usr" / "bin" / "voicego-plugin",
            fake_voicego_plugin(packed),
        )
    if "engine" not in omit:
        engine = root / "usr" / "libexec" / "voicego" / "voicego-engine-espeak-ng"
        _write_exec(
            engine,
            "#!/bin/bash\nexit 0\n" + (f"# {PACKED_MARKER}\n" if packed else ""),
        )
    if "metadata" not in omit:
        meta = root / "usr" / "share" / "voicego" / "engines" / "espeak-ng" / "plugin.json"
        meta.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(
            REPO_ROOT / "packaging" / "metadata" / "espeak-ng" / "plugin.json", meta
        )
    info = build_info if build_info is not None else default_build_info(
        version, variant, legacy=legacy
    )
    if "build_info" not in omit:
        info_path = root / "usr" / "share" / "voicego" / "build-info.txt"
        info_path.parent.mkdir(parents=True, exist_ok=True)
        info_path.write_text(info, encoding="utf-8")
    if full:
        overlay_full(root)
    return root


def make_tar(src_stage: Path, top: str, dest: Path) -> Path:
    parent = src_stage.parent
    # The stage directory's basename must be the expected top directory.
    if src_stage.name != top:
        renamed = parent / top
        if renamed.exists():
            shutil.rmtree(renamed)
        src_stage.rename(renamed)
        src_stage = renamed
    dest.parent.mkdir(parents=True, exist_ok=True)
    proc = subprocess.run(
        ["tar", "-czf", str(dest), "-C", str(parent), top],
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        raise AssertionError(f"tar failed: {proc.stderr}")
    return dest


def tar_from_stage(stage_dir: Path, tar_path: Path, top: str) -> Path:
    if stage_dir.name != top:
        raise AssertionError(f"stage basename {stage_dir.name} != top {top}")
    tar_path.parent.mkdir(parents=True, exist_ok=True)
    proc = subprocess.run(
        ["tar", "-czf", str(tar_path), "-C", str(stage_dir.parent), top],
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        raise AssertionError(f"tar failed: {proc.stderr}")
    return tar_path


# ---------------------------------------------------------------------------
# 1. Script syntax
# ---------------------------------------------------------------------------


class ScriptSyntaxTests(BaseTest):
    def test_bash_syntax_changed_scripts(self) -> None:
        scripts = [
            BUILD_RELEASE,
            RELEASE_CHECK,
            BUILD_SNAPSHOT,
            VERIFY_LDD,
            BUILD_PACKAGES,
            BUILD_ARCH,
            BUILD_RPM,
            REPO_ROOT / "packaging" / "arch" / "voicego.install",
        ]
        for script in scripts:
            with self.subTest(script=script.name):
                self.assertTrue(script.is_file(), f"missing {script}")
                proc = self.run_cmd(
                    ["bash", "-n", str(script)], cwd=REPO_ROOT, timeout=30
                )
                self.assertEqual(
                    proc.returncode, 0, f"bash -n failed for {script}: {proc.stderr}"
                )

    def test_help_exits_zero_for_scripts(self) -> None:
        for script in (BUILD_RELEASE, RELEASE_CHECK, BUILD_SNAPSHOT, BUILD_ARCH, BUILD_RPM, BUILD_PACKAGES):
            with self.subTest(script=script.name):
                proc = self.run_cmd([str(script), "--help"], cwd=REPO_ROOT, timeout=30)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertTrue(proc.stdout.strip())
        self.assertTrue(INSTALL_RELEASE.is_file(), f"missing {INSTALL_RELEASE}")
        proc = self.run_cmd(["sh", "-n", str(INSTALL_RELEASE)], cwd=REPO_ROOT, timeout=30)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        proc = self.run_cmd(["sh", str(INSTALL_RELEASE), "--help"], cwd=REPO_ROOT, timeout=30)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("VOICEGO_BASE_URL", proc.stdout)
        self.assertIn("--version", proc.stdout)


# ---------------------------------------------------------------------------
# 2. Workflow graph and security properties
# ---------------------------------------------------------------------------


def _jobs_section(workflow: str) -> str:
    m = re.search(r"^jobs:\s*$", workflow, re.M)
    if not m:
        raise AssertionError("workflow has no jobs: section")
    return workflow[m.end() :]


def _job_blocks(workflow: str) -> dict[str, str]:
    jobs_text = _jobs_section(workflow)
    lines = jobs_text.splitlines()
    starts: list[tuple[str, int]] = []
    for i, line in enumerate(lines):
        m = re.match(r"^  ([a-zA-Z][a-zA-Z0-9_-]*):\s*$", line)
        if m:
            starts.append((m.group(1), i))
    blocks: dict[str, str] = {}
    for idx, (name, start) in enumerate(starts):
        end = starts[idx + 1][1] if idx + 1 < len(starts) else len(lines)
        blocks[name] = "\n".join(lines[start:end])
    return blocks


def _extract_run_step(job_block: str, step_name: str) -> str:
    lines = job_block.splitlines()
    try:
        idx = next(i for i, l in enumerate(lines) if l.strip() == f"- name: {step_name}")
    except StopIteration as exc:
        raise AssertionError(f"step not found: {step_name}") from exc
    run_idx = None
    for i in range(idx, len(lines)):
        if re.match(r"^\s+run:\s*\|\s*$", lines[i]):
            run_idx = i
            break
    if run_idx is None:
        raise AssertionError(f"no run block in step: {step_name}")
    body: list[str] = []
    for line in lines[run_idx + 1 :]:
        if not line.strip():
            body.append("")
            continue
        indent = len(line) - len(line.lstrip(" "))
        if indent <= 8:
            break
        body.append(line)
    nonempty = [l for l in body if l.strip()]
    if not nonempty:
        return ""
    common = min(len(l) - len(l.lstrip(" ")) for l in nonempty)
    return "\n".join(l[common:] if l.strip() else "" for l in body)


class WorkflowTests(BaseTest):
    @classmethod
    def setUpClass(cls) -> None:
        cls.wf = WORKFLOW_PATH.read_text(encoding="utf-8")
        cls.jobs = _job_blocks(cls.wf)

    def test_jobs_and_needs_graph(self) -> None:
        self.assertEqual(
            set(self.jobs),
            {
                "meta",
                "sbom",
                "build",
                "verify",
                "arch-package",
                "rpm-package",
                "publish",
            },
        )
        self.assertNotIn("needs:", self.jobs["meta"])
        self.assertRegex(self.jobs["sbom"], r"(?m)^\s+needs:\s*meta\s*$")
        self.assertRegex(self.jobs["build"], r"(?m)^\s+needs:\s*meta\s*$")
        self.assertRegex(
            self.jobs["verify"], r"(?m)^\s+needs:\s*\[meta,\s*build\]\s*$"
        )
        self.assertRegex(
            self.jobs["arch-package"], r"(?m)^\s+needs:\s*\[meta,\s*verify\]\s*$"
        )
        self.assertRegex(
            self.jobs["rpm-package"],
            r"(?m)^\s+needs:\s*\[meta,\s*verify\]\s*$",
        )
        self.assertRegex(
            self.jobs["publish"],
            r"(?m)^\s+needs:\s*\[meta,\s*verify,\s*sbom,\s*arch-package,\s*rpm-package\]\s*$",
        )

    def test_triggers_permissions_and_concurrency(self) -> None:
        self.assertRegex(self.wf, r'(?m)^\s+tags:\s*\n\s+-\s*"voicego-v\*"\s*$')
        self.assertIn("workflow_dispatch:", self.wf)
        self.assertIn("permissions:\n  contents: write", self.wf)
        self.assertNotIn("pull_request", self.wf)
        self.assertNotIn("pull_request_target", self.wf)
        self.assertRegex(
            self.wf, r"concurrency:\s*\n\s+group: release-\$\{\{ github\.ref \}\}\s*\n\s+cancel-in-progress: false"
        )
        # No other top-level write scopes.
        perm = re.search(r"^permissions:\n((?:  .*\n)+)", self.wf, re.M)
        self.assertIsNotNone(perm)
        assert perm is not None
        self.assertEqual(perm.group(1).strip(), "contents: write")

    def test_meta_job_outputs_and_source_snapshot(self) -> None:
        meta = self.jobs["meta"]
        for out in (
            "version",
            "tag",
            "artifact_version",
            "deb_version",
            "publish",
            "pgo",
        ):
            self.assertIn(f"{out}: ${{{{ steps.rel.outputs.{out} }}}}", meta)
        self.assertIn("scripts/build_source_snapshot.sh", meta)
        self.assertIn(
            "voicego-source-${{ steps.rel.outputs.artifact_version }}", meta
        )
        self.assertIn(
            "build/release/voicego-${{ steps.rel.outputs.artifact_version }}-src.tar.gz",
            meta,
        )

    def test_meta_version_parsing_script(self) -> None:
        script = _extract_run_step(self.jobs["meta"], "Resolve release version")
        script_path = self.tmp / "meta_resolve.sh"
        script_path.write_text(script, encoding="utf-8")

        def run_meta(env: dict[str, str]) -> tuple[subprocess.CompletedProcess, dict[str, str]]:
            out = self.tmp / f"gh-out-{len(list(self.tmp.glob('gh-out-*')))}"
            out.write_text("", encoding="utf-8")
            full_env = _clean_env()
            full_env.update(
                {
                    "GITHUB_OUTPUT": str(out),
                    "INPUT_VERSION": "",
                    "INPUT_PUBLISH": "false",
                    "INPUT_PGO": "false",
                    "GITHUB_REF_TYPE": "tag",
                    "GITHUB_REF_NAME": "voicego-v2.8.3",
                }
            )
            full_env.update(env)
            proc = self.run_cmd(
                ["bash", str(script_path)], env=full_env, cwd=REPO_ROOT, timeout=30
            )
            parsed: dict[str, str] = {}
            for line in out.read_text(encoding="utf-8").splitlines():
                if "=" in line:
                    k, v = line.split("=", 1)
                    parsed[k] = v
            return proc, parsed

        proc, parsed = run_meta(
            {"GITHUB_REF_TYPE": "tag", "GITHUB_REF_NAME": "voicego-v2.8.3"}
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(parsed["version"], "v2.8.3")
        self.assertEqual(parsed["tag"], "voicego-v2.8.3")
        self.assertEqual(parsed["artifact_version"], "2.8.3")
        self.assertEqual(parsed["deb_version"], "2.8.3-1")
        self.assertEqual(parsed["publish"], "true")
        self.assertEqual(parsed["pgo"], "auto")

        proc, parsed = run_meta(
            {
                "GITHUB_REF_TYPE": "branch",
                "GITHUB_REF_NAME": "main",
                "INPUT_VERSION": "2.9.0-rc1",
                "INPUT_PUBLISH": "true",
                "INPUT_PGO": "true",
            }
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(parsed["version"], "2.9.0-rc1")
        self.assertEqual(parsed["tag"], "voicego-v2.9.0-rc1")
        self.assertEqual(parsed["artifact_version"], "2.9.0-rc1")
        self.assertEqual(parsed["deb_version"], "2.9.0-rc1")
        self.assertEqual(parsed["publish"], "true")
        self.assertEqual(parsed["pgo"], "1")

        proc, parsed = run_meta(
            {
                "GITHUB_REF_TYPE": "branch",
                "GITHUB_REF_NAME": "main",
                "INPUT_VERSION": "v3.0.0",
                "INPUT_PUBLISH": "false",
                "INPUT_PGO": "false",
            }
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(parsed["version"], "v3.0.0")
        self.assertEqual(parsed["tag"], "voicego-v3.0.0")
        self.assertEqual(parsed["artifact_version"], "3.0.0")
        self.assertEqual(parsed["deb_version"], "3.0.0-1")
        self.assertEqual(parsed["publish"], "false")

        proc, _ = run_meta(
            {
                "GITHUB_REF_TYPE": "branch",
                "GITHUB_REF_NAME": "main",
                "INPUT_VERSION": "",
                "INPUT_PUBLISH": "true",
            }
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("requires inputs.version", proc.stderr)

        proc, _ = run_meta(
            {"GITHUB_REF_TYPE": "tag", "GITHUB_REF_NAME": "v9.9.9"}
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("does not match voicego-v*", proc.stderr)

    def test_build_matrix_parallelism_and_upx_pin(self) -> None:
        build = self.jobs["build"]
        self.assertIn("arch: [amd64, arm64]", build)
        self.assertIn("variant: [default, upx]", build)
        self.assertRegex(build, r"(?m)^\s+fail-fast:\s*false\s*$")
        self.assertIn("runs-on: ${{ matrix.runner }}", build)
        self.assertIn("runner: ubuntu-22.04", build)
        self.assertIn("runner: ubuntu-22.04-arm", build)
        self.assertIn("upx_asset: amd64_linux", build)
        self.assertIn("upx_asset: arm64_linux", build)
        self.assertIn("VARIANT: ${{ matrix.variant }}", build)
        self.assertIn("ARCH_NAME: ${{ matrix.arch }}", build)
        self.assertIn('default) upx=0 ;;', build)
        self.assertIn('upx) upx=1 ;;', build)
        self.assertIn(
            'ARCH="${ARCH_NAME}" GOAMD64=v1 VARIANT="${VARIANT}" UPX="${upx}"',
            build,
        )
        self.assertIn('ARCH="${ARCH_NAME}" VARIANT="${VARIANT}" UPX="${upx}"', build)
        self.assertIn("SKIP_SOURCE_SNAPSHOT=1 scripts/build_release.sh", build)
        self.assertIn(
            "name: voicego-build-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}-${{ matrix.variant }}",
            build,
        )
        self.assertIn('upx_ver="4.2.4"', build)
        self.assertIn(
            "75cab4e57ab72fb4585ee45ff36388d280c7afd72aa03e8d4b9c3cbddb474193",
            build,
        )
        self.assertIn(
            "6bfeae6714e34a82e63245289888719c41fd6af29f749a44ae3d3d166ba6a1c9",
            build,
        )
        self.assertIn('upx_tar="upx-${upx_ver}-${UPX_ASSET}.tar.xz"', build)
        self.assertIn("https://github.com/upx/upx/releases/download/v${upx_ver}/${upx_tar}", build)
        self.assertIn("grep -Eqi '^upx[[:space:]]+4\\.2\\.4([[:space:]]|$)'", build)
        self.assertIn("env -u UPX", build)

    def test_build_variant_contract_checks(self) -> None:
        build = self.jobs["build"]
        for needle in (
            'grep -qx "variant=${VARIANT}"',
            'grep -qx "upx=${expected_upx}"',
            'stage="build/release/voicego-${ARTIFACT_VERSION}-linux-${ARCH_NAME}${suffix}"',
            'tar_name="voicego-${ARTIFACT_VERSION}-linux-${ARCH_NAME}${suffix}.tar.gz"',
            'deb_name="${pkg_name}_${DEB_VERSION}_${ARCH_NAME}.deb"',
            'dpkg-deb -f "${deb_path}" Architecture)',
            'Architecture is not ${ARCH_NAME}',
            'suffix="-upx"',
            'pkg_name="voicego-upx"',
            'for field in Provides Conflicts Replaces; do',
            'deb_has_pkg "${val}" voicego',
            'deb_has_pkg "${val}" voicego-upx',
            'SSIP-compatible speech server (UPX-packed variant)',
            'SSIP-compatible speech server',
            'tar -tzf "${tar_path}"',
            'env -u UPX upx -t "${b}"',
            'is not UPX-packed (variant=upx requires upx -t success)',
            'is UPX-packed (variant=default requires upx -t failure)',
        ):
            with self.subTest(needle=needle):
                self.assertIn(needle, build)
        # Both matrix legs verify their own artifact; no cross-variant skip.
        self.assertNotIn("continue-on-error", build)
        self.assertNotIn("set +e", build)

    def test_sbom_job_shared_generation(self) -> None:
        sbom = self.jobs["sbom"]
        self.assertIn("VOICEGO_SBOM_VERSION=\"${VERSION}\" scripts/gen_sbom.sh", sbom)
        self.assertIn("voicego-${ARTIFACT_VERSION}.sbom.cdx.json", sbom)
        self.assertIn(
            "name: voicego-sbom-${{ needs.meta.outputs.artifact_version }}", sbom
        )
        self.assertIn("needs: meta", sbom)

    def test_verify_job_shared_assets_and_release_check(self) -> None:
        verify = self.jobs["verify"]
        self.assertIn("arch: amd64", verify)
        self.assertIn("arch: arm64", verify)
        self.assertIn("runner: ubuntu-22.04", verify)
        self.assertIn("runner: ubuntu-22.04-arm", verify)
        self.assertIn("runs-on: ${{ matrix.runner }}", verify)
        self.assertIn(
            "name: voicego-build-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}-default",
            verify,
        )
        self.assertIn(
            "name: voicego-build-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}-upx",
            verify,
        )
        self.assertIn(
            "name: voicego-source-${{ needs.meta.outputs.artifact_version }}", verify
        )
        self.assertNotIn("gen_sbom.sh", verify)
        self.assertIn('rm -f SHA256SUMS', verify)
        self.assertIn('sha256sum -c SHA256SUMS', verify)
        self.assertEqual(verify.count("scripts/release_check.sh"), 1)
        self.assertIn("ALLOW_MISSING_ENGINES=0 scripts/release_check.sh", verify)
        self.assertIn("ARCH: ${{ matrix.arch }}", verify)
        for asset in (
            '"${r}/voicego-${ARTIFACT_VERSION}-linux-${ARCH}.tar.gz"',
            '"${r}/voicego_${DEB_VERSION}_${ARCH}.deb"',
            '"${r}/voicego-${ARTIFACT_VERSION}-linux-${ARCH}-upx.tar.gz"',
            '"${r}/voicego-upx_${DEB_VERSION}_${ARCH}.deb"',
            '"${r}/voicego-${ARTIFACT_VERSION}-src.tar.gz"',
        ):
            self.assertIn(asset, verify)
        self.assertIn(
            "name: voicego-verify-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}",
            verify,
        )
        self.assertIn("scripts/release_check.sh", verify)
        self.assertIn('upx_ver="4.2.4"', verify)
        self.assertIn(
            "75cab4e57ab72fb4585ee45ff36388d280c7afd72aa03e8d4b9c3cbddb474193",
            verify,
        )
        self.assertIn(
            "6bfeae6714e34a82e63245289888719c41fd6af29f749a44ae3d3d166ba6a1c9",
            verify,
        )
        self.assertIn('env -u UPX', verify)

    def test_arch_package_job_matrix_image_and_contract(self) -> None:
        arch = self.jobs["arch-package"]
        self.assertIn("variant: [default, upx]", arch)
        self.assertRegex(arch, r"(?m)^\s+fail-fast:\s*false\s*$")
        self.assertIn(
            'img="archlinux:base-devel@sha256:77c25013573c376b92eb96021aa0e2920d7430c0cb81c44dcfe98838d4b05b4a"',
            arch,
        )
        self.assertNotIn('img="archlinux:base-devel"', arch)
        self.assertIn('--variant "${VARIANT}"', arch)
        self.assertIn('--tarball "/release/$(basename "${tarball}")"', arch)
        self.assertIn('--version "${ARTIFACT_VERSION}"', arch)
        self.assertIn("--require-plugin", arch)
        self.assertIn(
            "expected_pkg=\"voicego-upx-${pkgver}-1-x86_64.pkg.tar.zst\"", arch
        )
        self.assertIn(
            "expected_pkg=\"voicego-${pkgver}-1-x86_64.pkg.tar.zst\"", arch
        )
        self.assertIn(
            "name: voicego-verify-${{ needs.meta.outputs.artifact_version }}-amd64",
            arch,
        )
        self.assertIn("Arch Linux packages are built for x86_64 only", arch)
        self.assertNotIn("ubuntu-22.04-arm", arch)
        self.assertNotIn("voicego-build-", arch)
        self.assertIn(
            "name: voicego-arch-${{ needs.meta.outputs.artifact_version }}-${{ matrix.variant }}",
            arch,
        )
        self.assertIn("build/arch-out/voicego-*.pkg.tar.zst", arch)
        self.assertIn("build/arch-out/voicego-*.pkg.tar.zst.sha256", arch)
        self.assertNotIn("--skip-smoke", arch)
        self.assertIn("--network=host", arch)

    def test_rpm_package_job_matrix_image_and_contract(self) -> None:
        rpm_job = self.jobs["rpm-package"]
        self.assertIn("arch: [amd64, arm64]", rpm_job)
        self.assertIn("variant: [default, upx]", rpm_job)
        self.assertRegex(rpm_job, r"(?m)^\s+fail-fast:\s*false\s*$")
        self.assertIn("runs-on: ${{ matrix.runner }}", rpm_job)
        self.assertIn("runner: ubuntu-latest", rpm_job)
        self.assertIn("runner: ubuntu-22.04-arm", rpm_job)
        self.assertIn("rpm_arch: x86_64", rpm_job)
        self.assertIn("rpm_arch: aarch64", rpm_job)
        self.assertIn(
            'img="fedora:44@sha256:15da97ed9aa94dd3d92c3925eb89520f6c80e07ea7ee24cba848d1f8b6912b3e"',
            rpm_job,
        )
        self.assertNotIn('img="fedora:44"', rpm_job)
        self.assertIn('--variant "${VARIANT}"', rpm_job)
        self.assertIn('--tarball "/release/$(basename "${tarball}")"', rpm_job)
        self.assertIn('--version "${ARTIFACT_VERSION}"', rpm_job)
        self.assertIn('--arch "${RPM_ARCH}"', rpm_job)
        self.assertIn("ARCH_NAME: ${{ matrix.arch }}", rpm_job)
        self.assertIn("RPM_ARCH: ${{ matrix.rpm_arch }}", rpm_job)
        self.assertIn("tarball=\"build/release/voicego-${ARTIFACT_VERSION}-linux-${ARCH_NAME}${suffix}.tar.gz\"", rpm_job)
        self.assertIn("--require-plugin", rpm_job)
        self.assertIn(
            'expected_rpm="voicego-upx-${rpmver}-1.${RPM_ARCH}.rpm"', rpm_job
        )
        self.assertIn(
            'expected_rpm="voicego-${rpmver}-1.${RPM_ARCH}.rpm"', rpm_job
        )
        self.assertIn(
            "name: voicego-verify-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}",
            rpm_job,
        )
        self.assertNotIn("voicego-build-", rpm_job)
        self.assertIn(
            "name: voicego-rpm-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}-${{ matrix.variant }}",
            rpm_job,
        )
        self.assertIn("build/rpm-out/voicego-*.rpm", rpm_job)
        self.assertIn("build/rpm-out/voicego-*.rpm.sha256", rpm_job)
        self.assertNotIn("--skip-smoke", rpm_job)
        self.assertIn("--network=host", rpm_job)
        self.assertIn("rpm-build", rpm_job)
        self.assertIn("build/release/voicego-", rpm_job)
        self.assertIn("packaging/rpm:/rpm:ro", rpm_job)
        self.assertIn("[ -f \"${tarball}.sha256\" ]", rpm_job)

    def test_verify_arch_artifact_and_sidecar_contract(self) -> None:
        verify = self.jobs["verify"]
        arch = self.jobs["arch-package"]
        verify_artifact = (
            "voicego-verify-${{ needs.meta.outputs.artifact_version }}-${{ matrix.arch }}"
        )
        self.assertIn(f"name: {verify_artifact}", verify)
        self.assertIn(
            "name: voicego-verify-${{ needs.meta.outputs.artifact_version }}-amd64",
            arch,
        )
        for variant in ("", "-upx"):
            self.assertIn(
                "build/release/voicego-"
                "${{ needs.meta.outputs.artifact_version }}"
                f"-linux-${{{{ matrix.arch }}}}{variant}.tar.gz.sha256",
                verify,
            )
        # Regression guard: arch consumes verify's tarball and its sidecar.
        self.assertIn('[ -f "${tarball}.sha256" ]', arch)
        self.assertIn(
            '(cd build/release && sha256sum -c "$(basename "${tarball}").sha256")',
            arch,
        )

    def test_publish_canonical_assets_notes_and_release(self) -> None:
        pub = self.jobs["publish"]
        self.assertIn(
            "name: voicego-verify-${{ needs.meta.outputs.artifact_version }}-amd64",
            pub,
        )
        self.assertIn(
            "name: voicego-verify-${{ needs.meta.outputs.artifact_version }}-arm64",
            pub,
        )
        self.assertIn(
            "name: voicego-sbom-${{ needs.meta.outputs.artifact_version }}", pub
        )
        self.assertIn(
            "name: voicego-arch-${{ needs.meta.outputs.artifact_version }}-default", pub
        )
        self.assertIn(
            "name: voicego-arch-${{ needs.meta.outputs.artifact_version }}-upx", pub
        )
        for asset in (
            '"voicego-${ARTIFACT_VERSION}-linux-amd64.tar.gz"',
            '"voicego-${ARTIFACT_VERSION}-linux-amd64-upx.tar.gz"',
            '"voicego_${DEB_VERSION}_amd64.deb"',
            '"voicego-upx_${DEB_VERSION}_amd64.deb"',
            '"voicego-${ARTIFACT_VERSION}-linux-arm64.tar.gz"',
            '"voicego-${ARTIFACT_VERSION}-linux-arm64-upx.tar.gz"',
            '"voicego_${DEB_VERSION}_arm64.deb"',
            '"voicego-upx_${DEB_VERSION}_arm64.deb"',
            '"voicego-${ARTIFACT_VERSION}-src.tar.gz"',
            '"voicego-${ARTIFACT_VERSION}.sbom.cdx.json"',
            '"voicego-${pkgver}-1-x86_64.pkg.tar.zst"',
            '"voicego-upx-${pkgver}-1-x86_64.pkg.tar.zst"',
            '"voicego-${pkgver}-1.x86_64.rpm"',
            '"voicego-upx-${pkgver}-1.x86_64.rpm"',
            '"voicego-${pkgver}-1.aarch64.rpm"',
            '"voicego-upx-${pkgver}-1.aarch64.rpm"',
            '"install.sh"',
        ):
            self.assertIn(asset, pub)
        for arch in ("amd64", "arm64"):
            for variant in ("default", "upx"):
                self.assertIn(
                    f"name: voicego-rpm-${{{{ needs.meta.outputs.artifact_version }}}}-{arch}-{variant}",
                    pub,
                )
            self.assertIn(f"cp build/rpm-{arch}-default/*.rpm build/final/", pub)
            self.assertIn(
                f"cp build/rpm-{arch}-upx/*.rpm.sha256 build/final/", pub
            )
        self.assertIn("cp build/verify-amd64/* build/final/", pub)
        self.assertIn("cp build/verify-arm64/* build/final/", pub)
        self.assertIn("cp build/sbom/voicego-*.sbom.cdx.json build/final/", pub)
        self.assertIn(
            "install -m 0755 scripts/install_release.sh build/final/install.sh", pub
        )
        self.assertIn('rm -f ./*.sha256 SHA256SUMS', pub)
        self.assertIn('sha256sum "${expected[@]}" | LC_ALL=C sort -k2 > SHA256SUMS', pub)
        self.assertIn("want+=(\"SHA256SUMS\")", pub)
        self.assertIn("${#want_sorted[@]}", pub)
        self.assertIn("expected 35 release assets", pub)
        self.assertIn("### Artifacts", pub)
        self.assertIn("#### Default variant (binaries NOT UPX-packed)", pub)
        self.assertIn("#### UPX-packed variant (binaries packed with UPX", pub)
        self.assertIn("--best --lzma", pub)
        self.assertIn("Architectures:", pub)
        self.assertIn("Arch Linux packages are x86_64 only", pub)
        self.assertIn("arm64 users install the arm64", pub)
        self.assertIn("ubuntu-22.04-arm arm64", pub)
        self.assertIn("voicego-${ARTIFACT_VERSION}-linux-amd64-upx.tar.gz", pub)
        self.assertIn("voicego-upx_${DEB_VERSION}_amd64.deb", pub)
        self.assertIn("voicego-upx-${pkgver}-1-x86_64.pkg.tar.zst", pub)
        self.assertIn("voicego-${pkgver}-1.x86_64.rpm", pub)
        self.assertIn("voicego-upx-${pkgver}-1.x86_64.rpm", pub)
        self.assertIn("voicego-${ARTIFACT_VERSION}-linux-arm64-upx.tar.gz", pub)
        self.assertIn("voicego-upx_${DEB_VERSION}_arm64.deb", pub)
        self.assertIn("voicego-${pkgver}-1.aarch64.rpm", pub)
        self.assertIn("voicego-upx-${pkgver}-1.aarch64.rpm", pub)
        self.assertIn("#### One-line installer", pub)
        self.assertIn("install.sh", pub)
        self.assertIn("detects x86_64/amd64 and aarch64/arm64", pub)
        self.assertIn("voicego-${ARTIFACT_VERSION}-src.tar.gz", pub)
        self.assertIn("voicego-${ARTIFACT_VERSION}.sbom.cdx.json", pub)
        self.assertIn("name: voicego-release-${{ needs.meta.outputs.artifact_version }}", pub)
        self.assertIn("name: voicego-arch-${{ needs.meta.outputs.artifact_version }}", pub)
        self.assertIn("if: needs.meta.outputs.publish == 'true'", pub)
        self.assertIn("GH_TOKEN: ${{ github.token }}", pub)
        self.assertIn("gh release view \"${TAG}\"", pub)
        self.assertIn("gh release upload \"${TAG}\"", pub)
        self.assertIn("gh release create \"${TAG}\"", pub)
        # The GitHub release step uploads exactly the canonical 35 files
        # (17 assets + 17 sidecars + SHA256SUMS).
        upload_step = _extract_run_step(pub, "Publish GitHub Release")
        self.assertIn('if [ "${#assets[@]}" -ne 35 ]', upload_step)
        self.assertIn('gh release create "${TAG}" "${assets[@]}"', upload_step)
        self.assertIn('gh release upload "${TAG}" "${assets[@]}" --clobber', upload_step)

    def test_workflow_action_pins_and_script_hygiene(self) -> None:
        uses = re.findall(r"(?m)^\s*uses:\s*(\S+)", self.wf)
        self.assertTrue(uses)
        for use in uses:
            if use.startswith("./"):
                continue
            with self.subTest(use=use):
                self.assertRegex(use, r"@(v\d+(\.\d+)*|sha256:[0-9a-f]{64})$")
        self.assertNotRegex(self.wf, r"continue-on-error:\s*true")
        # Inputs are passed through env, never interpolated straight into run.
        run_lines = [
            line
            for line in self.wf.splitlines()
            if re.search(r"\brun:\s*.*\$\{\{\s*(inputs|github\.event\.)", line)
        ]
        self.assertEqual(run_lines, [])
        # Publish notes must not leak tokens or private keys.
        self.assertNotRegex(self.wf, r"(?i)(api[_-]?key|private[_-]?key|password)\s*[:=]")


# ---------------------------------------------------------------------------
# 3. Source snapshot helper
# ---------------------------------------------------------------------------


class SourceSnapshotTests(BaseTest):
    def _make_repo(self) -> tuple[Path, Path]:
        repo = self.tmp / "repo"
        repo.mkdir()
        script = repo / "scripts" / "build_source_snapshot.sh"
        script.parent.mkdir(parents=True)
        shutil.copy2(BUILD_SNAPSHOT, script)
        (repo / ".gitignore").write_text("ignored.txt\n", encoding="utf-8")
        (repo / "go.mod").write_text("module voicego\n\ngo 1.26.12\n", encoding="utf-8")
        (repo / "src.txt").write_text("clean-content\n", encoding="utf-8")
        (repo / "nested").mkdir()
        (repo / "nested" / "file.txt").write_text("nested-content\n", encoding="utf-8")
        proc = _git(repo, "init", "-q")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        _git(repo, "config", "user.name", "Test")
        _git(repo, "config", "user.email", "test@example.invalid")
        _git(repo, "add", "-A")
        proc = _git(repo, "commit", "-qm", "initial")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        return repo, script

    def test_clean_snapshot_deterministic_and_tracked_only(self) -> None:
        repo, script = self._make_repo()
        out1 = self.tmp / "out1"
        out2 = self.tmp / "out2"
        for out in (out1, out2):
            proc = self.run_cmd(
                [
                    str(script),
                    "--release-root",
                    str(out),
                    "--version",
                    "2.8.3",
                ],
                cwd=repo,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertIn("SRC:", proc.stdout)
        a = out1 / "voicego-2.8.3-src.tar.gz"
        b = out2 / "voicego-2.8.3-src.tar.gz"
        self.assertTrue(a.is_file() and b.is_file())
        self.assertEqual(_sha256(a), _sha256(b))
        members = _tar_members(a)
        self.assertTrue(all(m == "voicego-2.8.3" or m.startswith("voicego-2.8.3/") for m in members))
        self.assertIn("voicego-2.8.3/go.mod", members)
        self.assertIn("voicego-2.8.3/src.txt", members)
        self.assertIn("voicego-2.8.3/nested/file.txt", members)
        self.assertFalse(any(".git/" in m for m in members))
        # Sidecar and SHA256SUMS agree with the actual file.
        sidecar = out1 / "voicego-2.8.3-src.tar.gz.sha256"
        self.assertEqual(
            sidecar.read_text(encoding="utf-8").strip(),
            f"{_sha256(a)}  voicego-2.8.3-src.tar.gz",
        )
        sums = out1 / "SHA256SUMS"
        self.assertEqual(
            sums.read_text(encoding="utf-8").strip(),
            f"{_sha256(a)}  voicego-2.8.3-src.tar.gz",
        )
        check = self.run_cmd(["sha256sum", "-c", sidecar.name], cwd=out1)
        self.assertEqual(check.returncode, 0, check.stderr)

    def test_version_prefix_and_relative_env_root(self) -> None:
        repo, script = self._make_repo()
        caller = self.tmp / "caller"
        caller.mkdir()
        proc = self.run_cmd(
            [str(script)],
            cwd=caller,
            env={
                "VERSION": "voicego-v3.1.0",
                "RELEASE_ROOT": "relative-out",
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        src = caller / "relative-out" / "voicego-3.1.0-src.tar.gz"
        self.assertTrue(src.is_file())
        members = _tar_members(src)
        self.assertTrue(
            all(m == "voicego-v3.1.0" or m.startswith("voicego-v3.1.0/") for m in members),
            members[:5],
        )
        # SHA256SUMS merge replaces the matching entry and keeps sorted order.
        out = caller / "relative-out"
        (out / "SHA256SUMS").write_text(
            "0000000000000000000000000000000000000000000000000000000000000000  voicego-2.7.0-src.tar.gz\n",
            encoding="utf-8",
        )
        proc = self.run_cmd(
            [str(script), "--release-root", str(out), "--version", "v3.1.0"],
            cwd=repo,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        lines = (out / "SHA256SUMS").read_text(encoding="utf-8").splitlines()
        self.assertEqual(
            lines,
            [
                "0000000000000000000000000000000000000000000000000000000000000000  voicego-2.7.0-src.tar.gz",
                f"{_sha256(src)}  voicego-3.1.0-src.tar.gz",
            ],
        )

    def test_dirty_tree_rejected_unless_allowed(self) -> None:
        repo, script = self._make_repo()
        (repo / "src.txt").write_text("dirty-change\n", encoding="utf-8")
        (repo / "untracked.txt").write_text("untracked-content\n", encoding="utf-8")
        (repo / "ignored.txt").write_text("ignored-content\n", encoding="utf-8")
        out = self.tmp / "out"
        proc = self.run_cmd(
            [str(script), "--release-root", str(out), "--version", "2.8.3"],
            cwd=repo,
        )
        self.assertEqual(proc.returncode, 2)
        self.assertIn("uncommitted/untracked changes", proc.stderr)
        self.assertFalse((out / "voicego-2.8.3-src.tar.gz").exists())

        out2 = self.tmp / "out-dirty"
        proc = self.run_cmd(
            [str(script), "--release-root", str(out2), "--version", "2.8.3"],
            cwd=repo,
            env={"ALLOW_DIRTY_SOURCE": "1"},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("WARN:", proc.stderr)
        self.assertIn("dirty working tree", proc.stderr)
        src = out2 / "voicego-2.8.3-src.tar.gz"
        members = _tar_members(src)
        self.assertIn("voicego-2.8.3/src.txt", members)
        self.assertIn("voicego-2.8.3/untracked.txt", members)
        self.assertNotIn("voicego-2.8.3/ignored.txt", members)
        self.assertEqual(
            _tar_file_contents(src, "src.txt"), b"dirty-change\n"
        )
        self.assertEqual(
            _tar_file_contents(src, "untracked.txt"), b"untracked-content\n"
        )
        # Dirty snapshot is deterministic for the same HEAD/working tree.
        out3 = self.tmp / "out-dirty2"
        proc = self.run_cmd(
            [str(script), "--release-root", str(out3), "--version", "2.8.3"],
            cwd=repo,
            env={"ALLOW_DIRTY_SOURCE": "1"},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(
            _sha256(out3 / "voicego-2.8.3-src.tar.gz"),
            _sha256(src),
        )

    def test_no_head_warns_and_skips(self) -> None:
        repo = self.tmp / "empty-repo"
        script = repo / "scripts" / "build_source_snapshot.sh"
        script.parent.mkdir(parents=True)
        shutil.copy2(BUILD_SNAPSHOT, script)
        proc = _git(repo, "init", "-q")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        out = self.tmp / "out"
        proc = self.run_cmd(
            [str(script), "--release-root", str(out), "--version", "2.8.3"],
            cwd=repo,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("no git HEAD available", proc.stderr)
        self.assertFalse((out / "voicego-2.8.3-src.tar.gz").exists())

    def test_invalid_inputs(self) -> None:
        repo, script = self._make_repo()
        cases = [
            (["--version", "bad/ver"], {}, 2, "unsupported characters"),
            (["--version", "", "--bogus"], {}, 2, "unexpected argument"),
            (["--version", "2.8.3"], {"ALLOW_DIRTY_SOURCE": "2"}, 2, "ALLOW_DIRTY_SOURCE"),
        ]
        for args, env, code, needle in cases:
            with self.subTest(args=args, env=env):
                out = self.tmp / ("bad-" + str(len(list(self.tmp.glob("bad-*")))))
                full_args = [str(script), "--release-root", str(out), *args]
                if args and args[0] == "--version" and args[1] == "":
                    full_args = [str(script), "--release-root", str(out), "--bogus"]
                proc = self.run_cmd(full_args, cwd=repo, env=env)
                self.assertEqual(proc.returncode, code, proc.stderr)
                self.assertIn(needle, proc.stderr)


# ---------------------------------------------------------------------------
# 4. build_packages.sh fake-stage packaging
# ---------------------------------------------------------------------------


def dpkg_field(deb: Path, field: str) -> str:
    proc = subprocess.run(
        ["dpkg-deb", "-f", str(deb), field],
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        raise AssertionError(f"dpkg-deb -f {field} failed: {proc.stderr}")
    return proc.stdout.strip()


def dpkg_conffiles(deb: Path, into: Path) -> list[str]:
    ctrl = into / "ctrl"
    if ctrl.exists():
        shutil.rmtree(ctrl)
    ctrl.parent.mkdir(parents=True, exist_ok=True)
    ctrl.mkdir()
    proc = subprocess.run(
        ["dpkg-deb", "-e", str(deb), str(ctrl)],
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode != 0:
        raise AssertionError(f"dpkg-deb -e failed: {proc.stderr}")
    return (ctrl / "conffiles").read_text(encoding="utf-8").splitlines()


def parse_sums(path: Path) -> list[tuple[str, str]]:
    out: list[tuple[str, str]] = []
    for line in path.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        m = re.match(r"^([0-9a-f]{64})\s+\*?(.+)$", line)
        if not m:
            raise AssertionError(f"bad SHA256SUMS line: {line!r}")
        out.append((m.group(1), m.group(2)))
    return out


class BuildPackagesTests(BaseTest):
    def run_packages(
        self,
        stage: Path,
        out: Path,
        *,
        version: str = "2.8.3",
        arch: str = "x86_64",
        variant: str | None = None,
        extra: list[str] | None = None,
        positional: bool = False,
        env: dict[str, str] | None = None,
    ) -> subprocess.CompletedProcess:
        if positional:
            cmd = [str(BUILD_PACKAGES), str(stage), version, arch, str(out)]
            if extra:
                cmd.extend(extra)
        else:
            cmd = [
                str(BUILD_PACKAGES),
                "--stage",
                str(stage),
                "--version",
                version,
                "--arch",
                arch,
                "--out",
                str(out),
            ]
            if variant is not None:
                cmd += ["--variant", variant]
            if extra:
                cmd += extra
        return self.run_cmd(cmd, cwd=REPO_ROOT, env=env)

    def test_default_assemble_both_variants_checksums_and_sidecars(self) -> None:
        out = self.tmp / "out"
        default_stage = make_stage(
            self.tmp / "stage-default", variant="default", version="2.8.3"
        )
        proc = self.run_packages(default_stage, out, variant="default")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        deb = out / "voicego_2.8.3-1_amd64.deb"
        tar = out / "voicego-2.8.3-linux-amd64.tar.gz"
        self.assertTrue(deb.is_file() and tar.is_file())
        self.assertEqual(dpkg_field(deb, "Package"), "voicego")
        self.assertEqual(dpkg_field(deb, "Version"), "2.8.3-1")
        self.assertEqual(dpkg_field(deb, "Architecture"), "amd64")
        self.assertIn("voicego-upx", dpkg_field(deb, "Conflicts"))
        self.assertTrue(
            dpkg_field(deb, "Description").startswith(
                "SSIP-compatible speech server (speech-dispatcher protocol)"
            )
        )
        conffiles = dpkg_conffiles(deb, self.tmp / "debctrl")
        self.assertEqual(conffiles, sorted(conffiles))
        self.assertIn("/etc/voicego/voicego.toml", conffiles)
        self.assertIn("/etc/voicego/outputs/pipewire.toml", conffiles)

        top = "voicego-2.8.3-linux-amd64"
        members = _tar_members(tar)
        self.assertTrue(all(m == top or m.startswith(top + "/") for m in members), members[:5])
        for rel in (
            f"{top}/usr/bin/voicegod",
            f"{top}/usr/bin/voicego",
            f"{top}/usr/bin/voicego-plugin",
            f"{top}/usr/libexec/voicego/voicego-engine-espeak-ng",
            f"{top}/etc/voicego/voicego.toml",
            f"{top}/etc/voicego/outputs/pipewire.toml",
            f"{top}/usr/share/voicego/build-info.txt",
            f"{top}/usr/share/voicego/engines/espeak-ng/plugin.json",
            f"{top}/usr/share/doc/voicego/INSTALL.md",
            f"{top}/usr/share/doc/voicego/LICENSE",
            f"{top}/usr/share/doc/voicego/PLUGIN_CONTRACT.md",
            f"{top}/usr/share/doc/voicego/examples/README.md",
            f"{top}/usr/share/doc/voicego/orca",
            f"{top}/usr/share/voicego/examples/systemd/voicegod-socket.conf",
            f"{top}/install.sh",
            f"{top}/INSTALL.md",
            f"{top}/LICENSE",
        ):
            if rel.endswith("/orca"):
                self.assertTrue(any(m.startswith(rel + "/") for m in members), rel)
            else:
                self.assertIn(rel, members)
        self.assertFalse(any("/DEBIAN/" in m or m.endswith("/DEBIAN") for m in members))
        # install.sh is executable in the tarball.
        with tarfile.open(tar, "r:gz") as tf:
            m = tf.getmember(f"{top}/install.sh")
            self.assertTrue(m.mode & stat.S_IXUSR)

        sums = parse_sums(out / "SHA256SUMS")
        self.assertEqual(
            [name for _, name in sums],
            sorted(["voicego-2.8.3-linux-amd64.tar.gz", "voicego_2.8.3-1_amd64.deb"]),
        )
        for digest, name in sums:
            self.assertEqual(digest, _sha256(out / name))

        # Stale sidecars are refreshed; unrelated entries and variant outputs merge.
        (out / (tar.name + ".sha256")).write_text(
            "0" * 64 + f"  {tar.name}\n", encoding="utf-8"
        )
        old_asset = out / "voicego-2.7.0-linux-arm64.tar.gz"
        old_asset.write_bytes(b"older-arm64-release")
        (out / "SHA256SUMS").write_text(
            (out / "SHA256SUMS").read_text(encoding="utf-8")
            + f"{_sha256(old_asset)}  {old_asset.name}\n",
            encoding="utf-8",
        )
        upx_stage = make_stage(
            self.tmp / "stage-upx", variant="upx", version="2.8.3"
        )
        upx_tar_name = "voicego-2.8.3-linux-amd64-upx.tar.gz"
        (out / (upx_tar_name + ".sha256")).write_text(
            "f" * 64 + f"  {upx_tar_name}\n", encoding="utf-8"
        )
        proc = self.run_packages(upx_stage, out, variant="upx")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        # Rebuild default to refresh sidecar that existed before.
        proc = self.run_packages(default_stage, out, variant="default")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(
            (out / (tar.name + ".sha256")).read_text(encoding="utf-8").strip(),
            f"{_sha256(tar)}  {tar.name}",
        )
        sums = parse_sums(out / "SHA256SUMS")
        names = [name for _, name in sums]
        self.assertEqual(names, sorted(names))
        self.assertEqual(
            set(names),
            {
                "voicego-2.8.3-linux-amd64.tar.gz",
                "voicego_2.8.3-1_amd64.deb",
                "voicego-2.8.3-linux-amd64-upx.tar.gz",
                "voicego-upx_2.8.3-1_amd64.deb",
                "voicego-2.7.0-linux-arm64.tar.gz",
            },
        )
        self.assertEqual(len(names), len(set(names)))
        for digest, name in sums:
            self.assertEqual(digest, _sha256(out / name))
        self.assertEqual(
            (out / (upx_tar_name + ".sha256")).read_text(encoding="utf-8").strip(),
            f"{_sha256(out / upx_tar_name)}  {upx_tar_name}",
        )

    def test_upx_names_relations_description_and_top_dir(self) -> None:
        out = self.tmp / "out"
        stage = make_stage(self.tmp / "stage", variant="upx", version="2.8.3")
        proc = self.run_packages(stage, out, variant="upx")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        deb = out / "voicego-upx_2.8.3-1_amd64.deb"
        tar = out / "voicego-2.8.3-linux-amd64-upx.tar.gz"
        self.assertTrue(deb.is_file() and tar.is_file())
        self.assertFalse((out / "voicego_2.8.3-1_amd64.deb").exists())
        self.assertEqual(dpkg_field(deb, "Package"), "voicego-upx")
        self.assertEqual(dpkg_field(deb, "Version"), "2.8.3-1")
        self.assertEqual(dpkg_field(deb, "Architecture"), "amd64")
        for field in ("Provides", "Conflicts", "Replaces"):
            self.assertIn("voicego", dpkg_field(deb, field).split(","))
        desc = dpkg_field(deb, "Description")
        self.assertTrue(
            desc.startswith("SSIP-compatible speech server (UPX-packed variant)"),
            desc,
        )
        top = "voicego-2.8.3-linux-amd64-upx"
        members = _tar_members(tar)
        self.assertTrue(all(m == top or m.startswith(top + "/") for m in members), members[:5])
        self.assertIn(f"{top}/usr/bin/voicegod", members)
        self.assertIn(f"{top}/install.sh", members)

    def test_version_arch_alias_positional_and_deb_override(self) -> None:
        out = self.tmp / "out"
        stage = make_stage(
            self.tmp / "stage", variant="default", version="v2.9.0-beta.1"
        )
        proc = self.run_packages(
            stage, out, version="v2.9.0-beta.1", arch="arm64", positional=True
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        deb = out / "voicego_2.9.0-beta.1_arm64.deb"
        tar = out / "voicego-2.9.0-beta.1-linux-arm64.tar.gz"
        self.assertTrue(deb.is_file(), list(out.iterdir()))
        self.assertTrue(tar.is_file())
        self.assertEqual(dpkg_field(deb, "Version"), "2.9.0-beta.1")
        self.assertEqual(dpkg_field(deb, "Architecture"), "arm64")

        out2 = self.tmp / "out2"
        stage2 = make_stage(
            self.tmp / "stage2", variant="default", version="2.9.0"
        )
        proc = self.run_packages(
            stage2,
            out2,
            version="v2.9.0",
            arch="aarch64",
            extra=["--deb-version", "v2.9.0+ci7"],
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        deb2 = out2 / "voicego_2.9.0+ci7_arm64.deb"
        self.assertTrue(deb2.is_file(), list(out2.iterdir()))
        self.assertEqual(dpkg_field(deb2, "Version"), "2.9.0+ci7")

    def test_validation_and_build_info_cross_checks(self) -> None:
        out = self.tmp / "out"
        good = make_stage(self.tmp / "good", variant="default", version="2.8.3")

        def expect_fail(
            stage: Path,
            *extra: str,
            needle: str,
            variant: str = "default",
            version: str = "2.8.3",
            arch: str = "x86_64",
        ) -> None:
            proc = self.run_packages(
                stage,
                out,
                variant=variant,
                version=version,
                arch=arch,
                extra=list(extra),
            )
            self.assertNotEqual(proc.returncode, 0, proc.stdout)
            self.assertIn(needle, proc.stderr, proc.stderr)

        mismatch = make_stage(
            self.tmp / "mismatch", variant="default", version="2.8.3"
        )
        expect_fail(
            mismatch,
            needle="stage build-info variant=default does not match --variant upx",
            variant="upx",
        )
        upx_bad = make_stage(self.tmp / "upxbad", variant="upx", version="2.8.3")
        info = upx_bad / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8").replace("upx=1", "upx=0"),
            encoding="utf-8",
        )
        expect_fail(
            upx_bad,
            needle="upx=0 contradicts variant=upx",
            variant="upx",
        )
        def_bad = make_stage(self.tmp / "defbad", variant="default", version="2.8.3")
        info = def_bad / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8").replace("upx=0", "upx=1"),
            encoding="utf-8",
        )
        expect_fail(
            def_bad,
            needle="upx=1 contradicts variant=default",
            variant="default",
        )
        expect_fail(
            good,
            "--variant",
            "weird",
            needle="--variant must be default or upx",
            variant="weird",
        )
        expect_fail(
            good, needle="version contains unsupported characters", version="bad/ver"
        )
        # version "v" is empty after stripping; pass through positional to bypass CLI empty check.
        proc = self.run_cmd(
            [str(BUILD_PACKAGES), str(good), "v", "x86_64", str(out)],
            cwd=REPO_ROOT,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("empty version", proc.stderr)
        proc = self.run_cmd(
            [
                str(BUILD_PACKAGES),
                "--stage",
                str(good),
                "--version",
                "2.8.3",
                "--arch",
                "x86_64",
                "--out",
                str(out),
                "--deb-version",
                "notdigit",
            ],
            cwd=REPO_ROOT,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("invalid Debian version", proc.stderr)
        bad_arch = make_stage(self.tmp / "badarch", variant="default", version="2.8.3")
        proc = self.run_packages(bad_arch, out, arch="Weird/Arch")
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("invalid architecture", proc.stderr)

        no_engine = make_stage(
            self.tmp / "noengine", variant="default", version="2.8.3", omit=("engine",)
        )
        expect_fail(no_engine, needle="missing staged engine plugin(s): espeak-ng")
        # The allow-missing happy path also works with no engine dir at all;
        # see test_allow_missing_engines_absent_exec_dir.
        (no_engine / "usr" / "libexec" / "voicego").mkdir(parents=True, exist_ok=True)
        proc = self.run_packages(
            no_engine, out, extra=["--allow-missing-engines"], variant="default"
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("allowed by --allow-missing-engines", proc.stderr)
        self.assertTrue((out / "voicego_2.8.3-1_amd64.deb").is_file())

        no_voicegod = make_stage(
            self.tmp / "novg", variant="default", version="2.8.3", omit=("voicegod",)
        )
        expect_fail(no_voicegod, needle="missing staged binary")

        # Legacy build-info without variant= is accepted for the default variant.
        legacy = make_stage(
            self.tmp / "legacy",
            variant="default",
            version="2.8.3",
            legacy=True,
        )
        legacy_out = self.tmp / "legacy-out"
        proc = self.run_packages(legacy, legacy_out, variant="default")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertTrue((legacy_out / "voicego_2.8.3-1_amd64.deb").is_file())


    def test_allow_missing_engines_absent_exec_dir(self) -> None:
        """Regression: allow-missing must succeed when usr/libexec/voicego is absent.

        packaging/build_packages.sh previously ran `find` on that directory
        without an existence guard under `set -e`; a stage with no engine
        plugin binary at all also has no engine directory, so
        --allow-missing-engines failed in the case it targets.
        """
        no_engine = make_stage(
            self.tmp / "noengine-defect",
            variant="default",
            version="2.8.3",
            omit=("engine",),
        )
        self.assertFalse((no_engine / "usr" / "libexec" / "voicego").exists())
        out = self.tmp / "defect-out"
        proc = self.run_packages(
            no_engine, out, extra=["--allow-missing-engines"], variant="default"
        )
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("allowed by --allow-missing-engines", proc.stderr)


# ---------------------------------------------------------------------------
# 5. build_arch_pkg.sh with stubbed makepkg/pacman
# ---------------------------------------------------------------------------


def _write_arch_stubs(bin_dir: Path, *, state: Path, payload: Path) -> None:
    _write_exec(
        bin_dir / "makepkg",
        """#!/bin/bash
set -euo pipefail
pkgname="$(sed -n 's/^pkgname=//p' PKGBUILD | head -n1)"
pkgver="$(sed -n 's/^pkgver=//p' PKGBUILD | head -n1)"
pkgrel="$(sed -n 's/^pkgrel=//p' PKGBUILD | head -n1)"
pkgarch="$(sed -n "s/^arch=('\\([^']*\\)').*/\\1/p" PKGBUILD | head -n1)"
provides="$(sed -n "s/^provides=('\\([^']*\\)').*/\\1/p" PKGBUILD | head -n1 || true)"
conflicts="$(sed -n "s/^conflicts=('\\([^']*\\)').*/\\1/p" PKGBUILD | head -n1 || true)"
name="${pkgname}-${pkgver}-${pkgrel}-${pkgarch}.pkg.tar.zst"
if [ -n "${MAKEPKG_WRONG_NAME:-}" ]; then name="${MAKEPKG_WRONG_NAME}"; fi
printf 'fake-arch-package\n' > "$name"
if [ -n "${MAKEPKG_CAPTURE:-}" ]; then
    cp PKGBUILD "${MAKEPKG_CAPTURE}/PKGBUILD"
fi
if [ -n "${MAKEPKG_STATE:-}" ]; then
    printf 'name=%s\nversion=%s-%s\narch=%s\nprovides=%s\nconflicts=%s\n' \
        "${pkgname}" "${pkgver}" "${pkgrel}" "${pkgarch}" "${provides}" "${conflicts}" > "${MAKEPKG_STATE}"
fi
""",
    )
    _write_exec(
        bin_dir / "pacman",
        """#!/bin/bash
set -euo pipefail
state="${PACMAN_STATE:?}"
get() { sed -n "s/^$1=//p" "${state}" | tail -n1; }
if [ "${1:-}" = "-Qip" ]; then
    name="${PACMAN_OVERRIDE_NAME-$(get name)}"
    version="${PACMAN_OVERRIDE_VERSION-$(get version)}"
    arch="${PACMAN_OVERRIDE_ARCH-$(get arch)}"
    provides="${PACMAN_OVERRIDE_PROVIDES-$(get provides)}"
    conflicts="${PACMAN_OVERRIDE_CONFLICTS-$(get conflicts)}"
    printf 'Name            : %s\nVersion         : %s\nArchitecture    : %s\nProvides        : %s\nConflicts With  : %s\n' \
        "${name}" "${version}" "${arch}" "${provides}" "${conflicts}"
    exit 0
fi
if [ "${1:-}" = "-Qlp" ]; then
    payload="${PACMAN_PAYLOAD:?}"
    (
        cd "${payload}"
        find usr etc -type f -print | LC_ALL=C sort
        if [ -f usr/share/doc/voicego/LICENSE ]; then
            printf '%s\n' usr/share/licenses/voicego/LICENSE
            printf '%s\n' usr/share/licenses/voicego/copyright
        fi
    ) | sed 's|^|fake /|' | {
        if [ -n "${PACMAN_OMIT_PATH:-}" ]; then
            awk -v drop="/${PACMAN_OMIT_PATH}" '$2 != drop'
        else
            cat
        fi
    }
    exit 0
fi
exit 1
""",
    )


class ArchPackageTests(BaseTest):
    def _setup(self, name: str = "case") -> tuple[Path, Path, Path, Path, Path]:
        bin_dir = self.tmp / f"{name}-bin"
        bin_dir.mkdir()
        work = self.tmp / f"{name}-work"
        out = self.tmp / f"{name}-out"
        capture = self.tmp / f"{name}-capture"
        capture.mkdir()
        state = capture / "state.txt"
        payload = work / "pkgbuild" / "payload"
        _write_arch_stubs(bin_dir, state=state, payload=payload)
        return bin_dir, work, out, capture, state

    def run_arch(
        self,
        bin_dir: Path,
        work: Path,
        out: Path,
        *,
        stage: Path | None = None,
        tarball: Path | None = None,
        version: str = "2.8.3",
        arch: str = "x86_64",
        variant: str = "default",
        extra: list[str] | None = None,
        env: dict[str, str] | None = None,
        skip_smoke: bool = True,
    ) -> subprocess.CompletedProcess:
        cmd = [str(BUILD_ARCH)]
        if stage is not None:
            cmd += ["--stage", str(stage)]
        if tarball is not None:
            cmd += ["--tarball", str(tarball)]
        cmd += [
            "--version",
            version,
            "--arch",
            arch,
            "--variant",
            variant,
            "--out",
            str(out),
            "--work",
            str(work),
        ]
        if skip_smoke:
            cmd.append("--skip-smoke")
        if extra:
            cmd += extra
        full_env = {
            "PATH": f"{bin_dir}:{os.environ.get('PATH', '/usr/bin:/bin')}",
            "PACMAN_STATE": str(self.tmp / "dummy-state"),
            "PACMAN_PAYLOAD": str(work / "pkgbuild" / "payload"),
            "MAKEPKG_STATE": str(self.tmp / "dummy-state"),
            "MAKEPKG_CAPTURE": str(self.tmp / "no-capture"),
        }
        if env:
            full_env.update(env)
        if "PACMAN_STATE" not in (env or {}):
            full_env["PACMAN_STATE"] = full_env.get("MAKEPKG_STATE", str(self.tmp / "dummy-state"))
        return self.run_cmd(cmd, env=full_env, cwd=REPO_ROOT, timeout=120)

    def test_default_stage_pkgbuild_metadata_checksums(self) -> None:
        bin_dir, work, out, capture, state = self._setup("default")
        stage = make_stage(
            self.tmp / "stage-default", variant="default", version="2.8.3", full=True
        )
        proc = self.run_arch(
            bin_dir,
            work,
            out,
            stage=stage,
            extra=["--require-plugin"],
            env={"MAKEPKG_STATE": str(state), "MAKEPKG_CAPTURE": str(capture)},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        pkg = out / "voicego-2.8.3-1-x86_64.pkg.tar.zst"
        self.assertTrue(pkg.is_file(), list(out.iterdir()))
        self.assertTrue((out / (pkg.name + ".sha256")).is_file())
        sums = parse_sums(out / "SHA256SUMS")
        self.assertEqual([n for _, n in sums], [pkg.name])
        self.assertEqual(sums[0][0], _sha256(pkg))
        self.assertEqual(
            (out / (pkg.name + ".sha256")).read_text(encoding="utf-8").strip(),
            f"{_sha256(pkg)}  {pkg.name}",
        )
        pkgbuild = (capture / "PKGBUILD").read_text(encoding="utf-8")
        self.assertIn("pkgname=voicego\n", pkgbuild)
        self.assertIn("pkgver=2.8.3\n", pkgbuild)
        self.assertIn("pkgrel=1\n", pkgbuild)
        self.assertIn("arch=('x86_64')", pkgbuild)
        self.assertIn("Parallel SSIP-compatible speech server (speech-dispatcher protocol)", pkgbuild)
        self.assertIn("conflicts=('voicego-upx')", pkgbuild)
        self.assertNotIn("provides=('voicego')", pkgbuild)
        for rel in (
            "etc/voicego/voicego.toml",
            "etc/voicego/engines/espeak-ng.toml",
            "etc/voicego/outputs/pipewire.toml",
            "etc/voicego/outputs/alsa.toml",
        ):
            self.assertIn(f"'{rel}'", pkgbuild)
        self.assertNotRegex(pkgbuild, r"@[A-Z_]+@")
        self.assertTrue((work / "pkgbuild" / "voicego.install").is_file())

    def test_upx_tarball_checksum_base_and_plugin_contract(self) -> None:
        bin_dir, work, out, capture, state = self._setup("upx")
        stage_parent = self.tmp / "tar-src"
        top = "voicego-2.9.0-rc.1-linux-amd64-upx"
        stage = make_stage(
            stage_parent / top, variant="upx", version="2.9.0-rc.1", full=True
        )
        tar = tar_from_stage(stage, self.tmp / "voicego-2.9.0-rc.1-linux-amd64-upx.tar.gz", top)
        base = self.tmp / "base-SHA256SUMS"
        base.write_text(
            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  voicego-2.8.0-1-x86_64.pkg.tar.zst\n"
            "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  voicego-upx-2.9.0.rc.1-2-x86_64.pkg.tar.zst\n",
            encoding="utf-8",
        )
        proc = self.run_arch(
            bin_dir,
            work,
            out,
            tarball=tar,
            version="voicego-v2.9.0-rc.1",
            variant="upx",
            extra=[
                "--require-plugin",
                "--pkgrel",
                "2",
                "--checksum-base",
                str(base),
            ],
            env={"MAKEPKG_STATE": str(state), "MAKEPKG_CAPTURE": str(capture)},
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        pkg = out / "voicego-upx-2.9.0.rc.1-2-x86_64.pkg.tar.zst"
        self.assertTrue(pkg.is_file(), list(out.iterdir()))
        pkgbuild = (capture / "PKGBUILD").read_text(encoding="utf-8")
        self.assertIn("pkgname=voicego-upx\n", pkgbuild)
        self.assertIn("pkgver=2.9.0.rc.1\n", pkgbuild)
        self.assertIn("pkgrel=2\n", pkgbuild)
        self.assertIn("Parallel SSIP-compatible speech server (UPX-packed variant)", pkgbuild)
        self.assertIn("provides=('voicego')", pkgbuild)
        self.assertIn("conflicts=('voicego')", pkgbuild)
        self.assertNotIn("conflicts=('voicego-upx')", pkgbuild)
        sums = parse_sums(out / "SHA256SUMS")
        self.assertEqual(
            [n for _, n in sums],
            [
                "voicego-2.8.0-1-x86_64.pkg.tar.zst",
                pkg.name,
            ],
        )
        self.assertEqual(sums[0][0], "a" * 64)
        self.assertEqual(sums[1][0], _sha256(pkg))

    def test_legacy_and_variant_validation_failures(self) -> None:
        bin_dir, work, out, capture, state = self._setup("bad")
        base_stage = make_stage(
            self.tmp / "base", variant="default", version="2.8.3", full=True
        )
        env = {"MAKEPKG_STATE": str(state), "MAKEPKG_CAPTURE": str(capture)}

        def expect_fail(
            *,
            stage: Path | None = None,
            tarball: Path | None = None,
            version: str = "2.8.3",
            variant: str = "default",
            arch: str = "x86_64",
            extra: list[str] | None = None,
            env_extra: dict[str, str] | None = None,
            needle: str,
        ) -> None:
            e = dict(env)
            if env_extra:
                e.update(env_extra)
            proc = self.run_arch(
                bin_dir,
                work,
                out,
                stage=stage,
                tarball=tarball,
                version=version,
                variant=variant,
                arch=arch,
                extra=extra,
                env=e,
            )
            self.assertNotEqual(proc.returncode, 0, proc.stdout)
            self.assertIn(needle, proc.stderr, proc.stderr)

        # variant/build-info contradictions
        upx_stage = make_stage(
            self.tmp / "upxstage", variant="upx", version="2.8.3", full=True
        )
        expect_fail(
            stage=upx_stage,
            variant="default",
            needle="build-info.txt variant=upx does not match --variant default",
        )
        expect_fail(
            stage=base_stage,
            variant="upx",
            needle="build-info.txt variant=default does not match --variant upx",
        )
        legacy = make_stage(
            self.tmp / "legacy",
            variant="default",
            version="2.8.3",
            full=True,
            legacy=True,
        )
        expect_fail(
            stage=legacy,
            variant="upx",
            needle="build-info.txt has no variant= line but --variant upx was requested",
        )
        # legacy default is accepted (warning)
        legacy_out = self.tmp / "legacy-out"
        proc = self.run_arch(
            bin_dir,
            self.tmp / "legacy-work",
            legacy_out,
            stage=legacy,
            variant="default",
            env=env,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("legacy payload; treating as default", proc.stderr)

        upx_bad = make_stage(
            self.tmp / "upxbad", variant="upx", version="2.8.3", full=True
        )
        info = upx_bad / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8").replace("upx=1", "upx=0"),
            encoding="utf-8",
        )
        expect_fail(
            stage=upx_bad,
            variant="upx",
            needle="build-info.txt upx=0 contradicts variant=upx",
        )
        def_bad = make_stage(
            self.tmp / "defbad", variant="default", version="2.8.3", full=True
        )
        info = def_bad / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8").replace("upx=0", "upx=1"),
            encoding="utf-8",
        )
        expect_fail(
            stage=def_bad,
            variant="default",
            needle="build-info.txt upx=1 contradicts variant=default",
        )

        # tarball top dir must match variant and version
        wrong_top_parent = self.tmp / "wrong-top-src"
        wrong_top = "voicego-2.8.3-linux-amd64"
        wrong_stage = make_stage(
            wrong_top_parent / wrong_top,
            variant="default",
            version="2.8.3",
            full=True,
        )
        wrong_tar = tar_from_stage(
            wrong_stage, self.tmp / "wrong-top.tar.gz", wrong_top
        )
        expect_fail(
            tarball=wrong_tar,
            variant="upx",
            needle="unexpected tarball top directory 'voicego-2.8.3-linux-amd64' (expected 'voicego-2.8.3-linux-amd64-upx' for variant=upx)",
        )

        expect_fail(
            stage=base_stage,
            version="2.8.3",
            arch="mips",
            needle="unsupported --arch 'mips'",
        )
        expect_fail(
            stage=base_stage,
            version="2.8.3",
            arch="x86_64",
            extra=["--pkgrel", "0"],
            needle="invalid --pkgrel '0'",
        )
        expect_fail(
            stage=base_stage,
            version="bad/ver",
            needle="version contains unsupported characters",
        )
        expect_fail(
            stage=base_stage,
            version="-bad",
            needle="cannot map version",
        )
        expect_fail(
            stage=base_stage,
            extra=["--pkgrel"],
            needle="--pkgrel needs a value",
        )
        proc = self.run_cmd([str(BUILD_ARCH), "--help"], cwd=REPO_ROOT)
        self.assertEqual(proc.returncode, 0)
        proc = self.run_cmd(
            [
                str(BUILD_ARCH),
                "--stage",
                str(base_stage),
                "--tarball",
                str(wrong_tar),
                "--version",
                "2.8.3",
                "--out",
                str(out),
            ],
            cwd=REPO_ROOT,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("mutually exclusive", proc.stderr)

    def test_engine_plugin_and_pacman_assertion_failures(self) -> None:
        bin_dir, work, out, capture, state = self._setup("neg")
        env = {"MAKEPKG_STATE": str(state), "MAKEPKG_CAPTURE": str(capture)}

        def run_with(
            stage: Path | None,
            *,
            variant: str = "default",
            extra: list[str] | None = None,
            env_extra: dict[str, str] | None = None,
            version: str = "2.8.3",
        ) -> subprocess.CompletedProcess:
            e = dict(env)
            if env_extra:
                e.update(env_extra)
            return self.run_arch(
                bin_dir,
                work,
                out,
                stage=stage,
                version=version,
                variant=variant,
                extra=extra,
                env=e,
            )

        no_engine = make_stage(
            self.tmp / "noengine", variant="default", version="2.8.3", full=True, omit=("engine",)
        )
        proc = run_with(no_engine)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("missing engine plugin(s): espeak-ng", proc.stderr)
        proc = run_with(no_engine, extra=["--allow-missing-engines"])
        self.assertEqual(proc.returncode, 0, proc.stderr)

        no_plugin = make_stage(
            self.tmp / "noplugin",
            variant="default",
            version="2.8.3",
            full=True,
            omit=("plugin",),
        )
        proc = run_with(no_plugin, extra=["--require-plugin"])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("payload missing usr/bin/voicego-plugin", proc.stderr)
        proc = run_with(no_plugin)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("package will ship without the plugin developer CLI", proc.stderr)

        no_cli = make_stage(
            self.tmp / "nocli",
            variant="default",
            version="2.8.3",
            full=True,
            omit=("voicego",),
        )
        proc = run_with(no_cli, extra=["--require-plugin"])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("payload missing usr/bin/voicego CLI", proc.stderr)

        stage = make_stage(
            self.tmp / "good", variant="default", version="2.8.3", full=True
        )

        no_meta = make_stage(
            self.tmp / "nometa",
            variant="default",
            version="2.8.3",
            full=True,
            omit=("metadata",),
        )
        # overlay_full() re-adds core metadata, so remove it after the overlay.
        (no_meta / "usr" / "share" / "voicego" / "engines" / "espeak-ng" / "plugin.json").unlink()
        proc = run_with(no_meta, extra=["--require-plugin"])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("payload missing usr/share/voicego/engines/espeak-ng/plugin.json", proc.stderr)

        proc = run_with(
            stage,
            env_extra={"MAKEPKG_WRONG_NAME": "voicego-wrong-2.8.3-1-x86_64.pkg.tar.zst"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(
            "unexpected package filename 'voicego-wrong-2.8.3-1-x86_64.pkg.tar.zst'",
            proc.stderr,
        )

        proc = run_with(stage, env_extra={"PACMAN_OVERRIDE_PROVIDES": "wrong"})
        # default variant ignores Provides; test the default Conflicts path instead
        self.assertEqual(proc.returncode, 0, proc.stderr)
        upx_stage = make_stage(
            self.tmp / "upxstage2", variant="upx", version="2.8.3", full=True
        )
        proc = run_with(
            upx_stage,
            variant="upx",
            env_extra={"PACMAN_OVERRIDE_PROVIDES": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego-upx package must Provides: voicego", proc.stderr)
        proc = run_with(
            upx_stage,
            variant="upx",
            env_extra={"PACMAN_OVERRIDE_CONFLICTS": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego-upx package must Conflicts With: voicego", proc.stderr)
        proc = run_with(
            stage,
            env_extra={"PACMAN_OVERRIDE_CONFLICTS": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego package must Conflicts With: voicego-upx", proc.stderr)
        proc = run_with(stage, env_extra={"PACMAN_OMIT_PATH": "usr/share/licenses/voicego/LICENSE"})
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("package file list missing /usr/share/licenses/voicego/LICENSE", proc.stderr)

        proc = run_with(
            stage,
            env_extra={"PACMAN_OVERRIDE_VERSION": "9.9.9-1"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("package Version '9.9.9-1' != '2.8.3-1'", proc.stderr)

        if os.geteuid() != 0:
            proc = self.run_arch(
                bin_dir,
                work,
                out,
                stage=stage,
                skip_smoke=False,
                env=env,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("smoke test requires root", proc.stderr)


# ---------------------------------------------------------------------------
# 5b. build_rpm_pkg.sh with stubbed rpmbuild/rpm
# ---------------------------------------------------------------------------


def _write_rpm_stubs(bin_dir: Path, *, state: Path, payload: Path) -> None:
    _write_exec(
        bin_dir / "rpmbuild",
        """#!/bin/bash
set -euo pipefail
spec=""
topdir=""
prev=""
for a in "$@"; do
    if [ "${prev}" = "--define" ]; then
        case "${a}" in
            _topdir*) topdir="${a#_topdir }" ;;
        esac
    fi
    case "${a}" in
        *.spec) spec="${a}" ;;
    esac
    prev="${a}"
done
[ -n "${spec}" ] && [ -f "${spec}" ] || { echo "stub rpmbuild: spec not found" >&2; exit 1; }
[ -n "${topdir}" ] || topdir="$(cd "$(dirname "${spec}")/.." && pwd)"
get() { sed -n "s/^$1:[[:space:]]*//p" "${spec}" | head -n1; }
name="$(get Name)"
version="$(get Version)"
release="$(get Release)"
arch="$(get BuildArch)"
summary="$(get Summary)"
expand() { sed -e "s/%{version}/${version}/g" -e "s/%{release}/${release}/g"; }
provides="$(sed -n 's/^Provides:[[:space:]]*//p' "${spec}" | expand | paste -sd, -)"
conflicts="$(sed -n 's/^Conflicts:[[:space:]]*//p' "${spec}" | expand | paste -sd, -)"
obsoletes="$(sed -n 's/^Obsoletes:[[:space:]]*//p' "${spec}" | expand | paste -sd, -)"
outname="${name}-${version}-${release}.${arch}.rpm"
if [ -n "${RPMBUILD_WRONG_NAME:-}" ]; then outname="${RPMBUILD_WRONG_NAME}"; fi
mkdir -p "${topdir}/RPMS/${arch}"
printf 'fake-rpm-package\n' > "${topdir}/RPMS/${arch}/${outname}"
if [ -n "${RPMBUILD_CAPTURE:-}" ]; then
    cp "${spec}" "${RPMBUILD_CAPTURE}/voicego.spec"
fi
if [ -n "${RPMBUILD_STATE:-}" ]; then
    printf 'name=%s\nversion=%s\nrelease=%s\narch=%s\nsummary=%s\nprovides=%s\nconflicts=%s\nobsoletes=%s\n' \
        "${name}" "${version}" "${release}" "${arch}" "${summary}" "${provides}" "${conflicts}" "${obsoletes}" > "${RPMBUILD_STATE}"
fi
""",
    )
    _write_exec(
        bin_dir / "rpm",
        """#!/bin/bash
set -euo pipefail
state="${RPM_STATE:?}"
get() { sed -n "s/^$1=//p" "${state}" | tail -n1; }
payload="${RPM_PAYLOAD:?}"
name="${RPM_OVERRIDE_NAME-$(get name)}"
version="${RPM_OVERRIDE_VERSION-$(get version)}"
release="${RPM_OVERRIDE_RELEASE-$(get release)}"
arch="${RPM_OVERRIDE_ARCH-$(get arch)}"
summary="${RPM_OVERRIDE_SUMMARY-$(get summary)}"
provides="${RPM_OVERRIDE_PROVIDES-$(get provides)}"
conflicts="${RPM_OVERRIDE_CONFLICTS-$(get conflicts)}"
obsoletes="${RPM_OVERRIDE_OBSOLETES-$(get obsoletes)}"
if [ "${1:-}" = "-qp" ] && [ "${2:-}" = "--qf" ]; then
    printf '%s' "$3" | sed \
        -e "s/%{NAME}/${name}/g" \
        -e "s/%{VERSION}/${version}/g" \
        -e "s/%{RELEASE}/${release}/g" \
        -e "s/%{ARCH}/${arch}/g" \
        -e "s/%{SUMMARY}/${summary}/g"
    exit 0
fi
if [ "${1:-}" = "-qp" ] && [ "${2:-}" = "--provides" ]; then
    if [ -n "${provides}" ]; then printf '%s\n' "${provides}" | tr ',' '\n'; fi
    exit 0
fi
if [ "${1:-}" = "-qp" ] && [ "${2:-}" = "--conflicts" ]; then
    if [ -n "${conflicts}" ]; then printf '%s\n' "${conflicts}" | tr ',' '\n'; fi
    exit 0
fi
if [ "${1:-}" = "-qp" ] && [ "${2:-}" = "--obsoletes" ]; then
    if [ -n "${obsoletes}" ]; then printf '%s\n' "${obsoletes}" | tr ',' '\n'; fi
    exit 0
fi
if [ "${1:-}" = "-qlp" ]; then
    (cd "${payload}" && find usr etc -type f -print | LC_ALL=C sort) | sed 's|^|/|' | {
        if [ -n "${RPM_OMIT_PATH:-}" ]; then
            awk -v drop="/${RPM_OMIT_PATH}" '$0 != drop'
        else
            cat
        fi
    }
    exit 0
fi
if [ "${1:-}" = "-qcp" ]; then
    (cd "${payload}" && find etc/voicego -type f -print | LC_ALL=C sort) | sed 's|^|/|' | {
        if [ -n "${RPM_OMIT_CONFIG:-}" ]; then
            awk -v drop="/${RPM_OMIT_CONFIG}" '$0 != drop'
        else
            cat
        fi
    }
    exit 0
fi
exit 1
""",
    )


class RpmPackageTests(BaseTest):
    def _setup(self, name: str = "case") -> tuple[Path, Path, Path, Path, Path]:
        bin_dir = self.tmp / f"{name}-bin"
        bin_dir.mkdir()
        work = self.tmp / f"{name}-work"
        out = self.tmp / f"{name}-out"
        capture = self.tmp / f"{name}-capture"
        capture.mkdir()
        state = capture / "state.txt"
        payload = work / "rpmbuild" / "SOURCES" / "payload"
        _write_rpm_stubs(bin_dir, state=state, payload=payload)
        return bin_dir, work, out, capture, state

    def run_rpm(
        self,
        bin_dir: Path,
        work: Path,
        out: Path,
        *,
        stage: Path | None = None,
        tarball: Path | None = None,
        version: str = "2.8.3",
        arch: str = "x86_64",
        variant: str = "default",
        extra: list[str] | None = None,
        env: dict[str, str] | None = None,
        skip_smoke: bool = True,
    ) -> subprocess.CompletedProcess:
        cmd = [str(BUILD_RPM)]
        if stage is not None:
            cmd += ["--stage", str(stage)]
        if tarball is not None:
            cmd += ["--tarball", str(tarball)]
        cmd += [
            "--version",
            version,
            "--arch",
            arch,
            "--variant",
            variant,
            "--out",
            str(out),
            "--work",
            str(work),
        ]
        if skip_smoke:
            cmd.append("--skip-smoke")
        if extra:
            cmd += extra
        full_env = {
            "PATH": f"{bin_dir}:{os.environ.get('PATH', '/usr/bin:/bin')}",
            "RPMBUILD_STATE": str(self.tmp / "dummy-state"),
            "RPMBUILD_CAPTURE": str(self.tmp / "no-capture"),
            "RPM_STATE": str(self.tmp / "dummy-state"),
            "RPM_PAYLOAD": str(work / "rpmbuild" / "SOURCES" / "payload"),
            "SOURCE_DATE_EPOCH": "1766707200",
        }
        if env:
            full_env.update(env)
        return self.run_cmd(cmd, env=full_env, cwd=REPO_ROOT, timeout=120)

    def test_default_stage_spec_metadata_checksums(self) -> None:
        bin_dir, work, out, capture, state = self._setup("default")
        stage = make_stage(
            self.tmp / "stage-default", variant="default", version="2.8.3", full=True
        )
        proc = self.run_rpm(
            bin_dir,
            work,
            out,
            stage=stage,
            extra=["--require-plugin"],
            env={
                "RPMBUILD_STATE": str(state),
                "RPMBUILD_CAPTURE": str(capture),
                "RPM_STATE": str(state),
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        pkg = out / "voicego-2.8.3-1.x86_64.rpm"
        self.assertTrue(pkg.is_file(), list(out.iterdir()))
        self.assertTrue((out / (pkg.name + ".sha256")).is_file())
        sums = parse_sums(out / "SHA256SUMS")
        self.assertEqual([n for _, n in sums], [pkg.name])
        self.assertEqual(sums[0][0], _sha256(pkg))
        self.assertEqual(
            (out / (pkg.name + ".sha256")).read_text(encoding="utf-8").strip(),
            f"{_sha256(pkg)}  {pkg.name}",
        )
        spec = (capture / "voicego.spec").read_text(encoding="utf-8")
        self.assertIn("Name: voicego\n", spec)
        self.assertIn("Version: 2.8.3\n", spec)
        self.assertIn("Release: 1\n", spec)
        self.assertIn("BuildArch: x86_64\n", spec)
        self.assertIn(
            "Summary: SSIP-compatible speech server (speech-dispatcher protocol)\n",
            spec,
        )
        self.assertIn("Conflicts: voicego-upx\n", spec)
        self.assertNotIn("\nProvides: voicego", spec)
        self.assertIn("Requires: glibc >= 2.34\n", spec)
        self.assertIn("%global debug_package %{nil}", spec)
        self.assertIn("%global __os_install_post %{nil}", spec)
        self.assertIn("%define _rpmformat 4", spec)
        self.assertIn("%define _binary_payload w2.xzdio", spec)
        self.assertIn("%config(noreplace) /etc/voicego/voicego.toml", spec)
        self.assertIn(
            "%config(noreplace) /etc/voicego/outputs/pipewire.toml", spec
        )
        for d in (
            "%dir /etc/voicego",
            "%dir /usr/libexec/voicego",
            "%dir /usr/share/voicego",
            "%dir /usr/share/doc/voicego",
        ):
            self.assertIn(d, spec)
        self.assertNotIn("%dir /etc\n", spec)
        self.assertNotIn("%dir /usr/lib/systemd/user\n", spec)
        self.assertNotRegex(spec, r"@[A-Z_]+@")
        self.assertTrue((work / "rpmbuild" / "SOURCES" / "payload" / "usr" / "bin" / "voicegod").is_file())

    def test_smoke_overrides_container_nodocs_and_checks_all_files(self) -> None:
        script = BUILD_RPM.read_text(encoding="utf-8")
        self.assertIn("--setopt=tsflags=", script)
        self.assertIn(
            'done < <(cd "${PAYLOAD}" && find usr etc -type f -print | LC_ALL=C sort)',
            script,
        )
        self.assertIn('die "installed layout missing /${f}"', script)
        self.assertIn(
            "The official Fedora container image sets `tsflags=nodocs`", script
        )

    def test_upx_tarball_checksum_base_and_plugin_contract(self) -> None:
        bin_dir, work, out, capture, state = self._setup("upx")
        top = "voicego-2.9.0-rc1-linux-amd64-upx"
        stage = make_stage(
            self.tmp / "tar-src" / top,
            variant="upx",
            version="2.9.0-rc1",
            packed=True,
            full=True,
        )
        tar = tar_from_stage(
            stage, self.tmp / "voicego-2.9.0-rc1-linux-amd64-upx.tar.gz", top
        )
        base = self.tmp / "base-SHA256SUMS"
        base.write_text(
            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  voicego-2.8.0-1-x86_64.rpm\n"
            "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  voicego-upx-2.9.0.rc1-2.x86_64.rpm\n",
            encoding="utf-8",
        )
        proc = self.run_rpm(
            bin_dir,
            work,
            out,
            tarball=tar,
            version="voicego-v2.9.0-rc1",
            variant="upx",
            extra=[
                "--require-plugin",
                "--release",
                "2",
                "--checksum-base",
                str(base),
            ],
            env={
                "RPMBUILD_STATE": str(state),
                "RPMBUILD_CAPTURE": str(capture),
                "RPM_STATE": str(state),
            },
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        pkg = out / "voicego-upx-2.9.0.rc1-2.x86_64.rpm"
        self.assertTrue(pkg.is_file(), list(out.iterdir()))
        spec = (capture / "voicego.spec").read_text(encoding="utf-8")
        self.assertIn("Name: voicego-upx\n", spec)
        self.assertIn("Version: 2.9.0.rc1\n", spec)
        self.assertIn("Release: 2\n", spec)
        self.assertIn(
            "Summary: SSIP-compatible speech server (UPX-packed variant)\n", spec
        )
        self.assertIn("Provides: voicego = %{version}-%{release}\n", spec)
        self.assertIn("Conflicts: voicego\n", spec)
        self.assertIn("Obsoletes: voicego <= %{version}-%{release}\n", spec)
        self.assertNotIn("Conflicts: voicego-upx", spec)
        sums = parse_sums(out / "SHA256SUMS")
        self.assertEqual(
            [n for _, n in sums],
            [
                "voicego-2.8.0-1-x86_64.rpm",
                pkg.name,
            ],
        )
        self.assertEqual(sums[0][0], "a" * 64)
        self.assertEqual(sums[1][0], _sha256(pkg))

    def test_version_arch_and_validation_failures(self) -> None:
        bin_dir, work, out, capture, state = self._setup("bad")
        base_stage = make_stage(
            self.tmp / "base", variant="default", version="2.8.3", full=True
        )
        env = {
            "RPMBUILD_STATE": str(state),
            "RPMBUILD_CAPTURE": str(capture),
            "RPM_STATE": str(state),
        }

        def expect_fail(
            *,
            stage: Path | None = None,
            tarball: Path | None = None,
            version: str = "2.8.3",
            variant: str = "default",
            arch: str = "x86_64",
            extra: list[str] | None = None,
            env_extra: dict[str, str] | None = None,
            needle: str,
        ) -> None:
            e = dict(env)
            if env_extra:
                e.update(env_extra)
            proc = self.run_rpm(
                bin_dir,
                work,
                out,
                stage=stage,
                tarball=tarball,
                version=version,
                arch=arch,
                variant=variant,
                extra=extra,
                env=e,
            )
            self.assertNotEqual(proc.returncode, 0, proc.stdout)
            self.assertIn(needle, proc.stderr, proc.stderr)

        upx_stage = make_stage(
            self.tmp / "upxstage", variant="upx", version="2.8.3", full=True
        )
        expect_fail(
            stage=upx_stage,
            variant="default",
            needle="build-info.txt variant=upx does not match --variant default",
        )
        expect_fail(
            stage=base_stage,
            variant="upx",
            needle="build-info.txt variant=default does not match --variant upx",
        )
        legacy = make_stage(
            self.tmp / "legacy",
            variant="default",
            version="2.8.3",
            full=True,
            legacy=True,
        )
        expect_fail(
            stage=legacy,
            variant="upx",
            needle="build-info.txt has no variant= line but --variant upx was requested",
        )
        legacy_out = self.tmp / "legacy-out"
        proc = self.run_rpm(
            bin_dir,
            self.tmp / "legacy-work",
            legacy_out,
            stage=legacy,
            variant="default",
            env=env,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("legacy payload; treating as default", proc.stderr)

        upx_bad = make_stage(
            self.tmp / "upxbad", variant="upx", version="2.8.3", full=True
        )
        info = upx_bad / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8").replace("upx=1", "upx=0"),
            encoding="utf-8",
        )
        expect_fail(
            stage=upx_bad,
            variant="upx",
            needle="build-info.txt upx=0 contradicts variant=upx",
        )
        def_bad = make_stage(
            self.tmp / "defbad", variant="default", version="2.8.3", full=True
        )
        info = def_bad / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8").replace("upx=0", "upx=1"),
            encoding="utf-8",
        )
        expect_fail(
            stage=def_bad,
            variant="default",
            needle="build-info.txt upx=1 contradicts variant=default",
        )

        wrong_top_parent = self.tmp / "wrong-top-src"
        wrong_top = "voicego-2.8.3-linux-amd64"
        wrong_stage = make_stage(
            wrong_top_parent / wrong_top,
            variant="default",
            version="2.8.3",
            full=True,
        )
        wrong_tar = tar_from_stage(
            wrong_stage, self.tmp / "wrong-top.tar.gz", wrong_top
        )
        expect_fail(
            tarball=wrong_tar,
            variant="upx",
            needle="unexpected tarball top directory 'voicego-2.8.3-linux-amd64' (expected 'voicego-2.8.3-linux-amd64-upx' for variant=upx)",
        )

        expect_fail(
            stage=base_stage,
            version="2.8.3",
            arch="mips",
            needle="unsupported --arch 'mips'",
        )
        expect_fail(
            stage=base_stage,
            version="2.8.3",
            arch="x86_64",
            extra=["--release", "0"],
            needle="invalid --release '0'",
        )
        expect_fail(
            stage=base_stage,
            version="bad/ver",
            needle="version contains unsupported characters",
        )
        expect_fail(
            stage=base_stage,
            version="-bad",
            needle="cannot map version",
        )
        expect_fail(
            stage=base_stage,
            extra=["--release"],
            needle="--release needs a value",
        )
        expect_fail(
            stage=base_stage,
            extra=["--variant", "weird"],
            needle="--variant must be default or upx",
        )
        proc = self.run_cmd([str(BUILD_RPM), "--help"], cwd=REPO_ROOT)
        self.assertEqual(proc.returncode, 0)
        proc = self.run_cmd(
            [
                str(BUILD_RPM),
                "--stage",
                str(base_stage),
                "--tarball",
                str(wrong_tar),
                "--version",
                "2.8.3",
                "--out",
                str(out),
            ],
            cwd=REPO_ROOT,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("mutually exclusive", proc.stderr)

    def test_engine_plugin_and_rpm_assertion_failures(self) -> None:
        bin_dir, work, out, capture, state = self._setup("neg")
        env = {
            "RPMBUILD_STATE": str(state),
            "RPMBUILD_CAPTURE": str(capture),
            "RPM_STATE": str(state),
        }

        def run_with(
            stage: Path | None,
            *,
            variant: str = "default",
            extra: list[str] | None = None,
            env_extra: dict[str, str] | None = None,
            version: str = "2.8.3",
            skip_smoke: bool = True,
        ) -> subprocess.CompletedProcess:
            e = dict(env)
            if env_extra:
                e.update(env_extra)
            return self.run_rpm(
                bin_dir,
                work,
                out,
                stage=stage,
                version=version,
                variant=variant,
                extra=extra,
                env=e,
                skip_smoke=skip_smoke,
            )

        no_engine = make_stage(
            self.tmp / "noengine", variant="default", version="2.8.3", full=True, omit=("engine",)
        )
        proc = run_with(no_engine)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("missing engine plugin(s): espeak-ng", proc.stderr)
        proc = run_with(no_engine, extra=["--allow-missing-engines"])
        self.assertEqual(proc.returncode, 0, proc.stderr)

        no_plugin = make_stage(
            self.tmp / "noplugin",
            variant="default",
            version="2.8.3",
            full=True,
            omit=("plugin",),
        )
        proc = run_with(no_plugin, extra=["--require-plugin"])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("payload missing usr/bin/voicego-plugin", proc.stderr)
        proc = run_with(no_plugin)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("package will ship without the plugin developer CLI", proc.stderr)

        no_cli = make_stage(
            self.tmp / "nocli",
            variant="default",
            version="2.8.3",
            full=True,
            omit=("voicego",),
        )
        proc = run_with(no_cli, extra=["--require-plugin"])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("payload missing usr/bin/voicego CLI", proc.stderr)

        stage = make_stage(
            self.tmp / "good", variant="default", version="2.8.3", full=True
        )
        no_meta = make_stage(
            self.tmp / "nometa",
            variant="default",
            version="2.8.3",
            full=True,
            omit=("metadata",),
        )
        (no_meta / "usr" / "share" / "voicego" / "engines" / "espeak-ng" / "plugin.json").unlink()
        proc = run_with(no_meta, extra=["--require-plugin"])
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("payload missing usr/share/voicego/engines/espeak-ng/plugin.json", proc.stderr)

        proc = run_with(
            stage,
            env_extra={"RPMBUILD_WRONG_NAME": "voicego-wrong-2.8.3-1-x86_64.rpm"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(
            "unexpected package filename 'voicego-wrong-2.8.3-1-x86_64.rpm'",
            proc.stderr,
        )

        upx_stage = make_stage(
            self.tmp / "upxstage2", variant="upx", version="2.8.3", full=True
        )
        for var, value, needle in (
            ("RPM_OVERRIDE_NAME", "wrong", "package Name 'wrong' != 'voicego'"),
            ("RPM_OVERRIDE_VERSION", "9.9.9", "package Version '9.9.9' != '2.8.3'"),
            ("RPM_OVERRIDE_RELEASE", "9", "package Release '9' != '1'"),
            ("RPM_OVERRIDE_ARCH", "noarch", "package Architecture 'noarch' != 'x86_64'"),
            ("RPM_OVERRIDE_SUMMARY", "wrong", "package Summary 'wrong' != 'SSIP-compatible"),
        ):
            with self.subTest(var=var):
                proc = run_with(
                    stage,
                    variant="default",
                    env_extra={var: value},
                )
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn(needle, proc.stderr, proc.stderr)

        proc = run_with(
            stage,
            variant="default",
            env_extra={"RPM_OVERRIDE_CONFLICTS": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego package must Conflicts: voicego-upx", proc.stderr)

        proc = run_with(
            upx_stage,
            variant="upx",
            env_extra={"RPM_OVERRIDE_PROVIDES": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego-upx package must Provides: voicego", proc.stderr)
        proc = run_with(
            upx_stage,
            variant="upx",
            env_extra={"RPM_OVERRIDE_CONFLICTS": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego-upx package must Conflicts: voicego", proc.stderr)
        proc = run_with(
            upx_stage,
            variant="upx",
            env_extra={"RPM_OVERRIDE_OBSOLETES": "wrong"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("voicego-upx package must Obsoletes: voicego", proc.stderr)

        proc = run_with(
            stage,
            env_extra={"RPM_OMIT_PATH": "usr/share/doc/voicego/LICENSE"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(
            "package file list missing /usr/share/doc/voicego/LICENSE", proc.stderr
        )
        proc = run_with(
            stage,
            env_extra={"RPM_OMIT_CONFIG": "etc/voicego/voicego.toml"},
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(
            "package config file list does not match etc/voicego payload",
            proc.stderr,
        )

        if os.geteuid() != 0:
            proc = self.run_rpm(
                bin_dir,
                work,
                out,
                stage=stage,
                skip_smoke=False,
                env=env,
            )
            self.assertNotEqual(proc.returncode, 0)
            self.assertIn("smoke test requires root", proc.stderr)


# ---------------------------------------------------------------------------
# 6. build_release.sh validation and Makefile variant derivation
# ---------------------------------------------------------------------------


class BuildReleaseTests(BaseTest):
    def _fake_go(self, host_arch: str = "amd64") -> Path:
        go = self.tmp / "fake-go"
        _write_exec(
            go,
            f"""#!/bin/bash
if [ "${{1:-}}" = "env" ] && [ "${{2:-}}" = "GOHOSTARCH" ]; then
    echo "{host_arch}"
    exit 0
fi
echo "fake go: refusing invocation: $*" >&2
exit 1
""",
        )
        return go

    def test_help_and_argument_errors(self) -> None:
        proc = self.run_cmd([str(BUILD_RELEASE), "--help"], cwd=REPO_ROOT)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn("VARIANT", proc.stdout)
        proc = self.run_cmd([str(BUILD_RELEASE), "--bogus"], cwd=REPO_ROOT)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("unexpected argument", proc.stderr)

    def test_environment_validation(self) -> None:
        go = self._fake_go()
        base = {"GO": str(go), "VERSION": "2.8.3", "ARCH": "amd64"}

        def run(extra: dict[str, str], *, go_path: Path | None = go) -> subprocess.CompletedProcess:
            env = dict(base)
            if go_path is not None:
                env["GO"] = str(go_path)
            env.update(extra)
            return self.run_cmd([str(BUILD_RELEASE)], env=env, cwd=REPO_ROOT, timeout=30)

        cases = [
            ({"VERSION": "bad/ver"}, 2, "unsupported characters"),
            ({"VERSION": "voicego-"}, 2, "empty release version"),
            ({"ARCH": "mips"}, 2, "unsupported ARCH=mips"),
            ({"GOAMD64": "v9"}, 2, "GOAMD64 must be v1..v4"),
            ({"VARIANT": "weird"}, 2, "VARIANT must be default or upx"),
            ({"UPX": "2"}, 2, "UPX must be 0 or 1"),
            ({"VARIANT": "upx", "UPX": "0"}, 2, "VARIANT=upx requires UPX=1"),
            ({"VARIANT": "default", "UPX": "1"}, 2, "VARIANT=default requires UPX=0"),
            ({"ALLOW_MISSING_ENGINES": "2"}, 2, "ALLOW_MISSING_ENGINES must be 0 or 1"),
            ({"ALLOW_DIRTY_SOURCE": "2"}, 2, "ALLOW_DIRTY_SOURCE must be 0 or 1"),
            ({"SKIP_PACKAGING": "2"}, 2, "SKIP_PACKAGING must be 0 or 1"),
            ({"SKIP_SOURCE_SNAPSHOT": "2"}, 2, "SKIP_SOURCE_SNAPSHOT must be 0 or 1"),
        ]
        for extra, code, needle in cases:
            with self.subTest(extra=extra):
                proc = run(extra)
                self.assertEqual(proc.returncode, code, proc.stderr)
                self.assertIn(needle, proc.stderr)

        proc = run({}, go_path=self.tmp / "missing-go")
        self.assertEqual(proc.returncode, 2)
        self.assertIn("go command not found", proc.stderr)

        arm_go = self._fake_go("arm64")
        proc = run({"ARCH": "amd64"}, go_path=arm_go)
        self.assertEqual(proc.returncode, 2)
        self.assertIn("ARCH=amd64 but go host arch is arm64", proc.stderr)

    def test_makefile_variant_derivation(self) -> None:
        cases = [
            (["RELEASE_UPX=0"], 'VARIANT="default"', 'UPX="0"'),
            (["RELEASE_UPX=1"], 'VARIANT="upx"', 'UPX="1"'),
            (["RELEASE_VARIANT=upx"], 'VARIANT="upx"', 'UPX="1"'),
            (["RELEASE_VARIANT=default"], 'VARIANT="default"', 'UPX="0"'),
        ]
        for extra, variant, upx in cases:
            with self.subTest(extra=extra):
                proc = self.run_cmd(
                    ["make", "-n", "release", *extra],
                    cwd=REPO_ROOT,
                    timeout=30,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertIn(variant, proc.stdout)
                self.assertIn(upx, proc.stdout)
                self.assertIn("scripts/build_release.sh", proc.stdout)

    def test_fallback_checksum_merge_keeps_both_variant_debs(self) -> None:
        """Fallback packaging (no packaging/build_packages.sh) keeps both variants.

        Runs the actual fallback packaging body extracted from
        scripts/build_release.sh for the default and upx variants into one
        RELEASE_ROOT, with stubbed dpkg-deb, and checks the merged SHA256SUMS
        retains both variant .deb lines (and both tarballs) with valid hashes.
        """
        lines = BUILD_RELEASE.read_text(encoding="utf-8").splitlines()
        start = next(
            i
            for i, line in enumerate(lines)
            if "packaging/build_packages.sh absent; using scripts fallback packaging"
            in line
        )
        rm_idx = next(
            i
            for i in range(start, len(lines))
            if 'rm -f "${sums_tmp}"' in lines[i]
        )
        end = next(i for i in range(rm_idx + 1, len(lines)) if lines[i] == "fi")
        body = textwrap.dedent("\n".join(lines[start:end]))
        self.assertIn("grep -vE", body)
        self.assertIn("SHA256SUMS", body)

        repo = self.tmp / "repo"
        (repo / "packaging" / "deb" / "DEBIAN").mkdir(parents=True)
        (repo / "packaging" / "deb" / "DEBIAN" / "control.in").write_text(
            "Package: @PKGNAME@\n"
            "Version: @VERSION@\n"
            "Architecture: @ARCH@\n"
            "Maintainer: @MAINTAINER@\n"
            "Installed-Size: @INSTALLED_SIZE@\n"
            "@DEB_RELATIONS@\n"
            "Description: @PKGDESC@\n",
            encoding="utf-8",
        )
        (repo / "docs").mkdir(parents=True)
        (repo / "docs" / "INSTALL.md").write_text("install\n", encoding="utf-8")
        (repo / "LICENSE").write_text("license\n", encoding="utf-8")
        self.assertFalse((repo / "packaging" / "build_packages.sh").exists())

        bin_dir = self.tmp / "bin"
        _write_exec(
            bin_dir / "dpkg-deb",
            """#!/bin/bash
set -euo pipefail
if [ "${1:-}" = "--help" ]; then
    echo "dpkg-deb: --root-owner-group --build"
    exit 0
fi
if [ "${1:-}" = "--root-owner-group" ] && [ "${2:-}" = "--build" ]; then
    printf 'fake deb package\n' > "${4:?}"
    exit 0
fi
echo "fake dpkg-deb: unexpected arguments: $*" >&2
exit 99
""",
        )
        path = f"{bin_dir}:{os.environ.get('PATH', '')}"

        release_root = self.tmp / "release"
        release_root.mkdir()
        version = "2.8.3"

        def run_fallback(variant: str) -> None:
            suffix = "-upx" if variant == "upx" else ""
            pkg_name = "voicego-upx" if variant == "upx" else "voicego"
            stage = release_root / f"voicego-{version}-linux-amd64{suffix}"
            (stage / "usr" / "bin").mkdir(parents=True, exist_ok=True)
            (stage / "usr" / "bin" / "voicegod").write_text(
                "fake-binary\n", encoding="utf-8"
            )
            script = self.tmp / f"fallback-{variant}.sh"
            script.write_text(
                "set -euo pipefail\n" + body + "\n", encoding="utf-8"
            )
            proc = self.run_cmd(
                ["bash", str(script)],
                cwd=self.tmp,
                timeout=60,
                env={
                    "PATH": path,
                    "REPO": str(repo),
                    "STAGE_DIR": str(stage),
                    "RELEASE_ROOT": str(release_root),
                    "ARTIFACT_VERSION": version,
                    "ARCH": "amd64",
                    "VARIANT": variant,
                    "VARIANT_SUFFIX": suffix,
                    "PKG_NAME": pkg_name,
                    "ALLOW_MISSING_ENGINES": "0",
                },
            )
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

        run_fallback("default")
        run_fallback("upx")

        expected = {
            "voicego-2.8.3-linux-amd64.tar.gz",
            "voicego_2.8.3-1_amd64.deb",
            "voicego-2.8.3-linux-amd64-upx.tar.gz",
            "voicego-upx_2.8.3-1_amd64.deb",
        }
        sums = release_root / "SHA256SUMS"
        self.assertTrue(sums.is_file(), "fallback did not write SHA256SUMS")
        entries: dict[str, str] = {}
        for line in sums.read_text(encoding="utf-8").splitlines():
            digest, name = line.split(maxsplit=1)
            self.assertNotIn(name, entries, f"duplicate SHA256SUMS entry: {name}")
            entries[name] = digest
        self.assertEqual(set(entries), expected)
        for name, digest in entries.items():
            actual = hashlib.sha256((release_root / name).read_bytes()).hexdigest()
            self.assertEqual(digest, actual, f"stale checksum for {name}")


# ---------------------------------------------------------------------------
# 7. Strict UPX enforcement and release_check naming/build-info behavior
# ---------------------------------------------------------------------------


class ReleaseCheckTests(BaseTest):
    def setUp(self) -> None:
        super().setUp()
        self.repo = self.tmp / "repo"
        self.scripts = self.repo / "scripts"
        self.scripts.mkdir(parents=True)
        shutil.copy2(RELEASE_CHECK, self.scripts / "release_check.sh")
        # Stop immediately after the UPX check, before linkage/config/daemon.
        _write_exec(
            self.scripts / "verify_ldd.sh",
            """#!/bin/bash
echo "STUB_VERIFY_LDD_REACHED" >&2
exit 42
""",
        )
        self.script = self.scripts / "release_check.sh"
        self.run_dir = self.tmp / "run"
        self.run_dir.mkdir()
        self.upx_bin = self.tmp / "upx-bin"
        _write_upx_stub(self.upx_bin)
        self.noupx_bin = _restricted_bin_dir(self.tmp / "no-upx-bin")
        self.rc_root = self.tmp / "rc"

    def run_check(
        self,
        artifact: Path | str,
        *,
        env: dict[str, str] | None = None,
        args: list[str] | None = None,
        path: str | None = None,
    ) -> subprocess.CompletedProcess:
        full_env = _clean_env()
        full_env.update(
            {
                "RELEASE_CHECK_ROOT": str(self.rc_root),
                "RELEASE_CHECK_SOURCE": "0",
                "GO": "/nonexistent-go",
                "PATH": path if path is not None else f"{self.upx_bin}:/usr/bin:/bin",
            }
        )
        if env:
            full_env.update(env)
        argv = [str(self.script), *(args if args is not None else [str(artifact)])]
        return self.run_cmd(argv, env=full_env, cwd=self.run_dir, timeout=120)

    def _full_stage(
        self, name: str, *, variant: str = "default", packed: bool = False
    ) -> Path:
        stage = make_stage(
            self.tmp / name, variant=variant, version="2.8.3", packed=packed, full=True
        )
        return stage

    def test_upx_check_pass_default_and_upx(self) -> None:
        default = self._full_stage("default-stage", variant="default", packed=False)
        proc = self.run_check(default)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "ok:   UPX unpacked: variant=default, 4 binaries fail upx -t (not packed)",
            proc.stdout,
        )
        self.assertIn("STUB_VERIFY_LDD_REACHED", proc.stderr)
        self.assertNotIn("UPX-packed (upx -t succeeded)", proc.stderr)

        upx_stage = self._full_stage("upx-stage", variant="upx", packed=True)
        proc = self.run_check(upx_stage)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "ok:   UPX packed: variant=upx, 4 binaries pass upx -t",
            proc.stdout,
        )
        self.assertIn("STUB_VERIFY_LDD_REACHED", proc.stderr)

    def test_upx_check_fail_directions(self) -> None:
        # default variant with a packed voicegod must fail
        bad_default = self._full_stage("bad-default", variant="default", packed=False)
        _write_exec(
            bad_default / "usr" / "bin" / "voicegod",
            fake_voicegod("2.8.3", True),
        )
        proc = self.run_check(bad_default)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "voicegod is UPX-packed (upx -t succeeded) but build-info variant=default",
            proc.stderr,
        )
        self.assertNotIn("STUB_VERIFY_LDD_REACHED", proc.stderr)

        # upx variant with an unpacked engine must fail (loop covers all bins)
        bad_upx = self._full_stage("bad-upx", variant="upx", packed=True)
        engine = bad_upx / "usr" / "libexec" / "voicego" / "voicego-engine-espeak-ng"
        _write_exec(engine, "#!/bin/bash\nexit 0\n")
        proc = self.run_check(bad_upx)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "voicego-engine-espeak-ng is not UPX-packed (upx -t failed) but build-info variant=upx",
            proc.stderr,
        )
        self.assertNotIn("STUB_VERIFY_LDD_REACHED", proc.stderr)

    def test_upx_check_missing_upx_and_offline_escape(self) -> None:
        stage = self._full_stage("stage", variant="default", packed=False)
        proc = self.run_check(stage, path=str(self.noupx_bin))
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "UPX verification required for variant=default but upx command not found",
            proc.stderr,
        )
        self.assertNotIn("STUB_VERIFY_LDD_REACHED", proc.stderr)

        upx_stage = self._full_stage("upx-stage", variant="upx", packed=False)
        proc = self.run_check(upx_stage, env={"UPX_CHECK": "0"})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "SKIP: UPX packing check (UPX_CHECK=0 explicit offline escape; variant=upx expects packed)",
            proc.stdout,
        )
        self.assertIn("STUB_VERIFY_LDD_REACHED", proc.stderr)
        self.assertNotIn("is not UPX-packed", proc.stderr)

    def test_env_validation_help_and_argument_errors(self) -> None:
        for var, val in [
            ("ALLOW_MISSING_ENGINES", "2"),
            ("RELEASE_CHECK_SPEAK", "2"),
            ("KEEP", "2"),
            ("UPX_CHECK", "2"),
            ("RELEASE_CHECK_SOURCE", "2"),
        ]:
            with self.subTest(var=var):
                proc = self.run_check(
                    "unused", env={var: val}, args=["nonexistent-artifact"]
                )
                self.assertEqual(proc.returncode, 2, proc.stdout + proc.stderr)
                self.assertIn(f"FATAL: {var} must be 0 or 1", proc.stderr)
        proc = self.run_check("unused", args=["--help"])
        self.assertEqual(proc.returncode, 0)
        self.assertIn("release_check.sh", proc.stdout)
        proc = self.run_check("unused", args=["--unknown"])
        self.assertEqual(proc.returncode, 2)
        self.assertIn("unknown option: --unknown", proc.stderr)
        proc = self.run_check("unused", args=[str(self.tmp / "missing.tar.gz")])
        self.assertEqual(proc.returncode, 2)
        self.assertIn("artifact not found", proc.stderr)

    def test_tarball_autodetect_prefers_newest_default(self) -> None:
        rel = self.repo / "build" / "release"
        rel.mkdir(parents=True)
        older = rel / "voicego-1.0.0-linux-amd64.tar.gz"
        newer_default = rel / "voicego-2.0.0-linux-amd64.tar.gz"
        newer_upx = rel / "voicego-3.0.0-linux-amd64-upx.tar.gz"
        for path, body in [
            (older, b"old"),
            (newer_default, b"new-default"),
            (newer_upx, b"new-upx"),
        ]:
            path.write_bytes(body)
        os.utime(older, (1000, 1000))
        os.utime(newer_default, (2000, 2000))
        os.utime(newer_upx, (3000, 3000))
        proc = self.run_check("", args=[])
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(f"== release_check: {newer_default} ==", proc.stdout)
        self.assertNotIn(str(older), proc.stdout)
        self.assertNotIn(str(newer_upx), proc.stdout)

        for path in (older, newer_default, newer_upx):
            path.unlink()
        newer_upx.write_bytes(b"new-upx")
        proc = self.run_check("", args=[])
        self.assertEqual(proc.returncode, 2)
        self.assertIn(
            "FATAL: no default tarball found (only -upx artifacts exist)",
            proc.stderr,
        )
        newer_upx.unlink()
        proc = self.run_check("", args=[])
        self.assertEqual(proc.returncode, 2)
        self.assertIn("FATAL: no artifact given", proc.stderr)

    def test_tar_topdir_unsafe_path_and_source_snapshot_requirement(self) -> None:
        # Wrong top directory.
        wrong_parent = self.tmp / "wrong"
        wrong_stage = make_stage(
            wrong_parent / "wrong", variant="default", version="2.8.3"
        )
        wrong_tar = tar_from_stage(wrong_stage, self.tmp / "wrong.tar.gz", "wrong")
        expected = self.tmp / "voicego-2.8.3-linux-amd64.tar.gz"
        shutil.move(str(wrong_tar), str(expected))
        proc = self.run_check(expected)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "tarball top-level directory 'wrong' != expected 'voicego-2.8.3-linux-amd64'",
            proc.stderr,
        )

        # Unsafe path inside the archive.
        unsafe_tar = self.tmp / "voicego-2.8.3-linux-amd64.tar.gz"
        stage_ok = make_stage(
            self.tmp / "voicego-2.8.3-linux-amd64", variant="default", version="2.8.3"
        )
        tar_from_stage(stage_ok, unsafe_tar, "voicego-2.8.3-linux-amd64")
        import io

        rebuilt = self.tmp / "unsafe-rebuilt.tar.gz"
        with tarfile.open(unsafe_tar, "r:gz") as src, tarfile.open(rebuilt, "w:gz") as dst:
            for member in src.getmembers():
                handle = src.extractfile(member) if member.isfile() else None
                dst.addfile(member, handle)
            payload = b"oops"
            info = tarfile.TarInfo("../escape.txt")
            info.size = len(payload)
            dst.addfile(info, io.BytesIO(payload))
        shutil.move(str(rebuilt), str(unsafe_tar))
        proc = self.run_check(unsafe_tar)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn("tar archive contains unsafe paths", proc.stderr)

        # Default tarball requires sibling source snapshot named after
        # version with leading voicego-/v stripped.
        snap_stage = make_stage(
            self.tmp / "voicego-2.8.3-linux-amd64-snap",
            variant="default",
            version="voicego-v2.8.3",
        )
        snap_tar = self.tmp / "voicego-2.8.3-linux-amd64.tar.gz"
        tar_from_stage(
            snap_stage, snap_tar, "voicego-2.8.3-linux-amd64-snap"
        )
        # Retar with the expected top directory name.
        fixed_dir = self.tmp / "snap-fixed" / "voicego-2.8.3-linux-amd64"
        shutil.copytree(snap_stage, fixed_dir)
        snap_tar.unlink()
        tar_from_stage(fixed_dir, snap_tar, "voicego-2.8.3-linux-amd64")
        proc = self.run_check(snap_tar, env={"RELEASE_CHECK_SOURCE": "1"})
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "missing source snapshot voicego-2.8.3-src.tar.gz next to",
            proc.stderr,
        )

    def test_build_info_variants_and_legacy_exception(self) -> None:
        # Stage validation failures occur before any daemon-capable code.
        cases = [
            ("unknown", "variant=weird\nupx=0\n", "build-info has unknown variant=weird"),
            ("badupx", "variant=default\nupx=2\n", "build-info has invalid upx=2"),
            ("upxcontra", "variant=upx\nupx=0\n", "build-info variant=upx contradicts upx=0"),
            ("defcontra", "variant=default\nupx=1\n", "build-info variant=default contradicts upx=1"),
            (
                "dirty",
                "variant=default\nupx=0\nsource_snapshot_dirty=1\n",
                "artifact was built from a dirty working tree",
            ),
            (
                "novoicego",
                "variant=default\nupx=0\nvoicego=0\n",
                "build-info does not record voicego=1",
            ),
        ]
        for name, overrides, needle in cases:
            with self.subTest(name=name, overrides=overrides):
                stage = make_stage(
                    self.tmp / f"bi-{name}",
                    variant="default",
                    version="2.8.3",
                )
                info = stage / "usr" / "share" / "voicego" / "build-info.txt"
                base = "format=1\nversion=2.8.3\nvoicego=1\n"
                base += overrides
                if "source_snapshot_dirty=" not in overrides:
                    base += "source_snapshot_dirty=0\n"
                info.write_text(base, encoding="utf-8")
                proc = self.run_check(stage)
                self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
                self.assertIn(needle, proc.stderr)
                self.assertNotIn("STUB_VERIFY_LDD_REACHED", proc.stderr)

        # Default artifact name with explicit build-info variant=upx is a mismatch.
        mismatch_stage = make_stage(
            self.tmp / "mismatch-src",
            variant="upx",
            version="2.8.3",
            packed=True,
        )
        mismatch_top = "voicego-2.8.3-linux-amd64"
        mismatch_dir = self.tmp / "mismatch-parent" / mismatch_top
        shutil.copytree(mismatch_stage, mismatch_dir)
        mismatch_tar = self.tmp / "voicego-2.8.3-linux-amd64.tar.gz"
        tar_from_stage(mismatch_dir, mismatch_tar, mismatch_top)
        proc = self.run_check(mismatch_tar)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "artifact name/package indicates variant=default but build-info says variant=upx",
            proc.stderr,
        )

        # Legacy pre-variant artifact: default name + no variant= + upx=1 is
        # accepted with notes (then fails at version mismatch, still before daemon).
        legacy_stage = make_stage(
            self.tmp / "legacy-src",
            variant="default",
            version="2.8.3",
            packed=True,
            legacy=True,
            binary_version="9.9.9",
        )
        info = legacy_stage / "usr" / "share" / "voicego" / "build-info.txt"
        info.write_text(
            info.read_text(encoding="utf-8") + "upx=1\n", encoding="utf-8"
        )
        legacy_have = info.read_text(encoding="utf-8")
        self.assertNotIn("variant=", legacy_have)
        legacy_dir = self.tmp / "legacy-parent" / "voicego-2.8.3-linux-amd64"
        shutil.copytree(legacy_stage, legacy_dir)
        legacy_tar = self.tmp / "voicego-2.8.3-linux-amd64.tar.gz"
        tar_from_stage(legacy_dir, legacy_tar, "voicego-2.8.3-linux-amd64")
        proc = self.run_check(legacy_tar)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "note: build-info has no variant=; derived variant=upx from upx=1 (legacy artifact)",
            proc.stdout,
        )
        self.assertIn(
            "note: legacy UPX-packed artifact with pre-variant filename; accepting build-info upx=1",
            proc.stdout,
        )
        self.assertIn("version mismatch: binary reports 9.9.9", proc.stderr)
        self.assertNotIn("artifact name/package indicates variant=default", proc.stderr)

    def test_deb_control_and_filename_variant_checks(self) -> None:
        def make_deb(name: str, package: str, extra_lines: list[str], desc: str) -> Path:
            workdir = Path(tempfile.mkdtemp(prefix="debcase-", dir=self.tmp))
            root = workdir / "root"
            (root / "DEBIAN").mkdir(parents=True)
            (root / "DEBIAN").chmod(0o755)
            control = [
                f"Package: {package}",
                "Version: 2.8.3-1",
                "Architecture: amd64",
                "Maintainer: VoiceGo Maintainers <maintainers@voicego.invalid>",
                "Depends: libc6",
                f"Description: {desc}",
                *extra_lines,
            ]
            (root / "DEBIAN" / "control").write_text(
                "\n".join(control) + "\n", encoding="utf-8"
            )
            (root / "DEBIAN" / "conffiles").write_text(
                "/etc/voicego/voicego.toml\n", encoding="utf-8"
            )
            cfg = root / "etc" / "voicego" / "voicego.toml"
            cfg.parent.mkdir(parents=True)
            cfg.write_text("socket = \"x\"\n", encoding="utf-8")
            deb = workdir / name
            proc = self.run_cmd(
                ["dpkg-deb", "--root-owner-group", "--build", str(root), str(deb)],
                cwd=self.tmp,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            return deb

        # Filename says upx but Package is default.
        deb = make_deb(
            "voicego-upx_2.8.3-1_amd64.deb",
            "voicego",
            ["Conflicts: voicego-upx"],
            "SSIP-compatible speech server (speech-dispatcher protocol)",
        )
        proc = self.run_check(deb)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "deb filename indicates variant=upx but Package=voicego indicates variant=default",
            proc.stderr,
        )

        # default missing Conflicts: voicego-upx
        deb = make_deb(
            "voicego_2.8.3-1_amd64.deb",
            "voicego",
            [],
            "SSIP-compatible speech server (speech-dispatcher protocol)",
        )
        proc = self.run_check(deb)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "voicego .deb must Conflicts: voicego-upx", proc.stderr
        )

        # upx missing Provides/Replaces: voicego
        deb = make_deb(
            "voicego-upx_2.8.3-1_amd64.deb",
            "voicego-upx",
            ["Conflicts: voicego", "Replaces: voicego"],
            "SSIP-compatible speech server (UPX-packed variant)",
        )
        proc = self.run_check(deb)
        self.assertEqual(proc.returncode, 1, proc.stdout + proc.stderr)
        self.assertIn(
            "voicego-upx .deb must Provides: voicego", proc.stderr
        )


# ---------------------------------------------------------------------------
# 8. verify_ldd.sh transparent UPX decompression (stub upx + stub ldd)
# ---------------------------------------------------------------------------


class VerifyLddTests(BaseTest):
    def test_stage_mode_decompresses_packed_binaries(self) -> None:
        stage = self.tmp / "stage"
        for rel in (
            "usr/bin/voicegod",
            "usr/bin/voicego",
            "usr/bin/voicego-plugin",
            "usr/libexec/voicego/voicego-engine-espeak-ng",
        ):
            _write_exec(
                stage / rel,
                "#!/bin/sh\necho packed\n# " + PACKED_MARKER + "\n",
            )
        bin_dir = self.tmp / "bin"
        _write_upx_stub(bin_dir)
        ldd_log = self.tmp / "ldd.log"
        _write_exec(
            bin_dir / "ldd",
            f"""#!/bin/bash
set -eu
printf '%s\\n' "$1" >> "{ldd_log}"
case "$(basename "$1")" in
    voicegod)
        printf '%s\\n' "linux-vdso.so.1" \\
            "libasound.so.2 => /lib/libasound.so.2" \\
            "libjack.so.0 => /lib/libjack.so.0" \\
            "libsamplerate.so.0 => /lib/libsamplerate.so.0"
        ;;
    voicego|voicego-plugin)
        printf '%s\\n' "linux-vdso.so.1" "libc.so.6 => /lib/libc.so.6"
        ;;
    voicego-engine-espeak-ng)
        printf '%s\\n' "libespeak-ng.so.1 => /lib/libespeak-ng.so.1" \\
            "libc.so.6 => /lib/libc.so.6"
        ;;
    *)
        echo "unexpected binary $1" >&2
        exit 1
        ;;
esac
if ! printf '%s' "$1" | grep -q "/upx-ldd-"; then
    echo "libespeak.so.1 => /lib/libespeak.so.1"
fi
""",
        )
        env = {
            "VERIFY_STAGE_ROOT": str(stage),
            "VERIFY_TMP_DIR": str(self.tmp / "vldd"),
            "LDD": str(bin_dir / "ldd"),
            "PATH": f"{bin_dir}:/usr/bin:/bin",
        }
        proc = self.run_cmd([str(VERIFY_LDD)], env=env, cwd=REPO_ROOT, timeout=60)
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        combined = proc.stdout + proc.stderr
        self.assertEqual(combined.count("UPX-packed; ldd run on decompressed copy"), 4)
        self.assertIn("verify-ldd: all linkage assertions passed", proc.stdout)
        logged = ldd_log.read_text(encoding="utf-8").splitlines()
        self.assertEqual(len(logged), 4)
        self.assertTrue(all("/upx-ldd-" in p for p in logged), logged)
        self.assertIn("ok:   voicegod links libasound: found /libasound/", proc.stdout)
        self.assertIn(
            "ok:   espeak-ng plugin links libespeak-ng: found /libespeak-ng/",
            proc.stdout,
        )


# ---------------------------------------------------------------------------
# 9. Docs claim spot checks (report-only mismatches are handled in the brief)
# ---------------------------------------------------------------------------


class DocsSpotCheckTests(BaseTest):
    def test_key_variant_names_and_flags_documented(self) -> None:
        install = (REPO_ROOT / "docs" / "INSTALL.md").read_text(encoding="utf-8")
        packaging = (REPO_ROOT / "packaging" / "README.md").read_text(encoding="utf-8")
        scripts = (REPO_ROOT / "scripts" / "README.md").read_text(encoding="utf-8")
        deployment = (REPO_ROOT / "docs" / "DEPLOYMENT.md").read_text(encoding="utf-8")
        for token in (
            "voicego-upx_<version>_<arch>.deb",
            "voicego-<version>-linux-<arch>-upx.tar.gz",
            "voicego-upx-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst",
            "voicego-upx-<version>-1.<rpmarch>.rpm",
        ):
            self.assertIn(token, install)
        self.assertIn("latest/download/install.sh | sh", install)
        self.assertIn("latest/download/install.sh | sh", (REPO_ROOT / "README.md").read_text(encoding="utf-8"))
        self.assertIn("voicego-<version>-1.<rpmarch>.rpm", (REPO_ROOT / "README.md").read_text(encoding="utf-8"))
        self.assertIn("--variant default|upx", packaging)
        self.assertIn("RELEASE_CHECK_SOURCE", scripts)
        self.assertIn("UPX_CHECK", scripts)
        self.assertIn("UPX=0", deployment)
        self.assertIn("VARIANT=upx", deployment)


if __name__ == "__main__":
    unittest.main(verbosity=2)
