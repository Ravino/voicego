# SPDX-License-Identifier: AGPL-3.0-or-later
"""VoiceGo speech-server factory for Orca 48.x.

This module registers VoiceGo as a separate speech system in Orca's
Preferences -> Voice -> Speech system dropdown. It mirrors the Orca 48.1
speech-dispatcher backend (camelCase factory API, ``get_speech_server``,
``SSML.markupText``) but creates its SSIP connection with:

  * address from ``VOICEGO_SOCKET`` (path or ``unix_socket:<path>``),
    else ``SPEECHD_ADDRESS``, else
    ``unix_socket:$XDG_RUNTIME_DIR/voicego/voicego.sock``;
  * ``autospawn=False``, so a missing/restarting VoiceGo daemon never
    triggers upstream speech-dispatcher to spawn on VoiceGo's socket path.

Orca 48.1 has no ``orca.speech_manager`` and calls the speech-server factory
methods in camelCase; older/newer Orca APIs are rejected at import time (see
the version gate below).
"""

from __future__ import annotations

import inspect
import locale
import os
import time

from gi.repository import GLib

from orca import debug, guilabels, messages, speechserver, settings
from orca.acss import ACSS
from orca.ssml import SSML, SSMLCapabilities

try:
    import speechd
except Exception:
    speechd = None


# Version gate: Orca 48.x API. If Orca changes these, fail loudly instead of
# silently misbehaving (Orca's customization loader reports import errors).
if not hasattr(speechserver.SpeechServer, "getFactoryName") or not hasattr(
    SSML, "markupText"
):
    raise ImportError(
        "voicegofactory requires Orca 48.x (camelCase SpeechServer factory API "
        "and SSML.markupText); use SPEECHD_ADDRESS with the stock factory or "
        "update contrib/orca for your Orca version"
    )

_VOICEGO_COMPONENT = "voicego"


def _voicego_address() -> str:
    """Return the SSIP address for VoiceGo's UNIX socket."""
    addr = os.environ.get("VOICEGO_SOCKET") or os.environ.get("SPEECHD_ADDRESS")
    if addr:
        if ":" in addr and addr.split(":", 1)[0] in (
            "unix_socket",
            "unix",
            "inet_socket",
            "inet",
        ):
            return addr
        return f"unix_socket:{addr}"
    runtime = os.environ.get("XDG_RUNTIME_DIR") or f"/run/user/{os.getuid()}"
    return f"unix_socket:{runtime}/voicego/voicego.sock"


def _speechd_supports_no_autospawn() -> bool:
    if speechd is None:
        return False
    try:
        params = inspect.signature(speechd.SSIPClient).parameters
    except (TypeError, ValueError):
        return False
    return "address" in params and "autospawn" in params


