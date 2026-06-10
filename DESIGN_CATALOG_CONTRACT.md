# DESIGN — Catalog + Contract Layer

Status: DESIGN, awaiting owner approval. No source code changed.
Authority: this doc + voicego/SPEC.md v2 + AUDIT.md §"Catalog + fallback
cascade audit — owner's spec gap analysis — 2026-06-02" + the project's
two CLAUDE.md files. Cross-refs: DESIGN_OBSERVABILITY.md (host spine),
DESIGN_PHASE1.md (engine/sink contracts), DESIGN_PHASE2.md (AchievedParams).

Design document. Implementation follows after approval below.

Scope:

- A correctness layer for the catalog + cascade subsystem currently
  centred on `internal/server/session.go::enqueueSpeak` (lines 968–992)
  and `internal/plugin/{plugin,supervisor,catalog}.go`.
- Three BLOCKERs from AUDIT.md must close: (1) no cross-engine lang
  routing, (2) no loud terminal error, (3) catalog lies about
  synthesizability (rhvoice "Alan" silent).
- Adds: per-language default voice, dedup, UTF-8 strictness,
  case-insensitive matching, optional NFC normalisation, plugin-SDK
  observability spine.
- Non-goals (§18): SSIP wire changes, out-of-process catalog, live
  catalog reload, espeak-ng stateful library bug (separate track).

------------------------------------------------------------------------

## 1. PROBLEM RESTATEMENT

The v2.0.3 cascade in `session.go:968-992` substitutes voice/language
within the SAME engine when the catalog says the request is unsupported.
That defends against the speech-dispatcher 502 only when (a) the engine
declares a `DefaultVoice`/`DefaultLanguage`, (b) those defaults actually
synthesize, and (c) the lang the client wants is one the engine speaks.
Today none of those preconditions is guaranteed:

- **rhvoice "Alan" silent** — `cmd/voicego-engine-rhvoice/backend_stub.go:98`
  advertises `Alan` (en-GB) in `ListVoices`. The real RHVoice library
  rejects "Alan" at `RHVoice_new_message` time (NULL return). The
  catalog is a LIE; voicegod has no way to know; the SPEAK reaches
  dispatch and lands as silent audio, no error to the client.
- **espeak-ng catalog rewrite hides BCP-47 vs display-name** — the
  catalog claims "Russian" the display name; clients/Orca expect BCP-47
  `ru`; mismatch produces a 502, the v2.0.3 cascade papers over it for
  ONE engine pair but not for any cross-engine misroute.
- **No cross-engine routing** — `session.go:973` substitutes within the
  same engine; if the session is on `rhvoice` and the client asks
  `lang=fr`, no other engine is considered, the rhvoice default
  (Russian) is dispatched and the user hears the wrong language at best,
  silence at worst.
- **No loud terminal failure** — `session.go:992` falls through to
  dispatch even when the cascade exhausts; the client sees an OK SPEAK
  reply for a request that will produce nothing.
- **Catalog has no dedup, no per-lang default, no case-insensitive
  matching, no UTF-8 strictness, partial-catalog (lazy engine) semantics
  are ambiguous.** Plugin SDK has no metrics/logger/span surface, so
  even when we land the cascade we can't observe it from inside the
  plugin.

The fix is a small, dedicated subsystem — `internal/catalog/` — that
owns the source of truth for "what is synthesizable" and a single,
documented helper (`ResolveSpeechTriple`) that turns SSIP intent into a
dispatchable `(engine, voice, language)` triple or a loud SSIP error.

------------------------------------------------------------------------

## 2. CATALOG MODEL — source of truth

New internal package: `voicego/internal/catalog/`. Reads-only to the
session goroutines. Single writer (the catalog-builder goroutine,
§11). Pointer-swap publication via `atomic.Pointer[GlobalCatalog]`.

### 2.1 Types (Go-flavoured, final names subject to engineer)

```go
package catalog

// LangCode is BCP-47 normalised at ingest (lowercase, '-' separator).
// Display names are NOT LangCodes; they live in Language.DisplayName.
type LangCode string

// NormalisedKey is strings.ToLower(norm.NFC(s)). Used ONLY for lookup;
// never dispatched.
type NormalisedKey string

// EngineName is the EngineDirectory engine name (unique, validated at
// boot). Stored verbatim — it's already the canonical form on the wire.
type EngineName string

// Voice is the canonical voice record. id is the plugin-accepted
// identifier (e.g. rhvoice "Irina", espeak-ng "ru", piper
// "ru_RU-denis-medium"). display_name is human-facing. languages may
// be more than one (e.g. multilingual rhvoice voices).
type Voice struct {
    ID           string
    DisplayName  string
    Languages    []LangCode
    Gender       enginev1.Gender  // optional; pkg/api/engine/v1
    Age          enginev1.Age     // optional
}

type Language struct {
    Code        LangCode
    DisplayName string
}

// Capabilities mirrors the proto EngineCaps already in
// pkg/api/engine/v1; not redeclared here, embedded by reference.
type EngineCatalog struct {
    Engine        EngineName
    Voices        []Voice
    Languages     []Language
    DefaultVoice  map[LangCode]string // PER-LANG default voice id.
                                      // Closes BLOCKER's HIGH-1 (no per-lang default).
    Capabilities  *enginev1.EngineCaps
    State         EngineState         // EAGER_READY | LAZY_COLD | LAZY_READY | DEAD | EXCLUDED
}

type EngineState int
const (
    StateUnknown EngineState = iota
    StateEagerReady
    StateLazyCold     // registered, never spawned; catalog empty
    StateLazyReady    // spawned once; catalog populated
    StateDead         // last-known catalog kept (SPEC §7.6)
    StateExcluded     // boot/validation failure; cascade skips
)

// Triple is the result of ResolveSpeechTriple — exactly what the
// dispatcher should ship.
type Triple struct {
    Engine EngineName
    VoiceID string   // canonical plugin id, NOT the SSIP display name
    Language LangCode
}

// GlobalCatalog is the immutable snapshot published by the builder.
// All maps are pre-sized; never mutated after Publish.
type GlobalCatalog struct {
    Engines map[EngineName]*EngineCatalog

    // ByLang is the cross-engine routing index — closes BLOCKER-1.
    // Engines listed in EngineDirectory.Engines() order
    // (deterministic). A lazy-cold engine appears here only if a prior
    // spawn populated it; cascade ignores StateLazyCold/Dead/Excluded.
    ByLang map[LangCode][]EngineName

    // Index is the case-fold dedup map. Key = NormalisedKey of the
    // input string (voice or lang or engine name). The value lists
    // every engine+voice+lang that matches. Cascade walks this for
    // BLOCKER-1 voice lookup.
    Index map[NormalisedKey][]Triple

    // BuiltAt is for observability.
    BuiltAt time.Time
}

// Snapshot returns the currently-published GlobalCatalog. Lock-free,
// zero alloc.
type Store interface {
    Snapshot() *GlobalCatalog
}
```

