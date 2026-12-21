# Architect plan: PR #1 (optional Newfon engine) fix set

Date: 2026-12-21
Worktree: `/www/voicego/build/pr1-fix` (`feat/newfon-engine`, base `54b7ad4`, parent `de14872` on main/v2.4.0)
Status: design only; no source edits.

## 0. Inputs and caveats

- Findings were reconstructed from the orchestrator brief, the PR code and the pinned upstream
  Newfon/Rulex sources. The reviewer report at
  `/www/voicego/docs/reports/2026-12-21-reviewer-pr1-newfon.md` does not exist in this
  checkout, and `/www/voicego/build/pr1-review` is gone. If the review report is recovered,
  reconcile its finding IDs against sections 3-9 below before implementation.
- No reviewer finding is knowingly omitted: the plan covers both MUST findings, all listed
  SHOULD findings, build/CI/gate integration and release/merge mechanics.
- Environment blocker (not fixed here): `GOROOT=/www/voicego/.toolchain/go` is exported but
  that directory does not exist (only `gocache/` and `gopath/`), and `/usr/bin/go` is 1.24.4
  while `go.mod` requires Go 1.26.0 / toolchain 1.26.12. Every implementer and `/gate` is
  blocked until the orchestrator restores Go 1.26.12 or fixes the toolchain export. CI uses
  Go 1.26.12.
- Design constraints that remain fixed: `voicegod` links no TTS library; plugin uses public
  packages/SDK only (`pkg/api/...`, `pkg/sdk/...`); engine contract stays v1.3 (no proto/SDK
  changes); native code stays behind the `newfon` tag plus `cgo` and `linux`; default build
  and release artifacts must stay buildable offline without Newfon/Rulex sources or native
  TTS libraries.

## 1. Decisions at a glance

| Topic | Decision |
|---|---|
| `sample_rate` | Output PCM rate in Hz. Native Newfon core is fixed 10 kHz mono; output 8-96 kHz inclusive is produced by a new plugin-local streaming resampler. Default 10000 (bit-exact passthrough, no filter overhead). |
| Resampler implementation | Pure-Go windowed-sinc/polyphase streaming FIR in the plugin behind a small `resampler` interface; no libsamplerate runtime/build dependency. Fallback to a bundled cgo libsamplerate backend only if measured quality/latency gates fail. |
| Removed config | Remove `interpolation_multiplier` and `interpolation_algorithm`; reject them with an actionable message. No release has shipped with them. |
| Default build | Shared pure-Go engine + stub backend build without native deps and run in default `make gate`; native backend is `//go:build linux && newfon && cgo`. Keep PR tag `newfon`. |
| Rulex C safety | Tracked build-time patch `patches/rulex-bounds.patch` applied to staged pinned Rulex sources; bounded decode/copy API, NULL-safe close, corrupt-LMDB tests. Never edit upstream checkout. |
| Rulex lifecycle | Explicit Go state machine plus RWMutex/once; idempotent concurrent `Close`; search holds RLock over serialized executor; bounded result read. Open/locale failure degrades to Rulex-disabled with a warning, never exits. |
| Locale | Tiered resolution: system `ru_RU.KOI8-R`, then bundled compiled locale directory via `LOCPATH`; if neither, log and synthesize without Rulex. Docs give non-root `localedef` remediation. |
| Text parity | Port pinned upstream Russian `__init__.py` pipeline (`_processText`, `_sourceSegments`, `_encodeChunk`) and verify against committed Python-generated golden fixtures. Go RE2 lacks lookarounds, so hand-written rune scanners, not naive regex translation. Russian-only catalog; other upstream language modules documented out of scope. |
| SSML | Engine keeps `SupportsSsml=false`; delete local XML parser; if `Ssml` is set by a direct caller, use public `voicego/pkg/api/ssml.Strip`. |
| Installer | Per-user only, no root/`/etc`/systemd writes; prebuilt bundle or build-from-source; XDG paths; append-only TOML merge with backup/rollback/lint; opt-in Gorca edit; never restarts daemons or plays audio. |
| Release | Source-only opt-in engine: ship tracked source/build.py/patches/install/tests/docs in the repo and source snapshot; do not stage newfon binaries into release tarball/deb/Arch package for v2.5.0. |
| Version / ADR | v2.5.0 (`voicego-v2.5.0`); new ADR-0015 plus one-line `docs/decisions.md` row; ADR-0014 (contract v1.3) and ADR-0013 (release artifacts) unchanged. |
| Plan location | `docs/reports/` matches existing tracked architect plans and is the right home for this working plan; durable architecture decision goes to `docs/adr/0015-*.md`. |

## 2. Target package structure and interfaces

Project convention is a pure-Go default build with a functional stub backend (`*_real` native
tag and `backend_stub.go` for piper/espeak). Newfon currently fails that convention: every
file is `//go:build linux && newfon && cgo`, so default `go build ./...` has an empty package,
default tests/vet see nothing and CI cannot exercise any newfon code without network/native
deps. Restructure as follows.

Shared (no build constraint; pure Go, public packages only):

- `main.go` — load config via SDK, construct backend (`newBackend(cfg)`), serve.
- `config.go` — schema, defaults, validation, immutable snapshot semantics; `outputRate()` is
  simply `uint32(c.SampleRate)` (or remove helper and use `SampleRate`).
- `backend.go` — backend interface and shared request/stream types.
- `engine.go` — SDK `Engine` methods (`Info`, `Voices`, `Validate`, `Synthesize`, `Cancel`,
  `Shutdown`), active-utterance map, SSML stripping, spelling/CHARACTER selection, shutdown
  ordering. No cgo imports.
- `text.go` — Russian preprocessing, source segmentation, chunk encoding (section 5).
- `resample.go` — resampler interface, identity path, streaming windowed-sinc implementation.
- `stream.go` — `pcmStream`: native int8 -> volume/S16 -> resampler -> bounded `WritePCM`.
- `backend_stub.go` — `//go:build !linux || !newfon || !cgo`: deterministic synthetic 10 kHz
  mono PCM backend; implements `newBackend` and the same interface/capabilities; Info
  `LibraryVersion`/implementation clearly says `stub` (not for production speech).
- `engine_test.go` (rewritten shared defects) plus new unit tests owned by go-engineer.

Native (`//go:build linux && newfon && cgo`; cgo/C only here):

- `native.go` — implements `newBackend`, Newfon core config mapping, C stream callback feeding
  shared `pcmStream`, cgo handle/trampoline, C shim definitions; no shared-file edits.
- `rulex.go` — locale/dictionary open, state machine, serialized C calls, bounded copy.
- `native_test.go` — native voice/volume/cancel/Rulex/race tests.
- `patches/rulex-bounds.patch` — tracked Rulex hardening patch.
- `rulex_ctest.sh` + `testdata/rulex_bounds_test.c` — ASan/UBSan C bounds harness.

Interface sketch (implementers may adjust naming only by orchestrator-approved change; keep
ownership boundaries):

```go
// backend.go
type backend interface {
    libraryVersion() string
    reentrant() bool // advertised as Caps.ReentrantSynthesis; verified by tests
    // segments are KOI8-R encoded chunks produced by text.go, in utterance order.
    synthesize(ctx context.Context, cfg config, voice int, segments [][]byte,
        req *enginev1.SynthRequest, stream *pcmStream) error
    // lookup returns a Rulex pronunciation for the word; found=false when Rulex is
    // disabled, unavailable, or has no entry. ctx cancellation is returned as error.
    lookup(ctx context.Context, word string) (pronunciation string, found bool, err error)
    shutdown(ctx context.Context) error // idempotent; backend-specific resources only
}

// resample.go
type resampler interface {
    // process consumes input samples and appends bounded output frames; continuous state.
    process(input []int16, emit func([]int16) error) error
    // flush pads the filter tail and emits to the exact target output count.
    flush(emit func([]int16) error) error
}
func newResampler(inRate, outRate uint32) (resampler, error) // identity when equal
```

Ownership invariant: go-engineer owns every untagged/shared file and stub; c-cpp-engineer
owns `native.go`, `rulex.go`, `patches/`, `rulex_ctest.sh`, `testdata/rulex_bounds_test.c`,
`native_test.go`; no one edits both sides. `main.go` must have no cgo; `newBackend` is defined
once per build-tag file, so default build compiles stub and native build compiles real.

Engine lifecycle invariants (shared, tested in both builds):

- `cfg` is read once at startup and is immutable afterward; no data race from tests mutating
  cfg in place (rewrite the old `TestSettingsAffectSpeech`).
