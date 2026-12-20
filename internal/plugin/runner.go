package enginehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin/runner"
)

// launcherRunner is a go-plugin Runner that starts the engine subprocess on
// the supervisor's pinned launcher thread (Pdeathsig correctness) and reports
// the child PID as soon as it is known. It is supplied through
// ClientConfig.RunnerFunc, which also makes go-plugin place the plugin's UNIX
// socket inside UnixSocketConfig.TempDir (<runtimeBase>/plugins/plugin-dir*)
// instead of the shared /tmp.
type launcherRunner struct {
	cmd        *exec.Cmd
	stdout     *os.File
	stderr     *os.File
	stdoutW    *os.File
	stderrW    *os.File
	launcher   *procLauncher
	start      func(*exec.Cmd) error
	onStarted  func(pid int)
	relayLog   *slog.Logger
	relayDone  chan struct{}
	pipesClose bool
}

var _ runner.Runner = (*launcherRunner)(nil)

func newLauncherRunner(cmd *exec.Cmd, launcher *procLauncher, onStarted func(pid int), startCmd func(*exec.Cmd) error, relayLog *slog.Logger) (*launcherRunner, error) {
	if cmd == nil {
		return nil, errors.New("enginehost: nil command")
	}
	if cmd.Stdout != nil || cmd.Stderr != nil {
		return nil, errors.New("enginehost: stdout/stderr already configured")
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return nil, err
	}
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if startCmd == nil {
		startCmd = func(c *exec.Cmd) error { return c.Start() }
	}
	return &launcherRunner{
		cmd:       cmd,
		stdout:    stdoutR,
		stderr:    stderrR,
		stdoutW:   stdoutW,
		stderrW:   stderrW,
		launcher:  launcher,
		start:     startCmd,
		onStarted: onStarted,
		relayLog:  relayLog,
	}, nil
}

// closePipes closes both ends of the runner-owned stdout/stderr pipes.
func (r *launcherRunner) closePipes() {
	for _, f := range []*os.File{r.stdout, r.stderr, r.stdoutW, r.stderrW} {
		if f != nil {
			_ = f.Close()
		}
	}
	r.pipesClose = true
}

// closeWriteEnds closes the parent copies of the child's stdout/stderr write
// ends after a successful Start so EOF propagates when the child exits.
func (r *launcherRunner) closeWriteEnds() {
	for _, f := range []*os.File{r.stdoutW, r.stderrW} {
		if f != nil {
			_ = f.Close()
		}
	}
	r.stdoutW = nil
	r.stderrW = nil
}

func (r *launcherRunner) Start(ctx context.Context) error {
	var startErr error
	runErr := r.launcher.run(ctx, func() {
		startErr = r.start(r.cmd)
		if startErr == nil && r.cmd.Process != nil && r.onStarted != nil {
			r.onStarted(r.cmd.Process.Pid)
		}
	})
	if runErr != nil {
		r.closePipes()
		return runErr
	}
	if startErr != nil {
		r.closePipes()
		return startErr
	}
	r.closeWriteEnds()

	// Drain the child's stderr ourselves into host slog (attributed by the
	// caller's logger) so go-plugin's own logStderr sees an empty stream and
	// cannot duplicate lines. The relay always drains to EOF and flushes on
	// exit; closing the read end releases the descriptor after the child exits.
	if r.stderr != nil {
		stderr := r.stderr
		done := make(chan struct{})
		r.relayDone = done
		go func() {
			defer close(done)
			defer func() { _ = stderr.Close() }()
			relayStderr(stderr, r.relayLog)
		}()
	}
	return nil
}

func (r *launcherRunner) Wait(_ context.Context) error {
	err := r.cmd.Wait()
	// Give the stderr relay a bounded moment to consume EOF and flush the
	// final partial line before the caller observes process exit. Bounded so
	// a descendant that inherited the stderr pipe can never wedge Wait.
	if r.relayDone != nil {
		select {
		case <-r.relayDone:
		case <-time.After(200 * time.Millisecond):
		}
	}
	return err
}

func (r *launcherRunner) Kill(_ context.Context) error {
	if r.cmd == nil || r.cmd.Process == nil {
		return nil
	}
	err := r.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (r *launcherRunner) Stdout() io.ReadCloser { return r.stdout }

// Stderr returns an empty EOF reader: the supervisor's relay owns the real
// stderr pipe from Start onward. go-plugin's logStderr still runs to completion
// (it simply sees EOF) while engine stderr is parsed and emitted exactly once
// into host slog by relayStderr.
func (r *launcherRunner) Stderr() io.ReadCloser { return eofReadCloser{} }

type eofReadCloser struct{}

func (eofReadCloser) Read([]byte) (int, error) { return 0, io.EOF }
func (eofReadCloser) Close() error             { return nil }

func (r *launcherRunner) Name() string { return r.cmd.Path }

func (r *launcherRunner) ID() string {
	if r.cmd != nil && r.cmd.Process != nil {
		return strconv.Itoa(r.cmd.Process.Pid)
	}
	return ""
}

func (r *launcherRunner) Diagnose(_ context.Context) string {
	return fmt.Sprintf("engine plugin %s failed to start", r.cmd.Path)
}

func (r *launcherRunner) PluginToHost(pluginNet, pluginAddr string) (string, string, error) {
	return pluginNet, pluginAddr, nil
}

func (r *launcherRunner) HostToPlugin(pluginNet, pluginAddr string) (string, string, error) {
	return pluginNet, pluginAddr, nil
}

// runnerFuncFor builds the go-plugin RunnerFunc closure for one spawn attempt.
// go-plugin passes a synthetic cmd carrying the plugin-protocol env vars it
// wants in the child (magic cookie, port range, protocol versions,
// PLUGIN_UNIX_SOCKET_DIR); we merge those into our real sanitized cmd so the
// child gets the go-plugin handshake env without the host environment being
// re-appended raw. Synthetic go-plugin keys override any host value.
func runnerFuncFor(cmd *exec.Cmd, launcher *procLauncher, onStarted func(pid int), onSocketDir func(string), startCmd func(*exec.Cmd) error, relayLog *slog.Logger) func(hclog.Logger, *exec.Cmd, string) (runner.Runner, error) {
	return func(_ hclog.Logger, pluginEnvCmd *exec.Cmd, socketDir string) (runner.Runner, error) {
		if pluginEnvCmd != nil && len(pluginEnvCmd.Env) > 0 {
			cmd.Env = mergeEnv(cmd.Environ(), pluginEnvCmd.Env)
		}
		if socketDir != "" && onSocketDir != nil {
			onSocketDir(socketDir)
		}
		return newLauncherRunner(cmd, launcher, onStarted, startCmd, relayLog)
	}
}

// mergeEnv overlays entries from add onto base: a key present in add replaces
// the base entry (go-plugin's synthetic handshake env must win over host
// values); new keys are appended in add order.
func mergeEnv(base, add []string) []string {
	idx := make(map[string]int, len(base)+len(add))
	out := make([]string, 0, len(base)+len(add))
	for _, kv := range base {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if _, dup := idx[key]; dup {
			continue
		}
		idx[key] = len(out)
		out = append(out, kv)
	}
	for _, kv := range add {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if pos, ok := idx[key]; ok {
			out[pos] = kv
			continue
		}
		idx[key] = len(out)
		out = append(out, kv)
	}
	return out
}
