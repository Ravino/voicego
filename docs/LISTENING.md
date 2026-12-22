# Listening playbook — voicego v2 4.14 acceptance

The 4.14 listening session runbook. Build, drive voicegod from an SSIP
client, listen through each (engine × sink × scenario), sign off.

Not a replacement for `docs/DEPLOYMENT.md` (production install) — this
is the acceptance runbook.

> **v2.3 note:** the native in-process `pipewire` sink now exists
> (`configs/outputs/pipewire.toml`, `pipewire_real` build tag). This runbook's
> `alsa-pipewire.toml` path remains valid; for the native sink add
> `pipewire_real` to the daemon build (PipeWire 0.3 headers required at build
> time; `libpipewire-0.3.so.0` is dlopened) and configure `output_module =
> "pipewire"` or `"auto"` as described in `docs/CONFIG.md`.

---

## 0. Pre-flight

Audio stack preconditions — two host layouts are relevant:

- **Current desktop (GNOME + PipeWire 1.4.2 + WirePlumber 0.5.8, verified
  2026-12-19):** PipeWire owns the audio graph. `~/.asoundrc` pins ALSA
  `pcm.!default` playback to `plug:internal_duplex` (built-in speakers), while
  speech-dispatcher (`AudioOutputMethod pulse`) and desktop apps follow the
  WirePlumber default sink (headphones/HDMI/Bluetooth). ALSA `default` is
  therefore NOT the desktop default sink; the `pipewire` PCM from
  `/etc/alsa/conf.d/50-pipewire.conf` is. Use
  `configs/outputs/alsa-pipewire.toml` (`device = "pipewire"`) to listen
  where the desktop plays.
- **Legacy JACK stack (verified 2026-05-24):** `jackd` owns `hw:1` exclusively
  (`-dalsa -dhw:1 -r48000 -p1024 -n3`); ALSA `default` routes through
  `dmix → snd-aloop → alsa_in → jackd`. Do NOT point the ALSA sink at `hw:1`
  raw — rationale in `cmd/voicego-engine-piper/doc.go`.

`pipewire-jack` is not installed on this host (JACK2 only), so the `jack2`
sink talks to `jackd`, not PipeWire.

```bash
wpctl status                                 # '*' marks the default sink
echo "$XDG_RUNTIME_DIR/pipewire-0"           # PipeWire session socket for the daemon env
pgrep -a jackd || echo 'jackd NOT running — the JACK sink will fail'
echo "$XDG_RUNTIME_DIR/voicego"               # socket dir (expect /run/user/1000/voicego)
make verify-ldd                               # fails on any linkage violation
```

---

## 1. Build & install

The 4.14 fix was supervisor-only (warmup-synth on eager spawn); the engine
plugins have since received Sprint 0 native fixes (callback EOS handling,
classic error mapping), so rebuild all binaries from the current tree. Builds
require Go 1.26+ (`go.mod` pins `toolchain go1.26.12`).

The core release engine is espeak-ng; classic espeak, RHVoice and piper are
optional out-of-core plugins installed per user (no root, XDG paths only; see
[`docs/INSTALL.md`](INSTALL.md) §5). Classic espeak's release path is the
signed v2.7 plugin bundle installed with `voicego plugin install` (seeded
config plus managed `engines.d/` drop-in); the legacy `build_bundle.py` +
`install-linux.sh` path remains available for classic espeak, RHVoice and
piper. Run the full four-engine acceptance only after installing all three
optional plugins; otherwise drop their stanzas/tests.

```bash
cd voicego/
mkdir -p build

# Core: daemon + espeak-ng with real backends. A system install matches the
# /etc/voicego + /usr/libexec/voicego paths used below:
sudo make install PREFIX=/usr
# For this runbook's build/voicegod invocation:
go build -tags alsa_real,jack_real,pipewire_real -o build/voicegod ./cmd/voicegod

# Optional out-of-core classic espeak, per user (legacy bundle installer;
# the signed v2.7 release path is `voicego plugin install`, see INSTALL.md §5):
python3 cmd/voicego-engine-espeak/build_bundle.py \
  --out build/espeak-bundle --force
bash cmd/voicego-engine-espeak/install-linux.sh \
  --bundle build/espeak-bundle \
  --data-path "/usr/lib/$(gcc -print-multiarch 2>/dev/null || echo x86_64-linux-gnu)"
python3 cmd/voicego-engine-rhvoice/build_bundle.py \
  --out build/rhvoice-bundle --force
bash cmd/voicego-engine-rhvoice/install-linux.sh \
  --bundle build/rhvoice-bundle --data-path /usr/share/RHVoice
python3 cmd/voicego-engine-piper/build_bundle.py \
  --out build/piper-bundle --force
bash cmd/voicego-engine-piper/install-linux.sh \
  --bundle build/piper-bundle --models-dir "$HOME/.local/share/voicego/models"
```

