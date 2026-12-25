#!/usr/bin/env python3
"""Offline tests for scripts/piper_streaming_models.py (stdlib only by default)."""
from __future__ import annotations

import copy
import gzip
import hashlib
import io
import json
import shutil
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import piper_streaming_models as psm  # noqa: E402

SHA_A = "a" * 64
SHA_B = "b" * 64
VOICE = "en_US-lessac-medium"


def quality_config() -> dict:
    return {
        "audio": {"sample_rate": 22050, "quality": "medium"},
        "espeak": {"voice": "en-us"},
        "language": {"code": "en_US"},
    }


def good_metrics() -> dict:
    return {
        "receptive_field": {
            "required_context_frames": 10,
            "context_budget_frames": 12,
            "max_abs_diff_at_context": 4e-7,
        },
        "roundtrip": {
            "max_abs_diff": 1e-6,
            "max_abs_drift_samples": 0,
            "seam_d2_max_ratio": 1.5,
            "seam_step_max_ratio": 1.9,
        },
        "medium": {"first_pcm_p95_reduction_ratio": 0.55},
        "long": {
            "first_pcm_p95_reduction_ratio": 0.65,
            "total_rtf_ratio_p50": 1.1,
            "total_rtf_ratio_p95": 1.2,
        },
        "short": {"first_pcm_p95_regression_ms": -5.0},
    }


def qualified_checks() -> dict:
    return {
        "receptive_field": {
            "pass": True,
            "required_context_frames": 10,
            "context_budget_frames": 12,
            "max_abs_diff_at_context": 4e-7,
        },
        "roundtrip": {"pass": True, "max_abs_diff": 1e-6, "max_abs_drift_samples": 0},
        "long_first_pcm": {"pass": True, "reduction_ratio": 0.61, "criterion": ">= 0.4"},
        "medium_first_pcm": {"pass": True, "reduction_ratio": 0.45, "criterion": ">= 0.25"},
        "short_first_pcm": {"pass": True, "regression_ms": -2.0, "criterion": "<= 5 ms"},
        "long_total_rtf": {
            "pass": True,
            "ratio_p50": 1.13,
            "ratio_p95": 1.21,
            "criterion": "p95 <= 1.25",
        },
    }


def graph_stub() -> dict:
    return {
        "latent_name": "z",
        "latent_channels": 192,
        "encoder_inputs": [
            {"name": "input", "dtype": "int64", "shape": ["batch_size", "phonemes"]},
            {"name": "input_lengths", "dtype": "int64", "shape": ["batch_size"]},
            {"name": "scales", "dtype": "float32", "shape": [3]},
        ],
        "encoder_outputs": [
            {"name": "z", "dtype": "float32", "shape": ["batch_size", 192, "frames"]}
        ],
        "decoder_inputs": [
            {"name": "z", "dtype": "float32", "shape": ["batch_size", 192, "frames"]}
        ],
        "decoder_outputs": [
            {"name": "output", "dtype": "float32", "shape": ["batch_size", 1, 1, "samples"]}
        ],
        "scales": ["noise_scale", "length_scale", "noise_w"],
        "hop_length": 256,
        "sample_rate": 22050,
        "frame_rate_hz": 22050 / 256,
        "frame_duration_ms": 1000.0 * 256 / 22050,
    }


