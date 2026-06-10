package ssip

import (
	"bufio"
	"fmt"
	"strings"
	"sync"
)

// Writer wraps a buffered writer with SSIP framing. All responses are CRLF
// terminated. Multi-line responses use "CCC-" separator on continuation lines
// and "CCC " on the final line, matching the SSIP spec.
type Writer struct {
	mu sync.Mutex
	bw *bufio.Writer
}

func NewWriter(bw *bufio.Writer) *Writer { return &Writer{bw: bw} }

// Reply writes a single-line response. msg should already NOT have a leading
// code (the code is prepended automatically) and must not contain CRLF.
func (w *Writer) Reply(code int, msg string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := fmt.Fprintf(w.bw, "%d %s\r\n", code, msg)
	if err != nil {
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
		if _, err := fmt.Fprintf(w.bw, "%d-%s\r\n", code, l); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w.bw, "%d %s\r\n", code, final); err != nil {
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
	return w.ReplyMulti(CodeOKMessageQueued, []string{fmt.Sprintf("%d", msgID)}, "OK MESSAGE QUEUED")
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
	var b strings.Builder
	fmt.Fprintf(&b, "%d-%d\r\n", code, msgID)
	fmt.Fprintf(&b, "%d-%d\r\n", code, clientID)
	if indexMark != "" {
		fmt.Fprintf(&b, "%d-%s\r\n", code, indexMark)
	}
	fmt.Fprintf(&b, "%d %s\r\n", code, eventTag(code))
	if _, err := w.bw.WriteString(b.String()); err != nil {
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
