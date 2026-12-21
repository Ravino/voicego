package enginev1

// Protocol versioning constants for the voicego v2 engine contract
// (SPEC_V2 §4.4, §4.2). These pin the host's expected version axes and the
// go-plugin handshake identity. The proto `package` is voicego.engine.v1, so
// the MAJOR is 1.
//
// Two version axes, both negotiated at handshake (SPEC_V2 §4.4):
//
//  1. Transport-level go-plugin ProtocolVersion == ProtocolVersion (the MAJOR).
//     go-plugin refuses a mismatched major before any RPC. Bump on a BREAKING
//     change to EngineService (removed/renamed RPC, changed field meaning,
//     removed field).
//
//  2. Application-level EngineInfo.protocol_version (MUST equal ProtocolVersion,
//     redundant-but-explicit) and EngineInfo.protocol_minor (additive features;
//     effective minor = min(host, plugin)). Bump ProtocolMinor on an additive
//     change (new optional field, new enum value, new capability bit).
const (
	// ProtocolVersion is the MAJOR version of the EngineService contract this
	// build of the host speaks. It is wired into the go-plugin handshake
	// ProtocolVersion and must equal EngineInfo.protocol_version reported by a
	// plugin (a mismatch that slipped past go-plugin → EXCLUDED, SPEC_V2 §4.4).
	ProtocolVersion uint32 = 1

	// ProtocolMinor is the MINOR version (additive features) this build
	// supports. The effective minor between host and plugin is the min of the
	// two advertised values (SPEC_V2 §4.4).
	//
	//   v1.0 (initial): the v2.0.0–v2.0.2 contract.
	//   v1.1 (v2.0.3, Bug #6): EngineInfo.default_voice / default_language —
	//     additive optional fields the plugin populates from its
	//     VOICEGO_PLUGIN_CONFIG so voicegod can do catalog-aware fallback at
	//     SPEAK time (SPEC_V2 §1.7 amendment).
	//   v1.2 (SSIP conformance params): SynthRequest.pitch_range (11),
	//     cap_let_recogn (12), voice_type (13), kind (14) plus the advisory
	//     Capabilities.supports_* bits (7..11). Existing fields 9 (punctuation)
	//     and 10 (spelling) are now consumed by engines. Effective minor =
	//     min(host, plugin); engines at minor < 2 ignore the new fields and the
	//     host degrades with one WARN per (engine, explicitly requested feature).
	//   v1.3 (v2.4.0 engine reliability/contract, ADR-0014): additive
	//     EngineInfo.default_punctuation (11), the plugin's configured default
	//     punctuation mode for GET PUNCTUATION (canonical none|some|most|all;
	//     empty = unspecified). Capability-bit semantics become normative for
	//     host behavior (Cancel RPC gated by supports_cancel; SSML stripped,
	//     marks/progress dropped, spelling cleared when unsupported; voice_type
	//     delegation conservative; reentrant_synthesis deferred/serialised).
	//     Old hosts ignore field 11; new hosts withhold it from plugins at
	//     minor < 3. Effective minor = min(host, plugin).
	ProtocolMinor uint32 = 3
)

// Handshake constants for the go-plugin magic-cookie gate (SPEC_V2 §4.2). The
// host sets the cookie key=value in the spawned plugin's env; the plugin's
// go-plugin handshake config checks it. A binary that is not a voicego engine
// (wrong/absent cookie) refuses to serve → the host sees a failed handshake,
// not a half-open connection.
const (
	// MagicCookieKey is the env-var key for the go-plugin magic cookie.
	MagicCookieKey = "VOICEGO_ENGINE_PLUGIN"

	// MagicCookieValue is the opaque magic-cookie value. It is NOT a security
	// boundary (SPEC_V2 §4.2) — only a guard against exec'ing an unrelated or
	// incompatible binary.
	MagicCookieValue = "voicego-engine-v1-9f3c7a21"

	// PluginConfigEnv is the env-var key by which the host hands a plugin the
	// path to the plugin's OWN config file at spawn (SPEC_V2 §4.6, D-V2-4). The
	// plugin reads + parses it before completing the handshake; voicegod never
	// opens it.
	PluginConfigEnv = "VOICEGO_PLUGIN_CONFIG"
)