The optional installers write plugins to
`${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/`, generate engine configs
under `${XDG_CONFIG_HOME:-~/.config}/voicego/engines/`, and append enabled
stanzas to the user `voicego.toml`; they never start/stop services.
`[engines].plugin_dir`, when set, is prepended to the default search path, so
optional per-user plugins are found in addition to the configured core
directory.

Production install paths: see `docs/DEPLOYMENT.md §1`.

**Required model + voice data on this host:**

- espeak-ng data: `/usr/lib/x86_64-linux-gnu/espeak-ng-data` (Debian `libespeak-ng1`).
- classic espeak data: `/usr/lib/x86_64-linux-gnu` (Debian `libespeak1`; the parent of `espeak-data`).
- RHVoice data: `/usr/share/RHVoice`, with `librhvoice5` plus a voice package
  such as `rhvoice-russian` or `rhvoice-english` (Debian non-free / Ubuntu
  multiverse). Voice names are case-sensitive.
- piper VITS models: one subdirectory per voice (e.g.
  `vits-piper-en_US-amy-low/`) under the configured `models_path`; the piper
  installer defaults to `$HOME/.local/share/voicego/models` (see its
  `--models-dir`), and models are user-supplied from sherpa-onnx releases.

Core per-plugin TOML template: `configs/release/engines/espeak-ng.toml`
(source tree: `configs/engines/`), installed to
`/etc/voicego/engines/espeak-ng.toml` along with core metadata at
`/usr/share/voicego/engines/espeak-ng/plugin.json`; the release build also
ships the `voicego` CLI and `examples/engines.d/espeak.toml`. Classic espeak's
template is `configs/engines/espeak.toml`; `voicego plugin install` seeds
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/espeak.toml` and writes a
managed `engines.d/espeak.toml` drop-in, while the legacy installer generates
the user config. Optional classic espeak/RHVoice/piper legacy configs are
generated by their installers under
`${XDG_CONFIG_HOME:-~/.config}/voicego/engines/<name>.toml`; do not copy the
source templates over them unless you adjust `models_path`/`data_path`.

---

## 2. voicegod configs for the session

Two configs: one routes through **ALSA** (SPEC §9.1 compat tier), one
through **JACK** (latency tier on this box). The engines block is identical
and contains the core eager engine (`espeak-ng`) so the warmup runs at boot.
Base: `configs/voicego.toml.example`; the two below differ only in the
`output_module` default and the `[[include.output]]` list. Classic espeak,
RHVoice and piper are optional out-of-core plugins: classic espeak installs
via `voicego plugin install` (managed `~/.config/voicego/engines.d/espeak.toml`
drop-in plus seeded `~/.config/voicego/engines/espeak.toml` and, since it is
eager in the drop-in, needs no root stanza), while the legacy installers
generate `~/.config/voicego/engines/<name>.toml` and append enabled stanzas to
the user `voicego.toml`; add those stanzas for the four-engine acceptance only
after installing all three plugins, otherwise run the core engine alone. For a
per-user install, map `/etc/voicego` to `~/.config/voicego`,
`/usr/libexec/voicego` to `~/.local/libexec/voicego` (core),
`/usr/share/voicego` to `~/.local/share/voicego` (core metadata), and use the
installer-generated optional configs under `~/.config/voicego/engines/`;
optional plugins are found in `~/.local/share/voicego/plugins/`.

### `voicegod-listen-alsa.toml`

```toml
[server]
log_level  = "info"
queue_size = 64

[transports.unix]
enabled = true
path    = "$XDG_RUNTIME_DIR/voicego/voicego.sock"

[defaults]
engine        = "espeak-ng"
language      = "en"
voice         = "default"
output_module = "alsa"

[defaults.params]
rate = 0; pitch = 0; volume = 0

