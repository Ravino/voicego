# SPDX-License-Identifier: AGPL-3.0-or-later
"""Minimal Orca speech-server factory for VoiceGo.

Architecture:
  * One _SharedConnection per Orca process — a single SSIPClient that
    talks to voicegod. All voice/rate/pitch/volume state lives here.
  * Many SpeechServer instances, one per output_module + a "default"
    pseudo-server. They share the connection and only differ in which
    module they target — picking a server in Orca's Synthesis dropdown
    flips the shared client's output_module before speaking.
  * No per-server SSIPClient (the previous fan-out opened N parallel
    connections that all spoke focus events — the chorus the user heard).
"""

from __future__ import annotations

import gc
import os
from typing import TYPE_CHECKING, Any

from gi.repository import GLib

from orca import debug, guilabels, speechserver
from orca.acss import ACSS
from orca.speechserver import CapitalizationStyle, PunctuationStyle
from orca.ssml import SSML, SSMLCapabilities

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator
    from typing import ClassVar

    from orca import input_event
    from orca.speechserver import VoiceFamily

try:
    import speechd
except Exception:
    _SPEECHD_AVAILABLE = False
else:
    _SPEECHD_AVAILABLE = True


def _voicego_address() -> str:
    if env := os.environ.get("VOICEGO_SOCKET"):
        return env
    runtime = os.environ.get("XDG_RUNTIME_DIR", f"/run/user/{os.getuid()}")
    return f"unix_socket:{runtime}/voicego/voicego.sock"


