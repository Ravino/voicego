# VoiceGo Engine Plugin Developer Guide

How to build, test, install and debug a third-party VoiceGo engine plugin.
The normative rules are in [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md); this
guide is the practical path from an empty directory to a validated plugin.

Requirements: Go 1.26+ and a checkout (or the release source snapshot
`voicego-<artifact_version>-src.tar.gz`) of the `voicego` repository (its
module path is the local name `voicego`; out-of-tree modules resolve it with a
local `replace` or a `go.work` file). Release packages install the
`voicego-plugin` CLI (`/usr/bin/voicego-plugin`, tarball
`$PREFIX/bin/voicego-plugin`) and ship these docs and `examples/` under
`/usr/share/doc/voicego/`. The source snapshot contains no vendored Go
modules: offline builds (`GOPROXY=off`) still need a warm Go module cache for
the plugin's pinned third-party dependencies (for example after `go mod
download` while online; run it for both the checkout and
`examples/external-engine`). All plugin code uses only public packages:

- `voicego/pkg/api/engine/v1` — the gRPC contract and handshake constants;
- `voicego/pkg/sdk/engine` — `Engine`, `Sink`, `Adapt`, `Serve`, config helpers;
- `voicego/pkg/api/types` — BCP-47 helpers (`MatchLanguage`, ...);
- `voicego/pkg/sdk/engine/enginetest` — conformance kit (tests only).

Never import `voicego/internal/...`; a guard test fails the build if public
packages, examples or shipped engines do.

---

## 1. Quick start (scaffold)

Use the installed CLI (`voicego-plugin` from a release package) or build it
from the repository root:

```sh
make build            # compiles the whole tree, including cmd/voicego-plugin
go build -o build/voicego-plugin ./cmd/voicego-plugin
```

Scaffold a nested external module for engine `hello` (use the installed
`voicego-plugin`, or `./build/voicego-plugin` from the repository root / put
`build/` on your `PATH`). `--voicego` points at a checkout or an extracted
release source snapshot:

```sh
voicego-plugin init hello --dir ./voicego-engine-hello --voicego /path/to/voicego
```

- `init <name> [--dir PATH] [--voicego PATH] [--force]`
  - `<name>` must match `[A-Za-z0-9][A-Za-z0-9._-]*`;
  - default `--dir` is `./voicego-engine-<name>`;
  - `--voicego` defaults to the checkout detected via `go env GOMOD`;
  - refuses to overwrite existing files unless `--force` is given;
  - generates `go.mod` (module `example.com/voicego-engine-<name>`,
    `require voicego v0.0.0`, `replace voicego => <checkout>`, public
    dependency pins copied from the checkout's `go.mod`), `main.go`,
    `<name>.toml`, `README.md` and `go.sum` when the checkout has one.

Build, test and validate:

```sh
cd voicego-engine-hello
go build -o voicego-engine-hello .
go test ./...
voicego-plugin check ./voicego-engine-hello --config hello.toml
```

`check <binary> [--config PATH] [--json]` runs the black-box go-plugin
conformance checks against the built binary and exits `0` on success, `1` on
check failure, `2` on usage error. It never touches audio devices, a daemon or
production paths. `--json` prints `{ok, binary, config, errors}`. `help`,
`-h`, `--help` print usage.

Install and enable the plugin (see §4 for layout and permissions):

```sh
install -D -m 0755 voicego-engine-hello \
    ~/.local/share/voicego/plugins/voicego-engine-hello
install -D -m 0644 hello.toml ~/.config/voicego/engines/hello.toml
```

```toml
# voicego.toml
[[engines.engine]]
name     = "hello"
enabled  = true
load     = "eager"                      # or "lazy"
validate = "warn"                       # "strict" fails boot on a broken eager engine
# config is optional; omit it to use built-in defaults:
config   = "/home/you/.config/voicego/engines/hello.toml"
```

Then check the operator configuration (spawns and validates every enabled
engine, including lazy ones, binds no transports):

```sh
voicegod --lint --config /path/to/voicego.toml
```

---

## 2. Building a plugin

### 2.1 Out-of-tree module (recommended for third parties)

`examples/external-engine/` is a committed working module
(`module example.com/voicego-engine-hello`) that uses only public packages and
emits mono S16LE silence; release packages copy the examples to
`/usr/share/doc/voicego/examples/`. Offline, extract
`voicego-<artifact_version>-src.tar.gz` and point `replace` at the extracted
`voicego-<version>/` directory (or use `go.work`). **Warm Go module cache
caveat:** the snapshot vendors no modules, so a genuinely offline build
(`GOPROXY=off`) succeeds only when the Go module cache already contains the
public transitive dependencies pinned in the plugin's `go.sum` (run
`go mod download` for the plugin module once while online, or populate
`GOMODCACHE` from another machine); the snapshot alone is not sufficient.
A minimal `go.mod`:

```mod
module example.com/voicego-engine-hello

go 1.26.0

require voicego v0.0.0

require (
	// pinned public transitive dependencies copied from the voicego go.mod
)