[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name = "espeak-ng"; enabled = true; load = "eager"          # warmup runs at boot
config = "/etc/voicego/engines/espeak-ng.toml"

# Optional out-of-core plugins only: append the stanzas added to your user
# voicego.toml by the classic espeak/rhvoice/piper installers (config paths
# under ~/.config/voicego/engines/). Omit them for a core-only run.

[[include.output]]
path = "/etc/voicego/outputs/alsa.toml"
```

### `voicegod-listen-alsa-pipewire.toml`

Same as `voicegod-listen-alsa.toml` except the include points at the
desktop-PipeWire variant:

```toml
[[include.output]]
path = "/etc/voicego/outputs/alsa-pipewire.toml"
```

Keep `[defaults] output_module = "alsa"`. `alsa.toml` and
`alsa-pipewire.toml` both register the sink name `alsa`; include exactly one
in a root config. `device = "pipewire"` follows the WirePlumber default sink.

### `voicegod-listen-jack.toml`

Same as above but with `[defaults] output_module = "jack2"` and
`[[include.output]] path = "/etc/voicego/outputs/jack2.toml"` (the JACK
sink registers as `jack2` — see `plugins/output/jack2/jack2.go`).

### Desktop PipeWire selection and checks

- Select the sink with `wpctl set-default <ID>` (`wpctl status` lists node
  IDs and marks the default with `*`) or `pavucontrol` (Output Devices ->
  default; Playback -> move the stream). Voicego opens the PCM at startup
  prewarm or first SPEAK; a default-sink change made later may not move an
  already-open stream — move it in pavucontrol or restart the test daemon.
- Confirm the sink path in the daemon log line `alsa backend opened`: expect
  `device=pipewire`, `used_plug_fallback=false`, and the achieved
  `period_frames`/`buffer_frames` (verified host: 220/660 frames = 10/30 ms at
  22050 Hz).
- Distinguish PipeWire from direct kernel ALSA via file descriptors:
  `ls -l /proc/<voicegod-pid>/fd | grep /dev/snd` and
  `lsof -p <voicegod-pid> | grep -E 'pipewire-memfd|/dev/snd'`. A
  `/dev/snd/pcmC*D*` fd means the PCM opened a kernel device directly (for
  example `device=default` pinned by `~/.asoundrc` to internal speakers); the
  PipeWire path has no `/dev/snd` fds and connects a Unix socket to
  `pipewire-0` with `pipewire-memfd` buffers for the stream. While speaking,
  the stream also appears in `wpctl status` / `pavucontrol` Playback.
- If `snd_pcm_open(pipewire)` fails, check `dpkg -l pipewire-alsa`,
  `/etc/alsa/conf.d/50-pipewire.conf`, and that the daemon sees the session's
  `$XDG_RUNTIME_DIR`.
- v2.3 adds the native in-process `pipewire` sink (`configs/outputs/pipewire.toml`,
  `pipewire_real` build tag) alongside `alsa`, `jack2` and `null`; there is
  still no native Pulse sink, and speech-dispatcher's `AudioOutputMethod pulse`
  is ignored. JACK under PipeWire (`pipewire-jack`) is absent/untested on this
  host; direct JACK2 on `jackd` is the legacy path. See `docs/DEPLOYMENT.md` §4.

Full schema: `docs/CONFIG.md`.

---

## 3. Start voicegod, watch the warmup log

```bash
build/voicegod -lint -config voicegod-listen-alsa.toml
build/voicegod -config voicegod-listen-alsa.toml
```

To address this instance safely in §6 (crash simulation, restart), record its
PID when starting it and keep its stderr in a log file; never look it up by
process name:

```bash
VOICEGOD_LOG="$XDG_RUNTIME_DIR/voicegod-listen.log"
build/voicegod -config voicegod-listen-alsa.toml 2>"$VOICEGOD_LOG" &
echo $! > "$XDG_RUNTIME_DIR/voicegod-listen.pid"
# optional, in another terminal: tail -f "$VOICEGOD_LOG"
```

Verify the recorded PID really is your binary before signalling it
(`readlink "/proc/$(cat "$XDG_RUNTIME_DIR/voicegod-listen.pid")/exe"` should
end in `.../build/voicegod`). Stop it only with `kill -TERM` on that PID.

The daemon holds an exclusive `flock` on `<socket>.lock` (opened `O_NOFOLLOW`),
refuses to start a second instance on the same socket, and removes only a stale
(`ECONNREFUSED`) socket left by a crashed run after re-checking its inode; a
non-socket path is never deleted. On exit it unlinks only the socket inode it
actually bound. If an earlier listening daemon is still running, stop it
normally (SIGTERM to its recorded PID) so it unlinks its own socket before
starting the next config.

Per-engine boot lines on stderr — the 4.14 fix at work:

```
INFO msg="engine ready"  engine=espeak-ng voices=N
INFO msg="engine warmed" engine=espeak-ng duration=...
INFO msg="engine ready"  engine=rhvoice  voices=N          # optional plugin
INFO msg="engine warmed" engine=rhvoice  duration=~140ms   # cold-load moved to boot
INFO msg="engine ready"  engine=piper    voices=N          # optional plugin
INFO msg="engine warmed" engine=piper    duration=~1.1s    # cold-load moved to boot
INFO msg="engine ready"  engine=espeak   voices=N
INFO msg="engine warmed" engine=espeak   duration=...
```

Missing warmup line on an eager engine = warmup failed (a WARN log
will say why). The engine still serves, just paying the cold-load on
first user SPEAK. That's recoverable, not a hard fail.

For the JACK sink, stop that voicegod with `kill -TERM` on the PID you recorded
and start the JACK config (never stop or signal processes by name).

---

## 4. SSIP client — the one-liner

Tests that name `rhvoice` or `piper` require those optional out-of-core
plugins (and piper models) to be installed; skip or substitute a core engine
otherwise. `cmd/sttest` does not exist in-tree. Drive voicegod from this Python
one-liner. Save as `~/listen.py`:

```python
#!/usr/bin/env python3
# Minimal SSIP client for the 4.14 listening session.
# Usage: listen.py CMD... | listen.py speak ENGINE TEXT...
import os, socket, sys

sock_path = os.path.join(os.environ['XDG_RUNTIME_DIR'], 'voicego', 'voicego.sock')
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM); s.connect(sock_path)
f = s.makefile('rwb', buffering=0)

