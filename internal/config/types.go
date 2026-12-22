// Package config loads and validates voicego's TOML configuration tree.
//
// Layout per DESIGN_PHASE1.md §5:
//
//   - Root config (e.g. /etc/voicego/voicego.toml) defines [server], [defaults]
//     and lists per-engine + per-output-module configs to pull in via
//     [[include.speech]] / [[include.output]].
//   - Each per-engine config is its own TOML file decoded into Engine.
//   - Each per-output-module config is its own TOML file decoded into Output.
//
// Env-var expansion (os.ExpandEnv) is applied once in Load, after unmarshal
// but before returning, to a fixed set of known-path-like fields. See
// expandEnv for the exhaustive list of fields touched.
//
// Validate enforces every startup check from DESIGN_PHASE1.md §6.1 against
// caller-supplied engine and sink registries and aggregates all failures into
// a single *ConfigError before returning.
package config

import "time"

// Plain-TCP admission policy values for TCPTransportSection.PlainAllowed.
// See validate.go (validateTransports) for enforcement and transport/tcp.go
// for the runtime gate.
const (
	// PlainAllowedNever rejects every plain-TCP connection.
	PlainAllowedNever = "never"
	// PlainAllowedLoopbackOnly accepts only loopback peers (127.0.0.0/8, ::1).
	PlainAllowedLoopbackOnly = "loopback_only"
	// PlainAllowedSubnets accepts only peers inside PlainAllowedSubnets.
	PlainAllowedSubnets = "subnets"
	// PlainAllowedAlways accepts every peer (operator opt-in; logged loudly).
	PlainAllowedAlways = "always"
)

// Default connection limits applied per transport when [ssip.limits] omits them.
const (
	// DefaultMaxConnections is the per-transport session ceiling default.
	DefaultMaxConnections = 1000
	// DefaultMaxConnectionsPerClient is the per-client (per-IP) session
	// ceiling default.
	DefaultMaxConnectionsPerClient = 10
)

// DefaultTCPIdleTimeout is the idle read timeout applied to a TCP transport
// whose [transports.tcp].idle_timeout is unset (DoS protection).
const DefaultTCPIdleTimeout = time.Hour

// DefaultMetricsInterval is the periodic metrics snapshot cadence applied when
// [server].metrics_interval is unset. An explicit "0s" disables periodic
// logging.
const DefaultMetricsInterval = 60 * time.Second

// Engine recovery defaults and bounds for the global [engines] recovery policy
// (ADR-0014 §2.1). RecoveryCooldown "0s" disables automatic recovery.
const (
	// DefaultRecoveryCooldown is the base cooldown after entering DEAD and
	// after a failed recovery probe when recovery_cooldown is unset.
	DefaultRecoveryCooldown = 10 * time.Second
	// DefaultRecoveryCooldownMax caps the exponential recovery cooldown when
	// recovery_cooldown_max is unset.
	DefaultRecoveryCooldownMax = 5 * time.Minute
	// DefaultRecoveryMaxAttempts is the recovery probe budget per unstable
	// episode when recovery_max_attempts is unset.
	DefaultRecoveryMaxAttempts = 5
	// MaxRecoveryCooldown is the upper bound accepted for both cooldown keys.
	MaxRecoveryCooldown = 24 * time.Hour
	// MinRecoveryCooldownMax is the lower bound accepted for
	// recovery_cooldown_max.
	MinRecoveryCooldownMax = time.Second
	// MaxRecoveryMaxAttempts is the upper bound accepted for
	// recovery_max_attempts (-1 means unlimited).
	MaxRecoveryMaxAttempts = 1000
)

// DefaultMetricsCacheMS is the Prometheus exposition cache TTL (milliseconds)
// applied when [server].metrics_cache_ms is unset. An explicit 0 disables the
// cache (render per scrape).
const DefaultMetricsCacheMS = 1000

// MaxMetricsCacheMS is the upper bound accepted for [server].metrics_cache_ms.
const MaxMetricsCacheMS = 60000

// Log output formats accepted in [server].log_format.
const (
	// LogFormatText is the human-readable slog text format (default).
	LogFormatText = "text"
	// LogFormatJSON is one JSON object per log line (slog JSONHandler).
	LogFormatJSON = "json"
)

// Log rotation defaults and bounds for [server].log_file rotation.
const (
	// DefaultLogRotateMB is the rotation threshold applied when
	// [server].log_rotate_mb is unset (10 MiB).
	DefaultLogRotateMB = 10
	// MinLogRotateMB is the minimum accepted rotation threshold in MiB.
	MinLogRotateMB = 1
	// MaxLogRotateMB is the maximum accepted rotation threshold in MiB.
	MaxLogRotateMB = 1024
	// DefaultLogRotateKeep is the number of rotated files retained when
	// [server].log_rotate_keep is unset (5).
	DefaultLogRotateKeep = 5
	// MaxLogRotateKeep is the maximum accepted retained rotated file count.
	MaxLogRotateKeep = 100
)

