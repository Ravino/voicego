package ssip

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Binary SSIP framing — a voicego EXTENSION, not part of upstream SSIP.
//
// Upstream speech-dispatcher's SSIP is a pure text/CRLF line protocol (verb
// lines terminated by CRLF; SPEAK data blocks terminated by a "." line with
// dot-stuffing). See refs/speech-dispatcher/src/server/parse.c (the
// CRLF-line command parser) and src/server/server.c (the data-block reader).
// There is no binary mode in upstream, so this format introduces no
// upstream-compat constraint: a stock text client (Orca, spd-say, libspeechd)
// never negotiates it and never trips into it.
//
// A connection is TEXT or BINARY for its entire lifetime; the mode is decided
// ONCE at session start by peeking the first bytes (see DetectBinary) and is
// never re-detected mid-stream.
//
// Wire layout (version 0x01):
//
//	Stream prefix (once, binary connections only):
//	  0xAA 0x56 0x47 <ver>
//	  0xAA      high-bit byte; a text SSIP first line (uppercase ASCII verb,
//	            or a leading CRLF/space) can never begin with it.
//	  0x56 0x47 "VG"
//	  <ver>     format version: 0x01 current, 0x00 reserved-invalid.
//
//	Frame (repeated):
//	  uint32 big-endian length L, then exactly L payload bytes.
//	  There is no per-frame type byte; the frame kind is inferred from
//	  protocol state (command vs the data frame that follows SPEAK <nbytes>).

const (
	// magicByte0 is the stream-prefix high-bit guard byte. A well-formed text
	// SSIP first line can never begin with it (an uppercase ASCII verb, a
	// leading CRLF, or a leading space are all < 0x80).
	magicByte0 = 0xAA
	// magicByte1, magicByte2 spell "VG".
	magicByte1 = 0x56 // 'V'
	magicByte2 = 0x47 // 'G'

	// FormatVersion1 is the only currently-supported binary format version.
	// Version 0x00 is reserved-invalid; it and any other value are rejected by
	// DetectBinary (anything != FormatVersion1 → ErrUnsupportedVersion).
	FormatVersion1 = 0x01

	// magicLen is the stream-prefix length (3 magic bytes + 1 version byte).
	magicLen = 4
	// frameHeaderLen is the per-frame big-endian uint32 length prefix size.
	frameHeaderLen = 4
)

var (
	// ErrFrameTooLarge is returned when a frame's declared length exceeds the
	// configured max-frame-size cap. A framing desync is unrecoverable, so the
	// caller closes the connection rather than attempting to resync.
	ErrFrameTooLarge = errors.New("ssip: frame exceeds max frame size")

	// ErrUnsupportedVersion is returned by DetectBinary when the stream prefix
	// carries a version this build does not implement (including the reserved
	// 0x00). The caller logs and closes the connection.
	ErrUnsupportedVersion = errors.New("ssip: unsupported binary format version")

	// ErrSpeakCountMismatch is returned by framedReader.ReadData when the
	// SPEAK <nbytes> hint disagrees with the actual data-frame length. The
	// data-frame length is authoritative; a mismatch is a protocol violation
	// and the caller closes the connection.
	ErrSpeakCountMismatch = errors.New("ssip: SPEAK byte count does not match data frame length")
)

