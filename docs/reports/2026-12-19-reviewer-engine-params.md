# Reviewer report — engine-params (ProtocolMinor 2 parameter wave, G2–G6/G13)

- **Reviewer:** reviewer (adversarial round)
- **Date:** 2026-12-19
- **Baseline:** `main@2198c83`, working tree on `feat/engine-params` (uncommitted diff + untracked files; 40 modified, 11 untracked)
- **Inputs:** `docs/reports/2026-12-19-architect-ssip-conformance-contract.md` (§1.4, G2–G6, G13, §6),
  `pkg/api/engine/v1/engine.proto` (versioning policy), `docs/ENGINE_CONTRACT.md`,
  `docs/WIRE_DIVERGENCES.md`, `SSIP_VERBS.md`, full diff, tests, and host probes.
- **Constraint compliance:** No repo code edited; no daemons, live audio, or production
  processes touched. Scratch only under `build/` (removed). Headless libespeak-ng
  synthesis tests were run in `AUDIO_OUTPUT_SYNCHRONOUS` retrieval mode.

---

## 0. Verdict

The additive protocol bump and the host/dispatch snapshot plumbing are sound: the
`.proto` change is strictly additive, regenerates byte-identically with the
project-local toolchain, effective-minor gating (`min(host, plugin)`) works, the
session snapshot semantics and per-engine per-request wiring are race-free in the
tested packages, and the real espeak-ng parameter path genuinely changes PCM.

**One must-fix correctness/backward-compat bug** remains: `CHAR space` / `KEY space`
turns into a silent utterance on ProtocolMinor < 2 engine plugins because the host
rewrites `"space"` → `" "` before dispatch and then drops the `kind` field for older
plugins. Several should-fix items cover voice-type fallback precedence, old-minor
WARN coverage/docs contradictions, error-path cache invalidation, test quality, and
stale docs.

---

## 1. Must-fix

### M1. `CHAR`/`KEY space` is silent on minor-1 engine plugins

- **Where:** `internal/server/session.go:920-922` (server maps `"space"` → `" "`),
  `internal/dispatch/triple.go:534-540` (minor < 2 drops fields 11–14 including
  `Kind`, leaving `Text == " "`).
- **Failure scenario:** Host is new (minor 2); an existing engine plugin binary is
  still minor 1 (the supported mixed-version deployment). Client sends `KEY space`
  (Orca key echo) or `CHAR space` (Python `speechd.char(' ')`). Server forwards
  `Text=" "`, `Kind=KEY/CHAR`; dispatch sees `pluginMinor=1`, clears `Kind` and
  WARNs `kind`, but leaves `Text=" "`. The old plugin has no kind handling and hands
  a single space to espeak/espeak-ng/RHVoice/piper. Pre-diff behaviour was to send
  the raw token `"space"`, which spoke the word.
- **Evidence (§5):** `espeak-ng -q -x " "` emits empty phonemes (silent); `space`
  emits `sp'eIs`. A bare space produces no speech in any of the four engines.
- **Fix:** In the `pluginMinor < 2` branch of `forwardMinor2Params`, restore the
  pre-minor-2 text: when `req.Kind` is `MsgChar`/`MsgKey` and `req.Text == " "`,
  set `dst.Text = "space"` before returning. Add a dispatch test asserting a
  minor-1 plugin receives `Text="space"` for a `KEY space`/`CHAR space` request.

---

## 2. Should-fix

### S1. `VOICE_TYPE` skips the language-default tier on engines/plugins that cannot resolve it

- **Where:** `internal/server/session.go:1786,1800,1859,1901` (`voiceTypeActive`
  unconditionally suppresses defaults/global/substitution);
  `cmd/voicego-engine-piper/engine.go:619-630` (falls back to
  `cfg.defaultVoice`/first catalogue voice; `VoiceType` ignored);
  `cmd/voicego-engine-rhvoice/engine.go:640-643,650-657,719-724` (falls back to
  `cfg.defaultVoice`, and to all-language candidates when the language has none);
  `cmd/voicego-engine-espeak-ng/backend_real.go:524-538,586-594`.
