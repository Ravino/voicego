# Release variants: default (unpacked) + UPX

Status: architecture decision, 2026-12-25. Read-only analysis of the release
pipeline; no code changed. Detail backing the orchestrator brief.

> **Implementation update (2026-12-25):** the decision below is unchanged, but
> the final implementation narrowed pinned-UPX availability: pinned UPX 4.2.4
> is installed only for the `upx` build leg and `verify` (where
> `scripts/release_check.sh` enforces both packing directions). The default
> build leg neither installs nor invokes UPX; its packing check is skipped
> without UPX and the strict unpacked assertion runs in `verify`. The Arch
> packaging smoke test installs the distro `upx` inside the Arch container
> (packaging-side only). `make release` now rejects invalid or conflicting
> explicit `RELEASE_VARIANT`/`RELEASE_UPX` values at parse time, even under
> `make -n`. `arch-package` now has `needs: [meta, verify]` and runs after
> `verify`, downloading the verified `voicego-verify-<ver>` artifact (needed
> because per-asset `.sha256` sidecars are created by `verify`).

## Context

Owner decision: every release ships two variants:

1. **default** — all binaries not UPX-packed (fast startup; UPX costs
   ~0.57 s CPU per `voicego` CLI invocation vs ~0.013 s raw, breaking shell
   completion and adding `voicego say` latency).
2. **upx** — all binaries packed with `upx --best --lzma`, clearly marked as
   the UPX variant, for size-critical users.

Default artifact names stay backward compatible. Both variants are built in
the release pipeline, preferably in parallel.

Current anchors: `scripts/build_release.sh:191` (`UPX="${UPX:-1}"`),
`scripts/build_release.sh:230` (stage dir), `scripts/build_release.sh:507`
(source snapshot), `scripts/build_release.sh:557` (UPX pack),
`.github/workflows/release.yml:111` (`release` job), `:219`
(`UPX=1 scripts/build_release.sh`), `:274` (assert exactly one tarball+deb),
`:345` (`arch-package`), `scripts/release_check.sh:788` (deb `Package` must be
`voicego`), `:1175-1201` (UPX check only asserts packed; unpacked is a skip),
`packaging/build_packages.sh:260-261,318` (names/top dir),
`packaging/arch/build_arch_pkg.sh:322,475` (`voicego` hardcodes).

## Decision

### 1. Naming scheme

Variant marker is `-upx` after `-linux-<arch>` for tarballs and `voicego-upx`
as the package name for deb/Arch. Default names are unchanged.

| Artifact | default (unpacked) | upx |
|---|---|---|
| Tarball | `voicego-<ver>-linux-<arch>.tar.gz` (unchanged) | `voicego-<ver>-linux-<arch>-upx.tar.gz` |
| Tarball top dir | `voicego-<ver>-linux-<arch>/` (unchanged) | `voicego-<ver>-linux-<arch>-upx/` |
| deb file | `voicego_<debver>_<arch>.deb` (unchanged) | `voicego-upx_<debver>_<arch>.deb` |
| deb `Package` | `voicego` | `voicego-upx` |
| deb relationships | `Conflicts: voicego-upx` | `Provides: voicego`, `Conflicts: voicego`, `Replaces: voicego` |
| deb `Description` | unchanged | starts `SSIP-compatible speech server (UPX-packed variant)` |
| Arch file | `voicego-<pkgver>-<pkgrel>-<arch>.pkg.tar.zst` (unchanged) | `voicego-upx-<pkgver>-<pkgrel>-<arch>.pkg.tar.zst` |
| Arch `pkgname` | `voicego` | `voicego-upx` |
| Arch relationships | `conflicts=('voicego-upx')` | `provides=('voicego')`, `conflicts=('voicego')` |
| Source tarball | `voicego-<artifact_version>-src.tar.gz`, top `voicego-<version>/` — **shared, one copy** | same file |
| SBOM | `voicego-<artifact_version>.sbom.cdx.json` — **shared, one copy** (deterministic module graph, no binary hashes) | same file |
| Checksums | one combined `SHA256SUMS`; per-asset `<asset>.sha256` | included in the same `SHA256SUMS`; own `<asset>.sha256` |
| `build-info.txt` | adds `variant=default`, keeps `upx=0` | adds `variant=upx`, keeps `upx=1` |

