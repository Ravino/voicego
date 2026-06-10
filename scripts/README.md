# voicego test-harness scripts

These scripts are part of the test harness for voicegod under
`/tmp/user/1000/voicego-test/`. They do **not** ship to production. Their
job is to prevent silent stale-binary regressions during T1/T2/T3-style
acceptance runs.

> Production daemon (`pid` typically owned by user systemd at
> `~/.local/bin/voicegod`) is **never** touched by anything in this
> directory. `start_test_daemon.sh` refuses to operate on prod paths or on
> the bare process name `voicegod`.

## `test_harness_guard.sh`

**Purpose.** Assert the in-memory image of a running PID matches the
on-disk binary it was supposedly launched from. Catches the v11 gremlin
where a stale test daemon survives a rebuild and validates the wrong code
(running `md5=9c5c87…` while disk says `6b7d75…`).

**How.** `md5sum /proc/<pid>/exe` (the kernel image) vs `md5sum <disk>`.
Exits **99** on mismatch — a load-bearing code the harness wrapper checks
for and propagates.

**Two modes.**

```bash
# 1) single-PID mode — back-compat, used directly on voicegod itself.
scripts/test_harness_guard.sh <pid> <disk_binary_path>

# 2) all-children mode — walks every child of <parent_pid>, looks each
#    one up by /proc/<child>/exe basename in <libexec_dir>, and verifies.
scripts/test_harness_guard.sh --all-children <parent_pid> <libexec_dir>

# exit 0  → FRESH
# exit 99 → STALE (abort the run, do not record numbers)
# exit 2  → bad invocation / PID gone / dir unreadable
```

**The substring caveat (W3 / v13).** Earlier ad-hoc invocations resolved
plugin child PIDs with `pgrep -f voicego-engine-espeak`. The `-f` flag
matches against the full command line as a regex *substring*, so it
returns BOTH `voicego-engine-espeak` AND `voicego-engine-espeak-ng`
pids — and v13 mis-attributed espeak-ng's running md5 to espeak's disk
binary, raising a false `STALE` alert.

`--all-children` mode is immune to this by construction:
- enumerate children with `pgrep -P <parent>` (PID-of-parent, not regex);
- for each child, read `/proc/<child>/exe` — kernel-authoritative;
- extract the basename via bash `${var##*/}` — pure string slice, not
  regex, no prefix/substring ambiguity;
- look up `<libexec_dir>/<basename>` on disk — exact filename match;
- md5sum both sides.

The matcher never sees a substring relationship between `espeak` and
`espeak-ng`; they are simply different basenames.

**When.** Before *every* verify run, on:
- the test voicegod PID against the test install path (single-PID mode)
- every plugin child via `--all-children` against the libexec dir

The wrapper `start_test_daemon.sh` calls both automatically; in ad-hoc
sessions, run them yourself before believing any latency/PCM number.

## `test_guard_regression.sh`

Self-contained regression for the substring trap above. Spawns two fake
plugin processes named `voicego-engine-espeak` and `voicego-engine-espeak-ng`
in a tmpdir, runs `--all-children`, and asserts both are reported FRESH
against their own md5 (no cross-attribution). Then poisons the espeak-ng
disk binary and asserts the guard exits 99 for espeak-ng *only*, leaving
espeak still FRESH.

```bash
scripts/test_guard_regression.sh
# exit 0 → both cases pass
```

## `composition_verify.sh`

**Purpose.** Static-marker scan over the 5 shipped binaries (voicegod plus
the four `voicego-engine-*` plugin daemons) to assert that EVERY accumulated
fix-round symbol/string is still present. Catches the "silently dropped
during rebuild" failure mode that a behavioural test would only flag after
hours of integration runs.

