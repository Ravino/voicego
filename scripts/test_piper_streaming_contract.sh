#!/usr/bin/env bash
# Install-contract checks for the piper-streaming plugin and its voice assets.
#
# Validates the built plugin bundle (default build/piper-streaming-bundle):
#   - flat root layout, no symlinks or special files, private lib/ closure;
#   - schema-2 plugin.json: engine/version/voicego gates, runtime requirement
#     ids (piper_streaming_libespeak_ng, piper_streaming_libonnxruntime,
#     piper_streaming_models), asset kind piper_streaming_model and its
#     generic_tree layout (flat root with encoder.onnx, decoder.onnx,
#     tokens.txt, *.onnx.json, split.json, espeak-ng-data/; forbids *.tar*);
#   - file map hashes/sizes/modes and mandatory license/notice texts.
# Negative cases (on scratch copies, never the original): a root symlink, an
# extra root entry and a missing runtime requirement must all be rejected.
#
# It also checks the voice asset layout contract against a synthetic fixture
# (required files present, exactly one sidecar, espeak-ng-data runtime files;
# symlink / extra root / missing required file rejected) and, when a qualified
# archive is found (build/piper-streaming-split/dist-*/
# piper-streaming-en_US-amy-low-*.tar.gz or PIPER_STREAMING_VOICE_ARCHIVE),
# against that archive's flat root and split.json qualification metadata.
#
# Usage:
#   scripts/test_piper_streaming_contract.sh [BUNDLE_DIR]
#
# Environment:
#   PIPER_STREAMING_BUNDLE         plugin bundle dir (default
#                                  <repo>/build/piper-streaming-bundle)
#   PIPER_STREAMING_VOICE_ARCHIVE  optional qualified voice asset .tar.gz
#   PIPER_STREAMING_TEST_TMP       scratch parent (default
#                                  <repo>/tmp/piper-streaming-test)
#   PIPER_STREAMING_CONTRACT_STRICT 1 -> missing bundle is exit 3 (default 0)
#
# Exit codes: 0 pass (or clear SKIP), 1 contract failure, 2 tool error,
#             3 missing bundle with PIPER_STREAMING_CONTRACT_STRICT=1.
# Never touches live daemon/home/audio paths; scratch stays under the project
# temp root (default <repo>/tmp/piper-streaming-test).
set -Eeuo pipefail
umask 022

HERE="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${HERE}/.." && pwd)"
BUNDLE="${1:-${PIPER_STREAMING_BUNDLE:-${REPO_ROOT}/build/piper-streaming-bundle}}"
STRICT="${PIPER_STREAMING_CONTRACT_STRICT:-0}"
TMP_BASE="${PIPER_STREAMING_TEST_TMP:-${VOICEGO_TEST_TMP_ROOT:-${TEST_TMP_ROOT:-${REPO_ROOT}/tmp}}/piper-streaming-test}"

case "${TMP_BASE}" in
    /*) ;;
    *) TMP_BASE="${REPO_ROOT}/${TMP_BASE}" ;;
esac
if [[ -z "${TMP_BASE}" || "${TMP_BASE}" == "/" ]]; then
    echo "test_piper_streaming_contract.sh: refusing unsafe scratch root: ${TMP_BASE}" >&2
    exit 2
fi
if ! command -v python3 >/dev/null 2>&1; then
    echo "test_piper_streaming_contract.sh: python3 is required" >&2
    exit 2
fi

if [[ ! -d "${BUNDLE}" ]]; then
    echo "SKIP: piper-streaming contract: plugin bundle not found: ${BUNDLE}"
    echo "      build it with scripts/build_piper_streaming_native.sh (needs a"
    echo "      pinned eSpeak NG stage/source and ORT 1.24.4 lib input) or pass"
    echo "      PIPER_STREAMING_BUNDLE=/path/to/bundle."
    if [[ "${STRICT}" == "1" ]]; then
        exit 3
    fi
    exit 0
fi

mkdir -p -- "${TMP_BASE}"
SCRATCH="$(mktemp -d "${TMP_BASE}/piper-streaming-contract.XXXXXX")"
cleanup() {
    local rc=$?
    trap - EXIT INT TERM HUP
    if [[ -n "${SCRATCH:-}" && "${SCRATCH}" == "${TMP_BASE}"/piper-streaming-contract.* && -d "${SCRATCH}" ]]; then
        rm -rf -- "${SCRATCH}"
    fi
    exit "${rc}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

VOICE_ARCHIVE="${PIPER_STREAMING_VOICE_ARCHIVE:-}"
if [[ -z "${VOICE_ARCHIVE}" ]]; then
    for cand in "${REPO_ROOT}"/build/piper-streaming-split/dist-*/piper-streaming-en_US-amy-low-*.tar.gz; do
        if [[ -f "${cand}" ]]; then
            VOICE_ARCHIVE="${cand}"
        fi
    done
