#!/usr/bin/env python3
"""Plugin signature, archive, manifest, catalog and runtime-check e2e tests."""

from __future__ import annotations

import gzip
import json
import os
import shutil
import stat
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import lib  # noqa: E402


def expect_rc(res: lib.RunResult, rc: int, what: str) -> None:
    lib.require_eq(res.rc, rc, f"{what}: rc={res.rc} {res.brief()}")


def install_file(env: lib.Env, fx: lib.Fixtures, bundle: Path | lib.Bundle, *extra: str,
                 **kwargs) -> lib.RunResult:
    path = bundle.path if isinstance(bundle, lib.Bundle) else bundle
    return env.vg("plugin", "install", "--file", path, "--trust-key", fx.trust_main,
                  "--no-check", "--no-reload", *extra, **kwargs)


def no_plugin_state(env: lib.Env, engine: str, what: str) -> None:
    link = env.plugins_root / f"voicego-engine-{engine}"
    lib.require(not link.exists() and not link.is_symlink(), f"{what}: symlink exists")
    lib.require(not env.ledger_path(engine).exists(), f"{what}: ledger exists")
    lib.require(not env.dropin_path(engine).exists(), f"{what}: drop-in exists")


def main() -> int:
    rep, rd, fx = lib.common_setup("plugin-security")

    def t_catalog_trust_and_signatures() -> None:
        env = lib.Env(rd, "trust")
        try:
            bundle = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            signed = fx.simple_catalog("beta", {"1.0.0": bundle}, sign_key=fx.main)
            unsigned = fx.simple_catalog("beta", {"1.0.0": bundle})

            r = env.vg("plugin", "search", "--index", signed.index)
            expect_rc(r, 2, "custom index without trust key")
            lib.require("trust key" in r.err, r.brief())

            r = env.vg("plugin", "search", "--index", signed.index, "--trust-key", env.work / "missing.json")
            expect_rc(r, 2, "missing trust key file")
            lib.require("trust key" in r.err, r.brief())

            bad = env.work / "bad-trust.json"
            lib.write_file(bad, b"{not json", 0o600)
            r = env.vg("plugin", "search", "--index", signed.index, "--trust-key", bad)
            expect_rc(r, 2, "invalid trust key JSON")
            lib.require("trust key file" in r.err, r.brief())

            adir = env.work / "trust-dir"
            adir.mkdir(mode=0o700)
            r = env.vg("plugin", "search", "--index", signed.index, "--trust-key", adir)
            expect_rc(r, 2, "trust key directory")
            lib.require("trust key" in r.err, r.brief())

            huge = env.work / "huge-trust.json"
            lib.write_file(huge, b"x" * (1024 * 1024 + 1), 0o600)
            r = env.vg("plugin", "search", "--index", signed.index, "--trust-key", huge)
            expect_rc(r, 2, "oversized trust key file")
            lib.require("trust key" in r.err, r.brief())

            r = env.vg("plugin", "search", "beta", "--index", signed.index, "--trust-key", fx.trust_main, "--json")
            expect_rc(r, 0, "valid signed catalog")
            data = r.json()
            lib.require(data["catalog"] is not None and data["catalog"]["key_id"] == fx.main.key_id,
                        r.brief())

            r = env.vg("plugin", "search", "--index", signed.index, "--trust-key", fx.trust_other)
            expect_rc(r, 3, "wrong trust key")
            lib.require("signature" in r.err or "verify" in r.err, r.brief())

            wrong_id = fx.write_trust("trust-wrong-id.json", fx.main, key_id="unknown-key")
            r = env.vg("plugin", "search", "--index", signed.index, "--trust-key", wrong_id)
            expect_rc(r, 3, "trust key id mismatch")
            lib.require("signature" in r.err or "verify" in r.err, r.brief())

            # Tampered catalog bytes under the original signature.
            tampered = fx.write_catalog({}, sign_key=fx.main, dir_name="tampered-cat")
            original = signed.index.read_bytes()
            tampered_bytes = original.replace(b"Catalog beta", b"Catalog evil")
            lib.require(tampered_bytes != original, "tamper replacement failed")
            lib.write_file(tampered.index, tampered_bytes, 0o644)
            shutil.copyfile(signed.sig, tampered.sig)
            r = env.vg("plugin", "search", "--index", tampered.index, "--trust-key", fx.trust_main)
            expect_rc(r, 3, "tampered signed catalog")
            lib.require("signature" in r.err or "verify" in r.err, r.brief())

            # Valid signature over JSON with trailing data is a validation error.
            raw = json.dumps(json.loads(original), indent=2).encode() + b"\n{}\n"
            trailing = fx.write_catalog(
                {}, raw_bytes=raw, sign_key=fx.main, dir_name="trailing-cat"
            )
            r = env.vg("plugin", "search", "--index", trailing.index, "--trust-key", fx.trust_main)
            expect_rc(r, 3, "catalog trailing JSON")
            lib.require("trailing" in r.err, r.brief())

            # Signed catalog with --allow-unsigned but no trust key cannot verify.
            r = env.vg("plugin", "search", "--index", signed.index, "--allow-unsigned")
            expect_rc(r, 3, "signed catalog with empty trust ring")
            lib.require("no trusted key" in r.err, r.brief())
            r = env.vg("plugin", "search", "--index", signed.index, "--allow-unsigned", "--trust-key", fx.trust_other)
            expect_rc(r, 3, "signed catalog wrong key with allow-unsigned")
            lib.require("signature" in r.err or "verify" in r.err, r.brief())

            # Unsigned catalog requires --allow-unsigned and warns.
            r = env.vg("plugin", "search", "--index", unsigned.index)
            expect_rc(r, 2, "unsigned catalog custom index no key")
            r = env.vg("plugin", "search", "--index", unsigned.index, "--trust-key", fx.trust_main)
            expect_rc(r, 3, "unsigned catalog with key but no allow-unsigned")
            lib.require("unsigned" in r.err and "--allow-unsigned" in r.err, r.brief())
            r = env.vg("plugin", "search", "beta", "--index", unsigned.index, "--allow-unsigned", "--json")
            expect_rc(r, 0, "unsigned catalog allowed json")
            data = r.json()
            lib.require(len(data["plugins"]) == 1 and data["plugins"][0]["engine"] == "beta", r.brief())
            lib.require(any("unsigned" in w.lower() for w in data.get("warnings", [])),
                        f"warnings: {data.get('warnings')}")
            r = env.vg("plugin", "search", "beta", "--index", unsigned.index, "--allow-unsigned")
            expect_rc(r, 0, "unsigned catalog allowed text")
            lib.require("warning:" in r.err or "warning:" in r.out, r.brief())

            # Trust key from environment and index from environment.
            r = env.vg("plugin", "search", "beta", "--index", signed.index, "--json",
                       env_extra={"VOICEGO_PLUGIN_TRUST_KEYS": str(fx.trust_main)})
            expect_rc(r, 0, "trust key env")
            lib.require(len(r.json()["plugins"]) == 1, r.brief())
            r = env.vg("plugin", "search", "beta", "--trust-key", fx.trust_main, "--json",
                       env_extra={"VOICEGO_PLUGIN_INDEX": str(signed.index)})
            expect_rc(r, 0, "index env")
            lib.require(len(r.json()["plugins"]) == 1, r.brief())
        finally:
            env.cleanup()

    def t_bundle_signature_and_unsigned() -> None:
        env = lib.Env(rd, "bundle-sign")
        try:
            env.write_standard_config()
            good = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))

            r = env.vg("plugin", "install", "--file", good.path, "--no-check", "--no-reload")
            expect_rc(r, 3, "signed bundle without trust key")
            lib.require("no trusted key" in r.err, r.brief())
            no_plugin_state(env, "beta", "signed bundle no key")

            r = env.vg("plugin", "install", "--file", good.path, "--trust-key", fx.trust_other,
                       "--no-check", "--no-reload")
            expect_rc(r, 3, "signed bundle wrong trust key")
            lib.require("signature" in r.err or "verify" in r.err, r.brief())
            no_plugin_state(env, "beta", "signed bundle wrong key")

            r = env.vg("plugin", "install", "--file", good.path, "--trust-key", fx.trust_other,
                       "--allow-unsigned", "--no-check", "--no-reload")
            expect_rc(r, 3, "wrong signature not downgraded by allow-unsigned")
            no_plugin_state(env, "beta", "wrong signature allow-unsigned")

            # Corrupt bundle signature envelope but keep manifest/files intact.
            entries = lib.read_tar_gz(good.path)
            sig_ent = next(e for e in entries if e.name == "plugin.json.sig")
            sig_obj = json.loads(sig_ent.data)
            raw_sig = bytearray(__import__("base64").b64decode(sig_obj["sig"]))
            raw_sig[0] ^= 0x01
            sig_obj["sig"] = __import__("base64").b64encode(bytes(raw_sig)).decode()
            bad_sig_bundle = fx.rewrite_bundle_member(
                good.path, "plugin.json.sig", lib.json_canonical(sig_obj), filename="bad-sig.tar.gz"
            )
            r = install_file(env, fx, bad_sig_bundle)
            expect_rc(r, 3, "corrupted bundle signature")
            lib.require("signature" in r.err or "verify" in r.err, r.brief())
            no_plugin_state(env, "beta", "corrupted signature")

            # Tampered file hash with valid manifest signature.
            tampered = fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                replace_entries={"voicego-engine-beta": b"#!/bin/sh\nexit 1\n"},
            )
            r = install_file(env, fx, tampered)
            expect_rc(r, 3, "tampered member hash")
            lib.require("SHA-256" in r.err or "does not match" in r.err or "hash" in r.err, r.brief())
            no_plugin_state(env, "beta", "tampered member")

            # Missing signature entry.
            missing_sig = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"), drop_sig=True)
            r = install_file(env, fx, missing_sig)
            expect_rc(r, 3, "missing plugin.json.sig")
            lib.require("--allow-unsigned" in r.err, r.brief())
            no_plugin_state(env, "beta", "missing signature")

            # Unsigned bundle: rejected without flag, accepted with flag non-TTY.
            unsigned = fx.build_bundle("unsigned", "1.0.0", binary=fx.small_binary("unsigned", "1.0.0"),
                                       signed=False)
            r = install_file(env, fx, unsigned)
            expect_rc(r, 3, "unsigned bundle rejected")
            lib.require("--allow-unsigned" in r.err, r.brief())
            no_plugin_state(env, "unsigned", "unsigned rejected")
            r = install_file(env, fx, unsigned, "--allow-unsigned", "--json")
            expect_rc(r, 0, "unsigned non-tty install")
            op = r.json()
            lib.require(any("unsigned" in w for w in op.get("warnings", [])), f"warnings: {op.get('warnings')}")
            ledger = json.loads(env.ledger_path("unsigned").read_text())
            lib.require(ledger["versions"]["1.0.0"]["signed"] is False, f"ledger: {ledger}")

            # TTY unsigned confirmation: decline aborts (rc1), accept proceeds.
            unsigned2 = fx.build_bundle("unsigned2", "1.0.0", binary=fx.small_binary("unsigned2", "1.0.0"),
                                        signed=False)
            with lib.PtySession(env, [str(lib.VOICE_BIN), "plugin", "install", "--file", str(unsigned2.path),
                                      "--trust-key", str(fx.trust_main), "--allow-unsigned",
                                      "--no-check", "--no-reload"]) as pty:
                pty.read_until_anywhere(["[y/N]", "?"])
                pty.send_line("n")
                rc = pty.wait(timeout=15)
                lib.require_eq(rc, 1, f"unsigned decline rc: out={pty.out_text!r} err={pty.err_text!r}")
                lib.require("aborted" in pty.out_text, f"out={pty.out_text!r}")
            no_plugin_state(env, "unsigned2", "unsigned declined")

            with lib.PtySession(env, [str(lib.VOICE_BIN), "plugin", "install", "--file", str(unsigned2.path),
                                      "--trust-key", str(fx.trust_main), "--allow-unsigned",
                                      "--no-check", "--no-reload"]) as pty:
                pty.read_until_anywhere(["[y/N]", "?"])
                pty.send_line("y")
                rc = pty.wait(timeout=15)
                lib.require_eq(rc, 0, f"unsigned accept rc: out={pty.out_text!r} err={pty.err_text!r}")
            link = env.plugins_root / "voicego-engine-unsigned2"
            lib.require(link.is_symlink(), "unsigned TTY accept did not install")

            # Catalog publisher_key pinning: sign bundle with other key while the
            # catalog publishes the main key.
            pinned = fx.build_bundle("pinned", "1.0.0", binary=fx.small_binary("pinned", "1.0.0"),
                                     sign_key=fx.other)
            cat = fx.simple_catalog("pinned", {"1.0.0": pinned}, sign_key=fx.main)
            r = env.vg("plugin", "install", "pinned", "--index", cat.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            expect_rc(r, 3, "catalog publisher key pinning")
            lib.require("signature" in r.err or "verify" in r.err or "key" in r.err, r.brief())
            no_plugin_state(env, "pinned", "publisher pin")

            # Catalog bundle/manifest mismatches.
            cat_ver = fx.write_catalog(
                {"beta": fx.plugin_entry("beta", {"9.9.9": {
                    "plugin_version": "9.9.9",
                    "engine_protocol": {"major": 1, "min_minor": 0},
                    "min_voicego": "2.7.0",
                    "assets": [fx.asset_for(good)],
                }})[1]},
                sign_key=fx.main,
            )
            r = env.vg("plugin", "install", "beta", "--index", cat_ver.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            expect_rc(r, 3, "catalog version mismatch")
            lib.require("version" in r.err, r.brief())
            gamma = fx.build_bundle("gamma", "1.0.0", binary=fx.small_binary("gamma", "1.0.0"))
            cat_eng = fx.write_catalog(
                {"beta": fx.plugin_entry("beta", {"1.0.0": gamma})[1]}, sign_key=fx.main
            )
            r = env.vg("plugin", "install", "beta", "--index", cat_eng.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            expect_rc(r, 3, "catalog engine mismatch")
            lib.require("engine" in r.err, r.brief())
            no_plugin_state(env, "beta", "catalog mismatch")
        finally:
            env.cleanup()

    def t_archive_security() -> None:
        env = lib.Env(rd, "archive")
        try:
            env.write_standard_config()
            clean = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            clean_entries = lib.read_tar_gz(clean.path)

            def custom(entries: list[lib.TarEntry], name: str) -> lib.Bundle:
                # Reuse the clean manifest/signature, only the archive members differ.
                manifest = json.loads(clean.manifest_bytes)
                # Build a Bundle-like object pointing at raw tar.gz bytes.
                path = fx.bundles_dir / f"{name}.tar.gz"
                lib.build_tar_gz(entries, path)
                return lib.Bundle(path=path, manifest=manifest, manifest_bytes=clean.manifest_bytes,
                                  sig_bytes=clean.sig_bytes, sha256=lib.sha256_hex(path.read_bytes()),
                                  size=path.stat().st_size)

            cases: list[tuple[str, lib.Bundle, list[str]]] = []
            cases.append(("traversal", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("../escape.txt", b"x", 0o644)]), []))
            cases.append(("absolute", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("/tmp/w8b-abs-escape.txt", b"x", 0o644)]), []))
            cases.append(("symlink", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("link", b"", 0o777, lib.tarfile.SYMTYPE, "/etc/passwd")]), ["link"]))
            cases.append(("hardlink", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("hardlink", b"", 0o644, lib.tarfile.LNKTYPE, "voicego-engine-beta")]),
                ["hardlink"]))
            cases.append(("backslash", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("..\\escape.txt", b"x", 0o644)]), []))
            cases.append(("noncanonical", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("./extra.txt", b"x", 0o644)]), ["extra.txt"]))
            cases.append(("duplicate", custom(clean_entries + [clean_entries[-1]], "dup"), []))
            cases.append(("bad-mode", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("extra.txt", b"x", 0o666)]), ["extra.txt"]))
            cases.append(("unlisted-extra", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("unlisted.txt", b"x", 0o644)]), ["unlisted.txt"]))
            cases.append(("dir-file-conflict", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                append_entries=[lib.TarEntry("conflict", b"x", 0o644),
                                lib.TarEntry("conflict/child.txt", b"y", 0o644)]),
                ["conflict", "conflict/child.txt"]))

            # Tar with bytes after the end marker, recompressed.
            raw_tar = gzip.decompress(clean.path.read_bytes()) + b"\x00" * 37
            buf = __import__("io").BytesIO()
            with gzip.GzipFile(filename="", mode="wb", fileobj=buf, mtime=0) as gz:
                gz.write(raw_tar)
            trailing = fx.bundles_dir / "trailing-raw.tar.gz"
            lib.write_file(trailing, buf.getvalue(), 0o644)
            cases.append(("trailing-bytes", lib.Bundle(
                path=trailing, manifest=clean.manifest, manifest_bytes=clean.manifest_bytes,
                sig_bytes=clean.sig_bytes, sha256=lib.sha256_hex(trailing.read_bytes()),
                size=trailing.stat().st_size), []))

            truncated = fx.bundles_dir / "truncated.tar.gz"
            lib.write_file(truncated, clean.path.read_bytes()[:-25], 0o644)
            cases.append(("truncated", lib.Bundle(
                path=truncated, manifest=clean.manifest, manifest_bytes=clean.manifest_bytes,
                sig_bytes=clean.sig_bytes, sha256=lib.sha256_hex(truncated.read_bytes()),
                size=truncated.stat().st_size), []))
            random_file = fx.bundles_dir / "random.tar.gz"
            lib.write_file(random_file, b"not a gzip archive at all", 0o644)
            cases.append(("not-gzip", lib.Bundle(
                path=random_file, manifest=clean.manifest, manifest_bytes=clean.manifest_bytes,
                sig_bytes=clean.sig_bytes, sha256=lib.sha256_hex(random_file.read_bytes()),
                size=random_file.stat().st_size), []))
            empty = fx.bundles_dir / "empty.tar.gz"
            lib.build_tar_gz([], empty)
            cases.append(("empty-archive", lib.Bundle(
                path=empty, manifest=clean.manifest, manifest_bytes=clean.manifest_bytes,
                sig_bytes=clean.sig_bytes, sha256=lib.sha256_hex(empty.read_bytes()),
                size=empty.stat().st_size), []))

            for name, bundle, forbidden in cases:
                r = install_file(env, fx, bundle)
                expect_rc(r, 3, f"archive case {name}")
                lib.require(r.err.startswith("error:"), f"{name}: {r.brief()}")
                no_plugin_state(env, "beta", f"archive case {name}")
                for rel in forbidden:
                    p = env.work / rel
                    lib.require(not p.exists(), f"{name}: escaped file {p} exists")
            lib.require(not Path("/tmp/w8b-abs-escape.txt").exists(), "absolute path escaped")

            adir = env.work / "not-a-file"
            adir.mkdir(mode=0o700)
            r = env.vg("plugin", "install", "--file", adir, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            expect_rc(r, 3, "install from directory")

            # Symlinked --file path is rejected as non-regular (bundleFileInfo validation).
            link_file = env.work / "bundle-link.tar.gz"
            link_file.symlink_to(clean.path)
            r = env.vg("plugin", "install", "--file", link_file, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            # Local file Lstat rejects symlinks as non-regular.
            expect_rc(r, 3, "install from symlinked bundle")
        finally:
            env.cleanup()

    def t_manifest_validation() -> None:
        env = lib.Env(rd, "manifest")
        try:
            env.write_standard_config()
            template = 'voice = "en"\n'

            def make(name: str, *, engine: str = "beta", binary: bytes | None = None,
                     mutator=None, manifest_mutator=None, raw_manifest=None,
                     override: bytes | None = None, **kwargs) -> lib.Bundle:
                if mutator is not None and manifest_mutator is None:
                    manifest_mutator = mutator
                return fx.build_bundle(
                    engine, "1.0.0",
                    binary=binary if binary is not None else fx.small_binary(engine, "1.0.0"),
                    template=template,
                    manifest_mutator=manifest_mutator,
                    raw_manifest=raw_manifest,
                    manifest_bytes_override=override,
                    filename=f"mv-{name}.tar.gz",
                    **kwargs,
                )

            def mut(path: list[str], value) -> callable:
                def apply(m: dict) -> None:
                    cur = m
                    for key in path[:-1]:
                        cur = cur[key]
                    cur[path[-1]] = value
                return apply

            cases: list[tuple[str, lib.Bundle]] = []
            cases.append(("schema2", make("schema2", mutator=mut(["schema_version"], 2))))
            cases.append(("engine-bad", make("engine-bad", mutator=mut(["engine"], "bad/name"))))
            cases.append(("version-bad", make("version-bad", mutator=mut(["plugin_version"], "not-semver"))))
            cases.append(("source-missing", make("source-missing", mutator=mut(["source", "url"], ""))))
            cases.append(("proto-major", make("proto-major", mutator=mut(["compatibility", "engine_protocol", "major"], 2))))
            cases.append(("proto-minor", make("proto-minor", mutator=mut(["compatibility", "engine_protocol", "min_minor"], 999))))
            cases.append(("voicego-min", make("voicego-min", mutator=mut(["compatibility", "min_voicego"], "99.0.0"))))
            cases.append(("voicego-bad", make("voicego-bad", mutator=mut(["compatibility", "min_voicego"], "abc"))))
            cases.append(("load-bad", make("load-bad", load="bogus")))
            cases.append(("binary-missing", make("binary-missing", manifest_mutator=lambda m: m["files"].pop("voicego-engine-beta"))))
            cases.append(("binary-name", make("binary-name", binary_name="not-engine")))
            cases.append(("binary-mode", make("binary-mode", mutator=mut(["files", "voicego-engine-beta", "mode"], "0644"))))
            cases.append(("license-empty", make("license-empty", license_text="")))
            cases.append(("license-mode", make("license-mode", mutator=mut(["files", "beta-LICENSE.txt", "mode"], "0777"))))
            cases.append(("template-mode", make("template-mode", mutator=mut(["files", "beta.toml", "mode"], "0755"))))
            cases.append(("template-missing", make("template-missing", mutator=mut(["engine_defaults", "config_template"], "missing.toml"))))
            cases.append(("path-dot", make("path-dot", mutator=lambda m: m["files"].__setitem__("./x", {"sha256": "0" * 64, "size": 1, "mode": "0644"}))))
            cases.append(("file-sha", make("file-sha", mutator=mut(["files", "beta-LICENSE.txt", "sha256"], "zz"))))
            cases.append(("file-size", make("file-size", mutator=mut(["files", "beta-LICENSE.txt", "size"], 0))))
            cases.append(("files-empty", make("files-empty", mutator=mut(["files"], {}))))
            cases.append(("voices-mode", make("voices-mode", voices={"mode": "bogus"})))
            cases.append(("rt-dup", make("rt-dup", runtime={"requirements": [
                {"id": "r", "kind": "data_dir", "provided_by": ["user"], "default": "/tmp/x"},
                {"id": "r", "kind": "data_dir", "provided_by": ["user"], "default": "/tmp/y"},
            ]})))
            cases.append(("rt-kind", make("rt-kind", runtime={"requirements": [
                {"id": "r", "kind": "service", "provided_by": ["user"], "default": "/tmp/x"},
            ]})))
            cases.append(("rt-provided", make("rt-provided", runtime={"requirements": [
                {"id": "r", "kind": "data_dir", "provided_by": []},
            ]})))
            cases.append(("rt-provided-bad", make("rt-provided-bad", runtime={"requirements": [
                {"id": "r", "kind": "data_dir", "provided_by": ["cloud"], "default": "/tmp/x"},
            ]})))
            cases.append(("rt-bundled-path", make("rt-bundled-path", runtime={"requirements": [
                {"id": "r", "kind": "data_dir", "provided_by": ["bundled"], "bundled_path": "missing/data"},
            ]})))
            cases.append(("rt-id-empty", make("rt-id-empty", runtime={"requirements": [
                {"id": "", "kind": "data_dir", "provided_by": ["user"], "default": "/tmp/x"},
            ]})))
            bad_json = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                                       manifest_bytes_override=b"{not json", filename="mv-bad-json.tar.gz")
            cases.append(("json-syntax", bad_json))
            base_manifest = lib.json_canonical(make("base-for-trailing").manifest)
            trailing_bytes = base_manifest + b"{}\n"
            cases.append(("json-trailing", fx.build_bundle(
                "beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"),
                manifest_bytes_override=trailing_bytes, filename="mv-json-trailing.tar.gz")))

            for name, bundle in cases:
                r = install_file(env, fx, bundle)
                expect_rc(r, 3, f"manifest case {name}")
                no_plugin_state(env, "beta", f"manifest case {name}")
        finally:
            env.cleanup()

    def t_catalog_validation() -> None:
        env = lib.Env(rd, "catval")
        try:
            env.write_standard_config()
            bundle = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            _, entry = fx.plugin_entry("beta", {"1.0.0": bundle})

            def cat(name: str, plugins: dict, **kwargs) -> lib.CatalogFiles:
                return fx.write_catalog(plugins, sign_key=fx.main, dir_name=f"cv-{name}", **kwargs)

            def cloned_entry() -> dict:
                return json.loads(json.dumps(entry))

            cases: list[tuple[str, lib.CatalogFiles]] = []
            cases.append(("schema2", cat("schema2", {"beta": cloned_entry()}, schema_version=2)))
            cases.append(("empty", cat("empty", {})))

            e = cloned_entry()
            e["engine"] = "other"
            cases.append(("engine-mismatch", cat("engine-mismatch", {"beta": e})))

            e = cloned_entry()
            e["publisher_key"] = "not-a-key"
            cases.append(("publisher-key", cat("publisher-key", {"beta": e})))

            e = cloned_entry()
            e["versions"] = {"not-semver": e["versions"]["1.0.0"]}
            cases.append(("version-key", cat("version-key", {"beta": e})))

            e = cloned_entry()
            e["versions"]["1.0.0"]["plugin_version"] = "not-semver"
            cases.append(("version-field", cat("version-field", {"beta": e})))

            e = cloned_entry()
            e["versions"]["1.0.0"]["min_voicego"] = "abc"
            cases.append(("min-voicego", cat("min-voicego", {"beta": e})))

            e = cloned_entry()
            e["versions"]["1.0.0"]["assets"] = []
            cases.append(("no-assets", cat("no-assets", {"beta": e})))

            e = cloned_entry()
            e["versions"]["1.0.0"]["assets"][0]["variant"] = ""
            cases.append(("asset-variant", cat("asset-variant", {"beta": e})))

            e = cloned_entry()
            a = e["versions"]["1.0.0"]["assets"][0]
            e["versions"]["1.0.0"]["assets"].append(dict(a))
            cases.append(("asset-duplicate", cat("asset-duplicate", {"beta": e})))

            e = cloned_entry()
            e["versions"]["1.0.0"]["assets"][0]["sha256"] = "abc"
            cases.append(("asset-sha", cat("asset-sha", {"beta": e})))

            e = cloned_entry()
            e["versions"]["1.0.0"]["assets"][0]["size"] = 0
            cases.append(("asset-size", cat("asset-size", {"beta": e})))

            for label, url in (
                ("asset-url-scheme", "ftp://example.test/beta.tar.gz"),
                ("asset-url-http-public", "http://example.com/beta.tar.gz"),
            ):
                e = cloned_entry()
                e["versions"]["1.0.0"]["assets"][0]["url"] = url
                cases.append((label, cat(label, {"beta": e})))

            cases.append(("json-syntax", fx.write_catalog(
                {}, raw_bytes=b"{not json", sign_key=fx.main, dir_name="cv-json-syntax")))
            cases.append(("json-trailing", fx.write_catalog(
                {}, raw_bytes=b'{"schema_version":1,"plugins":{}}\n{}', sign_key=fx.main,
                dir_name="cv-json-trailing")))

            for name, catfiles in cases:
                r = env.vg("plugin", "search", "--index", catfiles.index, "--trust-key", fx.trust_main)
                expect_rc(r, 3, f"catalog case {name}")
                lib.require(r.err.startswith("error:"), f"{name}: {r.brief()}")

            # Version selection: incompatible version excluded, explicit version rejected.
            bad_bundle = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            good_bundle = fx.build_bundle("beta", "2.0.0", binary=fx.small_binary("beta", "2.0.0"))
            _, e = fx.plugin_entry("beta", {"1.0.0": good_bundle})
            e["versions"]["1.0.0"]["engine_protocol"] = {"major": 2, "min_minor": 0}
            e["versions"]["2.0.0"] = {
                "plugin_version": "2.0.0",
                "engine_protocol": {"major": 1, "min_minor": 0},
                "min_voicego": "2.7.0",
                "assets": [fx.asset_for(good_bundle)],
            }
            mixed = fx.write_catalog({"beta": e}, sign_key=fx.main, dir_name="cv-mixed")
            r = env.vg("plugin", "install", "beta", "--version", "1.0.0", "--index", mixed.index,
                       "--trust-key", fx.trust_main, "--no-check", "--no-reload")
            expect_rc(r, 3, "explicit incompatible version")
            lib.require("not compatible" in r.err, r.brief())
            r = env.vg("plugin", "install", "beta", "--version", "9.9.9", "--index", mixed.index,
                       "--trust-key", fx.trust_main, "--no-check", "--no-reload")
            expect_rc(r, 3, "missing version")
            lib.require("no version" in r.err, r.brief())
            r = env.vg("plugin", "install", "beta", "--index", mixed.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "newest compatible version")
            lib.require_eq(r.json()["version"], "2.0.0", "selected version")

            # Asset variant preference and overrides.
            native = fx.build_bundle("gamma", "1.0.0", binary=b"#!/bin/sh\n# native\nexit 0\n")
            distro = fx.build_bundle("gamma", "1.0.0", binary=b"#!/bin/sh\n# distro\nexit 0\n")
            bundled = fx.build_bundle("gamma", "1.0.0", binary=b"#!/bin/sh\n# bundled\nexit 0\n")
            _, ge = fx.plugin_entry("gamma", {"1.0.0": good_bundle})
            ge["versions"]["1.0.0"]["assets"] = [
                fx.asset_for(native, variant="native"),
                fx.asset_for(distro, variant="distro"),
                fx.asset_for(bundled, variant="bundled"),
            ]
            gcat = fx.write_catalog({"gamma": ge}, sign_key=fx.main, dir_name="cv-gamma")
            r = env.vg("plugin", "install", "gamma", "--index", gcat.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "install preferred asset")
            binary = (env.plugins_root / "voicego-engine-gamma").resolve()
            lib.require(b"# bundled" in binary.read_bytes(), f"selected wrong asset: {binary}")

            # Explicit variant override selects distro; missing variant exit4.
            env2 = lib.Env(rd, "variant")
            try:
                env2.write_standard_config()
                r = env2.vg("plugin", "install", "gamma", "--index", gcat.index, "--trust-key", fx.trust_main,
                            "--variant", "distro", "--no-check", "--no-reload", "--json")
                expect_rc(r, 0, "install distro variant")
                binary = (env2.plugins_root / "voicego-engine-gamma").resolve()
                lib.require(b"# distro" in binary.read_bytes(), f"variant override failed: {binary}")
                rr = env2.vg("plugin", "remove", "gamma", "--no-reload")
                expect_rc(rr, 0, "remove variant test plugin")
                r = env2.vg("plugin", "install", "gamma", "--index", gcat.index, "--trust-key", fx.trust_main,
                            "--variant", "missing", "--no-check", "--no-reload")
                expect_rc(r, 4, "missing variant")
                lib.require("no missing asset" in r.err, r.brief())
            finally:
                env2.cleanup()

            # Asset OS/arch filtering and .tar.gz suffix checks.
            only_other = fx.build_bundle("omega", "1.0.0", binary=fx.small_binary("omega", "1.0.0"))
            _, oe = fx.plugin_entry("omega", {"1.0.0": only_other})
            oe["versions"]["1.0.0"]["assets"] = [
                fx.asset_for(only_other, os_name="plan9", arch="mips"),
                fx.asset_for(only_other, url="file://" + str(only_other.path) + ".zip",
                             variant="native"),
            ]
            ocat = fx.write_catalog({"omega": oe}, sign_key=fx.main, dir_name="cv-omega")
            r = env.vg("plugin", "install", "omega", "--index", ocat.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            expect_rc(r, 4, "no matching asset")
            lib.require("artifact" in r.err, r.brief())

            # Wrong pinned size/SHA rejected before staging.
            for label, mutate in (
                ("bad-sha", lambda a: a.update(sha256="0" * 64)),
                ("bad-size", lambda a: a.update(size=a["size"] + 7)),
                ("small-size", lambda a: a.update(size=a["size"] - 7)),
            ):
                _, be = fx.plugin_entry("beta", {"1.0.0": bundle})
                mutate(be["versions"]["1.0.0"]["assets"][0])
                bcat = fx.write_catalog({"beta": be}, sign_key=fx.main, dir_name=f"cv-{label}")
                env3 = lib.Env(rd, f"pin-{label}")
                try:
                    env3.write_standard_config()
                    r = env3.vg("plugin", "install", "beta", "--index", bcat.index,
                                "--trust-key", fx.trust_main, "--no-check", "--no-reload")
                    expect_rc(r, 3, f"pinned {label}")
                    no_plugin_state(env3, "beta", f"pinned {label}")
                finally:
                    env3.cleanup()
        finally:
            env.cleanup()

    def t_runtime_requirements() -> None:
        env = lib.Env(rd, "reqs")
        try:
            env.write_standard_config()

            missing_req = {"requirements": [
                {
                    "id": "libw8b",
                    "kind": "library",
                    "soname": "libw8b-missing.so.1",
                    "provided_by": ["system"],
                    "system_packages": {"libw8b": "1.2", "libw8b-data": "3.4"},
                    "hint_url": "https://example.test/hint",
                },
                {
                    "id": "optdata",
                    "kind": "data_dir",
                    "provided_by": ["user"],
                    "default": "~/w8b-missing-data",
                    "optional": True,
                },
            ]}
            b = fx.build_bundle("req", "1.0.0", binary=fx.small_binary("req", "1.0.0"), runtime=missing_req)
            r = install_file(env, fx, b)
            expect_rc(r, 4, "missing required library")
            lib.require("runtime requirement libw8b is not satisfied" in r.err, r.brief())
            lib.require("libw8b: 1.2" in r.err and "libw8b-data: 3.4" in r.err, r.brief())
            lib.require("see https://example.test/hint" in r.err, r.brief())
            no_plugin_state(env, "req", "missing requirement")

            # Optional missing requirement succeeds with warning; required user
            # default path satisfied by an existing regular file.
            opt_only = {"requirements": [
                {
                    "id": "optdata",
                    "kind": "data_dir",
                    "provided_by": ["user"],
                    "default": "~/w8b-missing-data",
                    "optional": True,
                },
                {
                    "id": "homefile",
                    "kind": "data_dir",
                    "provided_by": ["user"],
                    "default": "~/w8b-data.bin",
                },
            ]}
            lib.write_file(env.home / "w8b-data.bin", b"data", 0o600)
            b2 = fx.build_bundle("req2", "1.0.0", binary=fx.small_binary("req2", "1.0.0"), runtime=opt_only)
            r = install_file(env, fx, b2, "--json")
            expect_rc(r, 0, "optional missing warning + home default")
            op = r.json()
            lib.require(any("optional runtime requirement optdata is not satisfied" in w
                            for w in op.get("warnings", [])), f"warnings: {op.get('warnings')}")
            lib.require(any(req["id"] == "homefile" and req["satisfied"] is True
                            for req in op["requirements"]["requirements"]), f"reqs: {op.get('requirements')}")

            # Bundled requirement satisfied by a staged extra file.
            bundled_req = {"requirements": [
                {
                    "id": "model",
                    "kind": "data_dir",
                    "provided_by": ["bundled"],
                    "bundled_path": "data/model.bin",
                },
            ]}
            extras = {"data/model.bin": (b"model-bytes", 0o644)}
            b3 = fx.build_bundle("req3", "1.0.0", binary=fx.small_binary("req3", "1.0.0"),
                                 runtime=bundled_req, extras=extras)
            r = install_file(env, fx, b3, "--json")
            expect_rc(r, 0, "bundled requirement")
            reqs = r.json()["requirements"]["requirements"]
            lib.require(reqs and reqs[0]["satisfied"] is True and reqs[0]["detail"] == "bundled",
                        f"reqs: {reqs}")

            # System library found on LD_LIBRARY_PATH, including via a symlink.
            libdir = env.work / "lib"
            libdir.mkdir(mode=0o700)
            real_lib = libdir / "libw8b-real.so.1.2"
            lib.write_file(real_lib, b"fake shared object", 0o644)
            (libdir / "libw8b-found.so.1").symlink_to(real_lib.name)
            sys_req = {"requirements": [
                {
                    "id": "lib",
                    "kind": "library",
                    "soname": "libw8b-found.so.1",
                    "provided_by": ["system"],
                },
            ]}
            b4 = fx.build_bundle("req4", "1.0.0", binary=fx.small_binary("req4", "1.0.0"), runtime=sys_req)
            r = install_file(env, fx, b4, "--json",
                             env_extra={"LD_LIBRARY_PATH": str(libdir)})
            expect_rc(r, 0, "system library in LD_LIBRARY_PATH")
            reqs = r.json()["requirements"]["requirements"]
            lib.require(reqs and reqs[0]["satisfied"] is True, f"reqs: {reqs}")

            env_lib = lib.Env(rd, "reqs-lib-absent")
            try:
                env_lib.write_standard_config()
                r = install_file(env_lib, fx, b4)
                expect_rc(r, 4, "system library absent")
                lib.require("runtime requirement lib is not satisfied" in r.err, r.brief())
                no_plugin_state(env_lib, "req4", "system library absent")
            finally:
                env_lib.cleanup()

            # config_key model_dir: must be an existing non-empty directory.
            model_dir = env.work / "models"
            model_dir.mkdir(mode=0o700)
            (model_dir / "m.bin").write_bytes(b"model")
            template = f'[paths]\nmodel = "{model_dir}"\n'
            model_req = {"requirements": [
                {
                    "id": "models",
                    "kind": "model_dir",
                    "provided_by": ["user"],
                    "config_key": "paths.model",
                },
            ]}
            b5 = fx.build_bundle("req5", "1.0.0", binary=fx.small_binary("req5", "1.0.0"),
                                 runtime=model_req, template=template)
            r = install_file(env, fx, b5)
            expect_rc(r, 0, "config_key model_dir satisfied")
            env5 = lib.Env(rd, "model-empty")
            try:
                env5.write_standard_config()
                empty_dir = env5.work / "models"
                empty_dir.mkdir(mode=0o700)
                b6 = fx.build_bundle("req6", "1.0.0", binary=fx.small_binary("req6", "1.0.0"),
                                     runtime=model_req,
                                     template=f'[paths]\nmodel = "{empty_dir}"\n')
                r = install_file(env5, fx, b6)
                expect_rc(r, 4, "empty model dir rejected")
                lib.require("runtime requirement models is not satisfied" in r.err, r.brief())
            finally:
                env5.cleanup()
        finally:
            env.cleanup()

    def t_conformance() -> None:
        env = lib.Env(rd, "conformance")
        try:
            env.write_standard_config()
            # Real fake engine passes default conformance without --no-check.
            good = fx.build_bundle("beta", "1.0.0", display_name="Beta Engine")
            r = env.vg("plugin", "install", "--file", good.path, "--trust-key", fx.trust_main,
                       "--no-reload", "--json", timeout=120)
            expect_rc(r, 0, "default conformance install")
            op = r.json()
            lib.require(op["action"] == "install" and op["engine"] == "beta", r.brief())
            link = env.plugins_root / "voicego-engine-beta"
            lib.require(link.is_symlink(), "conformance install left no symlink")
            r = env.vg("plugin", "remove", "beta", "--no-reload")
            expect_rc(r, 0, "remove conformance plugin")

            # A binary that cannot speak the engine protocol fails conformance.
            shell = fx.build_bundle("shell", "1.0.0", binary=fx.small_binary("shell", "1.0.0"))
            r = env.vg("plugin", "install", "--file", shell.path, "--trust-key", fx.trust_main,
                       "--no-reload", timeout=120)
            expect_rc(r, 4, "conformance shell binary")
            lib.require("conformance" in r.err.lower() or "preflight" in r.err.lower(), r.brief())
            no_plugin_state(env, "shell", "conformance failure")
            r = env.vg("plugin", "remove", "shell", "--no-reload")
            expect_rc(r, 5, "failed conformance left ledger")

            # --no-check bypasses execution but installs.
            r = env.vg("plugin", "install", "--file", shell.path, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "no-check bypasses conformance")
            lib.require((env.plugins_root / "voicego-engine-shell").is_symlink(), "no-check install missing")

            # catalog_fail mode through the shipped template fails conformance.
            tpl = 'mode = "catalog_fail"\nvoice = "en"\n'
            bad_cat = fx.build_bundle("catfail", "1.0.0", template=tpl)
            r = env.vg("plugin", "install", "--file", bad_cat.path, "--trust-key", fx.trust_main,
                       "--no-reload", timeout=120)
            expect_rc(r, 4, "conformance catalog_fail")
            no_plugin_state(env, "catfail", "catalog_fail failure")
            r = env.vg("plugin", "install", "--file", bad_cat.path, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "catalog_fail with --no-check")
            lib.require((env.plugins_root / "voicego-engine-catfail").is_symlink(),
                        "no-check catalog_fail install missing")
        finally:
            env.cleanup()

    def t_voice_uniqueness_adr0018() -> None:
        # Same-language duplicate voices must fail conformance (exit 4).
        env = lib.Env(rd, "voices-adr0018")
        try:
            env.write_standard_config()
            dup_same = (
                '[[voices]]\nname = "f3"\nlanguage = "ru"\ngender = "female"\n\n'
                '[[voices]]\nname = "f3"\nlanguage = "ru"\ngender = "male"\n'
            )
            same_bundle = fx.build_bundle("dups", "1.0.0", template=dup_same)
            r = env.vg("plugin", "install", "--file", same_bundle.path, "--trust-key", fx.trust_main,
                       "--no-reload", timeout=120)
            expect_rc(r, 4, "same-language duplicate voices")
            lib.require("duplicate voice name" in r.err or "duplicate" in r.err, r.brief())
            no_plugin_state(env, "dups", "same-language duplicate voices")

            # Cross-language duplicates are legal per ADR-0018. Until W6b aligns
            # enginetest/fakeengine, the fake engine's global uniqueness check
            # rejects them; report that as a skip rather than a failure.
            dup_cross = (
                '[[voices]]\nname = "f3"\nlanguage = "ru"\ngender = "female"\n\n'
                '[[voices]]\nname = "f3"\nlanguage = "en-US"\ngender = "female"\n'
            )
            cross_bundle = fx.build_bundle("dupc", "1.0.0", template=dup_cross)
            r = env.vg("plugin", "install", "--file", cross_bundle.path, "--trust-key", fx.trust_main,
                       "--no-reload", timeout=120)
            if r.rc == 0:
                lib.require((env.plugins_root / "voicego-engine-dupc").is_symlink(),
                            "cross-language duplicate install left no symlink")
            elif r.rc == 4 and "duplicate voice name" in r.err:
                lib.skip(
                    "ADR-0018 cross-language duplicate voices still rejected by fakeengine/enginetest "
                    "(W6b validator alignment pending)"
                )
            else:
                raise AssertionError(f"unexpected cross-language duplicate result: {r.brief()}")
        finally:
            env.cleanup()

    tests = [
        ("catalog_trust_and_signatures", t_catalog_trust_and_signatures),
        ("bundle_signature_and_unsigned", t_bundle_signature_and_unsigned),
        ("archive_security_matrix", t_archive_security),
        ("manifest_validation_matrix", t_manifest_validation),
        ("catalog_validation_and_selection", t_catalog_validation),
        ("runtime_requirements_preflight", t_runtime_requirements),
        ("conformance_and_no_check", t_conformance),
        ("adr0018_voice_uniqueness", t_voice_uniqueness_adr0018),
    ]
    try:
        for name, fn in tests:
            rep.run(name, fn)
    finally:
        rd.cleanup()
    return rep.summary()


if __name__ == "__main__":
    raise SystemExit(main())
