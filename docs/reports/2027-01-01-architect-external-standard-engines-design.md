# External engine repositories for `rhvoice`, `espeak`, `piper`, `piper-streaming` — design

- **Date:** 2027-01-01
- **Author:** architect
- **Status:** Design only (read-only investigation; no code, workflow or source edits; ADR-0024 proposed)
- **Scope:** move the four remaining in-repo standard engines (`rhvoice`, `espeak`,
  `piper`, `piper-streaming`) out of the `voicego` main build pipeline into
  external public `Ravino/voicego-engine-*` repositories following the
  ADR-0021 / `granit` / `newfon` / `kadet` pattern, including their voice-data
  and model pipelines. `espeak-ng` stays the in-repo default engine.
- **Related:** ADR-0017, ADR-0019 (Addenda 1-2), ADR-0020, ADR-0021,
  ADR-0023; `docs/PLUGIN_CATALOG_AUTOMATION.md`, `docs/PLUGIN_DISTRIBUTION.md`;
  prior reports `docs/reports/2026-12-23-architect-engine-runtime-assets.md`,
  `docs/reports/2026-12-24-architect-catalog-publish-independence.md`,
  `docs/reports/2026-12-31-architect-ci-parallel-targeted-design.md`; reference
  external repositories `/www/voicego-engine-{newfon,kadet,zarya,granit,lumen,vesper,largo,tremola}`
  (for example `newfon/docs/INTEGRATION.md`, `kadet/docs/PACKAGING.md`).

## 0. TL;DR

Move each engine to its own public repository `Ravino/voicego-engine-<name>`
with a pinned upstream source, a clean C++ wrapper exposing a C ABI v1
(`include/<cname>_tts.h`, staticlib `lib<cname>_tts.a`), a CLI, golden parity
vectors and its own data/model scan-and-publish workflow (`voicepacks-vN`
releases). The main repository keeps the store: lock pins, thin Go plugins
(`cmd/voicego-engine-<name>`, `*_real` cgo link to the staticlib, schema-2
catalog metadata), the signed `plugin-index-v2.json`, and the protected
`sign-publish` gate. Two additive contract extensions are needed: an engine to
C-identifier mapping for the hyphenated `piper-streaming`, and declared
bundled runtime libraries for the two ONNX-based engines (sherpa-onnx/ORT and
ORT/patched eSpeak NG remain shared libs inside the plugin bundle; static
linking them is rejected). Data releases are immutable `voicepacks-vN`
snapshot tags, consumed by the existing watch plus an extended data-aware
auto-bump; new voices/models stay manual until allowlisted.

## 1. Current state (evidence)

### 1.1 The four engines today

| Engine | Plugin version (`engine.go`) | Native recipe today | Data / model entry + recipe | Native CI job (2027-01-01 run) | Data/test CI | Bundle |
|---|---|---|---|---|---|---|
| `rhvoice` | 1.0.4 | `rhvoice-source-build-v1` (`scripts/build_rhvoice_native.sh`, CMake 1.18.5 source, Debian 11 container) | `rhvoice-data` (`rhvoice-data-build-v1`, 19 archives, 18 `ru` voices + `rhvoice-lang-ru`) | 2.7-2.9 min ×2 arch | in `data-assets core` | libs `libRHVoice.so.5`, `libRHVoice_core.so.10`, libstdc++/libgcc_s under `lib/` |
| `espeak` | 1.0.4 | `espeak-native-source-build-v1` (`scripts/build_espeak_native.sh`, Debian snapshot 1.48.15+dfsg-4) | `espeak-data` (`espeak-classic-data-build-v1`, 1 archive) | 1.7 min ×2 arch | in `data-assets core` | `libespeak.so.1` + closure under `lib/` |
| `piper` | 1.1.1 | `piper-source-build-v1` (Go module `github.com/k2-fsa/sherpa-onnx-go-linux` v1.13.2, `piper_real` cgo import `sherpa`) | `piper-models` (kind `models`, 5 upstream `.tar.bz2` archives, direct `k2-fsa/sherpa-onnx` URLs in metadata) | 1.3-2.0 min ×2 arch | none (models fetched at smoke) | `libsherpa-onnx-c-api.so`, `-cxx-api.so`, `libonnxruntime.so` (25 MB ORT 1.24.4), libstdc++/libgcc_s; bundle 45 MB |
| `piper-streaming` | 1.0.2 | `piper-streaming-source-build-v1` (`scripts/build_piper_streaming_native.sh`: patched eSpeak NG 1.52.0 + ORT 1.24.4 + `piper_streaming_real` cgo in `ort.go`, `espeak_real.go`) | `piper-streaming-models` (`split-streaming-bundle-v1` via `scripts/piper_streaming_models.py` 3261 LOC + `contrib/build/smoke/build_piper_streaming_assets.sh` + qualification evidence) | 2.0-2.5 min ×2 arch | **data 11.3-15.1 min**; piper-streaming tests 3.8-6.2 min | `libespeak-ng.so.1`, `libonnxruntime.so`, closure; bundle 41 MB |

Sources: `plugins/upstreams.lock.json` entries `rhvoice-source`,
`rhvoice-data`, `espeak-native-source`, `espeak-data`, `piper-models`,
`piper-streaming-source`, `piper-streaming-models`;
`scripts/plugin_catalog_metadata.py:505-605,646-655,2364-2458`;
`plugins/build-revisions.json`; measured job durations from
`tmp/publish-pipeline-analysis/jobs-52931146459-latest.json` (publish run
52931146459, head `3fb9a79`, 13 engines). Bundle sizes measured from
`build/piper-bundle` (45 MB) and `build/piper-streaming-bundle` (41 MB) on the
reference host.

Other relevant facts:

- `engine-build.yml:188-208` special-cases `rhvoice|espeak|espeak-ng|piper-streaming`
  (native source resolver), `piper` (copy Go module libs), and the external
  engines (`resolve_plugin_inputs.py engine`). `build_native_bundles_container.sh:581-707`
  has engine-specific source-build branches for `rhvoice`, `espeak`,
  `espeak-ng`, `piper`, `piper-streaming`, and a shared external-engine branch
  (`find_external_engine_dir`, line 702).
- `scripts/plugin_catalog_plan.py:64-114` puts `rhvoice` and `espeak` in the
  `core` data group with `espeak-ng` and `newfon`; `piper-streaming` is its own
  data group; `piper` is special-cased as upstream metadata templates
  (`plugin_catalog_plan.py:751-757`, `build_plugin_catalog.py:1528-1538,1702-1710,3192`).
- `scripts/resolve_plugin_inputs.py:64-78` splits `DATA_ENGINES`,
  `NATIVE_ENGINES`, and `ENGINE_CONTRACTS` (`:81`); `resolve_engine_entry`
  (`:1203`) extracts only header/staticlib/dicts/licenses and calls
  `engine_staticlib_audit.py`. Limits: `ENGINE_MAX_TOTAL_BYTES = 512 MiB`,
  `ENGINE_MAX_MEMBER_BYTES = 256 MiB`, `ENGINE_MAX_FILES = 64` (`:152-157`).
- `scripts/pin_engine_release.py:59-65`, `scripts/engine_staticlib_audit.py:55-80`
  assume single-token engine names (`re.fullmatch(r"[a-z][a-z0-9]*", engine)`),
  so `piper-streaming` cannot be pinned/audited without an explicit C-identifier
  mapping (`piper_streaming_tts`).
- `scripts/plugin_catalog_bump.py` supports only `kind: "engine"` changes
  (`:137-200`), rejects `assets_changed`, bumps only a patch `pluginVersion`, and
  `apply_bump` rejects header/ABI/supported-arch/license changes
  (`:364-374`). Data-asset auto-bump (ADR-0023 design §3.6.2) is deferred.
- Existing external-engine release layout: `lib<name>_tts.a` (top-level or
  `lib/`), `include/<name>_tts.h`, `LICENSE*`/`licenses/`, optional `dicts/`,
  sidecars `.sha256`/`.manifest.json`; CLI and shared library in the tarball
  are ignored by the resolver. See `/www/voicego-engine-newfon/docs/INTEGRATION.md`,
  `/www/voicego-engine-newfon/include/newfon_tts.h`, `/www/voicego-engine-newfon/Cargo.toml`,
  `/www/voicego-engine-newfon/build.rs`, `/www/voicego-engine-kadet/docs/PACKAGING.md`.
- External voice data pattern: lock `kind: "data"` entry `<engine>-voice-packs`
  with `repo`, `ref: voicepacks-v1`, `track_latest: true`,
  `release_tag_pattern: ^voicepacks-v[0-9]+$`, `asset_watch: pinned-only`,
  recipe `<engine>-voice-pack-release-v1`; archives
  `<asset_id>-<asset_version>.tar.gz` + `.sha256`/`.manifest.json` +
  `voicepacks-manifest.json` + `SHA256SUMS`; `pin_voicepack_release.py`
  pins them and `build_engine_voice_assets.py`/`build_<engine>_voice_assets.py`
  `build-catalog` verifies and emits `<engine>-voice-data-manifest.json`, which
  the publish pipeline re-hosts on `plugin-catalog`. Example sizes: Kadet
  `kadet-voice-egor-1.0.0.tar.gz` 52,988 B; Zarya pack 429,117,153 B (largest
  asset proves the <2 GiB GitHub limit is not binding).
- `docs/PLUGIN_CATALOG_AUTOMATION.md:210-324` is the runbook for the existing
  external-engine contract (lock, normalization, pinning, voice data, metadata,
  watch, publish/rollback).

### 1.2 Constraints that shape the design

1. `voicegod` and `voicego` link no TTS library; only engine plugin binaries
   link engine code (`make verify-ldd`). Wrappers live in external repos; the
   plugin binaries remain separate gRPC subprocesses.
2. One signed schema-2 catalog index; immutable versioned catalog assets; only
   the mutable pointer trio changes on publish (ADR-0023 §2.4). Plugin/schema
   contracts and catalog schema must not change ("versioned and additive").
