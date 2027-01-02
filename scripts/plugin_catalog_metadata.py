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
    DEFAULT_URL_BASE,
    LICENSE_CLASSES,
    MIN_VOICEGO,
    PROTOCOL_MAJOR,
    PROTOCOL_MIN_MINOR,
    PUBLISHER,
    SOURCE_URL,
    CatalogError,
    validate_host_requirements,
)

ENGINE_ORDER = ("rhvoice", "piper", "piper-streaming", "newfon", "espeak-ng", "granit", "lumen", "vesper", "zarya", "kadet", "largo", "tremola")
ENGINE_META: dict[str, dict[str, Any]] = {
    "rhvoice": {
        "display_name": "RHVoice",
        "description": (
            "Optional RHVoice speech engine linked against the external static "
            "C ABI wrapper (libRHVoice_tts.a, no bundled RHVoice runtime) with "
            "Russian and English voices; RHVoice voice data is supplied by the "
            "system, the user or catalog data assets."
        ),
        "tags": ["rhvoice", "rhvoice_real"],
        "catalog_tags": ["rhvoice"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-rhvoice",
    },
    "piper": {
        "display_name": "Piper (sherpa-onnx)",
        "description": (
            "Optional Piper speech engine linked against the external piper "
            "C ABI wrapper (libpiper_tts.a plus declared sherpa-onnx/ONNX "
            "Runtime runtime libraries); VITS voice models are supplied as "
            "catalog data assets or by the user."
        ),
        "tags": ["piper", "piper_real"],
        "catalog_tags": ["piper"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-piper",
    },
    "piper-streaming": {
        "display_name": "Piper Streaming (split VITS, ONNX Runtime)",
        "description": (
            "Optional streaming Piper VITS speech engine linked against the "
            "external piper-streaming C ABI wrapper (libpiper_streaming_tts.a "
            "plus declared ONNX Runtime/eSpeak NG runtime libraries); "
            "pre-split encoder/decoder voice models are supplied as catalog "
            "data assets or by the user."
        ),
        "tags": ["piper-streaming", "piper", "piper_streaming_real"],
        "catalog_tags": ["piper", "piper-streaming"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-piper-streaming",
    },
    "newfon": {
        "display_name": "Newfon",
        "description": (
            "External Newfon Russian speech engine from the "
            "Ravino/voicego-engine-newfon repository, linked as a pinned "
            "staticlib with four built-in voices; the optional RuLex "
            "dictionary and locale data are supplied by the catalog "
            "newfon-rulex-data asset, the user or the system."
        ),
        "tags": ["newfon"],
        "catalog_tags": ["newfon"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-newfon",
    },
    "espeak": {
        "display_name": "eSpeak (classic)",
        "description": (
            "Optional classic eSpeak compatibility engine linked against the "
            "external static C ABI wrapper (libespeak_tts.a, no bundled "
            "libespeak runtime) with the legacy eSpeak voice catalogue; "
            "classic espeak-data is supplied by the system, the user or a "
            "catalog data asset."
        ),
        "tags": ["espeak", "classic", "espeak_real"],
        "catalog_tags": ["espeak", "classic"],
        "group": "compat",
        "source_repo": "https://github.com/Ravino/voicego-engine-espeak",
    },
    "espeak-ng": {
        "display_name": "eSpeak NG",
        "description": (
            "Optional eSpeak NG speech engine with the eSpeak NG voice "
            "catalogue and bundled libespeak-ng; eSpeak NG data is supplied "
            "by the system, the user or a catalog data asset."
        ),
        "tags": ["espeak-ng", "espeak_ng_real"],
        "catalog_tags": ["espeak-ng"],
        "group": "main",
    },
    "granit": {
        "display_name": "Granit",
        "description": (
            "Clean-room Russian speech engine from the external "
            "Ravino/voicego-engine-granit repository, linked as a pinned "
            "staticlib; the three Russian Miron VGV1 voice packs are "
            "delivered as recommended catalog data assets pinned from the "
            "voicepacks-v1 release."
        ),
        "tags": ["granit", "ru"],
        "catalog_tags": ["granit", "ru"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-granit",
    },
    "lumen": {
        "display_name": "Lumen",
        "description": (
            "Clean-room Russian speech engine from the external "
            "Ravino/voicego-engine-lumen repository, linked as a pinned "
            "staticlib; Russian Yar, Kira and Mila voice packs (base and "
            "Premium) are delivered as recommended catalog data assets pinned "
            "from the voicepacks-v1 release."
        ),
        "tags": ["lumen", "ru"],
        "catalog_tags": ["lumen", "ru"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-lumen",
    },
    "vesper": {
        "display_name": "Vesper",
        "description": (
            "Clean-room Russian speech engine from the external "
            "Ravino/voicego-engine-vesper repository, linked as a pinned "
            "staticlib; Russian Mark and Taya VSPK1 voice banks are delivered "
            "as recommended catalog data assets pinned from the voicepacks-v1 "
            "release."
        ),
        "tags": ["vesper", "ru"],
        "catalog_tags": ["vesper", "ru"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-vesper",
    },
    "zarya": {
        "display_name": "Zarya",
        "description": (
            "Clean-room Russian speech engine from the external "
            "Ravino/voicego-engine-zarya repository, linked as a pinned "
            "staticlib; the Russian Sonya voice pack is delivered as a "
            "recommended catalog data asset pinned from the voicepacks-v1 "
            "release."
        ),
        "tags": ["zarya", "ru"],
        "catalog_tags": ["zarya", "ru"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-zarya",
    },
    "kadet": {
        "display_name": "Kadet",
        "description": (
            "Clean-room Russian and Ukrainian speech engine from the external "
            "Ravino/voicego-engine-kadet repository, linked as a pinned "
            "staticlib; the Russian/Ukrainian Egor voice pack is delivered as "
            "a recommended catalog data asset pinned from the voicepacks-v1 "
            "release."
        ),
        "tags": ["kadet", "ru", "uk"],
        "catalog_tags": ["kadet", "ru", "uk"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-kadet",
    },
    "largo": {
        "display_name": "Largo",
        "description": (
            "Clean-room Russian speech engine from the external "
            "Ravino/voicego-engine-largo repository, linked as a pinned "
            "staticlib; the Russian Lina and Dan .lgp voice packs are "
            "delivered as recommended catalog data assets pinned from the "
            "voicepacks-v1 release."
        ),
        "tags": ["largo", "ru"],
        "catalog_tags": ["largo", "ru"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-largo",
    },
    "tremola": {
        "display_name": "Tremola",
        "description": (
            "Clean-room Russian character-voice speech engine from the external "
            "Ravino/voicego-engine-tremola repository, linked as a pinned "
            "staticlib; the full ten-voice Tremola Russian Character Voices pack "
            "is delivered as a recommended catalog data asset pinned from the "
            "voicepacks-v1 release."
        ),
        "tags": ["tremola", "ru"],
        "catalog_tags": ["tremola", "ru"],
        "group": "main",
        "source_repo": "https://github.com/Ravino/voicego-engine-tremola",
    },
}

# The 2.8.1 catalog refresh introduces the data asset kind and the
# espeak_ng_data layout validator, which 2.8.0 hosts reject. Newfon 0.6.0,
# Kadet 1.0.0 and eSpeak NG 1.0.0 are therefore gated on voicego 2.8.1.
# Trade-off: the refreshed catalog emits newer versions, so 2.8.0 hosts cannot
# install them until they upgrade; publish the 2.8.1+ core release before
# dispatching this catalog workflow (an old catalog remains available to 2.8.0).
CATALOG_REFRESH_MIN_VOICEGO = "2.8.1"
ENGINE_MIN_VOICEGO = {
    "newfon": CATALOG_REFRESH_MIN_VOICEGO,
    "espeak-ng": CATALOG_REFRESH_MIN_VOICEGO,
    "granit": CATALOG_REFRESH_MIN_VOICEGO,
    "lumen": CATALOG_REFRESH_MIN_VOICEGO,
    "vesper": CATALOG_REFRESH_MIN_VOICEGO,
    "zarya": CATALOG_REFRESH_MIN_VOICEGO,
    "kadet": CATALOG_REFRESH_MIN_VOICEGO,
    "largo": CATALOG_REFRESH_MIN_VOICEGO,
    "tremola": CATALOG_REFRESH_MIN_VOICEGO,
}
ENGINE_PROTOCOL_MIN_MINOR = {
    "piper-streaming": 3,
    "newfon": 0,
    "granit": 0,
    "lumen": 0,
    "vesper": 0,
    "zarya": 0,
    "kadet": 0,
    "largo": 0,
    "tremola": 0,
}
ENGINE_DEFAULT_LOAD = {"piper-streaming": "eager"}

PIPER_MODELS_URL = "https://github.com/k2-fsa/sherpa-onnx/releases/tag/tts-models"
PIPER_MODELS_DOWNLOAD_URL = (
    "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/"
)
PIPER_MODELS_DEFAULT = "~/.local/share/voicego/models"

# Curated official k2-fsa/sherpa-onnx Piper model entries (release tag
# ``tts-models``): asset IDs, install paths, voices and license provenance for
# the hosted ``piper-voice-packs`` release.  Upstream MODEL_CARD files state
# unknown/upstream license terms for these datasets, so the catalog points at
# the model cards rather than inventing an SPDX identifier.  Entries are
# updated explicitly; models are never auto-discovered from upstream.
PIPER_MODEL_ENTRIES: list[dict[str, Any]] = [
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
    {
        "id": "en_US-lessac-medium",
        "kind": "model",
        "asset_version": "1.0.0",
        "requires_plugin": ">=1.1.0 <2.0.0",
        "min_voicego": MIN_VOICEGO,
        "display_name": "English (Lessac, medium)",
        "description": (
            "Piper VITS voice model for English (Lessac, medium quality) from "
            "the k2-fsa/sherpa-onnx tts-models release."
        ),
        "language": "en-US",
        "voice": "en_US-lessac-medium",
        "recommended": False,
        "tags": ["model", "piper", "vits", "en-US"],
        "license": (
            "See upstream MODEL_CARD (rhasspy piper-voices; dataset: Blizzard "
            "2013 Lessac)"
        ),
        "license_url": (
            "https://huggingface.co/rhasspy/piper-voices/blob/main/"
            "en/en_US/lessac/medium/MODEL_CARD"
        ),
        "license_class": "unknown",
        "source_url": PIPER_MODELS_URL,
        "source_revision": "tts-models",
        "build_recipe": "download-upstream-archive-v1",
        "requires": [],
        "conflicts": [],
        "replaces": [],
        "install_path": "vits-piper-en_US-lessac-medium",
        "artifacts": [
            {
                "variant": "universal",
                "os": "any",
                "arch": "any",
                "url": PIPER_MODELS_DOWNLOAD_URL
                + "vits-piper-en_US-lessac-medium.tar.bz2",
                "sha256": "9e3febfacf0abf4270172d2958bcec246032b7e88efc2720840cc80c93de334e",
                "size": 67230653,
                "format": "tar.bz2",
                "host_requirements": {"os": "any", "arch": "any"},
            }
        ],
    },
    {
        "id": "ru_RU-dmitri-medium",
        "kind": "model",
        "asset_version": "1.0.0",
        "requires_plugin": ">=1.1.0 <2.0.0",
        "min_voicego": MIN_VOICEGO,
        "display_name": "Russian (Dmitri, medium)",
        "description": (
            "Piper VITS voice model for Russian (Dmitri, medium quality) from "
            "the k2-fsa/sherpa-onnx tts-models release."
        ),
        "language": "ru-RU",
        "voice": "ru_RU-dmitri-medium",
        "recommended": False,
        "tags": ["model", "piper", "vits", "ru-RU"],
        "license": (
            "See upstream MODEL_CARD (rhasspy piper-voices; dataset: "
            "NabuCasa/voice-datasets CC0; finetuned from en_US-lessac-medium)"
        ),
        "license_url": (
            "https://huggingface.co/rhasspy/piper-voices/blob/main/"
            "ru/ru_RU/dmitri/medium/MODEL_CARD"
        ),
        "license_class": "unknown",
        "source_url": PIPER_MODELS_URL,
        "source_revision": "tts-models",
        "build_recipe": "download-upstream-archive-v1",
        "requires": [],
        "conflicts": [],
        "replaces": [],
        "install_path": "vits-piper-ru_RU-dmitri-medium",
        "artifacts": [
            {
                "variant": "universal",
                "os": "any",
                "arch": "any",
                "url": PIPER_MODELS_DOWNLOAD_URL
                + "vits-piper-ru_RU-dmitri-medium.tar.bz2",
                "sha256": "c86d0803737de13d441923ff3b3f309482fab8d7af3ec85949942809eb9a3660",
                "size": 67188551,
                "format": "tar.bz2",
                "host_requirements": {"os": "any", "arch": "any"},
            }
        ],
    },
    {
        "id": "de_DE-thorsten-medium",
        "kind": "model",
        "asset_version": "1.0.0",
        "requires_plugin": ">=1.1.0 <2.0.0",
        "min_voicego": MIN_VOICEGO,
        "display_name": "German (Thorsten, medium)",
        "description": (
            "Piper VITS voice model for German (Thorsten, medium quality) from "
            "the k2-fsa/sherpa-onnx tts-models release."
        ),
        "language": "de-DE",
        "voice": "de_DE-thorsten-medium",
        "recommended": False,
        "tags": ["model", "piper", "vits", "de-DE"],
        "license": (
            "See upstream MODEL_CARD (rhasspy piper-voices; dataset: "
            "Thorsten-Voice CC0; finetuned from en_US-lessac-medium)"
        ),
        "license_url": (
            "https://huggingface.co/rhasspy/piper-voices/blob/main/"
            "de/de_DE/thorsten/medium/MODEL_CARD"
        ),
        "license_class": "unknown",
        "source_url": PIPER_MODELS_URL,
        "source_revision": "tts-models",
        "build_recipe": "download-upstream-archive-v1",
        "requires": [],
        "conflicts": [],
        "replaces": [],
        "install_path": "vits-piper-de_DE-thorsten-medium",
        "artifacts": [
            {
                "variant": "universal",
                "os": "any",
                "arch": "any",
                "url": PIPER_MODELS_DOWNLOAD_URL
                + "vits-piper-de_DE-thorsten-medium.tar.bz2",
                "sha256": "50487d9c95fdf2191f31d2588569381063ba1591dcd4c7d4bdd30f12b2191714",
                "size": 67214254,
                "format": "tar.bz2",
                "host_requirements": {"os": "any", "arch": "any"},
            }
        ],
    },
]

# Classic Piper model catalog asset templates (ADR-0024 Phase 3).  Asset IDs,
# install paths, voices and licenses stay identical to the legacy upstream
# descriptors; archives are hosted on the engine repository's immutable
# voicepacks-v1 release (Option B) and catalog artifact digests/sizes are
# attached by the catalog builder from the pinned piper-voice-packs manifest.
PIPER_MODEL_REQUIRES_PLUGIN = ">=1.1.0 <2.0.0"


def _piper_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for entry in PIPER_MODEL_ENTRIES:
        templates.append(
            _data_asset_common(
                asset_id=entry["id"],
                kind=entry["kind"],
                asset_version=PIPER_MODEL_ASSET_VERSION,
                requires_plugin=PIPER_MODEL_REQUIRES_PLUGIN,
                display_name=entry["display_name"],
                description=entry["description"].replace(
                    "from the k2-fsa/sherpa-onnx tts-models release",
                    "repacked from the k2-fsa/sherpa-onnx tts-models release",
                ),
                license_info={
                    "license": entry["license"],
                    "license_url": entry["license_url"],
                    "license_class": entry["license_class"],
                },
                tags=list(entry["tags"]),
                install_path=entry["install_path"],
                source_url=PIPER_MODEL_SOURCE_URL,
                source_revision=PIPER_MODEL_SOURCE_REVISION,
                build_recipe=PIPER_MODEL_DATA_BUILD_RECIPE,
                requires=[],
                recommended=bool(entry["recommended"]),
                min_voicego=entry["min_voicego"],
                language=entry["language"],
                voice=entry["voice"],
            )
        )
    return templates


# Separate piper-streaming catalog assets.  They use the plugin's declared
# ``piper_streaming_model`` asset kind and inherit each source model's honest
# license status from the classic Piper entries above; archive hashes/sizes
# come from the pinned split-bundle data build manifest.
PIPER_STREAMING_REQUIRES_PLUGIN = ">=1.0.0 <2.0.0"
PIPER_STREAMING_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/voicepacks-v1"
)
PIPER_STREAMING_VOICE_SOURCE_REVISION = "voicepacks-v1"
PIPER_STREAMING_VOICE_DATA_BUILD_RECIPE = "piper-streaming-voice-pack-release-v1"
PIPER_STREAMING_VOICE_ASSET_VERSION = "1.0.0"
PIPER_STREAMING_VOICE_LOCK_ENTRY = "piper-streaming-voice-packs"
# Option B: model archives stay hosted on the immutable engine repository
# voicepacks-v1 release; catalog data descriptors point directly at this base.
PIPER_STREAMING_VOICE_DATA_URL_BASE = (
    "https://github.com/Ravino/voicego-engine-piper-streaming/releases/download/voicepacks-v1/"
)
PIPER_STREAMING_MODEL_ASSETS: list[dict[str, Any]] = [
    {
        "id": f"piper-streaming-{entry['id']}",
        "kind": "piper_streaming_model",
        "asset_version": PIPER_STREAMING_VOICE_ASSET_VERSION,
        "requires_plugin": PIPER_STREAMING_REQUIRES_PLUGIN,
        "min_voicego": MIN_VOICEGO,
        "display_name": entry["display_name"],
        "description": (
            entry["description"].rstrip()
            + " Split into encoder/decoder streaming bundles for the "
            "piper-streaming engine and hosted on the engine voicepacks-v1 release."
        ),
        "language": entry["language"],
        "voice": entry["voice"],
        "recommended": entry["recommended"],
        "tags": ["model", "piper", "piper-streaming", "streaming", "vits", entry["language"]],
        "license": entry["license"],
        "license_url": entry["license_url"],
        "license_class": entry["license_class"],
        "source_url": PIPER_STREAMING_VOICE_SOURCE_URL,
        "source_revision": PIPER_STREAMING_VOICE_SOURCE_REVISION,
        "build_recipe": PIPER_STREAMING_VOICE_DATA_BUILD_RECIPE,
        "requires": [],
        "conflicts": [],
        "replaces": [],
        "install_path": f"piper-streaming-{entry['id']}",
    }
    for entry in PIPER_MODEL_ENTRIES
]

RHVOICE_DATA_DEFAULT = "/usr/share/RHVoice"
RHVOICE_SOURCE_URL = "https://github.com/RHVoice/RHVoice/releases/tag/1.18.5"
RHVOICE_REQUIRES_PLUGIN = ">=1.0.0 <2.0.0"
RHVOICE_LANGUAGE_ID = "rhvoice-lang-ru"
RHVOICE_LANGUAGE_INSTALL_PATH = "languages/Russian"
# Exact RHVoice profile names from voice.info (case sensitive) paired with the
# lowercase directory slug.  Values verified against pinned RHVoice 1.18.5 data
# on the reference host; keep this list explicit and reviewable.
RHVOICE_RUSSIAN_VOICES: list[tuple[str, str]] = [
    ("aleksandr", "Aleksandr"),
    ("aleksandr-hq", "Aleksandr-hq"),
    ("anna", "Anna"),
    ("arina", "Arina"),
    ("artemiy", "Artemiy"),
    ("dasha-rus", "Dasha-Rus"),
    ("elena", "Elena"),
    ("evgeniy-rus", "Evgeniy-Rus"),
    ("irina", "Irina"),
    ("lyudmila-rus", "Lyudmila-Rus"),
    ("michal-rus", "Michal-Rus"),
    ("mikhail", "Mikhail"),
    ("pavel", "Pavel"),
    ("ryhor-rus", "Ryhor-Rus"),
    ("seva", "Seva"),
    ("tatiana", "Tatiana"),
    ("timofey", "Timofey"),
    ("umka", "Umka"),
    ("victoria", "Victoria"),
    ("vitaliy", "Vitaliy"),
    ("vitaliy-ng", "Vitaliy-ng"),
    ("vsevolod", "Vsevolod"),
    ("yuriy", "Yuriy"),
]
# Per-voice licence metadata verified from the pinned RHVoice 1.18.5 data
# submodule README/license files.  Unverified entries stay unknown.
_CC_BY_NC_ND_4 = {
    "license": "CC-BY-NC-ND-4.0",
    "license_class": "nonfree",
    "license_url": "https://creativecommons.org/licenses/by-nc-nd/4.0/",
}
_CC_BY_NC_SA_4 = {
    "license": "CC-BY-NC-SA-4.0",
    "license_class": "nonfree",
    "license_url": "https://creativecommons.org/licenses/by-nc-sa/4.0/",
}
RHVOICE_VOICE_LICENSES: dict[str, dict[str, str]] = {
    "irina": dict(_CC_BY_NC_ND_4),
    "aleksandr-hq": {
        "license": "CC-BY-SA-4.0",
        "license_class": "free",
        "license_url": "https://creativecommons.org/licenses/by-sa/4.0/",
    },
    "dasha-rus": {
        "license": "CC-BY-SA-4.0",
        "license_class": "free",
        "license_url": "https://creativecommons.org/licenses/by-sa/4.0/",
    },
    "elena": {
        "license": "GPL-3.0-only",
        "license_class": "free",
        "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
    },
    "lyudmila-rus": dict(_CC_BY_NC_SA_4),
    "michal-rus": dict(_CC_BY_NC_SA_4),
    "ryhor-rus": dict(_CC_BY_NC_SA_4),
    "seva": dict(_CC_BY_NC_ND_4),
    **{
        slug: dict(_CC_BY_NC_ND_4)
        for slug in (
            "arina", "artemiy", "evgeniy-rus", "mikhail", "pavel", "tatiana",
            "timofey", "umka", "victoria", "vitaliy", "vitaliy-ng",
            "vsevolod", "yuriy",
        )
    },
}
RHVOICE_LANGUAGE_LICENSE: dict[str, str] = {
    "license": "Unknown (see upstream RHVoice 1.18.5 data metadata)",
    "license_class": "unknown",
    "license_url": RHVOICE_SOURCE_URL,
}
ESPEAK_REQUIRES_PLUGIN = ">=1.0.0 <2.0.0"
ESPEAK_ASSET_VERSION = "1.0.1"
ESPEAK_DATA_ASSET_ID = "espeak-data"
# External engine release consumed by cmd/voicego-engine-espeak 1.1.0+.
ESPEAK_ENGINE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-espeak/releases/tag/v0.1.0"
)
ESPEAK_ENGINE_SOURCE_REVISION = "9c85bc76e5414b1f76923fab8b3f4e2c7cae5b15"
ESPEAK_ENGINE_BUILD_RECIPE = "espeak-engine-release-v1"
# External engine release consumed by cmd/voicego-engine-rhvoice 1.1.0+.
RHVOICE_ENGINE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/v0.1.0"
)
RHVOICE_ENGINE_SOURCE_REVISION = "b216c73628e90ec2245b00ac7f595a9918db9796"
RHVOICE_ENGINE_BUILD_RECIPE = "rhvoice-engine-release-v1"
# External engine release consumed by cmd/voicego-engine-piper 1.2.0+.
PIPER_ENGINE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-piper/releases/tag/v0.1.0"
)
PIPER_ENGINE_SOURCE_REVISION = "ada7419e8e946ffcb1ff3a29344009f52017d861"
PIPER_ENGINE_BUILD_RECIPE = "piper-engine-release-v1"
# External engine release consumed by cmd/voicego-engine-piper-streaming 1.1.0+.
PIPER_STREAMING_ENGINE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-piper-streaming/releases/tag/v0.1.0"
)
PIPER_STREAMING_ENGINE_SOURCE_REVISION = "8adf86c5dd7f75d0a996bac4d2c03aa025953a11"
PIPER_STREAMING_ENGINE_BUILD_RECIPE = "piper-streaming-engine-release-v1"
NEWFON_SOURCE_URL = "https://github.com/nikkov199525/newfon"
NEWFON_SOURCE_REVISION = "d3e37c282ae8ce87e7008db9d74a4a252faa19a3"
NEWFON_NATIVE_BUILD_RECIPE = "newfon-source-build-v1"
NEWFON_DATA_BUILD_RECIPE = "newfon-rulex-data-build-v1"
NEWFON_DATA_ASSET_ID = "newfon-rulex-data"
NEWFON_DATA_ASSET_VERSION = "0.5.0"
NEWFON_REQUIRES_PLUGIN = ">=0.5.0 <1.0.0"
ESPEAK_NG_SOURCE_URL = "https://github.com/espeak-ng/espeak-ng/releases/tag/1.52.0"
ESPEAK_NG_SOURCE_REVISION = "1.52.0"
ESPEAK_NG_SOURCE_PINNED_URL = (
    "https://github.com/espeak-ng/espeak-ng/archive/"
    "4870adfa25b1a32b4361592f1be8a40337c58d6c.tar.gz"
)
ESPEAK_NG_SOURCE_COMMIT = "4870adfa25b1a32b4361592f1be8a40337c58d6c"
ESPEAK_NG_SOURCE_BUILD_RECIPE = "espeak-ng-source-build-v1"
ESPEAK_NG_DATA_BUILD_RECIPE = "espeak-ng-data-build-v1"
ESPEAK_NG_REQUIRES_PLUGIN = ">=1.0.0 <2.0.0"
ESPEAK_NG_ASSET_VERSION = "1.0.0"
ESPEAK_NG_DATA_ASSET_ID = "espeak-ng-data"
# Display-only per-engine license and provenance metadata.  Each value comes
# from the license/provenance files actually present in the built artifact.
ENGINE_VERSION_PROVENANCE: dict[str, dict[str, str]] = {
    "rhvoice": {
        "license": "GPL-2.0-only",
        "license_url": "https://www.gnu.org/licenses/old-licenses/gpl-2.0.html",
        "license_class": "free",
        "source_url": RHVOICE_ENGINE_SOURCE_URL,
        "source_revision": RHVOICE_ENGINE_SOURCE_REVISION,
        "build_recipe": RHVOICE_ENGINE_BUILD_RECIPE,
    },
    "espeak": {
        "license": "GPL-3.0-or-later",
        "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
        "license_class": "free",
        "source_url": ESPEAK_ENGINE_SOURCE_URL,
        "source_revision": ESPEAK_ENGINE_SOURCE_REVISION,
        "build_recipe": ESPEAK_ENGINE_BUILD_RECIPE,
    },
    "piper": {
        "license": "GPL-3.0-or-later AND Apache-2.0 AND MIT",
        "license_url": "https://github.com/Ravino/voicego-engine-piper/blob/v0.1.0/LICENSE",
        "license_class": "free",
        "source_url": PIPER_ENGINE_SOURCE_URL,
        "source_revision": PIPER_ENGINE_SOURCE_REVISION,
        "build_recipe": PIPER_ENGINE_BUILD_RECIPE,
    },
    "newfon": {
        "license": "MIT OR Apache-2.0 AND MIT AND LGPL-2.1-or-later AND GPL-2.0-or-later AND OpenLDAP-2.8",
        "license_url": "https://github.com/Ravino/voicego-engine-newfon/blob/v0.1.0/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-newfon/releases/tag/v0.1.0",
        "source_revision": "bdc5a3540bcd99b09a39d8b45ffab6f4781098f0",
        "build_recipe": "newfon-engine-release-v1",
    },
    "espeak-ng": {
        "license": "GPL-3.0-or-later",
        "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
        "license_class": "free",
        "source_url": ESPEAK_NG_SOURCE_PINNED_URL,
        "source_revision": ESPEAK_NG_SOURCE_COMMIT,
        "build_recipe": ESPEAK_NG_SOURCE_BUILD_RECIPE,
    },
    "piper-streaming": {
        "license": "GPL-3.0-or-later AND MIT",
        "license_url": "https://github.com/Ravino/voicego-engine-piper-streaming/blob/v0.1.0/LICENSE",
        "license_class": "free",
        "source_url": PIPER_STREAMING_ENGINE_SOURCE_URL,
        "source_revision": PIPER_STREAMING_ENGINE_SOURCE_REVISION,
        "build_recipe": PIPER_STREAMING_ENGINE_BUILD_RECIPE,
    },
    "granit": {
        "license": "AGPL-3.0-or-later AND (MIT OR Apache-2.0)",
        "license_url": "https://github.com/Ravino/voicego-engine-granit/blob/v0.1.0/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-granit/releases/tag/v0.1.0",
        "source_revision": "8a58f03158e6bef11410dc337468bc3546e8bc45",
        "build_recipe": "granit-engine-release-v1",
    },
    "lumen": {
        "license": "MIT OR Apache-2.0",
        "license_url": "https://github.com/Ravino/voicego-engine-lumen/blob/v0.1.2/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-lumen/releases/tag/v0.1.2",
        "source_revision": "acf5e0286b493ccd9d4a7f78bab65c4af91370b1",
        "build_recipe": "lumen-engine-release-v1",
    },
    "vesper": {
        "license": "MIT OR Apache-2.0",
        "license_url": "https://github.com/Ravino/voicego-engine-vesper/blob/v0.1.1/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-vesper/releases/tag/v0.1.1",
        "source_revision": "6f4d798704215e6eb501ca933f6848b23c584647",
        "build_recipe": "vesper-engine-release-v1",
    },
    "zarya": {
        "license": "MIT OR Apache-2.0",
        "license_url": "https://github.com/Ravino/voicego-engine-zarya/blob/v0.2.0/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-zarya/releases/tag/v0.2.0",
        "source_revision": "d3f5d554479ba863c014c435f27e5bdcbc7d9e3f",
        "build_recipe": "zarya-engine-release-v1",
    },
    "kadet": {
        "license": "MIT OR Apache-2.0",
        "license_url": "https://github.com/Ravino/voicego-engine-kadet/blob/v0.1.0/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-kadet/releases/tag/v0.1.0",
        "source_revision": "55e7371f14bcf08a9aecda8d30b6ed5b20e76b94",
        "build_recipe": "kadet-engine-release-v1",
    },
    "largo": {
        "license": "MIT OR Apache-2.0",
        "license_url": "https://github.com/Ravino/voicego-engine-largo/blob/v0.2.0/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-largo/releases/tag/v0.2.0",
        "source_revision": "285745170c286ed3b9139e0d6b5a76e2552a0161",
        "build_recipe": "largo-engine-release-v1",
    },
    "tremola": {
        "license": "MIT OR Apache-2.0",
        "license_url": "https://github.com/Ravino/voicego-engine-tremola/blob/v0.1.2/LICENSE",
        "license_class": "free",
        "source_url": "https://github.com/Ravino/voicego-engine-tremola/releases/tag/v0.1.2",
        "source_revision": "51978826abc4417e2ac7c5f498e44fb46ae7a18e",
        "build_recipe": "tremola-engine-release-v1",
    },
}
GRANIT_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-granit/releases/tag/voicepacks-v1"
)
GRANIT_VOICE_SOURCE_REVISION = "voicepacks-v1"
GRANIT_VOICE_DATA_BUILD_RECIPE = "granit-voice-pack-release-v1"
GRANIT_VOICE_ASSET_VERSION = "1.0.0"
GRANIT_VOICE_LOCK_ENTRY = "granit-voice-packs"
# (pack id, display name, native sample rate) in catalog/default order.
GRANIT_VOICE_PACKS: list[tuple[str, str, int]] = [
    ("miron16ct", "Miron (CT 16 kHz)", 16000),
    ("miron16", "Miron (16 kHz)", 16000),
    ("miron11", "Miron (11 kHz)", 11025),
]
GRANIT_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Granit voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": GRANIT_VOICE_SOURCE_URL,
}
GRANIT_VOICE_REQUIREMENT_ID = "granit_voices"
LUMEN_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-lumen/releases/tag/voicepacks-v1"
)
LUMEN_VOICE_SOURCE_REVISION = "voicepacks-v1"
LUMEN_VOICE_DATA_BUILD_RECIPE = "lumen-voice-pack-release-v1"
LUMEN_VOICE_ASSET_VERSION = "1.0.0"
LUMEN_VOICE_LOCK_ENTRY = "lumen-voice-packs"
# (pack id, display name) in catalog order.
LUMEN_VOICE_PACKS: list[tuple[str, str]] = [
    ("yar", "Yar"),
    ("yar_premium", "Yar Premium"),
    ("kira", "Kira"),
    ("kira_premium", "Kira Premium"),
    ("mila", "Mila"),
    ("mila_premium", "Mila Premium"),
]
LUMEN_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Lumen voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": LUMEN_VOICE_SOURCE_URL,
}
LUMEN_VOICE_REQUIREMENT_ID = "lumen_voices"
VESPER_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-vesper/releases/tag/voicepacks-v1"
)
VESPER_VOICE_SOURCE_REVISION = "voicepacks-v1"
VESPER_VOICE_DATA_BUILD_RECIPE = "vesper-voice-pack-release-v1"
VESPER_VOICE_ASSET_VERSION = "1.0.0"
VESPER_VOICE_LOCK_ENTRY = "vesper-voice-packs"
# (pack id, display name) in catalog order.
VESPER_VOICE_PACKS: list[tuple[str, str]] = [
    ("mark", "Mark"),
    ("taya", "Taya"),
]
VESPER_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Vesper voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": VESPER_VOICE_SOURCE_URL,
}
VESPER_VOICE_REQUIREMENT_ID = "vesper_voices"
ZARYA_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-zarya/releases/tag/voicepacks-v1"
)
ZARYA_VOICE_SOURCE_REVISION = "voicepacks-v1"
ZARYA_VOICE_DATA_BUILD_RECIPE = "zarya-voice-pack-release-v1"
ZARYA_VOICE_ASSET_VERSION = "1.0.0"
ZARYA_VOICE_LOCK_ENTRY = "zarya-voice-packs"
# (pack id, display name, native sample rate) in catalog order.
ZARYA_VOICE_PACKS: list[tuple[str, str, int]] = [
    ("sonya", "Sonya", 22050),
]
ZARYA_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Zarya voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": ZARYA_VOICE_SOURCE_URL,
}
ZARYA_VOICE_REQUIREMENT_ID = "zarya_voices"
LARGO_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-largo/releases/tag/voicepacks-v1"
)
LARGO_VOICE_SOURCE_REVISION = "voicepacks-v1"
LARGO_VOICE_DATA_BUILD_RECIPE = "largo-voice-pack-release-v1"
LARGO_VOICE_ASSET_VERSION = "1.0.0"
LARGO_VOICE_LOCK_ENTRY = "largo-voice-packs"
# (pack id, display name, native sample rate) in catalog order.
LARGO_VOICE_PACKS: list[tuple[str, str, int]] = [
    ("lina", "Lina", 44000),
    ("dan", "Dan", 44000),
]
LARGO_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Largo voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": LARGO_VOICE_SOURCE_URL,
}
LARGO_VOICE_REQUIREMENT_ID = "largo_voices"
KADET_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-kadet/releases/tag/voicepacks-v1"
)
KADET_VOICE_SOURCE_REVISION = "voicepacks-v1"
KADET_VOICE_DATA_BUILD_RECIPE = "kadet-voice-pack-release-v1"
KADET_VOICE_ASSET_VERSION = "1.0.0"
KADET_VOICE_LOCK_ENTRY = "kadet-voice-packs"
# (pack id, display name, native sample rate) in catalog order.
KADET_VOICE_PACKS: list[tuple[str, str, int]] = [
    ("egor", "Egor", 22050),
]
KADET_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Kadet voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": KADET_VOICE_SOURCE_URL,
}
KADET_VOICE_REQUIREMENT_ID = "kadet_voices"
TREMOLA_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-tremola/releases/tag/voicepacks-v1"
)
TREMOLA_VOICE_SOURCE_REVISION = "voicepacks-v1"
TREMOLA_VOICE_DATA_BUILD_RECIPE = "tremola-voice-pack-release-v1"
TREMOLA_VOICE_ASSET_VERSION = "1.0.2"
TREMOLA_VOICE_LOCK_ENTRY = "tremola-voice-packs"
# (pack id, display name, native sample rate) in catalog order.
TREMOLA_VOICE_PACKS: list[tuple[str, str, int]] = [
    ("full", "Tremola Russian Character Voices", 22050),
]
TREMOLA_VOICE_LICENSE: dict[str, str] = {
    "license": "Unknown (Tremola voice pack data; see release notes)",
    "license_class": "unknown",
    "license_url": TREMOLA_VOICE_SOURCE_URL,
}
TREMOLA_VOICE_REQUIREMENT_ID = "tremola_voices"
# ADR-0024 external-standard-engine data release contracts (Phase 0).  The
# catalog asset templates for these engines move to these constants in the
# migration phases; the watch auto-bump updates the source/version values.
RHVOICE_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v3"
)
RHVOICE_VOICE_SOURCE_REVISION = "voicepacks-v3"
RHVOICE_VOICE_DATA_BUILD_RECIPE = "rhvoice-voice-pack-release-v1"
# Snapshot active (maximum) asset version from the immutable voicepacks-vN
# release; individual assets keep their own versions across snapshots.
RHVOICE_VOICE_ASSET_VERSION = "1.1.0"
RHVOICE_VOICE_ASSET_VERSIONS: dict[str, str] = {
    "rhvoice-lang-ru": "1.0.0",
    "rhvoice-voice-aleksandr": "1.0.0",
    "rhvoice-voice-aleksandr-hq": "1.1.0",
    "rhvoice-voice-anna": "1.0.0",
    "rhvoice-voice-arina": "1.0.0",
    "rhvoice-voice-artemiy": "1.0.0",
    "rhvoice-voice-dasha-rus": "1.0.0",
    "rhvoice-voice-elena": "1.0.0",
    "rhvoice-voice-evgeniy-rus": "1.0.0",
    "rhvoice-voice-irina": "1.0.0",
    "rhvoice-voice-lyudmila-rus": "1.0.0",
    "rhvoice-voice-michal-rus": "1.0.0",
    "rhvoice-voice-mikhail": "1.0.0",
    "rhvoice-voice-pavel": "1.0.0",
    "rhvoice-voice-ryhor-rus": "1.0.0",
    "rhvoice-voice-seva": "1.0.0",
    "rhvoice-voice-tatiana": "1.0.0",
    "rhvoice-voice-timofey": "1.0.0",
    "rhvoice-voice-umka": "1.0.0",
    "rhvoice-voice-victoria": "1.0.0",
    "rhvoice-voice-vitaliy": "1.0.0",
    "rhvoice-voice-vitaliy-ng": "1.0.0",
    "rhvoice-voice-vsevolod": "1.0.0",
    "rhvoice-voice-yuriy": "1.0.0",
}
RHVOICE_VOICE_LOCK_ENTRY = "rhvoice-voice-packs"
ESPEAK_VOICE_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-espeak/releases/tag/voicepacks-v1"
)
ESPEAK_VOICE_SOURCE_REVISION = "voicepacks-v1"
ESPEAK_VOICE_DATA_BUILD_RECIPE = "espeak-voice-pack-release-v1"
ESPEAK_VOICE_ASSET_VERSION = "1.0.1"
ESPEAK_VOICE_LOCK_ENTRY = "espeak-voice-packs"
PIPER_MODEL_SOURCE_URL = (
    "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1"
)
PIPER_MODEL_SOURCE_REVISION = "voicepacks-v1"
PIPER_MODEL_DATA_BUILD_RECIPE = "piper-model-release-v1"
PIPER_MODEL_ASSET_VERSION = "1.1.0"
PIPER_MODEL_LOCK_ENTRY = "piper-voice-packs"
# Option B: classic Piper model archives stay hosted on the immutable engine
# repository release; catalog data descriptors point directly at this base.
PIPER_MODEL_DATA_URL_BASE = (
    "https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/"
)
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
            "RHVoice voice-data directory holding voices/ and languages/; empty uses the engine default.",
            "data",
        ),
        _field(
            "default_voice",
            "string",
            "RHVoice voice-profile name loaded when a request omits the voice; empty lets the engine choose.",
            "voices",
        ),
        _field(
            "default_language",
            "string",
            "Fallback wire language (BCP-47) used when a request omits both voice and language.",
            "voices",
        ),
        _field(
            "punctuation",
            "string",
            "Default punctuation announcement when a client has not issued SET PUNCTUATION.",
            "prosody",
            enum=["default", "none", "some", "all"],
        ),
        _field(
            "capitals",
            "string",
            "Default capital-letter mode when a client has not issued SET CAP_LET_RECOGN.",
            "prosody",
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
            "Enable Rulex pronunciation lookup; requires either an explicit rulex_dictionary or a data_path with rulex/rulex.db.",
            "rulex",
            default=False,
        ),
        _field(
            "rulex_dictionary",
            "path",
            "Explicit path to the Rulex LMDB dictionary file; wins over data_path and must be unset when the catalog data asset is bound.",
            "rulex",
            default="",
        ),
        _field(
            "data_path",
            "path",
            "Directory containing the catalog newfon-rulex-data install (rulex/rulex.db and locale/); set by the catalog binding when installed.",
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
    "espeak": [
        _field(
            "voice_data_path",
            "path",
            "Parent directory containing classic espeak-data passed to espeak_Initialize; empty uses libespeak's compiled-in default.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Classic espeak voice name loaded when a request omits the voice; empty keeps libespeak's default.",
            "voices",
            default="default",
        ),
        _field(
            "default_language",
            "string",
            "Fallback wire language (BCP-47) used when a request omits both voice and language.",
            "voices",
            default="en",
        ),
        _field(
            "buflen_ms",
            "integer",
            "Internal synthesis chunk size in milliseconds passed to espeak_Initialize; 0 uses the engine default.",
            "latency",
            default=0,
            min=0,
        ),
        _field(
            "word_gap",
            "integer",
            "Inter-word gap in units of 10 ms (espeakWORDGAP); 0 disables the extra gap.",
            "prosody",
            default=0,
            min=0,
        ),
        _field(
            "punctuation",
            "string",
            "Default punctuation announcement when a client has not issued SET PUNCTUATION.",
            "prosody",
            default="none",
            enum=["none", "some", "all"],
        ),
        _field(
            "capitals",
            "integer",
            "Default capital-letter mode (0 none, 1 sound, 2 spell, >2 pitch rise in Hz) when a client has not issued SET CAP_LET_RECOGN.",
            "prosody",
            default=0,
            min=0,
        ),
        _field(
            "capital_pitch_rise",
            "integer",
            "Pitch-rise value (Hz) used for SET CAP_LET_RECOGN none; values 1 and 2 are coerced to 0.",
            "prosody",
            default=800,
            min=0,
        ),
        _field(
            "pitch_range_baseline",
            "integer",
            "Native espeakRANGE baseline mapped from SSIP PITCH_RANGE wire 0.",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "sound_icons_dir",
            "path",
            "Optional directory of SOUND_ICON clips (<name>.wav or .ogg); empty or missing disables clip lookup.",
            "data",
            default="",
        ),
        _field(
            "rate_min",
            "integer",
            "Minimum words-per-minute bound for the SSIP rate axis (wire -100).",
            "rate",
            default=80,
            min=1,
            max=3000,
        ),
        _field(
            "rate_normal",
            "integer",
            "Words-per-minute at SSIP rate wire 0.",
            "rate",
            default=175,
            min=1,
            max=3000,
        ),
        _field(
            "rate_max",
            "integer",
            "Maximum words-per-minute bound for the SSIP rate axis (wire +100).",
            "rate",
            default=450,
            min=1,
            max=3000,
        ),
    ],
    "espeak-ng": [
        _field(
            "voice_data_path",
            "path",
            "eSpeak NG voice data directory passed to espeak_ng_InitializePath; empty uses libespeak-ng's compiled-in default.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Catalogue voice name or BCP-47 tag loaded when a request omits the voice; empty keeps libespeak-ng's default.",
            "voices",
            default="English (America)",
        ),
        _field(
            "default_language",
            "string",
            "Fallback wire language (BCP-47) used when a request omits both voice and language.",
            "voices",
            default="en-US",
        ),
        _field(
            "buflen_ms",
            "integer",
            "Internal synthesis chunk size in milliseconds passed to espeak_ng_InitializeOutput; 0 uses the engine default.",
            "latency",
            default=0,
            min=0,
        ),
        _field(
            "word_gap",
            "integer",
            "Inter-word gap in units of 10 ms (espeakWORDGAP); 0 disables the extra gap.",
            "prosody",
            default=0,
            min=0,
        ),
        _field(
            "punctuation",
            "string",
            "Default punctuation announcement when a client has not issued SET PUNCTUATION.",
            "prosody",
            default="none",
            enum=["none", "some", "all"],
        ),
        _field(
            "capitals",
            "integer",
            "Default capital-letter mode (0 none, 1 sound, 2 spell, >2 pitch rise in Hz) when a client has not issued SET CAP_LET_RECOGN.",
            "prosody",
            default=0,
            min=0,
        ),
        _field(
            "capital_pitch_rise",
            "integer",
            "Pitch-rise value (Hz) used for SET CAP_LET_RECOGN none; values 1 and 2 are coerced to 0.",
            "prosody",
            default=800,
            min=0,
        ),
        _field(
            "pitch_range_baseline",
            "integer",
            "Native espeakRANGE baseline mapped from SSIP PITCH_RANGE wire 0.",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "sound_icons_dir",
            "path",
            "Optional directory of SOUND_ICON clips (<name>.wav or .ogg); empty or missing disables clip lookup.",
            "data",
            default="",
        ),
        _field(
            "voice_set",
            "string",
            "Variant overlay set exposed through X-VOICES: full (all on-disk variants) or curated (trimmed allowlist).",
            "voices",
            default="full",
            enum=["full", "curated"],
        ),
        _field(
            "rate_min",
            "integer",
            "Minimum words-per-minute bound for the SSIP rate axis (wire -100).",
            "rate",
            default=80,
            min=1,
            max=3000,
        ),
        _field(
            "rate_normal",
            "integer",
            "Words-per-minute at SSIP rate wire 0.",
            "rate",
            default=175,
            min=1,
            max=3000,
        ),
        _field(
            "rate_max",
            "integer",
            "Maximum words-per-minute bound for the SSIP rate axis (wire +100).",
            "rate",
            default=450,
            min=1,
            max=3000,
        ),
    ],
    "piper-streaming": [
        _field(
            "models_path",
            "path",
            "Directory scanned for pre-split streaming Piper voice bundles; empty probes the documented user and system model directories.",
            "models",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Streaming voice name (the sidecar stem) loaded when a request omits the voice; empty selects the first catalogue entry.",
            "voices",
            default="",
        ),
        _field(
            "default_language",
            "string",
            "Fallback wire language (BCP-47) used when a request omits both voice and language.",
            "voices",
            default="",
        ),
        _field(
            "num_threads",
            "integer",
            "ONNX Runtime intra-op thread count for VITS inference; values <= 0 select the default of 4.",
            "latency",
            default=4,
            min=0,
        ),
        _field(
            "preload_voices",
            "string_list",
            "Voice names to warm at init; omitted under lazy selects no warm-up, omitted under eager warms the default/first voice, and an explicit empty list disables preloading.",
            "voices",
        ),
        _field(
            "load",
            "string",
            "Model load policy: lazy opens no ONNX sessions at init; eager warms the configured default/first or preload_voices.",
            "runtime",
            default="eager",
            enum=["lazy", "eager"],
        ),
    ],
    "granit": [
        _field(
            "data_path",
            "path",
            "Per-user engine data root for voice packs (<data_path>/<pack>/) and optional dictionary overlays (<data_path>/dicts/); empty resolves to $XDG_DATA_HOME/voicego/engines/granit/data.",
            "data",
            default="",
        ),
        _field(
            "voices_dir",
            "path",
            "Optional voices root override; empty uses GRANIT_VOICES_DIR, VOICEGO_VOICES_DIR, then data_path.",
            "data",
            default="",
        ),
        _field(
            "dict_dir",
            "path",
            "Optional dictionary overlay directory; empty probes GRANIT_DICT_DIR, bundled dicts beside the plugin binary, <data_path>/dicts and per-user voicego dicts directories.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Voice pack id used when a request omits the voice; empty selects miron16ct, then miron16, then miron11, then the first installed pack.",
            "voices",
            default="miron16ct",
        ),
        _field(
            "default_preset",
            "string",
            "Timbre preset applied to voices without a voice_presets entry.",
            "prosody",
            default="neutral",
            enum=[
                "neutral", "warm", "bright", "deep", "soft", "open",
                "young", "older", "breath", "whisper", "female",
            ],
        ),
        _field(
            "voice_presets",
            "table",
            "Optional per-voice timbre presets keyed by pack id (miron16ct, miron16, miron11).",
            "prosody",
        ),
    ],
    "lumen": [
        _field(
            "voices_dir",
            "path",
            "Optional voices root override; empty resolves data_path, then LUMEN_VOICES_DIR and default roots.",
            "data",
            default="",
        ),
        _field(
            "data_path",
            "path",
            "Per-user engine data root for voice packs (<data_path>/<pack>/); empty resolves to $XDG_DATA_HOME/voicego/engines/lumen/data.",
            "data",
            default="",
        ),
        _field(
            "dict_dir",
            "path",
            "Optional dictionary overlay file, directory or ':'-separated list applied by the engine.",
            "data",
            default="",
        ),
        _field(
            "dict_path",
            "path",
            "Accepted alias for dict_dir; set at most one.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Voice pack id used when a request omits the voice; empty selects yar_premium, yar, kira_premium, kira, mila_premium, mila, then the first installed pack.",
            "voices",
            default="yar_premium",
        ),
        _field(
            "default_preset",
            "string",
            "Timbre preset applied to voices without a voice_presets entry.",
            "prosody",
            default="neutral",
            enum=[
                "neutral", "warm", "bright", "soft", "young", "deep",
                "radio", "resonant", "whisper", "velvet", "warmbreath",
                "softlow",
            ],
        ),
        _field(
            "voice_presets",
            "table",
            "Optional per-voice timbre presets keyed by pack id.",
            "prosody",
        ),
        _field(
            "voice_tones",
            "table",
            "Optional per-voice tone overrides keyed by pack id (0.5 to 2.0).",
            "prosody",
        ),
        _field(
            "output_rate",
            "integer",
            "Engine output sample rate: 0 native, or 22050/48000 where the pack supports it.",
            "audio",
            default=0,
            enum=[0, 22050, 48000],
        ),
        _field(
            "normalize",
            "boolean",
            "Enable utterance peak normalization (0.92); buffers the utterance before the first callback.",
            "prosody",
            default=False,
        ),
        _field(
            "early_stream",
            "boolean",
            "Enable phrase-wise early streaming (LUMEN_TTS_PARAM_EARLY_STREAM): lower first-chunk latency on long text; duration may differ ~0.3-2.5% from offline.",
            "prosody",
            default=False,
        ),
        _field(
            "tone",
            "number",
            "Engine voice tone in [0.5, 2.0]; 1.0 neutral.",
            "prosody",
            default=1.0,
            min=0.5,
            max=2.0,
        ),
        _field(
            "formant_shift",
            "number",
            "Formant shift override in [0.75, 1.35]; overrides the selected preset.",
            "prosody",
            min=0.75,
            max=1.35,
        ),
        _field(
            "brightness_db",
            "number",
            "High-shelf brightness override in [-12, 12] dB.",
            "prosody",
            min=-12,
            max=12,
        ),
        _field(
            "warmth_db",
            "number",
            "Low-shelf warmth override in [-12, 12] dB.",
            "prosody",
            min=-12,
            max=12,
        ),
        _field(
            "resonance_db",
            "number",
            "Resonance peak override in [-12, 12] dB.",
            "prosody",
            min=-12,
            max=12,
        ),
        _field(
            "breathiness",
            "number",
            "Aspiration-noise override in [0, 1].",
            "prosody",
            min=0,
            max=1,
        ),
        _field(
            "dsp_smooth",
            "number",
            "Classical spectral smoother level in [0, 1]; values above 0 buffer the utterance.",
            "prosody",
            default=0.0,
            min=0,
            max=1,
        ),
        _field(
            "duration_scale",
            "number",
            "Unit duration scale in [0.25, 4]; engine default 1.15.",
            "prosody",
            default=1.15,
            min=0.25,
            max=4,
        ),
        _field(
            "chunk_samples",
            "integer",
            "PCM callback chunk size in samples.",
            "latency",
            default=512,
            min=64,
            max=8192,
        ),
        _field(
            "threads",
            "integer",
            "Unit-selection thread count; 0 selects the engine default (available CPUs capped at 8).",
            "latency",
            default=0,
            min=0,
            max=64,
        ),
        _field(
            "beam_width",
            "integer",
            "Selection beam width; 0 selects the engine default of 32.",
            "latency",
            default=0,
            min=0,
            max=256,
        ),
        _field(
            "top_k",
            "integer",
            "Selection top-k candidate count; 0 selects the engine default of 160.",
            "latency",
            default=0,
            min=0,
            max=1024,
        ),
        _field(
            "crossfade_samples",
            "integer",
            "PCM chunk crossfade samples; 0 selects the engine default.",
            "latency",
            default=0,
            min=0,
            max=4096,
        ),
    ],
    "vesper": [
        _field(
            "voices_dir",
            "path",
            "Optional voices root override; empty resolves data_path, then VESPER_VOICES_DIR and default roots.",
            "data",
            default="",
        ),
        _field(
            "data_path",
            "path",
            "Per-user engine data root for voice banks (<data_path>/<voice>/<voice>.vspk); empty resolves to $XDG_DATA_HOME/voicego/engines/vesper/data.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Bank id used when a request omits the voice; empty selects mark, then taya, then the first discovered bank.",
            "voices",
            default="mark",
        ),
        _field(
            "backend",
            "string",
            "Synthesis backend: auto (native bank when present, formant fallback otherwise), native/pack (require a native bank), or formant (fallback only).",
            "runtime",
            default="auto",
            enum=["auto", "native", "pack", "formant"],
        ),
        _field(
            "tone",
            "number",
            "Engine spectral tilt in [-1.0, 1.0] (negative dark, positive bright).",
            "prosody",
            default=0.0,
            min=-1.0,
            max=1.0,
        ),
        _field(
            "voice_tones",
            "table",
            "Optional per-voice tone overrides keyed by bank id.",
            "prosody",
        ),
        _field(
            "default_preset",
            "string",
            "Native timbre persona for banks without a voice_presets entry.",
            "prosody",
            default="neutral",
            enum=[
                "neutral", "warm", "bright", "soft", "young", "deep",
                "radio", "resonant", "whisper", "velvet", "warmbreath",
                "softlow", "older", "breath", "open",
            ],
        ),
        _field(
            "voice_presets",
            "table",
            "Optional per-voice timbre personas keyed by bank id.",
            "prosody",
        ),
        _field(
            "breath",
            "number",
            "Aspiration-noise amount in [0, 1] (0 off).",
            "prosody",
            default=0.0,
            min=0,
            max=1,
        ),
        _field(
            "voice_breaths",
            "table",
            "Optional per-voice breath overrides keyed by bank id.",
            "prosody",
        ),
        _field(
            "formant_scale",
            "number",
            "Vocal-tract scale: 0 keeps natural formants, otherwise [0.7, 1.5].",
            "prosody",
            default=0.0,
            min=0,
            max=1.5,
        ),
        _field(
            "voice_formant_scales",
            "table",
            "Optional per-voice formant_scale overrides keyed by bank id.",
            "prosody",
        ),
        _field(
            "dict_dir",
            "path",
            "Optional dictionary directory layer; empty leaves VESPER_DICT_DIR in control.",
            "data",
            default="",
        ),
        _field(
            "dict_path",
            "path",
            "Optional ':'-separated list of dictionary files/directories loaded after dict_dir.",
            "data",
            default="",
        ),
    ],
    "zarya": [
        _field(
            "data_path",
            "path",
            "Per-user engine data root for voice packs (<data_path>/<pack>/) and optional dictionary overlays (<data_path>/dicts/); empty resolves to $XDG_DATA_HOME/voicego/engines/zarya/data.",
            "data",
            default="",
        ),
        _field(
            "voices_dir",
            "path",
            "Optional voices root override; empty uses ZARYA_VOICES_DIR, ZARYA_VOICE_DIR, VOICEGO_VOICES_DIR, then data_path.",
            "data",
            default="",
        ),
        _field(
            "dict_path",
            "path",
            "Optional dictionary overlay file or directory passed as params.dict_path; empty probes bundled dicts beside the plugin binary, <data_path>/dicts and per-user voicego dicts directories unless ZARYA_DICT_DIR is set.",
            "data",
            default="",
        ),
        _field(
            "dict_dir",
            "path",
            "Accepted alias for dict_path; set at most one.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Voice pack id used when a request omits the voice; empty selects sonya, then the first installed pack.",
            "voices",
            default="sonya",
        ),
        _field(
            "default_preset",
            "string",
            "Timbre preset/persona applied to voices without a voice_presets entry.",
            "prosody",
            default="neutral",
            enum=[
                "neutral", "warm", "bright", "soft", "young", "deep",
                "radio", "resonant", "whisper", "velvet", "warmbreath",
                "softlow",
            ],
        ),
        _field(
            "voice_presets",
            "table",
            "Optional per-voice timbre presets keyed by pack id.",
            "prosody",
        ),
        _field(
            "tone",
            "number",
            "Engine spectral tilt in [-1.0, 1.0] (negative dark, positive bright).",
            "prosody",
            default=0.0,
            min=-1.0,
            max=1.0,
        ),
        _field(
            "voice_tones",
            "table",
            "Optional per-voice tone overrides keyed by pack id.",
            "prosody",
        ),
        _field(
            "pitch_semitones",
            "number",
            "Pitch-offset style override in [-5, 7] semitones; overrides the selected preset.",
            "prosody",
            min=-5,
            max=7,
        ),
        _field(
            "formant_scale",
            "number",
            "Formant-envelope scale override in [0.90, 1.10]; overrides the selected preset.",
            "prosody",
            min=0.90,
            max=1.10,
        ),
        _field(
            "eq_low_db",
            "number",
            "Low-shelf EQ override in [-3, 3] dB (~200 Hz).",
            "prosody",
            min=-3,
            max=3,
        ),
        _field(
            "eq_presence_db",
            "number",
            "Presence-peak EQ override in [-2.5, 2.5] dB (~3 kHz).",
            "prosody",
            min=-2.5,
            max=2.5,
        ),
        _field(
            "eq_high_db",
            "number",
            "High-shelf EQ override in [-3, 3] dB (~5 kHz).",
            "prosody",
            min=-3,
            max=3,
        ),
        _field(
            "breath_db",
            "number",
            "Breath-noise level override: 0 disables, or [-30, -12] dB relative to voiced RMS.",
            "prosody",
            min=-30,
            max=0,
        ),
        _field(
            "pause_scale",
            "number",
            "Pause-duration multiplier override in [0.5, 1.5].",
            "prosody",
            min=0.5,
            max=1.5,
        ),
        _field(
            "chunk_samples",
            "integer",
            "PCM callback chunk size in samples requested from the engine (256 is the low-latency setting).",
            "latency",
            default=512,
            min=64,
            max=8192,
        ),
    ],
    "largo": [
        _field(
            "data_path",
            "path",
            "Per-user engine data root for .lgp voice packs (<data_path>/<pack>/<pack>.lgp) and optional dictionary overlays (<data_path>/dicts/); empty resolves to $XDG_DATA_HOME/voicego/engines/largo/data.",
            "data",
            default="",
        ),
        _field(
            "voices_dir",
            "path",
            "Optional voices root override; empty uses LARGO_VOICES_DIR, VOICEGO_VOICES_DIR, then data_path.",
            "data",
            default="",
        ),
        _field(
            "dict_path",
            "path",
            "Optional dictionary overlay file or directory passed as params.dict_path; empty probes bundled dicts beside the plugin binary, <data_path>/dicts and per-user voicego dicts directories unless LARGO_DICT_DIR is set.",
            "data",
            default="",
        ),
        _field(
            "dict_dir",
            "path",
            "Accepted alias for dict_path; set at most one.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Voice pack id used when a request omits the voice; empty selects lina, then dan, then the first installed pack.",
            "voices",
            default="lina",
        ),
        _field(
            "default_preset",
            "string",
            "Timbre preset/persona applied to voices without a voice_presets entry.",
            "prosody",
            default="neutral",
            enum=[
                "neutral", "warm", "bright", "soft", "young", "deep",
                "radio", "resonant", "whisper", "velvet", "warmbreath",
                "softlow",
            ],
        ),
        _field(
            "voice_presets",
            "table",
            "Optional per-voice timbre presets keyed by pack id.",
            "prosody",
        ),
        _field(
            "tone",
            "number",
            "Engine spectral tilt in [-1.0, 1.0] (negative dark, positive bright).",
            "prosody",
            default=0.0,
            min=-1.0,
            max=1.0,
        ),
        _field(
            "voice_tones",
            "table",
            "Optional per-voice tone overrides keyed by pack id.",
            "prosody",
        ),
        _field(
            "pitch_semitones",
            "number",
            "Pitch-offset style override in [-5, 7] semitones; overrides the selected preset.",
            "prosody",
            min=-5,
            max=7,
        ),
        _field(
            "formant_scale",
            "number",
            "Formant-envelope scale override in [0.90, 1.10]; overrides the selected preset.",
            "prosody",
            min=0.90,
            max=1.10,
        ),
        _field(
            "eq_low_db",
            "number",
            "Low-shelf EQ override in [-3, 3] dB (~200 Hz).",
            "prosody",
            min=-3,
            max=3,
        ),
        _field(
            "eq_presence_db",
            "number",
            "Presence-peak EQ override in [-2.5, 2.5] dB (~3 kHz).",
            "prosody",
            min=-2.5,
            max=2.5,
        ),
        _field(
            "eq_high_db",
            "number",
            "High-shelf EQ override in [-3, 3] dB (~5 kHz).",
            "prosody",
            min=-3,
            max=3,
        ),
        _field(
            "breath_db",
            "number",
            "Breath-noise level override: 0 disables, or [-30, -12] dB relative to voiced RMS.",
            "prosody",
            min=-30,
            max=0,
        ),
        _field(
            "pause_scale",
            "number",
            "Pause-duration multiplier override in [0.5, 1.5].",
            "prosody",
            min=0.5,
            max=1.5,
        ),
        _field(
            "chunk_samples",
            "integer",
            "PCM callback chunk size in samples requested from the engine (256 is the low-latency setting).",
            "latency",
            default=512,
            min=64,
            max=8192,
        ),
    ],
    "kadet": [
        _field(
            "data_path",
            "path",
            "Per-user engine data root for voice packs (<data_path>/<pack>/) and optional dictionary overlays (<data_path>/dicts/); empty resolves to $XDG_DATA_HOME/voicego/engines/kadet/data.",
            "data",
            default="",
        ),
        _field(
            "voices_dir",
            "path",
            "Optional voices root override; empty uses KADET_VOICES_DIR, KADET_VOICE_DIR, VOICEGO_VOICES_DIR, then data_path.",
            "data",
            default="",
        ),
        _field(
            "dict_path",
            "path",
            "Optional dictionary file or directory passed as params.dict_path; empty probes bundled dicts beside the plugin binary, <data_path>/dicts and per-user voicego dicts directories unless KADET_DICT_DIR is set.",
            "data",
            default="",
        ),
        _field(
            "dict_dir",
            "path",
            "Accepted alias for dict_path; set at most one.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Voice pack id used when a request omits the voice; empty selects egor, then the first installed pack.",
            "voices",
            default="egor",
        ),
        _field(
            "early_stream",
            "boolean",
            "Document that the engine streams PCM as soon as chunks are finalized (always on); keep true for out-of-box low latency.",
            "latency",
            default=True,
        ),
        _field(
            "chunk_samples",
            "integer",
            "PCM callback chunk size in samples requested from the engine (256 is the low-latency setting).",
            "latency",
            default=1024,
            min=64,
            max=65536,
        ),
        _field(
            "speed",
            "integer",
            "Native speed grid value (0..100, default 50); effective rate is max(0.3, speed/50).",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "pitch",
            "integer",
            "Native pitch grid value (0..100, default 50); pitch factor is 1 + (pitch-50)/250.",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "volume",
            "integer",
            "Native volume grid value (0..100, default 100); linear factor is max(0.1, volume/100).",
            "audio",
            default=100,
            min=0,
            max=100,
        ),
        _field(
            "rate",
            "number",
            "Optional multiplicative rate factor override mapped to speed as round(rate*50).",
            "prosody",
            min=0.2,
            max=4.0,
        ),
        _field(
            "pitch_scale",
            "number",
            "Optional multiplicative pitch factor override mapped to pitch as round(50+(pitch_scale-1)*250).",
            "prosody",
            min=0.5,
            max=2.0,
        ),
        _field(
            "volume_scale",
            "number",
            "Optional multiplicative volume factor override mapped to volume as round(volume_scale*100).",
            "audio",
            min=0.0,
            max=2.0,
        ),
        _field(
            "lang",
            "string",
            "Default frontend language: ru or uk; an explicit uk request selects Ukrainian.",
            "text",
            default="ru",
            enum=["ru", "uk"],
        ),
        _field(
            "variant",
            "string",
            "Latin reading variant: latin or pseudo.",
            "text",
            default="latin",
            enum=["latin", "pseudo"],
        ),
        _field(
            "dict_on",
            "boolean",
            "Apply loaded dictionaries.",
            "text",
            default=True,
        ),
        _field(
            "abbreviations",
            "boolean",
            "Expand vowel-less abbreviations to letter names.",
            "text",
            default=True,
        ),
        _field(
            "single_preposition",
            "boolean",
            "Preserve single-letter prepositions instead of naming the letter.",
            "text",
            default=True,
        ),
        _field(
            "punctuation_level",
            "integer",
            "Symbol/punctuation reading level: 0 none, 1 some, 2 most, 3 all.",
            "text",
            default=0,
            min=0,
            max=3,
        ),
        _field(
            "number_size",
            "integer",
            "Distinct-digit threshold above which numbers are read digit-by-digit (0 selects the engine default 12).",
            "text",
            default=12,
            min=0,
            max=1000000,
        ),
        _field(
            "word_pause_ms",
            "integer",
            "Word pause length in milliseconds.",
            "prosody",
            default=10,
            min=0,
            max=10000,
        ),
        _field(
            "comma_pause_ms",
            "integer",
            "Comma pause length in milliseconds.",
            "prosody",
            default=50,
            min=0,
            max=10000,
        ),
        _field(
            "dot_pause_ms",
            "integer",
            "Dot pause length in milliseconds.",
            "prosody",
            default=100,
            min=0,
            max=10000,
        ),
    ],
    "tremola": [
        _field(
            "data_path",
            "path",
            "Per-user engine data root for the full Tremola voice pack (<data_path>/full/); empty resolves to $XDG_DATA_HOME/voicego/engines/tremola/data.",
            "data",
            default="",
        ),
        _field(
            "voices_dir",
            "path",
            "Optional voices/pack root override; empty uses TREMOLA_VOICES_DIR, TREMOLA_PACK_DIR, TREMOLA_PACKS_DIR, VOICEGO_VOICES_DIR, then data_path.",
            "data",
            default="",
        ),
        _field(
            "dict_path",
            "path",
            "Optional user stress dictionary file or directory passed as params.dict_path; empty uses TREMOLA_DICT_DIR when set.",
            "data",
            default="",
        ),
        _field(
            "dict_dir",
            "path",
            "Accepted alias for dict_path; set at most one.",
            "data",
            default="",
        ),
        _field(
            "default_voice",
            "string",
            "Voice preset id used when a request omits the voice; empty selects the pack default (diktor), then the first voice.",
            "voices",
            default="diktor",
        ),
        _field(
            "early_stream",
            "boolean",
            "The engine streams PCM clause-incrementally as soon as each clause is rendered (always on); keep true for out-of-box low latency.",
            "latency",
            default=True,
        ),
        _field(
            "chunk_samples",
            "integer",
            "PCM callback chunk size in samples requested from the engine (256 is the C ABI low-latency setting).",
            "latency",
            default=1024,
            min=64,
            max=65536,
        ),
        _field(
            "speed",
            "integer",
            "Native speed grid value (0..100, default 50); continuous rate is max(0.3, speed/50).",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "pitch",
            "integer",
            "Native pitch grid value (0..100, default 50); 50 maps to tuning 1000 and the pitch factor is 1 + (pitch-50)/250.",
            "prosody",
            default=50,
            min=0,
            max=100,
        ),
        _field(
            "volume",
            "integer",
            "Native volume grid value (0..100, default 100); 0 mutes and the linear factor is volume/100.",
            "audio",
            default=100,
            min=0,
            max=100,
        ),
        _field(
            "rate",
            "number",
            "Optional multiplicative rate factor override mapped to speed as round(rate*50).",
            "prosody",
            min=0.2,
            max=4.0,
        ),
        _field(
            "pitch_scale",
            "number",
            "Optional multiplicative pitch factor override mapped to pitch as round(50+(pitch_scale-1)*250).",
            "prosody",
            min=0.5,
            max=2.0,
        ),
        _field(
            "volume_scale",
            "number",
            "Optional multiplicative volume factor override mapped to volume as round(volume_scale*100).",
            "audio",
            min=0.0,
            max=2.0,
        ),
        _field(
            "engine",
            "string",
            "Engine path override passed as params.engine.",
            "prosody",
            default="auto",
            enum=["auto", "allophon", "builtin"],
        ),
        _field(
            "dict_on",
            "boolean",
            "Apply the configured user dictionary; false clears dict_path.",
            "text",
            default=True,
        ),
        _field(
            "lang",
            "string",
            "Pack language (Russian only).",
            "text",
            default="ru",
            enum=["ru"],
        ),
        _field(
            "timbre",
            "integer",
            "Optional timbre preset override 0..9; unset keeps the voice preset default.",
            "prosody",
            min=0,
            max=9,
        ),
        _field(
            "tuning",
            "integer",
            "Optional tuning 0..2000 (default 1000); tuning/20 maps to the C ABI pitch grid (50 = tuning 1000).",
            "prosody",
            default=1000,
            min=0,
            max=2000,
        ),
    ],
}

