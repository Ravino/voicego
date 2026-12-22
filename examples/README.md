# Engine plugin examples

VoiceGo v2 engines are separate plugin binaries (`voicego-engine-<name>`)
that speak gRPC over hashicorp/go-plugin. The normative contract is
[`docs/PLUGIN_CONTRACT.md`](../docs/PLUGIN_CONTRACT.md); the developer guide
is [`docs/PLUGIN_DEV.md`](../docs/PLUGIN_DEV.md).

Release artifacts ship these examples (including `engines.d/espeak.toml`) and
the plugin docs under `/usr/share/doc/voicego/` (`examples/`,
`PLUGIN_CONTRACT.md`, `PLUGIN_DEV.md`, `PLUGIN_SDK.md`, `ENGINE_CONTRACT.md`,
`SPEC_V2.md`), install the `voicego` control/plugin CLI as
`/usr/bin/voicego` and the `voicego-plugin` developer CLI as
`/usr/bin/voicego-plugin` (tarball: `$PREFIX/bin/`), ship the core
`espeak-ng` metadata as `/usr/share/voicego/engines/espeak-ng/plugin.json`,
and attach the source snapshot
`voicego-<artifact_version>-src.tar.gz` for offline builds against the local
`voicego` module. The snapshot contains no vendored Go modules, so
`GOPROXY=off` builds still need a warm Go module cache (`go mod download`
while online) for the plugin's pinned third-party dependencies. From a source
checkout, `make build` builds the same CLI.

- **`skeleton/`** — minimal in-tree engine emitting short mono S16LE silence
  chunks; part of the root Go module, builds with `go build ./examples/...`.
- **`http_cloud/`** — in-tree example that POSTs text to an HTTP TTS API and
  streams raw mono S16LE PCM back into the SDK sink; pattern for
  cloud/remote inference servers.
- **`external-engine/`** — a **nested external Go module**
  (`example.com/voicego-engine-hello`) that proves a third-party engine builds
  using only public packages (`pkg/api/engine/v1`, `pkg/sdk/engine`,
  `pkg/api/types`) with `require voicego v0.0.0` + `replace voicego => ../..`.
  It emits mono S16LE silence, reads an optional config
  (`VOICEGO_PLUGIN_CONFIG` / `enginesdk.ErrNoConfig`), runs
  `enginetest.CheckEngine` in `go test ./...`, and includes a sample
  `hello.toml` and README with build/install/lint/check instructions. The root
  `go build ./...` ignores this nested module; `make gate` builds and tests it
  offline (`make plugin-contract`).

## How an engine plugin works

The thin interface (`pkg/sdk/engine/engine.go`) is:

| Method | Purpose |
|---|---|
| `Info(ctx)` | Identity, capabilities, default PCM format/voice/language and optional `default_punctuation` (`none`/`some`/`most`/`all`; feeds `GET PUNCTUATION`). `EngineInfo.Name` must match the `voicego-engine-<name>` binary suffix; `Adapt` stamps `protocol_version=1`/`protocol_minor=3`/`sdk_version=1.3.0` when left zero. |
| `Languages(ctx)` | Canonical BCP-47 language list for `LIST LANGUAGES`. |
| `Voices(ctx, lang)` | Voice catalogue (`lang=""` = all) for `LIST SYNTHESIS_VOICES`; canonical BCP-47 language tags, exact voice names without whitespace/control characters. Names are unique per `(canonical language tag, exact name)` — the same name may repeat across different languages, while a same-language duplicate is a conformance error (ADR-0018). |
| `Validate(ctx, req)` | Cascade check at spawn (`valid=false` excludes the engine under `warn`; boot-fatal under `strict` for eager engines). Must pass for the overall (empty) request. |
| `Synthesize(ctx, req, sink)` | Produce mono PCM via `sink.WritePCM` (S16LE or F32LE, positive rate, frame-aligned, one constant format per call), events via `sink.Mark`/`sink.Progress`. Honour `ctx` cancellation and return `ctx.Err()`. Also called once for the eager-boot warmup (`Text="warmup"`, empty voice), discarded. |
| `Cancel(ctx, utteranceID)` | Called best-effort (500 ms) only when `SupportsCancel=true` (contract 1.3; stream-context cancellation is always the guaranteed stop, so `Synthesize` must honour `ctx`). Return `accepted=false` for unknown/finished/already-cancelled IDs and never disturb a later utterance. |
| `Shutdown(ctx)` | Release native/library resources once at shutdown. |

