// Package ctl implements the voicego ctl command surface (ADR-0017 report
// §8.3): merged config/show/get, transactional set/unset/engine/endpoint
// edits via internal/configedit, read-only live SSIP views via
// internal/ssipclient, runtime.json status and verified SIGHUP reload via
// internal/ctlrt, and the interactive draft console.
package ctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
)

// Global holds flags accepted before or alongside the ctl command.
type Global struct {
	JSON       bool
	Quiet      bool
	Color      string // auto | never | always
	ConfigPath string
}

// Options carries I/O, environment injection and runtime test hooks.
type Options struct {
	In     io.Reader
	Out    io.Writer
	Err    io.Writer
	Getenv func(string) string
	Now    func() time.Time

	// Runtime verification hooks (tests use fake procfs/signaler).
	// EUID overrides os.Geteuid only when SetEUID is true, so tests can
	// exercise both root refusal (EUID 0, SetEUID true) and non-root policy.
	EUID     int
	SetEUID  bool
	SelfPID  int // 0 defaults to os.Getpid() inside ctlrt
	ProcRoot string
	Signaler ctlrt.Signaler

	// Editor runner; nil runs $VISUAL/$EDITOR as a subprocess.
	RunEditor func(ctx context.Context, editor, path string) error

	// TTY state. Non-TTY invocations never block on prompts.
	StdinTTY  bool
	StdoutTTY bool

	Version string
	Global  Global
}

func (o *Options) normalize() {
	if o.In == nil {
		o.In = strings.NewReader("")
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Err == nil {
		o.Err = io.Discard
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if !o.SetEUID {
		o.EUID = os.Geteuid()
	}
	if o.Global.Color == "" {
		o.Global.Color = "auto"
	}
}

// silentExit carries an exit code for commands that already printed their
// full result (for example a rejected reload printed as JSON).
type silentExit struct{ Code int }

func (e *silentExit) Error() string { return fmt.Sprintf("exit %d", e.Code) }

func exitCodeOf(err error) int {
	if err == nil {
		return configedit.ExitOK
	}
	var se *silentExit
	if errors.As(err, &se) {
		return se.Code
	}
	var ce *configedit.Error
	if errors.As(err, &ce) {
		if ce.Code != 0 {
			return ce.Code
		}
		return configedit.ExitOperational
	}
	var re *ctlrt.Error
	if errors.As(err, &re) {
		if re.Code != 0 {
			return re.Code
		}
		return configedit.ExitOperational
	}
	var se2 *ssipclient.Error
	if errors.As(err, &se2) {
		if errors.Is(err, ssipclient.ErrUnavailable) || errors.Is(err, ssipclient.ErrTimeout) {
			return configedit.ExitRuntime
		}
		return configedit.ExitOperational
	}
	return configedit.ExitOperational
}

func usagef(format string, args ...any) error {
	return &configedit.Error{Code: configedit.ExitUsage, Op: "usage", Msg: fmt.Sprintf(format, args...)}
}

func validationf(format string, args ...any) error {
	return &configedit.Error{Code: configedit.ExitValidation, Op: "ctl", Msg: fmt.Sprintf(format, args...)}
}

func runtimef(format string, args ...any) error {
	return &configedit.Error{Code: configedit.ExitRuntime, Op: "ctl", Msg: fmt.Sprintf(format, args...)}
}

func conflictf(format string, args ...any) error {
	return &configedit.Error{Code: configedit.ExitConflict, Op: "ctl", Msg: fmt.Sprintf(format, args...)}
}

// parsedFlags is the small interspersed-argument parser shared by ctl verbs.
type parsedFlags struct {
	positionals []string
	values      map[string]string
	seen        map[string]bool
}

// flagSpec maps a long flag name (without leading --) to whether it takes a
// value. aliases map alternate spellings to canonical names.
type flagSpec map[string]bool

type aliasMap map[string]string

func parseArgs(args []string, spec flagSpec, aliases aliasMap) (*parsedFlags, error) {
	p := &parsedFlags{values: map[string]string{}, seen: map[string]bool{}}
	end := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if end || a == "" || a == "-" || !strings.HasPrefix(a, "-") {
			p.positionals = append(p.positionals, a)
			continue
		}
		if a == "--" {
			end = true
			continue
		}
		if a == "-h" {
			a = "--help"
		}
		if !strings.HasPrefix(a, "--") {
			return nil, usagef("unknown flag %s", a)
		}
		name := strings.TrimPrefix(a, "--")
		inline := ""
		hasInline := false
		if idx := strings.IndexByte(name, '='); idx >= 0 {
			inline = name[idx+1:]
			name = name[:idx]
			hasInline = true
		}
		if canon, ok := aliases[name]; ok {
			name = canon
		}
		takesValue, known := spec[name]
		if !known {
			return nil, usagef("unknown flag --%s", name)
		}
		if takesValue {
			val := inline
			if !hasInline {
				if i+1 >= len(args) {
					return nil, usagef("flag --%s requires a value", name)
				}
				i++
				val = args[i]
			}
			p.values[name] = val
			p.seen[name] = true
			continue
		}
		if hasInline {
			switch strings.ToLower(inline) {
			case "true", "1", "yes":
				p.values[name] = "true"
			case "false", "0", "no":
				p.values[name] = "false"
			default:
				return nil, usagef("flag --%s does not take value %q", name, inline)
			}
		} else {
			p.values[name] = "true"
		}
		p.seen[name] = true
	}
	return p, nil
}

func (p *parsedFlags) bool(name string) bool {
	if p == nil {
		return false
	}
	return p.values[name] == "true"
}

func (p *parsedFlags) str(name string) string {
	if p == nil {
		return ""
	}
	return p.values[name]
}

func (p *parsedFlags) has(name string) bool {
	return p != nil && p.seen[name]
}

// style applies ANSI color only when allowed. Color never affects structure or
// labels, so output remains screen-reader friendly when disabled.
type style struct {
	enabled bool
}

func (s style) wrap(code, text string) string {
	if !s.enabled || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s style) err(text string) string  { return s.wrap("31", text) }
func (s style) warn(text string) string { return s.wrap("33", text) }
func (s style) ok(text string) string   { return s.wrap("32", text) }
func (s style) dim(text string) string  { return s.wrap("2", text) }

// runner bundles resolved state for one command invocation.
type runner struct {
	opts  Options
	style style
}

func newRunner(opts Options) *runner {
	opts.normalize()
	r := &runner{opts: opts}
	r.style.enabled = r.useColor()
	return r
}

func (r *runner) useColor() bool {
	if r.opts.Global.JSON {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.opts.Global.Color)) {
	case "always":
		return true
	case "never", "off", "false":
		return false
	}
	if _, ok := lookupEnv(r.opts.Getenv, "NO_COLOR"); ok {
		return false
	}
	return r.opts.StdoutTTY
}

