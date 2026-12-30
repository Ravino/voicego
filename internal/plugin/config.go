package enginehost

import (
	"log/slog"
	"os/exec"
	"strings"
	"time"

	plugin "github.com/hashicorp/go-plugin"

	"voicego/internal/metrics"
	enginev1 "voicego/pkg/api/engine/v1"
)

// Config configures a Supervisor (SPEC_V2 §3, §6). Zero values get sane
// defaults via withDefaults so tests and callers can set only what they need.
// Engine validate policy tokens (ADR-0007 §2.7). An empty EngineSpec.Validate
// is treated as "warn".
const (
	ValidatePolicyWarn   = "warn"
	ValidatePolicyStrict = "strict"
)

type Config struct {
	// Logger is the structured logger for supervisor lifecycle lines. nil =>
	// a discard logger.
	Logger *slog.Logger

	// PluginLogLevel and PluginLogFormat are the host [server].log_level /
	// [server].log_format values handed to every engine plugin via
	// VOICEGO_PLUGIN_LOG_LEVEL and VOICEGO_PLUGIN_LOG_FORMAT. Empty values
	// default to "info" / "text".
	PluginLogLevel  string
	PluginLogFormat string

	// HealthInterval is how often the supervisor pings a READY/BUSY plugin to
	// detect a crashed/wedged process (SPEC_V2 §6 detection). Default 1s.
	HealthInterval time.Duration

	// HealthPingTimeout bounds each health-check Ping and the bounded wait for
	// the health watcher to exit on stop. Default 2s (ADR-0022 §2.5). go-plugin's
	// Ping uses context.Background(), so the supervisor issues its own
	// context-bound gRPC health Check instead of calling it unbounded.
	HealthPingTimeout time.Duration

	// HealthFailureThreshold is the number of consecutive non-starved deadline
	// failures required before a live engine is declared unresponsive
	// (ADR-0022 §2.2). Zero selects the default 3. Advanced/test override only;
	// not TOML-backed.
	HealthFailureThreshold int

	// HealthUnresponsiveGrace is the minimum elapsed time since the first
	// non-starved deadline failure before declaring the engine unresponsive;
	// both threshold and grace are required (ADR-0022 §2.2). Zero selects the
	// default 8s. Advanced/test override only; not TOML-backed.
	HealthUnresponsiveGrace time.Duration

	// HealthStarvationThreshold is the timer lateness or deadline overshoot
	// above which a health timeout is attributed to host scheduling starvation
	// instead of engine unresponsiveness (ADR-0022 §2.2). Zero selects the
	// default 250ms. Advanced/test override only; not TOML-backed.
	HealthStarvationThreshold time.Duration

	// TimeoutBackoffMax caps the exponential quarantine/retry cooldown for
	// timeout-class failures (ADR-0022 §2.3). Zero selects the default 5m.
	// Advanced/test override only; not TOML-backed.
	TimeoutBackoffMax time.Duration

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

	// startCmd is the process-start primitive executed on the pinned launcher
	// thread. nil => (*exec.Cmd).Start. Tests override it to simulate a slow
	// or blocked cmd.Start deterministically.
	startCmd func(*exec.Cmd) error

	// Metrics is the optional process-local metrics registry the supervisor
	// updates at engine state transitions (state gauge, crash/restart
	// counters, backoff histogram, dead gauge, kill-abandoned). nil disables
	// recording; existing zero-arg API stays valid.
	Metrics *metrics.Registry

	// StableResetAfter is how long a respawned engine must stay READY before
	// its restart-attempt budget resets to zero (crash-loop guard). Zero
	// selects the default 60s; tests override with ~50ms. A crash before the
	// window keeps consuming the remaining budget.
	StableResetAfter time.Duration

	// DisableRecovery restores the v2.3 terminal-DEAD behavior (equivalent to
	// recovery_cooldown = "0s"): no recovery probes are scheduled after DEAD.
	// Existing tests that pin terminal DEAD set this; production leaves it
	// false.
	DisableRecovery bool

	// RecoveryCooldown is the base delay after entering DEAD and after a failed
	// recovery probe (ADR-0014 §2.1). Zero selects the default 10s when recovery
	// is enabled. Recovery probes use bounded exponential backoff up to
	// RecoveryCooldownMax.
	RecoveryCooldown time.Duration

	// RecoveryCooldownMax caps the exponential recovery cooldown. Zero selects
	// the default 5m; a value below RecoveryCooldown is defensively clamped to
	// RecoveryCooldown.
	RecoveryCooldownMax time.Duration

	// RecoveryMaxAttempts is the maximum number of recovery probes per unstable
	// episode (no stable READY window). Zero selects the default 5; -1 means
	// unlimited (still rate-limited by RecoveryCooldownMax).
	RecoveryMaxAttempts int

	// RuntimeBase overrides the base directory under which the go-plugin
	// socket runtime directory (<RuntimeBase>/plugins, 0700) is created.
	// Empty selects $XDG_RUNTIME_DIR/voicego (when usable) else
	// os.TempDir()/voicego-<uid>. Tests set it to an isolated temp dir.
	RuntimeBase string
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
		c.HealthPingTimeout = 2 * time.Second
	}
	if c.HealthFailureThreshold <= 0 {
		c.HealthFailureThreshold = defaultHealthFailureThreshold
	}
	if c.HealthUnresponsiveGrace <= 0 {
		c.HealthUnresponsiveGrace = defaultHealthUnresponsiveGrace
	}
	if c.HealthStarvationThreshold <= 0 {
		c.HealthStarvationThreshold = defaultHealthStarvationThreshold
	}
	if c.TimeoutBackoffMax <= 0 {
		c.TimeoutBackoffMax = defaultTimeoutBackoffMax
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
	if c.StableResetAfter <= 0 {
		c.StableResetAfter = defaultStableResetAfter
	}
	if !c.DisableRecovery {
		if c.RecoveryCooldown <= 0 {
			c.RecoveryCooldown = defaultRecoveryCooldown
		}
		if c.RecoveryCooldownMax <= 0 {
			c.RecoveryCooldownMax = defaultRecoveryCooldownMax
		}
		if c.RecoveryCooldownMax < c.RecoveryCooldown {
			c.RecoveryCooldownMax = c.RecoveryCooldown
		}
		if c.RecoveryMaxAttempts == 0 {
			c.RecoveryMaxAttempts = defaultRecoveryMaxAttempts
		}
	}
	return c
}