The SDK (`Version = "1.3.0"`) handles the go-plugin magic-cookie handshake,
gRPC server setup, panic recovery (returns `codes.Internal` and logs the stack),
error normalisation/truncation, the ~20 ms PCM chunker (first PCM chunk
flushes immediately; invalid PCM and mid-utterance format changes are errors),
index-mark ordering, and the dev-only standalone mode via
`VOICEGO_ENGINE_STANDALONE` or `enginesdk.WithStandalone(addr)` — the SDK does
**not** parse a `--standalone` CLI flag. Your config file is optional and is
passed via `VOICEGO_PLUGIN_CONFIG` (`enginesdk.ConfigPath()` /
`ConfigBytes()`); voicegod never parses it. Build your logger with
`enginesdk.LoggerFromEnv("<component>")` before `Serve` (and pass it via
`WithLogger`); it honors the host-provided `VOICEGO_PLUGIN_LOG_LEVEL` /
`VOICEGO_PLUGIN_LOG_FORMAT`, and the host relays plugin stderr into its own
log with `engine=<name>` and the parsed level (no raw speech text; lines
capped at 4096 bytes; rotation is host-side).

## Recipe for a new engine

1. Scaffold an external module (installed CLI from a package, or build from
   a source checkout: `go build -o build/voicego-plugin ./cmd/voicego-plugin`;
   from the release source snapshot extract `voicego-<version>/` and pass it
   as `--voicego`):
   ```sh
   voicego-plugin init <name> --dir ./voicego-engine-<name> --voicego /path/to/voicego
   ```
   or start from `examples/skeleton/` for an in-tree plugin under
   `cmd/voicego-engine-<name>/`. Binary name must end in `<name>`;
   `EngineInfo.Name` must be `<name>`.
2. Replace the silence loop in `Synthesize` with your synth; keep pushing PCM
   through `sink.WritePCM` (any buffer size is fine; the SDK re-frames). Engine
   plugins that call a native TTS library must be the only binary linking it
   (HARD INVARIANT: `voicegod` links no TTS library; only public packages may
   be imported — no `voicego/internal/...`).
3. Test the implementation and/or built binary:
   ```go
   enginetest.CheckEngine(t, &myEngine{})            // in a Go test
   enginetest.CheckBinary(t, "./voicego-engine-name", "./name.toml")
   ```
   and/or run `voicego-plugin check ./voicego-engine-<name> [--config <toml>]`.
4. Install the binary (`0755`, binary and parent directory not group/world
   writable) into a search directory — per-user
   `$XDG_DATA_HOME/voicego/plugins` (fallback
   `$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego`, or
   `/usr/libexec/voicego` — or set `[engines].plugin_dir`. Add an enabled
   entry to `voicego.toml` (`config` is optional; `validate = "warn"` or
   `"strict"`):
   ```toml
   [[engines.engine]]
   name     = "<name>"
   enabled  = true
   load     = "eager"    # or "lazy"
   validate = "warn"     # "strict" fails boot on a broken eager engine
   # config = "/etc/voicego/engines/<name>.toml"
   ```
   Alternatively, publish and install a signed schema-1 v2.7 plugin bundle
   (manifest `plugin.json` plus archive) with `voicego plugin install --file
   <bundle.tar.gz> --trust-key <key-file>`; it validates the manifest, archive
   layout, config schema and runtime requirements, runs binary conformance,
   and writes a managed user drop-in under
   `$XDG_CONFIG_HOME/voicego/engines.d/` plus a seeded config under
   `$XDG_CONFIG_HOME/voicego/engines/`. A root `[[engines.engine]]` entry with
   the same name overrides the drop-in. A verified running daemon is reloaded
   automatically when safe (`--no-reload` opts out). See
   [`docs/PLUGIN_DISTRIBUTION.md`](../docs/PLUGIN_DISTRIBUTION.md) for the
   manifest/catalog formats, signing, catalog publishing and rollback, and
   [`docs/CLI.md`](../docs/CLI.md) for the command reference. Local unsigned
   testing uses `--allow-unsigned` (never for release artifacts).
5. Run `voicegod --lint -config ...`, apply changes with `voicego ctl reload`
   (or restart for restart-required keys), and verify with `LIST
   OUTPUT_MODULES` / `spd-say` or `voicego ctl voices` / the test harness.

Trust model: engine plugins are trusted native code running as the daemon's
user with no sandbox; only explicitly enabled config entries are spawned
(unconfigured binaries are never executed automatically). See
[`docs/PLUGIN_CONTRACT.md`](../docs/PLUGIN_CONTRACT.md),
[`docs/PLUGIN_DEV.md`](../docs/PLUGIN_DEV.md),
[`docs/PLUGIN_SDK.md`](../docs/PLUGIN_SDK.md) and
[`docs/ENGINE_CONTRACT.md`](../docs/ENGINE_CONTRACT.md) for the full contract.
