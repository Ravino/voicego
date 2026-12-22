# W10 isolated live QA — voicego v2.7.0 (W5b reload / runtime.json / systemd ExecReload)

- Date: 2026-12-22
- Role: linux-platform-engineer
- Work tree: uncommitted W5b working tree on `main` (HEAD `201ad660208b`, dirty);
  built binary reports `voicegod v0.0.0-20261222114500-201ad660208b+dirty`
  (`go=go1.26.12 os=linux arch=amd64`).
- Scope: isolated live QA only. No source edits, no commits, no production
  service/audio/Orca/session-bus actions.
- All scratch binaries, logs, configs and state live under
  `/run/user/1000/vgt/`; the user's production `voicegod` was only observed
  read-only (`systemctl --user show`, active/running MainPID `2381057` before
  and after).

## Build and linkage invariant (step 1)

Toolchain setup (must export `GOROOT` on its own line; in a single `export
GOROOT=... PATH=$GOROOT/bin` the old empty `GOROOT` is used and system Go
1.24.4 fails `go.mod requires go >= 1.26.0`):

```sh
export GOROOT=/home/evgeniy.nekrasov/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.linux-amd64
export PATH="$GOROOT/bin:$PATH" GOPATH=/www/voicego/.toolchain/gopath \
  GOCACHE=/www/voicego/.toolchain/gocache GOTOOLCHAIN=local
```

Built into `/run/user/1000/vgt/w10-bin/`:

- `voicego`, `voicegod`, `voicego-engine-fake`, `voicego-plugin` (all rc 0).
- `make verify-ldd` rc 0, `verify-ldd: all linkage assertions passed`
  (`/run/user/1000/vgt/w10-verify-ldd.log`): `voicegod` has no
  espeak/espeak-ng/RHVoice/piper/onnxruntime and no hard `libpipewire` link,
  keeps audio CGO (`libasound`, `libjack`, `libsamplerate`); `voicego` CLI is
  pure Go with no TTS/audio/pipewire libs; espeak-ng plugin links only
  `libespeak-ng`.

## Isolated daemon startup and runtime.json (step 2)

Harness: `scripts/start_test_daemon.sh` with a dedicated environment under
`/run/user/1000/vgt/w10-live/` (`config/voicego/voicego.toml`, runtime
`rt/voicego/runtime.json`, socket `rt/voicego/voicego.sock`, pidfile
`rt/voicego/voicego.sock.pid`, log `daemon/voicegod.log`); fake `beta` engine
plugin and `output_module = "null"`.

- Started as pid `87595`, pgid `87595`; on-disk image matched
  `/proc/87595/exe` = `/run/user/1000/vgt/w10-live/daemon/voicegod`.
- Startup wrote `rt/voicego/runtime.json` (mode `0600`) with
  `schema_version: 1`, `pid: 87595`, `transport.unix_socket` equal to the
  isolated socket, `config_path` equal to the isolated config, `generation: 0`
  and engine entry for `beta`.
- SSIP socket answered `HELLO`/capabilities/engines/output modules over the
  isolated socket; `beta` enabled/default, output module `null`.

## SIGHUP reload cases (step 3)

All checks used the isolated daemon above; pid stayed `87595` and alive on
every case (no restart).

1. **Reloadable setting.** Changed `[defaults].language` to `en-US` in the
   isolated config, sent `SIGHUP` to pid 87595. `runtime.json` generation
   `0 -> 1`; `last_reload.outcome = accepted`, `changed =
   ["defaults.language","engines.kept:beta"]`; SSIP `GET language` returned
   `en-US`; daemon pid unchanged.
2. **Restart-required setting.** Changed `[transports.unix].path` to an
   alternate socket path, sent `SIGHUP`. Generation `1 -> 2`,
   `outcome = accepted`, `changed = []`, `restart_required =
   ["transports.unix.path"]`, `restart_required_files = [isolated config]`.
   The old socket still answered `HELLO`, the alternate socket was not
   created, and the pid stayed alive (setting left unapplied).
3. **Malformed config.** Appended invalid TOML to the isolated config, sent
   `SIGHUP`. Generation `2 -> 3`, `outcome = rejected`, decisive error:
   `config: parse root /run/user/1000/vgt/w10-live/config/voicego/voicego.toml: toml: line 25 (last key "engines.engine"): expected '.' or '=', but got 'i' instead`.
   SSIP still answered `HELLO` and `GET language` = `en-US`; daemon alive.
   Restoring the good config and sending `SIGHUP` produced generation
   `3 -> 4`, `outcome = accepted`, `restart_required = []`.
4. **mTLS-disabled SIGHUP.** With no mTLS configured, every reload record had
   `last_reload.mtls.outcome = "disabled"` and the daemon stayed alive.

## Systemd integration (step 4)