// DefaultSinkPrewarmRateHz is the requested device-open sample rate for
// startup sink prewarm when [server].sink_prewarm_rate_hz is unset or 0.
const DefaultSinkPrewarmRateHz = 22050

// OutputModuleAuto is the pseudo-sink accepted in [defaults].output_module and
// per-engine output_module overrides. It resolves to the first available loaded
// sink in the fixed order pipewire -> alsa -> jack2 -> null and falls back to
// the next candidate on sink open failure, sticking to the working sink until
// restart. Explicit sink names never fall back.
const OutputModuleAuto = "auto"

// Allowed range for [server].sink_prewarm_rate_hz.
const (
	MinSinkPrewarmRateHz = 8000
	MaxSinkPrewarmRateHz = 192000
)

// DefaultRevokedCheckInterval is the periodic revoked-set reload interval when
// [mtls].revoked_check_interval is unset.
const DefaultRevokedCheckInterval = 5 * time.Minute

// Binary-SSIP framing bounds (Phase 3.4). The optional binary wire format
// length-prefixes each frame with a big-endian uint32; max_frame_size caps the
// payload a single frame may declare. The cap guards against a malicious peer
// declaring a huge length to force a giant allocation (the buffer is allocated
// only AFTER the length is checked against the cap). These bounds are
// process-wide (the binary format is a voicego extension shared by every
// transport); text-mode connections never consult them.
const (
	// DefaultMaxFrameSize is the max-frame-size cap applied when
	// [ssip.limits].max_frame_size is unset. 1 MiB.
	DefaultMaxFrameSize = 1 << 20
	// MaxFrameSizeCeiling is the hard upper bound on max_frame_size. A config
	// value above it is rejected by Validate. 16 MiB.
	MaxFrameSizeCeiling = 16 << 20

	// DefaultMaxDataBytes is the total decoded SPEAK body cap (bytes) applied
	// to text-mode SSIP data blocks when [ssip.limits].max_data_bytes is
	// unset. 4 MiB: comfortably above any real screen-reader utterance while
	// bounding the memory a single text client can make the daemon buffer.
	DefaultMaxDataBytes = 4 << 20
	// MaxDataBytesCeiling is the hard upper bound on max_data_bytes. A config
	// value above it is rejected by Validate. It matches the 16 MiB
	// max_frame_size ceiling so binary framing (whose data frame is bounded by
	// max_frame_size) never exceeds the data-body cap.
	MaxDataBytesCeiling = 16 << 20
)

// MaxEngineNameLen is the maximum accepted engine identifier length (bytes;
// the accepted charset is ASCII). Keeps engine names safe to echo on SSIP
// LIST OUTPUT_MODULES / X-ENGINES replies and bounds config/discovery names.
const MaxEngineNameLen = 64

// DefaultMinTLSVersion is the minimum TLS version token applied when
// [mtls].min_tls_version is unset. Only "1.3" is accepted (TLS 1.3 only).
const DefaultMinTLSVersion = "1.3"

// SSIP reply-code profiles. Upstream speech-dispatcher numbers are the
// default (C-1); "legacy" preserves the historical voicego 4xx family for one
// release (deprecated).
const (
	ReplyCodeProfileUpstream = "upstream"
	ReplyCodeProfileLegacy   = "legacy"
)

// Root is the typed shape of the root TOML config file.
type Root struct {
	// Server holds process-level settings (socket path, log level, pprof, queue size).
	Server ServerSection `toml:"server"`
	// SSIP holds protocol-front-end settings shared across transports
	// (currently the connection-limit policy in [ssip.limits]).
	SSIP SSIPSection `toml:"ssip"`
	// MTLS holds the mutual-TLS settings shared by every TLS-wrapped
	// transport. Only consulted when at least one transport sets
	// mtls_enabled = true; Validate makes the cert/key/CA mandatory in that
	// case. See MTLSSection.
	MTLS MTLSSection `toml:"mtls"`
	// Transports holds the listener configuration (UNIX and/or TCP). When
	// no [transports.*] section is present in the loaded TOML, Load
	// synthesises an enabled transports.unix from the legacy
	// [server].socket so existing configs keep working unchanged (see
	// Load's compat-alias logic). When any [transports.*] section IS
	// present, Transports is authoritative and [server].socket is ignored.
	Transports TransportsSection `toml:"transports"`
	// Defaults holds the default engine/voice/language/output_module/params
	// applied to incoming SSIP requests that omit them.
	Defaults DefaultsSection `toml:"defaults"`
	// Include enumerates per-engine and per-output-module config files to load.
	Include IncludeSection `toml:"include"`
	// Engines holds the v2 engine-PLUGIN configuration (SPEC_V2 §5.1, Phase 4):
	// the plugin search directory and the per-engine plugin specs the supervisor
	// manages. This replaces the in-process [[include.speech]] model. When
	// [engines] is present the daemon routes SPEAK to gRPC engine plugins via the
	// supervisor; the legacy [[include.speech]] path is superseded.
	Engines EnginesSection `toml:"engines"`
}

