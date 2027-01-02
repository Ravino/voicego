#!/usr/bin/env python3
"""Tests for the schema-2 plugin catalog, manifests and host requirements."""
from __future__ import annotations

import copy
import sys
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_plugin_catalog as builder  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402


def _files(engine: str) -> dict[str, dict[str, object]]:
    names = {
        f"voicego-engine-{engine}": ("0755", 1),
        f"{engine}.example.toml": ("0644", 1),
        "LICENSE.txt": ("0644", 1),
        "lib/libsherpa-onnx-c-api.so": ("0644", 1),
        "lib/libsherpa-onnx-cxx-api.so": ("0644", 1),
        "lib/libonnxruntime.so": ("0644", 1),
        "librulexdb-newfon.so.2": ("0644", 1),
        "rulex.db": ("0644", 1),
        "locale/ru_RU.KOI8-R/LC_CTYPE": ("0644", 1),
    }
    if engine == "rhvoice":
        names["lib/libRHVoice.so.5"] = ("0644", 1)
    if engine == "espeak":
        names["lib/libespeak.so.1"] = ("0644", 1)
    if engine == "newfon":
        names["LICENSE-ENGINE.txt"] = ("0644", 1)
        names["licenses/rulex.txt"] = ("0644", 1)
    if engine in ("espeak-ng", "piper-streaming"):
        names["lib/libespeak-ng.so.1"] = ("0644", 1)
    return {
        name: {"sha256": "0" * 64, "size": size, "mode": mode}
        for name, (mode, size) in names.items()
    }


def _granit_files() -> dict[str, dict[str, object]]:
    names = {
        "voicego-engine-granit": ("0755", 1),
        "granit.example.toml": ("0644", 1),
        "LICENSE.txt": ("0644", 1),
        "LICENSE-ENGINE.txt": ("0644", 1),
        "LICENSE-MIT.txt": ("0644", 1),
        "LICENSE-APACHE.txt": ("0644", 1),
        "dicts/ru.tsv": ("0644", 1),
    }
    return {
        name: {"sha256": "0" * 64, "size": size, "mode": mode}
        for name, (mode, size) in names.items()
    }


def _legacy_espeak_schema1_manifest() -> dict[str, object]:
    """Legacy schema-1 manifest fixture; central espeak metadata is schema 2."""
    files = _files("espeak")
    files.pop("lib/libsherpa-onnx-c-api.so")
    files.pop("lib/libsherpa-onnx-cxx-api.so")
    files.pop("lib/libonnxruntime.so")
    files.pop("librulexdb-newfon.so.2")
    files.pop("rulex.db")
    files.pop("locale/ru_RU.KOI8-R/LC_CTYPE")
    files.pop("lib/libespeak.so.1")
    return {
        "schema_version": 1,
        "engine": "espeak",
        "plugin_version": "1.0.0",
        "display_name": "eSpeak (classic)",
        "description": "Classic eSpeak compatibility engine.",
        "publisher": common.PUBLISHER,
        "source": {"url": common.SOURCE_URL, "revision": "testrev"},
        "tags": ["espeak", "classic", "espeak_real"],
        "engine_defaults": {"load": "eager", "config_template": "espeak.example.toml"},
        "compatibility": {
            "engine_protocol": {
                "major": common.PROTOCOL_MAJOR,
                "min_minor": common.PROTOCOL_MIN_MINOR,
            },
            "min_voicego": common.MIN_VOICEGO,
        },
        "runtime": {"requirements": []},
        "voices": {"mode": "dynamic"},
        "config_schema": {
            "schema": 1,
            "additional_keys": False,
            "fields": [{"key": "default_voice", "type": "string"}],
        },
        "files": files,
    }


def _data_specs(engine: str, seed: int = 0) -> dict[str, dict[str, object]]:
    specs: dict[str, dict[str, object]] = {}
    for idx, asset in enumerate(metadata.asset_templates(engine)):
        specs[asset["id"]] = {
            "id": asset["id"],
            "asset_version": asset["asset_version"],
            "archive_name": metadata.data_archive_name(asset["id"], asset["asset_version"]),
            "sha256": f"{seed + idx + 1:064x}",
            "size": 1000 + idx,
        }
    return specs


def _piper_assets() -> list[dict[str, object]]:
    return metadata.plugin_assets("piper", artifact_specs=_data_specs("piper"))


def _host_requirements() -> dict[str, object]:
    return {
        "os": "linux",
        "arch": "amd64",
        "libc": {"type": "glibc", "min_version": "2.31"},
        "glibcxx_max": "3.4.30",
        "kernel_min": "5.10",
        "bundled_libs": ["libstdc++.so.6"],
    }


def _result(
    engine: str,
    manifest: dict[str, object],
    tags: list[str],
    *,
    data_artifacts: dict[str, dict[str, object]] | None = None,
) -> dict[str, object]:
    version = str(manifest["plugin_version"])
    result: dict[str, object] = {
        "engine": engine,
        "version": version,
        "manifest": manifest,
        "archive_name": f"{engine}-{version}-linux-amd64.tar.gz",
        "staged_path": Path("/nonexistent"),
        "sha256": "a" * 64,
        "size": 123,
        "catalog_tags": tags,
        "host_requirements": _host_requirements(),
    }
    if data_artifacts is not None:
        result["data_artifacts"] = data_artifacts
    return result


def _contains_key(value: object, needles: set[str]) -> bool:
    if isinstance(value, dict):
        return any(key in needles or _contains_key(item, needles) for key, item in value.items())
    if isinstance(value, list):
        return any(_contains_key(item, needles) for item in value)
    return False


class HostRequirementsTest(unittest.TestCase):
    def test_data_requirements(self) -> None:
        common.validate_host_requirements({"os": "any", "arch": "any"}, "data")
        for bad in [
            {"os": "any"},
            {"os": "any", "arch": "any", "libc": {"type": "glibc", "min_version": "2.31"}},
            {"os": "linux", "arch": "any"},
            {"os": "any", "arch": "amd64"},
            {"os": "windows", "arch": "any"},
            {"os": "any", "arch": "riscv64"},
            {"os": "any", "arch": "any", "unknown": True},
        ]:
            with self.subTest(bad=bad), self.assertRaises(common.CatalogError):
                common.validate_host_requirements(bad, "data")

    def test_native_requirements(self) -> None:
        valid = {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": "3.4.30",
            "kernel_min": "5.10",
            "bundled_libs": ["libonnxruntime.so.1", "libstdc++.so.6"],
        }
        common.validate_host_requirements(valid, "native")
        minimal = {
            "os": "linux",
            "arch": "arm64",
            "libc": None,
            "glibcxx_max": None,
            "bundled_libs": [],
        }
        common.validate_host_requirements(minimal, "native")
        common.validate_host_requirements(
            {**valid, "libc": {"type": "musl", "min_version": "1.2"}, "glibcxx_max": None}, "native"
        )

        broken = [
            {**valid, "glibcxx_max": None, "bundled_libs": ["libc.so.6"]},
            {**valid, "bundled_libs": ["lib/foo.so"]},
            {**valid, "bundled_libs": ["libfoo..so"]},
            {**valid, "libc": {"type": "musl", "min_version": "1.2"}, "glibcxx_max": "3.4.30"},
            {**valid, "bundled_libs": ["libfoo.so", "libfoo.so"]},
            {**valid, "libc": {"type": "uclibc", "min_version": "1.0"}},
            {**valid, "libc": {"type": "glibc", "min_version": "2"}},
            {**valid, "libc": {"type": "glibc", "min_version": "2.31", "extra": 1}},
            {**valid, "glibcxx_max": "3.4.30.1"},
            {**valid, "kernel_min": ">=5"},
            {k: v for k, v in valid.items() if k != "glibcxx_max"},
            {k: v for k, v in valid.items() if k != "bundled_libs"},
            {**valid, "arch": "riscv64"},
            {**valid, "extra": True},
        ]
        for bad in broken:
            with self.subTest(bad=bad), self.assertRaises(common.CatalogError):
                common.validate_host_requirements(bad, "native")


