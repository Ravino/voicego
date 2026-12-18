# SPDX-License-Identifier: AGPL-3.0-or-later
"""Orca 48.x customization that registers the VoiceGo speech factory.

Orca loads this file from $XDG_DATA_HOME/orca/orca-customizations.py
(normally ~/.local/share/orca/orca-customizations.py). Orca 48.1 has no
orca.speech_manager module; it reads factory module names from
orca.settings.speechFactoryModules and imports "orca.<name>".

This file:
  1. makes the directory containing voicegofactory.py importable,
  2. registers the module as orca.voicegofactory (the import path Orca uses),
  3. appends "voicegofactory" to orca.settings.speechFactoryModules.

If you already have an orca-customizations.py, merge this body into it.
Optional: export ORCA_VOICEGO_DEFAULT=1 to also make VoiceGo the default
speech system; otherwise pick it in Preferences -> Voice -> Speech system.
"""

import importlib
import os
import sys

_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
if _THIS_DIR not in sys.path:
    sys.path.insert(0, _THIS_DIR)

try:
    _voicego = importlib.import_module("voicegofactory")
    import orca
    import orca.settings as _orca_settings

    sys.modules["orca.voicegofactory"] = _voicego
    setattr(orca, "voicegofactory", _voicego)

    if "voicegofactory" not in _orca_settings.speechFactoryModules:
        _orca_settings.speechFactoryModules.append("voicegofactory")

    if os.environ.get("ORCA_VOICEGO_DEFAULT", "").strip().lower() in (
        "1",
        "true",
        "yes",
    ):
        _orca_settings.speechServerFactory = "voicegofactory"
except Exception:
    # Best-effort customization: never break Orca startup if VoiceGo is
    # unavailable or the installed Orca API differs (see voicegofactory.py).
    pass