3. Existing installed plugins/data paths and Orca must keep working: engine IDs,
   voice IDs/names, data asset IDs, install paths, runtime requirement IDs,
   config keys, default paths and asset ledger keys stay stable where possible.
4. GitHub public repos: standard `ubuntu-24.04` and `ubuntu-24.04-arm` runners,
   release asset limit 2 GiB/file (1000 assets/release), immutable release tags
   in engine repos (repo-wide immutable releases stay off in `voicego` because
   the catalog release is mutable).
5. The main repo's builder container `contrib/build/Dockerfile.builder-debian11`
   (glibc 2.31) links external staticlibs into plugin bundles; staticlib objects
   built on Ubuntu 24.04 (glibc 2.39) risk newer GLIBC/GLIBCXX symbol references
   (see `/www/voicego-engine-newfon/docs/INTEGRATION.md` §1: the unused `.so` needs GLIBC_2.38).
   External C/C++ engine releases must therefore build in a pinned Debian 11
   container, not on the Ubuntu 24.04 host toolchain.

## 2. Target architecture and additive contract extensions

### 2.1 Store/build split

```
voicego-engine-<name> (public repo)                Ravino/voicego (store + publish)
------------------------------------               ---------------------------------
pinned upstream source + wrapper C++               plugins/upstreams.lock.json
 -> lib<name>_tts.a + include/<name>_tts.h          (kind engine + kind data pins)
 -> CLI, tests, parity vectors                      plugins/build-revisions.json
 -> tag vX.Y.Z release (amd64+arm64 tarballs)       cmd/voicego-engine-<name> thin Go plugin
 -> voicepacks.yml scan upstream data/models           (cgo link staticlib + bundle libs)
 -> voicepacks-vN release (data assets)             schema-2 catalog metadata
 -> optional repository_dispatch                    watch -> eligible auto-bump PR
                                                    CI -> targeted build/smoke/assemble
                                                    protected sign-publish -> plugin-catalog
```

Nothing in the main repository compiles upstream engine source or splits ONNX
models after migration; it only downloads pinned release artifacts, verifies
digests, links the thin Go plugin in the Debian 11 builder container, and
publishes catalog assets.

### 2.2 Common external repository layout

Matches the existing external repos (`newfon`, `kadet`, `zarya`, `granit`):

```
voicego-engine-<name>/
  VERSION
  include/<cname>_tts.h          # C ABI v1; <cname> = engine with '-' -> '_'
  src/                           # wrapper C++17 (or C) implementing the ABI
  upstream/                      # pinned upstream source (tar or subtree) + PROVENANCE.md
  licenses/                      # every upstream license + notices + source offers
  tests/                         # C ABI smoke, golden PCM/event vectors, CLI tests
  configs/                       # example configs, allowlists
  tools/                         # voice/model scan, pack, split, qualify, manifest tools
  scripts/                       # build_ffi.sh, package_release.sh, package_voicepacks.sh, gate.sh
  docs/                          # ABI.md, PACKAGING.md, VOICE_PACKS.md, INTEGRATION.md, PROVENANCE.md
  .github/workflows/ci.yml       # build/test/audit amd64+arm64; scan dry-run
  .github/workflows/release.yml  # push tag vX.Y.Z -> amd64+arm64 engine tarballs
  .github/workflows/voicepacks.yml # schedule + workflow_dispatch -> voicepacks-vN release; optional dispatch to voicego
```

C ABI v1 conventions (identical style to `newfon_tts.h`/`granit_tts.h`):

- `#define <PREFIX>_TTS_ABI_VERSION 1u`, `_ABI_MAJOR 1u`, `_ABI_MINOR 0u`;
  `_abi_version()`, `_version()`, `_last_error()` (thread-local), negative
  error codes `OK=0, ERR_INVALID=-1, ERR_IO=-2, ERR_SYNTH=-3,
  ERR_CANCELLED=-4, ERR_BUSY=-5, ERR_PANIC=-6`.
- Structs begin with `uint32_t struct_size`; `_config_init`, `_params_init`;
  reserved zeros; strings UTF-8 owned by caller; empty/NULL means documented
  default.
- Handles: `_engine_new/_engine_free`, `_stream_new/_stream_free`,
  `_stream_synthesize(stream, text, cb, userdata)`, thread-safe
  `_stream_cancel(stream)`, one-shot `_synthesize`; voice catalog accessors
  (`_voice_count`, `_voice_name`, `_voices_json`).
- PCM callback: `int (*)(const int16_t *samples, size_t count, uint32_t rate,
  void *userdata)`, mono S16LE, borrowed buffer valid only during the callback;
  return 0 to continue, non-zero to cancel. The callback and `_stream_cancel`
  are both honoured mid-utterance (same semantics as current plugins and
  `newfon_tts.h`).
- Index marks (RHVoice): additional optional
  `void (*index_mark)(const char *name, uint64_t sample_offset, void *userdata)`
  in params/config, emitted with the same ordering/offset semantics as the
  current `process_mark`/ringbuffer path.
- Engine handles are immutable/thread-safe for voice enumeration; stream
  concurrency follows the plugin's existing serializer/`Reentrant=false`
  behavior, verified by conformance tests.

Release tarball layout (engine release, per arch):

```
<name>-tts-<ver>-linux-<arch>.tar.gz
  lib<cname>_tts.a                 # combined wrapper + upstream static archive(s)
  include/<cname>_tts.h
  lib/<soname>...                  # ONLY for engines declaring bundled runtime libs
  <name>-tts                       # CLI (ignored by resolver, used by tests/users)
  licenses/...  LICENSE*  VERSION  SHA256SUMS
<name>-tts-<ver>-linux-<arch>.tar.gz.sha256
<name>-tts-<ver>-linux-<arch>.manifest.json   # schema 1: version, tag, platform, archive, sha256, files map
```

### 2.3 Additive main-repo contract extensions

No schema or `voicegod` change. Four additive extensions to the existing
external-engine tooling:

1. **Engine → C identifier map.** `ENGINE_CONTRACTS` entries (and shared
   helpers in `pin_engine_release.py`, `engine_staticlib_audit.py`,
   `resolve_plugin_inputs.py`, `build_native_bundles_container.sh`,
   `build_bundle.py`) gain explicit `c_name` plus existing `header`,
   `staticlib_candidates`, `licenses`. For `piper-streaming`:
   `c_name: "piper_streaming"`, header `include/piper_streaming_tts.h`,
   staticlib `libpiper_streaming_tts.a`. Catalog engine ID remains
   `piper-streaming`; catalog/plugin/lock entry names stay unchanged. The
   `[a-z][a-z0-9]*` regex in the pin/audit tools is replaced by a lookup
   against `ENGINE_CONTRACTS` (allowlist, not a broader regex).
2. **Declared bundled runtime libraries** (`runtime_libs`) for `piper` and
   `piper-streaming`. The release tarball may contain `lib/<soname>` files
   listed in the contract; the resolver extracts only those exact names into
   the normalized engine input `lib/`; `engine_staticlib_audit.py` verifies:
   ELF64 shared object for the requested arch, SONAME matches the declared
   name, every non-glibc `DT_NEEDED` resolves within the declared set (or is a
   bundled closure member), GLIBC/GLIBCXX symbol versions stay within the
   documented floor, no non-declared ELF files, license files present, and the
   staticlib references these SONAMEs as expected. `build_bundle.py` copies
   the normalized `lib/` into the plugin bundle `lib/` and keeps the existing
   `$ORIGIN/lib` RPATH and `elf_audit.py` host-requirements check. Existing
   `kind: "engine"` entries without `runtime_libs` are unaffected (empty list).
   Archive size limits stay 512 MiB/256 MiB per member; measured piper
   libs are 45 MB and piper-streaming 41 MB per arch.
3. **Per-engine link flags.** Extend `ENGINE_CONTRACTS` with `link_flags`
   passed to the container build: `rhvoice`/`espeak` need C++ runtime linkage
   (static `libstdc++`/`libgcc`, e.g. `-Wl,--push-state,-Bstatic -lstdc++
   -lgcc -lgcc_eh -Wl,--pop-state -lm` or an equivalent validated flag set, or
   merged `libstdc++.a` members in the staticlib; decided by the Phase 0 link
   test noted in §7); `piper`/`piper-streaming` link dynamically against the
   declared shared libs and bundle `libstdc++.so.6`/`libgcc_s.so.1` as today
   (two libstdc++ copies in one process are avoided). All plugin builds still
   happen in the Debian 11 container so final `DT_NEEDED`/GLIBC floor stays
   `min_glibc: "2.31"` or better (`elf_audit.py` authority).
4. **Immutable `voicepacks-vN` snapshot releases** for data. New data release
   = new tag `voicepacks-v<N+1>` (monotonic integer) containing the complete
   active archive set (unchanged archives copied byte-identical from the
   previous tag) plus per-asset `.sha256`/`.manifest.json`,
   `voicepacks-manifest.json`, and `SHA256SUMS`. Reuses the existing
   `track_latest` + `release_tag_pattern: ^voicepacks-v[0-9]+$` +
   `asset_watch: pinned-only` lock/watch semantics, makes `pin_voicepack_release.py`
   and lock URL rules simple, and makes new tags visible to the existing watch.
   Previous tag/assets are never mutated or deleted. (Existing external repos
   may keep their shared `voicepacks-v1` pattern; the main tooling continues to
   accept both.)

### 2.4 Security and signing boundary

- Engine repositories never see the catalog signing key and never publish to
  `Ravino/voicego`. `release.yml` uses `GITHUB_TOKEN` (`contents: write`) on
  immutable tag push; `voicepacks.yml` creates immutable releases/tags with the
  same repo-scoped token.
- Optional `repository_dispatch` to `Ravino/voicego` (`event_type:
  engine-release`, payload `{ "entry": "<lock-entry-id>" }`) requires a
  scoped GitHub App/PAT configured by the owner in each engine repo
  (`Contents: write` only on `Ravino/voicego`). The voicego watch job already
  validates the payload against the lock allowlist before running
  (`plugin-catalog-watch.yml:93-115`); polling stays the primary mechanism.