class _SharedConnection:
    """Singleton SSIPClient + state shared across all SpeechServer wrappers."""

    _instance: _SharedConnection | None = None

    @classmethod
    def get(cls) -> _SharedConnection:
        if cls._instance is None:
            cls._instance = cls()
        return cls._instance

    @classmethod
    def shutdown(cls) -> None:
        if cls._instance is not None:
            cls._instance._close()
            cls._instance = None

    def __init__(self) -> None:
        self._client: Any = None
        self._active_module: str | None = None
        self._current_voice: str | None = None
        self._current_lang: str | None = None
        self._current_rate: int | None = None
        self._current_pitch: int | None = None
        self._current_volume: int | None = None
        self._available_modules: tuple[str, ...] = ()
        self._punct_map: dict[PunctuationStyle, Any] = {}
        if _SPEECHD_AVAILABLE:
            most = getattr(speechd.PunctuationMode, "MOST", speechd.PunctuationMode.SOME)
            self._punct_map = {
                PunctuationStyle.ALL: speechd.PunctuationMode.ALL,
                PunctuationStyle.MOST: most,
                PunctuationStyle.SOME: speechd.PunctuationMode.SOME,
                PunctuationStyle.NONE: speechd.PunctuationMode.NONE,
            }
            self._cb_map = {
                speechd.CallbackType.BEGIN: speechserver.SayAllContext.PROGRESS,
                speechd.CallbackType.CANCEL: speechserver.SayAllContext.INTERRUPTED,
                speechd.CallbackType.END: speechserver.SayAllContext.COMPLETED,
                speechd.CallbackType.INDEX_MARK: speechserver.SayAllContext.PROGRESS,
            }
            self._connect()

    def _connect(self) -> None:
        prev = os.environ.get("SPEECHD_ADDRESS")
        os.environ["SPEECHD_ADDRESS"] = _voicego_address()
        try:
            self._client = speechd.SSIPClient("Orca-VoiceGo", component="shared")
        except Exception as e:
            debug.print_message(debug.LEVEL_SEVERE, f"VOICEGO: connect failed: {e}", True)
            self._client = None
            return
        finally:
            if prev is None:
                os.environ.pop("SPEECHD_ADDRESS", None)
            else:
                os.environ["SPEECHD_ADDRESS"] = prev
        self._client.set_priority(speechd.Priority.TEXT)
        self._client.set_data_mode(speechd.DataMode.SSML)
        # Cache the module list once — voicegod's registry is fixed for the
        # daemon's lifetime; we refresh on reset.
        try:
            self._available_modules = tuple(self._client.list_output_modules() or ())
        except Exception:
            self._available_modules = ()
        debug.print_message(
            debug.LEVEL_INFO,
            f"VOICEGO: connected, modules={self._available_modules}",
            True,
        )

    def _close(self) -> None:
        try:
            if self._client is not None:
                self._client.close()
        except Exception:
            pass
        self._client = None
        gc.collect()

    def reset(self) -> None:
        self._close()
        self._current_voice = None
        self._current_lang = None
        self._current_rate = None
        self._current_pitch = None
        self._current_volume = None
        self._active_module = None
        self._connect()

    def _ensure_connected(self) -> bool:
        if self._client is not None:
            return True
        if not _SPEECHD_AVAILABLE:
            return False
        try:
            self._connect()
        except Exception as e:
            debug.print_message(debug.LEVEL_WARNING, f"VOICEGO: lazy connect failed: {e}", True)
            return False
        return self._client is not None

    def _send(self, fn_or_attr: Any, *args: Any, **kwargs: Any) -> Any:
        # Accept either a bound method (fn) or an attribute name (str) so a
        # lazy reconnect can rebind to the FRESH self._client. The factory
        # paths still pass bound methods; we re-resolve them after reconnect
        # in the retry path.
        if not self._ensure_connected():
            return None
        try:
            if isinstance(fn_or_attr, str):
                return getattr(self._client, fn_or_attr)(*args, **kwargs)
            return fn_or_attr(*args, **kwargs)
        except speechd.SSIPCommunicationError as e:
            debug.print_message(debug.LEVEL_INFO, f"VOICEGO: reconnecting after {e}", True)
            self.reset()
            if not self._ensure_connected():
                return None
            try:
                if isinstance(fn_or_attr, str):
                    return getattr(self._client, fn_or_attr)(*args, **kwargs)
                # Bound method may now point at a stale client object; resolve
                # by name through the new client.
                name = getattr(fn_or_attr, "__name__", None)
                if name and hasattr(self._client, name):
                    return getattr(self._client, name)(*args, **kwargs)
                return fn_or_attr(*args, **kwargs)
            except Exception as e2:
                debug.print_message(debug.LEVEL_WARNING, f"VOICEGO: retry failed: {e2}", True)
                return None
        except Exception as e:
            debug.print_message(debug.LEVEL_INFO, f"VOICEGO: send error: {e}", True)
            return None

    # ---------------- module + voice catalogue ----------------

    def available_modules(self) -> tuple[str, ...]:
        return self._available_modules

    def select_module(self, module: str | None) -> None:
        """Activate a module on the shared client. No-op if module is None or
        not in voicegod's catalog (we'd rather use voicego's default than
        force an unknown module that produces silence)."""
        if not module:
            return
        if self._available_modules and module not in self._available_modules:
            debug.print_message(
                debug.LEVEL_WARNING,
                f"VOICEGO: module '{module}' not in catalog {self._available_modules} — ignoring",
                True,
            )
            return
        if module == self._active_module:
            return
        self._send(self._client.set_output_module, module)
        self._active_module = module
        # Voice/lang are module-scoped on the voicegod side; forget cached
        # values so the next _apply re-sends them.
        self._current_voice = None
        self._current_lang = None
        self._current_rate = None
        self._current_pitch = None
        self._current_volume = None

    def list_voices(self) -> list[tuple[str, str, str | None]]:
        v = self._send(self._client.list_synthesis_voices) or []
        return [tuple(x) for x in v]

    def list_voices_for_lang(self, lang: str) -> list[tuple[str, str, str | None]]:
        v = self._send(self._client.list_synthesis_voices, lang) or []
        return [tuple(x) for x in v]

    # ---------------- speak + apply ----------------

    def apply(self, defaults: dict[str, Any], acss: dict[str, Any] | None) -> None:
        if self._client is None:
            return
        merged: dict[str, Any] = dict(defaults)
        if acss:
            merged.update(acss)
        family = merged.get(ACSS.FAMILY) or {}
        name = family.get(speechserver.VoiceFamily.NAME) or ""
        if name and name != self._current_voice:
            self._send(self._client.set_synthesis_voice, name)
            self._current_voice = name
        lang = family.get(speechserver.VoiceFamily.LANG) or ""
        dialect = family.get(speechserver.VoiceFamily.DIALECT) or ""
        full_lang = f"{lang}-{dialect}" if (lang and dialect) else lang
        if full_lang and full_lang != self._current_lang:
            self._send(self._client.set_language, full_lang)
            self._current_lang = full_lang
        rate = merged.get(ACSS.RATE)
        if rate is not None:
            r = int(2 * max(0, min(99, rate)) - 98)
            if r != self._current_rate:
                self._send(self._client.set_rate, r)
                self._current_rate = r
        pitch = merged.get(ACSS.AVERAGE_PITCH)
        if pitch is not None:
            p = int(20 * max(0, min(9, pitch)) - 90)
            if p != self._current_pitch:
                self._send(self._client.set_pitch, p)
                self._current_pitch = p
        gain = merged.get(ACSS.GAIN)
        if gain is not None:
            v = int(15 * max(0, min(9, gain)) - 35)
            if v != self._current_volume:
                self._send(self._client.set_volume, v)
                self._current_volume = v

    def speak(self, text: str, callback: Callable[..., Any] | None = None, event_types: list[Any] | None = None) -> None:
        if self._client is None:
            return
        if len(text) == 1:
            self._send(self._client.char, text)
            return
        ssml = SSML.markup_text(text, SSMLCapabilities.MARK)
        if callback is not None:
            self._send(self._client.speak, ssml, callback=callback, event_types=event_types or [])
        else:
            self._send(self._client.speak, ssml)

    def char(self, c: str) -> None:
        if self._client is None:
            return
        self._send(self._client.char, c)

    def cancel(self) -> None:
        if self._client is None:
            return
        self._send(self._client.cancel)

    def set_punctuation(self, level: PunctuationStyle) -> None:
        if self._client is None or level not in self._punct_map:
            return
        self._send(self._client.set_punctuation, self._punct_map[level])

    def set_cap_let_recogn(self, mode: str) -> None:
        if self._client is None:
            return
        self._send(self._client.set_cap_let_recogn, mode)


