# Deployment (voicego v2)

Operator deployment guide. Filesystem layout, sample systemd unit, sink
choice, mTLS pointer, and the 4.13.5 supervisor warmup-on-eager.

For the schema reference see `docs/CONFIG.md`. For the migration walkthrough
from earlier voicego see `docs/MIGRATION.md`. For the per-engine details see
`docs/ENGINES.md`. For the 4.14 listening-acceptance runbook see
`docs/LISTENING.md`.

---

## 1. Filesystem layout

### Binaries

| Path | Purpose |
|---|---|
| `/usr/bin/voicegod` (system) or `~/.local/bin/voicegod` (per-user) | The orchestrator. Links no TTS library; only the in-process sink CGO (`libasound`, `libjack`, `libsamplerate`). |
| `/usr/libexec/voicego/voicego-engine-espeak-ng` | espeak-ng plugin (`-tags espeak_ng_real`) |
| `/usr/libexec/voicego/voicego-engine-rhvoice` | RHVoice plugin (`-tags rhvoice_real`) |
| `/usr/libexec/voicego/voicego-engine-piper` | piper / VITS plugin (`-tags piper_real`) |
| `/usr/libexec/voicego/voicego-engine-espeak` | classic libespeak plugin (`-tags espeak_real`) |
| `/usr/local/libexec/voicego/voicego-engine-*` | Fallback search path for locally-built engines (SPEC_V2 §4.1) |

Install everything with the one-shot real targets (`make install` builds
`voicegod` with `alsa_real,jack_real` and every engine plugin with its own real
tag, then installs the binaries and engine example configs):

```bash
make install PREFIX=$HOME/.local     # per-user install
# or: sudo make install PREFIX=/usr  # system install
```

Individual targets (`install-engine-<name>`, `install-voicegod`) exist for
partial installs. `PREFIX` defaults to `/usr`; `DESTDIR` is supported for
staged packaging.

`make verify-ldd` asserts the hard invariant: voicegod links zero TTS libs and
only the audio CGO libraries; each engine plugin links only its own TTS
library. The check fails non-zero on a violation and is a prerequisite of
`make gate` (it needs the native dev packages for all engines). Run it after
every build.

### Configuration

| Path | Purpose |
|---|---|
| `/etc/voicego/voicego.toml` or `$XDG_CONFIG_HOME/voicego/voicego.toml` | Root config voicegod parses (the user path is probed first when present, otherwise `/etc/voicego/voicego.toml`; pass `-config` to override). `[server]` / `[transports.*]` / `[ssip.*]` / `[mtls.*]` / `[defaults]` / `[engines]` / `[[include.output]]`. Unknown root keys are rejected. Schema in `docs/CONFIG.md`. |
| `/etc/voicego/engines/<name>.toml` | Per-plugin config. **voicegod NEVER opens these.** The path is handed to the plugin via `VOICEGO_PLUGIN_CONFIG` at spawn (SPEC_V2 §4.6). The plugin parses it itself. |
| `/etc/voicego/outputs/alsa.toml`, `jack2.toml` (etc.) | In-process sink config (FROZEN — `[[include.output]]`). `configs/outputs/` ships both. |
| `/etc/voicego/mtls/` | mTLS material (server cert/key, CA bundle, revoked-serials). Only consulted when a transport sets `mtls_enabled = true`. See `MTLS_SETUP.md` (repo root). |

The sample `configs/voicego.toml.example` is the operator-ready starting
point. For a system install, copy it to `/etc/voicego/voicego.toml`; for the
per-user layout used by `contrib/systemd/voicegod.service`, copy it to
`~/.config/voicego/voicego.toml` and adjust its paths (`/etc/voicego/...` →
`~/.config/voicego/...`, `/usr/libexec/voicego` → `~/.local/libexec/voicego`).

```bash
sudo install -m0755 -d /etc/voicego/engines /etc/voicego/outputs
sudo install -m0644 configs/voicego.toml.example /etc/voicego/voicego.toml
sudo install -m0644 configs/engines/espeak-ng.toml /etc/voicego/engines/espeak-ng.toml
sudo install -m0644 configs/engines/rhvoice.toml /etc/voicego/engines/rhvoice.toml
sudo install -m0644 configs/engines/piper.toml /etc/voicego/engines/piper.toml
sudo install -m0644 configs/engines/espeak.toml /etc/voicego/engines/espeak.toml
sudo install -m0644 configs/outputs/alsa.toml /etc/voicego/outputs/alsa.toml
# optional JACK sink: configs/outputs/jack2.toml
```

