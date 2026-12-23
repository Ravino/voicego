#!/usr/bin/env python3
"""W6 catalog metadata for the bundled voicego engines.

Every schema field here mirrors the engine's real configuration parser and the
host's schema-1/schema-2 validation rules (``internal/plugin/metadata.go`` and
``internal/lint/schema.go``).  Keep this module free of engine-specific build
logic; ``build_plugin_catalog.py`` assembles files, signatures and indexes.
"""
from __future__ import annotations

import json
from typing import Any, Optional

from plugin_catalog_common import (
    MIN_VOICEGO,
    PROTOCOL_MAJOR,
    PROTOCOL_MIN_MINOR,
    PUBLISHER,
    SOURCE_URL,
)

ENGINE_ORDER = ("rhvoice", "piper", "newfon")
ENGINE_META: dict[str, dict[str, Any]] = {
    "rhvoice": {
        "display_name": "RHVoice",
        "description": (
            "Optional RHVoice speech engine with Russian and English voices "
            "(system librhvoice and voice data required)."
        ),
        "tags": ["rhvoice", "rhvoice_real"],
        "catalog_tags": ["rhvoice"],
        "group": "main",
    },
    "piper": {
        "display_name": "Piper (sherpa-onnx)",
        "description": (
            "Optional Piper (sherpa-onnx) VITS speech engine with bundled "
            "sherpa-onnx/onnxruntime libraries and user-supplied voice models."
        ),
        "tags": ["piper", "piper_real"],
        "catalog_tags": ["piper"],
        "group": "main",
    },
    "newfon": {
        "display_name": "Newfon",
        "description": (
            "Built-in Newfon Russian speech engine with four voices and "
            "bundled Rulex dictionary and locale data."
        ),
        "tags": ["newfon"],
        "catalog_tags": ["newfon"],
        "group": "main",
    },
}

PIPER_MODELS_URL = "https://github.com/k2-fsa/sherpa-onnx/releases/tag/tts-models"
PIPER_MODELS_DOWNLOAD_URL = (
    "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/"
)
PIPER_MODELS_DEFAULT = "~/.local/share/voicego/models"

# Curated official k2-fsa/sherpa-onnx Piper model bundles (release tag
# ``tts-models``).  Upstream MODEL_CARD files state unknown/upstream license
# terms for these datasets, so the catalog points at the model cards rather
# than inventing an SPDX identifier.  Entries are updated explicitly; models
# are never auto-discovered from upstream.
PIPER_MODEL_ASSETS: list[dict[str, Any]] = [
    {
        "id": "ru_RU-irina-medium",
        "kind": "model",
        "asset_version": "1.0.0",
        "requires_plugin": ">=1.1.0 <2.0.0",
        "min_voicego": MIN_VOICEGO,
        "display_name": "Russian (Irina, medium)",
        "description": (
            "Piper VITS voice model for Russian (Irina, medium quality) from "
            "the k2-fsa/sherpa-onnx tts-models release."
        ),
        "language": "ru-RU",
        "voice": "ru_RU-irina-medium",
        "recommended": True,
        "tags": ["model", "piper", "vits", "ru-RU"],
        "license": "See upstream MODEL_CARD (rhasspy piper-voices; dataset: RHVoice)",
        "license_url": (
            "https://huggingface.co/rhasspy/piper-voices/blob/main/"
            "ru/ru_RU/irina/medium/MODEL_CARD"
        ),
        "license_class": "unknown",
        "source_url": PIPER_MODELS_URL,
        "source_revision": "tts-models",
        "build_recipe": "download-upstream-archive-v1",
        "requires": [],
        "conflicts": [],
        "replaces": [],
        "install_path": "vits-piper-ru_RU-irina-medium",
        "artifacts": [
            {
                "variant": "linux-amd64",
                "os": "linux",
                "arch": "amd64",
                "url": PIPER_MODELS_DOWNLOAD_URL
                + "vits-piper-ru_RU-irina-medium.tar.bz2",
                "sha256": "1fc0f54e5e084fe287c07909f2f6e0ba6d857864cf800e3ab80286a4e8233008",
                "size": 67153308,
                "format": "tar.bz2",
                "host_requirements": {"os": "any", "arch": "any"},
            }
        ],
    },
    {
        "id": "en_US-amy-low",
        "kind": "model",
        "asset_version": "1.0.0",
        "requires_plugin": ">=1.1.0 <2.0.0",
        "min_voicego": MIN_VOICEGO,
        "display_name": "English (Amy, low)",
        "description": (
            "Piper VITS voice model for English (Amy, low quality) from the "
            "k2-fsa/sherpa-onnx tts-models release."
        ),
        "language": "en-US",
        "voice": "en_US-amy-low",
        "recommended": False,
        "tags": ["model", "piper", "vits", "en-US"],
        "license": (
            "See upstream MODEL_CARD (rhasspy piper-voices; dataset: "
            "MycroftAI/mimic3-voices)"
        ),
        "license_url": (
            "https://huggingface.co/rhasspy/piper-voices/blob/main/"
            "en/en_US/amy/low/MODEL_CARD"
        ),
        "license_class": "unknown",
        "source_url": PIPER_MODELS_URL,
        "source_revision": "tts-models",
        "build_recipe": "download-upstream-archive-v1",
        "requires": [],
        "conflicts": [],
        "replaces": [],
        "install_path": "vits-piper-en_US-amy-low",
        "artifacts": [
            {
                "variant": "linux-amd64",
                "os": "linux",
                "arch": "amd64",
                "url": PIPER_MODELS_DOWNLOAD_URL
                + "vits-piper-en_US-amy-low.tar.bz2",
                "sha256": "c70f5284a09a7fd4ed203b39b2ff51cac1432b422b852eb647b481dade3cf639",
                "size": 67095344,
                "format": "tar.bz2",
                "host_requirements": {"os": "any", "arch": "any"},
            }
        ],
    },
]

