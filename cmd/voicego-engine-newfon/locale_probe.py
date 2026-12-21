#!/usr/bin/env python3
"""Query the active glibc locale charmap from an unconfined process.

Ubuntu 26.04 ships an AppArmor profile that confines /usr/bin/locale. The
confined locale(1) binary cannot open LC_CTYPE files under a LOCPATH tree
outside /usr/lib/locale (openat returns EACCES), even when the tree is
identical to the system locale. Unconfined glibc consumers such as Python,
Go and Rulex's C code load the same tree fine, so this small stdlib-only
probe calls setlocale()/nl_langinfo(CODESET) directly instead of exec'ing
the confined locale(1). It also behaves like `locale charmap` for callers:
it prints only the charmap to stdout and keeps stderr empty on success.
"""

from __future__ import annotations

import locale
import sys

USAGE = "usage: locale_probe.py charmap | --version"


def _version() -> int:
    info = sys.version_info
    print(f"voicego locale probe (python {info[0]}.{info[1]}.{info[2]})")
    return 0


def _charmap() -> int:
    try:
        locale.setlocale(locale.LC_ALL, "")
        charmap = locale.nl_langinfo(locale.CODESET)
    except (locale.Error, ValueError) as exc:
        print(f"locale_probe: {exc}", file=sys.stderr)
        return 1
    sys.stdout.write(f"{charmap}\n")
    return 0


def main(argv: list[str]) -> int:
    if argv == ["charmap"]:
        return _charmap()
    if argv == ["--version"]:
        return _version()
    print(USAGE, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