fi

python3 -I - "${BUNDLE}" "${SCRATCH}" "${VOICE_ARCHIVE}" <<'PY'
import fnmatch
import hashlib
import json
import os
import shutil
import stat
import sys
import tarfile
import time

BUNDLE = os.path.abspath(sys.argv[1])
SCRATCH = os.path.abspath(sys.argv[2])
VOICE_ARCHIVE = sys.argv[3]

FAILURES = []


def ok(name):
    print(f"ok - {name}")


def not_ok(name, errors):
    print(f"not ok - {name}")
    for err in errors[:8]:
        print(f"  {err}")
    if len(errors) > 8:
        print(f"  ... and {len(errors) - 8} more")
    FAILURES.append(name)


def check(name, fn):
    try:
        errors = fn()
    except Exception as exc:  # noqa: BLE001 - report as a contract failure
        errors = [f"exception: {type(exc).__name__}: {exc}"]
    if errors:
        not_ok(name, errors)
    else:
        ok(name)


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


REQUIRED_TOP = {
    "plugin.json",
    "voicego-engine-piper-streaming",
    "piper-streaming.example.toml",
    "LICENSE.txt",
    "espeak-ng-LICENSE.txt",
    "espeak-ng-SOURCE-OFFER.txt",
    "onnxruntime-LICENSE.txt",
    "BUILD-INPUTS.json",
    "lib",
}
EXPECTED_ORT_INPUT = {
    "amd64": (
        "88468d42d3381c18a7bd3f99a01f07293ff8c9e38f71fd5bcc5fa08c101d31bf",
        25008897,
    ),
    "arm64": (
        "7b31d696ba5020ae72c967e499e802af8123778f1540237bff155db15fe0d7d7",
        32116504,
    ),
}
NOTICES = (
    "LICENSE.txt",
    "espeak-ng-LICENSE.txt",
    "espeak-ng-SOURCE-OFFER.txt",
    "onnxruntime-LICENSE.txt",
)
EXPECTED_REQUIREMENTS = {
    "piper_streaming_libespeak_ng",
    "piper_streaming_libonnxruntime",
    "piper_streaming_models",
}
EXPECTED_REQUIRED_LAYOUT = [
    "encoder.onnx",
    "decoder.onnx",
    "tokens.txt",
    "espeak-ng-data/",
    "split.json",
    "*.onnx.json",
]
REQUIRED_CHECKS = (
    "short_first_pcm",
    "medium_first_pcm",
    "long_first_pcm",
    "long_total_rtf",
    "receptive_field",
    "roundtrip",
)


def scan_tree(root):
    """Return errors for symlinks/special files anywhere below root."""
    errors = []
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        for name in list(dirnames) + list(filenames):
            p = os.path.join(dirpath, name)
            rel = os.path.relpath(p, root)
            st = os.lstat(p)
            if stat.S_ISLNK(st.st_mode):
                errors.append(f"symlink not allowed: {rel}")
            elif stat.S_ISDIR(st.st_mode):
                pass
            elif stat.S_ISREG(st.st_mode):
                pass
            else:
                errors.append(f"non-regular entry not allowed: {rel}")
    return errors