- The main repo never trusts an engine release without the lock: resolver and
  planner verify exact archive SHA-256/size, header SHA-256/ABI, staticlib
  audit, runtime-lib audit, and data asset hashes. Missing/tampered releases
  fail closed before any catalog write.

## 3. Per-engine designs

### 3.1 `rhvoice` → `Ravino/voicego-engine-rhvoice`

**Repo and build.** Upstream RHVoice 1.18.5 source at commit
`6929324d2f0486dc889aebe4e0a630d9ea30b143` (tag archive + CCache/sanitizers
submodule archives currently resolved by `rhvoice-source`); the deterministic
build fixes in `scripts/build_rhvoice_native.sh:120-205` (CMake SOVERSIONs,
hardening reduction, Boost-free `voice.cpp`, `ENABLE_MAGE=OFF`, `ENABLE_PKG=OFF`,
audio backends off) move into the repo as `patches/` + `scripts/build_upstream.sh`.
Wrapper is C++17 `src/rhvoice_tts.cpp` joining the RHVoice C API
(`RHVoice_new_tts_engine`, `RHVoice_new_message`, `RHVoice_speak`,
`RHVoice_delete_message`, callbacks `set_sample_rate`/`play_speech`/
`process_mark`, voice enumeration) and upstream `libRHVoice.a` +
`libRHVoice_core.a` into one `librhvoice_tts.a` (`ar -M` merge, hidden
visibility except `rhvoice_tts_*`). Build in a pinned Debian 11 container for
both arches; link C++ runtime statically (§2.3.3) or merge `libstdc++.a`/
`libgcc_eh.a` if the GCC link-driver test requires it. License files:
`licenses/RHVoice-LICENSE.txt` etc. (existing `RHVoice-LICENSE.txt`), recorded
honestly as `GPL-2.0-only` matching current catalog metadata; upstream
ambiguity is tracked in §6.3.

**C ABI sketch (`include/rhvoice_tts.h`, `<PREFIX> = RHVOICE`).**

```c
typedef struct rhvoice_tts_config {
    uint32_t struct_size;       /* sizeof */
    const char *data_path;      /* voices/ + languages/ root; NULL = lib default */
    const char *config_path;    /* optional; NULL */
    uint32_t reserved;
} rhvoice_tts_config;

typedef struct rhvoice_tts_params {
    uint32_t struct_size;
    const char *voice;          /* RHVoice profile name ("Irina"); NULL default */
    const char *language;       /* fallback wire language; NULL */
    int32_t wire_rate;          /* SSIP -100..100; mapped to RHVoice absolute_rate [-1,1] */
    int32_t wire_pitch;         /* SSIP -100..100 -> absolute_pitch [-1,1] */
    int32_t wire_volume;        /* SSIP -100..100 -> absolute_volume [-1,1] */
    uint32_t ssml;              /* non-zero = RHVoice_message_ssml */
    uint32_t punctuation;       /* 0 default, 1 none, 2 all, 3 some (RHVoice enum) */
    uint32_t capitals;          /* 0 default,1 off,2 word,3 pitch,4 sound */
    void (*index_mark)(const char *name, uint64_t sample_offset, void *userdata);
    void *index_mark_userdata;
    uint32_t reserved[2];
} rhvoice_tts_params;

int rhvoice_tts_engine_new(const rhvoice_tts_config *, rhvoice_tts_engine **);
void rhvoice_tts_engine_free(rhvoice_tts_engine *);
const char *rhvoice_tts_voices_json(const rhvoice_tts_engine *); /* name, language, country, gender, sample_rate */
int rhvoice_tts_stream_new(const rhvoice_tts_engine *, const rhvoice_tts_params *, rhvoice_tts_stream **);
int rhvoice_tts_stream_synthesize(rhvoice_tts_stream *, const char *text_utf8,
                                  rhvoice_tts_pcm_callback, void *userdata);
void rhvoice_tts_stream_cancel(rhvoice_tts_stream *);
void rhvoice_tts_stream_free(rhvoice_tts_stream *);
```

The plugin's SSIP-wire mapping (`cmd/voicego-engine-rhvoice/params.go:1-80`,
punctuation/capitals enum mapping in `config.go`) moves into the wrapper so
the CLI and plugin share one implementation; TOML config keys are unchanged
and map 1:1 to `rhvoice_tts_config`/defaults. Wrapper tracks sample offsets for
marks and reports the per-voice sample rate (16/24 kHz) in the PCM callback.

**What moves from the main repo Go plugin.** Delete
`cmd/voicego-engine-rhvoice/{backend_real.go,callback.c,ringbuffer.c,ringbuffer.h,cgo_default.go}`
and the ringbuffer/ctest machinery; add `native.go`, `engine_native.go`,
`build_native.sh`, `build_bundle.py` modeled on `cmd/voicego-engine-newfon`
(build tag stays `rhvoice_real`, cgo staticlib link, no absolute paths). Keep
`engine.go` lifecycle/serializer/SSIP logic, `config.go` schema, `catalog.go`
(rebuilt from `rhvoice_tts_voices_json`, same wire names/country/gender/sample
rate), `params.go` (thin translation to `rhvoice_tts_params`), `errors.go`,
`stub` backend and catalog, `install-linux.sh`/`install_contract_test.sh`,
conformance/params/prosody tests. `pluginVersion` 1.0.4 → 1.1.0; schema-2
manifest/config schema unchanged. Catalog runtime requirement
`rhvoice_library` (`lib/libRHVoice.so.5`) is removed (static in binary); the
`rhvoice_data` requirement, asset kinds/validators, install paths remain.

**Data pipeline.** Move `scripts/build_rhvoice_data_assets.py`,
`scripts/data_asset_common.py`, the RHVoice branch of
`contrib/build/smoke/build_data_assets_container.sh:84-100`, and the
RHVoice pin knowledge from `scripts/pin_plugin_inputs.py:938-1048,1323-1362`
into `tools/voicepacks.py` + `configs/voicepacks-allowlist.json` +
`voicepacks.yml`. The scan reads the pinned upstream data source (explicit
pinned input archives/tags, never host `/usr/share/RHVoice`), enumerates
`languages/*` and `voices/*`, validates the existing layout rules
(`rhvoice-data-build-v1` rules), applies the allowlist (new voices are
default-deny until an allowlist commit adds profile/language/license), builds
deterministic `.tar.gz` archives with the current names
(`rhvoice-lang-ru-<v>.tar.gz`, `rhvoice-voice-<slug>-<v>.tar.gz`) and layout
(`languages/Russian`, `voices/<slug>`), writes
`rhvoice-voice-data-manifest.json`, per-asset manifests/sidecars and
`SHA256SUMS`, and publishes a `voicepacks-vN` release. First release target:
byte-identical archives to the current `rhvoice-data` lock pins
(`rhvoice-lang-ru-1.0.0` sha `87a23f18…`, etc.), keeping asset versions
`1.0.0` and avoiding reinstall churn. Schedule: weekly + dispatch; no
upstream change → verify current manifest and exit 0 with no release/commit.

**CI/release.** `ci.yml`: Debian 11 container build for amd64+arm64, C ABI
smoke, golden voice catalog + PCM hash vectors (prosody/punctuation/capitals/
SSML/marks/rate-pitch-volume sweep), clean/provenance scan. `release.yml`:
tag `vX.Y.Z` = `VERSION`, builds container artifacts, deterministic tarballs +
`.sha256`/`.manifest.json`, publishes release. `voicepacks.yml`: scheduled
scanner + publisher (and dry-run on PR). Artifacts: engine tarball ~few MB
per arch plus optional shared `.so` for CLI; plugin bundle shrinks by removing
bundled `libRHVoice*`/libstdc++ (host requirement stays glibc 2.31).

### 3.2 `espeak` (classic eSpeak 1.48.15+dfsg-4) → `Ravino/voicego-engine-espeak`

**Repo and build.** Pinned Debian snapshot source
(`snapshot.debian.org/package/espeak/1.48.15+dfsg-4/`: orig + debian tar),
Debian patch series applied except `sonic` (bundled `sonic.cpp`) as in
`scripts/build_espeak_native.sh:88-190`, `AUDIO=none`, `-lespeak` replaced by a
combined static archive `libespeak_tts.a` (wrapper + espeak objects; static
C++ runtime per §2.3.3). Wrapper C++17 `src/espeak_tts.cpp` links the classic
`espeak/speak_lib.h` API (`espeak_Initialize`, `espeak_SetSynthCallback`,
`espeak_Synth`, `SetParameter`, `SetVoiceByName`, `SetVoiceByProperties`,
`espeak_ListVoices`, `espeak_Cancel`/`Synchronize`), reproducing the existing
plugin behavior: process-global one-instance semantics, callback PCM at
22050 Hz, SSML/prosody/punctuation/capitals/word_gap mapping, voice-type
selection, and the current error/timeout surface. License
`GPL-3.0-or-later`.

**C ABI sketch (`include/espeak_tts.h`, `<PREFIX> = ESPEAK`).**

```c
typedef struct espeak_tts_config {
    uint32_t struct_size;
    const char *voice_data_path; /* PARENT dir containing espeak-data; NULL default */
    const char *sound_icons_dir; /* optional */
    int32_t buflen_ms;           /* 0 = library default */
    int32_t rate_min, rate_normal, rate_max;        /* wpm axis, defaults 80/175/450 */
    int32_t pitch_range_baseline;                   /* default 50 */
    uint32_t reserved;
} espeak_tts_config;

typedef struct espeak_tts_params {
    uint32_t struct_size;
    const char *voice;            /* name; NULL default */
    const char *language;         /* fallback wire language */
    int32_t gender, variant, age; /* SSIP VOICE_TYPE symbolic selector (0 = unset) */
    int32_t wire_rate, wire_pitch, wire_pitch_range, wire_volume; /* SSIP -100..100 */
    uint32_t punctuation;         /* 0 none, 1 all, 2 some */
    uint32_t capitals;            /* native espeakCAPITALS (0 none,1 sound,2 spelling,>2 pitch) */
    int32_t word_gap;             /* 10 ms units */
    uint32_t ssml;                /* non-zero = espeakSSML */
    uint32_t reserved[2];
} espeak_tts_params;

/* engine_new/free, voices_json, stream_new/synthesize/cancel/free, one-shot */
```

