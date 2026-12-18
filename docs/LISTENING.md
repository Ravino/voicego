# Listening playbook — voicego v2 4.14 acceptance

The 4.14 listening session runbook. Build, drive voicegod from an SSIP
client, listen through each (engine × sink × scenario), sign off.

Not a replacement for `docs/DEPLOYMENT.md` (production install) — this
is the acceptance runbook.

---

## 0. Pre-flight

Audio stack precondition (from `.claude/CLAUDE.md`, verified 2026-05-24):
`jackd` owns `hw:1` exclusively (`-dalsa -dhw:1 -r48000 -p1024 -n3`).
The ALSA sink targets `default` and routes through `dmix → snd-aloop
→ alsa_in → jackd`. Do NOT point the ALSA sink at `hw:1` raw — rationale
in `cmd/voicego-engine-piper/doc.go`.

```bash
pgrep -a jackd || echo 'jackd NOT running — JACK sink will fail; ALSA sink falls through to silence on this box'
echo "$XDG_RUNTIME_DIR/voicego"               # socket dir (expect /run/user/1000/voicego)
make verify-ldd                               # fails on any linkage violation
```

---

## 1. Build & install

The 4.14 fix was supervisor-only (warmup-synth on eager spawn); the four
plugins have since received Sprint 0 native fixes (callback EOS handling,
classic error mapping), so rebuild all binaries from the current tree.

```bash
cd voicego/
mkdir -p build

go build -tags espeak_real     -o build/voicego-engine-espeak    ./cmd/voicego-engine-espeak
go build -tags espeak_ng_real  -o build/voicego-engine-espeak-ng  ./cmd/voicego-engine-espeak-ng
go build -tags rhvoice_real    -o build/voicego-engine-rhvoice   ./cmd/voicego-engine-rhvoice
go build -tags piper_real      -o build/voicego-engine-piper     ./cmd/voicego-engine-piper
go build -tags alsa_real,jack_real -o build/voicegod              ./cmd/voicegod

# FHS path supervisor discovery scans (SPEC_V2 §4.1).
sudo install -d /usr/libexec/voicego
sudo install -m 0755 build/voicego-engine-* /usr/libexec/voicego/
```

Production install paths: see `docs/DEPLOYMENT.md §1`.

**Required model + voice data on this host:**

- espeak-ng data: `/usr/lib/x86_64-linux-gnu/espeak-ng-data` (Debian `libespeak-ng1`).
- classic espeak data: `/usr/lib/x86_64-linux-gnu` (Debian `libespeak1`; the parent of `espeak-data`).
- RHVoice data: `/usr/share/RHVoice` (Debian non-free `rhvoice-en` / `rhvoice-ru`).
- piper VITS bundle: `/tmp/sherpapiper/vits-piper-en_US-amy-low/`
  (re-fetch from sherpa-onnx releases; `/tmp` is wiped per the
  owner-memory note — re-extract before each session).

Per-plugin TOML templates: `cmd/voicego-engine-<name>/<name>.example.toml`.
Copy each to `/etc/voicego/engines/<name>.toml`.

---

## 2. voicegod configs for the session

Two configs: one routes through **ALSA** (SPEC §9.1 compat tier), one
through **JACK** (latency tier on this box). The engines block is
identical — all four eager so the warmup runs at boot. Base:
`configs/voicego.toml.example`; the two below differ only in the
`output_module` default and the `[[include.output]]` list.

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

[[engines.engine]]
name = "rhvoice"; enabled = true; load = "eager"           # warmup hides ~192ms cold-load
config = "/etc/voicego/engines/rhvoice.toml"

[[engines.engine]]
name = "piper"; enabled = true; load = "eager"             # warmup hides ~1.1s cold-load
config = "/etc/voicego/engines/piper.toml"

[[engines.engine]]
name = "espeak"; enabled = true; load = "eager"
config = "/etc/voicego/engines/espeak.toml"