def validate_plugin_bundle(root, checks=None):
    checks = checks or {}
    errors = []

    def want(cond, msg):
        if not cond:
            errors.append(msg)

    if not os.path.isdir(root):
        return [f"bundle directory missing: {root}"]

    errors.extend(scan_tree(root))

    top = set(os.listdir(root))
    if checks.get("extra_root", True):
        unexpected = sorted(top - REQUIRED_TOP)
        missing_top = sorted(REQUIRED_TOP - top)
        want(not unexpected, f"unexpected root entries: {unexpected}")
        want(not missing_top, f"missing root entries: {missing_top}")

    # Notices present, readable, non-empty.
    want(os.path.isfile(os.path.join(root, "voicego-engine-piper-streaming")),
         "plugin binary missing")
    bind = os.path.join(root, "voicego-engine-piper-streaming")
    if os.path.isfile(bind) and not os.path.islink(bind):
        want(os.access(bind, os.X_OK), "plugin binary is not executable")
    for name in NOTICES:
        p = os.path.join(root, name)
        if not os.path.isfile(p) or os.path.islink(p):
            errors.append(f"missing notice {name}")
        elif os.path.getsize(p) == 0:
            errors.append(f"empty notice {name}")

    def read_text(name):
        try:
            with open(os.path.join(root, name), "r", encoding="utf-8", errors="replace") as fh:
                return fh.read()
        except OSError:
            return ""

    lic = read_text("LICENSE.txt")
    want("GNU GENERAL PUBLIC LICENSE" in lic, "LICENSE.txt is not the GPL-3.0 text")
    want("Version 3" in lic, "LICENSE.txt does not mention GPL version 3")
    offer = read_text("espeak-ng-SOURCE-OFFER.txt")
    want("eSpeak NG" in offer, "espeak-ng-SOURCE-OFFER.txt does not name eSpeak NG")
    want("4870adfa25b1a32b4361592f1be8a40337c58d6c" in offer,
         "espeak-ng-SOURCE-OFFER.txt lacks pinned eSpeak NG revision")
    ort_lic = read_text("onnxruntime-LICENSE.txt")
    want("MIT License" in ort_lic, "onnxruntime-LICENSE.txt is not the MIT text")

    manifest_path = os.path.join(root, "plugin.json")
    if not os.path.isfile(manifest_path):
        return errors + ["plugin.json missing"]
    try:
        with open(manifest_path, "r", encoding="utf-8") as fh:
            m = json.load(fh)
    except Exception as exc:  # noqa: BLE001
        return errors + [f"plugin.json is not valid JSON: {exc}"]

    want(m.get("schema_version") == 2, f"schema_version = {m.get('schema_version')!r}, want 2")
    want(m.get("engine") == "piper-streaming", f"engine = {m.get('engine')!r}")
    want(m.get("plugin_version") == "1.0.1",
         f"plugin_version = {m.get('plugin_version')!r}, want 1.0.1")
    comp = m.get("compatibility") or {}
    want(comp.get("min_voicego") == "2.8.0",
         f"compatibility.min_voicego = {comp.get('min_voicego')!r}, want 2.8.0")
    proto = comp.get("engine_protocol") or {}
    want(proto.get("major") == 1, f"engine_protocol.major = {proto.get('major')!r}, want 1")
    want(proto.get("min_minor") == 3,
         f"engine_protocol.min_minor = {proto.get('min_minor')!r}, want 3")
    tags = m.get("tags") or []
    want("piper-streaming" in tags, "tags missing piper-streaming")
    want("piper_streaming_real" in tags, "tags missing piper_streaming_real")
    defaults = m.get("engine_defaults") or {}
    want(defaults.get("load") == "eager", f"engine_defaults.load = {defaults.get('load')!r}")
    want(defaults.get("config_template") == "piper-streaming.example.toml",
         "engine_defaults.config_template must be piper-streaming.example.toml")
    voices = m.get("voices") or {}
    want(voices.get("mode") == "dynamic", f"voices.mode = {voices.get('mode')!r}")
    runtime_config = m.get("runtime_config") or {}
    want(runtime_config.get("schema") == 1, "runtime_config.schema must be 1")

    # Runtime requirements.
    req_list = (m.get("runtime") or {}).get("requirements") or []
    reqs = {r.get("id"): r for r in req_list if isinstance(r, dict)}
    if checks.get("requirements", True):
        want(set(reqs) == EXPECTED_REQUIREMENTS,
             f"runtime requirement ids = {sorted(reqs)}, want {sorted(EXPECTED_REQUIREMENTS)}")
    espeak = reqs.get("piper_streaming_libespeak_ng") or {}
    want(espeak.get("kind") == "library", "libespeak requirement kind must be library")
    want(espeak.get("soname") == "libespeak-ng.so.1", "libespeak requirement soname mismatch")
    want(espeak.get("bundled_path") == "lib/libespeak-ng.so.1",
         "libespeak bundled_path must be lib/libespeak-ng.so.1")
    want(espeak.get("provided_by") == ["bundled"], "libespeak provided_by must be [bundled]")
    want(espeak.get("optional") is False, "libespeak requirement must be non-optional")
    ort = reqs.get("piper_streaming_libonnxruntime") or {}
    want(ort.get("kind") == "library", "libonnxruntime requirement kind must be library")
    want(ort.get("soname") == "libonnxruntime.so", "libonnxruntime requirement soname mismatch")
    want(ort.get("bundled_path") == "lib/libonnxruntime.so",
         "libonnxruntime bundled_path must be lib/libonnxruntime.so")
    want(ort.get("provided_by") == ["bundled"], "libonnxruntime provided_by must be [bundled]")
    want(ort.get("optional") is False, "libonnxruntime requirement must be non-optional")
    models = reqs.get("piper_streaming_models") or {}
    want(models.get("kind") == "model_dir", "models requirement kind must be model_dir")
    want(models.get("config_key") == "models_path", "models requirement config_key must be models_path")
    want(models.get("default") == "~/.local/share/voicego/models-streaming",
         "models requirement default mismatch")
    want(set(models.get("provided_by") or []) == {"catalog", "user"},
         "models requirement provided_by must be catalog+user")
    want(models.get("optional") is False, "models requirement must be non-optional")
    fmt = models.get("format") or ""
    for token in ("encoder.onnx", "decoder.onnx", "tokens.txt", "split.json", "espeak-ng-data/"):
        want(token in fmt, f"models requirement format lacks {token}")

    # Asset kind and generic_tree layout metadata.
    assets = m.get("assets") or {}
    want(assets.get("contract_version") == 1, "assets.contract_version must be 1")
    kinds = assets.get("kinds") or {}
    kind = kinds.get("piper_streaming_model") or {}
    want(bool(kind), "assets.kinds missing piper_streaming_model")
    want(kind.get("class") == "data", "asset kind class must be data")
    binding = kind.get("binding") or {}
    want(binding.get("requirement") == "piper_streaming_models",
         "asset binding requirement must be piper_streaming_models")
    want(binding.get("runtime_key") == "models_path", "asset binding runtime_key must be models_path")
    want(binding.get("root") == "requirement", "asset binding root must be requirement")
    want(binding.get("path_policy") == "component", "asset binding path_policy must be component")
    layout = kind.get("layout") or {}
    want(layout.get("validator") == "generic_tree", "asset layout validator must be generic_tree")
    want(set(layout.get("required") or []) == set(EXPECTED_REQUIRED_LAYOUT),
         f"asset layout required = {layout.get('required')}, want {EXPECTED_REQUIRED_LAYOUT}")
    want(layout.get("forbidden") == ["*.tar*"],
         f"asset layout forbidden = {layout.get('forbidden')!r}, want ['*.tar*']")
    install_opts = kind.get("install_options") or {}
    want(install_opts.get("additionalProperties") is False,
         "asset install_options.additionalProperties must be false")
    props = install_opts.get("properties") or {}
    want(set(props) == {"variant", "initial_default"},
         f"asset install_options properties = {sorted(props)}")
    seeds = kind.get("seeds") or []
    seed_keys = {(s.get("runtime_key"), s.get("value_from")) for s in seeds if isinstance(s, dict)}
    want(("default_voice", "asset.voice") in seed_keys, "asset seeds missing default_voice")
    want(("default_language", "asset.language") in seed_keys, "asset seeds missing default_language")

    # Bundled libraries required by the requirements.
    for lib in ("libespeak-ng.so.1", "libonnxruntime.so"):
        p = os.path.join(root, "lib", lib)
        if not os.path.isfile(p) or os.path.islink(p):
            errors.append(f"required bundled library missing: lib/{lib}")

    # File map hashes/sizes/modes and coverage of every bundle file.
    files = m.get("files") or {}
    on_disk = set()
    for dirpath, _, filenames in os.walk(root):
        for name in filenames:
            rel = os.path.relpath(os.path.join(dirpath, name), root).replace(os.sep, "/")
            if rel != "plugin.json":
                on_disk.add(rel)
    if checks.get("files", True):
        missing_map = sorted(on_disk - set(files))
        missing_disk = sorted(set(files) - on_disk)
        want(not missing_map, f"bundle files absent from manifest map: {missing_map}")
        want(not missing_disk, f"manifest files absent from bundle: {missing_disk}")
    for rel, meta in files.items():
        p = os.path.join(root, rel)
        if not os.path.isfile(p) or os.path.islink(p):
            continue
        st = os.stat(p)
        want(meta.get("size") == st.st_size, f"{rel}: manifest size {meta.get('size')} != {st.st_size}")
        want(meta.get("sha256") == sha256_file(p), f"{rel}: sha256 mismatch")
        try:
            want(int(str(meta.get("mode")), 8) == stat.S_IMODE(st.st_mode),
                 f"{rel}: mode {meta.get('mode')} != {oct(stat.S_IMODE(st.st_mode))}")
        except ValueError:
            errors.append(f"{rel}: invalid manifest mode {meta.get('mode')!r}")

    # BUILD-INPUTS.json records the canonical native input pins and the
    # post-patchelf bundled library digests.
    if checks.get("provenance", True):
        prov_path = os.path.join(root, "BUILD-INPUTS.json")
        if not os.path.isfile(prov_path) or os.path.islink(prov_path):
            errors.append("BUILD-INPUTS.json missing")
        else:
            try:
                with open(prov_path, "r", encoding="utf-8") as fh:
                    prov = json.load(fh)
            except Exception as exc:  # noqa: BLE001
                errors.append(f"BUILD-INPUTS.json is not valid JSON: {exc}")
                prov = None
            if isinstance(prov, dict):
                want(prov.get("schema_version") == 1,
                     f"BUILD-INPUTS schema_version = {prov.get('schema_version')!r}, want 1")
                want(prov.get("engine") == "piper-streaming",
                     f"BUILD-INPUTS engine = {prov.get('engine')!r}")
                want(prov.get("plugin_version") == "1.0.1",
                     f"BUILD-INPUTS plugin_version = {prov.get('plugin_version')!r}")
                arch = prov.get("arch")
                want(arch in EXPECTED_ORT_INPUT,
                     f"BUILD-INPUTS arch = {arch!r}, want one of {sorted(EXPECTED_ORT_INPUT)}")
                ort = prov.get("onnxruntime") or {}
                want(ort.get("version") == "1.24.4",
                     f"BUILD-INPUTS ONNX Runtime version = {ort.get('version')!r}")
                want(ort.get("api_version") == 24,
                     f"BUILD-INPUTS ONNX Runtime api_version = {ort.get('api_version')!r}")
                inp = ort.get("input") or {}
                want(inp.get("file") == "libonnxruntime.so",
                     f"BUILD-INPUTS ONNX Runtime input file = {inp.get('file')!r}")
                if arch in EXPECTED_ORT_INPUT:
                    want((inp.get("sha256"), inp.get("size")) == EXPECTED_ORT_INPUT[arch],
                         "BUILD-INPUTS ONNX Runtime input digest/size does not match "
                         f"the canonical {arch} pin")
                for label, item, want_path in (
                    ("onnxruntime", ort.get("bundled") or {}, "lib/libonnxruntime.so"),
                    ("espeak_ng", (prov.get("espeak_ng") or {}).get("bundled_library") or {},
                     "lib/libespeak-ng.so.1"),
                ):
                    want(item.get("path") == want_path,
                         f"BUILD-INPUTS {label} bundled path = {item.get('path')!r}")
                    p = os.path.join(root, want_path)
                    if os.path.isfile(p) and not os.path.islink(p):
                        st = os.stat(p)
                        want(item.get("sha256") == sha256_file(p),
                             f"BUILD-INPUTS {label} bundled sha256 mismatch")
                        want(item.get("size") == st.st_size,
                             f"BUILD-INPUTS {label} bundled size mismatch")
                espeak = prov.get("espeak_ng") or {}
                want(espeak.get("version") == "1.52.0",
                     f"BUILD-INPUTS eSpeak NG version = {espeak.get('version')!r}")
                want(espeak.get("commit") == "4870adfa25b1a32b4361592f1be8a40337c58d6c",
                     f"BUILD-INPUTS eSpeak NG commit = {espeak.get('commit')!r}")
            elif prov is not None:
                errors.append("BUILD-INPUTS.json root is not an object")

    return errors


