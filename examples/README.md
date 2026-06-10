# Module examples

Each subdirectory here is a **reference module** showing how to plug a
new synth backend into voicego. The files use `//go:build ignore` so
they don't compile as part of voicego — copy one into
`internal/module/` (or any package you import from `cmd/voicegod`),
edit the synth backend, register it in `cmd/voicegod/main.go`.

## How a module works

VoiceGo's contract is in `internal/module/module.go`. The required
interface is tiny:

```go
type Module interface {
    Name() string
    Speak(ctx context.Context, m *types.Message, events chan<- types.Event) error
    Close() error
}
```

`Speak` is where everything happens: read the text from `m.Text`, apply
`m.Settings` (rate / pitch / voice / etc), produce PCM, hand it to an
`audio.Sink`, emit `types.EventBegin` and `types.EventEnd` on the
`events` channel.

Optional interfaces a module can also implement:

| Interface | When to implement | Effect |
|-----------|-------------------|--------|
| `Prewarmer`  | Engine has a one-time load cost (model file, JIT cache) | Called at daemon startup if listed in `prewarm:` config |
| `Concurrent` | Concurrent `Speak()` calls are safe (no shared state, or you handle it internally) | Scheduler spawns `Parallelism()` goroutines pulling from the module's queue |
| `VoiceLister`| Engine exposes a voice catalogue | SSIP `LIST SYNTHESIS_VOICES` returns these voices when this module is selected |

The scheduler handles preempt, mutex'd dispatch, audio sink selection,
and event fan-out for you — module code only deals with **how to make
PCM from text**.

## Examples in this directory

- **`skeleton/`** — minimal Module + registration template. Start here.
- **`http_cloud/`** — calls an HTTP TTS API (POST text → audio bytes).
  Pattern applies to any cloud or remote synth: ElevenLabs, OpenAI TTS,
  Azure Cognitive Services, a co-located GPU inference server, etc.

## Quick recipe

1. Copy `examples/<example>/<example>.go` into `internal/module/your_module.go`.
2. Remove the `//go:build ignore` line at the top.
3. Edit the synthesis code to talk to your engine.
4. In `cmd/voicegod/main.go`, after the other `reg.Register(...)` calls:

   ```go
   if m, err := module.NewYourModule(sink); err == nil {
       reg.Register(m)
       log.Infof("module: registered your_module")
   }
   ```

5. Rebuild voicegod, restart, your module appears in
   `LIST OUTPUT_MODULES`.

That's it — no scheduler / queue / preempt / event plumbing to write.