// EnginesSection is the v2 engine-plugin block (SPEC_V2 §5.1). The supervisor
// (internal/plugin) is the consumer; this TOML shape is what voicegod's main
// translates into enginehost.EngineSpec values:
//
//	[engines]
//	plugin_dir = "/usr/libexec/voicego"     # OPTIONAL override, prepended
//	# Default search order (ADR-0007 §2.6): plugin_dir (if set), per-user
//	# $XDG_DATA_HOME/voicego/plugins (or ~/.local/share/voicego/plugins),
//	# /usr/local/libexec/voicego, /usr/libexec/voicego.
//
//	[[engines.engine]]
//	name     = "espeak-ng"                   # binary suffix: voicego-engine-espeak-ng
//	enabled  = true                         # optional; default true (omit the
//	                                        #   whole entry to drop an engine)
//	load     = "eager"                      # "eager" (default) | "lazy"
//	config   = "/etc/voicego/engines/espeak-ng.toml"  # OPTIONAL
//	validate = "warn"                       # "warn" (default) | "strict"
//
// PluginDir is the directory the supervisor scans for "voicego-engine-<name>"
// binaries. It is an OVERRIDE that is PREPENDED to the default search dirs: an
// empty PluginDir uses the default search path unchanged.
type EnginesSection struct {
	// PluginDir is an optional operator override directory scanned for
	// "voicego-engine-<name>" binaries, prepended to the default search path
	// (ADR-0007 §2.6). Empty selects the default search order.
	PluginDir string `toml:"plugin_dir"`

	// RecoveryCooldownRaw is the raw [engines].recovery_cooldown duration
	// string. Load parses it into RecoveryCooldown.
	RecoveryCooldownRaw string `toml:"recovery_cooldown"`
	// RecoveryCooldown is the base cooldown after entering DEAD and after a
	// failed recovery probe. Default DefaultRecoveryCooldown; "0s" disables
	// automatic recovery.
	RecoveryCooldown time.Duration `toml:"-"`
	// RecoveryCooldownSet records whether recovery_cooldown was present in the
	// TOML so an explicit "0s" is distinguishable from unset.
	RecoveryCooldownSet bool `toml:"-"`

	// RecoveryCooldownMaxRaw is the raw [engines].recovery_cooldown_max
	// duration string. Load parses it into RecoveryCooldownMax.
	RecoveryCooldownMaxRaw string `toml:"recovery_cooldown_max"`
	// RecoveryCooldownMax caps the exponential recovery cooldown. Default
	// DefaultRecoveryCooldownMax.
	RecoveryCooldownMax time.Duration `toml:"-"`
	// RecoveryCooldownMaxSet records whether recovery_cooldown_max was present
	// in the TOML.
	RecoveryCooldownMaxSet bool `toml:"-"`

	// RecoveryMaxAttempts is the maximum number of recovery probes per unstable
	// episode (no stable READY window); -1 means unlimited. Default
	// DefaultRecoveryMaxAttempts.
	RecoveryMaxAttempts int `toml:"recovery_max_attempts"`
	// RecoveryMaxAttemptsSet records whether recovery_max_attempts was present
	// in the TOML so an explicit -1/0 is distinguishable from unset.
	RecoveryMaxAttemptsSet bool `toml:"-"`

	// Engine is the per-engine plugin spec list.
	Engine []EngineV2Spec `toml:"engine"`
}

