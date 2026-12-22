#!/usr/bin/env python3
"""Interactive `voicego ctl console` PTY tests (ADR-0017)."""

from __future__ import annotations

import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import lib  # noqa: E402

PROMPT = "voicego> "


def wait_for(pty: lib.PtySession, predicate, what: str, timeout: float = 15.0) -> None:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        pty._pump(0.05)  # noqa: SLF001 - local test helper
        if predicate():
            return
        if pty.proc.poll() is not None:
            pty._drain()  # noqa: SLF001
            if predicate():
                return
            break
    raise AssertionError(
        f"timeout waiting for {what}; stdout={pty.out_text[-500:]!r} "
        f"stderr={pty.err_text[-300:]!r}"
    )


def wait_prompt(pty: lib.PtySession, mark: tuple[int, int], *, on_err: bool = False,
                timeout: float = 15.0) -> tuple[str, str]:
    out_pos, err_pos = mark
    if on_err:
        wait_for(
            pty,
            lambda: PROMPT in pty.err_text[err_pos:],
            "console prompt on stderr",
            timeout,
        )
    else:
        wait_for(
            pty,
            lambda: PROMPT in pty.out_text[out_pos:],
            "console prompt",
            timeout,
        )
    pty._pump(0.05)  # noqa: SLF001 - settle trailing stream bytes
    return lib.strip_ansi(pty.out_text[out_pos:]), lib.strip_ansi(pty.err_text[err_pos:])


def send_cmd(pty: lib.PtySession, line: str, *, expect_out: tuple[str, ...] = (),
             expect_err: tuple[str, ...] = (), timeout: float = 15.0) -> tuple[str, str]:
    mark = (len(pty.out), len(pty.err))
    pty.send_line(line)
    new_out, new_err = wait_prompt(pty, mark, timeout=timeout)
    for needle in expect_out:
        lib.require(
            needle in new_out,
            f"{line!r}: stdout missing {needle!r}: {new_out[-500:]!r} err={new_err[-300:]!r}",
        )
    for needle in expect_err:
        lib.require(
            needle in new_err,
            f"{line!r}: stderr missing {needle!r}: {new_err[-300:]!r} out={new_out[-500:]!r}",
        )
    return new_out, new_err


def send_until(pty: lib.PtySession, line: str, needle: str,
               timeout: float = 15.0) -> tuple[str, str]:
    mark = (len(pty.out), len(pty.err))
    pty.send_line(line)
    wait_for(
        pty,
        lambda: needle in pty.out_text[mark[0]:],
        repr(needle),
        timeout,
    )
    pty._pump(0.05)  # noqa: SLF001
    return pty.out_text[mark[0]:], pty.err_text[mark[1]:]


def start_console(pty: lib.PtySession, *, json_mode: bool = False) -> tuple[str, str]:
    mark = (0, 0)
    new_out, new_err = wait_prompt(pty, mark, on_err=json_mode)
    if json_mode:
        lib.require("voicego ctl console (" not in new_out, f"banner in JSON mode: {new_out!r}")
        lib.require(PROMPT not in new_out, f"prompt leaked to stdout in JSON mode: {new_out!r}")
    else:
        lib.require("voicego ctl console (type 'help'" in new_out, f"banner missing: {new_out!r}")
        lib.require(PROMPT in new_out, f"prompt missing: {new_out!r}")
    return new_out, new_err


def send_json(pty: lib.PtySession, line: str, timeout: float = 15.0) -> dict:
    mark = (len(pty.out), len(pty.err))
    pty.send_line(line)
    wait_for(
        pty,
        lambda: PROMPT in pty.err_text[mark[1]:],
        f"JSON prompt after {line!r}",
        timeout,
    )
    pty._pump(0.05)  # noqa: SLF001
    new_out = pty.out_text[mark[0]:]
    objs = lib.extract_json_objects(new_out)
    lib.require(objs, f"{line!r}: no JSON object in stdout: {new_out[-500:]!r}")
    return objs[-1]


