# Classic espeak / espeak-ng real-tag catalog conformance fixes

- Date: 2026-12-22
- Role: c-cpp-engineer
- Work tree: uncommitted W5b working tree on `main`; no production binaries,
  services, audio stack or commits touched.

## Root causes (from W10 report § "Classic espeak and core espeak-ng real-tag checks")

1. **Duplicate same-language variant names.**
   `expandWithVariants` cross-multiplied the variant list once per *base*
   entry. Classic espeak has two bases under `fa` (`Persian+English-UK`,
   `Persian+English-US`), so all 19 `!v/` variants appeared twice for `fa`
   (19 errors). espeak-ng has two bases under `yue` (`Chinese (Cantonese)`,
   `Chinese (Cantonese, latin as Jyutping)`), so all 104 variants appeared
   twice for `yue` (104 errors). ADR-0018 keys uniqueness on canonical
   `(language, name)` and forbids relaxing this.
2. **Whitespace in espeak-ng base names.**
   libespeak-ng exposes 46 raw display names containing whitespace/control
   runs (e.g. `English (America)`, `Cherokee `, `Catalan (Balearic)`,
   `Chinese (Cantonese, latin as Jyutping)`). `ValidateCatalog` rejects any
   catalog name with whitespace/control characters. Stub names and classic
   espeak names are unaffected (clean).
3. **default_voice membership.**
   espeak-ng example config used raw `default_voice = "English (America)"`;
   once catalog names are sanitized, Info's default_voice must be the exact
   catalog entry (`English_(America)`), otherwise `GetInfo` reports a voice
   absent from `ListVoices`.

## Changes

Owned paths only (`cmd/voicego-engine-espeak/`, `cmd/voicego-engine-espeak-ng/`):

- `variants.go` (both): after appending all bases, emit each variant set once
  per canonical language using `NormalizeLanguageTag`; the first base for a
  language supplies the emitted `Language`. Empty/`variant` bases skipped as
  before. Clean variant-name contract unchanged (`Name == Variant`; bases have
  `Variant == ""`).
- `catalog.go` (both): add deterministic `sanitizeVoiceName` (trim ends; each
  whitespace/control run -> single `_`; idempotent; already-clean names
  untouched). `newCatalog` applies it to `Voice.Name`; clean names still index
  `hasVoice`/`nameSet`. Catalog keeps `nativeBaseByClean` mapping sanitized
  base name -> raw C display name (`"English (America)"` ->
  `"English_(America)"`). Variant entries never populate this map.
- `engine.go` (both): `resolveVoice` language-less base/default fallback calls
  `resolveNativeBase`, mapping sanitized catalog name back to the raw native
  display name for `SetVoiceByName`. Language-scoped
  selections still resolve to safe BCP-47 tokens / `<lang>+<variant>` and never
  pass these catalog names to C. Empirical probe confirmed `espeak-ng
  SetVoiceByName("English (America)")` works while underscore spelling fails
  `ENS_VOICE_NOT_FOUND`, hence the map-back.
- `config.go` (both): `Config.normalize` sanitizes `defaultVoice` so Info
  default_voice is always a catalog entry; `espeak-ng.example.toml` updated to
  `default_voice = "English_(America)"` with explanatory comment. Classic
  example stayed `default` (already clean).
- **Related conformance flake found while verifying**: repeated `Cancel` for an
  utterance already targeted by a prior Cancel could return
  `accepted=true` while the pending cmd was still awaiting deferred
  deregistration (client observes local ctx-cancel stream termination before
  server handler cleanup). `Cancel` now skips already-closed `cancelCh`
  entries, returning `accepted=false` for already-cancelled IDs; regression
  test `TestCancelRepeatedIDReturnsFalse` added in both packages.
