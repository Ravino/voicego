package enginetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Reporter receives conformance diagnostics without requiring testing.TB.
// testing.TB satisfies Reporter, so existing CheckBinary(t, path, cfgPath)
// callers keep working unchanged. Reporters whose Fatalf returns instead of
// aborting control flow (such as ErrorCollector) let CheckBinaryContext report
// every failure and return a combined error.
type Reporter interface {
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
	Helper()
}

// CheckOptions configures CheckBinaryContext.
type CheckOptions struct {
	// BinaryPath is the voicego-engine-<name> executable regular file to test.
	BinaryPath string
	// ConfigPath is the optional plugin config file passed to the plugin via
	// VOICEGO_PLUGIN_CONFIG. Callers that run conformance against a template
	// (for example an installer preflight) copy the template to their own
	// private 0600 file first and pass that file here.
	ConfigPath string
	// ExpectedEngine, when non-empty, must equal both the binary suffix of
	// BinaryPath and the handshake EngineInfo.name.
	ExpectedEngine string
	// Timeout bounds the entire check (start/handshake, RPCs, shutdown and
	// process exit), in addition to any deadline already carried by ctx. Zero
	// keeps only the per-step timeouts.
	Timeout time.Duration
	// Env contains extra KEY=VALUE entries merged into the sanitized child
	// environment after inherited variables are filtered; an entry replaces an
	// inherited variable with the same key. VOICEGO_PLUGIN_CONFIG entries are
	// ignored here because ConfigPath is authoritative for that variable.
	Env []string
	// SkipExecution runs only the file preflight (binary name, executable
	// regular file, readable config) and returns without spawning the plugin.
	// It backs CLI --no-check preflight where process execution is skipped but
	// the file checks still apply.
	SkipExecution bool
	// ProbeText overrides the normal Synthesize probe phrase. When empty the
	// kit selects a built-in phrase matching the chosen voice's language
	// (Russian for ru*, English otherwise). The cancel/after-cancel probes are
	// derived from the same base phrase.
	ProbeText string
}

// ErrorCollector is a Reporter that records diagnostics in memory. It never
// aborts control flow (Fatalf records and returns), so CheckBinaryContext
// continues through the remaining checks and returns a joined error. It is
// safe for concurrent use.
type ErrorCollector struct {
	mu   sync.Mutex
	msgs []string
}

// Errorf records the formatted diagnostic.
func (c *ErrorCollector) Errorf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.mu.Lock()
	c.msgs = append(c.msgs, msg)
	c.mu.Unlock()
}

// Fatalf records the formatted diagnostic. Unlike testing.TB.Fatalf it returns
// so CheckBinaryContext can stop and return the accumulated error to callers
// that are not running under go test.
func (c *ErrorCollector) Fatalf(format string, args ...any) {
	c.Errorf(format, args...)
}

// Helper implements Reporter; there is no test frame to skip.
func (c *ErrorCollector) Helper() {}

// Errors returns a copy of the recorded diagnostic messages.
func (c *ErrorCollector) Errors() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.msgs...)
}

// Err returns all recorded diagnostics joined into one error, or nil.
func (c *ErrorCollector) Err() error {
	msgs := c.Errors()
	if len(msgs) == 0 {
		return nil
	}
	errs := make([]error, len(msgs))
	for i, m := range msgs {
		errs[i] = errors.New(m)
	}
	return errors.Join(errs...)
}

// checkRun carries the context and reporter through the conformance checks and
// records every diagnostic so CheckBinaryContext can return a combined error.
type checkRun struct {
	ctx       context.Context
	rep       Reporter
	probeText string

	mu   sync.Mutex
	msgs []string
}

func newCheckRun(ctx context.Context, rep Reporter) *checkRun {
	if ctx == nil {
		ctx = context.Background()
	}
	return &checkRun{ctx: ctx, rep: rep}
}

func (r *checkRun) record(format string, args ...any) string {
	msg := fmt.Sprintf(format, args...)
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.mu.Unlock()
	return msg
}

func (r *checkRun) errorf(format string, args ...any) {
	r.record(format, args...)
	r.rep.Errorf(format, args...)
}

// fatalf records and reports the diagnostic. For reporters that abort
// (testing.TB Goexit, CLI panic) it never returns; for non-aborting reporters
// it returns the accumulated error so the caller can stop and propagate it.
func (r *checkRun) fatalf(format string, args ...any) error {
	r.record(format, args...)
	r.rep.Fatalf(format, args...)
	return r.err()
}

func (r *checkRun) logf(format string, args ...any) {
	if lr, ok := r.rep.(interface{ Logf(string, ...any) }); ok {
		lr.Logf(format, args...)
	}
}

func (r *checkRun) err() error {
	r.mu.Lock()
	msgs := append([]string(nil), r.msgs...)
	r.mu.Unlock()

	errs := make([]error, 0, len(msgs)+1)
	for _, m := range msgs {
		errs = append(errs, errors.New(m))
	}
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		errs = append(errs, ctxErr)
	}
	if len(errs) == 0 {
		return nil
	}
	return errors.Join(errs...)
}

// mergeEnv merges KEY=VALUE entries into base, replacing entries with the same
// key and preserving order.
func mergeEnv(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	out := append([]string(nil), base...)
	index := make(map[string]int, len(out)+len(extra))
	for i, kv := range out {
		key, _, _ := strings.Cut(kv, "=")
		if _, ok := index[key]; !ok {
			index[key] = i
		}
	}
	for _, kv := range extra {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || key == "" {
			continue
		}
		if i, exists := index[key]; exists {
			out[i] = kv
		} else {
			index[key] = len(out)
			out = append(out, kv)
		}
	}
	return out
}
