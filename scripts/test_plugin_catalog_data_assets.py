#!/usr/bin/env python3
"""Tests for schema-2 catalog data assets (RHVoice, classic eSpeak) and staging."""
from __future__ import annotations

import base64
import copy
import hashlib
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import build_espeak_plugin_bundle as wrapper  # noqa: E402
import build_plugin_catalog as builder  # noqa: E402
import plugin_catalog_common as common  # noqa: E402
import plugin_catalog_metadata as metadata  # noqa: E402


def _files(engine: str) -> dict[str, dict[str, object]]:
    return {
        f"voicego-engine-{engine}": {"sha256": "1" * 64, "size": 1, "mode": "0755"},
        f"{engine}.example.toml": {"sha256": "2" * 64, "size": 1, "mode": "0644"},
        "LICENSE.txt": {"sha256": "3" * 64, "size": 1, "mode": "0644"},
    }


def _manifest(engine: str, version: str = "1.0.0") -> dict[str, object]:
    return metadata.manifest_metadata(engine, version, "testrev", _files(engine))


def _result(
    engine: str,
    *,
    version: str = "1.0.0",
    data_artifacts: dict[str, dict[str, object]] | None = None,
    bundle_path: Path | None = None,
) -> dict[str, object]:
    if bundle_path is None:
        bundle_bytes = f"bundle:{engine}:{version}".encode("ascii")
        digest = hashlib.sha256(bundle_bytes).hexdigest()
        staged = Path(tempfile.mkdtemp(prefix="voicego-data-test-")) / f"{engine}-{version}.tar.gz"
        staged.write_bytes(bundle_bytes)
        bundle_path = staged
    digest = hashlib.sha256(bundle_path.read_bytes()).hexdigest()
    result: dict[str, object] = {
        "engine": engine,
        "version": version,
        "manifest": _manifest(engine, version),
        "archive_name": f"{engine}-{version}-linux-amd64.tar.gz",
        "staged_path": bundle_path,
        "sha256": digest,
        "size": bundle_path.stat().st_size,
        "catalog_tags": list(metadata.ENGINE_META[engine]["catalog_tags"]),
    }
    if data_artifacts is not None:
        result["data_artifacts"] = data_artifacts
    return result


def _catalog_for(
    engine: str,
    specifications: dict[str, dict[str, object]],
    *,
    url_base: str = "https://example.com/plugin-catalog",
) -> dict[str, object]:
    return builder.build_catalog_doc(
        [_result(engine, data_artifacts=specifications)],
        arch="amd64",
        url_base=url_base,
        signer=None,
        generated_at=None,
    )


def _write_data_fixture(
    root: Path,
    engine: str,
    *,
    nested_overrides: dict[str, dict[str, object]] | None = None,
) -> tuple[Path, dict[str, dict[str, object]], dict[str, Path]]:
    """Create sibling data archives and a Stream C style build manifest."""
    templates = metadata.asset_templates(engine)
    entries: list[dict[str, object]] = []
    archives: dict[str, Path] = {}
    specs: dict[str, dict[str, object]] = {}
    for asset in templates:
        asset_id = str(asset["id"])
        asset_version = str(asset["asset_version"])
        archive_name = metadata.data_archive_name(asset_id, asset_version)
        archive_path = root / archive_name
        common.write_tar_gz(
            archive_path,
            [(f"{asset_id}.txt", f"payload:{asset_id}\n".encode("utf-8"), 0o644)],
        )
        digest, size = builder.sha256_file(archive_path, archive_id := asset_id)
        entry: dict[str, object] = {
            "id": asset_id,
            "asset_version": asset_version,
            "archive": archive_name,
            "sha256": digest,
            "size": size,
        }
        if nested_overrides and asset_id in nested_overrides:
            entry["metadata"] = nested_overrides[asset_id]
        entries.append(entry)
        archives[asset_id] = archive_path
        specs[asset_id] = {
            "asset_version": asset_version,
            "archive_name": archive_name,
            "staged_path": archive_path,
            "sha256": digest,
            "size": size,
        }
    doc: dict[str, object] = {
        "schema_version": 1,
        "build_recipe": builder.DATA_MANIFEST_RECIPES[engine],
        "assets": entries,
    }
    manifest_path = root / f"{engine}-data-manifest.json"
    manifest_path.write_text(json.dumps(doc), encoding="utf-8")
    return manifest_path, specs, archives


def _write_manifest(root: Path, name: str, doc: object) -> Path:
    path = root / name
    path.write_text(json.dumps(doc), encoding="utf-8")
    return path



class _FakeGH:
    """Offline stand-in for the gh CLI used by publish_catalog tests."""

    def __init__(
        self,
        repo: str,
        tag: str,
        existing: dict[str, dict[str, object]] | None,
        *,
        downloads: dict[str, bytes] | None = None,
    ) -> None:
        self.repo = repo
        self.tag = tag
        self.release_exists = existing is not None
        self.existing: dict[str, dict[str, object]] = dict(existing or {})
        self.downloads = downloads or {}
        self.calls: list[list[str]] = []
        self.next_id = 100

    @staticmethod
    def _cp(args: list[str], code: int = 0, out: str = "", err: str = "") -> subprocess.CompletedProcess[str]:
        return subprocess.CompletedProcess(["gh", *args], code, out, err)

    def __call__(self, args: list[str]) -> subprocess.CompletedProcess[str]:
        self.calls.append(list(args))
        if args[:2] == ["api", f"repos/{self.repo}/releases/tags/{self.tag}"]:
            if not self.release_exists:
                return self._cp(args, 1, err="gh: Not Found (HTTP 404)")
            return self._cp(args, out=json.dumps({"id": 42}))
        if args[0] == "api" and args[1].startswith(
            f"repos/{self.repo}/releases/42/assets"
        ):
            assets = [
                self.existing[name] for name in sorted(self.existing)
            ]
            return self._cp(args, out=json.dumps(assets))
        if args[:2] == ["release", "create"]:
            if self.release_exists:
                return self._cp(args, 1, err="release already exists")
            self.release_exists = True
            self.existing = {}
            return self._cp(args)
        if args[:2] == ["release", "upload"]:
            clobber = "--clobber" in args
            paths = [
                Path(value)
                for value in args[5:]
                if value != "--clobber"
            ]
            for path in paths:
                if path.name in self.existing and not clobber:
                    return self._cp(args, 1, err=f"asset {path.name} exists")
            for path in paths:
                data = path.read_bytes()
                self.next_id += 1
                self.existing[path.name] = {
                    "name": path.name,
                    "size": len(data),
                    "digest": "sha256:" + hashlib.sha256(data).hexdigest(),
                    "id": self.next_id,
                }
            return self._cp(args)
        if args[:2] == ["release", "download"]:
            name = args[args.index("--pattern") + 1]
            target = Path(args[args.index("--dir") + 1]) / name
            if name not in self.downloads:
                return self._cp(args, 1, err=f"cannot download {name}")
            target.write_bytes(self.downloads[name])
            return self._cp(args)
        raise AssertionError(f"unexpected gh call: {args}")


def _completed_process(args: list[str], code: int = 0, out: str = "", err: str = "") -> subprocess.CompletedProcess[str]:
    return subprocess.CompletedProcess(["gh", *args], code, out, err)


