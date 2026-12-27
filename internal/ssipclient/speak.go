package ssipclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// MaxTextBytes is the maximum accepted utterance size (after the CLI
	// strips one trailing stdin newline). It matches the daemon default
	// [ssip.limits].max_data_bytes (internal/config/types.go
	// DefaultMaxDataBytes).
	MaxTextBytes = 4 << 20
	// MaxDataLineBytes is the maximum encoded SPEAK data line length on the wire,
	// excluding the CR/LF terminator. It matches the daemon default
	// max_frame_size (internal/config/types.go DefaultMaxFrameSize); a text
	// line whose first byte is '.' is dot-stuffed and therefore one byte
	// longer on the wire, leaving MaxDataLineBytes-1 bytes of content. The daemon
	// closes the connection on ErrLineTooLong, so an over-cap line is rejected
	// locally as an invalid request before connecting.
	MaxDataLineBytes = 1 << 20
	// DefaultCommandTimeout bounds one handshake command/reply exchange.
	DefaultCommandTimeout = 2 * time.Second
	// speakWriteTimeoutPerMiB is added to the SPEAK write deadline for each
	// MiB of dot-stuffed data. A full 4 MiB utterance takes measurably longer
	// than a handshake reply on a loaded host (and under the race detector);
	// the reply/wait deadlines remain the base timeout, and a caller context
	// deadline still caps the write in setDeadline.
	speakWriteTimeoutPerMiB = 2 * time.Second
	// cancelDrainTimeout bounds the best-effort CANCEL/QUIT cleanup after a
	// context timeout, cancellation or signal.
	cancelDrainTimeout = 500 * time.Millisecond
	// MaxEvents bounds retained/observed 7xx event frames for one wait.
	MaxEvents = 10000
)

// Additional error kinds for the narrow write client.
var (
	// ErrInvalid reports a locally invalid speak request (exit 2).
	ErrInvalid = errors.New("ssip: invalid speak request")
	// ErrRejected reports a non-2xx SSIP reply or unexpected status code.
	ErrRejected = errors.New("ssip: command rejected")
	// ErrCanceled reports a 703 CANCELED terminal event.
	ErrCanceled = errors.New("ssip: message canceled")
)

// Speaker is a narrow SSIP write client for one SPEAK operation. It may write
// only the fixed verbs HELLO, SET, SPEAK, CANCEL and QUIT; it does not replace
// or widen the read-only Client allowlist.
type Speaker struct {
	SocketPath     string
	DialTimeout    time.Duration
	CommandTimeout time.Duration
}

// NewSpeaker returns a Speaker with default timeouts.
func NewSpeaker(socketPath string) *Speaker {
	return &Speaker{
		SocketPath:     socketPath,
		DialTimeout:    DefaultDialTimeout,
		CommandTimeout: DefaultCommandTimeout,
	}
}

// Request describes one utterance and the session settings to apply before it.
type Request struct {
	Text     string
	Engine   string
	Language string
	Voice    string
	Rate     *int
	Pitch    *int
	Volume   *int
	// Priority is one of important, message, text, notification or progress.
	// Empty selects message (the daemon default).
	Priority string
}

// Event is one 7xx notification frame observed for the spoken message.
type Event struct {
	Code      int    `json:"code"`
	MessageID uint64 `json:"message_id"`
	ClientID  uint64 `json:"client_id,omitempty"`
	IndexMark string `json:"index_mark,omitempty"`
	Tag       string `json:"tag,omitempty"`
}

// Result reports the admitted message and its lifecycle events up to the
// terminal 702 END (or 703 CANCELED alongside ErrCanceled).
type Result struct {
	MessageID uint64  `json:"message_id"`
	Events    []Event `json:"events,omitempty"`
}

var validPriorities = map[string]bool{
	"important": true, "message": true, "text": true, "notification": true, "progress": true,
}

