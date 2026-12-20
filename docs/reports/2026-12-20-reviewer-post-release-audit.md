# Post-release stability and plugin-contract audit (v2.2 wave)

- Date: 2026-12-20
- Reviewer: reviewer (adversarial)
- Scope: branch `feat/v2.2`, HEAD `c4d25f4` (tag `voicego-v2.1.0`, clean tree).
- Mode: read-only code/report/test inspection. No daemon, audio device, signal or
  production path was touched; no code was edited.
- Commands run (local toolchain from `.envrc`, Go 1.26.12, available RAM 8 GiB):
  - `go list -deps ./pkg/sdk/engine ./pkg/api/engine/v1` / import greps (plugin
    public API feasibility, see §3).
  - `go test -shuffle=on -count=1 ./internal/ssip ./pkg/sdk/engine` ->
    `ok voicego/internal/ssip 0.007s`, `ok voicego/pkg/sdk/engine 1.150s`.
  - No full race run; CI `test` job runs `make test` + `make race` and was green
    at HEAD.

## 1. Summary

**P0: none.** The hard invariant holds (only `voicego-engine-*` binaries link TTS
libraries; `voicegod` has no TTS dependency; `make verify-ldd` is part of
`make gate` and CI). Prior-round must-fixes (release packaging M1/M2, TLS
session exclusion, prewarm format pin, arbiter underrun sampling, shutdown phase
bounds, chunker first-chunk rule for PCM-first engines) are present.

Residual real defects cluster in three areas:

1. **PCM format/capability contracts advertised by the engine protocol are not
   enforced or honored by the host and native sinks.**
2. **Bounded-shutdown expiry is reported as daemon failure (exit 1).**
3. **Hardening gaps on text SSIP input/catalog output and a few SDK/lifecycle
   edges.**

Prioritized list: §2 (real defects), §4 (nice-to-haves/doc/nits), §5 (deferred).

## 2. Prioritized defects

### P1-1 PCM format contract broken end-to-end (host + ALSA/JACK)

- **Files:**
  - `internal/dispatch/synth_grpc.go:32-39` — `pcmFormatToSink` maps every
    non-`PCM_F32LE` enum value to S16LE; unknown enum values are silently
    interpreted as S16LE.
  - `internal/dispatch/synth_grpc.go:46-60` — `chunkFormat` defaults `rate<=0`
    to 22050 and `channels<=0` to 1 instead of rejecting malformed chunks.
  - `internal/dispatch/triple.go:1245-1251` — every chunk is converted and
    written individually; there is no check that rate/channels/format stay
    constant within an utterance.
  - `plugins/output/alsa/apisink.go:132-155`,
    `plugins/output/jack2/apisink.go:163-193` — `Write` only applies the input
    sample rate on the FIRST chunk of an utterance (`if !p.streamOpen`), and
    ignores `chunk.Format.Channels` and `chunk.Format.SampleFormat` entirely.
  - `plugins/output/alsa/alsa.go:43-55` — Open rejects anything except S16LE
    (channels 1..2); `plugins/output/jack2/jack2.go:87-114` rejects anything
    except mono S16LE.
- **Contract:** `docs/SPEC_V2.md:193-205` (host MUST reject unknown PCMFormat as
  synth failure), `:274-280` (mid-utterance rate change is synth failure),
  `:1380` (stub `f32le` is meant to exercise this), `docs/ENGINE_CONTRACT.md:91-115`.
- **Failure scenario:**
  1. A third-party engine advertises `DefaultFormat=F32LE` (valid protocol) and
     streams F32LE. Every SPEAK against ALSA or JACK fails sink open with
     `ErrFormatMismatch` -> 502/703, while the same engine works on `null`.
  2. An engine changes sample rate/format/channels mid-utterance (e.g. switches
     to a voice with a different native rate). Host does not fail; ALSA/JACK
     ignore the new rate after chunk 1 and reinterpret F32LE bytes as S16LE ->
     loud static / pitch-shifted speech. This is user-visible noise on a screen
     reader, not just a contract mismatch.
  3. An engine sending an unknown format enum (e.g. 2) is silently played as
     S16LE instead of being rejected.
- **Fix:** validate format/rate/channels in `chunkFormat` (reject unknown enum,
  zero/negative rate/channels, absurd channel counts) and return a synth error
  mapped to 502/703; in `streamChunks` pin the first chunk's format and fail the
  utterance on any change until a real conversion path exists. Either implement
  F32LE/stereo conversion (host or native sinks) or explicitly narrow the
  protocol contract to mono S16LE with a capability/format probe and reject
  unsupported formats at handshake. Add a host-side SSML strip/sanitize helper
  only if the task contract is changed, not as a silent workaround.
- **Effort:** M (validation + contract narrowing), L (full F32LE/stereo sink
  support).
