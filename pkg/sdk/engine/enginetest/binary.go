package enginetest

import (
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
// spawned process is always terminated by the cleanup (only that child).
func CheckBinary(t testing.TB, path string, cfgPath string) {
	t.Helper()

	base := filepath.Base(path)
	const prefix = "voicego-engine-"
	if !strings.HasPrefix(base, prefix) {
		t.Fatalf("CheckBinary: binary %q must be named voicego-engine-<name>; EngineInfo.name must equal the suffix", path)
	}
	expectedName := strings.TrimPrefix(base, prefix)
	if !isValidEngineName(expectedName) {
		t.Fatalf("CheckBinary: binary name %q yields invalid engine name %q (must match %s)", base, expectedName, engineNamePattern)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("CheckBinary: stat binary %q: %v", path, err)
	}
	if !fi.Mode().IsRegular() {
		t.Fatalf("CheckBinary: %q is not a regular file", path)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatalf("CheckBinary: %q is not executable (mode %v)", path, fi.Mode())
	}
	if cfgPath != "" {
		ci, err := os.Stat(cfgPath)
		if err != nil {
			t.Fatalf("CheckBinary: stat config %q: %v", cfgPath, err)
		}
		if !ci.Mode().IsRegular() {
			t.Fatalf("CheckBinary: config %q is not a regular file", cfgPath)
		}
		f, err := os.Open(cfgPath)
		if err != nil {
			t.Fatalf("CheckBinary: config %q is not readable: %v", cfgPath, err)
		}
		_ = f.Close()
	}

	cmd := exec.Command(path) //nolint:gosec // path is the developer-supplied plugin binary under test
	cmd.Env = sanitizedPluginEnv(os.Environ(), cfgPath)

	stderr := &lockedBuffer{}
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  enginev1.Handshake(),
		Plugins:          plugin.PluginSet{enginev1.PluginName: &enginev1.GRPCPlugin{}},
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Cmd:              cmd,
		StartTimeout:     binaryStartTimeout,
		Managed:          false,
		SkipHostEnv:      true,
		Logger:           hclog.NewNullLogger(),
		Stderr:           stderr,
		SyncStdout:       io.Discard,
		SyncStderr:       io.Discard,
	})
	defer client.Kill()

	proto, err := client.Client()
	if err != nil {
		t.Fatalf("CheckBinary: start/handshake %q failed: %v%s", path, err, stderrSuffix(stderr))
	}
	dispensed, err := proto.Dispense(enginev1.PluginName)
	if err != nil {
		t.Fatalf("CheckBinary: dispense plugin %q failed: %v%s", enginev1.PluginName, err, stderrSuffix(stderr))
	}
	c, ok := dispensed.(enginev1.EngineServiceClient)
	if !ok {
		t.Fatalf("CheckBinary: dispensed %T, want enginev1.EngineServiceClient", dispensed)
	}

	checkClient(t, c, nil, expectedName)

	// Shutdown (inside checkClient) has returned. Closing the go-plugin client
	// protocol asks the plugin server to stop; then the process must exit.
	if cerr := proto.Close(); cerr != nil {
		t.Logf("CheckBinary: closing plugin client protocol: %v", cerr)
	}
	if !waitProcessExit(client, binaryExitTimeout) {
		t.Errorf("CheckBinary: plugin process did not exit within %s after Shutdown and closing the client connection", binaryExitTimeout)
	}
}

func waitProcessExit(client *plugin.Client, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	for {
		if client.Exited() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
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
