# ADR-0018: Language-scoped voice name uniqueness in the engine catalog contract

- **Status:** Proposed (design 2026-12-22; amends ADR-0007 and ADR-0014; awaits owner/orchestrator approval)
- **Date:** 2026-12-22
- **Deciders:** architect (design for owner/orchestrator approval); W6b implementation follow-up
- **Supersedes:** None. Amends ADR-0007 §2.6 (lint diagnostics), §2.8.2 (conformance checks) and §2.11 (voice catalog contract), and ADR-0014 §2.4 (`ValidateCatalog` rules): voice-name uniqueness is scoped to `(canonical BCP-47 language tag, exact name)` instead of engine-wide uniqueness.
- **Related:** ADR-0007 `docs/adr/0007-engine-plugin-contract-v1-external-extensibility.md`; ADR-0014 `docs/adr/0014-engine-reliability-and-contract-v2.4.md`; ADR-0017 `docs/adr/0017-voicego-ctl-and-plugin-distribution.md` (plugin install conformance); `docs/WIRE_DIVERGENCES.md` §5 (`LIST SYNTHESIS_VOICES`); `docs/PLUGIN_CONTRACT.md`; `docs/ENGINE_CONTRACT.md`; `docs/reports/2026-12-22-architect-voicego-ctl.md` §8 (install conformance); upstream libspeechd `speechd/client.py` and Orca `speechdispatcherfactory.py` (paths in §1.2).

## 0. Changelog

- 2026-12-22 — Proposed. Makes voice-name uniqueness language-scoped in the engine catalog contract, `pkg/sdk/engine.ValidateCatalog` and `enginetest` (`CheckBinaryContext`/`CheckServer`), so classic espeak/espeak-ng clean-name variant catalogs can repeat variant names across languages. Same `(canonical language, exact name)` duplicates remain contract violations. No SSIP wire, plugin protocol, SDK API, engine catalog, dispatch or state-machine change; W6b implementer updates validators/tests and contract docs.

## 1. Context

### 1.1 Observed failure

- W6b plugin installation runs `pkg/sdk/engine/enginetest.CheckBinaryContext` against the staged engine binary through `internal/pluginmgr.RunConformance` (`internal/pluginmgr/conformance.go:57-101`). The classic `espeak` plugin bundle built with `espeak_real` (`cmd/voicego-engine-espeak`) fails conformance at `pkg/sdk/engine/enginetest/check.go:255-259`:
  `ListVoices: duplicate voice name "f3" (entries ...); voice names must be unique per engine`.
- The failure is by design of the clean-name catalog: `expandWithVariants` (`cmd/voicego-engine-espeak/variants.go:31-52`) cross-multiplies each base language voice by every `!v/` overlay, emitting `{Name: "f3", Variant: "f3", Language: <base language>}` for every language. `cmd/voicego-engine-espeak-ng/variants.go:96-116` has the same cross-product. The clean-name contract (`cmd/voicego-engine-espeak/variants.go:13-25`, espeak-ng `variants.go:74-90`) intentionally puts the clean user-facing name in `Name` and `Variant`; the earlier `<base>+<variant>` form (for example `russian+f3`) leaked redundant concatenation into Orca's Voice Family dropdown.
- Hidden by CI: the real-backend conformance tests are build-tag excluded (`cmd/voicego-engine-espeak/conformance_test.go:1` `//go:build !espeak_real`; `cmd/voicego-engine-espeak-ng/conformance_test.go:1` `//go:build !espeak_ng_real`), so stub-backend CI never exercised the variant-expanded real catalog.
- The rejection exists in two public validators: `pkg/sdk/engine/enginetest/check.go:239-259` (`seenNames[name]`) and `pkg/sdk/engine/catalog.go:91-111` (`voiceNames[name]`). ADR-0007 §2.8.2/§2.11 and ADR-0014 §2.4 made engine-wide uniqueness normative; the runtime itself never required it.

### 1.2 Existing SSIP, host resolver and client semantics

