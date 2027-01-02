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


def load_reusable(name: str) -> dict:
    import yaml

    path = REPO_ROOT / ".github" / "workflows" / name
    data = yaml.safe_load(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict) or not isinstance(data.get("jobs"), dict):
        raise AssertionError(f"reusable workflow {name} did not parse into jobs")
    return data


def find_step(workflow: dict, job: str, name: str) -> dict:
    for step in workflow["jobs"][job].get("steps", []):
        if step.get("name") == name:
            return step
    raise AssertionError(f"workflow step {name!r} not found in job {job!r}")


def _split_top_level(text: str, operator: str) -> list[str]:
    parts: list[str] = []
    depth = 0
    quote = False
    start = 0
    index = 0
    while index < len(text):
        char = text[index]
        if char == "'":
            quote = not quote
            index += 1
            continue
        if not quote:
            if char == "(":
                depth += 1
            elif char == ")":
                depth -= 1
            elif depth == 0 and text.startswith(operator, index):
                parts.append(text[start:index].strip())
                index += len(operator)
                start = index
                continue
        index += 1
    parts.append(text[start:].strip())
    return parts


def _strip_outer_parens(text: str) -> str:
    if not (text.startswith("(") and text.endswith(")")):
        return text
    depth = 0
    quote = False
    for index, char in enumerate(text):
        if char == "'":
            quote = not quote
            continue
        if quote:
            continue
        if char == "(":
            depth += 1
        elif char == ")":
            depth -= 1
            if depth == 0 and index != len(text) - 1:
                return text
    return text[1:-1]


def eval_condition(
    expr: str,
    *,
    results: dict[str, str] | None = None,
    outputs: dict[str, dict[str, str]] | None = None,
    matrix: dict[str, str] | None = None,
) -> bool:
    """Evaluate the subset of GitHub Actions expressions used by publish jobs."""
    results = results or {}
    outputs = outputs or {}
    matrix = matrix or {}
    text = " ".join(str(expr).split())
    text = text.replace(
        "format('refs/heads/{0}', github.event.repository.default_branch)",
        "'refs/heads/main'",
    )

    def resolve(name: str) -> str:
        name = name.strip()
        if name == "github.repository":
            return "Ravino/voicego"
        if name == "github.ref":
            return "refs/heads/main"
        if name == "github.event.repository.default_branch":
            return "main"
        match = re.fullmatch(r"needs\.([A-Za-z0-9_-]+)\.result", name)
        if match:
            job = match.group(1)
            if job not in results:
                raise AssertionError(f"condition references unknown job result {job!r}")
            return results[job]
        match = re.fullmatch(r"needs\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_]+)", name)
        if match:
            job, key = match.groups()
            if job not in outputs or key not in outputs[job]:
                raise AssertionError(f"condition references unknown output {job}.{key}")
            return outputs[job][key]
        match = re.fullmatch(r"matrix\.([A-Za-z0-9_]+)", name)
        if match:
            return matrix.get(match.group(1), "")
        raise AssertionError(f"unsupported condition reference: {name!r}")

    def evaluate(part: str) -> bool:
        part = part.strip()
        or_parts = _split_top_level(part, "||")
        if len(or_parts) > 1:
            return any(evaluate(item) for item in or_parts)
        and_parts = _split_top_level(part, "&&")
        if len(and_parts) > 1:
            return all(evaluate(item) for item in and_parts)
        inner = _strip_outer_parens(part)
        if inner != part:
            return evaluate(inner)
        if part == "always()":
            return True
        match = re.fullmatch(r"(.+?)\s*(==|!=)\s*'([^']*)'", part)
        if not match:
            raise AssertionError(f"unsupported workflow condition atom: {part!r}")
        name, op, expected = match.groups()
        actual = resolve(name)
        return actual == expected if op == "==" else actual != expected

    return evaluate(text)