- Static: `systemd-analyze --user verify contrib/systemd/voicegod.service`
  rc 0 (`/run/user/1000/vgt/w10-systemd-verify-service.log`);
  `contrib/systemd/voicegod.socket` verify rc 0
  (`w10-systemd-verify-socket.log`). The legacy file
  `contrib/systemd/voicegod.service.hardened` cannot be passed directly to
  systemd-analyze because of the `.hardened` suffix
  (`Failed to prepare filename ...: Invalid argument`); a scratch copy named
  `voicegod-hardened.service` verified rc 0
  (`w10-systemd-verify-hardened2.log`). Its unit body is identical to
  `voicegod.service` except the header comment.
- Both units contain `ExecReload=/bin/kill -HUP $MAINPID`
  (`contrib/systemd/voicegod.service:37`, `voicegod.service.hardened:61`).
- Transient test unit only: created `vg-w10-sdtest-89422.service` with
  `systemd-run --user --unit=... --collect --service-type=simple --property=ExecReload="/bin/kill -HUP \$MAINPID"`
  pointing at a scratch copy of `voicegod`, isolated XDG root/socket/config,
  fake `beta` engine and null sink. MainPID `89433`; socket accepted. Changed
  language to `en-GB` and ran `systemctl --user reload
  vg-w10-sdtest-89422.service`: generation `0 -> 1`, `outcome = accepted`,
  changed `["defaults.language","engines.kept:beta"]`, `mtls = disabled`, SSIP
  returned `en-GB`. `systemctl --user stop` left it inactive/`LoadState=not-found`
  with no leftover processes.
- Production unit untouched: `systemctl --user show -p MainPID,ActiveState`
  remained active/running MainPID `2381057`.

## Client compatibility smoke (step 5)

Against the isolated daemon/socket:

- `spd-say -O` -> `OUTPUT MODULES` / `beta` (rc 0); `spd-say -L` ->
  `fake-en-us en-US none`, `fake-en-gb en-GB none` (rc 0);
  `spd-say -w -l en-US "W10 spd-say smoke"` rc 0. Daemon log shows client
  connections and `beta` synthesis; metrics snapshot showed
  `requests_accepted_speak=3`, `requests_completed_total=3`.
- Python `speechd` 0.12.0 `SSIPClient(..., address=<isolated socket>,
  autospawn=False)`: output module `beta`; `speak(..., callback=..., event_types=(BEGIN, END))`
  received begin/end callbacks, rc 0.
- Binary SSIP probe `/run/user/1000/vgt/w10-binary-probe.py`:
  `HELLO` -> `200 OK HELLO`; `SET CLIENT_NAME` -> `208 OK CLIENT NAME SET`;
  notification enable -> `220 OK NOTIFICATION SET`; `SPEAK 16` ->
  `230 OK RECEIVING DATA`; data frame -> `225 OK MESSAGE QUEUED`; then
  `701 BEGIN` and `702 END`; `QUIT` -> `231 HAPPY HACKING`.
- Orca compatibility inspected statically only (no Orca process
  launched/signalled): installed `orca 48.1-1+deb13u2`, `libspeechd`/
  `speech-dispatcher`/`python3-speechd` `0.12.0-5`. `contrib/orca/voicegofactory.py`
  uses the installed `SSML.markupText`, creates `speechd.SSIPClient(...,
  autospawn=False)`, and `contrib/orca/orca-customizations.py` registers the
  factory in `orca.settings.speechFactoryModules`; installed Orca exposes those
  symbols.

## Plugin install/remove/reload smoke (step 6)

### Fixture plugin auto-reload

First attempt using the e2e harness `RunDir` layout failed before handshake
because the runtime path was too long for Linux `sun_path` (worst path 111
bytes); this is the known long-runtime-dir go-plugin limit, not a daemon
reload defect. Decisive lines
(`/run/user/1000/vgt/w10-plugin-diag.log`):

```text
voicego-engine: plugin init error: error="listen unix /run/user/1000/vgt/w8b-93245-29989b/d-001/rt/voicego/plugins/g-2383659759/plugin-dir2652070959/plugin3301943175: bind: invalid argument"
engine "gamma" handshake failed: Unrecognized remote plugin message:
Failed to read any lines from plugin's stdout
```

Rerun with short isolated root `/run/user/1000/vgt/w10p/x-001` (worst path
99 bytes), logs `/run/user/1000/vgt/w10-plugin-smoke2.log`:

- Start: pid `95108`, generation `0`, runtime engines `["beta"]`, SSIP
  `["beta enabled default"]`.
- `voicego plugin install --file <gamma signed fixture bundle> --trust-key
  <test key> --json` rc 0: `reload.attempted = true`, `reload.reason = "daemon reloaded"`,
  `reload.exit_code = 0`, `reload.result.outcome = accepted`,
  `baseline_generation = 0`, `record_generation = 1`, changed
  `["engines.added:gamma","engines.d:+.../gamma.toml","engines.kept:beta"]`,
  warnings `null`. The `skipped` key is absent (false is omitted by
  `json:"skipped,omitempty"`). After install: daemon alive, pid unchanged,
  generation `1`, runtime engines `["beta","gamma"]`, SSIP
  `["beta enabled default","gamma enabled"]`, `gamma_visible = true`.