Edit each `<name>.toml` to match the host's reality — espeak-ng's data
path on Debian 13 is `/usr/lib/x86_64-linux-gnu/espeak-ng-data` (NOT
`/usr/share/espeak-ng-data`); piper's `models_path` defaults to
`/tmp/sherpapiper` (research location); RHVoice data lives at
`/usr/share/RHVoice` on the non-free packages. See `docs/ENGINES.md` and
`configs/engines/*.toml` for per-host specifics.

Validate before starting (does not bind transports; runs the same schema and
catalog checks as boot):

```bash
voicegod -lint -config /etc/voicego/voicego.toml
```

---

## 2. systemd

voicegod is a Linux a11y component consumed by Orca, which runs in the
user's session. The deployed unit is therefore a **systemd USER service**,
not a system service. The shipped unit
(`contrib/systemd/voicegod.service`) runs the per-user layout, uses only the
v2 flags (`-config`, `-shutdown-grace`, `-lint`), creates `%t/voicego` (0700)
and `~/.local/state/voicego` via `RuntimeDirectory=voicego` /
`StateDirectory=voicego`, and relies on `KillMode=mixed` + `TimeoutStopSec=10`
to reap engine children without any killing by process name:

```ini
[Unit]
Description=VoiceGo SSIP-compatible speech server
Documentation=https://github.com/evgeniynekrasov/voicego
After=pipewire.service wireplumber.service pipewire-pulse.service

[Service]
Type=simple
ExecStart=%h/.local/bin/voicegod -config %h/.config/voicego/voicego.toml
Restart=on-failure
RestartSec=2s
KillMode=mixed
TimeoutStopSec=10
SuccessExitStatus=0

RuntimeDirectory=voicego
RuntimeDirectoryMode=0700
StateDirectory=voicego
StateDirectoryMode=0700

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%S/voicego %t/voicego
PrivateTmp=false
ProtectControlGroups=true
ProtectKernelModules=true
ProtectKernelTunables=true
RestrictRealtime=false

[Install]
WantedBy=default.target
```

No `MemoryMax`/`MemoryHigh` is set by default: engine plugin processes share
the cgroup (piper holds roughly 50 MiB per resident voice model), so a tight
cap can OOM-kill the whole speech stack; add limits after measuring your engine
set. `contrib/systemd/voicegod.service.hardened` is an alternative
restart-reliability profile with minimal sandboxing until the strict profile is
re-verified against go-plugin spawning on the target host.

There is **no socket-activation unit** (`voicegod.socket`) in this tree: the
daemon does not read `LISTEN_FDS`, and systemd-owned socket paths would
conflict with the daemon's own socket housekeeping. Socket activation and
zero-downtime restart are deferred.

The daemon owns socket hygiene: `UnixTransport` takes an exclusive `flock` on
`<socket>.lock` (opened `O_NOFOLLOW`), refuses a non-socket path or a live
listener, removes only a stale (`ECONNREFUSED`) socket after re-checking its
inode, records the bound socket's inode/device, and unlinks on `Close` only if
the path still names that inode. A second instance targeting the same socket
fails loudly instead of unlinking the live one.

Install + enable (per-user):

```bash
make install PREFIX=$HOME/.local
mkdir -p ~/.config/voicego ~/.config/systemd/user
cp configs/voicego.toml.example ~/.config/voicego/voicego.toml   # edit paths for your prefix
cp contrib/systemd/voicegod.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now voicegod.service
```

The unit runs `-config %h/.config/voicego/voicego.toml`; see
`contrib/systemd/README.md` for copying the engine/sink configs and optional
hardened profile.

Logs go to stderr → systemd user journal (there is no `-log` flag or log file):

```bash
journalctl --user -u voicegod -f
```

Point Orca / `spd-say` at voicegod (the sample config uses
`$XDG_RUNTIME_DIR/voicego/voicego.sock`):

```bash
export SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock
```

If voicegod is restarting, stock libspeechd/Python clients can autospawn
upstream speech-dispatcher on this socket path; disable that with
`DisableAutoSpawn` in `~/.config/speech-dispatcher/speechd.conf` or
`SPEECHD_CMD=/bin/false` in the client environment. The in-tree Orca add-on
passes `autospawn=False` itself.

**No per-engine systemd unit.** voicegod spawns the plugin subprocesses
under go-plugin; their lifecycle is owned by voicegod, NOT systemd.
systemd manages voicegod itself; voicegod manages the plugins (spawn,
health, restart, kill — SPEC_V2 §3, §6).

---

## 3. mTLS

If any transport sets `mtls_enabled = true`, voicegod consults the
`[mtls]` block: server cert + key, CA bundle, optional revoked-serials
list with reload interval, min TLS version (default `1.3`), optional
auto-reload-on-change.

Workflow (cert generation, CA bundle, revoked serials, hot reload) is
documented in **`MTLS_SETUP.md`** (repo root). This deployment doc does
not duplicate it.

