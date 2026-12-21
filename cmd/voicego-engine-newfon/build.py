#!/usr/bin/env python3
"""Build and test the optional Linux Newfon plugin and its Rulex assets."""

import argparse
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


CORE_REVISION = "a1ea7e1d3347e08a8d75f485a7c9235ea3998241"
RULEX_REVISION = "3569d696088082da15f4c184da03041f83733fbb"
LMDB_REVISION = "ba47717cc87753f86f24135c17bfaaa82d5daf53"
PACKAGE = "./cmd/voicego-engine-newfon"
RULEX_LIB = "librulexdb-newfon.so.2"
CORE_SOURCES = (
    "female", "intonator", "male", "numerics", "sink", "soundproducer",
    "speechrate_control", "synth", "text2speech", "time_planner", "transcription",
    "utterance", "voices",
)
RULEX_DATA = (
    ("X", "explicit.dict"), ("M", "implicit.dict"), ("L", "lexicon.rules"),
    ("G", "general.rules"), ("P", "prefix.rules"), ("C", "correction.rules"),
)


def require_revision(path, expected):
    revision = subprocess.check_output(
        ["git", "-C", str(path), "rev-parse", "HEAD"], text=True,
    ).strip()
    if revision != expected:
        raise SystemExit(f"Expected {expected} in {path}, found {revision}")
    subprocess.run(["git", "-C", str(path), "diff", "--quiet", "HEAD", "--"], check=True)


def build(newfon, out):
    if not sys.platform.startswith("linux"):
        raise SystemExit("Build the Newfon/Rulex bundle on Linux")
    repo = Path(__file__).resolve().parents[2]
    core = newfon / "Newfon_core"
    rulex = newfon / "external/rulex"
    lmdb = newfon / "external/lmdb"
    for path, revision in ((core, CORE_REVISION), (rulex, RULEX_REVISION), (lmdb, LMDB_REVISION)):
        require_revision(path, revision)
    lmdb = lmdb / "libraries/liblmdb"

    cc = os.environ.get("CC", "cc")
    ar = os.environ.get("AR", "ar")
    out.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="voicego-newfon-", dir=out) as directory:
        work = Path(directory)
        objects = []
        for name in CORE_SOURCES:
            obj = work / f"{name}.o"
            subprocess.run([
                cc, "-O2", "-std=gnu11", "-fPIC", "-I", str(core / "include"),
                "-I", str(core / "src"), "-c", str(core / "src" / f"{name}.c"), "-o", str(obj),
            ], check=True)
            objects.append(str(obj))
        library = work / "libnewfon_core.a"
        subprocess.run([ar, "rcs", str(library), *objects], check=True)

        # Keep the Rulex library replaceable and next to the executable.
        search_path = "-Wl,-rpath,$ORIGIN"
        subprocess.run([
            cc, "-O2", "-std=gnu11", "-fPIC", "-shared", "-pthread", "-I", str(lmdb),
            f"-Wl,-soname,{RULEX_LIB}", "-o", str(work / RULEX_LIB),
            str(rulex / "src/lexdb.c"), str(rulex / "src/coder.c"),
            str(lmdb / "mdb.c"), str(lmdb / "midl.c"),
        ], check=True)
        lexholder = work / "lexholder-ru"
        subprocess.run([
            cc, "-O2", "-std=gnu11", "-I", str(lmdb), "-o", str(lexholder),
            str(rulex / "src/lexholder.c"), "-L", str(work), search_path, f"-l:{RULEX_LIB}",
        ], check=True)
        database = work / "rulex.db"
        for flag, name in RULEX_DATA:
            subprocess.run([str(lexholder), "-q", "-f", str(rulex / "data" / name),
                            f"-{flag}", str(database)], check=True)

        # The Go tool splits these flags. Quote paths as a single argument.
        env = os.environ.copy()
        env["CC"] = cc
        env["CGO_ENABLED"] = "1"
        env["CGO_CFLAGS"] = f'-I "{core / "include"}" -I "{rulex / "src"}" -I "{lmdb}"'
        env["CGO_LDFLAGS"] = f'"{library}" -L "{work}" {search_path} -l:{RULEX_LIB} -lm'
        env["LD_LIBRARY_PATH"] = os.pathsep.join(filter(None, (str(work), env.get("LD_LIBRARY_PATH"))))
        env["NEWFON_RULEX_TEST_DB"] = str(database)
        subprocess.run(["go", "test", "-v", "-tags", "newfon", PACKAGE], cwd=repo, env=env, check=True)
        plugin = work / "voicego-engine-newfon"
        subprocess.run(["go", "build", "-trimpath", "-tags", "newfon", "-o", str(plugin), PACKAGE],
                       cwd=repo, env=env, check=True)

        licenses = {
            core / "LICENSE": "Newfon_core-LICENSE.txt",
            rulex / "LICENSE.LGPL-2": "Rulex-library-LICENSE.txt",
            rulex / "LICENSE.GPL-2": "Rulex-tools-LICENSE.txt",
            lmdb / "LICENSE": "LMDB-LICENSE.txt",
        }
        for source, name in licenses.items():
            shutil.copyfile(source, work / name)
        for name in (plugin.name, RULEX_LIB, lexholder.name, database.name, *licenses.values()):
            (work / name).replace(out / name)
    print(out / "voicego-engine-newfon")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--newfon", type=Path, required=True, help="Newfon checkout with its submodules")
    parser.add_argument("--out", type=Path, required=True, help="directory for the Linux bundle")
    args = parser.parse_args()
    build(args.newfon.resolve(), args.out.resolve())
