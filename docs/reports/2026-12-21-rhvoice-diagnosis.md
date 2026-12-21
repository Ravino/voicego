# RHVoice engine diagnosis — 2026-12-21

**Agent:** linux-platform-engineer
**Scope:** end-to-end check of the RHVoice engine plugin (`cmd/voicego-engine-rhvoice`, build tag `rhvoice_real`), its runtime prerequisites, distro packaging, documentation, and safe local verification.
**Repository state:** no shared code, packaging, CI, or `.claude/` files were modified; no commits were made. All build/test artifacts are under `/www/voicego/build/rvoice-diag/` and the isolated test daemon tree `/tmp/user/1000/voicego-test/rhdiag*`.

## 1. Verdict and root cause

The RHVoice plugin itself works end-to-end once its runtime dependencies are present. The reported failure on the host is an **uninstalled system runtime**, not a plugin build or protocol bug:

- No RHVoice packages, shared libraries, headers, or voice data are installed on the host (`dpkg -l 'librhvoice*' 'rhvoice*'` empty; `ldconfig -p | grep -i rhvoice` none; `/usr/share/RHVoice` absent).
- The shipped release plugin `/home/evgeniy.nekrasov/.local/libexec/voicego/voicego-engine-rhvoice` (md5 `88545b6ae35ed440180d36ba406ac05e`, identical to `/www/voicego/build/release-v2.5.0/voicego-2.5.0-linux-amd64/usr/libexec/voicego/voicego-engine-rhvoice`) is a UPX-packed ELF with `DT_NEEDED: libRHVoice.so.5`, `libc.so.6`, and **no RUNPATH/RPATH** (decompressed copy at `build/rvoice-diag/unpacked/installed-rhvoice.elf`).
- Executing it directly fails with rc 127:

  ```text
  voicego-engine-rhvoice: error while loading shared libraries: libRHVoice.so.5: cannot open shared object file: No such file or directory
  ```

- A scratch `voicegod -lint` with only `rhvoice` configured reproduces the production failure: `go-plugin` reports `exit status 127`, supervisor logs `engine spawn failed; excluding` and `eager engine failed boot; excluded`, and lint exits 1 because no engine is available. With other engines present, RHVoice is simply WARN-excluded according to the existing graceful-degradation behavior (`docs/INSTALL.md:277-290`).

So the shipped enablement (`configs/release/voicego.toml` enables `rhvoice`, `load = "eager"`, `validate = "warn"`) is correct for an installed package set, but the default installation does not pull RHVoice (Debian `.deb` only lists it under `Suggests`) and the documentation does not give a complete, correct install path.

## 2. Plugin build, runtime linkage, configuration, and failure modes

### Build and linkage

- `cmd/voicego-engine-rhvoice/backend_real.go:17` links the system library with `#cgo rhvoice_real LDFLAGS: -lRHVoice`; the plugin header is `<RHVoice.h>`. The default build (`!rhvoice_real`) is a stub.
- Make targets: `make engine-rhvoice` builds the stub; `make engine-rhvoice-real` builds with `-tags rhvoice_real` (`Makefile:511-518`); release builds use `scripts/build_release.sh:379` with `rhvoice_real`.
- Runtime dependency chain verified with `readelf -d` on Debian 13 libraries:
  - plugin → `libRHVoice.so.5` (`SONAME libRHVoice.so.5`)
  - `libRHVoice.so.5` → `libRHVoice_core.so.10`, `libstdc++.so.6`, `libgcc_s.so.1`, `libc.so.6`
  - `libRHVoice_core.so.10` → `libsonic.so.0`, `libstdc++.so.6`, `libm.so.6`, `libgcc_s.so.1`, `libc.so.6`
- **`librhvoice-audio2` (`libRHVoice_audio.so.2`) is not needed by the plugin.** Nothing in the plugin or its `libRHVoice.so.5`/`core` chain references it; only the separate `librhvoice-dev` package pulls it, and `librhvoice-audio2` itself pulls `libportaudio2`.
- There is no RHVoice-specific environment variable in the runtime path. The dynamic loader uses the system loader paths (`ldconfig`); `LD_LIBRARY_PATH` was used only in the scratch test because the Debian packages were extracted rather than installed. The plugin receives its config path through `VOICEGO_PLUGIN_CONFIG` (`configs/engines/rhvoice.toml:13-15`).

