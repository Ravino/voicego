#!/usr/bin/env python3
"""FROZEN LEGACY split/qualify pipeline for piper-streaming models.

Retained for the ADR-0024 deprecation window and dual-accept of the legacy
piper-streaming-models lock entry / split-streaming-bundle-v1 recipe; new
catalog builds verify the immutable external voicepacks-v1 release with
scripts/build_piper_streaming_voice_assets.py.

The tool turns a pinned single-graph Piper voice ONNX model (plus its
``<voice>.onnx.json`` config) into the flat streaming bundle consumed by
``voicego-engine-piper-streaming`` (ADR-0020):

    encoder.onnx   phoneme ids -> latent z
    decoder.onnx   latent z -> PCM
    split.json     schema version, provenance, checksums, streaming parameters
                   and qualification result

``verify``, ``package`` and ``package-set --splits-dir`` are pure-stdlib
commands and run on Python 3.10+.  ``split``, ``qualify``, ``build`` and both
streaming ``package-set`` build modes require Python 3.12+ because the pinned
dependency set in
``contrib/build/smoke/requirements-piper-streaming.txt`` includes numpy 2.x
(Python >= 3.12); ``split`` needs ``onnx`` (Apache-2.0), ``qualify`` also
needs ``onnxruntime`` and ``numpy``.  Phonemization for the fixed
qualification phrases uses ``piper_tts`` (GPL-3.0-or-later) when available; it
is an offline qualification dependency only and is never imported by the
splitter or by the runtime plugin.  ``package-set`` builds all five catalog
streaming archives from the pinned upstream Piper model archives (or already
extracted sources and qualified split bundles) and emits
``piper-streaming-models-manifest.json`` for
``scripts/build_plugin_catalog.py``; with pre-built splits it is stdlib-only.
``package-set --qualification-evidence DIR`` splits fresh from pinned sources
but never measures timing: it binds committed/reviewed reference-host
``<voice>.qualification.json`` reports to the fresh split, recomputes the
ADR-0020 checks with stdlib only, attaches the recorded qualification fields
and packages.  Qualification output (``qualification.json``) is written beside
the bundle, not inside it, so a qualified bundle directory remains
verifiable/packable.

The graph partition, receptive-field probe and windowed decoder mirror the
feasibility spike (docs/reports/2026-12-24-python-piper-streaming-spike.md and
docs/reports/2026-12-24-c-cpp-piper-streaming-phase0.md) and do not depend on
the upstream splitter.
"""
from __future__ import annotations

import argparse
import hashlib
import io
import json
import math
import os
import re
import shutil
import stat
import statistics
import sys
import tarfile
import tempfile
import time
from pathlib import Path, PurePosixPath

import vg_tmp  # noqa: E402

vg_tmp.configure()
from typing import Any, Iterable

sys.dont_write_bytecode = True

SPLITTER_NAME = "piper-streaming-splitter"
SPLITTER_VERSION = "1.0.0"
SPLIT_JSON_SCHEMA_VERSION = 1

DEFAULT_CONTEXT_FRAMES = 12
DEFAULT_THREADS = 4
DEFAULT_WARMUP = 2
DEFAULT_REPS_LONG = 7
DEFAULT_REPS_MEDIUM = 9
DEFAULT_REPS_SHORT = 11

SCHEDULER = {
    "name": "libpiper",
    "first_chunk_frames": 32,
    "min_chunk_frames": 24,
    "max_chunk_frames": 256,
    "share": 0.5,
}

# Decoder receptive-field probe: fixed-size windows over a deterministic latent
# and a tolerance matching float32 noise.  12 frames on each side is the
# scheduler budget validated by the spike (max abs diff <= 9e-7 at 12).
PROBE_CONTEXT_FRAMES = (0, 1, 2, 4, 6, 8, 9, 10, 11, 12, 14, 16, 20)
PROBE_TOLERANCE = 1e-5
PROBE_CHUNK_FRAMES = 32
PROBE_MAX_LATENT_FRAMES = 192

# Qualification thresholds, aligned with ADR-0020 release metrics: long
# first-PCM p95 reduction >= 40%, medium >= 25%, short p95 regression <= 5 ms,
# and long total RTF p95 <= 1.25x baseline (spike observed 1.10-1.18x with a
# 1.15x target).  The p50 RTF ratio is also recorded as a diagnostic.
CRITERIA = {
    "roundtrip_max_abs_diff": 1e-5,
    "long_first_pcm_p95_reduction_min_ratio": 0.40,
    "medium_first_pcm_p95_reduction_min_ratio": 0.25,
    "short_first_pcm_p95_regression_max_ms": 5.0,
    "long_total_rtf_ratio_max": 1.25,
    "long_total_rtf_target_ratio": 1.15,
}

# Fixed qualification phrases per Piper language.  Each phrase must phonemize
# into a single sentence.  "long" is >= 8 s of audio for every catalog voice
# (the Russian long phrase is extended to cover the faster dmitri voice), and
# "medium" is the ADR medium (~4-6 s) phrase used for the >= 25% first-PCM
# reduction check.
PHRASES: dict[str, dict[str, str]] = {
    "ru": {
        "short": "Привет, друг.",
        "medium": (
            "Когда мы выходим из дома ранним утром, город ещё спит, и только "
            "редкие машины проезжают по пустым улицам."
        ),
        "long": (
            "Когда мы выходим из дома ранним утром, город ещё спит, и только "
            "редкие машины проезжают по пустым улицам, а в окнах домов уже "
            "горит тёплый свет, и первый трамвай медленно выезжает из депо "
            "навстречу новому дню."
        ),
    },
    "en": {
        "short": "Good morning, friend.",
        "medium": (
            "When we leave the house early in the morning, the city is still "
            "quiet, and only a few cars pass along the empty streets."
        ),
        "long": (
            "When we leave the house early in the morning, the city is still "
            "quiet, and only a few cars pass along the empty streets, while "
            "warm lights glow in some windows, reminding us that a new day is "
            "beginning nearby."
        ),
    },
    "de": {
        "short": "Guten Morgen, Freund.",
        "medium": (
            "Wenn wir das Haus früh am Morgen verlassen, schläft die Stadt "
            "noch, und nur wenige Autos fahren über die leeren Straßen."
        ),
        "long": (
            "Wenn wir das Haus früh am Morgen verlassen, schläft die Stadt "
            "noch, und nur wenige Autos fahren über die leeren Straßen, "
            "während in manchen Fenstern warmes Licht leuchtet und uns an "
            "einen neuen Tag erinnert."
        ),
    },
}

BUNDLE_FILES = ("encoder.onnx", "decoder.onnx", "tokens.txt", "split.json")
BUNDLE_DIRS = ("espeak-ng-data",)
MAX_CONTEXT_FRAMES = DEFAULT_CONTEXT_FRAMES
REQUIRED_QUALIFICATION_CHECKS = (
    "receptive_field",
    "roundtrip",
    "long_first_pcm",
    "medium_first_pcm",
    "short_first_pcm",
    "long_total_rtf",
)
ARCHIVE_VERSION_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+$")
VOICE_ID_RE = re.compile(r"^[A-Za-z0-9_.-]+$")
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")

PIPER_STREAMING_ENGINE = "piper-streaming"
PIPER_STREAMING_RECIPE = "split-streaming-bundle-v1"
PIPER_MODELS_LOCK_ID = "piper-models"
PIPER_STREAMING_MANIFEST_NAME = "piper-streaming-models-manifest.json"
# Catalog voice set, in scripts/plugin_catalog_metadata.py order.
PIPER_STREAMING_VOICES = (
    "ru_RU-irina-medium",
    "en_US-amy-low",
    "en_US-lessac-medium",
    "ru_RU-dmitri-medium",
    "de_DE-thorsten-medium",
)


# ---------------------------------------------------------------------------
# Small stdlib helpers
# ---------------------------------------------------------------------------


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def file_record(path: Path, name: str | None = None) -> dict[str, Any]:
    return {
        "file": name or path.name,
        "sha256": sha256_file(path),
        "size": path.stat().st_size,
    }


def read_json(path: Path) -> Any:
    return json.loads(path.read_text(encoding="utf-8"))