// EngineV2Spec is one [[engines.engine]] entry.
//
// The supervisor consumes Name, Load, Config and Validate (as
// enginehost.EngineSpec). Enabled gates whether main forwards this spec to the
// supervisor at all.
//
// Validate is the cascade policy (SPEC §7.1, ADR-0007 §2.7): "warn" (default)
// excludes a failing engine and continues; "strict" makes any enabled engine
// failing spawn/handshake/negotiate/Validate (or missing its binary) fatal at
// boot.
type EngineV2Spec struct {
	// Name is the engine id; the supervisor matches it against the discovered
	// "voicego-engine-<name>" binary (SPEC_V2 §4.1). The four engines that exist
	// today: "espeak-ng", "rhvoice", "piper", "espeak" (classic).
	Name string `toml:"name"`
	// Enabled gates this engine. Default true (an omitted key is enabled).
	// EnabledSet records the TOML presence so Load can default an unset value to
	// true while preserving an explicit false. Disabling is an entry-level kill
	// switch: a disabled engine is NOT forwarded to the supervisor and its
	// binary/config existence is NOT enforced by Validate.
	Enabled bool `toml:"enabled"`
	// EnabledSet records whether enabled was present in the TOML so Load can
	// apply the true default only when it was unset.
	EnabledSet bool `toml:"-"`
	// Load is "eager" (default — spawn + validate at boot) or "lazy" (register;
	// spawn on first use) (SPEC_V2 §3, §3.1).
	Load string `toml:"load"`
	// Config is an OPTIONAL per-engine config path forwarded to the plugin via
	// VOICEGO_PLUGIN_CONFIG (SPEC_V2 §4.6); voicegod never opens it. When
	// non-empty Validate checks that it is a readable regular file so
	// misconfiguration surfaces at boot; when empty the host omits
	// VOICEGO_PLUGIN_CONFIG from the child environment.
	Config string `toml:"config"`
	// Validate is "warn" (DEFAULT — exclude-and-warn on cascade failure) or
	// "strict" (fatal at boot for enabled engines; lazy failure at first spawn
	// logs ERROR and fails that SPEAK while the daemon stays up) (SPEC_V2 §7.1,
	// ADR-0007 §2.7). Boot is fatal if ZERO engines end up available regardless
	// (D-V2-3).
	Validate string `toml:"validate"`
	// OutputModule optionally overrides [defaults].output_module as the sink
	// for this engine's utterances (v2.3 sink precedence: Request.OutputMod >
	// effective engine override > [defaults].output_module). Empty inherits
	// [defaults].output_module. It must name a loaded [[include.output]] sink
	// or the pseudo-name "auto" (pipewire -> alsa -> jack2 -> null among loaded
	// sinks). It lives on the root config because voicegod never opens the
	// plugin's own TOML config.
	OutputModule string `toml:"output_module"`

	// Provenance recorded by the loader (never decoded from TOML). SourcePath
	// is the resolved path of the file that supplied this entry (the root
	// config or a drop-in); DropIn is true for engines.d entries; DropInPath is
	// the resolved drop-in path when DropIn is true and empty otherwise.
	SourcePath string `toml:"-"`
	DropIn     bool   `toml:"-"`
	DropInPath string `toml:"-"`
}

// LoadEager / LoadLazy are the [[engines.engine]].load enum values.
const (
	LoadEagerToken = "eager"
	LoadLazyToken  = "lazy"
)

// EngineValidateWarn / EngineValidateStrict are the [[engines.engine]].validate
// enum values.
const (
	EngineValidateWarn   = "warn"
	EngineValidateStrict = "strict"
)

// TransportsSection mirrors the [transports] table of the root config. Each
// sub-table is default-disabled; the operator opts in by setting enabled =
// true. Validate requires at least one enabled transport.
type TransportsSection struct {
	// Unix configures the UNIX domain socket transport.
	Unix UnixTransportSection `toml:"unix"`
	// TCP configures the plain TCP transport. Default-disabled; the TCP
	// hardening policy (idle timeout, keepalive, connection limits) lands
	// in Phase 3.5/3.6, and mTLS in Phase 3.3.
	TCP TCPTransportSection `toml:"tcp"`
}

// UnixTransportSection mirrors [transports.unix].
type UnixTransportSection struct {
	// Enabled turns the UNIX transport on. Default false.
	Enabled bool `toml:"enabled"`
	// Path is the absolute UNIX socket path, env-expanded during Load.
	Path string `toml:"path"`
	// IdleTimeout is the per-connection idle read timeout as a Go duration
	// string ("30s", "1h"). Empty/unset means INFINITE (no timeout) for a
	// UNIX transport, preserving the long-lived idle connections that Orca
	// and spd-say hold over a filesystem-perm-gated local socket. An
	// explicit value is always honoured. Parsed into IdleTimeoutDur by Load.
	IdleTimeout string `toml:"idle_timeout"`
	// IdleTimeoutDur is the parsed IdleTimeout. Load fills it; a value of 0
	// means "unset" (the resolution to the per-transport default — infinite
	// for UNIX — happens at transport-build time in main).
	IdleTimeoutDur time.Duration `toml:"-"`
	// IdleTimeoutSet records whether IdleTimeout was present in the TOML, so
	// the transport builder can distinguish "explicitly 0 / infinite" from
	// "unset, apply the per-transport-type default".
	IdleTimeoutSet bool `toml:"-"`
	// MTLSEnabled wraps this UNIX transport in mutual TLS using the [mtls]
	// settings. Default false (plaintext). When true, [mtls] must supply a
	// valid cert/key/CA (Validate enforces). A UNIX socket is already
	// filesystem-perm gated; mTLS on it adds cryptographic peer identity on
	// top (and feeds the per-client limit a cert-serial instead of the shared
	// "@unix" key).
	MTLSEnabled bool `toml:"mtls_enabled"`
}