- `Synthesize` deduplicates active utterance IDs (`AlreadyExists`), registers cancel context,
  propagates `context.Canceled`/sink errors, removes active entry on return, and never emits
  PCM for whitespace-only/empty input.
- `Shutdown(ctx)` is idempotent via `sync.Once`: mark closed under mutex (new calls rejected),
  cancel all active utterances, wait for in-flight Synthesize goroutines to return (bounded by
  ctx), then call backend `shutdown` once. This ordering ensures Rulex/native resources are
  never closed under an active core callback or dictionary lookup.
- `Info`: Name `newfon`; PluginVersion `0.3.0`; LibraryVersion from backend; default format
  S16LE; default voice/language as today; `SupportsCancel`, `SupportsPitchRange`,
  `SupportsSpelling`, `SharingMode=SHARED`; `SupportsSsml=false`; `ReentrantSynthesis` from
  backend `reentrant()` after concurrent test; `DefaultPunctuation` stays empty (no
  punctuation capability advertised) unless `enginetest.CheckEngine` on the target SDK
  requires a canonical value, in which case choose the truthful value and document it.
  Do not edit SDK/proto; any required SDK change is a blocker to escalate, not an edit.
- `Voices()` catalog reports `SampleRate = cfg.SampleRate`; `Synthesize` `WritePCM` always
  uses `uint32(cfg.SampleRate)`, channels 1, format `PCM_S16LE`, frame-aligned chunks.
  Catalog, `WritePCM` and docs must agree for every admissible rate.
- Stub backend generates deterministic non-zero 10 kHz mono waveform (voice-dependent tone
  and text-dependent duration; e.g. 200-sample blocks) so default tests exercise stream,
  volume, cancellation, resampling, SSML, spelling and `enginetest.CheckEngine`. Keep it
  clearly non-production (Info/library version and README).

## 3. MUST: sample-rate semantics and real resampling

### 3.1 Current defects

- `config.go:125-127` computes `outputRate = SampleRate * InterpolationMultiplier`; native
  core is fixed 10 kHz. `native.go` converts each int8 sample to S16, then repeats/holds or
  linearly interpolates by factor 1/2/4 (`convert`). Thus `sample_rate=8000` with multiplier
  4 reports 32000 Hz but contains only a 10 kHz signal stretched/repeated, not band-limited
  resampling; `TestSettingsAffectSpeech` asserts only byte-count ratio (`len == 4*len`).
- Upstream Newfon advertises 8000..16000 only as old driver metadata, while core stays
  10 kHz; PR copied that range plus interpolation. Config comments and README claim streaming
  at configured rate/factor, which is untrue for arbitrary rates.
- Repo prior art: real sample-rate conversion exists only in audio sinks via libsamplerate
  (`SRC_SINC_FASTEST` in `plugins/output/jack2` under `jack_real`,
  `plugins/output/alsa/src_real.go` under `alsa_real`, and pipewire under `pipewire_real`);
  `plugins/output/jack2/backend_stub.go` has a pure-Go linear interpolator for stub use.
  There is no shared Go resampler in `pkg/`. `DESIGN_PHASE2.md` records sink-side Variant C
  and warns of double resampling if an engine pre-resamples and a sink resamples again to
  the device. Newfon is opt-in and owner requires arbitrary configured output rate, so the
  plugin must resample; sinks may still convert again to device rate (document this).

### 3.2 Recommendation: plugin-local pure-Go streaming resampler

Options considered:

| Option | Contract/deps | Quality/latency | Recommendation |
|---|---|---|---|
| A. Pure-Go streaming band-limited FIR in plugin | no new runtime/build deps; deterministic `go test`; bundle stays self-contained | easily sufficient for 10 kHz speech with ~96 taps; ~40-75 KB coefficient table shared per engine; low CPU; controllable edge/flush | **Recommended** |
| B. cgo libsamplerate in plugin (like sinks) | requires libsamplerate0-dev to build, extra `.so` and `$ORIGIN`/soname packaging (source or system), ldd/license burden; fails self-contained bundle goal unless bundled | proven sink quality; less filter work | Fallback behind same interface if A fails measured gates |
| C. Keep interpolation factor / make rate metadata only | no deps | dishonest metadata, arbitrary rates impossible, worst quality | Reject |
| D. Sink-only resampling / restrict engine to 10 kHz | aligns with Variant C | violates owner requirement that arbitrary `sample_rate` works and truthful catalog/WritePCM rate | Reject |

Option A is chosen with confidence high for contract fit and quality feasibility; final
first-chunk/p99 confidence is medium until measured (perf task). If orchestrator considers it
genuinely contested, a bake-off (A vs B) is appropriate; measurable criteria are listed in
3.5 and ADR-0015; do not run it as part of this plan.

Design of Option A:

- Config schema: `sample_rate` is output PCM rate in Hz, admissible integer range
  **8000..96000 inclusive**, default **10000** (native passthrough). Reject values outside
  range, non-integers, and `0` (TOML default remains explicit default value). Document that
  core input is always 10000 Hz and output is resampled; no interpolation keys.
- Remove `InterpolationMultiplier`, `InterpolationAlgorithm` from `config` and `defaultConfig`.
  `parseConfig` rejects them (BurntSushi `Undecoded`) with a tailored error:
  `interpolation_multiplier was removed; set sample_rate to the desired output rate`.
  `newfon.example.toml` and README updated accordingly.
- Filter: streaming band-limited windowed-sinc polyphase FIR. Suggested baseline (tune with
  measured tests, keep interface): 96 taps, Kaiser window beta ~8.6 (design attenuation
  ~90 dB), cutoff at `0.45 * min(inRate, outRate)` (i.e. 0.9 * min Nyquist), 512 sub-phase
  coefficient rows with linear interpolation between rows, DC-normalize every phase.
  Precompute coefficient tables once in `newBackend`/engine startup (or `sync.Once` before
  first synthesis) so first-speech does not pay table construction; immutable shared table.
- Rates: 10 kHz input, arbitrary integer output 8000..96000 (including 8000, 9000, 11025,
  12345, 16000, 22050, 44100, 48000, 96000). Identity `inRate == outRate` bypasses filtering
  (bit-exact native int8*256*volume path, no latency). Downsampling must anti-alias (8 kHz
  output: 4.5 kHz input tone must not alias into passband); upsampling suppresses spectral
  images.
- Streaming: process per native block (200 samples = 20 ms) plus continuous state across
  blocks and source segments. Do not buffer the whole utterance; emit bounded chunks
  immediately (max ~2048 output frames per `WritePCM`, or per native block). Output count at
  natural end must be exact:
  `Nout = round(Nin * outRate / inRate)` (half-up), with flush zero-padding the filter tail
  and emitting the remaining frames. Total duration error must be <= 1 output frame relative
  to exact ratio; no drift over long text.
- Edge/latency: initial history zero-padded; no extra algorithmic delay beyond FIR half
  length (~48 input samples = 4.8 ms at 10 kHz). First sink chunk should be emitted after the
  first core callback without waiting for multiple blocks; target first-chunk <= 50 ms
  (native core callback is 20 ms). Flush only on normal completion; on cancellation/context
  error do not flush the tail (bounded emitted bytes, no extra latency).
- Volume/format: convert Newfon int8 sample to S16 as `int32(sample) * 256`, apply SSIP
  volume `[-100,100]` linearly (`* volume / 100`, clamp S16), then resample, then clamp to
  S16LE. `-100` must produce all-zero bytes of the same length as `+100`/neutral. Keep exact
  frame alignment, mono, S16LE. Identity path must remain byte-compatible with simple
  `sample*256*volume/100` behavior.
- Error handling: sink `WritePCM` error stops synthesis and propagates; ctx cancellation
  checked per native block and before each sink write; C backend callback returns non-zero to
  stop core promptly; no resampler flush on error.

### 3.3 Metadata truthfulness

- `OutputRate()` returns configured rate only. `Voices()` language `ru`/`ru-RU` entries report
  that rate; `Info.DefaultFormat` S16LE; `WritePCM` passes the same rate on every call. No
  claim of interpolation multiplier/algorithm; README describes core fixed 10 kHz and
  band-limited resampling to `sample_rate`; note sink may resample to device rate.
- If native backend cannot use Rulex, metadata remains truthful: sample rate unaffected;
  logging warns; synthesis still works.

### 3.4 Tests (replace byte-count assertions)

Unit (`resample_test.go`, default build) and black-box (`sample_rate_contract_test.go`, by
test-engineer):

1. Identity at 10000: output frames == input frames, exact samples for volume 0/100/-100;
   equal rates bypass filter.
