package ssip

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
)

// encodeFrame builds one length-prefixed binary frame: a big-endian uint32
// length followed by the payload. Test helper mirroring framedWriter.frame.
func encodeFrame(payload []byte) []byte {
	out := make([]byte, frameHeaderLen+len(payload))
	binary.BigEndian.PutUint32(out[:frameHeaderLen], uint32(len(payload)))
	copy(out[frameHeaderLen:], payload)
	return out
}

// magicV1 is the version-1 stream prefix.
var magicV1 = []byte{magicByte0, magicByte1, magicByte2, FormatVersion1}

// framedReaderOver builds a framedReader over the raw bytes with the given cap.
func framedReaderOver(raw []byte, maxFrame int) *framedReader {
	return newFramedReader(bufio.NewReader(bytes.NewReader(raw)), maxFrame)
}

// TestFrameRoundtrip drives a payload through encode → framedReader.readFrame
// and asserts the decoded bytes match, across boundary sizes (table-driven).
func TestFrameRoundtrip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", []byte{}},
		{"one-byte", []byte("X")},
		{"verb", []byte("SET self RATE 50")},
		{"crlf-inside", []byte("multi\r\nline\r\n.\r\npayload")},
		{"utf8", []byte("héllo wörld 日本語")},
		{"nul-bytes", []byte("a\x00b\x00c")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := framedReaderOver(encodeFrame(tc.payload), 1<<20)
			got, err := fr.readFrame()
			if err != nil {
				t.Fatalf("readFrame: %v", err)
			}
			if !bytes.Equal(got, tc.payload) {
				t.Fatalf("roundtrip got %q want %q", got, tc.payload)
			}
		})
	}
}

// TestFramedReader_ReadCommand covers command-frame decode, including the
// SPEAK <nbytes> extension normalisation and the empty-command frame.
func TestFramedReader_ReadCommand(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		payload   string
		wantLine  string
		wantSpeak int64 // expected stashed speakBytes, -1 if none
	}{
		{"hello", "HELLO", "HELLO", -1},
		{"set", "SET self RATE 50", "SET self RATE 50", -1},
		{"empty", "", "", -1},
		{"speak-bare", "SPEAK", "SPEAK", -1},
		{"speak-count", "SPEAK 12", "SPEAK", 12},
		{"speak-zero", "SPEAK 0", "SPEAK", 0},
		{"speak-extra-args-passthrough", "SPEAK 12 extra", "SPEAK 12 extra", -1},
		{"speak-nonnumeric-passthrough", "SPEAK abc", "SPEAK abc", -1},
		{"speak-lowercase", "speak 7", "SPEAK", 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fr := framedReaderOver(encodeFrame([]byte(tc.payload)), 1<<20)
			line, err := fr.ReadCommand()
			if err != nil {
				t.Fatalf("ReadCommand: %v", err)
			}
			if line != tc.wantLine {
				t.Fatalf("line got %q want %q", line, tc.wantLine)
			}
			if fr.speakBytes != tc.wantSpeak {
				t.Fatalf("speakBytes got %d want %d", fr.speakBytes, tc.wantSpeak)
			}
		})
	}
}

// TestFramedReader_SpeakDataRoundtrip drives the SPEAK <nbytes> command frame
// then the data frame and asserts the body comes through verbatim — including
// a literal CRLF-dot-CRLF that text mode would have eaten via the "." sentinel.
func TestFramedReader_SpeakDataRoundtrip(t *testing.T) {
	t.Parallel()
	body := "line one\r\n.\r\nstill the same message\r\n..not dot-stuffed"
	var raw bytes.Buffer
	raw.Write(encodeFrame([]byte("SPEAK " + strconv.Itoa(len(body)))))
	raw.Write(encodeFrame([]byte(body)))

	fr := framedReaderOver(raw.Bytes(), 1<<20)
	cmd, err := fr.ReadCommand()
	if err != nil || cmd != "SPEAK" {
		t.Fatalf("ReadCommand got (%q,%v) want (SPEAK,nil)", cmd, err)
	}
	got, err := fr.ReadData()
	if err != nil {
		t.Fatalf("ReadData: %v", err)
	}
	if got != body {
		t.Fatalf("data got %q want %q", got, body)
	}
}