Installed paths are identical between variants (`/usr/bin`, `/usr/libexec/voicego`,
`/etc/voicego`, docs, `build-info.txt`), so per-user `install.sh` works with
either tarball. Debs/Arch packages are mutually exclusive through `Conflicts`
and interchangeable via `Provides`.

`release_check` version detection: the tarball version is everything before
`-linux-*` (`scripts/release_check.sh:347`), so `-upx` after the arch never
enters the version; source lookup stays `voicego-<ver>-src.tar.gz`. deb
version extraction must handle both `voicego_...` and `voicego-upx_...`.
No-argument autodetect (`scripts/release_check.sh:130`) must not silently
choose a variant; prefer the default tarball, require explicit args for upx
(or accept multiple artifacts), and fail if a variant suffix and `build-info`
variant disagree.

### 2. Workflow structure

Recommendation: parallel per-variant full builds through a matrix, with one
shared source/SBOM and one final publish job. Alternative considered:
build once and copy the stage for packing — rejected because the stage is large,
`build_release.sh` is monolithic, and matrix isolation keeps each variant's
enforcement honest; cost is one extra Go build (cheap versus native engine
builds). Owner prefers parallel builds.

Jobs in `.github/workflows/release.yml`:

1. **`meta`** — resolve `version`, `tag`, `artifact_version`, `publish`, PGO;
   build the deterministic source snapshot once via a new
   `scripts/build_source_snapshot.sh` helper extracted from
   `build_release.sh:499-555`; upload `voicego-source-<ver>`. No variant.
2. **`build`** — `strategy.matrix.variant: [default, upx]`,
   `fail-fast: false`, `needs: meta`. Each leg installs native deps (the `upx`
   leg also installs pinned UPX 4.2.4), runs
   `ARCH=amd64 GOAMD64=v1 VARIANT=<variant> UPX=0|1 SKIP_SOURCE_SNAPSHOT=1 scripts/build_release.sh`.
   `SKIP_SOURCE_SNAPSHOT=1` avoids two parallel writers of the shared source
   tarball; packaging does not need it. Build leg checks: variant and
   `build-info` fields, tarball top dir, deb `Package`/relationships, stage
   developer-contract paths, and exact packing state when `upx` is available
   (`upx -t` succeeds for all binaries of upx; fails for default; on the
   default leg the check is skipped without UPX and deferred to `verify`).
   Upload internal artifact
   `voicego-build-<ver>-<variant>` (tarball, deb, sidecars).
3. **`verify`** — `needs: [meta, build]`, runs once (not matrix), with Go,
   native deps and pinned UPX. Downloads both build artifacts and the shared
   source; generates the single shared SBOM; prepares sidecars and one
   combined `SHA256SUMS`; runs **one** `scripts/release_check.sh` invocation
   over `default.tar`, `default.deb`, `upx.tar`, `upx.deb`, `src`. One
   invocation reuses the source-snapshot offline-build cache (`SRC_BY_VERSION`)
   and avoids building it twice. `release_check` runs per artifact: install.sh
   smoke, CLI version, metadata/docs/config checks, source snapshot offline
   build/validation, strict UPX positive/negative, linkage (`verify_ldd.sh`
   already decompresses UPX transparently), `-lint`, isolated null-sink
   daemon/SSIP probe, sidecar/`SHA256SUMS`. `verify_ldd.sh` needs no changes.
4. **`arch-package`** — matrix `variant: [default, upx]`,
   `needs: [meta, verify]`, runs after `verify`. Downloads the verified
   `voicego-verify-<ver>` artifact containing tarball, deb, source, SBOM and
   `.sha256`/`SHA256SUMS` (per-asset sidecars are created by `verify`); Arch
   container calls
   `build_arch_pkg.sh --variant <variant> --tarball <variant tar> ...` and
   smoke-tests package name/relationships, expected filename, version, packing
   state, linkage, lint and isolated daemon. Uploads
   `voicego-arch-<ver>-<variant>` (package + `.sha256`).