2. Rate/duration: feed known 10 kHz sine/synthetic block, output at 8000, 10000, 11025,
   12345, 16000, 22050, 44100, 48000, 96000; frame count equals
   `round(Nin*out/in)` (or within ±1 unit for engine-level core differences), duration in
   seconds matches expected within <= 1 output frame; dominant frequency measured by
   Goertzel/DFT equals input tone (content check, not byte count).
3. Quality: passband amplitude/ripple (e.g. 100 Hz..0.8*min Nyquist) within ±0.5 dB;
   downsample 8 kHz from 10 kHz: 4.5 kHz tone alias attenuation >= 60 dB; upsample: image
   attenuation >= 60 dB; no clipping/NaN; DC gain ~1.
4. Chunking invariance: same native input split into blocks of 1, 17, 200, random sizes gives
   byte-identical output after flush; continuous across source-segment boundaries; flush tail
   exact; short input (0, 1, fewer than filter taps); no flush after cancel.
5. Bounded output: each emitted chunk <= configured max frames; no unbounded buffering;
   cancellation stops within one native block and emits <= one-block-equivalent bytes.
6. Engine integration (default stub and native CI): `Synthesize` at several rates verifies
   sink rate equals config, nonzero PCM, duration consistency across rates (10k vs 20k vs
   48k, not byte ratio), volume -100 zero and length-preserving, catalog rates consistent,
   invalid rates rejected, removed interpolation keys rejected with hint. Native CI checks
   real core waveform duration/content across rates.

### 3.5 Metrics to validate (also ADR-0015)

- Unit duration error <= 1 output frame; engine duration deviation <= 2 ms across 8-96 kHz.
- Dominant-frequency error <= 1 bin / 1 Hz for stationary tone; alias/image attenuation
  >= 60 dB; passband ripple <= ±0.5 dB.
- Chunking byte-identical; bounded chunk size; steady-state allocations per block bounded.
- First-chunk p99 <= 50 ms (measure native build at 10k/48k/96k via stub/core harness; no
  live audio); CPU for 48 kHz realtime conversion well below 5% of one core (report measured).
- No new runtime shared libraries; plugin ldd only system libc/libm/libpthread plus bundled
  `librulexdb-newfon.so.2` (or `$ORIGIN` resolution); voicegod links no TTS libs.
- If gates fail: keep `resampler` interface, try tuning taps/window first; only then introduce
  a bundled libsamplerate cgo backend behind the same interface and re-run gates.

## 4. MUST: Rulex hardening, Shutdown, locale

### 4.1 C bounds patch (build-time, pinned upstream)

Upstream pinned Rulex commit `3569d696088082da15f4c184da03041f83733fbb` has memory-safety
defects in `external/rulex/src/lexdb.c` (line numbers at that pin, confirm before patch):

- `unpack_data` has no destination capacity: writes `s[k++]` and indexes alphabet with
  `(unsigned char)diffs[i] & ~ACTION_MASK` without bounds; called by `lmdb_get` with
  `inVal.mv_size` (`lexdb.c:170, 244, 1589, 1641`).
- `lmdb_get` copies decoded bytes into caller buffers without knowing capacity; several paths
  use fixed buffers `value`/`packed_key` (`RULEXDB_BUFSIZE=256`, `RULEXDB_MAX_KEY_SIZE=50`),
  recursive search passes an interior `value + offset` pointer (`lexdb.c:1490`), and
  `strcpy`/`strcat`/prefix/postcorrect code writes fixed arrays (`lexdb.c` around lines 480,
  521, 1273, 1281, 1313, 1376, 1422-1425, 1455-1458, 1486-1489, 1504, 1588, 1640).
- `rulexdb_close` dereferences its argument without a NULL guard (`lexdb.c:880`).

Required patch `cmd/voicego-engine-newfon/patches/rulex-bounds.patch`:

- Make decode capacity-aware: internal `unpack_data(dst, dst_cap, diffs, diffs_size)` rejects
  NULL/negative/oversized inputs, validates alphabet index, checks every write including
  terminator, returns error on corruption/overflow; reject absurd `mv_size` (derive safe
  maximum from format/buffer cap; do not allocate proportional to DB record). Update all
  callers to pass remaining capacity; keep public `rulexdb_search(db,key,value,flags)` ABI
  by adding internal bounded variant and using `RULEXDB_BUFSIZE` at the public boundary, with
  recursive calls carrying remaining capacity.
- Bound every fixed-buffer copy in search/prefix/postcorrect/rule paths; fail with error
  instead of truncating/overflowing; ensure NUL termination on success and no partial value
  returned on error. Verify existing `lmdb_rule_get` bound and keep it.
- Add `if (!db) return;` to `rulexdb_close`; avoid use-after-free double close in C as
  defense in depth (Go owns once too).
- Patch only staged sources in build.py; fail build if `git apply --check` fails (pin update
  requires patch refresh). Record patch SHA256 in manifest. Optionally add
  `-fstack-protector-strong` to C compile flags; do not rely on flags as the fix.
- Audit `/www/voicego/build/pr1-upstream/newfon/external/rulex/src/*.c` beyond lines above;
  include all `strcpy/strcat/sprintf/memcpy` into fixed-size buffers in patch audit.

### 4.2 Go `rulex.go` state machine and Shutdown/idempotency

Current code: `close()` calls `exec.Submit(background, C.rulexdb_close(d.db))` with no
mutex/once/NULL check; second close returns `ErrExecutorStopped` from executor or invokes
`rulexdb_close(NULL)`; concurrent `search` and `close` race on `db/locale`; `C.GoString` can
over-read an unterminated 256-byte result buffer; `openRulex` failure in `main.go` prints and
`os.Exit(1)`, killing speech when locale/dictionary is unavailable.

Required design:

- State enum `rulexClosed/rulexOpen/rulexClosing` (explicit transition table documented):
  open -> open on search/RLock; open -> closing only by once/Close under write lock; closing
  -> closed after C close+Stop; any state other than open rejects new searches; closed is
  terminal. Guard all fields with `sync.RWMutex` and `sync.Once`.
- Open: `CGoExecutor` pinned-thread operation creates locale via `newlocale` and opens LMDB
  `RULEXDB_SEARCH`; on any failure free locale/close db if partially created, stop executor,
  return typed error. Locale resolution (4.3) happens before/inside this step.
- Search: acquire RLock; check state open; reject empty/NUL/length > `RULEXDB_MAX_KEY_SIZE`
  before C; encode KOI8-R via `charmap.KOI8R` (public x/text already dependency); zero-init
  `[C.RULEXDB_BUFSIZE]C.char`; call serialized executor with ctx; after call locate first
  NUL by scanning at most `RULEXDB_BUFSIZE` bytes (`C.GoStringN` with found length, never
  unbounded `C.GoString`); if no NUL or C error, return error (engine lookup falls back to
  original word; ctx cancellation propagates). Hold RLock across the executor call so Close
  cannot free db/locale while a search is queued/running; Close takes write lock, so it waits
  for active searches, then sets closing, submits C close once, sets closed, stops executor,
  stores result, unlocks. `Close` returns nil on repeated/concurrent calls after success and
  the stored error otherwise; `Close` never submits after executor Stop. `Shutdown` timeout
  from ctx must not leak db; document behavior if StopContext expires (log error, state
  closed, process exit by host eventually).
- `rulexdb_close(NULL)` C guard is still added as defense.
- `backend.lookup`: when Rulex nil/disabled return found=false; when search errors due
  missing/corrupt entry return found=false and optionally log rate-limited warning once;
  when ctx canceled return ctx error so Synthesize cancels.
- Engine/backend close order in section 2 wait-for-active ensures no search after close starts.

### 4.3 Locale requirement and graceful degradation

- Locale `ru_RU.KOI8-R` (glibc, LC_CTYPE+LC_COLLATE) is required by Rulex. Verified earlier:
  `LOCPATH=/www/voicego/build/pr1-locale LC_ALL=ru_RU.KOI8-R locale charmap` -> `KOI8-R`,
  exit 0. Current plugin without locale failed `voicego-plugin check` with
  `plugin stderr: voicego-engine-newfon: Rulex requires the ru_RU.KOI8-R locale` and go-plugin
  handshake failure because `main.go` exited.
