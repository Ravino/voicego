# Isolated Orca 48.1 smoke test against voicego (2026-12-23)

## Result

**Orca 48.1 was exercised end-to-end in isolation.** Both the `contrib/orca`
add-on (`voicegofactory`) and stock Orca `speechdispatcherfactory` (normal
launch) spoke through an isolated test `voicegod` -> real `espeak-ng` plugin
-> `null` sink. No live session, D-Bus/AT-SPI bus, audio device, speechd or
production `voicegod` was used or signalled.

One stock-path bug found: `orca --speech-system speechdispatcherfactory`
fails with `312: ERR COULDN'T SET OUTPUT MODULE: unknown module "default"`
(see below). The add-on masks the same rejected request.

This supersedes the "no live Orca session was run in this pass" note in
`contrib/orca/README.md` for isolated smoke only; desktop AT-SPI apps and audio remain untested.

## Environment and isolation

- Host Debian 13; repo HEAD `364e2aa` (fresh binaries built from it).
- `orca` package 48.1-1+deb13u2 (AT-SPI2 2.56.2), `python3-speechd`
  0.12.0-5, `Xvfb` 2:21.1.16, `dbus-run-session`, `xdotool` available;
  `weston` not installed.
- Built from HEAD: stub `voicegod` (null sink compiled in) and
  `voicego-engine-espeak-ng` with `-tags espeak_ng_real`.
- Test dirs: `/tmp/user/1000/voicego-orca-test` (config, isolated `HOME`,
  logs, add-on prefs); `/run/user/1000/vgto` (`XDG_RUNTIME_DIR=/run/user/1000/vgto/run`,
  `plugin_dir=/run/user/1000/vgto/libexec` mode 700; socket
  `/run/user/1000/vgto/run/voicego/voicego.sock`).
- Test daemon: `env -i` + `setsid`, config with `output_module = "null"`,
  eager `espeak-ng` engine, `[[include.output]]` null sidecar. Ready log:
  `voicegod: ready pid=771590 version=v0.0.0-20261223061012-364e2aa1dbac+dirty engines=1 sinks=1`;
  `engine ready engine=espeak-ng voices=14701`.
- Xvfb: `Xvfb :77 -screen 0 1024x768x24 -nolisten tcp` (pid 771675).
- Orca launched with `setsid env -i ... HOME=$BASE/home DISPLAY=:77
  XDG_RUNTIME_DIR=/run/user/1000/vgto/run XDG_CONFIG_HOME=... XDG_DATA_HOME=...
  XDG_CACHE_HOME=... XDG_STATE_HOME=... TMPDIR=$BASE/tmp
  GSETTINGS_BACKEND=memory VOICEGO_SOCKET=unix_socket:<sock>
  SPEECHD_ADDRESS=unix_socket:<sock> SPEECHD_CMD=/bin/false
  dbus-run-session -- /usr/bin/orca -u "$BASE/orca-prefs"
  --speech-system voicegofactory --debug-file ...`
  (add-on files pre-copied unmodified into `orca-prefs/`).
- Isolation: private `dbus-daemon` inside `dbus-run-session`, private
  `at-spi-bus-launcher`/`dbus-broker`/`gvfsd` in the same process group,
  separate `HOME`/XDG dirs, memory GSettings, `DISPLAY=:77`, null sink,
  `SPEECHD_CMD=/bin/false` blocking speechd autospawn. Do **not** pass
  Orca `-r`: its `cleanup()` runs `pgrep -u <uid> -x orca` and SIGKILLs
  other Orcas. Orca clears `/proc/<pid>/environ` (0 bytes); isolation evidence
  is the launch wrapper/process group.

## Runs (2026-12-23, MSK)

1. **Add-on path (PASS).** Debug log: valid factories include
   `voicegofactory`; `SPEECH: Using speech server factory: voicegofactory`;
   `SPEECH OUTPUT: 'Screen reader on.'`. On isolated `DISPLAY=:77`,
   `xdotool key Insert+t` produced `SPEECH OUTPUT: 'insert'` and
   `SPEECH OUTPUT: '12:39:32 PM'`. Voicegod: `client connected client_id=1`,
   `SET`/`HISTORY`/`SPEAK`; 3 SPEAKs resolved `en` -> `en-US`
   `English_(America)`; synth `chunks=69/38/116`,
   `bytes=56974/32224/98888`, `duration_ms=8/2/16`; null sink opened
   `rate=22050`.
2. **Stock `speechdispatcherfactory`, normal launch (PASS).** Empty prefs
   dir, same isolated env, no `--speech-system` flag. Debug log:
   `Using speech server factory: speechdispatcherfactory`; spoke
   `'Screen reader on.'` and `'12:40:49 PM'` (via `Insert+t`). Voicegod:
   client 3, `msg_id=5..7`, resolved `en-US` `English_(America)`,
   `chunks=68` (`bytes=56950`) and `chunks=110` (`bytes=93944`).
3. **Stock factory with `--speech-system speechdispatcherfactory` (FAIL).**
   Orca connects (client 2) and synthesizes `'Screen reader on.'`
   (`msg_id=4`, `chunks=69`), then crashes during script activation:
   Orca's CLI override sets `speechServerInfo=['Default Synthesizer','default']`;
   `update_synthesizer` sees `GET OUTPUT_MODULE` = `espeak-ng`, sends
   `SET OUTPUT_MODULE default`, and voicego returns:
   `312: ERR COULDN'T SET OUTPUT MODULE: unknown module "default"; known modules: espeak-ng`
   Traceback path: `speech_and_verbosity_manager.update_synthesizer` ->
   `speechdispatcherfactory.setOutputModule` -> `speechd/client.py:903`.
   The add-on hits the same `SET` (debug: `Updating synthesizer from
   espeak-ng to default.`) but `voicegofactory._send_command` swallows the
   `SSIPCommandError`, so it keeps working.
