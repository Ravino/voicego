#!/usr/bin/env python3
"""Single allowlist of external-engine release contracts (ADR-0024 Phase 0).

Every external engine release consumed by the voicego main repository is
described here once: the engine ID (catalog/plugin/lock name) maps explicitly
to its C identifier ``c_name`` (``piper-streaming`` -> ``piper_streaming``),
header, staticlib candidates, optional bundled runtime libraries
(``runtime_libs``) and linker flags (``link_flags``).

The hyphenated engine name is never matched with a broad regular expression;
``pin_engine_release.py``, ``engine_staticlib_audit.py``,
``resolve_plugin_inputs.py``, ``build_native_bundles_container.sh`` and the
external-plugin ``build_bundle.py`` scripts look contracts up in this
allowlist.  Adding an engine requires an explicit reviewed entry here.

Contract fields:

* ``c_name``: C identifier (``[a-z][a-z0-9_]*``), also the header and
  symbol/macro prefix (``include/<c_name>_tts.h``, ``<C_NAME>_TTS_*``).  The
  static library file name normally follows it (``lib<c_name>_tts.a``); the
  RHVoice release keeps upstream capitalization (``libRHVoice_tts.a``) and
  declares that name explicitly via ``_static_contract(staticlib_name=...)``.
* ``header`` / ``staticlib_candidates`` / ``staticlib_out``: normalized input
  layout.
* ``dicts_prefix`` / ``dicts_suffix`` and optional ``extra_prefixes``:
  optional normalized data files.
* ``licenses`` / ``licenses_prefix`` / ``licenses_suffix``: license texts
  staged from the release archive.
* ``runtime_libs``: exact SONAMEs permitted under the normalized ``lib/``
  directory (empty for static-only engines).  Only these names may be
  extracted and present in the normalized engine input.
* ``link_flags``: per-engine linker flags appended to the staticlib in
  ``CGO_LDFLAGS`` (static C++ runtime for rhvoice/espeak; dynamic runtime for
  piper/piper-streaming, whose declared ``runtime_libs`` are also linked with
  ``-l:<soname>`` from the normalized ``lib/`` directory).

CLI (used by ``scripts/build_native_bundles_container.sh``)::

    python3 scripts/engine_contracts.py --engine piper-streaming --field header
    python3 scripts/engine_contracts.py --engine piper-streaming --json
"""
from __future__ import annotations

import argparse
import json
import re
import sys
from typing import Any, Optional

# Debian 11 (glibc 2.31) builder baseline.  elf_audit.py on the final plugin
# bundle remains the authority for the host requirements.
MIN_GLIBC = "2.31"
MAX_GLIBCXX = "3.4.28"
MAX_CXXABI = "1.3.12"

C_NAME_RE = re.compile(r"^[a-z][a-z0-9_]*$")
ENGINE_ID_RE = re.compile(r"^[a-z][a-z0-9-]*$")

# Default link flags for the existing static-only external engines (granit
# etc.) whose C ABI wrappers do not need the C++ runtime.
STATIC_C_LINK_FLAGS: tuple[str, ...] = (
    "-lpthread",
    "-ldl",
    "-lm",
    "-static-libgcc",
)

# Validated in the Debian 11 builder container (Phase 0 link fixture): the
# final plugin has no DT_NEEDED libstdc++/libgcc_s and only glibc NEEDED
# entries, so rhvoice/espeak bundles need no bundled shared C++ runtime.
STATIC_CXX_LINK_FLAGS: tuple[str, ...] = (
    "-Wl,--push-state,-Bstatic",
    "-lstdc++",
    "-lgcc",
    "-lgcc_eh",
    "-Wl,--pop-state",
    "-lm",
    "-lpthread",
    "-ldl",
)

# piper/piper-streaming link dynamically against the declared shared runtime
# libraries staged under lib/ (the builder also emits -l:<soname> for each
# runtime_lib) and keep the bundled libstdc++.so.6/libgcc_s.so.1 closure.
DYNAMIC_RUNTIME_LINK_FLAGS: tuple[str, ...] = (
    "-Wl,--no-as-needed",
    "-lm",
    "-lpthread",
    "-ldl",
)

_LICENSE_FIELDS: dict[str, Any] = {
    "licenses": ("LICENSE", "LICENSE.txt", "LICENSE.md"),
    "licenses_prefix": "licenses/",
    "licenses_suffix": (".txt", ".md"),
}


