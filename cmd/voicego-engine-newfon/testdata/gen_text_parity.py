#!/usr/bin/env python3
"""Generate text_parity.json from pinned upstream Newfon preprocessing.

The oracle is the RU text pipeline of the pinned NVDA Newfon driver
(``src/synthDrivers/newfon/__init__.py``): ``_processText``, ``_sourceSegments``
and ``_encodeChunk`` with Rulex disabled.  NVDA and configobj are not needed:
this script installs small import stubs, loads the pinned package from
``--newfon`` and drives the real upstream methods.

Case semantics:

* ``input`` is the request text.  It is stripped first, exactly as upstream
  ``_speakTask`` and the Go engine do, then passed to ``_processText``.
* ``characters`` and ``single_characters`` are SPARSE overrides merged over the
  defaults parsed from the pinned ``config.spec``.  An empty mapping means the
  upstream defaults.  Keys are lower-cased, matching upstream ``_characterMap``.
* ``dictionary`` is always empty in this fixture: the plugin dictionary and
  spelling paths are Go extensions covered by hand-written Go tests.
* ``processed`` is the result of ``_processText``, ``segments`` is
  ``_sourceSegments(processed)``, and ``encoded_hex`` contains the upstream
  ``_encodeChunk`` bytes for each segment in order (Rulex disabled).
* The plugin maps NUL to a space before encoding; that safety exception is
  intentionally not part of this upstream parity fixture.

Usage:
    python3 gen_text_parity.py --newfon PATH [--output PATH]
    python3 gen_text_parity.py --newfon PATH --check [--output PATH]
"""

from __future__ import annotations

import argparse
import contextlib
import hashlib
import importlib.util
import json
import os
import re
import subprocess
import sys
import tempfile
import types
from pathlib import Path

PINNED_NEWFON_REVISION = "d3e37c282ae8ce87e7008db9d74a4a252faa19a3"
PINNED_INIT_SHA256 = "dc50f0af8f430289c1f520fc55094e35561083a805adee2c61b6c388b267f30b"
PINNED_CONFIG_SPEC_SHA256 = "53212fd4e95c6122d26677fcabfb5b4dcb312a36eb966324761a02ae415bf246"

DRIVER_DIR = Path("src/synthDrivers/newfon")
INIT_REL = DRIVER_DIR / "__init__.py"
CONFIG_SPEC_REL = DRIVER_DIR / "config.spec"


class ParityError(RuntimeError):
    """Generation failed due to a bad checkout, pin or fixture invariant."""


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_file(path: Path) -> str:
    return _sha256_bytes(path.read_bytes())


def _check_revision(newfon: Path) -> None:
    """Verify the checkout HEAD when the upstream tree is a git repository."""
    git_dir = newfon / ".git"
    if not git_dir.exists():
        return
    try:
        result = subprocess.run(
            ["git", "-C", str(newfon), "rev-parse", "HEAD"],
            check=False,
            capture_output=True,
            text=True,
        )
    except OSError:
        return
    if result.returncode != 0:
        return
    actual = result.stdout.strip()
    if actual != PINNED_NEWFON_REVISION:
        raise ParityError(
            f"Newfon checkout HEAD is {actual}, expected pinned revision "
            f"{PINNED_NEWFON_REVISION}; check out the pinned revision or update "
            "PINNED_NEWFON_REVISION and hashes in gen_text_parity.py"
        )


def parse_config_spec(path: Path) -> tuple[dict[str, str], dict[str, str]]:
    """Read [Characters]/[SingleCharacters] defaults from upstream config.spec."""
    try:
        text = path.read_text(encoding="utf-8")
    except OSError as exc:
        raise ParityError(f"cannot read upstream config.spec {path}: {exc}") from exc
    tables: dict[str, dict[str, str]] = {"Characters": {}, "SingleCharacters": {}}
    section: str | None = None
    key_re = re.compile(r"^(\S+)\s*=\s*string\(default=(.*)\)\s*$")
    for line in text.splitlines():
        stripped = line.strip()
        if stripped.startswith("[") and stripped.endswith("]"):
            section = stripped[1:-1]
            continue
        if section not in tables or not stripped or stripped.startswith("#"):
            continue
        match = key_re.match(stripped)
        if not match:
            continue
        key, value = match.group(1), match.group(2)
        tables[section][key.lower()] = value
    if not tables["Characters"] or not tables["SingleCharacters"]:
        raise ParityError(f"no default character tables found in {path}")
    return tables["Characters"], tables["SingleCharacters"]


