#!/usr/bin/env python3
"""Probe stock speech-dispatcher 0.12.0 SSIP BLOCK/preemption behaviour.

This is a reusable, stdlib-only probe for ADR-0009 Q4 and the BLOCK gating
table. It starts a private speech-dispatcher instance with:

  - its own config dir and log dir under the project temp root
    (<repo>/tmp/voicego-test by default, or TEST_TMP_ROOT),
  - its own UNIX socket, pid file and XDG_RUNTIME_DIR/HOME/TMPDIR,
  - the sd_dummy output module and the ALSA software "null" PCM device
    (no hardware, no PulseAudio/PipeWire/session bus; "null" consumes PCM
    without touching the owner's audio stack).

It never connects to or signals the live speech-dispatcher socket/service,
and it terminates only its own process group (start_new_session=True).

Usage:
  scripts/probe_speechd_q4.py [--keep] [--json-out FILE] [--tmp-root DIR]
                              [--speechd PATH] [--log-level N] [--strict]

Exit codes: 0 = probe ran (or cleanly skipped because stock speech-dispatcher
or sd_dummy is absent), 1 = an internal probe failure, 2 = setup error.
With --strict a missing prerequisite exits 3 instead of skipping.
"""

import argparse
import json
import os
import queue
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import vg_tmp  # noqa: E402

vg_tmp.configure()
DEFAULT_TMP_ROOT = os.path.join(str(vg_tmp.tmp_root()), "voicego-test")
MODULE_DIR = "/usr/lib/speech-dispatcher-modules"
DUMMY_BIN = os.path.join(MODULE_DIR, "sd_dummy")


def log(msg=""):
    print(msg, flush=True)


def summary_reply(r):
    if r is None:
        return None
    return {
        "code": r.code,
        "msg": r.msg,
        "data": r.data,
        "raw": r.raw,
    }


def short_reply(r):
    if r is None:
        return "<timeout>"
    extra = ""
    if r.data:
        extra = " data=" + ",".join(r.data)
    return "%d %s%s" % (r.code, r.msg, extra)


class Reply:
    def __init__(self, code, msg, data, raw, ts):
        self.code = code
        self.msg = msg
        self.data = data
        self.raw = raw
        self.ts = ts


class Event:
    def __init__(self, code, msg, data, raw, ts):
        self.code = code
        self.msg = msg
        self.data = data
        self.raw = raw
        self.ts = ts
        # Stock speech-dispatcher TTS events are three lines:
        #   NNN-<message id>
        #   NNN-<client id>
        #   NNN BEGIN|END|CANCELED|PAUSED|RESUMED
        # User-event notifications use a different shape; keep the raw lines
        # and expose the first NNN-<id> token when present.
        self.msg_id = None
        self.client_id = None
        if len(data) >= 1:
            self.msg_id = self._id_from_line(data[0], code)
        if len(data) >= 2:
            self.client_id = self._id_from_line(data[1], code)

    @staticmethod
    def _id_from_line(line, code):
        try:
            head = line.split(" ", 1)[0]
            prefix = "%03d-" % code
            if head.startswith(prefix):
                tok = head[len(prefix):]
                if tok.isdigit():
                    return int(tok)
        except Exception:
            pass
        return None

    def short(self):
        parts = ["%d %s" % (self.code, self.msg)]
        if self.msg_id is not None:
            parts.append("msg=%s" % self.msg_id)
        if self.client_id is not None:
            parts.append("client=%s" % self.client_id)
        return " ".join(parts)

    def as_dict(self):
        return {
            "code": self.code,
            "msg": self.msg,
            "msg_id": self.msg_id,
            "client_id": self.client_id,
            "raw": self.raw,
        }


