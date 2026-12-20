# voicego Configuration Reference (Phase 4.11)

This document is the schema reference for `voicego.toml`, the root configuration
file `voicegod` parses. It is the operator-facing complement to `SPEC_V2.md` §5
("Configuration model"), with the empirical numbers and per-engine positioning
from the Phase-4 plugin rollout (4.7–4.10).

For a working starting point see `configs/voicego.toml.example`; the per-engine
plugin configs are in `configs/engines/`. The default deployed paths used by the
sample (`/etc/voicego/voicego.toml`, `/etc/voicego/engines/<name>.toml`,
`/etc/voicego/outputs/<sink>.toml`) match a normal Debian-style install.

---

## 1. Two-file model (what owns what)

voicego v2 splits configuration into **two files with two owners**:

| File | Owner | Parsed by |
|---|---|---|
| `voicego.toml` | voicegod | voicegod (`internal/config`) |
| `<engine>.toml` (per engine) | the plugin author | the plugin binary |

`voicegod` parses `voicego.toml` and from it learns, for each engine: is it
enabled, eager or lazy, and **the path to its own config file**. That is the
entire extent of voicegod's knowledge of any engine's configuration.

The root file is decoded **strictly**: an unknown key in `voicego.toml` is a
load error (`config: parse root <path>: unknown key(s): ...`) instead of being
silently ignored, because a typo like `max_connection` would otherwise hide a
setting that has no effect. Per-engine and per-output config files are
deliberately opaque to voicegod, so strict decoding applies to the root file
only.

`voicegod` **never parses or validates an engine's own config contents**. It
hands the path to the plugin via the `VOICEGO_PLUGIN_CONFIG` environment
variable at spawn (SPEC_V2 §4.6); the plugin reads it itself with a standard
TOML parser before completing the go-plugin handshake. `config` is optional:
when the entry omits it, the host omits `VOICEGO_PLUGIN_CONFIG` entirely and
the plugin uses built-in defaults (or fails its own init/`Validate` cleanly).
When non-empty, `config.Validate` only checks that it is a readable regular
file; a plugin parse failure surfaces via the handshake.

This is the configuration face of the v2 separation: voicegod is dumb about
engine internals, the plugin owns full engine knowledge — including its own
config schema. The plugin can therefore add, remove, or restructure its own
keys without ever touching voicegod.

For independent debugging:

```bash
VOICEGO_PLUGIN_CONFIG=/etc/voicego/engines/piper.toml ./voicego-engine-piper
```

---

## 2. `voicego.toml` schema

### `[server]` — process settings (FROZEN since Phase 1)