- **Failure scenarios:**
  1. Piper with `default_voice = "en_US-amy-low"` and a `ru_RU` voice in its
     catalogue: `SET LANGUAGE ru-RU` + `SET VOICE_TYPE female2` previously got the
     host-substituted per-language voice (`ru_RU-*`); now the host sends `Voice=""`,
     piper ignores `voice_type` (documented unsupported) and selects the English
     default voice while `Language=ru-RU`.
  2. RHVoice for a language whose catalogue has no voices of the requested gender
     (or any language absent from the catalogue) falls back to `cfg.defaultVoice`,
     not the language default. `ENGINE_CONTRACT.md:232-234` and `:249` state the
     precedence `explicit voice > voice_type > language default > plugin default`;
     the language-default tier is effectively missing whenever `VOICE_TYPE` is set.
  3. Old minor-1 RHVoice/piper plugins receive `Voice=""` + dropped `voice_type` and
     use their plugin default voice rather than the requested language default.
  4. In espeak-ng/classic, a failed `SetVoiceByProperties` (measured: unknown
     language returns `EE_NOT_FOUND = 2`) aborts the utterance rather than falling
     back; additionally `mapEspeakNgError` is called with a legacy `espeak_ERROR`
     value, so `2` does not match `ENS_VOICE_NOT_FOUND` and is classified as
     `ErrEspeakSynth`, not `ErrVoiceNotFound`.
- **Fix options:** Have the host skip voice substitution only when the engine
  advertises minor >= 2 **and** `Caps.supports_voice_type` (advisory bits may inform
  SPEAK resolution even though SET is never gated); or make piper/RHVoice fall back
  to the catalogue's per-language default voice when `voice_type` is unsupported or
  unresolved. Fix `mapEspeakNgError`/legacy code mapping for the new selector.

### S2. Old-minor degradation misses WARNs for `CAP_LET_RECOGN=none`, explicit `PUNCTUATION`, and `SPELLING`; docs contradict the code

- **Where:** `internal/dispatch/triple.go:547` (`req.CapLetRecogn != "" && != "none"`
  excludes explicit `none`); `internal/dispatch/triple.go:543-555,610-621` (no WARN
  for `req.Punctuation != ""` or `req.Spelling` on older plugins, while fields 9/10
  are still forwarded and ignored by minor-1 plugins);
  `SSIP_VERBS.md:194-201` (claims all five params are forwarded only to minor >= 2
  with one-time WARN per dropped feature);
  `docs/WIRE_DIVERGENCES.md:324-329` and `docs/ENGINE_CONTRACT.md:239-244` (say
  fields 9/10 are always forwarded and WARN is per dropped feature).
- **Failure scenarios:**
  1. Minor-1 plugin, operator config `capitals = "spell"`; client sends
     `SET CAP_LET_RECOGN none` (meaning pitch-rise/no spelling). Host omits field 12,
     plugin keeps config default `spell`, and no WARN is logged.
  2. Minor-1 plugin; client sends `SET PUNCTUATION all` or `SET SPELLING on`; host
     forwards fields 9/10, plugin ignores them, no WARN is logged. `SSIP_VERBS.md`
     promises a WARN per dropped feature; `ENGINE_CONTRACT.md` says fields 9/10 are
     always forwarded.
- **Fix:** Warn when `req.CapLetRecogn != ""` (including `"none"`), and either
  WARN-once when `req.Punctuation != ""` / `req.Spelling` on minor < 2 or correct the
  `SSIP_VERBS.md` wording. Add dispatch tests for `CapLetRecogn="none"` and a second
  request (see S3).

### S3. WARN-once latch is per triple worker, not once per engine/process

- **Where:** `internal/dispatch/triple.go:57-60,75-84,563-579`. The latch
  `warnedFeatures` lives on `tripleWorker`, and workers are keyed by
  `{ClientID, Engine, Voice}` (`dispatch.go:428,505`), recreated on `CANCEL` and for
  each new client/voice.
- **Failure scenario:** Two SSIP clients (e.g., Orca and `spd-say`) or one client
  switching voices both hit a minor-1 engine: the same "parameter not forwarded"
  WARN is emitted once per worker, contradicting "one-time WARN" in
  `SSIP_VERBS.md:197`, `docs/WIRE_DIVERGENCES.md:327-328`, `ENGINE_CONTRACT.md:241`,
  and `version.go:46-47`.
- **Test gap:** `internal/dispatch/params_wave_test.go:70-135` sends only one request
  and checks only "at least one WARN per feature"; it never asserts a second request
  or a second worker does not re-warn.
