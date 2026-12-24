# Piper streaming plugin — Phase 0 de-risking report

Date: 2026-12-24
Scope: Phase 0 of `docs/reports/2026-12-24-architect-piper-streaming-plugin.md` §5.1.
Only de-risking measurements were performed; no product source was changed and
nothing was committed. Scratch work and scripts live under
`/tmp/vg/piper-stream-phase0/` (scripts separate from model data, Python run
with `-I`).

Git HEAD: `8c01a57b9397abcaa83d99718b713bc57a1f0757`.

## Verdicts

| Goal | Verdict | Key result |
|---|---|---|
| 1. Phonemizer parity | PASS with a small pinned-lib backport | Direct eSpeak NG + sherpa-compatible join rule matches existing `piper` on **43/43** corpus records (0 missing IDs); pinned stage/arm64 eSpeak NG needs `espeak_TextToPhonemesWithTerminator` backported |
| 2. End-to-end first-PCM baseline | PASS | Isolated daemon first `701 BEGIN` p50 **22.9 / 34.9 / 86.0 / 236.2 ms** for short0.5 / short1 / medium4 / long10; **+2.1–5.4 ms** over spike engine baseline, consistent with ~2.4–2.7 ms phonemize + ~0–1 ms daemon path |
| 3. arm64 feasibility | PASS for native arm64 build; cross-build not attempted | ORT 1.24.4 aarch64 libs and arm64 eSpeak NG asset are obtainable and qemu-user smoke runs; repo container build explicitly rejects cross-arch/qemu so a native arm64 builder/smoke runner is required; eSpeak arm64 needs the same symbol backport |
| 4. ORT split memory/startup | PASS | Split encoder+decoder load time is not worse than full graph and adds ~0.3–0.8 MiB RSS; encoder dominates memory (~74 MiB over Python base), decoder ~14–15 MiB |

Recommendation: proceed to Phase 1 with direct ORT C API and a bundled,
**backport-patched** eSpeak NG 1.52.0, sanitize trailing `..`, and serialize
eSpeak state with a process-wide mutex. Do not vendor piper-phonemize unless
the small eSpeak public-wrapper backport is rejected. Schedule arm64 build/smoke
on a native arm64 runner (or approve a separate qemu cross-build path) before
publishing arm64 assets.

## Host conditions

The host was shared and load was not idle: before the e2e batch load average
was 6.02 / 4.96 / 4.56 on 16 cores, available RAM 13.2 GB of 31.6 GB with
14.6 GB swap in use; `/proc/pressure/memory` some avg10=1.63, avg60=1.72,
avg300=0.55. After the batch available RAM was 12.2 GB, memory pressure some
avg10=4.78, cpu some avg10=8.97. No audio daemon, production `voicegod`, or
by-name signal was touched; only the process group started for this test was
terminated (`kill -TERM -- -574185`). All timings below should be read with
that host noise in mind.

## Goal 1 — phonemizer parity

### How existing `piper` phonemizes

`cmd/voicego-engine-piper` uses sherpa-onnx `v1.13.2` (`OfflineTts`,
`GenerateWithCallback`), with `NoiseScale=0.667`, `NoiseScaleW=0.8`,
`LengthScale=1.0`, `MaxNumSentences=1`; the voice config comes from model
metadata (`espeak.voice` / language) and `tokens.txt` matches the sidecar
`phoneme_id_map`. Sherpa exposes no phoneme-ID or phonemizer symbol API, so
parity was measured by a scratch fake ONNX model
(`/tmp/vg/piper-stream-phase0/scripts/make_fake_model.py`) whose output echoes
its integer phoneme `input` as float samples. Running the existing sherpa
callback extracts the exact token-ID stream sent to the model.

### Result

Corpus: 43 records from four catalog voices — `ru_RU-irina-medium`,
`ru_RU-dmitri-medium`, `en_US-lessac-medium`, `de_DE-thorsten-medium` — the
phase-0 texts plus punctuation, digits, abbreviations, time, accents and
ellipsis variants. Drivers and raw outputs:

- `/tmp/vg/piper-stream-phase0/scripts/espeak_direct.py` (`phonemize_sherpa` rule)
- `/tmp/vg/piper-stream-phase0/scripts/parity.py` and `results/parity.json`
- `/tmp/vg/piper-stream-phase0/scripts/parity_sherpa_rule.py`,
  `results/parity_sherpa_rule.{json,log,out}`
- System direct lib: `/usr/lib/x86_64-linux-gnu/libespeak-ng.so.1` (1.52.0)

Summary from `results/parity_sherpa_rule.json`:

- bundled sherpa vs module-cache sherpa: **43/43** identical
- direct eSpeak NG with sherpa-compatible join rule vs existing sherpa:
  **43/43** identical, **0** missing phonemes
