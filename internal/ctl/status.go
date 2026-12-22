package ctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"voicego/internal/config"
	"voicego/internal/configedit"
	"voicego/internal/ctlrt"
	"voicego/internal/ssipclient"
)

// PendingNote is the exact operator-facing pending-changes message (§6.3).
const PendingNote = "config files differ from running daemon (`voicego ctl reload` to apply; restart-required keys may remain)"

// PreviousConfigNote is printed with diagnostics when files fail validation
// while a verified daemon is still running.
const PreviousConfigNote = "daemon still running previous config"

// FilesStatus is the persisted-config part of ctl status.
type FilesStatus struct {
	Path        string                    `json:"path"`
	Source      string                    `json:"source,omitempty"`
	Valid       bool                      `json:"valid"`
	Digest      string                    `json:"digest,omitempty"`
	Summary     string                    `json:"summary,omitempty"`
	Diagnostics []configedit.Diagnostic   `json:"diagnostics,omitempty"`
	Engines     []configedit.EngineInfo   `json:"engines,omitempty"`
	Endpoints   []configedit.EndpointInfo `json:"endpoints,omitempty"`
	Defaults    map[string]any            `json:"defaults,omitempty"`
}

// RuntimeStatus is the verified runtime.json part of ctl status.
type RuntimeStatus struct {
	Path          string              `json:"path"`
	State         string              `json:"state"` // verified | stale | absent | unavailable
	Present       bool                `json:"present"`
	Verified      bool                `json:"verified"`
	Stale         bool                `json:"stale"`
	Reason        string              `json:"reason,omitempty"`
	PID           int                 `json:"pid,omitempty"`
	Exe           string              `json:"exe,omitempty"`
	UptimeSeconds int64               `json:"uptime_seconds,omitempty"`
	Generation    uint64              `json:"generation,omitempty"`
	ConfigPath    string              `json:"config_path,omitempty"`
	ConfigDigest  string              `json:"config_digest,omitempty"`
	UnixSocket    string              `json:"unix_socket,omitempty"`
	StartedAt     string              `json:"started_at,omitempty"`
	UpdatedAt     string              `json:"updated_at,omitempty"`
	Engines       []ctlrt.EngineState `json:"engines,omitempty"`
	LastReload    *ctlrt.ReloadRecord `json:"last_reload,omitempty"`
}

// LiveStatus is the optional read-only SSIP part of ctl status.
type LiveStatus struct {
	Socket    string               `json:"socket,omitempty"`
	Available bool                 `json:"available"`
	Reason    string               `json:"reason,omitempty"`
	Snapshot  *ssipclient.Snapshot `json:"snapshot,omitempty"`
}

// StatusReport is the stable ctl status JSON schema.
type StatusReport struct {
	ConfigPath         string        `json:"config_path"`
	ConfigSource       string        `json:"config_source,omitempty"`
	Files              FilesStatus   `json:"files"`
	Runtime            RuntimeStatus `json:"runtime"`
	Live               LiveStatus    `json:"live"`
	PendingChanges     bool          `json:"pending_changes"`
	PendingNote        string        `json:"pending_note,omitempty"`
	ConfigMismatch     bool          `json:"config_mismatch,omitempty"`
	MismatchNote       string        `json:"mismatch_note,omitempty"`
	PreviousConfigNote string        `json:"previous_config_note,omitempty"`
}

func (v *view) engineMetadata(name string) configedit.EngineMetadata {
	if v != nil && v.svc != nil && v.svc.IDs != nil {
		return v.svc.IDs.ResolveEngineConfig(name)
	}
	return configedit.DefaultResolver{}.ResolveEngineConfig(name)
}

func (v *view) engineInfos(loaded *config.Loaded) []configedit.EngineInfo {
	if loaded == nil {
		return nil
	}
	out := make([]configedit.EngineInfo, 0, len(loaded.Root.Engines.Engine))
	for _, en := range loaded.Root.Engines.Engine {
		info := configedit.EngineInfo{
			Name:         en.Name,
			Source:       "root",
			SourcePath:   en.SourcePath,
			DropIn:       en.DropIn,
			Enabled:      en.Enabled,
			EnabledSet:   en.EnabledSet,
			Load:         en.Load,
			Config:       en.Config,
			Validate:     en.Validate,
			OutputModule: en.OutputModule,
		}
		if en.DropIn {
			info.Source = "drop-in"
			info.SourcePath = en.DropInPath
		}
		if md := v.engineMetadata(en.Name); md.HasSchema {
			info.SchemaVersion = md.SchemaVersion
		}
		out = append(out, info)
	}
	return out
}

