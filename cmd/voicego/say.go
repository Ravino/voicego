package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"voicego/internal/complete"
	"voicego/internal/configedit"
	"voicego/internal/ctl"
	"voicego/internal/ssipclient"
)

func init() {
	registerCommand("say", sayHandler)
	registerCompletionNode("say", sayCompletionNode)
}

// sayFlagSpec maps long say flags (without leading --) to whether they take a
// value. Completion builds its flag list from this same map.
var sayFlagSpec = map[string]bool{
	"engine":   true,
	"language": true,
	"voice":    true,
	"rate":     true,
	"pitch":    true,
	"volume":   true,
	"priority": true,
	"socket":   true,
	"timeout":  true,
	"json":     false,
	"quiet":    false,
	"color":    true,
	"no-color": false,
	"config":   true,
	"help":     false,
}

var sayCompletionPresentations = map[string]string{
	"engine":   "Output module / engine (SET OUTPUT_MODULE)",
	"language": "Language (SET LANGUAGE)",
	"voice":    "Synthesis voice (SET SYNTHESIS_VOICE)",
	"rate":     "Speech rate in [-100,100] (SET RATE)",
	"pitch":    "Pitch in [-100,100] (SET PITCH)",
	"volume":   "Volume in [-100,100] (SET VOLUME)",
	"priority": "Message priority: important, message, text, notification or progress",
	"socket":   "SSIP UNIX socket path (bypasses config resolution)",
	"timeout":  "Maximum wait for completion (duration, 0 = unbounded)",
	"json":     "Emit one JSON result object",
	"quiet":    "Suppress non-essential output",
	"color":    "Colorize output: auto, always or never",
	"no-color": "Disable color output (same as --color=never)",
	"config":   "Root config file path",
	"help":     "Show help",
}

type sayCLI struct {
	ctx  context.Context
	opts ctl.Options
}

func (c *sayCLI) out() io.Writer { return c.opts.Out }
func (c *sayCLI) errOut() io.Writer {
	if c.opts.Err == nil {
		return os.Stderr
	}
	return c.opts.Err
}

func (c *sayCLI) useColor() bool {
	if c.opts.Global.JSON {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(c.opts.Global.Color)) {
	case "always":
		return true
	case "never", "off", "false":
		return false
	}
	if c.opts.Getenv != nil && c.opts.Getenv("NO_COLOR") != "" {
		return false
	}
	return c.opts.StdoutTTY
}

func (c *sayCLI) style(code, text string) string {
	if !c.useColor() || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func sayUsagef(format string, args ...any) error {
	return &configedit.Error{Code: configedit.ExitUsage, Op: "say usage", Msg: fmt.Sprintf(format, args...)}
}

type sayInvocation struct {
	positionals []string
	literal     []bool
	values      map[string]string
	seen        map[string]bool
	order       map[string]int
	next        int
}

func parseSayBoolFlag(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	}
	return false, fmt.Errorf("invalid boolean")
}

func parseSayArgs(args []string) (*sayInvocation, error) {
	p := &sayInvocation{values: map[string]string{}, seen: map[string]bool{}, order: map[string]int{}}
	mark := func(name string) {
		p.order[name] = p.next
		p.next++
	}
	end := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if end {
			p.positionals = append(p.positionals, a)
			p.literal = append(p.literal, true)
			continue
		}
		if a == "--" {
			end = true
			continue
		}
		if a == "-h" {
			a = "--help"
		}
		if a == "" || a == "-" || !strings.HasPrefix(a, "-") {
			p.positionals = append(p.positionals, a)
			p.literal = append(p.literal, false)
			continue
		}
		if !strings.HasPrefix(a, "--") {
			return nil, sayUsagef("unknown flag %s", a)
		}
		name := strings.TrimPrefix(a, "--")
		inline := ""
		hasInline := false
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			inline = name[idx+1:]
			name = name[:idx]
			hasInline = true
		}
		takesValue, known := sayFlagSpec[name]
		if !known {
			return nil, sayUsagef("unknown flag --%s", name)
		}
		if takesValue {
			val := inline
			if !hasInline {
				if i+1 >= len(args) {
					return nil, sayUsagef("flag --%s requires a value", name)
				}
				i++
				val = args[i]
			}
			p.values[name] = val
			p.seen[name] = true
			mark(name)
			continue
		}
		if hasInline {
			b, err := parseSayBoolFlag(inline)
			if err != nil {
				return nil, sayUsagef("flag --%s does not take value %q", name, inline)
			}
			if b {
				p.values[name] = "true"
			} else {
				p.values[name] = "false"
			}
		} else {
			p.values[name] = "true"
		}
		p.seen[name] = true
		mark(name)
	}
	return p, nil
}

