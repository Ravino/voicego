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

// Reader reads SSIP commands. Command lines are terminated by CRLF. SPEAK data
// blocks are terminated by a line containing a single ".". Lines inside the
// data block whose first byte is "." have one leading "." stripped (dot-stuff
// escape, identical to SMTP/NNTP).
//
// Reader is not safe for concurrent use by multiple goroutines; one Reader
// belongs to one session goroutine.
type Reader struct {
	br *bufio.Reader
}

// NewReader wraps a bufio.Reader with SSIP framing.
func NewReader(br *bufio.Reader) *Reader { return &Reader{br: br} }

// ReadCommand returns one command line with CR/LF trimmed. Returns
// ErrConnClosed (wrapping io.EOF semantics) on a clean EOF boundary. Trimming
// happens in place against the bufio buffer to avoid the per-call
// strings.TrimRight allocation that the AUDIT flagged on the hot path.
func (r *Reader) ReadCommand() (string, error) {
	line, err := r.br.ReadSlice('\n')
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
	end := len(line)
	for end > 0 && (line[end-1] == '\n' || line[end-1] == '\r') {
		end--
	}
	// ReadSlice returns a slice into bufio's internal buffer; calling
	// string() copies the bytes out. The buffer is reused on the next
	// Read, so the returned string is independent of subsequent reads.
	return string(line[:end]), nil
}

// ReadData reads a SPEAK data block (lines until a single "."). Returns the
// decoded UTF-8 text (dot-stuffing removed). Returns ErrConnClosed on a clean
// EOF boundary before the terminating ".".
func (r *Reader) ReadData() (string, error) {
	var sb strings.Builder
	first := true
	for {
		line, err := r.br.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) == 0 {
				return "", ErrConnClosed
			}
			return "", err
		}
		end := len(line)
		for end > 0 && (line[end-1] == '\n' || line[end-1] == '\r') {
			end--
		}
		trimmed := line[:end]
		if len(trimmed) == 1 && trimmed[0] == '.' {
			return sb.String(), nil
		}
		if len(trimmed) > 0 && trimmed[0] == '.' {
			trimmed = trimmed[1:]
		}
		if !first {
			sb.WriteByte('\n')
		}
		sb.Write(trimmed)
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