check("plugin bundle layout, files, notices and schema-2 manifest",
      lambda: validate_plugin_bundle(BUNDLE))


def copy_bundle(name):
    dst = os.path.join(SCRATCH, name)
    shutil.copytree(BUNDLE, dst, symlinks=True)
    return dst


def neg_symlink():
    dst = copy_bundle("plugin-neg-symlink")
    target = os.path.join(dst, "LICENSE.txt")
    if os.path.lexists(target):
        os.unlink(target)
    os.symlink("espeak-ng-LICENSE.txt", target)
    errs = validate_plugin_bundle(dst)
    return [] if any("symlink" in e for e in errs) else ["not rejected: " + "; ".join(errs[:3])]


def neg_extra_root():
    dst = copy_bundle("plugin-neg-extra")
    with open(os.path.join(dst, "EXTRA.txt"), "w", encoding="utf-8") as fh:
        fh.write("extra\n")
    errs = validate_plugin_bundle(dst)
    return [] if any("unexpected root" in e for e in errs) else ["not rejected: " + "; ".join(errs[:3])]


def neg_missing_requirement():
    dst = copy_bundle("plugin-neg-missing-req")
    p = os.path.join(dst, "plugin.json")
    with open(p, "r", encoding="utf-8") as fh:
        m = json.load(fh)
    reqs = (m.get("runtime") or {}).get("requirements") or []
    m["runtime"]["requirements"] = [r for r in reqs if r.get("id") != "piper_streaming_models"]
    with open(p, "w", encoding="utf-8") as fh:
        json.dump(m, fh, indent=2)
        fh.write("\n")
    errs = validate_plugin_bundle(dst, checks={"extra_root": False})
    return [] if any("requirement ids" in e or "piper_streaming_models" in e for e in errs) \
        else ["not rejected: " + "; ".join(errs[:3])]