[[include.output]]
path = "/etc/voicego/outputs/alsa.toml"
```

### `voicegod-listen-jack.toml`

Same as above but with `[defaults] output_module = "jack2"` and
`[[include.output]] path = "/etc/voicego/outputs/jack2.toml"` (the JACK
sink registers as `jack2` — see `plugins/output/jack2/jack2.go`).

Full schema: `docs/CONFIG.md`.

---

## 3. Start voicegod, watch the warmup log

```bash
build/voicegod -lint -config voicegod-listen-alsa.toml
build/voicegod -config voicegod-listen-alsa.toml
```

The daemon holds an exclusive `flock` on `<socket>.lock` (opened `O_NOFOLLOW`),
refuses to start a second instance on the same socket, and removes only a stale
(`ECONNREFUSED`) socket left by a crashed run after re-checking its inode; a
non-socket path is never deleted. On exit it unlinks only the socket inode it
actually bound. If an earlier listening daemon is still running, stop it
normally (SIGTERM) so it unlinks its own socket before starting the next
config.

Per-engine boot lines on stderr — the 4.14 fix at work:

```
INFO msg="engine ready"  engine=espeak-ng voices=N
INFO msg="engine warmed" engine=espeak-ng duration=...
INFO msg="engine ready"  engine=rhvoice  voices=N
INFO msg="engine warmed" engine=rhvoice  duration=~140ms     # cold-load moved to boot
INFO msg="engine ready"  engine=piper    voices=N
INFO msg="engine warmed" engine=piper    duration=~1.1s      # cold-load moved to boot
INFO msg="engine ready"  engine=espeak   voices=N
INFO msg="engine warmed" engine=espeak   duration=...
```

Missing warmup line on an eager engine = warmup failed (a WARN log
will say why). The engine still serves, just paying the cold-load on
first user SPEAK. That's recoverable, not a hard fail.

For the JACK sink, kill that voicegod and start the JACK config.

---

## 4. SSIP client — the one-liner

`cmd/sttest` does not exist in-tree. Drive voicegod from this Python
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
one client; the current cached sink handle is shared per output module and
cross-engine sink ownership is still tracked in ADR-0001.)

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

---

## 6. Crash simulation

**Single crash → post-admission failure → restart → next clean.**
```bash
~/listen.py speak piper 'A sentence to interrupt with a crash.' &
sleep 0.05
pgrep -f voicego-engine-piper | xargs -r kill -9
wait
sleep 1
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

**Five crashes → DEAD → post-admission 503 ENGINE_DEAD.** FROZEN backoff is
1/2/4/8/16s, 5 attempts then DEAD:
```bash
for i in 1 2 3 4 5 6; do
  pgrep -f voicego-engine-piper | xargs -r kill -9 || true
  sleep 0.5
done
~/listen.py speak piper 'This should fail post-admission.'
```
Expect: `225-<id>` / `225 OK MESSAGE QUEUED` is returned first (the request is
admitted, then refused by the DEAD engine); the terminal failure is a `703
CANCELED` event on a text session or an id-carrying `503-<id>` / `503 ERR
ENGINE_DEAD` on binary framing; no audio, no hang. Restart voicegod to un-DEAD.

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
| Audible interleave when two clients SPEAK concurrently | Current cached sink handle is shared per output module; cross-engine ownership is planned in ADR-0001 | Known Sprint 0 limitation until ADR-0001 lands. |
| voicegod links ANY TTS lib | The invariant | Build broke. Run `make verify-ldd`. |

---

## 8. Sign-off table

One row per (engine, sink). Per scenario, mark `pass` / `fail` / `n/a`.
On `fail`, the notes column records what was heard.

| Engine | Sink | A short | B long | C rate | C pitch | C vol | D 5-seq | E switch | F cancel | Crash 1 | Crash 5→DEAD | Notes |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| espeak-ng | alsa  |   |   |   |   |   |   |   |   |   |   |   |
| espeak-ng | jack2 |   |   |   |   |   |   |   |   |   |   |   |
| rhvoice  | alsa  |   |   |   |   |   |   |   |   |   |   |   |
| rhvoice  | jack2 |   |   |   |   |   |   |   |   |   |   |   |
| piper    | alsa  |   |   |   |   |   |   |   |   |   |   |   |
| piper    | jack2 |   |   |   |   |   |   |   |   |   |   |   |
| espeak   | alsa  |   |   |   |   |   |   |   |   |   |   |   |
| espeak   | jack2 |   |   |   |   |   |   |   |   |   |   |   |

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
| Audio rationale (jackd/ALSA/aloop) | `.claude/CLAUDE.md` + `cmd/voicego-engine-piper/doc.go` |
| SSIP verb inventory | `SSIP_VERBS.md` (repo root) |
| Sample root voicego.toml | `configs/voicego.toml.example` |
| Sample ALSA sink config | `configs/outputs/alsa.toml` |
| Sample JACK sink config | `configs/outputs/jack2.toml` |
| Sample engine configs | `configs/engines/<name>.toml` (also `cmd/voicego-engine-<name>/<name>.example.toml`) |
