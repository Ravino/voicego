<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->

# voicego

**A modern, parallel, SSIP-compatible speech server in Go.**

voicego is a text-to-speech (TTS) server that speaks the
[speech-dispatcher](https://freebsoft.org/speechd) wire protocol (SSIP). Any
existing libspeechd client — the [Orca](https://orca.gnome.org/) screen reader,
`spd-say`, your own app — works unchanged: point it at voicego's socket and it
just works. Under that familiar protocol, voicego runs each speech engine as an
isolated subprocess, synthesizes independent voices in parallel, and adds
optional mutual-TLS transport, a binary framing mode, and a direct JACK audio
path.

It is built for one job done well: **be the always-on voice of an accessibility
setup** — a blind user's screen reader, a kiosk, an embedded a11y appliance —
where latency, reliability, and crash-isolation matter.

---

## Table of contents

- [What is voicego](#what-is-voicego)
- [Why voicego](#why-voicego)
- [Features](#features)
- [Architecture](#architecture)
- [Build &amp; install](#build--install)
- [Configuration](#configuration)
- [Examples](#examples)
- [The Orca add-on (contrib/orca)](#the-orca-add-on-contriborca)
- [Writing your own engine plugin](#writing-your-own-engine-plugin)
- [License](#license)
- [Author &amp; contact](#author--contact)

---

## What is voicego

Screen-reader users live inside their TTS server. Every key they press, every
line they cursor over, every notification — all of it flows through one daemon.
When that daemon stutters, serializes, or dies, the user is left in silence.

voicego is a from-scratch Go implementation of a speech server with three goals:

1. **Drop-in compatibility.** It implements SSIP, the protocol Orca and
   speech-dispatcher already speak. Switching is a matter of pointing the client
   at a different socket; no client code changes.
2. **True parallelism.** Modern machines have many cores. voicego dispatches
   each active `(client, engine, voice)` combination to its own worker, so
   independent utterances synthesize concurrently rather than queueing behind
   one global lock.
3. **Isolation and safety.** Each speech engine (espeak-ng, RHVoice, piper, …)
   runs as its **own subprocess**, supervised by voicego over gRPC. A crashing
   or hanging engine degrades to "that one engine is unavailable" instead of
   taking the whole speech server down.

Note: the per-triple queue is currently a bounded input channel feeding five
priority lanes; the fully bounded pending queue, aging and preemption are
planned targets in [`docs/adr/0002-bounded-priority-queue.md`](docs/adr/0002-bounded-priority-queue.md).
The shared output-sink handle is also being reworked under
[`docs/adr/0001-output-sink-ownership.md`](docs/adr/0001-output-sink-ownership.md).

The result is a speech server that stays responsive under fast navigation,
survives an engine crash, and scales across cores — while every existing SSIP
client keeps working.

---

## Why voicego

These are factual, mechanical differences. speech-dispatcher is a mature,
battle-tested project that voicego is wire-compatible with and learns from;
the points below describe what voicego does differently, not what SD does
wrong.

| Capability | voicego |
|---|---|
| **Parallel synthesis** | One worker per `(client, engine, voice)` triple, with five priority lanes (IMPORTANT → MESSAGE → TEXT → NOTIFICATION → PROGRESS). Independent triples run concurrently. The fully bounded pending queue and preemption are planned in ADR-0002. |
| **Engine crash isolation** | Engines are supervised subprocesses. A plugin crash is contained; the supervisor restarts it with backoff and, after 5 failed attempts, marks it dead, so later SPEAKs to that engine fail with the additive `503 ERR ENGINE_DEAD` (binary framing; `703 CANCELED` on text). The server and other engines keep running. |
| **Transports** | UNIX socket, TCP, and TCP wrapped in **mutual TLS** — selectable per transport. |
| **Wire framing** | Standard text SSIP, plus an optional **binary framing mode** auto-detected per connection (see [Features](#features)). |
| **Audio output** | Pluggable sinks: `null`, `alsa`, and a direct **JACK** client with per-stream sample-rate conversion. |
| **First-chunk latency** | Streaming PCM: the engine's first audio chunk is flushed to the sink as early as possible (design target ≤ 50 ms after request; synth-start target ≤ 30 ms p99 for short utterances). |

For clients written against the libspeechd library (Orca, `spd-say`, the Python
`speechd` module), voicego is a transparent substitute. A small number of
status-code values differ from SD on certain error paths (voicego returns
`4xx` "client error" codes where SD returns some `3xx` codes, and rejects an
unknown output module immediately rather than at first synth); the wire
*phrases* are identical and class-based clients are unaffected. See
[`docs/WIRE_DIVERGENCES.md`](docs/WIRE_DIVERGENCES.md) and
[`docs/MIGRATION.md`](docs/MIGRATION.md) for the exact list.

---

## Features

### Parallel, priority-aware dispatch
Each `(client_id, engine, voice)` triple gets a dedicated worker goroutine with
five priority lanes; queued requests are picked in priority order and separate
triples do not block each other. The input channel is bounded by
`[server].queue_size`; a single hard pending bound, aging and active
preemption are planned targets (ADR-0002), not implemented yet.

### Subprocess engine plugins (gRPC)
Engines are not linked into the daemon. Each is a separate executable
(`voicego-engine-<name>`) that voicego launches and talks to over gRPC via
[hashicorp/go-plugin](https://github.com/hashicorp/go-plugin). This dissolves
the classic problems of an in-process model: no symbol collisions between
engines that export the same C names (espeak vs espeak-ng), per-engine sample
rates handled cleanly, and a crash in one engine cannot corrupt the server.

### Pluggable audio sinks
Pick the output path per deployment:
- **`null`** — discards audio (testing, CI, headless bring-up).
- **`alsa`** — writes to the ALSA `default` device (compatibility tier);
  resamples each stream from the engine's native rate to the device rate with
  [libsamplerate](http://libsndfile.github.io/libsamplerate/) (on Debian 13,
  ALSA `default` may route through PipeWire via `pipewire-alsa`).
- **`jack2`** — a direct [JACK](https://jackaudio.org/) client. Connects its
  output ports to the system playback ports and resamples each PCM chunk from
  the engine's native rate to JACK's rate with
  [libsamplerate](http://libsndfile.github.io/libsamplerate/) (`SRC_SINC_FASTEST`).
  This is the low-latency tier.

### Mutual TLS
Any TCP transport can be wrapped in mTLS (TLS 1.3 only,
`RequireAndVerifyClientCert`). Configured via an `mtls_enabled = true` flag on
the transport plus a process-wide `[mtls]` table: `server_cert`, `server_key`,
`ca_path` (a single client-authentication CA), an optional
`revoked_serials_path` CRL-style list with a periodic re-check, and
`auto_reload_on_change` for hot certificate rotation (SIGHUP / file-watch). Each
client is identified by a stable `cert_id = hex(sha256(cert)[:16])`. See
[`MTLS_SETUP.md`](MTLS_SETUP.md).

### Multi-client isolation
Per-client session state and connection limits are isolated — limits are keyed
by identity (the socket peer for UNIX, the peer IP for plain TCP, the
certificate id for mTLS), and each client's speech is dispatched through its
own triples. One cached audio sink handle is currently shared per output module
across triples; the ownership rework is tracked in ADR-0001.

### Text **and** binary SSIP framing
By default voicego speaks ordinary line-based SSIP. A connection may instead opt
into a length-prefixed **binary framing** mode, detected automatically at
connection start with **zero ambiguity**: the server peeks (without consuming)
the first bytes and looks for the 3-byte magic **`0xAA 'V' 'G'`** (`0xAA 0x56
0x47`) followed by a version byte. The `0xAA` lead byte has its high bit set, so
it can never collide with the first character of a text SSIP command line — a
text client's stream is left untouched and handled as text. If the magic
matches and the version is supported, the connection is binary for its lifetime
(big-endian `uint32` length + payload frames, bounded by `max_frame_size`,
default 1 MiB). The mode is decided once and never re-sniffed. See
[`BINARY_SSIP.md`](BINARY_SSIP.md).

### Streaming, cancel-aware synthesis
PCM streams chunk-by-chunk from engine to sink; the first chunk flushes as early
as possible. Cancellation propagates from the client through the dispatcher to
the engine's in-flight synthesis and the sink's residual buffer, so an
interrupted utterance stops promptly and cleanly.

---

## Architecture

```
  SSIP client (Orca / spd-say / your app)
        │  SSIP  (UNIX | TCP | mTLS; text or binary framing)
        ▼
  ┌──────────────────────────────────────────────┐
  │  voicegod  (the daemon)                        │
  │   • SSIP server + transports                   │
  │   • dispatcher: per-(client,engine,voice)      │
  │     triple workers, priority queues            │
  │   • engine supervisor (go-plugin / gRPC)       │
  │   • audio sink (null | alsa | jack2)           │
  └───────┬───────────────────────┬────────────────┘
          │ gRPC                   │ gRPC
          ▼                        ▼
  voicego-engine-espeak-ng   voicego-engine-piper   …   (subprocesses)
   (libespeak-ng)             (sherpa-onnx / piper)
```

- **`voicegod`** is the daemon. It terminates SSIP, routes requests, supervises
  engine plugins, and owns the audio sink. It links **no TTS library itself** —
  all synthesis happens in the plugin subprocesses.
- **Engine plugins** are separate executables, one per engine, each linking only
  its own synthesis library. They speak the gRPC `EngineService` contract
  ([`pkg/api/engine/v1/engine.proto`](pkg/api/engine/v1/engine.proto)).
- **Sinks** are in-process (RT-sensitive), selected by config.

Deep dives: [`docs/ARCHITECTURE_V2.md`](docs/ARCHITECTURE_V2.md),
[`docs/IPC_PROTOCOL.md`](docs/IPC_PROTOCOL.md),
[`docs/ENGINE_CONTRACT.md`](docs/ENGINE_CONTRACT.md), [`SPEC.md`](SPEC.md).

---

## Build &amp; install

> [!IMPORTANT]
> **Build the real audio backends.** voicego's audio sinks are CGO-linked and
> gated behind build tags. A plain `go build ./cmd/voicegod` compiles a **stub**
> sink that silently discards all PCM — the daemon runs and accepts speech but
> you hear nothing. Always build via the `make` real targets (or pass the
> `*_real` tags yourself). `make verify-ldd` asserts that the binaries link
> the real library sets correctly and fails on any violation.

### Requirements (Debian 13 / Ubuntu)

- Go 1.24+
- Daemon (audio): `libasound2-dev`, `libjack-jackd2-dev`, `libsamplerate0-dev`
- Engines (only the ones you build):
  - espeak: `libespeak-dev`
  - espeak-ng: `libespeak-ng-dev`
  - RHVoice: `librhvoice-dev` (+ voice data under `/usr/share/RHVoice`)
  - piper: none to install — the sherpa-onnx Go module bundles its shared
    library; you supply a voice model at runtime

### One-shot real build + install (recommended)

```sh
# builds voicegod + all four engine plugins with the real backends,
# installs them under $PREFIX, and guarantees no stub binaries
make install PREFIX=$HOME/.local

# verify every binary links its real libraries
make verify-ldd
```

This installs:

- `voicegod` → `$PREFIX/bin/`
- `voicego-engine-{espeak,espeak-ng,rhvoice,piper}` → `$PREFIX/libexec/voicego/`
- example engine configs alongside the plugins

### Building pieces individually

```sh
make voicegod-real            # the daemon (alsa_real,jack_real tags)
make engine-espeak-ng-real    # one engine plugin (espeak_ng_real tag)
make engine-piper-real        # piper (sherpa-onnx)
make engine-rhvoice-real      # RHVoice
make engine-espeak-real       # classic espeak
```

Each `*-real` target sets the correct CGO build tags. The equivalent manual
command for the daemon is:

```sh
go build -tags alsa_real,jack_real -o voicegod ./cmd/voicegod
```

(Note: the daemon links the audio libraries only — never a TTS library; engines
are subprocesses, each with its own tag.)

### Run

```sh
# user systemd service (see contrib/systemd/voicegod.service)
systemctl --user enable --now voicegod.service

# or directly
voicegod -config /etc/voicego/voicego.toml
```

The sample config sets the socket to `$XDG_RUNTIME_DIR/voicego/voicego.sock`
(`[transports.unix].path`; there is no built-in default). Point any SSIP client
at it via `SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`.
Only one `voicegod` instance can hold a given socket (`<socket>.lock` flock).

Deployment details: [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md).

---

## Configuration

voicego reads one root TOML (`/etc/voicego/voicego.toml`, or
`$XDG_CONFIG_HOME/voicego/voicego.toml` when present) that selects transports,
the default sink and engine, and lists the engine plugins. Unknown root keys
are rejected; `voicegod -lint -config <path>` validates the config (and engine
catalogs) before starting. Each engine and sink has its own small config file;
the daemon hands an engine its config path via the `VOICEGO_PLUGIN_CONFIG`
environment variable and never parses it itself. Example configs ship next to
each plugin (`*.example.toml`) and under `configs/`.

Full reference: [`docs/CONFIG.md`](docs/CONFIG.md).

---

## Examples

**Speak a line through a spd-compatible client:**

```sh
SPEECHD_ADDRESS=unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock \
  spd-say "voicego is speaking"
```

**Talk SSIP by hand** (UNIX socket; `\r\n` line endings):

```
SET self CLIENT_NAME demo:demo:demo
SET self OUTPUT_MODULE espeak-ng
SET self LANGUAGE en
SPEAK
hello world
.
QUIT
```

**Switch the audio sink or engine** — change `output_module` (sink) and the
default `engine` in `voicego.toml`, or per-client over the wire with
`SET self OUTPUT_MODULE <engine>`.

---

## The Orca add-on (contrib/orca)

The in-tree add-on in [`contrib/orca/`](contrib/orca/README.md) adds **VoiceGo**
as a third speech system in Orca 48.x. It connects with `autospawn=False`
(falling back through `VOICEGO_SOCKET`, `SPEECHD_ADDRESS`, or
`unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock`) so a stopped voicegod does
not trigger upstream speech-dispatcher to spawn on its socket.

```sh
mkdir -p ~/.local/share/orca
cp contrib/orca/voicegofactory.py ~/.local/share/orca/
cp contrib/orca/orca-customizations.py ~/.local/share/orca/
orca --replace
```

Then pick **VoiceGo** in Orca → Preferences → Voice → Speech system; set
`ORCA_VOICEGO_DEFAULT=1` to make it the startup default. Orca 48.1's stock
Speech Dispatcher backend can also talk to VoiceGo via `SPEECHD_ADDRESS` once
upstream autospawn is disabled (`DisableAutoSpawn` in `speechd.conf` or
`SPEECHD_CMD=/bin/false`). See the
[contrib/orca README](contrib/orca/README.md) for install, socket selection and
known core-side limitations. `X-CAPABILITIES` reports the build-derived
version.

---

## Writing your own engine plugin

A voicego engine is a standalone executable that implements the gRPC
`EngineService` contract. The Go SDK (`pkg/sdk/engine`) reduces this to
implementing one small interface — it handles the go-plugin handshake, gRPC
registration, the default chunker, and index-mark/progress plumbing for you.

Implement the `enginesdk.Engine` interface and serve it:

```go
// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

type myEngine struct{ /* your synth state */ }

var _ enginesdk.Engine = (*myEngine)(nil)

// Static identity + capabilities (cached by the host at handshake).
// The SDK fills protocol/sdk versions; you supply name, versions, caps.
// EngineInfo.Name MUST equal the <name> in voicego-engine-<name>.
func (e *myEngine) Info(ctx context.Context) (*enginev1.EngineInfo, error) {
	return &enginev1.EngineInfo{
		Name:          "myengine",
		PluginVersion: "0.1.0",
		Caps:          &enginev1.Capabilities{ /* SupportsCancel, SupportsSsml, … */ },
	}, nil
}

func (e *myEngine) Languages(ctx context.Context) ([]*enginev1.Language, error) { /* … */ }

func (e *myEngine) Voices(ctx context.Context, language string) ([]*enginev1.Voice, error) { /* … */ }

func (e *myEngine) Validate(ctx context.Context, req *enginev1.ValidateRequest) (*enginev1.ValidationResult, error) { /* … */ }

// Synthesize produces PCM and writes it to the SDK-provided sink, which
// re-chunks to the target size and streams it to the host. Honour ctx
// cancellation promptly. Rate/pitch/volume arrive on the SSIP −100..100
// scale; map them to your engine's native range here.
func (e *myEngine) Synthesize(ctx context.Context, req *enginev1.SynthRequest, sink enginesdk.Sink) error {
	pcm, sampleRate := e.render(req.Text /* , req.Voice, req.Rate, … */)
	return sink.WritePCM(pcm, sampleRate, 1, enginev1.PCMFormat_PCM_S16LE)
}

// Engines without native cancel may return accepted=false; the SDK still
// cancels the Synthesize context.
func (e *myEngine) Cancel(ctx context.Context, utteranceID string) (bool, error) { return false, nil }

func (e *myEngine) Shutdown(ctx context.Context) error { /* free engine resources */ return nil }

func main() {
	impl := &myEngine{ /* read VOICEGO_PLUGIN_CONFIG, init the synth library, build the catalog */ }
	enginesdk.Serve(enginesdk.Adapt(impl))
}
```

Build it with CGO tags if it links a native library, drop the binary in
`libexec/voicego/voicego-engine-myengine`, list it in `voicego.toml`, and
voicego will launch and supervise it. The four shipped plugins under `cmd/` are
working references; `cmd/voicego-engine-espeak-ng/main.go` is the canonical
shape.

Full SDK guide and contract: [`docs/PLUGIN_SDK.md`](docs/PLUGIN_SDK.md),
[`docs/ENGINE_CONTRACT.md`](docs/ENGINE_CONTRACT.md),
[`pkg/api/engine/v1/engine.proto`](pkg/api/engine/v1/engine.proto).

---

## License

voicego is licensed under the **GNU Affero General Public License v3.0 or later
(AGPL-3.0-or-later)** — see [`LICENSE`](LICENSE).

**Commercial licensing is available on request.** If the AGPL does not fit your
use case (e.g. shipping voicego inside a closed-source product or appliance),
contact the author below to arrange a commercial license.

---

## Author &amp; contact

**Evgeniy Nekrasov**

- Email: [evgeniynekrasov@tutamail.com](mailto:evgeniynekrasov@tutamail.com)
- Telegram: [t.me/ravino_doul](https://t.me/ravino_doul)
- LinkedIn: [linkedin.com/in/ravinodoul](https://www.linkedin.com/in/ravinodoul)
- X: [x.com/ravino_doul](https://x.com/ravino_doul)