def test_parallel_gate_and_split_artifacts(workflow: dict) -> None:
    jobs = workflow["jobs"]
    assemble = jobs["assemble-catalog"]
    smoke = jobs["smoke"]
    sign = jobs["sign-publish"]
    tools = jobs["catalog-tools"]
    gate = jobs["quality-gate"]

    assemble_needs = set(assemble.get("needs", []))
    if "quality-gate" in assemble_needs:
        raise AssertionError("assemble-catalog still waits for quality-gate")
    if "catalog-tools" in assemble_needs:
        raise AssertionError("assemble-catalog must not wait for catalog-tools")
    smoke_needs = set(smoke.get("needs", []))
    for dep in ("verify-lock", "plan", "assemble-catalog", "catalog-tools"):
        if dep not in smoke_needs:
            raise AssertionError(f"smoke must need {dep}")
    if "quality-gate" in smoke_needs:
        raise AssertionError("smoke must not serialize behind quality-gate")
    for dep in ("catalog-tools", "quality-gate"):
        if dep not in set(sign.get("needs", [])):
            raise AssertionError(f"sign-publish must need {dep}")

    if tools.get("needs") != ["verify-lock", "plan"]:
        raise AssertionError(f"catalog-tools needs changed: {tools.get('needs')!r}")
    if "quality-gate" in str(tools.get("if", "")):
        raise AssertionError("catalog-tools must run parallel to quality-gate")
    if tools.get("strategy", {}).get("matrix", {}).get("arch") != ["amd64", "arm64"]:
        raise AssertionError("catalog-tools must build both arches in a matrix")
    tools_runs = "\n".join(
        step.get("run", "") for step in tools.get("steps", []) if step.get("run")
    )
    for needle in (
        "make voicego-cli",
        "./cmd/voicegod",
        "ssip_probe",
        "asset_server",
        "elfcheck",
        "runtime_check",
        "catalog-tools-${TOOLS_ARCH}.tar",
    ):
        if needle not in tools_runs:
            raise AssertionError(f"catalog-tools build missing {needle!r}")
    if tools.get("permissions") != {"contents": "read"}:
        raise AssertionError("catalog-tools must stay read-only")

    uploads = {
        step.get("with", {}).get("name"): step
        for job in jobs.values()
        for step in job.get("steps", []) or []
        if str(step.get("uses", "")).startswith("actions/upload-artifact")
    }
    if uploads["catalog-tools-${{ matrix.arch }}"]["with"]["path"] != (
        "build/artifact-tars/catalog-tools-${{ matrix.arch }}.tar"
    ):
        raise AssertionError("per-arch catalog-tools artifact path changed")
    for arch in ("amd64", "arm64"):
        upload = uploads[f"smoke-catalog-{arch}"]
        expected = f"contains(format(',{{0}},', needs.plan.outputs.arches), ',{arch},')"
        if upload.get("if") != expected:
            raise AssertionError(f"smoke-catalog-{arch} arch guard changed: {upload.get('if')!r}")

    smoke_assets_download = next(
        step
        for step in smoke.get("steps", [])
        if str(step.get("uses", "")).startswith("actions/download-artifact")
        and step.get("with", {}).get("name") == "smoke-assets"
    )
    if smoke_assets_download.get("if") != "matrix.role == 'positive'":
        raise AssertionError("smoke-assets download must be positive-row only")
    if not eval_condition(
        smoke_assets_download["if"], matrix={"role": "positive"}
    ):
        raise AssertionError("positive smoke row must download smoke-assets")
    if eval_condition(smoke_assets_download["if"], matrix={"role": "negative"}):
        raise AssertionError("negative smoke row must skip smoke-assets")
    extract = find_step(workflow, "smoke", "Extract catalog staging and smoke tools")
    if extract.get("env", {}).get("SMOKE_ROLE") != "${{ matrix.role }}":
        raise AssertionError("smoke extraction does not forward matrix.role")
    extract_run = extract["run"]
    for needle in (
        'if [ "${SMOKE_ROLE}" = "positive" ]',
        "test ! -e build/plugin-catalog-build/smoke-assets",
        'smoke-catalog/smoke-catalog-${SMOKE_ARCH}.tar',
        'catalog-tools/catalog-tools-${SMOKE_ARCH}.tar',
    ):
        if needle not in extract_run:
            raise AssertionError(f"smoke extraction missing {needle!r}")
    run_step = find_step(workflow, "smoke", "Run isolated smoke container")
    if 'if [ "${SMOKE_ROLE}" = "positive" ]' not in run_step["run"]:
        raise AssertionError("negative smoke rows must not mount piper model dirs")

    # Gate barrier truth table: gate failure cancels publish; skipped is only
    # allowed when the plan says the core gate is not required.
    sign_if = sign["if"]
    base_results = {
        "verify-lock": "success",
        "plan": "success",
        "assemble-catalog": "success",
        "verify-reproduce": "success",
        "smoke": "success",
        "catalog-tools": "success",
        "quality-gate": "success",
    }
    outputs = {
        "plan": {
            "mode": "publish",
            "has_changes": "true",
            "core_gate": "true",
        }
    }
    for core_gate, gate_result, expected in (
        ("true", "success", True),
        ("true", "failure", False),
        ("true", "cancelled", False),
        ("true", "skipped", False),
        ("false", "skipped", True),
        ("false", "success", True),
        ("false", "failure", False),
    ):
        results = dict(base_results, **{"quality-gate": gate_result})
        plan_outputs = dict(outputs["plan"], core_gate=core_gate)
        actual = eval_condition(
            sign_if, results=results, outputs={"plan": plan_outputs}
        )
        if actual is not expected:
            raise AssertionError(
                f"sign gate barrier wrong for core_gate={core_gate} "
                f"gate={gate_result}: got {actual}, want {expected}"
            )
    for dep in ("smoke", "verify-reproduce", "assemble-catalog", "catalog-tools"):
        results = dict(base_results, **{dep: "failure"})
        if eval_condition(sign_if, results=results, outputs=outputs):
            raise AssertionError(f"sign-publish must not run when {dep} failed")
    assemble_results = {
        "verify-lock": "success",
        "plan": "success",
        "build-native": "success",
        "data-assets": "success",
        "piper-streaming-tests": "success",
        "quality-gate": "failure",
    }
    if not eval_condition(assemble["if"], results=assemble_results, outputs=outputs):
        raise AssertionError("assemble must start when only quality-gate failed")
    smoke_results = dict(
        assemble_results,
        **{"assemble-catalog": "success", "catalog-tools": "success"},
    )
    if not eval_condition(smoke["if"], results=smoke_results, outputs=outputs):
        raise AssertionError("smoke must start when only quality-gate failed")
    gate_failed_results = dict(base_results, **{"quality-gate": "failure"})
    if eval_condition(sign_if, results=gate_failed_results, outputs=outputs):
        raise AssertionError("failed quality-gate must block sign-publish")
    if gate.get("permissions") != {"contents": "read"}:
        raise AssertionError("quality-gate permissions changed")
    print(
        "parallel gate/artifacts: quality-gate blocks only sign-publish; "
        "assemble+smoke parallel; per-arch tools/smoke-catalog; negative rows "
        "skip smoke-assets and models"
    )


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
    (data_stage / "piper").mkdir(parents=True, exist_ok=True)
    (data_stage / "piper-streaming").mkdir(parents=True, exist_ok=True)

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
            ("piper-streaming", "1.1.0"),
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
                "recipe": "rhvoice-voice-pack-release-v1",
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
                "recipe": "espeak-voice-pack-release-v1",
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
    streaming_external_sums: dict[str, str] = {}
    for voice in streaming_voices:
        asset_id = f"piper-streaming-{voice}"
        archive = f"{asset_id}-1.0.0.tar.gz"
        digest = sha256_bytes(
            f"fixture streaming external {archive}\n".encode("ascii")
        )
        sidecar = f"{digest}  {archive}\n".encode("ascii")
        streaming_external_sums[archive] = digest
        streaming_external_sums[archive + ".sha256"] = sha256_bytes(sidecar)
        streaming_entries.append(
            {
                "id": asset_id,
                "asset_version": "1.0.0",
                "archive": archive,
                "sha256": digest,
                "size": 1000 + len(archive),
                "source_url": "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1",
                "source_revision": "voicepacks-v1",
                "build_recipe": "piper-streaming-voice-pack-release-v1",
            }
        )
    (data_stage / "piper-streaming" / "piper-streaming-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "piper-streaming",
                "recipe": "piper-streaming-voice-pack-release-v1",
                "source_url": "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1",
                "source_revision": "voicepacks-v1",
                "assets": streaming_entries,
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )

    piper_voices = (
        "de_DE-thorsten-medium",
        "en_US-amy-low",
        "en_US-lessac-medium",
        "ru_RU-dmitri-medium",
        "ru_RU-irina-medium",
    )
    piper_data_entries = []
    piper_external_sums: dict[str, str] = {}
    for voice in piper_voices:
        archive = f"{voice}-1.1.0.tar.gz"
        digest = sha256_bytes(f"fixture piper external {archive}\n".encode("ascii"))
        sidecar = f"{digest}  {archive}\n".encode("ascii")
        piper_external_sums[archive] = digest
        piper_external_sums[archive + ".sha256"] = sha256_bytes(sidecar)
        piper_data_entries.append(
            {
                "id": voice,
                "asset_version": "1.1.0",
                "archive": archive,
                "sha256": digest,
                "size": 1000 + len(archive),
                "source_url": "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1",
                "source_revision": "voicepacks-v1",
                "build_recipe": "piper-model-release-v1",
            }
        )
    (data_stage / "piper" / "piper-data-manifest.json").write_text(
        json.dumps(
            {
                "schema_version": 1,
                "engine": "piper",
                "recipe": "piper-model-release-v1",
                "source_url": "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1",
                "source_revision": "voicepacks-v1",
                "assets": piper_data_entries,
            },
            indent=2,
            sort_keys=True,
        )
        + "\n",
        encoding="utf-8",
    )

    # Build a schema-2 index referencing every fixture archive so the
    # base-merge preflight can validate the SHA256SUMS union.
    manifest_names = {
        "rhvoice": "rhvoice-data-manifest.json",
        "espeak": "espeak-data-manifest.json",
        "espeak-ng": "espeak-ng-data-manifest.json",
        "newfon": "newfon-rulex-data-manifest.json",
        "granit": "granit-voice-data-manifest.json",
        "lumen": "lumen-voice-data-manifest.json",
        "vesper": "vesper-voice-data-manifest.json",
        "zarya": "zarya-voice-data-manifest.json",
        "kadet": "kadet-voice-data-manifest.json",
        "largo": "largo-voice-data-manifest.json",
        "tremola": "tremola-voice-data-manifest.json",
        "piper": "piper-data-manifest.json",
        "piper-streaming": "piper-streaming-data-manifest.json",
    }
    versions_by_engine: dict[str, dict[str, list[dict]]] = {}
    for name in engine_bundles:
        # Engine names with hyphens (espeak-ng, piper-streaming) need prefix
        # parsing rather than split.
        for candidate in (
            "espeak-ng",
            "piper-streaming",
            "rhvoice",
            "espeak",
            "newfon",
            "piper",
            "granit",
            "lumen",
            "vesper",
            "zarya",
            "kadet",
            "largo",
            "tremola",
        ):
            if name.startswith(candidate + "-"):
                rest = name[len(candidate) + 1 :]
                version, tail = rest.split("-linux-", 1)
                arch = tail.split(".", 1)[0]
                engine = candidate
                break
        info = json.loads(
            json.dumps(
                {
                    "sha256": sha256_bytes((signed / name).read_bytes()),
                    "size": (signed / name).stat().st_size,
                }
            )
        )
        versions_by_engine.setdefault(engine, {}).setdefault(version, []).append(
            {
                "variant": "bundled",
                "os": "linux",
                "arch": arch,
                "url": "https://example.invalid/" + name,
                "sha256": info["sha256"],
                "size": info["size"],
                "format": "tar.gz",
            }
        )
    index_plugins: dict[str, dict] = {}
    for engine in (
        "rhvoice",
        "espeak",
        "espeak-ng",
        "newfon",
        "granit",
        "lumen",
        "vesper",
        "zarya",
        "kadet",
        "largo",
        "tremola",
        "piper-streaming",
        "piper",
    ):
        assets = []
        mname = manifest_names.get(engine)
        if mname and (data_stage / engine / mname).is_file():
            doc = json.loads((data_stage / engine / mname).read_text(encoding="utf-8"))
            for asset in doc.get("assets", []):
                url = asset.get("url") or "https://example.invalid/" + asset["archive"]
                assets.append(
                    {
                        "id": asset["id"],
                        "asset_version": asset["asset_version"],
                        "artifacts": [
                            {
                                "variant": "data",
                                "url": url,
                                "sha256": asset["sha256"],
                                "size": asset["size"],
                            }
                        ],
                    }
                )
        index_plugins[engine] = {
            "engine": engine,
            "display_name": engine,
            "description": engine,
            "source_repo": "https://example.invalid/" + engine,
            "publisher_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
            "tags": [],
            "versions": {
                version: {
                    "plugin_version": version,
                    "assets": version_assets,
                }
                for version, version_assets in sorted(
                    versions_by_engine.get(engine, {}).items()
                )
            },
            "assets": assets,
        }
    index_doc = {
        "schema_version": 2,
        "asset_contract_version": 1,
        "requires_manifest_schema": 2,
        "plugins": index_plugins,
    }
    write_bytes(
        signed / "plugin-index-v2.json",
        json.dumps(index_doc, indent=2, sort_keys=True).encode("utf-8") + b"\n",
    )
    lines = []
    for path in sorted(signed.iterdir()):
        if path.name == "SHA256SUMS":
            continue
        lines.append(f"{sha256_bytes(path.read_bytes())}  {path.name}\n")
    for name, digest in sorted(piper_external_sums.items()):
        lines.append(f"{digest}  {name}\n")
    for name, digest in sorted(streaming_external_sums.items()):
        lines.append(f"{digest}  {name}\n")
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
    workflows = {
        "plugin-catalog-publish.yml": workflow,
        "engine-build.yml": load_reusable("engine-build.yml"),
        "data-assets.yml": load_reusable("data-assets.yml"),
    }
    for wf_name, wf in workflows.items():
        for job_name, job in wf["jobs"].items():
            for step in job.get("steps", []) or []:
                run = step.get("run")
                if not isinstance(run, str):
                    continue
                script_path = shell_dir / f"{count:03d}-{wf_name}-{job_name}.sh"
                script_path.write_text(run, encoding="utf-8")
                proc = subprocess.run(
                    ["bash", "-n", str(script_path)],
                    text=True,
                    capture_output=True,
                    check=False,
                )
                if proc.returncode != 0:
                    raise AssertionError(
                        f"bash -n failed for {wf_name}/{job_name}/{step.get('name')}: {proc.stderr}"
                    )
                count += 1
    if count == 0:
        raise AssertionError("workflow has no run blocks checked")
    print(f"yaml/shell: parsed {len(workflow['jobs'])} publish jobs; bash -n passed {count} run blocks")