def _static_contract(
    engine: str,
    *,
    c_name: Optional[str] = None,
    staticlib_name: Optional[str] = None,
    link_flags: tuple[str, ...] = STATIC_C_LINK_FLAGS,
    runtime_libs: tuple[str, ...] = (),
    extra: Optional[dict[str, Any]] = None,
) -> dict[str, Any]:
    cname = c_name or engine
    lib = staticlib_name or f"lib{cname}_tts.a"
    contract: dict[str, Any] = {
        "c_name": cname,
        "header": f"include/{cname}_tts.h",
        "staticlib_candidates": (lib, f"lib/{lib}"),
        "staticlib_out": lib,
        "dicts_prefix": "",
        "dicts_suffix": (),
        "runtime_libs": tuple(runtime_libs),
        "link_flags": tuple(link_flags),
        **_LICENSE_FIELDS,
    }
    if extra:
        contract.update(extra)
    if engine == "newfon":
        contract.update(
            {
                "dicts_prefix": "dicts/",
                "dicts_suffix": (".tsv",),
                "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
                "licenses_prefix": "licenses/",
                "licenses_suffix": (".txt",),
            }
        )
    return contract


ENGINE_CONTRACTS: dict[str, dict[str, Any]] = {
    "granit": _static_contract(
        "granit",
        extra={
            "dicts_prefix": "dicts/",
            "dicts_suffix": (".tsv",),
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
        },
    ),
    "lumen": _static_contract(
        "lumen",
        extra={
            "dicts_prefix": "dicts/",
            "dicts_suffix": (".dict",),
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
        },
    ),
    "vesper": _static_contract(
        "vesper",
        extra={
            "dicts_prefix": "dicts/",
            "dicts_suffix": (".dict", ".tsv"),
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
        },
    ),
    "zarya": _static_contract(
        "zarya",
        extra={
            "dicts_prefix": "dicts/",
            "dicts_suffix": (".tsv",),
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
        },
    ),
    "largo": _static_contract(
        "largo",
        extra={
            "dicts_prefix": "dicts/",
            "dicts_suffix": (".tsv",),
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
        },
    ),
    "kadet": _static_contract(
        "kadet",
        extra={
            "dicts_prefix": "dicts/",
            "dicts_suffix": (".txt",),
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
        },
    ),
    "newfon": _static_contract("newfon"),
    "tremola": _static_contract(
        "tremola",
        extra={
            "licenses": ("LICENSE", "LICENSE-MIT", "LICENSE-APACHE"),
            "licenses_prefix": "",
            "licenses_suffix": (),
            "extra_prefixes": (
                ("configs/", (".json",)),
                ("docs/", (".md",)),
            ),
        },
    ),
    # ADR-0024 external standard engines (released from their own repos).
    "rhvoice": _static_contract(
        "rhvoice",
        staticlib_name="libRHVoice_tts.a",
        link_flags=STATIC_CXX_LINK_FLAGS,
    ),
    "espeak": _static_contract(
        "espeak",
        link_flags=STATIC_CXX_LINK_FLAGS,
    ),
    "piper": _static_contract(
        "piper",
        link_flags=DYNAMIC_RUNTIME_LINK_FLAGS,
        runtime_libs=(
            "libsherpa-onnx-c-api.so",
            "libsherpa-onnx-cxx-api.so",
            "libonnxruntime.so",
            "libstdc++.so.6",
            "libgcc_s.so.1",
        ),
    ),
    "piper-streaming": _static_contract(
        "piper-streaming",
        c_name="piper_streaming",
        link_flags=DYNAMIC_RUNTIME_LINK_FLAGS,
        runtime_libs=(
            "libonnxruntime.so",
            "libespeak-ng.so.1",
            "libstdc++.so.6",
            "libgcc_s.so.1",
        ),
    ),
}

_KNOWN_CONTRACTS = frozenset(ENGINE_CONTRACTS)


class EngineContractError(KeyError):
    """The requested engine has no reviewed contract in the allowlist."""


def require_engine(engine: str) -> str:
    if not isinstance(engine, str) or not ENGINE_ID_RE.match(engine):
        raise EngineContractError(f"invalid engine name {engine!r}")
    if engine not in ENGINE_CONTRACTS:
        raise EngineContractError(
            f"unsupported engine {engine!r} (known contracts: "
            f"{', '.join(sorted(ENGINE_CONTRACTS))})"
        )
    return engine