def make_bundle(
    root: Path,
    *,
    voice: str = VOICE,
    qualified: bool = True,
    source_dir: Path | None = None,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    config_path = root / f"{voice}.onnx.json"
    config_path.write_text(json.dumps(quality_config()), encoding="utf-8")
    (root / "tokens.txt").write_text("0 _\n", encoding="utf-8")
    espeak = root / "espeak-ng-data"
    espeak.mkdir(exist_ok=True)
    (espeak / "phontab").write_bytes(b"\x00\x01\x02")
    (root / "encoder.onnx").write_bytes(b"ENCODER")
    (root / "decoder.onnx").write_bytes(b"DECODER")
    if source_dir is None:
        source_dir = root
    meta = psm.build_split_meta(
        identity=psm.voice_identity(Path(voice + ".onnx"), quality_config()),
        source_onnx={"file": f"{voice}.onnx", "sha256": SHA_A, "size": 123},
        source_config=psm.file_record(config_path, f"{voice}.onnx.json"),
        encoder=psm.file_record(root / "encoder.onnx", "encoder.onnx"),
        decoder=psm.file_record(root / "decoder.onnx", "decoder.onnx"),
        graph=graph_stub(),
    )
    meta["streaming"]["context_frames_required"] = 10
    meta["streaming"]["context_probe"] = [
        {"context_frames": 10, "max_abs_diff": 4e-7, "rms_diff": 1e-7, "drift_samples": 0},
        {"context_frames": 12, "max_abs_diff": 4e-7, "rms_diff": 1e-7, "drift_samples": 0},
    ]
    if qualified:
        meta["qualification"] = {
            "status": "pass",
            "criteria": dict(psm.CRITERIA),
            "checks": qualified_checks(),
            "failed": [],
        }
    (root / "split.json").write_text(
        json.dumps(meta, indent=2) + "\n", encoding="utf-8"
    )
    return root


class NamingTests(unittest.TestCase):
    def test_voice_identity_from_config(self):
        ident = psm.voice_identity(Path(f"{VOICE}.onnx"), quality_config())
        self.assertEqual(ident["voice"], VOICE)
        self.assertEqual(ident["quality"], "medium")
        self.assertEqual(ident["language_code"], "en_US")
        self.assertEqual(ident["language"], "en-US")
        self.assertEqual(ident["espeak_voice"], "en-us")

    def test_voice_identity_fallbacks(self):
        config = {"audio": {"sample_rate": 16000}, "language": {}}
        ident = psm.voice_identity(Path("ru_RU-dmitri-medium.onnx"), config)
        self.assertEqual(ident["quality"], "medium")
        self.assertEqual(ident["language_code"], "ru")
        self.assertEqual(ident["espeak_voice"], "")

    def test_asset_names(self):
        self.assertEqual(psm.asset_slug(VOICE), f"piper-streaming-{VOICE}")
        self.assertEqual(
            psm.asset_archive_name(VOICE, "1.0.0"),
            f"piper-streaming-{VOICE}-1.0.0.tar.gz",
        )
        self.assertEqual(
            psm.bundle_root_name_for_archive(f"piper-streaming-{VOICE}-1.2.3.tar.gz"),
            f"piper-streaming-{VOICE}",
        )
        for bad in ("../evil", "voice name", ""):
            with self.assertRaises(ValueError):
                psm.asset_slug(bad)
        for bad in ("1.0", "v1.0.0", "1.0.0-rc1"):
            with self.assertRaises(ValueError):
                psm.asset_archive_name(VOICE, bad)
        with self.assertRaises(ValueError):
            psm.bundle_root_name_for_archive("not-an-archive.zip")

    def test_bundle_member_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            source = tmp_path / "source"
            split = tmp_path / "split"
            members = psm.bundle_member_paths(
                voice_id=VOICE, source_dir=source, split_dir=split
            )
            paths = {name: str(path.relative_to(tmp_path)) for name, path in members}
            self.assertEqual(
                paths,
                {
                    "encoder.onnx": "split/encoder.onnx",
                    "decoder.onnx": "split/decoder.onnx",
                    "split.json": "split/split.json",
                    "tokens.txt": "source/tokens.txt",
                    f"{VOICE}.onnx.json": f"source/{VOICE}.onnx.json",
                    "espeak-ng-data": "source/espeak-ng-data",
                },
            )


class SplitMetaTests(unittest.TestCase):
    def test_meta_fields(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_bundle(Path(tmp) / "bundle", qualified=False)
            meta = json.loads((root / "split.json").read_text(encoding="utf-8"))
            self.assertEqual(meta["schema_version"], 1)
            self.assertEqual(meta["splitter"]["name"], psm.SPLITTER_NAME)
            self.assertEqual(meta["source"]["onnx"]["sha256"], SHA_A)
            self.assertEqual(meta["streaming"]["context_frames"], 12)
            self.assertEqual(meta["streaming"]["scheduler"], psm.SCHEDULER)
            self.assertEqual(meta["qualification"]["status"], "pending")
            self.assertEqual(meta["model"]["hop_length"], 256)
            self.assertEqual(meta["model"]["sample_rate"], 22050)

    def test_meta_validation(self):
        kwargs = dict(
            identity=psm.voice_identity(Path(f"{VOICE}.onnx"), quality_config()),
            source_onnx={"file": f"{VOICE}.onnx", "sha256": SHA_A, "size": 1},
            source_config={"file": f"{VOICE}.onnx.json", "sha256": SHA_B, "size": 2},
            encoder={"file": "encoder.onnx", "sha256": SHA_A, "size": 3},
            decoder={"file": "decoder.onnx", "sha256": SHA_B, "size": 4},
            graph=graph_stub(),
        )
        meta = psm.build_split_meta(**kwargs, source_archive_sha256=SHA_B)
        self.assertEqual(meta["source"]["upstream_archive_sha256"], SHA_B)
        with self.assertRaises(ValueError):
            psm.build_split_meta(**kwargs, context_frames=0)
        with self.assertRaises(ValueError):
            psm.build_split_meta(**kwargs, source_archive_sha256="not-a-sha")


class CriteriaTests(unittest.TestCase):
    def test_good_metrics_pass(self):
        evaluation = psm.evaluate_criteria(good_metrics(), duration_tolerance_samples=256)
        self.assertEqual(evaluation["status"], "pass")
        self.assertEqual(evaluation["failed"], [])
        self.assertTrue(all(c["pass"] for c in evaluation["checks"].values()))

    def test_boundary_values_pass(self):
        m = good_metrics()
        m["receptive_field"].update(
            required_context_frames=12, max_abs_diff_at_context=psm.CRITERIA["roundtrip_max_abs_diff"]
        )
        m["roundtrip"].update(
            max_abs_diff=psm.CRITERIA["roundtrip_max_abs_diff"], max_abs_drift_samples=256
        )
        m["long"].update(
            first_pcm_p95_reduction_ratio=0.40,
            total_rtf_ratio_p50=psm.CRITERIA["long_total_rtf_ratio_max"],
            total_rtf_ratio_p95=psm.CRITERIA["long_total_rtf_ratio_max"],
        )
        m["medium"]["first_pcm_p95_reduction_ratio"] = 0.25
        m["short"]["first_pcm_p95_regression_ms"] = 5.0
        evaluation = psm.evaluate_criteria(m, duration_tolerance_samples=256)
        self.assertEqual(evaluation["status"], "pass", evaluation["failed"])

    def test_each_gate_fails(self):
        cases = [
            ("receptive_field", {"required_context_frames": 13}, "receptive_field"),
            ("receptive_field", {"max_abs_diff_at_context": 2e-5}, "receptive_field"),
            ("receptive_field", {"required_context_frames": None}, "receptive_field"),
            ("roundtrip", {"max_abs_diff": 2e-5}, "roundtrip"),
            ("roundtrip", {"max_abs_drift_samples": 257}, "roundtrip"),
            ("long", {"first_pcm_p95_reduction_ratio": 0.399}, "long_first_pcm"),
            ("medium", {"first_pcm_p95_reduction_ratio": 0.249}, "medium_first_pcm"),
            ("long", {"total_rtf_ratio_p95": 1.251}, "long_total_rtf"),
            ("short", {"first_pcm_p95_regression_ms": 5.01}, "short_first_pcm"),
        ]
        for section, changes, expected_failed in cases:
            with self.subTest(section=section, changes=changes):
                m = good_metrics()
                m[section].update(changes)
                evaluation = psm.evaluate_criteria(m, duration_tolerance_samples=256)
                self.assertEqual(evaluation["status"], "fail")
                self.assertIn(expected_failed, evaluation["failed"])

    def test_long_rtf_gates_on_p95_and_records_p50(self):
        p50_good_p95_bad = good_metrics()
        p50_good_p95_bad["long"].update(
            total_rtf_ratio_p50=1.02, total_rtf_ratio_p95=1.26
        )
        evaluation = psm.evaluate_criteria(
            p50_good_p95_bad, duration_tolerance_samples=256
        )
        self.assertEqual(evaluation["status"], "fail")
        self.assertIn("long_total_rtf", evaluation["failed"])
        check = evaluation["checks"]["long_total_rtf"]
        self.assertFalse(check["pass"])
        self.assertEqual(check["ratio_p50"], 1.02)
        self.assertIn("p95 ratio <= 1.25", check["criterion"])

        p95_good_p50_slow = good_metrics()
        p95_good_p50_slow["long"].update(
            total_rtf_ratio_p50=1.40, total_rtf_ratio_p95=1.20
        )
        evaluation = psm.evaluate_criteria(
            p95_good_p50_slow, duration_tolerance_samples=256
        )
        self.assertEqual(evaluation["status"], "pass", evaluation["failed"])

    def test_seam_ratios_are_diagnostic_only(self):
        m = good_metrics()
        m["roundtrip"].update(seam_d2_max_ratio=3.05, seam_step_max_ratio=2.5)
        evaluation = psm.evaluate_criteria(m, duration_tolerance_samples=256)
        self.assertEqual(evaluation["status"], "pass")
        check = evaluation["checks"]["roundtrip"]
        self.assertEqual(check["seam_d2_max_ratio"], 3.05)
        self.assertIn("informational", check["criterion"])

    def test_duration_tolerance_uses_hop(self):
        m = good_metrics()
        m["roundtrip"]["max_abs_drift_samples"] = 256
        self.assertEqual(
            psm.evaluate_criteria(m, duration_tolerance_samples=256)["status"], "pass"
        )
        self.assertEqual(
            psm.evaluate_criteria(m, duration_tolerance_samples=128)["status"], "fail"
        )


class VerifyBundleTests(unittest.TestCase):
    def test_valid_qualified_bundle(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_bundle(Path(tmp) / "bundle")
            self.assertEqual(psm.verify_bundle(root, require_pass=True), [])

    def test_pending_bundle_requires_pass_flag(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_bundle(Path(tmp) / "bundle", qualified=False)
            self.assertEqual(psm.verify_bundle(root, require_pass=False), [])
            errors = psm.verify_bundle(root, require_pass=True)
            self.assertTrue(any("pass required" in e for e in errors))

    def _assert_error_after_mutation(self, mutate, needle: str):
        with tempfile.TemporaryDirectory() as tmp:
            root = make_bundle(Path(tmp) / "bundle")
            mutate(root)
            errors = psm.verify_bundle(root, require_pass=True)
            self.assertTrue(
                any(needle in e for e in errors), f"expected {needle!r} in {errors}"
            )

    def test_missing_required_files_and_dirs(self):
        self._assert_error_after_mutation(
            lambda r: (r / "tokens.txt").unlink(), "missing required file: tokens.txt"
        )
        self._assert_error_after_mutation(
            lambda r: (r / "espeak-ng-data" / "phontab").unlink()
            or (r / "espeak-ng-data").rmdir(),
            "missing required directory: espeak-ng-data/",
        )

    def test_onnx_cardinality(self):
        self._assert_error_after_mutation(
            lambda r: (r / "source.onnx").write_bytes(b"X"),
            "root .onnx entries must be exactly",
        )
        self._assert_error_after_mutation(
            lambda r: (r / "extra.onnx.json").write_text("{}"),
            "expected exactly one *.onnx.json",
        )
        self._assert_error_after_mutation(
            lambda r: (r / "MODEL_CARD").write_text("card"),
            "unexpected root entry",
        )

    def test_forbidden_archive_inside_bundle(self):
        self._assert_error_after_mutation(
            lambda r: (r / "espeak-ng-data" / "nested.tar.gz").write_bytes(b"x"),
            "forbidden archive",
        )

    def test_checksum_and_size_mismatch(self):
        self._assert_error_after_mutation(
            lambda r: (r / "encoder.onnx").write_bytes(b"TAMPERED"),
            "checksum mismatch for encoder.onnx",
        )
        self._assert_error_after_mutation(
            lambda r: (r / "decoder.onnx").write_bytes(b"DECODER-EXTRA"),
            "size mismatch for decoder.onnx",
        )

    def test_sidecar_name_and_split_validation(self):
        def wrong_sidecar(root: Path):
            (root / f"{VOICE}.onnx.json").rename(root / "other.onnx.json")

        self._assert_error_after_mutation(wrong_sidecar, "does not match split.json voice")

        def edit_meta(fn):
            def mutate(root: Path):
                path = root / "split.json"
                meta = json.loads(path.read_text(encoding="utf-8"))
                fn(meta)
                path.write_text(json.dumps(meta), encoding="utf-8")

            return mutate

        self._assert_error_after_mutation(
            edit_meta(lambda m: m.update(schema_version=99)),
            "unsupported split.json schema_version",
        )
        self._assert_error_after_mutation(
            edit_meta(lambda m: m["streaming"].update(context_frames_required=13)),
            "context_frames_required 13 exceeds context_frames 12",
        )
        self._assert_error_after_mutation(
            edit_meta(lambda m: m["streaming"].pop("context_probe")),
            "qualified bundle missing streaming.context_probe",
        )
        self._assert_error_after_mutation(
            edit_meta(lambda m: m["qualification"].pop("checks")),
            "qualified bundle missing qualification.checks",
        )

    def test_corrupt_split_json(self):
        self._assert_error_after_mutation(
            lambda r: (r / "split.json").write_text("{not json"),
            "invalid split.json",
        )

    def _edit_meta(self, fn):
        def mutate(root: Path):
            path = root / "split.json"
            meta = json.loads(path.read_text(encoding="utf-8"))
            fn(meta)
            path.write_text(json.dumps(meta), encoding="utf-8")

        return mutate

    def test_qualified_evidence_fails_closed(self):
        cases = [
            (
                lambda m: m["qualification"]["checks"]["roundtrip"].update({"pass": False}),
                "qualification.checks.roundtrip did not pass",
            ),
            (
                lambda m: m["qualification"]["checks"].pop("long_total_rtf"),
                "missing qualification checks: long_total_rtf",
            ),
            (
                lambda m: m["qualification"].update(failed=["roundtrip"]),
                "qualification.failed must be an empty array",
            ),
            (
                lambda m: m["qualification"].pop("failed"),
                "qualified bundle missing qualification.failed",
            ),
            (
                lambda m: m["qualification"]["checks"].update(roundtrip={"pass": "yes"}),
                "qualification.checks.roundtrip did not pass",
            ),
            (
                lambda m: m["qualification"]["checks"].update(roundtrip={}),
                "qualification.checks.roundtrip must be a non-empty object",
            ),
            (
                lambda m: m["streaming"].update(context_frames=99),
                "streaming.context_frames 99 exceeds maximum 12",
            ),
            (
                lambda m: m["streaming"].update(context_frames_required="12"),
                "context_frames_required must be an integer",
            ),
            (
                lambda m: m["streaming"].update(context_frames_required=99),
                "context_frames_required 99 exceeds maximum 12",
            ),
            (
                lambda m: m["streaming"].pop("context_probe"),
                "qualified bundle missing streaming.context_probe",
            ),
            (
                lambda m: m["streaming"].update(context_probe=[]),
                "context_probe must be a non-empty array",
            ),
        ]
        for mutate, needle in cases:
            with self.subTest(needle=needle):
                self._assert_error_after_mutation(self._edit_meta(mutate), needle)

    def test_verify_rejects_symlinks_anywhere(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            outside = base / "host-secret.txt"
            outside.write_text("HOST-SECRET", encoding="utf-8")
            root = make_bundle(base / "bundle")

            def make_symlink_file(r: Path):
                (r / "tokens.txt").unlink()
                (r / "tokens.txt").symlink_to(outside)

            self._assert_error_after_mutation(make_symlink_file, "symlink not allowed in bundle: tokens.txt")

            def make_symlink_dir(r: Path):
                import shutil

                shutil.rmtree(r / "espeak-ng-data")
                (r / "espeak-ng-data").symlink_to(base)

            self._assert_error_after_mutation(make_symlink_dir, "symlink not allowed in bundle: espeak-ng-data")

            def make_nested_symlink(r: Path):
                (r / "espeak-ng-data" / "leak").symlink_to(outside)

            self._assert_error_after_mutation(
                make_nested_symlink,
                "symlink not allowed in bundle: espeak-ng-data/leak",
            )


class PackageTests(unittest.TestCase):
    def _source_dir(self, base: Path, voice: str = VOICE) -> Path:
        source = base / "source"
        source.mkdir(parents=True, exist_ok=True)
        (source / "tokens.txt").write_text("0 _\n", encoding="utf-8")
        (source / f"{voice}.onnx.json").write_text(
            json.dumps(quality_config()), encoding="utf-8"
        )
        (source / "MODEL_CARD").write_text("model card", encoding="utf-8")
        (source / f"{voice}.onnx").write_bytes(b"SOURCE-ONNX")
        espeak = source / "espeak-ng-data"
        (espeak / "lang" / "en_US").mkdir(parents=True)
        (espeak / "phontab").write_bytes(b"\x00\x01")
        (espeak / "lang" / "en_US" / "dict").write_bytes(b"dict-bytes")
        return source

    def test_package_layout_determinism_and_verify(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            source = self._source_dir(base)
            split = make_bundle(base / "split")
            out1 = base / "out1"
            out2 = base / "out2"
            record1 = psm.package_bundle(
                voice_id=VOICE,
                source_dir=source,
                split_dir=split,
                out_dir=out1,
                version="1.0.0",
            )
            self.assertEqual(
                record1["archive_name"], f"piper-streaming-{VOICE}-1.0.0.tar.gz"
            )
            self.assertEqual(record1["root"], f"piper-streaming-{VOICE}")
            self.assertTrue(Path(record1["sha256_file"]).is_file())
            self.assertEqual(
                Path(record1["sha256_file"]).read_text(encoding="utf-8"),
                f"{record1['sha256']}  {record1['archive_name']}\n",
            )
            archive = Path(record1["archive"])
            raw = archive.read_bytes()
            self.assertEqual(raw[4:8], b"\x00\x00\x00\x00")  # gzip mtime zero
            # Change input mtimes; deterministic output must not change.
            for path in list(source.rglob("*")) + list(split.rglob("*")):
                path.touch()
            record2 = psm.package_bundle(
                voice_id=VOICE,
                source_dir=source,
                split_dir=split,
                out_dir=out2,
                version="1.0.0",
            )
            self.assertEqual(record1["sha256"], record2["sha256"])

            with tarfile.open(archive, "r:gz") as tar:
                members = tar.getmembers()
                names = [m.name for m in members]
                root = f"piper-streaming-{VOICE}"
                self.assertEqual(
                    set(names),
                    {
                        root,
                        f"{root}/encoder.onnx",
                        f"{root}/decoder.onnx",
                        f"{root}/tokens.txt",
                        f"{root}/{VOICE}.onnx.json",
                        f"{root}/split.json",
                        f"{root}/espeak-ng-data",
                        f"{root}/espeak-ng-data/phontab",
                        f"{root}/espeak-ng-data/lang",
                        f"{root}/espeak-ng-data/lang/en_US",
                        f"{root}/espeak-ng-data/lang/en_US/dict",
                    },
                )
                self.assertNotIn(f"{root}/MODEL_CARD", names)
                self.assertNotIn(f"{root}/{VOICE}.onnx", names)
                for member in members:
                    self.assertEqual(member.mtime, 0)
                    self.assertEqual((member.uid, member.gid), (0, 0))
                    expected_mode = 0o755 if member.isdir() else 0o644
                    self.assertEqual(member.mode, expected_mode, member.name)
            self.assertEqual(psm.verify_archive(archive, require_pass=True), [])

    def test_package_rejects_pending_archive_on_verify(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            source = self._source_dir(base)
            split = make_bundle(base / "split", qualified=False)
            record = psm.package_bundle(
                voice_id=VOICE,
                source_dir=source,
                split_dir=split,
                out_dir=base / "out",
                version="1.0.0",
            )
            errors = psm.verify_archive(Path(record["archive"]), require_pass=True)
            self.assertTrue(any("pass required" in e for e in errors))

    def test_package_rejects_symlinks_without_leaking_host_content(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            secret = base / "secret.txt"
            secret.write_text("HOST-SECRET-CONTENT", encoding="utf-8")
            # Symlink file in source (tokens.txt) -> host secret.
            source = self._source_dir(base / "file")
            (source / "tokens.txt").unlink()
            (source / "tokens.txt").symlink_to(secret)
            split = make_bundle(base / "split-file")
            with self.assertRaises(ValueError):
                psm.package_bundle(
                    voice_id=VOICE,
                    source_dir=source,
                    split_dir=split,
                    out_dir=base / "out-file",
                    version="1.0.0",
                )
            # Symlinked espeak-ng-data directory escaping the source root.
            outside = base / "outside"
            outside.mkdir()
            (outside / "phontab").write_bytes(b"HOST-SECRET-CONTENT")
            source2 = self._source_dir(base / "dir")
            import shutil

            shutil.rmtree(source2 / "espeak-ng-data")
            (source2 / "espeak-ng-data").symlink_to(outside)
            split2 = make_bundle(base / "split-dir")
            with self.assertRaises(ValueError):
                psm.package_bundle(
                    voice_id=VOICE,
                    source_dir=source2,
                    split_dir=split2,
                    out_dir=base / "out-dir",
                    version="1.0.0",
                )
            # Nested symlink inside espeak-ng-data.
            source3 = self._source_dir(base / "nested")
            (source3 / "espeak-ng-data" / "leak").symlink_to(secret)
            split3 = make_bundle(base / "split-nested")
            with self.assertRaises(ValueError):
                psm.package_bundle(
                    voice_id=VOICE,
                    source_dir=source3,
                    split_dir=split3,
                    out_dir=base / "out-nested",
                    version="1.0.0",
                )
            for out in ("out-file", "out-dir", "out-nested"):
                out_dir = base / out
                if out_dir.exists():
                    for archive in out_dir.glob("*.tar.gz"):
                        self.assertNotIn(b"HOST-SECRET-CONTENT", archive.read_bytes())

    def test_package_missing_inputs_and_invalid_names(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            source = self._source_dir(base)
            (source / "tokens.txt").unlink()
            split = make_bundle(base / "split")
            with self.assertRaises(FileNotFoundError):
                psm.package_bundle(
                    voice_id=VOICE,
                    source_dir=source,
                    split_dir=split,
                    out_dir=base / "out",
                    version="1.0.0",
                )
            source = self._source_dir(base / "s2")
            with self.assertRaises(ValueError):
                psm.package_bundle(
                    voice_id=VOICE,
                    source_dir=source,
                    split_dir=split,
                    out_dir=base / "out",
                    version="v1",
                )


class PackageSetTests(unittest.TestCase):
    def _write_tar(self, archive: Path, members: dict[str, bytes]) -> None:
        archive.parent.mkdir(parents=True, exist_ok=True)
        with tarfile.open(archive, "w:bz2") as tar:
            for name, data in members.items():
                info = tarfile.TarInfo(name=name)
                info.size = len(data)
                info.mode = 0o644
                info.mtime = 0
                tar.addfile(info, io.BytesIO(data))

    def _fixture(self, base: Path, *, write_sources: bool = True):
        sources_root = base / "sources"
        archives_root = base / "archives"
        splits_root = base / "splits"
        artifacts = []
        for voice in psm.PIPER_STREAMING_VOICES:
            config = quality_config()
            config_bytes = (json.dumps(config) + "\n").encode("utf-8")
            onnx_bytes = f"SOURCE-ONNX-{voice}".encode("utf-8")
            tokens = b"0 _\n"
            phontab = b"\x00\x01\x02"
            archive = archives_root / f"vits-piper-{voice}.tar.bz2"
            prefix = f"vits-piper-{voice}"
            self._write_tar(
                archive,
                {
                    f"{prefix}/{voice}.onnx": onnx_bytes,
                    f"{prefix}/{voice}.onnx.json": config_bytes,
                    f"{prefix}/tokens.txt": tokens,
                    f"{prefix}/espeak-ng-data/phontab": phontab,
                },
            )
            pin_sha = psm.sha256_file(archive)
            pin_size = archive.stat().st_size
            artifacts.append(
                {
                    "id": voice,
                    "sha256": pin_sha,
                    "size": pin_size,
                    "url": f"https://example.invalid/vits-piper-{voice}.tar.bz2",
                }
            )
            if write_sources:
                src = sources_root / voice / prefix
                src.mkdir(parents=True)
                (src / f"{voice}.onnx").write_bytes(onnx_bytes)
                (src / f"{voice}.onnx.json").write_bytes(config_bytes)
                (src / "tokens.txt").write_bytes(tokens)
                (src / "espeak-ng-data").mkdir()
                (src / "espeak-ng-data" / "phontab").write_bytes(phontab)
                source_onnx = psm.file_record(src / f"{voice}.onnx", f"{voice}.onnx")
                source_config = psm.file_record(src / f"{voice}.onnx.json", f"{voice}.onnx.json")
            else:
                source_onnx = {
                    "file": f"{voice}.onnx",
                    "sha256": hashlib.sha256(onnx_bytes).hexdigest(),
                    "size": len(onnx_bytes),
                }
                source_config = {
                    "file": f"{voice}.onnx.json",
                    "sha256": hashlib.sha256(config_bytes).hexdigest(),
                    "size": len(config_bytes),
                }
            split = splits_root / voice
            split.mkdir(parents=True)
            (split / "encoder.onnx").write_bytes(f"ENC-{voice}".encode())
            (split / "decoder.onnx").write_bytes(f"DEC-{voice}".encode())
            meta = psm.build_split_meta(
                identity=psm.voice_identity(Path(f"{voice}.onnx"), config),
                source_onnx=source_onnx,
                source_config=source_config,
                encoder=psm.file_record(split / "encoder.onnx", "encoder.onnx"),
                decoder=psm.file_record(split / "decoder.onnx", "decoder.onnx"),
                graph=graph_stub(),
                source_archive_sha256=pin_sha,
            )
            meta["streaming"]["context_frames_required"] = 10
            meta["streaming"]["context_probe"] = [
                {"context_frames": 10, "max_abs_diff": 4e-7, "rms_diff": 1e-7, "drift_samples": 0}
            ]
            meta["qualification"] = {
                "status": "pass",
                "criteria": {"long_total_rtf_target_ratio": 1.15},
                "checks": qualified_checks(),
                "failed": [],
                "timing": {"short": {"baseline": {"p95_ms": 50.0}}},
                "environment": {"host": "run-a"},
            }
            (split / "split.json").write_text(
                json.dumps(meta, indent=2) + "\n", encoding="utf-8"
            )
        lock = {
            "schema_version": 1,
            "entries": [
                {
                    "id": "piper-models",
                    "kind": "models",
                    "expected_artifacts": artifacts,
                }
            ],
        }
        lock_path = base / "upstreams.lock.json"
        lock_path.write_text(json.dumps(lock, indent=2) + "\n", encoding="utf-8")
        return lock_path, sources_root, archives_root, splits_root

    def test_package_set_from_sources_and_splits_emits_manifest(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, sources, _archives, splits = self._fixture(base)
            out = base / "out"
            summary = psm.package_set(
                lock_path=lock,
                out_dir=out,
                sources_dir=sources,
                splits_dir=splits,
            )
            manifest_path = out / psm.PIPER_STREAMING_MANIFEST_NAME
            self.assertEqual(summary["manifest"], str(manifest_path.resolve()))
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
            self.assertEqual(manifest["schema_version"], 1)
            self.assertEqual(manifest["engine"], "piper-streaming")
            self.assertEqual(manifest["recipe"], "split-streaming-bundle-v1")
            expected_ids = sorted(
                psm.asset_slug(voice) for voice in psm.PIPER_STREAMING_VOICES
            )
            self.assertEqual([a["id"] for a in manifest["assets"]], expected_ids)
            self.assertEqual(len(summary["assets"]), 5)
            for asset in manifest["assets"]:
                voice = next(
                    v for v in psm.PIPER_STREAMING_VOICES if psm.asset_slug(v) == asset["id"]
                )
                self.assertEqual(asset["asset_version"], "1.0.0")
                self.assertEqual(
                    asset["archive"], f"piper-streaming-{voice}-1.0.0.tar.gz"
                )
                archive = out / asset["archive"]
                self.assertEqual(psm.sha256_file(archive), asset["sha256"])
                self.assertEqual(archive.stat().st_size, asset["size"])
                self.assertEqual(psm.verify_archive(archive, require_pass=True), [])
                with tarfile.open(archive, "r:gz") as tar:
                    raw = tar.extractfile(
                        f"piper-streaming-{voice}/split.json"
                    ).read()
                meta = json.loads(raw)
                qual = meta["qualification"]
                self.assertNotIn("timing", qual)
                self.assertNotIn("environment", qual)
                self.assertNotIn("reduction_ratio", qual["checks"]["long_first_pcm"])
                self.assertNotIn("reduction_ratio", qual["checks"]["medium_first_pcm"])
                self.assertNotIn("regression_ms", qual["checks"]["short_first_pcm"])
                self.assertNotIn("ratio_p50", qual["checks"]["long_total_rtf"])
                self.assertNotIn("ratio_p95", qual["checks"]["long_total_rtf"])
                self.assertTrue(qual["checks"]["long_first_pcm"]["pass"])

    def test_package_set_timing_changes_do_not_change_archives(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, sources, _archives, splits = self._fixture(base)
            out1 = base / "out1"
            out2 = base / "out2"
            psm.package_set(
                lock_path=lock, out_dir=out1, sources_dir=sources, splits_dir=splits
            )
            manifest1 = (out1 / psm.PIPER_STREAMING_MANIFEST_NAME).read_text(encoding="utf-8")
            for voice in psm.PIPER_STREAMING_VOICES:
                path = splits / voice / "split.json"
                meta = json.loads(path.read_text(encoding="utf-8"))
                meta["qualification"]["timing"]["short"]["baseline"]["p95_ms"] = 99.0
                meta["qualification"]["environment"]["host"] = "run-b"
                meta["qualification"]["checks"]["long_first_pcm"]["reduction_ratio"] = 0.42
                meta["qualification"]["checks"]["medium_first_pcm"]["reduction_ratio"] = 0.31
                meta["qualification"]["checks"]["short_first_pcm"]["regression_ms"] = 1.0
                meta["qualification"]["checks"]["long_total_rtf"]["ratio_p50"] = 1.04
                meta["qualification"]["checks"]["long_total_rtf"]["ratio_p95"] = 1.30
                path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
            psm.package_set(
                lock_path=lock, out_dir=out2, sources_dir=sources, splits_dir=splits
            )
            manifest2 = (out2 / psm.PIPER_STREAMING_MANIFEST_NAME).read_text(encoding="utf-8")
            self.assertEqual(manifest1, manifest2)
            for voice in psm.PIPER_STREAMING_VOICES:
                name = psm.asset_archive_name(voice, "1.0.0")
                self.assertEqual(
                    psm.sha256_file(out1 / name), psm.sha256_file(out2 / name)
                )

    def test_package_set_from_archives_verifies_lock_pins(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, _sources, archives, splits = self._fixture(base, write_sources=False)
            out = base / "out"
            summary = psm.package_set(
                lock_path=lock, out_dir=out, archives_dir=archives, splits_dir=splits
            )
            self.assertEqual(len(summary["assets"]), 5)
            # Tamper with one upstream archive; the pinned size/sha must reject it.
            bad = archives / f"vits-piper-{psm.PIPER_STREAMING_VOICES[0]}.tar.bz2"
            with bad.open("ab") as handle:
                handle.write(b"tamper")
            out2 = base / "out2"
            with self.assertRaises(ValueError):
                psm.package_set(
                    lock_path=lock, out_dir=out2, archives_dir=archives, splits_dir=splits
                )

    def test_archive_extraction_rejects_unsafe_members(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            archive = base / "evil.tar.bz2"
            self._write_tar(archive, {"../evil": b"x"})
            pin = {"sha256": psm.sha256_file(archive), "size": archive.stat().st_size}
            with self.assertRaises(ValueError):
                psm._safe_extract_upstream_archive(archive, base / "extract", pin)
            link_archive = base / "link.tar.bz2"
            with tarfile.open(link_archive, "w:bz2") as tar:
                info = tarfile.TarInfo(name="vits-piper-x/link")
                info.type = tarfile.SYMTYPE
                info.linkname = "/etc/passwd"
                tar.addfile(info)
            pin = {
                "sha256": psm.sha256_file(link_archive),
                "size": link_archive.stat().st_size,
            }
            with self.assertRaises(ValueError):
                psm._safe_extract_upstream_archive(
                    link_archive, base / "extract-link", pin
                )
            # Duplicate members must be rejected deterministically.
            dup_archive = base / "dup.tar.bz2"
            with tarfile.open(dup_archive, "w:bz2") as tar:
                for data in (b"1", b"2"):
                    info = tarfile.TarInfo(name="a")
                    info.size = len(data)
                    tar.addfile(info, io.BytesIO(data))
            pin = {
                "sha256": psm.sha256_file(dup_archive),
                "size": dup_archive.stat().st_size,
            }
            with self.assertRaises(ValueError):
                psm._safe_extract_upstream_archive(
                    dup_archive, base / "extract-ok", pin
                )

    def test_verify_archive_rejects_links_and_foreign_root(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            source = PackageTests()._source_dir(base)
            split = make_bundle(base / "split")
            record = psm.package_bundle(
                voice_id=VOICE,
                source_dir=source,
                split_dir=split,
                out_dir=base / "out",
                version="1.0.0",
            )
            original = Path(record["archive"])
            bad_root = base / "piper-streaming-other-1.0.0.tar.gz"
            with tarfile.open(bad_root, "w:gz") as tar:
                info = tarfile.TarInfo(name="evil")
                info.size = 1
                tar.addfile(info, io.BytesIO(b"x"))
            errors = psm.verify_archive(bad_root, require_pass=True)
            self.assertTrue(any("outside expected root" in e for e in errors), errors)
            link_dir = base / "link"
            link_dir.mkdir()
            link_archive = link_dir / f"piper-streaming-{VOICE}-1.0.0.tar.gz"
            root = f"piper-streaming-{VOICE}"
            with tarfile.open(link_archive, "w:gz") as tar:
                info = tarfile.TarInfo(name=f"{root}/encoder.onnx")
                info.type = tarfile.SYMTYPE
                info.linkname = "/etc/passwd"
                tar.addfile(info)
            errors = psm.verify_archive(link_archive, require_pass=True)
            self.assertTrue(any("must not be a link" in e for e in errors), errors)
            # sanity: original is still valid
            self.assertEqual(psm.verify_archive(original, require_pass=True), [])

    def test_package_set_rejects_unqualified_or_mismatched_split(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, sources, _archives, splits = self._fixture(base)
            victim = psm.PIPER_STREAMING_VOICES[0]
            path = splits / victim / "split.json"
            original = path.read_text(encoding="utf-8")
            meta = json.loads(original)
            meta["qualification"]["status"] = "pending"
            path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                psm.package_set(
                    lock_path=lock,
                    out_dir=base / "out-pending",
                    sources_dir=sources,
                    splits_dir=splits,
                )
            meta["qualification"]["status"] = "pass"
            meta["source"]["upstream_archive_sha256"] = "f" * 64
            path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
            with self.assertRaises(ValueError):
                psm.package_set(
                    lock_path=lock,
                    out_dir=base / "out-pin",
                    sources_dir=sources,
                    splits_dir=splits,
                )

    def test_load_pins_requires_all_five_models(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, _sources, _archives, _splits = self._fixture(base)
            doc = json.loads(lock.read_text(encoding="utf-8"))
            doc["entries"][0]["expected_artifacts"].pop()
            lock.write_text(json.dumps(doc), encoding="utf-8")
            with self.assertRaises(ValueError):
                psm.load_piper_model_pins(lock)



class EvidenceQualificationTests(unittest.TestCase):
    """Offline tests for recorded reference-host qualification evidence."""

    REPO_ROOT = Path(__file__).resolve().parent.parent
    EVIDENCE_DIR = (
        REPO_ROOT / "contrib" / "build" / "piper-streaming" / "qualification" / "r5"
    )

    def _base_meta(
        self,
        voice: str = VOICE,
        *,
        config: dict | None = None,
    ) -> dict:
        if config is None:
            config = quality_config()
        return psm.build_split_meta(
            identity=psm.voice_identity(Path(f"{voice}.onnx"), config),
            source_onnx={"file": f"{voice}.onnx", "sha256": SHA_A, "size": 123},
            source_config={
                "file": f"{voice}.onnx.json",
                "sha256": SHA_B,
                "size": 456,
            },
            encoder={"file": "encoder.onnx", "sha256": "c" * 64, "size": 10},
            decoder={"file": "decoder.onnx", "sha256": "d" * 64, "size": 11},
            graph=graph_stub(),
            source_archive_sha256="e" * 64,
        )

    def _pin(self, meta: dict) -> dict:
        return {"sha256": meta["source"]["upstream_archive_sha256"]}

    def _evidence(self, meta: dict, voice: str = VOICE) -> dict:
        language = meta["source"]["language_code"][:2].lower()
        probe = [
            {
                "context_frames": 8,
                "max_abs_diff": 0.002,
                "rms_diff": 0.0001,
                "drift_samples": 0,
            },
            {
                "context_frames": 10,
                "max_abs_diff": 4e-7,
                "rms_diff": 1e-7,
                "drift_samples": 0,
            },
            {
                "context_frames": 12,
                "max_abs_diff": 4e-7,
                "rms_diff": 1e-7,
                "drift_samples": 0,
            },
        ]
        scheduler = meta["streaming"]["scheduler"]
        ev_scheduler = {
            "name": scheduler["name"],
            "context_frames": meta["streaming"]["context_frames"],
        }
        for key, value in scheduler.items():
            if key != "name":
                ev_scheduler[key] = value
        seam = {
            "short": (1.1, 1.2),
            "medium": (1.5, 1.6),
            "long": (1.2, 1.4),
        }
        graph_diffs = {"short": 1e-6, "medium": 2e-6, "long": 3e-6}
        phrases = []
        for index, label in enumerate(("short", "medium", "long")):
            diff = graph_diffs[label]
            d2, step = seam[label]
            phrases.append(
                {
                    "label": label,
                    "language": language,
                    "text": psm.PHRASES[language][label],
                    "phoneme_count": 10 + index,
                    "phoneme_ids_sha256": hashlib.sha256(
                        f"{voice}:{label}".encode("utf-8")
                    ).hexdigest(),
                    "frames": 100 + index,
                    "samples": (100 + index) * 256,
                    "expected_samples": (100 + index) * 256,
                    "window_count": 2 + index,
                    "full_vs_split_decoder": {
                        "max_abs_diff": diff,
                        "rms_diff": diff / 2,
                        "drift_samples": 0,
                    },
                    "windowed_vs_full_decoder": {
                        "max_abs_diff": diff,
                        "rms_diff": diff / 2,
                        "drift_samples": 0,
                    },
                    "windowed_vs_full_graph": {
                        "max_abs_diff": diff,
                        "rms_diff": diff / 2,
                        "drift_samples": 0,
                    },
                    "seam": {
                        "len_chunked": (100 + index) * 256,
                        "len_ref": (100 + index) * 256,
                        "len_delta_samples": 0,
                        "seam_count": 1,
                        "seam_d2_max_ratio": d2,
                        "seam_step_max_ratio": step,
                    },
                }
            )
        # Baseline -> split timing (first PCM p95 ms and total RTF p50/p95).
        specs = {
            "short": (20.0, 21.0, 0.2, 0.25, 0.22, 0.27),
            "medium": (25.0, 17.0, 0.3, 0.36, 0.33, 0.39),
            "long": (30.0, 15.0, 0.25, 0.3, 0.275, 0.33),
        }
        timing = {}
        for label, (b_first, s_first, b_p50, s_p50, b_p95, s_p95) in specs.items():
            timing[label] = {
                "baseline": {
                    "first_pcm_ms": {"p50": b_first, "p95": b_first},
                    "total_ms": {"p50": b_first, "p95": b_first},
                    "duration_s": {"p50": 1.0, "p95": 1.0},
                    "rtf": {"p50": b_p50, "p95": b_p95},
                    "samples": {"p50": 1, "p95": 1},
                },
                "split": {
                    "first_pcm_ms": {"p50": s_first, "p95": s_first},
                    "total_ms": {"p50": s_first, "p95": s_first},
                    "duration_s": {"p50": 1.0, "p95": 1.0},
                    "rtf": {"p50": s_p50, "p95": s_p95},
                    "samples": {"p50": 1, "p95": 1},
                },
                "baseline_runs": [b_first] * 7,
                "split_runs": [s_first] * 7,
            }
        long_base_first = timing["long"]["baseline"]["first_pcm_ms"]["p95"]
        long_split_first = timing["long"]["split"]["first_pcm_ms"]["p95"]
        medium_base_first = timing["medium"]["baseline"]["first_pcm_ms"]["p95"]
        medium_split_first = timing["medium"]["split"]["first_pcm_ms"]["p95"]
        short_base_first = timing["short"]["baseline"]["first_pcm_ms"]["p95"]
        short_split_first = timing["short"]["split"]["first_pcm_ms"]["p95"]
        long_base_rtf = timing["long"]["baseline"]["rtf"]["p50"]
        long_split_rtf = timing["long"]["split"]["rtf"]["p50"]
        long_base_rtf_p95 = timing["long"]["baseline"]["rtf"]["p95"]
        long_split_rtf_p95 = timing["long"]["split"]["rtf"]["p95"]
        short_base_rtf = timing["short"]["baseline"]["rtf"]["p50"]
        short_split_rtf = timing["short"]["split"]["rtf"]["p50"]
        required = 10
        metrics = {
            "receptive_field": {
                "required_context_frames": required,
                "context_budget_frames": meta["streaming"]["context_frames"],
                "max_abs_diff_at_context": probe[-1]["max_abs_diff"],
            },
            "roundtrip": {
                "max_abs_diff": max(graph_diffs.values()),
                "max_abs_drift_samples": 0,
                "seam_d2_max_ratio": max(v[0] for v in seam.values()),
                "seam_step_max_ratio": max(v[1] for v in seam.values()),
            },
            "medium": {
                "first_pcm_p95_reduction_ratio": (
                    1.0 - medium_split_first / medium_base_first
                    if medium_base_first
                    else 0.0
                ),
            },
            "long": {
                "first_pcm_p95_reduction_ratio": (
                    1.0 - long_split_first / long_base_first
                    if long_base_first
                    else 0.0
                ),
                "total_rtf_ratio_p50": (
                    long_split_rtf / long_base_rtf
                    if long_base_rtf
                    else float("nan")
                ),
                "total_rtf_ratio_p95": (
                    long_split_rtf_p95 / long_base_rtf_p95
                    if long_base_rtf_p95
                    else float("nan")
                ),
            },
            "short": {
                "first_pcm_p95_regression_ms": short_split_first - short_base_first,
                "total_rtf_ratio_p50_diagnostic": (
                    short_split_rtf / short_base_rtf
                    if short_base_rtf
                    else float("nan")
                ),
            },
        }
        hop = meta["model"]["hop_length"]
        evaluation = psm.evaluate_criteria(
            metrics, duration_tolerance_samples=hop, criteria=psm.CRITERIA
        )
        return {
            "schema_version": 1,
            "status": evaluation["status"],
            "bundle": {
                "path": "/tmp/fixture-split",
                "voice": voice,
                "quality": meta["source"]["quality"],
                "encoder_sha256": meta["assets"]["encoder"]["sha256"],
                "decoder_sha256": meta["assets"]["decoder"]["sha256"],
            },
            "source": copy.deepcopy(meta["source"]),
            "environment": {
                "python": "3.13.5",
                "onnx": "1.24.0",
                "onnxruntime": "1.24.4",
                "numpy": "2.5.5",
                "threads": 4,
                "cpu_count": 16,
            },
            "streaming": {
                "context_frames": meta["streaming"]["context_frames"],
                "context_frames_required": required,
                "context_probe_tolerance": meta["streaming"][
                    "context_probe_tolerance"
                ],
                "context_probe": probe,
                "scheduler": ev_scheduler,
            },
            "roundtrip": {
                "max_abs_diff": max(graph_diffs.values()),
                "max_abs_drift_samples": 0,
                "seam_d2_max_ratio": max(v[0] for v in seam.values()),
                "seam_step_max_ratio": max(v[1] for v in seam.values()),
                "duration_tolerance_samples": hop,
            },
            "phrases": phrases,
            "timing": timing,
            "metrics": metrics,
            "criteria": evaluation["criteria"],
            "checks": evaluation["checks"],
            "failed": evaluation["failed"],
        }

    def _apply(self, meta: dict, evidence: dict, voice: str = VOICE) -> dict:
        return psm.apply_qualification_evidence(
            meta, evidence, voice=voice, pin=self._pin(meta)
        )

    def _reject(self, mutate, needle: str | None = None) -> None:
        meta = self._base_meta()
        evidence = self._evidence(meta)
        mutate(meta, evidence)
        with self.assertRaises(ValueError) as raised:
            self._apply(meta, evidence)
        message = str(raised.exception)
        self.assertIn(VOICE, message)
        if needle:
            self.assertIn(needle, message)

    def test_apply_evidence_preserves_order_and_float_text(self):
        meta = self._base_meta()
        evidence = self._evidence(meta)
        applied = self._apply(meta, evidence)
        self.assertEqual(
            list(applied["streaming"]),
            [
                "context_frames",
                "context_frames_required",
                "context_probe_tolerance",
                "context_probe",
                "scheduler",
            ],
        )
        self.assertEqual(applied["streaming"]["context_frames_required"], 10)
        self.assertEqual(applied["streaming"]["context_probe"], evidence["streaming"]["context_probe"])
        self.assertEqual(
            list(applied["qualification"]),
            [
                "status",
                "failed",
                "criteria",
                "checks",
                "roundtrip",
                "phrases",
                "timing",
                "environment",
            ],
        )
        self.assertEqual(
            list(applied["qualification"]["timing"]), ["short", "medium", "long"]
        )
        self.assertEqual(
            list(applied["qualification"]["timing"]["long"]), ["baseline", "split"]
        )
        self.assertEqual(
            list(applied["qualification"]["phrases"][0]),
            [
                "label",
                "language",
                "text",
                "phoneme_count",
                "phoneme_ids_sha256",
                "frames",
                "samples",
                "window_count",
                "windowed_vs_full_graph",
                "seam",
            ],
        )
        self.assertNotIn("expected_samples", applied["qualification"]["phrases"][0])
        self.assertEqual(
            applied["qualification"]["timing"]["long"]["split"]["first_pcm_ms"]["p95"],
            evidence["timing"]["long"]["split"]["first_pcm_ms"]["p95"],
        )
        self.assertEqual(
            applied["qualification"]["checks"], evidence["checks"]
        )
        self.assertEqual(applied["qualification"]["roundtrip"], evidence["roundtrip"])

    def test_apply_evidence_negative_bindings(self):
        mutations = [
            ("schema int", lambda m, e: e.__setitem__("schema_version", True)),
            ("schema value", lambda m, e: e.__setitem__("schema_version", 2)),
            ("status pending", lambda m, e: e.__setitem__("status", "pending")),
            ("status fail", lambda m, e: e.__setitem__("status", "fail")),
            ("failed non-empty", lambda m, e: e.__setitem__("failed", ["x"])),
            ("voice mismatch", lambda m, e: e["bundle"].__setitem__("voice", "other")),
            ("quality mismatch", lambda m, e: e["bundle"].__setitem__("quality", "low")),
            (
                "source onnx sha",
                lambda m, e: e["source"]["onnx"].__setitem__("sha256", "f" * 64),
            ),
            (
                "source config sha",
                lambda m, e: e["source"]["config"].__setitem__("sha256", "f" * 64),
            ),
            (
                "source archive sha",
                lambda m, e: e["source"].__setitem__(
                    "upstream_archive_sha256", "f" * 64
                ),
            ),
            (
                "source extra key",
                lambda m, e: e["source"].__setitem__("extra", "unexpected"),
            ),
            (
                "bundle encoder sha",
                lambda m, e: e["bundle"].__setitem__("encoder_sha256", "f" * 64),
            ),
            (
                "bundle decoder sha",
                lambda m, e: e["bundle"].__setitem__("decoder_sha256", "f" * 64),
            ),
            (
                "context frames",
                lambda m, e: e["streaming"].__setitem__("context_frames", 11),
            ),
            (
                "context tolerance",
                lambda m, e: e["streaming"].__setitem__(
                    "context_probe_tolerance", 1e-4
                ),
            ),
            (
                "scheduler value",
                lambda m, e: e["streaming"]["scheduler"].__setitem__(
                    "first_chunk_frames", 64
                ),
            ),
            (
                "scheduler missing context",
                lambda m, e: e["streaming"]["scheduler"].pop("context_frames"),
            ),
            (
                "scheduler context mismatch",
                lambda m, e: e["streaming"]["scheduler"].__setitem__(
                    "context_frames", 11
                ),
            ),
            (
                "scheduler extra key",
                lambda m, e: e["streaming"]["scheduler"].__setitem__("extra", 1),
            ),
            (
                "required above budget",
                lambda m, e: e["streaming"].__setitem__("context_frames_required", 13),
            ),
            (
                "required not backed",
                lambda m, e: e["streaming"].__setitem__("context_frames_required", 9),
            ),
            (
                "required diff above tolerance",
                lambda m, e: e["streaming"]["context_probe"][1].__setitem__(
                    "max_abs_diff", 1e-4
                ),
            ),
            (
                "required drift",
                lambda m, e: e["streaming"]["context_probe"][1].__setitem__(
                    "drift_samples", 1
                ),
            ),
            (
                "probe missing context budget",
                lambda m, e: e["streaming"].__setitem__(
                    "context_probe", e["streaming"]["context_probe"][:2]
                ),
            ),
            (
                "probe empty",
                lambda m, e: e["streaming"].__setitem__("context_probe", []),
            ),
            (
                "phrase label order",
                lambda m, e: e["phrases"][0].__setitem__("label", "medium"),
            ),
            (
                "phrase language",
                lambda m, e: e["phrases"][0].__setitem__("language", "de"),
            ),
            (
                "phrase text",
                lambda m, e: e["phrases"][0].__setitem__("text", "wrong"),
            ),
            (
                "phrase phoneme hash",
                lambda m, e: e["phrases"][0].__setitem__(
                    "phoneme_ids_sha256", "not-a-hash"
                ),
            ),
            (
                "phrase extra fields",
                lambda m, e: e["phrases"].pop(),
            ),
            (
                "roundtrip summary",
                lambda m, e: e["roundtrip"].__setitem__("max_abs_diff", 1.0),
            ),
            (
                "environment type",
                lambda m, e: e.__setitem__("environment", []),
            ),
            (
                "criteria weakened",
                lambda m, e: e["criteria"].__setitem__("long_total_rtf_ratio_max", 9.0),
            ),
            (
                "criteria extra key",
                lambda m, e: e["criteria"].__setitem__("extra", 1),
            ),
            (
                "metrics inconsistent timing",
                lambda m, e: e["timing"]["long"]["split"]["first_pcm_ms"].__setitem__(
                    "p95", 16.0
                ),
            ),
            (
                "metrics tampered",
                lambda m, e: e["metrics"]["long"].__setitem__(
                    "first_pcm_p95_reduction_ratio", 0.99
                ),
            ),
            (
                "check pass false",
                lambda m, e: e["checks"]["long_first_pcm"].__setitem__("pass", False),
            ),
            (
                "check missing",
                lambda m, e: e["checks"].pop("roundtrip"),
            ),
            (
                "checks contradicted",
                lambda m, e: e["checks"]["long_first_pcm"].__setitem__(
                    "reduction_ratio", 0.44
                ),
            ),
            (
                "timing missing stat",
                lambda m, e: e["timing"]["long"]["split"]["first_pcm_ms"].pop("p95"),
            ),
            (
                "evidence not object",
                lambda m, e: e.clear(),
            ),
        ]
        for name, mutate in mutations:
            with self.subTest(name=name):
                self._reject(mutate)

    def test_apply_evidence_rejects_non_object_and_wrong_pin(self):
        meta = self._base_meta()
        evidence = self._evidence(meta)
        with self.assertRaises(ValueError) as raised:
            psm.apply_qualification_evidence(meta, [], voice=VOICE, pin=self._pin(meta))
        self.assertIn(VOICE, str(raised.exception))
        with self.assertRaises(ValueError) as raised:
            psm.apply_qualification_evidence(
                meta, evidence, voice=VOICE, pin={"sha256": "f" * 64}
            )
        self.assertIn(VOICE, str(raised.exception))
        with self.assertRaises(ValueError) as raised:
            psm.apply_qualification_evidence(
                meta, evidence, voice=VOICE, pin={"size": 1}
            )
        self.assertIn(VOICE, str(raised.exception))

    def test_evidence_directory_validation(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            evidence_dir = base / "evidence"
            evidence_dir.mkdir()
            for voice in psm.PIPER_STREAMING_VOICES:
                psm.write_json(
                    evidence_dir / f"{voice}.qualification.json", {"placeholder": True}
                )
            psm.write_json(evidence_dir / "index.json", {"schema_version": 1})
            psm._validate_qualification_evidence_dir(evidence_dir)

            (evidence_dir / "index.json").unlink()
            psm._validate_qualification_evidence_dir(evidence_dir)

            missing_voice = psm.PIPER_STREAMING_VOICES[-1]
            (evidence_dir / f"{missing_voice}.qualification.json").unlink()
            with self.assertRaises(ValueError) as raised:
                psm._validate_qualification_evidence_dir(evidence_dir)
            self.assertIn(missing_voice, str(raised.exception))

            psm.write_json(
                evidence_dir / f"{missing_voice}.qualification.json", {"placeholder": True}
            )
            (evidence_dir / "notes.txt").write_text("extra\n", encoding="utf-8")
            with self.assertRaises(ValueError) as raised:
                psm._validate_qualification_evidence_dir(evidence_dir)
            self.assertIn("notes.txt", str(raised.exception))

            (evidence_dir / "notes.txt").unlink()
            bad_voice = psm.PIPER_STREAMING_VOICES[0]
            (evidence_dir / f"{bad_voice}.qualification.json").write_text(
                "{broken", encoding="utf-8"
            )
            with self.assertRaises(ValueError) as raised:
                psm._validate_qualification_evidence_dir(evidence_dir)
            self.assertIn(bad_voice, str(raised.exception))

            psm.write_json(
                evidence_dir / f"{bad_voice}.qualification.json", ["not", "object"]
            )
            with self.assertRaises(ValueError) as raised:
                psm._validate_qualification_evidence_dir(evidence_dir)
            self.assertIn(bad_voice, str(raised.exception))

            with self.assertRaises(FileNotFoundError):
                psm._validate_qualification_evidence_dir(base / "absent")

    def _fresh_split(
        self,
        out_dir: Path,
        voice: str,
        source_dir: Path,
        *,
        context_frames: int,
        source_archive_sha256: str,
    ) -> dict:
        out_dir.mkdir(parents=True, exist_ok=True)
        (out_dir / "encoder.onnx").write_bytes(f"ENC-{voice}".encode("utf-8"))
        (out_dir / "decoder.onnx").write_bytes(f"DEC-{voice}".encode("utf-8"))
        meta = psm.build_split_meta(
            identity=psm.voice_identity(
                source_dir / f"{voice}.onnx",
                psm.read_json(source_dir / f"{voice}.onnx.json"),
            ),
            source_onnx=psm.file_record(source_dir / f"{voice}.onnx", f"{voice}.onnx"),
            source_config=psm.file_record(
                source_dir / f"{voice}.onnx.json", f"{voice}.onnx.json"
            ),
            encoder=psm.file_record(out_dir / "encoder.onnx", "encoder.onnx"),
            decoder=psm.file_record(out_dir / "decoder.onnx", "decoder.onnx"),
            graph=graph_stub(),
            context_frames=context_frames,
            source_archive_sha256=source_archive_sha256,
        )
        psm.write_json(out_dir / "split.json", meta)
        return meta

    def _package_fixture(self, base: Path):
        lock, sources, archives, _splits = PackageSetTests()._fixture(base)
        pins = psm.load_piper_model_pins(lock)
        evidence_dir = base / "evidence"
        fresh_root = base / "fresh_fixture"
        evidence_by_voice = {}
        metas = {}
        for voice in psm.PIPER_STREAMING_VOICES:
            source_dir = psm.locate_source_dir(sources, voice)
            meta = self._fresh_split(
                fresh_root / voice,
                voice,
                source_dir,
                context_frames=psm.DEFAULT_CONTEXT_FRAMES,
                source_archive_sha256=pins[voice]["sha256"],
            )
            evidence = self._evidence(meta, voice)
            psm.write_json(evidence_dir / f"{voice}.qualification.json", evidence)
            metas[voice] = meta
            evidence_by_voice[voice] = evidence
        return lock, sources, archives, pins, evidence_dir, fresh_root, metas, evidence_by_voice

    def _fake_split_model(self, fresh_root: Path, calls: list):
        def fake(
            model_path: Path,
            config_path: Path,
            out_dir: Path,
            *,
            context_frames: int = psm.DEFAULT_CONTEXT_FRAMES,
            source_archive_sha256: str | None = None,
        ):
            voice = model_path.stem
            calls.append(voice)
            source_dir = model_path.parent
            self._fresh_split(
                out_dir,
                voice,
                source_dir,
                context_frames=context_frames,
                source_archive_sha256=source_archive_sha256,
            )

        return fake

    def test_evidence_mode_matches_splits_mode_byte_for_byte(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            (
                lock,
                sources,
                _archives,
                pins,
                evidence_dir,
                fresh_root,
                metas,
                evidence_by_voice,
            ) = self._package_fixture(base)
            psm.write_json(evidence_dir / "index.json", {"schema_version": 1})
            splits_root = base / "splits_equiv"
            for voice in psm.PIPER_STREAMING_VOICES:
                split_dir = splits_root / voice
                shutil.copytree(fresh_root / voice, split_dir)
                applied = psm.apply_qualification_evidence(
                    metas[voice],
                    evidence_by_voice[voice],
                    voice=voice,
                    pin=pins[voice],
                )
                psm.write_json(split_dir / "split.json", applied)
            out_splits = base / "out_splits"
            psm.package_set(
                lock_path=lock,
                out_dir=out_splits,
                sources_dir=sources,
                splits_dir=splits_root,
            )
            calls = []
            work_dir = base / "work_evidence"
            out_evidence = base / "out_evidence"
            with mock.patch.object(
                psm, "split_model", side_effect=self._fake_split_model(fresh_root, calls)
            ):
                summary = psm.package_set(
                    lock_path=lock,
                    out_dir=out_evidence,
                    sources_dir=sources,
                    qualification_evidence_dir=evidence_dir,
                    work_dir=work_dir,
                )
            self.assertEqual(calls, list(psm.PIPER_STREAMING_VOICES))
            self.assertEqual(len(summary["assets"]), 5)
            manifest_splits = (
                out_splits / psm.PIPER_STREAMING_MANIFEST_NAME
            ).read_bytes()
            manifest_evidence = (
                out_evidence / psm.PIPER_STREAMING_MANIFEST_NAME
            ).read_bytes()
            self.assertEqual(manifest_splits, manifest_evidence)
            for voice in psm.PIPER_STREAMING_VOICES:
                name = psm.asset_archive_name(voice, "1.0.0")
                left = out_splits / name
                right = out_evidence / name
                self.assertEqual(psm.sha256_file(left), psm.sha256_file(right))
                self.assertEqual(left.stat().st_size, right.stat().st_size)
                self.assertEqual(psm.verify_archive(right, require_pass=True), [])
                with tarfile.open(left, "r:gz") as tar:
                    left_split = tar.extractfile(
                        f"piper-streaming-{voice}/split.json"
                    ).read()
                with tarfile.open(right, "r:gz") as tar:
                    right_split = tar.extractfile(
                        f"piper-streaming-{voice}/split.json"
                    ).read()
                self.assertEqual(left_split, right_split)
                copied = work_dir / f"{voice}.qualification.json"
                self.assertEqual(
                    copied.read_bytes(),
                    (evidence_dir / f"{voice}.qualification.json").read_bytes(),
                )

    def test_evidence_mode_never_calls_live_qualification_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, _sources, archives, _pins, evidence_dir, fresh_root, _, _ = (
                self._package_fixture(base)
            )
            calls = []
            boom = AssertionError("live qualification path must not run")
            with mock.patch.object(
                psm, "split_model", side_effect=self._fake_split_model(fresh_root, calls)
            ), mock.patch.object(
                psm, "qualify_bundle", side_effect=boom
            ), mock.patch.object(
                psm, "require_runtime", side_effect=boom
            ), mock.patch.object(
                psm, "require_onnx", side_effect=boom
            ), mock.patch.object(
                psm, "_phonemize", side_effect=boom
            ), mock.patch.object(
                psm, "_split_and_qualify_for_set", side_effect=boom
            ), mock.patch.object(
                psm, "probe_receptive_field", side_effect=boom
            ):
                summary = psm.package_set(
                    lock_path=lock,
                    out_dir=base / "out",
                    archives_dir=archives,
                    qualification_evidence_dir=evidence_dir,
                    work_dir=base / "work",
                )
            self.assertEqual(len(summary["assets"]), 5)
            self.assertEqual(calls, list(psm.PIPER_STREAMING_VOICES))

    def test_package_set_rejects_evidence_and_splits_and_validates_early(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            lock, sources, _archives, splits = PackageSetTests()._fixture(base)
            with self.assertRaises(ValueError) as raised:
                psm.package_set(
                    lock_path=lock,
                    out_dir=base / "out",
                    sources_dir=sources,
                    splits_dir=splits,
                    qualification_evidence_dir=base / "evidence",
                )
            message = str(raised.exception)
            self.assertIn("splits_dir", message)
            self.assertIn("qualification_evidence_dir", message)

            evidence_dir = base / "evidence_missing_one"
            evidence_dir.mkdir()
            missing_voice = psm.PIPER_STREAMING_VOICES[-1]
            for voice in psm.PIPER_STREAMING_VOICES:
                if voice == missing_voice:
                    continue
                psm.write_json(
                    evidence_dir / f"{voice}.qualification.json", {"placeholder": True}
                )
            calls = []
            with mock.patch.object(
                psm, "split_model", side_effect=self._fake_split_model(base, calls)
            ):
                with self.assertRaises(ValueError) as raised:
                    psm.package_set(
                        lock_path=lock,
                        out_dir=base / "out_missing",
                        sources_dir=sources,
                        qualification_evidence_dir=evidence_dir,
                    )
            self.assertIn(missing_voice, str(raised.exception))
            self.assertEqual(calls, [])

            with self.assertRaises(FileNotFoundError):
                psm.package_set(
                    lock_path=lock,
                    out_dir=base / "out_absent",
                    sources_dir=sources,
                    qualification_evidence_dir=base / "absent",
                )

    def test_cli_flag_and_forwarding(self):
        args = psm.build_parser().parse_args(
            [
                "package-set",
                "--sources-dir",
                "sources",
                "--qualification-evidence",
                "evidence",
                "--out",
                "out",
                "--lock",
                "lock.json",
            ]
        )
        self.assertEqual(args.qualification_evidence, "evidence")
        with mock.patch.object(psm, "package_set", return_value={"ok": True}) as patched:
            with mock.patch("builtins.print"):
                rc = psm._cmd_package_set(args)
        self.assertEqual(rc, 0)
        kwargs = patched.call_args.kwargs
        self.assertEqual(kwargs["qualification_evidence_dir"], Path("evidence"))
        self.assertEqual(kwargs["splits_dir"], None)
        archive_args = psm.build_parser().parse_args(
            [
                "package-set",
                "--archives-dir",
                "archives",
                "--qualification-evidence",
                "evidence",
                "--out",
                "out",
                "--lock",
                "lock.json",
            ]
        )
        self.assertEqual(archive_args.qualification_evidence, "evidence")

    def _committed_evidence(self) -> tuple[dict, dict[str, dict]]:
        index = psm.read_json(self.EVIDENCE_DIR / "index.json")
        evidence = {}
        for voice in psm.PIPER_STREAMING_VOICES:
            evidence[voice] = psm.read_json(
                self.EVIDENCE_DIR / f"{voice}.qualification.json"
            )
        return index, evidence

    def test_committed_r5_evidence_index_and_bindings(self):
        index, evidence = self._committed_evidence()
        self.assertEqual(index["schema_version"], 1)
        self.assertEqual(index["engine"], "piper-streaming")
        self.assertEqual(index["run"], "r5")
        self.assertIn("reference_host", index)
        host = index["reference_host"]
        self.assertEqual(host["architecture"], "x86_64")
        self.assertIn("Debian", host["os"])
        self.assertEqual(host["python"], "3.13.5")
        self.assertEqual(host["onnx"], "1.24.0")
        self.assertEqual(host["onnxruntime"], "1.24.4")
        self.assertEqual(host["numpy"], "2.5.5")
        self.assertEqual(host["threads"], 4)
        self.assertIn("arm64", index["scope"])
        self.assertIn("unmeasured", index["scope"]["arm64"].lower())
        self.assertIn("x86_64", index["scope"]["timing"])

        lock = psm.read_json(self.REPO_ROOT / "plugins" / "upstreams.lock.json")
        entries = {entry["id"]: entry for entry in lock["entries"]}
        upstream_pins = {
            artifact["id"]: artifact
            for artifact in entries["piper-models"]["expected_artifacts"]
        }
        streaming_pins = {
            artifact["id"]: artifact
            for artifact in entries["piper-streaming-models"]["expected_artifacts"]
        }

        files = {item["voice"]: item for item in index["files"]}
        self.assertEqual(set(files), set(psm.PIPER_STREAMING_VOICES))
        for voice in psm.PIPER_STREAMING_VOICES:
            item = files[voice]
            path = self.EVIDENCE_DIR / item["file"]
            self.assertTrue(path.is_file())
            self.assertEqual(item["file"], f"{voice}.qualification.json")
            self.assertEqual(psm.sha256_file(path), item["sha256"])
            self.assertEqual(path.stat().st_size, item["size"])
            doc = evidence[voice]
            self.assertEqual(doc["schema_version"], 1)
            self.assertEqual(doc["status"], "pass")
            self.assertEqual(doc["failed"], [])
            self.assertEqual(set(doc["checks"]), set(psm.REQUIRED_QUALIFICATION_CHECKS))
            self.assertEqual(len(doc["checks"]), 6)
            for check in doc["checks"].values():
                self.assertIs(check["pass"], True)
            self.assertEqual(
                doc["criteria"],
                {
                    **psm.CRITERIA,
                    "duration_tolerance_samples": 256,
                    "context_budget_frames": 12,
                },
            )
            upstream = upstream_pins[voice]
            self.assertEqual(
                doc["source"]["upstream_archive_sha256"], upstream["sha256"]
            )
            self.assertEqual(
                doc["source"]["onnx"]["sha256"],
                index["voices"][
                    psm.PIPER_STREAMING_VOICES.index(voice)
                ]["source_onnx_sha256"],
            )

        voices_index = {item["voice"]: item for item in index["voices"]}
        self.assertEqual(set(voices_index), set(psm.PIPER_STREAMING_VOICES))
        for voice in psm.PIPER_STREAMING_VOICES:
            item = voices_index[voice]
            upstream = upstream_pins[voice]
            self.assertEqual(item["upstream_archive_sha256"], upstream["sha256"])
            self.assertEqual(item["upstream_archive_size"], upstream["size"])
            slug = psm.asset_slug(voice)
            streaming = streaming_pins[slug]
            self.assertEqual(item["expected_archive"], streaming["archive"])
            self.assertEqual(item["expected_archive_sha256"], streaming["sha256"])
            self.assertEqual(item["expected_archive_size"], streaming["size"])

        # Recompute internal consistency and bind committed evidence to synthetic
        # fresh metadata built from each evidence document (no models needed).
        for voice in psm.PIPER_STREAMING_VOICES:
            doc = evidence[voice]
            hop = doc["criteria"]["duration_tolerance_samples"]
            fresh_scheduler = dict(doc["streaming"]["scheduler"])
            fresh_scheduler.pop("context_frames", None)
            meta = psm.build_split_meta(
                identity=psm.voice_identity(Path(f"{voice}.onnx"), quality_config()),
                source_onnx=doc["source"]["onnx"],
                source_config=doc["source"]["config"],
                encoder={
                    "file": "encoder.onnx",
                    "sha256": doc["bundle"]["encoder_sha256"],
                    "size": 1,
                },
                decoder={
                    "file": "decoder.onnx",
                    "sha256": doc["bundle"]["decoder_sha256"],
                    "size": 1,
                },
                graph={**graph_stub(), "hop_length": hop},
                context_frames=psm.DEFAULT_CONTEXT_FRAMES,
                scheduler=fresh_scheduler,
                source_archive_sha256=doc["source"]["upstream_archive_sha256"],
            )
            meta["source"] = copy.deepcopy(doc["source"])
            applied = psm.apply_qualification_evidence(
                meta,
                doc,
                voice=voice,
                pin={"sha256": upstream_pins[voice]["sha256"]},
            )
            self.assertEqual(applied["qualification"]["status"], "pass")
            self.assertEqual(applied["qualification"]["failed"], [])

class OptionalOnnxTests(unittest.TestCase):
    """Exercise the real ONNX splitter when the optional deps are installed."""

    @classmethod
    def setUpClass(cls):
        try:
            import onnx  # type: ignore  # noqa: F401
            import numpy  # type: ignore  # noqa: F401
        except ImportError as exc:
            raise unittest.SkipTest(f"onnx/numpy unavailable: {exc}")

    def _tiny_model(self, onnx):
        from onnx import TensorProto, helper, numpy_helper
        import numpy as np

        rng = np.random.default_rng(0)
        channels = 16
        inits = [
            numpy_helper.from_array(
                rng.standard_normal((4, channels)).astype(np.float32), "w_in"
            ),
            numpy_helper.from_array(np.array([0], dtype=np.int64), "scale_idx"),
            numpy_helper.from_array(np.array([2], dtype=np.int64), "axes"),
            numpy_helper.from_array(
                rng.standard_normal((channels, channels, 1)).astype(np.float32),
                "dec.conv_pre.weight",
            ),
            numpy_helper.from_array(
                np.zeros((channels,), dtype=np.float32), "dec.conv_pre.bias"
            ),
        ]
        for i in range(3):
            inits.append(
                numpy_helper.from_array(
                    rng.standard_normal((channels, channels, 1)).astype(np.float32),
                    f"dec.up{i}.weight",
                )
            )
            inits.append(
                numpy_helper.from_array(
                    (np.ones((channels,), dtype=np.float32) / channels),
                    f"dec.up{i}.bias",
                )
            )
        nodes = [
            helper.make_node("Cast", ["input"], ["inp_f"], to=TensorProto.FLOAT),
            helper.make_node("MatMul", ["inp_f", "w_in"], ["x0"]),
            helper.make_node(
                "Cast", ["input_lengths"], ["len_f"], to=TensorProto.FLOAT
            ),
            helper.make_node("Mul", ["x0", "len_f"], ["x1"]),
            helper.make_node(
                "Gather", ["scales", "scale_idx"], ["scale0"], axis=0
            ),
            helper.make_node("Mul", ["x1", "scale0"], ["x2"]),
            helper.make_node(
                "Unsqueeze", ["x2", "axes"], ["/Mul_7_output_0"]
            ),
            helper.make_node(
                "Conv",
                ["/Mul_7_output_0", "dec.conv_pre.weight", "dec.conv_pre.bias"],
                ["conv_pre_out"],
                name="/dec/conv_pre/Conv",
            ),
            helper.make_node(
                "ConvTranspose",
                ["conv_pre_out", "dec.up0.weight", "dec.up0.bias"],
                ["up0"],
                strides=[8],
                name="/dec/upsample/0/ConvTranspose",
            ),
            helper.make_node(
                "ConvTranspose",
                ["up0", "dec.up1.weight", "dec.up1.bias"],
                ["up1"],
                strides=[8],
                name="/dec/upsample/1/ConvTranspose",
            ),
            helper.make_node(
                "ConvTranspose",
                ["up1", "dec.up2.weight", "dec.up2.bias"],
                ["output"],
                strides=[4],
                name="/dec/upsample/2/ConvTranspose",
            ),
        ]
        graph = helper.make_graph(
            nodes,
            "tiny_piper",
            [
                helper.make_tensor_value_info(
                    "input", TensorProto.INT64, [1, "phonemes"]
                ),
                helper.make_tensor_value_info(
                    "input_lengths", TensorProto.INT64, [1]
                ),
                helper.make_tensor_value_info("scales", TensorProto.FLOAT, [3]),
            ],
            [helper.make_tensor_value_info("output", TensorProto.FLOAT, [1, None, 1, None])],
            initializer=inits,
        )
        model = helper.make_model(
            graph,
            opset_imports=[helper.make_opsetid("", 17)],
            producer_name="test",
        )
        onnx.checker.check_model(model)
        return model

    def test_split_model_proto_and_inspect(self):
        import onnx  # type: ignore

        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            model = self._tiny_model(onnx)
            model_path = base / "en_US-test-low.onnx"
            config_path = base / "en_US-test-low.onnx.json"
            onnx.save(model, str(model_path))
            cfg = {
                "audio": {"sample_rate": 22050, "quality": "low"},
                "espeak": {"voice": "en-us"},
                "language": {"code": "en_US"},
            }
            config_path.write_text(json.dumps(cfg), encoding="utf-8")
            out = base / "split"
            meta = psm.split_model(
                model_path,
                config_path,
                out,
                source_archive_sha256=SHA_A,
            )
            self.assertEqual(meta["model"]["hop_length"], 256)
            self.assertEqual(meta["model"]["latent_channels"], 16)
            self.assertEqual(meta["model"]["sample_rate"], 22050)
            self.assertEqual(meta["source"]["quality"], "low")
            self.assertTrue((out / "encoder.onnx").is_file())
            self.assertTrue((out / "decoder.onnx").is_file())
            self.assertEqual(meta["assets"]["encoder"]["sha256"], psm.sha256_file(out / "encoder.onnx"))
            enc = onnx.load(str(out / "encoder.onnx"))
            dec = onnx.load(str(out / "decoder.onnx"))
            self.assertEqual([i.name for i in enc.graph.input], ["input", "input_lengths", "scales"])
            self.assertEqual([o.name for o in enc.graph.output], ["z"])
            self.assertEqual([i.name for i in dec.graph.input], ["z"])
            self.assertEqual([o.name for o in dec.graph.output], ["output"])
            self.assertTrue(all(n.op_type != "Conv" or "conv_pre" not in n.name for n in enc.graph.node))


if __name__ == "__main__":
    unittest.main()
