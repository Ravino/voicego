# External engine example: `voicego-engine-hello`

A minimal **out-of-tree** voicego engine plugin. Unlike `examples/skeleton` and
`examples/http_cloud` (which live inside the root `voicego` module), this
directory is its own Go module (`example.com/voicego-engine-hello`) and proves
that a third-party engine can be built using only public voicego packages:

- `voicego/pkg/api/engine/v1` — the gRPC contract and go-plugin constants;
- `voicego/pkg/sdk/engine` — `Engine`, `Sink`, `Adapt`, `Serve`, `ConfigBytes`;
- `voicego/pkg/api/types` — BCP-47 helpers (`MatchLanguage`, ...).

No `voicego/internal/...` import appears in this module.

The engine emits mono S16LE silence, advertises `en-US`/`en-GB` voices and an
optional config file (`sample_rate`, `duration_ms`). The binary must be named
`voicego-engine-hello` so `EngineInfo.Name` (`hello`) matches the binary suffix.

## Build and test

From this directory:

```sh
go build -o voicego-engine-hello .
go test ./...
```

`go test ./...` runs `enginetest.CheckEngine` against the engine (handshake,
catalog, Validate, Synthesize chunk contract, Cancel, Shutdown).

The module resolves voicego through `replace voicego => ../..`; there is no
network fetch beyond the warm local module cache. The root module's
`go build ./...` ignores this nested module.

## Conformance check (black box)

Run the developer CLI from the repository root (once `cmd/voicego-plugin` is
built):

```sh
go run ./cmd/voicego-plugin check ./examples/external-engine/voicego-engine-hello
# optional config file:
go run ./cmd/voicego-plugin check ./examples/external-engine/voicego-engine-hello \
    --config ./examples/external-engine/hello.toml
```

It spawns the binary over go-plugin using only public constants, runs the same
checks as `enginetest`, and exits non-zero on any failure. It never touches audio
devices or a running daemon.

## Install and configure

1. Install the binary into a directory voicegod searches, for example the
   per-user plugin directory (no root needed):

   ```sh
   install -D -m 0755 voicego-engine-hello ~/.local/share/voicego/plugins/voicego-engine-hello
   ```

   System-wide: `/usr/local/libexec/voicego/voicego-engine-hello` (or
   `/usr/libexec/voicego/`). The binary and its parent directory must not be
   group/world-writable (mode `& 0o022 == 0`).

2. Copy the sample plugin config (optional):

   ```sh
   install -D -m 0644 hello.toml ~/.config/voicego/engines/hello.toml
   ```

3. Add an engine entry to `voicego.toml`:

   ```toml
   [[engines.engine]]
   name = "hello"
   load = "lazy"          # or "eager"
   validate = "warn"      # "strict" makes boot fail on a broken engine
   # config is optional; omit it to use the engine's built-in defaults:
   config = "/home/you/.config/voicego/engines/hello.toml"
   ```

   `[engines].plugin_dir` is optional; when unset the default search path
   (`plugin_dir` if set, the per-user directory, `/usr/local/libexec/voicego`,
   `/usr/libexec/voicego`) is used. Unconfigured binaries are never executed.

## Lint

Run the operator-facing diagnostics (spawns/validates every enabled engine and
checks catalogs/defaults/permissions):

```sh
voicegod --lint -config /path/to/voicego.toml
```

See `docs/PLUGIN_CONTRACT.md` and `docs/PLUGIN_DEV.md` for the full contract and
developer guide.