def send(cmd):
    f.write((cmd + '\r\n').encode())
    while True:
        line = f.readline().decode('ascii', errors='replace').rstrip('\r\n')
        print(f'<< {line}')
        if len(line) >= 4 and line[3] == ' ':
            return line

def speak(engine, text):
    send('HELLO')
    send(f'SET SELF OUTPUT_MODULE {engine}')
    send('SET SELF LANGUAGE en')
    send('SET SELF VOICE default')
    send('SPEAK')
    f.write(text.encode() + b'\r\n.\r\n')         # dot-terminated data block
    while True:
        line = f.readline().decode('ascii', errors='replace').rstrip('\r\n')
        print(f'<< {line}')
        if line.startswith('225 '):
            return

if sys.argv[1] == 'speak':
    speak(sys.argv[2], ' '.join(sys.argv[3:]))
else:
    for cmd in sys.argv[1:]:
        send(cmd)
```

`chmod +x ~/listen.py`. Sanity probes (no audio):

```bash
~/listen.py 'HELLO'                        # 200 OK HELLO
~/listen.py 'X-ENGINES'                    # 282 reply
~/listen.py 'X-LANGUAGES espeak-ng'         # 283 reply
~/listen.py 'X-VOICES rhvoice ru'          # 284 reply
~/listen.py 'LIST OUTPUT_MODULES'          # 250 reply
```

Speak probes (DO emit audio):

```bash
~/listen.py speak espeak-ng 'Document loaded.'
~/listen.py speak rhvoice  'Документ загружен.'
~/listen.py speak piper    'Document loaded.'
~/listen.py speak espeak   'Document loaded.'
```

`spd-say` for quick spot checks:

```bash
SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock spd-say -o piper 'Document loaded'
```

---

## 5. Listening checklist — per (engine × sink × scenario)

The owner's ear is the oracle; record each cell in §8.

**A — Short utterance.** `~/listen.py speak <engine> 'Document loaded.'`
Expect: instant onset, clean cut at end (no click).

**B — Long utterance.**
```bash
~/listen.py speak <engine> 'The quick brown fox jumps over the lazy dog. Sphinx of black quartz, judge my vow. Pack my box with five dozen liquor jugs. How vexingly quick daft zebras jump.'
```
Expect: continuous, no gaps. For piper specifically, audio MUST start
well before full inference (per-sentence streaming); a long silence at
the front = streaming gating regressed.

**C — Param extremes.** Sweep rate / pitch / volume through −100 / 0 / +100:
```bash
~/listen.py 'HELLO' 'SET SELF OUTPUT_MODULE <engine>' 'SET SELF RATE -100'
~/listen.py speak <engine> 'Slow rate.'
# repeat for +100, then RATE 0; then PITCH -100/+100/0; then VOLUME -100/+100.
```
Expect: clean playback at every edge. piper warn-once about
pitch/volume not being supported by VITS = expected.

**D — Sequential 5 utterances.**
```bash
for i in 1 2 3 4 5; do ~/listen.py speak <engine> "Sequential $i."; done
```
Expect: no degradation, no growing latency, no clicks. (Sequential speech on
one client; the per-module Output Arbiter owns the sink handle and serialises
cross-engine speech through per-utterance leases — ADR-0001.)

**E — Engine switch mid-session.**
```bash
~/listen.py speak espeak-ng 'First.'
~/listen.py speak piper    'Second.'
~/listen.py speak rhvoice  'Third.'
~/listen.py speak espeak   'Fourth.'
~/listen.py speak espeak-ng 'Back to first.'
```
Expect: each switch silent + immediate, no crash, no hang.

**F — Cancel-then-speak.**
```bash
~/listen.py speak <engine> 'This is a very long utterance that should be cut off. It keeps going. And going. And going.' &
sleep 0.4
~/listen.py speak <engine> 'New utterance, interrupting.'
wait
```
Expect: first cuts within ~100ms of the second's SPEAK landing; second
plays cleanly.

**G — Safe PAUSE/RESUME (real in v2.2, ADR-0008).** Run only against the
listening `voicegod` from §3 (verify its recorded PID is `build/voicegod`
before starting; never signal the production service, never stop anything by
process name). This script subscribes `pause`/`resume`/`cancel`/`end` per
message and drives a long utterance:

```bash
cat > ~/listen_pause.py <<'PY'
#!/usr/bin/env python3
import os, socket, sys, threading, time
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect(os.path.join(os.environ['XDG_RUNTIME_DIR'], 'voicego', 'voicego.sock'))
f = s.makefile('rwb', buffering=0)
def reader():
    for raw in iter(f.readline, b''):
        print('<<', raw.decode('ascii', 'replace').rstrip(), flush=True)
