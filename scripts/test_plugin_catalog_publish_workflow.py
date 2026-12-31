#!/usr/bin/env python3
"""Local dry simulation for the plugin-catalog publish workflow.

Validates workflow YAML and shell syntax, exercises the frozen legacy schema-1
inventory helpers, and runs the workflow preflight/post-publish Python blocks
against a synthetic 10-asset release state with an ephemeral fake ``gh``.  No
network, signing key, or real release is touched.
"""
from __future__ import annotations

import copy
import hashlib
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
WORKFLOW = REPO_ROOT / ".github" / "workflows" / "plugin-catalog-publish.yml"
SCRIPTS_DIR = REPO_ROOT / "scripts"
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

# Snapshot of the live plugin-catalog release legacy schema-1 assets.
LIVE_FROZEN_LEGACY = {
    "plugin-index.json": {
        "size": 21880,
        "sha256": "5623655bc0d4c1bb4c1092b3de61d8359a176dcd941f2915da5049e597bbbfb5",
    },
    "plugin-index.json.sig": {
        "size": 140,
        "sha256": "9bfcca7d465ca07a0570cb402161f063824edda60e25c4c9f9ca7a9feb8ed76e",
    },
    "espeak-1.0.0-linux-amd64.tar.gz": {
        "size": 9768855,
        "sha256": "99763b67cc7cccafe6c09205de563b715bdba304cb7e5882339cc708c6bbd610",
    },
    "espeak-1.0.0-linux-amd64.tar.gz.sha256": {
        "size": 98,
        "sha256": "6b80d3dc294d8227ec9a89b4b35a31484d97f437a945d7b0fcde2d79dae2003b",
    },
    "newfon-0.3.0-linux-amd64.tar.gz": {
        "size": 10613773,
        "sha256": "d17b494b50df763d82e6295c4c27cb6ed97bc7be60b3aeb5dda914bb83c6d125",
    },
    "newfon-0.3.0-linux-amd64.tar.gz.sha256": {
        "size": 98,
        "sha256": "76374d82318b11da56d5430393dc7717707d1a4138fd3172d48a73519d3f039f",
    },
    "piper-1.0.0-linux-amd64.tar.gz": {
        "size": 19555573,
        "sha256": "4687ab5802e016809615a197b761d9f4f8451052e9c751a8c4f327c8470e90be",
    },
    "piper-1.0.0-linux-amd64.tar.gz.sha256": {
        "size": 97,
        "sha256": "655df775185a6cf0e63d878127e4c492cf17da824a1b44979ef45a431d8aa66e",
    },
    "rhvoice-1.0.1-linux-amd64.tar.gz": {
        "size": 9743050,
        "sha256": "179b838596bcd3ced6326786d03618965b9a93f50471c03cdb3d78a384d86201",
    },
    "rhvoice-1.0.1-linux-amd64.tar.gz.sha256": {
        "size": 99,
        "sha256": "ed56e600b952bddee5511dbcdf8842f9b51dc5528f6fc77ea6f9e3fcee66d59f",
    },
}

RELEASE_ID = 494053678
V1_IDS = {
    "plugin-index.json": 927582617,
    "plugin-index.json.sig": 927582607,
}

FAKE_GH = r'''#!/usr/bin/env python3
import hashlib
import json
import os
import sys
from pathlib import Path

STATE = Path(os.environ["FAKE_GH_STATE"])


def load():
    return json.loads(STATE.read_text(encoding="utf-8"))


def save(state):
    STATE.write_text(json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def sha256_file(path):
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def die(message):
    print(message, file=sys.stderr)
    raise SystemExit(1)


args = sys.argv[1:]
state = load()
if args[:2] == ["api", "repos/Ravino/voicego/releases/tags/plugin-catalog"]:
    print(json.dumps({
        "id": state["release_id"],
        "tag_name": "plugin-catalog",
        "draft": False,
        "prerelease": False,
        "name": "voicego plugin catalog",
    }))
    raise SystemExit(0)
if args[:1] == ["api"] and len(args) == 2 and "/releases/" in args[1] and "/assets?" in args[1]:
    asset_path = args[1]
    query = asset_path.split("?", 1)[1]
    params = dict(part.split("=", 1) for part in query.split("&") if "=" in part)
    page = int(params.get("page", "1"))
    per_page = int(params.get("per_page", "100"))
    start = (page - 1) * per_page
    print(json.dumps(state["assets"][start:start + per_page]))
    raise SystemExit(0)
if args[:2] == ["release", "upload"]:
    if len(args) < 3:
        die("fake gh: release upload missing tag")
    tag = args[2]
    if tag != "plugin-catalog":
        die(f"fake gh: unexpected tag {tag!r}")
    clobber = False
    files = []
    idx = 3
    while idx < len(args):
        arg = args[idx]
        if arg == "--repo":
            idx += 2
            continue
        if arg == "--clobber":
            clobber = True
            idx += 1
            continue
        files.append(arg)
        idx += 1
    if not files:
        die("fake gh: release upload has no files")
    frozen = set(state["frozen_names"])
    by_name = {asset["name"]: asset for asset in state["assets"]}
    for file_arg in files:
        path = Path(file_arg)
        if not path.is_file():
            die(f"fake gh: missing upload file {path}")
        name = path.name
        if name in frozen:
            die(f"fake gh: refusing upload of frozen legacy asset {name}")
        if name in by_name and not clobber:
            die(f"fake gh: asset {name} already exists (use --clobber)")
        entry = {
            "id": state["next_id"],
            "name": name,
            "size": path.stat().st_size,
            "digest": "sha256:" + sha256_file(path),
            "updated_at": "2026-12-23T12:00:00Z",
        }
        state["next_id"] += 1
        state["assets"] = [a for a in state["assets"] if a["name"] != name] + [entry]
        by_name[name] = entry
        state.setdefault("uploads", []).append({"name": name, "clobber": clobber})
    save(state)
    print(f"fake gh: uploaded {len(files)} asset(s)")
    raise SystemExit(0)
if args[:2] == ["release", "download"]:
    die("fake gh: release download is not modeled; fixtures provide API digests")
die(f"fake gh: unsupported command {args!r}")
'''


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def write_bytes(path: Path, data: bytes) -> dict:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    return {"sha256": sha256_bytes(data), "size": len(data)}


def extract_heredoc(run: str, occurrence: int = 0) -> str:
    marker = "python3 -B - <<'PY'\n"
    parts = run.split(marker)
    if len(parts) <= occurrence + 1:
        raise AssertionError("workflow run block has no python heredoc")
    body = parts[occurrence + 1]
    end = body.find("\nPY")
    if end < 0:
        raise AssertionError("workflow python heredoc is unterminated")
    return body[:end] + "\n"


def load_workflow():
    import yaml

    data = yaml.safe_load(WORKFLOW.read_text(encoding="utf-8"))
    if not isinstance(data, dict) or not isinstance(data.get("jobs"), dict):
        raise AssertionError("workflow YAML did not parse into jobs")
    return data


def find_step(workflow: dict, job: str, name: str) -> dict:
    for step in workflow["jobs"][job].get("steps", []):
        if step.get("name") == name:
            return step
    raise AssertionError(f"workflow step {name!r} not found in job {job!r}")


def make_legacy_assets() -> list[dict]:
    assets = []
    next_id = 930000001
    for index, (name, entry) in enumerate(LIVE_FROZEN_LEGACY.items()):
        asset_id = V1_IDS.get(name, next_id)
        if name not in V1_IDS:
            next_id += 1
        assets.append(
            {
                "id": asset_id,
                "name": name,
                "size": entry["size"],
                "digest": "sha256:" + entry["sha256"],
                "updated_at": "2026-12-23T11:19:25Z",
            }
        )
    return assets


