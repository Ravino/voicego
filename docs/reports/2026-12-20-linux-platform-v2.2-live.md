# v2.2 linux-platform-engineer live validation (L1.2/L1.3)

Date: 2026-12-20. Branch `feat/v2.2` (uncommitted tree). Host: Debian 13
(kernel 7.3.4), amd64. No production path, service, audio daemon or hardware
device was touched; every daemon was our own `setsid` process group, verified
by `readlink /proc/<pid>/exe == /www/voicego/build/v22/voicegod` before
SIGTERM, with all artifacts under `/www/voicego/build/v22/` and
`/tmp/user/1000/voicego-test/v22-live/`. Never killed by name.

## Environment and prerequisites

- RAM before runs: `free -g` 30 total / 10 available; `/proc/pressure/memory`
  avg10 0.01 — no `GOMAXPROCS=6` needed.
- `scripts/check_native_prereqs.sh`: sinks (alsa, jack, samplerate) OK;
  `espeak_ng_real` OK; `piper_real` Go module OK; `espeak_real` and
  `rhvoice_real` headers/libraries MISSING.
- No piper voice models on host; no `jackd` executable (only libjack 1.9.22
  and libjack2 dev); no `snd-aloop` module/card and no Loopback card in
  `/proc/asound/cards`. PipeWire/JACK/ALSA daemons were not started or queried.

## Builds (all in `build/v22/`)

```sh
. ./.envrc
go build ./...                                             # OK, includes cmd/voicego-plugin
go build -o build/tmp/voicego-plugin ./cmd/voicego-plugin  # OK
go build -tags alsa_real,jack_real -o build/v22/voicegod ./cmd/voicegod
go build -tags espeak_ng_real -o build/v22/plugins/voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng
go build -tags piper_real -o build/v22/plugins/voicego-engine-piper ./cmd/voicego-engine-piper
```

A scratch probe engine (`build/v22/probe/`, not committed; public packages
only) was built into `build/v22/plugins/voicego-engine-probe` to emit a
deterministic 440 Hz / 0.5-amplitude / 22050 Hz / 400 ms mono tone as either
S16LE or F32LE.

## L1.2 packaging checks

- `make systemd-units` and `bash scripts/check_systemd_units.sh` -> ok.
- `bash scripts/plugin_contract_check.sh` -> all checks passed (public import
  boundary, enginetest/voicego-plugin tests, offline external module,
  `voicego-plugin check` smoke).
- `bash -n` on `scripts/build_release.sh`, `scripts/release_check.sh`,
  `packaging/build_packages.sh`, `packaging/install.sh` -> ok.
- `ALLOW_MISSING_ENGINES=1 UPX=0 SKIP_PACKAGING=1 VERSION=v2.2-live-dryrun
  RELEASE_ROOT=/www/voicego/build/v22/release-dryrun bash scripts/build_release.sh`
  -> exit 0. Built voicegod, espeak-ng and piper; skipped espeak/rhvoice for
  missing native prerequisites; all linkage assertions passed for built
  binaries; piper RUNPATH normalized and resolves from staged `lib/`.
  `cmd/voicego-plugin` is not staged (source-only per `scripts/README.md` /
  v2.2 plan), so release packaging assumptions are unaffected.
- `scripts/release_check.sh` was not run: existing `build/release/` artifacts
  are v2.0.5-local.1 from before this tree, and a full new release build was
  out of scope for this pass.
- Removed stale untracked binary `examples/external-engine/voicego-engine-hello`
  (19,286,330 bytes).

## Config/doc drift fixes

- `configs/engines/rhvoice.toml`: warmup comment now states eager engines run
  the supervisor warmup synth at boot (`internal/plugin/supervisor.go`), lazy
  engines are not warmed.
- `configs/voicego.toml.example`, `configs/release/voicego.toml`: discovery
  order now documents optional `plugin_dir` -> per-user
  `$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/voicego/plugins`)
  -> `/usr/local/libexec/voicego` -> `/usr/libexec/voicego`, plus optional
  `[[engines.engine]].config` (`VOICEGO_PLUGIN_CONFIG` omitted when empty).
  Matches `internal/plugin/discovery.go:86-115` and ADR-0007 §2.6.
- `configs/engines/espeak-ng.toml`: found live during `-lint`: sample config
  still had `default_voice = "en"` / `default_language = "en"`, which v2.2
  `-lint` rejects against the real espeak-ng catalogue. Updated to
  `"English (America)"` / `"en-US"` and portable `voice_data_path = ""`
  (matching `configs/release/engines/espeak-ng.toml`). `-lint` then exits 0
  (only catalogue invariant WARNs from espeak-ng's own duplicate/malformed
  variant entries remain).
- `contrib/systemd/README.md` and `voicegod.service.hardened`: wording now says
  unit body is identical, only the header comment differs.
- Not edited (outside owned paths, report to orchestrator): 
  `cmd/voicego-engine-rhvoice/rhvoice.example.toml:8-9` has the same stale
  warmup wording; `docs/CONFIG.md:315` still recommends `default_voice = "en"`.

