// Package runtime owns the voicego daemon runtime status/reload contract
// (ADR-0017 §7.1, §7.6). W5b (the daemon SIGHUP worker) writes RuntimeFile via
// WriteRuntime/WriteRuntimeFile and exposes plugin.DirectorySnapshot pinned to
// each commit; W2 (voicego ctl) verifies it with ReadVerified, VerifyProcess,
// SendReload and WaitReload. The file is advisory status and reload response,
// never an input to the daemon.
package runtime

import "time"

const (
	// SchemaVersion is the runtime.json schema version written and accepted.
	SchemaVersion = 1
	// RuntimeFileName is the fixed status file name inside the runtime dir.
	RuntimeFileName = "runtime.json"
	// RuntimeDirName is the per-user runtime subdirectory under
	// $XDG_RUNTIME_DIR (or $XDG_STATE_HOME/voicego/run fallback).
	RuntimeDirName = "voicego"
)

// Reload outcome values recorded in ReloadRecord.Outcome.
const (
	OutcomeAccepted             = "accepted"
	OutcomeAcceptedWithWarnings = "accepted_with_warnings"
	OutcomeRejected             = "rejected"
)

// mTLS reload outcome values recorded in ReloadRecord.MTLS.Outcome. mTLS cert
// reload is attempted on every SIGHUP independently of config reconcile.
const (
	MTLSOutcomeUnchanged = "unchanged"
	MTLSOutcomeReloaded  = "reloaded"
	MTLSOutcomeFailed    = "failed"
	MTLSOutcomeDisabled  = "disabled"
	MTLSOutcomeSkipped   = "skipped"
)

// ReloadState is the serialized reload worker's operation state (ADR-0017
// §7.2): ReloadIdle -> ReloadValidating -> ReloadPreparing -> ReloadCommitting
// -> ReloadIdle. Terminal outcomes are recorded in RuntimeFile.LastReload.
type ReloadState int

const (
	ReloadIdle ReloadState = iota
	ReloadValidating
	ReloadPreparing
	ReloadCommitting
)

func (s ReloadState) String() string {
	switch s {
	case ReloadIdle:
		return "idle"
	case ReloadValidating:
		return "validating"
	case ReloadPreparing:
		return "preparing"
	case ReloadCommitting:
		return "committing"
	default:
		return "unknown"
	}
}