- **Wire identity is a triple.** `LIST SYNTHESIS_VOICES [language [variant]]` emits one `249-<name>\t<canonical-language>\t<variant>` line per catalog entry in catalog order, with no deduplication (`internal/server/session.go:2433-2475`; `docs/WIRE_DIVERGENCES.md:342-350`). The selection verbs are `SET LANGUAGE` and `SET SYNTHESIS_VOICE`; there is no variant-selection verb.
- **Host snapshots already tolerate repeated names.** `buildCatalogIndexes` (`internal/plugin/catalog.go:117-164`) builds `VoiceNameSet`, `VoiceLangsByName` (name → set of canonical languages) and `VoiceNameToLang` (first catalog entry wins), and `EngineCatalogSnapshot.hasVoice(name, lang)` matches the language through exact, normalized and `MatchLanguage` fallbacks (`internal/server/enginedir.go:180-234`). `voiceLanguage(name)` explicitly documents that a name repeated under several languages is legal and returns the first entry (`internal/server/enginedir.go:285-317`).
- **Session voice stage uses the language.** In `enqueueSpeak` (`internal/server/session.go:2080-2164`), a voice present under the requested language is used as-is; a voice absent there but present under another language keeps the requested voice and adopts its first catalog language; otherwise the per-language or global default applies. An ambiguous language-less lookup therefore follows catalog/default settings deterministically (first entry wins), not a uniqueness guarantee; clients that care should set language explicitly.
- **Plugins resolve by language + name.** Classic espeak's `findVoice(language, name)` looks in the canonical language bucket first, then in catalog language order via `MatchLanguage`, and returns the first match (`cmd/voicego-engine-espeak/catalog.go:123-152`; espeak-ng `cmd/voicego-engine-espeak-ng/catalog.go:145`). `resolveVoice(voice, lang)` then returns the matched entry's `<lang>+<Variant>` for variant entries or the bare language token for base voices (`cmd/voicego-engine-espeak/engine.go:893-936`; espeak-ng `cmd/voicego-engine-espeak-ng/engine.go:1139`). That is how wire `SET LANGUAGE ru` + `SET SYNTHESIS_VOICE f3` becomes the native `ru+f3` without leaking that spelling to users.
- **Orca and libspeechd key by language.** `speechd.client.list_synthesis_voices` returns `(name, lang, variant)` triples (`/usr/lib/python3/dist-packages/speechd/client.py:851`), and `set_synthesis_voice` takes only the name (`:1056`). Orca creates one `VoiceFamily` per returned triple with `NAME`, `LANG`, `DIALECT` and `VARIANT` and does not deduplicate by name (`/usr/lib/python3/dist-packages/orca/speechdispatcherfactory.py:402-449`); `getVoiceFamiliesForLanguage` filters families by language, and `_set_family` sends `set_language(lang)` (plus dialect) before `set_synthesis_voice(name)` (`:233-249`). Repeated variant names across different language groups are therefore expected and disambiguated by the language selection; within any one language, names must still be unique so Orca's per-language family list is unambiguous.

### 1.3 Constraints and invariants

- `voicegod` links no TTS library; only engine plugins do. This decision changes neither linkage nor engine binaries.
- SSIP wire format, reply codes, text/binary framing and first-chunk/synth-start latency budgets are frozen. Catalog validation is control-plane only (handshake/install/lint), with no runtime path or per-chunk work added.
- Host runtime tolerance for malformed/duplicate catalogs stays unchanged (first-wins indexes); only the normative contract and public validators change.
- `Voice.Variant` is display/filter metadata and an engine-native reconstruction hint, not part of the wire selection key; resolution must stay deterministic for a given `(language, name)`.

## 2. Decision

### 2.1 Normative uniqueness rule

For every engine catalog, the uniqueness key of a non-nil `Voice` is:

`(NormalizeLanguageTag(voice.language), voice.name)`

Rules:

1. **Cross-language duplicates are legal.** Two or more voices may share the exact same `name` when their canonical BCP-47 language tags differ. For example `{Name:"f3", Language:"ru"}` and `{Name:"f3", Language:"en-US"}` are valid.
2. **Same-language duplicates remain invalid.** Two voices with the same canonical language tag and the same name are a contract violation, even if their `variant` fields differ or one is a base voice and one is a variant. A duplicate is keyed by language and name, not by `(name, language, variant)`.
3. **Language comparison uses canonical tags.** `en-us` and `en-US` normalize to the same tag and collide; `en` and `en-US` are different canonical tags and may both carry the same name. Empty or non-canonical language tags are still reported by the existing per-field checks; duplicate detection uses the normalized tag consistently.
4. **Name comparison is exact and case-sensitive.** No case folding or Unicode normalization is applied to names; names with whitespace/control characters remain invalid as today. The diagnostic includes both entry indices and the canonical language.
5. **Other catalog rules are unchanged.** Per-field syntax, declared language membership, canonical language tags, variant controls, gender values, defaults membership and `default_punctuation` checks remain as specified in ADR-0007/ADR-0014. `default_voice` membership remains a name lookup in the voice catalog, paired with the existing `default_language` checks; this ADR does not make `default_voice` language-scoped.
6. **Enforcement stays split as before.** `pkg/sdk/engine.ValidateCatalog` reports duplicate language+name as a catalog issue (and `voicegod --lint` keeps its existing ADR-0014 warning severity), while `enginetest` conformance treats it as an error, so plugin installation fails conformance for same-language duplicates. Host runtime remains tolerant and first-wins.