### Data path, catalogue, and validation

- Default packaged config (`configs/release/engines/rhvoice.toml:11,17-18`): `data_path = "/usr/share/RHVoice"`, `default_voice = "Irina"`, `default_language = "ru"`.
- `data_path` holds `voices/` and `languages/`; an empty value selects librhvoice's compiled-in default (`cmd/voicego-engine-rhvoice/config.go:16-20`).
- `RHVoice_new_tts_engine` is called with `data_path` and NULL config/resource paths (`backend_real.go:31-45`). Init failure produces `rhvoice: init failed: RHVoice_new_tts_engine returned NULL (data_path=...)` (`backend_real.go:119`).
- Init requires a non-empty catalogue (`engine.go:194`) and, when `default_voice` is non-empty, exact membership in the catalogue (`engine.go:201-202`); otherwise the engine fails init.
- `Validate` checks voice and language against the catalogue; `hasVoice` compares names **exactly, case-sensitively** (`catalog.go:125-134`, `engine.go:259-288`).
- `Synthesize` uses an explicit request voice as-is; it does not itself validate the request voice against the catalogue (`engine.go:724-739`). In the probe, `Validate("BDL")` returned false, but a direct `Synthesize` with `"BDL"` still produced 84 chunks / 80,640 bytes, indicating librhvoice fell back internally. voicegod normally validates/catalog-fallbacks before dispatch; this is a minor residual diagnostic gap, not the install failure.

### Observed failure modes

| Condition | Observed result | Fix |
|---|---|---|
| `libRHVoice.so.5` missing | Plugin process loader error, rc 127; voicegod excludes engine | Install `librhvoice5` (+ matching core via package dependency) |
| Library present, `data_path` nonexistent | rc 1, `rhvoice: init failed: RHVoice_new_tts_engine returned NULL (data_path="...")` | Install voice data or set correct `data_path` |
| `data_path = ""`, no `/usr/share/RHVoice` on scratch test | rc 1, same NULL init error with `data_path=""` | Same |
| English-only data, default `Irina` | rc 1, `rhvoice: init failed: default_voice "Irina" not in catalogue` | Install `rhvoice-russian`, or set `default_voice = "Alan"` / `""` and `default_language = "en"` |
| `default_voice = "BDL"` (uppercase docs spelling) | Exact-match init failure (`hasVoice` false); `Validate("BDL")` false | Use actual catalogue name `Bdl` (likewise `Clb`, `Slt`); or `Alan` |
| `librhvoice-audio2` absent | No effect on plugin: it is not in the plugin dependency chain | Do not install it just for voicego |

## 3. Local verification: what works with real RHVoice 1.14.0

No global packages were installed. Debian 13 packages (version `1.14.0-2`, non-free) were downloaded to `build/rvoice-diag/debs/` and extracted to `build/rvoice-diag/root/` (and English-only to `build/rvoice-diag/root-en/`):

- `librhvoice5`, `librhvoice-core10`, `librhvoice-dev`, `librhvoice-audio2`, `rhvoice-russian`, `rhvoice-english`.
- Extracted public header `root/usr/include/RHVoice.h` is byte-identical (`diff -q`) to upstream master `RHVoice/RHVoice` `src/include/RHVoice.h` (upstream default version 1.19.2), confirming source compatibility across the package range examined.
- Extracted catalogue contains 24 voices: 18 Russian (`Aleksandr`, `Aleksandr-hq`, `Anna`, `Arina`, `Artemiy`, `Elena`, `Evgeniy-Rus`, `Irina`, `Mikhail`, `Pavel`, `Tatiana`, `Timofey`, `Umka`, `Victoria`, `Vitaliy`, `Vitaliy-ng`, `Vsevolod`, `Yuriy`) and 6 English (`Alan`, `Bdl`, `Clb`, `Evgeniy-Eng`, `Lyubov`, `Slt`), all advertised at 24,000 Hz. Voice directories are lowercase (`/usr/share/RHVoice/voices/irina/voice.info`), while `voice.info` names and catalogue profile names are exact-case.