### 2.2 Public API (internal/catalog/)

```go
// New constructs the builder. Reads from EngineDirectory + the
// supervisor's engine-state event channel.
func New(deps Deps) (*Builder, error)

type Deps struct {
    Dir       server.EngineDirectory   // already abstracted
    Events    <-chan supervisor.Event  // engine state transitions
    Logger    *slog.Logger
    Metrics   *metrics.Registry
    RootCtx   context.Context
}

// Builder is the single-writer goroutine driver (§11).
type Builder struct{ /* unexported */ }

func (*Builder) Run(ctx context.Context) error // blocks until ctx done
func (*Builder) Snapshot() *GlobalCatalog       // lock-free read
```

The Builder is the only writer to the `atomic.Pointer[GlobalCatalog]`.
Session goroutines call `Snapshot()` once per SPEAK; the resolver works
off that pointer for the duration of the request (no torn reads).

### 2.3 ResolveSpeechTriple — the single resolver

```go
// ResolveSpeechTriple is a pure function: same inputs, same outputs,
// no I/O, no allocs on the hot path beyond the optional error string.
// All inputs are presumed UTF-8-valid (validation is upstream at SSIP
// boundary §7).
func ResolveSpeechTriple(
    req Request,                  // engine / voice / lang / text (text unused, kept for caller symmetry)
    sess SessionState,            // last-resolved engine, last-resolved voice
    defaults Defaults,            // server's [defaults] table
    cat *GlobalCatalog,           // snapshot
) (Triple, ResolveError)

type Request struct {
    Engine string  // wire string, may be ""
    Voice  string  // wire string, may be ""
    Lang   string  // wire string, may be ""
}

type SessionState struct {
    Engine   EngineName // SET OUTPUT_MODULE sticky
    LastVoice string
}

type Defaults struct {
    Engine EngineName
    Voice  string
    Lang   LangCode
}

// ResolveError is a structured terminal cascade failure (§4 step 6).
// Empty (zero-value, Reason == ResolveOK) on success.
type ResolveError struct {
    Reason       ResolveReason
    Engine       EngineName
    Lang         LangCode
    Voice        string
    Suggestion   string  // for the SSIP message body
}

type ResolveReason int
const (
    ResolveOK ResolveReason = iota
    ResolveErrNoEngineForLanguage  // BLOCKER-2 terminal: no engine speaks the requested lang
    ResolveErrNoVoiceForLanguage   // engine known, lang known, no voice maps to it AND no default
    ResolveErrInvalidUTF8           // upstream validation failure (returned by SSIP layer)
    ResolveErrUnknownEngine         // engine name doesn't exist (after case-fold)
)
```

Mapping to SSIP wire codes (the session layer translates):

| ResolveReason | SSIP code | Message |
|---|---|---|
| ResolveErrNoEngineForLanguage | 4xx (new: 414) | `ERR NO ENGINE FOR LANGUAGE <code>` |
| ResolveErrNoVoiceForLanguage | 4xx (new: 415) | `ERR NO VOICE FOR LANGUAGE <code>` |
| ResolveErrInvalidUTF8 | 4xx (new: 412) | `ERR INVALID UTF-8` |
| ResolveErrUnknownEngine | 4xx (new: 413) | `ERR UNKNOWN ENGINE <name>` |

The 4xx codes are added to `internal/ssip/codes.go` — backward
compatible (clients that don't recognise them treat as generic 4xx
error per SSIP convention).

### 2.4 What stays where

- `internal/server/enginedir.go::EngineCatalogSnapshot` STAYS as the
  server's projection (it's already a clean read-only shape). The
  builder publishes `GlobalCatalog`; the existing per-engine
  `Catalog(name)` accessor on EngineDirectory continues to return the
  same `EngineCatalogSnapshot` it does today, plus the new
  `DefaultVoiceByLang map[LangCode]string` field (proto-wire change,
  see §14).
- The `EngineDirectory` interface gains ONE method:
  `Snapshot() *catalog.GlobalCatalog`. Session uses it; the noop
  directory returns nil; the cmd/voicegod adapter delegates to the
  builder.

------------------------------------------------------------------------

## 3. CATALOG TRUTHFULNESS — plugin-side dry-run (closes BLOCKER-3)

Each plugin's `catalog.go::newCatalog` performs a DRY-RUN per voice
when constructing the catalog. Voices that fail are DROPPED
(WARN-logged via the new SDK Logger, §9) before the catalog reaches
the host.

### 3.1 Per-engine probes (engineer-owned implementation)

| Plugin | File | Probe |
|---|---|---|
| espeak-ng | `cmd/voicego-engine-espeak-ng/catalog.go` | `espeak_ng_SetVoiceByName(voice)` non-zero return ⇒ drop; followed by `espeak_ng_Synthesize("a", ...)` checking PCM bytes returned within ~50 ms. |
| espeak (legacy) | `cmd/voicego-engine-espeak/catalog.go` | `espeak_SetVoiceByName + espeak_Synth` same shape. |
| rhvoice | `cmd/voicego-engine-rhvoice/backend_real.go::listVoices` | `RHVoice_new_message(profile)` returns NULL ⇒ drop. Closes BLOCKER-3 exactly. Then `RHVoice_speak_message` non-zero sample check. |
| piper | `cmd/voicego-engine-piper/catalog.go` | `OfflineTts.Generate("a")` non-zero sample slice. |

