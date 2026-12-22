#!/usr/bin/env python3
"""End-to-end tests against an isolated voicegod: SSIP discovery and plugin CLI.

Starts a test daemon with the fake engine plugin through
scripts/start_test_daemon.sh (null sink, private socket/pid/XDG dirs) and checks
the SSIP autodiscovery surface, live ctl commands and install/remove while the
daemon is running.

Reload e2e (runtime.json + SIGHUP verification) depends on W5b; when the daemon
does not write runtime.json yet, the live-reload check is skipped explicitly.
Orca/libspeechd/spd-say smoke is a manual/W10 check and is not started here.
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import lib  # noqa: E402

NO_RELOAD_REASON = "--no-reload: configuration changed, running daemon not notified"


def expect_rc(res: lib.RunResult, rc: int, what: str) -> None:
    lib.require_eq(res.rc, rc, f"{what}: rc={res.rc} {res.brief()}")


def setup_daemon(
    rd: lib.RunDir, fx: lib.Fixtures, name: str = "d"
) -> tuple[lib.Env, lib.TestDaemon]:
    """Isolated env with a beta fake-engine plugin and a standard null config.

    The env directory name stays short: go-plugin creates unix sockets under
    XDG_RUNTIME_DIR and AF_UNIX paths are limited to 108 bytes.
    """
    env = lib.Env(rd, name)
    lib.write_file(env.libexec / "voicego-engine-beta", fx.fake_bytes, 0o755)
    beta_cfg = env.engine_config_path("beta")
    lib.write_file(beta_cfg, "", 0o600)
    env.write_standard_config(
        defaults_engine="beta",
        with_alpha_entry=False,
        extra=(
            "[[engines.engine]]\n"
            'name = "beta"\n'
            "enabled = true\n"
            f"config = {json.dumps(str(beta_cfg))}\n"
        ),
    )
    daemon = lib.TestDaemon(env, engine="beta")
    return env, daemon


def ssip_engines(env: lib.Env) -> list[str]:
    with lib.SSIPClient(env.socket_path) as client:
        return client.engines()


def safe_ssip_engines(env: lib.Env) -> list[str]:
    try:
        return ssip_engines(env)
    except Exception:  # noqa: BLE001 - retry loop around a daemon reload
        return []


def test_ssip_discovery_and_ctl_live(rd: lib.RunDir, fx: lib.Fixtures) -> None:
    env, daemon = setup_daemon(rd, fx)
    try:
        daemon.start()
        lib.require(daemon.alive(), "test daemon not alive after start")
        lib.require(env.socket_path.exists(), "daemon socket missing")

        with lib.SSIPClient(env.socket_path) as client:
            lib.require_eq(client.hello(), "OK HELLO", "SSIP HELLO")
            caps = client.capabilities()
            for needle in (
                "framing: text",
                "framing: binary; format=1; max_frame_size=1048576",
                "transport: unix; tls=false",
                "mtls: false",
                "engine: beta",
                "extension: X-PING",
                "extension: X-CAPABILITIES",
                "extension: X-ENGINES",
                "extension: X-LANGUAGES",
                "extension: X-VOICES",
            ):
                lib.require(needle in caps, f"X-CAPABILITIES missing {needle!r}: {caps}")
            lib.require(
                any(c.startswith("version: ") for c in caps),
                f"X-CAPABILITIES missing version: {caps}",
            )

            lib.require_eq(client.engines(), ["beta enabled default"], "X-ENGINES")
            lib.require_eq(client.output_modules(), ["beta"], "LIST OUTPUT_MODULES")
            expect_langs = ["en-US English (US)", "en-GB English (UK)"]
            lib.require_eq(client.x_languages(), expect_langs, "X-LANGUAGES")
            lib.require_eq(client.x_languages("beta"), expect_langs, "X-LANGUAGES beta")
            lib.require_eq(client.list_languages(), expect_langs, "LIST LANGUAGES")
            expect_voices = ["fake-en-us female lazy", "fake-en-gb male lazy"]
            lib.require_eq(client.x_voices(), expect_voices, "X-VOICES")
            lib.require_eq(client.x_voices("beta"), expect_voices, "X-VOICES beta")
            expect_synth = ["fake-en-us\ten-US\tnone", "fake-en-gb\ten-GB\tnone"]
            lib.require_eq(
                client.list_synthesis_voices(), expect_synth, "LIST SYNTHESIS_VOICES"
            )
            lib.require_eq(
                client.list_synthesis_voices("en"),
                expect_synth,
                "LIST SYNTHESIS_VOICES en",
            )
            lib.require_eq(
                client.list_synthesis_voices("beta"),
                [],
                "LIST SYNTHESIS_VOICES beta",
            )
            lib.require_eq(
                client.list_voices_legacy(),
                [
                    "MALE1",
                    "MALE2",
                    "MALE3",
                    "FEMALE1",
                    "FEMALE2",
                    "FEMALE3",
                    "CHILD_MALE",
                    "CHILD_FEMALE",
                ],
                "LIST VOICES",
            )
            lib.require_eq(client.get("output_module"), "beta", "GET output_module")
            lib.require_eq(client.get("language"), "", "GET language")
            lib.require_eq(client.get("synthesis_voice"), "", "GET synthesis_voice")
            lib.require_eq(client.get("voice_type"), "NO_VOICE", "GET voice_type")

        r = env.vg("ctl", "status", "--require-live", "--json")
        expect_rc(r, 0, "ctl status --require-live --json")
        st = r.json()
        lib.require_eq(st["files"]["valid"], True, "status files.valid")
        lib.require_eq(st["live"]["available"], True, "status live.available")
        lib.require_eq(st["live"]["socket"], str(env.socket_path), "status live.socket")
        snap = st["live"]["snapshot"]
        lib.require_eq(
            snap["engines"], [{"name": "beta", "enabled": True, "default": True}],
            "status live snapshot engines",
        )
        lib.require_eq(snap["output_modules"], ["beta"], "status snapshot output modules")
        lib.require_eq(
            [x["code"] for x in snap["languages"]],
            ["en-US", "en-GB"],
            "status snapshot languages",
        )
        lib.require_eq(
            [(v["name"], v["gender"], v["lazy"]) for v in snap["voices"]],
            [("fake-en-us", "female", True), ("fake-en-gb", "male", True)],
            "status snapshot voices",
        )
        lib.require_eq(
            [(v["name"], v["language"]) for v in snap["synthesis_voices"]],
            [("fake-en-us", "en-US"), ("fake-en-gb", "en-GB")],
            "status snapshot synthesis voices",
        )
        lib.require_eq(snap["defaults"].get("OUTPUT_MODULE"), "beta", "snapshot defaults")
        lib.require_eq(snap["capabilities"]["mtls"], False, "snapshot mtls")
        lib.require_eq(snap["capabilities"]["engines"], ["beta"], "snapshot engines list")
        lib.require("runtime" in st and "state" in st["runtime"], "status runtime block")
        lib.require("pending_changes" in st, "status pending_changes present")

        r = env.vg("ctl", "status", "--require-live")
        expect_rc(r, 0, "ctl status --require-live plain")
        for needle in (
            # W5b ctl resolution prefers runtime.json config_path over the user default.
            f"config: {env.root_config} (source: runtime)",
            "files: valid (sha256:",
            "defaults: engine=beta",
            "engines: beta(root,enabled)",
            "endpoints: null(null,default)",
            "runtime:",
            f"live: connected {env.socket_path}",
        ):
            lib.require(needle in r.out, f"status plain missing {needle!r}: {r.brief()}")

        r = env.vg("ctl", "voices", "--json")
        expect_rc(r, 0, "ctl voices --json")
        vj = r.json()
        lib.require_eq(
            [x["code"] for x in vj["languages"]],
            ["en-US", "en-GB"],
            "voices languages",
        )
        lib.require_eq(
            [x["name"] for x in vj["voices"]],
            ["fake-en-us", "fake-en-gb"],
            "voices names",
        )
        lib.require_eq(
            [(x["name"], x["language"]) for x in vj["synthesis_voices"]],
            [("fake-en-us", "en-US"), ("fake-en-gb", "en-GB")],
            "voices synthesis_voices",
        )
        lib.require(isinstance(vj.get("engines"), list), "voices engines is list")
        lib.require(
            isinstance(vj.get("output_modules"), list),
            "voices output_modules is list",
        )
        lib.require_eq(vj.get("errors"), None, "voices errors absent on success")

        r = env.vg("ctl", "voices")
        expect_rc(r, 0, "ctl voices plain")
        lib.require(r.out.startswith(f"source: live ({env.socket_path})"), r.brief())
        lib.require("languages:" in r.out and "en-US\tEnglish (US)" in r.out, r.brief())
        lib.require("voices:" in r.out and "fake-en-us\tfemale" in r.out, r.brief())
        lib.require("synthesis voices:" in r.out, r.brief())

        r = env.vg("ctl", "voices", "beta", "--json")
        expect_rc(r, 0, "ctl voices beta --json")
        lib.require_eq(r.json().get("requested_engine"), "beta", "voices beta engine")
        lib.require_eq(len(r.json()["synthesis_voices"]), 2, "voices beta count")

        r = env.vg("ctl", "voices", "nope", "--json")
        expect_rc(r, 3, "ctl voices unknown engine")
        nj = r.json()
        lib.require_eq(nj.get("requested_engine"), "nope", "voices nope engine")
        errs = nj.get("errors") or {}
        lib.require(
            "X-VOICES nope" in errs and "X-LANGUAGES nope" in errs,
            f"voices nope errors: {errs}",
        )
        lib.require(
            'unknown engine "nope"; known engines: beta' in errs.get("X-VOICES nope", ""),
            f"voices nope error text: {errs}",
        )

        r = env.vg("ctl", "get", "live.capabilities.mtls", "--json")
        expect_rc(r, 0, "ctl get live.capabilities.mtls")
        gj = r.json()
        lib.require_eq(gj.get("value"), False, "live mtls value")
        lib.require_eq(gj.get("source"), "live", "live value source")
        lib.require_eq(gj.get("path"), str(env.socket_path), "live value path")

        r = env.vg("ctl", "show", "live", "--json")
        expect_rc(r, 0, "ctl show live --json")
        selectors = {item["selector"] for item in r.json()}
        for sel in (
            "live.socket_path",
            "live.capabilities",
            "live.engines",
            "live.output_modules",
            "live.languages",
            "live.voices",
            "live.synthesis_voices",
        ):
            lib.require(sel in selectors, f"show live missing {sel}: {selectors}")
        by_sel = {item["selector"]: item["value"] for item in r.json()}
        lib.require_eq(by_sel["live.capabilities"].get("mtls"), False, "show live mtls")
        lib.require_eq(
            [e["name"] for e in by_sel["live.engines"]], ["beta"], "show live engines"
        )
        lib.require(
            all(item.get("source") == "live" for item in r.json()),
            f"show live source: {r.brief()}",
        )

        r = env.vg("ctl", "diff", "--json")
        expect_rc(r, 0, "ctl diff --json live")
        dj = r.json()
        lib.require_eq(dj.get("valid"), True, "diff valid")
        if not dj.get("runtime_verified"):
            lib.require_eq(
                dj.get("message"), "no verified running daemon", "diff no runtime"
            )
    finally:
        daemon.cleanup()


def test_ssip_errors_and_stopped_daemon(rd: lib.RunDir, fx: lib.Fixtures) -> None:
    env, daemon = setup_daemon(rd, fx)
    try:
        daemon.start()
        with lib.SSIPClient(env.socket_path) as client:
            code, cont, final = client.cmd("GET version")
            lib.require_eq((code, cont), (514, []), f"GET version reply: {final}")
            lib.require("ERR PARAMETER INVALID" in final, f"GET version: {final}")
            code, cont, final = client.cmd("X-VOICES nope")
            lib.require_eq((code, cont), (514, []), f"X-VOICES nope: {final}")
            lib.require_eq(
                final,
                'ERR PARAMETER INVALID: unknown engine "nope"; known engines: beta',
                "X-VOICES unknown engine",
            )
    finally:
        daemon.cleanup()

    lib.require_eq(lib.processes_under(env.root), [], "no leftover processes")
    lib.require(not daemon.alive(), "daemon should be stopped")
    lib.require(not env.socket_path.exists(), "socket should be removed after stop")
    lib.require(not daemon.pidfile.exists(), "pidfile should be removed after stop")

    r = env.vg("ctl", "status", "--require-live", "--json")
    expect_rc(r, 4, "ctl status --require-live after stop")
    lib.require_eq(r.json()["live"]["available"], False, "status live after stop")
    r = env.vg("ctl", "status", "--require-live")
    expect_rc(r, 4, "ctl status --require-live plain after stop")
    lib.require("live SSIP" in r.err and "--require-live" in r.err, r.brief())

    r = env.vg("ctl", "voices")
    expect_rc(r, 4, "ctl voices after stop")
    lib.require("daemon socket unavailable" in r.err, r.brief())

    r = env.vg("ctl", "voices", "--json")
    expect_rc(r, 4, "ctl voices --json after stop")

    r = env.vg("ctl", "get", "live.capabilities.mtls", "--json")
    expect_rc(r, 4, "ctl get live after stop")

    r = env.vg("ctl", "show", "live", "--json")
    expect_rc(r, 4, "ctl show live after stop")

    r = env.vg("ctl", "diff", "--json")
    expect_rc(r, 0, "ctl diff after stop")
    lib.require_eq(
        r.json().get("message"), "no verified running daemon", "diff after stop"
    )


def test_plugin_no_reload_live_daemon(rd: lib.RunDir, fx: lib.Fixtures) -> None:
    env, daemon = setup_daemon(rd, fx)
    gamma1 = fx.build_bundle("gamma", "1.0.0", display_name="Gamma Engine")
    try:
        daemon.start()
        pid = daemon.pid
        lib.require(pid is not None and lib.pid_alive(pid), "daemon pid before install")
        baseline = ssip_engines(env)
        lib.require_eq(baseline, ["beta enabled default"], "baseline SSIP engines")

        r = env.vg(
            "plugin", "install", "--file", gamma1.path,
            "--trust-key", fx.trust_main, "--no-reload", "--json",
        )
        expect_rc(r, 0, "install gamma --no-reload")
        op = r.json()
        lib.require_eq(op.get("action"), "install", "install action")
        lib.require_eq(op.get("engine"), "gamma", "install engine")
        lib.require_eq(op.get("version"), "1.0.0", "install version")
        lib.require_eq(op.get("changed"), True, "install changed")
        lib.require_eq(op.get("dropin_path"), str(env.dropin_path("gamma")), "dropin path")
        lib.require_eq(op.get("config_seeded"), True, "config seeded")
        lib.require(env.dropin_path("gamma").exists(), "gamma drop-in missing")
        lib.require(env.engine_config_path("gamma").exists(), "gamma config missing")
        lib.require(env.ledger_path("gamma").exists(), "gamma ledger missing")
        lib.require(
            (env.plugins_root / "voicego-engine-gamma").is_symlink(),
            "gamma symlink missing",
        )
        rel = op.get("reload") or {}
        lib.require_eq(rel.get("skipped"), True, "no-reload skipped")
        lib.require_eq(rel.get("reason"), NO_RELOAD_REASON, "no-reload reason")
        lib.require_eq(rel.get("exit_code"), 0, "no-reload exit code")

        lib.require(daemon.alive(), "daemon alive after install")
        lib.require_eq(daemon.pid, pid, "daemon pid unchanged after install")
        lib.require_eq(ssip_engines(env), baseline, "SSIP engines unchanged (--no-reload)")

        r = env.vg("ctl", "validate", "--json")
        expect_rc(r, 0, "ctl validate after install")
        lib.require_eq(r.json().get("valid"), True, "config valid after install")
        r = env.vg("ctl", "engine", "list", "--json")
        expect_rc(r, 0, "ctl engine list")
        names = {e["name"]: e for e in r.json().get("engines", [])}
        lib.require("gamma" in names, f"engine list missing gamma: {names}")
        lib.require_eq(names["gamma"].get("source"), "drop-in", "gamma engine source")
        lib.require_eq(names["gamma"].get("enabled"), True, "gamma engine enabled")

        r = env.vg("ctl", "status", "--require-live", "--json")
        expect_rc(r, 0, "ctl status live after install")
        lib.require_eq(r.json()["live"]["available"], True, "live after install")

        r = env.vg("plugin", "remove", "gamma", "--yes", "--no-reload", "--json")
        expect_rc(r, 0, "remove gamma --no-reload")
        op = r.json()
        lib.require_eq(op.get("action"), "remove", "remove action")
        lib.require_eq(op.get("engine"), "gamma", "remove engine")
        rel = op.get("reload") or {}
        lib.require_eq(rel.get("skipped"), True, "remove no-reload skipped")
        lib.require_eq(rel.get("reason"), NO_RELOAD_REASON, "remove no-reload reason")
        lib.require(not env.dropin_path("gamma").exists(), "gamma drop-in not removed")
        lib.require(not env.ledger_path("gamma").exists(), "gamma ledger not removed")
        lib.require(
            not (env.plugins_root / "voicego-engine-gamma").exists(),
            "gamma activation symlink not removed",
        )
        lib.require(daemon.alive(), "daemon alive after remove")
        lib.require_eq(daemon.pid, pid, "daemon pid unchanged after remove")
        lib.require_eq(ssip_engines(env), baseline, "SSIP engines unchanged after remove")
    finally:
        daemon.cleanup()


def require_reload_attempted(rel: dict, what: str) -> None:
    """Assert JSON reload outcome represents a successful live reload.

    ``skipped`` is omitted when false (``omitempty``), so absence means not
    skipped; require the positive attempted/accepted signals as well.
    """
    lib.require_eq(rel.get("skipped", False), False, f"{what}: skipped must be false/absent")
    lib.require_eq(rel.get("attempted"), True, f"{what}: attempted")
    lib.require_eq(rel.get("reason"), "daemon reloaded", f"{what}: reason")
    lib.require_eq(rel.get("exit_code"), 0, f"{what}: exit_code")
    result = rel.get("result") or {}
    lib.require_eq(result.get("outcome"), "accepted", f"{what}: outcome")


def test_plugin_auto_reload(rd: lib.RunDir, fx: lib.Fixtures) -> None:
    env, daemon = setup_daemon(rd, fx)
    gamma1 = fx.build_bundle("gamma", "1.0.0", display_name="Gamma Engine")
    try:
        daemon.start()
        pid = daemon.pid
        baseline = ssip_engines(env)

        r = env.vg(
            "plugin", "install", "--file", gamma1.path,
            "--trust-key", fx.trust_main, "--json",
        )
        expect_rc(r, 0, "install gamma auto-reload")
        op = r.json()
        lib.require_eq(op.get("changed"), True, "auto install changed")
        rel = op.get("reload") or {}
        runtime_present = env.runtime_file().exists()
        if not runtime_present:
            lib.require_eq(rel.get("skipped"), True, "auto reload skipped without runtime")
            lib.require(daemon.alive() and daemon.pid == pid, "daemon alive after auto install")
            lib.require_eq(ssip_engines(env), baseline, "SSIP unchanged without runtime")
            lib.skip(
                "running daemon did not write runtime.json (W5b pending); "
                "verified live SIGHUP reload not exercised"
            )

        require_reload_attempted(rel, "auto reload with runtime")
        lib.require(daemon.alive() and daemon.pid == pid, "daemon pid stable across reload")
        ok = lib.wait_for(
            lambda: any(e.startswith("gamma ") for e in safe_ssip_engines(env)),
            timeout=15.0,
        )
        lib.require(ok, f"gamma not visible over SSIP after reload: {ssip_engines(env)}")

        r = env.vg(
            "plugin", "remove", "gamma", "--yes", "--json",
        )
        expect_rc(r, 0, "remove gamma auto-reload")
        op = r.json()
        rel = op.get("reload") or {}
        require_reload_attempted(rel, "auto remove reload")
        ok = lib.wait_for(
            lambda: not any(e.startswith("gamma ") for e in safe_ssip_engines(env)),
            timeout=15.0,
        )
        lib.require(ok, f"gamma still visible over SSIP after remove: {ssip_engines(env)}")
    finally:
        daemon.cleanup()


def main() -> int:
    rep, rd, fx = lib.common_setup("daemon-ssip")
    try:
        rep.run("ssip_discovery_and_ctl_live", lambda: test_ssip_discovery_and_ctl_live(rd, fx))
        rep.run("ssip_errors_and_stopped_daemon", lambda: test_ssip_errors_and_stopped_daemon(rd, fx))
        rep.run("plugin_no_reload_live_daemon", lambda: test_plugin_no_reload_live_daemon(rd, fx))
        rep.run("plugin_auto_reload", lambda: test_plugin_auto_reload(rd, fx))
        rep.skip(
            "orca_libspeechd_smoke",
            "Orca/libspeechd/spd-say smoke is a manual check deferred to W10; "
            "this suite never starts Orca or the session bus",
        )
    finally:
        rd.cleanup()
    return rep.summary()


if __name__ == "__main__":
    raise SystemExit(main())