- **Fix:** Move the latch to the `Dispatcher` keyed by engine (or global per
  feature+engine minor) and test repeated requests/clients.

### S4. Engine mode caches update even when `SetParameter` fails

- **Where:** `cmd/voicego-engine-espeak-ng/engine.go:932-942`;
  `cmd/voicego-engine-espeak/engine.go:730-746`.
- **Failure scenario:** Classic espeak's `setPunctuation`/`setCapitals`/`setRange`
  return errors on `espeak_ERROR != EE_OK`. The handler logs WARN but still sets
  `lastPunctuation`/`lastCapitals`/`lastRange` to the failed value. The next request
  with the same mode skips the call, leaving the C library on the previous mode while
  the cache claims the new one; the failed mode is never retried until a different
  mode is requested and then changed back. (`espeak-ng`'s real setters only return
  error on executor failure, but the same logic applies.)
- **Fix:** Update the cache only on `err == nil`; leave the previous cached value so
  the next request retries.

### S5. Real-tag test is not run by `make gate`, and its G6/G13 assertions are weak

- **Where:** `cmd/voicego-engine-espeak-ng/params_real_test.go:1,49,154,170-187`;
  `scripts/run_ctest.sh:64` runs only `-run '^TestC_'`; `make test`/`gate` use the
  default stub build, so these `espeak_ng_real && voicego_ctest` tests never execute
  in the gate.
- **Evidence:** Running them manually passes (see §5), and
  `TestReal_PunctuationCapitalsPitchRange` is a good non-tautological proof
  (`espeak_GetParameter` + PCM size/hash differences for punctuation `none`/`all`/
  `most`, capitals default/`spell`/`icon`/`none`, pitch range `-100`/`0`/`+100`).
  However `TestReal_VoiceTypeMarkupAndSpelling` only asserts `total != 0` for
  SPELLING/CHAR/KEY; those could equal plain-text output and still pass. There is no
  real-case assertion for `CHAR`/`KEY space` (which would catch M1-adjacent silent
  regressions), no SOUND_ICON clip case, and voice-type only compares `male2` vs
  `female2` (not child/ordinal cases).
- **Test-quality nit:** `cmd/voicego-engine-espeak-ng/params_wave_test.go:61-74` and
  the identical classic table call `mapCapLetRecogn(...)` inside the table literal
  and compare the stored result to a constant; the error text prints only two ints
  (result and want) with no token. Rewrite as `{token, cfg, pitchRise, want}`.
- **Fix:** Include the real headless test in the gate path (either a ctest filter
  covering `TestReal_.*Param|TestReal_VoiceType...` or a dedicated real-test target);
  compare spelling/CHAR/KEY PCM hashes against plain-text synthesis; add `KEY space`
  and SOUND_ICON fallback/clip checks; add child voice-type test or document quirk
  (N1).

### S6. Docs stale or inconsistent with the implemented contract

- `docs/SPEC_V2.md:178-191`: authoritative `SynthRequest` snippet still ends at field
  10 and `Capabilities` is not shown; add fields 11–14, `UtteranceKind`, and caps
  7–11 (or an explicit §4.4 amendment pointer).
- `docs/IPC_PROTOCOL.md:72-78`: narrative still says `Capabilities` is "6 booleans"
  and `SynthRequest` carries only fields 1–10.
- `SSIP_VERBS.md:194-201`: inaccurate gating wording (S2).
- `docs/WIRE_DIVERGENCES.md:332-337`: `### 7.1` is inserted mid-bullet-list (the
  three bullets after the table now read as part of §7.1) and the inline code
  `` `CAP_LET_`` / ``RECOGN` `` is split by a newline; add a blank line, move 7.1
  after the list, join the token.
- `cmd/voicego-engine-espeak/prosody.go:28-30`: stale comment says range is omitted
  and "left at the espeak default"; it is now applied via `setRange` /
  `espeak_SetParameter(espeakRANGE)`.
- `pkg/api/engine/v1/gen.go:15-19`: hardcodes `/www/voicego/.toolchain` in committed
  documentation; note as project-local alternative rather than absolute path.