// DetectBinary inspects the first bytes of a connection exactly once and
// reports whether the connection is binary. It peeks (does not consume) up to
// magicLen bytes:
//
//   - First 3 bytes == 0xAA 0x56 0x47 → BINARY. The magicLen-byte prefix is
//     consumed here; the 4th byte selects the format version. An unknown or
//     reserved (0x00) version returns binary=true with a non-nil err
//     (ErrUnsupportedVersion) so the caller logs and closes WITHOUT
//     misparsing a single byte of the stream.
//   - Anything else (including fewer than magicLen bytes before EOF/idle, or a
//     partial 0xAA / 0xAA 0x56 then EOF) → TEXT. The buffer is left UNTOUCHED
//     so the normal text path (and its error/timeout surfacing) proceeds.
//
// DetectBinary never blocks beyond what Peek requires and never hangs: a short
// stream simply falls through to the text path. The caller is expected to have
// armed the idle read deadline before calling DetectBinary so a stalled peer
// cannot pin the goroutine.
func DetectBinary(br *bufio.Reader) (binary bool, version byte, err error) {
	// Peek the 3 magic bytes first. Peek returns the longest prefix it can
	// without blocking past available data only when fewer bytes exist AND the
	// underlying reader is at EOF; otherwise it blocks for the requested count.
	// We ask for the 3 magic bytes; a short read (err != nil, < 3 bytes) means
	// the stream is too short to be magic → text path, buffer untouched.
	head, perr := br.Peek(3)
	if perr != nil || len(head) < 3 {
		// Not enough bytes to be magic (EOF/idle/partial). Leave the buffer
		// untouched; the text reader will surface the same EOF/timeout.
		return false, 0, nil
	}
	if head[0] != magicByte0 || head[1] != magicByte1 || head[2] != magicByte2 {
		// A well-formed text first line lands here (uppercase verb, leading
		// CRLF, leading space all differ from 0xAA). Buffer untouched.
		return false, 0, nil
	}
	// Magic confirmed. Now we MUST have the version byte too; peek magicLen.
	full, perr := br.Peek(magicLen)
	if perr != nil || len(full) < magicLen {
		// 0xAA 0x56 0x47 then EOF before the version byte. The 3 magic bytes
		// already prove this is a binary attempt, but with no version we
		// cannot proceed; treat as an unsupported/closed binary stream so the
		// caller closes cleanly (it can never be valid text — it starts 0xAA).
		// Consume the magic bytes we did see so the caller does not loop.
		_, _ = br.Discard(len(full))
		return true, 0, ErrUnsupportedVersion
	}
	version = full[magicLen-1]
	// Consume the whole stream prefix; the connection is binary from here.
	if _, derr := br.Discard(magicLen); derr != nil {
		return true, version, derr
	}
	if version != FormatVersion1 {
		// Includes the reserved 0x00 and any future/unknown version.
		return true, version, fmt.Errorf("%w: 0x%02x", ErrUnsupportedVersion, version)
	}
	return true, version, nil
}

// CommandReader is the reader contract the session loop depends on, satisfied
// by BOTH the text *Reader and the binary *framedReader so the loop is
// reader-agnostic. The text *Reader's behaviour is byte-for-byte unchanged.
type CommandReader interface {
	// ReadCommand returns one command line (text mode: CRLF trimmed; binary
	// mode: the verb-line payload of one command frame, with no trailing
	// CRLF).
	ReadCommand() (string, error)
	// ReadData returns the SPEAK message body (text mode: dot-stuffing
	// removed; binary mode: the raw bytes of the single data frame).
	ReadData() (string, error)
}

// ResponseWriter is the server→client writer contract the session depends on,
// satisfied by BOTH the text *Writer and the binary *framedWriter so the
// writer goroutine is encoding-agnostic. The text *Writer's behaviour is
// byte-for-byte unchanged.
type ResponseWriter interface {
	Reply(code int, msg string) error
	ReplyMulti(code int, lines []string, final string) error
	Event(code int, msgID, clientID uint64, indexMark string) error
}

// compile-time assertions that both readers/writers satisfy their contracts.
var (
	_ CommandReader  = (*Reader)(nil)
	_ CommandReader  = (*framedReader)(nil)
	_ ResponseWriter = (*Writer)(nil)
	_ ResponseWriter = (*framedWriter)(nil)
)

// NewFramedReader exposes framedReader construction to the server package. br
// must be positioned past the consumed stream prefix (DetectBinary already ran
// and returned binary=true with a supported version). maxFrame is the
// validated max-frame-size cap (> 0).
func NewFramedReader(br *bufio.Reader, maxFrame int) CommandReader {
	return newFramedReader(br, maxFrame)
}

// NewFramedWriter exposes framedWriter construction to the server package. dst
// is the connection's buffered writer; replies and events are emitted as
// length-prefixed frames whose payload is the exact bytes the text Writer
// would have produced.
func NewFramedWriter(dst *bufio.Writer) ResponseWriter {
	return newFramedWriter(dst)
}

