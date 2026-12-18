# Binary SSIP Framing (voicego extension)

**Status:** Phase 3.4. OPTIONAL. Off by default.

This document is the byte-for-byte wire specification of voicego's optional
binary SSIP framing. It matches the implementation in
`internal/ssip/framing.go` exactly.

## Scope and compatibility

Upstream speech-dispatcher's SSIP is a **pure text/CRLF line protocol**: command
lines terminated by `\r\n`, and SPEAK data blocks terminated by a line
containing a single `.` (with SMTP/NNTP-style dot-stuffing). There is no binary
mode anywhere in upstream. Cross-references in the read-only upstream sources:

- `refs/speech-dispatcher/src/server/parse.c` — the CRLF line command parser.
- `refs/speech-dispatcher/src/server/server.c` — the `.`-terminated data-block
  reader and dot-unstuffing.
- `refs/speech-dispatcher/src/api/c/libspeechd.c` — the client side, which only
  ever writes CRLF lines and `.`-terminated data.

Because upstream is text-only, this binary format is a **clean voicego
extension** with **no upstream-compatibility constraint**. The hard requirement
is the reverse: a stock text client (Orca, `spd-say`, libspeechd) MUST keep
getting byte-for-byte text SSIP and MUST NEVER trip into binary mode. Text SSIP
remains the unchanged default; a connection only becomes binary if the client
explicitly opens with the magic prefix below.

A connection is **TEXT or BINARY for its entire lifetime**. The mode is decided
**once**, at session start, by peeking the first bytes, and is never
re-detected mid-stream.

## Magic / stream prefix (binary connections only, once)

A binary connection begins with a 4-byte stream prefix, sent once, before any
frame:

```
0xAA 0x56 0x47 <ver>
```

| Byte | Value | Meaning |
|------|-------|---------|
| 0    | `0xAA` | High-bit guard. A well-formed text SSIP first line can never begin with it: an uppercase ASCII verb (`H`,`S`,`Q`,...), a leading `\r`/`\n`, or a leading space are all `< 0x80`. |
| 1    | `0x56` | `'V'` |
| 2    | `0x47` | `'G'` |
| 3    | `<ver>` | Format version. `0x01` = current. `0x00` = reserved-invalid. |

### Detection (session start, exactly once)

On the FIRST read of a connection the server peeks (does not consume) up to 4
bytes:

- First 3 bytes `== 0xAA 0x56 0x47` → **BINARY**. The 4-byte prefix is
  consumed; the 4th byte selects the version.
  - Version `0x01` → proceed in binary mode for the connection's lifetime.
  - Version `0x00` (reserved) or any unknown/unsupported version → **log and
    close** the connection. The server does NOT misparse a single further byte.
- Anything else → **TEXT**. The buffer is left **byte-for-byte untouched** so
  the existing text reader sees the original stream and text-mode behaviour is
  completely unchanged.

Edge cases (all fall through to the TEXT path so the normal error/timeout
surfaces; never hang):

- Fewer than 3 bytes before EOF/idle-timeout → TEXT (buffer untouched).
- Partial magic (`0xAA`, or `0xAA 0x56`) then EOF → TEXT (buffer untouched).
- `0xAA 0x56 0x47` then EOF before the version byte → treated as a binary
  attempt with an unknown version → log and close (it can never be valid text,
  as it leads with `0xAA`).

## Frame format

After the prefix, every message — in both directions — is a single
length-prefixed frame:

```
uint32 length L (big-endian) | L payload bytes
```

- The 4-byte length is **big-endian** (network byte order).
- The payload is exactly `L` bytes. Readers use `io.ReadFull` for BOTH the
  4-byte header and the `L`-byte payload, so a frame split across TCP segments
  is reassembled (never a single short `Read`).
- There is **no per-frame type byte**. The frame kind (command vs the data
  frame following a `SPEAK <nbytes>`) is inferred from protocol state.
- The payload buffer is allocated **only AFTER** `L` is checked against the
  configured max-frame cap, so a malicious oversize length can never force a
  giant allocation.

### Max frame size / DoS

- Config field: `[ssip.limits].max_frame_size` (bytes).
- Default: **1 MiB** (`1 << 20`).
- Hard ceiling: **16 MiB** (`16 << 20`). A config value above the ceiling is
  rejected at validation. The value must be `> 0`.
- If a frame declares `L > max_frame_size`, the server logs and **closes** the
  connection. A framing desync is unrecoverable — the server does NOT attempt
  to resync.

## Command frame

A command frame's payload is the verb line **exactly as it would appear in text
mode, minus the trailing CRLF**. It is fed straight to the existing command
tokenizer (`SplitCommand`) and verb handler — every non-SPEAK verb is
dispatched by the **identical** code path as text mode. There is no per-verb
binary code.