Typical material layout:

```
/etc/voicego/mtls/
    server.crt
    server.key
    ca-bundle.pem
    revoked-serials.txt    # optional
```

mTLS is opt-in; the default config does not enable it.

---

## 4. Sink choice — ALSA vs JACK

voicegod ships two in-process sinks. The choice depends on the host's
audio stack.

### ALSA (`alsa`) — the compatibility tier

- In the **legacy** in-process model (config without `[engines]`), ALSA is
  REQUIRED (SPEC §9.1) and `config.Validate` enforces it. In a **v2**
  configuration (`[[engines.engine]]` entries) the `[[include.output]]` list
  chooses the sink set, and `[defaults].output_module` must name one of them.
- `device = "default"`. On Debian 13 with `pipewire-alsa`, ALSA `default`
  routes through PipeWire; on the owner's stack it routes through
  `plug → dmix → snd-aloop → alsa_in → jackd`. Operator experience is
  ~50–150 ms latency — fine for the compat tier but NOT inside the SPEC §13
  ≤30 ms p99 budget.
- The ALSA sink resamples each stream from the engine's native rate to the
  device rate with libsamplerate (Variant C).
- **Do NOT target a raw `hw:N,M` device** unless the operator owns it
  exclusively. On the owner's stack `hw:1` is owned by `jackd`
  exclusively; targeting it via ALSA produces silence.

### JACK (`jack2`) — the latency tier

- **Optional**: include `configs/outputs/jack2.toml` via
  `[[include.output]] path = "/etc/voicego/outputs/jack2.toml"` and set
  `[defaults].output_module = "jack2"` (or select it per client with
  `SET OUTPUT_MODULE jack2`).
- Direct `libjack` → `system:playback_*` (the client resolves the actual
  libjack-assigned name with `jack_get_client_name` for port auto-connect).
  The only sink path that hits SPEC §13 ≤30 ms p99.
- The Phase-2 invariants are preserved: process callback in the main
  process (no subprocess jitter), libsamplerate with `src_reset`,
  ringbuffer drain barrier, 0-allocation hot path. JACK server-restart
  recovery is not implemented yet; if jackd restarts, switch to ALSA or
  restart voicegod.

### Sink `max_chunk_frames` default (4.14.2)

Both the ALSA and the JACK sink ship with `max_chunk_frames = 65536`
(frames; mono S16LE engine input). The cap sizes a per-stream working
buffer ONCE at sink Open — the SRC's float input/output + the writer's
S16/float scratch — and is NOT a per-call cost. The per-chunk hot path
checks the cap and returns an error rather than reallocating, so the
larger ceiling adds no steady-state CPU for any engine.

**Why the SDK chunker closes this at the source.** voicego's engine
lineup spans two PCM-emission models:

| Engine | Emission model | Engine-side WritePCM size (16 kHz mono) |
|---|---|---|
| `espeak-ng` / `rhvoice` / `espeak` | Callback-streaming (one inner C callback per ~50 ms of audio) | ~600 samples |
| `piper` | **Per-sentence** (`OfflineTts.GenerateWithCallback` fires once per sentence) | **21000–27000 samples** |

The SDK chunker (`pkg/sdk/engine/chunker.go`) re-frames whatever the
engine pushes into the SPEC_V2 §2.2 target slice (≈ 441 frames @ 22050 Hz
≈ 20 ms) BEFORE any chunk hits the gRPC stream, so every on-the-wire
AudioChunk respects the target regardless of how large the engine's
internal callback buffer is. Phase 4.14.2 closed the previous first-chunk
escape (the chunker's first call used to flush its whole accumulated
buffer, so a 16 kHz piper sentence shipped as one oversized AudioChunk
and tripped the sink's pre-4.14.1 8192-frame cap with `502 INTERNAL` on
40-60% of SPEAKs). With the conforming SDK in this tree the on-the-wire
chunks land at ≤ ~441 frames regardless of engine.

**Why 65536 stays:** the sink ceiling is now **defense-in-depth** — the
backstop for a hypothetical non-conforming engine that bypasses the SDK
chunker. 65536 covers the worst-case per-sentence chunk with margin
without adding per-call cost (the working buffer is allocated once at
Open). Verified end-to-end against the 4.14.2 chunker fix: 20+ piper
SPEAKs through each sink, the deterministic 128-char SHA-512 hex giant
buffer through each sink, zero `502 INTERNAL`.

**Operator overrides:** override `max_chunk_frames` ONLY if you have a
specific reason (e.g. a memory-constrained host where the ~512 KiB of
per-sink scratch matters). The chunker guarantees ≤ ~441 frames on the
wire from any conforming engine, so a non-conforming engine that escapes
the SDK chunker is the only realistic scenario where a different ceiling
matters.