VOICES_META: dict[str, dict[str, Any]] = {
    "rhvoice": {"mode": "dynamic"},
    "piper": {"mode": "dynamic"},
    "newfon": {"mode": "enumerated", "items": [dict(v) for v in NEWFON_VOICES]},
}

VOICES_META["espeak"] = {"mode": "dynamic"}
VOICES_META["espeak-ng"] = {"mode": "dynamic"}
VOICES_META["piper-streaming"] = {"mode": "dynamic"}
VOICES_META["granit"] = {"mode": "dynamic"}
VOICES_META["lumen"] = {"mode": "dynamic"}
VOICES_META["vesper"] = {"mode": "dynamic"}
VOICES_META["zarya"] = {"mode": "dynamic"}
VOICES_META["kadet"] = {"mode": "dynamic"}
VOICES_META["largo"] = {"mode": "dynamic"}
VOICES_META["tremola"] = {"mode": "dynamic"}
MANIFEST_SCHEMA_VERSIONS: dict[str, int] = {
    "rhvoice": 2,
    "piper": 2,
    "newfon": 2,
    "espeak": 2,
    "espeak-ng": 2,
    "piper-streaming": 2,
    # Schema 2 carries the granit voice-pack asset contract and the catalog
    # data descriptors for the three Miron VGV1 packs.
    "granit": 2,
    "lumen": 2,
    "vesper": 2,
    "zarya": 2,
    "kadet": 2,
    "largo": 2,
    "tremola": 2,
}