def test_pinned_build_revisions(workflow: dict) -> None:
    engine_workflow = load_reusable("engine-build.yml")
    all_runs: list[tuple[str, str, str]] = []
    for wf in (workflow, engine_workflow, load_reusable("data-assets.yml")):
        for job_name, job in wf["jobs"].items():
            for step in job.get("steps", []) or []:
                run = step.get("run")
                if isinstance(run, str):
                    all_runs.append((job_name, step.get("name", ""), run))
    for job_name, step_name, run in all_runs:
        if re.search(r"--revision\s+[\"']?\$\{?GITHUB_SHA", run):
            raise AssertionError(
                f"{job_name}/{step_name} still passes GITHUB_SHA as --revision"
            )
    native_run = find_step(
        engine_workflow, "build", "Build native bundle twice and compare determinism"
    )["run"]
    for needle in (
        'python3 scripts/plugin_build_revisions.py resolve --engine "${ENGINE}" --repo .',
        'test -n "${resolved_revision}"',
        '--revision "${resolved_revision}"',
    ):
        if needle not in native_run:
            raise AssertionError(f"engine-build native step missing {needle!r}")
    assemble_source = (SCRIPTS_DIR / "plugin_catalog_assemble.py").read_text(encoding="utf-8")
    if "--require-pinned-revisions" not in assemble_source:
        raise AssertionError("catalog assemble helper lacks --require-pinned-revisions")
    if re.search(r"--revision(?!-pins)(?=\s)", assemble_source):
        raise AssertionError("catalog assemble helper passes --revision")
    verify_lock_runs = [
        run
        for job_name, _step_name, run in all_runs
        if job_name == "verify-lock"
    ]
    if not any(
        "plugin_build_revisions.py check-lock" in run
        and "for engine in piper-streaming granit lumen vesper zarya kadet largo tremola newfon" in run
        and '--engine "${engine}"' in run
        for run in verify_lock_runs
    ):
        raise AssertionError("verify-lock does not cross-check the external engine pins")
    dynamic_matrices = {
        "build-native": ("${{ fromJSON(needs.plan.outputs.build_matrix) }}",),
        "data-assets": ("${{ fromJSON(needs.plan.outputs.data_matrix) }}",),
        "reproduce-native": ("${{ fromJSON(needs.plan.outputs.reproduce_native_json) }}",),
        "reproduce-data": ("${{ fromJSON(needs.plan.outputs.data_matrix) }}",),
        "smoke": (
            "${{ fromJson(needs.plan.outputs.smoke_matrix) }}",
            "${{ fromJSON(needs.plan.outputs.smoke_matrix) }}",
        ),
    }
    for job_name, expected in dynamic_matrices.items():
        matrix = workflow["jobs"][job_name]["strategy"]["matrix"]
        if not isinstance(matrix, str) or matrix.strip() not in expected:
            raise AssertionError(
                f"{job_name} matrix must be the plan output object (include list inside JSON), got {matrix!r}"
            )
    prepare_run = find_step(engine_workflow, "build", "Prepare pinned native inputs")["run"]
    if (
        "resolve_plugin_inputs.py engine" not in prepare_run
        or "granit|lumen|vesper|zarya|kadet|newfon|largo|tremola)" not in prepare_run
        or '--engine "${ENGINE}"' not in prepare_run
    ):
        raise AssertionError("engine-build does not resolve external engine inputs")
    print(
        "pinned revisions: reusable engine build resolves per-engine pin; catalog "
        "assemble helper requires pinned revisions; plan-driven native matrix"
    )


