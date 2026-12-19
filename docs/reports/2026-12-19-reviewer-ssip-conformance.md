# Adversarial review — SSIP conformance wave (branch `feat/ssip-conformance`)

- **Author:** reviewer
- **Date:** 2026-12-19
- **Baseline:** `main` at `aee0b06`; reviewed `git diff` + untracked files
  (`internal/types/{language,notification}.go`, `internal/server/conformance_test.go`,
  `internal/config/reply_code_profile_test.go`, perf report).
- **Inputs:** `docs/reports/2026-12-19-architect-ssip-conformance-contract.md`,
  `docs/adr/0002-bounded-priority-queue.md` §6, `docs/decisions.md`,
  `docs/WIRE_DIVERGENCES.md`, `SSIP_VERBS.md`, installed
  `/usr/lib/python3/dist-packages/speechd/client.py`.
- **Verdict:** **conditional approve.** Server-side G1/G8/G10/G12/G14 and the
  dispatch nil-factory fixes are mostly correct and race-clean, but there are
  two correctness defects (one cross-component G11 regression that breaks the
  real espeak-ng English path, one incomplete nil-factory guard in the arbiter),
  plus a numeric-region matching bug, a deleted-test regression and several
  doc/reality mismatches.

## Commands run

- `go test -race -count=1 ./internal/types ./internal/config ./internal/plugin ./internal/dispatch`
  → all ok (dispatch 11.84 s).
- `go test -race -count=1 ./internal/server` → ok (4.01 s).
- Static review of all diff hunks + untracked files; read-only inspection of
  `cmd/voicego-engine-espeak-ng/*`, `cmd/voicego-engine-piper/*`,
  `cmd/voicego-engine-rhvoice/*`, and installed Python `speechd` 0.12.0.
- No daemons, live audio or production paths touched; no code edited.

## Must-fix

### MF-1. G11 host canonicalizes `SynthRequest.Language` while engine catalogs/matching still exact-match lowercase

- **Where:** `internal/server/session.go:1766,1803,1845,1859,1883,1889`
  (host emits canonical `en-US`); `internal/plugin/catalog.go:133,140`
  (host indexes normalized). Plugins unchanged:
  `cmd/voicego-engine-espeak-ng/backend_real.go:350,357-364`
  (`primaryLanguage` yields lower-case `en-us`/`fr-fr`);
  `cmd/voicego-engine-espeak-ng/catalog.go:80-95` (exact map keys);
  `cmd/voicego-engine-espeak-ng/engine.go:983-1010` (`resolveVoice` calls
  `listVoices(lang)` exact, else returns display name);
  `cmd/voicego-engine-espeak-ng/engine.go:939,1072,1078` (`bcp47Like` regex
  `^[a-z]{2}(-[a-z0-9]{2,8})?$` is lower-case only).
- **Failure scenario:** Orca on an `en_US` locale sends `SET LANGUAGE en-US`
  (or a raw client does). Host now matches catalog `en-us`, resolves
  `Voice="English_(America)"`, `Language="en-US"`
  (`internal/server/session_test.go:1822` asserts this), and forwards it.
  The real espeak-ng plugin's `resolveVoice` looks up `listVoices("en-US")`
  against map keys `en-us` → miss, so it passes the display name
  `English_(America)` to `SetVoiceByName` — the exact path the plugin's own
  comment (`engine.go:943-952`) says emits zero PCM on espeak-ng 1.52 for
  some display names. Variant voices also lose the `<lang>+<variant>` form
  (`resolveVoice` returns bare `"Alex"`), and `Validate` in the plugin
  (`engine.go:295-297`) rejects canonical tags as missing languages. The
  server unit test uses a fake router/catalog with stub `en-US` entries
  (`cmd/voicego-engine-espeak-ng/backend_stub.go:131`) so it cannot catch
  this. This contradicts contract C-5 (“engine catalogs … engine defensively
  normalizes”) and `WIRE_DIVERGENCES.md:322` only defers “plugin catalog
  normalization adopters” in passing while the host now ships canonical tags.