- Resolution order (C shim on executor):
  1. Try system `newlocale(LC_CTYPE_MASK|LC_COLLATE_MASK, "ru_RU.KOI8-R", NULL)`.
  2. If fails, search bundled locale dirs: sibling of `rulex_dictionary` (`<dir>/locale`),
     plugin executable dir (`<exeDir>/locale`), and installed data sibling
     (`<exeDir>/../newfon/locale`). If `ru_RU.KOI8-R` directory/file exists, prepend that
     parent to `LOCPATH` (preserve existing value if set; serialize under executor; set before
     `newlocale`; restore if resolution fails) and retry. `setenv` happens only in plugin
     process before/while opening Rulex, never in host.
  3. If still fails: return descriptor error; backend logs a single clear warning to stderr
     (relayed by host logger), continues with `rulex == nil`. `main.go` must not `os.Exit`
     for locale/dictionary failure; `Info`/`Validate`/`Synthesize` succeed without Rulex.
     Missing/unreadable dictionary file also warns and disables Rulex (respect `use_rulex=false`
     = no locale/db work). Config parse still rejects `use_rulex=true` with empty path.
- Bundle locale generation: build.py `--locale auto` attempts non-root
  `localedef --no-archive -i ru_RU -f KOI8-R <stage>/locale/ru_RU.KOI8-R` when locale source
  data is installed and copies into bundle `locale/ru_RU.KOI8-R/` if successful (verify with
  `LOCPATH` if `locale` exists). If unavailable, record `bundled=false` and still test
  system locale availability; never require root. install-linux copies bundled locale to user
  data dir; plugin finds it via dictionary sibling. Docs provide manual per-user command and
  note `locales` package may be needed; never install system packages automatically.
- Tests: engine without locale/db still passes `enginetest.CheckEngine` (Info/Synthesize via
  fallback text), logs warning once; with bundled locale (CI) Rulex works; graceful degradation
  and locale fallback tests; README clearly documents requirement and remediation.

### 4.4 Rulex tests

- Go native (`rulex.go`/`native_test.go`/test-engineer `rulex_integrity_test.go`):
  open valid db; search known word; timeout/canceled ctx; search after close rejected;
  double/concurrent `Close` idempotent nil and no panic; concurrent search+close race under
  `-race`; malformed/oversized key rejection; result containing/without NUL handled safely
  (unit test helper if C shim injectable).
- C (`rulex_ctest.sh`): compile patched staged Rulex/LMDB with `-fsanitize=address,undefined`
  (and `-fno-omit-frame-pointer`); tests call `unpack_data` with out-of-range alphabet index,
  expansion beyond canary/capacity, NULL args, huge diff sizes; `rulexdb_close(NULL)`; open
  a copy of `rulex.db` with corrupted/truncated record values (using LMDB API/helper) and
  assert error/no ASan report; run in newfon CI job.
- Existing `TestActualRulexPronunciation` moves to native-tag tests, skips only when locale
  unavailable or env DB missing; CI sets DB/locale and requires pass.

## 5. SHOULD: text preprocessing parity, spelling, SSML

### 5.1 Upstream parity scope

Pinned upstream is `newfon` `d3e37c282ae8ce87e7008db9d74a4a252faa19a3`, driver
`src/synthDrivers/newfon/__init__.py`. Its Russian path is normative:

- Constants/defaults lines ~56-110: `EXTRA_LETTERS`, `RE_WORDS`, `RE_ABBREVIATIONS`,
  `RE_CAP_ABBREVIATIONS`, `RE_CAMEL_CASE` ("chatGPT -> chat GPT", "RuTTS -> Ru TTS",
  "TTSEngine -> TTS Engine"), `RE_LETTER_AFTER_NUMBER`, `RE_SINGLE_LATIN`,
  `UNREADABLE_CHARACTERS` (KOI8-R 0x80..0xBF minus ё/Ё), `RE_BRAILLE_PATTERNS` and dot labels,
  `SINGLE_CHARACTER_TRANSLATION_DICT` (parentheses -> spaces), segmentation constants
  (first 80/160, later 240/700 chars), language modules (upstream has hr/pl/ru/sr/uk; plugin
  supports ru only as documented).
- `_processText` (lines 780-798): if `len(rune text) == 1`, map lower via SingleCharacters
  (default original), else sequentially: camelCase split, single Latin mapping, uppercase
  consonant abbreviation (3-4 chars starting 3 consonants -> spell via SingleCharacters),
  consonant-only abbreviation >=2 -> spell, letter after digit -> join characters with spaces.
- `_sourceSegments` (lines 124-170): exact soft/hard scanning backward for `. ! ? ; \n`,
  else whitespace, else hard limit; extend end over adjacent digits; skip following
  whitespace; yield non-empty chunks; first segment shorter for startup latency.
- `_encodeChunk` (lines 799-821): `" ".join(chunk.split())`; for ru iterate `RE_WORDS`
  (Russian + extra letters + U+0301, case-insensitive); gaps and words through
  `_replaceCharacters` (lowercased key lookup in Characters); `_wordsSearch`: combining acute
  replaces first acute with `+` and returns immediately; otherwise Rulex lookup if enabled;
  translate parentheses to spaces; braille dots -> Russian spoken labels/space/8-dot names;
  replace config-aware unreadable chars (KOI8-R 0x80..0xBF minus characters/singleCharacters
  keys) with space; encode each rune KOI8-R `errors=ignore`, empty result -> space.
- Go RE2 cannot express lookbehind/lookahead used by camelCase, abbreviations and single
  Latin regexes. Implement rune-scanner helpers with exact character sets (ASCII Latin,
  Cyrillic basic, `EXTRA_LETTERS`, combining acute), then validate against golden fixtures
  generated from upstream Python with stubbed NVDA/config imports. Do not copy regexes
  naively.

### 5.2 Shared text pipeline contract

`text.go` exposes pure functions (no cgo, package `main` or small internal helper):

- `processText(text string, cfg config) string`: upstream `_processText` for ru, with input
  already `.strip()`ped by caller as `_speakTask` does; single-rune branch matches upstream
  (single character lookup, then normal segmentation/encoding, not the old spelling-style
  join).
- `sourceSegments(text string) []string`: exact algorithm above using runes/codepoints (Go
  `utf8` indexing; Python indexes codepoints; ensure boundaries not inside runes).
- `encodeChunk(chunk string, cfg config, lookup func(ctx, word) (string,bool,error)) ([]byte, error)`:
  exact upstream `_encodeChunk`, extended with plugin `[dictionary]` precedence:
  1. combining acute check first (replace first acute with `+`, return);
  2. `[dictionary]` lower-word lookup (after Characters replacement) returns normalized
     pronunciation (`U+0301` -> `+`, replaceCharacters applied to value? choose and document;
     matches existing test `молоко` -> `мо+локо`);
  3. Rulex lookup via backend (lowercase key as current real test expects; verify upstream
     Python wrapper/real DB behavior and encode via KOI8-R);
  4. unchanged word.
  Empty `[dictionary]`/no Rulex must match upstream golden byte-for-byte except safety
  sanitization below.
- Safety exception: C core takes NUL-terminated strings; map NUL to space at final encoding
  boundary (upstream Python would emit NUL). Add test documenting this sole parity exception;
  keep all other unencodable behavior upstream (unlike current Go hardcoding conversion of
  em dash/ellipsis to `-`/`...`; remove that divergence and update old `TestRussianTextEncoding`
  accordingly via golden expected bytes).
- Config-aware unreadable set computed from cfg Characters/SingleCharacters keys as upstream
  (`UNREADABLE_CHARACTERS - keys`), replacing hardcoded byte range check; ensure maps are keyed
  by lowercased runes; Characters values apply to gap and word content before dictionary.
- Spelling extension (`req.spelling` or `UTTERANCE_KIND_CHAR`): pinned upstream NVDA driver
  has no SSIP spelling path; define and document plugin behavior: iterate original raw runes
  without NVDA text rewriting; whitespace -> `пробел`; lower lookup in SingleCharacters ->
  name; else apply Characters lookup; join with single spaces; then pass as text segments to
  encoder (respect KOI8-R/unreadable conversion). Empty/whitespace-only produces no PCM, not
  spoken `пробел`. Normal single-rune input uses upstream branch above (not spelling).
- Language: catalog/Validate only `ru`/`ru-RU`; other upstream languages hr/pl/ru/sr/uk are
  explicitly out of scope in README; do not silently route them through ru.
- Existing `[dictionary]` validation remains lowercase Russian word; normalize values' acute
  accent; document precedence over Rulex and explicit stress precedence.
- Segmentation drives core synthesis: encode each segment separately, check ctx between
  segments, feed to backend sequentially; shared resampler state continues across segments;
  first segment bounded 80-160 source chars for startup latency; no extra pause inserted
  beyond core's own handling. Backend must not restart resampler per segment.

### 5.3 SSML and HTML-like markup