- direct with naive piper join rule vs existing sherpa: **37/43**;
  the 6 failures are empty-terminator ellipsis clauses where an extra space is
  appended (piper_tts/naive rule adds a space after every non-EOS clause;
  sherpa only adds it when the terminator is non-empty)
- direct sentences vs `piper_tts` wheel sentences: **32/43**; mismatches come
  from the wheel's embedded eSpeak NG 1.52.0.1 producing extra `ʲ` in some
  English/German contexts, while the existing sherpa/direct system eSpeak NG
  1.52.0 paths agree 43/43.

The exact token format to match existing `piper` is:
`[BOS=1, phoneme_id, PAD=0, ..., EOS=2]` with **no PAD after BOS**.
`piper_tts` 1.9.2 inserts a PAD after BOS (one extra token), so a direct
binding must follow the sherpa layout, not blindly copy piper_tts.

### Pinned eSpeak NG library gap

The project-pinned stage lib `/tmp/vg/espeak-ng-stage/lib/libespeak-ng.so.1`
(source at commit `4870adfa25b1a32b4361592f1be8a40337c58d6c`) and the arm64
release asset both export only `espeak_TextToPhonemes`, not
`espeak_TextToPhonemesWithTerminator`. The source has the internal
`TranslateClauseWithTerminator` at
`src/libespeak-ng/translate.c:923-924` but no public wrapper or header
declaration. System Debian `speak_lib.h:547` declares the public function.

Required fix: backport the small public wrapper and declaration into the
pinned eSpeak source, then rebuild/bundle it for amd64 and arm64. Without it,
the terminator-aware join rule needed for 43/43 parity cannot be implemented
directly on the pinned library. This is a small, isolated C change; if it is
not acceptable, the fallback is vendoring piper-phonemize (still GPL, larger
dependency and license/update surface).

### `..` state leak and thread safety

Reproduced on the existing sherpa path, the direct system library, and the
`piper_tts` wheel: with the `en-us` voice, an utterance exactly ending in
`..` with no trailing whitespace leaves state that adds a one-time prefix
`dˈɑːt ` (`dot `) to the next phonemization call in the same process. Example
`Hello..` then `Hi.`:

- direct system lib: `Hi.` phoneme length 11 (`dˈɑːt hˈaɪ.`), clean length 5
- fake sherpa probe: second call 24 token IDs vs clean 12
  (`results/leak_sherpa_first.json`, `leak_sherpa_second.txt`)
- `piper_tts` wheel and direct ru/de controls: see `results/leak_*.json`

Trigger conditions tested: exact suffix `..` without trailing whitespace in
English; `...`, `....`, `!!`, `??`, `,,`, `::`, `;;`, `Hello. .`,
`Hello..x`, `Hello.. Friend.`, and ru/de voices did not leak. Any trailing
whitespace (space, tab, newline, CRLF, NBSP) prevents the leak; trailing space
gave 0 differences across 39 corpus cases in all languages. Existing
`cmd/voicego-engine-piper/sanitize.go` does not fix repeated dots or trailing
whitespace.

Recommended sanitizer rule before phonemization: if the final text ends in
`..` (or otherwise ensure a trailing space/terminator at the boundary), append
a single space. Add regression tests for `..` followed by multilingual
back-to-back calls.

Concurrency: direct ctypes eSpeak with 8 threads × 200 calls and no lock
crashed with SIGSEGV (rc 139); with a Python `threading.Lock` around the
phonemize/set-voice sequence it completed 1600 calls with 0 errors
(`results/race_direct_lock.json`). A process-wide mutex is mandatory around
shared eSpeak state (`espeak_SetVoiceByName` + phonemize + data-dir init);
the mutex prevents crashes but does not fix the sequential `..` state leak.

Direct phonemize timing after warmup (n=50, ru irina): p50/p95
2.47/2.90 ms short0.5, 2.39/2.66 ms short1, 2.72/3.13 ms medium4,
2.47/2.92 ms long10 (`results/phonemize_direct_timing.json`).

## Goal 2 — end-to-end first-PCM baseline

Setup followed `/live-test`: isolated binaries under
`/tmp/vg/piper-stream-phase0/build/`, runtime under
`/run/user/1000/vgt/psp0/`, own socket/pid, `null` sink, started through
`scripts/start_test_daemon.sh`; guard verified fresh daemon pid 574185
(source md5 `582680a5c9b65866a06d2e86c801d363`) and plugin pid 574197
(md5 `94c488885b263dbbfd8fa4bbf513f3b9`). Config: `num_threads=4`,
`max_num_sentences=1`, `preload_voices=["ru_RU-irina-medium"]`,
`VOICEGO_TRACE_FIRSTCHUNK=1`. The daemon/plugin were stopped via their own
process group after the batch; shutdown metrics are in
`results/e2e/shutdown_metrics.txt` (91 accepted/completed, 0 failed, 0 engine
restarts, 0 underruns, shutdown 98.746 ms).