func (v *view) endpointInfos(loaded *config.Loaded) []configedit.EndpointInfo {
	if loaded == nil {
		return nil
	}
	defaultOut := loaded.Root.Defaults.OutputModule
	overrides := map[string][]string{}
	for _, en := range loaded.Root.Engines.Engine {
		if en.OutputModule != "" {
			overrides[en.OutputModule] = append(overrides[en.OutputModule], en.Name)
		}
	}
	out := make([]configedit.EndpointInfo, 0, len(loaded.Outputs))
	for i, o := range loaded.Outputs {
		id := o.EndpointID()
		info := configedit.EndpointInfo{
			ID:       id,
			Kind:     o.Name,
			Included: true,
		}
		if i < len(loaded.Root.Include.Output) {
			info.Path = loaded.Root.Include.Output[i].Path
		}
		if info.Path != "" {
			abs, err := filepath.Abs(info.Path)
			if err == nil {
				info.ResolvedPath = filepath.Clean(abs)
			} else {
				info.ResolvedPath = filepath.Clean(info.Path)
			}
			if m, exists, err := v.decodedMap(info.Path); err == nil && exists {
				info.Keys = m
				info.Exists = true
			}
		}
		info.DefaultOutputModule = defaultOut == id
		if names := overrides[id]; len(names) > 0 {
			info.EngineOverrides = append([]string(nil), names...)
		}
		out = append(out, info)
	}
	return out
}

func defaultsMap(loaded *config.Loaded) map[string]any {
	if loaded == nil {
		return nil
	}
	d := loaded.Root.Defaults
	return map[string]any{
		"engine":        d.Engine,
		"language":      d.Language,
		"voice":         d.Voice,
		"output_module": d.OutputModule,
		"params": map[string]any{
			"rate":   d.Params.Rate,
			"pitch":  d.Params.Pitch,
			"volume": d.Params.Volume,
		},
	}
}

func hasErrorSeverity(diags []configedit.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == configedit.SeverityError {
			return true
		}
	}
	return false
}

func runtimeStatusFromState(st ctlrt.State, now time.Time) RuntimeStatus {
	rs := RuntimeStatus{
		Path:     st.Path,
		Present:  st.Present,
		Verified: st.Verified,
		Stale:    st.Stale,
	}
	switch {
	case st.Verified:
		rs.State = "verified"
	case st.Stale:
		rs.State = "stale"
	case st.Present:
		rs.State = "unavailable"
	case st.ReadErr != nil && !errors.Is(st.ReadErr, fs.ErrNotExist):
		rs.State = "unavailable"
		rs.Reason = st.ReadErr.Error()
	default:
		rs.State = "absent"
	}
	if !st.Verified && rs.Reason == "" && st.Present {
		rs.Reason = st.Reason()
	}
	if st.ReadErr != nil && !errors.Is(st.ReadErr, fs.ErrNotExist) && rs.Reason == "" {
		rs.Reason = st.ReadErr.Error()
	}
	if st.Runtime != nil {
		rt := st.Runtime
		if st.Verified {
			rs.PID = rt.PID
			rs.Exe = rt.Exe
			rs.Generation = rt.Generation
			rs.ConfigPath = rt.ConfigPath
			rs.ConfigDigest = rt.ConfigDigest
			rs.UnixSocket = rt.Transport.UnixSocket
			rs.StartedAt = rt.StartedAt.Format(time.RFC3339)
			rs.UpdatedAt = rt.UpdatedAt.Format(time.RFC3339)
			if !rt.StartedAt.IsZero() && now.After(rt.StartedAt) {
				rs.UptimeSeconds = int64(now.Sub(rt.StartedAt).Seconds())
			}
			rs.Engines = rt.Engines
			rs.LastReload = rt.LastReload
		} else {
			// A stale runtime file is never displayed as a live daemon, but
			// its pid aids diagnosis of the stale record.
			rs.PID = rt.PID
		}
	}
	return rs
}