### 2.2 Resolver behavior and failure modes

- No resolver behavior is changed by this ADR. The host continues to resolve a requested voice against the selected/default language via `hasVoice(name, lang)`, falling back to first-catalog-entry language adoption when the name exists only under another language (`internal/server/session.go:2080-2164`). Within a canonical language the name is now guaranteed unique; across languages the client's language selection disambiguates.
- Ambiguous language-less or primary-tag-fallback lookups retain the existing deterministic catalog-order/first-wins behavior (`internal/plugin/catalog.go:117-164`, `internal/server/enginedir.go:285-317`). Clients that need a specific variant must set the language first, as Orca does. This is documented as existing behavior, not an error added to the request path.
- Engine plugins must accept `(language, name)` and map clean variant names through their own catalog (`findVoice` and `resolveVoice` in the espeak/espeak-ng plugins). No engine is required to rename variants or change its catalog emission.
- Failure modes are limited to catalog validation: an engine with a same-language duplicate fails handshake-time conformance/install and is flagged by `ValidateCatalog`/lint; no new runtime failure, retry, queue, backpressure or cancellation state is introduced. `--no-check` remains an explicit operator conformance opt-out, not an exception to the catalog contract.

### 2.3 Scope, ownership and compatibility

- **W6b implementer (go-engineer)** changes the duplicate-key maps in `pkg/sdk/engine/enginetest/check.go:239-259` and `pkg/sdk/engine/catalog.go:91-111` to key by `(NormalizeLanguageTag(language), exact name)`, keeps a separate name set for `default_voice` membership, updates diagnostics and unit tests, and updates the affected contract documents (`docs/PLUGIN_CONTRACT.md`, `docs/ENGINE_CONTRACT.md`, `docs/PLUGIN_DEV.md`, `docs/PLUGIN_SDK.md`, `docs/CONFIG.md` as applicable) to state language-scoped uniqueness.
- **This ADR owns** only `docs/adr/0018-language-scoped-voice-name-uniqueness.md` and the matching row in `docs/decisions.md`; code and other docs are W6b's.
- **No compatibility bump.** No proto field, RPC, SSIP verb/reply, engine binary, catalog emission, public Go API signature or SDK API changes. This is a normative clarification plus validator alignment; no protocol minor or SDK version bump is required by this decision.
- **Out of scope:** `internal/testutil/fakeengine/config.go:263` has its own test-fixture uniqueness check; align it only if a fake catalog with cross-language duplicates is needed. No dispatch/sink/queue/state-machine changes.

## 3. Alternatives considered

- **Keep engine-wide uniqueness and rename variants globally (`<lang>+<variant>` or a language prefix).** Rejected: it reverses the 2026-06-07 clean-name contract, reintroduces concatenated labels and ambiguous display-name behavior in Orca's Voice Family dropdown, changes user-facing voice identifiers, and solves a validator artifact rather than a runtime need. SSIP/Orca already treat the language as part of voice identity.
- **Uniqueness by the full `(language, name, variant)` triple.** Rejected: `SET SYNTHESIS_VOICE` carries only the name, and Orca's `_set_family` sends language then name, not variant (`speechd/client.py:1056`, `orca/speechdispatcherfactory.py:233-249`). Variant is listing/filter metadata and an engine-native reconstruct hint, so allowing two entries with the same `(language, name)` and different variants would leave lookup ambiguous and make plugin `findVoice(language, name)` order-dependent.
- **Add a conformance skip/exception flag for "variant-expanded" catalogs, or rely on `--no-check`.** Rejected: it hides the contract mismatch instead of fixing it, makes the default install guarantee depend on an engine-specific escape hatch, leaves core `espeak-ng` catalogs formally invalid, and would leave `ValidateCatalog`/lint disagreeing with `enginetest`. `--no-check` remains an explicit operator opt-out for unavailable execution environments, not the contract answer.
- **Deduplicate names by dropping variant entries or merging catalogs.** Rejected: it loses timbre variants (or folds them into one entry), changes the catalog seen by Orca and by `resolveVoice`, and prevents users from selecting `f3`/`klatt`/etc. under each language.
- **Do nothing / leave the failure for W6b to skip.** Rejected: the classic espeak plugin bundle cannot install with conformance enabled, and the same defect blocks espeak-ng real builds and third-party engines that surface formant variants per language.

## 4. Consequences

