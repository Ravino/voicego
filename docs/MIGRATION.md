# Migration — Phase 1 / 2 / 3 / Phase-4 monolith → voicego v2

This doc covers what changes for an operator moving from earlier voicego
to v2's subprocess-plugin model, and what stays exactly the same. The
short version: SSIP Layer 1 is unchanged (Orca compatibility 100%); the
engine layer moved out of process.

For the architecture rationale see `docs/ARCHITECTURE_V2.md`. For the
detailed config schema see `docs/CONFIG.md`.

---

## 1. What stays the same (FROZEN)

The Layer-1 SSIP wire is preserved byte-for-byte. Orca, `spd-say`, and any
other libspeechd client see no difference.

| Surface | Status |
|---|---|
| **SSIP wire** (text and binary-framed) | UNCHANGED — `SSIP_VERBS.md`, `BINARY_SSIP.md` (repo root) |
| **Transports** — UNIX, TCP, mTLS | UNCHANGED — `TRANSPORTS.md`, `MTLS_SETUP.md` (repo root) |
| **X-verbs** — `X-ENGINES` (282), `X-LANGUAGES` (283), `X-VOICES` (284) | UNCHANGED — re-implemented on v2 against the Phase-3-monolith reference (D-V2-6) |
| **LIST verbs** — `LIST OUTPUT_MODULES` (250), `LIST SYNTHESIS_VOICES` (249), `LIST VOICES` (247) | UNCHANGED — sourced from the cascaded engine-plugin catalog |
| **D1–D6 decisions** | UNCHANGED — `SET OUTPUT_MODULE` selects the engine plugin; cascade validation runs against the plugin RPCs |
| **Phase 2 sink behaviour** | UNCHANGED — JACK process callback, libsamplerate, src_reset, ringbuffer drain barrier; ALSA xrun avoidance, snd_pcm_wait, 3×buffer silence pad, -3 dB headroom, prepare-on-reuse |
| **Sink build tags** | UNCHANGED — `alsa_real`, `jack_real`; sinks stay in-process |
| **`[server].socket` legacy compat-alias** | PRESERVED — when no `[transports.*]` section is loaded, `[server].socket` synthesises an enabled `transports.unix` (Phase-3 admission). Detail in `internal/config/load.go`. |

The screen-reader user does not see a single byte-level change.

---

## 2. What changes — engine config

The single operator-visible config break: the engine layer moved from a
compile-time registry to subprocess plugins.

### Phase 1/2 (the legacy in-process model)

Engines were Go packages registered into a compile-time registry via
`engine.Register` in each plugin's `init()`. The engine config sat under
`[[include.speech]]` in `voicego.toml` and pointed at the engine package's
own config file. The engine ran inside the voicegod process.

```toml
# Legacy (Phase 1/2)
[[include.speech]]
path = "/etc/voicego/engines/espeak-ng.toml"

[[include.speech]]
path = "/etc/voicego/engines/rhvoice.toml"
```

### Phase-4 v2 (the subprocess-plugin model)

Engines are now standalone binaries (`voicego-engine-<name>`) spawned by
voicegod over `hashicorp/go-plugin`. The engine config lives under
`[engines]` + `[[engines.engine]]` entries in `voicego.toml`; voicegod hands
each plugin the path to its own config file via the
`VOICEGO_PLUGIN_CONFIG` env var at spawn (SPEC_V2 §4.6, D-V2-4). voicegod
NEVER opens that file.

```toml
# v2
[engines]
plugin_dir = "/usr/libexec/voicego"

[[engines.engine]]
name     = "espeak-ng"
enabled  = true
load     = "eager"
config   = "/etc/voicego/engines/espeak-ng.toml"
validate = "warn"

[[engines.engine]]
name    = "rhvoice"
enabled = true
load    = "eager"
config  = "/etc/voicego/engines/rhvoice.toml"

[[engines.engine]]
name    = "piper"
enabled = true
load    = "lazy"             # quality tier — cold-load on first SPEAK
config  = "/etc/voicego/engines/piper.toml"

[[engines.engine]]
name    = "espeak"           # classic libespeak (legacy compat)
enabled = false
load    = "eager"
config  = "/etc/voicego/engines/espeak.toml"
```

### Migration walkthrough (operator-side)

1. **Remove the `[[include.speech]]` entries.** They no longer apply.
   `voicegod` will warn if it sees them in a v2 config.
2. **Add the `[engines]` block** with `plugin_dir` pointing at the
   directory holding `voicego-engine-*` binaries. The default is
   `/usr/libexec/voicego/` (FHS); a build tree (e.g.
   `~/voicego/cmd/voicego-engine-espeak-ng`) can be PREPENDED via
   `plugin_dir = "/path/to/build/tree"` (`D-V2-2`: prepend, not replace
   — a binary in `plugin_dir` shadows a same-named binary in the FHS
   dirs).
3. **Add one `[[engines.engine]]` per engine** with `name` matching the
   `<name>` suffix in `voicego-engine-<name>`, plus `enabled`, `load`
   (`"eager"` default; `"lazy"` for piper), and `config` pointing at the
   plugin's own TOML file.