// buildStatusReport composes files + runtime + live per report §6.3.
func (v *view) buildStatusReport(ctx context.Context, loaded *config.Loaded, state ctlrt.State, live *ssipclient.Snapshot, liveReason string) (*StatusReport, error) {
	now := v.r.opts.Now()
	rep := &StatusReport{
		ConfigPath:   v.t.Path,
		ConfigSource: v.t.Source,
	}
	rep.Runtime = runtimeStatusFromState(state, now)

	var loadErr error
	if loaded == nil {
		loaded, loadErr = v.load(ctx)
	}
	var diags []configedit.Diagnostic
	if loaded == nil {
		if v.draft != nil {
			diags = v.draft.Validate(ctx, configedit.ValidateOptions{})
		} else if v.svc != nil {
			diags = v.svc.Validate(ctx, nil, configedit.ValidateOptions{})
		}
		if loadErr != nil && len(diags) == 0 {
			diags = []configedit.Diagnostic{{Severity: configedit.SeverityError, Path: v.t.Path, Message: loadErr.Error()}}
		}
		rep.Files = FilesStatus{
			Path:        v.t.Path,
			Source:      v.t.Source,
			Valid:       false,
			Diagnostics: diags,
			Summary:     summarizeDiagnostics(diags, false),
		}
	} else {
		if v.draft != nil {
			diags = v.draft.Validate(ctx, configedit.ValidateOptions{})
		} else if v.svc != nil {
			diags = v.svc.Validate(ctx, nil, configedit.ValidateOptions{})
		}
		valid := !hasErrorSeverity(diags)
		fs := FilesStatus{
			Path:        v.t.Path,
			Source:      v.t.Source,
			Valid:       valid,
			Digest:      config.DigestInputs(loaded),
			Summary:     summarizeDiagnostics(diags, valid),
			Diagnostics: diags,
			Engines:     v.engineInfos(loaded),
			Endpoints:   v.endpointInfos(loaded),
			Defaults:    defaultsMap(loaded),
		}
		rep.Files = fs
	}

	if live != nil {
		rep.Live = LiveStatus{Socket: live.SocketPath, Available: true, Snapshot: live}
	} else {
		rep.Live = LiveStatus{Available: false, Reason: liveReason}
	}

	// Config path mismatch is shown whenever runtime exists (verified or
	// stale-but-readable), because it explains why reload may refuse.
	if state.Runtime != nil && !ctlrt.SameConfigPath(v.t.Path, state.Runtime.ConfigPath) {
		rep.ConfigMismatch = true
		rep.MismatchNote = fmt.Sprintf("target config %s differs from running daemon config %s (pid %d)",
			v.t.Path, state.Runtime.ConfigPath, state.Runtime.PID)
	}

	if rep.Files.Valid {
		if state.Verified && state.Runtime != nil {
			if rep.Files.Digest != "" && rep.Files.Digest != state.Runtime.ConfigDigest {
				rep.PendingChanges = true
				rep.PendingNote = PendingNote
			}
		}
	} else if state.Verified {
		rep.PreviousConfigNote = PreviousConfigNote
	}
	return rep, nil
}

func summarizeDiagnostics(diags []configedit.Diagnostic, valid bool) string {
	errs, warns := 0, 0
	for _, d := range diags {
		switch d.Severity {
		case configedit.SeverityError:
			errs++
		case configedit.SeverityWarning:
			warns++
		}
	}
	if !valid {
		if errs == 1 {
			return "1 error"
		}
		return fmt.Sprintf("%d errors", errs)
	}
	if warns > 0 {
		if warns == 1 {
			return "valid (1 warning)"
		}
		return fmt.Sprintf("valid (%d warnings)", warns)
	}
	return "valid"
}