- **Fix direction:** update the espeak-ng/espeak/rhvoice/piper catalogs and
  `resolveVoice`/`bcp47Like` to use `types.NormalizeLanguageTag`/`MatchLanguage`
  (or send a tag form the real backend accepts), and add a test with
  lowercase real-shaped catalog keys (`en-us`) asserting the plugin resolves
  the canonical `en-US` tag.

### MF-2. `handleLateOpen` late-success branch closes a reused nil-factory plugin

- **Where:** `internal/dispatch/arbiter_control.go:987-1001`; compare
  `owned: a.factory != nil` at `:810`, the failed-open guard at `:898`, the
  late-failure guard at `:992`, and the shutdown path at `:972`.
  The late-success path at `:1000` calls `a.enqueueDiscardClose(plugin)`
  unconditionally.
- **Failure scenario:** The dispatcher is created with `SinkFactory == nil`
  (supported API — the same `configed` instance is reused across Open
  attempts; see `arbiter.go:232-241` and the new test
  `TestFailedOpenNilFactoryReusesConfiguredPlugin`). Attempt 1's `Open`
  exceeds `SinkOpenTimeout`; the arbiter marks failure, and either starts a
  retry on the same `configed` instance after `lateGrace` or is about to.
  Attempt 1 then returns `nil` late. `handleLateOpen` queues
  `Close(configed)` on the executor, closing the instance that is now the
  arbiter's live `a.handle` (or the only instance future Opens reuse).
  Active leases then get Write/Cancel errors mid-utterance, and subsequent
  Opens run on a closed plugin. The failed-open branch had this exact guard
  added; the success branch was missed. Production `cmd/voicegod/main.go:229`
  sets a factory (`owned=true`), so blast radius is nil-factory library users
  and tests, but the new invariant is violated.
- **Fix:** wrap `enqueueDiscardClose` in `if res.attempt.owned { ... }` for the
  late-success branch too, and add a nil-factory late-success test.

## Should-fix

### SF-1. `MatchLanguage` ignores numeric UN M.49 region subtags

- **Where:** `internal/types/language.go:86-117` (`hasRegionSubtag` /
  `isRegionPosition` recognise only 2-letter alphabetic regions).
- **Failure:** `NormalizeLanguageTag("es-419")` → `es-419`;
  `hasRegionSubtag("es-419")` → false; `MatchLanguage("es-419","es-ES")` →
  true (both primary `es`, one side “no region”). Consequences:
  `EngineCatalogSnapshot.hasLanguage/hasVoice/voicesForLanguage`,
  `LIST SYNTHESIS_VOICES es-419`, and `X-VOICES … es-419` match `es-ES` /
  `es-MX` voices and skip the default-language fallback. Violates C-5’s
  stated matching rule and affects a real common tag. Fix region detection to
  include 3-digit regions at region position and add `es-419` cases to
  `internal/types/language_test.go`.

### SF-2. Three Fix #2 regression tests deleted without replacement

- **Where:** `git diff internal/server/session_test.go` removes
  `TestSession_NamedVoiceWithMismatchedLang_AdoptsVoiceLanguage`,
  `TestSession_EmptyVoiceWithRequestedLang_PrefersPerLangDefault`, and
  `TestSession_UnknownVoiceKnownLang_FallsBackToPerLangDefault`;
  `installPiperShapedCatalog` remains at `internal/server/session_test.go:1690-1717`
  with no callers.
- Only the first test’s language expectation changed (`ru` vs `ru-RU` now
  that `hasLanguage("ru")` matches catalog `ru-RU`); the other two still
  exercise real branches (empty/default voice + requested lang; unknown voice
  + known lang). Deleting them loses the piper params-matrix regression pins.
  Restore the two unchanged tests and update the first to assert the new
  contract (`Language="ru"` with `Voice="ru_RU-denis-medium"`, or align the
  language to the voice if that is preferred).

### SF-3. G8/ADR-0002 §6.5 test coverage gaps