5. **`publish`** — `needs: [meta, verify, arch-package]`. Downloads everything,
   validates the exact expected asset set (2 tarballs, 2 debs, 2 Arch packages,
   one src, one SBOM, sidecars), recomputes the canonical sorted `SHA256SUMS`
   and all sidecars to eliminate parallel-merge races, writes release notes
   with separate Default and UPX sections plus both Arch packages, and creates
   or updates the GitHub release. Combined workflow artifacts keep the old
   names `voicego-release-<ver>` and `voicego-arch-<ver>` (supersets), so
   automation referencing artifact names still works.

Sequential rejection: publish depends on both variants and Arch so the release
is atomic and `SHA256SUMS` never references a not-yet-built asset; consequence
is an Arch failure blocks core publication (previously core was published
first). Accepted to keep a single canonical checksum set.

Packing enforcement is single-sourced: `VARIANT` and `UPX` must agree
(`default/0`, `upx/1`); `build-info` records both; `release_check` derives the
expected state from `variant` (falling back to `upx` for old artifacts) and
enforces **both** directions: upx requires `upx -t` pass on `voicegod`,
`voicego`, `voicego-plugin` and every built engine; default requires `upx -t`
to fail on all of them. Missing `upx` is an error in auto mode, not a skip;
`UPX_CHECK=0` remains an explicit local offline escape only. The verify job
provides pinned UPX; the Arch smoke image installs the distro `upx` inside
its container (packaging-side only).

### 3. File-level implementation plan

**linux-platform-engineer**

- `scripts/build_release.sh`: flip default `UPX` to `0`; add `VARIANT`
  (`default|upx`, derived when unset, cross-validated); upx stage dir suffix;
  write `variant=` to build-info; add `SKIP_SOURCE_SNAPSHOT`; use extracted
  source helper; variant-aware packaging invocation and fallback names/top
  dir/deb control; broaden sidecar refresh globs and `SHA256SUMS` regexes to
  cover `voicego-upx`; assert packing state after pack.
- `scripts/build_source_snapshot.sh` (new): deterministic `git archive ... |
  gzip -n -9` snapshot, sidecar and checksum merge; reusable by workflow
  `meta` and local `build_release.sh`.
- `scripts/release_check.sh`: relaxed deb `Package` (`voicego` or
  `voicego-upx`) plus `Provides`/`Conflicts`/`Replaces` validation; strict
  positive/negative UPX checks; variant-name/top-dir/build-info consistency;
  no-arg autodetect default-only; update source-snapshot assertions for changed
  Arch PKGBUILD placeholders; update header/docs.
- `packaging/build_packages.sh`: `--variant default|upx` (default `default`),
  validate against build-info, parameterize tar name/top dir, deb filename,
  Package/Provides/Conflicts/Replaces and Description, checksum merge.
- `packaging/deb/DEBIAN/control.in`: placeholders for package name and
  variant relationships/description (default adds `Conflicts: voicego-upx`).
- `packaging/arch/PKGBUILD.in`: placeholders for `pkgname`, provides,
  conflicts; update UPX comment (`:8`) since default is unpacked; keep
  `options=('!strip' '!debug')`.
- `packaging/arch/build_arch_pkg.sh`: `--variant`, build-info cross-check,
  rendered PKGBUILD, output filename, `pacman -Qip` Name/Provides/Conflicts,
  `pacman -Q` package name, packing-state assertion in smoke; remove hardcodes
  at `:322,475`.
- `packaging/arch/aur/voicego-bin/PKGBUILD`: keep default URL/name/provides/
  conflicts unchanged; update comments only. No new AUR package in scope.
- `Makefile`: `RELEASE_UPX ?= 0`, pass/derive variant; update release help
  comments.
- `.github/workflows/release.yml`: implement `meta`/`build`/`verify`/
  `arch-package`/`publish` jobs, matrix and `needs`, pinned UPX availability,
  remove hardcoded single-variant paths and the `:274` exactly-two assertion,
  preserve combined artifact names and release-note structure.
- `scripts/verify_ldd.sh`: no change (UPX decompression path works for both).

**test-engineer**

