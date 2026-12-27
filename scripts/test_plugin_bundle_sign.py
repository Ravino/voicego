#!/usr/bin/env python3
"""Tests for scripts/plugin_bundle_sign.py (local Ed25519 bundle signing)."""
from __future__ import annotations

import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import plugin_catalog_common as common  # noqa: E402

SIGNER = SCRIPT_DIR / "plugin_bundle_sign.py"


class PluginBundleSignTest(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory(prefix="plugin-sign-test-")
        self.addCleanup(self._tmp.cleanup)
        self.root = Path(self._tmp.name)
        self.key = self.root / "trust" / "local-signing.key"
        self.pub = self.root / "trust" / "local-trust.pub"
        self.manifest = self.root / "plugin.json"
        self.manifest.write_text('{"schema_version": 1, "engine": "demo"}\n', encoding="utf-8")

    def run_signer(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [sys.executable, str(SIGNER), *args],
            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False,
        )

    def keygen(self) -> None:
        r = self.run_signer("keygen", "--key", str(self.key), "--pub", str(self.pub), "--key-id", "local-test-2026")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("key_id: local-test-2026", r.stdout)

    def test_keygen_sign_verify_roundtrip(self) -> None:
        self.keygen()
        self.assertEqual(stat.S_IMODE(self.key.stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(self.pub.stat().st_mode), 0o644)
        trust = json.loads(self.pub.read_text(encoding="utf-8"))
        self.assertEqual(trust["key_id"], "local-test-2026")
        self.assertTrue(trust["public_key"])

        # Existing key is not overwritten without --force.
        r = self.run_signer("keygen", "--key", str(self.key), "--pub", str(self.pub), "--key-id", "local-test-2026")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("already exists", r.stderr)

        r = self.run_signer("sign-manifest", "--manifest", str(self.manifest), "--key", str(self.key), "--key-id", "local-test-2026")
        self.assertEqual(r.returncode, 0, r.stderr)
        sig = self.root / "plugin.json.sig"
        self.assertTrue(sig.is_file())
        envelope = json.loads(sig.read_text(encoding="utf-8"))
        self.assertEqual(envelope["key_id"], "local-test-2026")
        raw_sig, key_id = common.parse_signature_envelope(sig.read_bytes())
        self.assertEqual(key_id, "local-test-2026")
        self.assertTrue(common.verify_ed25519(common.MANIFEST_SIG_DOMAIN, self.manifest.read_bytes(), raw_sig, trust["public_key"]))

        r = self.run_signer("verify-manifest", "--manifest", str(self.manifest), "--sig", str(sig), "--pub", str(self.pub))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("verified", r.stdout)

    def test_tamper_and_wrong_key_fail(self) -> None:
        self.keygen()
        self.assertEqual(self.run_signer(
            "sign-manifest", "--manifest", str(self.manifest), "--key", str(self.key), "--key-id", "local-test-2026"
        ).returncode, 0)
        sig = self.root / "plugin.json.sig"

        original = self.manifest.read_bytes()
        self.manifest.write_bytes(original + b" ")
        r = self.run_signer("verify-manifest", "--manifest", str(self.manifest), "--sig", str(sig), "--pub", str(self.pub))
        self.assertEqual(r.returncode, 1)
        self.assertIn("verification failed", r.stderr)

        self.manifest.write_bytes(original)
        other_key = self.root / "other.key"
        other_pub = self.root / "other.pub"
        r = self.run_signer("keygen", "--key", str(other_key), "--pub", str(other_pub), "--key-id", "local-test-2026")
        self.assertEqual(r.returncode, 0, r.stderr)
        r = self.run_signer("verify-manifest", "--manifest", str(self.manifest), "--sig", str(sig), "--pub", str(other_pub))
        self.assertEqual(r.returncode, 1)
        self.assertIn("verification failed", r.stderr)

        # Unknown key id is rejected before verification.
        wrong_id = self.root / "wrong-id.pub"
        wrong_id.write_text(json.dumps({"key_id": "other", "public_key": json.loads(self.pub.read_text())["public_key"]}) + "\n")
        r = self.run_signer("verify-manifest", "--manifest", str(self.manifest), "--sig", str(sig), "--pub", str(wrong_id))
        self.assertEqual(r.returncode, 1)
        self.assertIn("no trusted key", r.stderr)

    def test_insecure_key_permissions_rejected(self) -> None:
        self.keygen()
        os.chmod(self.key, 0o644)
        r = self.run_signer("sign-manifest", "--manifest", str(self.manifest), "--key", str(self.key), "--key-id", "local-test-2026")
        self.assertEqual(r.returncode, 1)
        self.assertIn("chmod 600", r.stderr)

    def test_keys_are_distinct_per_generation(self) -> None:
        self.keygen()
        first = json.loads(self.pub.read_text(encoding="utf-8"))["public_key"]
        r = self.run_signer("keygen", "--key", str(self.key), "--pub", str(self.pub), "--key-id", "local-test-2026", "--force")
        self.assertEqual(r.returncode, 0, r.stderr)
        second = json.loads(self.pub.read_text(encoding="utf-8"))["public_key"]
        self.assertNotEqual(first, second)


if __name__ == "__main__":
    unittest.main()
