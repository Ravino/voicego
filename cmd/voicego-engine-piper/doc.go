// Command voicego-engine-piper is the standalone, out-of-process Piper / VITS
// engine plugin for voicego v2 (SPEC_V2 §4, §8). It is a hashicorp/go-plugin
// gRPC EngineService server built on pkg/sdk/engine, spoken to by voicegod over
// the frozen engine.proto contract. It is the FOURTH and LAST real engine on
// the v2 architecture, closing the engine fleet (espeak-ng / espeak / rhvoice /
// piper) before voicego moves on to config/tests/docs/listening work.
//
// POSITIONING — Piper is the QUALITY TIER.
// piper is NOT the latency default. The §13 latency-tier carve-out is:
//
//   - espeak-ng remains the latency default for Orca (1.6 ms steady-state
//     first-chunk on Debian 13). Use it for screenreader keypress paths.
//   - piper / VITS first-chunk steady-state on this host is ~56 ms at
//     NumThreads=8 (round-2 default; was ~74 ms at NT=4 on
//     /tmp/sherpapiper/vits-piper-en_US-amy-low).
//     That is OUTSIDE the §13 ≤50 ms p99 budget by design — VITS inference is
//     not a 1.6 ms problem. piper exists for "I want it to sound human", not
//     "I am racing Orca's keypress". Document loaded / Listen-to-an-article /
//     announcements that can wait 70 ms are the appropriate consumer.
//
// PER-SENTENCE STREAMING — a model limit, NOT a v2 plugin limit.
// sherpa-onnx's OfflineTts.GenerateWithCallback fires the per-segment callback
// ONCE PER SENTENCE (with MaxNumSentences=1 the sentence boundary is the
// natural callback boundary; a single-sentence utterance therefore produces
// exactly one callback at end-of-inference). The plugin streams as fast as the
// model emits sentences — no sub-sentence cuts are possible with the current
// sherpa-onnx surface. Multi-sentence text DOES stream per-sentence (proven by
// TestReal_LongText_PerSentenceStreaming asserting ≥2 callbacks for a
// multi-sentence paragraph). Short utterances are one chunk.
//
// VOICE CATALOGUE — models_path scan.
// sherpa-onnx's OfflineTts does not enumerate voices: each MODEL FILE is a
// voice. The plugin owns a models_path (a directory) and scans it at init for
// Piper-VITS bundles. A bundle is a subdirectory containing
// <voice>.onnx + tokens.txt + espeak-ng-data/, with an optional
// <voice>.onnx.json metadata sidecar. The voice name is the .onnx stem
// (e.g. "en_US-amy-low"); language is read from the .onnx.json language.code
// (normalised "_" → "-", so en_US-amy-low → wire code "en-US"), with a
// best-effort fallback to the leading <lang>_<COUNTRY> prefix of the filename
// when no sidecar is present. The catalogue is built ONCE at init from the
// scan, lock-free + read-only thereafter.
//
// PER-VOICE LAZY MODEL LOAD + LRU + PRELOAD.
// Each voice is a separate OfflineTts handle (model + tokens + espeak-ng-data
// paths). The LRU caps residency (config voice_lru_cap, default 4 — covers a
// typical bilingual screen-reader rotation + variants). Per-load cost is
// ~1.6 s onnxruntime model open on the i7-1355U.
//
// PRELOAD (2026-06-07): the plugin warms a configured list of voices into
// the LRU at init() BEFORE accepting SPEAKs. The shipped default — when
// preload_voices is OMITTED from TOML — picks the first preloadDefaultCount
// catalogue voices in name-sorted order; explicit `preload_voices = [...]`
// names override; `preload_voices = []` disables preload (strictly lazy).
// With preload in place, the first SPEAK against every preloaded voice is
// WARM — no client timeout, no silent first SPEAK on language switch.
//
// COLD-LOAD GRACE: a SPEAK that hits a cold LRU miss synthesises on a
// derived context (context.WithoutCancel + WithTimeout(coldLoadGrace)) so
// the user hears audio even when Orca / the SDK cancelled the SSIP SPEAK
// during the model-load wall-time. Warm SPEAKs honour cmd.ctx unchanged.
//
// SUPERSESSION (round-2): the unconditional grace blocked ALL cancellation
// during cold load, so a user navigating past an entry while the cold-load
// was mid-flight would hear ~2.8 s of stale audio. The engine now stamps
// every Synthesize with a monotonic latestEpoch value; the cold-load emit
// closure aborts with ErrSuperseded when BOTH (cmd.ctx is cancelled) AND
// (engine.latestEpoch != cmd.epoch) — i.e. the caller has moved on AND a
// newer SPEAK is queued to replace this one. Either signal alone keeps the
// cold-load running (lone cancelled-ctx still plays under grace; concurrent
// live-ctx streams all complete).
//
// CROSS-LINK (preload + LRU + low-tier defaults vs voice churn).
// The shipped preload + voice_lru_cap=4 + low-tier-preferred defaults
// minimise voice thrashing — the load that pushed espeak-ng over its
// libespeak voice-switch ceiling on cancel-storms (P1). Lower preload counts,
// smaller dropdowns, and warm-resident bilingual sets reduce the rate of
// open()/close() across engines on the box, which helps espeak-ng and piper
// both survive bursty navigation.
//
// PARAM MAPPING (D-V2-1).
// SSIP wire -100..100 maps as follows:
//
//   - rate → sherpa speed: symmetric linear, wire 0 → 1.0 (model default),
//     +100 → 2.0 (max), -100 → 0.5 (min). Clamps; never errors.
//   - pitch, volume → NOT SUPPORTED. The VITS model bakes timbre; the sherpa-
//     onnx OfflineTts surface has no per-utterance pitch or volume knob. The
//     plugin ACCEPTS the wire values (a no-op for both) and logs a one-time
//     per-process WARN if either is non-zero, so clients (Orca) keep working
//     and the operator sees the limitation in the journal once.
//
// INDEX MARK.
// VITS has no SSML mark support. SupportsIndexMarks=false. The plugin does not
// emit IndexMark events. Plain text and SSML text are synthesised identically.
//
// CONCURRENCY.
// sherpa-onnx's OfflineTts is NOT documented concurrent-safe per handle. The
// engine serialises synthesis through a single serializer goroutine (the proven
// 4.7/4.8/4.9 topology); ReentrantSynthesis=false, SharingMode=SHARED. Unlike
// RHVoice (whose play_speech callback runs on a worker thread, requiring a
// ringbuffer bridge), sherpa's GenerateWithCallback fires its per-segment
// callback SYNCHRONOUSLY on the calling goroutine. The serializer therefore
// drives generate() directly and pushes each segment from inside the callback
// to the SDK Sink — no producer-consumer goroutine pair, no ringbuffer.
// Cancellation is observed inside the callback: ctx.Done() ⇒ return false ⇒
// sherpa unwinds at the next sentence boundary.
//
// HETEROGENEOUS PER-CHUNK RATE (Variant C, continuing the 4.5/4.8 path).
// Each VITS model has its OWN native rate (en_US-amy-low = 16 kHz; en_US-amy-
// medium = 22.05 kHz; varies per voice). sherpa exposes the loaded handle's
// rate via tts.SampleRate(). The plugin stamps EVERY AudioChunk with the
// currently-loaded handle's rate, NOT a hardcoded constant; the dispatcher /
// sink resample stack consumes the per-chunk rate (Variant C). Voices at
// different rates coexist through one sink without engine-side resampling.
//
// CONFIG (VOICEGO_PLUGIN_CONFIG, §4.6).
// Plugin-owned TOML — models_path, default_voice, default_language, num_threads,
// max_num_sentences, voice_lru_cap, provider. voicegod never parses it. See
// config.go for the schema and piper.example.toml for an example.
//
// NumThreads=8 (round-2 default for hybrid CPUs).
// Bumped 4 → 8 in round-2 latency work. On the owner's i7-1355U (hybrid 4P+8E)
// NT=8 measured first-chunk ~56 ms vs ~74 ms at NT=4 — the onnxruntime
// intra-op pool fills every core that can do useful work. Operators with
// other heavy CGo plugins on the same host (RHVoice, JACK SRC) should
// override num_threads downward; NT=4 is the conservative fallback that
// leaves more sink-RT headroom.
//
// INSTALL / BUILD.
//
//	# stub backend (CI / no sherpa-onnx):
//	go build -o voicego-engine-piper ./cmd/voicego-engine-piper
//	# real backend (needs sherpa-onnx-go-linux's bundled .so):
//	go build -tags piper_real -o voicego-engine-piper ./cmd/voicego-engine-piper
//	# install (primary search path, then /usr/local):
//	install -m0755 voicego-engine-piper /usr/libexec/voicego/
//
// HARD INVARIANT (4-engine ldd).
// This plugin links libsherpa-onnx-c-api.so + libonnxruntime.so (both bundled
// inside the sherpa-onnx-go-linux module's lib dir; no system install needed).
// It links NOTHING from libespeak, libespeak-ng, or librhvoice. voicegod's
// main links NO TTS library at all. `make verify-ldd` enforces all four.
//
// CGO justification.
// sherpa-onnx is a C/C++ ONNX runtime wrapper for VITS-family TTS models; no
// pure-Go reimplementation exists. The OfflineTts surface is per-handle
// stateful and the GenerateWithCallback path crosses C → Go for every segment.
// CGO lives ONLY under the piper_real tag; the default build links zero
// sherpa / onnxruntime symbols (verified by the stub backend exercising the
// same backend interface in CI).
package main
