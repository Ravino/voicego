#!/usr/bin/env python3
"""Generate reproducible signed plugin catalog/bundle fixtures (no network).

Writes into an explicit empty/new output directory:
  keys/         deterministic ed25519 test keys and trust-key files
  bundles/      signed, unsigned, tampered and malicious test bundles
  catalogs/     signed and unsigned catalog directories
  fixtures.json index of the generated artifacts

Usage: python3 tests/e2e/gen_fixtures.py --out DIR
Requires VOICEGO_E2E_FAKE_BIN or build/w8b-bin/voicego-engine-fake.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import lib  # noqa: E402


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--out", required=True, help="output directory for fixtures")
    args = parser.parse_args(argv)

    out = Path(args.out).resolve()
    if out.exists() and any(out.iterdir()):
        print(f"error: output directory {out} is not empty", file=sys.stderr)
        return 2
    out.mkdir(parents=True, exist_ok=True, mode=0o700)
    os.chmod(out, 0o700)

    fx = lib.Fixtures(out)

    beta1 = fx.build_bundle("beta", "1.0.0", display_name="Beta Engine")
    beta2 = fx.build_bundle("beta", "1.1.0", display_name="Beta Engine")
    gamma1 = fx.build_bundle("gamma", "1.0.0", display_name="Gamma Engine")

    # Signed catalog with two versions and two engines.
    plugins: dict[str, dict] = {}
    k, e = fx.plugin_entry("beta", {"1.0.0": beta1, "1.1.0": beta2}, display_name="Beta Engine")
    plugins[k] = e
    k, e = fx.plugin_entry("gamma", {"1.0.0": gamma1}, display_name="Gamma Engine")
    plugins[k] = e
    signed_cat = fx.write_catalog(plugins, sign_key=fx.main, dir_name="signed")

    # Unsigned catalog (accepted only with --allow-unsigned).
    unsigned_cat = fx.write_catalog(plugins, dir_name="unsigned")

    # Tampered signature on an otherwise valid catalog.
    bad_sig_cat = fx.write_catalog(
        plugins,
        sign_key=fx.other,
        sign_key_id=fx.main.key_id,
        dir_name="bad-signature",
    )

    # Bundle whose binary differs from its manifest hash.
    tampered_bundle = fx.build_bundle(
        "tampered",
        "1.0.0",
        binary=fx.small_binary("tampered", "1.0.0"),
        replace_entries={"voicego-engine-tampered": b"#!/bin/sh\nexit 1\n"},
    )

    # Path traversal archive entry.
    traversal = fx.build_bundle(
        "traversal",
        "1.0.0",
        binary=fx.small_binary("traversal", "1.0.0"),
        append_entries=[lib.TarEntry("../escape.txt", b"escape", 0o644)],
    )

    # Unsigned bundle.
    unsigned_bundle = fx.build_bundle(
        "unsigned",
        "1.0.0",
        binary=fx.small_binary("unsigned", "1.0.0"),
        signed=False,
    )

    summary = {
        "keys": {
            "main": fx.main.key_id,
            "other": fx.other.key_id,
            "trust_main": str(fx.keys_dir / "trust-main.json"),
            "trust_other": str(fx.keys_dir / "trust-other.json"),
        },
        "bundles": {
            "beta_1.0.0": str(beta1.path),
            "beta_1.1.0": str(beta2.path),
            "gamma_1.0.0": str(gamma1.path),
            "tampered_binary": str(tampered_bundle.path),
            "traversal": str(traversal.path),
            "unsigned": str(unsigned_bundle.path),
        },
        "catalogs": {
            "signed": signed_cat.index_str,
            "unsigned": unsigned_cat.index_str,
            "bad_signature": bad_sig_cat.index_str,
        },
    }
    lib.write_file(out / "fixtures.json", lib.json_canonical(summary), 0o644)

    for label, path in (
        ("trust-main", fx.keys_dir / "trust-main.json"),
        ("trust-other", fx.keys_dir / "trust-other.json"),
        ("signed catalog", signed_cat.index),
        ("unsigned catalog", unsigned_cat.index),
        ("bad-signature catalog", bad_sig_cat.index),
        ("beta 1.0.0 bundle", beta1.path),
        ("beta 1.1.0 bundle", beta2.path),
        ("tampered bundle", tampered_bundle.path),
        ("traversal bundle", traversal.path),
    ):
        print(f"fixture {label}: {path}")
    print(f"fixtures written to {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