def build_fixture(workspace: Path) -> dict:
    scripts = workspace / "scripts"
    scripts.mkdir(parents=True, exist_ok=True)
    for name in (
        "build_plugin_catalog.py",
        "plugin_build_revisions.py",
        "plugin_catalog_legacy_release.py",
        "plugin_catalog_common.py",
        "plugin_catalog_metadata.py",
        "vg_tmp.py",
    ):
        shutil.copy2(SCRIPTS_DIR / name, scripts / name)

    signed = workspace / "build" / "catalog-signed"
    signed.mkdir(parents=True, exist_ok=True)
    stage = workspace / "build" / "plugin-catalog-build"
    data_stage = stage / "data-assets"
    (data_stage / "rhvoice").mkdir(parents=True, exist_ok=True)
    (data_stage / "espeak").mkdir(parents=True, exist_ok=True)
    (data_stage / "espeak-ng").mkdir(parents=True, exist_ok=True)
    (data_stage / "newfon").mkdir(parents=True, exist_ok=True)
    (data_stage / "granit").mkdir(parents=True, exist_ok=True)
    (data_stage / "lumen").mkdir(parents=True, exist_ok=True)
    (data_stage / "vesper").mkdir(parents=True, exist_ok=True)
    (data_stage / "zarya").mkdir(parents=True, exist_ok=True)
    (data_stage / "kadet").mkdir(parents=True, exist_ok=True)
    (data_stage / "largo").mkdir(parents=True, exist_ok=True)
    (data_stage / "tremola").mkdir(parents=True, exist_ok=True)
    (data_stage / "piper-streaming").mkdir(parents=True, exist_ok=True)

    write_bytes(signed / "plugin-index-v2.json", b'{"schema_version":2,"fixture":true}\n')
    write_bytes(signed / "plugin-index-v2.json.sig", b"fixture-signature-bytes\n")

    engine_bundles = tuple(
        f"{engine}-{version}-linux-{arch}.tar.gz"
        for arch in ("amd64", "arm64")
        for engine, version in (
            ("espeak", "1.0.1"),
            ("espeak-ng", "1.0.0"),
            ("rhvoice", "1.0.2"),
            ("newfon", "0.6.0"),
            ("piper", "1.1.0"),
            ("piper-streaming", "1.0.0"),
            ("granit", "1.0.0"),
            ("lumen", "1.0.1"),
            ("vesper", "1.0.1"),
            ("zarya", "1.0.0"),
            ("kadet", "1.0.0"),
            ("largo", "1.0.0"),
            ("tremola", "1.0.0"),
        )
    )
    for name in engine_bundles:
        info = write_bytes(signed / name, f"fixture bundle {name}\n".encode("ascii"))
        write_bytes(
            signed / (name + ".sha256"),
            f"{info['sha256']}  {name}\n".encode("ascii"),
        )

    rhvoice_entries = []
    for asset_id in ("rhvoice-lang-ru", "rhvoice-voice-anna"):
        archive = f"{asset_id}-1.0.0.tar.gz"
        info = write_bytes(signed / archive, f"fixture data {archive}\n".encode("ascii"))
        write_bytes(
            signed / (archive + ".sha256"),
            f"{info['sha256']}  {archive}\n".encode("ascii"),
        )
        rhvoice_entries.append(
            {
                "id": asset_id,
                "asset_version": "1.0.0",
                "archive": archive,
                "sha256": info["sha256"],
                "size": info["size"],
            }
        )
    espeak_archive = "espeak-data-1.0.0.tar.gz"
    espeak_info = write_bytes(
        signed / espeak_archive, b"fixture espeak data archive\n"
    )
    write_bytes(
        signed / (espeak_archive + ".sha256"),
        f"{espeak_info['sha256']}  {espeak_archive}\n".encode("ascii"),
    )
    (data_stage / "rhvoice" / "rhvoice-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "rhvoice",
                "recipe": "rhvoice-data-build-v1",
                "assets": rhvoice_entries,
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )
    (data_stage / "espeak" / "espeak-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "espeak",
                "recipe": "espeak-classic-data-build-v1",
                "assets": [
                    {
                        "id": "espeak-data",
                        "asset_version": "1.0.0",
                        "archive": espeak_archive,
                        "sha256": espeak_info["sha256"],
                        "size": espeak_info["size"],
                    }
                ],
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )
    espeak_ng_archive = "espeak-ng-data-1.0.0.tar.gz"
    espeak_ng_info = write_bytes(
        signed / espeak_ng_archive, b"fixture espeak-ng data archive\n"
    )
    write_bytes(
        signed / (espeak_ng_archive + ".sha256"),
        f"{espeak_ng_info['sha256']}  {espeak_ng_archive}\n".encode("ascii"),
    )
    (data_stage / "espeak-ng" / "espeak-ng-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "espeak-ng",
                "recipe": "espeak-ng-data-build-v1",
                "assets": [
                    {
                        "id": "espeak-ng-data",
                        "asset_version": "1.0.0",
                        "archive": espeak_ng_archive,
                        "sha256": espeak_ng_info["sha256"],
                        "size": espeak_ng_info["size"],
                    }
                ],
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )

    newfon_archive = "newfon-rulex-data-0.5.0.tar.gz"
    newfon_info = write_bytes(
        signed / newfon_archive, b"fixture newfon data archive\n"
    )
    write_bytes(
        signed / (newfon_archive + ".sha256"),
        f"{newfon_info['sha256']}  {newfon_archive}\n".encode("ascii"),
    )
    (data_stage / "newfon" / "newfon-rulex-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "newfon",
                "recipe": "newfon-rulex-data-build-v1",
                "assets": [
                    {
                        "id": "newfon-rulex-data",
                        "asset_version": "0.5.0",
                        "archive": newfon_archive,
                        "sha256": newfon_info["sha256"],
                        "size": newfon_info["size"],
                    }
                ],
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )

    granit_entries = []
    for pack in ("miron16ct", "miron16", "miron11"):
        asset_id = f"granit-voice-{pack}"
        archive = f"{asset_id}-1.0.0.tar.gz"
        info = write_bytes(
            signed / archive, f"fixture granit voice data {archive}\n".encode("ascii")
        )
        write_bytes(
            signed / (archive + ".sha256"),
            f"{info['sha256']}  {archive}\n".encode("ascii"),
        )
        granit_entries.append(
            {
                "id": asset_id,
                "asset_version": "1.0.0",
                "archive": archive,
                "sha256": info["sha256"],
                "size": info["size"],
            }
        )
    (data_stage / "granit" / "granit-voice-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "granit",
                "recipe": "granit-voice-pack-release-v1",
                "assets": granit_entries,
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )

    voice_engine_fixtures = (
        ("lumen", "lumen-voice-pack-release-v1", ("yar", "yar_premium", "kira", "kira_premium", "mila", "mila_premium")),
        ("vesper", "vesper-voice-pack-release-v1", ("mark", "taya")),
        ("zarya", "zarya-voice-pack-release-v1", ("sonya",)),
        ("kadet", "kadet-voice-pack-release-v1", ("egor",)),
        ("largo", "largo-voice-pack-release-v1", ("lina", "dan")),
        ("tremola", "tremola-voice-pack-release-v1", ("full",)),
    )
    for engine, recipe, packs in voice_engine_fixtures:
        entries = []
        for pack in packs:
            asset_id = f"{engine}-voice-{pack}"
            archive = f"{asset_id}-1.0.0.tar.gz"
            info = write_bytes(
                signed / archive,
                f"fixture {engine} voice data {archive}\n".encode("ascii"),
            )
            write_bytes(
                signed / (archive + ".sha256"),
                f"{info['sha256']}  {archive}\n".encode("ascii"),
            )
            entries.append(
                {
                    "id": asset_id,
                    "asset_version": "1.0.0",
                    "archive": archive,
                    "sha256": info["sha256"],
                    "size": info["size"],
                }
            )
        (data_stage / engine / f"{engine}-voice-data-manifest.json").write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "engine": engine,
                    "recipe": recipe,
                    "assets": entries,
                },
                indent=2,
                sort_keys=True,
            )
            + "\n",
            encoding="utf-8",
        )

    streaming_voices = (
        "de_DE-thorsten-medium",
        "en_US-amy-low",
        "en_US-lessac-medium",
        "ru_RU-dmitri-medium",
        "ru_RU-irina-medium",
    )
    streaming_entries = []
    for voice in streaming_voices:
        asset_id = f"piper-streaming-{voice}"
        archive = f"{asset_id}-1.0.0.tar.gz"
        info = write_bytes(
            signed / archive, f"fixture streaming data {archive}\n".encode("ascii")
        )
        write_bytes(
            signed / (archive + ".sha256"),
            f"{info['sha256']}  {archive}\n".encode("ascii"),
        )
        streaming_entries.append(
            {
                "id": asset_id,
                "asset_version": "1.0.0",
                "archive": archive,
                "sha256": info["sha256"],
                "size": info["size"],
            }
        )
    (data_stage / "piper-streaming" / "piper-streaming-models-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "piper-streaming",
                "recipe": "split-streaming-bundle-v1",
                "assets": streaming_entries,
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )

    lines = []
    for path in sorted(signed.iterdir()):
        if path.name == "SHA256SUMS":
            continue
        lines.append(f"{sha256_bytes(path.read_bytes())}  {path.name}\n")
    (signed / "SHA256SUMS").write_text("".join(lines), encoding="ascii")

    fake_bin = workspace / "fakebin"
    fake_bin.mkdir()
    fake_gh = fake_bin / "gh"
    fake_gh.write_text(FAKE_GH, encoding="utf-8")
    fake_gh.chmod(0o755)

    state_path = workspace / "fake-release.json"
    state = {
        "release_id": RELEASE_ID,
        "next_id": 950000001,
        "frozen_names": sorted(LIVE_FROZEN_LEGACY),
        "assets": make_legacy_assets(),
        "uploads": [],
    }
    state_path.write_text(json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8")
    return {
        "workspace": workspace,
        "signed": signed,
        "state_path": state_path,
        "env": {
            "PATH": f"{fake_bin}:{os.environ.get('PATH', '')}",
            "PYTHONDONTWRITEBYTECODE": "1",
            "FAKE_GH_STATE": str(state_path),
            "CATALOG_RELEASE_TAG": "plugin-catalog",
            "CATALOG_RELEASE_REPO": "Ravino/voicego",
            "GH_REPO": "Ravino/voicego",
            "GH_TOKEN": "fixture-token",
        },
    }


def run_workflow_python(fixture: dict, script: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        [sys.executable, "-B", "-"],
        input=script,
        cwd=fixture["workspace"],
        env=fixture["env"],
        text=True,
        capture_output=True,
        check=False,
    )


def read_release(fixture: dict) -> dict:
    return json.loads(fixture["state_path"].read_text(encoding="utf-8"))


def write_release(fixture: dict, state: dict) -> None:
    fixture["state_path"].write_text(
        json.dumps(state, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )


def expect_success(proc: subprocess.CompletedProcess, label: str, needle: str = "") -> None:
    if proc.returncode != 0:
        raise AssertionError(
            f"{label} failed (rc={proc.returncode}):\nstdout={proc.stdout[-2000:]}\n"
            f"stderr={proc.stderr[-2000:]}"
        )
    if needle and needle not in proc.stdout:
        raise AssertionError(f"{label} missing output {needle!r}: {proc.stdout!r}")


def expect_failure(proc: subprocess.CompletedProcess, label: str, needle: str) -> None:
    if proc.returncode == 0:
        raise AssertionError(f"{label} unexpectedly succeeded: {proc.stdout!r}")
    combined = proc.stdout + proc.stderr
    if needle not in combined:
        raise AssertionError(
            f"{label} did not report {needle!r}:\nstdout={proc.stdout[-2000:]}\n"
            f"stderr={proc.stderr[-2000:]}"
        )


def test_inventory_and_helper_fail_closed(tmp_root: Path) -> None:
    sys.path.insert(0, str(SCRIPTS_DIR))
    import plugin_catalog_legacy_release as legacy

    inventory = legacy.load_frozen_legacy_inventory()
    if inventory != LIVE_FROZEN_LEGACY:
        raise AssertionError("frozen legacy inventory differs from the 10-asset live snapshot")
    if legacy.asset_fingerprint({"id": 1, "size": 2, "digest": "d", "updated_at": "t"}) != {
        "id": 1,
        "size": 2,
        "digest": "d",
        "updated_at": "t",
    }:
        raise AssertionError("asset_fingerprint mismatch")

    missing = tmp_root / "missing-builder"
    missing.mkdir()
    shutil.copy2(
        SCRIPTS_DIR / "plugin_catalog_legacy_release.py",
        missing / "plugin_catalog_legacy_release.py",
    )
    proc = subprocess.run(
        [
            sys.executable,
            "-B",
            "-c",
            "import sys; sys.path.insert(0, sys.argv[1]); "
            "import plugin_catalog_legacy_release as l; l.load_frozen_legacy_inventory()",
            str(missing),
        ],
        text=True,
        capture_output=True,
        check=False,
    )
    if proc.returncode == 0 or "missing frozen legacy inventory source" not in (
        proc.stdout + proc.stderr
    ):
        raise AssertionError("helper did not fail closed when builder inventory is missing")
    print("inventory/helper: 10 live entries loaded; missing-helper fails closed")


def test_yaml_and_shell_syntax(workflow: dict, tmp_root: Path) -> None:
    shell_dir = tmp_root / "shell-check"
    shell_dir.mkdir()
    count = 0
    for job_name, job in workflow["jobs"].items():
        for step in job.get("steps", []):
            run = step.get("run")
            if not isinstance(run, str):
                continue
            script_path = shell_dir / f"{count:03d}-{job_name}.sh"
            script_path.write_text(run, encoding="utf-8")
            proc = subprocess.run(
                ["bash", "-n", str(script_path)],
                text=True,
                capture_output=True,
                check=False,
            )
            if proc.returncode != 0:
                raise AssertionError(
                    f"bash -n failed for {job_name}/{step.get('name')}: {proc.stderr}"
                )
            count += 1
    if count == 0:
        raise AssertionError("workflow has no run blocks checked")
    print(f"yaml/shell: parsed {len(workflow['jobs'])} jobs; bash -n passed {count} run blocks")


def test_pinned_build_revisions(workflow: dict) -> None:
    all_runs: list[tuple[str, str, str]] = []
    for job_name, job in workflow["jobs"].items():
        for step in job.get("steps", []):
            run = step.get("run")
            if isinstance(run, str):
                all_runs.append((job_name, step.get("name", ""), run))
    for job_name, step_name, run in all_runs:
        if "--revision" in run and "GITHUB_SHA" in run:
            if re.search(r"--revision\s+[\"']?\$\{?GITHUB_SHA", run):
                raise AssertionError(
                    f"{job_name}/{step_name} still passes GITHUB_SHA as --revision"
                )
    native_step = find_step(
        workflow, "build-native", "Build native bundle twice and compare determinism"
    )
    native_run = native_step["run"]
    expected_resolve = (
        'python3 scripts/plugin_build_revisions.py resolve '
        '--engine "${ENGINE}" --repo .'
    )
    if expected_resolve not in native_run:
        raise AssertionError("native build step does not resolve pinned revision")
    if 'test -n "${resolved_revision}"' not in native_run:
        raise AssertionError("native build step does not validate resolved revision")
    if '--revision "${resolved_revision}"' not in native_run:
        raise AssertionError("native builder is not passed the resolved revision")

    catalog_steps = [
        (job_name, step_name, run)
        for job_name, step_name, run in all_runs
        if "build_plugin_catalog.py" in run
    ]
    if len(catalog_steps) != 5:
        raise AssertionError(
            f"expected 5 catalog build steps, found {len(catalog_steps)}"
        )
    for job_name, step_name, run in catalog_steps:
        if "--require-pinned-revisions" not in run:
            raise AssertionError(
                f"{job_name}/{step_name} catalog build lacks --require-pinned-revisions"
            )
        if re.search(r"--revision(?=\s)", run):
            raise AssertionError(
                f"{job_name}/{step_name} catalog build still passes --revision"
            )
        if "--revision-pins" in run:
            raise AssertionError(
                f"{job_name}/{step_name} catalog build overrides --revision-pins"
            )
    verify_lock_runs = [
        run
        for job_name, _step_name, run in all_runs
        if job_name == "verify-lock"
    ]
    if not any(
        "plugin_build_revisions.py check-lock" in run
        and "for engine in granit lumen vesper zarya kadet largo tremola newfon" in run
        and '--engine "${engine}"' in run
        for run in verify_lock_runs
    ):
        raise AssertionError("verify-lock does not cross-check the external engine pins")
    rows = workflow["jobs"]["build-native"]["strategy"]["matrix"]["include"]
    if len(rows) != 26:
        raise AssertionError(f"expected 26 native matrix rows, found {len(rows)}")
    for engine in ("granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola"):
        engine_rows = {(r["engine"], r["arch"]) for r in rows if r["engine"] == engine}
        if engine_rows != {(engine, "amd64"), (engine, "arm64")}:
            raise AssertionError(f"{engine} matrix rows mismatch: {engine_rows!r}")
    prepare_run = find_step(workflow, "build-native", "Prepare pinned native inputs")["run"]
    if (
        "resolve_plugin_inputs.py engine" not in prepare_run
        or "granit|lumen|vesper|zarya|kadet|newfon|largo|tremola)" not in prepare_run
        or '--engine "${ENGINE}"' not in prepare_run
    ):
        raise AssertionError("build-native does not resolve the external engine inputs")
    print(
        "pinned revisions: native builder resolves per-engine pin; all 10 catalog "
        "builds require pinned revisions, never stamp GITHUB_SHA, and cross-check "
        "the external engine lock pins"
    )


def test_protected_environment_order(workflow: dict) -> None:
    job = workflow["jobs"]["sign-publish"]
    if job.get("environment") != "plugin-catalog":
        raise AssertionError("sign-publish protected environment changed")
    if job.get("needs") != [
        "verify-lock",
        "build-native",
        "build-data-and-catalog",
        "verify-reproduce",
        "smoke",
    ]:
        raise AssertionError("sign-publish needs changed")
    repro = workflow["jobs"].get("verify-reproduce")
    if repro is None:
        raise AssertionError("verify-reproduce job missing")
    if "environment" in repro:
        raise AssertionError("verify-reproduce must not use a protected environment")
    if repro.get("permissions") != {"contents": "read"}:
        raise AssertionError("verify-reproduce must stay read-only")
    if repro.get("needs") != [
        "verify-lock",
        "build-native",
        "build-data-and-catalog",
    ]:
        raise AssertionError("verify-reproduce needs changed")
    if "smoke" not in job["needs"] or "verify-reproduce" not in job["needs"]:
        raise AssertionError("publish must wait for smoke and reproduction")
    for job_name, job_def in workflow["jobs"].items():
        blob = json.dumps(job_def)
        if "secrets.VOICEGO_PLUGIN_SIGNING_KEY_PEM" in blob and job_name != "sign-publish":
            raise AssertionError(f"signing secret exposed to non-publish job {job_name}")
    names = [step.get("name") for step in job.get("steps", [])]
    preflight = names.index("Preflight publish and verify signed inputs")
    signing = names.index("Sign and publish verified catalog with builder --publish")
    post = names.index("Post-verify published release")
    if not (preflight < signing < post):
        raise AssertionError("preflight/signing/post-verify order changed")
    sign_step = job["steps"][signing]
    secret = sign_step.get("env", {}).get("VOICEGO_PLUGIN_SIGNING_KEY_PEM")
    if secret != "${{ secrets.VOICEGO_PLUGIN_SIGNING_KEY_PEM }}":
        raise AssertionError("signing secret wiring changed")
    python_setup = next(
        (
            step
            for step in job["steps"][:preflight]
            if str(step.get("uses", "")).startswith("actions/setup-python@")
        ),
        None,
    )
    if (
        python_setup is None
        or python_setup.get("with", {}).get("python-version") != "3.13.5"
    ):
        raise AssertionError("sign-publish verification must run on Python 3.13.5")
    print(
        "protected env: plugin-catalog publish consumes verify-reproduce + smoke; "
        "reproduce job has no environment or secret"
    )


SMOKE_MATRIX_KEYS = {"id", "arch", "runner", "image", "digest", "glibc", "role"}
SMOKE_MATRIX_IDS = {
    "amd64": {
        "debian-10",
        "debian-11",
        "debian-12",
        "debian-13",
        "ubuntu-20-04",
        "ubuntu-22-04",
        "ubuntu-24-04",
        "mint-21",
        "mint-22",
        "arch",
    },
    "arm64": {
        "debian-10",
        "debian-11",
        "debian-12",
        "debian-13",
        "ubuntu-20-04",
        "ubuntu-22-04",
        "ubuntu-24-04",
    },
}
SMOKE_MATRIX_RUNNERS = {
    "amd64": "ubuntu-24.04",
    "arm64": "ubuntu-24.04-arm",
}
SMOKE_MATRIX_COUNT = sum(len(ids) for ids in SMOKE_MATRIX_IDS.values())
FROM_JSON_EXPR = re.compile(
    r"^\$\{\{\s*fromJson\(needs\.verify-lock\.outputs\.smoke_matrix\)\s*\}\}$"
)


def parse_github_output(text: str) -> dict:
    outputs = {}
    lines = text.splitlines()
    i = 0
    while i < len(lines):
        line = lines[i]
        if not line.strip():
            i += 1
            continue
        if "<<" in line:
            key, delim = line.split("<<", 1)
            i += 1
            body = []
            while i < len(lines) and lines[i] != delim:
                body.append(lines[i])
                i += 1
            if i >= len(lines):
                raise AssertionError(f"unterminated GITHUB_OUTPUT delimiter for {key!r}")
            outputs[key] = "\n".join(body)
        elif "=" in line:
            key, value = line.split("=", 1)
            outputs[key] = value
        else:
            raise AssertionError(f"malformed GITHUB_OUTPUT line: {line!r}")
        i += 1
    return outputs


def resolve_smoke_matrix(workflow: dict, matrix_output: str) -> list:
    """Resolve the emitted output the way GitHub consumes a dynamic matrix.

    ``matrix: ${{ fromJson(...) }}`` requires the JSON value to be the matrix
    object itself (``{"include": [...]}``).  ``matrix.include:
    ${{ fromJson(...) }}`` requires a bare rows array.  Mixing the two shapes
    leaves the matrix unexpanded, so validate the pairing explicitly.
    """
    verify_outputs = workflow["jobs"]["verify-lock"].get("outputs", {})
    if verify_outputs.get("smoke_matrix") != "${{ steps.smoke_lock.outputs.matrix }}":
        raise AssertionError("verify-lock smoke_matrix output wiring changed")
    matrix = workflow["jobs"]["smoke"].get("strategy", {}).get("matrix")
    if isinstance(matrix, str):
        if not FROM_JSON_EXPR.fullmatch(matrix.strip()):
            raise AssertionError(
                f"smoke matrix expression not a direct fromJson consume: {matrix!r}"
            )
        resolved = json.loads(matrix_output)
        if not isinstance(resolved, dict) or not isinstance(resolved.get("include"), list):
            raise AssertionError(
                "matrix: fromJson(...) requires a JSON object with an 'include' list; "
                f"got {type(resolved).__name__}"
            )
        rows = resolved["include"]
    elif isinstance(matrix, dict):
        if set(matrix) != {"include"}:
            raise AssertionError(
                f"smoke matrix mapping must only use 'include', got {sorted(matrix)}"
            )
        expr = matrix["include"]
        if not isinstance(expr, str) or not FROM_JSON_EXPR.fullmatch(expr.strip()):
            raise AssertionError(
                f"smoke matrix.include expression not a fromJson consume: {expr!r}"
            )
        rows = json.loads(matrix_output)
        if not isinstance(rows, list):
            raise AssertionError(
                "matrix.include: fromJson(...) requires a bare rows array; "
                f"got {type(rows).__name__}"
            )
    else:
        raise AssertionError(f"unexpected smoke strategy.matrix type: {type(matrix).__name__}")
    if not isinstance(rows, list) or len(rows) != SMOKE_MATRIX_COUNT:
        raise AssertionError(
            f"smoke matrix must expand to {SMOKE_MATRIX_COUNT} rows, "
            f"got {len(rows) if isinstance(rows, list) else rows!r}"
        )
    seen: dict[str, set[str]] = {}
    for row in rows:
        if not isinstance(row, dict) or not SMOKE_MATRIX_KEYS <= set(row):
            raise AssertionError(f"smoke matrix row missing required keys: {row!r}")
        arch = row["arch"]
        if arch not in SMOKE_MATRIX_IDS:
            raise AssertionError(f"smoke matrix row has unexpected arch: {arch!r}")
        if row["runner"] != SMOKE_MATRIX_RUNNERS[arch]:
            raise AssertionError(
                f"smoke matrix row {arch}/{row['id']} uses runner {row['runner']!r}"
            )
        arch_seen = seen.setdefault(arch, set())
        if row["id"] in arch_seen:
            raise AssertionError(f"duplicate smoke matrix id in {arch}: {row['id']}")
        arch_seen.add(row["id"])
    if seen != SMOKE_MATRIX_IDS:
        raise AssertionError(f"smoke matrix ids mismatch: {seen!r}")
    return rows


def test_smoke_matrix_dynamic(workflow: dict, tmp_root: Path) -> None:
    matrix_dir = tmp_root / "smoke-matrix"
    lock_dst = matrix_dir / "contrib" / "build" / "smoke-images.lock"
    lock_dst.parent.mkdir(parents=True)
    shutil.copy2(REPO_ROOT / "contrib" / "build" / "smoke-images.lock", lock_dst)
    out_path = matrix_dir / "github_output"
    out_path.write_text("", encoding="utf-8")
    step = find_step(workflow, "verify-lock", "Validate smoke image lock and emit matrix")
    script = extract_heredoc(step["run"])
    proc = subprocess.run(
        [sys.executable, "-B", "-"],
        input=script,
        cwd=matrix_dir,
        env={
            "PATH": os.environ.get("PATH", ""),
            "GITHUB_OUTPUT": str(out_path),
            "PYTHONDONTWRITEBYTECODE": "1",
        },
        text=True,
        capture_output=True,
        check=False,
    )
    expect_success(
        proc,
        "emit smoke matrix output",
        f"smoke image lock valid: {SMOKE_MATRIX_COUNT} images across 2 arches",
    )
    outputs = parse_github_output(out_path.read_text(encoding="utf-8"))
    if set(outputs) != {"matrix"}:
        raise AssertionError(f"unexpected smoke_lock outputs: {sorted(outputs)}")
    rows = resolve_smoke_matrix(workflow, outputs["matrix"])

    consumed = set()
    for step in workflow["jobs"]["smoke"].get("steps", []):
        for value in (step.get("env") or {}).values():
            if isinstance(value, str):
                consumed.update(re.findall(r"\bmatrix\.([A-Za-z_][A-Za-z0-9_]*)", value))
    if not consumed or not consumed <= SMOKE_MATRIX_KEYS:
        raise AssertionError(f"smoke job consumes unexpected matrix keys: {sorted(consumed)}")

    # Regression guard: the broken pairing (object output with matrix.include)
    # must be rejected by the resolver, not silently pass.
    broken = copy.deepcopy(workflow)
    broken["jobs"]["smoke"]["strategy"]["matrix"] = {
        "include": "${{ fromJson(needs.verify-lock.outputs.smoke_matrix) }}"
    }
    try:
        resolve_smoke_matrix(broken, outputs["matrix"])
    except AssertionError:
        pass
    else:
        raise AssertionError("resolver accepted nested matrix.include object shape")
    print(
        f"smoke matrix: {SMOKE_MATRIX_COUNT} rows across 2 arches resolved via "
        "dynamic matrix; nested include shape rejected"
    )


def run_shell_step(
    step: dict,
    workspace: Path,
    *,
    extra_env: dict[str, str] | None = None,
    prefix: str = "",
) -> subprocess.CompletedProcess:
    env = os.environ.copy()
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        ["bash", "-c", prefix + step["run"]],
        cwd=workspace,
        env=env,
        text=True,
        capture_output=True,
        check=False,
    )


def test_smoke_arch_forwarding(workflow: dict) -> None:
    step = find_step(workflow, "smoke", "Run isolated smoke container")
    if step.get("env", {}).get("SMOKE_ARCH") != "${{ matrix.arch }}":
        raise AssertionError("smoke container step does not forward matrix.arch via SMOKE_ARCH")
    run = step.get("run", "")
    if "smoke_install_2_8.sh" not in run or '--arch "${SMOKE_ARCH}"' not in run:
        raise AssertionError("smoke container step does not pass --arch ${SMOKE_ARCH}")
    print("smoke arch: container step forwards --arch ${SMOKE_ARCH} to smoke_install_2_8.sh")


def test_piper_streaming_asset_build_steps(workflow: dict) -> None:
    evidence_rel = "contrib/build/piper-streaming/qualification/r5"
    evidence_dir = REPO_ROOT / evidence_rel
    if not (evidence_dir / "index.json").is_file():
        raise AssertionError("committed r5 qualification evidence index is missing")
    expected_reports = {
        f"{voice}.qualification.json"
        for voice in (
            "de_DE-thorsten-medium",
            "en_US-amy-low",
            "en_US-lessac-medium",
            "ru_RU-dmitri-medium",
            "ru_RU-irina-medium",
        )
    }
    found = 0
    for job_name, job in workflow["jobs"].items():
        steps = job.get("steps", [])
        for index, step in enumerate(steps):
            run = step.get("run", "")
            if not isinstance(run, str) or "build_piper_streaming_assets.sh" not in run:
                continue
            found += 1
            if f"--qualification-evidence {evidence_rel}" not in run:
                raise AssertionError(
                    f"{job_name}/{step.get('name')} does not pass {evidence_rel}"
                )
            if "--threads 4" not in run:
                raise AssertionError(
                    f"{job_name}/{step.get('name')} does not keep reference threads"
                )
            setup = None
            for previous in reversed(steps[:index]):
                if str(previous.get("uses", "")).startswith("actions/setup-python@"):
                    setup = previous
                    break
            if setup is None or setup.get("with", {}).get("python-version") != "3.13.5":
                raise AssertionError(
                    f"{job_name}/{step.get('name')} must run on Python 3.13.5 "
                    "to match the r5 qualification reference host"
                )
    if found != 2:
        raise AssertionError(
            f"expected two piper-streaming asset build invocations, found {found}"
        )
    # The evidence directory is small and committed; check its required report
    # names match the build contract without parsing large files here.
    names = {entry.name for entry in evidence_dir.iterdir()}
    missing = expected_reports - names
    if missing:
        raise AssertionError(f"committed r5 evidence is missing {sorted(missing)}")
    print(
        "piper-streaming assets: both build/reproduce steps use pinned r5 "
        "qualification evidence on Python 3.13.5 with --threads 4"
    )


def test_piper_streaming_ci_tests(workflow: dict) -> None:
    data_job = workflow["jobs"]["data-assets"]
    if data_job.get("permissions") != {"contents": "read"}:
        raise AssertionError("data-assets permissions changed")
    data_names = [step.get("name") for step in data_job.get("steps", [])]
    verify_name = "Verify built data assets against manifests and lock pins"
    if data_names.count(verify_name) != 1:
        raise AssertionError(
            f"expected exactly one {verify_name!r} in data-assets, "
            f"found {data_names.count(verify_name)}"
        )

    gate_job = workflow["jobs"]["quality-gate"]
    if gate_job.get("permissions") != {"contents": "read"}:
        raise AssertionError("quality-gate permissions changed")
    gate_names = [step.get("name") for step in gate_job.get("steps", [])]
    if gate_names.count("Run quality gate") != 1:
        raise AssertionError("quality-gate must run make gate exactly once")

    piper_job = workflow["jobs"]["piper-streaming-tests"]
    if piper_job.get("permissions") != {"contents": "read"}:
        raise AssertionError("piper-streaming-tests permissions changed")
    needs = piper_job.get("needs", [])
    if isinstance(needs, str):
        needs = [needs]
    for dep in ("verify-lock", "build-native", "data-assets"):
        if dep not in needs:
            raise AssertionError(f"piper-streaming-tests must need {dep}")
    steps = piper_job.get("steps", [])
    names = [step.get("name") for step in steps]
    contract_name = "Run piper-streaming contract test"
    stage_name = "Stage piper-streaming real-tag runtime libs"
    real_name = "Run piper-streaming real-tag test"
    for name in (contract_name, stage_name, real_name):
        if names.count(name) != 1:
            raise AssertionError(f"expected exactly one {name!r} step, found {names.count(name)}")
    contract_idx = names.index(contract_name)
    stage_idx = names.index(stage_name)
    real_idx = names.index(real_name)
    modules_idx = names.index("Download Go modules")
    if not contract_idx < stage_idx < real_idx:
        raise AssertionError("piper-streaming CI test step ordering changed")
    if stage_idx < modules_idx:
        raise AssertionError("real-tag staging runs before Go modules are downloaded")
    by_name = {step.get("name"): step for step in steps if step.get("name")}
    piper_python = next(
        (
            step
            for step in steps[:contract_idx]
            if str(step.get("uses", "")).startswith("actions/setup-python@")
        ),
        None,
    )
    if (
        piper_python is None
        or piper_python.get("with", {}).get("python-version") != "3.13.5"
    ):
        raise AssertionError("piper-streaming-tests must run on Python 3.13.5")

    assemble = workflow["jobs"]["build-data-and-catalog"]
    assemble_needs = assemble.get("needs", [])
    if isinstance(assemble_needs, str):
        assemble_needs = [assemble_needs]
    for dep in (
        "verify-lock",
        "build-native",
        "data-assets",
        "quality-gate",
        "piper-streaming-tests",
    ):
        if dep not in assemble_needs:
            raise AssertionError(f"assemble job must need {dep}")

    bundle = "build/native-artifacts/native-piper-streaming-amd64/piper-streaming-bundle"
    archive = "build/data-assets/piper-streaming/piper-streaming-en_US-amy-low-1.0.0.tar.gz"
    contract = steps[contract_idx]
    if "if" in contract or "continue-on-error" in contract:
        raise AssertionError("contract test step must be unconditional and fail-closed")
    contract_run = contract.get("run", "")
    for needle in (
        f'bundle="{bundle}"',
        f'archive="{archive}"',
        "scripts/test_piper_streaming_contract.sh",
        'PIPER_STREAMING_BUNDLE="${bundle}"',
        'PIPER_STREAMING_VOICE_ARCHIVE="${archive}"',
        "PIPER_STREAMING_CONTRACT_STRICT=1",
    ):
        if needle not in contract_run:
            raise AssertionError(f"contract test step missing {needle!r}")
    if "PIPER_STREAMING_SKIP_CONTRACT" in contract_run:
        raise AssertionError("contract test step must not skip the contract check")

    stage = steps[stage_idx]
    stage_run = stage.get("run", "")
    for needle in (
        f'bundle="{bundle}"',
        'source_root="build/data-inputs/espeak-ng/source"',
        'patch_file="scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch"',
        'stage="build/piper-streaming-real-stage"',
        'for lib in libonnxruntime.so libespeak-ng.so.1; do',
        'git -C "${stage}/patch-src" apply "${PWD}/${patch_file}"',
        "espeak_TextToPhonemesWithTerminator",
        'cp "${bundle}/lib/libespeak-ng.so.1" "${stage}/lib/libespeak-ng.so.1"',
    ):
        if needle not in stage_run:
            raise AssertionError(f"real-tag staging step missing {needle!r}")

    real = steps[real_idx]
    real_run = real.get("run", "")
    for needle in (
        f'bundle="{bundle}"',
        f'archive="{archive}"',
        'stage="build/piper-streaming-real-stage"',
        "scripts/test_piper_streaming_real.sh",
        'PIPER_STREAMING_BUNDLE="${bundle}"',
        'PIPER_STREAMING_ORT_LIB_DIR="${bundle}/lib"',
        'PIPER_STREAMING_ESPEAK_STAGE="${stage}"',
        'PIPER_STREAMING_REAL_MODEL_ARCHIVE="${archive}"',
        "PIPER_STREAMING_REAL_STRICT=1",
        "PIPER_STREAMING_SKIP_CONTRACT=1",
        'PIPER_STREAMING_TEST_TIMEOUT="180s"',
    ):
        if needle not in real_run:
            raise AssertionError(f"real-tag test step missing {needle!r}")
    for run in (contract_run, stage_run, real_run):
        if "secrets." in run:
            raise AssertionError("piper-streaming CI test step must not reference secrets")
    print(
        "piper-streaming CI: data-assets and quality-gate run in parallel; "
        "piper-streaming-tests runs contract/real tests after native + data artifacts"
    )

def test_artifact_handoff(workflow: dict, tmp_root: Path) -> None:
    workspace = tmp_root / "artifact-handoff"
    workspace.mkdir()
    handoff = workspace / "contrib" / "build" / "smoke" / "artifact_handoff.sh"
    handoff.parent.mkdir(parents=True)
    shutil.copy2(REPO_ROOT / "contrib" / "build" / "smoke" / "artifact_handoff.sh", handoff)

    uploads = {}
    for job_name, job in workflow["jobs"].items():
        for step in job.get("steps", []):
            uses = step.get("uses")
            if not isinstance(uses, str):
                continue
            if uses.startswith("actions/upload-artifact"):
                uploads[(job_name, step.get("name"))] = step.get("with", {})
            elif uses.startswith("actions/download-artifact"):
                path = str(step.get("with", {}).get("path", ""))
                if not path.startswith("build/artifact-downloads/"):
                    raise AssertionError(
                        f"artifact download in {job_name} does not use tar staging: {path}"
                    )
    for key in (
        ("build-native", "Upload native build artifact"),
        ("data-assets", "Upload data assets artifact"),
        ("build-data-and-catalog", "Upload catalog staging tree"),
        ("build-data-and-catalog", "Upload smoke staging tree"),
        ("build-data-and-catalog", "Upload smoke tools"),
        ("verify-reproduce", "Upload reproduced unsigned catalog"),
    ):
        path = str(uploads[key].get("path", ""))
        if not path.endswith(".tar"):
            raise AssertionError(f"artifact upload {key} is not tar-wrapped: {path}")

    engine_names = (
        "espeak",
        "espeak-ng",
        "rhvoice",
        "piper",
        "piper-streaming",
        "newfon",
        "granit",
        "lumen",
        "vesper",
        "zarya",
        "kadet",
        "largo",
        "tremola",
    )
    arches = ("amd64", "arm64")
    native_names = [
        f"native-{engine}-{arch}" for arch in arches for engine in engine_names
    ]
    for arch in arches:
        for engine in engine_names:
            bundle = (
                workspace
                / "build"
                / "native-artifacts"
                / f"native-{engine}-{arch}"
                / f"{engine}-bundle"
            )
            (bundle / "bin").mkdir(parents=True)
            (bundle / "bin" / f"{engine}-host").write_bytes(b"#!/bin/sh\nexit 0\n")
            (bundle / "bin" / f"{engine}-host").chmod(0o755)
            (bundle / "share").mkdir()
            (bundle / "share" / "data.txt").write_bytes(b"data\n")
            (bundle / "share" / "data.txt").chmod(0o644)

    downloads = workspace / "build" / "artifact-downloads"
    native_pack = find_step(workflow, "build-native", "Pack native build artifact")
    for arch in arches:
        for engine in engine_names:
            name = f"native-{engine}-{arch}"
            proc = run_shell_step(
                native_pack, workspace, extra_env={"ENGINE": engine, "ARCH": arch}
            )
            expect_success(proc, f"pack native {engine} {arch}")
            src = workspace / "build" / "native-artifact-tar" / f"{name}.tar"
            dst = downloads / "native" / f"{name}.tar"
            dst.parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(src, dst)
            dst.chmod(0o644)

    # Model actions/upload-artifact flattening every file to mode 0644.
    for path in (workspace / "build" / "native-artifacts").rglob("*"):
        if path.is_file():
            path.chmod(0o644)

    native_extract = find_step(
        workflow, "build-data-and-catalog", "Extract native build artifacts"
    )
    expect_success(run_shell_step(native_extract, workspace), "extract native artifacts")
    for arch in arches:
        for engine in engine_names:
            bundle = (
                workspace
                / "build"
                / "native-artifacts"
                / f"native-{engine}-{arch}"
                / f"{engine}-bundle"
            )
            binary = bundle / "bin" / f"{engine}-host"
            data = bundle / "share" / "data.txt"
            if (binary.stat().st_mode & 0o777) != 0o755:
                raise AssertionError(
                    f"native executable mode not restored for {engine}/{arch}"
                )
            if (data.stat().st_mode & 0o777) != 0o644:
                raise AssertionError(f"native data mode changed for {engine}/{arch}")

    data_assets_piper = (
        workspace / "build" / "data-assets" / "piper-streaming"
    )
    data_assets_piper.mkdir(parents=True)
    data_assets_piper_archive = (
        data_assets_piper / "piper-streaming-en_US-amy-low-1.0.0.tar.gz"
    )
    data_assets_piper_archive.write_bytes(b"archive\n")
    data_assets_piper_archive.chmod(0o644)
    pack_data_assets = find_step(workflow, "data-assets", "Pack data assets artifact")
    expect_success(run_shell_step(pack_data_assets, workspace), "pack data assets")
    data_assets_dst = (
        downloads / "data-assets" / "data-assets.tar"
    )
    data_assets_dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(
        workspace / "build" / "artifact-tars" / "data-assets.tar",
        data_assets_dst,
    )
    data_assets_dst.chmod(0o644)
    data_assets_extract = find_step(
        workflow, "build-data-and-catalog", "Extract data assets artifact"
    )
    expect_success(
        run_shell_step(data_assets_extract, workspace), "extract data assets artifact"
    )
    extracted_archive = (
        workspace
        / "build"
        / "data-assets"
        / "piper-streaming"
        / "piper-streaming-en_US-amy-low-1.0.0.tar.gz"
    )
    if extracted_archive.read_bytes() != b"archive\n":
        raise AssertionError("data assets extraction changed contents")
    if ((extracted_archive.stat().st_mode) & 0o777) != 0o644:
        raise AssertionError("data assets extraction changed archive mode")

    repro_dir = workspace / "build" / "catalog-repro-unsigned"
    repro_dir.mkdir(parents=True)
    (repro_dir / "plugin-index-v2.json").write_bytes(b"{}\n")
    (repro_dir / "plugin-index-v2.json").chmod(0o644)

    stage = workspace / "build" / "plugin-catalog-build"
    for arch in arches:
        for rel in (f"cli/{arch}/voicego", f"cli/{arch}/voicegod"):
            path = stage / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b"#!/bin/sh\nexit 0\n")
            path.chmod(0o755)
    catalog = stage / "catalog" / "plugin-index-v2.json"
    catalog.parent.mkdir(parents=True)
    catalog.write_bytes(b"{}\n")
    catalog.chmod(0o644)
    tool_names = ("ssip-probe", "smoke-asset-server", "smoke-elfcheck", "smoke-runtime-check")
    for arch in arches:
        smoke_tools = workspace / "build" / "smoke-tools" / arch / "bin"
        smoke_tools.mkdir(parents=True)
        for tool in tool_names:
            path = smoke_tools / tool
            path.write_bytes(b"#!/bin/sh\nexit 0\n")
            path.chmod(0o755)

    build_smoke_stage = find_step(
        workflow, "build-data-and-catalog", "Build slim smoke staging tree"
    )
    expect_success(
        run_shell_step(build_smoke_stage, workspace), "build slim smoke staging tree"
    )
    pack_artifacts = find_step(
        workflow, "build-data-and-catalog", "Pack catalog staging and smoke tools artifacts"
    )
    expect_success(run_shell_step(pack_artifacts, workspace), "pack catalog/smoke artifacts")
    for name in ("plugin-catalog-build", "plugin-smoke-tools", "plugin-smoke-stage"):
        dst = downloads / name / f"{name}.tar"
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(workspace / "build" / "artifact-tars" / f"{name}.tar", dst)
        dst.chmod(0o644)
    for path in (workspace / "build" / "plugin-catalog-build").rglob("*"):
        if path.is_file():
            path.chmod(0o644)
    for path in (workspace / "build" / "smoke-tools").rglob("*"):
        if path.is_file():
            path.chmod(0o644)
    pack_repro = find_step(
        workflow, "verify-reproduce", "Pack reproduced unsigned catalog artifact"
    )
    expect_success(
        run_shell_step(pack_repro, workspace), "pack reproduced unsigned catalog"
    )
    repro_dst = downloads / "catalog-repro-unsigned" / "catalog-repro-unsigned.tar"
    repro_dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(
        workspace / "build" / "artifact-tars" / "catalog-repro-unsigned.tar",
        repro_dst,
    )
    repro_dst.chmod(0o644)

    smoke_extract = find_step(workflow, "smoke", "Extract catalog staging and smoke tools")
    expect_success(
        run_shell_step(
            smoke_extract,
            workspace,
            extra_env={"SMOKE_ARCH": "amd64"},
            prefix="umask 077\n",
        ),
        "extract smoke artifacts under umask 077",
    )
    sign_extract = find_step(
        workflow, "sign-publish", "Extract catalog staging and native artifacts"
    )
    for job_name in ("smoke", "sign-publish"):
        if job_name == "sign-publish":
            expect_success(
                run_shell_step(sign_extract, workspace),
                "extract sign-publish artifacts",
            )
    sign_extract_repro = find_step(
        workflow, "sign-publish", "Extract reproduced unsigned catalog"
    )
    expect_success(
        run_shell_step(sign_extract_repro, workspace),
        "extract sign-publish reproduced unsigned catalog",
    )
    if (workspace / "build" / "catalog-repro-unsigned" / "plugin-index-v2.json").read_bytes() != b"{}\n":
        raise AssertionError("sign-publish reproduced catalog content changed")
    for job_name in ("smoke", "sign-publish"):
        for arch in arches:
            for rel in (f"cli/{arch}/voicego", f"cli/{arch}/voicegod"):
                mode = ((stage / rel).stat().st_mode) & 0o777
                if mode != 0o755:
                    raise AssertionError(f"{job_name}: {rel} mode {oct(mode)} != 0o755")
            for tool in tool_names:
                path = workspace / "build" / "smoke-tools" / arch / "bin" / tool
                mode = (path.stat().st_mode) & 0o777
                if mode != 0o755:
                    raise AssertionError(
                        f"{job_name}: smoke-tools {arch}/{tool} mode {oct(mode)} != 0o755"
                    )
        if ((catalog.stat().st_mode) & 0o777) != 0o644:
            raise AssertionError(f"{job_name}: catalog mode changed")
        for arch in arches:
            for engine in engine_names:
                binary = (
                    workspace
                    / "build"
                    / "native-artifacts"
                    / f"native-{engine}-{arch}"
                    / f"{engine}-bundle"
                    / "bin"
                    / f"{engine}-host"
                )
                if ((binary.stat().st_mode) & 0o777) != 0o755:
                    raise AssertionError(
                        f"{job_name}: native executable mode not restored for {engine}/{arch}"
                    )

    bad_tar = workspace / "build" / "malicious.tar"
    with tarfile.open(bad_tar, "w") as tf:
        info = tarfile.TarInfo("../escape.txt")
        payload = b"bad\n"
        info.size = len(payload)
        tf.addfile(info, io.BytesIO(payload))
    proc = subprocess.run(
        [
            "bash",
            str(handoff),
            "unpack",
            str(bad_tar),
            str(workspace / "build" / "bad-dest"),
            "plugin-catalog-build",
        ],
        cwd=workspace,
        text=True,
        capture_output=True,
        check=False,
    )
    expect_failure(proc, "artifact traversal rejected", "unexpected archive entry")
    if (workspace / "build" / "escape.txt").exists():
        raise AssertionError("artifact traversal wrote outside destination")
    proc = subprocess.run(
        [
            "bash",
            str(handoff),
            "unpack",
            str(downloads / "plugin-catalog-build" / "plugin-catalog-build.tar"),
            str(workspace / "build" / "wrong-dest"),
            "smoke-tools",
        ],
        cwd=workspace,
        text=True,
        capture_output=True,
        check=False,
    )
    expect_failure(proc, "artifact wrong member rejected", "unexpected archive entry")
    print(
        "artifact handoff: tar wrapping preserves exec modes through native/catalog/smoke "
        "downloads and rejects traversal or wrong-member archives"
    )