class SSIPClient:
    def __init__(self, sock_path, label):
        self.label = label
        self.sock_path = sock_path
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(5.0)
        self.sock.connect(sock_path)
        self.buf = b""
        self.replies = queue.Queue()
        self.events = []
        self._lock = threading.Lock()
        self._cond = threading.Condition(self._lock)
        self._stop = False
        self._thread = threading.Thread(target=self._reader, daemon=True)
        self._thread.start()
        self.client_id = None
        self.name = None

    def _read_block(self):
        lines = []
        while True:
            while b"\r\n" not in self.buf:
                chunk = self.sock.recv(4096)
                if not chunk:
                    return None
                self.buf += chunk
            line, self.buf = self.buf.split(b"\r\n", 1)
            text = line.decode("utf-8", "replace")
            lines.append(text)
            if len(text) >= 4 and text[3] == " ":
                return lines

    def _reader(self):
        try:
            while not self._stop:
                lines = self._read_block()
                if lines is None:
                    return
                final = lines[-1]
                code = int(final[:3])
                msg = final[4:]
                data = lines[:-1]
                ts = time.monotonic()
                if 700 <= code < 800:
                    ev = Event(code, msg, data, lines, ts)
                    with self._cond:
                        self.events.append(ev)
                        self._cond.notify_all()
                else:
                    self.replies.put(Reply(code, msg, data, lines, ts))
        except Exception:
            return

    def cmd(self, line, timeout=3.0):
        self.sock.sendall(line.encode("utf-8") + b"\r\n")
        try:
            return self.replies.get(timeout=timeout)
        except queue.Empty:
            return None

    def speak(self, text):
        self.sock.sendall(b"SPEAK\r\n" + text.encode("utf-8") + b"\r\n.\r\n")
        replies = []
        deadline = time.monotonic() + 4.0
        while time.monotonic() < deadline:
            try:
                r = self.replies.get(timeout=0.2)
            except queue.Empty:
                if replies and any(x.code == 225 for x in replies):
                    break
                continue
            replies.append(r)
            if r.code != 230 or len(replies) > 1:
                break
        msg_id = None
        for r in replies:
            if r.code == 225:
                for d in r.data:
                    if d.startswith("225-"):
                        tok = d[4:]
                        if tok.isdigit():
                            msg_id = int(tok)
        return replies, msg_id

    def mark(self):
        with self._lock:
            return len(self.events)

    def events_since(self, mark):
        with self._lock:
            return list(self.events[mark:])

    def wait_event(self, pred, mark=0, timeout=4.0):
        deadline = time.monotonic() + timeout
        with self._cond:
            while True:
                for ev in self.events[mark:]:
                    if pred(ev):
                        return ev
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    return None
                self._cond.wait(remaining)

    def wait_event_name(self, name, msg_id=None, mark=0, timeout=4.0):
        def pred(ev):
            if ev.msg != name:
                return False
            if msg_id is not None and ev.msg_id != msg_id:
                return False
            return True
        return self.wait_event(pred, mark=mark, timeout=timeout)

    def close(self):
        self._stop = True
        try:
            self.sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        try:
            self.sock.close()
        except OSError:
            pass