replace voicego => /path/to/voicego
```

Alternatively, keep the `replace` directive out and put both modules in a
`go.work` file:

```sh
go work init /path/to/voicego .   # from the plugin directory
```

Build and test the example:

```sh
cd examples/external-engine
go build -o voicego-engine-hello .
go test ./...
```

The root module's `go build ./...` ignores nested modules; `make gate` (via
`make plugin-contract`) builds and conformance-tests the example offline with
`GOPROXY=off`, which requires the module cache to already be warm (see the
caveat above).

### 2.2 In-tree plugin

Copy `examples/skeleton/` (or a generated scaffold) to
`cmd/voicego-engine-<name>/` inside the repository. The root module builds it
with `go build ./...`. If the engine links a native TTS library, add a
build-tagged backend (see the four shipped plugins) and ensure only engine
plugin binaries link a TTS library — `voicegod` must link none
(`make verify-ldd`).

### 2.3 Writing the engine

Implement the thin `enginesdk.Engine` interface and serve it through
`enginesdk.Adapt`:

```go
func main() {
    // Build the logger BEFORE Serve: go-plugin redirects os.Stderr while serving.
    logger := enginesdk.LoggerFromEnv("hello")

    cfg, err := loadConfig() // enginesdk.ConfigBytes(); ErrNoConfig => defaults
    if err != nil {
        logger.Error("config error", "err", err)
        os.Exit(1)
    }
    eng := &myEngine{cfg: cfg, log: logger}
    enginesdk.Serve(enginesdk.Adapt(eng), enginesdk.WithLogger(logger))
}
```

Key rules to get right:

- `EngineInfo.Name` (and the `name` config entry) must equal the binary suffix
  in `voicego-engine-<name>` exactly.
- `Info` supplies `Name`, `PluginVersion` (semver), `Caps`,
  `DefaultFormat` (`PCM_S16LE` or `PCM_F32LE`) and optional `DefaultVoice` /
  `DefaultLanguage` / `DefaultPunctuation` (canonical `none|some|most|all` or
  empty; minor 3, feeds `GET PUNCTUATION`); `Adapt` stamps `protocol_version`
  (= 1), `protocol_minor` (= 3) and `sdk_version` (= `1.3.0`) when left zero.
- Catalog entries are static after handshake: canonical BCP-47 language tags,
  voice names unique per `(canonical language tag, exact name)` (the same name
  may repeat across languages), no whitespace/control characters in voice
  names, voice languages present in `ListLanguages`.
- `Synthesize` pushes mono PCM (`WritePCM`) with one constant
  `(sampleRate, channels=1, format)` per call, honours `ctx` cancellation, and
  keeps `WritePCM` buffer sizes arbitrary (the SDK chunker frames them to
  ~20 ms and flushes the first PCM chunk immediately).
- `Cancel` is called (best-effort, 500 ms) only when `SupportsCancel=true`;
  return `accepted=false` for unknown, finished or already-cancelled IDs and
  never disturb a later utterance. Advertising `supports_cancel=true` commits
  the plugin to answering safely. Whatever the bit, stream-context
  cancellation is the guaranteed stop and `Synthesize` must honour `ctx`
  cancellation promptly.
- Capability bits are normative host behaviour since contract 1.3
  (`PLUGIN_CONTRACT.md` §1.2 rule 7): `supports_ssml=false` gets plain text
  from the host (markup stripped via `pkg/api/ssml.Strip`, `ssml=false`);
  `supports_spelling=false` never sees `spelling=true`; unadvertised
  `IndexMark`/`Progress` events are dropped; `reentrant_synthesis=true` only
  declares concurrency (the host still serialises per engine via `engineGate`);
  a lazy engine whose catalog is not yet cached is treated as
  `supports_voice_type=false`.
- Read and parse `VOICEGO_PLUGIN_CONFIG` (via `enginesdk.ConfigPath()` /
  `ConfigBytes()`) and initialise native resources **before** `Serve`; an init
  error exits and becomes a failed handshake. When `[[engines.engine]].config`
  is omitted the host omits the variable — treat `enginesdk.ErrNoConfig` as
  "use built-in defaults" (or fail cleanly if the plugin requires config).
- Tolerate the host's eager-boot warmup: one `Synthesize` with
  `Text="warmup"`, empty `Voice`, `UtteranceId="warmup-<name>"` whose PCM is
  discarded. Avoid side effects that must not happen twice, and do not fail on
  an empty voice if you have a default voice.
- Log through `enginesdk.LoggerFromEnv("<component>")` (built before `Serve`,
  then passed to `WithLogger`) or stderr. The host provides
  `VOICEGO_PLUGIN_LOG_LEVEL` (`debug|info|warn|error`, default `info`) and
  `VOICEGO_PLUGIN_LOG_FORMAT` (`text|json`, default `text`) and strips ambient
  values before appending its own. Respect the level (debug is for diagnosis,
  not normal operation; host-side relay also suppresses debug when the host
  level is above debug). Never log raw speech text, client names or secrets —
  log lengths/IDs/metadata; keep lines under 4096 bytes (longer lines are
  truncated). The host relays stderr to its own `slog` with `engine=<name>`
  and the parsed level, applies its configured destination/rotation
  host-side, and emits each line once. Do not open or rotate log files from a
  plugin.

### 2.4 SDK 1.3.0 hardening (what the SDK enforces for you)

- `Version = "1.3.0"`. `GetInfo` auto-stamps `protocol_version=1`,
  `protocol_minor=3`, `sdk_version=1.3.0` on a clone when zero.
- `CGoExecutor`: a second `Start()` returns an error wrapping
  `ErrExecutorStopped` (the executor stays usable) and `Start()` after `Stop`
  returns `ErrExecutorStopped`; a panicking work item returns a bounded
  non-nil error and the pinned worker survives; `Stop()` joins with a bounded
  timeout (`DefaultExecutorStopTimeout = 2s`,
  `NewCGoExecutorWithStopTimeout`) and `StopContext(ctx)` returns an error
  wrapping `ErrExecutorStopTimeout` and `ctx.Err()` on timeout, abandoning
  not-yet-started queued items with `ErrExecutorStopped` (a running C call
  cannot be interrupted; the host's bounded Shutdown/Kill is the remedy).
  `Stop`/`StopContext` are idempotent.
- `ValidateCatalog(info, languages, voices) []CatalogIssue` checks catalog
  rules (engine name syntax/length, non-empty catalogs, canonical unique
  BCP-47 tags, voice name uniqueness per canonical language/no
  whitespace/control, voice language membership, variant controls, gender
  `male|female|""`, defaults membership and canonical
  `default_punctuation`); use it in tests or tooling. The host
  stays tolerant at runtime; `voicegod --lint` reports violations as WARN.
- `Sink.WritePCM` validates non-empty writes (known format, mono,
  `sampleRate > 0`, frame-aligned) and rejects a mid-utterance
  `(rate, channels, format)` change with an error before emitting. Unknown
  formats are never defaulted to S16LE. Empty writes are no-ops.
- Handlers recover panics: `Adapt` for every RPC and `Serve` gRPC interceptors
  for raw Route A servers log the stack at ERROR and return `codes.Internal`
  (streaming panics terminate the stream with `codes.Internal`) instead of
  crashing the plugin process.
- Error normalisation maps `context.Canceled` → `codes.Canceled`,
  `context.DeadlineExceeded` → `codes.DeadlineExceeded`, preserves existing
  gRPC status errors and truncates messages to ≤ 1024 bytes. Do not put secrets
  in errors.
- `Serve` selects gRPC mode, installs the magic-cookie handshake from
  `pkg/api/engine/v1`, leaves stderr for the host relay (`voicegod` parses and
  forwards plugin stderr to its own `slog` with `engine=<name>`), and registers
  reflection only under the `debug_grpc` build tag. Use
  `enginesdk.LoggerFromEnv` for level/format-aware plugin logging.

### 2.5 Standalone debugging

`VOICEGO_ENGINE_STANDALONE=1` or `enginesdk.WithStandalone(addr)` makes
`enginesdk.Serve` bind a plain gRPC server (default `127.0.0.1:7700`, no
magic-cookie gate) for `grpcurl`. **There is no `--standalone` CLI flag parsed
by the SDK**; a plugin that wants a flag must parse it and pass
`WithStandalone` itself. Standalone mode is dev-only and logs a warning. The
host strips `VOICEGO_ENGINE_*` from spawned children, so a standalone variable
in the daemon's environment never leaks into a plugin.

```sh
VOICEGO_PLUGIN_CONFIG=./hello.toml VOICEGO_ENGINE_STANDALONE=1 \
VOICEGO_PLUGIN_LOG_LEVEL=debug \
    ./voicego-engine-hello &