def test_first_schema2_publish(workflow: dict, tmp_root: Path) -> None:
    if str(SCRIPTS_DIR) not in sys.path:
        sys.path.insert(0, str(SCRIPTS_DIR))
    import plugin_catalog_legacy_release as legacy

    verify_script = extract_heredoc(
        find_step(workflow, "verify-lock", "Verify frozen schema-1 release fingerprints")["run"]
    )
    preflight_script = extract_heredoc(
        find_step(workflow, "sign-publish", "Preflight publish and verify signed inputs")["run"]
    )
    post_builder_script = extract_heredoc(
        find_step(
            workflow,
            "sign-publish",
            "Sign and publish verified catalog with builder --publish",
        )["run"]
    )
    post_verify_script = extract_heredoc(
        find_step(workflow, "sign-publish", "Post-verify published release")["run"]
    )

    fixture = build_fixture(tmp_root / "main")
    proc = run_workflow_python(fixture, verify_script)
    expect_success(proc, "verify-lock frozen fingerprint step", "10 legacy assets")
    if read_release(fixture)["uploads"]:
        raise AssertionError("verify-lock step performed uploads")

    proc = run_workflow_python(fixture, preflight_script)
    expect_success(proc, "first schema-2 publish preflight", "publish preflight passed")
    state = json.loads(
        (fixture["workspace"] / "build" / "publish-state.json").read_text(encoding="utf-8")
    )
    legacy_before = state.get("frozen_legacy_before")
    if not isinstance(legacy_before, dict) or set(legacy_before) != set(LIVE_FROZEN_LEGACY):
        raise AssertionError("preflight state did not fingerprint all 10 frozen legacy assets")
    release_before = read_release(fixture)
    by_name = {a["name"]: a for a in release_before["assets"]}
    for name in LIVE_FROZEN_LEGACY:
        expected_fp = legacy.asset_fingerprint(by_name[name], name)
        if legacy_before[name] != expected_fp:
            raise AssertionError(f"preflight recorded wrong fingerprint for {name}")
    local_names = set(state["local"])
    if local_names & set(LIVE_FROZEN_LEGACY):
        raise AssertionError("preflight state includes frozen legacy names")
    if "SHA256SUMS" not in local_names or "plugin-index-v2.json" not in local_names:
        raise AssertionError("preflight state missing schema-2 catalog outputs")
    if release_before["uploads"]:
        raise AssertionError("preflight performed uploads")

    # Model the builder --publish uploads (schema-2 outputs only, no clobber).
    fake_gh = fixture["workspace"] / "fakebin" / "gh"
    for name in sorted(local_names):
        upload = subprocess.run(
            [
                str(fake_gh),
                "release",
                "upload",
                "plugin-catalog",
                "--repo",
                "Ravino/voicego",
                str(fixture["signed"] / name),
            ],
            env=fixture["env"],
            text=True,
            capture_output=True,
            check=False,
        )
        if upload.returncode != 0:
            raise AssertionError(f"simulated builder upload failed for {name}: {upload.stderr}")
    release_after_builder = read_release(fixture)
    upload_names = {entry["name"] for entry in release_after_builder["uploads"]}
    if not upload_names <= local_names:
        raise AssertionError("simulated builder upload touched non-schema-2 assets")
    if upload_names & set(LIVE_FROZEN_LEGACY):
        raise AssertionError("simulated builder upload touched frozen legacy assets")

    proc = run_workflow_python(fixture, post_builder_script)
    expect_success(proc, "post-builder frozen legacy guard", "SHA256SUMS already present and identical")
    if len(read_release(fixture)["uploads"]) != len(release_after_builder["uploads"]):
        raise AssertionError("SHA256SUMS was re-uploaded when already identical")

    proc = run_workflow_python(fixture, post_verify_script)
    expect_success(proc, "post-verify published release", "10 legacy")
    release_after = read_release(fixture)
    after_by_name = {a["name"]: a for a in release_after["assets"]}
    for name in LIVE_FROZEN_LEGACY:
        if legacy.asset_fingerprint(after_by_name[name], name) != legacy_before[name]:
            raise AssertionError(f"frozen legacy asset changed in simulation: {name}")
    print(
        "first schema-2 publish: verify-lock, preflight, post-builder guard and "
        "post-verify passed against 10 frozen legacy assets"
    )


