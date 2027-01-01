#!/usr/bin/env python3
"""Offline tests for the shared data_asset_common helpers."""
from __future__ import annotations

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

import data_asset_common as common  # noqa: E402


class CommonHelperTest(unittest.TestCase):
    def test_parse_info_file_rules(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tmp = Path(td)
            info = tmp / "info"
            info.write_text("name=Irina\nlanguage=Russian\nformat=4\n", encoding="utf-8")
            parsed = common.parse_info_file(info)
            self.assertEqual(parsed["name"], "Irina")
            self.assertEqual(common.parse_int_field(parsed, "format", info), 4)
            info.write_text("name=A\nname=B\n", encoding="utf-8")
            with self.assertRaises(common.DataAssetError):
                common.parse_info_file(info)
            info.write_text("name=A\nformat=x\n", encoding="utf-8")
            with self.assertRaises(common.DataAssetError):
                common.parse_int_field(common.parse_info_file(info), "format", info)
            info.write_text("name=A\n\x00bad\n", encoding="utf-8")
            with self.assertRaises(common.DataAssetError):
                common.parse_info_file(info)

    def test_validate_relpath(self) -> None:
        for good in ("a", "a/b", "voices/!v/f1", "a.b/c_d-1"):
            common.validate_relpath(good)
        for bad in ("", "/abs", "a//b", "a/./b", "a/../b", "a\\b", "a/\x00b", "a/"):
            with self.subTest(bad=bad), self.assertRaises(common.DataAssetError):
                common.validate_relpath(bad)


if __name__ == "__main__":
    unittest.main()