- `pkg/api/engine/v1/engine_grpc.pb.go:22-26`: regenerated with
  `protoc-gen-go-grpc v1.5.1` (was v1.6.2), causing unrelated noise
  (`status.Error` → `status.Errorf`, comment typo "pancis"). Regeneration is
  consistent with the local toolchain; note the intentional downgrade or pin v1.6.2
  if Go 1.24 allows.

---

## 3. Nits / observations

- **N1 — `child_male`/`child_female` quirk on espeak-ng 1.52 (measured).** Using the
  upstream-identical selector (`gender=1/2, variant=0, age=10`), both
  `child_male` and `child_female` select `gmw/en-US+f2` (female2) for `en-us` and
  `zle/ru+f2` for `ru`. `cmd/voicego-engine-espeak-ng/params.go:145-166` matches
  upstream `speechd/src/modules/espeak.c:622-655` exactly, so this is library
  behaviour, not a mapping bug — but the claim "child_male/female → age 10 + gender"
  delivers a female voice on this host. Either accept/document or post-check
  `espeak_GetCurrentVoice()->gender` and fall back. Same caution applies to classic
  libespeak (untestable here).
- **N2 — `spellMarkup` size amplification and XML-invalid refs.**
  `cmd/voicego-engine-espeak-ng/markup.go:81-97` (identical in classic) expands each
  non-space rune to ~44 bytes; with `max_frame_size` default 1 MiB that is ~45 MiB
  per utterance, and the configured ceiling `MaxFrameSizeCeiling = 16 MiB`
  (`internal/config/types.go:71`) allows ~700 MiB in the plugin for one SPELLING+SPEAK
  request. Also control characters (e.g. U+0000..U+0008) become invalid XML 1.0
  numeric refs (`&#1;`); `espeak-ng -q -x -m` tolerated them with odd phonemes rather
  than failing. Consider a spelling length cap or streaming construction, and
  filtering/escaping non-XML characters.
- **N3 — `mapPitchRange` rounding vs upstream.** `roundDiv` rounds to nearest while
  upstream truncates (e.g. wire `-1`, baseline 50 → 50 here vs 49 upstream). It is
  consistent with `mapSigned` and negligible, but note it if exact upstream parity is
  ever checked.
- **N4 — RHVoice spelling expansion.** `cmd/voicego-engine-rhvoice/params.go:97-112`
  appends a trailing space and only treats ASCII space/tab/CR/LF as whitespace;
  Unicode spaces are spelled as characters. Minor.
- **N5 — CHAR/KEY UTF-8 check scope.** `internal/server/session.go:914-919` validates
  only `args[0]`; upstream validates the whole event line. Extra args are ignored by
  design (first param only), so this is minor.
- **N6 — `SET CAP_LET_RECOGN` lacks TrimSpace** unlike `SET VOICE_TYPE`
  (`internal/server/session.go:1426` vs `:1295`); inconsistent quoted/whitespace
  handling. Minor.
- **N7 — Stub `protocol_minor = 0` is not honoured.** `cmd/voicego-engine-stub/config.go:203`
  says "0 is a valid minor; do not default-up", but `pkg/sdk/engine/adapt.go:40-42`
  stamps `ProtocolMinor` when zero, so the stub always advertises 2 by default
  (pre-existing since the SDK existed; minor 1 is testable via `protocol_minor = 1`).
  `cmd/voicego-engine-stub` has no new tests for the parameter wave; contract allows
  the stub to ignore them, and existing stub/SDK tests pass.
- **N8 — Observability.** `voicegod: SPEAK resolved` (`internal/server/session.go:1933-1944`)
  logs `resolved_voice=""` with no `voice_type`, making G5 resolution harder to trace.
  Optional debug field.

---

## 4. Verified OK

1. **Proto additive compatibility.** `EngineInfo` fields 1–10, `SynthRequest` 1–10,
   `Capabilities` 1–6, `PCMFormat`, `SharingMode` unchanged in tag/type; new
   `UtteranceKind` starts at 0 (`TEXT`), new fields 11–14 and caps 7–11 appended.
   No removal/renumbering/repurposing. `ProtocolMinor` 1 → 2 matches the policy in
   `engine.proto:12-20` and `version.go:28-48`.