RHVOICE_LIBRARY_SONAME = "libRHVoice.so.5"
RHVOICE_DATA_DEFAULT = "/usr/share/RHVoice"
NEWFON_VOICES = [
    {"name": "newfon-male-1", "language": "ru", "gender": "male"},
    {"name": "newfon-female-1", "language": "ru", "gender": "female"},
    {"name": "newfon-male-2", "language": "ru", "gender": "male"},
    {"name": "newfon-female-2", "language": "ru", "gender": "female"},
]


def _field(key: str, kind: str, description: str, group: str, **extra: Any) -> dict[str, Any]:
    field: dict[str, Any] = {
        "key": key,
        "type": kind,
        "description": description,
        "group": group,
    }
    field.update(extra)
    return field


CONFIG_SCHEMA_FIELDS: dict[str, list[dict[str, Any]]] = {
    "rhvoice": [
        _field(
            "data_path",
            "path",
            "RHVoice voice-data directory; empty uses librhvoice's compiled-in default.",
            "data",
            default=RHVOICE_DATA_DEFAULT,
        ),
        _field(
            "default_voice",
            "string",
            "RHVoice voice-profile name loaded when a request omits the voice; empty lets the engine choose.",
            "voices",
            default="Irina",
        ),
        _field(
            "default_language",
            "string",
            "Fallback wire language (BCP-47) used when a request omits both voice and language.",
            "voices",
            default="ru",
        ),
        _field(
            "punctuation",
            "string",
            "Default punctuation announcement when a client has not issued SET PUNCTUATION.",
            "prosody",
            default="default",
            enum=["default", "none", "some", "all"],
        ),
        _field(
            "capitals",
            "string",
            "Default capital-letter mode when a client has not issued SET CAP_LET_RECOGN.",
            "prosody",
            default="default",
            enum=["default", "off", "word", "pitch", "sound"],
        ),
    ],
    "piper": [
        _field(
            "models_path",
            "path",
            "Directory containing Piper/VITS voice bundles; empty searches the documented user and system model directories.",
            "models",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Piper voice name (the .onnx stem) loaded when a request omits the voice; empty selects the first catalogue entry.",
            "voices",
            default="",
        ),
        _field(
            "default_language",
            "string",
            "Fallback wire language (BCP-47) used when a request omits both voice and language.",
            "voices",
            default="en-US",
        ),
        _field(
            "num_threads",
            "integer",
            "onnxruntime intra-op thread count for VITS inference; values <= 0 select the default of 8.",
            "latency",
            default=8,
            min=0,
        ),
        _field(
            "max_num_sentences",
            "integer",
            "Per-callback sentence batch size; values <= 0 select the default of 1.",
            "latency",
            default=1,
            min=0,
        ),
        _field(
            "voice_lru_cap",
            "integer",
            "Maximum number of resident loaded voice handles; values <= 0 select the default of 4.",
            "latency",
            default=4,
            min=0,
        ),
        _field(
            "provider",
            "string",
            "onnxruntime execution provider; empty selects the default \"cpu\".",
            "runtime",
            default="cpu",
        ),
        _field(
            "preload_voices",
            "string_list",
            "Voice names to warm at init; omit to preload the first two catalogue voices, or set an empty list for strictly lazy loading.",
            "voices",
        ),
    ],
    "newfon": [
        _field(
            "default_voice",
            "string",
            "Newfon voice loaded when a request omits the voice.",
            "voices",
            default="newfon-male-1",
            enum=[v["name"] for v in NEWFON_VOICES],
        ),
        _field(
            "sample_rate",
            "integer",
            "Output PCM rate in Hz; the core synthesizes at 10 kHz and resamples other rates.",
            "audio",
            default=10000,
            min=8000,
            max=96000,
        ),
        _field(
            "rate",
            "integer",
            "Native duration factor; smaller values speak faster.",
            "prosody",
            default=30,
            min=0,
            max=150,
        ),
        _field(
            "pitch",
            "integer",
            "Base pitch; neutral SSIP pitch uses this value.",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "inflection",
            "integer",
            "Base inflection; neutral SSIP pitch range uses this value.",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "acceleration",
            "integer",
            "Speech acceleration level: 0 off, 1 strongest, 7 mildest.",
            "prosody",
            default=0,
            min=0,
            max=7,
        ),
        _field(
            "interclause_pause",
            "integer",
            "Inter-clause pause length.",
            "prosody",
            default=100,
            min=0,
            max=255,
        ),
        _field(
            "zero_count_min",
            "integer",
            "Minimum number of leading zeros for a whole-number reading.",
            "text",
            default=3,
            min=2,
            max=100,
        ),
        _field(
            "legacy_rate_algorithm",
            "boolean",
            "Use the legacy duration-rate algorithm.",
            "prosody",
            default=True,
        ),
        _field(
            "decimal_point",
            "boolean",
            "Speak a decimal point in numeric text.",
            "text",
            default=True,
        ),
        _field(
            "decimal_comma",
            "boolean",
            "Speak a decimal comma in numeric text.",
            "text",
            default=True,
        ),
        _field(
            "use_rulex",
            "boolean",
            "Enable Rulex pronunciation lookup; rulex_dictionary must be non-empty when enabled.",
            "rulex",
            default=False,
        ),
        _field(
            "rulex_dictionary",
            "path",
            "Path to the Rulex LMDB dictionary (bundled rulex.db may be referenced here).",
            "rulex",
            default="",
        ),
        _field(
            "characters",
            "table",
            "Optional character pronunciation overrides keyed by one lowercase character.",
            "text",
        ),
        _field(
            "single_characters",
            "table",
            "Optional spoken names for single characters keyed by one lowercase character.",
            "text",
        ),
        _field(
            "dictionary",
            "table",
            "Optional per-word pronunciation overrides keyed by lowercase Russian words.",
            "text",
        ),
    ],
}