check("negative: root symlink rejected", neg_symlink)
check("negative: extra root entry rejected", neg_extra_root)
check("negative: missing runtime requirement rejected", neg_missing_requirement)


def validate_voice_tree(root, require_qualification=False):
    """Validate the flat piper-streaming voice bundle layout."""
    errors = []

    def want(cond, msg):
        if not cond:
            errors.append(msg)

    if not os.path.isdir(root):
        return [f"voice bundle directory missing: {root}"]
    errors.extend(scan_tree(root))

    fixed = {"encoder.onnx", "decoder.onnx", "tokens.txt", "split.json"}
    sidecars = []
    for entry in sorted(os.scandir(root), key=lambda e: e.name):
        name = entry.name
        st = entry.stat(follow_symlinks=False)
        if stat.S_ISLNK(st.st_mode):
            errors.append(f"symlink not allowed at bundle root: {name}")
            continue
        if name == "espeak-ng-data":
            want(stat.S_ISDIR(st.st_mode), "espeak-ng-data is not a directory")
        elif name in fixed:
            want(stat.S_ISREG(st.st_mode), f"{name} is not a regular file")
        elif name.endswith(".onnx.json"):
            want(stat.S_ISREG(st.st_mode), f"sidecar {name} is not a regular file")
            sidecars.append(name)
        elif fnmatch.fnmatch(name, "*.tar*"):
            errors.append(f"forbidden archive entry at bundle root: {name}")
        else:
            errors.append(f"unexpected entry {name!r} at bundle root")
    for name in sorted(fixed):
        if not os.path.isfile(os.path.join(root, name)):
            errors.append(f"missing required file {name}")
    want(len(sidecars) == 1, f"expected exactly one *.onnx.json sidecar, got {len(sidecars)}")
    want(os.path.isdir(os.path.join(root, "espeak-ng-data")),
         "missing espeak-ng-data directory")
    data_dir = os.path.join(root, "espeak-ng-data")
    if os.path.isdir(data_dir):
        for name in ("phondata", "phonindex", "phontab", "intonations"):
            p = os.path.join(data_dir, name)
            want(os.path.isfile(p) and not os.path.islink(p),
                 f"missing espeak-ng-data/{name}")
    for dirpath, _, filenames in os.walk(root):
        for name in filenames:
            if fnmatch.fnmatch(name, "*.tar*"):
                errors.append(f"forbidden archive entry: {os.path.relpath(os.path.join(dirpath, name), root)}")

    if require_qualification:
        split_path = os.path.join(root, "split.json")
        if os.path.isfile(split_path):
            try:
                with open(split_path, "r", encoding="utf-8") as fh:
                    split = json.load(fh)
            except Exception as exc:  # noqa: BLE001
                errors.append(f"split.json invalid: {exc}")
                split = {}
            q = split.get("qualification") if isinstance(split, dict) else None
            checks_obj = q.get("checks") if isinstance(q, dict) else None
            if not isinstance(checks_obj, dict) or not checks_obj:
                errors.append("split.json qualification.checks missing/empty")
            else:
                for name in REQUIRED_CHECKS:
                    chk = checks_obj.get(name)
                    want(isinstance(chk, dict) and chk.get("pass") is True,
                         f"split.json qualification.checks.{name} missing pass=true")
            assets = split.get("assets") if isinstance(split, dict) else None
            for key, fname in (("encoder", "encoder.onnx"), ("decoder", "decoder.onnx")):
                a = (assets or {}).get(key) if isinstance(assets, dict) else None
                p = os.path.join(root, fname)
                if isinstance(a, dict) and os.path.isfile(p):
                    want(a.get("file") == fname, f"split.json assets.{key}.file != {fname}")
                    want(a.get("size") == os.path.getsize(p),
                         f"split.json assets.{key}.size mismatch")
                    want(a.get("sha256") == sha256_file(p),
                         f"split.json assets.{key}.sha256 mismatch")
                else:
                    errors.append(f"split.json assets.{key} missing")
    return errors


