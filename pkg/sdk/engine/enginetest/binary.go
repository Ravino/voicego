package enginetest

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	plugin "github.com/hashicorp/go-plugin"

	enginev1 "voicego/pkg/api/engine/v1"
)

// CheckBinary verifies a built engine plugin binary black-box.
//
//   - path must be named voicego-engine-<name> (the binary suffix is the
//     expected EngineInfo.name; comparison is exact and case-sensitive) and be
//     an executable regular file;
//   - cfgPath is the optional plugin config file. When non-empty it must be a
//     readable regular file and is passed in VOICEGO_PLUGIN_CONFIG; when empty
//     the variable is omitted entirely (the plugin must use its defaults or
//     fail cleanly), matching the optional-config contract;
//   - the child is spawned through the public go-plugin client with the public
//     handshake constants from pkg/api/engine/v1 (magic cookie, ProtocolVersion,
//     dispense key, ProtocolGRPC). It runs the same checks as CheckServer over
//     the real gRPC connection, calls Shutdown, closes the connection, and
//     verifies the plugin process exits within a bounded timeout;
//   - the child environment is sanitized: VOICEGO_ENGINE_STANDALONE, all
//     VOICEGO_ENGINE_* control variables, PLUGIN_* variables and any inherited
//     VOICEGO_PLUGIN_CONFIG are removed before go-plugin adds the cookie.
//
// It never touches audio devices, a running daemon, or production paths. The
// spawned process is always terminated by the cleanup (only that child and its
// process group).
func CheckBinary(t testing.TB, path string, cfgPath string) {
	t.Helper()
	_ = CheckBinaryContext(context.Background(), CheckOptions{
		BinaryPath: path,
		ConfigPath: cfgPath,
	}, t)
}

// CheckBinaryContext is the test-independent form of CheckBinary. It runs the
// same black-box conformance suite with a caller-supplied context and Reporter
// and returns a joined error containing every diagnostic instead of requiring
// testing.TB. See CheckOptions for ExpectedEngine, Timeout, Env and the
// file-preflight-only SkipExecution mode used by CLI --no-check.
//
// All RPC and stream deadlines derive from ctx. The spawned plugin runs in its
// own process group; cleanup and context cancellation kill only that group.
func CheckBinaryContext(ctx context.Context, opts CheckOptions, r Reporter) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		r = &ErrorCollector{}
	}
	r.Helper()
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	run := newCheckRun(ctx, r)
	run.probeText = strings.TrimSpace(opts.ProbeText)
	return checkBinary(run, opts)
}

func checkBinary(run *checkRun, opts CheckOptions) error {
	path := opts.BinaryPath
	cfgPath := opts.ConfigPath

	base := filepath.Base(path)
	const prefix = "voicego-engine-"
	if !strings.HasPrefix(base, prefix) {
		return run.fatalf("CheckBinary: binary %q must be named voicego-engine-<name>; EngineInfo.name must equal the suffix", path)
	}
	expectedName := strings.TrimPrefix(base, prefix)
	if !isValidEngineName(expectedName) {
		return run.fatalf("CheckBinary: binary name %q yields invalid engine name %q (must match %s)", base, expectedName, engineNamePattern)
	}
	if opts.ExpectedEngine != "" {
		if !isValidEngineName(opts.ExpectedEngine) {
			return run.fatalf("CheckBinary: ExpectedEngine %q is invalid (must match %s)", opts.ExpectedEngine, engineNamePattern)
		}
		if expectedName != opts.ExpectedEngine {
			return run.fatalf("CheckBinary: binary %q has engine name %q, want ExpectedEngine %q", base, expectedName, opts.ExpectedEngine)
		}
	}

	fi, err := os.Stat(path)
	if err != nil {
		return run.fatalf("CheckBinary: stat binary %q: %v", path, err)
	}
	if !fi.Mode().IsRegular() {
		return run.fatalf("CheckBinary: %q is not a regular file", path)
	}
	if fi.Mode()&0o111 == 0 {
		return run.fatalf("CheckBinary: %q is not executable (mode %v)", path, fi.Mode())
	}
	if cfgPath != "" {
		ci, err := os.Stat(cfgPath)
		if err != nil {
			return run.fatalf("CheckBinary: stat config %q: %v", cfgPath, err)
		}
		if !ci.Mode().IsRegular() {
			return run.fatalf("CheckBinary: config %q is not a regular file", cfgPath)
		}
		f, err := os.Open(cfgPath)
		if err != nil {
			return run.fatalf("CheckBinary: config %q is not readable: %v", cfgPath, err)
		}
		_ = f.Close()
	}

	if err := run.ctx.Err(); err != nil {
		return run.fatalf("CheckBinary: %v before plugin start", err)
	}
	if opts.SkipExecution {
		return run.err()
	}

	cmd := exec.Command(path) //nolint:gosec // path is the developer-supplied plugin binary under test
	configureProcessGroup(cmd)
	extraEnv := make([]string, 0, len(opts.Env))
	for _, kv := range opts.Env {
		key, _, _ := strings.Cut(kv, "=")
		if key == enginev1.PluginConfigEnv {
			continue
		}
		extraEnv = append(extraEnv, kv)
	}
	env := sanitizedPluginEnv(os.Environ(), "")
	env = mergeEnv(env, extraEnv)
	if cfgPath != "" {
		env = mergeEnv(env, []string{enginev1.PluginConfigEnv + "=" + cfgPath})
	}
	cmd.Env = env

	startTimeout := binaryStartTimeout
	if deadline, ok := run.ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			err := run.ctx.Err()
			if err == nil {
				err = context.DeadlineExceeded
			}
			return run.fatalf("CheckBinary: %v before plugin start", err)
		}
		if remaining < startTimeout {
			startTimeout = remaining
		}
	}

	stderr := &lockedBuffer{}
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  enginev1.Handshake(),
		Plugins:          plugin.PluginSet{enginev1.PluginName: &enginev1.GRPCPlugin{}},
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Cmd:              cmd,
		StartTimeout:     startTimeout,
		Managed:          false,
		SkipHostEnv:      true,
		Logger:           hclog.NewNullLogger(),
		Stderr:           stderr,
		SyncStdout:       io.Discard,
		SyncStderr:       io.Discard,
	})
	defer func() {
		killProcessGroup(cmd)
		client.Kill()
	}()

	proto, err := client.Client()
	if err != nil {
		return run.fatalf("CheckBinary: start/handshake %q failed: %v%s", path, err, startFailureStderr(run.ctx, cmd, client, stderr))
	}
	if err := run.ctx.Err(); err != nil {
		return run.fatalf("CheckBinary: %v after plugin start", err)
	}

	stopWatch := make(chan struct{})
	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		select {
		case <-run.ctx.Done():
			killProcessGroup(cmd)
		case <-stopWatch:
		}
	}()
	defer func() {
		close(stopWatch)
		watchWG.Wait()
	}()

	dispensed, err := proto.Dispense(enginev1.PluginName)
	if err != nil {
		return run.fatalf("CheckBinary: dispense plugin %q failed: %v%s", enginev1.PluginName, err, stderrSuffix(stderr))
	}
	c, ok := dispensed.(enginev1.EngineServiceClient)
	if !ok {
		return run.fatalf("CheckBinary: dispensed %T, want enginev1.EngineServiceClient", dispensed)
	}

	checkClient(run, c, nil, expectedName)

	// Shutdown (inside checkClient) has returned. Closing the go-plugin client
	// protocol asks the plugin server to stop; then the process must exit.
	if cerr := proto.Close(); cerr != nil {
		run.logf("CheckBinary: closing plugin client protocol: %v", cerr)
	}
	if !waitProcessExit(run.ctx, client, binaryExitTimeout) {
		if ctxErr := run.ctx.Err(); ctxErr != nil {
			run.errorf("CheckBinary: plugin process did not exit before context ended: %v", ctxErr)
		} else {
			run.errorf("CheckBinary: plugin process did not exit within %s after Shutdown and closing the client connection", binaryExitTimeout)
		}
	}
	return run.err()
}