class DescriptorTest(unittest.TestCase):
    def _descriptor(self) -> dict[str, object]:
        return copy.deepcopy(_piper_assets()[0])

    def test_curated_piper_descriptors(self) -> None:
        descriptors = _piper_assets()
        self.assertEqual(
            [d["id"] for d in descriptors],
            [
                "ru_RU-irina-medium",
                "en_US-amy-low",
                "en_US-lessac-medium",
                "ru_RU-dmitri-medium",
                "de_DE-thorsten-medium",
            ],
        )
        self.assertEqual([d["recommended"] for d in descriptors], [True, False, False, False, False])
        self.assertEqual([d["license_class"] for d in descriptors], ["unknown"] * 5)
        specs = _data_specs("piper")
        for descriptor in descriptors:
            common.validate_asset_descriptor(descriptor, str(descriptor["id"]))
            spec = specs[descriptor["id"]]
            artifact = descriptor["artifacts"][0]
            self.assertEqual(artifact["host_requirements"], {"os": "any", "arch": "any"})
            self.assertEqual(artifact["format"], "tar.gz")
            self.assertEqual(descriptor["requires_plugin"], ">=1.1.0 <2.0.0")
            self.assertEqual(descriptor["asset_version"], "1.1.0")
            self.assertEqual(descriptor["source_url"], metadata.PIPER_MODEL_SOURCE_URL)
            self.assertEqual(descriptor["source_revision"], "voicepacks-v1")
            self.assertEqual(descriptor["build_recipe"], "piper-model-release-v1")
            self.assertEqual(artifact["variant"], "data")
            self.assertEqual(artifact["os"], "any")
            self.assertEqual(artifact["arch"], "any")
            self.assertEqual(artifact["sha256"], spec["sha256"])
            self.assertEqual(artifact["size"], spec["size"])
            self.assertEqual(
                artifact["url"],
                "https://github.com/Ravino/voicego-engine-piper/releases/download/"
                f"voicepacks-v1/{descriptor['id']}-1.1.0.tar.gz",
            )

    def test_rejects_runtime_and_unknown_fields(self) -> None:
        for field, value in [
            ("runtime_config", {}),
            ("config_schema", {}),
            ("binding", {}),
            ("install_options", {}),
            ("seeds", []),
            ("options", {}),
            ("secret", "x"),
            ("unknown", "x"),
        ]:
            descriptor = self._descriptor()
            descriptor[field] = value
            with self.subTest(field=field), self.assertRaises(common.CatalogError):
                common.validate_asset_descriptor(descriptor, "desc")
        descriptor = self._descriptor()
        descriptor.pop("license_class")
        with self.assertRaises(common.CatalogError):
            common.validate_asset_descriptor(descriptor, "desc")
        for bad_class in ["unknownish", "proprietary"]:
            descriptor = self._descriptor()
            descriptor["license_class"] = bad_class
            with self.subTest(license_class=bad_class), self.assertRaises(common.CatalogError):
                common.validate_asset_descriptor(descriptor, "desc")

    def test_artifact_requirements(self) -> None:
        descriptor = self._descriptor()
        descriptor["artifacts"][0].pop("host_requirements")
        with self.assertRaises(common.CatalogError):
            common.validate_asset_descriptor(descriptor, "desc")
        descriptor = self._descriptor()
        descriptor["artifacts"][0]["host_requirements"]["libc"] = {"type": "glibc", "min_version": "2.31"}
        with self.assertRaises(common.CatalogError):
            common.validate_asset_descriptor(descriptor, "desc")
        descriptor = self._descriptor()
        descriptor["artifacts"][0]["unknown"] = 1
        with self.assertRaises(common.CatalogError):
            common.validate_asset_descriptor(descriptor, "desc")
        descriptor = self._descriptor()
        descriptor["artifacts"][0]["layout"] = {"validator": "generic_tree"}
        common.validate_asset_descriptor(descriptor, "desc")