def test_protected_environment_order(workflow: dict) -> None:
    job = workflow["jobs"]["sign-publish"]
    if job.get("environment") != "plugin-catalog":
        raise AssertionError("sign-publish protected environment changed")
    if job.get("needs") != [
        "verify-lock",
        "plan",
        "assemble-catalog",
        "verify-reproduce",
        "smoke",
        "catalog-tools",
        "quality-gate",
    ]:
        raise AssertionError(f"sign-publish needs changed: {job.get('needs')!r}")
    repro = workflow["jobs"].get("verify-reproduce")
    if repro is None:
        raise AssertionError("verify-reproduce job missing")
    if "environment" in repro:
        raise AssertionError("verify-reproduce must not use a protected environment")
    if repro.get("permissions") != {"contents": "read"}:
        raise AssertionError("verify-reproduce must stay read-only")
    if repro.get("needs") != [
        "verify-lock",
        "plan",
        "assemble-catalog",
        "reproduce-native",
        "reproduce-data",
    ]:
        raise AssertionError(f"verify-reproduce needs changed: {repro.get('needs')!r}")
    for matrix_job in ("reproduce-native", "reproduce-data"):
        if workflow["jobs"][matrix_job].get("uses") not in (
            "./.github/workflows/engine-build.yml",
            "./.github/workflows/data-assets.yml",
        ):
            raise AssertionError(f"{matrix_job} does not call a reusable workflow")
    if "smoke" not in job["needs"] or "verify-reproduce" not in job["needs"]:
        raise AssertionError("publish must wait for smoke and reproduction")
    for job_name, job_def in workflow["jobs"].items():
        blob = json.dumps(job_def)
        if "secrets.VOICEGO_PLUGIN_SIGNING_KEY_PEM" in blob and job_name != "sign-publish":
            raise AssertionError(f"signing secret exposed to non-publish job {job_name}")
    for reusable in ("engine-build.yml", "data-assets.yml"):
        text = (REPO_ROOT / ".github" / "workflows" / reusable).read_text(encoding="utf-8")
        if "secrets." in text or "VOICEGO_PLUGIN_SIGNING_KEY_PEM" in text:
            raise AssertionError(f"reusable workflow {reusable} references secrets")
    names = [step.get("name") for step in job.get("steps", [])]
    order = [
        "Fetch fresh base and verify base digests",
        "Archive previous mutable catalog trio",
        "Upload previous mutable catalog trio",
        "Sign schema-2 catalog with isolated temporary key",
        "Verify signed catalog and write checksums",
        "Preflight publish and verify signed inputs",
        "Re-check base digests before publish",
        "Sign and publish verified catalog with builder --publish",
        "Post-verify published release",
    ]
    positions = [names.index(name) for name in order]
    if positions != sorted(positions):
        raise AssertionError("protected publish step order changed")
    publish_idx = names.index("Sign and publish verified catalog with builder --publish")
    preflight_idx = names.index("Preflight publish and verify signed inputs")
    post_idx = names.index("Post-verify published release")
    sign_idx = names.index("Sign schema-2 catalog with isolated temporary key")
    if not (sign_idx < preflight_idx < publish_idx < post_idx):
        raise AssertionError("preflight/signing/post-verify order changed")
    for step_idx in (sign_idx, publish_idx):
        secret = job["steps"][step_idx].get("env", {}).get("VOICEGO_PLUGIN_SIGNING_KEY_PEM")
        if secret != "${{ secrets.VOICEGO_PLUGIN_SIGNING_KEY_PEM }}":
            raise AssertionError("signing secret wiring changed")
    rollback_step = job["steps"][names.index("Upload previous mutable catalog trio")]
    if rollback_step.get("with", {}).get("retention-days") not in (30, "30"):
        raise AssertionError("rollback trio artifact retention changed")
    python_setup = next(
        (
            step
            for step in job["steps"][:preflight_idx]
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
        "protected env: plugin-catalog publish waits for smoke/reproduce; base "
        "digests are verified before signing and again before publish; rollback "
        "artifact archived; signing secret only in sign-publish"
    )


SMOKE_MATRIX_KEYS = {"id", "arch", "runner", "image", "digest", "glibc", "role"}
SMOKE_MATRIX_EXTRA_KEYS = {"engines", "canonical"}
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
    r"^\$\{\{\s*fromJson\(needs\.plan\.outputs\.smoke_matrix\)\s*\}\}$"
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
    plan_outputs = workflow["jobs"]["plan"].get("outputs", {})
    if plan_outputs.get("smoke_matrix") != "${{ steps.plan.outputs.smoke_matrix }}":
        raise AssertionError("plan smoke_matrix output wiring changed")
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
    if not consumed or not consumed <= (SMOKE_MATRIX_KEYS | SMOKE_MATRIX_EXTRA_KEYS):
        raise AssertionError(f"smoke job consumes unexpected matrix keys: {sorted(consumed)}")

    # Regression guard: the broken pairing (object output with matrix.include)
    # must be rejected by the resolver, not silently pass.
    broken = copy.deepcopy(workflow)
    broken["jobs"]["smoke"]["strategy"]["matrix"] = {
        "include": "${{ fromJson(needs.plan.outputs.smoke_matrix) }}"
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
    env = step.get("env", {})
    if env.get("SMOKE_ARCH") != "${{ matrix.arch }}":
        raise AssertionError("smoke container step does not forward matrix.arch via SMOKE_ARCH")
    if env.get("SMOKE_ENGINES") != "${{ matrix.canonical != '' && matrix.canonical || matrix.engines }}":
        raise AssertionError("smoke container step does not select canonical engine rows")
    if env.get("SMOKE_CATALOG_ENGINES") != "${{ needs.plan.outputs.smoke_catalog_engines }}":
        raise AssertionError("smoke container step does not forward smoke catalog engines")
    run = step.get("run", "")
    for needle in (
        "smoke_install_2_8.sh",
        '--arch "${SMOKE_ARCH}"',
        'engines="${SMOKE_CATALOG_ENGINES}"',
        '--engines "${engines}"',
    ):
        if needle not in run:
            raise AssertionError(f"smoke container step missing {needle!r}")
    print("smoke arch: container step forwards --arch and --engines to smoke_install_2_8.sh")


def test_piper_streaming_asset_build_steps(workflow: dict) -> None:
    data_workflow = load_reusable("data-assets.yml")
    found = 0
    for job_name, job in data_workflow["jobs"].items():
        steps = job.get("steps", [])
        for step in steps:
            run = step.get("run", "")
            if not isinstance(run, str) or "build_piper_streaming_voice_assets.py" not in run:
                continue
            found += 1
            for needle in (
                "build-catalog",
                "--lock plugins/upstreams.lock.json",
                "--cache-dir build/pins/cache",
                "--out build/data-assets/piper-streaming",
            ):
                if needle not in run:
                    raise AssertionError(
                        f"{job_name}/{step.get('name')} missing {needle!r}"
                    )
    if found != 1:
        raise AssertionError(f"expected one reusable piper-streaming build, found {found}")
    if workflow["jobs"]["data-assets"].get("uses") != "./.github/workflows/data-assets.yml":
        raise AssertionError("publish data-assets does not call the reusable workflow")
    if workflow["jobs"]["reproduce-data"].get("uses") != "./.github/workflows/data-assets.yml":
        raise AssertionError("reproduce-data does not reuse the same data workflow")
    if workflow["jobs"]["reproduce-data"].get("with", {}).get("artifact_prefix") != "repro-data":
        raise AssertionError("reproduce-data artifact prefix changed")
    print(
        "piper-streaming assets: reusable data workflow stages the external "
        "voice-pack data manifest; reproduce-data reuses it"
    )


def test_piper_streaming_ci_tests(workflow: dict) -> None:
    data_job = workflow["jobs"]["data-assets"]
    if data_job.get("uses") != "./.github/workflows/data-assets.yml":
        raise AssertionError("data-assets must call the reusable workflow")
    if data_job.get("permissions") != {"contents": "read"}:
        raise AssertionError("data-assets permissions changed")
    data_workflow = load_reusable("data-assets.yml")
    data_names = [step.get("name") for step in data_workflow["jobs"]["build"].get("steps", [])]
    verify_name = "Verify built data assets against manifests and lock pins"
    if data_names.count(verify_name) != 1:
        raise AssertionError(
            f"expected one {verify_name!r} in data-assets workflow"
        )
    verify_run = find_step(data_workflow, "build", verify_name)["run"]
    if "scripts/verify_data_assets.py" not in verify_run:
        raise AssertionError("data verification is not using the shared script")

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
    for dep in ("verify-lock", "plan", "build-native", "data-assets"):
        if dep not in needs:
            raise AssertionError(f"piper-streaming-tests must need {dep}")
    if "needs.plan.outputs.piper_tests == 'true'" not in str(piper_job.get("if", "")):
        raise AssertionError("piper-streaming-tests is not plan-conditioned")
    steps = piper_job.get("steps", [])
    names = [step.get("name") for step in steps]
    contract_name = "Run piper-streaming contract test"
    real_name = "Run piper-streaming real-tag test"
    for name in (contract_name, real_name):
        if names.count(name) != 1:
            raise AssertionError(f"expected exactly one {name!r} step, found {names.count(name)}")
    contract_idx = names.index(contract_name)
    real_idx = names.index(real_name)
    modules_idx = names.index("Download Go modules")
    if not contract_idx < real_idx:
        raise AssertionError("piper-streaming CI test step ordering changed")
    if contract_idx < modules_idx:
        raise AssertionError("contract test runs before Go modules are downloaded")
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
    extract_run = find_step(workflow, "piper-streaming-tests", "Extract piper-streaming test inputs")["run"]
    for needle in (
        "publish-plan",
        "native-piper-streaming-amd64",
        "plugin_catalog_base_release.py",
        "--entry piper-streaming-voice-packs",
        "--only piper-streaming-en_US-amy-low-1.0.0.tar.gz",
        "resolve_plugin_inputs.py engine",
        "--engine piper-streaming",
        "build/piper-streaming-engine-input/include/piper_streaming_tts.h",
    ):
        if needle not in extract_run:
            raise AssertionError(f"piper test input extraction missing {needle!r}")

    assemble = workflow["jobs"]["assemble-catalog"]
    assemble_needs = assemble.get("needs", [])
    if isinstance(assemble_needs, str):
        assemble_needs = [assemble_needs]
    for dep in (
        "verify-lock",
        "plan",
        "build-native",
        "data-assets",
        "piper-streaming-tests",
    ):
        if dep not in assemble_needs:
            raise AssertionError(f"assemble job must need {dep}")
    if "quality-gate" in assemble_needs:
        raise AssertionError("assemble-catalog must not serialize behind quality-gate")
    if "needs.quality-gate" in str(assemble.get("if", "")):
        raise AssertionError("assemble-catalog condition must not depend on quality-gate")

    bundle = "build/native-artifacts/native-piper-streaming-amd64/piper-streaming-bundle"
    archive = "build/piper-streaming-model/piper-streaming-en_US-amy-low-1.0.0.tar.gz"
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
    real = steps[real_idx]
    real_run = real.get("run", "")
    for needle in (
        f'bundle="{bundle}"',
        f'archive="{archive}"',
        'engine_dir="build/piper-streaming-engine-input"',
        "scripts/test_piper_streaming_real.sh",
        'PIPER_STREAMING_ENGINE_DIR="${engine_dir}"',
        'PIPER_STREAMING_BUNDLE="${bundle}"',
        'PIPER_STREAMING_REAL_MODEL_ARCHIVE="${archive}"',
        "PIPER_STREAMING_REAL_STRICT=1",
        "PIPER_STREAMING_SKIP_CONTRACT=1",
        'PIPER_STREAMING_TEST_TIMEOUT="180s"',
    ):
        if needle not in real_run:
            raise AssertionError(f"real-tag test step missing {needle!r}")
    for run in (contract_run, real_run):
        if "secrets." in run:
            raise AssertionError("piper-streaming CI test step must not reference secrets")
    print(
        "piper-streaming CI: reusable data workflow is read-only; piper tests "
        "use slim inputs with base fallback and run contract/real checks"
    )


def test_artifact_handoff(workflow: dict, tmp_root: Path) -> None:
    engine_wf = load_reusable("engine-build.yml")
    data_wf = load_reusable("data-assets.yml")
    workspace = tmp_root / "artifact-handoff"
    workspace.mkdir()
    handoff = workspace / "contrib" / "build" / "smoke" / "artifact_handoff.sh"
    handoff.parent.mkdir(parents=True)
    shutil.copy2(REPO_ROOT / "contrib" / "build" / "smoke" / "artifact_handoff.sh", handoff)
    downloads = workspace / "build" / "artifact-downloads"

    for label, wf in (
        ("publish", workflow),
        ("engine", engine_wf),
        ("data", data_wf),
    ):
        for job_name, job in wf["jobs"].items():
            for step in job.get("steps", []) or []:
                uses = str(step.get("uses", ""))
                with_ = step.get("with", {})
                if uses.startswith("actions/upload-artifact"):
                    path = str(with_.get("path", ""))
                    if not path.endswith(".tar"):
                        raise AssertionError(
                            f"{label}/{job_name}/{step.get('name')} upload is not tar-wrapped: {path}"
                        )
                elif uses.startswith("actions/download-artifact"):
                    path = str(with_.get("path", ""))
                    if not path.startswith("build/artifact-downloads/"):
                        raise AssertionError(
                            f"{label}/{job_name}/{step.get('name')} download path not staged: {path}"
                        )

    # Reusable native pack -> assemble extract preserves executable modes.
    bundle = (
        workspace
        / "build"
        / "native-artifacts"
        / "native-rhvoice-amd64"
        / "rhvoice-bundle"
    )
    (bundle / "bin").mkdir(parents=True)
    binary = bundle / "bin" / "rhvoice-host"
    binary.write_bytes(b"#!/bin/sh\nexit 0\n")
    binary.chmod(0o755)
    (bundle / "share").mkdir()
    data_file = bundle / "share" / "data.txt"
    data_file.write_bytes(b"data\n")
    data_file.chmod(0o644)
    native_pack = find_step(engine_wf, "build", "Pack native build artifact")
    expect_success(
        run_shell_step(
            native_pack,
            workspace,
            extra_env={"ENGINE": "rhvoice", "ARCH": "amd64"},
        ),
        "pack native artifact",
    )
    tar_name = "native-rhvoice-amd64.tar"
    src = workspace / "build" / "native-artifact-tar" / tar_name
    dst = downloads / "native" / tar_name
    dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(src, dst)
    dst.chmod(0o644)
    plan = workspace / "build" / "publish-plan" / "plan.json"
    plan.parent.mkdir(parents=True, exist_ok=True)
    plan.write_text(
        json.dumps(
            {
                "build_matrix": [
                    {"engine": "rhvoice", "arch": "amd64", "runner": "ubuntu-24.04"}
                ],
                "data_matrix": [],
                "data_manifest_engines": [],
            }
        )
        + "\n",
        encoding="utf-8",
    )
    # Actions artifact flattening to 0644.
    for path in (workspace / "build" / "native-artifacts").rglob("*"):
        if path.is_file():
            path.chmod(0o644)
    native_extract = find_step(
        workflow, "assemble-catalog", "Extract native build artifacts"
    )
    expect_success(run_shell_step(native_extract, workspace), "extract native artifact")
    if (binary.stat().st_mode & 0o777) != 0o755:
        raise AssertionError("native extraction did not restore executable mode")
    if (data_file.stat().st_mode & 0o777) != 0o644:
        raise AssertionError("native extraction changed data mode")

    # Split contract/smoke-catalog/smoke-assets/per-arch tools pack, then smoke
    # extraction for positive and negative rows.
    contract = workspace / "build" / "contract-pack" / "catalog-contract"
    contract.mkdir(parents=True)
    (contract / "plan.json").write_text('{"build_matrix":[]}\n', encoding="utf-8")
    tars = workspace / "build" / "artifact-tars"
    tars.mkdir(parents=True)

    def pack_member(
        src_root: Path,
        member: str,
        artifact_name: str,
        dest_file: Path | None = None,
    ) -> None:
        proc = subprocess.run(
            [
                "bash",
                str(handoff),
                "pack",
                str(src_root),
                member,
                str(tars / f"{artifact_name}.tar"),
            ],
            cwd=workspace,
            text=True,
            capture_output=True,
            check=False,
        )
        if proc.returncode != 0:
            raise AssertionError(f"pack {artifact_name} failed: {proc.stderr}")
        dest = dest_file or (downloads / artifact_name / f"{artifact_name}.tar")
        dest.parent.mkdir(parents=True, exist_ok=True)
        if dest.exists():
            dest.unlink()
        shutil.copyfile(tars / f"{artifact_name}.tar", dest)

    pack_member(workspace / "build" / "contract-pack", "catalog-contract", "catalog-contract")
    for arch in ("amd64", "arm64"):
        catalog_root = workspace / "build" / f"smoke-catalog-pack-{arch}"
        catalog_stage = catalog_root / "plugin-catalog-build"
        (catalog_stage / "smoke-catalog").mkdir(parents=True)
        for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "trust-key.json"):
            (catalog_stage / "smoke-catalog" / name).write_text("{}\n", encoding="utf-8")
        (catalog_stage / "catalog").mkdir()
        pack_member(
            catalog_root,
            "plugin-catalog-build",
            f"smoke-catalog-{arch}",
            downloads / "smoke-catalog" / f"smoke-catalog-{arch}.tar",
        )
        tools_root = workspace / "build" / f"catalog-tools-pack-{arch}"
        tools = tools_root / "catalog-tools"
        cli = tools / "cli" / arch / "voicego"
        cli.parent.mkdir(parents=True, exist_ok=True)
        cli.write_bytes(b"#!/bin/sh\nexit 0\n")
        cli.chmod(0o755)
        (tools / "cli" / arch / "voicegod").write_bytes(b"#!/bin/sh\nexit 0\n")
        (tools / "cli" / arch / "voicegod").chmod(0o755)
        for tool in (
            "ssip-probe",
            "smoke-asset-server",
            "smoke-elfcheck",
            "smoke-runtime-check",
        ):
            path = tools / "smoke-tools" / arch / "bin" / tool
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b"#!/bin/sh\nexit 0\n")
            path.chmod(0o755)
        pack_member(
            tools_root,
            "catalog-tools",
            f"catalog-tools-{arch}",
            downloads / "catalog-tools" / f"catalog-tools-{arch}.tar",
        )
    smoke_assets_root = workspace / "build" / "smoke-assets-pack"
    smoke_assets_stage = smoke_assets_root / "plugin-catalog-build"
    (smoke_assets_stage / "catalog").mkdir(parents=True)
    (smoke_assets_stage / "catalog" / "espeak-data.tar.gz").write_bytes(b"data\n")
    for engine in ("piper", "piper-streaming"):
        model_dir = smoke_assets_stage / "smoke-assets" / engine
        model_dir.mkdir(parents=True, exist_ok=True)
        (model_dir / "model.tar.gz").write_bytes(b"model\n")
    pack_member(smoke_assets_root, "plugin-catalog-build", "smoke-assets")
    smoke_extract = find_step(workflow, "smoke", "Extract catalog staging and smoke tools")
    expect_success(
        run_shell_step(
            smoke_extract,
            workspace,
            extra_env={"SMOKE_ARCH": "amd64", "SMOKE_ROLE": "positive"},
        ),
        "extract positive smoke artifacts",
    )
    for rel in (
        "build/plugin-catalog-build/cli/amd64/voicego",
        "build/plugin-catalog-build/cli/amd64/voicegod",
        "build/smoke-tools/amd64/bin/smoke-elfcheck",
        "build/plugin-catalog-build/catalog/espeak-data.tar.gz",
        "build/plugin-catalog-build/smoke-assets/piper/model.tar.gz",
        "build/plugin-catalog-build/smoke-catalog/trust-key.json",
    ):
        path = workspace / rel
        if not path.is_file():
            raise AssertionError(f"positive smoke extraction missing {rel}")
        if rel.endswith(("voicego", "voicegod", "smoke-elfcheck")):
            if (path.stat().st_mode & 0o777) != 0o755:
                raise AssertionError(f"smoke extraction did not preserve mode for {rel}")
    # Negative rows must not need the positive smoke-assets artifact or models.
    shutil.rmtree(downloads / "smoke-assets")
    expect_success(
        run_shell_step(
            smoke_extract,
            workspace,
            extra_env={"SMOKE_ARCH": "amd64", "SMOKE_ROLE": "negative"},
        ),
        "extract negative smoke artifacts",
    )
    if (workspace / "build/plugin-catalog-build/smoke-assets").exists():
        raise AssertionError("negative smoke extraction staged unused smoke-assets")
    for rel in (
        "build/plugin-catalog-build/cli/amd64/voicego",
        "build/smoke-tools/amd64/bin/smoke-elfcheck",
        "build/plugin-catalog-build/smoke-catalog/trust-key.json",
        "build/plugin-catalog-build/catalog",
    ):
        if not (workspace / rel).exists():
            raise AssertionError(f"negative smoke extraction missing {rel}")

    # Rollback artifact captures only the previous mutable trio.
    base_trio = workspace / "build" / "base-trio"
    base_trio.mkdir(parents=True)
    for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "SHA256SUMS"):
        (base_trio / name).write_text(f"previous {name}\n", encoding="utf-8")
    rollback_pack = find_step(
        workflow, "sign-publish", "Archive previous mutable catalog trio"
    )
    expect_success(
        run_shell_step(
            rollback_pack,
            workspace,
            extra_env={
                "BASE_INDEX_SHA256": "0" * 64,
                "BASE_TRIO_SHA256": "1" * 64,
                "CATALOG_RELEASE_TAG": "plugin-catalog",
                "CATALOG_RELEASE_REPO": "Ravino/voicego",
            },
        ),
        "pack rollback trio",
    )
    rollback_tar = workspace / "build/artifact-tars/plugin-catalog-previous.tar"
    with tarfile.open(rollback_tar, "r") as tf:
        names = set(tf.getnames())
    expected_member = {
        "plugin-catalog-previous/plugin-index-v2.json",
        "plugin-catalog-previous/plugin-index-v2.json.sig",
        "plugin-catalog-previous/SHA256SUMS",
        "plugin-catalog-previous/rollback.json",
    }
    if not expected_member <= names:
        raise AssertionError(f"rollback artifact members mismatch: {sorted(names)}")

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
            "catalog-contract",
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
            str(rollback_tar),
            str(workspace / "build" / "wrong-dest"),
            "catalog-tools",
        ],
        cwd=workspace,
        text=True,
        capture_output=True,
        check=False,
    )
    expect_failure(proc, "artifact wrong member rejected", "unexpected archive entry")
    print(
        "artifact handoff: deterministic tar wrapping preserves exec modes, split "
        "contract/smoke/tools handoff works, rollback trio archived, traversal rejected"
    )


