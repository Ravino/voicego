# Model execution and audio-pipeline acceleration assessment (post-v2.8.4)

- **Date:** 2026-12-25
- **Tree:** `68cfd25` (main, after v2.8.4), read-only analysis; no repo source changed
- **Scope:** synthesis latency / CPU / startup in Piper + ONNX Runtime,
  eSpeak NG / RHVoice, audio output startup, and engine plugin boot — not the
  hand-written Go DSP (already assessed in
  `docs/reports/2026-12-25-perfengineer-cpu-acceleration-research.md`).
- **Host / conditions:** Intel Core Ultra 9 285H, 16 logical CPUs, Linux
  7.3.4+deb13-amd64, `scaling_governor=powersave`, 30 GiB RAM (11 GiB
  available, `/proc/pressure/memory` `some avg300=1.68` at start). The host is
  **heavily shared**: load average rose from ~8 at start to 13–19 during the
  ORT runs (`gorca`/other sessions). Every comparison below is paired or
  interleaved on the same run; absolute numbers are not release-quality and
  must be confirmed on the owner's idle i7-1355U. No live audio device,
  production daemon or session service was touched. Toolchain for the one Go
  test was the cached Go 1.26.12 module (`.toolchain/go` absent; see prior
  report's toolchain note). Python measurements used the existing isolated
  spike venv (`/tmp/vg/piper-stream-spike/venv`, ORT 1.24.4).

## 0. TL;DR

The cheap, real wins are not in ONNX Runtime knobs. They are (1) eSpeak NG
`SetVoiceByName` being called on every piper-streaming utterance (~1.9 ms, vs
~8 µs actual phonemization), (2) the 2.5 s piper-streaming hybrid threshold
keeping common 1–2.5 s utterances on non-streaming whole-decode, (3) the 1 ms
ring-buffer consumer poll adding ~0.4–0.5 ms to espeak-ng first chunk, and
(4) lazy piper-streaming startup/prewarm gaps. ORT IOBinding/buffer reuse,
thread changes, int8/fp16 models, pre-optimized ORT graphs, phonemization
caching and buflen changes are noise or regressions on this stack.

## 1. Ranked options

| # | Option | Expected gain | Effort | Risk | Verdict |
|---|---|---|---|---|---|
| 1 | Cache eSpeak voice state in `piper-streaming`; skip `espeak_SetVoiceByName` when voice+dataDir unchanged | ~1.7–2.5 ms per utterance on repeated ru voice; ~7–9 % of short first-chunk (short0.5 e2e 22.9 ms); outputs verified identical | ~0.5 d | Low; process-global eSpeak state, reset on re-init | **Do** |
| 2 | Lower `piper-streaming` hybrid threshold 2.5 s → ~0.8–1.0 s | ~10–16 ms first-PCM on 1–2.5 s utterances (qualification 1.4 s phrase: 37.3 → 20.7 ms); bounded CPU rise (1.01–1.10× qualification, 1.20–1.46× spike, conflicting) | ~0.5–1 d + e2e | Medium: CPU/latency trade-off, needs owner listen + clean-host A/B | **Do after A/B** |
| 3 | Cut ring-buffer consumer poll from 1 ms (espeak-ng, espeak, rhvoice) to ~100 µs or event wake | espeak-ng A/B p50 1.20–1.23 → 0.75–0.81 ms, min 1.11 → 0.30–0.52 ms (~0.4–0.5 ms; 35–40 % of first-chunk) | ~0.5 d | Low (slightly more wakeups; prefer adaptive/event) | **Do** |
| 4 | Prewarm/startup gaps: lazy default engine skips sink prewarm; piper-streaming `load=lazy` default; extra preload voices open-only | Avoids ~0.3–1 s first-use spawn/scan/open + ~29–35 ms cold sink open on first speech; ORT first-run ~1.8 ms per extra handle | ~0.5–1 d | Low–medium (memory ~90 MiB/warm voice; eager opt-in) | **Do for default engine** |
| 5 | Cache piper-streaming bundle SHA-256 verification at plugin init | 0.33 s startup removed for 5 installed bundles (82 ms per bundle, warm cache; more on cold disk) — paid on lazy first SPEAK spawn | ~0.5–1 d | Low–medium (integrity semantics/marker invalidation) | **Optional** |
| — | ORT IOBinding/output-buffer reuse | ~0.07 ms per 8.4 ms decoder window (<1 %); copy 1 µs | ~1 d cgo | Medium (dynamic shapes) | **No** |
| — | int8 / fp16 model variants | int8 4–5× **slower** on ORT 1.24.4 CPU EP; fp16 fails to load | — | Quality/regression | **No** |
| — | Phonemization/token-ID cache | Saves ~8 µs (actual phonemize); set-voice is the cost | ~0.5 d | Low | **No** |
| — | ORT thread count / spinning / pre-optimized graph | 4 threads best in noisy sweep; 8 regressed small decoder windows; spinning off slower; pre-optimized reopen no gain | — | — | **No** |
| — | espeak-ng `buflen_ms` change | First callback ~0.08–0.13 ms at buflen 0/10/20/50/100; only callback count changes | — | — | **No** |

## 2. Piper / ONNX Runtime

### 2.1 Current runtime inventory

- `piper-streaming` (`cmd/voicego-engine-piper-streaming/ort.go:184-200`)
  opens two ORT 1.24.4 sessions with `SetIntraOpNumThreads(num_threads)`,
  `SetInterOpNumThreads(1)`, `ORT_ENABLE_ALL`, log severity 3, default CPU
  EP and default allocator/arena. Default `num_threads=4`
  (`config.go:80`); legacy `piper` defaults to 8 (`cmd/voicego-engine-piper/config.go:137`).
- Each encoder/decoder call creates `OrtMemoryInfo` and input `OrtValue`s,
  runs with default output allocation, then copies output into Go memory
  (`ort.go:294,341,477-518`; `runEncoder` mallocs ids/scales). Windowed
  decode copies latent slices per window (`backend_real.go:367-430`).
- Legacy `piper` uses `sherpa-onnx-go-linux` v1.13.2 / same ORT 1.24.4;
  `GenerateWithCallback` copies full audio once more (comment in
  `backend_real.go:125-129`). The streaming plugin exists to remove that
  model limitation; no legacy-path change is recommended beyond using
  `piper-streaming`.

### 2.2 Session options, IOBinding, threads, warmup (measured)

All numbers ms on the shared host, ORT 1.24.4 CPU EP, irina split model,
`/tmp/vg/piper-stream-spike/models/irina`, threads=4 unless noted.

- **Open cost:** encoder 357–492 ms; decoder 6–14 ms (Python; phase0 Go e2e
  measured split load median 510.8 ms = encoder 499.5 + decoder 11.3,
  `2026-12-24-c-cpp-piper-streaming-phase0.md:255`). Session creation is
  dominated by model load/init, not graph optimization (see §2.6).
- **First Run vs warm:** 8 fresh sessions p50: encoder first 8.24 vs second
  run 6.87 (+1.37 ms); decoder first 8.65 vs second 8.19 (+0.46 ms). Total
  ~1.8 ms cold-kernel/arena cost on the first synthesis after open.
- **IOBinding / output reuse:** decoder fixed 44-frame window, regular
  `run` p50 8.428 ms vs preallocated IOBinding p50 8.363 ms (p95 8.727 vs
  8.869) — **0.065 ms, <1 %**. Allocating/copying the 11,264-float output is
  1.06 µs. Encoder binding needs dynamic output shapes; not worth the cgo
  complexity.
- **Threads:** an interleaved sweep under load ~13 gave nt=4 best
  (enc30 22.6 ms, dec36 28.5 ms) vs nt=8 worse (41.8 ms, 47.6 ms); noisy,
  but small decoder windows do not benefit from 8 threads. `session.intra_op.allow_spinning=0`
  was worse in the same noisy run (15.6/16.2 vs 12.3/12.5 ms). No
  evidence to change the streaming default of 4 or the legacy 8; owner
  i7-1355U hybrid 4→8 legacy result (74→56 ms) cannot be assumed to transfer
  to small split-decoder windows.

### 2.3 Quantized / fp16 model variants (upstream availability + measured)

k2-fsa/sherpa-onnx `tts-models` release publishes `-int8` and `-fp16` assets
for **all five curated voices** (e.g. `vits-piper-ru_RU-irina-medium-int8.tar.bz2`,
21.1 MB vs 67.2 MB fp32). Measured irina (downloaded to scratch, ORT 1.24.4,
CPU EP, 4 threads; same scripts):

| Model | Size | Open | short (25 tok) | medium (120 tok) | long (300 tok) |
|---|---:|---:|---:|---:|---:|
| fp32 | 63.1 MB | 0.69 s | 21.6 ms | 54.0 ms | 265 ms |
| int8 | 18.6 MB | 1.44 s | 82.3 ms | 317 ms | 870 ms |
| fp16 | 35.9 MB | **load fails** | — | — | — |

Interleaved 40-token confirmation: fp32 p50 18.8 ms (min 17.3) vs int8
102.4 ms (min 91.3). Quality objective difference (deterministic scales)
was also poor: SNR −2.9 / 2.1 / 6.8 dB and duration drift −512 / +512 / +256
samples for short/medium/long. **Reject**: int8 is ~4–5× slower here and
changes output; fp16 errors at session load. Revisit only if a future ORT
CPU EP or different hardware changes this, with owner ear/length checks.

### 2.4 Warmup / preload

- Supervisor warmup for eager engines sends `Synthesize(Text="warmup")` and
  discards PCM (`internal/plugin/supervisor.go:359-396`), so an eager
  piper-streaming default voice already warms ORT first-run and eSpeak
  init/voice. Lazy engines are not warmed (`supervisor.go:252-254`).
- Plugin `preloadVoices` only opens handles (`piper-streaming/engine.go:124-158`);
  extra `preload_voices` entries do not run a test inference. Warming each
  preloaded handle with one short dummy decode hides ~1.8 ms ORT first-run on
  its first use (eSpeak voice load is still paid per switch since eSpeak has
  one process-global voice; warming does not retain it). Low effort, useful
  for multi-voice preloads; not a large gain.

### 2.5 Hybrid threshold — biggest piper-streaming latency win

`hybridThresholdSeconds = 2.5` (`scheduler.go:25`) routes every utterance
with predicted audio ≤2.5 s to `decodeWhole`
(`backend_real.go:328-337`), i.e. first PCM waits for the entire decoder
call. r5 qualification (`build/piper-streaming-split/*.qualification.json`)
measured the same ~1.4 s "short" phrases both whole and windowed:

| Voice | audio s | whole first-PCM p50 | windowed first-PCM p50 | total ratio |
|---|---:|---:|---:|---:|
| ru_RU-irina-medium | 1.43 | 37.3 ms | 20.7 ms (p95 24.6) | 1.01× |
| en_US-lessac-medium | 1.38 | 43.9 ms | 25.0 ms | 1.01× |
| en_US-amy-low | 1.47 | 30.1 ms | 20.7 ms | 1.10× |
| ru_RU-dmitri-medium | 0.82 | 30.9 ms | 22.0 ms | 1.07× |
| de_DE-thorsten-medium | 1.39 | 42.2 ms | 25.0 ms | 1.09× |

r5 qualification also showed `context_frames_required` 10–11 vs budget 12,
windowed-vs-full deterministic max abs diff ≤2.5e-7 and 0 sample drift for
the short phrase. Lowering the threshold to ~0.8–1.0 s would stream these
1–2.5 s utterances (common in screen-reader sentences), saving ~10–16 ms
first audio, at a CPU cost that the spike measured higher (1.20–1.46× total
RTF for short/medium, `2026-12-24-python-piper-streaming-spike.md:110-143`)
than r5 qualification (1.01–1.10×). The discrepancy must be resolved on a
quiet host before changing the default; also re-check `hybridThresholdSeconds`
unit tests and docs and get owner listening sign-off (deterministic equality
suggests no seams). The 0.6 s/22.9 ms end-to-end short0.5 case is already at
parity windowed vs whole (spike first 17.9 vs 18.3 ms) and should stay whole.

### 2.6 Phonemization / tokenization caching, ORT graph cache

- **Phonemization cache: no.** Direct measurement against the bundled
  patched libespeak-ng (`build/piper-streaming-bundle/lib/libespeak-ng.so.1`)
  showed `espeak_TextToPhonemesWithTerminator` costs p50 **8.4 µs** (max
  88 µs), while `espeak_SetVoiceByName("ru")` costs p50 **1.93 ms** (min
  1.75 ms). A dict cache saves ~0.08 µs on a hit, not the 2.4–2.7 ms phase0
  reported (phase0's phonemize routine included `set_voice`). The real waste
  is `piper-streaming/espeak_real.go:170` calling `vg_espeak_set_voice`
  unconditionally on every utterance (and `espeakEnsureLocked:134-156`
  re-initialising whenever the bundle path changes). Repeated
  `SetVoiceByName("ru")` output was verified identical ("Привет, друг."
  clauses equal), and the espeak-ng plugin already caches its last loaded
  voice (`cmd/voicego-engine-espeak-ng/engine.go:911-980`). Cache last
  voice+dataDir in `espeakGlobal` and call `vg_espeak_set_voice` only on a
  change; reset cache on re-init. Also all five bundle `espeak-ng-data`
  trees are byte-identical (combined hash `1d793719415439e8`); switching
  bundles currently terminates+re-initialises eSpeak (init 1.36 ms), another
  small avoidable cost if a safe shared-data-dir key is added.
- **Pre-optimized ORT `.ort` graph: no.** Saving/reopening ORT-optimized
  encoder/decoder: encoder reopen 365–432 ms vs baseline 399–492 ms (noise);
  decoder 6.4–9.6 vs 9.6–14.4 ms; runs were no faster (noise). Startup is
  model weight load/init, not graph optimization.

## 3. eSpeak NG / RHVoice / classic espeak

### 3.1 Native first-callback and buflen (measured)

C harness against system libespeak-ng 1.52.0, synchronous output, en-us text
`the quick brown fox jumps over the lazy dog` (5 reps):

- First callback ~0.085–0.104 ms (first run 0.184 ms); total ~1.38–1.43 ms
  (54 callbacks, 57,650 samples for en-us; ru "Привет, друг." total 0.38 ms,
  19 callbacks). `buflen_ms` 0/10/20/50/100 did not move first-callback
  latency; larger buffers only reduced callback count (100 ms → 27 calls).
  Keep `buflen_ms = 0`.
- Go plugin `TestReal_FirstChunkTiming_PerRun` on this host: 1.20–1.78 ms
  first-chunk (owner i7-1355U ~1.6 ms average in `docs/ENGINES.md:86,653`).
  The gap from native ~0.09 ms is dominated by the consumer loop's
  `time.After(consumerPoll)` with `consumerPoll = 1 ms`
  (`cmd/voicego-engine-espeak-ng/engine.go:33,631`; same constant in
  `cmd/voicego-engine-espeak/engine.go:33,489` and
  `cmd/voicego-engine-rhvoice/engine.go:40,500`).

### 3.2 Consumer poll A/B (Go overlay, no repo edits)

Using `go test -overlay` replacing only `consumerPoll` 1 ms → 100 µs,
`TestReal_FirstChunkTiming_PerRun` `-count=10` (50 runs per arm, two
alternating pairs; shared host):

| Arm | min | p50 | p90 | p99 |
|---|---:|---:|---:|---:|
| baseline 1 ms (pair A) | 1.113 | 1.200 | 1.251 | 1.312 |
| 100 µs (pair A) | 0.518 | 0.807 | 1.179 | 1.234 |
| baseline 1 ms (pair B) | 1.161 | 1.231 | 1.454 | 1.632 |
| 100 µs (pair B) | 0.300 | 0.750 | 0.938 | 1.664 |

Clear ~0.4–0.5 ms median reduction (~35–40 % of espeak-ng first-chunk) with
a noisier p99 on the second pair. A 100 µs constant poll is the minimal
change; an eventfd/condvar wake from the C callback (or adaptive poll, e.g.
100 µs for the first few ms then 1 ms) would cut further toward the native
~0.09 ms without continuous wakeups. Applies identically to RHVoice
(owner steady first-chunk ~5 ms) and classic espeak (~30–34 ms). Classic
espeak also lacks the espeak-ng last-voice cache; adding the same skip would
save its per-utterance `SetVoiceByName` (unmeasured for classic lib, low
priority vs its 30 ms baseline).

## 4. Audio pipeline and startup

- **Sink prewarm is wired** (`cmd/voicegod/main.go:126-160,230-330,857-858`;
  config default on, 22050 Hz), but `prewarmEngineFormatFor` needs the
  default engine's cached catalog; a **lazy** default engine has no catalog
  at boot so prewarm is skipped ("default engine format unknown"). All
  current engines advertise mono S16LE (`newfon` too), and stream-configurable
  sinks (ALSA/PipeWire) retune input rates so a 22050 prewarm can serve 16k
  piper / 24k RHVoice chunks (`plugins/output/alsa/apisink.go:158-195`;
  `pipewire/apisink.go:158-196`). No post-v2.8.4 live ALSA/PipeWire prewarm
  measurement exists; prior cold open was 29–35 ms. Recommend: when a lazy
  engine is the default, either prewarm a static mono S16LE handle or make
  piper-streaming drop-in use `load="eager"`.
- **piper-streaming lazy startup cost:** default `load="lazy"`
  (`build_bundle.py:831`, example config) and `docs/ENGINES.md:670-685`
  notes cold load is unmeasured. Lazy engines spawn on first use
  (`internal/plugin/supervisor.go:252-254`); plugin init runs
  `scanModelsPath` and `loadSplitManifest`, which SHA-256 hashes every
  bundle's `encoder.onnx` + `decoder.onnx` (`catalog.go:444-486,646-657`).
  Measured: 60 MB single bundle 82 ms (`sha256sum`), all five r5 bundles
  332 ms real (user 83 ms + sys 67 ms; page-cache warm). Cold disk would be
  worse. For a lazy default piper-streaming first SPEAK this adds to plugin
  spawn + ~0.5 s ORT open. Options: verify on install / cache by
  path+size+mtime+split-manifest hash, or ship eager for default engine.
- **Other plugins:** no comparable model-hash scan (`piper` catalog reads
  only sidecar/tokens; eSpeak/RHVoice catalog from native voice lists).
  Eager supervisor warmup covers RHVoice's ~192 ms cold load and piper's
  ~1.1 s open (`docs/ENGINES.md:645-685`; phase0 log shows legacy piper
  preload `load_dur=416 ms`).
- **Resampler / own DSP:** prior report already found libsamplerate
  ≤0.33 % core and own DSP cold; no new candidate. PipeWire/ALSA open cost
  is device/driver latency, addressed by prewarm rather than code CPU.

## 5. Rejected / noise summary

1. ORT IOBinding/output reuse, per-call `CreateCpuMemoryInfo`, cgo malloc,
   Go `copyOut`: measured or bounded ≤0.1 ms per utterance (<1 % of decoder
   window; copy ~1 µs). Not worth.
2. int8/fp16 upstream assets: 4–5× slower and quality drift / load failure.
3. Phonemization/token cache: actual phonemize ~8 µs; set-voice caching is
   the right fix.
4. Thread count/spinning changes: no clean win; 4 default is defensible;
   owner-hardware sweep needed if revisited.
5. espeak-ng `buflen_ms`: first callback unchanged.
6. ORT pre-optimized model format: no load or run gain measured.
7. Streaming first-window size 32→16/24: spike showed ≤1–3 ms first-window
   gain with more windows/context risk; not justified without clean-host
   e2e and seam checks.
8. `soxr`/SIMD/PGO: covered by prior report; still no.

## 6. Recommendation

Ship in this order (each behind its own A/B + `/gate`):

1. **piper-streaming eSpeak voice-state cache** (~0.5 d, low risk): skip
   `SetVoiceByName` when voice+dataDir unchanged; reset on re-init. Verify
   parity corpus + `..` sanitizer regression and e2e first701 drop (~2 ms).
2. **Ring-buffer poll reduction** in espeak-ng/classic espeak/RHVoice
   (~0.5 d, low risk): 100 µs adaptive poll or event wake; verify
   `TestReal_FirstChunkTiming_PerRun` and CPU wakeups; targets the default
   engine's ≤30 ms synth-start p99 headroom.
3. **Hybrid threshold tuning** for piper-streaming (~0.5–1 d): run a
   quiet-host A/B of threshold ~0.8–1.0 s vs 2.5 s on the e2e/qualification
   harness; adopt only if first-PCM gain holds and CPU stays acceptable;
   update qualification docs/tests and get owner listen sign-off.
4. **Startup/prewarm paper cuts** (~0.5–1 d): recommend `load="eager"` when
   piper-streaming is the default engine (or let sink prewarm proceed for
   known mono S16LE lazy defaults); warm extra preload voices with one dummy
   decode; optionally cache bundle SHA-256 verification.
5. Reject the rejected list; leave ORT session options/threads as-is.

## 7. Open questions

- r5 qualification (total ratio 1.01–1.10× for short) vs spike
  (1.20–1.46× for short/medium) disagree; needs a quiet-host paired rerun
  before lowering the threshold.
- Owner i7-1355U numbers may differ for eSpeak `SetVoiceByName` (ru
  dictionary load) and for streaming `num_threads=4` vs 8; measure directly.
- Post-v2.8.4 live ALSA/PipeWire prewarm has not been measured; lazy default
  engine skip should be confirmed in the user's actual config.
- Event-wake vs 100 µs poll for ring-buffer consumers: eventfd is likely
  better p99, but needs C/Go plumbing and a race/cancel test; 100 µs is the
  minimal safe step.
- Qualification of int8/fp16 only tested irina on this host; result is
  clear enough on ORT 1.24.4 CPU EP to reject without wider testing.

## 8. Reproduction commands / artifacts

Scratch directory: `/tmp/user/1000/voicego-test/modelaccel/` (scripts
separate from downloaded model data; Python run with `-I`).

```sh
# ORT session options / threads / IOBinding / warmup
/tmp/vg/piper-stream-spike/venv/bin/python -I /tmp/user/1000/voicego-test/modelaccel/bench_ort.py
/tmp/vg/piper-stream-spike/venv/bin/python -I /tmp/user/1000/voicego-test/modelaccel/bench_ort2.py
/tmp/vg/piper-stream-spike/venv/bin/python -I /tmp/user/1000/voicego-test/modelaccel/bench_iobind.py

# int8/fp16 (downloaded from k2-fsa/sherpa-onnx tts-models release into dl/)
/tmp/vg/piper-stream-spike/venv/bin/python -I /tmp/user/1000/voicego-test/modelaccel/bench_quant.py
# outputs: ort_bench.json, ort_bench2.json, iobind.json, quant_bench.json, open_bench.json

# eSpeak set_voice / phonemize and native callback
LD_LIBRARY_PATH=/www/voicego/build/piper-streaming-bundle/lib \
  /tmp/vg/piper-stream-spike/venv/bin/python -I /tmp/user/1000/voicego-test/modelaccel/bench_espeak.py
# espeak_cb_bench: gcc -O2 espeak_cb_bench.c -lespeak-ng -o espeak_cb_bench && ./espeak_cb_bench

# Startup hash cost
time sha256sum build/piper-streaming-split/r5/*/encoder.onnx build/piper-streaming-split/r5/*/decoder.onnx

# espeak-ng poll A/B via go overlay (no repo edits)
TC=/www/voicego/.toolchain/gopath/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.linux-amd64
export GOROOT=$TC GOPATH=/www/voicego/.toolchain/gopath GOCACHE=/www/voicego/.toolchain/gocache GOTOOLCHAIN=local PATH=$TC/bin:$PATH
go test -overlay /tmp/user/1000/voicego-test/modelaccel/overlay/overlay_base.json \
  -count=10 -tags espeak_ng_real -run 'TestReal_FirstChunkTiming_PerRun' -v ./cmd/voicego-engine-espeak-ng
go test -overlay /tmp/user/1000/voicego-test/modelaccel/overlay/overlay_100us.json \
  -count=10 -tags espeak_ng_real -run 'TestReal_FirstChunkTiming_PerRun' -v ./cmd/voicego-engine-espeak-ng
```

Raw measurement logs: `/tmp/user/1000/voicego-test/modelaccel/*.json`,
`overlay/out_*.log`, `tts-models-rel.json` (release asset listing).
Existing evidence used: `docs/reports/2026-12-24-c-cpp-piper-streaming-phase0.md`,
`docs/reports/2026-12-24-python-piper-streaming-spike.md`,
`build/piper-streaming-split/*.qualification.json`,
`docs/reports/2026-12-19-perfengineer-live-observation.md`,
`docs/reports/2026-12-25-perfengineer-cpu-acceleration-research.md`.