// TCPTransportSection mirrors [transports.tcp].
type TCPTransportSection struct {
	// Enabled turns the TCP transport on. Default false.
	Enabled bool `toml:"enabled"`
	// Host is the bind host (e.g. "127.0.0.1").
	Host string `toml:"host"`
	// Port is the TCP port (1..65535).
	Port int `toml:"port"`
	// IdleTimeout is the per-connection idle read timeout as a Go duration
	// string ("30s", "1h"). Empty/unset defaults to 1h for a TCP transport
	// (DoS protection: an idle TCP connection must not pin a session
	// goroutine forever). An explicit value (including "0s" for infinite) is
	// always honoured. Parsed into IdleTimeoutDur by Load.
	IdleTimeout string `toml:"idle_timeout"`
	// IdleTimeoutDur is the parsed IdleTimeout. Load fills it; the
	// per-transport-type default (1h for TCP when IdleTimeoutSet is false) is
	// applied at transport-build time in main.
	IdleTimeoutDur time.Duration `toml:"-"`
	// IdleTimeoutSet records whether IdleTimeout was present in the TOML.
	IdleTimeoutSet bool `toml:"-"`
	// PlainAllowed is the plain-TCP admission policy: one of "never",
	// "loopback_only", "subnets", "always". Default "loopback_only".
	PlainAllowed string `toml:"plain_allowed"`
	// PlainAllowedSubnets is the CIDR allow-list consulted when
	// PlainAllowed == "subnets". Each entry must parse via net.ParseCIDR.
	PlainAllowedSubnets []string `toml:"plain_allowed_subnets"`
	// MTLSEnabled wraps this TCP transport in mutual TLS using the [mtls]
	// settings. Default false (plaintext). When true, [mtls] must supply a
	// valid cert/key/CA (Validate enforces). A TLS-wrapped TCP transport does
	// NOT apply the plain-TCP admission policy (PlainAllowed / subnets): TLS
	// is the authentication, so the plaintext IP gate is absent on the TLS
	// path (the base listener under TLS is built without a PlainPolicy).
	MTLSEnabled bool `toml:"mtls_enabled"`
}

// SSIPSection mirrors the [ssip] table of the root config.
type SSIPSection struct {
	// ReplyCodeProfile selects the SSIP error-code numbering: "upstream"
	// (default; speech-dispatcher msg.h numbers) or "legacy" (voicego's
	// historical 4xx family, deprecated for one release).
	ReplyCodeProfile string `toml:"reply_code_profile"`
	// Limits holds the connection-count limits applied per transport.
	Limits SSIPLimitsSection `toml:"limits"`
}

// SSIPLimitsSection mirrors [ssip.limits]. Both limits are applied
// per-transport (each enabled transport gets its own counters).
type SSIPLimitsSection struct {
	// MaxConnections is the maximum number of concurrent sessions a single
	// transport will hold. Default 1000. Must be > 0.
	MaxConnections int `toml:"max_connections"`
	// MaxConnectionsPerClient is the maximum number of concurrent sessions a
	// single client identity (currently the peer IP; cert-serial after
	// mTLS) may hold on one transport. Default 10. Must be > 0.
	MaxConnectionsPerClient int `toml:"max_connections_per_client"`
	// MaxFrameSize is the per-frame payload cap (bytes) for the OPTIONAL
	// binary-SSIP wire format (Phase 3.4). Default 1 MiB
	// (DefaultMaxFrameSize); hard ceiling 16 MiB (MaxFrameSizeCeiling). Must
	// be > 0 and <= the ceiling (Validate rejects an over-ceiling value).
	// Only consulted on a binary connection; text SSIP ignores it.
	MaxFrameSize int `toml:"max_frame_size"`
	// MaxDataBytes is the total decoded SPEAK data-body cap (bytes) for a
	// text-mode SSIP SPEAK block (dot-stuffing removed, embedded newlines
	// counted). Default 4 MiB (DefaultMaxDataBytes), raised to at least
	// MaxFrameSize when unset; hard ceiling 16 MiB (MaxDataBytesCeiling).
	// Must be > 0, <= MaxDataBytesCeiling, and >= MaxFrameSize (so the binary
	// data-frame cap can never exceed it). An over-cap text block closes the
	// connection with no unbounded buffering.
	MaxDataBytes int `toml:"max_data_bytes"`
}

