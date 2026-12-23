#!/usr/bin/env python3
"""W6 catalog metadata for the bundled voicego engines.

Every schema field here mirrors the engine's real configuration parser and the
host's schema-1 validation rules (``internal/plugin/metadata.go`` and
``internal/lint/schema.go``).  Keep this module free of engine-specific build
logic; ``build_plugin_catalog.py`` assembles files, signatures and indexes.
"""
from __future__ import annotations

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
PIPER_MODELS_DEFAULT = "~/.local/share/voicego/models"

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


def config_schema(engine: str) -> dict[str, Any]:
    if engine == "rhvoice":
        fields = [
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
        ]
    elif engine == "piper":
        fields = [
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
        ]
    elif engine == "newfon":
        fields = [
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
        ]
    else:
        raise KeyError(f"no config schema metadata for engine {engine!r}")
    return {"schema": 1, "additional_keys": False, "fields": fields}


def manifest_tags(engine: str, legacy_tags: Optional[list[str]] = None) -> list[str]:
    tags: list[str] = []
    for tag in (ENGINE_META[engine]["tags"] if engine in ENGINE_META else []) + list(legacy_tags or []):
        if tag and tag not in tags:
            tags.append(tag)
    if engine not in tags:
        tags.insert(0, engine)
    return tags


def voices(engine: str) -> dict[str, Any]:
    if engine == "newfon":
        return {"mode": "enumerated", "items": [dict(v) for v in NEWFON_VOICES]}
    if engine in ("rhvoice", "piper"):
        return {"mode": "dynamic"}
    raise KeyError(f"no voices metadata for engine {engine!r}")


def model_requirements(engine: str) -> Optional[dict[str, Any]]:
    if engine != "piper":
        return None
    return {
        "model_required": True,
        "kind": "model_dir",
        "config_key": "models_path",
        "default": PIPER_MODELS_DEFAULT,
        "format": "sherpa-onnx VITS bundle directories containing <voice>.onnx, tokens.txt and espeak-ng-data/",
        "source_url": PIPER_MODELS_URL,
        "auto_download": False,
        "size_hint": "64 MB or more per voice bundle (medium Russian voices are ~64 MB)",
        "license": "Varies by upstream model bundle; see the sherpa-onnx tts-models release",
        "notes": "Empty models_path probes ~/.local/share/voicego/models first, then legacy and system directories; models are never downloaded automatically, so install VITS bundles manually.",
    }


def requirements(engine: str, files: dict[str, Any]) -> list[dict[str, Any]]:
    if engine == "rhvoice":
        return [
            {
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
            },
            {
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
            },
        ]
    if engine == "piper":
        result: list[dict[str, Any]] = []
        for rel, soname in (
            ("lib/libsherpa-onnx-c-api.so", "libsherpa-onnx-c-api.so"),
            ("lib/libsherpa-onnx-cxx-api.so", "libsherpa-onnx-cxx-api.so"),
            ("lib/libonnxruntime.so", "libonnxruntime.so"),
        ):
            if rel in files:
                result.append(
                    {
                        "id": "piper_" + soname.replace("-", "_").replace(".", "_"),
                        "kind": "library",
                        "soname": soname,
                        "provided_by": ["bundled"],
                        "bundled_path": rel,
                        "optional": False,
                    }
                )
        result.append(
            {
                "id": "piper_models",
                "kind": "model_dir",
                "config_key": "models_path",
                "default": PIPER_MODELS_DEFAULT,
                "provided_by": ["user"],
                "format": "sherpa-onnx VITS bundle directories containing <voice>.onnx, tokens.txt and espeak-ng-data/",
                "size_hint": "64 MB or more per voice bundle",
                "hint_url": PIPER_MODELS_URL,
                "optional": False,
            }
        )
        return result
    if engine == "newfon":
        result = []
        if "librulexdb-newfon.so.2" in files:
            result.append(
                {
                    "id": "newfon_rulex_library",
                    "kind": "library",
                    "soname": "librulexdb-newfon.so.2",
                    "provided_by": ["bundled"],
                    "bundled_path": "librulexdb-newfon.so.2",
                    "optional": False,
                }
            )
        if "rulex.db" in files:
            result.append(
                {
                    "id": "newfon_rulex_dictionary",
                    "kind": "data_dir",
                    "config_key": "rulex_dictionary",
                    "provided_by": ["bundled"],
                    "bundled_path": "rulex.db",
                    "optional": False,
                }
            )
        if "locale/ru_RU.KOI8-R/LC_CTYPE" in files:
            result.append(
                {
                    "id": "newfon_locale",
                    "kind": "data_dir",
                    "provided_by": ["bundled"],
                    "bundled_path": "locale/ru_RU.KOI8-R/LC_CTYPE",
                    "optional": False,
                }
            )
        return result
    raise KeyError(f"no requirement metadata for engine {engine!r}")


def manifest_metadata(engine: str, plugin_version: str, revision: str, files: dict[str, Any]) -> dict[str, Any]:
    if engine not in ENGINE_META:
        raise KeyError(f"no manifest metadata for engine {engine!r}")
    meta = ENGINE_META[engine]
    template = f"{engine}.example.toml"
    runtime: dict[str, Any] = {"requirements": requirements(engine, files)}
    model = model_requirements(engine)
    if model is not None:
        runtime["model_requirements"] = model
    manifest: dict[str, Any] = {
        "schema_version": 1,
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
        "runtime": runtime,
        "files": files,
        "voices": voices(engine),
        "config_schema": config_schema(engine),
    }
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
    }


def catalog_version(engine: str, plugin_version: str, manifest: dict[str, Any], asset: dict[str, Any]) -> dict[str, Any]:
    version: dict[str, Any] = {
        "plugin_version": plugin_version,
        "engine_protocol": dict(manifest["compatibility"]["engine_protocol"]),
        "min_voicego": manifest["compatibility"]["min_voicego"],
        "voices": manifest["voices"],
        "config_schema": manifest["config_schema"],
        "assets": [asset],
    }
    model = model_requirements(engine)
    if model is not None:
        version["model_requirements"] = model
    return version