Model directory had to be a real copy (e.g. `models-e2e/irina/` with real
`espeak-ng-data/` and `.onnx`); catalog discovery skips symlinked entries.
The isolated config is under `/tmp/vg/piper-stream-phase0/e2e/`, with the
launcher `e2e/launch-voicegod.sh`, and raw client/trace data under
`results/e2e/`.

### Daemon-level first audio (SSIP send → client receives `701 BEGIN`)

Client `/tmp/vg/piper-stream-phase0/scripts/ssip_first701.py` measures from
just before sending `text\r\n.\r\n` to receiving `701 BEGIN`; p50 is the
linear median, p95 is nearest-rank in parentheses.

| Utterance | n | p50 ms | p95 ms | min / max ms |
|---|---:|---:|---:|---:|
| Ru short0.5 `Привет.` | 30 | 22.93 | 28.03 (28.95) | 21.47 / 30.43 |
| Ru short1 `Привет, друг.` | 30 | 34.86 | 38.10 (38.67) | 32.34 / 39.62 |
| Ru medium4 | 20 | 86.00 | 89.13 (89.09) | 81.92 / 89.96 |
| Ru long10 | 10 | 236.16 | 255.28 (256.00) | 233.18 / 256.00 |

Plugin trace (`results/e2e/voicegod.log`, batch requests ids ≥ 3):

| Utterance | trace first_write p50/p95 ms | generate first-PCM p50/p95 ms | client-first701 p50 − plugin first_write p50 |
|---|---:|---:|---:|
| short0.5 | 22.07 / 27.61 | 21.87 / 27.06 | +0.86 ms |
| short1 | 33.90 / 37.17 | 33.63 / 36.92 | +0.96 ms |
| medium4 | 85.93 / 88.50 | 84.73 / 87.93 | +0.07 ms |
| long10 | 236.46 / 256.13 | 234.65 / 254.00 | −0.30 ms |

`generate_start` to first callback includes sherpa phonemize and the whole
single-graph synthesis; `first_pcm_callback` for long10 delivers the entire
sentence chunk in one callback (841448 bytes), confirming existing piper
delivers per-sentence audio rather than true intra-sentence streaming. The
daemon/RPC/socket path adds roughly 0–1 ms.

### Gap vs spike baseline

Spike baseline (`docs/reports/2026-12-24-python-piper-streaming-spike.md`)
excludes phonemization and uses Python full-graph ORT at `num_threads=4`.
Comparing client first701 against irina baseline p50:

| Utterance | e2e first701 p50 | spike baseline p50 | gap |
|---|---:|---:|---:|
| short0.5 | 22.93 | 18.3 | +4.63 ms (+25.3%) |
| short1 | 34.86 | 30.6 | +4.26 ms (+13.9%) |
| medium4 | 86.00 | 83.9 | +2.10 ms (+2.5%) |
| long10 | 236.16 | 230.8 | +5.36 ms (+2.3%) |

The gap is of the same magnitude as measured direct phonemization (p50
2.4–2.7 ms) plus ~0–1 ms daemon/plugin path. The medium anomaly (2.1 ms
versus 2.7 ms phonemize) is within the noisy host/run differences; the plugin
warned that 4 threads underutilise the 16-core host (recommended 8). These
numbers characterise the existing single-graph `piper` daemon baseline, not
a split-streaming plugin.

## Goal 3 — arm64 feasibility

Checked without modifying repo build scripts:

- ORT 1.24.4 Linux aarch64 C libraries exist in the local module cache at
  `.toolchain/gopath/pkg/mod/github.com/k2-fsa/sherpa-onnx-go-linux@v1.13.2/lib/aarch64-unknown-linux-gnu/`
  (`libonnxruntime.so` 32,116,504 B, `VERS_1.24.4`,
  `libonnxruntime.so.1.24.4`; `libsherpa-onnx-c-api.so`, cxx API present).
  The cached arm64 piper release asset
  `/tmp/vg/dl/assets/piper-1.1.0-linux-arm64.tar.gz` also bundles an ARM64
  ORT `libonnxruntime.so` (manifest sha256
  `6d3f1cb9f2af95fff05280217532103fcd977613bde24a51d952c4039636ee1e`,
  size 32,180,992); `cmd/voicego-engine-piper/build_bundle.py --arch arm64`
  already maps to `aarch64-unknown-linux-gnu`.