### Fresh `rhvoice_real` build and gRPC probe

Built with the local Go 1.26.12 toolchain and the extracted headers/libs (`build/rvoice-diag/plugin-real/voicego-engine-rhvoice`, 19,726,328 bytes; `DT_NEEDED: libRHVoice.so.5`, `libc.so.6`). A standalone gRPC probe (`build/rvoice-diag/probe-client/probe-client`) reported:

- `GetInfo`: name `rhvoice`, plugin `1.0.0`, library `1.14.0`, protocol `1.3`, SDK `1.3.0`, default format `PCM_S16LE`, default voice `Irina`, default language `ru`.
- Languages: `en` (US), `ru` (RU); 24 voices as above.
- `Validate`: `Irina` true; `Bdl` true; `BDL` false (exact case).
- Fresh-engine synthesis of Russian `Irina`: 135 chunks, 129,360 bytes, 24,000 Hz, first chunk 102.25 ms, total 128.65 ms (cold lazy voice-data load).
- Warm synthesis of `Bdl`: 84 chunks, 80,640 bytes, 24,000 Hz, first chunk 2.47 ms.
- English-only data tree with `default_voice = "Alan"`, `default_language = "en"`: 80 chunks, 76,080 bytes, 24,000 Hz, first chunk 35.9 ms, total 49.3 ms.
- The shipped release plugin (`installed-rhvoice` with extracted libraries) produced the same Russian synthesis: 135 chunks, 129,360 bytes, 24,000 Hz, first chunk 111.48 ms, total 139.48 ms, rc 0.

### `voicegod -lint`

With the release `voicegod` and release plugin, extracted 1.14 libraries, and a scratch null-sink config: rc 0; log lines include `engine ready engine=rhvoice voices=24` and `engine warmed engine=rhvoice duration=91.599587ms`; final `voicegod: config and plugin catalogs valid` (`build/rvoice-diag/test-daemon/lint.log`).

### Isolated test daemon and SSIP

Started via `scripts/start_test_daemon.sh` under the assigned `/tmp/user/1000/voicego-test/rhdiag*` paths with:
- release `voicegod` and release plugin (harness guard verified md5 `0a17fb9e6f5c127a32af59f8a15655d2` and `88545b6ae35ed440180d36ba406ac05e`, FRESH; pid 1786667),
- null output sink, own socket `/tmp/user/1000/voicego-test/rhdiag.sock`, own config/HOME/runtime paths,
- extracted RHVoice libraries via the launcher's `LD_LIBRARY_PATH` and `config-114.toml` pointing at the extracted data tree.

Observed (`/tmp/user/1000/voicego-test/rhdiag.log`):
- Engine ready with 24 voices; warmup synth 44 chunks / 42,240 bytes in 85 ms.
- SSIP (`python` client): `SET SELF OUTPUT_MODULE rhvoice` → `216`, `SET SELF VOICE Irina` → `209`, `SET SELF LANGUAGE ru` → `201`, `SPEAK` Russian text followed by dot terminator → `225-1` / `225 OK MESSAGE QUEUED`.
- Server resolved `resolved_engine=rhvoice resolved_voice=Irina resolved_lang=ru`; synthesis 143 chunks / 136,800 bytes / 24,000 Hz / 106 ms; null sink opened at 24,000 Hz. No production service or audio daemon was signalled or used.
- The test daemon and later leftover standalone probe were stopped by verifying the owned PID/process group and sending `TERM` to that group only; both are gone.

## 4. Distribution support and packaging