def test_negative_cases(workflow: dict, tmp_root: Path) -> None:
    preflight_script = extract_heredoc(
        find_step(workflow, "sign-publish", "Preflight publish and verify signed inputs")["run"]
    )
    post_verify_script = extract_heredoc(
        find_step(workflow, "sign-publish", "Post-verify published release")["run"]
    )

    # Tampered frozen legacy size/digest on release.
    fixture = build_fixture(tmp_root / "tampered-legacy")
    state = read_release(fixture)
    for asset in state["assets"]:
        if asset["name"] == "rhvoice-1.0.1-linux-amd64.tar.gz":
            asset["digest"] = "sha256:" + "0" * 64
            break
    write_release(fixture, state)
    proc = run_workflow_python(fixture, preflight_script)
    expect_failure(proc, "tampered legacy preflight", "frozen inventory sha256")
    if read_release(fixture)["uploads"]:
        raise AssertionError("tampered legacy preflight performed uploads")

    # Missing frozen legacy asset.
    fixture = build_fixture(tmp_root / "missing-legacy")
    state = read_release(fixture)
    state["assets"] = [
        a for a in state["assets"] if a["name"] != "newfon-0.3.0-linux-amd64.tar.gz"
    ]
    write_release(fixture, state)
    proc = run_workflow_python(fixture, preflight_script)
    expect_failure(proc, "missing legacy preflight", "missing frozen legacy schema-1 asset")

    # Local schema-2 output collides with a frozen legacy name.
    fixture = build_fixture(tmp_root / "colliding-local")
    signed = fixture["signed"]
    collision = signed / "espeak-1.0.0-linux-amd64.tar.gz"
    write_bytes(collision, b"colliding schema-2 bytes\n")
    lines = []
    for path in sorted(signed.iterdir()):
        if path.name == "SHA256SUMS":
            continue
        lines.append(f"{sha256_bytes(path.read_bytes())}  {path.name}\n")
    (signed / "SHA256SUMS").write_text("".join(lines), encoding="ascii")
    proc = run_workflow_python(fixture, preflight_script)
    expect_failure(proc, "legacy name collision preflight", "collides with frozen legacy")

    # SHA256SUMS drops coverage of a schema-2 output.
    fixture = build_fixture(tmp_root / "missing-coverage")
    signed = fixture["signed"]
    text = (signed / "SHA256SUMS").read_text(encoding="ascii")
    kept = [line for line in text.splitlines() if not line.endswith("  plugin-index-v2.json")]
    (signed / "SHA256SUMS").write_text("\n".join(kept) + "\n", encoding="ascii")
    proc = run_workflow_python(fixture, preflight_script)
    expect_failure(proc, "missing schema-2 coverage", "SHA256SUMS does not cover exactly")

    # SHA256SUMS tries to include a frozen legacy asset.
    fixture = build_fixture(tmp_root / "legacy-in-sums")
    signed = fixture["signed"]
    text = (signed / "SHA256SUMS").read_text(encoding="ascii")
    legacy_line = (
        f"{LIVE_FROZEN_LEGACY['plugin-index.json']['sha256']}  plugin-index.json\n"
    )
    (signed / "SHA256SUMS").write_text(text + legacy_line, encoding="ascii")
    proc = run_workflow_python(fixture, preflight_script)
    expect_failure(proc, "legacy entry in SHA256SUMS", "SHA256SUMS references invalid file")

    # Post-verify rejects a frozen legacy asset changed between preflight and post.
    fixture = build_fixture(tmp_root / "post-tamper")
    proc = run_workflow_python(fixture, preflight_script)
    expect_success(proc, "post-tamper preflight", "publish preflight passed")
    state = json.loads(
        (fixture["workspace"] / "build" / "publish-state.json").read_text(encoding="utf-8")
    )
    release = read_release(fixture)
    by_name = {a["name"]: a for a in release["assets"]}
    for name in state["local"]:
        info = state["local"][name]
        by_name[name] = {
            "id": release["next_id"],
            "name": name,
            "size": info["size"],
            "digest": "sha256:" + info["sha256"],
            "updated_at": "2026-12-23T12:00:00Z",
        }
        release["next_id"] += 1
    release["assets"] = list(by_name.values())
    for asset in release["assets"]:
        if asset["name"] == "plugin-index.json.sig":
            asset["updated_at"] = "2026-12-23T12:30:00Z"
            break
    write_release(fixture, release)
    proc = run_workflow_python(fixture, post_verify_script)
    expect_failure(proc, "post-verify tampered legacy", "changed unexpectedly")

    print("negative cases: tampered/missing legacy, collisions, coverage and post-tamper rejected")