// ValidateRequest checks local request constraints without touching the wire.
func ValidateRequest(req *Request) error {
	if req == nil {
		return errOf(ErrInvalid, "", "missing request", nil)
	}
	if req.Priority == "" {
		req.Priority = "message"
	}
	req.Priority = strings.ToLower(strings.TrimSpace(req.Priority))
	if !validPriorities[req.Priority] {
		return errOf(ErrInvalid, "SET", fmt.Sprintf("invalid priority %q (want important, message, text, notification or progress)", sanitizeWire(req.Priority)), nil)
	}
	if req.Text == "" {
		return errOf(ErrInvalid, "SPEAK", "empty text", nil)
	}
	if len(req.Text) > MaxTextBytes {
		return errOf(ErrInvalid, "SPEAK", fmt.Sprintf("text exceeds %d bytes", MaxTextBytes), nil)
	}
	if err := validateTextLines(req.Text); err != nil {
		return err
	}
	if strings.TrimSpace(req.Text) == "" {
		return errOf(ErrInvalid, "SPEAK", "text is whitespace-only", nil)
	}
	if !utf8.ValidString(req.Text) {
		return errOf(ErrInvalid, "SPEAK", "text is not valid UTF-8", nil)
	}
	for i := 0; i < len(req.Text); i++ {
		if req.Text[i] == 0 {
			return errOf(ErrInvalid, "SPEAK", "text contains a NUL byte", nil)
		}
	}
	for _, field := range []struct {
		param string
		value string
		// text settings may contain spaces; rate/pitch/volume are checked below
	}{
		{"OUTPUT_MODULE", req.Engine},
		{"LANGUAGE", req.Language},
		{"SYNTHESIS_VOICE", req.Voice},
	} {
		if err := validateSetValue(field.param, field.value); err != nil {
			return err
		}
	}
	for _, n := range []struct {
		param string
		v     *int
	}{
		{"RATE", req.Rate},
		{"PITCH", req.Pitch},
		{"VOLUME", req.Volume},
	} {
		if n.v != nil && (*n.v < -100 || *n.v > 100) {
			return errOf(ErrInvalid, "SET", fmt.Sprintf("%s %d out of range [-100,100]", n.param, *n.v), nil)
		}
	}
	return nil
}

// validateTextLines rejects any SPEAK data line whose wire form (including
// dot-stuffing) would exceed the daemon's per-line cap.
func validateTextLines(text string) error {
	for _, line := range strings.Split(text, "\n") {
		wireLen := len(line)
		if strings.HasPrefix(line, ".") {
			wireLen++
		}
		if wireLen > MaxDataLineBytes {
			return errOf(ErrInvalid, "SPEAK", fmt.Sprintf("text line exceeds %d bytes", MaxDataLineBytes), nil)
		}
	}
	return nil
}

func validateSetValue(param, value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) == "" {
		return errOf(ErrInvalid, "SET", fmt.Sprintf("%s value is whitespace-only", param), nil)
	}
	if !utf8.ValidString(value) {
		return errOf(ErrInvalid, "SET", fmt.Sprintf("%s value is not valid UTF-8", param), nil)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return errOf(ErrInvalid, "SET", fmt.Sprintf("%s value contains a control character", param), nil)
		}
	}
	return nil
}

// quoteSetValue preserves a value whose first and last bytes are double
// quotes, which the server's unquote would otherwise strip.
func quoteSetValue(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return `"` + v + `"`
	}
	return v
}

// speakWriteTimeout scales the SPEAK data-write deadline for large payloads
// while leaving the reply and wait deadlines bounded by the base command
// timeout.
func speakWriteTimeout(base time.Duration, dataLen int) time.Duration {
	if base <= 0 {
		base = DefaultCommandTimeout
	}
	if dataLen <= 0 {
		return base
	}
	return base + time.Duration(dataLen/(1<<20))*speakWriteTimeoutPerMiB
}