2. **Generated code consistency.** Regenerated with the project-local toolchain
   (`/www/voicego/.toolchain/bin/protoc` 29.3, `protoc-gen-go v1.36.10`,
   `protoc-gen-go-grpc 1.5.1`) into a scratch dir: both `engine.pb.go` and
   `engine_grpc.pb.go` are byte-identical to the committed files.
   `engine_roundtrip_test.go` roundtrips new fields (including signed `-100`), enum
   values, caps, and pins `ProtocolMinor == 2`.
3. **Gating / effective minor.** `forwardMinor2Params` (`triple.go:527-559`) uses
   `min(host=2, catalog Info.ProtocolMinor)`, sends fields 11–14 only for minor >= 2,
   clears them for older plugins, and gracefully assumes host minor when catalog Info
   is nil. Catalog snapshots are immutable and swapped under lock
   (`internal/plugin/plugin.go:405-424`). Plugin client/adapter forward the whole
   `SynthRequest` verbatim (`internal/plugin/client.go:95-101`,
   `cmd/voicegod/engineadapter.go:103-107`). Worker-side gating runs after admission,
   so `225` ordering is untouched.
4. **Host snapshot semantics.** `enqueueSpeakOpts` copies settings + `punctSet` under
   `settingsMu` (`session.go:1767-1774`); `SET PUNCTUATION` sets `Punctuation` and
   `punctSet` under each target's lock (`:1400-1404`); default forwards `""` while
   `GET` returns `"none"`; explicit `SET PUNCTUATION none` forwards `"none"`.
   `CapLetRecogn`/`VoiceType`/`PitchRange`/`Kind` are snapshotted per message; later
   SETs do not mutate an admitted request. Per-session state isolates clients; scope
   `SET ALL/UID` updates each target under its lock. Cancellation/retry paths copy
   `dispatch.Request` by value, preserving new fields.
5. **Engine per-request state / no leakage.** Empty `punctuation`/`cap_let_recogn`
   map back to plugin config defaults each request, so a previous client's SET does
   not leak into an unset session. `espeak-ng`/classic cache compares mapped native
   values; RHVoice/piper build per-request synth requests. A host probe confirmed on
   espeak-ng 1.52 that `espeak_SetVoiceByProperties`/`SetVoiceByName` do **not** reset
   PUNCTUATION/CAPITALS/RANGE (measured after load: `punct=1 caps=2 range=80`), so
   the prepare-then-cache ordering is sound. Legacy `espeak_SetParameter` returned -1
   yet applied, matching the documented finding.
6. **G13 server + markup.** First parameter only; `CHAR`/`KEY "space"` → `" "`;
   `SOUND_ICON "space"` unchanged; invalid UTF-8 → canonical `501` / legacy `412`;
   missing arg → `510`/`411`; `SSML` forced off; `Kind` forwarded; matches upstream
   `parse.c` and espeak module semantics. Markup injects only numeric character
   references or XML-escaped tokens; `<audio src>` path is escaped and
   `safeIconName` rejects separators and `..` (no traversal/NUL). `SOUND_ICON` fallback
   speaks the name as plain text.
7. **RHVoice / piper degradation.** Capability bits match reality (piper all false,
   RHVoice pitch_range false); one-time-per-process WARNs tested (`TestPiperParamWarnerOnce`,
   `TestRHVoiceWarnerOnce`); explicit `Voice` beats `VoiceType` in all engines; piper
   CHAR/KEY token mapping works; RHVoice stub catalogue gender/ordinal selection
   (`female2` → Elena) verified.
8. **SDK / stub.** `Adapt.GetInfo` stamps `ProtocolMinor` from the contract; full
   request passed to `Engine.Synthesize`; stub deterministic silence path unchanged
   and all SDK/plugin/stub tests pass.

---

## 5. Commands run and measured evidence

Toolchain: `.toolchain` (Go 1.24.4, protoc 29.3). `free -g` showed 15 GiB available;
`/proc/pressure/memory` ~0. No daemons or audio devices used.