grpcurl -plaintext -d '{}' 127.0.0.1:7700 voicego.engine.v1.EngineService/GetInfo
# build with -tags debug_grpc to enable server reflection:
# grpcurl -plaintext 127.0.0.1:7700 list voicego.engine.v1.EngineService
```

Under `voicegod`, set `[server].log_level = "debug"` to receive engine DEBUG
lines (the host forwards them as `VOICEGO_PLUGIN_LOG_LEVEL=debug`); at
`info` or above, engine debug lines are suppressed both by the SDK logger and
the host relay.

---

## 3. Testing and conformance

### 3.1 Conformance kit (`pkg/sdk/engine/enginetest`)

```go
import "voicego/pkg/sdk/engine/enginetest"

func TestConformance(t *testing.T) {
    enginetest.CheckEngine(t, &myEngine{})          // thin enginesdk.Engine
    // or: enginetest.CheckServer(t, &myRawServer{}) // raw EngineServiceServer
}
```

For a built binary, in a test:

```go
enginetest.CheckBinary(t, "./voicego-engine-hello", "./hello.toml")
```

- `CheckServer(t, impl)` serves the implementation in-process over bufconn and
  runs the checks: `GetInfo` identity/name/semver/versions/caps/default format;
  `ListLanguages` non-empty, canonical, unique BCP-47; `ListVoices` naming,
  per-canonical-language uniqueness, language membership, metadata, filter
  consistency, catalog
  defaults; `Validate` overall and for a catalog pair; `Synthesize` PCM chunk
  contract (known format, mono, rate > 0, alignment, constant format, event
  sanity, at least one PCM chunk, clean EOF, first chunk promptly);
  `default_punctuation` canonicality; `Cancel` assertions (unknown/empty/
  finished/cancelled IDs, no interference with a later utterance) only when
  `supports_cancel=true`, while stream-context cancellation, bounded
  termination and subsequent synthesis are always tested; `Shutdown`; and panic
  containment (reported as a failed check naming the RPC).
- `CheckEngine(t, impl)` wraps `impl` with `Adapt` and calls `CheckServer`.
- `CheckBinary(t, path, cfgPath)` spawns the real binary through go-plugin
  using only public constants, with a sanitized child environment (strips
  `VOICEGO_ENGINE_*`, `PLUGIN_*`, inherited `VOICEGO_PLUGIN_CONFIG`; passes
  `cfgPath` when non-empty), requires the file name `voicego-engine-<name>`,
  runs the same checks, and verifies the process exits after `Shutdown`.
- `CheckBinary` never touches audio, a daemon or production paths; it only
  terminates its own child.
- Probe language: the Synthesize checks choose their phrase from the catalog
  language (`ru`/`ru-*` → Cyrillic `Проверка синтеза речи`, cancel and
  after-cancel probes derived from the same phrase; all other languages keep
  the historical English phrases). `CheckOptions.ProbeText` overrides the
  phrase for an engine with a nonstandard frontend. This makes install-time
  conformance work for Russian-only native engines without `--no-check`.

### 3.2 `voicego-plugin check` and the CLI

`voicego-plugin check` wraps `enginetest.CheckBinary` for shell use. Use
`voicego-plugin init` to generate a module whose `go test ./...` already runs
`CheckEngine` and whose built binary passes `check`.

### 3.3 Operator lint (`voicegod --lint`)

`voicegod --lint --config <path>` is the operator-facing check: config schema,
discovery, permissions, shadowed/unconfigured binaries, spawns and validates
every enabled engine including lazy ones, catalog/default and global-default
diagnostics. Catalog contract violations reported by the public
`ValidateCatalog` — including a non-canonical `default_punctuation` — are
WARN; a missing catalog or global default is ERROR. It exits non-zero only on
ERROR-level findings (see
`PLUGIN_CONTRACT.md` §2.4); a release config with optional `warn`-excluded
engines still exits 0.

---

## 4. Packaging, installation and trust

For the complete operator and publisher reference see
[`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md); for CLI syntax see
[`CLI.md`](CLI.md). This section summarizes the plugin-author view.