**Markers covered (35 probes / 28 OR-grouped slots).**
- voicegod: pprof handlers, dispatcher cancel path, engine gate, catalogue
  indexer, sink serveCancel, **L1** SSML-bypass-for-CHAR
  (`enqueueSpeakOpts`), **S2** writer-priority lane
  (`priorityCritical`/`criticalDropped`), **S6** stale-cancel drain
  (`clearCancel`).
- espeak-ng: SIGUSR2 dump, P1 backend cancel, P2 `lastVoiceLoaded`, V1
  dialect bridge (`voicego_ng_set_voice_by_language`), setup-cancel
  (`pendingCmds`/`cancelCh`), producer-abort log line.
- espeak (vanilla) and rhvoice: SIGUSR2 dump, R1 backend cancel, setup-cancel,
  producer-abort.
- piper: SIGUSR2 dump, `sanitizeForPiper`, `preloadVoices`, R3
  `warnSuboptimalConfig`, `ErrSuperseded`, R3 WARN format
  (`voice_lru_cap` + `num_threads`).

**Algorithm.** For each marker, try `go tool nm` first; if no symbol hit,
fall back to a rodata scan via `strings`. A marker PASSES if EITHER probe
hits. This survives inlining/dead-code elimination as long as either the
symbol or the format-string is retained.

**Usage.**

```bash
scripts/composition_verify.sh <bin_dir> <libexec_dir>
# exit 0 → every marker PASS
# exit 1 → one or more markers missing (a fix didn't survive the rebuild)
# exit 2 → bad invocation / unreadable binary
```

Example, against the owner's install:

```bash
scripts/composition_verify.sh \
    ~/.local/bin \
    ~/.local/libexec/voicego
```

Lives in `scripts/` (not `/tmp`) so it survives reboots and ships with the
repo for future rebuild-acceptance runs.

> Implementation note: `set -uo pipefail` is intentionally avoided —
> `grep -q` exits 0 on first match, SIGPIPE-ing the upstream `go tool nm`,
> which then under `pipefail` would falsely propagate as pipeline failure.
> Only `set -u` is enabled.

## `start_test_daemon.sh`

**Purpose.** Single-entrypoint wrapped startup for a test daemon. Kills
the named old process, removes the socket, copies LATEST disk binaries
into the test install paths, launches via a caller-supplied launcher
script, waits for the socket, then runs `test_harness_guard.sh` on the
daemon PID *and every plugin child PID*. Exits 99 on any staleness.

**Refuses** to run if `--install-bin` resolves to a production path
(`~/.local/bin/voicegod`, `/usr/local/bin/voicegod`, `/usr/bin/voicegod`)
or if `--procname` is `voicegod` (which would match production).

**Invoke (T1 example).**

```bash
scripts/start_test_daemon.sh \
  --procname vgod-t1bin \
  --socket /tmp/user/1000/voicego-test/voicego-t1.sock \
  --src-bin /home/evgeniynekrasov/code/a11y-stack/voicego/voicegod \
  --install-bin /tmp/user/1000/voicego-test/vgod-t1bin \
  --src-libexec /home/evgeniynekrasov/code/a11y-stack/voicego \
  --libexec /tmp/user/1000/voicego-test-libexec \
  --launcher /tmp/user/1000/voicego-test/launch-t1.sh \
  --engines piper,espeak-ng
```

**Output.** On success the last stdout line is the daemon PID — callers
can capture it.

## `test-daemon-aloop.toml.example`

**Purpose.** Durable, commented template for a TEST voicegod daemon that
routes audio into **snd-aloop** so a PCM listener (`arecord`) can capture
and analyse it. Copy to `/tmp/user/1000/voicego-test/` and edit the socket
path / loopback subdev before a run.

**The gremlin it documents.** Multiple acceptance runs (v19 Front A most
recently) wasted a full storm capturing pure silence because the daemon's
sink was not real. There are TWO independent causes, BOTH invisible to the
md5 staleness guard:

1. **Build-tag stub.** Real vs stub ALSA is selected at COMPILE time by the
   `alsa_real` build tag (`backend_alsa.go` vs `backend_stub.go`). A binary
   built without `alsa_real` emits silent stub output regardless of `device`.
2. **Config — no/broken sink.** `[[include.output]]` supports ONLY a `path`
   key (`internal/config/types.go` `IncludeEntry{Path}` — there is no inline
   form). A missing/empty/typo'd sidecar yields an empty output set or a sink
   that fails `parseExtra` (`ErrDeviceMissing`). Crucially, `config.Validate`
   only checks that `defaults.output_module` and the SPEC §9.1 always-loaded
   "alsa" key resolve in the compile-time **registry** (`init()` always
   registers "alsa") — it does NOT open the device. The real
   `snd_pcm_open` happens lazily at first SPEAK, and an open failure does not
   abort startup. So a daemon with a broken sink validates clean, accepts
   SPEAKs, and emits nothing.

The template inlines the required sidecar content as a comment and points the
include `path` at it. It deliberately makes ALSA the default `output_module`
(production defaults `jack2`) and omits the jack2 include — this is an
ALSA-only snd-aloop capture run.

**snd-aloop pairing.** `DEV=0` (playback) ⇄ `DEV=1` (capture) on a matching
`SUBDEV`. The daemon writes `plughw:CARD=Loopback,DEV=0,SUBDEV=5`; `arecord`
reads `plughw:CARD=Loopback,DEV=1,SUBDEV=5`. Production owns some subdevs —
pick a free pair.

## `assert_real_sink.sh`

**Purpose.** The guard the md5 check cannot provide: prove at runtime that the
daemon opened a **real** audio backend and that audio actually reaches the
snd-aloop capture subdevice. Run it AFTER the staleness guard and BEFORE any
storm. A fresh-but-stub binary, or a daemon whose sole sink failed to open,
passes the md5 guard but FAILS this one.

**Ultimate proof (default).** SPEAK a phrase over raw SSIP while `arecord`
captures the matching capture subdev, then assert captured int16 `RMS` exceeds
a floor (default 500; silence is ~0–5). The SSIP exchange is minimal and
self-contained (a python3 AF_UNIX one-liner — no `voicego_orca` import): it
sends `SPEAK`, waits for the `230 OK RECEIVING DATA` go-ahead, ships the text
+ `.` terminator. Pure-silence capture → exit 99.

**Fast structural pre-check (`--check-fds`).** Inspect `/proc/<pid>/fd` for an
open `/dev/snd/*` handle. The real backend holds one for the sink's lifetime;
the stub never touches `/dev/snd`. Absence is a definitive negative; presence
is necessary but the RMS capture is the positive proof. `--pid` also enables
this as a non-fatal pre-flight in the default mode.

**Sidecar emitter.** `--emit-sidecar PATH` writes the canonical ALSA aloop
sidecar TOML (kept in lockstep with the `.toml.example` comment) so the run
cannot drift from a hand-edited sidecar.

```bash
# strongest check (default): SPEAK + capture + RMS assert
scripts/assert_real_sink.sh \
  --socket /tmp/user/1000/voicego-test/voicego.sock \
  --capture-dev plughw:CARD=Loopback,DEV=1,SUBDEV=5 \
  --pid <test_daemon_pid> \
  --log /tmp/user/1000/voicego-test/daemon.log

# fast structural only
scripts/assert_real_sink.sh --check-fds --pid <test_daemon_pid>

# write the sidecar the .toml.example expects
scripts/assert_real_sink.sh --emit-sidecar /tmp/user/1000/voicego-test/alsa-aloop-sub5.toml

# exit 0  → PASS (real sink, audible PCM)
# exit 99 → FAIL (stub / silent / no sink) — DO NOT record storm numbers
# exit 2  → bad invocation / daemon unreachable
```

Lives in `scripts/` (survives reboot) so future capture runs cannot repeat the
silent-capture waste.