// Speak connects to the daemon, applies settings, queues the text and waits
// for the message's terminal event. On context cancellation or deadline it
// sends CANCEL self and performs a bounded drain before closing.
func (s *Speaker) Speak(ctx context.Context, req Request) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateRequest(&req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.SocketPath) == "" {
		return nil, errOf(ErrUnavailable, "", "no UNIX socket configured", nil)
	}
	if err := ctx.Err(); err != nil {
		return nil, contextFailure(ctx, "connect", err)
	}
	dialTimeout := s.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	cmdTimeout := s.CommandTimeout
	if cmdTimeout <= 0 {
		cmdTimeout = DefaultCommandTimeout
	}
	d := net.Dialer{Timeout: dialTimeout}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := d.DialContext(dialCtx, "unix", s.SocketPath)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(dialCtx.Err(), context.DeadlineExceeded) {
			return nil, errOf(ErrTimeout, "dial", "connecting to "+s.SocketPath, err)
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errOf(ErrOperational, "dial", "canceled", err)
		}
		return nil, errOf(ErrUnavailable, "dial", "connecting to "+s.SocketPath, err)
	}
	defer conn.Close()

	sp := &speakerConn{
		conn:        conn,
		br:          bufio.NewReaderSize(conn, 4096),
		bw:          bufio.NewWriterSize(conn, 4096),
		cmdTimeout:  cmdTimeout,
		ctx:         ctx,
		atBoundary:  true,
		cancelDrain: cancelDrainTimeout,
	}
	stop := context.AfterFunc(ctx, sp.signalCancel)
	defer stop()

	fail := func(verb string, err error) (*Result, error) {
		// Preserve context classification (timeout vs signal/cancel).
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = contextFailure(ctx, verb, ctxErr)
		}
		// A handshake timeout (not the caller's context) is still a timeout.
		if errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			err = errOf(ErrTimeout, verb, errMessage(err, "timed out"), err)
		}
		// Only send CANCEL while the wire is at a command boundary (not in
		// the middle of a partially written SPEAK data block). Rejections and
		// protocol errors get a best-effort QUIT instead.
		if sp.atBoundary {
			stop()
			sp.beginCleanup()
			if errors.Is(err, ErrTimeout) || ctx.Err() != nil {
				sp.cancelAndQuit(0)
			} else {
				sp.quitBestEffort()
			}
			sp.atBoundary = false
		}
		return nil, err
	}

	if err := sp.simpleCommand("HELLO", "HELLO", 200, false); err != nil {
		return fail("HELLO", err)
	}
	if err := sp.simpleCommand("SET", "SET self NOTIFICATION all on", 220, true); err != nil {
		return fail("SET", err)
	}
	type setOp struct {
		param string
		value string
	}
	var sets []setOp
	if req.Engine != "" {
		sets = append(sets, setOp{"OUTPUT_MODULE", req.Engine})
	}
	if req.Language != "" {
		sets = append(sets, setOp{"LANGUAGE", req.Language})
	}
	if req.Voice != "" {
		sets = append(sets, setOp{"SYNTHESIS_VOICE", req.Voice})
	}
	if req.Rate != nil {
		sets = append(sets, setOp{"RATE", strconv.Itoa(*req.Rate)})
	}
	if req.Pitch != nil {
		sets = append(sets, setOp{"PITCH", strconv.Itoa(*req.Pitch)})
	}
	if req.Volume != nil {
		sets = append(sets, setOp{"VOLUME", strconv.Itoa(*req.Volume)})
	}
	sets = append(sets, setOp{"PRIORITY", req.Priority})
	for _, op := range sets {
		line := "SET self " + op.param + " " + quoteSetValue(op.value)
		if err := sp.simpleCommand("SET", line, 0, true); err != nil {
			return fail("SET", err)
		}
	}

	// Send SPEAK and its dot-stuffed CRLF data block as one flush. The
	// connection is not at a command boundary until the terminator is fully
	// written, so cancellation interrupts by closing rather than injecting a
	// command into the data stream.
	sp.atBoundary = false
	data := encodeSpeakData(req.Text)
	if err := sp.setDeadline(speakWriteTimeout(cmdTimeout, len(data))); err != nil {
		return fail("SPEAK", errOf(ErrProtocol, "SPEAK", "set deadline", err))
	}
	if _, err := io.WriteString(sp.bw, "SPEAK\r\n"); err != nil {
		sp.atBoundary = false
		return fail("SPEAK", wrapIO("SPEAK", "write", err))
	}
	if _, err := sp.bw.Write(data); err != nil {
		sp.atBoundary = false
		return fail("SPEAK", wrapIO("SPEAK", "write", err))
	}
	if err := sp.bw.Flush(); err != nil {
		sp.atBoundary = false
		return fail("SPEAK", wrapIO("SPEAK", "flush", err))
	}
	sp.atBoundary = true

	if err := sp.setDeadline(cmdTimeout); err != nil {
		return fail("SPEAK", errOf(ErrProtocol, "SPEAK", "set deadline", err))
	}
	rep, err := readReplyLimited(sp.br, "SPEAK", MaxResponseLines, MaxResponseBytes)
	if err != nil {
		return fail("SPEAK", err)
	}
	if rep.Code != 230 {
		if rep.Code < 200 || rep.Code >= 300 {
			msg, _ := perVerbError(rep)
			if msg == "" {
				msg = fmt.Sprintf("SSIP reply %d", rep.Code)
			}
			return fail("SPEAK", errOf(ErrRejected, "SPEAK", msg, nil))
		}
		return fail("SPEAK", errOf(ErrProtocol, "SPEAK", fmt.Sprintf("unexpected reply %d %s (want 230)", rep.Code, sanitizeMessage(rep.Final)), nil))
	}

	// The queued reply carries the message id as its first continuation.
	if err := sp.setDeadline(cmdTimeout); err != nil {
		return fail("SPEAK", errOf(ErrProtocol, "SPEAK", "set deadline", err))
	}
	rep, err = readReplyLimited(sp.br, "SPEAK", MaxResponseLines, MaxResponseBytes)
	if err != nil {
		return fail("SPEAK", err)
	}
	if rep.Code != 225 {
		if rep.Code < 200 || rep.Code >= 300 {
			msg, _ := perVerbError(rep)
			if msg == "" {
				msg = fmt.Sprintf("SSIP reply %d", rep.Code)
			}
			return fail("SPEAK", errOf(ErrRejected, "SPEAK", msg, nil))
		}
		return fail("SPEAK", errOf(ErrProtocol, "SPEAK", fmt.Sprintf("unexpected reply %d %s (want 225)", rep.Code, sanitizeMessage(rep.Final)), nil))
	}
	msgID, err := parseQueuedID(rep)
	if err != nil {
		return fail("SPEAK", err)
	}

	// Wait for the terminal event. No command deadline applies here; the
	// caller's context (when it has a deadline or --timeout) governs the wait.
	if err := sp.setWaitDeadline(); err != nil {
		return fail("SPEAK", errOf(ErrProtocol, "SPEAK", "set deadline", err))
	}
	res := &Result{MessageID: msgID}
	frames := 0
	for {
		ev, err := sp.readEvent()
		if err != nil {
			// Timeout, context cancellation or read/protocol failure while
			// waiting: cancel the active message before closing.
			stop()
			sp.beginCleanup()
			sp.cancelAndQuit(msgID)
			sp.atBoundary = false
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, contextFailure(ctx, "SPEAK", ctxErr)
			}
			if errors.Is(err, ErrTimeout) {
				return nil, errOf(ErrTimeout, "SPEAK", "waiting for message end", err)
			}
			return nil, err
		}
		frames++
		if frames > MaxEvents {
			stop()
			sp.beginCleanup()
			sp.cancelAndQuit(msgID)
			return nil, errOf(ErrProtocol, "SPEAK", fmt.Sprintf("event stream exceeds %d frames", MaxEvents), nil)
		}
		if ev.MessageID != msgID && !(ev.MessageID == 0 && (ev.Event.Code == 702 || ev.Event.Code == 703)) {
			continue
		}
		res.Events = append(res.Events, ev.Event)
		switch ev.Event.Code {
		case 702:
			stop()
			sp.beginCleanup()
			sp.quitBestEffort()
			sp.atBoundary = false
			return res, nil
		case 703:
			stop()
			sp.beginCleanup()
			sp.quitBestEffort()
			sp.atBoundary = false
			tag := "CANCELED"
			if ev.Event.Tag != "" {
				tag = ev.Event.Tag
			}
			return res, errOf(ErrCanceled, "SPEAK", fmt.Sprintf("message %d canceled (703 %s)", msgID, sanitizeMessage(tag)), nil)
		}
	}
}