func (p *sayInvocation) bool(name string) bool {
	return p != nil && p.values[name] == "true"
}

func (p *sayInvocation) str(name string) string {
	if p == nil {
		return ""
	}
	return p.values[name]
}

func (p *sayInvocation) has(name string) bool {
	return p != nil && p.seen[name]
}

func applySayGlobals(p *sayInvocation, opts *ctl.Options) error {
	if p.has("json") {
		opts.Global.JSON = p.bool("json")
	}
	if p.has("quiet") {
		opts.Global.Quiet = p.bool("quiet")
	}
	// When both color flags are given, the last one on the command line wins.
	useColorFlag := p.has("color")
	if p.has("no-color") && (!p.has("color") || p.order["no-color"] > p.order["color"]) {
		useColorFlag = false
	}
	if p.has("color") {
		switch v := strings.ToLower(strings.TrimSpace(p.str("color"))); v {
		case "auto", "always", "never":
			if useColorFlag {
				opts.Global.Color = v
			}
		default:
			return sayUsagef("invalid --color value %q (want auto, never or always)", p.str("color"))
		}
	}
	if p.has("no-color") && !useColorFlag {
		if p.bool("no-color") {
			opts.Global.Color = "never"
		} else {
			opts.Global.Color = "auto"
		}
	}
	if p.has("config") {
		opts.Global.ConfigPath = p.str("config")
	}
	return nil
}

func (c *sayCLI) writeUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: voicego say [options] [--] [text...]

Speak text through the running voicego daemon and wait for it to finish.

Arguments:
  text...                  Text to speak (joined with spaces)
  -                        Read text from stdin (only when no text given)
  -- -                     Speak the literal text "-"

With no text arguments, stdin is read when it is not a terminal. One trailing
newline is stripped from stdin. Text must be non-empty and not whitespace-only,
valid UTF-8, contain no NUL bytes, be at most 4 MiB in total and have no line
longer than 1 MiB.

Options:
  --engine NAME            Output module / engine (SET OUTPUT_MODULE)
  --language LANG          Language (SET LANGUAGE)
  --voice NAME             Synthesis voice (SET SYNTHESIS_VOICE)
  --rate N                 Speech rate in [-100,100] (SET RATE)
  --pitch N                Pitch in [-100,100] (SET PITCH)
  --volume N               Volume in [-100,100] (SET VOLUME)
  --priority P             important|message|text|notification|progress (default message)
  --socket PATH            Use this SSIP UNIX socket (bypasses config resolution)
  --timeout DURATION       Bound the whole operation, including stdin/config (0 = unbounded)
  --json                   Emit one JSON result object
  --quiet                  Suppress non-essential output
  --color=MODE             auto | always | never
  --no-color               Disable color (same as --color=never)
  --config PATH            Root config file path
  -h, --help               Show help