threading.Thread(target=reader, daemon=True).start()
def send(cmd): f.write((cmd + '\r\n').encode())
send('HELLO')
send('SET self NOTIFICATION pause on');  send('SET self NOTIFICATION resume on')
send('SET self NOTIFICATION cancel on'); send('SET self NOTIFICATION end on')
send('SET self OUTPUT_MODULE ' + sys.argv[1])
send('SPEAK')
f.write(b'This is a long utterance for the pause and resume check. It keeps going. And going. And going.\r\n.\r\n')
time.sleep(0.6); send('PAUSE self')
time.sleep(0.8); send('RESUME self')
time.sleep(2.5); send('QUIT')
PY
chmod +x ~/listen_pause.py
~/listen_pause.py espeak-ng   # repeat for the other engines
```

Expect: after `211 OK PAUSED` audio goes silent promptly and `704 PAUSED`
arrives (prefix lines carry the message/client ids); after `212 OK RESUMED`
audio continues from the pause position (not from the beginning), `705
RESUMED` arrives, and the utterance ends with `702 END`. No underrun counter
delta while paused. Also check:
- `STOP self` while paused: active utterance ends with `703 CANCELED`, no
  `705`, and the next queued/sent SPEAK starts (STOP clears the pause gate).
- `CANCEL self` while paused: active and queued end `703`, gate cleared, next
  SPEAK starts on a fresh worker.
- Lease-hold (known limitation): with **two terminals**, pause client A
  mid-utterance and start a client B SPEAK on the same output module; B's audio
  waits until A resumes, is stopped, or is preempted by a higher priority
  (`IMPORTANT` may cancel A with `703` after `704`, no `705`). This differs
  from upstream speech-dispatcher and is documented in
  [`WIRE_DIVERGENCES.md`](WIRE_DIVERGENCES.md) §3.
- Notifications default off: without `SET self NOTIFICATION pause on` /
  `resume on`, no `704`/`705` is emitted (only the `211`/`212` replies and
  audio pause/resume).

**H — F32LE / prewarm format check (synthetic, no-audible).** All shipped
engines currently advertise `default_format = PCM_S16LE`, so use the stub
engine configured for F32LE in an **isolated test daemon** under
`/tmp/user/1000/voicego-test/` (own socket/pid, `null` sink; never the
production paths):

```bash
mkdir -p /tmp/user/1000/voicego-test/f32le
go build -o /tmp/user/1000/voicego-test/f32le/voicego-engine-stub ./cmd/voicego-engine-stub
cat > /tmp/user/1000/voicego-test/f32le/stub.toml <<'TOML'
mode = "silence"
format = "f32le"
sample_rate = 22050
TOML
# Add an enabled engine "stub" with load="eager", config=.../stub.toml,
# plugin_dir=/tmp/user/1000/voicego-test/f32le and output_module="null"
# to a test root config; then start the test daemon and send one SPEAK.
```

Expect: startup sink prewarm opens at the default engine's F32LE format (mono)
without an `ErrFormatMismatch`/PCM violation, the SPEAK emits normal `701`/
`702` events and completes silently (stub is silence), and logs contain no
post-admission `703`/`502` failure or validation error. A failed F32LE check
surfaces as a post-admission failure (`703` on text, id-carrying `502` on
binary framing) or a sink format error in the log. For an audible check you
need an engine that actually advertises/emits F32LE; the shipped real engines
do not, so their audible acceptance remains S16LE.

---

## 6. Crash simulation

Never kill processes by name (`pkill`, `killall`, `pgrep -f ... | xargs kill`):
a production `voicegod` or production engine plugins may be running. Address
only the listening `voicegod` you started in §3 and its verified engine
children.

Run the setup below in one shell and keep using that shell. It resolves the
recorded PID, verifies it is your `build/voicegod`, and defines helpers that
find and crash only the piper engine child of that exact PID (this requires
the optional piper plugin to be installed and enabled; alternatively adapt the
helper's binary name to a core engine plugin):

```bash
VOICEGOD_PID=$(cat "$XDG_RUNTIME_DIR/voicegod-listen.pid")
VOICEGOD_LOG="$XDG_RUNTIME_DIR/voicegod-listen.log"
ps -o pid,comm,args -p "$VOICEGOD_PID"
readlink "/proc/$VOICEGOD_PID/exe"    # expect .../build/voicegod