- **Binary:** `voicego-engine-<name>`; mode `0755`; install in any search
  directory — per-user `$XDG_DATA_HOME/voicego/plugins` (fallback
  `$HOME/.local/share/voicego/plugins`), `/usr/local/libexec/voicego`, or
  `/usr/libexec/voicego` — or list an explicit `[engines].plugin_dir`
  (searched first). Search order is first-match-wins; later same-named
  binaries are shadowed (WARN at boot, reported by `--lint`).
- **Permissions are enforced:** the resolved binary and its resolved parent
  directory must not be group- or world-writable (`mode & 0o022 == 0`), and
  symlinks are resolved first. Unsafe candidates are excluded at boot (ERROR in
  `--lint`). Do not install into a `0775`/`0777` directory.
- **Configs:** system `/etc/voicego/engines/<name>.toml` (mode `0644`),
  per-user `$XDG_CONFIG_HOME/voicego/engines/<name>.toml`. `config` is
  optional in `[[engines.engine]]`; the host never parses the file and only
  passes its path via `VOICEGO_PLUGIN_CONFIG`.
- **Trust model:** plugins are trusted native code running as the daemon's
  user; there is no sandbox (no seccomp, namespaces, UID split or capability
  drop). Installing a plugin is equivalent to granting code execution as that
  user. The magic cookie is a handshake guard, not authentication, and
  `VOICEGO_PLUGIN_CONFIG` is not a secret. Only explicitly enabled config
  entries are ever executed. Signed bundles authenticate the publisher
  archive; they do not sandbox the binary once installed.