- No test exercises `STOP` (as opposed to `CANCEL`) while the active request
  waits on the engine gate (`TestServer_CancelNumericIsClientUID` uses
  `CANCEL 1`), no test exercises `STOP` while waiting on the output-lease
  arbiter (`TestArbiterCancelWhileWaiting` tests the arbiter directly, not
  the STOP path), no test pins STOP-vs-702 exactly-one-terminal, and
  `TestServer_ConcurrentSpeakCancelStop` only checks clean framing/no crash,
  not the one-terminal/225-ordering invariants. Also no queued-only STOP
  no-op test. Add these per ADR §6.5(3).

### SF-4. G5 `VOICE_TYPE` is validated/stored but has no speech effect

- `SET VOICE_TYPE` now validates the 8 symbolic names, clears `Voice`, and
  `GET VOICE_TYPE` returns `NO_VOICE`/uppercase
  (`internal/server/session.go:1275-1294,1599-1608`), but
  `enqueueSpeakOpts` still substitutes a host catalog voice when `Voice` is
  empty (`:1770-1888`) and `dispatch.Request` carries no `VoiceType`
  (proto field 13 deferred with G2–G6). A client gets `209 OK VOICE SET` and
  then hears the default catalog voice with no marker. If this is intended
  as partial server-only G5, say so explicitly in `SSIP_VERBS.md` §4/§8
  (“state-only until proto negotiation”); otherwise the host substitution-skip
  from contract G5 is missing.

### SF-5. Docs vs code mismatches

- `SSIP_VERBS.md:104` lists `PUNCTUATION` success as `205 OK PUNCTUATION SET`;
  code replies `205 OK PUNCT MODE SET` (`internal/server/session.go:1385`).
- `docs/WIRE_DIVERGENCES.md:43` maps “invalid enum” to legacy `410`, but
  invalid `PUNCTUATION` and `CAP_LET_RECOGN` emit legacy `424`/`426`
  (`session.go:1370,1407`; conformance legacy test expects those).
- `docs/WIRE_DIVERGENCES.md:34` says legacy phrase `ERR COULDNT SET
  PUNCTUATION`; code emits `ERR COULDNT SET PUNCT MODE` (`session.go:1377`).
- `docs/WIRE_DIVERGENCES.md:108-110` and contract G1 cite a Python
  `SSIPClient` callback end-to-end test; only a raw-frame simulation exists
  (`conformance_test.go:353`). The existing Python integration test
  (`cmd/voicegod/integration_speechd_python_test.go:175-230`) does not assert
  callbacks (it sleeps 0.5 s and ignores them), so the stock-client callback
  path and the 225-vs-callback race remain unverified end-to-end.
- `docs/WIRE_DIVERGENCES.md:27` phrase “ERR COULD NOT SET OUTPUT MODULE” vs
  code “ERR COULDN'T SET OUTPUT MODULE” (minor).

### SF-6. Minor robustness/doc nits

- `X-VOICES en_US` (single-arg shorthand) is treated as an unknown engine
  because `looksLikeLanguageTag` rejects `_` (`session.go:2498-2524`), while
  two-arg and `LIST SYNTHESIS_VOICES` normalize `_`→`-`. Normalize before the
  shape check or document.
- `cmdListLanguages`/`cmdXLanguages` do not dedupe canonical duplicates while
  `languageCodes()` does (`enginedir.go:296-310`); harmless unless a catalog
  repeats a tag in different case.
- `beginCriticalDropClose` (`session.go:736-750`) is tested only via the
  `OnEnd` critical-drop path (`session_w6_test.go:230-284`); a dropped command
  reply / binary 5xx path is not separately pinned (behaviorally identical).
- Typo in comment: `internal/server/session_test.go:109` “all SSE/SSIP
  notification events”.

## Verified OK

- **G1 notifications:** default mask 0; parser accepts the six events + `all`
  case-insensitively, `on`/`off`, rejects non-self (`514`/`410`), bad event
  (`316`/`435`), bad state (`514`), missing (`510`/`413`), extra args (`514`);
  snapshot taken under `settingsMu` into `Request.Notify` before admission;
  per-bit gating in `OnBegin/OnEnd/OnCancel/OnIndexMark`; active entry removed
  even when the terminal event is suppressed; `OnError` bypasses mask and
  text mode emits critical `703` (7xx-safe), binary emits id-carrying
  `502`/`503`; 225 barrier preserved. Python 0.12.0 handshake really sends
  the six `SET self NOTIFICATION … on` verbs (`client.py:612-620`) with
  `index_marks` (matches `types.ParseNotifyEvent`).