- New `scripts/test_release_variants.py` (stdlib `unittest`, auto-discovered
  by `python-stdlib-tests` at `.github/workflows/ci.yml:219-226`):
  - workflow structure: two-variant matrix, parallel build legs, needs wiring,
    pinned UPX SHA, exact expected paths/assets, shared source/SBOM, canonical
    checksum step, release notes both variants, unchanged default AUR URL and
    `voicego-release`/`voicego-arch` names;
  - `bash -n` for all touched scripts and new helper;
  - naming/version parsing for both tarball, deb, Arch names and
    `release_check` no-arg/version/source lookup;
  - `build_packages.sh` against a minimal fake stage for both variants:
    filenames, top dir, deb control fields, sidecars, `SHA256SUMS` merge;
  - `build_arch_pkg.sh` variant validation/PKGBUILD rendering (using stubbed
    tools where needed);
  - `release_check.sh` enforcement using a stub `upx` on `PATH`: packed
    artifact with upx=0 rejected, unpacked with upx=1 rejected, deb wrong
    Package rejected, matching pairs accepted (lightweight fixtures);
  - checksum canonicalization/recompute and variant mismatch failures.
- Extend existing release script tests where they assert UPX default or
  artifact count.

**tech-writer**

- `README.md` (artifact list ~369-385, UPX note ~480-484): default fast
  unpacked; optional `-upx` variant and tradeoff.
- `docs/INSTALL.md` (artifact table ~25-28, install ~150-160, §9 ~1070-1102):
  both variants, top-dir/install commands, default `UPX=0`, `UPX=1`/`VARIANT=upx`
  build instructions, startup-latency warning and when to choose UPX, switching
  variants with package Conflicts and config backup.
- `docs/DEPLOYMENT.md` (~471-473), `packaging/README.md`,
  `packaging/arch/README.md` (package names/install/build variant/smoke),
  `scripts/README.md` (~818-893, 929-1047: UPX default 0, names, enforcement,
  new helper, workflow jobs).

### 4. Risks and edge cases

- **AUR `voicego-bin`**: stays pointed at the default tarball, which is now
  unpacked; `release_check` snapshot assertions on exact URL, `pkgname`,
  `provides`, `conflicts` must keep passing. A separate UPX AUR package is out
  of scope.
- **Variant switching/upgrades**: deb/Arch packages have different names with
  mutual Conflicts, so switching requires remove+install; edited conffiles may
  become `.dpkg-old`/`.pacsave` or be restored depending on package state.
  Document backup of `/etc/voicego` before switching. Tarball `install.sh`
  overwrites the same paths in place with no conflict.
- **Backward-compatible downloads**: default tarball/deb/Arch/src/SBOM names
  and URLs unchanged; combined `SHA256SUMS` keeps old entries. Globs for
  default must not accidentally match `-upx`; UPX tarball name places the
  suffix after `-linux-<arch>` precisely so existing version parsing and
  default globs remain unambiguous.
- **Workflow assumptions**: many checks hardcode paths/counts
  (`release.yml:219,230,274,366-393`); every one must be updated and covered
  by tests. Removing the Arch-side checksum/note append hack in favor of
  `publish` avoids races but shifts Arch failures to block publication.
- **Checksum races**: two build legs produce partial `SHA256SUMS`; only the
  `publish` job may emit the canonical combined file and sidecars. Intermediate
  files must not leak into published assets.
- **UPX availability**: strict negative check needs `upx` installed; document
  that local `UPX_CHECK=0` is an explicit escape and never used by CI. Keep
  `env -u UPX upx ...` because `UPX` env var collides with options.
- **Metadata/back-compat**: old artifacts lack `variant=`; derive expected
  variant from `upx=`/name. Binary version output is identical across variants;
  users identify variant via filename or `/usr/share/voicego/build-info.txt`.
- **Local behavior change**: `UPX`/`RELEASE_UPX` default flips 1→0; local
  release commands that want UPX must pass `UPX=1` or `VARIANT=upx`; docs and
  release-check messages must say so.

### 5. Metrics to validate

- Default artifacts: `upx -t` fails on all executables/engines; `voicego version`
  and shell completion startup near raw ~0.013 s, not ~0.57 s; default release
  passes `release_check` and Arch smoke.
- UPX artifacts: `upx -t` passes on all binaries; build log records before/after
  bytes and shows the expected compression benefit; `verify_ldd.sh` linkage
  and `-lint` pass after transparent decompression.
- Pipeline: both variants built in parallel; source snapshot and SBOM each
  produced once; `release_check` single invocation verifies all four variant
  artifacts plus source; published asset set exactly matches expectation;
  default URLs/names and combined workflow artifacts unchanged.