class ManifestTest(unittest.TestCase):
    def test_schema1_assetless_manifests(self) -> None:
        piper_descriptors = _piper_assets()
        # Frozen schema-1 manifest shape remains accepted for legacy plugins.
        espeak = _legacy_espeak_schema1_manifest()
        common.validate_manifest(espeak)
        common.validate_plugin_assets_against_manifest([], espeak, "espeak")
        common.validate_plugin_assets_against_manifest(piper_descriptors, espeak, "espeak")
        self.assertEqual(
            common.select_applicable_asset_descriptors(piper_descriptors, espeak),
            [],
        )
        malformed = copy.deepcopy(piper_descriptors[0])
        malformed.pop("license")
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest([malformed], espeak, "espeak")
        self.assertEqual(metadata.MANIFEST_SCHEMA_VERSIONS["newfon"], 2)

    def test_newfon_schema2_manifest_and_asset(self) -> None:
        manifest = metadata.manifest_metadata("newfon", "0.6.0", "testrev", _files("newfon"))
        self.assertEqual(manifest["schema_version"], 2)
        self.assertNotIn("config_schema", manifest)
        fields = {f["key"]: f for f in manifest["runtime_config"]["fields"]}
        self.assertIn("data_path", fields)
        self.assertEqual(fields["data_path"]["type"], "path")
        self.assertEqual(fields["data_path"]["default"], "")
        by_id = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(sorted(by_id), ["newfon_data"])
        self.assertEqual(by_id["newfon_data"]["kind"], "data")
        self.assertEqual(by_id["newfon_data"]["config_key"], "data_path")
        self.assertEqual(by_id["newfon_data"]["provided_by"], ["catalog", "user"])
        self.assertTrue(by_id["newfon_data"]["optional"])
        self.assertNotIn("newfon_rulex_dictionary", by_id)
        self.assertNotIn("newfon_locale", by_id)
        kind = manifest["assets"]["kinds"]["data"]
        self.assertEqual(kind["binding"]["requirement"], "newfon_data")
        self.assertEqual(kind["binding"]["runtime_key"], "data_path")
        self.assertEqual(kind["binding"]["root"], "engine_data")
        self.assertEqual(kind["binding"]["path_policy"], "component")
        self.assertEqual(kind["layout"]["validator"], "generic_tree")
        self.assertEqual(
            kind["layout"]["required"],
            ["rulex.db", "locale/ru_RU.KOI8-R/LC_CTYPE"],
        )
        self.assertEqual(kind["layout"]["forbidden"], ["lib/", "*.so*"])
        self.assertNotIn("seeds", kind)
        common.validate_manifest(manifest)

        specs = _data_specs("newfon")
        descriptors = metadata.plugin_assets(
            "newfon", url_base="https://example.com/catalog", artifact_specs=specs
        )
        self.assertEqual([d["id"] for d in descriptors], ["newfon-rulex-data"])
        descriptor = descriptors[0]
        self.assertEqual(descriptor["asset_version"], "0.5.0")
        self.assertEqual(descriptor["kind"], "data")
        self.assertFalse(descriptor["recommended"])
        self.assertEqual(descriptor["min_voicego"], "2.8.1")
        self.assertEqual(descriptor["install_path"], "rulex")
        self.assertEqual(descriptor["build_recipe"], "newfon-rulex-data-build-v1")
        artifact = descriptor["artifacts"][0]
        self.assertEqual(artifact["variant"], "data")
        self.assertEqual((artifact["os"], artifact["arch"]), ("any", "any"))
        self.assertEqual(artifact["format"], "tar.gz")
        self.assertTrue(artifact["url"].endswith("/newfon-rulex-data-0.5.0.tar.gz"))
        common.validate_plugin_assets_against_manifest(descriptors, manifest, "newfon")

    def test_espeak_ng_schema2_manifest_and_asset(self) -> None:
        manifest = metadata.manifest_metadata("espeak-ng", "1.0.0", "testrev", _files("espeak-ng"))
        self.assertEqual(manifest["schema_version"], 2)
        self.assertNotIn("config_schema", manifest)
        self.assertEqual(
            [f["key"] for f in manifest["runtime_config"]["fields"]],
            [
                "voice_data_path",
                "default_voice",
                "default_language",
                "buflen_ms",
                "word_gap",
                "punctuation",
                "capitals",
                "capital_pitch_rise",
                "pitch_range_baseline",
                "sound_icons_dir",
                "voice_set",
                "rate_min",
                "rate_normal",
                "rate_max",
            ],
        )
        by_id = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(sorted(by_id), ["espeak_ng_data", "libespeak-ng"])
        self.assertEqual(
            by_id["libespeak-ng"]["bundled_path"], "lib/libespeak-ng.so.1"
        )
        self.assertEqual(by_id["espeak_ng_data"]["kind"], "voice_data")
        self.assertEqual(by_id["espeak_ng_data"]["config_key"], "voice_data_path")
        self.assertEqual(by_id["espeak_ng_data"]["default"], "")
        self.assertEqual(
            by_id["espeak_ng_data"]["provided_by"], ["system", "user", "catalog"]
        )
        self.assertEqual(
            by_id["espeak_ng_data"]["system_packages"],
            {"debian": "espeak-ng-data", "arch": "espeak-ng", "fedora": "espeak-ng"},
        )
        kind = manifest["assets"]["kinds"]["data"]
        self.assertEqual(kind["binding"]["requirement"], "espeak_ng_data")
        self.assertEqual(kind["binding"]["runtime_key"], "voice_data_path")
        self.assertEqual(kind["binding"]["root"], "engine_data")
        self.assertEqual(kind["binding"]["path_policy"], "component")
        self.assertEqual(kind["layout"]["validator"], "espeak_ng_data")
        self.assertEqual(
            kind["layout"]["forbidden"], ["espeak-ng-data/", "espeak-data/"]
        )
        self.assertNotIn("seeds", kind)
        common.validate_manifest(manifest)

        specs = _data_specs("espeak-ng")
        descriptors = metadata.plugin_assets(
            "espeak-ng", url_base="https://example.com/catalog", artifact_specs=specs
        )
        self.assertEqual([d["id"] for d in descriptors], ["espeak-ng-data"])
        descriptor = descriptors[0]
        self.assertEqual(descriptor["asset_version"], "1.0.0")
        self.assertTrue(descriptor["recommended"])
        self.assertEqual(descriptor["min_voicego"], "2.8.1")
        self.assertEqual(descriptor["install_path"], "espeak-ng-data")
        self.assertEqual(descriptor["build_recipe"], "espeak-ng-data-build-v1")
        self.assertTrue(
            descriptor["artifacts"][0]["url"].endswith("/espeak-ng-data-1.0.0.tar.gz")
        )
        common.validate_plugin_assets_against_manifest(descriptors, manifest, "espeak-ng")

    def test_piper_schema2_manifest(self) -> None:
        manifest = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        self.assertEqual(manifest["schema_version"], 2)
        self.assertNotIn("config_schema", manifest)
        self.assertNotIn("model_requirements", manifest.get("runtime", {}))
        self.assertEqual(manifest["runtime_config"]["fields"][0]["key"], "models_path")
        kind = manifest["assets"]["kinds"]["model"]
        self.assertEqual(kind["class"], "data")
        self.assertEqual(kind["binding"]["requirement"], "piper_models")
        self.assertEqual(kind["binding"]["runtime_key"], "models_path")
        self.assertEqual(kind["binding"]["root"], "requirement")
        self.assertEqual(kind["binding"]["path_policy"], "component")
        self.assertEqual(kind["layout"]["validator"], "piper_vits")
        self.assertEqual(set(kind["layout"]["required"]), {"*.onnx", "tokens.txt", "espeak-ng-data/"})
        self.assertEqual(kind["install_options"]["properties"]["variant"]["enum_source"], "artifacts.variant")
        self.assertEqual(kind["install_options"]["properties"]["initial_default"]["default"], True)
        common.validate_manifest(manifest)
        common.validate_plugin_assets_against_manifest(_piper_assets(), manifest, "piper")

        old = copy.deepcopy(manifest)
        old["plugin_version"] = "1.0.0"
        # No descriptor is applicable to 1.0.0, so the schema-2 manifest fails.
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(_piper_assets(), old, "piper")
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest([], manifest, "piper")

    def test_piper_streaming_schema2_manifest_and_assets(self) -> None:
        manifest = metadata.manifest_metadata(
            "piper-streaming", "1.0.0", "testrev", _files("piper-streaming")
        )
        self.assertEqual(manifest["schema_version"], 2)
        self.assertNotIn("config_schema", manifest)
        self.assertEqual(
            manifest["engine_defaults"],
            {"load": "eager", "config_template": "piper-streaming.example.toml"},
        )
        self.assertEqual(
            manifest["compatibility"]["engine_protocol"],
            {"major": common.PROTOCOL_MAJOR, "min_minor": 3},
        )
        self.assertEqual(manifest["compatibility"]["min_voicego"], "2.8.0")
        fields = {f["key"]: f for f in manifest["runtime_config"]["fields"]}
        self.assertEqual(
            list(fields),
            [
                "models_path",
                "default_voice",
                "default_language",
                "num_threads",
                "preload_voices",
                "load",
            ],
        )
        self.assertEqual(fields["models_path"]["default"], "")
        self.assertEqual(fields["default_voice"]["default"], "")
        self.assertEqual(fields["default_language"]["default"], "")
        self.assertEqual(fields["num_threads"]["default"], 4)
        self.assertEqual(fields["num_threads"]["min"], 0)
        self.assertNotIn("default", fields["preload_voices"])
        self.assertEqual(fields["load"]["default"], "eager")
        self.assertEqual(fields["load"]["enum"], ["lazy", "eager"])
        by_id = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(
            [r["id"] for r in manifest["runtime"]["requirements"]],
            [
                "piper_streaming_libespeak_ng",
                "piper_streaming_libonnxruntime",
                "piper_streaming_models",
            ],
        )
        self.assertEqual(
            by_id["piper_streaming_libespeak_ng"]["bundled_path"],
            "lib/libespeak-ng.so.1",
        )
        self.assertEqual(
            by_id["piper_streaming_libonnxruntime"]["bundled_path"],
            "lib/libonnxruntime.so",
        )
        models = by_id["piper_streaming_models"]
        self.assertEqual(models["kind"], "model_dir")
        self.assertEqual(models["config_key"], "models_path")
        self.assertEqual(
            models["default"], "~/.local/share/voicego/models-streaming"
        )
        self.assertEqual(models["provided_by"], ["catalog", "user"])
        self.assertFalse(models["optional"])
        self.assertEqual(
            sorted(manifest["assets"]["kinds"]), ["piper_streaming_model"]
        )
        kind = manifest["assets"]["kinds"]["piper_streaming_model"]
        self.assertEqual(kind["class"], "data")
        self.assertEqual(kind["binding"]["requirement"], "piper_streaming_models")
        self.assertEqual(kind["binding"]["runtime_key"], "models_path")
        self.assertEqual(kind["binding"]["root"], "requirement")
        self.assertEqual(kind["binding"]["path_policy"], "component")
        self.assertEqual(kind["layout"]["validator"], "generic_tree")
        self.assertEqual(
            kind["layout"]["required"],
            [
                "encoder.onnx",
                "decoder.onnx",
                "tokens.txt",
                "espeak-ng-data/",
                "split.json",
                "*.onnx.json",
            ],
        )
        self.assertEqual(kind["layout"]["forbidden"], ["*.tar*"])
        self.assertEqual(
            kind["install_options"]["properties"]["variant"]["enum_source"],
            "artifacts.variant",
        )
        self.assertEqual(
            kind["install_options"]["properties"]["initial_default"]["default"], True
        )
        self.assertEqual(len(kind["seeds"]), 2)
        common.validate_manifest(manifest)

        specs = _data_specs("piper-streaming")
        descriptors = metadata.plugin_assets(
            "piper-streaming",
            url_base="https://example.com/catalog",
            artifact_specs=specs,
        )
        self.assertEqual(
            [d["id"] for d in descriptors],
            [
                "piper-streaming-ru_RU-irina-medium",
                "piper-streaming-en_US-amy-low",
                "piper-streaming-en_US-lessac-medium",
                "piper-streaming-ru_RU-dmitri-medium",
                "piper-streaming-de_DE-thorsten-medium",
            ],
        )
        self.assertEqual([d["recommended"] for d in descriptors], [True, False, False, False, False])
        self.assertEqual([d["license_class"] for d in descriptors], ["unknown"] * 5)
        for descriptor in descriptors:
            self.assertEqual(descriptor["kind"], "piper_streaming_model")
            self.assertEqual(descriptor["asset_version"], "1.0.0")
            self.assertEqual(descriptor["requires_plugin"], ">=1.0.0 <2.0.0")
            self.assertEqual(descriptor["min_voicego"], "2.8.0")
            self.assertEqual(
                descriptor["build_recipe"],
                "piper-streaming-voice-pack-release-v1",
            )
            self.assertEqual(
                descriptor["source_url"],
                "https://github.com/Ravino/voicego-engine-piper-streaming/"
                "releases/tag/voicepacks-v1",
            )
            self.assertEqual(descriptor["source_revision"], "voicepacks-v1")
            self.assertEqual(descriptor["install_path"], descriptor["id"])
            self.assertEqual(
                descriptor["tags"],
                ["model", "piper", "piper-streaming", "streaming", "vits", descriptor["language"]],
            )
            self.assertEqual(descriptor["requires"], [])
            self.assertEqual(descriptor["conflicts"], [])
            self.assertEqual(descriptor["replaces"], [])
            artifact = descriptor["artifacts"][0]
            self.assertEqual(artifact["variant"], "data")
            self.assertEqual((artifact["os"], artifact["arch"]), ("any", "any"))
            self.assertEqual(artifact["format"], "tar.gz")
            self.assertEqual(
                artifact["host_requirements"], {"os": "any", "arch": "any"}
            )
            self.assertEqual(
                artifact["url"],
                "https://github.com/Ravino/voicego-engine-piper-streaming/"
                "releases/download/voicepacks-v1/"
                + f"{descriptor['id']}-1.0.0.tar.gz",
            )
            common.validate_asset_descriptor(descriptor, descriptor["id"])
        common.validate_plugin_assets_against_manifest(
            descriptors, manifest, "piper-streaming", host_version="2.8.0"
        )
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(
                descriptors, manifest, "piper-streaming", host_version="2.7.0"
            )
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("piper-streaming")

    def test_multi_version_descriptors_select_matching_version(self) -> None:
        manifest = metadata.manifest_metadata("piper", "1.2.0", "testrev", _files("piper"))
        descriptors = _piper_assets()
        old_desc = copy.deepcopy(descriptors[0])
        old_desc["id"] = "piper-1.1-model"
        old_desc["requires_plugin"] = ">=1.1.0 <1.2.0"
        new_desc = copy.deepcopy(descriptors[1])
        new_desc["requires_plugin"] = ">=1.2.0 <2.0.0"
        combined = [old_desc, new_desc]
        common.validate_plugin_assets_against_manifest(combined, manifest, "piper")
        selected = common.select_applicable_asset_descriptors(combined, manifest)
        self.assertEqual([d["id"] for d in selected], [new_desc["id"]])

        older = copy.deepcopy(manifest)
        older["plugin_version"] = "1.1.0"
        only_newer = [copy.deepcopy(new_desc)]
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(only_newer, older, "piper")

        host_desc = copy.deepcopy(descriptors[0])
        host_desc["min_voicego"] = "2.8.0"
        host_manifest = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(
                [host_desc], host_manifest, "piper", host_version="2.7.0"
            )
        common.validate_plugin_assets_against_manifest(
            [host_desc], host_manifest, "piper", host_version="2.8.0"
        )
        self.assertEqual(
            common.select_applicable_asset_descriptors([host_desc], host_manifest, "2.7.0"),
            [],
        )
        self.assertEqual(
            [d["id"] for d in common.select_applicable_asset_descriptors(
                [host_desc], host_manifest, "2.8.0"
            )],
            [host_desc["id"]],
        )

    def test_min_voicego_and_host_requirements_association(self) -> None:
        self.assertEqual(metadata.MIN_VOICEGO, "2.8.0")
        self.assertEqual(common.MIN_VOICEGO, "2.8.0")
        self.assertEqual(metadata.CATALOG_REFRESH_MIN_VOICEGO, "2.8.1")
        expected_min_voicego = {
            "piper": "2.8.0",
            "piper-streaming": "2.8.0",
            "rhvoice": "2.8.0",
            "espeak": "2.8.0",
            "newfon": "2.8.1",
            "espeak-ng": "2.8.1",
        }
        hr = _host_requirements()
        for engine, version in (
            ("piper", "1.1.0"),
            ("piper-streaming", "1.0.0"),
            ("rhvoice", "1.0.0"),
            ("espeak", "1.0.0"),
            ("newfon", "0.5.0"),
            ("espeak-ng", "1.0.0"),
        ):
            manifest = metadata.manifest_metadata(
                engine, version, "testrev", _files(engine), host_requirements=hr
            )
            self.assertEqual(
                manifest["compatibility"]["min_voicego"],
                expected_min_voicego[engine],
                engine,
            )
            self.assertNotIn("host_requirements", manifest)
            self.assertFalse(_contains_key(manifest, {"host_requirements"}))
            common.validate_manifest(manifest)

        for bad in [
            {"os": "any", "arch": "any"},
            {"os": "linux", "arch": "any"},
            {"os": "any", "arch": "amd64"},
            {**_host_requirements(), "unknown": True},
            {**_host_requirements(), "glibcxx_max": "bad"},
        ]:
            with self.subTest(bad=bad), self.assertRaises(common.CatalogError):
                metadata.manifest_metadata(
                    "piper", "1.1.0", "testrev", _files("piper"), host_requirements=bad
                )

    def test_version_provenance(self) -> None:
        catalog = CatalogTest()._catalog()
        for engine in catalog["plugins"]:
            expected = metadata.ENGINE_VERSION_PROVENANCE[engine]
            version = catalog["plugins"][engine]["versions"]["1.1.0" if engine == "piper" else "1.0.0"]
            for field in common.VERSION_PROVENANCE_FIELDS:
                self.assertEqual(version[field], expected[field], (engine, field))
            self.assertEqual(version["source_revision"], expected["source_revision"])
        common.validate_catalog(catalog)
        for engine, version in (
            ("newfon", "0.5.0"),
            ("espeak-ng", "1.0.0"),
            ("piper-streaming", "1.0.0"),
        ):
            manifest = metadata.manifest_metadata(
                engine, version, "testrev", _files(engine)
            )
            catalog_version = metadata.catalog_version(engine, version, manifest, {})
            for field in common.VERSION_PROVENANCE_FIELDS:
                self.assertEqual(
                    catalog_version[field],
                    metadata.ENGINE_VERSION_PROVENANCE[engine][field],
                    (engine, field),
                )

        # Provenance fields are additive: a version may omit any of them.
        partial = copy.deepcopy(catalog)
        for field in common.VERSION_PROVENANCE_FIELDS:
            partial["plugins"]["piper"]["versions"]["1.1.0"].pop(field)
        common.validate_catalog(partial)
        partial["plugins"]["piper"]["versions"]["1.1.0"]["license"] = "MIT"
        common.validate_catalog(partial)

        for field, value in [
            ("license", ""),
            ("license", None),
            ("license_url", "http://example.com/license"),
            ("source_url", "file:///etc/passwd"),
            ("build_recipe", "   "),
            ("license_class", "proprietary"),
        ]:
            bad = copy.deepcopy(catalog)
            bad["plugins"]["piper"]["versions"]["1.1.0"][field] = value
            with self.subTest(field=field, value=value), self.assertRaises(common.CatalogError):
                common.validate_catalog(bad)
        bad = copy.deepcopy(catalog)
        bad["plugins"]["piper"]["versions"]["1.1.0"]["provenance_extra"] = "x"
        with self.assertRaises(common.CatalogError):
            common.validate_catalog(bad)

    def test_rejects_legacy_and_cross_schema_fields(self) -> None:
        schema1 = _legacy_espeak_schema1_manifest()
        schema1["runtime"]["model_requirements"] = []
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(schema1)
        schema1 = _legacy_espeak_schema1_manifest()
        schema1["runtime_config"] = {"schema": 1, "fields": []}
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(schema1)

        schema2 = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        schema2["config_schema"] = schema2.pop("runtime_config")
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(schema2)
        schema2 = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        schema2["runtime"]["model_requirements"] = []
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(schema2)
        schema2 = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        schema2["assets"]["kinds"]["model"]["class"] = "library"
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(schema2)


