#!/usr/bin/env python3
"""Acquire real upstream archives and pin plugin-catalog inputs.

The tool only writes hashes and sizes computed from bytes downloaded from the
pinned upstream URLs.  It never invents or preserves placeholder values:

* RHVoice data: shallow-fetches ``RHVoice/RHVoice`` tag ``1.18.5``, reads the
  exact gitlink commit for the Russian language and 18 Russian voice
  submodules, downloads each GitHub archive, safely stages the tree and builds
  the RHVoice data archives twice to confirm identical SHA-256.
* Classic eSpeak data: downloads the immutable Debian snapshot archives for
  ``1.48.15+dfsg-4`` (orig + debian tar), checks that the orig source contains
  compiled ``espeak-data`` (falls back to the same snapshot's ``espeak-data``
  binary only if it does not), stages the tree and builds twice.
* Native sources: pins the RHVoice source archive plus the CMake submodules it
  requires (CCache and sanitizers), and adds an ``espeak-native-source`` entry
  with the Debian orig + debian source inputs.
* espeak-ng data: pins the real GitHub release tag/commit and source archive,
  builds the native stage twice, and pins the resulting data asset.
* newfon data: resolves the pinned newfon/Newfon_core/rulex/lmdb source tree,
  builds the rulex payload twice and pins the resulting data asset.

Examples::

    python3 scripts/pin_plugin_inputs.py
    python3 scripts/pin_plugin_inputs.py --write-lock

Use ``--write-lock`` only after reviewing the generated lock diff.  Scratch
downloads, staging trees and build outputs live under ``build/pins`` by
default.  Pure Python 3 stdlib plus the local ``git`` executable.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import urllib.parse
from pathlib import Path
from typing import Any, Callable, Optional

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import plugin_upstreams as pu  # noqa: E402
import resolve_plugin_inputs as rpi  # noqa: E402

REPO_ROOT = SCRIPT_DIR.parent
DEFAULT_LOCK = REPO_ROOT / "plugins" / "upstreams.lock.json"
DEFAULT_WORK_DIR = REPO_ROOT / "build" / "pins"
RHVOICE_DATA_BUILDER = SCRIPT_DIR / "build_rhvoice_data_assets.py"
ESPEAK_DATA_BUILDER = SCRIPT_DIR / "build_espeak_data_asset.py"
ESPEAK_ASSET_VERSION = "1.0.1"
ASSET_VERSION = "1.0.0"

RHVOICE_REPO_URL = "https://github.com/RHVoice/RHVoice.git"
RHVOICE_TAG = "1.18.5"
RHVOICE_COMMIT = "6929324d2f0486dc889aebe4e0a630d9ea30b143"
RHVOICE_SOURCE_URL = "https://github.com/RHVoice/RHVoice/releases/tag/1.18.5"

# data/voices/<slug> -> canonical submodule repository basename (plan §3.1).
RHVOICE_VOICE_SUBMODULES: dict[str, str] = {
    "aleksandr": "aleksandr-rus",
    "aleksandr-hq": "aleksandr-hq-rus",
    "anna": "anna-rus",
    "arina": "arina-rus",
    "artemiy": "artemiy-rus",
    "elena": "elena-rus",
    "evgeniy-rus": "evgeniy-rus",
    "irina": "irina-rus",
    "mikhail": "mikhail-rus",
    "pavel": "pavel-rus",
    "tatiana": "tatiana-rus",
    "timofey": "timofey-rus",
    "umka": "umka-rus",
    "victoria": "victoria-rus",
    "vitaliy": "vitaliy-rus",
    "vitaliy-ng": "vitaliy-ng-rus",
    "vsevolod": "vsevolod-rus",
    "yuriy": "yuriy-rus",
}
RHVOICE_LANGUAGE_PATH = "data/languages/Russian"
RHVOICE_LANGUAGE_REPO = "RHVoice/Russian"
RHVOICE_LANGUAGE_INPUT_ID = "rhvoice-lang-ru"
RHVOICE_LANGUAGE_TARGET = "languages/Russian"

# Minimal CMake source build needs these two submodules because the root
# CMakeLists unconditionally adds/loads them.  Boost/sonic/client/cldr are not
# used by the native engine build.
RHVOICE_NATIVE_SUBMODULES: list[dict[str, str]] = [
    {
        "id": "ccache-cmake",
        "path": "cmake/thirdParty/CCache",
        "repo": "TheLartians/Ccache.cmake",
        "target": "RHVoice/cmake/thirdParty/CCache",
    },
    {
        "id": "sanitizers-cmake",
        "path": "cmake/thirdParty/sanitizers",
        "repo": "arsenm/sanitizers-cmake",
        "target": "RHVoice/cmake/thirdParty/sanitizers",
    },
]

ESPEAK_VERSION = "1.48.15+dfsg-4"
ESPEAK_UPSTREAM_REF = "1.48.15"
ESPEAK_SNAPSHOT_URL = "https://snapshot.debian.org/package/espeak/1.48.15+dfsg-4/"
ESPEAK_ORIG_URL = (
    "https://snapshot.debian.org/archive/debian/20201230T203527Z/pool/main/"
    "e/espeak/espeak_1.48.15%2Bdfsg.orig.tar.gz"
)
ESPEAK_DEBIAN_URL = (
    "https://snapshot.debian.org/archive/debian/20251206T203255Z/pool/main/"
    "e/espeak/espeak_1.48.15%2Bdfsg-4.debian.tar.xz"
)
ESPEAK_FALLBACK_DATA_URL = (
    "https://snapshot.debian.org/archive/debian/20251206T203255Z/pool/main/"
    "e/espeak/espeak-data_1.48.15%2Bdfsg-4_amd64.deb"
)
# Peeled commits verified from salsa.debian.org/a11y-team/espeak tags:
# upstream/1.48.15+dfsg and debian/1.48.15+dfsg-4.
ESPEAK_ORIG_COMMIT = "04c5696c209ce687489119e9211cba75918f34a0"
ESPEAK_DEBIAN_COMMIT = "d1622e53a74bb93f2ddc7ad170d52f88d4a00236"
ESPEAK_REPO = "debian/espeak"

ESPEAK_NG_REPO_URL = "https://github.com/espeak-ng/espeak-ng.git"
ESPEAK_NG_TAG = "1.52.0"
ESPEAK_NG_SOURCE_URL = "https://github.com/espeak-ng/espeak-ng/releases/tag/1.52.0"
ESPEAK_NG_NATIVE_BUILDER = SCRIPT_DIR / "build_espeak_ng_native.sh"
ESPEAK_NG_DATA_BUILDER = SCRIPT_DIR / "build_espeak_ng_data_asset.py"

NEWFON_DATA_BUILDER = SCRIPT_DIR / "build_newfon_data_asset.py"
NEWFON_PAYLOAD_HELPER = (
    REPO_ROOT / "contrib" / "build" / "smoke" / "build_newfon_data_payload.py"
)
NEWFON_DATA_VERSION = "0.5.0"

USER_AGENT = "voicego-pin-plugin-inputs"
HTTP_TIMEOUT = 180.0
GIT_TIMEOUT = 180.0
BUILD_TIMEOUT = 600.0


class PinError(RuntimeError):
    """An upstream input could not be acquired or validated."""


def _fail(message: str) -> None:
    raise PinError(message)


def _is_symlink(path: Path) -> bool:
    try:
        return stat.S_ISLNK(os.lstat(path).st_mode)
    except OSError:
        return False


def _ensure_real_dir(path: Path, what: str) -> None:
    if path.exists() or _is_symlink(path):
        if _is_symlink(path) or not path.is_dir():
            _fail(f"{what}: not a real directory: {path}")
        return
    try:
        path.mkdir(parents=True)
    except OSError as exc:
        _fail(f"{what}: cannot create directory {path}: {exc}")


def _safe_rmtree(path: Path, root: Path, what: str) -> None:
    """Remove ``path`` only when it is a real directory below ``root``."""
    if not path.exists() and not _is_symlink(path):
        return
    if _is_symlink(path):
        _fail(f"{what}: refusing to remove symlink {path}")
    try:
        parent_resolved = path.parent.resolve(strict=True)
        root_resolved = root.resolve(strict=True)
    except OSError as exc:
        _fail(f"{what}: cannot resolve removal path {path}: {exc}")
    if parent_resolved != root_resolved and root_resolved not in parent_resolved.parents:
        _fail(f"{what}: refusing to remove path outside work dir: {path}")
    if not path.is_dir():
        _fail(f"{what}: refusing to remove non-directory {path}")
    try:
        shutil.rmtree(path)
    except OSError as exc:
        _fail(f"{what}: cannot remove existing directory {path}: {exc}")


def _fresh_dir(path: Path, work_dir: Path, what: str) -> Path:
    _ensure_real_dir(work_dir, "work directory")
    if path.exists() or _is_symlink(path):
        _safe_rmtree(path, work_dir, what)
    _ensure_real_dir(path, what)
    return path


def _run_git(args: list[str], *, cwd: Optional[Path] = None, what: str) -> str:
    cmd = [
        "git",
        "-c",
        "core.hooksPath=/dev/null",
        "-c",
        "protocol.file.allow=never",
        *args,
    ]
    try:
        proc = subprocess.run(
            cmd,
            cwd=str(cwd) if cwd is not None else None,
            check=False,
            capture_output=True,
            text=True,
            timeout=GIT_TIMEOUT,
        )
    except FileNotFoundError:
        _fail(f"{what}: git executable not found")
    except subprocess.TimeoutExpired:
        _fail(f"{what}: git timed out")
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip().splitlines()
        tail = detail[-1] if detail else f"exit {proc.returncode}"
        _fail(f"{what}: git failed: {tail}")
    return proc.stdout


def parse_gitmodules(text: str) -> dict[str, str]:
    """Return ``path -> url`` from a .gitmodules document."""
    result: dict[str, str] = {}
    current: Optional[dict[str, str]] = None

    def flush() -> None:
        nonlocal current
        if current is None:
            return
        path = current.get("path")
        url = current.get("url")
        if not path or not url:
            _fail(".gitmodules: submodule entry missing path or url")
        if path in result:
            _fail(f".gitmodules: duplicate submodule path {path!r}")
        result[path] = url
        current = None

    for raw_line in text.splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#") or line.startswith(";"):
            continue
        if line.startswith("[") and line.endswith("]"):
            flush()
            if line.lower().startswith("[submodule"):
                current = {}
            continue
        if current is None or "=" not in line:
            continue
        key, value = line.split("=", 1)
        key = key.strip().lower()
        value = value.strip()
        if key in ("path", "url"):
            if key in current:
                _fail(f".gitmodules: duplicate {key} in submodule section")
            current[key] = value
    flush()
    if not result:
        _fail(".gitmodules: no submodule entries found")
    return result


def _github_repo_from_url(url: str, what: str) -> str:
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme != "https" or parsed.netloc.lower() != "github.com":
        _fail(f"{what}: expected an https://github.com submodule URL, got {url!r}")
    path = parsed.path.strip("/")
    if path.endswith(".git"):
        path = path[:-4]
    parts = path.split("/")
    if len(parts) != 2 or not all(parts):
        _fail(f"{what}: malformed GitHub submodule URL {url!r}")
    return f"{parts[0]}/{parts[1]}"


def _ensure_rhvoice_repo(work_dir: Path) -> Path:
    git_root = work_dir / "git"
    _ensure_real_dir(git_root, "rhvoice git root")
    repo = git_root / "RHVoice"
    if repo.exists() or _is_symlink(repo):
        if _is_symlink(repo) or not repo.is_dir():
            _fail(f"rhvoice git checkout is not a real directory: {repo}")
    else:
        _ensure_real_dir(repo, "rhvoice git checkout")
        _run_git(["init", "-q"], cwd=repo, what="rhvoice git init")
        _run_git(
            ["remote", "add", "origin", RHVOICE_REPO_URL],
            cwd=repo,
            what="rhvoice git remote",
        )
    try:
        resolved = _run_git(
            ["rev-parse", "--verify", f"{RHVOICE_COMMIT}^{{commit}}"],
            cwd=repo,
            what="rhvoice commit lookup",
        ).strip()
    except PinError:
        # Fetch only the required tag/commit, depth 1, without checkout.
        _run_git(
            [
                "fetch",
                "-q",
                "--depth",
                "1",
                "origin",
                f"refs/tags/{RHVOICE_TAG}:refs/tags/{RHVOICE_TAG}",
            ],
            cwd=repo,
            what="rhvoice tag fetch",
        )
        resolved = _run_git(
            ["rev-parse", "--verify", f"{RHVOICE_COMMIT}^{{commit}}"],
            cwd=repo,
            what="rhvoice commit lookup",
        ).strip()
    if resolved != RHVOICE_COMMIT:
        _fail(
            f"RHVoice tag {RHVOICE_TAG} resolved to {resolved}, expected {RHVOICE_COMMIT}"
        )
    return repo


def _ls_remote_tag_commit(repo_url: str, tag: str) -> str:
    output = _run_git(
        ["ls-remote", "--tags", repo_url, f"refs/tags/{tag}", f"refs/tags/{tag}^{{}}"],
        what=f"tag lookup {tag}",
    )
    refs: dict[str, str] = {}
    for line in output.splitlines():
        parts = line.split()
        if len(parts) != 2:
            continue
        refs[parts[1]] = parts[0]
    peeled = refs.get(f"refs/tags/{tag}^{{}}")
    direct = refs.get(f"refs/tags/{tag}")
    commit = peeled or direct
    if not commit or not pu.COMMIT_RE.match(commit):
        _fail(f"cannot resolve commit for tag {tag} in {repo_url}")
    return commit


def _rhvoice_gitlinks(repo: Path, commit: str) -> tuple[dict[str, str], dict[str, str]]:
    gitmodules_text = _run_git(
        ["show", f"{commit}:.gitmodules"], cwd=repo, what="rhvoice .gitmodules"
    )
    submodules = parse_gitmodules(gitmodules_text)
    tree = _run_git(
        ["ls-tree", "-r", commit], cwd=repo, what="rhvoice gitlink listing"
    )
    gitlinks: dict[str, str] = {}
    for line in tree.splitlines():
        if "\t" not in line:
            continue
        meta, path = line.split("\t", 1)
        fields = meta.split()
        if len(fields) == 3 and fields[0] == "160000" and fields[1] == "commit":
            sha = fields[2]
            if not pu.COMMIT_RE.match(sha):
                _fail(f"rhvoice gitlink {path!r} has invalid commit {sha!r}")
            gitlinks[path] = sha
    return submodules, gitlinks


def _validate_rhvoice_submodules(
    submodules: dict[str, str], gitlinks: dict[str, str]
) -> tuple[str, dict[str, str], dict[str, dict[str, str]]]:
    """Check the expected mapping and return language commit, voice commits, native info."""
    for path, expected_repo_full in [(RHVOICE_LANGUAGE_PATH, RHVOICE_LANGUAGE_REPO)] + [
        (f"data/voices/{slug}", f"RHVoice/{repo}")
        for slug, repo in sorted(RHVOICE_VOICE_SUBMODULES.items())
    ]:
        if path not in submodules:
            _fail(f"RHVoice .gitmodules is missing expected path {path!r}")
        if path not in gitlinks:
            _fail(f"RHVoice tree has no gitlink for expected path {path!r}")
        actual_url_repo = _github_repo_from_url(submodules[path], f"RHVoice {path}")
        if actual_url_repo.rsplit("/", 1)[-1].lower() != expected_repo_full.rsplit("/", 1)[-1].lower():
            _fail(
                f"RHVoice {path}: .gitmodules repository {actual_url_repo!r} does not match expected {expected_repo_full!r}"
            )

    # Abort if any path used by the new data recipe is unexpected or missing.
    language_commit = gitlinks[RHVOICE_LANGUAGE_PATH]
    voice_commits = {
        slug: gitlinks[f"data/voices/{slug}"]
        for slug in sorted(RHVOICE_VOICE_SUBMODULES)
    }

    native_commits: dict[str, dict[str, str]] = {}
    for spec in RHVOICE_NATIVE_SUBMODULES:
        path = spec["path"]
        if path not in gitlinks:
            _fail(f"RHVoice tree has no gitlink for required native submodule {path!r}")
        if path not in submodules:
            _fail(f"RHVoice .gitmodules is missing native submodule {path!r}")
        actual_repo = _github_repo_from_url(submodules[path], f"RHVoice {path}")
        if actual_repo != spec["repo"]:
            _fail(
                f"RHVoice {path}: repository {actual_repo!r} does not match expected {spec['repo']!r}"
            )
        native_commits[spec["id"]] = {
            "commit": gitlinks[path],
            "repo": spec["repo"],
        }
    return language_commit, voice_commits, native_commits


def _github_archive_url(repo: str, commit: str) -> str:
    return f"https://github.com/{repo}/archive/{commit}.tar.gz"


def _input_descriptor(
    *,
    input_id: str,
    repo: str,
    commit: str,
    target: str,
    url: str,
) -> dict[str, Any]:
    return {
        "id": input_id,
        "repo": repo,
        "commit": commit,
        "target": target,
        "url": url,
    }


def _existing_pin(
    entry: Optional[dict[str, Any]], input_id: str, url: str, commit: str
) -> tuple[Optional[str], Optional[int]]:
    if not entry:
        return None, None
    for item in entry.get("inputs", []):
        if not isinstance(item, dict) or item.get("id") != input_id:
            continue
        if item.get("needs_pin", False):
            return None, None
        if item.get("url") != url or item.get("commit") != commit:
            return None, None
        sha = item.get("sha256")
        size = item.get("size")
        if isinstance(sha, str) and pu.SHA256_RE.match(sha) and isinstance(size, int) and not isinstance(size, bool) and size > 0:
            return sha, size
    return None, None


def _ensure_cache(cache_dir: Path) -> Path:
    _ensure_real_dir(cache_dir, "pin cache")
    return cache_dir


def _download_and_hash(
    url: str,
    cache_dir: Path,
    what: str,
    *,
    download_fn: Optional[Callable[[str, Path], None]] = None,
    no_network: bool = False,
) -> tuple[str, int, Path]:
    """Download ``url`` without a known hash, compute and cache its digest."""
    if no_network:
        _fail(f"{what}: no-network mode cannot acquire new archive {url}")
    cache = _ensure_cache(cache_dir)
    fetcher = download_fn if download_fn is not None else rpi._urlopen_download
    fd, tmp_name = tempfile.mkstemp(prefix=".pin-", dir=str(cache))
    os.close(fd)
    tmp = Path(tmp_name)
    try:
        fetcher(url, tmp)
        try:
            st = os.lstat(tmp)
        except OSError as exc:
            _fail(f"{what}: cannot stat downloaded file: {exc}")
        if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
            _fail(f"{what}: downloader did not produce a regular file")
        if st.st_size <= 0 or st.st_size > rpi.MAX_ARCHIVE_BYTES:
            _fail(f"{what}: downloaded archive has invalid size {st.st_size}")
        digest = rpi.sha256_file(tmp)
        size = st.st_size
        dest = cache / digest
        if dest.exists() or _is_symlink(dest):
            rpi._verify_file(dest, digest, size, what)
            tmp.unlink()
        else:
            os.chmod(tmp, 0o644)
            os.replace(tmp, dest)
        return digest, size, dest
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def acquire_input(
    descriptor: dict[str, Any],
    *,
    entry: Optional[dict[str, Any]],
    cache_dir: Path,
    download_fn: Optional[Callable[[str, Path], None]] = None,
    no_network: bool = False,
) -> tuple[dict[str, Any], Path]:
    url = descriptor["url"]
    base = pu._basename(url)
    if not pu.INPUT_BASENAME_RE.match(base):
        _fail(f"input {descriptor['id']}: unsafe archive basename {base!r}")
    what = f"{entry['id'] if entry else 'new'}:{descriptor['id']}"
    sha, size = _existing_pin(entry, descriptor["id"], url, descriptor["commit"])
    if sha is not None and size is not None:
        archive = rpi.fetch_verified(
            url=url,
            sha256=sha,
            size=size,
            cache_dir=cache_dir,
            what=what,
            download_fn=download_fn,
            no_network=no_network,
        )
    else:
        sha, size, archive = _download_and_hash(
            url,
            cache_dir,
            what,
            download_fn=download_fn,
            no_network=no_network,
        )
    pinned = dict(descriptor)
    pinned["sha256"] = sha
    pinned["size"] = size
    return pinned, archive


def _stage(
    staged_inputs: list[tuple[dict[str, Any], Path]],
    tree: Path,
    work_dir: Path,
    what: str,
) -> Path:
    _fresh_dir(tree, work_dir, what)
    ordered = sorted(
        staged_inputs,
        key=lambda pair: (len(pair[0]["target"].split("/")), pair[0]["id"]),
    )
    for item, archive in ordered:
        input_what = f"{what}:{item['id']}"
        rpi.extract_input_archive(archive, tree, item["target"], what=input_what)
        target = tree / item["target"]
        if not target.is_dir() or _is_symlink(target):
            _fail(f"{input_what}: staged target {item['target']!r} is not a directory")
        if not any(target.iterdir()):
            _fail(f"{input_what}: staged target {item['target']!r} is empty")
    return tree


def _run_command(cmd: list[str], what: str) -> dict[str, Any]:
    try:
        proc = subprocess.run(
            cmd,
            cwd=str(REPO_ROOT),
            check=False,
            capture_output=True,
            text=True,
            timeout=BUILD_TIMEOUT,
        )
    except subprocess.TimeoutExpired:
        _fail(f"{what}: builder timed out")
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip().splitlines()
        tail = detail[-1] if detail else f"exit {proc.returncode}"
        _fail(f"{what}: builder failed: {tail}")
    return {"stdout": proc.stdout, "stderr": proc.stderr}


def _run_builder(
    script: Path,
    args: list[str],
    what: str,
) -> dict[str, Any]:
    return _run_command([sys.executable, "-I", str(script), *args], what)


def _read_json(path: Path, what: str) -> dict[str, Any]:
    if _is_symlink(path) or not path.is_file():
        _fail(f"{what}: missing or non-regular manifest {path}")
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        _fail(f"{what}: cannot parse manifest {path}: {exc}")
    if not isinstance(data, dict):
        _fail(f"{what}: manifest root is not an object")
    return data


def _expected_artifacts(manifest: dict[str, Any], what: str) -> list[dict[str, Any]]:
    assets = manifest.get("assets")
    if not isinstance(assets, list) or not assets:
        _fail(f"{what}: manifest has no assets")
    artifacts: list[dict[str, Any]] = []
    for asset in assets:
        if not isinstance(asset, dict):
            _fail(f"{what}: invalid asset in manifest")
        asset_id = asset.get("id")
        archive = asset.get("archive")
        sha = asset.get("sha256")
        size = asset.get("size")
        if not isinstance(asset_id, str) or not asset_id:
            _fail(f"{what}: asset id missing")
        if not isinstance(archive, str) or not pu.ARCHIVE_RE.match(archive):
            _fail(f"{what}: asset {asset_id} has invalid archive name {archive!r}")
        if not isinstance(sha, str) or not pu.SHA256_RE.match(sha):
            _fail(f"{what}: asset {asset_id} has invalid sha256")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            _fail(f"{what}: asset {asset_id} has invalid size")
        artifacts.append(
            {"id": asset_id, "archive": archive, "sha256": sha, "size": size}
        )
    artifacts.sort(key=lambda item: item["id"])
    if len({item["id"] for item in artifacts}) != len(artifacts):
        _fail(f"{what}: duplicate asset ids")
    if len({item["archive"] for item in artifacts}) != len(artifacts):
        _fail(f"{what}: duplicate archive names")
    return artifacts


def _double_build(
    *,
    builder: Path,
    input_path: Path,
    work_dir: Path,
    root: Path,
    what: str,
    args: list[str],
    asset_version: str = ASSET_VERSION,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    _fresh_dir(root, work_dir, f"{what} build root")
    manifests: list[dict[str, Any]] = []
    out_dirs: list[Path] = []
    for run in ("run1", "run2"):
        out_dir = _fresh_dir(root / run, work_dir, f"{what} {run} output")
        manifest_path = root / f"{what}-{run}-manifest.json"
        if manifest_path.exists() or _is_symlink(manifest_path):
            _fail(f"{what}: stale manifest {manifest_path}")
        _run_builder(
            builder,
            [
                "--input",
                str(input_path),
                "--out-dir",
                str(out_dir),
                "--manifest-out",
                str(manifest_path),
                "--asset-version",
                asset_version,
                *args,
            ],
            f"{what} {run}",
        )
        manifest = _read_json(manifest_path, f"{what} {run}")
        manifests.append(manifest)
        out_dirs.append(out_dir)
    return _verify_double_build(manifests, out_dirs, what)


def _verify_double_build(
    manifests: list[dict[str, Any]],
    out_dirs: list[Path],
    what: str,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    first, second = manifests
    if first != second:
        _fail(f"{what}: double build produced different manifests")
    artifacts = _expected_artifacts(first, what)
    for artifact in artifacts:
        archive = artifact["archive"]
        p1 = out_dirs[0] / archive
        p2 = out_dirs[1] / archive
        for p in (p1, p2):
            if _is_symlink(p) or not p.is_file():
                _fail(f"{what}: missing built archive {p}")
            actual_sha = rpi.sha256_file(p)
            actual_size = os.lstat(p).st_size
            if actual_sha != artifact["sha256"] or actual_size != artifact["size"]:
                _fail(f"{what}: archive {archive} does not match manifest digest/size")
        if rpi.sha256_file(p1) != rpi.sha256_file(p2):
            _fail(f"{what}: archive {archive} differs between double builds")
    return first, artifacts


def _double_build_espeak_ng_data(
    *,
    native_builder: Path,
    data_builder: Path,
    input_path: Path,
    work_dir: Path,
    root: Path,
    what: str,
    source_url: str,
    source_revision: str,
    asset_version: str = ASSET_VERSION,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    _fresh_dir(root, work_dir, f"{what} build root")
    manifests: list[dict[str, Any]] = []
    out_dirs: list[Path] = []
    for run in ("run1", "run2"):
        run_root = _fresh_dir(root / run, work_dir, f"{what} {run} root")
        stage_dir = run_root / "native-stage"
        native_work = run_root / "native-work"
        _run_command(
            [
                "bash",
                str(native_builder),
                "--source",
                str(input_path),
                "--stage",
                str(stage_dir),
                "--work-dir",
                str(native_work),
                "--source-date-epoch",
                "0",
                "--jobs",
                "4",
                "--force",
            ],
            f"{what} {run} native",
        )
        data_dir = stage_dir / "share" / "espeak-ng-data"
        if _is_symlink(data_dir) or not data_dir.is_dir():
            _fail(f"{what} {run}: missing native espeak-ng-data directory {data_dir}")
        out_dir = _fresh_dir(run_root / "data-out", work_dir, f"{what} {run} output")
        manifest_path = run_root / f"{what}-{run}-manifest.json"
        if manifest_path.exists() or _is_symlink(manifest_path):
            _fail(f"{what}: stale manifest {manifest_path}")
        _run_builder(
            data_builder,
            [
                "--input",
                str(data_dir),
                "--out-dir",
                str(out_dir),
                "--manifest-out",
                str(manifest_path),
                "--asset-version",
                asset_version,
                "--source-url",
                source_url,
                "--source-revision",
                source_revision,
            ],
            f"{what} {run}",
        )
        manifests.append(_read_json(manifest_path, f"{what} {run}"))
        out_dirs.append(out_dir)
    return _verify_double_build(manifests, out_dirs, what)


def _double_build_newfon_data(
    *,
    helper: Path,
    data_builder: Path,
    input_path: Path,
    work_dir: Path,
    root: Path,
    what: str,
    source_url: str,
    source_revision: str,
    asset_version: str,
    locale: str,
) -> tuple[dict[str, Any], list[dict[str, Any]]]:
    _fresh_dir(root, work_dir, f"{what} build root")
    manifests: list[dict[str, Any]] = []
    out_dirs: list[Path] = []
    for run in ("run1", "run2"):
        run_root = _fresh_dir(root / run, work_dir, f"{what} {run} root")
        payload_dir = run_root / "payload"
        payload_work = run_root / "payload-work"
        _run_builder(
            helper,
            [
                "--input",
                str(input_path),
                "--out-dir",
                str(payload_dir),
                "--work-dir",
                str(payload_work),
                "--locale",
                locale,
            ],
            f"{what} {run} payload",
        )
        out_dir = _fresh_dir(run_root / "data-out", work_dir, f"{what} {run} output")
        manifest_path = run_root / f"{what}-{run}-manifest.json"
        if manifest_path.exists() or _is_symlink(manifest_path):
            _fail(f"{what}: stale manifest {manifest_path}")
        _run_builder(
            data_builder,
            [
                "--input",
                str(payload_dir),
                "--out-dir",
                str(out_dir),
                "--manifest-out",
                str(manifest_path),
                "--asset-version",
                asset_version,
                "--source-url",
                source_url,
                "--source-revision",
                source_revision,
            ],
            f"{what} {run}",
        )
        manifests.append(_read_json(manifest_path, f"{what} {run}"))
        out_dirs.append(out_dir)
    return _verify_double_build(manifests, out_dirs, what)


def _descriptors_from_lock_entry(
    entry: dict[str, Any], what: str
) -> list[dict[str, Any]]:
    raw_inputs = entry.get("inputs")
    if not isinstance(raw_inputs, list) or not raw_inputs:
        _fail(f"{what}: lock entry has no inputs")
    descriptors: list[dict[str, Any]] = []
    for item in raw_inputs:
        if not isinstance(item, dict):
            _fail(f"{what}: invalid input in lock entry")
        fields = {}
        for key in ("id", "repo", "commit", "target", "url"):
            value = item.get(key)
            if not isinstance(value, str) or not value:
                _fail(f"{what}: input is missing {key}")
            fields[key] = value
        descriptors.append(
            _input_descriptor(
                input_id=fields["id"],
                repo=fields["repo"],
                commit=fields["commit"],
                target=fields["target"],
                url=fields["url"],
            )
        )
    return descriptors


def _espeak_compiled_data_ok(espeak_data: Path) -> bool:
    if _is_symlink(espeak_data) or not espeak_data.is_dir():
        return False
    required = (
        "phondata",
        "phonindex",
        "phontab",
        "phondata-manifest",
        "intonations",
    )
    for name in required:
        path = espeak_data / name
        if not path.is_file() or _is_symlink(path):
            return False
    voices = espeak_data / "voices"
    if not voices.is_dir() or _is_symlink(voices):
        return False
    try:
        has_voice = any(
            p.is_file() and not _is_symlink(p) for p in voices.iterdir()
        )
    except OSError:
        return False
    if not has_voice:
        return False
    try:
        has_dict = any(
            p.is_file()
            and not _is_symlink(p)
            and p.name.endswith("_dict")
            and p.name != "_dict"
            for p in espeak_data.iterdir()
        )
    except OSError:
        return False
    return has_dict


def _find_entry(lock: dict[str, Any], entry_id: str) -> Optional[dict[str, Any]]:
    for entry in lock.get("entries", []):
        if isinstance(entry, dict) and entry.get("id") == entry_id:
            return entry
    return None


def _replace_entry(lock: dict[str, Any], new_entry: dict[str, Any]) -> None:
    entries = lock.get("entries", [])
    for index, entry in enumerate(entries):
        if isinstance(entry, dict) and entry.get("id") == new_entry["id"]:
            entries[index] = new_entry
            entries.sort(key=lambda item: item["id"])
            return
    entries.append(new_entry)
    entries.sort(key=lambda item: item["id"])


def _inputs_sorted(inputs: list[dict[str, Any]]) -> list[dict[str, Any]]:
    result = sorted(inputs, key=lambda item: item["id"])
    if len({item["id"] for item in result}) != len(result):
        _fail("duplicate input ids after acquisition")
    if len({item["target"] for item in result}) != len(result):
        _fail("duplicate input targets after acquisition")
    return result


def pin_all(
    lock: dict[str, Any],
    *,
    work_dir: Path = DEFAULT_WORK_DIR,
    download_fn: Optional[Callable[[str, Path], None]] = None,
    no_network: bool = False,
    newfon_locale: str = "auto",
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Acquire/stage/build all inputs and return a new validated lock + summary."""
    lock_copy = json.loads(json.dumps(lock))
    _ensure_real_dir(work_dir, "pin work directory")
    cache_dir = _ensure_cache(work_dir / "cache")

    rhvoice_data_dir = work_dir / "rhvoice-data"
    espeak_data_dir = work_dir / "espeak-data"
    espeak_ng_data_dir = work_dir / "espeak-ng-data"
    newfon_data_dir = work_dir / "newfon-data"
    native_dir = work_dir / "native"
    _ensure_real_dir(rhvoice_data_dir, "rhvoice data work dir")
    _ensure_real_dir(espeak_data_dir, "espeak data work dir")
    _ensure_real_dir(espeak_ng_data_dir, "espeak-ng data work dir")
    _ensure_real_dir(newfon_data_dir, "newfon data work dir")
    _ensure_real_dir(native_dir, "native source work dir")

    summary: dict[str, Any] = {"inputs": {}, "outputs": {}}

    # ---- RHVoice submodules and data build ----
    try:
        rhvoice_repo = _ensure_rhvoice_repo(work_dir)
        submodules, gitlinks = _rhvoice_gitlinks(rhvoice_repo, RHVOICE_COMMIT)
        lang_commit, voice_commits, native_commits = _validate_rhvoice_submodules(
            submodules, gitlinks
        )
    except PinError as exc:
        _fail(f"rhvoice git metadata: {exc}")

    rhvoice_data_entry = _find_entry(lock_copy, "rhvoice-data")
    rhvoice_native_entry = _find_entry(lock_copy, "rhvoice-source")

    rhvoice_data_descriptors: list[dict[str, Any]] = [
        _input_descriptor(
            input_id=RHVOICE_LANGUAGE_INPUT_ID,
            repo=RHVOICE_LANGUAGE_REPO,
            commit=lang_commit,
            target=RHVOICE_LANGUAGE_TARGET,
            url=_github_archive_url(RHVOICE_LANGUAGE_REPO, lang_commit),
        )
    ]
    for slug in sorted(RHVOICE_VOICE_SUBMODULES):
        repo_name = RHVOICE_VOICE_SUBMODULES[slug]
        repo = f"RHVoice/{repo_name}"
        commit = voice_commits[slug]
        rhvoice_data_descriptors.append(
            _input_descriptor(
                input_id=f"rhvoice-voice-{slug}",
                repo=repo,
                commit=commit,
                target=f"voices/{slug}",
                url=_github_archive_url(repo, commit),
            )
        )
    rhvoice_data_pairs = [
        acquire_input(
            descriptor,
            entry=rhvoice_data_entry,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
        for descriptor in rhvoice_data_descriptors
    ]
    rhvoice_data_inputs = _inputs_sorted([pair[0] for pair in rhvoice_data_pairs])
    rhvoice_data_tree = _stage(
        rhvoice_data_pairs,
        rhvoice_data_dir / "staged",
        work_dir,
        "rhvoice data staging",
    )
    try:
        rpi.validate_staged_tree("rhvoice", "data", rhvoice_data_tree)
    except rpi.ResolveError as exc:
        _fail(f"rhvoice data staging: {exc}")
    rhvoice_manifest, rhvoice_artifacts = _double_build(
        builder=RHVOICE_DATA_BUILDER,
        input_path=rhvoice_data_tree,
        work_dir=work_dir,
        root=rhvoice_data_dir / "build",
        what="rhvoice-data",
        args=[
            "--source-url",
            RHVOICE_SOURCE_URL,
            "--source-revision",
            RHVOICE_TAG,
        ],
    )
    expected_ids = {
        "rhvoice-lang-ru",
        *[f"rhvoice-voice-{slug}" for slug in RHVOICE_VOICE_SUBMODULES],
    }
    actual_ids = {item["id"] for item in rhvoice_artifacts}
    if actual_ids != expected_ids:
        _fail(
            "rhvoice-data: built asset ids differ from expected: "
            f"missing={sorted(expected_ids - actual_ids)} extra={sorted(actual_ids - expected_ids)}"
        )
    if rhvoice_data_entry is not None:
        old_ids = {
            item.get("id")
            for item in rhvoice_data_entry.get("expected_artifacts", [])
            if isinstance(item, dict)
        }
        if old_ids and old_ids != expected_ids:
            _fail(
                "rhvoice-data: existing lock output ids differ from expected: "
                f"missing={sorted(expected_ids - old_ids)} extra={sorted(old_ids - expected_ids)}"
            )
    summary["inputs"]["rhvoice-data"] = [item["id"] for item in rhvoice_data_inputs]
    summary["outputs"]["rhvoice-data"] = {
        item["id"]: {"sha256": item["sha256"], "size": item["size"]}
        for item in rhvoice_artifacts
    }

    # ---- Classic eSpeak data build (orig + debian, fallback only if needed) ----
    espeak_data_entry = _find_entry(lock_copy, "espeak-data")
    espeak_data_descriptors = [
        _input_descriptor(
            input_id="espeak-orig",
            repo=ESPEAK_REPO,
            commit=ESPEAK_ORIG_COMMIT,
            target="source",
            url=ESPEAK_ORIG_URL,
        ),
        _input_descriptor(
            input_id="espeak-debian",
            repo=ESPEAK_REPO,
            commit=ESPEAK_DEBIAN_COMMIT,
            target="source/debian",
            url=ESPEAK_DEBIAN_URL,
        ),
    ]
    espeak_data_pairs = [
        acquire_input(
            descriptor,
            entry=espeak_data_entry,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
        for descriptor in espeak_data_descriptors
    ]
    espeak_data_tree = _stage(
        espeak_data_pairs,
        espeak_data_dir / "staged",
        work_dir,
        "espeak data staging",
    )
    try:
        compiled = rpi._find_espeak_data(espeak_data_tree)
    except rpi.ResolveError:
        compiled = None
    if compiled is None or not _espeak_compiled_data_ok(compiled):
        # Plan fallback: same-version snapshot espeak-data binary package.
        fallback_descriptor = _input_descriptor(
            input_id="espeak-data-bin",
            repo=ESPEAK_REPO,
            commit=ESPEAK_DEBIAN_COMMIT,
            target="fallback",
            url=ESPEAK_FALLBACK_DATA_URL,
        )
        fallback_pair = acquire_input(
            fallback_descriptor,
            entry=espeak_data_entry,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
        espeak_data_pairs.append(fallback_pair)
        espeak_data_tree = _stage(
            espeak_data_pairs,
            espeak_data_dir / "staged",
            work_dir,
            "espeak data staging",
        )
        try:
            compiled = rpi._find_espeak_data(espeak_data_tree)
        except rpi.ResolveError as exc:
            _fail(f"espeak data staging: {exc}")
        if not _espeak_compiled_data_ok(compiled):
            _fail("espeak data staging: fallback deb did not provide compiled espeak-data")
        summary["inputs"]["espeak-data-fallback"] = True
    espeak_data_inputs = _inputs_sorted([pair[0] for pair in espeak_data_pairs])
    espeak_manifest, espeak_artifacts = _double_build(
        builder=ESPEAK_DATA_BUILDER,
        input_path=compiled,
        work_dir=work_dir,
        root=espeak_data_dir / "build",
        what="espeak-data",
        args=[
            "--source-url",
            ESPEAK_SNAPSHOT_URL,
            "--source-revision",
            ESPEAK_VERSION,
        ],
        asset_version=ESPEAK_ASSET_VERSION,
    )
    if [item["id"] for item in espeak_artifacts] != ["espeak-data"]:
        _fail("espeak-data: builder did not produce expected espeak-data asset")
    summary["inputs"]["espeak-data"] = [item["id"] for item in espeak_data_inputs]
    summary["outputs"]["espeak-data"] = {
        item["id"]: {"sha256": item["sha256"], "size": item["size"]}
        for item in espeak_artifacts
    }

    # ---- Native RHVoice source staging ----
    rhvoice_native_descriptors: list[dict[str, Any]] = [
        _input_descriptor(
            input_id="rhvoice-source",
            repo="RHVoice/RHVoice",
            commit=RHVOICE_COMMIT,
            target="RHVoice",
            url=_github_archive_url("RHVoice/RHVoice", RHVOICE_COMMIT),
        )
    ]
    for spec in RHVOICE_NATIVE_SUBMODULES:
        native_info = native_commits[spec["id"]]
        rhvoice_native_descriptors.append(
            _input_descriptor(
                input_id=spec["id"],
                repo=native_info["repo"],
                commit=native_info["commit"],
                target=spec["target"],
                url=_github_archive_url(native_info["repo"], native_info["commit"]),
            )
        )
    rhvoice_native_pairs = [
        acquire_input(
            descriptor,
            entry=rhvoice_native_entry,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
        for descriptor in rhvoice_native_descriptors
    ]
    rhvoice_native_inputs = _inputs_sorted([pair[0] for pair in rhvoice_native_pairs])
    rhvoice_native_tree = _stage(
        rhvoice_native_pairs,
        native_dir / "rhvoice" / "staged",
        work_dir,
        "rhvoice native staging",
    )
    try:
        rpi.validate_staged_tree("rhvoice", "native", rhvoice_native_tree)
    except rpi.ResolveError as exc:
        _fail(f"rhvoice native staging: {exc}")
    summary["inputs"]["rhvoice-source"] = [item["id"] for item in rhvoice_native_inputs]

    # ---- Native eSpeak source staging ----
    espeak_native_entry = _find_entry(lock_copy, "espeak-native-source")
    espeak_native_descriptors = [
        _input_descriptor(
            input_id="espeak-orig",
            repo=ESPEAK_REPO,
            commit=ESPEAK_ORIG_COMMIT,
            target="espeak",
            url=ESPEAK_ORIG_URL,
        ),
        _input_descriptor(
            input_id="espeak-debian",
            repo=ESPEAK_REPO,
            commit=ESPEAK_DEBIAN_COMMIT,
            target="espeak/debian",
            url=ESPEAK_DEBIAN_URL,
        ),
    ]
    espeak_native_pairs = [
        acquire_input(
            descriptor,
            entry=espeak_native_entry,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
        for descriptor in espeak_native_descriptors
    ]
    espeak_native_inputs = _inputs_sorted([pair[0] for pair in espeak_native_pairs])
    espeak_native_tree = _stage(
        espeak_native_pairs,
        native_dir / "espeak" / "staged",
        work_dir,
        "espeak native staging",
    )
    try:
        rpi.validate_staged_tree("espeak", "native", espeak_native_tree)
    except rpi.ResolveError as exc:
        _fail(f"espeak native staging: {exc}")
    summary["inputs"]["espeak-native-source"] = [item["id"] for item in espeak_native_inputs]

    # ---- espeak-ng source and data asset ----
    espeak_ng_entry = _find_entry(lock_copy, "espeak-ng-data")
    if espeak_ng_entry is None:
        _fail("lock is missing entry 'espeak-ng-data'")
    espeak_ng_commit = _ls_remote_tag_commit(ESPEAK_NG_REPO_URL, ESPEAK_NG_TAG)
    espeak_ng_descriptor = _input_descriptor(
        input_id="espeak-ng-source",
        repo="espeak-ng/espeak-ng",
        commit=espeak_ng_commit,
        target="source",
        url=_github_archive_url("espeak-ng/espeak-ng", espeak_ng_commit),
    )
    espeak_ng_pair = acquire_input(
        espeak_ng_descriptor,
        entry=espeak_ng_entry,
        cache_dir=cache_dir,
        download_fn=download_fn,
        no_network=no_network,
    )
    espeak_ng_inputs = _inputs_sorted([espeak_ng_pair[0]])
    summary["inputs"]["espeak-ng-data"] = [item["id"] for item in espeak_ng_inputs]
    espeak_ng_tree = _stage(
        [espeak_ng_pair],
        espeak_ng_data_dir / "staged",
        work_dir,
        "espeak-ng data staging",
    )
    try:
        rpi.validate_staged_tree("espeak-ng", "data", espeak_ng_tree)
    except rpi.ResolveError as exc:
        _fail(f"espeak-ng data staging: {exc}")
    espeak_ng_manifest, espeak_ng_artifacts = _double_build_espeak_ng_data(
        native_builder=ESPEAK_NG_NATIVE_BUILDER,
        data_builder=ESPEAK_NG_DATA_BUILDER,
        input_path=espeak_ng_tree,
        work_dir=work_dir,
        root=espeak_ng_data_dir / "build",
        what="espeak-ng-data",
        source_url=ESPEAK_NG_SOURCE_URL,
        source_revision=espeak_ng_commit,
    )
    summary["outputs"]["espeak-ng-data"] = {
        item["id"]: {"archive": item["archive"], "sha256": item["sha256"], "size": item["size"]}
        for item in espeak_ng_artifacts
    }

    # ---- newfon source inputs and data asset ----
    newfon_data_entry = _find_entry(lock_copy, "newfon-rulex-data")
    if newfon_data_entry is None:
        _fail("lock is missing entry 'newfon-rulex-data'")
    newfon_descriptors = _descriptors_from_lock_entry(
        newfon_data_entry, "newfon-rulex-data"
    )
    newfon_pairs = [
        acquire_input(
            descriptor,
            entry=newfon_data_entry,
            cache_dir=cache_dir,
            download_fn=download_fn,
            no_network=no_network,
        )
        for descriptor in newfon_descriptors
    ]
    newfon_inputs = _inputs_sorted([pair[0] for pair in newfon_pairs])
    summary["inputs"]["newfon-rulex-data"] = [item["id"] for item in newfon_inputs]
    newfon_tree = _stage(
        newfon_pairs,
        newfon_data_dir / "staged",
        work_dir,
        "newfon data staging",
    )
    try:
        rpi.validate_staged_tree("newfon", "data", newfon_tree)
    except rpi.ResolveError as exc:
        _fail(f"newfon data staging: {exc}")
    newfon_commit = newfon_data_entry.get("commit")
    newfon_source_url = newfon_data_entry.get("source_url")
    if not isinstance(newfon_commit, str) or not pu.COMMIT_RE.match(newfon_commit):
        _fail("newfon-rulex-data: lock entry has invalid commit")
    if not isinstance(newfon_source_url, str) or not newfon_source_url:
        _fail("newfon-rulex-data: lock entry has invalid source_url")
    newfon_manifest, newfon_artifacts = _double_build_newfon_data(
        helper=NEWFON_PAYLOAD_HELPER,
        data_builder=NEWFON_DATA_BUILDER,
        input_path=newfon_tree,
        work_dir=work_dir,
        root=newfon_data_dir / "build",
        what="newfon-rulex-data",
        source_url=newfon_source_url,
        source_revision=newfon_commit,
        asset_version=NEWFON_DATA_VERSION,
        locale=newfon_locale,
    )
    summary["outputs"]["newfon-rulex-data"] = {
        item["id"]: {"archive": item["archive"], "sha256": item["sha256"], "size": item["size"]}
        for item in newfon_artifacts
    }

    # ---- Update lock entries with real pins ----
    if rhvoice_data_entry is None:
        _fail("lock is missing entry 'rhvoice-data'")
    new_rhvoice_data = dict(rhvoice_data_entry)
    new_rhvoice_data["inputs"] = rhvoice_data_inputs
    new_rhvoice_data["expected_artifacts"] = rhvoice_artifacts
    new_rhvoice_data["needs_pin"] = False
    new_rhvoice_data.pop("needs_pin", None)
    new_rhvoice_data["notes"] = (
        "Shipped catalog-hosted RHVoice language and 18 Russian voice data assets "
        "built by rhvoice-data-build-v1 from pinned RHVoice 1.18.5 submodule "
        "archives (exact gitlink commits), double-built deterministically; outputs "
        "are versioned archives pinned in expected_artifacts."
    )
    _replace_entry(lock_copy, new_rhvoice_data)

    if espeak_data_entry is None:
        _fail("lock is missing entry 'espeak-data'")
    new_espeak_data = dict(espeak_data_entry)
    new_espeak_data["inputs"] = espeak_data_inputs
    new_espeak_data["expected_artifacts"] = espeak_artifacts
    new_espeak_data["ref"] = ESPEAK_UPSTREAM_REF
    new_espeak_data["source_url"] = ESPEAK_SNAPSHOT_URL
    new_espeak_data["notes"] = (
        "Shipped classic eSpeak data (espeak-data) built by espeak-classic-data-build-v1 "
        f"from Debian snapshot source {ESPEAK_VERSION} (orig + debian tar); "
        "double-built deterministically and output pinned in expected_artifacts."
    )
    _replace_entry(lock_copy, new_espeak_data)

    if rhvoice_native_entry is None:
        _fail("lock is missing entry 'rhvoice-source'")
    new_rhvoice_source = dict(rhvoice_native_entry)
    new_rhvoice_source["inputs"] = rhvoice_native_inputs
    new_rhvoice_source["notes"] = (
        "Upstream 1.18.5 publishes only fdroid.txt and source archives; native "
        "source inputs pin the tag archive plus the CMake-required CCache and "
        "sanitizers submodules. Voices/language data and bundled native libraries "
        "are built in CI through the pinned baseline matrix; catalog data outputs "
        "are tracked by rhvoice-data."
    )
    _replace_entry(lock_copy, new_rhvoice_source)

    if espeak_native_entry is None:
        new_espeak_native = {
            "id": "espeak-native-source",
            "kind": "source",
            "repo": ESPEAK_REPO,
            "ref": ESPEAK_UPSTREAM_REF,
            "source_url": ESPEAK_SNAPSHOT_URL,
            "license": "GPL-3.0-or-later (classic espeak source per Debian copyright; metadata only, no gate)",
            "watched": "debian",
            "expected_artifacts": [],
            "build_recipe_id": "espeak-native-source-build-v1",
            "notes": (
                f"Native classic espeak source inputs for Debian snapshot {ESPEAK_VERSION} "
                "(orig + debian tar); used to build libespeak for the espeak engine."
            ),
        }
    else:
        new_espeak_native = dict(espeak_native_entry)
    new_espeak_native["inputs"] = espeak_native_inputs
    new_espeak_native["ref"] = ESPEAK_UPSTREAM_REF
    new_espeak_native["source_url"] = ESPEAK_SNAPSHOT_URL
    _replace_entry(lock_copy, new_espeak_native)

    new_espeak_ng = dict(espeak_ng_entry)
    new_espeak_ng["inputs"] = espeak_ng_inputs
    new_espeak_ng["ref"] = ESPEAK_NG_TAG
    new_espeak_ng["commit"] = espeak_ng_commit
    new_espeak_ng["source_url"] = ESPEAK_NG_SOURCE_URL
    new_espeak_ng["artifact_source"] = "built"
    new_espeak_ng["expected_artifacts"] = espeak_ng_artifacts
    new_espeak_ng.pop("needs_pin", None)
    new_espeak_ng["notes"] = (
        "espeak-ng-data catalog data asset source (recipe espeak-ng-data-build-v1): "
        "pinned espeak-ng 1.52.0 source; output pinned from two identical local builds "
        "of the native espeak-ng data stage and scripts/build_espeak_ng_data_asset.py."
    )
    _replace_entry(lock_copy, new_espeak_ng)

    new_newfon_data = dict(newfon_data_entry)
    new_newfon_data["inputs"] = newfon_inputs
    new_newfon_data["artifact_source"] = "built"
    new_newfon_data["expected_artifacts"] = newfon_artifacts
    new_newfon_data.pop("needs_pin", None)
    new_newfon_data["notes"] = (
        "newfon-rulex-data catalog data asset source (recipe newfon-rulex-data-build-v1): "
        "pinned newfon V2026.10.26 source tree with Newfon_core, rulex and lmdb inputs. "
        "Catalog asset id newfon-rulex-data, asset version 0.5.0; outputs pinned from two "
        "identical local payload builds and scripts/build_newfon_data_asset.py."
    )
    _replace_entry(lock_copy, new_newfon_data)

    errors = pu.validate_lock(lock_copy)
    if errors:
        _fail(f"updated lock is invalid: {errors[0]}")
    pending = pu.pending_pin_report(lock_copy)
    if pending["total"]:
        _fail(f"updated lock still has pending pins: {pending}")
    summary["lock"] = "validated"
    return lock_copy, summary


def _write_lock_atomic(path: Path, lock: dict[str, Any]) -> None:
    errors = pu.validate_lock(lock)
    if errors:
        _fail(f"refusing to write invalid lock: {errors[0]}")
    pending = pu.pending_pin_report(lock)
    if pending["total"]:
        _fail(f"refusing to write lock with pending pins: {pending}")
    text = json.dumps(lock, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    if _is_symlink(path):
        _fail(f"refusing to write symlink lock path {path}")
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        _fail(f"cannot create lock directory {path.parent}: {exc}")
    fd, tmp_name = tempfile.mkstemp(prefix=".upstreams-", dir=str(path.parent))
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
        try:
            dir_fd = os.open(str(path.parent), os.O_DIRECTORY)
            try:
                os.fsync(dir_fd)
            finally:
                os.close(dir_fd)
        except OSError:
            pass
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def _write_summary(path: Path, summary: dict[str, Any]) -> None:
    if _is_symlink(path):
        _fail(f"refusing to write symlink summary path {path}")
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        _fail(f"cannot create summary directory {path.parent}: {exc}")
    fd, tmp_name = tempfile.mkstemp(prefix=".pin-summary-", dir=str(path.parent))
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(json.dumps(summary, indent=2, sort_keys=True, ensure_ascii=False) + "\n")
            fh.flush()
            os.fsync(fh.fileno())
        os.chmod(tmp, 0o644)
        os.replace(tmp, path)
    except Exception:
        try:
            tmp.unlink()
        except OSError:
            pass
        raise


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
    )
    parser.add_argument("--lock", default=str(DEFAULT_LOCK), help="upstream lock path")
    parser.add_argument(
        "--work-dir",
        default=str(DEFAULT_WORK_DIR),
        help=f"scratch/cache directory (default: {DEFAULT_WORK_DIR})",
    )
    parser.add_argument(
        "--write-lock",
        action="store_true",
        help="atomically write the acquired pins to --lock (review diff afterwards)",
    )
    parser.add_argument(
        "--summary-out",
        default=None,
        help="optional JSON acquisition summary path",
    )
    parser.add_argument(
        "--newfon-locale",
        default="auto",
        help=(
            "newfon ru_RU.KOI8-R locale source: 'auto', 'none', or a reference "
            "locale directory (default: auto; CI pins with Ubuntu 24.04 locales)"
        ),
    )
    return parser


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        lock_path = Path(args.lock)
        lock = pu.load_lock(lock_path)
        work_dir = Path(args.work_dir)
        new_lock, summary = pin_all(
            lock, work_dir=work_dir, newfon_locale=args.newfon_locale
        )
        summary_path = (
            Path(args.summary_out)
            if args.summary_out
            else work_dir / "pin-summary.json"
        )
        _write_summary(summary_path, summary)
        if args.write_lock:
            _write_lock_atomic(lock_path, new_lock)
        print(
            f"{'wrote' if args.write_lock else 'validated candidate for'} {lock_path}: "
            f"{len(new_lock['entries'])} entries, 0 needs_pin"
        )
        print(f"summary: {summary_path}")
        return 0
    except (pu.LockError, PinError, rpi.ResolveError, OSError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    raise SystemExit(main())
