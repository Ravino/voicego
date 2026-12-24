#!/usr/bin/env python3
"""Offline tests for scripts/piper_streaming_models.py (stdlib only by default)."""
from __future__ import annotations

import gzip
import hashlib
import io
import json
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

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