// TestFramedReader_SpeakCountMismatch asserts the data-frame length is
// authoritative: when it disagrees with the SPEAK <nbytes> hint, ReadData
// rejects with ErrSpeakCountMismatch.
func TestFramedReader_SpeakCountMismatch(t *testing.T) {
	t.Parallel()
	var raw bytes.Buffer
	raw.Write(encodeFrame([]byte("SPEAK 5"))) // declares 5
	raw.Write(encodeFrame([]byte("hello world")))

	fr := framedReaderOver(raw.Bytes(), 1<<20)
	if _, err := fr.ReadCommand(); err != nil {
		t.Fatalf("ReadCommand: %v", err)
	}
	_, err := fr.ReadData()
	if !errors.Is(err, ErrSpeakCountMismatch) {
		t.Fatalf("err=%v want ErrSpeakCountMismatch", err)
	}
}

// TestFramedReader_OversizeLength asserts a declared length over the cap is
// rejected with ErrFrameTooLarge BEFORE any payload allocation, and that a
// near-MaxUint32 length does not wrap or allocate.
func TestFramedReader_OversizeLength(t *testing.T) {
	t.Parallel()
	maxFrame := 1024
	cases := []struct {
		name string
		l    uint32
	}{
		{"just-over-cap", uint32(maxFrame) + 1},
		{"near-maxuint32", 0xFFFFFFF0},
		{"maxuint32", 0xFFFFFFFF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hdr [frameHeaderLen]byte
			binary.BigEndian.PutUint32(hdr[:], tc.l)
			// Only the header bytes are present; if readFrame tried to allocate
			// or read the payload we would see a different error. It must reject
			// on the length check alone.
			fr := framedReaderOver(hdr[:], maxFrame)
			_, err := fr.readFrame()
			if !errors.Is(err, ErrFrameTooLarge) {
				t.Fatalf("err=%v want ErrFrameTooLarge", err)
			}
		})
	}
}

// TestFramedReader_SpeakCountOverCap rejects a SPEAK <nbytes> whose declared
// count exceeds the cap at ReadCommand time (before the data frame arrives).
func TestFramedReader_SpeakCountOverCap(t *testing.T) {
	t.Parallel()
	fr := framedReaderOver(encodeFrame([]byte("SPEAK 99999")), 1024)
	_, err := fr.ReadCommand()
	if !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("err=%v want ErrFrameTooLarge", err)
	}
}

// TestFramedReader_TruncatedFrame asserts a declared-but-undelivered payload
// surfaces io.ErrUnexpectedEOF (clean close, no panic), and a clean EOF on a
// frame boundary surfaces io.EOF.
func TestFramedReader_TruncatedFrame(t *testing.T) {
	t.Parallel()

	// Truncated payload: header declares 10 bytes, only 3 delivered.
	var hdr [frameHeaderLen]byte
	binary.BigEndian.PutUint32(hdr[:], 10)
	raw := append(append([]byte{}, hdr[:]...), []byte("abc")...)
	fr := framedReaderOver(raw, 1<<20)
	if _, err := fr.readFrame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated payload err=%v want io.ErrUnexpectedEOF", err)
	}

	// Clean EOF on a frame boundary (no header bytes at all) → io.EOF.
	fr2 := framedReaderOver(nil, 1<<20)
	if _, err := fr2.readFrame(); !errors.Is(err, io.EOF) {
		t.Fatalf("empty stream err=%v want io.EOF", err)
	}

	// Truncated header: only 2 of 4 length bytes → io.ErrUnexpectedEOF.
	fr3 := framedReaderOver([]byte{0x00, 0x00}, 1<<20)
	if _, err := fr3.readFrame(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated header err=%v want io.ErrUnexpectedEOF", err)
	}
}

// TestFramedReader_PartialReadsAcrossSegments uses a one-byte-at-a-time reader
// to prove io.ReadFull reassembles a frame split across many short reads.
func TestFramedReader_PartialReadsAcrossSegments(t *testing.T) {
	t.Parallel()
	payload := []byte("SET self RATE 50")
	raw := encodeFrame(payload)
	fr := newFramedReader(bufio.NewReader(&dripReader{data: raw}), 1<<20)
	got, err := fr.readFrame()
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q want %q", got, payload)
	}
}

// dripReader returns one byte per Read call to force partial reads.
type dripReader struct {
	data []byte
	pos  int
}