- Keep `SupportsSsml=false` (truthful; host strips markup when false via public
  `voicego/pkg/api/ssml.Strip`). Delete custom `speechText` XML tokenizer and its
  malformed-XML `InvalidArgument` behavior; import `voicego/pkg/api/ssml` and, if a direct
  caller sets `req.GetSsml()`, call `ssml.Strip(req.GetText())` once before preprocessing.
  This gives total stripping identical to host semantics (tags/comments/CDATA/DOCTYPE/PIs,
  named/numeric entities, invalid refs dropped, C0 controls except tab/LF/CR and DEL removed;
  bare `<`/`&` preserved). Do not add HTML parsing beyond `ssml.Strip`.
- Update/replace `TestSSMLText`: compare engine result with `ssml.Strip` golden vectors
  including malformed tags, entities, `<break>`, `<mark>`, `<speak>`, `<s>`, CDATA/comments
  and control chars; verify no error is returned for malformed SSML. Host marks/progress
  dropped as contract v1.3 requires; plugin no synthetic marks.

### 5.4 Text parity fixtures and tests

python-engineer creates `cmd/voicego-engine-newfon/testdata/gen_text_parity.py` and generated
`testdata/text_parity.json` (committed, no Python at `go test` time). Generator stubs NVDA/
config imports and drives pinned upstream `_processText`, `_sourceSegments`, `_encodeChunk`
for `ru` with default and custom Characters/SingleCharacters tables; records upstream file
SHA256 and newfon revision. JSON schema (adjust names only by agreement):

```json
{"newfon_revision":"d3e37c2...","upstream_sha256":"...",
 "cases":[{"name":"...","input":"...","mode":"normal|spell",
   "characters":{},"single_characters":{},"dictionary":{},
   "processed":"...","segments":["..."],"encoded_hex":["..."]}]}
```

Cover: single Cyrillic/Latin/space/paren/braille; camelCase and uppercase abbreviation cases
(chatGPT/RuTTS/TTSEngine/HTML/ВСНХ/МВД/ОЗОН/GIF); single Latin between Cyrillic/letters;
letter-after-digit; extra pre-reform/Cyrillic letters; combining acute and `+`; parentheses;
braille blank/1 dot/multiple/8 dots; config overrides making unreadable/graphics/emoji
readable; unencodable emoji/dash/ellipsis; whitespace collapse; long text >700 chars with
punctuation/whitespace boundaries and digit-run protection; first-segment 80/160 behavior;
empty/whitespace; custom dictionary and stress precedence (Go extension tests hand-written);
spelling vectors (Go extension); NUL sanitization exception separate. Go tests
(`text_test.go` owned go-engineer, independent `text_parity_test.go` by test-engineer) run
all non-dictionary normal cases against golden encoded bytes/segments and verify Rulex stubbed
lookup ordering.

## 6. SHOULD: build.py, pins, bundle, native CI helper

Rewrite `cmd/voicego-engine-newfon/build.py` contract (python-engineer):

- Pins in one place: `newfon d3e37c282ae8ce87e7008db9d74a4a252faa19a3`, `Newfon_core
  a1ea7e1d3347e08a8d75f485a7c9235ea3998241`, `external/rulex
  3569d696088082da15f4c184da03041f83733fbb`, `external/lmdb
  ba47717cc87753f86f24135c17bfaaa82d5daf53`. Verify top-level Newfon revision (current
  `require_revision` only checks nested paths), all submodule HEAD revisions, and clean
  worktrees including untracked files (`git status --porcelain --untracked-files=all` must be
  empty) before any build. Top-level local checkout is never modified.
- Source staging: export exact tracked trees with `git archive` for Newfon and each submodule
  into work dir (so untracked/modified files cannot leak into build), then apply tracked
  `cmd/voicego-engine-newfon/patches/*.patch` to staged tree with `git apply --check` + apply;
  failure aborts with patch name and instruction to refresh patch/pin. Record patch hashes.
- CLI: `--newfon PATH` optional local pinned checkout; when omitted, clone pinned upstream
  Newfon + submodules into work dir (network required; exact commits verified) so installer
  is standalone and has no shell pin copy. `--out DIR` required (must be absent or empty;
  staging rename on success), `--work-dir DIR`, `--race`, `--asan`, `--locale auto|none|DIR`,
  `--require-locale`, `--skip-tests`, `--keep-tools`, `--help`. Preserve useful existing
  `--newfon`/`--out`.
- Build sequence: compile pinned core objects (`-O2 -std=gnu11 -fPIC -fstack-protector-strong`
  and headers), `libnewfon_core.a`; compile patched Rulex + LMDB sources into
  `librulexdb-newfon.so.2` (`-pthread`, `-Wl,-soname,librulexdb-newfon.so.2`), build
  `lexholder-ru`, generate `rulex.db` from pinned datasets; generate/verify bundled locale if
  requested; run `go test [-race] -tags newfon ./cmd/voicego-engine-newfon` with `CC`,
  `CGO_ENABLED=1`, `CGO_CFLAGS`, `CGO_LDFLAGS` (link core static lib and rulex shared lib,
  rpath `$ORIGIN`), `LD_LIBRARY_PATH`, `NEWFON_RULEX_TEST_DB`, and `LOCPATH` if bundled
  locale; build plugin `go build -trimpath -tags newfon`; assert no new shared deps and
  `librulexdb-newfon.so.2` resolves inside bundle; copy four upstream license files; write
  manifest; set modes independent of umask.
- Bundle layout (installable, no `lexholder-ru` unless `--keep-tools`):
  `voicego-engine-newfon` (0755), `librulexdb-newfon.so.2` (0644), `rulex.db` (0644),
  `newfon.example.toml` (0644, copied from tracked repo so bundle is standalone),
  four license files (0644), optional `locale/ru_RU.KOI8-R/**` (dirs 0755/files 0644),
  `manifest.json` (0644). Manifest schema includes schema version, engine/plugin version,
  four source pins, tags/C compiler/Go version, patch paths+sha256, every file mode+sha256,
  rulex.db hash/bytes, locale status (bundled/system/available), tool list. Ensure files and
  plugin dir not group/world writable (plugin discovery rejects mode&0o022).
- Add `build_test.py` Python unittest covering: wrong top-level/submodule pins rejected;
  dirty and untracked files rejected; archive staging excludes untracked; patch apply failure
  rejected and successful patch applied only to staged tree; manifest file hashes/modes;
  `--locale none`; out-dir safety/atomic finalization; source checkout unmodified. Run in
  newfon CI job (no network needed for unit tests using temp git repos).
- `locales`: test generation with `localedef --no-archive`; if it fails and system locale
  absent, `--require-locale` fails, otherwise manifest records unavailable and Rulex tests
  skip/fail clearly; default build never requires locale.

## 7. MUST: install-linux.sh contract

Current script (`cmd/voicego-engine-newfon/install-linux.sh`, 269 lines) is rejected as-is:
stale `voicego_rev=c2d0f91...` (pre-v2.4.0), `desktop_user=${SUDO_USER:-nayk}` hardcoded,
requires root, assumes `/etc/voicego`, `/usr/local/libexec/voicego`, `/usr/local/share/...`,
`/var/backups`, `/var/tmp`, mentions nonexistent `newfon.patch` for standalone detection,
overwrites `[speech]` backend/language/output_module/voice, edits Gorca ExecStart and
systemd drop-in, restarts `voicegod.service`, runs `spd-say` test audio, restarts Gorca, and
runs root `localedef`. Rewrite per contract.

### 7.1 Invocation and environment

- `#!/usr/bin/env bash`, `set -Eeuo pipefail`, `umask 022`, no `eval`; `bash -n` and
  `shellcheck` clean (CI installs shellcheck; script should run without shellcheck present).
- Refuse root (`id -u == 0`) with message to run as desktop user; require non-empty absolute
  `HOME` != `/`; resolve XDG:
  - config: `${XDG_CONFIG_HOME:-$HOME/.config}/voicego`
  - data: `${XDG_DATA_HOME:-$HOME/.local/share}/voicego`
  - cache/state: `${XDG_CACHE_HOME:-$HOME/.cache}/voicego`,
    `${XDG_STATE_HOME:-$HOME/.local/state}/voicego`
  Validate XDG dirs are absolute (fallback if relative per spec); create only needed dirs
  with 0755, fail if plugin dir or its parent is group/world writable (discovery requires
  mode&0o022==0) with chmod instruction; do not chmod arbitrary existing user dirs.