func errMessage(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	var e *Error
	if errors.As(err, &e) && e.Msg != "" {
		return e.Msg
	}
	if msg := err.Error(); msg != "" {
		return msg
	}
	return fallback
}

// contextFailure classifies a caller context error: deadlines map to exit 4
// (ErrTimeout), signal cancellation to exit 1 (ErrOperational).
func contextFailure(ctx context.Context, verb string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return errOf(ErrTimeout, verb, "timed out", err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return errOf(ErrOperational, verb, "canceled", err)
	}
	return wrapIO(verb, "context", err)
}

type speakerConn struct {
	conn        net.Conn
	br          *bufio.Reader
	bw          *bufio.Writer
	cmdTimeout  time.Duration
	ctx         context.Context
	atBoundary  bool
	cancelDrain time.Duration

	// deadlineMu serializes the context-cancellation deadline callback with
	// normal command deadlines and cleanup, so a late callback cannot cut a
	// bounded CANCEL/QUIT drain short.
	deadlineMu     sync.Mutex
	cancelSignaled bool
	cleanup        bool
}

// signalCancel wakes blocked I/O when the caller's context is canceled or its
// deadline expires, unless cleanup has already begun.
func (sp *speakerConn) signalCancel() {
	sp.deadlineMu.Lock()
	defer sp.deadlineMu.Unlock()
	if sp.cleanup {
		return
	}
	sp.cancelSignaled = true
	_ = sp.conn.SetDeadline(time.Now())
}