## L1.3 live daemon validation

Isolation: per-run `HOME`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`,
`XDG_RUNTIME_DIR` under `/tmp/user/1000/voicego-test/v22-live/`; ALSA capture
via a test-only `$XDG_CONFIG_HOME/alsa/asoundrc` defining
`pcm.vgo_capture { type file; slave.pcm null; file "<capture>"; format "raw"; truncate true }`.
No `/etc/asound.conf`, `~/.asoundrc`, `default` or `hw:` device was used.

### espeak-ng real engine + ALSA `alsa_real` file/null PCM

Config: `espeak-ng` eager, `validate=warn`, `espeak_ng_real` engine, plugin_dir
`/www/voicego/build/v22/plugins`, sink prewarm enabled, 22050 Hz.

- Boot: negotiation host/plugin 1.2 effective_minor=2 sdk=1.2.0; engine ready
  voices=14805; `engine warmed duration=8.6ms`; ALSA opened `vgo_capture`
  22050/1 period=220 buffer=661 no plug fallback resample=false;
  `sink prewarm complete module=alsa duration_ms=1.39` before ready.
- Prewarm/latency: exactly 1 `alsa backend opened` across all utterances.
  Five sequential short SPEAKs: first begin(701)=14.3 ms / end(702)=23.9 ms,
  then begin 1.6–2.5 ms, end 9.7–10.6 ms; ack 225 0.11–0.43 ms. Initial short
  raw SPEAK ended in 24.7 ms. All well under the 50 ms first-chunk target.
- Raw SSIP PAUSE/RESUME:
  - `PAUSE self` -> `211 OK PAUSED`; parked SPEAK -> 230/225 with no frame for
    400 ms; `RESUME self` -> `212 OK RESUMED`, then 701 BEGIN / 702 END.
  - Active pause on a 5399-char utterance: 701 BEGIN at 4.02 ms, `PAUSE self`
    produced `704 PAUSED` at 5.11 ms; after `RESUME self` received 212, 705
    RESUMED and 702 END.
- Python speechd 0.12 `SSIPClient` (`autospawn=False`, explicit
  `SPEECHD_ADDRESS`, `XDG_RUNTIME_DIR` nonexistent): init OK,
  `list_output_modules` = `('espeak-ng',)`, `pause()` + `speak()` + `resume()`
  produced begin/end and 225.
- ALSA capture: 15,634,530 bytes (354.52 s @22050), nonzero peak 26093, RMS
  2897.6, no underrun/error logs.

### F32LE vs S16LE parity (ALSA real sink, byte capture)

Two separate strict daemons (`validate=strict`, `probe` engine, 400 ms tone):

- Both captures: 21,606 bytes = 10,803 frames (8,820 signal frames + 1,983
  silence-pad frames = 3×661 buffer; last nonzero frame 8,819).
- First run differed by 1 LSB on 1,516 negative samples because the scratch
  probe's S16LE generator used `round(v*32767)` for negatives while the F32LE
  conversion uses the ADR-0007 negative scale `round(v*32768)`. After fixing
  the probe generator to the contract, both captures are byte-identical:
  SHA-256 `548dfde8d02aaaff34239bdb42108327ecb6ab078f684bcc35be4db2d822e286`.
- Real-tag unit tests also passed:
  `go test -count=1 -tags alsa_real ./plugins/output/alsa -run
  'TestRealAPIPluginPauseResumeNull|TestRealAPIPluginF32LENull|TestRealAPIPluginNullLifecycleAndDiagnostics'`
  (log: `hw_paused=true`).

### JACK / loopback limitations

- No `jackd` executable on host, so an isolated dummy JACK server could not be
  started. Live JACK paused-gate/underrun/resume/cancel was not exercised.
- `go test -count=1 -tags jack_real ./plugins/output/jack2 -run
  'TestRealAPIConfigValidationF32LE|TestRealWriterPauseResumeFakeHandle'`
  passed (fake handle: pause freezes ring/no underrun; drain/cancel clears
  paused; mono F32LE accepted, stereo/unknown rejected).
- No `snd-aloop` loopback card/module: hardware/loopback pause path and output
  amplitude measurement were not validated. ALSA software `null` and `file`
  (slave `null`) PCMs only; capture is pre-device bytes, not acoustic output.

## Gotcha found: long `XDG_RUNTIME_DIR` breaks go-plugin socket

With a test `XDG_RUNTIME_DIR` under
`/tmp/user/1000/voicego-test/v22-live/run/parity-s16/run`, the derived
go-plugin socket path reached 108 bytes and engine spawn failed with
`Unrecognized remote plugin message: Failed to read any lines from plugin's
stdout` (the plugin could not bind its UNIX socket). Re-running from a shorter
runtime path (socket path 99 bytes) worked immediately. Keep test
`XDG_RUNTIME_DIR` short (or use `build/tmp`).