def test_assemble_pack_split_step(workflow: dict, tmp_root: Path) -> None:
    workspace = tmp_root / "assemble-pack-split"
    workspace.mkdir()
    handoff = workspace / "contrib" / "build" / "smoke" / "artifact_handoff.sh"
    handoff.parent.mkdir(parents=True)
    shutil.copy2(REPO_ROOT / "contrib" / "build" / "smoke" / "artifact_handoff.sh", handoff)
    shutil.copytree(SCRIPTS_DIR, workspace / "scripts")
    plan_dir = workspace / "build" / "publish-plan"
    (plan_dir / "base-trio").mkdir(parents=True)
    plan_dir.joinpath("plan.json").write_text(
        json.dumps(
            {
                "data_manifest_engines": [],
                "smoke_catalog_engines": "piper,espeak",
                "smoke_matrix": [{"id": "debian-12", "arch": "amd64"}],
            }
        )
        + "\n",
        encoding="utf-8",
    )
    plan_dir.joinpath("base-assets.json").write_text("{}\n", encoding="utf-8")
    for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "SHA256SUMS"):
        plan_dir.joinpath("base-trio", name).write_text(f"base {name}\n", encoding="utf-8")
    stage = workspace / "build" / "plugin-catalog-build"
    (stage / "catalog").mkdir(parents=True)
    (stage / "data-assets").mkdir()
    (stage / "catalog" / "plugin-index-v2.json").write_text("{}\n", encoding="utf-8")
    smoke_pack = workspace / "build" / "smoke-pack" / "plugin-catalog-build"
    smoke_catalog = smoke_pack / "smoke-catalog"
    smoke_catalog.mkdir(parents=True)
    for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "trust-key.json"):
        smoke_catalog.joinpath(name).write_text("{}\n", encoding="utf-8")
    for arch in ("amd64", "arm64"):
        for engine in ("piper", "espeak"):
            archive = smoke_catalog / f"{engine}-1.0.0-linux-{arch}.tar.gz"
            archive.write_bytes(f"{engine}-{arch}\n".encode("ascii"))
            (smoke_catalog / (archive.name + ".sha256")).write_text(
                f"{'0' * 64}  {archive.name}\n", encoding="ascii"
            )
    (smoke_pack / "catalog").mkdir()
    (smoke_pack / "catalog" / "espeak-data.tar.gz").write_bytes(b"data\n")
    for engine in ("piper", "piper-streaming"):
        model_dir = smoke_pack / "smoke-assets" / engine
        model_dir.mkdir(parents=True)
        (model_dir / "model.tar.gz").write_bytes(b"model\n")
    step = find_step(
        workflow, "assemble-catalog", "Pack catalog contract and split smoke assets"
    )
    for arches in ("amd64,arm64", "arm64"):
        expect_success(
            run_shell_step(step, workspace, extra_env={"PLAN_ARCHES": arches}),
            f"pack and split smoke assets for {arches}",
        )
        tars = workspace / "build" / "artifact-tars"
        contract_tar = tars / "catalog-contract.tar"
        with tarfile.open(contract_tar, "r") as tf:
            contract_names = {name.rstrip("/") for name in tf.getnames()}
        for expected in (
            "catalog-contract/plan.json",
            "catalog-contract/base-assets.json",
            "catalog-contract/base-trio/plugin-index-v2.json",
            "catalog-contract/merged-index/plugin-index-v2.json",
            "catalog-contract/smoke-manifest.json",
        ):
            if expected not in contract_names:
                raise AssertionError(f"catalog-contract missing {expected}")
        assets_tar = tars / "smoke-assets.tar"
        with tarfile.open(assets_tar, "r") as tf:
            asset_names = {name.rstrip("/") for name in tf.getnames()}
        if not any(name.endswith("catalog/espeak-data.tar.gz") for name in asset_names):
            raise AssertionError("smoke-assets missing data archive")
        if not any(name.endswith("smoke-assets/piper/model.tar.gz") for name in asset_names):
            raise AssertionError("smoke-assets missing piper model")
        if any("smoke-catalog" in name for name in asset_names):
            raise AssertionError("smoke-assets must not carry the smoke catalog")
        expected_arches = arches.split(",")
        for arch in ("amd64", "arm64"):
            tar_path = tars / f"smoke-catalog-{arch}.tar"
            if arch not in expected_arches:
                if tar_path.exists():
                    raise AssertionError(f"unexpected smoke catalog artifact for {arch}")
                continue
            if not tar_path.is_file():
                raise AssertionError(f"missing smoke-catalog-{arch}.tar")
            with tarfile.open(tar_path, "r") as tf:
                names = {name.rstrip("/") for name in tf.getnames()}
            if "plugin-catalog-build/catalog" not in names:
                raise AssertionError(f"smoke-catalog-{arch} missing empty catalog dir")
            if "plugin-catalog-build/smoke-catalog/trust-key.json" not in names:
                raise AssertionError(f"smoke-catalog-{arch} missing metadata")
            other = "arm64" if arch == "amd64" else "amd64"
            if any(f"-linux-{other}.tar.gz" in name for name in names):
                raise AssertionError(f"smoke-catalog-{arch} kept {other} archives")
            if not any(f"piper-1.0.0-linux-{arch}.tar.gz" in name for name in names):
                raise AssertionError(f"smoke-catalog-{arch} missing {arch} archive")
    print(
        "assemble pack: contract, positive smoke-assets and per-arch smoke "
        "catalogs split cleanly"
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


def test_reused_external_base_data_preflight(workflow: dict, tmp_root: Path) -> None:
    preflight_script = extract_heredoc(
        find_step(workflow, "sign-publish", "Preflight publish and verify signed inputs")["run"]
    )
    fixture = build_fixture(tmp_root / "reused-external-data")
    workspace = fixture["workspace"]
    data_stage = workspace / "build" / "plugin-catalog-build" / "data-assets"
    engines = sorted(
        child.name
        for child in data_stage.iterdir()
        if child.is_dir() and child.name != "piper"
    )
    plan_dir = workspace / "build" / "catalog-contract"
    plan_dir.mkdir(parents=True, exist_ok=True)
    (plan_dir / "plan.json").write_text(
        json.dumps({"data_manifest_engines": engines}) + "\n",
        encoding="utf-8",
    )
    shutil.rmtree(data_stage / "piper")
    base_trio = workspace / "build" / "base-trio"
    base_trio.mkdir(parents=True, exist_ok=True)
    for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "SHA256SUMS"):
        shutil.copy2(fixture["signed"] / name, base_trio / name)
    proc = run_workflow_python(fixture, preflight_script)
    expect_success(proc, "reused external base data preflight", "publish preflight passed")
    state = json.loads(
        (workspace / "build" / "publish-state.json").read_text(encoding="utf-8")
    )
    piper_archive = "de_DE-thorsten-medium-1.1.0.tar.gz"
    if piper_archive in state["local"]:
        raise AssertionError("preflight treated external piper model as a local catalog asset")
    if piper_archive in state["base_referenced"]:
        raise AssertionError("preflight required external piper model on the catalog release")
    if read_release(fixture)["uploads"]:
        raise AssertionError("external data preflight performed uploads")
    print(
        "reused external base data: piper voicepacks remain SHA256SUMS-only and are "
        "not required on the catalog release"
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
    expect_failure(proc, "legacy entry in SHA256SUMS", "SHA256SUMS does not cover exactly the merged catalog asset references")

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
        "rhvoice-voice-pack-release-v1",
        (("rhvoice-lang-ru", "1.0.0"), ("rhvoice-voice-anna", "1.0.0")),
        True,
    ),
    (
        "espeak",
        "espeak-data-manifest.json",
        "espeak-voice-pack-release-v1",
        (("espeak-data", "1.0.0"),),
        True,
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
        "piper",
        "piper-data-manifest.json",
        "piper-model-release-v1",
        tuple(
            (voice, "1.1.0")
            for voice in (
                "de_DE-thorsten-medium",
                "en_US-amy-low",
                "en_US-lessac-medium",
                "ru_RU-dmitri-medium",
                "ru_RU-irina-medium",
            )
        ),
        False,
    ),
    (
        "piper-streaming",
        "piper-streaming-data-manifest.json",
        "piper-streaming-voice-pack-release-v1",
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
        False,
    ),
)