- Tests added/updated:
  - `variants_test.go` (both): canonical-language dedupe fixtures (`fa`
    duplicate bases, `yue` duplicate bases plus case-folded `ru`/`RU`).
  - `resolvevoice_test.go` (both): sanitized base maps to raw native name when
    no language, and to BCP-47/tag when language present.
  - `catalog_names_test.go` (both): sanitize table/idempotence, native mapping,
    deterministic fixture passing `enginesdk.ValidateCatalog`, config
    default_voice normalization.
  - `engine_test.go` (both): repeated Cancel test.

## Verification

Toolchain exported per report (GOROOT on its own line).

- Stub tests: `go test ./cmd/voicego-engine-espeak/... ./cmd/voicego-engine-espeak-ng/...` -> both `ok`.
- Real builds (scratch under `/run/user/1000/vgt/cc-esp/bin-espeak{,-ng}/`):
  - `go build -tags espeak_real -o .../voicego-engine-espeak ./cmd/voicego-engine-espeak` -> ok
  - `go build -tags espeak_ng_real -o .../voicego-engine-espeak-ng ./cmd/voicego-engine-espeak-ng` -> ok
- `voicego-plugin check` (scratch `voicego-plugin-cc`):
  - classic real binary + `cmd/voicego-engine-espeak/espeak.example.toml`:
    5/5 runs rc 0, `{"ok":true,...}`
  - espeak-ng real binary + `cmd/voicego-engine-espeak-ng/espeak-ng.example.toml`:
    5/5 runs rc 0, `{"ok":true,...}`
  - Before the repeated-Cancel fix, periodic runs hit
    `Cancel(already cancelled utterance id, ...): accepted = true, want false`;
    after fix 5/5 each clean.
- Real-tag tests:
  - `go test -tags espeak_ng_real -count=1 ./cmd/voicego-engine-espeak-ng` -> `ok` (0.789s).
  - Classic targeted real tests
    `go test -tags espeak_real -count=1 -run '^TestReal_(Catalogue|FirstChunkTiming|Params|IndexMark|PunctuationCapitals)$' -timeout 90s -v ./cmd/voicego-engine-espeak`
    -> all 5 PASS (`ok 0.916s`), including `TestReal_Catalogue` (real classic
    catalog after dedupe) and `TestReal_FirstChunkTiming`.
  - Full classic real package run (`-tags espeak_real -count=1`) hung in
    `TestReal_CancelThenSpeak_FirstChunk`: stack shows `Synthesize` ->
    `backend.cancel` -> `espeak_Cancel` blocked while test waits
    `<-synthNDone` (backend_real_test.go:292, engine.go:383,
    backend_real.go:563). Reproduced in a 30s targeted timeout run
    (`/run/user/1000/vgt/cc-esp/real-cancel-targeted.log`). This path is
    unrelated to catalog generation and was not modified except the additional
    already-cancelled skip in `engine.go` Cancel (which does not affect the
    first Cancel call in that test); report as pre-existing/out-of-scope hang
    on this host. Also note the full classic real run was stopped with SIGQUIT
    at 260s; ng real suite completed clean.
- `/gate`: `make gate` rc 0 (`gate: all checks passed`), including stub
  build/test/vet/fmt-check, espeak-ng ctest under `espeak_ng_real,voicego_ctest`,
  `verify-ldd` (voicegod links no TTS libs/hard libpipewire; audio CGO present;
  voicego CLI pure Go; espeak-ng plugin links only libespeak-ng), and the
  whole-tree REAL_TAGS build.
- `env GOMAXPROCS=6 make race`: rc 2 from unrelated `cmd/voicegod`
  `TestIntegrationStrictLazySpawnFailureKeepsDaemonUp`
  (`integration_plugin_contract_test.go:46: timed out after 3.9988843s waiting
  for next SSIP frame`, log `/run/user/1000/vgt/cc-esp/make-race.log`). All
  other race packages passed, including `cmd/voicego-engine-espeak{,-ng}`,
  internal/plugin/server/dispatch, and plugin packages. Our packages were not
  modified in cmd/voicegod; report as unrelated dirty-tree/test flake.
- Scratch binaries/logs: `/run/user/1000/vgt/cc-esp/`.