class SpeechServer(speechserver.SpeechServer):
    """One wrapper per output module (plus a "default" wrapper). All share
    the singleton _SharedConnection."""

    _LOG_PREFIX: ClassVar[str] = "VOICEGO"
    _active_servers: ClassVar[dict[str, SpeechServer]] = {}
    DEFAULT_SERVER_ID = "default"
    _SERVER_NAMES: ClassVar[dict[str, str]] = {DEFAULT_SERVER_ID: guilabels.DEFAULT_SYNTHESIZER}

    @staticmethod
    def get_factory_name() -> str:
        return "VoiceGo"

    @staticmethod
    def get_speech_servers() -> list[SpeechServer]:
        """Return the default server + one per voicegod output_module so
        Orca's Synthesis dropdown shows the real catalog. All wrappers
        share the same SSIPClient so picking a different one just calls
        set_output_module — no second connection."""
        conn = _SharedConnection.get()
        out: list[SpeechServer] = []
        d = SpeechServer._get_speech_server(SpeechServer.DEFAULT_SERVER_ID)
        if d is not None:
            out.append(d)
        for m in conn.available_modules():
            s = SpeechServer._get_speech_server(m)
            if s is not None and s not in out:
                out.append(s)
        return out

    @staticmethod
    def get_speech_server(info: list[str] | None = None) -> SpeechServer | None:
        sid = info[1] if info is not None else SpeechServer.DEFAULT_SERVER_ID
        return SpeechServer._get_speech_server(sid)

    @classmethod
    def _get_speech_server(cls, sid: str) -> SpeechServer | None:
        if sid not in cls._active_servers:
            cls(sid)
        return cls._active_servers.get(sid)

    @staticmethod
    def shutdown_active_servers() -> None:
        for s in list(SpeechServer._active_servers.values()):
            s.shutdown()
        _SharedConnection.shutdown()

    def __init__(self, sid: str) -> None:
        super().__init__()
        self._id = sid
        self._conn = _SharedConnection.get()
        self._default_voice: dict[str, Any] = {}
        # Activate this server's module on construction — except for the
        # "default" pseudo-server which leaves voicegod on its TOML default.
        if sid != SpeechServer.DEFAULT_SERVER_ID:
            self._conn.select_module(sid)
        SpeechServer._active_servers[sid] = self

    # ---------------- speak ----------------

    def _activate(self) -> None:
        if self._id != SpeechServer.DEFAULT_SERVER_ID:
            self._conn.select_module(self._id)

    def speak(self, text: str | None = None, acss: dict[str, Any] | None = None) -> None:
        if not text:
            return
        self._activate()
        self._conn.apply(self._default_voice, acss)
        self._conn.speak(text)

    def speak_character(
        self,
        character: str,
        acss: dict[str, Any] | None = None,
        cap_style: CapitalizationStyle | None = None,
    ) -> None:
        self._activate()
        self._conn.apply(self._default_voice, acss)
        if cap_style == CapitalizationStyle.SPELL:
            self._conn.set_cap_let_recogn("spell")
            self._conn.char(character)
            self._conn.set_cap_let_recogn("none")
            return
        self._conn.char(character)

    def speak_key_event(
        self,
        event: input_event.KeyboardEvent,
        acss: dict[str, Any] | None = None,
    ) -> None:
        name = event.get_key_name()
        locking = event.get_locking_state_string()
        s = f"{name} {locking}".strip()
        if len(s) == 1:
            self.speak_character(s, acss=acss)
        else:
            self.speak(s, acss=acss)

    # ---------------- say-all ----------------

    def say_all(
        self,
        utterance_iterator: Iterator[tuple[speechserver.SayAllContext, dict[str, Any]]],
        progress_callback: Callable[[speechserver.SayAllContext, int], None],
    ) -> None:
        GLib.idle_add(self._say_all_step, utterance_iterator, progress_callback)

    def _say_all_step(
        self,
        it: Iterator[tuple[speechserver.SayAllContext, dict[str, Any]]],
        cb: Callable[[speechserver.SayAllContext, int], None],
    ) -> bool:
        try:
            ctx, acss = next(it)
        except StopIteration:
            return False
        self._activate()
        self._conn.apply(self._default_voice, acss)

        cb_map = self._conn._cb_map  # noqa: SLF001

        def on_event(callback_type: Any, index_mark: str | None = None) -> None:
            kind = cb_map.get(callback_type)
            if kind is None:
                return
            if kind == speechserver.SayAllContext.PROGRESS and index_mark:
                parts = index_mark.split(":")
                if len(parts) >= 2:
                    ctx.current_offset = ctx.start_offset + int(parts[0])
                    ctx.current_end_offset = ctx.start_offset + int(parts[1])
            elif kind == speechserver.SayAllContext.COMPLETED:
                ctx.current_offset = ctx.end_offset
                ctx.current_end_offset = None
            GLib.idle_add(cb, ctx.copy(), kind)
            if kind == speechserver.SayAllContext.COMPLETED:
                GLib.idle_add(self._say_all_step, it, cb)

        self._conn.speak(ctx.utterance, callback=on_event, event_types=list(cb_map.keys()))
        return False

    # ---------------- voice catalogue ----------------

    def get_voice_families(self) -> list[speechserver.VoiceFamily]:
        self._activate()
        out = []
        for name, lang, variant in self._conn.list_voices():
            lp, _, dp = (lang or "").partition("-")
            out.append(
                speechserver.VoiceFamily(
                    {
                        speechserver.VoiceFamily.NAME: name,
                        speechserver.VoiceFamily.LANG: lp,
                        speechserver.VoiceFamily.DIALECT: dp,
                        speechserver.VoiceFamily.VARIANT: variant,
                    }
                )
            )
        return out

    def get_voice_families_for_language(
        self,
        language: str,
        dialect: str = "",
        variant: str | None = None,
        maximum: int | None = None,
    ) -> list[tuple[str, str, str | None]]:
        if not language:
            return []
        self._activate()
        lang = f"{language}-{dialect}" if dialect else language
        voices = self._conn.list_voices_for_lang(lang)
        if maximum is not None:
            voices = voices[:maximum]
        return list(voices)

    def get_voice_family(self) -> VoiceFamily:
        return speechserver.VoiceFamily(
            {
                speechserver.VoiceFamily.NAME: self._conn._current_voice or "",  # noqa: SLF001
                speechserver.VoiceFamily.LANG: (self._conn._current_lang or "").partition("-")[0],  # noqa: SLF001
                speechserver.VoiceFamily.DIALECT: (self._conn._current_lang or "").partition("-")[2],  # noqa: SLF001
                speechserver.VoiceFamily.VARIANT: None,
            }
        )

    def set_voice_family(self, family: VoiceFamily) -> None:
        if not family:
            return
        self._activate()
        # Re-use apply() with a synthetic acss carrying just FAMILY.
        self._conn.apply(self._default_voice, {ACSS.FAMILY: dict(family)})

    # ---------------- output module (synth picker) ----------------

    def list_output_modules(self) -> tuple[str, ...]:
        return self._conn.available_modules()

    def get_output_module(self) -> str:
        return self._conn._active_module or ""  # noqa: SLF001

    def set_output_module(self, module_id: str) -> None:
        self._conn.select_module(module_id)

    # ---------------- defaults / hotkeys ----------------

    def set_default_voice(self, default_voice: dict[str, Any]) -> None:
        self._default_voice = dict(default_voice) if default_voice else {}

    # Hotkey nudges go through _default_voice (ACSS units 0..99 / 0..9) so
    # the next apply() sees the new value instead of re-asserting the old
    # stored default and undoing the change. apply() handles the unit map.

    def _bump(self, key: Any, step: float, hi: float, lo: float = 0.0) -> None:
        cur = self._default_voice.get(key, (hi + lo) / 2)
        new = max(lo, min(hi, cur + step))
        self._default_voice[key] = new
        self._conn.apply(self._default_voice, None)

    def increase_speech_rate(self, step: int = 5) -> None:
        self._bump(ACSS.RATE, step, 99)

    def decrease_speech_rate(self, step: int = 5) -> None:
        self._bump(ACSS.RATE, -step, 99)

    def increase_speech_pitch(self, step: float = 0.5) -> None:
        self._bump(ACSS.AVERAGE_PITCH, step, 9)

    def decrease_speech_pitch(self, step: float = 0.5) -> None:
        self._bump(ACSS.AVERAGE_PITCH, -step, 9)

    def increase_speech_volume(self, step: float = 0.5) -> None:
        self._bump(ACSS.GAIN, step, 9)

    def decrease_speech_volume(self, step: float = 0.5) -> None:
        self._bump(ACSS.GAIN, -step, 9)

    # ---------------- punctuation / capitalization ----------------

    def update_punctuation_level(self, level: PunctuationStyle) -> None:
        self._conn.set_punctuation(level)

    def update_capitalization_style(self, style: str) -> None:
        sd = "icon" if style == CapitalizationStyle.ICON.value else "none"
        self._conn.set_cap_let_recogn(sd)

    # ---------------- caches (no-op — connection is authoritative) ----------------

    def clear_voice_families_cache(self) -> None:
        pass

    def clear_cached_voice_properties(self) -> None:
        self._conn._current_voice = None  # noqa: SLF001
        self._conn._current_lang = None  # noqa: SLF001
        self._conn._current_rate = None  # noqa: SLF001
        self._conn._current_pitch = None  # noqa: SLF001
        self._conn._current_volume = None  # noqa: SLF001

    # ---------------- misc ----------------

    def get_info(self) -> list[str]:
        name = self._SERVER_NAMES.get(self._id, self._id)
        return [name, self._id]

    def stop(self) -> None:
        self._conn.cancel()

    def shutdown(self) -> None:
        SpeechServer._active_servers.pop(self._id, None)

    def reset(self) -> None:
        self._conn.reset()