// framedReader reads length-prefixed binary frames. It satisfies CommandReader
// so the session loop treats it identically to the text *Reader.
//
// framedReader is not safe for concurrent use; one belongs to one session
// goroutine (same ownership rule as the text *Reader).
type framedReader struct {
	br  *bufio.Reader
	cap int // configured max frame size (bytes); > 0, already validated.

	// speakBytes carries the SPEAK <nbytes> hint captured by ReadCommand when
	// it decodes a "SPEAK <n>" verb line, so the immediately-following
	// ReadData can cross-check it against the authoritative data-frame length.
	// -1 means "no pending SPEAK count" (ReadData then accepts the frame's own
	// length without a cross-check, which only happens on a malformed call
	// order the session never produces).
	speakBytes int64
}

// newFramedReader builds a framedReader over br with the given max-frame cap.
func newFramedReader(br *bufio.Reader, maxFrame int) *framedReader {
	return &framedReader{br: br, cap: maxFrame, speakBytes: -1}
}

// readFrameLen reads and validates the 4-byte big-endian length header,
// returning L as an int (always <= cap, so it fits int on every supported
// platform). io.ReadFull reassembles a header split across TCP segments.
//
// Errors:
//   - io.EOF on a clean frame boundary (no header bytes yet read).
//   - io.ErrUnexpectedEOF on a truncated header.
//   - ErrFrameTooLarge when L exceeds the configured cap (caller closes).
func (f *framedReader) readFrameLen() (int, error) {
	var hdr [frameHeaderLen]byte
	if _, err := io.ReadFull(f.br, hdr[:]); err != nil {
		// io.ReadFull maps a zero-byte read at EOF to io.EOF (clean boundary)
		// and a partial read to io.ErrUnexpectedEOF (truncated header).
		return 0, err
	}
	l := binary.BigEndian.Uint32(hdr[:])
	// Validate against the cap BEFORE allocating/reading the payload. f.cap > 0
	// is guaranteed by config validation; the comparison is in int64 space so a
	// length near MaxUint32 never wraps.
	if int64(l) > int64(f.cap) {
		return 0, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, l, f.cap)
	}
	return int(l), nil
}