// Recovery defaults for an enabled recovery policy (ADR-0014 §2.1).
const (
	defaultRecoveryCooldown    = 10 * time.Second
	defaultRecoveryCooldownMax = 5 * time.Minute
	defaultRecoveryMaxAttempts = 5
)

// Health resilience defaults (ADR-0022 §2.5).
const (
	defaultHealthFailureThreshold    = 3
	defaultHealthUnresponsiveGrace   = 8 * time.Second
	defaultHealthStarvationThreshold = 250 * time.Millisecond
	defaultTimeoutBackoffMax         = 5 * time.Minute
)

// recoveryEnabled reports whether automatic post-DEAD recovery is enabled.
func (c Config) recoveryEnabled() bool {
	return !c.DisableRecovery && c.recoveryCooldown() > 0
}

// recoveryCooldown returns the effective base cooldown. It applies the default
// when Config was built without withDefaults and 0 means disabled only via
// DisableRecovery.
func (c Config) recoveryCooldown() time.Duration {
	if c.DisableRecovery {
		return 0
	}
	if c.RecoveryCooldown <= 0 {
		return defaultRecoveryCooldown
	}
	return c.RecoveryCooldown
}

// recoveryCooldownMax returns the effective cooldown cap, defensively clamped to
// at least the base cooldown.
func (c Config) recoveryCooldownMax() time.Duration {
	base := c.recoveryCooldown()
	max := c.RecoveryCooldownMax
	if max <= 0 {
		max = defaultRecoveryCooldownMax
	}
	if max < base {
		max = base
	}
	return max
}