- **Recommended tests:** fake engine emitting F32LE and stereo against
  real-headless ALSA/JACK and null; mid-utterance rate/format/channel mutation
  asserting 502/703 and no further sink writes; unknown enum rejection; unit
  tests at `chunkFormat` / `streamChunks`.

### P1-2 Engine capabilities are advertised but ignored by the host

- **Files:**
  - `internal/dispatch/triple.go:791,816,835,952` — `cancelPluginUtterance`
    sends the Cancel RPC unconditionally. `grep -rn SupportsCancel internal/
    --include='*.go'` finds only a test fixture
    (`internal/dispatch/routerfakes_test.go:49`). The host never reads
    `SupportsCancel`.
  - `internal/server/session.go:1994-2016` and `internal/dispatch/triple.go:680`
    — `SSML: settings.SsmlMode` is passed to the engine regardless of
    `SupportsSsml`. `cmd/voicego-engine-piper/sanitize.go:11-19` explicitly
    documents that piper only survives because it strips tags itself, as
    "belt-and-braces"; a third-party engine without that sanitizer speaks
    literal `<speak>`/`<mark>` markup.
  - `internal/dispatch/dispatch.go:826-833` — `acquireEngineGate` always builds
    a 1-slot semaphore; `ReentrantSynthesis` is never consulted (only a test
    asserts it). `examples/http_cloud/main.go:73-77` and
    `examples/skeleton/main.go:42-46` advertise `ReentrantSynthesis: true` and
    `SupportsCancel: false`; both claims are ignored.
  - `internal/server/enginedir.go:118-123` — unknown lazy engine
    (`ProtocolMinor==0 && Caps==nil`) is treated as `supportsVoiceType=true`,
    so the first cold SPEAK leaves `Voice=""` and drops `VOICE_TYPE`; after the
    catalog is cached, the host applies language/default fallback. This
    diverges from `docs/WIRE_DIVERGENCES.md:359-362` and `SSIP_VERBS.md:205-206`
    (skip substitution only when minor>=2 and caps.supports_voice_type).
  - `SupportsIndexMarks`, `SupportsProgress`, `SupportsSpelling` are also never
    checked by the host; only `SupportsVoiceType` (enginedir) and
    `DefaultFormat` are read.
- **Failure scenario:**
  1. `SupportsSsml=false` engine selected via an Orca/SSIP client with
     `SET SELF SSML_MODE on`: literal SSML tags are spoken aloud.
  2. `SupportsCancel=false` raw gRPC plugin embedding
     `UnimplementedEngineServiceServer`: every STOP gets an Unimplemented Cancel
     error logged as a plugin failure; with an engine that counts errors or a
     proxy, this is spurious error traffic. `SupportsCancel=true` engines still
     receive Cancel as expected.
  3. A cloud plugin advertising `ReentrantSynthesis=true` is serialized by the
     host semaphore, defeating parallel synthesis (performance/contract loss,
     not corruption).
  4. First SPEAK to a lazy minor-1 engine with `VOICE_TYPE` loses the requested
     voice/language resolution; second SPEAK behaves differently. Hard to
     reproduce, user hears the wrong voice once after daemon start.
- **Fix:** cache `Capabilities` in the router snapshot/Request; gate Cancel on
  `SupportsCancel`; gate SSML on `SupportsSsml` (host strips tags or sends plain
  text with an explicit documented degradation); derive engine gate concurrency
  from `ReentrantSynthesis` (or document serial-only and remove the claim from
  the SDK/examples); define and implement `SupportsIndexMarks`/`Progress`/
  `Spelling` gating; resolve the lazy `supportsVoiceType` divergence (either
  force metadata load before voice resolution on first SPEAK or document that
  unknown means delegated in `WIRE_DIVERGENCES.md`).
- **Effort:** M (capability plumbing + SSML strip), S (Cancel gate),
  M (lazy cold-start metadata).
- **Recommended tests:** capability matrix test with fake engine advertising
  each capability false/true; assert no Cancel RPC when false; assert no SSML
  markup in text sent when false; assert concurrent Synthesize when true and
  serialized when false; cold lazy SPEAK with VOICE_TYPE asserting documented
  fallback.

### P1-3 Expected shutdown grace expiry exits 1 (systemd failure state)

- **Files:**
  - `cmd/voicegod/shutdown.go:14-31` — non-positive budget produces an
    already-expired deadline; `:60-178` — `runPhase` sets `ok=false` on ANY
    non-nil error, including `context.DeadlineExceeded`.
  - `cmd/voicegod/main.go:720-727` — `if !ok { return errors.New("voicegod:
    shutdown phases failed") }` -> `main` exits 1.
  - `internal/server/server.go:564-600` — `DrainSessions` returns `ctx.Err()`
    when deadline expires even with zero active sessions.
  - `internal/dispatch/dispatch.go:617-660` — `Drain` returns `ctx.Err()` on
    expiry; `internal/plugin/supervisor.go:500+` — `Shutdown` returns
    `shutCtx.Err()` on expiry.
  - `contrib/systemd/voicegod.service:24-26` — `Restart=on-failure`,
    `SuccessExitStatus=0`.