DATA_ASSET_MANIFEST_FIXTURES = (
    (
        "rhvoice",
        "rhvoice-data-manifest.json",
        "rhvoice-data-build-v1",
        (("rhvoice-lang-ru", "1.0.0"), ("rhvoice-voice-anna", "1.0.0")),
        False,
    ),
    (
        "espeak",
        "espeak-data-manifest.json",
        "espeak-classic-data-build-v1",
        (("espeak-data", "1.0.0"),),
        False,
    ),
    (
        "espeak-ng",
        "espeak-ng-data-manifest.json",
        "espeak-ng-data-build-v1",
        (("espeak-ng-data", "1.0.0"),),
        False,
    ),
    (
        "newfon",
        "newfon-rulex-data-manifest.json",
        "newfon-rulex-data-build-v1",
        (("newfon-rulex-data", "0.5.0"),),
        False,
    ),
    (
        "granit",
        "granit-voice-data-manifest.json",
        "granit-voice-pack-release-v1",
        (
            ("granit-voice-miron16ct", "1.0.0"),
            ("granit-voice-miron16", "1.0.0"),
            ("granit-voice-miron11", "1.0.0"),
        ),
        True,
    ),
    (
        "lumen",
        "lumen-voice-data-manifest.json",
        "lumen-voice-pack-release-v1",
        tuple(
            (f"lumen-voice-{pack}", "1.0.0")
            for pack in ("yar", "yar_premium", "kira", "kira_premium", "mila", "mila_premium")
        ),
        True,
    ),
    (
        "vesper",
        "vesper-voice-data-manifest.json",
        "vesper-voice-pack-release-v1",
        (("vesper-voice-mark", "1.0.0"), ("vesper-voice-taya", "1.0.0")),
        True,
    ),
    (
        "zarya",
        "zarya-voice-data-manifest.json",
        "zarya-voice-pack-release-v1",
        (("zarya-voice-sonya", "1.0.0"),),
        True,
    ),
    (
        "kadet",
        "kadet-voice-data-manifest.json",
        "kadet-voice-pack-release-v1",
        (("kadet-voice-egor", "1.0.0"),),
        True,
    ),
    (
        "largo",
        "largo-voice-data-manifest.json",
        "largo-voice-pack-release-v1",
        (("largo-voice-lina", "1.0.0"), ("largo-voice-dan", "1.0.0")),
        True,
    ),
    (
        "tremola",
        "tremola-voice-data-manifest.json",
        "tremola-voice-pack-release-v1",
        (("tremola-voice-full", "1.0.0"),),
        True,
    ),
    (
        "piper-streaming",
        "piper-streaming-models-manifest.json",
        "split-streaming-bundle-v1",
        tuple(
            (f"piper-streaming-{voice}", "1.0.0")
            for voice in (
                "de_DE-thorsten-medium",
                "en_US-amy-low",
                "en_US-lessac-medium",
                "ru_RU-dmitri-medium",
                "ru_RU-irina-medium",
            )
        ),
        True,
    ),
)


