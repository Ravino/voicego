#!/usr/bin/env python3
"""End-to-end voicego plugin CLI lifecycle tests (ADR-0017)."""

from __future__ import annotations

import json
import os
import stat
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import lib  # noqa: E402


def expect_rc(res: lib.RunResult, rc: int, what: str) -> None:
    lib.require_eq(res.rc, rc, f"{what}: rc={res.rc} {res.brief()}")


def symlink_path(env: lib.Env, engine: str) -> Path:
    return env.plugins_root / f"voicego-engine-{engine}"


def expect_symlink(env: lib.Env, engine: str, version: str) -> None:
    link = symlink_path(env, engine)
    lib.require(link.is_symlink(), f"activation symlink missing: {link}")
    target = os.readlink(link)
    lib.require_eq(
        target,
        f"{engine}/{version}/voicego-engine-{engine}",
        f"symlink target for {engine}",
    )


def main() -> int:
    rep, rd, fx = lib.common_setup("plugin-lifecycle")

    def t_help_usage() -> None:
        env = lib.Env(rd, "help")
        try:
            r = env.vg("plugin")
            expect_rc(r, 2, "plugin no verb")
            lib.require("Usage: voicego plugin" in r.err, r.brief())
            r = env.vg("plugin", "--help")
            expect_rc(r, 0, "plugin --help")
            lib.require("Usage: voicego plugin <command>" in r.out, r.brief())
            r = env.vg("plugin", "help")
            expect_rc(r, 0, "plugin help")
            lib.require("Commands:" in r.out, r.brief())
            for sub in ("search", "list", "info", "install", "update", "remove", "rollback"):
                r = env.vg("plugin", sub, "--help")
                expect_rc(r, 0, f"{sub} --help")
                lib.require(f"usage: voicego plugin {sub}" in r.out, r.brief())
            r = env.vg("plugin", "frobnicate")
            expect_rc(r, 2, "unknown plugin command")
            lib.require("unknown plugin command" in r.err, r.brief())
            r = env.vg("plugin", "search", "--bogus")
            expect_rc(r, 2, "unknown flag")
            lib.require("unknown flag --bogus" in r.err, r.brief())
            r = env.vg("plugin", "search", "--color=rainbow")
            expect_rc(r, 2, "bad color")
            lib.require("invalid --color" in r.err, r.brief())
            cases = [
                (["plugin", "search", "a", "b"], 2, "usage: voicego plugin search"),
                (["plugin", "list", "extra"], 2, "usage: voicego plugin list"),
                (["plugin", "info"], 2, "usage: voicego plugin info"),
                (["plugin", "install"], 2, "usage: voicego plugin install"),
                (["plugin", "update"], 2, "usage: voicego plugin update"),
                (["plugin", "update", "--all", "beta"], 2, "usage: voicego plugin update"),
                (["plugin", "remove"], 2, "usage: voicego plugin remove"),
                (["plugin", "rollback"], 2, "usage: voicego plugin rollback"),
            ]
            for args, rc, needle in cases:
                r = env.vg(*args)
                expect_rc(r, rc, " ".join(args))
                lib.require(needle in r.err, f"{args}: {r.brief()}")
            r = env.vg("plugin", "install", "beta", "--file", "x.tar.gz")
            expect_rc(r, 2, "install both name and file")
            lib.require("either a plugin name or --file" in r.err, r.brief())
            r = env.vg("plugin", "install", "beta@1.0.0", "--version", "2.0.0")
            expect_rc(r, 2, "install conflicting versions")
            lib.require("conflicting versions" in r.err, r.brief())
            r = env.vg("plugin", "install", "beta", "--version", "notsemver")
            expect_rc(r, 2, "install bad version")
            lib.require("invalid version" in r.err, r.brief())
            r = env.vg("plugin", "update", "beta", "gamma", "--version", "1.0.0")
            expect_rc(r, 2, "update multi version")
            lib.require("--version requires a single" in r.err, r.brief())
            for args, rc, needle in (
                (["plugin", "install", "beta", "--wait", "0s"], 2, "--wait duration must be positive"),
                (["plugin", "install", "beta", "--wait", "soon"], 2, "invalid --wait duration"),
                (["plugin", "install", "beta", "--wait", "1s", "--no-wait"], 2, "mutually exclusive"),
            ):
                r = env.vg(*args)
                expect_rc(r, rc, " ".join(args))
                lib.require(needle in r.err, f"{args}: {r.brief()}")
            r = env.vg("plugin", "--json", "list", "--installed")
            expect_rc(r, 0, "leading --json list")
            lib.require(isinstance(r.json().get("plugins"), list), r.brief())
        finally:
            env.cleanup()

    def t_catalog_views() -> None:
        env = lib.Env(rd, "views")
        try:
            beta1 = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            beta2 = fx.build_bundle("beta", "2.0.0", binary=fx.small_binary("beta", "2.0.0"))
            gamma = fx.build_bundle("gamma", "3.0.0", binary=fx.small_binary("gamma", "3.0.0"))
            cat = fx.write_catalog(
                dict([fx.plugin_entry("beta", {"1.0.0": beta1, "2.0.0": beta2}, display_name="Beta Engine"),
                      fx.plugin_entry("gamma", {"3.0.0": gamma}, display_name="Gamma Engine")]),
                sign_key=fx.main,
            )
            idx = ["--index", cat.index, "--trust-key", fx.trust_main]
            r = env.vg("plugin", "search", "bet", *idx, "--json")
            expect_rc(r, 0, "search json")
            data = r.json()
            lib.require_eq(len(data["plugins"]), 1, "search matches")
            p = data["plugins"][0]
            lib.require_eq(p["engine"], "beta", "search engine")
            lib.require_eq(p["latest_version"], "2.0.0", "search latest")
            lib.require_eq(p["installed"], False, "search installed")
            lib.require(data["catalog"] is not None and data["catalog"]["key_id"] == fx.main.key_id,
                        f"catalog status: {data.get('catalog')}")
            r = env.vg("plugin", "search", "beta", *idx)
            expect_rc(r, 0, "search text")
            lib.require("beta\tBeta Engine\t2.0.0" in r.out, r.brief())
            r = env.vg("plugin", "list", "--available", *idx, "--json")
            expect_rc(r, 0, "list available")
            engines = {p["engine"] for p in r.json()["plugins"]}
            lib.require({"beta", "gamma"} <= engines, f"available engines: {engines}")
            r = env.vg("plugin", "info", "Gamma Engine", *idx)
            expect_rc(r, 0, "info display-name text")
            lib.require("Engine: gamma" in r.out and "Installed: no" in r.out, r.brief())
            r = env.vg("plugin", "info", "does-not-exist", *idx)
            expect_rc(r, 3, "info unknown")
            lib.require("not found" in r.err, r.brief())
        finally:
            env.cleanup()

    def t_install_lifecycle() -> None:
        env = lib.Env(rd, "install")
        try:
            env.write_standard_config()
            beta1 = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"), display_name="Beta Engine")
            beta2 = fx.build_bundle("beta", "2.0.0", binary=fx.small_binary("beta", "2.0.0"), display_name="Beta Engine")
            cat = fx.simple_catalog("beta", {"1.0.0": beta1, "2.0.0": beta2}, sign_key=fx.main)
            idx = ["--index", cat.index, "--trust-key", fx.trust_main]

            r = env.vg("plugin", "install", "beta", "--version", "1.0.0", *idx,
                       "--no-check", "--dry-run", "--json")
            expect_rc(r, 0, "dry-run catalog install")
            dry = r.json()
            lib.require(dry["dry_run"] is True, r.brief())
            lib.require(dry["plan"]["engine"] == "beta" and dry["plan"]["version"] == "1.0.0", r.brief())
            lib.require("--dry-run" in dry["reload"]["reason"], r.brief())
            lib.require(not symlink_path(env, "beta").exists() and not env.ledger_path("beta").exists(),
                        "dry-run changed state")

            r = env.vg("plugin", "install", "beta@1.0.0", *idx, "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "install from catalog")
            op = r.json()
            lib.require(op["action"] == "install" and op["engine"] == "beta" and op["version"] == "1.0.0",
                        r.brief())
            lib.require(op["changed"] is True, r.brief())
            lib.require(op["reload"]["skipped"] is True and "--no-reload" in op["reload"]["reason"], r.brief())
            expect_symlink(env, "beta", "1.0.0")
            binary = symlink_path(env, "beta").resolve()
            lib.require(binary.is_file() and os.access(binary, os.X_OK), f"binary not executable: {binary}")
            ledger_path = env.ledger_path("beta")
            lib.require(ledger_path.is_file(), "ledger missing")
            lib.require_eq(stat.S_IMODE(ledger_path.stat().st_mode), 0o600, "ledger mode")
            lib.require(env.dropin_path("beta").is_file(), "managed drop-in missing")
            cfg = env.engine_config_path("beta")
            lib.require(cfg.is_file(), "engine config not seeded")
            lib.require_eq(stat.S_IMODE(cfg.stat().st_mode), 0o600, "engine config mode")

            r = env.vg("plugin", "search", "beta", *idx, "--json")
            expect_rc(r, 0, "search after install")
            p = r.json()["plugins"][0]
            lib.require(p["installed"] is True and p["installed_version"] == "1.0.0" and
                        p["upgrade_available"] is True, f"search after install: {p}")
            r = env.vg("plugin", "info", "beta", *idx, "--json")
            expect_rc(r, 0, "info installed")
            info = r.json()
            lib.require(info["installed"] is True and info["active_version"] == "1.0.0" and
                        info["manifest"]["verified"] is True and info["config"]["dropin_exists"] is True,
                        f"info: {info}")
            r = env.vg("plugin", "info", "beta", *idx)
            expect_rc(r, 0, "info text")
            lib.require("Engine: beta" in r.out and "Installed: yes" in r.out, r.brief())

            r = env.vg("plugin", "install", "beta@1.0.0", *idx, "--no-check", "--no-reload")
            expect_rc(r, 5, "reinstall conflict")
            lib.require("already installed" in r.err and r.out == "", r.brief())

            # Local --file install path.
            delta = fx.build_bundle("delta", "1.2.3", binary=fx.small_binary("delta", "1.2.3"))
            r = env.vg("plugin", "install", "--file", delta.path, "--trust-key", fx.trust_main,
                       "--no-check", "--dry-run", "--json")
            expect_rc(r, 0, "dry-run local install")
            lib.require(r.json()["dry_run"] is True and not env.ledger_path("delta").exists(), r.brief())
            r = env.vg("plugin", "install", "--file", delta.path, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "local install")
            op = r.json()
            lib.require(op["action"] == "install" and op["engine"] == "delta" and
                        op["version"] == "1.2.3", r.brief())
            lib.require(op["source"]["kind"] == "local-file", f"source: {op.get('source')}")
            expect_symlink(env, "delta", "1.2.3")
            r = env.vg("plugin", "install", "--file", delta.path, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload")
            expect_rc(r, 5, "local reinstall conflict")
            lib.require("already installed" in r.err, r.brief())
            r = env.vg("plugin", "install", "--file", env.work / "missing.tar.gz",
                       "--trust-key", fx.trust_main, "--no-check", "--no-reload")
            expect_rc(r, 1, "missing local bundle")
            lib.require(r.err.startswith("error:"), r.brief())
        finally:
            env.cleanup()

    def t_root_entry_governance() -> None:
        # Root config entry enabled: install succeeds, no drop-in, warning emitted.
        env = lib.Env(rd, "root-govern")
        try:
            env.write_standard_config(defaults_engine="alpha", with_alpha_entry=True)
            bundle = fx.build_bundle("alpha", "1.0.0", binary=fx.small_binary("alpha", "1.0.0"))
            r = env.vg("plugin", "install", "--file", bundle.path, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "install governed root entry")
            op = r.json()
            lib.require(any("no drop-in" in w for w in op.get("warnings", [])), f"warnings: {op.get('warnings')}")
            lib.require(not env.dropin_path("alpha").exists(), "drop-in created despite root entry")
            lib.require(env.ledger_path("alpha").is_file(), "ledger missing")
            r = env.vg("plugin", "remove", "alpha", "--no-reload", "--json")
            expect_rc(r, 0, "remove governed root entry")
            op = r.json()
            lib.require(any("root config entry for alpha remains" in w for w in op.get("warnings", [])),
                        f"remove warnings: {op.get('warnings')}")
        finally:
            env.cleanup()

        # Root config entry disabled: install warns that the plugin will not run.
        env = lib.Env(rd, "root-disabled")
        try:
            alpha_cfg = env.engine_config_path("alpha")
            beta_cfg = env.engine_config_path("beta")
            env.write_standard_config(defaults_engine="beta", with_alpha_entry=False, extra=(
                '[[engines.engine]]\n'
                'name = "alpha"\n'
                'enabled = false\n'
                f'config = {json.dumps(str(alpha_cfg))}\n\n'
                '[[engines.engine]]\n'
                'name = "beta"\n'
                'enabled = true\n'
                f'config = {json.dumps(str(beta_cfg))}\n'
            ))
            lib.write_file(beta_cfg, 'voice = "en"\n', 0o600)
            bundle = fx.build_bundle("alpha", "1.0.0", binary=fx.small_binary("alpha", "1.0.0"))
            r = env.vg("plugin", "install", "--file", bundle.path, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "install disabled root entry")
            op = r.json()
            lib.require(any("disabled" in w for w in op.get("warnings", [])), f"warnings: {op.get('warnings')}")
            lib.require(not env.dropin_path("alpha").exists(), "drop-in created despite disabled root entry")
        finally:
            env.cleanup()

    def t_update_flow() -> None:
        env = lib.Env(rd, "update")
        try:
            env.write_standard_config()
            beta1 = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            beta2 = fx.build_bundle("beta", "2.0.0", binary=fx.small_binary("beta", "2.0.0"))
            gamma1 = fx.build_bundle("gamma", "1.0.0", binary=fx.small_binary("gamma", "1.0.0"))
            gamma2 = fx.build_bundle("gamma", "2.0.0", binary=fx.small_binary("gamma", "2.0.0"))
            cat = fx.write_catalog(
                dict([fx.plugin_entry("beta", {"1.0.0": beta1, "2.0.0": beta2}),
                      fx.plugin_entry("gamma", {"1.0.0": gamma1, "2.0.0": gamma2})]),
                sign_key=fx.main,
            )
            idx = ["--index", cat.index, "--trust-key", fx.trust_main]
            for eng in ("beta", "gamma"):
                r = env.vg("plugin", "install", eng, "--version", "1.0.0", *idx,
                           "--no-check", "--no-reload", "--json")
                expect_rc(r, 0, f"install {eng}")

            r = env.vg("plugin", "update", "beta", "--check", *idx, "--json")
            expect_rc(r, 0, "update check")
            batch = r.json()
            res = batch["results"][0]
            lib.require(res["action"] == "update-available" and res["available"] is True and
                        res["changed"] is False and "--check" in res["reload"]["reason"], r.brief())
            expect_symlink(env, "beta", "1.0.0")

            r = env.vg("plugin", "update", "beta", "--dry-run", *idx, "--json")
            expect_rc(r, 0, "update dry-run")
            res = r.json()["results"][0]
            lib.require(res["dry_run"] is True and res["changed"] is False and
                        res["plan"]["version_dir"] and "--dry-run" in res["reload"]["reason"], r.brief())
            expect_symlink(env, "beta", "1.0.0")

            r = env.vg("plugin", "update", "beta", *idx, "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "update beta")
            batch = r.json()
            res = batch["results"][0]
            lib.require(batch["changed"] == 1 and res["action"] == "updated" and
                        res["version"] == "2.0.0" and res["changed"] is True, r.brief())
            expect_symlink(env, "beta", "2.0.0")
            ledger = json.loads(env.ledger_path("beta").read_text())
            lib.require(ledger["active"] == "2.0.0" and ledger["previous"] == "1.0.0", f"ledger: {ledger}")

            r = env.vg("plugin", "update", "beta", *idx, "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "update up to date")
            res = r.json()["results"][0]
            lib.require(res["action"] == "up-to-date" and res["changed"] is False and
                        res["reload"]["reason"] == "nothing changed", r.brief())

            older = fx.write_catalog(
                dict([fx.plugin_entry("beta", {"1.0.0": beta1})]), sign_key=fx.main
            )
            r = env.vg("plugin", "update", "beta", "--index", older.index, "--trust-key", fx.trust_main,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "update older catalog")
            res = r.json()["results"][0]
            lib.require(any("is older than installed" in w for w in res.get("warnings", [])),
                        f"older catalog warnings: {res.get('warnings')}")
            expect_symlink(env, "beta", "2.0.0")

            r = env.vg("plugin", "update", "beta", "--version", "1.0.0", *idx,
                       "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "explicit downgrade")
            res = r.json()["results"][0]
            lib.require(res["action"] == "downgraded" and res["version"] == "1.0.0" and
                        res["previous_version"] == "2.0.0" and
                        "downgraded beta 2.0.0 -> 1.0.0" == res.get("message"), r.brief())
            expect_symlink(env, "beta", "1.0.0")
            ledger = json.loads(env.ledger_path("beta").read_text())
            lib.require(ledger["active"] == "1.0.0" and ledger["previous"] == "2.0.0", f"ledger: {ledger}")

            # update --all updates beta (rolled back) and gamma.
            r = env.vg("plugin", "update", "--all", *idx, "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "update all")
            batch = r.json()
            lib.require(len(batch["results"]) == 2 and batch["changed"] == 2, r.brief())
            expect_symlink(env, "beta", "2.0.0")
            expect_symlink(env, "gamma", "2.0.0")

            # Unknown plugin reported per-name and exits 5.
            r = env.vg("plugin", "update", "missing", *idx, "--no-check", "--no-reload", "--json")
            expect_rc(r, 5, "update unknown json")
            batch = r.json()
            lib.require(batch["failed"][0]["name"] == "missing" and
                        batch["failed"][0]["exit_code"] == 5 and r.err == "", r.brief())
            r = env.vg("plugin", "update", "missing", *idx, "--no-check", "--no-reload")
            expect_rc(r, 5, "update unknown text")
            lib.require("missing" in r.err and "not installed" in r.err, r.brief())

            # Partial batch failure keeps successful updates and returns failure code.
            r = env.vg("plugin", "update", "missing", "gamma", *idx,
                       "--no-check", "--no-reload", "--json")
            lib.require(r.rc != 0, f"partial failure rc: {r.brief()}")
            batch = r.json()
            lib.require(any(f["name"] == "missing" for f in batch.get("failed", [])), f"batch: {batch}")
            lib.require(any(x["engine"] == "gamma" for x in batch.get("results", [])), f"batch: {batch}")
        finally:
            env.cleanup()

        # Fresh environment: --all with no installed plugins is a no-op.
        env = lib.Env(rd, "update-empty")
        try:
            beta1 = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            cat = fx.simple_catalog("beta", {"1.0.0": beta1}, sign_key=fx.main)
            idx = ["--index", cat.index, "--trust-key", fx.trust_main]
            r = env.vg("plugin", "update", "--all", *idx)
            expect_rc(r, 0, "update all empty text")
            lib.require("No installed plugins to update." in r.out, r.brief())
            r = env.vg("plugin", "update", "--all", *idx, "--json")
            expect_rc(r, 0, "update all empty json")
            batch = r.json()
            lib.require(batch["action"] == "update" and batch["changed"] == 0 and
                        batch["results"] == [], r.brief())
        finally:
            env.cleanup()

    def t_rollback_flow() -> None:
        env = lib.Env(rd, "rollback")
        try:
            env.write_standard_config()
            beta1 = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            beta2 = fx.build_bundle("beta", "2.0.0", binary=fx.small_binary("beta", "2.0.0"))
            cat = fx.simple_catalog("beta", {"1.0.0": beta1, "2.0.0": beta2}, sign_key=fx.main)
            idx = ["--index", cat.index, "--trust-key", fx.trust_main]
            r = env.vg("plugin", "install", "beta@1.0.0", *idx, "--no-check", "--no-reload")
            expect_rc(r, 0, "install beta 1")
            r = env.vg("plugin", "rollback", "beta", "--no-check", "--no-reload")
            expect_rc(r, 5, "rollback no previous")
            lib.require("previous" in r.err, r.brief())
            r = env.vg("plugin", "rollback", "missing", "--no-check", "--no-reload")
            expect_rc(r, 5, "rollback not installed")
            lib.require("not installed" in r.err, r.brief())

            r = env.vg("plugin", "update", "beta", *idx, "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "update beta to 2")
            expect_symlink(env, "beta", "2.0.0")

            r = env.vg("plugin", "rollback", "beta", "--no-check", "--dry-run", "--json")
            expect_rc(r, 0, "rollback dry-run")
            op = r.json()
            lib.require(op["dry_run"] is True and
                        "dry-run: would roll back beta 2.0.0 -> 1.0.0" == op.get("message"),
                        r.brief())
            expect_symlink(env, "beta", "2.0.0")

            r = env.vg("plugin", "rollback", "beta", "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "rollback beta")
            op = r.json()
            lib.require(op["action"] == "rolled-back" and op["version"] == "1.0.0" and
                        op["previous_version"] == "2.0.0", r.brief())
            expect_symlink(env, "beta", "1.0.0")
            ledger = json.loads(env.ledger_path("beta").read_text())
            lib.require(ledger["active"] == "1.0.0" and ledger["previous"] == "2.0.0", f"ledger: {ledger}")

            # Rolling back again would swap back to 2.0.0; remove then update check.
            r = env.vg("plugin", "rollback", "beta", "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "rollback back to 2")
            expect_symlink(env, "beta", "2.0.0")
        finally:
            env.cleanup()

    def t_remove_flow() -> None:
        env = lib.Env(rd, "remove")
        try:
            env.write_standard_config()
            bundles = {}
            for eng, ver in (("beta", "1.0.0"), ("gamma", "1.0.0")):
                bundles[eng] = fx.build_bundle(eng, ver, binary=fx.small_binary(eng, ver))
            cat = fx.write_catalog(
                dict([fx.plugin_entry(e, {b.manifest["plugin_version"]: b}) for e, b in bundles.items()]),
                sign_key=fx.main,
            )
            idx = ["--index", cat.index, "--trust-key", fx.trust_main]
            for eng in ("beta", "gamma"):
                r = env.vg("plugin", "install", eng, *idx, "--no-check", "--no-reload")
                expect_rc(r, 0, f"install {eng}")
            cfg = env.engine_config_path("beta")
            lib.require(cfg.is_file(), "beta config missing")

            r = env.vg("plugin", "remove", "beta", "--dry-run", "--no-reload", "--json")
            expect_rc(r, 0, "remove dry-run")
            op = r.json()
            lib.require(op["dry_run"] is True and "dry-run: would remove beta" in op["message"], r.brief())
            lib.require(symlink_path(env, "beta").is_symlink() and env.ledger_path("beta").is_file(),
                        "remove dry-run changed state")

            r = env.vg("plugin", "remove", "beta", "--no-reload", "--json")
            expect_rc(r, 0, "remove beta")
            op = r.json()
            lib.require(op["action"] == "remove" and op["message"] == "removed beta (1.0.0)", r.brief())
            lib.require(not symlink_path(env, "beta").exists() and not env.ledger_path("beta").exists(),
                        "remove left symlink or ledger")
            lib.require(cfg.is_file(), "remove without purge deleted engine config")
            trash = env.plugins_root / ".trash"
            entries = list(trash.iterdir()) if trash.is_dir() else []
            lib.require(len(entries) == 1 and (entries[0] / "trash.json").is_file(),
                        f"trash entries: {entries}")

            r = env.vg("plugin", "uninstall", "gamma", "--no-reload")
            expect_rc(r, 0, "uninstall alias")
            lib.require("removed gamma (1.0.0)" in r.out, r.brief())

            r = env.vg("plugin", "remove", "beta", "--no-reload")
            expect_rc(r, 5, "remove not installed")
            lib.require("not installed" in r.err, r.brief())

            # Reinstall beta then purge flows.
            r = env.vg("plugin", "install", "beta", *idx, "--no-check", "--no-reload")
            expect_rc(r, 0, "reinstall beta")
            r = env.vg("plugin", "remove", "beta", "--purge", "--no-reload")
            expect_rc(r, 2, "purge non-tty without yes")
            lib.require("--yes or --force is required for --purge" in r.err, r.brief())
            lib.require(symlink_path(env, "beta").is_symlink(), "rejected purge changed state")

            lib.write_file(cfg, 'voice = "de"\n', 0o600)
            r = env.vg("plugin", "remove", "beta", "--purge", "--yes", "--no-reload")
            expect_rc(r, 5, "purge modified config without force")
            lib.require("modified since install" in r.err, r.brief())
            lib.require(cfg.is_file(), "rejected purge deleted modified config")

            # TTY decline aborts without changes.
            with lib.PtySession(env, [str(lib.VOICE_BIN), "plugin", "remove", "beta",
                                      "--purge", "--no-reload"]) as pty:
                pty.read_until_anywhere(["?", "[y/N]"])
                pty.send_line("n")
                rc = pty.wait(timeout=15)
                lib.require_eq(rc, 1, f"purge TTY decline rc: out={pty.out_text!r} err={pty.err_text!r}")
                lib.require("aborted" in pty.out_text, f"out={pty.out_text!r}")
            lib.require(symlink_path(env, "beta").is_symlink() and cfg.is_file(),
                        "declined purge changed state")

            r = env.vg("plugin", "remove", "beta", "--purge", "--force", "--yes", "--no-reload", "--json")
            expect_rc(r, 0, "forced purge")
            op = r.json()
            lib.require(op["message"] == "removed beta (1.0.0) and deleted engine config", r.brief())
            lib.require(not cfg.exists(), "forced purge kept config")
            lib.require(any("deleting operator-modified engine config" in w for w in op.get("warnings", [])),
                        f"warnings: {op.get('warnings')}")
            trash_after = list(trash.iterdir()) if trash.is_dir() else []
            lib.require(not trash_after, f"trash not cleaned: {trash_after}")
        finally:
            env.cleanup()

    def t_offline_and_http() -> None:
        env = lib.Env(rd, "http")
        try:
            env.write_standard_config()
            web = env.root / "web"
            web.mkdir(mode=0o700)
            beta1 = fx.build_bundle("beta", "1.0.0", binary=fx.small_binary("beta", "1.0.0"))
            with lib.LocalHTTPServer(web) as srv:
                bundle_rel = "bundles/beta-1.0.0.tar.gz"
                lib.write_file(web / bundle_rel, beta1.path.read_bytes(), 0o644)
                _, entry = fx.plugin_entry(
                    "beta",
                    {"1.0.0": {
                        "plugin_version": "1.0.0",
                        "engine_protocol": {"major": 1, "min_minor": 0},
                        "min_voicego": "2.7.0",
                        "assets": [fx.asset_for(beta1, url=srv.url(bundle_rel))],
                    }},
                )
                cat = fx.write_catalog({"beta": entry}, sign_key=fx.main)
                cat_url = srv.publish_catalog("catalog", cat)
                args = ["--index", cat_url, "--trust-key", fx.trust_main]

                r = env.vg("plugin", "search", "beta", *args, "--json")
                expect_rc(r, 0, "http catalog search")
                data = r.json()
                lib.require(len(data["plugins"]) == 1 and data["plugins"][0]["engine"] == "beta", r.brief())
                lib.require(data["catalog"] is not None, r.brief())
                reqs = list(srv.requests)
                lib.require(any(p.endswith("/catalog/plugin-index.json") for _, p in reqs), f"requests: {reqs}")

                r = env.vg("plugin", "install", "beta", *args, "--no-check", "--no-reload", "--json")
                expect_rc(r, 0, "http catalog install")
                op = r.json()
                lib.require(op["engine"] == "beta" and op["version"] == "1.0.0", r.brief())
                reqs = list(srv.requests)
                lib.require(any(p == "/" + bundle_rel for _, p in reqs), f"download requests: {reqs}")
                lib.require(any(p == "/bundles/beta-1.0.0.tar.gz" for _, p in reqs), f"requests: {reqs}")
                cached = env.catalog_cache_dir / "plugin-index.json"
                lib.require(cached.is_file(), f"catalog cache missing: {cached}")
                download_cache = env.downloads_dir / beta1.sha256
                lib.require(download_cache.is_file(), f"download cache missing: {download_cache}")

                # Offline search uses the verified cache and makes no HTTP call.
                before = len(srv.requests)
                r = env.vg("plugin", "search", "beta", *args, "--offline", "--json")
                expect_rc(r, 0, "offline search cached")
                data = r.json()
                lib.require(data["catalog"]["from_cache"] is True, r.brief())
                lib.require(any("offline" in w for w in data.get("warnings", [])),
                            f"offline warnings: {data.get('warnings')}")
                lib.require_eq(len(srv.requests), before, "offline search contacted server")
                r = env.vg("plugin", "search", "beta", *args, "--offline")
                expect_rc(r, 0, "offline search text")
                lib.require("beta\tCatalog beta\t1.0.0" in r.out, r.brief())

                # Remove plugin and reinstall from offline cache while server is stopped.
                r = env.vg("plugin", "remove", "beta", "--no-reload")
                expect_rc(r, 0, "remove before offline install")
            # Server is stopped; offline install must not touch the network.
            r = env.vg("plugin", "install", "beta", *args, "--offline", "--no-check", "--no-reload", "--json")
            expect_rc(r, 0, "offline install")
            op = r.json()
            lib.require(op["engine"] == "beta" and op["version"] == "1.0.0", r.brief())
            lib.require(any("offline" in w.lower() for w in op.get("warnings", [])) or
                        any("cached download" in w for w in op.get("warnings", [])),
                        f"offline install warnings: {op.get('warnings')}")
            expect_symlink(env, "beta", "1.0.0")

            # Fresh environment: offline without cache and unreachable HTTP fetch.
            env2 = lib.Env(rd, "http-fresh")
            try:
                with lib.LocalHTTPServer(env2.root / "web") as srv2:
                    dead_url = srv2.url("catalog/plugin-index.json")
                r = env2.vg("plugin", "search", "--index", dead_url, "--trust-key", fx.trust_main, "--offline")
                expect_rc(r, 1, "offline no cache")
                lib.require("no cached catalog" in r.err, r.brief())
                r = env2.vg("plugin", "search", "--index", dead_url, "--trust-key", fx.trust_main)
                expect_rc(r, 1, "unreachable catalog no cache")
                lib.require(r.err.startswith("error:"), r.brief())
            finally:
                env2.cleanup()
        finally:
            env.cleanup()

    tests = [
        ("help_and_usage_errors", t_help_usage),
        ("catalog_search_list_info", t_catalog_views),
        ("install_catalog_and_file", t_install_lifecycle),
        ("root_entry_governance", t_root_entry_governance),
        ("update_flow", t_update_flow),
        ("rollback_flow", t_rollback_flow),
        ("remove_and_purge", t_remove_flow),
        ("offline_and_http_catalog", t_offline_and_http),
    ]
    try:
        for name, fn in tests:
            rep.run(name, fn)
    finally:
        rd.cleanup()
    return rep.summary()


if __name__ == "__main__":
    raise SystemExit(main())