The Go plugin's SSIP wire mapping (`params.go`), markup/SSML/prosody handling
(`markup.go`, `prosody.go`) and callback/ringbuffer translation
(`backend_real.go`, `callback.c`) move to the wrapper; golden vectors generated
from the current plugin pin exact PCM/parameter behavior, including the
"SSML prosody is not SetParameter" and per-SSML-fragment synthesis semantics.
Keep stub backend and existing config schema (`voice_data_path`, `default_voice`,
`default_language`, `buflen_ms`, `word_gap`, `punctuation`, `capitals`,
`capital_pitch_rise`, `pitch_range_baseline`, `sound_icons_dir`,
`rate_min/normal/max`) unchanged; `pluginVersion` 1.0.4 → 1.1.0; remove
`libespeak` runtime requirement; remove bundled `lib/libespeak.so.1`.

**Data pipeline.** Move `scripts/build_espeak_data_asset.py`,
`scripts/data_asset_common.py` and the Debian `espeak-data` extraction
(`scripts/resolve_plugin_inputs.py:560-590`) into the repo's
`tools/voicepacks.py`. The source is a pinned Debian snapshot (dormant
upstream): the scan validates the pin/source availability and rebuilds only
when a new pin is committed; scheduled run with nothing new exits 0. First
release target: `espeak-data-1.0.1.tar.gz` byte-identical to the current pin
(sha `08b56656…`) under `voicepacks-v1`; asset id `espeak-data`, install path
`espeak-data`, layout validator `espeak_data`, runtime key `voice_data_path`,
license `GPL-3.0-or-later` unchanged.

**CI/release/artifacts.** Same repo workflow shape; engine tarball small
(~1-2 MB staticlib), plugin bundle drops bundled libstdc++/libespeak (or keeps
only glibc dynamic). Retain `install-linux.sh`/`install_contract_test.sh`,
legacy W6 bundle tests and `scripts/build_espeak_plugin_bundle.py` behavior for
frozen versions.

### 3.3 `piper` (sherpa-onnx VITS) → `Ravino/voicego-engine-piper`

**Repo and build.** Wrapper C++17 `src/piper_tts.cpp` around the pinned
sherpa-onnx v1.13.2 C API (`sherpa-onnx-c-api.h`: `SherpaOnnxCreateOfflineTts`,
`SherpaOnnxOfflineTtsGenerateWithCallback`, `SampleRate`, destroy) and ONNX
Runtime 1.24.4 (runtime only; ORT headers not needed by the wrapper when
using the C API). Native runtime libraries remain shared, shipped in the
release tarball `lib/`: `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`,
`libonnxruntime.so` plus the non-glibc closure `libstdc++.so.6`,
`libgcc_s.so.1` (exact names/SONAMEs pinned in `ENGINE_CONTRACTS["piper"].runtime_libs`;
45 MB bundle today). Static-linking sherpa-onnx + ORT into one `libpiper_tts.a`
is rejected: ORT publishes no supported static Linux archive, static builds
add tens of MB and build-system complexity, and the final bundle already
ships shared libs with an audited closure. License metadata must be corrected
to include the GPL-3.0-or-later eSpeak NG embedded in
`libsherpa-onnx-c-api.so` (pre-existing gap, see `piper-bundle-gpl-embedded`
memory): declare `GPL-3.0-or-later AND Apache-2.0 AND MIT`, ship sherpa/ORT/
eSpeak NG licenses and source offer; ORT is MIT.

**C ABI sketch (`include/piper_tts.h`, `<PREFIX> = PIPER`).**

```c
typedef struct piper_tts_config {
    uint32_t struct_size;
    const char *models_path;      /* dir of VITS bundles; NULL -> documented defaults */
    const char *default_voice;
    const char *default_language;
    int32_t num_threads;          /* <=0 default 8 (wrap) */
    int32_t max_num_sentences;    /* <=0 default 1 */
    int32_t voice_lru_cap;        /* <=0 default 4 */
    const char *provider;         /* allowed: "cpu" (reject others as today) */
    const char *const *preload_voices; size_t preload_count; /* NULL = first default */
    uint32_t reserved[2];
} piper_tts_config;

typedef struct piper_tts_params {
    uint32_t struct_size;
    const char *voice;
    const char *language;
    int32_t wire_rate;   /* SSIP -100..100 -> speed 0.5..2.0 (0=1.0) */
    int32_t wire_pitch;  /* accepted no-op; wrapper records pitch_seen for warn */
    int32_t wire_volume; /* SSIP -100..100 -> linear PCM gain 0..2 (0=1.0) */
    uint32_t reserved[2];
} piper_tts_params;

/* engine_new/free, voices_json (name, language, region, sample_rate),
   stream_new/synthesize (callback per sentence), stream_cancel/free */
```

Wrapper owns model discovery (subdir with single `<voice>.onnx`, `tokens.txt`,
`espeak-ng-data/`, optional `<voice>.onnx.json` card parsing for
language/region/sample rate), lazy LRU + preload, float32→S16LE gain path and
per-sentence callback streaming, matching current `catalog.go`/`params.go`/
`engine.go` behavior. Go plugin: remove `github.com/k2-fsa/sherpa-onnx-go-linux`
from `go.mod` (only `cmd/voicego-engine-piper/backend_real.go` imports it),
replace `backend_real.go` cgo with `native.go` staticlib link, keep
`config.go` schema/keys, `catalog.go` (from wrapper voices JSON), stub/tests,
`install_contract_test.sh`, `build_native.sh`/`build_bundle.py` copying the
normalized `lib/` into the bundle and reusing `elf_audit.py`. `pluginVersion`
1.1.1 → 1.2.0; runtime requirements
`piper_libsherpa_onnx_c_api_so`, `piper_libsherpa_onnx_cxx_api_so`,
`piper_libonnxruntime_so`, `piper_models` stay; config schema unchanged.

**Model pipeline.** Move model curation/scan logic from
`contrib/build/smoke/fetch_piper_models.py` and the metadata constants into
`tools/scan_models.py`: scan the pinned `k2-fsa/sherpa-onnx` `tts-models`
release for `vits-piper-*` archives, filter through
`configs/models-allowlist.json` (the five curated IDs: `ru_RU-irina-medium`,
`en_US-amy-low`, `en_US-lessac-medium`, `ru_RU-dmitri-medium`,
`de_DE-thorsten-medium`; add new IDs only with reviewed license metadata from
upstream MODEL_CARD), validate layout (`*.onnx`, `*.onnx.json`, `tokens.txt`,
`espeak-ng-data/`), deterministically repack as `.tar.gz` preserving the
extracted bundle root/install path `vits-piper-<model>`, write per-model
manifests and `piper-model-manifest.json`/sidecars/`SHA256SUMS`, publish
`voicepacks-vN`. Asset IDs/languages/voices/install paths/licenses unchanged;
because archive format/URL changes from direct upstream `.tar.bz2` to hosted
catalog data `.tar.gz`, new catalog model asset version is `1.1.0` with
`requires_plugin >=1.2.0 <2.0.0` (old 1.0.0 descriptors remain valid for
existing installs/ledger; fresh installs receive 1.1.0). Main repo migrates
classic piper model descriptors to manifest-driven templates (add a
`piper-model-release-v1` data recipe and remove the `if engine == "piper"`
special cases in `plugin_catalog_plan.py:751-757`,
`build_plugin_catalog.py:1528-1538,1702-1710,3192`,
`plugin_catalog_metadata.py:3459`). Weekly scan + dispatch; unlisted models
are reported in the job summary/issue, not auto-published; nothing new →
no-op exit 0.

### 3.4 `piper-streaming` (split VITS + ORT + patched eSpeak NG) → `Ravino/voicego-engine-piper-streaming`

**Repo and build.** C name `piper_streaming`; header
`include/piper_streaming_tts.h`, staticlib `libpiper_streaming_tts.a`. Wrapper
C++17 implements the runtime currently split across
`cmd/voicego-engine-piper-streaming/{ort.go,espeak_real.go,phonemizer.go,espeak_cache.go,scheduler.go,sanitize.go,backend_real.go}`:
direct ONNX Runtime C API sessions for `encoder.onnx`/`decoder.onnx` (ORT
1.24.4 from pinned sherpa-onnx-go-linux archive), patched eSpeak NG 1.52.0
(`scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch`) with
`sanitize` + clause cache, split metadata/`split.json` validation, hybrid
whole-decode threshold (1.0 s, guard rail [0.8, 1.5] s), windowed decoder
schedule (ctx 12, first 32, min 24, max 256, share 0.5), float32→S16LE gain,
LRU/preload/eager-lazy load, cancellation and cold-load grace. Runtime libs
shipped in release `lib/`: `libonnxruntime.so`, `libespeak-ng.so.1` plus
`libstdc++.so.6`/`libgcc_s.so.1` closure (41 MB bundle today); ORT and
eSpeak NG stay shared for the same reasons as piper (ORT has no supported
static archive; bundled shared closure is already audited). Licenses:
`GPL-3.0-or-later AND MIT` (plugin MIT; eSpeak NG GPL with source offer).

**C ABI sketch (`include/piper_streaming_tts.h`, `<PREFIX> = PIPER_STREAMING`).**

```c
typedef struct piper_streaming_tts_config {
    uint32_t struct_size;
    const char *models_path;      /* split bundle dir; NULL defaults */
    const char *default_voice;
    const char *default_language;
    int32_t num_threads;          /* <=0 default 4 */
    const char *load;             /* "eager" default or "lazy" */
    const char *const *preload_voices; size_t preload_count;
    uint32_t reserved[2];
} piper_streaming_tts_config;

typedef struct piper_streaming_tts_params {
    uint32_t struct_size;
    const char *voice;
    const char *language;
    int32_t wire_rate, wire_pitch, wire_volume; /* speed 0.5..2.0, pitch no-op, gain 0..2 */
    uint32_t reserved[2];
} piper_streaming_tts_params;

/* engine_new/free, voices_json (name, language, region, sample_rate),
   stream_new/synthesize (callback per scheduled chunk), stream_cancel/free */
```