@contextlib.contextmanager
def _upstream_import_stubs():
    """Install minimal stubs for NVDA/configobj imports used by Newfon."""
    saved = dict(sys.modules)

    def module(name: str, **attrs) -> types.ModuleType:
        mod = types.ModuleType(name)
        for key, value in attrs.items():
            setattr(mod, key, value)
        sys.modules[name] = mod
        return mod

    class _Dummy:
        def __init__(self, *args, **kwargs):
            self.args = args
            self.kwargs = kwargs

    class _DummySynthDriver:
        pass

    class _DummyNotifier:
        def notify(self, *args, **kwargs):
            return None

    class _DummyLogger:
        def __getattr__(self, name):
            def _log(*args, **kwargs):
                return None

            return _log

    module("config", conf={})
    module("addonHandler", initTranslation=lambda: None)
    module(
        "globalVars",
        appArgs=types.SimpleNamespace(configPath="/nonexistent-nvda-config", secure=True),
    )
    module("nvwave")
    configobj = module(
        "configobj",
        ConfigObj=_Dummy,
        flatten_errors=lambda *args, **kwargs: [],
    )
    configobj.__path__ = []
    validate = module("configobj.validate", Validator=_Dummy)
    validate.__path__ = []
    speech = module(
        "speech.commands",
        IndexCommand=_Dummy,
        PitchCommand=_Dummy,
        RateCommand=_Dummy,
        VolumeCommand=_Dummy,
        BreakCommand=_Dummy,
        SpeechCommand=_Dummy,
    )
    speech.__path__ = []
    module(
        "synthDriverHandler",
        SynthDriver=_DummySynthDriver,
        VoiceInfo=_Dummy,
        LanguageInfo=_Dummy,
        synthIndexReached=_DummyNotifier(),
        synthDoneSpeaking=_DummyNotifier(),
    )
    auto_settings = module("autoSettingsUtils")
    auto_settings.__path__ = []
    module(
        "autoSettingsUtils.driverSetting",
        DriverSetting=_Dummy,
        NumericDriverSetting=_Dummy,
        BooleanDriverSetting=_Dummy,
    )
    module("autoSettingsUtils.utils", StringParameterInfo=_Dummy)
    module("logHandler", log=_DummyLogger())

    try:
        import ctypes.wintypes  # noqa: F401
    except Exception:
        # Some Python builds cannot import ctypes.wintypes off Windows.  Newfon
        # only uses wintypes.HMODULE inside an unused DLL unload helper.
        wintypes = module(
            "ctypes.wintypes",
            HMODULE=int,
            DWORD=int,
            HANDLE=int,
            BOOL=int,
            LPSTR=str,
            LPCSTR=str,
        )
        import ctypes

        ctypes.wintypes = wintypes

    try:
        yield
    finally:
        for name in list(sys.modules):
            if name not in saved:
                del sys.modules[name]
        sys.modules.update(saved)


def load_upstream(newfon_root: Path):
    """Load the pinned upstream package with NVDA/config stubs."""
    init_path = newfon_root / INIT_REL
    if not init_path.is_file():
        raise ParityError(f"upstream driver file not found: {init_path}")
    with _upstream_import_stubs():
        spec = importlib.util.spec_from_file_location(
            "_newfon_upstream_parity",
            init_path,
            submodule_search_locations=[str(init_path.parent)],
        )
        if spec is None or spec.loader is None:
            raise ParityError(f"cannot load upstream driver from {init_path}")
        module = importlib.util.module_from_spec(spec)
        sys.modules[spec.name] = module
        try:
            spec.loader.exec_module(module)
        except Exception as exc:
            raise ParityError(f"failed to import upstream Newfon driver: {exc}") from exc
    return module


def _make_driver(upstream, characters: dict[str, str], single_characters: dict[str, str]):
    driver = upstream.SynthDriver.__new__(upstream.SynthDriver)
    setattr(
        driver,
        "_SynthDriver__user_config",
        {"Characters": characters, "SingleCharacters": single_characters},
    )
    driver._applyTextConfiguration()
    # Rulex is disabled for parity cases; no C/ctypes dictionary is opened.
    setattr(driver, "_SynthDriver__rulex_dict", None)
    return driver