- Options:
  - `--bundle DIR`: install prebuilt bundle; no build/network; verify manifest/files/modes/
    hashes/symlinks first.
  - source build (no `--bundle`): require/auto-detect voicego checkout (`--voicego-repo DIR`
    or script lives at `<repo>/cmd/voicego-engine-newfon/install-linux.sh` with
    `go.mod` module `voicego` and `build.py`), invoke `python3 build.py` (with
    `--newfon-source` if provided, else auto-clone pinned source in build.py), require
    git/python3/go/cc/ar; localedef optional. No shell pin constants; no `newfon.patch` logic.
  - `--build-only` (with `--out DIR`): build bundle and exit, no installation/config changes.
  - `--work-dir DIR` (default `mkdtemp` under `${XDG_CACHE_HOME}/voicego` or repo `build/`,
    never `/var/tmp`; cleanup temp on success, preserve on failure and print path);
    `--newfon-source DIR`.
  - `--voicego-plugin PATH` / `--voicegod PATH` optional validation binaries (auto-detect
    `command -v`, never hard-code production paths; if absent skip check with warning).
  - `--from-config PATH` optional seed when user root config absent (default read `/etc/
    voicego/voicego.toml` only if present and readable; never write `/etc`).
  - `--configure-gorca` opt-in (default off); `--no-rulex`; `--dry-run`; `--help`/`-h`.
  - Unknown options/arguments error; no `--user`/`SUDO_USER` behavior.
- Required tools: bash, coreutils, python3 >= 3.11 (stdlib `tomllib`) for TOML validation/
  merge; bundle mode must not require git/go/cc/ar. Build mode requires the native build
  tools via build.py. No package installation, no sudo, no root.

### 7.2 Install paths and files

- Plugin dir `${XDG_DATA_HOME}/voicego/plugins` (default discovery user dir; mode 0755,
  non-group/world-writable). Install:
  - `voicego-engine-newfon` 0755;
  - `librulexdb-newfon.so.2` 0644 beside it (`$ORIGIN` rpath);
  - data dir `${XDG_DATA_HOME}/voicego/newfon` 0755: `rulex.db` 0644, copies of four
    license files, optional `locale/ru_RU.KOI8-R/**`, installed `newfon.example.toml`?
    (reference copy optional; engine config generated).
- Engine config `${XDG_CONFIG_HOME}/voicego/engines/newfon.toml` (0644): generate from
  `newfon.example.toml` substituting `rulex_dictionary` with absolute
  `${XDG_DATA_HOME}/voicego/newfon/rulex.db`, set `sample_rate = 10000`, remove legacy
  interpolation keys (already absent), `use_rulex = true` (or false with `--no-rulex`).
  If file already exists: leave byte-for-byte untouched and warn (non-destructive); do not
  overwrite user engine settings. If nonexistent, create atomically; backup if ever
  replacing via explicit future flag (none now).
- Root config target `${XDG_CONFIG_HOME}/voicego/voicego.toml`:
  - If target exists: validate with `tomllib`, detect any `[[engines.engine]]` entry with
    `name == "newfon"`; if present leave file untouched and report (even if disabled/custom
    config; exit 0). Otherwise append only new stanza at EOF (ensure newline; preserve all
    existing bytes/comments/sections including `[speech]`, `[server]`, `[transports]`,
    `[[engines.engine]]` entries):
    ```toml
    # Added by voicego-engine-newfon install-linux.sh
    [[engines.engine]]
    name = "newfon"
    enabled = true
    load = "eager"
    validate = "strict"
    config = "<escaped absolute engine config path>"
    ```
    TOML-escape path (backslash/quote). Never modify `[speech]` or any existing key.
  - If target absent: use `--from-config PATH` or `${HOME}`-independent system seed
    `/etc/voicego/voicego.toml` if present/readable; copy seed bytes to target and append
    stanza, printing a clear warning that the new user config shadows system config from now
    on (backup/restore path recorded). If no seed exists: fail before writing with actionable
    message (no config invention; do not copy example config with wrong paths). A user can
    pass `--from-config`.
  - Validate candidate bytes with `tomllib`; then write temp file in same dir and, if
    `--voicegod`/auto-detected binary available, run `voicegod -lint -config <candidate>`
    (timeout ~10 s; no daemon start/restart); nonzero aborts and rolls back. If binary not
    found, warn validation skipped. Atomic rename; backup original first.
  - No auto-start/restart/reload; print manual next steps only (e.g. restart user service
    when convenient). Never invoke systemctl, systemd daemon-reload, spd-say, or play audio.
- Gorca (only with `--configure-gorca`): target
  `${XDG_CONFIG_HOME:-$HOME/.config}/gorca/gorca.toml`; if absent skip with warning; parse
  `tomllib`; fill only missing `[speech].output_module = "newfon"` and `[speech].voice =
  <default voice>` keys while preserving existing values/comments (insert into existing
  `[speech]` or append section), backup and validate; never touch systemd units, ExecStart,
  drop-ins or restart Gorca. Default: do not read/write Gorca.
- Backup/rollback: create backup dir `${XDG_STATE_HOME}/voicego/backups/newfon-<UTC
  timestamp>-<pid>` (0700) only when about to make first change; record every target path,
  whether it existed, mode and copy (symlink-safe); temp files in target dirs. On any error
  or signal, restore originals/remove newly created files and print failure; on success keep
  backup and print its path + manual rollback instruction. Rerun idempotence: identical
  bundle files skipped by hash; existing engine/root config untouched; no duplicate stanza.
- `--dry-run`: verify inputs, print planned paths/actions/backup path, no writes/calls.
- Locale runtime: install bundled locale if present; if absent, check system locale using
  `LC_ALL=ru_RU.KOI8-R locale charmap` if `locale` available (or rely on plugin warning) and
  print remediation; never run root `localedef`.
- Verification after staging: check installed plugin file mode/executable, library beside it,
  data files, engine config parse; if `voicego-plugin` available, run
  `VOICEGO_PLUGIN_CONFIG=<engine config> voicego-plugin check <installed binary>` (stub or
  native check; failure rolls back); if repo checkout and no binary, may use `go run
  ./cmd/voicego-plugin check` only if `go` available, timeout; never required in bundle mode.

### 7.3 Installer tests (test-engineer owns `install_contract_test.sh`)

Harness uses temp `HOME`/XDG, fake `voicegod`/`voicego-plugin`/spy `systemctl`/`spd-say`/etc.
in PATH, fixture bundle with manifest and safe modes; asserts:

1. `bash -n` + shellcheck (if available) clean; stale strings (`c2d0f91`, `SUDO_USER`, `nayk`,
   `/usr/local/libexec`, `/etc/voicego/engines`, `newfon.patch`, `/var/backups`, `spd-say`,
   `systemctl`) absent from script logic/output.
2. Refuses root (run via `unshare -r` if available, else static/unit guard); requires HOME
   absolute/non-`/`.
3. Bundle install creates exact XDG paths/modes; appends valid stanza; existing `[speech]`
   and all prior bytes unchanged; backup created; validation invoked with `-lint` only.
4. Existing newfon entry (enabled, disabled or different config) leaves root config bytes
   untouched, exit 0.
5. Existing engine config untouched; existing plugin/data upgraded with backup; rollback on
   simulated failure restores all bytes and removes new files/dirs created by script.
6. Invalid existing TOML fails without writes; lint failure restores root config and removes
   installed files; candidate validation failure no partial install.
7. No user/system config fails actionably; `--from-config` seed copies and warns; system seed
   read-only only.
8. Default install leaves Gorca untouched; `--configure-gorca` fills missing keys, preserves
   existing values/comments, backs up; no systemd changes/restarts/audio ever; spy logs only
   allowed lint/plugin-check calls.
9. Idempotent rerun produces no duplicate stanza and skips identical files; `--dry-run` writes
   nothing; `--build-only` does not install; standalone copied script with `--bundle` works
   without repo/network.
10. Missing/short bundle manifest, bad hashes, group/world-writable files/symlinks rejected.
11. Build mode integration (newfon CI): clone/build into temp HOME via build.py, install with
    temp XDG, fake or real `voicegod -lint`/`voicego-plugin check`, verify installed plugin
    runs; no production paths touched.

## 8. SHOULD: CI, Makefile, default build, verify-ldd, `make gate`

- Default build/test with stub (no network/native prerequisites):
  - `go build ./...`, `make build`, `go vet ./...`, `make test` compile and test shared +
    stub newfon (config, resampler, text fixtures, SSML, cancellation, volume, conformance).
  - Include newfon stub in existing plugin-contract/conformance checks invoked by `make gate`
    (same pattern as other stub engines; ensure `enginetest.CheckEngine` passes). Native-only
    tests/build files excluded by tags; default `gofmt -l` covers all tracked files.
  - `make gate` remains offline/no newfon native build; `voicgod` real-tag build unaffected.
    `scripts/build_verify_ldd.sh`'s four real engine plugins unchanged; optional add
    assertion/check that `go list -deps ./cmd/voicegod` contains no newfon package and
    `voicegod` ldd has no TTS libs (existing invariant).