// MTLSSection mirrors the [mtls] table of the root config. It is the
// process-wide mutual-TLS configuration shared by every TLS-wrapped transport
// (a transport opts in via its own mtls_enabled bool). When NO transport sets
// mtls_enabled = true the whole section is ignored and the server runs exactly
// as before (plaintext); a config with no [mtls] stays backward-compatible.
//
// When ANY transport has mtls_enabled = true, Validate requires ServerCert,
// ServerKey and CAPath to be present and to load at startup (fatal otherwise,
// owner point 5). RevokedSerialsPath is optional (missing → empty revoked set,
// WARN at startup).
type MTLSSection struct {
	// ServerCert is the path to the PEM server certificate (leaf, EKU
	// ServerAuth). Env-expanded during Load. Required when mTLS is enabled.
	ServerCert string `toml:"server_cert"`
	// ServerKey is the path to the PEM server private key matching ServerCert.
	// Env-expanded during Load. Required when mTLS is enabled. The cert and
	// key are loaded and swapped as ONE unit on reload (never a half-swap).
	ServerKey string `toml:"server_key"`
	// CAPath is the path to the PEM bundle of client-CA certificates used as
	// the trust anchor for RequireAndVerifyClientCert. Env-expanded during
	// Load. Required when mTLS is enabled. The CA pool is loaded once at
	// startup and NOT hot-reloaded (a CA rotation is a restart-level event).
	CAPath string `toml:"ca_path"`
	// RevokedSerialsPath is the optional path to the revoked-serials file
	// (hex serial per line; "#" comments; blank lines ignored). Env-expanded
	// during Load. Missing/unreadable at startup → empty set + WARN (not
	// fatal). Reloaded periodically and on SIGHUP.
	RevokedSerialsPath string `toml:"revoked_serials_path"`
	// RevokedCheckInterval is the periodic revoked-set reload interval as a Go
	// duration string ("5m", "1h"). Empty/unset → 5m default. Parsed into
	// RevokedCheckIntervalDur by Load.
	RevokedCheckInterval string `toml:"revoked_check_interval"`
	// RevokedCheckIntervalDur is the parsed RevokedCheckInterval. Load fills
	// it; 0 means "unset" (the 5m default is applied at TLS-manager-build time
	// in main).
	RevokedCheckIntervalDur time.Duration `toml:"-"`
	// MinTLSVersion is the minimum negotiated TLS version. Only "1.3" is
	// accepted (TLS 1.3 only, owner point 1). Empty/unset → "1.3". Anything
	// below 1.3 is rejected by Validate; there is no cipher_suites knob (Go
	// fixes the TLS 1.3 suites at runtime).
	MinTLSVersion string `toml:"min_tls_version"`
	// AutoReloadOnChange toggles the fsnotify directory watch of the cert/key
	// (and revoked) directory. Default true. SIGHUP always triggers a reload
	// regardless of this flag.
	AutoReloadOnChange bool `toml:"auto_reload_on_change"`
	// AutoReloadOnChangeSet records whether auto_reload_on_change was present
	// in the TOML, so Load can apply the true default only when it was unset
	// (an explicit false must be honoured).
	AutoReloadOnChangeSet bool `toml:"-"`
}

