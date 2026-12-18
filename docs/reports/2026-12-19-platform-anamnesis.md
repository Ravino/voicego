# voicego platform and compatibility anamnesis — 2026-12-19

- **Author:** linux-platform-engineer (read-only assessment)
- **Baseline:** `/www/voicego`, branch `main`, commit `d049868`
- **Method:** static source and documentation review, plus read-only inspection of
  host headers, installed binaries (strings/ldd/nm), Orca Python sources and
  speech-dispatcher config. **No** source edits, builds, tests, daemons,
  services, audio commands, or session-bus operations were run.
- **Companion reports:** `2026-12-19-architect-anamnesis.md`,
  `2026-12-19-reviewer-audit.md`, `2026-12-19-testengineer-coverage.md`.
  Where this report corroborates an existing finding it says so; the focus
  here is desktop/client/audio/packaging fit.

## 0. Host platform inventory (read-only)

| Component | Installed |
|---|---|
| OS | Linux 7.3.4+deb13-amd64 (Debian 13 / trixie) |
| speech-dispatcher / libspeechd | 0.12.0-5 (`libspeechd2`, `libspeechd-dev`, `python3-speechd`) |
| speech-dispatcher binary | `/usr/bin/speech-dispatcher`, `/usr/bin/spd-say` |
| Orca | 48.1-1+deb13u2 (`/usr/lib/python3/dist-packages/orca/`) |
| User speechd config | `~/.config/speech-dispatcher/speechd.conf`: `DefaultLanguage ru`, `AudioOutputMethod pulse`, `DefaultModule espeak-ng`, `Include "clients/*.conf"`, `SymbolsPreproc` dictionary list |
| PipeWire / WirePlumber | 1.4.2-1 / 0.5.8-2, with `pipewire-alsa`; `/etc/alsa/conf.d/99-pipewire-default.conf` maps `pcm.!default` to `type pipewire` |
| JACK / ALSA | `libjack-jackd2-0` 1.9.22, `libasound2t64` 1.2.14; **no `pipewire-jack` package** |
| Pulse | `libpulse0` 17.0 present (for apps); no dedicated Pulse server assumption; `pipewire-pulse` installed |
| Runtime sockets | `/run/user/1000/speech-dispatcher/speechd.sock` exists (mode 666); no `/run/user/1000/voicego*` |

The host has both upstream speech-dispatcher and Orca 48.1 installed, which
makes the installed client/library behavior directly inspectable.

---

## 1. Executive summary

voicego's SSIP transport, handshake, catalogue verbs and basic synthesis flow
match what the installed Python `speechd` client (0.12.0) and stock Orca 48.1
use for the happy path. The project is **not yet a drop-in desktop replacement**
in several places that a real accessibility user hits immediately:

1. **Reply-stream correctness under failure.** A synthesis failure on a text
   SSIP session sends a bare asynchronous `502`/`503` line. The Python
   `speechd` client treats every non-7xx line as a reply to the next command,
   so one failed utterance permanently desynchronizes the connection (Orca
   `say_all`, `spd-say -w`). Ordering also allows `701`/`702` events to overtake
   the `225` queued reply, losing callbacks in Orca's say-all loop.
2. **Orca control-surface semantics are partly ack-only.** Per-session
   `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`,
   `NOTIFICATION`, `PAUSE`/`RESUME`, `BLOCK`, and `STOP`/`CANCEL ALL` are
   accepted but not implemented (or collapse to self-cancel). Orca settings
   (punctuation level, capitalization style, pitch range) and desktop-wide
   "stop speech" (`spd-say -C`/`-S`) therefore do not behave as in
   speech-dispatcher.
3. **The shipped Orca add-on does not load on Debian 13's Orca 48.1.** It
   imports a non-existent `orca.speech_manager`, uses newer snake_case factory
   methods, and the README points to a companion `../voicego-orca` repository
   that is not in this tree.
4. **Autospawn can silently replace voicego with upstream speech-dispatcher.**
   Both `libspeechd` and the Python client autospawn `/usr/bin/speech-dispatcher
   --spawn ... --socket-path <voicego socket>` when a connection fails. During
   a voicego restart/crash this starts upstream speech-dispatcher on voicego's
   socket path; voicego's UNIX listener then unlinks and rebinds the path.
5. **The shipped systemd units are stale/broken.** `voicegod.service` uses
   removed `-f -audio auto -log` flags; the hardened unit points at
   `voicegod.toml` instead of `voicego.toml` and uses `pkill -f`; the socket
   unit advertises socket activation the daemon does not implement; configured
   socket paths differ between docs/unit/config.
6. **Audio is ALSA-default or direct JACK only.** On this host ALSA `default`
   routes through PipeWire via `pipewire-alsa`, so it likely works; there is no
   native PipeWire/Pulse sink, no device selection/hotplug policy, and no JACK
   server-restart recovery. Upstream speech-dispatcher ships `pulse` and
   `pipewire` audio modules (`PHASE2_AUDIO_NOTES.md:16-18`); this user's
   speechd.conf selects `pulse`, which voicego ignores.

No live Orca/audio test was run in this read-only pass; "unknown" items below
need a live-test slot.

---

## 2. SSIP / libspeechd compatibility

### 2.1 What the installed clients actually do

Verified from `/usr/lib/python3/dist-packages/speechd/client.py` (0.12.0) and
`strings`/`nm` on `/usr/lib/x86_64-linux-gnu/libspeechd.so.2`:

- **Connection address:** both clients accept `SPEECHD_ADDRESS=unix_socket:<path>`
  and `inet_socket:<host>:<port>`; the Python client also reads deprecated
  `SPEECHD_SOCKET`. No `systemd:` address support.
- **Handshake:** `SET self CLIENT_NAME <user:name:component>` →
  `HISTORY GET CLIENT_ID` (expects `245-<id>` and `int(data[0])`) → six
  `SET SELF NOTIFICATION <event> on` commands (`index_marks`, `begin`, `end`,
  `cancel`, `pause`, `resume`). C libspeechd sends uppercase `SELF`.
  voicego implements all of these (`internal/server/session.go:1464-1474`,
  `internal/server/session.go:1071-1072`).
- **Replies:** Python `_recv_message` requires lines of the form
  `CCC-<data>` ... `CCC <msg>`, code `isalnum()`; any code whose class is not
  `7xx` is queued as a synchronous reply. `_communication` treats **only**
  `code//100 == 7` as an asynchronous event and indexes
  `_CALLBACK_TYPE_MAP[code]` (only 700–705 are known).