- **Failure scenario:** An operator runs `systemctl --user stop voicegod` (or
  sends SIGTERM) while an utterance is active. Default grace is 5 s; session
  drain gets 20% (1 s). Any session still busy after 1 s returns
  `context.DeadlineExceeded`, `phases_ok=false`, exit code 1. With
  `-shutdown-grace <=0` (documented in `docs/CONFIG.md:428-462` as a force-abort
  mode), every phase deadline is already expired, so voicegod exits 1 even with
  zero sessions and zero speech. systemd records a failed unit; with
  `Restart=on-failure` an externally terminated daemon can be restarted by
  systemd immediately (the operator wanted it stopped). Tests currently encode
  this behavior (`cmd/voicegod/shutdown_test.go:215-224`,
  `shutdown_integration_test.go:75-246`).
- **Fix:** distinguish "grace budget exhausted during an intentional stop"
  (log at WARN, do not fail the process; exit 0 after bounded kill) from a
  genuine teardown error (e.g. sink close returned a real I/O error, engine
  shutdown failed). Consider treating context deadline errors from phases as
  expected when the overall shutdown context deadline was reached, and document
  the chosen exit-code contract in `docs/CONFIG.md` and ADR 0003. Alternatively
  add `SuccessExitStatus=1` only as a stopgap, but that hides real failures;
  prefer fixing the classification.
- **Effort:** S/M.
- **Recommended tests:** `run()` test with active utterance and default/short
  grace (exit 0, bounded elapsed); `-shutdown-grace 0` with zero sessions (exit
  0); injected real sink close error (exit 1); existing bounded-order test
  updated to distinguish deadline from real error.

### P2-1 TLS revoked-session reload blocks under reloadMu and writes raw 402

- **Files:** `internal/transport/tls.go:410-434` (`reloadRevoked` holds
  `reloadMu` while calling `closeRevokedSessions` at :433); `:441-459`
  (snapshots victims, then synchronously calls `s.closeRevoked()` for each
  while still inside `reloadMu`); `tls_transport.go:449-455` (`closeRevoked`
  sets a 2 s write deadline, writes raw `402 ERR CERTIFICATE REVOKED\r\n`
  directly to `*tls.Conn`, bypassing the session writer, then closes).
- **Failure scenario:** (a) A revoked client that does not read stalls
  `closeRevoked` up to 2 s per victim, blocking SIGHUP/file-watcher/interval
  reload (`tls.go:525-528`) and subsequently new revocations. (b) On a
  binary-framed mTLS session, the raw text `402` is injected mid-frame or
  between frames, corrupting the binary stream before close; on a text session
  it can interleave with a concurrent event/reply written by the session
  goroutine. Prior audit item TLS-2 remains open.
- **Fix:** release `reloadMu` before closing victims (snapshot set/victims under
  lock, close outside), close victims asynchronously with a bounded wait, and
  emit the 402 through the session writer (or simply close the connection with
  no wire message for binary sessions; document whether a notification is
  guaranteed). Ensure `deregisterSession` runs exactly once on close.
- **Effort:** M.
- **Test:** revoked TLS client that stalls reads; assert reload completes
  promptly, other sessions unaffected; binary-framed mTLS session receives no
  interleaved text; shutdown/reload race under `-race`.

### P2-2 Text SSIP DATA body is unbounded; engine/catalog metadata is unescaped

- **Files:**
  - `internal/ssip/parser.go:62-103` caps each line at `max_frame_size`
    (default 1 MiB, ceiling 16 MiB), but `parser.go:133-158` `ReadData`
    accumulates an arbitrary number of lines into a `strings.Builder` with no
    total cap. A text client can send millions of lines before `.` and OOM the
    daemon.
  - `internal/ssip/writer.go:20-32,47-70,95-122` writes reply/event text raw;
    only index marks are sanitized (`internal/server/session.go:2738-2750`).
  - Raw metadata reaches reply lines: `session.go:2226-2267`
    (`LIST SYNTHESIS_VOICES`, name/lang/variant), `:2452-2462` (`X-ENGINES`
    engine name), `:2496-2514` (`languageLines` code+name), `:2530-2587`
    (`X-VOICES` name/gender), `:2633` (`knownEnginesHint`);
    `internal/plugin/plugin.go:596-629` caches raw ListLanguages/ListVoices;
    `internal/config/validate.go:352-409` validates engine names only for
    non-empty/uniqueness, not charset/length.