- Benign headless warnings only: no desktop AT-SPI path/name, systemd1
  activation failed, BrlAPI absent, clipboard/gvfs fallbacks.

## Teardown

Killed only owned processes/pgids: Orca child 771740/pgid 771738, stock
pgids 773982 (crashed) and 774321, Xvfb 771675, test voicegod 771590.
Voicegod log: `shutdown phase 3_engine_shutdown ... phase 5_auxiliary`,
`voicegod: stopped total_ms=2.903985 phases_ok=true budget_exhausted=false`;
socket and `X77` removed. Afterwards: no process references
`voicego-orca-test`, `/run/user/1000/vgto`, or `Xvfb :77`. Production
`voicegod` pid 589608 (start Wed Dec 23 09:17:19) and live speech-dispatcher
pid 1460299 (start Mon Dec 21 22:18:29) kept the same PIDs/start times.
Test dirs/logs remain under `/tmp/user/1000/voicego-orca-test` (mode 700).

## Residual risks and owner-approved manual procedure

Not covered: real desktop app focus/AT-SPI tree/say-all marks, per-application
language switching, real audio output (latency/underrun), Orca GUI, braille,
or the state where live speech-dispatcher and voicego contend for Orca.

Manual live test (only after owner approval; do not restart production
services from automation):

1. Back up `~/.local/share/orca/` and copy `voicegofactory.py` +
   `orca-customizations.py` there (merge if customizations already exist).
2. Confirm voicego production listens at
   `$XDG_RUNTIME_DIR/voicego/voicego.sock` (or export matching
   `VOICEGO_SOCKET=unix_socket:<path>`).
3. Quit/restart Orca yourself with `ORCA_VOICEGO_DEFAULT=1 orca` (or choose
   *VoiceGo* in Preferences -> Voice -> Speech system). Avoid `orca -r`.
4. Verify "Screen reader on", `Insert+T` time, say-all in a real app, a
   Russian/mixed-language utterance, and audible output; inspect voicegod
   log for client/voices. Remove add-on / restore preferences afterwards.
5. Stock Orca alternative: export
   `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock` and
   disable autospawn (`SPEECHD_CMD=/bin/false` or `DisableAutoSpawn`), then
   launch Orca normally **without** `--speech-system speechdispatcherfactory`.

Follow-up for voicego SSIP (outside this task): accept Orca's `default` output-module alias or document the stock `--speech-system` limitation.

## After fix (2026-12-23, MSK)

Re-tested the stock CLI path `--speech-system speechdispatcherfactory` against
the uncommitted `SET OUTPUT_MODULE default` fix in `internal/server/session.go`
(worktree HEAD `364e2aa` + dirty; fresh binaries
`v0.0.0-20261223061012-364e2aa1dbac+dirty`), strict isolation as above.

- **Isolation.** Fresh base `/tmp/user/1000/voicego-orca-test/afterfix`,
  runtime `/run/user/1000/vgto/run2` (socket
  `/run/user/1000/vgto/run2/voicego/voicego.sock`), `Xvfb :77`, private
  `dbus-run-session`, empty prefs dir, own HOME/XDG, `GSETTINGS_BACKEND=memory`,
  `VOICEGO_SOCKET`/`SPEECHD_ADDRESS` -> test socket, `SPEECHD_CMD=/bin/false`,
  `null` sink, fresh real-tag `espeak-ng` plugin. Voicegod pid 869649
  (`engines=1 sinks=1`), Xvfb pid 869648.
- **Stock Orca 48.1 PASS.** Launch pid/pgid 869806, Orca pid 869808 stayed
  alive through activation. Debug log: `Using speech server factory:
  speechdispatcherfactory`; `SPEECH OUTPUT: 'Screen reader on.'`;
  `Updating synthesizer from espeak-ng to default.` with no 312/Traceback;
  `Insert+t` produced `SPEECH OUTPUT: 'insert'` and `'01:09:27 PM'`.
  Voicegod synthesized msg_id 1 (`chunks=69 bytes=56974`), msg_id 2
  (canceled), msg_id 3 (`chunks=107 bytes=90920`), resolved `en-US` ->
  `English_(America)`; null sink `rate=22050`; no ERROR/WARN.
- **Direct SSIP probe.** Second client: `GET OUTPUT_MODULE` -> `espeak-ng`;
  `SET self OUTPUT_MODULE default` -> `216 OK OUTPUT MODULE SET`;
  `GET` still `espeak-ng`; `SET self OUTPUT_MODULE bogus` -> `312` (fail-fast
  preserved).
- **Teardown PASS.** Killed only owned pgids/PIDs: Orca 869806 (group TERM),
  voicegod 869649 (`phase 0..5`, `phases_ok=true`, `total_ms=3.282701`),
  engine 869659 exited, Xvfb 869648 (X77 removed). No process references the
  test dirs/socket/display afterwards. Production `voicegod` 589608 (start
  09:17:19), live speech-dispatcher 1460299, pipewire 1460316 kept identical
  PIDs/start times; live audio/session untouched.
- **Residual.** Real audio output/desktop AT-SPI/GUI/braille still untested;
  a real engine literally named `default` is covered only by unit tests.
  Fix remained uncommitted at test time; directories left under
  `/tmp/user/1000/voicego-orca-test/afterfix` and `/run/user/1000/vgto`.