- arm64 eSpeak NG is already built in
  `/tmp/vg/dl/assets/espeak-ng-1.0.0-linux-arm64.tar.gz` (lib 1.52.0), and
  `contrib/build/builder-images.lock` has an arm64 Debian 11 builder entry
  (Go 1.26.12 arm64, glibc 2.31). However, that arm64 lib exports only
  `espeak_TextToPhonemes`, not `espeak_TextToPhonemesWithTerminator`, so it
  needs the same backport/rebuild as amd64.
- Existing automated path is native-arch only:
  `scripts/build_native_bundles_container.sh:178` rejects `--arch` differing
  from Docker daemon architecture. Docker daemon here is amd64, and only
  amd64 builder/smoke images are cached locally, despite buildx/qemu-user
  availability (`/proc/sys/fs/binfmt_misc/qemu-aarch64`, qemu 10.0.13,
  aarch64 cross gcc/sysroot present).
- qemu-user smoke of released arm64 assets works: `qemu-aarch64-static -L
  /usr/aarch64-linux-gnu .../arm64-smoke/voicego-engine-piper --help` exits 0
  (only ORT `Unknown CPU vendor` warning) and loads ORT; a no-config run hits
  the expected `models_path not set` error. `arm64-smoke-espeak` likewise
  runs `--help` rc 0. This is correctness smoke only, not a latency measurement.

What is needed: a native arm64 Docker host/runner using the existing builder
and smoke matrix to build the patched eSpeak NG + piper-streaming bundle and
run smoke synthesis; alternatively an approved extension to
`build_native_bundles_container.sh` for explicit qemu cross-building (not
currently supported, medium reproducibility risk). Given the existing arm64
release pipeline/assets and working qemu smoke, risk is low–medium, with
scheduling of an arm64 runner the practical dependency.

## Goal 4 — ORT split memory/startup

Measured with `/tmp/vg/piper-stream-phase0/scripts/ort_mem.py` through the
spike venv Python `-I`, using spike split models
`/tmp/vg/piper-stream-spike/models/{irina,lessac}/`; raw samples in
`results/ort_mem.jsonl`. RSS includes ~35 MiB Python/runtime base; medians are
over repeated runs on the noisy host.

| Model / mode | load median ms | VmRSS median MiB |
|---|---:|---:|
| irina full | 550.5 | 119.2 |
| irina split (enc+dec) | 510.8 (enc 499.5 + dec 11.3) | 119.5 |
| irina encoder only | 479.9 | 109.8 |
| irina decoder only | 18.3 | 49.9 |
| lessac full | 786.1 | 120.2 |
| lessac split (enc+dec) | 649.6 (enc 637.1 + dec 12.5) | 121.0 |
| lessac encoder only | 783.2 | 111.6 |
| lessac decoder only | 21.8 | 50.0 |

Split load is not slower than full-graph load in these runs (irina 510.8 vs
550.5 ms; lessac 649.6 vs 786.1 ms, noisy), peak virtual memory is comparable
(~841–844 MB), and steady RSS delta versus full graph is +0.3 MiB (irina) /
+0.8 MiB (lessac). The encoder session accounts for roughly 74 MiB over the
Python base and the decoder roughly 14–15 MiB; loading both sessions is
feasible for preload defaults and memory budgeting.

## Recommendation and residual risks

1. **Proceed to Phase 1** with direct ORT C API (ORT 1.24.4) and bundled
   direct eSpeak NG 1.52.0. Backport the public
   `espeak_TextToPhonemesWithTerminator` wrapper into the pinned eSpeak source
   and use the sherpa-compatible join rule; keep piper-phonemize vendoring as
   fallback only if the backport is rejected.
2. **Sanitizer + mutex are must-fix design inputs:** append a trailing space
   for text ending in `..` (and test multilingual back-to-back calls); hold one
   process-wide mutex around eSpeak voice selection/phonemization/data init.
3. **Baseline expectations:** short e2e first701 is ~23 ms for `Привет.` and
   ~236 ms for the 10-second utterance on this host, with daemon overhead
   ~0–1 ms and phonemizer ~2.5 ms. Split streaming must be measured against
   the existing piper baseline in the same harness, not against spike numbers
   alone.
4. **arm64:** plan for native arm64 builder/smoke capacity before publishing
   arm64; do not assume the current container script can cross-build. Rebuild
   patched eSpeak NG on arm64 and verify via qemu smoke on amd64 if needed.
5. **Unverified:** direct cgo/Go ORT binding latency (this baseline used the
   existing sherpa Go plugin and Python ORT measurements), arm64 wall-clock
   latency/RTF, and realtime/JACK behaviour are Phase 1 work. The host was
   under load (~6) and memory pressure; rerun latency gates on an idle host.