Budget: 10–50 ms / voice. rhvoice (~24 voices) ⇒ ~1.2 s extra at
plugin init. Acceptable for once-per-spawn; not on SSIP hot path.

### 3.2 Contract requirement (this design REQUIRES it)

The catalog the plugin publishes via the gRPC `GetCatalog` RPC MUST
contain only voices that pass the dry-run on this host. Plugins that
fail to do so violate the catalog contract; the host must accept the
catalog as-given (catalog truthfulness is the plugin's
responsibility, §8) but a host-side smoke probe at boot (single
SSIP-side `Validate(default_voice, default_lang)` call per engine —
already exists in `plugin.go:326`) catches the most egregious lies
and excludes the engine.

### 3.3 TOML knob

`[engines].strict_catalog_truthfulness = true` (default true).
`false` opts out for development (e.g. running against a backend
that's known to mis-report; never set in production). The plugins
read this via the existing per-engine config TOML; the host has no
say in the per-voice probe (it has no library handles).

------------------------------------------------------------------------

## 4. CASCADE RESOLUTION ALGORITHM (REWRITES session.go:968-992)

The current block in `session.go:968-992` becomes a single call:

```go
trip, rerr := catalog.ResolveSpeechTriple(req, sessState, defaults, snap)
if rerr.Reason != catalog.ResolveOK {
    s.reply(mapResolveErrorToSSIP(rerr))
    return 0, rerr
}
engineName, voice, lang = trip.Engine, trip.VoiceID, trip.Language
```

### 4.1 Algorithm (pseudocode)

```
INPUT: req{engine, voice, lang}, sess{engine, lastVoice}, defaults{engine, voice, lang}, cat *GlobalCatalog

1. // engine resolution
   engine = NormaliseEngine(req.engine)
   if engine == "" { engine = sess.engine }
   if engine == "" { engine = defaults.engine }
   // case-fold lookup in cat.Engines
   if engine not in cat.Engines (after normalising key) → ResolveErrUnknownEngine

2. lang = NormaliseLang(req.lang)        // BCP-47 normalisation (lowercase, '-')
   if lang == "" { lang = defaults.lang } // session may have a SET LANGUAGE, treat as request shape

3. voice = req.voice                     // preserve display-case for log/UX
   voiceKey = NormalisedKey(voice)

4. // Step A — engine speaks the requested language?
   if lang != "" AND engine.HasLanguage(lang):
       resolvedEngine = engine
       resolvedLang   = lang
       goto VOICE_RESOLUTION

5. // Step B — cross-engine routing (closes BLOCKER-1)
   if lang != "":
       for cand in cat.ByLang[lang]:               // deterministic order
           if cand.State in {EagerReady, LazyReady} AND cand.HasLanguage(lang):
               resolvedEngine = cand
               resolvedLang   = lang
               // optional opportunistic kick for lazy engines NOT yet ready:
               for laz in cat.ByLang[lang] where State == LazyCold:
                   sup.KickSpawn(laz) // non-blocking; for next request
               goto VOICE_RESOLUTION

       // Step C — no engine speaks lang. Loud terminal error (BLOCKER-2).
       return ResolveErrNoEngineForLanguage{Lang: lang, Suggestion: nearestLang(lang)}

6. // lang was empty AND engine resolved → keep engine, lang stays empty;
   // VOICE_RESOLUTION will use engine's DefaultLang fallback.

VOICE_RESOLUTION:
7. // Step D — explicit voice lookup, case-fold
   if voice != "":
       triples = cat.Index[NormalisedKey(voice)]
       // prefer the resolved engine if it owns the voice
       for t in triples:
           if t.Engine == resolvedEngine AND (resolvedLang == "" OR t.Language == resolvedLang):
               return Triple{resolvedEngine, t.VoiceID, t.Language or resolvedLang}, OK
       // engine doesn't own it but some other engine does → switch
       for t in triples:
           if cat.Engines[t.Engine].State in {EagerReady, LazyReady} AND
              (resolvedLang == "" OR t.Language == resolvedLang):
               return Triple{t.Engine, t.VoiceID, t.Language}, OK
       // voice unknown globally → fall through to default

8. // Step E — engine's per-lang default
   eng := cat.Engines[resolvedEngine]
   if resolvedLang != "":
       if vid, ok := eng.DefaultVoice[resolvedLang]; ok:
           return Triple{resolvedEngine, vid, resolvedLang}, OK

9. // Step F — engine's global default (DefaultVoice for engine's primary lang)
   if eng.DefaultVoice[eng.PrimaryLang] != "":
       return Triple{resolvedEngine, eng.DefaultVoice[eng.PrimaryLang], eng.PrimaryLang}, OK

10. // Step G — exhausted (BLOCKER-2 terminal)
    return ResolveErrNoVoiceForLanguage{Engine: resolvedEngine, Lang: resolvedLang, Voice: voice}
```

### 4.2 Branching diagram (text)

```
                      enqueueSpeak
                          │
                          ▼
                  +--------------+
                  | normalise +  |
                  | UTF-8 check  |
                  +------+-------+
                         │ ok
                         ▼
                  +--------------+
                  | engine pick  |     (defaults.engine ⇒ sess.engine ⇒ req.engine)
                  +------+-------+
                         │
        ┌────────────────┼──────────────────┐
        │                ▼                  │
        │      engine.HasLanguage(lang)?    │
        │       yes            no           │
        │        │              │           │
        │        ▼              ▼           │
        │   VOICE_RES.   cat.ByLang[lang]?  │
        │                  yes      no      │
        │                   │       │       │
        │                   ▼       ▼       │
        │              switch    Step C     │
        │             engine     ERR NO     │
        │                │      ENGINE FOR  │
        │                ▼      LANGUAGE    │
        │           VOICE_RES.   (terminal) │
        │                                   │
        └───────────────────────────────────┘
                         │
                         ▼
                  +--------------+
                  | voice case-  |   (cat.Index[NormalisedKey(voice)])
                  | fold lookup  |
                  +------+-------+
                    hit/miss
                         │
        ┌────────────────┼─────────────────┐
        │     hit         │       miss     │
        │      │          │        │       │
        │      ▼          │        ▼       │
        │ canonical id    │ Step E:        │
        │ + (maybe        │ eng.DefaultVoice[lang]
        │  switch engine) │        │       │
        │      │          │        ▼       │
        │      │          │ Step F:        │
        │      │          │ eng.DefaultVoice[primary]
        │      │          │        │       │
        │      ▼          │        ▼       │
        │   dispatch      │   ERR NO VOICE │
        │                 │   FOR LANGUAGE │
        │                 │   (terminal)   │
        └─────────────────┴────────────────┘
```

The cascade is EXPLICIT — at every miss the algorithm either advances
to a strictly stronger fallback or returns a typed error. There is no
silent fall-through.

### 4.3 Why a pure function

`ResolveSpeechTriple` has no I/O, no mutex, no goroutine. The session
goroutine calls it; the resolver reads a snapshot pointer. This is
testable with table-driven tests (§15), trivially raceable, and zero
alloc on success (the returned Triple is value-typed, the
ResolveError is zero-value when Reason==OK).

------------------------------------------------------------------------

## 5. CASE-INSENSITIVE MATCH, CASE-PRESERVING DISPATCH

Match at the SSIP boundary, dispatch with the catalog's canonical id.

### 5.1 Normalisation

```go
import "golang.org/x/text/unicode/norm"

func NormalisedKey(s string) NormalisedKey {
    // NFC normalises composed/decomposed forms ('ё' vs 'е'+combining)
    // ToLower folds case using Unicode mapping (not Go's ASCII-only one).
    return NormalisedKey(strings.ToLower(norm.NFC.String(s)))
}
```

Applied to: voice names, language codes (after BCP-47 normalisation
strips '_' → '-'), engine names. NOT applied to: free text (SPEAK
payload). NOT applied to: AchievedParams numeric fields.

### 5.2 Two-tier matching

- **Lookup** uses the NormalisedKey. So `Anna`, `anna`, `ANNA`, `Аnnа`
  (Cyrillic А) all hit the same entry.
- **Dispatch** uses the catalog's `Voice.ID` — the canonical plugin
  identifier. The plugin sees what it indexed, byte-for-byte, never
  the client's case-variant.

This solves Orca's recurring class of mis-routes (clients with
different case rules sending the "same" voice) without forcing
plugins to handle case folding themselves.