def _catalog_model_requirement() -> dict[str, Any]:
    return {
        "id": "piper_models",
        "kind": "model_dir",
        "config_key": "models_path",
        "default": PIPER_MODELS_DEFAULT,
        "provided_by": ["catalog", "user"],
        "format": "Piper VITS bundle directories containing <voice>.onnx, tokens.txt and espeak-ng-data/",
        "size_hint": "64 MB or more per voice bundle",
        "hint_url": PIPER_MODEL_SOURCE_URL,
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
            "id": "rhvoice_data",
            "kind": "voice_data",
            "config_key": "data_path",
            "default": RHVOICE_DATA_DEFAULT,
            "provided_by": ["system", "user", "catalog"],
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
        {"if_file": "lib/libstdc++.so.6", "entry": _bundled_library(
            "piper_libstdcxx_so6", "libstdc++.so.6", "lib/libstdc++.so.6"
        )},
        {"if_file": "lib/libgcc_s.so.1", "entry": _bundled_library(
            "piper_libgcc_s_so1", "libgcc_s.so.1", "lib/libgcc_s.so.1"
        )},
        {"entry": _catalog_model_requirement()},
    ],
    "newfon": [
        {"entry": {
            "id": "newfon_data",
            "kind": "data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": True,
        }},
    ],
    "espeak": [
        {"entry": {
            "id": "espeak_data",
            "kind": "voice_data",
            "config_key": "voice_data_path",
            "default": "",
            "provided_by": ["system", "user", "catalog"],
            "system_packages": {
                "debian": "espeak-data",
                "arch": "espeak",
                "fedora": "espeak",
            },
            "optional": False,
        }},
    ],
    "espeak-ng": [
        {"entry": _bundled_library(
            "libespeak-ng", "libespeak-ng.so.1", "lib/libespeak-ng.so.1"
        )},
        {"entry": {
            "id": "espeak_ng_data",
            "kind": "voice_data",
            "config_key": "voice_data_path",
            "default": "",
            "provided_by": ["system", "user", "catalog"],
            "system_packages": {
                "debian": "espeak-ng-data",
                "arch": "espeak-ng",
                "fedora": "espeak-ng",
            },
            "optional": False,
        }},
    ],
    "piper-streaming": [
        {"entry": _bundled_library(
            "piper_streaming_libespeak_ng", "libespeak-ng.so.1", "lib/libespeak-ng.so.1"
        )},
        {"entry": _bundled_library(
            "piper_streaming_libonnxruntime", "libonnxruntime.so", "lib/libonnxruntime.so"
        )},
        {"entry": {
            "id": "piper_streaming_models",
            "kind": "model_dir",
            "config_key": "models_path",
            "default": "~/.local/share/voicego/models-streaming",
            "provided_by": ["catalog", "user"],
            "format": (
                "pre-split Piper VITS streaming bundle directories containing "
                "encoder.onnx, decoder.onnx, tokens.txt, one *.onnx.json sidecar, "
                "split.json and espeak-ng-data/"
            ),
            "size_hint": "65 MB or more per voice bundle",
            "hint_url": PIPER_STREAMING_VOICE_SOURCE_URL,
            "optional": False,
        }},
    ],
    "granit": [
        {"entry": {
            "id": GRANIT_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
    "lumen": [
        {"entry": {
            "id": LUMEN_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
    "vesper": [
        {"entry": {
            "id": VESPER_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
    "zarya": [
        {"entry": {
            "id": ZARYA_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
    "kadet": [
        {"entry": {
            "id": KADET_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
    "largo": [
        {"entry": {
            "id": LARGO_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
    "tremola": [
        {"entry": {
            "id": TREMOLA_VOICE_REQUIREMENT_ID,
            "kind": "voice_data",
            "config_key": "data_path",
            "default": "",
            "provided_by": ["catalog", "user"],
            "optional": False,
        }},
    ],
}

def _data_asset_common(
    *,
    asset_id: str,
    kind: str,
    asset_version: str,
    requires_plugin: str,
    display_name: str,
    description: str,
    license_info: dict[str, str],
    tags: list[str],
    install_path: str,
    source_url: str,
    source_revision: str,
    build_recipe: str,
    requires: list[str] | None = None,
    recommended: bool = False,
    min_voicego: str = MIN_VOICEGO,
    language: str | None = None,
    voice: str | None = None,
) -> dict[str, Any]:
    descriptor: dict[str, Any] = {
        "id": asset_id,
        "kind": kind,
        "asset_version": asset_version,
        "requires_plugin": requires_plugin,
        "min_voicego": min_voicego,
        "display_name": display_name,
        "description": description,
        "recommended": recommended,
        "tags": list(tags),
        "license": license_info["license"],
        "license_url": license_info["license_url"],
        "license_class": license_info["license_class"],
        "source_url": source_url,
        "source_revision": source_revision,
        "build_recipe": build_recipe,
        "requires": list(requires or []),
        "conflicts": [],
        "replaces": [],
        "install_path": install_path,
    }
    if language is not None:
        descriptor["language"] = language
    if voice is not None:
        descriptor["voice"] = voice
    return descriptor


def _rhvoice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = [
        _data_asset_common(
            asset_id=RHVOICE_LANGUAGE_ID,
            kind="language",
            asset_version=RHVOICE_VOICE_ASSET_VERSIONS[RHVOICE_LANGUAGE_ID],
            requires_plugin=RHVOICE_REQUIRES_PLUGIN,
            display_name="RHVoice Russian language data",
            description=(
                "Russian language data for RHVoice (language.info, phonemes, "
                "labelling, phrasing, pitch modifiers and FST rules) from "
                "pinned RHVoice 1.18.5 data."
            ),
            license_info=RHVOICE_LANGUAGE_LICENSE,
            tags=["data", "language", "rhvoice", "ru"],
            install_path=RHVOICE_LANGUAGE_INSTALL_PATH,
            source_url=RHVOICE_VOICE_SOURCE_URL,
            source_revision=RHVOICE_VOICE_SOURCE_REVISION,
            build_recipe=RHVOICE_VOICE_DATA_BUILD_RECIPE,
            recommended=True,
            language="ru",
        )
    ]
    for slug, profile_name in RHVOICE_RUSSIAN_VOICES:
        license_info = RHVOICE_VOICE_LICENSES.get(
            slug,
            {
                "license": "Unknown (see RHVoice voicepack release metadata)",
                "license_class": "unknown",
                "license_url": RHVOICE_SOURCE_URL,
            },
        )
        templates.append(
            _data_asset_common(
                asset_id=f"rhvoice-voice-{slug}",
                kind="voice",
                asset_version=RHVOICE_VOICE_ASSET_VERSIONS[f"rhvoice-voice-{slug}"],
                requires_plugin=RHVOICE_REQUIRES_PLUGIN,
                display_name=f"RHVoice Russian voice: {profile_name}",
                description=(
                    f"Russian RHVoice voice profile {profile_name} (voice.info, "
                    "voice.params and 16/24 kHz samples) from pinned RHVoice "
                    "1.18.5 data."
                ),
                license_info=license_info,
                tags=["data", "voice", "rhvoice", "ru", slug],
                install_path=f"voices/{slug}",
                source_url=RHVOICE_VOICE_SOURCE_URL,
                source_revision=RHVOICE_VOICE_SOURCE_REVISION,
                build_recipe=RHVOICE_VOICE_DATA_BUILD_RECIPE,
                requires=[RHVOICE_LANGUAGE_ID],
                recommended=(slug == "irina"),
                language="ru",
                voice=profile_name,
            )
        )
    return templates


def _espeak_asset_templates() -> list[dict[str, Any]]:
    return [
        _data_asset_common(
            asset_id=ESPEAK_DATA_ASSET_ID,
            kind="data",
            asset_version=ESPEAK_VOICE_ASSET_VERSION,
            requires_plugin=ESPEAK_REQUIRES_PLUGIN,
            display_name="Classic eSpeak data (1.48)",
            description=(
                "Classic eSpeak 1.48.15 data tree (phondata, dictionaries, "
                "intonations and voice definitions) for the classic eSpeak "
                "engine."
            ),
            license_info={
                "license": "GPL-3.0-or-later",
                "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
                "license_class": "free",
            },
            tags=["data", "espeak", "classic"],
            install_path="espeak-data",
            source_url=ESPEAK_VOICE_SOURCE_URL,
            source_revision=ESPEAK_VOICE_SOURCE_REVISION,
            build_recipe=ESPEAK_VOICE_DATA_BUILD_RECIPE,
            recommended=True,
        )
    ]


def _newfon_asset_templates() -> list[dict[str, Any]]:
    return [
        _data_asset_common(
            asset_id=NEWFON_DATA_ASSET_ID,
            kind="data",
            asset_version=NEWFON_DATA_ASSET_VERSION,
            requires_plugin=NEWFON_REQUIRES_PLUGIN,
            display_name="Newfon Rulex data",
            description=(
                "Newfon Rulex dictionary (rulex.db) and ru_RU.KOI8-R locale "
                "data installed under the engine data directory."
            ),
            license_info={
                "license": "MIT AND LGPL-2.1-only AND GPL-2.0-only AND OpenLDAP-2.8",
                "license_url": NEWFON_SOURCE_URL,
                "license_class": "free",
            },
            tags=["data", "newfon", "ru", "rulex"],
            install_path="rulex",
            source_url=NEWFON_SOURCE_URL,
            source_revision=NEWFON_SOURCE_REVISION,
            build_recipe=NEWFON_DATA_BUILD_RECIPE,
            recommended=False,
            min_voicego=ENGINE_MIN_VOICEGO["newfon"],
        )
    ]


def _espeak_ng_asset_templates() -> list[dict[str, Any]]:
    return [
        _data_asset_common(
            asset_id=ESPEAK_NG_DATA_ASSET_ID,
            kind="data",
            asset_version=ESPEAK_NG_ASSET_VERSION,
            requires_plugin=ESPEAK_NG_REQUIRES_PLUGIN,
            display_name="eSpeak NG data (1.52)",
            description=(
                "eSpeak NG 1.52.0 data tree (phondata, dictionaries, "
                "intonations and voice definitions) installed as espeak-ng-data."
            ),
            license_info={
                "license": "GPL-3.0-or-later",
                "license_url": "https://www.gnu.org/licenses/gpl-3.0.html",
                "license_class": "free",
            },
            tags=["data", "espeak-ng"],
            install_path="espeak-ng-data",
            source_url=ESPEAK_NG_SOURCE_URL,
            source_revision=ESPEAK_NG_SOURCE_REVISION,
            build_recipe=ESPEAK_NG_DATA_BUILD_RECIPE,
            # Mirror classic espeak-data: a recommended install must produce a
            # usable engine, so the data asset is selected by --recommended.
            recommended=True,
            min_voicego=ENGINE_MIN_VOICEGO["espeak-ng"],
        )
    ]


def _granit_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display, sample_rate in GRANIT_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"granit-voice-{pack}",
                kind="voice",
                asset_version=GRANIT_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Granit Russian voice: {display}",
                description=(
                    f"Granit VGV1 voice pack {pack} ({display}, "
                    f"{sample_rate} Hz) installed under the engine data "
                    "directory as a Miron voice pack."
                ),
                license_info=GRANIT_VOICE_LICENSE,
                tags=["data", "voice", "granit", "ru", pack],
                install_path=pack,
                source_url=GRANIT_VOICE_SOURCE_URL,
                source_revision=GRANIT_VOICE_SOURCE_REVISION,
                build_recipe=GRANIT_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["granit"],
                language="ru",
                voice=pack,
            )
        )
    return templates


def _lumen_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display in LUMEN_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"lumen-voice-{pack}",
                kind="voice",
                asset_version=LUMEN_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Lumen Russian voice: {display}",
                description=(
                    f"Lumen voice pack {pack} ({display}, 22050 Hz) installed "
                    "under the engine data directory as a Lumen voice pack."
                ),
                license_info=LUMEN_VOICE_LICENSE,
                tags=["data", "voice", "lumen", "ru", pack],
                install_path=pack,
                source_url=LUMEN_VOICE_SOURCE_URL,
                source_revision=LUMEN_VOICE_SOURCE_REVISION,
                build_recipe=LUMEN_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["lumen"],
                language="ru",
                voice=pack,
            )
        )
    return templates


def _vesper_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display in VESPER_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"vesper-voice-{pack}",
                kind="voice",
                asset_version=VESPER_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Vesper Russian voice: {display}",
                description=(
                    f"Vesper VSPK1 voice bank {pack} ({display}, 22050 Hz) "
                    "installed under the engine data directory as a Vesper voice pack."
                ),
                license_info=VESPER_VOICE_LICENSE,
                tags=["data", "voice", "vesper", "ru", pack],
                install_path=pack,
                source_url=VESPER_VOICE_SOURCE_URL,
                source_revision=VESPER_VOICE_SOURCE_REVISION,
                build_recipe=VESPER_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["vesper"],
                language="ru",
                voice=pack,
            )
        )
    return templates


def _zarya_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display, sample_rate in ZARYA_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"zarya-voice-{pack}",
                kind="voice",
                asset_version=ZARYA_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Zarya Russian voice: {display}",
                description=(
                    f"Zarya voice pack {pack} ({display}, {sample_rate} Hz) "
                    "installed under the engine data directory as a "
                    "meta.tsv/unitdb.dat/samples.pcm voice pack."
                ),
                license_info=ZARYA_VOICE_LICENSE,
                tags=["data", "voice", "zarya", "ru", pack],
                install_path=pack,
                source_url=ZARYA_VOICE_SOURCE_URL,
                source_revision=ZARYA_VOICE_SOURCE_REVISION,
                build_recipe=ZARYA_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["zarya"],
                language="ru",
                voice=pack,
            )
        )
    return templates


RHVOICE_ASSET_TEMPLATES = _rhvoice_asset_templates()
ESPEAK_ASSET_TEMPLATES = _espeak_asset_templates()
NEWFON_ASSET_TEMPLATES = _newfon_asset_templates()
ESPEAK_NG_ASSET_TEMPLATES = _espeak_ng_asset_templates()
GRANIT_ASSET_TEMPLATES = _granit_voice_asset_templates()
LUMEN_ASSET_TEMPLATES = _lumen_voice_asset_templates()
VESPER_ASSET_TEMPLATES = _vesper_voice_asset_templates()
ZARYA_ASSET_TEMPLATES = _zarya_voice_asset_templates()


def _kadet_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display, sample_rate in KADET_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"kadet-voice-{pack}",
                kind="voice",
                asset_version=KADET_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Kadet Russian/Ukrainian voice: {display}",
                description=(
                    f"Kadet voice pack {pack} ({display}, {sample_rate} Hz) "
                    "installed under the engine data directory as a "
                    "meta.tsv/pack.json/units.pcm voice pack."
                ),
                license_info=KADET_VOICE_LICENSE,
                tags=["data", "voice", "kadet", "ru", "uk", pack],
                install_path=pack,
                source_url=KADET_VOICE_SOURCE_URL,
                source_revision=KADET_VOICE_SOURCE_REVISION,
                build_recipe=KADET_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["kadet"],
                language="ru",
                voice=pack,
            )
        )
    return templates


KADET_ASSET_TEMPLATES = _kadet_voice_asset_templates()


def _largo_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display, sample_rate in LARGO_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"largo-voice-{pack}",
                kind="voice",
                asset_version=LARGO_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Largo Russian voice: {display}",
                description=(
                    f"Largo LGP1 voice pack {pack} ({display}, {sample_rate} Hz) "
                    "installed under the engine data directory as an "
                    "LGP1 .lgp voice pack."
                ),
                license_info=LARGO_VOICE_LICENSE,
                tags=["data", "voice", "largo", "ru", pack],
                install_path=pack,
                source_url=LARGO_VOICE_SOURCE_URL,
                source_revision=LARGO_VOICE_SOURCE_REVISION,
                build_recipe=LARGO_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["largo"],
                language="ru",
                voice=pack,
            )
        )
    return templates


LARGO_ASSET_TEMPLATES = _largo_voice_asset_templates()


def _tremola_voice_asset_templates() -> list[dict[str, Any]]:
    templates: list[dict[str, Any]] = []
    for pack, display, sample_rate in TREMOLA_VOICE_PACKS:
        templates.append(
            _data_asset_common(
                asset_id=f"tremola-voice-{pack}",
                kind="voice",
                asset_version=TREMOLA_VOICE_ASSET_VERSION,
                requires_plugin=">=1.0.0 <2.0.0",
                display_name=f"Tremola Russian voices: {display}",
                description=(
                    f"Tremola voice pack {pack} ({display}, {sample_rate} Hz) "
                    "with ten Russian character voices (diktor, petrovich, "
                    "faraon, gremlin, kingkong, mysh, elfy, titan, pyero, "
                    "kapitan) installed under the engine data directory as "
                    "the full Tremola voice pack."
                ),
                license_info=TREMOLA_VOICE_LICENSE,
                tags=["data", "voice", "tremola", "ru", pack],
                install_path=pack,
                source_url=TREMOLA_VOICE_SOURCE_URL,
                source_revision=TREMOLA_VOICE_SOURCE_REVISION,
                build_recipe=TREMOLA_VOICE_DATA_BUILD_RECIPE,
                recommended=True,
                min_voicego=ENGINE_MIN_VOICEGO["tremola"],
                language="ru",
                voice=pack,
            )
        )
    return templates


TREMOLA_ASSET_TEMPLATES = _tremola_voice_asset_templates()

ASSET_KINDS: dict[str, dict[str, Any]] = {
    "rhvoice": {
        "contract_version": 1,
        "kinds": {
            "language": {
                "class": "data",
                "display": {"singular": "language data", "plural": "language data"},
                "binding": {
                    "requirement": "rhvoice_data",
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "relative",
                },
                "layout": {
                    "validator": "rhvoice_data",
                    "required": [
                        "language.info",
                        "phonemes.xml",
                        "labelling.xml",
                        "phrasing.dt",
                        "pitch-mod.dt",
                        "*.fst",
                    ],
                    "forbidden": ["voice.info", "voice.params", "16000/", "24000/"],
                },
            },
            "voice": {
                "class": "data",
                "display": {"singular": "voice", "plural": "voices"},
                "binding": {
                    "requirement": "rhvoice_data",
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "relative",
                },
                "layout": {
                    "validator": "rhvoice_data",
                    "required": ["voice.info", "voice.params"],
                    "forbidden": ["language.info", "phonemes.xml", "*.fst"],
                },
                "install_options": {
                    "type": "object",
                    "additionalProperties": False,
                    "properties": {
                        "initial_default": {"type": "bool", "default": True},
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
            },
        },
    },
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
                        "initial_default": {"type": "bool", "default": True},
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
    "piper-streaming": {
        "contract_version": 1,
        "kinds": {
            "piper_streaming_model": {
                "class": "data",
                "display": {"singular": "streaming model", "plural": "streaming models"},
                "binding": {
                    "requirement": "piper_streaming_models",
                    "runtime_key": "models_path",
                    "root": "requirement",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": [
                        "encoder.onnx",
                        "decoder.onnx",
                        "tokens.txt",
                        "espeak-ng-data/",
                        "split.json",
                        "*.onnx.json",
                    ],
                    "forbidden": ["*.tar*"],
                },
                "install_options": {
                    "type": "object",
                    "additionalProperties": False,
                    "properties": {
                        "variant": {"type": "string", "enum_source": "artifacts.variant"},
                        "initial_default": {"type": "bool", "default": True},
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
    "espeak": {
        "contract_version": 1,
        "kinds": {
            "data": {
                "class": "data",
                "display": {"singular": "data pack", "plural": "data packs"},
                "binding": {
                    "requirement": "espeak_data",
                    "runtime_key": "voice_data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "espeak_data",
                    "required": [
                        "phondata",
                        "phonindex",
                        "phontab",
                        "phondata-manifest",
                        "intonations",
                        "*_dict",
                        "voices/",
                    ],
                    "forbidden": ["espeak-ng-data/"],
                },
            }
        },
    },
    "newfon": {
        "contract_version": 1,
        "kinds": {
            "data": {
                "class": "data",
                "display": {"singular": "data pack", "plural": "data packs"},
                "binding": {
                    "requirement": "newfon_data",
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["rulex.db", "locale/ru_RU.KOI8-R/LC_CTYPE"],
                    "forbidden": ["lib/", "*.so*"],
                },
            }
        },
    },
    "espeak-ng": {
        "contract_version": 1,
        "kinds": {
            "data": {
                "class": "data",
                "display": {"singular": "data pack", "plural": "data packs"},
                "binding": {
                    "requirement": "espeak_ng_data",
                    "runtime_key": "voice_data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "espeak_ng_data",
                    "required": [
                        "phondata",
                        "phonindex",
                        "phontab",
                        "phondata-manifest",
                        "intonations",
                        "*_dict",
                        "voices/",
                    ],
                    "forbidden": ["espeak-ng-data/", "espeak-data/"],
                },
            }
        },
    },
    "granit": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": GRANIT_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["pack.ini", "voice.vgv"],
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
    "lumen": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": LUMEN_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["manifest.json", "index.bin", "corpus.pcm"],
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
    "vesper": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": VESPER_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["*.vspk"],
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
    "zarya": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": ZARYA_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["meta.tsv", "unitdb.dat", "samples.pcm"],
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
    "kadet": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": KADET_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["meta.tsv", "pack.json", "units.pcm"],
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
    "largo": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": LARGO_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": ["*.lgp"],
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
    "tremola": {
        "contract_version": 1,
        "kinds": {
            "voice": {
                "class": "data",
                "display": {"singular": "voice pack", "plural": "voice packs"},
                "binding": {
                    "requirement": TREMOLA_VOICE_REQUIREMENT_ID,
                    "runtime_key": "data_path",
                    "root": "engine_data",
                    "path_policy": "component",
                },
                "layout": {
                    "validator": "generic_tree",
                    "required": [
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
                    "forbidden": ["*.tar*", "*.so*", "lib/"],
                },
            }
        },
    },
}

PLUGIN_ASSETS: dict[str, list[dict[str, Any]]] = {
    "piper": _piper_asset_templates(),
    "piper-streaming": PIPER_STREAMING_MODEL_ASSETS,
    "rhvoice": RHVOICE_ASSET_TEMPLATES,
    "espeak": ESPEAK_ASSET_TEMPLATES,
    "newfon": NEWFON_ASSET_TEMPLATES,
    "espeak-ng": ESPEAK_NG_ASSET_TEMPLATES,
    "granit": GRANIT_ASSET_TEMPLATES,
    "lumen": LUMEN_ASSET_TEMPLATES,
    "vesper": VESPER_ASSET_TEMPLATES,
    "zarya": ZARYA_ASSET_TEMPLATES,
    "kadet": KADET_ASSET_TEMPLATES,
    "largo": LARGO_ASSET_TEMPLATES,
    "tremola": TREMOLA_ASSET_TEMPLATES,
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


def data_archive_name(asset_id: str, asset_version: str = "1.0.0") -> str:
    return f"{asset_id}-{asset_version}.tar.gz"


def asset_templates(engine: str) -> list[dict[str, Any]]:
    return _copy_json(PLUGIN_ASSETS.get(engine, []))


def asset_template_ids(engine: str) -> list[str]:
    return [asset["id"] for asset in PLUGIN_ASSETS.get(engine, [])]


def _normalize_artifact_specs(engine: str, artifact_specs: Any) -> dict[str, dict[str, Any]]:
    expected = asset_template_ids(engine)
    if artifact_specs is None:
        raise CatalogError(
            f"{engine} catalog descriptors require data artifact SHA-256/size "
            "input from the pinned data build manifest"
        )
    if isinstance(artifact_specs, list):
        mapping: dict[str, dict[str, Any]] = {}
        for spec in artifact_specs:
            if not isinstance(spec, dict) or not isinstance(spec.get("id"), str):
                raise CatalogError(f"{engine} data artifact spec must be an object with string id")
            if spec["id"] in mapping:
                raise CatalogError(f"{engine} data artifact spec duplicates id {spec['id']!r}")
            mapping[spec["id"]] = spec
    elif isinstance(artifact_specs, dict):
        mapping = dict(artifact_specs)
    else:
        raise CatalogError(f"{engine} data artifact specs must be a mapping or list")
    missing = [asset_id for asset_id in expected if asset_id not in mapping]
    extra = [asset_id for asset_id in mapping if asset_id not in expected]
    if missing or extra:
        details = []
        if missing:
            details.append("missing " + ", ".join(missing))
        if extra:
            details.append("unexpected " + ", ".join(extra))
        raise CatalogError(
            f"{engine} data artifact specs do not match catalog assets: " + "; ".join(details)
        )
    normalized: dict[str, dict[str, Any]] = {}
    for asset_id in expected:
        spec = mapping[asset_id]
        if not isinstance(spec, dict):
            raise CatalogError(f"{engine} data artifact spec {asset_id!r} must be an object")
        entry = dict(spec)
        entry["id"] = asset_id
        sha = entry.get("sha256")
        if not isinstance(sha, str) or len(sha) != 64 or any(ch not in "0123456789abcdef" for ch in sha):
            raise CatalogError(f"{engine} data artifact spec {asset_id!r} has invalid sha256")
        size = entry.get("size")
        if not isinstance(size, int) or isinstance(size, bool) or size <= 0:
            raise CatalogError(f"{engine} data artifact spec {asset_id!r} has invalid size")
        if "license_class" in entry and entry["license_class"] not in LICENSE_CLASSES:
            raise CatalogError(
                f"{engine} data artifact spec {asset_id!r} has invalid license_class "
                f"{entry['license_class']!r}"
            )
        normalized[asset_id] = entry
    return normalized


# Engines whose data assets stay hosted on an external immutable release
# instead of the main repository plugin-catalog release.
EXTERNAL_DATA_URL_BASES: dict[str, str] = {
    "piper": PIPER_MODEL_DATA_URL_BASE,
    "piper-streaming": PIPER_STREAMING_VOICE_DATA_URL_BASE,
}


def data_url_base(engine: str, url_base: str = DEFAULT_URL_BASE) -> str:
    """Return the artifact URL base for an engine's data assets."""
    return EXTERNAL_DATA_URL_BASES.get(engine, url_base)


def plugin_assets(
    engine: str,
    *,
    url_base: str = DEFAULT_URL_BASE,
    artifact_specs: Any = None,
) -> list[dict[str, Any]]:
    templates = PLUGIN_ASSETS.get(engine, [])
    if not templates:
        return []
    url_base = data_url_base(engine, url_base)
    if not isinstance(url_base, str) or not url_base.strip():
        raise CatalogError(f"{engine} catalog descriptors require a non-empty url_base")
    specs = _normalize_artifact_specs(engine, artifact_specs)
    base = url_base.rstrip("/")
    result: list[dict[str, Any]] = []
    for template in templates:
        descriptor = _copy_json(template)
        spec = specs[descriptor["id"]]
        for field in ("license", "license_url", "license_class", "display_name", "description"):
            if field in spec:
                value = spec[field]
                if not isinstance(value, str) or not value.strip():
                    raise CatalogError(
                        f"{engine} data artifact spec {descriptor['id']!r} {field} must be a non-empty string"
                    )
                descriptor[field] = value
        archive_name = data_archive_name(descriptor["id"], descriptor["asset_version"])
        if "archive_name" in spec and spec["archive_name"] != archive_name:
            raise CatalogError(
                f"{engine} data artifact spec {descriptor['id']!r} archive_name "
                f"{spec['archive_name']!r} != {archive_name!r}"
            )
        descriptor["artifacts"] = [
            {
                "variant": "data",
                "os": "any",
                "arch": "any",
                "url": f"{base}/{archive_name}",
                "sha256": spec["sha256"],
                "size": spec["size"],
                "format": "tar.gz",
                "host_requirements": {"os": "any", "arch": "any"},
            }
        ]
        result.append(descriptor)
    return result


def manifest_metadata(
    engine: str,
    plugin_version: str,
    revision: str,
    files: dict[str, Any],
    *,
    host_requirements: Optional[dict[str, Any]] = None,
) -> dict[str, Any]:
    if engine not in ENGINE_META:
        raise KeyError(f"no manifest metadata for engine {engine!r}")
    if host_requirements is not None:
        validate_host_requirements(host_requirements, f"manifest {engine}")
        if host_requirements.get("os") == "any" or host_requirements.get("arch") == "any":
            raise CatalogError(
                f"manifest {engine} host_requirements must describe a native bundle"
            )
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
        "engine_defaults": {
            "load": ENGINE_DEFAULT_LOAD.get(engine, "eager"),
            "config_template": template,
        },
        "compatibility": {
            "engine_protocol": {
                "major": PROTOCOL_MAJOR,
                "min_minor": ENGINE_PROTOCOL_MIN_MINOR.get(engine, PROTOCOL_MIN_MINOR),
            },
            "min_voicego": ENGINE_MIN_VOICEGO.get(engine, MIN_VOICEGO),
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


def catalog_plugin(
    engine: str,
    publisher_key: str,
    *,
    url_base: str = DEFAULT_URL_BASE,
    artifact_specs: Any = None,
) -> dict[str, Any]:
    meta = ENGINE_META[engine]
    return {
        "engine": engine,
        "display_name": meta["display_name"],
        "description": meta["description"],
        "source_repo": meta.get("source_repo", SOURCE_URL),
        "publisher_key": publisher_key,
        "tags": list(meta["catalog_tags"]),
        "versions": {},
        "assets": plugin_assets(engine, url_base=url_base, artifact_specs=artifact_specs),
    }


def catalog_version(
    engine: str,
    plugin_version: str,
    manifest: dict[str, Any],
    asset: Optional[dict[str, Any]] = None,
    *,
    assets: Optional[list[dict[str, Any]]] = None,
) -> dict[str, Any]:
    if assets is None:
        if asset is None:
            raise CatalogError(f"catalog {engine}@{plugin_version} requires at least one asset")
        selected_assets = [asset]
    else:
        if asset is not None:
            raise CatalogError(
                f"catalog {engine}@{plugin_version} got both asset and assets"
            )
        if not assets:
            raise CatalogError(f"catalog {engine}@{plugin_version} assets must be non-empty")
        selected_assets = _copy_json(assets)
    schema_version = manifest.get("schema_version")
    runtime_schema = (
        manifest.get("runtime_config") if schema_version == 2 else manifest.get("config_schema")
    )
    version: dict[str, Any] = {
        "plugin_version": plugin_version,
        "engine_protocol": dict(manifest["compatibility"]["engine_protocol"]),
        "min_voicego": manifest["compatibility"]["min_voicego"],
        "assets": selected_assets,
    }
    version.update(_copy_json(ENGINE_VERSION_PROVENANCE[engine]))
    if manifest.get("voices") is not None:
        version["voices"] = _copy_json(manifest["voices"])
    if runtime_schema is not None:
        version["config_schema"] = _copy_json(runtime_schema)
    return version