func lookupEnv(getenv func(string) string, key string) (string, bool) {
	if getenv == nil {
		return "", false
	}
	v := getenv(key)
	if v == "" {
		return "", false
	}
	return v, true
}

// confirm asks a yes/no question on the TTY. On non-TTY it never reads and
// returns yes (callers gate destructive flags separately); on EOF it returns
// false.
func (r *runner) confirm(prompt string, yes bool) bool {
	if yes {
		return true
	}
	if !r.opts.StdinTTY || !r.opts.StdoutTTY {
		return true
	}
	promptOut := r.opts.Out
	if r.opts.Global.JSON {
		// Keep stdout valid JSON when a confirmation runs under --json.
		promptOut = r.opts.Err
	}
	fmt.Fprintf(promptOut, "%s [y/N] ", prompt)
	line, ok := readLineFrom(r.opts.In)
	if !ok {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

func readLineFrom(in io.Reader) (string, bool) {
	var b strings.Builder
	buf := make([]byte, 1)
	anyRead := false
	for {
		n, err := in.Read(buf)
		if n > 0 {
			anyRead = true
			if buf[0] == '\n' {
				return strings.TrimRight(b.String(), "\r"), true
			}
			b.WriteByte(buf[0])
			if b.Len() > 64<<10 {
				return b.String(), true
			}
		}
		if err != nil {
			return b.String(), anyRead
		}
		if n == 0 {
			return b.String(), anyRead
		}
	}
}