class LayoutPinTest(unittest.TestCase):
    def _manifest_and_descriptor(self) -> tuple[dict[str, object], dict[str, object]]:
        manifest = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        descriptor = copy.deepcopy(_piper_assets()[0])
        return manifest, descriptor

    def test_layout_pin_refinement_accepted(self) -> None:
        manifest, descriptor = self._manifest_and_descriptor()
        descriptor["artifacts"][0]["layout"] = {
            "validator": "piper_vits",
            "required": ["*.onnx", "tokens.txt", "espeak-ng-data/", "config.json"],
        }
        common.validate_plugin_assets_against_manifest([descriptor], manifest, "piper")

        descriptor["artifacts"][0]["layout"] = "piper_vits"
        common.validate_plugin_assets_against_manifest([descriptor], manifest, "piper")

    def test_layout_pin_cannot_weaken_manifest_constraints(self) -> None:
        manifest, descriptor = self._manifest_and_descriptor()
        manifest["assets"]["kinds"]["model"]["layout"] = {
            "validator": "generic_tree",
            "required": ["data/*.bin"],
            "forbidden": ["*.tmp"],
        }
        valid_pin = {
            "validator": "generic_tree",
            "required": ["data/*.bin", "data/*.json"],
            "forbidden": ["*.tmp"],
        }
        descriptor["artifacts"][0]["layout"] = valid_pin
        common.validate_plugin_assets_against_manifest([descriptor], manifest, "piper")

        weak_pins = [
            {"validator": "generic_tree", "required": ["other/*.bin"], "forbidden": ["*.tmp"]},
            {"validator": "generic_tree", "required": [], "forbidden": ["*.tmp"]},
            {"validator": "generic_tree", "required": ["data/*.bin"], "forbidden": ["*.bak"]},
            {"validator": "generic_tree", "required": ["data/*.bin"], "forbidden": []},
            {"validator": "piper_vits", "required": ["*.onnx", "tokens.txt", "espeak-ng-data/"]},
            "piper_vits",
        ]
        for pin in weak_pins:
            bad = copy.deepcopy(descriptor)
            bad["artifacts"][0]["layout"] = pin
            with self.subTest(pin=pin), self.assertRaises(common.CatalogError):
                common.validate_plugin_assets_against_manifest([bad], manifest, "piper")

    def test_build_validation_rejects_overridden_manifest_constraints(self) -> None:
        manifest, descriptor = self._manifest_and_descriptor()
        for field, value in [
            ("binding", {}),
            ("install_options", {}),
            ("seeds", []),
            ("options", {}),
        ]:
            bad = copy.deepcopy(descriptor)
            bad[field] = value
            with self.subTest(field=field), self.assertRaises(common.CatalogError):
                common.validate_plugin_assets_against_manifest([bad], manifest, "piper")
        bad = copy.deepcopy(descriptor)
        bad["artifacts"][0]["layout"] = {"validator": "generic_tree"}
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest([bad], manifest, "piper")