- **Positive:** classic espeak and espeak-ng clean-name variant catalogs become conformant; W6b plugin install conformance succeeds without skipping; user-facing voice names and Orca's per-language families stay clean; third-party engines can expose the same variant name under multiple languages without artificial renaming; the contract now matches the host/plugin/Orca behavior already implemented.
- **Negative / obligations:** catalog authors and consumers must treat `(language, name)` as the voice key; repeated names across language groups appear in `LIST SYNTHESIS_VOICES` and in CLI/ctl listings, so tools must not assume global name uniqueness. Within one canonical language, names remain unique; a same-language duplicate is still an error/failed conformance. Language-less lookups retain first-catalog-entry ambiguity rather than gaining a new error.
- **Failure modes:** same-language duplicate → conformance error and `ValidateCatalog` issue (lint warnings unchanged by ADR-0014 severity rules); cross-language duplicate → accepted; malformed/empty tags and other field violations → existing diagnostics unchanged. A plugin that emits duplicate `(language, name)` entries will still be rejected at install, so catalog-generation bugs are caught.
- **No hot-path impact:** catalog snapshots stay immutable after handshake, no dispatch, queue, backpressure, cancellation, pause or sink code changes, and timing targets (≤50 ms first chunk, ≤30 ms p99 synth-start) are unaffected.
- **Residual risks to verify during implementation:** (1) the real espeak/espeak-ng expanded catalogs may contain a same-language collision not visible in stub CI (for example a base voice name equal to a variant name in one language); if so, the engine catalog generator must fix that entry rather than this ADR relaxing same-language uniqueness; (2) real-backend conformance build tags excluded these catalogs before, so newly enabled coverage may expose unrelated conformance findings; (3) Orca live behavior with repeated variant labels across language groups should be smoke-tested under an isolated test daemon.
- **Documentation follow-up:** ADR-0007 §2.6/§2.8.2/§2.11 and ADR-0014 §2.4 are amended by this ADR; W6b updates `docs/PLUGIN_CONTRACT.md`, `docs/ENGINE_CONTRACT.md`, `docs/PLUGIN_DEV.md`, `docs/PLUGIN_SDK.md` and `docs/CONFIG.md` (if they repeat the old rule). `docs/WIRE_DIVERGENCES.md` needs no wire change, only a cross-reference if W6b chooses to add one.

## 5. Metrics / how to validate

No code gate is run for this docs-only ADR. Acceptance criteria for the W6b/test follow-up (commands are the validation plan, not executed here):

1. **Validator unit tests:** in `pkg/sdk/engine/catalog_test.go` and `pkg/sdk/engine/enginetest/enginetest_test.go`:
   - same name under two different canonical languages (`ru` and `en-US`) produces no duplicate issue/error;
   - same name under the same canonical language (including `en-us` vs `en-US`, and same language with different variants or base+variant) produces a duplicate issue/error naming both entries and the canon language;
   - exact-name case sensitivity and all existing catalog checks (empty/whitespace/control, declaration, gender, defaults, punctuation) remain unchanged;
   - `default_voice` membership still resolves by name and existing `TestBrokenFakesFail` duplicate expectation is updated to a same-language fixture.
2. **Real-backend conformance:** enable a real-tag conformance path for both engines (`go test -tags espeak_real ./cmd/voicego-engine-espeak`, `go test -tags espeak_ng_real ./cmd/voicego-engine-espeak-ng`, or the W6b install conformance harness); classic espeak and espeak-ng catalogs pass with 0 duplicate-name errors. Confirm no same-language collision exists in the generated catalogs.
3. **Plugin install e2e:** install the classic `espeak` bundle with conformance enabled (default); exit 0, installed engine appears via `X-ENGINES`, and `LIST SYNTHESIS_VOICES` still emits clean `f3`/`klatt` names across language groups. A crafted same-language duplicate catalog must still fail install conformance (exit 4).
4. **SSIP resolution regression:** with the isolated test daemon, `SET LANGUAGE ru` + `SET SYNTHESIS_VOICE f3` resolves to the `ru` variant (plugin `resolveVoice` → `ru+f3`); `LIST SYNTHESIS_VOICES ru` returns the per-language variant entries; a language-less ambiguous selection follows existing default/first-entry behavior; wire golden output is unchanged except for the increased count of legitimate variant lines.
5. **Orca smoke (live-test isolated):** Orca's Voice Family list shows one family per `(name, language, variant)`, no `russian+f3`-style concatenated names, and selecting Russian `f3` sends `SET LANGUAGE ru` before `SET SYNTHESIS_VOICE f3` and speaks with the expected variant. No production daemon, speech-dispatcher or live audio stack is touched.