// recoveryMaxAttempts returns the effective probe budget; -1 means unlimited.
func (c Config) recoveryMaxAttempts() int {
	if c.DisableRecovery {
		return 0
	}
	v := c.RecoveryMaxAttempts
	if v == 0 {
		return defaultRecoveryMaxAttempts
	}
	if v < 0 {
		return -1
	}
	return v
}

// defaultStableResetAfter is the stability window after a successful respawn
// before the restart-attempt budget is reset (crash-loop guard, contract §1.4).
const defaultStableResetAfter = 60 * time.Second

// normalizePluginLogLevel canonicalises the configured host log level for the
// plugin env contract: debug|info|warn|error, falling back to info.
func normalizePluginLogLevel(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return "debug"
	case "info":
		return "info"
	case "warn", "warning":
		return "warn"
	case "error":
		return "error"
	default:
		return PluginLogLevelDefault
	}
}

// normalizePluginLogFormat canonicalises the configured host log format for
// the plugin env contract: text|json, falling back to text.
func normalizePluginLogFormat(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "json":
		return "json"
	case "text":
		return "text"
	default:
		return PluginLogFormatDefault
	}
}

// spawnPlan pairs the go-plugin ClientConfig with the *exec.Cmd it will
// start. The manager reads the child PID from the command (via the launcher
// runner's start callback) so bounded group kill can SIGKILL the whole engine
// process group.
type spawnPlan struct {
	cfg *plugin.ClientConfig
	cmd *exec.Cmd
}