Go plugin: remove cgo files (`ort.go`, `espeak_real.go`, `phonemizer.go`,
`espeak_cache.go`, `scheduler.go`, `sanitize.go`, `rpath_real.go`,
`third_party/onnxruntime/`), add `native.go` staticlib link; keep
`config.go` schema/keys, `catalog.go` (from wrapper voices JSON), `engine.go`
lifecycle, stub, conformance/contract tests; `pluginVersion` 1.0.2 → 1.1.0;
runtime requirements `piper_streaming_libespeak_ng`,
`piper_streaming_libonnxruntime`, `piper_streaming_models` and the
`piper_streaming_model` asset kind/layout stay unchanged. Main repo
`piper-streaming-tests` job no longer stages patched eSpeak source/headers:
the source-level real-tag tests move to the external repo; the main repo keeps
`test_piper_streaming_contract.sh` on the bundle + catalog archive and smoke
rows.

**Model pipeline.** Move `scripts/piper_streaming_models.py` (3261 LOC),
`contrib/build/smoke/build_piper_streaming_assets.sh`,
`contrib/build/smoke/requirements-piper-streaming.txt`,
`contrib/build/piper-streaming/qualification/r5`,
`scripts/build_piper_streaming_native.sh`,
`scripts/build_espeak_ng_native.sh` (patched branch),
`scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch` into the
repo. Scan is the same `tts-models` allowlist (five qualified voices); split
fresh from pinned upstream `.tar.bz2`, bind qualification evidence (committed
reference-host reports; no live timing in CI) and package deterministic
`.tar.gz` archives with the current names
(`piper-streaming-<model>-<ver>.tar.gz`), flat `generic_tree` layout, and
`piper-streaming-models-manifest.json`; publish `voicepacks-vN`. Byte parity
target with the current lock pins (`piper-streaming-en_US-amy-low-1.0.0`
sha `2d3f539c…`, etc.) keeps asset versions `1.0.0`. New models require a
reviewed qualification evidence commit + allowlist entry; no new model →
no-op exit 0.

### 3.5 Shared external scripts and sizes

- Move to engine repos (originals retained frozen in `voicego` for the
  deprecation window, see §5.5):
  - `scripts/data_asset_common.py` → copied (stdlib-only deterministic
    archive helpers) into each of rhvoice/espeak/piper-streaming repos; also
    used by piper model repack.
  - `scripts/build_rhvoice_native.sh`, `scripts/build_espeak_native.sh`,
    `scripts/piper_streaming_models.py`, `scripts/build_piper_streaming_native.sh`,
    `scripts/patches/espeak-ng-text-to-phonemes-with-terminator.patch`,
    `contrib/build/smoke/build_data_assets_container.sh` (engine branches),
    `cmd/voicego-engine-*/{callback.c,ringbuffer.*,backend_real.go}` cgo/C
    logic → engine repos' wrapper/tools.
  - Qualification evidence and `requirements-piper-streaming.txt` →
    piper-streaming repo (pinned Python 3.12 deps; CI-only).
- Expected artifacts/sizes: engine tarballs per arch: rhvoice staticlib
  ~5-10 MB + CLI; espeak ~1-2 MB + CLI; piper staticlib small + 45 MB libs
  (~25-35 MB compressed); piper-streaming staticlib small + 41 MB libs
  (~25-35 MB compressed). Data releases: rhvoice 19 archives ~271 MB
  uncompressed total; espeak 1 archive ~1.2 MB; piper 5 models ~335 MB;
  piper-streaming 5 models ~337 MB. All well below 2 GiB/asset and 1000
  assets/release; full-snapshot `voicepacks-vN` releases add roughly one data
  set per change (update cadence controlled by allowlist).

## 4. Voice/model autoscan pipelines and watch integration

### 4.1 Engine-repo scan workflow (`voicepacks.yml`)

- **Triggers:** weekly schedule (off-hour, e.g. Tuesday 04:43 UTC), manual
  `workflow_dispatch` (with `dry_run` option), and optional
  `repository_dispatch` from upstream mirrors if later desired. No
  `pull_request` write path.
- **Scan:** compare pinned upstream state (`upstream-data.lock.json` in the
  repo: source commit/tag + per-voice/language/model digests) against upstream
  (RHVoice data repos/releases; Debian snapshot for espeak; k2-fsa
  `tts-models` release assets for piper/piper-streaming). Validate allowlist
  and licenses; if nothing changed → job summary "no changes" and exit 0
  (no commit, tag or release).
- **Build/publish when changed:** build new/changed packs deterministically
  (stdlib/Python 3.12 container pinned by digest), verify deterministic rebuild
  (`cmp` of two runs), regenerate per-asset `.manifest.json`, `.sha256`,
  combined `voicepacks-manifest.json`, `SHA256SUMS`, and create the next
  immutable `voicepacks-v<N+1>` release containing the complete active set
  (unchanged archives copied byte-identical). Tag/release creation uses
  `contents: write` `GITHUB_TOKEN`; the workflow commits updated
  `upstream-data.lock.json`/allowlist only via a reviewed PR or leaves state
  in the release manifest (state can be derived from the latest
  `voicepacks-manifest.json`; avoid direct pushes to the engine repo default
  branch by default — a small auto-PR or release-derived state is preferred).
- **Optional notification:** after publishing an engine `vX.Y.Z` or
  `voicepacks-vN` release, send `repository_dispatch` to `Ravino/voicego`
  with `event_type: engine-release`, `client_payload: {"entry": "<id>"}` using
  a scoped App token. Polling by the voicego watch remains primary and
  sufficient; the dispatch is an accelerator.

### 4.2 Versioning and eligibility

- Voice/model archives: immutable; new bytes = new `asset_version`
  (`major.minor.patch`, content update to an existing pack = minor bump, new
  pack = `1.0.0`, breaking layout = major) and a new `voicepacks-vN` release.
  Asset IDs, install paths, layouts and validators never change implicitly.
- Allowlist: `configs/voicepacks-allowlist.json` / `models-allowlist.json`
  lists permitted IDs with language/voice/profile, expected layout, license
  string/class/URL and provenance; the scanner refuses to publish any asset
  not allowlisted and flags new upstream candidates in the job summary. New
  voices/models require a reviewed allowlist PR (human license check);
  existing assets whose license metadata would change are never auto-published.
- The release manifest carries `engine`, `tag`, `asset_version`, per-asset
  `id`, `asset_id`, `archive`, `sha256`, `size`, `install_path`, `files`,
  license fields, `source_url`, `source_revision`, `build_recipe:
  "<engine>-voice-pack-release-v1"` / `"piper-model-release-v1"`.

### 4.3 Voicego watch and data-asset auto-bump (addresses ADR-0023 §3.6.2)

- Existing watch already detects a changed data entry when `track_latest:
  true` + `release_tag_pattern: ^voicepacks-v[0-9]+$` observes a newer
  `voicepacks-vN` (`scripts/plugin_upstreams.py:1306-1351`); `asset_watch:
  pinned-only` ignores unrelated sidecars, and the snapshot release keeps
  pinned names present with identical hashes (so only changed/new/removed
  versioned archives appear).
- Extend `scripts/plugin_catalog_bump.py` to data entries:
  - **Eligibility:** changed entry kind `data`; lock entry has
    `track_latest: true`, `release_tag_pattern` matching both locked and
    observed refs; observed `voicepacks-vN` N > locked N; status ok, no watch
    errors, no pending pins; removed archive names ⊆ lock
    `expected_artifacts` (superseded versions); added archive names match the
    engine allowlist patterns (`rhvoice-voice-<slug>-<ver>.tar.gz`,
    `rhvoice-lang-<tag>-<ver>.tar.gz`, `espeak-data-<ver>.tar.gz`,
    `<model>-<ver>.tar.gz` etc.); no new asset IDs (new voices/models require
    manual allowlist); manifest lists all expected assets with matching
    digests; license metadata for existing asset IDs unchanged; and the
    engine lock entry is unchanged (no native engine rebuild).
  - **Apply:** call `pin_voicepack_release.py` (extended with
    rhvoice/espeak/piper/piper-streaming configs) to update
    `plugins/upstreams.lock.json` `expected_artifacts`/`ref`/`source_url` and
    metadata constants (`*_VOICE_ASSET_VERSION`, `*_VOICE_SOURCE_URL`,
    `*_VOICE_SOURCE_REVISION`, `*_VOICE_DATA_BUILD_RECIPE` for that engine).
    No plugin binary version bump is required for data-only updates (plugin
    `requires_plugin` ranges stay compatible; builder's data-only refresh
    updates plugin-level asset descriptors in the merged index while
    preserving all plugin versions). Open/update one PR per engine with the
    watch report and validation checklist; no signing, no merge by default.
  - **Publish after merge:** the `push` trigger plans a `data:<engine>` target
    plus metadata refresh; `data-assets` runs the thin `build-catalog`
    verifier on the pinned engine-repo archives; `assemble-catalog` merges
    with the verified base; smoke installs the changed asset and runs the
    canonical row; `sign-publish` waits at the protected environment as today.
  - **Non-eligible data changes** (new voice/model, license change, missing
    manifest, unexpected assets) fall back to the existing watch issue with
    an exact checklist, matching ADR-0023 watch policy.
- Watch schedule stays weekly Monday 03:17 UTC plus `repository_dispatch`/
  manual dispatch; engine repos' weekly scan plus dispatch makes a new voice
  reach a bump PR within one poll or immediately when the engine repo is
  configured with an App token.

### 4.4 Main-repo data verifiers (thin)