- **SPEAK:** `send_command('SPEAK')` waits for `230 OK RECEIVING DATA`, sends
  the dot-terminated data block, then reads `225-<id>` / `225 OK MESSAGE
  QUEUED`; callback registration happens **after** `225` is parsed
  (`client.py:725-762`, including the client's own comment about the race).
- **Orca 48.1:** `speechdispatcherfactory.py:156` calls
  `speechd.SSIPClient('Orca', component=self._id)` with **no address and
  `autospawn` left at default (spawn allowed)**; sets priority MESSAGE, output
  module, punctuation, SSML mode (`:157-163`), then `set_data_mode(SSML)`.
  Orca always sends SSML with `<mark name="start:end"/>` and expects 700 index
  marks for say-all progress (`:306-356`). It uses
  `getOutputModule`/`setOutputModule` for synthesizer cycling
  (`speech_and_verbosity_manager.py:460-510`) and `getVoiceFamilies` from
  `LIST SYNTHESIS_VOICES` (`speechdispatcherfactory.py:402-449`).
- **spd-say (C libspeechd 0.12.0):** `-S` is `--stop` (`spd_stop_all`), `-C` is
  `--cancel` (`spd_cancel_all`), `-w` enables `NOTIFICATION end`,
  `-I` sends `SOUND_ICON`, `-t` sends `VOICE_TYPE`, `-R` sends `PITCH_RANGE`,
  `-x` sends SSML mode. Verified via `/usr/bin/spd-say --help` and linked
  symbols.

### 2.2 Concrete gaps

Severity: **H** = breaks or misleads a real client/user; **M** = visible
functional loss/rough edge; **L** = doc/Minor.

| ID | Sev | Location | What happens / what breaks |
|---|---|---|---|
| P-01 | H | `internal/server/session.go:1976-2004` | On async synth/sink failure of a text session, `OnError` writes an unsolicited single-line `502 ERR INTERNAL` or `503 ERR ENGINE_DEAD`. Python `speechd` queues it as a reply for the *next* command and raises `SSIPCommandError` on an unrelated command, leaving every later reply shifted by one. Orca's `_send_command` swallows the exception, so the stream stays desynced silently; `spd-say -w`/libspeechd behavior is unverified but the same framing risk applies. Corroborates reviewer PROTO-6; the client-level desync mechanism is confirmed from `client.py:214-332`. |
| P-02 | H | `internal/server/session.go:1170-1201` | `cmdSpeak` enqueues the request (`dispatcher.Enqueue`) before calling `replyQueued(id)`. Events `701 BEGIN`/`702 END`/`703 CANCELED` can enter the writer FIFO before `225-<id>`. Python `speechd` ignores an event for a `msg_id` not yet in `_CallbackHandler._callbacks` (`client.py:400-409`), and Orca registers the callback only after parsing `225`; a fast/short utterance can lose `END` and hang `say_all`. Corroborates reviewer DISP-5; client consequence confirmed. |
| P-03 | M-H | `internal/server/session.go:1071-1072`, `1933-1993` | `SET NOTIFICATION` is acked (220) but discarded; events are emitted unconditionally to every session. A client that turns notifications off (C `spd_set_notification_off`) still receives 7xx lines; a client that never enabled them still receives them. Whether libspeechd 0.12.0 tolerates unexpected 7xx frames outside its synchronous reply loop is **unknown** (not run). At minimum the server cannot honour client event subscriptions. |
| P-04 | H | `internal/server/session.go:847-885` | `STOP`/`CANCEL` scope is ignored: `CANCEL ALL` and `STOP ALL` only cancel the calling session (`CancelClient(s.id)`), so `spd-say -C` / `spd-say -S` cannot stop Orca or another client's speech. `STOP` additionally discards the whole client queue (`CancelClient`) instead of stopping only the current message. `CANCEL <msg_id>` is treated as self-cancel. `PAUSE`/`RESUME` are ack-only (211/212, no audio pause, no 704/705). `BLOCK BEGIN/END` is ack-only (`session.go:884-885`, `1482-1495`), so "atomic" utterances can interleave. |
| P-05 | M | `internal/ssip/codes.go:108-148`; `docs/WIRE_DIVERGENCES.md:11-35` | Verified against installed `/usr/bin/speech-dispatcher` strings: upstream uses 3xx for `COULDNT SET *` (301 priority, 302 language, 303 rate, 304 pitch, 305 punctuation, 306 cap-let, 308 spelling, 309 voice, 311 client name, 312 output module, 313 pause context, 314 volume, 315 SSML, 316 notification, 317 debugging, 340 pitch range) and 4xx for range errors (e.g. 409/410 rate, 413/414 pitch). voicego uses 418/421/422/423/424/425/426/427/428/429/430/432/434/435/436/437 for couldnt-set and 410 for `ERR INVALID PARAM`, numerically colliding with different upstream meanings. Python/Orca branch on class (`code//100 != 2`), so they are unaffected; code-specific clients and log/error matching are affected. Also `SET OUTPUT_MODULE <unknown>` returns 422 at SET (voicego v2.0.2) where upstream returns 216 and fails at SPEAK. |
| P-06 | H | `internal/server/session.go:1001-1064`, `1403-1420`; `internal/dispatch/triple.go:399-412`; `pkg/api/engine/v1/engine.proto:160-171` | Accepted but **not applied**: `PUNCTUATION` (stored, forwarded in `SynthRequest.punctuation`, but **no engine reads `GetPunctuation()`** — engines use static `e.cfg.punctuation`: `cmd/voicego-engine-{espeak-ng,espeak,rhvoice}/engine.go`), `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`, `SPELLING` (proto field exists; no engine reads `GetSpelling()`). Result: Orca's "verbalize punctuation", capitalization style (`icon`/`spell`), pitch-range UI, and `spd-say -m/-R/-t/-s` change nothing; only rate/pitch/volume/voice/language/engine/SSML take effect. |
| P-07 | M | `internal/server/session.go:1606-1629` | `LIST SYNTHESIS_VOICES [language [variant]]` ignores its arguments and always returns the whole catalogue. Orca 48.1 filters client-side, so it is only a wire-semantics mismatch; the contrib factory's `list_voices_for_lang` and Python callers passing `language=` get unfiltered voices. |
| P-08 | M | `internal/server/session.go:820-846` | `CHAR`, `KEY`, `SOUND_ICON` are aliases for plain `SPEAK`: `KEY` speaks the key token literally (Orca key echo says "Up" as a word, not a spoken key name); `SOUND_ICON` speaks the icon name and replies 225 instead of 226 / `407`/`431`/`433`; `spd-say -I` produces speech instead of an earcon. |
| P-09 | M | `internal/server/enginedir.go:149-171`, `232-253`; `cmd/voicego-engine-espeak-ng/catalog.go:14-20`; Orca `speechdispatcherfactory.py:217-249` | Language matching is case-sensitive while espeak-ng catalogue wire codes are lower-case (`en-us`). Orca default-locale path builds `lang + '-' + dialect` from `locale.getdefaultlocale()` (e.g. `en-US`, `ru-RU`). `hasLanguage("ru-RU")` is false, so `enqueueSpeakOpts` may rewrite the language to the plugin's `default_language` (`en` in `configs/engines/espeak-ng.toml:34`) before the voice stage. Case-insensitive normalisation and a primary-tag check in the language stage are needed. |
| P-10 | L-M | `internal/server/session.go:1464-1478` | Only `HISTORY GET CLIENT_ID` is implemented; other HISTORY sub-forms return 299. Sufficient for Orca/Python init; clients using speech history (last message, message list, cursor) are unsupported. |
| P-11 | M | `internal/server/session.go:1097-1100` | `GET OUTPUT_MODULE` returns the engine name (`engineName` seeded from `[defaults].engine`), not the sink. Consistent with voicego's D1, but after `SET OUTPUT_MODULE ""` returns an empty continuation line; some callers may expect a non-empty module (Orca `cycle_synthesizer` skips empty current module). |
| P-12 | L | `docs/MIGRATION.md:5`; `SSIP_VERBS.md`; `docs/WIRE_DIVERGENCES.md` | Docs overclaim ("Orca compatibility 100%", LIST 500-stub, LIST VOICES 247 in MIGRATION) and omit the text-async-5xx, notification, stop/cancel/pause/block, and forwarded-but-ignored parameter gaps. `SSIP_VERBS.md` is a Phase-2 snapshot, not current code. |

### 2.3 Orca integration and autospawn

Verified from installed Orca 48.1 and `contrib/orca/`:

| ID | Sev | Location | Finding |
|---|---|---|---|
| O-01 | H | `contrib/orca/orca-customizations.py:27-30`; host `/usr/lib/python3/dist-packages/orca/` | Orca 48.1 has **no `orca.speech_manager`** and no `SPEECH_FACTORY_MODULES`; it uses `orca.settings.speechFactoryModules` (`settings.py:208-209`) and `speech.py:43-100`. The import raises `ImportError`, is swallowed by `except Exception: pass`, and VoiceGo is never registered. |
| O-02 | H | `contrib/orca/voicegofactory.py:293-307,436-460,488` | Factory targets a newer Orca API: snake_case `get_factory_name`/`get_speech_servers`/`get_voice_families`/`get_voice_families_for_language`, `SSML.markup_text` (`:266`), and subclasses `speechserver.SpeechServer` (not `speechdispatcherfactory.SpeechServer` as README claims). Orca 48.1 calls camelCase `getFactoryName`, `getSpeechServers`, `getVoiceFamilies`, `getOutputModule`, `setOutputModule` (`orca_gui_prefs.py:758,869,942,965`; `speechserver.py:107-270`; `speechdispatcherfactory.py:402-620`); the base `speechserver` methods are `pass` and return `None`, so prefs/voice lists/synthesizer cycling break even if the module is injected. The host also has `SSML.markupText`, not `markup_text`. |
| O-03 | H | `contrib/orca/voicegofactory.py:94-106`; `contrib/orca/README.md`; `README.md:304-321` | README points at a separate `../voicego-orca` pip package that is not in this repo. The in-tree add-on has no `autospawn=False` when creating `SSIPClient`, so if voicego is down it triggers upstream speech-dispatcher autospawn. It accepts `VOICEGO_SOCKET` rather than the standard `SPEECHD_ADDRESS`, and hardcodes `$XDG_RUNTIME_DIR/voicego/voicego.sock`. |
| O-04 | H | host `client.py:662-700`; `speechd/paths.py`; `/usr/lib/python3/dist-packages/orca/speechdispatcherfactory.py:156` | On connection failure, both Python `speechd` and C `libspeechd` run `SPD_SPAWN_CMD` (`/usr/bin/speech-dispatcher`) with `--spawn --communication-method unix_socket --socket-path <configured path>`. `speech-dispatcher` accepts these flags (verified in its strings). If voicego is restarting/absent, clients can spawn upstream speech-dispatcher **on the voicego socket path**; voicego's `UnixTransport.Listen` then removes that path (`internal/transport/unix.go:55`) and binds its own, stranding the client on the upstream server. `~/.config/speech-dispatcher/speechd.conf` does not currently set `DisableAutoSpawn`. |

**Best current Orca path:** do not use the in-tree custom factory on Orca 48.1.
Set `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock` (or
flat path, consistently) for the whole session and let stock
`speechdispatcherfactory` talk to voicego. This works for init/basic speech
but inherits P-01..P-09, O-04 and the language-case issue. A fixed Orca 48.1
compatibility shim is small (camelCase wrappers, patch
`orca.settings.speechFactoryModules`, `autospawn=False`, `SSML.markupText`).

### 2.4 Desktop/session interfaces not present

- **No D-Bus/Spiel service.** `go.mod` has no D-Bus dependency; `internal/spiel`
  was deleted in Phase 1 (`DESIGN_PHASE1.md:1054`). Orca 48.1 still ships a
  `spiel.py` backend; GNOME/Spiel clients cannot reach voicego.
- **No AT-SPI requirement:** Orca is the AT-SPI consumer and speaks through
  libspeechd; voicego does not need to register on the AT-SPI bus. That part
  of the architecture is fine.
- **No speech-dispatcher config compatibility.** `speechd.conf` is not read:
  this host's `DefaultLanguage ru`, `AudioOutputMethod pulse`, `SymbolsPreproc`
  dictionaries and `Include "clients/*.conf"` client rules have no effect on
  voicego. Migration means rewriting config into voicego TOML and accepting
  different symbol/punctuation preprocessing.
- **No desktop integration artifacts:** no `.desktop`, `environment.d` drop-in,
  D-Bus activation, portal, or PAM limits file. Operators must export
  `SPEECHD_ADDRESS` in the session environment (e.g.
  `~/.config/environment.d/voicego.conf`) or rely on the broken add-on.

### 2.5 Compatibility matrix

Statuses are static-assessment results; "works" means the code path and client
source match the required framing/handshake. Items marked unknown were not
executed (read-only task).

| Client / scenario | Status | Notes |
|---|---|---|
| Python `speechd.SSIPClient` init (client name, client id, notifications) | **Works** | `HISTORY GET CLIENT_ID` and `SET NOTIFICATION` acks present; covered by `cmd/voicegod/integration_speechd_python_test.go`. |
| Python `speechd` `speak`, `set_rate/pitch/volume/language/synthesis_voice`, `list_output_modules`, `list_synthesis_voices` | **Works** | Reply framing matches `_recv_message`. `list_synthesis_voices(language=...)` is unfiltered (P-07). |
| Python `speechd` callbacks (700–703) for a normal utterance | **Works with caveats** | 701/702 race with 225 (P-02); events ignored if callback registered after event; unsolicited 5xx desyncs stream (P-01). |
| Python `speechd` `pause`/`resume`, `BLOCK`, `cancel(ALL)`, `set_spelling`, `set_cap_let_recogn` | **Broken/no-op** | Ack-only or engine ignores (P-04, P-06). |
| Python `speechd` `sound_icon`, `key` | **Broken semantics** | Spoken literally; wrong reply code for sound icon (P-08). |
| Orca 48.1 via `SPEECHD_ADDRESS` + stock speechdispatcherfactory | **Partial** | Basic speech/rate/pitch/volume/voice/language/module/SSML/marks work. Punctuation, capitalization style, pitch range, stop-all, add-on registration, failure recovery are broken/unknown as above. Live say-all not run; P-01/P-02 are real risks. |
| Orca 48.1 with in-tree `contrib/orca` add-on | **Broken** | O-01/O-02/O-03. |
| Newer Orca matched to `contrib/orca` API | **Unknown** | Add-on not tested against any Orca build; still missing `autospawn=False`, inherits wrong base class, hardens a non-standard socket path. |
| `spd-say "text"` (C libspeechd 0.12.0) | **Works with caveats** | Handshake uses same verbs; output module selection accepts known engines; rate/pitch/volume work. |
| `spd-say -C` / `spd-say -S` | **Broken** | `CANCEL ALL`/`STOP ALL` only cancel the spd-say session; does not stop Orca. |
| `spd-say -w` | **Unknown/at risk** | Uses END notification; P-01/P-02/P-03 can misorder or desync. C lib's tolerance for unsolicited 7xx when notifications are off is unverified. |
| `spd-say -I`, `-t`, `-R`, `-m`, `-s` | **Broken/no-op** | P-06/P-08. |
| `spd-say -o <unknown>` | **Differs from upstream** | voicego returns 422 at SET; upstream 216 then 502 at SPEAK (P-05). |
| `spd-say -L`, `-O` | **Works** | Module list = engine names; voice list TAB-separated `249-...` lines. |
| Other C libspeechd clients | **Unknown** | Same protocol; C library framing/event tolerance not live-tested. |
| speech-dispatcher tools/config (`spd-conf`, `speechd.conf`, `clients/*.conf`, symbols preprocessing) | **Not supported** | Own TOML config; no import path. |
| Spiel D-Bus clients (`org.freedesktop.Speech.Provider`) | **Not supported** | Removed/never shipped. |
| PipeWire desktop via ALSA `default` | **Likely works; unknown latency** | Host maps ALSA default to PipeWire; no native PW/Pulse sink; period/buffer negotiation on PW untested (A-01/A-05). |
| Pulse-only desktop without ALSA-Pulse plugin | **Broken/unknown** | No pulse sink; ALSA `default` may not reach Pulse mixer. |
| JACK2 desktop (`jackd`) | **Works on owner stack; no restart recovery** | Direct libjack client, SRC, mlock; no server-shutdown handling or fallback (A-03). |
| PipeWire-JACK (`pipewire-jack`) | **Unknown** | Package absent on host; default ports assume `system:playback_1/2`; server-open semantics differ per `PHASE2_AUDIO_NOTES.md:496-507`. |
| systemd user service as shipped (`voicegod.service`) | **Broken** | Removed CLI flags (S-01); socket path/sandbox conflict (S-02). |
| systemd user service hardened unit | **Broken/suspect** | Wrong config filename, `pkill -f`, strict sandbox unverified/unexplained (S-02/S-05). |
| systemd socket activation (`voicegod.socket`) | **Broken** | No `LISTEN_FDS` handling; listener unlinks systemd's socket (S-03). |
| SELinux enforcing / AppArmor kiosk | **Unknown/no policy shipped** | No policy/profile or docs (S-14). |

---

## 3. Audio stack (ALSA / JACK / PipeWire / Pulse)

### A-01 — PipeWire/Pulse: only ALSA-default and direct JACK exist

- Sinks registered: `alsa`, `jack2`, `null` (`internal/sink/factory/factory.go`).
  Upstream speech-dispatcher's audio tree contains `alsa`, `libao`, `nas`,
  `oss`, `pipewire`, `pulse` (`PHASE2_AUDIO_NOTES.md:16-18`). There is no
  native PipeWire or PulseAudio sink here.
- On Debian 13 with `pipewire-alsa` installed, `/etc/alsa/conf.d/99-pipewire-default.conf`
  makes ALSA `default` resolve to `type pipewire`, so the ALSA sink
  (`configs/outputs/alsa.toml:20`, `plugins/output/alsa/backend_alsa.go:76-90`)
  should route through PipeWire on a standard desktop. This is indirect: it
  depends on `pipewire-alsa` (or `libasound2-plugins` + `pulse` in
  `~/.asoundrc`) being installed and on `$XDG_RUNTIME_DIR`/session bus being
  visible. Minimal/kiosk installs without the ALSA plugin, or PulseAudio
  systems without ALSA-Pulse, may bypass the mixer or fail to open `default`.
- The user's existing speechd config selects `AudioOutputMethod pulse`; voicego
  ignores it. Recommendation: document a supported audio matrix and either add
  a native PipeWire sink (libpipewire) or explicitly support ALSA-default →
  PipeWire/Pulse as the compatibility path.
- The ALSA config still declares the ALSA sink REQUIRED
  (`configs/voicego.toml.example:162`, `docs/CONFIG.md:131`) but `main` never
  calls `config.Validate` (see S-10), so a JACK-only or misconfigured deploy
  starts with no ALSA sink and fails later at SPEAK.

### A-02 — Device selection, hotplug, and default-device changes

- The only device knob is `device = "default"` (or any ALSA PCM string) in
  `configs/outputs/alsa.toml:20`; there is no CLI/SSIP way to list or pick
  devices, and no PipeWire/Pulse node selection.
- The dispatcher caches one opened sink per `(output_module, format)`
  (`internal/dispatch/sink.go:44-79,158-240`). On ALSA `-ENODEV` the sink
  returns `ErrDeviceGone` (`plugins/output/alsa/backend_alsa.go:581-582`) and
  the dispatcher invalidates the cache (`internal/dispatch/triple.go:550,855`;
  `internal/dispatch/sink.go:393-419`), so an unplugged device recovers on the
  next SPEAK after reopen/backoff. Good.
- A *default device change* (Bluetooth headset, HDMI, PipeWire default sink
  switch) while a cached PCM is open is not observed: the ALSA handle stays on
  the old node until an error. Whether PipeWire's `playback_node "-1"` moves
  an existing stream on default change is unverified and should not be relied
  on.
- ALSA period/buffer targets are 10 ms/30 ms at the first stream's rate
  (`configs/outputs/alsa.toml:22-27`). PipeWire's quantum is commonly
  1024/48 kHz ≈ 21 ms; the backend snaps via `_near` and retries `plug:`
  (`backend_alsa.go:76-90,194-238`), but achieved geometry and xrun behavior on
  PipeWire are unmeasured. A live PipeWire profile test is required.
- The ALSA drain path adds a 3×buffer silence pad (`ALSA_ARTIFACTS.md:144-215`);
  on the owner's dmix stack this is ~128 ms of tail before END. Fine for
  comprehension but adds noticeable "speech end → next focus" latency; verify
  against PipeWire buffer size.

### A-03 — JACK: RT bug fixed, server-restart recovery missing

- The JACK2 RT heap-corruption diagnosis (`JACK_RT_BUG.md`) is reflected in
  current code: the C process callback is pure C, the writer sets an atomic
  `active` gate, and no `jack_ringbuffer_reset` runs while activated
  (`plugins/output/jack2/backend_jack.go:23-195,412-418`). No remaining
  reset-vs-RT-reader race was found statically.
- There is **no `jack_on_shutdown` / session / sample-rate callback** registered
  (`plugins/output/jack2/backend_jack.go:240-380`). If jackd (or pipewire-jack)
  restarts, the client becomes inactive; local ringbuffer writes still succeed
  until `Drain` times out or write errors surface, with no explicit
  invalidate/reopen-on-rate-change. For an always-on daemon this is a real
  recovery gap.
- Default auto-connect ports are hardcoded `system:playback_1/2`
  (`plugins/output/jack2/config.go:94-98`). This matches the owner's JACK2
  stack but may not match PipeWire-JACK graphs (package absent on host).
- If JACK is down at Open, `jack_client_open` uses `JackNoStartServer`
  (`backend_jack.go:162-168`) and returns an error → synchronous SPEAK failure
  (502). There is no automatic fallback to the ALSA sink; the operator must
  switch config.
- RT hygiene: `jack_ringbuffer_mlock` failure only warns; the client thread RT
  priority is granted by libjack/JACK2. No systemd unit sets `LimitMEMLOCK` or
  `LimitRTPRIO`; `PHASE2_AUDIO_NOTES.md:384` documents an `/etc/security/limits.d`
  rtprio 95 / memlock unlimited for jackd, which user services may not inherit.
  Verify per-desktop and add unit limits or document a `JACK_NO_REALTIME`
  fallback.
- JACK is not built by default unless `jack_real` is set; `Makefile:27-31`
  builds voicegod with `alsa_real,jack_real`, so the shipped unit requires
  libjack and libasound at build time (fine for real installs, but packaging
  needs explicit deps).

---

## 4. Packaging, systemd, and operations

### 4.1 Concrete deployment defects

| ID | Sev | Location | Finding |
|---|---|---|---|
| S-01 | H | `contrib/systemd/voicegod.service:9`; `cmd/voicegod/main.go:58-60` | Unit runs `voicegod -f -audio auto -log ...`; v2's flags are only `-config`, `-shutdown-grace`, `-lint`. `flag.Parse` exits 2 on `-f`; `Restart=on-failure` loops. The unit is a v1 leftover. |
| S-02 | H | `configs/voicego.toml.example:43`; `contrib/systemd/voicegod.service:24,26`; `contrib/systemd/voicegod.service.hardened:100`; `cmd/voicegod/main.go:588-600`; `README.md:257`; `docs/DEPLOYMENT.md:130`; `docs/LISTENING.md:79` | Four path/name conventions: config example/DEPLOYMENT/LISTENING use `$XDG_RUNTIME_DIR/voicego.sock`; README/unit/Orca add-on use `$XDG_RUNTIME_DIR/voicego/voicego.sock`; hardened ExecStart uses `%h/.config/voicego/voicegod.toml`; default search is `.../voicego/voicego.toml`. Under the unit's `ProtectSystem=strict` + `ReadWritePaths=%h/.local/state/voicego %t/voicego`, the flat `%t/voicego.sock` path is outside the writable set → bind fails (EROFS). Unit `ExecStart=%h/.local/bin/voicegod -config /etc/voicego/voicego.toml` (DEPLOYMENT:87) is readable but a user service editing `/etc` is awkward; no user example config exists. |
| S-03 | H | `contrib/systemd/voicegod.socket:3-7`; `internal/transport/unix.go:41-69`; `cmd/voicegod/main.go` | Socket activation is advertised (`systemctl --user enable --now voicegod.socket`) but voicegod has **no `LISTEN_FDS`/`sd_listen_fds` handling**. With a socket unit, systemd owns/binds `%t/voicego/voicego.sock`; voicegod starts and `UnixTransport.Listen` calls `os.Remove(t.path)` then binds its own socket, unlinking the systemd socket file and breaking activation. `PartOf=voicegod.service` also stops the socket whenever the service stops, removing the restart-connection window that would actually help. Either implement fd activation or remove the socket unit from docs. |
| S-04 | H | `internal/transport/unix.go:55-69` | The UNIX listener unconditionally removes whatever is at the configured path before binding. A second instance (manual run + systemd unit, or an operator command using the production path) silently unlinks the live daemon's socket; existing clients keep their connected fd, new clients get ENOENT and may autospawn upstream speech-dispatcher (O-04). There is no lock file / “already bound” probe. For an always-on a11y daemon add an `flock` lockfile next to the socket (or probe-connect before unlink) and fail loudly. |
| S-05 | H | `contrib/systemd/voicegod.service.hardened:86,92` | `ExecStartPre=-/usr/bin/pkill -f %h/.local/libexec/voicego/voicego-engine-` kills by process-name/path across the user's processes; it conflicts with the project safety rule and can kill engine children of a live instance or a debugging/test daemon. Root cause is engine children having no `Pdeathsig`/process-group ownership (architect F-09); fix there (`internal/plugin/config.go`) rather than with `pkill`. `sleep 1` is a symptom too. |
| S-06 | M | `contrib/systemd/voicegod.service*`; `cmd/voicegod/main.go` | No `Type=notify` / `sd_notify` READY or `WATCHDOG`, no watchdog/health integration; systemd reports active immediately at exec while eager engine handshake/warmup is still running (`main.go:155-160, 365`). No `RuntimeDirectory=`/`StateDirectory=`; state dirs are created manually in docs. `After=sound.target`/`Wants=sound.target` have no effect in a systemd user manager. Order after user `pipewire.service`/`wireplumber.service`/`pipewire-pulse.service` (or none) instead. `Restart=on-failure` with default start-limit can give up on config-error loops; document/configure start limit and alerting. |
| S-07 | M | `contrib/systemd/voicegod.service:28-29`; docs | `MemoryHigh=256M`, `MemoryMax=512M` apply to the whole user cgroup, including all four engine subprocesses and piper's onnxruntime models/preloaded voices (~50 MiB per voice per `cmd/voicego-engine-piper/config.go` comments). Under the four-engine eager config this is tight; MemoryMax can OOM-kill the whole speech stack. Tune per engine set or split scopes. No `LimitNOFILE` (default may be 1024 vs `max_connections=1000`), no `LimitMEMLOCK`/`LimitRTPRIO` for JACK, no `RestrictAddressFamilies`/`ProtectKernelLogs` guidance. The hardened unit's comment says strict sandboxing broke the go-plugin handshake, but the shipped unit still enables `ProtectSystem=strict`/`ProtectHome=read-only`; this contradiction needs a systemd re-verification. |
| S-08 | M | `README.md:250-258`; `docs/DEPLOYMENT.md:120-130`; `contrib/systemd/README.md`; `contrib/systemd/voicegod.service:9` | v2 logs only to stderr (journald); there is no `-log`/file logging, yet docs and the unit mention `~/.local/state/voicego/voicegod.log`. journald rotation is the right story; delete stale file/log instructions. `SIGUSR2` pprof bundles write predictable filenames under `/tmp` (`main.go:605-620`); consider `$XDG_STATE_HOME/voicego` or `O_EXCL` for hardened kiosks. |
| S-09 | M | `Makefile:11-17,94-116,165-185`; `configs/`; `contrib/` | `make install` installs only binaries + engine example TOMLs into `$(PREFIX)/libexec/voicego`; it does **not** install `configs/voicego.toml.example`, sink configs, systemd units, Orca add-on, man pages, shell completions, or docs. Example config hardcodes `/etc/voicego/...` and `/usr/libexec/voicego`, so the documented `PREFIX=$HOME/.local` install cannot start without hand-editing every path. `configs/outputs/jack2.toml` is referenced (`configs/voicego.toml.example:170`, `docs/LISTENING.md:116`, `docs/DEPLOYMENT.md:185`) but does not exist. `contrib/voicegod.example.json` is a stale v1 config. No `.deb`/RPM/PKGBUILD, no SELinux/AppArmor policy. |
| S-10 | M | `cmd/voicegod/main.go:94-125,129,435`; `cmd/voicegod/lint.go`; `docs/CONFIG.md` | `config.Validate` is never called by `main` or `-lint` (architect F-07). Platform consequences: invalid TCP plain policy/limits, missing transports (caught later only by `server.New:151`), unknown `defaults.output_module` (fails at SPEAK as 502), and ALSA-required rules are not enforced at boot. A `voicegod -lint` pre-start check is available but checks only engine catalogs/default names, not transport/sink schema. |
| S-11 | M | `docs/DEPLOYMENT.md:298`; `docs/CONFIG.md:188`; `docs/MIGRATION.md:5,117` | `spd-say -S unix_socket:... 'hello'` is wrong: `-S` is `--stop` (verified), and `spd-say` has no address flag; the smoke test should set `SPEECHD_ADDRESS`. `CONFIG.md` says RHVoice warmup is not wired while `LISTENING.md:29,98,312` says it is. `MIGRATION.md` says (`LIST VOICES` 247) while code uses 249 for `LIST VOICES` and 247 for `LIST LANGUAGES`. |
| S-12 | M | `cmd/voicegod/main.go:86,394-412`; `internal/server/server.go:404-450`; `internal/dispatch/dispatch.go:466-482` | Restart/upgrade is not speech-preserving: SIGTERM cancels `rootCtx`, `Server.Shutdown` closes sessions, and `Dispatcher.Shutdown` calls `cancelClient` on every worker (cancels in-flight synthesis/audio). `-shutdown-grace` bounds teardown, not completion. Orca's stock factory reconnects on the next `SSIPCommunicationError` and re-runs `_init`, but C clients may not; the reconnect lands in the autospawn window (O-04). Socket activation with fd passing, or lingering socket + drain-current-utterance, is the strategic fix. |
| S-13 | L | `cmd/voicegod/main.go:263-296` | Only mTLS cert/revoked-set hot-reload exists (SIGHUP when `tlsMgr != nil`). Root config, engines, sinks and voices are restart-only; no SIGHUP reload or config note in the operator docs. |
| S-14 | M | `internal/transport/unix.go:49,65` | Socket file is chmod 0600 (good) and on `/run/user/<uid>` the 0755 parent is protected by the 0700 runtime dir. If an operator points the socket into `/tmp` or a shared dir, the parent is 0755. No SELinux/AppArmor policy: on enforcing Fedora/RHEL/kiosk systems, a system-wide service needs labels for the UNIX socket, `/dev/snd`, plugin exec, espeak/RHVoice data and model paths; no documentation or unit examples exist. |
| S-15 | L | `docs/DEPLOYMENT.md:294-300`; `contrib/systemd/README.md` | No operational runbook for upgrade/rollback without losing speech, no health probe example (`X-PING`), no journald field/log-level guide, no `X-CAPABILITIES` version/build reporting in `voicegod -lint`, no man pages/completions. |

### 4.2 What is already solid

- UNIX socket mode 0600, per-user runtime path, env expansion at load.
- mTLS (TLS 1.3, revocation, auto-reload) is well specified; irrelevant to
  local Orca but a strong kiosk/fleet option.
- Engine crash isolation and DEAD→503 design is valuable for always-on use.
- Text SSIP remains the default; binary framing is opt-in via `0xAA 'V' 'G'`
  and cannot be triggered by a stock text client (`BINARY_SSIP.md`).
- Logs go to stderr/journald (no rotation burden) and engine children are
  intended to be managed under the voicegod cgroup (`KillMode=mixed`).

---

## 5. Platform readiness checklist (2026/2027 desktop)

Use this as the acceptance checklist for "can a blind user replace
speech-dispatcher with voicego on a current Linux desktop".

### SSIP / clients

- [ ] Text-mode async failures never emit non-7xx lines; failure surfaces as
      a 7xx event (e.g. 703) or a documented protocol-safe mechanism (P-01).
- [ ] `225-<id>` is always written before any `701`/`702`/`703` for that id
      (P-02).
- [ ] `SET NOTIFICATION` is honoured per event per session; no unexpected 7xx
      to unsubscribed clients (P-03).
- [ ] `STOP` stops current only; `CANCEL` discards queue; scopes `SELF`/`ALL`
      and `<msg_id>` work for all clients (P-04).
- [ ] `PAUSE`/`RESUME` actually pause/resume audio and emit 704/705, or are
      documented/negotiated as unsupported (P-04).
- [ ] `BLOCK BEGIN/END` groups messages atomically or is explicitly rejected.
- [ ] `PUNCTUATION`, `CAP_LET_RECOGN`, `PITCH_RANGE`, `VOICE_TYPE`, `SPELLING`
      are applied per request or return a clear error (P-06).
- [ ] `CHAR`/`KEY`/`SOUND_ICON` have real semantics (key names, icons, 226).
- [ ] `LIST SYNTHESIS_VOICES` filters by language/variant (P-07).
- [ ] Language matching is BCP-47 case-insensitive and region/primary-tag
      aware (P-09).
- [ ] `HISTORY` beyond CLIENT_ID is either implemented or explicitly scoped.
- [ ] Error-code family decision (3xx vs 4xx) implemented and documented
      (P-05).
- [ ] `SET OUTPUT_MODULE` behaviour for unknown names matches the documented
      compatibility decision; `GET OUTPUT_MODULE` never returns empty for a
      default session.

### Orca / desktop

- [ ] Orca 48.1-compatible add-on (or documented stock-factory + env path)
      loads on Debian 13; `getFactoryName`/`getSpeechServers`/`getVoiceFamilies`/
      `getOutputModule`/`setOutputModule` present; no `speech_manager` import
      (O-01/O-02).
- [ ] Add-on/factory disables autospawn (`autospawn=False` for Python; for C
      clients, document `DisableAutoSpawn` or `SPEECHD_CMD` wrapper) (O-03/O-04).
- [ ] `SPEECHD_ADDRESS` documented via `environment.d`/systemd user
      environment, not only shell rc.
- [ ] Live Orca say-all/focus/keyboard echo/char/spelling test matrix passes
      (including process restart during speech).
- [ ] speech-dispatcher config compatibility story (ignore vs import) stated;
      symbol/punctuation preprocessing parity or known-limitations list.
- [ ] D-Bus Spiel decision (support or explicitly out of scope).
- [ ] Documentation stops claiming "100% Orca compatibility" until the matrix
      above is true.

### Audio

- [ ] PipeWire desktop (Debian 13 + `pipewire-alsa`; Fedora/Arch variants) live
      test: ALSA `default` open, achieved period/buffer, first-chunk latency,
      cancellation, xruns, tail pad, ENODEV/hotplug, default sink change.
- [ ] Decide native PipeWire/Pulse sink vs supported ALSA-default route; add
      `pulse`/`pipewire` only if ALSA-default is not reliable across distros.
- [ ] Device selection story (ALSA PCM via config; PipeWire node; Pulse sink)
      and sample config for JACK2 (currently missing).
- [ ] JACK server shutdown/restart recovery and rate-change reopen; optional
      fallback to ALSA; PipeWire-JACK test.
- [ ] RT/memlock limits documented and applied for user services; ringbuffer
      mlock failure alerting.
- [ ] BLUETOOTH/USB hotplug and PipeWire device-follow behavior tested.

### systemd / operations

- [ ] `voicegod.service` uses existing v2 flags, consistent config path and
      socket path; strict sandbox verified (S-01/S-02/S-07).
- [ ] Socket activation either implemented with `LISTEN_FDS` fd passing or
      removed; `voicegod.socket`/`PartOf` aligned (S-03).
- [ ] Single-instance lock; never unlink a live socket (S-04).
- [ ] No `pkill -f`; engine children have `Pdeathsig`/cgroup cleanup; restart
      storm handled (S-05/S-06).
- [ ] `sd_notify` READY + watchdog (or documented health probe) and user-unit
      ordering after PipeWire/JACK (S-06).
- [ ] `config.Validate` wired into boot and `-lint`; unit can run lint
      pre-check (S-10).
- [ ] Restart/upgrade semantics for active speech documented and tested; socket
      remains available during restart (socket activation) (S-12).
- [ ] Logging docs match journald; pprof temp-path hygiene (S-08).
- [ ] Packaging: install root/sink configs, units, sample JACK config, Orca
      add-on, man pages, completion; user vs system split; SELinux/AppArmor
      notes (S-09/S-14).

---

## 6. Prioritized fixes

### Fast wins (hours to ~2 days)

1. **Stop bare text `5xx` asynchronous errors (P-01).** On text sessions emit
   a terminal `703 CANCELED` event for the msg id (or log-only) instead of an
   unsolicited 5xx; keep an error cause in logs. Add a regression test against
   the Python `speechd` client: SPEAK to a dead engine followed by `GET RATE`
   must not desync.
2. **Write `225` before enqueue or gate events until `225` is queued (P-02).**
   Reserve msg id, queue `replyQueued` on `writeCh`, then enqueue; on enqueue
   failure emit the error reply after. Add a stub test asserting wire ordering.
3. **Honour `NOTIFICATION` (P-03).** Parse the 6 event names + `on/off`/`all`
   per session; emit only subscribed 7xx. Confirm with C libspeechd/spd-say.
4. **Implement scopes and stop/cancel semantics (P-04).** Track sessions so
   `STOP ALL`/`CANCEL ALL` stop all clients; make `STOP` current-only;
   wire `CANCEL <id>` to the existing `Dispatcher.CancelMessage`. Return a
   clear error or implement `PAUSE`/`RESUME`/`BLOCK`.
5. **Fix the systemd units and socket-path convention (S-01/S-02).**
   One canonical path (`%t/voicego/voicego.sock` matches README/unit; update
   config example, DEPLOYMENT, LISTENING), `ExecStart` with `-config`, matching
   `ReadWritePaths`, `RuntimeDirectory=voicego`, user-config path
   `~/.config/voicego/voicego.toml`; remove `-log`/file-log docs.
6. **Make socket activation honest (S-03).** Either implement inherited-fd
   support (little code: `unix.LISTEN_FDS` → `net.FileListener`, skip
   unlink/bind) or delete `voicegod.socket` from docs/contrib. Implementing it
   also solves restart/autospawn resilience; combine with S-04 lock.
7. **Single-instance lock and safe bind (S-04).** Add `flock` lockfile next to
   socket; probe existing socket before unlinking; never remove a live socket.
8. **Orca 48.1 path (O-01/O-02/O-03).** Quickest: document/ship a tiny
   Orca-48.1-compatible wrapper (camelCase methods, patch
   `orca.settings.speechFactoryModules`, `SSML.markupText`, `autospawn=False`)
   or explicitly bless `SPEECHD_ADDRESS` + stock factory; fix README's
   non-existent `../voicego-orca` reference. Always pass `autospawn=False` in
   the add-on and document `DisableAutoSpawn` in speechd.conf for C clients.
9. **Apply or reject per-session parameters (P-06).** Cheapest correct step:
   forward `PitchRange`/`CapLet`/`VoiceType` in `SynthRequest` and implement in
   espeak-ng/espeak/rhvoice; make engines use `req.GetPunctuation()` and
   `GetSpelling()` when present (fallback to config); map symbolic
   `VOICE_TYPE` in the host. Otherwise return explicit 3xx/4xx.
10. **Language normalisation (P-09).** Lower-case language tags and compare
    primary tags in `hasLanguage`/`defaultVoiceForLanguage`; do not overwrite a
    valid primary-tag language with the plugin default.
11. **Fix docs and sample configs (S-08/S-09/S-11).** Correct `spd-say`
    smoke test, add `configs/outputs/jack2.toml`, add `docs` note on journald,
    fix LIST/247 and warmup contradictions, remove stale
    `contrib/voicegod.example.json` or mark v1.
12. **Install configs/units from Makefile (S-09).** Add `install-config` /
    `install-systemd-user` / `install-orca` targets; keep `/etc` vs
    `~/.config` selectable; install sink configs and docs.

### Later / strategic

1. **Native PipeWire (and Pulse) sink or formally supported ALSA-default
   matrix.** Measure PipeWire period/latency/xrun with ALSA-default first;
   add `plugins/output/pipewire` (libpipewire) if it is not reliable across
   distros (A-01/A-02/A-05).
2. **Audio device lifecycle:** PipeWire/Pulse node selection, default-sink
   follow, hotplug tests, JACK `jack_on_shutdown` + reopen/reconnect, fallback
   to ALSA, PipeWire-JACK validation (A-02/A-03).
3. **Zero-downtime restart/upgrade:** socket activation fd passing, drain
   current utterance on SIGTERM or documented policy, session persistence
   expectations for C clients (S-03/S-12).
4. **systemd readiness/watchdog** (`sd_notify` READY/WATCHDOG, health probe),
   `LimitRTPRIO`/`LimitMEMLOCK`/`LimitNOFILE`, cgroup memory profiling with all
   engines/piper loaded (S-06/S-07).
5. **Full SSIP conformance:** `LIST SYNTHESIS_VOICES` filters,
   CHAR/KEY/SOUND_ICON, PAUSE/RESUME/BLOCK, HISTORY, 4xx→3xx canonicalisation
   decision/profile (P-05/P-07/P-08/P-10).
6. **speech-dispatcher compatibility layer:** optional importer for
   `speechd.conf` defaults (`DefaultLanguage`, `DefaultModule`, client rules)
   or a documented migration tool; symbol/punctuation preprocessing parity if
   required for existing users.
7. **Orca upstream-quality integration:** maintained add-on/factory process,
   proper Orca 48/49+ compatibility matrix, preference UI behavior, voice
   family metadata (`variant="none"` handling), key/cap/punctuation parity.
8. **D-Bus Spiel (optional):** only if desktop apps/AT-SPI stacks require it;
   decide explicitly rather than leaving a stub/delisted feature ambiguous.
9. **Distribution packaging and confinement:** deb/RPM/Arch/Flatpak, man
   pages, shell completion, SELinux/AppArmor guidance, user vs system units,
   upgrade tests.

---

## 7. Evidence and references

### Read-only commands run (selection)

- `cat`/`grep`/`sed` on repo sources and docs listed below.
- `strings`/`nm -D`/`ldd` on `/usr/lib/x86_64-linux-gnu/libspeechd.so.2`,
  `/usr/bin/spd-say`, `/usr/bin/speech-dispatcher`.
- `/usr/bin/spd-say --help`.
- Read `/usr/lib/python3/dist-packages/speechd/{client.py,paths.py}` and
  `/usr/lib/python3/dist-packages/orca/{speech.py,speechdispatcherfactory.py,speechserver.py,settings.py,settings_manager.py,speech_and_verbosity_manager.py,orca_gui_prefs.py}`.
- Read `/etc/speech-dispatcher/speechd.conf`,
  `~/.config/speech-dispatcher/speechd.conf`, `/etc/alsa/conf.d/99-pipewire-default.conf`,
  `/usr/include/speech-dispatcher/libspeechd.h`.
- `dpkg -l` (versions), `ls` on host audio/D-Bus/runtime paths.

No build, test, daemon, service, audio, or session-bus mutation command was run.

### Key file references

- SSIP session handlers: `internal/server/session.go:796-905` (verb switch),
  `:907-1082` (SET), `:1085-1140` (GET), `:1152-1201` (SPEAK),
  `:1217-1460` (enqueue/catalog fallback), `:1464-1660` (HISTORY/LIST),
  `:1930-2006` (events/errors).
- Wire codes and errors: `internal/ssip/codes.go:9-148`;
  `docs/WIRE_DIVERGENCES.md:11-63`.
- Engine request contract: `internal/dispatch/triple.go:399-412`;
  `pkg/api/engine/v1/engine.proto:160-171`; engine punctuation/capitals usage:
  `cmd/voicego-engine-espeak-ng/engine.go:212-220`,
  `cmd/voicego-engine-espeak/engine.go:167-175`,
  `cmd/voicego-engine-rhvoice/engine.go:655-661`.
- Catalog matching: `internal/server/enginedir.go:103-253`;
  `internal/plugin/catalog.go:71-165`;
  `cmd/voicego-engine-espeak-ng/catalog.go:1-110`.
- Orca add-on: `contrib/orca/{README.md,orca-customizations.py,voicegofactory.py}`;
  `README.md:304-321`.
- Audio: `configs/outputs/alsa.toml`; `configs/voicego.toml.example:38-50,162-172`;
  `plugins/output/alsa/{backend_alsa.go,writer.go,recovery.go,config.go}`;
  `plugins/output/jack2/{backend_jack.go,config.go,monitor.go}`;
  `internal/dispatch/sink.go`; `PHASE2_AUDIO_NOTES.md:1-60,143-162,370-410,480-515`;
  `ALSA_ARTIFACTS.md`; `ALSA_ECHO.md`; `JACK_RT_BUG.md`.
- Deployment/systemd: `contrib/systemd/{README.md,voicegod.service,voicegod.service.hardened,voicegod.socket}`;
  `cmd/voicegod/main.go:54-125,155-180,263-300,365-435,583-600`;
  `internal/config/{load.go,validate.go}`;
  `internal/transport/unix.go:41-115`;
  `internal/server/server.go:142-208,251-324,404-450`;
  `internal/dispatch/dispatch.go:335-504`;
  `Makefile:1-40,94-185`;
  `docs/{DEPLOYMENT.md,CONFIG.md,LISTENING.md,MIGRATION.md,ROADMAP.md}`.

### Explicit unknowns to resolve with live tests (outside this read-only pass)

- PipeWire ALSA-default open: achieved rate/period/buffer, first-chunk
  latency, xrun/cancel/tail behavior, default-sink switch.
- C libspeechd 0.12.0 behavior with unsolicited 5xx and with unsubscribed 7xx.
- Real Orca 48.1 say-all / key echo / char / punctuation / capitalization
  under voicego with and without the Python client's autospawn window.
- JACK2 server restart behavior and PipeWire-JACK graph port names.
- User-service RT priorities and memlock under `systemd --user` with/without
  limits.conf.
