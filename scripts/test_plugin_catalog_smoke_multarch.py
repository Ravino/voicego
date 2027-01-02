#!/usr/bin/env python3
"""Tests for multi-architecture smoke/catalog helper tooling."""
from __future__ import annotations

import contextlib
import copy
import hashlib
import io
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

REPO_ROOT = Path(__file__).resolve().parent.parent
SMOKE_DIR = REPO_ROOT / "contrib" / "build" / "smoke"
SCRIPT_DIR = REPO_ROOT / "scripts"
if str(SMOKE_DIR) not in sys.path:
    sys.path.insert(0, str(SMOKE_DIR))
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import plugin_catalog_metadata as metadata  # noqa: E402

import compare_native_builds as compare  # noqa: E402
import prepare_catalog_inputs as prepare  # noqa: E402
import rewrite_smoke_catalog as rewrite  # noqa: E402
import verify_stage  # noqa: E402
import write_selection_env as selection  # noqa: E402


def test_tmp_root() -> Path:
    return vg_tmp.tmp_root()


def test_tmp_dir() -> tempfile.TemporaryDirectory:
    return tempfile.TemporaryDirectory(dir=test_tmp_root())


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def write_file(path: Path, data: bytes, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    path.chmod(mode)


def make_engine_bundle(art: Path, engine: str, arch: str, version: str) -> None:
    bundle = art / f"{engine}-bundle"
    binary = f"voicego-engine-{engine}".encode()
    write_file(bundle / binary.decode(), binary, 0o755)
    files = {binary.decode(): {"mode": "0755", "sha256": sha256_bytes(binary), "size": len(binary)}}
    if engine == "espeak":
        manifest = {
            "schema_version": 1,
            "engine": engine,
            "plugin_version": version,
            "files": files,
        }
        write_file(
            bundle / "manifest.json",
            (json.dumps(manifest, sort_keys=True) + "\n").encode(),
        )
    else:
        payload = {
            "schema_version": 2,
            "engine": engine,
            "plugin_version": version,
            "files": files,
        }
        write_file(
            bundle / "plugin.json",
            (json.dumps(payload, sort_keys=True) + "\n").encode(),
        )
    sidecar = {
        "os": "linux",
        "arch": arch,
        "libc": {"type": "glibc", "min_version": "2.31"},
    }
    write_file(
        art / f"{engine}.host-requirements.json",
        (json.dumps(sidecar, sort_keys=True) + "\n").encode(),
    )


class SmokeArchHelpersTest(unittest.TestCase):
    def test_verify_stage_arch_parsing(self) -> None:
        self.assertEqual(verify_stage.parse_arches(None), ["amd64"])
        self.assertEqual(
            verify_stage.parse_arches(["amd64,arm64", "arm64", "aarch64"]),
            ["amd64", "arm64"],
        )
        with self.assertRaises(SystemExit):
            verify_stage.parse_arches(["riscv64"])

    def test_prepare_catalog_inputs_uses_arch_artifact(self) -> None:
        with test_tmp_dir() as tmp:
            root = Path(tmp)
            native = root / "native"
            art = native / "native-newfon-arm64"
            make_engine_bundle(art, "newfon", "arm64", "0.5.0")
            out = root / "out"
            sys.argv = [
                "prepare_catalog_inputs.py",
                "--native-root",
                str(native),
                "--engines",
                "newfon",
                "--arch",
                "arm64",
                "--out",
                str(out),
            ]
            self.assertEqual(prepare.main(), 0)
            manifest = json.loads((out / "newfon" / "manifest.json").read_text())
            self.assertEqual(manifest["engine"], "newfon")
            self.assertEqual(manifest["plugin_version"], "0.5.0")
            sidecar = json.loads(
                (out / "host-requirements" / "newfon.host-requirements.json").read_text()
            )
            self.assertEqual(sidecar["arch"], "arm64")

    def test_compare_native_builds_arch_filter(self) -> None:
        with test_tmp_dir() as tmp:
            root = Path(tmp)
            archive = b"archive-bytes"
            digest = sha256_bytes(archive)
            for name in ("first", "second"):
                build = root / name
                bundle = build / "newfon-bundle"
                write_file(bundle / "plugin.json", b"{}\n")
                for side in (
                    "newfon.host-requirements.json",
                    "newfon.elf-report.json",
                    "newfon.smoke.txt",
                ):
                    payload = (
                        json.dumps({"arch": "arm64"}).encode() if side.endswith(".json") else b"ok\n"
                    )
                    write_file(build / side, payload)
                arc = build / "newfon-0.5.0-linux-arm64.tar.gz"
                write_file(arc, archive)
                write_file(arc.with_name(arc.name + ".sha256"), f"{digest}  {arc.name}\n".encode())
            base = [
                "compare_native_builds.py",
                "--engine",
                "newfon",
                "--arch",
                "arm64",
                "--first",
                str(root / "first"),
                "--second",
                str(root / "second"),
            ]
            sys.argv = base
            self.assertEqual(compare.main(), 0)
            sys.argv = base[:4] + ["amd64"] + base[5:]
            with self.assertRaises(SystemExit) as ctx:
                compare.main()
            self.assertNotEqual(ctx.exception.code, 0)

    def test_rewrite_regex_and_model_urls(self) -> None:
        for name in (
            "newfon-0.5.0-linux-arm64.tar.gz",
            "espeak-ng-1.0.0-linux-amd64.tar.gz.sha256",
            "rhvoice-1.0.2-linux-arm64.tar.gz",
        ):
            self.assertIsNotNone(rewrite.ENGINE_ASSET_RE.fullmatch(name), name)
        streaming = rewrite.ENGINE_ASSET_RE.fullmatch(
            "piper-streaming-1.0.0-linux-amd64.tar.gz"
        )
        self.assertIsNotNone(streaming)
        self.assertEqual(streaming.group(1), "piper-streaming")
        classic = rewrite.ENGINE_ASSET_RE.fullmatch("piper-1.1.0-linux-arm64.tar.gz")
        self.assertIsNotNone(classic)
        granit = rewrite.ENGINE_ASSET_RE.fullmatch("granit-1.0.0-linux-amd64.tar.gz")
        self.assertIsNotNone(granit)
        self.assertIn("granit", rewrite.ENGINES)
        self.assertIn("granit", verify_stage.ENGINES)
        self.assertIn("granit", verify_stage.NATIVE_ENGINES)
        for engine in ("lumen", "vesper", "zarya", "kadet", "largo", "tremola"):
            self.assertIsNotNone(
                rewrite.ENGINE_ASSET_RE.fullmatch(f"{engine}-1.0.0-linux-amd64.tar.gz")
            )
            self.assertIn(engine, rewrite.ENGINES)
            self.assertIn(engine, verify_stage.ENGINES)
            self.assertIn(engine, verify_stage.NATIVE_ENGINES)
        self.assertEqual(classic.group(1), "piper")
        self.assertIsNone(rewrite.ENGINE_ASSET_RE.fullmatch("newfon-0.5.0-linux-x86_64.tar.gz"))
        doc = {"url": rewrite.DEFAULT_MODELS_PREFIX + "vits-piper-ru.tar.bz2"}
        changed = rewrite.rewrite_urls(
            doc,
            models_prefix=rewrite.DEFAULT_MODELS_PREFIX,
            url_base="http://127.0.0.1:8000/assets",
        )
        self.assertEqual(changed, 1)
        self.assertEqual(doc["url"], "http://127.0.0.1:8000/assets/vits-piper-ru.tar.bz2")
        with test_tmp_dir() as tmp:
            root = Path(tmp)
            sys.argv = [
                "rewrite_smoke_catalog.py",
                "--signed-dir",
                str(root),
                "--stage",
                str(root),
                "--out",
                str(root / "out"),
                "--key",
                str(root / "key"),
                "--key-id",
                "test",
                "--url-base",
                "http://127.0.0.1:8000",
                "--arches",
                "amd64,riscv64",
            ]
            with self.assertRaises(SystemExit) as ctx:
                rewrite.main()
            self.assertNotEqual(ctx.exception.code, 0)

    def test_verify_stage_layout_selection(self) -> None:
        with test_tmp_dir() as tmp:
            stage = Path(tmp)
            legacy = stage / "bundles"
            legacy.mkdir()
            self.assertEqual(
                verify_stage.section_path(stage, "bundles", "amd64", ["amd64"]),
                legacy,
            )
            per_arch = stage / "bundles" / "arm64"
            per_arch.mkdir(parents=True)
            self.assertEqual(
                verify_stage.section_path(stage, "bundles", "arm64", ["amd64", "arm64"]),
                per_arch,
            )
            self.assertEqual(
                verify_stage.section_path(stage, "bundles", "amd64", ["amd64", "arm64"]),
                stage / "bundles" / "amd64",
            )

    def test_selection_env_includes_espeak_ng(self) -> None:
        with test_tmp_dir() as tmp:
            root = Path(tmp)
            specs = []
            for engine in ("espeak-ng", "newfon"):
                data_root = root / f"{engine}-root"
                data_root.mkdir()
                meta = root / f"{engine}.json"
                meta.write_text(
                    json.dumps(
                        {
                            "schema_version": 1,
                            "engine": engine,
                            "kind": "data",
                            "input_root": str(data_root),
                            "source_url": "https://example.invalid/src",
                            "source_revision": "1.0",
                        }
                    )
                )
                specs.extend(["--metadata", f"{engine}={meta}"])
            out = root / "selection.env"
            sys.argv = ["write_selection_env.py", *specs, "--out", str(out)]
            selection.main()
            text = out.read_text()
            for prefix in ("ESPEAK_NG", "NEWFON"):
                self.assertIn(f"{prefix}_DATA_INPUT=", text)
            self.assertNotIn("RHVOICE_", text)
            self.assertEqual(
                set(selection.PREFIXES),
                {"espeak-ng", "newfon"},
            )

    def test_smoke_plugin_bundle_forwards_arch_to_elfcheck(self) -> None:
        script = REPO_ROOT / "scripts" / "smoke_plugin_bundle.sh"
        with test_tmp_dir() as tmp:
            root = Path(tmp)
            bundle = root / "bundle"
            bundle.mkdir()
            (bundle / "plugin.json").write_text("{}\n")
            engine = bundle / "voicego-engine-newfon"
            engine.write_bytes(b"#!/bin/sh\nexit 0\n")
            engine.chmod(0o755)
            args_file = root / "elfcheck-args.txt"
            elfcheck = root / "fake-elfcheck"
            elfcheck.write_text(
                "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$ELFCHECK_ARGS\"\n"
            )
            elfcheck.chmod(0o755)
            env = {**os.environ, "ELFCHECK_ARGS": str(args_file)}
            for extra, want in (([], "amd64"), (["--arch", "arm64"], "arm64")):
                result = subprocess.run(
                    [
                        "bash",
                        str(script),
                        "--engine",
                        "newfon",
                        "--elfcheck",
                        str(elfcheck),
                        "--dir",
                        str(bundle),
                        "--skip-ldd",
                        *extra,
                    ],
                    capture_output=True,
                    text=True,
                    env=env,
                )
                self.assertEqual(result.returncode, 0, result.stderr)
                args = args_file.read_text().splitlines()
                self.assertIn("-arch", args)
                self.assertEqual(args[args.index("-arch") + 1], want)
            bad = subprocess.run(
                [
                    "bash",
                    str(script),
                    "--engine",
                    "newfon",
                    "--elfcheck",
                    str(elfcheck),
                    "--dir",
                    str(bundle),
                    "--skip-ldd",
                    "--arch",
                    "riscv64",
                ],
                capture_output=True,
                text=True,
                env=env,
            )
            self.assertNotEqual(bad.returncode, 0)

    def test_smoke_install_forwards_arch_to_bundle_script(self) -> None:
        text = (REPO_ROOT / "scripts" / "smoke_install_2_8.sh").read_text()
        lines = text.splitlines()
        invocations = []
        i = 0
        while i < len(lines):
            line = lines[i]
            if (
                "smoke_plugin_bundle.sh" in line
                and not line.lstrip().startswith("[ -x")
            ):
                cmd = line
                while cmd.rstrip().endswith("\\"):
                    i += 1
                    cmd += " " + lines[i]
                invocations.append(cmd)
            i += 1
        self.assertGreaterEqual(len(invocations), 3)
        for cmd in invocations:
            self.assertIn('--arch "$arch"', cmd)
        self.assertRegex(text, r'--arch\)\s+arch=.*?\n')

    def test_builder_lock_and_container_arch_validation(self) -> None:
        lock = json.loads(
            (REPO_ROOT / "contrib" / "build" / "builder-images.lock").read_text()
        )
        self.assertEqual(lock["schema"], 2)
        self.assertEqual(set(lock["builders"]), {"amd64", "arm64"})
        for arch in ("amd64", "arm64"):
            builder = lock["builders"][arch]
            self.assertEqual(builder["arch"], arch)
            self.assertEqual(builder["platform"], f"linux/{arch}")
            self.assertEqual(builder["go"]["arch"], arch)
            self.assertEqual(command_name(builder["tag"]), "voicego-builder-debian11:2.8.0-" + arch)
        dockerfile = (REPO_ROOT / "contrib" / "build" / "Dockerfile.builder-debian11").read_text()
        for token in ("ARG BASE_IMAGE", "ARG BASE_DIGEST", "ARG GO_ARCH", "autoconf", "automake", "libtool"):
            self.assertIn(token, dockerfile)
        script = REPO_ROOT / "scripts" / "build_native_bundles_container.sh"
        result = subprocess.run(
            [
                "bash",
                str(script),
                "--engine",
                "newfon",
                "--arch",
                "riscv64",
                "--distro",
                "debian11",
                "--inputs",
                "/tmp",
                "--out",
                str(test_tmp_root() / "out"),
                "--go-version",
                "1.26.12",
            ],
            capture_output=True,
            text=True,
            env={**os.environ, "VOICEGO_TEST_TMP_ROOT": str(test_tmp_root())},
        )
        self.assertEqual(result.returncode, 2)
        self.assertIn("unsupported --arch: riscv64", result.stderr)
        syntax = subprocess.run(["bash", "-n", str(script)], capture_output=True, text=True)
        self.assertEqual(syntax.returncode, 0, syntax.stderr)


class GranitSmokeFixtureTest(unittest.TestCase):
    def test_synthetic_pack_fixture_and_smoke_wiring(self) -> None:
        fixture = REPO_ROOT / "contrib" / "build" / "smoke" / "granit-synthetic-pack"
        self.assertTrue((fixture / "pack.ini").is_file())
        vgv = (fixture / "voice.vgv").read_bytes()
        self.assertGreater(len(vgv), 28)
        self.assertEqual(vgv[:4], b"VGV1")
        pack_ini = (fixture / "pack.ini").read_text(encoding="utf-8")
        self.assertIn("id = miron16ct", pack_ini)
        self.assertIn("language = ru", pack_ini)
        self.assertNotIn("miron16", pack_ini.replace("miron16ct", ""))
        script = (REPO_ROOT / "scripts" / "smoke_install_2_8.sh").read_text(encoding="utf-8")
        self.assertNotIn("--granit-pack-dir", script)
        self.assertIn("for engine in rhvoice espeak espeak-ng piper piper-streaming newfon granit lumen vesper zarya kadet largo tremola", script)
        self.assertIn('log "granit flow (three catalog voice packs)"', script)
        self.assertIn('check_asset_installed granit "granit-voice-$pack"', script)
        self.assertIn("for voice in miron16ct miron16 miron11", script)
        self.assertIn('granit_data="$e/data/voicego/engines/granit/data"', script)
        self.assertIn('log "lumen flow"', script)
        self.assertIn('log "vesper flow"', script)
        self.assertIn('lumen_data="$e/data/voicego/engines/lumen/data"', script)
        self.assertIn('vesper_data="$e/data/voicego/engines/vesper/data"', script)
        self.assertIn('log "zarya flow"', script)
        self.assertIn('check_asset_installed zarya zarya-voice-sonya "$e"', script)
        self.assertIn('zarya_data="$e/data/voicego/engines/zarya/data"', script)
        self.assertIn('log "kadet flow"', script)
        self.assertIn('check_asset_installed kadet kadet-voice-egor "$e"', script)
        self.assertIn('kadet_data="$e/data/voicego/engines/kadet/data"', script)
        self.assertIn('log "largo flow"', script)
        self.assertIn('check_asset_installed largo "largo-voice-$pack" "$e"', script)
        self.assertIn('largo_data="$e/data/voicego/engines/largo/data"', script)
        self.assertIn('for pack in lina dan; do', script)
        self.assertIn('for voice in lina dan; do', script)
        self.assertIn('log "tremola flow"', script)
        self.assertIn('check_asset_installed tremola tremola-voice-full "$e"', script)
        self.assertIn('tremola_data="$e/data/voicego/engines/tremola/data"', script)
        self.assertIn('for file in manifest.json pack.json meta.tsv voice.pcm dicts/ru_stress_dict.tsv dicts/en_front.bin; do', script)
        self.assertIn("for file in meta.tsv unitdb.dat samples.pcm; do", script)
        workflow = (REPO_ROOT / ".github" / "workflows" / "plugin-catalog-publish.yml").read_text(encoding="utf-8")
        data_workflow = (REPO_ROOT / ".github" / "workflows" / "data-assets.yml").read_text(encoding="utf-8")
        assemble = (REPO_ROOT / "scripts" / "plugin_catalog_assemble.py").read_text(encoding="utf-8")
        self.assertNotIn("granit-synthetic-pack:/smoke/granit-pack:ro", workflow)
        self.assertIn("build_granit_voice_assets.py build-catalog", data_workflow)
        self.assertIn("build_engine_voice_assets.py build-catalog", data_workflow)
        self.assertIn("build_${TARGET}_voice_assets.py\" build-catalog", data_workflow)
        for engine in ("granit", "zarya", "kadet", "largo", "tremola"):
            manifest = f"{engine}-voice-data-manifest.json"
            self.assertIn(f'"{engine}": "{manifest}"', assemble)


class SmokeScriptEagerEngineTest(unittest.TestCase):
    def setUp(self) -> None:
        self.script = (REPO_ROOT / "scripts" / "smoke_install_2_8.sh").read_text()
        self.lines = self.script.splitlines()

    def test_piper_streaming_flow_expects_ready_at_boot_and_after_probe(self) -> None:
        # piper-streaming defaults to eager loading, so it is READY at boot
        # (generation 0) and stays READY in the runtime.json snapshot.
        try:
            start = self.lines.index('log "piper-streaming flow"')
        except ValueError:
            self.fail("piper-streaming flow marker missing from smoke script")
        end = next(
            (i for i in range(start + 1, len(self.lines)) if self.lines[i] == "stop_daemon"),
            None,
        )
        self.assertIsNotNone(end, "piper-streaming flow has no stop_daemon")
        section = self.lines[start:end]
        start_daemon = section.index('start_daemon "$e"')
        probe = next(
            i
            for i, line in enumerate(section)
            if '"$bin/ssip-probe"' in line and "-engine piper-streaming" in line
        )
        pcm = next(i for i, line in enumerate(section) if line.startswith("wait_pcm "))
        ready = [
            i
            for i, line in enumerate(section)
            if line == 'wait_runtime "$e" piper-streaming 0 0'
        ]
        self.assertEqual(len(ready), 2)
        before_probe, after_probe = ready
        self.assertLess(start_daemon, before_probe)
        self.assertLess(before_probe, probe)
        self.assertLess(probe, pcm)
        self.assertLess(pcm, after_probe)
        for line in section:
            if line.startswith('wait_runtime "$e" piper-streaming'):
                self.assertFalse(
                    line.endswith("REGISTERED"),
                    f"eager piper-streaming must expect READY in runtime.json: {line}",
                )

    def test_no_flow_expects_registered_at_boot(self) -> None:
        invocations = [
            line
            for line in self.lines
            if line.startswith("wait_runtime ") and "REGISTERED" in line
        ]
        self.assertEqual(invocations, [])
        self.assertIn('state="${5:-READY}"', self.script)

    def test_runtime_check_requires_ready_by_default(self) -> None:
        source = (
            REPO_ROOT / "contrib" / "build" / "smoke" / "runtime_check" / "main.go"
        ).read_text()
        self.assertIn('flag.String("state", "READY"', source)
        self.assertIn("strings.EqualFold(e.State, *state)", source)


class VerifyStageStreamingModelTest(unittest.TestCase):
    def test_expectations_match_catalog_metadata(self) -> None:
        self.assertFalse(hasattr(verify_stage, "STREAMING_SOURCE_REVISION"))
        assets = {a["id"]: a for a in metadata.PIPER_STREAMING_MODEL_ASSETS}
        self.assertEqual(verify_stage.STREAMING_MODEL_IDS, set(assets))
        self.assertEqual(set(verify_stage.STREAMING_MODEL_EXPECTED), set(assets))
        for model_id, expected in verify_stage.STREAMING_MODEL_EXPECTED.items():
            actual = assets[model_id]
            for key, value in expected.items():
                self.assertEqual(
                    actual.get(key),
                    value,
                    f"{model_id} {key} drifted from catalog metadata",
                )
            self.assertEqual(actual["source_revision"], "voicepacks-v1")
            self.assertEqual(
                actual["source_url"],
                "https://github.com/Ravino/voicego-engine-piper-streaming/"
                "releases/tag/voicepacks-v1",
            )
        recommended = sorted(
            model_id
            for model_id, expected in verify_stage.STREAMING_MODEL_EXPECTED.items()
            if expected["recommended"]
        )
        self.assertEqual(recommended, ["piper-streaming-ru_RU-irina-medium"])

    def test_verify_streaming_model_assets_accepts_metadata(self) -> None:
        verify_stage.verify_streaming_model_assets(
            copy.deepcopy(metadata.PIPER_STREAMING_MODEL_ASSETS)
        )

    def test_verify_streaming_model_assets_rejects_drift(self) -> None:
        base = copy.deepcopy(metadata.PIPER_STREAMING_MODEL_ASSETS)
        target = "piper-streaming-de_DE-thorsten-medium"
        cases = {
            "language": ("de-DE", "de"),
            "voice": ("de_DE-thorsten-medium", "thorsten"),
            "source_url": (
                verify_stage.STREAMING_MODEL_SOURCE_URL,
                "https://github.com/Ravino/voicego",
            ),
            "source_revision": ("voicepacks-v1", "d79a511d0639f14db1be335f91120f1d7111b5df"),
            "recommended": (False, True),
            "tags": (
                "model",
                ["model", "piper", "piper-streaming", "streaming", "vits"],
            ),
            "build_recipe": (
                "piper-streaming-voice-pack-release-v1",
                "download-upstream-archive-v1",
            ),
            "requires_plugin": (">=1.0.0 <2.0.0", ">=1.1.0 <2.0.0"),
            "min_voicego": ("2.8.0", "2.8.1"),
            "asset_version": ("1.0.0", "1.1.0"),
            "kind": ("piper_streaming_model", "model"),
        }
        for field, (_, bad_value) in cases.items():
            assets = copy.deepcopy(base)
            for asset in assets:
                if asset["id"] == target:
                    asset[field] = bad_value
            with contextlib.redirect_stderr(io.StringIO()):
                with self.assertRaises(SystemExit):
                    verify_stage.verify_streaming_model_assets(assets)

    def test_verify_streaming_model_assets_rejects_bad_id_set(self) -> None:
        assets = copy.deepcopy(metadata.PIPER_STREAMING_MODEL_ASSETS)[:-1]
        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit):
                verify_stage.verify_streaming_model_assets(assets)


