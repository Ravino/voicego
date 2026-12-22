package config

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Loaded is the bundled result of a successful Load.
//
// The raw bytes of every per-engine and per-output-module config file are
// stashed alongside the typed shape so plugin factories can re-unmarshal the
// file into their own engine-specific or sink-specific typed struct. The
// root TOML loader has no idea what fields belong inside a given engine's
// or sink's Extra map; that's the factory's job (DESIGN_PHASE1 §5.2/§5.3).
type Loaded struct {
	// Root is the parsed root config, post-env-expansion.
	Root Root
	// Engines is the parsed engine configs, one per Root.Include.Speech entry,
	// in input order.
	Engines []Engine
	// EngineBytes is the raw TOML bytes for each engine config, indexed
	// identically to Engines. Engine factories use these bytes to rebuild
	// their own Extra map via extraFromRoot.
	EngineBytes [][]byte
	// Outputs is the parsed output configs, one per Root.Include.Output
	// entry, in input order.
	Outputs []Output
	// OutputBytes is the raw TOML bytes for each output config, indexed
	// identically to Outputs.
	OutputBytes [][]byte
	// ServerSocketIgnored is true when the loaded config supplied BOTH an
	// explicit [transports.*] section AND a legacy [server].socket. In that
	// case the transports config is authoritative and [server].socket is
	// ignored; the caller (main) should emit a WARNING. False whenever the
	// compat-alias synthesised transports.unix from [server].socket.
	ServerSocketIgnored bool

	// RootPath is the resolved (absolute, cleaned, symlink-resolved where
	// possible) path of the root config file.
	RootPath string
	// Inputs lists every digest input file collected during Load, sorted by
	// resolved Path (see InputFile and DigestInputs).
	Inputs []InputFile
	// DropInDirs lists the engines.d candidate directories for this root in
	// specification order (user dir first, then root-sibling system dir unless
	// they resolve to the same directory). Absent directories are included so
	// runtime and plugin auto-reload can detect first install.
	DropInDirs []string
	// ShadowedDropIns records drop-in engine entries that lost to a root entry
	// or a higher-precedence drop-in. The loader does not log; callers emit
	// WARN diagnostics from this deterministic list.
	ShadowedDropIns []ShadowedDropIn
	// EngineConfigBytes holds the effective bytes of each successfully read
	// configured engine config, keyed by engine name. Missing/unreadable
	// engine configs are omitted (Load tolerates them; Validate reports them
	// unless bytes were supplied via an overlay).
	EngineConfigBytes map[string][]byte
	// EngineConfigPaths records the configured (env-expanded) config path that
	// produced EngineConfigBytes[name], keyed by engine name. Validate only
	// honours supplied bytes when this path matches the entry's current Config
	// path, so post-Load mutations are still caught.
	EngineConfigPaths map[string]string
}

// Load parses rootPath, then walks every [[include.speech]] and
// [[include.output]] entry and parses those too. Env-var expansion
// (os.ExpandEnv) is applied to Server.Socket, every include path, and any
// Extra-map field whose key starts with "path_" or ends with "_path".
//
// Load is a pure parse + expand + return: it does not log, validate against
// registries, or check whether the resulting paths or names make sense at
// the registry level. Use Validate for the latter.
//
// ctx is honoured between file reads so callers can cancel a slow walk.
func Load(ctx context.Context, rootPath string) (*Loaded, error) {
	return LoadWithOverlay(ctx, rootPath, nil)
}