- **G8 STOP/CANCEL:** `StopClient/StopAll` snapshot under `d.mu.RLock`, then
  per-worker `stateMu`, cancel only `w.active`; lanes/worker/`alive`/`quit`
  untouched; `CancelClient/CancelAll` keep retiring drain with one `703` per
  queued victim; scopes `self`/`all`/UID (`406` for `<=0`, `514`/`410` for
  junk, unknown UID no-op); `STOP` wired to `stopScope`; engine gate is now a
  buffered-1 semaphore with context-aware wait and post-acquire `reqCtx`
  check (`dispatch.go:744-805`, `triple.go:554-560`), and step 2 never cancels
  a healthy owner; lease-wait abort/residual-cancel paths unchanged and
  covered by existing arbiter tests; race tests green.
- **G10/C-1:** config default/validation for `reply_code_profile`; canonical
  and legacy code tables are actually wired in `session.go` for the tested
  matrix; `SET all`/UID mutate live sessions under `settingsMu` after
  releasing `srv.mu` (no lock inversion), new sessions unaffected; self-only
  params enforced; clamping preserved; `SET LANGUAGE` rejects invalid UTF-8
  with `501`/`412`.
- **G12:** `LIST SYNTHESIS_VOICES [language [variant]]` filters with
  `MatchLanguage` + case-insensitive variant with `none`↔empty, canonical
  output, nameless skipped, empty result still `249`, >2 args `514`;
  `X-LANGUAGES`/`X-VOICES` optional engine/language, lazy empty `283`/`284`,
  unknown engine/language `514` with hint; catalog reads are cached snapshot
  projections (no per-call index rebuild); filter cost is O(voices), same as
  the pre-existing unfiltered list.
- **G14:** empty SPEAK payload → `227 OK MESSAGE CANCELED` with no 225/events;
  `GET OUTPUT_MODULE` effective engine (explicit → default → first enabled);
  `GET VOICE_TYPE` `NO_VOICE`/uppercase; `GET CAP_LET_RECOGN` `none`;
  `HISTORY` bare/GET → `510`, unsupported → `380`/`299`, `GET CLIENT_ID`
  unchanged; index-mark CR/LF/TAB/C0 sanitisation and 256-rune cap; writer
  critical-drop poisons/close after ≤100 ms drain while advisory drops do
  not close.
- **Dispatch follow-ups:** failed-Open close is guarded by `owned` and queued
  on the executor with wedge containment; wedged queued closes get
  `onClose(ErrSinkStuck)`; shutdown path closes owned plugins inline without
  the untracked helper goroutine. Both new dispatch tests pass under `-race`.
- **Tests:** all targeted `-race` runs pass; notification tests are
  behavioural (raw wire frames, snapshot stress, failure bypass), not
  tautological.

## Risks / open questions

1. **Live client compatibility (gorca):** `docs/reports/2026-12-19-perfengineer-live-observation.md`
   records a live binary-framed gorca session issuing `STOP self` 549 times in
   6.7 h with 550 cancellations. With STOP now active-only, any queued
   utterances survive a STOP and will play after it unless gorca pairs STOP
   with CANCEL or keeps at most one in-flight message; verify against gorca
   with `/live-test` before deploy. Also confirm gorca sends the six
   `SET NOTIFICATION … on` commands (default is now off); the report lists
   `SET ×9` without breakdown.
2. **MF-1 needs real-backend validation:** after fixing engine-side
   normalization, run the espeak-ng real-tag English (`en-US`) and variant
   voice path; stub tests cannot detect the catalog-key mismatch.
3. **Python callback race remains client-side:** 225-before-events is fixed
   on the server, but stock `speechd` registers callbacks after parsing 225
   (`client.py:754-762`); an immediate 701/702 can still be dropped. The
   contract already documents this; no server-side fix expected.
4. **No live/daemon tests run in this review** (unit race tests only); the
   integration tests were only inspected/compiled indirectly via diff review.