// writeStatusPlain renders a screen-reader-friendly status summary.
func (r *runner) writeStatusPlain(rep *StatusReport) {
	w := r.opts.Out
	fmt.Fprintf(w, "config: %s (source: %s)\n", rep.ConfigPath, rep.ConfigSource)
	fs := rep.Files
	if fs.Valid {
		fmt.Fprintf(w, "files: valid (%s)\n", fs.Digest)
	} else {
		fmt.Fprintf(w, "files: invalid (%s)\n", fs.Summary)
	}
	for _, d := range fs.Diagnostics {
		writeDiagnostic(r, d)
	}
	if fs.Valid {
		fmt.Fprintf(w, "defaults: engine=%s language=%s voice=%s output_module=%s\n",
			valueOrEmpty(fs.Defaults["engine"]), valueOrEmpty(fs.Defaults["language"]),
			valueOrEmpty(fs.Defaults["voice"]), valueOrEmpty(fs.Defaults["output_module"]))
		if len(fs.Engines) > 0 {
			names := make([]string, 0, len(fs.Engines))
			for _, en := range fs.Engines {
				state := "disabled"
				if en.Enabled {
					state = "enabled"
				}
				names = append(names, fmt.Sprintf("%s(%s,%s)", en.Name, en.Source, state))
			}
			fmt.Fprintf(w, "engines: %s\n", strings.Join(names, ", "))
		}
		if len(fs.Endpoints) > 0 {
			ids := make([]string, 0, len(fs.Endpoints))
			for _, ep := range fs.Endpoints {
				ref := ""
				if ep.DefaultOutputModule {
					ref = ",default"
				}
				ids = append(ids, fmt.Sprintf("%s(%s%s)", ep.ID, ep.Kind, ref))
			}
			fmt.Fprintf(w, "endpoints: %s\n", strings.Join(ids, ", "))
		}
	}
	rs := rep.Runtime
	switch rs.State {
	case "verified":
		fmt.Fprintf(w, "runtime: verified (pid %d, exe %s, generation %d, uptime %ds)\n",
			rs.PID, rs.Exe, rs.Generation, rs.UptimeSeconds)
		fmt.Fprintf(w, "  config: %s (digest %s)\n", rs.ConfigPath, rs.ConfigDigest)
		for _, en := range rs.Engines {
			fmt.Fprintf(w, "  engine %s: %s\n", en.Name, en.State)
		}
		if rs.LastReload != nil {
			lr := rs.LastReload
			fmt.Fprintf(w, "  last reload: %s (generation %d)\n", lr.Outcome, lr.Generation)
			for _, d := range lr.Errors {
				fmt.Fprintf(w, "    error: %s: %s\n", d.Path, d.Message)
			}
			for _, d := range lr.Warnings {
				fmt.Fprintf(w, "    warning: %s: %s\n", d.Path, d.Message)
			}
			for _, p := range lr.RestartRequired {
				fmt.Fprintf(w, "    restart-required: %s\n", p)
			}
			for _, p := range lr.RestartRequiredFiles {
				fmt.Fprintf(w, "    restart-required-file: %s\n", p)
			}
			if lr.MTLS.Outcome != "" {
				if lr.MTLS.Error != "" {
					fmt.Fprintf(w, "    mtls: %s (%s)\n", lr.MTLS.Outcome, lr.MTLS.Error)
				} else {
					fmt.Fprintf(w, "    mtls: %s\n", lr.MTLS.Outcome)
				}
			}
		}
	case "stale":
		fmt.Fprintf(w, "runtime: stale runtime.json (pid %d), daemon not verified (%s)\n", rs.PID, rs.Reason)
	default:
		if rs.Reason != "" {
			fmt.Fprintf(w, "runtime: %s (%s)\n", rs.State, rs.Reason)
		} else {
			fmt.Fprintf(w, "runtime: %s\n", rs.State)
		}
	}
	if rep.Live.Available && rep.Live.Snapshot != nil {
		snap := rep.Live.Snapshot
		fmt.Fprintf(w, "live: connected %s (version %s, %d engine(s), %d voice(s))\n",
			rep.Live.Socket, snap.Capabilities.Version, len(snap.Engines), len(snap.Voices))
		if len(snap.Errors) > 0 {
			keys := make([]string, 0, len(snap.Errors))
			for k := range snap.Errors {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(w, "  live error %s: %s\n", k, snap.Errors[k])
			}
		}
	} else {
		fmt.Fprintf(w, "live: unavailable (%s)\n", rep.Live.Reason)
	}
	if rep.PendingChanges {
		fmt.Fprintf(w, "pending changes: %s\n", rep.PendingNote)
	}
	if rep.ConfigMismatch {
		fmt.Fprintf(w, "config mismatch: %s\n", rep.MismatchNote)
	}
	if rep.PreviousConfigNote != "" {
		fmt.Fprintf(w, "%s\n", rep.PreviousConfigNote)
	}
}

func valueOrEmpty(v any) string {
	if v == nil {
		return ""
	}
	return formatValue(v, false)
}

func writeDiagnostic(r *runner, d configedit.Diagnostic) {
	prefix := string(d.Severity)
	if prefix == "" {
		prefix = "error"
	}
	line := prefix
	if d.Path != "" && d.Path != "config" {
		line += " " + d.Path
	}
	if d.Message != "" {
		line += ": " + d.Message
	}
	switch d.Severity {
	case configedit.SeverityError:
		fmt.Fprintln(r.opts.Err, r.style.err(line))
	case configedit.SeverityWarning:
		fmt.Fprintln(r.opts.Err, r.style.warn(line))
	default:
		fmt.Fprintln(r.opts.Err, line)
	}
}