class EspeakNGDataLayoutTest(unittest.TestCase):
    REQUIRED = [
        "phondata",
        "phonindex",
        "phontab",
        "phondata-manifest",
        "intonations",
        "*_dict",
        "voices/",
    ]
    FORBIDDEN = ["espeak-ng-data/", "espeak-data/"]

    def _layout(self) -> dict[str, object]:
        return {
            "validator": "espeak_ng_data",
            "required": list(self.REQUIRED),
            "forbidden": list(self.FORBIDDEN),
        }

    def _manifest(self) -> dict[str, object]:
        manifest = metadata.manifest_metadata(
            "espeak", "1.0.0", "testrev", _files("espeak")
        )
        for req in manifest["runtime"]["requirements"]:
            if req["id"] == "espeak_data":
                req["id"] = "espeak_ng_data"
        kind = manifest["assets"]["kinds"]["data"]
        kind["binding"]["requirement"] = "espeak_ng_data"
        kind["layout"] = self._layout()
        return manifest

    def _descriptor(self) -> dict[str, object]:
        specs = {"espeak-data": {"id": "espeak-data", "sha256": "e" * 64, "size": 100}}
        return metadata.plugin_assets("espeak", artifact_specs=specs)[0]

    def test_valid_layout_and_pins(self) -> None:
        manifest = self._manifest()
        common.validate_manifest(manifest)
        descriptor = self._descriptor()
        descriptor["artifacts"][0]["layout"] = "espeak_ng_data"
        common.validate_plugin_assets_against_manifest([descriptor], manifest, "espeak")

        refined = copy.deepcopy(descriptor)
        refined["artifacts"][0]["layout"] = {
            "validator": "espeak_ng_data",
            "required": self.REQUIRED + ["extra.txt"],
            "forbidden": self.FORBIDDEN,
        }
        common.validate_plugin_assets_against_manifest([refined], manifest, "espeak")

    def test_missing_required_patterns_rejected(self) -> None:
        for pattern in self.REQUIRED:
            manifest = self._manifest()
            layout = manifest["assets"]["kinds"]["data"]["layout"]
            layout["required"] = [p for p in self.REQUIRED if p != pattern]
            with self.subTest(pattern=pattern), self.assertRaises(common.CatalogError):
                common.validate_manifest(manifest)

    def test_missing_forbidden_patterns_rejected(self) -> None:
        for pattern in self.FORBIDDEN:
            manifest = self._manifest()
            layout = manifest["assets"]["kinds"]["data"]["layout"]
            layout["forbidden"] = [p for p in self.FORBIDDEN if p != pattern]
            with self.subTest(pattern=pattern), self.assertRaises(common.CatalogError):
                common.validate_manifest(manifest)

    def test_binding_root_and_policy_rejected(self) -> None:
        manifest = self._manifest()
        manifest["assets"]["kinds"]["data"]["binding"]["root"] = "requirement"
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(manifest)

        manifest = self._manifest()
        manifest["assets"]["kinds"]["data"]["binding"]["path_policy"] = "relative"
        with self.assertRaises(common.CatalogError):
            common.validate_manifest(manifest)

    def test_descriptor_layout_object_validated(self) -> None:
        manifest = self._manifest()
        descriptor = self._descriptor()
        descriptor["artifacts"][0]["layout"] = {
            "validator": "espeak_ng_data",
            "required": [p for p in self.REQUIRED if p != "voices/"],
            "forbidden": self.FORBIDDEN,
        }
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest([descriptor], manifest, "espeak")


class NewfonDataBindingTest(unittest.TestCase):
    def _manifest(self, kind: str = "data") -> dict[str, object]:
        manifest = metadata.manifest_metadata("newfon", "0.6.0", "testrev", _files("newfon"))
        for req in manifest["runtime"]["requirements"]:
            if req["id"] == "newfon_data":
                req["kind"] = kind
        return manifest

    def test_accepts_data_kind_engine_data_generic_tree(self) -> None:
        manifest = self._manifest("data")
        common.validate_manifest(manifest)
        descriptors = metadata.plugin_assets(
            "newfon",
            url_base="https://example.com/catalog",
            artifact_specs=_data_specs("newfon"),
        )
        common.validate_plugin_assets_against_manifest(descriptors, manifest, "newfon")

    def test_voice_data_engine_data_binding_still_accepted(self) -> None:
        common.validate_manifest(self._manifest("voice_data"))

    def test_rejects_invalid_requirement_kind_for_engine_data(self) -> None:
        for kind in ("data_dir", "model_dir", "library"):
            manifest = self._manifest("data")
            for req in manifest["runtime"]["requirements"]:
                if req["id"] == "newfon_data":
                    req["kind"] = kind
            with self.subTest(kind=kind), self.assertRaisesRegex(
                common.CatalogError, "voice_data or data"
            ):
                common.validate_manifest(manifest)

    def test_rejects_data_kind_without_config_key(self) -> None:
        manifest = self._manifest("data")
        for req in manifest["runtime"]["requirements"]:
            if req["id"] == "newfon_data":
                req.pop("config_key")
        with self.assertRaisesRegex(common.CatalogError, "data requires config_key"):
            common.validate_manifest(manifest)

    def test_rejects_data_kind_schema1(self) -> None:
        manifest = _legacy_espeak_schema1_manifest()
        manifest["runtime"]["requirements"] = [{
            "id": "newfon_data",
            "kind": "data",
            "config_key": "data_path",
            "provided_by": ["user"],
        }]
        with self.assertRaisesRegex(common.CatalogError, "invalid kind"):
            common.validate_manifest(manifest)

    def test_rejects_invalid_engine_data_binding_for_generic_tree(self) -> None:
        for label, mutate in [
            (
                "missing catalog provider",
                lambda m: next(
                    r for r in m["runtime"]["requirements"] if r["id"] == "newfon_data"
                ).__setitem__("provided_by", ["user"]),
            ),
            (
                "config key mismatch",
                lambda m: next(
                    r for r in m["runtime"]["requirements"] if r["id"] == "newfon_data"
                ).__setitem__("config_key", "other_path"),
            ),
            (
                "relative path policy",
                lambda m: m["assets"]["kinds"]["data"]["binding"].__setitem__(
                    "path_policy", "relative"
                ),
            ),
            (
                "wrong root",
                lambda m: m["assets"]["kinds"]["data"]["binding"].__setitem__(
                    "root", "catalog"
                ),
            ),
        ]:
            manifest = self._manifest("data")
            mutate(manifest)
            with self.subTest(case=label), self.assertRaises(common.CatalogError):
                common.validate_manifest(manifest)