- **Failure scenario:** (a) Local TCP/mTLS/UNIX client sends an oversized text
  SPEAK block -> unbounded memory growth -> daemon OOM (screen reader loses
  speech entirely). (b) A third-party engine returns voice name
  `"Alice\r\n250 OK"` or a config engine name containing CR/LF/control chars;
  text-mode clients see injected reply codes / desynced multi-line replies
  (binary framing has length protection, text framing does not). Huge names can
  also produce unbounded reply lines.
- **Fix:** add total `max_data_bytes` limit in `ReadData` (configurable under
  `[ssip.limits]`, return a 4xx/close per SSIP policy and test); sanitize and
  length-bound all metadata at catalog/config ingestion and/or in the writer
  (reject/strip CR/LF/C0, invalid UTF-8, max runes); validate engine name
  charset in config. Apply same bounds to `X-*` and `LIST SYNTHESIS_VOICES` and
  index marks.
- **Effort:** S/M.
- **Tests:** multi-line oversized SPEAK through a real session (not just the
  long single command line test in `internal/server/longline_test.go`); fake
  engine catalog names with CRLF/C0/huge strings; config engine name validation.

### P2-3 SDK chunker: leading Mark/Progress disables early first-chunk flush

- **Files:** `pkg/sdk/engine/chunker.go:163-182` — `mark()` and `progress()`
  both set `c.flushed = true` after emitting a pure event; `:108-117` — the
  first-PCM early-flush path is guarded by `if !c.flushed`; `:119-124` —
  steady state only emits when `len(buf) >= target` (default 20 ms); no timer.
  `emitChunk` at `:148-158` sets `flushed=true`, so the field is used for two
  different concepts (any chunk emitted vs PCM emitted).
  Affected callers include `examples/skeleton/main.go:90` (Mark("start") before
  PCM), SSML mark-at-offset-0 paths and engines that emit marks before audio
  (espeak/espeak-ng/RHVoice; stub 10 ms blocks at
  `cmd/voicego-engine-stub/engine.go:130-177`).
- **Failure scenario:** A short marked utterance emits Mark first; the first PCM
  is smaller than 20 ms and stays buffered until 20 ms accumulates or EOF. The
  first-chunk latency clock stops late (up to 20 ms), and for utterances under
  20 ms audio arrives only at stream close. Violates the ≤30 ms first-chunk
  target for marked speech.
- **Fix:** split `pcmFlushed` / `anyEmitted` (only PCM emission sets
  `pcmFlushed`; events can still be sent immediately), or set `flushed` only in
  `emitChunk`; optionally start a short first-chunk timer to bound latency for
  sub-target first PCM after an event. Document ordering semantics.
- **Effort:** S.
- **Tests:** chunker unit test: Mark then 5 ms PCM, assert first PCM emission
  happens immediately (not at close / not after 20 ms); Mark ordering existing
  test (`chunker_test.go:217-254`) extended with mark-before-PCM and progress
  before PCM.

### P2-4 Health watcher abandonment can inject a stale crash after respawn

- **Files:** `internal/plugin/plugin.go:656-728` (watcher sends crash via
  `select { case crashCh <- ...: case <-stop: }` at :691-694, :719-722, and
  panic recover :675-679); `:770-803` (`stopHealthWatcher`: closes stop, waits
  up to `healthPingTimeout`, kills client and waits another timeout, then
  abandons the watcher, clears fields, and drains `crashCh` once at :799-802).
- **Failure scenario:** A watcher stuck >2×ping timeout (e.g. go-plugin
  `Client()`/ping call blocked despite cancellation) is abandoned. Later it
  returns and its `select` has both `stop` closed and `crashCh` writable; Go may
  choose the send, leaving a stale crash queued after `stopHealthWatcher`
  drained. The manager processes it after a clean shutdown/respawn and
  restarts or marks dead a healthy new engine — an unexplained engine restart,
  potentially dropping current speech.
- **Fix:** give each watcher a generation token and have the manager ignore
  crash reports not matching the current generation; or make the watcher check
  an atomic "abandoned" flag and prioritize stop; or use a per-watcher crash
  channel owned by the generation. Do not drain blindly as the only guard.
- **Effort:** S/M.
- **Test:** inject a watcher that fails to exit within timeout, then let it send
  its crash after respawn; assert the stale crash does not trigger a restart /
  state transition. Race test.

### P2-5 SIGHUP terminates voicegod when mTLS is disabled

- **Files:** `cmd/voicegod/main.go:502-536` — `signal.Notify(hupCh, SIGHUP)`
  is installed only inside `if tlsMgr != nil`. Without mTLS, Go's default SIGHUP
  disposition terminates the process. `contrib/systemd/voicegod.service` has no
  `ExecReload`; `docs/MTLS_SETUP.md` only documents reload with TLS.
