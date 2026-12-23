# Real-tag native plugin bundles — rebuild at HEAD 77977a4 (2026-12-23)

Source commit: `77977a4f889255c8a2b665efc83ddfaeff8f4cbc` (2026-12-22 18:36:03 +0300).
Host: Debian 13 (trixie), x86_64, 30 GB RAM / 18 GB available; Go 1.26.12
from module-cache toolchain (`GOROOT=/home/evgeniy.nekrasov/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.26.12.linux-amd64`).
Worktree already had unrelated uncommitted completion edits (`cmd/voicego/plugin.go`,
`internal/ctl/*`, `internal/complete/`); untouched. No tracked files were modified.

## Artifacts (final, in owned build paths)

| Engine | Path | Total size | Binary sha256 | Built (mtime) |
|---|---|---|---|---|
| classic espeak (W6 tar.gz, unsigned) | `build/espeak-classic-plugin/espeak-1.0.0-linux-amd64.tar.gz` (+ `.sha256`) | 9,768,803 B (tar 9,768,705 B) | `9ba6326466b0ee1be52c12082b43ae7ba2e7f783f4529deec28537dae35d38d5` (member `voicego-engine-espeak`, 19,659,168 B) | 2026-12-23 08:00:53 +0300 |
| RHVoice | `build/rhvoice-bundle/` | 19,650,965 B | `6c8e10f55789daff3f890e730448c41a1090a42774440734e618bf05a6c02d55` (19,629,056 B) | 2026-12-23 08:00:43 +0300 |
| Piper | `build/piper-bundle/` | 50,047,004 B | `b1f1a16c96e48bf9d5c95c195fa98dc1a116ce879f13ebe3527d6f9d260d3877` (19,804,904 B) | 2026-12-23 08:00:47 +0300 |
| Newfon | `build/newfon-bundle/` | 22,005,811 B | `4bd19c3e0c4878f156fac2bc47774f5e3d5d6f4386e03eb0916b86699789c27c` (19,603,696 B) | 2026-12-23 08:01:13 +0300 |

Additional hashes:
- espeak tar.gz sha256: `10bdc40619e827111d0831aa8067f8871636b4ff522e00eeda09a180596e926a`; matches `.sha256` file. `plugin.json` source revision `77977a4f8892`; tar members flat USTAR (`espeak-LICENSE.txt`, `espeak.example.toml`, `plugin.json`, `voicego-engine-espeak`), mtime 10800 (epoch 0 +0300).
- Piper libs: `libonnxruntime.so` `88468d42d3381c18a7bd3f99a01f07293ff8c9e38f71fd5bcc5fa08c101d31bf`; `libsherpa-onnx-c-api.so` `4aef18a7e2e8a90c413565c3a1e7f8b8c583f35ed001ec13f3379092aea4152d`; `libsherpa-onnx-cxx-api.so` `dc3b00bc7d768f4de5cb930821e9e43e4dc00649f879f525f07cf35fb0a9c7ec`.
- Newfon: `librulexdb-newfon.so.2` `f772c5fbfc732eed49e6f93f50c0543de43c5aa0a2bd2e0470890d2420ae7e09` (152,720 B); `rulex.db` `1254146891e55538f8638591422c53a3843f1a01f438ede796189b9b21b3a14d` (1,851,392 B). Newfon pinned revision `d3e37c282ae8ce87e7008db9d74a4a252faa19a3`; manifest `source_date_epoch` 1792971156 (2026-10-25, upstream pin time).

Previous stale binaries differed for rhvoice (`91da18a2…`), piper (`76b4c8f0…`), newfon (`ad0d9272…`, 20,346,560 B); librulexdb-newfon.so.2 and rulex.db are byte-identical (native inputs unchanged). espeak `plugin.json` records current HEAD.

## Linkage (file/ldd/readelf)