def main() -> int:
    rep, rd, _fx = lib.common_setup("console-pty")

    def t_non_tty_and_args() -> None:
        env = lib.Env(rd, "nontty")
        try:
            env.write_standard_config()
            r = env.vg("ctl", "console")
            lib.require_eq(r.rc, 2, f"console non-tty: {r.brief()}")
            lib.require("requires an interactive terminal" in r.err, r.brief())
            r = env.vg("ctl", "console", "--json")
            lib.require_eq(r.rc, 2, f"console non-tty json: {r.brief()}")
            lib.require("requires an interactive terminal" in r.err, r.brief())
            r = env.vg("ctl")
            lib.require_eq(r.rc, 2, f"bare ctl non-tty: {r.brief()}")
            lib.require("requires an interactive terminal" in r.err, r.brief())
            r = env.vg("ctl", "console", "--help")
            lib.require_eq(r.rc, 0, f"console help: {r.brief()}")
            lib.require("usage: voicego ctl [console]" in r.out, r.brief())
            r = env.vg("ctl", "console", "--bogus")
            lib.require_eq(r.rc, 2, f"console unknown flag: {r.brief()}")
            lib.require("unknown flag --bogus" in r.err, r.brief())
            r = env.vg("ctl", "console", "extra")
            lib.require_eq(r.rc, 2, f"console extra arg: {r.brief()}")
            lib.require("usage: voicego ctl console" in r.err, r.brief())
            lib.require_eq(lib.processes_under(env.root), [], "leftover processes")
        finally:
            env.cleanup()

    def t_plain_draft_flow() -> None:
        env = lib.Env(rd, "plain")
        try:
            root = env.write_standard_config()
            original = root.read_text()
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console"]) as pty:
                start_console(pty)

                out, _ = send_cmd(pty, "help", expect_out=("Console commands:", "show [section", "help | quit"))
                lib.require("save [--deep]" in out, "help save line")

                out, _ = send_cmd(pty, "get defaults.engine", expect_out=("alpha",))

                send_cmd(pty, "show defaults.engine",
                         expect_err=('unknown show section "defaults.engine"',))
                out, _ = send_cmd(pty, "show defaults", expect_out=('defaults.engine = "alpha"',))

                out, _ = send_cmd(pty, "status", expect_out=("runtime: absent", "live: unavailable"))
                out, err = send_cmd(pty, "status --require-live",
                                    expect_out=("live: unavailable",),
                                    expect_err=("--require-live", "live SSIP unavailable"))
                lib.require("error:" in err, f"status require-live error: {err!r}")

                out, _ = send_cmd(pty, "set defaults.language ru --dry-run",
                                  expect_out=("dry run: nothing staged", "+language"))
                lib.require_eq(root.read_text(), original, "dry-run staged on disk")
                out, _ = send_cmd(pty, "diff", expect_out=("no changes",))
                out, _ = send_cmd(pty, "validate", expect_out=("validation: valid",))

                out, _ = send_cmd(pty, "set defaults.language ru",
                                  expect_out=("staged in draft; run 'save'", "+language",
                                              f"file: {root}"))
                lib.require_eq(root.read_text(), original, "staged draft wrote config")
                out, _ = send_cmd(pty, "get defaults.language", expect_out=("ru",))
                out, _ = send_cmd(pty, "diff", expect_out=("+language = \"ru\"",))
                out, _ = send_cmd(pty, "validate", expect_out=("validation: valid",))

                # Bad selector and unknown command report errors and keep the REPL alive.
                out, err = send_cmd(pty, "set defaults.bogus 1",
                                    expect_err=("unsupported selector",))
                lib.require("error:" in err, f"bad selector error: {err!r}")
                out, err = send_cmd(pty, "boguscmd",
                                    expect_err=('unknown console command "boguscmd"',))
                lib.require('(type \'help\')' in err, f"unknown cmd hint: {err!r}")

                out, _ = send_cmd(pty, "save",
                                  expect_out=("draft saved", "backup: ", f"file: {root}"))
                saved = root.read_text()
                lib.require('language = "ru"' in saved, "save wrote language")
                lib.require("# keep this comment" in saved, "save kept comment")
                lib.require("# voicego e2e test config" in saved, "save kept header")
                out, _ = send_cmd(pty, "backups", expect_out=('command="draft save"',))
                out, _ = send_cmd(pty, "save", expect_out=("no changes to save",))

                out, _ = send_cmd(pty, "set defaults.language de",
                                  expect_out=("staged in draft",))
                out, _ = send_cmd(pty, "discard", expect_out=("draft discarded",))
                out, _ = send_cmd(pty, "get defaults.language", expect_out=("ru",))
                lib.require_eq(root.read_text(), saved, "discard left disk state")
                out, _ = send_cmd(pty, "backups", expect_out=('command="draft save"',))

                mark = (len(pty.out), len(pty.err))
                pty.send_line("quit")
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"clean quit rc; {pty.out_text[-300:]!r}")
                lib.require(PROMPT not in pty.out_text[mark[0]:], "prompt after quit")
            lib.require_eq(lib.processes_under(env.root), [], "leftover processes")
        finally:
            env.cleanup()

    def t_dirty_quit_and_eof() -> None:
        env = lib.Env(rd, "dirty")
        try:
            root = env.write_standard_config()
            original = root.read_text()
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console"]) as pty:
                start_console(pty)
                send_cmd(pty, "set defaults.language ru",
                         expect_out=("staged in draft",))
                out, _ = send_until(pty, "quit", "Discard unsaved draft changes? [y/N] ")
                lib.require("Discard unsaved draft changes?" in out, out[-300:])
                # Declining the quit prompt keeps the session and the draft.
                mark = (len(pty.out), len(pty.err))
                pty.send_line("n")
                wait_prompt(pty, mark)
                out, _ = send_cmd(pty, "get defaults.language", expect_out=("ru",))
                # Now accept discarding the draft.
                send_until(pty, "quit", "Discard unsaved draft changes? [y/N] ")
                mark = (len(pty.out), len(pty.err))
                pty.send_line("y")
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"dirty quit accept rc; {pty.out_text[-300:]!r}")
                lib.require_eq(root.read_text(), original, "dirty quit wrote config")

            # EOF with a dirty draft discards it and exits cleanly.
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console"]) as pty:
                start_console(pty)
                send_cmd(pty, "set defaults.language de",
                         expect_out=("staged in draft",))
                mark = (len(pty.out), len(pty.err))
                pty.send_eof()
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"EOF rc; {pty.out_text[-300:]!r}")
                new_out = pty.out_text[mark[0]:]
                lib.require("unsaved draft discarded" in new_out,
                            f"EOF discard message: {new_out[-300:]!r}")
                lib.require_eq(root.read_text(), original, "EOF wrote config")

            # Clean EOF prints nothing and exits 0.
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console"]) as pty:
                start_console(pty)
                mark = (len(pty.out), len(pty.err))
                pty.send_eof()
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"clean EOF rc; {pty.out_text[-300:]!r}")
                lib.require("unsaved draft discarded" not in pty.out_text[mark[0]:],
                            "clean EOF discard message")
            lib.require_eq(lib.processes_under(env.root), [], "leftover processes")
        finally:
            env.cleanup()

    def t_save_reload_and_revert() -> None:
        env = lib.Env(rd, "reload")
        try:
            root = env.write_standard_config()
            original = root.read_text()
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console"]) as pty:
                start_console(pty)
                send_cmd(pty, "set defaults.language ru",
                         expect_out=("staged in draft",))
                out, err = send_cmd(
                    pty, "save --reload",
                    expect_out=("draft saved", "backup: ", f"file: {root}"),
                    expect_err=("error:", "runtime.json"),
                )
                lib.require('language = "ru"' in root.read_text(), "save --reload wrote config")
                out, _ = send_cmd(pty, "backups", expect_out=('command="draft save"',))

                out, _ = send_cmd(pty, "revert --dry-run",
                                  expect_out=("dry run: no changes written",))
                lib.require("Revert config backup?" not in out, "dry-run prompted")

                out, _ = send_until(pty, "revert", "Revert config backup? [y/N] ")
                mark = (len(pty.out), len(pty.err))
                pty.send_line("n")
                out, _ = wait_prompt(pty, mark)
                lib.require("aborted" in out, f"decline output: {out!r}")
                lib.require('language = "ru"' in root.read_text(), "declined revert changed config")

                send_until(pty, "revert", "Revert config backup? [y/N] ")
                mark = (len(pty.out), len(pty.err))
                pty.send_line("y")
                out, _ = wait_prompt(pty, mark)
                lib.require("reverted backup:" in out, f"accept output: {out!r}")
                lib.require("backup: " in out, f"accept new backup: {out!r}")
                lib.require_eq(root.read_text(), original, "console revert restored original")

                mark = (len(pty.out), len(pty.err))
                pty.send_line("quit")
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"quit rc; {pty.out_text[-300:]!r}")
            lib.require_eq(lib.processes_under(env.root), [], "leftover processes")
        finally:
            env.cleanup()

    def t_json_console() -> None:
        env = lib.Env(rd, "json")
        try:
            root = env.write_standard_config()
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console", "--json"]) as pty:
                start_console(pty, json_mode=True)
                fv = send_json(pty, "get defaults.engine")
                lib.require_eq(fv.get("selector"), "defaults.engine", f"get json: {fv}")
                lib.require_eq(fv.get("value"), "alpha", f"get json value: {fv}")
                lib.require_eq(fv.get("source"), "file", f"get json source: {fv}")

                dc = send_json(pty, "set defaults.language ru")
                lib.require_eq(dc.get("staged"), True, f"set staged: {dc}")
                lib.require_eq(dc.get("command"), "set defaults.language", f"set command: {dc}")
                lib.require("+language = \"ru\"" in dc.get("diff", ""), f"set diff: {dc}")
                lib.require_eq("language = \"ru\"" in root.read_text(), False,
                               "JSON staged wrote config")

                fv = send_json(pty, "get defaults.language")
                lib.require_eq(fv.get("value"), "ru", f"draft value: {fv}")
                lib.require_eq(fv.get("source"), "draft", f"draft source: {fv}")

                diff = send_json(pty, "diff")
                lib.require_eq(diff.get("has_changes"), True, f"diff: {diff}")
                lib.require("+language = \"ru\"" in diff.get("diff", ""), f"diff text: {diff}")

                saved = send_json(pty, "save")
                lib.require_eq(saved.get("message"), "draft saved", f"save message: {saved}")
                lib.require(saved.get("backup_id"), f"save backup: {saved}")
                lib.require('language = "ru"' in root.read_text(), "JSON save wrote config")

                backups = send_json(pty, "backups")
                items = backups.get("backups", [])
                lib.require_eq(len(items), 1, f"backups: {backups}")
                lib.require_eq(items[0].get("command"), "draft save", f"backup command: {items}")

                mark = (len(pty.out), len(pty.err))
                pty.send_line("quit")
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"JSON quit rc; {pty.out_text[-300:]!r}")
                lib.require(PROMPT not in pty.out_text, "JSON prompt leaked into stdout")
            lib.require_eq(lib.processes_under(env.root), [], "leftover processes")
        finally:
            env.cleanup()

    def t_quiet_console() -> None:
        env = lib.Env(rd, "quiet")
        try:
            env.write_standard_config()
            with lib.PtySession(env, [str(lib.VOICE_BIN), "ctl", "console", "--quiet"]) as pty:
                wait_for(pty, lambda: "voicego ctl console (" in pty.out_text,
                         "quiet console banner")
                lib.require(PROMPT not in pty.out_text, "banner/prompt in quiet mode")
                mark = (len(pty.out), len(pty.err))
                pty.send_line("get defaults.engine")
                wait_for(pty, lambda: "alpha" in pty.out_text[mark[0]:], "quiet get output")
                lib.require(PROMPT not in pty.out_text, "prompt printed in quiet mode")
                lib.require(PROMPT not in pty.err_text, "prompt printed to stderr in quiet mode")
                mark = (len(pty.out), len(pty.err))
                pty.send_line("get defaults.bogus")
                pty.send_line("get defaults.engine")
                wait_for(pty, lambda: "alpha" in pty.out_text[mark[0]:], "quiet get after error")
                lib.require_eq(pty.err_text[mark[1]:], "",
                               f"quiet console error output: {pty.err_text[mark[1]:]!r}")
                pty.send_line("quit")
                rc = pty.wait(10)
                lib.require_eq(rc, 0, f"quiet quit rc; {pty.out_text[-300:]!r}")
            lib.require_eq(lib.processes_under(env.root), [], "leftover processes")
        finally:
            env.cleanup()

    tests = [
        ("non_tty_and_args", t_non_tty_and_args),
        ("plain_draft_flow", t_plain_draft_flow),
        ("dirty_quit_and_eof", t_dirty_quit_and_eof),
        ("save_reload_and_revert", t_save_reload_and_revert),
        ("json_console", t_json_console),
        ("quiet_console", t_quiet_console),
    ]
    try:
        for name, fn in tests:
            rep.run(name, fn)
    finally:
        rd.cleanup()
    return rep.summary()


if __name__ == "__main__":
    raise SystemExit(main())