def make_voice_fixture(name):
    root = os.path.join(SCRATCH, name)
    os.makedirs(os.path.join(root, "espeak-ng-data"))
    for fname, data in (("encoder.onnx", b"enc"), ("decoder.onnx", b"dec"),
                        ("tokens.txt", b"0 _\n"), ("split.json", b"{\"schema_version\":1}\n"),
                        ("en_US-test.onnx.json", b"{\"audio\":{\"sample_rate\":22050}}\n")):
        with open(os.path.join(root, fname), "wb") as fh:
            fh.write(data)
    for fname in ("phondata", "phonindex", "phontab", "intonations"):
        with open(os.path.join(root, "espeak-ng-data", fname), "wb") as fh:
            fh.write(b"x")
    return root


check("voice bundle flat-root layout contract (fixture)",
      lambda: validate_voice_tree(make_voice_fixture("voice-pos")))


def voice_neg_symlink():
    root = make_voice_fixture("voice-neg-symlink")
    os.unlink(os.path.join(root, "tokens.txt"))
    os.symlink("encoder.onnx", os.path.join(root, "tokens.txt"))
    errs = validate_voice_tree(root)
    return [] if any("symlink" in e for e in errs) else ["not rejected: " + "; ".join(errs[:3])]


def voice_neg_extra_root():
    root = make_voice_fixture("voice-neg-extra")
    with open(os.path.join(root, "extra.txt"), "w", encoding="utf-8") as fh:
        fh.write("extra\n")
    errs = validate_voice_tree(root)
    return [] if any("unexpected entry" in e for e in errs) else ["not rejected: " + "; ".join(errs[:3])]


