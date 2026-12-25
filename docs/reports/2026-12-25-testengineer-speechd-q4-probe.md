# Stock speech-dispatcher 0.12.0 Q4 / BLOCK gating probe

- **Date:** 2026-12-25
- **Author:** test-engineer
- **Context:** ADR-0009 §1/§4.4/§6.2 (Q4: standalone `TEXT` self-preemption vs
  block-immunity-only), architect report
  `docs/reports/2026-12-25-architect-audio-ssip-backlog-analysis.md` §6.
- **Probe script:** `scripts/probe_speechd_q4.py` (Python stdlib, reusable;
  `--json-out`, `--keep`, `--log-level`, `--strict`).

## 1. Method and isolation

- Stock `speech-dispatcher 0.12.0-5` (Debian package), stock `sd_dummy` output
  module and the ALSA software `null` PCM device. No audio hardware, no
  PulseAudio/PipeWire/session bus, no root.
- Each run creates a private 0700 directory under
  `/tmp/user/1000/voicego-test/speechd-q4-*` with its own `speechd.conf`,
  `modules/dummy.conf`, log dir, pid file, UNIX socket, and isolated
  `HOME` / `XDG_RUNTIME_DIR` / `TMPDIR` / `XDG_CONFIG_HOME`.
  Config: `DefaultModule dummy`, `AudioOutputMethod "alsa"`,
  `AudioALSADevice "null"`, `DisableAutoSpawn`.
- The live speech-dispatcher socket (`/run/user/1000/speech-dispatcher/...`)
  and any existing speech-dispatcher process were never contacted or
  signalled. The probe starts its server with `start_new_session=True` and
  terminates only its own process group (SIGTERM, then SIGKILL).
- Every probe client subscribes with `SET self NOTIFICATION all on`; event
  marks are taken **before** sending `SPEAK` because stock speech-dispatcher
  can emit a `703`/`701` event for a message before replying `225` to the same
  `SPEAK` (observed for immediately-canceled notifications).
- Re-run: `scripts/probe_speechd_q4.py --json-out <file>` (exit 0; SKIP with
  exit 0 — or 3 with `--strict` — if stock speech-dispatcher/`sd_dummy` is
  absent). Observed 2026-12-25 with all scenarios passing.

## 2. Q4 answer: standalone `TEXT` self-preemption exists upstream

**Yes — stock speech-dispatcher self-preempts standalone `TEXT` messages when
the client's priority is `TEXT` (or `NOTIFICATION`).** Block immunity is not
the only equal-priority rule.

| Sequence (one client unless noted) | Observed |
|---|---|
| `SET self PRIORITY text`; `SPEAK m1` -> `701 BEGIN`; `SPEAK m2` while m1 active | `225-2` + `703 CANCELED` (m1) + `701 BEGIN` (m2); m3 repeats: `703` m2 + `701` m3 |
| active `MESSAGE` q1; `SET PRIORITY text`; `SPEAK t1` pending; `SPEAK t2` | t1 queued silently; t2 arrival emits `703 CANCELED` for **pending t1** only; t2 stays pending; `STOP self` -> `703` q1 + `701 BEGIN` t2 |
| no `SET PRIORITY` (stock default); two pipelined `SPEAK`s | first gets `701 BEGIN`; second queues with **no** cancellation; `STOP self` -> `703` first + `701 BEGIN` second |
| active `NOTIFICATION` n1; `SPEAK n2` | `703 CANCELED` n1 + `701 BEGIN` n2 |
| active `NOTIFICATION` n1; new `TEXT` or `MESSAGE` | `703` n1 + `701` t1/m1 |
| active `MESSAGE` or `TEXT`; incoming `NOTIFICATION` n1 | n1 is canceled **immediately**: `703 CANCELED` for n1 itself; nothing queues (n2 behaves identically) |
| `MESSAGE` m1 active; `MESSAGE` m2 | no event (queues); `IMPORTANT` i1 -> `703` m1 + `701` i1; pending m2 survives |
| `IMPORTANT` i1 active; `STOP self` | `703` i1 + pending `TEXT` t1 begins (`701`) |

Note: stock's compiled default priority is **2 (`MESSAGE`)** — verified with
`LogLevel 5` (`Queueing message |...| with priority 2` when no `SET PRIORITY`
was sent). Standalone self-preemption therefore affects clients that
explicitly select `TEXT`/`NOTIFICATION` (e.g. `CHAR`/`KEY`/`SOUND_ICON` and
callers of `SET self PRIORITY text`); default `SPEAK` behaves like `MESSAGE`
and queues. Python `speechd` `say()` sets `Priority.MESSAGE`.

Upstream rule reconstructed from observations (matches prior-art notes
`docs/reports/2026-12-19-architect-prior-art-notes.md` §1):

- `TEXT`: newest plain `TEXT` replaces older standalone/pending same-priority
  `TEXT` and stops active `TEXT` if its group differs; clears queued
  `NOTIFICATION` (when applicable).