class SpeechServer(speechserver.SpeechServer):
    """Orca 48.x speech server backed by VoiceGo's SSIP endpoint."""

    _active_servers = {}

    DEFAULT_SERVER_ID = "default"
    _SERVER_NAMES = {DEFAULT_SERVER_ID: guilabels.DEFAULT_SYNTHESIZER}

    # ---------------- factory API (Orca 48.x) ----------------

    @staticmethod
    def getFactoryName() -> str:
        return "VoiceGo"

    @staticmethod
    def getSpeechServers() -> list["SpeechServer"]:
        servers: list[SpeechServer] = []
        default = SpeechServer._get_speech_server(SpeechServer.DEFAULT_SERVER_ID)
        if default is not None:
            servers.append(default)
            for module in default.list_output_modules():
                server = SpeechServer._get_speech_server(module)
                if server is not None and server not in servers:
                    servers.append(server)
        return servers

    @classmethod
    def _get_speech_server(cls, serverId: str) -> "SpeechServer | None":
        if serverId not in cls._active_servers:
            cls(serverId)
        return cls._active_servers.get(serverId)

    @staticmethod
    def get_speech_server(info: list[str] | None = None) -> "SpeechServer | None":
        thisId = info[1] if info is not None else SpeechServer.DEFAULT_SERVER_ID
        return SpeechServer._get_speech_server(thisId)

    @staticmethod
    def shutdownActiveServers() -> None:
        for server in list(SpeechServer._active_servers.values()):
            server.shutdown()

    # ---------------- instance lifecycle ----------------

    def __init__(self, serverId: str) -> None:
        super().__init__()
        self._id = serverId
        self._client = None
        self._current_voice_properties: dict[object, object] = {}
        self._address = _voicego_address()
        self._acss_manipulators = (
            (ACSS.RATE, self._set_rate),
            (ACSS.AVERAGE_PITCH, self._set_pitch),
            (ACSS.GAIN, self._set_volume),
            (ACSS.FAMILY, self._set_family),
        )

        if not _speechd_supports_no_autospawn():
            debug.print_message(
                debug.LEVEL_WARNING,
                "VOICEGO: python3-speechd is missing or lacks address/autospawn "
                "support; refusing to connect (upgrade python3-speechd)",
                True,
            )
            return
        if not hasattr(speechd, "CallbackType"):
            debug.print_message(
                debug.LEVEL_WARNING,
                "VOICEGO: python3-speechd is too old (CallbackType missing)",
                True,
            )
            return

        try:
            most = speechd.PunctuationMode.MOST
        except Exception:
            most = speechd.PunctuationMode.SOME
        self._PUNCTUATION_MODE_MAP = {
            settings.PUNCTUATION_STYLE_ALL: speechd.PunctuationMode.ALL,
            settings.PUNCTUATION_STYLE_MOST: most,
            settings.PUNCTUATION_STYLE_SOME: speechd.PunctuationMode.SOME,
            settings.PUNCTUATION_STYLE_NONE: speechd.PunctuationMode.NONE,
        }
        self._CALLBACK_TYPE_MAP = {
            speechd.CallbackType.BEGIN: speechserver.SayAllContext.PROGRESS,
            speechd.CallbackType.CANCEL: speechserver.SayAllContext.INTERRUPTED,
            speechd.CallbackType.END: speechserver.SayAllContext.COMPLETED,
            speechd.CallbackType.INDEX_MARK: speechserver.SayAllContext.PROGRESS,
        }
        self._default_voice_name = guilabels.SPEECH_DEFAULT_VOICE % serverId

        try:
            self._init()
        except Exception:
            debug.print_exception(debug.LEVEL_WARNING)
            debug.print_message(
                debug.LEVEL_WARNING,
                f"VOICEGO: could not connect to {self._address}",
                True,
            )
        else:
            SpeechServer._active_servers[serverId] = self

    def _init(self) -> None:
        # Never autospawn: if VoiceGo is down, fail cleanly instead of letting
        # speech-dispatcher start on VoiceGo's socket path.
        self._client = speechd.SSIPClient(
            "Orca",
            component=self._id,
            address=self._address,
            autospawn=False,
        )
        client = self._client
        client.set_priority(speechd.Priority.MESSAGE)
        if self._id != self.DEFAULT_SERVER_ID:
            client.set_output_module(self._id)
        self._current_voice_properties = {}
        mode = self._PUNCTUATION_MODE_MAP.get(
            settings.verbalizePunctuationStyle,
            speechd.PunctuationMode.SOME,
        )
        client.set_punctuation(mode)
        client.set_data_mode(speechd.DataMode.SSML)

    def _send_command(self, command, *args, **kwargs):
        if self._client is None:
            return None
        try:
            return command(*args, **kwargs)
        except speechd.SSIPCommunicationError:
            debug.print_message(
                debug.LEVEL_INFO,
                "VOICEGO: Connection lost. Trying to reconnect.",
                True,
            )
            try:
                self.reset()
            except Exception as error:
                debug.print_message(
                    debug.LEVEL_WARNING,
                    f"VOICEGO: reconnect failed: {error}",
                    True,
                )
                self._client = None
                return None
            if self._client is None:
                return None
            name = getattr(command, "__name__", None)
            try:
                if name and hasattr(self._client, name):
                    return getattr(self._client, name)(*args, **kwargs)
                return command(*args, **kwargs)
            except Exception as error:
                debug.print_message(
                    debug.LEVEL_WARNING,
                    f"VOICEGO: retry failed: {error}",
                    True,
                )
                return None
        except speechd.SSIPCommandError:
            return None
        except Exception as error:
            debug.print_message(
                debug.LEVEL_INFO, f"VOICEGO: command error: {error}", True
            )
            return None

    # ---------------- ACSS / speech parameters ----------------

    def _set_rate(self, acss_rate) -> None:
        rate = int(2 * max(0, min(99, acss_rate)) - 98)
        self._send_command(self._client.set_rate, rate)

    def _set_pitch(self, acss_pitch) -> None:
        pitch = int(20 * max(0, min(9, acss_pitch)) - 90)
        self._send_command(self._client.set_pitch, pitch)

    def _set_volume(self, acss_volume) -> None:
        volume = int(15 * max(0, min(9, acss_volume)) - 35)
        self._send_command(self._client.set_volume, volume)

    def _get_language_and_dialect(self, acss_family):
        if acss_family is None:
            acss_family = {}
        language = acss_family.get(speechserver.VoiceFamily.LANG)
        dialect = acss_family.get(speechserver.VoiceFamily.DIALECT)
        if not language:
            familyLocale, _encoding = locale.getdefaultlocale()
            language, dialect = "", ""
            if familyLocale:
                localeValues = familyLocale.split("_")
                language = localeValues[0]
                if len(localeValues) == 2:
                    dialect = localeValues[1]
        return language, dialect

    def _set_family(self, acss_family) -> None:
        lang, dialect = self._get_language_and_dialect(acss_family)
        if lang:
            # VoiceGo currently matches language tags case-sensitively; send
            # lower-case tags so "en-US" from Orca matches "en-us" catalogue
            # entries. (Core normalisation is tracked separately.)
            self._send_command(self._client.set_language, lang.lower())
            if dialect:
                self._send_command(
                    self._client.set_language, f"{lang.lower()}-{dialect.lower()}"
                )
        try:
            set_synthesis_voice = self._client.set_synthesis_voice
        except AttributeError:
            return
        name = acss_family.get(speechserver.VoiceFamily.NAME)
        if name is not None and name != self._default_voice_name:
            self._send_command(set_synthesis_voice, name)

    def _apply_acss(self, acss) -> None:
        if acss is None:
            acss = settings.voices[settings.DEFAULT_VOICE]
        current = self._current_voice_properties
        for acss_property, method in self._acss_manipulators:
            value = acss.get(acss_property)
            if value is not None:
                if current.get(acss_property) != value:
                    method(value)
                    current[acss_property] = value
            elif acss_property == ACSS.AVERAGE_PITCH:
                method(5.0)
                current[acss_property] = 5.0
            elif acss_property == ACSS.GAIN:
                method(10)
                current[acss_property] = 10
            elif acss_property == ACSS.RATE:
                method(50)
                current[acss_property] = 50
            elif acss_property == ACSS.FAMILY:
                method({})
                current[acss_property] = {}

    # ---------------- speech ----------------

    def _speak(self, text: str, acss, **kwargs) -> None:
        if isinstance(text, ACSS):
            text = ""
        ssml = SSML.markupText(text, SSMLCapabilities.MARK)
        self._apply_acss(acss)
        self._send_command(self._client.speak, ssml, **kwargs)

    def speak(self, text=None, acss=None, interrupt=True) -> None:
        if not text or self._client is None:
            return
        if len(text) == 1:
            self._apply_acss(acss)
            self._send_command(self._client.char, text)
        else:
            self._speak(text, acss)

    def speak_character(self, character, acss=None) -> None:
        if self._client is None or not character:
            return
        self._apply_acss(acss)
        self._send_command(self._client.char, character)

    def speak_key_event(self, event, acss=None) -> None:
        if self._client is None:
            return
        event_string = event.get_key_name()
        lockingStateString = event.get_locking_state_string()
        event_string = f"{event_string} {lockingStateString}".strip()
        if len(event_string) == 1:
            self._apply_acss(acss)
            self._send_command(self._client.key, event_string)
        else:
            self.speak(event_string, acss=acss)

    def say_all(self, utterance_iterator, progress_callback) -> None:
        GLib.idle_add(self._say_all, utterance_iterator, progress_callback)

    def _say_all(self, iterator, orca_callback):
        try:
            context, acss = next(iterator)
        except StopIteration:
            pass
        else:

            def callback(callbackType, index_mark=None):
                t = self._CALLBACK_TYPE_MAP.get(callbackType)
                if t is None:
                    return
                if t == speechserver.SayAllContext.PROGRESS:
                    if index_mark:
                        index = index_mark.split(":")
                        if len(index) >= 2:
                            start, end = index[0:2]
                            try:
                                context.currentOffset = context.startOffset + int(start)
                                context.currentEndOffset = context.startOffset + int(end)
                            except ValueError:
                                context.currentOffset = context.startOffset
                                context.currentEndOffset = None
                    else:
                        context.currentOffset = context.startOffset
                        context.currentEndOffset = None
                elif t == speechserver.SayAllContext.COMPLETED:
                    context.currentOffset = context.endOffset
                    context.currentEndOffset = None
                GLib.idle_add(orca_callback, context.copy(), t)
                if t == speechserver.SayAllContext.COMPLETED:
                    GLib.idle_add(self._say_all, iterator, orca_callback)

            self._speak(
                context.utterance,
                acss,
                callback=callback,
                event_types=list(self._CALLBACK_TYPE_MAP.keys()),
            )
        return False

    def _cancel(self) -> None:
        if self._client is not None:
            self._send_command(self._client.cancel)

    def _change_default_speech_rate(self, step, decrease=False) -> None:
        acss = settings.voices[settings.DEFAULT_VOICE]
        delta = step * (decrease and -1 or +1)
        rate = acss.get(ACSS.RATE, 50)
        acss[ACSS.RATE] = max(0, min(99, rate + delta))
        self.speak(
            messages.SPEECH_SLOWER if decrease else messages.SPEECH_FASTER,
            acss=acss,
        )

    def _change_default_speech_pitch(self, step, decrease=False) -> None:
        acss = settings.voices[settings.DEFAULT_VOICE]
        delta = step * (decrease and -1 or +1)
        pitch = acss.get(ACSS.AVERAGE_PITCH, 5)
        acss[ACSS.AVERAGE_PITCH] = max(0, min(9, pitch + delta))
        self.speak(
            messages.SPEECH_LOWER if decrease else messages.SPEECH_HIGHER,
            acss=acss,
        )

    def _change_default_speech_volume(self, step, decrease=False) -> None:
        acss = settings.voices[settings.DEFAULT_VOICE]
        delta = step * (decrease and -1 or +1)
        volume = acss.get(ACSS.GAIN, 10)
        acss[ACSS.GAIN] = max(0, min(9, volume + delta))
        self.speak(
            messages.SPEECH_SOFTER if decrease else messages.SPEECH_LOUDER,
            acss=acss,
        )

    def increaseSpeechRate(self, step=5) -> None:
        self._change_default_speech_rate(step)

    def decreaseSpeechRate(self, step=5) -> None:
        self._change_default_speech_rate(step, decrease=True)

    def increaseSpeechPitch(self, step=0.5) -> None:
        self._change_default_speech_pitch(step)

    def decreaseSpeechPitch(self, step=0.5) -> None:
        self._change_default_speech_pitch(step, decrease=True)

    def increaseSpeechVolume(self, step=0.5) -> None:
        self._change_default_speech_volume(step)

    def decreaseSpeechVolume(self, step=0.5) -> None:
        self._change_default_speech_volume(step, decrease=True)

    # ---------------- language / voices ----------------

    def getLanguage(self) -> str:
        if self._client is None:
            return ""
        return self._send_command(self._client.get_language) or ""

    def setLanguage(self, language, dialect) -> None:
        if not language or self._client is None:
            return
        self._send_command(self._client.set_language, language.lower())
        if dialect:
            self._send_command(
                self._client.set_language, f"{language.lower()}-{dialect.lower()}"
            )

    def _normalizedLanguageAndDialect(self, language, dialect=""):
        if "-" in language:
            normalized_language = language.split("-", 1)[0].lower()
            normalized_dialect = language.split("-", 1)[-1].lower()
        else:
            normalized_language = language.lower()
            normalized_dialect = dialect.lower()
        return normalized_language, normalized_dialect

    def getVoiceFamiliesForLanguage(self, language, dialect="", maximum=None):
        start = time.time()
        target_language, target_dialect = self._normalizedLanguageAndDialect(
            language, dialect
        )
        result = []
        if self._client is not None:
            voices = self._send_command(self._client.list_synthesis_voices) or ()
            for voice in voices:
                normalized_language, normalized_dialect = (
                    self._normalizedLanguageAndDialect(voice[1])
                )
                if normalized_language != target_language:
                    continue
                if normalized_dialect == target_dialect:
                    result.append(voice)
                elif not normalized_dialect and target_dialect == target_language:
                    result.append(voice)
                if maximum is not None and len(result) >= maximum:
                    break
        debug.print_message(
            debug.LEVEL_INFO,
            f"VOICEGO: Found {len(result)} match(es) for language='{language}' "
            f"dialect='{dialect}' in {time.time() - start:.4f}s.",
            True,
        )
        return result

    def shouldChangeVoiceForLanguage(self, language, dialect="") -> bool:
        current_language, current_dialect = self._normalizedLanguageAndDialect(
            self.getLanguage()
        )
        other_language, other_dialect = self._normalizedLanguageAndDialect(
            language, dialect
        )
        if current_language == other_language and current_dialect == other_dialect:
            return False
        self.getVoiceFamiliesForLanguage(other_language, other_dialect, maximum=1)
        return True

    def getVoiceFamilies(self) -> list[speechserver.VoiceFamily]:
        locale_name = locale.getlocale(locale.LC_MESSAGES)[0]
        if locale_name is None or "_" not in locale_name:
            locale_language = None
        else:
            locale_lang, locale_dialect = locale_name.split("_", 1)
            locale_language = locale_lang + "-" + locale_dialect

        voices = ()
        if self._client is not None:
            try:
                voices = tuple(
                    self._send_command(self._client.list_synthesis_voices) or ()
                )
            except Exception:
                voices = ()

        default_lang = ""
        if locale_language:
            locale_lang = locale_language.split("-", 1)[0]
            for name, lang, variant in voices:
                if (lang or "").lower() == locale_language.lower():
                    default_lang = locale_language
                    break
            if not default_lang:
                for name, lang, variant in voices:
                    if (lang or "").lower() == locale_lang.lower():
                        default_lang = locale_lang
                        break
            if not default_lang:
                default_lang = locale_language

        voices = ((self._default_voice_name, default_lang, None),) + voices

        families = []
        for name, lang, variant in voices:
            lang = lang or ""
            families.append(
                speechserver.VoiceFamily(
                    {
                        speechserver.VoiceFamily.NAME: name,
                        speechserver.VoiceFamily.LANG: lang.partition("-")[0],
                        speechserver.VoiceFamily.DIALECT: lang.partition("-")[2],
                        speechserver.VoiceFamily.VARIANT: variant,
                    }
                )
            )
        return families

    # ---------------- output module / synthesizer ----------------

    def getOutputModule(self):
        if self._client is None:
            return ""
        return self._send_command(self._client.get_output_module) or ""

    def setOutputModule(self, module) -> None:
        if self._client is not None:
            self._send_command(self._client.set_output_module, module)

    def list_output_modules(self):
        if self._client is None:
            return ()
        try:
            return tuple(self._send_command(self._client.list_output_modules) or ())
        except Exception:
            return ()

    # ---------------- punctuation / capitalization ----------------

    def updateCapitalizationStyle(self) -> None:
        if self._client is None:
            return
        if settings.capitalizationStyle == settings.CAPITALIZATION_STYLE_ICON:
            style = "icon"
        elif settings.capitalizationStyle == settings.CAPITALIZATION_STYLE_SPELL:
            style = "spell"
        else:
            style = "none"
        self._send_command(self._client.set_cap_let_recogn, style)

    def updatePunctuationLevel(self) -> None:
        if self._client is None:
            return
        mode = self._PUNCTUATION_MODE_MAP.get(
            settings.verbalizePunctuationStyle,
            speechd.PunctuationMode.SOME,
        )
        self._send_command(self._client.set_punctuation, mode)

    # ---------------- info / lifecycle ----------------

    def get_info(self) -> list[str]:
        return [self._SERVER_NAMES.get(self._id, self._id), self._id]

    def stop(self) -> None:
        self._cancel()

    def shutdown(self) -> None:
        try:
            if self._client is not None:
                self._client.close()
        except Exception:
            pass
        self._client = None
        SpeechServer._active_servers.pop(self._id, None)

    def reset(self, text=None, acss=None) -> None:
        try:
            if self._client is not None:
                self._client.close()
        except Exception:
            pass
        self._client = None
        self._init()