Replace each engine-specific data builder with a verifier-only script (or a
generic `build_engine_voice_assets.py` registry extension):
`scripts/build_rhvoice_voice_assets.py`, `build_espeak_voice_assets.py`,
`build_piper_voice_assets.py`, `build_piper_streaming_voice_assets.py` —
`build-catalog` reads the pinned `<engine>-voice-packs` lock entry, downloads
the `voicepacks-vN` archives (cache under `build/pins/cache`), verifies
sha256/size/layout determinism (re-pack check), and writes
`<engine>-voice-data-manifest.json` + copies archives to
`build/data-assets/<engine>/` exactly as current scripts do for
lumen/vesper/granit/kadet. No upstream splitting, Debian data extraction or
RHVoice packaging logic remains in the main repo.

## 5. Main-repository changes

### 5.1 Lock entries and build revisions

New entries (per engine `<e>`):

| Old entry (frozen after migration) | New entry | Kind | Repo/ref | Recipe |
|---|---|---|---|---|
| `rhvoice-source` (source) | `rhvoice-engine` | engine | `Ravino/voicego-engine-rhvoice` `v<semver>` | `rhvoice-engine-release-v1` |
| `rhvoice-data` (data) | `rhvoice-voice-packs` | data | same repo `voicepacks-vN` | `rhvoice-voice-pack-release-v1` |
| `espeak-native-source` (source) | `espeak-engine` | engine | `Ravino/voicego-engine-espeak` `v<semver>` | `espeak-engine-release-v1` |
| `espeak-data` (data) | `espeak-voice-packs` | data | same repo `voicepacks-vN` | `espeak-voice-pack-release-v1` |
| (none; Go module) | `piper-engine` | engine | `Ravino/voicego-engine-piper` `v<semver>` | `piper-engine-release-v1` |
| `piper-models` (models) | `piper-voice-packs` | data | same repo `voicepacks-vN` | `piper-model-release-v1` |
| `piper-streaming-source` (source) | `piper-streaming-engine` | engine | `Ravino/voicego-engine-piper-streaming` `v<semver>` | `piper-streaming-engine-release-v1` |
| `piper-streaming-models` (data) | `piper-streaming-voice-packs` | data | same repo `voicepacks-vN` | `piper-streaming-voice-pack-release-v1` |

- `kind: "engine"` entries use the existing strict schema (`engine.name`,
  `version`, `c_abi {major:1,minor:0}`, `header_sha256` of the C-name header,
  `supported_arches: ["amd64","arm64"]`, `min_glibc: "2.31"`, per-arch
  `expected_artifacts`, `watched: "releases"`, `track_latest: true`,
  `release_tag_pattern: ^v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?$`,
  `asset_watch: "all"`, `build_recipe_id`).
- `kind: "data"` entries use the existing external voice-pack schema
  (`repo`, `ref: voicepacks-vN`, `track_latest: true`, `release_tag_pattern:
  ^voicepacks-v[0-9]+$`, `asset_watch: "pinned-only"`, `artifact_source:
  "upstream"`, `expected_artifacts` with pinned URL/sha256/size,
  `build_recipe_id`, `license`, `notes`). `plugin_upstreams.py` validation is
  schema-generic; only the artifact-URL rule for engine entries requires the
  exact `releases/download/<ref>/<archive>` path.
- Legacy entries remain in `plugins/upstreams.lock.json` pinned and frozen
  (`track_latest: false` for data entries to silence watch noise; source
  entries stay pinned) for the deprecation window so frozen versions and their
  recipes can still be reproduced/tested. A later cleanup ADR removes them.
- `plugins/build-revisions.json` adds one pin per new plugin version mapped to
  the engine release 40-hex commit; old entries stay. `plugin_build_revisions.py
  check-lock --engine <e>` continues to enforce lock/pin agreement.

### 5.2 Catalog metadata (`scripts/plugin_catalog_metadata.py`)

- `ENGINE_META[<e>]`: update descriptions to "external `Ravino/voicego-engine-<e>`
  repository, pinned staticlib (and bundled runtime libs for piper/piper-streaming)";
  add `"source_repo"`; keep display names, tags, groups, catalog tags.
- `ENGINE_VERSION_PROVENANCE[<e>]`: `source_url` = engine release tag URL,
  `source_revision` = engine commit, `build_recipe` = `<e>-engine-release-v1`;
  licenses: rhvoice `GPL-2.0-only` (pending owner/legal confirmation),
  espeak `GPL-3.0-or-later`, piper `GPL-3.0-or-later AND Apache-2.0 AND MIT`
  (corrected from `Apache-2.0 AND MIT`; GPL embedded in sherpa), piper-streaming
  `GPL-3.0-or-later AND MIT`.
- `REQUIREMENT_SPECS`: remove `rhvoice_library` and `libespeak` (static in
  binary); keep `piper_*` and `piper_streaming_lib*` bundled library entries
  and model requirements; keep all config keys and defaults.
- Asset templates (`_rhvoice_asset_templates`, `_espeak_asset_templates`,
  piper model templates, piper-streaming model templates): keep asset IDs,
  kinds, `requires_plugin` ranges, install paths, languages/voices, licenses,
  validators and bindings exactly; update `source_url`/`source_revision`/
  `build_recipe` to the engine repo `voicepacks-vN` release and
  `<engine>-...-release-v1` recipes; keep `asset_version` where bytes stay
  identical (rhvoice 1.0.0, espeak 1.0.1, piper-streaming 1.0.0), bump piper
  model assets to 1.1.0 (new deterministic `.tar.gz` hosted by the catalog);
  keep `min_voicego` values (`MIN_VOICEGO` 2.8.0; no new host features).
- Remove the piper special-case in `plugin_assets`/`build_plugin_catalog.py`
  once piper model manifests are wired (`DATA_MANIFEST_RECIPES["piper"] =
  "piper-model-release-v1"`), and ensure `ASSET_KINDS`/`DATA_MANIFEST_FILES`
  include the new engines.

### 5.3 Tooling, workflows, container, tests

- `scripts/resolve_plugin_inputs.py`: add `ENGINE_CONTRACTS` entries for all
  four engines (`c_name`, header/staticlib, `runtime_libs` for piper/
  piper-streaming, `link_flags`); move `rhvoice|espeak|piper-streaming` out of
  native source branch; remove `piper` Go-module path; keep legacy source/data
  resolvers for frozen versions.
- `scripts/pin_engine_release.py`, `scripts/engine_staticlib_audit.py`:
  replace single-token regex with `ENGINE_CONTRACTS` lookup (`c_name`);
  audit declared `runtime_libs`; allow `piper-streaming` hyphen via contract.
- `scripts/resolve_plugin_inputs.py` engine extraction: stage declared
  `runtime_libs` into normalized `lib/`; verify archive safety/size limits
  (45 MB/41 MB libs fit existing 512 MiB total).
- `scripts/plugin_catalog_plan.py`: `DATA_GROUPS` drops rhvoice/espeak from
  `core` (leaving `espeak-ng`, `newfon`), adds `rhvoice`/`espeak`/`piper`
  groups; `DATA_ENTRY_BY_ENGINE` maps new data entry IDs; remove piper
  metadata-template special case; keep legacy groups for frozen entries.
- `scripts/plugin_catalog_assemble.py`, `verify.py`, `verify_data_assets.py`,
  `build_plugin_catalog.py`: new manifest file names/recipes, piper
  manifest-driven model artifacts, data-only refresh behavior preserved;
  remove old build branches after migration (keep frozen ones gated).
- `scripts/plugin_catalog_bump.py`: c_name/hyphen engine support; data-entry
  eligibility/apply (§4.3); patch-bump behavior unchanged for engine releases.
- `.github/workflows/plugin-catalog-watch.yml`: payload allowlist already reads lock
  entries; no schema change needed; schedule unchanged (weekly + dispatch).
- Workflows: `.github/workflows/engine-build.yml` validation/prepare cases
  move the four engines to the `engine` resolver (piper no longer copies Go
  module libs; piper-streaming no longer resolves eSpeak source);
  `.github/workflows/data-assets.yml` validation groups and branches
  (`core` = espeak-ng/newfon; per-engine `build-catalog` verifiers);
  `.github/workflows/plugin-catalog-publish.yml` data manifest engine list
  (`:1923-1934`) and asset-id regexes (`:1962-2030`) updated with new
  recipes (IDs unchanged); remove `piper-streaming-tests` source staging
  (`:585-815`) or reduce it to bundle contract smoke; `build-native` smoke
  matrix/bootstrap unchanged in names; `release.yml` unaffected (ships
  espeak-ng only).
- Container: `contrib/build/smoke/build_data_assets_container.sh` core branch
  trimmed to `espeak-ng`/`newfon`; `scripts/build_native_bundles_container.sh`
  moves the four engines into the external-engine branch with c_name/
  runtime_libs/link_flags handling; `Dockerfile.builder-debian11` stays the
  pinned link environment.
- Tests (offline suites): update
  `scripts/test_plugin_catalog_{schema,inputs,data_assets,plan,incremental,publish_workflow,watch_workflow,bump}.py`,
  `test_plugin_upstreams.py`, `test_plugin_build_revisions.py`,
  `test_engine_artifact.py`, `test_ci_workflow.py`, `test_plugin_2_8_e2e.py`,
  `test_build_data_assets.py` (frozen cases), plus new tests for c_name
  mapping, runtime-libs audit (positive/negative), data-bump eligibility and
  apply, and dual-accept legacy+new entries.
- Docs: `docs/PLUGIN_CATALOG_AUTOMATION.md` external-engine and watch/publish
  sections, `docs/PLUGIN_DISTRIBUTION.md` engine table and catalog status,
  `docs/INSTALL.md`/`docs/ENGINES.md` references, `CHANGELOG.md`.

### 5.4 Stability map (what stays identical)