func (d *dripReader) Read(p []byte) (int, error) {
	if d.pos >= len(d.data) {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = d.data[d.pos]
	d.pos++
	return 1, nil
}

// ---- DetectBinary ----

// TestDetectBinary_Magic asserts a magic+v1 prefix is detected as binary and
// the prefix is consumed (the next read sees the post-prefix bytes).
func TestDetectBinary_Magic(t *testing.T) {
	t.Parallel()
	raw := append(append([]byte{}, magicV1...), encodeFrame([]byte("HELLO"))...)
	br := bufio.NewReader(bytes.NewReader(raw))
	binMode, ver, err := DetectBinary(br)
	if err != nil {
		t.Fatalf("DetectBinary: %v", err)
	}
	if !binMode {
		t.Fatal("binMode=false want true")
	}
	if ver != FormatVersion1 {
		t.Fatalf("ver=0x%02x want 0x01", ver)
	}
	// The prefix must be consumed; the first frame should now decode to HELLO.
	fr := newFramedReader(br, 1<<20)
	cmd, err := fr.ReadCommand()
	if err != nil || cmd != "HELLO" {
		t.Fatalf("post-detect ReadCommand got (%q,%v) want (HELLO,nil)", cmd, err)
	}
}

// TestDetectBinary_TextLeftUntouched asserts well-formed text first lines are
// NEVER mis-detected as magic and the buffer is left byte-for-byte untouched.
func TestDetectBinary_TextLeftUntouched(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		// wantFirstLine is the FIRST line the text Reader yields after detect.
		// For a leading CRLF this is the empty line (text mode's own
		// behaviour), proving the buffer was left untouched.
		wantFirstLine string
	}{
		{"uppercase-verb", "HELLO\r\n", "HELLO"},
		{"set", "SET self RATE 50\r\n", "SET self RATE 50"},
		{"speak", "SPEAK\r\n", "SPEAK"},
		{"quit", "QUIT\r\n", "QUIT"},
		{"leading-crlf", "\r\nHELLO\r\n", ""},
		{"leading-space", "  HELLO\r\n", "  HELLO"},
		{"lowercase", "hello\r\n", "hello"},
		{"lf-only", "HELLO\n", "HELLO"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			br := bufio.NewReader(strings.NewReader(tc.raw))
			binMode, _, err := DetectBinary(br)
			if err != nil {
				t.Fatalf("DetectBinary: %v", err)
			}
			if binMode {
				t.Fatalf("binMode=true for text %q want false", tc.raw)
			}
			// Buffer untouched: the text Reader must see the original stream
			// exactly as if DetectBinary had never run.
			r := NewReader(br)
			line, rerr := r.ReadCommand()
			if rerr != nil {
				t.Fatalf("ReadCommand after detect: %v", rerr)
			}
			if line != tc.wantFirstLine {
				t.Fatalf("text first line got %q want %q", line, tc.wantFirstLine)
			}
		})
	}
}

// TestDetectBinary_ShortStreamFallsThroughToText asserts a stream too short to
// be magic (1-3 bytes then EOF, partial magic then EOF) falls through to the
// TEXT path with the buffer untouched, never hanging.
func TestDetectBinary_ShortStreamFallsThroughToText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"one-byte-text", []byte("H")},
		{"two-bytes-text", []byte("HE")},
		{"partial-magic-1", []byte{magicByte0}},
		{"partial-magic-2", []byte{magicByte0, magicByte1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			br := bufio.NewReader(bytes.NewReader(tc.raw))
			binMode, _, err := DetectBinary(br)
			if err != nil {
				t.Fatalf("DetectBinary: %v", err)
			}
			if binMode {
				t.Fatalf("binMode=true for short stream %q want false", tc.raw)
			}
		})
	}
}

// TestDetectBinary_MagicThenEOFBeforeVersion: 0xAA 0x56 0x47 then EOF before
// the version byte. The 3 magic bytes prove a binary attempt, but with no
// version we cannot proceed → binary=true + ErrUnsupportedVersion (clean
// close), never a hang.
func TestDetectBinary_MagicThenEOFBeforeVersion(t *testing.T) {
	t.Parallel()
	br := bufio.NewReader(bytes.NewReader([]byte{magicByte0, magicByte1, magicByte2}))
	binMode, _, err := DetectBinary(br)
	if !binMode {
		t.Fatal("binMode=false want true (magic present)")
	}
	if !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("err=%v want ErrUnsupportedVersion", err)
	}
}

// TestDetectBinary_BadVersion asserts version 0x00 (reserved) and an unknown
// version are rejected with ErrUnsupportedVersion (binary=true → caller
// closes).
func TestDetectBinary_BadVersion(t *testing.T) {
	t.Parallel()
	for _, ver := range []byte{0x00, 0x02, 0xFF} {
		raw := []byte{magicByte0, magicByte1, magicByte2, ver}
		br := bufio.NewReader(bytes.NewReader(raw))
		binMode, gotVer, err := DetectBinary(br)
		if !binMode {
			t.Fatalf("ver 0x%02x: binMode=false want true", ver)
		}
		if gotVer != ver {
			t.Fatalf("gotVer=0x%02x want 0x%02x", gotVer, ver)
		}
		if !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("ver 0x%02x: err=%v want ErrUnsupportedVersion", ver, err)
		}
	}
}

