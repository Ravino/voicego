package ssip

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

// ErrConnClosed is returned by Reader methods when the underlying connection
// returned io.EOF on a clean boundary. Callers use errors.Is(err, ErrConnClosed)
// to distinguish a normal close from a partial-read error.
var ErrConnClosed = errors.New("ssip: connection closed")

// ErrLineTooLong is returned by a limited Reader when a text line exceeds its
// configured maximum length. The connection is unrecoverable and the caller
// closes it (same over-long-line policy as the legacy bufio.ErrBufferFull
// rejection).
var ErrLineTooLong = errors.New("ssip: line exceeds max frame size")

// ErrDataTooLarge is returned by ReadData when a text-mode SPEAK data block's
// total decoded size exceeds the configured max data bytes. Like
// ErrLineTooLong the stream position is inside a data block, so the caller
// logs and closes the connection rather than resynchronising.
var ErrDataTooLarge = errors.New("ssip: data block exceeds max data bytes")

// Reader reads SSIP commands. Command lines are terminated by CRLF. SPEAK data
// blocks are terminated by a line containing a single ".". Lines inside the
// data block whose first byte is "." have one leading "." stripped (dot-stuff
// escape, identical to SMTP/NNTP).
//
// Reader is not safe for concurrent use by multiple goroutines; one Reader
// belongs to one session goroutine.
type Reader struct {
	br *bufio.Reader
	// maxLine is the maximum text-line length (content bytes, excluding the
	// CR/LF terminator) when the Reader was created with NewReaderLimited.
	// 0 preserves the legacy single-ReadSlice behaviour: a line longer than
	// the bufio buffer surfaces bufio.ErrBufferFull.
	maxLine int
	// maxData is the maximum total decoded size (bytes) of one SPEAK data
	// block returned by ReadData, including embedded newlines inserted between
	// lines and after dot-unstuffing. <=0 disables the separate total cap (the
	// per-line maxLine bound still applies).
	maxData int
}

// NewReader wraps a bufio.Reader with SSIP framing. A line longer than the
// bufio buffer returns bufio.ErrBufferFull (legacy behaviour).
func NewReader(br *bufio.Reader) *Reader { return &Reader{br: br} }

// NewReaderLimited wraps a bufio.Reader with SSIP framing and a bound (in
// bytes) on a single text line. Lines longer than the bufio buffer are
// accumulated across bufio.ErrBufferFull fragments up to maxLine content
// bytes; a longer line returns ErrLineTooLong. maxLine <= 0 selects legacy
// NewReader behaviour.
func NewReaderLimited(br *bufio.Reader, maxLine int) *Reader {
	return &Reader{br: br, maxLine: maxLine}
}

// NewReaderLimitedWithMaxData is NewReaderLimited plus a total bound (in
// bytes) on a decoded SPEAK data block read by ReadData. maxData <= 0 leaves
// the total unbounded (only the per-line maxLine cap applies). The session
// uses this with [ssip.limits].max_data_bytes so a multi-line text SPEAK body
// cannot grow the daemon's memory without bound.
func NewReaderLimitedWithMaxData(br *bufio.Reader, maxLine, maxData int) *Reader {
	return &Reader{br: br, maxLine: maxLine, maxData: maxData}
}

// trimLineEnd returns the length of b after trimming trailing CR/LF bytes.
func trimLineEnd(b []byte) int {
	end := len(b)
	for end > 0 && (b[end-1] == '\n' || b[end-1] == '\r') {
		end--
	}
	return end
}

// readRawLine returns one complete line (including its trailing '\n' when
// present). In limited mode fragments from bufio.ErrBufferFull are
// accumulated up to r.maxLine content bytes.
func (r *Reader) readRawLine() ([]byte, error) {
	line, err := r.br.ReadSlice('\n')
	if err == nil {
		if r.maxLine > 0 && trimLineEnd(line) > r.maxLine {
			return nil, ErrLineTooLong
		}
		return line, nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) || r.maxLine <= 0 {
		return line, err
	}
	// A fragment has no delimiter; allow up to maxLine content bytes plus two
	// bytes of slack so a CRLF split across fragments is not misclassified.
	buf := make([]byte, 0, len(line)+64)
	buf = append(buf, line...)
	for {
		if len(buf) > r.maxLine+2 {
			return nil, ErrLineTooLong
		}
		frag, ferr := r.br.ReadSlice('\n')
		if ferr == nil {
			if len(buf)+len(frag) > r.maxLine+2 {
				return nil, ErrLineTooLong
			}
			buf = append(buf, frag...)
			if trimLineEnd(buf) > r.maxLine {
				return nil, ErrLineTooLong
			}
			return buf, nil
		}
		if errors.Is(ferr, bufio.ErrBufferFull) {
			if len(buf)+len(frag) > r.maxLine+2 {
				return nil, ErrLineTooLong
			}
			buf = append(buf, frag...)
			continue
		}
		// Partial line followed by EOF/error: preserve the legacy error class
		// (io.EOF on a partial line, not ErrConnClosed).
		return buf, ferr
	}
}

// ReadCommand returns one command line with CR/LF trimmed. Returns
// ErrConnClosed (wrapping io.EOF semantics) on a clean EOF boundary. Trimming
// happens in place against the bufio buffer to avoid the per-call
// strings.TrimRight allocation that the AUDIT flagged on the hot path.
func (r *Reader) ReadCommand() (string, error) {
	line, err := r.readRawLine()
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return "", ErrConnClosed
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			// Line longer than the buffer; surface a typed error so
			// callers can reject without dropping the connection in
			// an indistinguishable I/O error.
			return "", err
		}
		return "", err
	}
	end := trimLineEnd(line)
	// ReadSlice returns a slice into bufio's internal buffer; calling
	// string() copies the bytes out. The buffer is reused on the next
	// Read, so the returned string is independent of subsequent reads.
	return string(line[:end]), nil
}

// ReadData reads a SPEAK data block (lines until a single "."). Returns the
// decoded UTF-8 text (dot-stuffing removed). Returns ErrConnClosed on a clean
// EOF boundary before the terminating ".". When the Reader has a total
// maxData bound and the decoded block would exceed it, returns
// ErrDataTooLarge before appending the over-cap line.
func (r *Reader) ReadData() (string, error) {
	var sb strings.Builder
	first := true
	total := 0
	for {
		line, err := r.readRawLine()
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				return "", ErrConnClosed
			}
			return "", err
		}
		end := trimLineEnd(line)
		trimmed := line[:end]
		if len(trimmed) == 1 && trimmed[0] == '.' {
			return sb.String(), nil
		}
		if len(trimmed) > 0 && trimmed[0] == '.' {
			trimmed = trimmed[1:]
		}
		add := len(trimmed)
		if !first {
			add++ // the '\n' separator inserted between lines
		}
		if r.maxData > 0 && total+add > r.maxData {
			return "", ErrDataTooLarge
		}
		if !first {
			sb.WriteByte('\n')
		}
		sb.Write(trimmed)
		total += add
		first = false
	}
}

// SplitCommand splits a command line into the verb and remaining args. The
// verb is upper-cased; args are kept as-is.
func SplitCommand(line string) (string, []string) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", nil
	}
	verb := strings.ToUpper(fields[0])
	return verb, fields[1:]
}