def write_json(path: Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(
        json.dumps(data, indent=2, ensure_ascii=False, sort_keys=False) + "\n",
        encoding="utf-8",
    )
    tmp.replace(path)


def _failure(message: str) -> None:
    raise RuntimeError(message)


# ---------------------------------------------------------------------------
# Naming, identity and catalog layout helpers (pure stdlib)
# ---------------------------------------------------------------------------


def voice_identity(model_path: Path, config: dict[str, Any]) -> dict[str, str]:
    """Derive voice metadata from the ONNX filename and Piper config."""
    stem = model_path.name
    if stem.endswith(".onnx"):
        stem = stem[: -len(".onnx")]
    audio = config.get("audio") or {}
    quality = str(audio.get("quality") or "").strip()
    if not quality and "-" in stem:
        quality = stem.rsplit("-", 1)[-1]
    if not quality:
        _failure(f"cannot determine quality for {model_path.name}")
    language_code = str((config.get("language") or {}).get("code") or "").strip()
    if not language_code:
        prefix = stem.split("_", 1)[0]
        language_code = prefix
    language = language_code.replace("_", "-")
    espeak = config.get("espeak") or {}
    return {
        "voice": stem,
        "quality": quality,
        "language_code": language_code,
        "language": language,
        "espeak_voice": str(espeak.get("voice") or ""),
    }


def asset_slug(voice_id: str) -> str:
    """Catalog/install directory and archive stem: piper-streaming-<voice>."""
    if not VOICE_ID_RE.match(voice_id):
        raise ValueError(f"invalid voice id: {voice_id!r}")
    return f"piper-streaming-{voice_id}"


def asset_archive_name(voice_id: str, version: str) -> str:
    """Archive name: piper-streaming-<voice>-<quality>-<version>.tar.gz."""
    if not ARCHIVE_VERSION_RE.match(version):
        raise ValueError(f"invalid asset version: {version!r}")
    return f"{asset_slug(voice_id)}-{version}.tar.gz"


def bundle_root_name(voice_id: str) -> str:
    return asset_slug(voice_id)


def bundle_member_paths(
    *,
    voice_id: str,
    source_dir: Path,
    split_dir: Path,
) -> list[tuple[str, Path]]:
    """Map flat bundle relative paths to source files/directories."""
    config_name = f"{voice_id}.onnx.json"
    members: list[tuple[str, Path]] = []
    for name in ("encoder.onnx", "decoder.onnx", "split.json"):
        members.append((name, split_dir / name))
    members.append(("tokens.txt", source_dir / "tokens.txt"))
    members.append((config_name, source_dir / config_name))
    espeak_dir = source_dir / "espeak-ng-data"
    members.append(("espeak-ng-data", espeak_dir))
    return members


# ---------------------------------------------------------------------------
# ONNX graph partition (requires optional `onnx`)
# ---------------------------------------------------------------------------


def require_onnx():
    try:
        import onnx  # type: ignore
    except ImportError as exc:  # pragma: no cover - exercised only with deps
        raise RuntimeError(
            "the 'onnx' Python package is required for split/qualify"
        ) from exc
    return onnx


def require_runtime():
    try:
        import numpy as np  # type: ignore
        import onnxruntime as ort  # type: ignore
    except ImportError as exc:  # pragma: no cover - exercised only with deps
        raise RuntimeError(
            "the 'numpy' and 'onnxruntime' Python packages are required"
        ) from exc
    return np, ort


def find_latent_tensor(model: Any) -> str:
    """Return the tensor consumed by the decoder's conv_pre Conv node."""
    for node in model.graph.node:
        if (
            node.op_type == "Conv"
            and "conv_pre" in node.name
            and (
                node.name.startswith("/dec/")
                or any("dec.conv_pre.weight" in name for name in node.input)
            )
        ):
            return node.input[0]
    raise ValueError("decoder input (dec.conv_pre) not found")


def _rename_tensor(graph: Any, old_name: str, new_name: str) -> None:
    for node in graph.node:
        node.input[:] = [new_name if name == old_name else name for name in node.input]
        node.output[:] = [
            new_name if name == old_name else name for name in node.output
        ]
    for value_info in list(graph.input) + list(graph.output):
        if value_info.name == old_name:
            value_info.name = new_name


def split_model_proto(
    model: Any, latent_name: str | None = None
) -> tuple[Any, Any, str]:
    """Partition a Piper VITS graph at latent z into encoder and decoder."""
    onnx = require_onnx()
    if not latent_name:
        latent_name = find_latent_tensor(model)
    model = onnx.shape_inference.infer_shapes(model)
    input_names = [value_info.name for value_info in model.graph.input]
    if not model.graph.output:
        _failure("source model has no outputs")
    audio_name = model.graph.output[0].name
    extra_output_names = [value_info.name for value_info in model.graph.output[1:]]
    from onnx.utils import Extractor

    extractor = Extractor(model)
    encoder = extractor.extract_model(input_names, [latent_name] + extra_output_names)
    decoder_inputs = [latent_name]
    if "sid" in input_names:
        decoder_inputs.append("sid")
    decoder = extractor.extract_model(decoder_inputs, [audio_name])
    _rename_tensor(encoder.graph, latent_name, "z")
    _rename_tensor(decoder.graph, latent_name, "z")
    onnx.checker.check_model(encoder)
    onnx.checker.check_model(decoder)
    return encoder, decoder, latent_name


def derive_hop_length(decoder: Any) -> int:
    """Hop length from the product of decoder ConvTranspose strides."""
    hop = 1
    found = 0
    for node in decoder.graph.node:
        if node.op_type != "ConvTranspose":
            continue
        stride = None
        for attribute in node.attribute:
            if attribute.name == "strides":
                stride = list(attribute.ints)
        if not stride:
            _failure(f"decoder ConvTranspose {node.name} has no strides")
        hop *= stride[0]
        found += 1
    if found == 0:
        _failure("decoder has no ConvTranspose nodes; cannot derive hop length")
    return hop


_DTYPE_NAMES = {
    1: "float32",
    2: "uint8",
    3: "int8",
    4: "uint16",
    5: "int16",
    6: "int32",
    7: "int64",
    9: "bool",
    10: "float16",
    11: "float64",
    12: "uint32",
    13: "uint64",
}


def _value_info_record(value_info: Any) -> dict[str, Any]:
    tensor = value_info.type.tensor_type
    dims: list[Any] = []
    if tensor.HasField("shape"):
        for dim in tensor.shape.dim:
            if dim.HasField("dim_value"):
                dims.append(int(dim.dim_value))
            elif dim.HasField("dim_param") and dim.dim_param:
                dims.append(str(dim.dim_param))
            else:
                dims.append(None)
    return {
        "name": value_info.name,
        "dtype": _DTYPE_NAMES.get(tensor.elem_type, str(tensor.elem_type)),
        "shape": dims,
    }


def inspect_split(
    encoder: Any, decoder: Any, config: dict[str, Any], hop: int
) -> dict[str, Any]:
    encoder_inputs = [_value_info_record(v) for v in encoder.graph.input]
    encoder_outputs = [_value_info_record(v) for v in encoder.graph.output]
    decoder_inputs = [_value_info_record(v) for v in decoder.graph.input]
    decoder_outputs = [_value_info_record(v) for v in decoder.graph.output]

    input_names = [item["name"] for item in encoder_inputs]
    if input_names != ["input", "input_lengths", "scales"]:
        _failure(f"unexpected encoder inputs: {input_names}")
    if not encoder_outputs or encoder_outputs[0]["name"] != "z":
        _failure(f"encoder first output must be 'z', got {encoder_outputs}")
    if not decoder_inputs or decoder_inputs[0]["name"] != "z":
        _failure(f"decoder first input must be 'z', got {decoder_inputs}")
    allowed_decoder_inputs = ["z"] + (["sid"] if "sid" in input_names else [])
    if [item["name"] for item in decoder_inputs] != allowed_decoder_inputs:
        _failure(
            "unexpected decoder inputs: "
            f"{[item['name'] for item in decoder_inputs]}"
        )
    if not decoder_outputs:
        _failure("decoder has no outputs")

    latent_channels = None
    if len(decoder_inputs[0]["shape"]) >= 2:
        channels = decoder_inputs[0]["shape"][1]
        if isinstance(channels, int):
            latent_channels = channels
    if latent_channels is None and len(encoder_outputs[0]["shape"]) >= 2:
        channels = encoder_outputs[0]["shape"][1]
        if isinstance(channels, int):
            latent_channels = channels
    sample_rate = int((config.get("audio") or {}).get("sample_rate") or 0)
    if sample_rate <= 0:
        _failure("config audio.sample_rate is missing")
    if hop <= 0:
        _failure("invalid hop length")
    return {
        "latent_name": "z",
        "latent_channels": latent_channels,
        "encoder_inputs": encoder_inputs,
        "encoder_outputs": encoder_outputs,
        "decoder_inputs": decoder_inputs,
        "decoder_outputs": decoder_outputs,
        "scales": ["noise_scale", "length_scale", "noise_w"],
        "hop_length": hop,
        "sample_rate": sample_rate,
        "frame_rate_hz": sample_rate / hop,
        "frame_duration_ms": 1000.0 * hop / sample_rate,
    }


def build_split_meta(
    *,
    identity: dict[str, str],
    source_onnx: dict[str, Any],
    source_config: dict[str, Any],
    encoder: dict[str, Any],
    decoder: dict[str, Any],
    graph: dict[str, Any],
    context_frames: int = DEFAULT_CONTEXT_FRAMES,
    scheduler: dict[str, Any] | None = None,
    source_archive_sha256: str | None = None,
    splitter_version: str = SPLITTER_VERSION,
) -> dict[str, Any]:
    if context_frames <= 0:
        raise ValueError("context_frames must be positive")
    meta: dict[str, Any] = {
        "schema_version": SPLIT_JSON_SCHEMA_VERSION,
        "splitter": {
            "name": SPLITTER_NAME,
            "version": splitter_version,
            "method": "onnx-extractor-node-partition-at-z",
        },
        "source": {
            "voice": identity["voice"],
            "quality": identity["quality"],
            "language": identity["language"],
            "language_code": identity["language_code"],
            "espeak_voice": identity["espeak_voice"],
            "onnx": source_onnx,
            "config": source_config,
        },
        "assets": {
            "encoder": encoder,
            "decoder": decoder,
        },
        "model": graph,
        "streaming": {
            "context_frames": context_frames,
            "context_frames_required": None,
            "context_probe_tolerance": PROBE_TOLERANCE,
            "context_probe": None,
            "scheduler": dict(scheduler or SCHEDULER),
        },
        "qualification": {
            "status": "pending",
            "criteria": None,
            "checks": None,
        },
    }
    if source_archive_sha256:
        if not HEX64_RE.match(source_archive_sha256):
            raise ValueError("source archive sha256 must be 64 lowercase hex chars")
        meta["source"]["upstream_archive_sha256"] = source_archive_sha256
    return meta


def split_model(
    model_path: Path,
    config_path: Path,
    out_dir: Path,
    *,
    context_frames: int = DEFAULT_CONTEXT_FRAMES,
    source_archive_sha256: str | None = None,
) -> dict[str, Any]:
    """Split model_path into out_dir/{encoder,decoder}.onnx + split.json."""
    onnx = require_onnx()
    config_path = config_path.resolve()
    model_path = model_path.resolve()
    out_dir = out_dir.resolve()
    config = read_json(config_path)
    identity = voice_identity(model_path, config)
    model = onnx.load(str(model_path))
    encoder, decoder, _latent = split_model_proto(model)
    hop = derive_hop_length(decoder)
    graph = inspect_split(encoder, decoder, config, hop)
    out_dir.mkdir(parents=True, exist_ok=True)
    encoder_path = out_dir / "encoder.onnx"
    decoder_path = out_dir / "decoder.onnx"
    onnx.save(encoder, str(encoder_path))
    onnx.save(decoder, str(decoder_path))
    meta = build_split_meta(
        identity=identity,
        source_onnx=file_record(model_path),
        source_config=file_record(config_path),
        encoder=file_record(encoder_path, "encoder.onnx"),
        decoder=file_record(decoder_path, "decoder.onnx"),
        graph=graph,
        context_frames=context_frames,
        source_archive_sha256=source_archive_sha256,
    )
    write_json(out_dir / "split.json", meta)
    return meta


# ---------------------------------------------------------------------------
# Streaming decoder and measurement helpers (require numpy + onnxruntime)
# ---------------------------------------------------------------------------


class LibpiperSchedule:
    """Adaptive window scheduler mirrored from piper1-gpl libpiper."""

    def __init__(
        self,
        *,
        ctx: int = DEFAULT_CONTEXT_FRAMES,
        first: int = 32,
        min_chunk: int = 24,
        max_chunk: int = 256,
        share: float = 0.5,
    ) -> None:
        self.ctx = ctx
        self.first = first
        self.min_chunk = min_chunk
        self.max_chunk = max_chunk
        self.share = share

    def next_frames(self, state: dict[str, Any]) -> int:
        if not state["started"] or state["sec_per_frame"] <= 0:
            return self.first
        elapsed = time.perf_counter() - state["start_time"]
        buffered = state["audio_seconds"] - elapsed
        budget = self.share * buffered / state["sec_per_frame"]
        frames = int(budget) - 2 * self.ctx
        return max(self.min_chunk, min(self.max_chunk, frames))

    def record(self) -> dict[str, Any]:
        return {
            "name": "libpiper",
            "context_frames": self.ctx,
            "first_chunk_frames": self.first,
            "min_chunk_frames": self.min_chunk,
            "max_chunk_frames": self.max_chunk,
            "share": self.share,
        }


def make_session(path: Path, threads: int = DEFAULT_THREADS):
    _np, ort = require_runtime()
    options = ort.SessionOptions()
    options.intra_op_num_threads = threads
    options.inter_op_num_threads = 1
    options.graph_optimization_level = ort.GraphOptimizationLevel.ORT_ENABLE_ALL
    options.log_severity_level = 3
    return ort.InferenceSession(
        str(path), sess_options=options, providers=["CPUExecutionProvider"]
    )


def decode_stream(
    dec_sess: Any,
    z: Any,
    *,
    hop: int,
    sample_rate: int,
    schedule: LibpiperSchedule,
    stop_after: int | None = None,
    t_zero: float | None = None,
):
    """Decode z with the overlapping-window schedule; trim context exactly."""
    np, _ort = require_runtime()
    total_frames = int(z.shape[2])
    parts: list[Any] = []
    seams: list[int] = []
    windows: list[dict[str, Any]] = []
    state: dict[str, Any] = {
        "started": False,
        "sec_per_frame": 0.0,
        "start_time": 0.0,
        "audio_seconds": 0.0,
        "steps": 0,
    }
    start = 0
    emitted = 0
    first_decode_end: float | None = None
    t_begin = t_zero if t_zero is not None else time.perf_counter()
    while start < total_frames:
        frames = schedule.next_frames(state)
        end = min(total_frames, start + frames)
        ctx_start = max(0, start - schedule.ctx)
        ctx_end = min(total_frames, end + schedule.ctx)
        z_chunk = np.ascontiguousarray(z[:, :, ctx_start:ctx_end])
        t0 = time.perf_counter()
        audio = dec_sess.run(None, {"z": z_chunk})[0].reshape(-1)
        t1 = time.perf_counter()
        audio = audio.astype(np.float32, copy=False)
        ctx_frames = ctx_end - ctx_start
        state["sec_per_frame"] = (t1 - t0) / max(1, ctx_frames)
        if first_decode_end is None:
            first_decode_end = t1
        offset = (start - ctx_start) * hop
        count = (end - start) * hop
        piece = audio[offset : offset + count]
        if emitted > 0:
            seams.append(emitted)
        parts.append(piece)
        emitted += len(piece)
        windows.append(
            {
                "start": start,
                "end": end,
                "ctx_start": ctx_start,
                "ctx_end": ctx_end,
                "decode_ms": (t1 - t0) * 1000.0,
                "emitted_samples": int(len(piece)),
            }
        )
        start = end
        state["steps"] += 1
        state["audio_seconds"] += len(piece) / sample_rate
        if not state["started"]:
            state["started"] = True
            state["start_time"] = t1
        if stop_after is not None and state["steps"] >= stop_after:
            break
    t_end = time.perf_counter()
    audio_out = np.concatenate(parts) if parts else np.zeros(0, dtype=np.float32)
    return {
        "audio": audio_out,
        "windows": windows,
        "seams": seams,
        "first_decode_end": first_decode_end or t_end,
        "end_time": t_end,
        "t_begin": t_begin,
    }


def pctl(values: Iterable[float], percentile: float) -> float:
    vals = sorted(float(v) for v in values)
    if not vals:
        return float("nan")
    k = (len(vals) - 1) * percentile / 100.0
    f = int(k)
    c = min(f + 1, len(vals) - 1)
    return vals[f] + (vals[c] - vals[f]) * (k - f)


def summarize(values: Iterable[float]) -> dict[str, Any]:
    vals = [float(v) for v in values]
    if not vals:
        return {"n": 0, "p50": None, "p95": None, "min": None, "max": None, "mean": None}
    return {
        "n": len(vals),
        "p50": pctl(vals, 50),
        "p95": pctl(vals, 95),
        "min": min(vals),
        "max": max(vals),
        "mean": statistics.fmean(vals),
    }


def seam_metrics(chunked: Any, ref: Any, seams: list[int], sample_rate: int) -> dict[str, Any]:
    np, _ort = require_runtime()
    chunked = np.asarray(chunked, dtype=np.float64)
    ref = np.asarray(ref, dtype=np.float64)
    n = min(len(chunked), len(ref))
    diff = chunked[:n] - ref[:n] if n else np.zeros(0)
    out: dict[str, Any] = {
        "len_chunked": int(len(chunked)),
        "len_ref": int(len(ref)),
        "len_delta_samples": int(len(chunked) - len(ref)),
        "diff_max": float(np.max(np.abs(diff))) if n else 0.0,
        "diff_rms": float(np.sqrt(np.mean(diff**2))) if n else 0.0,
        "seam_count": len(seams),
        "seam_d2_max_ratio": None,
        "seam_step_max_ratio": None,
    }
    if n < 4 or not seams:
        return out
    d2 = np.zeros(n)
    d2[1:-1] = np.abs(chunked[2:n] - 2 * chunked[1 : n - 1] + chunked[: n - 2])
    step = np.zeros(n)
    step[1:] = np.abs(chunked[1:n] - chunked[: n - 1])
    half = int(round(0.005 * sample_rate))
    nonseam = np.ones(n, dtype=bool)
    d2_vals: list[float] = []
    step_vals: list[float] = []
    for seam in seams:
        if seam <= 1 or seam >= n - 1:
            continue
        lo = max(1, seam - half)
        hi = min(n - 2, seam + half)
        nonseam[max(0, lo - 1) : min(n, hi + 2)] = False
        d2_vals.append(float(d2[lo : hi + 1].max()))
        lo2 = max(1, seam - half)
        hi2 = min(n - 1, seam + half)
        step_vals.append(float(step[lo2 : hi2 + 1].max()))
    if not d2_vals or int(nonseam[1:-1].sum()) < 10:
        return out
    d2_base_p99 = float(np.percentile(d2[1:-1][nonseam[1:-1]], 99))
    step_base_p99 = float(np.percentile(step[1:][nonseam[1:]], 99))
    out["d2_nonseam_p99"] = d2_base_p99
    out["step_nonseam_p99"] = step_base_p99
    out["seam_d2_max_ratio"] = (
        max(d2_vals) / d2_base_p99 if d2_base_p99 > 0 else float("inf")
    )
    out["seam_step_max_ratio"] = (
        max(step_vals) / step_base_p99 if step_base_p99 > 0 else float("inf")
    )
    return out


def decode_fixed_windows(
    dec_sess: Any, z: Any, *, hop: int, chunk_frames: int, context_frames: int
):
    np, _ort = require_runtime()
    total_frames = int(z.shape[2])
    parts = []
    start = 0
    while start < total_frames:
        end = min(total_frames, start + chunk_frames)
        ctx_start = max(0, start - context_frames)
        ctx_end = min(total_frames, end + context_frames)
        audio = dec_sess.run(
            None, {"z": np.ascontiguousarray(z[:, :, ctx_start:ctx_end])}
        )[0].reshape(-1)
        offset = (start - ctx_start) * hop
        count = (end - start) * hop
        parts.append(audio[offset : offset + count])
        start = end
    return np.concatenate(parts)


def probe_receptive_field(
    dec_sess: Any,
    z: Any,
    *,
    hop: int,
    contexts: Iterable[int] = PROBE_CONTEXT_FRAMES,
    chunk_frames: int = PROBE_CHUNK_FRAMES,
    tolerance: float = PROBE_TOLERANCE,
) -> dict[str, Any]:
    np, _ort = require_runtime()
    probe_z = np.ascontiguousarray(z[:, :, : min(int(z.shape[2]), PROBE_MAX_LATENT_FRAMES)])
    total_frames = int(probe_z.shape[2])
    ref = dec_sess.run(None, {"z": probe_z})[0].reshape(-1).astype(np.float64)
    curve = []
    required = None
    for ctx in contexts:
        if ctx >= total_frames:
            continue
        audio = decode_fixed_windows(
            dec_sess, probe_z, hop=hop, chunk_frames=chunk_frames, context_frames=ctx
        ).astype(np.float64)
        n = min(len(audio), len(ref))
        diff = audio[:n] - ref[:n]
        item = {
            "context_frames": int(ctx),
            "max_abs_diff": float(np.max(np.abs(diff))) if n else 0.0,
            "rms_diff": float(np.sqrt(np.mean(diff**2))) if n else 0.0,
            "drift_samples": int(len(audio) - len(ref)),
        }
        curve.append(item)
        if required is None and item["max_abs_diff"] <= tolerance and item["drift_samples"] == 0:
            required = int(ctx)
    return {
        "latent_frames": total_frames,
        "chunk_frames": chunk_frames,
        "tolerance": tolerance,
        "probe": curve,
        "required_context_frames": required,
    }


def _scales(config: dict[str, Any], *, deterministic: bool) -> list[float]:
    inference = config.get("inference") or {}
    noise_scale = float(inference.get("noise_scale", 0.667))
    length_scale = float(inference.get("length_scale", 1.0))
    noise_w = float(inference.get("noise_w", 0.8))
    if deterministic:
        noise_scale = 0.0
        noise_w = 0.0
    return [noise_scale, length_scale, noise_w]


def _inputs(np: Any, phoneme_ids: list[int], scales: list[float]) -> dict[str, Any]:
    return {
        "input": np.array([phoneme_ids], dtype=np.int64),
        "input_lengths": np.array([len(phoneme_ids)], dtype=np.int64),
        "scales": np.array(scales, dtype=np.float32),
    }


def _phonemize(
    config: dict[str, Any],
    language: str,
    labels: Iterable[str],
) -> dict[str, list[int]]:
    try:
        from piper_tts.config import PiperConfig  # type: ignore
        from piper_tts.phoneme_ids import phonemes_to_ids  # type: ignore
        from piper_tts.phonemize_espeak import EspeakPhonemizer  # type: ignore
    except ImportError as exc:  # pragma: no cover - env dependent
        raise RuntimeError(
            "qualification phonemization needs the 'piper_tts' package; "
            "install it in a scratch venv or precompute phrase inputs"
        ) from exc
    piper_config = PiperConfig.from_dict(config)
    phonemizer = EspeakPhonemizer()
    out: dict[str, list[int]] = {}
    for label in labels:
        sentences = phonemizer.phonemize(
            piper_config.espeak_voice,
            PHRASES[language][label],
            vowel_clusters=piper_config.vowel_clusters,
        )
        if len(sentences) != 1:
            _failure(f"qualification phrase {language}/{label} split into {len(sentences)} sentences")
        ids = phonemes_to_ids(sentences[0], piper_config.phoneme_id_map)
        out[label] = [int(v) for v in ids]
    return out


def _max_abs_diff_np(np: Any, a: Any, b: Any) -> tuple[float, float, int]:
    n = min(len(a), len(b))
    if n == 0:
        return 0.0, 0.0, int(len(a) - len(b))
    diff = np.asarray(a[:n], dtype=np.float64) - np.asarray(b[:n], dtype=np.float64)
    return float(np.max(np.abs(diff))), float(np.sqrt(np.mean(diff**2))), int(len(a) - len(b))


def evaluate_criteria(
    metrics: dict[str, Any],
    *,
    duration_tolerance_samples: int,
    criteria: dict[str, Any] | None = None,
) -> dict[str, Any]:
    """Evaluate qualification gate checks on summarized metrics (pure Python)."""
    limits = dict(CRITERIA)
    if criteria:
        limits.update(criteria)
    rf = metrics["receptive_field"]
    rt = metrics["roundtrip"]
    long_m = metrics["long"]
    medium_m = metrics["medium"]
    short_m = metrics["short"]

    required = rf.get("required_context_frames")
    budget = rf.get("context_budget_frames")
    at_budget = rf.get("max_abs_diff_at_context")
    rf_ok = (
        required is not None
        and budget is not None
        and required <= budget
        and at_budget is not None
        and at_budget <= limits["roundtrip_max_abs_diff"]
    )
    drift = abs(int(rt["max_abs_drift_samples"]))
    seam_d2 = rt.get("seam_d2_max_ratio")
    seam_step = rt.get("seam_step_max_ratio")
    # No-seam gate follows the spike: windowed output must be sample-identical
    # to full decode within float32 noise (max abs diff + zero drift).  The
    # seam second-difference/step ratios are reported as diagnostics only:
    # they can exceed 2x naturally when a seam falls in a low-amplitude region
    # or on a plosive transient, even when the residual is ~1e-6.
    roundtrip_ok = (
        rt["max_abs_diff"] <= limits["roundtrip_max_abs_diff"]
        and drift <= duration_tolerance_samples
    )
    long_first_ok = (
        long_m["first_pcm_p95_reduction_ratio"]
        >= limits["long_first_pcm_p95_reduction_min_ratio"]
    )
    medium_first_ok = (
        medium_m["first_pcm_p95_reduction_ratio"]
        >= limits["medium_first_pcm_p95_reduction_min_ratio"]
    )
    short_ok = (
        short_m["first_pcm_p95_regression_ms"]
        <= limits["short_first_pcm_p95_regression_max_ms"]
    )
    # ADR-0020 gates long total RTF on the p95 ratio.  The p50 ratio is kept
    # as a diagnostic because shared-host outliers inflate p95.
    long_rtf_p95 = long_m.get("total_rtf_ratio_p95")
    long_rtf_ok = (
        isinstance(long_rtf_p95, (int, float))
        and not isinstance(long_rtf_p95, bool)
        and long_rtf_p95 <= limits["long_total_rtf_ratio_max"]
    )

    checks = {
        "receptive_field": {
            "pass": bool(rf_ok),
            "required_context_frames": required,
            "context_budget_frames": budget,
            "max_abs_diff_at_context": at_budget,
            "criterion": f"required <= {budget} and diff_at_budget <= {limits['roundtrip_max_abs_diff']}",
        },
        "roundtrip": {
            "pass": bool(roundtrip_ok),
            "max_abs_diff": rt["max_abs_diff"],
            "max_abs_drift_samples": drift,
            "seam_d2_max_ratio": seam_d2,
            "seam_step_max_ratio": seam_step,
            "criterion": (
                f"max_abs_diff <= {limits['roundtrip_max_abs_diff']} and "
                f"|drift| <= {duration_tolerance_samples} samples; "
                "seam ratios informational"
            ),
        },
        "long_first_pcm": {
            "pass": bool(long_first_ok),
            "reduction_ratio": long_m["first_pcm_p95_reduction_ratio"],
            "criterion": f">= {limits['long_first_pcm_p95_reduction_min_ratio']}",
        },
        "medium_first_pcm": {
            "pass": bool(medium_first_ok),
            "reduction_ratio": medium_m["first_pcm_p95_reduction_ratio"],
            "criterion": f">= {limits['medium_first_pcm_p95_reduction_min_ratio']}",
        },
        "short_first_pcm": {
            "pass": bool(short_ok),
            "regression_ms": short_m["first_pcm_p95_regression_ms"],
            "criterion": f"<= {limits['short_first_pcm_p95_regression_max_ms']} ms",
        },
        "long_total_rtf": {
            "pass": bool(long_rtf_ok),
            "ratio_p95": long_rtf_p95,
            "ratio_p50": long_m.get("total_rtf_ratio_p50"),
            "criterion": (
                f"p95 ratio <= {limits['long_total_rtf_ratio_max']} "
                f"(spike target {limits['long_total_rtf_target_ratio']}); "
                "p50 recorded as diagnostic on shared host"
            ),
        },
    }
    failed = [name for name, check in checks.items() if not check["pass"]]
    return {
        "status": "pass" if not failed else "fail",
        "checks": checks,
        "failed": failed,
        "criteria": {
            **limits,
            "duration_tolerance_samples": duration_tolerance_samples,
            "context_budget_frames": budget,
        },
    }


def _run_baseline(sess: Any, inputs: dict[str, Any]) -> dict[str, Any]:
    t0 = time.perf_counter()
    out = sess.run(None, inputs)[0]
    t1 = time.perf_counter()
    samples = int(out.size)
    return {
        "first_pcm_ms": (t1 - t0) * 1000.0,
        "total_ms": (t1 - t0) * 1000.0,
        "samples": samples,
    }


def _run_split(
    enc_sess: Any,
    dec_sess: Any,
    inputs: dict[str, Any],
    *,
    hop: int,
    sample_rate: int,
    schedule: LibpiperSchedule,
) -> dict[str, Any]:
    t0 = time.perf_counter()
    z = enc_sess.run(None, inputs)[0]
    t_enc = time.perf_counter()
    res = decode_stream(
        dec_sess,
        z,
        hop=hop,
        sample_rate=sample_rate,
        schedule=schedule,
        t_zero=t0,
    )
    total_ms = (res["end_time"] - t0) * 1000.0
    first_pcm_ms = (res["first_decode_end"] - t0) * 1000.0
    return {
        "encoder_ms": (t_enc - t0) * 1000.0,
        "first_window_ms": (res["first_decode_end"] - t_enc) * 1000.0,
        "first_pcm_ms": first_pcm_ms,
        "total_ms": total_ms,
        "samples": int(len(res["audio"])),
        "frames": int(z.shape[2]),
        "n_windows": len(res["windows"]),
    }


def _summary_with_rtf(runs: list[dict[str, Any]], sample_rate: int) -> dict[str, Any]:
    for run in runs:
        duration = run["samples"] / sample_rate
        run["duration_s"] = duration
        run["rtf"] = (run["total_ms"] / 1000.0) / duration if duration > 0 else None
    keys = ["first_pcm_ms", "total_ms", "duration_s", "rtf", "samples"]
    if "encoder_ms" in runs[0]:
        keys = ["encoder_ms", "first_window_ms"] + keys + ["frames", "n_windows"]
    out = {key: summarize(run[key] for run in runs) for key in keys}
    return out


def _roundtrip_phrase(
    np: Any,
    full_sess: Any,
    enc_sess: Any,
    dec_sess: Any,
    config: dict[str, Any],
    phoneme_ids: list[int],
    *,
    hop: int,
    sample_rate: int,
    schedule: LibpiperSchedule,
) -> dict[str, Any]:
    inputs = _inputs(np, phoneme_ids, _scales(config, deterministic=True))
    full_audio = full_sess.run(None, inputs)[0].reshape(-1).astype(np.float32)
    z = enc_sess.run(None, inputs)[0]
    frames = int(z.shape[2])
    decoder_audio = dec_sess.run(None, {"z": z})[0].reshape(-1).astype(np.float32)
    windowed = decode_stream(
        dec_sess,
        z,
        hop=hop,
        sample_rate=sample_rate,
        schedule=schedule,
    )
    win_audio = windowed["audio"].astype(np.float32)
    diff_full, rms_full, drift_full = _max_abs_diff_np(np, win_audio, full_audio)
    diff_dec, rms_dec, drift_dec = _max_abs_diff_np(np, win_audio, decoder_audio)
    diff_fd, rms_fd, drift_fd = _max_abs_diff_np(np, decoder_audio, full_audio)
    seams = seam_metrics(win_audio, full_audio, windowed["seams"], sample_rate)
    return {
        "frames": frames,
        "samples": int(len(win_audio)),
        "expected_samples": frames * hop,
        "window_count": len(windowed["windows"]),
        "full_vs_split_decoder": {
            "max_abs_diff": diff_fd,
            "rms_diff": rms_fd,
            "drift_samples": drift_fd,
        },
        "windowed_vs_full_decoder": {
            "max_abs_diff": diff_dec,
            "rms_diff": rms_dec,
            "drift_samples": drift_dec,
        },
        "windowed_vs_full_graph": {
            "max_abs_diff": diff_full,
            "rms_diff": rms_full,
            "drift_samples": drift_full,
        },
        "seam": seams,
    }


def _measure_timing(
    np: Any,
    full_sess: Any,
    enc_sess: Any,
    dec_sess: Any,
    config: dict[str, Any],
    phoneme_ids: list[int],
    *,
    hop: int,
    sample_rate: int,
    schedule_factory,
    reps: int,
    warmup: int,
) -> dict[str, Any]:
    inputs = _inputs(np, phoneme_ids, _scales(config, deterministic=False))
    for _ in range(warmup):
        _run_baseline(full_sess, inputs)
        _run_split(
            enc_sess,
            dec_sess,
            inputs,
            hop=hop,
            sample_rate=sample_rate,
            schedule=schedule_factory(),
        )
    base_runs: list[dict[str, Any]] = []
    split_runs: list[dict[str, Any]] = []
    for _ in range(reps):
        base_runs.append(_run_baseline(full_sess, inputs))
        split_runs.append(
            _run_split(
                enc_sess,
                dec_sess,
                inputs,
                hop=hop,
                sample_rate=sample_rate,
                schedule=schedule_factory(),
            )
        )
    base_summary = _summary_with_rtf([dict(r) for r in base_runs], sample_rate)
    split_summary = _summary_with_rtf([dict(r) for r in split_runs], sample_rate)
    return {
        "baseline": base_summary,
        "split": split_summary,
        "baseline_runs": base_runs,
        "split_runs": split_runs,
    }


def qualify_bundle(
    bundle_dir: Path,
    model_path: Path,
    *,
    config_path: Path | None = None,
    threads: int = DEFAULT_THREADS,
    warmup: int = DEFAULT_WARMUP,
    reps_long: int = DEFAULT_REPS_LONG,
    reps_medium: int = DEFAULT_REPS_MEDIUM,
    reps_short: int = DEFAULT_REPS_SHORT,
) -> dict[str, Any]:
    """Run receptive-field probe, round-trip and timing qualification."""
    np, ort = require_runtime()
    onnx = require_onnx()
    bundle_dir = bundle_dir.resolve()
    model_path = model_path.resolve()
    split_path = bundle_dir / "split.json"
    meta = read_json(split_path)
    if config_path is None:
        config_path = model_path.with_suffix(".onnx.json")
    config_path = config_path.resolve()
    config = read_json(config_path)
    identity = voice_identity(model_path, config)
    language = identity["language_code"][:2].lower()
    if language not in PHRASES:
        _failure(f"no fixed qualification phrases for language {language!r}")
    for name, record in (
        ("encoder.onnx", meta["assets"]["encoder"]),
        ("decoder.onnx", meta["assets"]["decoder"]),
    ):
        actual = file_record(bundle_dir / name, name)
        if actual["sha256"] != record["sha256"] or actual["size"] != record["size"]:
            _failure(f"{name} does not match split.json checksum; re-split first")
    if meta["source"]["onnx"]["sha256"] != file_record(model_path, meta["source"]["onnx"]["file"])["sha256"]:
        _failure("source model sha256 does not match split.json")

    hop = int(meta["model"]["hop_length"])
    sample_rate = int(meta["model"]["sample_rate"])
    context_frames = int(meta["streaming"]["context_frames"])
    schedule_factory = lambda: LibpiperSchedule(ctx=context_frames)

    phrase_ids = _phonemize(config, language, ("short", "medium", "long"))
    full_sess = make_session(model_path, threads)
    enc_sess = make_session(bundle_dir / "encoder.onnx", threads)
    dec_sess = make_session(bundle_dir / "decoder.onnx", threads)

    # Receptive-field probe on deterministic latent from the long phrase.
    probe_inputs = _inputs(np, phrase_ids["long"], _scales(config, deterministic=True))
    z_long = enc_sess.run(None, probe_inputs)[0]
    rf = probe_receptive_field(dec_sess, z_long, hop=hop)
    rf["context_budget_frames"] = context_frames
    probe_at_budget = None
    for item in rf["probe"]:
        if item["context_frames"] == context_frames:
            probe_at_budget = item["max_abs_diff"]
            break
    rf["max_abs_diff_at_context"] = probe_at_budget

    # Deterministic round-trip per fixed phrase.
    phrase_results = []
    roundtrip_worst_diff = 0.0
    roundtrip_worst_drift = 0
    roundtrip_seam_d2 = None
    roundtrip_seam_step = None
    for label in ("short", "medium", "long"):
        rt = _roundtrip_phrase(
            np,
            full_sess,
            enc_sess,
            dec_sess,
            config,
            phrase_ids[label],
            hop=hop,
            sample_rate=sample_rate,
            schedule=schedule_factory(),
        )
        phrase_results.append(
            {
                "label": label,
                "language": language,
                "text": PHRASES[language][label],
                "phoneme_count": len(phrase_ids[label]),
                "phoneme_ids_sha256": hashlib.sha256(
                    json.dumps(phrase_ids[label], separators=(",", ":")).encode()
                ).hexdigest(),
                **rt,
            }
        )
        roundtrip_worst_diff = max(
            roundtrip_worst_diff,
            rt["windowed_vs_full_graph"]["max_abs_diff"],
        )
        roundtrip_worst_drift = max(
            roundtrip_worst_drift,
            abs(rt["windowed_vs_full_graph"]["drift_samples"]),
        )
        seam = rt["seam"]
        if seam["seam_d2_max_ratio"] is not None:
            roundtrip_seam_d2 = max(roundtrip_seam_d2 or 0.0, seam["seam_d2_max_ratio"])
            roundtrip_seam_step = max(
                roundtrip_seam_step or 0.0, seam["seam_step_max_ratio"]
            )

    timing = {
        "short": _measure_timing(
            np,
            full_sess,
            enc_sess,
            dec_sess,
            config,
            phrase_ids["short"],
            hop=hop,
            sample_rate=sample_rate,
            schedule_factory=schedule_factory,
            reps=reps_short,
            warmup=warmup,
        ),
        "medium": _measure_timing(
            np,
            full_sess,
            enc_sess,
            dec_sess,
            config,
            phrase_ids["medium"],
            hop=hop,
            sample_rate=sample_rate,
            schedule_factory=schedule_factory,
            reps=reps_medium,
            warmup=warmup,
        ),
        "long": _measure_timing(
            np,
            full_sess,
            enc_sess,
            dec_sess,
            config,
            phrase_ids["long"],
            hop=hop,
            sample_rate=sample_rate,
            schedule_factory=schedule_factory,
            reps=reps_long,
            warmup=warmup,
        ),
    }
    long_base = timing["long"]["baseline"]["first_pcm_ms"]
    long_split = timing["long"]["split"]["first_pcm_ms"]
    medium_base = timing["medium"]["baseline"]["first_pcm_ms"]
    medium_split = timing["medium"]["split"]["first_pcm_ms"]
    short_base = timing["short"]["baseline"]["first_pcm_ms"]
    short_split = timing["short"]["split"]["first_pcm_ms"]
    long_reduction = (
        1.0 - long_split["p95"] / long_base["p95"] if long_base["p95"] else 0.0
    )
    medium_reduction = (
        1.0 - medium_split["p95"] / medium_base["p95"] if medium_base["p95"] else 0.0
    )
    short_regression = short_split["p95"] - short_base["p95"]
    long_rtf_ratio = (
        timing["long"]["split"]["rtf"]["p50"] / timing["long"]["baseline"]["rtf"]["p50"]
        if timing["long"]["baseline"]["rtf"]["p50"]
        else float("nan")
    )
    long_rtf_ratio_p95 = (
        timing["long"]["split"]["rtf"]["p95"] / timing["long"]["baseline"]["rtf"]["p95"]
        if timing["long"]["baseline"]["rtf"]["p95"]
        else float("nan")
    )
    short_rtf_ratio = (
        timing["short"]["split"]["rtf"]["p50"] / timing["short"]["baseline"]["rtf"]["p50"]
        if timing["short"]["baseline"]["rtf"]["p50"]
        else float("nan")
    )
    metrics = {
        "receptive_field": {
            "required_context_frames": rf["required_context_frames"],
            "context_budget_frames": context_frames,
            "max_abs_diff_at_context": probe_at_budget,
        },
        "roundtrip": {
            "max_abs_diff": roundtrip_worst_diff,
            "max_abs_drift_samples": roundtrip_worst_drift,
            "seam_d2_max_ratio": roundtrip_seam_d2,
            "seam_step_max_ratio": roundtrip_seam_step,
        },
        "medium": {
            "first_pcm_p95_reduction_ratio": medium_reduction,
        },
        "long": {
            "first_pcm_p95_reduction_ratio": long_reduction,
            "total_rtf_ratio_p50": long_rtf_ratio,
            "total_rtf_ratio_p95": long_rtf_ratio_p95,
        },
        "short": {
            "first_pcm_p95_regression_ms": short_regression,
            "total_rtf_ratio_p50_diagnostic": short_rtf_ratio,
        },
    }
    evaluation = evaluate_criteria(metrics, duration_tolerance_samples=hop)

    loadavg = None
    try:
        loadavg = [float(v) for v in Path("/proc/loadavg").read_text().split()[:3]]
    except OSError:
        pass
    mem_available_gb = None
    try:
        for line in Path("/proc/meminfo").read_text().splitlines():
            if line.startswith("MemAvailable:"):
                mem_available_gb = int(line.split()[1]) / (1024.0 * 1024.0)
    except OSError:
        pass
    environment = {
        "python": sys.version.split()[0],
        "onnx": getattr(onnx, "__version__", None),
        "onnxruntime": getattr(ort, "__version__", None),
        "numpy": getattr(np, "__version__", None),
        "threads": threads,
        "warmup": warmup,
        "reps_long": reps_long,
        "reps_medium": reps_medium,
        "reps_short": reps_short,
        "gomaxprocs": os.environ.get("GOMAXPROCS"),
        "cpu_count": os.cpu_count(),
        "loadavg_at_start": loadavg,
        "mem_available_gb": mem_available_gb,
        "host_note": "shared host; timings are comparative to the same-run baseline",
    }
    result = {
        "schema_version": 1,
        "status": evaluation["status"],
        "bundle": {
            "path": str(bundle_dir),
            "voice": meta["source"]["voice"],
            "quality": meta["source"]["quality"],
            "encoder_sha256": meta["assets"]["encoder"]["sha256"],
            "decoder_sha256": meta["assets"]["decoder"]["sha256"],
        },
        "source": meta["source"],
        "environment": environment,
        "streaming": {
            "context_frames": context_frames,
            "context_frames_required": rf["required_context_frames"],
            "context_probe_tolerance": rf["tolerance"],
            "context_probe": rf["probe"],
            "scheduler": schedule_factory().record(),
        },
        "roundtrip": {
            "max_abs_diff": roundtrip_worst_diff,
            "max_abs_drift_samples": roundtrip_worst_drift,
            "seam_d2_max_ratio": roundtrip_seam_d2,
            "seam_step_max_ratio": roundtrip_seam_step,
            "duration_tolerance_samples": hop,
        },
        "phrases": phrase_results,
        "timing": timing,
        "metrics": metrics,
        "criteria": evaluation["criteria"],
        "checks": evaluation["checks"],
        "failed": evaluation["failed"],
    }
    meta["streaming"]["context_frames_required"] = rf["required_context_frames"]
    meta["streaming"]["context_probe"] = rf["probe"]
    meta["qualification"] = {
        "status": evaluation["status"],
        "failed": evaluation["failed"],
        "criteria": evaluation["criteria"],
        "checks": evaluation["checks"],
        "roundtrip": {
            "max_abs_diff": roundtrip_worst_diff,
            "max_abs_drift_samples": roundtrip_worst_drift,
            "seam_d2_max_ratio": roundtrip_seam_d2,
            "seam_step_max_ratio": roundtrip_seam_step,
            "duration_tolerance_samples": hop,
        },
        "phrases": [
            {
                "label": p["label"],
                "language": p["language"],
                "text": p["text"],
                "phoneme_count": p["phoneme_count"],
                "phoneme_ids_sha256": p["phoneme_ids_sha256"],
                "frames": p["frames"],
                "samples": p["samples"],
                "window_count": p["window_count"],
                "windowed_vs_full_graph": p["windowed_vs_full_graph"],
                "seam": p["seam"],
            }
            for p in phrase_results
        ],
        "timing": {
            label: {
                "baseline": timing[label]["baseline"],
                "split": timing[label]["split"],
            }
            for label in ("short", "medium", "long")
        },
        "environment": environment,
    }
    write_json(split_path, meta)
    return result


# ---------------------------------------------------------------------------
# Verification and packaging (pure stdlib)
# ---------------------------------------------------------------------------


def _is_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def _is_finite_number(value: Any) -> bool:
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    return math.isfinite(float(value))


def _validate_streaming_qualification(
    meta: dict[str, Any], *, require_pass: bool
) -> list[str]:
    """Validate streaming context bounds and qualification evidence.

    Fails closed: a qualified (``pass``) bundle must have bounded context
    (<= 12 frames), an integer ``context_frames_required`` backed by probe
    records, every required ADR check literally passing, and an empty
    ``failed`` list.  Types are validated before comparisons so malformed
    JSON never raises.
    """
    errors: list[str] = []
    streaming = meta.get("streaming")
    if not isinstance(streaming, dict):
        streaming = {}
        errors.append("split.json streaming must be an object")
    context = streaming.get("context_frames")
    context_valid = False
    if not _is_int(context) or context <= 0:
        errors.append("split.json streaming.context_frames must be positive int")
    elif context > MAX_CONTEXT_FRAMES:
        errors.append(
            f"split.json streaming.context_frames {context} exceeds maximum "
            f"{MAX_CONTEXT_FRAMES}"
        )
    else:
        context_valid = True
    required = streaming.get("context_frames_required")
    required_valid = False
    if required is not None:
        if not _is_int(required) or required < 0:
            errors.append(
                "split.json streaming.context_frames_required must be an "
                f"integer >= 0 or null, got {required!r}"
            )
        else:
            required_errors = []
            if context_valid and required > context:
                required_errors.append(
                    f"context_frames_required {required} exceeds context_frames {context}"
                )
            if required > MAX_CONTEXT_FRAMES:
                required_errors.append(
                    f"context_frames_required {required} exceeds maximum "
                    f"{MAX_CONTEXT_FRAMES}"
                )
            if required_errors:
                errors.extend(required_errors)
            else:
                required_valid = True
    qualification = meta.get("qualification")
    if qualification is None:
        qualification = {}
    if not isinstance(qualification, dict):
        errors.append("split.json qualification must be an object")
        qualification = {}
    status = qualification.get("status")
    if status not in ("pending", "pass", "fail"):
        errors.append(f"invalid qualification status: {status!r}")
    if require_pass and status != "pass":
        errors.append(f"qualification status is {status!r}, pass required")
    if status != "pass":
        return errors
    if required is None:
        errors.append("qualified bundle missing streaming.context_frames_required")
    elif not required_valid and not any("context_frames_required" in e for e in errors):
        errors.append("qualified bundle has invalid streaming.context_frames_required")
    probe = streaming.get("context_probe")
    if probe is None:
        errors.append("qualified bundle missing streaming.context_probe")
    elif not isinstance(probe, list) or not probe:
        errors.append("qualified bundle streaming.context_probe must be a non-empty array")
    else:
        for index, item in enumerate(probe):
            if not isinstance(item, dict) or not item:
                errors.append(
                    f"qualified bundle streaming.context_probe[{index}] must be a non-empty object"
                )
                continue
            for key in ("context_frames", "max_abs_diff", "rms_diff", "drift_samples"):
                if key not in item:
                    errors.append(
                        f"qualified bundle streaming.context_probe[{index}] missing {key}"
                    )
                elif key == "context_frames":
                    if not _is_int(item[key]):
                        errors.append(
                            f"qualified bundle streaming.context_probe[{index}].{key} "
                            "must be an integer"
                        )
                elif not _is_finite_number(item[key]):
                    errors.append(
                        f"qualified bundle streaming.context_probe[{index}].{key} "
                        "must be a finite number"
                    )
    checks = qualification.get("checks")
    if checks is None:
        errors.append("qualified bundle missing qualification.checks")
    elif not isinstance(checks, dict) or not checks:
        errors.append("qualified bundle qualification.checks must be a non-empty object")
    else:
        missing_checks = [
            name for name in REQUIRED_QUALIFICATION_CHECKS if name not in checks
        ]
        if missing_checks:
            errors.append(
                "qualified bundle missing qualification checks: "
                + ", ".join(missing_checks)
            )
        for name, check in checks.items():
            if not isinstance(check, dict) or not check:
                errors.append(f"qualification.checks.{name} must be a non-empty object")
                continue
            if "pass" not in check:
                errors.append(f"qualification.checks.{name} missing pass")
            elif check.get("pass") is not True:
                errors.append(f"qualification.checks.{name} did not pass")
    failed = qualification.get("failed")
    if failed is None:
        errors.append("qualified bundle missing qualification.failed")
    elif not isinstance(failed, list) or failed:
        errors.append("qualification.failed must be an empty array")
    return errors


def verify_bundle(bundle_dir: Path, *, require_pass: bool = False) -> list[str]:
    errors: list[str] = []
    if bundle_dir.is_symlink():
        return [f"bundle path must not be a symlink: {bundle_dir}"]
    bundle_dir = bundle_dir.resolve()
    if not bundle_dir.is_dir():
        return [f"bundle directory not found: {bundle_dir}"]
    for name in BUNDLE_FILES:
        path = bundle_dir / name
        try:
            mode = os.lstat(path).st_mode
        except FileNotFoundError:
            errors.append(f"missing required file: {name}")
            continue
        except OSError as exc:
            errors.append(f"cannot stat required file {name}: {exc}")
            continue
        if stat.S_ISLNK(mode):
            errors.append(f"symlink not allowed in bundle: {name}")
        elif not stat.S_ISREG(mode):
            errors.append(f"required file is not a regular file: {name}")
    for name in BUNDLE_DIRS:
        path = bundle_dir / name
        try:
            mode = os.lstat(path).st_mode
        except FileNotFoundError:
            errors.append(f"missing required directory: {name}/")
            continue
        except OSError as exc:
            errors.append(f"cannot stat required directory {name}/: {exc}")
            continue
        if stat.S_ISLNK(mode):
            errors.append(f"symlink not allowed in bundle: {name}")
        elif not stat.S_ISDIR(mode):
            errors.append(f"missing required directory: {name}/")
    try:
        root_entries = [p.name for p in bundle_dir.iterdir()]
    except OSError as exc:
        return [f"cannot list bundle directory: {exc}"]
    root_onnx = sorted(name for name in root_entries if name.endswith(".onnx"))
    if root_onnx != ["decoder.onnx", "encoder.onnx"]:
        errors.append(
            f"root .onnx entries must be exactly decoder.onnx and encoder.onnx, got {root_onnx}"
        )
    sidecars = sorted(name for name in root_entries if name.endswith(".onnx.json"))
    if len(sidecars) != 1:
        errors.append(f"expected exactly one *.onnx.json sidecar, got {sidecars}")
    allowed_root = set(BUNDLE_FILES) | set(BUNDLE_DIRS) | set(sidecars)
    for name in sorted(root_entries):
        if name not in allowed_root:
            errors.append(f"unexpected root entry in bundle: {name}")
    for dirpath, dirnames, filenames in os.walk(bundle_dir, followlinks=False):
        dirnames.sort()
        for name in sorted(dirnames) + sorted(filenames):
            path = Path(dirpath) / name
            rel = path.relative_to(bundle_dir)
            try:
                mode = os.lstat(path).st_mode
            except OSError as exc:
                errors.append(f"cannot stat bundle entry {rel}: {exc}")
                continue
            if stat.S_ISLNK(mode):
                errors.append(f"symlink not allowed in bundle: {rel.as_posix()}")
                continue
            if not (stat.S_ISREG(mode) or stat.S_ISDIR(mode)):
                errors.append(f"unsupported entry type in bundle: {rel.as_posix()}")
                continue
            if stat.S_ISREG(mode) and (
                path.name.endswith(".tar") or ".tar." in path.name or path.name.endswith(".tgz")
            ):
                errors.append(f"forbidden archive inside bundle: {rel.as_posix()}")
    split_path = bundle_dir / "split.json"
    if not split_path.is_file() or split_path.is_symlink():
        return errors
    try:
        meta = read_json(split_path)
    except (OSError, json.JSONDecodeError) as exc:
        errors.append(f"invalid split.json: {exc}")
        return errors
    if not isinstance(meta, dict):
        return errors + ["split.json must be a JSON object"]
    if meta.get("schema_version") != SPLIT_JSON_SCHEMA_VERSION:
        errors.append(f"unsupported split.json schema_version: {meta.get('schema_version')!r}")
    splitter = meta.get("splitter") or {}
    if splitter.get("name") != SPLITTER_NAME or not splitter.get("version"):
        errors.append("split.json splitter name/version missing")
    source = meta.get("source") or {}
    source_onnx = source.get("onnx") or {}
    if not HEX64_RE.match(str(source_onnx.get("sha256") or "")):
        errors.append("split.json source.onnx.sha256 missing or invalid")
    expected_voice = source.get("voice")
    if len(sidecars) == 1 and expected_voice and sidecars[0] != f"{expected_voice}.onnx.json":
        errors.append(
            f"config sidecar {sidecars[0]} does not match split.json voice {expected_voice}"
        )
    assets = meta.get("assets") or {}
    for name, key in (("encoder.onnx", "encoder"), ("decoder.onnx", "decoder")):
        record = assets.get(key) or {}
        path = bundle_dir / name
        if not path.is_file() or path.is_symlink():
            continue
        if record.get("file") != name:
            errors.append(f"split.json assets.{key}.file must be {name}")
        try:
            actual_sha = sha256_file(path)
            actual_size = path.stat().st_size
        except OSError as exc:
            errors.append(f"cannot read {name}: {exc}")
            continue
        if record.get("sha256") != actual_sha:
            errors.append(f"checksum mismatch for {name}")
        if record.get("size") != actual_size:
            errors.append(f"size mismatch for {name}")
    model = meta.get("model") or {}
    for key in ("hop_length", "sample_rate", "frame_rate_hz", "latent_name"):
        if key not in model:
            errors.append(f"split.json model.{key} missing")
    errors.extend(_validate_streaming_qualification(meta, require_pass=require_pass))
    return errors


def canonical_split_meta(meta: dict[str, Any]) -> dict[str, Any]:
    """Return qualification metadata with run-dependent timing fields removed.

    ``split.json`` is part of the deterministic catalog archive, but timing
    and environment, plus the check numbers derived from them, vary between
    qualification runs on a shared host.  Keep the pass/fail decisions,
    criteria and deterministic probe/roundtrip data in the published meta.
    """
    canonical = json.loads(json.dumps(meta))
    qualification = canonical.get("qualification")
    if not isinstance(qualification, dict):
        return canonical
    qualification.pop("timing", None)
    qualification.pop("environment", None)
    checks = qualification.get("checks")
    if isinstance(checks, dict):
        for name, keys in (
            ("long_first_pcm", ("reduction_ratio",)),
            ("medium_first_pcm", ("reduction_ratio",)),
            ("short_first_pcm", ("regression_ms",)),
            ("long_total_rtf", ("ratio_p50", "ratio_p95")),
        ):
            check = checks.get(name)
            if isinstance(check, dict):
                for key in keys:
                    check.pop(key, None)
    return canonical


def canonical_split_bytes(meta: dict[str, Any]) -> bytes:
    canonical = canonical_split_meta(meta)
    return (
        json.dumps(canonical, indent=2, ensure_ascii=False, sort_keys=False) + "\n"
    ).encode("utf-8")


def _tar_add_bytes(tar: tarfile.TarFile, arcname: str, data: bytes, root: str) -> None:
    info = tarfile.TarInfo(name=f"{root}/{arcname}")
    info.size = len(data)
    info.mode = 0o644
    info.mtime = 0
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    tar.addfile(info, io.BytesIO(data))


def _read_regular_bytes(path: Path, what: str) -> bytes:
    """Read a regular non-symlink file without following links."""
    try:
        st = os.lstat(path)
    except OSError as exc:
        raise FileNotFoundError(f"{what} missing: {path}") from exc
    if stat.S_ISLNK(st.st_mode):
        raise ValueError(f"{what} must not be a symlink: {path}")
    if not stat.S_ISREG(st.st_mode):
        raise ValueError(f"{what} must be a regular file: {path}")
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_CLOEXEC", 0)
    try:
        fd = os.open(path, flags)
    except OSError as exc:
        raise ValueError(f"cannot open {what} {path}: {exc}") from exc
    try:
        fst = os.fstat(fd)
        if not stat.S_ISREG(fst.st_mode):
            raise ValueError(f"{what} must be a regular file: {path}")
        chunks: list[bytes] = []
        while True:
            chunk = os.read(fd, 1 << 20)
            if not chunk:
                break
            chunks.append(chunk)
        return b"".join(chunks)
    finally:
        os.close(fd)


def _tar_add_path(
    tar: tarfile.TarFile, arcname: str, source: Path, root: str
) -> None:
    try:
        st = os.lstat(source)
    except OSError as exc:
        raise FileNotFoundError(f"bundle input missing: {arcname} ({source})") from exc
    if stat.S_ISLNK(st.st_mode):
        raise ValueError(f"bundle input must not be a symlink: {arcname} ({source})")
    if stat.S_ISDIR(st.st_mode):
        info = tarfile.TarInfo(name=f"{root}/{arcname}")
        info.type = tarfile.DIRTYPE
        info.mode = 0o755
        info.mtime = 0
        info.uid = info.gid = 0
        info.uname = info.gname = ""
        tar.addfile(info)
        with os.scandir(source) as scan:
            names = sorted(entry.name for entry in scan)
        for name in names:
            _tar_add_path(tar, f"{arcname}/{name}", source / name, root)
        return
    if not stat.S_ISREG(st.st_mode):
        raise ValueError(f"bundle input must be a regular file or directory: {arcname}")
    data = _read_regular_bytes(source, f"bundle input {arcname}")
    info = tarfile.TarInfo(name=f"{root}/{arcname}")
    info.size = len(data)
    info.mode = 0o644
    info.mtime = 0
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    tar.addfile(info, io.BytesIO(data))


def package_bundle(
    *,
    voice_id: str,
    source_dir: Path,
    split_dir: Path,
    out_dir: Path,
    version: str,
) -> dict[str, Any]:
    """Create a deterministic flat streaming bundle .tar.gz."""
    archive_name = asset_archive_name(voice_id, version)
    root = bundle_root_name(voice_id)
    members = bundle_member_paths(
        voice_id=voice_id, source_dir=source_dir.resolve(), split_dir=split_dir.resolve()
    )
    for arcname, path in members:
        try:
            st = os.lstat(path)
        except OSError:
            raise FileNotFoundError(f"bundle input missing: {arcname} ({path})") from None
        if stat.S_ISLNK(st.st_mode):
            raise ValueError(f"bundle input must not be a symlink: {arcname} ({path})")
        if not (stat.S_ISREG(st.st_mode) or stat.S_ISDIR(st.st_mode)):
            raise ValueError(
                f"bundle input must be a regular file or directory: {arcname} ({path})"
            )
    try:
        canonical_split = canonical_split_bytes(read_json(split_dir / "split.json"))
    except (OSError, json.JSONDecodeError, ValueError) as exc:
        raise ValueError(f"cannot canonicalize split.json: {exc}") from exc
    out_dir = out_dir.resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    archive_path = out_dir / archive_name
    tmp_path = archive_path.with_name(archive_path.name + ".tmp")
    with tmp_path.open("wb") as raw:
        import gzip

        with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as gz:
            with tarfile.open(fileobj=gz, mode="w") as tar:
                root_info = tarfile.TarInfo(name=root)
                root_info.type = tarfile.DIRTYPE
                root_info.mode = 0o755
                root_info.mtime = 0
                root_info.uid = root_info.gid = 0
                root_info.uname = root_info.gname = ""
                tar.addfile(root_info)
                for arcname, path in members:
                    if arcname == "split.json":
                        _tar_add_bytes(tar, arcname, canonical_split, root)
                    else:
                        _tar_add_path(tar, arcname, path, root)
                # Split dir files are passed explicitly above; do not sweep
                # source_dir so unqualified/source .onnx files never leak in.
    tmp_path.replace(archive_path)
    digest = sha256_file(archive_path)
    sha_path = out_dir / (archive_name + ".sha256")
    sha_path.write_text(f"{digest}  {archive_name}\n", encoding="utf-8")
    return {
        "archive": str(archive_path),
        "archive_name": archive_name,
        "sha256": digest,
        "size": archive_path.stat().st_size,
        "root": root,
        "sha256_file": str(sha_path),
    }


# ---------------------------------------------------------------------------
# Catalog set packaging (standard library when splitting is done elsewhere)
# ---------------------------------------------------------------------------


def load_piper_model_pins(lock_path: Path) -> dict[str, dict[str, Any]]:
    """Read and validate the five upstream Piper archive pins from the lock."""
    lock_path = Path(lock_path)
    try:
        doc = read_json(lock_path)
    except (OSError, json.JSONDecodeError) as exc:
        raise ValueError(f"cannot read upstream lock {lock_path}: {exc}") from exc
    entries = doc.get("entries") if isinstance(doc, dict) else None
    if not isinstance(entries, list):
        raise ValueError(f"upstream lock {lock_path} has no entries list")
    piper_entries = [
        entry
        for entry in entries
        if isinstance(entry, dict) and entry.get("id") == PIPER_MODELS_LOCK_ID
    ]
    if len(piper_entries) != 1:
        raise ValueError(
            f"upstream lock {lock_path} must contain exactly one {PIPER_MODELS_LOCK_ID} entry"
        )
    artifacts = piper_entries[0].get("expected_artifacts")
    if not isinstance(artifacts, list):
        raise ValueError(f"{PIPER_MODELS_LOCK_ID} entry has no expected_artifacts list")
    pins: dict[str, dict[str, Any]] = {}
    for artifact in artifacts:
        if not isinstance(artifact, dict):
            raise ValueError(f"{PIPER_MODELS_LOCK_ID} expected_artifacts entry must be an object")
        voice = artifact.get("id")
        if not isinstance(voice, str) or not voice:
            raise ValueError(f"{PIPER_MODELS_LOCK_ID} artifact has invalid id: {voice!r}")
        if voice in pins:
            raise ValueError(f"{PIPER_MODELS_LOCK_ID} duplicates artifact id {voice!r}")
        sha = artifact.get("sha256")
        size = artifact.get("size")
        url = artifact.get("url")
        if not isinstance(sha, str) or not HEX64_RE.match(sha):
            raise ValueError(f"{PIPER_MODELS_LOCK_ID} {voice}: invalid sha256")
        if not isinstance(size, int) or isinstance(size, bool) or size <= 0:
            raise ValueError(f"{PIPER_MODELS_LOCK_ID} {voice}: invalid size")
        if not isinstance(url, str) or not url.startswith("https://"):
            raise ValueError(f"{PIPER_MODELS_LOCK_ID} {voice}: invalid url")
        pins[voice] = {"sha256": sha, "size": size, "url": url}
    missing = [voice for voice in PIPER_STREAMING_VOICES if voice not in pins]
    if missing:
        raise ValueError(
            f"{PIPER_MODELS_LOCK_ID} is missing pinned model(s): {', '.join(missing)}"
        )
    return {voice: pins[voice] for voice in PIPER_STREAMING_VOICES}


def _is_complete_source_dir(path: Path, voice: str) -> bool:
    return (
        path.is_dir()
        and (path / f"{voice}.onnx").is_file()
        and (path / f"{voice}.onnx.json").is_file()
        and (path / "tokens.txt").is_file()
        and (path / "espeak-ng-data").is_dir()
    )


def locate_source_dir(root: Path, voice: str) -> Path:
    """Find the extracted Piper model directory for *voice* below *root*."""
    root = Path(root).resolve()
    if not root.is_dir():
        raise FileNotFoundError(f"source root not found: {root}")
    candidates = (
        root / voice,
        root / f"vits-piper-{voice}",
        root / voice / f"vits-piper-{voice}",
    )
    for candidate in candidates:
        if _is_complete_source_dir(candidate, voice):
            return candidate.resolve()
    matches = sorted(
        onnx.parent.resolve()
        for onnx in root.rglob(f"{voice}.onnx")
        if _is_complete_source_dir(onnx.parent, voice)
    )
    unique: list[Path] = []
    for match in matches:
        if match not in unique:
            unique.append(match)
    if not unique:
        raise FileNotFoundError(
            f"source model for {voice} not found below {root} "
            f"(need {voice}.onnx, {voice}.onnx.json, tokens.txt, espeak-ng-data/)"
        )
    if len(unique) > 1:
        raise ValueError(f"multiple source model directories for {voice}: {unique}")
    return unique[0]


def _validate_tar_members(
    tar: tarfile.TarFile, *, root: str | None = None
) -> list[tarfile.TarInfo]:
    """Return members only if every entry is a safe regular file or directory."""
    members = tar.getmembers()
    seen: set[str] = set()
    for member in members:
        name = member.name
        pure = PurePosixPath(name)
        if (
            not name
            or pure.is_absolute()
            or ".." in pure.parts
            or re.match(r"^[A-Za-z]:", name)
        ):
            raise ValueError(f"unsafe archive member path: {name!r}")
        if member.issym() or member.islnk():
            raise ValueError(f"archive member must not be a link: {name!r}")
        if not (member.isfile() or member.isdir()):
            raise ValueError(f"unsupported archive member type: {name!r}")
        normalized = pure.as_posix()
        if normalized in ("", "."):
            raise ValueError(f"unsafe archive member path: {name!r}")
        if normalized in seen:
            raise ValueError(f"duplicate archive member path: {name!r}")
        seen.add(normalized)
        if root is not None and (not pure.parts or pure.parts[0] != root):
            raise ValueError(f"archive member outside expected root {root!r}: {name!r}")
    return members


def _extract_tar_members(
    tar: tarfile.TarFile, members: list[tarfile.TarInfo], dest: Path
) -> None:
    """Extract validated regular files/dirs manually without links or filter=."""
    base = dest.resolve()
    for member in members:
        pure = PurePosixPath(member.name)
        target = base.joinpath(*pure.parts)
        try:
            target.relative_to(base)
        except ValueError as exc:
            raise ValueError(f"archive member escapes destination: {member.name!r}") from exc
        if member.isdir():
            target.mkdir(parents=True, exist_ok=True)
            continue
        target.parent.mkdir(parents=True, exist_ok=True)
        if target.exists() or target.is_symlink():
            raise ValueError(f"archive member would overwrite path: {member.name!r}")
        source = tar.extractfile(member)
        if source is None:
            raise ValueError(f"archive member has no data: {member.name!r}")
        with target.open("xb") as handle:
            shutil.copyfileobj(source, handle)


def _safe_extract_upstream_archive(
    archive_path: Path, dest: Path, pin: dict[str, Any]
) -> Path:
    """Verify a pinned upstream archive and extract it into a fresh directory."""
    archive_path = Path(archive_path)
    if archive_path.is_symlink() or not archive_path.is_file():
        raise FileNotFoundError(f"upstream archive missing: {archive_path}")
    actual_size = archive_path.stat().st_size
    if actual_size != pin["size"]:
        raise ValueError(
            f"upstream archive {archive_path} size mismatch: "
            f"expected {pin['size']}, got {actual_size}"
        )
    actual_sha = sha256_file(archive_path)
    if actual_sha != pin["sha256"]:
        raise ValueError(
            f"upstream archive {archive_path} sha256 mismatch: "
            f"expected {pin['sha256']}, got {actual_sha}"
        )
    dest = Path(dest)
    dest.mkdir(parents=True, exist_ok=False)
    try:
        with tarfile.open(archive_path, "r:*") as tar:
            members = _validate_tar_members(tar)
            _extract_tar_members(tar, members, dest)
    except ValueError:
        raise
    except (OSError, tarfile.TarError) as exc:
        raise RuntimeError(f"cannot extract upstream archive {archive_path}: {exc}") from exc
    return dest


def _validate_split_for_packaging(
    split_dir: Path,
    source_dir: Path,
    voice: str,
    pin: dict[str, Any],
) -> dict[str, Any]:
    split_dir = split_dir.resolve()
    split_path = split_dir / "split.json"
    if not split_path.is_file():
        raise FileNotFoundError(f"split bundle missing split.json: {split_dir}")
    try:
        meta = read_json(split_path)
    except (OSError, json.JSONDecodeError) as exc:
        raise ValueError(f"invalid split.json in {split_dir}: {exc}") from exc
    if not isinstance(meta, dict):
        raise ValueError(f"split.json in {split_dir} must be an object")
    source = meta.get("source") or {}
    if source.get("voice") != voice:
        raise ValueError(
            f"split.json voice {source.get('voice')!r} does not match {voice!r}"
        )
    if source.get("upstream_archive_sha256") != pin["sha256"]:
        raise ValueError(
            f"split.json for {voice} pins upstream archive "
            f"{source.get('upstream_archive_sha256')!r}, lock pins {pin['sha256']}"
        )
    model_path = source_dir / f"{voice}.onnx"
    config_path = source_dir / f"{voice}.onnx.json"
    source_onnx = source.get("onnx") or {}
    if source_onnx.get("sha256") != sha256_file(model_path):
        raise ValueError(f"split.json source.onnx sha256 does not match {model_path}")
    if source_onnx.get("size") not in (None, model_path.stat().st_size):
        raise ValueError(f"split.json source.onnx size does not match {model_path}")
    source_config = source.get("config") or {}
    if "sha256" in source_config and source_config.get("sha256") != sha256_file(config_path):
        raise ValueError(f"split.json source.config sha256 does not match {config_path}")
    assets = meta.get("assets") or {}
    for name, key in (("encoder.onnx", "encoder"), ("decoder.onnx", "decoder")):
        record = assets.get(key) or {}
        path = split_dir / name
        if not path.is_file():
            raise FileNotFoundError(f"split bundle missing {name}: {split_dir}")
        if record.get("file") != name:
            raise ValueError(f"split.json assets.{key}.file must be {name}")
        if record.get("sha256") != sha256_file(path):
            raise ValueError(f"split.json checksum mismatch for {voice}/{name}")
        if record.get("size") != path.stat().st_size:
            raise ValueError(f"split.json size mismatch for {voice}/{name}")
    errors = _validate_streaming_qualification(meta, require_pass=True)
    if errors:
        raise ValueError(f"split bundle for {voice}: " + "; ".join(errors))
    return meta



def _evidence_diff(expected: Any, actual: Any, path: str) -> str | None:
    """Describe the first structural/value difference between two JSON values."""
    if isinstance(expected, dict):
        if not isinstance(actual, dict):
            return f"{path} must be an object"
        for key in expected:
            if key not in actual:
                return f"{path}.{key} is missing"
        for key in actual:
            if key not in expected:
                return f"{path}.{key} is unexpected"
        for key in expected:
            diff = _evidence_diff(expected[key], actual[key], f"{path}.{key}")
            if diff:
                return diff
        return None
    if isinstance(expected, list):
        if not isinstance(actual, list):
            return f"{path} must be an array"
        if len(expected) != len(actual):
            return f"{path} has {len(actual)} entries, expected {len(expected)}"
        for index, (left, right) in enumerate(zip(expected, actual)):
            diff = _evidence_diff(left, right, f"{path}[{index}]")
            if diff:
                return diff
        return None
    if expected != actual:
        return f"{path} is {actual!r}, expected {expected!r}"
    return None


def apply_qualification_evidence(
    meta: dict[str, Any],
    evidence: dict[str, Any],
    *,
    voice: str,
    pin: dict[str, Any],
) -> dict[str, Any]:
    """Attach recorded reference-host qualification evidence to a fresh split.

    Pure stdlib: verifies every binding against the freshly split model and
    recomputes the ADR-0020 checks from recorded timing summaries with
    ``evaluate_criteria``.  Returns updated ``split.json`` metadata; raises
    ``ValueError`` naming ``voice`` on any mismatch.
    """

    def bad(message: str) -> None:
        raise ValueError(f"{voice}: {message}")

    if not isinstance(meta, dict):
        bad("fresh split.json metadata must be an object")
    if not isinstance(evidence, dict):
        bad("qualification evidence document must be a JSON object")
    if not isinstance(pin, dict) or not isinstance(pin.get("sha256"), str):
        bad("lock pin for qualification evidence has no sha256")

    schema_version = evidence.get("schema_version")
    if not _is_int(schema_version) or schema_version != 1:
        bad(f"qualification evidence schema_version must be 1, got {schema_version!r}")
    status = evidence.get("status")
    if status != "pass":
        bad(f"qualification evidence status must be 'pass', got {status!r}")
    failed = evidence.get("failed")
    if not isinstance(failed, list) or failed:
        bad(f"qualification evidence failed must be an empty array, got {failed!r}")

    bundle = evidence.get("bundle")
    if not isinstance(bundle, dict):
        bad("qualification evidence bundle must be an object")
    source = evidence.get("source")
    if not isinstance(source, dict):
        bad("qualification evidence source must be an object")
    streaming = evidence.get("streaming")
    if not isinstance(streaming, dict):
        bad("qualification evidence streaming must be an object")
    roundtrip_ev = evidence.get("roundtrip")
    if not isinstance(roundtrip_ev, dict):
        bad("qualification evidence roundtrip must be an object")
    phrases = evidence.get("phrases")
    if not isinstance(phrases, list):
        bad("qualification evidence phrases must be an array")
    timing = evidence.get("timing")
    if not isinstance(timing, dict):
        bad("qualification evidence timing must be an object")
    metrics_ev = evidence.get("metrics")
    if not isinstance(metrics_ev, dict):
        bad("qualification evidence metrics must be an object")
    criteria_ev = evidence.get("criteria")
    if not isinstance(criteria_ev, dict):
        bad("qualification evidence criteria must be an object")
    checks_ev = evidence.get("checks")
    if not isinstance(checks_ev, dict):
        bad("qualification evidence checks must be an object")
    environment = evidence.get("environment")
    if not isinstance(environment, dict):
        bad("qualification evidence environment must be an object")

    fresh_source = meta.get("source")
    fresh_assets = meta.get("assets")
    fresh_model = meta.get("model")
    fresh_streaming = meta.get("streaming")
    if not isinstance(fresh_source, dict):
        bad("fresh split.json source must be an object")
    if not isinstance(fresh_assets, dict):
        bad("fresh split.json assets must be an object")
    if not isinstance(fresh_model, dict):
        bad("fresh split.json model must be an object")
    if not isinstance(fresh_streaming, dict):
        bad("fresh split.json streaming must be an object")

    if bundle.get("voice") != voice:
        bad(
            f"qualification evidence bundle.voice {bundle.get('voice')!r} "
            f"does not match {voice!r}"
        )
    fresh_quality = fresh_source.get("quality")
    if not isinstance(fresh_quality, str) or not fresh_quality:
        bad("fresh split.json source.quality must be a non-empty string")
    if bundle.get("quality") != fresh_quality:
        bad(
            f"qualification evidence bundle.quality {bundle.get('quality')!r} "
            f"does not match fresh split quality {fresh_quality!r}"
        )
    pin_sha = pin["sha256"]
    if source.get("upstream_archive_sha256") != pin_sha:
        bad(
            "qualification evidence source.upstream_archive_sha256 "
            f"{source.get('upstream_archive_sha256')!r} does not match lock pin {pin_sha!r}"
        )
    diff = _evidence_diff(fresh_source, source, "source")
    if diff:
        bad(f"qualification evidence source binding mismatch: {diff}")

    encoder = fresh_assets.get("encoder")
    decoder = fresh_assets.get("decoder")
    if not isinstance(encoder, dict) or not isinstance(encoder.get("sha256"), str):
        bad("fresh split.json assets.encoder.sha256 is missing")
    if not isinstance(decoder, dict) or not isinstance(decoder.get("sha256"), str):
        bad("fresh split.json assets.decoder.sha256 is missing")
    if bundle.get("encoder_sha256") != encoder["sha256"]:
        bad(
            "qualification evidence bundle.encoder_sha256 "
            f"{bundle.get('encoder_sha256')!r} does not match fresh split "
            f"encoder.onnx sha256 {encoder['sha256']!r}"
        )
    if bundle.get("decoder_sha256") != decoder["sha256"]:
        bad(
            "qualification evidence bundle.decoder_sha256 "
            f"{bundle.get('decoder_sha256')!r} does not match fresh split "
            f"decoder.onnx sha256 {decoder['sha256']!r}"
        )

    hop = fresh_model.get("hop_length")
    if not _is_int(hop) or hop <= 0:
        bad(f"fresh split.json model.hop_length must be a positive integer, got {hop!r}")

    fresh_context = fresh_streaming.get("context_frames")
    if not _is_int(fresh_context) or fresh_context != DEFAULT_CONTEXT_FRAMES:
        bad(
            "fresh split.json streaming.context_frames must be "
            f"{DEFAULT_CONTEXT_FRAMES}, got {fresh_context!r}"
        )
    ev_context = streaming.get("context_frames")
    if not _is_int(ev_context) or ev_context != fresh_context:
        bad(
            f"qualification evidence streaming.context_frames {ev_context!r} "
            f"does not match fresh split {fresh_context!r} "
            f"(expected {DEFAULT_CONTEXT_FRAMES})"
        )
    fresh_tolerance = fresh_streaming.get("context_probe_tolerance")
    if not _is_finite_number(fresh_tolerance) or fresh_tolerance <= 0:
        bad(
            "fresh split.json streaming.context_probe_tolerance must be a "
            f"positive finite number, got {fresh_tolerance!r}"
        )
    ev_tolerance = streaming.get("context_probe_tolerance")
    if not _is_finite_number(ev_tolerance) or ev_tolerance != fresh_tolerance:
        bad(
            f"qualification evidence streaming.context_probe_tolerance {ev_tolerance!r} "
            f"does not match fresh split {fresh_tolerance!r}"
        )
    fresh_scheduler = fresh_streaming.get("scheduler")
    if not isinstance(fresh_scheduler, dict) or not fresh_scheduler:
        bad("fresh split.json streaming.scheduler must be a non-empty object")
    ev_scheduler = streaming.get("scheduler")
    if not isinstance(ev_scheduler, dict):
        bad("qualification evidence streaming.scheduler must be an object")
    # qualify_bundle records the scheduler via LibpiperSchedule.record(), which
    # includes the fixed context_frames budget; split.json stores SCHEDULER
    # without it.  Bind the budget separately and compare the rest exactly.
    scheduler_for_compare = dict(ev_scheduler)
    if "context_frames" not in fresh_scheduler:
        if "context_frames" not in scheduler_for_compare:
            bad(
                "qualification evidence streaming.scheduler.context_frames is missing"
            )
        if scheduler_for_compare["context_frames"] != fresh_context:
            bad(
                "qualification evidence streaming.scheduler.context_frames "
                f"{scheduler_for_compare['context_frames']!r} does not match "
                f"fresh context_frames {fresh_context!r}"
            )
        del scheduler_for_compare["context_frames"]
    diff = _evidence_diff(
        fresh_scheduler, scheduler_for_compare, "streaming.scheduler"
    )
    if diff:
        bad(f"qualification evidence scheduler binding mismatch: {diff}")

    probe = streaming.get("context_probe")
    if not isinstance(probe, list) or not probe:
        bad("qualification evidence streaming.context_probe must be a non-empty array")
    for index, item in enumerate(probe):
        if not isinstance(item, dict) or not item:
            bad(f"qualification evidence streaming.context_probe[{index}] must be a non-empty object")
        for key in ("context_frames", "max_abs_diff", "rms_diff", "drift_samples"):
            if key not in item:
                bad(f"qualification evidence streaming.context_probe[{index}] missing {key}")
        if not _is_int(item["context_frames"]):
            bad(f"qualification evidence streaming.context_probe[{index}].context_frames must be an integer")
        if not _is_finite_number(item["max_abs_diff"]) or item["max_abs_diff"] < 0:
            bad(f"qualification evidence streaming.context_probe[{index}].max_abs_diff must be a non-negative finite number")
        if not _is_finite_number(item["rms_diff"]) or item["rms_diff"] < 0:
            bad(f"qualification evidence streaming.context_probe[{index}].rms_diff must be a non-negative finite number")
        if not _is_int(item["drift_samples"]):
            bad(f"qualification evidence streaming.context_probe[{index}].drift_samples must be an integer")

    required = streaming.get("context_frames_required")
    if not _is_int(required) or required < 0:
        bad(
            "qualification evidence streaming.context_frames_required must be a "
            f"non-negative integer, got {required!r}"
        )
    if required > ev_context or required > MAX_CONTEXT_FRAMES:
        bad(
            f"qualification evidence streaming.context_frames_required {required} "
            f"exceeds context budget {ev_context}"
        )
    first_qualifying = None
    for item in probe:
        if item["max_abs_diff"] <= ev_tolerance and item["drift_samples"] == 0:
            first_qualifying = item["context_frames"]
            break
    if first_qualifying != required:
        bad(
            f"qualification evidence streaming.context_frames_required {required} "
            "is not backed by the first context_probe entry with "
            f"max_abs_diff <= {ev_tolerance!r} and drift_samples == 0 "
            f"(first qualifying context: {first_qualifying!r})"
        )
    probe_at_budget = None
    for item in probe:
        if item["context_frames"] == ev_context:
            probe_at_budget = item["max_abs_diff"]
            break
    if probe_at_budget is None:
        bad(
            "qualification evidence streaming.context_probe has no entry for "
            f"context_frames {ev_context}"
        )

    language_code = fresh_source.get("language_code")
    if not isinstance(language_code, str) or not language_code:
        bad("fresh split.json source.language_code must be a non-empty string")
    language = language_code[:2].lower()
    expected_phrases = PHRASES.get(language)
    if expected_phrases is None:
        bad(f"no fixed qualification phrases for language {language!r}")
    if len(phrases) != 3:
        bad(f"qualification evidence phrases must have 3 entries, got {len(phrases)}")
    labels = []
    for index, phrase in enumerate(phrases):
        if not isinstance(phrase, dict):
            bad(f"qualification evidence phrases[{index}] must be an object")
        labels.append(phrase.get("label"))
    if labels != ["short", "medium", "long"]:
        bad(
            "qualification evidence phrases labels must be "
            f"['short', 'medium', 'long'], got {labels!r}"
        )
    for phrase in phrases:
        label = phrase["label"]
        if phrase.get("language") != language:
            bad(
                f"qualification evidence phrases[{label}].language "
                f"{phrase.get('language')!r} does not match source language {language!r}"
            )
        if phrase.get("text") != expected_phrases[label]:
            bad(
                f"qualification evidence phrases[{label}].text does not match "
                f"the fixed {label} qualification phrase"
            )
        phoneme_count = phrase.get("phoneme_count")
        if not _is_int(phoneme_count) or phoneme_count < 0:
            bad(f"qualification evidence phrases[{label}].phoneme_count must be a non-negative integer")
        phoneme_hash = phrase.get("phoneme_ids_sha256")
        if not isinstance(phoneme_hash, str) or not HEX64_RE.match(phoneme_hash):
            bad(f"qualification evidence phrases[{label}].phoneme_ids_sha256 must be 64 lowercase hex chars")
        for key in ("frames", "samples", "window_count"):
            value = phrase.get(key)
            if not _is_int(value) or value < 0:
                bad(f"qualification evidence phrases[{label}].{key} must be a non-negative integer")
        graph = phrase.get("windowed_vs_full_graph")
        if not isinstance(graph, dict):
            bad(f"qualification evidence phrases[{label}].windowed_vs_full_graph must be an object")
        graph_max = graph.get("max_abs_diff")
        graph_rms = graph.get("rms_diff")
        if not _is_finite_number(graph_max) or graph_max < 0:
            bad(f"qualification evidence phrases[{label}].windowed_vs_full_graph.max_abs_diff must be a non-negative finite number")
        if not _is_finite_number(graph_rms) or graph_rms < 0:
            bad(f"qualification evidence phrases[{label}].windowed_vs_full_graph.rms_diff must be a non-negative finite number")
        if not _is_int(graph.get("drift_samples")):
            bad(f"qualification evidence phrases[{label}].windowed_vs_full_graph.drift_samples must be an integer")
        seam = phrase.get("seam")
        if (
            not isinstance(seam, dict)
            or "seam_d2_max_ratio" not in seam
            or "seam_step_max_ratio" not in seam
        ):
            bad(
                f"qualification evidence phrases[{label}].seam must be an object "
                "with seam_d2_max_ratio and seam_step_max_ratio"
            )
        seam_d2_value = seam["seam_d2_max_ratio"]
        seam_step_value = seam["seam_step_max_ratio"]
        if seam_d2_value is not None and not _is_finite_number(seam_d2_value):
            bad(f"qualification evidence phrases[{label}].seam.seam_d2_max_ratio must be a finite number or null")
        if seam_step_value is not None and not _is_finite_number(seam_step_value):
            bad(f"qualification evidence phrases[{label}].seam.seam_step_max_ratio must be a finite number or null")
        if seam_d2_value is not None and seam_step_value is None:
            bad(
                f"qualification evidence phrases[{label}].seam.seam_step_max_ratio "
                "must be a finite number when seam_d2_max_ratio is set"
            )

    worst_diff = 0.0
    worst_drift = 0
    seam_d2 = None
    seam_step = None
    for phrase in phrases:
        graph = phrase["windowed_vs_full_graph"]
        worst_diff = max(worst_diff, graph["max_abs_diff"])
        worst_drift = max(worst_drift, abs(graph["drift_samples"]))
        seam = phrase["seam"]
        if seam["seam_d2_max_ratio"] is not None:
            seam_d2 = max(seam_d2 or 0.0, seam["seam_d2_max_ratio"])
            seam_step = max(seam_step or 0.0, seam["seam_step_max_ratio"])
    roundtrip = {
        "max_abs_diff": worst_diff,
        "max_abs_drift_samples": worst_drift,
        "seam_d2_max_ratio": seam_d2,
        "seam_step_max_ratio": seam_step,
        "duration_tolerance_samples": hop,
    }
    diff = _evidence_diff(roundtrip, roundtrip_ev, "roundtrip")
    if diff:
        bad(f"qualification evidence roundtrip summary mismatch: {diff}")

    def stat(label: str, section: str, field: str, name: str) -> Any:
        entry = timing.get(label)
        if not isinstance(entry, dict):
            bad(f"qualification evidence timing.{label} must be an object")
        summary = entry.get(section)
        if not isinstance(summary, dict):
            bad(f"qualification evidence timing.{label}.{section} must be an object")
        field_map = summary.get(field)
        if not isinstance(field_map, dict):
            bad(f"qualification evidence timing.{label}.{section}.{field} must be an object")
        value = field_map.get(name)
        if not _is_finite_number(value):
            bad(f"qualification evidence timing.{label}.{section}.{field}.{name} must be a finite number")
        return value

    long_base_p95 = stat("long", "baseline", "first_pcm_ms", "p95")
    long_split_p95 = stat("long", "split", "first_pcm_ms", "p95")
    medium_base_p95 = stat("medium", "baseline", "first_pcm_ms", "p95")
    medium_split_p95 = stat("medium", "split", "first_pcm_ms", "p95")
    short_base_p95 = stat("short", "baseline", "first_pcm_ms", "p95")
    short_split_p95 = stat("short", "split", "first_pcm_ms", "p95")
    long_base_rtf_p50 = stat("long", "baseline", "rtf", "p50")
    long_split_rtf_p50 = stat("long", "split", "rtf", "p50")
    long_base_rtf_p95 = stat("long", "baseline", "rtf", "p95")
    long_split_rtf_p95 = stat("long", "split", "rtf", "p95")
    short_base_rtf_p50 = stat("short", "baseline", "rtf", "p50")
    short_split_rtf_p50 = stat("short", "split", "rtf", "p50")
    long_reduction = 1.0 - long_split_p95 / long_base_p95 if long_base_p95 else 0.0
    medium_reduction = 1.0 - medium_split_p95 / medium_base_p95 if medium_base_p95 else 0.0
    short_regression = short_split_p95 - short_base_p95
    long_rtf_ratio = (
        long_split_rtf_p50 / long_base_rtf_p50
        if long_base_rtf_p50
        else float("nan")
    )
    long_rtf_ratio_p95 = (
        long_split_rtf_p95 / long_base_rtf_p95
        if long_base_rtf_p95
        else float("nan")
    )
    short_rtf_ratio = (
        short_split_rtf_p50 / short_base_rtf_p50
        if short_base_rtf_p50
        else float("nan")
    )
    metrics = {
        "receptive_field": {
            "required_context_frames": required,
            "context_budget_frames": ev_context,
            "max_abs_diff_at_context": probe_at_budget,
        },
        "roundtrip": {
            "max_abs_diff": worst_diff,
            "max_abs_drift_samples": worst_drift,
            "seam_d2_max_ratio": seam_d2,
            "seam_step_max_ratio": seam_step,
        },
        "medium": {
            "first_pcm_p95_reduction_ratio": medium_reduction,
        },
        "long": {
            "first_pcm_p95_reduction_ratio": long_reduction,
            "total_rtf_ratio_p50": long_rtf_ratio,
            "total_rtf_ratio_p95": long_rtf_ratio_p95,
        },
        "short": {
            "first_pcm_p95_regression_ms": short_regression,
            "total_rtf_ratio_p50_diagnostic": short_rtf_ratio,
        },
    }
    diff = _evidence_diff(metrics, metrics_ev, "metrics")
    if diff:
        bad(
            "qualification evidence recorded metrics do not match recorded "
            f"timing/phrases/streaming: {diff}"
        )

    expected_criteria = {
        **CRITERIA,
        "duration_tolerance_samples": hop,
        "context_budget_frames": ev_context,
    }
    diff = _evidence_diff(expected_criteria, criteria_ev, "criteria")
    if diff:
        bad(
            "qualification evidence criteria do not match current qualification "
            f"defaults: {diff}"
        )
    try:
        evaluation = evaluate_criteria(
            metrics,
            duration_tolerance_samples=hop,
            criteria=CRITERIA,
        )
    except (KeyError, TypeError, ValueError) as exc:
        bad(f"qualification evidence criteria evaluation failed: {exc}")
    if evaluation["status"] != "pass":
        bad(
            f"qualification evidence recomputed status is {evaluation['status']!r} "
            f"(failed={evaluation['failed']!r})"
        )
    if evaluation["failed"]:
        bad(
            f"qualification evidence recomputed failed checks: {evaluation['failed']!r}"
        )
    diff = _evidence_diff(evaluation["criteria"], criteria_ev, "criteria")
    if diff:
        bad(f"qualification evidence criteria mismatch after evaluation: {diff}")
    diff = _evidence_diff(evaluation["checks"], checks_ev, "checks")
    if diff:
        bad(
            "qualification evidence recorded checks contradict evaluate_criteria: "
            f"{diff}"
        )
    for name, check in checks_ev.items():
        if not isinstance(check, dict) or check.get("pass") is not True:
            bad(f"qualification evidence checks.{name}.pass must be true")

    updated = dict(meta)
    updated_streaming = dict(fresh_streaming)
    updated_streaming["context_frames_required"] = required
    updated_streaming["context_probe"] = probe
    updated["streaming"] = updated_streaming
    trimmed_phrases = []
    for phrase in phrases:
        trimmed_phrases.append(
            {
                "label": phrase["label"],
                "language": phrase["language"],
                "text": phrase["text"],
                "phoneme_count": phrase["phoneme_count"],
                "phoneme_ids_sha256": phrase["phoneme_ids_sha256"],
                "frames": phrase["frames"],
                "samples": phrase["samples"],
                "window_count": phrase["window_count"],
                "windowed_vs_full_graph": phrase["windowed_vs_full_graph"],
                "seam": phrase["seam"],
            }
        )
    trimmed_timing = {
        label: {
            "baseline": timing[label]["baseline"],
            "split": timing[label]["split"],
        }
        for label in ("short", "medium", "long")
    }
    updated["qualification"] = {
        "status": evidence["status"],
        "failed": evidence["failed"],
        "criteria": evidence["criteria"],
        "checks": evidence["checks"],
        "roundtrip": roundtrip,
        "phrases": trimmed_phrases,
        "timing": trimmed_timing,
        "environment": environment,
    }
    errors = _validate_streaming_qualification(updated, require_pass=True)
    if errors:
        bad("qualification evidence attached to split.json is invalid: " + "; ".join(errors))
    return updated


def _validate_qualification_evidence_dir(evidence_dir: Path) -> None:
    """Fail closed on missing, extra or malformed recorded evidence files."""
    evidence_dir = Path(evidence_dir)
    if not evidence_dir.is_dir():
        raise FileNotFoundError(f"qualification evidence directory not found: {evidence_dir}")
    allowed = {f"{voice}.qualification.json" for voice in PIPER_STREAMING_VOICES}
    allowed.add("index.json")
    entries = sorted(evidence_dir.iterdir(), key=lambda item: item.name)
    unexpected = [item.name for item in entries if item.name not in allowed]
    if unexpected:
        raise ValueError(
            f"qualification evidence directory {evidence_dir} contains unexpected "
            "entries: " + ", ".join(unexpected)
        )
    for voice in PIPER_STREAMING_VOICES:
        path = evidence_dir / f"{voice}.qualification.json"
        if not path.is_file():
            raise ValueError(f"{voice}: qualification evidence file not found: {path}")
        try:
            evidence = read_json(path)
        except (OSError, json.JSONDecodeError, UnicodeDecodeError) as exc:
            raise ValueError(
                f"{voice}: invalid qualification evidence {path}: {exc}"
            ) from exc
        if not isinstance(evidence, dict):
            raise ValueError(
                f"{voice}: qualification evidence {path} must be a JSON object"
            )


def _load_qualification_evidence(
    evidence_dir: Path, voice: str
) -> tuple[Path, dict[str, Any]]:
    path = Path(evidence_dir) / f"{voice}.qualification.json"
    if not path.is_file():
        raise ValueError(f"{voice}: qualification evidence file not found: {path}")
    try:
        evidence = read_json(path)
    except (OSError, json.JSONDecodeError, UnicodeDecodeError) as exc:
        raise ValueError(
            f"{voice}: invalid qualification evidence {path}: {exc}"
        ) from exc
    if not isinstance(evidence, dict):
        raise ValueError(f"{voice}: qualification evidence {path} must be a JSON object")
    return path, evidence


def _split_and_apply_evidence_for_set(
    *,
    source_dir: Path,
    voice: str,
    pin: dict[str, Any],
    work_root: Path,
    evidence_dir: Path,
) -> Path:
    """Split fresh and attach recorded qualification evidence without timing."""
    split_dir = work_root / voice
    split_dir.mkdir(parents=True, exist_ok=True)
    model_path = source_dir / f"{voice}.onnx"
    config_path = source_dir / f"{voice}.onnx.json"
    split_model(
        model_path,
        config_path,
        split_dir,
        context_frames=DEFAULT_CONTEXT_FRAMES,
        source_archive_sha256=pin["sha256"],
    )
    try:
        meta = read_json(split_dir / "split.json")
    except (OSError, json.JSONDecodeError, UnicodeDecodeError) as exc:
        raise ValueError(f"{voice}: cannot read fresh split.json: {exc}") from exc
    evidence_path, evidence = _load_qualification_evidence(Path(evidence_dir), voice)
    updated = apply_qualification_evidence(meta, evidence, voice=voice, pin=pin)
    write_json(split_dir / "split.json", updated)
    report_path = work_root / f"{voice}.qualification.json"
    try:
        same = report_path.resolve() == evidence_path.resolve()
    except OSError:
        same = False
    if not same:
        shutil.copyfile(evidence_path, report_path)
    return split_dir

def _split_and_qualify_for_set(
    *,
    source_dir: Path,
    voice: str,
    pin: dict[str, Any],
    work_root: Path,
    threads: int,
    warmup: int,
    reps_long: int,
    reps_medium: int,
    reps_short: int,
) -> Path:
    split_dir = work_root / voice
    split_dir.mkdir(parents=True, exist_ok=True)
    model_path = source_dir / f"{voice}.onnx"
    config_path = source_dir / f"{voice}.onnx.json"
    split_model(
        model_path,
        config_path,
        split_dir,
        context_frames=DEFAULT_CONTEXT_FRAMES,
        source_archive_sha256=pin["sha256"],
    )
    result = qualify_bundle(
        split_dir,
        model_path,
        config_path=config_path,
        threads=threads,
        warmup=warmup,
        reps_long=reps_long,
        reps_medium=reps_medium,
        reps_short=reps_short,
    )
    # Keep the qualification report beside the split bundle, never inside it:
    # an extra root file would make the bundle fail verify_bundle.
    write_json(work_root / f"{voice}.qualification.json", result)
    if result.get("status") != "pass":
        raise RuntimeError(
            f"{voice}: qualification {result.get('status')} "
            f"(failed={result.get('failed')})"
        )
    return split_dir


def _install_staged_file(source: Path, dest: Path) -> None:
    tmp = dest.with_name(dest.name + ".tmp")
    shutil.copyfile(source, tmp)
    tmp.replace(dest)


def package_set(
    *,
    lock_path: Path,
    out_dir: Path,
    version: str = "1.0.0",
    sources_dir: Path | None = None,
    archives_dir: Path | None = None,
    splits_dir: Path | None = None,
    qualification_evidence_dir: Path | None = None,
    manifest_out: Path | None = None,
    manifest_name: str = PIPER_STREAMING_MANIFEST_NAME,
    work_dir: Path | None = None,
    threads: int = DEFAULT_THREADS,
    warmup: int = DEFAULT_WARMUP,
    reps_long: int = DEFAULT_REPS_LONG,
    reps_medium: int = DEFAULT_REPS_MEDIUM,
    reps_short: int = DEFAULT_REPS_SHORT,
) -> dict[str, Any]:
    """Deterministically package the five streaming model archives + manifest.

    Exactly one of ``sources_dir`` (extracted ``vits-piper-*`` trees) or
    ``archives_dir`` (downloaded pinned ``vits-piper-<voice>.tar.bz2``) is
    required.  With ``splits_dir`` the already split/qualified bundles are
    validated and packaged using only the standard library.  With
    ``qualification_evidence_dir`` the sources are split fresh (needs onnx)
    and the recorded reference-host ``<voice>.qualification.json`` reports
    are bound to the fresh split and re-evaluated with the standard library,
    without measuring timing; ``splits_dir`` and ``qualification_evidence_dir``
    are mutually exclusive.  Without either, the split and live qualify steps
    run and additionally need onnxruntime, numpy and piper_tts.  Only
    qualified bundles are packaged.  Qualification reports are written beside
    the split working directories, not into the archives.
    """
    if not ARCHIVE_VERSION_RE.match(version):
        raise ValueError(f"invalid asset version: {version!r}")
    if (sources_dir is None) == (archives_dir is None):
        raise ValueError("pass exactly one of sources_dir or archives_dir")
    pins = load_piper_model_pins(Path(lock_path))
    out_dir = Path(out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    manifest_path = (
        Path(manifest_out).expanduser().resolve()
        if manifest_out is not None
        else out_dir / manifest_name
    )
    if splits_dir is not None and qualification_evidence_dir is not None:
        raise ValueError(
            "splits_dir and qualification_evidence_dir are mutually exclusive"
        )
    if splits_dir is not None:
        splits_dir = Path(splits_dir).resolve()
        if not splits_dir.is_dir():
            raise FileNotFoundError(f"splits directory not found: {splits_dir}")
    if qualification_evidence_dir is not None:
        qualification_evidence_dir = Path(qualification_evidence_dir).resolve()
        _validate_qualification_evidence_dir(qualification_evidence_dir)

    records: list[dict[str, Any]] = []
    with tempfile.TemporaryDirectory(prefix="piper-streaming-set-") as tmp:
        tmp_path = Path(tmp)
        stage_dir = tmp_path / "stage"
        stage_dir.mkdir()
        extraction_root = tmp_path / "extracted"
        split_work_root = Path(work_dir).resolve() if work_dir is not None else tmp_path / "splits"
        for voice in PIPER_STREAMING_VOICES:
            pin = pins[voice]
            if sources_dir is not None:
                source_dir = locate_source_dir(Path(sources_dir), voice)
            else:
                archive_path = Path(archives_dir) / f"vits-piper-{voice}.tar.bz2"
                extracted = _safe_extract_upstream_archive(
                    archive_path, extraction_root / voice, pin
                )
                source_dir = locate_source_dir(extracted, voice)
            if splits_dir is not None:
                split_dir = splits_dir / voice
                if not split_dir.is_dir():
                    raise FileNotFoundError(f"split bundle not found: {split_dir}")
                _validate_split_for_packaging(split_dir, source_dir, voice, pin)
            elif qualification_evidence_dir is not None:
                split_dir = _split_and_apply_evidence_for_set(
                    source_dir=source_dir,
                    voice=voice,
                    pin=pin,
                    work_root=split_work_root,
                    evidence_dir=qualification_evidence_dir,
                )
                _validate_split_for_packaging(split_dir, source_dir, voice, pin)
            else:
                split_dir = _split_and_qualify_for_set(
                    source_dir=source_dir,
                    voice=voice,
                    pin=pin,
                    work_root=split_work_root,
                    threads=threads,
                    warmup=warmup,
                    reps_long=reps_long,
                    reps_medium=reps_medium,
                    reps_short=reps_short,
                )
                _validate_split_for_packaging(split_dir, source_dir, voice, pin)
            staged = package_bundle(
                voice_id=voice,
                source_dir=source_dir,
                split_dir=split_dir,
                out_dir=stage_dir,
                version=version,
            )
            errors = verify_archive(Path(staged["archive"]), require_pass=True)
            if errors:
                raise RuntimeError(
                    f"{voice}: packaged archive failed verification: " + "; ".join(errors)
                )
            records.append(
                {
                    "id": asset_slug(voice),
                    "voice": voice,
                    "asset_version": version,
                    "archive_name": staged["archive_name"],
                    "archive": Path(staged["archive"]),
                    "sha256": staged["sha256"],
                    "size": staged["size"],
                }
            )
        for record in records:
            _install_staged_file(
                record["archive"], out_dir / record["archive_name"]
            )
            _install_staged_file(
                record["archive"].with_name(record["archive_name"] + ".sha256"),
                out_dir / (record["archive_name"] + ".sha256"),
            )
    manifest = {
        "schema_version": 1,
        "engine": PIPER_STREAMING_ENGINE,
        "recipe": PIPER_STREAMING_RECIPE,
        "assets": [
            {
                "id": record["id"],
                "asset_version": record["asset_version"],
                "archive": record["archive_name"],
                "sha256": record["sha256"],
                "size": record["size"],
            }
            for record in sorted(records, key=lambda item: item["id"])
        ],
    }
    write_json(manifest_path, manifest)
    return {
        "manifest": str(manifest_path),
        "engine": PIPER_STREAMING_ENGINE,
        "recipe": PIPER_STREAMING_RECIPE,
        "version": version,
        "assets": [
            {
                "id": record["id"],
                "voice": record["voice"],
                "asset_version": record["asset_version"],
                "archive_name": record["archive_name"],
                "archive": str(out_dir / record["archive_name"]),
                "sha256": record["sha256"],
                "size": record["size"],
            }
            for record in records
        ],
    }


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------


def _cmd_split(args: argparse.Namespace) -> int:
    meta = split_model(
        Path(args.model),
        Path(args.config) if args.config else Path(args.model + ".json"),
        Path(args.out),
        context_frames=args.context_frames,
        source_archive_sha256=args.source_archive_sha256,
    )
    print(
        json.dumps(
            {
                "out": str(Path(args.out).resolve()),
                "voice": meta["source"]["voice"],
                "encoder_sha256": meta["assets"]["encoder"]["sha256"],
                "decoder_sha256": meta["assets"]["decoder"]["sha256"],
                "hop_length": meta["model"]["hop_length"],
                "sample_rate": meta["model"]["sample_rate"],
                "latent_channels": meta["model"]["latent_channels"],
                "frame_rate_hz": meta["model"]["frame_rate_hz"],
            },
            indent=2,
        )
    )
    return 0


def _cmd_qualify(args: argparse.Namespace) -> int:
    bundle = Path(args.bundle)
    result = qualify_bundle(
        bundle,
        Path(args.model),
        config_path=Path(args.config) if args.config else None,
        threads=args.threads,
        warmup=args.warmup,
        reps_long=args.reps_long,
        reps_medium=args.reps_medium,
        reps_short=args.reps_short,
    )
    out = (
        Path(args.out)
        if args.out
        else bundle.resolve().parent / (bundle.resolve().name + ".qualification.json")
    )
    write_json(out, result)
    print(
        f"{result['bundle']['voice']}: {result['status'].upper()} "
        f"failed={result['failed']} -> {out}"
    )
    return 0 if result["status"] == "pass" else 2


def _cmd_build(args: argparse.Namespace) -> int:
    bundle = Path(args.out)
    meta = split_model(
        Path(args.model),
        Path(args.config) if args.config else Path(args.model + ".json"),
        bundle,
        context_frames=args.context_frames,
        source_archive_sha256=args.source_archive_sha256,
    )
    result = qualify_bundle(
        bundle,
        Path(args.model),
        config_path=Path(args.config) if args.config else None,
        threads=args.threads,
        warmup=args.warmup,
        reps_long=args.reps_long,
        reps_medium=args.reps_medium,
        reps_short=args.reps_short,
    )
    qual_out = (
        Path(args.qualification_out)
        if args.qualification_out
        else bundle.resolve().parent / (bundle.resolve().name + ".qualification.json")
    )
    write_json(qual_out, result)
    print(
        f"{meta['source']['voice']}: split + qualify {result['status'].upper()} "
        f"failed={result['failed']} -> {bundle}"
    )
    return 0 if result["status"] == "pass" else 2


def _cmd_verify(args: argparse.Namespace) -> int:
    errors = verify_bundle(Path(args.bundle), require_pass=args.require_pass)
    if errors:
        for error in errors:
            print(f"ERROR: {error}", file=sys.stderr)
        return 1
    print(f"OK: {Path(args.bundle).resolve()}")
    return 0


def verify_archive(archive_path: Path, *, require_pass: bool = True) -> list[str]:
    """Extract a packaged archive safely into a temp dir and verify the bundle."""
    root = bundle_root_name_for_archive(archive_path.name)
    if archive_path.is_symlink() or not archive_path.is_file():
        return [f"archive missing or not a regular file: {archive_path}"]
    with tempfile.TemporaryDirectory(prefix="piper-streaming-verify-") as tmp:
        try:
            with tarfile.open(archive_path, "r:gz") as tar:
                members = _validate_tar_members(tar, root=root)
                _extract_tar_members(tar, members, Path(tmp))
        except (OSError, tarfile.TarError, ValueError) as exc:
            return [f"cannot extract archive: {exc}"]
        return verify_bundle(Path(tmp) / root, require_pass=require_pass)


def bundle_root_name_for_archive(archive_name: str) -> str:
    """piper-streaming-<voice>-<version>.tar.gz -> piper-streaming-<voice>."""
    suffix = ".tar.gz"
    if not archive_name.endswith(suffix):
        raise ValueError(f"not a .tar.gz archive: {archive_name!r}")
    stem = archive_name[: -len(suffix)]
    parts = stem.rsplit("-", 1)
    if len(parts) != 2 or not ARCHIVE_VERSION_RE.match(parts[1]):
        raise ValueError(f"archive name lacks a version suffix: {archive_name!r}")
    return parts[0]


def _cmd_package(args: argparse.Namespace) -> int:
    bundle = Path(args.bundle)
    split_path = bundle / "split.json"
    if not split_path.is_file():
        print(f"ERROR: missing {split_path}", file=sys.stderr)
        return 1
    meta = read_json(split_path)
    voice_id = meta["source"]["voice"]
    if Path(args.source_dir).resolve() == bundle.resolve():
        print("ERROR: --source-dir must be the extracted source model directory", file=sys.stderr)
        return 1
    record = package_bundle(
        voice_id=voice_id,
        source_dir=Path(args.source_dir),
        split_dir=bundle,
        out_dir=Path(args.out),
        version=args.version,
    )
    errors = verify_archive(Path(record["archive"]), require_pass=True)
    if errors:
        for path in (Path(record["archive"]), Path(record["sha256_file"])):
            try:
                path.unlink()
            except OSError:
                pass
        for error in errors:
            print(f"ERROR: {error}", file=sys.stderr)
        return 1
    print(json.dumps(record, indent=2))
    return 0


def _cmd_package_set(args: argparse.Namespace) -> int:
    summary = package_set(
        lock_path=Path(args.lock),
        out_dir=Path(args.out),
        version=args.version,
        sources_dir=Path(args.sources_dir) if args.sources_dir else None,
        archives_dir=Path(args.archives_dir) if args.archives_dir else None,
        splits_dir=Path(args.splits_dir) if args.splits_dir else None,
        qualification_evidence_dir=(
            Path(args.qualification_evidence)
            if args.qualification_evidence
            else None
        ),
        manifest_out=Path(args.manifest_out) if args.manifest_out else None,
        work_dir=Path(args.work_dir) if args.work_dir else None,
        threads=args.threads,
        warmup=args.warmup,
        reps_long=args.reps_long,
        reps_medium=args.reps_medium,
        reps_short=args.reps_short,
    )
    print(json.dumps(summary, indent=2))
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    sub = parser.add_subparsers(dest="command", required=True)

    split = sub.add_parser("split", help="split model into encoder/decoder + split.json")
    split.add_argument("--model", required=True)
    split.add_argument("--config", default=None)
    split.add_argument("--out", required=True)
    split.add_argument("--context-frames", type=int, default=DEFAULT_CONTEXT_FRAMES)
    split.add_argument("--source-archive-sha256", default=None)
    split.set_defaults(func=_cmd_split)

    qualify = sub.add_parser("qualify", help="qualify an existing split bundle")
    qualify.add_argument("--bundle", required=True)
    qualify.add_argument("--model", required=True)
    qualify.add_argument("--config", default=None)
    qualify.add_argument(
        "--out",
        default=None,
        help="qualification report path (default: beside the bundle, not inside it)",
    )
    qualify.add_argument("--threads", type=int, default=DEFAULT_THREADS)
    qualify.add_argument("--warmup", type=int, default=DEFAULT_WARMUP)
    qualify.add_argument("--reps-long", type=int, default=DEFAULT_REPS_LONG)
    qualify.add_argument("--reps-medium", type=int, default=DEFAULT_REPS_MEDIUM)
    qualify.add_argument("--reps-short", type=int, default=DEFAULT_REPS_SHORT)
    qualify.set_defaults(func=_cmd_qualify)

    build = sub.add_parser("build", help="split then qualify in one step")
    build.add_argument("--model", required=True)
    build.add_argument("--config", default=None)
    build.add_argument("--out", required=True)
    build.add_argument(
        "--qualification-out",
        default=None,
        help="qualification report path (default: beside the bundle, not inside it)",
    )
    build.add_argument("--context-frames", type=int, default=DEFAULT_CONTEXT_FRAMES)
    build.add_argument("--source-archive-sha256", default=None)
    build.add_argument("--threads", type=int, default=DEFAULT_THREADS)
    build.add_argument("--warmup", type=int, default=DEFAULT_WARMUP)
    build.add_argument("--reps-long", type=int, default=DEFAULT_REPS_LONG)
    build.add_argument("--reps-medium", type=int, default=DEFAULT_REPS_MEDIUM)
    build.add_argument("--reps-short", type=int, default=DEFAULT_REPS_SHORT)
    build.set_defaults(func=_cmd_build)

    verify = sub.add_parser("verify", help="validate bundle layout, checksums and split.json")
    verify.add_argument("--bundle", required=True)
    verify.add_argument("--require-pass", action="store_true")
    verify.set_defaults(func=_cmd_verify)

    package = sub.add_parser("package", help="create deterministic catalog .tar.gz")
    package.add_argument("--bundle", required=True)
    package.add_argument("--source-dir", required=True)
    package.add_argument("--out", required=True)
    package.add_argument("--version", default="1.0.0")
    package.set_defaults(func=_cmd_package)

    package_set_parser = sub.add_parser(
        "package-set",
        help="package all five qualified streaming models and emit the data manifest",
    )
    source_group = package_set_parser.add_mutually_exclusive_group(required=True)
    source_group.add_argument("--sources-dir", help="root with extracted vits-piper-* sources")
    source_group.add_argument("--archives-dir", help="directory of pinned vits-piper-*.tar.bz2 downloads")
    package_set_parser.add_argument(
        "--splits-dir",
        default=None,
        help="directory of already qualified <voice>/ split bundles (skips split/qualify)",
    )
    package_set_parser.add_argument(
        "--qualification-evidence",
        default=None,
        metavar="DIR",
        help=(
            "directory of recorded reference-host <voice>.qualification.json "
            "reports bound to fresh splits (no timing measured)"
        ),
    )
    package_set_parser.add_argument(
        "--lock",
        default=str(Path(__file__).resolve().parent.parent / "plugins" / "upstreams.lock.json"),
        help="upstreams lock file carrying the piper-models archive pins",
    )
    package_set_parser.add_argument("--out", required=True)
    package_set_parser.add_argument("--version", default="1.0.0")
    package_set_parser.add_argument("--manifest-out", default=None)
    package_set_parser.add_argument("--work-dir", default=None)
    package_set_parser.add_argument("--threads", type=int, default=DEFAULT_THREADS)
    package_set_parser.add_argument("--warmup", type=int, default=DEFAULT_WARMUP)
    package_set_parser.add_argument("--reps-long", type=int, default=DEFAULT_REPS_LONG)
    package_set_parser.add_argument("--reps-medium", type=int, default=DEFAULT_REPS_MEDIUM)
    package_set_parser.add_argument("--reps-short", type=int, default=DEFAULT_REPS_SHORT)
    package_set_parser.set_defaults(func=_cmd_package_set)
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        return int(args.func(args))
    except (RuntimeError, ValueError, FileNotFoundError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