def write_data_asset_fixture_tree(data_root: Path) -> None:
    for engine, manifest_name, recipe, assets, sidecars in DATA_ASSET_MANIFEST_FIXTURES:
        engine_dir = data_root / engine
        entries = []
        for asset_id, version in assets:
            archive = f"{asset_id}-{version}.tar.gz"
            info = write_bytes(
                engine_dir / archive, f"fixture {engine} data {archive}\n".encode("ascii")
            )
            if sidecars:
                write_bytes(
                    engine_dir / (archive + ".sha256"),
                    f"{info['sha256']}  {archive}\n".encode("ascii"),
                )
            entries.append(
                {
                    "id": asset_id,
                    "asset_version": version,
                    "archive": archive,
                    "sha256": info["sha256"],
                    "size": info["size"],
                }
            )
        (engine_dir / manifest_name).write_text(
            json.dumps(
                {
                    "schema_version": 1,
                    "engine": engine,
                    "recipe": recipe,
                    "assets": entries,
                },
                indent=2,
                sort_keys=True,
            )
            + "\n",
            encoding="utf-8",
        )


def test_slim_smoke_stage_real_assets(workflow: dict, tmp_root: Path) -> None:
    workspace = tmp_root / "slim-smoke-stage"
    workspace.mkdir()
    stage = workspace / "build" / "plugin-catalog-build"
    smoke_catalog = stage / "smoke-catalog"
    smoke_catalog.mkdir(parents=True)
    write_bytes(
        smoke_catalog / "plugin-index-v2.json",
        b'{"schema_version":2,"fixture":true}\n',
    )
    cli = stage / "cli" / "amd64" / "voicego"
    write_bytes(cli, b"#!/bin/sh\nexit 0\n")
    cli.chmod(0o755)
    piper_models = stage / "smoke-assets" / "piper"
    piper_models.mkdir(parents=True)
    write_bytes(piper_models / "vits-piper-ru_RU-irina-medium.tar.bz2", b"irina\n")
    write_bytes(piper_models / "vits-piper-en_US-amy-low.tar.bz2", b"amy\n")

    specs = {
        "rhvoice": (
            "rhvoice-data-manifest.json",
            (
                ("rhvoice-lang-ru", "1.0.0", True),
                ("rhvoice-voice-anna", "1.0.0", False),
                ("rhvoice-voice-irina", "1.0.0", True),
            ),
        ),
        "espeak": (
            "espeak-data-manifest.json",
            (("espeak-data", "1.0.1", True),),
        ),
        "espeak-ng": (
            "espeak-ng-data-manifest.json",
            (("espeak-ng-data", "1.0.0", True),),
        ),
        "newfon": (
            "newfon-rulex-data-manifest.json",
            (("newfon-rulex-data", "0.5.0", True),),
        ),
        "granit": (
            "granit-voice-data-manifest.json",
            (
                ("granit-voice-miron16ct", "1.0.0", True),
                ("granit-voice-miron16", "1.0.0", True),
                ("granit-voice-miron11", "1.0.0", True),
            ),
        ),
        "lumen": (
            "lumen-voice-data-manifest.json",
            (
                ("lumen-voice-yar", "1.0.0", True),
                ("lumen-voice-yar_premium", "1.0.0", False),
                ("lumen-voice-kira", "1.0.0", False),
                ("lumen-voice-kira_premium", "1.0.0", False),
                ("lumen-voice-mila", "1.0.0", False),
                ("lumen-voice-mila_premium", "1.0.0", False),
            ),
        ),
        "vesper": (
            "vesper-voice-data-manifest.json",
            (
                ("vesper-voice-mark", "1.0.0", True),
                ("vesper-voice-taya", "1.0.0", True),
            ),
        ),
        "zarya": (
            "zarya-voice-data-manifest.json",
            (
                ("zarya-voice-sonya", "1.0.0", True),
            ),
        ),
        "kadet": (
            "kadet-voice-data-manifest.json",
            (
                ("kadet-voice-egor", "1.0.0", True),
            ),
        ),
        "largo": (
            "largo-voice-data-manifest.json",
            (
                ("largo-voice-lina", "1.0.0", True),
                ("largo-voice-dan", "1.0.0", True),
            ),
        ),
        "tremola": (
            "tremola-voice-data-manifest.json",
            (
                ("tremola-voice-full", "1.0.0", True),
            ),
        ),
        "piper-streaming": (
            "piper-streaming-models-manifest.json",
            (
                ("piper-streaming-ru_RU-irina-medium", "1.0.0", True),
                ("piper-streaming-de_DE-thorsten-medium", "1.0.0", False),
            ),
        ),
    }
    catalog = stage / "catalog"
    catalog.mkdir(parents=True)
    write_bytes(catalog / "unreferenced-data.tar.gz", b"unused\n")
    expected: set[str] = set()
    for engine, (manifest_name, assets) in specs.items():
        engine_dir = stage / "data-assets" / engine
        engine_dir.mkdir(parents=True)
        entries = []
        for asset_id, version, selected in assets:
            archive = f"{asset_id}-{version}.tar.gz"
            payload = f"fixture {engine} {asset_id}\n".encode("ascii")
            write_bytes(engine_dir / archive, payload)
            write_bytes(engine_dir / (archive + ".sha256"), b"fixture\n")
            write_bytes(catalog / archive, payload)
            write_bytes(catalog / (archive + ".sha256"), b"fixture\n")
            entries.append({"id": asset_id, "archive": archive})
            if selected:
                expected.update((archive, archive + ".sha256"))
        (engine_dir / manifest_name).write_text(
            json.dumps({"schema_version": 1, "assets": entries}, indent=2) + "\n",
            encoding="utf-8",
        )

    step = find_step(
        workflow, "build-data-and-catalog", "Build slim smoke staging tree"
    )
    expect_success(
        run_shell_step(step, workspace), "build slim smoke staging tree with assets"
    )
    slim = workspace / "build" / "smoke-pack" / "plugin-catalog-build"
    actual = {
        str(path.relative_to(slim / "catalog"))
        for path in (slim / "catalog").rglob("*")
        if path.is_file()
    }
    if actual != expected:
        raise AssertionError(
            f"slim catalog selection mismatch: extra={sorted(actual - expected)}, "
            f"missing={sorted(expected - actual)}"
        )
    slim_piper = sorted(
        path.name for path in (slim / "smoke-assets" / "piper").iterdir()
    )
    if slim_piper != ["vits-piper-ru_RU-irina-medium.tar.bz2"]:
        raise AssertionError(f"slim piper models unexpected: {slim_piper}")
    for rel in expected:
        mode = ((slim / "catalog" / rel).stat().st_mode) & 0o777
        if mode != 0o644:
            raise AssertionError(f"slim catalog {rel} mode {oct(mode)} != 0o644")
    if not (slim / "smoke-catalog" / "plugin-index-v2.json").is_file():
        raise AssertionError("slim stage missing smoke catalog index")
    if ((slim / "cli" / "amd64" / "voicego").stat().st_mode & 0o777) != 0o755:
        raise AssertionError("slim stage changed CLI executable mode")

    (stage / "data-assets" / "espeak" / "espeak-data-1.0.1.tar.gz").unlink()
    (catalog / "espeak-data-1.0.1.tar.gz").unlink()
    expect_failure(
        run_shell_step(step, workspace),
        "missing selected smoke archive",
        "missing data archive espeak-data-1.0.1.tar.gz",
    )
    print(
        "slim smoke stage: selected assets/sidecar copy, unused piper and catalog "
        "entries excluded, and missing required assets fail closed"
    )