### Rationale (from the audio doc-comments + memory)

> Owner's stack: `jackd` owns `hw:1` exclusively
> (`-dalsa -dhw:1 -r48000 -p1024 -n3`); `snd-aloop` bridges ALSA-only
> clients into JACK via `alsa_in`. JACK sink = the only path that hits
> SPEC §13 ≤30 ms p99; ALSA sink remains valid as compat, not perf.
> ALSA device target is `default` (the ALSA stack converts rate/channels
> via dmix/plug and routes into jackd); never raw `hw:0`.

`docs/MIGRATION.md` and the FROZEN Phase 2 sink behaviours
(JACK/ALSA preserved unchanged from the Phase-2 build) confirm the
sinks did NOT move out of process in v2 — exactly to preserve this RT
timing.

There is no native PipeWire/Pulse sink; on a standard Debian 13 desktop the
ALSA sink reaches PipeWire through `pipewire-alsa`. Avoid PortAudio / SDL.

---

## 5. Supervisor warmup-on-eager (4.13.5)

`rhvoice` (~192 ms) and `piper` (~1.1 s) each pay a cold-load on the
FIRST Synthesize after spawn (rhvoice voice-data lazy-load; piper
OfflineTts onnxruntime open + warmup).

**4.13.5 fix (landed):** the supervisor, immediately after an eager
engine reaches READY, drives one `Synthesize` against it with an empty
voice + the text `"warmup"` and discards the stream. Each plugin's
engine resolves the empty voice to its TOML `default_voice` (verified
in `cmd/voicego-engine-{piper,rhvoice,espeak,espeak-ng}/engine.go`) —
that resolution loads the handle. Subsequent user SPEAKs reuse the
now-warm handle.

The cold-load moves from the first user keypress into the supervisor's
boot cascade. The 4.14 listening session confirms this by ear; the
`internal/plugin/warmup_real_test.go` test confirms it with numbers
(`-tags rhvoice_real,piper_real`).

**Knobs:** none. Warmup is automatic for every `load = "eager"`
engine. It does NOT run for `load = "lazy"` engines (they are cold
by design — they spawn at first SPEAK).

**Failure mode:** a warmup-synth failure WARN-logs and leaves the
engine READY (the user pays the cold-load at first SPEAK, matching
the pre-4.13.5 behaviour). Warmup is an optimisation, not a
correctness invariant.

**Boot-log evidence:** the `engine warmed engine=<name> duration=<dur>`
INFO line per engine. The acceptance runbook (`docs/LISTENING.md §3`)
documents what to expect.

---

## 6. Verifying a deployment

Quick smoke test after install:

```bash
# Validate root config + engine catalogs before starting.
voicegod -lint -config ~/.config/voicego/voicego.toml

# Confirm voicegod runs and writes startup lines (incl. version from build info).
systemctl --user start voicegod
journalctl --user -u voicegod -n 100

# Ask voicegod to speak (stock spd-say takes the address from SPEECHD_ADDRESS).
SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock spd-say 'hello voicego'

# Confirm the linkage invariant (non-zero exit on any violation).
make verify-ldd
```

`make verify-ldd` runs `scripts/verify_ldd.sh` over `voicegod` (built with
the real tags) and each engine plugin and **fails** on any violation. voicegod
must show no `libespeak*`, `librhvoice`, `sherpa`, or `onnxruntime`, and its
audio CGO libs (`libasound`, `libjack`, `libsamplerate`) must be present; each
engine binary must show ONLY its own TTS lib.

---

## 7. Cross-references

| Topic | File |
|---|---|
| Configuration schema | `docs/CONFIG.md` |
| Architecture | `docs/ARCHITECTURE_V2.md` |
| Wire + lifecycle spec | `docs/SPEC_V2.md` |
| Per-engine details | `docs/ENGINES.md` |
| 4.14 listening-acceptance runbook | `docs/LISTENING.md` |
| Migration from Phase 1/2/3 | `docs/MIGRATION.md` |
| Transports (UNIX/TCP/mTLS) | `TRANSPORTS.md` (repo root) |
| mTLS workflow | `MTLS_SETUP.md` (repo root) |
| SSIP verbs | `SSIP_VERBS.md` (repo root) |
| Binary SSIP framing | `BINARY_SSIP.md` (repo root) |
| Sample voicego.toml | `configs/voicego.toml.example` |
| Sample sink configs | `configs/outputs/alsa.toml`, `configs/outputs/jack2.toml` |
| Shipped systemd units | `contrib/systemd/voicegod.service`, `contrib/systemd/voicegod.service.hardened` |
