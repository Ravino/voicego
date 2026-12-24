#!/usr/bin/env python3
"""Prepare catalog builder inputs from native bundle artifacts.

The native builder emits schema-2 plugin.json bundles for rhvoice, piper,
piper-streaming, espeak-ng and espeak, and a schema-1 manifest.json bundle
for newfon, while
build_plugin_catalog.py consumes schema-1 manifest.json directories for
--bundle engines.  Schema-2 plugin.json bundles are adapted to schema-1
manifest.json; schema-1 manifest.json bundles are copied and validated as-is.
Sidecars are copied separately so they are never treated as unlisted bundle
files.  ``--arch`` selects the native artifact ``native-<engine>-<arch>``
(falling back to legacy ``native-<engine>``) and must match the
host-requirements sidecar architecture.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import sys
from pathlib import Path

MODES = {"0644": 0o644, "0755": 0o755}
HEX64 = re.compile(r"^[0-9a-f]{64}$")


def fail(message: str) -> None:
    print(f"prepare_catalog_inputs: {message}", file=sys.stderr)
    raise SystemExit(1)


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def read_regular(path: Path, label: str) -> bytes:
    try:
        st = path.lstat()
    except OSError as exc:
        fail(f"cannot stat {label} {path}: {exc}")
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        fail(f"{label} must be a regular non-symlink file: {path}")
    return path.read_bytes()


def safe_rel(name: object, label: str) -> str:
    if not isinstance(name, str) or not name or name.startswith("/") or "\\" in name:
        fail(f"invalid relative path in {label}: {name!r}")
    parts = name.split("/")
    if any(part in ("", ".", "..") for part in parts):
        fail(f"unsafe relative path in {label}: {name!r}")
    return name


def check_tree(bundle: Path, listed: set[str], allowed_extra: set[str]) -> None:
    for root, dirs, files in os.walk(bundle, topdown=True, followlinks=False):
        root_path = Path(root)
        for d in list(dirs):
            p = root_path / d
            if p.is_symlink():
                fail(f"bundle contains symlinked directory: {p}")
        for fname in files:
            p = root_path / fname
            rel = p.relative_to(bundle).as_posix()
            st = p.lstat()
            if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                fail(f"bundle contains non-regular file: {rel}")
            if rel in allowed_extra:
                continue
            if rel not in listed:
                fail(f"bundle contains unlisted file: {rel}")


def validate_files(
    bundle: Path, files: object, engine: str, label: str, *, require_size: bool
) -> dict[str, dict]:
    if not isinstance(files, dict) or not files:
        fail(f"{label}: files must be a non-empty object")
    required = f"voicego-engine-{engine}"
    if required not in files:
        fail(f"{label}: missing {required}")
    out: dict[str, dict] = {}
    for raw_name, entry in files.items():
        name = safe_rel(raw_name, label)
        if not isinstance(entry, dict):
            fail(f"{label}: invalid entry for {name}")
        mode = entry.get("mode")
        if mode not in MODES:
            fail(f"{label}: unsupported mode for {name}: {mode!r}")
        sha = entry.get("sha256")
        size = entry.get("size")
        if not isinstance(sha, str) or not HEX64.fullmatch(sha):
            fail(f"{label}: invalid sha256 for {name}")
        if size is None and not require_size:
            pass
        elif isinstance(size, bool) or not isinstance(size, int) or size < 0:
            fail(f"{label}: invalid size for {name}")
        path = bundle.joinpath(*name.split("/"))
        data = read_regular(path, f"{label} file {name}")
        actual_mode = path.stat().st_mode & 0o777
        if actual_mode != MODES[mode]:
            fail(f"{label}: {name} mode {actual_mode:o} != manifest {mode}")
        if (size is not None and len(data) != size) or hashlib.sha256(data).hexdigest() != sha:
            fail(f"{label}: {name} content mismatch")
        if name == required and mode != "0755":
            fail(f"{label}: {required} must have mode 0755")
        copied = dict(entry)
        out[name] = copied
    return out


def copy_listed(bundle: Path, dest: Path, files: dict[str, dict]) -> None:
    dest.mkdir(parents=True, exist_ok=True)
    for name, entry in files.items():
        src = bundle.joinpath(*name.split("/"))
        dst = dest.joinpath(*name.split("/"))
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dst)
        os.chmod(dst, MODES[entry["mode"]])


def prepare_engine(engine: str, arch: str, art: Path, out_root: Path) -> None:
    bundle = art / f"{engine}-bundle"
    if not bundle.is_dir() or bundle.is_symlink():
        fail(f"missing native bundle directory: {bundle}")
    sidecar = art / f"{engine}.host-requirements.json"
    sidecar_data = read_regular(sidecar, f"{engine} host-requirements sidecar")
    try:
        sidecar_doc = json.loads(sidecar_data.decode("utf-8"))
    except Exception as exc:
        fail(f"invalid {engine} host-requirements JSON: {exc}")
    if not isinstance(sidecar_doc, dict) or sidecar_doc.get("arch") != arch or sidecar_doc.get("os") != "linux":
        fail(f"{engine} host-requirements must target linux {arch}")
    host_out = out_root / "host-requirements" / f"{engine}.host-requirements.json"
    host_out.parent.mkdir(parents=True, exist_ok=True)
    host_out.write_bytes(sidecar_data)

    plugin_json = bundle / "plugin.json"
    legacy_json = bundle / "manifest.json"
    dest = out_root / engine
    if dest.exists():
        shutil.rmtree(dest)
    if plugin_json.exists():
        if legacy_json.exists():
            fail(f"{engine} bundle has both plugin.json and manifest.json")
        data = read_regular(plugin_json, f"{engine} plugin.json")
        try:
            doc = json.loads(data.decode("utf-8"))
        except Exception as exc:
            fail(f"invalid {engine} plugin.json: {exc}")
        if not isinstance(doc, dict) or doc.get("schema_version") != 2:
            fail(f"{engine} plugin.json must be schema_version 2")
        if doc.get("engine") != engine:
            fail(f"{engine} plugin.json engine mismatch: {doc.get('engine')!r}")
        version = doc.get("plugin_version")
        if not isinstance(version, str) or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
            fail(f"{engine} plugin.json has invalid plugin_version")
        files = validate_files(
            bundle, doc.get("files"), engine, f"{engine} plugin.json", require_size=True
        )
        check_tree(bundle, set(files), {"plugin.json"})
        copy_listed(bundle, dest, files)
        manifest = {
            "schema_version": 1,
            "engine": engine,
            "plugin_version": version,
            "files": files,
        }
        (dest / "manifest.json").write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n", encoding="utf-8"
        )
        os.chmod(dest / "manifest.json", 0o644)
        print(f"adapted {engine} schema-2 plugin.json -> schema-1 manifest.json ({len(files)} files)")
    elif legacy_json.exists():
        data = read_regular(legacy_json, f"{engine} manifest.json")
        try:
            doc = json.loads(data.decode("utf-8"))
        except Exception as exc:
            fail(f"invalid {engine} manifest.json: {exc}")
        if not isinstance(doc, dict) or doc.get("schema_version") != 1:
            fail(f"{engine} schema-1 manifest.json expected")
        if doc.get("engine") != engine:
            fail(f"{engine} manifest.json engine mismatch: {doc.get('engine')!r}")
        version = doc.get("plugin_version")
        if not isinstance(version, str) or not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version):
            fail(f"{engine} manifest.json has invalid plugin_version")
        files = validate_files(
            bundle, doc.get("files"), engine, f"{engine} manifest.json", require_size=False
        )
        check_tree(bundle, set(files), {"manifest.json"})
        copy_listed(bundle, dest, files)
        shutil.copyfile(legacy_json, dest / "manifest.json")
        os.chmod(dest / "manifest.json", 0o644)
        print(f"copied {engine} schema-1 manifest.json bundle ({len(files)} files)")
    else:
        fail(f"{engine} bundle has neither plugin.json nor manifest.json")


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--native-root", required=True, type=Path)
    parser.add_argument("--engines", default="rhvoice,piper,newfon")
    parser.add_argument("--arch", default="amd64")
    parser.add_argument("--out", required=True, type=Path)
    args = parser.parse_args()
    arch = args.arch
    if arch == "aarch64":
        arch = "arm64"
    if arch not in ("amd64", "arm64"):
        fail(f"unsupported arch {args.arch!r} (want amd64 or arm64)")
    engines = [e.strip() for e in args.engines.split(",") if e.strip()]
    if not engines:
        fail("no engines requested")
    out = args.out
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)
    for engine in engines:
        art = args.native_root / f"native-{engine}-{arch}"
        if not art.is_dir():
            art = args.native_root / f"native-{engine}"
        if not art.is_dir():
            art = args.native_root
        prepare_engine(engine, arch, art, out)
    print(f"catalog inputs ready in {out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