// LoadWithOverlay is Load with an optional overlay of candidate file bytes
// (ADR-0017 report §5.1). Before reading any file (root, include.speech,
// include.output, engines.d drop-ins, configured engine configs) the loader
// resolves its path, consults overlay, and decodes from candidate bytes when
// present; a path absent from the overlay falls back to disk. A nil overlay
// behaves exactly like Load.
func LoadWithOverlay(ctx context.Context, rootPath string, overlay Overlay) (*Loaded, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	ov := newOverlaySet(overlay)
	rootRead, err := ov.readFile(rootPath)
	if err != nil {
		return nil, fmt.Errorf("config: read root %s: %w", rootPath, err)
	}
	rootData := rootRead.data
	inputs := newInputCollector()
	inputs.add(InputRoot, rootPath, rootRead.resolved, rootData, false)

	var root Root
	md, err := toml.Decode(string(rootData), &root)
	if err != nil {
		return nil, fmt.Errorf("config: parse root %s: %w", rootPath, err)
	}
	// Strict root schema: an unknown key in the root file is almost always an
	// operator typo (e.g. "max_connection" instead of "max_connections"), and
	// silently ignoring it hides a setting that has no effect. Per-engine and
	// per-output config files are intentionally opaque to voicegod (their keys
	// belong to the plugin), so strict decoding applies to the root file only.
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return nil, fmt.Errorf("config: parse root %s: unknown key(s): %s", rootPath, strings.Join(keys, ", "))
	}

	// Env expansion on root fields. Done once, post-decode, pre-validation.
	root.Server.Socket = os.ExpandEnv(root.Server.Socket)
	root.Server.LogFile = os.ExpandEnv(root.Server.LogFile)
	root.Server.PprofAddr = os.ExpandEnv(root.Server.PprofAddr)
	if norm, _, nerr := NormalizeListenAddr(root.Server.PprofAddr); nerr == nil {
		// Normalize valid addresses (trim whitespace, loopback default) once at
		// load; malformed values stay raw for Validate to report with the field
		// path (server.pprof_addr).
		root.Server.PprofAddr = norm
	}
	root.Server.MetricsAddr = os.ExpandEnv(root.Server.MetricsAddr)
	if norm, _, nerr := NormalizeListenAddr(root.Server.MetricsAddr); nerr == nil {
		root.Server.MetricsAddr = norm
	}
	root.Transports.Unix.Path = os.ExpandEnv(root.Transports.Unix.Path)
	root.MTLS.ServerCert = os.ExpandEnv(root.MTLS.ServerCert)
	root.MTLS.ServerKey = os.ExpandEnv(root.MTLS.ServerKey)
	root.MTLS.CAPath = os.ExpandEnv(root.MTLS.CAPath)
	root.MTLS.RevokedSerialsPath = os.ExpandEnv(root.MTLS.RevokedSerialsPath)
	for i := range root.Include.Speech {
		root.Include.Speech[i].Path = os.ExpandEnv(root.Include.Speech[i].Path)
	}
	for i := range root.Include.Output {
		root.Include.Output[i].Path = os.ExpandEnv(root.Include.Output[i].Path)
	}
	// v2 engine-plugin paths (SPEC_V2 §5.1). Engine.Enabled defaults to true; an
	// explicit false is honoured. EnabledSet records TOML presence per
	// array-of-tables entry (BurntSushi's IsDefined cannot index into array
	// tables, so we walk md.Keys: each [[engines.engine]] entry contributes a
	// contiguous block of keys headed by "engines.engine" — we count blocks and
	// check whether the i-th block contains an "engines.engine.enabled" key).
	root.Engines.PluginDir = os.ExpandEnv(root.Engines.PluginDir)
	// Global [engines] recovery policy (ADR-0014 §2.1). Presence is detected
	// via TOML metadata so explicit "0s" (disable) and explicit -1 (unlimited
	// attempts) are distinguishable from unset; unset keys get the documented
	// defaults. Malformed duration strings are structural Load errors, matching
	// the existing duration parsing pattern.
	root.Engines.RecoveryCooldownSet = md.IsDefined("engines", "recovery_cooldown")
	root.Engines.RecoveryCooldown = DefaultRecoveryCooldown
	if root.Engines.RecoveryCooldownSet {
		if root.Engines.RecoveryCooldownRaw == "" {
			return nil, fmt.Errorf("config: parse engines.recovery_cooldown: empty duration")
		}
		d, perr := time.ParseDuration(root.Engines.RecoveryCooldownRaw)
		if perr != nil {
			return nil, fmt.Errorf("config: parse engines.recovery_cooldown %q: %w", root.Engines.RecoveryCooldownRaw, perr)
		}
		root.Engines.RecoveryCooldown = d
	}
	root.Engines.RecoveryCooldownMaxSet = md.IsDefined("engines", "recovery_cooldown_max")
	root.Engines.RecoveryCooldownMax = DefaultRecoveryCooldownMax
	if root.Engines.RecoveryCooldownMaxSet {
		if root.Engines.RecoveryCooldownMaxRaw == "" {
			return nil, fmt.Errorf("config: parse engines.recovery_cooldown_max: empty duration")
		}
		d, perr := time.ParseDuration(root.Engines.RecoveryCooldownMaxRaw)
		if perr != nil {
			return nil, fmt.Errorf("config: parse engines.recovery_cooldown_max %q: %w", root.Engines.RecoveryCooldownMaxRaw, perr)
		}
		root.Engines.RecoveryCooldownMax = d
	}
	root.Engines.RecoveryMaxAttemptsSet = md.IsDefined("engines", "recovery_max_attempts")
	if !root.Engines.RecoveryMaxAttemptsSet {
		root.Engines.RecoveryMaxAttempts = DefaultRecoveryMaxAttempts
	}
	enabledSet := engineEnabledPresence(md, len(root.Engines.Engine))
	for i := range root.Engines.Engine {
		root.Engines.Engine[i].Config = os.ExpandEnv(root.Engines.Engine[i].Config)
		root.Engines.Engine[i].EnabledSet = enabledSet[i]
		if !root.Engines.Engine[i].EnabledSet {
			root.Engines.Engine[i].Enabled = true
		}
	}

	// Merge sibling/user engines.d/*.toml drop-ins (ADR-0017 report §5.2).
	// Done before legacy-name detection so a drop-in legacy engine is caught
	// too, and before include traversal so digest inputs cover every source.
	dropInDirs, shadowedDropIns, err := mergeDropIns(ctx, rootPath, &root, ov, inputs)
	if err != nil {
		return nil, err
	}

	// Parse the per-transport idle_timeout duration strings. Presence is
	// detected via TOML metadata so an explicit "0s" (infinite) is
	// distinguishable from "unset" (apply the per-transport-type default at
	// build time). An unparseable duration is a hard, structural config
	// error — like a malformed TOML int — so it fails Load rather than
	// deferring to Validate's field aggregation.
	root.Transports.Unix.IdleTimeoutSet = md.IsDefined("transports", "unix", "idle_timeout")
	if root.Transports.Unix.IdleTimeout != "" {
		d, perr := time.ParseDuration(root.Transports.Unix.IdleTimeout)
		if perr != nil {
			return nil, fmt.Errorf("config: parse transports.unix.idle_timeout %q: %w", root.Transports.Unix.IdleTimeout, perr)
		}
		root.Transports.Unix.IdleTimeoutDur = d
	}
	root.Transports.TCP.IdleTimeoutSet = md.IsDefined("transports", "tcp", "idle_timeout")
	if root.Transports.TCP.IdleTimeout != "" {
		d, perr := time.ParseDuration(root.Transports.TCP.IdleTimeout)
		if perr != nil {
			return nil, fmt.Errorf("config: parse transports.tcp.idle_timeout %q: %w", root.Transports.TCP.IdleTimeout, perr)
		}
		root.Transports.TCP.IdleTimeoutDur = d
	}

	// Parse the [server].metrics_interval duration string. Presence is
	// detected via TOML metadata so an explicit "0s" (disabled) is
	// distinguishable from unset (60s default). An unparseable duration is a
	// hard, structural config error, like a malformed TOML int.
	root.Server.MetricsIntervalSet = md.IsDefined("server", "metrics_interval")
	if root.Server.MetricsIntervalSet {
		if root.Server.MetricsInterval == "" {
			return nil, fmt.Errorf("config: parse server.metrics_interval: empty duration")
		}
		d, perr := time.ParseDuration(root.Server.MetricsInterval)
		if perr != nil {
			return nil, fmt.Errorf("config: parse server.metrics_interval %q: %w", root.Server.MetricsInterval, perr)
		}
		root.Server.MetricsIntervalDur = d
	} else {
		root.Server.MetricsIntervalDur = DefaultMetricsInterval
	}

	// [server].log_level is case-insensitive and trimmed once at load so the
	// host logger and the plugin env contract (VOICEGO_PLUGIN_LOG_LEVEL) agree.
	// Unrecognised values are kept as-is and fall back to info at parse time.
	root.Server.LogLevel = strings.ToLower(strings.TrimSpace(root.Server.LogLevel))
	// [server].log_format defaults to "text"; Validate enforces membership.
	if root.Server.LogFormat == "" {
		root.Server.LogFormat = LogFormatText
	}
	// Log rotation defaults are presence-aware: unset log_rotate_mb defaults to
	// 10 MiB (explicit 0 is rejected by Validate) and unset log_rotate_keep
	// defaults to 5 files (explicit 0 is valid and keeps no old files).
	root.Server.LogRotateMBSet = md.IsDefined("server", "log_rotate_mb")
	if !root.Server.LogRotateMBSet {
		root.Server.LogRotateMB = DefaultLogRotateMB
	}
	root.Server.LogRotateKeepSet = md.IsDefined("server", "log_rotate_keep")
	if !root.Server.LogRotateKeepSet {
		root.Server.LogRotateKeep = DefaultLogRotateKeep
	}
	// [server].metrics_cache_ms defaults to 1000 ms when unset; an explicit 0
	// disables the exposition cache. Presence is detected via TOML metadata so
	// an explicit 0 is distinguishable from an absent key.
	root.Server.MetricsCacheMSSet = md.IsDefined("server", "metrics_cache_ms")
	if !root.Server.MetricsCacheMSSet {
		root.Server.MetricsCacheMS = DefaultMetricsCacheMS
	}

	// Sink prewarm defaults: presence-aware boolean defaulting to true, and a
	// requested device-open rate defaulting to 22050 Hz when 0/unset.
	root.Server.SinkPrewarmSet = md.IsDefined("server", "sink_prewarm")
	if !root.Server.SinkPrewarmSet {
		root.Server.SinkPrewarm = true
	}
	if root.Server.SinkPrewarmRateHz == 0 {
		root.Server.SinkPrewarmRateHz = DefaultSinkPrewarmRateHz
	}

	// Default the plain-TCP admission policy when unset. "loopback_only" is
	// the safe default (accept only local peers). Validate enforces the
	// enum membership and the subnets-non-empty rule.
	if root.Transports.TCP.PlainAllowed == "" {
		root.Transports.TCP.PlainAllowed = PlainAllowedLoopbackOnly
	}

	// Parse the [mtls] revoked_check_interval duration string. An unparseable
	// duration is a hard, structural config error (like a malformed TOML int)
	// so it fails Load rather than deferring to Validate.
	if root.MTLS.RevokedCheckInterval != "" {
		d, perr := time.ParseDuration(root.MTLS.RevokedCheckInterval)
		if perr != nil {
			return nil, fmt.Errorf("config: parse mtls.revoked_check_interval %q: %w", root.MTLS.RevokedCheckInterval, perr)
		}
		root.MTLS.RevokedCheckIntervalDur = d
	} else {
		root.MTLS.RevokedCheckIntervalDur = DefaultRevokedCheckInterval
	}
	// Default min_tls_version to "1.3" (TLS 1.3 only). Validate rejects any
	// value below 1.3.
	if root.MTLS.MinTLSVersion == "" {
		root.MTLS.MinTLSVersion = DefaultMinTLSVersion
	}
	// auto_reload_on_change defaults to true; an explicit false is honoured.
	// Detect presence via TOML metadata so the default only applies when unset.
	root.MTLS.AutoReloadOnChangeSet = md.IsDefined("mtls", "auto_reload_on_change")
	if !root.MTLS.AutoReloadOnChangeSet {
		root.MTLS.AutoReloadOnChange = true
	}

	// Default the SSIP reply-code profile to upstream speech-dispatcher
	// numbering. Validate enforces membership; an explicit empty value also
	// selects the default.
	if root.SSIP.ReplyCodeProfile == "" {
		root.SSIP.ReplyCodeProfile = ReplyCodeProfileUpstream
	}

	// Default the per-transport connection limits. Validate enforces > 0.
	if root.SSIP.Limits.MaxConnections == 0 {
		root.SSIP.Limits.MaxConnections = DefaultMaxConnections
	}
	if root.SSIP.Limits.MaxConnectionsPerClient == 0 {
		root.SSIP.Limits.MaxConnectionsPerClient = DefaultMaxConnectionsPerClient
	}
	// Default the binary-SSIP max-frame-size cap (Phase 3.4). Validate enforces
	// 0 < max_frame_size <= MaxFrameSizeCeiling; an unset value gets the 1 MiB
	// default here.
	if root.SSIP.Limits.MaxFrameSize == 0 {
		root.SSIP.Limits.MaxFrameSize = DefaultMaxFrameSize
	}
	// Default the text-SSIP SPEAK data-body cap. Validate enforces
	// max_frame_size <= max_data_bytes <= MaxDataBytesCeiling; an unset value
	// gets 4 MiB or max_frame_size when that is larger, so a binary data frame
	// (bounded by max_frame_size) is always within the data-body cap.
	if root.SSIP.Limits.MaxDataBytes == 0 {
		def := DefaultMaxDataBytes
		if root.SSIP.Limits.MaxFrameSize > def {
			def = root.SSIP.Limits.MaxFrameSize
		}
		root.SSIP.Limits.MaxDataBytes = def
	}
	// Carry the effective value to the server constructor via DefaultsSection
	// (the package boundary between config and server does not otherwise pass
	// [ssip.limits]); see DefaultsSection.MaxDataBytes.
	root.Defaults.MaxDataBytes = root.SSIP.Limits.MaxDataBytes

	// v2.0.2 BREAKING: legacy "espeakng" engine identifier is no longer
	// recognised. Detect it BEFORE any include traversal so a legacy-named
	// voicegod.toml fails fast at startup with the copy-pasteable migration
	// hint (printed verbatim to stderr by main.go) — a blind owner debugging
	// silent speech stalls through journald MUST get an unambiguous "your
	// config is wrong, here's exactly what to change" message. No alias map,
	// no deprecation warning that continues: hard stop.
	if err := detectLegacyEspeakngName(root); err != nil {
		return nil, err
	}

	// Compat-alias (owner-decided). If NO [transports.*] section is present
	// in the loaded TOML, synthesise an enabled transports.unix from the
	// legacy [server].socket so existing voicego.toml files (which only set
	// [server].socket) keep listening on that UNIX socket exactly as before.
	//
	// If ANY [transports.*] section IS present, the transports config is
	// authoritative; [server].socket, if also set, is ignored and the
	// resolution is recorded so the caller can emit a WARNING. We detect
	// presence via toml metadata rather than zero-value heuristics so an
	// explicitly disabled (enabled=false) transport still counts as
	// "transports configured".
	transportsPresent := md.IsDefined("transports")
	serverSocketIgnored := false
	if !transportsPresent {
		root.Transports.Unix.Enabled = true
		root.Transports.Unix.Path = root.Server.Socket
	} else if root.Server.Socket != "" {
		// [transports.*] present AND legacy [server].socket also set: the
		// transports config wins; record that the socket was ignored so the
		// caller can WARN (Load itself does not log).
		serverSocketIgnored = true
	}

	loaded := &Loaded{
		Root:                root,
		Engines:             make([]Engine, 0, len(root.Include.Speech)),
		EngineBytes:         make([][]byte, 0, len(root.Include.Speech)),
		Outputs:             make([]Output, 0, len(root.Include.Output)),
		OutputBytes:         make([][]byte, 0, len(root.Include.Output)),
		ServerSocketIgnored: serverSocketIgnored,
		RootPath:            rootRead.resolved,
		DropInDirs:          dropInDirs,
		ShadowedDropIns:     shadowedDropIns,
	}

	for i, entry := range root.Include.Speech {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := ov.readFile(entry.Path)
		if err != nil {
			return nil, fmt.Errorf("config: read engine include[%d] %s: %w", i, entry.Path, err)
		}
		data := res.data
		var eng Engine
		if _, err := toml.Decode(string(data), &eng); err != nil {
			return nil, fmt.Errorf("config: parse engine include[%d] %s: %w", i, entry.Path, err)
		}
		extra, err := extraFromRoot(data)
		if err != nil {
			return nil, fmt.Errorf("config: extract engine extra include[%d] %s: %w", i, entry.Path, err)
		}
		stripKnownEngineKeys(extra)
		expandExtraPaths(extra)
		eng.Extra = extra
		loaded.Engines = append(loaded.Engines, eng)
		loaded.EngineBytes = append(loaded.EngineBytes, data)
	}

	for i, entry := range root.Include.Output {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := ov.readFile(entry.Path)
		if err != nil {
			return nil, fmt.Errorf("config: read output include[%d] %s: %w", i, entry.Path, err)
		}
		data := res.data
		var out Output
		if _, err := toml.Decode(string(data), &out); err != nil {
			return nil, fmt.Errorf("config: parse output include[%d] %s: %w", i, entry.Path, err)
		}
		extra, err := extraFromRoot(data)
		if err != nil {
			return nil, fmt.Errorf("config: extract output extra include[%d] %s: %w", i, entry.Path, err)
		}
		stripKnownOutputKeys(extra)
		expandExtraPaths(extra)
		out.Extra = extra
		loaded.Outputs = append(loaded.Outputs, out)
		loaded.OutputBytes = append(loaded.OutputBytes, data)
		inputs.add(InputOutput, entry.Path, res.resolved, data, false)
	}

	// Snapshot configured engine configs (root and drop-in entries). Load
	// tolerates an unreadable/missing engine config — Validate owns that
	// diagnostic and overlay candidates satisfy it; the digest records the
	// "missing" marker.
	engineConfigBytes := make(map[string][]byte)
	engineConfigPaths := make(map[string]string)
	for _, e := range root.Engines.Engine {
		if e.Config == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, rerr := ov.readFile(e.Config)
		if rerr != nil {
			inputs.add(InputEngineConfig, e.Config, normalizeOverlayPath(e.Config), nil, true)
			continue
		}
		inputs.add(InputEngineConfig, e.Config, res.resolved, res.data, false)
		engineConfigBytes[e.Name] = res.data
		engineConfigPaths[e.Name] = e.Config
	}
	loaded.EngineConfigBytes = engineConfigBytes
	loaded.EngineConfigPaths = engineConfigPaths
	loaded.Inputs = inputs.files()

	return loaded, nil
}