- **Bundle manifest (`plugin.json`, schema 1 and 2).** A bundle is a flat
  `.tar.gz` with `plugin.json` at the root, optional `plugin.json.sig`, and the
  files listed in `plugin.json` (`files` maps path to `{sha256, size, mode}`,
  modes `0644`/`0755` only, with the engine binary as `0755` and a non-empty
  `LICENSE.txt` or `*-LICENSE.txt`). Common fields include `engine`,
  `plugin_version`, `display_name`, `description`, `publisher`,
  `source.url`/`revision`, `tags`, `engine_defaults.{load, config_template}`,
  `compatibility.{engine_protocol: {major, min_minor}, min_voicego}`,
  `runtime.requirements`, `files`, and `voices` (optional `{mode:
  "dynamic"|"enumerated", items: [{name, language, variant, gender,
  requires}]}`). Schema 1 (`schema_version: 1`) is asset-less and decoded
  leniently (unknown fields ignored); it carries optional `config_schema` and
  the legacy `runtime.model_requirements` extension point. Schema 2
  (`schema_version: 2`) is strict (unknown fields rejected), requires
  `runtime_config` (the runtime parameter schema used by `ctl`/lint editing
  and install validation) and `assets: {contract_version: 1, kinds: {...}}`,
  and rejects `config_schema` and `runtime.model_requirements`. Schema-2 asset
  kinds declare `class` (`data`/`library`), `display`, `binding`
  (`requirement`, `runtime_key`, `root`, `path_policy`), a `layout` validator
  (`generic_tree`, `piper_vits`, `rhvoice_data`, `espeak_data`,
  `espeak_ng_data`) with optional
  path globs, optional data-only `install_options`, and optional one-time
  config `seeds`. Asset descriptors (ids, URLs, checksums, sizes, host
  requirements, licenses) live in the catalog, not the manifest; they must
  match a declared kind. Secrets, commands, scripts and arbitrary runtime keys
  are rejected in both descriptors and options. Malformed JSON, trailing data
  and other schema versions are rejected; the manifest and signature are
  bounded at 1 MiB and 256 KiB, and contained metadata/template reads are
  capped at 1 MiB without following symlinks. The catalog builder
  (`scripts/build_plugin_catalog.py`) emits schema-2 manifests for `piper`,
  `rhvoice`, classic `espeak`, `espeak-ng` and `newfon` 0.6.0 (with catalog
  data assets supplied by `--data-manifest`; classic `espeak` 1.1.0,
  RHVoice 1.1.0, piper 1.2.0 and piper-streaming 1.1.0 use the external
  `espeak-voice-pack-release-v1` / `rhvoice-voice-pack-release-v1` /
  `piper-model-release-v1` / `piper-streaming-voice-pack-release-v1` manifests
  produced by `scripts/build_espeak_voice_assets.py` /
  `scripts/build_rhvoice_voice_assets.py` /
  `scripts/build_piper_voice_assets.py` /
  `scripts/build_piper_streaming_voice_assets.py`, alongside the legacy
  `espeak-classic-data-build-v1` / `rhvoice-data-build-v1` /
  `split-streaming-bundle-v1` dual-accept; the piper and piper-streaming
  manifests point data URLs at their engine repository `voicepacks-v1`
  releases and stage no local archives); the external
  `cmd/voicego-engine-espeak/build_bundle.py`,
  `cmd/voicego-engine-rhvoice/build_bundle.py`,
  `cmd/voicego-engine-piper/build_bundle.py` and
  `cmd/voicego-engine-piper-streaming/build_bundle.py` emit schema-2 bundles
  (espeak and RHVoice static wrappers without bundled shared libraries; piper
  with its five and piper-streaming with its four declared runtime libraries),
  while the frozen `scripts/build_espeak_plugin_bundle.py`,
  `scripts/build_rhvoice_native.sh`, `build_bundle_legacy.py`,
  `scripts/build_piper_streaming_native.sh` and `install-linux.sh` remain for
  older bundled-library versions. The legacy per-engine `build_bundle.py` and
  `install-linux.sh` scripts for espeak-ng use schema-2 `plugin.json` (Newfon
  and the other external engines use the `build_native.sh`/`build_bundle.py`
  flow). Their installers stage each engine into its own
  private `${XDG_DATA_HOME:-~/.local/share}/voicego/plugins/<engine>/`
  directory with bundled libraries in `plugins/<engine>/lib/` and a relative
  flat activation symlink `plugins/voicego-engine-<engine> ->
  <engine>/voicego-engine-<engine>`; they verify bundled libraries resolve via
  the plugin RUNPATH from that private directory (no shared `plugins/lib`, no
  `LD_LIBRARY_PATH`). `make plugin-coexistence-test` installs schema-2 classic
  espeak, RHVoice and piper bundles in several orders into one scratch XDG tree
  and checks their private lib digests and resolution; `make
  espeak-install-test`, `make rhvoice-install-test` and `make piper-install-test`
  run the per-engine installer contract tests.
  All are scratch-only and outside `make gate`.
- **Requirements, host compatibility and licenses.**
  `runtime.requirements` entries (`id`, `kind` = `library`/`data_dir`/
  `model_dir`, and `voice_data`/`data` in schema 2; `provided_by` =
  `system`/`bundled`/`user`, plus `catalog` in schema 2; optional `soname`,
  `bundled_path`, `system_packages`, `config_key`, `default`, `format`,
  `size_hint`, `license_url`, `hint_url`, `optional`) are preflighted at
  install without invoking package managers; missing required entries fail
  with exit 4 and print hints. Path type checks: a regular file satisfies
  only `library`, while `data_dir`, `model_dir`, `voice_data` and `data`
  require directories. `provided_by: catalog` binding seeds replace absent,
  blank or placeholder config values for `data`/`data_dir`/`voice_data`
  requirement keys (empty string, `/path/to/...`, `path/to/...`, `<...>`);
  a present `model_dir` key such as `models_path` keeps the template value
  (`key_present`), and a binding root that still contains an unresolved `~`
  is skipped (`path_unresolved`). Binding seeds never overwrite a genuine
  existing value. Catalog asset artifacts declare
  `host_requirements` (`os`, `arch`, optional `libc`, `glibcxx_max`,
  `kernel_min`, `bundled_libs`); the host probe picks the oldest compatible
  artifact deterministically and fails closed. Asset licenses (`license`,
  `license_url`, `license_class`) are required metadata displayed by the CLI;
  they are informational and never block installation or recommendation.
