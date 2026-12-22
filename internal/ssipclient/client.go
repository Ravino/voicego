// Package ssipclient implements the read-only SSIP client used by voicego ctl
// (ADR-0017 report §6). It can only write a fixed allowlist of introspection
// verbs; SET, SPEAK and every other mutating verb are refused locally before
// anything reaches the wire. It never imports internal/server.
package ssipclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultDialTimeout is the UNIX socket dial timeout (report §6.1).
	DefaultDialTimeout = 500 * time.Millisecond
	// DefaultTimeout is the overall session deadline (report §6.1).
	DefaultTimeout = 2 * time.Second
	// MaxLineBytes is the maximum accepted response line length, excluding the
	// line terminator.
	MaxLineBytes = 64 << 10
	// MaxResponseLines bounds one reply's lines (continuations, final line
	// and skipped async-event lines). Sized for large engine catalogs such as
	// real X-VOICES replies.
	MaxResponseLines = 100000
	// MaxResponseBytes bounds the total payload read for one reply (line text
	// without terminators), including skipped async events. Together with
	// MaxResponseLines it caps retained reply memory at MaxResponseBytes of
	// line text plus at most MaxResponseLines slice headers; exceeding either
	// bound fails with ErrProtocol instead of buffering without limit.
	MaxResponseBytes = 8 << 20
	// maxSanitizedMessage caps per-verb error text shown to the operator.
	maxSanitizedMessage = 256
)

// Sentinel error kinds. Callers map ErrUnavailable/ErrTimeout to a runtime
// precondition failure and ErrProtocol/ErrNotAllowed to operational failures.
var (
	ErrUnavailable = errors.New("ssip: daemon socket unavailable")
	ErrTimeout     = errors.New("ssip: timed out")
	ErrProtocol    = errors.New("ssip: protocol error")
	ErrNotAllowed  = errors.New("ssip: command refused by read-only allowlist")
)