def _case(
    name: str,
    input_text: str,
    *,
    characters: dict[str, str] | None = None,
    single_characters: dict[str, str] | None = None,
) -> dict:
    return {
        "name": name,
        "input": input_text,
        "mode": "normal",
        "characters": dict(characters or {}),
        "single_characters": dict(single_characters or {}),
        "dictionary": {},
    }


def build_cases() -> list[dict]:
    """Return all parity cases required by the fix plan."""
    cases: list[dict] = []
    add = cases.append

    # Single characters: Cyrillic, Latin, space, parentheses, braille.
    add(_case("single-cyrillic-be", "б"))
    add(_case("single-cyrillic-be-upper", "Б"))
    add(_case("single-cyrillic-yo", "ё"))
    add(_case("single-latin-a", "a"))
    add(_case("single-latin-a-upper", "A"))
    add(_case("single-latin-q", "q"))
    add(_case("single-space", " "))
    add(_case("single-paren-open", "("))
    add(_case("single-paren-close", ")"))
    add(_case("single-braille-blank", "⠀"))
    add(_case("single-braille-dot-1", "⠁"))
    add(_case("single-braille-two-dots", "⠃"))
    add(_case("single-braille-eight-dots", "⣿"))

    # camelCase and abbreviation rules.
    add(_case("camel-chatgpt", "chatGPT"))
    add(_case("camel-rutts", "RuTTS"))
    add(_case("camel-ttsengine", "TTSEngine"))
    add(_case("abbrev-html", "HTML"))
    add(_case("abbrev-xhtml", "xHTML"))
    add(_case("abbrev-vsnh", "ВСНХ"))
    add(_case("abbrev-mvd", "МВД"))
    add(_case("word-ozon", "ОЗОН"))
    add(_case("word-gif", "GIF"))
    add(_case("abbrev-scsi", "SCSI"))
    add(_case("abbrev-png", "PNG"))
    add(_case("abbrev-abcd", "ABCD"))
    add(_case("camel-cyrillic-case", "АБВГд"))
    add(_case("camel-cyrillic-word", "приветМир"))
    add(_case("abbrev-lower-tts", "ттс"))
    add(_case("abbrev-mixed-tts", "ТтС"))

    # Single Latin between Cyrillic/other letters, plus trimming.
    add(_case("single-latin-between-cyrillic", "а b в"))
    add(_case("single-latin-trimmed", " a "))
    add(_case("single-latin-word", "ab"))
    add(_case("single-latin-adjacent-cyrillic", "aб"))
    add(_case("single-latin-before-extra-i", "aі"))
    add(_case("single-latin-before-yat", "aѣ"))

    # Letter after a digit.
    add(_case("digit-letter-cyrillic", "1а"))
    add(_case("digit-letter-latin", "2b"))
    add(_case("digit-letter-cyrillic-be", "2б"))
    add(_case("digit-letter-multidigit", "12б"))
    add(_case("digit-letter-ya", "3я"))
    add(_case("digit-letter-pairs", "1а2б"))
    add(_case("digit-extra-letter", "1і"))

    # Pre-reform and extra Cyrillic letters.
    add(_case("prereform-word", "ХЛѢБЪ"))
    add(_case("extra-letters-word", "іѣѳѵўґ"))
    add(_case("extra-letter-yat-single", "ѣ"))
    add(_case("extra-letter-ge-upper", "Ґ"))

    # Combining acute and explicit '+'.
    add(_case("combining-acute", "мо́локо"))
    add(_case("explicit-plus-accent", "мо+локо"))
    add(_case("combining-acute-two-words", "мо́локо и хле́б"))
    add(_case("combining-acute-after-characters", "хлѣ́бъ"))
    add(_case("combining-acute-second-in-word", "мо́ло́ко"))

    # Parentheses translation.
    add(_case("parens-phrase", "да (нет)"))
    add(_case("parens-around-word", "(привет)"))
    add(_case("parens-between-words", "раз(два)три"))

    # Braille patterns beyond a single cell.
    add(_case("braille-dots-sequence", "⠁⠃"))
    add(_case("braille-in-text", "код ⠿ ок"))
    add(_case("braille-blank-in-text", "да⠀нет"))

    # Unreadable KOI8-R graphics and unencodable characters (default config).
    add(_case("unreadable-graphics", "©│°"))
    add(_case("unreadable-mixed", "да│нет©°"))
    add(_case("unreadable-rating-bar", "ratings │"))
    add(_case("unencodable-emoji-dash-ellipsis", "Ёлка🌲растёт — да…"))
    add(_case("unencodable-punctuation", "да — нет… «так» №1"))
    add(_case("unencodable-emoji-only", "🌲"))

    # Config overrides making unreadable/graphics/emoji text readable.
    add(_case("characters-at-sign", "да@нет", characters={"@": "собака"}))
    add(_case("characters-copyright", "©", characters={"©": "копирайт"}))
    add(
        _case(
            "characters-graphics-bar",
            "│",
            characters={"│": "вертикальная черта"},
        )
    )
    add(
        _case(
            "characters-emoji-in-gap",
            "Ёлка🌲растёт",
            characters={"🌲": "ёлка"},
        )
    )
    add(
        _case(
            "characters-unreadable-combined",
            "©│°🌲",
            characters={
                "©": "копирайт",
                "│": "черта",
                "°": "градус",
                "🌲": "ёлка",
            },
        )
    )
    add(
        _case(
            "characters-inside-word-override",
            "ХЛѢБЪ",
            characters={"ѣ": "ять"},
        )
    )
    add(
        _case(
            "single-characters-q",
            "q",
            single_characters={"q": "ку"},
        )
    )
    add(
        _case(
            "single-characters-q-upper",
            "Q",
            single_characters={"q": "ку"},
        )
    )
    add(
        _case(
            "single-characters-q-upper-key",
            "Q",
            single_characters={"Q": "ку"},
        )
    )
    add(
        _case(
            "single-characters-copyright",
            "©",
            single_characters={"©": "копирайт"},
        )
    )
    add(
        _case(
            "single-characters-graphics-bar",
            "│",
            single_characters={"│": "вертикальная черта"},
        )
    )
    add(
        _case(
            "single-characters-override-abbreviation",
            "QQ",
            single_characters={"q": "ку"},
        )
    )

    # Whitespace handling.
    add(_case("whitespace-collapse", "  привет   мир \n"))
    add(_case("whitespace-tabs-newlines", "да\t\tнет\n\n—\r\nтак"))
    add(_case("whitespace-inner-punctuation", "  да.   нет  "))
    add(_case("empty", ""))
    add(_case("whitespace-only", " \t\n\r "))

    # Long text: first segment 80..160, later 240..700, boundaries and digit runs.
    add(_case("long-first-punct-100", "а" * 99 + ". " + "а" * 199))
    add(_case("long-first-below-softstart", "а" * 79 + "." + "а" * 220))
    add(_case("long-first-whitespace-fallback", "а" * 100 + " " + "а" * 199))
    add(_case("long-first-hard-limit-160", "а" * 300))
    add(_case("long-first-punct-at-80", "а" * 80 + "." + "а" * 100))
    add(_case("long-first-punct-at-159", "а" * 159 + "?" + "а" * 100))
    add(
        _case(
            "long-second-punct-700",
            "а" * 150 + "! " + "а" * 699 + "?" + "а" * 100,
        )
    )
    add(
        _case(
            "long-second-hard-limit",
            "а" * 150 + "! " + "а" * 800 + "а" * 100,
        )
    )
    add(
        _case(
            "long-second-whitespace",
            "а" * 150 + "! " + "а" * 300 + " " + "а" * 400,
        )
    )
    add(
        _case(
            "long-digit-run-first",
            "а" * 155 + "1234567890" + " " + "а" * 135,
        )
    )
    add(
        _case(
            "long-digit-run-second",
            "а" * 150 + "! " + "а" * 695 + "1234567890" + "а" * 100,
        )
    )
    add(_case("long-multi-segment-1000", "а" * 1000))
    add(_case("long-cyrillic-punctuation", "а" * 100 + "." + "а" * 100))

    # NUL sanitization is a documented Go safety exception, not upstream parity.
    return cases