- **Signed install and catalog.** Publishers sign the manifest with ed25519
  over `voicego-plugin-manifest-v1\n` plus the exact `plugin.json` bytes
  (same domain for schema 1 and 2) and publish the schema-2 catalog
  `plugin-index-v2.json` (fixed `plugin-catalog` GitHub release tag) signed
  over `voicego-plugin-index-v2\n`; the legacy schema-1 `plugin-index.json`
  is frozen for 2.7.x clients and not read by the current CLI. Operators
  install from the catalog or offline with
  `voicego plugin install <name>[@version] [--variant ...] --trust-key FILE`
  or `voicego plugin install --file <bundle.tar.gz> --trust-key FILE`;
  `--allow-unsigned` is for local testing only (prompts on a TTY unless
  `--yes`/`--dry-run`; explicit opt-in, never downgrades an invalid
  signature). No production signing key is present in the source tree; the
  default embedded trust key is an empty placeholder, and release builds may
  inject the project Ed25519 public key at build time via `-ldflags -X`
  (`EmbeddedKeyID`/`EmbeddedPublicKeyB64`, public key only). An unconfigured
  build rejects the default catalog with exit 2 unless `--trust-key` or a
  trust-key environment variable is passed. A catalog `publisher_key` is
  optional; when present it must be a valid Ed25519 public key and pins that
  plugin's bundle key.
- **Local bundle signing helper.** `scripts/plugin_bundle_sign.py` implements
  the same `plugin.json.sig` envelope for local/offline bundles:
  `keygen --key ~/.config/voicego/trust/local-signing.key --pub
  ~/.config/voicego/trust/local-trust.pub --key-id ID` (PKCS#8 PEM Ed25519
  private key mode `0600`, JSON trust file), `sign-manifest --manifest
  plugin.json --key ... --key-id ID` and `verify-manifest`. The local
  build scripts (including the `granit` external-release staticlib) sign
  every bundle and support `--arch arm64`
  (`make <engine>-bundle-arm64`); the in-tree Rust scripts use
  `scripts/build_plugin_rust_arm64.sh` and the project-local Rust target
  `aarch64-unknown-linux-gnu`, while `granit` links the pinned upstream
  `libgranit_tts.a` with `aarch64-linux-gnu-gcc`; bundles are named
  `voicego-engine-<engine>-<version>-linux-{amd64,arm64}.tar.gz`. Install with
  `--trust-key ~/.config/voicego/trust/local-trust.pub` (or set
  `VOICEGO_PLUGIN_TRUST_KEYS`); remove the trust file and omit the flag to
  untrust. The private key stays outside the repository.
