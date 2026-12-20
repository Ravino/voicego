package ssip

import (
	"bufio"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// Writer wraps a buffered writer with SSIP framing. All responses are CRLF
// terminated. Multi-line responses use "CCC-" separator on continuation lines
// and "CCC " on the final line, matching the SSIP spec.
type Writer struct {
	mu sync.Mutex
	bw *bufio.Writer
}

func NewWriter(bw *bufio.Writer) *Writer { return &Writer{bw: bw} }

// SanitizeLine returns s safe to embed in one SSIP reply or event line:
// invalid UTF-8 is replaced with U+FFFD, CR/LF and C0 control characters
// (including TAB, and DEL) are replaced with spaces, and if maxRunes > 0 the
// result is truncated to at most maxRunes runes. An already-safe string is
// returned unchanged without allocating.
func SanitizeLine(s string, maxRunes int) string { return sanitizeLine(s, maxRunes, false) }

// sanitizeWireLine is the writer's defensive form: it drops CR/LF/C0 (and
// DEL) and repairs invalid UTF-8 but preserves TAB, which is a legitimate
// field separator in LIST SYNTHESIS_VOICES continuation lines. It does not
// truncate (static replies such as HELP must not be shortened).
func sanitizeWireLine(s string) string { return sanitizeLine(s, 0, true) }

func sanitizeLine(s string, maxRunes int, allowTab bool) string {
	if s == "" {
		return s
	}
	validUTF8 := utf8.ValidString(s)
	needsRewrite := !validUTF8
	if !needsRewrite {
		for i := 0; i < len(s); i++ {
			b := s[i]
			if b == 0x7f || (b < 0x20 && !(allowTab && b == '\t')) {
				needsRewrite = true
				break
			}
		}
	}
	if !needsRewrite && (maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes) {
		return s
	}
	if !validUTF8 {
		s = strings.ToValidUTF8(s, "�")
	}
	var b strings.Builder
	b.Grow(len(s))
	count := 0
	for _, r := range s {
		if maxRunes > 0 && count >= maxRunes {
			break
		}
		if r == 0x7f || (r < 0x20 && !(allowTab && r == '\t')) {
			r = ' '
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

// writeCodeLine writes "CCC<sep>text\r\n" without allocating for safe text.
// text is defensively sanitized so untrusted engine/catalog metadata can never
// break SSIP line framing or inject a forged reply line.
func writeCodeLine(bw *bufio.Writer, code int, sep byte, text string) error {
	text = sanitizeWireLine(text)
	var buf [16]byte
	p := strconv.AppendInt(buf[:0], int64(code), 10)
	p = append(p, sep)
	if _, err := bw.Write(p); err != nil {
		return err
	}
	if _, err := bw.WriteString(text); err != nil {
		return err
	}
	_, err := bw.WriteString("\r\n")
	return err
}

// writeCodeUintLine writes "CCC<sep>value\r\n" without allocating.
func writeCodeUintLine(bw *bufio.Writer, code int, sep byte, value uint64) error {
	var buf [48]byte
	p := strconv.AppendInt(buf[:0], int64(code), 10)
	p = append(p, sep)
	p = strconv.AppendUint(p, value, 10)
	p = append(p, '\r', '\n')
	_, err := bw.Write(p)
	return err
}

// Reply writes a single-line response. msg should already NOT have a leading
// code (the code is prepended automatically) and must not contain CRLF.
func (w *Writer) Reply(code int, msg string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := writeCodeLine(w.bw, code, ' ', msg); err != nil {
		return err
	}
	return w.bw.Flush()
}

// ReplyMulti writes a multi-line response. Each line in `lines` becomes a
// continuation line (CCC-<line>) followed by the final line (CCC <final>).
func (w *Writer) ReplyMulti(code int, lines []string, final string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, l := range lines {
		if err := writeCodeLine(w.bw, code, '-', l); err != nil {
			return err
		}
	}
	if err := writeCodeLine(w.bw, code, ' ', final); err != nil {
		return err
	}
	return w.bw.Flush()
}

// ReplyQueued writes the canonical SPEAK reply, including the message ID on a
// continuation line so libspeechd's get_param_int can parse it:
//
//	225-<id>\r\n
//	225 OK MESSAGE QUEUED\r\n
func (w *Writer) ReplyQueued(msgID uint64) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := writeCodeUintLine(w.bw, CodeOKMessageQueued, '-', msgID); err != nil {
		return err
	}
	if err := writeCodeLine(w.bw, CodeOKMessageQueued, ' ', "OK MESSAGE QUEUED"); err != nil {
		return err
	}
	return w.bw.Flush()
}

// Event writes an asynchronous SSIP notification (700-series). Format:
//
//	CCC-<msg_id>\r\n
//	CCC-<client_id>\r\n
//	[CCC-<index_mark>\r\n]   (only for INDEX MARK events)
//	CCC <TAG>\r\n
func (w *Writer) Event(code int, msgID, clientID uint64, indexMark string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := writeCodeUintLine(w.bw, code, '-', msgID); err != nil {
		return err
	}
	if err := writeCodeUintLine(w.bw, code, '-', clientID); err != nil {
		return err
	}
	if indexMark != "" {
		indexMark = sanitizeLine(indexMark, 0, false)
		var buf [16]byte
		p := strconv.AppendInt(buf[:0], int64(code), 10)
		p = append(p, '-')
		if _, err := w.bw.Write(p); err != nil {
			return err
		}
		if _, err := w.bw.WriteString(indexMark); err != nil {
			return err
		}
		if _, err := w.bw.WriteString("\r\n"); err != nil {
			return err
		}
	}
	if err := writeCodeLine(w.bw, code, ' ', eventTag(code)); err != nil {
		return err
	}
	return w.bw.Flush()
}

func eventTag(code int) string {
	switch code {
	case CodeEventIndexMark:
		return "INDEX MARK"
	case CodeEventBegin:
		return "BEGIN"
	case CodeEventEnd:
		return "END"
	case CodeEventCancelled:
		return "CANCELED"
	case CodeEventPaused:
		return "PAUSED"
	case CodeEventResumed:
		return "RESUMED"
	}
	return "EVENT"
}