- **Failure scenario:** An operator or logrotate/init script sends SIGHUP to a
  non-mTLS voicegod (a common daemon reload convention); the daemon dies and,
  with `Restart=on-failure`, may restart, dropping active speech. Not a
  regression from v2.1, but a signal-handling stability gap.
- **Fix:** install a SIGHUP handler unconditionally: when TLS is enabled reload,
  otherwise log and ignore (or document that SIGHUP is fatal and ensure the
  unit/docs say so). Add `ExecReload` only if reload is meaningful.
- **Effort:** S.
- **Test:** `run()`/signal test without mTLS: send SIGHUP, assert daemon still
  serves; with mTLS, assert reload called.

### P2-6 SDK footguns and contract/helper gaps for third-party engines

See §3 for full enumeration. Highest-impact concrete items:

- `pkg/sdk/engine/cgo_executor.go:79-89` doc says second `Start` is an error
  returning `ErrExecutorStopped`, code returns `nil`. Fix doc or code.
- `pkg/sdk/engine/cgo_executor.go:114-144` worker runs `item.fn()` with no
  panic recovery: a panic in a CGo executor fn crashes the whole plugin process
  (supervisor restarts, active speech lost). `:151-177` `Stop` waits `<-done`
  unbounded; an in-flight fn that never returns blocks shutdown. Add recover
  around fn (converting to error) and a bounded stop contract or documented
  requirement.
- `pkg/sdk/engine/adapt.go:24-47` `GetInfo` mutates the struct returned by
  `Engine.Info()` in place; if the engine returns a shared/static pointer this
  is a data race across concurrent RPCs, and it can unexpectedly stamp version
  fields. Clone the message or document ownership.
- `pkg/sdk/engine/adapt.go:90-95` / `sdkSink` accepts rate 0, channels 0, and
  unknown format without validation; host then defaults to 22050/mono/S16LE.
  Validate in SDK (return error) and expose a format helper.
- No exported helpers for: typed gRPC status/error construction and SSIP
  mapping table; SSML stripping; BCP-47 tag validation/canonicalization; voice
  metadata validation; conformance testkit. Raw Route A (`ServeGRPC`-style)
  plugins must stamp `ProtocolVersion`, `ProtocolMinor`, `SdkVersion`
  themselves and pass `HandshakeTimeout` semantics; only `Adapt` auto-stamps.
- `docs/PLUGIN_SDK.md:122-128` says a mid-synth voice/rate change is forwarded
  and chunker flushes on format change, contradicting `docs/SPEC_V2.md:274-280`
  and `docs/ENGINE_CONTRACT.md:113-114` (mid-utterance rate change is a host
  synth failure) and the actual host behavior (no check). `PLUGIN_SDK.md:143-145`
  claims Validate cascade may exclude for index-mark inconsistency; no such
  host check exists.
- Supervisor boot warmup (`internal/plugin/supervisor.go:249-285`) calls
  `Synthesize(Text="warmup", Voice="")` for eager engines, undocumented in
  `PLUGIN_SDK.md`/`ENGINE_CONTRACT.md`; a billed cloud plugin (e.g.
  `examples/http_cloud`) will send a real "warmup" request at daemon boot. A
  plugin must tolerate empty voice/text and side-effect-free warmup; document
  or make warmup opt-in via a capability/config.
- Supervisor gRPC client does not raise go-plugin's default 4 MB receive limit;
  large catalogs (many voices/languages) fail ListVoices/GetInfo/handshake with
  `ResourceExhausted`, surfaced as an excluded engine. Document catalog size
  bounds or raise the limit; also handshake 30 s is shared across
  Dispense+GetInfo+ListLanguages+ListVoices+Validate.
- Catalog strings must be treated as untrusted (see P2-2); SDK offers no
  validation helper and docs do not specify allowed charset/length.

### P2-7 SSIP and config minor correctness / doc drift

- `GET PUNCTUATION` (`internal/server/session.go:1658-1659`) returns the session
  setting (`none` by default) even when the client never SET it, while SPEAK
  omits `Punctuation` (`:1998-2004`) so a plugin TOML default (e.g. RHVoice
  `punctuation="some"`) is in effect. GET reply does not describe actual
  effective state. Fix by exposing the resolved default or documenting; test
  custom TOML default.
- `SPEAK` body has no UTF-8 validation (`cmdSpeak` `:1699-1733`), unlike
  `CHAR`/`KEY`/`SOUND_ICON` (`:939-943`) and `SET LANGUAGE` (`:1287-1291`)
  which return 412/501 INVALID ENCODING. Invalid UTF-8 reaches the engine/gRPC
  and fails asynchronously as 502/703. Consider validating synchronously.
