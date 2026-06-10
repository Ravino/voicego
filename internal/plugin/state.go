package enginehost

// State is a plugin's lifecycle state (SPEC_V2 §3). The supervisor owns one
// state machine per plugin. go-plugin owns spawn/handshake/connection-loss
// detection; the supervisor owns the policy on top.
type State int

const (
	// StateRegistered: a load="lazy" engine, discovered + enabled, NOT spawned;
	// catalog unknown until first spawn (SPEC_V2 §3, §3.1, §7.7).
	StateRegistered State = iota
	// StateDiscovered: binary found, about to launch (eager at boot, or lazy
	// first-use). Transient.
	StateDiscovered
	// StateHandshaking: go-plugin magic-cookie + protocol exchange in progress.
	StateHandshaking
	// StateReady: handshake done, catalog cached, idle.
	StateReady
	// StateBusy: ≥1 in-flight Synthesize (or exactly 1 for reentrant=false).
	StateBusy
	// StateCrashed: connection lost / process exit / panic (any spawned state).
	StateCrashed
	// StateRestarting: waiting out backoff, then relaunch.
	StateRestarting
	// StateDead: restart budget (5) exhausted; terminal until voicegod restart.
	StateDead
	// StateExcluded: handshake/version/Validate rejected it; terminal for this
	// process life (SPEC_V2 §3, §4.4, §7).
	StateExcluded
)

// String renders the state for logs/metrics and the supervisor's slog lines.
func (s State) String() string {
	switch s {
	case StateRegistered:
		return "REGISTERED"
	case StateDiscovered:
		return "DISCOVERED"
	case StateHandshaking:
		return "HANDSHAKING"
	case StateReady:
		return "READY"
	case StateBusy:
		return "BUSY"
	case StateCrashed:
		return "CRASHED"
	case StateRestarting:
		return "RESTARTING"
	case StateDead:
		return "DEAD"
	case StateExcluded:
		return "EXCLUDED"
	default:
		return "UNKNOWN"
	}
}

// Load is the eager/lazy load policy from voicegod.toml [engines.<name>].load
// (SPEC_V2 §3, §5.1).
type Load int

const (
	// LoadEager: spawn + validate at boot (default).
	LoadEager Load = iota
	// LoadLazy: register at boot, spawn on first use (§3.1).
	LoadLazy
)

// String renders the load policy.
func (l Load) String() string {
	switch l {
	case LoadEager:
		return "eager"
	case LoadLazy:
		return "lazy"
	default:
		return "unknown"
	}
}

// ParseLoad maps the config string to a Load. Empty or unknown defaults to
// eager (SPEC_V2 §5.1 — "eager" is the default).
func ParseLoad(s string) Load {
	if s == "lazy" {
		return LoadLazy
	}
	return LoadEager
}