def generate(newfon_root: Path) -> dict:
    """Generate the parity fixture mapping for a pinned upstream checkout."""
    newfon_root = newfon_root.resolve()
    _check_revision(newfon_root)

    init_path = newfon_root / INIT_REL
    spec_path = newfon_root / CONFIG_SPEC_REL
    if not init_path.is_file():
        raise ParityError(f"upstream driver file not found: {init_path}")
    if not spec_path.is_file():
        raise ParityError(f"upstream config.spec not found: {spec_path}")

    actual_init_sha = _sha256_file(init_path)
    if actual_init_sha != PINNED_INIT_SHA256:
        raise ParityError(
            f"unexpected upstream __init__.py sha256 {actual_init_sha}, expected "
            f"{PINNED_INIT_SHA256}; update the pin and regenerate the fixture"
        )
    actual_spec_sha = _sha256_file(spec_path)
    if actual_spec_sha != PINNED_CONFIG_SPEC_SHA256:
        raise ParityError(
            f"unexpected upstream config.spec sha256 {actual_spec_sha}, expected "
            f"{PINNED_CONFIG_SPEC_SHA256}; update the pin and regenerate the fixture"
        )

    default_characters, default_single = parse_config_spec(spec_path)
    upstream = load_upstream(newfon_root)

    results: list[dict] = []
    seen: set[str] = set()
    for raw_case in build_cases():
        name = raw_case["name"]
        if name in seen:
            raise ParityError(f"duplicate parity case name: {name}")
        seen.add(name)

        characters = dict(default_characters)
        characters.update(raw_case["characters"])
        single_characters = dict(default_single)
        single_characters.update(raw_case["single_characters"])

        driver = _make_driver(upstream, characters, single_characters)
        # Mirror _speakTask: strip before _processText, then segments and encoding.
        stripped = raw_case["input"].strip()
        processed = driver._processText(stripped, "ru")
        segments = list(upstream._sourceSegments(processed))
        encoded_hex: list[str] = []
        for segment in segments:
            data = driver._encodeChunk(segment, "ru", False)
            encoded_hex.append(data.hex())

        results.append(
            {
                "name": name,
                "input": raw_case["input"],
                "mode": raw_case["mode"],
                "characters": raw_case["characters"],
                "single_characters": raw_case["single_characters"],
                "dictionary": raw_case["dictionary"],
                "processed": processed,
                "segments": segments,
                "encoded_hex": encoded_hex,
            }
        )

    return {
        "newfon_revision": PINNED_NEWFON_REVISION,
        "upstream_sha256": actual_init_sha,
        "cases": results,
    }


