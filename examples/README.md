# Engine plugin examples

VoiceGo v2 engines are separate plugin binaries (`voicego-engine-<name>`)
that speak gRPC over hashicorp/go-plugin. Each example here is a small,
compilable plugin using the SDK in `pkg/sdk/engine` (thin `Engine` interface
adapted with `enginesdk.Adapt` + `enginesdk.Serve`). They are part of the Go
module and build with `go build ./examples/...`.

- **`skeleton/`** — minimal engine emitting short silence PCM chunks; start
  from this for a new engine.
- **`http_cloud/`** — POSTs text to an HTTP TTS API and streams raw S16LE PCM
  back into the SDK sink; pattern for cloud/remote inference servers.

## How an engine plugin works

The thin interface (`pkg/sdk/engine/engine.go`) is:

| Method | Purpose |
|---|---|
| `Info(ctx)` | Identity, capabilities, default PCM format/voice/language. `EngineInfo.Name` must match the `voicego-engine-<name>` binary suffix. |
| `Languages(ctx)` | BCP-47 language list for `LIST LANGUAGES`. |
| `Voices(ctx, lang)` | Voice catalogue (`lang=""` = all) for `LIST SYNTHESIS_VOICES`. |
| `Validate(ctx, req)` | Cascade check at boot/first lazy spawn (`valid=false` excludes the engine). |
| `Synthesize(ctx, req, sink)` | Produce audio: push raw little-endian PCM via `sink.WritePCM`, events via `sink.Mark`/`sink.Progress`. Honour `ctx` cancellation and return `ctx.Err()`. |
| `Cancel(ctx, utteranceID)` | Cooperative cancel if `SupportsCancel=true`; otherwise return `false` and rely on context cancellation. |
| `Shutdown(ctx)` | Release native/library resources once at shutdown. |

The SDK handles the go-plugin magic-cookie handshake, gRPC server setup,
the default ~20 ms PCM chunker, index-mark ordering, and the dev-only
`--standalone` mode. Your config file is passed via the
`VOICEGO_PLUGIN_CONFIG` environment variable (`enginesdk.ConfigPath()` /
`ConfigBytes()`); voicegod never parses it.

## Recipe for a new engine

1. Copy `examples/skeleton/` to `cmd/voicego-engine-<name>/` (the binary name
   must end in `<name>`; `EngineInfo.Name` must be `<name>`).
2. Replace the silence loop in `Synthesize` with your synth; keep pushing PCM
   through `sink.WritePCM` (any buffer size is fine; the SDK re-frames).
   Engine plugins that call a native TTS library must be the only binary
   linking it (HARD INVARIANT: `voicegod` links no TTS library).
3. Add your plugin config under `configs/engines/<name>.toml` (see the
   shipped espeak/espeak-ng/rhvoice/piper examples) and reference the binary
   from `voicego.toml`:
   ```toml
   [[engines.engine]]
   name   = "<name>"
   load   = "eager"   # or "lazy"
   config = "/etc/voicego/engines/<name>.toml"
   ```
4. Build and install with the real-backend Makefile target/procedure, run
   `voicegod -lint -config ...`, restart voicegod, and verify with
   `LIST OUTPUT_MODULES` / `spd-say` or the test harness.

See `docs/PLUGIN_SDK.md` and `docs/ENGINE_CONTRACT.md` for the full contract
(SDK routes, PCM/format rules, backpressure, cancellation and validation).