- `internal/dispatch/arbiter_control.go:1263-1302` and
  `internal/dispatch/arbiter.go:79-80`: `handleOpenTimeout` spawns a goroutine
  blocking forever on `<-att.resultCh` when a plugin's `Open` ignores context.
  Capped at `maxLateOpens=2` per module and the module is marked stuck after
  `lateOpenGrace` (30 s), so bounded (2 goroutines/module until process exit)
  but never reclaims/reopens until restart. Consider context-aware Open
  contract enforcement or a closed-attempt channel; P2/nit.
- Stale comments/docs (no behavior change): `internal/server/session.go:2527`
  documents `<preloaded|lazy>[ quality=N]` but code always emits `" lazy"`
  (WIRE_DIVERGENCES matches code); `:2346-2349` says only two X- verbs are
  implemented while 5 are handled; `docs/SPEC_V2.md:1153-1155` says underscore
  language tags are not normalized though `session.go:2546-2547` normalizes
  them; `internal/config/validate.go:348-351` stale comment about missing
  binary surfacing as host error (actual warn+exclude);
  `SSIP_VERBS.md` punctuation-unset behavior undocumented.

## 3. Third-party engine plugin contract gaps (Goal 2)

**Feasibility: YES.** An external engine can be built with only
`pkg/api/engine/v1` + `pkg/sdk/engine` + stdlib/go-plugin dependencies:
`go list -deps` shows the SDK and API import no `voicego/internal/...`; both
examples (`examples/skeleton`, `examples/http_cloud`) use only public packages.
No internal import leaks found. The gaps below are contract/docs/helpers, not an
architectural blocker.

1. **Capability contract not honored by host** (P1-2): SupportsCancel,
   SupportsSsml, ReentrantSynthesis, IndexMarks, Progress, Spelling. Plugins
   advertising false still receive Cancel/SSML; reentrant engines serialized.
2. **Handshake/version responsibility split**: `Adapt` auto-stamps
   ProtocolVersion/Minor/SdkVersion only if zero (`adapt.go:32-45`); raw Route A
   implementations must set them themselves, and `docs/PLUGIN_SDK.md` does not
   make this a checklist. `Version="1.0.0"` while protocol minor=2 is
   diagnostic-only but confusing.
3. **Name invariants**: handshake enforces `EngineInfo.Name == binary suffix`
   and config name maps 1:1; config plugin_dir + search dirs (`pluginDir`,
   `/usr/libexec/voicego`, `/usr/local/libexec/voicego`), prefix
   `voicego-engine-`, executable regular file; duplicate in same dir fatal,
   cross-dir first wins. Undocumented in PLUGIN_SDK (partly in CONFIG).
4. **Catalog metadata requirements**: `Voice` has name/language/variant/gender/
   sample_rate only (no quality/preload), host computes quality/preloaded;
   language tags canonicalized; empty/nameless skipped; strings currently
   unvalidated (injection risk P2-2). Catalog size vs gRPC 4 MB limit and 30 s
   shared handshake budget undocumented.
5. **Error taxonomy**: no exported helper to build gRPC statuses/classes and no
   PLUGIN_SDK table mapping engine error -> SSIP code (host maps Canceled to
   703/OnCancel, others to 502/703, DEAD/excluded to 503/502); causes are logged
   only. SDK interface comment (`engine.go`) and §1.6 docs are the only guide.
6. **Warmup side effect** undocumented (see P2-6): eager plugin receives
   Synthesize("warmup", "") at boot; respawn does not warm up.
7. **Missing helpers/testkit**: PCM format validation (rate/channels/format),
   SSML stripping, BCP-47 validation, voice metadata validation, typed status
   helper, exported conformance test suite. Chunker leading-event bug P2-3 is
   an SDK footgun affecting shipped and third-party engines.
8. **Config/env handshake**: host sets magic cookie (`VOICEGO_ENGINE_PLUGIN=...`),
   `VOICEGO_PLUGIN_CONFIG` path, strips host env (LISTEN_*, NOTIFY_SOCKET,
   WATCHDOG*, DAEMONIZED, cookie, PLUGIN_CONFIG, all PLUGIN_*), merges go-plugin
   env; `SkipHostEnv=true`. `pkg/sdk/engine.ConfigPath/ConfigBytes` and
   `Serve` cover most of it; docs for plugin config discovery precedence and
   env sanitization need to be in PLUGIN_SDK, not only internal comments.
9. **Conformance tests**: no exported test harness third parties can run; host
   integration tests cover SDK via in-repo engines but not an external plugin
   binary built outside the repo. Recommend a `pkg/sdk/engine/conformance`
   package later (not v2.2 blocker).
10. **Packaging/discovery**: system dirs are scanned only if present; release
    install scripts handle staging; third-party packaging needs docs on where
    to install and how `VOICEGO_PLUGIN_CONFIG` works. Engine binary must be
    executable and named `voicego-engine-<name>` matching config `[engines.<name>]`.