// Error carries a classifiable client failure. Is matches both Kind and Err.
type Error struct {
	Kind error
	Verb string
	Msg  string
	Err  error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	if e.Kind != nil {
		b.WriteString(e.Kind.Error())
	}
	if e.Verb != "" {
		b.WriteString(" [")
		b.WriteString(e.Verb)
		b.WriteString("]")
	}
	if e.Msg != "" {
		b.WriteString(": ")
		b.WriteString(e.Msg)
	}
	if e.Err != nil && (e.Msg == "" || !strings.Contains(e.Msg, e.Err.Error())) {
		b.WriteString(": ")
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

// Unwrap exposes the underlying error.
func (e *Error) Unwrap() error { return e.Err }

// Is supports errors.Is(err, ErrTimeout/ErrUnavailable/...) and wrapped errors.
func (e *Error) Is(target error) bool {
	if e == nil {
		return false
	}
	if target == e.Kind {
		return true
	}
	return errors.Is(e.Err, target)
}

func errOf(kind error, verb, msg string, err error) *Error {
	return &Error{Kind: kind, Verb: verb, Msg: msg, Err: err}
}

// readOnlyVerbs is the complete allowlist of SSIP verbs the client may write
// (report §6.1). LIST and GET additionally require an argument check.
var readOnlyVerbs = map[string]bool{
	"HELLO":          true,
	"QUIT":           true,
	"BYE":            true,
	"X-CAPABILITIES": true,
	"X-ENGINES":      true,
	"X-LANGUAGES":    true,
	"X-VOICES":       true,
	"LIST":           true,
	"GET":            true,
}

var listArgs = map[string]bool{
	"OUTPUT_MODULES":   true,
	"MODULES":          true,
	"SYNTHESIS_VOICES": true,
}

var getArgs = map[string]bool{
	"OUTPUT_MODULE": true,
	"LANGUAGE":      true,
	"VOICE":         true,
	"RATE":          true,
	"PITCH":         true,
	"VOLUME":        true,
	"PUNCTUATION":   true,
}

// DefaultGETParams is the fixed GET query order used for live session defaults.
var DefaultGETParams = []string{
	"OUTPUT_MODULE", "LANGUAGE", "VOICE", "RATE", "PITCH", "VOLUME", "PUNCTUATION",
}

// Client is a read-only SSIP client bound to one UNIX socket.
type Client struct {
	SocketPath  string
	DialTimeout time.Duration
	Timeout     time.Duration
}

// New returns a Client with the default timeouts.
func New(socketPath string) *Client {
	return &Client{
		SocketPath:  socketPath,
		DialTimeout: DefaultDialTimeout,
		Timeout:     DefaultTimeout,
	}
}

// Capabilities is the parsed X-CAPABILITIES reply.
type Capabilities struct {
	Version                string      `json:"version,omitempty"`
	Framings               []string    `json:"framings,omitempty"`
	BinaryFramingSupported bool        `json:"binary_framing_supported,omitempty"`
	BinaryFormatVersion    int         `json:"binary_format_version,omitempty"`
	MaxFrameSize           int         `json:"max_frame_size,omitempty"`
	Transports             []Transport `json:"transports,omitempty"`
	MTLS                   bool        `json:"mtls"`
	Engines                []string    `json:"engines,omitempty"`
	Extensions             []string    `json:"extensions,omitempty"`
}

// Transport is one "transport: <name>; tls=<bool>" capability line.
type Transport struct {
	Name string `json:"name"`
	TLS  bool   `json:"tls"`
}

// Engine is one X-ENGINES entry.
type Engine struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	Default bool   `json:"default,omitempty"`
}

// Language is one X-LANGUAGES entry.
type Language struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// Voice is one X-VOICES entry.
type Voice struct {
	Name   string `json:"name"`
	Gender string `json:"gender"`
	Lazy   bool   `json:"lazy,omitempty"`
}

// SynthesisVoice is one LIST SYNTHESIS_VOICES entry.
type SynthesisVoice struct {
	Name     string `json:"name"`
	Language string `json:"language,omitempty"`
	Variant  string `json:"variant,omitempty"`
}

// Snapshot is the live read-only view gathered over one SSIP session.
type Snapshot struct {
	SocketPath      string            `json:"socket_path,omitempty"`
	QueriedAt       time.Time         `json:"queried_at"`
	RequestedEngine string            `json:"requested_engine,omitempty"`
	Capabilities    Capabilities      `json:"capabilities"`
	Engines         []Engine          `json:"engines"`
	OutputModules   []string          `json:"output_modules"`
	Languages       []Language        `json:"languages"`
	Voices          []Voice           `json:"voices"`
	SynthesisVoices []SynthesisVoice  `json:"synthesis_voices"`
	Defaults        map[string]string `json:"defaults"`
	Errors          map[string]string `json:"errors,omitempty"`
}

// Options tunes Snapshot queries.
type Options struct {
	// Engine restricts X-LANGUAGES and X-VOICES to one engine (for
	// "ctl voices <engine>"). Empty queries the session's current engine.
	Engine string
	// NoDefaults skips the GET default-parameter queries.
	NoDefaults bool
}

// Snapshot performs the fixed read-only transcript (HELLO, X-CAPABILITIES,
// X-ENGINES, LIST OUTPUT_MODULES, X-LANGUAGES, X-VOICES, LIST
// SYNTHESIS_VOICES, GET defaults, QUIT) and parses the replies. Per-verb 4xx/5xx
// replies are recorded in Snapshot.Errors and do not abort the transcript.
func (c *Client) Snapshot(ctx context.Context, opts Options) (*Snapshot, error) {
	if c == nil {
		return nil, errOf(ErrOperational, "", "nil client", nil)
	}
	snap := &Snapshot{
		SocketPath:      c.SocketPath,
		QueriedAt:       time.Now().UTC(),
		RequestedEngine: opts.Engine,
		Engines:         []Engine{},
		OutputModules:   []string{},
		Languages:       []Language{},
		Voices:          []Voice{},
		SynthesisVoices: []SynthesisVoice{},
		Defaults:        map[string]string{},
	}
	err := c.run(ctx, func(s *session) error {
		if _, err := s.do("HELLO"); err != nil {
			return err
		}
		if rep, err := s.do("X-CAPABILITIES"); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError("X-CAPABILITIES", msg)
		} else {
			snap.Capabilities = parseCapabilities(rep.Continuations)
		}
		if rep, err := s.do("X-ENGINES"); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError("X-ENGINES", msg)
		} else {
			snap.Engines = parseEngines(rep.Continuations)
		}
		if rep, err := s.do("LIST", "OUTPUT_MODULES"); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			// Older daemons only honour LIST MODULES; treat that as equivalent.
			snap.recordError("LIST OUTPUT_MODULES", msg)
			if rep2, err2 := s.do("LIST", "MODULES"); err2 != nil {
				return err2
			} else if msg2, bad2 := perVerbError(rep2); !bad2 {
				delete(snap.Errors, "LIST OUTPUT_MODULES")
				snap.OutputModules = parseNameList(rep2.Continuations)
			} else {
				snap.recordError("LIST MODULES", msg2)
			}
		} else {
			snap.OutputModules = parseNameList(rep.Continuations)
		}
		langArgs := []string{}
		voiceArgs := []string{}
		if opts.Engine != "" {
			langArgs = []string{opts.Engine}
			voiceArgs = []string{opts.Engine}
		}
		if rep, err := s.do("X-LANGUAGES", langArgs...); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError(cmdKey("X-LANGUAGES", langArgs), msg)
		} else {
			snap.Languages = parseLanguages(rep.Continuations)
		}
		if rep, err := s.do("X-VOICES", voiceArgs...); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError(cmdKey("X-VOICES", voiceArgs), msg)
		} else {
			snap.Voices = parseVoices(rep.Continuations)
		}
		if rep, err := s.do("LIST", "SYNTHESIS_VOICES"); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError("LIST SYNTHESIS_VOICES", msg)
		} else {
			snap.SynthesisVoices = parseSynthesisVoices(rep.Continuations)
		}
		if !opts.NoDefaults {
			for _, p := range DefaultGETParams {
				rep, err := s.do("GET", p)
				if err != nil {
					return err
				}
				if msg, bad := perVerbError(rep); bad {
					snap.recordError("GET "+p, msg)
					continue
				}
				val := ""
				if len(rep.Continuations) > 0 {
					val = strings.TrimSpace(rep.Continuations[0])
				}
				snap.Defaults[p] = val
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// Voices queries only the per-engine/current-engine voice and language tables
// (HELLO, X-LANGUAGES [engine], X-VOICES [engine], QUIT).
func (c *Client) Voices(ctx context.Context, engine string) (*Snapshot, error) {
	if c == nil {
		return nil, errOf(ErrOperational, "", "nil client", nil)
	}
	snap := &Snapshot{
		SocketPath:      c.SocketPath,
		QueriedAt:       time.Now().UTC(),
		RequestedEngine: engine,
		Engines:         []Engine{},
		OutputModules:   []string{},
		Languages:       []Language{},
		Voices:          []Voice{},
		SynthesisVoices: []SynthesisVoice{},
		Defaults:        map[string]string{},
	}
	args := []string{}
	if engine != "" {
		args = []string{engine}
	}
	err := c.run(ctx, func(s *session) error {
		if _, err := s.do("HELLO"); err != nil {
			return err
		}
		if rep, err := s.do("X-LANGUAGES", args...); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError(cmdKey("X-LANGUAGES", args), msg)
		} else {
			snap.Languages = parseLanguages(rep.Continuations)
		}
		if rep, err := s.do("X-VOICES", args...); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError(cmdKey("X-VOICES", args), msg)
		} else {
			snap.Voices = parseVoices(rep.Continuations)
		}
		if rep, err := s.do("LIST", "SYNTHESIS_VOICES"); err != nil {
			return err
		} else if msg, bad := perVerbError(rep); bad {
			snap.recordError("LIST SYNTHESIS_VOICES", msg)
		} else {
			snap.SynthesisVoices = parseSynthesisVoices(rep.Continuations)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// ErrOperational marks a local/operational failure (not a wire class).
var ErrOperational = errors.New("ssip: operational failure")

func (s *Snapshot) recordError(key, msg string) {
	if s.Errors == nil {
		s.Errors = make(map[string]string)
	}
	s.Errors[key] = msg
}

// run opens the connection, executes fn, sends QUIT best-effort, and closes.
func (c *Client) run(ctx context.Context, fn func(*session) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(c.SocketPath) == "" {
		return errOf(ErrUnavailable, "", "no UNIX socket configured", nil)
	}
	if err := ctx.Err(); err != nil {
		return errOf(ErrOperational, "", "context cancelled", err)
	}
	dialTimeout := c.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = DefaultDialTimeout
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	d := net.Dialer{Timeout: dialTimeout}
	// Bound dialing by both the dial timeout and the overall deadline.
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := d.DialContext(dialCtx, "unix", c.SocketPath)
	if err != nil {
		if isTimeoutErr(err) || errors.Is(dialCtx.Err(), context.DeadlineExceeded) {
			return errOf(ErrTimeout, "dial", "connecting to "+c.SocketPath, err)
		}
		// A missing or refusing socket means the daemon is unavailable; other
		// dial failures remain operational but are surfaced the same way.
		return errOf(ErrUnavailable, "dial", "connecting to "+c.SocketPath, err)
	}
	defer conn.Close()

	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return errOf(ErrOperational, "", "set deadline", err)
	}
	// Cancel the connection promptly if the caller's context ends before the
	// deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	s := &session{
		br:     bufio.NewReaderSize(conn, 4096),
		bw:     bufio.NewWriter(conn),
		client: c,
	}
	ferr := fn(s)
	// Best-effort QUIT; never mask the primary error.
	if ferr == nil {
		if _, qerr := s.do("QUIT"); qerr != nil {
			// A missing QUIT acknowledgement does not invalidate data already
			// received, but a timeout/protocol error during QUIT is benign on
			// shutdown; close follows.
			_ = qerr
		}
	}
	return ferr
}

type session struct {
	br     *bufio.Reader
	bw     *bufio.Writer
	client *Client
}

func (s *session) do(verb string, args ...string) (*Reply, error) {
	line, err := formatCommand(verb, args...)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(s.bw, line+"\n"); err != nil {
		return nil, wrapIO(verb, "write", err)
	}
	if err := s.bw.Flush(); err != nil {
		return nil, wrapIO(verb, "flush", err)
	}
	rep, err := readReply(s.br, verb)
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// formatCommand validates verb/args against the read-only allowlist and
// renders one SSIP command line. Nothing outside the allowlist can be written.
func formatCommand(verb string, args ...string) (string, error) {
	if err := validateCommand(verb, args); err != nil {
		return "", err
	}
	if len(args) == 0 {
		return verb, nil
	}
	return verb + " " + strings.Join(args, " "), nil
}

func validateCommand(verb string, args []string) error {
	if verb == "" || strings.ContainsAny(verb, " \t\r\n\x00") {
		return errOf(ErrNotAllowed, sanitizeWire(verb), "malformed verb", nil)
	}
	if !readOnlyVerbs[verb] {
		return errOf(ErrNotAllowed, verb, "verb is not in the read-only allowlist", nil)
	}
	for _, a := range args {
		if !safeArg(a) {
			return errOf(ErrNotAllowed, verb, fmt.Sprintf("unsafe argument %q", sanitizeWire(a)), nil)
		}
	}
	switch verb {
	case "HELLO", "QUIT", "BYE", "X-CAPABILITIES", "X-ENGINES":
		if len(args) != 0 {
			return errOf(ErrNotAllowed, verb, "takes no arguments", nil)
		}
	case "LIST":
		if len(args) == 0 {
			return errOf(ErrNotAllowed, verb, "missing list argument", nil)
		}
		if !listArgs[args[0]] {
			return errOf(ErrNotAllowed, verb, fmt.Sprintf("LIST %s is not allowed", sanitizeWire(args[0])), nil)
		}
		switch args[0] {
		case "OUTPUT_MODULES", "MODULES":
			if len(args) != 1 {
				return errOf(ErrNotAllowed, verb, fmt.Sprintf("LIST %s takes no further arguments", args[0]), nil)
			}
		case "SYNTHESIS_VOICES":
			if len(args) > 3 {
				return errOf(ErrNotAllowed, verb, "LIST SYNTHESIS_VOICES takes at most language and variant", nil)
			}
		}
	case "GET":
		if len(args) != 1 || !getArgs[args[0]] {
			got := ""
			if len(args) > 0 {
				got = sanitizeWire(args[0])
			}
			return errOf(ErrNotAllowed, verb, fmt.Sprintf("GET %s is not allowed", got), nil)
		}
	case "X-LANGUAGES":
		if len(args) > 1 {
			return errOf(ErrNotAllowed, verb, "takes at most one engine argument", nil)
		}
	case "X-VOICES":
		if len(args) > 2 {
			return errOf(ErrNotAllowed, verb, "takes at most engine and language arguments", nil)
		}
	}
	return nil
}

// safeArg accepts one whitespace-free SSIP token with no control characters.
func safeArg(a string) bool {
	if a == "" || len(a) > 128 {
		return false
	}
	for i := 0; i < len(a); i++ {
		c := a[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

// Reply is one parsed SSIP reply (continuation lines plus final line).
type Reply struct {
	Code          int
	Continuations []string
	Final         string
	Lines         int
}

// perVerbError classifies 4xx/5xx replies as a sanitized per-verb error.
func perVerbError(rep *Reply) (string, bool) {
	if rep == nil {
		return "", false
	}
	if rep.Code >= 400 {
		msg := sanitizeMessage(rep.Final)
		if msg == "" {
			msg = fmt.Sprintf("SSIP error %d", rep.Code)
		}
		return fmt.Sprintf("%d %s", rep.Code, msg), true
	}
	if rep.Code < 200 || rep.Code >= 300 {
		return sanitizeMessage(rep.Final), true
	}
	return "", false
}

func readReply(br *bufio.Reader, verb string) (*Reply, error) {
	return readReplyLimited(br, verb, MaxResponseLines, MaxResponseBytes)
}

func readReplyLimited(br *bufio.Reader, verb string, maxLines, maxBytes int) (*Reply, error) {
	rep := &Reply{}
	seenFinal := false
	totalBytes := 0
	nextLine := func() (string, error) {
		if rep.Lines >= maxLines {
			return "", errOf(ErrProtocol, verb, fmt.Sprintf("response exceeds %d lines", maxLines), nil)
		}
		line, err := readLine(br)
		if err != nil {
			return "", wrapIO(verb, "read", err)
		}
		totalBytes += len(line)
		if totalBytes > maxBytes {
			return "", errOf(ErrProtocol, verb, fmt.Sprintf("response exceeds %d bytes", maxBytes), nil)
		}
		rep.Lines++
		return line, nil
	}
	for !seenFinal {
		line, err := nextLine()
		if err != nil {
			return nil, err
		}
		code, sep, text, ok := splitStatusLine(line)
		if !ok {
			return nil, errOf(ErrProtocol, verb, "malformed reply line "+strconv.Quote(sanitizeMessage(line)), nil)
		}
		if code >= 700 && code < 800 {
			// Asynchronous event: skip it. Multi-line events use a matching
			// continuation delimiter; consume them without counting them as
			// the command reply.
			if sep == '-' {
				for {
					ev, err := nextLine()
					if err != nil {
						return nil, err
					}
					c2, sep2, _, ok2 := splitStatusLine(ev)
					if !ok2 {
						continue
					}
					if c2 == code && sep2 == ' ' {
						break
					}
				}
			}
			continue
		}
		if sep == '-' {
			rep.Continuations = append(rep.Continuations, text)
			continue
		}
		rep.Code = code
		rep.Final = text
		seenFinal = true
	}
	return rep, nil
}

// readLine reads one LF- or CRLF-terminated line with a hard 64 KiB limit.
func readLine(br *bufio.Reader) (string, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > MaxLineBytes+2 {
			return "", errOf(ErrProtocol, "", fmt.Sprintf("line exceeds %d bytes", MaxLineBytes), nil)
		}
		buf = append(buf, frag...)
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) == 0 {
				return "", err
			}
			break
		}
		return "", err
	}
	line := strings.TrimSuffix(string(buf), "\n")
	line = strings.TrimSuffix(line, "\r")
	if len(line) > MaxLineBytes {
		return "", errOf(ErrProtocol, "", fmt.Sprintf("line exceeds %d bytes", MaxLineBytes), nil)
	}
	return line, nil
}

func splitStatusLine(line string) (code int, sep byte, text string, ok bool) {
	if len(line) < 4 {
		return 0, 0, "", false
	}
	for i := 0; i < 3; i++ {
		if line[i] < '0' || line[i] > '9' {
			return 0, 0, "", false
		}
	}
	sep = line[3]
	if sep != ' ' && sep != '-' {
		return 0, 0, "", false
	}
	n, err := strconv.Atoi(line[:3])
	if err != nil {
		return 0, 0, "", false
	}
	return n, sep, line[4:], true
}

func wrapIO(verb, op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrProtocol) || errors.Is(err, ErrNotAllowed) {
		var e *Error
		if errors.As(err, &e) {
			return e
		}
		return err
	}
	if isTimeoutErr(err) || errors.Is(err, context.DeadlineExceeded) {
		return errOf(ErrTimeout, verb, op, err)
	}
	return errOf(ErrProtocol, verb, op, err)
}

func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// sanitizeWire replaces control characters (including CR/LF) with spaces for
// safe display.
func sanitizeWire(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func sanitizeMessage(s string) string {
	s = strings.TrimSpace(sanitizeWire(s))
	if len(s) > maxSanitizedMessage {
		s = s[:maxSanitizedMessage] + "..."
	}
	return s
}

func cmdKey(verb string, args []string) string {
	if len(args) == 0 {
		return verb
	}
	return verb + " " + strings.Join(args, " ")
}

// parseCapabilities decodes X-CAPABILITIES continuation lines.
func parseCapabilities(lines []string) Capabilities {
	var caps Capabilities
	for _, raw := range lines {
		key, val, ok := strings.Cut(raw, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "version":
			caps.Version = val
		case "framing":
			fields := strings.Split(val, ";")
			name := strings.TrimSpace(fields[0])
			if name == "" {
				continue
			}
			caps.Framings = append(caps.Framings, name)
			if name == "binary" {
				caps.BinaryFramingSupported = true
				for _, f := range fields[1:] {
					f = strings.TrimSpace(f)
					k, v, ok := strings.Cut(f, "=")
					if !ok {
						continue
					}
					switch strings.TrimSpace(k) {
					case "format":
						if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
							caps.BinaryFormatVersion = n
						}
					case "max_frame_size":
						if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
							caps.MaxFrameSize = n
						}
					}
				}
			}
		case "transport":
			parts := strings.Split(val, ";")
			t := Transport{Name: strings.TrimSpace(parts[0])}
			for _, p := range parts[1:] {
				k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.TrimSpace(k) == "tls" {
					t.TLS = strings.EqualFold(strings.TrimSpace(v), "true")
				}
			}
			if t.Name != "" {
				caps.Transports = append(caps.Transports, t)
			}
		case "mtls":
			caps.MTLS = strings.EqualFold(val, "true")
		case "engine":
			if val != "" {
				caps.Engines = append(caps.Engines, val)
			}
		case "extension":
			if val != "" {
				caps.Extensions = append(caps.Extensions, val)
			}
		}
	}
	return caps
}

func parseEngines(lines []string) []Engine {
	out := make([]Engine, 0, len(lines))
	for _, raw := range lines {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		e := Engine{Name: fields[0], Enabled: true}
		for _, f := range fields[1:] {
			switch f {
			case "enabled":
				e.Enabled = true
			case "disabled":
				e.Enabled = false
			case "default":
				e.Default = true
			}
		}
		out = append(out, e)
	}
	return out
}

func parseNameList(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, raw := range lines {
		name := strings.TrimSpace(raw)
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

func parseLanguages(lines []string) []Language {
	out := make([]Language, 0, len(lines))
	for _, raw := range lines {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		code := fields[0]
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), code))
		if name == "" {
			name = code
		}
		out = append(out, Language{Code: code, Name: name})
	}
	return out
}

func parseVoices(lines []string) []Voice {
	out := make([]Voice, 0, len(lines))
	for _, raw := range lines {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		v := Voice{Name: fields[0], Gender: "unknown"}
		if len(fields) >= 2 {
			v.Gender = fields[1]
		}
		for _, f := range fields[2:] {
			if f == "lazy" {
				v.Lazy = true
			}
		}
		out = append(out, v)
	}
	return out
}

func parseSynthesisVoices(lines []string) []SynthesisVoice {
	out := make([]SynthesisVoice, 0, len(lines))
	for _, raw := range lines {
		parts := strings.Split(raw, "\t")
		if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
			continue
		}
		v := SynthesisVoice{Name: strings.TrimSpace(parts[0])}
		if len(parts) > 1 && parts[1] != "none" {
			v.Language = strings.TrimSpace(parts[1])
		}
		if len(parts) > 2 && parts[2] != "none" {
			v.Variant = strings.TrimSpace(parts[2])
		}
		out = append(out, v)
	}
	return out
}
