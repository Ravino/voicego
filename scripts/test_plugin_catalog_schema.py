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
        return copy.deepcopy(metadata.PIPER_MODEL_ASSETS[0])

    def test_curated_piper_descriptors(self) -> None:
        descriptors = metadata.plugin_assets("piper")
        self.assertEqual([d["id"] for d in descriptors], ["ru_RU-irina-medium", "en_US-amy-low"])
        self.assertEqual([d["recommended"] for d in descriptors], [True, False])
        self.assertEqual([d["license_class"] for d in descriptors], ["unknown", "unknown"])
        self.assertEqual(descriptors[0]["artifacts"][0]["sha256"], "1fc0f54e5e084fe287c07909f2f6e0ba6d857864cf800e3ab80286a4e8233008")
        self.assertEqual(descriptors[0]["artifacts"][0]["size"], 67153308)
        self.assertEqual(descriptors[1]["artifacts"][0]["sha256"], "c70f5284a09a7fd4ed203b39b2ff51cac1432b422b852eb647b481dade3cf639")
        self.assertEqual(descriptors[1]["artifacts"][0]["size"], 67095344)
        for descriptor in descriptors:
            common.validate_asset_descriptor(descriptor, str(descriptor["id"]))
            artifact = descriptor["artifacts"][0]
            self.assertEqual(artifact["host_requirements"], {"os": "any", "arch": "any"})
            self.assertEqual(artifact["format"], "tar.bz2")
            self.assertEqual(descriptor["requires_plugin"], ">=1.1.0 <2.0.0")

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
        piper_descriptors = metadata.plugin_assets("piper")
        for engine in ("newfon",):
            manifest = metadata.manifest_metadata(engine, "1.0.0", "testrev", _files(engine))
            self.assertEqual(manifest["schema_version"], 1)
            self.assertIn("config_schema", manifest)
            self.assertNotIn("runtime_config", manifest)
            self.assertNotIn("assets", manifest)
            common.validate_manifest(manifest)
            common.validate_plugin_assets_against_manifest([], manifest, engine)
            # Schema-1 manifests ignore v2 catalog descriptors: applicable set is empty.
            common.validate_plugin_assets_against_manifest(piper_descriptors, manifest, engine)
            self.assertEqual(
                common.select_applicable_asset_descriptors(piper_descriptors, manifest),
                [],
            )
            malformed = copy.deepcopy(piper_descriptors[0])
            malformed.pop("license")
            with self.assertRaises(common.CatalogError):
                common.validate_plugin_assets_against_manifest([malformed], manifest, engine)
        # Frozen schema-1 manifest shape remains accepted for legacy plugins.
        espeak = _legacy_espeak_schema1_manifest()
        common.validate_manifest(espeak)
        common.validate_plugin_assets_against_manifest([], espeak, "espeak")
        common.validate_plugin_assets_against_manifest(piper_descriptors, espeak, "espeak")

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
        common.validate_plugin_assets_against_manifest(metadata.plugin_assets("piper"), manifest, "piper")

        old = copy.deepcopy(manifest)
        old["plugin_version"] = "1.0.0"
        # No descriptor is applicable to 1.0.0, so the schema-2 manifest fails.
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(metadata.plugin_assets("piper"), old, "piper")
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest([], manifest, "piper")

    def test_multi_version_descriptors_select_matching_version(self) -> None:
        manifest = metadata.manifest_metadata("piper", "1.2.0", "testrev", _files("piper"))
        descriptors = metadata.plugin_assets("piper")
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
        hr = _host_requirements()
        for engine in ("piper", "rhvoice", "espeak", "newfon"):
            manifest = metadata.manifest_metadata(
                engine, "1.0.0", "testrev", _files(engine), host_requirements=hr
            )
            self.assertEqual(manifest["compatibility"]["min_voicego"], "2.8.0")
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
        newfon_manifest = metadata.manifest_metadata(
            "newfon", "1.0.0", "testrev", _files("newfon")
        )
        newfon_version = metadata.catalog_version("newfon", "1.0.0", newfon_manifest, {})
        for field in common.VERSION_PROVENANCE_FIELDS:
            self.assertEqual(
                newfon_version[field],
                metadata.ENGINE_VERSION_PROVENANCE["newfon"][field],
                field,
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
        descriptor = copy.deepcopy(metadata.plugin_assets("piper")[0])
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


class CatalogTest(unittest.TestCase):
    def _catalog(self) -> dict[str, object]:
        piper = metadata.manifest_metadata("piper", "1.1.0", "testrev", _files("piper"))
        rhvoice = metadata.manifest_metadata("rhvoice", "1.0.0", "testrev", _files("rhvoice"))
        espeak = metadata.manifest_metadata("espeak", "1.0.0", "testrev", _files("espeak"))
        return builder.build_catalog_doc(
            [
                _result("piper", piper, metadata.ENGINE_META["piper"]["catalog_tags"]),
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
        self.assertEqual(plugins["piper"]["assets"], metadata.plugin_assets("piper"))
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
        self.assertEqual(len(plugins["rhvoice"]["assets"]), 19)
        self.assertEqual(len(plugins["espeak"]["assets"]), 1)
        self.assertEqual(plugins["espeak"]["versions"]["1.0.0"]["config_schema"]["schema"], 1)
        self.assertEqual(plugins["rhvoice"]["versions"]["1.0.0"]["config_schema"]["schema"], 1)
        self.assertEqual(plugins["piper"]["versions"]["1.1.0"]["config_schema"]["fields"][0]["key"], "models_path")
        self.assertFalse(_contains_key(catalog, {"model_assets", "model_requirements"}))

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
                _result("piper", piper, metadata.ENGINE_META["piper"]["catalog_tags"]),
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