// TestDetectBinary_MagicSplitAcrossReads proves a magic prefix delivered one
// byte per Read is still detected (Peek blocks for the requested bytes).
func TestDetectBinary_MagicSplitAcrossReads(t *testing.T) {
	t.Parallel()
	raw := append(append([]byte{}, magicV1...), encodeFrame([]byte("HELLO"))...)
	br := bufio.NewReader(&dripReader{data: raw})
	binMode, ver, err := DetectBinary(br)
	if err != nil {
		t.Fatalf("DetectBinary: %v", err)
	}
	if !binMode || ver != FormatVersion1 {
		t.Fatalf("binMode=%v ver=0x%02x want (true,0x01)", binMode, ver)
	}
}

// ---- framedWriter ----

// decodeOneFrame reads one length-prefixed frame from r (test helper for the
// client side of a binary connection).
func decodeOneFrame(t *testing.T, r *bufio.Reader) []byte {
	t.Helper()
	var hdr [frameHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("decodeOneFrame header: %v", err)
	}
	l := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, l)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatalf("decodeOneFrame payload: %v", err)
	}
	return buf
}

// BenchmarkFramedReadCommand measures the steady-state cost of the binary
// command-frame decode path, the analogue of BenchmarkSSIPReadCommand for the
// text path. Target: match or beat the text path's ~80 ns/op 0-alloc result —
// framing is O(1) per message (one 4-byte ReadFull header + one ReadFull
// payload) and the SPEAK-count parse only runs for SPEAK frames.
func BenchmarkFramedReadCommand(b *testing.B) {
	const lineCount = 1024
	corpus := bytes.Repeat(encodeFrame([]byte("SET self RATE 0")), lineCount)
	br := bufio.NewReaderSize(bytes.NewReader(corpus), 1<<16)
	fr := newFramedReader(br, 1<<20)

	b.ReportAllocs()
	for b.Loop() {
		_, err := fr.ReadCommand()
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			b.Fatalf("ReadCommand: %v", err)
		}
		b.StopTimer()
		br = bufio.NewReaderSize(bytes.NewReader(corpus), 1<<16)
		fr = newFramedReader(br, 1<<20)
		b.StartTimer()
	}
}

// TestFramedWriter_SymmetricReplies asserts framedWriter frames the EXACT
// bytes the text Writer produces — one frame per logical response, internal
// CRLFs preserved as payload.
func TestFramedWriter_SymmetricReplies(t *testing.T) {
	t.Parallel()

	// Reference: what the text Writer would put on the wire for each call.
	refReply := func(fn func(*Writer) error) []byte {
		var b bytes.Buffer
		bw := bufio.NewWriter(&b)
		w := NewWriter(bw)
		if err := fn(w); err != nil {
			t.Fatalf("ref writer: %v", err)
		}
		return b.Bytes()
	}

	cases := []struct {
		name string
		call func(ResponseWriter) error
		ref  func(*Writer) error
	}{
		{
			"single",
			func(w ResponseWriter) error { return w.Reply(200, "OK HELLO") },
			func(w *Writer) error { return w.Reply(200, "OK HELLO") },
		},
		{
			"multi",
			func(w ResponseWriter) error {
				return w.ReplyMulti(248, []string{"a", "b"}, "OK HELP SENT")
			},
			func(w *Writer) error { return w.ReplyMulti(248, []string{"a", "b"}, "OK HELP SENT") },
		},
		{
			"queued",
			func(w ResponseWriter) error {
				return w.ReplyMulti(CodeOKMessageQueued, []string{"42"}, "OK MESSAGE QUEUED")
			},
			func(w *Writer) error {
				return w.ReplyMulti(CodeOKMessageQueued, []string{"42"}, "OK MESSAGE QUEUED")
			},
		},
		{
			"event",
			func(w ResponseWriter) error { return w.Event(CodeEventBegin, 7, 3, "") },
			func(w *Writer) error { return w.Event(CodeEventBegin, 7, 3, "") },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			bw := bufio.NewWriter(&b)
			fw := NewFramedWriter(bw)
			if err := tc.call(fw); err != nil {
				t.Fatalf("framed call: %v", err)
			}
			got := decodeOneFrame(t, bufio.NewReader(&b))
			want := refReply(tc.ref)
			if !bytes.Equal(got, want) {
				t.Fatalf("frame payload got %q want %q", got, want)
			}
		})
	}
}