```text
# proto regeneration consistency
protoc --proto_path=pkg/api/engine/v1 --go_out=build/reviewer-protogen \
       --go-grpc_out=build/reviewer-protogen pkg/api/engine/v1/engine.proto
diff -u pkg/api/engine/v1/engine.pb.go      build/reviewer-protogen/engine.pb.go      -> identical
diff -u pkg/api/engine/v1/engine_grpc.pb.go build/reviewer-protogen/engine_grpc.pb.go -> identical

# targeted race tests (all PASS)
go test -count=1 -race ./pkg/api/engine/v1 ./internal/server ./internal/dispatch
  ok pkg/api/engine/v1 1.018s | ok internal/server 4.167s | ok internal/dispatch 12.368s
go test -count=1 -race ./cmd/voicego-engine-espeak-ng ./cmd/voicego-engine-espeak \
       ./cmd/voicego-engine-rhvoice ./cmd/voicego-engine-piper ./cmd/voicego-engine-stub
  all ok (1.0–2.1s)
go test -count=1 -race ./pkg/sdk/engine ./internal/plugin
  ok pkg/sdk/engine 4.208s | ok internal/plugin 3.351s

# headless real espeak-ng (SYNCHRONOUS retrieval; no audio device)
go test -count=1 -v -tags espeak_ng_real,voicego_ctest \
  -run 'TestReal_PunctuationCapitalsPitchRange|TestReal_VoiceTypeMarkupAndSpelling' \
  ./cmd/voicego-engine-espeak-ng
  --- PASS: TestReal_PunctuationCapitalsPitchRange (0.14s)
  --- PASS: TestReal_VoiceTypeMarkupAndSpelling (0.02s)
  same tests with -race: ok (1.178s)

# formatting / vet
gofmt -l <changed+untracked .go files>   -> empty
go vet <changed packages>                -> clean

# native prerequisites
scripts/check_native_prereqs.sh espeak espeak-ng rhvoice piper
  MISSING espeak_real (libespeak-dev), MISSING rhvoice_real (librhvoice-dev);
  ok espeak_ng_real; ok piper_real module. (rc=3 -> host-limited real compiles)
```

Host probes (scratch C probe linked `-lespeak-ng`, synchronous/no synth; removed):

```text
# after SetParameter(PUNCTUATION=1), CAPITALS=2 rel=1, RANGE=80 then SetVoiceByProperties(male2,en-us):
byprops male2 en-us rc=0 voice=gmw/en-US+m2
after props: punct=1 caps=2 range=80      # voice load preserves params
# voice-type selection (upstream mapping gender/variant/age):
male1 en-us -> gmw/en-US        female1 en-us -> gmw/en-US+f2
male2 en-us -> gmw/en-US+m2     female2 en-us -> gmw/en-US+f3
male3 en-us -> gmw/en-US+m3     female3 en-us -> gmw/en-US+f4
child_male en-us -> gmw/en-US+f2  child_female en-us -> gmw/en-US+f2   # N1
male1 ru -> zle/ru ... female3 ru -> zle/ru+f4 ; child_* ru -> zle/ru+f2
male1 zz -> rc=2 (EE_NOT_FOUND)
```

```text
espeak-ng -q -x " "     -> empty line (no phonemes)
espeak-ng -q -x "space" -> sp'eIs
```

---

## 6. Risks / open questions

- **Classic libespeak 1.48 and RHVoice real builds are unverified here** (`libespeak-dev`
  and `librhvoice-dev` missing). New C helper placement/struct fields (`espeak_VOICE`
  `variant`/`age`) in classic `backend_real.go:45-60` could not be compiled; classic
  `SetParameter(CAPITALS, mode, 1)` relative semantics and whether classic voice loads
  preserve PUNCTUATION/CAPITALS/RANGE are untested. Recommend running `make gate` /
  `TestReal_*` on a host with all real prereqs before merge.
- **Version skew host minor 1 + plugin minor 2:** an old host always sends field 9
  (`punctuation`) as the session effective value (`"none"` default), which a new
  plugin treats as an explicit `"none"` snapshot and therefore overrides its TOML
  `punctuation` default. Inherent ambiguity of minor-1 field 9; document as a known
  skew limitation if plugin-first upgrades are expected.
- **N1 child voice type** behaviour on espeak-ng 1.52 (female variant selected for
  `child_male`) is measured and matches upstream mapping; product owner should decide
  whether to accept, document, or post-validate selected gender.
- **Real-test gate coverage** (S5) and **WARN-once scope** (S3) are process/quality
  gaps rather than immediate runtime breakage; they should be closed before relying
  on the "verified" claims in the docs.
- **N2 memory amplification** through `SPELLING` at high `max_frame_size` is a
  local-socket DoS hardening item; not exercised by current tests.
