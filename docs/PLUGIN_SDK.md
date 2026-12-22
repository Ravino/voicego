# Plugin SDK (`pkg/sdk/engine`)

The Go SDK for writing a voicego engine plugin (`Version = "1.3.0"`). The
normative contract is [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md), the build
and tooling guide is [`PLUGIN_DEV.md`](PLUGIN_DEV.md), the implementer
overview is `docs/ENGINE_CONTRACT.md`, and the wire proto is
`pkg/api/engine/v1/engine.proto`. Operator view in `docs/ENGINES.md`. This
doc covers the SDK surface and the worked example.

Release packages (v2.3) install the `voicego-plugin` CLI
(`/usr/bin/voicego-plugin`), ship these docs and `examples/` under
`/usr/share/doc/voicego/`, and attach the source snapshot
`voicego-<artifact_version>-src.tar.gz` for offline out-of-tree builds. The
snapshot has no vendored modules: offline builds (`GOPROXY=off`) still require
a warm Go module cache for the pinned third-party dependencies (for example
run `go mod download` in the plugin module while online); see `PLUGIN_DEV.md`
§2.1.

The SDK is the boilerplate-killer: a plugin `main()` collapses to roughly

```go
func main() { enginesdk.Serve(enginesdk.Adapt(myImpl)) }
```

and the SDK handles the go-plugin handshake, the magic-cookie gate, the
gRPC server registration, panic recovery and error normalisation, PCM
validation, the default chunker, IndexMark plumbing, the debug-build gRPC
reflection, and the dev-only standalone serve mode. Out-of-tree modules use
the public packages with a local `replace voicego => ...` (see
`examples/external-engine/` and `PLUGIN_DEV.md` §2).

---

## 1. Two ways to author a plugin

Both routes go through `enginesdk.Serve`.

### Route A — implement `enginev1.EngineServiceServer` directly

