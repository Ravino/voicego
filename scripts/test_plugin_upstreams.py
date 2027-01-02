#!/usr/bin/env python3
"""Offline tests for scripts/plugin_upstreams.py (no network access)."""
from __future__ import annotations

import contextlib
import io
import json
import sys
import tempfile
import unittest
import urllib.error
from pathlib import Path
from unittest import mock

sys.dont_write_bytecode = True

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import vg_tmp  # noqa: E402

vg_tmp.configure()

import plugin_catalog_metadata as metadata  # noqa: E402
import plugin_upstreams as pu  # noqa: E402

SHA_A = "a" * 64
SHA_B = "b" * 64
COMMIT_A = "1" * 40
COMMIT_B = "2" * 40


def artifact(art_id: str, filename: str, sha256: str = SHA_A, size: int = 100) -> dict:
    return {
        "id": art_id,
        "url": f"https://github.com/Ravino/voicego-engine-piper/releases/download/voicepacks-v1/{filename}",
        "sha256": sha256,
        "size": size,
    }


def make_input(
    input_id: str,
    *,
    target: str = "source",
    repo: str = "espeak-ng/espeak-ng",
    commit: str = COMMIT_A,
    url: str = "https://github.com/espeak-ng/espeak-ng/archive/1111111111111111111111111111111111111111.tar.gz",
    sha256: object = SHA_A,
    size: object = 321,
    **overrides: object,
) -> dict:
    item = {
        "id": input_id,
        "repo": repo,
        "commit": commit,
        "target": target,
        "url": url,
        "sha256": sha256,
        "size": size,
    }
    item.update(overrides)
    return item


def make_entry(**overrides: object) -> dict:
    entry = {
        "id": "piper-voice-packs",
        "kind": "data",
        "repo": "Ravino/voicego-engine-piper",
        "ref": "voicepacks-v1",
        "source_url": "https://github.com/Ravino/voicego-engine-piper/releases/tag/voicepacks-v1",
        "license": "metadata only",
        "watched": "releases",
        "expected_artifacts": [],
        "build_recipe_id": "piper-model-release-v1",
        "notes": "test entry",
    }
    entry.update(overrides)
    return entry


def make_lock(*entries: dict) -> dict:
    return {
        "schema_version": 1,
        "entries": sorted(entries, key=lambda item: item["id"]),
    }


def make_engine_entry(**overrides: object) -> dict:
    entry = {
        "id": "granit-engine",
        "kind": "engine",
        "repo": "Ravino/voicego-engine-granit",
        "ref": "v0.1.0",
        "commit": COMMIT_A,
        "watched": "releases",
        "track_latest": True,
        "asset_watch": "all",
        "source_url": "https://github.com/Ravino/voicego-engine-granit/releases/tag/v0.1.0",
        "license": "MIT OR Apache-2.0",
        "build_recipe_id": "granit-engine-release-v1",
        "artifact_source": "upstream",
        "notes": "test engine entry",
        "engine": {
            "name": "granit",
            "version": "0.1.0",
            "c_abi": {"major": 1, "minor": 0},
            "header_sha256": SHA_A,
            "supported_arches": ["amd64", "arm64"],
            "min_glibc": "2.31",
        },
        "expected_artifacts": [
            {
                "id": "granit-engine-amd64",
                "arch": "amd64",
                "url": "https://github.com/Ravino/voicego-engine-granit/releases/download/v0.1.0/granit-tts-0.1.0-linux-amd64.tar.gz",
                "archive": "granit-tts-0.1.0-linux-amd64.tar.gz",
                "sha256": SHA_A,
                "size": 100,
            },
            {
                "id": "granit-engine-arm64",
                "arch": "arm64",
                "url": "https://github.com/Ravino/voicego-engine-granit/releases/download/v0.1.0/granit-tts-0.1.0-linux-arm64.tar.gz",
                "archive": "granit-tts-0.1.0-linux-arm64.tar.gz",
                "sha256": SHA_B,
                "size": 200,
            },
        ],
    }
    entry.update(overrides)
    return entry


def release_payload(tag: str, assets: list[dict] | None = None) -> dict:
    return {"tag_name": tag, "assets": assets or []}


def observed_asset(
    name: str,
    expected: dict,
    *,
    size: int | None = None,
    digest: str | None = None,
    url: str | None = None,
) -> dict:
    return {
        "name": name,
        "browser_download_url": expected["url"] if url is None else url,
        "size": expected["size"] if size is None else size,
        "digest": f"sha256:{expected['sha256']}" if digest is None else digest,
    }


def tag_ref_payload(sha: str, object_type: str = "commit") -> dict:
    return {"object": {"sha": sha, "type": object_type}}


class FakeFetcher:
    def __init__(self, routes: dict[str, object]):
        self.routes = routes
        self.calls: list[tuple[str, dict[str, str]]] = []

    def __call__(self, url: str, headers: dict[str, str]) -> object:
        self.calls.append((url, dict(headers)))
        if url not in self.routes:
            raise AssertionError(f"unexpected URL: {url}")
        value = self.routes[url]
        if isinstance(value, BaseException):
            raise value
        return value