// ServerSection mirrors the [server] table of the root config.
type ServerSection struct {
	// Socket is the absolute path to the UNIX domain socket. Env-expanded
	// during Load (e.g. "$XDG_RUNTIME_DIR/voicego.sock").
	Socket string `toml:"socket"`
	// LogLevel is one of "debug" | "info" | "warn" | "error" (case-insensitive,
	// surrounding whitespace trimmed by Load; "warning" is accepted as "warn";
	// unrecognised values fall back to "info" at parse time).
	LogLevel string `toml:"log_level"`
	// LogFormat selects the slog output format: "text" (default) or "json".
	// The provisional pre-config logger is always text.
	LogFormat string `toml:"log_format"`
	// LogFile, when non-empty, redirects the daemon's structured log output to
	// a rotating regular file (mode 0600) instead of stderr/journald. Env-expanded
	// during Load. Empty keeps stderr.
	LogFile string `toml:"log_file"`
	// LogRotateMB is the size threshold in MiB at which LogFile is rotated to
	// <log_file>.1 (default 10; valid range 1..1024). Presence-aware so an
	// explicit 0 is rejected rather than treated as unset.
	LogRotateMB int `toml:"log_rotate_mb"`
	// LogRotateMBSet records whether LogRotateMB was present in the TOML.
	LogRotateMBSet bool `toml:"-"`
	// LogRotateKeep is the number of rotated files retained (default 5; valid
	// range 0..100). Explicit 0 means keep no old files.
	LogRotateKeep int `toml:"log_rotate_keep"`
	// LogRotateKeepSet records whether LogRotateKeep was present in the TOML,
	// so an explicit 0 is distinguishable from unset.
	LogRotateKeepSet bool `toml:"-"`
	// PprofAddr enables the pprof/debug HTTP server when non-empty. The value
	// is env-expanded during Load and normalized/validated by Validate:
	// host:port (or :port) with empty host and "localhost" normalizing to
	// 127.0.0.1 (loopback by default); port 0 is accepted (the actual bound
	// port is logged). A bind failure is fatal at startup.
	PprofAddr string `toml:"pprof_addr"`
	// MetricsAddr enables the dedicated Prometheus metrics HTTP server when
	// non-empty (empty = disabled, the default). Same address syntax and
	// normalization rules as PprofAddr. The endpoint serves exactly /metrics
	// (GET/HEAD) and nothing else. A bind failure is fatal at startup.
	MetricsAddr string `toml:"metrics_addr"`
	// MetricsCacheMS is the exposition cache TTL in milliseconds for the
	// metrics endpoint: 0 disables caching (render per scrape); absent defaults
	// to DefaultMetricsCacheMS (1000); valid range 0..MaxMetricsCacheMS.
	MetricsCacheMS int `toml:"metrics_cache_ms"`
	// MetricsCacheMSSet records whether MetricsCacheMS was present in the TOML,
	// so Load can apply the 1000 ms default only when the key was absent while
	// preserving an explicit 0 (cache disabled).
	MetricsCacheMSSet bool `toml:"-"`
	// QueueSize is the bounded per-triple queue depth (DESIGN_PHASE1 §5.1,
	// OPEN-AUDIT-H default 64).
	QueueSize int `toml:"queue_size"`
	// SinkOpenTimeoutMS bounds one attempt to open an audio device, in
	// milliseconds. 0 selects the default (1500). While the device is down a
	// SPEAK fails after at most this long.
	SinkOpenTimeoutMS int `toml:"sink_open_timeout_ms"`
	// MetricsInterval is the periodic metrics snapshot cadence as a Go duration
	// string ("60s", "5m"). Empty/unset defaults to 60s; "0s" disables the
	// periodic metrics log line. Parsed into MetricsIntervalDur by Load.
	MetricsInterval string `toml:"metrics_interval"`
	// MetricsIntervalDur is the parsed MetricsInterval. Load fills it; an
	// unset value becomes DefaultMetricsInterval (60s). Validate rejects
	// negative values; zero disables periodic reporting.
	MetricsIntervalDur time.Duration `toml:"-"`
	// MetricsIntervalSet records whether MetricsInterval was present in the
	// TOML, so an explicit "0s" is distinguishable from unset.
	MetricsIntervalSet bool `toml:"-"`
	// SinkPrewarm enables asynchronous prewarm of the [defaults].output_module
	// sink at startup. Presence-aware: absent defaults to true; an explicit
	// false restores pure lazy open.
	SinkPrewarm bool `toml:"sink_prewarm"`
	// SinkPrewarmSet records whether SinkPrewarm was present in the TOML, so
	// the true default is applied only when the key was absent.
	SinkPrewarmSet bool `toml:"-"`
	// SinkPrewarmRateHz is the requested device-open sample rate for prewarm
	// (mono S16LE). 0/unset selects DefaultSinkPrewarmRateHz (22050); explicit
	// values must be within MinSinkPrewarmRateHz..MaxSinkPrewarmRateHz.
	SinkPrewarmRateHz int `toml:"sink_prewarm_rate_hz"`
}

// DefaultsSection mirrors the [defaults] table of the root config.
type DefaultsSection struct {
	// Engine names the default speech engine. Must match a loaded engine.
	Engine string `toml:"engine"`
	// Language is the default BCP-47 language tag.
	Language string `toml:"language"`
	// Voice is the default voice name within the default engine.
	Voice string `toml:"voice"`
	// OutputModule is the default sink name. Must match a loaded sink or be
	// "auto" (OutputModuleAuto).
	OutputModule string `toml:"output_module"`
	// Params are the default wire-shape (0..100 SSIP scale) params.
	Params DefaultsParams `toml:"params"`

	// MaxDataBytes carries [ssip.limits].max_data_bytes from Load to the
	// server constructor, which receives DefaultsSection as its config carrier.
	// It is NOT a TOML key (toml:"-"): operators set the value under
	// [ssip.limits]. Zero means "use the built-in default" for callers that
	// construct DefaultsSection directly (tests).
	MaxDataBytes int `toml:"-"`
}