Full control over the gRPC surface, including the `Synthesize` streaming
loop. You manage chunk sizing yourself. Use this when you need to deviate
from the §2.2 default chunker (you almost certainly don't).

```go
import (
    enginev1 "voicego/pkg/api/engine/v1"
    enginesdk "voicego/pkg/sdk/engine"
)

type myImpl struct {
    enginev1.UnimplementedEngineServiceServer
}

func (s *myImpl) GetInfo(ctx context.Context, _ *enginev1.Empty) (*enginev1.EngineInfo, error) { ... }
func (s *myImpl) Synthesize(req *enginev1.SynthRequest, stream enginev1.EngineService_SynthesizeServer) error { ... }
// ... etc.

func main() { enginesdk.Serve(&myImpl{}) }
```

### Route B — implement the thin `enginesdk.Engine` interface (RECOMMENDED)

The thinner interface from `pkg/sdk/engine/engine.go`. `Adapt` wraps it
into the gRPC server, applies the default chunker, and plumbs IndexMark /
Progress in causal order. You write only the synth callback.

```go
import (
    enginev1 "voicego/pkg/api/engine/v1"
    enginesdk "voicego/pkg/sdk/engine"
)

type myImpl struct{ /* your state */ }

var _ enginesdk.Engine = (*myImpl)(nil)

func (e *myImpl) Info(ctx context.Context) (*enginev1.EngineInfo, error) { ... }
func (e *myImpl) Languages(ctx context.Context) ([]*enginev1.Language, error) { ... }
func (e *myImpl) Voices(ctx context.Context, language string) ([]*enginev1.Voice, error) { ... }
func (e *myImpl) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) { ... }
func (e *myImpl) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error { ... }
func (e *myImpl) Cancel(ctx context.Context, utteranceID string) (bool, error) { ... }
func (e *myImpl) Shutdown(ctx context.Context) error { ... }

func main() {
    impl := &myImpl{}
    // ... init: read VOICEGO_PLUGIN_CONFIG, init the synth lib, build the catalog ...
    enginesdk.Serve(enginesdk.Adapt(impl))
}
```

All four shipped plugins use Route B. Look at
`cmd/voicego-engine-espeak-ng/main.go` for the canonical shape.

---

## 2. The `Engine` interface (`pkg/sdk/engine/engine.go`)

| Method | Called by SDK | Returns |
|---|---|---|
| `Info(ctx) (*EngineInfo, error)` | On `GetInfo` (once, cached) | Identity + caps + default format. SDK auto-stamps `protocol_version`, `protocol_minor`, `sdk_version` if you leave them zero. |
| `Languages(ctx) ([]*Language, error)` | On `ListLanguages` (once, cached) | BCP-47 list |
| `Voices(ctx, lang) ([]*Voice, error)` | On `ListVoices` (`lang=""` means all) | Voice list — scan-authoritative |
| `Validate(ctx, req) (*ValidationResult, error)` | On boot cascade / first lazy spawn | `valid=bool`, optional `detail`, optional `missing[]` for human ops |
| `Synthesize(ctx, req, sink) error` | On every SPEAK, plus one eager-boot warmup (`Text="warmup"`, `Voice=""`) whose PCM is discarded | Push PCM and events to `sink`; return when done, or when `ctx.Err() != nil` |
| `Cancel(ctx, utteranceID) (bool, error)` | Best-effort (500 ms, fire-and-forget) on STOP/CANCEL and aborts **only when `SupportsCancel=true`** (contract 1.3); stream-context cancellation is the guaranteed stop for every engine | `accepted=true` only if the named utterance was in flight; `false` for unknown/finished/already cancelled; never disturb a later utterance |
| `Shutdown(ctx) error` | Once at voicegod shutdown (3 s bounded) | Release the native lib (`espeak_Terminate`, free onnx) |

**Concurrency contract (from `pkg/sdk/engine/engine.go`):** the SDK may
invoke any of `Info / Languages / Voices / Validate / Synthesize` from
different goroutines. An engine that advertises
`Capabilities.ReentrantSynthesis=false` MUST still be safe for concurrent
control-plane calls. **The SDK does NOT serialise on the engine's behalf.**
Since contract 1.3 the host always serialises `Synthesize` per engine through
its engine gate; `reentrant_synthesis=true` is handled as explicitly deferred
concurrency (INFO log once) rather than a concurrency guarantee. The contract
still expects control-plane calls to be safe concurrently with `Synthesize`.

**Error contract.** Returning `nil` ends `Synthesize` cleanly (EOF). The
host treats a `codes.Canceled` status or local request cancellation as
terminal `703`; any other non-OK status is a post-admission failure (text
`703 CANCELED`, binary id-carrying `502 ERR INTERNAL`). `Adapt` internally
recovers panics and returns `codes.Internal`, maps `context.Canceled` /
`context.DeadlineExceeded` to the matching gRPC codes, preserves existing
status errors and truncates error messages to ≤ 1024 bytes. `Serve` installs
the same protection as gRPC interceptors for raw Route A servers. Log the
stack at ERROR on panic; never put secrets in errors.

---

## 3. The `Sink` provided to `Synthesize`

```go
type Sink interface {
    WritePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error
    Mark(name string) error
    Progress(percent uint32) error
}
```

### `WritePCM(pcm, sampleRate, channels, format) error`

- `pcm` may be ANY size — the SDK chunker re-frames it to the §2.2 target
  (≈20 ms of audio per chunk, computed from `sampleRate*0.020 *
  channels * bytesPerSample`). The first PCM chunk flushes immediately
  (even if smaller than the target); leading `Mark`/`Progress` events do not
  delay it.
- **Strict v1.2 (MINOR 2) payload validation (ADR-0007 §2.5).** Every non-empty write
  must carry a known `format` (`PCM_S16LE` or `PCM_F32LE`), `channels == 1`
  (mono), `sampleRate > 0` and a length that is a multiple of
  `channels * bytesPerSample` (2 bytes for S16LE, 4 for F32LE). One constant
  `(sampleRate, channels, format)` must be used for the whole `Synthesize`
  call. A mid-utterance change or invalid chunk returns an error **before
  anything invalid reaches the wire** — it is not flushed or coerced.
  Empty writes are no-ops.
- **Backpressure:** returns an error if the downstream gRPC stream has
  failed (peer cancelled). When the host's sink back-pressures, `WritePCM`
  may BLOCK inside the gRPC `Send` waiting for HTTP/2 flow control credit.
  This is the throttle that paces a faster-than-realtime engine to the
  consumer's drain rate (SPEC_V2 §2.5). Don't wrap this in your own
  buffering.

### `Mark(name string) error`

Emits an `IndexMark` event at the current stream position. The chunker
FLUSHES any buffered PCM first so the mark arrives AFTER the audio that
precedes it (causal order, SPEC_V2 §2.4). The host maps each mark to SSIP
`700 INDEX_MARK <name>` when the message's notification snapshot subscribes
to `index_marks`.

Only emit marks if your `Info()` advertises `SupportsIndexMarks=true`. Since
contract 1.3 the bit is normative host behaviour: when `false`, the host
drops `IndexMark` events (no SSIP `700`) even if the plugin emits them and
logs one WARN per engine; the same applies to `Progress` with
`SupportsProgress=false`. The host never excludes an engine for an
inconsistency, but avoiding unadvertised events keeps logs clean and
`enginetest` flags a mismatched advertisement as a contract defect.

**Catalog metadata is sanitized by the host.** Voice names, language
codes/names, variants and genders are treated as untrusted when rendered in
SSIP replies: each field is capped at 256 runes, invalid UTF-8 becomes U+FFFD,
and CR/LF/C0 controls (including TAB) become spaces; the writer also sanitizes
reply/event lines defensively. Keep catalog strings clean anyway (voice names
without whitespace/control characters, as required by `PLUGIN_CONTRACT.md` §3.1).

### `Progress(percent uint32) error`

Optional coarse progress 0..100. The host logs it when
`SupportsProgress=true`; there is no FROZEN SSIP progress code, so this is
host-side observability only (not on the wire). With `SupportsProgress=false`
the host drops `Progress` events and warns once per engine if any arrive.

---

## 4b. Engine logging (`LoggerFromEnv`)

The host passes two logging variables to every engine spawn after stripping
any ambient copies:

| Variable | Values | Default |
|---|---|---|
| `VOICEGO_PLUGIN_LOG_LEVEL` | `debug` / `info` / `warn` / `error` (unknown falls back to `info`) | `info` |
| `VOICEGO_PLUGIN_LOG_FORMAT` | `text` / `json` (unknown falls back to `text`) | `text` |

They mirror the host `[server].log_level` and `[server].log_format`, so one
daemon setting controls both host and engine verbosity.

```go
func main() {
    // Call BEFORE Serve: go-plugin redirects os.Stderr while serving.
    logger := enginesdk.LoggerFromEnv("hello")
    cfg, err := loadConfig()
    if err != nil {
        logger.Error("config error", "err", err)
        os.Exit(1)
    }
    eng := newEngine(cfg, logger)
    enginesdk.Serve(enginesdk.Adapt(eng), enginesdk.WithLogger(logger))
}
```

- `LoggerFromEnv(component string) *slog.Logger` builds a `slog` text or JSON
  logger at the requested level, writing to the real stderr captured at call
  time; a non-empty `component` becomes a `component` attribute. Invalid or
  unset variables fall back to `info` / `text`. The constants
  `PluginLogLevelEnv`, `PluginLogFormatEnv`, `PluginLogLevelDefault` and
  `PluginLogFormatDefault` are exported for raw Route A plugins.
- `Serve` defaults its own diagnostics logger to `LoggerFromEnv("")`. Passing
  `WithLogger(logger)` shares your component-attributed logger with the SDK.
  In standalone mode (`VOICEGO_ENGINE_STANDALONE=1`) no host sets the
  variables, so set `VOICEGO_PLUGIN_LOG_LEVEL=debug` yourself when needed.
- The host drains plugin stderr and relays each line into host `slog` with
  `engine=<name>` and the parsed severity (JSON, `slog` text or hclog text);
  DEBUG lines are suppressed whenever the host level is above debug, and
  free-form lines with error/fatal/panic become ERROR, otherwise INFO. Lines
  are bounded to 4096 bytes and truncated with `...(truncated)`.
- Never log raw speech text, client names, secrets or full payloads; log
  `text_len`, IDs and metadata. The `Adapt` debug breadcrumbs already do this.
- Logs land in the host destination (stderr/journald or the rotating
  `[server].log_file`) and are rotated host-side. Plugins must not open or
  rotate log files.

---

## 4. Reading `VOICEGO_PLUGIN_CONFIG`

`voicegod` passes the path to your config file via the env var
`VOICEGO_PLUGIN_CONFIG` (SPEC_V2 §4.6, D-V2-4). voicegod NEVER opens this
file. You own the schema.

```go
import enginesdk "voicego/pkg/sdk/engine"

func main() {
    path, err := enginesdk.ConfigPath()
    if errors.Is(err, enginesdk.ErrNoConfig) {
        // The env var is unset. Decide: defaults? or fail handshake?
    }
    // OR: read the bytes directly.
    raw, err := enginesdk.ConfigBytes()
    // ... parse with your TOML/JSON/etc. parser ...
}
```

Two helpers:

- `ConfigPath() (string, error)` — returns the env var value, or
  `ErrNoConfig` if unset. The host omits `VOICEGO_PLUGIN_CONFIG` when the
  `[[engines.engine]].config` entry is empty, so a plugin with optional
  config should treat `ErrNoConfig` as "use built-in defaults" (or fail
  cleanly if it requires configuration). The SDK does NOT treat "unset" as
  fatal.
- `ConfigBytes() ([]byte, error)` — convenience that reads the file.
  Returns `ErrNoConfig` or a wrapped `os` error.

**Critical ordering (SPEC_V2 §4.6 step 4):** read + parse + validate your
config, then INITIALISE your synth library (load data files, init onnx
session, build the catalog), then call `enginesdk.Serve`. An init failure
that exits the process BEFORE `Serve` returns a failed handshake to voicegod,
which is what you want — the host's cascade then either excludes you
(`validate = "warn"`, the default) or fails boot (`validate = "strict"` for
an eager engine). All four shipped plugins follow this ordering in their
`main.go`.

---

## 5. The chunker boilerplate — what `Adapt` does for you

(Source: `pkg/sdk/engine/chunker.go`.)

The chunker:

1. **Target chunk: ≈20 ms of audio per `AudioChunk`.** Computed as
   `sampleRate*0.020 * channels * bytesPerSample`. Small enough that the
   first chunk satisfies the SPEC_V2 §10 ≤30 ms first-chunk budget; large
   enough that per-chunk gRPC framing overhead amortises.
2. **First PCM chunk flushes immediately.** The first non-empty `WritePCM`
   emits a target-sized slice right away (or the smaller first buffer as-is
   if shorter than target) — first-chunk latency is dominated by your
   synth-start, not by chunk fill. Leading `Mark`/`Progress` events do not
   count as flushed PCM and do not delay the first PCM chunk.
3. **Unknown format / invalid payload → error.** Unknown enum values are
   never defaulted to S16LE; validation runs before any bytes are buffered
   or emitted.
4. **Format change mid-utterance → error.** The first non-empty `WritePCM`
   pins `(sampleRate, channels, format)` for the whole `Synthesize` call; a
   later change returns an error instead of flushing or reinterpreting bytes.
   Switch formats/rates between utterances, not within one.
5. **Mark / Progress → flush.** Any event flushes pending PCM so causal
   order is preserved (the event arrives AFTER the audio that precedes
   it).
6. **Single-goroutine drive.** The chunker is NOT safe for concurrent use.
   The SDK drives it from the single `Synthesize` goroutine; you do the
   same — don't call `sink.WritePCM` from multiple goroutines.

You do not call the chunker directly; the `Adapt`-wrapped `Sink` does it
for you.

---

## 6. The go-plugin handshake — what `Serve` does for you

(Source: `pkg/sdk/engine/sdk.go`, `pkg/api/engine/v1/goplugin.go`,
`pkg/api/engine/v1/version.go`.)

`Serve` calls `plugin.Serve` with:

- **`HandshakeConfig` = `enginev1.Handshake()`** — single-sourced from the
  contract package so it cannot drift between host and plugin:
  - `MagicCookieKey = "VOICEGO_ENGINE_PLUGIN"`
  - `MagicCookieValue = "voicego-engine-v1-9f3c7a21"` (NOT a security
    boundary — only a guard against exec'ing an unrelated binary)
  - `ProtocolVersion = enginev1.ProtocolVersion` (currently `1` — the
    contract MAJOR). go-plugin refuses to connect across a mismatched
    `ProtocolVersion` BEFORE any RPC.
- **`PluginSet` = `{"engine": &enginev1.GRPCPlugin{Impl: yourServer}}`** —
  the dispense key is fixed (`enginev1.PluginName = "engine"`); one plugin
  kind per binary.
- **gRPC mode** (not net/rpc) so the streaming `Synthesize` is available.
- **Debug-build gRPC reflection** under build tag `debug_grpc` (off by
  default). Release builds have no reflection surface.

After the handshake, go-plugin prints the handshake line on stdout (the
plugin's local-socket address) so voicegod can dial gRPC. Your plugin's stderr
is drained by the host relay and emitted once into host `slog` with
`engine=<name>` attribution and parsed severity, so it follows the host's
`log_file`/rotation settings (see §4b).

**Standalone dev mode (SPEC_V2 §9.2).** Setting
`VOICEGO_ENGINE_STANDALONE=1` (or passing `enginesdk.WithStandalone(addr)`)
makes Serve bind a plain gRPC server on a known local address (default
`127.0.0.1:7700`) WITHOUT the magic-cookie gate, so you can drive your
plugin with `grpcurl` directly. The SDK does **not** parse a `--standalone`
CLI flag; a plugin that wants one must parse it and pass `WithStandalone`
itself. Dev-only — logs a loud warning, never used in a packaged service
path. The host strips `VOICEGO_ENGINE_*` from spawned plugin environments, so
a standalone variable set in the daemon's shell cannot leak into a child.

**Warmup.** After an eager engine reaches READY at boot, `voicegod` sends one
`Synthesize(Text="warmup", Voice="", UtteranceId="warmup-<name>")` and
discards the PCM; a failure logs WARN and leaves the engine READY. Plugins
should tolerate an empty voice and avoid non-idempotent side effects for this
call. Respawned engines are not re-warmed.

---

## 6b. Protocol 1.3 helpers (SDK 1.3.0)

- **`EngineInfo.default_punctuation`** (field 11, optional, canonical
  `none|some|most|all` or empty). Report your configured default if you have
  one; `voicegod` uses it for SSIP `GET PUNCTUATION` when the client has not
  issued an explicit `SET PUNCTUATION` (empty or an old host/plugin minor
  yields `none`). `Adapt` leaves the field untouched and stamps
  `protocol_minor=3` and `sdk_version=1.3.0` when left zero.
- **`ValidateCatalog(info, languages, voices) []CatalogIssue`** — public
  catalog checker (engine name, non-empty catalogs, canonical unique BCP-47
  tags, voice naming and per-canonical-language name uniqueness, language
  membership, variants, gender, defaults membership and canonical
  `default_punctuation`). Use it from tests/tooling;
  the host stays tolerant at runtime and `voicegod --lint` reports violations
  as WARN (missing defaults remain ERROR).
- **`CGoExecutor`** — confines C-API calls to one pinned worker goroutine.
  Double `Start()` (or `Start` after `Stop`) returns an error wrapping
  `ErrExecutorStopped`; panicking work items return a bounded error and the
  worker survives. `Stop()` uses `DefaultExecutorStopTimeout` (2 s; override
  with `NewCGoExecutorWithStopTimeout`); `StopContext(ctx)` returns an error
  wrapping `ErrExecutorStopTimeout` and `ctx.Err()` on timeout and abandons
  not-yet-started queued items with `ErrExecutorStopped`. Both are idempotent;
  a running C call cannot be interrupted.
- **Capability bits are normative** (contract 1.3): `supports_ssml=false`
  gives you plain text (host strips markup via `pkg/api/ssml.Strip`, sets
  `ssml=false`); `supports_spelling=false` clears `spelling`; unadvertised
  marks/progress are dropped; `supports_cancel=false` means no `Cancel` RPC —
  honour `ctx` cancellation in `Synthesize` as the guaranteed stop. See
  `PLUGIN_CONTRACT.md` §1.2 rule 7.

---

## 7. Worked example — "Hello PCM" engine (skeleton)

A minimal engine that streams ≈100 ms of silence at 22050 Hz S16LE. Not a
real synth; the point is to show the SDK surface end-to-end.

```go
// cmd/voicego-engine-hello/main.go
package main

import (
    "context"

    enginev1 "voicego/pkg/api/engine/v1"
    enginesdk "voicego/pkg/sdk/engine"
)

type hello struct{}

var _ enginesdk.Engine = (*hello)(nil)

func (h *hello) Info(ctx context.Context) (*enginev1.EngineInfo, error) {
    return &enginev1.EngineInfo{
        Name:           "hello",
        PluginVersion:  "0.1.0",
        LibraryVersion: "none (silence)",
        Caps: &enginev1.Capabilities{
            SupportsCancel:     false,
            SupportsIndexMarks: false,
            SupportsSsml:       false,
            ReentrantSynthesis: true, // pure-Go, no global state
            SharingMode:        enginev1.SharingMode_SHARING_SHARED,
        },
        DefaultFormat: enginev1.PCMFormat_PCM_S16LE,
    }, nil
}

func (h *hello) Languages(ctx context.Context) ([]*enginev1.Language, error) {
    return []*enginev1.Language{{Code: "en-US", Name: "English (US)"}}, nil
}

func (h *hello) Voices(ctx context.Context, language string) ([]*enginev1.Voice, error) {
    return []*enginev1.Voice{{Name: "hello", Language: "en-US", SampleRate: 22050}}, nil
}

func (h *hello) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) {
    return &enginev1.ValidationResult{Valid: true}, nil
}

func (h *hello) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
    // 100 ms of silence at 22050 Hz S16LE = 22050*0.1*2 bytes = 4410.
    silence := make([]byte, 4410)
    if err := sink.WritePCM(silence, 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
        return err // host cancelled; honour it
    }
    return nil
}

func (h *hello) Cancel(ctx context.Context, utteranceID string) (bool, error) {
    return false, nil // we have no native cancel; rely on stream-context cancel
}

func (h *hello) Shutdown(ctx context.Context) error { return nil }

func main() {
    logger := enginesdk.LoggerFromEnv("hello") // before Serve (§4b)
    // (Real plugins: read VOICEGO_PLUGIN_CONFIG, init the synth lib here.)
    if _, err := enginesdk.ConfigPath(); err != nil {
        logger.Info("hello: no config (using defaults)")
    }
    enginesdk.Serve(enginesdk.Adapt(&hello{}), enginesdk.WithLogger(logger))
}
```

Build + install:

```bash
go build -o voicego-engine-hello ./cmd/voicego-engine-hello
install -m0755 voicego-engine-hello /usr/libexec/voicego/
```

Enable in `voicego.toml`:

```toml
[[engines.engine]]
name    = "hello"
enabled = true
load    = "eager"
# config is optional; omit it to use built-in defaults:
# config = "/etc/voicego/engines/hello.toml"
validate = "warn"                       # or "strict"
```

`[engines].plugin_dir` is also optional; when unset the default search path
is used (see `PLUGIN_CONTRACT.md` §2). Out-of-tree modules should follow
`PLUGIN_DEV.md` §1-§2 (`voicego-plugin init`, `replace voicego => ...`,
`enginetest.CheckEngine`/`CheckBinary`, `voicego-plugin check`); the CLI is
installed by release packages, and the attached source snapshot provides the
local `voicego` module for offline `replace`. The snapshot contains no
vendored modules, so `GOPROXY=off` builds need a pre-warmed Go module cache
with the plugin's pinned third-party dependencies.

Standalone smoke test (no voicegod required):

```bash
VOICEGO_ENGINE_STANDALONE=1 ./voicego-engine-hello &
grpcurl -plaintext -d '{}' 127.0.0.1:7700 voicego.engine.v1.EngineService/GetInfo
grpcurl -plaintext -d '{"text":"hi","utterance_id":"u-1"}' \
  127.0.0.1:7700 voicego.engine.v1.EngineService/Synthesize
```

---

## 8. The four shipped plugins as templates

Read the closest match BEFORE you start:

| Your library shape | Closest reference |
|---|---|
| Small fast C lib, process-global state, callback-driven | `cmd/voicego-engine-espeak-ng/` |
| C lib with per-message synth params (no global setter) | `cmd/voicego-engine-rhvoice/` |
| Heavy lib, per-voice handles, lazy load, LRU residency | `cmd/voicego-engine-piper/` |
| Like espeak-ng but the C SetParameter call is expensive | `cmd/voicego-engine-espeak/` (SSML prosody workaround) |

Each plugin's `doc.go` documents the pattern with named limits and named
carve-outs. The honest tone in those doc-comments is the model — match it
when you write your own.

---

## 9. Cross-references

| Topic | File |
|---|---|
| Wire contract proto | `pkg/api/engine/v1/engine.proto` |
| Normative plugin contract | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Developer guide and tooling | [`PLUGIN_DEV.md`](PLUGIN_DEV.md) |
| Wire+lifecycle spec | `docs/SPEC_V2.md` |
| Engine contract (implementer view) | `docs/ENGINE_CONTRACT.md` |
| Operator engines reference | `docs/ENGINES.md` |
| gRPC + go-plugin + error mapping | `docs/IPC_PROTOCOL.md` |
| SDK source | `pkg/sdk/engine/{engine,sdk,adapt,chunker,hardening,catalog,cgo_executor}.go` |
| Conformance kit | `pkg/sdk/engine/enginetest/` |
| Developer CLI | `cmd/voicego-plugin/` |
| Reference plugins | `cmd/voicego-engine-{espeak-ng,rhvoice,piper,espeak}/` |