// RuntimeFile is runtime.json schema_version 1 exactly as specified in
// ADR-0017 §7.1. JSON field order matches the documented sample. Readers ignore
// unknown fields for forward compatibility.
type RuntimeFile struct {
	SchemaVersion int `json:"schema_version"`
	// PID, Exe, StartTimeTicks, BootID and UID identify the daemon process.
	// Exe is /proc/self/exe, StartTimeTicks is field 22 of /proc/<pid>/stat.
	PID            int    `json:"pid"`
	Exe            string `json:"exe"`
	StartTimeTicks uint64 `json:"start_time_ticks"`
	BootID         string `json:"boot_id"`
	UID            int    `json:"uid"`

	// ConfigPath is the absolute root config path actually loaded;
	// ConfigDigest is the SHA-256 digest of root + loaded drop-ins/includes +
	// engine config inputs in effect.
	ConfigPath       string          `json:"config_path"`
	ConfigDigest     string          `json:"config_digest"`
	LoadedDropinDirs []string        `json:"loaded_dropin_dirs"`
	SearchDirs       []string        `json:"search_dirs"`
	Generation       uint64          `json:"generation"`
	StartedAt        time.Time       `json:"started_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
	Transport        Transport       `json:"transport"`
	Engines          []EngineRuntime `json:"engines"`
	LastReload       *ReloadRecord   `json:"last_reload"`
}

// Transport records the bound SSIP transport endpoints visible to ctl.
type Transport struct {
	UnixSocket string `json:"unix_socket"`
}

// EngineRuntime is one engine entry in runtime.json. State reuses the public
// supervisor State.String() vocabulary (e.g. "READY", "REGISTERED", "DEAD",
// "EXCLUDED"). PID is 0 while no process is running (lazy/registered/dead).
type EngineRuntime struct {
	Name         string `json:"name"`
	State        string `json:"state"`
	PID          int    `json:"pid"`
	ResolvedPath string `json:"resolved_path"`
	Load         string `json:"load"`
	OutputModule string `json:"output_module"`
	Fingerprint  string `json:"fingerprint"`
}

// ReloadRecord is last_reload: the terminal record of the most recent reload
// pass (accepted, accepted_with_warnings or rejected). Generation increments on
// every completed reload attempt, including rejected ones and no-op reloads.
type ReloadRecord struct {
	Generation           uint64       `json:"generation"`
	RequestedAt          time.Time    `json:"requested_at"`
	FinishedAt           time.Time    `json:"finished_at"`
	Outcome              string       `json:"outcome"`
	Changed              []string     `json:"changed"`
	Errors               []Diagnostic `json:"errors"`
	Warnings             []Diagnostic `json:"warnings"`
	RestartRequired      []string     `json:"restart_required"`
	RestartRequiredFiles []string     `json:"restart_required_files"`
	MTLS                 MTLSReload   `json:"mtls"`
}

// Diagnostic is one path-qualified warning or error in last_reload.
type Diagnostic struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// MTLSReload is the independent mTLS cert/revoked reload outcome.
type MTLSReload struct {
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// Accepted reports whether the record is a non-rejected outcome.
func (r *ReloadRecord) Accepted() bool {
	if r == nil {
		return false
	}
	return r.Outcome == OutcomeAccepted || r.Outcome == OutcomeAcceptedWithWarnings
}

// HasWarnings reports accepted_with_warnings or any recorded warning/error.
func (r *ReloadRecord) HasWarnings() bool {
	if r == nil {
		return false
	}
	return r.Outcome == OutcomeAcceptedWithWarnings || len(r.Warnings) > 0
}

// RestartRequiredOnly reports whether the pass recorded restart-only changes
// and no rejection; the daemon accepted it with the live runtime unchanged.
func (r *ReloadRecord) RestartRequiredOnly() bool {
	if r == nil {
		return false
	}
	return r.Accepted() && (len(r.RestartRequired) > 0 || len(r.RestartRequiredFiles) > 0)
}

// Stable changed[] tokens (ADR-0017 §7.1). The suffix after ':' is the engine
// name (or drop-in path); defaults.<key>, engines.<key> and
// engines.plugin_dir are root field paths. Drop-in tokens distinguish an
// added file (engines.d:+), a removed file (engines.d:-) and an in-place
// content edit (engines.d:~).
func TokenEnginesAdded(name string) string    { return "engines.added:" + name }
func TokenEnginesRemoved(name string) string  { return "engines.removed:" + name }
func TokenEnginesReplaced(name string) string { return "engines.replaced:" + name }
func TokenEnginesKept(name string) string     { return "engines.kept:" + name }
func TokenEnginesExcluded(name string) string { return "engines.excluded:" + name }
func TokenDefaults(key string) string         { return "defaults." + key }
func TokenEngines(key string) string          { return "engines." + key }
func TokenEnginesPluginDir() string           { return "engines.plugin_dir" }
func TokenEnginesDropinAdded(path string) string {
	return "engines.d:+" + path
}
func TokenEnginesDropinRemoved(path string) string {
	return "engines.d:-" + path
}
func TokenEnginesDropinChanged(path string) string {
	return "engines.d:~" + path
}

// FindEngine returns the runtime entry for name, if present.
func (rt *RuntimeFile) FindEngine(name string) (EngineRuntime, bool) {
	if rt == nil {
		return EngineRuntime{}, false
	}
	for _, e := range rt.Engines {
		if e.Name == name {
			return e, true
		}
	}
	return EngineRuntime{}, false
}