// readFrame reads one length-prefixed frame and returns a freshly-allocated
// payload buffer. The buffer is allocated only AFTER the length is checked
// against the cap. Used for the SPEAK data frame, whose bytes must outlive the
// next read.
//
// io.ReadFull reassembles a payload split across TCP segments. A
// declared-but-undelivered payload truncated by EOF surfaces as
// io.ErrUnexpectedEOF; a deadline expiry surfaces as the net timeout.
func (f *framedReader) readFrame() ([]byte, error) {
	l, err := f.readFrameLen()
	if err != nil {
		return nil, err
	}
	if l == 0 {
		// Empty frame. Return a non-nil empty slice so callers never index
		// payload[0] on it.
		return []byte{}, nil
	}
	buf := make([]byte, l)
	if _, err := io.ReadFull(f.br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// ReadCommand reads one command frame and returns its payload as the command
// line (the verb line as it would appear in text mode, minus the CRLF). If the
// verb is the SPEAK voicego-extension form "SPEAK <nbytes>", the byte count is
// parsed and stashed (pre-validated against the cap) for the following
// ReadData; the returned line is normalised to bare "SPEAK" so the existing
// tokenizer/handler dispatches it via the identical text-mode SPEAK path.
//
// An empty command frame (L == 0) maps to the empty-command line "", which the
// existing handler treats as "ERR NO COMMAND" — identical to a text-mode empty
// line.
//
// Hot path: the payload is read via Peek+Discard into bufio's own buffer (no
// per-command payload allocation), then string-copied ONCE — matching the text
// reader's single-copy cost. Only when a command does not fit in bufio's buffer
// (a > bufio-buffer-size command line, rare) does it fall back to the
// allocating readFrame.
func (f *framedReader) ReadCommand() (string, error) {
	l, err := f.readFrameLen()
	if err != nil {
		return "", err
	}
	f.speakBytes = -1
	if l == 0 {
		return "", nil
	}
	var slice []byte
	usedPeek := false
	if l <= f.br.Size() {
		// Fits in bufio's buffer: Peek returns a slice into it (filling from the
		// connection as needed, reassembling across segments). The slice is
		// valid until the next read; we consume it (parse + string-copy) and
		// then Discard, with no intervening read, so this is safe and avoids a
		// per-command payload allocation.
		slice, err = f.br.Peek(l)
		if err != nil {
			// Truncated payload (io.ErrUnexpectedEOF) or deadline/timeout.
			return "", err
		}
		usedPeek = true
	} else {
		// Larger than bufio's buffer: fall back to a one-shot allocation.
		buf := make([]byte, l)
		if _, err = io.ReadFull(f.br, buf); err != nil {
			return "", err
		}
		slice = buf
	}
	// Detect the SPEAK <nbytes> extension form so ReadData can authenticate the
	// data-frame length, scanning the slice WITHOUT allocating. Anything else
	// (plain "SPEAK", or other verbs) leaves speakBytes cleared and passes
	// through untouched. We resolve the result string BEFORE advancing the
	// reader, because the Peek slice aliases bufio's buffer.
	n, isSpeak := parseSpeakCountBytes(slice)
	var line string
	if isSpeak {
		// Pre-validate the declared count against the cap; the data frame can
		// never legitimately exceed the cap, so reject early. (The data frame's
		// own length is still the authority and is re-checked in readFrame.)
		if n > int64(f.cap) {
			if usedPeek {
				_, _ = f.br.Discard(l)
			}
			return "", fmt.Errorf("%w: SPEAK %d > %d", ErrFrameTooLarge, n, f.cap)
		}
		f.speakBytes = n
		// Normalise to bare SPEAK so the existing handler path is identical.
		// No string copy of the (aliasing) slice is needed.
		line = "SPEAK"
	} else {
		// One string copy out of the buffer (matches the text reader's cost).
		line = string(slice)
	}
	if usedPeek {
		// Advance past the payload. Peek already buffered all l bytes, so
		// Discard(l) does not trigger a read and the just-copied string remains
		// valid.
		if _, derr := f.br.Discard(l); derr != nil {
			return "", derr
		}
	}
	return line, nil
}

// ReadData reads exactly ONE data frame carrying the raw SPEAK message bytes
// (UTF-8, verbatim — no "." sentinel, no dot-stuffing) and returns them as a
// string. The data-frame length is AUTHORITATIVE; the SPEAK <nbytes> hint
// captured by the preceding ReadCommand is cross-checked against it and a
// mismatch is rejected (ErrSpeakCountMismatch) so the caller closes the
// connection. The pending count is cleared after the read regardless of
// outcome.
func (f *framedReader) ReadData() (string, error) {
	want := f.speakBytes
	f.speakBytes = -1
	payload, err := f.readFrame()
	if err != nil {
		return "", err
	}
	if want >= 0 && int64(len(payload)) != want {
		return "", fmt.Errorf("%w: declared %d, frame %d", ErrSpeakCountMismatch, want, len(payload))
	}
	return string(payload), nil
}

// parseSpeakCountBytes reports whether b is the SPEAK <nbytes> extension form
// and, if so, returns the parsed non-negative count. It accepts exactly the
// verb "SPEAK" (case-insensitive) followed by whitespace and a single
// non-negative decimal integer; any other shape (bare SPEAK, extra args,
// non-numeric arg, overflow) returns ok=false so the line passes through to the
// normal tokenizer unchanged.
//
// It scans b directly with no allocation (the hot command path runs this for
// every command frame). It mirrors strings.Fields tokenisation closely enough
// for the SPEAK form: leading whitespace is skipped, the verb token is the
// first run of non-space bytes, then exactly one numeric token, then only
// trailing whitespace may follow.
func parseSpeakCountBytes(b []byte) (int64, bool) {
	i := 0
	skipSpace := func() {
		for i < len(b) && isSpaceByte(b[i]) {
			i++
		}
	}
	skipSpace()
	// Verb token must equal "SPEAK" (case-insensitive), exactly 5 bytes.
	start := i
	for i < len(b) && !isSpaceByte(b[i]) {
		i++
	}
	verb := b[start:i]
	if len(verb) != 5 ||
		toUpperByte(verb[0]) != 'S' || toUpperByte(verb[1]) != 'P' ||
		toUpperByte(verb[2]) != 'E' || toUpperByte(verb[3]) != 'A' ||
		toUpperByte(verb[4]) != 'K' {
		return 0, false
	}
	skipSpace()
	// Numeric token: at least one digit, no sign.
	numStart := i
	var n int64
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		d := int64(b[i] - '0')
		// Overflow guard: bail (treat as non-SPEAK passthrough) before wrap.
		if n > (1<<62)/10 {
			return 0, false
		}
		n = n*10 + d
		i++
	}
	if i == numStart {
		return 0, false // no digits → not the SPEAK <nbytes> form
	}
	// Only trailing whitespace may remain.
	skipSpace()
	if i != len(b) {
		return 0, false
	}
	return n, true
}

// isSpaceByte reports whether c is one of the ASCII whitespace bytes
// strings.Fields treats as a separator for our purposes (space, tab, CR, LF,
// vertical tab, form feed).
func isSpaceByte(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// toUpperByte upper-cases an ASCII byte.
func toUpperByte(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}

// framedWriter wraps the existing *Writer so server→client replies and events
// are length-framed on a binary connection. One logical response = one frame:
// the payload is the EXACT bytes the existing Writer serialisation builds
// (internal CRLFs between continuation lines stay as payload bytes); the
// framing layer only length-prefixes that buffer. The Writer's own
// serialisation is reused byte-for-byte by capturing it into an in-memory
// buffer instead of the connection's bufio.Writer.
//
// framedWriter holds its own mutex so concurrent producers (the writer
// goroutine is single, but the lock mirrors *Writer's contract) serialise the
// build-then-frame-then-flush sequence as one atomic unit on the wire.
type framedWriter struct {
	dst *bufio.Writer
	// scratch is the byte buffer the inner *Writer serialises into. Reused
	// across calls (single-writer-goroutine ownership) so reply framing is
	// allocation-free on the hot path after warm-up.
	scratch *frameBuffer
	inner   *Writer
}

// newFramedWriter builds a framedWriter that emits frames onto dst.
func newFramedWriter(dst *bufio.Writer) *framedWriter {
	scratch := &frameBuffer{}
	// The inner Writer serialises into scratch (a bufio.Writer over the
	// frameBuffer) so we capture the exact bytes Reply/ReplyMulti/Event would
	// have written, then frame them. The inner Writer's Flush pushes bytes
	// into scratch; we then length-prefix scratch and flush to dst.
	inner := NewWriter(bufio.NewWriter(scratch))
	return &framedWriter{dst: dst, scratch: scratch, inner: inner}
}

// frameBuffer is a minimal io.Writer the inner *Writer serialises into. It is
// reset before each logical response so the captured bytes are exactly one
// response's worth.
type frameBuffer struct {
	buf []byte
}

func (b *frameBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *frameBuffer) reset() { b.buf = b.buf[:0] }

// frame writes the captured scratch bytes as one length-prefixed frame onto
// dst and flushes. The caller has already invoked the inner Writer method
// (which serialised + flushed into scratch).
func (w *framedWriter) frame() error {
	payload := w.scratch.buf
	var hdr [frameHeaderLen]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.dst.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.dst.Write(payload); err != nil {
		return err
	}
	return w.dst.Flush()
}

// Reply frames a single-line response (the exact bytes Writer.Reply builds).
func (w *framedWriter) Reply(code int, msg string) error {
	w.scratch.reset()
	if err := w.inner.Reply(code, msg); err != nil {
		return err
	}
	return w.frame()
}

// ReplyMulti frames a multi-line response (the exact bytes Writer.ReplyMulti
// builds, internal CRLFs included as payload).
func (w *framedWriter) ReplyMulti(code int, lines []string, final string) error {
	w.scratch.reset()
	if err := w.inner.ReplyMulti(code, lines, final); err != nil {
		return err
	}
	return w.frame()
}

// Event frames an asynchronous SSIP event (the exact bytes Writer.Event
// builds, internal CRLFs included as payload).
func (w *framedWriter) Event(code int, msgID, clientID uint64, indexMark string) error {
	w.scratch.reset()
	if err := w.inner.Event(code, msgID, clientID, indexMark); err != nil {
		return err
	}
	return w.frame()
}