// extraFromRoot re-decodes raw TOML bytes into a free-form map[string]any.
// The root engine/sink loader uses the typed-struct decode to materialise
// Engine / Output, but plugin-specific options live outside the known
// schema. This helper provides the raw map so callers (the engine/sink
// factory, in Phase 2+) can pluck what they need without redecoding the
// whole file via their own typed struct.
func extraFromRoot(raw []byte) (map[string]any, error) {
	m := make(map[string]any)
	if _, err := toml.Decode(string(raw), &m); err != nil {
		return nil, err
	}
	return m, nil
}

// stripKnownEngineKeys removes Engine's schema keys from the free-form
// extras map, leaving only engine-specific opaque options.
func stripKnownEngineKeys(m map[string]any) {
	for _, k := range [...]string{"name", "output_module", "pool_size", "params", "voices"} {
		delete(m, k)
	}
}

// stripKnownOutputKeys removes Output's schema keys from the free-form
// extras map, leaving only sink-specific opaque options.
func stripKnownOutputKeys(m map[string]any) {
	delete(m, "name")
	delete(m, "endpoint")
}

// expandExtraPaths walks an Extra map and applies os.ExpandEnv to every
// string value whose key starts with "path_" or ends with "_path". This is
// the narrow scope DESIGN_PHASE1 §5.4 requires: arbitrary string fields are
// NOT touched, so unrelated keys whose values happen to look like
// $-prefixed templates stay verbatim.
//
// Walks nested map[string]any and []any so a [foo.bar] subtable with a
// path_foo key is still expanded.
func expandExtraPaths(m map[string]any) {
	for k, v := range m {
		switch vv := v.(type) {
		case string:
			if isPathKey(k) {
				m[k] = os.ExpandEnv(vv)
			}
		case map[string]any:
			expandExtraPaths(vv)
		case []any:
			expandExtraPathsSlice(vv)
		}
	}
}

