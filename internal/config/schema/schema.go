// Package schema holds the static metadata for voicego configuration keys
// (ADR-0017 report §3.1, §3.2, §3.4): type, bounds, enum, default, reload
// class and description. It is pure metadata (stdlib only) shared by ctl,
// configedit and lint; the daemon's loader and validator remain the
// authoritative acceptance checks.
package schema

import (
	"sort"
	"time"
)

// ReloadClass tells whether a key can be applied to a running daemon without a
// restart.
type ReloadClass string

const (
	// ReloadLive keys are reconciled by a live reload.
	ReloadLive ReloadClass = "live"
	// ReloadRestart keys require a daemon restart.
	ReloadRestart ReloadClass = "restart"
)

// Kind is the value type of a configuration key.
type Kind string

const (
	KindString     Kind = "string"
	KindInteger    Kind = "integer"
	KindNumber     Kind = "number"
	KindBoolean    Kind = "boolean"
	KindPath       Kind = "path"
	KindStringList Kind = "string_list"
	KindDuration   Kind = "duration"
	KindEnum       Kind = "enum"
	KindBytes      Kind = "bytes"
	KindTable      Kind = "table"
)

// Target says which config file kind a key lives in.
type Target string

const (
	TargetRoot   Target = "root"
	TargetEngine Target = "engine"
	TargetOutput Target = "output"
)

// Key describes one configuration key. Min/Max are inclusive numeric bounds;
// for KindDuration they are bounds in time.Duration nanoseconds. Default is
// the textual default value ("" means no default or intentionally empty).
type Key struct {
	Path        string // "defaults.engine"
	Kind        Kind
	Enum        []string // allowed values for KindEnum
	Min, Max    *int64   // numeric bounds; durations in Go duration nanoseconds
	Default     string
	Reload      ReloadClass
	Description string
	Target      Target // root | engine | output
}

// Table is an ordered set of key descriptors.
type Table []Key

// Lookup returns the key descriptor with the exact path.
func (t Table) Lookup(path string) (Key, bool) {
	for _, k := range t {
		if k.Path == path {
			return k, true
		}
	}
	return Key{}, false
}

// Paths returns all key paths in table order.
func (t Table) Paths() []string {
	out := make([]string, len(t))
	for i, k := range t {
		out[i] = k.Path
	}
	return out
}

// Filter returns the keys satisfying keep, preserving table order.
func (t Table) Filter(keep func(Key) bool) Table {
	var out Table
	for _, k := range t {
		if keep(k) {
			out = append(out, k)
		}
	}
	return out
}

// ByTarget returns keys living in the given file kind.
func (t Table) ByTarget(target Target) Table {
	return t.Filter(func(k Key) bool { return k.Target == target })
}

// ByReload returns keys with the given reload class.
func (t Table) ByReload(class ReloadClass) Table {
	return t.Filter(func(k Key) bool { return k.Reload == class })
}

func i64(v int64) *int64 { return &v }

func dur(d time.Duration) *int64 {
	v := int64(d)
	return &v
}

