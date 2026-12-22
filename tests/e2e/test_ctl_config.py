#!/usr/bin/env python3
"""End-to-end `voicego ctl` configuration CLI tests (ADR-0017)."""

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


def mode_of(path: Path) -> int:
    return stat.S_IMODE(path.stat().st_mode)


def main() -> int:
    rep, rd, _fx = lib.common_setup("ctl-config")

    def t_help_and_targets() -> None:
        env = lib.Env(rd, "help")
        try:
            r = env.vg("ctl", "help")
            expect_rc(r, 0, "ctl help")
            lib.require("Usage: voicego ctl" in r.out, r.brief())
            lib.require("Exit codes: 0 ok, 1 operational, 2 usage/policy" in r.out, r.brief())
            r = env.vg("ctl", "--help")
            expect_rc(r, 0, "ctl --help")
            lib.require("Usage: voicego ctl" in r.out, r.brief())
            r = env.vg("ctl", "bogus")
            expect_rc(r, 2, "ctl unknown command")
            lib.require('unknown command "bogus"' in r.err, r.brief())
            r = env.vg("ctl", "show", "--bogus")
            expect_rc(r, 2, "ctl unknown flag")
            lib.require("unknown flag --bogus" in r.err, r.brief())
            r = env.vg("ctl", "--color=purple", "status")
            expect_rc(r, 2, "ctl bad color")
            lib.require("invalid --color" in r.err, r.brief())
            r = env.vg("ctl", "--quiet", "bogus")
            expect_rc(r, 2, "ctl quiet error")
            lib.require_eq(r.err, "", "quiet suppresses error prefix")

            r = env.vg("ctl", "get")
            expect_rc(r, 2, "get no arg")
            r = env.vg("ctl", "show", "server", "--help")
            expect_rc(r, 0, "show section help")
            lib.require("usage: voicego ctl show" in r.out, r.brief())
            r = env.vg("ctl", "engine")
            expect_rc(r, 2, "engine no subcommand")
            r = env.vg("ctl", "engine", "bogus")
            expect_rc(r, 2, "engine bad subcommand")
            lib.require("unknown engine subcommand" in r.err, r.brief())
            r = env.vg("ctl", "endpoint", "bogus")
            expect_rc(r, 2, "endpoint bad subcommand")
            lib.require("unknown endpoint subcommand" in r.err, r.brief())

            # Missing user config and explicit --config targets.
            r = env.vg("ctl", "status")
            expect_rc(r, 2, "no config")
            lib.require("no config found" in r.err, r.brief())
            missing = env.cfg_dir / "missing.toml"
            r = env.vg("ctl", "validate", "--config", str(missing))
            expect_rc(r, 2, "explicit missing config")
            lib.require("does not exist" in r.err, r.brief())
            r = env.vg("ctl", "validate", "--config", str(missing), "extra")
            expect_rc(r, 2, "validate extra arg")

            root = env.write_standard_config()
            r = env.vg("ctl", "validate", "--json")
            expect_rc(r, 0, "validate json")
            data = r.json()
            lib.require_eq(data["valid"], True, "valid flag")
            lib.require_eq(data["config_path"], str(root), "config path")
            lib.require_eq(data["config_source"], "user", "config source")
            lib.require_eq(data["summary"], "valid", "summary")
            lib.require(data["digest"].startswith("sha256:"), f"digest: {data}")
            lib.require(isinstance(data["diagnostics"], list), "diagnostics list")

            # VOICEGO_CONFIG acts as explicit target; --config overrides it.
            other = env.work / "other.toml"
            lib.write_file(other, root.read_text(), 0o600)
            r = env.vg(
                "ctl", "validate", "--json",
                env_extra={"VOICEGO_CONFIG": str(root)},
            )
            expect_rc(r, 0, "VOICEGO_CONFIG validate")
            lib.require_eq(r.json()["config_source"], "explicit", "env config source")
            r = env.vg(
                "ctl", "validate", "--config", str(other), "--json",
                env_extra={"VOICEGO_CONFIG": str(root)},
            )
            expect_rc(r, 0, "--config overrides env")
            lib.require_eq(r.json()["config_path"], str(other), "flag config path")
            r = env.vg("ctl", "--config", str(other), "validate", "--json")
            expect_rc(r, 0, "leading --config validate")
            lib.require_eq(r.json()["config_path"], str(other), "leading flag path")
        finally:
            env.cleanup()

    def t_show_get_validate() -> None:
        env = lib.Env(rd, "show")
        try:
            root = env.write_standard_config()
            alpha_cfg = env.engine_config_path("alpha")
            r = env.vg("ctl", "validate")
            expect_rc(r, 0, "validate plain")
            lib.require(f"config: {root} (source: user)" in r.out, r.brief())
            lib.require("digest: sha256:" in r.out, r.brief())
            lib.require("validation: valid" in r.out, r.brief())
            lib.require("error:" not in r.err, r.brief())
            r = env.vg("ctl", "--quiet", "validate")
            expect_rc(r, 0, "quiet validate")
            r = env.vg("ctl", "validate", "--help")
            expect_rc(r, 0, "validate help")
            lib.require("validate [--deep]" in r.out, r.brief())

            r = env.vg("ctl", "get", "defaults.engine")
            expect_rc(r, 0, "get engine")
            lib.require_eq(r.out, "alpha\n", "get raw value")
            r = env.vg("ctl", "get", "defaults.engine", "--json")
            expect_rc(r, 0, "get engine json")
            fv = r.json()
            lib.require_eq(fv["selector"], "defaults.engine", "selector")
            lib.require_eq(fv["value"], "alpha", "value")
            lib.require_eq(fv["source"], "file", "source")
            lib.require_eq(fv["modified"], True, "modified")
            lib.require_eq(fv["path"], str(root), "path")
            r = env.vg("ctl", "get", "defaults.language", "--json")
            expect_rc(r, 0, "get default language")
            fv = r.json()
            lib.require_eq(fv["value"], "", "default language empty")
            lib.require_eq(fv["source"], "default", "default source")
            lib.require_eq(fv["modified"], False, "default not modified")
            r = env.vg("ctl", "get", "engine.alpha.voice", "--json")
            expect_rc(r, 0, "get engine voice")
            fv = r.json()
            lib.require_eq(fv["value"], "en", "voice value")
            lib.require_eq(fv["path"], str(alpha_cfg), "engine config path")
            r = env.vg("ctl", "get", "engines.engine.alpha.enabled", "--json")
            expect_rc(r, 0, "get root stanza engine enabled")
            lib.require_eq(r.json()["value"], True, "alpha enabled true")
            r = env.vg("ctl", "get", "defaults.bogus")
            expect_rc(r, 3, "unknown selector")
            lib.require("unknown selector" in r.err, r.brief())
            r = env.vg("ctl", "get", "a", "b")
            expect_rc(r, 2, "get two args")

            r = env.vg("ctl", "show", "defaults")
            expect_rc(r, 0, "show defaults plain")
            lib.require('defaults.engine = "alpha"' in r.out, r.brief())
            lib.require("source: file" in r.out, r.brief())
            lib.require("modified" in r.out, r.brief())
            lib.require(f"path: {root}" in r.out, r.brief())
            r = env.vg("ctl", "show", "defaults", "--json")
            expect_rc(r, 0, "show defaults json")
            vals = r.json()
            lib.require(isinstance(vals, list), "show json is list")
            engine_vals = [v for v in vals if v["selector"] == "defaults.engine"]
            lib.require_eq(len(engine_vals), 1, "one defaults.engine")
            lib.require_eq(engine_vals[0]["value"], "alpha", "show engine value")
            r = env.vg("ctl", "show", "engines", "--json")
            expect_rc(r, 0, "show engines json")
            vals = r.json()
            lib.require(
                any(v["selector"] == "engines.engine.alpha.config" and v["value"] == str(alpha_cfg)
                    for v in vals),
                f"show engines missing stanza: {vals}",
            )
            r = env.vg("ctl", "show", "endpoints", "--json")
            expect_rc(r, 0, "show endpoints json")
            vals = r.json()
            lib.require(
                any(v["selector"] == "endpoint.null.endpoint" and v["value"] == "null"
                    for v in vals),
                f"show endpoints missing null: {vals}",
            )
            r = env.vg("ctl", "show", "runtime", "--json")
            expect_rc(r, 0, "show runtime json")
            vals = r.json()
            lib.require_eq(len(vals), 1, "runtime values")
            lib.require_eq(vals[0]["selector"], "runtime.identity", "runtime selector")
            lib.require_eq(vals[0]["value"], "absent", "runtime absent")
            r = env.vg("ctl", "show", "--live", "defaults")
            expect_rc(r, 2, "--live with section")
            lib.require("--live cannot be combined" in r.err, r.brief())
            r = env.vg("ctl", "show", "bogus")
            expect_rc(r, 2, "unknown show section")
            lib.require("unknown show section" in r.err, r.brief())
            r = env.vg("ctl", "show", "--section", "defaults", "defaults")
            expect_rc(r, 2, "section twice")
            lib.require("both" in r.err, r.brief())
            r = env.vg("ctl", "show", "--section", "defaults", "--json")
            expect_rc(r, 0, "show --section json")
            r = env.vg("ctl", "show", "live")
            expect_rc(r, 4, "show live strict")
            lib.require("live SSIP unavailable" in r.err, r.brief())
            r = env.vg("ctl", "show", "--json")
            expect_rc(r, 0, "show all soft")
            vals = r.json()
            lib.require(any(v["selector"] == "runtime.identity" for v in vals), "show all runtime")
            lib.require(not any(v["selector"].startswith("live.") for v in vals),
                        "show all without live values")

            # Invalid TOML and JSON config files fail validation with exit 3.
            lib.write_file(root, '[server\nlog_level = "info"\n', 0o600)
            r = env.vg("ctl", "validate")
            expect_rc(r, 3, "invalid toml validate")
            lib.require("validation:" in r.out, r.brief())
            lib.require("error" in r.err, r.brief())
            r = env.vg("ctl", "validate", "--json")
            expect_rc(r, 3, "invalid toml validate json")
            rep_json = r.json()
            lib.require_eq(rep_json["valid"], False, "invalid json flag")
            lib.require(len(rep_json["diagnostics"]) > 0, "diagnostics present")
            lib.require_eq(r.err, "", "invalid JSON validate stderr")
            r = env.vg("ctl", "show", "defaults")
            expect_rc(r, 3, "show invalid config")
            r = env.vg("ctl", "get", "defaults.engine")
            expect_rc(r, 3, "get invalid config")
            lib.write_file(root, '{"server": 1}\n', 0o600)
            r = env.vg("ctl", "validate")
            expect_rc(r, 3, "invalid json config")
            lib.require("expected" in r.err, r.brief())

            # Legacy config (no [engines]) validates with an info diagnostic.
            env.write_standard_config()
            lib.write_file(root, '[server]\nlog_level = "info"\n', 0o600)
            r = env.vg("ctl", "validate", "--json")
            expect_rc(r, 0, "legacy validate")
            data = r.json()
            lib.require_eq(data["valid"], True, "legacy valid")
            lib.require(
                any("legacy config" in d.get("message", "") for d in data["diagnostics"]),
                f"legacy info diag missing: {data['diagnostics']}",
            )
            r = env.vg("ctl", "show", "defaults")
            expect_rc(r, 0, "legacy show")
            lib.require('defaults.engine = ""' in r.out, r.brief())
        finally:
            env.cleanup()

    def t_set_unset_and_backups() -> None:
        env = lib.Env(rd, "mutate")
        try:
            root = env.write_standard_config()
            original = root.read_text()
            alpha_cfg = env.engine_config_path("alpha")
            alpha_original = alpha_cfg.read_text()

            r = env.vg("ctl", "backups")
            expect_rc(r, 0, "empty backups")
            lib.require("no backups" in r.out, r.brief())
            r = env.vg("ctl", "backups", "--json")
            expect_rc(r, 0, "empty backups json")
            lib.require_eq(r.json()["backups"], [], "empty backups list")

            r = env.vg("ctl", "set", "defaults.language", "ru", "--dry-run", "--json")
            expect_rc(r, 0, "set dry-run")
            mr = r.json()
            lib.require_eq(mr["dry_run"], True, "dry_run flag")
            lib.require_eq(mr.get("backup_id"), None, "dry-run no backup id")
            lib.require_eq(mr["message"], "dry run: no changes written", "dry-run message")
            lib.require("+language" in mr["diff"], f"dry-run diff: {mr.get('diff')}")
            lib.require_eq(root.read_text(), original, "dry-run leaves config")
            lib.require(not (env.state_home / "voicego" / "backups" / "ctl").exists(),
                        "dry-run created backup dir")

            r = env.vg("ctl", "unset", "server.log_level", "--dry-run")
            expect_rc(r, 0, "unset dry-run plain")
            lib.require("dry run: no changes written" in r.out, r.brief())
            lib.require('-log_level = "info"' in r.out, r.brief())

            r = env.vg("ctl", "set", "defaults.language", "ru")
            expect_rc(r, 0, "set plain")
            lib.require(f"config: {root} (source: user)" in r.out, r.brief())
            lib.require("backup: " in r.out, r.brief())
            lib.require(f"file: {root}" in r.out, r.brief())
            text = root.read_text()
            lib.require('language = "ru"' in text, "set wrote language")
            lib.require("# keep this comment" in text, "set kept comment")
            lib.require_eq(env.vg("ctl", "get", "defaults.language").out, "ru\n", "get ru")

            backups = env.vg("ctl", "backups", "--json")
            expect_rc(backups, 0, "backups after set")
            items = backups.json()["backups"]
            lib.require_eq(len(items), 1, "one backup")
            lib.require_eq(items[0]["command"], "set defaults.language", "backup command")
            backup_dir = Path(items[0]["path"])
            lib.require(backup_dir.is_dir(), f"backup dir missing: {backup_dir}")
            lib.require_eq(mode_of(backup_dir), 0o700, "backup dir mode")
            for f in sorted(backup_dir.rglob("*")):
                if f.is_file():
                    lib.require_eq(mode_of(f), 0o600, f"backup file mode {f}")
            plain = env.vg("ctl", "backups")
            expect_rc(plain, 0, "backups plain")
            lib.require(f"backup {items[0]['id']}" in plain.out, plain.brief())
            lib.require('command="set defaults.language"' in plain.out, plain.brief())

            # Engine selector edits the engine file, not the root config.
            root_before = root.read_text()
            r = env.vg("ctl", "set", "engine.alpha.voice", "de", "--json")
            expect_rc(r, 0, "set engine voice")
            mr = r.json()
            lib.require_eq(mr["command"], "set engine.alpha.voice", "engine edit command")
            lib.require_eq(mr["files"], [str(alpha_cfg)], "engine edit file")
            lib.require('voice = "de"' in alpha_cfg.read_text(), "engine voice written")
            lib.require_eq(root.read_text(), root_before, "root untouched by engine edit")
            # Backup entry preserves the modified engine file.
            r = env.vg("ctl", "backups", "--json")
            latest = r.json()["backups"][0]
            lib.require_eq(
                [e["logical_path"] for e in latest["entries"]], [str(alpha_cfg)],
                "engine backup entry",
            )

            r = env.vg("ctl", "set", "bogus.key", "1")
            expect_rc(r, 3, "set unknown selector")
            lib.require("unknown or unsupported selector" in r.err, r.brief())

            # Engine config target is writable; root remains unchanged.
            lib.write_file(alpha_cfg, alpha_original, 0o600)

            r = env.vg("ctl", "unset", "defaults.language", "--dry-run", "--json")
            expect_rc(r, 0, "unset dry-run")
            lib.require_eq(r.json()["dry_run"], True, "unset dry-run flag")
            lib.require('language = "ru"' in root.read_text(), "unset dry-run leaves value")
            r = env.vg("ctl", "unset", "defaults.language", "--json")
            expect_rc(r, 0, "unset real")
            mr = r.json()
            lib.require_eq(mr["backup_id"] is not None and mr["backup_id"] != "", True,
                           "unset backup id")
            lib.require("language" not in root.read_text(), "unset removed key")
            lib.require("# keep this comment" in root.read_text(), "unset kept comment")
            lib.require_eq(env.vg("ctl", "get", "defaults.language").out, "\n", "get after unset")

            r = env.vg("ctl", "set", "defaults.language", "ru", "--wait", "1s")
            expect_rc(r, 2, "--wait without --reload")
            lib.require("--wait requires --reload" in r.err, r.brief())
            r = env.vg("ctl", "set", "defaults.language", "ru", "--reload", "--wait", "abc")
            expect_rc(r, 2, "invalid wait")
            r = env.vg("ctl", "set", "defaults.language", "ru", "--reload", "--wait", "0s")
            expect_rc(r, 2, "zero wait")
        finally:
            env.cleanup()

    def t_unsafe_permissions() -> None:
        env = lib.Env(rd, "perm")
        try:
            root = env.write_standard_config()
            original = root.read_text()
            lib.write_file(root, original, 0o664)
            r = env.vg("ctl", "set", "defaults.language", "ru")
            expect_rc(r, 5, "set on group-writable file")
            lib.require("unsafe config target" in r.err, r.brief())
            lib.require("group/world writable" in r.err, r.brief())
            lib.require_eq(root.read_text(), original, "unsafe target not modified")
            lib.write_file(root, original, 0o666)
            r = env.vg("ctl", "set", "defaults.language", "ru")
            expect_rc(r, 5, "set on world-writable file")
            lib.require("unsafe config target" in r.err, r.brief())
            # Read-only validation still works on an unsafe target.
            r = env.vg("ctl", "validate")
            expect_rc(r, 0, "validate on 0666 file")
            lib.write_file(root, original, 0o600)
            # A missing target is a validation failure for mutations.
            root.unlink()
            r = env.vg("ctl", "set", "defaults.language", "ru", "--config", str(root))
            expect_rc(r, 2, "set explicit missing config")
            lib.require("does not exist" in r.err, r.brief())
        finally:
            env.cleanup()

    def t_revert_flow() -> None:
        env = lib.Env(rd, "revert")
        try:
            root = env.write_standard_config()
            original = root.read_text()

            r = env.vg("ctl", "revert")
            expect_rc(r, 5, "revert no backups")
            lib.require("no backups" in r.err, r.brief())
            r = env.vg("ctl", "revert", "nonexistent")
            expect_rc(r, 5, "revert unknown id")
            lib.require("unknown backup id" in r.err, r.brief())

            r = env.vg("ctl", "set", "defaults.language", "ru")
            expect_rc(r, 0, "set ru")
            changed = root.read_text()
            lib.require(changed != original, "set changed config")

            r = env.vg("ctl", "revert", "--dry-run", "--json")
            expect_rc(r, 0, "revert dry-run json")
            rr = r.json()
            lib.require_eq(rr["dry_run"], True, "revert dry_run flag")
            lib.require(rr["backup_id"], "revert dry-run backup id")
            lib.require('-language = \"ru\"' in rr["diff"] or '+language = \"ru\"' in rr["diff"],
                       f"revert diff: {rr.get('diff')}")
            lib.require_eq(rr["message"], "dry run: no changes written", "revert dry message")
            lib.require_eq(root.read_text(), changed, "revert dry-run leaves config")
            r = env.vg("ctl", "revert", "--dry-run")
            expect_rc(r, 0, "revert dry-run plain")
            lib.require("reverted backup:" in r.out, r.brief())
            lib.require(f"file: {root}" in r.out, r.brief())
            lib.require("dry run: no changes written" in r.out, r.brief())
            r = env.vg("ctl", "revert", "bogus-id")
            expect_rc(r, 5, "revert unknown id with backups")
            lib.require("unknown backup id" in r.err, r.brief())

            # Non-TTY revert applies automatically and makes a safety backup.
            r = env.vg("ctl", "revert", "--json")
            expect_rc(r, 0, "revert non-tty json")
            rr = r.json()
            lib.require(rr["backup_id"], "revert source backup id")
            lib.require(rr["new_backup_id"], "revert new backup id")
            lib.require_eq(rr.get("dry_run"), None, "revert real dry_run omitted")
            lib.require_eq(root.read_text(), original, "revert restored original")
            r = env.vg("ctl", "backups", "--json")
            expect_rc(r, 0, "backups after revert")
            items = r.json()["backups"]
            lib.require_eq(len(items), 2, "two backups after revert")
            lib.require_eq(items[0]["command"], "revert", "latest backup command")

            # TTY decline keeps the config; TTY accept restores it.
            r = env.vg("ctl", "set", "defaults.language", "de")
            expect_rc(r, 0, "set de")
            de_text = root.read_text()
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "revert"]) as pty:
                pty.read_until_anywhere(["? [y/N]"])
                pty.send_line("n")
                rc = pty.wait()
                lib.require_eq(rc, 1, f"revert TTY decline rc; {pty.out_text[-300:]}")
                lib.require("aborted" in (pty.out_text + pty.err_text), (pty.out_text + pty.err_text)[-300:])
            lib.require_eq(root.read_text(), de_text, "declined revert keeps config")
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "revert", "--json"]) as pty:
                pty.read_until_anywhere(["? [y/N]"])
                pty.send_line("y")
                rc = pty.wait()
                lib.require_eq(rc, 0, f"revert TTY accept rc; {pty.out_text[-300:]}")
                objs = lib.extract_json_objects(pty.out_text)
                lib.require(any(o.get("new_backup_id") for o in objs),
                            f"revert TTY JSON result: {pty.out_text[-500:]}")
            lib.require_eq(root.read_text(), original, "accepted revert restores original")
        finally:
            env.cleanup()

    def t_status_diff_reload() -> None:
        env = lib.Env(rd, "status")
        try:
            root = env.write_standard_config()
            r = env.vg("ctl", "status", "--json")
            expect_rc(r, 0, "status json")
            rep_json = r.json()
            lib.require_eq(rep_json["config_path"], str(root), "status config path")
            lib.require_eq(rep_json["files"]["valid"], True, "status files valid")
            lib.require(rep_json["files"]["digest"].startswith("sha256:"), "status digest")
            lib.require_eq(rep_json["files"]["defaults"]["engine"], "alpha", "status default engine")
            lib.require_eq(rep_json["files"]["defaults"]["output_module"], "null",
                           "status default output module")
            lib.require_eq(len(rep_json["files"]["engines"]), 1, "status engines")
            lib.require_eq(rep_json["files"]["engines"][0]["name"], "alpha", "status engine name")
            lib.require_eq(rep_json["files"]["engines"][0]["source"], "root", "status engine source")
            lib.require_eq(len(rep_json["files"]["endpoints"]), 1, "status endpoints")
            lib.require_eq(rep_json["files"]["endpoints"][0]["id"], "null", "status endpoint id")
            lib.require_eq(rep_json["runtime"]["state"], "absent", "runtime absent")
            lib.require_eq(rep_json["runtime"]["present"], False, "runtime not present")
            lib.require_eq(rep_json["runtime"]["verified"], False, "runtime not verified")
            lib.require_eq(rep_json["live"]["available"], False, "live unavailable")
            lib.require("live SSIP unavailable" in rep_json["live"]["reason"],
                        f"live reason: {rep_json['live']}")
            lib.require_eq(rep_json["pending_changes"], False, "no pending changes")

            r = env.vg("ctl", "status")
            expect_rc(r, 0, "status plain")
            for needle in (
                f"config: {root} (source: user)",
                "files: valid (sha256:",
                "defaults: engine=alpha",
                "engines: alpha(root,enabled)",
                "endpoints: null(null,default)",
                "runtime: absent",
                "live: unavailable",
            ):
                lib.require(needle in r.out, f"status plain missing {needle!r}: {r.brief()}")

            r = env.vg("ctl", "status", "--require-live")
            expect_rc(r, 4, "status require-live")
            lib.require("--require-live" in r.err, r.brief())
            r = env.vg("ctl", "status", "--require-live", "--json")
            expect_rc(r, 4, "status require-live json")
            lib.require_eq(r.json()["live"]["available"], False, "require-live json live")
            r = env.vg("ctl", "get", "status.files.valid", "--json")
            expect_rc(r, 0, "get status files valid")
            fv = r.json()
            lib.require_eq(fv["value"], True, "status.files.valid")
            lib.require_eq(fv["source"], "merged", "status field source")
            r = env.vg("ctl", "get", "live.capabilities.version")
            expect_rc(r, 4, "get live without daemon")
            lib.require("live SSIP unavailable" in r.err, r.brief())
            r = env.vg("ctl", "status", "extra")
            expect_rc(r, 2, "status extra arg")

            r = env.vg("ctl", "diff", "--json")
            expect_rc(r, 0, "diff json")
            dr = r.json()
            lib.require_eq(dr["valid"], True, "diff valid")
            lib.require_eq(dr["summary"], "valid", "diff summary")
            lib.require_eq(dr["runtime_verified"], False, "diff runtime verified")
            lib.require_eq(dr["pending_changes"], False, "diff pending")
            lib.require_eq(dr["message"], "no verified running daemon", "diff message")
            r = env.vg("ctl", "diff")
            expect_rc(r, 0, "diff plain")
            lib.require("files: valid (sha256:" in r.out, r.brief())
            lib.require("runtime: not verified (absent)" in r.out, r.brief())
            lib.require("no verified running daemon" in r.out, r.brief())
            r = env.vg("ctl", "diff", "extra")
            expect_rc(r, 2, "diff extra arg")
            r = env.vg("ctl", "diff", "--help")
            expect_rc(r, 0, "diff help")
            lib.require("usage: voicego ctl diff" in r.out, r.brief())
            lib.write_file(root, "[server\n", 0o600)
            r = env.vg("ctl", "diff", "--json")
            expect_rc(r, 3, "diff invalid json")
            dr = r.json()
            lib.require_eq(dr["valid"], False, "diff invalid flag")
            lib.require(dr["diagnostics"], "diff invalid diagnostics")
            lib.require_eq(dr["message"], "config files are invalid; fix diagnostics before reload",
                           "diff invalid message")
            env.write_standard_config()

            # Reload usage errors and missing runtime.
            r = env.vg("ctl", "reload", "--wait", "1s", "--no-wait")
            expect_rc(r, 2, "reload wait+no-wait")
            lib.require("mutually exclusive" in r.err, r.brief())
            r = env.vg("ctl", "reload", "--wait", "abc")
            expect_rc(r, 2, "reload bad wait")
            r = env.vg("ctl", "reload", "extra")
            expect_rc(r, 2, "reload extra arg")
            r = env.vg("ctl", "reload")
            expect_rc(r, 4, "reload no runtime")
            lib.require("runtime.json" in r.err, r.brief())
            r = env.vg("ctl", "reload", "--json")
            expect_rc(r, 4, "reload no runtime json")
            lib.require("runtime.json" in r.err, r.brief())
            r = env.vg("ctl", "reload", "--help")
            expect_rc(r, 0, "reload help")
            lib.require("usage: voicego ctl reload" in r.out, r.brief())
            r = env.vg("ctl", "voices")
            expect_rc(r, 4, "voices no daemon")
            lib.require("daemon socket unavailable" in r.err, r.brief())
            r = env.vg("ctl", "voices", "a", "b")
            expect_rc(r, 2, "voices two args")
            r = env.vg("ctl", "voices", "--help")
            expect_rc(r, 0, "voices help")
            lib.require("usage: voicego ctl voices" in r.out, r.brief())
        finally:
            env.cleanup()

    def t_engine_and_endpoint() -> None:
        env = lib.Env(rd, "engine")
        try:
            root = env.write_standard_config()
            out_path = env.cfg_dir / "output-null.toml"

            r = env.vg("ctl", "engine", "list", "--json")
            expect_rc(r, 0, "engine list json")
            eng = r.json()["engines"]
            lib.require_eq(len(eng), 1, "one engine")
            lib.require_eq(eng[0]["name"], "alpha", "engine name")
            lib.require_eq(eng[0]["enabled"], True, "engine enabled")
            lib.require_eq(eng[0]["source"], "root", "engine source")
            r = env.vg("ctl", "engine", "list")
            expect_rc(r, 0, "engine list plain")
            lib.require("engine alpha: enabled, source=root" in r.out, r.brief())
            r = env.vg("ctl", "--quiet", "engine", "list")
            expect_rc(r, 0, "engine list quiet")
            lib.require_eq(r.out, "", "quiet engine list stdout")

            beta_cfg = env.engines_dir / "beta.toml"
            lib.write_file(beta_cfg, 'voice = "en"\n', 0o600)
            lib.write_file(env.libexec / "voicego-engine-beta",
                           "#!/bin/sh\nexit 0\n", 0o755)
            r = env.vg(
                "ctl", "engine", "add", "beta",
                "--load", "lazy", "--validate", "warn",
                "--config", str(beta_cfg), "--enabled", "--json",
            )
            expect_rc(r, 0, "engine add")
            mr = r.json()
            lib.require_eq(mr["command"], "engine add beta", "engine add command")
            lib.require(mr["backup_id"], "engine add backup")
            text = root.read_text()
            lib.require('name = "beta"' in text, "beta stanza written")
            lib.require('load = "lazy"' in text, "beta load written")
            lib.require('validate = "warn"' in text, "beta validate written")
            lib.require("# keep this comment" in text, "engine add kept comment")
            r = env.vg("ctl", "engine", "add", "beta")
            expect_rc(r, 5, "engine add duplicate")
            lib.require("already exists" in r.err, r.brief())
            r = env.vg("ctl", "engine", "disable", "beta")
            expect_rc(r, 0, "engine disable")
            lib.require_eq(env.vg("ctl", "get", "engines.engine.beta.enabled").out, "false\n",
                           "beta disabled value")
            r = env.vg("ctl", "engine", "enable", "beta", "--json")
            expect_rc(r, 0, "engine enable")
            lib.require_eq(env.vg("ctl", "get", "engines.engine.beta.enabled").out, "true\n",
                           "beta enabled value")
            lib.require("# keep this comment" in root.read_text(), "toggle kept comment")
            r = env.vg("ctl", "engine", "enable", "nope")
            expect_rc(r, 3, "engine enable unknown")
            lib.require('unknown engine "nope"' in r.err, r.brief())
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "engine", "remove", "beta"]) as pty:
                pty.read_until_anywhere(["? [y/N]"])
                pty.send_line("n")
                rc = pty.wait()
                lib.require_eq(rc, 1, f"engine remove decline rc; {pty.out_text[-200:]}")
                lib.require("aborted" in pty.out_text, pty.out_text[-200:])
            lib.require('name = "beta"' in root.read_text(), "declined remove kept stanza")
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "engine", "remove", "beta"]) as pty:
                pty.read_until_anywhere(["? [y/N]"])
                pty.send_line("y")
                rc = pty.wait()
                lib.require_eq(rc, 0, f"engine remove accept rc; {pty.out_text[-200:]}")
            lib.require('name = "beta"' not in root.read_text(), "engine remove deleted stanza")

            lib.write_file(env.engines_d / "delta.toml",
                           '[[engines.engine]]\nname = "delta"\nload = "lazy"\n', 0o600)
            r = env.vg("ctl", "engine", "disable", "delta")
            expect_rc(r, 5, "engine disable drop-in only")
            lib.require("defined only in drop-in" in r.err, r.brief())
            r = env.vg("ctl", "engine", "remove", "delta")
            expect_rc(r, 5, "engine remove drop-in only")
            lib.require("defined only in drop-in" in r.err, r.brief())

            # Endpoint commands edit endpoint files with restart_required.
            r = env.vg("ctl", "endpoint", "list", "--json")
            expect_rc(r, 0, "endpoint list json")
            eps = r.json()["endpoints"]
            lib.require_eq(len(eps), 1, "one endpoint")
            lib.require_eq(eps[0]["id"], "null", "endpoint id")
            lib.require_eq(eps[0]["kind"], "null", "endpoint kind")
            r = env.vg("ctl", "endpoint", "list")
            expect_rc(r, 0, "endpoint list plain")
            lib.require("endpoint null: kind=null" in r.out, r.brief())
            lib.require("default" in r.out, r.brief())
            r = env.vg("ctl", "endpoint", "show", "null", "--json")
            expect_rc(r, 0, "endpoint show json")
            show = r.json()
            lib.require_eq(show["endpoint"]["id"], "null", "endpoint show id")
            lib.require_eq(show["restart_required"], True, "endpoint show restart")
            r = env.vg("ctl", "endpoint", "show", "missing")
            expect_rc(r, 3, "endpoint show unknown")
            lib.require("unknown endpoint id" in r.err, r.brief())
            r = env.vg("ctl", "endpoint", "set", "endpoint.null.custom", "5", "--json")
            expect_rc(r, 0, "endpoint set")
            mr = r.json()
            lib.require_eq(mr["restart_required"], True, "endpoint set restart required")
            lib.require_eq(mr["files"], [str(out_path)], "endpoint set file")
            out_text = out_path.read_text()
            lib.require("# output endpoint" in out_text, "endpoint comment preserved")
            lib.require('custom = "5"' in out_text, "endpoint key written")
            out_after_set = out_text
            lib.require_eq(env.vg("ctl", "get", "endpoint.null.custom").out, "5\n",
                           "get endpoint custom")
            aux_path = env.cfg_dir / "aux.toml"
            r = env.vg(
                "ctl", "endpoint", "add", "aux",
                "--kind", "null", "--path", str(aux_path), "--json",
            )
            expect_rc(r, 0, "endpoint add")
            lib.require_eq(r.json()["restart_required"], True, "endpoint add restart required")
            lib.require_eq(
                aux_path.read_text(),
                '# created by `voicego ctl endpoint add aux --kind null`\n'
                'endpoint = "aux"\nname = "null"\n',
                "new endpoint file contents",
            )
            r = env.vg("ctl", "endpoint", "list", "--json")
            expect_rc(r, 0, "endpoint list after add")
            lib.require_eq(len(r.json()["endpoints"]), 2, "two endpoints")
            r = env.vg("ctl", "endpoint", "add", "nope")
            expect_rc(r, 2, "endpoint add missing flags")
            r = env.vg("ctl", "endpoint", "remove", "null")
            expect_rc(r, 3, "endpoint remove default")
            lib.require("default output_module" in r.err, r.brief())
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "endpoint", "remove", "aux",
                                      "--delete-file"]) as pty:
                pty.read_until_anywhere(["? [y/N]"])
                pty.send_line("y")
                rc = pty.wait()
                lib.require_eq(rc, 0, f"endpoint remove rc; {pty.out_text[-200:]}")
            lib.require(not aux_path.exists(), "aux endpoint file deleted")
            lib.require(str(aux_path) not in root.read_text(), "aux include removed")
            lib.require_eq(out_path.read_text(), out_after_set, "output file unchanged by aux add/remove")
        finally:
            env.cleanup()

    def t_edit_command() -> None:
        env = lib.Env(rd, "edit")
        try:
            root = env.write_standard_config()
            original = root.read_text()
            env.work.mkdir(exist_ok=True)

            r = env.vg("ctl", "edit", "defaults.engine",
                       env_extra={"VISUAL": "", "EDITOR": ""})
            expect_rc(r, 2, "edit no editor")
            lib.require("neither VISUAL nor EDITOR" in r.err, r.brief())
            r = env.vg("ctl", "edit", "defaults.engine",
                       env_extra={"EDITOR": "clipboard-helper"})
            expect_rc(r, 2, "edit clipboard editor")
            lib.require("refusing clipboard" in r.err, r.brief())

            noop = env.work / "noop-editor.sh"
            lib.write_file(noop, "#!/bin/sh\nexit 0\n", 0o755)
            r = env.vg("ctl", "edit", "defaults.engine",
                       env_extra={"EDITOR": str(noop)})
            expect_rc(r, 0, "edit no changes")
            lib.require("no changes" in r.out, r.brief())
            lib.require_eq(root.read_text(), original, "no-op edit leaves config")
            r = env.vg("ctl", "edit", "defaults.engine", "--json",
                       env_extra={"EDITOR": str(noop)})
            expect_rc(r, 0, "edit no changes json")
            lib.require_eq(r.json()["message"], "no changes", "no-op JSON message")
            r = env.vg("ctl", "edit", "defaults.engine", "--yes", "--json",
                       env_extra={"EDITOR": str(noop)})
            expect_rc(r, 0, "edit no changes with --yes")
            lib.require_eq(r.json()["message"], "no changes", "no-op --yes message")
            lib.require_eq(env.vg("ctl", "backups", "--json").json()["backups"], [],
                           "no-op edit made no backup")

            edit = env.work / "edit.sh"
            lib.write_file(edit, '#!/bin/sh\nprintf "# edited\\n" >> "$1"\n', 0o755)
            r = env.vg("ctl", "edit", "defaults.engine",
                       env_extra={"VISUAL": str(edit), "EDITOR": ""})
            expect_rc(r, 2, "edit non-tty without --yes")
            lib.require("--yes is required" in r.err, r.brief())
            lib.require_eq(root.read_text(), original, "refused edit leaves config")
            r = env.vg("ctl", "edit", "defaults.engine", "--yes", "--json",
                       env_extra={"EDITOR": str(edit)})
            expect_rc(r, 0, "edit with --yes")
            mr = r.json()
            lib.require_eq(mr["command"], "edit defaults.engine", "edit command")
            lib.require_eq(mr["files"], [str(root)], "edit files")
            lib.require(mr["backup_id"], "edit backup id")
            text = root.read_text()
            lib.require("# edited" in text, "edit applied")
            lib.require("# keep this comment" in text, "edit kept comment")
            tmp_dir = env.state_home / "voicego" / "tmp"
            lib.require(not tmp_dir.exists() or not any(tmp_dir.iterdir()),
                        f"edit left temp files: {list(tmp_dir.glob('*')) if tmp_dir.exists() else []}")

            # --quiet suppresses the edit summary.
            r = env.vg("ctl", "edit", "defaults.engine", "--json", "--yes",
                       env_extra={"EDITOR": str(noop)})
            expect_rc(r, 0, "edit no-op quiet/json")
            r = env.vg("ctl", "edit", "defaults.engine", "--yes", "--quiet",
                       env_extra={"EDITOR": str(edit)})
            expect_rc(r, 0, "edit quiet")
            lib.require_eq(r.out, "", "quiet edit stdout")

            # Invalid edited content is kept as a temp copy and fails validation.
            bad = env.work / "bad-editor.sh"
            lib.write_file(bad, '#!/bin/sh\nprintf "[broken=" >> "$1"\n', 0o755)
            r = env.vg("ctl", "edit", "defaults.engine", "--yes",
                       env_extra={"EDITOR": str(bad)})
            expect_rc(r, 3, "edit invalid content")
            lib.require("edited copy kept at" in r.err, r.brief())
            kept = list((env.state_home / "voicego" / "tmp").glob("voicego-ctl-edit-*.toml"))
            lib.require(len(kept) >= 1, "invalid edit kept temp copy")
            lib.require("[broken=" in kept[0].read_text(), "kept copy contains edit")
            lib.require("[broken=" not in root.read_text(), "invalid edit not applied")
        finally:
            env.cleanup()

    tests = [
        ("help_usage_and_targets", t_help_and_targets),
        ("show_get_validate", t_show_get_validate),
        ("set_unset_and_backups", t_set_unset_and_backups),
        ("unsafe_permissions", t_unsafe_permissions),
        ("revert_flow", t_revert_flow),
        ("status_diff_reload", t_status_diff_reload),
        ("engine_and_endpoint", t_engine_and_endpoint),
        ("edit_command", t_edit_command),
    ]
    try:
        for name, fn in tests:
            rep.run(name, fn)
    finally:
        rd.cleanup()
    return rep.summary()


if __name__ == "__main__":
    raise SystemExit(main())