piper_child_pid() {
  local pid exe
  for pid in $(pgrep -P "$VOICEGOD_PID"); do
    exe=$(readlink "/proc/$pid/exe" 2>/dev/null) || continue
    if [ "${exe##*/}" = "voicego-engine-piper" ]; then
      echo "$pid"
      return 0
    fi
  done
  return 1
}

crash_piper() {
  local pid exe
  pid=$(piper_child_pid) || { echo "no piper child under $VOICEGOD_PID" >&2; return 1; }
  exe=$(readlink "/proc/$pid/exe")
  case "${exe##*/}" in
    voicego-engine-piper) kill -9 "$pid" ;;
    *) echo "refusing to kill $pid: $exe" >&2; return 1 ;;
  esac
}

# Count completed respawns for piper in the daemon log (the supervisor logs
# msg="engine restarted and ready" engine=piper attempt=N after each handshake).
piper_ready_count() {
  grep -c 'msg="engine restarted and ready" engine=piper' "$VOICEGOD_LOG" 2>/dev/null || true
}

# Wait up to 45 s (max 16 s backoff + handshake) for a respawn newer than $1.
wait_piper_ready_after() {
  local before="$1" deadline=$((SECONDS + 45)) now
  while [ "$SECONDS" -lt "$deadline" ]; do
    now=$(piper_ready_count)
    if [ "${now:-0}" -gt "$before" ]; then return 0; fi
    sleep 0.2
  done
  return 1
}
```

`readlink "/proc/$(piper_child_pid)/exe"` should show the
`voicego-engine-piper` binary from the `plugin_dir` you configured. The crash
simulation deliberately uses SIGKILL on that verified child PID only;
stopping the daemon itself always uses `kill -TERM "$VOICEGOD_PID"` (never by
process name).

Both crash scenarios below consume the per-engine restart budget (reset only
after the engine stays READY for 60 s, or by restarting voicegod). Run them
from a fresh instance, or wait 60 s in READY between scenarios, so the
expected attempt counts hold.

**Single crash → post-admission failure → restart → next clean.**
```bash
before=$(piper_ready_count)
~/listen.py speak piper 'A sentence to interrupt with a crash.' &
sleep 0.05
crash_piper
wait
wait_piper_ready_after "$before"   # 1 s backoff + handshake (piper ~1 s)
~/listen.py speak piper 'After the crash, it should restart.'
```
Expect: the SPEAK is admitted with `225-<id>` / `225 OK MESSAGE QUEUED`; the
interrupted utterance then ends with a post-admission failure (SPEC §1.6, §6):
a terminal `703 CANCELED` event on a text session, or an id-carrying `502 ERR
INTERNAL` reply on binary framing (the cause is in the voicegod log). Note the
`~/listen.py` helper above stops reading at `225 `, so watch the daemon log or
use a client that keeps reading for the terminal event. voicegod log shows
`engine crashed` → `engine restarting after backoff` → `engine restarted and
ready`; second SPEAK gets normal `225-<id>` and audio.

**Five restart attempts → DEAD → post-admission 503 ENGINE_DEAD.** FROZEN
backoff is 1/2/4/8/16 s: each crash schedules one restart attempt and the
engine reaches DEAD after the 5-attempt budget is exhausted (the sixth crash,
after the fifth successful respawn). The procedure waits for each respawn's
`engine restarted and ready` log line before killing it again; killing during
the handshake consumes an attempt without the ready line and breaks the
expected schedule, and leaving an engine READY for 60 s resets the attempt
budget (ADR-0003). Expect roughly 31 s of backoff plus five piper handshakes
(~1 s each):
```bash
for attempt in 1 2 3 4 5; do
  before=$(piper_ready_count)
  crash_piper
  wait_piper_ready_after "$before" || { echo "piper attempt $attempt did not restart" >&2; break; }