func expandExtraPathsSlice(s []any) {
	for i, v := range s {
		switch vv := v.(type) {
		case map[string]any:
			expandExtraPaths(vv)
		case []any:
			expandExtraPathsSlice(vv)
		case string:
			_ = i
			// Bare-string slice entries have no key to test against;
			// leave them alone per the design rule.
		}
	}
}

func isPathKey(k string) bool {
	return strings.HasPrefix(k, "path_") || strings.HasSuffix(k, "_path")
}

// engineEnabledPresence walks md.Keys to determine, per [[engines.engine]]
// array entry, whether the operator explicitly set `enabled` in that entry.
// BurntSushi's MetaData lists keys in source order with each array-of-tables
// entry emitting the table-header key followed by its leaf keys (see the
// test-rig in load_test.go::TestLoad_EngineEnabledPresence); we count entries
// by occurrences of the array-header key "engines.engine" and record per-index
// the presence of an "engines.engine.enabled" leaf inside that entry's block.
//
// The result is indexed identically to root.Engines.Engine; result[i] is true
// iff the i-th entry had an explicit `enabled` key in TOML.
func engineEnabledPresence(md toml.MetaData, n int) []bool {
	out := make([]bool, n)
	if n == 0 {
		return out
	}
	const headerKey = "engines.engine"
	const enabledLeaf = "engines.engine.enabled"
	idx := -1
	for _, k := range md.Keys() {
		s := k.String()
		switch s {
		case headerKey:
			idx++
		case enabledLeaf:
			if idx >= 0 && idx < n {
				out[idx] = true
			}
		}
	}
	return out
}