// Root is the exhaustive metadata table for the root voicego.toml file. It
// covers every loader-recognized key, including legacy compatibility keys
// ([server].socket, [[include.speech]]) and the plugin engine stanza fields.
var Root = Table{
	// [server] — process-level settings, immutable while running.
	{
		Path: "server.log_level", Kind: KindEnum,
		Enum:        []string{"debug", "info", "warn", "error"},
		Default:     "info",
		Reload:      ReloadRestart,
		Description: "Log verbosity for the daemon and its engine plugins; case-insensitive, 'warning' is accepted as 'warn' and unknown names fall back to info.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.log_format",
		Kind:        KindEnum,
		Enum:        []string{"text", "json"},
		Default:     "text",
		Reload:      ReloadRestart,
		Description: "Log output encoding: human-readable text or one JSON object per line.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.log_file",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Path of a size-rotated log file; empty logs to stderr.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.log_rotate_mb",
		Kind:        KindInteger,
		Min:         i64(1),
		Max:         i64(1024),
		Default:     "10",
		Reload:      ReloadRestart,
		Description: "Log file rotation threshold in MiB.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.log_rotate_keep",
		Kind:        KindInteger,
		Min:         i64(0),
		Max:         i64(100),
		Default:     "5",
		Reload:      ReloadRestart,
		Description: "Number of rotated log files retained; 0 keeps none.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.queue_size",
		Kind:        KindInteger,
		Min:         i64(0),
		Max:         i64(1024),
		Default:     "64",
		Reload:      ReloadRestart,
		Description: "Per-worker bounded priority queue capacity; 0 selects the default 64, explicit values are 1..1024.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.sink_open_timeout_ms",
		Kind:        KindInteger,
		Min:         i64(0),
		Default:     "1500",
		Reload:      ReloadRestart,
		Description: "Timeout in milliseconds for opening an output sink; 0 selects the built-in default.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.pprof_addr",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Listen address for the pprof debug endpoint; empty disables it.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.metrics_addr",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Listen address for the Prometheus metrics endpoint; empty disables it.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.metrics_cache_ms",
		Kind:        KindInteger,
		Min:         i64(0),
		Max:         i64(60000),
		Default:     "1000",
		Reload:      ReloadRestart,
		Description: "Prometheus exposition cache TTL in milliseconds; 0 disables caching.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.metrics_interval",
		Kind:        KindDuration,
		Min:         dur(0),
		Default:     "60s",
		Reload:      ReloadRestart,
		Description: "Periodic metrics snapshot interval (Go duration); 0s disables periodic reporting.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.sink_prewarm",
		Kind:        KindBoolean,
		Default:     "true",
		Reload:      ReloadRestart,
		Description: "Open the default output sink shortly after service start to warm the device.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.sink_prewarm_rate_hz",
		Kind:        KindInteger,
		Min:         i64(0),
		Max:         i64(192000),
		Default:     "22050",
		Reload:      ReloadRestart,
		Description: "Sample rate requested for startup sink prewarm; 0 selects 22050, nonzero values must be 8000..192000.",
		Target:      TargetRoot,
	},
	{
		Path:        "server.socket",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Legacy UNIX socket path alias; used only when no [transports.*] section is present. Prefer transports.unix.path.",
		Target:      TargetRoot,
	},

	// [transports.unix] — listener settings, immutable after boot.
	{
		Path:        "transports.unix.enabled",
		Kind:        KindBoolean,
		Default:     "false",
		Reload:      ReloadRestart,
		Description: "Enable the UNIX-domain socket SSIP listener.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.unix.path",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "UNIX socket path; required when the UNIX transport is enabled.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.unix.idle_timeout",
		Kind:        KindDuration,
		Min:         dur(0),
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Idle read timeout for UNIX-socket connections (Go duration); empty uses the transport default.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.unix.mtls_enabled",
		Kind:        KindBoolean,
		Default:     "false",
		Reload:      ReloadRestart,
		Description: "Wrap the UNIX transport in mutual TLS using [mtls] settings.",
		Target:      TargetRoot,
	},
	// [transports.tcp]
	{
		Path:        "transports.tcp.enabled",
		Kind:        KindBoolean,
		Default:     "false",
		Reload:      ReloadRestart,
		Description: "Enable the TCP SSIP listener.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.tcp.host",
		Kind:        KindString,
		Default:     "127.0.0.1",
		Reload:      ReloadRestart,
		Description: "Bind address for the TCP listener.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.tcp.port",
		Kind:        KindInteger,
		Min:         i64(1),
		Max:         i64(65535),
		Default:     "6560",
		Reload:      ReloadRestart,
		Description: "TCP listen port (1..65535).",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.tcp.idle_timeout",
		Kind:        KindDuration,
		Min:         dur(0),
		Default:     "1h",
		Reload:      ReloadRestart,
		Description: "Idle read timeout for TCP connections (Go duration); empty uses the 1h default.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.tcp.plain_allowed",
		Kind:        KindEnum,
		Enum:        []string{"never", "loopback_only", "subnets", "always"},
		Default:     "loopback_only",
		Reload:      ReloadRestart,
		Description: "Admission policy for plaintext TCP connections when the listener is not mTLS-only.",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.tcp.plain_allowed_subnets",
		Kind:        KindStringList,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Non-empty CIDR list permitted to connect in plaintext when plain_allowed = \"subnets\".",
		Target:      TargetRoot,
	},
	{
		Path:        "transports.tcp.mtls_enabled",
		Kind:        KindBoolean,
		Default:     "false",
		Reload:      ReloadRestart,
		Description: "Require mutual TLS on the TCP listener using [mtls] settings.",
		Target:      TargetRoot,
	},

	// [ssip] — protocol front-end settings.
	{
		Path:        "ssip.reply_code_profile",
		Kind:        KindEnum,
		Enum:        []string{"upstream", "legacy"},
		Default:     "upstream",
		Reload:      ReloadRestart,
		Description: "SSIP reply-code numbering profile: upstream speech-dispatcher numbers or the deprecated legacy voicego family.",
		Target:      TargetRoot,
	},
	{
		Path:        "ssip.limits.max_connections",
		Kind:        KindInteger,
		Min:         i64(1),
		Default:     "1000",
		Reload:      ReloadRestart,
		Description: "Per-transport session ceiling.",
		Target:      TargetRoot,
	},
	{
		Path:        "ssip.limits.max_connections_per_client",
		Kind:        KindInteger,
		Min:         i64(1),
		Default:     "10",
		Reload:      ReloadRestart,
		Description: "Per-peer-identity session ceiling on one transport.",
		Target:      TargetRoot,
	},
	{
		Path:        "ssip.limits.max_frame_size",
		Kind:        KindInteger,
		Min:         i64(1),
		Max:         i64(16 << 20),
		Default:     "1048576",
		Reload:      ReloadRestart,
		Description: "Binary-SSIP frame size cap in bytes (hard ceiling 16 MiB).",
		Target:      TargetRoot,
	},
	{
		Path:        "ssip.limits.max_data_bytes",
		Kind:        KindInteger,
		Min:         i64(1),
		Max:         i64(16 << 20),
		Default:     "4194304",
		Reload:      ReloadRestart,
		Description: "Total decoded SPEAK data-body cap in bytes; must be >= max_frame_size and <= 16 MiB.",
		Target:      TargetRoot,
	},

	// [mtls] — shared by every TLS-wrapped transport.
	{
		Path:        "mtls.server_cert",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "PEM server certificate chain; mandatory when any transport enables mTLS.",
		Target:      TargetRoot,
	},
	{
		Path:        "mtls.server_key",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "PEM server private key; mandatory when any transport enables mTLS.",
		Target:      TargetRoot,
	},
	{
		Path:        "mtls.ca_path",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "PEM CA bundle trusted for client certificates.",
		Target:      TargetRoot,
	},
	{
		Path:        "mtls.revoked_serials_path",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "File listing revoked client certificate serial numbers.",
		Target:      TargetRoot,
	},
	{
		Path:        "mtls.revoked_check_interval",
		Kind:        KindDuration,
		Min:         dur(0),
		Default:     "5m",
		Reload:      ReloadRestart,
		Description: "Interval for reloading the revoked-serials file (Go duration).",
		Target:      TargetRoot,
	},
	{
		Path:        "mtls.min_tls_version",
		Kind:        KindEnum,
		Enum:        []string{"1.3"},
		Default:     "1.3",
		Reload:      ReloadRestart,
		Description: "Minimum accepted TLS version; only TLS 1.3 is supported.",
		Target:      TargetRoot,
	},
	{
		Path:        "mtls.auto_reload_on_change",
		Kind:        KindBoolean,
		Default:     "true",
		Reload:      ReloadRestart,
		Description: "Watch certificate and key files and reload them on change; SIGHUP always triggers a reload.",
		Target:      TargetRoot,
	},

	// [defaults] — applied to SSIP requests that omit them.
	{
		Path:        "defaults.engine",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Default engine name for requests without an explicit SET SELF ENGINE.",
		Target:      TargetRoot,
	},
	{
		Path:        "defaults.language",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Default BCP-47 language tag for requests without one.",
		Target:      TargetRoot,
	},
	{
		Path:        "defaults.voice",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Default engine-local voice name.",
		Target:      TargetRoot,
	},
	{
		Path:        "defaults.output_module",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Default output endpoint id, or \"auto\" to pick the first usable loaded sink.",
		Target:      TargetRoot,
	},
	{
		Path:        "defaults.params.rate",
		Kind:        KindInteger,
		Default:     "0",
		Reload:      ReloadLive,
		Description: "Default wire-shape SSIP rate parameter.",
		Target:      TargetRoot,
	},
	{
		Path:        "defaults.params.pitch",
		Kind:        KindInteger,
		Default:     "0",
		Reload:      ReloadLive,
		Description: "Default wire-shape SSIP pitch parameter.",
		Target:      TargetRoot,
	},
	{
		Path:        "defaults.params.volume",
		Kind:        KindInteger,
		Default:     "0",
		Reload:      ReloadLive,
		Description: "Default wire-shape SSIP volume parameter.",
		Target:      TargetRoot,
	},

	// [engines] — v2 plugin supervisor settings and per-engine stanzas.
	{
		Path:        "engines.plugin_dir",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Plugin search directory prepended to the default search path; discovery re-runs on reload.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.recovery_cooldown",
		Kind:        KindDuration,
		Min:         dur(0),
		Max:         dur(24 * time.Hour),
		Default:     "10s",
		Reload:      ReloadLive,
		Description: "Base cooldown after an engine enters DEAD (Go duration, 0s disables recovery); applies to subsequent crash events.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.recovery_cooldown_max",
		Kind:        KindDuration,
		Min:         dur(time.Second),
		Max:         dur(24 * time.Hour),
		Default:     "5m",
		Reload:      ReloadLive,
		Description: "Upper bound of the exponential recovery cooldown (1s..24h, >= recovery_cooldown).",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.recovery_max_attempts",
		Kind:        KindInteger,
		Min:         i64(-1),
		Max:         i64(1000),
		Default:     "5",
		Reload:      ReloadLive,
		Description: "Recovery probe budget per unstable episode: -1 for unlimited or 1..1000; 0 is rejected.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.engine.name",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Engine plugin name (read-only; rename with engine add/remove). Must match [A-Za-z0-9][A-Za-z0-9._-]* and at most 64 characters.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.engine.enabled",
		Kind:        KindBoolean,
		Default:     "true",
		Reload:      ReloadLive,
		Description: "Whether the engine entry is managed by the supervisor.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.engine.load",
		Kind:        KindEnum,
		Enum:        []string{"eager", "lazy"},
		Default:     "eager",
		Reload:      ReloadLive,
		Description: "Engine spawn policy: eager at boot or lazy on first use.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.engine.config",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Path to the engine plugin's TOML config file; changes are applied by replacing the engine process.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.engine.validate",
		Kind:        KindEnum,
		Enum:        []string{"warn", "strict"},
		Default:     "warn",
		Reload:      ReloadLive,
		Description: "Validation failure policy: warn-and-exclude or strict boot failure.",
		Target:      TargetRoot,
	},
	{
		Path:        "engines.engine.output_module",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadLive,
		Description: "Optional output endpoint id overriding defaults.output_module for this engine.",
		Target:      TargetRoot,
	},

	// [[include]] — file lists.
	{
		Path:        "include.output.path",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Path of an output endpoint TOML file loaded at daemon start; endpoint additions/removals require a restart.",
		Target:      TargetRoot,
	},
	{
		Path:        "include.speech.path",
		Kind:        KindPath,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Path of a legacy in-process speech engine TOML file.",
		Target:      TargetRoot,
	},
}