// beginCleanup stops the cancellation callback from overriding the fresh
// bounded deadlines that CANCEL/QUIT cleanup installs.
func (sp *speakerConn) beginCleanup() {
	sp.deadlineMu.Lock()
	sp.cleanup = true
	sp.deadlineMu.Unlock()
}

func (sp *speakerConn) setDeadline(timeout time.Duration) error {
	sp.deadlineMu.Lock()
	defer sp.deadlineMu.Unlock()
	if sp.cancelSignaled && !sp.cleanup {
		return sp.conn.SetDeadline(time.Now())
	}
	d := time.Now().Add(timeout)
	if dl, ok := sp.ctx.Deadline(); ok && dl.Before(d) {
		d = dl
	}
	return sp.conn.SetDeadline(d)
}

func (sp *speakerConn) setWaitDeadline() error {
	sp.deadlineMu.Lock()
	defer sp.deadlineMu.Unlock()
	if sp.cancelSignaled && !sp.cleanup {
		return sp.conn.SetDeadline(time.Now())
	}
	if dl, ok := sp.ctx.Deadline(); ok {
		return sp.conn.SetDeadline(dl)
	}
	return sp.conn.SetDeadline(time.Time{})
}

// simpleCommand writes one CRLF-terminated command and reads its reply. When
// expect > 0 the exact code is required; expect == 0 accepts any 2xx.
func (sp *speakerConn) simpleCommand(verb, line string, expect int, accept2xx bool) error {
	if err := sp.setDeadline(sp.cmdTimeout); err != nil {
		return errOf(ErrProtocol, verb, "set deadline", err)
	}
	if _, err := io.WriteString(sp.bw, line+"\r\n"); err != nil {
		return wrapIO(verb, "write", err)
	}
	if err := sp.bw.Flush(); err != nil {
		return wrapIO(verb, "flush", err)
	}
	rep, err := readReplyLimited(sp.br, verb, MaxResponseLines, MaxResponseBytes)
	if err != nil {
		return err
	}
	if rep.Code >= 200 && rep.Code < 300 {
		if expect > 0 && rep.Code != expect {
			return errOf(ErrProtocol, verb, fmt.Sprintf("unexpected reply %d %s (want %d)", rep.Code, sanitizeMessage(rep.Final), expect), nil)
		}
		if expect > 0 || accept2xx {
			return nil
		}
		return errOf(ErrProtocol, verb, fmt.Sprintf("unexpected reply %d %s", rep.Code, sanitizeMessage(rep.Final)), nil)
	}
	msg, _ := perVerbError(rep)
	if msg == "" {
		msg = fmt.Sprintf("SSIP reply %d %s", rep.Code, sanitizeMessage(rep.Final))
	}
	return errOf(ErrRejected, verb, msg, nil)
}