- **Safe extraction and layout.** Extraction accepts only regular files and
  explicit directories under canonical relative POSIX paths, rejects
  links/devices/special bits/duplicate entries and enforces file/dir modes
  and size limits (bundles: ≤4096 files, ≤2 GiB/file, ≤2 GiB extracted,
  ≤256 MiB compressed, only `.tar.gz`; assets: `tar.gz`/`tar.bz2`, ≤2 GiB
  per file, ≤2 GiB compressed, ≤2 GiB extracted, no zstd). Installed files live under
  `$XDG_DATA_HOME/voicego/plugins/<engine>/<version>/` with an activation
  symlink; `plugin.json` and the plugin ledger
  `$XDG_STATE_HOME/voicego/plugins/<engine>.json` live under the XDG data/state
  dirs, together with transaction journals, backups and `mutation.lock`.
  Schema-2 assets install under their bound root (`requirement` root such as
  piper's `models_path`, or `engine_data` = `$XDG_DATA_HOME/voicego/engines/
  <engine>/data` for RHVoice/espeak/espeak-ng/newfon) at the catalog
  `install_path` with a
  `.voicego-asset.json` marker and a per-engine asset ledger
  `$XDG_STATE_HOME/voicego/assets/<engine>.json` (schema 1, mode `0600`),
  which pins the chosen artifact's layout and is re-verified later; states
  include `available`, `cached`, `staged`, `installed`, `modified`, `missing`,
  `unmanaged`, `conflict` and `rolled_back`. Asset selection and
  `--install-option` apply only at install/asset time; runtime parameters stay
  in the engine TOML, `voicego ctl` and SSIP. `voicego plugin` refuses to run
  as root; `--file` legacy `manifest.json` bundles are not accepted. The
  standalone `voicego plugin model` commands are removed; plugin data assets
  (piper models, RHVoice language/voice data, classic eSpeak data, eSpeak NG
  data, optional Newfon Rulex data) are managed
  by `voicego plugin asset list|install|update|remove|verify <engine>`.
- **Managed drop-in and seeded config.** Install writes one enabled stanza to
  `$XDG_CONFIG_HOME/voicego/engines.d/<engine>.toml` and seeds
  `$XDG_CONFIG_HOME/voicego/engines/<engine>.toml` from
  `engine_defaults.config_template` only when absent (never overwrites
  existing config). A root `[[engines.engine]]` entry overrides the drop-in.
  Schema-2 asset and binding seeds are also one-time configedit events: they
  write only keys declared by `runtime_config` when the key is absent, blank or
  a placeholder (blank/placeholder binding replacement applies to
  `data`/`data_dir`/`voice_data` requirement keys; a present `model_dir` key
  such as `models_path` keeps its template value, and unresolved `~` binding
  roots are skipped), and never overwrite genuine user values. Asset remove/purge warns and requires `--force` when
  a seeded value still references the removed tree or the asset is the last
  healthy catalog provider for a requirement; runtime config is never edited.
  Modified drop-ins/configs conflict with `update`/`remove`/`rollback` unless
  forced. `remove` keeps config by default; `--purge` removes plugin state and
  managed assets but keeps the runtime config (with a warning) for schema-2
  plugins and any plugin with an asset ledger. Only legacy schema-1 plugins
  (pre-2.8 catalog) retain the old
  `--purge` deletion of an unchanged config (modified
  legacy config needs `--force`); non-interactive purge requires
  `--yes`/`--force`. `rollback` swaps to the previous version after hash,
  schema and conformance checks.
- **Conformance on install.** Install/update/rollback validate the config
  against `runtime_config` (schema 2) or `config_schema` (schema 1) (exit 3),
  preflight requirements (exit 4; installed healthy catalog assets satisfy
  `catalog`-provided requirements), and run
  `enginetest.CheckBinaryContext` (default 60 s) against the staged binary;
  asset installs additionally preflight host requirements and the bound root
  (a staged asset inside the root satisfies a `catalog`-provided requirement)
  and validate the staged tree with the kind's layout validator, recording the
  artifact/layout pin. `asset verify` re-checks that pin and manifest
  kind/binding. `--no-check` skips only the conformance run (including the
  language-aware probe; Russian-only plugins pass without it). `voicego-plugin
  check <binary> [--config PATH] [--json]` runs the same black-box suite for
  authors, exiting `0` ok, `1` check failure, `2` usage error; `--json` emits
  `{ok, binary, config, errors}`. Auto-reload after a plugin mutation targets
  a verified running daemon via direct `SIGHUP` unless `--no-reload`; a fresh
  plugin+asset install completes both in one journaled transaction and reloads
  once.
- **Release artifacts and sinks.** Packages stage `/usr/bin/voicego` and
  `/usr/bin/voicego-plugin` (tarball: `$PREFIX/bin/`), ship the plugin docs and
  `examples/` under `/usr/share/doc/voicego/`, and attach the deterministic
  source snapshot `voicego-<artifact_version>-src.tar.gz` (tracked files only;
  no vendored modules, so offline builds need a warm Go module cache — see
  §2.1). From a checkout use `make build` / `make plugin-contract`.
  `voicego-plugin` is not an engine plugin and is not discovered as
  `voicego-engine-*`. Release packaging and developer artifacts are recorded
  in ADR-0013 (`docs/adr/0013-arch-package-and-developer-artifacts.md`).
  `pkg/api/sink` sinks are in-process/compile-time; there are no dynamically
  installable sink plugins (`PLUGIN_CONTRACT.md` §6). v2.3 adds the in-process
  native `pipewire` sink and the additive `sink.Prober`/`ErrUnavailable`
  optional contract used by `output_module = "auto"` (ADR-0010, ADR-0011:
  `docs/adr/0010-output-sink-routing.md`, `docs/adr/0011-native-pipewire-sink-dlopen.md`).

---

## 5. Compatibility matrix

| Plugin protocol | Host `voicegod` v2.4 (host minor 3) | Host v2.2/v2.3 (host minor 2) | Notes |
|---|---|---|---|
| MAJOR 1, minor 0 (incl. raw plugins omitting both fields) | Supported, degraded | Supported, degraded | Minor-2 request fields 11–14 withheld; one WARN per (engine, explicitly requested feature); `CHAR`/`KEY "space"` restored to literal `space`. |
| MAJOR 1, minor 1 | Supported | Supported | Minor-2 request fields withheld; defaults/capability bits as above. |
| MAJOR 1, minor 2 | Supported | Full v1.2 contract | Host ignores `default_punctuation` (minor < 3) and honours capability bits normatively (v2.4). |
| MAJOR 1, minor 3 | Full v1.3 contract | Supported under the additive rule | Current SDK 1.3.0. On v2.4: `default_punctuation` feeds `GET PUNCTUATION`. On v2.3: effective minor 2, field 11 ignored. |
| MAJOR 1, minor 4+ | Supported under the additive rule | Supported under the additive rule | Effective minor `min(host, plugin)`; host ignores unknown fields/enum values/caps; plugin must not require a newer host minor. INFO log. |
| MAJOR 0 or 2+ | Rejected per engine | Rejected per engine | go-plugin handshake and/or `EngineInfo.protocol_version` check; EXCLUDED (`warn`) or boot-fatal (`strict`). |

SDK compatibility: new plugins should use SDK ≥ 1.3.0. SDK MAJOR matches
protocol MAJOR; SDK MINOR tracks the protocol minor plus additive Go API; SDK
PATCH is bug fixes. `sdk_version` is diagnostic only (empty is valid for raw
gRPC plugins; non-semver warns once). SDK 1.0–1.2-built plugins remain
supported via the table above. SDK 2.0 / protocol MAJOR 2 would use a new proto
package and cookie.

---

## 6. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| Engine EXCLUDED with "engine name mismatch" | `EngineInfo.Name` differs from the binary suffix `voicego-engine-<name>` (exact, case-sensitive) or the `[[engines.engine]].name` entry. Names are `[A-Za-z0-9][A-Za-z0-9._-]*`, at most 64 bytes. |
| Voice/language shows break characters in SSIP replies | The host sanitizes untrusted catalog metadata (invalid UTF-8 → U+FFFD, CR/LF/C0/TAB → spaces, max 256 runes) before replying; fix the engine's catalog strings (no control characters/whitespace in voice names). |
| Engine EXCLUDED with "protocol MAJOR mismatch" | `EngineInfo.protocol_version` is not 1 (or a raw server set only one of version/minor). Leave both zero under `Adapt` or set 1/3. |
| Handshake failed / plugin exited during start | Init failure before `Serve` (bad config, missing library/model); stderr is logged by the host. Test standalone with `VOICEGO_PLUGIN_CONFIG=...` and `voicego-plugin check`. |
| `Validate reported invalid` | `Validate` returned `valid=false`; inspect `detail`/`missing` in the log and test with the engine's own config. |
| "engine binary has insecure permissions" | Binary or its parent directory is group/world-writable. `chmod 0755` the binary and `0755` (or stricter) the directory. |
| Discovered plugin is never executed | No enabled `[[engines.engine]]` entry; `--lint` prints a config snippet. Unconfigured binaries are never auto-executed. |
| `voicegod --lint` WARN "engine unavailable (warn-excluded)" | Engine failed under `warn`; fix it or use `validate = "strict"` to make it fatal. |
| `voicegod --lint` ERROR under strict | Missing binary, spawn/handshake/version/`Validate` failure, permission issue, or missing catalog default for a strict engine. |
| Plugin ignores config / uses defaults | `config` was omitted or empty, so the host did not set `VOICEGO_PLUGIN_CONFIG`; `ConfigPath`/`ConfigBytes` returns `ErrNoConfig`. |
| Synth fails with format/alignment error | `WritePCM` must use mono (`channels=1`), known format (`S16LE`/`F32LE`), `sampleRate > 0`, frame-aligned length and one constant format per `Synthesize`. |
| Stream fails mid-utterance | A panic was recovered (`codes.Internal`), or the engine changed rate/format mid-utterance; check the engine log for the recovered stack/error. |
| No engine DEBUG lines in `voicegod` logs | The host level is `info` or higher, so engine debug lines are suppressed by the host relay; set `[server].log_level = "debug"` (the host then passes `VOICEGO_PLUGIN_LOG_LEVEL=debug`). For standalone runs set `VOICEGO_PLUGIN_LOG_LEVEL=debug` yourself. |
| Engine log lines appear in the wrong format / not at all | Build the logger with `enginesdk.LoggerFromEnv` before `Serve` (or write to stderr); do not open your own log file. The host sets `VOICEGO_PLUGIN_LOG_FORMAT` from `[server].log_format` and relays stderr with `engine=<name>`. |
| `--standalone` does nothing | The SDK does not parse CLI flags; use `VOICEGO_ENGINE_STANDALONE=1` or `enginesdk.WithStandalone(addr)`. |
| Engine works but first utterance triggers a duplicate "warmup" request | Expected once per eager boot for warmed engines; special-case `Text="warmup"`/`Voice=""` if it is billed or must be side-effect-free. |

---

## 7. Cross-references

| Topic | File |
|---|---|
| Normative contract | [`PLUGIN_CONTRACT.md`](PLUGIN_CONTRACT.md) |
| Go SDK reference | [`PLUGIN_SDK.md`](PLUGIN_SDK.md) |
| Implementer overview | [`ENGINE_CONTRACT.md`](ENGINE_CONTRACT.md) |
| gRPC transport details | [`IPC_PROTOCOL.md`](IPC_PROTOCOL.md) |
| Operator config | [`CONFIG.md`](CONFIG.md) |
| Control/plugin CLI | [`CLI.md`](CLI.md) |
| Plugin distribution, bundles and trust | [`PLUGIN_DISTRIBUTION.md`](PLUGIN_DISTRIBUTION.md) |
| Engine operations | [`ENGINES.md`](ENGINES.md) |
| v2.6 → v2.7 migration | [`MIGRATION.md`](MIGRATION.md) |
| External example | `examples/external-engine/README.md` |
| Conformance kit | `pkg/sdk/engine/enginetest/` |
| Developer CLI | `cmd/voicego-plugin/` |
| Release packaging and developer artifacts (ADR-0013) | `docs/adr/0013-arch-package-and-developer-artifacts.md` |
| Output sink routing / native PipeWire sink (ADR-0010, ADR-0011) | `docs/adr/0010-output-sink-routing.md`, `docs/adr/0011-native-pipewire-sink-dlopen.md` |