// DefaultsParams mirrors [defaults.params] — wire-shape (SSIP 0..100) values
// before engine.Normalize converts them to engine-native units.
type DefaultsParams struct {
	// Rate is the SSIP-scale default rate.
	Rate int `toml:"rate"`
	// Pitch is the SSIP-scale default pitch.
	Pitch int `toml:"pitch"`
	// Volume is the SSIP-scale default volume.
	Volume int `toml:"volume"`
}

// IncludeSection mirrors the [include] table of the root config.
type IncludeSection struct {
	// Speech enumerates per-engine config file paths to load.
	Speech []IncludeEntry `toml:"speech"`
	// Output enumerates per-output-module config file paths to load.
	Output []IncludeEntry `toml:"output"`
}

// IncludeEntry is one [[include.speech]] or [[include.output]] table entry.
type IncludeEntry struct {
	// Path is the absolute path to the included TOML file. Env-expanded
	// during Load.
	Path string `toml:"path"`
}

// Engine is the typed shape of a per-engine config.toml file (DESIGN_PHASE1
// §5.2). The Extra map is populated by a second TOML pass; see Loaded for the
// raw bytes the engine factory uses to rebuild its own typed shape.
type Engine struct {
	// Name is the unique engine identifier matching engine.Register's key.
	Name string `toml:"name"`
	// OutputModule optionally overrides Defaults.OutputModule for this engine.
	OutputModule string `toml:"output_module"`
	// PoolSize is the LRU voice cache size; default 1.
	PoolSize int `toml:"pool_size"`
	// Params carries the engine's per-parameter clamp ranges.
	Params EngineParams `toml:"params"`
	// Voices enumerates the engine's configured voices.
	Voices []EngineVoice `toml:"voices"`
	// Extra holds engine-specific opaque options. The root loader does not
	// populate this; the engine factory rebuilds it from the engine config's
	// raw bytes (Loaded.EngineBytes).
	Extra map[string]any `toml:"-"`
}

// EngineParams mirrors [params] inside an engine config.
type EngineParams struct {
	// Bounds carries the per-parameter clamp ranges.
	Bounds ParamBounds `toml:"bounds"`
}

// ParamBounds mirrors [params.bounds] inside an engine config.
type ParamBounds struct {
	// Rate is the allowed range for SynthRequest.Rate.
	Rate Range `toml:"rate"`
	// Pitch is the allowed range for SynthRequest.Pitch.
	Pitch Range `toml:"pitch"`
	// Volume is the allowed range for SynthRequest.Volume.
	Volume Range `toml:"volume"`
}

// Range is the inclusive [min, max] interval as it appears in TOML.
type Range struct {
	// Min is the inclusive lower bound.
	Min int `toml:"min"`
	// Max is the inclusive upper bound.
	Max int `toml:"max"`
}

// EngineVoice is one [[voices]] entry inside an engine config.
type EngineVoice struct {
	// Name is the engine-local voice identifier.
	Name string `toml:"name"`
	// Language is the BCP-47 language tag.
	Language string `toml:"language"`
	// Preload requests this voice be loaded at startup via PreloadingEngine.
	Preload bool `toml:"preload"`
}

// Output is the typed shape of a per-output-module config.toml file
// (DESIGN_PHASE1 §5.3). Extra is engine-/sink-specific.
type Output struct {
	// Name is the backend-kind identifier matching the sink plugin name
	// ("alsa", "jack2", "pipewire", "null"). Several output entries may share
	// one backend kind when each has a distinct Endpoint.
	Name string `toml:"name"`
	// Endpoint is the optional host-side output endpoint ID (ADR-0016). When
	// empty the endpoint ID defaults to Name, preserving legacy behaviour.
	Endpoint string `toml:"endpoint"`
	// Extra holds sink-specific opaque options (alsa device name, jack
	// server name, ...). The root loader does not populate this; the sink
	// factory rebuilds it from the output config's raw bytes
	// (Loaded.OutputBytes).
	Extra map[string]any `toml:"-"`
}

// EndpointID returns the configured endpoint identity: Endpoint when set,
// otherwise the backend kind Name (legacy configs).
func (o Output) EndpointID() string {
	if o.Endpoint != "" {
		return o.Endpoint
	}
	return o.Name
}