VOICES_META: dict[str, dict[str, Any]] = {
    "rhvoice": {"mode": "dynamic"},
    "piper": {"mode": "dynamic"},
    "newfon": {"mode": "enumerated", "items": [dict(v) for v in NEWFON_VOICES]},
}

MANIFEST_SCHEMA_VERSIONS: dict[str, int] = {
    "rhvoice": 1,
    "piper": 2,
    "newfon": 1,
}


def _catalog_model_requirement() -> dict[str, Any]:
    return {
        "id": "piper_models",
        "kind": "model_dir",
        "config_key": "models_path",
        "default": PIPER_MODELS_DEFAULT,
        "provided_by": ["catalog", "user"],
        "format": "sherpa-onnx VITS bundle directories containing <voice>.onnx, tokens.txt and espeak-ng-data/",
        "size_hint": "64 MB or more per voice bundle",
        "hint_url": PIPER_MODELS_URL,
        "optional": False,
    }


def _bundled_library(req_id: str, soname: str, rel: str) -> dict[str, Any]:
    return {
        "id": req_id,
        "kind": "library",
        "soname": soname,
        "provided_by": ["bundled"],
        "bundled_path": rel,
        "optional": False,
    }


REQUIREMENT_SPECS: dict[str, list[dict[str, Any]]] = {
    "rhvoice": [
        {"entry": {
            "id": "rhvoice_library",
            "kind": "library",
            "soname": RHVOICE_LIBRARY_SONAME,
            "provided_by": ["system"],
            "system_packages": {
                "debian": "librhvoice5",
                "arch": "rhvoice",
                "fedora": "RHVoice",
            },
            "optional": False,
        }},
        {"entry": {
            "id": "rhvoice_data",
            "kind": "data_dir",
            "config_key": "data_path",
            "default": RHVOICE_DATA_DEFAULT,
            "provided_by": ["system", "user"],
            "system_packages": {
                "debian": "rhvoice-russian rhvoice-english",
                "arch": "rhvoice-voice-irina rhvoice-voice-alan",
                "fedora": "rhvoice-voice-irina rhvoice-voice-alan",
            },
            "optional": False,
        }},
    ],
    "piper": [
        {"if_file": "lib/libsherpa-onnx-c-api.so", "entry": _bundled_library(
            "piper_libsherpa_onnx_c_api_so", "libsherpa-onnx-c-api.so", "lib/libsherpa-onnx-c-api.so"
        )},
        {"if_file": "lib/libsherpa-onnx-cxx-api.so", "entry": _bundled_library(
            "piper_libsherpa_onnx_cxx_api_so", "libsherpa-onnx-cxx-api.so", "lib/libsherpa-onnx-cxx-api.so"
        )},
        {"if_file": "lib/libonnxruntime.so", "entry": _bundled_library(
            "piper_libonnxruntime_so", "libonnxruntime.so", "lib/libonnxruntime.so"
        )},
        {"entry": _catalog_model_requirement()},
    ],
    "newfon": [
        {"if_file": "librulexdb-newfon.so.2", "entry": _bundled_library(
            "newfon_rulex_library", "librulexdb-newfon.so.2", "librulexdb-newfon.so.2"
        )},
        {"if_file": "rulex.db", "entry": {
            "id": "newfon_rulex_dictionary",
            "kind": "data_dir",
            "config_key": "rulex_dictionary",
            "provided_by": ["bundled"],
            "bundled_path": "rulex.db",
            "optional": False,
        }},
        {"if_file": "locale/ru_RU.KOI8-R/LC_CTYPE", "entry": {
            "id": "newfon_locale",
            "kind": "data_dir",
            "provided_by": ["bundled"],
            "bundled_path": "locale/ru_RU.KOI8-R/LC_CTYPE",
            "optional": False,
        }},
    ],
}