| Item | Kept unchanged |
|---|---|
| Engine / catalog IDs | `rhvoice`, `espeak`, `piper`, `piper-streaming` |
| Plugin binary/name | `voicego-engine-<name>`, `PluginVersion` field name; next versions `1.1.0`/`1.1.0`/`1.2.0`/`1.1.0` |
| Build tags | `rhvoice_real`, `espeak_real`, `piper_real`, `piper_streaming_real` |
| Config TOML keys/defaults | all existing fields in `*.example.toml` and `CONFIG_SCHEMA_FIELDS`; wrapper consumes same semantics |
| Voices/names/languages/genders | RHVoice 18 ru profiles + language, classic eSpeak catalog, 5 piper model voices, 5 streaming voices; verified by golden catalog vectors |
| Data asset IDs/install paths | `rhvoice-lang-ru`, `rhvoice-voice-*`, `espeak-data`, piper model IDs (`ru_RU-irina-medium` etc.), streaming `piper-streaming-*`; install paths/layouts/validators unchanged |
| Runtime requirements/bindings | `rhvoice_data`, `espeak_data`, `piper_models`, `piper_streaming_models` and bundled-lib requirements for piper/streaming; root/config keys unchanged |
| Installed live paths | XDG engine data/model dirs, drop-in configs, asset ledger `(engine, asset_id, version)`; bytes-identical assets keep same version so no forced reinstall; Orca/SSIP wire unchanged |
| Catalog contract | one signed schema-2 index, immutable assets, protected signing environment; no schema or `voicegod` change |

### 5.5 Plugin-version immutability and frozen recipes

- Every moved engine's plugin binary changes (new cgo backend linkage) → new
  pluginVersion; engines must not reuse a published version with a different
  engine commit (`pin_engine_release.py` enforces this). New versions:
  `rhvoice` 1.1.0, `espeak` 1.1.0, `piper` 1.2.0, `piper-streaming` 1.1.0;
  `build-revisions.json` pins them to engine release commits. Existing
  published versions (rhvoice 1.0.4, espeak 1.0.4, piper 1.1.1,
  piper-streaming 1.0.2) stay in the catalog; their assets remain on
  `plugin-catalog` (immutable).
- Old in-repo recipes/scripts/lock entries stay in the tree marked
  `FROZEN for pre-migration plugin versions`, with their tests, for one
  deprecation window (until the next catalog-major cleanup or two minor
  releases). Planner/build must not select old recipes for the new plugin
  versions; dual-accept keeps tests/verification for old pins valid. After the
  window, a follow-up cleanup change removes frozen recipes, old source build
  entries and stale tests, keeping old published assets intact.
- Rollback: catalog pointer rollback per `docs/PLUGIN_CATALOG_AUTOMATION.md`
  (`plugin-catalog-previous` trio) and `voicego plugin rollback <engine>` to the
  previous plugin version; engine-repo releases/tags and installed data are
  never rewritten; re-dispatch publish from the restored base.

### 5.6 Migration order and per-engine rollout gates

Recommended order: **espeak → rhvoice → piper → piper-streaming**.

1. **espeak first** — smallest source/data footprint (1.7 min native/arch,
   1.16 MB data), GPL-3.0 unblocked, no bundled runtime libs, validates the
   complete external C++ staticlib + `voicepacks-vN` + data-auto-bump +
   frozen-recipe dual-accept pattern with the least risk.
2. **rhvoice second** — reuses the same staticlib/voicepack pattern for a C++
   library + 19 data packs and removes ~2.8 min/arch + RHVoice from the core
   data container; gated on the owner/legal license-allowlist decision (§6.3)
   before its public `voicepacks-vN` release.
3. **piper third** — introduces the declared runtime-libs contract and
   manifest-driven model assets with the simpler sherpa wrapper; removes the
   Go sherpa module and 45 MB bundle build from main CI.
4. **piper-streaming last** — reuses the runtime-libs contract and removes
   the largest main-pipeline critical path (11.3-15.1 min data + 3.8-6.2 min
   tests) once split/phonemizer/scheduler parity is proven.

(Rationale for not starting with rhvoice: the largest CI win and the largest
external-C++ build and license ambiguity intersect there; a cheap espeak pilot
produces the reusable link/audit/voicepack/bump machinery first. If the owner
prioritizes CI reduction over pilot cost, rhvoice can be first once the
license decision is recorded.)

Each engine rollout: (a) create external repo + publish `v0.1.0`/`v1.0.0` and
`voicepacks-v1`; (b) pin + audit + parity tests locally in a branch; (c)
publish new plugin version + data descriptor via `workflow_dispatch` targeted
at that engine, verify merged base/smoke; (d) freeze legacy entries/recipes;
(e) enable watch auto-bump eligibility for its new entries.

## 6. Validation and risk analysis

### 6.1 Parity and correctness validation

- Golden vectors captured from current plugins before migration, committed in
  each external repo and re-run in main repo plugin tests: voice catalog JSON,
  PCM hashes for representative phrases (Cyrillic/Latin, punctuation, capitals,
  numbers, SSML/prosody/marks for rhvoice/espeak, rate/pitch/pitch_range/volume
  sweeps), sample-rate reporting, cancel/latency behavior, and error surfaces.
- Existing suites stay: `go test ./cmd/voicego-engine-{rhvoice,espeak,piper,piper-streaming}`
  (stub + real builds), `enginetest.CheckEngine` conformance, install-contract
  shell tests, `make verify-ldd`, plugin bundle `elf_audit.py` and
  `engine_staticlib_audit.py`, catalog schema/plan/assemble/verify tests, and
  `smoke_install_2_8.sh` flows for all four engines (asset IDs and recommended
  installs unchanged; piper/piper-streaming model assets resolve via the new
  catalog data descriptors).
- Cross-arch: external release CI builds and tests both `ubuntu-24.04` amd64
  and `ubuntu-24.04-arm` arm64 (inside Debian 11 containers for the C/C++
  staticlibs); main repo `engine-build` builds both arches in the Debian 11
  container from the pinned archive; canonical smoke rows run both arches.
- Determinism: external `package_release.sh` and voicepack packers run twice
  and compare (`cmp`); main repo reproduce job rebuilds selected bundles from
  pinned archives and checks byte identity; data `build-catalog` verifiers
  re-verify deterministic archives.
- Piper/streaming latency: external piper-streaming repo reruns the ADR-0020
  qualification checks against the ported scheduler; main repo smoke compares
  first-chunk latency guard (existing ≤50 ms p99 engine target) and records
  before/after distributions.

### 6.2 Sizes, GitHub limits, CI time/cost

- GitHub release asset limit 2 GiB/file, 1000 assets/release: largest artifact
  is ~67 MB model or ~24 MB voice; full snapshot data releases stay well under.
  `plugin-catalog` release grows by ≈335 MB (piper classic models moved from
  direct upstream URLs to hosted catalog data assets; piper-streaming/rhvoice/
  espeak hosted bytes already exist) from 6.77 GiB to ≈7.1 GiB; asset count
  grows modestly and stays <500.
- Measured main-pipeline savings (run 52931146459): moving rhvoice/espeak off
  upstream source builds removes most of the `core` data-container branch;
  piper native no longer copies Go module libs; piper-streaming removes the
  11.3-15.1 min data-split job and 3.8-6.2 min tests from the critical path.
  Expected targeted single-engine publish 12-18 min (ADR-0023 target) →
  roughly 8-12 min for moved engines; full optimized publish 25-35 min →
  ~18-25 min; core `make gate`/CI unchanged except plugin-only PRs build
  staticlib links instead of source. Re-measure and keep the 52931146459
  baseline alongside new numbers (never overwrite).

### 6.3 Licensing

- **eSpeak classic** (plugin/staticlib + `espeak-data`): GPL-3.0-or-later —
  free; ship license and source provenance; public data release fine.
- **piper**: correct the catalog license to include GPL-3.0-or-later
  (eSpeak NG statically embedded in sherpa-onnx c-api) alongside Apache-2.0
  (sherpa-onnx) and MIT (ORT/plugin); ship licenses and eSpeak source offer;
  source offer must accompany downloaded bundles (existing espeak-ng precedent).
  ORT 1.24.4 is MIT (25 MB lib). Model licenses stay `unknown` per upstream
  MODEL_CARD; allowlist only reviewed IDs.
- **piper-streaming**: `GPL-3.0-or-later AND MIT` already declared; patched
  eSpeak NG lib + source offer bundled as today.
- **RHVoice**: root LICENSE.md text is GPLv2, Debian says GPL-2+, upstream docs
  say LGPL-2.1+ without MAGE / GPL-3.0+ with MAGE (memory
  `rhvoice-runtime-asset-constraints`). Current metadata declares
  `GPL-2.0-only`; the deterministic build uses `ENABLE_MAGE=OFF`. Legal review
  is an owner action before external publication; until confirmed keep the
  honest current declaration and ship all upstream license files. Existing 18
  Russian voices include nonfree/unknown licenses; ADR-0021 says public
  catalog data assets require redistribution permission. Current catalog
  already hosts them publicly, but republishing on a new engine repo release
  needs an explicit owner allowlist decision (keep current set as grandfathered
  vs restricted subset); new RHVoice voices are default-deny until reviewed.
- All external repos include `PROVENANCE.md`, upstream source pin, license
  texts, and deterministic build instructions.

### 6.4 Technical risks and mitigations

| Risk | Mitigation |
|---|---|
| C++ staticlib link/`libstdc++` static flags with cgo/GCC driver in Debian 11 container fail or leave GLIBCXX host floor | Phase 0 link test for rhvoice/espeak before commit; fallback bundle `libstdc++.so.6` closure; `elf_audit.py` gate enforces host requirement |
| Staticlib built on Ubuntu 24.04 references GLIBC >2.31 | Build engine release artifacts in pinned Debian 11 container in external CI (both arches); `engine_staticlib_audit` GLIBC check + container link fail closed |
| `piper-streaming` hyphen engine breaks pin/audit/container contracts | Explicit `c_name` map in `ENGINE_CONTRACTS`; tests for pin/audit/resolver/container; no regex broadening |
| Runtime shared libs escape audit or duplicate same-SONAME copies | `runtime_libs` allowlist with SONAME/closure/GLIBC/GLIBCXX audit; plugin bundle ELF audit; piper and piper-streaming remain separate engine subprocesses |
| Piper-streaming scheduler/phonemizer port drifts in latency/quality | Golden vectors + ADR-0020 qualification rerun in external CI + smoke latency comparison; fallback keep old plugin version installable |
| `voicepacks-vN` full-snapshot duplication grows release storage | Updates only on allowlisted changes; per-file <2 GiB; retain all tags for immutability; if growth becomes material, add manifest-aware sparse snapshots (watch/verify extension) in a follow-up ADR |
| Data auto-bump mis-eligibility | Fail-closed eligibility (no new asset IDs, license unchanged, removed ⊆ pinned, manifests/digests verified); non-eligible falls back to issue; protected sign env remains gate |
| Frozen recipes break old pins/tests | Dual-accept old/new entries through the deprecation window; tests cover both; remove only in a later cleanup ADR |
| External repo unavailable/deleted/tampered | Same as existing engines: resolver fails closed on digest/URL; already-published catalog assets remain immutable on `plugin-catalog`; rollback trio restores pointers |
| RHVoice/piper license ambiguity blocks public data release | Owner/legal allowlist decision before RHVoice `voicepacks-v1` publication; piper metadata correction + source offers; keep existing public bytes/version where possible |
| Orca/live regressions on voice/catalog changes | Golden catalog/PCM parity, install-contract tests, smoke flows, and live testing via `/live-test` on isolated test daemon before merge; never touch production service/audio |