- espeak: ELF64 x86-64, dynamically linked, not stripped (debug_info). `NEEDED`: `libespeak.so.1`, `libc.so.6`; no RUNPATH. ldd resolves `libespeak.so.1 => /lib/x86_64-linux-gnu/libespeak.so.1` plus transitive pulse/portaudio/sonic/etc. from libespeak.
- RHVoice: not stripped; `NEEDED`: `libRHVoice.so.5`, `libc.so.6`; no RUNPATH. ldd: `libRHVoice.so.5 -> /lib/x86_64-linux-gnu/libRHVoice.so.5`, `libRHVoice_core.so.10`, `libsonic.so.0`, `libstdc++.so.6`, `libgcc_s.so.1`, `libm.so.6`. Manifest `runtime_requirements.libraries = ["libRHVoice.so.5"]`, note system packages `librhvoice5 + rhvoice-*` data, default `data_path=/usr/share/RHVoice`.
- Piper: not stripped; `NEEDED`: `libsherpa-onnx-c-api.so`, `libc.so.6`; `RUNPATH [$ORIGIN/lib:$ORIGIN]`. ldd resolves bundled `lib/libsherpa-onnx-c-api.so` and `lib/libonnxruntime.so`. Each bundled lib has `RPATH [$ORIGIN]`; SONAMEs `libonnxruntime.so`, `libsherpa-onnx-c-api.so`, `libsherpa-onnx-cxx-api.so`. Manifest runtime requirements: those 3 libs in `lib/`, user-supplied VITS models, runpath `$ORIGIN/lib:$ORIGIN`.
- Newfon: not stripped; `NEEDED`: `librulexdb-newfon.so.2`, `libm.so.6`, `libc.so.6`; `RUNPATH [$ORIGIN]`. ldd resolves `librulexdb-newfon.so.2` from bundle directory; lib SONAME `librulexdb-newfon.so.2`, `NEEDED libc.so.6`. `locale/ru_RU.KOI8-R` bundled and manifest `locale.bundled=true, verified=true, source=generated`; `rulex.db` present.

Stripping: all binaries retain debug_info; builders do not strip and manifests embed binary sha256, so stripping was left unchanged.

## Host prerequisites observed

- Classic espeak: `libespeak-dev`/`libespeak1` dpkg status `iU` (unpacked, unconfigured) but `/usr/include/espeak/speak_lib.h` and `/usr/lib/x86_64-linux-gnu/libespeak.so` exist; `espeak-data` installed; build succeeded.
- RHVoice: `librhvoice-dev` status `iU`; header is `/usr/include/RHVoice.h` (NOT `RHVoice/RHVoice.h`), `librhvoice5` gives `libRHVoice.so`/`libRHVoice.so.5`, `libRHVoice_core.so.10`, `libsonic.so.0`. No pkg-config file, but builder locates header and lib directly. `libRHVoice.so.5` runtime present; `rhvoice-russian` data in `/usr/share/RHVoice` (18 ru + 6 en voices).
- Piper: sherpa-onnx Go module v1.13.2 in project module cache; bundled libs came from cache; `patchelf` available. Runtime models are user-supplied.
- Newfon: pinned checkout reused at `build/pr1-upstream/newfon` (HEAD `d3e37c28…`, clean; required submodules Newfon_core/rulex/lmdb at pinned revs); build.py ran native Go tests and locale generation (`localedef`). No network required.

## Verification run (isolated)

- `voicego-plugin check` (fresh build of `cmd/voicego-plugin` at HEAD, isolated `HOME`/`XDG_*` under `build/catalog-build/xdg/<engine>`):
  - rhvoice: `{"ok":true,...}` rc 0.
  - espeak (extracted tar member + `espeak.example.toml`): `{"ok":true,...}` rc 0.
  - newfon: `{"ok":true,...}` rc 0.
  - piper: handshake/catalogue succeeds with an existing models dir (`build/c-cpp-scratch/models/vits-piper-en_US-amy-low`, a 1-byte fake ONNX fixture); synthesis fails only at model load (`NewOfflineTts returned nil`), expected without a real VITS model. With no `models_path` it fails init by design.
- Installer contract tests (`TEST_TMP_ROOT=build/catalog-build/install-tests`): rhvoice 15/15, piper 15/15, espeak 15/15, newfon 17/17 — all passed, 0 failed.

## Logs

`build/catalog-build/{rhvoice,piper,espeak,newfon}.log`, `*-install-test.log`, `check-{rhvoice,espeak,newfon}.json`, `piper.check.toml`.