def write_data_asset_fixture_tree(data_root: Path) -> None:
    for engine, manifest_name, recipe, assets, sidecars in DATA_ASSET_MANIFEST_FIXTURES:
        engine_dir = data_root / engine
        engine_dir.mkdir(parents=True, exist_ok=True)
        entries = []
        for asset_id, version in assets:
            archive = f"{asset_id}-{version}.tar.gz"
            if engine in ("piper", "piper-streaming"):
                if engine == "piper":
                    source_url = (
                        "https://github.com/Ravino/voicego-engine-piper/"
                        "releases/tag/voicepacks-v1"
                    )
                else:
                    source_url = (
                        "https://github.com/Ravino/voicego-engine-piper-streaming/"
                        "releases/tag/voicepacks-v1"
                    )
                info = {
                    "sha256": __import__("hashlib").sha256(
                        f"fixture {engine} data {archive}\n".encode("ascii")
                    ).hexdigest(),
                    "size": 1000,
                }
                entry = {
                    "id": asset_id,
                    "asset_version": version,
                    "archive": archive,
                    "sha256": info["sha256"],
                    "size": info["size"],
                    "source_url": source_url,
                    "source_revision": "voicepacks-v1",
                    "build_recipe": recipe,
                }
                if engine == "piper":
                    entry["url"] = (
                        "https://github.com/Ravino/voicego-engine-piper/"
                        f"releases/download/voicepacks-v1/{archive}"
                    )
                entries.append(entry)
                continue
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
        manifest_doc = {
            "schema_version": 1,
            "engine": engine,
            "recipe": recipe,
            "assets": entries,
        }
        if engine == "piper":
            manifest_doc["source_url"] = (
                "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1"
            )
            manifest_doc["source_revision"] = "voicepacks-v1"
        elif engine == "piper-streaming":
            manifest_doc["source_url"] = (
                "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1"
            )
            manifest_doc["source_revision"] = "voicepacks-v1"
        (engine_dir / manifest_name).write_text(
            json.dumps(
                manifest_doc,
                indent=2,
                sort_keys=True,
            )
            + "\n",
            encoding="utf-8",
        )