func parseQueuedID(rep *Reply) (uint64, error) {
	for _, c := range rep.Continuations {
		s := strings.TrimSpace(c)
		if s == "" {
			continue
		}
		id, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, errOf(ErrProtocol, "SPEAK", "invalid message id continuation "+strconv.Quote(sanitizeMessage(c)), nil)
		}
		return id, nil
	}
	return 0, errOf(ErrProtocol, "SPEAK", "225 reply missing message id", nil)
}

// encodeSpeakData renders the dot-stuffed CRLF data block. Splitting on '\n'
// preserves embedded newlines (the server joins lines with '\n') and any
// line whose first byte is '.' gets one leading dot.
func encodeSpeakData(text string) []byte {
	var b bytes.Buffer
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, ".") {
			b.WriteByte('.')
		}
		b.WriteString(line)
		b.WriteString("\r\n")
	}
	b.WriteString(".\r\n")
	return b.Bytes()
}

type observedEvent struct {
	Event
}

// readEvent reads one 7xx event frame, consuming all continuation lines. A
// single-line terminal event (702/703) is tolerated with MessageID 0 matching
// the sole outstanding message.
func (sp *speakerConn) readEvent() (observedEvent, error) {
	line, err := readLine(sp.br)
	if err != nil {
		return observedEvent{}, wrapIO("SPEAK", "read", err)
	}
	code, sep, text, ok := splitStatusLine(line)
	if !ok {
		return observedEvent{}, errOf(ErrProtocol, "SPEAK", "malformed event line "+strconv.Quote(sanitizeMessage(line)), nil)
	}
	if code < 700 || code >= 800 {
		return observedEvent{}, errOf(ErrProtocol, "SPEAK", fmt.Sprintf("unexpected frame %d while waiting for message end", code), nil)
	}
	if sep == ' ' {
		ev := Event{Code: code, Tag: sanitizeMessage(text)}
		if code != 702 && code != 703 {
			return observedEvent{}, errOf(ErrProtocol, "SPEAK", fmt.Sprintf("single-line event %d has no message id", code), nil)
		}
		return observedEvent{Event: ev}, nil
	}
	continuations := []string{text}
	for {
		next, err := readLine(sp.br)
		if err != nil {
			return observedEvent{}, wrapIO("SPEAK", "read", err)
		}
		c2, sep2, text2, ok2 := splitStatusLine(next)
		if !ok2 {
			return observedEvent{}, errOf(ErrProtocol, "SPEAK", "malformed event continuation "+strconv.Quote(sanitizeMessage(next)), nil)
		}
		if c2 != code {
			return observedEvent{}, errOf(ErrProtocol, "SPEAK", fmt.Sprintf("event %d continuation has code %d", code, c2), nil)
		}
		if sep2 == '-' {
			continuations = append(continuations, text2)
			if len(continuations) > 4 {
				return observedEvent{}, errOf(ErrProtocol, "SPEAK", "event frame has too many continuation lines", nil)
			}
			continue
		}
		ev := Event{Code: code, Tag: sanitizeMessage(text2)}
		id, perr := parseEventUint(continuations[0])
		if perr != nil {
			return observedEvent{}, errOf(ErrProtocol, "SPEAK", fmt.Sprintf("event %d has invalid message id", code), nil)
		}
		ev.MessageID = id
		if len(continuations) > 1 {
			cid, cerr := parseEventUint(continuations[1])
			if cerr != nil {
				return observedEvent{}, errOf(ErrProtocol, "SPEAK", fmt.Sprintf("event %d has invalid client id", code), nil)
			}
			ev.ClientID = cid
		}
		if len(continuations) > 2 {
			ev.IndexMark = sanitizeMessage(continuations[2])
		}
		return observedEvent{Event: ev}, nil
	}
}

