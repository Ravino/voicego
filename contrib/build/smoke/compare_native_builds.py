#!/usr/bin/env python3
"""Verify two native-bundle runner outputs are byte-for-byte deterministic.

Both directories are the parent directory (``--out`` parent) produced by
scripts/build_native_bundles_container.sh for the same engine/revision.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import stat
import sys
from pathlib import Path


def fail(message: str) -> None:
    print(f"compare_native_builds: {message}", file=sys.stderr)
    raise SystemExit(1)


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def tree_signature(root: Path) -> dict[str, tuple[int, str]]:
    if root.is_symlink() or not root.is_dir():
        fail(f"missing bundle directory: {root}")
    signature: dict[str, tuple[int, str]] = {}
    for current, dirs, files in os.walk(root, topdown=True, followlinks=False):
        current_path = Path(current)
        for name in sorted(dirs):
            path = current_path / name
            if path.is_symlink():
                fail(f"bundle contains symlinked directory: {path}")
            rel = path.relative_to(root).as_posix() + "/"
            signature[rel] = (path.stat().st_mode & 0o777, "dir")
        for name in sorted(files):
            path = current_path / name
            st = path.lstat()
            if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
                fail(f"bundle contains non-regular file: {path}")
            rel = path.relative_to(root).as_posix()
            signature[rel] = (st.st_mode & 0o777, sha256_file(path))
    return signature


def diff_maps(left: dict, right: dict, label: str) -> None:
    if left == right:
        return
    missing = sorted(set(left) - set(right))
    extra = sorted(set(right) - set(left))
    changed = sorted(name for name in set(left) & set(right) if left[name] != right[name])
    fail(
        f"{label} differs between builds: missing={missing} extra={extra} "
        f"changed={changed}"
    )


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--engine", required=True)
    parser.add_argument("--arch", default="amd64")
    parser.add_argument("--first", required=True, type=Path)
    parser.add_argument("--second", required=True, type=Path)
    args = parser.parse_args()
    engine = args.engine
    if not re.fullmatch(r"[a-z0-9-]+", engine):
        fail(f"invalid engine {engine!r}")
    arch = args.arch
    if arch == "aarch64":
        arch = "arm64"
    if arch not in ("amd64", "arm64"):
        fail(f"unsupported arch {args.arch!r} (want amd64 or arm64)")

    first, second = args.first, args.second
    bundle_rel = f"{engine}-bundle"
    diff_maps(
        tree_signature(first / bundle_rel),
        tree_signature(second / bundle_rel),
        "bundle tree",
    )

    single_files = [
        f"{engine}.host-requirements.json",
        f"{engine}.elf-report.json",
        f"{engine}.smoke.txt",
    ]
    for name in single_files:
        left = first / name
        right = second / name
        for path in (left, right):
            if path.is_symlink() or not path.is_file():
                fail(f"missing native artifact file: {path}")
        if left.read_bytes() != right.read_bytes():
            fail(f"{name} differs between builds")

    archives = sorted(first.glob(f"{engine}-*-linux-{arch}.tar.gz"))
    archives2 = sorted(second.glob(f"{engine}-*-linux-{arch}.tar.gz"))
    if len(archives) != 1 or len(archives2) != 1:
        fail(
            f"expected one {engine}-*-linux-{arch}.tar.gz per build, got "
            f"{len(archives)} and {len(archives2)}"
        )
    archive1, archive2 = archives[0], archives2[0]
    if archive1.name != archive2.name:
        fail(f"archive names differ: {archive1.name} != {archive2.name}")
    for archive in (archive1, archive2):
        if archive.is_symlink() or not archive.is_file():
            fail(f"archive must be a regular file: {archive}")
        sidecar = archive.with_name(archive.name + ".sha256")
        if sidecar.is_symlink() or not sidecar.is_file():
            fail(f"missing archive sidecar: {sidecar}")
        digest = sha256_file(archive)
        expected = f"{digest}  {archive.name}\n".encode("ascii")
        if sidecar.read_bytes() != expected:
            fail(f"archive sidecar mismatch: {sidecar}")
    if sha256_file(archive1) != sha256_file(archive2) or archive1.stat().st_size != archive2.stat().st_size:
        fail(f"archive differs between builds: {archive1.name}")
    sidecar1 = archive1.with_name(archive1.name + ".sha256")
    sidecar2 = archive2.with_name(archive2.name + ".sha256")
    if sidecar1.read_bytes() != sidecar2.read_bytes():
        fail("archive sidecar differs between builds")

    for path, label in (
        (first / f"{engine}.host-requirements.json", "host requirements"),
        (first / f"{engine}.elf-report.json", "ELF report"),
    ):
        try:
            doc = json.loads(path.read_text(encoding="utf-8"))
        except Exception as exc:
            fail(f"invalid {label} JSON {path}: {exc}")
        if not isinstance(doc, dict):
            fail(f"{label} must be a JSON object: {path}")
        if doc.get("arch") is not None and doc.get("arch") != arch:
            fail(f"{label} arch {doc.get('arch')!r} != requested {arch!r}: {path}")

    print(
        f"NATIVE_DETERMINISTIC_OK engine={engine} arch={arch} archive={archive1.name} "
        f"sha256={sha256_file(archive1)}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