Exit codes: 0 spoken, 1 SSIP error/canceled/interrupted, 2 usage/input or
missing config, 3 config validation, 4 daemon unavailable or timeout.
`)
}

// sayHandler is the top-level `voicego say` command.
func sayHandler(ctx context.Context, args []string, opts ctl.Options) int {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.In == nil {
		opts.In = strings.NewReader("")
	}
	if opts.Out == nil {
		opts.Out = os.Stdout
	}
	if opts.Err == nil {
		opts.Err = os.Stderr
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Global.Color == "" {
		opts.Global.Color = "auto"
	}
	sigCtx, sigStop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer sigStop()
	c := &sayCLI{ctx: sigCtx, opts: opts}

	p, err := parseSayArgs(args)
	if err != nil {
		return c.reportError(err)
	}
	if err := applySayGlobals(p, &c.opts); err != nil {
		return c.reportError(err)
	}
	if p.bool("help") {
		c.writeUsage(c.out())
		return 0
	}

	timeout, err := parseSayTimeout(p)
	if err != nil {
		return c.reportError(err)
	}
	// The timeout bounds the whole operation, including stdin input and
	// config/socket resolution, so install it before either can block.
	speakCtx := c.ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		speakCtx, cancel = context.WithTimeout(c.ctx, timeout)
		defer cancel()
	}
	c.ctx = speakCtx

	req, err := c.buildRequest(p)
	if err != nil {
		return c.reportError(err)
	}
	socket, err := c.resolveSocket(p)
	if err != nil {
		return c.reportError(err)
	}
	sp := ssipclient.NewSpeaker(socket)
	res, err := sp.Speak(speakCtx, req)
	if err != nil {
		return c.reportError(err)
	}
	if c.opts.Global.JSON {
		out := sayJSONResult{
			OK:        true,
			Status:    "ok",
			Engine:    req.Engine,
			Language:  req.Language,
			Voice:     req.Voice,
			Rate:      req.Rate,
			Pitch:     req.Pitch,
			Volume:    req.Volume,
			Priority:  req.Priority,
			MessageID: res.MessageID,
			Events:    res.Events,
		}
		enc := json.NewEncoder(c.out())
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			return c.reportError(&configedit.Error{Code: configedit.ExitOperational, Op: "output", Msg: "encode JSON output", Err: err})
		}
	}
	return 0
}

type sayJSONResult struct {
	OK        bool               `json:"ok"`
	Status    string             `json:"status"`
	Engine    string             `json:"engine,omitempty"`
	Language  string             `json:"language,omitempty"`
	Voice     string             `json:"voice,omitempty"`
	Rate      *int               `json:"rate,omitempty"`
	Pitch     *int               `json:"pitch,omitempty"`
	Volume    *int               `json:"volume,omitempty"`
	Priority  string             `json:"priority"`
	MessageID uint64             `json:"message_id"`
	Events    []ssipclient.Event `json:"events,omitempty"`
}

func (c *sayCLI) reportError(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	code := sayExitCode(err)
	if !c.opts.Global.Quiet {
		fmt.Fprintf(c.errOut(), "%s\n", c.style("31", "error: "+err.Error()))
	}
	return code
}

// sayContextError converts a canceled/expired context into an error whose
// sentinel matches the documented exit-code class: deadlines (exit 4) and
// signal/context cancellation (exit 1).
func sayContextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("timed out: %w", err)
	}
	return fmt.Errorf("canceled: %w", err)
}

func sayExitCode(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, ssipclient.ErrInvalid) {
		return configedit.ExitUsage
	}
	// Context expiry/cancellation outranks any error class wrapped beneath it
	// (for example config resolution returning an ExitOperational/Validation
	// error whose cause is context.DeadlineExceeded).
	if errors.Is(err, ssipclient.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return configedit.ExitRuntime
	}
	if errors.Is(err, context.Canceled) {
		return configedit.ExitOperational
	}
	var ce *configedit.Error
	if errors.As(err, &ce) {
		if ce.Code != 0 {
			return ce.Code
		}
		return configedit.ExitOperational
	}
	if errors.Is(err, ssipclient.ErrUnavailable) {
		return configedit.ExitRuntime
	}
	return configedit.ExitOperational
}

func (c *sayCLI) buildRequest(p *sayInvocation) (ssipclient.Request, error) {
	text, err := c.resolveText(p)
	if err != nil {
		return ssipclient.Request{}, err
	}
	// The default mirrors the daemon/stock speech-dispatcher MESSAGE default
	// (ADR-0002 §7.5).
	req := ssipclient.Request{
		Text:     text,
		Priority: "message",
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{
		{"engine", &req.Engine},
		{"language", &req.Language},
		{"voice", &req.Voice},
	} {
		if !p.has(f.name) {
			continue
		}
		v, verr := sayOptionValue(f.name, p.str(f.name))
		if verr != nil {
			return ssipclient.Request{}, verr
		}
		*f.dst = v
	}
	priority := "message"
	if p.has("priority") {
		v, verr := sayOptionValue("priority", p.str("priority"))
		if verr != nil {
			return ssipclient.Request{}, verr
		}
		priority = strings.ToLower(v)
	}
	switch priority {
	case "important", "message", "text", "notification", "progress":
		req.Priority = priority
	default:
		return ssipclient.Request{}, sayUsagef("invalid --priority %q (want important, message, text, notification or progress)", p.str("priority"))
	}
	for _, f := range []struct {
		name string
		dst  **int
	}{
		{"rate", &req.Rate},
		{"pitch", &req.Pitch},
		{"volume", &req.Volume},
	} {
		if !p.has(f.name) {
			continue
		}
		raw := strings.TrimSpace(p.str(f.name))
		n, perr := strconv.Atoi(raw)
		if perr != nil {
			return ssipclient.Request{}, sayUsagef("invalid --%s %q: want an integer in [-100,100]", f.name, p.str(f.name))
		}
		if n < -100 || n > 100 {
			return ssipclient.Request{}, sayUsagef("--%s %d out of range [-100,100]", f.name, n)
		}
		v := n
		*f.dst = &v
	}
	if err := ssipclient.ValidateRequest(&req); err != nil {
		return ssipclient.Request{}, err
	}
	return req, nil
}

func sayOptionValue(flag, raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", sayUsagef("--%s requires a non-empty value", flag)
	}
	if !utf8.ValidString(v) {
		return "", sayUsagef("--%s value is not valid UTF-8", flag)
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return "", sayUsagef("--%s value contains a control character", flag)
		}
	}
	return v, nil
}

func parseSayTimeout(p *sayInvocation) (time.Duration, error) {
	if !p.has("timeout") {
		return 0, nil
	}
	raw := strings.TrimSpace(p.str("timeout"))
	if raw == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, sayUsagef("invalid --timeout duration %q: %v", p.str("timeout"), err)
	}
	if d < 0 {
		return 0, sayUsagef("--timeout must not be negative (got %s)", p.str("timeout"))
	}
	return d, nil
}

func (c *sayCLI) resolveSocket(p *sayInvocation) (string, error) {
	if err := sayContextError(c.ctx); err != nil {
		return "", err
	}
	// --socket bypasses config/runtime resolution entirely.
	if p.has("socket") {
		v, err := sayOptionValue("socket", p.str("socket"))
		if err != nil {
			return "", err
		}
		return v, nil
	}
	socket, err := ctl.ResolveSaySocket(c.ctx, c.opts)
	if err != nil {
		if ctxErr := sayContextError(c.ctx); ctxErr != nil {
			return "", ctxErr
		}
		return "", err
	}
	return socket, nil
}

func (c *sayCLI) resolveText(p *sayInvocation) (string, error) {
	if len(p.positionals) > 0 {
		if len(p.positionals) == 1 && !p.literal[0] && p.positionals[0] == "-" {
			return c.readStdinText()
		}
		text := strings.Join(p.positionals, " ")
		if err := validateSayText(text); err != nil {
			return "", err
		}
		return text, nil
	}
	if c.opts.StdinTTY {
		return "", sayUsagef("no text given and stdin is a terminal (pass text, '-' or redirect stdin)")
	}
	return c.readStdinText()
}

func (c *sayCLI) readStdinText() (string, error) {
	if err := sayContextError(c.ctx); err != nil {
		return "", err
	}
	// Read up to MaxTextBytes plus room for one CRLF newline and one extra
	// byte so oversized input is still detected. The read runs in a goroutine
	// so signal cancellation or --timeout can unblock a stalled pipe; a
	// closable input is closed to release the reader.
	limit := ssipclient.MaxTextBytes + 3
	type stdinResult struct {
		data []byte
		err  error
	}
	done := make(chan stdinResult, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(c.opts.In, int64(limit)))
		done <- stdinResult{data: data, err: err}
	}()
	var res stdinResult
	select {
	case res = <-done:
	case <-c.ctx.Done():
		if closer, ok := c.opts.In.(io.Closer); ok {
			_ = closer.Close()
		}
		if ctxErr := sayContextError(c.ctx); ctxErr != nil {
			return "", ctxErr
		}
		return "", context.Canceled
	}
	if res.err != nil {
		if ctxErr := sayContextError(c.ctx); ctxErr != nil {
			return "", ctxErr
		}
		return "", &configedit.Error{Code: configedit.ExitOperational, Op: "stdin", Msg: "read stdin", Err: res.err}
	}
	data := res.data
	if len(data) > ssipclient.MaxTextBytes+2 {
		return "", sayUsagef("text exceeds %d bytes", ssipclient.MaxTextBytes)
	}
	text := string(data)
	if strings.HasSuffix(text, "\n") {
		text = strings.TrimSuffix(text, "\n")
		if strings.HasSuffix(text, "\r") {
			text = strings.TrimSuffix(text, "\r")
		}
	}
	if err := validateSayText(text); err != nil {
		return "", err
	}
	return text, nil
}

func validateSayText(text string) error {
	if len(text) > ssipclient.MaxTextBytes {
		return sayUsagef("text exceeds %d bytes", ssipclient.MaxTextBytes)
	}
	if !utf8.ValidString(text) {
		return sayUsagef("text is not valid UTF-8")
	}
	if strings.IndexByte(text, 0) >= 0 {
		return sayUsagef("text contains a NUL byte")
	}
	if strings.TrimSpace(text) == "" {
		return sayUsagef("text is whitespace-only")
	}
	return nil
}

// sayCompletionNode builds the completion grammar for `voicego say`.
func sayCompletionNode(opts ctl.Options) *complete.Node {
	keys := make([]string, 0, len(sayFlagSpec))
	for k := range sayFlagSpec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	flags := make([]complete.Flag, 0, len(keys))
	for _, name := range keys {
		f := complete.Flag{
			Name:        name,
			Description: sayCompletionPresentations[name],
			TakesValue:  sayFlagSpec[name],
		}
		if name == "help" {
			f.Short = "h"
		}
		switch name {
		case "priority":
			f.Value = &complete.Value{Candidates: []complete.Candidate{
				{Value: "important"}, {Value: "message"}, {Value: "text"},
				{Value: "notification"}, {Value: "progress"},
			}}
		case "color":
			f.Value = &complete.Value{Candidates: []complete.Candidate{
				{Value: "auto"}, {Value: "always"}, {Value: "never"},
			}}
		case "config":
			f.GlobalConfig = true
			f.Value = &complete.Value{File: true}
		}
		flags = append(flags, f)
	}
	return &complete.Node{
		Name:        "say",
		Description: "Speak text through the running voicego daemon",
		Flags:       flags,
		Positionals: []complete.Positional{{
			Name:        "text",
			Description: "Text to speak (joined with spaces)",
			Min:         0,
			Max:         -1,
		}},
	}
}