def _publish_fixture(root: Path) -> tuple[list[Path], str]:
    """Create a valid signed schema-2 catalog file set plus SHA256SUMS."""
    manifest_path, _, _ = _write_data_fixture(root, "espeak")
    specs = builder.load_data_manifest(manifest_path, "espeak")
    catalog = _catalog_for("espeak", specs)
    common.validate_catalog(catalog)
    index_bytes = common.canonical_json(catalog)
    sig_bytes = json.dumps(
        {
            "key_id": common.DEFAULT_KEY_ID,
            "sig": base64.b64encode(b"0" * 64).decode("ascii"),
        },
        sort_keys=True,
        separators=(",", ":"),
    ).encode("ascii")
    archive = root / "espeak-1.0.0-linux-amd64.tar.gz"
    archive.write_bytes(b"bundle-archive-bytes")
    sidecar = root / "espeak-1.0.0-linux-amd64.tar.gz.sha256"
    sidecar.write_text(
        f"{hashlib.sha256(archive.read_bytes()).hexdigest()}  {archive.name}\n",
        encoding="ascii",
    )
    index_path = root / builder.INDEX_FILENAME
    index_path.write_bytes(index_bytes)
    sig_path = root / builder.INDEX_SIG_FILENAME
    sig_path.write_bytes(sig_bytes)
    payload = [archive, sidecar, index_path, sig_path]
    lines = [
        f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.name}"
        for path in sorted(payload, key=lambda item: item.name)
    ]
    sums = root / "SHA256SUMS"
    sums.write_text("\n".join(lines) + "\n", encoding="ascii")
    payload.append(sums)
    public_key = base64.b64encode(b"k" * 32).decode("ascii")
    return payload, public_key


def _existing_from_paths(paths: list[Path]) -> dict[str, dict[str, object]]:
    return {
        path.name: {
            "name": path.name,
            "size": path.stat().st_size,
            "digest": "sha256:" + hashlib.sha256(path.read_bytes()).hexdigest(),
            "id": 1,
        }
        for path in paths
    }