### 5.3 BCP-47 normalisation

Language codes pass through a tiny normaliser at ingest AND at
request:

```go
func NormaliseLang(s string) LangCode {
    s = strings.ReplaceAll(s, "_", "-")
    parts := strings.Split(s, "-")
    if len(parts) >= 1 { parts[0] = strings.ToLower(parts[0]) }
    if len(parts) >= 2 { parts[1] = strings.ToUpper(parts[1]) }  // region
    return LangCode(strings.Join(parts, "-"))
}
```

`ru_RU` ⇒ `ru-RU`, `EN-gb` ⇒ `en-GB`, `ru` ⇒ `ru`. Both the catalog
and the request are normalised the same way, so equality holds.

------------------------------------------------------------------------

## 6. DEDUP AT CATALOG INGEST

Two layers:

### 6.1 Plugin-side (host-trusts) — `cmd/voicego-engine-*/catalog.go`

Each `newCatalog` builder dedupes:
- Languages: by `LangCode` (after NormaliseLang). Already half-done
  (`seenLang` map in rhvoice).
- Voices: by `(canonical_id, primary_lang)`. First-wins.

### 6.2 Host-side (defence) — `internal/plugin/plugin.go::dispenseAndCatalog`

After the plugin returns its catalog, the host re-runs the dedup. Any
duplicates surviving the plugin are dropped + WARN-logged via the new
SDK logger. This is belt-and-braces: it defends against a misbehaving
plugin that ignored §6.1, AND it surfaces the issue in logs so the
plugin author sees it.

### 6.3 Global dedup (cross-engine)

The Builder, when assembling `GlobalCatalog.Index`, does NOT collapse
cross-engine duplicates — a voice named "Anna" in espeak-ng and "Anna"
in rhvoice are TWO entries under one NormalisedKey, both kept in the
Triple slice. The resolver (§4 Step D) prefers the session's resolved
engine; the order of remaining candidates is `EngineDirectory.Engines()`
order, deterministic.

------------------------------------------------------------------------

## 7. UTF-8 STRICT + OPTIONAL NFC

### 7.1 SSIP boundary

`internal/server/session.go::cmdSpeak` and `cmdSet`:

- Every incoming string (voice, lang, text, output_module) goes
  through `utf8.ValidString`. Invalid ⇒ SSIP 412 `ERR INVALID UTF-8`.
  No silent truncation, no lossy conversion.
- This check is O(n) but n is small for control verbs and the SPEAK
  text path already walks the payload once (writer encoding); the
  check is folded into that pass to keep zero extra cost.

### 7.2 Optional NFC

New TOML knob:

```toml
[server]
normalise_unicode = "off"   # "off" | "nfc"  ; default "off"
```

When `"nfc"`, all incoming strings are normalised before lookup.
Default `"off"` because NFC can change a client's intended bytes (rare
but real for the SPEAK payload — some assistive workflows compose
emoji modifiers that NFC would collapse). The NormalisedKey used for
catalog lookup ALWAYS applies NFC regardless of this knob; the knob
controls whether the SPEAK text itself is rewritten.

### 7.3 Catalog ingest