// clientConfigFor builds the go-plugin ClientConfig for a discovered engine
// (SPEC_V2 §4.2): the shared handshake (magic cookie + ProtocolVersion),
// gRPC-only AllowedProtocols, the Cmd with VOICEGO_PLUGIN_CONFIG layered on
// (§4.6), process attributes (Pdeathsig/Setpgid), a sanitized environment, and
// the engine PluginSet keyed by enginev1.PluginName.
//
// The child is started through a RunnerFunc backed by the supervisor's pinned
// launcher thread (runner.go). go-plugin places the plugin's UNIX socket under
// UnixSocketConfig.TempDir (<runtimePluginDir>/plugin-dir*).
//
// SkipHostEnv is intentionally true (ADR-006 follow-up): go-plugin otherwise
// re-appends os.Environ() raw after our sanitized env, reintroducing LISTEN_*,
// NOTIFY_SOCKET, WATCHDOG_* and host PLUGIN_* variables. Our cmd.Env already
// carries the full sanitized host environment, so engines still see HOME,
// PATH, locale and model paths.
func (c Config) clientConfigFor(
	d Discovered,
	configPath string,
	logger *slog.Logger,
	launcher *procLauncher,
	runtimePluginDir string,
	onStarted func(pid int),
	onSocketDir func(dir string),
) spawnPlan {
	var cmd *exec.Cmd
	if c.runnerFor != nil {
		cmd = c.runnerFor(d, configPath)
	} else {
		// Pinned path from discovery: ResolvedPath (falling back to Path only
		// for synthetic Discovered values in tests) so a symlink swap between
		// discovery and spawn cannot redirect execution (ADR-0017 §2.1/§7.4).
		cmd = exec.Command(d.ExecPath()) //nolint:gosec // path is a discovered, executable engine binary (§4.1)
	}
	applyProcAttrs(cmd)
	// Layer the host-supplied env on top of whatever the runner set. cmd.Environ
	// returns the fully-resolved env (the runner's cmd.Env if set, else the
	// host's os.Environ); sanitizedEnv strips systemd activation/notify vars and
	// VOICEGO_ENGINE_* control vars, then appends the magic cookie and (only
	// when the engine config is non-empty, ADR-0007 §2.6) VOICEGO_PLUGIN_CONFIG
	// so they always win. The magic cookie gates the handshake (§4.2);
	// VOICEGO_PLUGIN_CONFIG hands the plugin its own config path out of band
	// (§4.6). voicegod never opens that file.
	extraEnv := []string{
		enginev1.MagicCookieKey + "=" + enginev1.MagicCookieValue,
		PluginLogLevelEnv + "=" + normalizePluginLogLevel(c.PluginLogLevel),
		PluginLogFormatEnv + "=" + normalizePluginLogFormat(c.PluginLogFormat),
	}
	if configPath != "" {
		extraEnv = append(extraEnv, enginev1.PluginConfigEnv+"="+configPath)
	}
	cmd.Env = sanitizedEnv(cmd.Environ(), extraEnv...)

	// Engine stderr is drained by the supervisor-owned relay with engine=<name>
	// attribution. The runner gives go-plugin an empty stderr reader, so
	// go-plugin's logStderr cannot duplicate lines. go-plugin's own client-side
	// diagnostics are routed through relayLog (host slog level/format/log_file
	// + engine attribution) by hclogFromSlog below.
	relayLog := logger
	if relayLog == nil {
		relayLog = slog.New(slog.DiscardHandler)
	}
	if d.Name != "" {
		relayLog = relayLog.With("engine", d.Name)
	}

	var usc *plugin.UnixSocketConfig
	if runtimePluginDir != "" {
		usc = &plugin.UnixSocketConfig{TempDir: runtimePluginDir}
	}

	cc := &plugin.ClientConfig{
		HandshakeConfig:  enginev1.Handshake(),
		Plugins:          plugin.PluginSet{enginev1.PluginName: &enginev1.GRPCPlugin{}},
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		Logger:           hclogFromSlog(relayLog),
		StartTimeout:     c.HandshakeTimeout,
		Managed:          false, // the supervisor owns Kill() explicitly (§3 step 4)
		SkipHostEnv:      true,  // cmd.Env already carries the sanitized host env
		UnixSocketConfig: usc,
		RunnerFunc:       runnerFuncFor(cmd, launcher, onStarted, onSocketDir, c.startCmd, relayLog),
	}
	return spawnPlan{cfg: cc, cmd: cmd}
}

// healthPingTimeout returns the effective ping/stop timeout, applying the
// default when a caller built Config by hand without withDefaults.
func (c Config) healthPingTimeout() time.Duration {
	if c.HealthPingTimeout <= 0 {
		return 2 * time.Second
	}
	return c.HealthPingTimeout
}

// healthFailureThreshold returns the effective consecutive non-starved
// deadline-failure threshold (ADR-0022 §2.2).
func (c Config) healthFailureThreshold() int {
	if c.HealthFailureThreshold <= 0 {
		return defaultHealthFailureThreshold
	}
	return c.HealthFailureThreshold
}

// healthUnresponsiveGrace returns the effective minimum elapsed time since the
// first non-starved deadline failure (ADR-0022 §2.2).
func (c Config) healthUnresponsiveGrace() time.Duration {
	if c.HealthUnresponsiveGrace <= 0 {
		return defaultHealthUnresponsiveGrace
	}
	return c.HealthUnresponsiveGrace
}

// healthStarvationThreshold returns the effective timer-lateness/overshoot
// threshold above which a health timeout is load-attributed (ADR-0022 §2.2).
func (c Config) healthStarvationThreshold() time.Duration {
	if c.HealthStarvationThreshold <= 0 {
		return defaultHealthStarvationThreshold
	}
	return c.HealthStarvationThreshold
}

// timeoutBackoffMax returns the effective cap for timeout-class quarantine
// cooldowns (ADR-0022 §2.3).
func (c Config) timeoutBackoffMax() time.Duration {
	if c.TimeoutBackoffMax <= 0 {
		return defaultTimeoutBackoffMax
	}
	return c.TimeoutBackoffMax
}