| Distribution | RHVoice package/version | Runtime install (typical) | Soname/data notes | Verification here |
|---|---|---|---|---|
| Debian 13 trixie | `1.14.0-2` in **non-free** | `apt install librhvoice5 rhvoice-russian` (optional `rhvoice-english`) | `librhvoice5` → `librhvoice-core10`; `libRHVoice.so.5`; data `/usr/share/RHVoice`; Russian default `Irina` | Verified by extracting and running 1.14.0-2; minimal apt simulation installs exactly `librhvoice-core10`, `librhvoice5`, `rhvoice-russian` (3 packages) |
| Debian 12 bookworm | `1.8.0+dfsg-3` in non-free | same package names; let apt choose matching core | `libRHVoice.so.5`; never hardcode a core package name | Package metadata checked only |
| Ubuntu 22.04 jammy | `1.2.3+dfsg-3` in multiverse; core `librhvoice-core4` | enable multiverse; `apt install librhvoice5 rhvoice-russian` | same soname family; data `/usr/share/RHVoice` | Release plugin is built on jammy per `.github/workflows/release.yml`; not runtime-tested with jammy libs in this investigation |
| Ubuntu 24.04 noble | `1.8.0+dfsg-3build3` in multiverse; core `librhvoice-core7` | same | same | Package metadata checked only |
| Arch Linux | official `extra` `rhvoice 1.16.5-1`; `extra-testing` `1.18.5-1` | `pacman -S rhvoice-voice-irina` (pulls `rhvoice-language-russian` and `rhvoice`); English voice packages optional | files show `libRHVoice.so.5` (5.2.0 / 5.4.0), `libRHVoice_core.so.10` (10.1.0 / 10.3.0); data under `/usr/share/RHVoice`; `rhvoice` depends on `libpulse`, `libsonic`, `portaudio`, `speech-dispatcher` | Package metadata/file lists checked online; downloads timed out, so runtime not tested |
| Fedora | No official package found | Not available via standard repos; upstream points to third-party COPR `lostmemories/RHVoice` | — | `src.fedoraproject.org` API returned 0 projects; packages page 404; not tested |