Every voice/lang/engine string from the plugin is `utf8.ValidString`-
checked. Invalid = plugin contract violation: drop the voice + WARN.
The whole engine is NOT excluded for one bad voice (a single rotten
voice shouldn't take down the engine).

------------------------------------------------------------------------

## 8. RESPONSIBILITY CONTRACT

Owner: the plugin. Defender: the host.

### 8.1 Plugin responsibilities

- Truthful catalog (§3). Every voice in `ListVoices` MUST be
  synthesizable on this host at this moment.
- BCP-47 language codes (§5.3). Not display names.
- Canonical voice IDs in `Voice.ID`; display names in `Voice.DisplayName`.
- Dedup before publishing (§6.1).
- Honour `Validate(voice, lang)` RPC honestly — non-OK return means
  "I will not synth this".
- Emit structured logs / metrics / spans via the SDK (§9). The host
  forwards them.

### 8.2 Host responsibilities (defence layer)

- Every plugin call from the host is wrapped in `recover()` (in-process
  SDK helpers) AND gRPC-error-mapped (out-of-process call). Panics or
  502s from one plugin never propagate to other sessions.
- Plugin EOF / silent PCM / dropped catalog ⇒ cascade to the next
  candidate in `GlobalCatalog.ByLang[lang]` (§4 Step B again, from
  inside the dispatcher's response handler this time) + WARN +
  metric. NOT silent default.
- Host-side dedup (§6.2) catches plugin violations.
- Host-side UTF-8 check (§7.3) catches plugin violations.
- Boot-time `Validate(default_voice, default_lang)` smoke probe
  excludes engines whose own default is broken.
- Catalog hot-path is read-only `atomic.Pointer` access; one
  misbehaving plugin can never deadlock the resolver.

### 8.3 Failure escalation order

1. Plugin returns a bad triple ⇒ session retries against the next
   engine in `ByLang[lang]` (one retry max per SPEAK; second failure ⇒
   loud SSIP error).
2. Plugin process crashes ⇒ supervisor restarts it (Phase 4
   behaviour); cascade routes to other engines until READY again.
3. All engines fail ⇒ `ResolveErrNoEngineForLanguage` to the client.

------------------------------------------------------------------------

## 9. PLUGIN SDK OBSERVABILITY SPINE

Extension to `pkg/sdk/engine/`. Brings plugins into the host's
observability tree defined in DESIGN_OBSERVABILITY.md.

### 9.1 New SDK surface

```go
package enginesdk

// Logger is a slog.Logger pre-wired to forward to host. The handler
// emits LogRecord-shaped messages on the existing go-plugin stderr
// pipe (voicegod already aggregates stderr into its slog) UNTIL the
// new gRPC LogStream RPC is wired; then it switches to the streaming
// path. The default is stderr to keep this change non-breaking.
type Logger struct { *slog.Logger }

// NewLogger returns the plugin's logger. Plugin-supplied attrs (e.g.
// "engine", "voice") are attached as default fields.
func NewLogger(opts LoggerOptions) Logger

// Metrics emit through atomic-based primitives (same as
// internal/dispatch/metrics.go). Host scrapes via a new gRPC
// GetMetricsSnapshot RPC, periodically (every 10s; configurable).
type Counter struct{ /* atomic.Uint64 */ }
type Gauge   struct{ /* atomic.Int64  */ }
type Histogram struct{ /* exp buckets, atomic ops */ }

func (m *Registry) Counter(name string, labels ...string) *Counter
func (m *Registry) Gauge(name string, labels ...string)   *Gauge
func (m *Registry) Histogram(name string, labels ...string) *Histogram

// Span wraps an otel span. Span IDs propagate via gRPC metadata
// baggage on every plugin→host call: x-voicego-trace-id +
// x-voicego-span-id. The host injects these on the inbound RPC; the
// plugin reads them via ctx and creates child spans.
func Span(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span)
```

### 9.2 Wire — MINOR proto bump v1.3 (additive)

Adds to `pkg/api/engine/v1/engine.proto`:

- `EngineInfo.default_voice_by_lang map<string, string>` (§14 HIGH-1).
- New RPC `rpc GetMetricsSnapshot (Empty) returns (MetricsSnapshot)`.
- New unary `rpc EmitLog (LogRecord) returns (Empty)` OR (preferred)
  new streaming `rpc LogStream (stream LogRecord) returns (Empty)`.
- gRPC metadata baggage keys `x-voicego-trace-id`, `x-voicego-span-id`
  defined in the proto comments (not in the message types).

All additive ⇒ minor bump per `pkg/api/engine/v1/version.go:31`
convention; clients pinned to v1.2 keep working.

### 9.3 Host-side integration

- Host scrapes `GetMetricsSnapshot` every 10s; results merge into the
  existing `internal/dispatch/metrics.go` registry under the
  `engine=<name>` label.
- Host's `/metrics` endpoint (DESIGN_OBSERVABILITY.md §6) exposes the
  merged set. Plugin metrics are namespaced by engine label
  automatically.
- Host's slog handler receives `LogRecord` and re-emits with
  `engine=<name>` attr.
- Tracing: host's otel tracer is the root; plugin spans are children.
  See DESIGN_OBSERVABILITY.md §7 — this extension fulfils its
  "plugin-side TODO" line.

------------------------------------------------------------------------

## 10. LAZY vs EAGER COMPLETENESS

### 10.1 States and cascade behaviour

| State | Catalog | Appears in ByLang | Appears in X-ENGINES | Cascade picks it |
|---|---|---|---|---|
| EagerReady | full | yes | yes | yes |
| LazyCold | empty | NO | yes | NO (skip, KickSpawn opportunistic) |
| LazyReady | full | yes | yes | yes |
| Dead | last-known | NO | yes (degraded) | NO |
| Excluded | nil | NO | NO | NO |

### 10.2 LazyCold opportunistic kick

When the resolver iterates `cat.ByLang[lang]` and finds a LazyCold
engine that would have been a candidate, it calls
`sup.KickSpawn(name)` (non-blocking; existing API in
`enginedir.go:37`). The current SPEAK uses the next ready engine; the
LazyCold one warms up for the NEXT request.

The KickSpawn is fire-and-forget; the resolver does NOT wait.

### 10.3 Event hook

`internal/plugin/supervisor.go` already runs a state machine per
engine. Today it doesn't expose a public event channel. The Builder
needs one:

```go
type Event struct {
    Engine EngineName
    State  EngineState
    Catalog *Catalog   // non-nil when state transitions to LazyReady/EagerReady
}

func (*Supervisor) Events() <-chan Event   // unbuffered? see §11
```

The Builder consumes these events and rebuilds `GlobalCatalog`
incrementally — when an engine goes LazyReady, the builder
re-publishes the snapshot with that engine added to ByLang and Index.
The rebuild is O(N_engines × N_voices) which is small (~100s of
entries total); no incremental optimisation needed.

------------------------------------------------------------------------

## 11. GOROUTINE TOPOLOGY

Text diagram. Existing topology is unchanged outside the new builder.

```
cmd/voicegod main goroutine
    │
    ├── spawns:  Supervisor.Run (existing)
    │              └── spawns: one plugin-host goroutine per engine (existing)
    │                                     └── publishes: supervisor.Event on the new Events chan
    │
    ├── spawns:  catalog.Builder.Run                                ◀── NEW
    │              │
    │              │ consumes:  <-supervisor.Events
    │              │ consumes:  EngineDirectory.Snapshot() (initial state)
    │              │ writes:    atomic.Pointer[GlobalCatalog]    (single writer)
    │              │
    │              └── stops on rootCtx.Done()
    │
    ├── spawns:  server.Listener.Accept loop (existing)
    │              └── per-conn: session goroutine + writer goroutine (existing)
    │                                │
    │                                └── READS atomic.Pointer (many readers, lock-free)
    │                                    via EngineDirectory.Snapshot() forwarder.
    │
    └── spawns:  metrics scrape goroutine (NEW, §9.3)
                   │
                   │ ticks every 10s; calls GetMetricsSnapshot on each plugin
                   │ writes to internal/dispatch/metrics.Registry
                   └── stops on rootCtx.Done()
```

### 11.1 Builder responsibilities

- Single-writer to `atomic.Pointer[GlobalCatalog]`. Many readers
  (every session.enqueueSpeak).
- Owns no mutexes. The pointer swap is the only synchronisation.
- Owns no I/O. Pure compute over the event stream.
- Idempotent: receiving the same event twice produces the same
  snapshot.

### 11.2 Sessions

Sessions are unchanged in shape. The change is one line: instead of
`if cat, ok := eng.Catalog(engineName); ok` followed by 25 lines of
ad-hoc cascade, they call `catalog.ResolveSpeechTriple(...)` once.

### 11.3 Metrics scrape goroutine

Single goroutine. Ticker. Iterates known engines. Per-engine gRPC
unary call with 1s timeout. Failure logs WARN, does not crash. Stops
on `rootCtx.Done()`.

------------------------------------------------------------------------

## 12. CHANNEL DIRECTIONS AND BUFFER SIZES

### 12.1 supervisor.Event channel (NEW)

```go
Events() <-chan Event  // supervisor-owned; closed when supervisor stops
```

- Direction: supervisor → builder (1-to-1).
- Buffer: **8**. Justification: events are rare (engine state
  transitions; ~one per spawn/death, dominated by boot burst of ~5
  eager engines). 8 absorbs the boot burst without blocking the
  supervisor's state machine. Larger buffer hides slowness in the
  builder; smaller risks dropping events on a death cascade.
- Close: supervisor closes on shutdown after all engine subprocesses
  are reaped.
- Builder treats a closed channel as terminal: drain remaining, do a
  final rebuild, return from Run.

### 12.2 Metrics scrape ticker

Standard `time.NewTicker(10*time.Second)`. No custom channel.

### 12.3 Sessions to resolver

No channels; direct function call. The resolver is a pure function.

### 12.4 Plugin LogStream (§9.2, future)

When the optional `LogStream` RPC ships: plugin → host stream. Buffer
on the host's gRPC side is gRPC default; on the plugin's SDK side, a
ring buffer of 256 entries (drop-oldest on overflow + bump a "dropped
logs" counter). Justification: log emission must NEVER block the
synth hot path.

------------------------------------------------------------------------

## 13. CANCELLATION + SHUTDOWN STORY

### 13.1 Who closes what, in what order

```
SIGTERM / rootCtx cancel
    │
    ▼
1. Listener stops accepting new connections.
2. Existing sessions drain (wait for in-flight SPEAK ack or timeout).
3. Dispatcher stops accepting new requests; drains worker queues.
4. Supervisor sends Shutdown to each plugin, waits for graceful exit,
   then closes its Events channel.
5. Builder drains remaining Events, does a final snapshot publish
   (for any late-arriving log/metric consumers), returns from Run.
6. Metrics scrape goroutine sees rootCtx.Done(), returns.
7. Main waits on all WaitGroups; process exits 0.
```

### 13.2 Why no flush

The catalog is **derived state**. It is rebuilt from supervisor
events on every relevant change. There is nothing to persist; the
last published `GlobalCatalog` is observed by any in-flight session
that already grabbed the pointer; new sessions are already prevented
by step 1.

### 13.3 Race-free shutdown

Sessions hold pointer to a GlobalCatalog. The Builder publishes new
snapshots; old ones are GC'd when no session references them. This
is `atomic.Pointer[T]` semantics; no use-after-free, no lock.

------------------------------------------------------------------------

## 14. ALLOCATION STRATEGY — hot path

### 14.1 ResolveSpeechTriple

Called once per SPEAK. Zero allocs on the success path:

- Input: value types (string headers, no copy).
- Lookups: `cat.Engines[engine]`, `cat.ByLang[lang]`,
  `cat.Index[key]` — all map reads, no alloc.
- Iteration: `for cand := range cat.ByLang[lang]` — slice header, no
  alloc.
- Output: `Triple` is a value type with three string headers. Zero
  alloc.

Error path allocs ONE `ResolveError` value (still on stack —
ResolveError is small enough; the suggestion string is built only
when the error is constructed).

### 14.2 NormalisedKey

`strings.ToLower(norm.NFC.String(s))` allocates on Unicode input. The
HOT path is the LOOKUP, not the build — and the lookup uses an
ALREADY-NORMALISED key from the catalog (built at Builder time). The
session's per-request normalisation of req.voice IS an alloc, but
voice strings are short (≤32 chars typical); ~1 alloc/SPEAK is
acceptable. If profiling later shows it matters, an arena per-session
pools the buffer.

### 14.3 GlobalCatalog construction

Pre-sized maps:

- `Engines`: `make(map[EngineName]*EngineCatalog, N_engines)`
- `ByLang`: `make(map[LangCode][]EngineName, total_langs)`
- `Index`: `make(map[NormalisedKey][]Triple, total_voices)`

One-time builder allocation per snapshot. Snapshots are immutable;
old ones GC'd.

### 14.4 Metrics

Plugin-side atomic Counter / Gauge / Histogram increments: 0 alloc.
Scrape: one `MetricsSnapshot` proto per scrape per engine — every
10s, allocs are fine.

### 14.5 Logger

`slog.Logger` with `LogValuer` attrs to avoid stringification on
disabled levels. Plugin authors are guided (in SDK docs) to use
`slog.Group` lazily.

------------------------------------------------------------------------

## 15. TOML SCHEMA EXTENSIONS (non-breaking)

```toml
[server]
# (existing keys unchanged)
normalise_unicode = "off"   # "off" | "nfc"   ; default "off"

[engines]
# new section, all keys optional with the listed defaults
strict_catalog_truthfulness = true   # drop voices that fail dry-run
metrics_scrape_interval     = "10s"  # host scrapes plugins this often
```

### 15.1 Validator (`cmd/voicegod/lint.go::lintConfig`)

- `normalise_unicode` must be `"off"` or `"nfc"`.
- `metrics_scrape_interval` must parse as `time.Duration ≥ 1s`.
- New lint warning: engine has zero `DefaultVoiceByLang` entries
  (LOW-2 from AUDIT.md).
- New lint warning: engine has duplicate voice names (caught by §6.2
  but a lint warning is louder).

------------------------------------------------------------------------

## 16. TEST PLAN

### 16.1 Unit tests

Package `internal/catalog/`:

- `ResolveSpeechTriple` table-driven test (40+ rows):
  - Engine resolution: empty/session/defaults priority.
  - Lang resolution: engine has lang / engine doesn't / no engine
    does.
  - Voice resolution: explicit / per-lang default / global default.
  - Case-fold: `Anna` vs `anna` vs `ANNA` vs Cyrillic `Аnnа`.
  - BCP-47: `ru_RU` vs `ru-RU` vs `RU-ru`.
  - Cross-engine routing: rhvoice session + lang=fr ⇒ piper/espeak-ng.
  - Lazy engine: candidate in LazyCold ⇒ skipped, alternate picked,
    KickSpawn called.
  - Terminal: ResolveErrNoEngineForLanguage, ResolveErrNoVoiceForLanguage,
    ResolveErrUnknownEngine.
- `NormaliseLang` table-driven.
- `NormalisedKey` table-driven (Unicode confusables).
- `GlobalCatalog` dedup test: builder receives two events advertising
  the same voice ⇒ one entry.
- Builder event-loop test: feed a sequence of events, assert
  Snapshot() reflects the latest.

Per-plugin (`cmd/voicego-engine-*/catalog_test.go`):

- Backend stub configured with one bogus voice (probe fails) ⇒
  catalog excludes it.
- Real-hw test (build tag `rhvoice_real`) for the rhvoice "Alan" case
  specifically.

Package `internal/server/`:

- SSIP UTF-8 validation: SPEAK with invalid bytes ⇒ 412.
- SSIP terminal cascade: SPEAK lang=xyz ⇒ 414 (NO ENGINE FOR
  LANGUAGE).
- Case-fold dispatch: SPEAK SYNTHESIS_VOICE Anna AND SYNTHESIS_VOICE
  anna both succeed against the same catalog.
- Cross-engine routing: session engine=rhvoice, SPEAK lang=ru with
  voice Russian (espeak-ng catalog) ⇒ engine switched to espeak-ng.

Package `pkg/sdk/engine/`:

- Counter / Gauge / Histogram atomic correctness under -race.
- Logger forwarding test (mock host receiver).
- Span baggage propagation test (mock gRPC metadata).

### 16.2 Race tests

`go test -race ./internal/catalog/... ./internal/server/...`:

- Concurrent `Snapshot()` from 100 goroutines while Builder publishes
  10 snapshots ⇒ no races, no torn reads.
- Builder.Run + supervisor event burst ⇒ no races.

### 16.3 Bench

`go test -bench=. -benchmem ./internal/catalog/`:

- `BenchmarkResolveSpeechTriple_HotPath` — pre-built catalog, simple
  resolution. Target: ≤ 200 ns/op, 0 allocs/op.
- `BenchmarkResolveSpeechTriple_CrossEngine` — Step B kicks in.
  Target: ≤ 500 ns/op, 0 allocs/op.
- `BenchmarkResolveSpeechTriple_TerminalError` — Step C returns
  ResolveError. Target: ≤ 1 µs/op, ≤ 1 alloc/op.
- `BenchmarkBuilder_Rebuild` — 10 engines × 30 voices snapshot
  construction. Target: ≤ 100 µs/op.
- `BenchmarkNormalisedKey` — short voice names. Target: ≤ 200 ns/op.

### 16.4 Integration / acceptance

- Real-hw test on owner's box (Debian 13 + JACK + snd-aloop):
  - rhvoice engine: catalog post-dry-run excludes any voice the real
    RHVoice library refuses.
  - SPEAK with case-variant voice name succeeds.
  - SPEAK with unknown language returns 414 to the client, no audio.

### 16.5 Gates

Per voicego/CLAUDE.md the four gates must remain green:

- `go build ./...`
- `go test ./...`
- `go test -race ./...`
- `golangci-lint run`
- `govulncheck ./...`

------------------------------------------------------------------------

## 17. EFFORT ESTIMATE

| Task | Days |
|---|---|
| New helper + GlobalCatalog assembly (`internal/catalog/`) | 2 |
| Plugin-side dry-run probes (4 plugins × 0.5) | 2 |
| Session.go REWRITE of cascade (call into resolver) | 1 |
| Plugin SDK observability spine (logger + metrics + span proto) | 3 |
| TOML keys + lint | 0.5 |
| Tests per §16 | 2 |
| Real-hw acceptance against owner's box | 1 |
| Docs (CHANGELOG, SSIP_VERBS for new 4xx codes) | 1 |
| **Total** | **~12.5 person-days** |

Critical path: plugin-side dry-run probes — needs verification per
library that the cheapest probe call shape doesn't have library-
specific side effects (e.g. RHVoice global state on init).

------------------------------------------------------------------------

## 18. ORDERING — REWRITE vs REFACTOR

### 18.1 REWRITE (use this doc as spec)

- The cascade in `session.go:968-992` (too narrow to extend; replace
  with `catalog.ResolveSpeechTriple` call). REWRITE.
- New `internal/catalog/` package: types, Builder, ResolveSpeechTriple,
  normalisation helpers. NEW CODE.
- Plugin SDK observability extension (new files in `pkg/sdk/engine/`).
  NEW CODE.
- New supervisor `Events()` channel + integration into Builder. SMALL
  REWRITE of supervisor.

### 18.2 REFACTOR (surgical)

- Plugin `catalog.go` dry-run probes (per-engine).
- Host-side dedup at `dispenseAndCatalog`.
- SSIP UTF-8 validation at session boundary.
- TOML key plumbing + lint.
- New SSIP 4xx codes in `internal/ssip/codes.go`.

------------------------------------------------------------------------

## 19. OUT OF SCOPE for THIS PR

- SSIP wire format changes. Drop-in spec stands; new codes are
  additive within 4xx.
- Moving catalog into a separate process. Catalog stays in voicegod
  host; plugins push their slice.
- Live catalog reload. Operator restarts. Future SIGHUP support is a
  separate ticket (SPEC §11 OPEN-5; owner has not committed).
- The espeak-ng stateful library bug (Track 1 of the current
  iteration; separate design).
- Spiel D-Bus provider. Stays excluded per AUDIT.md.

------------------------------------------------------------------------

## 20. ACCEPTANCE CRITERIA (engineer checklist)

- [ ] rhvoice "Alan" no longer in catalog (dry-run drops it).
- [ ] `SSIP SYNTHESIS_VOICE Anna` matches `SSIP SYNTHESIS_VOICE anna`.
- [ ] `SSIP SPEAK lang=ru` with session engine that has no Russian
      voice ⇒ engine switches automatically.
- [ ] `SSIP SPEAK lang=xyz` ⇒ SSIP 414 `ERR NO ENGINE FOR LANGUAGE xyz`.
- [ ] `SSIP SPEAK` with invalid UTF-8 ⇒ SSIP 412 `ERR INVALID UTF-8`.
- [ ] Plugin emits a metric counter; host `/metrics` shows it under
      label `engine=<name>`.
- [ ] All four gates green (build / test / race / lint).
- [ ] `govulncheck ./...` clean.
- [ ] Real-hw acceptance on owner's box passes (rhvoice ru, cross-
      engine fr fallback, terminal xyz error).
- [ ] AUDIT.md updated: BLOCKER-1, BLOCKER-2, BLOCKER-3 marked
      CLOSED with PR ref.

------------------------------------------------------------------------

## 21. OPEN QUESTIONS (owner decision required before engineer starts)

- **Q1.** `normalise_unicode` default — `"off"` is the conservative
  choice (no behaviour change for the SPEAK payload). Confirm or
  switch to `"nfc"`.
- **Q2.** New SSIP codes 412/413/414/415 — accept the numbering, or
  use a wider 4xx (e.g. 450+) reserved for voicego extensions?
- **Q3.** Metrics scrape interval default — 10s reasonable for ops,
  too coarse for synth latency observability. Acceptable to start at
  10s and tune?
- **Q4.** `LogStream` RPC vs `EmitLog` unary — streaming is cleaner
  but adds a per-engine long-lived stream. Engineer's call?
- **Q5.** Should the host-side smoke probe at boot
  (`Validate(default_voice, default_lang)`) also probe an
  English-fallback voice (the assistive-tech baseline)? Cheap, worth
  it?

------------------------------------------------------------------------

End of design.

References:
- `voicego/AUDIT.md` §"Catalog + fallback cascade audit — owner's
  spec gap analysis — 2026-06-02"
- `voicego/DESIGN_OBSERVABILITY.md` §6 (metrics), §7 (tracing)
- `voicego/DESIGN_PHASE1.md` (engine/sink contracts)
- `voicego/SPEC.md` v2 §1.7 (param forwarding), §7.6 (cached
  catalog), §7.7 (lazy engine semantics), §13 (latency budget)
- `voicego/CLAUDE.md` (project conventions, plugin invariants)
- `voicego/internal/server/session.go:968-992` (current cascade,
  REWRITE target)
- `voicego/internal/server/enginedir.go` (interface to extend)
- `voicego/internal/plugin/{plugin,supervisor,catalog}.go` (catalog
  ingest + dedup)
- `voicego/cmd/voicego-engine-*/catalog.go` (per-plugin dry-run)
- `voicego/cmd/voicegod/lint.go` (validator extension)
- `voicego/pkg/api/engine/v1/engine.proto` (MINOR v1.3 bump)