done
crash_piper   # 6th crash: attempts == 5 -> DEAD
for _ in $(seq 1 100); do
  grep -q 'msg="engine dead" engine=piper' "$VOICEGOD_LOG" && break
  sleep 0.1
done
grep 'msg="engine dead" engine=piper' "$VOICEGOD_LOG"   # attempts=5, state=dead
~/listen.py speak piper 'This should fail post-admission.'
```
Expect: the log shows `engine crashed` / `engine restarting after backoff` with
`backoff_ms` 1000, 2000, 4000, 8000, 16000 and `engine restarted and ready` for
attempts 1–5, then `engine dead` (`attempts=5`, `state=dead`). The SPEAK returns
`225-<id>` / `225 OK MESSAGE QUEUED` first (the request is admitted, then
refused by the DEAD engine); the terminal failure is a `703 CANCELED` event on
a text session or an id-carrying `503-<id>` / `503 ERR ENGINE_DEAD` on binary
framing; no audio, no hang. Stop the listening voicegod with
`kill -TERM "$VOICEGOD_PID"` and start a fresh instance per §3 to un-DEAD.

---

## 7. What to LISTEN FOR — the anti-checklist

| Symptom | Should NOT happen because | What it means if it does |
|---|---|---|
| Chipmunk / squeaky voice | Variant-C resampling landed Phase 2 | Rate-conversion regression. Capture engine `sample_rate` + sink rate. |
| Click at utterance start/end (ALSA only) | 4.x ALSA −3dB headroom + silence-pad + drain barrier landed | int-SRC clipping or drain accounting regression. |
| Cut at utterance end (last syllable missing) | snd_pcm_wait + silence-pad fix Phase 2 | snd_pcm_drain being called instead of snd_pcm_wait. |
| Echo / per-word doubling (ALSA only) | Owner flagged Phase 2 — fix landed | ALSA-stack regression on this host's dmix/aloop chain. |
| Long silence on piper before first audio | piper per-sentence streaming; warmup hides cold-load | Either warmup didn't run (check boot log) or streaming gating regressed. |
| First SPEAK on rhvoice/piper takes ~200ms / ~1s | 4.14 warmup moves cold-load to boot | Warmup did NOT run. Check boot log for `engine warmed engine=<name>`. If absent: WARN log says why. |
| JACK idle-tail underrun warnings | Active gate is cleared before the trailing-period wait (Sprint 0) | Should be 0 on a clean utterance; a non-zero count indicates a regression or a real glitch. |
| Pause does not go silent, restarts from the beginning, or reports an underrun | `PauseController` pauses ALSA/JACK, JACK freezes its ring without underrun accounting, and resume continues from the retained position (ADR-0008) | Sink pause path or lease pause regression; check `PAUSE`/sink logs and the sink's paused state. Host fallback (no `PauseController`) drains buffered audio then goes silent and holds the lease. |
| Other client's speech never starts while another client is paused | Known limitation: a paused active lease holds the output module until resume/stop/cancel/preemption/device loss/shutdown (ADR-0008 §2.8) | Expected in v2.2, not a bug; see `WIRE_DIVERGENCES.md` §3. |
| F32LE stream fails with a format/validation error | Sink adapters accept mono S16LE/F32LE and normalise F32LE to S16LE internally (ADR-0007) | Check the plugin emitted mono, positive-rate, frame-aligned F32LE with constant format (or that a test config actually selected `format = "f32le"`). |
| Audible interleave when two clients SPEAK concurrently | The per-module Output Arbiter serialises device access through per-utterance leases (ADR-0001) | Regression in the arbiter lease/priority path or a sink caller bypassing the arbiter; check preemption/lease logs. |
| Sound from internal speakers while the desktop plays on headphones | `device = "pipewire"` follows the WirePlumber default sink | ALSA `default` is pinned by `~/.asoundrc` (e.g. `plug:internal_duplex`); switch the include to `configs/outputs/alsa-pipewire.toml` and check `alsa backend opened device=pipewire`. |
| voicegod links ANY TTS lib | The invariant | Build broke. Run `make verify-ldd`. |

---

## 8. Sign-off table

One row per (engine, sink). Per scenario, mark `pass` / `fail` / `n/a`.
On `fail`, the notes column records what was heard.

| Engine | Sink | A short | B long | C rate | C pitch | C vol | D 5-seq | E switch | F cancel | G pause/resume | Crash 1 | Crash→DEAD | Notes |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| espeak-ng | alsa  |   |   |   |   |   |   |   |   |   |   |   |   |
| espeak-ng | jack2 |   |   |   |   |   |   |   |   |   |   |   |   |
| rhvoice  | alsa  |   |   |   |   |   |   |   |   |   |   |   |   |
| rhvoice  | jack2 |   |   |   |   |   |   |   |   |   |   |   |   |
| piper    | alsa  |   |   |   |   |   |   |   |   |   |   |   |   |
| piper    | jack2 |   |   |   |   |   |   |   |   |   |   |   |   |
| espeak   | alsa  |   |   |   |   |   |   |   |   |   |   |   |   |
| espeak   | jack2 |   |   |   |   |   |   |   |   |   |   |   |   |

Boot-log sanity (one row per engine, at startup, not per sink):

| Engine | "engine warmed" appears | duration | Notes |
|---|---|---|---|
| espeak-ng |   |   |   |
| rhvoice  |   |   |   |
| piper    |   |   |   |
| espeak   |   |   |   |

Sign-off:

```
voicegod build SHA: __________________________________
Host:               __________________________________
Date:               __________________________________
Sink stack at run:  jackd PID ____________  (-dalsa -dhw:1 -r48000 -p1024 -n3)
```

---

## 9. Cross-references

| Topic | File |
|---|---|
| Production deployment | `docs/DEPLOYMENT.md` |
| Configuration schema | `docs/CONFIG.md` |
| Wire + lifecycle spec | `docs/SPEC_V2.md` |
| Per-engine details | `docs/ENGINES.md` |
| Audio rationale (jackd/ALSA/aloop) | `docs/DEPLOYMENT.md` §4 + `cmd/voicego-engine-piper/doc.go` |
| SSIP verb inventory | `SSIP_VERBS.md` (repo root) |
| Wire divergences | `docs/WIRE_DIVERGENCES.md` |
| PAUSE/RESUME decision | `docs/adr/0008-pause-resume-semantics.md` |
| Engine plugin contract (PCM/F32LE) | `docs/PLUGIN_CONTRACT.md` §4 |
| Sample root voicego.toml | `configs/voicego.toml.example` |
| Sample ALSA sink config | `configs/outputs/alsa.toml` |
| Sample ALSA PipeWire sink config | `configs/outputs/alsa-pipewire.toml` |
| Sample JACK sink config | `configs/outputs/jack2.toml` |
| Sample engine configs | `configs/engines/<name>.toml` (also `cmd/voicego-engine-<name>/<name>.example.toml`) |