class ValidateTests(unittest.TestCase):
    def test_engine_entry_validation(self) -> None:
        valid = pu.validate_lock(make_lock(make_engine_entry()))
        self.assertEqual(valid, [])
        mutations = {
            "missing engine": lambda e: e.pop("engine"),
            "engine inputs": lambda e: e.__setitem__("inputs", []),
            "needs pin": lambda e: e.__setitem__("needs_pin", True),
            "built source": lambda e: e.__setitem__("artifact_source", "built"),
            "tags watch": lambda e: e.__setitem__("watched", "tags"),
            "missing commit": lambda e: e.pop("commit"),
            "ref mismatch": lambda e: e.__setitem__("ref", "v0.2.0"),
            "source url mismatch": lambda e: e.__setitem__(
                "source_url", "https://github.com/Ravino/voicego-engine-granit/releases/tag/v0.2.0"
            ),
            "bad header sha": lambda e: e["engine"].__setitem__("header_sha256", "abc"),
            "bad abi major": lambda e: e["engine"]["c_abi"].__setitem__("major", 0),
            "bad min glibc": lambda e: e["engine"].__setitem__("min_glibc", "new"),
            "unknown engine field": lambda e: e["engine"].__setitem__("extra", 1),
            "arch mismatch": lambda e: e["engine"].__setitem__(
                "supported_arches", ["amd64", "arm64", "riscv64"]
            ),
            "missing arm64 artifact": lambda e: e["expected_artifacts"].pop(),
            "duplicate arch": lambda e: e["expected_artifacts"][1].__setitem__(
                "arch", "amd64"
            ),
            "url mismatch": lambda e: e["expected_artifacts"][0].__setitem__(
                "url", "https://github.com/Ravino/voicego-engine-granit/releases/download/v0.1.0/other.tar.gz"
            ),
            "needs pin artifact": lambda e: e["expected_artifacts"][0].__setitem__(
                "needs_pin", False
            ),
            "artifact arch on plugin": lambda e: e["expected_artifacts"][0].pop("arch"),
            "duplicate artifact id": lambda e: e["expected_artifacts"][1].__setitem__(
                "id", "granit-engine-amd64"
            ),
        }
        for label, mutate in mutations.items():
            entry = make_engine_entry()
            mutate(entry)
            with self.subTest(label=label):
                errors = pu.validate_lock(make_lock(entry))
                self.assertTrue(errors, label)

        plugin = make_entry(
            expected_artifacts=[artifact("a", "a.tar.gz")],
        )
        plugin["expected_artifacts"][0]["arch"] = "amd64"
        self.assertTrue(pu.validate_lock(make_lock(plugin)))

    def test_engine_sidecars_are_not_reported_as_added(self) -> None:
        entry = make_engine_entry()
        amd = entry["expected_artifacts"][0]
        arm = entry["expected_artifacts"][1]
        observed = [
            observed_asset(amd["archive"], amd),
            observed_asset(arm["archive"], arm),
            {
                "name": amd["archive"] + ".sha256",
                "browser_download_url": "https://github.com/x/amd.sha256",
                "size": 80,
            },
            {
                "name": "granit-tts-0.1.0-linux-amd64.manifest.json",
                "browser_download_url": "https://github.com/x/amd.manifest.json",
                "size": 500,
            },
            {
                "name": "granit-tts-0.1.0-linux-arm64.tar.gz.sha256",
                "browser_download_url": "https://github.com/x/arm.sha256",
                "size": 80,
            },
            {
                "name": "granit-tts-0.1.0-linux-arm64.manifest.json",
                "browser_download_url": "https://github.com/x/arm.manifest.json",
                "size": 500,
            },
            {
                "name": "granit-tts-0.1.1-linux-amd64.tar.gz",
                "browser_download_url": "https://github.com/x/new.tar.gz",
                "size": 10,
            },
        ]
        url = "https://api.github.com/repos/Ravino/voicego-engine-granit/releases/latest"
        ref_url = (
            "https://api.github.com/repos/Ravino/voicego-engine-granit/git/ref/tags/v0.1.0"
        )
        fetcher = FakeFetcher(
            {
                url: release_payload("v0.1.0", observed),
                ref_url: tag_ref_payload(COMMIT_A),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        result = report["entries"][0]
        self.assertTrue(result["changed"])
        self.assertEqual(result["assets_added"], ["granit-tts-0.1.1-linux-amd64.tar.gz"])
        self.assertEqual(result["assets_removed"], [])
        summary = pu.render_summary_md(report)
        self.assertIn("kind: engine", summary)
        self.assertIn("Engine bump checklist:", summary)
        clean = [
            observed_asset(amd["archive"], amd),
            observed_asset(arm["archive"], arm),
            observed[2],
            observed[3],
            observed[4],
            observed[5],
        ]
        clean_report = pu.watch_lock(
            make_lock(entry),
            fetcher=FakeFetcher(
                {
                    url: release_payload("v0.1.0", clean),
                    ref_url: tag_ref_payload(COMMIT_A),
                }
            ),
        )
        self.assertFalse(clean_report["changed"])
        self.assertEqual(clean_report["entries"][0]["assets_added"], [])

    def test_repo_lock_is_valid_and_canonical(self) -> None:
        lock_path = REPO_ROOT / "plugins" / "upstreams.lock.json"
        text = lock_path.read_text(encoding="utf-8")
        data = pu.load_lock(lock_path)
        self.assertEqual(pu.validate_lock(data), [])
        self.assertEqual(
            text, json.dumps(data, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
        )
        ids = [entry["id"] for entry in data["entries"]]
        self.assertEqual(
            ids,
            [
                "espeak-engine",
                "espeak-ng-data",
                "espeak-voice-packs",
                "granit-engine",
                "granit-voice-packs",
                "kadet-engine",
                "kadet-voice-packs",
                "largo-engine",
                "largo-voice-packs",
                "lumen-engine",
                "lumen-voice-packs",
                "newfon-engine",
                "newfon-rulex-data",
                "piper-engine",
                "piper-streaming-engine",
                "piper-streaming-voice-packs",
                "piper-voice-packs",
                "rhvoice-engine",
                "rhvoice-voice-packs",
                "tremola-engine",
                "tremola-voice-packs",
                "vesper-engine",
                "vesper-voice-packs",
                "zarya-engine",
                "zarya-voice-packs",
            ],
        )
        legacy_ids = {
            "espeak-data",
            "espeak-native-source",
            "piper-models",
            "piper-streaming-models",
            "piper-streaming-source",
            "rhvoice-data",
            "rhvoice-source",
        }
        self.assertEqual(set(ids) & legacy_ids, set())
        by_id = {entry["id"]: entry for entry in data["entries"]}
        for entry in data["entries"]:
            self.assertFalse(entry.get("needs_pin", False), entry["id"])
            for art in entry.get("expected_artifacts", []):
                self.assertFalse(art.get("needs_pin", False), (entry["id"], art))
                self.assertRegex(art["sha256"], pu.SHA256_RE)
                self.assertGreater(art["size"], 0)
            for inp in entry.get("inputs", []):
                self.assertFalse(inp.get("needs_pin", False), (entry["id"], inp))
                self.assertRegex(inp["sha256"], pu.SHA256_RE)
                self.assertGreater(inp["size"], 0)
        self.assertEqual(by_id["rhvoice-engine"]["repo"], "Ravino/voicego-engine-rhvoice")
        self.assertEqual(by_id["rhvoice-engine"]["ref"], "v0.1.0")
        self.assertEqual(by_id["rhvoice-engine"]["commit"], "b216c73628e90ec2245b00ac7f595a9918db9796")
        self.assertEqual(by_id["espeak-engine"]["repo"], "Ravino/voicego-engine-espeak")
        self.assertEqual(by_id["espeak-engine"]["ref"], "v0.1.0")
        self.assertEqual(by_id["piper-voice-packs"]["repo"], "Ravino/voicego-engine-piper")
        self.assertEqual(by_id["piper-voice-packs"]["ref"], "voicepacks-v1")
        self.assertEqual(by_id["piper-voice-packs"]["asset_watch"], "pinned-only")
        piper_engine = by_id["piper-engine"]
        self.assertEqual(piper_engine["repo"], "Ravino/voicego-engine-piper")
        self.assertEqual(piper_engine["ref"], "v0.1.0")
        self.assertEqual(piper_engine["commit"], "ada7419e8e946ffcb1ff3a29344009f52017d861")
        self.assertEqual(piper_engine["engine"]["name"], "piper")
        self.assertEqual(piper_engine["engine"]["c_abi"], {"major": 1, "minor": 0})
        piper_voice_packs = by_id["piper-voice-packs"]
        self.assertEqual(piper_voice_packs["kind"], "data")
        self.assertEqual(piper_voice_packs["repo"], "Ravino/voicego-engine-piper")
        self.assertEqual(piper_voice_packs["ref"], "voicepacks-v1")
        self.assertEqual(piper_voice_packs["asset_watch"], "pinned-only")
        self.assertEqual(
            [art["archive"] for art in piper_voice_packs["expected_artifacts"]],
            [
                "de_DE-thorsten-medium-1.1.0.tar.gz",
                "en_US-amy-low-1.1.0.tar.gz",
                "en_US-lessac-medium-1.1.0.tar.gz",
                "ru_RU-dmitri-medium-1.1.0.tar.gz",
                "ru_RU-irina-medium-1.1.0.tar.gz",
            ],
        )
        self.assertEqual(
            by_id["espeak-ng-data"]["tag_pattern"], r"^[0-9]+\.[0-9]+(\.[0-9]+)?$"
        )
        self.assertEqual(
            by_id["granit-engine"]["release_tag_pattern"],
            r"^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
        )
        voicepacks = by_id["granit-voice-packs"]
        self.assertEqual(voicepacks["kind"], "data")
        self.assertEqual(voicepacks["repo"], "Ravino/voicego-engine-granit")
        self.assertEqual(voicepacks["ref"], "voicepacks-v1")
        self.assertEqual(voicepacks["track_latest"], True)
        self.assertEqual(voicepacks["asset_watch"], "pinned-only")
        self.assertEqual(voicepacks["release_tag_pattern"], r"^voicepacks-v[0-9]+$")
        self.assertEqual(
            [art["id"] for art in voicepacks["expected_artifacts"]],
            [
                "granit-voice-miron11",
                "granit-voice-miron16",
                "granit-voice-miron16ct",
            ],
        )
        zarya_engine = by_id["zarya-engine"]
        self.assertEqual(zarya_engine["kind"], "engine")
        self.assertEqual(zarya_engine["repo"], "Ravino/voicego-engine-zarya")
        self.assertEqual(zarya_engine["ref"], "v0.2.0")
        self.assertEqual(
            zarya_engine["commit"], "d3f5d554479ba863c014c435f27e5bdcbc7d9e3f"
        )
        self.assertEqual(zarya_engine["engine"]["name"], "zarya")
        self.assertEqual(zarya_engine["engine"]["version"], "0.2.0")
        self.assertEqual(zarya_engine["engine"]["c_abi"], {"major": 1, "minor": 0})
        self.assertEqual(
            zarya_engine["engine"]["header_sha256"],
            "54500e095b84160aa24c6f084f31a91859e9bbd4f4d6df4b6f9f21b4b778769c",
        )
        self.assertEqual(zarya_engine["engine"]["supported_arches"], ["amd64", "arm64"])
        self.assertEqual(
            [
                (art["arch"], art["sha256"], art["size"])
                for art in zarya_engine["expected_artifacts"]
            ],
            [
                (
                    "amd64",
                    "994fa11c4f4d1a472a5894a00902f7d397359ac5e55e058fb8dc5d8eda592a90",
                    8337409,
                ),
                (
                    "arm64",
                    "84729e70d0e02bef5571168214e03cf7e015e193e480276e499dc36856927772",
                    8350474,
                ),
            ],
        )
        self.assertEqual(
            zarya_engine["release_tag_pattern"],
            r"^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
        )
        zarya_voicepacks = by_id["zarya-voice-packs"]
        self.assertEqual(zarya_voicepacks["kind"], "data")
        self.assertEqual(zarya_voicepacks["repo"], "Ravino/voicego-engine-zarya")
        self.assertEqual(zarya_voicepacks["ref"], "voicepacks-v1")
        self.assertEqual(zarya_voicepacks["track_latest"], True)
        self.assertEqual(zarya_voicepacks["asset_watch"], "pinned-only")
        self.assertEqual(
            zarya_voicepacks["release_tag_pattern"], r"^voicepacks-v[0-9]+$"
        )
        self.assertEqual(
            [art["id"] for art in zarya_voicepacks["expected_artifacts"]],
            ["zarya-voice-sonya"],
        )
        self.assertEqual(
            zarya_voicepacks["expected_artifacts"][0]["sha256"],
            "3a9bb3ac757e11a91f5be0f481433f19fe9f7267deed4398ffbc4096a47e976f",
        )
        largo_engine = by_id["largo-engine"]
        self.assertEqual(largo_engine["kind"], "engine")
        self.assertEqual(largo_engine["repo"], "Ravino/voicego-engine-largo")
        self.assertEqual(largo_engine["ref"], "v0.2.0")
        self.assertEqual(
            largo_engine["commit"], "285745170c286ed3b9139e0d6b5a76e2552a0161"
        )
        self.assertEqual(largo_engine["engine"]["name"], "largo")
        self.assertEqual(largo_engine["engine"]["version"], "0.2.0")
        self.assertEqual(largo_engine["engine"]["c_abi"], {"major": 1, "minor": 0})
        self.assertEqual(
            largo_engine["engine"]["header_sha256"],
            "f03efe4a054e7a7b583a8af0b2dd339e2b7011857ead9d9506eb61fe522339b9",
        )
        self.assertEqual(largo_engine["engine"]["supported_arches"], ["amd64", "arm64"])
        self.assertEqual(
            [
                (art["arch"], art["sha256"], art["size"])
                for art in largo_engine["expected_artifacts"]
            ],
            [
                (
                    "amd64",
                    "37dece02f366300c52eaae1eeacc0d8a7073fb759948871e830469c13edf80ff",
                    8932478,
                ),
                (
                    "arm64",
                    "c36361904f5e9f04c0dcab904fa3919630f2893fc2df5092051d0204416f6f8b",
                    8934416,
                ),
            ],
        )
        self.assertEqual(
            largo_engine["release_tag_pattern"],
            r"^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
        )
        largo_voicepacks = by_id["largo-voice-packs"]
        self.assertEqual(largo_voicepacks["kind"], "data")
        self.assertEqual(largo_voicepacks["repo"], "Ravino/voicego-engine-largo")
        self.assertEqual(largo_voicepacks["ref"], "voicepacks-v1")
        self.assertEqual(largo_voicepacks["track_latest"], True)
        self.assertEqual(largo_voicepacks["asset_watch"], "pinned-only")
        self.assertEqual(
            largo_voicepacks["release_tag_pattern"], r"^voicepacks-v[0-9]+$"
        )
        self.assertEqual(
            [art["id"] for art in largo_voicepacks["expected_artifacts"]],
            ["largo-voice-dan", "largo-voice-lina"],
        )
        self.assertEqual(
            [art["sha256"] for art in largo_voicepacks["expected_artifacts"]],
            [
                "af4862b95fa2fa2888fb2d8851e00acf71a108c9d0042d81840e292b055e5dc8",
                "0aeb03dfa2dfd0ab643bd460e278cf310b4f663b6ee0051c8b35e59c9cd9825f",
            ],
        )
        tremola_engine = by_id["tremola-engine"]
        self.assertEqual(tremola_engine["kind"], "engine")
        self.assertEqual(tremola_engine["repo"], "Ravino/voicego-engine-tremola")
        self.assertEqual(tremola_engine["ref"], "v0.1.1")
        self.assertEqual(
            tremola_engine["commit"], "614dc8ce067681a137e0d61a4bfb0fbddc1ef85e"
        )
        self.assertEqual(tremola_engine["engine"]["name"], "tremola")
        self.assertEqual(tremola_engine["engine"]["version"], "0.1.1")
        self.assertEqual(tremola_engine["engine"]["c_abi"], {"major": 1, "minor": 0})
        self.assertEqual(
            tremola_engine["engine"]["header_sha256"],
            "8496e3930d8e82bc868e8bb9e61030d503710f319a69485d333f4c943e35811b",
        )
        self.assertEqual(tremola_engine["engine"]["supported_arches"], ["amd64", "arm64"])
        self.assertEqual(
            [
                (art["arch"], art["sha256"], art["size"])
                for art in tremola_engine["expected_artifacts"]
            ],
            [
                (
                    "amd64",
                    "c8086d0235ed3506b2d0ffcd16d62bf15c6aabef5baccafab77608194e10ed8b",
                    9843587,
                ),
                (
                    "arm64",
                    "135d2bb63edc8487d14b0aa28135a0e3e7d8afcd9377d23d3923478624d1acd8",
                    9855859,
                ),
            ],
        )
        tremola_voicepacks = by_id["tremola-voice-packs"]
        self.assertEqual(tremola_voicepacks["kind"], "data")
        self.assertEqual(tremola_voicepacks["repo"], "Ravino/voicego-engine-tremola")
        self.assertEqual(tremola_voicepacks["ref"], "voicepacks-v1")
        self.assertEqual(tremola_voicepacks["track_latest"], True)
        self.assertEqual(tremola_voicepacks["asset_watch"], "pinned-only")
        self.assertEqual(
            tremola_voicepacks["release_tag_pattern"], r"^voicepacks-v[0-9]+$"
        )
        self.assertEqual(
            [art["id"] for art in tremola_voicepacks["expected_artifacts"]],
            ["tremola-voice-full"],
        )
        self.assertEqual(
            tremola_voicepacks["expected_artifacts"][0]["sha256"],
            "d5889a67931f1e3ff981f35daff7e7592ff68cae1bca659d78e32593207e2c37",
        )
        self.assertEqual(tremola_voicepacks["expected_artifacts"][0]["size"], 1328951)
        self.assertEqual(
            tremola_voicepacks["expected_artifacts"][0]["archive"],
            "tremola-voice-full-1.0.1.tar.gz",
        )
        self.assertEqual(
            by_id["newfon-rulex-data"]["tag_pattern"],
            r"^V[0-9]{4}\.[0-9]{2}\.[0-9]{2}$",
        )
        self.assertEqual(
            by_id["newfon-engine"]["release_tag_pattern"],
            r"^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$",
        )
        self.assertEqual(by_id["espeak-ng-data"]["ref"], "1.52.0")
        self.assertFalse(by_id["espeak-ng-data"].get("needs_pin", False))
        self.assertEqual(by_id["espeak-ng-data"]["build_recipe_id"], "espeak-ng-data-build-v1")
        self.assertEqual(by_id["espeak-ng-data"]["artifact_source"], "built")
        self.assertEqual(
            by_id["espeak-ng-data"]["expected_artifacts"],
            [
                {
                    "archive": "espeak-ng-data-1.0.0.tar.gz",
                    "id": "espeak-ng-data",
                    "sha256": "23208582f8c21b12105b942adf2ac7163bd0973eb03877adec3e15a1bfaec46d",
                    "size": 12165977,
                }
            ],
        )
        piper_arts = by_id["piper-voice-packs"]["expected_artifacts"]
        self.assertEqual(
            [art["id"] for art in piper_arts],
            [
                "de_DE-thorsten-medium",
                "en_US-amy-low",
                "en_US-lessac-medium",
                "ru_RU-dmitri-medium",
                "ru_RU-irina-medium",
            ],
        )
        piper_by_id = {art["id"]: art for art in piper_arts}
        self.assertEqual(
            piper_by_id["en_US-lessac-medium"]["sha256"],
            "657c0b9a370773e0d8b28d49cb6a803214a8ebe0c44e615fb2e6b59854fb5e3c",
        )
        self.assertEqual(piper_by_id["ru_RU-dmitri-medium"]["size"], 67342141)
        self.assertEqual(piper_by_id["de_DE-thorsten-medium"]["size"], 67368818)
        streaming_models = by_id["piper-streaming-voice-packs"]
        self.assertEqual(streaming_models["kind"], "data")
        self.assertEqual(streaming_models["artifact_source"], "upstream")
        self.assertEqual(
            streaming_models["build_recipe_id"],
            "piper-streaming-voice-pack-release-v1",
        )
        self.assertEqual(
            streaming_models["repo"], "Ravino/voicego-engine-piper-streaming"
        )
        self.assertEqual(streaming_models["ref"], "voicepacks-v1")
        self.assertEqual(streaming_models["track_latest"], True)
        self.assertNotIn("inputs", streaming_models)
        streaming_arts = streaming_models["expected_artifacts"]
        self.assertEqual(
            [art["id"] for art in streaming_arts],
            [
                "piper-streaming-de_DE-thorsten-medium",
                "piper-streaming-en_US-amy-low",
                "piper-streaming-en_US-lessac-medium",
                "piper-streaming-ru_RU-dmitri-medium",
                "piper-streaming-ru_RU-irina-medium",
            ],
        )
        streaming_by_id = {art["id"]: art for art in streaming_arts}
        self.assertEqual(
            streaming_by_id["piper-streaming-ru_RU-irina-medium"],
            {
                "archive": "piper-streaming-ru_RU-irina-medium-1.0.0.tar.gz",
                "id": "piper-streaming-ru_RU-irina-medium",
                "sha256": "63c177ebd47aeb1a9c89d4e07e10f0423588da9a3a0d796a5197068854323e47",
                "size": 67329355,
                "url": "https://github.com/Ravino/voicego-engine-piper-streaming/releases/download/voicepacks-v1/piper-streaming-ru_RU-irina-medium-1.0.0.tar.gz",
            },
        )
        for art in streaming_arts:
            self.assertEqual(art["archive"], f"{art['id']}-1.0.0.tar.gz")
            self.assertTrue(art["url"].endswith("/" + art["archive"]))
        espeak_voicepacks = by_id["espeak-voice-packs"]
        self.assertEqual(espeak_voicepacks["kind"], "data")
        self.assertEqual(espeak_voicepacks["repo"], "Ravino/voicego-engine-espeak")
        self.assertEqual(espeak_voicepacks["ref"], "voicepacks-v1")
        self.assertEqual(
            espeak_voicepacks["build_recipe_id"], "espeak-voice-pack-release-v1"
        )
        self.assertEqual(
            espeak_voicepacks["expected_artifacts"],
            [
                {
                    "archive": "espeak-data-1.0.1.tar.gz",
                    "id": "espeak-data",
                    "sha256": "08b56656b6ea1b39baca3ce74a32c2cc6e3a690a7349a6f62aa1524e2498c2bb",
                    "size": 1158638,
                    "url": "https://github.com/Ravino/voicego-engine-espeak/releases/download/voicepacks-v1/espeak-data-1.0.1.tar.gz",
                }
            ],
        )
        newfon_engine = by_id["newfon-engine"]
        self.assertEqual(newfon_engine["kind"], "engine")
        self.assertEqual(newfon_engine["repo"], "Ravino/voicego-engine-newfon")
        self.assertEqual(newfon_engine["ref"], "v0.1.0")
        self.assertEqual(
            newfon_engine["commit"],
            "bdc5a3540bcd99b09a39d8b45ffab6f4781098f0",
        )
        self.assertEqual(newfon_engine["engine"]["name"], "newfon")
        self.assertEqual(newfon_engine["engine"]["version"], "0.1.0")
        self.assertEqual(
            newfon_engine["engine"]["header_sha256"],
            "7fd4b7bef3c7332766ff00a9df892dcf558f348a6dcb6ff695c6bb4f0344caf7",
        )
        self.assertEqual(
            [
                (art["arch"], art["sha256"], art["size"])
                for art in newfon_engine["expected_artifacts"]
            ],
            [
                (
                    "amd64",
                    "d0f8136dc20b0a7d8ce287929c1642b8b900b3cec37fe2b8d07ef60f65873601",
                    8020746,
                ),
                (
                    "arm64",
                    "cea6b7c608ef4db8172b5c6534815f703db77d3592a0a7629cb0605786be28df",
                    8076863,
                ),
            ],
        )
        kadet_engine = by_id["kadet-engine"]
        self.assertEqual(kadet_engine["kind"], "engine")
        self.assertEqual(kadet_engine["repo"], "Ravino/voicego-engine-kadet")
        self.assertEqual(kadet_engine["ref"], "v0.1.0")
        self.assertEqual(
            kadet_engine["commit"],
            "55e7371f14bcf08a9aecda8d30b6ed5b20e76b94",
        )
        self.assertEqual(kadet_engine["engine"]["name"], "kadet")
        self.assertEqual(kadet_engine["engine"]["version"], "0.1.0")
        self.assertEqual(
            kadet_engine["engine"]["header_sha256"],
            "fc781a6091bda6193925a047e463052c802bef6ec64118511b9e96f0e4e8e28e",
        )
        self.assertEqual(
            [
                (art["arch"], art["sha256"], art["size"])
                for art in kadet_engine["expected_artifacts"]
            ],
            [
                (
                    "amd64",
                    "f33f26cb5450e9d574c9bb32d23e5ac613c61df3def97c76f02080d6048eca2f",
                    7587486,
                ),
                (
                    "arm64",
                    "58d6b04eb93ec1a7b646ba0faaa3a81c3359ee2270736e2222ca6138fdb48331",
                    7632072,
                ),
            ],
        )
        kadet_voicepacks = by_id["kadet-voice-packs"]
        self.assertEqual(kadet_voicepacks["kind"], "data")
        self.assertEqual(kadet_voicepacks["repo"], "Ravino/voicego-engine-kadet")
        self.assertEqual(kadet_voicepacks["ref"], "voicepacks-v1")
        self.assertEqual(
            [art["id"] for art in kadet_voicepacks["expected_artifacts"]],
            ["kadet-voice-egor"],
        )
        self.assertEqual(
            kadet_voicepacks["expected_artifacts"][0]["sha256"],
            "50a7fefa625def6b7f2b2126957c0986b4c7513049d027db34a9ef83eb23cfeb",
        )
        self.assertEqual(kadet_voicepacks["expected_artifacts"][0]["size"], 52988)
        newfon_data = by_id["newfon-rulex-data"]
        self.assertEqual(newfon_data["repo"], "nikkov199525/newfon")
        self.assertEqual(newfon_data["ref"], "V2026.10.26")
        self.assertEqual(newfon_data["commit"], "d3e37c282ae8ce87e7008db9d74a4a252faa19a3")
        self.assertEqual(newfon_data["build_recipe_id"], "newfon-rulex-data-build-v1")
        self.assertEqual(
            [inp["id"] for inp in newfon_data["inputs"]],
            ["lmdb", "newfon", "newfon-core", "rulex"],
        )
        self.assertEqual(
            [inp["target"] for inp in newfon_data["inputs"]],
            [
                "newfon/external/lmdb",
                "newfon",
                "newfon/Newfon_core",
                "newfon/external/rulex",
            ],
        )
        self.assertEqual(newfon_data["artifact_source"], "built")
        self.assertEqual(
            newfon_data["expected_artifacts"],
            [
                {
                    "archive": "newfon-rulex-data-0.5.0.tar.gz",
                    "id": "newfon-rulex-data",
                    "sha256": "089a7d59189d5e601f47d2aac25e275441454ece4f37fbf8cc4a6c1badb8da26",
                    "size": 813294,
                }
            ],
        )
        rhvoice_engine = by_id["rhvoice-engine"]
        self.assertEqual(rhvoice_engine["kind"], "engine")
        self.assertEqual(rhvoice_engine["repo"], "Ravino/voicego-engine-rhvoice")
        self.assertEqual(rhvoice_engine["ref"], "v0.1.0")
        self.assertEqual(
            rhvoice_engine["build_recipe_id"], "rhvoice-engine-release-v1"
        )
        self.assertEqual(
            [art["arch"] for art in rhvoice_engine["expected_artifacts"]],
            ["amd64", "arm64"],
        )
        rhvoice = by_id["rhvoice-voice-packs"]
        self.assertEqual(rhvoice["repo"], "Ravino/voicego-engine-rhvoice")
        self.assertEqual(rhvoice["ref"], "voicepacks-v3")
        self.assertEqual(rhvoice["source_url"], "https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v3")
        self.assertEqual(rhvoice["build_recipe_id"], "rhvoice-voice-pack-release-v1")
        self.assertEqual(rhvoice["artifact_source"], "upstream")
        self.assertEqual(len(rhvoice["expected_artifacts"]), 24)
        self.assertNotIn("inputs", rhvoice)
        self.assertEqual(
            [art["id"] for art in rhvoice["expected_artifacts"]],
            sorted(art["id"] for art in rhvoice["expected_artifacts"]),
        )
        rhvoice_by_id = {art["id"]: art for art in rhvoice["expected_artifacts"]}
        self.assertEqual(
            rhvoice_by_id["rhvoice-voice-irina"],
            {
                "archive": "rhvoice-voice-irina-1.0.0.tar.gz",
                "id": "rhvoice-voice-irina",
                "sha256": "02389c8136dff396ae25e243d0effbef71a8aaa02e042dcc4baece0577c3be1f",
                "size": 12252547,
                "url": "https://github.com/Ravino/voicego-engine-rhvoice/releases/download/voicepacks-v3/rhvoice-voice-irina-1.0.0.tar.gz",
            },
        )
        self.assertEqual(
            rhvoice_by_id["rhvoice-voice-aleksandr-hq"],
            {
                "archive": "rhvoice-voice-aleksandr-hq-1.1.0.tar.gz",
                "id": "rhvoice-voice-aleksandr-hq",
                "sha256": "dc5df499749d99978a6b53b5ad8b8fbdc401c6899090feb19c00a514b3c1eb83",
                "size": 7328461,
                "url": "https://github.com/Ravino/voicego-engine-rhvoice/releases/download/voicepacks-v3/rhvoice-voice-aleksandr-hq-1.1.0.tar.gz",
            },
        )
        self.assertIn("rhvoice-lang-ru", rhvoice_by_id)
        for art in rhvoice["expected_artifacts"]:
            self.assertNotIn("needs_pin", art)
            expected_version = (
                "1.1.0"
                if art["id"] == "rhvoice-voice-aleksandr-hq"
                else "1.0.0"
            )
            self.assertTrue(art["archive"].endswith(f"-{expected_version}.tar.gz"))
            self.assertIn(
                "/download/voicepacks-v3/", art["url"]
            )
        self.assertEqual(
            sorted(rhvoice_by_id),
            sorted(
                ["rhvoice-lang-ru"]
                + [f"rhvoice-voice-{slug}" for slug, _profile in metadata.RHVOICE_RUSSIAN_VOICES]
            ),
        )
        for slug in ("dasha-rus", "lyudmila-rus", "michal-rus", "ryhor-rus", "seva"):
            art = rhvoice_by_id[f"rhvoice-voice-{slug}"]
            self.assertTrue(art["archive"].endswith("-1.0.0.tar.gz"))
            self.assertTrue(art["url"].endswith("/voicepacks-v3/" + art["archive"]))


    def test_built_artifacts_and_debian_watch_validation(self) -> None:
        built = make_entry(
            id="sample-debian-data",
            kind="data",
            repo="debian/sample",
            ref="1.0.0",
            source_url="https://tracker.debian.org/pkg/sample",
            watched="debian",
            artifact_source="built",
            build_recipe_id="sample-debian-build-v1",
            expected_artifacts=[
                {
                    "id": "sample-debian-data",
                    "archive": "sample-debian-data-1.0.0.tar.gz",
                    "sha256": None,
                    "size": None,
                    "needs_pin": True,
                }
            ],
        )
        self.assertEqual(pu.validate_lock(make_lock(built)), [])
        cases = [
            (
                "debian repo",
                make_lock({**built, "repo": "sample/sample"}),
                "debian/<source-package>",
            ),
            (
                "debian commit",
                make_lock({**built, "commit": COMMIT_A}),
                "not supported",
            ),
            (
                "built empty artifacts",
                make_lock({**built, "expected_artifacts": []}),
                "must not be empty",
            ),
            (
                "pending arch missing",
                make_lock(
                    {
                        **built,
                        "expected_artifacts": [
                            {"id": "sample-debian-data", "needs_pin": True}
                        ],
                    }
                ),
                "url' or 'archive",
            ),
            (
                "pending with sha",
                make_lock(
                    {
                        **built,
                        "expected_artifacts": [
                            {
                                "id": "sample-debian-data",
                                "archive": "a.tar.gz",
                                "sha256": SHA_A,
                                "size": 1,
                                "needs_pin": True,
                            }
                        ],
                    }
                ),
                "must be null or omitted",
            ),
            (
                "pending non-built",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            {"id": "a", "archive": "a.tar.gz", "needs_pin": True}
                        ]
                    )
                ),
                "artifact_source='built'",
            ),
            (
                "built pinned missing sha",
                make_lock(
                    {
                        **built,
                        "expected_artifacts": [
                            {"id": "sample-debian-data", "archive": "a.tar.gz", "size": 1}
                        ],
                    }
                ),
                "sha256",
            ),
            (
                "archive url mismatch",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            {
                                **artifact("a", "a.tar.bz2"),
                                "archive": "b.tar.bz2",
                            }
                        ]
                    )
                ),
                "must match the url file name",
            ),
            (
                "bad archive",
                make_lock(
                    make_entry(
                        expected_artifacts=[{"id": "a", "archive": "../a.tar.gz"}]
                    )
                ),
                "archive",
            ),
        ]
        for name, document, needle in cases:
            with self.subTest(name=name):
                errors = pu.validate_lock(document)
                self.assertTrue(errors, name)
                self.assertIn(needle, "\n".join(errors), name)

    def test_inputs_validation(self) -> None:
        pinned = make_entry(inputs=[make_input("aleksandr", target="voices/aleksandr")])
        self.assertEqual(pu.validate_lock(make_lock(pinned)), [])
        pending_input = make_entry(
            inputs=[
                make_input(
                    "aleksandr",
                    target="voices/aleksandr",
                    sha256=None,
                    size=None,
                    needs_pin=True,
                )
            ]
        )
        self.assertEqual(pu.validate_lock(make_lock(pending_input)), [])
        good = make_input("aleksandr", target="voices/aleksandr")
        cases = [
            (
                "inputs not list",
                make_lock({**pending_input, "inputs": {}}),
                "must be a list",
            ),
            (
                "input unknown field",
                make_lock(make_entry(inputs=[{**good, "archive": "x.tar.gz"}])),
                "unknown field 'archive'",
            ),
            (
                "input missing target",
                make_lock(make_entry(inputs=[{k: v for k, v in good.items() if k != "target"}])),
                "missing required field 'target'",
            ),
            (
                "input bad id",
                make_lock(make_entry(inputs=[{**good, "id": "Bad Id"}])),
                "id:",
            ),
            (
                "input bad repo",
                make_lock(make_entry(inputs=[{**good, "repo": "../bad"}])),
                "repo:",
            ),
            (
                "input bad commit",
                make_lock(make_entry(inputs=[{**good, "commit": "abc"}])),
                "commit:",
            ),
            (
                "input absolute target",
                make_lock(make_entry(inputs=[{**good, "target": "/etc/passwd"}])),
                "normalized relative",
            ),
            (
                "input traversal target",
                make_lock(make_entry(inputs=[{**good, "target": "../escape"}])),
                "must not contain '.' or '..' components",
            ),
            (
                "input dot target",
                make_lock(make_entry(inputs=[{**good, "target": "./a"}])),
                "must not contain '.' or '..' components",
            ),
            (
                "input backslash target",
                make_lock(make_entry(inputs=[{**good, "target": "a\\b"}])),
                "normalized relative",
            ),
            (
                "input empty target segment",
                make_lock(make_entry(inputs=[{**good, "target": "voices//a"}])),
                "normalized relative",
            ),
            (
                "input non https url",
                make_lock(
                    make_entry(inputs=[{**good, "url": "http://example.invalid/a.tar.gz"}])
                ),
                "https URL",
            ),
            (
                "input unsafe url basename",
                make_lock(
                    make_entry(inputs=[{**good, "url": "https://example.invalid/..%2Fa.tar.gz"}])
                ),
                "basename",
            ),
            (
                "input pending sha",
                make_lock(
                    make_entry(
                        inputs=[{**good, "size": None, "needs_pin": True}]
                    )
                ),
                "must be null or omitted",
            ),
            (
                "input pinned missing sha",
                make_lock(
                    make_entry(inputs=[{**good, "sha256": None, "size": None}])
                ),
                "sha256",
            ),
            (
                "input pinned missing size",
                make_lock(
                    make_entry(inputs=[{**good, "size": None}])
                ),
                "size",
            ),
            (
                "input pending non bool",
                make_lock(make_entry(inputs=[{**good, "needs_pin": "yes"}])),
                "needs_pin: must be a boolean",
            ),
            (
                "input duplicate ids",
                make_lock(
                    make_entry(
                        inputs=[
                            make_input("a", target="voices/a"),
                            make_input("a", target="voices/b"),
                        ]
                    )
                ),
                "duplicate input ids",
            ),
            (
                "input duplicate targets",
                make_lock(
                    make_entry(
                        inputs=[
                            make_input("a", target="voices/x"),
                            make_input("b", target="voices/x"),
                        ]
                    )
                ),
                "duplicate input targets",
            ),
            (
                "input unsorted",
                make_lock(
                    make_entry(
                        inputs=[
                            make_input("b", target="voices/b"),
                            make_input("a", target="voices/a"),
                        ]
                    )
                ),
                "sorted by id",
            ),
        ]
        for name, document, needle in cases:
            with self.subTest(name=name):
                errors = pu.validate_lock(document)
                self.assertTrue(errors, name)
                self.assertIn(needle, "\n".join(errors), name)

    def test_validate_cli_require_pinned_input(self) -> None:
        document = make_lock(
            make_entry(
                inputs=[
                    make_input(
                        "aleksandr",
                        target="voices/aleksandr",
                        sha256=None,
                        size=None,
                        needs_pin=True,
                    )
                ]
            )
        )
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "lock.json"
            path.write_text(
                json.dumps(document, indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                code = pu.main(["validate", "--lock", str(path), "--require-pinned"])
            self.assertEqual(code, 1)
            self.assertIn("input needs pin: piper-voice-packs:aleksandr", stderr.getvalue())

    def test_validate_cli_require_pinned(self) -> None:
        pending_doc = make_lock(
            make_entry(
                id="espeak-ng-data",
                kind="data",
                repo="espeak-ng/espeak-ng",
                ref=None,
                watched="tags",
                needs_pin=True,
                source_url="https://github.com/espeak-ng/espeak-ng",
            )
        )
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            path = root / "pending.json"
            path.write_text(
                json.dumps(pending_doc, indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            stdout = io.StringIO()
            with contextlib.redirect_stdout(stdout):
                code = pu.main(["validate", "--lock", str(path)])
            self.assertEqual(code, 0)
            self.assertIn("1 needs_pin", stdout.getvalue())

            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                code = pu.main(["validate", "--lock", str(path), "--require-pinned"])
            self.assertEqual(code, 1)
            self.assertIn("entry needs pin: espeak-ng-data", stderr.getvalue())

            clean = root / "clean.json"
            clean.write_text(
                json.dumps(make_lock(make_entry()), indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            stdout = io.StringIO()
            with contextlib.redirect_stdout(stdout):
                code = pu.main(["validate", "--lock", str(clean), "--require-pinned"])
            self.assertEqual(code, 0)
            self.assertIn("0 needs_pin", stdout.getvalue())

    def test_invalid_lock_documents(self) -> None:
        base = make_lock(make_entry(expected_artifacts=[artifact("a", "a.tar.bz2")]))
        cases: list[tuple[str, object, str]] = [
            ("not object", [], "top level"),
            ("wrong version", {**base, "schema_version": 2}, "schema_version"),
            ("bool version", {**base, "schema_version": True}, "schema_version"),
            ("empty entries", {"schema_version": 1, "entries": []}, "non-empty"),
            ("unknown top key", {**base, "extra": 1}, "unknown field 'extra'"),
            ("missing top key", {"schema_version": 1}, "missing required field"),
            (
                "unsorted entries",
                {"schema_version": 1, "entries": [make_entry(id="z"), make_entry(id="a")]},
                "sorted by id",
            ),
            (
                "duplicate entries",
                {"schema_version": 1, "entries": [make_entry(id="a"), make_entry(id="a")]},
                "duplicate entry ids",
            ),
            ("entry not object", {"schema_version": 1, "entries": ["x"]}, "must be an object"),
            ("missing field", make_lock({k: v for k, v in make_entry().items() if k != "license"}), "missing required field 'license'"),
            ("unknown field", make_lock(make_entry(extra=True)), "unknown field 'extra'"),
            ("bad id", make_lock(make_entry(id="Bad")), "id: must match"),
            ("bad kind", make_lock(make_entry(kind="binary")), "kind"),
            ("bad repo", make_lock(make_entry(repo="no-slash")), "repo"),
            ("bad watched", make_lock(make_entry(watched="commits")), "watched"),
            ("http url", make_lock(make_entry(source_url="http://example.com")), "source_url"),
            ("empty license", make_lock(make_entry(license="  ")), "license"),
            ("bad recipe", make_lock(make_entry(build_recipe_id="Bad Recipe")), "build_recipe_id"),
            ("notes type", make_lock(make_entry(notes=3)), "notes"),
            ("null ref", make_lock(make_entry(ref=None)), "ref"),
            ("empty ref", make_lock(make_entry(ref=" ")), "ref"),
            (
                "needs_pin ref set",
                make_lock(make_entry(needs_pin=True)),
                "must be null",
            ),
            (
                "needs_pin commit set",
                make_lock(make_entry(needs_pin=True, ref=None, commit=COMMIT_A)),
                "commit: must be omitted",
            ),
            ("needs_pin type", make_lock(make_entry(needs_pin="yes")), "needs_pin"),
            (
                "track_latest type",
                make_lock(make_entry(track_latest="no")),
                "track_latest",
            ),
            (
                "track_latest on tags",
                make_lock(make_entry(id="data", watched="tags", track_latest=False)),
                "only supported",
            ),
            ("bad commit", make_lock(make_entry(commit="abc")), "commit"),
            (
                "artifacts not list",
                make_lock(make_entry(expected_artifacts={})),
                "expected_artifacts",
            ),
            (
                "artifact bad sha",
                make_lock(make_entry(expected_artifacts=[artifact("a", "a.tar.bz2", sha256="X")])),
                "sha256",
            ),
            (
                "artifact bad size",
                make_lock(make_entry(expected_artifacts=[artifact("a", "a.tar.bz2", size=0)])),
                "size",
            ),
            (
                "artifact bool size",
                make_lock(make_entry(expected_artifacts=[artifact("a", "a.tar.bz2", size=True)])),
                "size",
            ),
            (
                "artifact http url",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            {"id": "a", "url": "http://example.com/a.tar.bz2"}
                        ]
                    )
                ),
                "expected_artifacts[0].url",
            ),
            (
                "artifact unknown field",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            {**artifact("a", "a.tar.bz2"), "extra": 1}
                        ]
                    )
                ),
                "unknown field 'extra'",
            ),
            (
                "artifact duplicate id",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            artifact("a", "a.tar.bz2"),
                            artifact("a", "b.tar.bz2"),
                        ]
                    )
                ),
                "duplicate artifact ids",
            ),
            (
                "artifact duplicate basename",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            artifact("a", "same.tar.bz2"),
                            artifact("b", "same.tar.bz2"),
                        ]
                    )
                ),
                "duplicate artifact file names",
            ),
            (
                "artifacts unsorted",
                make_lock(
                    make_entry(
                        expected_artifacts=[
                            artifact("b", "b.tar.bz2"),
                            artifact("a", "a.tar.bz2"),
                        ]
                    )
                ),
                "sorted by id",
            ),
            (
                "tag_pattern on releases",
                make_lock(make_entry(tag_pattern="^1\\.")),
                "only supported with watched='tags'",
            ),
            (
                "release_tag_pattern on tags",
                make_lock(
                    make_entry(
                        id="data",
                        watched="tags",
                        tag_pattern="^1\\.",
                        release_tag_pattern="^v1",
                    )
                ),
                "only supported with watched='releases'",
            ),
            (
                "release_tag_pattern with track_latest false",
                make_lock(
                    make_entry(
                        id="data",
                        watched="releases",
                        track_latest=False,
                        release_tag_pattern="^v1",
                    )
                ),
                "only supported when track_latest is true",
            ),
            (
                "invalid release_tag_pattern regex",
                make_lock(make_entry(release_tag_pattern="[")),
                "invalid regular expression",
            ),
            (
                "empty release_tag_pattern",
                make_lock(make_entry(release_tag_pattern="")),
                "non-empty string",
            ),
            (
                "empty tag_pattern",
                make_lock(make_entry(id="data", watched="tags", tag_pattern="")),
                "non-empty string",
            ),
            (
                "invalid tag_pattern regex",
                make_lock(make_entry(id="data", watched="tags", tag_pattern="[")),
                "invalid regular expression",
            ),
            (
                "tag_pattern type",
                make_lock(make_entry(id="data", watched="tags", tag_pattern=3)),
                "tag_pattern",
            ),
            (
                "asset_watch invalid",
                make_lock(make_entry(asset_watch="all-assets")),
                "asset_watch",
            ),
            (
                "asset_watch on tags",
                make_lock(
                    make_entry(id="data", watched="tags", asset_watch="pinned-only")
                ),
                "only supported with watched='releases'",
            ),
            (
                "asset_watch on built",
                make_lock(
                    make_entry(
                        watched="releases",
                        artifact_source="built",
                        asset_watch="pinned-only",
                    )
                ),
                "artifact_source='upstream'",
            ),
        ]
        for name, document, needle in cases:
            with self.subTest(name=name):
                errors = pu.validate_lock(document)
                self.assertTrue(errors, name)
                self.assertIn(needle, "\n".join(errors), name)

    def test_load_lock_rejects_bad_json_and_duplicate_keys(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            missing = root / "missing.json"
            with self.assertRaises(pu.LockError):
                pu.load_lock(missing)
            bad = root / "bad.json"
            bad.write_text("{not json", encoding="utf-8")
            with self.assertRaises(pu.LockError) as ctx:
                pu.load_lock(bad)
            self.assertIn("invalid lock JSON", str(ctx.exception))
            dup = root / "dup.json"
            dup.write_text('{"schema_version": 1, "schema_version": 1}', encoding="utf-8")
            with self.assertRaises(pu.LockError) as ctx:
                pu.load_lock(dup)
            self.assertIn("duplicate key", str(ctx.exception))
            array = root / "array.json"
            array.write_text("[]", encoding="utf-8")
            with self.assertRaises(pu.LockError) as ctx:
                pu.load_lock(array)
            self.assertIn("top level", str(ctx.exception))

    def test_validate_cli_exit_codes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            good = root / "good.json"
            good.write_text(
                json.dumps(make_lock(make_entry()), indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            stdout = io.StringIO()
            with contextlib.redirect_stdout(stdout):
                code = pu.main(["validate", "--lock", str(good)])
            self.assertEqual(code, 0)
            self.assertIn("schema_version 1", stdout.getvalue())

            bad = root / "bad.json"
            bad.write_text(
                json.dumps(make_lock(make_entry(kind="bogus"))), encoding="utf-8"
            )
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                code = pu.main(["validate", "--lock", str(bad)])
            self.assertEqual(code, 1)
            self.assertIn("kind", stderr.getvalue())

            broken = root / "broken.json"
            broken.write_text("{", encoding="utf-8")
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                code = pu.main(["validate", "--lock", str(broken)])
            self.assertEqual(code, 1)
            self.assertIn("invalid lock JSON", stderr.getvalue())


class WatchTests(unittest.TestCase):
    def setUp(self) -> None:
        self.amy = artifact("en_US-amy-low", "en_US-amy-low-1.1.0.tar.gz", SHA_A, 67095344)
        self.irina = artifact(
            "ru_RU-irina-medium",
            "ru_RU-irina-medium-1.1.0.tar.gz",
            SHA_B,
            67153308,
        )
        self.piper = make_entry(
            expected_artifacts=[self.amy, self.irina], track_latest=False
        )
        self.piper_url = (
            "https://api.github.com/repos/Ravino/voicego-engine-piper/releases/tags/voicepacks-v1"
        )

    def test_pinned_release_assets_unchanged_and_headers(self) -> None:
        observed = [
            observed_asset("en_US-amy-low-1.1.0.tar.gz", self.amy),
            observed_asset("ru_RU-irina-medium-1.1.0.tar.gz", self.irina),
        ]
        fetcher = FakeFetcher({self.piper_url: release_payload("voicepacks-v1", observed)})
        report = pu.watch_lock(
            make_lock(self.piper), token="secret-token", fetcher=fetcher
        )
        self.assertFalse(report["changed"])
        entry = report["entries"][0]
        self.assertEqual(entry["id"], "piper-voice-packs")
        self.assertEqual(entry["locked_ref"], "voicepacks-v1")
        self.assertEqual(entry["observed_ref"], "voicepacks-v1")
        self.assertFalse(entry["changed"])
        self.assertEqual(entry["assets_added"], [])
        self.assertEqual(entry["assets_removed"], [])
        self.assertEqual(entry["assets_changed"], [])
        self.assertEqual(fetcher.calls[0][0], self.piper_url)
        headers = fetcher.calls[0][1]
        self.assertEqual(headers["Authorization"], "Bearer secret-token")
        self.assertEqual(headers["Accept"], "application/vnd.github+json")
        self.assertEqual(headers["User-Agent"], pu.USER_AGENT)
        self.assertEqual(headers["X-GitHub-Api-Version"], "2022-11-28")

    def test_auth_headers_not_sent_to_non_github_hosts(self) -> None:
        debian = make_entry(
            id="sample-debian-data",
            kind="data",
            repo="debian/sample",
            ref="1.0.0",
            source_url="https://tracker.debian.org/pkg/sample",
            watched="debian",
            artifact_source="built",
            build_recipe_id="sample-debian-build-v1",
            expected_artifacts=[
                {
                    "id": "sample-debian-data",
                    "archive": "sample-debian-data-1.0.0.tar.gz",
                    "sha256": None,
                    "size": None,
                    "needs_pin": True,
                }
            ],
        )
        rhvoice = make_entry(
            id="rhvoice-voice-packs",
            kind="data",
            repo="Ravino/voicego-engine-rhvoice",
            ref="voicepacks-v1",
            source_url="https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v1",
            build_recipe_id="rhvoice-voice-pack-release-v1",
        )
        debian_url = "https://sources.debian.org/api/src/sample/"
        github_url = "https://api.github.com/repos/Ravino/voicego-engine-rhvoice/releases/latest"
        fetcher = FakeFetcher(
            {
                debian_url: {
                    "package": "sample",
                    "versions": [{"version": "1.0.0+dfsg-5"}],
                },
                github_url: release_payload("voicepacks-v1"),
            }
        )
        report = pu.watch_lock(
            make_lock(debian, rhvoice), token="secret-token", fetcher=fetcher
        )
        self.assertEqual(report["errors"], 0)
        seen = {url: headers for url, headers in fetcher.calls}
        self.assertEqual(set(seen), {debian_url, github_url})
        self.assertEqual(seen[github_url]["Authorization"], "Bearer secret-token")
        for name in seen[debian_url]:
            self.assertNotIn(name.lower(), ("authorization", "proxy-authorization"))
        self.assertNotIn("Authorization", seen[debian_url])

        class Response:
            def __enter__(self) -> "Response":
                return self

            def __exit__(self, *args: object) -> None:
                return None

            def read(self) -> bytes:
                return b"{}"

        captured: dict[str, dict[str, str]] = {}

        def fake_urlopen(request: object, timeout: float) -> Response:
            captured["headers"] = dict(request.header_items())
            return Response()

        with mock.patch("urllib.request.urlopen", side_effect=fake_urlopen):
            pu._fetch_json(
                debian_url, pu._exchange_headers("secret-token")
            )
        self.assertTrue(captured["headers"])
        for name in captured["headers"]:
            self.assertNotIn(name.lower(), ("authorization", "proxy-authorization"))

    def test_release_tag_pattern_selects_matching_latest_release(self) -> None:
        entry = make_engine_entry(
            release_tag_pattern=r"^v[0-9]+\.[0-9]+\.[0-9]+$"
        )
        amd = entry["expected_artifacts"][0]
        arm = entry["expected_artifacts"][1]
        clean = [
            observed_asset(amd["archive"], amd),
            observed_asset(arm["archive"], arm),
        ]
        url = (
            "https://api.github.com/repos/Ravino/voicego-engine-granit/"
            "releases?per_page=100&page=1"
        )
        ref_url = (
            "https://api.github.com/repos/Ravino/voicego-engine-granit/"
            "git/ref/tags/v0.1.0"
        )
        fetcher = FakeFetcher(
            {
                url: [
                    {
                        "tag_name": "voicepacks-v1",
                        "draft": False,
                        "prerelease": False,
                        "assets": [
                            {
                                "name": "granit-voice-miron16ct-1.0.0.tar.gz",
                                "browser_download_url": "https://github.com/x/v.tar.gz",
                                "size": 10,
                            }
                        ],
                    },
                    {
                        "tag_name": "v0.1.0",
                        "draft": False,
                        "prerelease": False,
                        "assets": clean,
                    },
                ],
                ref_url: tag_ref_payload(COMMIT_A),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        self.assertFalse(report["changed"])
        result = report["entries"][0]
        self.assertEqual(result["observed_ref"], "v0.1.0")
        self.assertEqual(result["assets_added"], [])
        self.assertEqual(fetcher.calls[0][0], url)

    def test_release_latest_change_detection(self) -> None:
        rhvoice = make_entry(
            id="rhvoice-voice-packs",
            kind="data",
            repo="Ravino/voicego-engine-rhvoice",
            ref="voicepacks-v1",
            source_url="https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v1",
            build_recipe_id="rhvoice-voice-pack-release-v1",
        )
        url = "https://api.github.com/repos/Ravino/voicego-engine-rhvoice/releases/latest"
        fetcher = FakeFetcher(
            {
                url: release_payload(
                    "voicepacks-v2",
                    [
                        {
                            "name": "fdroid.txt",
                            "browser_download_url": "https://github.com/x/fdroid.txt",
                            "size": 10,
                        }
                    ],
                )
            }
        )
        report = pu.watch_lock(make_lock(rhvoice), fetcher=fetcher)
        self.assertTrue(report["changed"])
        entry = report["entries"][0]
        self.assertEqual(entry["observed_ref"], "voicepacks-v2")
        self.assertTrue(entry["changed"])
        self.assertEqual(entry["assets_added"], [])
        self.assertEqual(fetcher.calls[0][0], url)

        same = FakeFetcher({url: release_payload("voicepacks-v1")})
        report = pu.watch_lock(make_lock(rhvoice), fetcher=same)
        self.assertFalse(report["changed"])
        self.assertEqual(report["entries"][0]["observed_ref"], "voicepacks-v1")

    def test_pinned_release_asset_added_removed_changed(self) -> None:
        observed = [
            observed_asset(
                "ru_RU-irina-medium-1.1.0.tar.gz",
                self.irina,
                digest="sha256:" + "f" * 64,
            ),
            {
                "name": "uncurated-extra-1.1.0.tar.gz",
                "browser_download_url": "https://github.com/x/uncurated-extra-1.1.0.tar.gz",
                "size": 5,
                "digest": "sha256:" + "e" * 64,
            },
        ]
        fetcher = FakeFetcher({self.piper_url: release_payload("voicepacks-v1", observed)})
        report = pu.watch_lock(make_lock(self.piper), fetcher=fetcher)
        entry = report["entries"][0]
        self.assertTrue(report["changed"])
        self.assertTrue(entry["changed"])
        self.assertEqual(entry["assets_added"], ["uncurated-extra-1.1.0.tar.gz"])
        self.assertEqual(entry["assets_removed"], ["en_US-amy-low-1.1.0.tar.gz"])
        self.assertEqual(
            entry["assets_changed"], ["ru_RU-irina-medium-1.1.0.tar.gz"]
        )

        # Size and URL mutations are detected independently of the digest.
        size_changed = [
            observed_asset(
                "en_US-amy-low-1.1.0.tar.gz", self.amy, size=self.amy["size"] + 1
            ),
            observed_asset("ru_RU-irina-medium-1.1.0.tar.gz", self.irina),
        ]
        entry = pu.watch_lock(
            make_lock(self.piper),
            fetcher=FakeFetcher({self.piper_url: release_payload("voicepacks-v1", size_changed)}),
        )["entries"][0]
        self.assertEqual(entry["assets_changed"], ["en_US-amy-low-1.1.0.tar.gz"])

    def test_pinned_only_asset_watch_ignores_extra_release_assets(self) -> None:
        entry = make_entry(
            expected_artifacts=[self.amy, self.irina],
            track_latest=False,
            asset_watch="pinned-only",
        )
        extras = [
            observed_asset("en_US-amy-low-1.1.0.tar.gz", self.amy),
            observed_asset("ru_RU-irina-medium-1.1.0.tar.gz", self.irina),
            {
                "name": "uncurated-extra-1.1.0.tar.gz",
                "browser_download_url": "https://github.com/x/extra.tar.bz2",
                "size": 5,
                "digest": "sha256:" + "e" * 64,
            },
        ]
        fetcher = FakeFetcher(
            {self.piper_url: release_payload("voicepacks-v1", extras)}
        )
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        result = report["entries"][0]
        self.assertFalse(report["changed"])
        self.assertFalse(result["changed"])
        self.assertEqual(result["asset_watch"], "pinned-only")
        self.assertEqual(result["assets_added"], [])
        self.assertEqual(result["assets_removed"], [])
        self.assertEqual(result["assets_changed"], [])

        # Removed or mutated pinned entries are still detected.
        removed = [extras[0], extras[2]]
        report = pu.watch_lock(
            make_lock(entry),
            fetcher=FakeFetcher(
                {self.piper_url: release_payload("voicepacks-v1", removed)}
            ),
        )
        result = report["entries"][0]
        self.assertTrue(report["changed"])
        self.assertEqual(result["assets_added"], [])
        self.assertEqual(
            result["assets_removed"], ["ru_RU-irina-medium-1.1.0.tar.gz"]
        )

        mutated = [
            observed_asset(
                "en_US-amy-low-1.1.0.tar.gz",
                self.amy,
                digest="sha256:" + "f" * 64,
            ),
            extras[1],
            extras[2],
        ]
        result = pu.watch_lock(
            make_lock(entry),
            fetcher=FakeFetcher(
                {self.piper_url: release_payload("voicepacks-v1", mutated)}
            ),
        )["entries"][0]
        self.assertTrue(result["changed"])
        self.assertEqual(result["assets_added"], [])
        self.assertEqual(
            result["assets_changed"], ["en_US-amy-low-1.1.0.tar.gz"]
        )

    def test_release_commit_verification(self) -> None:
        entry = make_entry(
            expected_artifacts=[self.amy, self.irina],
            track_latest=False,
            commit=COMMIT_A,
        )
        observed = [
            observed_asset("en_US-amy-low-1.1.0.tar.gz", self.amy),
            observed_asset("ru_RU-irina-medium-1.1.0.tar.gz", self.irina),
        ]
        ref_url = (
            "https://api.github.com/repos/Ravino/voicego-engine-piper/git/ref/tags/voicepacks-v1"
        )
        fetcher = FakeFetcher(
            {
                self.piper_url: release_payload("voicepacks-v1", observed),
                ref_url: tag_ref_payload(COMMIT_A),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        result = report["entries"][0]
        self.assertFalse(report["changed"])
        self.assertEqual(result["locked_ref_commit"], COMMIT_A)
        self.assertEqual(result["observed_commit"], COMMIT_A)

        moved = FakeFetcher(
            {
                self.piper_url: release_payload("voicepacks-v1", observed),
                ref_url: tag_ref_payload(COMMIT_B),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=moved)
        result = report["entries"][0]
        self.assertTrue(report["changed"])
        self.assertTrue(result["changed"])
        self.assertEqual(result["locked_ref_commit"], COMMIT_B)
        self.assertEqual(result["observed_commit"], COMMIT_B)

        missing = FakeFetcher(
            {
                self.piper_url: release_payload("voicepacks-v1", observed),
                ref_url: pu.UpstreamNotFoundError("GitHub API HTTP 404 for x"),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=missing)
        result = report["entries"][0]
        self.assertTrue(report["changed"])
        self.assertTrue(result["locked_tag_missing"])

    def test_commit_pinned_source_watch_uses_commit_api(self) -> None:
        commit = COMMIT_A
        entry = make_entry(
            id="sample-source",
            kind="source",
            repo="example/sample",
            ref=commit,
            commit=commit,
            source_url=f"https://github.com/example/sample/commit/{commit}",
            watched="releases",
            track_latest=False,
            expected_artifacts=[],
        )
        url = f"https://api.github.com/repos/example/sample/commits/{commit}"
        fetcher = FakeFetcher({url: {"sha": commit, "commit": {"message": "source"}}})
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        self.assertEqual(report["errors"], 0)
        self.assertFalse(report["changed"])
        result = report["entries"][0]
        self.assertEqual(result["status"], "ok")
        self.assertEqual(result["locked_ref"], commit)
        self.assertEqual(result["observed_ref"], commit)
        self.assertEqual(result["observed_commit"], commit)
        self.assertEqual([call[0] for call in fetcher.calls], [url])

        # A lock commit that no longer matches the pinned ref is reported.
        mismatch_entry = dict(entry, commit=COMMIT_B)
        report = pu.watch_lock(
            make_lock(mismatch_entry),
            fetcher=FakeFetcher({url: {"sha": commit}}),
        )
        self.assertEqual(report["errors"], 0)
        self.assertTrue(report["changed"])
        self.assertEqual(report["entries"][0]["observed_commit"], commit)

        # Missing or malformed commit responses fail closed as per-entry errors.
        for payload in (
            pu.UpstreamNotFoundError("commit not found"),
            {"commit": {}},
            {"sha": COMMIT_B},
        ):
            with self.subTest(payload=payload):
                report = pu.watch_lock(
                    make_lock(entry), fetcher=FakeFetcher({url: payload})
                )
                self.assertEqual(report["errors"], 1)
                self.assertEqual(report["error_entries"], ["sample-source"])
                self.assertEqual(report["entries"][0]["status"], "error")

    def test_repo_lock_watch_is_clean_with_mocked_upstreams(self) -> None:
        lock = pu.load_lock(REPO_ROOT / "plugins" / "upstreams.lock.json")
        routes: dict[str, object] = {}
        api = "https://api.github.com"
        for entry in lock["entries"]:
            repo = entry["repo"]
            watched = entry["watched"]
            ref = str(entry["ref"])
            if watched == "debian":
                package = repo.split("/", 1)[1]
                routes[f"https://sources.debian.org/api/src/{package}/"] = {
                    "package": package,
                    "versions": [{"version": f"{ref}+dfsg-4"}],
                }
                continue
            if watched == "tags":
                commit = entry.get("commit") or COMMIT_A
                pattern = pu._compile_tag_pattern(entry)
                self.assertIsNotNone(pattern.fullmatch(ref))
                routes[f"{api}/repos/{repo}/tags?per_page=100&page=1"] = [
                    {"name": ref, "commit": {"sha": commit}}
                ]
                if entry.get("commit"):
                    routes[f"{api}/repos/{repo}/git/ref/tags/{ref}"] = (
                        tag_ref_payload(commit)
                    )
                continue
            if pu._is_commit_pinned_source(entry):
                routes[f"{api}/repos/{repo}/commits/{ref}"] = {"sha": ref}
                continue
            assets: list[dict] = []
            if entry.get("artifact_source", "upstream") == "upstream":
                for art in entry.get("expected_artifacts", []):
                    url = art.get("url", "")
                    name = art.get("archive") or url.rsplit("/", 1)[-1]
                    assets.append(
                        {
                            "name": name,
                            "browser_download_url": url,
                            "size": art.get("size"),
                            "digest": (
                                f"sha256:{art['sha256']}"
                                if art.get("sha256")
                                else None
                            ),
                        }
                    )
            payload = {
                "tag_name": ref,
                "assets": assets,
                "draft": False,
                "prerelease": False,
            }
            track_latest = entry.get("track_latest", True)
            if track_latest and entry.get("release_tag_pattern") is not None:
                url = f"{api}/repos/{repo}/releases?per_page=100&page=1"
                existing = routes.get(url)
                if not isinstance(existing, list):
                    existing = []
                    routes[url] = existing
                existing[:] = [
                    item for item in existing if item.get("tag_name") != ref
                ]
                existing.append(payload)
            else:
                if track_latest:
                    url = f"{api}/repos/{repo}/releases/latest"
                else:
                    url = f"{api}/repos/{repo}/releases/tags/{ref}"
                existing = routes.get(url)
                if isinstance(existing, dict):
                    merged = {
                        asset["name"]: asset
                        for asset in existing.get("assets", [])
                    }
                    for asset in assets:
                        merged.setdefault(asset["name"], asset)
                    payload = dict(payload, assets=list(merged.values()))
                routes[url] = payload
            if entry.get("commit"):
                routes[f"{api}/repos/{repo}/git/ref/tags/{ref}"] = (
                    tag_ref_payload(entry["commit"])
                )
        report = pu.watch_lock(lock, fetcher=FakeFetcher(routes))
        self.assertEqual(
            report["errors"],
            0,
            {
                entry["id"]: entry.get("error")
                for entry in report["entries"]
                if entry.get("status") == "error"
            },
        )
        self.assertEqual(
            [entry["id"] for entry in report["entries"] if entry.get("changed")],
            [],
        )
        self.assertFalse(report["changed"])
        self.assertEqual(report["pending_pin"]["total"], 0)

    def test_tags_watch_and_commit_comparison(self) -> None:
        entry = make_entry(
            id="espeak-ng-data",
            kind="data",
            repo="espeak-ng/espeak-ng",
            ref="1.52.0",
            watched="tags",
            commit=COMMIT_A,
            source_url="https://github.com/espeak-ng/espeak-ng",
        )
        tags_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/tags"
            "?per_page=100&page=1"
        )
        ref_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/git/ref/tags/1.52.0"
        )
        changed = FakeFetcher(
            {
                tags_url: [{"name": "1.53.0", "commit": {"sha": COMMIT_B}}],
                ref_url: tag_ref_payload(COMMIT_A),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=changed)
        result = report["entries"][0]
        self.assertTrue(report["changed"])
        self.assertEqual(result["observed_ref"], "1.53.0")
        self.assertEqual(result["observed_commit"], COMMIT_B)
        self.assertEqual(result["locked_ref_commit"], COMMIT_A)
        self.assertTrue(result["changed"])

        same = FakeFetcher(
            {
                tags_url: [{"name": "1.52.0", "commit": {"sha": COMMIT_A}}],
                ref_url: tag_ref_payload(COMMIT_A),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=same)
        self.assertFalse(report["changed"])
        self.assertEqual(report["entries"][0]["observed_commit"], COMMIT_A)

        commit_only = FakeFetcher(
            {
                tags_url: [{"name": "1.52.0", "commit": {"sha": COMMIT_B}}],
                ref_url: tag_ref_payload(COMMIT_A),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=commit_only)
        self.assertTrue(report["changed"])
        self.assertTrue(report["entries"][0]["changed"])

    def test_tag_pattern_orders_versions_and_ignores_android_prefix(self) -> None:
        entry = make_entry(
            id="espeak-ng-data",
            kind="data",
            repo="espeak-ng/espeak-ng",
            ref="1.52.0",
            watched="tags",
            commit=COMMIT_A,
            tag_pattern=r"^[0-9]+\.[0-9]+(\.[0-9]+)?$",
            source_url="https://github.com/espeak-ng/espeak-ng",
        )
        tags_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/tags"
            "?per_page=100&page=1"
        )
        ref_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/git/ref/tags/1.52.0"
        )
        # API order is intentionally misleading: an "android/1.48.15" tag and
        # a numerically smaller "1.9.0" come before newer matching tags.
        tags = [
            {"name": "android/1.48.15", "commit": {"sha": COMMIT_B}},
            {"name": "1.9.0", "commit": {"sha": COMMIT_B}},
            {"name": "1.52.0", "commit": {"sha": COMMIT_A}},
            {"name": "1.48.15", "commit": {"sha": COMMIT_B}},
        ]
        fetcher = FakeFetcher(
            {tags_url: tags, ref_url: tag_ref_payload(COMMIT_A)}
        )
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        result = report["entries"][0]
        self.assertEqual(result["observed_ref"], "1.52.0")
        self.assertEqual(result["observed_commit"], COMMIT_A)
        self.assertEqual(result["locked_ref_commit"], COMMIT_A)
        self.assertFalse(report["changed"])
        self.assertFalse(result["changed"])

        # Multiple matches must select by numeric version, not API order.
        tags_newer = tags + [
            {"name": "1.100.0", "commit": {"sha": COMMIT_B}},
            {"name": "1.99.9", "commit": {"sha": COMMIT_A}},
        ]
        fetcher = FakeFetcher(
            {tags_url: tags_newer, ref_url: tag_ref_payload(COMMIT_A)}
        )
        result = pu.watch_lock(make_lock(entry), fetcher=fetcher)["entries"][0]
        self.assertEqual(result["observed_ref"], "1.100.0")
        self.assertEqual(result["observed_commit"], COMMIT_B)
        self.assertTrue(result["changed"])

        # Annotated tag refs are dereferenced to the underlying commit.
        tag_object = "3" * 40
        annotated = FakeFetcher(
            {
                tags_url: [{"name": "1.52.0", "commit": {"sha": COMMIT_A}}],
                ref_url: tag_ref_payload(tag_object, "tag"),
                f"https://api.github.com/repos/espeak-ng/espeak-ng/git/tags/{tag_object}": tag_ref_payload(
                    COMMIT_A
                ),
            }
        )
        result = pu.watch_lock(make_lock(entry), fetcher=annotated)["entries"][0]
        self.assertEqual(result["locked_ref_commit"], COMMIT_A)
        self.assertEqual(result["observed_commit"], COMMIT_A)
        self.assertFalse(result["changed"])

    def test_locked_tag_ref_moved_or_missing_is_reported(self) -> None:
        entry = make_entry(
            id="espeak-ng-data",
            kind="data",
            repo="espeak-ng/espeak-ng",
            ref="1.52.0",
            watched="tags",
            commit=COMMIT_A,
            source_url="https://github.com/espeak-ng/espeak-ng",
        )
        tags_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/tags"
            "?per_page=100&page=1"
        )
        ref_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/git/ref/tags/1.52.0"
        )
        tags = [{"name": "1.52.0", "commit": {"sha": COMMIT_B}}]
        moved = FakeFetcher(
            {tags_url: tags, ref_url: tag_ref_payload(COMMIT_B)}
        )
        result = pu.watch_lock(make_lock(entry), fetcher=moved)["entries"][0]
        self.assertTrue(result["changed"])
        self.assertEqual(result["locked_ref_commit"], COMMIT_B)
        self.assertEqual(result["observed_commit"], COMMIT_B)

        missing = FakeFetcher(
            {
                tags_url: tags,
                ref_url: pu.UpstreamNotFoundError("GitHub API HTTP 404 for x"),
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=missing)
        result = report["entries"][0]
        self.assertTrue(report["changed"])
        self.assertTrue(result["changed"])
        self.assertTrue(result["locked_tag_missing"])
        self.assertIsNone(result["locked_ref_commit"])

    def test_needs_pin_entry_is_skipped_without_network(self) -> None:
        needed = make_entry(
            id="espeak-ng-data",
            kind="data",
            repo="espeak-ng/espeak-ng",
            ref=None,
            watched="tags",
            needs_pin=True,
            source_url="https://github.com/espeak-ng/espeak-ng",
        )
        fetcher = FakeFetcher({})
        report = pu.watch_lock(make_lock(needed), fetcher=fetcher)
        self.assertFalse(report["changed"])
        self.assertEqual(report["errors"], 0)
        self.assertEqual(
            report["pending_pin"],
            {
                "pending_entries": ["espeak-ng-data"],
                "pending_artifacts": [],
                "pending_inputs": [],
                "total": 1,
            },
        )
        result = report["entries"][0]
        self.assertEqual(result["status"], "skipped")
        self.assertEqual(result["skipped"], "needs_pin")
        self.assertIsNone(result["locked_ref"])
        self.assertIsNone(result["observed_ref"])
        self.assertEqual(fetcher.calls, [])

    def test_debian_watch_selects_highest_upstream_version(self) -> None:
        entry = make_entry(
            id="sample-debian-data",
            kind="data",
            repo="debian/sample",
            ref="1.0.0",
            source_url="https://tracker.debian.org/pkg/sample",
            watched="debian",
            artifact_source="built",
            build_recipe_id="sample-debian-build-v1",
            expected_artifacts=[
                {
                    "id": "sample-debian-data",
                    "archive": "sample-debian-data-1.0.0.tar.gz",
                    "sha256": None,
                    "size": None,
                    "needs_pin": True,
                }
            ],
        )
        url = "https://sources.debian.org/api/src/sample/"
        payload = {
            "package": "sample",
            "versions": [
                {"version": "1.0.0+dfsg-5", "suites": ["oldoldstable"]},
                {"version": "1.0.9+dfsg-4", "suites": ["sid"]},
                {"version": "1.0.9+dfsg-3", "suites": ["trixie"]},
                {"version": "1.0.4+dfsg-1", "suites": ["old"]},
            ],
        }
        fetcher = FakeFetcher({url: payload})
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        result = report["entries"][0]
        self.assertEqual(result["observed_ref"], "1.0.9")
        self.assertTrue(result["changed"])
        self.assertEqual(result["needs_pin_artifacts"], ["sample-debian-data"])
        self.assertEqual(fetcher.calls[0][0], url)

        same = FakeFetcher(
            {url: {"package": "sample", "versions": [{"version": "1.0.0+dfsg-9"}]}}
        )
        report = pu.watch_lock(make_lock(entry), fetcher=same)
        self.assertEqual(report["entries"][0]["observed_ref"], "1.0.0")
        self.assertFalse(report["changed"])

        bad = FakeFetcher({url: {"package": "sample", "versions": [{"version": "dsfsg"}]}})
        report = pu.watch_lock(make_lock(entry), fetcher=bad)
        self.assertEqual(report["errors"], 1)
        self.assertEqual(report["error_entries"], ["sample-debian-data"])
        result = report["entries"][0]
        self.assertEqual(result["status"], "error")
        self.assertIn("error", result)
        self.assertFalse(result["changed"])

    def test_built_entry_watches_ref_but_skips_asset_compare(self) -> None:
        pending = {
            "id": "sample-data",
            "archive": "sample-data-1.0.0.tar.gz",
            "sha256": None,
            "size": None,
            "needs_pin": True,
        }
        entry = make_entry(
            id="sample-built-data",
            kind="data",
            repo="example/sample",
            ref="1.0.0",
            source_url="https://github.com/example/sample/releases/tag/1.0.0",
            artifact_source="built",
            build_recipe_id="sample-build-v1",
            expected_artifacts=[pending],
        )
        url = "https://api.github.com/repos/example/sample/releases/latest"
        fetcher = FakeFetcher(
            {
                url: release_payload(
                    "1.0.0",
                    [
                        {
                            "name": "fdroid.txt",
                            "browser_download_url": "https://github.com/x/fdroid.txt",
                            "size": 40,
                            "digest": "sha256:" + SHA_A,
                        }
                    ],
                )
            }
        )
        report = pu.watch_lock(make_lock(entry), fetcher=fetcher)
        result = report["entries"][0]
        self.assertFalse(report["changed"])
        self.assertEqual(result["assets_added"], [])
        self.assertEqual(result["assets_removed"], [])
        self.assertEqual(result["assets_changed"], [])
        self.assertEqual(result["needs_pin_artifacts"], ["sample-data"])

        newer = FakeFetcher({url: release_payload("1.1.0")})
        report = pu.watch_lock(make_lock(entry), fetcher=newer)
        self.assertTrue(report["changed"])
        self.assertEqual(report["entries"][0]["observed_ref"], "1.1.0")

    def test_invalid_lock_is_rejected_before_network(self) -> None:
        fetcher = FakeFetcher({})
        with self.assertRaises(pu.LockError):
            pu.watch_lock(make_lock(make_entry(kind="bad")), fetcher=fetcher)
        self.assertEqual(fetcher.calls, [])

    def test_api_and_parse_errors(self) -> None:
        report = pu.watch_lock(
            make_lock(self.piper),
            fetcher=FakeFetcher(
                {self.piper_url: pu.UpstreamError("GitHub API HTTP 403 for x")}
            ),
        )
        self.assertEqual(report["errors"], 1)
        self.assertEqual(report["error_entries"], ["piper-voice-packs"])
        result = report["entries"][0]
        self.assertEqual(result["status"], "error")
        self.assertIn("HTTP 403", result["error"])

        report = pu.watch_lock(
            make_lock(self.piper),
            fetcher=FakeFetcher({self.piper_url: RuntimeError("boom")}),
        )
        result = report["entries"][0]
        self.assertEqual(result["status"], "error")
        self.assertIn("request failed", result["error"])

        malformed_payloads: list[tuple[str, object]] = [
            ("not object", []),
            ("missing tag", {"assets": []}),
            ("assets not list", {"tag_name": "voicepacks-v1", "assets": {}}),
            ("asset not object", {"tag_name": "voicepacks-v1", "assets": ["x"]}),
            (
                "asset missing name",
                {"tag_name": "voicepacks-v1", "assets": [{"browser_download_url": "x"}]},
            ),
        ]
        for name, payload in malformed_payloads:
            with self.subTest(name=name):
                report = pu.watch_lock(
                    make_lock(self.piper),
                    fetcher=FakeFetcher({self.piper_url: payload}),
                )
                self.assertEqual(report["errors"], 1)
                self.assertEqual(report["entries"][0]["status"], "error")

        tag_entry = make_entry(
            id="data", kind="data", ref="1.0.0", watched="tags", repo="espeak-ng/espeak-ng"
        )
        tag_url = (
            "https://api.github.com/repos/espeak-ng/espeak-ng/tags"
            "?per_page=100&page=1"
        )
        for payload in ([], [{}], [{"name": ""}]):
            with self.subTest(tag_payload=payload):
                report = pu.watch_lock(
                    make_lock(tag_entry), fetcher=FakeFetcher({tag_url: payload})
                )
                self.assertEqual(report["errors"], 1)
                result = report["entries"][0]
                self.assertEqual(result["status"], "error")
                self.assertIn("error", result)
        with self.assertRaises(pu.UpstreamError):
            pu.watch_lock(
                make_lock(self.piper),
                api_url="http://api.github.com",
                fetcher=FakeFetcher({}),
            )
        with self.assertRaises(pu.UpstreamError):
            pu.watch_lock(
                make_lock(self.piper),
                debian_api_url="http://sources.debian.org",
                fetcher=FakeFetcher({}),
            )

    def test_per_entry_error_isolation_and_partial_report(self) -> None:
        rhvoice = make_entry(
            id="rhvoice-voice-packs",
            kind="data",
            repo="Ravino/voicego-engine-rhvoice",
            ref="voicepacks-v1",
            source_url="https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v1",
            build_recipe_id="rhvoice-voice-pack-release-v1",
            expected_artifacts=[],
        )
        espeak = make_entry(
            id="espeak-voice-packs",
            kind="data",
            repo="Ravino/voicego-engine-espeak",
            ref="voicepacks-v1",
            source_url="https://github.com/Ravino/voicego-engine-espeak/releases/tag/voicepacks-v1",
            build_recipe_id="espeak-voice-pack-release-v1",
            expected_artifacts=[],
        )
        rhvoice_url = "https://api.github.com/repos/Ravino/voicego-engine-rhvoice/releases/latest"
        espeak_url = "https://api.github.com/repos/Ravino/voicego-engine-espeak/releases/latest"
        fetcher = FakeFetcher(
            {
                self.piper_url: pu.UpstreamError("GitHub API HTTP 500 for x"),
                rhvoice_url: release_payload("voicepacks-v2"),
                espeak_url: release_payload("voicepacks-v1"),
            }
        )
        report = pu.watch_lock(
            make_lock(self.piper, rhvoice, espeak), fetcher=fetcher
        )
        self.assertTrue(report["changed"])
        self.assertEqual(report["errors"], 1)
        self.assertEqual(report["error_entries"], ["piper-voice-packs"])
        self.assertEqual(
            [entry["id"] for entry in report["entries"]],
            ["espeak-voice-packs", "piper-voice-packs", "rhvoice-voice-packs"],
        )
        by_id = {entry["id"]: entry for entry in report["entries"]}
        self.assertEqual(by_id["piper-voice-packs"]["status"], "error")
        self.assertIn("HTTP 500", by_id["piper-voice-packs"]["error"])
        self.assertEqual(by_id["espeak-voice-packs"]["status"], "ok")
        self.assertFalse(by_id["espeak-voice-packs"]["changed"])
        self.assertEqual(by_id["rhvoice-voice-packs"]["status"], "ok")
        self.assertTrue(by_id["rhvoice-voice-packs"]["changed"])
        self.assertEqual(by_id["rhvoice-voice-packs"]["observed_ref"], "voicepacks-v2")
        self.assertEqual(
            [url for url, _ in fetcher.calls],
            [espeak_url, self.piper_url, rhvoice_url],
        )

    def test_entry_selection(self) -> None:
        rhvoice = make_entry(
            id="rhvoice-voice-packs",
            kind="data",
            repo="Ravino/voicego-engine-rhvoice",
            ref="voicepacks-v1",
            source_url="https://github.com/Ravino/voicego-engine-rhvoice/releases/tag/voicepacks-v1",
            build_recipe_id="rhvoice-voice-pack-release-v1",
            expected_artifacts=[],
        )
        url = "https://api.github.com/repos/Ravino/voicego-engine-rhvoice/releases/latest"
        fetcher = FakeFetcher({url: release_payload("voicepacks-v1")})
        report = pu.watch_lock(
            make_lock(self.piper, rhvoice),
            fetcher=fetcher,
            entry_ids=["rhvoice-voice-packs"],
        )
        self.assertEqual(
            [entry["id"] for entry in report["entries"]], ["rhvoice-voice-packs"]
        )
        self.assertEqual([call[0] for call in fetcher.calls], [url])
        with self.assertRaises(pu.LockError):
            pu.watch_lock(
                make_lock(self.piper),
                fetcher=FakeFetcher({}),
                entry_ids=["does-not-exist"],
            )

    def test_default_fetcher_error_paths_offline(self) -> None:
        headers = {"User-Agent": "test"}
        http_error = urllib.error.HTTPError(
            "https://api.github.com/x", 403, "Forbidden", None, None
        )
        with mock.patch("urllib.request.urlopen", side_effect=http_error):
            with self.assertRaises(pu.UpstreamError) as ctx:
                pu._fetch_json("https://api.github.com/x", headers)
        self.assertIn("HTTP 403", str(ctx.exception))

        not_found = urllib.error.HTTPError(
            "https://api.github.com/x", 404, "Not Found", None, None
        )
        with mock.patch("urllib.request.urlopen", side_effect=not_found):
            with self.assertRaises(pu.UpstreamNotFoundError) as ctx:
                pu._fetch_json("https://api.github.com/x", headers)
        self.assertIn("HTTP 404", str(ctx.exception))

        with mock.patch("urllib.request.urlopen", side_effect=urllib.error.URLError("dns")):
            with self.assertRaises(pu.UpstreamError) as ctx:
                pu._fetch_json("https://api.github.com/x", headers)
        self.assertIn("request failed", str(ctx.exception))

        class Response:
            def __enter__(self) -> "Response":
                return self

            def __exit__(self, *args: object) -> None:
                return None

            def read(self) -> bytes:
                return b"{not-json"

        with mock.patch("urllib.request.urlopen", return_value=Response()):
            with self.assertRaises(pu.UpstreamError) as ctx:
                pu._fetch_json("https://api.github.com/x", headers)
        self.assertIn("invalid JSON", str(ctx.exception))

    def test_output_is_deterministic_json_and_markdown(self) -> None:
        observed = [
            observed_asset("en_US-amy-low-1.1.0.tar.gz", self.amy),
            observed_asset("ru_RU-irina-medium-1.1.0.tar.gz", self.irina),
            {
                "name": "uncurated-extra-1.1.0.tar.gz",
                "browser_download_url": "https://github.com/x/extra.tar.bz2",
                "size": 1,
            },
        ]
        lock = make_lock(self.piper)
        fetcher = FakeFetcher({self.piper_url: release_payload("voicepacks-v1", observed)})
        report = pu.watch_lock(lock, fetcher=fetcher)
        report2 = pu.watch_lock(
            lock,
            fetcher=FakeFetcher({self.piper_url: release_payload("voicepacks-v1", observed)}),
        )
        json_text = pu.render_watch_json(report)
        self.assertEqual(json_text, pu.render_watch_json(report2))
        self.assertTrue(json_text.endswith("\n"))
        parsed = json.loads(json_text)
        self.assertEqual(parsed["schema_version"], 1)
        self.assertTrue(parsed["changed"])
        self.assertEqual(list(parsed["entries"][0]["assets_added"]), ["uncurated-extra-1.1.0.tar.gz"])
        md_text = pu.render_summary_md(report)
        self.assertEqual(md_text, pu.render_summary_md(report2))
        self.assertIn("# Plugin upstream watch", md_text)
        self.assertIn("- Changed: yes", md_text)
        self.assertIn("### piper-voice-packs", md_text)
        self.assertIn(
            '- assets_added: `["uncurated-extra-1.1.0.tar.gz"]`', md_text
        )
        self.assertIn("- observed_ref: `voicepacks-v1`", md_text)

    def test_summary_markdown_truncates_and_sanitizes_untrusted_strings(self) -> None:
        assets = []
        for index in range(15):
            name = f"extra-{index:02d}.tar.bz2"
            if index == 0:
                name = "evil`</code>\n<script>alert(1)</script>@everyone" + "x" * 200
            assets.append(
                {
                    "name": name,
                    "browser_download_url": "https://github.com/x/" + name,
                    "size": 5,
                    "digest": "sha256:" + "e" * 64,
                }
            )
        report = pu.watch_lock(
            make_lock(self.piper),
            fetcher=FakeFetcher(
                {self.piper_url: release_payload("voicepacks-v1", assets)}
            ),
        )
        md_text = pu.render_summary_md(report)
        self.assertIn("(+5 more; see JSON artifact)", md_text)
        self.assertIn("...(truncated)", md_text)
        # Untrusted names stay inside code spans: no raw HTML, no injected
        # newlines, and the dynamic fence outruns embedded backticks.
        self.assertNotIn("\n<script>", md_text)
        self.assertIn(
            '``["evil`</code>\\n<script>alert(1)</script>@everyone', md_text
        )
        self.assertIn('- assets_added: ``', md_text)
        # Error strings are sanitized the same way.
        error_report = {
            "schema_version": 1,
            "changed": False,
            "errors": 1,
            "error_entries": ["bad"],
            "pending_pin": {
                "pending_entries": [],
                "pending_artifacts": [],
                "pending_inputs": [],
                "total": 0,
            },
            "entries": [
                {
                    "id": "bad",
                    "status": "error",
                    "error": "boom\n## injected `title` <img src=x>",
                    "locked_ref": "1.0.0",
                    "observed_ref": None,
                    "changed": False,
                    "assets_added": [],
                    "assets_removed": [],
                    "assets_changed": [],
                    "needs_pin_artifacts": [],
                    "needs_pin_inputs": [],
                }
            ],
        }
        error_md = pu.render_summary_md(error_report)
        self.assertIn("## Errors", error_md)
        self.assertNotIn("\n## injected", error_md)
        self.assertIn("``boom ## injected `title` <img src=x>``", error_md)

        with mock.patch.object(pu, "SUMMARY_MAX_LENGTH", 300):
            capped = pu.render_summary_md(report)
        self.assertLessEqual(len(capped), 300)
        self.assertTrue(
            capped.endswith("... (summary truncated; see JSON artifact)\n")
        )

    def test_summary_truncates_long_id_and_input_lists(self) -> None:
        entry = make_entry(
            id="sample-debian-data",
            kind="data",
            repo="debian/sample",
            ref="1.0.0",
            source_url="https://tracker.debian.org/pkg/sample",
            watched="debian",
            artifact_source="built",
            build_recipe_id="sample-debian-build-v1",
            expected_artifacts=[
                {
                    "id": "sample-debian-data",
                    "archive": "sample-debian-data-1.0.0.tar.gz",
                    "sha256": None,
                    "size": None,
                    "needs_pin": True,
                }
            ],
        )
        report = pu.watch_lock(
            make_lock(entry),
            fetcher=FakeFetcher(
                {
                    "https://sources.debian.org/api/src/sample/": {
                        "package": "sample",
                        "versions": [{"version": "1.0.0+dfsg-1"}],
                    }
                }
            ),
        )
        md_text = pu.render_summary_md(report)
        self.assertIn("- Pending pins: 1", md_text)
        self.assertIn("## Pending pins", md_text)
        self.assertIn("sample-debian-data:sample-debian-data", md_text)
        self.assertIn('- needs_pin_artifacts: `["sample-debian-data"]`', md_text)

    def test_watch_cli_writes_outputs_and_handles_errors(self) -> None:
        observed = [
            observed_asset("en_US-amy-low-1.1.0.tar.gz", self.amy),
            observed_asset("ru_RU-irina-medium-1.1.0.tar.gz", self.irina),
        ]
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            lock_path = root / "lock.json"
            lock_path.write_text(
                json.dumps(make_lock(self.piper), indent=2, sort_keys=True) + "\n",
                encoding="utf-8",
            )
            out_path = root / "build" / "upstreams-watch" / "diff.json"
            md_path = root / "build" / "upstreams-watch" / "summary.md"
            fetcher = FakeFetcher(
                {self.piper_url: release_payload("voicepacks-v1", observed)}
            )
            stdout = io.StringIO()
            with contextlib.redirect_stdout(stdout):
                code = pu.main(
                    [
                        "watch",
                        "--lock",
                        str(lock_path),
                        "--out",
                        str(out_path),
                        "--summary-md",
                        str(md_path),
                    ],
                    fetcher=fetcher,
                )
            self.assertEqual(code, 0)
            self.assertIn("changed=no", stdout.getvalue())
            report = json.loads(out_path.read_text(encoding="utf-8"))
            self.assertFalse(report["changed"])
            self.assertIn("# Plugin upstream watch", md_path.read_text(encoding="utf-8"))

            # Per-entry API errors still produce a partial report and exit 0;
            # the workflow fails closed after opening/updating the issue.
            error_out = root / "error.json"
            error_md = root / "error.md"
            stdout = io.StringIO()
            with contextlib.redirect_stdout(stdout):
                code = pu.main(
                    [
                        "watch",
                        "--lock",
                        str(lock_path),
                        "--out",
                        str(error_out),
                        "--summary-md",
                        str(error_md),
                    ],
                    fetcher=FakeFetcher(
                        {self.piper_url: pu.UpstreamError("GitHub API HTTP 500 for x")}
                    ),
                )
            self.assertEqual(code, 0)
            self.assertIn("errors=1", stdout.getvalue())
            self.assertIn("changed=no", stdout.getvalue())
            report = json.loads(error_out.read_text(encoding="utf-8"))
            self.assertEqual(report["errors"], 1)
            self.assertEqual(report["error_entries"], ["piper-voice-packs"])
            self.assertEqual(report["entries"][0]["status"], "error")
            self.assertIn("HTTP 500", report["entries"][0]["error"])
            self.assertIn("## Errors", error_md.read_text(encoding="utf-8"))

            # Unknown --entry ids are rejected before any network call and do
            # not leave a half-written report.
            missing_out = root / "missing.json"
            stderr = io.StringIO()
            with contextlib.redirect_stderr(stderr):
                code = pu.main(
                    [
                        "watch",
                        "--lock",
                        str(lock_path),
                        "--out",
                        str(missing_out),
                        "--entry",
                        "does-not-exist",
                    ],
                    fetcher=FakeFetcher({}),
                )
            self.assertEqual(code, 1)
            self.assertIn("unknown entry id", stderr.getvalue())
            self.assertFalse(missing_out.exists())

            # --entry limits the watch to the selected entry.
            selected_out = root / "selected.json"
            stdout = io.StringIO()
            with contextlib.redirect_stdout(stdout):
                code = pu.main(
                    [
                        "watch",
                        "--lock",
                        str(lock_path),
                        "--out",
                        str(selected_out),
                        "--entry",
                        "piper-voice-packs",
                    ],
                    fetcher=FakeFetcher(
                        {self.piper_url: release_payload("voicepacks-v1", observed)}
                    ),
                )
            self.assertEqual(code, 0)
            selected = json.loads(selected_out.read_text(encoding="utf-8"))
            self.assertEqual(
                [entry["id"] for entry in selected["entries"]], ["piper-voice-packs"]
            )


if __name__ == "__main__":
    unittest.main()
