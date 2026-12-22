package config

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"voicego/internal/engine"
	"voicego/internal/sink"
)

// Validate enforces every startup check from DESIGN_PHASE1.md §6.1.
//
// engines and sinks are the compile-time-registered factories the operator
// must have referenced in the root config's include lists; Validate uses
// them to confirm that names in Defaults and includes actually resolve to
// real plugins, and to query the default engine for language/voice facts.
//
// Logger is optional; when nil, Validate runs silently. Pass a discard
// logger in tests if you want to assert no log lines escape.
//
// All checks run to completion; the returned *ConfigError aggregates every
// failure. Callers test for failure via errors.Is(err, ErrConfigInvalid)
// and inspect the per-field detail via errors.As(err, &cfgErr).
//
// ALSA-always-loaded enforcement (SPEC §9.1) lives here, not in Load: Load
// has no knowledge of which sink plugins are compiled into this binary, so
// only Validate can decide whether the operator forgot to wire alsa in.
func Validate(
	ctx context.Context,
	loaded *Loaded,
	engines map[string]engine.Engine,
	sinks map[string]sink.Plugin,
	logger *slog.Logger,
) error {
	if loaded == nil {
		return errors.New("config: Validate called with nil Loaded")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	errs := &ConfigError{}

	// Transports: at least one enabled, with the fields each enabled
	// transport requires. After Load's compat-alias, a legacy
	// [server].socket-only config has already been turned into an enabled
	// transports.unix, so this check covers both the legacy and the
	// explicit-transports configs uniformly.
	validateTransports(loaded.Root.Transports, errs)

	// [server]: process-level limits must not be negative (Load/consumers
	// apply the 0 = "use default" rule).
	validateServerSettings(loaded.Root.Server, errs)

	// [ssip.limits]: both connection limits must be positive (Load defaults
	// a missing value to a positive default, so a non-positive value here
	// can only come from an explicit operator override).
	validateSSIPReplyCodeProfile(loaded.Root.SSIP.ReplyCodeProfile, errs)
	validateSSIPLimits(loaded.Root.SSIP.Limits, errs)

	// [mtls]: when any transport opts into mTLS, the cert/key/CA paths are
	// mandatory and min_tls_version must be 1.3. The files themselves are
	// loaded (and a load failure made fatal) by the TLS manager at startup in
	// main; Validate enforces the schema-level presence + version here.
	validateMTLS(loaded.Root, errs)

	// The sink namespace a config may reference: every loaded
	// [[include.output]] name plus the legacy in-process registry names (tests
	// and the pre-v2 harness pass a sinks map; v2 main passes nil registries).
	availableSinks := make(map[string]struct{}, len(loaded.Outputs)+len(sinks))
	for _, out := range loaded.Outputs {
		if id := out.EndpointID(); id != "" {
			availableSinks[id] = struct{}{}
		}
	}
	for name := range sinks {
		if name != "" {
			availableSinks[name] = struct{}{}
		}
	}

	// [engines] section (SPEC_V2 §5.1). Validated unconditionally — voicegod's
	// main rejects an empty section at boot, and operator-friendly errors here
	// catch the common mistakes (missing config file, duplicate name, unknown
	// load / validate token, unknown output_module) BEFORE the supervisor
	// tries to spawn anything.
	enginesV2Configured := len(loaded.Root.Engines.Engine) > 0
	enabledEnginesV2 := validateEnginesV2(loaded.Root.Engines, availableSinks, loaded.EngineConfigBytes, loaded.EngineConfigPaths, errs)

	// Defaults.Engine must resolve. v2 path (when [engines] is configured):
	// against the ENABLED [[engines.engine]] list — a default that resolves to a
	// disabled or absent entry is fatal. Legacy path (no [engines]; pre-v2 tests
	// + the Phase-1/2 in-process-engine harness): against the engine registry
	// argument. The v2 dispatcher does not consult the registry; the legacy path
	// only exists to keep the existing in-process tests / harness validating.
	defaultEngineName := loaded.Root.Defaults.Engine
	var defaultEngine engine.Engine
	if defaultEngineName == "" {
		errs.add("defaults.engine", "must be set")
	} else if enginesV2Configured {
		if _, ok := enabledEnginesV2[defaultEngineName]; !ok {
			errs.add("defaults.engine",
				"engine "+strconv.Quote(defaultEngineName)+" is not an enabled [[engines.engine]] entry")
		}
		// In v2 mode the in-process engine registry is irrelevant (the engine is
		// a subprocess plugin), so we cannot query its voices/languages here.
		// SPEC_V2 §5.3 defers that check to first spawn for lazy engines and to
		// the cascade for eager ones; both surface failures via the supervisor.
		// defaultEngine stays nil so validateDefaultVoiceAndLanguage is skipped.
	} else {
		e, ok := engines[defaultEngineName]
		if !ok {
			errs.add("defaults.engine", "engine "+strconv.Quote(defaultEngineName)+" not in registry")
		} else {
			defaultEngine = e
		}
	}

	// Defaults.OutputModule must resolve in the sink registry (legacy
	// in-process path) or among the loaded [[include.output]] files (v2 main
	// passes nil registries and resolves sink names from loaded.Outputs), or
	// be the "auto" pseudo-sink (requires at least one loaded/known output).
	defaultSinkName := loaded.Root.Defaults.OutputModule
	if defaultSinkName == "" {
		errs.add("defaults.output_module", "must be set")
	} else if err := ValidateSinkRef(defaultSinkName, availableSinks); err != nil {
		errs.add("defaults.output_module", err.Error())
	}

	// Defaults.Voice / Defaults.Language must exist in the default engine.
	// Only feasible when defaultEngine resolved.
	if defaultEngine != nil {
		validateDefaultVoiceAndLanguage(ctx, defaultEngine, loaded.Root.Defaults, errs, logger)
	}

	// Every include path was already parsed by Load; the structural check
	// here is uniqueness across the loaded set.
	seenEngine := make(map[string]int, len(loaded.Engines))
	for i, eng := range loaded.Engines {
		if eng.Name == "" {
			errs.add("include.speech["+itoa(i)+"].name", "must be set")
			continue
		}
		if prev, dup := seenEngine[eng.Name]; dup {
			errs.add(
				"include.speech["+itoa(i)+"].name",
				"duplicate engine name "+strconv.Quote(eng.Name)+" (first at include.speech["+itoa(prev)+"])",
			)
			continue
		}
		seenEngine[eng.Name] = i
		if eng.OutputModule != "" {
			if err := ValidateSinkRef(eng.OutputModule, availableSinks); err != nil {
				errs.add("include.speech["+itoa(i)+"].output_module", err.Error())
			}
		}
	}

	seenOutput := make(map[string]int, len(loaded.Outputs))
	alsaLoaded := false
	for i, out := range loaded.Outputs {
		if out.Name == "" {
			errs.add("include.output["+itoa(i)+"].name", "must be set")
			continue
		}
		id := out.EndpointID()
		idField := "endpoint"
		if out.Endpoint == "" {
			idField = "name"
		}
		if id == OutputModuleAuto {
			errs.add("include.output["+itoa(i)+"]."+idField,
				"endpoint ID must not be \"auto\"")
			continue
		}
		if !endpointIDRE.MatchString(id) {
			errs.add("include.output["+itoa(i)+"]."+idField,
				"invalid endpoint ID "+strconv.Quote(id)+
					": must match [A-Za-z0-9][A-Za-z0-9._-]*")
			continue
		}
		if prev, dup := seenOutput[id]; dup {
			if out.Endpoint == "" && loaded.Outputs[prev].Endpoint == "" {
				errs.add(
					"include.output["+itoa(i)+"].name",
					"duplicate sink name "+strconv.Quote(out.Name)+" (first at include.output["+itoa(prev)+"])",
				)
			} else {
				errs.add(
					"include.output["+itoa(i)+"].endpoint",
					"duplicate endpoint ID "+strconv.Quote(id)+" (first at include.output["+itoa(prev)+"])",
				)
			}
			continue
		}
		seenOutput[id] = i
		if out.Name == "alsa" {
			alsaLoaded = true
		}
	}

	// ALSA always-loaded (SPEC §9.1) is a legacy in-process rule. v2
	// configurations choose their own sink set (null/jack2/other); enforcing
	// ALSA there would reject valid v2 configs. Legacy mode (no [engines])
	// keeps the historical requirement. An endpoint whose backend kind is alsa
	// (even with a custom endpoint ID) satisfies it.
	if !enginesV2Configured {
		if !alsaLoaded {
			if _, inRegistry := sinks["alsa"]; !inRegistry {
				errs.add("include.output", "alsa sink required (SPEC §9.1)")
			}
		}
	}

	return errs.asError()
}

// validateDefaultVoiceAndLanguage queries the default engine to confirm that
// Defaults.Voice and Defaults.Language are something the engine actually
// knows about. Each missing field is reported as its own FieldError. Engine
// query errors are surfaced as field errors too — the operator needs to
// know whether the engine itself refused to enumerate its voices.
func validateDefaultVoiceAndLanguage(
	ctx context.Context,
	eng engine.Engine,
	defaults DefaultsSection,
	errs *ConfigError,
	logger *slog.Logger,
) {
	lang := defaults.Language
	if lang != "" {
		langs, err := eng.Languages(ctx)
		switch {
		case err != nil:
			errs.add("defaults.language", "engine Languages query failed: "+err.Error())
			logger.Warn("config: engine Languages failed",
				slog.String("engine", eng.Name()),
				slog.String("err", err.Error()))
			return
		case !contains(langs, lang):
			errs.add("defaults.language",
				"engine "+strconv.Quote(eng.Name())+" does not list language "+strconv.Quote(lang))
		}
	}

	if defaults.Voice == "" {
		return
	}
	voices, err := eng.Voices(ctx, lang)
	if err != nil {
		errs.add("defaults.voice", "engine Voices query failed: "+err.Error())
		logger.Warn("config: engine Voices failed",
			slog.String("engine", eng.Name()),
			slog.String("lang", lang),
			slog.String("err", err.Error()))
		return
	}
	if !containsVoice(voices, defaults.Voice) {
		errs.add("defaults.voice",
			"engine "+strconv.Quote(eng.Name())+" does not list voice "+strconv.Quote(defaults.Voice)+
				" for language "+strconv.Quote(lang))
	}
}

// validateTransports enforces the transport-section rules: at least one
// transport must be enabled, an enabled UNIX transport needs a non-empty
// path, and an enabled TCP transport needs a host and a valid port.
func validateTransports(tr TransportsSection, errs *ConfigError) {
	if !tr.Unix.Enabled && !tr.TCP.Enabled {
		errs.add("transports", "at least one transport must be enabled (transports.unix or transports.tcp)")
	}
	if tr.Unix.Enabled {
		switch {
		case tr.Unix.Path == "":
			errs.add("transports.unix.path", "must be non-empty when transports.unix is enabled")
		default:
			if strings.ContainsRune(tr.Unix.Path, 0) {
				errs.add("transports.unix.path", "must not contain NUL bytes")
			}
			if !filepath.IsAbs(tr.Unix.Path) {
				errs.add("transports.unix.path", "must be an absolute path, got "+strconv.Quote(tr.Unix.Path))
			}
			if cleaned := filepath.Clean(tr.Unix.Path); cleaned != tr.Unix.Path {
				errs.add("transports.unix.path", "must be a cleaned path (want "+strconv.Quote(cleaned)+", got "+strconv.Quote(tr.Unix.Path)+")")
			}
			// Leave margin under Linux's 108-byte sun_path limit; systemd
			// enforces its own limit too.
			if len(tr.Unix.Path) > 100 {
				errs.add("transports.unix.path", "must be at most 100 bytes (got "+strconv.Itoa(len(tr.Unix.Path))+")")
			}
		}
	}
	if tr.TCP.Enabled {
		if tr.TCP.Host == "" {
			errs.add("transports.tcp.host", "must be set when transports.tcp is enabled")
		}
		if tr.TCP.Port <= 0 || tr.TCP.Port > 65535 {
			errs.add("transports.tcp.port", "must be in 1..65535 when transports.tcp is enabled")
		}
		validatePlainPolicy(tr.TCP, errs)
	}
}

// validatePlainPolicy enforces the plain-TCP admission policy rules:
// plain_allowed must be one of the four enum values, and when it is
// "subnets" the plain_allowed_subnets list must be non-empty and every
// entry must parse as a CIDR. The idle_timeout strings were already parsed
// (and rejected if malformed) by Load.
func validatePlainPolicy(tcp TCPTransportSection, errs *ConfigError) {
	switch tcp.PlainAllowed {
	case PlainAllowedNever, PlainAllowedLoopbackOnly, PlainAllowedSubnets, PlainAllowedAlways:
		// ok
	default:
		errs.add("transports.tcp.plain_allowed",
			"must be one of never|loopback_only|subnets|always, got "+strconv.Quote(tcp.PlainAllowed))
	}
	if tcp.PlainAllowed == PlainAllowedSubnets {
		if len(tcp.PlainAllowedSubnets) == 0 {
			errs.add("transports.tcp.plain_allowed_subnets",
				"must be a non-empty CIDR list when plain_allowed = \"subnets\"")
		}
		for i, c := range tcp.PlainAllowedSubnets {
			if _, _, err := net.ParseCIDR(c); err != nil {
				errs.add("transports.tcp.plain_allowed_subnets["+itoa(i)+"]",
					"invalid CIDR "+strconv.Quote(c)+": "+err.Error())
			}
		}
	}
}

// validateMTLS enforces the mTLS schema rules (owner point 5):
//
//   - If ANY enabled transport has mtls_enabled = true, the [mtls] block must
//     supply server_cert, server_key and ca_path (all non-empty). The actual
//     file load (and its fatal-on-failure) happens in main when the TLS
//     manager is constructed; here we catch the missing-path case.
//   - min_tls_version must be exactly "1.3" — anything below 1.3 is rejected
//     (TLS 1.3 only, owner point 1). Load defaults an unset value to "1.3".
//
// When no transport enables mTLS the section is ignored entirely (backward
// compatibility: a config with no [mtls] stays plaintext).
func validateMTLS(root Root, errs *ConfigError) {
	mtlsOn := (root.Transports.Unix.Enabled && root.Transports.Unix.MTLSEnabled) ||
		(root.Transports.TCP.Enabled && root.Transports.TCP.MTLSEnabled)
	if !mtlsOn {
		return
	}
	m := root.MTLS
	if m.ServerCert == "" {
		errs.add("mtls.server_cert", "must be set when a transport has mtls_enabled = true")
	}
	if m.ServerKey == "" {
		errs.add("mtls.server_key", "must be set when a transport has mtls_enabled = true")
	}
	if m.CAPath == "" {
		errs.add("mtls.ca_path", "must be set when a transport has mtls_enabled = true")
	}
	// Only TLS 1.3 is permitted. Load defaults "" to "1.3", so a non-"1.3"
	// value here is an explicit operator override below the floor.
	switch m.MinTLSVersion {
	case "1.3", "":
		// ok ("" cannot reach here after Load defaults, but accept defensively)
	default:
		errs.add("mtls.min_tls_version",
			"must be \"1.3\" (TLS 1.3 only), got "+strconv.Quote(m.MinTLSVersion))
	}
}

// engineNameRE is the v2.2 accepted engine name set (ADR-0007 §2.2, mirrors
// internal/plugin.ValidEngineName): names are exposed on SSIP
// LIST OUTPUT_MODULES / SET OUTPUT_MODULE, so whitespace/control characters
// are rejected at config load as well as at discovery.
var engineNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// endpointIDRE is the accepted output endpoint ID grammar (ADR-0016 §2.7).
var endpointIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidateSinkRef reports whether name is a valid sink reference for the
// loaded/available sink set: either a loaded sink name or the "auto"
// pseudo-sink (which requires at least one available sink). The error text is
// operator-facing and lists the loaded names so a typo is immediately fixable.
func ValidateSinkRef(name string, loaded map[string]struct{}) error {
	if name == OutputModuleAuto {
		if len(loaded) == 0 {
			return errors.New("\"auto\" requires at least one loaded output")
		}
		return nil
	}
	if _, ok := loaded[name]; ok {
		return nil
	}
	names := make([]string, 0, len(loaded))
	for n := range loaded {
		names = append(names, n)
	}
	sort.Strings(names)
	list := strings.Join(names, ", ")
	if list == "" {
		list = "none"
	}
	return errors.New("sink " + strconv.Quote(name) + " not in registry (loaded: " + list + ")")
}

// validateEnginesV2 enforces the [engines] schema (SPEC_V2 §5.1, ADR-0007
// §2.6–2.7):
//
//   - plugin_dir is OPTIONAL; when empty the default search path
//     (per-user dir, /usr/local/libexec/voicego, /usr/libexec/voicego) is used.
//   - Each entry: name non-empty, matching [A-Za-z0-9][A-Za-z0-9._-]* and
//     unique across the list; load token in {"" | "eager" | "lazy"}; validate
//     token in {"" | "warn" | "strict"}; config is OPTIONAL — when non-empty it
//     must be a readable regular file (skipped for an enabled=false entry; a
//     disabled entry is an inert reminder of what could be enabled later).
//
// Returns the set of enabled engine names so callers (defaults.engine
// resolution) can reuse it without re-walking the list.
//
// We deliberately DO NOT check binary existence here — discovery happens at
// boot with the full search order; a missing binary is logged and the engine
// EXCLUDED per validate policy (warn) or reported loudly (strict).
func validateEnginesV2(
	s EnginesSection,
	availableSinks map[string]struct{},
	suppliedConfigBytes map[string][]byte,
	suppliedConfigPaths map[string]string,
	errs *ConfigError,
) map[string]int {
	validateEngineRecovery(s, errs)
	enabled := make(map[string]int, len(s.Engine))
	if len(s.Engine) == 0 {
		return enabled
	}

	seen := make(map[string]int, len(s.Engine))
	for i, e := range s.Engine {
		prefix := "engines.engine[" + itoa(i) + "]"
		if e.Name == "" {
			errs.add(prefix+".name", "must be set")
			continue
		}
		if !engineNameRE.MatchString(e.Name) {
			errs.add(prefix+".name",
				"invalid engine name "+strconv.Quote(e.Name)+
					": must match [A-Za-z0-9][A-Za-z0-9._-]* (no whitespace/control characters)")
			continue
		}
		if len(e.Name) > MaxEngineNameLen {
			errs.add(prefix+".name",
				"invalid engine name "+strconv.Quote(e.Name)+
					": exceeds max length "+strconv.Itoa(MaxEngineNameLen)+" characters")
			continue
		}
		if prev, dup := seen[e.Name]; dup {
			errs.add(prefix+".name",
				"duplicate engine name "+strconv.Quote(e.Name)+
					" (first at "+"engines.engine["+itoa(prev)+"]"+")")
			continue
		}
		seen[e.Name] = i

		switch e.Load {
		case "", LoadEagerToken, LoadLazyToken:
			// ok
		default:
			errs.add(prefix+".load",
				"must be \""+LoadEagerToken+"\" or \""+LoadLazyToken+"\", got "+strconv.Quote(e.Load))
		}
		switch e.Validate {
		case "", EngineValidateWarn, EngineValidateStrict:
			// ok
		default:
			errs.add(prefix+".validate",
				"must be \""+EngineValidateWarn+"\" or \""+EngineValidateStrict+"\", got "+strconv.Quote(e.Validate))
		}

		// Per-engine sink override. Validate every non-empty value (including
		// disabled entries, matching the name checks above) against the loaded
		// sink names or the "auto" pseudo-sink.
		if e.OutputModule != "" {
			if err := ValidateSinkRef(e.OutputModule, availableSinks); err != nil {
				errs.add(prefix+".output_module", err.Error())
			}
		}

		if !e.Enabled {
			// A disabled engine is inert: do not require its config file to
			// exist (the operator may have removed the file alongside flipping
			// enabled=false). It also does not contribute to the enabled set.
			continue
		}
		enabled[e.Name] = i

		// Config path: OPTIONAL (ADR-0007 §2.6). When non-empty it must be a
		// readable regular file; when empty the host omits VOICEGO_PLUGIN_CONFIG
		// and the plugin uses its built-in defaults (or fails its own Validate).
		// Bytes supplied by the loader for this exact path (overlay candidates
		// or a Load snapshot) satisfy the check even when the file is not
		// readable on disk; a post-Load path mutation still falls through to
		// the disk check.
		if e.Config != "" {
			_, haveBytes := suppliedConfigBytes[e.Name]
			pathMatches := suppliedConfigPaths[e.Name] == e.Config
			if !(haveBytes && pathMatches) {
				if err := configFileReadable(e.Config); err != nil {
					errs.add(prefix+".config",
						"plugin config "+strconv.Quote(e.Config)+" unreadable: "+err.Error())
				}
			}
		}
	}
	return enabled
}

// validateEngineRecovery enforces the global [engines] recovery policy
// (ADR-0014 §2.1): recovery_cooldown 0s..24h ("0s" disables), recovery_cooldown_max
// 1s..24h and >= recovery_cooldown when recovery is enabled, and
// recovery_max_attempts -1 (unlimited) or 1..1000 (0 rejected). Unset fields
// keep their documented defaults (the zero Go value from a direct struct is
// treated as unset unless the *Set flag is true).
func validateEngineRecovery(s EnginesSection, errs *ConfigError) {
	cooldown := DefaultRecoveryCooldown
	if s.RecoveryCooldownSet || s.RecoveryCooldown != 0 {
		cooldown = s.RecoveryCooldown
	}
	if cooldown < 0 || cooldown > MaxRecoveryCooldown {
		errs.add("engines.recovery_cooldown",
			"must be between 0s and 24h, got "+cooldown.String())
	}
	cooldownMax := DefaultRecoveryCooldownMax
	if s.RecoveryCooldownMaxSet || s.RecoveryCooldownMax != 0 {
		cooldownMax = s.RecoveryCooldownMax
	}
	if cooldownMax < MinRecoveryCooldownMax || cooldownMax > MaxRecoveryCooldown {
		errs.add("engines.recovery_cooldown_max",
			"must be between 1s and 24h, got "+cooldownMax.String())
	} else if cooldown > 0 && cooldown <= MaxRecoveryCooldown && cooldownMax < cooldown {
		errs.add("engines.recovery_cooldown_max",
			"must be >= engines.recovery_cooldown ("+cooldown.String()+"), got "+cooldownMax.String())
	}
	attempts := DefaultRecoveryMaxAttempts
	if s.RecoveryMaxAttemptsSet || s.RecoveryMaxAttempts != 0 {
		attempts = s.RecoveryMaxAttempts
	}
	if (s.RecoveryMaxAttemptsSet && attempts == 0) || attempts < -1 || attempts > MaxRecoveryMaxAttempts {
		errs.add("engines.recovery_max_attempts",
			"must be -1 (unlimited) or between 1 and 1000, got "+itoa(attempts))
	}
}

// configFileReadable confirms path is a regular file the current process can
// open for reading. It opens-and-closes once; the plugin will re-open at spawn
// (the plugin owns the parse).
func configFileReadable(path string) error {
	fi, err := os.Stat(path) // follows symlinks: a symlink to a regular file is accepted
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	f, err := os.Open(path) //nolint:gosec // operator-supplied plugin config path
	if err != nil {
		return err
	}
	return f.Close()
}

// validateServerSettings enforces process-level limits. Zero means "use the
// built-in default" for queue_size and sink_open_timeout_ms; queue_size 0
// selects the default 64 and an explicit value must be in 1..1024 (ADR-0002
// §2.1). For metrics_interval zero explicitly disables periodic reporting.
func validateServerSettings(s ServerSection, errs *ConfigError) {
	if s.QueueSize < 0 || s.QueueSize > 1024 {
		errs.add("server.queue_size", "must be 0 (default) or between 1 and 1024")
	}
	if s.SinkOpenTimeoutMS < 0 {
		errs.add("server.sink_open_timeout_ms", "must be >= 0")
	}
	if s.MetricsIntervalDur < 0 {
		errs.add("server.metrics_interval", "must be >= 0 (0s disables periodic metrics logging)")
	}
	switch s.LogFormat {
	case "", LogFormatText, LogFormatJSON:
		// ok ("" is defaulted to text by Load and accepted from direct
		// ServerSection construction for backward compatibility)
	default:
		errs.add("server.log_format",
			"must be "+strconv.Quote(LogFormatText)+" or "+strconv.Quote(LogFormatJSON)+", got "+strconv.Quote(s.LogFormat))
	}
	if s.MetricsCacheMS < 0 || s.MetricsCacheMS > MaxMetricsCacheMS {
		errs.add("server.metrics_cache_ms",
			"must be between 0 and "+strconv.Itoa(MaxMetricsCacheMS)+" (0 disables caching)")
	}
	if (s.LogRotateMBSet && s.LogRotateMB < MinLogRotateMB) ||
		s.LogRotateMB > MaxLogRotateMB || s.LogRotateMB < 0 {
		errs.add("server.log_rotate_mb",
			"must be between "+strconv.Itoa(MinLogRotateMB)+" and "+strconv.Itoa(MaxLogRotateMB)+" MiB")
	}
	if s.LogRotateKeep < 0 || s.LogRotateKeep > MaxLogRotateKeep {
		errs.add("server.log_rotate_keep",
			"must be between 0 and "+strconv.Itoa(MaxLogRotateKeep)+" (0 keeps no old files)")
	}
	if s.PprofAddr != "" {
		if _, _, err := NormalizeListenAddr(s.PprofAddr); err != nil {
			errs.add("server.pprof_addr", err.Error())
		}
	}
	if s.MetricsAddr != "" {
		if _, _, err := NormalizeListenAddr(s.MetricsAddr); err != nil {
			errs.add("server.metrics_addr", err.Error())
		}
	}
	if s.SinkPrewarmRateHz != 0 &&
		(s.SinkPrewarmRateHz < MinSinkPrewarmRateHz || s.SinkPrewarmRateHz > MaxSinkPrewarmRateHz) {
		errs.add("server.sink_prewarm_rate_hz",
			"must be 0, or between "+strconv.Itoa(MinSinkPrewarmRateHz)+" and "+strconv.Itoa(MaxSinkPrewarmRateHz))
	}
}

// validateSSIPReplyCodeProfile enforces membership in the supported reply-code
// profiles; Load defaults an omitted value to "upstream".
func validateSSIPReplyCodeProfile(profile string, errs *ConfigError) {
	switch profile {
	case ReplyCodeProfileUpstream, ReplyCodeProfileLegacy:
	default:
		errs.add("ssip.reply_code_profile",
			"must be "+strconv.Quote(ReplyCodeProfileUpstream)+" or "+strconv.Quote(ReplyCodeProfileLegacy)+", got "+strconv.Quote(profile))
	}
}

// validateSSIPLimits enforces that both per-transport connection limits are
// positive.
func validateSSIPLimits(lim SSIPLimitsSection, errs *ConfigError) {
	if lim.MaxConnections <= 0 {
		errs.add("ssip.limits.max_connections", "must be > 0")
	}
	if lim.MaxConnectionsPerClient <= 0 {
		errs.add("ssip.limits.max_connections_per_client", "must be > 0")
	}
	// Binary-SSIP max-frame-size cap (Phase 3.4). Must be > 0 (Load defaults a
	// missing value to 1 MiB, so a non-positive value here is an explicit
	// operator override) and must not exceed the 16 MiB hard ceiling.
	if lim.MaxFrameSize <= 0 {
		errs.add("ssip.limits.max_frame_size", "must be > 0")
	} else if lim.MaxFrameSize > MaxFrameSizeCeiling {
		errs.add("ssip.limits.max_frame_size",
			"must be <= "+strconv.Itoa(MaxFrameSizeCeiling)+" (16 MiB ceiling), got "+strconv.Itoa(lim.MaxFrameSize))
	}
	// Text-SSIP SPEAK data-body cap. Must be > 0, <= the 16 MiB ceiling, and
	// at least max_frame_size (a binary data frame is bounded by
	// max_frame_size, so this keeps one data-body contract across framings).
	if lim.MaxDataBytes <= 0 {
		errs.add("ssip.limits.max_data_bytes", "must be > 0")
	} else if lim.MaxDataBytes > MaxDataBytesCeiling {
		errs.add("ssip.limits.max_data_bytes",
			"must be <= "+strconv.Itoa(MaxDataBytesCeiling)+" (16 MiB ceiling), got "+strconv.Itoa(lim.MaxDataBytes))
	} else if lim.MaxFrameSize > 0 && lim.MaxDataBytes < lim.MaxFrameSize {
		errs.add("ssip.limits.max_data_bytes",
			"must be >= max_frame_size ("+strconv.Itoa(lim.MaxFrameSize)+"), got "+strconv.Itoa(lim.MaxDataBytes))
	}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func containsVoice(haystack []engine.Voice, needle string) bool {
	for _, v := range haystack {
		if v.Name == needle {
			return true
		}
	}
	return false
}