| Key | Type | Default | Meaning |
|---|---|---|---|
| `log_level` | string | `"info"` | `debug` / `info` / `warn` / `error` |
| `queue_size` | int | `64` | Per-triple pending-queue capacity (hard bound on admitted-but-not-yet-active requests; the active request is extra); `0` selects the default `64`; an explicit value must be in `1..1024` |
| `sink_open_timeout_ms` | int | `1500` | Bound on one audio-device open attempt; `0` selects the default `1500`; must be `>= 0`. A SPEAK fails after at most this long while the device is down |
| `pprof_addr` | string | `""` | Non-empty starts the HTTP server on that address serving `/debug/pprof/*`, `/debug/wedge` and `/metrics` (Prometheus text exposition). Empty disables it |
| `metrics_interval` | string | `"60s"` | Go duration (`30s`, `5m`) between structured INFO `msg="metrics snapshot"` log lines; `"0s"` disables the periodic summary and the final shutdown snapshot. Must parse and be `>= 0`; negative is a validation error and a malformed duration is a load error |
| `sink_prewarm` | bool | `true` | When true, `voicegod` asynchronously opens and warms the `[defaults].output_module` sink at startup (before `Serve`) so the cold device open is not on the first SPEAK path. Presence-aware: absent = `true`; explicit `false` restores lazy open exactly as before. Only modules whose plugin reports stream-configurable are prewarmed; others are skipped with one INFO log. Prewarm is also skipped (one INFO log) when the default engine's handshake catalog is unavailable (lazy/excluded engine), advertises an unknown format, or is not mono; otherwise it opens at the engine's advertised `default_format` (`S16LE` or `F32LE`). If an engine's first chunk turns out to use an incomparable channel count/encoding, the unused prewarmed handle is discarded and reopened lazily at the chunk format. Startup readiness/Serve never block on the prewarm, and a prewarm-only open failure does not arm the lazy-open backoff. Other output modules stay lazy |
| `sink_prewarm_rate_hz` | int | `22050` | Requested device-open sample rate for prewarm (mono, at the default engine's `S16LE` or `F32LE` format). `0`/unset selects `22050`; explicit values must be in `8000..192000`. All in-tree sinks are stream-configurable and resample per-utterance rates to this device rate |
| `socket` | string | `""` | **Legacy** — see "compat-alias" below |

The numeric limits and duration fields are checked by `config.Validate` at
startup: a negative value is a configuration error, not a fallback to the
default. `metrics_interval` and `sink_prewarm` are presence-aware: omitting
them selects their defaults (`"60s"` and `true`), while an explicit `"0s"`
disables periodic metrics logging and an explicit `sink_prewarm = false`
disables startup prewarm. Each snapshot line includes session counters,
per-verb accepted requests, completed/cancelled/failed requests by error class,
engine restarts/exclusions, sink opens, sink prewarms, sink underruns, audio
bytes, queue depth/rejections, residual sink cancels, stuck-output events,
queued/active preemptions and latency percentiles (p50/p90/p99), min, max, sum,
overflow count and sample count in milliseconds for queue dwell, synth start
(enqueue to first non-empty engine PCM), synth RPC (Synthesize call to first
PCM), sink open (per Open attempt), sink handoff (first PCM to first successful
sink write), first chunk (enqueue to first successful sink write) and total.
When `pprof_addr` is non-empty, `/metrics` exposes the same counters and gauges
plus fixed-bucket histograms in Prometheus text format. Queue aging uses a
fixed 5 s-per-lane step and preemption follows ADR-0002; neither adds a config
knob in this schema.

Startup prewarm operates only on `[defaults].output_module`, and only when the
default engine is known to be mono with a known format (`S16LE` or `F32LE`; see
`sink_prewarm` above). If the
device is down at boot, prewarm fails within `sink_open_timeout_ms` with a WARN
log and `voicegod_sink_prewarm_total{result="fail"}`, plus
`sink_opens_fail_total` and a `sink_open` sample; the daemon stays ready and the
first SPEAK attempts its own lazy open (no background retry loop). A prewarm
open that times out also consumes the late-open cap, like a lazy timeout: an
immediate first SPEAK within the 30 s grace fails fast with "previous open
attempt still pending" rather than starting a second open. If the device
disappears after prewarm, the affected request fails as today and the next
SPEAK reopens lazily; automatic re-prewarm after device loss is deferred.
On shutdown a pending prewarm returns `ErrShutdown`/ctx error; the dispatcher
close path closes the arbiter, which unblocks `PrewarmSink`, and the prewarm
goroutine exits on its own (bounded by `dispatcher.Shutdown`). A
shutdown/cancellation-aborted prewarm is not counted as
`voicegod_sink_prewarm_total{result="fail"}` (nor as a failed open).

### `[transports.unix]` / `[transports.tcp]` — listeners (Phase 3, FROZEN)

At least one transport must be enabled. See `TRANSPORTS.md` (repo root) for
the full hardening policy (idle timeouts, plain-TCP admission policy, per-IP
limits). In addition to the schema checks, a UNIX transport takes an exclusive
`flock` on `<path>.lock` (opened `O_NOFOLLOW`), refuses to remove a non-socket
path or a socket with a live listener, and removes only a stale
(`ECONNREFUSED`) socket after re-checking its inode. It records the bound
socket's inode/device and unlinks on `Close` only if the path still names that
inode.

### `[ssip]` — SSIP wire behaviour

| Key | Type | Default | Meaning |
|---|---|---|---|
| `reply_code_profile` | string | `"upstream"` | Error-code numbering for SSIP replies. `"upstream"` emits canonical speech-dispatcher codes (`3xx` COULDNT_SET, `5xx` syntax/parameter errors, `380` not implemented; see `docs/WIRE_DIVERGENCES.md` §1). `"legacy"` selects the deprecated voicego `4xx` family for compatibility with existing voicego-only clients. An omitted or empty value defaults to `"upstream"`; any other value fails `config.Validate` at startup (`ssip.reply_code_profile`). Success (`2xx`) and event (`7xx`) codes are identical in both profiles. |

Related runtime behaviour with no configuration knob (verified in
`docs/WIRE_DIVERGENCES.md` and `SSIP_VERBS.md`):

- Notifications default **off**; clients subscribe with `SET self NOTIFICATION
  ... on` (the stock Python `speechd` handshake already does). The mask is
  snapshotted per `SPEAK` at admission; post-admission terminal failures are
  always delivered (`703` on text, id-carrying `502`/`503` on binary).
- `STOP` cancels only active requests (queued work survives); `CANCEL` drains
  active + queued requests and retires the worker. Both accept `self`, `all`
  and a numeric client UID (`HISTORY GET CLIENT_ID`). `SET` accepts the same
  scopes for live sessions; `PRIORITY`, `CLIENT_NAME`, `NOTIFICATION` and
  `HISTORY` are self-only.
- `PAUSE`/`RESUME` are real (ADR-0008): `211 OK PAUSED`/`212 OK RESUMED`, a
  level-triggered per-client pause gate, and `704 PAUSED`/`705 RESUMED` events
  gated by the message's admission notification snapshot. `STOP`/`CANCEL` and
  disconnect cleanup clear the gate. A paused active utterance holds its
  output-module lease until resume, STOP/CANCEL/preemption/device loss/shutdown
  (`SSIP_VERBS.md` §3, `docs/WIRE_DIVERGENCES.md` §3). `BLOCK` remains
  ack-only and `HISTORY` minimal (`GET CLIENT_ID` only) in v2.2.
- Numeric `SET` values clamp into `[-100, 100]`; language tags are normalized
  to canonical BCP-47 case for storage, matching and catalog output.
- `SET OUTPUT_MODULE <unknown>` fails fast (`312` upstream / `422` legacy);
  empty clears the selection for deferred lookup. `GET OUTPUT_MODULE` returns
  the effective engine.

### `[ssip.limits]` — connection + frame caps (Phase 3, FROZEN)

| Key | Default | Meaning |
|---|---|---|
| `max_connections` | 1000 | Per-transport session ceiling |
| `max_connections_per_client` | 10 | Per-peer-identity session ceiling |
| `max_frame_size` | `1048576` (1 MiB) | Binary-SSIP frame cap and text-line length cap (ceiling 16 MiB). Each session's eager bufio reader is capped at 64 KiB; longer text lines/bodies are accumulated in fragments up to `max_frame_size`, and an over-cap line closes the connection |

### `[mtls]` — process-wide mutual-TLS (Phase 3, FROZEN)

See `MTLS_SETUP.md` (repo root). Only consulted when at least one transport
sets `mtls_enabled = true`.

### `[defaults]` — SSIP request defaults (FROZEN)

| Key | Meaning |
|---|---|
| `engine` | Must resolve to an enabled `[[engines.engine]]` entry. |
| `language` | BCP-47 fallback applied when a request omits voice + language. |
| `voice` | Engine-local voice id within the default engine. |
| `output_module` | Must match an `[[include.output]]` entry (or a registered sink). |

### `[engines]` — engine-plugin orchestration (SPEC_V2 §5.1, Phase 4.11 final shape)

```toml
[engines]
# plugin_dir = "/opt/voicego/plugins"    # OPTIONAL; prepended to the search path

[[engines.engine]]
name     = "espeak-ng"                   # binary suffix: voicego-engine-espeak-ng
enabled  = true                         # optional; default true
load     = "eager"                      # "eager" (default) | "lazy"
config   = "/etc/voicego/engines/espeak-ng.toml"  # optional
validate = "warn"                       # "warn" (default) | "strict"
```

#### `[engines].plugin_dir`

An optional explicit operator override prepended to the search path. The full
search order (first match by `<name>` wins) is:

1. `[engines].plugin_dir` if set;
2. per-user `$XDG_DATA_HOME/voicego/plugins` (fallback
   `$HOME/.local/share/voicego/plugins`, skipped when no usable `HOME`);
3. `/usr/local/libexec/voicego` (local admin override);
4. `/usr/libexec/voicego` (distro packages).

A binary in an earlier directory shadows a same-named one later (`--lint`
reports the winner and each shadowed path; boot logs one WARN). Two binaries
with the same `<name>` in one directory are a fatal discovery error.

Discovery rules: only executable regular files named
`voicego-engine-<name>` with `<name>` matching `[A-Za-z0-9][A-Za-z0-9._-]*`
are candidates; symlinks are resolved; the resolved binary **and** its resolved
parent directory must not be group- or world-writable (`mode & 0o022 == 0`)
or the candidate is excluded at boot and an ERROR in `--lint`. Only explicitly
enabled `[[engines.engine]]` entries are spawned — a discovered but
unconfigured binary is never executed automatically (`--lint` suggests a config
snippet). Engine plugins are trusted native code running as the daemon's user;
v2.2 has no plugin sandbox (see `docs/PLUGIN_CONTRACT.md` §5).

#### `[[engines.engine]]` per-entry keys

| Key | Type | Default | Meaning |
|---|---|---|---|
| `name` | string | (required) | The `<name>` suffix in `voicego-engine-<name>`. Must be unique across entries and match `[A-Za-z0-9][A-Za-z0-9._-]*`. |
| `enabled` | bool | `true` | A `false` entry is NOT forwarded to the supervisor; its binary + config file existence are NOT enforced. Use to drop an engine without removing its block. |
| `load` | string | `"eager"` | `"eager"` spawn + cascade-validate at boot. `"lazy"` REGISTER at boot, spawn on first SPEAK / `SET OUTPUT_MODULE` (SPEC_V2 §3.1). |
| `config` | string | (optional) | Path to the plugin's OWN config file. When non-empty it must be a readable regular file for an enabled entry; voicegod passes it via `VOICEGO_PLUGIN_CONFIG` and **never parses it**. When empty the host omits `VOICEGO_PLUGIN_CONFIG` and the plugin uses built-in defaults (or fails its own init/`Validate`). A plugin parse failure surfaces via the handshake (unparseable file → handshake fail → EXCLUDED under `warn`, boot-fatal under `strict` for eager). |
| `validate` | string | `"warn"` | Cascade policy. `"warn"`: an enabled engine failing spawn/handshake/negotiate/`Validate`, or missing its binary, is excluded with a WARN and the rest serve. `"strict"`: any such failure for an eager engine (or a missing binary) is fatal at boot; a lazy engine's first-spawn failure logs ERROR and fails that SPEAK while the daemon stays up (lazy specs are still checked for binary discovery at boot; `--lint` force-validates lazy engines). An enabled entry's non-empty `config` must be a readable regular file at `Validate` time regardless of policy. **Boot is fatal if ZERO engines end up available regardless.** |

#### Engine-name to binary-suffix mapping

The four engines that exist today and their `name` values:

| `name` | Binary | Positioning |
|---|---|---|
| `espeak-ng` | `voicego-engine-espeak-ng` | Latency-tier default — ~1.6 ms first-chunk, no cold-load. |
| `rhvoice` | `voicego-engine-rhvoice` | Russian-native + extended voice variety — ~5 ms steady, ~192 ms cold. |
| `piper` | `voicego-engine-piper` | Quality tier (opt-in, lazy load) — ~68 ms first-chunk at `num_threads=4`, ~1.1 s cold. SPEC §13 carve-out from the ≤30 ms p99 budget. |
| `espeak` | `voicego-engine-espeak` | Classic libespeak (legacy compat, off by default) — ~30 ms intrinsic. |

### `[[include.output]]` — in-process sinks (FROZEN)

Sinks stay in-process (RT timing; no subprocess jitter) and are loaded from
operator-supplied config files. `[defaults].output_module` must name one of
the included outputs (or a registered sink in legacy mode).

The legacy in-process model (no `[engines]`) still requires an `alsa` sink
(SPEC §9.1 always-loaded compatibility fallback). A v2 configuration with
`[[engines.engine]]` entries chooses its own sink set (`alsa`, `jack2`,
`null`, ...); the ALSA-required rule is not applied there.

---

## 3. Validation cascade

`internal/config.Validate` runs at startup before any side effect (plugin
spawn, socket bind, device open) and is also run by `voicegod -lint`. It
aggregates every failure into a single `*ConfigError` (operators see all
issues at once) and returns it via `errors.Is(err, ErrConfigInvalid)`. It
covers transports, `[server]` limits (`queue_size`, `sink_open_timeout_ms`,
`sink_prewarm_rate_hz`),
`[ssip]` (`reply_code_profile`), `[ssip.limits]`, `[mtls]`, `[defaults]`,
`[[include.output]]` names and the
`[engines]` entries below. Unknown root keys are rejected earlier, by
`config.Load`.

The checks `Validate` runs that are specific to `[engines]`:

| Check | Field path | Failure message form |
|---|---|---|
| Entry `name` non-empty | `engines.engine[<i>].name` | "must be set" |
| `name` charset `[A-Za-z0-9][A-Za-z0-9._-]*` | `engines.engine[<i>].name` | `invalid engine name "<name>": must match ... (no whitespace/control characters)` |
| `name` unique | `engines.engine[<i>].name` | `duplicate engine name "<name>" (first at engines.engine[<j>])` |
| `load` token in `{"", "eager", "lazy"}` | `engines.engine[<i>].load` | `must be "eager" or "lazy", got "<bad>"` |
| `validate` token in `{"", "warn", "strict"}` | `engines.engine[<i>].validate` | `must be "warn" or "strict", got "<bad>"` |
| Enabled entry `config`, when non-empty, is a readable regular file | `engines.engine[<i>].config` | `plugin config "<path>" unreadable: <os err>` |
| `defaults.engine` resolves to an **enabled** entry | `defaults.engine` | `engine "<name>" is not an enabled [[engines.engine]] entry` |

`plugin_dir` is optional and is not schema-checked for existence at
`Validate` time. A disabled (`enabled = false`) entry is **inert**: its
`config` may point at a non-existent file, and its `name` need not match any
installed binary. Disabling is the operator's "remember this for later"
reminder.

**Binary existence is NOT checked at `Validate` time.** Discovery and binary
resolution happen at boot with the full search order (SPEC §4.1). An enabled
engine whose binary is missing is warn-excluded when other enabled engines are
available; under `validate = "strict"` a missing binary is fatal at boot; if
no enabled engine has a discoverable binary, boot is fatal (zero-engine rule).

`voicegod --lint` runs `Validate`, discovery and boot of the supervisor
without binding transports, then force-validates every enabled engine
(including lazy ones) and reports:
- config/schema, duplicate-in-dir, permission, missing plugin catalog default
  (`default_voice`/`default_language`) and global-default issues as **ERROR**;
- missing binary or spawn/handshake/version/`Validate` failure as **ERROR**
  under strict and **WARN** under warn;
- discovered-but-unconfigured binary (with config snippet), cross-directory
  shadowing, and catalog contract violations (empty/duplicate voice names,
  malformed/duplicate language tags, voice language not in `ListLanguages`) as
  **WARN**.
It exits non-zero on any ERROR; a portable release config with optional
warn-excluded engines still exits 0.

**Voice + language are NOT validated against the default engine at `Validate`
time in v2 mode.** The default engine is a subprocess plugin whose catalogue
is not yet known when the root config is parsed. SPEC §5.3 defers this check
to first spawn for lazy engines and to the boot cascade for eager engines —
both surface failures via the supervisor.

---

## 4. The four engines — install + config

The shipped per-engine TOML files in `configs/engines/` are the operator
templates. They are based on the matching plugin's `<engine>.example.toml`
(the plugin's own `config.go` is the source of truth for keys and defaults).

### `configs/engines/espeak-ng.toml` — espeak-ng (latency-tier default)

Install: `apt install libespeak-ng-dev libespeak-ng-data` (Debian 13). The
data path on the owner's host is `/usr/lib/x86_64-linux-gnu/espeak-ng-data`
(NOT `/usr/share`). Recommended defaults: `default_voice = "English (America)"`
and `default_language = "en-US"` (catalogue display name and canonical BCP-47
tag; espeak-ng 1.52 accepts both display names and BCP-47 identifiers, but
`voicegod --lint` requires plugin defaults to match the catalogue exactly, and
bare `"en"` is not a catalogue name). Optional
rate bounds `rate_min`/`rate_normal`/`rate_max` (defaults 80/175/450 wpm)
override the SSIP rate mapping; set 375/500/1500 to match a speech-dispatcher
`modules/espeak-ng.conf` (`EspeakMinRate`/`EspeakNormalRate`/`EspeakMaxRate`).

### `configs/engines/rhvoice.toml` — RHVoice (ru + extra variety)

Install: the non-free `rhvoice-*` voice packages (Debian non-free). Data path
`/usr/share/RHVoice`. The owner's preferred default is the Russian voice
`Irina`. **Cold-load watchlist:** ~192 ms on first SPEAK after spawn (catalogue
+ glue load); eager engines are warmed at boot by the supervisor's warmup
synthesis (`engine warmed` log), which moves that cost out of the first user
SPEAK.

### `configs/engines/piper.toml` — Piper-VITS (quality tier, lazy)

Install: drop voice bundles into the `models_path` directory. Each bundle is
a subdir with `<voice>.onnx`, `tokens.txt`, `espeak-ng-data/`. The shipped
default `models_path = /tmp/sherpapiper` is the owner's research location;
production should point at `/usr/share/voicego/piper-models` or similar.

**Cold-load watchlist:** ~1.1 s on first SPEAK after spawn (onnxruntime model
open + warmup). `load = "lazy"` overlaps this with the SET OUTPUT_MODULE
216-instant path (SPEC §3.1), so the cold-load lands during the gap before
the first SPEAK rather than blocking it.

`num_threads = 4` is owner-frozen — deliberately not 8 — to leave headroom
for the sink's RT-thread (audio-out is sacred; click in output is
unacceptable) and the engine's supervisor goroutine.

### `configs/engines/espeak.toml` — classic espeak (legacy, off)

Install: `apt install libespeak-dev libespeak1`. Data path differs from
espeak-ng: classic's `espeak_Initialize` APPENDS `"espeak-data"` to the path
argument, so set the value to the PARENT directory
(`/usr/lib/x86_64-linux-gnu` on the owner's host). Different voice names
than espeak-ng (`"default"` for en, `"russian"` for ru — NOT `"en"` / `"Russian"`).

Optional rate bounds `rate_min`/`rate_normal`/`rate_max` (defaults 80/175/450
wpm) work the same way as in espeak-ng (see `modules/espeak.conf` for the
speech-dispatcher equivalents).

Both the espeak-ng and classic espeak plugin configs also accept the optional
`capital_pitch_rise` (default 800; espeakCAPITALS value for
`SET CAP_LET_RECOGN none`), `pitch_range_baseline` (0..100, default 50; native
`espeakRANGE` for SSIP `PITCH_RANGE` 0) and `sound_icons_dir` (default empty;
`<dir>/<name>.wav|.ogg` enables `<audio>` for `SOUND_ICON`). The existing
`punctuation`/`capitals` keys are operator defaults; an explicit client
`SET PUNCTUATION`/`SET CAP_LET_RECOGN` overrides them per message. See
`configs/engines/espeak-ng.toml` and `espeak.toml`.

Off by default in `configs/voicego.toml.example`. Enable only when the
operator needs the classic-vs-ng behaviour differences (different voice
catalogue, different punctuation semantics).

---

## 5. Migration — Phase-1/2/3 → Phase-4 (v2)

The Phase-1/2 in-process engine model (compile-time registry via
`engine.Register` in each plugin's `init()`; engine config under
`[[include.speech]]`) is **superseded** by `[engines]` + spawned plugin
binaries. The one operator-visible config break:

| Phase-1/2 (legacy) | Phase-4 (v2) |
|---|---|
| `[[include.speech]] path = "/etc/voicego/engines/espeak-ng.toml"` | `[[engines.engine]] name = "espeak-ng" / config = "..."` |

`[[include.output]]` for sinks is **retained** unchanged — sinks stay
in-process and the operator's existing sink config files keep working.

`[server].socket` keeps its legacy compat-alias for plain pre-Phase-3 configs:
when NO `[transports.*]` section is present in the loaded TOML, Load
synthesises an enabled `transports.unix` from `[server].socket`. When ANY
`[transports.*]` section IS present, the transports config is authoritative
and `[server].socket` (if also set) is IGNORED with a startup WARN. See
`internal/config/load.go` for the exact heuristic.

The legacy in-process engine validation path (`[[include.speech]]` →
`engines map[string]engine.Engine` registry → `Validate` cascade) is still
exercised by the Phase-1/2 in-process test harness. Operators on a v2 install
should not need either: they configure `[engines]` and `Validate` switches
to the v2 cascade automatically when it sees `[engines]` non-empty.

---

## 6. Runtime integration with systemd (sd_notify, watchdog, socket activation, shutdown)

None of these are `voicego.toml` keys; they are environment variables and one
command-line flag consumed at runtime. The shipped unit files live under
`contrib/systemd/` (see `contrib/systemd/README.md`).

### sd_notify and watchdog

| Input | Behaviour |
|---|---|
| `NOTIFY_SOCKET` | Path or abstract (`@name`) UNIX datagram socket for `sd_notify`. Unset → every notification is a silent no-op. A missing/unreachable socket is treated as "not sent" (debug log), never fatal. |
| `WATCHDOG_USEC` | Enables the systemd watchdog keepalive. voicegod sends `WATCHDOG=1` every `WATCHDOG_USEC / 2`, clamped to 100 ms..30 s. Ignored when unset/malformed. |
| `WATCHDOG_PID` | When set, the watchdog is enabled only if it equals voicegod's PID (systemd sets this). |

Notification sequence:

- `READY=1` is sent once, after `Server.Serve` has launched every accept loop
  (`<-srv.Started()`) and before the first client is served. `-lint` never sends
  READY or STOPPING.
- `WATCHDOG=1` is withheld while the health predicate is false: the accept loops
  are not all alive, or no engine is in a non-terminal state (all DEAD/EXCLUDED
  and no lazy engine left). The predicate failure is logged at WARN; voicegod
  itself never exits because of it (systemd decides from the missing pings).
- `STOPPING=1` is sent immediately on SIGTERM/SIGINT (before the drain phases)
  and stops the watchdog pinger.

### Socket activation

systemd passes listening sockets via the standard `LISTEN_FDS` /
`LISTEN_PID` / `LISTEN_FDNAMES` variables (fds start at 3):

| Variable | Behaviour |
|---|---|
| `LISTEN_FDS` | Number of inherited sockets. Unset/empty/`0` → normal bind (no activation). |
| `LISTEN_PID` | Required to match voicegod's own PID. A mismatch (or malformed value) logs a WARN and falls back to the normal UNIX bind without closing any inherited descriptor. |
| `LISTEN_FDNAMES` | Colon-separated names; missing entries default to `unknown`. Selection order: exactly one descriptor named `voicego`, else exactly one named `ssip`, else the sole descriptor when `LISTEN_FDS=1`. Ambiguous/unrecognised sets are a startup error. |

Activated-mode rules:

- Activation requires `transports.unix.enabled = true`; otherwise startup fails
  with an explicit error.
- Activation with `transports.unix.mtls_enabled = true` is rejected explicitly
  in this release (use a filesystem-gated plain UNIX socket or a non-activated
  mTLS listener).
- The activated socket is adopted without `mkdir` or stale-socket removal. The
  sidecar instance lock (`<path>.lock`) is still taken; a second instance fails
  without unlinking the path. The inherited descriptor is verified to be the
  socket currently at `transports.unix.path` (filesystem inode identity via
  Linux `unix_diag`, with a `/proc/net/unix` fallback) before serving.
- `Close` leaves the socket path intact (systemd owns it); no unlink occurs.
  Unselected inherited fds are closed with a WARN.
- A connection queued while the daemon restarts is accepted by the next
  instance; the path inode does not change.

### Engine child environment and file descriptors

Engine plugin children receive a sanitized host environment: `LISTEN_FDS`,
`LISTEN_PID`, `LISTEN_FDNAMES`, `NOTIFY_SOCKET`, `WATCHDOG_USEC`,
`WATCHDOG_PID`, `VOICEGO_DAEMONIZED`, every `VOICEGO_ENGINE_*` control
variable (including `VOICEGO_ENGINE_STANDALONE`), host `PLUGIN_*` handshake
variables and stale magic-cookie / `VOICEGO_PLUGIN_CONFIG` entries are
stripped; the supervisor then adds the contract magic cookie and — only when
the entry's `config` is non-empty — `VOICEGO_PLUGIN_CONFIG=<path>`.
go-plugin's synthetic handshake environment overrides any host value, and the
supervisor sets `SkipHostEnv` so go-plugin does not re-append the raw host
environment. The rest of the environment (HOME, PATH, TMPDIR, locale, `XDG_*`,
model paths, audio env) is preserved. Under socket activation the daemon
claims the selected listener and closes unselected descriptors before starting
any eager engine, so child processes never inherit the listening socket or
activation descriptors. Engine plugins are trusted native code running as the
daemon's user; v2.2 enforces safe binary/directory permissions and environment
hygiene but provides no sandbox (`docs/PLUGIN_CONTRACT.md` §5).

### UNIX socket path validation

`config.Validate` requires an enabled `transports.unix.path` to be non-empty,
absolute, cleaned (`filepath.Clean`-stable), free of NUL bytes and at most 100
bytes long (leaving margin under Linux's 108-byte `sun_path` limit).

### Shutdown grace and phases

`-shutdown-grace <duration>` (default `5s`) bounds graceful shutdown. A value
`<= 0` selects force-abort: normal shutdown gets zero budgets, so phases only
perform synchronous, non-blocking teardown initiation (cancel sessions/workers,
process-group SIGKILL) and return without drain waits. Startup error cleanup
uses a fresh bounded context with the component default (`5s`) when grace is
`<= 0`. The caller's context is a hard upper bound. Phases run in this order
with budgets derived from the remaining grace:

1. stop accepting (close listeners; activated socket path preserved);
2. session drain (budget 20% of grace, default 1 s): new
   SPEAK/CHAR/KEY/SOUND_ICON get `502 ERR SERVER SHUTTING DOWN`, idle sessions
   flush and close; sessions with active requests may finish within this
   window, then remaining sessions are cancelled and closed;
3. dispatcher drain (40% of grace, reserving 35% for engines plus
   `max(500ms, 10%)` for sink close): refuse new work, cancel queued with
   `703`, wait active up to the phase budget, then cancel remaining active and
   join workers;
4. engine supervisor shutdown (remaining minus sink reserve): parallel
   Shutdown RPC → bounded Kill → process-group SIGKILL; engines run in their
   own process groups with `Pdeathsig`;
5. close sinks (after workers and engines stopped);
6. auxiliary stop (metrics reporter final snapshot, pprof shutdown, TLS watcher
   stop, serve join).

An active utterance therefore gets at most the phase-2 session-drain window
(20% of `-shutdown-grace`, 1 s at the 5 s default) before its session is
cancelled and the client sees `703`/EOF; it is not guaranteed the full grace.

Every phase logs one INFO line `voicegod: shutdown phase` with `phase`,
`duration_ms`, `err`, and the run ends with `voicegod: stopped` carrying
`total_ms` and `phases_ok`. Startup error paths after the supervisor was
booted use a fresh bounded context derived from the same grace, never a
possibly-cancelled root context.

---

## 7. Cross-references

| Topic | File |
|---|---|
| Architecture overview | `docs/ARCHITECTURE_V2.md` |
| Engine plugin contract (normative) | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Plugin developer guide | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Engine gRPC contract + lifecycle | `docs/SPEC_V2.md` §1–§7 |
| Plugin discovery + handshake | `docs/SPEC_V2.md` §4 |
| Transports (UNIX / TCP, idle, limits) | `TRANSPORTS.md` (repo root) |
| mTLS (cert/key/CA/revoked, reload) | `MTLS_SETUP.md` (repo root) |
| Crash + restart policy | `docs/SPEC_V2.md` §6 |
| Per-engine empirical perf numbers | the engine plugin's `<engine>.example.toml` header + this doc §4 |
| Planner bounds / preemption ADRs | `docs/adr/0001-output-sink-ownership.md`, `docs/adr/0002-bounded-priority-queue.md` |