class Probe:
    def __init__(self, args):
        self.args = args
        self.dir = None
        self.proc = None
        self.sock_path = None
        self.log_dir = None
        self.results = {}
        self._client_seq = 0

    # -- lifecycle -------------------------------------------------------
    def check_prereqs(self):
        speechd = self.args.speechd
        if not speechd:
            speechd = shutil.which("speech-dispatcher")
        if not speechd or not os.path.isfile(speechd):
            msg = ("SKIP: stock speech-dispatcher not found on PATH; Q4 probe needs "
                   "speech-dispatcher + sd_dummy")
            if self.args.strict:
                log(msg)
                return 3, None
            log(msg)
            return 0, None
        if not os.path.isfile(DUMMY_BIN):
            msg = "SKIP: sd_dummy module missing at %s" % DUMMY_BIN
            if self.args.strict:
                log(msg)
                return 3, None
            log(msg)
            return 0, None
        return None, speechd

    def start(self, speechd_bin):
        tmp_root = self.args.tmp_root
        if not os.path.isdir(tmp_root):
            os.makedirs(tmp_root, mode=0o700, exist_ok=True)
        self.dir = tempfile.mkdtemp(prefix="speechd-q4-", dir=tmp_root)
        os.chmod(self.dir, 0o700)
        cfg = os.path.join(self.dir, "config")
        mods = os.path.join(cfg, "modules")
        self.log_dir = os.path.join(self.dir, "log")
        run = os.path.join(self.dir, "run")
        for d in (mods, self.log_dir, run):
            os.makedirs(d, mode=0o700, exist_ok=True)
        self.sock_path = os.path.join(run, "speechd.sock")
        pid_path = os.path.join(run, "speechd.pid")

        conf = (
            "LogLevel %d\n"
            'LogDir "%s"\n'
            'DefaultLanguage "en"\n'
            "DefaultModule dummy\n"
            "DisableAutoSpawn\n"
            'AudioOutputMethod "alsa"\n'
            'AudioALSADevice "null"\n'
            'AddModule "dummy" "sd_dummy" "dummy.conf" "dummy.log"\n'
        ) % (self.args.log_level, self.log_dir)
        with open(os.path.join(cfg, "speechd.conf"), "w") as f:
            f.write(conf)
        with open(os.path.join(mods, "dummy.conf"), "w") as f:
            f.write("")

        env = {
            "PATH": "/usr/bin:/bin",
            "HOME": self.dir,
            "XDG_RUNTIME_DIR": run,
            "XDG_CONFIG_HOME": os.path.join(self.dir, ".config"),
            "TMPDIR": self.dir,
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
        }
        args = [
            speechd_bin, "-s", "-c", "unix_socket", "-S", self.sock_path,
            "-C", cfg, "-m", MODULE_DIR, "-P", pid_path,
            "-l", str(self.args.log_level), "-L", self.log_dir, "-t", "0",
        ]
        self.stdout_path = os.path.join(run, "stdout.log")
        self.stderr_path = os.path.join(run, "stderr.log")
        out = open(self.stdout_path, "wb")
        err = open(self.stderr_path, "wb")
        self.proc = subprocess.Popen(
            args, env=env, stdout=out, stderr=err, stdin=subprocess.DEVNULL,
            start_new_session=True,
        )
        out.close()
        err.close()

        deadline = time.monotonic() + 10.0
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError("speech-dispatcher exited early rc=%s" % self.proc.returncode)
            if os.path.exists(self.sock_path):
                # Also require the startup log line so the socket is accepting.
                if os.path.exists(os.path.join(self.log_dir, "speech-dispatcher.log")):
                    time.sleep(0.15)
                    return
            time.sleep(0.05)
        raise RuntimeError("timed out waiting for private speechd socket %s" % self.sock_path)

    def stop(self):
        if self.proc is not None:
            try:
                os.killpg(self.proc.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            try:
                self.proc.wait(timeout=3.0)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(self.proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                try:
                    self.proc.wait(timeout=2.0)
                except subprocess.TimeoutExpired:
                    pass
            self.proc = None
        if self.dir and not self.args.keep:
            shutil.rmtree(self.dir, ignore_errors=True)

    # -- client helpers --------------------------------------------------
    def new_client(self, label, subscribe=True):
        self._client_seq += 1
        c = SSIPClient(self.sock_path, label)
        name = "probe:q4:%s%d" % (label.replace(" ", "_"), self._client_seq)
        r = c.cmd("SET self CLIENT_NAME " + name)
        if r is None or r.code != 208:
            c.close()
            raise RuntimeError("client_name %r failed: %s" % (name, short_reply(r)))
        c.name = name
        r = c.cmd("HISTORY GET CLIENT_ID")
        if r is not None and r.code == 245 and r.data:
            head = r.data[0].split(" ", 1)[0]
            if head.startswith("245-") and head[4:].isdigit():
                c.client_id = int(head[4:])
        if subscribe:
            r = c.cmd("SET self NOTIFICATION all on")
            if r is None or r.code != 220:
                c.close()
                raise RuntimeError("notification subscribe failed: %s" % short_reply(r))
        return c

    def cleanup_client(self, c):
        """Stop only this client's own messages (never server-wide)."""
        for _ in range(3):
            r = c.cmd("BLOCK END")
            # 261 inside, 331 outside; ignore either.
            _ = r
            r = c.cmd("STOP self")
            time.sleep(0.12)
            # Drain any cancellation/next-begin events that arrived.
            if r is None:
                break
        c.close()

    def rec(self, scenario, client, line, reply):
        scenario.append({
            "client": client.label,
            "cmd": line,
            "reply": summary_reply(reply),
        })
        log("    %-14s %-42s -> %s" % (client.label, line, short_reply(reply)))
        return reply

    def do_cmd(self, scenario, client, line):
        r = client.cmd(line)
        return self.rec(scenario, client, line, r)

    def do_speak(self, scenario, client, text):
        replies, msg_id = client.speak(text)
        entry = {
            "client": client.label,
            "cmd": "SPEAK %r" % text,
            "replies": [summary_reply(r) for r in replies],
            "msg_id": msg_id,
        }
        scenario.append(entry)
        log("    %-14s %-42s -> %s" % (
            client.label, "SPEAK %r" % text,
            ", ".join(short_reply(r) for r in replies) + " id=%s" % msg_id,
        ))
        return msg_id

    def note_events(self, scenario, label, clients, mark_map, settle=0.25):
        if settle:
            time.sleep(settle)
        entry = {"event_group": label, "events": {}}
        parts = []
        for c in clients:
            evs = c.events_since(mark_map[c])
            entry["events"][c.label] = [e.as_dict() for e in evs]
            if evs:
                parts.append("%s:[%s]" % (c.label, ", ".join(e.short() for e in evs)))
        entry["summary"] = "; ".join(parts) if parts else "(none)"
        scenario.append(entry)
        log("    events[%s]: %s" % (label, entry["summary"]))
        return entry

    def marks(self, clients):
        return {c: c.mark() for c in clients}

    def wait_begin(self, scenario, client, msg_id, label, timeout=4.0):
        ev = client.wait_event_name("BEGIN", msg_id=msg_id, timeout=timeout)
        if ev is None:
            log("    WARN: no BEGIN event for msg %s on %s (events=%s)" % (
                msg_id, client.label,
                [e.short() for e in client.events_since(0)][-8:]))
        return ev

    def speak_watch(self, scenario, client, text, label, wait_begin=True,
                    settle=0.3, timeout=4.0):
        """SPEAK with the event mark taken before sending.

        Stock speech-dispatcher can emit 701/703 events for a message before
        replying 225 to that same SPEAK; marking afterwards loses them.
        """
        mark = client.mark()
        msg_id = self.do_speak(scenario, client, text)
        if wait_begin:
            self.wait_begin(scenario, client, msg_id, label, timeout=timeout)
        self.note_events(scenario, label, [client], {client: mark}, settle=settle)
        return msg_id

    def cmd_watch(self, scenario, client, line, label, settle=0.3, clients=None):
        watched = clients if clients is not None else [client]
        marks = self.marks(watched)
        r = self.do_cmd(scenario, client, line)
        self.note_events(scenario, label, watched, marks, settle=settle)
        return r

    # -- scenarios -------------------------------------------------------
    def scenario_gating(self):
        log("\n=== S0: BLOCK state and in-block gating (stock speech-dispatcher) ===")
        sc = []
        c = self.new_client("gating")
        co = self.new_client("outside")
        try:
            # Outside baselines for SET parameters and verbs.
            log("  -- outside baseline (fresh client)")
            outside_cmds = [
                "SET self LANGUAGE en",
                "SET self VOICE dummy",
                "SET self SYNTHESIS_VOICE dummy",
                "SET self VOICE_TYPE male1",
                "SET self RATE 50",
                "SET self PITCH 50",
                "SET self VOLUME 50",
                "SET self PITCH_RANGE 50",
                "SET self PUNCTUATION none",
                "SET self CAP_LET_RECOGN on",
                "SET self SSML_MODE on",
                "SET self NOTIFICATION all on",
                "SET self PAUSE_CONTEXT 10",
            ]
            for cmd in outside_cmds:
                self.do_cmd(sc, co, cmd)
            self.do_cmd(sc, co, "SET self PRIORITY text")
            self.do_cmd(sc, co, "SET self CLIENT_NAME probe:q4:outside2")
            self.do_cmd(sc, co, "SET self OUTPUT_MODULE dummy")
            self.do_cmd(sc, co, "SET self SPELLING on")
            self.do_cmd(sc, co, "HELP")
            self.do_cmd(sc, co, "GET OUTPUT_MODULE")
            self.do_cmd(sc, co, "LIST OUTPUT_MODULES")
            self.do_cmd(sc, co, "FROBNICATE")
            self.do_cmd(sc, co, "SET self FROBNICATE x")

            log("  -- BLOCK state machine")
            self.do_cmd(sc, c, "BLOCK")
            self.do_cmd(sc, c, "BLOCK FROBNICATE")
            self.do_cmd(sc, c, "BLOCK BEGIN")
            self.do_cmd(sc, c, "BLOCK BEGIN")
            mark = self.marks([c, co])

            log("  -- in-block gating: disallowed top-level verbs")
            for cmd in [
                "HISTORY GET CLIENT_ID",
                "STOP self",
                "STOP",
                "STOP nonsense",
                "CANCEL self",
                "CANCEL all",
                "PAUSE self",
                "PAUSE",
                "RESUME self",
                "LIST OUTPUT_MODULES",
                "LIST",
                "GET OUTPUT_MODULE",
                "GET",
                "HELP",
            ]:
                self.do_cmd(sc, c, cmd)

            log("  -- in-block gating: SET params (gated vs allowed)")
            for cmd in [
                "SET self PRIORITY text",
                "SET self PRIORITY bogus",
                "SET self PRIORITY",
                "SET all PRIORITY text",
                "SET self CLIENT_NAME probe:q4:bad",
                "SET self OUTPUT_MODULE dummy",
                "SET self SPELLING on",
                "SET self FROBNICATE x",
                "SET self LANGUAGE en",
                "SET self VOICE dummy",
                "SET self SYNTHESIS_VOICE dummy",
                "SET self VOICE_TYPE male1",
                "SET self RATE 50",
                "SET self PITCH 50",
                "SET self VOLUME 50",
                "SET self PITCH_RANGE 50",
                "SET self PUNCTUATION none",
                "SET self CAP_LET_RECOGN on",
                "SET self SSML_MODE on",
                "SET self NOTIFICATION all on",
                "SET self PAUSE_CONTEXT 10",
            ]:
                self.do_cmd(sc, c, cmd)
            self.do_cmd(sc, c, "FROBNICATE")
            self.do_cmd(sc, c, "SET self FROBNICATE x")
            self.note_events(sc, "gating: no messages should be emitted", [c, co], mark)

            log("  -- second connection is independent (own block state)")
            self.do_cmd(sc, co, "BLOCK BEGIN")
            self.do_cmd(sc, co, "HISTORY GET CLIENT_ID")
            self.do_cmd(sc, co, "BLOCK END")
            self.do_cmd(sc, c, "BLOCK END")
            self.do_cmd(sc, c, "BLOCK END")
            self.do_cmd(sc, c, "SET self PRIORITY text")

            log("  -- QUIT/BYE inside block (disposable clients)")
            for word in ("QUIT", "BYE"):
                q = self.new_client("quit" + word.lower())
                self.do_cmd(sc, q, "BLOCK BEGIN")
                self.do_cmd(sc, q, word)
                q.close()
        finally:
            self.cleanup_client(c)
            self.cleanup_client(co)
        self.results["S0_gating"] = sc

    def scenario_standalone(self):
        log("\n=== S1: standalone TEXT/NOTIFICATION equal-priority preemption (Q4) ===")
        sc = []

        log("  -- stock default priority (no SET PRIORITY): same-priority MESSAGE queues")
        c = self.new_client("s1def")
        try:
            self.speak_watch(sc, c, "default priority one", "d1 BEGIN")
            self.speak_watch(sc, c, "default priority two", "d2 arrival while d1 active",
                             wait_begin=False, settle=0.35)
            self.cmd_watch(sc, c, "STOP self", "STOP self (d1 canceled, d2 begins)", settle=0.4)
        finally:
            self.cleanup_client(c)

        log("  -- active standalone TEXT replaced by newer standalone TEXT")
        c = self.new_client("s1a")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.speak_watch(sc, c, "standalone text one", "m1 BEGIN")
            self.speak_watch(sc, c, "standalone text two", "m2 arrival while m1 active")
            self.speak_watch(sc, c, "standalone text three", "m3 arrival while m2 active")
        finally:
            self.cleanup_client(c)

        log("  -- pending standalone TEXT evicted behind a higher MESSAGE")
        c = self.new_client("s1b")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "active message", "q1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.speak_watch(sc, c, "pending text one", "t1 queued behind MESSAGE",
                             wait_begin=False, settle=0.25)
            self.speak_watch(sc, c, "pending text two", "t2 arrival (t1 pending)",
                             wait_begin=False, settle=0.35)
            self.cmd_watch(sc, c, "STOP self", "after STOP (q1 canceled, t2 begins)", settle=0.4)
        finally:
            self.cleanup_client(c)

        log("  -- NOTIFICATION behind higher MESSAGE is canceled immediately; new TEXT then queues")
        c = self.new_client("s1c")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "active message", "q1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY notification")
            self.speak_watch(sc, c, "pending notification", "n1 queued behind MESSAGE",
                             wait_begin=False, settle=0.35)
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.speak_watch(sc, c, "new text", "t1 arrival after n1", wait_begin=False, settle=0.3)
            self.cmd_watch(sc, c, "STOP self", "STOP self (q1 canceled, t1 begins)", settle=0.4)
        finally:
            self.cleanup_client(c)

        log("  -- new standalone IMPORTANT vs active MESSAGE and pending TEXT")
        c = self.new_client("s1d")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "active message", "q1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.speak_watch(sc, c, "pending text", "t1 pending", wait_begin=False, settle=0.25)
            self.do_cmd(sc, c, "SET self PRIORITY important")
            self.speak_watch(sc, c, "new important", "i1 arrival (q1 active, t1 pending)",
                             settle=0.35)
            self.cmd_watch(sc, c, "STOP self", "STOP self (i1 canceled, t1 begins?)", settle=0.4)
        finally:
            self.cleanup_client(c)

        log("  -- standalone NOTIFICATION self-preemption")
        c = self.new_client("s2a")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY notification")
            self.speak_watch(sc, c, "notification one", "n1 BEGIN")
            self.speak_watch(sc, c, "notification two", "n2 arrival while n1 active")
        finally:
            self.cleanup_client(c)

        log("  -- active NOTIFICATION vs new TEXT and new MESSAGE")
        c = self.new_client("s2b")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY notification")
            self.speak_watch(sc, c, "notification active", "n1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.speak_watch(sc, c, "text over notification", "t1 arrival while n1 active",
                             wait_begin=False, settle=0.4)
            self.cmd_watch(sc, c, "STOP self", "STOP self after t1", settle=0.4)
        finally:
            self.cleanup_client(c)

        c = self.new_client("s2c")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY notification")
            self.speak_watch(sc, c, "notification active", "n1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "message over notification", "m1 arrival while n1 active",
                             wait_begin=False, settle=0.4)
        finally:
            self.cleanup_client(c)

        c = self.new_client("s2d")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "active message", "q1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY notification")
            self.speak_watch(sc, c, "queued notification one", "n1 arrival while MESSAGE active",
                             wait_begin=False, settle=0.35)
            self.speak_watch(sc, c, "queued notification two", "n2 arrival while MESSAGE active",
                             wait_begin=False, settle=0.35)
            self.cmd_watch(sc, c, "STOP self", "STOP self after notifications", settle=0.4)
        finally:
            self.cleanup_client(c)

        log("  -- MESSAGE does not self-preempt; IMPORTANT cancels active only")
        c = self.new_client("s3a")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "message one", "m1 BEGIN")
            self.speak_watch(sc, c, "message two", "m2 arrival while m1 active",
                             wait_begin=False, settle=0.35)
            self.do_cmd(sc, c, "SET self PRIORITY important")
            self.speak_watch(sc, c, "important one", "i1 arrival (m1 active, m2 pending)",
                             settle=0.35)
        finally:
            self.cleanup_client(c)

        self.results["S1_standalone_preemption"] = sc

    def scenario_block(self):
        log("\n=== S2: BLOCK grouping and group-aware preemption ===")
        sc = []

        log("  -- same block: members do not evict each other; standalone evicts block")
        a = None
        b = None
        try:
            a = self.new_client("blkA")
            self.do_cmd(sc, a, "SET self PRIORITY text")
            self.do_cmd(sc, a, "BLOCK BEGIN")
            self.speak_watch(sc, a, "block A one", "a1 BEGIN")
            self.speak_watch(sc, a, "block A two", "a2 arrival same block",
                             wait_begin=False, settle=0.25)
            self.speak_watch(sc, a, "block A three", "a3 arrival same block",
                             wait_begin=False, settle=0.25)

            b = self.new_client("stdB")
            self.do_cmd(sc, b, "SET self PRIORITY text")
            marka = self.marks([a])
            markb = self.marks([b])
            self.do_speak(sc, b, "standalone text")
            self.note_events(sc, "standalone s1 arrives while block has active+pending", [a, b],
                             {a: marka[a], b: markb[b]}, settle=0.4)
        finally:
            if a:
                self.cleanup_client(a)
            if b:
                self.cleanup_client(b)

        log("  -- block member arrives while standalone TEXT is active")
        b = None
        a = None
        try:
            b = self.new_client("stdC")
            self.do_cmd(sc, b, "SET self PRIORITY text")
            self.speak_watch(sc, b, "standalone active", "t1 BEGIN")
            a = self.new_client("blkD")
            self.do_cmd(sc, a, "SET self PRIORITY text")
            self.do_cmd(sc, a, "BLOCK BEGIN")
            marka = self.marks([a])
            markb = self.marks([b])
            self.do_speak(sc, a, "block member")
            self.note_events(sc, "block member b1 arrives while standalone t1 active", [a, b],
                             {a: marka[a], b: markb[b]}, settle=0.4)
        finally:
            if a:
                self.cleanup_client(a)
            if b:
                self.cleanup_client(b)

        log("  -- second block: active different-gid canceled; pending different-gid fate")
        a = None
        b = None
        try:
            a = self.new_client("blkE")
            self.do_cmd(sc, a, "SET self PRIORITY text")
            self.do_cmd(sc, a, "BLOCK BEGIN")
            self.speak_watch(sc, a, "block E one", "a1 BEGIN")
            self.speak_watch(sc, a, "block E two", "a2 pending same block",
                             wait_begin=False, settle=0.25)
            b = self.new_client("blkF")
            self.do_cmd(sc, b, "SET self PRIORITY text")
            self.do_cmd(sc, b, "BLOCK BEGIN")
            marka = self.marks([a])
            markb = self.marks([b])
            self.do_speak(sc, b, "block F one")
            self.note_events(sc, "block F b1 arrives while block E active+pending", [a, b],
                             {a: marka[a], b: markb[b]}, settle=0.45)
            marka = self.marks([a])
            markb = self.marks([b])
            self.do_cmd(sc, b, "BLOCK END")
            self.do_cmd(sc, b, "STOP self")
            self.note_events(sc, "after block F b1 stopped: does block E pending a2 resume?", [a, b],
                             {a: marka[a], b: markb[b]}, settle=0.5)
            marka = self.marks([a])
            self.do_cmd(sc, a, "BLOCK END")
            self.do_cmd(sc, a, "STOP self")
            self.note_events(sc, "after block E stack stopped", [a, b],
                             {a: marka[a], b: b.mark()}, settle=0.4)
        finally:
            if a:
                self.cleanup_client(a)
            if b:
                self.cleanup_client(b)

        log("  -- active MESSAGE + pending standalone TEXT; new block member; then stop MESSAGE")
        c = None
        d = None
        try:
            c = self.new_client("stdMsg")
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "active message", "q1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.speak_watch(sc, c, "pending standalone text", "t1 pending",
                             wait_begin=False, settle=0.25)
            d = self.new_client("blkG")
            self.do_cmd(sc, d, "SET self PRIORITY text")
            self.do_cmd(sc, d, "BLOCK BEGIN")
            markc = self.marks([c])
            markd = self.marks([d])
            self.do_speak(sc, d, "block member")
            self.note_events(sc, "block member arrives while MESSAGE active + standalone TEXT pending",
                             [c, d], {c: markc[c], d: markd[d]}, settle=0.4)
            markc = self.marks([c])
            markd = self.marks([d])
            self.do_cmd(sc, c, "STOP self")
            self.note_events(sc, "STOP active MESSAGE: which pending message begins?",
                             [c, d], {c: markc[c], d: markd[d]}, settle=0.5)
            markc = self.marks([c])
            markd = self.marks([d])
            self.do_cmd(sc, d, "BLOCK END")
            self.do_cmd(sc, d, "STOP self")
            self.note_events(sc, "STOP active block member: does standalone t1 resume?",
                             [c, d], {c: markc[c], d: markd[d]}, settle=0.5)
        finally:
            if c:
                self.cleanup_client(c)
            if d:
                self.cleanup_client(d)

        log("  -- higher-priority MESSAGE and IMPORTANT vs active block")
        for prio, label in (("message", "blkH"), ("important", "blkI")):
            a = None
            b = None
            try:
                a = self.new_client(label)
                self.do_cmd(sc, a, "SET self PRIORITY text")
                self.do_cmd(sc, a, "BLOCK BEGIN")
                self.speak_watch(sc, a, "block active", "a1 BEGIN")
                self.speak_watch(sc, a, "block pending", "a2 pending",
                                 wait_begin=False, settle=0.25)
                b = self.new_client(label + "hi")
                self.do_cmd(sc, b, "SET self PRIORITY " + prio)
                marka = self.marks([a])
                markb = self.marks([b])
                self.do_speak(sc, b, prio + " message")
                self.note_events(sc, "%s arrives while block has active+pending" % prio, [a, b],
                                 {a: marka[a], b: markb[b]}, settle=0.4)
                if prio == "important":
                    marka = self.marks([a])
                    markb = self.marks([b])
                    self.do_cmd(sc, b, "STOP self")
                    self.note_events(sc, "STOP IMPORTANT: does block pending a2 resume?",
                                     [a, b], {a: marka[a], b: markb[b]}, settle=0.5)
            finally:
                if a:
                    self.cleanup_client(a)
                if b:
                    self.cleanup_client(b)

        log("  -- lower-priority NOTIFICATION vs active block")
        a = None
        b = None
        try:
            a = self.new_client("blkJ")
            self.do_cmd(sc, a, "SET self PRIORITY text")
            self.do_cmd(sc, a, "BLOCK BEGIN")
            self.speak_watch(sc, a, "block active", "a1 BEGIN")
            b = self.new_client("notifB")
            self.do_cmd(sc, b, "SET self PRIORITY notification")
            marka = self.marks([a])
            markb = self.marks([b])
            self.do_speak(sc, b, "notification one")
            self.note_events(sc, "n1 arrives while block TEXT active", [a, b],
                             {a: marka[a], b: markb[b]}, settle=0.35)
            marka = self.marks([a])
            markb = self.marks([b])
            self.do_speak(sc, b, "notification two")
            self.note_events(sc, "n2 arrives while block TEXT active", [a, b],
                             {a: marka[a], b: markb[b]}, settle=0.35)
        finally:
            if a:
                self.cleanup_client(a)
            if b:
                self.cleanup_client(b)

        log("  -- per-connection block state; SET PRIORITY gated")
        c = None
        d = None
        try:
            c = self.new_client("blkM")
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.do_cmd(sc, c, "BLOCK BEGIN")
            self.speak_watch(sc, c, "block member", "m1 BEGIN")
            self.do_cmd(sc, c, "SET self PRIORITY message")
            d = self.new_client("blkN")
            self.do_cmd(sc, d, "BLOCK BEGIN")
            self.do_cmd(sc, d, "HISTORY GET CLIENT_ID")
            markc = self.marks([c])
            markd = self.marks([d])
            self.do_speak(sc, d, "other block active")
            self.note_events(sc, "second block member replaces first block active", [c, d],
                             {c: markc[c], d: markd[d]}, settle=0.4)
        finally:
            if c:
                self.cleanup_client(c)
            if d:
                self.cleanup_client(d)

        self.results["S2_block_grouping"] = sc

    def scenario_controls(self):
        log("\n=== S3: STOP/CANCEL/PAUSE/RESUME, BLOCK END retention, events ===")
        sc = []

        log("  -- outside block PAUSE/RESUME/STOP/CANCEL event shapes")
        c = self.new_client("ctlA")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY message")
            self.speak_watch(sc, c, "control one", "m1 BEGIN")
            self.speak_watch(sc, c, "control two", "m2 pending",
                             wait_begin=False, settle=0.25)
            self.cmd_watch(sc, c, "PAUSE self", "after PAUSE self (m1 active, m2 pending)",
                           settle=0.35)
            self.cmd_watch(sc, c, "RESUME self", "after RESUME self", settle=0.35)
            self.cmd_watch(sc, c, "CANCEL self", "after CANCEL self (m1 active, m2 pending)",
                           settle=0.4)
            self.cmd_watch(sc, c, "PAUSE self", "after PAUSE self (m2 active?)", settle=0.35)
            self.cmd_watch(sc, c, "RESUME self", "after RESUME self", settle=0.35)
            self.cmd_watch(sc, c, "STOP self", "after STOP self", settle=0.45)
            self.cmd_watch(sc, c, "STOP self", "second STOP self", settle=0.4)
            self.cmd_watch(sc, c, "CANCEL self", "CANCEL self on empty queue", settle=0.3)
            self.cmd_watch(sc, c, "PAUSE self", "PAUSE self on empty queue", settle=0.3)
            self.cmd_watch(sc, c, "RESUME self", "RESUME self on empty queue", settle=0.3)
        finally:
            self.cleanup_client(c)

        log("  -- inside block: controls rejected (332), active+pending untouched; BLOCK END does not cancel")
        c = self.new_client("ctlB")
        try:
            self.do_cmd(sc, c, "SET self PRIORITY text")
            self.do_cmd(sc, c, "BLOCK BEGIN")
            self.speak_watch(sc, c, "block active", "a1 BEGIN")
            self.speak_watch(sc, c, "block pending", "a2 pending",
                             wait_begin=False, settle=0.25)
            mark = self.marks([c])
            for cmd in ["STOP self", "CANCEL self", "PAUSE self", "RESUME self",
                        "STOP all", "CANCEL all"]:
                self.do_cmd(sc, c, cmd)
            self.note_events(sc, "all in-block controls rejected; a1 still active", [c], mark, settle=0.35)
            self.cmd_watch(sc, c, "BLOCK END",
                           "after BLOCK END (a1 still active, pending retained)", settle=0.35)
            self.cmd_watch(sc, c, "STOP self", "after STOP self outside block", settle=0.45)
            self.cmd_watch(sc, c, "STOP self", "second STOP self to clear pending", settle=0.4)
        finally:
            self.cleanup_client(c)

        log("  -- other client's STOP all / CANCEL all while block active")
        for cmd in ("STOP all", "CANCEL all"):
            a = None
            b = None
            try:
                a = self.new_client("ctlC")
                self.do_cmd(sc, a, "SET self PRIORITY text")
                self.do_cmd(sc, a, "BLOCK BEGIN")
                self.speak_watch(sc, a, "block active", "a1 BEGIN")
                self.speak_watch(sc, a, "block pending", "a2 pending",
                                 wait_begin=False, settle=0.25)
                b = self.new_client("ctlmgr")
                marka = self.marks([a])
                markb = self.marks([b])
                self.do_cmd(sc, b, cmd)
                self.note_events(sc, "%r from outside client while block active+pending" % cmd,
                                 [a, b], {a: marka[a], b: markb[b]}, settle=0.5)
            finally:
                if a:
                    self.cleanup_client(a)
                if b:
                    self.cleanup_client(b)

        self.results["S3_controls_events"] = sc

    # -- run -------------------------------------------------------------
    def run(self):
        rc, speechd_bin = self.check_prereqs()
        if rc is not None:
            return rc
        log("stock speech-dispatcher: %s" % speechd_bin)
        log("isolated dir: %s" % self.args.tmp_root)
        try:
            self.start(speechd_bin)
            log("private socket: %s (pid=%d, pgid=%d)" % (
                self.sock_path, self.proc.pid, self.proc.pid))
            self.scenario_gating()
            self.scenario_standalone()
            self.scenario_block()
            self.scenario_controls()
            return 0
        finally:
            self.stop()

    def write_json(self):
        if not self.args.json_out:
            return
        doc = {
            "date": time.strftime("%Y-%m-%d"),
            "speech_dispatcher_version": self.version(),
            "parameters": {
                "config": "DefaultModule dummy, AudioOutputMethod alsa, AudioALSADevice null, DisableAutoSpawn",
                "notifications": "SET self NOTIFICATION all on on every client",
                "tmp_root": self.args.tmp_root,
            },
            "results": self.results,
        }
        with open(self.args.json_out, "w") as f:
            json.dump(doc, f, indent=2, sort_keys=True)
        log("\nwrote %s" % self.args.json_out)

    def version(self):
        speechd = self.args.speechd or shutil.which("speech-dispatcher")
        if not speechd:
            return None
        try:
            out = subprocess.check_output([speechd, "--version"], text=True, stderr=subprocess.STDOUT)
            return out.splitlines()[0].strip()
        except Exception:
            return None


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--tmp-root", default=DEFAULT_TMP_ROOT,
                    help="isolated test root (default: %(default)s)")
    ap.add_argument("--speechd", default=None,
                    help="path to stock speech-dispatcher binary")
    ap.add_argument("--log-level", type=int, default=2,
                    help="speech-dispatcher LogLevel (default: 2)")
    ap.add_argument("--json-out", default=None,
                    help="write structured probe results to this JSON file")
    ap.add_argument("--keep", action="store_true",
                    help="keep the isolated config/log dir after the run")
    ap.add_argument("--strict", action="store_true",
                    help="missing stock speech-dispatcher/sd_dummy is an error (exit 3)")
    args = ap.parse_args()

    probe = Probe(args)
    try:
        rc = probe.run()
    except Exception as e:
        log("PROBE ERROR: %s" % e)
        rc = 1
    else:
        if rc == 0 and probe.results:
            probe.write_json()
    if probe.dir and args.keep:
        log("kept isolated dir: %s" % probe.dir)
    return rc


if __name__ == "__main__":
    sys.exit(main())
