<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

# voicego

**A modern, parallel, SSIP-compatible speech server in Go.**

voicego is a text-to-speech (TTS) server that speaks the
[speech-dispatcher](https://freebsoft.org/speechd) wire protocol (SSIP).
Existing libspeechd clients — the [Orca](https://orca.gnome.org/) screen reader,
`spd-say`, your own app — keep working: point them at voicego's socket, with
behavioural divergences documented in
[`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md). Under that familiar
protocol, voicego runs each speech engine as an isolated subprocess,
synthesizes independent voices in parallel, and adds optional mutual-TLS
transport, a binary framing mode, and a direct JACK audio path.

It is built for one job done well: **be the always-on voice of an accessibility
setup** — a blind user's screen reader, a kiosk, an embedded a11y appliance —
where latency, reliability, and crash-isolation matter.

---

## Table of contents

- [What is voicego](#what-is-voicego)
- [Why voicego](#why-voicego)
- [Features](#features)
- [Architecture](#architecture)
- [Build &amp; install](#build--install)
- [Configuration](#configuration)
- [Control CLI and plugins](#control-cli-and-plugins)
- [Examples](#examples)
- [The Orca add-on (contrib/orca)](#the-orca-add-on-contriborca)
- [Writing your own engine plugin](#writing-your-own-engine-plugin)
- [Scope, non-goals and roadmap](#scope-non-goals-and-roadmap)
- [License](#license)
- [Author &amp; contact](#author--contact)

---

## What is voicego

Screen-reader users live inside their TTS server. Every key they press, every
line they cursor over, every notification — all of it flows through one daemon.
When that daemon stutters, serializes, or dies, the user is left in silence.

voicego is a from-scratch Go implementation of a speech server with three goals:

1. **Drop-in compatibility.** It implements SSIP, the protocol Orca and
   speech-dispatcher already speak. Switching is a matter of pointing the client
   at a different socket; no client code changes are needed. Behaviour that
   deliberately differs from upstream speech-dispatcher is listed in
   [`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md).
2. **True parallelism.** Modern machines have many cores. voicego dispatches
   each active `(client, engine, voice)` combination to its own worker, so
   independent utterances synthesize concurrently rather than queueing behind
   one global lock.
3. **Isolation and safety.** Each speech engine (core espeak-ng, plus optional
   classic espeak, RHVoice, piper, …) runs as its **own subprocess**,
   supervised by voicego over gRPC with
   process-group containment, sanitized environment and bounded restart/shutdown
   budgets. A crashing or hanging engine degrades to "that one engine is
   unavailable" instead of taking the whole speech server down.

The per-triple queue is bounded by `[server].queue_size` with lane aging and
preemption (ADR-0002), and one per-module Output Arbiter owns each sink handle
with per-utterance leases and device-loss recovery (ADR-0001, ADR-0006).

The result is a speech server that stays responsive under fast navigation,
survives an engine crash, and scales across cores — while existing SSIP clients
keep working.

---

## Why voicego

These are factual, mechanical differences. speech-dispatcher is a mature,
battle-tested project that voicego is wire-compatible with and learns from;
the points below describe what voicego does differently, not what SD does
wrong.

| Capability | voicego |
|---|---|
| **Parallel synthesis** | One worker per `(client, engine, voice)` triple, with five priority lanes (IMPORTANT → MESSAGE → TEXT → NOTIFICATION → PROGRESS), a hard bounded pending queue, lane aging and per-triple preemption (ADR-0002). Independent triples run concurrently. |
| **Engine crash isolation** | Engines are supervised subprocesses with process groups/`Pdeathsig`, bounded kills and a stability-window restart budget (ADR-0003). A plugin crash is contained; the supervisor restarts it with backoff and, after 5 failed attempts, enters `DEAD` quarantine and probes recovery on a bounded exponential cooldown (ADR-0014: `[engines]` `recovery_cooldown` 10s, `recovery_cooldown_max` 5m, `recovery_max_attempts` 5; `"0s"` disables recovery, `-1` unlimited) until READY or terminal `DEAD`. While DEAD, SPEAKs to that engine fail fast with the additive `503 ERR ENGINE_DEAD` (binary framing; `703 CANCELED` on text); a recoverable DEAD still counts as healthy for the systemd watchdog, and terminal all-DEAD withholds keepalive. |
| **Transports** | UNIX socket, TCP, and **mutual TLS** wrapping (TLS 1.3, UNIX or TCP) — selectable per transport. Optional systemd socket activation for the UNIX transport (ADR-0004). |
| **Wire framing** | Standard text SSIP, plus an optional **binary framing mode** auto-detected per connection (see [Features](#features)). |
| **Audio output** | Pluggable in-process sinks: `null`, native **PipeWire** (`pipewire`, dlopens `libpipewire-0.3.so.0`), `alsa`, and a direct **JACK** client with per-stream sample-rate conversion. Engine PCM may be mono S16LE or F32LE (F32LE is normalised to S16LE inside the sink adapters). Sink selection is per engine override or `[defaults].output_module`, with `"auto"` (`pipewire -> alsa -> jack2 -> null`) boot-probed and falling back on open failure. One Output Arbiter per module serialises device access, supports real pause/resume through the optional `PauseController` contract, and recovers from device loss. |
| **First-chunk latency** | Streaming PCM: the engine's first audio chunk is flushed to the sink as early as possible (design target ≤ 50 ms after request; synth-start target ≤ 30 ms p99 for short utterances), with startup sink prewarm and an E2E first-sink-write p99 test gate (≤ 5 ms steady-state host gate on the stub/null harness; no committed baseline yet). |

For clients written against the libspeechd library (Orca, `spd-say`, the Python
`speechd` module), voicego is a compatible substitute. Reply codes follow the
upstream canonical speech-dispatcher profile by default; the deprecated legacy
voicego 4xx family remains available via `[ssip] reply_code_profile =
"legacy"` for one release. A small number of deliberate behavioural
differences remain (for example, `SET OUTPUT_MODULE` rejects an unknown engine
immediately instead of failing at first synth, while
`SET OUTPUT_MODULE default` resets to the configured default engine for stock
Orca compatibility, and notifications default off).
See [`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md) and
[`docs/MIGRATION.md`](docs/MIGRATION.md) for the exact list.

---

## Features

### Parallel, priority-aware dispatch
Each `(client_id, engine, voice)` triple gets a dedicated worker goroutine with
five priority lanes: the pending set is bounded by `[server].queue_size`
(default 64, overflow is a synchronous `502 ERR QUEUE FULL` with no `225`),
selection ages a request one lane per 5 s of residence with FIFO tie-break, and
strictly higher priority classes preempt lower ones per triple (and `IMPORTANT`
can preempt the active request/device lease). `STOP` cancels only the active
request in scope; `CANCEL` cancels active plus drains queued requests (`703`
each) and retires the worker. Scope is `self`, `all`, or a numeric client UID.
See [`docs/adr/0002-bounded-priority-queue.md`](docs/adr/0002-bounded-priority-queue.md).

### Subprocess engine plugins (gRPC)
Engines are not linked into the daemon. Each is a separate executable
(`voicego-engine-<name>`) that voicego launches and talks to over gRPC via
[hashicorp/go-plugin](https://github.com/hashicorp/go-plugin). This dissolves
the classic problems of an in-process model: no symbol collisions between
engines that export the same C names (espeak vs espeak-ng), per-engine sample
rates handled cleanly, and a crash in one engine cannot corrupt the server.
Engines run with their own process group and `Pdeathsig`, a sanitized
environment (systemd activation/notify variables, `LISTEN_*`,
`VOICEGO_ENGINE_*` and host `PLUGIN_*` variables stripped; HOME/PATH/TMPDIR/
locale/XDG/audio preserved, then the plugin cookie and optional
`VOICEGO_PLUGIN_CONFIG` re-added), and go-plugin sockets under a per-daemon
0700 runtime directory with lock-scoped stale reaping. Restart backoff is
1/2/4/8/16 s (max 5 attempts) with a 60 s stability window before the budget
resets; health checks and kills are bounded. Plugins are discovered in
`plugin_dir` (optional, prepended), per-user
`$XDG_DATA_HOME/voicego/plugins` (fallback `$HOME/.local/share/voicego/plugins`),
`/usr/local/libexec/voicego`, then `/usr/libexec/voicego`; the resolved binary
and parent directory must not be group/world writable. Engine plugins are
trusted native code with no sandbox, and only explicitly enabled config
entries are spawned. Protocol MAJOR 1 / MINOR 3 is current (additive-only,
effective minor `min(host, plugin)`; MINOR 3 adds
`EngineInfo.default_punctuation` and makes capability bits normative for host
behavior), and per-engine PCM is strictly mono S16LE or F32LE. Per-engine `config` is optional, `validate = "warn"|"strict"` is
wired (eager boot failures are fatal under `strict`), and eager engines get one
discarded boot warmup synthesis. See
[`docs/adr/0003-plugin-process-lifecycle.md`](docs/adr/0003-plugin-process-lifecycle.md),
[`docs/PLUGIN_CONTRACT.md`](docs/PLUGIN_CONTRACT.md) and
[`docs/PLUGIN_DEV.md`](docs/PLUGIN_DEV.md).

### SSIP conformance and engine parameters
The daemon implements the conformance wave for stock libspeechd/Orca clients:
`SET NOTIFICATION` (default off; post-admission failures still delivered as a
safety exception), shared `self`/`all`/client-UID scope grammar, canonical
upstream reply codes by default (`[ssip] reply_code_profile = "legacy"` keeps
the historical 4xx family for one release), canonical BCP-47 language tags,
`LIST SYNTHESIS_VOICES` language/variant filters, empty SPEAK payload `227`,
`GET OUTPUT_MODULE`, and `CHAR`/`KEY`/`SOUND_ICON` message kinds. Engine
parameters `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`,
`SPELLING` and utterance kinds travel over the engine protocol since minor 2
(current contract MINOR 3; plugins at minor < 2 keep legacy behaviour with one
WARN per engine/feature). In v2.4
(contract 1.3, ADR-0014) capability bits are enforced host-side: the host
strips SSML for `supports_ssml=false`, clears spelling for
`supports_spelling=false`, drops index marks/progress, skips the `Cancel` RPC
for `supports_cancel=false`, and returns a plugin's canonical
`default_punctuation` from `GET PUNCTUATION` before an explicit `SET PUNCTUATION`;
a `SPEAK` data block with invalid UTF-8 is rejected synchronously
(`501`/`412`) with the session kept open. Behavioural
`PAUSE`/`RESUME` is implemented (ADR-0008): shared scope grammar (`self`,
`all`, numeric client UID), `211 OK PAUSED` / `212 OK RESUMED`, notification-
gated `704`/`705` events, dispatch parking/preemption, `PauseController` in the
sinks (ALSA/JACK/PipeWire), and pause clearing on `STOP`/`CANCEL`; a paused
active lease continues to hold the output module until it stops. Since v2.8.5
`BLOCK` grouping, `332` in-block gating and group-aware equal-priority
`TEXT`/`NOTIFICATION` preemption are implemented (ADR-0009 §7; the session
default priority is `MESSAGE`); remaining SSIP gaps are full `HISTORY` (only
minimal `HISTORY GET CLIENT_ID`) and strict-higher preemption parity. See
[`SSIP_VERBS.md`](SSIP_VERBS.md),
[`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md),
[`docs/ENGINE_CONTRACT.md`](docs/ENGINE_CONTRACT.md), and
[`docs/PLUGIN_CONTRACT.md`](docs/PLUGIN_CONTRACT.md).

### Pluggable audio sinks
Pick the output path per deployment; `output_module` is a loaded sink name or
`"auto"`, resolved per request as internal request pin > engine's
`[[engines.engine]].output_module` > `[defaults].output_module` (SSIP `SET
OUTPUT_MODULE` selects the **engine**, never the sink):
- **`null`** — discards audio (testing, CI, headless bring-up).
- **`pipewire`** — native in-process PipeWire `pw_stream` client (v2.3,
  `pipewire_real` build tag): stereo `f32le` default or `s16le` device stream,
  mono engine input resampled to the configured device rate, optional `target`
  node (empty follows the WirePlumber default sink), pause/diagnostics/device
  events. Compiles against PipeWire 0.3 headers and **dlopens**
  `libpipewire-0.3.so.0` at runtime, so a missing library degrades to
  `auto -> alsa` instead of preventing startup and adds no hard
  `libpipewire` `DT_NEEDED`.
- **`alsa`** — writes to the ALSA `default` device (compatibility tier);
  resamples each stream from the engine's native rate to the device rate with
  [libsamplerate](http://libsndfile.github.io/libsamplerate/) (on Debian 13,
  ALSA `default` may route through PipeWire via `pipewire-alsa`; the
  `configs/outputs/alsa-pipewire.toml` variant selects the `pipewire` PCM to
  follow the WirePlumber default sink).
- **`jack2`** — a direct [JACK](https://jackaudio.org/) client. Connects its
  output ports to the system playback ports and resamples each PCM chunk from
  the engine's native rate to JACK's rate with
  [libsamplerate](http://libsndfile.github.io/libsamplerate/) (`SRC_SINC_FASTEST`).
  This is the low-latency tier.

The packaged release config includes both `pipewire.toml` and `alsa.toml` and
sets `[defaults].output_module = "auto"`; the source-tree example starts with
`alsa`. `"auto"` uses the fixed candidate order `pipewire -> alsa -> jack2 ->
null` filtered to loaded `[[include.output]]` sinks. A boot probe (optional
`pkg/api/sink.Prober`) picks each auto source's initial sticky sink; at
request time an acquire/open failure falls back to the next candidate (not on
cancellation, `ErrSinkStuck` or `ErrFormatMismatch`), logs one WARN and counts
`voicegod_sink_fallbacks_total{from,to}`. Explicit sink names never fall back;
sticky choices persist until a SIGHUP reload re-probes loaded candidates (no
mid-utterance switch; output endpoint files remain restart-required) or
restart. See
[`docs/CONFIG.md`](docs/CONFIG.md) "Sink selection and `auto`".

Each output module has one Output Arbiter: a single device-executor goroutine
owns the sink handle, serialises cross-engine speech through per-utterance
leases (priority + aging), guarantees residual `Cancel` before the next lease
and recovers from device loss by reopening a fresh handle. JACK and PipeWire
report asynchronous device loss/sample-rate reset through the optional
`pkg/api/sink.EventSource` interface; ALSA, JACK and PipeWire expose underrun
counts via optional `Diagnostics` for metrics. See
[`docs/adr/0001-output-sink-ownership.md`](docs/adr/0001-output-sink-ownership.md)
and [`docs/adr/0006-sink-device-events.md`](docs/adr/0006-sink-device-events.md).

### Mutual TLS
The UNIX or TCP transport can be wrapped in mTLS (TLS 1.3 only,
`RequireAndVerifyClientCert`); socket activation currently supports plain UNIX
only (mTLS + activation is rejected at startup). Configured via an
`mtls_enabled = true` flag on the transport plus a process-wide `[mtls]` table:
`server_cert`, `server_key`, `ca_path` (a single client-authentication CA), an
optional `revoked_serials_path` CRL-style list with a periodic re-check, and
`auto_reload_on_change` for hot certificate rotation (SIGHUP / file-watch).
`SIGHUP` is handled even without mTLS: in v2.7 it drives the full configuration
reconcile and the mTLS reload path (server certificate/key and revoked-set
reloads are reported separately in runtime status; CA changes need a restart)
instead of terminating or ignoring the signal. Revoking a live session aborts its connection
asynchronously with no guaranteed in-band SSIP message (no raw `402` is
written). Each
client is identified by a stable `cert_id = hex(sha256(cert)[:16])`. TLS 1.3
handshakes negotiate Go's default hybrid post-quantum key exchange
(`X25519MLKEM768`; Go 1.26 also enables `SecP256r1MLKEM768` /
`SecP384r1MLKEM1024`, with the first common preference selected;
`GODEBUG=tlsmlkem=0` disables the hybrid groups). This is key exchange only —
certificate authentication remains X.509. See [`MTLS_SETUP.md`](MTLS_SETUP.md).

### Multi-client isolation
Per-client session state and connection limits are isolated — limits are keyed
by identity (the socket peer for UNIX, the peer IP for plain TCP, the
certificate id for mTLS), and each client's speech is dispatched through its
own triples. Output modules are shared through the per-module Output Arbiter
(leases, priority/aging, `IMPORTANT` preemption), not concurrent sink handles.

### systemd integration and observability
`contrib/systemd/` ships a `Type=notify` user unit with `READY=1` after all
accept loops start, health-gated `WATCHDOG=1` keepalives, `STOPPING=1` on
signal, `RuntimeDirectory`/`StateDirectory`, limits and a strict sandbox; an
optional `voicegod.socket` provides UNIX socket activation across restarts
(mTLS + activation is explicitly rejected in this release). Shutdown drains in
bounded phases within `-shutdown-grace` (default 5 s); a phase whose budget is
exhausted by an intentional stop logs a WARN and exits **0**, while a genuine
teardown error exits **1**; full zero-downtime session/engine handoff is a
non-goal (ADR-0005). See
[`contrib/systemd/README.md`](contrib/systemd/README.md) and
[`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md).

Process-local metrics are logged as periodic snapshots (`metrics_interval`)
and served by an optional dedicated Prometheus endpoint (`[server].metrics_addr`,
disabled by default; exact `/metrics` `GET`/`HEAD`, short exposition cache
`metrics_cache_ms` default 1000 ms / `0` disables it, no history or
persistence). `[server].pprof_addr` keeps `/debug/pprof/*`, `/debug/wedge` and
the deprecated `/metrics` alias sharing the same cache. Both addresses are
env-expanded, validated and loopback (`127.0.0.1`) by default (non-loopback
bindings log a WARN), bound synchronously before engine boot with the actual
address logged at INFO (`voicegod: metrics listening` / `voicegod: pprof
listening`), and a bind failure is fatal to startup; `-metrics-addr` and
`-pprof-addr` override the config. The catalog covers sessions, engine
lifecycle, queue, sink open/prewarm/underruns/device-loss/auto-fallbacks,
build info, Go runtime/RSS gauges, dispatch pause state and request latency
histograms. `[server].log_format = "text"|"json"` selects text or one JSON
object per line; logs go to stderr → journald by default, or to the optional
rotating regular file `[server].log_file` (`log_rotate_mb` default 10 MiB,
`log_rotate_keep` default 5 files, mode `0600`). Engine stderr is relayed into
the host logger with `engine=<name>` and the host `log_level`/`log_format`
controls engine verbosity via `VOICEGO_PLUGIN_LOG_LEVEL` /
`VOICEGO_PLUGIN_LOG_FORMAT`; engine logs follow the host destination and
rotate host-side. At `log_level = "debug"` command breadcrumbs are redacted
(verb/line length and known `SET` setting only — never speech text or client
names) with repeated noisy debug lines rate-limited. Startup sink prewarm (`[server].sink_prewarm`,
default `true`) moves the cold device open off the first SPEAK path over the
default engine's resolved sink route. Benchmark baselines and regression gates
(`make bench`, `make bench-gate`) live under
[`docs/reports/bench-baselines/`](docs/reports/bench-baselines/README.md); full
metric and logging details are in
[`DESIGN_OBSERVABILITY.md`](DESIGN_OBSERVABILITY.md).

### Text **and** binary SSIP framing
By default voicego speaks ordinary line-based SSIP. A connection may instead opt
into a length-prefixed **binary framing** mode, detected automatically at
connection start with **zero ambiguity**: the server peeks (without consuming)
the first bytes and looks for the 3-byte magic **`0xAA 'V' 'G'`** (`0xAA 0x56
0x47`) followed by a version byte. The `0xAA` lead byte has its high bit set, so
it can never collide with the first character of a text SSIP command line — a
text client's stream is left untouched and handled as text. If the magic
matches and the version is supported, the connection is binary for its lifetime
(big-endian `uint32` length + payload frames, bounded by `max_frame_size`,
default 1 MiB). The mode is decided once and never re-sniffed. See
[`BINARY_SSIP.md`](BINARY_SSIP.md).

### Streaming, cancel-aware synthesis
PCM streams chunk-by-chunk from engine to sink; the first chunk flushes as early
as possible (the SDK chunker emits the first PCM chunk immediately; leading
index marks do not delay it). Engine PCM must be mono S16LE or F32LE with a
positive rate and constant format per utterance; sinks accept both (F32LE is
normalised to S16LE internally). Cancellation propagates from the client
through the dispatcher to the engine's in-flight synthesis and the sink's
residual buffer, so an interrupted utterance stops promptly and cleanly; the
host sends engine `Cancel` best-effort and always cancels the stream context.

---

## Architecture

```
  SSIP client (Orca / spd-say / your app)
        │  SSIP  (UNIX | TCP | mTLS; text or binary framing)
        ▼
  ┌──────────────────────────────────────────────┐
  │  voicegod  (the daemon)                        │
  │   • SSIP server + transports                   │
  │   • dispatcher: per-(client,engine,voice)      │
  │     triple workers, priority queues            │
  │   • engine supervisor (go-plugin / gRPC)       │
  │   • audio sink (null | pipewire | alsa | jack2)│
  └───────┬───────────────────────┬────────────────┘
          │ gRPC                   │ gRPC
          ▼                        ▼
  voicego-engine-espeak-ng              voicego-engine-espeak (optional)
   (libespeak-ng)                        (static libespeak_tts.a)

  optional per-user plugins: rhvoice (static libRHVoice_tts.a), piper
  (static libpiper_tts.a), piper-streaming, newfon, granit, lumen, vesper,
  zarya, kadet, largo, tremola (separate subprocesses)
```

- **`voicegod`** is the daemon. It terminates SSIP, routes requests, supervises
  engine plugins, and owns the audio sink. It links **no TTS library itself** —
  all synthesis happens in the plugin subprocesses.
- **Engine plugins** are separate executables, one per engine, each linking only
  its own synthesis library. They speak the gRPC `EngineService` contract
  ([`pkg/api/engine/v1/engine.proto`](pkg/api/engine/v1/engine.proto)).
- **Sinks** are in-process (RT-sensitive), selected by config.

Deep dives: [`docs/ARCHITECTURE_V2.md`](docs/ARCHITECTURE_V2.md),
[`docs/IPC_PROTOCOL.md`](docs/IPC_PROTOCOL.md),
[`docs/ENGINE_CONTRACT.md`](docs/ENGINE_CONTRACT.md), [`SPEC.md`](SPEC.md),
[`docs/SPEC_V2.md`](docs/SPEC_V2.md),
architecture decisions in [`docs/adr/`](docs/adr/) (index in
[`docs/decisions.md`](docs/decisions.md)), and the improvement plan in
[`docs/reports/2026-12-19-master-anamnesis-and-plan.md`](docs/reports/2026-12-19-master-anamnesis-and-plan.md).

---

## Build &amp; install

### Install from a release (prebuilt)

Prebuilt Linux release artifacts are attached to each
[GitHub Release](https://github.com/Ravino/voicego/releases). Releases cover
`amd64` (`x86_64`) and `arm64` (`aarch64`) — tarballs, `.deb` and `.rpm`
packages for both (the Arch Linux package is `x86_64` only; arm64 users use
the arm64 `.deb`, `.rpm` or tarball). Every release ships two variants of the
same core binaries:

- **Default (recommended):** binaries are **not** UPX-packed, so `voicego`
  CLI invocations and daemon/engine starts are fast — the right choice for
  desktop/accessibility installs where latency matters.
- **UPX (`-upx` / `voicego-upx`):** the same binaries packed with
  `upx --best --lzma` (~29% of their size) for disk- or bandwidth-constrained
  installs. Each spawn pays UPX decompression cost (~0.57 s CPU for the
  `voicego` CLI versus ~0.013 s unpacked).

Default artifact names are unchanged; the UPX variant puts `-upx` after the
architecture in tarball names and uses the `voicego-upx` package name:

- `voicego_<version>_<arch>.deb` (default) or
  `voicego-upx_<version>_<arch>.deb` (UPX), `<arch>` = `amd64` or `arm64` —
  Debian/Ubuntu package with
  `voicegod`, `voicego` (control/plugin CLI), `voicego-plugin` and the core
  engine plugin (`espeak-ng`) under `/usr/libexec/voicego` with metadata in
  `/usr/share/voicego/engines/espeak-ng/plugin.json`, configs in
  `/etc/voicego` (dpkg conffiles), systemd **user** units in
  `/usr/lib/systemd/user/voicegod.{service,socket}`, docs, plugin contract
  docs/examples (including `examples/engines.d/`) and the Orca add-on. The
  package does not start or enable the service.
- `voicego-<version>-1.<rpmarch>.rpm` (default) or
  `voicego-upx-<version>-1.<rpmarch>.rpm` (UPX) — Fedora/RHEL-family RPM
  package with the same payload as the `.deb` (automatic soname runtime
  dependencies plus `glibc >= 2.34`, `%config(noreplace)` for `/etc/voicego`,
  mutual `Conflicts`/`Provides`/`Obsoletes` between variants, plus `.sha256`
  sidecar). Version hyphens are normalized to dots and `rpmarch` is `x86_64`
  on amd64 or `aarch64` on arm64.
- `voicego-<version>-linux-<arch>.tar.gz` (default) or
  `voicego-<version>-linux-<arch>-upx.tar.gz` (UPX), `<arch>` = `amd64` or
  `arm64` — relocatable tarball with `install.sh` (per-user into `~/.local` by
  default, `--system` for the `/usr` + `/etc/voicego` layout; supports
  `--uninstall`/`--purge-config`). Installed paths are identical in both
  variants.
- `voicego-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` (default) or
  `voicego-upx-<pkgver>-<pkgrel>-x86_64.pkg.tar.zst` (UPX) — Arch Linux binary
  package (x86_64 only) built and smoke-tested from the same release stage in
  a pinned `archlinux:base-devel` container (plus `.sha256` sidecar). The AUR
  `voicego-bin` package tracks the default (unpacked) variant.
- `voicego-<artifact_version>-src.tar.gz` — shared deterministic tracked
  source snapshot (one copy per release) for building external engine plugins
  offline. The snapshot vendors no Go modules, so `GOPROXY=off` builds still
  need a warm Go module cache (`go mod download` while online) for the
  plugin's pinned third-party dependencies.
- `SHA256SUMS` (one combined file covering both variants, plus per-asset
  `.sha256` sidecars) and a shared CycloneDX SBOM.

The two package variants declare mutual `Conflicts`/`Provides`, so only one
can be installed at a time; switching requires removing the other variant
first (see [`docs/INSTALL.md`](docs/INSTALL.md) §9). `build-info.txt` records
`variant=default` or `variant=upx`.

Quick install of the latest default (non-UPX) release tarball (x86_64/amd64
and aarch64/arm64 Linux; downloads and verifies `SHA256SUMS`, then runs the
matching tarball installer; `--version VER`, `--system` and other `install.sh`
flags are forwarded):

```sh
curl -fsSL https://github.com/Ravino/voicego/releases/latest/download/install.sh | sh
```

Step-by-step install, first-run verification, engine and audio setup and
troubleshooting are in [`docs/INSTALL.md`](docs/INSTALL.md). For the `.deb`:

```sh
sudo apt install ./voicego_<version>_<arch>.deb
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

For the RPM (Fedora/RHEL-family):

```sh
sudo dnf install ./voicego_<version>-1.x86_64.rpm   # aarch64 on arm64
```

For the tarball, extract it and run `./install.sh` as your user (then enable
`voicegod.service` as above); `sudo ./install.sh --system` (or
`--system --uninstall`) is supported too.

**Engines.** Core release artifacts ship and enable only `espeak-ng` in
`configs/release/voicego.toml`; classic espeak, espeak-ng (catalog plugin),
RHVoice, piper, piper-streaming, newfon, granit, lumen, vesper, zarya, kadet,
largo and tremola are **optional out-of-core plugins** installed per user (no root)
from native plugin bundles, and their binaries, configs and libraries are not
in release packages. In 2.8 native bundles carry private libraries under `$ORIGIN/lib`
(so no system TTS library is needed), and catalog voice/data assets are
installed alongside the engine. Classic espeak 1.1.0, RHVoice 1.1.0, piper 1.2.0 and piper-streaming 1.1.0
ship as signed schema-2 plugin bundles (`<engine>-<version>-linux-<arch>.tar.gz`)
linked against pinned external static C ABI wrappers (`libespeak_tts.a`,
`libRHVoice_tts.a`, `libpiper_tts.a`, `libpiper_streaming_tts.a`; no bundled
`libespeak.so.1`/`libRHVoice.so.5` for espeak/RHVoice, piper stages its five
declared sherpa-onnx/ONNX Runtime runtime libraries under `lib/`, and
piper-streaming stages `libonnxruntime.so`, `libespeak-ng.so.1`,
`libstdc++.so.6` and `libgcc_s.so.1`) and installed
with `voicego plugin install`, which writes a managed user drop-in under
`$XDG_CONFIG_HOME/voicego/engines.d/` and seeds its config; the
pre-1.1.0/pre-1.2.0 bundled-library helpers remain frozen for older versions. An enabled engine whose binary, data asset or
model directory is missing is excluded with a warning at startup and the
daemon keeps serving the rest (boot fails only with zero available engines; if
the configured default engine is excluded, voicego falls back to the first
available enabled engine). See [`docs/INSTALL.md`](docs/INSTALL.md) §5 for
prerequisites and voice/model setup, and
[`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md#0-using-the-published-plugin-catalog)
for installing classic espeak, espeak-ng, RHVoice, piper, piper-streaming,
Newfon, Granit, Lumen, Vesper, Zarya, Kadet, Largo and Tremola from the
default signed plugin catalog (`voicego plugin search`/`info`/`install`; the
schema-2 catalog requires voicego 2.8+; the published catalog includes Linux
`amd64` and `arm64` artifacts, external `newfon` 0.6.0, `kadet` 1.0.0
(with `kadet-voice-egor` 1.0.0), `tremola` 1.0.1 (with `tremola-voice-full`
1.0.1), external `piper` 1.2.0 and `piper-streaming` 1.1.0 (streaming voice
packs hosted on the engine `voicepacks-v1` release), and `espeak-ng` 1.0.2
gated on `min_voicego: 2.8.1`) or
from local bundles; the
catalog and bundle build/sign/publish runbook is in
[`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md) §8.
`voicego plugin install espeak-ng` installs a self-contained per-user eSpeak NG
bundle with the recommended `espeak-ng-data` asset instead of relying on system
`libespeak-ng1`/`espeak-ng-data`. Newfon
(`voicego-engine-newfon` under
[`cmd/voicego-engine-newfon/`](cmd/voicego-engine-newfon/README.md)) is now an
external engine linking the pinned `Ravino/voicego-engine-newfon` v0.1.0
staticlib `libnewfon_tts.a` (plugin version 0.6.0); the catalog bundle keeps
the optional `newfon-rulex-data` asset installed at `rulex`, speech works
without it, and the template defaults `use_rulex = false` and omits
`data_path` so the asset binding can seed it when selected. Newfon's core is
fixed at 10 kHz; `sample_rate` selects the emitted rate from 8000 to 96000 Hz
(default 10000), and the default build is a synthetic stub ("not for
production speech"). Kadet (`voicego-engine-kadet`, plugin version 1.0.0) is
an external engine linking `Ravino/voicego-engine-kadet` v0.1.0
`libkadet_tts.a`, exposes Russian/Ukrainian with `egor`, enables early
streaming by default, and installs the recommended `kadet-voice-egor` catalog
asset under `data_path`. Tremola (`voicego-engine-tremola`, plugin version
1.0.1) links `Ravino/voicego-engine-tremola` v0.1.1 `libtremola_tts.a` (C ABI
v1, no host TTS library), exposes ten Russian character voices (`diktor`
default plus `petrovich`, `faraon`, `gremlin`, `kingkong`, `mysh`, `elfy`,
`titan`, `pyero`, `kapitan`) with full rate/pitch/volume/timbre/rate-factor
controls, enables early streaming by default, and installs the recommended
`tremola-voice-full` catalog asset under `data_path/full/`.
`voicego plugin install piper` provisions curated VITS models as schema-2
assets from the signed catalog
(`ru_RU-irina-medium` recommended; `en_US-amy-low`, plus the 2.8-line additions
`en_US-lessac-medium`, `ru_RU-dmitri-medium` and `de_DE-thorsten-medium`, not
recommended so defaults stay unchanged; asset version 1.1.0; see
[`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md)
§0.2) into `models_path`. The model archives stay hosted on the
`Ravino/voicego-engine-piper` `voicepacks-v1` release (Option B: catalog URLs
point directly at the engine release); the three added models are arch-neutral
(`universal` variant). `voicego plugin asset` manages them afterwards, and
user-supplied models still work. `install` installs recommended compatible
assets by default: interactive terminals show a preview and `[Y/n]` prompt
(default Yes; declining prints the follow-up command), non-interactive runs
auto-install them, JSON output never prompts, and explicit selections replace
the recommended set. Use `--no-assets` for the engine only,
`--language`/`--voice`/`--recommended` or `--asset`/`--all-assets`/
`--asset-kind` for explicit choices; `plugin list`/`search`/`info` and
`plugin asset list` show host compatibility, sizes, licenses/provenance and
apt-style asset detail. The per-engine `build_bundle.py` builders and legacy
`install-linux.sh` scripts use schema-2 `plugin.json` bundles for espeak-ng;
classic espeak 1.1.0, RHVoice 1.1.0 and piper 1.2.0 are built from normalized
external engine inputs, and their pre-1.1.0/pre-1.2.0 bundled-library helpers
remain frozen for older versions. Each installer stages the engine under its
own private `plugins/<engine>/` directory with a private `lib/` and a flat
activation symlink, so the engines coexist without overwriting a shared
`plugins/lib/`. Classic espeak 1.1.0 and RHVoice 1.1.0 need no bundled shared
library (static wrappers), piper 1.2.0 stages its five declared runtime
libraries, and voice/model data is still required. Newfon no longer has a local
source installer: it is built via `build_native.sh`/`build_bundle.py` like the
other external engines. The catalog assembles schema-2 bundles for piper,
RHVoice, classic espeak, `espeak-ng`, `newfon` 0.6.0, `granit`, `lumen`,
`vesper`, `zarya`, `kadet` 1.0.0, `largo` and `tremola` 1.0.1; piper model
assets 1.1.0 stay hosted on the engine repository `voicepacks-v1` release. `make
plugin-coexistence-test` checks side-by-side installation of the schema-2
legacy bundles, and `make espeak-install-test`, `rhvoice-install-test` and
`piper-install-test` run each installer contract test in scratch trees. The distributed piper template leaves `default_voice`
and `default_language` commented out so catalog asset installs can seed them
once for the installed model. See [`docs/INSTALL.md`](docs/INSTALL.md) §5 and
[`docs/ENGINES.md`](docs/ENGINES.md) for piper details.

**UPX note.** Default release executables (`voicegod`, `voicego`,
`voicego-plugin` and the core engine plugins) are **not** UPX-packed; shared
libraries are never packed. The optional `-upx` / `voicego-upx` artifacts pack
those executables with `upx --best --lzma` to roughly 29% of their size. They
decompress at each spawn, trading ~0.57 s CPU per `voicego` CLI call (~0.013 s
unpacked) and extra exec-time RAM for a smaller download. Verify a UPX
artifact with `upx -t <binary>` (all executables pass); on the default variant
`upx -t` must report the binary is not packed. `ldd`/`go version -m` do not
work on packed binaries, while `voicegod -version` reads the embedded build
info. Local builds default to `UPX=0`; set `UPX=1`/`VARIANT=upx` for the UPX
variant, or unpack a packed binary with `upx -d`.

### Build from source

> [!IMPORTANT]
> **Build the real audio backends.** voicego's audio sinks are CGO-linked and
> gated behind build tags. A plain `go build ./cmd/voicegod` compiles a **stub**
> sink that silently discards all PCM — the daemon runs and accepts speech but
> you hear nothing. Always build via the `make` real targets (or pass the
> `*_real` tags yourself). `make verify-ldd` asserts that the binaries link
> the real library sets correctly and fails on any violation.

### Requirements (Debian 13 / Ubuntu)

- Go 1.26+ (the module pins `toolchain go1.26.12`; CI uses Go 1.26.12)
- Daemon (audio): `pkg-config`, `libasound2-dev`, `libjack-jackd2-dev`, `libsamplerate0-dev`; `libpipewire-0.3-dev` headers for the native `pipewire` sink (`pipewire_real` tag; the runtime library `libpipewire-0.3.so.0` is dlopened, not linked)
- Core engine (built by `make install`):
  - espeak-ng: `libespeak-ng-dev`
- Optional out-of-core plugins (installed separately, not by `make install`):
  - classic espeak: catalog install brings the recommended `espeak-data`
    asset and a static-linked plugin (no bundled shared library); local source
    builds need a normalized external engine release input
    (`include/espeak_tts.h` + `libespeak_tts.a`, resolved by
    `scripts/resolve_plugin_inputs.py engine`) plus Go, a C/C++ compiler and
    `readelf`
  - espeak-ng catalog plugin: catalog install brings the bundled
    `libespeak-ng.so.1` and recommended `espeak-ng-data` asset; local source
    builds need `libespeak-ng-dev` (headers/libs) plus Go, a C compiler and
    `readelf`
  - RHVoice: catalog install brings the static-wrapper plugin (no bundled
    shared library) and the recommended Russian language + Irina voice assets;
    local source builds need a normalized external engine release input
    (`include/rhvoice_tts.h` + `libRHVoice_tts.a`, resolved by
    `scripts/resolve_plugin_inputs.py engine`) plus Go, a C/C++ compiler and
    `readelf`
  - piper: catalog install brings the static-wrapper plugin (pinned
    `libpiper_tts.a` from `Ravino/voicego-engine-piper` v0.1.0 plus its five
    declared sherpa-onnx/ONNX Runtime runtime libraries under `lib/`) and
    provisions the recommended VITS model 1.1.0 from the signed catalog (five
    curated models hosted on the engine repository `voicepacks-v1` release);
    you can also supply models under `models_path`. Local source builds need
    a normalized external engine release input (`include/piper_tts.h`,
    `libpiper_tts.a`, `lib/` runtime libraries, resolved by
    `scripts/resolve_plugin_inputs.py engine --engine piper`) plus Go, a
    C/C++ compiler, `readelf`, `ldd` and `patchelf`; release bundles build
    with `make piper-bundle` in the digest-pinned Debian 11 container
  - newfon: external `Ravino/voicego-engine-newfon` v0.1.0 staticlib linked
    into the plugin (C ABI v1); optional `newfon-rulex-data` asset for Rulex;
    built with `make newfon-bundle` (or `make newfon-bundle-arm64`) from the
    pinned release input
  - kadet: external `Ravino/voicego-engine-kadet` v0.1.0 staticlib linked into
    the plugin (C ABI v1); the recommended `kadet-voice-egor` voice pack is a
    catalog asset; built with `make kadet-bundle` (or `make kadet-bundle-arm64`)
  - tremola: external `Ravino/voicego-engine-tremola` v0.1.1 staticlib linked
    into the plugin (C ABI v1); the recommended `tremola-voice-full` ten-voice
    pack is a catalog asset; built with `make tremola-bundle` (or
    `make tremola-bundle-arm64`)

### One-shot real build + install (recommended)

```sh
# builds voicegod + the voicego control CLI + the core engine plugin
# (espeak-ng) with the real backends, installs them under $PREFIX, and
# guarantees no stubs
make install PREFIX=$HOME/.local

# verify voicegod, the pure-Go CLI and the core plugin link correctly
make verify-ldd
```

This installs:

- `voicegod` and `voicego` (control/plugin CLI) → `$PREFIX/bin/`
- `voicego-engine-espeak-ng` → `$PREFIX/libexec/voicego/`
- core engine metadata → `$PREFIX/share/voicego/engines/espeak-ng/plugin.json`
- example engine configs alongside the plugins

Optional classic espeak, espeak-ng, RHVoice, piper, newfon, granit, lumen,
vesper, zarya, kadet, largo and tremola plugins are not installed by `make
install`. Install them per user from the default
catalog with `voicego plugin install <name>` (for example `espeak`,
`espeak-ng`, `rhvoice`, `piper`, `newfon`, `kadet`, `tremola`; recommended compatible
assets are installed by default; see the install flow above), or from local
bundles with `voicego plugin install --file ... --trust-key ...`. Classic
espeak can also be built into a signed bundle with `make espeak-plugin-bundle`;
RHVoice, piper, newfon, kadet and tremola have `make rhvoice-bundle`,
`make piper-bundle`, `make newfon-bundle`, `make kadet-bundle` and
`make tremola-bundle` (external
engines use `make <name>-engine-input` plus `make <name>-bundle` or
`<name>-bundle-arm64`; `NATIVE_BUNDLE_ARCH` selects `amd64` or `arm64`;
`NATIVE_BUNDLE_MODE=local` keeps host builds for development). The catalog
workflow builds the `espeak-ng` bundle through
`scripts/build_native_bundles_container.sh` directly (there is no
`espeak-ng-bundle` Makefile target).
Legacy `cmd/voicego-engine-*/install-linux.sh` scripts remain frozen for older
bundles: schema-2 installers for espeak-ng and the pre-1.1.0/pre-1.2.0 classic
espeak, RHVoice and piper bundles (private per-engine layout, activated by a
flat symlink); espeak 1.1.0+, RHVoice 1.1.0+, piper 1.2.0+, Newfon and the
other external engines build from normalized engine inputs and have no new
local source installer (see [`docs/INSTALL.md`](docs/INSTALL.md) §5).

### Building pieces individually

```sh
make voicegod-real            # the daemon (alsa_real,jack_real,pipewire_real tags)
make voicego-cli              # the pure-Go control/plugin CLI (CGO_ENABLED=0)
make engine-espeak-ng-real    # core espeak-ng plugin (espeak_ng_real tag)
make espeak-bundle            # optional out-of-core classic espeak bundle (normalized input)
make espeak-plugin-bundle     # frozen pre-1.1.0 legacy bundle + sign/catalog
make rhvoice-bundle           # optional out-of-core RHVoice bundle (normalized input)
make piper-bundle             # optional out-of-core piper bundle (normalized input)
make newfon-engine-input      # pin/resolve external Newfon release input
make newfon-bundle            # optional out-of-core Newfon bundle
make kadet-engine-input       # pin/resolve external Kadet release input
make kadet-bundle             # optional out-of-core Kadet bundle
make tremola-engine-input     # pin/resolve external Tremola release input
make tremola-bundle           # optional out-of-core Tremola bundle
```

Optional bundle targets are outside `make gate`; they build in the
digest-pinned Debian 11 container by default from staged `RHVOICE_INPUTS`,
`ESPEAK_INPUTS`, `PIPER_INPUTS` and normalized external-engine inputs, and emit bundles with
`*.host-requirements.json` sidecars and ELF audit reports. Install the
resulting bundles per user as described in
[`docs/INSTALL.md`](docs/INSTALL.md) §5. Each
`*-real` target sets the correct CGO build tags. The equivalent manual command
for the daemon is:

```sh
go build -tags alsa_real,jack_real,pipewire_real -o voicegod ./cmd/voicegod
```

(Note: the daemon links the audio libraries only — never a TTS library; engines
are subprocesses, each with its own tag.)

### Run

```sh
# validate config and engine catalogs before starting
voicegod -lint -config ~/.config/voicego/voicego.toml

# user systemd service (see contrib/systemd/voicegod.service)
systemctl --user enable --now voicegod.service

# or directly
voicegod -config /etc/voicego/voicego.toml
```

CLI flags are `-config <path>`, `-shutdown-grace <duration>` (default 5 s; a
non-positive value forces immediate cancellation/process-group kills on normal
shutdown, while startup-error cleanup after supervisor boot falls back to a
fresh bounded context with the 5 s default — see
[`docs/CONFIG.md`](docs/CONFIG.md) "Shutdown grace and phases"),
`-metrics-addr <addr>` and `-pprof-addr <addr>` (non-empty override
`[server].metrics_addr` / `[server].pprof_addr`; the empty default keeps the
config value), `-lint` (validate config and engine catalogs, then exit without
binding transports; endpoint address syntax is checked but not bound) and
`-version`. The service runs `voicegod -config ...`. Configuration and plugin
management use the separate `voicego` CLI (see below).

The sample config sets the socket to `$XDG_RUNTIME_DIR/voicego/voicego.sock`
(`[transports.unix].path`; there is no built-in default). Point any SSIP client
at it via `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`.
Only one `voicegod` instance can hold a given socket (`<socket>.lock` flock).
The unit uses `Type=notify` and optional `voicegod.socket` activation; see
[`contrib/systemd/README.md`](contrib/systemd/README.md) for install, watchdog,
socket-activation and limits details.

Deployment details: [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md). For
development, `make gate` runs build, tests, vet, fmt-check, C callback tests,
real-tag headless sink tests, clean-tmp regression, systemd-unit static checks,
the offline third-party plugin contract check (`make plugin-contract`; needs a
warm Go module cache for the external example's pinned dependencies) and
real-backend builds/linkage verification (`make verify-ldd`).

Supply-chain and CI tooling: `make sbom` writes a deterministic CycloneDX 1.5
SBOM to `build/sbom/voicego.cdx.json`; `make vuln` runs pinned govulncheck
(`golang.org/x/vuln` v1.11.0) into `build/tools/`; `make pgo` prints the manual
Profile-Guided Optimization workflow (no `default.pgo` is committed). GitHub
Actions CI in [`.github/workflows/ci.yml`](.github/workflows/ci.yml) (pinned to
Go 1.26.12; authored and validated as YAML locally, not yet executed on hosted
runners) starts with an always-run change planner that gates the core suite
(build/vet/fmt-check, tests + race, native `ctest` + `make verify-ldd`,
real-headless sink tests, security SBOM + `make vuln`) and emits a targeted
per-engine CI matrix through the reusable `engine-build.yml`; a stable
`ci-summary` job is the required check. The plan-driven plugin catalog publish
and watch/auto-bump automation are described in
[`docs/PLUGIN_CATALOG_AUTOMATION.md`](docs/PLUGIN_CATALOG_AUTOMATION.md).

---

## Configuration

voicego reads a root TOML (`/etc/voicego/voicego.toml`, or
`$XDG_CONFIG_HOME/voicego/voicego.toml` when present) that selects transports,
the default sink and engine, and lists the engine plugins. Unknown root keys
are rejected; `voicegod -lint -config <path>` validates the config (and engine
catalogs) before starting, including lazy engines, and reports diagnostics per
policy. `[engines].plugin_dir` and each engine `config` are optional; when
`config` is unset the host omits `VOICEGO_PLUGIN_CONFIG`.

v2.7 adds an `engines.d/*.toml` drop-in layer for engine stanzas (system
drop-ins, then user drop-ins, with root `[[engines.engine]]` entries always
winning; shadowing is reported as a warning). Engine config files remain owned
by the plugin: the daemon hands an engine its config path via
`VOICEGO_PLUGIN_CONFIG` and does not interpret engine-specific keys itself.
For validation, schema metadata, and the effective config digest, the CLI and
daemon read the root, every parsed drop-in, output endpoint files, and
configured engine config files. Per-engine `validate` is `"warn"` (default:
exclude a failing engine) or `"strict"` (fatal boot on eager failures). Example
configs ship next to each plugin (`*.example.toml`) and under `configs/`.

A running daemon reconciles configuration on `SIGHUP` (or verified
`voicego ctl reload`): `[engines]` and `[defaults]` changes apply live, while
`[server]`, transports, SSIP limits, mTLS structure, and output endpoint sets
require a restart. There is no filesystem watcher; re-read
[`docs/CONFIG.md`](docs/CONFIG.md) and [`docs/CLI.md`](docs/CLI.md) for reload
classes and runtime state.

Full reference: [`docs/CONFIG.md`](docs/CONFIG.md).

---

## Control CLI and plugins

The pure-Go (CGO-disabled, no TTS linkage) `voicego` CLI manages configuration
and engine plugins, and speaks text through the running daemon:

```sh
# Speak text through the running daemon (no spd-say needed)
voicego say "hello voicego"
echo "текст" | voicego say --language ru

# Read-only inspection and live status
voicego ctl status --json
voicego ctl show all
voicego ctl voices --json

# Edit config files transactionally and reload a verified daemon
voicego ctl set defaults.engine espeak-ng --deep --reload
voicego ctl validate --deep
voicego ctl reload --wait 10s

# Plugin catalog and signed bundle installation
voicego plugin search rhvoice
voicego plugin info piper
voicego plugin install rhvoice
voicego plugin list --installed
voicego plugin install piper --language ru-RU --voice ru_RU-irina-medium
voicego plugin asset list rhvoice --kind voice --recommended --compatible
voicego plugin install --file ./espeak-<version>-linux-amd64.tar.gz --trust-key keys.json
```

`voicego plugin` installs signed bundles (schema 1 or 2) from the schema-2
plugin catalog at the fixed `plugin-catalog` GitHub release tag (or a local
`--file`), verifies ed25519 signatures and SHA-256 digests, seeds the engine
config without overwriting existing genuine values (absent keys are
seedable; blank/placeholder binding-root replacement applies to data and
voice-data requirement keys, while a present model path such as `models_path`
keeps its template value, and unresolved `~` binding roots are skipped), writes a managed
`engines.d/<engine>.toml` drop-in, records a ledger/journal for
asset/update/rollback/remove, and notifies a matching running daemon unless
`--no-reload`. A plugin plus recommended assets commits in one journaled
transaction with a single deferred reload; seeds skipped because the key
already holds a genuine value are reported. The schema-2 `plugin-index-v2.json`
(voicego 2.8+) lists `espeak` (classic), `espeak-ng`, `rhvoice`, `piper`,
`piper-streaming`, `newfon`, `granit`, `lumen`, `vesper`, `zarya`, `kadet`,
`largo` and `tremola`; the published catalog includes Linux `amd64`/`arm64` artifacts,
external `newfon` 0.6.0, external `kadet` 1.0.0 with `kadet-voice-egor` 1.0.0,
external `tremola` 1.0.1 with `tremola-voice-full` 1.0.1, external `piper`
1.2.0 and `piper-streaming` 1.1.0 (with five streaming voice-pack assets
hosted on the engine `voicepacks-v1` release), and `min_voicego: 2.8.1` gating
on `espeak-ng` 1.0.2, `newfon` 0.6.0, `kadet` 1.0.0 and `tremola` 1.0.1
(2.8.0 hosts must upgrade core before installing or updating them). The signed
catalog is published on the `plugin-catalog` release (2027-01-01, publish run
53135328684; `plugin-index-v2.json` SHA-256
`bf37605f26e8629b4531947dafbdfa469c4eaa04f582f2a965ed224bb8d1ad40`)
alongside the frozen schema-1 `plugin-index.json` and its legacy schema-1
bundle assets, which remain published for 2.7.x clients and are never read by
the current CLI.
Release builds embed the project Ed25519 public key (key id
`voicego-catalog-2026`), so the catalog commands need no `--trust-key`. Builds
without an embedded project key fail on the default catalog with exit 2; pass
`--trust-key FILE` (a JSON public-key file),
set a trust-key environment variable, use a custom `--index` with explicit
trust, or opt in to `--allow-unsigned` for local tests only. Local/offline
bundles can be signed with `scripts/plugin_bundle_sign.py` (Ed25519 private key
`~/.config/voicego/trust/local-signing.key`, mode 0600, and JSON trust file
`local-trust.pub`); install them with `voicego plugin install --file
<bundle.tar.gz> --trust-key ~/.config/voicego/trust/local-trust.pub`. The
conformance probe selects a Cyrillic phrase automatically for `ru*` catalogs,
so Russian-only native plugins need neither `--no-check` nor `--allow-unsigned`
when signed. The Granit, Lumen, Vesper, Zarya, Kadet, Largo and Tremola external-engine bundles
(`make granit-bundle`, `make lumen-bundle`, `make vesper-bundle`,
`make zarya-bundle`, `make kadet-bundle`, `make largo-bundle`, `make tremola-bundle`) and the
rewritten external Newfon bundle (`make newfon-bundle`) build for `amd64` and
`arm64` (`*-bundle-arm64`) and sign every bundle with the local key flow.

`plugin install ENGINE` installs the host-compatible bundle plus its
recommended compatible assets: an interactive terminal previews the asset plan
and asks `Install recommended assets? [Y/n]` (Enter accepts; declining installs
the engine only and prints `voicego plugin asset install ENGINE --recommended`);
non-interactive stdin auto-installs recommended assets; `--json` never prompts;
`--yes`/`--force` suppress the prompt. `--no-assets` installs only the engine.
Explicit selection (`--asset`, `--all-assets`, `--asset-kind`, `--language`,
`--voice`, `--recommended`, `--install-option`) replaces the recommended set,
and conflicting selectors exit 2. Incompatible requested assets fail before
download with the unmet reason. `plugin list` filters by `--installed`,
`--available`, `--offline`, `--query`, `--kind`, `--language`, `--voice`,
`--compatible` and `--assets`; `plugin search` filters by `--kind`,
`--language`, `--voice`, `--compatible`, `--assets`, `--query` and `--offline`.
All three views show descriptions, versions, sizes, licenses/provenance, host
requirements and compatible/unmet/rejected variants.

Schema-2 plugins declare **assets** (downloadable data such as piper VITS
models, Russian language/voices and espeak-data) separately from runtime
config. `voicego plugin asset list [engine]` shows apt-style rows and supports
`--kind`, `--language`, `--voice`, `--installed`, `--compatible`,
`--recommended`, `--query`, `--offline` and `--json`.
`voicego plugin asset list|install|update|remove|verify [engine]` manages them
(`asset install` adds `--language`/`--voice` selectors). At plugin level
`plugin install`/`update`/`remove` accept `--asset`, `--all-assets`,
`--no-assets` and `--asset-kind`; `plugin install` also takes
`--install-option`, `plugin update` adds `--refresh-assets`/`--install-option`
and `plugin remove` requires `--purge` for asset selection and rejects
`--install-option`. Promptless `plugin asset install` with a selector needs
explicit ids or `--yes`; interactive selection asks `[y/N]` (default No) and
declining aborts with exit 1. Asset selections and install options apply only
at install/asset time; runtime parameters stay in the engine TOML,
`voicego ctl` and SSIP, and config seeds apply once without overwriting user
values (asset updates never reseed). The old `plugin model` commands and
`--model`/`--all-models`/`--no-models` flags are removed with no
backward-compatibility shim; piper models are assets. Asset state lives in
`$XDG_STATE_HOME/voicego/assets/<engine>.json`; local piper model trees from
2.7.x are reported `unmanaged` and left alone. `voicego plugin ext` is reserved
and not implemented.

Runtime prerequisites in 2.8 are mostly handled by the bundles and catalog
assets: espeak-ng bundles carry their own libraries, classic espeak 1.1.0 and
RHVoice 1.1.0 link static wrappers with no bundled shared library, and the
recommended data/voice assets are installed separately; Piper downloads the recommended catalog
VITS model (or you can supply your own under `models_path`, default
`~/.local/share/voicego/models`); Newfon 0.6.0 links the pinned external
`libnewfon_tts.a` staticlib and keeps the optional `newfon-rulex-data` asset
(`data_path` seed, default `use_rulex = false`); Kadet 1.0.0 links the pinned
external `libkadet_tts.a` staticlib and installs the recommended
`kadet-voice-egor` voice pack under `$XDG_DATA_HOME/voicego/engines/kadet/data`.
Granit installs its three recommended Miron VGV1 voice-pack catalog assets
(`miron16ct`, `miron16`, `miron11`) into
`$XDG_DATA_HOME/voicego/engines/granit/data` via the `data_path` seed.
Lumen 1.0.1 installs six recommended VGTTSIX1 voice packs (`yar`, `yar_premium`,
`kira`, `kira_premium`, `mila`, `mila_premium`) into
`$XDG_DATA_HOME/voicego/engines/lumen/data`, Vesper 1.0.1 installs two
recommended VSPK1 banks (`mark`, `taya`) into
`$XDG_DATA_HOME/voicego/engines/vesper/data`, Zarya 1.0.0 installs one
recommended Sonya voice pack (`zarya-voice-sonya`) into
`$XDG_DATA_HOME/voicego/engines/zarya/data`, Kadet 1.0.0 installs the
recommended `kadet-voice-egor` pack into
`$XDG_DATA_HOME/voicego/engines/kadet/data`, Largo 1.0.0 installs two
recommended LGP1 voice packs (`lina`, `dan`, 44000 Hz) into
`$XDG_DATA_HOME/voicego/engines/largo/data`, and Tremola 1.0.1 installs the
recommended `tremola-voice-full` ten-voice pack into
`$XDG_DATA_HOME/voicego/engines/tremola/data/full`, all via the `data_path` seed.
`plugin search`/`list`/`info` share
one installed state and report discovered but unmanaged binaries distinctly.

Full reference: [`docs/CLI.md`](docs/CLI.md) and
[`docs/PLUGIN_DISTRIBUTION.md`](docs/PLUGIN_DISTRIBUTION.md#0-using-the-published-plugin-catalog)
(user guide, trust/key rotation and maintainer runbook; §2 covers the trust
model).

---

## Examples

**Speak a line through a spd-compatible client:**

```sh
SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock \
  spd-say "voicego is speaking"
```

**Talk SSIP by hand** (UNIX socket; `\r\n` line endings):

```
SET self CLIENT_NAME demo:demo:demo
SET self OUTPUT_MODULE espeak-ng
SET self LANGUAGE en
SPEAK
hello world
.
QUIT
```

**Switch the audio sink or engine** — set `[defaults].output_module` (sink)
and `[defaults].engine` in `voicego.toml`, or override the sink per engine with
`[[engines.engine]].output_module = "pipewire"|"alsa"|"jack2"|"null"|"auto"`.
Per-client over the wire, `SET self OUTPUT_MODULE <engine>` selects the
**engine** only (frozen D1); `SET self OUTPUT_MODULE default` resets to the
configured default engine, and there is no SSIP sink-selection verb.

---

## The Orca add-on (contrib/orca)

The in-tree add-on in [`contrib/orca/`](contrib/orca/README.md) adds **VoiceGo**
as a third speech system in Orca 48.x. It connects with `autospawn=False`
(falling back through `VOICEGO_SOCKET`, `SPEECHD_ADDRESS`, or
`unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`) so a stopped voicegod does
not trigger upstream speech-dispatcher to spawn on its socket.

```sh
mkdir -p ~/.local/share/orca
cp contrib/orca/voicegofactory.py ~/.local/share/orca/
cp contrib/orca/orca-customizations.py ~/.local/share/orca/
orca --replace
```

Then pick **VoiceGo** in Orca → Preferences → Voice → Speech system; set
`ORCA_VOICEGO_DEFAULT=1` to make it the startup default. Orca 48.1's stock
Speech Dispatcher backend (`--speech-system speechdispatcherfactory`) can also
talk to VoiceGo via `SPEECHD_ADDRESS` once upstream autospawn is disabled
(`DisableAutoSpawn` in `speechd.conf` or `SPEECHD_CMD=/bin/false`); it relies
on `SET OUTPUT_MODULE default` resolving to the configured default engine.
Both paths passed an isolated Orca 48.1 smoke test against a test daemon and
the null sink (real audio, desktop sessions, AT-SPI apps and GUI/braille remain
untested). See the [contrib/orca README](contrib/orca/README.md) for install,
socket selection and known core-side limitations. `X-CAPABILITIES` reports the
build-derived version.

---

## Writing your own engine plugin

A voicego engine is a standalone executable that implements the gRPC
`EngineService` contract (MAJOR 1, MINOR 3). The Go SDK (`pkg/sdk/engine`,
version 1.3.0) reduces this to implementing one small interface — it handles
the go-plugin handshake, gRPC registration, the default chunker, PCM validation,
panic recovery/error normalisation, and index-mark/progress plumbing for you.
Only public packages may be imported (`pkg/api/engine/v1`, `pkg/sdk/engine`,
`pkg/sdk/engine/enginetest`, `pkg/api/types`, `pkg/api/ssml`); build third-party engines as an
out-of-tree module with a `replace` (see `examples/external-engine/`), or
scaffold one with `go run ./cmd/voicego-plugin init <name> --dir <dir> --voicego "$PWD"`.
`voicego-plugin check <binary>` and `enginetest.CheckEngine`/`CheckBinary`
(and `CheckServer` for raw gRPC implementations) run conformance checks.
Release packages install `/usr/bin/voicego-plugin`, ship the plugin docs and
`examples/` under `/usr/share/doc/voicego/`, and releases attach the
`voicego-<artifact_version>-src.tar.gz` source snapshot, so third-party
plugins can be built offline against the local `voicego` module — provided
the Go module cache is already warm for the pinned third-party dependencies
(the snapshot contains no vendored modules). Build your logger with
`enginesdk.LoggerFromEnv` before `Serve` so engine diagnostics honor
`VOICEGO_PLUGIN_LOG_LEVEL` / `VOICEGO_PLUGIN_LOG_FORMAT` and reach the host
relay; never log raw speech text.

Implement the `enginesdk.Engine` interface and serve it:

```go
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

type myEngine struct{ /* your synth state */ }

var _ enginesdk.Engine = (*myEngine)(nil)

// Static identity + capabilities (cached by the host at handshake).
// The SDK fills protocol/sdk versions; you supply name, versions, caps.
// EngineInfo.Name MUST equal the <name> in voicego-engine-<name>.
func (e *myEngine) Info(ctx context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:               "myengine",
		PluginVersion:      "0.1.0",
		DefaultPunctuation: "none", // optional (minor 3): none|some|most|all
		Caps:               &enginev1.Capabilities{ /* SupportsCancel, SupportsSsml, … */ },
	}, nil
}

func (e *myEngine) Languages(ctx context.Context) ([]*enginev1.Language, error) { /* … */ }

func (e *myEngine) Voices(ctx context.Context, language string) ([]*enginev1.Voice, error) { /* … */ }

func (e *myEngine) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) { /* … */ }

// Synthesize produces PCM and writes it to the SDK-provided sink, which
// validates, re-chunks to the target size and streams it to the host. PCM must
// be mono S16LE or F32LE with a positive rate, frame-aligned length and one
// constant format per call. Honour ctx cancellation promptly. Rate/pitch/volume
// arrive on the SSIP −100..100 scale; map them to your engine's native range.
func (e *myEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	pcm, sampleRate := e.render(req.Text /* , req.Voice, req.Rate, … */)
	return sink.WritePCM(pcm, sampleRate, 1, enginev1.PCMFormat_PCM_S16LE)
}

// Cancel is called best-effort (500 ms) only when SupportsCancel is true;
// return accepted=false for unknown/finished IDs and never disturb a later
// utterance. Synthesize must honour ctx cancellation in all cases.
func (e *myEngine) Cancel(ctx context.Context, utteranceID string) (bool, error) { return false, nil }

func (e *myEngine) Shutdown(ctx context.Context) error { /* free engine resources */ return nil }

func main() {
	impl := &myEngine{ /* optional config via VOICEGO_PLUGIN_CONFIG, init synth, build catalog */ }
	enginesdk.Serve(enginesdk.Adapt(impl))
}
```

Build it with CGO tags if it links a native library, install the binary as
`voicego-engine-<name>` (`0755`, binary and parent directory not group/world
writable) in a plugin search directory (per-user
`$XDG_DATA_HOME/voicego/plugins`, `/usr/local/libexec/voicego`, or
`/usr/libexec/voicego`, or set `[engines].plugin_dir`), add an enabled
`[[engines.engine]]` entry in `voicego.toml`, and voicego will launch and
supervise it. `config` is optional; `validate = "strict"` makes eager boot
failures fatal. Unconfigured binaries are never executed. The in-tree
engine plugins under `cmd/` (core espeak-ng and optional
espeak/rhvoice/piper/piper-streaming/newfon/kadet plus the external-engine
plugins granit/lumen/vesper/zarya/largo/tremola, and a stub) are working references;
`cmd/voicego-engine-espeak-ng/main.go` is the canonical shape.

Full docs: [`docs/PLUGIN_CONTRACT.md`](docs/PLUGIN_CONTRACT.md) (normative),
[`docs/PLUGIN_DEV.md`](docs/PLUGIN_DEV.md) (developer guide),
[`docs/PLUGIN_SDK.md`](docs/PLUGIN_SDK.md),
[`docs/ENGINE_CONTRACT.md`](docs/ENGINE_CONTRACT.md),
[`pkg/api/engine/v1/engine.proto`](pkg/api/engine/v1/engine.proto), and
[`examples/README.md`](examples/README.md).

---

## Scope, non-goals and roadmap

Immediate scope decisions and backlog live in [`docs/ROADMAP.md`](docs/ROADMAP.md)
and the improvement plan in
[`docs/reports/2026-12-19-master-anamnesis-and-plan.md`](docs/reports/2026-12-19-master-anamnesis-and-plan.md):

- **D-Bus Spiel is a non-goal.** SSIP over the configured socket is the
  supported protocol; `internal/spiel` was removed. Revisit only with a SPEC
  change and concrete desktop demand.
- **Zero-downtime restart / live session handoff is a non-goal** (ADR-0005).
  Restart-resilient behaviour comes from socket activation plus bounded drain;
  clients reconnect and in-flight speech is not migrated.
- **Landed in v2.3:** native PipeWire sink with `auto` fallback and per-engine
  sink overrides; P0 hardening (shutdown exit-code classification, safe SIGHUP
  without mTLS, `max_data_bytes`, catalog/reply sanitization, asynchronous
  revoked-session close, health-watcher generation guard); observability
  (dedicated cached `/metrics` endpoint and hardened early-bound
  `pprof_addr`, build/runtime/pause/fallback metrics, JSON log format,
  redacted/rate-limited debug logs); Arch Linux package and release artifacts
  including `voicego-plugin`, plugin docs/examples and a source snapshot.
- **Backlog:** a native Pulse sink and further audio device lifecycle
  (`docs/ROADMAP.md`), JACK/Piper follow-ups (JACK server-reconnect validation,
  PipeWire-JACK, piper streaming off sherpa-onnx), the engine
  concurrency/process pool (`DESIGN_ENGINE_POOL.md`), CPU features/SIMD after
  profiling evidence (`make pgo` workflow and ONNX ISA checks first), and SSIP
  follow-ups (strict-higher preemption parity; full `HISTORY`). `BLOCK`
  grouping and equal-priority `TEXT`/`NOTIFICATION` preemption landed in
  v2.8.5 (ADR-0009 §7). Behavioural `PAUSE`/`RESUME` and the v2.2 plugin
  contract landed in v2.2 (ADR-0007/0008); see [`docs/ROADMAP.md`](docs/ROADMAP.md).

## License

voicego is licensed under the **GNU Affero General Public License v3.0 or later
(AGPL-3.0-or-later)** — see [`LICENSE`](LICENSE).

**Commercial licensing is available on request.** If the AGPL does not fit your
use case (e.g. shipping voicego inside a closed-source product or appliance),
contact the author below to arrange a commercial license.

---

## Author &amp; contact

**Evgeniy Nekrasov**

- Email: [evgeniynekrasov@tutamail.com](mailto:evgeniynekrasov@tutamail.com)
- Telegram: [t.me/ravino_doul](https://t.me/ravino_doul)
- LinkedIn: [linkedin.com/in/ravinodoul](https://www.linkedin.com/in/ravinodoul)
- X: [x.com/ravino_doul](https://x.com/ravino_doul)