- An empty command frame (`L == 0`) is answered with a framed
  `411 ERR NO COMMAND` and the session remains usable. This differs from
  text mode, where an empty line is ignored without a reply: a binary client
  waiting on a reply to its zero-length frame would otherwise hang. (Readers
  return a non-nil empty payload, so `payload[0]` is never indexed.)

### Example: `SET self RATE 50`

Client → server, one command frame (payload shown as text, `|` = field
boundary, not on the wire):

```
00 00 00 10 | "SET self RATE 50"
```

(`0x10` = 16 = `len("SET self RATE 50")`.)

Server → client, one framed reply (the exact bytes the text Writer produces,
length-prefixed):

```
00 00 00 11 | "203 OK RATE SET\r\n"
```

(`0x11` = 17 = `len("203 OK RATE SET\r\n")`.)

## SPEAK + data

SPEAK is the only verb that carries a following data frame. The SPEAK command
frame payload is the voicego-extension form:

```
SPEAK <nbytes>
```

`<nbytes>` is the declared message byte count. A stock text client never sends
this form (text SPEAK is a bare `SPEAK`), so there is no text-mode conflict.

Sequence:

1. Client sends the `SPEAK <nbytes>` command frame.
2. Server replies `230 OK RECEIVING DATA` (framed).
3. Client sends **exactly ONE data frame** carrying the raw message bytes
   (UTF-8, verbatim — **NO `.` sentinel, NO dot-stuffing**).
4. Server replies `225 OK MESSAGE QUEUED` (framed; the message id is on a
   `225-<id>` continuation line, same bytes as text mode).
5. Asynchronous `701 BEGIN` / `702 END` events follow (framed).

### Count vs. data-frame length authority

The **data-frame length is authoritative**. The `<nbytes>` count is a hint:

- It is pre-validated against the cap at command time (a `SPEAK <nbytes>` whose
  `<nbytes>` exceeds the cap is rejected and the connection closed before the
  data frame is even read).
- When the data frame arrives, if its actual length ≠ the declared `<nbytes>`,
  the server **rejects and closes** the connection (count↔length mismatch).

Only a single data frame is read for Phase 3.4. Multi-frame streaming is
deferred to Phase 5.

Because there is no `.` sentinel and no dot-stuffing, a message body containing
a literal `\r\n.\r\n` (which text mode would have eaten as the block
terminator) survives **byte-for-byte losslessly** in binary mode. This is the
dot-stuffing-killer win.

### Example: `SPEAK` + data + events

Client → server (two frames):

```
00 00 00 07 | "SPEAK 5"        # command frame, declares 5 data bytes
00 00 00 05 | "hello"          # data frame, exactly 5 bytes
```

Server → client (each its own frame; bytes are the exact Writer output):

```
00 00 00 17 | "230 OK RECEIVING DATA\r\n"
00 00 00 1e | "225-1\r\n225 OK MESSAGE QUEUED\r\n"   # id=1, continuation + terminator
00 00 00 .. | "701-1\r\n701-3\r\n701 BEGIN\r\n"       # async event (msg_id, client_id, tag)
00 00 00 .. | "702-1\r\n702-3\r\n702 END\r\n"
```

(`0x17` = 23, `0x1e` = 30. The 701/702 frame lengths are illustrative; the
payload is whatever the existing `Writer.Event` builds — `<code>-<msg_id>\r\n`,
`<code>-<client_id>\r\n`, `<code> <TAG>\r\n` — length-prefixed verbatim.)

## Symmetric replies and events

When the connection is binary, **server→client replies AND events are also
length-framed**, one frame per logical response. The payload is the **exact
bytes the existing `Writer.Reply` / `ReplyMulti` / `Event` already builds** —
internal CRLFs between continuation lines stay as payload bytes; the framing
layer only length-prefixes the buffer the Writer produced. The Writer
serialisation is reused byte-for-byte inside the frame, so reply semantics
(codes, continuation-line format, message ids) are identical to text mode.

## Version handling summary

| Prefix 4th byte | Behaviour |
|-----------------|-----------|
| `0x01`          | Supported. Connection is binary. |
| `0x00`          | Reserved-invalid. Log + close. |
| any other       | Unsupported/unknown. Log + close. |
| magic, no 4th byte before EOF | Log + close (binary attempt, unknown version). |

## Implementation map

| Concern | Location |
|---------|----------|
| Magic, detection, frame codec, `framedReader`, `framedWriter` | `internal/ssip/framing.go` |
| `CommandReader` / `ResponseWriter` interfaces (text + binary both satisfy) | `internal/ssip/framing.go` |
| Mode selection at session start, framing-violation close | `internal/server/session.go` (`selectEncoding`, `run`) |
| `max_frame_size` config field + default + validation | `internal/config/types.go`, `internal/config/load.go`, `internal/config/validate.go` |
| Fuzz target (6 abuse classes) | `internal/ssip/fuzz_framing_test.go` |
| Text-vs-binary semantic-equivalence integration test | `cmd/voicegod/integration_binary_ssip_test.go` |