class CatalogTest(unittest.TestCase):
    def _catalog(self) -> dict[str, object]:
        piper = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        piper_streaming = metadata.manifest_metadata(
            "piper-streaming", "1.0.0", "testrev", _files("piper-streaming")
        )
        rhvoice = metadata.manifest_metadata("rhvoice", "1.0.0", "testrev", _files("rhvoice"))
        espeak = metadata.manifest_metadata("espeak", "1.0.0", "testrev", _files("espeak"))
        return builder.build_catalog_doc(
            [
                _result(
                    "piper",
                    piper,
                    metadata.ENGINE_META["piper"]["catalog_tags"],
                    data_artifacts=_data_specs("piper"),
                ),
                _result(
                    "piper-streaming",
                    piper_streaming,
                    metadata.ENGINE_META["piper-streaming"]["catalog_tags"],
                    data_artifacts=_data_specs("piper-streaming"),
                ),
                _result(
                    "rhvoice",
                    rhvoice,
                    metadata.ENGINE_META["rhvoice"]["catalog_tags"],
                    data_artifacts=_data_specs("rhvoice"),
                ),
                _result(
                    "espeak",
                    espeak,
                    metadata.ENGINE_META["espeak"]["catalog_tags"],
                    data_artifacts=_data_specs("espeak", seed=100),
                ),
            ],
            arch="amd64",
            url_base="https://example.com/plugin-catalog",
            signer=None,
            generated_at="2026-12-23T00:00:00Z",
        )

    def test_build_catalog_doc_schema2(self) -> None:
        catalog = self._catalog()
        common.validate_catalog(catalog)
        self.assertEqual(catalog["schema_version"], 2)
        self.assertEqual(catalog["asset_contract_version"], 1)
        self.assertEqual(catalog["requires_manifest_schema"], 2)
        self.assertEqual(catalog["generated_at"], "2026-12-23T00:00:00Z")
        plugins = catalog["plugins"]
        self.assertEqual(
            plugins["piper"]["assets"],
            metadata.plugin_assets("piper", artifact_specs=_data_specs("piper")),
        )
        self.assertEqual(
            plugins["piper-streaming"]["assets"],
            metadata.plugin_assets(
                "piper-streaming",
                url_base="https://example.com/plugin-catalog",
                artifact_specs=_data_specs("piper-streaming"),
            ),
        )
        self.assertEqual(len(plugins["piper-streaming"]["assets"]), 5)
        self.assertEqual(
            plugins["rhvoice"]["assets"],
            metadata.plugin_assets(
                "rhvoice",
                url_base="https://example.com/plugin-catalog",
                artifact_specs=_data_specs("rhvoice"),
            ),
        )
        self.assertEqual(
            plugins["espeak"]["assets"],
            metadata.plugin_assets(
                "espeak",
                url_base="https://example.com/plugin-catalog",
                artifact_specs=_data_specs("espeak", seed=100),
            ),
        )
        self.assertEqual(len(plugins["rhvoice"]["assets"]), 24)
        self.assertEqual(len(plugins["espeak"]["assets"]), 1)
        self.assertEqual(plugins["espeak"]["versions"]["1.0.0"]["config_schema"]["schema"], 1)
        self.assertEqual(plugins["rhvoice"]["versions"]["1.0.0"]["config_schema"]["schema"], 1)
        self.assertEqual(plugins["piper"]["versions"]["1.1.0"]["config_schema"]["fields"][0]["key"], "models_path")
        self.assertFalse(_contains_key(catalog, {"model_assets", "model_requirements"}))

    def test_granit_schema2_voice_asset_catalog_pilot(self) -> None:
        self.assertEqual(metadata.MANIFEST_SCHEMA_VERSIONS["granit"], 2)
        templates = metadata.asset_templates("granit")
        self.assertEqual(
            [asset["id"] for asset in templates],
            [
                "granit-voice-miron16ct",
                "granit-voice-miron16",
                "granit-voice-miron11",
            ],
        )
        self.assertEqual([asset["recommended"] for asset in templates], [True, True, True])
        self.assertEqual(
            [asset["install_path"] for asset in templates],
            ["miron16ct", "miron16", "miron11"],
        )
        self.assertEqual([asset["license_class"] for asset in templates], ["unknown"] * 3)
        manifest = metadata.manifest_metadata(
            "granit", "1.0.0", "testrev", _granit_files()
        )
        self.assertEqual(manifest["schema_version"], 2)
        self.assertEqual(manifest["compatibility"]["min_voicego"], "2.8.1")
        self.assertNotIn("config_schema", manifest)
        self.assertIn("assets", manifest)
        fields = {f["key"]: f for f in manifest["runtime_config"]["fields"]}
        self.assertEqual(
            list(fields),
            [
                "data_path",
                "voices_dir",
                "dict_dir",
                "default_voice",
                "default_preset",
                "voice_presets",
            ],
        )
        by_id = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(list(by_id), ["granit_voices"])
        self.assertEqual(by_id["granit_voices"]["kind"], "voice_data")
        self.assertEqual(by_id["granit_voices"]["config_key"], "data_path")
        self.assertEqual(by_id["granit_voices"]["provided_by"], ["catalog", "user"])
        kind = manifest["assets"]["kinds"]["voice"]
        self.assertEqual(kind["binding"]["requirement"], "granit_voices")
        self.assertEqual(kind["binding"]["runtime_key"], "data_path")
        self.assertEqual(kind["binding"]["root"], "engine_data")
        self.assertEqual(kind["binding"]["path_policy"], "component")
        self.assertEqual(kind["layout"]["validator"], "generic_tree")
        self.assertEqual(kind["layout"]["required"], ["pack.ini", "voice.vgv"])
        self.assertEqual(manifest["voices"], {"mode": "dynamic"})
        common.validate_manifest(manifest)
        specs = _data_specs("granit", seed=500)
        result = _result(
            "granit",
            manifest,
            metadata.ENGINE_META["granit"]["catalog_tags"],
            data_artifacts=specs,
        )
        result["host_requirements"] = {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": None,
            "kernel_min": "5.10",
            "bundled_libs": [],
        }
        catalog = builder.build_catalog_doc(
            [result],
            arch="amd64",
            url_base="https://example.com/plugin-catalog",
            signer=None,
            generated_at="2026-12-23T00:00:00Z",
        )
        common.validate_catalog(catalog)
        plugin = catalog["plugins"]["granit"]
        self.assertEqual(len(plugin["assets"]), 3)
        self.assertEqual(
            [asset["id"] for asset in plugin["assets"]],
            [
                "granit-voice-miron16ct",
                "granit-voice-miron16",
                "granit-voice-miron11",
            ],
        )
        for asset in plugin["assets"]:
            self.assertEqual(asset["kind"], "voice")
            self.assertEqual(asset["install_path"], asset["voice"])
            self.assertEqual(asset["language"], "ru")
            self.assertEqual(asset["min_voicego"], "2.8.1")
            self.assertTrue(asset["recommended"])
            self.assertEqual(asset["license_class"], "unknown")
            self.assertEqual(asset["build_recipe"], "granit-voice-pack-release-v1")
            self.assertEqual(
                asset["artifacts"][0]["url"],
                "https://example.com/plugin-catalog/"
                + metadata.data_archive_name(asset["id"], asset["asset_version"]),
            )
        self.assertEqual(
            plugin["source_repo"],
            "https://github.com/Ravino/voicego-engine-granit",
        )
        version = plugin["versions"]["1.0.0"]
        self.assertEqual(version["min_voicego"], "2.8.1")
        self.assertEqual(len(version["assets"]), 1)
        self.assertEqual(version["assets"][0]["variant"], "bundled")
        self.assertEqual(
            version["source_revision"], "8a58f03158e6bef11410dc337468bc3546e8bc45"
        )
        keys = [field["key"] for field in version["config_schema"]["fields"]]
        self.assertEqual(
            keys,
            [
                "data_path",
                "voices_dir",
                "dict_dir",
                "default_voice",
                "default_preset",
                "voice_presets",
            ],
        )
        common.validate_plugin_assets_against_manifest(
            plugin["assets"], manifest, "granit", host_version="2.8.1"
        )
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(
                plugin["assets"], manifest, "granit", host_version="2.8.0"
            )

    def test_zarya_schema2_voice_asset_catalog(self) -> None:
        self.assertEqual(metadata.MANIFEST_SCHEMA_VERSIONS["zarya"], 2)
        templates = metadata.asset_templates("zarya")
        self.assertEqual([asset["id"] for asset in templates], ["zarya-voice-sonya"])
        self.assertEqual(templates[0]["install_path"], "sonya")
        self.assertEqual(templates[0]["voice"], "sonya")
        self.assertEqual(templates[0]["language"], "ru")
        self.assertEqual(templates[0]["license_class"], "unknown")
        self.assertTrue(templates[0]["recommended"])
        files = {
            "voicego-engine-zarya": {"sha256": "0" * 64, "size": 1, "mode": "0755"},
            "zarya.example.toml": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-ENGINE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "dicts/ru_stress.tsv": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
        }
        manifest = metadata.manifest_metadata("zarya", "1.0.0", "testrev", files)
        self.assertEqual(manifest["schema_version"], 2)
        self.assertEqual(manifest["compatibility"]["min_voicego"], "2.8.1")
        keys = [field["key"] for field in manifest["runtime_config"]["fields"]]
        self.assertEqual(
            keys,
            [
                "data_path",
                "voices_dir",
                "dict_path",
                "dict_dir",
                "default_voice",
                "default_preset",
                "voice_presets",
                "tone",
                "voice_tones",
                "pitch_semitones",
                "formant_scale",
                "eq_low_db",
                "eq_presence_db",
                "eq_high_db",
                "breath_db",
                "pause_scale",
                "chunk_samples",
            ],
        )
        reqs = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(list(reqs), ["zarya_voices"])
        self.assertEqual(reqs["zarya_voices"]["kind"], "voice_data")
        self.assertEqual(reqs["zarya_voices"]["config_key"], "data_path")
        kind = manifest["assets"]["kinds"]["voice"]
        self.assertEqual(kind["binding"]["requirement"], "zarya_voices")
        self.assertEqual(kind["binding"]["runtime_key"], "data_path")
        self.assertEqual(
            kind["layout"]["required"], ["meta.tsv", "unitdb.dat", "samples.pcm"]
        )
        common.validate_manifest(manifest)
        specs = _data_specs("zarya", seed=700)
        result = _result(
            "zarya",
            manifest,
            metadata.ENGINE_META["zarya"]["catalog_tags"],
            data_artifacts=specs,
        )
        result["host_requirements"] = {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": None,
            "kernel_min": "5.10",
            "bundled_libs": [],
        }
        catalog = builder.build_catalog_doc(
            [result],
            arch="amd64",
            url_base="https://example.com/plugin-catalog",
            signer=None,
            generated_at=None,
        )
        common.validate_catalog(catalog)
        plugin = catalog["plugins"]["zarya"]
        self.assertEqual([asset["id"] for asset in plugin["assets"]], ["zarya-voice-sonya"])
        self.assertEqual(plugin["assets"][0]["min_voicego"], "2.8.1")
        self.assertEqual(plugin["source_repo"], "https://github.com/Ravino/voicego-engine-zarya")
        common.validate_plugin_assets_against_manifest(
            plugin["assets"], manifest, "zarya", host_version="2.8.1"
        )

    def test_largo_schema2_voice_asset_catalog(self) -> None:
        self.assertEqual(metadata.MANIFEST_SCHEMA_VERSIONS["largo"], 2)
        templates = metadata.asset_templates("largo")
        self.assertEqual(
            [asset["id"] for asset in templates],
            ["largo-voice-lina", "largo-voice-dan"],
        )
        self.assertEqual([t["install_path"] for t in templates], ["lina", "dan"])
        self.assertEqual([t["voice"] for t in templates], ["lina", "dan"])
        for template in templates:
            self.assertEqual(template["language"], "ru")
            self.assertEqual(template["license_class"], "unknown")
            self.assertEqual(template["build_recipe"], "largo-voice-pack-release-v1")
            self.assertTrue(template["recommended"])
        files = {
            "voicego-engine-largo": {"sha256": "0" * 64, "size": 1, "mode": "0755"},
            "largo.example.toml": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-ENGINE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-MIT.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-APACHE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "dicts/ru_stress.tsv": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
        }
        manifest = metadata.manifest_metadata("largo", "1.0.0", "testrev", files)
        self.assertEqual(manifest["schema_version"], 2)
        self.assertEqual(manifest["compatibility"]["min_voicego"], "2.8.1")
        keys = [field["key"] for field in manifest["runtime_config"]["fields"]]
        self.assertEqual(
            keys,
            [
                "data_path",
                "voices_dir",
                "dict_path",
                "dict_dir",
                "default_voice",
                "default_preset",
                "voice_presets",
                "tone",
                "voice_tones",
                "pitch_semitones",
                "formant_scale",
                "eq_low_db",
                "eq_presence_db",
                "eq_high_db",
                "breath_db",
                "pause_scale",
                "chunk_samples",
            ],
        )
        reqs = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(list(reqs), ["largo_voices"])
        self.assertEqual(reqs["largo_voices"]["kind"], "voice_data")
        self.assertEqual(reqs["largo_voices"]["config_key"], "data_path")
        kind = manifest["assets"]["kinds"]["voice"]
        self.assertEqual(kind["binding"]["requirement"], "largo_voices")
        self.assertEqual(kind["binding"]["runtime_key"], "data_path")
        self.assertEqual(kind["layout"]["validator"], "generic_tree")
        self.assertEqual(kind["layout"]["required"], ["*.lgp"])
        self.assertEqual(kind["layout"]["forbidden"], ["*.tar*", "*.so*", "lib/"])
        common.validate_manifest(manifest)
        specs = _data_specs("largo", seed=800)
        result = _result(
            "largo",
            manifest,
            metadata.ENGINE_META["largo"]["catalog_tags"],
            data_artifacts=specs,
        )
        result["host_requirements"] = {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": None,
            "kernel_min": "5.10",
            "bundled_libs": [],
        }
        catalog = builder.build_catalog_doc(
            [result],
            arch="amd64",
            url_base="https://example.com/plugin-catalog",
            signer=None,
            generated_at=None,
        )
        common.validate_catalog(catalog)
        plugin = catalog["plugins"]["largo"]
        self.assertEqual(
            [asset["id"] for asset in plugin["assets"]],
            ["largo-voice-lina", "largo-voice-dan"],
        )
        for descriptor in plugin["assets"]:
            self.assertEqual(descriptor["min_voicego"], "2.8.1")
            self.assertTrue(descriptor["recommended"])
        self.assertEqual(
            plugin["source_repo"], "https://github.com/Ravino/voicego-engine-largo"
        )
        common.validate_plugin_assets_against_manifest(
            plugin["assets"], manifest, "largo", host_version="2.8.1"
        )

    def test_tremola_schema2_voice_asset_catalog(self) -> None:
        self.assertEqual(metadata.MANIFEST_SCHEMA_VERSIONS["tremola"], 2)
        templates = metadata.asset_templates("tremola")
        self.assertEqual(
            [asset["id"] for asset in templates],
            ["tremola-voice-full"],
        )
        self.assertEqual([t["install_path"] for t in templates], ["full"])
        self.assertEqual([t["voice"] for t in templates], ["full"])
        for template in templates:
            self.assertEqual(template["asset_version"], "1.0.2")
            self.assertEqual(template["language"], "ru")
            self.assertEqual(template["license_class"], "unknown")
            self.assertEqual(template["build_recipe"], "tremola-voice-pack-release-v1")
            self.assertTrue(template["recommended"])
        files = {
            "voicego-engine-tremola": {"sha256": "0" * 64, "size": 1, "mode": "0755"},
            "tremola.example.toml": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-ENGINE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-MIT.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "LICENSE-APACHE.txt": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "configs/tremola-plugin.json": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
            "docs/ABI.md": {"sha256": "0" * 64, "size": 1, "mode": "0644"},
        }
        manifest = metadata.manifest_metadata("tremola", "1.0.2", "testrev", files)
        self.assertEqual(manifest["schema_version"], 2)
        self.assertEqual(manifest["compatibility"]["min_voicego"], "2.8.1")
        keys = [field["key"] for field in manifest["runtime_config"]["fields"]]
        self.assertEqual(
            keys,
            [
                "data_path",
                "voices_dir",
                "dict_path",
                "dict_dir",
                "default_voice",
                "early_stream",
                "chunk_samples",
                "speed",
                "pitch",
                "volume",
                "rate",
                "pitch_scale",
                "volume_scale",
                "engine",
                "dict_on",
                "lang",
                "timbre",
                "tuning",
            ],
        )
        reqs = {r["id"]: r for r in manifest["runtime"]["requirements"]}
        self.assertEqual(list(reqs), ["tremola_voices"])
        self.assertEqual(reqs["tremola_voices"]["kind"], "voice_data")
        self.assertEqual(reqs["tremola_voices"]["config_key"], "data_path")
        kind = manifest["assets"]["kinds"]["voice"]
        self.assertEqual(kind["binding"]["requirement"], "tremola_voices")
        self.assertEqual(kind["binding"]["runtime_key"], "data_path")
        self.assertEqual(kind["layout"]["validator"], "generic_tree")
        self.assertEqual(
            kind["layout"]["required"],
            [
                "meta.tsv",
                "pack.json",
                "manifest.json",
                "engine.json",
                "frontend_tables.json",
                "voice.pcm",
                "builtin_banks.bin",
                "dicts/*.tsv",
                "dicts/en_front.bin",
            ],
        )
        self.assertEqual(kind["layout"]["forbidden"], ["*.tar*", "*.so*", "lib/"])
        common.validate_manifest(manifest)
        specs = _data_specs("tremola", seed=900)
        result = _result(
            "tremola",
            manifest,
            metadata.ENGINE_META["tremola"]["catalog_tags"],
            data_artifacts=specs,
        )
        result["host_requirements"] = {
            "os": "linux",
            "arch": "amd64",
            "libc": {"type": "glibc", "min_version": "2.31"},
            "glibcxx_max": None,
            "kernel_min": "5.10",
            "bundled_libs": [],
        }
        catalog = builder.build_catalog_doc(
            [result],
            arch="amd64",
            url_base="https://example.com/plugin-catalog",
            signer=None,
            generated_at=None,
        )
        common.validate_catalog(catalog)
        plugin = catalog["plugins"]["tremola"]
        self.assertEqual(
            [asset["id"] for asset in plugin["assets"]],
            ["tremola-voice-full"],
        )
        for descriptor in plugin["assets"]:
            self.assertEqual(descriptor["min_voicego"], "2.8.1")
            self.assertTrue(descriptor["recommended"])
        self.assertEqual(
            plugin["source_repo"], "https://github.com/Ravino/voicego-engine-tremola"
        )
        common.validate_plugin_assets_against_manifest(
            plugin["assets"], manifest, "tremola", host_version="2.8.1"
        )

    def test_catalog_min_voicego_gating_for_281_features(self) -> None:
        expected = {
            "piper": ("1.1.0", "2.8.0"),
            "piper-streaming": ("1.0.0", "2.8.0"),
            "rhvoice": ("1.0.0", "2.8.0"),
            "espeak": ("1.0.0", "2.8.0"),
            "newfon": ("0.5.0", "2.8.1"),
            "espeak-ng": ("1.0.0", "2.8.1"),
        }
        results = []
        for engine, (version, _gate) in expected.items():
            manifest = metadata.manifest_metadata(
                engine, version, "testrev", _files(engine)
            )
            artifacts = (
                metadata.asset_templates(engine)
                and _data_specs(engine, seed=200)
                or None
            )
            results.append(
                _result(
                    engine,
                    manifest,
                    metadata.ENGINE_META[engine]["catalog_tags"],
                    data_artifacts=artifacts,
                )
            )
        catalog = builder.build_catalog_doc(
            results,
            arch="amd64",
            url_base="https://example.com/plugin-catalog",
            signer=None,
            generated_at=None,
        )
        common.validate_catalog(catalog)
        for engine, (version, gate) in expected.items():
            plugin = catalog["plugins"][engine]
            self.assertEqual(
                plugin["versions"][version]["min_voicego"], gate, engine
            )
            self.assertTrue(plugin["assets"], engine)
            for descriptor in plugin["assets"]:
                self.assertEqual(descriptor["min_voicego"], gate, (engine, descriptor["id"]))
            manifest = metadata.manifest_metadata(
                engine, version, "testrev", _files(engine)
            )
            if engine in ("newfon", "espeak-ng"):
                with self.assertRaises(common.CatalogError):
                    common.validate_plugin_assets_against_manifest(
                        plugin["assets"], manifest, engine, host_version="2.8.0"
                    )
                common.validate_plugin_assets_against_manifest(
                    plugin["assets"], manifest, engine, host_version="2.8.1"
                )
            else:
                common.validate_plugin_assets_against_manifest(
                    plugin["assets"], manifest, engine, host_version="2.8.0"
                )

    def test_rejects_legacy_catalog_shapes(self) -> None:
        for mutate in [
            lambda c: c.__setitem__("schema_version", 1),
            lambda c: c.__setitem__("asset_contract_version", 2),
            lambda c: c.__setitem__("requires_manifest_schema", 1),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"].__setitem__("model_assets", []),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"].__setitem__("model_requirements", []),
            lambda c: c["plugins"]["piper"].pop("assets"),
            lambda c: c["plugins"]["rhvoice"]["versions"]["1.0.0"].__setitem__("model_requirements", []),
            lambda c: c["plugins"]["piper"]["assets"][0].__setitem__("runtime_key", "models_path"),
            lambda c: c["plugins"]["piper"]["assets"][0]["artifacts"][0].pop("host_requirements"),
            lambda c: c["plugins"]["piper"]["versions"].__setitem__(
                "1.0.0", c["plugins"]["piper"]["versions"].pop("1.1.0")
            ),
        ]:
            catalog = self._catalog()
            mutate(catalog)
            with self.assertRaises(common.CatalogError):
                common.validate_catalog(catalog)

    def test_host_requirements_required_and_strict(self) -> None:
        def results() -> list[dict[str, object]]:
            piper = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
            rhvoice = metadata.manifest_metadata("rhvoice", "1.0.0", "testrev", _files("rhvoice"))
            return [
                _result(
                    "piper",
                    piper,
                    metadata.ENGINE_META["piper"]["catalog_tags"],
                    data_artifacts=_data_specs("piper"),
                ),
                _result(
                    "rhvoice",
                    rhvoice,
                    metadata.ENGINE_META["rhvoice"]["catalog_tags"],
                    data_artifacts=_data_specs("rhvoice"),
                ),
            ]

        def build(items: list[dict[str, object]]) -> dict[str, object]:
            return builder.build_catalog_doc(
                items,
                arch="amd64",
                url_base="https://example.com/plugin-catalog",
                signer=None,
                generated_at="2026-12-23T00:00:00Z",
            )

        for mutate in [
            lambda r: r.pop("host_requirements"),
            lambda r: r.__setitem__("host_requirements", None),
            lambda r: r.__setitem__("host_requirements", {"os": "any", "arch": "any"}),
            lambda r: r.__setitem__("host_requirements", {**_host_requirements(), "arch": "arm64"}),
            lambda r: r.__setitem__("host_requirements", {**_host_requirements(), "os": "windows"}),
            lambda r: r["host_requirements"].__setitem__("unknown", True),
            lambda r: r["host_requirements"].__setitem__("glibcxx_max", "bad"),
        ]:
            items = results()
            mutate(items[0])
            with self.subTest(mutate=mutate), self.assertRaises(common.CatalogError):
                build(items)

        catalog = self._catalog()
        for mutate in [
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].pop("host_requirements"),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].__setitem__(
                "host_requirements", {"os": "linux", "arch": "arm64", "libc": None, "glibcxx_max": None, "bundled_libs": []}
            ),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].__setitem__(
                "host_requirements", {"os": "any", "arch": "any"}
            ),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0]["host_requirements"].__setitem__("extra", 1),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].__setitem__("unknown", "x"),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].__setitem__("format", "tar.xz"),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].__setitem__("sha256", "0" * 63),
            lambda c: c["plugins"]["piper"]["versions"]["1.1.0"]["assets"][0].__setitem__("size", 0),
        ]:
            bad = copy.deepcopy(catalog)
            mutate(bad)
            with self.subTest(mutate=mutate), self.assertRaises(common.CatalogError):
                common.validate_catalog(bad)

        self.assertEqual(builder.PUBLISH_FROZEN_V1, ("plugin-index.json", "plugin-index.json.sig"))
        self.assertEqual(builder.INDEX_FILENAME, "plugin-index-v2.json")

    def test_index_filename_and_sig_domain(self) -> None:
        self.assertEqual(builder.INDEX_FILENAME, "plugin-index-v2.json")
        self.assertEqual(builder.INDEX_SIG_FILENAME, "plugin-index-v2.json.sig")
        self.assertEqual(common.INDEX_SIG_DOMAIN, b"voicego-plugin-index-v2\n")

    def test_url_self_test(self) -> None:
        common._url_self_test()


if __name__ == "__main__":
    unittest.main()