def command_name(tag: str) -> str:
    return tag.split("/", 1)[-1]


def _check_smoke_negative_engine_selector() -> None:
    selector = REPO_ROOT / "scripts" / "smoke_select.sh"
    if not selector.is_file():
        raise AssertionError("scripts/smoke_select.sh is missing")
    install_text = (REPO_ROOT / "scripts" / "smoke_install_2_8.sh").read_text(
        encoding="utf-8"
    )
    if "smoke_choose_negative_engine" not in install_text:
        raise AssertionError("smoke install does not use the shared negative selector")
    workflow_text = (
        REPO_ROOT / ".github" / "workflows" / "plugin-catalog-publish.yml"
    ).read_text(encoding="utf-8")
    if "smoke_select.sh:/smoke/scripts/smoke_select.sh:ro" not in workflow_text:
        raise AssertionError("smoke container does not mount smoke_select.sh")
    with test_tmp_dir() as tmp:
        root = Path(tmp)

        def touch(catalog: Path, name: str) -> None:
            write_file(catalog / name, b"archive\n")

        cat1 = root / "cat1"
        for name in (
            "rhvoice-1.0.4-linux-amd64.tar.gz",
            "espeak-1.0.4-linux-amd64.tar.gz",
            "espeak-ng-1.0.2-linux-amd64.tar.gz",
            "piper-1.1.1-linux-amd64.tar.gz",
            "piper-streaming-1.0.2-linux-amd64.tar.gz",
        ):
            touch(cat1, name)
        cat2 = root / "cat2"
        touch(cat2, "rhvoice-1.0.4-linux-amd64.tar.gz")
        touch(cat2, "rhvoice-1.0.3-linux-amd64.tar.gz")
        touch(cat2, "espeak-1.0.4-linux-amd64.tar.gz")
        cat3 = root / "cat3"
        touch(cat3, "espeak-ng-1.0.2-linux-amd64.tar.gz")
        cat4 = root / "cat4"
        touch(cat4, "piper-streaming-1.0.2-linux-amd64.tar.gz")

        def run(catalog: Path, *engines: str):
            script = (
                'set -euo pipefail; . "$1"; arch="$2"; catalog="$3"; '
                'shift 3; smoke_choose_negative_engine "$arch" "$catalog" "$@"'
            )
            return subprocess.run(
                ["bash", "-c", script, "_", str(selector), "amd64", str(catalog), *engines],
                capture_output=True,
                text=True,
                check=False,
            )

        cases = [
            (cat1, ("rhvoice", "espeak-ng"), "rhvoice"),
            (cat1, ("espeak", "espeak-ng"), "espeak"),
            (cat1, ("piper", "piper-streaming"), "piper"),
            (cat1, (), "rhvoice"),
            (cat2, ("rhvoice", "espeak"), "espeak"),
            (cat3, ("espeak", "espeak-ng"), "espeak-ng"),
            (cat4, ("piper", "piper-streaming"), "piper-streaming"),
        ]
        for catalog, engines, expected in cases:
            proc = run(catalog, *engines)
            if proc.returncode != 0 or proc.stdout.strip() != expected:
                raise AssertionError(
                    f"selector {engines} in {catalog.name}: rc={proc.returncode} "
                    f"out={proc.stdout!r} err={proc.stderr!r}, expected {expected}"
                )
        missing = run(cat1, "vesper")
        if missing.returncode == 0:
            raise AssertionError("selector accepted an engine with no staged archive")
    print("smoke selector: negative engine follows the selected staged catalog")


class SmokeSelectorTest(unittest.TestCase):
    def test_smoke_negative_engine_selector(self) -> None:
        _check_smoke_negative_engine_selector()


if __name__ == "__main__":
    unittest.main()