4. **Move engine-specific keys** out of `voicegod.toml` (where they
   previously sat under the in-process config) into the per-plugin TOML
   files. Each plugin's `<name>.example.toml` (under
   `cmd/voicego-engine-<name>/`) documents that plugin's schema.
5. **Verify `[defaults].engine`** names an enabled `<name>`. The
   `Validate` cascade checks this at boot.

`[[include.output]]` for sinks is **retained unchanged** — sinks stay
in-process. Operators with an existing `alsa.toml` / `jack2.toml` config
keep them as is.

`[transports.*]`, `[ssip.*]`, `[mtls.*]` are unchanged.

---

## 3. What changes — deployment

The engine layer goes from "in-process Go packages" to "N additional
binaries on disk".

| Item | Phase 1/2/3 monolith | v2 |
|---|---|---|
| Binaries on disk | One `voicegod` | `voicegod` + N `voicego-engine-<name>` (one per enabled engine) |
| `voicegod` ldd | Linked TTS libs (under build tags) | **NO TTS libs** — only the sink CGO (libasound/libjack/libsamplerate) |
| Build-tag mutex `espeak_real` vs `espeak_ng_real` | REQUIRED — both libs in one process → 22 colliding `espeak_*` symbols | **GONE** — each engine is its own process, both plugins coexist |
| Install paths | `voicegod` to `~/.local/bin/` or `/usr/local/bin/` | `voicegod` unchanged; engine plugins go to `/usr/libexec/voicego/voicego-engine-*` (FHS) or `/usr/local/libexec/voicego/` |
| systemd unit | One `voicegod.service` | Same one `voicegod.service`; it spawns plugin subprocesses as children. No per-engine systemd units. |

`make verify-ldd` enforces that voicegod links zero TTS libs even when
built with `-tags espeak_real,espeak_ng_real,rhvoice_real,piper_real,alsa_real,jack_real`.

See `docs/DEPLOYMENT.md` for the install + systemd walkthrough.

---

## 4. The four monolithic flaws this dissolves

The Phase-4 in-process build hit four flaws on multi-engine integration
testing; voicegod v2 dissolves each. See `docs/ARCHITECTURE_V2.md` for
the full rationale.

| Flaw | Resolution |
|---|---|
| **#1 Symbol collisions** — classic espeak and espeak-ng both export `espeak_*`; one process binds them all to the first lib on the link line. The Phase 4.2 build-tag mutex (classic OR ng, never both) capped the lineup but did not generalise. | Each engine in its OWN process. The 22 colliding symbols never meet in one address space. Build-tag mutex removed. Proven by `cmd/voicegod/integration_symbol_isolation_test.go`. |
| **#2 Configuration conflation (D1)** — `SET OUTPUT_MODULE` drove both the engine and the sink from one value; a name that matched only the engine produced a swallowed 502 + hung client. | D1 preserved + clarified: `OUTPUT_MODULE` selects the **engine plugin**; the sink is chosen separately (single global sink per D6). SPEC_V2 §5. |
| **#3 Sample-rate heterogeneity** — the in-process sink cache pinned one PCM format per sink; engines at different rates (espeak-ng 22050, rhvoice 24000, piper per-voice) clashed; the Variant-C patch stopped at ALSA in the monolith. | Variant C is natural in v2: every `AudioChunk` carries its `sample_rate / channels / format`; the in-process sink resamples per-stream. Proven by `cmd/voicegod/integration_*_test.go` and the four-engine ldd matrix. |
| **#4 No crash isolation** — any CGO segfault in any engine took down voicegod and the screen-reader user went silent. On an a11y stack this is a *safety* problem. | Plugin process death is detected by go-plugin; the supervisor restarts with backoff (1/2/4/8/16 s, max 5), then marks DEAD. Other engines keep serving. A SPEAK to a DEAD engine is a post-admission failure: `703 CANCELED` on text sessions, id-carrying `503 ERR ENGINE_DEAD` on binary framing (D-V2-5). Proven by the 4.12 crash-injection integration suite (`cmd/voicegod/integration_crash_test.go`). |

The architectural proofs landed across 4.7–4.12. Each integration test
file under `cmd/voicegod/integration_*_test.go` is a regression test for
one of these flaws.

---

## 5. Behavioural changes visible to operators (none on the SSIP wire)

The only operator-visible change is good news: a per-engine crash now
degrades to "that engine unavailable" instead of taking down the server
(SPEC_V2 §6). A SPEAK routed to a dead engine is a post-admission failure:
binary framing gets the new id-carrying `503-<id>` / `503 ERR ENGINE_DEAD`
(the one additive v2 SSIP code, see SPEC_V2 §1.6 and §1.6's wire-band
justification) rather than `502 ERR INTERNAL`; text sessions get the terminal
`703 CANCELED` event, so stock libspeechd clients stay in sync — the FROZEN
wire is preserved.

---

## 6. Cross-references

| Topic | File |
|---|---|
| Architecture rationale | `docs/ARCHITECTURE_V2.md` |
| Wire + lifecycle spec | `docs/SPEC_V2.md` |
| Operator config schema | `docs/CONFIG.md` |
| Deployment guide | `docs/DEPLOYMENT.md` |
| Engine reference (per-engine view) | `docs/ENGINES.md` |
| Sample config | `configs/voicego.toml.example` |
| systemd unit | `contrib/systemd/voicegod.service` |
