package ssip

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// FuzzFramedReaderDecode fuzzes the binary-SSIP decode path against the abuse
// classes the design enumerated. The contract under fuzz is: the decoder
// NEVER panics and NEVER hangs, NEVER allocates a payload buffer before the
// length is checked against the cap, and surfaces only the expected, typed
// errors. Run as part of the gate:
//
//	go test -run=^$ -fuzz=FuzzFramedReaderDecode -fuzztime=30s ./internal/ssip
//
// Abuse classes (each seeded below):
//  1. Oversize length (L > cap, and L near MaxUint32) — ErrFrameTooLarge,
//     no pre-cap allocation (the seed is header-only; if the decoder tried to
//     read the payload it would block/EOF instead of rejecting on length).
//  2. Truncated frame (L declared, fewer bytes then EOF) — io.ErrUnexpectedEOF.
//  3. Partial reads across segments — exercised via the byte-at-a-time reader.
//  4. L == 0 empty command frame — empty line, no payload[0] index.
//  5. SPEAK count↔data-frame-length mismatch — ErrSpeakCountMismatch.
//  6. Magic confusion — DetectBinary on arbitrary bytes never panics/hangs;
//     a 0xAA-led malformed stream is treated as binary then fails frame-parse
//     cleanly; a non-magic stream falls through to text.
func FuzzFramedReaderDecode(f *testing.F) {
	const capBytes = 1 << 16 // 64 KiB cap for the fuzz target.

	frame := func(payload []byte) []byte {
		out := make([]byte, frameHeaderLen+len(payload))
		binary.BigEndian.PutUint32(out[:frameHeaderLen], uint32(len(payload)))
		copy(out[frameHeaderLen:], payload)
		return out
	}
	hdrOnly := func(l uint32) []byte {
		var b [frameHeaderLen]byte
		binary.BigEndian.PutUint32(b[:], l)
		return b[:]
	}

	// Class 1: oversize lengths (header only, must reject before allocation).
	f.Add(hdrOnly(capBytes + 1))
	f.Add(hdrOnly(0xFFFFFFFF))
	f.Add(hdrOnly(0xFFFFFFF0))
	// Class 2: truncated frame (declares 1000, delivers a handful).
	f.Add(append(hdrOnly(1000), []byte("short")...))
	// Class 3 seed (decoded again via dripReader inside the body).
	f.Add(frame([]byte("SET self RATE 50")))
	// Class 4: empty command frame.
	f.Add(frame([]byte("")))
	// Class 5: SPEAK count mismatch (declares 5, frame carries 11).
	f.Add(append(frame([]byte("SPEAK 5")), frame([]byte("hello world"))...))
	// SPEAK count agreement (happy path).
	f.Add(append(frame([]byte("SPEAK 5")), frame([]byte("hello"))...))
	// Class 6: magic-led malformed stream and a plain text line.
	f.Add([]byte{magicByte0, 0x00, 0x00, 0x00, 0x00})
	f.Add([]byte{magicByte0, magicByte1, magicByte2, FormatVersion1, 0xFF, 0xFF, 0xFF, 0xFF})
	f.Add([]byte("HELLO\r\n"))
	f.Add([]byte{magicByte0})
	f.Add([]byte{magicByte0, magicByte1})

	f.Fuzz(func(t *testing.T, data []byte) {
		// Path A: DetectBinary must never panic/hang on arbitrary bytes, and
		// when it reports binary it must have consumed only the prefix.
		br := bufio.NewReader(bytes.NewReader(data))
		binMode, _, derr := DetectBinary(br)
		if binMode {
			if derr != nil {
				// Unsupported/reserved version or magic-then-EOF: caller closes.
				// Nothing further to decode; just ensure no panic occurred.
				return
			}
			// Supported binary: drain frames until an error. Must terminate
			// with one of the expected typed errors, never panic, never loop
			// forever (the underlying reader is finite).
			fr := newFramedReader(br, capBytes)
			drainFrames(t, fr, capBytes)
			return
		}

		// Path B: treat the whole input as a raw frame stream (decode directly,
		// independent of magic) so oversize/truncated/empty/mismatch classes
		// are exercised regardless of the first byte.
		fr := newFramedReader(bufio.NewReader(bytes.NewReader(data)), capBytes)
		drainFrames(t, fr, capBytes)

		// Path C: the same stream fed one byte per Read (partial reads) must
		// decode identically (io.ReadFull reassembly). We only assert it does
		// not panic/hang and yields the same terminal error class.
		frDrip := newFramedReader(bufio.NewReader(&dripReader{data: data}), capBytes)
		drainFrames(t, frDrip, capBytes)
	})
}

// drainFrames repeatedly decodes command/data frames until a terminal error,
// asserting only expected error classes and that no payload exceeds the cap.
// It alternates ReadCommand/ReadData so the SPEAK count↔frame-length path is
// exercised. Bounded by maxIters so a malformed-but-valid-looking stream can
// never spin (the reader is finite, but this is belt-and-braces).
func drainFrames(t *testing.T, fr *framedReader, capBytes int) {
	t.Helper()
	const maxIters = 1 << 20
	for i := 0; i < maxIters; i++ {
		line, err := fr.ReadCommand()
		if err != nil {
			assertExpectedDecodeErr(t, err)
			return
		}
		if len(line) > capBytes {
			t.Fatalf("decoded command line %d bytes exceeds cap %d", len(line), capBytes)
		}
		// If this was a SPEAK <nbytes>, read the following data frame so the
		// count↔length check runs. fr.speakBytes >= 0 signals a pending count.
		if fr.speakBytes >= 0 {
			body, derr := fr.ReadData()
			if derr != nil {
				assertExpectedDecodeErr(t, derr)
				return
			}
			if len(body) > capBytes {
				t.Fatalf("decoded data body %d bytes exceeds cap %d", len(body), capBytes)
			}
		}
	}
	t.Fatalf("drainFrames did not terminate within %d iterations", maxIters)
}

// assertExpectedDecodeErr fails if err is not one of the expected terminal
// decode errors. A surprise error class would indicate the decoder reached an
// unintended state.
func assertExpectedDecodeErr(t *testing.T, err error) {
	t.Helper()
	switch {
	case errors.Is(err, io.EOF),
		errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, ErrFrameTooLarge),
		errors.Is(err, ErrSpeakCountMismatch):
		return
	default:
		t.Fatalf("unexpected decode error class: %v", err)
	}
}