## 4. Nice-to-have / packaging / docs / nits (Goal 1 follow-ups)

- `scripts/release_check.sh:510-515` refuses to run if any system engine plugin
  is installed under `/usr/libexec/voicego` or `/usr/local/libexec/voicego`.
  Safety-motivated (avoids discovering production paths), but on a host with a
  packaged install (likely for release manager) release_check fails even with
  temp prefix. Consider `--allow-system-engines` flag or env override with clear
  warning, and mention in docs.
- Release workflow piper SPEAK smoke only runs when optional
  `workflow_dispatch` input `piper_model_dir` is set (`release.yml:65,209`);
  otherwise `release_check.sh:404-410` skips piper speech smoke. Not a
  regression, but the v2.1 release gate can pass without real piper speech
  check.
- `scripts/build_release.sh:466-543` fallback packaging path is effectively dead
  while `build_packages.sh` exists; `verify_ldd.sh:255-268` duplicate piper
  `require_bin` SKIP; `patchelf` optional best-effort leaves module-cache rpath
  when missing (`build_release.sh:361-367`; fatal residual only when patchelf
  present, documented).
- Reproducibility of release artifacts still unverified (release workflow never
  executed on GitHub hosted runners; actions pinned only major tags `@v4/@v5`).
- Prior report nits still open/unverified: `docs/INSTALL.md:145,147` first-run
  lint wording; `LISTENING` five-crash procedure (`S6`); Orca README commit
  reference; check_vuln docs commit; SBOM report stale count; `.hardened` wording;
  README p99 baseline wording; historical URL; `.claude/CLAUDE.md` says Go
  1.24.4 while active toolchain/go.mod are Go 1.26.12/1.26.0 — fix doc.
- `make gate` does not depend on `race`; CI test job does (`ci.yml:113-115`).
  Local gate therefore can pass without race coverage contrary to
  `.claude/CLAUDE.md` implications. Consider adding `race` to gate or aligning
  docs.
- `internal/server/session.go:2527`, `:2346-2349`; `SPEC_V2.md:1153-1155`;
  `validate.go:348-351` stale comments/docs (see P2-7).
- `docs/PLUGIN_SDK.md:122-128,143-145` contradictions (see P2-6).

## 5. Knowingly deferred (not defects for this wave)

- G7 BLOCK grouping (`SSIP_VERBS.md:213`), G9 PAUSE/RESUME 704/705
  (`SSIP_VERBS.md:215`), HISTORY ack-only.
- Native PipeWire/Pulse sinks; engine pool (`DESIGN_ENGINE_POOL.md`); piper
  streaming; SIMD; arm64 packages.
- Sentence segmentation opt-in `VOICEGO_SEGMENT_SPEAK=1`
  (`internal/dispatch/triple.go:490-501`; known spurious 502 race, default off).
- `validate="warn"` strict mode inert; real-prereq tests (`voicego_real_prereq`
  tag), client-conformance/bench-gate optional workflows, live Orca runbook.

## 6. Known deferred vs residual verification of prior reports

- `2026-12-20-reviewer-release-packaging.md`: M1 (rhvoice lib names), M2
  (CHANGELOG/tag v2.1.0), S1 (install system config/unit rewrite), S2
  (release_check stop/kill guards), S4 (third-party licenses), S5 (UPX sha256),
  S6 (KEEP/cleanup), S7 (PGO paths), S9 (help) verified fixed. S3 only comment
  stale; S8 patchelf optional residual documented; fallback packaging dead;
  release_check system-engine guard new safety behavior note.
- `2026-12-20-reviewer-final-polish.md`: M1 fixed (CI fetches sherpa module);
  S1/S3/S5 present; S2/S4/S6 and several wording nits unverified/open as listed
  in §4.
- `2026-12-19-reviewer-audit.md`: TLS-2 still open (P2-1); DISP-6 JACK cmdCh
  fixed; AUD-1/AUD-2 fixed; SF-8 event reopen fixed; ENG-3 CGoExecutor footguns
  still open (P2-6).
- `2026-12-19-reviewer-latency-gates.md`: S1-S5/N1/N2/N4 fixed (onClose
  sampling, method-only, prewarm pin); N3 text DATA unbounded remains (P2-2);
  N7/N8 baseline/long-line coverage gaps remain.
- `2026-12-19-reviewer-testing-coverage.md`: `voicego_real_prereq` gating fixed;
  remaining gaps are the recommended tests in §2 and §7.

## 7. Test suite / CI audit (Goal 3)

**Safe targeted run:** `go test -shuffle=on -count=1 ./internal/ssip
./pkg/sdk/engine` passed (0.007s, 1.150s). No full race run (CI green at HEAD;
resource constraints).

