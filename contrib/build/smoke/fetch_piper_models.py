#!/usr/bin/env python3
"""Download lock-pinned piper model archives for offline smoke containers."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path


def fail(message: str) -> None:
    print(f"fetch_piper_models: {message}", file=sys.stderr)
    raise SystemExit(1)


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--lock", required=True, type=Path)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--entry", default="piper-models")
    args = parser.parse_args()
    try:
        lock = json.loads(args.lock.read_text(encoding="utf-8"))
    except Exception as exc:
        fail(f"read lock: {exc}")
    entries = [e for e in lock.get("entries", []) if e.get("id") == args.entry]
    if len(entries) != 1:
        fail(f"expected exactly one {args.entry} lock entry, found {len(entries)}")
    expected = entries[0].get("expected_artifacts")
    if not isinstance(expected, list) or not expected:
        fail("lock entry has no expected_artifacts")
    args.out.mkdir(parents=True, exist_ok=True)
    for art in expected:
        art_id = art.get("id")
        url = art.get("url")
        sha = art.get("sha256")
        size = art.get("size")
        if not isinstance(art_id, str) or not isinstance(url, str) or not isinstance(sha, str):
            fail("invalid artifact entry in lock")
        if isinstance(size, bool) or not isinstance(size, int) or size <= 0:
            fail(f"invalid size for {art_id}")
        name = url.rsplit("/", 1)[-1]
        if not name.startswith("vits-piper-") or not name.endswith(".tar.bz2"):
            fail(f"unexpected piper model URL: {url}")
        dest = args.out / name
        if dest.exists():
            if dest.is_symlink() or not dest.is_file():
                fail(f"refusing non-regular cached model: {dest}")
            if dest.stat().st_size == size and sha256_file(dest) == sha:
                print(f"cached {name}")
                continue
        print(f"downloading {url}")
        tmp = dest.with_suffix(dest.suffix + ".tmp")
        try:
            with urllib.request.urlopen(url, timeout=120) as resp, tmp.open("wb") as out:
                while True:
                    chunk = resp.read(1 << 20)
                    if not chunk:
                        break
                    out.write(chunk)
        except (urllib.error.URLError, OSError) as exc:
            tmp.unlink(missing_ok=True)
            fail(f"download {url}: {exc}")
        if tmp.stat().st_size != size or sha256_file(tmp) != sha:
            tmp.unlink(missing_ok=True)
            fail(f"downloaded {name} does not match lock sha256/size")
        os.replace(tmp, dest)
        print(f"verified {name}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