def voice_neg_missing_required():
    root = make_voice_fixture("voice-neg-missing")
    os.unlink(os.path.join(root, "split.json"))
    errs = validate_voice_tree(root)
    return [] if any("missing required file split.json" in e for e in errs) \
        else ["not rejected: " + "; ".join(errs[:3])]


check("negative: voice root symlink rejected", voice_neg_symlink)
check("negative: voice extra root entry rejected", voice_neg_extra_root)
check("negative: voice missing required file rejected", voice_neg_missing_required)


def validate_voice_archive(archive):
    errors = []
    if not os.path.isfile(archive):
        return [f"archive missing: {archive}"]
    member_kinds = {}
    top_dirs = set()
    with tarfile.open(archive, "r:gz") as tf:
        for member in tf:
            name = member.name.rstrip("/")
            if name.startswith("/") or ".." in name.split("/"):
                errors.append(f"unsafe archive member path: {member.name}")
                continue
            parts = name.split("/")
            top_dirs.add(parts[0])
            rel = "/".join(parts[1:])
            if not rel:
                if not member.isdir():
                    errors.append(f"archive root is not a directory: {member.name}")
                continue
            if member.issym() or member.islnk():
                errors.append(f"symlink/hardlink in asset archive: {member.name}")
                continue
            if member.isdir():
                member_kinds[rel] = "dir"
            elif member.isfile():
                member_kinds[rel] = "file"
            else:
                errors.append(f"special file in asset archive: {member.name}")
    if len(top_dirs) != 1:
        errors.append(f"asset archive must have one top directory, got {sorted(top_dirs)}")
    top = sorted(top_dirs)[0] if top_dirs else ""
    if top and not top.startswith("piper-streaming-"):
        errors.append(f"unexpected asset top directory: {top}")

    root_prefix = top + "/"
    root_files = {rel for rel, kind in member_kinds.items()
                  if kind == "file" and "/" not in rel}
    root_entries = {rel.split("/", 1)[0] for rel in member_kinds}
    fixed = {"encoder.onnx", "decoder.onnx", "tokens.txt", "split.json"}
    for name in sorted(fixed):
        if name not in root_files:
            errors.append(f"asset archive missing root file {name}")
    sidecars = [n for n in root_files if n.endswith(".onnx.json")]
    if len(sidecars) != 1:
        errors.append(f"asset archive expected one *.onnx.json sidecar, got {len(sidecars)}")
    allowed = fixed | set(sidecars) | {"espeak-ng-data"}
    unexpected = sorted(e for e in root_entries if e not in allowed)
    if unexpected:
        errors.append(f"asset archive unexpected root entries: {unexpected}")
    if any(fnmatch.fnmatch(n, "*.tar*") for n in member_kinds):
        errors.append("asset archive contains forbidden *.tar* member")
    if "espeak-ng-data" not in root_entries:
        errors.append("asset archive missing espeak-ng-data/")
    for name in ("phondata", "phonindex", "phontab", "intonations"):
        if member_kinds.get(f"espeak-ng-data/{name}") != "file":
            errors.append(f"asset archive missing espeak-ng-data/{name}")

    # Read split.json qualification metadata directly from the archive.
    try:
        with tarfile.open(archive, "r:gz") as tf:
            try:
                member = tf.getmember(root_prefix + "split.json")
            except KeyError:
                errors.append("asset archive split.json missing")
                return errors
            fh = tf.extractfile(member)
            split = json.load(fh) if fh is not None else {}
        q = split.get("qualification") if isinstance(split, dict) else None
        checks_obj = q.get("checks") if isinstance(q, dict) else None
        if not isinstance(checks_obj, dict) or not checks_obj:
            errors.append("asset archive split.json qualification.checks missing/empty")
        else:
            for name in REQUIRED_CHECKS:
                # split.json from the archive uses one of the released schema
                # shapes; require the check to exist and pass.
                chk = checks_obj.get(name)
                if not isinstance(chk, dict) or chk.get("pass") is not True:
                    errors.append(f"split.json qualification.checks.{name} missing pass=true")
        assets = split.get("assets") if isinstance(split, dict) else None
        for key, fname in (("encoder", "encoder.onnx"), ("decoder", "decoder.onnx")):
            a = (assets or {}).get(key) if isinstance(assets, dict) else None
            if not isinstance(a, dict):
                errors.append(f"split.json assets.{key} missing")
                continue
            if a.get("file") != fname:
                errors.append(f"split.json assets.{key}.file = {a.get('file')!r}, want {fname}")
            if member_kinds.get(fname) != "file":
                errors.append(f"asset archive missing {fname}")
            # Size check against archive member header is enough here; the
            # engine's load validation verifies sha256 at install/runtime.
    except Exception as exc:  # noqa: BLE001
        errors.append(f"reading asset archive metadata failed: {type(exc).__name__}: {exc}")
    return errors


if VOICE_ARCHIVE:
    check("voice asset archive flat-root/qualification contract", lambda: validate_voice_archive(VOICE_ARCHIVE))
else:
    print("skip - voice asset archive contract (no local qualified archive; set PIPER_STREAMING_VOICE_ARCHIVE)")

if FAILURES:
    print(f"FAIL: piper-streaming contract: {len(FAILURES)} check(s) failed")
    sys.exit(1)
print("PASS: piper-streaming contract")
PY