Additional Debian apt behavior verified by `apt-get -s`:
- `apt install librhvoice5 rhvoice-russian` selects exactly `librhvoice-core10`, `librhvoice5`, `rhvoice-russian` (because `rhvoice-russian` provides `rhvoice-voice` satisfying `librhvoice-core10`'s `rhvoice-english | rhvoice-voice` dependency).
- `apt install librhvoice5` alone selects `rhvoice-english` (not Russian), so an English-only install will fail the shipped default `Irina`/`ru`.
- `rhvoice-russian`/`rhvoice-english` respectively provide the voice data; `librhvoice-audio2` adds `libportaudio2` but is not required by the plugin.

### Bundled/source build assessment

Bundling a portable RHVoice library/voice tree with voicego is not realistic as a lightweight fix:
- Upstream `RHVoice/RHVoice` CMake uses C++17/C++20 (minimum CMake 3.9) and a very large submodule set in `.gitmodules` (Boost components, Sonic, CLDR, language modules, all voices, sanitizer helpers); building requires recursive clone and audio backends.
- Upstream `doc/en/Compiling-on-Linux.md` is stale (still describes SCons), and `doc/en/Packaging-status.md` is stale (lists AUR/PPA/COPR). The Debian Russian voice package alone is ~144 MB compressed.
- The plugin intentionally links the distro's `libRHVoice.so.5`; using system packages is the appropriate portable path. A dlopen fallback would still require the same library and voice data and would add complexity without removing the install prerequisite.

## 5. Minimal user instructions

### Debian 12/13

1. Enable the Debian **non-free** component if `apt-cache policy librhvoice5` shows no candidate. For Debian 12/13 deb822 sources, edit `/etc/apt/sources.list.d/debian.sources` so the `Components:` line includes `non-free` (for example `Components: main non-free`), or add `non-free` to your `/etc/apt/sources.list` line, then run `sudo apt update`.
2. Install the library and Russian voice data:

   ```bash
   sudo apt update
   sudo apt install librhvoice5 rhvoice-russian
   # optional English voices:
   sudo apt install rhvoice-english
   ```

   `librhvoice5` automatically pulls the release-matching `librhvoice-core*` package; do not hardcode `librhvoice-core10` on other releases. `librhvoice-audio2` is **not** needed for voicego's plugin.

3. Verify and restart:

   ```bash
   voicegod -lint -config /etc/voicego/voicego.toml
   # expect an "engine ready" line with engine=rhvoice voices=24 (or at least >0)
   systemctl --user restart voicegod.service
   journalctl --user -u voicegod -b | grep -E 'engine ready.*rhvoice|engine warmed.*rhvoice'
   ```

   For a per-user install, use `~/.config/voicego/voicego.toml` and the corresponding user binary/config; if voicegod is not installed as a service yet, start it as documented in `docs/INSTALL.md`.

### Ubuntu 22.04 / 24.04

```bash
sudo apt update
# only if add-apt-repository is not installed:
sudo apt install software-properties-common
sudo add-apt-repository -y multiverse
sudo apt update
sudo apt install librhvoice5 rhvoice-russian
# optional English voices:
sudo apt install rhvoice-english
```

Then run the same `voicegod -lint` / restart / journal verification above.

### Arch Linux

```bash
sudo pacman -S rhvoice-voice-irina
# optional English voices (exact package names):
sudo pacman -S rhvoice-voice-alan rhvoice-voice-bdl rhvoice-voice-clb rhvoice-voice-slt
```

`rhvoice-voice-irina` depends on `rhvoice-language-russian`, which depends on `rhvoice`, so the full runtime is pulled. Verify with the same `voicegod -lint`/journal commands.

### English-only configuration

If only `rhvoice-english` is installed and you do not want Russian data, edit `/etc/voicego/engines/rhvoice.toml`:

```toml
default_voice = "Alan"   # exact case; other English voices: Bdl, Clb, Evgeniy-Eng, Lyubov, Slt
default_language = "en"
```

`default_voice = ""` is also accepted (the plugin skips the default-voice catalogue check and lets RHVoice choose). `BDL`, `CLB`, `SLT` do not exist as RHVoice profile names; use `Bdl`, `Clb`, `Slt`.

### Building the plugin from source (only if needed)

The release binaries already use the real backend. For a local source build, install the dev headers and runtime data (`sudo apt install librhvoice-dev librhvoice5 rhvoice-russian` on Debian/Ubuntu), then run `make engine-rhvoice-real`; `make engine-rhvoice` builds the **stub**, not the real plugin.

## 6. Documentation, packaging, CI gaps and proposed fixes (not implemented)

1. **Wrong package names in `docs/LISTENING.md:77`:** says `rhvoice-en` / `rhvoice-ru`; actual packages are `rhvoice-english` / `rhvoice-russian`.
2. **Systematically wrong English voice casing:** `docs/INSTALL.md:369`, `docs/ENGINES.md:124`, `configs/engines/rhvoice.toml:4,32`, `configs/release/engines/rhvoice.toml:14`, `cmd/voicego-engine-rhvoice/rhvoice.example.toml:4,32`, and `cmd/voicego-engine-rhvoice/backend_stub.go:99-101` list `BDL`, `CLB`, `SLT`. Real RHVoice 1.14 exposes `Bdl`, `Clb`, `Slt`; `hasVoice` is exact-case, so these documented values fail init/validation. The stub catalogue mirrors the wrong casing, and `catalog_test.go:11` also uses `BDL`, so stub tests cannot catch this. Fix docs/config comments, update stub/test fixtures to real names, and consider listing all six English names.
3. **Unnecessary `librhvoice-audio2` recommendation:** `docs/INSTALL.md:261,273-274`, `packaging/deb/DEBIAN/control.in:8`, and `README.md:446` point users at `audio2` (which pulls `libportaudio2`); it is absent from the plugin/library DT_NEEDED chain. Update docs to the minimal `librhvoice5 rhvoice-russian` command and note it is only needed for standalone RHVoice audio utilities, if at all.
4. **Incomplete install instructions:** `docs/INSTALL.md:76-79,270-275` mentions enabling Debian non-free / Ubuntu multiverse but gives no exact command; `README.md:446` lists only `librhvoice-dev` and voice data. Add Debian deb822 / sources.list and Ubuntu `add-apt-repository multiverse` steps, the minimal apt command, the English-only `default_voice` note with exact case, and verification (`voicegod -lint`, journal `engine ready ... voices=24`).
5. **Confusing lint/error behavior on missing engine:** missing library logs the loader error and excludes the engine; with only RHVoice enabled, `-lint` exits 1 with `no engine available after boot`, while with another engine enabled it only warns/excludes. Documentation should tell users to grep for `engine ready.*rhvoice`, not rely solely on lint exit status.
6. **Better actionable init error (proposed small Go change):** in `cmd/voicego-engine-rhvoice/engine.go:201-202`, include the installed catalogue voice names in the `default_voice ... not in catalogue` error (and optionally note when only English voices are present), so an English-only install or uppercase typo is self-explanatory. Also consider whether `Synthesize` should reject an unknown request voice explicitly instead of relying on librhvoice's internal fallback; check server catalog-aware fallback interactions before changing.
7. **CI/test coverage gap:** `make ctest` (`scripts/run_ctest.sh`) covers espeak/espeak-ng/jack/pipewire only, not RHVoice; `.github/workflows/ci.yml:245-253` installs `librhvoice-dev` and runs `CTEST_STRICT=1 make ctest`, not RHVoice runtime tests. `make real-prereq-tests` is opt-in and not in the workflow; `cmd/voicego-engine-rhvoice/native_prereq_test.go:160-174` hardcodes `/usr/share/RHVoice` and runs `TestReal_Catalogue`, which expects `ru` voices. `backend_real_test.go` also hardcodes `/usr/share/RHVoice`. Add a CI lane or extend the existing real-prereq test with explicit `librhvoice5` + `rhvoice-russian` (and optionally `rhvoice-english`) installation, or make the data path configurable/skip clearly when Russian data is absent. The release workflow does install `rhvoice-russian` on Ubuntu 22.04, while its comment notes the jammy `rhvoice_real` compile was unverified locally.
8. **Suggested package metadata / docs policy:** keep Debian `.deb` RHVoice in `Suggests` (main-package dependency/recommendation policy around non-free), but make the docs and error messages actionable; do not auto-pull non-free data via hard `Depends`. Arch optdepends already list the right package family and Russian Irina; `packaging/arch/build_arch_pkg.sh:428-436` performs an optional RHVoice ABI smoke with `rhvoice rhvoice-language-russian rhvoice-voice-irina`.

## 7. Risks and open questions

- **Arch runtime unverified:** Arch package metadata/file lists show stable SONAMEs (`libRHVoice.so.5`, `libRHVoice_core.so.10`) and the expected data layout, but package downloads from the mirror timed out. Arch 1.16.5/1.18.5 behavior remains untested; the header/SONAME evidence is favorable.
- **Ubuntu runtime unverified locally:** jammy/noble package metadata and release-plugin build provenance were checked, but no jammy/noble libraries were executed here. Debian 1.14 was fully exercised; the release plugin built on jammy (1.2.3 headers/libs) ran against 1.14 successfully, supporting forward compatibility.
- **Extracted vs installed libraries:** all runtime tests used extracted Debian packages with `LD_LIBRARY_PATH`; no global package installation was performed (owner approval required for system packages). Loader resolution after `apt install`/`ldconfig` should match the same SONAMEs, but a real installed-package run was not done on this host.
- **Scope of tests:** the full `make gate`/stub Go suite was not run, and the real `TestReal_*` Go tests were not run because they hardcode `/usr/share/RHVoice`. Verification here used standalone C/gRPC probes, `voicegod -lint`, and an isolated null-sink test daemon with SSIP. No production service, PipeWire/JACK/ALSA daemon, Orca, or session bus was touched.
- **Residual plugin behavior:** unknown request voice in direct `Synthesize` produced audio despite `Validate` returning false; whether this is intentional fallback or a gap worth changing should be decided against voicegod's server-side validation/fallback contract.
- **Other engines:** missing espeak libraries can independently exclude other engines; that is outside this RHVoice diagnosis.
