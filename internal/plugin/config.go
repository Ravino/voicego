package enginehost

import (
	"log/slog"
	"os/exec"
	"time"

	plugin "github.com/hashicorp/go-plugin"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Config configures a Supervisor (SPEC_V2 §3, §6). Zero values get sane
// defaults via withDefaults so tests and callers can set only what they need.
type Config struct {
	// Logger is the structured logger for supervisor lifecycle lines. nil =>
	// a discard logger.
	Logger *slog.Logger

	// HealthInterval is how often the supervisor pings a READY/BUSY plugin to
	// detect a crashed/wedged process (SPEC_V2 §6 detection). Default 1s.
	HealthInterval time.Duration

	// HealthPingTimeout bounds each health-check Ping and the bounded wait for
	// the health watcher to exit on stop. Default 1s. go-plugin's Ping uses
	// context.Background(), so the supervisor issues its own context-bound
	// gRPC health Check instead of calling it unbounded.
	HealthPingTimeout time.Duration

	// HandshakeTimeout bounds the DISCOVERED→READY sequence (go-plugin start +
	// GetInfo + cascade Validate). A plugin that does not reach READY in this
	// window is treated as a failed spawn. Default 30s (piper onnx cold start,
	// §3.1, can be 1–3s; 30s leaves headroom).
	HandshakeTimeout time.Duration

	// DrainTimeout bounds graceful drain of in-flight Synthesize on shutdown
	// (SPEC_V2 §3 step 2). Default 5s.
	DrainTimeout time.Duration

	// ShutdownRPCTimeout bounds the Shutdown RPC (§3 step 3). Default 3s.
	ShutdownRPCTimeout time.Duration

	// KillTimeout is the hard deadline after Kill() before SIGKILL (§3 step 5).
	// go-plugin's Kill is synchronous; this bounds our wait on it. Default 3s.
	KillTimeout time.Duration

	// Backoff is the per-plugin restart backoff schedule (SPEC_V2 §6: 1,2,4,8,
	// 16s, max 5 attempts). Override only in tests (to keep them fast). nil =>
	// defaultBackoff.
	Backoff []time.Duration

	// runnerFor builds the *exec.Cmd for a discovered engine binary. Overridable
	// in tests to point at the stub binary / inject env. nil => a default that
	// execs the discovered path. The supervisor always layers the magic cookie
	// + VOICEGO_PLUGIN_CONFIG env on top (SPEC_V2 §4.2, §4.6).
	runnerFor func(d Discovered, configPath string) *exec.Cmd
}

// defaultBackoff is the SPEC_V2 §6 restart schedule: attempts at 1, 2, 4, 8,
// 16 s — max 5 attempts. After the 5th failed restart → DEAD.
var defaultBackoff = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
}

func (c Config) withDefaults() Config {
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.HealthInterval <= 0 {
		c.HealthInterval = 1 * time.Second
	}
	if c.HealthPingTimeout <= 0 {
		c.HealthPingTimeout = 1 * time.Second
	}
	if c.HandshakeTimeout <= 0 {
		c.HandshakeTimeout = 30 * time.Second
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = 5 * time.Second
	}
	if c.ShutdownRPCTimeout <= 0 {
		c.ShutdownRPCTimeout = 3 * time.Second
	}
	if c.KillTimeout <= 0 {
		c.KillTimeout = 3 * time.Second
	}
	if c.Backoff == nil {
		c.Backoff = defaultBackoff
	}
	return c
}

// clientConfigFor builds the go-plugin ClientConfig for a discovered engine
// (SPEC_V2 §4.2): the shared handshake (magic cookie + ProtocolVersion),
// gRPC-only AllowedProtocols, the Cmd with VOICEGO_PLUGIN_CONFIG layered on
// (§4.6), and the engine PluginSet keyed by enginev1.PluginName.
func (c Config) clientConfigFor(d Discovered, configPath string, logger *slog.Logger) *plugin.ClientConfig {
	var cmd *exec.Cmd
	if c.runnerFor != nil {
		cmd = c.runnerFor(d, configPath)
	} else {
		cmd = exec.Command(d.Path) //nolint:gosec // path is a discovered, executable engine binary (§4.1)
	}
	// Layer the host-supplied env on top of whatever the runner set. cmd.Environ
	// returns the fully-resolved env (the runner's cmd.Env if set, else the
	// host's os.Environ); we append the cookie + config path so they always
	// win. The magic cookie gates the handshake (§4.2); VOICEGO_PLUGIN_CONFIG
	// hands the plugin its own config path out of band (§4.6). voicegod never
	// opens that file.
	cmd.Env = append(cmd.Environ(),
		enginev1.MagicCookieKey+"="+enginev1.MagicCookieValue,
		enginev1.PluginConfigEnv+"="+configPath,
	)

	return &plugin.ClientConfig{
		HandshakeConfig:  enginev1.Handshake(),
		Plugins:          plugin.PluginSet{enginev1.PluginName: &enginev1.GRPCPlugin{}},
		Cmd:              cmd,
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           hclogFromSlog(logger),
		StartTimeout:     c.HandshakeTimeout,
		Managed:          false, // the supervisor owns Kill() explicitly (§3 step 4)
	}
}

// healthPingTimeout returns the effective ping/stop timeout, applying the
// default when a caller built Config by hand without withDefaults.
func (c Config) healthPingTimeout() time.Duration {
	if c.HealthPingTimeout <= 0 {
		return 1 * time.Second
	}
	return c.HealthPingTimeout
}