def test_data_asset_sidecar_verification(workflow: dict, tmp_root: Path) -> None:
    built_script = extract_heredoc(
        find_step(
            workflow,
            "data-assets",
            "Verify built data assets against manifests and lock pins",
        )["run"]
    )
    reproduce_script = extract_heredoc(
        find_step(
            workflow,
            "verify-reproduce",
            "Verify staged and reproduced data assets match",
        )["run"]
    )
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")

    def run(workspace: Path, script: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [sys.executable, "-B", "-"],
            input=script,
            cwd=workspace,
            env=env,
            text=True,
            capture_output=True,
            check=False,
        )

    def make_built_workspace(name: str) -> Path:
        workspace = tmp_root / "data-assets" / name
        write_data_asset_fixture_tree(workspace / "build" / "data-assets")
        (workspace / "plugins").mkdir(parents=True, exist_ok=True)
        (workspace / "plugins" / "upstreams.lock.json").write_text(
            json.dumps({"entries": []}) + "\n", encoding="utf-8"
        )
        return workspace

    # Valid sidecars pass the data-dir verification and reach the lock check.
    workspace = make_built_workspace("valid")
    proc = run(workspace, built_script)
    expect_failure(proc, "built data assets with sidecars", "lock does not declare built")

    # Missing piper-streaming sidecar is rejected by the strict dir listing.
    workspace = make_built_workspace("missing-sidecar")
    piper_dir = workspace / "build" / "data-assets" / "piper-streaming"
    next(iter(sorted(piper_dir.glob("*.tar.gz.sha256")))).unlink()
    proc = run(workspace, built_script)
    expect_failure(proc, "missing sidecar", "piper-streaming data sidecar")

    # Sidecar with a digest that does not match the archive is rejected.
    workspace = make_built_workspace("bad-sidecar")
    piper_dir = workspace / "build" / "data-assets" / "piper-streaming"
    sidecar = next(iter(sorted(piper_dir.glob("*.tar.gz.sha256"))))
    archive = sidecar.with_name(sidecar.name[:-7])
    sidecar.write_text(
        f"{'0' * 64}  {archive.name}\n", encoding="ascii"
    )
    proc = run(workspace, built_script)
    expect_failure(proc, "mismatched sidecar", "does not match archive")

    # Sidecars are only expected for piper-streaming in build/data-assets.
    workspace = make_built_workspace("unexpected-sidecar")
    espeak_dir = workspace / "build" / "data-assets" / "espeak"
    archive = espeak_dir / "espeak-data-1.0.0.tar.gz"
    digest = sha256_bytes(archive.read_bytes())
    write_bytes(
        espeak_dir / (archive.name + ".sha256"),
        f"{digest}  {archive.name}\n".encode("ascii"),
    )
    proc = run(workspace, built_script)
    expect_failure(proc, "unexpected espeak sidecar", "data dir contents")

    # The staged/reproduced comparison accepts matching sidecars on both sides.
    workspace = tmp_root / "data-assets" / "reproduce-valid"
    write_data_asset_fixture_tree(workspace / "build" / "plugin-catalog-build" / "data-assets")
    write_data_asset_fixture_tree(workspace / "build" / "data-assets")
    (workspace / "plugins").mkdir(parents=True, exist_ok=True)
    (workspace / "plugins" / "upstreams.lock.json").write_text(
        json.dumps({"entries": []}) + "\n", encoding="utf-8"
    )
    proc = run(workspace, reproduce_script)
    expect_failure(proc, "reproduced data assets with sidecars", "lock does not declare built")

    # Tampering with a reproduced sidecar is rejected.
    repro_piper = workspace / "build" / "data-assets" / "piper-streaming"
    sidecar = next(iter(sorted(repro_piper.glob("*.tar.gz.sha256"))))
    archive = sidecar.with_name(sidecar.name[:-7])
    sidecar.write_text(f"{'0' * 64}  {archive.name}\n", encoding="ascii")
    proc = run(workspace, reproduce_script)
    expect_failure(proc, "reproduced mismatched sidecar", "does not match archive")

    # verify_stage accepts the piper-streaming sidecar and rejects its absence.
    if str(REPO_ROOT / "contrib" / "build" / "smoke") not in sys.path:
        sys.path.insert(0, str(REPO_ROOT / "contrib" / "build" / "smoke"))
    import verify_stage

    stage = tmp_root / "data-assets" / "verify-stage"
    write_data_asset_fixture_tree(stage / "data-assets")
    verify_stage.verify_data_assets(stage)
    staged_piper = stage / "data-assets" / "piper-streaming"
    next(iter(sorted(staged_piper.glob("*.tar.gz.sha256")))).unlink()
    try:
        verify_stage.verify_data_assets(stage)
    except SystemExit:
        pass
    else:
        raise AssertionError("verify_stage accepted a directory without piper sidecar")
    print(
        "data asset sidecars: verified presence, digest match, strict dir listing "
        "and verify_stage acceptance"
    )


def main() -> int:
    tmp_root = Path(
        tempfile.mkdtemp(
            prefix="voicego-catalog-workflow-sim-",
            dir=str(vg_tmp.tmp_root()),
        )
    )
    try:
        workflow = load_workflow()
        test_yaml_and_shell_syntax(workflow, tmp_root)
        test_protected_environment_order(workflow)
        test_pinned_build_revisions(workflow)
        test_smoke_matrix_dynamic(workflow, tmp_root)
        test_smoke_arch_forwarding(workflow)
        test_piper_streaming_asset_build_steps(workflow)
        test_piper_streaming_ci_tests(workflow)
        test_slim_smoke_stage_real_assets(workflow, tmp_root)
        test_data_asset_sidecar_verification(workflow, tmp_root)
        test_artifact_handoff(workflow, tmp_root)
        test_inventory_and_helper_fail_closed(tmp_root)
        test_first_schema2_publish(workflow, tmp_root)
        test_negative_cases(workflow, tmp_root)
    finally:
        shutil.rmtree(tmp_root, ignore_errors=True)
    print("plugin catalog publish workflow simulation passed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