- Optional Makefile targets (not in gate): `newfon-bundle` (invoke build.py with
  `NEWFON_SRC`/`NEWFON_OUT` variables or auto-clone; requires network/toolchain),
  `newfon-test` (build+native tests via build.py) and `newfon-install-test` (shell tests).
  Document variables/defaults; no stale pin in Makefile.
- CI `.github/workflows/ci.yml` new job (linux-platform-engineer owns workflow file):
  - Runs only with network enabled (GitHub runner already network): checkout, setup Go
    1.26.12, apt install `gcc binutils python3 git locales libc6-dev shellcheck` (and
    whatever build.py checks; `locales` provides localedef sources).
  - `python3 -m unittest cmd/voicego-engine-newfon/build_test.py`.
  - `python3 cmd/voicego-engine-newfon/build.py --out build/newfon-bundle --race` (auto-clone
    pinned newfon/submodules; builds locale; runs native tests + race + Rulex tests; native
    bundle/test log kept as artifact? logs okay).
  - `bash cmd/voicego-engine-newfon/rulex_ctest.sh` (ASan/UBSan harness against staged
    patched sources; build.py `--asan` may drive it).
  - `go run ./cmd/voicego-plugin check ...` with config file (`VOICEGO_PLUGIN_CONFIG`, path
    to bundle rulex.db; without LOCPATH to verify bundled locale resolution; also negative
    check without locale/db succeeds gracefully with warning).
  - `bash cmd/voicego-engine-newfon/install_contract_test.sh`; optionally real build/install
    into temp HOME and check plugin; fake/real lint without production paths.
  - ldd/readelf assertions on native plugin: resolves `librulexdb-newfon.so.2` from bundle,
    no TTS libs, no new unexpected system deps; `go list` voicegod invariant; default job's
    `make gate` still passes on separate existing runner without native newfon deps.
  - Optional live daemon null-sink integration using `scripts/start_test_daemon.sh` under
    `/tmp/user/1000/voicego-test/` if test-engineer adds; otherwise native
    `enginetest.CheckEngine` + plugin check is the gate. Do not add live audio/production
    services in CI.
- Release workflow `.github/workflows/release.yml`: no newfon native build; existing jobs
  continue. `scripts/build_release.sh`/`release_check.sh` unchanged except optional
  source-snapshot assertion that `cmd/voicego-engine-newfon/{build.py,patches/...}` are in
  the archive; default snapshot build must succeed with stub and no newfon network.
- Workflow environment: verify actual script names/check commands in Makefile before edits;
  Linux engineer coordinates with existing gate scripts; no duplicate job names.
- Toolchain prerequisite: implementers must restore Go 1.26.12 before any local gate; no
  `go.mod` version change needed beyond retaining PR's direct `golang.org/x/text v0.45.0`
  (required by KOI8-R encoder; run `go mod tidy` under Go 1.26.12 only).

## 9. SHOULD: docs, ADR, CHANGELOG, release packaging, version

- New ADR `docs/adr/0015-newfon-optional-engine.md` (using `/adr` skill/format: Context,
  Decision, Alternatives, Consequences, Metrics to validate). Proposed title: "Optional
  Newfon engine: plugin-local resampling and per-user installation". Record: pure-Go
  resampler + sample_rate semantics/default/bounds/removed interpolation keys; default stub +
  `newfon` native tag; Rulex build-time patch and graceful locale degradation; per-user
  XDG install and non-destructive merge; source-only release packaging; no SDK/proto changes
  (contract v1.3 unchanged; ADR-0014 not amended; ADR-0013 release artifacts unchanged).
  Add one row in `docs/decisions.md` with link/date. Clarify this is an opt-in exception to
  sink-side resampling Variant C (`DESIGN_PHASE2.md`); document possible double resampling
  by sinks in consequences/docs.
- `CHANGELOG.md`: add `## v2.5.0 — <release date>` at top describing optional source-only
  Newfon engine, true output-rate resampling (8-96 kHz/default 10 kHz), Russian preprocessing
  parity/Rulex hardening/graceful locale, per-user installer, tests/CI; removed unreleased
  PR interpolation keys noted if relevant; no newfon binaries in release packages.
- `docs/ENGINES.md`: optional engine section/table: Linux-only, opt-in build tag `newfon`,
  stub default, native prerequisites, sample-rate semantics, Rulex/locale behavior, per-user
  install, source-only release status, Test coverage tiers.
- `docs/INSTALL.md`: per-user install section/paths/XDG, installer flags, backup/rollback,
  manual restart, non-destructive config behavior, locale command, bundle vs source build.
- `cmd/voicego-engine-newfon/README.md`: rewrite stale system/root/interpolation claims;
  explain stub vs native build, build.py flags/pins/patches/locale, sample_rate default/
  bounds/core fixed rate/resampling, SSML policy/spelling/Russian-only scope, install usage/
  paths/validation/no auto-restart, Gorca opt-in, release source-only.
- `cmd/voicego-engine-newfon/newfon.example.toml`: sample_rate default 10000 (8000..96000
  output rate comment; core fixed 10 kHz), remove interpolation keys, per-user dictionary
  placeholder comment (`/PATH/TO/rulex.db` or installed path), accurate dictionary/stress
  comments.
- Version: bump to **v2.5.0** (new optional engine feature; minor). Existing v2.4.0 released
  at `f5b2d73`; plugin version 0.3.0. Tag convention `voicego-v2.5.0`; release workflow
  triggers only `voicego-v*`/workflow_dispatch; build_release requires clean tree and uses
  `git describe` default version (ensure no `-dirty`). Update CHANGELOG date/version at
  release; no hard-coded version in `voicegod` (`internal/server/server.go` uses ldflags/VCS).
- Release packaging decision: do not stage newfon native binary/lib/db/locale into v2.5.0
  tarball, `.deb` or Arch package in this PR (`build_release.sh` stages four engines and docs
  only). Tracked newfon source, patches, build.py, tests, installer, example and docs are in
  repo and in `git archive HEAD` source snapshot automatically; document opt-in build from
  snapshot (network for pinned upstream clone) and verify `release_check.sh` source-snapshot
  offline build/test still passes with stub. No new runtime dependency enters release
  artifacts; shipping prebuilt bundles can be a future ADR. Verify docs staged in release
  (`docs/INSTALL.md`, `docs/ENGINES.md`) include newfon notes.

## 10. Merge and release mechanics