def test_slim_smoke_stage_real_assets(workflow: dict, tmp_root: Path) -> None:
    assemble = workflow["jobs"]["assemble-catalog"]
    smoke = workflow["jobs"]["smoke"]
    sign = workflow["jobs"]["sign-publish"]
    uploads = {
        step.get("with", {}).get("name")
        for job in workflow["jobs"].values()
        for step in job.get("steps", []) or []
        if str(step.get("uses", "")).startswith("actions/upload-artifact")
    }
    for required in (
        "publish-plan",
        "catalog-contract",
        "smoke-assets",
        "smoke-catalog-amd64",
        "smoke-catalog-arm64",
        "catalog-tools-${{ matrix.arch }}",
        "plugin-catalog-previous",
    ):
        if required not in uploads:
            raise AssertionError(f"missing required catalog artifact {required!r}")
    for removed in (
        "plugin-catalog-build",
        "plugin-smoke-stage",
        "plugin-smoke-tools",
        "plugin-catalog-signed",
        "catalog-tools",
    ):
        if removed in uploads:
            raise AssertionError(f"legacy heavy artifact still uploaded: {removed!r}")
    assemble_runs = "\n".join(
        step.get("run", "") for step in assemble.get("steps", []) if step.get("run")
    )
    for needle in (
        "plugin_catalog_base_release.py smoke-download-names",
        "plugin_catalog_assemble.py build-catalog",
        "--mode assemble",
        "plugin_catalog_verify.py verify-catalog",
        "rewrite_smoke_catalog.py",
        "--catalog-url-base",
        "--base-key-id",
        "plugin_catalog_smoke_stage.py prepare",
        "plugin_catalog_smoke_stage.py split-arch",
        "smoke-manifest.json",
    ):
        if needle not in assemble_runs:
            raise AssertionError(f"assemble-catalog missing {needle!r}")
    if "make voicego-cli" in assemble_runs or "go build" in assemble_runs:
        raise AssertionError("assemble-catalog must not build catalog tools")
    assemble_steps = [step.get("name") for step in assemble.get("steps", [])]
    if "Build catalog CLI and smoke tools" in assemble_steps:
        raise AssertionError("assemble-catalog still builds catalog tools")
    smoke_downloads = [
        (step.get("with", {}).get("name"), step.get("if"))
        for step in smoke.get("steps", []) or []
        if str(step.get("uses", "")).startswith("actions/download-artifact")
    ]
    if smoke_downloads != [
        ("catalog-contract", None),
        ("smoke-catalog-${{ matrix.arch }}", None),
        ("catalog-tools-${{ matrix.arch }}", None),
        ("smoke-assets", "matrix.role == 'positive'"),
    ]:
        raise AssertionError(f"smoke downloads changed: {smoke_downloads!r}")
    sign_downloads = [
        step.get("with", {}).get("name") or step.get("with", {}).get("pattern")
        for step in sign.get("steps", []) or []
        if str(step.get("uses", "")).startswith("actions/download-artifact")
    ]
    if sign_downloads != [
        "catalog-contract",
        "catalog-tools-amd64",
        "native-*",
        "data-*",
    ]:
        raise AssertionError(f"sign downloads changed: {sign_downloads!r}")
    # Split artifacts: contract/tools do not carry engine archives, smoke assets
    # do not carry CLI binaries, and sign never downloads the full build stage.
    for step in sign.get("steps", []) or []:
        if str(step.get("uses", "")).startswith("actions/download-artifact"):
            name = step.get("with", {}).get("name")
            if name in ("plugin-catalog-build", "catalog-repro-unsigned"):
                raise AssertionError(f"sign-publish still downloads heavy {name!r}")
    triggers = workflow.get(True) or workflow.get("on") or {}
    dispatch = triggers.get("workflow_dispatch", {})
    for key in ("targets", "arches", "mode"):
        if key not in dispatch.get("inputs", {}):
            raise AssertionError(f"workflow_dispatch missing input {key!r}")
    if "push" not in triggers:
        raise AssertionError("workflow missing push trigger for pin/metadata changes")
    print(
        "targeted artifacts: small catalog-contract + tools + smoke-assets, "
        "rollback trio artifact, plan-driven matrices, no heavy stage handoff"
    )


