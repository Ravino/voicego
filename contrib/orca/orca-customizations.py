# SPDX-License-Identifier: AGPL-3.0-or-later
"""
Orca customization that registers VoiceGo as a third speech-server factory.

Orca loads this file on startup if it exists at
   ~/.local/share/orca/orca-customizations.py
The hardcoded list at orca/speech_manager.py:69 is mutable from here, so we
just append "voicegofactory" to it. Orca's loader (speech_manager.py
~line 2066) falls back to importing the bare module name from sys.path when
the `orca.<name>` import fails, so the factory module living next to this
file is enough — no Orca-package patching required.

If you already have customizations in this file, merge the body below into
your existing one.
"""

import os
import sys

# Ensure ~/.local/share/orca (where voicegofactory.py lives) is importable.
_THIS_DIR = os.path.dirname(os.path.abspath(__file__))
if _THIS_DIR not in sys.path:
    sys.path.insert(0, _THIS_DIR)

# Register VoiceGo alongside Speech Dispatcher and Spiel.
try:
    from orca import speech_manager

    if "voicegofactory" not in speech_manager.SPEECH_FACTORY_MODULES:
        speech_manager.SPEECH_FACTORY_MODULES.append("voicegofactory")
except Exception:  # pragma: no cover — best-effort customisation
    pass