- `MESSAGE`: stops active non-`MESSAGE`/non-`IMPORTANT` and clears queued
  `TEXT`/`NOTIFICATION`/`PROGRESS`; equal `MESSAGE` does not self-preempt.
- `IMPORTANT`: stops the active non-`IMPORTANT` message; queued
  `MESSAGE`/`TEXT` survive; clears queued `NOTIFICATION`/`PROGRESS`.
- `NOTIFICATION`: equal-priority active notification is replaced; if something
  other than `NOTIFICATION` is speaking, the new notification is canceled
  immediately (not queued).

## 3. `BLOCK` replies and in-block gating (exact responses)

| Command | Reply |
|---|---|
| `BLOCK` (missing subcommand) | `510 ERR MISSING PARAMETER` |
| `BLOCK FROBNICATE` | `514 ERR PARAMETER INVALID` |
| `BLOCK BEGIN` | `260 OK INSIDE BLOCK` |
| `BLOCK BEGIN` again | `330 ERR ALREADY INSIDE BLOCK` |
| `BLOCK END` | `261 OK OUTSIDE BLOCK` |
| `BLOCK END` again | `331 ERR ALREADY OUTSIDE BLOCK` |
| `BLOCK BEGIN` on a second connection while first is inside | `260 OK INSIDE BLOCK` (per-connection state; second connection's own `HISTORY` is then `332`) |
| `QUIT` / `BYE` inside block | `231 HAPPY HACKING` |

While inside a block, the gate fires before argument parsing/validation:

| Command inside block | Reply |
|---|---|
| `HISTORY GET CLIENT_ID`, `STOP self`, `STOP`, `STOP nonsense`, `CANCEL self`, `CANCEL all`, `PAUSE self`, `PAUSE`, `RESUME self`, `LIST OUTPUT_MODULES`, `LIST`, `GET OUTPUT_MODULE`, `GET`, `HELP` | all `332 ERR NOT ALLOWED INSIDE BLOCK` |
| `SET self PRIORITY text`, `SET self PRIORITY bogus`, `SET self PRIORITY` (missing value), `SET all PRIORITY text`, `SET self CLIENT_NAME ...`, `SET self OUTPUT_MODULE dummy`, `SET self SPELLING on` | all `332 ERR NOT ALLOWED INSIDE BLOCK` |
| `SET self LANGUAGE en` | `201 OK LANGUAGE SET` |
| `SET self SYNTHESIS_VOICE dummy` / `SET self VOICE_TYPE male1` | `209 OK VOICE SET` |
| `SET self RATE 50` | `203 OK RATE SET` |
| `SET self PITCH 50` | `204 OK PITCH SET` |
| `SET self VOLUME 50` | `218 OK VOLUME SET` |
| `SET self PITCH_RANGE 50` | `263 OK PITCH RANGE SET` |
| `SET self PUNCTUATION none` | `205 OK PUNCTUATION SET` |
| `SET self SSML_MODE on` | `219 OK SSML MODE SET` |
| `SET self NOTIFICATION all on` | `220 OK NOTIFICATION SET` |
| `SET self PAUSE_CONTEXT 10` | `217 OK PAUSE CONTEXT SET` |
| `SET self VOICE dummy` | `500 ERR INVALID COMMAND` (same as outside a block; not `332`) |
| `SET self CAP_LET_RECOGN on` | `514 ERR PARAMETER INVALID` (same as outside a block; not `332`) |
| `FROBNICATE`, `SET self FROBNICATE x` | `500 ERR INVALID COMMAND` (unknown verb/param unchanged) |

`SET self DEBUG` was not probed (mutating global debug); all other `SET`
parameters listed in ADR-0009 §4.2 were checked.

Rejected in-block controls leave active+pending block messages untouched.
`BLOCK END` does not cancel or flush messages (active message keeps speaking
until an allowed control such as `STOP self` after `BLOCK END`). Gating is
per-connection only: another client outside a block can issue `STOP all` or
`CANCEL all` against a blocked client (observed below).

## 4. BLOCK grouping and higher/lower priority preemption

| Scenario | Observed events |
|---|---|
| Same block: `a1` active, queue `a2`, `a3` | no eviction events; all same-group members coexist |
| New **standalone** `TEXT` `s1` while block has active `a1` + pending `a2`,`a3` | block gets `703` for pending `a2`, `703` for pending `a3`, then `703` for active `a1`; `s1` gets `701 BEGIN` |
| New **block member** while a standalone `TEXT` is active | standalone active gets `703`; new block member gets `701 BEGIN` |
| Block F member `b1` while block E has active `a1` + pending `a2` | active `a1` gets `703`; pending `a2` gets **no** event and does not resume after F stops (silently dropped/no 703) |
| Active `MESSAGE` q1 + pending standalone `TEXT` t1; new block member `b1` | active MESSAGE unaffected; `STOP` q1 -> `703` q1 + `701 BEGIN` `b1`; pending standalone t1 never begins and emits no `703` |
| `MESSAGE` arrives while block has active `a1` + pending `a2` (both `TEXT`) | `703` pending `a2`, `703` active `a1`, `701 BEGIN` message |
| `IMPORTANT` arrives while block has active `a1` + pending `a2` (`TEXT`) | `703` active `a1` only + `701 BEGIN` IMPORTANT; pending `a2` survives and gets `701 BEGIN` when IMPORTANT is stopped |
| `NOTIFICATION` n1/n2 arrives while block `TEXT` is active | each notification itself gets `703 CANCELED`; active block member untouched |
| Second connection's `STOP all` while block has active `a1` + pending `a2` | `703` active `a1` + `701 BEGIN` pending `a2` (STOP stops active only; pending continues) |
| Second connection's `CANCEL all` while block has active `a1` + pending `a2` | `703` pending `a2` and `703` active `a1` (all messages canceled) |

**Important upstream 0.12.0 quirk:** standalone new `TEXT` and higher-priority
`MESSAGE` emit `703` for pending victims, but block-member admission silently
drops queued different-group (and standalone) same-priority messages with no
`703` event; only the active different-group victim gets `703`. ADR-0009 §4.4
currently specifies one `703` per evicted pending victim; implementation
should either emit `703` (better observability, documented divergence) or
match stock's silent drop — decide in ADR-0002 Amendment 2.

## 5. Events and controls

- Stock TTS event wire shape is three lines:
  `NNN-<message id>`, `NNN-<client id>`, `NNN BEGIN|END|CANCELED|PAUSED|RESUMED`.
  Observed: `701 BEGIN`, `702 END` (verified with `sd_espeak-ng` short
  utterance), `703 CANCELED` (preemption, STOP, CANCEL, immediate notification
  cancel), `705 RESUMED` (dummy quirk below).
- `PAUSE self` -> `211 OK PAUSED`; `RESUME self` -> `212 OK RESUMED`;
  `STOP self` -> `210 OK STOPPED`; `CANCEL self` -> `213 OK CANCELED`.
- With `sd_dummy`, **no `704 PAUSED` was emitted**, and after pause/resume +
  cancel the dummy emitted delayed/duplicate `703 CANCELED` and `705 RESUMED`
  for an already-canceled message (the module logs "Dummy module can't
  pause"). Pause/resume notification semantics (`704`/`705`) remain unverified
  against a pausable stock module; the dummy's PAUSE/RESUME replies and the
  gating matrix are reliable, the event timing around cancel is not.
- Default notifications are the client's responsibility (`SET self
  NOTIFICATION all on`); preempted/stopped victims received `703` only because
  the client subscribed.

## 6. Q4 recommendation

**Adopt upstream standalone `TEXT` self-preemption together with BLOCK
grouping (Option A; do not implement block-immunity-only).** Confidence: high
for the rule itself (directly observed on stock 0.12.0 with clear active and
pending cases), medium for exact edge-event details that must be settled in
ADR-0002 Amendment 2:

1. New standalone `TEXT` replaces older pending and active same-priority
   `TEXT` (pending victims `703`, active victim `703` + new `701 BEGIN`);
   block members remain FIFO/immune to each other; new block member evicts
   active different-group same-priority speech and different-group pending
   same-priority messages.
2. Stock default priority is `MESSAGE`; equal-priority `MESSAGE` does not
   self-preempt. Orca and default `SPEAK` users are unaffected by this change.
3. Decide whether voicego emits `703` for block-member-evicted pending victims
   (ADR-0009 §4.4 target; more observable than stock's silent drop) and
   document it in `WIRE_DIVERGENCES.md` if kept.
4. Treat `NOTIFICATION` separately: stock cancels an incoming notification
   immediately when a higher priority is speaking (self-`703`) and only
   self-preempts when a notification is already active; voicego currently
   queues `NOTIFICATION`. This affects the "equal-priority `NOTIFICATION`"
   half of ADR-0009 §4.4 and should be explicit in ADR-0002 Amendment 2.
5. Add these probe sequences as conformance vectors for the v2.9 G7
   implementation (and extend the Python/libspeechd matrix), while keeping
   `scripts/probe_speechd_q4.py` as the reproducible stock reference.

## 7. Open items

- `SET self DEBUG` inside a block and `CANCEL <uid>` numeric scope were not
  exercised.
- `704 PAUSED` and pause/resume event ordering need a stock module that
  supports pause (dummy cannot); `sd_espeak-ng` with ALSA `null` consumed
  audio immediately, so it did not provide a deterministic paused window.
- The probe intentionally uses `sd_dummy` with ALSA `null`; it validates SSIP
  scheduling/gating semantics, not audio quality or real module timing.