// OutputCommon describes the shared envelope keys of an output endpoint TOML
// file (ADR-0017 report §3.4). Output files are lenient: unknown keys are
// ignored by sinks.
var OutputCommon = Table{
	{
		Path:        "endpoint",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Optional explicit endpoint id; legacy files without it use the name key as the id. Must not be \"auto\".",
		Target:      TargetOutput,
	},
	{
		Path:        "name",
		Kind:        KindString,
		Default:     "",
		Reload:      ReloadRestart,
		Description: "Output backend kind: alsa, pipewire, jack2 or null. Legacy files also use it as the endpoint id.",
		Target:      TargetOutput,
	},
}

// OutputHints maps known output backend kinds to their backend-specific key
// hints. Unknown kinds and unknown keys are allowed by sinks; hints drive ctl
// editing and validation.
var OutputHints = map[string]Table{
	"alsa": {
		{
			Path:        "device",
			Kind:        KindString,
			Default:     "default",
			Reload:      ReloadRestart,
			Description: "ALSA PCM device name passed to snd_pcm_open as given (mandatory at Open).",
			Target:      TargetOutput,
		},
		{
			Path:        "period_us",
			Kind:        KindInteger,
			Min:         i64(1),
			Default:     "10000",
			Reload:      ReloadRestart,
			Description: "Target hardware period in microseconds.",
			Target:      TargetOutput,
		},
		{
			Path:        "buffer_us",
			Kind:        KindInteger,
			Min:         i64(1),
			Default:     "30000",
			Reload:      ReloadRestart,
			Description: "Target ring buffer size in microseconds.",
			Target:      TargetOutput,
		},
		{
			Path:        "max_chunk_frames",
			Kind:        KindInteger,
			Min:         i64(1),
			Default:     "65536",
			Reload:      ReloadRestart,
			Description: "Scratch ceiling for the largest per-Write mono S16LE frame chunk.",
			Target:      TargetOutput,
		},
		{
			Path:        "headroom_db",
			Kind:        KindNumber,
			Default:     "3.0",
			Reload:      ReloadRestart,
			Description: "Anti-clip attenuation in dB applied before ALSA writes; 0 disables scaling, negative values are rejected.",
			Target:      TargetOutput,
		},
	},
	"pipewire": {
		{
			Path:        "target",
			Kind:        KindString,
			Default:     "",
			Reload:      ReloadRestart,
			Description: "PipeWire output node name or id; empty follows the default sink.",
			Target:      TargetOutput,
		},
		{
			Path:        "rate",
			Kind:        KindInteger,
			Min:         i64(0),
			Max:         i64(192000),
			Default:     "48000",
			Reload:      ReloadRestart,
			Description: "Device sample rate in Hz; 0 selects 48000, explicit values are 8000..192000.",
			Target:      TargetOutput,
		},
		{
			Path:        "format",
			Kind:        KindEnum,
			Enum:        []string{"f32le", "s16le"},
			Default:     "f32le",
			Reload:      ReloadRestart,
			Description: "Stereo interleaved sample format (case-insensitive).",
			Target:      TargetOutput,
		},
		{
			Path:        "latency_ms",
			Kind:        KindInteger,
			Min:         i64(1),
			Max:         i64(1000),
			Default:     "20",
			Reload:      ReloadRestart,
			Description: "Requested PipeWire graph latency in milliseconds (1..1000).",
			Target:      TargetOutput,
		},
		{
			Path:        "ring_periods",
			Kind:        KindInteger,
			Min:         i64(2),
			Default:     "8",
			Reload:      ReloadRestart,
			Description: "Ring buffer size in latency periods (>= 2).",
			Target:      TargetOutput,
		},
		{
			Path:        "max_chunk_frames",
			Kind:        KindInteger,
			Min:         i64(1),
			Default:     "65536",
			Reload:      ReloadRestart,
			Description: "Scratch ceiling for the largest mono engine chunk in frames.",
			Target:      TargetOutput,
		},
		{
			Path:        "drain_fudge_ms",
			Kind:        KindInteger,
			Min:         i64(0),
			Default:     "20",
			Reload:      ReloadRestart,
			Description: "Extra tail wait in milliseconds after the ring drains before Drain returns.",
			Target:      TargetOutput,
		},
		{
			Path:        "drain_timeout_ms",
			Kind:        KindInteger,
			Min:         i64(0),
			Default:     "0",
			Reload:      ReloadRestart,
			Description: "Drain deadline override in milliseconds; 0 derives it from the utterance duration.",
			Target:      TargetOutput,
		},
		{
			Path:        "client_name",
			Kind:        KindString,
			Default:     "voicego",
			Reload:      ReloadRestart,
			Description: "Base name for the PipeWire media/node stream (non-empty).",
			Target:      TargetOutput,
		},
	},
	"jack2": {
		{
			Path:        "client_name",
			Kind:        KindString,
			Default:     "voicego",
			Reload:      ReloadRestart,
			Description: "JACK client name requested from jack_client_open.",
			Target:      TargetOutput,
		},
		{
			Path:        "ports",
			Kind:        KindStringList,
			Default:     "system:playback_1,system:playback_2",
			Reload:      ReloadRestart,
			Description: "Ordered list of exactly two JACK system ports the output ports auto-connect to.",
			Target:      TargetOutput,
		},
		{
			Path:        "drain_fudge_ms",
			Kind:        KindInteger,
			Min:         i64(0),
			Default:     "20",
			Reload:      ReloadRestart,
			Description: "Extra tail wait in milliseconds at the end of Drain to absorb jackd period jitter.",
			Target:      TargetOutput,
		},
		{
			Path:        "drain_timeout_ms",
			Kind:        KindInteger,
			Min:         i64(0),
			Default:     "0",
			Reload:      ReloadRestart,
			Description: "Drain deadline override in milliseconds; 0 derives it from the utterance duration.",
			Target:      TargetOutput,
		},
		{
			Path:        "ring_periods",
			Kind:        KindInteger,
			Min:         i64(2),
			Default:     "8",
			Reload:      ReloadRestart,
			Description: "JACK ringbuffer size in periods (>= 2); the legacy alias ringbuffer_periods is also accepted and ring_periods wins.",
			Target:      TargetOutput,
		},
		{
			Path:        "max_chunk_frames",
			Kind:        KindInteger,
			Min:         i64(1),
			Default:     "65536",
			Reload:      ReloadRestart,
			Description: "Scratch ceiling for the largest mono engine chunk in frames.",
			Target:      TargetOutput,
		},
	},
	"null": {},
}

// OutputKinds returns the known output backend kinds sorted lexically.
func OutputKinds() []string {
	out := make([]string, 0, len(OutputHints))
	for kind := range OutputHints {
		out = append(out, kind)
	}
	sort.Strings(out)
	return out
}

// OutputTable returns the common endpoint keys followed by the backend hints
// for kind. Unknown kinds yield just the common keys.
func OutputTable(kind string) Table {
	hints := OutputHints[kind]
	out := make(Table, 0, len(OutputCommon)+len(hints))
	out = append(out, OutputCommon...)
	out = append(out, hints...)
	return out
}
