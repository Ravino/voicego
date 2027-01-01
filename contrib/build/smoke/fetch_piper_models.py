#!/usr/bin/env python3
"""Download lock-pinned external piper/piper-streaming model archives for smoke."""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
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
    parser.add_argument(
        "--entry",
        default="",
        help="lock entry id (default: auto-detect piper-voice-packs, else piper-models)",
    )
    parser.add_argument(
        "--only",
        action="append",
        default=[],
        help="fetch only the named model archive(s) (repeatable)",
    )
    args = parser.parse_args()
    only = {item.strip() for item in args.only if item.strip()}
    try:
        lock = json.loads(args.lock.read_text(encoding="utf-8"))
    except Exception as exc:
        fail(f"read lock: {exc}")
    lock_entries = lock.get("entries", [])
    entry_id = args.entry
    if not entry_id:
        present = {
            e.get("id") for e in lock_entries if isinstance(e, dict)
        }
        entry_id = (
            "piper-voice-packs" if "piper-voice-packs" in present else "piper-models"
        )
    entries = [e for e in lock_entries if e.get("id") == entry_id]
    if len(entries) != 1:
        fail(f"expected exactly one {entry_id} lock entry, found {len(entries)}")
    expected = entries[0].get("expected_artifacts")
    if not isinstance(expected, list) or not expected:
        fail("lock entry has no expected_artifacts")
    if only:
        known = {
            str(art.get("url", "")).rsplit("/", 1)[-1]
            for art in expected
            if isinstance(art, dict)
        }
        unknown = sorted(only - known)
        if unknown:
            fail(f"unknown --only model(s): {', '.join(unknown)}")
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
        archive = art.get("archive", name)
        if not isinstance(archive, str) or archive != name:
            fail(f"artifact archive {archive!r} does not match URL basename {name!r}")
        if entry_id == "piper-models":
            valid_name = name.startswith("vits-piper-") and name.endswith(".tar.bz2")
        elif entry_id == "piper-streaming-voice-packs":
            valid_name = bool(
                re.fullmatch(
                    r"piper-streaming-[A-Za-z0-9_]+(?:-[A-Za-z0-9_]+)*"
                    r"-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz",
                    name,
                )
            )
        else:
            valid_name = (
                bool(
                    re.fullmatch(
                        r"[a-z]{2}_[A-Z]{2}-[A-Za-z0-9_]+-(?:low|medium|high)"
                        r"-[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz",
                        name,
                    )
                )
            )
        if not valid_name:
            fail(f"unexpected piper model URL: {url}")
        if only and name not in only:
            continue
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