def contract_for(engine: str) -> dict[str, Any]:
    require_engine(engine)
    return ENGINE_CONTRACTS[engine]


def c_name_for(engine: str) -> str:
    return contract_for(engine)["c_name"]


def c_prefix_for(engine: str) -> str:
    """Return the uppercase header macro prefix, e.g. ``PIPER_STREAMING_TTS``."""
    return c_name_for(engine).upper() + "_TTS"


def header_name_for(engine: str) -> str:
    return contract_for(engine)["header"]


def staticlib_names_for(engine: str) -> tuple[str, ...]:
    return tuple(contract_for(engine)["staticlib_candidates"])


def staticlib_out_for(engine: str) -> str:
    return contract_for(engine)["staticlib_out"]


def runtime_libs_for(engine: str) -> tuple[str, ...]:
    return tuple(contract_for(engine).get("runtime_libs", ()))


def link_flags_for(engine: str) -> tuple[str, ...]:
    return tuple(contract_for(engine).get("link_flags", ()))


def validate_contracts() -> None:
    """Self-check the allowlist invariants (used by tests and CLI startup)."""
    for engine, contract in ENGINE_CONTRACTS.items():
        require_engine(engine)
        cname = contract.get("c_name")
        if not isinstance(cname, str) or not C_NAME_RE.match(cname):
            raise EngineContractError(f"{engine}: invalid c_name {cname!r}")
        if contract.get("header") != f"include/{cname}_tts.h":
            raise EngineContractError(f"{engine}: header must match c_name")
        lib = contract.get("staticlib_out")
        if (
            not isinstance(lib, str)
            or not lib.startswith("lib")
            or not lib.endswith("_tts.a")
            or "/" in lib
        ):
            raise EngineContractError(f"{engine}: invalid staticlib_out {lib!r}")
        candidates = contract.get("staticlib_candidates", ())
        if candidates != (lib, f"lib/{lib}"):
            raise EngineContractError(
                f"{engine}: staticlib_candidates must be ({lib!r}, {'lib/' + lib!r})"
            )
        runtime = contract.get("runtime_libs", ())
        if not isinstance(runtime, tuple) or len(runtime) != len(set(runtime)):
            raise EngineContractError(f"{engine}: runtime_libs must be unique names")
        for name in runtime:
            if not isinstance(name, str) or not name or "/" in name or name in (".", ".."):
                raise EngineContractError(
                    f"{engine}: invalid runtime lib name {name!r}"
                )
        flags = contract.get("link_flags", ())
        if not isinstance(flags, tuple) or any(not isinstance(f, str) or not f for f in flags):
            raise EngineContractError(f"{engine}: link_flags must be non-empty strings")


validate_contracts()


def _json_safe_contract(engine: str) -> dict[str, Any]:
    contract = dict(contract_for(engine))
    for key in ("staticlib_candidates", "dicts_suffix", "licenses_suffix", "runtime_libs", "link_flags", "licenses"):
        if key in contract and isinstance(contract[key], tuple):
            contract[key] = list(contract[key])
    if "extra_prefixes" in contract:
        contract["extra_prefixes"] = [
            [prefix, list(suffixes)] for prefix, suffixes in contract["extra_prefixes"]
        ]
    return contract


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--engine", help="catalog/plugin engine ID (for example piper-streaming)")
    p.add_argument("--field", default=None, help="print one contract field")
    p.add_argument("--json", action="store_true", help="print the full contract as JSON")
    p.add_argument("--list-engines", action="store_true", help="print known engine IDs")
    return p


def main(argv: Optional[list[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    if args.list_engines:
        for name in sorted(ENGINE_CONTRACTS):
            print(name)
        return 0
    if not args.engine:
        print("error: --engine is required", file=sys.stderr)
        return 2
    try:
        contract = contract_for(args.engine)
    except EngineContractError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    if args.json:
        print(json.dumps(_json_safe_contract(args.engine), indent=2, sort_keys=True))
        return 0
    if args.field:
        if args.field not in contract:
            print(f"error: unknown field {args.field!r}", file=sys.stderr)
            return 2
        value = contract[args.field]
        if isinstance(value, tuple):
            for item in value:
                if isinstance(item, tuple):
                    print("\t".join(str(part) for part in item))
                else:
                    print(item)
        else:
            print(value)
        return 0
    print(json.dumps(_json_safe_contract(args.engine), indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