Current facts: worktree branch `feat/newfon-engine` at `54b7ad4` ("Add optional Newfon engine
plugin with Rulex", author `nikkov199525`, parent main `de14872`) is the contributor change
rebased onto v2.4.0. Local `pr-1-newfon`/`pr-1-review` point at `a86651b`, the pre-rebase
contributor commit based on older main `c2d0f91`; origin `git@github.com:Ravino/voicego`; no
fork remote configured. Agents must not commit/push/merge unless orchestrator explicitly
instructs; all commits authored as user with no AI attribution.

Recommended sequence:

1. Implement fixes as logical commits on top of `54b7ad4` on `feat/newfon-engine` (or
   workstream branches merged into it), keeping contributor commit and authorship intact.
   Do not amend/rewrite `54b7ad4` unless explicitly needed; if main advances, merge main or
   rebase only with owner approval. Keep patch/ADR/docs/tests in same landing change.
2. Run default `make gate` and newfon native CI (including race/ASan/installer tests) green;
   reviewer one round; fix must-fix findings; rerun gates. (Blocked until Go 1.26.12
   toolchain restored.)
3. Merge PR #1:
   - Preferred if `gh pr view 1 --json headRepository,headRefName,maintainerCanModify,mergeable`
     confirms maintainer push access to contributor fork and owner authorizes: push the
     updated branch to PR head (if PR head is stale `a86651b`, this requires updating/
     force-with-lease or pushing a new head; only with explicit owner approval) and merge
     with `gh pr merge 1 --merge` (no squash; preserve contributor commit); ensure PR CI
     runs on final head.
   - Fallback (recommended when fork push is unavailable/undesirable because head is stale):
     merge `feat/newfon-engine` into `main` with `--no-ff` merge commit whose message credits
     contributor and references PR #1 ("Merge PR #1: optional Newfon engine plugin with
     Rulex fixes"); close PR #1 with a comment pointing to merge commit (or open/merge a
     maintained origin PR from `feat/newfon-engine` that supersedes #1); keep contributor
     authorship in `54b7ad4`. Do not squash away authorship.
4. After merge on clean main: commit final CHANGELOG/ADR/decisions/docs (if not already),
   verify `git status` clean, tag `voicego-v2.5.0` and push tag only when owner/orchestrator
   directs; watch release workflow; verify release assets/source snapshot contain newfon
   source (not binaries unless deliberately changed) and `release_check` passes.

## 11. Work split, ownership and sequencing

All file paths below are under `cmd/voicego-engine-newfon/` unless noted. No two agents edit
the same file; reviewer/perf own reports only.

| Agent | Owned files | Scope |
|---|---|---|
| go-engineer | `main.go`, `config.go`, `engine.go`, `backend.go` (new), `backend_stub.go` (new), `resample.go` (new), `stream.go` (new), `text.go`, `newfon.example.toml`, `engine_test.go` (rewrite shared), `config_test.go`, `resample_test.go`, `text_test.go` (new) | Shared pure-Go engine, sample_rate semantics/resampler, upstream text parity pipeline, SSML stripping, stub backend, shared tests. Interface `backend` per section 2; no cgo/native/patches/build/install/docs/CI edits. |
| c-cpp-engineer | `native.go`, `rulex.go`, `patches/rulex-bounds.patch` (new), `native_test.go` (new), `rulex_ctest.sh` (new), `testdata/rulex_bounds_test.c` (new) | Native backend behind `linux && newfon && cgo`, Newfon core mapping/stream callback, bounded Rulex C patch, Go lifecycle/locale state machine/graceful open, native tests and ASan harness. No shared-file edits. |
| python-engineer | `build.py`, `build_test.py` (new), `testdata/gen_text_parity.py` (new), `testdata/text_parity.json` (generated) | Pins/untracked/archive staging, patch application, locale generation, native build/test orchestration, manifest/bundle layout, build unit tests, upstream parity oracle/fixture. No Go/install/CI edits. |
| linux-platform-engineer | `install-linux.sh`, `Makefile` (newfon targets/gate inclusion), `.github/workflows/ci.yml` (newfon job), `scripts/newfon_ci.sh` (new if useful), existing gate/verify-ldd scripts only if needed to include newfon stub | Per-user non-destructive installer, optional build/CI integration, default gate stub inclusion, verify-ldd/source-snapshot checks. No Go/C/docs edits. |
| test-engineer | `sample_rate_contract_test.go` (new), `text_parity_test.go` (new), `rulex_integrity_test.go` (new, native tag), `install_contract_test.sh` (new) | Independent black-box tests for rate/duration/content, golden text parity/SSML/spelling, Rulex lifecycle/corrupt-db/race, installer matrix. No production-file edits. |
| tech-writer | `README.md`, `docs/ENGINES.md`, `docs/INSTALL.md` (if present/needed), `CHANGELOG.md`, `docs/decisions.md`, `docs/adr/0015-newfon-optional-engine.md` (new), `docs/CONFIG.md` only if needed | User/developer docs, ADR-0015 (using `/adr` format from this plan), decisions row, changelog v2.5.0, release notes/source-only status. No code/scripts edits. |
| perf-engineer | `docs/reports/2026-12-21-perf-newfon-resampler.md` (new) | After shared/resampler lands, measure first-chunk p99, resampler CPU/allocations, binary/bundle delta on default stub/resampler harness (no live audio), validate section 3.5 gates; report only. |
| architect | This plan file only | Review ADR/decisions, resolve interface/design blockers; no implementation. |
| reviewer | Review report under `docs/reports/` | One adversarial review + must-fix recheck after gates. |

Sequencing (max 3 concurrent workers unless owner approves more):

- **Phase 1 (parallel 3):** go-engineer starts `backend.go`/shared engine/resampler/stub/text;
  c-cpp-engineer builds patch+Rulex+`native.go` against section 2 interface (can fetch/stage
  pinned sources locally in a work dir while toolchain fixed); python-engineer rewrites
  build.py and generates parity fixtures from pinned upstream. Python-engineer publishes
  `text_parity.json` early for go-engineer/test-engineer.
- **Phase 2:** linux-platform-engineer writes installer/Makefile/CI; test-engineer writes
  independent tests early against contract; tech-writer drafts docs/ADR once decisions are
  fixed; c-cpp/go integrate native build and run native tests; perf-engineer measures when
  shared resampler available; orchestrator restores Go 1.26.12 and runs `make gate` plus
  newfon CI job.
- **Phase 3:** reviewer; fixes; rereun `make gate`, native CI, installer/race/ASan tests;
  final docs/CHANGELOG/ADR.
- **Phase 4 (orchestrator/owner only):** merge PR #1/adopt on main, clean tree, tag
  `voicego-v2.5.0`, push tag/release workflow, verify release assets/source snapshot.

## 12. Acceptance checklist and commands

- [ ] Default build (`make build`, `make test`, `make vet`, `make fmt-check`, `make gate`)
      builds/tests shared + stub newfon without network/native deps; voicegod links no TTS.
- [ ] Native build via build.py verifies all four pins + clean incl untracked, applies
      tracked patch, builds core/Rulex/LMDB, runs Go tests with `-race`, race/Rulex tests,
      ASan C harness, manifest/modes/license/bundle; ldd resolves bundled Rulex lib only.
- [ ] sample_rate: default 10000 passthrough; 8000..96000 true resampling; removed
      interpolation keys rejected; duration/frequency/attenuation/chunking/latency metrics
      pass; catalog/WritePCM/docs consistent; no byte-count-only assertions.
- [ ] Installer contract tests pass: per-user XDG, root refusal, bundle/source build,
      append-only validated merge, backups/rollback, untouched existing configs/engine
      config, no daemons/systemd/audio/Gorca by default, opt-in Gorca safe, shellcheck clean.
- [ ] Rulex: corrupt LMDB decode cannot overflow; `rulexdb_close(NULL)` safe; concurrent/
      repeated Close idempotent; search/close race-free under `-race`; missing locale/db
      degrades with warning and still passes engine/conformance/plugin check.
- [ ] Text parity: golden fixture 100% matches pinned upstream for Russian normal path; SSML
      uses `ssml.Strip`; spelling/vocabulary/custom-dictionary/NUL exception tested; other
      languages documented out of scope.
- [ ] Docs/ADR-0015/decisions/CHANGELOG v2.5.0/README/example updated; source-only release
      packaging verified; release_check/source snapshot offline build passes; tag
      `voicego-v2.5.0` only after clean-tree gate.
- [ ] Merge preserves contributor authorship; PR #1 merged or closed referencing adopt merge
      commit; no AI attribution.

Verification commands (run after sourcing local toolchain; currently blocked by missing
Go 1.26.12 as noted in section 0):

```sh
. ./.envrc  # or export GOROOT/GOPATH/GOCACHE/GOTOOLCHAIN/PATH from the local toolchain
make gate
python3 -m unittest cmd/voicego-engine-newfon/build_test.py
python3 cmd/voicego-engine-newfon/build.py --out build/newfon-bundle --race
bash cmd/voicego-engine-newfon/rulex_ctest.sh
bash cmd/voicego-engine-newfon/install_contract_test.sh
VOICEGO_PLUGIN_CONFIG=... go run ./cmd/voicego-plugin check build/newfon-bundle/voicego-engine-newfon
# with LOCPATH=<bundle>/locale for bundled-locale check; without for graceful degradation check
ldd build/newfon-bundle/voicego-engine-newfon
make verify-ldd
```

## 13. Open questions / risks to resolve during implementation

1. Reviewer report missing: confirm no additional findings beyond sections 3-9.
2. Toolchain blocker (section 0): Go 1.26.12 must be available before gate/native tests.
3. `Caps.ReentrantSynthesis`: default true in PR based on per-call core state, but concurrent
   native Synthesize under `-race` and C stress must confirm; if any hidden core global,
   set `reentrant()` false and serialize native synthesis (or document limitation). Until
   tested, treat true as unverified.
4. Exact upstream Nuance edge cases (Rulex word case, hyphen/custom dictionary ordering,
   Run vs Python whitespace split) must be locked by golden fixtures and real DB test;
   `TestActualRulexPronunciation` expected string must match oracle/real output.
5. `DefaultPunctuation` acceptance by `enginetest.CheckEngine`/host v1.3 on target SDK: keep
   empty if valid (current `TestSDKContract` passed in build log), else set truthful value;
   do not edit SDK to accommodate plugin.
6. Installer no-config behavior: plan fails actionably unless `--from-config` seed exists;
   if owner expects installer to bootstrap a complete root config, that needs an explicit
   product decision and template (not guessed here).
7. Build/native CI timing/network/cache: auto-clone pinned upstream and `localedef` sources
   must be available in runner image; keep default gate independent.
8. Double resampling: plugin resamples to configured output, sinks may resample to device;
   document quality implications and optional guidance to set `sample_rate` near device rate.