def test_data_asset_sidecar_verification(workflow: dict, tmp_root: Path) -> None:
    script = SCRIPTS_DIR / "verify_data_assets.py"
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")

    def run(workspace: Path) -> subprocess.CompletedProcess:
        return subprocess.run(
            [sys.executable, "-B", str(script)],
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

    workspace = make_built_workspace("valid")
    proc = run(workspace)
    expect_failure(proc, "built data assets with sidecars", "lock does not declare built")

    workspace = make_built_workspace("missing-sidecar")
    sidecar_dir = workspace / "build" / "data-assets" / "rhvoice"
    next(iter(sorted(sidecar_dir.glob("*.tar.gz.sha256")))).unlink()
    proc = run(workspace)
    expect_failure(proc, "missing sidecar", "rhvoice data sidecar")

    workspace = make_built_workspace("bad-sidecar")
    sidecar_dir = workspace / "build" / "data-assets" / "rhvoice"
    sidecar = next(iter(sorted(sidecar_dir.glob("*.tar.gz.sha256"))))
    archive = sidecar.with_name(sidecar.name[:-7])
    sidecar.write_text(f"{'0' * 64}  {archive.name}\n", encoding="ascii")
    proc = run(workspace)
    expect_failure(proc, "mismatched sidecar", "does not match archive")

    workspace = make_built_workspace("unexpected-file")
    espeak_dir = workspace / "build" / "data-assets" / "espeak"
    write_bytes(espeak_dir / "unexpected-extra.txt", b"stray\n")
    proc = run(workspace)
    expect_failure(proc, "unexpected espeak file", "data dir contents")

    # Selected-engine mode ignores unselected lock output declarations.
    workspace = make_built_workspace("selected-engine")
    proc = subprocess.run(
        [sys.executable, "-B", str(script), "--engines", "espeak"],
        cwd=workspace,
        env=env,
        text=True,
        capture_output=True,
        check=False,
    )
    expect_failure(proc, "selected engine lock check", "espeak-data")
    if "lock does not declare built" not in proc.stderr:
        raise AssertionError(f"selected-engine verification did not reach lock check: {proc.stderr}")

    # Reproduce comparison helper verifies byte-identical artifacts and fails closed.
    plan = tmp_root / "reproduce" / "plan.json"
    plan.parent.mkdir(parents=True)
    plan.write_text(
        json.dumps(
            {
                "build_matrix": [
                    {"engine": "rhvoice", "arch": "amd64", "runner": "ubuntu-24.04"}
                ],
                "data_matrix": [{"target": "core", "engines": "espeak", "runner": "ubuntu-24.04"}],
            }
        )
        + "\n",
        encoding="utf-8",
    )
    original_native = tmp_root / "reproduce" / "orig-native"
    repro_native = tmp_root / "reproduce" / "repro-native"
    original_data = tmp_root / "reproduce" / "orig-data"
    repro_data = tmp_root / "reproduce" / "repro-data"
    for folder in (original_native, repro_native, original_data, repro_data):
        folder.mkdir()
    write_bytes(original_native / "native-rhvoice-amd64.tar", b"native\n")
    write_bytes(repro_native / "native-rhvoice-amd64.tar", b"native\n")
    write_bytes(original_data / "data-core.tar", b"data\n")
    write_bytes(repro_data / "data-core.tar", b"data\n")
    cmd = [
        sys.executable,
        "-B",
        str(SCRIPTS_DIR / "plugin_catalog_reproduce.py"),
        "compare-artifacts",
        "--plan",
        str(plan),
        "--original-native",
        str(original_native),
        "--repro-native",
        str(repro_native),
        "--original-data",
        str(original_data),
        "--repro-data",
        str(repro_data),
    ]
    proc = subprocess.run(cmd, env=env, text=True, capture_output=True, check=False)
    expect_success(proc, "artifact reproduction comparison", '"artifacts": 2')
    (repro_data / "data-core.tar").write_bytes(b"drift\n")
    proc = subprocess.run(cmd, env=env, text=True, capture_output=True, check=False)
    expect_failure(proc, "artifact reproduction drift", "reproduced data artifact differs")

    # verify_stage accepts the external piper-streaming data manifest (no local
    # archives) and rejects provenance drift.
    if str(REPO_ROOT / "contrib" / "build" / "smoke") not in sys.path:
        sys.path.insert(0, str(REPO_ROOT / "contrib" / "build" / "smoke"))
    import verify_stage

    stage = tmp_root / "data-assets" / "verify-stage"
    write_data_asset_fixture_tree(stage / "data-assets")
    verify_stage.verify_data_assets(stage)
    streaming_manifest = (
        stage / "data-assets" / "piper-streaming" / "piper-streaming-data-manifest.json"
    )
    doc = json.loads(streaming_manifest.read_text(encoding="utf-8"))
    doc["assets"][0]["build_recipe"] = "wrong-streaming-recipe-v1"
    streaming_manifest.write_text(
        json.dumps(doc, indent=2, sort_keys=True) + "\n", encoding="utf-8"
    )
    try:
        verify_stage.verify_data_assets(stage)
    except SystemExit:
        pass
    else:
        raise AssertionError("verify_stage accepted drifted streaming provenance")
    print(
        "data asset sidecars: verified presence, digest match, strict dir listing, "
        "selected-engine filtering, reproduction comparison and verify_stage acceptance"
    )


def test_fix_first_workflow_wiring(workflow: dict) -> None:
    import plugin_catalog_base_release as base_release

    outputs = workflow["jobs"]["plan"].get("outputs", {})
    for key in ("base_index_sha256", "base_trio_sha256"):
        if key not in outputs:
            raise AssertionError(f"plan output {key} missing")
    smoke_step = find_step(workflow, "smoke", "Run isolated smoke container")
    smoke_run = smoke_step.get("run", "")
    for needle in (
        "smoke_select.sh:/smoke/scripts/smoke_select.sh:ro",
        "smoke_install_2_8.sh",
    ):
        if needle not in smoke_run:
            raise AssertionError(f"smoke container wiring missing {needle!r}")
    piper_ids = base_release.SMOKE_DATA_ASSETS["piper"]
    if piper_ids != ("ru_RU-irina-medium",):
        raise AssertionError(f"unexpected piper smoke asset ids: {piper_ids!r}")
    streaming_ids = base_release.SMOKE_DATA_ASSETS["piper-streaming"]
    if streaming_ids != ("piper-streaming-ru_RU-irina-medium",):
        raise AssertionError(
            f"unexpected piper-streaming smoke asset ids: {streaming_ids!r}"
        )
    fetch_run = find_step(
        workflow, "assemble-catalog", "Fetch selected external models for smoke"
    )["run"]
    if "fetch_piper_models.py" not in fetch_run:
        raise AssertionError("piper smoke fetch step missing fetch_piper_models.py")
    for model_id in piper_ids:
        needle = f"--only {model_id}-1.1.0.tar.gz"
        if needle not in fetch_run:
            raise AssertionError(f"piper smoke fetch missing {needle!r}")
    for model_id in streaming_ids:
        needle = f"--only {model_id}-1.0.0.tar.gz"
        if needle not in fetch_run:
            raise AssertionError(f"piper-streaming smoke fetch missing {needle!r}")
    if "--entry piper-streaming-voice-packs" not in fetch_run:
        raise AssertionError("piper-streaming smoke fetch missing lock entry")
    smoke_build_run = find_step(
        workflow, "assemble-catalog", "Build ephemeral signed smoke catalog"
    )["run"]
    for needle in (
        "plugin_catalog_base_release",
        "smoke_asset_limits",
        "build/publish-plan/plan.json",
        "--limit-assets",
    ):
        if needle not in smoke_build_run:
            raise AssertionError(f"smoke catalog limit wiring missing {needle!r}")
    publish_step = find_step(
        workflow, "sign-publish", "Sign and publish verified catalog with builder --publish"
    )
    publish_run = publish_step["run"]
    publish_env = publish_step.get("env", {})
    for key in ("BASE_INDEX_SHA256", "BASE_TRIO_SHA256"):
        if publish_env.get(key) != f"${{{{ needs.plan.outputs.{key.lower()} }}}}":
            raise AssertionError(f"publish step missing {key} env wiring")
    for needle in (
        "--expected-base-index-sha256",
        "--expected-base-trio-sha256",
    ):
        if needle not in publish_run:
            raise AssertionError(f"publish step missing {needle!r}")
    print(
        "fix-first workflow wiring: smoke selector mounted, piper model limit/fetch "
        "consistent, base digest expectation passed to builder publish"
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
        test_parallel_gate_and_split_artifacts(workflow)
        test_pinned_build_revisions(workflow)
        test_smoke_matrix_dynamic(workflow, tmp_root)
        test_smoke_arch_forwarding(workflow)
        test_fix_first_workflow_wiring(workflow)
        test_piper_streaming_asset_build_steps(workflow)
        test_piper_streaming_ci_tests(workflow)
        test_slim_smoke_stage_real_assets(workflow, tmp_root)
        test_data_asset_sidecar_verification(workflow, tmp_root)
        test_artifact_handoff(workflow, tmp_root)
        test_assemble_pack_split_step(workflow, tmp_root)
        test_inventory_and_helper_fail_closed(tmp_root)
        test_first_schema2_publish(workflow, tmp_root)
        test_reused_external_base_data_preflight(workflow, tmp_root)
        test_negative_cases(workflow, tmp_root)
    finally:
        shutil.rmtree(tmp_root, ignore_errors=True)
    print("plugin catalog publish workflow simulation passed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