def render_json(data: dict) -> str:
    return json.dumps(data, ensure_ascii=False, indent=2) + "\n"


def write_atomic(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=path.name + ".", dir=path.parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as handle:
            handle.write(text)
        os.chmod(tmp_name, 0o644)
        os.replace(tmp_name, path)
    except Exception:
        with contextlib.suppress(OSError):
            os.unlink(tmp_name)
        raise


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description=(
            "Generate text parity fixtures from the pinned upstream Newfon "
            "__init__.py (no NVDA or configobj needed)."
        )
    )
    parser.add_argument(
        "--newfon",
        required=True,
        type=Path,
        metavar="DIR",
        help="path to the pinned upstream Newfon checkout",
    )
    parser.add_argument(
        "--output",
        type=Path,
        default=Path(__file__).resolve().parent / "text_parity.json",
        metavar="FILE",
        help="output JSON path (default: testdata/text_parity.json)",
    )
    parser.add_argument(
        "--check",
        action="store_true",
        help="verify that --output is up to date instead of writing it",
    )
    args = parser.parse_args(argv)

    try:
        data = generate(args.newfon)
    except ParityError as exc:
        print(f"gen_text_parity: error: {exc}", file=sys.stderr)
        return 1

    text = render_json(data)
    if args.check:
        try:
            current = args.output.read_text(encoding="utf-8")
        except OSError as exc:
            print(f"gen_text_parity: error: cannot read {args.output}: {exc}", file=sys.stderr)
            return 1
        if current != text:
            print(
                f"gen_text_parity: error: {args.output} is stale; regenerate it "
                "with gen_text_parity.py",
                file=sys.stderr,
            )
            return 1
        print(f"ok: {args.output} matches pinned upstream ({len(data['cases'])} cases)")
        return 0

    write_atomic(args.output, text)
    print(f"wrote {args.output} ({len(data['cases'])} cases)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