ASSET_KINDS: dict[str, dict[str, Any]] = {
    "piper": {
        "contract_version": 1,
        "kinds": {
            "model": {
                "class": "data",
                "display": {"singular": "model", "plural": "models"},
                "binding": {
                    "requirement": "piper_models",
                    "runtime_key": "models_path",
                    "root": "requirement",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "piper_vits",
                    "required": ["*.onnx", "tokens.txt", "espeak-ng-data/"],
                },
                "install_options": {
                    "type": "object",
                    "additionalProperties": False,
                    "properties": {
                        "variant": {"type": "string", "enum_source": "artifacts.variant"},
                        "initial_default": {"type": "bool", "default": False},
                    },
                },
                "seeds": [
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
            }
        },
    },
}

PLUGIN_ASSETS: dict[str, list[dict[str, Any]]] = {
    "piper": PIPER_MODEL_ASSETS,
}


def _copy_json(value: Any) -> Any:
    return json.loads(json.dumps(value))


def config_schema(engine: str) -> dict[str, Any]:
    try:
        fields = CONFIG_SCHEMA_FIELDS[engine]
    except KeyError:
        raise KeyError(f"no config schema metadata for engine {engine!r}") from None
    return {"schema": 1, "additional_keys": False, "fields": _copy_json(fields)}


def manifest_tags(engine: str, legacy_tags: Optional[list[str]] = None) -> list[str]:
    tags: list[str] = []
    for tag in (ENGINE_META[engine]["tags"] if engine in ENGINE_META else []) + list(legacy_tags or []):
        if tag and tag not in tags:
            tags.append(tag)
    if engine not in tags:
        tags.insert(0, engine)
    return tags


def voices(engine: str) -> dict[str, Any]:
    try:
        return _copy_json(VOICES_META[engine])
    except KeyError:
        raise KeyError(f"no voices metadata for engine {engine!r}") from None


def requirements(engine: str, files: dict[str, Any]) -> list[dict[str, Any]]:
    try:
        specs = REQUIREMENT_SPECS[engine]
    except KeyError:
        raise KeyError(f"no requirement metadata for engine {engine!r}") from None
    result: list[dict[str, Any]] = []
    for spec in specs:
        if "if_file" in spec and spec["if_file"] not in files:
            continue
        result.append(_copy_json(spec["entry"]))
    return result


def plugin_assets(engine: str) -> list[dict[str, Any]]:
    return _copy_json(PLUGIN_ASSETS.get(engine, []))


def manifest_metadata(engine: str, plugin_version: str, revision: str, files: dict[str, Any]) -> dict[str, Any]:
    if engine not in ENGINE_META:
        raise KeyError(f"no manifest metadata for engine {engine!r}")
    meta = ENGINE_META[engine]
    template = f"{engine}.example.toml"
    schema_version = MANIFEST_SCHEMA_VERSIONS[engine]
    manifest: dict[str, Any] = {
        "schema_version": schema_version,
        "engine": engine,
        "plugin_version": plugin_version,
        "display_name": meta["display_name"],
        "description": meta["description"],
        "publisher": PUBLISHER,
        "source": {"url": SOURCE_URL, "revision": revision},
        "tags": manifest_tags(engine),
        "engine_defaults": {"load": "eager", "config_template": template},
        "compatibility": {
            "engine_protocol": {"major": PROTOCOL_MAJOR, "min_minor": PROTOCOL_MIN_MINOR},
            "min_voicego": MIN_VOICEGO,
        },
        "runtime": {"requirements": requirements(engine, files)},
        "files": files,
        "voices": voices(engine),
    }
    if schema_version == 2:
        manifest["runtime_config"] = config_schema(engine)
        if engine not in ASSET_KINDS:
            raise KeyError(f"no asset kind metadata for schema-2 engine {engine!r}")
        manifest["assets"] = _copy_json(ASSET_KINDS[engine])
    else:
        manifest["config_schema"] = config_schema(engine)
    return manifest


def catalog_plugin(engine: str, publisher_key: str) -> dict[str, Any]:
    meta = ENGINE_META[engine]
    return {
        "engine": engine,
        "display_name": meta["display_name"],
        "description": meta["description"],
        "source_repo": SOURCE_URL,
        "publisher_key": publisher_key,
        "tags": list(meta["catalog_tags"]),
        "versions": {},
        "assets": plugin_assets(engine),
    }


def catalog_version(engine: str, plugin_version: str, manifest: dict[str, Any], asset: dict[str, Any]) -> dict[str, Any]:
    schema_version = manifest.get("schema_version")
    runtime_schema = (
        manifest.get("runtime_config") if schema_version == 2 else manifest.get("config_schema")
    )
    version: dict[str, Any] = {
        "plugin_version": plugin_version,
        "engine_protocol": dict(manifest["compatibility"]["engine_protocol"]),
        "min_voicego": manifest["compatibility"]["min_voicego"],
        "assets": [asset],
    }
    if manifest.get("voices") is not None:
        version["voices"] = _copy_json(manifest["voices"])
    if runtime_schema is not None:
        version["config_schema"] = _copy_json(runtime_schema)
    return version