### 6.5 Signing, environment and legacy entries

- No signing key or `plugin-catalog` environment access in any engine repo or
  watch/auto-bump job; the only signing step stays `sign-publish` in
  `Ravino/voicego` with required reviewers and `main` deployment branch.
- Optional engine-repo dispatch requires owner-created GitHub App/PAT with
  `Contents: write` on `Ravino/voicego`; without it polling works unchanged.
- Legacy lock entries (`rhvoice-source`, `rhvoice-data`,
  `espeak-native-source`, `espeak-data`, `piper-models`,
  `piper-streaming-source`, `piper-streaming-models`) remain pinned and
  frozen; `validate --require-pinned` passes; watch ignores them via
  `track_latest: false`; planner never selects their recipes for new plugin
  versions; removal only after deprecation window.

## 7. Phased implementation plan

### Phase 0 — shared contract enablers (main repo, small)
- Extend `ENGINE_CONTRACTS` contract format (`c_name`, `runtime_libs`,
  `link_flags`) in `scripts/resolve_plugin_inputs.py`,
  `scripts/pin_engine_release.py`, `scripts/engine_staticlib_audit.py`,
  `scripts/build_native_bundles_container.sh`, plugin `build_bundle.py`
  templates; add unit tests for c_name (`piper-streaming`), runtime-libs
  extraction/audit, staticlib GLIBC. Verify C++ staticlib link flags in the
  Debian 11 builder container with a minimal fixture.
- Extend `scripts/plugin_catalog_bump.py`/`pin_voicepack_release.py` data-entry
  support and tests behind allowlist configs; add dual-accept lock/recipe
  tests.

### Phase 1 — espeak pilot (`Ravino/voicego-engine-espeak`)
- External repo: create from newfon/kadet skeleton; vendor Debian source pin;
  port `backend_real.go`/`callback.c`/`ringbuffer.*`/`params.go`/`markup.go`/
  `prosody.go` into C++ wrapper + `include/espeak_tts.h` + CLI + golden
  vectors; add `scripts/build_espeak_native.sh` patch logic and Debian 11
  container build; move `build_espeak_data_asset.py` + `data_asset_common.py`
  to `tools/voicepacks.py`; publish `v0.1.0`/`v1.0.0` and `voicepacks-v1`
  (`espeak-data-1.0.1.tar.gz` parity).
- Main repo: add lock `espeak-engine`, `espeak-voice-packs`; update
  `resolve_plugin_inputs.py`/`build_native_bundles_container.sh`;
  `cmd/voicego-engine-espeak` thin cgo (`native.go`, `build_native.sh`,
  `build_bundle.py`, drop callback/ringbuffer), `pluginVersion` 1.1.0;
  `build-revisions.json` pin; metadata provenance/recipe/templates;
  `build_espeak_voice_assets.py` verifier; planner/assemble/verify/data-assets
  mappings; remove `espeak` native/data source branches from new paths;
  freeze legacy entries/scripts; update tests/docs; publish targeted and
  verify smoke/reproduce.

### Phase 2 — rhvoice (`Ravino/voicego-engine-rhvoice`)
- External repo: vendor RHVoice 1.18.5 source/submodules + licenses; port
  native build patches, wrapper C++ ABI (incl. index marks), CLI, golden
  vectors; Debian 11 container staticlib; move data builder to
  `tools/voicepacks.py` with allowlist; publish engine release and
  `voicepacks-v1` (byte-parity with current 19 archives) after owner license
  decision.
- Main repo: add `rhvoice-engine`, `rhvoice-voice-packs`; thin plugin
  (`native.go`, remove callback/ringbuffer/RHVoice.h), `pluginVersion` 1.1.0;
  remove `rhvoice_library` requirement; metadata/provenance/recipes;
  `build_rhvoice_voice_assets.py`; planner/`core` group split; trim
  `build_data_assets_container.sh`; freeze old entries/scripts; tests/docs;
  targeted publish + smoke.

### Phase 3 — piper (`Ravino/voicego-engine-piper`)
- External repo: wrapper C++ ABI around sherpa-onnx C API + `runtime_libs`
  (`libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`, `libonnxruntime.so`,
  closure) + corrected GPL/Apache/MIT notices/source offer; CLI/tests/golden
  vectors; `tools/scan_models.py` + allowlist + deterministic `.tar.gz`
  repack; publish engine release and `voicepacks-v1` (models 1.1.0).
- Main repo: add `piper-engine`, `piper-voice-packs`; remove Go sherpa module
  import/`go.mod` dependency; thin plugin (`native.go`, libs copy in
  `build_bundle.py`), `pluginVersion` 1.2.0; migrate `PIPER_MODEL_ASSETS` to
  manifest-driven `piper-model-release-v1` templates (IDs/install paths/
  licenses unchanged, 1.1.0 artifacts); remove piper special cases in
  planner/builder/metadata; `build_piper_voice_assets.py`; config/planner/
  workflow/tests/docs; targeted publish + smoke.

### Phase 4 — piper-streaming (`Ravino/voicego-engine-piper-streaming`)
- External repo: vendor patched eSpeak NG 1.52 + ORT 1.24.4 libs/headers +
  `piper_streaming_tts` C++ wrapper (port ORT/phonemizer/cache/scheduler/
  sanitizer/params/LRU/hybrid threshold) + CLI/tests/qualification evidence;
  move `piper_streaming_models.py`, `build_piper_streaming_assets.sh`,
  `requirements-piper-streaming.txt`, qualification r5, native build scripts
  and patch; runtime libs + licenses/source offer; publish engine release and
  `voicepacks-v1` (byte-parity with current 5 model archives).
- Main repo: add `piper-streaming-engine`, `piper-streaming-voice-packs`;
  thin plugin (`native.go`, remove `ort.go`/`espeak_real.go`/`phonemizer.go`/
  `espeak_cache.go`/`scheduler.go`/`sanitize.go`/`third_party`),
  `pluginVersion` 1.1.0; remove `piper-streaming-tests` source staging
  (keep bundle+archive contract test/smoke); `build_piper_streaming_voice_assets.py`;
  metadata/provenance/recipes; planner/assemble/verify/data-assets; freeze old
  entries/scripts; tests/docs; targeted publish + smoke + latency comparison.

### Phase 5 — deprecation/cleanup
- After the deprecation window, remove frozen in-repo recipes/scripts/lock
  entries/tests; update automation runbook; record new CI baseline alongside
  `52931146459`.

### Owner actions (non-code)
1. Confirm direction and repo names `Ravino/voicego-engine-{rhvoice,espeak,piper,piper-streaming}` (public, Actions enabled); create/push initial repos or approve creation by implementers.
2. Approve license policy/allowlist for RHVoice voices (including existing nonfree/unknown voices) and piper model rehosting; confirm RHVoice `GPL-2.0-only` metadata (and whether legal review is required) before first public `voicepacks-v1`.
3. Confirm whether external engine repos may be created/updated by automation and whether to configure the optional dispatch GitHub App/PAT (`Contents: write` on `Ravino/voicego`) for immediate bump triggers; otherwise weekly polling suffices.
4. Confirm piper model migration (catalog-hosted 1.1.0 `.tar.gz`, +335 MB on `plugin-catalog`) vs keeping direct upstream URLs.
5. Approve plugin version bumps (`rhvoice` 1.1.0, `espeak` 1.1.0, `piper` 1.2.0, `piper-streaming` 1.1.0) and targeted publish dispatch after each migration.

## 8. Open questions

1. Should RHVoice's 18 existing Russian voices (including CC-BY-NC-ND/unknown) be republished on `voicego-engine-rhvoice` `voicepacks-v1` (same bytes/version), or should a free-redistribution subset be published with the rest kept in the current `plugin-catalog` release/user-local installs? Owner/legal decision needed before Phase 2 publication.
2. Is `GPL-2.0-only` the accepted SPDX metadata for RHVoice given upstream license ambiguity (LGPL-2.1+ docs vs GPLv2 root vs MAGE GPLv3)? Build disables MAGE; legal review recommended.
3. For piper classic, is rehosting the five model archives on `plugin-catalog` (asset version 1.1.0, deterministic `.tar.gz`, +≈335 MB release size) acceptable, or should catalog artifact URLs remain pointed at the external engine repository release assets (smaller catalog, external host dependency)?
4. Should data releases stay full-snapshot `voicepacks-vN` tags (simple watch/pin, duplicate unchanged bytes per update) or adopt sparse snapshots + manifest-aware watch later if storage grows?
5. Engine repo release builds: confirm use of Debian 11 container images on GitHub-hosted runners for both arches (free for public repos) vs cross-compilation; needed for `min_glibc: 2.31` and GLIBCXX baseline.
6. Should `espeak-ng` migration be planned as a follow-up ADR (owner said it stays default; currently in-repo), after this pattern stabilizes?
7. Auto-bump cadence and approval: weekly watch + engine-repo scan is assumed; if faster turnaround is wanted, enable the optional dispatch and/or raise schedule frequency per ADR-0023 §3.6.1.