// startFailureStderr formats plugin stderr for a start/handshake failure.
//
// go-plugin reports the handshake error as soon as the plugin's stdout closes
// (for example a fast-exiting script that prints to stderr and exits non-zero)
// while relaying stderr on a separate goroutine. It marks the client exited
// only after both pipe relays have drained, so waiting for Exited before
// formatting diagnostics guarantees the stderr line is captured deterministically.
// The process group is killed up front (the deferred cleanup repeats this
// idempotently) so helper processes holding stderr open cannot stall the drain.
// If the process never started (exec failed before go-plugin started its
// relays), there is no stderr to drain and no wait occurs.
func startFailureStderr(ctx context.Context, cmd *exec.Cmd, client *plugin.Client, buf *lockedBuffer) string {
	if cmd.Process != nil {
		killProcessGroup(cmd)
		waitProcessExit(ctx, client, binaryStartDiagnosticsTimeout)
	}
	return stderrSuffix(buf)
}

func waitProcessExit(ctx context.Context, client *plugin.Client, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	for {
		if client.Exited() {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// sanitizedPluginEnv mirrors the host's environment hygiene (ADR-0007 §2.9):
// keep the caller's environment except engine control variables, any inherited
// plugin config path, and PLUGIN_* variables; append VOICEGO_PLUGIN_CONFIG only
// when cfgPath is non-empty. The magic cookie is added by go-plugin itself.
func sanitizedPluginEnv(base []string, cfgPath string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		switch {
		case key == "VOICEGO_ENGINE_STANDALONE":
			continue
		case strings.HasPrefix(key, "VOICEGO_ENGINE_"):
			continue
		case key == enginev1.PluginConfigEnv:
			continue
		case strings.HasPrefix(key, "PLUGIN_"):
			continue
		}
		out = append(out, kv)
	}
	if cfgPath != "" {
		out = append(out, enginev1.PluginConfigEnv+"="+cfgPath)
	}
	return out
}

// lockedBuffer is a goroutine-safe io.Writer capturing the plugin's stderr for
// actionable start/handshake diagnostics.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	const maxCapture = 16 << 10
	if l.b.Len() < maxCapture {
		rem := maxCapture - l.b.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		l.b.Write(p)
	}
	return len(p), nil
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func stderrSuffix(buf *lockedBuffer) string {
	s := strings.TrimSpace(buf.String())
	if s == "" {
		return ""
	}
	const maxShow = 1024
	if len(s) > maxShow {
		s = "..." + s[len(s)-maxShow:]
	}
	return "\nplugin stderr:\n" + s
}