func parseEventUint(s string) (uint64, error) {
	return strconv.ParseUint(strings.TrimSpace(s), 10, 64)
}

// quitBestEffort sends QUIT at a command boundary and closes without waiting
// for the acknowledgement. It must not extend an expired deadline.
func (sp *speakerConn) quitBestEffort() {
	_ = sp.conn.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := io.WriteString(sp.bw, "QUIT\r\n"); err == nil {
		_ = sp.bw.Flush()
	}
}

// cancelAndQuit sends CANCEL self and drains a bounded number of frames until
// the 213 acknowledgement and (when known) the message's terminal event have
// been seen. All I/O is bounded by cancelDrainTimeout, and errors are ignored
// because this runs on an error/cancel path.
func (sp *speakerConn) cancelAndQuit(msgID uint64) {
	deadline := time.Now().Add(sp.cancelDrain)
	_ = sp.conn.SetDeadline(deadline)
	if _, err := io.WriteString(sp.bw, "CANCEL self\r\n"); err != nil {
		sp.quitBestEffort()
		return
	}
	if err := sp.bw.Flush(); err != nil {
		sp.quitBestEffort()
		return
	}
	sawCancelReply := false
	sawTerminal := msgID == 0
	for i := 0; i < 64 && time.Now().Before(deadline); i++ {
		line, err := readLine(sp.br)
		if err != nil {
			break
		}
		code, sep, text, ok := splitStatusLine(line)
		if !ok {
			continue
		}
		if code >= 700 && code < 800 {
			if sep == '-' {
				// The first continuation is the message id; consume the rest of
				// the multi-line event frame and track a terminal 702/703.
				firstID, idErr := parseEventUint(text)
				for {
					nl, nerr := readLine(sp.br)
					if nerr != nil {
						break
					}
					_, nsep, _, nok := splitStatusLine(nl)
					if !nok {
						continue
					}
					if nsep == ' ' {
						if (code == 702 || code == 703) && idErr == nil && firstID == msgID {
							sawTerminal = true
						}
						break
					}
				}
			} else if code == 702 || code == 703 {
				// Single-line terminal event: tolerated for the sole
				// outstanding message (matching readEvent).
				sawTerminal = true
			}
			continue
		}
		if code == 213 {
			sawCancelReply = true
		}
		if sawCancelReply && sawTerminal {
			break
		}
	}
	_ = sp.conn.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if _, err := io.WriteString(sp.bw, "QUIT\r\n"); err == nil {
		_ = sp.bw.Flush()
	}
}