class RhvoiceMetadataTest(unittest.TestCase):
    def test_schema2_manifest_requirements_and_runtime_config(self) -> None:
        manifest = _manifest("rhvoice")
        common.validate_manifest(manifest)
        self.assertEqual(manifest["schema_version"], 2)
        self.assertNotIn("config_schema", manifest)
        runtime_config = manifest["runtime_config"]
        keys = [field["key"] for field in runtime_config["fields"]]
        self.assertEqual(
            keys,
            ["data_path", "default_voice", "default_language", "punctuation", "capitals"],
        )
        for field in runtime_config["fields"]:
            self.assertNotIn("default", field)
        reqs = {req["id"]: req for req in manifest["runtime"]["requirements"]}
        self.assertEqual(set(reqs), {"rhvoice_library", "rhvoice_data"})
        library = reqs["rhvoice_library"]
        self.assertEqual(library["kind"], "library")
        self.assertEqual(library["soname"], "libRHVoice.so.5")
        data = reqs["rhvoice_data"]
        self.assertEqual(data["kind"], "voice_data")
        self.assertEqual(data["config_key"], "data_path")
        self.assertEqual(data["default"], "/usr/share/RHVoice")
        self.assertEqual(data["provided_by"], ["system", "user", "catalog"])
        self.assertEqual(data["optional"], False)

    def test_asset_kinds_bindings_layouts_options_and_seeds(self) -> None:
        manifest = _manifest("rhvoice")
        assets = manifest["assets"]
        self.assertEqual(assets["contract_version"], 1)
        self.assertEqual(set(assets["kinds"]), {"language", "voice"})
        for kind in ("language", "voice"):
            spec = assets["kinds"][kind]
            self.assertEqual(spec["class"], "data")
            self.assertEqual(
                spec["binding"],
                {
                    "requirement": "rhvoice_data",
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "relative",
                },
            )
            self.assertEqual(spec["layout"]["validator"], "rhvoice_data")
        language = assets["kinds"]["language"]
        self.assertNotIn("install_options", language)
        self.assertNotIn("seeds", language)
        self.assertEqual(
            set(language["layout"]["required"]),
            {
                "language.info",
                "phonemes.xml",
                "labelling.xml",
                "phrasing.dt",
                "pitch-mod.dt",
                "*.fst",
            },
        )
        self.assertEqual(
            set(language["layout"]["forbidden"]),
            {"voice.info", "voice.params", "16000/", "24000/"},
        )
        voice = assets["kinds"]["voice"]
        self.assertEqual(voice["layout"]["required"], ["voice.info", "voice.params"])
        self.assertEqual(
            set(voice["layout"]["forbidden"]),
            {"language.info", "phonemes.xml", "*.fst"},
        )
        options = voice["install_options"]
        self.assertFalse(options["additionalProperties"])
        self.assertEqual(
            options["properties"],
            {"initial_default": {"type": "bool", "default": True}},
        )
        self.assertEqual(
            voice["seeds"],
            [
                {
                    "runtime_key": "default_voice",
                    "value_from": "asset.voice",
                    "only_if_option": "initial_default",
                },
                {
                    "runtime_key": "default_language",
                    "value_from": "asset.language",
                    "only_if_option": "initial_default",
                },
            ],
        )

    def test_descriptors_url_base_artifacts_and_licenses(self) -> None:
        templates = metadata.asset_templates("rhvoice")
        self.assertEqual(len(templates), 19)
        ids = [asset["id"] for asset in templates]
        self.assertEqual(len(set(ids)), 19)
        self.assertEqual(ids[0], "rhvoice-lang-ru")
        self.assertEqual(
            ids[1:], [f"rhvoice-voice-{slug}" for slug, _ in metadata.RHVOICE_RUSSIAN_VOICES]
        )
        specs = {
            asset["id"]: {
                "id": asset["id"],
                "asset_version": asset["asset_version"],
                "sha256": f"{idx + 1:064x}",
                "size": 500 + idx,
            }
            for idx, asset in enumerate(templates)
        }
        assets = metadata.plugin_assets(
            "rhvoice",
            url_base="https://cdn.example.invalid/catalog/",
            artifact_specs=specs,
        )
        self.assertEqual(len(assets), 19)
        for asset in assets:
            common.validate_asset_descriptor(asset, "rhvoice asset")
            spec = specs[asset["id"]]
            self.assertEqual(
                asset["install_path"],
                "languages/Russian"
                if asset["kind"] == "language"
                else f"voices/{asset['id'].removeprefix('rhvoice-voice-')}",
            )
            art = asset["artifacts"][0]
            archive = metadata.data_archive_name(asset["id"], asset["asset_version"])
            self.assertEqual(art["url"], f"https://cdn.example.invalid/catalog/{archive}")
            self.assertEqual(art["sha256"], spec["sha256"])
            self.assertEqual(art["size"], spec["size"])
            self.assertEqual(art["variant"], "data")
            self.assertEqual(art["os"], "any")
            self.assertEqual(art["arch"], "any")
            self.assertEqual(art["format"], "tar.gz")
            self.assertEqual(art["host_requirements"], {"os": "any", "arch": "any"})
        language, *voices = assets
        self.assertEqual(language["id"], "rhvoice-lang-ru")
        self.assertEqual(language["kind"], "language")
        self.assertEqual(language["language"], "ru")
        self.assertEqual(language["install_path"], "languages/Russian")
        self.assertEqual(language["requires"], [])
        self.assertTrue(language["recommended"])
        self.assertNotIn("voice", language)
        self.assertEqual(language["license_class"], "unknown")
        profiles = {asset["voice"]: asset["id"] for asset in voices}
        self.assertEqual(
            profiles,
            {
                profile: f"rhvoice-voice-{slug}"
                for slug, profile in metadata.RHVOICE_RUSSIAN_VOICES
            },
        )
        recommended = [asset["id"] for asset in voices if asset["recommended"]]
        self.assertEqual(recommended, ["rhvoice-voice-irina"])
        irina = next(asset for asset in voices if asset["id"] == "rhvoice-voice-irina")
        self.assertEqual(irina["license"], "CC-BY-NC-ND-4.0")
        self.assertEqual(irina["license_class"], "nonfree")
        self.assertEqual(irina["license_url"], "https://creativecommons.org/licenses/by-nc-nd/4.0/")
        for voice in voices:
            self.assertEqual(voice["requires"], ["rhvoice-lang-ru"])
            self.assertEqual(voice["language"], "ru")
            self.assertTrue(voice["install_path"].startswith("voices/"))
            if voice["id"] != "rhvoice-voice-irina":
                self.assertEqual(voice["license_class"], "unknown")
                self.assertEqual(voice["recommended"], False)
        # The default URL base (trailing slash) is normalized.
        default_assets = metadata.plugin_assets("rhvoice", artifact_specs=specs)
        self.assertTrue(
            default_assets[0]["artifacts"][0]["url"].startswith(
                common.DEFAULT_URL_BASE.rstrip("/") + "/"
            )
        )
        self.assertNotIn("//rhvoice-lang-ru", default_assets[0]["artifacts"][0]["url"])

    def test_artifact_spec_validation_errors(self) -> None:
        templates = metadata.asset_templates("rhvoice")
        valid = {
            asset["id"]: {
                "id": asset["id"],
                "sha256": "a" * 64,
                "size": 10,
            }
            for asset in templates
        }
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=None)
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs={})
        extra = dict(valid)
        extra["extra-asset"] = {"sha256": "a" * 64, "size": 10}
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=extra)
        missing = dict(valid)
        missing.pop("rhvoice-voice-irina")
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=missing)
        duplicate_list = [dict(valid["rhvoice-lang-ru"]), dict(valid["rhvoice-lang-ru"])]
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=duplicate_list)
        bad_sha = copy.deepcopy(valid)
        bad_sha["rhvoice-lang-ru"]["sha256"] = "Z" * 64
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=bad_sha)
        bad_size = copy.deepcopy(valid)
        bad_size["rhvoice-lang-ru"]["size"] = 0
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=bad_size)
        bad_archive = copy.deepcopy(valid)
        bad_archive["rhvoice-lang-ru"]["archive_name"] = "other.tar.gz"
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=bad_archive)
        bad_license = copy.deepcopy(valid)
        bad_license["rhvoice-lang-ru"]["license_class"] = "proprietary"
        with self.assertRaises(common.CatalogError):
            metadata.plugin_assets("rhvoice", artifact_specs=bad_license)

    def test_requires_graph_and_manifest_cross_check(self) -> None:
        manifest = _manifest("rhvoice")
        specs = {
            asset["id"]: {
                "id": asset["id"],
                "sha256": "b" * 64,
                "size": 100,
            }
            for asset in metadata.asset_templates("rhvoice")
        }
        descriptors = metadata.plugin_assets("rhvoice", artifact_specs=specs)
        common.validate_plugin_assets_against_manifest(descriptors, manifest, "rhvoice")
        catalog = _catalog_for("rhvoice", specs)
        common.validate_catalog(catalog)

        def mutate_voice(cat: dict[str, object], requires: list[str]) -> None:
            voice = next(
                asset
                for asset in cat["plugins"]["rhvoice"]["assets"]
                if asset["id"] == "rhvoice-voice-irina"
            )
            voice["requires"] = requires

        for requires in (
            ["missing-asset"],
            ["rhvoice-voice-irina"],
            ["rhvoice-lang-ru@bad range"],
        ):
            bad = copy.deepcopy(catalog)
            mutate_voice(bad, requires)
            with self.assertRaises(common.CatalogError):
                common.validate_catalog(bad)
        # A version-qualified requirement is accepted when the target exists.
        good = copy.deepcopy(catalog)
        mutate_voice(good, ["rhvoice-lang-ru@>=1.0.0"])
        common.validate_catalog(good)
        # Remove the language descriptor while voices still require it.
        removed = copy.deepcopy(catalog)
        removed["plugins"]["rhvoice"]["assets"] = [
            asset
            for asset in removed["plugins"]["rhvoice"]["assets"]
            if asset["id"] != "rhvoice-lang-ru"
        ]
        with self.assertRaises(common.CatalogError):
            common.validate_catalog(removed)
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(
                removed["plugins"]["rhvoice"]["assets"], manifest, "rhvoice"
            )
        # Target exists in the catalog but is not applicable to this version.
        inapplicable = copy.deepcopy(descriptors)
        language = next(a for a in inapplicable if a["id"] == "rhvoice-lang-ru")
        language["requires_plugin"] = ">=9.0.0 <10.0.0"
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(inapplicable, manifest, "rhvoice")
        # Self-requiring language asset.
        self_req = copy.deepcopy(descriptors)
        self_req[0]["requires"] = ["rhvoice-lang-ru"]
        with self.assertRaises(common.CatalogError):
            common.validate_plugin_assets_against_manifest(self_req, manifest, "rhvoice")

    def test_seed_and_option_validation(self) -> None:
        base = _manifest("rhvoice")
        # Default false is valid for a boolean option.
        manifest = copy.deepcopy(base)
        manifest["assets"]["kinds"]["voice"]["install_options"]["properties"][
            "initial_default"
        ]["default"] = False
        common.validate_manifest(manifest)
        # only_if_value false is valid.
        manifest = copy.deepcopy(base)
        manifest["assets"]["kinds"]["voice"]["seeds"][0]["only_if_value"] = False
        common.validate_manifest(manifest)
        for mutate in [
            lambda m: m["assets"]["kinds"]["voice"]["seeds"][0].__setitem__(
                "only_if_option", "missing_option"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["seeds"][0].__setitem__(
                "value_from", "asset.default_voice"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["seeds"][0].__setitem__(
                "runtime_key", "missing_key"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["seeds"][1].__setitem__(
                "runtime_key", "default_voice"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["seeds"][0].__setitem__(
                "only_if_value", "yes"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["install_options"]["properties"][
                "initial_default"
            ].__setitem__("default", "yes"),
        ]:
            broken = copy.deepcopy(base)
            mutate(broken)
            with self.assertRaises(common.CatalogError):
                common.validate_manifest(broken)

    def test_engine_data_binding_and_layout_validation_errors(self) -> None:
        base = _manifest("rhvoice")
        mutations = [
            # voice_data requirement rules
            lambda m: m["runtime"]["requirements"][1].pop("config_key"),
            lambda m: m["runtime"]["requirements"][1].__setitem__("default", []),
            lambda m: m["runtime"]["requirements"][1].__setitem__("kind", "library"),
            lambda m: m["runtime"]["requirements"][1].__setitem__(
                "provided_by", ["system", "user"]
            ),
            lambda m: m["runtime"]["requirements"][1].__setitem__(
                "config_key", "other_key"
            ),
            # binding rules
            lambda m: m["assets"]["kinds"]["voice"]["binding"].__setitem__(
                "requirement", "missing_req"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["binding"].__setitem__(
                "root", "requirement"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["binding"].__setitem__(
                "path_policy", "component"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["binding"].__setitem__(
                "runtime_key", "not_in_config"
            ),
            # layout rules
            lambda m: m["assets"]["kinds"]["voice"]["layout"].__setitem__(
                "validator", "unknown_validator"
            ),
            lambda m: m["assets"]["kinds"]["voice"]["layout"].__setitem__(
                "required", []
            ),
            lambda m: m["assets"]["kinds"]["voice"]["layout"].__setitem__(
                "forbidden", []
            ),
            # generic_tree cannot bind engine_data
            lambda m: m["assets"]["kinds"]["voice"].__setitem__(
                "layout",
                {
                    "validator": "generic_tree",
                    "required": ["voice.info"],
                    "forbidden": ["language.info"],
                },
            ),
        ]
        for mutate in mutations:
            broken = copy.deepcopy(base)
            mutate(broken)
            with self.assertRaises(common.CatalogError):
                common.validate_manifest(broken)

    def test_layout_pins_refine_only(self) -> None:
        manifest = _manifest("rhvoice")
        specs = {
            asset["id"]: {"id": asset["id"], "sha256": "c" * 64, "size": 100}
            for asset in metadata.asset_templates("rhvoice")
        }
        descriptors = metadata.plugin_assets("rhvoice", artifact_specs=specs)
        descriptors[1]["artifacts"][0]["layout"] = "rhvoice_data"
        common.validate_plugin_assets_against_manifest(descriptors, manifest, "rhvoice")
        refined = copy.deepcopy(descriptors)
        refined[1]["artifacts"][0]["layout"] = {
            "validator": "rhvoice_data",
            "required": ["voice.info", "voice.params", "extra.txt"],
            "forbidden": ["language.info", "phonemes.xml", "*.fst"],
        }
        common.validate_plugin_assets_against_manifest(refined, manifest, "rhvoice")
        for mutate in [
            lambda d: d[1]["artifacts"][0]["layout"].__setitem__(
                "validator", "generic_tree"
            ),
            lambda d: d[1]["artifacts"][0]["layout"].__setitem__(
                "required", ["voice.info"]
            ),
            lambda d: d[1]["artifacts"][0]["layout"]["forbidden"].append("extra/"),
        ]:
            broken = copy.deepcopy(refined)
            mutate(broken)
            with self.assertRaises(common.CatalogError):
                common.validate_plugin_assets_against_manifest(broken, manifest, "rhvoice")
        # A pin may narrow required patterns to the manifest-signed subset.
        narrowed = copy.deepcopy(refined)
        narrowed[1]["artifacts"][0]["layout"]["required"] = ["voice.info", "voice.params"]
        common.validate_plugin_assets_against_manifest(narrowed, manifest, "rhvoice")


class EspeakMetadataTest(unittest.TestCase):
    def test_schema2_manifest_config_requirements_and_assets(self) -> None:
        manifest = _manifest("espeak")
        common.validate_manifest(manifest)
        self.assertEqual(manifest["schema_version"], 2)
        self.assertNotIn("config_schema", manifest)
        self.assertEqual(len(manifest["runtime_config"]["fields"]), 13)
        fields = {field["key"]: field for field in manifest["runtime_config"]["fields"]}
        self.assertEqual(fields["voice_data_path"]["type"], "path")
        self.assertEqual(fields["voice_data_path"].get("default"), "")
        self.assertEqual(fields["default_voice"].get("default"), "default")
        self.assertEqual(fields["default_language"].get("default"), "en")
        self.assertEqual(manifest["voices"], {"mode": "dynamic"})
        reqs = {req["id"]: req for req in manifest["runtime"]["requirements"]}
        self.assertEqual(set(reqs), {"libespeak", "espeak_data"})
        self.assertEqual(reqs["libespeak"]["kind"], "library")
        self.assertEqual(reqs["libespeak"]["soname"], "libespeak.so.1")
        data = reqs["espeak_data"]
        self.assertEqual(data["kind"], "voice_data")
        self.assertEqual(data["config_key"], "voice_data_path")
        self.assertEqual(data["default"], "")
        self.assertEqual(data["provided_by"], ["system", "user", "catalog"])
        kinds = manifest["assets"]["kinds"]
        self.assertEqual(set(kinds), {"data"})
        spec = kinds["data"]
        self.assertEqual(spec["class"], "data")
        self.assertEqual(
            spec["binding"],
            {
                "requirement": "espeak_data",
                "runtime_key": "voice_data_path",
                "root": "engine_data",
                "path_policy": "component",
            },
        )
        self.assertEqual(spec["layout"]["validator"], "espeak_data")
        self.assertEqual(
            set(spec["layout"]["required"]),
            {
                "phondata",
                "phonindex",
                "phontab",
                "phondata-manifest",
                "intonations",
                "*_dict",
                "voices/",
            },
        )
        self.assertEqual(spec["layout"]["forbidden"], ["espeak-ng-data/"])
        self.assertNotIn("seeds", spec)

    def test_espeak_descriptor_urls_and_validation(self) -> None:
        templates = metadata.asset_templates("espeak")
        self.assertEqual(len(templates), 1)
        template = templates[0]
        self.assertEqual(template["id"], "espeak-data")
        self.assertEqual(template["kind"], "data")
        self.assertEqual(template["install_path"], "espeak-data")
        self.assertEqual(template["build_recipe"], "espeak-classic-data-build-v1")
        self.assertEqual(template["source_revision"], "1.48.04")
        self.assertEqual(template["source_url"], "https://tracker.debian.org/pkg/espeak")
        self.assertEqual(template["license"], "GPL-3.0-or-later")
        self.assertEqual(template["license_class"], "free")
        self.assertTrue(template["recommended"])
        specs = {
            "espeak-data": {
                "id": "espeak-data",
                "sha256": "d" * 64,
                "size": 4096,
            }
        }
        assets = metadata.plugin_assets(
            "espeak", url_base="https://mirror.example.invalid/catalog/", artifact_specs=specs
        )
        self.assertEqual(len(assets), 1)
        asset = assets[0]
        common.validate_asset_descriptor(asset, "espeak asset")
        self.assertEqual(
            asset["artifacts"],
            [
                {
                    "variant": "data",
                    "os": "any",
                    "arch": "any",
                    "url": "https://mirror.example.invalid/catalog/espeak-data-1.0.0.tar.gz",
                    "sha256": "d" * 64,
                    "size": 4096,
                    "format": "tar.gz",
                    "host_requirements": {"os": "any", "arch": "any"},
                }
            ],
        )
        common.validate_plugin_assets_against_manifest(
            assets, _manifest("espeak"), "espeak"
        )
        catalog = _catalog_for("espeak", specs)
        common.validate_catalog(catalog)
        self.assertEqual(
            catalog["plugins"]["espeak"]["assets"][0]["artifacts"][0]["url"],
            "https://example.com/plugin-catalog/espeak-data-1.0.0.tar.gz",
        )
        # Check catalog-level graph/unknown validation still catches bad data.
        broken = copy.deepcopy(catalog)
        broken["plugins"]["espeak"]["assets"][0]["kind"] = "Unknown Kind"
        with self.assertRaises(common.CatalogError):
            common.validate_catalog(broken)

    def test_espeak_layout_pins_and_data_artifact_requirements(self) -> None:
        specs = {
            "espeak-data": {"id": "espeak-data", "sha256": "e" * 64, "size": 100}
        }
        assets = metadata.plugin_assets("espeak", artifact_specs=specs)
        manifest = _manifest("espeak")
        pinned = copy.deepcopy(assets)
        pinned[0]["artifacts"][0]["layout"] = "espeak_data"
        common.validate_plugin_assets_against_manifest(pinned, manifest, "espeak")
        refined = copy.deepcopy(assets)
        refined[0]["artifacts"][0]["layout"] = {
            "validator": "espeak_data",
            "required": [
                "phondata",
                "phonindex",
                "phontab",
                "phondata-manifest",
                "intonations",
                "*_dict",
                "voices/",
                "extra.txt",
            ],
            "forbidden": ["espeak-ng-data/"],
        }
        common.validate_plugin_assets_against_manifest(refined, manifest, "espeak")
        for mutate in [
            lambda a: a[0]["artifacts"][0].pop("host_requirements"),
            lambda a: a[0]["artifacts"][0].__setitem__(
                "host_requirements", {"os": "linux", "arch": "amd64"}
            ),
            lambda a: a[0]["artifacts"][0].__setitem__(
                "host_requirements", {"os": "any", "arch": "any", "kernel_min": "6.0"}
            ),
            lambda a: a[0]["artifacts"][0].__setitem__("variant", ""),
            lambda a: a[0]["artifacts"][0].__setitem__("os", "linux"),
            lambda a: a[0]["artifacts"][0].__setitem__("arch", "amd64"),
            lambda a: a[0]["artifacts"][0].__setitem__("format", "tar.bz2"),
            lambda a: a[0]["artifacts"][0].__setitem__("url", "http://example.com/x.tar.gz"),
            lambda a: a[0]["artifacts"][0].__setitem__("sha256", "nope"),
            lambda a: a[0]["artifacts"][0].__setitem__("size", 0),
            lambda a: a[0]["artifacts"][0].__setitem__("size", True),
            lambda a: a[0]["artifacts"][0].__setitem__("size", common.MAX_MODEL_ARCHIVE_SIZE + 1),
            lambda a: a[0]["artifacts"].append(copy.deepcopy(a[0]["artifacts"][0])),
            lambda a: a[0].pop("description"),
            lambda a: a[0].__setitem__("license_class", "bad"),
            lambda a: a[0].__setitem__("requires", ["bad ref!"]),
            lambda a: a[0].__setitem__("install_path", "/absolute/path"),
            lambda a: a[0].__setitem__("install_path", "data/../escape"),
        ]:
            broken = copy.deepcopy(assets)
            mutate(broken)
            with self.assertRaises(common.CatalogError):
                common.validate_asset_descriptor(broken[0], "espeak asset")
        # Validator layout restrictions in the manifest.
        for mutate in [
            lambda m: m["assets"]["kinds"]["data"]["layout"]["required"].remove("phondata"),
            lambda m: m["assets"]["kinds"]["data"]["layout"].__setitem__("forbidden", []),
            lambda m: m["assets"]["kinds"]["data"]["binding"].__setitem__(
                "path_policy", "relative"
            ),
            lambda m: m["assets"]["kinds"]["data"]["binding"].__setitem__(
                "root", "requirement"
            ),
            lambda m: m["runtime"]["requirements"][1].__setitem__(
                "config_key", "data_path"
            ),
        ]:
            broken = copy.deepcopy(manifest)
            mutate(broken)
            with self.assertRaises(common.CatalogError):
                common.validate_manifest(broken)

    def test_espeak_ng_does_not_own_classic_data(self) -> None:
        espeak_ng_path = REPO_ROOT / "packaging/metadata/espeak-ng/plugin.json"
        doc = json.loads(espeak_ng_path.read_text(encoding="utf-8"))
        self.assertEqual(doc["schema_version"], 1)
        self.assertEqual(doc["engine"], "espeak-ng")
        self.assertNotIn("assets", doc)
        self.assertNotIn("runtime_config", doc)
        reqs = doc.get("runtime", {}).get("requirements", [])
        self.assertTrue(reqs)
        for req in reqs:
            self.assertNotEqual(req.get("id"), "espeak_data")
            self.assertNotEqual(req.get("id"), "espeak-data")
            self.assertNotEqual(req.get("kind"), "voice_data")
        self.assertEqual(metadata.asset_template_ids("espeak-ng"), [])
        self.assertNotIn("espeak-ng", metadata.PLUGIN_ASSETS)
        classic_owners = [
            engine
            for engine in ("rhvoice", "piper", "espeak", "newfon")
            if "espeak-data" in metadata.asset_template_ids(engine)
        ]
        self.assertEqual(classic_owners, ["espeak"])
        for engine in ("rhvoice", "espeak"):
            assets = metadata.asset_templates(engine)
            ids = [asset["id"] for asset in assets]
            self.assertEqual(len(ids), len(set(ids)))

    def test_wrapper_centralization_and_schema2_bundle(self) -> None:
        self.assertEqual(wrapper.classic_config_schema(), metadata.config_schema("espeak"))
        with tempfile.TemporaryDirectory(prefix="voicego-wrapper-test-") as raw:
            tmp = Path(raw)
            repo = tmp / "repo"
            repo.mkdir()
            bundle = tmp / "legacy"
            bundle.mkdir()
            files: dict[str, tuple[bytes, str]] = {
                "voicego-engine-espeak": (b"#!/bin/sh\nexit 0\n", "0755"),
                "espeak.example.toml": (b"# classic template\n", "0644"),
                "espeak-LICENSE.txt": (b"GPLv3 text\n", "0644"),
            }
            manifest_files: dict[str, object] = {}
            for name, (content, mode) in files.items():
                path = bundle / name
                path.write_bytes(content)
                path.chmod(0o755 if mode == "0755" else 0o644)
                manifest_files[name] = {
                    "sha256": hashlib.sha256(content).hexdigest(),
                    "mode": mode,
                }
            (bundle / "manifest.json").write_text(
                json.dumps(
                    {
                        "schema_version": 1,
                        "engine": "espeak",
                        "plugin_version": "1.0.0",
                        "files": manifest_files,
                    }
                ),
                encoding="utf-8",
            )
            out_dir = tmp / "out"
            argv = [
                "build_espeak_plugin_bundle.py",
                "--repo",
                str(repo),
                "--input-dir",
                str(bundle),
                "--out-dir",
                str(out_dir),
                "--arch",
                "amd64",
                "--revision",
                "testrev",
                "--allow-unsigned",
            ]
            with mock.patch.object(sys, "argv", argv):
                self.assertEqual(wrapper.main(), 0)
            archive = out_dir / "espeak-1.0.0-linux-amd64.tar.gz"
            self.assertTrue(archive.is_file())
            archive_data, archive_modes = common.read_archive(archive)
            self.assertIn("plugin.json", archive_data)
            self.assertNotIn("plugin.json.sig", archive_data)
            self.assertEqual(archive_modes["voicego-engine-espeak"], 0o755)
            manifest = json.loads(archive_data["plugin.json"].decode("utf-8"))
            common.validate_manifest(manifest)
            self.assertEqual(manifest["schema_version"], 2)
            self.assertEqual(manifest["runtime_config"], metadata.config_schema("espeak"))
            self.assertEqual(manifest["assets"], metadata.ASSET_KINDS["espeak"])
            self.assertEqual(
                [req["id"] for req in manifest["runtime"]["requirements"]],
                ["libespeak", "espeak_data"],
            )


class DataManifestLoaderTest(unittest.TestCase):
    def test_loads_sibling_stream_c_manifests(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-data-test-") as raw:
            root = Path(raw)
            for engine in ("rhvoice", "espeak"):
                manifest_path, expected, archives = _write_data_fixture(root, engine)
                specs = builder.load_data_manifest(manifest_path, engine)
                self.assertEqual(set(specs), set(expected))
                for asset_id, expected_spec in expected.items():
                    spec = specs[asset_id]
                    self.assertEqual(spec["sha256"], expected_spec["sha256"])
                    self.assertEqual(spec["size"], expected_spec["size"])
                    self.assertEqual(spec["archive_name"], expected_spec["archive_name"])
                    self.assertEqual(spec["staged_path"], archives[asset_id].resolve())
                # Re-materialized descriptors carry the loaded hashes.
                assets = metadata.plugin_assets(
                    engine,
                    url_base="https://mirror.example.invalid/",
                    artifact_specs=specs,
                )
                self.assertEqual(len(assets), len(expected))
                for asset in assets:
                    spec = specs[asset["id"]]
                    art = asset["artifacts"][0]
                    self.assertEqual(art["sha256"], spec["sha256"])
                    self.assertEqual(art["size"], spec["size"])

    def test_explicit_path_and_metadata_overrides(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-data-test-") as raw:
            root = Path(raw)
            nested_dir = root / "nested"
            nested_dir.mkdir()
            manifest_path, expected, archives = _write_data_fixture(root, "espeak")
            doc = json.loads(manifest_path.read_text(encoding="utf-8"))
            entry = doc["assets"][0]
            moved = nested_dir / entry["archive"]
            archives["espeak-data"].rename(moved)
            entry["path"] = "nested/" + entry["archive"]
            entry.pop("archive")
            entry["metadata"] = {
                "license": "Public domain",
                "license_url": "https://example.com/license",
                "license_class": "free",
                "display_name": "Custom classic data",
                "description": "Custom fixture description",
            }
            entry["display_name"] = "Top-level display"
            new_manifest = _write_manifest(root, "espeak-override.json", doc)
            specs = builder.load_data_manifest(new_manifest, "espeak")
            spec = specs["espeak-data"]
            self.assertEqual(spec["staged_path"], moved.resolve())
            self.assertEqual(spec["license"], "Public domain")
            self.assertEqual(spec["display_name"], "Top-level display")
            assets = metadata.plugin_assets(
                "espeak", url_base="https://mirror.example.invalid", artifact_specs=specs
            )
            self.assertEqual(assets[0]["license"], "Public domain")
            self.assertEqual(assets[0]["license_class"], "free")
            self.assertEqual(assets[0]["display_name"], "Top-level display")
            self.assertEqual(assets[0]["description"], "Custom fixture description")
            # An archive name must match the expected deterministic name.
            doc = json.loads(manifest_path.read_text(encoding="utf-8"))
            doc["assets"][0]["archive"] = "other.tar.gz"
            bad = _write_manifest(root, "bad-archive.json", doc)
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(bad, "espeak")
            # A relative path without archive is accepted only if named correctly.
            doc = json.loads(manifest_path.read_text(encoding="utf-8"))
            doc["assets"][0]["path"] = "renamed.tar.gz"
            doc["assets"][0].pop("archive")
            bad = _write_manifest(root, "bad-path-name.json", doc)
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(bad, "espeak")

    def test_rejects_data_artifact_mismatches(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-data-test-") as raw:
            root = Path(raw)
            manifest_path, _, archives = _write_data_fixture(root, "espeak")
            original = json.loads(manifest_path.read_text(encoding="utf-8"))
            archive_path = archives["espeak-data"]

            def check(mutator, *, name: str = "manifest.json") -> None:
                doc = copy.deepcopy(original)
                mutator(doc)
                path = _write_manifest(root, name, doc)
                with self.assertRaises(common.CatalogError):
                    builder.load_data_manifest(path, "espeak")

            check(lambda d: d["assets"][0].__setitem__("sha256", "f" * 64))
            check(lambda d: d["assets"][0].__setitem__("size", d["assets"][0]["size"] + 1))
            check(lambda d: d["assets"][0].__setitem__("asset_version", "2.0.0"))
            check(lambda d: d["assets"][0].__setitem__("id", "unknown-data"))
            check(lambda d: d["assets"].append(copy.deepcopy(d["assets"][0])))
            check(lambda d: d["assets"].clear())
            check(lambda d: d.__setitem__("schema_version", 2))
            check(lambda d: d.__setitem__("build_recipe", "other-recipe"))
            check(lambda d: d.__setitem__("engine", "rhvoice"))
            check(lambda d: d["assets"][0].__setitem__("license_class", "proprietary"))
            check(lambda d: d["assets"][0].__setitem__("metadata", "not-an-object"))
            check(lambda d: d["assets"][0].__setitem__("archive", "wrong-archive.tar.gz"))
            for bad_value, key in (("0" * 63, "sha256"), (0, "size"), (True, "size")):
                check(lambda d, k=key, v=bad_value: d["assets"][0].__setitem__(k, v))
            # Missing archive file.
            original_backup = archive_path.read_bytes()
            archive_path.unlink()
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(manifest_path, "espeak")
            archive_path.write_bytes(original_backup)
            # Symlink archive must never be accepted.
            link = root / "link.tar.gz"
            target = root / "target.bin"
            target.write_bytes(original_backup)
            link.symlink_to(target)
            doc = copy.deepcopy(original)
            doc["assets"][0]["path"] = "link.tar.gz"
            doc["assets"][0].pop("archive")
            symlink_manifest = _write_manifest(root, "symlink.json", doc)
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(symlink_manifest, "espeak")
            # Invalid JSON and non-object manifests.
            bad_json = root / "bad.json"
            bad_json.write_text("{", encoding="utf-8")
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(bad_json, "espeak")
            list_manifest = _write_manifest(root, "list.json", [])
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(list_manifest, "espeak")
            # Path variant with missing declared path fails.
            doc = copy.deepcopy(original)
            doc["assets"][0]["path"] = "missing.tar.gz"
            doc["assets"][0].pop("archive")
            missing_manifest = _write_manifest(root, "missing.json", doc)
            with self.assertRaises(common.CatalogError):
                builder.load_data_manifest(missing_manifest, "espeak")

    def test_parse_data_manifests_cli_format(self) -> None:
        parsed = builder.parse_data_manifests(["rhvoice=/tmp/a.json", "espeak=/tmp/b.json"])
        self.assertEqual(parsed, {"rhvoice": Path("/tmp/a.json"), "espeak": Path("/tmp/b.json")})
        for values in (
            ["rhvoice"],
            ["piper=/tmp/a.json"],
            ["rhvoice=/tmp/a.json", "rhvoice=/tmp/b.json"],
            ["rhvoice="],
        ):
            with self.assertRaises(SystemExit) as ctx:
                builder.parse_data_manifests(values)
            self.assertEqual(ctx.exception.code, 2)


class CatalogAndStagingTest(unittest.TestCase):
    def test_build_catalog_uses_loaded_data_artifact_metadata(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-staging-test-") as raw:
            root = Path(raw)
            manifest_path, expected, _ = _write_data_fixture(root, "rhvoice")
            specs = builder.load_data_manifest(manifest_path, "rhvoice")
            result = _result("rhvoice", data_artifacts=specs)
            catalog = builder.build_catalog_doc(
                [result],
                arch="amd64",
                url_base="https://mirror.example.invalid/catalog/",
                signer=None,
                generated_at=None,
            )
            common.validate_catalog(catalog)
            plugin = catalog["plugins"]["rhvoice"]
            self.assertNotIn("publisher_key", plugin)
            assets = plugin["assets"]
            self.assertEqual(len(assets), 19)
            for asset in assets:
                spec = expected[asset["id"]]
                art = asset["artifacts"][0]
                self.assertEqual(art["sha256"], spec["sha256"])
                self.assertEqual(art["size"], spec["size"])
                self.assertEqual(
                    art["url"],
                    f"https://mirror.example.invalid/catalog/{spec['archive_name']}",
                )
            common.validate_plugin_assets_against_manifest(
                assets, result["manifest"], "rhvoice"
            )
            # Missing specs for a data engine is a hard error.
            with self.assertRaises(common.CatalogError):
                builder.build_catalog_doc(
                    [_result("rhvoice")],
                    arch="amd64",
                    url_base="https://mirror.example.invalid/catalog",
                    signer=None,
                    generated_at=None,
                )
            # Tampering with the staged archive after manifest loading is caught.
            archive = specs["rhvoice-voice-irina"]["staged_path"]
            archive.write_bytes(archive.read_bytes() + b"tamper")
            with self.assertRaises(common.CatalogError):
                builder.build_catalog_doc(
                    [result],
                    arch="amd64",
                    url_base="https://mirror.example.invalid/catalog",
                    signer=None,
                    generated_at=None,
                )

    def test_write_outputs_stages_data_archives_and_sidecars(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-staging-test-") as raw:
            root = Path(raw)
            manifest_path, expected, _ = _write_data_fixture(root, "espeak")
            specs = builder.load_data_manifest(manifest_path, "espeak")
            result = _result("espeak", data_artifacts=specs)
            out_dir = root / "out"
            index_bytes = b'{"schema_version":2}\n'
            final_assets, index_paths = builder.write_outputs(
                out_dir=out_dir,
                results=[result],
                index_bytes=index_bytes,
                index_sig=None,
                force=False,
            )
            self.assertEqual(index_paths, [out_dir / "plugin-index-v2.json"])
            self.assertEqual((out_dir / "plugin-index-v2.json").read_bytes(), index_bytes)
            names = {path.name for path in final_assets}
            self.assertEqual(
                names,
                {
                    "espeak-1.0.0-linux-amd64.tar.gz",
                    "espeak-1.0.0-linux-amd64.tar.gz.sha256",
                    "espeak-data-1.0.0.tar.gz",
                    "espeak-data-1.0.0.tar.gz.sha256",
                },
            )
            dest = out_dir / "espeak-data-1.0.0.tar.gz"
            self.assertEqual(dest.read_bytes(), expected["espeak-data"]["staged_path"].read_bytes())
            self.assertEqual(
                (out_dir / "espeak-data-1.0.0.tar.gz.sha256").read_text(encoding="ascii"),
                f"{expected['espeak-data']['sha256']}  espeak-data-1.0.0.tar.gz\n",
            )
            # Second run with --force keeps identical immutable data files.
            data_stat = dest.stat()
            sidecar = out_dir / "espeak-data-1.0.0.tar.gz.sha256"
            sidecar_stat = sidecar.stat()
            builder.write_outputs(
                out_dir=out_dir,
                results=[result],
                index_bytes=index_bytes,
                index_sig=None,
                force=True,
            )
            self.assertEqual(dest.stat().st_ino, data_stat.st_ino)
            self.assertEqual(sidecar.stat().st_ino, sidecar_stat.st_ino)
            # Existing archive mismatch is refused even with --force.
            dest.write_bytes(b"different")
            with self.assertRaises(common.CatalogError):
                builder.write_outputs(
                    out_dir=out_dir,
                    results=[result],
                    index_bytes=index_bytes,
                    index_sig=None,
                    force=True,
                )
            self.assertEqual(dest.read_bytes(), b"different")
            # Existing sidecar mismatch is refused too.
            dest.write_bytes(expected["espeak-data"]["staged_path"].read_bytes())
            sidecar.write_text("deadbeef  espeak-data-1.0.0.tar.gz\n", encoding="ascii")
            with self.assertRaises(common.CatalogError):
                builder.write_outputs(
                    out_dir=out_dir,
                    results=[result],
                    index_bytes=index_bytes,
                    index_sig=None,
                    force=True,
                )
            # Symlink data destination is refused.
            dest.unlink()
            target = root / "elsewhere.tar.gz"
            target.write_bytes(expected["espeak-data"]["staged_path"].read_bytes())
            dest.symlink_to(target)
            with self.assertRaises(common.CatalogError):
                builder.write_outputs(
                    out_dir=out_dir,
                    results=[result],
                    index_bytes=index_bytes,
                    index_sig=None,
                    force=True,
                )


class AtomicWriteAndPublishTest(unittest.TestCase):
    def test_write_outputs_rehashes_copy_and_cleans_partial_outputs(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-atomic-test-") as raw:
            root = Path(raw)
            manifest_path, _, _ = _write_data_fixture(root, "espeak")
            specs = builder.load_data_manifest(manifest_path, "espeak")
            result = _result("espeak", data_artifacts=specs)
            out_dir = root / "out"

            def tampered_copy(source: Path, temp_path: Path, mode: int) -> tuple[str, int]:
                data = b"tampered-after-copy"
                temp_path.write_bytes(data)
                return hashlib.sha256(data).hexdigest(), len(data)

            with mock.patch.object(builder, "_copy_to_temp_file", side_effect=tampered_copy):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.write_outputs(
                        out_dir=out_dir,
                        results=[result],
                        index_bytes=b'{"schema_version":2}\n',
                        index_sig=None,
                        force=False,
                    )
            self.assertIn("staged copy", str(ctx.exception))
            self.assertEqual(list(out_dir.iterdir()), [])

            # A failure during the rename phase removes already committed new
            # outputs and any remaining temp files.
            real_replace = builder.os.replace
            calls = {"count": 0}

            def failing_replace(src: object, dst: object) -> None:
                calls["count"] += 1
                if calls["count"] == 2:
                    raise OSError("simulated rename failure")
                real_replace(src, dst)

            with mock.patch.object(builder.os, "replace", side_effect=failing_replace):
                with self.assertRaises(common.CatalogError):
                    builder.write_outputs(
                        out_dir=out_dir,
                        results=[result],
                        index_bytes=b'{"schema_version":2}\n',
                        index_sig=None,
                        force=False,
                    )
            self.assertEqual(list(out_dir.iterdir()), [])

            # Existing outputs are untouched when verification fails before any
            # rename.
            out_dir.mkdir(exist_ok=True)
            old_index = out_dir / builder.INDEX_FILENAME
            old_index.write_bytes(b"old-index")
            with mock.patch.object(builder, "_copy_to_temp_file", side_effect=tampered_copy):
                with self.assertRaises(common.CatalogError):
                    builder.write_outputs(
                        out_dir=out_dir,
                        results=[result],
                        index_bytes=b"new-index",
                        index_sig=None,
                        force=True,
                    )
            self.assertEqual(old_index.read_bytes(), b"old-index")
            self.assertEqual([p.name for p in out_dir.iterdir()], [builder.INDEX_FILENAME])

    def test_publish_new_release_uploads_without_clobber(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-publish-test-") as raw:
            paths, public_key = _publish_fixture(Path(raw))
            fake = _FakeGH(builder.DEFAULT_RELEASE_REPO, builder.CATALOG_TAG, None)
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                builder.publish_catalog(
                    release_repo=builder.DEFAULT_RELEASE_REPO,
                    tag=builder.CATALOG_TAG,
                    assets=paths,
                    public_key_b64=public_key,
                )
            uploads = [call for call in fake.calls if call[:2] == ["release", "upload"]]
            self.assertEqual(len(uploads), 1)
            self.assertNotIn("--clobber", uploads[0])
            upload_names = {Path(value).name for value in uploads[0][5:]}
            self.assertEqual(upload_names, {path.name for path in paths})

    def test_publish_existing_identical_assets_is_noop(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-publish-test-") as raw:
            paths, public_key = _publish_fixture(Path(raw))
            fake = _FakeGH(
                builder.DEFAULT_RELEASE_REPO,
                builder.CATALOG_TAG,
                _existing_from_paths(paths),
            )
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                builder.publish_catalog(
                    release_repo=builder.DEFAULT_RELEASE_REPO,
                    tag=builder.CATALOG_TAG,
                    assets=paths,
                    public_key_b64=public_key,
                )
            uploads = [call for call in fake.calls if call[:2] == ["release", "upload"]]
            self.assertEqual(uploads, [])

    def test_publish_refuses_immutable_digest_or_size_mismatch(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-publish-test-") as raw:
            paths, public_key = _publish_fixture(Path(raw))
            existing = _existing_from_paths(paths)
            existing["espeak-1.0.0-linux-amd64.tar.gz"]["digest"] = "sha256:" + "f" * 64
            fake = _FakeGH(
                builder.DEFAULT_RELEASE_REPO, builder.CATALOG_TAG, existing
            )
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths,
                        public_key_b64=public_key,
                    )
            self.assertIn("refusing to overwrite immutable", str(ctx.exception))
            self.assertFalse(
                any(call[:2] == ["release", "upload"] for call in fake.calls)
            )

            existing2 = _existing_from_paths(paths)
            existing2["espeak-1.0.0-linux-amd64.tar.gz"]["size"] += 1
            fake2 = _FakeGH(
                builder.DEFAULT_RELEASE_REPO, builder.CATALOG_TAG, existing2
            )
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake2), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths,
                        public_key_b64=public_key,
                    )
            self.assertIn("refusing to overwrite immutable", str(ctx.exception))
            self.assertFalse(
                any(call[:2] == ["release", "upload"] for call in fake2.calls)
            )

    def test_publish_downloads_when_digest_missing_and_replaces_only_metadata(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-publish-test-") as raw:
            paths, public_key = _publish_fixture(Path(raw))
            archive = next(
                path for path in paths if path.name == "espeak-1.0.0-linux-amd64.tar.gz"
            )
            existing = _existing_from_paths(paths)
            existing[archive.name]["digest"] = None
            # Mutable metadata differs from local; immutable bytes are verified
            # through the download fallback.
            for name in ("plugin-index-v2.json", "plugin-index-v2.json.sig", "SHA256SUMS"):
                existing[name]["digest"] = "sha256:" + "e" * 64
            fake = _FakeGH(
                builder.DEFAULT_RELEASE_REPO,
                builder.CATALOG_TAG,
                existing,
                downloads={archive.name: archive.read_bytes()},
            )
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                builder.publish_catalog(
                    release_repo=builder.DEFAULT_RELEASE_REPO,
                    tag=builder.CATALOG_TAG,
                    assets=paths,
                    public_key_b64=public_key,
                )
            downloads = [call for call in fake.calls if call[:2] == ["release", "download"]]
            self.assertEqual(len(downloads), 1)
            self.assertIn(archive.name, downloads[0])
            uploads = [call for call in fake.calls if call[:2] == ["release", "upload"]]
            self.assertEqual(len(uploads), 1)
            self.assertIn("--clobber", uploads[0])
            clobber_files = [
                Path(value).name
                for value in uploads[0][uploads[0].index("--clobber") + 1 :]
            ]
            self.assertEqual(clobber_files, sorted(builder.PUBLISH_MUTABLE_METADATA))
            self.assertNotIn(archive.name, clobber_files)

    def test_publish_rejects_unverified_or_frozen_metadata(self) -> None:
        with tempfile.TemporaryDirectory(prefix="voicego-publish-test-") as raw:
            root = Path(raw)
            paths, public_key = _publish_fixture(root)
            fake = _FakeGH(builder.DEFAULT_RELEASE_REPO, builder.CATALOG_TAG, {})
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=False):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths,
                        public_key_b64=public_key,
                    )
            self.assertIn("signature verification failed", str(ctx.exception))
            self.assertEqual(fake.calls, [])

            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths,
                        public_key_b64=None,
                    )
            self.assertIn("without a public key", str(ctx.exception))

            sums = root / "SHA256SUMS"
            original_sums = sums.read_text(encoding="ascii")
            sums.write_text(
                "0" * 64 + "  espeak-1.0.0-linux-amd64.tar.gz\n",
                encoding="ascii",
            )
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths,
                        public_key_b64=public_key,
                    )
            self.assertIn("SHA256SUMS", str(ctx.exception))
            sums.write_text(original_sums, encoding="ascii")

            index = root / builder.INDEX_FILENAME
            index.write_bytes(b"{not json")
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake), \
                 mock.patch.object(builder, "verify_ed25519", return_value=True):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths,
                        public_key_b64=public_key,
                    )
            self.assertIn("invalid schema-2 index JSON", str(ctx.exception))

            frozen = root / "plugin-index.json"
            frozen.write_bytes(b"{}")
            with mock.patch.object(builder.shutil, "which", return_value="/usr/bin/gh"), \
                 mock.patch.object(builder, "_run_gh", side_effect=fake):
                with self.assertRaises(common.CatalogError) as ctx:
                    builder.publish_catalog(
                        release_repo=builder.DEFAULT_RELEASE_REPO,
                        tag=builder.CATALOG_TAG,
                        assets=paths + [frozen],
                        public_key_b64=public_key,
                    )
            self.assertIn("frozen schema-1", str(ctx.exception))
            self.assertEqual(fake.calls, [])


if __name__ == "__main__":
    unittest.main()