- `voicego plugin remove gamma --yes --json` rc 0: reload attempted true,
  reason `"daemon reloaded"`, exit 0, outcome `accepted`,
  `baseline_generation = 1`, `record_generation = 2`, changed includes
  `engines.removed:gamma`. After remove: generation `2`, pid unchanged/alive,
  runtime engines `["beta"]`, SSIP `["beta enabled default"]`,
  `gamma_removed = true`.
- Cleanup: daemon stopped, `leftover_processes = []`, run dir removed.

Existing e2e `tests/e2e/test_daemon_ssip.py` (log
`/run/user/1000/vgt/w10-e2e-daemon-ssip.log`) has two failures, both stale
expectations rather than reload failures:

1. `ssip_discovery_and_ctl_live`: `status plain missing 'config: ... (source: user)'`;
   actual output is `(source: runtime)`, consistent with W5b ctl resolution
   prioritizing `runtime.json` `config_path` over the user default.
2. `plugin_auto_reload`: `auto reload not skipped with runtime: got None,
   want False`; actual install/remove reloads succeeded, but the JSON omits
   `skipped` when false because of `omitempty`. Also the harness `RunDir`
   runtime path can trigger the long-`sun_path` gamma handshake failure above.

### Classic espeak and core espeak-ng real-tag checks

- `scripts/check_native_prereqs.sh espeak espeak-ng` rc 0:
  both `<espeak/speak_lib.h> + -lespeak` and
  `<espeak-ng/speak_lib.h> + -lespeak-ng` are present.
- Classic `espeak_real` legacy bundle:
  `python3 cmd/voicego-engine-espeak/build_bundle.py --out /run/user/1000/vgt/w10-espeak/legacy`
  rc 0; binary links `libespeak.so.1`.
  `voicego-plugin check .../legacy/voicego-engine-espeak --config .../legacy/espeak.example.toml --json`
  rc 1, `ok=false`, 19 errors, all duplicate voice names for language `fa`
  (e.g. `ListVoices: duplicate voice name "female2" for language "fa"
  (entries 531 and 550)`), matching the known classic-espeak W6 conformance
  blocker. W6 wrapper
  `python3 scripts/build_espeak_plugin_bundle.py --input-dir .../legacy --out-dir .../w6 --allow-unsigned --arch amd64 --revision w10test`
  rc 0 produced `espeak-1.0.0-linux-amd64.tar.gz` (sha256
  `ceb091f824a8a868e7da6408dee4db94e4cc5e16c5a365cf4a9fb27284ccd656`,
  9,765,579 bytes).
- Isolated dry-run in fresh XDG root with minimal root config:
  `voicego plugin install --file .../w6/espeak-1.0.0-linux-amd64.tar.gz
  --allow-unsigned --dry-run --json` rc 0; plan would install `espeak 1.0.0`
  under the isolated data/config roots, warning `bundle is unsigned
  (--allow-unsigned)`, `reload.attempted=false`, `reload.skipped=true`,
  `reload.reason="--dry-run: no changes applied"`, `reload.exit_code=0`; no
  plugin version/symlink/drop-in/config files were written (only the isolated
  state lock file). A real install without `--no-check` would be blocked by
  the conformance failures above.
- Core `espeak_ng_real`:
  `go build -tags espeak_ng_real -o /run/user/1000/vgt/w10-espeak/voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng`
  rc 0; links `libespeak-ng.so.1`.
  `voicego-plugin check .../voicego-engine-espeak-ng --config cmd/voicego-engine-espeak-ng/espeak-ng.example.toml --json`
  rc 1, `ok=false`, 151 errors: 46 `ListVoices: voice ... contains whitespace
  or control characters`, 104 duplicate voice names, and 1 `GetInfo:
  default_voice = "English (America)" is not in the voice catalog
  (ListVoices)`. This is a real-tag conformance finding for the core engine;
  espeak-ng is core-bundled and has no W6 plugin-bundle install path, so no
  plugin install dry-run applies to it.

## Cleanup confirmation (step 7)

- Terminated only the isolated daemon process group after verifying
  `/proc/87595/exe` was the scratch binary: `kill -TERM -87595`.
- Result: `DAEMON_STOPPED`, child plugin pid `87607` gone; process scan for
  `/run/user/1000/vgt/` returned no processes; transient systemd unit
  `vg-w10-sdtest-89422.service` is inactive and `LoadState=not-found`.
- Fixture plugin smoke run dir removed; all evidence retained under
  `/run/user/1000/vgt/` (build logs, binary probes, plugin logs, systemd logs,
  espeak artifacts, isolated envs).
- Production `voicegod.service` remained active/running MainPID `2381057`;
  no live audio, speech-dispatcher, Orca, or session-bus action was taken.