**Timing-dependent/flaky risks (highest first):**

1. `internal/plugin/warmup_test.go:178-217` `TestWarmup_NoGoroutineLeak`: uses
   process-wide `runtime.NumGoroutine()` with `before+2` slack while package has
   many `t.Parallel` tests spawning supervisor/plugin goroutines. Under `-race`
   or parallel load this can fail spuriously and is not scoped to the plugin.
   Fix: remove `t.Parallel` around it or count only owned supervisor goroutines.
2. `internal/server/idle_test.go:111-139`: sleeps `idle/2` (125 ms) four times
   against a 250 ms idle window; a scheduler pause >125 ms fails the test. Use
   injected clock/timer or larger margin.
3. `internal/dispatch/review_fixes_test.go:166` (10 ms sleep to reach
   `acquireEngineGate`), `arbiter_flow_test.go` (many 20 ms sleeps assuming
   queue placement), `transport/tls_transport_test.go:162` (200 ms good-client
   sleep), `cmd/voicegod/notify_test.go:75,77,101,130` (10 ms watchdog tick
   sleeps), `internal/plugin/supervision_test.go:320-363` (120 ms sleep after
   40 ms stable reset): synchronization by fixed sleep; replace with hooks or
   eventual assertions.
4. `pkg/sdk/engine/cgo_executor_test.go:332-361`: stress test spawns 10,000
   goroutines; only skipped under `-short`, so normal `make test` and `make
   race` run it (heavy on CI with GOMAXPROCS=6). Gate behind `-short` default
   skip or reduce count.
5. `cmd/voicegod/shutdown_integration_test.go:75-246`: 300 ms grace, blocking
   fake sink close never released until cleanup, asserts elapsed <= grace+250 ms;
   timing-sensitive and encodes the P1-3 exit behavior. Make it injectable clock
   and update expectations with P1-3 fix.
6. `internal/dispatch/fixpack_test.go:172` 300 ms peak assertion may pass
   without reaching cap (weak assertion); `cmd/voicegod/integration_lifecycle_test.go`
   has 100-500 ms sleeps between stages (some `-short`-skipped).

**Coverage gaps aligned with defects (add in v2.2):**

- No real-sink F32LE/stereo Open test (only mismatch-expectation unit tests at
  `plugins/output/alsa/headless_real_test.go:98-102`,
  `jack2/jack2_test.go:132-135`); no mid-utterance format/rate/channel change
  test; no unknown enum test.
- No capability-gating tests (SupportsCancel=false, SupportsSsml=false,
  ReentrantSynthesis=true, lazy cold SPEAK VOICE_TYPE).
- No total-body oversized text SPEAK test through session; no catalog
  CRLF/control-char/length test.
- No leading-Mark-before-PCM chunker first-chunk test (`chunker_test.go:217-254`
  only mark after PCM).
- No shutdown exit-code test via `run()` with active utterance / grace<=0
  (current unit tests assert ok=false on timeout, codifying P1-3).
- No SIGHUP-without-TLS test; no stale-health-watcher test; no revoked
  slow-client reload/binary-interleave test; no GET PUNCTUATION plugin-default
  test.
- No exported third-party SDK conformance kit.

**CI observations:**

- Jobs: build-vet-fmt, test (`make test` + `make race`), ctest (strict +
  verify-ldd), real-headless-tests (strict), security (SBOM + blocking `vuln`),
  optional bench-gate/client-conformance via workflow_dispatch. All major
  actions pinned only by major tag; CI never runs on hosted runners per comments;
  release workflow unexecuted; arm64 absent; `make gate` lacks race (see §4);
  real-prereq tests excluded from default gate by tag design.
- `internal/ssip` and `pkg/sdk/engine` shuffle tests passed; no new flake
  observed.

## 8. Recommended v2.2 fix order

1. **P1-1** PCM format validation + pin per utterance; decide F32LE/stereo
   support vs contract narrowing; add tests. (M/L)
2. **P1-2** Capability gating (Cancel, SSML strip/degrade, reentrant gate, lazy
   voice type) + tests. (M)
3. **P1-3** Shutdown exit-code classification for expected deadline expiry +
   `run()` tests. (S/M)
4. **P2-2** SSIP DATA total limit + metadata sanitization + tests. (S/M)
5. **P2-3** Chunker leading-event flush + test. (S)
6. **P2-1** TLS revoked reload async close + writer-safe 402. (M)
7. **P2-4/P2-5** Watcher generation guard; SIGHUP without mTLS. (S)
8. **P2-6/P2-7** SDK footgun fixes/docs, error/catalog helper, comment/doc
   drift. (S/M)
9. Test flakiness cleanups (watcher goroutine leak test, 10k stress gating,
   fixed sleeps) and CI gate race alignment.
